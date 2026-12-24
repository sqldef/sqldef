package main

import (
	"testing"

	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
)

func TestPsqldefExtractWithPgquery(t *testing.T) {
	resetTestDatabase()
	t.Setenv("PSQLDEF_PARSER", "pgquery")

	tu.WriteFile("schema.sql", `
		CREATE TABLE events (created_at timestamp);
		CREATE VIEW event_days AS SELECT EXTRACT(dow FROM created_at) AS day FROM events;
	`)
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--enable-drop")...))
}
