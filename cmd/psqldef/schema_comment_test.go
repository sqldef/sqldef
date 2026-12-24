package main

import (
	"testing"

	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPsqldefCommentOnSchema(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE SCHEMA kept;
		COMMENT ON SCHEMA kept IS 'kept comment';
		CREATE SCHEMA other;
		COMMENT ON SCHEMA other IS 'other comment';
	`)

	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Contains(t, export, `COMMENT ON SCHEMA "kept" IS 'kept comment';`)
	assert.NotContains(t, export, "public")
	tu.WriteFile("schema.sql", export)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))

	mustPgExec(testDatabaseName, "COMMENT ON SCHEMA other IS 'changed'; COMMENT ON SCHEMA public IS 'mine';")
	config := "target_schema: kept\nlegacy_ignore_quotes: false"
	assert.NotContains(t, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...), "other")
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))

	export = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Contains(t, export, `COMMENT ON SCHEMA "public" IS 'mine';`)
	assert.NotContains(t, export, `CREATE SCHEMA "public"`)

	tu.WriteFile("schema.sql", "COMMENT ON SCHEMA KEPT IS 'new'; COMMENT ON SCHEMA other IS 'new';")
	assert.Equal(t, wrapWithTransaction("COMMENT ON SCHEMA kept IS 'new';\n"), tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))
	export = tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)

	t.Setenv("PSQLDEF_PARSER", "pgquery")
	tu.WriteFile("schema.sql", export)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))
}

func TestPsqldefCommentOnUnsupportedObject(t *testing.T) {
	resetTestDatabase()

	t.Setenv("PSQLDEF_PARSER", "pgquery")
	tu.WriteFile("schema.sql", "COMMENT ON EXTENSION plpgsql IS 'x';")
	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	require.Error(t, err)
	assert.Contains(t, out, "OBJECT_EXTENSION")
	assert.NotContains(t, out, "panic")
}
