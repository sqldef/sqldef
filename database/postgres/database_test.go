//go:build !windows

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lib/pq"
	_ "github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnixSocketConnection(t *testing.T) {
	// PostgreSQL expects socket files named .s.PGSQL.<port> in the directory
	sock := testutil.StartDummyUnixSocket(t, "postgres-socket-test", ".s.PGSQL.5432")
	defer sock.Close()

	config := database.Config{
		DbName:   "testdb",
		User:     "testuser",
		Password: "testpass",
		Socket:   sock.Dir,
		Port:     5432,
	}

	db, err := NewDatabase(config)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	err = db.DB().Ping()
	if err == nil {
		t.Fatal("expected connection to fail with protocol error")
	}

	// "connection refused" means socket path was not used (fell back to TCP).
	// Any other error (e.g., protocol error) indicates the socket was used.
	if strings.Contains(err.Error(), "connection refused") {
		t.Errorf("expected socket to be used, got: %v", err)
	}
}

func TestSetGeneratorConfigDisablesDatePartIsExtractAliasOnVersionQueryError(t *testing.T) {
	sock := testutil.StartDummyUnixSocket(t, "postgres-config-test", ".s.PGSQL.5432")
	defer sock.Close()

	db, err := NewDatabase(database.Config{Socket: sock.Dir, Port: 5432})
	require.NoError(t, err)
	defer db.Close()

	db.SetGeneratorConfig(database.GeneratorConfig{PostgresDatePartIsExtractAlias: true})
	assert.False(t, db.GetGeneratorConfig().PostgresDatePartIsExtractAlias)
}

func TestDatePartIsExtractAlias(t *testing.T) {
	assert.True(t, datePartIsExtractAlias(139999))
	assert.False(t, datePartIsExtractAlias(140000))
}

func TestExportMaterializedViewPreservesDatePart(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	_, err := db.DB().Exec(`
		CREATE TABLE events (created_at timestamp);
		CREATE MATERIALIZED VIEW event_years AS
		SELECT date_part('year', created_at) AS event_year FROM events;
	`)
	require.NoError(t, err)

	db.SetGeneratorConfig(database.GeneratorConfig{LegacyIgnoreQuotes: false})
	ddls, err := db.materializedViews()
	require.NoError(t, err)
	i := slices.IndexFunc(ddls, func(ddl string) bool {
		return strings.Contains(ddl, "public.event_years AS")
	})
	require.NotEqual(t, -1, i)
	assert.Contains(t, ddls[i], "date_part(")
	assert.NotContains(t, ddls[i], "EXTRACT(")
}

// TestExtensionOIDCollisionByInjectedDependency verifies that ExportDDLs correctly
// handles OID collisions between user objects and extension objects.
//
// PostgreSQL's pg_depend stores object dependencies using (classid, objid) pairs.
// The classid identifies which catalog the object belongs to (e.g., pg_class for tables,
// pg_proc for functions). Without checking classid, a user table could be incorrectly
// filtered if its OID matches an extension function's OID in pg_depend.
//
// This test injects a fake pg_depend entry with the table's OID but a different classid
// (pg_proc) to simulate such a collision, then verifies the table is still exported.
func TestExtensionOIDCollisionByInjectedDependency(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	// Create a user table
	_, err := db.DB().Exec("CREATE TABLE collision_victim (id bigint PRIMARY KEY, name text)")
	require.NoError(t, err)

	// Get the table's OID
	var tableOID int64
	err = db.DB().QueryRow(`
		SELECT c.oid FROM pg_class c
		JOIN pg_namespace n ON c.relnamespace = n.oid
		WHERE c.relname = 'collision_victim' AND n.nspname = 'public'
	`).Scan(&tableOID)
	require.NoError(t, err)

	// Get pg_proc's classid (for functions)
	var pgProcClassID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_class WHERE relname = 'pg_proc'`).Scan(&pgProcClassID)
	require.NoError(t, err)

	// Get pg_extension's OID (we need a real extension for the refclassid/refobjid)
	_, err = db.DB().Exec("CREATE EXTENSION IF NOT EXISTS pgcrypto")
	require.NoError(t, err)

	var extOID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_extension WHERE extname = 'pgcrypto'`).Scan(&extOID)
	require.NoError(t, err)

	var pgExtensionClassID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_class WHERE relname = 'pg_extension'`).Scan(&pgExtensionClassID)
	require.NoError(t, err)

	t.Logf("Table OID: %d", tableOID)
	t.Logf("pg_proc classid: %d", pgProcClassID)
	t.Logf("pgcrypto extension OID: %d", extOID)

	// Inject a fake pg_depend entry that simulates an OID collision:
	// - objid = table's OID (collision!)
	// - classid = pg_proc (as if it were a function, not a table)
	// - deptype = 'e' (extension dependency)
	// This simulates the scenario where a table's OID matches an extension function's OID
	_, err = db.DB().Exec(`
		INSERT INTO pg_depend (classid, objid, objsubid, refclassid, refobjid, refobjsubid, deptype)
		VALUES ($1, $2, 0, $3, $4, 0, 'e')
	`, pgProcClassID, tableOID, pgExtensionClassID, extOID)
	require.NoError(t, err, "Failed to inject fake pg_depend entry - need superuser privileges")

	t.Log("Injected fake pg_depend entry simulating OID collision")

	// Verify the fake entry exists
	var fakeEntryExists bool
	err = db.DB().QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM pg_depend
			WHERE objid = $1 AND classid = $2 AND deptype = 'e'
		)
	`, tableOID, pgProcClassID).Scan(&fakeEntryExists)
	require.NoError(t, err)
	require.True(t, fakeEntryExists, "Fake pg_depend entry should exist")

	// Verify that a query without classid check would incorrectly see our table
	// as extension-dependent, while the actual ExportDDLs (with classid check) works correctly
	var queryWithoutClassidExcludes bool
	err = db.DB().QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM pg_depend d
			WHERE d.objid = $1 AND d.deptype = 'e'
		)
	`, tableOID).Scan(&queryWithoutClassidExcludes)
	require.NoError(t, err)

	t.Logf("Query without classid check would exclude table: %v", queryWithoutClassidExcludes)
	assert.True(t, queryWithoutClassidExcludes, "Query without classid should see fake extension dependency")

	// Verify ExportDDLs correctly includes the table despite the fake pg_depend entry
	db.SetGeneratorConfig(database.GeneratorConfig{
		LegacyIgnoreQuotes: true,
	})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)

	t.Logf("Exported DDL contains collision_victim: %v", strings.Contains(exported, "collision_victim"))

	assert.Contains(t, exported, "collision_victim",
		"Table should be exported despite fake pg_depend entry with different classid")

	// Clean up the fake dependency
	_, _ = db.DB().Exec(`
		DELETE FROM pg_depend
		WHERE objid = $1 AND classid = $2 AND deptype = 'e'
	`, tableOID, pgProcClassID)
}

// TestExtensionOIDCollisionForViews verifies that views are correctly exported
// even when a fake extension dependency with a different classid exists.
func TestExtensionOIDCollisionForViews(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	// Create a user view
	_, err := db.DB().Exec("CREATE TABLE view_base (id int)")
	require.NoError(t, err)
	_, err = db.DB().Exec("CREATE VIEW collision_victim_view AS SELECT * FROM view_base")
	require.NoError(t, err)

	// Get the view's OID
	var viewOID int64
	err = db.DB().QueryRow(`
		SELECT c.oid FROM pg_class c
		JOIN pg_namespace n ON c.relnamespace = n.oid
		WHERE c.relname = 'collision_victim_view' AND n.nspname = 'public'
	`).Scan(&viewOID)
	require.NoError(t, err)

	// Get pg_proc's classid and extension info
	var pgProcClassID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_class WHERE relname = 'pg_proc'`).Scan(&pgProcClassID)
	require.NoError(t, err)

	_, err = db.DB().Exec("CREATE EXTENSION IF NOT EXISTS pgcrypto")
	require.NoError(t, err)

	var extOID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_extension WHERE extname = 'pgcrypto'`).Scan(&extOID)
	require.NoError(t, err)

	var pgExtensionClassID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_class WHERE relname = 'pg_extension'`).Scan(&pgExtensionClassID)
	require.NoError(t, err)

	// Inject fake dependency
	_, err = db.DB().Exec(`
		INSERT INTO pg_depend (classid, objid, objsubid, refclassid, refobjid, refobjsubid, deptype)
		VALUES ($1, $2, 0, $3, $4, 0, 'e')
	`, pgProcClassID, viewOID, pgExtensionClassID, extOID)
	require.NoError(t, err)

	// Export and verify view is included
	db.SetGeneratorConfig(database.GeneratorConfig{
		LegacyIgnoreQuotes: true,
	})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)

	assert.Contains(t, exported, "collision_victim_view",
		"View should be exported despite fake pg_depend entry with different classid")

	// Cleanup
	_, _ = db.DB().Exec(`DELETE FROM pg_depend WHERE objid = $1 AND classid = $2 AND deptype = 'e'`,
		viewOID, pgProcClassID)
}

// TestExtensionOIDCollisionForFunctions verifies that functions are correctly exported
// even when a fake extension dependency with a different classid exists.
func TestExtensionOIDCollisionForFunctions(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	// Create a user function
	_, err := db.DB().Exec(`
		CREATE FUNCTION collision_victim_func() RETURNS int AS $$
		BEGIN RETURN 1; END;
		$$ LANGUAGE plpgsql
	`)
	require.NoError(t, err)

	// Get the function's OID
	var funcOID int64
	err = db.DB().QueryRow(`
		SELECT p.oid FROM pg_proc p
		JOIN pg_namespace n ON p.pronamespace = n.oid
		WHERE p.proname = 'collision_victim_func' AND n.nspname = 'public'
	`).Scan(&funcOID)
	require.NoError(t, err)

	// Get pg_type's classid (different from pg_proc)
	var pgTypeClassID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_class WHERE relname = 'pg_type'`).Scan(&pgTypeClassID)
	require.NoError(t, err)

	_, err = db.DB().Exec("CREATE EXTENSION IF NOT EXISTS pgcrypto")
	require.NoError(t, err)

	var extOID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_extension WHERE extname = 'pgcrypto'`).Scan(&extOID)
	require.NoError(t, err)

	var pgExtensionClassID int64
	err = db.DB().QueryRow(`SELECT oid FROM pg_class WHERE relname = 'pg_extension'`).Scan(&pgExtensionClassID)
	require.NoError(t, err)

	// Inject fake dependency with pg_type classid (not pg_proc)
	_, err = db.DB().Exec(`
		INSERT INTO pg_depend (classid, objid, objsubid, refclassid, refobjid, refobjsubid, deptype)
		VALUES ($1, $2, 0, $3, $4, 0, 'e')
	`, pgTypeClassID, funcOID, pgExtensionClassID, extOID)
	require.NoError(t, err)

	// Export and verify function is included
	db.SetGeneratorConfig(database.GeneratorConfig{
		LegacyIgnoreQuotes: true,
	})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)

	assert.Contains(t, exported, "collision_victim_func",
		"Function should be exported despite fake pg_depend entry with different classid")

	// Cleanup
	_, _ = db.DB().Exec(`DELETE FROM pg_depend WHERE objid = $1 AND classid = $2 AND deptype = 'e'`,
		funcOID, pgTypeClassID)
}

func TestExportDDLsIncludesColumnComments(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	_, err := db.DB().Exec(`
		CREATE TABLE comment_target (
			id bigint PRIMARY KEY,
			note text
		);
		COMMENT ON COLUMN comment_target.id IS 'identifier';
		COMMENT ON COLUMN comment_target.note IS 'memo';
	`)
	require.NoError(t, err)

	db.SetGeneratorConfig(database.GeneratorConfig{
		LegacyIgnoreQuotes: true,
	})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)

	assert.Contains(t, exported, `COMMENT ON COLUMN "public"."comment_target"."id" IS 'identifier';`)
	assert.Contains(t, exported, `COMMENT ON COLUMN "public"."comment_target"."note" IS 'memo';`)
}

// A query must not read rows while it makes another query: the rows hold a connection, and with
// dump_concurrency: 1 the pool has no other, so the export would wait forever.
func TestExportDDLsOnOneConnection(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	_, err := db.DB().Exec(`
		CREATE TABLE users (
			id bigint PRIMARY KEY,
			name text
		);
		COMMENT ON TABLE users IS 'users';
		CREATE VIEW user_names AS SELECT name FROM users;
		CREATE MATERIALIZED VIEW user_ids AS SELECT id FROM users;
		CREATE INDEX user_ids_id ON user_ids (id);
	`)
	require.NoError(t, err)

	export := func(dumpConcurrency int) string {
		config := db.GetConfig()
		config.DumpConcurrency = dumpConcurrency
		d, err := NewDatabase(config)
		require.NoError(t, err)
		defer d.Close()
		d.SetGeneratorConfig(database.GeneratorConfig{
			LegacyIgnoreQuotes: true,
			ManagedRoles:       []string{"postgres"},
		})
		exported, err := d.ExportDDLs()
		require.NoError(t, err)
		return exported
	}

	exported := export(1)
	assert.Contains(t, exported, `COMMENT ON TABLE "public"."users" IS 'users';`)
	assert.Contains(t, exported, `CREATE VIEW "public"."user_names" AS`)
	assert.Contains(t, exported, `CREATE INDEX user_ids_id ON public.user_ids USING btree (id);`)
	assert.Equal(t, exported, export(0))
}

// Helper functions

func setupTestDatabase(t *testing.T) *PostgresDatabase {
	t.Helper()

	host := "127.0.0.1"
	if h := os.Getenv("PGHOST"); h != "" {
		host = h
	}

	port := 5432
	if p := os.Getenv("PGPORT"); p != "" {
		if pInt, err := strconv.Atoi(p); err == nil {
			port = pInt
		}
	}

	user := "postgres"
	if u := os.Getenv("PGUSER"); u != "" {
		user = u
	}

	password := os.Getenv("PGPASSWORD")
	sslMode := "disable"
	if s := os.Getenv("PGSSLMODE"); s != "" {
		sslMode = s
	}

	dbName := "psqldef_database_test"

	// Connect to postgres database to recreate test database
	adminDSN := fmt.Sprintf("postgres://%s:%s@%s:%d/postgres?sslmode=%s",
		user, password, host, port, sslMode)
	adminDB, err := sql.Open("postgres", adminDSN)
	require.NoError(t, err)

	_, _ = adminDB.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
	_, err = adminDB.Exec(fmt.Sprintf("CREATE DATABASE %s", dbName))
	require.NoError(t, err)
	adminDB.Close()

	// Connect to test database
	db, err := NewDatabase(database.Config{
		User:     user,
		Password: password,
		Host:     host,
		Port:     port,
		DbName:   dbName,
		SslMode:  sslMode,
	})
	require.NoError(t, err)

	return db.(*PostgresDatabase)
}

func TestExportCheckConstraintDef(t *testing.T) {
	assert.Equal(t, "CHECK (status = 'ready')", exportCheckConstraintDef("CHECK (status = 'ready') NOT VALID"))
	assert.Equal(t, "CHECK (status = 'ready')", exportCheckConstraintDef("CHECK (status = 'ready')"))
	assert.Equal(t,
		"CHECK (start_at > time '09:00:00')",
		exportCheckConstraintDef("CHECK (start_at > '09:00:00'::time without time zone) NOT VALID"),
	)
}

func TestExportOmitsNotValidCheck(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	_, err := db.DB().Exec(`
		CREATE TABLE work_orders (scheduling_status text);
		ALTER TABLE work_orders ADD CONSTRAINT work_orders_scheduling_status_check
			CHECK (scheduling_status = ANY (ARRAY['ready', 'booked'])) NOT VALID;
	`)
	require.NoError(t, err)

	db.SetGeneratorConfig(database.GeneratorConfig{LegacyIgnoreQuotes: true})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)
	assert.NotContains(t, exported, "NOT VALID")
	assert.Contains(t, exported, "work_orders_scheduling_status_check")

	_, err = database.NewParser(parser.ParserModePostgres).Parse(exported)
	require.NoError(t, err)
}

func TestExportOmitsNotValidDomainCheck(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	_, err := db.DB().Exec(`
		CREATE DOMAIN positive_int AS integer;
		ALTER DOMAIN positive_int ADD CONSTRAINT positive_int_check CHECK (VALUE > 0) NOT VALID;
	`)
	require.NoError(t, err)

	db.SetGeneratorConfig(database.GeneratorConfig{LegacyIgnoreQuotes: true})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)
	assert.NotContains(t, exported, "NOT VALID")

	_, err = database.NewParser(parser.ParserModePostgres).Parse(exported)
	require.NoError(t, err)
}

func TestExportTargetSchemaSkipsOtherSchemas(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()

	_, err := db.DB().Exec(`
		CREATE SCHEMA kept;
		CREATE SCHEMA other;
		CREATE TABLE kept.widgets (id bigint);
		CREATE TABLE other.widgets (id bigint);
	`)
	require.NoError(t, err)

	db.SetGeneratorConfig(database.GeneratorConfig{
		LegacyIgnoreQuotes: true,
		TargetSchema:       []string{"kept"},
	})
	exported, err := db.ExportDDLs()
	require.NoError(t, err)
	assert.Contains(t, exported, `CREATE SCHEMA "kept";`)
	assert.NotContains(t, exported, `CREATE SCHEMA "other"`)
	assert.Contains(t, exported, `CREATE TABLE "kept"."widgets"`)
	assert.NotContains(t, exported, `"other"."widgets"`)
}

func TestSplitInlineChecks(t *testing.T) {
	check := func(name, column string) CheckConstraint {
		return CheckConstraint{Name: name, Definition: "CHECK (" + name + ")", column: column}
	}

	cases := []struct {
		name        string
		checks      []CheckConstraint
		wantInline  map[string]CheckConstraint
		wantInTable []CheckConstraint
	}{
		{
			name:        "no checks",
			checks:      nil,
			wantInline:  map[string]CheckConstraint{},
			wantInTable: nil,
		},
		{
			name:        "one check per column goes inline",
			checks:      []CheckConstraint{check("a_chk", "a"), check("b_chk", "b")},
			wantInline:  map[string]CheckConstraint{"a": check("a_chk", "a"), "b": check("b_chk", "b")},
			wantInTable: nil,
		},
		{
			name:        "several checks on one column all go to table constraints in order",
			checks:      []CheckConstraint{check("b_max", "b"), check("a_chk", "a"), check("b_min", "b")},
			wantInline:  map[string]CheckConstraint{"a": check("a_chk", "a")},
			wantInTable: []CheckConstraint{check("b_max", "b"), check("b_min", "b")},
		},
		{
			name:        "checks without a single column go to table constraints even when alone",
			checks:      []CheckConstraint{check("ab_chk", ""), check("a_chk", "a")},
			wantInline:  map[string]CheckConstraint{"a": check("a_chk", "a")},
			wantInTable: []CheckConstraint{check("ab_chk", "")},
		},
		{
			name:        "several checks without a single column do not affect inline checks",
			checks:      []CheckConstraint{check("ab_chk", ""), check("a_chk", "a"), check("true_chk", "")},
			wantInline:  map[string]CheckConstraint{"a": check("a_chk", "a")},
			wantInTable: []CheckConstraint{check("ab_chk", ""), check("true_chk", "")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInline, gotInTable := splitInlineChecks(tc.checks)
			assert.Equal(t, tc.wantInline, gotInline)
			assert.Equal(t, tc.wantInTable, gotInTable)
		})
	}
}

// sessionSetupConn is a driver connection whose SET check_function_bodies fails with setErr
// and whose other statements succeed and are recorded.
type sessionSetupConn struct {
	setErr   error
	executed *[]string
}

func (c sessionSetupConn) Prepare(string) (driver.Stmt, error) { panic("unreachable") }
func (c sessionSetupConn) Close() error                        { return nil }
func (c sessionSetupConn) Begin() (driver.Tx, error)           { panic("unreachable") }

func (c sessionSetupConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(query, "SET check_function_bodies") {
		if c.setErr != nil {
			return nil, c.setErr
		}
		return driver.ResultNoRows, nil
	}
	*c.executed = append(*c.executed, query)
	return driver.ResultNoRows, nil
}

type sessionSetupConnector struct{ conn sessionSetupConn }

func (c sessionSetupConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }
func (c sessionSetupConnector) Driver() driver.Driver                        { panic("unreachable") }

func runDDLsWithSetError(t *testing.T, setErr error) ([]string, error) {
	var executed []string
	db := sql.OpenDB(sessionSetupConnector{sessionSetupConn{setErr: setErr, executed: &executed}})
	t.Cleanup(func() { db.Close() })
	d := &PostgresDatabase{db: db, config: database.Config{DisableDdlTransaction: true}}
	err := database.RunDDLs(d, []string{"CREATE TABLE t (id int)"}, "", "", database.NullLogger{})
	return executed, err
}

func TestRunDDLsIgnoresUnsupportedCheckFunctionBodies(t *testing.T) {
	executed, err := runDDLsWithSetError(t, &pq.Error{Code: pqerror.FeatureNotSupported})
	require.NoError(t, err)
	assert.Equal(t, []string{"CREATE TABLE t (id int)"}, executed)
}

func TestRunDDLsStopsWhenSessionSetupFails(t *testing.T) {
	executed, err := runDDLsWithSetError(t, &pq.Error{Code: pqerror.InsufficientPrivilege})
	var pqErr *pq.Error
	require.ErrorAs(t, err, &pqErr)
	assert.Equal(t, pqerror.InsufficientPrivilege, pqErr.Code)
	assert.Empty(t, executed)
}
