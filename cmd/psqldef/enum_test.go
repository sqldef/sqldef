package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/database/postgres"
	"github.com/sqldef/sqldef/v3/schema"
	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		"CompositeType":          {current: enumTestSchema + "CREATE TYPE pair AS (mood mood);", reason: "column mood of composite type pair"},
		"Procedure":              {current: enumTestSchema + "CREATE PROCEDURE p(mood) LANGUAGE sql AS '';", reason: "function p(mood)"},
		"Aggregate":              {current: enumTestSchema + "CREATE AGGREGATE worst(mood) (SFUNC = enum_smaller, STYPE = mood);", reason: "function worst(mood)"},
		"Cast":                   {current: enumTestSchema + "CREATE CAST (mood AS text) WITH INOUT;", reason: "cast from mood to text"},
		"TableOfRowType":         {current: enumTestSchema + "CREATE TABLE teams (leaders people[]);", desired: enumTestDesired + "CREATE TABLE teams (leaders people[]);", reason: "column leaders of table teams"},
		"OtherSchema":            {current: enumTestSchema + "CREATE SCHEMA s; CREATE TABLE s.t (mood mood);", config: database.GeneratorConfig{TargetSchema: []string{"public"}}, reason: "column mood of table s.t"},
		"SkippedTable":           {current: enumTestSchema + "CREATE TABLE t (mood mood);", config: database.GeneratorConfig{SkipTables: []string{`public\.t`}}, reason: "column mood of table t"},
		"InheritedColumn":        {current: enumTestSchema + "CREATE TABLE child () INHERITS (people);", desired: enumTestDesired + "CREATE TABLE child (id bigint, mood mood DEFAULT 'ok', label text, CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0));", reason: "is an inherited one"},
		"UsedValue":              {current: enumTestSchema + "INSERT INTO people VALUES (1, 'sad');", reason: "Rows of public.people.mood have a removed value (sad)"},
		"UsedValueInArray":       {current: enumTestSchema + "CREATE TABLE t (moods mood[]); INSERT INTO t VALUES ('{ok,sad}');", desired: enumTestDesired + "CREATE TABLE t (moods mood[]);", reason: "Rows of public.t.moods have a removed value (sad)"},
		"NotValidCheck":          {current: strings.Replace(enumTestSchema, ", CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0)", "", 1) + "ALTER TABLE people ADD CONSTRAINT mood_check CHECK (mood = 'ok' OR id > 0) NOT VALID;", reason: "constraint mood_check on table people is not validated"},
		"ClusteredIndex":         {current: enumTestSchema + "DROP INDEX people_ok; CREATE INDEX people_ok ON people ((mood = 'ok')); ALTER TABLE people CLUSTER ON people_ok;", reason: "index people_ok has a tablespace, CLUSTER"},
		"ExcludedChildTable":     {current: enumTestSchema + "CREATE TABLE child () INHERITS (people);", config: database.GeneratorConfig{SkipTables: []string{`public\.child`}}, reason: "column mood of table child"},
		"ChildDefault":           {current: enumTestSchema + "CREATE TABLE l (label text DEFAULT ('ok'::mood)::text); CREATE TABLE child (label text DEFAULT 'x') INHERITS (l);", desired: enumTestDesired + "CREATE TABLE l (label text DEFAULT ('ok'::mood)::text);", config: database.GeneratorConfig{SkipTables: []string{`public\.child`}}, reason: "column label of table child has another default than its parent"},
		"DomainOverRowType":      {current: enumTestSchema + "CREATE DOMAIN d AS people; CREATE TABLE q (v d);", config: database.GeneratorConfig{SkipTables: []string{`public\.q`}}, desired: enumTestDesired + "CREATE DOMAIN d AS people;", reason: "type d"},
		"StatisticsTarget":       {current: enumTestSchema + "CREATE STATISTICS s ON mood, id FROM people; ALTER STATISTICS s SET STATISTICS 500;", reason: "statistics object s has a statistics target"},
		"IndexStatisticsTarget":  {current: enumTestSchema + "CREATE TABLE t (id bigint, mood mood); CREATE INDEX i ON t (mood, (id + 1)); ALTER INDEX i ALTER COLUMN 2 SET STATISTICS 500;", desired: enumTestDesired + "CREATE TABLE t (id bigint, mood mood); CREATE INDEX i ON t (mood, (id + 1));", reason: "index i has a statistics target"},
		"PartitionCheckComment":  {current: partitionedEnumTestSchema + "COMMENT ON CONSTRAINT mood_check ON people_1 IS 'x';", desired: partitionedEnumTestDesired, reason: "constraint mood_check on table people_1 has a comment"},
		"ColumnStorage":          {current: enumTestSchema + "CREATE TABLE t (moods mood[]); ALTER TABLE t ALTER COLUMN moods SET STORAGE EXTERNAL;", desired: enumTestDesired + "CREATE TABLE t (moods mood[]);", reason: "column moods of table t has a storage"},
		"IndexExtension":         {current: enumTestSchema + "CREATE EXTENSION btree_gin; CREATE TABLE t (mood mood); CREATE INDEX i ON t (mood); ALTER INDEX i DEPENDS ON EXTENSION btree_gin;", desired: enumTestDesired + "CREATE EXTENSION btree_gin; CREATE TABLE t (mood mood); CREATE INDEX i ON t (mood);", reason: "index i has a statistics target or an extension"},
		"PartitionKeyExpression": {current: enumTestSchema + "CREATE TABLE p (mood mood) PARTITION BY LIST ((mood IS NULL));", desired: enumTestDesired + "CREATE TABLE p (mood mood);", reason: "column mood of table p is part of a partition key"},
		"PartitionCheckOnOrder":  {current: "CREATE TYPE ab AS ENUM ('a', 'b'); CREATE TABLE people (id bigint, a ab, b ab) PARTITION BY RANGE (id); CREATE TABLE people_1 PARTITION OF people FOR VALUES FROM (0) TO (10); ALTER TABLE people_1 ADD CONSTRAINT c CHECK (a < b);", desired: "CREATE TYPE ab AS ENUM ('b', 'a'); CREATE TABLE people (id bigint, a ab, b ab, note text); CREATE TABLE people_1 PARTITION OF people FOR VALUES FROM (0) TO (10);", reason: "constraint c on table people_1 depends on the type"},
		"PartitionIndexOnRow":    {current: partitionedEnumTestSchema + "CREATE FUNCTION g(people) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT 1'; CREATE INDEX i ON people_1 (g(people_1));", desired: partitionedEnumTestDesired + "CREATE FUNCTION g(people) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT 1';", reason: "index i depends"},
		"PartitionCheck":         {current: partitionedEnumTestSchema + "ALTER TABLE people_1 ADD CONSTRAINT c CHECK (mood = 'ok');", desired: partitionedEnumTestDesired, reason: "constraint c on table people_1"},
		"PartitionIndex":         {current: partitionedEnumTestSchema + "CREATE INDEX i ON people_1 (id) WHERE mood = 'ok';", desired: partitionedEnumTestDesired, reason: "index i"},
		"PartitionDefault":       {current: partitionedEnumTestSchema + "ALTER TABLE people_1 ALTER COLUMN mood SET DEFAULT 'sad';", desired: partitionedEnumTestDesired, reason: "column mood of table people_1 has another default than its parent"},
		"PartitionUseValue":      {current: partitionedEnumTestSchema + "INSERT INTO people VALUES (1, 'sad');", desired: partitionedEnumTestDesired, reason: "Rows of public.people.mood have a removed value (sad)"},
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
	assert.True(t, strings.HasSuffix(out, "ANALYZE public.people;\nCOMMIT;\n"), out)
	out, _ = applyEnumSchema(t, partitionedEnumTestDesired, database.GeneratorConfig{})
	assert.Equal(t, nothingModified, out)
}

func TestPsqldefEnumRecreationWithObjectsThatPostgresRebuilds(t *testing.T) {
	resetTestDatabase()
	const table = `
		CREATE TABLE t (id bigint, a mood, b mood);
		CREATE INDEX t_1 ON t (a) WHERE id IS NOT NULL;
		CREATE INDEX t_2 ON t (a, (id + 1));
		CREATE INDEX t_3 ON t (a, b) WHERE id > 1;`
	const partitions = "CREATE TABLE p_1 PARTITION OF p FOR VALUES FROM (0) TO (10);"
	const unmanaged = "CREATE INDEX i ON p_1 (a, b) WHERE a = b; ALTER TABLE p_1 ADD CONSTRAINT c CHECK (a <> b);"
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok');"+table+"CREATE TABLE p (id bigint, a mood, b mood) PARTITION BY RANGE (id);"+partitions+unmanaged)
	if !strings.HasPrefix(mustGetServerVersion(), "13") {
		mustPgExec(testDatabaseName, "CREATE STATISTICS s ON (a = b), id FROM t;")
	}

	desired := "CREATE TYPE mood AS ENUM ('ok');" + table + "CREATE TABLE p (id bigint, a mood, b mood);" + partitions
	out, _ := applyEnumSchema(t, desired, database.GeneratorConfig{})
	assert.NotContains(t, out, "Skipped")
	assert.NotContains(t, out, "INDEX")
	out, _ = applyEnumSchema(t, desired, database.GeneratorConfig{})
	assert.Equal(t, nothingModified, out)
}

// pgquery reads the whole schema file if the generic parser cannot read one statement
func TestPsqldefEnumRecreationWithWhatPgqueryDrops(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	const unreadable = "CREATE TABLE z (a int) USING heap;"
	const expression = "may not be able to create again unchanged"
	for name, test := range map[string]struct{ table, reason string }{
		"Default":                {"CREATE TABLE t (m mood DEFAULT 'ok'::varchar(1)::mood);", expression},
		"Number":                 {"CREATE TABLE t (m mood DEFAULT '1'::integer::text::mood);", expression},
		"Check":                  {"CREATE TABLE t (m mood, CONSTRAINT c CHECK (m::text::varchar(1) = 'o'));", expression},
		"OperatorClassParameter": {"CREATE TABLE t (v tsvector, m mood); CREATE INDEX i ON t USING gist (v tsvector_ops(siglen=100)) WHERE m = 'ok';", "index i has a tablespace, CLUSTER, a statistics target, operator class parameters"},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'o', '1');"+test.table+unreadable)
			out, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok', 'o', '1');"+test.table+unreadable, database.GeneratorConfig{})
			assert.Contains(t, out, "-- Skipped: CREATE TYPE")
			assert.Contains(t, warnings, "using pgquery fallback")
			assert.Contains(t, warnings, test.reason)
		})
	}
}

func TestPsqldefEnumRecreationThroughPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	resetTestDatabase()
	const tables = "CREATE TABLE t (id bigint, m mood DEFAULT 'ok', CONSTRAINT c CHECK (m <> 'ok' OR id > 0)); CREATE TABLE z (a int) USING heap;"
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok');"+tables)
	out, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+tables, database.GeneratorConfig{})
	assert.Contains(t, warnings, "using pgquery fallback")
	assert.Contains(t, out, "\nCREATE TYPE")
	out, _ = applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+tables, database.GeneratorConfig{})
	assert.Equal(t, nothingModified, out)
}

func TestPsqldefEnumRecreationWithSearchPath(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (label text DEFAULT ('ok'::public.mood)::text); "
	const unqualified = "CREATE TABLE t (label text DEFAULT ('ok'::mood)::text); "
	mustPgExec(testDatabaseName, "CREATE SCHEMA s; CREATE TYPE s.mood AS ENUM ('ok', 'z'); CREATE TYPE mood AS ENUM ('sad', 'ok');"+table)

	config := database.GeneratorConfig{TargetSchema: []string{"public"}, PostgresSettings: []string{"SET search_path = s, public"}}
	_, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+unqualified, config)
	assert.Contains(t, warnings, "does not name the type with the search_path")

	resetTestDatabase()
	const index = "CREATE TABLE t (id bigint, m public.mood); CREATE INDEX i ON t (id) WHERE m = 'ok'::"
	mustPgExec(testDatabaseName, "CREATE SCHEMA s; CREATE TYPE s.mood AS ENUM ('ok', 'z'); CREATE TYPE mood AS ENUM ('sad', 'ok');"+index+"public.mood;")
	config.LegacyIgnoreQuotes = true
	out, _ := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+index+"mood;", config)
	assert.Contains(t, out, "\nCREATE TYPE")
}

// What the first run does lets the second one create the type again.
func TestPsqldefEnumRecreationInSecondRun(t *testing.T) {
	const before = "CREATE TYPE mood AS ENUM ('sad', 'ok');"
	const after = "CREATE TYPE mood AS ENUM ('ok');"
	const table = "CREATE TABLE q (id bigint); CREATE TABLE people (id bigint, mood mood); CREATE UNIQUE INDEX people_ok ON people (id) WHERE mood = 'ok';"
	tests := map[string]struct{ current, desired, first string }{
		"ConcurrentIndexOfOtherTable":    {before + table, after + table + "CREATE INDEX CONCURRENTLY q_id ON q (id);", "CREATE INDEX CONCURRENTLY q_id"},
		"UnnamedIndexOfSameName":         {before + "CREATE TABLE a (id bigint, m mood); CREATE INDEX a_id_idx ON a (id) WHERE m = 'ok';", after + "CREATE TABLE a (id bigint, m mood); CREATE INDEX ON a (id); CREATE INDEX a_id_idx ON a (id) WHERE m = 'ok';", "CREATE INDEX ON public.a (id);"},
		"UnnamedIndexOfOtherTable":       {before + "CREATE TABLE a (id bigint, m mood); CREATE INDEX b_id_key ON a (id) WHERE m = 'ok';", after + "CREATE TABLE b (id bigint UNIQUE); CREATE TABLE a (id bigint, m mood); CREATE INDEX b_id_key ON a (id) WHERE m = 'ok';", "CREATE TABLE b"},
		"PrimaryKeyOfPartition":          {before + "CREATE TABLE p (id bigint NOT NULL) PARTITION BY RANGE (id); CREATE TABLE p_1 PARTITION OF p FOR VALUES FROM (0) TO (9); CREATE TABLE a (id bigint, m mood); CREATE INDEX p_1_pkey ON a (id) WHERE m = 'ok';", after + "CREATE TABLE p (id bigint NOT NULL, CONSTRAINT pk PRIMARY KEY (id)); CREATE TABLE p_1 PARTITION OF p FOR VALUES FROM (0) TO (9); CREATE TABLE a (id bigint, m mood); CREATE INDEX p_1_pkey ON a (id) WHERE m = 'ok';", "PRIMARY KEY"},
		"IndexOfAddedPartition":          {before + "CREATE TABLE p (id bigint PRIMARY KEY) PARTITION BY RANGE (id); CREATE TABLE a (id bigint, m mood); CREATE INDEX p_2_pkey ON a (id) WHERE m = 'ok';", after + "CREATE TABLE p (id bigint PRIMARY KEY); CREATE TABLE p_2 PARTITION OF p FOR VALUES FROM (0) TO (9); CREATE TABLE a (id bigint, m mood); CREATE INDEX p_2_pkey ON a (id) WHERE m = 'ok';", "PARTITION OF p"},
		"UnnamedIndexOfCapitalizedTable": {before + "CREATE TABLE people (id bigint, m mood); CREATE INDEX people_id_idx ON people (id) WHERE m = 'ok';", after + "CREATE TABLE People (id bigint, m mood); CREATE INDEX ON People (id); CREATE INDEX people_id_idx ON People (id) WHERE m = 'ok';", "CREATE INDEX ON"},
		"UniqueColumnOfTable":            {before + "CREATE TABLE b (n int); CREATE TABLE a (id bigint, m mood); CREATE INDEX b_id_key ON a (id) WHERE m = 'ok';", after + "CREATE TABLE b (n int, id bigint UNIQUE); CREATE TABLE a (id bigint, m mood); CREATE INDEX b_id_key ON a (id) WHERE m = 'ok';", "ADD COLUMN id"},
		"PrimaryKeyOfOtherTable":         {before + "CREATE TABLE a (id bigint, m mood); CREATE INDEX b_pkey ON a (id) WHERE m = 'ok';", after + "CREATE TABLE b (id bigint, PRIMARY KEY (id)); CREATE TABLE a (id bigint, m mood); CREATE INDEX b_pkey ON a (id) WHERE m = 'ok';", "CREATE TABLE b"},
		"ConcurrentIndexOfTable":         {before + "CREATE TABLE a (id bigint, m mood); CREATE INDEX a_ok ON a (id) WHERE m = 'ok';", after + "CREATE TABLE a (id bigint, m mood); CREATE INDEX a_ok ON a (id) WHERE m = 'ok'; CREATE INDEX CONCURRENTLY a_id ON a ((id + 1));", "CREATE INDEX CONCURRENTLY a_id"},
		"UnnamedCheckOfSameName":         {before + "CREATE TABLE a (id bigint, m mood, CONSTRAINT a_id_check CHECK (m = 'ok' OR id > 1));", after + "CREATE TABLE a (id bigint CHECK (id > 0), m mood, CONSTRAINT a_id_check CHECK (m = 'ok' OR id > 1));", "ADD CHECK (id > 0);"},
		"ObsoleteTableRename":            {before + "CREATE TABLE old (mood mood); CREATE TABLE people (mood mood);", after + "CREATE TABLE people /* @renamed from=old */ (mood mood);", "DROP TABLE public.old;"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, test.current)
			out, _ := applyEnumSchema(t, test.desired, database.GeneratorConfig{})
			assert.Contains(t, out, "-- Skipped: CREATE TYPE")
			assert.Contains(t, out, test.first)
			out, _ = applyEnumSchema(t, test.desired, database.GeneratorConfig{})
			assert.Contains(t, out, "\nCREATE TYPE")
			assert.NotContains(t, out, "CONCURRENTLY")
			out, _ = applyEnumSchema(t, test.desired, database.GeneratorConfig{})
			assert.Equal(t, nothingModified, out)
		})
	}
}

func TestPsqldefEnumRecreationThatPostgresRejects(t *testing.T) {
	for name, test := range map[string]struct{ current, desired, reason string }{
		"RemovedValueInUse":      {"CREATE TABLE t (m public.mood DEFAULT 'sad');", "CREATE TABLE t (m public.mood DEFAULT 'sad', note text);", "invalid input value for enum"},
		"SchemaNamedLikeKeyword": {`CREATE SCHEMA "position"; CREATE TYPE "position".kind AS ENUM ('a', 'b'); CREATE TABLE t (k "position".kind);`, `CREATE SCHEMA "position"; CREATE TYPE "position".kind AS ENUM ('b'); CREATE TABLE t (k "position".kind, note text);`, "syntax error"},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok');"+test.current)
			out, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+test.desired, database.GeneratorConfig{})
			assert.Contains(t, out, "ROLLBACK;")
			assert.Contains(t, out, "-- Skipped: CREATE TYPE")
			assert.Contains(t, out, "ADD COLUMN note text;\nCOMMIT;")
			assert.Contains(t, warnings, "PostgreSQL rejected the migration that creates it again")
			assert.Contains(t, warnings, test.reason)
		})
	}
}

func TestPsqldefEnumRecreationWithLockedTable(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TABLE t (m mood);")
	db, err := connectDatabase(dbConfig{DbName: testDatabaseName})
	require.NoError(t, err)
	defer db.Close()
	locker, err := db.DB().Begin()
	require.NoError(t, err)
	defer locker.Rollback()
	_, err = locker.Exec("LOCK TABLE t")
	require.NoError(t, err)

	config := database.GeneratorConfig{EnableDrop: true, PostgresSettings: []string{"SET lock_timeout = '100ms'"}}
	_, err = tu.ApplyWithOutput(db, schema.GeneratorModePostgres, postgres.NewParser(), "CREATE TYPE mood AS ENUM ('ok'); CREATE TABLE t (m mood);", config)
	assert.ErrorContains(t, err, "55P03")
}

func TestPsqldefEnumRecreationBeyondStatementTimeout(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TABLE t (m mood); INSERT INTO t SELECT 'ok' FROM generate_series(1, 1000000);")

	config := database.GeneratorConfig{PostgresSettings: []string{"SET statement_timeout = '5ms'"}}
	out, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok'); CREATE TABLE t (m mood, note text);", config)
	assert.Contains(t, out, "-- Skipped: CREATE TYPE")
	assert.Contains(t, out, "ADD COLUMN note text;")
	assert.Contains(t, warnings, "57014")
}

func TestPsqldefEnumRecreationNextToOneThatPostgresRejects(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (k kind, m mood DEFAULT 'sad', s size);"
	mustPgExec(testDatabaseName, "CREATE TYPE kind AS ENUM ('a', 'b'); CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TYPE size AS ENUM ('l', 'm');"+table)

	desired := "CREATE TYPE kind AS ENUM ('b'); CREATE TYPE mood AS ENUM ('ok'); CREATE TYPE size AS ENUM ('m');" + table
	_, warnings := applyEnumSchema(t, desired, database.GeneratorConfig{})
	assert.Contains(t, warnings, "rejected the migration that creates it again")
	out, _ := applyEnumSchema(t, desired, database.GeneratorConfig{})
	assert.Contains(t, out, "-- Skipped: CREATE TYPE public.mood")
	assert.NotContains(t, out, "CREATE TYPE public.kind")
	assert.NotContains(t, out, "CREATE TYPE public.size")
}

func TestPsqldefEnumRecreationNextToIndexThatWouldLoseCast(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TABLE t (id bigint, m mood, s text); CREATE INDEX i ON t (id) WHERE m = 'ok';")

	index := "CREATE INDEX i ON t (id) WHERE s = 'abc'::varchar(1);"
	out, _ := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok'); CREATE TABLE t (id bigint, m mood, s text); "+index, database.GeneratorConfig{LegacyIgnoreQuotes: true})
	assert.Contains(t, out, "-- Skipped: CREATE TYPE")
	assert.Contains(t, out, index)
}

func TestPsqldefEnumRecreationWithNewValuesNextToRejectedOne(t *testing.T) {
	const query = "SELECT concat(enum_range(NULL::a), enum_range(NULL::b), enum_range(NULL::c), string_agg(column_name, ',')) FROM information_schema.columns WHERE table_name = 't' AND column_name = 'note'"
	for name, test := range map[string]struct{ a, b, c, want string }{
		"TwoOthers":  {"'y', 'new'", "'q'", "'y', 'new'", `{y,new}{p,q}{y,new}note`},
		"Unchanged":  {"'x', 'y', 'new'", "'q'", "'x', 'y', 'new'", `{x,y,new}{p,q}{x,y,new}note`},
		"InRejected": {"'y', 'new'", "'q', 'more'", "'y', 'new'", `{y,new}{p,q,more}{y,new}note`},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE a AS ENUM ('x', 'y'); CREATE TYPE b AS ENUM ('p', 'q'); CREATE TYPE c AS ENUM ('x', 'y'); CREATE TABLE t (a a DEFAULT 'y', b b DEFAULT 'p', c c DEFAULT 'y');")

			applyEnumSchema(t, fmt.Sprintf("CREATE TYPE a AS ENUM (%s); CREATE TYPE b AS ENUM (%s); CREATE TYPE c AS ENUM (%s); CREATE TABLE t (a a DEFAULT 'new', b b DEFAULT 'p', c c DEFAULT 'new', note text);", test.a, test.b, test.c), database.GeneratorConfig{})
			got, err := pgQuery(testDatabaseName, query)
			assert.NoError(t, err)
			assert.Equal(t, test.want, strings.TrimSpace(got))
		})
	}
}

func TestPsqldefEnumRecreationNextToRejectedOneRenamedInMixedCase(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TYPE kind AS ENUM ('a', 'b'); CREATE TABLE t (m mood DEFAULT 'sad', k kind);")

	applyEnumSchema(t, "CREATE TYPE Mood2 /* @renamed from=mood */ AS ENUM ('ok'); CREATE TYPE kind AS ENUM ('b'); CREATE TABLE t (m Mood2 DEFAULT 'sad', k kind, note text);", database.GeneratorConfig{})
	values, err := pgQuery(testDatabaseName, "SELECT enum_range(NULL::mood2)::text || enum_range(NULL::kind)::text")
	assert.NoError(t, err)
	assert.Equal(t, "{sad,ok}{b}", strings.TrimSpace(values))
}

func TestPsqldefEnumRecreationNextToCollation(t *testing.T) {
	for name, table := range map[string]string{
		"Check":        `CREATE TABLE t (m mood, n text, CONSTRAINT c CHECK (m = 'ok' OR n > 'a'::text COLLATE "C"));`,
		"PartialIndex": `CREATE TABLE t (m mood, n text); CREATE INDEX i ON t (n) WHERE m = 'ok' AND n > 'a'::text COLLATE "C";`,
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok');"+table)
			out, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+table, database.GeneratorConfig{})
			assert.Contains(t, out, "-- Skipped: CREATE TYPE")
			assert.NotContains(t, out, "\nDROP")
			assert.Contains(t, warnings, "may not be able to create again unchanged")
		})
	}
}

func TestPsqldefEnumRecreationBetweenFiles(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TABLE t (m mood DEFAULT 'ok', CONSTRAINT c CHECK (m = 'ok')); CREATE INDEX i ON t (m) WHERE m = 'ok';")
	exported := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	desired := strings.Replace(exported, "'sad', ", "", 1)
	require.NotEqual(t, exported, desired)

	tu.WriteFile("schema.sql", desired)
	fromDatabase := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--dry-run", "--enable-drop", "-f", "schema.sql")...)
	assert.Contains(t, fromDatabase, "USING")
	tu.WriteFile("current.sql", exported)
	fromFile := tu.MustExecute(t, "./psqldef", psqldefArgs("current.sql", "--enable-drop", "-f", "schema.sql")...)
	_, want, _ := strings.Cut(fromDatabase, "-- dry run --") // after the warnings
	_, got, _ := strings.Cut(fromFile, "-- dry run --")
	assert.Equal(t, want, got)
}

func TestPsqldefEnumRecreationNextToIndexOfPartition(t *testing.T) {
	const tables = "CREATE TABLE p (id bigint NOT NULL, m mood NOT NULL, CONSTRAINT u UNIQUE (id, m)) PARTITION BY RANGE (id); CREATE TABLE p_1 PARTITION OF p FOR VALUES FROM (0) TO (10);"
	for name, setup := range map[string]string{
		"LikeParent":        "",
		"Name":              "ALTER INDEX p_1_id_m_key RENAME TO custom;",
		"Options":           "ALTER INDEX p_1_id_m_key SET (fillfactor = 50);",
		"Cluster":           "ALTER TABLE p_1 CLUSTER ON p_1_id_m_key;",
		"ReplicaIdentity":   "ALTER TABLE p_1 REPLICA IDENTITY USING INDEX p_1_id_m_key;",
		"IndexComment":      "COMMENT ON INDEX p_1_id_m_key IS 'x';",
		"ConstraintComment": "COMMENT ON CONSTRAINT p_1_id_m_key ON p_1 IS 'x';",
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok');"+tables+setup)
			out, warnings := applyEnumSchema(t, "CREATE TYPE mood AS ENUM ('ok');"+tables, database.GeneratorConfig{})
			if setup == "" {
				assert.NotContains(t, out, "Skipped")
			} else {
				assert.Contains(t, out, "-- Skipped: CREATE TYPE")
				assert.Contains(t, warnings, "that the index of the parent table does not give it")
			}
		})
	}
}

func TestPsqldefEnumRecreationNextToOtherFailure(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TYPE kind AS ENUM ('a', 'b'); CREATE TYPE mood AS ENUM ('sad', 'ok'); CREATE TABLE t (k kind, m mood, n int); INSERT INTO t VALUES ('b', 'ok', NULL);")

	tu.WriteFile("schema.sql", "CREATE TYPE kind AS ENUM ('b'); CREATE TYPE mood AS ENUM ('ok'); CREATE TABLE t (k kind, m mood, n int NOT NULL);")
	out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--enable-drop")...)
	assert.Error(t, err)
	assert.Contains(t, out, "23502")
	assert.Equal(t, 2, strings.Count(out, "ROLLBACK;"))
}

func TestPsqldefEnumRecreationRunsBeforeApplyOnce(t *testing.T) {
	const tables = "CREATE TABLE c (n int); CREATE TABLE t (k kind, m mood DEFAULT 'sad'"
	for name, test := range map[string]struct {
		desired, want string
		fails         bool
	}{
		"OtherTypeAlone":     {desired: "CREATE TYPE kind AS ENUM ('b'); CREATE TYPE mood AS ENUM ('ok');" + tables + ");", want: "{b}{sad,ok}1"},
		"OtherChanges":       {desired: "CREATE TYPE kind AS ENUM ('b'); CREATE TYPE mood AS ENUM ('ok');" + tables + ", note text);", want: "{a,b}{sad,ok}1"},
		"NewValueOfOtherOne": {desired: "CREATE TYPE kind AS ENUM ('a', 'b', 'new'); CREATE TYPE mood AS ENUM ('sad');" + strings.Replace(tables, "k kind", "k kind DEFAULT 'new'", 1) + ");", want: "{a,b}{sad,ok}0", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE kind AS ENUM ('a', 'b'); CREATE TYPE mood AS ENUM ('sad', 'ok');"+tables+"); INSERT INTO c VALUES (0);")

			tu.WriteFile("schema.sql", test.desired)
			_, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--enable-drop", "--before-apply", "SET lock_timeout = '9s' -- a\n; UPDATE c SET n = n + 1")...)
			assert.Equal(t, test.fails, err != nil)
			got, err := pgQuery(testDatabaseName, "SELECT concat(enum_range(NULL::kind), enum_range(NULL::mood), n) FROM c")
			require.NoError(t, err)
			assert.Equal(t, test.want, strings.TrimSpace(got))
		})
	}
}

func TestPsqldefEnumRecreationNextToNamesakesInLegacyMode(t *testing.T) {
	for name, tables := range map[string]string{
		"Column": `CREATE TABLE t (id int, "Id" text, m mood); CREATE UNIQUE INDEX i ON t (id) WHERE m = 'ok';`,
		"Table":  `CREATE TABLE t (id int, m mood); CREATE TABLE "T" (id int, m mood); CREATE UNIQUE INDEX i ON t (id) WHERE m = 'ok';`,
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, "CREATE TYPE mood AS ENUM ('sad', 'ok');"+tables)
			tu.WriteFile("schema.sql", "CREATE TYPE mood AS ENUM ('ok');"+tables)
			out := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--enable-drop")...)
			assert.Contains(t, out, "-- Skipped: CREATE TYPE")
			assert.Contains(t, out, "legacy_ignore_quotes cannot tell apart")
		})
	}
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

const enumTestAccess = `SELECT pg_get_userbyid(typowner), (SELECT string_agg(coalesce(r.rolname, 'everyone') || a.is_grantable, ',' ORDER BY r.rolname)
	FROM aclexplode(coalesce(typacl, acldefault('T', typowner))) a LEFT JOIN pg_roles r ON r.oid = a.grantee WHERE a.grantee <> typowner)
	FROM pg_type WHERE typname = 'mood'`

func TestPsqldefEnumRecreationKeepsAccessAndStatistics(t *testing.T) {
	for name, setup := range map[string]string{
		"Default":           "",
		"Owner":             `ALTER TYPE mood OWNER TO "user-with-dash";`,
		"Grants":            `REVOKE USAGE ON TYPE mood FROM PUBLIC; GRANT USAGE ON TYPE mood TO app_user; GRANT USAGE ON TYPE mood TO "user-with-dash" WITH GRANT OPTION;`,
		"RoleNamedPublic":   `REVOKE USAGE ON TYPE mood FROM PUBLIC; GRANT USAGE ON TYPE mood TO "PUBLIC";`,
		"OwnerAndGrants":    `ALTER TYPE mood OWNER TO app_user; GRANT USAGE ON TYPE mood TO readonly_user;`,
		"DefaultPrivileges": `ALTER DEFAULT PRIVILEGES REVOKE USAGE ON TYPES FROM PUBLIC; ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE ON TYPES TO app_user;`,
	} {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			for _, role := range []string{"app_user", "readonly_user", "user-with-dash", "PUBLIC"} {
				mustPgExec(testDatabaseName, fmt.Sprintf(`DO $$ BEGIN CREATE ROLE %q; EXCEPTION WHEN duplicate_object THEN NULL; END $$; GRANT CREATE ON SCHEMA public TO %q;`, role, role))
			}
			mustPgExec(testDatabaseName, enumTestSchema+setup+"INSERT INTO people SELECT 1, 'ok' FROM generate_series(1, 100);")
			before, err := pgQuery(testDatabaseName, enumTestAccess)
			assert.NoError(t, err)

			applied, _ := applyEnumSchema(t, enumTestDesired, database.GeneratorConfig{LegacyIgnoreQuotes: true})
			assert.NotContains(t, applied, "Skipped")
			after, err := pgQuery(testDatabaseName, enumTestAccess)
			assert.NoError(t, err)
			assert.Equal(t, before, after)
			statistics, err := pgQuery(testDatabaseName, "SELECT count(*) FROM pg_stats WHERE tablename = 'people' AND attname = 'mood'")
			assert.NoError(t, err)
			assert.Equal(t, "1", strings.TrimSpace(statistics))
		})
	}
}

func TestPsqldefEnumRecreationKeepsAccessWithUnknownRole(t *testing.T) {
	resetTestDatabase()
	const role = "enum_owner"
	mustPgExec(testDatabaseName, "DROP ROLE IF EXISTS "+role+"; CREATE ROLE "+role+"; GRANT ALL ON SCHEMA public TO "+role)
	t.Cleanup(func() {
		mustPgExec(testDatabaseName, "DROP OWNED BY "+role+"; DROP ROLE "+role)
	})
	mustPgExec(testDatabaseName, "SET ROLE "+role+";"+enumTestSchema+"ALTER DEFAULT PRIVILEGES REVOKE USAGE ON TYPES FROM PUBLIC; ALTER DEFAULT PRIVILEGES GRANT USAGE ON TYPES TO pg_monitor;")
	before, err := pgQuery(testDatabaseName, enumTestAccess)
	require.NoError(t, err)

	tu.WriteFile("schema.sql", enumTestDesired)
	out := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--enable-drop", "--before-apply", "SELECT set_config('role', '"+role+"', false)")...)
	assert.Contains(t, out, "REVOKE ALL")
	assert.NotContains(t, out, "Skipped")
	after, err := pgQuery(testDatabaseName, enumTestAccess)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestPsqldefEnumRecreationAfterUpdatingRows(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, enumTestSchema+"INSERT INTO people VALUES (1, 'sad');")
	tu.WriteFile("schema.sql", enumTestDesired)
	defer tu.MustExecute(t, "rm", "-f", "schema.sql")

	args := psqldefArgs(testDatabaseName, "--enable-drop", "--file", "schema.sql")
	assert.Contains(t, tu.MustExecute(t, "./psqldef", append(args, "--dry-run")...), "-- Skipped: CREATE TYPE")
	out := tu.MustExecute(t, "./psqldef", append(args, "--before-apply", "UPDATE people SET mood = 'ok' WHERE mood = 'sad'")...)
	assert.NotContains(t, out, "Skipped")
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))
}

func TestPsqldefEnumRecreationByOtherRole(t *testing.T) {
	const access = "SELECT pg_get_userbyid(typowner), (SELECT array_agg(a::text ORDER BY a::text) FROM unnest(typacl) a) FROM pg_type WHERE typname = 'mood'"
	tests := map[string]struct {
		setup, beforeApply string
		reason             string // empty if the type is created again
	}{
		"NotOwner":      {reason: "The connecting role does not own the type"},
		"NotTableOwner": {setup: "ALTER TYPE mood OWNER TO psqldef_user;", reason: "The connecting role does not own people"},
		"RowSecurity": {
			setup:  "ALTER TYPE mood OWNER TO psqldef_user; ALTER TABLE people OWNER TO psqldef_user; ALTER TABLE people FORCE ROW LEVEL SECURITY, ENABLE ROW LEVEL SECURITY;",
			reason: "row-level security policy",
		},
		"SetRole": {
			setup: `ALTER TYPE mood OWNER TO app_user; ALTER TABLE people OWNER TO app_user;
				ALTER DEFAULT PRIVILEGES FOR ROLE app_user REVOKE USAGE ON TYPES FROM PUBLIC; ALTER DEFAULT PRIVILEGES FOR ROLE app_user GRANT USAGE ON TYPES TO readonly_user;
				GRANT USAGE ON TYPE mood TO psqldef_user;`,
			beforeApply: "SET ROLE app_user",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resetTestDatabase()
			for _, role := range []string{"psqldef_user LOGIN", "app_user", "readonly_user"} {
				mustPgExec(testDatabaseName, fmt.Sprintf("DO $$ BEGIN CREATE ROLE %s; EXCEPTION WHEN duplicate_object THEN NULL; END $$;", role))
			}
			mustPgExec(testDatabaseName, "GRANT ALL ON SCHEMA public TO psqldef_user, app_user; GRANT app_user TO psqldef_user;"+enumTestSchema+test.setup)
			defer mustPgExec(testDatabaseName, "REVOKE app_user FROM psqldef_user")
			before, err := pgQuery(testDatabaseName, enumTestAccess)
			assert.NoError(t, err)

			tu.WriteFile("schema.sql", strings.Replace(enumTestDesired, " note text,", "", 1))
			defer tu.MustExecute(t, "rm", "-f", "schema.sql")
			args := append(psqldefArgs(testDatabaseName, "--enable-drop", "--file", "schema.sql", "--before-apply", test.beforeApply), "-U", "psqldef_user")
			out := tu.MustExecute(t, "./psqldef", args...)
			if test.reason != "" {
				assert.Contains(t, out, "-- Skipped: CREATE TYPE")
				assert.Contains(t, out, test.reason)
				return
			}
			assert.NotContains(t, out, "Skipped")
			after, err := pgQuery(testDatabaseName, enumTestAccess)
			assert.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}
