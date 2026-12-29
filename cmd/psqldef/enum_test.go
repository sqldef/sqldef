package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/sqldef/sqldef/v3/database"
	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
)

const enumTestSchema = `
	CREATE TYPE mood AS ENUM ('sad', 'ok');
	CREATE TABLE people (id bigint, mood mood DEFAULT 'ok', label text, CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0));
	CREATE INDEX people_ok ON people (id) WHERE mood = 'ok';
`

const enumTestDesired = `
	CREATE TYPE mood AS ENUM ('ok');
	CREATE TABLE people (id bigint, mood mood DEFAULT 'ok', label text, note text, CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0));
	CREATE INDEX people_ok ON people (id) WHERE mood = 'ok';
`

const partitionedEnumTestSchema = `
	CREATE TYPE mood AS ENUM ('sad', 'ok');
	CREATE TABLE people (id bigint, mood mood DEFAULT 'ok', CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0)) PARTITION BY RANGE (id);
	CREATE TABLE people_1 PARTITION OF people FOR VALUES FROM (0) TO (10);
`

const partitionedEnumTestDesired = `
	CREATE TYPE mood AS ENUM ('ok');
	CREATE TABLE people (id bigint, mood mood DEFAULT 'ok', note text, CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0));
	CREATE TABLE people_1 PARTITION OF people FOR VALUES FROM (0) TO (10);
`

// applyEnumSchema applies a schema and returns the output and the warnings
func applyEnumSchema(t *testing.T, desired string, config database.GeneratorConfig) (string, string) {
	t.Helper()
	var warnings bytes.Buffer
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&warnings, nil)))
	defer slog.SetDefault(logger)
	config.EnableDrop = true
	return assertApplyOutputWithConfig(t, desired, config), warnings.String()
}

// The objects are ones that psqldef does not export. Without the check, they roll back the whole run.
func TestPsqldefEnumRecreationObstacles(t *testing.T) {
	tests := map[string]struct {
		current, desired, reason string
		config                   database.GeneratorConfig
	}{
		"CompositeType":     {current: enumTestSchema + "CREATE TYPE pair AS (mood mood);", reason: "column mood of composite type pair"},
		"Procedure":         {current: enumTestSchema + "CREATE PROCEDURE p(mood) LANGUAGE sql AS '';", reason: "function p(mood)"},
		"Aggregate":         {current: enumTestSchema + "CREATE AGGREGATE worst(mood) (SFUNC = enum_smaller, STYPE = mood);", reason: "function worst(mood)"},
		"Cast":              {current: enumTestSchema + "CREATE CAST (mood AS text) WITH INOUT;", reason: "cast from mood to text"},
		"TableOfRowType":    {current: enumTestSchema + "CREATE TABLE teams (leaders people[]);", desired: enumTestDesired + "CREATE TABLE teams (leaders people[]);", reason: "column leaders of table teams"},
		"OtherSchema":       {current: enumTestSchema + "CREATE SCHEMA s; CREATE TABLE s.t (mood mood);", config: database.GeneratorConfig{TargetSchema: []string{"public"}}, reason: "column mood of table s.t"},
		"SkippedTable":      {current: enumTestSchema + "CREATE TABLE t (mood mood);", config: database.GeneratorConfig{SkipTables: []string{`public\.t`}}, reason: "column mood of table t"},
		"InheritedColumn":   {current: enumTestSchema + "CREATE TABLE child () INHERITS (people);", desired: enumTestDesired + "CREATE TABLE child (id bigint, mood mood DEFAULT 'ok', label text, CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0));", reason: "is an inherited one"},
		"UsedValue":         {current: enumTestSchema + "INSERT INTO people VALUES (1, 'sad');", reason: "Rows of public.people.mood have a removed value (sad)"},
		"UsedValueInArray":  {current: enumTestSchema + "CREATE TABLE t (moods mood[]); INSERT INTO t VALUES ('{ok,sad}');", desired: enumTestDesired + "CREATE TABLE t (moods mood[]);", reason: "Rows of public.t.moods have a removed value (sad)"},
		"NotValidCheck":     {current: strings.Replace(enumTestSchema, ", CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0)", "", 1) + "ALTER TABLE people ADD CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0) NOT VALID;", reason: "constraint mood_check on table people is not validated"},
		"ClusteredIndex":    {current: enumTestSchema + "DROP INDEX people_ok; CREATE INDEX people_ok ON people ((mood = 'ok')); ALTER TABLE people CLUSTER ON people_ok;", reason: "index people_ok has a tablespace, CLUSTER"},
		"PartitionCheck":    {current: partitionedEnumTestSchema + "ALTER TABLE people_1 ADD CONSTRAINT c CHECK (mood = 'ok');", desired: partitionedEnumTestDesired, reason: "constraint c on table people_1"},
		"PartitionIndex":    {current: partitionedEnumTestSchema + "CREATE INDEX i ON people_1 (id) WHERE mood = 'ok';", desired: partitionedEnumTestDesired, reason: "index i"},
		"PartitionDefault":  {current: partitionedEnumTestSchema + "ALTER TABLE people_1 ALTER COLUMN mood SET DEFAULT 'sad';", desired: partitionedEnumTestDesired, reason: "column mood of table people_1 has another default than its parent"},
		"PartitionUseValue": {current: partitionedEnumTestSchema + "INSERT INTO people VALUES (1, 'sad');", desired: partitionedEnumTestDesired, reason: "Rows of public.people.mood have a removed value (sad)"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, test.current)
			if test.desired == "" {
				test.desired = enumTestDesired
			}
			out, warnings := applyEnumSchema(t, test.desired, test.config)
			assert.Contains(t, out, "-- Skipped: CREATE TYPE")
			assert.NotContains(t, out, "\nCREATE TYPE")
			assert.Contains(t, out, `ADD COLUMN note text;`)
			assert.Contains(t, warnings, test.reason)
		})
	}
}

func TestPsqldefEnumRecreationOfPartitionedTable(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, partitionedEnumTestSchema+"INSERT INTO people VALUES (1, 'ok');")

	out, _ := applyEnumSchema(t, partitionedEnumTestDesired, database.GeneratorConfig{})
	assert.NotContains(t, out, "Skipped")
	assert.True(t, strings.HasSuffix(out, "COMMIT;\nANALYZE public.people;\n"), out)
	out, _ = applyEnumSchema(t, partitionedEnumTestDesired, database.GeneratorConfig{})
	assert.Equal(t, nothingModified, out)
}

func TestPsqldefEnumRecreationOfTypesInOneCheck(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (a a, b b, CONSTRAINT c CHECK (a = 'x' OR b = 'x'));"
	mustPgExec(testDatabaseName, "CREATE TYPE a AS ENUM ('x', 'y'); CREATE TYPE b AS ENUM ('x', 'y');"+table)

	desired := "CREATE TYPE a AS ENUM ('x'); CREATE TYPE b AS ENUM ('x');" + table
	out, _ := applyEnumSchema(t, desired, database.GeneratorConfig{})
	assert.NotContains(t, out, "Skipped")
	assert.Equal(t, 1, strings.Count(out, "ANALYZE"))
	out, _ = applyEnumSchema(t, desired, database.GeneratorConfig{})
	assert.Equal(t, nothingModified, out)
}

func TestPsqldefEnumRecreationKeepsAccessAndStatistics(t *testing.T) {
	const access = `SELECT pg_get_userbyid(typowner), (SELECT string_agg(coalesce(r.rolname, 'PUBLIC') || a.is_grantable, ',' ORDER BY r.rolname)
		FROM aclexplode(coalesce(typacl, acldefault('T', typowner))) a LEFT JOIN pg_roles r ON r.oid = a.grantee WHERE a.grantee <> typowner)
		FROM pg_type WHERE typname = 'mood'`

	for name, setup := range map[string]string{
		"Default":           "",
		"Owner":             `ALTER TYPE mood OWNER TO "user-with-dash";`,
		"Grants":            `REVOKE USAGE ON TYPE mood FROM PUBLIC; GRANT USAGE ON TYPE mood TO app_user; GRANT USAGE ON TYPE mood TO "user-with-dash" WITH GRANT OPTION;`,
		"OwnerAndGrants":    `ALTER TYPE mood OWNER TO app_user; GRANT USAGE ON TYPE mood TO readonly_user;`,
		"DefaultPrivileges": `ALTER DEFAULT PRIVILEGES REVOKE USAGE ON TYPES FROM PUBLIC; ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE ON TYPES TO app_user;`,
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			for _, role := range []string{"app_user", "readonly_user", "user-with-dash"} {
				mustPgExec(testDatabaseName, fmt.Sprintf(`DO $$ BEGIN CREATE ROLE %q; EXCEPTION WHEN duplicate_object THEN NULL; END $$; GRANT CREATE ON SCHEMA public TO %q;`, role, role))
			}
			mustPgExec(testDatabaseName, enumTestSchema+setup+"INSERT INTO people SELECT 1, 'ok' FROM generate_series(1, 100);")
			before, err := pgQuery(testDatabaseName, access)
			assert.NoError(t, err)

			applied, _ := applyEnumSchema(t, enumTestDesired, database.GeneratorConfig{LegacyIgnoreQuotes: true})
			assert.NotContains(t, applied, "Skipped")
			after, err := pgQuery(testDatabaseName, access)
			assert.NoError(t, err)
			assert.Equal(t, before, after)
			statistics, err := pgQuery(testDatabaseName, "SELECT count(*) FROM pg_stats WHERE tablename = 'people' AND attname = 'mood'")
			assert.NoError(t, err)
			assert.Equal(t, "1", strings.TrimSpace(statistics))
		})
	}
}

func TestPsqldefEnumRecreationByOtherRole(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "DO $$ BEGIN CREATE ROLE psqldef_user LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$; GRANT ALL ON SCHEMA public TO psqldef_user;")
	mustPgExec(testDatabaseName, enumTestSchema)
	tu.WriteFile("schema.sql", strings.Replace(enumTestDesired, " note text,", "", 1))
	defer tu.MustExecute(t, "rm", "-f", "schema.sql")

	args := append(psqldefArgs(testDatabaseName, "--enable-drop", "--file", "schema.sql"), "-U", "psqldef_user")
	out := tu.MustExecute(t, "./psqldef", args...)
	assert.Contains(t, out, "-- Skipped: CREATE TYPE")
	assert.Contains(t, out, "The connecting role does not own the type")
}
