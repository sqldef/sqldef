package main

import (
	"strings"
	"testing"

	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
)

func TestPsqldefSchemaPrivileges(t *testing.T) {
	resetTestDatabase()
	createTestRole("readonly_user")
	createTestRole("app_user")

	mustPgExec(testDatabaseName, `
		CREATE SCHEMA kept;
		CREATE SCHEMA "Other";
		GRANT USAGE ON SCHEMA kept TO readonly_user, app_user;
		GRANT CREATE ON SCHEMA kept TO readonly_user WITH GRANT OPTION;
		GRANT ALL ON SCHEMA "Other" TO readonly_user;
		CREATE SCHEMA owned AUTHORIZATION readonly_user;
		GRANT USAGE ON SCHEMA owned TO app_user;
	`)

	assert.NotContains(t, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...), "GRANT")

	config := "manage: {owner: false, privilege: [{target: readonly_user|PUBLIC, drop: true}]}"
	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...)
	assert.Contains(t, export, `GRANT USAGE ON SCHEMA "kept" TO "readonly_user";`)
	assert.Contains(t, export, `GRANT CREATE ON SCHEMA "kept" TO "readonly_user" WITH GRANT OPTION;`)
	assert.Contains(t, export, `GRANT CREATE, USAGE ON SCHEMA "Other" TO "readonly_user";`)
	// Every new database lets PUBLIC use its public schema and, until PostgreSQL 14, create in it
	assert.Regexp(t, `GRANT (CREATE, )?USAGE ON SCHEMA "public" TO PUBLIC;`, export)
	assert.NotContains(t, export, "app_user")
	// What an owner may do with its schema is not a grant
	assert.NotContains(t, export, `ON SCHEMA "owned"`)
	tu.WriteFile("schema.sql", export)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))

	// A schema file that grants nothing on any schema, as every file written before these
	// privileges were managed, leaves them all alone
	var withoutSchemaGrants []string
	for line := range strings.Lines(export) {
		if !strings.Contains(line, "ON SCHEMA") {
			withoutSchemaGrants = append(withoutSchemaGrants, line)
		}
	}
	tu.WriteFile("schema.sql", strings.Join(withoutSchemaGrants, ""))
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))

	mustPgExec(testDatabaseName, `REVOKE CREATE ON SCHEMA "Other" FROM readonly_user; GRANT CREATE ON SCHEMA kept TO PUBLIC;`)
	tu.WriteFile("schema.sql", export)
	targetConfig := "target_schema: Other\n" + config
	targetExport := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", targetConfig)...)
	assert.Contains(t, targetExport, `GRANT USAGE ON SCHEMA "Other" TO "readonly_user";`)
	assert.NotContains(t, targetExport, "kept")
	assert.Equal(t,
		wrapWithTransaction("GRANT CREATE ON SCHEMA \"Other\" TO \"readonly_user\";\n"),
		tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", targetConfig)...))
	assert.Equal(t,
		wrapWithTransaction("REVOKE CREATE ON SCHEMA \"kept\" FROM PUBLIC;\n"),
		tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))
}
