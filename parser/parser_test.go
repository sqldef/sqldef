package parser

import (
	"slices"
	"strings"
	"testing"
)

func TestErrorMessageSourcePosition(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		mode        ParserMode
		expectedErr string // The exact expected error message
	}{
		// Single-line errors
		{
			name: "Typo in CREATE INDEX",
			sql:  "CREATE INDEXX idx_name ON users(name)",
			mode: ParserModeMysql,
			expectedErr: `found syntax error when parsing DDL "CREATE INDEXX idx_name ON users(name)": syntax error at line 1, column 15 near 'INDEXX'
  CREATE INDEXX idx_name ON users(name)
                ^`,
		},
		{
			name: "Missing comma between columns",
			sql:  "CREATE TABLE test (id INT name TEXT)",
			mode: ParserModeSQLite3,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE test (id INT name TEXT)": syntax error at line 1, column 32 near 'name'
  CREATE TABLE test (id INT name TEXT)
                                 ^`,
		},
		// Multi-line errors
		{
			name: "Error on second line",
			sql: `CREATE TABLE users (
    id INTEGER PRIMARY KEY
    name TEXT NOT NULL
)`,
			mode: ParserModeSQLite3,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE users (
    id INTEGER PRIMARY KEY
    name TEXT NOT NULL
)": syntax error at line 3, column 10 near 'name'
      name TEXT NOT NULL
           ^`,
		},
		{
			name: "Error on third line with LIKE",
			sql: `CREATE TABLE task (
    id INT PRIMARY KEY
);
CREATE TABLE task_log (LIKE task)`,
			mode: ParserModePostgres,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE task (
    id INT PRIMARY KEY
);
CREATE TABLE task_log (LIKE task)": syntax error at line 4, column 8 near 'create'
  CREATE TABLE task_log (LIKE task)
         ^`,
		},
		{
			name: "Multi-statement with error in second",
			sql: `CREATE TABLE users (id INT);
CREATE TABLEE posts (id INT)`,
			mode: ParserModeMysql,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE users (id INT);
CREATE TABLEE posts (id INT)": syntax error at line 2, column 8 near 'create'
  CREATE TABLEE posts (id INT)
         ^`,
		},
		// Trailing comma errors
		{
			name: "Trailing comma in CREATE TABLE",
			sql:  "CREATE TABLE test (id INT,)",
			mode: ParserModeSQLite3,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE test (id INT,)": trailing comma is not allowed in column definitions at line 1, column 28
  CREATE TABLE test (id INT,)
                             ^`,
		},
		{
			name: "Trailing comma with multiple columns",
			sql:  "CREATE TABLE test (id INT, name TEXT,)",
			mode: ParserModeMysql,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE test (id INT, name TEXT,)": trailing comma is not allowed in column definitions at line 1, column 39
  CREATE TABLE test (id INT, name TEXT,)
                                        ^`,
		},
		// Errors reported by grammar actions before the end of the statement
		{
			name: "Unknown length name",
			sql:  "CREATE TABLE test (name varchar(foo), id INT)",
			mode: ParserModeMssql,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE test (name varchar(foo), id INT)": syntax error around 'foo' at line 1, column 38
  CREATE TABLE test (name varchar(foo), id INT)
                                       ^`,
		},
		{
			name: "Invalid TRIM direction",
			sql:  "CREATE TABLE test (t1 varchar(255), CHECK (TRIM(ASENSITIVE FROM t1)), id INT)",
			mode: ParserModeMysql,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE test (t1 varchar(255), CHECK (TRIM(ASENSITIVE FROM t1)), id INT)": invalid TRIM direction "asensitive" at line 1, column 65 near 'from'
  CREATE TABLE test (t1 varchar(255), CHECK (TRIM(ASENSITIVE FROM t1)), id INT)
                                                                  ^`,
		},
		{
			name: "Type modifier outside PostgreSQL",
			sql:  "CREATE TABLE test (geom geometry(Point,4326), id INT)",
			mode: ParserModeMysql,
			expectedErr: `found syntax error when parsing DDL "CREATE TABLE test (geom geometry(Point,4326), id INT)": a type modifier is not supported here: 'point,4326' at line 1, column 46
  CREATE TABLE test (geom geometry(Point,4326), id INT)
                                               ^`,
		},
		{
			name: "Misspelled REFERENCING in CREATE TRIGGER",
			sql:  "CREATE TRIGGER trg AFTER INSERT ON t REFERENCE NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION f()",
			mode: ParserModePostgres,
			expectedErr: `found syntax error when parsing DDL "CREATE TRIGGER trg AFTER INSERT ON t REFERENCE NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION f()": syntax error around 'REFERENCE' at line 1, column 48 near 'REFERENCE'
  CREATE TRIGGER trg AFTER INSERT ON t REFERENCE NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION f()
                                                 ^`,
		},
		{
			name: "Misspelled OLD in CREATE TRIGGER",
			sql:  "CREATE TRIGGER trg AFTER UPDATE ON t REFERENCING NEW TABLE AS n OLDER TABLE AS o FOR EACH STATEMENT EXECUTE FUNCTION f()",
			mode: ParserModePostgres,
			expectedErr: `found syntax error when parsing DDL "CREATE TRIGGER trg AFTER UPDATE ON t REFERENCING NEW TABLE AS n OLDER TABLE AS o FOR EACH STATEMENT EXECUTE FUNCTION f()": syntax error around 'OLDER' at line 1, column 71 near 'OLDER'
  CREATE TRIGGER trg AFTER UPDATE ON t REFERENCING NEW TABLE AS n OLDER TABLE AS o FOR EACH STATEMENT EXECUTE FUNCTION f()
                                                                        ^`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, tc.mode)
			if err == nil {
				t.Errorf("Expected error but got none")
				return
			}

			errMsg := err.Error()
			if errMsg != tc.expectedErr {
				t.Errorf("Error message mismatch.\nExpected:\n%s\n\nGot:\n%s", tc.expectedErr, errMsg)
			}
		})
	}
}

func TestParseTrimWithExplicitBoth(t *testing.T) {
	stmt, err := ParseDDL("CREATE TABLE test (t1 varchar(255), CHECK (TRIM(BOTH ' ' FROM t1)))", ParserModeMysql)
	if err != nil {
		t.Fatalf("ParseDDL failed: %v", err)
	}

	ddl, ok := stmt.(*DDL)
	if !ok {
		t.Fatalf("expected *DDL, got %T", stmt)
	}
	if len(ddl.TableSpec.Checks) != 1 {
		t.Fatalf("expected one CHECK constraint, got %d", len(ddl.TableSpec.Checks))
	}

	trim, ok := ddl.TableSpec.Checks[0].Where.Expr.(*TrimExpr)
	if !ok {
		t.Fatalf("expected *TrimExpr, got %T", ddl.TableSpec.Checks[0].Where.Expr)
	}
	if trim.Direction != "both" {
		t.Errorf("TRIM direction = %q, want %q", trim.Direction, "both")
	}
	if trim.TrimChar == nil {
		t.Fatal("expected explicit trim character")
	}
	if got := String(trim); got != "trim(both ' ' from t1)" {
		t.Errorf("TRIM expression = %q, want %q", got, "trim(both ' ' from t1)")
	}
}

// TestIntervalColumnType tests INTERVAL support as both a column type and expression
func TestIntervalColumnType(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		shouldParse bool
		description string
	}{
		// INTERVAL as column type tests
		{
			name:        "INTERVAL as simple column type",
			sql:         "CREATE TABLE events (duration INTERVAL)",
			shouldParse: true,
			description: "INTERVAL should work as a basic column type",
		},
		{
			name:        "INTERVAL with precision",
			sql:         "CREATE TABLE events (duration INTERVAL(6))",
			shouldParse: true,
			description: "INTERVAL should accept optional precision",
		},
		{
			name:        "INTERVAL with NOT NULL constraint",
			sql:         "CREATE TABLE events (duration INTERVAL NOT NULL)",
			shouldParse: true,
			description: "INTERVAL columns should support constraints",
		},
		{
			name:        "Multiple INTERVAL columns",
			sql:         "CREATE TABLE events (start_time INTERVAL, end_time INTERVAL NOT NULL, break_time INTERVAL DEFAULT '15 minutes')",
			shouldParse: true,
			description: "Should support multiple INTERVAL columns with various options",
		},
		{
			name:        "INTERVAL with DEFAULT string literal",
			sql:         "CREATE TABLE events (break_time INTERVAL DEFAULT '15 minutes')",
			shouldParse: true,
			description: "INTERVAL should support DEFAULT with string literals",
		},
		{
			name:        "INTERVAL with type cast in DEFAULT",
			sql:         "CREATE TABLE events (break_time VARCHAR(50) DEFAULT '1 day'::interval)",
			shouldParse: true,
			description: "Should support casting to INTERVAL in DEFAULT expressions",
		},
		{
			name:        "ALTER TABLE ADD INTERVAL column",
			sql:         "ALTER TABLE events ADD break_time INTERVAL",
			shouldParse: false, // ALTER TABLE ADD COLUMN not yet implemented in parser
			description: "ALTER TABLE ADD COLUMN syntax not yet supported (separate from INTERVAL feature)",
		},
		{
			name:        "CREATE INDEX on INTERVAL column",
			sql:         "CREATE INDEX idx_duration ON events (duration)",
			shouldParse: true,
			description: "Should be able to create indexes on INTERVAL columns",
		},
		// Type casting tests
		{
			name:        "Cast string to INTERVAL using ::",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT '1 hour'::interval)",
			shouldParse: true,
			description: "Should support :: casting to INTERVAL",
		},
		{
			name:        "Cast to various types including INTERVAL",
			sql:         "CREATE TABLE test (a VARCHAR(50) DEFAULT '1'::int, b VARCHAR(50) DEFAULT '1 day'::interval)",
			shouldParse: true,
			description: "INTERVAL casting should work alongside other type casts",
		},
		// Edge cases and complex scenarios
		{
			name: "INTERVAL in complex table definition",
			sql: `CREATE TABLE scheduled_events (
				id SERIAL PRIMARY KEY,
				name VARCHAR(255) NOT NULL,
				duration INTERVAL NOT NULL,
				break_time INTERVAL DEFAULT '10 minutes',
				total_time INTERVAL,
				created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
			)`,
			shouldParse: true,
			description: "INTERVAL should work in complex real-world table definitions",
		},
		{
			name:        "INTERVAL array type",
			sql:         "CREATE TABLE events (durations INTERVAL[])",
			shouldParse: true,
			description: "Should support INTERVAL array types",
		},
		{
			name:        "INTERVAL with CHECK constraint referencing it",
			sql:         "CREATE TABLE events (duration INTERVAL, CONSTRAINT positive_duration CHECK (duration > '0'::interval))",
			shouldParse: true,
			description: "INTERVAL columns should work with CHECK constraints",
		},

		// Extended TYPECAST tests with parameters
		{
			name:        "TYPECAST to VARCHAR with length",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT 'hello'::varchar(10))",
			shouldParse: true,
			description: "Should support ::varchar(n) casting",
		},
		{
			name:        "TYPECAST to CHARACTER VARYING with length",
			sql:         "CREATE TABLE test (val TEXT DEFAULT 'hello'::character varying(20))",
			shouldParse: true,
			description: "Should support ::character varying(n) casting",
		},
		{
			name:        "TYPECAST to CHAR with length",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT 'A'::char(1))",
			shouldParse: true,
			description: "Should support ::char(n) casting",
		},
		{
			name:        "TYPECAST to CHARACTER with length",
			sql:         "CREATE TABLE test (val TEXT DEFAULT 'B'::character(5))",
			shouldParse: true,
			description: "Should support ::character(n) casting",
		},
		{
			name:        "TYPECAST to NUMERIC with precision",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT '123.45'::numeric(5))",
			shouldParse: true,
			description: "Should support ::numeric(p) casting",
		},
		{
			name:        "TYPECAST to NUMERIC with precision and scale",
			sql:         "CREATE TABLE test (val TEXT DEFAULT '123.45'::numeric(10,2))",
			shouldParse: true,
			description: "Should support ::numeric(p,s) casting",
		},
		{
			name:        "TYPECAST to DECIMAL with precision",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT '99.99'::decimal(4))",
			shouldParse: true,
			description: "Should support ::decimal(p) casting",
		},
		{
			name:        "TYPECAST to DECIMAL with precision and scale",
			sql:         "CREATE TABLE test (val TEXT DEFAULT '99.99'::decimal(5,2))",
			shouldParse: true,
			description: "Should support ::decimal(p,s) casting",
		},
		{
			name:        "TYPECAST to BIT with length",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT '1010'::bit(4))",
			shouldParse: true,
			description: "Should support ::bit(n) casting",
		},
		{
			name:        "TYPECAST to TIMESTAMP with precision",
			sql:         "CREATE TABLE test (val TEXT DEFAULT '2024-01-01 12:00:00'::timestamp(3))",
			shouldParse: true,
			description: "Should support ::timestamp(p) casting",
		},
		{
			name:        "TYPECAST to TIME with precision",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT '12:30:45.123'::time(3))",
			shouldParse: true,
			description: "Should support ::time(p) casting",
		},
		{
			name:        "TYPECAST to TIMESTAMP with precision and time zone",
			sql:         "CREATE TABLE test (a timestamp(0) with time zone DEFAULT (now())::timestamp(0) with time zone)",
			shouldParse: true,
			description: "Should support ::timestamp(p) with time zone casting",
		},
		{
			name:        "TYPECAST to TIME with precision and time zone",
			sql:         "CREATE TABLE test (a time(0) with time zone DEFAULT (now())::time(0) with time zone)",
			shouldParse: true,
			description: "Should support ::time(p) with time zone casting",
		},
		{
			name:        "TYPECAST in VIEW with numeric parameters",
			sql:         "CREATE VIEW test_view AS SELECT amount::numeric(10,2) AS amount_num FROM orders",
			shouldParse: true,
			description: "Should support parameterized TYPECAST in VIEW definitions",
		},
		{
			name:        "Multiple TYPECAST with parameters in same statement",
			sql:         "CREATE TABLE test (a VARCHAR(50) DEFAULT '10'::varchar(5), b TEXT DEFAULT '99.99'::numeric(4,2), c VARCHAR(100) DEFAULT 'X'::char(1))",
			shouldParse: true,
			description: "Should support multiple parameterized TYPECASTs",
		},
		{
			name:        "TYPECAST in CHECK constraint",
			sql:         "CREATE TABLE test (amount TEXT, CONSTRAINT valid_amount CHECK (amount::numeric(10,2) > 0))",
			shouldParse: true,
			description: "Should support parameterized TYPECAST in CHECK constraints",
		},
		{
			name:        "TYPECAST in function call",
			sql:         "CREATE TABLE test (val VARCHAR(50) DEFAULT COALESCE('123'::varchar(10), 'default'))",
			shouldParse: true,
			description: "Should support parameterized TYPECAST within function calls",
		},
		{
			name:        "TYPECAST with parentheses in expressions",
			sql:         "CREATE VIEW test_view AS SELECT (amount)::numeric(10,2) AS amount FROM orders",
			shouldParse: true,
			description: "Should handle parenthesized expressions before TYPECAST",
		},
		{
			name:        "Chained TYPECAST operations",
			sql:         "CREATE TABLE test (val TEXT DEFAULT '123'::varchar(10))",
			shouldParse: true,
			description: "Should support TYPECAST operations with varchar parameter",
		},
		{
			name:        "Chained TYPECAST - simple types",
			sql:         "CREATE TABLE test (val TEXT DEFAULT CURRENT_TIMESTAMP::date::text)",
			shouldParse: true,
			description: "Should support chained typecasts like value::type1::type2",
		},
		{
			name:        "CREATE EXTENSION with user-defined extension name",
			sql:         "CREATE EXTENSION my_extension",
			shouldParse: true,
			description: "Should support CREATE EXTENSION with user-defined extension name",
		},
		{
			name:        "CREATE EXTENSION with user-defined extension name (quoted)",
			sql:         "CREATE EXTENSION \"my extension\"",
			shouldParse: true,
			description: "Should support CREATE EXTENSION with user-defined extension name",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, ParserModePostgres)

			if tc.shouldParse && err != nil {
				t.Errorf("%s\nSQL: %s\nError: %v", tc.description, tc.sql, err)
			} else if !tc.shouldParse && err == nil {
				t.Errorf("Expected parse error but got none.\n%s\nSQL: %s", tc.description, tc.sql)
			}
		})
	}
}

// TestCTEParsing tests Common Table Expression (WITH clause) support
func TestCTEParsing(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		shouldParse bool
		description string
	}{
		{
			name: "Simplest CTE",
			sql: `CREATE VIEW test_view AS
WITH cte AS (
  SELECT 1 as id
)
SELECT * FROM cte`,
			shouldParse: true,
			description: "Basic CTE should parse successfully",
		},
		{
			name: "CTE with comment after WITH",
			sql: `CREATE VIEW test_view AS
WITH
-- This is a comment
cte AS (
  SELECT 1 as id
)
SELECT * FROM cte`,
			shouldParse: true,
			description: "CTE with comment immediately after WITH should parse",
		},
		{
			name: "Multiple CTEs with comments",
			sql: `CREATE VIEW test_view AS
WITH
-- First CTE
cte1 AS (
  SELECT 1 as id
),
-- Second CTE
cte2 AS (
  SELECT 2 as id
)
SELECT * FROM cte1`,
			shouldParse: true,
			description: "Multiple CTEs with comments between them should parse",
		},
		{
			name: "CTE with CROSS JOIN",
			sql: `CREATE VIEW test_view AS
WITH cte AS (
  SELECT t1.id, t2.value
  FROM table1 t1
  CROSS JOIN table2 t2
)
SELECT * FROM cte`,
			shouldParse: true,
			description: "CTE containing CROSS JOIN should parse",
		},
		{
			name: "Materialized View with CTE",
			sql: `CREATE MATERIALIZED VIEW test_view AS
WITH cte AS (
  SELECT 1 as id
)
SELECT * FROM cte`,
			shouldParse: true,
			description: "Materialized view with CTE should parse",
		},
		{
			name: "WITH RECURSIVE - basic",
			sql: `CREATE VIEW test_view AS
WITH RECURSIVE cte AS (
  SELECT 1 as n
  UNION ALL
  SELECT n + 1 FROM cte WHERE n < 10
)
SELECT * FROM cte`,
			shouldParse: true,
			description: "WITH RECURSIVE should parse successfully",
		},
		{
			name: "WITH RECURSIVE - hierarchy traversal",
			sql: `CREATE VIEW employee_hierarchy AS
WITH RECURSIVE subordinates AS (
  SELECT employee_id, manager_id, 1 AS emp_level
  FROM employees
  WHERE manager_id IS NULL
  UNION ALL
  SELECT e.employee_id, e.manager_id, s.emp_level + 1
  FROM employees e
  INNER JOIN subordinates s ON s.employee_id = e.manager_id
)
SELECT * FROM subordinates`,
			shouldParse: true,
			description: "WITH RECURSIVE for hierarchical queries should parse",
		},
		{
			name: "WITH RECURSIVE in materialized view",
			sql: `CREATE MATERIALIZED VIEW numbers AS
WITH RECURSIVE cte AS (
  SELECT 1 as n
  UNION ALL
  SELECT n + 1 FROM cte WHERE n < 100
)
SELECT * FROM cte`,
			shouldParse: true,
			description: "WITH RECURSIVE in materialized view should parse",
		},
		{
			name: "Complex CTE with multiple CTEs and PostgreSQL functions",
			sql: `CREATE VIEW v_product_summary AS
WITH
-- Calculate counts
event_counts AS (
  SELECT
    p.id AS product_id,
    e.id AS event_id,
    COUNT(DISTINCT pe.event_id) AS count_until_event
  FROM products p
  CROSS JOIN events e
  LEFT JOIN product_events pe ON p.id = pe.product_id
  GROUP BY p.id, e.id
),
-- Calculate release date
release_dates AS (
  SELECT
    p.id AS product_id,
    e.id AS event_id,
    make_date(p.release_year, p.release_month, 1) AS release_date
  FROM products p
  CROSS JOIN events e
)
SELECT
  rd.product_id,
  rd.event_id,
  format('%s-%s', rd.release_date, ec.count_until_event) AS summary
FROM release_dates rd
LEFT JOIN event_counts ec ON rd.product_id = ec.product_id`,
			shouldParse: true,
			description: "Complex CTE with multiple CTEs, comments, CROSS JOIN, and PostgreSQL functions",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, ParserModePostgres)

			if tc.shouldParse && err != nil {
				t.Errorf("%s\nSQL: %s\nError: %v", tc.description, tc.sql, err)
			} else if !tc.shouldParse && err == nil {
				t.Errorf("Expected parse error but got none.\n%s\nSQL: %s", tc.description, tc.sql)
			}
		})
	}
}

// TestCommentKeywordPeekSkipsSQLComments guards the peek-for-ON lexer branch
// that decides whether `comment` in Postgres mode should be lexed as
// COMMENT_KEYWORD (statement leader) or PG_COMMENT (identifier). The peek must
// skip SQL comments; otherwise `COMMENT /* c */ ON TABLE ...` misidentifies
// the leader and the parse fails.
func TestCommentKeywordPeekSkipsSQLComments(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		shouldParse bool
	}{
		{
			name:        "bare COMMENT ON statement",
			sql:         "COMMENT ON TABLE t IS 'x'",
			shouldParse: true,
		},
		{
			name:        "COMMENT with C-style comment before ON",
			sql:         "COMMENT /* note */ ON TABLE t IS 'x'",
			shouldParse: true,
		},
		{
			name:        "COMMENT with line comment before ON",
			sql:         "COMMENT\n-- note\nON TABLE t IS 'x'",
			shouldParse: true,
		},
		{
			name:        "comment as bare column name",
			sql:         "CREATE TABLE t (comment text)",
			shouldParse: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, ParserModePostgres)
			if tc.shouldParse && err != nil {
				t.Errorf("expected parse to succeed but got error: %v\nSQL: %s", err, tc.sql)
			}
		})
	}
}

func TestNowFunctionInDefaultExpression(t *testing.T) {
	sql := "CREATE TABLE test (pk timestamp primary key default now())"

	statement, err := ParseDDL(sql, ParserModePostgres)
	if err != nil {
		t.Fatalf("failed to parse NOW() default expression: %v", err)
	}

	got := String(statement)
	if got != "create table test (\n\tpk timestamp default(now()) primary key\n)" {
		t.Fatalf("unexpected normalized SQL:\n%s", got)
	}
}

func TestCurrentUserInDefaultExpression(t *testing.T) {
	sql := "CREATE TABLE test (id int primary key, created_by text default current_user not null)"

	statement, err := ParseDDL(sql, ParserModePostgres)
	if err != nil {
		t.Fatalf("failed to parse CURRENT_USER default expression: %v", err)
	}

	got := String(statement)
	if !strings.Contains(got, "default(current_user)") {
		t.Fatalf("unexpected normalized SQL:\n%s", got)
	}
}

func TestTypecastTimestampWithTimeZonePreserved(t *testing.T) {
	// Regression: a cast to timestamp(p)/time(p) with time zone must keep the
	// time zone modifier when re-serialized. Dropping it turns the cast into a
	// different type (without time zone), silently diverging the stored DEFAULT.
	cases := []struct {
		sql  string
		want string
	}{
		{
			sql:  "CREATE TABLE test (a timestamp(0) with time zone DEFAULT (now())::timestamp(0) with time zone)",
			want: "a timestamp(0) with time zone default((now())::timestamp(0) with time zone)",
		},
		{
			sql:  "CREATE TABLE test (a time(0) with time zone DEFAULT (now())::time(0) with time zone)",
			want: "a time(0) with time zone default((now())::time(0) with time zone)",
		},
	}
	for _, tc := range cases {
		statement, err := ParseDDL(tc.sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("failed to parse %q: %v", tc.sql, err)
		}
		got := String(statement)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("time zone modifier not preserved.\nSQL:  %s\nwant substring: %s\ngot:  %s", tc.sql, tc.want, got)
		}
	}
}

func TestUniqueNullsNotDistinctConstraintFormatting(t *testing.T) {
	sql := "CREATE TABLE test (a integer, b integer, CONSTRAINT x UNIQUE NULLS NOT DISTINCT (a, b))"

	statement, err := ParseDDL(sql, ParserModePostgres)
	if err != nil {
		t.Fatalf("failed to parse UNIQUE NULLS NOT DISTINCT constraint: %v", err)
	}

	got := String(statement)
	want := "create table test (\n\ta integer,\n\tb integer,\n\tunique x nulls not distinct (a, b)\n)"
	if got != want {
		t.Fatalf("unexpected normalized SQL:\n%s", got)
	}
}

func TestConstraintIncludeColumnsFormatting(t *testing.T) {
	sql := `CREATE TABLE test (a integer, b integer, c integer, CONSTRAINT x UNIQUE (a) INCLUDE (b, c))`

	statement, err := ParseDDL(sql, ParserModePostgres)
	if err != nil {
		t.Fatalf("failed to parse UNIQUE ... INCLUDE constraint: %v", err)
	}

	got := String(statement)
	want := "create table test (\n\ta integer,\n\tb integer,\n\tc integer,\n\tunique x (a) include (b, c)\n)"
	if got != want {
		t.Fatalf("unexpected normalized SQL:\n%s", got)
	}
}

// TestTypeKeywordsAsIndexColumns tests that type keywords (uuid, int, bigint, etc.)
// can be used as unquoted column names in index definitions
func TestTypeKeywordsAsIndexColumns(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		shouldParse bool
		description string
	}{
		// UNIQUE constraint with type keywords as column names
		{
			name:        "UNIQUE constraint with uuid column",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_uuid_key" UNIQUE (uuid)`,
			shouldParse: true,
			description: "uuid should be usable as unquoted column name in UNIQUE constraint",
		},
		{
			name:        "UNIQUE constraint with int column",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_int_key" UNIQUE (int)`,
			shouldParse: true,
			description: "int should be usable as unquoted column name in UNIQUE constraint",
		},
		{
			name:        "UNIQUE constraint with bigint column",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_bigint_key" UNIQUE (bigint)`,
			shouldParse: true,
			description: "bigint should be usable as unquoted column name in UNIQUE constraint",
		},
		{
			name:        "UNIQUE constraint with json column",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_json_key" UNIQUE (json)`,
			shouldParse: true,
			description: "json should be usable as unquoted column name in UNIQUE constraint",
		},
		{
			name:        "UNIQUE constraint with varchar column",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_varchar_key" UNIQUE (varchar)`,
			shouldParse: true,
			description: "varchar should be usable as unquoted column name in UNIQUE constraint",
		},
		// PRIMARY KEY with type keywords
		{
			name:        "PRIMARY KEY with uuid column",
			sql:         `ALTER TABLE ONLY "test" ADD CONSTRAINT "test_pkey" PRIMARY KEY (uuid)`,
			shouldParse: true,
			description: "uuid should be usable as unquoted column name in PRIMARY KEY",
		},
		// CREATE INDEX with type keywords
		{
			name:        "CREATE INDEX on uuid column",
			sql:         `CREATE INDEX idx_uuid ON test (uuid)`,
			shouldParse: true,
			description: "uuid should be usable as unquoted column name in CREATE INDEX",
		},
		{
			name:        "CREATE UNIQUE INDEX on int column",
			sql:         `CREATE UNIQUE INDEX idx_int ON test (int)`,
			shouldParse: true,
			description: "int should be usable as unquoted column name in CREATE UNIQUE INDEX",
		},
		// Multiple columns including type keywords
		{
			name:        "UNIQUE constraint with multiple columns including uuid",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_multi_key" UNIQUE (name, uuid)`,
			shouldParse: true,
			description: "uuid should work alongside regular column names",
		},
		{
			name:        "CREATE INDEX with multiple type keyword columns",
			sql:         `CREATE INDEX idx_multi ON test (uuid, int, bigint)`,
			shouldParse: true,
			description: "Multiple type keywords should be usable together",
		},
		// Quoted versions should also work
		{
			name:        "UNIQUE constraint with quoted uuid column",
			sql:         `ALTER TABLE "test" ADD CONSTRAINT "test_uuid_key" UNIQUE ("uuid")`,
			shouldParse: true,
			description: "Quoted uuid should also parse successfully",
		},
		// CREATE TABLE with inline UNIQUE constraint using quoted uuid column name
		{
			name:        "CREATE TABLE with inline UNIQUE on quoted uuid column",
			sql:         `CREATE TABLE test ("uuid" UUID NOT NULL, CONSTRAINT test_uuid_key UNIQUE (uuid))`,
			shouldParse: true,
			description: "Inline UNIQUE constraint should work with uuid column name",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, ParserModePostgres)

			if tc.shouldParse && err != nil {
				t.Errorf("%s\nSQL: %s\nError: %v", tc.description, tc.sql, err)
			} else if !tc.shouldParse && err == nil {
				t.Errorf("Expected parse error but got none.\n%s\nSQL: %s", tc.description, tc.sql)
			}
		})
	}
}

// TestLanguageAsUnquotedIdentifier tests that LANGUAGE can be used as an unquoted index column.
// PostgreSQL classifies it as non-reserved, so the generic parser must accept that form.
func TestLanguageAsUnquotedIdentifier(t *testing.T) {
	sql := `CREATE UNIQUE INDEX index_translations_on_tenant_id_and_language ON translations USING btree (tenant_id, language)`
	if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
		t.Fatalf("unquoted language in index column list should parse: %v", err)
	}
}

// TestUnusedKeywordsAsUnquotedIdentifiers tests that MySQL keywords such as YEAR_MONTH and XOR
// are plain identifiers only in PostgreSQL mode, where pg_get_indexdef writes them unquoted.
func TestUnusedKeywordsAsUnquotedIdentifiers(t *testing.T) {
	for _, sql := range []string{
		`CREATE TABLE public.t (id bigint NOT NULL, year_month text NOT NULL, xor integer)`,
		`CREATE INDEX t_ym ON public.t USING btree (id, year_month)`,
		`CREATE INDEX t_x ON public.t USING btree (id, xor)`,
		`CREATE INDEX t_ym ON public.t USING btree (id) WHERE (year_month IS NOT NULL)`,
		`ALTER TABLE public.t ADD CONSTRAINT t_ym UNIQUE (year_month)`,
	} {
		if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
			t.Errorf("unquoted year_month/xor should parse in PostgreSQL mode: %v", err)
		}
	}

	for _, tc := range []struct {
		sql  string
		mode ParserMode
	}{
		{`CREATE TABLE t (id int, year_month text)`, ParserModeMysql},
		{`CREATE TABLE t (id int, both int)`, ParserModePostgres},
	} {
		if _, err := ParseDDL(tc.sql, tc.mode); err == nil {
			t.Errorf("reserved word as an unquoted column name should not parse: %s", tc.sql)
		}
	}
}

// TestSQLServerKeywordsAsUnquotedIdentifiers tests that words lexed as keywords only for
// SQL Server syntax are not reserved, so they parse as identifiers.
// The keyword table is shared by all modes, so every mode must accept them.
func TestSQLServerKeywordsAsUnquotedIdentifiers(t *testing.T) {
	words := []string{
		"newid", "newsequentialid", "getutcdate", "sysutcdatetime", "try_cast",
		"openjson", "string_split", "apply", "columnstore",
		"pad_index", "ignore_dup_key", "statistics_norecompute", "statistics_incremental", "allow_row_locks", "allow_page_locks",
	}
	modes := []struct {
		name string
		mode ParserMode
	}{
		{"mysql", ParserModeMysql},
		{"postgres", ParserModePostgres},
		{"sqlite3", ParserModeSQLite3},
		{"mssql", ParserModeMssql},
	}

	for _, m := range modes {
		for _, word := range words {
			t.Run(m.name+"/"+word, func(t *testing.T) {
				for _, sql := range []string{
					`CREATE TABLE t (` + word + ` int)`,
					`CREATE INDEX t_` + word + ` ON t (` + word + `)`,
					`CREATE VIEW v AS SELECT ` + word + ` FROM t`,
				} {
					if _, err := ParseDDL(sql, m.mode); err != nil {
						t.Errorf("ParseDDL(%q) failed: %v", sql, err)
					}
				}
			})
		}
	}
}

// LATERAL is only supported for PostgreSQL, so other dialects keep lateral usable as an identifier.
func TestLateralAsUnquotedIdentifier(t *testing.T) {
	for _, m := range []struct {
		name string
		mode ParserMode
	}{
		{"MySQL", ParserModeMysql},
		{"SQLite3", ParserModeSQLite3},
		{"SQL Server", ParserModeMssql},
	} {
		for _, sql := range []string{
			`CREATE TABLE lateral (lateral int)`,
			`CREATE INDEX lateral ON t (lateral)`,
			`CREATE VIEW v AS SELECT lateral FROM lateral`,
		} {
			if _, err := ParseDDL(sql, m.mode); err != nil {
				t.Errorf("unquoted lateral should parse in %s mode: %q: %v", m.name, sql, err)
			}
		}
	}
}

func TestTableFunctionColumnAliasesRequireAlias(t *testing.T) {
	for _, sql := range []string{
		`CREATE VIEW v AS SELECT * FROM unnest(ARRAY[1]) (a)`,
		`CREATE VIEW v AS SELECT * FROM t, LATERAL unnest(ARRAY[1]) (a)`,
	} {
		if _, err := ParseDDL(sql, ParserModePostgres); err == nil || !strings.Contains(err.Error(), "a column alias list requires a table alias") {
			t.Errorf("ParseDDL(%q) should fail for a column alias list without an alias, got %v", sql, err)
		}
	}
}

func TestWithOrdinalityAndCTENamedOrdinality(t *testing.T) {
	for _, sql := range []string{
		`CREATE VIEW v AS SELECT * FROM unnest(ARRAY[1]) WITH ORDINALITY`,
		`CREATE VIEW v AS SELECT * FROM unnest(ARRAY[1]) WITH ORDINALITY t`,
		`CREATE VIEW v AS SELECT * FROM unnest(ARRAY[1]) WITH ORDINALITY AS t(a, n)`,
		`CREATE VIEW v AS WITH ordinality AS (SELECT 1) SELECT * FROM ordinality`,
	} {
		if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
			t.Errorf("ParseDDL(%q) failed: %v", sql, err)
		}
	}
}

func TestQuotedOrdinalityIsNotWithOrdinality(t *testing.T) {
	sql := `CREATE VIEW v AS SELECT * FROM unnest(ARRAY[1]) WITH "ordinality"`
	if _, err := ParseDDL(sql, ParserModePostgres); err == nil {
		t.Errorf("ParseDDL(%q) should fail", sql)
	}
}

// No supported database reserves stream, and pg_get_indexdef writes it unquoted.
func TestStreamAsUnquotedIdentifier(t *testing.T) {
	sqls := []string{
		`CREATE TABLE stream (id bigint NOT NULL, stream text)`,
		`CREATE INDEX idx_stream_start_at ON public.stream USING btree (start_at)`,
		`CREATE INDEX idx_stream_start_at ON public.stream USING btree (id, start_at) WHERE (start_at IS NOT NULL)`,
		`CREATE INDEX idx_t_stream ON t (stream)`,
		`ALTER TABLE t ADD CONSTRAINT t_stream_id_fkey FOREIGN KEY (stream_id) REFERENCES stream (id)`,
	}
	for _, m := range []struct {
		name string
		mode ParserMode
	}{
		{"MySQL", ParserModeMysql},
		{"PostgreSQL", ParserModePostgres},
		{"SQLite3", ParserModeSQLite3},
		{"SQL Server", ParserModeMssql},
	} {
		for _, sql := range sqls {
			if _, err := ParseDDL(sql, m.mode); err != nil {
				t.Errorf("unquoted stream should parse in %s mode: %q: %v", m.name, sql, err)
			}
		}
	}
}

func TestAutoRandom(t *testing.T) {
	testCases := []struct {
		name      string
		sql       string
		shardBits int
		rangeBits int
	}{
		{"bare", "CREATE TABLE t (id bigint AUTO_RANDOM, PRIMARY KEY (id))", 0, 0},
		{"shard bits", "CREATE TABLE t (id bigint AUTO_RANDOM(5), PRIMARY KEY (id))", 5, 0},
		{"shard and range", "CREATE TABLE t (id bigint AUTO_RANDOM(5, 54), PRIMARY KEY (id))", 5, 54},
		{"tidb comment", "CREATE TABLE t (id bigint /*T![auto_rand] AUTO_RANDOM(5) */ NOT NULL, PRIMARY KEY (id))", 5, 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := ParseDDL(tc.sql, ParserModeMysql)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			ddl := tree.(*DDL)
			col := ddl.TableSpec.Columns[0]
			if !bool(col.Type.AutoRandom) {
				t.Error("expected AutoRandom=true")
			}
			if col.Type.AutoRandomShardBits != tc.shardBits {
				t.Errorf("expected ShardBits=%d, got %d", tc.shardBits, col.Type.AutoRandomShardBits)
			}
			if col.Type.AutoRandomRange != tc.rangeBits {
				t.Errorf("expected Range=%d, got %d", tc.rangeBits, col.Type.AutoRandomRange)
			}
		})
	}
}

func TestTiDBComments(t *testing.T) {
	testCases := []struct {
		name    string
		sql     string
		options map[string]string
	}{
		{
			"clustered_index",
			"CREATE TABLE t (id bigint NOT NULL, PRIMARY KEY (id) /*T![clustered_index] CLUSTERED */)",
			nil,
		},
		{
			"nonclustered_index",
			"CREATE TABLE t (id bigint NOT NULL AUTO_INCREMENT, PRIMARY KEY (id) /*T![clustered_index] NONCLUSTERED */)",
			nil,
		},
		{
			"auto_id_cache",
			"CREATE TABLE t (id bigint NOT NULL, PRIMARY KEY (id)) /*T![auto_id_cache] AUTO_ID_CACHE=1 */",
			map[string]string{"AUTO_ID_CACHE": "1"},
		},
		{
			"shard_row_id_bits",
			"CREATE TABLE t (a int, b int) /*T! SHARD_ROW_ID_BITS=4 PRE_SPLIT_REGIONS=3 */",
			map[string]string{"SHARD_ROW_ID_BITS": "4", "PRE_SPLIT_REGIONS": "3"},
		},
		{
			"empty_ungated_comment",
			"CREATE TABLE t (a int) /*T! */",
			nil,
		},
		{
			"unclosed_feature_bracket",
			"CREATE TABLE t (a int) /*T![unclosed */",
			nil,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := ParseDDL(tc.sql, ParserModeMysql)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			ddl := tree.(*DDL)
			if ddl.TableSpec == nil {
				t.Fatal("expected TableSpec")
			}
			for key, expected := range tc.options {
				if actual := ddl.TableSpec.Options[key]; actual != expected {
					t.Errorf("option %q: expected %q, got %q", key, expected, actual)
				}
			}
		})
	}
}

// TestInvalidCustomOperators tests that invalid PostgreSQL custom operators produce errors
func TestInvalidCustomOperators(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		description string
	}{
		{
			name:        "Operator containing --",
			sql:         "CREATE VIEW v AS SELECT a <-- b FROM t",
			description: "Operators cannot contain -- (comment sequence)",
		},
		{
			name:        "Operator containing /*",
			sql:         "CREATE VIEW v AS SELECT a </* b FROM t",
			description: "Operators cannot contain /* (comment sequence)",
		},
		{
			name:        "Operator ending in - without special char",
			sql:         "CREATE VIEW v AS SELECT a <- b FROM t",
			description: "Multi-char operators ending in - must contain ~ ! @ # % ^ & | ` ?",
		},
		{
			name:        "Operator ending in + without special char",
			sql:         "CREATE VIEW v AS SELECT a <+ b FROM t",
			description: "Multi-char operators ending in + must contain ~ ! @ # % ^ & | ` ?",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, ParserModePostgres)
			if err == nil {
				t.Errorf("Expected parse error but got none.\n%s\nSQL: %s", tc.description, tc.sql)
			}
		})
	}
}

func TestDefaultFunctionExpressions(t *testing.T) {
	testCases := []struct {
		name string
		sql  string
		mode ParserMode
	}{
		{
			name: "MySQL JSON_ARRAY default wrapped in parentheses",
			sql:  "CREATE TABLE t (id bigint, friend_ids JSON DEFAULT(JSON_ARRAY()))",
			mode: ParserModeMysql,
		},
		{
			name: "MySQL now with precision default wrapped in parentheses",
			sql:  "CREATE TABLE t (created_at datetime(6) DEFAULT (now(6)))",
			mode: ParserModeMysql,
		},
		{
			name: "Postgres uuid_generate_v4 default",
			sql:  "CREATE TABLE t (id uuid DEFAULT uuid_generate_v4())",
			mode: ParserModePostgres,
		},
		{
			name: "Postgres gen_random_uuid default",
			sql:  "CREATE TABLE t (id uuid DEFAULT gen_random_uuid())",
			mode: ParserModePostgres,
		},
		{
			name: "Postgres now default stays a function call",
			sql:  "CREATE TABLE t (created_at timestamp DEFAULT now())",
			mode: ParserModePostgres,
		},
		{
			name: "SQL Server NEWID default",
			sql:  "CREATE TABLE t (id uniqueidentifier DEFAULT NEWID())",
			mode: ParserModeMssql,
		},
		{
			name: "SQL Server NEWSEQUENTIALID default",
			sql:  "CREATE TABLE t (id uniqueidentifier DEFAULT NEWSEQUENTIALID())",
			mode: ParserModeMssql,
		},
		{
			name: "SQL Server GETUTCDATE default",
			sql:  "CREATE TABLE t (created_at datetime2 DEFAULT GETUTCDATE())",
			mode: ParserModeMssql,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseDDL(tc.sql, tc.mode); err != nil {
				t.Fatalf("ParseDDL(%q) failed: %v", tc.sql, err)
			}
		})
	}
}

func TestSQLiteTableOptions(t *testing.T) {
	testCases := []struct {
		name string
		sql  string
		want string
	}{
		{
			"strict",
			"CREATE TABLE t (id integer PRIMARY KEY) STRICT",
			"create table t (\n\tid integer primary key\n) STRICT",
		},
		{
			"without rowid",
			"CREATE TABLE t (id integer PRIMARY KEY) WITHOUT ROWID",
			"create table t (\n\tid integer primary key\n) WITHOUT ROWID",
		},
		{
			"strict and without rowid",
			"CREATE TABLE t (id integer PRIMARY KEY, data text) STRICT, WITHOUT ROWID",
			"create table t (\n\tid integer primary key,\n\tdata text\n) STRICT, WITHOUT ROWID",
		},
		{
			"any type in strict table",
			"CREATE TABLE t (id integer PRIMARY KEY, data ANY) STRICT",
			"create table t (\n\tid integer primary key,\n\tdata ANY\n) STRICT",
		},
		{
			"table option keywords as column names",
			"CREATE TABLE t (strict integer, without text, pragma text) STRICT",
			"create table t (\n\tstrict integer,\n\twithout text,\n\tpragma text\n) STRICT",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := ParseDDL(tc.sql, ParserModeSQLite3)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			got := String(tree)
			if got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestPostgresStorageParamsRoundTrip(t *testing.T) {
	sql := `
CREATE TABLE t (
  id integer
) PARTITION BY RANGE (id) WITH (fillfactor = 070, parallel_workers = +2, log_autovacuum_min_duration = -1, vacuum_truncate)`

	statement, err := ParseDDL(sql, ParserModePostgres)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	got := String(statement)
	want := "create table t (\n\tid integer\n)\npartition by range (id) WITH (fillfactor = 70, log_autovacuum_min_duration = -1, parallel_workers = 2, vacuum_truncate = true)"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	reparsed, err := ParseDDL(got, ParserModePostgres)
	if err != nil {
		t.Fatalf("formatted SQL does not parse: %v", err)
	}
	if String(reparsed) != got {
		t.Fatalf("round trip changed the SQL:\n%s", String(reparsed))
	}
}

// TestPragmaAndDeleteStatements covers the non-DDL statements that some schema
// exports (e.g. Cloudflare D1) interleave with the DDL. They parse instead of
// erroring; the schema layer drops them.
func TestPragmaAndDeleteStatements(t *testing.T) {
	testCases := []struct {
		name string
		sql  string
		want string
	}{
		{"pragma bare", "PRAGMA foreign_keys", "pragma foreign_keys"},
		{"pragma assignment", "PRAGMA defer_foreign_keys = TRUE", "pragma defer_foreign_keys"},
		{"pragma call", "PRAGMA table_info('t')", "pragma table_info"},
		{"delete from", "DELETE FROM sqlite_sequence", "delete from sqlite_sequence"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := ParseDDL(tc.sql, ParserModeSQLite3)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			if got := String(tree); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCreatePolicyPredicates(t *testing.T) {
	testCases := []string{
		"CREATE POLICY p ON t AS PERMISSIVE FOR ALL TO public USING (current_schema() = current_database())",
		"CREATE POLICY p ON t AS PERMISSIVE FOR ALL TO public USING (current_schema()::uuid = current_database()::uuid)",
	}

	for _, sql := range testCases {
		t.Run(sql, func(t *testing.T) {
			if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
				t.Fatalf("ParseDDL(%q) failed: %v", sql, err)
			}
		})
	}
}

func TestAlterTableRowLevelSecurity(t *testing.T) {
	testCases := []struct {
		sql    string
		action DDLAction
	}{
		{"ALTER TABLE t ENABLE ROW LEVEL SECURITY", EnableRowLevelSecurity},
		{"ALTER TABLE ONLY t ENABLE ROW LEVEL SECURITY", EnableRowLevelSecurity},
		{"ALTER TABLE public.t ENABLE ROW LEVEL SECURITY", EnableRowLevelSecurity},
		{`ALTER TABLE "public"."t" ENABLE ROW LEVEL SECURITY`, EnableRowLevelSecurity},
		{"ALTER TABLE t DISABLE ROW LEVEL SECURITY", DisableRowLevelSecurity},
		{"ALTER TABLE ONLY t DISABLE ROW LEVEL SECURITY", DisableRowLevelSecurity},
		{"ALTER TABLE t FORCE ROW LEVEL SECURITY", ForceRowLevelSecurity},
		{"ALTER TABLE ONLY t FORCE ROW LEVEL SECURITY", ForceRowLevelSecurity},
		{"ALTER TABLE t NO FORCE ROW LEVEL SECURITY", NoForceRowLevelSecurity},
		{"ALTER TABLE ONLY t NO FORCE ROW LEVEL SECURITY", NoForceRowLevelSecurity},
	}

	for _, tc := range testCases {
		t.Run(tc.sql, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("ParseDDL(%q) failed: %v", tc.sql, err)
			}
			ddl, ok := stmt.(*DDL)
			if !ok {
				t.Fatalf("ParseDDL(%q) returned %T, want *DDL", tc.sql, stmt)
			}
			if ddl.Action != tc.action {
				t.Errorf("ParseDDL(%q) action = %v, want %v", tc.sql, ddl.Action, tc.action)
			}
			if ddl.Table.Name.Name != "t" {
				t.Errorf("ParseDDL(%q) table = %q, want %q", tc.sql, ddl.Table.Name.Name, "t")
			}
		})
	}
}

func TestCreatePolicyOptionalClauses(t *testing.T) {
	// AS, FOR, and TO clauses are all optional in PostgreSQL
	testCases := []string{
		"CREATE POLICY p ON t",
		"CREATE POLICY p ON t USING (true)",
		"CREATE POLICY p ON t WITH CHECK (true)",
		"CREATE POLICY p ON t USING (true) WITH CHECK (true)",
		"CREATE POLICY p ON t AS RESTRICTIVE USING (true)",
		"CREATE POLICY p ON t FOR SELECT USING (true)",
		"CREATE POLICY p ON t TO public USING (true)",
		"CREATE POLICY p ON s.t USING (tenant_id::text = current_setting('app.tenant_id', true)::text)",
	}

	for _, sql := range testCases {
		t.Run(sql, func(t *testing.T) {
			stmt, err := ParseDDL(sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("ParseDDL(%q) failed: %v", sql, err)
			}
			ddl, ok := stmt.(*DDL)
			if !ok || ddl.Action != CreatePolicy {
				t.Fatalf("ParseDDL(%q) did not return a CREATE POLICY DDL: %#v", sql, stmt)
			}
		})
	}
}

func TestStringConcatOperator(t *testing.T) {
	t.Run("postgres mode emits || without substituting or", func(t *testing.T) {
		testCases := []struct {
			name string
			sql  string
			// checkShape, when set, asserts AST shape after round-trip text
			// checks. Used to lock down precedence/associativity beyond the
			// emitter, which is the layer the text checks above cover.
			checkShape func(t *testing.T, stmt Statement)
		}{
			{
				name: "DEFAULT with two string literals",
				sql:  "CREATE TABLE t (s varchar(64) NOT NULL DEFAULT ('a' || 'b'))",
			},
			{
				name: "DEFAULT with literal and function call",
				sql:  "CREATE TABLE t (public_id varchar(64) NOT NULL DEFAULT ('usr_' || nanoid()))",
			},
			{
				name: "column-level CHECK with concat and comparison",
				sql:  "CREATE TABLE t (s text CHECK (s || 'x' <> ''))",
				// Expected AST: ComparisonExpr{Left: ConcatExpr{s, 'x'}, ...}.
				// Column-level CHECK stores the expression on ColumnType.Check,
				// a separate grammar production from table-level TableSpec.Checks.
				checkShape: func(t *testing.T, stmt Statement) {
					t.Helper()
					ddl := stmt.(*DDL)
					expr := ddl.TableSpec.Columns[0].Type.Check.Where.Expr
					cmp, ok := expr.(*ComparisonExpr)
					if !ok {
						t.Fatalf("expected *ComparisonExpr at top, got %T", expr)
					}
					if _, ok := cmp.Left.(*ConcatExpr); !ok {
						t.Errorf("expected *ConcatExpr on ComparisonExpr.Left, got %T", cmp.Left)
					}
				},
			},
			{
				name: "chained concat is left-associative",
				sql:  "CREATE TABLE t (s text NOT NULL DEFAULT ('a' || 'b' || 'c'))",
				// Expected AST: ParenExpr(ConcatExpr{Left: ConcatExpr{'a','b'}, Right: 'c'}).
				// Left-leaning tree confirms %left CONCAT is applied.
				checkShape: func(t *testing.T, stmt Statement) {
					t.Helper()
					ddl := stmt.(*DDL)
					expr := ddl.TableSpec.Columns[0].Type.Default.Expression.Expr
					paren, ok := expr.(*ParenExpr)
					if !ok {
						t.Fatalf("expected outer *ParenExpr, got %T", expr)
					}
					outer, ok := paren.Expr.(*ConcatExpr)
					if !ok {
						t.Fatalf("expected *ConcatExpr inside parens, got %T", paren.Expr)
					}
					if _, ok := outer.Left.(*ConcatExpr); !ok {
						t.Errorf("expected left-associative shape ConcatExpr{ConcatExpr,X}, got %T on Left", outer.Left)
					}
				},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				stmt, err := ParseDDL(tc.sql, ParserModePostgres)
				if err != nil {
					t.Fatalf("ParseDDL(%q) failed: %v", tc.sql, err)
				}
				got := String(stmt)
				if !strings.Contains(got, "||") {
					t.Errorf("expected || in round-trip output, got:\n%s", got)
				}
				if strings.Contains(got, " or ") {
					t.Errorf("expected no ' or ' substitution for ||, got:\n%s", got)
				}
				if tc.checkShape != nil {
					tc.checkShape(t, stmt)
				}
			})
		}
	})

	t.Run("postgres mode: concat coexists with explicit OR", func(t *testing.T) {
		// Expected AST: OrExpr{Left: ComparisonExpr{Left: ConcatExpr{...}, ...},
		// Right: IsExpr{s, "is null"}}. The shape assertion locks down both
		// (a) || binds tighter than comparison, and (b) OR is at the outermost
		// boolean level — independent of how the emitter formats the text.
		sql := "CREATE TABLE t (s text, CHECK ('a' || 'b' = 'ab' OR s IS NULL))"
		stmt, err := ParseDDL(sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("ParseDDL failed: %v", err)
		}
		got := String(stmt)
		if !strings.Contains(got, "||") {
			t.Errorf("expected || in round-trip output, got:\n%s", got)
		}
		if !strings.Contains(got, " or ") {
			t.Errorf("expected explicit OR to round-trip as ' or ', got:\n%s", got)
		}

		ddl := stmt.(*DDL)
		expr := ddl.TableSpec.Checks[0].Where.Expr
		or, ok := expr.(*OrExpr)
		if !ok {
			t.Fatalf("expected *OrExpr at top, got %T", expr)
		}
		cmp, ok := or.Left.(*ComparisonExpr)
		if !ok {
			t.Fatalf("expected *ComparisonExpr on OR.Left, got %T", or.Left)
		}
		if _, ok := cmp.Left.(*ConcatExpr); !ok {
			t.Errorf("expected *ConcatExpr on ComparisonExpr.Left, got %T", cmp.Left)
		}
	})

	t.Run("mysql mode still treats || as OR", func(t *testing.T) {
		sql := "CREATE TABLE t (s varchar(64) DEFAULT ('a' || 'b'))"
		stmt, err := ParseDDL(sql, ParserModeMysql)
		if err != nil {
			t.Fatalf("ParseDDL failed: %v", err)
		}
		got := String(stmt)
		if !strings.Contains(got, " or ") {
			t.Errorf("expected MySQL mode to emit ' or ' for ||, got:\n%s", got)
		}
		if strings.Contains(got, "||") {
			t.Errorf("expected MySQL mode to not emit '||', got:\n%s", got)
		}
	})

	t.Run("|| binds tighter than comparison (precedence)", func(t *testing.T) {
		// Per PostgreSQL spec, || is "any other operator" tier: tighter than
		// comparison (=/<>/etc), looser than additive (+/-). So:
		//   'a' || 'b' = 'ab'   parses as ('a' || 'b') = 'ab'
		//   1 + 2 || 3          parses as (1 + 2) || 3
		// Asserting AST shape (not text round-trip) since PG would re-parse
		// the round-tripped text correctly even with the wrong AST.
		cases := []struct {
			name string
			sql  string
			// rootIsConcat=true means top-level expression is ConcatExpr.
			// rootIsConcat=false means top-level is ComparisonExpr with ConcatExpr on the Left.
			rootIsComparison bool
			rootIsConcat     bool
		}{
			{
				name:             "concat vs equal: equal is outer, concat is inner-left",
				sql:              `CREATE TABLE t (s text, CHECK ('a' || 'b' = 'ab'))`,
				rootIsComparison: true,
			},
			{
				name:             "concat vs not-equal: not-equal is outer, concat is inner-left",
				sql:              `CREATE TABLE t (s text, CHECK ('a' || 'b' <> 'ab'))`,
				rootIsComparison: true,
			},
			{
				name:         "concat vs additive: concat is outer, plus is inner-left",
				sql:          `CREATE TABLE t (s text, CHECK (1 + 2 || 3))`,
				rootIsConcat: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stmt, err := ParseDDL(tc.sql, ParserModePostgres)
				if err != nil {
					t.Fatalf("ParseDDL failed: %v", err)
				}
				ddl := stmt.(*DDL)
				expr := ddl.TableSpec.Checks[0].Where.Expr
				if tc.rootIsComparison {
					cmp, ok := expr.(*ComparisonExpr)
					if !ok {
						t.Fatalf("expected *ComparisonExpr at top, got %T (expr=%s)", expr, String(expr))
					}
					if _, ok := cmp.Left.(*ConcatExpr); !ok {
						t.Errorf("expected *ConcatExpr on Left of comparison, got %T (expr=%s)", cmp.Left, String(expr))
					}
				}
				if tc.rootIsConcat {
					concat, ok := expr.(*ConcatExpr)
					if !ok {
						t.Fatalf("expected *ConcatExpr at top, got %T (expr=%s)", expr, String(expr))
					}
					if _, ok := concat.Left.(*BinaryExpr); !ok {
						t.Errorf("expected *BinaryExpr on Left of concat, got %T (expr=%s)", concat.Left, String(expr))
					}
				}
			})
		}
	})

	t.Run("exclusion constraint with || operator preserves operator string", func(t *testing.T) {
		sql := "CREATE TABLE t (a text, CONSTRAINT ex EXCLUDE USING gist (a WITH ||))"
		stmt, err := ParseDDL(sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("ParseDDL failed: %v", err)
		}
		ddl, ok := stmt.(*DDL)
		if !ok {
			t.Fatalf("expected *DDL, got %T", stmt)
		}
		if len(ddl.TableSpec.Exclusions) != 1 {
			t.Fatalf("expected one exclusion, got %d", len(ddl.TableSpec.Exclusions))
		}
		ex := ddl.TableSpec.Exclusions[0]
		if len(ex.Exclusions) != 1 {
			t.Fatalf("expected one exclusion pair, got %d", len(ex.Exclusions))
		}
		if got := ex.Exclusions[0].Operator; got != "||" {
			t.Errorf("expected Operator %q, got %q", "||", got)
		}
	})
}

func TestCreateFunctionArgDefaultsAndModes(t *testing.T) {
	type expectedArg struct {
		Mode       string
		Name       string
		Type       string
		HasDefault bool
		Default    string
	}

	testCases := []struct {
		name string
		sql  string
		want []expectedArg
	}{
		{
			name: "DEFAULT integer literal",
			sql:  "CREATE FUNCTION f(size int DEFAULT 16) RETURNS text AS $$ SELECT '' $$ LANGUAGE sql",
			want: []expectedArg{
				{Name: "size", Type: "int", HasDefault: true, Default: "16"},
			},
		},
		{
			name: "DEFAULT string literal",
			sql:  "CREATE FUNCTION f(s text DEFAULT 'abc') RETURNS text AS $$ SELECT s $$ LANGUAGE sql",
			want: []expectedArg{
				{Name: "s", Type: "text", HasDefault: true, Default: "'abc'"},
			},
		},
		{
			name: "mixed required and default arg",
			sql:  "CREATE FUNCTION f(a int, b int DEFAULT 0) RETURNS int AS $$ SELECT a + b $$ LANGUAGE sql",
			want: []expectedArg{
				{Name: "a", Type: "int"},
				{Name: "b", Type: "int", HasDefault: true, Default: "0"},
			},
		},
		{
			name: "IN and OUT argument modes",
			sql:  "CREATE FUNCTION f(IN a int, OUT b int) RETURNS int AS $$ SELECT a $$ LANGUAGE sql",
			want: []expectedArg{
				{Mode: "IN", Name: "a", Type: "int"},
				{Mode: "OUT", Name: "b", Type: "int"},
			},
		},
		{
			name: "timezone-qualified argument types",
			sql:  "CREATE FUNCTION f(IN a timestamp with time zone, OUT b time with time zone) AS $$ BEGIN b := a::time with time zone; END $$ LANGUAGE plpgsql",
			want: []expectedArg{
				{Mode: "IN", Name: "a", Type: "timestamp with time zone"},
				{Mode: "OUT", Name: "b", Type: "time with time zone"},
			},
		},
		{
			name: "VARIADIC argument mode",
			sql:  "CREATE FUNCTION f(VARIADIC a int[]) RETURNS int AS $$ SELECT 0 $$ LANGUAGE sql",
			want: []expectedArg{
				{Mode: "VARIADIC", Name: "a", Type: "int[]"},
			},
		},
		{
			name: "equals-sign default form",
			sql:  "CREATE FUNCTION f(a int = 5) RETURNS int AS $$ SELECT a $$ LANGUAGE sql",
			want: []expectedArg{
				{Name: "a", Type: "int", HasDefault: true, Default: "5"},
			},
		},
		{
			name: "multi-arg CREATE OR REPLACE with DEFAULTs",
			sql: `CREATE OR REPLACE FUNCTION concat_strings(
    count int DEFAULT 1,
    sep text DEFAULT '-'
) RETURNS text AS $$
DECLARE
    result text := '';
BEGIN
    RETURN result;
END
$$ LANGUAGE plpgsql VOLATILE`,
			want: []expectedArg{
				{Name: "count", Type: "int", HasDefault: true, Default: "1"},
				{Name: "sep", Type: "text", HasDefault: true, Default: "'-'"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("ParseDDL failed: %v", err)
			}
			ddl, ok := stmt.(*DDL)
			if !ok {
				t.Fatalf("expected *DDL, got %T", stmt)
			}
			if ddl.Action != CreateFunction {
				t.Fatalf("expected CreateFunction action, got %v", ddl.Action)
			}
			if ddl.Function == nil {
				t.Fatalf("expected non-nil Function")
			}
			if got, want := len(ddl.Function.Args), len(tc.want); got != want {
				t.Fatalf("expected %d args, got %d", want, got)
			}
			for i, want := range tc.want {
				got := ddl.Function.Args[i]
				if got.Mode != want.Mode {
					t.Errorf("arg[%d] Mode: got %q, want %q", i, got.Mode, want.Mode)
				}
				if got.Name.Name != want.Name {
					t.Errorf("arg[%d] Name: got %q, want %q", i, got.Name.Name, want.Name)
				}
				if got.Type != want.Type {
					t.Errorf("arg[%d] Type: got %q, want %q", i, got.Type, want.Type)
				}
				if want.HasDefault {
					if got.Default == nil {
						t.Errorf("arg[%d] Default: got nil, want %q", i, want.Default)
					} else if s := String(got.Default); s != want.Default {
						t.Errorf("arg[%d] Default: got %q, want %q", i, s, want.Default)
					}
				} else if got.Default != nil {
					t.Errorf("arg[%d] Default: got %q, want nil", i, String(got.Default))
				}
			}
		})
	}
}

func TestCreateFunctionReturnType(t *testing.T) {
	testCases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "omitted with a single OUT parameter",
			sql:  "CREATE FUNCTION f(IN a int, OUT b int) AS $$ BEGIN b := a; END $$ LANGUAGE plpgsql",
			want: "",
		},
		{
			name: "omitted with multiple OUT parameters",
			sql:  "CREATE FUNCTION f(OUT b int, OUT c int) AS $$ BEGIN b := 1; c := 2; END $$ LANGUAGE plpgsql",
			want: "",
		},
		{
			name: "omitted with an INOUT parameter",
			sql:  "CREATE FUNCTION f(INOUT a int) AS $$ BEGIN a := a + 1; END $$ LANGUAGE plpgsql",
			want: "",
		},
		{
			name: "omitted in the LANGUAGE-before-AS format",
			sql:  "CREATE FUNCTION f(OUT b int) LANGUAGE plpgsql AS $$ BEGIN b := 1; END $$",
			want: "",
		},
		{
			name: "omitted in the options-before-AS format",
			sql:  "CREATE FUNCTION f(OUT b int) LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN b := 1; END $$",
			want: "",
		},
		{
			name: "omitted with a timezone-qualified OUT parameter",
			sql:  "CREATE FUNCTION f(OUT b timestamp with time zone) AS $$ BEGIN b := now(); END $$ LANGUAGE plpgsql",
			want: "",
		},
		{
			name: "SETOF alongside an OUT parameter",
			sql:  "CREATE FUNCTION f(OUT b int) RETURNS SETOF int AS $$ SELECT 1 $$ LANGUAGE sql",
			want: "SETOF int",
		},
		{
			name: "array",
			sql:  "CREATE FUNCTION f() RETURNS int[] AS $$ SELECT ARRAY[1] $$ LANGUAGE sql",
			want: "int[]",
		},
		{
			name: "SETOF array",
			sql:  "CREATE FUNCTION f() RETURNS SETOF int[] AS $$ SELECT ARRAY[1] $$ LANGUAGE sql",
			want: "SETOF int[]",
		},
		{
			name: "timezone-qualified array",
			sql:  "CREATE FUNCTION f() RETURNS timestamp with time zone[] AS $$ SELECT ARRAY[now()] $$ LANGUAGE sql",
			want: "timestamp with time zone[]",
		},
		{
			name: "present in the AS-before-LANGUAGE format",
			sql:  "CREATE FUNCTION f(a int) RETURNS int AS $$ SELECT a $$ LANGUAGE sql",
			want: "int",
		},
		{
			name: "present in the LANGUAGE-before-AS format",
			sql:  "CREATE FUNCTION f(a int) RETURNS int LANGUAGE sql AS $$ SELECT a $$",
			want: "int",
		},
		{
			name: "present in the options-before-AS format",
			sql:  "CREATE FUNCTION f(a int) RETURNS int LANGUAGE sql IMMUTABLE AS $$ SELECT a $$",
			want: "int",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("ParseDDL failed: %v", err)
			}
			ddl, ok := stmt.(*DDL)
			if !ok {
				t.Fatalf("expected *DDL, got %T", stmt)
			}
			if ddl.Function == nil {
				t.Fatalf("expected non-nil Function")
			}
			if got := ddl.Function.ReturnType; got != tc.want {
				t.Errorf("ReturnType: got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTableSpecRoundTripConstraints(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		mode ParserMode
		// wantContains lists case-sensitive substrings that must appear in
		// the first round-trip output. Required so that "Format silently
		// drops the construct" is not masked by the idempotency check
		// (which remains stable even when both sides emit nothing).
		wantContains []string
		// wantNotContains lists case-sensitive substrings that must NOT
		// appear. Required so that grammar-level "collapse" bugs (e.g.
		// 3-state DEFERRABLE flattened to 2-state, causing spurious
		// "not deferrable initially immediate" emission on simple
		// REFERENCES inputs) are caught — these too survive idempotency.
		wantNotContains []string
	}{
		{
			name:         "CHECK unnamed",
			sql:          "CREATE TABLE t (s text, CHECK (s > 0))",
			mode:         ParserModePostgres,
			wantContains: []string{"check ("},
		},
		{
			name:         "CHECK named",
			sql:          "CREATE TABLE t (s text, CONSTRAINT c CHECK (s > 0))",
			mode:         ParserModePostgres,
			wantContains: []string{"constraint c", "check ("},
		},
		{
			name:         "CHECK NO INHERIT",
			sql:          "CREATE TABLE t (s text, CONSTRAINT c CHECK (s > 0) NO INHERIT)",
			mode:         ParserModePostgres,
			wantContains: []string{"check (", "no inherit"},
		},
		{
			name:         "FK basic",
			sql:          "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id))",
			mode:         ParserModePostgres,
			wantContains: []string{"foreign key", "references u"},
		},
		{
			name:         "FK with ON DELETE CASCADE",
			sql:          "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) ON DELETE CASCADE)",
			mode:         ParserModePostgres,
			wantContains: []string{"foreign key", "on delete CASCADE"},
		},
		{
			name:         "FK DEFERRABLE INITIALLY DEFERRED",
			sql:          "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) DEFERRABLE INITIALLY DEFERRED)",
			mode:         ParserModePostgres,
			wantContains: []string{"deferrable", "initially deferred"},
		},
		{
			name:         "FK composite columns",
			sql:          "CREATE TABLE t (a int, b int, CONSTRAINT fk FOREIGN KEY (a, b) REFERENCES u (x, y))",
			mode:         ParserModePostgres,
			wantContains: []string{"foreign key (a, b)", "references u (x, y)"},
		},
		{
			name:         "FK NOT FOR REPLICATION (MSSQL)",
			sql:          "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) NOT FOR REPLICATION)",
			mode:         ParserModeMssql,
			wantContains: []string{"not for replication"},
		},
		{
			name:         "FK MATCH FULL",
			sql:          "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) MATCH FULL)",
			mode:         ParserModePostgres,
			wantContains: []string{"MATCH FULL"},
		},
		{
			name:         "FK MATCH SIMPLE with ON DELETE CASCADE",
			sql:          "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) MATCH SIMPLE ON DELETE CASCADE)",
			mode:         ParserModePostgres,
			wantContains: []string{"MATCH SIMPLE", "on delete CASCADE"},
		},
		{
			name:         "EXCLUDE without USING",
			sql:          "CREATE TABLE t (a text, CONSTRAINT ex EXCLUDE (a WITH =))",
			mode:         ParserModePostgres,
			wantContains: []string{"exclude (", "with ="},
		},
		{
			name:         "EXCLUDE USING gist with &&",
			sql:          "CREATE TABLE t (a text, CONSTRAINT ex EXCLUDE USING gist (a WITH &&))",
			mode:         ParserModePostgres,
			wantContains: []string{"exclude using gist", "with &&"},
		},
		{
			name:         "EXCLUDE with WHERE",
			sql:          "CREATE TABLE t (a int, CONSTRAINT ex EXCLUDE (a WITH =) WHERE (a > 0))",
			mode:         ParserModePostgres,
			wantContains: []string{"exclude (", "where ("},
		},
		{
			name:            "unnamed EXCLUDE without USING",
			sql:             "CREATE TABLE t (a text, EXCLUDE (a WITH =))",
			mode:            ParserModePostgres,
			wantContains:    []string{"exclude (", "with ="},
			wantNotContains: []string{"constraint"},
		},
		{
			name:            "unnamed EXCLUDE USING gist",
			sql:             "CREATE TABLE t (a text, EXCLUDE USING gist (a WITH &&))",
			mode:            ParserModePostgres,
			wantContains:    []string{"exclude using gist", "with &&"},
			wantNotContains: []string{"constraint"},
		},
		{
			name:         "unnamed EXCLUDE multi-element",
			sql:          "CREATE TABLE t (a int, b int, EXCLUDE USING gist (a WITH =, b WITH &&))",
			mode:         ParserModePostgres,
			wantContains: []string{"exclude using gist", "a with =", "b with &&"},
		},
		{
			name:         "unnamed EXCLUDE with WHERE",
			sql:          "CREATE TABLE t (a int, b bool, EXCLUDE USING gist (a WITH &&) WHERE (b))",
			mode:         ParserModePostgres,
			wantContains: []string{"exclude using gist", "where ("},
		},
		{
			name:         "inline REF no cols",
			sql:          "CREATE TABLE t (a int REFERENCES u)",
			mode:         ParserModePostgres,
			wantContains: []string{"references u"},
		},
		{
			name:            "inline REF single col",
			sql:             "CREATE TABLE t (a int REFERENCES u (id))",
			mode:            ParserModePostgres,
			wantContains:    []string{"references u (id)"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF composite cols",
			sql:             "CREATE TABLE t (a int, b int, c int REFERENCES u (x, y))",
			mode:            ParserModePostgres,
			wantContains:    []string{"references u (x, y)"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF MATCH FULL",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) MATCH FULL)",
			mode:            ParserModePostgres,
			wantContains:    []string{"references u (id)", "MATCH FULL"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF MATCH PARTIAL",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) MATCH PARTIAL)",
			mode:            ParserModePostgres,
			wantContains:    []string{"MATCH PARTIAL"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF MATCH SIMPLE",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) MATCH SIMPLE)",
			mode:            ParserModePostgres,
			wantContains:    []string{"MATCH SIMPLE"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF ON DELETE CASCADE",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) ON DELETE CASCADE)",
			mode:            ParserModePostgres,
			wantContains:    []string{"on delete CASCADE"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF ON DELETE SET NULL",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) ON DELETE SET NULL)",
			mode:            ParserModePostgres,
			wantContains:    []string{"on delete SET NULL"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF ON UPDATE RESTRICT",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) ON UPDATE RESTRICT)",
			mode:            ParserModePostgres,
			wantContains:    []string{"on update RESTRICT"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:            "inline REF ON DELETE + ON UPDATE",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) ON DELETE CASCADE ON UPDATE NO ACTION)",
			mode:            ParserModePostgres,
			wantContains:    []string{"on delete CASCADE", "on update NO ACTION"},
			wantNotContains: []string{"deferrable", "initially"},
		},
		{
			name:         "inline REF DEFERRABLE INITIALLY DEFERRED",
			sql:          "CREATE TABLE t (a int REFERENCES u (id) DEFERRABLE INITIALLY DEFERRED)",
			mode:         ParserModePostgres,
			wantContains: []string{"deferrable", "initially deferred"},
		},
		{
			name:            "inline REF NOT DEFERRABLE",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) NOT DEFERRABLE)",
			mode:            ParserModePostgres,
			wantContains:    []string{"not deferrable"},
			wantNotContains: []string{"initially"},
		},
		{
			name:            "inline REF INITIALLY IMMEDIATE",
			sql:             "CREATE TABLE t (a int REFERENCES u (id) INITIALLY IMMEDIATE)",
			mode:            ParserModePostgres,
			wantContains:    []string{"initially immediate"},
			wantNotContains: []string{"deferrable"},
		},
		{
			name:         "inline REF full combo",
			sql:          "CREATE TABLE t (a int REFERENCES u (id) MATCH FULL ON DELETE CASCADE ON UPDATE RESTRICT DEFERRABLE INITIALLY DEFERRED)",
			mode:         ParserModePostgres,
			wantContains: []string{"MATCH FULL", "on delete CASCADE", "on update RESTRICT", "deferrable", "initially deferred"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmt1, err := ParseDDL(tc.sql, tc.mode)
			if err != nil {
				t.Fatalf("first parse failed: %v", err)
			}
			text1 := String(stmt1)

			for _, frag := range tc.wantContains {
				if !strings.Contains(text1, frag) {
					t.Errorf("text1 missing required fragment %q\nfull text1: %s", frag, text1)
				}
			}
			for _, frag := range tc.wantNotContains {
				if strings.Contains(text1, frag) {
					t.Errorf("text1 contains forbidden fragment %q\nfull text1: %s", frag, text1)
				}
			}

			stmt2, err := ParseDDL(text1, tc.mode)
			if err != nil {
				t.Fatalf("re-parse failed for %q: %v", text1, err)
			}
			text2 := String(stmt2)

			if text1 != text2 {
				t.Errorf("round-trip not idempotent\nfirst:  %s\nsecond: %s", text1, text2)
			}
		})
	}
}

func TestExcludeWhereGrammar(t *testing.T) {
	t.Run("WHERE (predicate) yields non-ParenExpr AST", func(t *testing.T) {
		sql := "CREATE TABLE t (a int, CONSTRAINT ex EXCLUDE (a WITH =) WHERE (a > 0))"
		stmt, err := ParseDDL(sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		ex := stmt.(*DDL).TableSpec.Exclusions[0]
		if pe, ok := ex.Where.Expr.(*ParenExpr); ok {
			t.Errorf("Where.Expr should be the raw predicate, got *ParenExpr wrapping %T", pe.Expr)
		}
	})

	t.Run("WHERE without parens is rejected", func(t *testing.T) {
		sql := "CREATE TABLE t (a int, CONSTRAINT ex EXCLUDE (a WITH =) WHERE a > 0)"
		if _, err := ParseDDL(sql, ParserModePostgres); err == nil {
			t.Errorf("expected parse error for WHERE without parens, got nil")
		}
	})
}

func TestAlterTableAddUniqueOnOnly(t *testing.T) {
	sql := `ALTER TABLE ONLY public.t ADD CONSTRAINT c UNIQUE (a, b) DEFERRABLE INITIALLY DEFERRED`
	if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
		t.Fatalf("ALTER TABLE ONLY UNIQUE should parse: %v", err)
	}
}

func TestAlterTableAddExclusionGrammar(t *testing.T) {
	// ALTER TABLE [ONLY] ... ADD CONSTRAINT ... EXCLUDE is the form pg_dump emits.
	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "ADD CONSTRAINT EXCLUDE",
			sql:  "ALTER TABLE public.x ADD CONSTRAINT c EXCLUDE USING gist (a WITH &&)",
		},
		{
			name: "ADD CONSTRAINT EXCLUDE on ONLY",
			sql:  "ALTER TABLE ONLY public.x ADD CONSTRAINT c EXCLUDE USING gist (a WITH &&)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			ddl := stmt.(*DDL)
			if ddl.Action != AddExclusion {
				t.Errorf("Action = %v, want AddExclusion", ddl.Action)
			}
			if ddl.Table.Name.Name != "x" {
				t.Errorf("Table.Name = %q, want %q", ddl.Table.Name.Name, "x")
			}
			if ddl.Exclusion == nil {
				t.Fatal("Exclusion is nil")
			}
			if ddl.Exclusion.ConstraintName.Name != "c" {
				t.Errorf("ConstraintName = %q, want %q", ddl.Exclusion.ConstraintName.Name, "c")
			}
			if ddl.Exclusion.IndexType.Name != "gist" {
				t.Errorf("IndexType = %q, want %q", ddl.Exclusion.IndexType.Name, "gist")
			}
		})
	}
}

func TestInlineReferencesDeferrableGrammar(t *testing.T) {
	cases := []struct {
		name             string
		sql              string
		wantDeferrable   *BoolVal
		wantInitDeferred *BoolVal
	}{
		{
			name:             "no clause leaves both nil",
			sql:              "CREATE TABLE t (a int REFERENCES u (id))",
			wantDeferrable:   nil,
			wantInitDeferred: nil,
		},
		{
			name:             "NOT DEFERRABLE pins Deferrable only",
			sql:              "CREATE TABLE t (a int REFERENCES u (id) NOT DEFERRABLE)",
			wantDeferrable:   NewBoolVal(false),
			wantInitDeferred: nil,
		},
		{
			name:             "DEFERRABLE pins Deferrable only",
			sql:              "CREATE TABLE t (a int REFERENCES u (id) DEFERRABLE)",
			wantDeferrable:   NewBoolVal(true),
			wantInitDeferred: nil,
		},
		{
			name:             "INITIALLY IMMEDIATE pins InitDeferred only",
			sql:              "CREATE TABLE t (a int REFERENCES u (id) INITIALLY IMMEDIATE)",
			wantDeferrable:   nil,
			wantInitDeferred: NewBoolVal(false),
		},
		{
			name:             "INITIALLY DEFERRED pins InitDeferred only",
			sql:              "CREATE TABLE t (a int REFERENCES u (id) INITIALLY DEFERRED)",
			wantDeferrable:   nil,
			wantInitDeferred: NewBoolVal(true),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			col := stmt.(*DDL).TableSpec.Columns[0]
			gotD := col.Type.ReferenceDeferrable
			gotI := col.Type.ReferenceInitDeferred
			if !boolValPtrEqual(gotD, tc.wantDeferrable) {
				t.Errorf("ReferenceDeferrable: got %s, want %s", boolValPtrStr(gotD), boolValPtrStr(tc.wantDeferrable))
			}
			if !boolValPtrEqual(gotI, tc.wantInitDeferred) {
				t.Errorf("ReferenceInitDeferred: got %s, want %s", boolValPtrStr(gotI), boolValPtrStr(tc.wantInitDeferred))
			}
		})
	}
}

func boolValPtrEqual(a, b *BoolVal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func boolValPtrStr(v *BoolVal) string {
	if v == nil {
		return "nil"
	}
	if bool(*v) {
		return "*true"
	}
	return "*false"
}

func TestForeignKeyMatchGrammar(t *testing.T) {
	t.Run("MATCH FULL is captured into ForeignKeyDefinition.Match", func(t *testing.T) {
		sql := "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) MATCH FULL)"
		stmt, err := ParseDDL(sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		fk := stmt.(*DDL).TableSpec.ForeignKeys[0]
		if fk.Match.Name != "MATCH FULL" {
			t.Errorf("expected Match = %q, got %q", "MATCH FULL", fk.Match.Name)
		}
	})

	t.Run("MATCH SIMPLE combined with ON DELETE", func(t *testing.T) {
		sql := "CREATE TABLE t (a int, CONSTRAINT fk FOREIGN KEY (a) REFERENCES u (id) MATCH SIMPLE ON DELETE CASCADE)"
		stmt, err := ParseDDL(sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		fk := stmt.(*DDL).TableSpec.ForeignKeys[0]
		if fk.Match.Name != "MATCH SIMPLE" {
			t.Errorf("expected Match = %q, got %q", "MATCH SIMPLE", fk.Match.Name)
		}
		if fk.OnDelete.Name != "CASCADE" {
			t.Errorf("expected OnDelete = %q, got %q", "CASCADE", fk.OnDelete.Name)
		}
	})
}

func TestAnyAllOperandParens(t *testing.T) {
	// An ANY/ALL operand gets parentheses of its own unless it already carries them,
	// which is the case for both node types the parser can produce here. Without the
	// exemption these would come out double-wrapped as ANY ((...)).
	testCases := []struct {
		name     string
		sql      string
		expected string
	}{
		{
			name:     "array operand is not double-wrapped",
			sql:      "CREATE TABLE t (status text CHECK (status = ANY (ARRAY['active', 'pending'])))",
			expected: "status = ANY(ARRAY['active', 'pending'])",
		},
		{
			name:     "subquery operand is not double-wrapped",
			sql:      "CREATE VIEW v AS SELECT a FROM t WHERE a <> ALL (SELECT b FROM u)",
			expected: "a != ALL (select b from u)",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if got := String(stmt); !strings.Contains(got, tc.expected) {
				t.Errorf("String() = %q, want it to contain %q", got, tc.expected)
			}
		})
	}
}

func TestArrayElementColumnReference(t *testing.T) {
	// PostgreSQL lets ARRAY[...] elements be column references. String() drops the
	// quoting because Ident.Format ignores Ident.Quoted, so both cases render the
	// same here; preserving the quotes is the generator's job.
	testCases := []struct {
		name     string
		sql      string
		expected string
	}{
		{
			name:     "unquoted column reference",
			sql:      "CREATE TABLE t (status text, fallback text, CHECK (status = ANY (ARRAY[fallback, 'pending'])))",
			expected: "status = ANY(ARRAY[fallback, 'pending'])",
		},
		{
			name:     "quoted column reference",
			sql:      `CREATE TABLE t ("Status" text, "Fallback" text, CHECK ("Status" = ANY (ARRAY["Fallback", 'pending'])))`,
			expected: "Status = ANY(ARRAY[Fallback, 'pending'])",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if got := String(stmt); !strings.Contains(got, tc.expected) {
				t.Errorf("String() = %q, want it to contain %q", got, tc.expected)
			}
		})
	}
}

func TestFunctionCallForms(t *testing.T) {
	// LAG and LEAD without OVER are not standard SQL, but the parser accepts them.
	testCases := []struct {
		name     string
		expr     string
		expected string
	}{
		{name: "no arguments", expr: "f()", expected: "f()"},
		{name: "arguments", expr: "f(x)", expected: "f(x)"},
		{name: "distinct arguments", expr: "f(DISTINCT x)", expected: "f(distinct x)"},
		{name: "no arguments with over", expr: "f() OVER ()", expected: "f() over()"},
		{name: "arguments with over", expr: "f(x) OVER ()", expected: "f(x) over()"},
		{name: "arguments with partition by", expr: "f(x) OVER (PARTITION BY y)", expected: "f(x) over(partition by y)"},
		{name: "within group", expr: "f(x) WITHIN GROUP (ORDER BY y)", expected: "f(x) within group (order by y asc)"},
		{name: "lag without over", expr: "LAG(x)", expected: "lag(x)"},
		{name: "lag with over", expr: "LAG(x) OVER (ORDER BY y)", expected: "lag(x) over( order by y asc)"},
		{name: "lead without over", expr: "LEAD(x)", expected: "lead(x)"},
		{name: "schema-qualified", expr: "s.f(x)", expected: "s.f(x)"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL("CREATE VIEW v AS SELECT "+tc.expr+" FROM t", ParserModePostgres)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			want := "select " + tc.expected + " from t"
			if got := String(stmt); !strings.Contains(got, want) {
				t.Errorf("String() = %q, want it to contain %q", got, want)
			}
		})
	}
}

func TestParenthesizedSetOperationOperands(t *testing.T) {
	testCases := []struct {
		name         string
		sql          string
		setOperation string
		leftParen    bool
		rightParen   bool
		fromSubquery bool
	}{
		{
			name:         "left operand",
			sql:          "CREATE VIEW v AS (SELECT 1 AS id) UNION ALL SELECT 2 AS id",
			setOperation: UnionAllStr,
			leftParen:    true,
		},
		{
			name:         "both operands",
			sql:          "CREATE VIEW v AS (SELECT 1 AS id) UNION ALL (SELECT 2 AS id)",
			setOperation: UnionAllStr,
			leftParen:    true,
			rightParen:   true,
		},
		{
			name:         "right operand",
			sql:          "CREATE VIEW v AS SELECT 1 AS id UNION ALL (SELECT 2 AS id)",
			setOperation: UnionAllStr,
			rightParen:   true,
		},
		{
			name:         "left operand in FROM subquery",
			setOperation: UnionAllStr,
			leftParen:    true,
			fromSubquery: true,
			sql: `CREATE VIEW v AS
SELECT * FROM (
  (SELECT a.id, a.name FROM a JOIN x USING (id))
  UNION ALL
  SELECT b.id, b.name FROM b JOIN x USING (id)
) t`,
		},
		{
			name:         "UNION",
			sql:          "CREATE VIEW v AS (SELECT 1 AS id) UNION (SELECT 2 AS id)",
			setOperation: UnionStr,
			leftParen:    true,
			rightParen:   true,
		},
		{
			name:         "INTERSECT",
			sql:          "CREATE VIEW v AS (SELECT 1 AS id) INTERSECT (SELECT 2 AS id)",
			setOperation: IntersectStr,
			leftParen:    true,
			rightParen:   true,
		},
		{
			name:         "EXCEPT",
			sql:          "CREATE VIEW v AS (SELECT 1 AS id) EXCEPT (SELECT 2 AS id)",
			setOperation: ExceptStr,
			leftParen:    true,
			rightParen:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := ParseDDL(tc.sql, ParserModePostgres)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}

			definition := stmt.(*DDL).View.Definition
			if tc.fromSubquery {
				outer := definition.(*Select)
				aliased := outer.From[0].(*AliasedTableExpr)
				definition = aliased.Expr.(*Subquery).Select
			}
			union, ok := definition.(*Union)
			if !ok {
				t.Fatalf("definition = %T, want *Union", definition)
			}
			if union.Type != tc.setOperation {
				t.Errorf("union.Type = %q, want %q", union.Type, tc.setOperation)
			}
			_, leftParen := union.Left.(*ParenSelect)
			if leftParen != tc.leftParen {
				t.Errorf("union.Left parenthesized = %t, want %t", leftParen, tc.leftParen)
			}
			_, rightParen := union.Right.(*ParenSelect)
			if rightParen != tc.rightParen {
				t.Errorf("union.Right parenthesized = %t, want %t", rightParen, tc.rightParen)
			}
		})
	}
}

func TestParenthesizedSetOperationChain(t *testing.T) {
	stmt, err := ParseDDL(`CREATE VIEW v AS
(SELECT 1 AS id)
UNION ALL
(SELECT 2 AS id)
UNION ALL
(SELECT 3 AS id)`, ParserModePostgres)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}

	definition := stmt.(*DDL).View.Definition
	outer, ok := definition.(*Union)
	if !ok {
		t.Fatalf("definition = %T, want *Union", definition)
	}
	inner, ok := outer.Left.(*Union)
	if !ok {
		t.Errorf("outer.Left = %T, want *Union", outer.Left)
		return
	}
	if _, ok := inner.Left.(*ParenSelect); !ok {
		t.Errorf("inner.Left = %T, want *ParenSelect", inner.Left)
	}
	if _, ok := inner.Right.(*ParenSelect); !ok {
		t.Errorf("inner.Right = %T, want *ParenSelect", inner.Right)
	}
	if _, ok := outer.Right.(*ParenSelect); !ok {
		t.Errorf("outer.Right = %T, want *ParenSelect", outer.Right)
	}
}

func TestParenthesizedSetOperandPreservesClauses(t *testing.T) {
	stmt, err := ParseDDL(`CREATE VIEW v AS
(SELECT id FROM items ORDER BY id DESC LIMIT 1)
UNION ALL
SELECT id FROM items`, ParserModePostgres)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}

	definition := stmt.(*DDL).View.Definition
	union, ok := definition.(*Union)
	if !ok {
		t.Fatalf("definition = %T, want *Union", definition)
	}
	left, ok := union.Left.(*ParenSelect)
	if !ok {
		t.Fatalf("union.Left = %T, want *ParenSelect", union.Left)
	}
	inner, ok := left.Select.(*Select)
	if !ok {
		t.Fatalf("left.Select = %T, want *Select", left.Select)
	}
	if len(inner.OrderBy) != 1 {
		t.Errorf("len(inner.OrderBy) = %d, want 1", len(inner.OrderBy))
	}
	if inner.Limit == nil {
		t.Error("inner.Limit is nil")
	}
}

func TestParenthesizedComparisonAsComparisonOperand(t *testing.T) {
	// PostgreSQL renders an "if and only if" invariant between two columns in
	// this shape, and pg_get_constraintdef() returns it verbatim, so it comes
	// back through --export.
	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "both operands parenthesized",
			sql:  "CREATE TABLE t (a text, b int, CONSTRAINT c CHECK ((a = 'x'::text) = (b IS NOT NULL)))",
		},
		{
			name: "left operand parenthesized",
			sql:  "CREATE TABLE t (a text, flag bool, CONSTRAINT c CHECK ((a = 'x'::text) = flag))",
		},
		{
			name: "right operand parenthesized",
			sql:  "CREATE TABLE t (a text, flag bool, CONSTRAINT c CHECK (flag = (a = 'x'::text)))",
		},
		{
			name: "both operands parenthesized inequalities",
			sql:  "CREATE TABLE t (b int, CONSTRAINT c CHECK ((b > 1) = (b < 5)))",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseDDL(tc.sql, ParserModePostgres); err != nil {
				t.Fatalf("parse failed: %v", err)
			}
		})
	}

	t.Run("a parenthesized condition is still a ParenExpr", func(t *testing.T) {
		sql := "CREATE TABLE t (a text, CONSTRAINT c CHECK ((a = 'x'::text)))"
		stmt, err := ParseDDL(sql, ParserModePostgres)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		check := stmt.(*DDL).TableSpec.Checks[0]
		if _, ok := check.Where.Expr.(*ParenExpr); !ok {
			t.Errorf("expected *ParenExpr, got %T", check.Where.Expr)
		}
	})
}

// TestKeyKeywordAsColumnReference tests that `key`, an unreserved keyword in
// PostgreSQL, works as an unquoted column name in column *reference* positions
// (expressions and qualified names), not just in column declarations and index
// column lists. The MySQL cases pin both directions of the lexer split: KEY
// stays an index keyword there, and is still rejected as a bare identifier.
func TestKeyKeywordAsColumnReference(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		mode        ParserMode
		shouldParse bool
	}{
		// Column references reached through reserved_sql_id.
		{
			name:        "COMMENT ON COLUMN with table-qualified key",
			sql:         "COMMENT ON COLUMN t.key IS 'a key'",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "COMMENT ON COLUMN with schema-qualified key",
			sql:         "COMMENT ON COLUMN public.t.key IS 'a key'",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "qualified key in a view select list",
			sql:         "CREATE VIEW v AS SELECT t.key FROM t",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a REFERENCES column list",
			sql:         "CREATE TABLE t2 (id int REFERENCES t (key))",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a trigger UPDATE OF column list",
			sql:         "CREATE TRIGGER tr AFTER UPDATE OF key ON t FOR EACH ROW EXECUTE FUNCTION f()",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a column-level GRANT",
			sql:         "GRANT SELECT (key) ON t TO r",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "NEW.key in a trigger WHEN condition",
			sql:         "CREATE TRIGGER tr AFTER UPDATE ON t FOR EACH ROW WHEN (NEW.key IS NOT NULL) EXECUTE FUNCTION f()",
			mode:        ParserModePostgres,
			shouldParse: true,
		},

		// Column references reached through column_name.
		{
			name:        "bare key in a view select list",
			sql:         "CREATE VIEW v AS SELECT key FROM t",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a view WHERE clause",
			sql:         "CREATE VIEW v AS SELECT id FROM t WHERE key = 'a'",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a partial index predicate",
			sql:         "CREATE INDEX i ON t (key) WHERE key IS NOT NULL",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a CHECK constraint",
			sql:         "CREATE TABLE t (key int, CHECK (key > 0))",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in GROUP BY",
			sql:         "CREATE VIEW v AS SELECT key FROM t GROUP BY key",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in ORDER BY",
			sql:         "CREATE VIEW v AS SELECT key FROM t ORDER BY key",
			mode:        ParserModePostgres,
			shouldParse: true,
		},

		// Column declarations and index column lists, already accepted before
		// this change; kept to catch regressions.
		{
			name:        "key as a column declaration",
			sql:         "CREATE TABLE t (key text NOT NULL)",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key as an inline primary key column",
			sql:         "CREATE TABLE t (key text PRIMARY KEY)",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in an index column list",
			sql:         "CREATE INDEX i ON t (key)",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in a table-level UNIQUE constraint",
			sql:         "CREATE TABLE t (id int, key text, UNIQUE (key))",
			mode:        ParserModePostgres,
			shouldParse: true,
		},
		{
			name:        "key in an added UNIQUE constraint",
			sql:         "ALTER TABLE t ADD CONSTRAINT c UNIQUE (key)",
			mode:        ParserModePostgres,
			shouldParse: true,
		},

		// MySQL keeps KEY as an index keyword, so the Postgres-only lexer split
		// must not leak into MySQL mode.
		{
			name:        "MySQL inline KEY index",
			sql:         "CREATE TABLE t (id int, KEY idx_name (id))",
			mode:        ParserModeMysql,
			shouldParse: true,
		},
		{
			name:        "MySQL inline UNIQUE KEY index",
			sql:         "CREATE TABLE t (id int, UNIQUE KEY idx_name (id))",
			mode:        ParserModeMysql,
			shouldParse: true,
		},
		{
			name:        "MySQL bare key as a column reference",
			sql:         "CREATE VIEW v AS SELECT key FROM t",
			mode:        ParserModeMysql,
			shouldParse: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDDL(tc.sql, tc.mode)

			if tc.shouldParse && err != nil {
				t.Errorf("expected parse to succeed but got error: %v\nSQL: %s", err, tc.sql)
			} else if !tc.shouldParse && err == nil {
				t.Errorf("expected parse to fail but it succeeded\nSQL: %s", tc.sql)
			}
		})
	}
}

func TestColumnCollateAfterOtherConstraints(t *testing.T) {
	accepted := []struct {
		name        string
		mode        ParserMode
		sql         string
		collate     string
		notNull     bool
		defaultExpr string
		check       bool
	}{
		{"mysql after NOT NULL", ParserModeMysql, "CREATE TABLE t (c varchar(20) NOT NULL COLLATE utf8mb4_bin)", "utf8mb4_bin", true, "", false},
		{"mysql after DEFAULT", ParserModeMysql, "CREATE TABLE t (c varchar(20) DEFAULT '' COLLATE utf8mb4_bin)", "utf8mb4_bin", false, "''", false},
		{"postgres after NOT NULL", ParserModePostgres, `CREATE TABLE t (c text NOT NULL COLLATE "C")`, `"C"`, true, "", false},
		{"postgres after DEFAULT", ParserModePostgres, `CREATE TABLE t (c text DEFAULT '' COLLATE "C")`, `"C"`, false, "''", false},
		{"sqlite3 after NOT NULL", ParserModeSQLite3, "CREATE TABLE t (c text NOT NULL COLLATE NOCASE UNIQUE)", "NOCASE", true, "", false},
		{"sqlite3 after DEFAULT", ParserModeSQLite3, "CREATE TABLE t (c text DEFAULT '' COLLATE NOCASE NOT NULL)", "NOCASE", true, "''", false},
		{"sqlite3 after CHECK", ParserModeSQLite3, "CREATE TABLE t (c text CHECK (length(c) = 3) COLLATE RTRIM)", "RTRIM", false, "", true},
		{"mssql after the data type", ParserModeMssql, "CREATE TABLE t (c nvarchar(20) COLLATE Latin1_General_CI_AS NOT NULL)", "Latin1_General_CI_AS", true, "", false},
		{"mssql after sysname", ParserModeMssql, "CREATE TABLE t (c sysname COLLATE Latin1_General_CI_AS NOT NULL)", "Latin1_General_CI_AS", true, "", false},
		{"mssql after ntext", ParserModeMssql, "CREATE TABLE t (c ntext COLLATE Latin1_General_CI_AS)", "Latin1_General_CI_AS", false, "", false},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := ParseDDL(tc.sql, tc.mode)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			ct := tree.(*DDL).TableSpec.Columns[0].Type
			if ct.Collate != tc.collate {
				t.Errorf("Collate = %q, want %q", ct.Collate, tc.collate)
			}
			if notNull := ct.NotNull != nil && bool(*ct.NotNull); notNull != tc.notNull {
				t.Errorf("NotNull = %v, want %v", notNull, tc.notNull)
			}
			defaultExpr := ""
			if ct.Default != nil {
				defaultExpr = String(ct.Default.Expression.Expr)
			}
			if defaultExpr != tc.defaultExpr {
				t.Errorf("Default = %q, want %q", defaultExpr, tc.defaultExpr)
			}
			if (ct.Check != nil) != tc.check {
				t.Errorf("Check = %v, want present: %v", ct.Check, tc.check)
			}
		})
	}

	t.Run("mssql rejects it after a constraint", func(t *testing.T) {
		_, err := ParseDDL("CREATE TABLE t (c nvarchar(20) NOT NULL COLLATE Latin1_General_CI_AS)", ParserModeMssql)
		if err == nil || !strings.Contains(err.Error(), "COLLATE must come right after the data type") {
			t.Fatalf("expected the COLLATE position error, got %v", err)
		}
	})
}

func TestTypecastToTypeOfOtherSchemaNamedByKeyword(t *testing.T) {
	statement, err := ParseDDL("CREATE VIEW v AS SELECT x::extensions.vector(3) AS a, x::s.text AS b FROM t", ParserModePostgres)
	if err != nil {
		t.Fatal(err)
	}
	got := String(statement)
	for _, want := range []string{"::extensions.vector(3) as a", "::s.text as b"} {
		if !strings.Contains(got, want) {
			t.Fatalf("want substring %q, got %s", want, got)
		}
	}
	if _, err := ParseDDL("CREATE VIEW v AS SELECT x::s.varchar(3) FROM t", ParserModePostgres); err == nil {
		t.Fatal("want an error for a keyword the grammar renames")
	}
}

func TestEscapeStringRejectsNul(t *testing.T) {
	for _, sql := range []string{`SELECT E'a\0b'`, `SELECT E'a\x00b'`, `SELECT E'a\u0000b'`} {
		if _, err := ParseDDL("CREATE VIEW v AS "+sql, ParserModePostgres); err == nil {
			t.Errorf("want an error for %s", sql)
		}
	}
}

func TestTypecastToQualifiedTypeWithLength(t *testing.T) {
	statement, err := ParseDDL(`CREATE VIEW v AS SELECT x::extensions.halfvec(3) AS a, x::pg_catalog.varbit(5) AS b FROM t`, ParserModePostgres)
	if err != nil {
		t.Fatal(err)
	}
	got := String(statement)
	for _, want := range []string{"::extensions.halfvec(3) as a", "::bit varying(5) as b"} {
		if !strings.Contains(got, want) {
			t.Fatalf("want substring %q, got %s", want, got)
		}
	}
}

func TestCreateOrReplaceSkipsComments(t *testing.T) {
	for _, tc := range []struct{ sql, want string }{
		{"CREATE /* c */ OR REPLACE VIEW v AS SELECT 1", "CREATE /* c */ OR REPLACE VIEW v AS SELECT 1"},
		{"/* c */ CREATE VIEW v AS SELECT 1", "/* c */ CREATE OR REPLACE VIEW v AS SELECT 1"},
	} {
		sql, want := tc.sql, tc.want
		if got := CreateOrReplace(sql, ParserModePostgres); got != want {
			t.Errorf("CreateOrReplace(%q) = %q, want %q", sql, got, want)
		}
	}
}

func TestTypecastToBitKeepsLengthOnlyForTheKeyword(t *testing.T) {
	statement, err := ParseDDL(`CREATE VIEW v AS SELECT x::bit AS a, x::ext.bit AS b, x::pg_catalog.bit AS c, x::pg_catalog.bit(3) AS d, x::pg_catalog.char AS e FROM t`, ParserModePostgres)
	if err != nil {
		t.Fatal(err)
	}
	got := String(statement)
	for _, want := range []string{"::bit(1) as a", "::ext.bit as b", `::"bit" as c`, "::bit(3) as d", `::"char" as e`} {
		if !strings.Contains(got, want) {
			t.Errorf("want substring %q, got %s", want, got)
		}
	}
	if _, err := ParseDDL("CREATE VIEW v AS SELECT x::pg_catalog.char(1) FROM t", ParserModePostgres); err == nil {
		t.Error(`want an error for a length of "char"`)
	}
}

func TestReplaceViewName(t *testing.T) {
	for _, tc := range []struct{ sql, expected string }{
		{`CREATE VIEW v AS SELECT 1`, `CREATE VIEW "public"."v" AS SELECT 1`},
		{`create or replace view public."V" (a) as select 1`, `create or replace view "public"."v" (a) as select 1`},
		{`CREATE MATERIALIZED VIEW IF NOT EXISTS s.v WITH (fillfactor=70) AS SELECT 1 WITH NO DATA`, `CREATE MATERIALIZED VIEW IF NOT EXISTS "public"."v" WITH (fillfactor=70) AS SELECT 1 WITH NO DATA`},
		{"CREATE VIEW public.comment(列) AS SELECT 1", `CREATE VIEW "public"."v"(列) AS SELECT 1`},
		{`CREATE VIEW tablespace.tablespace AS SELECT 1`, `CREATE VIEW "public"."v" AS SELECT 1`},
		{`CREATE MATERIALIZED VIEW v TABLESPACE pg_default AS SELECT 1`, `CREATE MATERIALIZED VIEW "public"."v" TABLESPACE pg_default AS SELECT 1`},
		{`CREATE /* c */ VIEW /* c */ v/* c */AS SELECT 1`, `CREATE /* c */ VIEW "public"."v"/* c */AS SELECT 1`},
	} {
		sql, expected := tc.sql, tc.expected
		if got := ReplaceViewName(sql, ParserModePostgres, `"public"."v"`); got != expected {
			t.Errorf("ReplaceViewName(%q) = %q, want %q", sql, got, expected)
		}
	}
}

func TestMaterializedViewQuery(t *testing.T) {
	for _, tc := range []struct{ sql, expected string }{
		{`CREATE MATERIALIZED VIEW v AS SELECT 1 AS "with no data"`, `SELECT 1 AS "with no data"`},
		{`CREATE MATERIALIZED VIEW s."as" AS WITH a AS (SELECT 'x  y') SELECT * FROM a WITH NO DATA`, `WITH a AS (SELECT 'x  y') SELECT * FROM a`},
		{"CREATE /* AS */ MATERIALIZED VIEW IF NOT EXISTS v AS\n-- c\nSELECT 1 -- d\nWITH DATA", "-- c\nSELECT 1"},
	} {
		if got := MaterializedViewQuery(tc.sql, ParserModePostgres); got != tc.expected {
			t.Errorf("MaterializedViewQuery(%q) = %q, want %q", tc.sql, got, tc.expected)
		}
	}
}

func TestNameAt(t *testing.T) {
	const sql = `SELECT "B", 'b'::s.NewE`
	for _, tc := range []struct {
		at, name string
		literal  bool
		replaced string
	}{
		{`s.`, "newe", false, `SELECT "B", 'b'::s.x`},
		{`'b'`, "b", true, `SELECT "B", x::s.NewE`},
		{`"B"`, "B", false, `SELECT x, 'b'::s.NewE`},
	} {
		name, literal, index := NameAt(sql, ParserModePostgres, strings.Index(sql, tc.at))
		if name != tc.name || literal != tc.literal {
			t.Errorf("NameAt(%q) = %q, %v, want %q, %v", tc.at, name, literal, tc.name, tc.literal)
		}
		if got := ReplaceToken(sql, ParserModePostgres, index, "x"); got != tc.replaced {
			t.Errorf("ReplaceToken(%q) = %q, want %q", tc.at, got, tc.replaced)
		}
	}
}

func TestMaterializedViewQueryWithHashOperator(t *testing.T) {
	query := "SELECT j #>> '{a}', a # 1, j #- '{b}'\nFROM t"
	if got := MaterializedViewQuery("CREATE MATERIALIZED VIEW mv AS "+query+" WITH NO DATA", ParserModePostgres); got != query {
		t.Errorf("got %s, want %s", got, query)
	}
}

func TestReplaceQualifiers(t *testing.T) {
	sql := `SELECT "S".t.id, s.t.id, x.t, 's.t', s.t(1) FROM s . T, s.u, "S".t`
	expected := `SELECT "S".t.id, tmp.t.id, x.t, 'tmp.t', s.t(1) FROM tmp . T, s.u, "S".t`
	got := ReplaceQualifiers(sql, ParserModePostgres, "tmp", func(schema, name string) bool { return schema == "s" && name == "t" })
	if got != expected {
		t.Errorf("got %s, want %s", got, expected)
	}
}

func TestIsUsedAsAlias(t *testing.T) {
	for sql, expected := range map[string]bool{
		"SELECT s.t.id FROM s.t":       false,
		"SELECT s.t FROM s.t AS s":     true,
		"SELECT s.t FROM public.s":     true,
		"SELECT 's' FROM s.t":          false,
		`SELECT "S".t FROM s.t AS "S"`: false,
	} {
		if got := IsUsedAsAlias(sql, ParserModePostgres, "s"); got != expected {
			t.Errorf("%s: got %t", sql, got)
		}
	}
}

func TestStorageOptions(t *testing.T) {
	for sql, expected := range map[string][]string{
		"CREATE VIEW v AS SELECT security_barrier FROM t WHERE x = 'fillfactor'":                                    nil,
		"CREATE VIEW v (security_barrier) WITH (security_invoker) AS SELECT 1":                                      {"security_invoker"},
		"CREATE MATERIALIZED VIEW v WITH (toast.autovacuum_enabled = false, FillFactor = 50) AS SELECT 1":           {"toast.autovacuum_enabled", "fillfactor"},
		"CREATE VIEW v AS WITH fillfactor (tablespace) AS (SELECT 1) SELECT tablespace FROM fillfactor":             nil,
		"CREATE INDEX i ON tablespace USING btree (fillfactor) WITH (deduplicate_items = off) WHERE tablespace = 1": {"deduplicate_items"},
		"CREATE INDEX i ON t (lower(x)) INCLUDE (y) TABLESPACE fast":                                                {"tablespace"},
	} {
		if got := StorageOptions(sql, ParserModePostgres); !slices.Equal(got, expected) {
			t.Errorf("%s: got %q, want %q", sql, got, expected)
		}
	}
}

func TestWithIndexOption(t *testing.T) {
	for sql, expected := range map[string]string{
		"CREATE INDEX i ON t (x)":                                    "CREATE INDEX i ON t (x) WITH (o = '1')",
		"CREATE INDEX i ON t (lower(x)) -- c":                        "CREATE INDEX i ON t (lower(x)) WITH (o = '1') -- c",
		"CREATE INDEX i ON t (x) INCLUDE (y) WHERE x > 1":            "CREATE INDEX i ON t (x) INCLUDE (y) WITH (o = '1') WHERE x > 1",
		"CREATE INDEX i ON tablespace (x) TABLESPACE s WHERE x > 1":  "CREATE INDEX i ON tablespace (x) WITH (o = '1') TABLESPACE s WHERE x > 1",
		"CREATE INDEX i ON t (x) WITH (fillfactor = 50) WHERE x > 1": "CREATE INDEX i ON t (x) WITH (o = '1', fillfactor = 50) WHERE x > 1",
	} {
		if got := WithIndexOption(sql, "o = '1'", ParserModePostgres); got != expected {
			t.Errorf("got %s, want %s", got, expected)
		}
	}
}

func TestReplaceCurrentTime(t *testing.T) {
	sql := `SELECT now(), 'now'::timestamptz, 'Today 10:00'::timestamp, 'nowhere'`
	expected := `SELECT now(), '2001-01-01 01:01:01'::timestamptz, '2001-01-01 10:00'::timestamp, 'nowhere'`
	if got := ReplaceCurrentTime(sql, ParserModePostgres, "2001-01-01", "01:01:01"); got != expected {
		t.Errorf("got %s, want %s", got, expected)
	}
}

func TestStripCommentLines(t *testing.T) {
	for _, tc := range []struct {
		mode          ParserMode
		sql, expected string
	}{
		{ParserModePostgres, "-- it's; a\nSELECT 'a\n-- b' -- c\n--d\n;", "\nSELECT 'a\n-- b' -- c\n\n;"},
		{ParserModePostgres, "SELECT $$\n-- a;\n$$, E'\\'\n-- b', \"\n-- c\"\n-- d", "SELECT $$\n-- a;\n$$, E'\\'\n-- b', \"\n-- c\"\n"},
		{ParserModePostgres, "/* it's\n-- a;\n*/ SELECT 1\n-- b", "/* it's\n\n*/ SELECT 1\n"},
		{ParserModePostgres, "SELECT 'a\n-- b", "SELECT 'a\n"},
		{ParserModeMysql, "SELECT 'a\\'\n-- b', `c\n-- d`\n-- e", "SELECT 'a\\'\n-- b', `c\n-- d`\n"},
		{ParserModeMysql, "/*!50003 CREATE\n-- a;\nVIEW */ v\n-- b", "/*!50003 CREATE\n\nVIEW */ v\n"},
		{ParserModeMssql, "SELECT [it's], N'a\n-- b'\n-- c", "SELECT [it's], N'a\n-- b'\n"},
	} {
		if got := StripCommentLines(tc.sql, tc.mode); got != tc.expected {
			t.Errorf("StripCommentLines(%q) = %q, want %q", tc.sql, got, tc.expected)
		}
	}
}

func TestDifferInQuotes(t *testing.T) {
	for _, tc := range []struct {
		a, b     string
		expected bool
	}{
		{`SELECT "Id" FROM t`, `select "Id" from T`, false},
		{`SELECT "Id" FROM t`, `SELECT Id FROM t`, true},
		{`SELECT id AS Total FROM t`, `SELECT id AS "Total" FROM t`, true},
		{`SELECT "id" FROM t`, `SELECT ID FROM t`, false},
		{`SELECT "Id" FROM t`, `SELECT a FROM t`, false},
		{`SELECT 'Id' FROM t`, `SELECT id FROM t`, false},
		{`SELECT count(*) AS "Count" FROM t`, `SELECT count(*) FROM t`, false},
		{`SELECT "Date"::date AS d FROM t`, `SELECT id::text::date AS d FROM t`, false},
		{`SELECT "myFunc"(1)`, `SELECT myFunc(1)`, true},
		{`SELECT 'a'::"Tier"`, `SELECT 'a'::Tier`, true},
		{`SELECT "Group", count(*) FROM t GROUP BY "Group"`, `SELECT "Kind", count(*) FROM t GROUP BY "Kind"`, false},
		{`SELECT status = 'a'::"Status" FROM t`, `SELECT status = 'b' FROM t`, false},
		{`SELECT "Date"::date AS d FROM t`, `SELECT Date::date AS d FROM t`, true},
		{`SELECT x /*! AS x */ FROM t`, `SELECT x FROM t`, false},
	} {
		if got := DifferInQuotes(tc.a, tc.b, ParserModePostgres); got != tc.expected {
			t.Errorf("DifferInQuotes(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.expected)
		}
	}
}

func TestQuoteStringEscapes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"'a'\nb\\c\x00", `'''a''\nb\\c\0'`},
	} {
		if got := QuoteString(tc.in, true); got != tc.want {
			t.Errorf("QuoteString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEndsTransaction(t *testing.T) {
	for sql, expected := range map[string]bool{
		"INSERT INTO t VALUES ('a; commit')": false,
		"DO $$ BEGIN PERFORM 1; END $$":      false,
		"SELECT CASE WHEN a THEN 1 END":      false,
		"SELECT 1; /* c */ Commit; BEGIN":    true,
		"END":                                true,
		"CREATE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT 1; END":      false,
		"CREATE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT 1; END; END": true,
		"SAVEPOINT s; ROLLBACK WORK TO s; ROLLBACK TO SAVEPOINT s":        false,
		"PREPARE p AS SELECT 1":   false,
		"PREPARE TRANSACTION 'p'": true,
	} {
		if got := EndsTransaction(sql, ParserModePostgres); got != expected {
			t.Errorf("EndsTransaction(%q) = %v, want %v", sql, got, expected)
		}
	}
}

func TestWithoutConcurrently(t *testing.T) {
	for sql, expected := range map[string]string{
		"CREATE UNIQUE INDEX concurrently i ON t (a)": "CREATE UNIQUE INDEX i ON t (a)",
		`CREATE INDEX "concurrently" ON t (a)`:        `CREATE INDEX "concurrently" ON t (a)`,
	} {
		if got := WithoutConcurrently(sql, ParserModePostgres); got != expected {
			t.Errorf("WithoutConcurrently(%q) = %q, want %q", sql, got, expected)
		}
	}
}
