package postgres

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	pgquery "github.com/pganalyze/pg_query_go/v6"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenericParserAcceptsTruncateTrigger(t *testing.T) {
	sql := `CREATE TRIGGER audit_guard BEFORE TRUNCATE ON events FOR EACH STATEMENT EXECUTE FUNCTION enforce_immutability();`
	sqlParser := database.NewParser(parser.ParserModePostgres)
	parsed, err := sqlParser.Parse(sql)
	require.NoError(t, err)
	require.Len(t, parsed, 1)
	ddl, ok := parsed[0].Statement.(*parser.DDL)
	require.True(t, ok)
	require.NotNil(t, ddl.Trigger)
	require.Equal(t, []parser.TriggerEvent{{Type: "truncate"}}, ddl.Trigger.Event)

	generated, err := schema.GenerateIdempotentDDLs(schema.GeneratorModePostgres, sqlParser, sql, "", database.GeneratorConfig{LegacyIgnoreQuotes: false}, "public")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(strings.Join(generated, "\n")), "before truncate")
}

func TestParse(t *testing.T) {
	tests, err := readTests("tests.yml")
	if err != nil {
		t.Fatal(err)
	}

	genericParser := database.NewParser(parser.ParserModePostgres)
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			psqlResult, err := postgresParser.Parse(test.SQL)
			if err != nil {
				t.Fatal(err)
			}

			if !test.CompareWithGenericParser {
				return
			}

			genericResult, err := genericParser.Parse(test.SQL)
			if err != nil {
				t.Fatal(err)
			}

			assert.Equal(t, genericResult, psqlResult)
		})
	}
}

type TestCase struct {
	SQL                      string
	CompareWithGenericParser bool `yaml:"compare_with_generic_parser"`
}

func readTests(file string) (map[string]TestCase, error) {
	buf, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}

	var tests map[string]TestCase
	dec := yaml.NewDecoder(bytes.NewReader(buf), yaml.DisallowUnknownField())
	err = dec.Decode(&tests)
	if err != nil {
		return nil, err
	}

	return tests, nil
}

func TestGenerateUniqueNullsNotDistinctDDLs(t *testing.T) {
	sqlParser := database.NewParser(parser.ParserModePostgres)
	current := `CREATE TABLE users (a integer, b integer);`
	config := database.GeneratorConfig{LegacyIgnoreQuotes: false}

	tests := []struct {
		name     string
		current  string
		desired  string
		expected []string
	}{
		{
			name: "unique index",
			desired: current + `
CREATE UNIQUE INDEX users_a_b_key ON users (a, b) NULLS NOT DISTINCT;`,
			expected: []string{
				"CREATE UNIQUE INDEX users_a_b_key ON public.users (a, b) NULLS NOT DISTINCT",
			},
		},
		{
			name: "unique constraint",
			desired: `CREATE TABLE users (
  a integer,
  b integer,
  CONSTRAINT users_a_b_key UNIQUE NULLS NOT DISTINCT (a, b)
);`,
			expected: []string{
				"ALTER TABLE public.users ADD CONSTRAINT users_a_b_key UNIQUE NULLS NOT DISTINCT (a, b)",
			},
		},
		{
			name: "change unique constraint null handling",
			current: `CREATE TABLE users (
  a integer,
  b integer,
  CONSTRAINT users_a_b_key UNIQUE (a, b)
);`,
			desired: `CREATE TABLE users (
  a integer,
  b integer,
  CONSTRAINT users_a_b_key UNIQUE NULLS NOT DISTINCT (a, b)
);`,
			expected: []string{
				"ALTER TABLE public.users DROP CONSTRAINT users_a_b_key",
				"ALTER TABLE public.users ADD CONSTRAINT users_a_b_key UNIQUE NULLS NOT DISTINCT (a, b)",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			currentSQL := current
			if test.current != "" {
				currentSQL = test.current
			}
			ddls, err := schema.GenerateIdempotentDDLs(
				schema.GeneratorModePostgres,
				sqlParser,
				test.desired,
				currentSQL,
				config,
				"public",
			)
			require.NoError(t, err)
			assert.Equal(t, test.expected, ddls)
		})
	}
}

// TestParseIndexAsync tests parsing of CREATE INDEX ASYNC without database execution.
// This is a parse-only test since regular PostgreSQL doesn't support ASYNC (Aurora DSQL only).
// The parser uses testing=false to allow fallback to the generic parser.
func TestParseIndexAsync(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	sqlParser := NewParserWithMode(PsqldefParserModeAuto)

	// Test parsing CREATE INDEX ASYNC
	sql := `CREATE TABLE users (
  id BIGINT NOT NULL PRIMARY KEY,
  name VARCHAR(128) DEFAULT 'konsumer'
);
CREATE INDEX ASYNC username on users (name);`

	// Parse the schema - should not error (will use generic parser fallback)
	statements, err := sqlParser.Parse(sql)
	if err != nil {
		t.Fatalf("failed to parse CREATE INDEX ASYNC: %v", err)
	}

	// Verify we got 2 statements
	if len(statements) != 2 {
		t.Fatalf("expected 2 statements, got %d", len(statements))
	}

	// Verify second statement is CREATE INDEX with Async flag
	indexStmt := statements[1].Statement
	ddl, ok := indexStmt.(*parser.DDL)
	if !ok {
		t.Fatalf("expected DDL statement, got %T", indexStmt)
	}

	if ddl.Action != parser.CreateIndex {
		t.Fatalf("expected CreateIndex action, got %v", ddl.Action)
	}

	if ddl.IndexSpec == nil {
		t.Fatal("expected IndexSpec to be non-nil")
	}

	if !ddl.IndexSpec.Async {
		t.Error("expected Async flag to be true")
	}

	// Verify the generated DDL string contains ASYNC
	generatedDDL := statements[1].DDL
	if !strings.Contains(strings.ToUpper(generatedDDL), "ASYNC") {
		t.Errorf("expected ASYNC in generated DDL, got: %s", generatedDDL)
	}
}

// TestParseAlterTableUnsupportedSubtypeDoesNotPanic guards against a regression
// where ALTER TABLE subtypes whose argument lives outside AlterTableCmd.Def
// (leaving Def nil) crashed parseAlterTableStmt with a nil pointer dereference
// (SIGSEGV). These forms are not handled by the generic grammar, so they reach
// the pgquery fallback; the parser must report them, not crash.
func TestParseAlterTableUnsupportedSubtypeDoesNotPanic(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParser()

	unsupported := []string{
		// Subtypes whose argument lives outside Def (Def is nil).
		"ALTER TABLE users OWNER TO app_user;",
		"ALTER TABLE users SET SCHEMA other;",
		"ALTER TABLE users SET TABLESPACE fast_disk;",
		"ALTER TABLE users ALTER COLUMN name DROP NOT NULL;",
		// Subtype with a non-nil Def that isn't a constraint (reaches the switch).
		"ALTER TABLE users ALTER COLUMN name SET DEFAULT 'x';",
	}
	for _, sql := range unsupported {
		t.Run(sql, func(t *testing.T) {
			// The bug was a panic; the fix turns it into a plain error return.
			require.NotPanics(t, func() {
				_, err := postgresParser.Parse(sql)
				require.Error(t, err)
			})
		})
	}
}

func TestParseColumnDeferrableWithoutReferencesDoesNotPanic(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParser()

	for _, sql := range []string{
		"CREATE TABLE t (i int UNIQUE DEFERRABLE);",
		"CREATE TABLE t (i int PRIMARY KEY INITIALLY DEFERRED);",
		"CREATE TABLE t (i int UNIQUE NOT DEFERRABLE);",
	} {
		t.Run(sql, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := postgresParser.Parse(sql)
				require.Error(t, err)
			})
		})
	}
}

func TestCreateFunctionWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParser()

	statements, err := postgresParser.Parse(`
    CREATE FUNCTION increment(i integer) RETURNS integer
    LANGUAGE plpgsql
    AS $$
      BEGIN
        RETURN i + 1;
      END;
    $$;
	`)

	if err != nil {
		t.Fatalf("failed to parse CREATE FUNCTION: %v", err)
	}

	if len(statements) != 1 {
		t.Fatalf("expected 1 statement, got %d", len(statements))
	}

	funcStmt := statements[0].Statement
	_, ok := funcStmt.(*parser.Ignore)
	if !ok {
		t.Errorf("expected Ignore, got %T", funcStmt)
	}
}

func TestCreateFunctionAutoModeFallbackRetry(t *testing.T) {
	// Force Auto mode regardless of an ambient PSQLDEF_PARSER (the dev/CI default
	// is generic, which would skip pgquery entirely and never exercise this path).
	t.Setenv("PSQLDEF_PARSER", "")
	postgresParser := NewParserWithMode(PsqldefParserModeAuto)

	// The table uses an access method the generic parser rejects, forcing a
	// whole-file fallback to pgquery. The CREATE FUNCTION must survive that
	// fallback instead of being dropped as an Ignore, otherwise the diff engine
	// emits a spurious DROP FUNCTION for a function that is in the desired schema.
	statements, err := postgresParser.Parse(`
    CREATE TABLE t (id int) USING heap;
    CREATE FUNCTION increment(i integer) RETURNS integer
    LANGUAGE plpgsql
    AS $$
      BEGIN
        RETURN i + 1;
      END;
    $$;
	`)
	if err != nil {
		t.Fatalf("failed to parse: %v", err)
	}

	var foundFunction bool
	for _, stmt := range statements {
		if _, ok := stmt.Statement.(*parser.Ignore); ok {
			t.Errorf("statement was dropped as Ignore: %q", stmt.DDL)
		}
		if ddl, ok := stmt.Statement.(*parser.DDL); ok && ddl.Action == parser.CreateFunction {
			foundFunction = true
		}
	}
	if !foundFunction {
		t.Error("CREATE FUNCTION was not preserved across pgquery fallback in Auto mode")
	}
}

// parseDDLWithEachParser parses a single DDL statement with the generic parser and with pgquery.
func parseDDLWithEachParser(t *testing.T, sql string) []*parser.DDL {
	// An ambient PSQLDEF_PARSER would override both modes.
	t.Setenv("PSQLDEF_PARSER", "")
	var ddls []*parser.DDL
	for _, mode := range []PsqldefParserMode{PsqldefParserModeGeneric, PsqldefParserModePgquery} {
		statements, err := NewParserWithMode(mode).Parse(sql)
		require.NoError(t, err)
		require.Len(t, statements, 1)
		ddl, ok := statements[0].Statement.(*parser.DDL)
		require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
		ddls = append(ddls, ddl)
	}
	return ddls
}

func TestTableStorageParamsMatchAcrossParsers(t *testing.T) {
	ddls := parseDDLWithEachParser(t, `
CREATE TABLE t (
  id int
) WITH (
  parallel_workers = 0,
  fillfactor = '70',
  autovacuum_enabled = FALSE,
  autovacuum_vacuum_scale_factor = 0.01,
  vacuum_index_cleanup = auto,
  vacuum_truncate,
  log_autovacuum_min_duration = -1,
  autovacuum_freeze_min_age = 050,
  toast_tuple_target = +200,
  toast.autovacuum_enabled = false
);
`)
	want := map[string]string{
		"parallel_workers":               "0",
		"fillfactor":                     "70",
		"autovacuum_enabled":             "false",
		"autovacuum_vacuum_scale_factor": "0.01",
		"vacuum_index_cleanup":           "auto",
		"vacuum_truncate":                "true",
		"log_autovacuum_min_duration":    "-1",
		"autovacuum_freeze_min_age":      "50",
		"toast_tuple_target":             "200",
		"toast.autovacuum_enabled":       "false",
	}
	for _, ddl := range ddls {
		assert.Equal(t, want, ddl.TableSpec.StorageParams)
	}
}

func TestIndexOptionsMatchAcrossParsers(t *testing.T) {
	ddls := parseDDLWithEachParser(t, `
CREATE UNIQUE INDEX i ON t USING btree (a)
  NULLS NOT DISTINCT
  WITH (fillfactor = 70, deduplicate_items = off);
`)
	for _, ddl := range ddls {
		assert.True(t, ddl.IndexSpec.NullsNotDistinct)
	}
	assert.Equal(t, ddls[0].IndexSpec.Options, ddls[1].IndexSpec.Options)
}

func TestIndexOnOnlyMatchesAcrossParsers(t *testing.T) {
	for _, sql := range []string{
		"CREATE INDEX i ON ONLY t (a)",
		"CREATE INDEX i ON ONLY t USING btree (a)",
		"CREATE INDEX IF NOT EXISTS i ON ONLY t (a)",
		"CREATE INDEX IF NOT EXISTS i ON ONLY t USING btree (a)",
	} {
		for _, ddl := range parseDDLWithEachParser(t, sql) {
			assert.True(t, ddl.IndexSpec.Only, sql)
		}
	}
	for _, ddl := range parseDDLWithEachParser(t, "CREATE INDEX i ON t (a)") {
		assert.False(t, ddl.IndexSpec.Only)
	}
}

func TestPartitionOfMatchesAcrossParsers(t *testing.T) {
	ddls := parseDDLWithEachParser(t, "CREATE TABLE s.logs_1 PARTITION OF s.logs FOR VALUES FROM (0) TO (100)")
	for _, ddl := range ddls {
		require.NotNil(t, ddl.PartitionOf)
	}
	assert.Equal(t, ddls[0].NewName, ddls[1].NewName)
	assert.Equal(t, ddls[0].PartitionOf.ParentTable, ddls[1].PartitionOf.ParentTable)
}

func TestPartitionIsNotRecreatedWhenOnlyOneSchemaFallsBack(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	partitioned := `
CREATE TABLE logs (id bigint NOT NULL) PARTITION BY RANGE (id);
CREATE TABLE logs_1 PARTITION OF logs FOR VALUES FROM (0) TO (100);
`
	config := database.GeneratorConfig{EnableDrop: true}
	generate := func(desired, current string, config database.GeneratorConfig) ([]string, error) {
		return schema.GenerateIdempotentDDLs(
			schema.GeneratorModePostgres, NewParserWithMode(PsqldefParserModeAuto), desired, current, config, "public",
		)
	}
	// The generic parser rejects the access method, so this schema is parsed by pgquery.
	fallback := partitioned + "CREATE TABLE h (id int) USING heap;"
	parsed := partitioned + "CREATE TABLE h (id int);"
	for _, schemas := range [][2]string{{fallback, parsed}, {parsed, fallback}} {
		for _, legacyIgnoreQuotes := range []bool{true, false} {
			config.LegacyIgnoreQuotes = legacyIgnoreQuotes
			ddls, err := generate(schemas[0], schemas[1], config)
			require.NoError(t, err)
			assert.Empty(t, ddls)
		}
	}

	ddls, err := generate(fallback+"ALTER TABLE logs_1 ENABLE ROW LEVEL SECURITY;", parsed, config)
	require.NoError(t, err)
	assert.Equal(t, []string{"ALTER TABLE logs_1 ENABLE ROW LEVEL SECURITY"}, ddls)

	// These are created only along with the partition, as they are not exported.
	primaryKey := partitioned + "ALTER TABLE logs_1 ADD PRIMARY KEY (id); CREATE TABLE h (id int) USING heap;"
	inlineConstraints := `
CREATE TABLE logs (id bigint NOT NULL) PARTITION BY RANGE (id);
CREATE TABLE logs_1 PARTITION OF logs (PRIMARY KEY (id), UNIQUE (id), CONSTRAINT c CHECK (id > 0)) FOR VALUES FROM (0) TO (100) WITH (fillfactor = 70);
CREATE TABLE h (id int);
`
	for _, desired := range []string{primaryKey, inlineConstraints, fallback + "CREATE INDEX ON logs_1 (id);"} {
		for _, current := range []string{fallback, parsed} {
			ddls, err = generate(desired, current, config)
			require.NoError(t, err)
			assert.Empty(t, ddls)
		}
	}
	ddls, err = generate(primaryKey, "CREATE TABLE logs (id bigint NOT NULL) PARTITION BY RANGE (id); CREATE TABLE h (id int);", config)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"CREATE TABLE logs_1 PARTITION OF logs FOR VALUES FROM (0) TO (100)",
		"ALTER TABLE logs_1 ADD PRIMARY KEY (id)",
	}, ddls)

	// The generic parser rejects even a named one, whichever parser read the current schema.
	_, err = generate(parsed+"CREATE INDEX i ON logs_1 (id);", fallback, config)
	assert.EqualError(t, err, "CREATE INDEX is performed before CREATE TABLE: CREATE INDEX i ON logs_1 (id)")
}

func TestRangeSubselectWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	statements, err := postgresParser.Parse(`
CREATE VIEW set_view AS
SELECT * FROM ((SELECT 1 AS id) UNION ALL (SELECT 2 AS id)) AS s;
`)
	require.NoError(t, err)
	require.Len(t, statements, 1)

	ddl, ok := statements[0].Statement.(*parser.DDL)
	require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
	require.NotNil(t, ddl.View)

	viewDefinition := parser.String(ddl.View.Definition)
	assert.Equal(t, "select * from (select 1 as id union all select 2 as id) as s", viewDefinition)
	assert.NotContains(t, viewDefinition, "from  ")
}

func TestParenthesizedSetOperationWithJoinsInAutoMode(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	postgresParser := NewParserWithMode(PsqldefParserModeAuto)

	statements, err := postgresParser.Parse(`CREATE VIEW v AS SELECT * FROM (
  (SELECT a.id, a.name FROM a JOIN x USING (id))
  UNION ALL
  (SELECT b.id, b.name FROM b JOIN x USING (id))
) t;`)
	require.NoError(t, err)
	require.Len(t, statements, 1)

	ddl, ok := statements[0].Statement.(*parser.DDL)
	require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
	require.NotNil(t, ddl.View)
}

func TestSetOperationAutoFallback(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	postgresParser := NewParserWithMode(PsqldefParserModeAuto)

	statements, err := postgresParser.Parse(`
CREATE TABLE t (id int) USING heap;
CREATE VIEW set_view AS SELECT 1 AS id UNION ALL SELECT 2 AS id;
`)
	require.NoError(t, err)
	require.Len(t, statements, 2)

	ddl, ok := statements[1].Statement.(*parser.DDL)
	require.True(t, ok, "expected DDL statement, got %T", statements[1].Statement)
	require.NotNil(t, ddl.View)
	assert.Equal(t, "select 1 as id union all select 2 as id", parser.String(ddl.View.Definition))
}

func TestSetOperationVariantsWithPgquery(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "union",
			sql:  "SELECT 1 AS id UNION SELECT 2 AS id",
			want: "select 1 as id union select 2 as id",
		},
		{
			name: "intersect all",
			sql:  "SELECT 1 AS id INTERSECT ALL SELECT 1 AS id",
			want: "select 1 as id intersect all select 1 as id",
		},
		{
			name: "intersect",
			sql:  "SELECT 1 AS id INTERSECT SELECT 1 AS id",
			want: "select 1 as id intersect select 1 as id",
		},
		{
			name: "except all",
			sql:  "SELECT 1 AS id EXCEPT ALL SELECT 2 AS id",
			want: "select 1 as id except all select 2 as id",
		},
		{
			name: "except",
			sql:  "SELECT 1 AS id EXCEPT SELECT 2 AS id",
			want: "select 1 as id except select 2 as id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PSQLDEF_PARSER", "pgquery")
			postgresParser := NewParserWithMode(PsqldefParserModePgquery)

			statements, err := postgresParser.Parse("CREATE VIEW set_view AS " + tt.sql)
			require.NoError(t, err)
			require.Len(t, statements, 1)

			ddl, ok := statements[0].Statement.(*parser.DDL)
			require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
			require.NotNil(t, ddl.View)
			assert.Equal(t, tt.want, parser.String(ddl.View.Definition))
		})
	}
}

func TestSetOperationErrorsWithPgquery(t *testing.T) {
	postgresParser := PostgresParser{}

	tests := []struct {
		name string
		stmt *pgquery.SelectStmt
		want string
	}{
		{
			name: "left select",
			stmt: &pgquery.SelectStmt{
				LimitOption: pgquery.LimitOption_LIMIT_OPTION_DEFAULT,
				Op:          pgquery.SetOperation_SETOP_UNION,
				Larg:        unsupportedSortSelectStmt(),
				Rarg:        selectOneStmt(),
			},
			want: "unhandled node in parseSelectStmt",
		},
		{
			name: "right select",
			stmt: &pgquery.SelectStmt{
				LimitOption: pgquery.LimitOption_LIMIT_OPTION_DEFAULT,
				Op:          pgquery.SetOperation_SETOP_UNION,
				Larg:        selectOneStmt(),
				Rarg:        unsupportedSortSelectStmt(),
			},
			want: "unhandled node in parseSelectStmt",
		},
		{
			name: "operation",
			stmt: &pgquery.SelectStmt{
				LimitOption: pgquery.LimitOption_LIMIT_OPTION_DEFAULT,
				Op:          pgquery.SetOperation_SET_OPERATION_UNDEFINED,
				Larg:        selectOneStmt(),
				Rarg:        selectOneStmt(),
			},
			want: "unsupported set operation in parseSelectStmt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := postgresParser.parseSelectStmt(tt.stmt)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestMultipleFromEntriesWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	_, err := postgresParser.Parse(`CREATE VIEW v AS SELECT * FROM a, b;`)
	require.ErrorContains(t, err, "unhandled multiple FROM entries in parseSelectStmt")
}

func TestUnsupportedLateralSubselectWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	_, err := postgresParser.Parse(`CREATE VIEW v AS SELECT * FROM LATERAL (SELECT 1 AS id) AS s;`)
	require.ErrorContains(t, err, "unhandled lateral subquery in parseSelectStmt")
}

func TestUnsupportedSubselectSortWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	_, err := postgresParser.Parse(`CREATE VIEW v AS SELECT * FROM (SELECT 1 AS id ORDER BY id) AS s;`)
	require.ErrorContains(t, err, "unhandled node in parseSelectStmt")
}

func TestUnsupportedValuesListsWithPgquery(t *testing.T) {
	postgresParser := PostgresParser{}

	_, err := postgresParser.parseSelectStmt(&pgquery.SelectStmt{
		LimitOption: pgquery.LimitOption_LIMIT_OPTION_DEFAULT,
		Op:          pgquery.SetOperation_SETOP_NONE,
		ValuesLists: []*pgquery.Node{{}},
	})
	require.ErrorContains(t, err, "unhandled node in parseSelectStmt")
}

func TestUnsupportedSubqueryNodeWithPgquery(t *testing.T) {
	postgresParser := PostgresParser{}

	stmt := selectOneStmt()
	stmt.FromClause = []*pgquery.Node{
		{
			Node: &pgquery.Node_RangeSubselect{
				RangeSubselect: &pgquery.RangeSubselect{
					Subquery: intConstNode(1),
				},
			},
		},
	}

	_, err := postgresParser.parseSelectStmt(stmt)
	require.ErrorContains(t, err, "unknown subquery node in parseSelectStmt")
}

func TestAliasColumnNamesWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	statements, err := postgresParser.Parse(`
CREATE VIEW v AS
SELECT * FROM (SELECT 1 AS id, 2 AS other) AS s(a, b);
`)
	require.NoError(t, err)
	require.Len(t, statements, 1)

	ddl, ok := statements[0].Statement.(*parser.DDL)
	require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
	require.NotNil(t, ddl.View)

	assert.Equal(t, "select * from (select 1 as id, 2 as other) as s(a, b)", parser.String(ddl.View.Definition))
}

func TestRangeVarWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	statements, err := postgresParser.Parse(`CREATE VIEW v AS SELECT 1 AS id FROM public.users AS u;`)
	require.NoError(t, err)
	require.Len(t, statements, 1)

	ddl, ok := statements[0].Statement.(*parser.DDL)
	require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
	require.NotNil(t, ddl.View)

	assert.Equal(t, "select 1 as id from public.users as u", parser.String(ddl.View.Definition))
}

func TestUnsupportedCatalogTableNameWithPgquery(t *testing.T) {
	postgresParser := PostgresParser{}

	stmt := selectOneStmt()
	stmt.FromClause = []*pgquery.Node{
		{
			Node: &pgquery.Node_RangeVar{
				RangeVar: &pgquery.RangeVar{
					Catalogname: "db",
					Schemaname:  "public",
					Relname:     "users",
				},
			},
		},
	}

	_, err := postgresParser.parseSelectStmt(stmt)
	require.ErrorContains(t, err, "unhandled node in parseTableName")
}

func TestParseCheckConstraintMultiArgBoolExprWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParserWithMode(PsqldefParserModePgquery)

	statements, err := postgresParser.Parse(`
CREATE TABLE test (
  status text NOT NULL,
  quantity integer,
  price integer,
  CONSTRAINT chk CHECK (
    (status = 'active' AND quantity > 0 AND price IS NOT NULL) OR
    (status = 'archived' AND quantity = 0 AND price IS NULL) OR
    (status = 'deleted' AND quantity IS NULL AND price IS NULL)
  )
);
`)
	require.NoError(t, err)
	require.Len(t, statements, 1)

	ddl, ok := statements[0].Statement.(*parser.DDL)
	require.True(t, ok)
	require.Len(t, ddl.TableSpec.Checks, 1)

	checkExpr := parser.String(ddl.TableSpec.Checks[0].Where.Expr)
	expected := "status = 'active' and quantity > 0 and price is not null" +
		" or status = 'archived' and quantity = 0 and price is null" +
		" or status = 'deleted' and quantity is null and price is null"
	assert.Equal(t, expected, checkExpr)
}

func TestCreatePolicyWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")

	tests := []struct {
		name           string
		sql            string
		wantTable      string
		wantPermissive parser.Permissive
		wantScope      string
		wantRoles      []string
		wantUsing      string
		wantWithCheck  string
	}{
		{
			name: "permissive policy with public role and predicates",
			sql: `
CREATE POLICY tenant_isolation_policy ON public.test_table AS PERMISSIVE FOR ALL TO public
USING ((tenant_id)::uuid = tenant_uuid)
WITH CHECK (tenant_id > 0);
`,
			wantTable:      "public.test_table",
			wantPermissive: parser.Permissive("PERMISSIVE"),
			wantScope:      "ALL",
			wantRoles:      []string{"public"},
			wantUsing:      "tenant_id::uuid = tenant_uuid",
			wantWithCheck:  "tenant_id > 0",
		},
		{
			name: "restrictive policy with named role and using only",
			sql: `
CREATE POLICY p_users ON users AS RESTRICTIVE FOR SELECT TO postgres
USING (id = 1);
`,
			wantTable:      "users",
			wantPermissive: parser.Permissive("RESTRICTIVE"),
			wantScope:      "SELECT",
			wantRoles:      []string{"postgres"},
			wantUsing:      "id = 1",
		},
		{
			name: "policy without roles or predicates",
			sql: `
CREATE POLICY p_all ON users;
`,
			wantTable:      "users",
			wantPermissive: parser.Permissive("PERMISSIVE"),
			wantScope:      "ALL",
			wantRoles:      []string{"public"},
		},
	}

	sqlParser := NewParserWithMode(PsqldefParserModePgquery)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statements, err := sqlParser.Parse(tt.sql)
			require.NoError(t, err)
			require.Len(t, statements, 1)

			ddl, ok := statements[0].Statement.(*parser.DDL)
			require.True(t, ok, "expected DDL statement, got %T", statements[0].Statement)
			require.Equal(t, parser.CreatePolicy, ddl.Action)
			require.NotNil(t, ddl.Policy)

			assert.Equal(t, tt.wantTable, parser.String(ddl.Table))
			assert.Equal(t, tt.wantPermissive, ddl.Policy.Permissive)
			assert.Equal(t, tt.wantScope, ddl.Policy.Scope)
			assert.Equal(t, tt.wantRoles, identNames(ddl.Policy.To))

			if tt.wantUsing == "" {
				assert.Nil(t, ddl.Policy.Using)
			} else {
				require.NotNil(t, ddl.Policy.Using)
				assert.Equal(t, tt.wantUsing, parser.String(ddl.Policy.Using.Expr))
			}

			if tt.wantWithCheck == "" {
				assert.Nil(t, ddl.Policy.WithCheck)
			} else {
				require.NotNil(t, ddl.Policy.WithCheck)
				assert.Equal(t, tt.wantWithCheck, parser.String(ddl.Policy.WithCheck.Expr))
			}
		})
	}
}

func TestCreatePolicyWithPgqueryRejectsUnexpectedRoleNode(t *testing.T) {
	sqlParser := NewParserWithMode(PsqldefParserModePgquery)
	stmt := &pgquery.CreatePolicyStmt{
		Table:      &pgquery.RangeVar{Relname: "users"},
		PolicyName: "p_users",
		CmdName:    "all",
		Roles: []*pgquery.Node{
			{Node: &pgquery.Node_String_{String_: &pgquery.String{Sval: "postgres"}}},
		},
	}

	_, err := sqlParser.parseCreatePolicyStmt(stmt)
	require.EqualError(t, err, "unexpected role type in create policy statement")
}

func TestCreatePolicyWithPgqueryRejectsUnsupportedRoleType(t *testing.T) {
	sqlParser := NewParserWithMode(PsqldefParserModePgquery)
	stmt := &pgquery.CreatePolicyStmt{
		Table:      &pgquery.RangeVar{Relname: "users"},
		PolicyName: "p_users",
		CmdName:    "all",
		Roles: []*pgquery.Node{
			{
				Node: &pgquery.Node_RoleSpec{
					RoleSpec: &pgquery.RoleSpec{Roletype: pgquery.RoleSpecType_ROLESPEC_CURRENT_ROLE},
				},
			},
		},
	}

	_, err := sqlParser.parseCreatePolicyStmt(stmt)
	require.EqualError(t, err, "unsupported role type in create policy statement")
}

func identNames(idents []parser.Ident) []string {
	names := make([]string, 0, len(idents))
	for _, ident := range idents {
		names = append(names, ident.Name)
	}
	return names
}

func selectOneStmt() *pgquery.SelectStmt {
	return &pgquery.SelectStmt{
		LimitOption: pgquery.LimitOption_LIMIT_OPTION_DEFAULT,
		Op:          pgquery.SetOperation_SETOP_NONE,
		TargetList: []*pgquery.Node{
			{
				Node: &pgquery.Node_ResTarget{
					ResTarget: &pgquery.ResTarget{
						Name: "id",
						Val:  intConstNode(1),
					},
				},
			},
		},
	}
}

func unsupportedSortSelectStmt() *pgquery.SelectStmt {
	stmt := selectOneStmt()
	stmt.SortClause = []*pgquery.Node{{}}
	return stmt
}

func intConstNode(n int32) *pgquery.Node {
	return &pgquery.Node{
		Node: &pgquery.Node_AConst{
			AConst: &pgquery.A_Const{
				Val: &pgquery.A_Const_Ival{
					Ival: &pgquery.Integer{Ival: n},
				},
			},
		},
	}
}

// TestParseGrantStmtWithPgquery covers the pgquery-side conversion of GRANT
// statements (table/sequence objects, column lists, WITH GRANT OPTION), which
// the generic parser normally handles first in CI.
func TestParseGrantStmtWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	postgresParser := NewParser()

	tests := []struct {
		sql        string
		objectType string
		privileges []string
		wgo        bool
	}{
		{"GRANT SELECT, INSERT ON TABLE users TO app_user;", "TABLE", []string{"SELECT", "INSERT"}, false},
		{"GRANT USAGE ON SEQUENCE users_id_seq TO app_user;", "SEQUENCE", []string{"USAGE"}, false},
		{"GRANT UPDATE ON SEQUENCE users_id_seq TO app_user WITH GRANT OPTION;", "SEQUENCE", []string{"UPDATE"}, true},
		{"GRANT SELECT (secret, id) ON TABLE users TO app_user;", "TABLE", []string{"SELECT (id, secret)"}, false},
		{"GRANT ALL ON TABLE users TO PUBLIC;", "TABLE", []string{"ALL"}, false},
		{"REVOKE SELECT ON SEQUENCE users_id_seq FROM app_user;", "SEQUENCE", []string{"SELECT"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			statements, err := postgresParser.Parse(tt.sql)
			require.NoError(t, err)
			require.Len(t, statements, 1)

			ddl, ok := statements[0].Statement.(*parser.DDL)
			require.True(t, ok, "expected DDL, got %T", statements[0].Statement)
			require.NotNil(t, ddl.Grant)
			assert.Equal(t, tt.objectType, ddl.Grant.ObjectType)
			privileges := make([]string, len(ddl.Grant.Privileges))
			for i, priv := range ddl.Grant.Privileges {
				privileges[i] = priv.String()
			}
			assert.Equal(t, tt.privileges, privileges)
			assert.Equal(t, tt.wgo, ddl.Grant.WithGrantOption)
		})
	}

	// Unsupported object types surface as an error, not a crash.
	_, err := postgresParser.Parse("GRANT USAGE ON SCHEMA public TO app_user;")
	require.Error(t, err)
}

// TestParseIndexColumnWithPgquery covers the clauses the pgquery adapter used to drop. An index
// parsed without them compares unequal to the one exported from the database, so every run
// rebuilds it.
func TestParseIndexColumnWithPgquery(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	sqlParser := NewParser()

	indexSpecOf := func(t *testing.T, sql string) (*parser.IndexSpec, []parser.IndexColumn) {
		t.Helper()
		statements, err := sqlParser.Parse(sql + ";")
		require.NoError(t, err)
		require.Len(t, statements, 1)
		ddl, ok := statements[0].Statement.(*parser.DDL)
		require.True(t, ok)
		return ddl.IndexSpec, ddl.IndexCols
	}

	t.Run("collation and operator class", func(t *testing.T) {
		_, columns := indexSpecOf(t, `CREATE INDEX i ON t (a COLLATE "C" text_pattern_ops)`)
		require.Len(t, columns, 1)
		assert.Equal(t, `"C"`, columns[0].Collation)
		assert.Equal(t, "text_pattern_ops", columns[0].OperatorClass)
	})

	t.Run("schema qualified collation", func(t *testing.T) {
		_, columns := indexSpecOf(t, `CREATE INDEX i ON t (a COLLATE pg_catalog."C")`)
		require.Len(t, columns, 1)
		assert.Equal(t, `"pg_catalog"."C"`, columns[0].Collation)
	})

	t.Run("nulls ordering", func(t *testing.T) {
		_, columns := indexSpecOf(t, `CREATE INDEX i ON t (a DESC NULLS LAST, b NULLS FIRST, c)`)
		require.Len(t, columns, 3)
		assert.Equal(t, parser.DescScr, columns[0].Direction)
		assert.Equal(t, "last", columns[0].NullsOrdering)
		assert.Equal(t, "first", columns[1].NullsOrdering)
		assert.Equal(t, "", columns[2].NullsOrdering)
	})

	t.Run("quoted column", func(t *testing.T) {
		_, columns := indexSpecOf(t, `CREATE INDEX i ON t ("A")`)
		require.Len(t, columns, 1)
		assert.Equal(t, "A", columns[0].Column.Name)
		assert.True(t, columns[0].Column.Quoted)
	})

	t.Run("expression keeps its clauses", func(t *testing.T) {
		_, columns := indexSpecOf(t, `CREATE INDEX i ON t (lower(a) DESC NULLS FIRST)`)
		require.Len(t, columns, 1)
		require.NotNil(t, columns[0].Expression)
		assert.Equal(t, parser.DescScr, columns[0].Direction)
		assert.Equal(t, "first", columns[0].NullsOrdering)
	})

	t.Run("include columns", func(t *testing.T) {
		indexSpec, _ := indexSpecOf(t, `CREATE INDEX i ON t (a) INCLUDE (b, "C")`)
		require.Len(t, indexSpec.Included, 2)
		assert.Equal(t, "b", indexSpec.Included[0].Name)
		assert.False(t, indexSpec.Included[0].Quoted)
		assert.Equal(t, "C", indexSpec.Included[1].Name)
		assert.True(t, indexSpec.Included[1].Quoted)
	})
}
