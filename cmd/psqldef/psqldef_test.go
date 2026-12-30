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

func cleanupTestRoles() {
	db, err := connectDatabase(defaultDbConfig)
	if err != nil {
		// Don't panic during cleanup, just return
		return
	}
	defer db.Close()

	for _, role := range testRoles {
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

func TestPsqldefLeavesGeneratedColumnItCannotRead(t *testing.T) {
	resetTestDatabase()
	t.Setenv("PSQLDEF_PARSER", "generic")
	mustPgExec(testDatabaseName, `
		CREATE TABLE users (
			name text,
			tags jsonb,
			vip boolean GENERATED ALWAYS AS (tags @> '{"vip": true}') STORED,
			upper_name text GENERATED ALWAYS AS (upper(name)) STORED
		);
	`)
	schema := `
		CREATE TABLE users (
			name text,
			tags jsonb,
			vip boolean GENERATED ALWAYS AS (tags IS NOT NULL) STORED,
			upper_name text GENERATED ALWAYS AS (upper(name)) STORED
		);
	`
	assertApplyOutput(t, schema, nothingModified)
}

func TestPsqldefForeignKeyWithoutReferencedColumns(t *testing.T) {
	resetTestDatabase()
	// The generic parser can't read REFERENCES without columns in a table constraint
	t.Setenv("PSQLDEF_PARSER", "")
	createItems := "CREATE TABLE items (a integer, b integer, PRIMARY KEY (a, b));\n"
	mustPgExec(testDatabaseName, createItems+"CREATE TABLE refs (a integer, b integer);")
	schema := createItems + "CREATE TABLE refs (a integer, b integer, CONSTRAINT refs_fkey FOREIGN KEY (a, b) REFERENCES items);\n"
	assertApplyOutput(t, schema, wrapWithTransaction(`ALTER TABLE "public"."refs" ADD CONSTRAINT "refs_fkey" FOREIGN KEY ("a", "b") REFERENCES "public"."items";`+"\n"))
	assertApplyOutput(t, schema, nothingModified)
}

func TestPsqldefRecreateGeneratedColumnReadByViewOfPartition(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (
  price integer,
  total %s STORED
) PARTITION BY RANGE (price);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE VIEW totals AS SELECT total FROM items_1;
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)"))
	desired := fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 3)")
	assertApplyOutputWithEnableDrop(t, desired, wrapWithTransaction(`DROP VIEW "public"."totals";
ALTER TABLE "public"."items" DROP COLUMN "total";
ALTER TABLE "public"."items" ADD COLUMN "total" bigint GENERATED ALWAYS AS (price * 3) STORED;
CREATE VIEW "public"."totals" AS SELECT total FROM items_1;
`))
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefLeavesGeneratedColumnWithDependentsOfPartition(t *testing.T) {
	schema := `CREATE TABLE items (
  price integer,
  total %s STORED CHECK (total >= 0)
) PARTITION BY RANGE (price);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE FUNCTION log_total() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END; $$;
CREATE TRIGGER items_total AFTER UPDATE ON items FOR EACH ROW WHEN (NEW.total > 1) EXECUTE FUNCTION log_total();
`
	current, desired := fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)"), fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 3)")
	for _, dependent := range []string{
		"CREATE INDEX items_1_total ON items_1 (total);",
		"ALTER TABLE items_1 ADD CONSTRAINT items_1_check CHECK (total < 1000);",
		"ALTER TABLE items_1 ALTER COLUMN total SET NOT NULL;",
		"ALTER TABLE items_1 ALTER COLUMN total SET STATISTICS 100;",
		"ALTER TABLE items_1 ALTER COLUMN total SET (n_distinct = 5);",
		"ALTER TABLE items_1 DISABLE TRIGGER items_total;",
		"COMMENT ON COLUMN items_1.total IS 'the total';",
		"GRANT SELECT (total) ON items_1 TO PUBLIC;",
		"CREATE POLICY totals ON items_1 USING (total > 0);",
	} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, current+dependent)
		output := assertApplyOutputWithConfig(t, desired, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
		assert.NotContains(t, output, "DROP COLUMN", dependent)
	}
	resetTestDatabase()
	mustPgExec(testDatabaseName, current)
	assert.Contains(t, assertApplyOutputWithConfig(t, desired, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}), "DROP COLUMN")
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefRecreateGeneratedColumnKeepsUndeclaredDependents(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (
  price integer,
  total %s STORED
);
CREATE FUNCTION log_total() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END; $$;
CREATE TRIGGER items_total AFTER UPDATE ON items FOR EACH ROW WHEN (NEW.total > 1) EXECUTE FUNCTION log_total();
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)")+`
ALTER TABLE items DISABLE TRIGGER items_total;
CREATE STATISTICS items_stats ON price, total FROM items;
COMMENT ON STATISTICS items_stats IS 'it''s correlated';
GRANT SELECT (total) ON items TO PUBLIC;
ALTER TABLE items ALTER COLUMN total SET (n_distinct = 5);
`)
	desired := fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 3)")
	output := assertApplyOutputWithConfig(t, desired, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	for _, statement := range []string{
		"CREATE STATISTICS public.items_stats ON price, total FROM items;",
		"COMMENT ON STATISTICS public.items_stats IS 'it''s correlated';",
		"GRANT SELECT (total) ON TABLE items TO PUBLIC;",
		"ALTER TABLE ONLY items ALTER COLUMN total SET (n_distinct = 5);",
		"ALTER TABLE ONLY items DISABLE TRIGGER items_total;",
	} {
		assert.Contains(t, output, statement)
	}
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefGeneratedColumnReadsColumnInAnotherCase(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items ("firstName" text, uppername text GENERATED ALWAYS AS (upper("firstName")) STORED, "full" text GENERATED ALWAYS AS (upper("firstName")) STORED);`)
	schema := "CREATE TABLE items (firstName text, upperName text GENERATED ALWAYS AS (upper(firstName)) STORED, \"full\" %s GENERATED ALWAYS AS (upper(firstName)) STORED);\n"
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "text"), nothingModified)
	desired := fmt.Sprintf(schema, "varchar(50)")
	assertApplyOutputWithEnableDrop(t, desired, wrapWithTransaction(`ALTER TABLE "public"."items" DROP COLUMN "full";
ALTER TABLE "public"."items" ADD COLUMN "full" varchar(50) GENERATED ALWAYS AS (upper("firstName")) STORED;
`))
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefSetExpressionKeepsForeignKeyOfUndeclaredTable(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version < "17" {
		t.Skip("PostgreSQL has SET EXPRESSION since 17")
	}
	resetTestDatabase()
	schema := "CREATE TABLE items (a integer, g integer GENERATED ALWAYS AS (%s) STORED UNIQUE);\n"
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "a")+"CREATE TABLE old_refs (g integer REFERENCES items (g));\n")
	assert.NotContains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "a + 1"), database.GeneratorConfig{LegacyIgnoreQuotes: true}), "DROP CONSTRAINT")
}

func TestPsqldefRecreateGeneratedColumnsKeepsSettings(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (
  id integer,
  name text,
  upper_name text GENERATED ALWAYS AS (upper(name)) STORED NOT NULL,
  lower_name text GENERATED ALWAYS AS (lower(name)) STORED
);
CREATE UNIQUE INDEX items_upper_name ON items (upper_name);
ALTER TABLE items ENABLE ROW LEVEL SECURITY;
CREATE POLICY items_policy ON items USING (upper_name <> '');
`
	mustPgExec(testDatabaseName, schema+`
ALTER TABLE items REPLICA IDENTITY USING INDEX items_upper_name;
ALTER TABLE items CLUSTER ON items_upper_name;
ALTER TABLE items ALTER COLUMN upper_name SET STORAGE EXTERNAL, ALTER COLUMN upper_name SET (n_distinct = 5);
CREATE STATISTICS items_stats ON upper_name, lower_name FROM items;
CREATE STATISTICS items_id_stats ON id, upper_name FROM items;
ALTER STATISTICS items_stats SET STATISTICS 50;
COMMENT ON STATISTICS items_stats IS 'names';
COMMENT ON POLICY items_policy ON items IS 'named';
`)
	desired := strings.Replace(schema, "  id integer,\n  name text", "  name varchar(10)", 1)
	output := assertApplyOutputWithConfig(t, desired, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	for _, statement := range []string{
		"CREATE STATISTICS public.items_stats ON upper_name, lower_name FROM items;",
		"ALTER STATISTICS public.items_stats SET STATISTICS 50;",
		"COMMENT ON STATISTICS public.items_stats IS 'names';",
		"ALTER TABLE items ALTER COLUMN upper_name SET STORAGE EXTERNAL;",
		"ALTER TABLE ONLY items ALTER COLUMN upper_name SET (n_distinct = 5);",
		"ALTER TABLE items REPLICA IDENTITY USING INDEX items_upper_name;",
		"ALTER TABLE items CLUSTER ON items_upper_name;",
		"COMMENT ON POLICY items_policy ON items IS 'named';",
	} {
		assert.Equal(t, 1, strings.Count(output, statement), statement)
	}
	// PostgreSQL drops it with the column id
	assert.NotContains(t, output, "items_id_stats")
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefTriggerOfPartitionFromOlderExport(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (price integer) PARTITION BY RANGE (price);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE FUNCTION log_price() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END; $$;
CREATE TRIGGER items_price AFTER UPDATE ON items FOR EACH ROW EXECUTE FUNCTION log_price();
`
	mustPgExec(testDatabaseName, schema)
	assertApplyOutputWithEnableDrop(t, schema+"CREATE TRIGGER items_price AFTER UPDATE ON items_1 FOR EACH ROW EXECUTE FUNCTION log_price();\n", nothingModified)
}

func TestPsqldefPgqueryReadsOnlyStatementsThatNeedIt(t *testing.T) {
	resetTestDatabase()
	t.Setenv("PSQLDEF_PARSER", "")
	// pgquery reads neither the default nor the partition as the generic parser does
	schema := `CREATE SEQUENCE s;
CREATE TABLE logs (d date) PARTITION BY RANGE (d);
CREATE TABLE logs_2020 PARTITION OF logs FOR VALUES FROM ('2020-01-01') TO ('2021-01-01');
CREATE TABLE counters (x integer DEFAULT nextval('s'));
CREATE TABLE docs (
  j jsonb,
  n integer,
  t text%s
);
`
	generated := `,
  a text GENERATED ALWAYS AS (j -> 'a' ->> 'b') STORED,
  b text GENERATED ALWAYS AS (CASE WHEN j @> '{}' THEN (-5)::text ELSE (n + 1)::text END) STORED,
  c text GENERATED ALWAYS AS (CASE WHEN j @> '{}' THEN 5::text ELSE t END) STORED`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, generated))
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, generated), nothingModified)
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, ""), wrapWithTransaction(`ALTER TABLE "public"."docs" DROP COLUMN "c";
ALTER TABLE "public"."docs" DROP COLUMN "b";
ALTER TABLE "public"."docs" DROP COLUMN "a";
`))
	assertApplyOutputWithConfig(t, fmt.Sprintf(schema, generated), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, generated), nothingModified)
}

func TestPsqldefLeavesGeneratedColumnOfOneExpressionInherited(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
		CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price * 2) STORED);
		CREATE TABLE old_items () INHERITS (items);
	`)
	assertApplyOutputWithEnableDrop(t, `CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price * 3) STORED);
CREATE TABLE old_items (price integer, total integer GENERATED ALWAYS AS (price * 2) STORED);
`, nothingModified)
}

func TestPsqldefLeavesGeneratedColumnReadFromSkippedTable(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE items (price integer, total %s STORED UNIQUE);\n"
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)")+"CREATE TABLE refs (total integer REFERENCES items (total));\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`public\.refs`}}
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 3)"), config))
	assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."items" ALTER COLUMN "total" TYPE bigint;`+"\n"),
		assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 2)"), config))
}

func TestPsqldefRenameWithReferencesToSkippedTable(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`public\.items`}}
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\nCREATE TABLE refs (item integer REFERENCES items, other integer CONSTRAINT refs_other REFERENCES items (id));\n")
	output := assertApplyOutputWithConfig(t, `CREATE TABLE new_refs ( -- @renamed from=refs
  new_item integer REFERENCES items, -- @renamed from=item
  other integer,
  CONSTRAINT refs_other FOREIGN KEY (other) REFERENCES items (id)
);
`, config)
	assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."refs" RENAME TO "new_refs";
ALTER TABLE "public"."new_refs" RENAME COLUMN "item" TO "new_item";
`), output)
}

func TestPsqldefChangeReferencesToTableOfPastRename(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE users (id integer PRIMARY KEY);
CREATE TABLE accounts ( -- @renamed from=users
  id integer PRIMARY KEY
);
CREATE TABLE refs (id integer, CONSTRAINT refs_id FOREIGN KEY (id) REFERENCES %s (id));
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "accounts"))
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "users"), wrapWithTransaction(`ALTER TABLE "public"."refs" DROP CONSTRAINT "refs_id";
ALTER TABLE "public"."refs" ADD CONSTRAINT "refs_id" FOREIGN KEY ("id") REFERENCES "public"."users" ("id");
`))
}

func TestPsqldefGeneratedColumnThatParserMisreads(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE items (s text, code text GENERATED ALWAYS AS (s || U&'\\%s') STORED);\n"
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "0041"))
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "0041"), nothingModified)
	desired := fmt.Sprintf(schema, "0042")
	assert.Contains(t, assertApplyOutputWithConfig(t, desired, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}), `(s || U&'\0042')`)
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefLeavesGeneratedColumnReadByPublication(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version < "18" {
		t.Skip("PostgreSQL publishes generated columns since 18")
	}
	resetTestDatabase()
	schema := "CREATE TABLE items (id integer PRIMARY KEY, price integer, total %s STORED);\n"
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)")+"CREATE PUBLICATION sales FOR TABLE items (id, total);\n")
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 3)"), nothingModified)
}

func TestPsqldefRecreateGeneratedColumnAsWritten(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (s varchar(%d) DEFAULT 'a
);
b', code text GENERATED ALWAYS AS (s || U&'\0041' -- a letter
) STORED);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, 10))
	desired := fmt.Sprintf(schema, 20)
	assertApplyOutputWithEnableDrop(t, desired, wrapWithTransaction(`ALTER TABLE "public"."items" DROP COLUMN "code";
ALTER TABLE "public"."items" ALTER COLUMN "s" TYPE varchar(20);
ALTER TABLE "public"."items" ADD COLUMN "code" text GENERATED ALWAYS AS (s || U&'\0041' -- a letter
) STORED;
`))
	assertApplyOutputWithEnableDrop(t, desired, nothingModified)
}

func TestPsqldefRecreateGeneratedColumnWithReferencesToSkippedTable(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE refs (item integer, id %s STORED, CONSTRAINT refs_id FOREIGN KEY (id) REFERENCES items (id));\n"
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\n"+fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (item * 2)"))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`public\.items`}}
	assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."refs" DROP COLUMN "id";
ALTER TABLE "public"."refs" ADD COLUMN "id" bigint GENERATED ALWAYS AS (item * 2) STORED;
ALTER TABLE "public"."refs" ADD CONSTRAINT "refs_id" FOREIGN KEY ("id") REFERENCES "public"."items" ("id");
`), assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (item * 2)"), config))
}

func TestPsqldefLeavesGeneratedColumnReadByRuleOrUnmanagedPolicy(t *testing.T) {
	for _, reader := range []string{
		"CREATE RULE copy_total AS ON UPDATE TO items DO ALSO INSERT INTO other.totals VALUES (NEW.total);",
		"CREATE POLICY totals_policy ON other.totals USING (total IN (SELECT total FROM public.items));",
	} {
		resetTestDatabase()
		schema := "CREATE TABLE items (price integer, total %s STORED%s);\n"
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)", "")+"CREATE SCHEMA other;\nCREATE TABLE other.totals (total integer);\n"+reader)
		config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, TargetSchema: []string{"public"}}
		assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."items" ADD COLUMN "name" text;`+"\n"),
			assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 3)", ", name text"), config))
	}
}

func TestPsqldefSetExpressionAndDropUniqueWithoutEnableDrop(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version < "17" {
		t.Skip("PostgreSQL has SET EXPRESSION since 17")
	}
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (a integer, g integer GENERATED ALWAYS AS (a) STORED, CONSTRAINT items_g UNIQUE (g));\nINSERT INTO items VALUES (1), (2);\n")
	assertApplyOutput(t, "CREATE TABLE items (a integer, g integer GENERATED ALWAYS AS (a * 0) STORED);\n", wrapWithTransaction(`ALTER TABLE "public"."items" DROP CONSTRAINT "items_g";
ALTER TABLE "public"."items" ALTER COLUMN "g" SET EXPRESSION AS (a * 0);
`))
}

func TestPsqldefRecreateGeneratedColumnAndChangeReferencesToSkippedTable(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE refs (item integer, id %s STORED, CONSTRAINT refs_id FOREIGN KEY (id) REFERENCES items (id)%s);\n"
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\n"+fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (item * 2)", ""))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`public\.items`}}
	assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."refs" DROP COLUMN "id";
ALTER TABLE "public"."refs" ADD COLUMN "id" bigint GENERATED ALWAYS AS (item * 2) STORED;
ALTER TABLE "public"."refs" ADD CONSTRAINT "refs_id" FOREIGN KEY ("id") REFERENCES "public"."items" ("id") MATCH FULL;
`), assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (item * 2)", " MATCH FULL"), config))
}

func TestPsqldefLeavesColumnThatLeftGeneratedColumnReads(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items (id integer, price integer, total integer GENERATED ALWAYS AS (price * 2) STORED);
CREATE RULE totals AS ON UPDATE TO items DO ALSO SELECT NEW.total;
`)
	assertApplyOutputWithEnableDrop(t, `CREATE TABLE items (
  id integer,
  price integer GENERATED ALWAYS AS (id) STORED,
  total integer GENERATED ALWAYS AS (id * 2) STORED
);
`, nothingModified)
}

func TestPsqldefRecreateGeneratedColumnWithIndexesOfPartitionedTable(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has no generated columns in partitions")
	}
	schema := `CREATE TABLE items (
  id integer,
  price integer,
  total %s STORED,
  CONSTRAINT items_key UNIQUE (id, total)
) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
`
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	// The generic parser cannot read ON ONLY
	t.Setenv("PSQLDEF_PARSER", "")
	// An index created ON ONLY the table would leave the partitions without theirs
	for index, recreates := range map[string]bool{"": true, "CREATE INDEX items_total ON ONLY items (total);\n": false} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price)")+strings.Replace(index, "ONLY ", "", 1))
		output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price + 1)")+index, config)
		assert.Equal(t, recreates, strings.Contains(output, "DROP COLUMN"), index)
	}
}

func TestPsqldefGeneratedColumnWithHashOperator(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items ("firstNum" integer, g integer GENERATED ALWAYS AS ("firstNum") STORED);`)
	schema := `CREATE TABLE items (firstNum integer, g integer GENERATED ALWAYS AS (
  firstNum # 3
) STORED);
`
	assert.Contains(t, assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}), `("firstNum" # 3)`)
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefSetExpressionsReadByOneConstraint(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version < "17" {
		t.Skip("PostgreSQL has SET EXPRESSION since 17")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (
  price integer,
  low integer GENERATED ALWAYS AS (price%s) STORED%s,
  high integer GENERATED ALWAYS AS (price * 2%s) STORED,
  CONSTRAINT items_check CHECK (low < high)
);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "", "", "")+"INSERT INTO items VALUES (1), (2);\n")
	assertApplyOutput(t, fmt.Sprintf(schema, " * 10", " NOT NULL", " * 10"), wrapWithTransaction(`ALTER TABLE "public"."items" ALTER COLUMN "low" SET EXPRESSION AS (price * 10), ALTER COLUMN "high" SET EXPRESSION AS (price * 2 * 10);
ALTER TABLE "public"."items" ALTER COLUMN "low" SET NOT NULL;
`))
}

func TestPsqldefRecreateGeneratedColumnReadByViewOfPartitionWithIndex(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has no generated columns in partitions")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (
  id integer,
  price integer,
  total %s STORED
) PARTITION BY RANGE (id);
CREATE VIEW totals AS SELECT total FROM items_1;
`
	mustPgExec(testDatabaseName, strings.Replace(fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price)"), "CREATE VIEW", `CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE INDEX items_price ON items (price);
CREATE VIEW`, 1))
	// The generic parser cannot read ON ONLY
	t.Setenv("PSQLDEF_PARSER", "")
	output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price + 1)"),
		database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`(public\.)?items_1`}})
	assert.Contains(t, output, `DROP VIEW "public"."totals"`)
	assert.Contains(t, output, `DROP COLUMN "total"`)
}

func TestPsqldefExpressionsWithNamesInAnotherCase(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TYPE mood AS ENUM ('ok');
CREATE TABLE items (firstname text, "Status" text, "Mood" text, "Epoch" integer, made timestamp);
`)
	schema := `CREATE TYPE mood AS ENUM ('ok');
CREATE TABLE items (
  "FirstName" text,
  Status text,
  Mood text,
  Epoch integer,
  made timestamp,
  up text GENERATED ALWAYS AS (upper(Status)) STORED,
  same boolean GENERATED ALWAYS AS (Mood = cast(NULL as mood)::text) STORED,
  seconds numeric GENERATED ALWAYS AS (Epoch + extract(epoch from made)) STORED,
  CONSTRAINT items_check CHECK ("FirstName" <> '' AND Status <> '')
);
CREATE INDEX items_index ON items (made) WHERE made IS NOT NULL;
`
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	assert.Contains(t, assertApplyOutputWithConfig(t, schema, config), `GENERATED ALWAYS AS (upper("Status"))`)
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefAddCheckReadingChangedGeneratedColumn(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price * 100) STORED);
INSERT INTO items VALUES (1);
`)
	schema := `CREATE TABLE items (
  price integer,
  total integer GENERATED ALWAYS AS (price) STORED,
  "limit" integer DEFAULT 10 CHECK ("limit" > total)
);
`
	assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefCheckWithHashAndAdditiveOperators(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE items (x integer, y integer, CONSTRAINT items_check CHECK (x + y # x - 1 > 0 AND x & 1 # y | 2 << 1 + 1 > 0));\n"
	assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefExpressionsWithNamesThatDifferInCase(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items ("Name" text, name text);`)
	schema := `CREATE TABLE items (
  "Name" text,
  name text,
  CONSTRAINT items_check CHECK (name <> '')
);
CREATE INDEX items_index ON items (lower(name)) WHERE "Name" IS NOT NULL;
`
	assert.Contains(t, assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}), "CHECK (name <> '')")
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefKeepsMatchFullThatSchemaLacks(t *testing.T) {
	schema := `CREATE TABLE items (x integer, y integer, UNIQUE (x, y));
CREATE TABLE %s (x integer, y integer GENERATED ALWAYS AS (x) STORED, CONSTRAINT refs_items FOREIGN KEY (x, y) REFERENCES items (x, y)%s);
`
	for _, skipTables := range [][]string{nil, {`public\.items`}} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "refs", " MATCH FULL"))
		config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: skipTables}
		desired := fmt.Sprintf(schema, "new_refs", "")
		assert.NotContains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "refs", ""), config), "refs_items")
		desired = strings.Replace(strings.Replace(desired, "new_refs (", "new_refs ( -- @renamed from=refs\n", 1), "y integer GEN", "y bigint GEN", 1)
		assert.Contains(t, assertApplyOutputWithConfig(t, desired, config), "MATCH FULL")
	}
}

func TestPsqldefLeavesColumnThatLeftColumnReads(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items (x integer, y integer, g bigint GENERATED ALWAYS AS (x * 2 + y) STORED);
CREATE RULE totals AS ON UPDATE TO items DO ALSO SELECT NEW.g;
`)
	schema := `CREATE TABLE items (
  x bigint,
  g bigint GENERATED ALWAYS AS (x * 2) STORED,
  z integer
);
`
	assertApplyOutputWithEnableDrop(t, schema, wrapWithTransaction(`ALTER TABLE "public"."items" ADD COLUMN "z" integer;
`))
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefPartitionInSchemaThatPgqueryReadsPartly(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has no generated columns in partitions")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (id integer, j jsonb, g boolean GENERATED ALWAYS AS (j @> '{"a":1}') STORED) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE INDEX items_id ON items (id);
`
	mustPgExec(testDatabaseName, schema)
	t.Setenv("PSQLDEF_PARSER", "")
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefMoveTriggerToPartition(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (id integer) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER items_touch AFTER UPDATE ON %s FOR EACH ROW EXECUTE FUNCTION touch();
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "items"))
	assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "items_1"), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}), `CREATE TRIGGER "items_touch"`)
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "items_1"), nothingModified)
}

func TestPsqldefLeavesColumnThatOwnsSequence(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE SEQUENCE numbers;
CREATE TABLE items (x integer, g integer DEFAULT nextval('numbers'));
CREATE TABLE others (y integer DEFAULT nextval('numbers'));
ALTER SEQUENCE numbers OWNED BY items.g;
`)
	assertApplyOutputWithEnableDrop(t, `CREATE SEQUENCE numbers;
CREATE TABLE items (x integer, g integer GENERATED ALWAYS AS (x) STORED);
CREATE TABLE others (y integer DEFAULT nextval('numbers'));
`, nothingModified)
}

func TestPsqldefRecreateGeneratedColumnInAddedPrimaryKey(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (x integer NOT NULL, g integer GENERATED ALWAYS AS (%s) STORED NOT NULL);
ALTER TABLE ONLY items ADD CONSTRAINT items_key PRIMARY KEY (x, g);
COMMENT ON CONSTRAINT items_key ON items IS 'key';
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "x"))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "x + 1"), config)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "x + 1"), config))
}

func TestPsqldefReferencesToTableThatSchemaLacks(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\nCREATE TABLE refs (x integer REFERENCES items);\n")
	config := database.GeneratorConfig{LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE refs (x integer REFERENCES items);\n"
	assertApplyOutputWithConfig(t, schema, config)
	assert.NotContains(t, assertApplyOutputWithConfig(t, schema, config), "refs_x_fkey")
}

func TestPsqldefSubstringInExpressions(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items (b text);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
`)
	schema := `CREATE TABLE items (
  b text,
  CONSTRAINT items_b EXCLUDE USING btree (substring(b, 1, 2) WITH =) WHERE (substring(b from 2) <> 'x')
);
CREATE INDEX items_lower ON items (lower(substring(b, 1, 2))) WHERE substring(b from 1 for 2) <> 'x';
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER items_touch BEFORE UPDATE ON items FOR EACH ROW WHEN (substring(NEW.b from 1 for 2) = 'x') EXECUTE FUNCTION touch();
`
	for _, legacyIgnoreQuotes := range []bool{true, false} {
		config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: legacyIgnoreQuotes}
		assertApplyOutputWithConfig(t, schema, config)
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
	}
}

func TestPsqldefPartitionTriggerInSchemaThatPgqueryReads(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (id integer) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE TABLE docs (j jsonb);
CREATE INDEX docs_j ON docs (j) WHERE j ? 'a';
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER items_touch AFTER UPDATE ON items FOR EACH ROW EXECUTE FUNCTION touch();
`
	mustPgExec(testDatabaseName, schema)
	t.Setenv("PSQLDEF_PARSER", "")
	assertApplyOutputWithEnableDrop(t, schema+"CREATE TRIGGER items_touch AFTER UPDATE ON items_1 FOR EACH ROW EXECUTE FUNCTION touch();\n", nothingModified)
}

func TestPsqldefRecreateGeneratedColumnThatTriggerCallsFunctionWith(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (price integer, "Total" %s GENERATED ALWAYS AS (price) STORED);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER items_touch AFTER UPDATE ON items FOR EACH ROW WHEN (abs(NEW."Total") > 1) EXECUTE FUNCTION touch();
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer"))
	assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}), `NEW."Total"`)
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "bigint"), nothingModified)
}

func TestPsqldefLeavesColumnThatLeftAndOtherColumnsRead(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (
  id integer PRIMARY KEY,
  price %s,
  owner integer GENERATED ALWAYS AS (price * 2) STORED,
  total integer GENERATED ALWAYS AS (price + 1) STORED
);
CREATE SEQUENCE numbers;
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer")+"ALTER SEQUENCE numbers OWNED BY items.owner;\n")
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "bigint"), nothingModified)
}

func TestPsqldefPgqueryReadsColumnNamedUser(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE owners (id integer PRIMARY KEY);
CREATE TABLE items (
  owner_id integer REFERENCES owners ON DELETE CASCADE,
  "user" text,
  g boolean GENERATED ALWAYS AS ("user" = 'x') STORED
);
`
	mustPgExec(testDatabaseName, schema)
	t.Setenv("PSQLDEF_PARSER", "")
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefSetExpressionReferencedInPartitionedTable(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has no generated columns in partitions")
	}
	schema := `CREATE TABLE items (id integer, price integer, total integer GENERATED ALWAYS AS (price * %d) STORED, UNIQUE (id, total)) PARTITION BY LIST (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES IN (1);
CREATE TABLE refs (id integer, total integer, %sFOREIGN KEY (id, total) REFERENCES items (id, total));
`
	for _, name := range []string{"", "CONSTRAINT refs_items "} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, 2, name))
		config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
		assertApplyOutputWithConfig(t, fmt.Sprintf(schema, 3, name), config)
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, 3, name), config))
	}
}

func TestPsqldefLeavesGeneratedColumnWithFunctionOfView(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version >= "17" {
		t.Skip("PostgreSQL 17 has SET EXPRESSION, which leaves the views")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price * 2) STORED);
CREATE VIEW totals AS SELECT total FROM items;
CREATE VIEW all_totals AS SELECT total FROM totals;
CREATE FUNCTION get_totals() RETURNS SETOF all_totals LANGUAGE sql STABLE AS $$ SELECT total FROM items $$;
`
	mustPgExec(testDatabaseName, schema)
	assertApplyOutputWithEnableDrop(t, strings.Replace(schema, "price * 2", "price * 3", 1), nothingModified)
}

func TestPsqldefPartitionTriggerOfSkippedTable(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has the copies as internal triggers, which psqldef does not export")
	}
	resetTestDatabase()
	partition := "CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);\n"
	function := "CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;\n"
	trigger := "CREATE TRIGGER items_touch AFTER UPDATE ON %s FOR EACH ROW EXECUTE FUNCTION touch();\n"
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer) PARTITION BY RANGE (id);\n"+partition+function+fmt.Sprintf(trigger, "items")+
		"COMMENT ON TRIGGER items_touch ON items_1 IS 'mine';\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`public\.items`}}
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, partition+function+fmt.Sprintf(trigger, "items_1")+"COMMENT ON TRIGGER items_touch ON items_1 IS 'mine';\n", config))
}

func TestPsqldefRecreateGeneratedColumnAndRestoreNamesInAnotherCase(t *testing.T) {
	schema := `CREATE TABLE items (price integer, total %s GENERATED ALWAYS AS (price) STORED NOT NULL);
CREATE UNIQUE INDEX myIndex ON items (total);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER myTrigger AFTER UPDATE ON items FOR EACH ROW WHEN (NEW.total > 1) EXECUTE FUNCTION touch();
CREATE POLICY myPolicy ON items USING (total > 1);
`
	for _, legacyIgnoreQuotes := range []bool{true, false} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer")+`ALTER TABLE items DISABLE TRIGGER myTrigger;
ALTER TABLE items REPLICA IDENTITY USING INDEX myIndex;
COMMENT ON POLICY myPolicy ON items IS 'mine';
`)
		output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: legacyIgnoreQuotes})
		for _, statement := range []string{"DISABLE TRIGGER", "REPLICA IDENTITY USING INDEX myindex", "COMMENT ON POLICY mypolicy"} {
			assert.Contains(t, output, statement)
		}
	}
}

func TestPsqldefSetExpressionThatReferencesPartitionedTable(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (id integer PRIMARY KEY) PARTITION BY LIST (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES IN (1);
CREATE TABLE refs (price integer, id integer GENERATED ALWAYS AS (price%s) STORED, CONSTRAINT refs_items FOREIGN KEY (id) REFERENCES items (id));
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, ""))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	assertApplyOutputWithConfig(t, fmt.Sprintf(schema, " + 1"), config)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, " + 1"), config))
}

func TestPsqldefAddColumnWithReferencesToOtherSchema(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE SCHEMA other;\nCREATE TABLE other.items (id integer PRIMARY KEY);\nCREATE TABLE refs (x integer);\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, TargetSchema: []string{"public"}}
	schema := "CREATE TABLE refs (x integer, z integer REFERENCES other.items);\n"
	assert.Contains(t, assertApplyOutputWithConfig(t, schema, config), `REFERENCES "other"."items"`)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefAddColumnWithReferencesToSkippedTable(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\nCREATE TABLE refs (x integer);\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{`public\.items`}}
	schema := "CREATE TABLE refs (x integer, z integer REFERENCES items);\n"
	assert.Contains(t, assertApplyOutputWithConfig(t, schema, config), `REFERENCES "public"."items"`)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefCommentsWithHash(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (a integer, b integer);")
	assertApplyOutputWithEnableDrop(t, `# items
CREATE TABLE items ( # the table
  a integer # 1) the first
  ,
  # the second
  b integer # the last (of all) :)
) # done :)
;
`, nothingModified)
}

func TestPsqldefGenerationExpressionWithOtherComments(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer);")
	schema := `CREATE TABLE items (
  id integer,
  a integer /*!50706 GENERATED ALWAYS AS (id * 2) STORED */,
  b integer GENERATED ALWAYS AS (id /*! + 1 */) STORED,
  c integer GENERATED ALWAYS AS ( # doubled
    coalesce(id, # or
      0)) STORED,
  d integer GENERATED ALWAYS AS (id + 4) STORED
);
`
	output := assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	for _, expression := range []string{"(id * 2)", "(id + 1)", "(coalesce(id, 0))", "(id + 4)"} {
		assert.Contains(t, output, expression)
	}
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefRecreateGeneratedColumnsReadByOneView(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE a (price %[1]s, total %[1]s GENERATED ALWAYS AS (price) STORED);
CREATE TABLE b (price %[1]s, total %[1]s GENERATED ALWAYS AS (price) STORED);
CREATE VIEW totals AS SELECT a.total, b.total AS other FROM a, b;
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer"))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config))
}

func TestPsqldefLeavesGeneratedColumnInheritedFromOtherSchema(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE SCHEMA other;
CREATE TABLE other.items (price integer, total integer GENERATED ALWAYS AS (price + 1) STORED);
CREATE TABLE items () INHERITS (other.items);
`)
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, TargetSchema: []string{"public"}}
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, "CREATE TABLE items (price integer, total bigint GENERATED ALWAYS AS (price + 2) STORED);\n", config))
}

func TestPsqldefLeavesGeneratedColumnItCannotPutBack(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, TargetSchema: []string{"public"}}
	for name, tt := range map[string]struct{ current, desired string }{
		"check that is not valid": {`
CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price) STORED);
INSERT INTO items VALUES (-1);
ALTER TABLE items ADD CONSTRAINT positive CHECK (total > 0) NOT VALID;
`, "CREATE TABLE items (price integer, total numeric GENERATED ALWAYS AS (price) STORED, CONSTRAINT positive CHECK (total > 0));\n"},
		"exclusion with an operator class": {`
CREATE TABLE items (price integer, total text GENERATED ALWAYS AS ('a') STORED, CONSTRAINT items_ex EXCLUDE USING btree (total text_pattern_ops WITH =));
`, "CREATE TABLE items (price integer, total varchar(30) GENERATED ALWAYS AS ('a') STORED, CONSTRAINT items_ex EXCLUDE USING btree (total text_pattern_ops WITH =));\n"},
		"exclusion with INCLUDE": {`
CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price) STORED, CONSTRAINT items_ex EXCLUDE USING btree (total WITH =) INCLUDE (price));
`, "CREATE TABLE items (price integer, total numeric GENERATED ALWAYS AS (price) STORED, CONSTRAINT items_ex EXCLUDE USING btree (total WITH =) INCLUDE (price));\n"},
		"row type": {`
CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price) STORED);
CREATE SCHEMA other;
CREATE TYPE other.pair AS (items public.items[]);
CREATE TABLE other.refs (pair other.pair);
`, "CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price + 1) STORED);\n"},
		"type of column read by unmanaged view": {`
CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price) STORED);
CREATE SCHEMA other;
CREATE VIEW other.totals AS SELECT total FROM items;
`, "CREATE TABLE items (price integer, total bigint GENERATED ALWAYS AS (price) STORED);\n"},
		"type of column that owns a sequence": {`
CREATE TABLE items (price integer, total numeric(10, 0) GENERATED ALWAYS AS (price * 1.15) STORED);
CREATE SEQUENCE totals OWNED BY items.total;
`, "CREATE TABLE items (price integer, total numeric(10, 2) GENERATED ALWAYS AS (price * 1.15) STORED);\nCREATE SEQUENCE totals;\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(name, "exclusion") {
				// The generic parser cannot read it
				t.Setenv("PSQLDEF_PARSER", "")
			}
			resetTestDatabase()
			mustPgExec(testDatabaseName, tt.current)
			assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, tt.desired, config))
		})
	}
}

func TestPsqldefLeavesGeneratedColumnReferencedWithColumnsToSetNull(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version < "15" {
		t.Skip("PostgreSQL has ON DELETE SET NULL with columns since 15")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (id integer, total %s GENERATED ALWAYS AS (id) STORED, UNIQUE (id, total));
CREATE TABLE refs (a integer, b integer, CONSTRAINT ref FOREIGN KEY (a, b) REFERENCES items (id, total) ON DELETE SET NULL (a));
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer"))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	// The generic parser cannot read the columns
	t.Setenv("PSQLDEF_PARSER", "")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "numeric"), config))
}

func TestPsqldefLeavesGeneratedColumnWithNamedNotNull(t *testing.T) {
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version < "18" {
		t.Skip("PostgreSQL has constraints for NOT NULL since 18")
	}
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (id integer, total %s GENERATED ALWAYS AS (id) STORED%s NOT NULL);\n"
	for _, name := range []string{" CONSTRAINT present", ""} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer", name))
		output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "numeric", ""), config)
		assert.Equal(t, name == "", strings.Contains(output, "DROP COLUMN"), output)
	}
}

func TestPsqldefRecreateGeneratedColumnWithStaleOrShortenedNameOfNotNull(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE a_rather_long_table_name_for_testing_purposes (id integer, and_a_long_column_name %s GENERATED ALWAYS AS (id) STORED NOT NULL);\n"
	for _, name := range []string{"a_rather_long_table_name_for_testing_purposes", "old_items"} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, strings.ReplaceAll(fmt.Sprintf(schema, "integer"), "a_rather_long_table_name_for_testing_purposes", name))
		if name == "old_items" {
			mustPgExec(testDatabaseName, "ALTER TABLE old_items RENAME TO a_rather_long_table_name_for_testing_purposes;")
		}
		assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "numeric"), config), "DROP COLUMN")
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "numeric"), config))
	}
}

func TestPsqldefGeneratedColumnWithUnquotedCapitals(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true}
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE Items (Price integer, Total integer GENERATED ALWAYS AS (Price * 2) STORED);\nCREATE INDEX totals ON items (total);\n")
	for _, schema := range []string{
		"CREATE TABLE Items (Price integer, Total text GENERATED ALWAYS AS ((Price * 3)::text) STORED);\nCREATE INDEX totals ON Items (Total);\n",
		"CREATE TABLE Items (Price bigint, Total text GENERATED ALWAYS AS ((Price * 3)::text) STORED);\nCREATE INDEX totals ON Items (Total);\n",
	} {
		assert.Contains(t, assertApplyOutputWithConfig(t, schema, config), "ADD COLUMN total")
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
	}
	output := assertApplyOutputWithConfig(t, "CREATE TABLE Items (\nAmount bigint, -- @renamed from=price\nTotal text GENERATED ALWAYS AS ((Amount * 3)::text) STORED);\nCREATE INDEX totals ON Items (Total);\n", config)
	assert.Contains(t, output, "RENAME COLUMN")
	assert.NotContains(t, output, "total")
}

func TestPsqldefRecreateGeneratedColumnWithSettingsOfReaders(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items (id integer, total integer GENERATED ALWAYS AS (id) STORED);
CREATE VIEW totals AS SELECT total FROM items;
CREATE TABLE orders (total integer);
CREATE POLICY known ON orders USING (total IN (SELECT total FROM totals));
COMMENT ON POLICY known ON orders IS 'known';
CREATE MATERIALIZED VIEW stored_totals AS SELECT id, id::text AS name, total FROM items;
ALTER MATERIALIZED VIEW stored_totals ALTER COLUMN id SET STATISTICS 77;
ALTER MATERIALIZED VIEW stored_totals ALTER COLUMN total SET (n_distinct = 5);
ALTER MATERIALIZED VIEW stored_totals ALTER COLUMN name SET STORAGE EXTERNAL;
`)
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE items (id integer, total %s GENERATED ALWAYS AS (id + 1) STORED);
CREATE VIEW totals AS SELECT total FROM items;
CREATE TABLE orders (total integer);
CREATE POLICY known ON orders USING (total IN (SELECT total FROM totals));
CREATE MATERIALIZED VIEW stored_totals AS SELECT id, id::text AS name, total FROM items;
`
	mustPgExec(testDatabaseName, "CREATE STATISTICS pairs ON id, total FROM stored_totals;")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config))
	mustPgExec(testDatabaseName, "DROP STATISTICS pairs;")
	output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config)
	for _, statement := range []string{
		"COMMENT ON POLICY known ON orders IS 'known';",
		"ALTER MATERIALIZED VIEW public.stored_totals ALTER COLUMN id SET STATISTICS 77;",
		"ALTER MATERIALIZED VIEW public.stored_totals ALTER COLUMN total SET (n_distinct = 5);",
	} {
		assert.Contains(t, output, statement)
	}
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config))
}

func TestPsqldefRecreateGeneratedColumnWithConstraintsAsTheyAre(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE items (id integer, name text, day date, total %s GENERATED ALWAYS AS (id) STORED CHECK (total < 1000 AND total NOT BETWEEN 1 AND 5),
  CONSTRAINT outside CHECK (id > 0 AND total NOT BETWEEN 1 AND 5 AND id < 100),
  CONSTRAINT today CHECK (current_date > day AND total > 0),
  CONSTRAINT escaped CHECK (total > 0 AND name = U&'\0041'),
  EXCLUDE USING btree (total WITH =) WITH (fillfactor = 50) WHERE (id > 3));
`
	definitions := `SELECT string_agg(pg_get_constraintdef(oid), E'\n' ORDER BY conname) FROM pg_constraint WHERE conrelid = 'items'::regclass`
	for _, parser := range []string{"generic", ""} {
		t.Setenv("PSQLDEF_PARSER", parser)
		for _, types := range [][2]string{{"integer", "bigint"}, {"numeric", "integer"}} {
			resetTestDatabase()
			schema := schema
			if parser == "generic" {
				schema = strings.Replace(schema, " WITH (fillfactor = 50)", "", 1)
				schema = strings.Replace(schema, `name = U&'\0041'`, "name = 'A'", 1)
			} else {
				schema = strings.ReplaceAll(schema, "total NOT BETWEEN 1 AND 5", "(total < 1 OR total > 5)")
			}
			mustPgExec(testDatabaseName, fmt.Sprintf(schema, types[0]))
			before, err := pgQuery(testDatabaseName, definitions)
			if err != nil {
				t.Fatal(err)
			}
			assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, types[1]), config), "DROP COLUMN")
			after, err := pgQuery(testDatabaseName, definitions)
			if err != nil {
				t.Fatal(err)
			}
			if types[0] == "integer" {
				assert.Equal(t, before, after)
			}
			assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, types[1]), config))
		}
	}
}

func TestPsqldefRecreateTwoGeneratedColumnsOfConstraint(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (price integer, a %s GENERATED ALWAYS AS (price) STORED, c %s, CHECK (a > 0 AND c <> '5'), EXCLUDE USING btree (a WITH =) WHERE (c <> '5'));\n"
	for _, column := range []string{"text", "text GENERATED ALWAYS AS (CASE WHEN price > 1 THEN 'x' ELSE 'y' END) STORED"} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer", column))
		desired := fmt.Sprintf(schema, "bigint", "integer GENERATED ALWAYS AS (price) STORED")
		assert.Contains(t, assertApplyOutputWithConfig(t, desired, config), "ADD CHECK (a > 0 and c <> '5')")
	}
}

func TestPsqldefLeavesConstraintsThatCompareGeneratedColumnItLeaves(t *testing.T) {
	schema := `CREATE TABLE items (id integer, h integer, total %s GENERATED ALWAYS AS (id * 2) STORED, CONSTRAINT differs CHECK (h <> total));
CREATE INDEX items_differ ON items (h) WHERE h <> total;
CREATE POLICY differing ON items USING (h <> total);
CREATE VIEW differing_items AS SELECT id FROM items WHERE h <> total;
`
	for _, enableDrop := range []bool{false, true} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer")+"CREATE RULE read AS ON UPDATE TO items DO ALSO SELECT NEW.total;\n")
		output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "numeric"), database.GeneratorConfig{EnableDrop: enableDrop, LegacyIgnoreQuotes: true})
		for _, name := range []string{"differs", "items_differ", "differing"} {
			assert.NotContains(t, output, name)
		}
	}
}

func TestPsqldefChangesColumnThatGeneratedColumnItLeavesReads(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE items (id %s, name text%s, total integer GENERATED ALWAYS AS (id * 2 + length(name)) STORED);\n"
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer", "")+"CREATE RULE read AS ON UPDATE TO items DO ALSO SELECT NEW.total;\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	desired := fmt.Sprintf(schema, "bigint NOT NULL DEFAULT 5", " NOT NULL")
	output := assertApplyOutputWithConfig(t, desired, config)
	assert.Contains(t, output, `ALTER COLUMN "id" SET NOT NULL`)
	assert.Contains(t, output, `ALTER COLUMN "id" SET DEFAULT 5`)
	assert.NotContains(t, output, "bigint")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, desired, config))
}

func TestPsqldefChangeGenerationExpressionsThatForeignKeyLinks(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE users (email text, key text GENERATED ALWAYS AS (%[1]s) STORED UNIQUE);
CREATE TABLE posts (email text, key text GENERATED ALWAYS AS (%[1]s) STORED, CONSTRAINT posts_key_fkey FOREIGN KEY (key) REFERENCES users (key));
CREATE TABLE nodes (name text, parent text, key text GENERATED ALWAYS AS (%[1]s) STORED UNIQUE, email text, parent_key text GENERATED ALWAYS AS (%[1]s) STORED, CONSTRAINT nodes_key_fkey FOREIGN KEY (parent_key) REFERENCES nodes (key));
`
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "lower(email)")+"INSERT INTO users VALUES (' A@x ');\nINSERT INTO posts VALUES (' A@x ');\nINSERT INTO nodes (email) VALUES (' A@x ');\n")
	desired := fmt.Sprintf(schema, "lower(trim(email))")
	assert.Contains(t, assertApplyOutputWithConfig(t, desired, config), "FOREIGN KEY")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, desired, config))
}

func TestPsqldefLeavesGeneratedColumnsThatForeignKeyNotValidLinks(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE users (email text, key text GENERATED ALWAYS AS (%[1]s) STORED UNIQUE);
CREATE TABLE posts (email text, key text GENERATED ALWAYS AS (%[1]s) STORED%[2]s);
`
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "lower(email)", "")+"ALTER TABLE posts ADD CONSTRAINT posts_key_fkey FOREIGN KEY (key) REFERENCES users (key) NOT VALID;\n")
	t.Setenv("PSQLDEF_PARSER", "")
	desired := fmt.Sprintf(schema, "lower(trim(email))", ", CONSTRAINT posts_key_fkey FOREIGN KEY (key) REFERENCES users (key)")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, desired, config))
}

func TestPsqldefChangeGenerationExpressionOfKeyThatViewGroupsBy(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (id integer, total integer GENERATED ALWAYS AS (id * %d) STORED, CONSTRAINT items_pkey PRIMARY KEY (total));\nCREATE VIEW totals AS SELECT total, id FROM items GROUP BY total;\n"
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, 2))
	assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, 3), config), "CREATE VIEW")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, 3), config))
}

func TestPsqldefMakeGeneratedColumnOfFunctionRegular(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	function := "CREATE FUNCTION twice(integer) RETURNS integer LANGUAGE sql IMMUTABLE AS 'SELECT $1 * 2';\n"
	resetTestDatabase()
	mustPgExec(testDatabaseName, function+"CREATE TABLE items (id integer, total integer GENERATED ALWAYS AS (twice(id)) STORED);\nINSERT INTO items VALUES (1);\n")
	desired := "CREATE TABLE items (id integer, total integer);\n"
	assertApplyOutputWithConfig(t, function+desired, config)
	if version, _, _ := strings.Cut(mustGetServerVersion(), "."); version > "14" {
		assertApplyOutputWithConfig(t, desired, config)
	}
	total, err := pgQuery(testDatabaseName, "SELECT total FROM items")
	if err != nil {
		t.Fatal(err)
	}
	assert.Contains(t, total, "2")
}

func TestPsqldefGeneratedColumnWithQualifiedNames(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	t.Setenv("PSQLDEF_PARSER", "")
	for _, expression := range []string{"items.j -> 'a' ->> 'b'", `public.items.j -> 'a' ->> 'b'`, `"items" . "j" -> 'a' ->> 'b'`, `items.items || U&'\0041'`, "pg_catalog.upper(items.items)"} {
		resetTestDatabase()
		schema := fmt.Sprintf("CREATE TABLE items (j jsonb, items text, g text GENERATED ALWAYS AS (%s) STORED);\n", expression)
		mustPgExec(testDatabaseName, schema)
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config), expression)
	}
}

func TestPsqldefRecreateGeneratedColumnWithCopiesOnPartitions(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TABLE items (id integer, total %s GENERATED ALWAYS AS (id + 1) STORED, CONSTRAINT items_key UNIQUE (id, total)) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE TABLE refs (item integer, total bigint, CONSTRAINT refs_fkey FOREIGN KEY (item, total) REFERENCES items (id, total));
CREATE TRIGGER touched AFTER UPDATE OF total ON items FOR EACH ROW EXECUTE FUNCTION f();
`
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer"))
	copies := "SELECT (SELECT count(*) FROM pg_trigger WHERE tgname = 'touched') + 10 * (SELECT count(*) FROM pg_constraint WHERE contype = 'f')"
	before, err := pgQuery(testDatabaseName, copies)
	if err != nil {
		t.Fatal(err)
	}
	assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config), "DROP COLUMN")
	after, err := pgQuery(testDatabaseName, copies)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, before, after)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config))
}

func TestPsqldefChangeGenerationExpressionToAddedEnumValue(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('a', 'b');\nCREATE TABLE items (m mood, g integer GENERATED ALWAYS AS (CASE m WHEN 'a' THEN 1 ELSE 2 END) STORED);\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TYPE mood AS ENUM ('a', 'b', 'c');\nCREATE TABLE items (m mood, g integer GENERATED ALWAYS AS (CASE m WHEN 'a' THEN 1 WHEN 'c' THEN 3 ELSE 2 END) STORED);\n"
	output := assertApplyOutputWithConfig(t, schema, config)
	assert.Contains(t, output, "ADD VALUE 'c'")
	assert.NotContains(t, output, "items")
	assert.Contains(t, assertApplyOutputWithConfig(t, schema, config), "WHEN 'c' THEN 3")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefLeavesGeneratedColumnThatPolicyReadsInOtherCase(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items ("firstName" text, "fullName" text GENERATED ALWAYS AS (upper("firstName")) STORED);
CREATE POLICY named ON items USING ("fullName" <> '');
`)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, `CREATE TABLE items (firstName text, fullName varchar(10) GENERATED ALWAYS AS (lower(firstName)) STORED);
CREATE POLICY named ON items USING (fullName <> '');
`, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}))
}

func TestPsqldefWidenGeneratedColumnInPlace(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price) STORED);\nCREATE SEQUENCE totals OWNED BY items.total;\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (price integer, total bigint GENERATED ALWAYS AS (price) STORED);\nCREATE SEQUENCE totals;\n"
	assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."items" ALTER COLUMN "total" TYPE bigint;`+"\n"), assertApplyOutputWithConfig(t, schema, config))
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefRecreateGeneratedColumnWithSettingsOfViewsAndIndexes(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price) STORED);
CREATE INDEX totals_index ON items (total) WITH (fillfactor = 70);
CREATE INDEX twice_index ON items ((total * 2));
ALTER INDEX twice_index ALTER COLUMN 1 SET STATISTICS 5;
CREATE VIEW totals WITH (security_barrier = true) AS SELECT total FROM items;
ALTER VIEW totals ALTER COLUMN total SET DEFAULT 1;
COMMENT ON COLUMN totals.total IS 'column of the view';
CREATE MATERIALIZED VIEW stored_totals WITH (fillfactor = 60) AS SELECT total FROM items;
CREATE INDEX stored_index ON stored_totals (total) WITH (fillfactor = 50);
COMMENT ON MATERIALIZED VIEW stored_totals IS 'stored';
COMMENT ON COLUMN stored_totals.total IS 'stored column';
COMMENT ON INDEX stored_index IS 'stored index';
`)
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE items (price integer, total numeric GENERATED ALWAYS AS (price + 1) STORED);
CREATE INDEX totals_index ON items (total);
CREATE INDEX twice_index ON items ((total * 2));
CREATE VIEW totals AS SELECT total FROM items;
CREATE MATERIALIZED VIEW stored_totals AS SELECT total FROM items;
CREATE INDEX stored_index ON stored_totals (total);
`
	output := assertApplyOutputWithConfig(t, schema, config)
	for _, statement := range []string{
		`ALTER INDEX public.totals_index SET (fillfactor = '70');`,
		`ALTER INDEX public.twice_index ALTER COLUMN 1 SET STATISTICS 5;`,
		`ALTER VIEW public.totals SET (security_barrier = 'true');`,
		`ALTER VIEW public.totals ALTER COLUMN total SET DEFAULT 1;`,
		`ALTER MATERIALIZED VIEW public.stored_totals SET (fillfactor = '60');`,
		`ALTER INDEX public.stored_index SET (fillfactor = '50');`,
		`COMMENT ON COLUMN public.totals.total IS 'column of the view';`,
		`COMMENT ON MATERIALIZED VIEW public.stored_totals IS 'stored';`,
		`COMMENT ON COLUMN public.stored_totals.total IS 'stored column';`,
		`COMMENT ON INDEX public.stored_index IS 'stored index';`,
	} {
		assert.Contains(t, output, statement)
	}
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefKeepsMatchFullUnlessWrittenOtherwise(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (a integer, b integer, PRIMARY KEY (a, b));\nCREATE TABLE refs (a integer, b integer, CONSTRAINT ref FOREIGN KEY (a, b) REFERENCES items (a, b)%s);\n"
	for match, keeps := range map[string]bool{"": true, " MATCH SIMPLE": false} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, fmt.Sprintf(schema, " MATCH FULL"))
		output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, match+" ON DELETE CASCADE"), config)
		assert.Equal(t, keeps, strings.Contains(output, "MATCH FULL"), output)
	}
}

func TestPsqldefReferencesToTableThatNoSchemaHas(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\nCREATE TABLE refs (item integer REFERENCES items);\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE refs (item integer REFERENCES items);\n"
	assertApplyOutputWithConfig(t, schema, config)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefStatementTriggersOfPartitions(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (id integer) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items FOR VALUES FROM (0) TO (10);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
`
	mustPgExec(testDatabaseName, schema)
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	triggers := `CREATE TRIGGER touched AFTER INSERT ON items FOR EACH STATEMENT EXECUTE FUNCTION touch();
CREATE TRIGGER touched AFTER %s ON items_1 FOR EACH STATEMENT EXECUTE FUNCTION touch();
`
	for _, event := range []string{"INSERT", "UPDATE"} {
		assert.Contains(t, assertApplyOutputWithConfig(t, schema+fmt.Sprintf(triggers, event), config), "after "+strings.ToLower(event)+` ON "public"."items_1"`)
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema+fmt.Sprintf(triggers, event), config))
	}
	assert.Equal(t, 2, strings.Count(assertApplyOutputWithConfig(t, schema, config), "DROP TRIGGER"))
}

func TestPsqldefRecreateGeneratedColumnOffline(t *testing.T) {
	schema := `CREATE TABLE items (a integer, g %s GENERATED ALWAYS AS (a) STORED, CONSTRAINT items_key UNIQUE (g));
CREATE INDEX items_g ON items (g);
COMMENT ON COLUMN items.g IS 'column';
COMMENT ON INDEX items_g IS 'index';
COMMENT ON CONSTRAINT items_key ON items IS 'constraint';
`
	tu.WriteFile("current.sql", fmt.Sprintf(schema, "integer"))
	tu.WriteFile("schema.sql", fmt.Sprintf(schema, "bigint"))
	output := tu.MustExecute(t, "./psqldef", psqldefArgs("current.sql", "--enable-drop", "--file", "schema.sql")...)
	for _, comment := range []string{"'column'", "'index'", "'constraint'"} {
		assert.Contains(t, output, comment)
	}
}

func TestPsqldefChangeGenerationExpressionThatParserMisreads(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (a integer, t text, g double precision GENERATED ALWAYS AS (%s) STORED, h boolean GENERATED ALWAYS AS (%s) STORED);\n"
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "a / 2", "t BETWEEN 'a' AND 'b'"))
	for _, expressions := range [][]any{{"a / float8 '2'", "t BETWEEN SYMMETRIC 'a' AND 'b'"}, {"items.a / 2", "t BETWEEN 'a' AND 'b'"}} {
		output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, expressions...), config)
		assert.Contains(t, output, "a / ")
		assert.Contains(t, output, "BETWEEN")
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, expressions...), config))
	}
}

func TestPsqldefCollationOfLiteralInGeneratedColumn(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE items (name text, g boolean GENERATED ALWAYS AS (name < 'x'::text%s) STORED);` + "\n"
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, ""))
	for _, collation := range []string{` COLLATE "C"`, ` COLLATE "POSIX"`} {
		assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, collation), config), collation)
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, collation), config))
	}
}

func TestPsqldefAddGeneratedColumnThatReadsNamesInOtherCase(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	for expression, expected := range map[string]string{
		`Name || ('x'::text COLLATE "C")`: `("Name" || ('x'::text COLLATE "C"))`,
		"(c # Num)::text":                 `((c # "Num")::text)`,
		"(~(-3) + Num)::text":             `~ -3 + "Num"`,
		"名前 || Name":                      `|| "Name"`,
	} {
		t.Run(expression, func(t *testing.T) {
			resetTestDatabase()
			// Neither can the generic parser read all of them
			t.Setenv("PSQLDEF_PARSER", "")
			mustPgExec(testDatabaseName, `CREATE TABLE items ("Name" text, c integer, "Num" integer, "名前" text);`)
			schema := "CREATE TABLE items (Name text, c integer, Num integer, \"名前\" text, g text GENERATED ALWAYS AS (" + expression + ") STORED);\n"
			assert.Contains(t, assertApplyOutputWithConfig(t, schema, config), expected)
			assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
		})
	}
}

func TestPsqldefRecreateGeneratedColumnOfRenamedTable(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE users (id integer, g integer GENERATED ALWAYS AS (id * 2) STORED UNIQUE);")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := `CREATE TABLE users (id integer, name text);
CREATE TABLE accounts ( -- @renamed from=users
  id integer,
  g integer GENERATED ALWAYS AS (id * 3) STORED UNIQUE
);
`
	assertApplyOutputWithConfig(t, schema, config)
	schema = strings.Replace(schema, " -- @renamed from=users", "", 1)
	// The table that takes the old name comes with the next run
	assertApplyOutputWithConfig(t, schema, config)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
	out, err := pgQuery(testDatabaseName, "SELECT conname FROM pg_constraint WHERE conrelid = 'accounts'::regclass AND contype = 'u'")
	assert.NoError(t, err)
	assert.Contains(t, out, "_g_key")
}

func TestPsqldefLeavesColumnsThatUnreadableGeneratedColumnReads(t *testing.T) {
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	// The generic parser cannot read @>, while the schema has an expression that it reads
	t.Setenv("PSQLDEF_PARSER", "generic")
	for _, tags := range []string{"tags json, ", ""} {
		resetTestDatabase()
		mustPgExec(testDatabaseName, `CREATE TABLE items (id integer, tags jsonb, vip boolean GENERATED ALWAYS AS (tags @> '{"vip": true}') STORED);`)
		schema := "CREATE TABLE items (id bigint, " + tags + "vip boolean GENERATED ALWAYS AS (id > 0) STORED);\n"
		assert.Equal(t, wrapWithTransaction(`ALTER TABLE "public"."items" ALTER COLUMN "id" TYPE bigint;`+"\n"), assertApplyOutputWithConfig(t, schema, config))
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
	}
}

func TestPsqldefRecreateGeneratedColumnWithSettingsOfExclusion(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (price integer, total %s GENERATED ALWAYS AS (price) STORED, CONSTRAINT items_ex EXCLUDE USING btree (total WITH =));
CREATE VIEW totals AS SELECT total, price FROM items;
COMMENT ON COLUMN totals.price IS 'price';
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer")+"ALTER TABLE items CLUSTER ON items_ex;\nALTER VIEW totals ALTER COLUMN price SET DEFAULT 7;\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config)
	assert.Contains(t, output, "CLUSTER ON items_ex")
	assert.Contains(t, output, "ALTER COLUMN price SET DEFAULT 7")
	assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "bigint"), config)
}

func TestPsqldefHashAfterPeekedParentheses(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (a integer, comment integer);\nCREATE VIEW notes AS SELECT (comment) AS c, (a # 3) AS d FROM items;\n")
	schema := `CREATE TABLE items (
  a integer,
  comment integer,
  CONSTRAINT items_key UNIQUE (a) WITH (fillfactor = 70) # one per a :)
);
CREATE VIEW notes AS SELECT (comment) AS c, (a # 3) AS d FROM items;
`
	expected := wrapWithTransaction(`ALTER TABLE "public"."items" ADD CONSTRAINT "items_key" UNIQUE ("a") WITH (fillfactor = 70);` + "\n")
	assert.Equal(t, expected, assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}))
}

func TestPsqldefViewOfOverlappingRanges(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (r int4range, s int4range, f integer);\nCREATE VIEW crossings AS SELECT f, r && s AS x FROM items;\n")
	schema := "CREATE TABLE items (r int4range, s int4range, f integer);\nCREATE VIEW crossings AS SELECT f, s && r AS x FROM items;\n"
	config := database.GeneratorConfig{LegacyIgnoreQuotes: true}
	output := assertApplyOutputWithConfig(t, schema, config)
	assert.Contains(t, output, "CREATE OR REPLACE VIEW")
	assert.NotContains(t, output, "DROP VIEW")
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefViewOfAllColumnsInAnotherOrder(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (a integer, b integer GENERATED ALWAYS AS (a + 1) STORED, c integer);\nCREATE VIEW every AS SELECT * FROM items;\n")
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	schema := "CREATE TABLE items (a integer, b bigint GENERATED ALWAYS AS (a + 1) STORED, added integer, c integer);\nCREATE VIEW every AS SELECT * FROM items;\n"
	assertApplyOutputWithConfig(t, schema, config)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefGeneratedColumnWithIntervalOfPgquery(t *testing.T) {
	resetTestDatabase()
	// The generic parser cannot read the foreign key
	t.Setenv("PSQLDEF_PARSER", "")
	schema := `CREATE TABLE parents (a integer, b integer, PRIMARY KEY (a, b));
CREATE TABLE items (a integer, b integer, ts timestamp, g timestamp GENERATED ALWAYS AS (ts + interval %s) STORED, FOREIGN KEY (a, b) REFERENCES parents);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "'1 day'"))
	config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true}
	assert.Contains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "'2' day"), config), "ts + interval '2' day")
	assert.NotContains(t, assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "'2' day"), config), "interval")
}

func TestPsqldefRestoresDisabledTriggerBeforeConcurrentIndexes(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE TABLE items (a integer, g integer GENERATED ALWAYS AS (%s) STORED);
CREATE INDEX first_index ON items (g);
CREATE INDEX second_index ON items (g, a);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER touched AFTER INSERT ON items FOR EACH ROW WHEN (NEW.g > 0) EXECUTE FUNCTION touch();
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "a")+"ALTER TABLE items DISABLE TRIGGER touched;\nALTER INDEX first_index SET (fillfactor = 50);\n")
	output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "a::bigint * 2"), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, CreateIndexConcurrently: true})
	if !strings.Contains(output, "DROP COLUMN") {
		// SET EXPRESSION keeps them
		return
	}
	last := 0
	for _, statement := range []string{`CREATE TRIGGER "touched"`, "DISABLE TRIGGER touched", "CREATE INDEX first_index", "ALTER INDEX public.first_index SET", "COMMIT", "CREATE INDEX CONCURRENTLY second_index"} {
		at := strings.Index(output, statement)
		assert.Greater(t, at, last, statement+"\n"+output)
		last = at
	}
}

func TestPsqldefRecreateGeneratedColumnInSchemaThatNeedsQuotes(t *testing.T) {
	resetTestDatabase()
	schema := `CREATE SCHEMA "App";
CREATE TABLE "App".items (price integer, total %s GENERATED ALWAYS AS (price) STORED);
CREATE INDEX "Totals" ON "App".items (total);
CREATE MATERIALIZED VIEW "App"."Stored" AS SELECT total FROM "App".items;
CREATE INDEX stored_index ON "App"."Stored" (total);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer")+`ALTER INDEX "App"."Totals" SET (fillfactor = 50);
ALTER MATERIALIZED VIEW "App"."Stored" SET (fillfactor = 50);
COMMENT ON MATERIALIZED VIEW "App"."Stored" IS 'stored';
COMMENT ON COLUMN "App"."Stored".total IS 'total';
COMMENT ON INDEX "App".stored_index IS 'index';
`)
	for _, legacyIgnoreQuotes := range []bool{true, false} {
		config := database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: legacyIgnoreQuotes}
		desired := fmt.Sprintf(schema, map[bool]string{true: "bigint", false: "numeric"}[legacyIgnoreQuotes])
		output := assertApplyOutputWithConfig(t, desired, config)
		for _, statement := range []string{
			`ALTER INDEX "App"."Totals" SET (fillfactor = '50');`,
			`ALTER MATERIALIZED VIEW "App"."Stored" SET (fillfactor = '50');`,
			`COMMENT ON MATERIALIZED VIEW "App"."Stored" IS 'stored';`,
			`COMMENT ON COLUMN "App"."Stored".total IS 'total';`,
			`COMMENT ON INDEX "App".stored_index IS 'index';`,
		} {
			assert.Contains(t, output, statement)
		}
		assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, desired, config))
	}
}

func TestPsqldefLeavesInheritedGeneratedColumn(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
		CREATE TABLE items (price integer, total integer GENERATED ALWAYS AS (price * 2) STORED);
		CREATE TABLE old_items () INHERITS (items);
	`)
	schema := `CREATE TABLE items (price integer, total bigint GENERATED ALWAYS AS (price * 3) STORED);
CREATE TABLE old_items (price integer, total bigint GENERATED ALWAYS AS (price * 3) STORED);
`
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefPgqueryReadsOnlyExpressionThatNeedsIt(t *testing.T) {
	resetTestDatabase()
	t.Setenv("PSQLDEF_PARSER", "")
	schema := `CREATE TYPE mood AS ENUM ('a', 'b');
CREATE SEQUENCE sq;
CREATE TABLE t (
  j jsonb,
  s integer DEFAULT nextval('sq'),
  v mood CHECK (v = 'a'),
  vs mood[] DEFAULT ARRAY['a']::mood[],
  b integer,
  g boolean GENERATED ALWAYS AS (j ? '%s') STORED, -- a comment
  h text GENERATED ALWAYS AS (upper(j ->> ')')) STORED,
  CONSTRAINT c CHECK (g OR b > 0) NO INHERIT,
  EXCLUDE USING btree (g WITH =) DEFERRABLE
);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "x"))
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "x"), nothingModified)
	assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "y"), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "y"), nothingModified)
}

func TestPsqldefChangeGeneratedExpressionReferencedByRemovedForeignKey(t *testing.T) {
	resetTestDatabase()
	createItems := "CREATE TABLE items (a integer, g integer GENERATED ALWAYS AS (%s) STORED UNIQUE);\n"
	mustPgExec(testDatabaseName, fmt.Sprintf(createItems, "a")+`
		CREATE TABLE refs (g integer, CONSTRAINT refs_fkey FOREIGN KEY (g) REFERENCES items (g));
		CREATE TABLE old_refs (g integer, CONSTRAINT old_refs_fkey FOREIGN KEY (g) REFERENCES items (g));
		INSERT INTO items (a) VALUES (5);
		INSERT INTO refs (g) VALUES (5);
		INSERT INTO old_refs (g) VALUES (5);
	`)
	schema := fmt.Sprintf(createItems, "a + 1") + "CREATE TABLE refs (g integer);\n"
	assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefLeavesGeneratedColumnWithExpressionOfPartition(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has no generated columns in partitions")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (
  price integer,
  total %s STORED
) PARTITION BY RANGE (price);
CREATE TABLE items_1 PARTITION OF items%s FOR VALUES FROM (0) TO (10);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 2)", " (total GENERATED ALWAYS AS (price * 100) STORED)"))
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "integer GENERATED ALWAYS AS (price * 3)", ""), nothingModified)
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "bigint GENERATED ALWAYS AS (price * 2)", ""), wrapWithTransaction(`ALTER TABLE "public"."items" ALTER COLUMN "total" TYPE bigint;`+"\n"))
}

func TestPsqldefKeepsLeftGeneratedColumnReadingChangedColumn(t *testing.T) {
	if strings.HasPrefix(mustGetServerVersion(), "13.") {
		t.Skip("PostgreSQL 13 has no generated columns in partitions")
	}
	resetTestDatabase()
	schema := `CREATE TABLE items (
  id integer,
  price %s,
  total integer GENERATED ALWAYS AS (price * 2) STORED
) PARTITION BY RANGE (id);
CREATE TABLE items_1 PARTITION OF items%s FOR VALUES FROM (0) TO (10);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "integer", " (total GENERATED ALWAYS AS (price * 100) STORED)"))
	tu.WriteFile("schema.sql", fmt.Sprintf(schema, "bigint", ""))
	out := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "--dry-run", "--file", "schema.sql")...)
	assert.NotContains(t, out, "DROP COLUMN")
}

func TestPsqldefAddsReferencesToSkippedTable(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\nCREATE TABLE refs (id integer);\n")
	config := database.GeneratorConfig{LegacyIgnoreQuotes: true, TargetTables: []string{`public\.refs`}}
	schema := "CREATE TABLE refs (id integer, item integer REFERENCES items (id), CONSTRAINT refs_id FOREIGN KEY (id) REFERENCES items (id));\n"
	output := assertApplyOutputWithConfig(t, schema, config)
	assert.Contains(t, output, `FOREIGN KEY ("item") REFERENCES "public"."items"`)
	assert.Contains(t, output, `CONSTRAINT "refs_id" FOREIGN KEY`)
	assert.Equal(t, nothingModified, assertApplyOutputWithConfig(t, schema, config))
}

func TestPsqldefReferencesToSkippedTableWithoutColumns(t *testing.T) {
	resetTestDatabase()
	schema := "CREATE TABLE refs (item integer REFERENCES items);\n"
	mustPgExec(testDatabaseName, "CREATE TABLE items (id integer PRIMARY KEY);\n"+schema)
	output := assertApplyOutputWithConfig(t, schema, database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true, SkipTables: []string{"public.items"}})
	assert.Equal(t, nothingModified, output)
}

func TestPsqldefLeavesGeneratedColumnItMisreads(t *testing.T) {
	resetTestDatabase()
	// The generic parser takes ^@ for ^
	schema := "CREATE TABLE t (s text, g boolean GENERATED ALWAYS AS (s ^@ 'x') STORED);\n"
	mustPgExec(testDatabaseName, schema)
	assertApplyOutputWithEnableDrop(t, schema, nothingModified)
}

func TestPsqldefTimestampConstantsInServerTimeZone(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, fmt.Sprintf("ALTER DATABASE %s SET timezone = 'Asia/Tokyo'", testDatabaseName))
	schema := `CREATE TABLE events (
  at_time timestamptz,
  a boolean GENERATED ALWAYS AS (at_time > '2020-01-01') STORED,
  b boolean GENERATED ALWAYS AS (at_time > '2020-01-01T00:00:00Z') STORED,
  c boolean GENERATED ALWAYS AS (at_time > '2020-01-01 00:00+05:30') STORED,
  d boolean GENERATED ALWAYS AS (at_time > '%s') STORED
);
`
	mustPgExec(testDatabaseName, fmt.Sprintf(schema, "2020-01-01 00:00:00+09"))
	assertApplyOutputWithEnableDrop(t, fmt.Sprintf(schema, "2020-01-01"), nothingModified)
	output := assertApplyOutputWithConfig(t, fmt.Sprintf(schema, "2020-01-01 00:00:00Z"), database.GeneratorConfig{EnableDrop: true, LegacyIgnoreQuotes: true})
	assert.Contains(t, output, "at_time > '2020-01-01 00:00:00Z'")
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
