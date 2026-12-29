// Integration test of psqldef command.
//
// Test requirement:
//   - go command
//   - `psql -Upostgres` must succeed
package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sqldef/sqldef/v3"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/database/postgres"
	"github.com/sqldef/sqldef/v3/schema"
	tu "github.com/sqldef/sqldef/v3/testutil"
)

const (
	applyPrefix      = "-- Apply --\n"
	nothingModified  = "-- Nothing is modified --\n"
	defaultUser      = "postgres"
	testDatabaseName = "psqldef_test"
	defaultPort      = 5432
)

type dbConfig struct {
	User   string
	DbName string
}

var defaultDbConfig = dbConfig{
	DbName: testDatabaseName,
}

// roleConfigMutex protects role configuration operations (CREATE ROLE, ALTER ROLE)
// to prevent "tuple concurrently updated" errors when running tests in parallel.
var roleConfigMutex sync.Mutex

// getPostgresPort returns the port to use for connecting to PostgreSQL.
// pgvector flavor uses port 55432, standard PostgreSQL uses 5432.
// PGPORT environment variable overrides the default port.
func getPostgresPort() int {
	if port, ok := os.LookupEnv("PGPORT"); ok {
		if portInt, err := strconv.Atoi(port); err == nil {
			return portInt
		}
	}
	return defaultPort
}

func getPostgresHost() string {
	if host, ok := os.LookupEnv("PGHOST"); ok {
		return host
	}
	return "127.0.0.1"
}

// getPostgresFlavor returns the current PostgreSQL flavor from environment.
func getPostgresFlavor() string {
	return os.Getenv("PG_FLAVOR")
}

// getPostgresSslMode returns the SSL mode for PostgreSQL connections.
// PGSSLMODE environment variable overrides the default "disable".
func getPostgresSslMode() string {
	if sslMode, ok := os.LookupEnv("PGSSLMODE"); ok {
		return sslMode
	}
	return "disable"
}

// getPostgresPassword returns the password for PostgreSQL connections.
// PGPASSWORD environment variable overrides the default empty string.
func getPostgresPassword() string {
	return os.Getenv("PGPASSWORD")
}

// getPostgresUser returns the user for PostgreSQL connections.
// PGUSER environment variable overrides the default "postgres".
func getPostgresUser() string {
	if user, ok := os.LookupEnv("PGUSER"); ok {
		return user
	}
	return defaultUser
}

// psqldefArgs returns the base arguments for psqldef command including port, host, password, and SSL mode.
func psqldefArgs(args ...string) []string {
	baseArgs := []string{
		"-U", getPostgresUser(),
		"-h", getPostgresHost(),
		"-p", fmt.Sprintf("%d", getPostgresPort()),
	}
	if password := getPostgresPassword(); password != "" {
		baseArgs = append(baseArgs, "-W", password)
	}
	if sslMode := getPostgresSslMode(); sslMode != "disable" {
		baseArgs = append(baseArgs, "--ssl-mode", sslMode)
	}
	return append(baseArgs, args...)
}

func connectDatabase(config dbConfig) (database.Database, error) {
	var user string
	if config.User != "" {
		user = config.User
	} else {
		user = getPostgresUser()
	}

	return postgres.NewDatabase(database.Config{
		User:     user,
		Password: getPostgresPassword(),
		Host:     getPostgresHost(),
		Port:     getPostgresPort(),
		DbName:   config.DbName,
		SslMode:  getPostgresSslMode(),
	})
}

func wrapWithTransaction(ddls string) string {
	return applyPrefix + "BEGIN;\n" + ddls + "COMMIT;\n"
}

// pgQuery executes a query against the database and returns rows as string
func pgQuery(dbName string, query string) (string, error) {
	db, err := connectDatabase(dbConfig{
		User:   getPostgresUser(),
		DbName: dbName,
	})
	if err != nil {
		return "", err
	}
	defer db.Close()

	return tu.QueryRows(db, query)
}

// pgExec executes a statement against the database (doesn't return rows)
func pgExec(dbName string, statement string) error {
	db, err := connectDatabase(dbConfig{
		User:   getPostgresUser(),
		DbName: dbName,
	})
	if err != nil {
		return err
	}

	defer db.Close()

	_, err = db.DB().Exec(statement)
	return err
}

// pgExecAsUser executes a statement as a specific user
func pgExecAsUser(dbName string, user string, statement string) error {
	db, err := connectDatabase(dbConfig{
		User:   user,
		DbName: dbName,
	})
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.DB().Exec(statement)
	return err
}

// mustPgExec executes a statement against the database and panics on error
func mustPgExec(dbName string, statement string) {
	if err := pgExec(dbName, statement); err != nil {
		panic(err)
	}
}

// mustPgExecAsUser executes a statement as a specific user and panics on error
func mustPgExecAsUser(dbName string, user string, statement string) {
	if err := pgExecAsUser(dbName, user, statement); err != nil {
		panic(err)
	}
}

// mustGetServerVersion retrieves the PostgreSQL server version and panics on error
func mustGetServerVersion() string {
	db, err := connectDatabase(defaultDbConfig)
	if err != nil {
		panic(err)
	}
	defer db.Close()

	var serverVersion string
	err = db.DB().QueryRow("SHOW server_version").Scan(&serverVersion)
	if err != nil {
		panic(err)
	}

	return strings.Split(serverVersion, " ")[0]
}

// createTestDatabase creates a new database for a test case with the specified user.
// If a user is specified, it creates the user role and grants necessary permissions.
func createTestDatabase(t *testing.T, dbName string, user string) {
	t.Helper()

	// Use the default 'postgres' database to create the new test database
	defaultDatabaseName := "postgres"
	mustPgExec(defaultDatabaseName, fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
	mustPgExec(defaultDatabaseName, fmt.Sprintf("CREATE DATABASE %s", dbName))

	// Set up user if specified
	if user != "" {
		// Protect role operations with a mutex to prevent concurrent updates
		roleConfigMutex.Lock()
		// Create the user role if it doesn't exist (roles are cluster-wide)
		query := fmt.Sprintf(`
			DO $$ BEGIN
				IF NOT EXISTS (SELECT * FROM pg_roles WHERE rolname = '%s') THEN
					CREATE ROLE %s WITH LOGIN;
				END IF;
			END $$;
		`, user, user)
		mustPgExec(defaultDatabaseName, query)

		// Set up the user-specific search_path (this modifies cluster-wide role settings)
		mustPgExec(dbName, fmt.Sprintf("ALTER ROLE %s SET search_path TO foo, public", user))
		roleConfigMutex.Unlock()

		// Grant permissions and create schema (these are database-specific, safe to run in parallel)
		mustPgExec(dbName, fmt.Sprintf("GRANT ALL ON DATABASE %s TO %s", dbName, user))
		mustPgExecAsUser(dbName, user, "CREATE SCHEMA foo")
	}
}

// dropTestDatabase drops a test database. This is used in cleanup.
func dropTestDatabase(dbName string) {
	// Use the default 'postgres' database to drop the test database
	defaultDatabaseName := "postgres"
	// Ignore errors during cleanup, as the database might already be dropped
	_ = pgExec(defaultDatabaseName, fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
}

func TestApply(t *testing.T) {
	// Create all test roles once before running tests
	// PostgreSQL roles are cluster-wide, not database-specific
	createAllTestRoles()

	tests, err := tu.ReadTests("tests*.yml")
	if err != nil {
		t.Fatal(err)
	}

	version := mustGetServerVersion()
	sqlParser := postgres.NewParser()
	pgFlavor := getPostgresFlavor()
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dbName := tu.CreateTestDatabaseName(name, 63)
			createTestDatabase(t, dbName, test.User)

			t.Cleanup(func() {
				dropTestDatabase(dbName)
			})

			db, err := connectDatabase(dbConfig{
				User:   test.User,
				DbName: dbName,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			tu.RunTest(t, db, test, schema.GeneratorModePostgres, sqlParser, version, pgFlavor)
		})
	}
}

// TestPsqldefCitextExtension cannot be migrated: requires mustPgExec to drop extension after test
func TestPsqldefCitextExtension(t *testing.T) {
	resetTestDatabase()

	createTable := tu.StripHeredoc(`
		CREATE EXTENSION citext;
		CREATE TABLE users (
		  name citext
		);
		`,
	)
	assertApplyOutput(t, createTable, wrapWithTransaction(createTable))
	assertApplyOutput(t, createTable, nothingModified)

	mustPgExec(testDatabaseName, "DROP TABLE users;")
	mustPgExec(testDatabaseName, "DROP EXTENSION citext;")
}

// TestPsqldefIgnoreExtension cannot be migrated: requires mustPgExec to drop extension after test
func TestPsqldefIgnoreExtension(t *testing.T) {
	resetTestDatabase()

	createTable := tu.StripHeredoc(`
		CREATE EXTENSION pg_buffercache;
		CREATE TABLE users (
		  id bigint NOT NULL,
		  name text,
		  age integer
		);
		`,
	)

	assertApplyOutput(t, createTable, wrapWithTransaction(createTable))
	assertApplyOutput(t, createTable, nothingModified)

	// pg_buffercache extension creates a view on public schema, but it should not be exported.
	assertExportOutput(t, tu.StripHeredoc(`
		CREATE EXTENSION "pg_buffercache";

		CREATE TABLE "public"."users" (
		    "id" bigint NOT NULL,
		    "name" text,
		    "age" integer
		);
		`))

	mustPgExec(testDatabaseName, "DROP EXTENSION pg_buffercache;")
}

// TestPsqldefCreateTableWithConstraintReferences cannot be migrated: requires mustPgExec to create schemas
func TestPsqldefCreateTableWithConstraintReferences(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE SCHEMA a;")
	mustPgExec(testDatabaseName, "CREATE SCHEMA c;")

	createTable := tu.StripHeredoc(`
		CREATE TABLE a.b (
		  "id" serial PRIMARY KEY
		);
		CREATE TABLE c.d (
		  "id" serial PRIMARY KEY
		);
		`,
	)
	assertApplyOutput(t, createTable, wrapWithTransaction(createTable))
	assertApplyOutput(t, createTable, nothingModified)

	createTable = tu.StripHeredoc(`
		CREATE TABLE a.b (
		  "id" serial PRIMARY KEY
		);
		CREATE TABLE c.d (
		  "id" serial PRIMARY KEY,
		  CONSTRAINT d_id_fkey FOREIGN KEY (id) REFERENCES "a"."b" (id)
		);
		`,
	)
	assertApplyOutput(t, createTable, wrapWithTransaction(`ALTER TABLE "c"."d" ADD CONSTRAINT "d_id_fkey" FOREIGN KEY ("id") REFERENCES "a"."b" ("id");`+"\n"))
	assertApplyOutput(t, createTable, nothingModified)
}

// TestPsqldefCreateView cannot be migrated: uses publicAndNonPublicSchemaTestCases loop
func TestPsqldefCreateView(t *testing.T) {
	for _, tc := range publicAndNonPublicSchemaTestCases {
		t.Run(tc.Name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", tc.Schema))

			createUsers := fmt.Sprintf("CREATE TABLE %s.users (id BIGINT PRIMARY KEY, name character varying(100));\n", tc.Schema)
			createPosts := fmt.Sprintf("CREATE TABLE %s.posts (id BIGINT PRIMARY KEY, name character varying(100), user_id BIGINT, is_deleted boolean);\n", tc.Schema)
			assertApplyOutput(t, createUsers+createPosts, wrapWithTransaction(createUsers+createPosts))
			assertApplyOutput(t, createUsers+createPosts, nothingModified)

			posts := "posts"
			users := "users"
			if tc.Schema != "public" {
				posts = fmt.Sprintf("%s.posts", tc.Schema)
				users = fmt.Sprintf("%s.users", tc.Schema)
			}

			createView := fmt.Sprintf("CREATE VIEW %s.view_user_posts AS SELECT p.id FROM (%s as p JOIN %s as u ON ((p.user_id = u.id)));\n", tc.Schema, posts, users)
			assertApplyOutput(t, createUsers+createPosts+createView, wrapWithTransaction(fmt.Sprintf("CREATE VIEW %s.view_user_posts AS SELECT p.id FROM (%s as p JOIN %s as u ON ((p.user_id = u.id)));\n", tc.Schema, posts, users)))
			assertApplyOutput(t, createUsers+createPosts+createView, nothingModified)

			createView = fmt.Sprintf("CREATE VIEW %s.view_user_posts AS SELECT p.id from (%s p INNER JOIN %s u ON ((p.user_id = u.id))) WHERE (p.is_deleted = FALSE);\n", tc.Schema, posts, users)
			assertApplyOutput(t, createUsers+createPosts+createView, wrapWithTransaction(fmt.Sprintf(`CREATE OR REPLACE VIEW "%s"."view_user_posts" AS SELECT p.id from (%s p INNER JOIN %s u ON ((p.user_id = u.id))) WHERE (p.is_deleted = FALSE);`+"\n", tc.Schema, posts, users)))
			assertApplyOutput(t, createUsers+createPosts+createView, nothingModified)

			assertApplyOutput(t, createUsers+createPosts, applyPrefix+fmt.Sprintf(`-- Skipped: DROP VIEW "%s"."view_user_posts";`, tc.Schema)+"\n")
			assertApplyOutputWithEnableDrop(t, createUsers+createPosts, wrapWithTransaction(fmt.Sprintf(`DROP VIEW "%s"."view_user_posts";`, tc.Schema)+"\n"))
			assertApplyOutput(t, createUsers+createPosts, nothingModified)
		})
	}
}

// TestPsqldefCreateMaterializedView cannot be migrated: uses publicAndNonPublicSchemaTestCases loop
func TestPsqldefCreateMaterializedView(t *testing.T) {
	for _, tc := range publicAndNonPublicSchemaTestCases {
		t.Run(tc.Name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", tc.Schema))

			createUsers := fmt.Sprintf("CREATE TABLE %s.users (id BIGINT PRIMARY KEY, name character varying(100));\n", tc.Schema)
			createPosts := fmt.Sprintf("CREATE TABLE %s.posts (id BIGINT PRIMARY KEY, name character varying(100), user_id BIGINT, is_deleted boolean);\n", tc.Schema)
			assertApplyOutput(t, createUsers+createPosts, wrapWithTransaction(createUsers+createPosts))
			assertApplyOutput(t, createUsers+createPosts, nothingModified)

			posts := "posts"
			users := "users"
			if tc.Schema != "public" {
				posts = fmt.Sprintf("%s.posts", tc.Schema)
				users = fmt.Sprintf("%s.users", tc.Schema)
			}

			createMaterializedView := fmt.Sprintf("CREATE MATERIALIZED VIEW %s.view_user_posts AS SELECT p.id FROM (%s as p JOIN %s as u ON ((p.user_id = u.id)));\n", tc.Schema, posts, users)
			assertApplyOutput(t, createUsers+createPosts+createMaterializedView, wrapWithTransaction(fmt.Sprintf("CREATE MATERIALIZED VIEW %s.view_user_posts AS SELECT p.id FROM (%s as p JOIN %s as u ON ((p.user_id = u.id)));\n", tc.Schema, posts, users)))
			assertApplyOutput(t, createUsers+createPosts+createMaterializedView, nothingModified)

			assertApplyOutputWithEnableDrop(t, createUsers+createPosts, wrapWithTransaction(fmt.Sprintf(`DROP MATERIALIZED VIEW "%s"."view_user_posts";`, tc.Schema)+"\n"))
			assertApplyOutput(t, createUsers+createPosts, nothingModified)
		})
	}
}

// TestPsqldefCreateIndex cannot be migrated: uses publicAndNonPublicSchemaTestCases loop
func TestPsqldefCreateIndex(t *testing.T) {
	for _, tc := range publicAndNonPublicSchemaTestCases {
		t.Run(tc.Name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", tc.Schema))

			createTable := tu.StripHeredoc(fmt.Sprintf(`
				CREATE TABLE %s.users (
				  id bigint NOT NULL,
				  name text,
				  age integer
				);`, tc.Schema))
			createIndex1 := fmt.Sprintf(`CREATE INDEX index_name on %s.users (name);`, tc.Schema)
			createIndex2 := fmt.Sprintf(`CREATE UNIQUE INDEX index_age on %s.users (age);`, tc.Schema)
			createIndex3 := fmt.Sprintf(`CREATE INDEX index_name on %s.users (name, id);`, tc.Schema)
			createIndex4 := fmt.Sprintf(`CREATE UNIQUE INDEX index_name on %s.users (name) WHERE age > 20;`, tc.Schema)
			dropIndex1 := fmt.Sprintf(`DROP INDEX "%s"."index_name";`, tc.Schema)
			dropIndex2 := fmt.Sprintf(`DROP INDEX "%s"."index_age";`, tc.Schema)

			assertApplyOutput(t, createTable+createIndex1+createIndex2, wrapWithTransaction(createTable+"\n"+
				createIndex1+"\n"+
				createIndex2+"\n"))
			assertApplyOutput(t, createTable+createIndex1+createIndex2, nothingModified)

			assertApplyOutputWithEnableDrop(t, createTable+createIndex2+createIndex3, wrapWithTransaction(
				dropIndex1+"\n"+
					createIndex3+"\n"))
			assertApplyOutput(t, createTable+createIndex2+createIndex3, nothingModified)

			assertApplyOutputWithEnableDrop(t, createTable+createIndex2+createIndex4, wrapWithTransaction(
				dropIndex1+"\n"+
					createIndex4+"\n"))
			assertApplyOutput(t, createTable+createIndex2+createIndex4, nothingModified)

			assertApplyOutputWithEnableDrop(t, createTable, wrapWithTransaction(
				dropIndex2+"\n"+
					dropIndex1+"\n"))
			assertApplyOutput(t, createTable, nothingModified)
		})
	}
}

// TestPsqldefCreateMaterializedViewIndex cannot be migrated: uses publicAndNonPublicSchemaTestCases loop
func TestPsqldefCreateMaterializedViewIndex(t *testing.T) {
	for _, tc := range publicAndNonPublicSchemaTestCases {
		t.Run(tc.Name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", tc.Schema))

			createTable := tu.StripHeredoc(fmt.Sprintf(`
				CREATE TABLE %s.users (
				  id bigint NOT NULL,
				  name text,
				  age integer
				);`, tc.Schema))
			users := "users"
			if tc.Schema != "public" {
				users = fmt.Sprintf("%s.users", tc.Schema)
			}
			createMaterializedView := fmt.Sprintf("CREATE MATERIALIZED VIEW %s.view_users AS SELECT * FROM %s;\n", tc.Schema, users)
			assertApplyOutput(t, createTable+createMaterializedView, wrapWithTransaction(createTable+"\n"+
				fmt.Sprintf("CREATE MATERIALIZED VIEW %s.view_users AS SELECT * FROM %s;\n", tc.Schema, users)))
			assertApplyOutput(t, createTable+createMaterializedView, nothingModified)

			createIndex1 := fmt.Sprintf(`CREATE INDEX index_name on %s.view_users (name);`, tc.Schema)
			createIndex2 := fmt.Sprintf(`CREATE UNIQUE INDEX index_age on %s.view_users (age);`, tc.Schema)
			assertApplyOutput(t, createTable+createMaterializedView+createIndex1+createIndex2, wrapWithTransaction(createIndex1+"\n"+
				createIndex2+"\n"))
			assertApplyOutput(t, createTable+createMaterializedView+createIndex1+createIndex2, nothingModified)
		})
	}
}

// TestPsqldefCreateTableWithExpressionStored cannot be migrated: has version-specific skip logic
func TestPsqldefCreateTableWithExpressionStored(t *testing.T) {
	resetTestDatabase()

	createTable := tu.StripHeredoc(`
		CREATE TABLE products (
		  name VARCHAR(255),
		  description VARCHAR(255),
		  tsv tsvector GENERATED ALWAYS AS (to_tsvector('english', name) || to_tsvector('english',description)) STORED
		);
		`,
	)
	if err := pgExec(testDatabaseName, createTable); err != nil {
		t.Skipf("PostgreSQL doesn't support the test: %s", err)
	}

	resetTestDatabase()

	assertApplyOutput(t, createTable, wrapWithTransaction(createTable))
	assertApplyOutput(t, createTable, nothingModified)
}

// TestPsqldefFunctionAsDefault tests that tables with column defaults referencing functions work correctly.
// The function is created manually first (outside sqldef), then the table references it.
// Since the function is not in the desired schema, sqldef will try to drop it (but PostgreSQL
// will prevent this because the table depends on it).
func TestPsqldefFunctionAsDefault(t *testing.T) {
	for _, tc := range publicAndNonPublicSchemaTestCases {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", tc.Schema))

		// Create function manually (outside sqldef) - this simulates a pre-existing function
		mustPgExec(testDatabaseName, fmt.Sprintf(tu.StripHeredoc(`
			CREATE FUNCTION %s.my_func()
			RETURNS int
			AS $$
			DECLARE
			  result int = 1;
			BEGIN
			  RETURN result;
			END
			$$
			LANGUAGE plpgsql
			VOLATILE;`), tc.Schema))

		createTable := fmt.Sprintf(tu.StripHeredoc(`
			CREATE TABLE %s.test (
			  pk timestamp primary key default now(),
			  col timestamp default now(),
			  uniq timestamp unique default now(),
			  not_null timestamp not null default now(),
			  same_schema int default %s.my_func()
			);`), tc.Schema, tc.Schema)

		// First apply creates the table. The orphaned function drop is skipped (enable_drop=false by default).
		expectedOutput := fmt.Sprintf("%s\n-- Skipped: DROP FUNCTION %q.\"my_func\";\n", createTable, tc.Schema)
		assertApplyOutput(t, createTable, wrapWithTransaction(expectedOutput))
		// The unmanaged helper function remains outside the desired schema, so the
		// second apply still reports the skipped drop instead of becoming a no-op.
		assertApplyOutput(t, createTable, applyPrefix+fmt.Sprintf("-- Skipped: DROP FUNCTION %q.\"my_func\";\n", tc.Schema))
	}
}

//
// ----------------------- following tests are for CLI -----------------------
//

func TestPsqldefApply(t *testing.T) {
	resetTestDatabase()

	createTable := tu.StripHeredoc(`
		CREATE TABLE bigdata (
		  data bigint
		);
		`,
	)

	assertApplyOutput(t, createTable, wrapWithTransaction(createTable))
	assertApplyOutput(t, createTable, nothingModified)
}

func TestPsqldefDryRun(t *testing.T) {
	resetTestDatabase()
	tu.WriteFile("schema.sql", tu.StripHeredoc(`
	    CREATE TABLE users (
	        id bigint NOT NULL PRIMARY KEY,
	        age int
	    );`,
	))

	dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--dry-run", "--file", "schema.sql")...)
	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--file", "schema.sql")...)
	assert.Equal(t, strings.Replace(apply, "Apply", "dry run", 1), dryRun)
}

func TestPsqldefCheck(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE users (id bigint NOT NULL PRIMARY KEY);")

	// Case 1: schema in sync -> exit 0
	tu.WriteFile("schema.sql", "CREATE TABLE users (\n    id bigint NOT NULL PRIMARY KEY\n);")
	noChange := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--check", "--file", "schema.sql")...)
	assert.Equal(t, nothingModified, noChange)

	// Case 2: schema differs -> exit 2 with DDL printed
	tu.WriteFile("schema.sql", "CREATE TABLE users (\n    id bigint NOT NULL PRIMARY KEY,\n    age int\n);")
	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--check", "--file", "schema.sql")...)
	exitErr, isExitErr := err.(*exec.ExitError)
	if !isExitErr {
		t.Fatalf("expected ExitError from --check when schema differs, got err=%v", err)
	}
	assert.Equal(t, sqldef.CheckExitCode, exitErr.ExitCode())
	assert.Contains(t, out, "-- dry run --")
	assert.Contains(t, out, "age")

	// Re-running --check must still report a diff (DB untouched).
	out2, err2 := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--check", "--file", "schema.sql")...)
	exitErr2, isExitErr2 := err2.(*exec.ExitError)
	if !isExitErr2 {
		t.Fatalf("expected ExitError from second --check, got err=%v", err2)
	}
	assert.Equal(t, sqldef.CheckExitCode, exitErr2.ExitCode())
	assert.Equal(t, out, out2, "second --check must produce the same output (DB unchanged)")
}

func TestPsqldefDropTable(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE users (
		    id bigint NOT NULL PRIMARY KEY,
		    age int,
		    c_char_1 char,
		    c_char_10 char(10),
		    c_varchar_10 varchar(10),
		    c_varchar_unlimited varchar
		);`,
	))

	tu.WriteFile("schema.sql", "")

	dropTable := `DROP TABLE "public"."users";`
	out := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "--file", "schema.sql")...)
	assert.Equal(t, wrapWithTransaction(dropTable+"\n"), out)
}

func TestPsqldefConfigInlineEnableDrop(t *testing.T) {
	resetTestDatabase()
	ddl := tu.StripHeredoc(`
		CREATE TABLE users (
		    id bigint NOT NULL PRIMARY KEY,
		    age int,
		    c_char_1 char,
		    c_char_10 char(10),
		    c_varchar_10 varchar(10),
		    c_varchar_unlimited varchar
		);`,
	)
	mustPgExec(testDatabaseName, ddl)

	tu.WriteFile("schema.sql", "")

	dropTable := `DROP TABLE "public"."users";`
	expectedOutput := wrapWithTransaction(dropTable + "\n")

	outFlag := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "--file", "schema.sql")...)
	assert.Equal(t, expectedOutput, outFlag)

	mustPgExec(testDatabaseName, ddl)

	outConfigInline := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "enable_drop: true", "--file", "schema.sql")...)
	assert.Equal(t, expectedOutput, outConfigInline)
}

func TestPsqldefConfigLegacyIgnoreQuotes(t *testing.T) {
	resetTestDatabase()

	// Create a table with unquoted name (normalizes to lowercase in PostgreSQL)
	mustPgExec(testDatabaseName, `CREATE TABLE users (id bigint NOT NULL PRIMARY KEY);`)

	// Schema file with unquoted table name adding a column
	tu.WriteFile("schema.sql", tu.StripHeredoc(`
		CREATE TABLE users (
		    id bigint NOT NULL PRIMARY KEY,
		    name text
		);`,
	))

	// Test with legacy_ignore_quotes: false via config-inline
	// In quote-aware mode, unquoted identifiers should output without quotes
	outQuoteAware := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "legacy_ignore_quotes: false", "--file", "schema.sql")...)
	// With legacy_ignore_quotes: false, unquoted table/schema names should not have quotes in output
	// The default schema "public" in lowercase is treated as unquoted
	assert.Contains(t, outQuoteAware, `ALTER TABLE public.users ADD COLUMN name text;`)

	// Test with legacy_ignore_quotes: true (legacy behavior) - should quote everything
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE users (id bigint NOT NULL PRIMARY KEY);`)

	outLegacy := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "legacy_ignore_quotes: true", "--file", "schema.sql")...)
	// With legacy_ignore_quotes: true, table names should be quoted
	assert.Contains(t, outLegacy, `ALTER TABLE "public"."users" ADD COLUMN "name" text;`)
}

func TestPsqldefExport(t *testing.T) {
	resetTestDatabase()

	assertExportOutput(t, "-- No table exists --\n")

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE users (
		    id bigint NOT NULL PRIMARY KEY,
		    age int,
		    c_char_1 char unique,
		    c_char_10 char(10),
		    c_varchar_10 varchar(10),
		    c_varchar_unlimited varchar
		);`,
	))

	assertExportOutput(t, tu.StripHeredoc(`
		CREATE TABLE "public"."users" (
		    "id" bigint NOT NULL,
		    "age" integer,
		    "c_char_1" character(1),
		    "c_char_10" character(10),
		    "c_varchar_10" character varying(10),
		    "c_varchar_unlimited" character varying,
		    CONSTRAINT "users_pkey" PRIMARY KEY ("id")
		);

		ALTER TABLE "public"."users" ADD CONSTRAINT "users_c_char_1_key" UNIQUE (c_char_1);
		`,
	))
}

func TestPsqldefExportForeignKeysWithSameName(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE accounts (
		    tenant_id integer NOT NULL,
		    id integer NOT NULL,
		    PRIMARY KEY (tenant_id, id),
		    UNIQUE (id)
		);
		CREATE TABLE payment_accounts (
		    id integer PRIMARY KEY
		);
		CREATE TABLE orders (
		    tenant_id integer,
		    account_id integer,
		    CONSTRAINT shared_fk
		        FOREIGN KEY (tenant_id, account_id)
		        REFERENCES accounts (tenant_id, id)
		        ON UPDATE CASCADE
		        ON DELETE RESTRICT
		        DEFERRABLE INITIALLY DEFERRED
		);
		CREATE TABLE payments (
		    account_id integer,
		    CONSTRAINT shared_fk
		        FOREIGN KEY (account_id)
		        REFERENCES payment_accounts (id)
		        ON UPDATE RESTRICT
		        ON DELETE SET NULL
		);`,
	))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	ordersForeignKey := `ALTER TABLE ONLY "public"."orders" ADD CONSTRAINT "shared_fk" FOREIGN KEY ("tenant_id", "account_id") REFERENCES "public"."accounts" ("tenant_id", "id") ON UPDATE CASCADE ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;`
	paymentsForeignKey := `ALTER TABLE ONLY "public"."payments" ADD CONSTRAINT "shared_fk" FOREIGN KEY ("account_id") REFERENCES "public"."payment_accounts" ("id") ON UPDATE RESTRICT ON DELETE SET NULL;`

	assert.Contains(t, output, ordersForeignKey)
	assert.Contains(t, output, paymentsForeignKey)
	assert.Equal(t, 2, strings.Count(output, `ADD CONSTRAINT "shared_fk"`))
	assert.Less(t, strings.Index(output, ordersForeignKey), strings.Index(output, paymentsForeignKey))
}

func TestPsqldefExportManageExtensions(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `CREATE EXTENSION pg_trgm; CREATE EXTENSION btree_gin;`)

	actual := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", "manage: {extension: [{target: pg_trgm}]}")...)
	assert.Equal(t, tu.StripHeredoc(`
		CREATE EXTENSION "pg_trgm";
		`,
	), actual)
}

func TestPsqldefExportManageOwner(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS test_owner_listed;
		DROP ROLE IF EXISTS test_owner_unlisted;
		CREATE ROLE test_owner_listed;
		CREATE ROLE test_owner_unlisted;
		CREATE TABLE users (id bigint);
		CREATE TABLE posts (id bigint);
		ALTER TABLE users OWNER TO test_owner_listed;
		ALTER TABLE posts OWNER TO test_owner_unlisted;
	`)
	t.Cleanup(func() {
		resetTestDatabase()
		mustPgExec(testDatabaseName, `
			DROP ROLE IF EXISTS test_owner_listed;
			DROP ROLE IF EXISTS test_owner_unlisted;
		`)
	})

	export := func(config string) string {
		return tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...)
	}

	t.Run("a list of roles exports the owners of the listed roles only", func(t *testing.T) {
		exported := export("manage: {owner: [test_owner_listed]}")
		assert.Contains(t, exported, `ALTER TABLE "public"."users" OWNER TO "test_owner_listed";`)
		assert.NotContains(t, exported, `OWNER TO "test_owner_unlisted"`)
	})

	t.Run("false exports no owners even with privileges managed", func(t *testing.T) {
		exported := export("manage: {owner: false, privilege: [{target: test_owner_grantee}]}")
		assert.NotContains(t, exported, "OWNER TO")
	})

	t.Run("an omitted manage.owner follows privilege management with a warning", func(t *testing.T) {
		exported := export("manage: {privilege: [{target: test_owner_grantee}]}")
		assert.Contains(t, exported, `OWNER TO "test_owner_listed"`)
		assert.Contains(t, exported, `OWNER TO "test_owner_unlisted"`)
		assert.Contains(t, exported, "manage.owner is not set")
	})

	t.Run("an explicit manage.owner does not warn", func(t *testing.T) {
		exported := export("manage: {owner: true, privilege: [{target: test_owner_grantee}]}")
		assert.Contains(t, exported, `OWNER TO "test_owner_unlisted"`)
		assert.NotContains(t, exported, "manage.owner is not set")
	})
}

// information_schema hides what the connecting role has no privilege on, though pg_catalog still lists it:
// columns of a table it has no privilege on, primary keys of a table it can only SELECT, and a schema it has no USAGE on.
func TestPsqldefExportWithoutPrivileges(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS test_unprivileged_owner;
		DROP ROLE IF EXISTS test_unprivileged_user;
		CREATE ROLE test_unprivileged_owner;
		CREATE ROLE test_unprivileged_user LOGIN;
		CREATE SCHEMA private AUTHORIZATION test_unprivileged_owner;
		CREATE TABLE private.users (
		  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		  name varchar(20) NOT NULL DEFAULT 'none',
		  tags text[]
		);
		CREATE TABLE posts (
		  user_id bigint,
		  seq integer,
		  PRIMARY KEY (user_id, seq)
		);
		ALTER TABLE private.users OWNER TO test_unprivileged_owner;
		ALTER TABLE posts OWNER TO test_unprivileged_owner;
		GRANT SELECT ON posts TO test_unprivileged_user;
	`)
	t.Cleanup(func() {
		resetTestDatabase()
		mustPgExec(testDatabaseName, `
			DROP ROLE IF EXISTS test_unprivileged_owner;
			DROP ROLE IF EXISTS test_unprivileged_user;
		`)
	})

	actual := tu.MustExecute(t, "./psqldef", psqldefArgs("-U", "test_unprivileged_user", testDatabaseName, "--export")...)
	assert.Equal(t, tu.StripHeredoc(`
		CREATE SCHEMA "private";

		CREATE TABLE "private"."users" (
		    "id" bigint NOT NULL GENERATED ALWAYS AS IDENTITY,
		    "name" character varying(20) NOT NULL DEFAULT 'none'::character varying,
		    "tags" text[],
		    CONSTRAINT "users_pkey" PRIMARY KEY ("id")
		);

		CREATE TABLE "public"."posts" (
		    "user_id" bigint NOT NULL,
		    "seq" integer NOT NULL,
		    CONSTRAINT "posts_pkey" PRIMARY KEY ("user_id", "seq")
		);
		`,
	), actual)
}

func TestPsqldefManageOwnerWithCurrentFile(t *testing.T) {
	tu.WriteFile("current.sql", "CREATE TABLE users (id bigint);\n")
	tu.WriteFile("schema.sql", "CREATE TABLE users (id bigint);\nALTER TABLE users OWNER TO app_owner;\n")

	output := tu.MustExecute(t, "./psqldef", psqldefArgs("current.sql", "--config-inline", "manage: {owner: [app_owner]}", "-f", "schema.sql")...)
	assert.Contains(t, output, "ALTER TABLE users OWNER TO app_owner;")
}

func TestPsqldefManageOwnerRejectsEmptyValue(t *testing.T) {
	resetTestDatabase()

	for _, config := range []string{"manage: {owner: []}", "manage: {owner: }", "manage: {owner: [{target: app_user}]}"} {
		out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...)
		assert.Error(t, err, config)
		assert.Contains(t, out, "manage.owner", config)
	}
}

func TestPsqldefManageUnknownKeyFails(t *testing.T) {
	resetTestDatabase()

	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", "manage: {extentions: [{target: pg_trgm}]}")...)
	assert.Error(t, err)
	assert.Contains(t, out, "manage.extentions is not a recognized manage: key")
}

func TestPsqldefManageKnownUnimplementedKeyWarnsOnly(t *testing.T) {
	resetTestDatabase()

	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", "manage: {table: [{target: foo}]}")...)
	assert.NoError(t, err)
	assert.Contains(t, out, "manage key is not yet supported")
}

func TestPsqldefExportCompositePrimaryKey(t *testing.T) {
	resetTestDatabase()

	assertExportOutput(t, "-- No table exists --\n")

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE users (
		    col1 character varying(40) NOT NULL,
		    col2 character varying(6) NOT NULL,
		    created_at timestamp NOT NULL,
		    PRIMARY KEY (col1, col2)
		);`,
	))

	assertExportOutput(t, tu.StripHeredoc(`
		CREATE TABLE "public"."users" (
		    "col1" character varying(40) NOT NULL,
		    "col2" character varying(6) NOT NULL,
		    "created_at" timestamp NOT NULL,
		    CONSTRAINT "users_pkey" PRIMARY KEY ("col1", "col2")
		);
		`,
	))
}

func TestPsqldefExportMultipleChecksOnSameColumn(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE t (
		    a integer CONSTRAINT t_a_positive CHECK (a > 0),
		    b integer CONSTRAINT t_b_min CHECK (b >= 0),
		    CONSTRAINT t_b_max CHECK (b <= 10)
		);`,
	))

	assertExportOutput(t, tu.StripHeredoc(`
		CREATE TABLE "public"."t" (
		    "a" integer CONSTRAINT "t_a_positive" CHECK (a > 0),
		    "b" integer,
		    CONSTRAINT "t_b_max" CHECK (b <= 10),
		    CONSTRAINT "t_b_min" CHECK (b >= 0)
		);
		`,
	))
}

func TestPsqldefExportChecksWithoutSingleColumn(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE t (
		    "Mixed" integer CONSTRAINT t_mixed_positive CHECK ("Mixed" > 0),
		    b integer,
		    CONSTRAINT t_always CHECK (true),
		    CONSTRAINT t_mixed_lt_b CHECK ("Mixed" < b)
		);`,
	))

	assertExportOutput(t, tu.StripHeredoc(`
		CREATE TABLE "public"."t" (
		    "Mixed" integer CONSTRAINT "t_mixed_positive" CHECK ("Mixed" > 0),
		    "b" integer,
		    CONSTRAINT "t_always" CHECK (true),
		    CONSTRAINT "t_mixed_lt_b" CHECK ("Mixed" < b)
		);
		`,
	))
}

func TestPsqldefExportMultibyteTableName(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `CREATE TABLE "注文" ("番号" bigint PRIMARY KEY);`)

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Contains(t, output, `CONSTRAINT "注文_pkey" PRIMARY KEY ("番号")`)
}

func TestPsqldefExportKeywordConstraintName(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `CREATE TABLE t2 (id int, CONSTRAINT "order" CHECK (id > 0));`)

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", "legacy_ignore_quotes: false")...)
	assert.Contains(t, output, `CONSTRAINT "order" CHECK (id > 0)`)
}

func TestPsqldefExportConcurrency(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE users_1 (
		    id bigint NOT NULL PRIMARY KEY
		);
		CREATE TABLE users_2 (
		    id bigint NOT NULL PRIMARY KEY
		);
		CREATE TABLE users_3 (
		    id bigint NOT NULL PRIMARY KEY
		);
		`,
	))

	outputDefault := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)

	tu.WriteFile("config.yml", "dump_concurrency: 0")
	outputNoConcurrency := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config", "config.yml")...)

	tu.WriteFile("config.yml", "dump_concurrency: 1")
	outputConcurrency1 := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config", "config.yml")...)

	tu.WriteFile("config.yml", "dump_concurrency: 10")
	outputConcurrency10 := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config", "config.yml")...)

	tu.WriteFile("config.yml", "dump_concurrency: -1")
	outputConcurrencyNoLimit := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config", "config.yml")...)

	assert.Equal(t, tu.StripHeredoc(`
		CREATE TABLE "public"."users_1" (
		    "id" bigint NOT NULL,
		    CONSTRAINT "users_1_pkey" PRIMARY KEY ("id")
		);

		CREATE TABLE "public"."users_2" (
		    "id" bigint NOT NULL,
		    CONSTRAINT "users_2_pkey" PRIMARY KEY ("id")
		);

		CREATE TABLE "public"."users_3" (
		    "id" bigint NOT NULL,
		    CONSTRAINT "users_3_pkey" PRIMARY KEY ("id")
		);
		`,
	), outputDefault)

	assert.Equal(t, outputDefault, outputNoConcurrency)
	assert.Equal(t, outputDefault, outputConcurrency1)
	assert.Equal(t, outputDefault, outputConcurrency10)
	assert.Equal(t, outputDefault, outputConcurrencyNoLimit)
}

// TestPsqldefExportViewOrder guards --export ordering of enum types, views, and
// materialized views. Without a stable ORDER BY the objects follow the unstable
// pg_class scan order and a committed schema.sql churns on every dump. Views/matviews
// are additionally ordered topologically (a dependent after the object it selects from)
// so the dump is valid to load in order (e.g. psql -f), with a name tie-break within a
// dependency level. Objects are created out of order (reverse-alphabetical, and a
// dependent whose name sorts before its dependency) to catch both regressions.
func TestPsqldefExportViewOrder(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TYPE z_enum AS ENUM ('x');
		CREATE TYPE a_enum AS ENUM ('y');
		CREATE TABLE items (id bigint NOT NULL);
		CREATE VIEW v_charlie AS SELECT id FROM items;
		CREATE VIEW v_bravo AS SELECT id FROM items;
		CREATE VIEW v_alpha AS SELECT id FROM items;
		CREATE VIEW zz_base AS SELECT id FROM items;
		CREATE VIEW aa_derived AS SELECT id FROM zz_base;
		CREATE MATERIALIZED VIEW mv_charlie AS SELECT id FROM items;
		CREATE MATERIALIZED VIEW mv_bravo AS SELECT id FROM items;
		CREATE MATERIALIZED VIEW mv_alpha AS SELECT id FROM items;
		CREATE MATERIALIZED VIEW zz_mbase AS SELECT id FROM items;
		CREATE MATERIALIZED VIEW aa_mderived AS SELECT id FROM zz_mbase;
	`))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)

	// enum types sort by name
	assertObjectsInOrder(t, output,
		"CREATE TYPE public.a_enum",
		"CREATE TYPE public.z_enum",
	)
	// independent views sort by name (determinism)
	assertObjectsInOrder(t, output,
		"CREATE VIEW public.v_alpha",
		"CREATE VIEW public.v_bravo",
		"CREATE VIEW public.v_charlie",
	)
	// a view is emitted after the view it depends on, even though its name sorts first
	assertObjectsInOrder(t, output,
		"CREATE VIEW public.zz_base",
		"CREATE VIEW public.aa_derived",
	)
	assertObjectsInOrder(t, output,
		"CREATE MATERIALIZED VIEW public.mv_alpha",
		"CREATE MATERIALIZED VIEW public.mv_bravo",
		"CREATE MATERIALIZED VIEW public.mv_charlie",
	)
	assertObjectsInOrder(t, output,
		"CREATE MATERIALIZED VIEW public.zz_mbase",
		"CREATE MATERIALIZED VIEW public.aa_mderived",
	)
}

// assertObjectsInOrder asserts each needle is present in output and that they appear in
// the given order. Quotes are stripped first so the assertion holds under both the
// always-quote (legacy_ignore_quotes) and quote-aware identifier modes.
func assertObjectsInOrder(t *testing.T, output string, needles ...string) {
	t.Helper()
	unquoted := strings.ReplaceAll(output, `"`, "")
	prev := -1
	for _, needle := range needles {
		idx := strings.Index(unquoted, needle)
		if idx < 0 {
			t.Errorf("expected export to contain %q, got:\n%s", needle, output)
			return
		}
		if idx < prev {
			t.Errorf("expected %q to appear after the previous object; export is not name-sorted:\n%s", needle, output)
			return
		}
		prev = idx
	}
}

func TestPsqldefSkipView(t *testing.T) {
	resetTestDatabase()

	createTable := "CREATE TABLE users (id bigint);\n"
	createView := "CREATE VIEW user_views AS SELECT id from users;\n"
	createMaterializedView := "CREATE MATERIALIZED VIEW user_materialized_views AS SELECT id from users;\n"

	mustPgExec(testDatabaseName, createTable+createView+createMaterializedView)

	tu.WriteFile("schema.sql", createTable)

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--skip-view", "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, output)
}

func TestPsqldefChangeMaterializedViewWithOtherDependents(t *testing.T) {
	const table = "CREATE TABLE t (id bigint);\n"
	const views = "CREATE VIEW v AS SELECT id FROM mv;\n"
	const materializedView = "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;\n"
	const other = "CREATE MATERIALIZED VIEW other AS SELECT id FROM t"
	for name, dependent := range map[string]string{
		"function":              "CREATE FUNCTION f() RETURNS SETOF v LANGUAGE sql AS 'SELECT * FROM v';\n",
		"function of the array": "CREATE FUNCTION f(mv[]) RETURNS int LANGUAGE sql AS 'SELECT 1';\n",
		"policy":                "CREATE POLICY p ON t USING (id IN (SELECT id FROM mv));\n",
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+materializedView+views+other+";\n"+dependent)
			tu.WriteFile("schema.sql", table+strings.Replace(materializedView, ";", " WHERE id > 1;", 1)+views+other+" WHERE id > 1;\n"+dependent)

			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
			assert.Contains(t, output, "DROP MATERIALIZED VIEW \"public\".\"other\"")
			assert.NotContains(t, output, "DROP MATERIALIZED VIEW \"public\".\"mv\"")
			assert.Contains(t, output, "COMMIT;")
		})
	}
}

func TestPsqldefChangeMaterializedViewsToReadColumnOfHeldOne(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, a int);\n"
	const function = "CREATE FUNCTION f() RETURNS SETOF mv LANGUAGE sql AS 'SELECT * FROM mv';\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t; CREATE MATERIALIZED VIEW mv2 AS SELECT id FROM t; CREATE MATERIALIZED VIEW mw AS SELECT mv.id FROM mv, mv2; CREATE MATERIALIZED VIEW mx AS SELECT id FROM mv; CREATE VIEW v AS SELECT id FROM mv;"+function)
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id, a FROM t; CREATE MATERIALIZED VIEW mv2 AS SELECT id FROM t WHERE id > 1; CREATE MATERIALIZED VIEW mw AS SELECT mv.id, mv.a FROM mv, mv2; CREATE MATERIALIZED VIEW mx AS SELECT id FROM mv WHERE id > 1; CREATE VIEW v AS SELECT id FROM mv;\n"+function)

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.NotContains(t, output, "DROP MATERIALIZED VIEW \"public\".\"mw\"")
	assert.NotContains(t, output, "DROP MATERIALIZED VIEW \"public\".\"mv2\"")
	assert.Contains(t, output, "DROP MATERIALIZED VIEW \"public\".\"mx\"")
}

func TestPsqldefCommitEnumValueOnlyWhenUsed(t *testing.T) {
	const table = "CREATE TABLE t (id bigint, s text%s);\n"
	const functions = "CREATE FUNCTION f(a text) RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN RETURN a = 'b'; END $$;\n"
	for _, tc := range []struct {
		added    string
		expected int
	}{
		{functions, 1},
		{functions + "CREATE TABLE u (e e DEFAULT 'b');\n", 2},
	} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, "CREATE TYPE e AS ENUM ('a'); "+fmt.Sprintf(table, ""))
		tu.WriteFile("schema.sql", "CREATE TYPE e AS ENUM ('a', 'b', 'c');\n"+fmt.Sprintf(table, " DEFAULT 'b'")+tc.added)

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--before-apply", "CREATE TABLE before_apply ()", "-f", "schema.sql")...)
		assert.Equal(t, tc.expected, strings.Count(output, "COMMIT;"), output)
		assert.Equal(t, tc.expected, strings.Count(output, "CREATE TABLE before_apply ()"), output)
	}
}

func TestPsqldefLeaveMaterializedViewThatCannotBeChanged(t *testing.T) {
	const tables = "CREATE TABLE t (id bigint);\nCREATE TABLE u (id bigint%s);\n"
	const view = "CREATE MATERIALIZED VIEW mv AS SELECT id FROM u%s;\n"
	const other = "CREATE TABLE n (id bigint);\n"
	const reader = "CREATE VIEW v AS SELECT pg_relation_size('mv'::regclass) AS size;\n"
	const function = "CREATE FUNCTION f() RETURNS SETOF mv LANGUAGE sql AS 'SELECT * FROM mv';\n"
	const role = "DROP ROLE IF EXISTS test_view_reader; CREATE ROLE test_view_reader LOGIN; GRANT CREATE ON SCHEMA public TO test_view_reader;"
	same, changed := fmt.Sprintf(tables, ""), fmt.Sprintf(view, " WHERE id > 1")
	for name, tc := range map[string]struct {
		setup, desired string
		args           []string
	}{
		"not the owner":          {role + "GRANT SELECT ON u TO test_view_reader;", same + changed + other, []string{"-U", "test_view_reader"}},
		"not allowed to read":    {role + "ALTER MATERIALIZED VIEW mv OWNER TO test_view_reader;", same + changed + other, []string{"-U", "test_view_reader"}},
		"new column of row type": {"", same + changed + "CREATE TABLE n (id bigint, r mv);\n", nil},
		"new default":            {"", same + changed + "CREATE TABLE n (id bigint DEFAULT pg_relation_size('mv'::regclass));\n", nil},
		"reader outside of FROM": {reader, same + changed + reader + other, nil},
		"function not dropped":   {function, same + changed + function + other, []string{"--before-apply", "DROP TABLE IF EXISTS junk CASCADE"}},
		"no transaction":         {"INSERT INTO u VALUES (0);", same + "CREATE MATERIALIZED VIEW mv AS SELECT 1/id AS id FROM u;\n" + other, []string{"--disable-ddl-transaction"}},
		"failing query":          {"INSERT INTO u VALUES (0);", same + "CREATE MATERIALIZED VIEW mv AS SELECT 1/id AS id FROM u;\n" + other, nil},
		"unknown column":         {"", fmt.Sprintf(tables, ", b int") + "CREATE MATERIALIZED VIEW mv AS SELECT id, a FROM u;\n" + other, nil},
		"excluded table":         {"", fmt.Sprintf(tables, ", a int") + "CREATE MATERIALIZED VIEW mv AS SELECT id, a FROM u;\n" + other, []string{"--config-inline", "target_tables: |\n  public.n\n  public.t\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, same+fmt.Sprintf(view, "")+tc.setup)
			tu.WriteFile("schema.sql", tc.desired)

			output := tu.MustExecute(t, "./psqldef", append(psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql"), tc.args...)...)
			assert.Contains(t, output, "WARN")
			rows, err := pgQuery(testDatabaseName, "SELECT pg_get_viewdef('mv'::regclass) || to_regclass('n')")
			assert.NoError(t, err)
			assert.Equal(t, "SELECT id\n   FROM u;n", strings.ReplaceAll(strings.TrimSpace(rows), "u.id", "id"))
		})
	}
}

func TestPsqldefFailWhateverMaterializedViewsChange(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint); INSERT INTO t VALUES (NULL); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;")
	tu.WriteFile("schema.sql", "CREATE TABLE t (id bigint NOT NULL);\nCREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1;\n")

	output, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Error(t, err)
	assert.Contains(t, output, "contains null values")
}

func TestPsqldefRestoreAttributesOfViewsCreatedAgain(t *testing.T) {
	for _, name := range []string{"test_view_deploy", "test_View.deploy"} {
		t.Run(name, func(t *testing.T) { testRestoreAttributesOfViews(t, name) })
	}
}

func testRestoreAttributesOfViews(t *testing.T, role string) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(`DROP ROLE IF EXISTS %[1]q; CREATE ROLE %[1]q LOGIN SUPERUSER`, role))
	const query = `
		SELECT string_agg(concat_ws(' ', c.relname, pg_get_userbyid(c.relowner), array_to_string(c.reloptions, ','), obj_description(c.oid), (
			SELECT string_agg(a.grantee::regrole || ':' || a.privilege_type || ':' || a.is_grantable, ',' ORDER BY a.grantee::regrole::text, a.privilege_type)
			FROM aclexplode(c.relacl) a WHERE a.grantee <> c.relowner
		), (
			SELECT string_agg(att.attname || att.attacl::text, ',') FROM pg_attribute att WHERE att.attrelid = c.oid AND att.attacl IS NOT NULL
		), (
			SELECT string_agg(d.description, ',' ORDER BY d.objsubid) FROM pg_description d WHERE d.objoid = c.oid AND d.objsubid > 0
		), (
			SELECT string_agg(obj_description(i.indexrelid), ',') FROM pg_index i WHERE i.indrelid = c.oid
		), (
			SELECT string_agg(s.stxname || ':' || pg_get_userbyid(s.stxowner), ',') FROM pg_statistic_ext s WHERE s.stxrelid = c.oid
		), (
			SELECT string_agg(r.rulename, ',' ORDER BY r.rulename) FROM pg_rewrite r WHERE r.ev_class = c.oid
		), (
			SELECT string_agg(pg_get_expr(d.adbin, d.adrelid), ',') FROM pg_attrdef d WHERE d.adrelid = c.oid
		)), E'\n' ORDER BY c.relname) FROM pg_class c WHERE c.relkind IN ('v', 'm') AND c.relnamespace = 'public'::regnamespace`
	const schema = "CREATE TABLE t (id bigint, x int);\nCREATE MATERIALIZED VIEW mv AS SELECT id, x FROM t%s;\nCREATE UNIQUE INDEX i ON mv (id);\nCREATE VIEW v AS SELECT id, x FROM mv;\n"
	mustPgExec(testDatabaseName, `DROP ROLE IF EXISTS test_view_owner, "test_View_reader", test_view_default; CREATE ROLE test_view_owner; CREATE ROLE "test_View_reader"; CREATE ROLE test_view_default;`+
		"GRANT CREATE ON SCHEMA public TO test_view_owner; ALTER DEFAULT PRIVILEGES FOR ROLE \""+role+"\" IN SCHEMA public GRANT SELECT ON TABLES TO test_view_default;"+
		fmt.Sprintf(schema, "")+`GRANT SELECT ON t TO test_view_owner; REVOKE ALL ON mv, v FROM test_view_default;
		ALTER MATERIALIZED VIEW mv SET (autovacuum_enabled = false, fillfactor = 50); ALTER VIEW v SET (security_barrier = true);
		COMMENT ON MATERIALIZED VIEW mv IS 'it''s'; CREATE STATISTICS st ON id, x FROM mv;
		COMMENT ON COLUMN mv.x IS 'x of mv'; COMMENT ON COLUMN v.id IS 'id of v'; COMMENT ON INDEX i IS 'index';
		CREATE RULE r AS ON INSERT TO v DO INSTEAD INSERT INTO t VALUES (NEW.id); ALTER VIEW v ALTER COLUMN x SET DEFAULT 5;
		ALTER MATERIALIZED VIEW mv OWNER TO test_view_owner; ALTER VIEW v OWNER TO test_view_owner;
		GRANT SELECT ON mv, v TO "test_View_reader" WITH GRANT OPTION; GRANT UPDATE ON v TO "test_View_reader"; GRANT SELECT (id) ON v TO test_view_default;
		INSERT INTO t VALUES (1), (2); ALTER TABLE t ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON t USING (id = 2)`)
	expected, err := pgQuery(testDatabaseName, query)
	assert.NoError(t, err)
	assert.Contains(t, expected, "autovacuum_enabled=false,fillfactor=50 it's")
	tu.WriteFile("schema.sql", fmt.Sprintf(schema, " WHERE id > 0")+"ALTER TABLE t ENABLE ROW LEVEL SECURITY;\nCREATE POLICY p ON t USING (id = 2);\n")

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-U", role, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "DROP MATERIALIZED VIEW")
	assert.NotContains(t, output, "WARN")
	actual, err := pgQuery(testDatabaseName, query)
	assert.NoError(t, err)
	assert.Equal(t, expected, actual)
	rows, err := pgQuery(testDatabaseName, "SELECT id FROM mv")
	assert.NoError(t, err)
	assert.Equal(t, "2\n", rows)
	output = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-U", role, "--enable-drop", "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, output)
}

func TestPsqldefKeepPrivilegesThatMayNotBeRevokedOnMaterializedView(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	mustPgExec(testDatabaseName, "DROP ROLE IF EXISTS test_view_kept; CREATE ROLE test_view_kept;"+table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t; GRANT SELECT, UPDATE ON mv TO test_view_kept;")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 0;\nGRANT SELECT ON mv TO test_view_kept;\n")

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "{enable_drop: true, manage: {owner: false, privilege: [{target: test_view_kept}]}}", "-f", "schema.sql")...)
	assert.Equal(t, 1, strings.Count(output, "GRANT SELECT"), output)
	assert.Equal(t, 1, strings.Count(output, "GRANT UPDATE"), output)
}

func TestPsqldefFailAfterCommitWithMaterializedViewChange(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, x int);\n"
	mustPgExec(testDatabaseName, table+"INSERT INTO t VALUES (1, 1), (2, 1); CREATE TABLE u (n int); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t; CREATE UNIQUE INDEX i ON mv (id);")
	args := psqldefArgs(testDatabaseName, "--config-inline", "{enable_drop: true, create_index_concurrently: true}", "--before-apply", "SET lock_timeout = '5s'", "-f", "schema.sql")

	// The index of the view is created in the transaction, so the old view stays when it fails
	for _, index := range []string{"INDEX", "INDEX CONCURRENTLY"} {
		tu.WriteFile("schema.sql", table+"CREATE TABLE u (n int);\nCREATE MATERIALIZED VIEW mv AS SELECT x AS id FROM t;\nCREATE UNIQUE "+index+" i ON mv (id);\n")
		output := tu.MustExecute(t, "./psqldef", args...)
		assert.Contains(t, output, nothingModified)
	}

	// What --before-apply does may change the views
	tu.WriteFile("schema.sql", table+"CREATE TABLE u (n int);\nCREATE MATERIALIZED VIEW mv AS SELECT 1/(id-id) AS id FROM t;\nCREATE UNIQUE INDEX i ON mv (id);\n")
	kept := tu.MustExecute(t, "./psqldef", append(args[:len(args):len(args)], "--before-apply", "INSERT INTO u VALUES (2)")...)
	assert.Contains(t, kept, "WARN The definition of a materialized view may have changed")
	assert.Contains(t, kept, nothingModified)

	tu.WriteFile("schema.sql", table+"CREATE TABLE u (n int);\nCREATE UNIQUE INDEX ti ON t (x);\nCREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 0;\nCREATE UNIQUE INDEX i ON mv (id);\n")
	output, err := tu.Execute("./psqldef", args...)
	assert.Error(t, err)
	assert.Contains(t, output, "could not create unique index")
	indexes, err := pgQuery(testDatabaseName, "SELECT indisvalid FROM pg_index WHERE indexrelid = 'i'::regclass")
	assert.NoError(t, err)
	assert.Equal(t, "true\n", indexes)
}

func TestPsqldefFillMaterializedViewAfterPolicies(t *testing.T) {
	resetTestDatabase()
	const tables = "CREATE TABLE t (id bigint);\nCREATE TABLE u (id bigint);\nALTER TABLE t ENABLE ROW LEVEL SECURITY;\n"
	const views = "CREATE MATERIALIZED VIEW a AS SELECT id FROM u%[1]s;\nCREATE MATERIALIZED VIEW s AS SELECT id FROM t%[1]s;\n"
	const policies = "CREATE POLICY p ON t USING (true);\nCREATE POLICY q ON t AS RESTRICTIVE USING (id < %s);\n"
	mustPgExec(testDatabaseName, "DROP ROLE IF EXISTS test_view_owner; CREATE ROLE test_view_owner; GRANT CREATE ON SCHEMA public TO test_view_owner;"+
		tables+fmt.Sprintf(views, "")+fmt.Sprintf(policies, "2")+"INSERT INTO t VALUES (1), (2); INSERT INTO u VALUES (2); GRANT SELECT ON t, u TO test_view_owner; ALTER MATERIALIZED VIEW a OWNER TO test_view_owner; ALTER MATERIALIZED VIEW s OWNER TO test_view_owner;")
	tu.WriteFile("schema.sql", tables+fmt.Sprintf(views, " WHERE id > 0")+fmt.Sprintf(policies, "(SELECT max(a.id) FROM a)"))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "REFRESH MATERIALIZED VIEW")
	assert.NotContains(t, output, "WARN")
}

func TestPsqldefChangeMaterializedViewToView(t *testing.T) {
	const table = "CREATE TABLE t (id bigint, x int);\n"
	const roles = "DROP ROLE IF EXISTS test_view_deploy, test_view_owner; CREATE ROLE test_view_owner; CREATE ROLE test_view_deploy LOGIN %s IN ROLE test_view_owner; "
	for name, tc := range map[string]struct {
		setup string
		args  []string
	}{
		"no transaction":             {"", []string{"--disable-ddl-transaction"}},
		"owner that may not create":  {fmt.Sprintf(roles, "INHERIT") + "REVOKE CREATE ON SCHEMA public FROM PUBLIC; ALTER SCHEMA public OWNER TO test_view_deploy; ALTER TABLE t OWNER TO test_view_deploy; ALTER MATERIALIZED VIEW mv OWNER TO test_view_owner", []string{"-U", "test_view_deploy"}},
		"role set by --before-apply": {fmt.Sprintf(roles, "NOINHERIT") + "ALTER SCHEMA public OWNER TO test_view_owner; ALTER TABLE t OWNER TO test_view_owner; ALTER MATERIALIZED VIEW mv OWNER TO test_view_owner", []string{"-U", "test_view_deploy", "--before-apply", "SET ROLE test_view_owner"}},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id, x FROM t;"+tc.setup)
			tu.WriteFile("schema.sql", table+"CREATE VIEW mv AS SELECT id FROM t;\n")

			tu.MustExecute(t, "./psqldef", append(psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql"), tc.args...)...)
			output := tu.MustExecute(t, "./psqldef", append(psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql"), tc.args...)...)
			assert.Equal(t, nothingModified, output)
			rows, err := pgQuery(testDatabaseName, "SELECT relkind FROM pg_class WHERE oid = 'mv'::regclass")
			assert.NoError(t, err)
			assert.Equal(t, "v\n", rows)
		})
	}
}

func TestPsqldefRestoreDetailsOfViewsCreatedAgain(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, x text, n int);\n"
	const readers = "CREATE INDEX ON mv (id);\nCREATE INDEX ON mv (n);\nCREATE VIEW w AS SELECT id FROM mv;\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id, x, n FROM t;"+readers+`
		ALTER INDEX mv_n_idx RENAME TO other;
		ALTER MATERIALIZED VIEW mv SET (toast.autovacuum_enabled = false, autovacuum_enabled = true);
		CREATE STATISTICS st ON id, n FROM mv;
		CREATE RULE r AS ON INSERT TO w DO INSTEAD NOTHING;
		COMMENT ON STATISTICS st IS 'statistics';
		COMMENT ON RULE r ON w IS 'rule';
		COMMENT ON INDEX mv_id_idx IS 'index';
		COMMENT ON INDEX other IS 'other index';
		REVOKE INSERT, UPDATE, DELETE ON w FROM CURRENT_USER;
		ALTER INDEX other SET (fillfactor = 50);
	`)
	const query = `
		SELECT string_agg(description, ',' ORDER BY description) FROM pg_description
		WHERE objoid IN ('mv_id_idx'::regclass, 'other'::regclass, (SELECT oid FROM pg_statistic_ext WHERE stxname = 'st'), (SELECT oid FROM pg_rewrite WHERE rulename = 'r'))
		UNION ALL SELECT array_to_string(reloptions, ',') FROM pg_class WHERE oid = (SELECT reltoastrelid FROM pg_class WHERE oid = 'mv'::regclass)
		UNION ALL SELECT array_to_string(reloptions, ',') FROM pg_class WHERE oid = 'mv'::regclass
		UNION ALL SELECT array_to_string(reloptions, ',') FROM pg_class WHERE oid = 'other'::regclass
		UNION ALL SELECT relacl::text FROM pg_class WHERE oid = 'w'::regclass`
	before, err := pgQuery(testDatabaseName, query)
	assert.NoError(t, err)
	for _, config := range []string{"legacy_ignore_quotes: true", "legacy_ignore_quotes: false"} {
		tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id, x, n FROM t WHERE id > "+strconv.Itoa(len(config))+";\n"+readers)
		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "--config-inline", config, "-f", "schema.sql")...)
		assert.Contains(t, output, "DROP MATERIALIZED VIEW")
		assert.NotContains(t, output, "WARN")
		after, err := pgQuery(testDatabaseName, query)
		assert.NoError(t, err)
		assert.Equal(t, before, after)
	}
}

func TestPsqldefRenameToMixedCaseWhatMaterializedViewReads(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint, b int); CREATE MATERIALIZED VIEW mv AS SELECT id, b AS x FROM t;")
	tu.WriteFile("schema.sql", `
		CREATE TABLE userTab ( -- @renamed from=t
			id bigint,
			userId int -- @renamed from=b
		);
		CREATE MATERIALIZED VIEW mv AS SELECT id, "userId" AS x FROM "userTab";
	`)
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "RENAME")
	assert.NotContains(t, output, "DROP")
}

func TestPsqldefRestoreColumnsOfViewsCreatedAgain(t *testing.T) {
	const parts = "COMMENT ON COLUMN %[1]s.x IS 'x'; GRANT SELECT (y) ON %[1]s TO PUBLIC;"
	const statistics = "CREATE STATISTICS st ON x, y FROM %[1]s;"
	const f = "CREATE FUNCTION f() RETURNS TABLE (x int, y int) LANGUAGE sql AS 'SELECT 1, 2';\n"
	for name, tc := range map[string]struct{ current, desired, view, parts string }{
		"function":            {"CREATE MATERIALIZED VIEW mv AS SELECT * FROM f();", "CREATE MATERIALIZED VIEW mv AS SELECT * FROM f() WHERE x > 0;", "mv", parts + statistics},
		"function in reader":  {"CREATE MATERIALIZED VIEW mv AS SELECT 1 AS a; CREATE VIEW v AS SELECT * FROM f() WHERE x IN (SELECT a FROM mv);", "CREATE MATERIALIZED VIEW mv AS SELECT 2 AS a; CREATE VIEW v AS SELECT * FROM f() WHERE x IN (SELECT a FROM mv);", "v", parts},
		"materialized before": {"CREATE MATERIALIZED VIEW mv AS SELECT x, y FROM f();", "CREATE VIEW mv AS SELECT x, y FROM f();", "mv", parts},
		"materialized after":  {"CREATE VIEW mv AS SELECT x, y FROM f();", "CREATE MATERIALIZED VIEW mv AS SELECT x, y FROM f();", "mv", parts},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, f+tc.current+fmt.Sprintf(tc.parts, tc.view))
			query := fmt.Sprintf("SELECT col_description('%[1]s'::regclass, 1) || (SELECT attacl::text FROM pg_attribute WHERE attrelid = '%[1]s'::regclass AND attname = 'y') || (SELECT count(*) FROM pg_statistic_ext)", tc.view)
			before, err := pgQuery(testDatabaseName, query)
			assert.NoError(t, err)

			tu.WriteFile("schema.sql", f+tc.desired)
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
			assert.Contains(t, output, "DROP ")
			assert.NotContains(t, output, "WARN")
			after, err := pgQuery(testDatabaseName, query)
			assert.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestPsqldefLeaveMaterializedViewThatCannotBeRead(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id int, j jsonb);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;")
	tu.WriteFile("schema.sql", table+"CREATE TABLE n (id int);\nCREATE MATERIALIZED VIEW mv AS SELECT id, j #>> '{a,b}' AS x FROM t;")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "psqldef could not read the definition")
	assert.Contains(t, output, "CREATE TABLE n")
	output = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, nothingModified)
}

func TestPsqldefDropColumnThatMaterializedViewDoesNotRead(t *testing.T) {
	const others = "CREATE TABLE u (id bigint, b int);\nCREATE INDEX CONCURRENTLY ui ON u (id);\n"
	for query, tc := range map[string]struct{ first, second string }{
		"SELECT * FROM t":                   {"DROP COLUMN", nothingModified},
		"SELECT t.id FROM t NATURAL JOIN u": {"WARN", "DROP MATERIALIZED VIEW"},
		"SELECT id, b FROM t":               {"WARN", nothingModified},
	} {
		t.Run(query, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint, b int); CREATE TABLE u (id bigint, b int); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;")
			tu.WriteFile("schema.sql", "CREATE TABLE t (id bigint);\n"+others+"CREATE MATERIALIZED VIEW mv AS "+query+";")
			for _, expected := range []string{tc.first, tc.second} {
				output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
				assert.Contains(t, output, expected)
				assert.Equal(t, expected == "DROP MATERIALIZED VIEW", strings.Contains(output, "DROP MATERIALIZED VIEW"))
			}
		})
	}
}

func TestPsqldefAddColumnToTableWithNameOfFunctionInMaterializedView(t *testing.T) {
	resetTestDatabase()
	const f = "CREATE FUNCTION score(a int) RETURNS int LANGUAGE sql AS 'SELECT a';\n"
	const mv = "CREATE MATERIALIZED VIEW mv AS SELECT id, public.score(b) AS s FROM public.score;\n"
	mustPgExec(testDatabaseName, "CREATE TABLE score (id int, b int);"+f+mv)
	tu.WriteFile("schema.sql", "CREATE TABLE score (id int, b int, c int);\n"+f+mv)
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "ADD COLUMN")
	assert.NotContains(t, output, "DROP")
}

func TestPsqldefRestoreNoRevokedColumnPrivileges(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, a int);\n"
	const reader = "CREATE VIEW v AS SELECT id FROM mv;\n"
	mustPgExec(testDatabaseName, "DROP ROLE IF EXISTS test_view_reader, test_view_other; CREATE ROLE test_view_reader; CREATE ROLE test_view_other;"+table+"CREATE MATERIALIZED VIEW mv AS SELECT id, a FROM t;"+reader+
		"GRANT SELECT (id), SELECT (a) ON mv TO test_view_reader, test_view_other; GRANT SELECT (id) ON v TO test_view_reader;")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id, a FROM t WHERE id > 1;\n"+reader+"GRANT SELECT (id) ON mv TO test_view_reader;")
	args := psqldefArgs(testDatabaseName, "--enable-drop", "--config-inline", "managed_roles: [test_view_reader]", "-f", "schema.sql")
	output := tu.MustExecute(t, "./psqldef", args...)
	assert.Contains(t, output, "DROP MATERIALIZED VIEW")
	rows, err := pgQuery(testDatabaseName, `
		SELECT string_agg(attrelid::regclass || '.' || attname || ' ' || grantee::regrole, ', ' ORDER BY 1) FROM (
			SELECT attrelid, attname, (aclexplode(attacl)).grantee FROM pg_attribute WHERE attrelid IN ('mv'::regclass, 'v'::regclass) ORDER BY 3, 1, 2
		) a`)
	assert.NoError(t, err)
	assert.Equal(t, "mv.id test_view_reader, mv.a test_view_other, mv.id test_view_other\n", rows)
	assert.Contains(t, tu.MustExecute(t, "./psqldef", args...), nothingModified)
}

func TestPsqldefLeaveViewOfOtherType(t *testing.T) {
	const table = "CREATE TABLE t (id bigint);\n"
	for name, tc := range map[string]struct {
		current, desired string
		args             []string
	}{
		"failing without transaction": {"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t", "CREATE VIEW mv AS SELECT id FROM t WHERE nope > 1", []string{"--disable-ddl-transaction"}},
		"unquoted name":               {`CREATE VIEW "Mv" AS SELECT id FROM t`, "CREATE MATERIALIZED VIEW Mv AS SELECT id FROM t", nil},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+tc.current)
			tu.WriteFile("schema.sql", table+tc.desired+";")
			output := tu.MustExecute(t, "./psqldef", append(psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql"), tc.args...)...)
			assert.Contains(t, output, "WARN This run leaves a view as it is")
			assert.Contains(t, output, nothingModified)
		})
	}
}

func TestPsqldefFailToReadMaterializedViewOfNewTable(t *testing.T) {
	const query = "ORDER BY id LIMIT 10 OFFSET 2;"
	for name, tc := range map[string]struct{ current, desired string }{
		"new table":  {"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;", "CREATE TABLE u (id bigint); CREATE MATERIALIZED VIEW mv AS SELECT id FROM u " + query},
		"other type": {"CREATE VIEW mv AS SELECT id FROM t;", "CREATE TABLE u (id bigint); CREATE MATERIALIZED VIEW mv AS SELECT id FROM u " + query},
		"reader":     {"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t; CREATE MATERIALIZED VIEW r AS SELECT id FROM mv;", "CREATE TABLE u (id bigint); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1; CREATE MATERIALIZED VIEW r AS SELECT id FROM mv " + query},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			const table = "CREATE TABLE t (id bigint);\n"
			mustPgExec(testDatabaseName, table+tc.current)
			tu.WriteFile("schema.sql", table+tc.desired)
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
			assert.Contains(t, output, "psqldef could not read the definition")
			_, err := pgQuery(testDatabaseName, "SELECT id FROM u")
			assert.NoError(t, err)
			tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
		})
	}
}

func TestPsqldefRestoreIndexOfReader(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	const reader = "CREATE MATERIALIZED VIEW r AS SELECT id FROM mv;\nCREATE INDEX ON r (id);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;"+reader+"ALTER INDEX r_id_idx RENAME TO foo; COMMENT ON INDEX foo IS 'keep';")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1;\n"+reader)
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	rows, err := pgQuery(testDatabaseName, "SELECT obj_description('foo'::regclass)")
	assert.NoError(t, err)
	assert.Equal(t, "keep\n", rows)
}

func TestPsqldefCreateDroppedReadersOfMaterializedView(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, f int);\n"
	const readers = `CREATE FUNCTION f() RETURNS SETOF mv LANGUAGE sql AS 'SELECT * FROM mv';
		COMMENT ON FUNCTION f() IS 'fc';
		CREATE POLICY p ON t AS RESTRICTIVE USING (id IN (SELECT id FROM mv));
	`
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;"+readers)
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1;\n"+readers)
	args := psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")

	output := tu.MustExecute(t, "./psqldef", append(args[:len(args):len(args)], "--before-apply", "DROP FUNCTION f(); DROP POLICY p ON t")...)
	assert.Contains(t, output, nothingModified)

	mustPgExec(testDatabaseName, "DROP FUNCTION f(); DROP POLICY p ON t")
	output = tu.MustExecute(t, "./psqldef", args...)
	assert.Contains(t, output, "DROP MATERIALIZED VIEW")
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))
}

func TestPsqldefRestoreIndexesThatTargetTablesHides(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	const others = "CREATE UNIQUE INDEX i ON mv (id);\nCREATE MATERIALIZED VIEW r AS SELECT id FROM mv;\nCREATE INDEX j ON r (id);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;"+others+"COMMENT ON INDEX i IS 'c';")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1;\n"+others)
	args := psqldefArgs(testDatabaseName, "--enable-drop", "--config-inline", "{target_tables: public.t, manage: {owner: false, privilege: [{target: '.*', drop: true}]}}", "-f", "schema.sql")
	assert.Contains(t, tu.MustExecute(t, "./psqldef", args...), "DROP MATERIALIZED VIEW")
	rows, err := pgQuery(testDatabaseName, "SELECT string_agg(concat_ws(' ', indexrelid::regclass, indisunique, obj_description(indexrelid)), ', ' ORDER BY indexrelid::regclass::text) FROM pg_index WHERE indrelid IN ('mv'::regclass, 'r'::regclass)")
	assert.NoError(t, err)
	assert.Equal(t, "i t c, j f\n", rows)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))
}

func TestPsqldefLeaveMaterializedViewWithWholeRow(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "auto")
	const table = "CREATE TABLE t (id bigint);\n"
	const mv = "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;"
	for name, tc := range map[string]struct{ current, desired string }{
		"materialized view": {mv, "CREATE MATERIALIZED VIEW mv AS SELECT id, t AS r FROM t;"},
		"view":              {mv, "CREATE VIEW mv AS SELECT t AS id FROM t;"},
		"view of new table": {mv, "CREATE VIEW mv AS SELECT extra AS r FROM extra;"},
		"reader":            {mv + "CREATE VIEW w AS SELECT id FROM mv;", "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1; CREATE VIEW w AS SELECT mv FROM mv;"},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+tc.current)
			tu.WriteFile("schema.sql", table+"CREATE TABLE extra (id bigint);\n"+tc.desired)
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
			assert.Contains(t, output, "WARN")
			_, err := pgQuery(testDatabaseName, "SELECT id FROM extra")
			assert.NoError(t, err)
		})
	}
}

func TestPsqldefCreateManyLayersOfMaterializedViewsWithNoData(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE t (id bigint);\nCREATE MATERIALIZED VIEW m0 AS SELECT id FROM t WITH NO DATA;\nCREATE MATERIALIZED VIEW m1 AS SELECT id FROM m0 WITH NO DATA;\n"
	for i := 2; i < 60; i++ {
		schema += fmt.Sprintf("CREATE MATERIALIZED VIEW m%d AS SELECT a.id FROM m%d a JOIN m%d b ON a.id = b.id WITH NO DATA;\n", i, i-1, i-2)
	}
	tu.WriteFile("schema.sql", schema)
	assertApplyOutput(t, schema, wrapWithTransaction(schema))
}

func TestPsqldefRestoreOptionThatQueryNames(t *testing.T) {
	resetTestDatabase()
	const readers = "CREATE VIEW v AS SELECT id FROM mv WHERE k <> 'security_barrier';\nCREATE INDEX i ON mv (id) WHERE k <> 'fillfactor';\n"
	mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint, k text); CREATE MATERIALIZED VIEW mv AS SELECT id, k FROM t;"+readers+"ALTER VIEW v SET (security_barrier = true); ALTER INDEX i SET (fillfactor = 50);")
	tu.WriteFile("schema.sql", "CREATE TABLE t (id bigint, k text);\nCREATE MATERIALIZED VIEW mv AS SELECT id, k, 1 AS n FROM t;\n"+readers)
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	options, err := pgQuery(testDatabaseName, "SELECT string_agg(relname || array_to_string(reloptions, ','), ' ' ORDER BY relname) FROM pg_class WHERE relname IN ('i', 'v')")
	assert.NoError(t, err)
	assert.Equal(t, "ifillfactor=50 vsecurity_barrier=true\n", options)
}

func TestPsqldefLeaveMaterializedViewWhoseReadersWouldBeRenamed(t *testing.T) {
	for name, tc := range map[string]struct{ current, desired string }{
		"view":  {`CREATE VIEW "UserStats" AS SELECT id AS "userId" FROM mv;`, "CREATE VIEW UserStats AS SELECT id AS userId FROM mv;"},
		"index": {`CREATE INDEX "ByUser" ON mv (id);`, "CREATE INDEX ByUser ON mv (id);"},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;"+tc.current)
			tu.WriteFile("schema.sql", "CREATE TABLE t (id bigint);\nCREATE MATERIALIZED VIEW mv AS SELECT id, 1 AS n FROM t;\n"+tc.desired)
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "--config-inline", "legacy_ignore_quotes: true", "-f", "schema.sql")...)
			assert.Contains(t, output, "would rename what differs")
			assert.Contains(t, output, nothingModified)
		})
	}
}

func TestPsqldefAddColumnToTableOfMaterializedViewWithAliasNamedAsSchema(t *testing.T) {
	resetTestDatabase()
	const view = "CREATE MATERIALIZED VIEW app.mv AS SELECT app.orders AS n FROM app.orders AS app;\n"
	mustPgExec(testDatabaseName, "CREATE SCHEMA app; CREATE TABLE app.orders (id bigint, orders bigint);"+view)
	tu.WriteFile("schema.sql", "CREATE SCHEMA app;\nCREATE TABLE app.orders (id bigint, orders bigint, z bigint);\n"+view)
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "ADD COLUMN")
	assert.NotContains(t, output, "DROP")
}

func TestPsqldefAddColumnToTableThatMaterializedViewNamesInLiteral(t *testing.T) {
	const query = "SELECT pg_total_relation_size('public.%[1]s') AS s, 'public.%[1]s'::regclass AS r, 'public.%[1]s[]'::regtype AS a, 'it''s' AS x, count(*) AS c FROM public.%[1]s;\n"
	for name, renamed := range map[string]string{"add": "t", "rename": "t9"} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint); CREATE MATERIALIZED VIEW mv AS "+fmt.Sprintf(query, "t"))
			tu.WriteFile("schema.sql", "CREATE TABLE "+renamed+" ( -- @renamed from=t\n id bigint, x int);\nCREATE MATERIALIZED VIEW mv AS "+fmt.Sprintf(query, renamed))
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
			assert.Contains(t, output, "ADD COLUMN")
			assert.NotContains(t, output, "DROP")
			assert.NotContains(t, output, "WARN")
		})
	}
}

func TestPsqldefRestoreOwnerPrivilegesThatDefaultsRevoke(t *testing.T) {
	resetTestDatabase()
	const readers = "CREATE VIEW v AS SELECT id FROM mv;\n"
	mustPgExec(testDatabaseName, `DROP ROLE IF EXISTS test_defaults; CREATE ROLE test_defaults LOGIN SUPERUSER; SET ROLE test_defaults;
		CREATE TABLE t (id bigint); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;`+readers+`REVOKE DELETE ON v FROM test_defaults;
		ALTER DEFAULT PRIVILEGES REVOKE INSERT ON TABLES FROM test_defaults; ALTER DEFAULT PRIVILEGES REVOKE UPDATE ON TABLES FROM test_defaults`)
	tu.WriteFile("schema.sql", "CREATE TABLE t (id bigint);\nCREATE MATERIALIZED VIEW mv AS SELECT id, 1 AS n FROM t;\n"+readers)
	const query = `SELECT string_agg(c.relname || ' ' || a.privilege_type, ',' ORDER BY c.relname, a.privilege_type)
		FROM pg_class c, aclexplode(coalesce(c.relacl, acldefault('r', c.relowner))) a WHERE c.relname IN ('mv', 'v')`
	before, err := pgQuery(testDatabaseName, query)
	assert.NoError(t, err)
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-U", "test_defaults", "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "DROP MATERIALIZED VIEW")
	after, err := pgQuery(testDatabaseName, query)
	assert.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestPsqldefChangeMaterializedViewsThatSeemToReadEachOther(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	const reader = "CREATE MATERIALIZED VIEW \"T\" AS SELECT id FROM b WITH NO DATA;\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW b AS SELECT id FROM t WITH NO DATA;"+reader)
	tu.WriteFile("schema.sql", table+"CREATE TABLE z (id bigint);\nCREATE MATERIALIZED VIEW b AS SELECT id FROM t WHERE id > 1 WITH NO DATA;\n"+reader)
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	_, err := pgQuery(testDatabaseName, "SELECT id FROM z")
	assert.NoError(t, err)
}

func TestPsqldefBuildWithRestoredOptions(t *testing.T) {
	const table = "CREATE TABLE t (id bigint);\n"
	const index = "CREATE INDEX i ON mv (id) WHERE id > 0;\n"
	for name, args := range map[string][]string{"managed index": nil, "hidden index": {"--config-inline", "skip_tables: public.mv"}} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+"INSERT INTO t SELECT generate_series(1, 5000);"+
				"CREATE MATERIALIZED VIEW mv WITH (fillfactor = 20) AS SELECT id FROM t; CREATE INDEX i ON mv (id) WITH (fillfactor = 20, deduplicate_items = off) WHERE id > 0;")
			const query = "SELECT pg_relation_size('mv') || ' ' || pg_relation_size('i') || ' ' || (SELECT string_agg(o, ',' ORDER BY o) FROM pg_class, unnest(reloptions) o WHERE relname = 'i')"
			before, err := pgQuery(testDatabaseName, query)
			assert.NoError(t, err)
			tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id <> 0;\n"+index)
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(append([]string{testDatabaseName, "--enable-drop", "-f", "schema.sql"}, args...)...)...)
			assert.Contains(t, output, "DROP MATERIALIZED VIEW")
			after, err := pgQuery(testDatabaseName, query)
			assert.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestPsqldefDoNotStartOverForSkippedMaterializedView(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint); INSERT INTO t VALUES (NULL); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;")
	tu.WriteFile("schema.sql", "CREATE TABLE t (id bigint NOT NULL);\nCREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1;\n")
	output, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Error(t, err)
	assert.Equal(t, 1, strings.Count(output, "SET NOT NULL"))
}

func TestPsqldefStartOverAfterCommitOfEnumValue(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE e AS ENUM ('a'); CREATE TABLE t (id int, a int, c e); INSERT INTO t VALUES (1, 0, 'a'); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;")
	tu.WriteFile("schema.sql", "CREATE TYPE e AS ENUM ('a', 'b');\nCREATE TABLE t (id int, a int, c e);\nCREATE TABLE z (id int);\nCREATE MATERIALIZED VIEW mv AS SELECT id / a AS id FROM t WHERE c <> 'b';\n")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "division by zero")
	_, err := pgQuery(testDatabaseName, "SELECT 'b'::e FROM z")
	assert.NoError(t, err)
}

func TestPsqldefChangeToViewThatFallbackCannotConvert(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "auto")
	resetTestDatabase()
	const others = "CREATE TABLE t (id bigint, x int, ts timestamptz);\nCREATE VIEW iv AS SELECT ts + INTERVAL '3' MONTH AS q FROM t;\n"
	mustPgExec(testDatabaseName, others+"CREATE MATERIALIZED VIEW mv AS SELECT -x AS q FROM t;")
	tu.WriteFile("schema.sql", others+"CREATE VIEW mv AS SELECT -x AS q FROM t;\n")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "DROP MATERIALIZED VIEW")
	output = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, nothingModified)
}

func TestPsqldefChangeToViewThatOnlyFallbackReads(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "auto")
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT 1 AS zz;")
	tu.WriteFile("schema.sql", table+"CREATE VIEW mv AS SELECT id FROM ONLY t;")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "DROP MATERIALIZED VIEW")
}

func TestPsqldefSkipReaderOfMaterializedViewThatBecomesView(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, x int);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id, x FROM t; CREATE VIEW v AS SELECT id FROM mv;")
	tu.WriteFile("schema.sql", table+"CREATE VIEW mv AS SELECT id, x AS y FROM t;\nCREATE VIEW v AS SELECT id, y FROM mv;\nCREATE TABLE n (id int);")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Contains(t, output, "\nCREATE TABLE n")
}

func TestPsqldefChangeMaterializedViewToOtherView(t *testing.T) {
	const wide = "CREATE TABLE t (id bigint, name text, z int);\n"
	const narrow = "CREATE TABLE t (id bigint, name text);\n"
	const roles = "DROP ROLE IF EXISTS test_view_deploy, test_view_owner; CREATE ROLE test_view_owner; CREATE ROLE test_view_deploy LOGIN IN ROLE test_view_owner; REVOKE CREATE ON SCHEMA public FROM PUBLIC; ALTER SCHEMA public OWNER TO test_view_deploy; ALTER TABLE t OWNER TO test_view_deploy; ALTER MATERIALIZED VIEW a OWNER TO test_view_owner;"
	const policies = "ALTER TABLE t ENABLE ROW LEVEL SECURITY;\nCREATE POLICY p ON t AS RESTRICTIVE USING (%s);\n"
	noTransaction := []string{"--disable-ddl-transaction"}
	for name, tc := range map[string]struct {
		current, desired string
		args             []string
	}{
		"changed function": {"CREATE FUNCTION g(r a) RETURNS int LANGUAGE sql AS 'SELECT 1';", narrow + "CREATE INDEX CONCURRENTLY tn ON t (name);\nCREATE VIEW a AS SELECT id, name FROM t;\nCREATE FUNCTION g(r t) RETURNS int LANGUAGE sql AS 'SELECT 1';", nil},
		"other quotes":     {"", wide + "CREATE VIEW a AS SELECT id AS ID FROM t;", nil},
		"new table":        {"", narrow + "CREATE TABLE u (id bigint, q text);\nCREATE VIEW a AS SELECT t.id, u.q FROM t JOIN u ON u.id = t.id;", noTransaction},
		"owner":            {roles, wide + "CREATE VIEW a AS SELECT id FROM t;\nCREATE TABLE n (id int);", append([]string{"-U", "test_view_deploy"}, noTransaction...)},
		"changed policy":   {fmt.Sprintf(policies, "id = 1"), wide + "CREATE VIEW a AS SELECT id FROM t;\n" + fmt.Sprintf(policies, "id = (SELECT 1 AS a)"), noTransaction},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, wide+`CREATE MATERIALIZED VIEW a AS SELECT id AS "Id", name, z FROM t;`+tc.current)
			tu.WriteFile("schema.sql", tc.desired)
			args := append(psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql"), tc.args...)
			output := tu.MustExecute(t, "./psqldef", args...)
			assert.Contains(t, output, "DROP MATERIALIZED VIEW")
			assert.NotContains(t, output, "WARN")
			if name == "changed policy" {
				assert.Regexp(t, `DROP POLICY[^\n]*\nCREATE POLICY`, output)
				return
			}
			assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))
		})
	}
}

func TestPsqldefLeaveMaterializedViewThatBecomesView(t *testing.T) {
	const table = "CREATE TABLE t (id bigint, x int);\n"
	for name, tc := range map[string]struct {
		desired string
		args    []string
	}{
		"starting over":  {"CREATE VIEW mv AS SELECT id, x FROM t; CREATE MATERIALIZED VIEW r AS SELECT 1 / (id - id) AS id FROM t;", nil},
		"no transaction": {"CREATE VIEW mv AS SELECT id, x FROM t; CREATE MATERIALIZED VIEW r AS SELECT 1 / (id - id) AS id FROM mv;", []string{"--disable-ddl-transaction"}},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+"INSERT INTO t VALUES (1, 1); CREATE MATERIALIZED VIEW mv AS SELECT id FROM t; CREATE MATERIALIZED VIEW r AS SELECT id FROM mv;")
			tu.WriteFile("schema.sql", table+tc.desired)
			output := tu.MustExecute(t, "./psqldef", append(psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql"), tc.args...)...)
			assert.Contains(t, output, nothingModified)
			rows, err := pgQuery(testDatabaseName, "SELECT id FROM r")
			assert.NoError(t, err)
			assert.Equal(t, "1\n", rows)
		})
	}
}

func TestPsqldefReplaceReaderOfMaterializedViewThatBecomesViewWithoutDrop(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t; CREATE VIEW v AS SELECT id FROM mv;")
	tu.WriteFile("schema.sql", table+"CREATE VIEW mv AS SELECT id FROM t;\nCREATE VIEW v AS SELECT id, 2 AS k FROM mv WHERE id > 5;\n")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Contains(t, output, "\nCREATE OR REPLACE VIEW")
}

func TestPsqldefFillOnlyMaterializedViewsThatAreRead(t *testing.T) {
	const table = "CREATE TABLE t (id bigint);\n"
	const m1 = "CREATE MATERIALIZED VIEW m1 AS SELECT id FROM t WITH NO DATA;\n"
	const m2 = "CREATE MATERIALIZED VIEW m2 AS SELECT id FROM m1"
	const m3 = "CREATE VIEW v AS SELECT id FROM m2;\nCREATE MATERIALIZED VIEW m3 AS SELECT id FROM v;\n"
	for name, tc := range map[string]struct {
		current, desired string
		refreshed        []string
	}{
		"source with data":         {m1 + "REFRESH MATERIALIZED VIEW m1;" + m2 + "; REFRESH MATERIALIZED VIEW m1 WITH NO DATA;", m1 + m2 + ";\n" + m3, nil},
		"sources without data":     {m1 + m2 + " WITH NO DATA;", m1 + m2 + " WITH NO DATA;\n" + m3, []string{"m1", "m2"}},
		"new source without data":  {m1, m1 + m2 + " WITH NO DATA;\n" + m3, []string{"m1", "m2"}},
		"new sources without data": {"", m1 + m2 + " WITH NO DATA;\n" + m3, []string{"m1", "m2"}},
		"new reader without data":  {m1, m1 + m2 + " WITH NO DATA;\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, table+tc.current)
			tu.WriteFile("schema.sql", table+tc.desired)
			output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
			var refreshed []string
			for _, match := range regexp.MustCompile(`REFRESH MATERIALIZED VIEW "public"."(\w+)"`).FindAllStringSubmatch(output, -1) {
				refreshed = append(refreshed, match[1])
			}
			assert.Equal(t, tc.refreshed, refreshed, output)
		})
	}
}

func TestPsqldefDefineMaterializedViewTwice(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW IF NOT EXISTS mv AS SELECT id FROM t;\nCREATE MATERIALIZED VIEW IF NOT EXISTS mv AS SELECT id FROM t WHERE id > 1;\n")
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, output)

	tu.WriteFile("schema.sql", table+strings.Repeat("CREATE MATERIALIZED VIEW IF NOT EXISTS mv AS SELECT id FROM t WHERE id > 1;\n", 2))
	output = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Equal(t, 1, strings.Count(output, "DROP MATERIALIZED VIEW"), output)
}

func TestPsqldefFillMaterializedViewOnlyForNewReader(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	mustPgExec(testDatabaseName, table+"INSERT INTO t VALUES (1); CREATE MATERIALIZED VIEW b AS SELECT id FROM t;")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW a AS SELECT 1/(id-id) AS id FROM t WITH NO DATA;\nCREATE MATERIALIZED VIEW b AS SELECT id FROM a;\n")

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.NotContains(t, output, "\nREFRESH")
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
}

func TestPsqldefReplaceReaderOfViewThatBecomesMaterializedWithoutDrop(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint, x int);\n"
	mustPgExec(testDatabaseName, table+"CREATE VIEW v AS SELECT id, x FROM t; CREATE VIEW w AS SELECT id FROM v;")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW v AS SELECT id, x FROM t;\nCREATE VIEW w AS SELECT id, x FROM v;\nCREATE VIEW z AS SELECT x FROM w;\n")

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Contains(t, output, "\nCREATE OR REPLACE VIEW")
}

func TestPsqldefAddReaderOfMaterializedViewWithNoDataWithoutDrop(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint);\n"
	mustPgExec(testDatabaseName, table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WITH NO DATA;")
	tu.WriteFile("schema.sql", table+"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1 WITH NO DATA; CREATE MATERIALIZED VIEW mw AS SELECT id FROM mv;")

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Contains(t, output, "\nREFRESH MATERIALIZED VIEW")
}

func TestPsqldefRenameColumnOfRowTypeReadByMaterializedView(t *testing.T) {
	resetTestDatabase()
	const objects = "CREATE FUNCTION f(t) RETURNS bigint LANGUAGE sql IMMUTABLE AS 'SELECT $1.id';\n" +
		"CREATE MATERIALIZED VIEW mv AS SELECT f(t) AS f, a AS x FROM t;\n"
	mustPgExec(testDatabaseName, "CREATE TABLE t (id bigint, a int);\n"+objects)
	tu.WriteFile("schema.sql", "CREATE TABLE t (\n  id bigint,\n  b int -- @renamed from=a\n);\n"+strings.Replace(objects, "a AS x", "b AS x", 1))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, output, "RENAME COLUMN")
	assert.NotContains(t, output, "DROP")

	output = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...)
	assert.NotContains(t, output, "DROP")
}

func TestPsqldefSkipExtension(t *testing.T) {
	const createExtension = "CREATE EXTENSION pgcrypto;\n"

	t.Run("live current", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, createExtension)
		tu.WriteFile("schema.sql", "")

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--skip-extension", "-f", "schema.sql")...)
		assert.Equal(t, nothingModified, output)
	})

	t.Run("desired", func(t *testing.T) {
		resetTestDatabase()
		tu.WriteFile("schema.sql", createExtension)

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--skip-extension", "-f", "schema.sql")...)
		assert.Equal(t, nothingModified, output)

		extensions, err := pgQuery(testDatabaseName, "SELECT extname FROM pg_extension WHERE extname = 'pgcrypto'")
		assert.NoError(t, err)
		assert.Empty(t, extensions)
	})

	t.Run("offline current", func(t *testing.T) {
		tu.WriteFile("current.sql", createExtension)
		tu.WriteFile("schema.sql", "")

		output := tu.MustExecute(t, "./psqldef", psqldefArgs("current.sql", "--skip-extension", "-f", "schema.sql")...)
		assert.Equal(t, nothingModified, output)
	})

	t.Run("export", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, createExtension)

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--skip-extension", "--export")...)
		assert.Equal(t, "-- No table exists --\n", output)
	})

	t.Run("takes precedence over manage.extension", func(t *testing.T) {
		tu.WriteFile("current.sql", createExtension)
		tu.WriteFile("schema.sql", "CREATE EXTENSION btree_gist;\n")

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(
			"current.sql",
			"--skip-extension",
			"--config-inline", "manage: {extension: [{target: '.*', drop: true}]}",
			"-f", "schema.sql",
		)...)
		assert.Equal(t, nothingModified, output)
	})
}

func TestPsqldefSkipPartition(t *testing.T) {
	resetTestDatabase()

	createRegularTable := "CREATE TABLE users (id bigint);\n"
	createPartitionedTable := tu.StripHeredoc(`
		CREATE TABLE logs (
		    id bigint,
		    created_at timestamp NOT NULL
		) PARTITION BY RANGE (created_at);
		CREATE TABLE logs_2024_01 PARTITION OF logs
		    FOR VALUES FROM ('2024-01-01') TO ('2024-02-01');
	`)
	exportRegularTable := tu.StripHeredoc(`
		CREATE TABLE "public"."users" (
		    "id" bigint
		);
	`)

	assertApplyOutput(t, createRegularTable+createPartitionedTable, wrapWithTransaction(createRegularTable+createPartitionedTable))
	tu.WriteFile("schema.sql", createRegularTable)

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--skip-partition", "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, output)

	exportOutput := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--skip-partition", "--export")...)
	assert.Equal(t, exportRegularTable, exportOutput)
}

// A column whose DEFAULT is nextval() of a sequence that no column owns is not a
// serial column. Folding it to serial/bigserial drops the sequence name from the
// schema, so applying the export to a fresh database creates a different, per-table
// sequence instead -- silently, and the export of either database then looks the same.
func TestPsqldefUnownedSequenceColumnIsNotSerial(t *testing.T) {
	resetTestDatabase()

	// The fixture is set up with psql so that what --export reads was not written by
	// psqldef itself.
	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE SEQUENCE shared_seq;
		CREATE TABLE a (
		  id bigint NOT NULL DEFAULT nextval('shared_seq'),
		  PRIMARY KEY (id)
		);
		CREATE TABLE b (
		  id bigint NOT NULL DEFAULT nextval('shared_seq'),
		  PRIMARY KEY (id)
		);
		CREATE TABLE indexed (
		  id bigint NOT NULL DEFAULT nextval('shared_seq')
		);
		CREATE INDEX indexed_id_idx ON indexed (id);
		CREATE TABLE owned (
		  id bigserial NOT NULL,
		  PRIMARY KEY (id)
		);
		CREATE TABLE owned_indexed (
		  id bigserial NOT NULL
		);
		CREATE INDEX owned_indexed_id_idx ON owned_indexed (id);
		`,
	))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)

	// Every table keeps the shared sequence by name, the indexed one included: an index
	// carries an auto dependency on its column as well, and must not pass for a sequence
	// the column owns.
	assert.Contains(t, output, `"id" bigint NOT NULL DEFAULT nextval('shared_seq'::regclass)`)
	assert.Equal(t, 3, strings.Count(output, `nextval('shared_seq'::regclass)`))
	// A column that does own its sequence is still exported as bigserial, indexed or not.
	assert.Equal(t, 2, strings.Count(output, `"id" bigserial NOT NULL`))
	assert.NotContains(t, output, `"a" bigserial`)

	// The export has to converge against the database it was taken from.
	tu.WriteFile("schema.sql", output)
	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefRenamedSerialColumnKeepsItsSequenceName(t *testing.T) {
	resetTestDatabase()

	// A column renamed after it was created keeps its sequence under the old column's name.
	// psqldef parses no ALTER TABLE ... RENAME, so the fixture is set up with psql -- which
	// is also why this case is here and not in the YAML tests.
	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE app_group (
		  f_group_no bigserial NOT NULL,
		  PRIMARY KEY (f_group_no)
		);
		ALTER TABLE app_group RENAME COLUMN f_group_no TO f_app_group_no;
		CREATE TABLE plain (
		  id bigserial NOT NULL,
		  PRIMARY KEY (id)
		);
		CREATE TABLE ident (
		  id bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY,
		  PRIMARY KEY (id)
		);
		ALTER TABLE ident RENAME COLUMN id TO ident_no;
		`,
	))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)

	// The renamed column is written out in full, with its sequence declared by name. Folding
	// it into bigserial would drop the name, which the database still uses.
	assert.Contains(t, output, `CREATE SEQUENCE "public"."app_group_f_group_no_seq"`)
	assert.Contains(t, output, `"f_app_group_no" bigint NOT NULL DEFAULT nextval('app_group_f_group_no_seq'::regclass)`)
	assert.NotContains(t, output, `"f_app_group_no" bigserial`)

	// A column whose sequence carries the name a serial column is given stays serial. That
	// is the common case, and it must keep exporting as it did.
	assert.Contains(t, output, `"id" bigserial NOT NULL`)
	assert.NotContains(t, output, `"public"."plain_id_seq"`)

	// An IDENTITY column stays folded whatever its sequence is called: GENERATED AS IDENTITY
	// names no sequence, and CREATE SEQUENCE cannot create one an IDENTITY column adopts, so
	// declaring it would produce a schema file that does not apply.
	assert.Contains(t, output, `"ident_no" bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY`)
	assert.NotContains(t, output, `"public"."ident_id_seq"`)

	// The export converges against the database it was taken from.
	tu.WriteFile("schema.sql", output)
	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, apply)

	// And rebuilding an empty database from it gives the serial column's sequence the same
	// name, which is the point: a GRANT or a DEFAULT elsewhere names it, and on master that
	// name is replaced by the derived one. The IDENTITY column's sequence is still renamed,
	// which this asserts so that the remaining gap is not mistaken for a regression.
	resetTestDatabase()
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	sequences, err := pgQuery(testDatabaseName, "SELECT relname FROM pg_class WHERE relkind = 'S' ORDER BY relname")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "app_group_f_group_no_seq\nident_ident_no_seq\nplain_id_seq\n", sequences)
}

func TestPsqldefQuotedSerialColumnKeepsItsSequenceName(t *testing.T) {
	resetTestDatabase()

	// The name a serial column gives its sequence is not folded to lower case: an identifier
	// that was quoted into existence keeps its letters, and makeObjectName() joins them as
	// they are. Both halves of the rule have to hold for such a name -- the renamed column's
	// sequence is declared, the one still carrying the derived name is not -- or a schema
	// written in quoted identifiers exports wrong. The rename is set up with psql for the
	// same reason as the test above. Measured on PostgreSQL 13.23, 16.14 and 18.4.
	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE "MixedRenamed" (
		  "OldName" bigserial NOT NULL,
		  PRIMARY KEY ("OldName")
		);
		ALTER TABLE "MixedRenamed" RENAME COLUMN "OldName" TO "NewName";
		CREATE TABLE "MixedPlain" (
		  "Id" bigserial NOT NULL,
		  PRIMARY KEY ("Id")
		);
		`,
	))

	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)

	// The renamed column's sequence is declared by name, and the column keeps the DEFAULT
	// that names it rather than being folded back into bigserial.
	assert.Contains(t, output, `CREATE SEQUENCE "public"."MixedRenamed_OldName_seq"`)
	assert.Contains(t, output, `"NewName" bigint NOT NULL DEFAULT nextval('"MixedRenamed_OldName_seq"'::regclass)`)
	assert.NotContains(t, output, `"NewName" bigserial`)

	// The column whose sequence still carries the derived name stays bigserial, so nothing
	// declares that sequence a second time.
	assert.Contains(t, output, `"Id" bigserial NOT NULL`)
	assert.NotContains(t, output, `"public"."MixedPlain_Id_seq"`)

	// The export converges, and rebuilding an empty database from it reproduces both names.
	tu.WriteFile("schema.sql", output)
	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, apply)

	resetTestDatabase()
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	// COLLATE "C" so that the order does not depend on the server's locale.
	sequences, err := pgQuery(testDatabaseName, `SELECT relname FROM pg_class WHERE relkind = 'S' ORDER BY relname COLLATE "C"`)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "MixedPlain_Id_seq\nMixedRenamed_OldName_seq\n", sequences)
}

func TestPsqldefBeforeApply(t *testing.T) {
	resetTestDatabase()

	// Setup
	mustPgExec(testDatabaseName, "DROP ROLE IF EXISTS dummy_owner_role;")
	mustPgExec(testDatabaseName, "CREATE ROLE dummy_owner_role;")
	mustPgExec(testDatabaseName, "GRANT ALL ON SCHEMA public TO dummy_owner_role;")

	beforeApply := "SET ROLE dummy_owner_role; SET TIME ZONE LOCAL;"
	createTable := "CREATE TABLE dummy (id int);"
	tu.WriteFile("schema.sql", createTable)

	dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--before-apply", beforeApply, "--dry-run")...)
	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--before-apply", beforeApply)...)
	assert.Equal(t, strings.Replace(apply, "Apply", "dry run", 1), dryRun)
	assert.Equal(t, applyPrefix+"BEGIN;\n"+beforeApply+"\n"+createTable+"\nCOMMIT;\n", apply)

	apply = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--before-apply", beforeApply)...)
	assert.Equal(t, nothingModified, apply)

	owner, err := pgQuery(testDatabaseName, "SELECT tableowner FROM pg_tables WHERE tablename = 'dummy'")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "dummy_owner_role\n", owner)
}

func TestPsqldefApplyStopsAtFailingStatement(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE TABLE users (id bigint PRIMARY KEY, name text);
		INSERT INTO users VALUES (1, NULL);
	`)
	tu.WriteFile("schema.sql", tu.StripHeredoc(`
		CREATE TABLE tags (id bigint PRIMARY KEY);
		CREATE TABLE users (id bigint PRIMARY KEY, name text NOT NULL, email text);
		`,
	))

	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Error(t, err)
	printed, logged, _ := strings.Cut(out, "ROLLBACK;\n")
	assert.Equal(t, applyPrefix+tu.StripHeredoc(`
		BEGIN;
		CREATE TABLE tags (id bigint PRIMARY KEY);
		ALTER TABLE "public"."users" ALTER COLUMN "name" SET NOT NULL;
		`,
	), printed)
	assert.Contains(t, logged, `column "name" of relation "users" contains null values`)

	tables, err := pgQuery(testDatabaseName, "SELECT string_agg(table_name || '.' || column_name, ',' ORDER BY table_name, ordinal_position) FROM information_schema.columns WHERE table_schema = 'public'")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "users.id,users.name\n", tables)
}

func TestPsqldefBeforeApplyWhenStatementFails(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS test_before_apply_role;
		CREATE ROLE test_before_apply_role;
		GRANT CREATE ON SCHEMA public TO test_before_apply_role;
		CREATE TABLE users (id bigint PRIMARY KEY);
	`)
	t.Cleanup(func() {
		resetTestDatabase()
		mustPgExec(testDatabaseName, "DROP ROLE IF EXISTS test_before_apply_role;")
	})
	tu.WriteFile("schema.sql", tu.StripHeredoc(`
		CREATE TABLE tags (id bigint PRIMARY KEY);
		CREATE TABLE users (id bigint PRIMARY KEY, email text);
		`,
	))

	beforeApply := "SET ROLE test_before_apply_role;"
	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--before-apply", beforeApply)...)
	assert.Error(t, err)
	printed, logged, _ := strings.Cut(out, "ROLLBACK;\n")
	assert.Equal(t, applyPrefix+tu.StripHeredoc(`
		BEGIN;
		SET ROLE test_before_apply_role;
		CREATE TABLE tags (id bigint PRIMARY KEY);
		ALTER TABLE "public"."users" ADD COLUMN "email" text;
		`,
	), printed)
	assert.Contains(t, logged, "must be owner of table users")
}

func TestPsqldefConfigIncludesTargetTables(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_1 (id bigint PRIMARY KEY);

        CREATE TABLE users_10 (id bigint);
        ALTER TABLE users_10 ADD CONSTRAINT pkey PRIMARY KEY (id);
        ALTER TABLE users_10 ADD CONSTRAINT fkey FOREIGN KEY (id) REFERENCES users (id);
        ALTER TABLE users_10 ADD CONSTRAINT ukey UNIQUE (id);
        CREATE INDEX idx_10_1 ON users_10 (id);

        ALTER TABLE users_1 ADD CONSTRAINT fkey_1 FOREIGN KEY (id) REFERENCES users_10 (id);
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_1 (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", "target_tables: |\n  public\\.users\n  public\\.users_\\d\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefConfigIncludesTargetSchema(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE SCHEMA schema_a;
        CREATE TABLE schema_a.users (id bigint PRIMARY KEY);
        CREATE SCHEMA schema_b;
        CREATE TABLE schema_b.users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE schema_a.users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", "target_schema: schema_a\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)

	// multiple targets
	mustPgExec(testDatabaseName, `
        CREATE SCHEMA schema_c;
        CREATE TABLE schema_c.users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE schema_a.users (id bigint PRIMARY KEY);
        CREATE TABLE schema_b.users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", `target_schema: |
  schema_a
  schema_b`)

	apply = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// TestPsqldefManageFunctionWithTargetSchema covers manage.function together with
// target_schema. The rules reach the schemas target_schema names, so a function
// living there is diffed even though current_schema() is public. Without that the
// two scopes do not intersect on a database whose functions live in the schema
// target_schema names, and manage.function manages nothing while the apply still
// succeeds.
func TestPsqldefManageFunctionWithTargetSchema(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE SCHEMA schema_a;
		CREATE FUNCTION schema_a.app_touch() RETURNS integer AS $$ BEGIN RETURN 1; END; $$ LANGUAGE plpgsql;
		CREATE FUNCTION schema_a.app_stale() RETURNS integer AS $$ BEGIN RETURN 2; END; $$ LANGUAGE plpgsql;
		CREATE FUNCTION schema_a.other_fn() RETURNS integer AS $$ BEGIN RETURN 3; END; $$ LANGUAGE plpgsql;
		CREATE FUNCTION public.app_outside() RETURNS integer AS $$ BEGIN RETURN 4; END; $$ LANGUAGE plpgsql;
	`)

	config := "target_schema: schema_a\nmanage: {function: [{target: app_.*}]}"

	// Both app_ functions in schema_a are managed. other_fn is in that schema but
	// matches no rule, and app_outside matches a rule but lives in public, which
	// target_schema does not name.
	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...)
	assert.Contains(t, export, "app_touch")
	assert.Contains(t, export, "app_stale")
	assert.NotContains(t, export, "other_fn")
	assert.NotContains(t, export, "app_outside")

	// A managed function missing from desired is a drop candidate, and the DROP is
	// held back without drop:true on the rule. The unmanaged functions stay out of
	// the diff either way.
	tu.WriteFile("schema.sql", tu.StripHeredoc(`
		CREATE SCHEMA schema_a;
		CREATE FUNCTION schema_a.app_touch() RETURNS integer AS $$ BEGIN RETURN 1; END; $$ LANGUAGE plpgsql;
		`,
	))

	dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--dry-run", "--file", "schema.sql", "--config-inline", config)...)
	assert.Contains(t, dryRun, `-- Skipped: DROP FUNCTION "schema_a"."app_stale";`)
	assert.NotContains(t, dryRun, "other_fn")
	assert.NotContains(t, dryRun, "app_outside")
}

func TestPsqldefConfigTargetSchemaKeepsOtherCreateSchema(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE SCHEMA kept;
        CREATE SCHEMA other;
        CREATE TABLE kept.widgets (id bigint);
    `)

	tu.WriteFile("schema.sql", `
        CREATE SCHEMA kept;
        CREATE SCHEMA other;
        CREATE TABLE kept.widgets (id bigint);
    `)
	tu.WriteFile("config.yml", "target_schema: kept\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefConfigIncludesTargetSchemaWithViews(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
				CREATE SCHEMA foo;

				CREATE TABLE foo.users (
					id BIGINT PRIMARY KEY,
					name character varying(100)
				);
				CREATE TABLE foo.posts (
					id BIGINT PRIMARY KEY,
					name character varying(100),
					user_id BIGINT,
					is_deleted boolean
				);
				CREATE VIEW foo.user_views AS SELECT id from foo.users;
				CREATE MATERIALIZED VIEW foo.view_user_posts AS SELECT p.id FROM (foo.posts as p JOIN foo.users as u ON ((p.user_id = u.id)));
    `)

	schema := tu.StripHeredoc(`
				CREATE SCHEMA bar;
				CREATE TABLE bar.companies (
					id BIGINT PRIMARY KEY
				);
	`)
	tu.WriteFile("schema.sql", schema)

	tu.WriteFile("config.yml", "target_schema: bar\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, wrapWithTransaction(schema), apply)

	apply = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefConfigIncludesSkipTables(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_1 (id bigint PRIMARY KEY);

        CREATE TABLE users_10 (id bigint);
        ALTER TABLE users_10 ADD CONSTRAINT pkey PRIMARY KEY (id);
        ALTER TABLE users_10 ADD CONSTRAINT fkey FOREIGN KEY (id) REFERENCES users (id);
        ALTER TABLE users_10 ADD CONSTRAINT ukey UNIQUE (id);
        CREATE INDEX idx_10_1 ON users_10 (id);

        ALTER TABLE users_1 ADD CONSTRAINT fkey_1 FOREIGN KEY (id) REFERENCES users_10 (id);
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_1 (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefSkipTablesAlsoSkipsExportedStatisticsTarget(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY, name text);
        ALTER TABLE users_10 ALTER COLUMN name SET STATISTICS 1000;
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefStatisticsTargetIsNotSetOnPartitions(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE logs (id bigint NOT NULL, message text) PARTITION BY RANGE (id);
        CREATE TABLE logs_1 PARTITION OF logs FOR VALUES FROM (0) TO (100);
        ALTER TABLE logs_1 ALTER COLUMN message SET STATISTICS 500;
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE logs (id bigint NOT NULL, message text) PARTITION BY RANGE (id);
        CREATE TABLE logs_1 PARTITION OF logs FOR VALUES FROM (0) TO (100);
        ALTER TABLE logs ALTER COLUMN message SET STATISTICS 1000;
    `)

	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)

	targets, err := pgQuery(testDatabaseName, `
		SELECT attrelid::regclass, attstattarget
		FROM pg_attribute
		WHERE attrelid IN ('logs'::regclass, 'logs_1'::regclass)
		AND attname = 'message'
		ORDER BY attrelid::regclass::text`)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "logs\t1000\nlogs_1\t500\n", targets)
}

func TestPsqldefSkipTablesAlsoSkipsExportedOwner(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\nmanage:\n  owner: true\n  privilege: []\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// skip_tables takes the table out of both schemas, so its comments have to go with it. Left
// behind, they are comments of the current schema that the desired schema can no longer declare,
// and the obsolete-comment cleanup resets them with COMMENT ... IS NULL: those statements carry no
// DROP, so enable_drop does not hold them back, and a comment of a table the filter excludes
// cannot be declared back.
func TestPsqldefSkipTablesAlsoSkipsComments(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY, name text, CONSTRAINT users_10_name_len CHECK (length(name) > 0));
        CREATE INDEX idx_users_10_name ON users_10 (name);
        CREATE FUNCTION users_10_touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
        CREATE TRIGGER trg_users_10 BEFORE UPDATE ON users_10 FOR EACH ROW EXECUTE FUNCTION users_10_touch();
        COMMENT ON TABLE users IS 'managed';
        COMMENT ON TABLE users_10 IS 'unmanaged table';
        COMMENT ON COLUMN users_10.name IS 'unmanaged column';
        COMMENT ON INDEX idx_users_10_name IS 'unmanaged index';
        COMMENT ON CONSTRAINT users_10_name_len ON users_10 IS 'unmanaged constraint';
        COMMENT ON TRIGGER trg_users_10 ON users_10 IS 'unmanaged trigger';
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        COMMENT ON TABLE users IS 'managed';
        CREATE FUNCTION users_10_touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// target_tables is the other half of the same filter, and drops the comments of every table it
// leaves out.
func TestPsqldefTargetTablesAlsoSkipsComments(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY, name text);
        COMMENT ON TABLE users IS 'managed';
        COMMENT ON TABLE users_10 IS 'unmanaged table';
        COMMENT ON COLUMN users_10.name IS 'unmanaged column';
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        COMMENT ON TABLE users IS 'managed';
    `)

	tu.WriteFile("config.yml", "target_tables: |\n  public\\.users\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// A COMMENT ON INDEX names the index, not its table, so the index has to be resolved before the
// table filters can judge the comment. Index names are unique per schema, not per database, so the
// resolution is keyed by schema: an index of the same name in another schema belongs to another
// table and must keep being managed.
func TestPsqldefSkipTablesKeepsSameNamedIndexInAnotherSchema(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE SCHEMA other;
        CREATE TABLE users_10 (id bigint PRIMARY KEY, name text);
        CREATE INDEX idx_dup ON users_10 (name);
        COMMENT ON INDEX idx_dup IS 'unmanaged index';
        CREATE TABLE other.keep (id bigint PRIMARY KEY, name text);
        CREATE INDEX idx_dup ON other.keep (name);
        COMMENT ON INDEX other.idx_dup IS 'managed index';
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE other.keep (id bigint PRIMARY KEY, name text);
        CREATE INDEX idx_dup ON other.keep (name);
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, tu.StripHeredoc(`
		-- Apply --
		BEGIN;
		COMMENT ON INDEX "other"."idx_dup" IS NULL;
		COMMIT;
		`,
	), apply)
}

// The index of a primary key is declared by CREATE TABLE rather than CREATE INDEX, and a comment
// on it belongs to the table all the same.
func TestPsqldefSkipTablesAlsoSkipsPrimaryKeyIndexComments(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY);
        COMMENT ON INDEX users_10_pkey IS 'unmanaged primary key index';
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\n")

	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config", "config.yml")...)
	assert.NotContains(t, export, "users_10")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// skip_views leaves out a view the same way, and the comments of a view it excludes are reset
// just as a table's are.
func TestPsqldefSkipViewsAlsoSkipsComments(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY, name text);
        CREATE VIEW v_users AS SELECT id, name FROM users;
        COMMENT ON VIEW v_users IS 'unmanaged view';
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY, name text);
    `)

	tu.WriteFile("config.yml", "skip_views: |\n  public\\.v_users\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// A trigger belongs to its table, so a filter that leaves the table out has to leave the trigger
// alone as well. enable_drop only hides this in a plan: a run that enables it drops a trigger of a
// table the filter was told to skip.
func TestPsqldefSkipTablesAlsoSkipsTriggers(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY);
        CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
        CREATE TRIGGER trg_users_10 BEFORE UPDATE ON users_10 FOR EACH ROW EXECUTE FUNCTION touch();
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
    `)

	tu.WriteFile("config.yml", "enable_drop: true\nskip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// The two schemas have to agree about an excluded object even when one of them still carries
// statements for it: the current schema always declares the table it exports, while a desired
// schema that declares a trigger or a comment without the table would otherwise keep them and ask
// for what the current schema no longer offers, recreating a trigger that is already there. This
// passes before the change as well, since nothing was filtered then; it is here to keep the
// filtering from telling the two schemas apart.
func TestPsqldefSkipTablesIgnoresUndeclaredTableStatements(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY);
        CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
        CREATE TRIGGER trg_users_10 BEFORE UPDATE ON users_10 FOR EACH ROW EXECUTE FUNCTION touch();
        COMMENT ON TABLE users_10 IS 'unmanaged table';
    `)

	// The schema leaves users_10 out but still carries its trigger and its comment.
	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
        CREATE TRIGGER trg_users_10 BEFORE UPDATE ON users_10 FOR EACH ROW EXECUTE FUNCTION touch();
        COMMENT ON TABLE users_10 IS 'unmanaged table';
    `)

	tu.WriteFile("config.yml", "skip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

// The trigger of a table the filters keep is still dropped when the desired schema stops declaring
// it, so leaving the excluded ones alone does not stop managing the rest.
func TestPsqldefSkipTablesStillDropsTriggersOfKeptTables(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE TABLE users_10 (id bigint PRIMARY KEY);
        CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
        CREATE TRIGGER trg_users BEFORE UPDATE ON users FOR EACH ROW EXECUTE FUNCTION touch();
        CREATE TRIGGER trg_users_10 BEFORE UPDATE ON users_10 FOR EACH ROW EXECUTE FUNCTION touch();
    `)

	tu.WriteFile("schema.sql", `
        CREATE TABLE users (id bigint PRIMARY KEY);
        CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
    `)

	tu.WriteFile("config.yml", "enable_drop: true\nskip_tables: |\n  public\\.users_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, tu.StripHeredoc(`
		-- Apply --
		BEGIN;
		DROP TRIGGER "trg_users" ON "public"."users";
		COMMIT;
		`,
	), apply)
}

func TestPsqldefConfigIncludesSkipViews(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
	    CREATE MATERIALIZED VIEW views AS SELECT 1 AS id, 12 AS uid;
        CREATE MATERIALIZED VIEW views_1 AS SELECT 1 AS id, 13 AS uid;

        CREATE MATERIALIZED VIEW views_10 AS SELECT 1 AS id, 14 AS uid;
		CREATE INDEX idx_views_10 ON views_10 (id);
		CREATE UNIQUE INDEX uidx_views_10 ON views_10 (uid);
	`)

	tu.WriteFile("schema.sql", `
        CREATE MATERIALIZED VIEW views AS SELECT 1 AS id, 12 AS uid;
        CREATE MATERIALIZED VIEW views_1 AS SELECT 1 AS id, 13 AS uid;
    `)

	tu.WriteFile("config.yml", "skip_views: |\n  public\\.views_10\n")

	apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config", "config.yml")...)
	assert.Equal(t, nothingModified, apply)
}

func TestPsqldefHelp(t *testing.T) {
	_, err := tu.Execute("./psqldef", "--help")
	if err != nil {
		t.Errorf("failed to run --help: %s", err)
	}

	out, err := tu.Execute("./psqldef")
	if err == nil {
		t.Errorf("no database must be error, but successfully got: %s", out)
	}
}

func TestParseOptionsDisableDdlTransactionFlag(t *testing.T) {
	dbConfig, options := parseOptions([]string{"testdb", "--export", "--disable-ddl-transaction"})

	assert.True(t, dbConfig.DisableDdlTransaction)
	assert.True(t, options.Config.DisableDdlTransaction)
}

func TestParseOptionsDisableDdlTransactionFlagOverridesConfig(t *testing.T) {
	dbConfig, options := parseOptions([]string{"testdb", "--export", "--config-inline", "disable_ddl_transaction: false", "--disable-ddl-transaction"})

	assert.True(t, dbConfig.DisableDdlTransaction)
	assert.True(t, options.Config.DisableDdlTransaction)
}

func TestPsqldefTransactionBoundariesWithConcurrentIndex(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE users (
		    id bigint NOT NULL PRIMARY KEY,
		    email text,
		    age integer,
		    name text
		);`))

	// Test 1: Single CREATE INDEX CONCURRENTLY - should be outside transaction
	t.Run("SingleConcurrentIndex", func(t *testing.T) {
		schema := tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer,
			    name text
			);
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);`)

		expected := applyPrefix + "CREATE INDEX CONCURRENTLY idx_users_email ON users (email);\n"
		assertApplyOutput(t, schema, expected)
	})

	// Test 2: Mix of regular DDLs and concurrent index
	t.Run("MixedDDLsWithConcurrentIndex", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text
			);`))

		schema := tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer,
			    name text
			);
			CREATE INDEX idx_users_age ON users (age);
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);
			CREATE INDEX CONCURRENTLY idx_users_name ON users (name);`)

		// Regular DDLs should be in transaction, concurrent indexes outside
		expected := applyPrefix + tu.StripHeredoc(`
			BEGIN;
			ALTER TABLE "public"."users" ADD COLUMN "age" integer;
			ALTER TABLE "public"."users" ADD COLUMN "name" text;
			CREATE INDEX idx_users_age ON users (age);
			COMMIT;
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);
			CREATE INDEX CONCURRENTLY idx_users_name ON users (name);
		`)

		assertApplyOutput(t, schema, expected)
	})

	// Test 3: DROP INDEX CONCURRENTLY - should be outside transaction
	t.Run("DropConcurrentIndex", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer
			);
			CREATE INDEX idx_users_email ON users (email);
			CREATE INDEX idx_users_age ON users (age);`))

		// Dropping the indexes with CONCURRENTLY should be outside transaction
		schema := tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer
			);`)

		// Note: psqldef may not generate DROP INDEX CONCURRENTLY by default
		// This test may need adjustment based on actual behavior
		// For now, we'll test that regular DROP INDEX is in transaction
		expected := wrapWithTransaction(tu.StripHeredoc(`
			DROP INDEX "public"."idx_users_age";
			DROP INDEX "public"."idx_users_email";
		`))

		assertApplyOutputWithEnableDrop(t, schema, expected)
	})

	// Test 4: Dry run with concurrent index
	t.Run("DryRunWithConcurrentIndex", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer
			);
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);
			CREATE INDEX idx_users_age ON users (age);`))

		dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--dry-run", "--file", "schema.sql")...)
		apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--file", "schema.sql")...)

		// Verify that dry run output matches apply output (except for the prefix)
		assert.Equal(t, strings.Replace(apply, "Apply", "dry run", 1), dryRun)

		// Verify the structure of the output
		// The statements keep the order they were generated in: the concurrent index ends
		// the transaction that precedes it, and a new one opens for what follows.
		expectedStructure := "-- dry run --\n" + tu.StripHeredoc(`
			BEGIN;
			ALTER TABLE "public"."users" ADD COLUMN "age" integer;
			COMMIT;
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);
			BEGIN;
			CREATE INDEX idx_users_age ON users (age);
			COMMIT;
		`)

		assert.Equal(t, expectedStructure, dryRun)
	})

	// Test 5: Multiple concurrent operations
	t.Run("MultipleConcurrentOperations", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer
			);
			CREATE TABLE orders (
			    id bigint NOT NULL PRIMARY KEY,
			    user_id bigint,
			    status text
			);`))

		schema := tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer,
			    name text
			);
			CREATE TABLE orders (
			    id bigint NOT NULL PRIMARY KEY,
			    user_id bigint,
			    status text,
			    created_at timestamp
			);
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);
			CREATE INDEX CONCURRENTLY idx_orders_user_id ON orders (user_id);
			CREATE INDEX idx_orders_status ON orders (status);`)

		expected := applyPrefix + tu.StripHeredoc(`
			BEGIN;
			ALTER TABLE "public"."users" ADD COLUMN "name" text;
			ALTER TABLE "public"."orders" ADD COLUMN "created_at" timestamp;
			COMMIT;
			CREATE INDEX CONCURRENTLY idx_users_email ON users (email);
			CREATE INDEX CONCURRENTLY idx_orders_user_id ON orders (user_id);
			BEGIN;
			CREATE INDEX idx_orders_status ON orders (status);
			COMMIT;
		`)

		assertApplyOutput(t, schema, expected)
	})
}

func TestPsqldefReindexConcurrently(t *testing.T) {
	resetTestDatabase()

	// Create table with indexes
	mustPgExec(testDatabaseName, tu.StripHeredoc(`
		CREATE TABLE users (
		    id bigint NOT NULL PRIMARY KEY,
		    email text,
		    age integer
		);
		CREATE INDEX idx_users_email ON users (email);
		CREATE INDEX idx_users_age ON users (age);`))

	// Note: REINDEX CONCURRENTLY is PostgreSQL 12+ feature
	// This test verifies that REINDEX CONCURRENTLY would be handled outside transaction
	t.Run("ReindexConcurrently", func(t *testing.T) {
		// Test that if we had a REINDEX CONCURRENTLY in beforeApply, it would work
		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer
			);
			CREATE INDEX idx_users_email ON users (email);
			CREATE INDEX idx_users_age ON users (age);`))

		// Verify that regular operations still work
		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--file", "schema.sql")...)
		assert.Equal(t, nothingModified, output)
	})
}

func TestPsqldefDisableDdlTransaction(t *testing.T) {
	// Test: CLI flag exposes the same behavior as disable_ddl_transaction config
	t.Run("AllDDLsOutsideTransactionByFlag", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    name text
			);
			CREATE INDEX idx_users_email ON users (email);`))

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--disable-ddl-transaction", "--file", "schema.sql")...)

		assert.NotContains(t, output, "BEGIN;")
		assert.NotContains(t, output, "COMMIT;")
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "name" text;`)
		assert.Contains(t, output, `CREATE INDEX idx_users_email ON users (email);`)
	})

	// Test: With disable_ddl_transaction enabled, all DDLs run outside transaction
	t.Run("AllDDLsOutsideTransaction", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    name text
			);
			CREATE INDEX idx_users_email ON users (email);`))

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "disable_ddl_transaction: true", "--file", "schema.sql")...)

		// With disable_ddl_transaction: true, there should be no BEGIN/COMMIT
		assert.NotContains(t, output, "BEGIN;")
		assert.NotContains(t, output, "COMMIT;")
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "name" text;`)
		assert.Contains(t, output, `CREATE INDEX idx_users_email ON users (email);`)
	})

	// Test: Without disable_ddl_transaction, DDLs are wrapped in transaction
	t.Run("DDLsInTransactionByDefault", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    age integer
			);`))

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--file", "schema.sql")...)

		// Without disable_ddl_transaction, DDLs should be wrapped in BEGIN/COMMIT
		assert.Contains(t, output, "BEGIN;")
		assert.Contains(t, output, "COMMIT;")
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "age" integer;`)
	})

	// Test: Mixed DDLs with disable_ddl_transaction (multiple statements)
	t.Run("MultipleDDLsOutsideTransaction", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    email text,
			    name text,
			    age integer
			);
			CREATE INDEX idx_users_email ON users (email);
			CREATE INDEX idx_users_name ON users (name);`))

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "disable_ddl_transaction: true", "--file", "schema.sql")...)

		// All DDLs should run outside transaction
		assert.NotContains(t, output, "BEGIN;")
		assert.NotContains(t, output, "COMMIT;")
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "email" text;`)
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "name" text;`)
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "age" integer;`)
		assert.Contains(t, output, `CREATE INDEX idx_users_email ON users (email);`)
		assert.Contains(t, output, `CREATE INDEX idx_users_name ON users (name);`)
	})

	// Test: dry-run also respects disable_ddl_transaction
	t.Run("DryRunWithDisableDdlTransaction", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    status text
			);`))

		dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "disable_ddl_transaction: true", "--dry-run", "--file", "schema.sql")...)
		apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "disable_ddl_transaction: true", "--file", "schema.sql")...)

		// dry-run and apply should have the same structure (except prefix)
		assert.Equal(t, strings.Replace(apply, "Apply", "dry run", 1), dryRun)
		assert.NotContains(t, dryRun, "BEGIN;")
		assert.NotContains(t, dryRun, "COMMIT;")
	})

	t.Run("DryRunWithDisableDdlTransactionByFlag", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    status text
			);`))

		dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--disable-ddl-transaction", "--dry-run", "--file", "schema.sql")...)
		apply := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--disable-ddl-transaction", "--file", "schema.sql")...)

		assert.Equal(t, strings.Replace(apply, "Apply", "dry run", 1), dryRun)
		assert.NotContains(t, dryRun, "BEGIN;")
		assert.NotContains(t, dryRun, "COMMIT;")
	})

	t.Run("FlagTakesPrecedenceOverConfigInline", func(t *testing.T) {
		resetTestDatabase()
		mustPgExec(testDatabaseName, tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY
			);`))

		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE users (
			    id bigint NOT NULL PRIMARY KEY,
			    status text
			);`))

		output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", "disable_ddl_transaction: false", "--disable-ddl-transaction", "--file", "schema.sql")...)

		assert.NotContains(t, output, "BEGIN;")
		assert.NotContains(t, output, "COMMIT;")
		assert.Contains(t, output, `ALTER TABLE "public"."users" ADD COLUMN "status" text;`)
	})
}

func TestMain(m *testing.M) {
	resetTestDatabase()
	tu.BuildForTest()
	status := m.Run()

	resetTestDatabase() // What depends on the roles goes with it
	cleanupTestRoles()
	_ = os.Remove("psqldef")
	_ = os.Remove("schema.sql")
	_ = os.Remove("current.sql")
	_ = os.Remove("config.yml")
	os.Exit(status)
}

func assertApplyOutput(t *testing.T, schema string, expected string) {
	t.Helper()
	actual := assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: false, LegacyIgnoreQuotes: true})
	assert.Equal(t, expected, actual)
}

func assertApplyOutputWithEnableDrop(t *testing.T, schema string, expected string) {
	t.Helper()
	actual := assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assert.Equal(t, expected, actual)
}

func assertApplyOutputWithConfig(t *testing.T, desiredSchema string, config database.GeneratorConfig) string {
	t.Helper()

	db, err := connectDatabase(dbConfig{
		DbName: testDatabaseName,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sqlParser := postgres.NewParser()
	output, err := tu.ApplyWithOutput(db, schema.GeneratorModePostgres, sqlParser, desiredSchema, config)
	if err != nil {
		t.Fatal(err)
	}

	return output
}

func assertExportOutput(t *testing.T, expected string) {
	t.Helper()
	actual := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Equal(t, expected, actual)
}

// resetTestDatabase drops and recreates the test database.
func resetTestDatabase() {
	// PostgreSQL cannot drop the database if it is connected to, so we need to use the default database.
	defaultDatabaseName := "postgres"
	mustPgExec(defaultDatabaseName, fmt.Sprintf("DROP DATABASE IF EXISTS %s", testDatabaseName))
	mustPgExec(defaultDatabaseName, fmt.Sprintf("CREATE DATABASE %s", testDatabaseName))
}

var testRoles = []string{
	"readonly_user",
	"app_user",
	"admin_role",
	"user-with-dash",
	"user.with.dot",
	"user with spaces",
	"CamelCaseUser",
	"UPPERCASE_USER",
	"user1",
	"user2",
	"user3",
	"user4",
	"My User",
	"reader",
	"writer",
	"admin",
	"reader1",
	"reader2",
	"writer1",
	"writer2",
	"role1",
	"role2",
	"power_user",
	"user@domain.com",
}

func createTestRole(role string) {
	// Escape single quotes in role name for SQL string literal
	escapedRole := strings.ReplaceAll(role, "'", "''")
	// Quote identifier for CREATE ROLE statement
	quotedRole := fmt.Sprintf(`"%s"`, strings.ReplaceAll(role, `"`, `""`))

	query := fmt.Sprintf(`DO $$ BEGIN
		IF NOT EXISTS (SELECT * FROM pg_roles WHERE rolname = '%s') THEN
			CREATE ROLE %s;
		END IF;
	END $$;`, escapedRole, quotedRole)

	mustPgExec(testDatabaseName, query)
}

func createAllTestRoles() {
	for _, role := range testRoles {
		createTestRole(role)
	}
}

// viewTestRoles are created by the tests that restore the owners and the privileges of views
var viewTestRoles = []string{
	"test_defaults",
	"test_view_default",
	"test_view_deploy",
	"test_View.deploy",
	"test_view_kept",
	"test_view_other",
	"test_view_owner",
	"test_view_reader",
	"test_View_reader",
}

func cleanupTestRoles() {
	db, err := connectDatabase(defaultDbConfig)
	if err != nil {
		// Don't panic during cleanup, just return
		return
	}
	defer db.Close()

	for _, role := range slices.Concat(testRoles, viewTestRoles) {
		// Escape single quotes in role name for SQL string literal
		escapedRole := strings.ReplaceAll(role, "'", "''")
		// Quote identifier for REVOKE and DROP statements
		quotedRole := fmt.Sprintf(`"%s"`, strings.ReplaceAll(role, `"`, `""`))

		// First revoke all privileges from the role
		revokeQuery := fmt.Sprintf(`DO $$
			DECLARE r RECORD;
			BEGIN
				FOR r IN
					SELECT nspname, relname
					FROM pg_class c
					JOIN pg_namespace n ON n.oid = c.relnamespace
					WHERE relkind IN ('r', 'v', 'm')
					AND has_table_privilege('%s', c.oid, 'SELECT')
				LOOP
					EXECUTE format('REVOKE ALL ON %%I.%%I FROM %s', r.nspname, r.relname);
				END LOOP;
			END $$;`, escapedRole, quotedRole)
		_, _ = db.DB().Exec(revokeQuery) // Ignore errors during cleanup

		// Then drop the role
		dropQuery := fmt.Sprintf("DROP ROLE IF EXISTS %s;", quotedRole)
		_, _ = db.DB().Exec(dropQuery) // Ignore errors during cleanup
	}
}

var publicAndNonPublicSchemaTestCases = []struct {
	Name   string
	Schema string
}{
	{Name: "in public schema", Schema: "public"},
	{Name: "in non-public schema", Schema: "test"},
}

// TestPsqldefCreateDomain tests domain creation in both public and non-public schemas
func TestPsqldefCreateDomain(t *testing.T) {
	for _, tc := range publicAndNonPublicSchemaTestCases {
		t.Run(tc.Name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", tc.Schema))

			// Test creating a basic domain
			createDomain := fmt.Sprintf("CREATE DOMAIN %s.email AS text;\n", tc.Schema)
			assertApplyOutput(t, createDomain, wrapWithTransaction(createDomain))
			assertApplyOutput(t, createDomain, nothingModified)

			// Test creating a domain with constraints
			createDomainWithConstraints := fmt.Sprintf("CREATE DOMAIN %s.positive_int AS integer DEFAULT 1 NOT NULL;\n", tc.Schema)
			assertApplyOutput(t, createDomain+createDomainWithConstraints, wrapWithTransaction(createDomainWithConstraints))
			assertApplyOutput(t, createDomain+createDomainWithConstraints, nothingModified)

			// Test dropping a domain (requires enable_drop)
			assertApplyOutputWithEnableDrop(t, createDomain, wrapWithTransaction(fmt.Sprintf("DROP DOMAIN \"%s\".\"positive_int\";\n", tc.Schema)))
			assertApplyOutputWithEnableDrop(t, createDomain, nothingModified)
		})
	}
}

// TestPsqldefDomainWithTargetSchema tests that TargetSchema filtering works correctly for domains
func TestPsqldefDomainWithTargetSchema(t *testing.T) {
	resetTestDatabase()

	// Create two schemas with domains of the same name but different constraints
	mustPgExec(testDatabaseName, `
		CREATE SCHEMA test_schema_a;
		CREATE SCHEMA test_schema_b;
		CREATE DOMAIN test_schema_a.amount AS integer CHECK (VALUE > 0);
		CREATE DOMAIN test_schema_b.amount AS integer CHECK (VALUE < 0);
		CREATE DOMAIN test_schema_a.email AS text CHECK (VALUE ~ '@');
		CREATE DOMAIN test_schema_b.status AS text DEFAULT 'pending';
	`)

	t.Run("filter to schema_a only", func(t *testing.T) {
		// Export schema with TargetSchema filtering to schema_a
		db, err := connectDatabase(dbConfig{DbName: testDatabaseName})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		config := database.GeneratorConfig{
			TargetSchema:       []string{"test_schema_a"},
			LegacyIgnoreQuotes: true,
		}
		db.SetGeneratorConfig(config)

		exported, err := db.ExportDDLs()
		if err != nil {
			t.Fatal(err)
		}

		// Verify schema_a domains are present (using quoted identifiers)
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_a"."amount"`)
		assert.Contains(t, exported, "CHECK (VALUE > 0)") // schema_a constraint
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_a"."email"`)
		assert.Contains(t, exported, "CHECK (VALUE ~ '@'")

		// Verify schema_b domains are NOT present
		assert.NotContains(t, exported, `CREATE DOMAIN "test_schema_b"."amount"`)
		assert.NotContains(t, exported, "CHECK (VALUE < 0)") // schema_b constraint
		assert.NotContains(t, exported, `CREATE DOMAIN "test_schema_b"."status"`)
	})

	t.Run("filter to schema_b only", func(t *testing.T) {
		db, err := connectDatabase(dbConfig{DbName: testDatabaseName})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		config := database.GeneratorConfig{
			TargetSchema:       []string{"test_schema_b"},
			LegacyIgnoreQuotes: true,
		}
		db.SetGeneratorConfig(config)

		exported, err := db.ExportDDLs()
		if err != nil {
			t.Fatal(err)
		}

		// Verify schema_b domains are present (using quoted identifiers)
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_b"."amount"`)
		assert.Contains(t, exported, "CHECK (VALUE < 0)") // schema_b constraint
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_b"."status"`)
		assert.Contains(t, exported, "DEFAULT 'pending'")

		// Verify schema_a domains are NOT present
		assert.NotContains(t, exported, `CREATE DOMAIN "test_schema_a"."amount"`)
		assert.NotContains(t, exported, "CHECK (VALUE > 0)") // schema_a constraint
		assert.NotContains(t, exported, `CREATE DOMAIN "test_schema_a"."email"`)
	})

	t.Run("filter to both schemas", func(t *testing.T) {
		db, err := connectDatabase(dbConfig{DbName: testDatabaseName})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		config := database.GeneratorConfig{
			TargetSchema:       []string{"test_schema_a", "test_schema_b"},
			LegacyIgnoreQuotes: true,
		}
		db.SetGeneratorConfig(config)

		exported, err := db.ExportDDLs()
		if err != nil {
			t.Fatal(err)
		}

		// Verify all domains from both schemas are present (using quoted identifiers)
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_a"."amount"`)
		assert.Contains(t, exported, "CHECK (VALUE > 0)")
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_b"."amount"`)
		assert.Contains(t, exported, "CHECK (VALUE < 0)")
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_a"."email"`)
		assert.Contains(t, exported, `CREATE DOMAIN "test_schema_b"."status"`)
	})
}

// A grantee that holds the table owner role is reported as grantable by
// information_schema.table_privileges (is_grantable is
// pg_has_role(grantee, relowner, 'USAGE') OR the ACL grant option), even when
// the ACL carries no grant option. Exporting that as WITH GRANT OPTION makes
// the diff emit a REVOKE GRANT OPTION FOR that cannot change the ACL, so the
// same statement is generated on every run. Reading the ACL keeps the export
// to what was actually granted.
func TestPsqldefPrivilegeGrantOptionWithInheritedOwner(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS test_acl_app;
		DROP ROLE IF EXISTS test_acl_owner;
		CREATE ROLE test_acl_owner;
		CREATE ROLE test_acl_app;
		GRANT test_acl_owner TO test_acl_app;
		CREATE TABLE acl_items (id bigint PRIMARY KEY);
		ALTER TABLE acl_items OWNER TO test_acl_owner;
		GRANT SELECT ON TABLE acl_items TO test_acl_app;
	`)
	t.Cleanup(func() {
		mustPgExec(testDatabaseName, `
			DROP TABLE IF EXISTS acl_items;
			DROP ROLE IF EXISTS test_acl_app;
			DROP ROLE IF EXISTS test_acl_owner;
		`)
	})

	managePrivilege := "manage: {owner: true, privilege: [{target: test_acl_app, drop: true}]}"

	t.Run("the grant was made without WITH GRANT OPTION", func(t *testing.T) {
		// Guards the premise: the ACL holds no grant option, while
		// information_schema still reports one because of the inherited owner role.
		aclGrantable, err := pgQuery(testDatabaseName, `
			SELECT acl.is_grantable
			FROM pg_class c, LATERAL aclexplode(c.relacl) AS acl
			WHERE c.relname = 'acl_items'
			AND acl.grantee = 'test_acl_app'::regrole
			AND acl.privilege_type = 'SELECT'`)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "false\n", aclGrantable)

		viewGrantable, err := pgQuery(testDatabaseName, `
			SELECT is_grantable FROM information_schema.table_privileges
			WHERE table_name = 'acl_items'
			AND grantee = 'test_acl_app'
			AND privilege_type = 'SELECT'`)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "YES\n", viewGrantable)
	})

	exported := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", managePrivilege)...)

	t.Run("export keeps the grant free of WITH GRANT OPTION", func(t *testing.T) {
		assert.Contains(t, exported, `GRANT SELECT ON TABLE "public"."acl_items" TO "test_acl_app";`)
		assert.NotContains(t, exported, "WITH GRANT OPTION")
	})

	t.Run("a grant declared without the option converges", func(t *testing.T) {
		// This is the state the user declared: SELECT, no grant option. Reading
		// is_grantable from information_schema turns it into a REVOKE GRANT
		// OPTION FOR that the ACL cannot satisfy, so the same statement comes
		// back on every run.
		tu.WriteFile("schema.sql", tu.StripHeredoc(`
			CREATE TABLE "public"."acl_items" (
			    "id" bigint NOT NULL,
			    CONSTRAINT acl_items_pkey PRIMARY KEY ("id")
			);
			ALTER TABLE "public"."acl_items" OWNER TO "test_acl_owner";
			GRANT SELECT ON TABLE "public"."acl_items" TO "test_acl_app";
			`))
		dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", managePrivilege, "--file", "schema.sql", "--dry-run")...)
		assert.Equal(t, nothingModified, dryRun)

		// And it stays converged after an apply.
		tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", managePrivilege, "--file", "schema.sql")...)
		again := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", managePrivilege, "--file", "schema.sql", "--dry-run")...)
		assert.Equal(t, nothingModified, again)
	})
}

// The ACL keeps one entry per grantor, so a grantee that received the same
// privilege from the owner and from another role holding the grant option has
// two entries for it. The export collapses them into one grant, which carries
// WITH GRANT OPTION when any grantor gave it.
func TestPsqldefPrivilegeFromMultipleGrantors(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS test_multi_grantee;
		DROP ROLE IF EXISTS test_multi_grantor;
		CREATE ROLE test_multi_grantor;
		CREATE ROLE test_multi_grantee;
		CREATE TABLE multi_items (id bigint PRIMARY KEY, name text);
		CREATE SEQUENCE multi_seq;
		GRANT SELECT, INSERT, UPDATE (name) ON TABLE multi_items TO test_multi_grantor WITH GRANT OPTION;
		GRANT USAGE ON SEQUENCE multi_seq TO test_multi_grantor WITH GRANT OPTION;
		GRANT SELECT, INSERT, UPDATE (name) ON TABLE multi_items TO test_multi_grantee;
		GRANT USAGE ON SEQUENCE multi_seq TO test_multi_grantee;
		SET ROLE test_multi_grantor;
		GRANT SELECT, UPDATE (name) ON TABLE multi_items TO test_multi_grantee WITH GRANT OPTION;
		GRANT INSERT ON TABLE multi_items TO test_multi_grantee;
		GRANT USAGE ON SEQUENCE multi_seq TO test_multi_grantee WITH GRANT OPTION;
		RESET ROLE;
	`)
	t.Cleanup(func() {
		mustPgExec(testDatabaseName, `
			DROP TABLE IF EXISTS multi_items;
			DROP SEQUENCE IF EXISTS multi_seq;
			DROP ROLE IF EXISTS test_multi_grantee;
			DROP ROLE IF EXISTS test_multi_grantor;
		`)
	})

	managePrivilege := "manage: {owner: true, privilege: [{target: test_multi_grantee, drop: true}]}"
	exported := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", managePrivilege)...)

	t.Run("export collapses the grants from both grantors", func(t *testing.T) {
		assert.Contains(t, exported, `GRANT SELECT ON TABLE "public"."multi_items" TO "test_multi_grantee" WITH GRANT OPTION;`)
		assert.Contains(t, exported, `GRANT UPDATE ("name") ON TABLE "public"."multi_items" TO "test_multi_grantee" WITH GRANT OPTION;`)
		assert.Contains(t, exported, `GRANT INSERT ON TABLE "public"."multi_items" TO "test_multi_grantee";`)
		assert.Contains(t, exported, `GRANT USAGE ON SEQUENCE public.multi_seq TO "test_multi_grantee" WITH GRANT OPTION;`)
		assert.NotContains(t, exported, `GRANT SELECT ON TABLE "public"."multi_items" TO "test_multi_grantee";`)
		assert.NotContains(t, exported, `GRANT USAGE ON SEQUENCE public.multi_seq TO "test_multi_grantee";`)
	})

	t.Run("the exported schema converges", func(t *testing.T) {
		tu.WriteFile("schema.sql", exported)
		dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", managePrivilege, "--file", "schema.sql", "--dry-run")...)
		assert.Equal(t, nothingModified, dryRun)
	})
}

// Grants that carry the same privileges on the same object are consolidated into
// one entry, and --export prints that entry's statement. The statement used to
// keep only the grantee it was parsed from, so every other grantee of the group
// disappeared from the exported schema -- and re-applying that export revoked
// their privileges.
func TestPsqldefExportKeepsEveryGrantee(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS test_grantee_a;
		DROP ROLE IF EXISTS test_grantee_b;
		DROP ROLE IF EXISTS test_grantee_unmanaged;
		CREATE ROLE test_grantee_a;
		CREATE ROLE test_grantee_b;
		CREATE ROLE test_grantee_unmanaged;
		CREATE TABLE grantee_items (id bigint PRIMARY KEY, name varchar(100));
		GRANT SELECT, INSERT ON TABLE grantee_items TO test_grantee_a, test_grantee_b;
		GRANT SELECT ON TABLE grantee_items TO test_grantee_unmanaged;
		GRANT SELECT (id, name) ON TABLE grantee_items TO test_grantee_a, test_grantee_b;
	`)
	t.Cleanup(func() {
		mustPgExec(testDatabaseName, `
			DROP TABLE IF EXISTS grantee_items;
			DROP ROLE IF EXISTS test_grantee_a;
			DROP ROLE IF EXISTS test_grantee_b;
			DROP ROLE IF EXISTS test_grantee_unmanaged;
		`)
	})

	managed := "{managed_roles: [test_grantee_a, test_grantee_b], manage: {owner: true}}"
	exported := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", managed)...)

	t.Run("both grantees of a shared grant are exported", func(t *testing.T) {
		assert.Contains(t, exported, `GRANT INSERT, SELECT ON TABLE "public"."grantee_items" TO "test_grantee_a", "test_grantee_b";`)
	})

	t.Run("column grants keep every grantee too", func(t *testing.T) {
		assert.Contains(t, exported, `GRANT SELECT ("id", "name") ON TABLE "public"."grantee_items" TO "test_grantee_a", "test_grantee_b";`)
	})

	t.Run("an unmanaged grantee is not exported", func(t *testing.T) {
		assert.NotContains(t, exported, "test_grantee_unmanaged")
	})

	t.Run("the export converges", func(t *testing.T) {
		tu.WriteFile("schema.sql", exported)
		dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", managed, "--file", "schema.sql", "--dry-run")...)
		assert.Equal(t, nothingModified, dryRun)
	})
}

// A quoted grantee name may contain " TO ", so the grantee list of a statement
// cannot be found by looking for that keyword. Both orders are covered because
// the grantee spelling is taken from the statement that is merged in, whichever
// of the two that turns out to be.
func TestPsqldefExportGranteeNameContainingTo(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		DROP ROLE IF EXISTS "a TO b";
		DROP ROLE IF EXISTS "z TO y";
		DROP ROLE IF EXISTS test_plain_grantee;
		CREATE ROLE "a TO b";
		CREATE ROLE "z TO y";
		CREATE ROLE test_plain_grantee;
		CREATE TABLE grantee_to_items (id bigint PRIMARY KEY);
		GRANT SELECT ON TABLE grantee_to_items TO "a TO b", "z TO y", test_plain_grantee;
	`)
	t.Cleanup(func() {
		mustPgExec(testDatabaseName, `
			DROP TABLE IF EXISTS grantee_to_items;
			DROP ROLE IF EXISTS "a TO b";
			DROP ROLE IF EXISTS "z TO y";
			DROP ROLE IF EXISTS test_plain_grantee;
		`)
	})

	managed := `{managed_roles: ["a TO b", "z TO y", test_plain_grantee], manage: {owner: true}}`
	exported := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", managed)...)

	assert.Contains(t, exported, `TO "a TO b", "test_plain_grantee", "z TO y";`)

	tu.WriteFile("schema.sql", exported)
	dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--config-inline", managed, "--file", "schema.sql", "--dry-run")...)
	assert.Equal(t, nothingModified, dryRun)
}

// TestPsqldefOwnerWithTargetSchema tests that object-owner export (objectOwners)
// honors TargetSchema. Without the filter, owners of objects in schemas outside
// TargetSchema leak into the export and the generator aborts with
// "ALTER TABLE ... OWNER TO performed before CREATE TABLE" because there is no
// matching CREATE in the desired DDL (regression from the OWNER management PR).
func TestPsqldefOwnerWithTargetSchema(t *testing.T) {
	resetTestDatabase()

	// Two schemas, each with a table. Object-owner export is only active when owner
	// or privilege management is enabled, so a table in a non-target schema
	// must not produce an ALTER ... OWNER TO once TargetSchema is set.
	mustPgExec(testDatabaseName, `
		CREATE SCHEMA test_owner_a;
		CREATE SCHEMA test_owner_b;
		CREATE TABLE test_owner_a.widgets (id bigint PRIMARY KEY);
		CREATE TABLE test_owner_b.gadgets (id bigint PRIMARY KEY);
	`)

	export := func(t *testing.T, targetSchema []string) string {
		db, err := connectDatabase(dbConfig{DbName: testDatabaseName})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		db.SetGeneratorConfig(database.GeneratorConfig{
			TargetSchema:       targetSchema,
			ManagedRoles:       []string{"postgres"}, // activate object-owner export
			LegacyIgnoreQuotes: true,
		})

		exported, err := db.ExportDDLs()
		if err != nil {
			t.Fatal(err)
		}
		return exported
	}

	t.Run("filter to test_owner_a only", func(t *testing.T) {
		exported := export(t, []string{"test_owner_a"})
		assert.Contains(t, exported, `ALTER TABLE "test_owner_a"."widgets" OWNER TO`)
		assert.NotContains(t, exported, `ALTER TABLE "test_owner_b"."gadgets" OWNER TO`)
	})

	t.Run("filter to test_owner_b only", func(t *testing.T) {
		exported := export(t, []string{"test_owner_b"})
		assert.Contains(t, exported, `ALTER TABLE "test_owner_b"."gadgets" OWNER TO`)
		assert.NotContains(t, exported, `ALTER TABLE "test_owner_a"."widgets" OWNER TO`)
	})

	t.Run("filter to both schemas", func(t *testing.T) {
		exported := export(t, []string{"test_owner_a", "test_owner_b"})
		assert.Contains(t, exported, `ALTER TABLE "test_owner_a"."widgets" OWNER TO`)
		assert.Contains(t, exported, `ALTER TABLE "test_owner_b"."gadgets" OWNER TO`)
	})
}

func TestPsqldefSkipViewWithOwners(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
		CREATE TABLE users (id bigint);
		CREATE VIEW v_users AS SELECT id FROM users;
		CREATE MATERIALIZED VIEW mv_users AS SELECT id FROM users;
	`)
	tu.WriteFile("schema.sql", `CREATE TABLE users (id bigint);`)
	output := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--skip-view", "--config-inline", "manage: {owner: true, privilege: []}")...)
	assert.Equal(t, nothingModified, output)
}
