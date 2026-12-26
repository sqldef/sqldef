/*
Copyright 2017 Google Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

%{
package parser

import (
  "fmt"
  "strconv"
  "strings"
)

func setParseTree(yylex any, stmt Statement) {
  yylex.(*Tokenizer).ParseTree = stmt
}

// collationNamePart returns a part of a collation name. PostgreSQL keeps it as SQL, so that the
// generator can resolve it as the quote mode says. The other databases match collation names
// case-insensitively, so they keep them as written.
func collationNamePart(yylex any, name Ident) string {
  if yylex.(*Tokenizer).mode == ParserModePostgres && name.Quoted {
    return QuotePostgresIdent(name.Name)
  }
  return name.Name
}

// backslashEscapes tells whether a string literal takes MySQL's backslash escapes
func backslashEscapes(yylex any) bool {
  return yylex.(*Tokenizer).mode == ParserModeMysql
}

func newStrVal(yylex any, s string) *SQLVal {
  return &SQLVal{Type: StrVal, Val: s, BackslashEscapes: backslashEscapes(yylex)}
}

func newUnicodeStrVal(yylex any, s string) *SQLVal {
  return &SQLVal{Type: UnicodeStrVal, Val: s, BackslashEscapes: backslashEscapes(yylex)}
}

// castTypeName returns the type a cast names with an identifier. An alias of a built-in type is
// resolved to the name PostgreSQL writes, as the keyword spellings of the type are. A quoted name
// keeps its quotes unless it is a lowercase name that means the same unquoted: not one that needs
// quotes, nor a keyword such as char or bit that names another type or gives a length.
func castTypeName(yylex any, name Ident) string {
  if !name.Quoted {
    return PostgresTypeName(FoldASCII(name.Name))
  }
  if _, ok := postgresTypeAliases[name.Name]; ok {
    return PostgresTypeName(name.Name)
  }
  switch name.Name {
  case "varchar":
    return "character varying"
  case "text", "date", "interval", "numeric", "timestamp", "time", "uuid", "json", "jsonb", "bpchar":
    return name.Name
  }
  if !PostgresTypeNameNeedsQuotes(name.Name) && !IsKeyword(name.Name) {
    return name.Name
  }
  return collationNamePart(yylex, name)
}

// castTypeWithLength returns a cast type with a length or precision. Like the keyword spellings,
// it keeps the time zone of timestamptz(p) and timetz(p) after the precision.
func castTypeWithLength(name string, length *SQLVal) *ConvertType {
  switch name {
  case `"bit"`:
    // PostgreSQL writes the type "bit" with a length as bit(n)
    name = "bit"
  case "bpchar":
    // bpchar(n) is character(n), as the keyword spelling makes it
    name = "character"
  }
  if base, ok := strings.CutSuffix(name, " with time zone"); ok {
    return &ConvertType{Type: base, Length: length, TimeZone: " with time zone"}
  }
  return &ConvertType{Type: name, Length: length}
}

// qualifiedKeywordType returns the type a keyword names with a schema, such as pg_catalog.char.
// A built-in type is written as a keyword, and a type of pg_catalog is written without its schema.
func qualifiedKeywordType(yylex any, schema Ident, t *ConvertType) (*ConvertType, error) {
  if !IsPgCatalog(schema) {
    // A type of another schema, such as extensions.vector(3), is named by the keyword as written.
    // Keywords that the grammar renames or gives a length cannot be named so.
    name := strings.ToLower(t.Type)
    switch {
    case strings.Contains(name, " "), name == "char", name == "character", name == "varchar", name == "real", t.TimeZone != "":
      return nil, fmt.Errorf("type %s.%s is not supported", schema.Name, t.Type)
    }
    qualified := &ConvertType{Type: collationNamePart(yylex, schema) + "." + name, Length: t.Length, Scale: t.Scale}
    if t.ImplicitLength {
      qualified.Length = nil
    }
    return qualified, nil
  }
  switch {
  case strings.EqualFold(t.Type, "char"):
    // A qualified name is not a keyword, so pg_catalog.char is the type "char", which takes no length
    if !t.ImplicitLength {
      return nil, fmt.Errorf("type \"char\" takes no length")
    }
    return &ConvertType{Type: `"char"`}, nil
  case strings.EqualFold(t.Type, "bit") && t.ImplicitLength:
    // pg_catalog.bit is the type "bit", which has no length unless one is written, and which
    // PostgreSQL writes as bit(n) with one
    return &ConvertType{Type: `"bit"`}, nil
  }
  t.Type = PostgresTypeName(strings.ToLower(t.Type))
  return t, nil
}

// withImplicitLength gives a cast type the length of character and bit written as keywords
// without one, which a qualified name of the same type does not have
func withImplicitLength(t *ConvertType) *ConvertType {
  t.Length = NewIntVal("1")
  t.ImplicitLength = true
  return t
}

// arrayCastType returns the type of a cast written with [] after it
func arrayCastType(t *ConvertType, array BoolVal) *ConvertType {
  if !array {
    return t
  }
  arrayType := *t
  arrayType.Type += "[]"
  return &arrayType
}

// IsPgCatalog reports whether a schema name is pg_catalog, quoted or not
func IsPgCatalog(schema Ident) bool {
  if schema.Quoted {
    return schema.Name == "pg_catalog"
  }
  return strings.EqualFold(schema.Name, "pg_catalog")
}

func setAllowComments(yylex any, allow bool) {
  yylex.(*Tokenizer).AllowComments = allow
}

func setDDL(yylex any, ddl *DDL) {
  yylex.(*Tokenizer).partialDDL = ddl
}

// abortParse reports err and stops parsing; an action calls it as `return abortParse(...)`.
// Tokenizer.Error skips to the end of the statement, so an action that went on would make
// goyacc report its own "syntax error" there, overwriting err.
func abortParse(yylex yyLexer, err string) int {
  yylex.Error(err)
  return 1
}

// SQLite permits multiple REFERENCES on a column. Moving any of them to
// table constraints can reorder actions and change the result of a DELETE.
func startColumnReference(yylex any, col *ColumnType, table TableName) {
  if yylex.(*Tokenizer).mode == ParserModeSQLite3 && !col.References.Name.IsEmpty() {
    fk := &ForeignKeyDefinition{
      ReferenceName: col.References,
      ReferenceColumns: col.ReferenceNames,
      Match: col.ReferenceMatch,
      OnDelete: col.ReferenceOnDelete,
      OnUpdate: col.ReferenceOnUpdate,
      ConstraintOptions: &ConstraintOptions{
        Deferrable: col.ReferenceDeferrable != nil && bool(*col.ReferenceDeferrable),
        InitiallyDeferred: col.ReferenceInitDeferred != nil && bool(*col.ReferenceInitDeferred),
      },
    }
    col.PriorReferences = append(col.PriorReferences, fk)
    col.ReferenceNames = nil
    col.ReferenceMatch = Ident{}
    col.ReferenceOnDelete, col.ReferenceOnUpdate = Ident{}, Ident{}
    col.ReferenceDeferrable, col.ReferenceInitDeferred = nil, nil
  }
  col.References = table
}

func newInlineUnique(name Ident, opts ConstraintOptions) *IndexDefinition {
  return &IndexDefinition{
    Info: &IndexInfo{Type: "unique", Name: name, Unique: true},
    ConstraintOptions: &opts,
  }
}

// newSetColumnStatistics builds ALTER TABLE ... ALTER COLUMN ... SET STATISTICS, which only
// PostgreSQL has. STATISTICS arrives as an identifier instead of a keyword token, so that a
// table or a column can still be named statistics.
func newSetColumnStatistics(mode ParserMode, table TableName, column Ident, keyword Ident, target string) (*DDL, error) {
  if keyword.Quoted || !strings.EqualFold(keyword.Name, "statistics") {
    return nil, fmt.Errorf("syntax error around '%s'", keyword.Name)
  }
  if mode != ParserModePostgres {
    return nil, fmt.Errorf("ALTER COLUMN ... SET STATISTICS is supported only by PostgreSQL")
  }
  value, err := strconv.ParseInt(target, 10, 32)
  if err != nil {
    return nil, fmt.Errorf("invalid statistics target '%s'", target)
  }
  if value < -1 {
    return nil, fmt.Errorf("statistics target %d is too low", value)
  }
  return &DDL{
    Action: SetColumnStatistics,
    Table: table,
    ColumnStatistics: &ColumnStatistics{Column: column, Target: int(value)},
  }, nil
}

func newTableFunctionExpr(expr *FuncExpr, withOrdinality BoolVal, as Ident, columns Columns, lateral bool) (*AliasedTableExpr, error) {
  if as.IsEmpty() && columns != nil {
    return nil, fmt.Errorf("a column alias list requires a table alias")
  }
  return &AliasedTableExpr{Expr: expr, WithOrdinality: bool(withOrdinality), As: as, Columns: columns, Lateral: lateral}, nil
}

// canonicalStorageParamInteger formats an integer storage parameter the way pg_class.reloptions
// stores it (070 as 70). Values outside int32 are not integers to PostgreSQL and stay as written.
func canonicalStorageParamInteger(s string) string {
  n, err := strconv.ParseInt(s, 10, 32)
  if err != nil {
    return s
  }
  return strconv.FormatInt(n, 10)
}

%}

%union {
  empty                    struct{}
  statement                Statement
  statements               []Statement
  selStmt                  SelectStatement
  ddl                      *DDL
  ins                      *Insert
  byt                      byte
  str                      string
  ident                    Ident
  idents                   []Ident
  privilege                Privilege
  privileges               []Privilege
  strs                     []string
  selectExprs              SelectExprs
  selectExpr               SelectExpr
  columns                  Columns
  partitions               Partitions
  colName                  *ColName
  newQualifierColName      *NewQualifierColName
  tableExprs               TableExprs
  tableExpr                TableExpr
  joinCondition            JoinCondition
  tableName                TableName
  tableNames               TableNames
  objectName               ObjectName
  indexHints               []*IndexHint
  indexHint                *IndexHint
  expr                     Expr
  exprs                    Exprs
  boolVal                  BoolVal
  boolVals                 []BoolVal
  boolValPtr               *BoolVal
  colTuple                 ColTuple
  values                   Values
  valTuple                 ValTuple
  subquery                 *Subquery
  whens                    []*When
  when                     *When
  orderBy                  OrderBy
  order                    *Order
  limit                    *Limit
  updateExprs              UpdateExprs
  setExprs                 SetExprs
  updateExpr               *UpdateExpr
  setExpr                  *SetExpr
  convertType              *ConvertType
  aliasedTableName         *AliasedTableExpr
  funcExpr                 *FuncExpr
  TableSpec                *TableSpec
  columnType               ColumnType
  colKeyOpt                ColumnKeyOption
  optVal                   *SQLVal
  defaultExpression        DefaultExpression
  LengthScaleOption        LengthScaleOption
  columnDefinition         *ColumnDefinition
  checkDefinition          *CheckDefinition
  exclusionDefinition      *ExclusionDefinition
  exclusionPair            ExclusionPair
  exclusionPairs           []ExclusionPair
  indexDefinition          *IndexDefinition
  indexInfo                *IndexInfo
  indexOption              *IndexOption
  indexOptions             []*IndexOption
  indexPartition           *IndexPartition
  indexColumn              IndexColumn
  indexColumns             []IndexColumn
  indexColumnsOrExpression IndexColumnsOrExpression
  foreignKeyDefinition     *ForeignKeyDefinition
  partDefs                 []*PartitionDefinition
  partDef                  *PartitionDefinition
  partSpec                 *PartitionSpec
  showFilter               *ShowFilter
  sequence                 *Sequence
  blockStatement           []Statement
  localVariable            *LocalVariable
  localVariables           []*LocalVariable
  arrayConstructor         *ArrayConstructor
  withClause               *With
  commonTableExprs         []*CommonTableExpr
  commonTableExpr          *CommonTableExpr
  tableOptions             map[string]string
  overExpr                 *OverExpr
  partitionBy              PartitionBy
  partition                *Partition
  openJSONSchema           OpenJSONSchema
  openJSONSchemaItem       *OpenJSONSchemaItem
  handlerCondition         HandlerCondition
  handlerConditions        []HandlerCondition
  fkDeferOpts              struct {
    constraintOpts    *ConstraintOptions
    notForReplication bool
  }
  constraintOpts           ConstraintOptions
  domainConstraints        struct {
    defaultDef *DefaultDefinition
    notNull    bool
    collation  string
    checks     []*CheckDefinition
  }
  functionArg              FunctionArg
  functionArgs             []FunctionArg
  partitionBoundSpec       *PartitionBoundSpec
  tablePartition           *TablePartition
  triggerEvent             TriggerEvent
  triggerEvents            []TriggerEvent
  transitionTables         TriggerTransitionTables
  distinctClause           *DistinctClause
}

%token LEX_ERROR
%left <str> UNION INTERSECT EXCEPT
%token <str> SELECT INSERT UPDATE DELETE FROM WHERE GROUP HAVING ORDER LIMIT OFFSET FOR DECLARE TOP
%token <str> ALL ANY SOME DISTINCT AS EXISTS ASC DESC INTO DUPLICATE DEFAULT SRID SET LOCK KEYS
%token <str> ROWID PRAGMA
%token <str> VALUES LAST_INSERT_ID
%token <str> NEXT VALUE SHARE MODE
%token <str> SQL_NO_CACHE SQL_CACHE
%left <str> JOIN STRAIGHT_JOIN LEFT RIGHT INNER OUTER CROSS NATURAL USE FORCE
%left <str> ON USING
%token <empty> '(' ',' ')'
%token <ident> ID
%token <str> HEX STRING UNICODE_STRING INTEGRAL FLOAT HEXNUM VALUE_ARG LIST_ARG COMMENT COMMENT_KEYWORD BIT_LITERAL
%token <str> NULL TRUE FALSE COLUMNS_UPDATED
%token <str> OFF
%token <str> MAX

// Precedence dictated by databases. But the sqldef grammar is simplified.
// Some of these operators don't conflict in our situation. Nevertheless,
// it's better to have these listed in the correct order. Also, we don't
// support all operators yet.
// OUTPUT has lower precedence than logical operators (OR, AND, NOT) to ensure
// expressions like "NOT x OUTPUT" parse as "(NOT x) OUTPUT"
%left OUTPUT
%left <str> OR
%left <str> AND
%right <str> NOT '!'
/* ---------------- Dangling Else Resolution --------------------------------
 * The following definitions, `NO_ELSE` and `ELSE`, are ordered specifically
 * to resolve the "dangling else" ambiguity. `ELSE` MUST have a higher
 * precedence than `NO_ELSE`. Their relative order and separation from
 * other keywords are critical for correct parsing.                           */
%nonassoc NO_ELSE
/** DO NOT MERGE these definitions. Their separation and order are critical. **/
%left <str> BETWEEN CASE WHEN THEN END OVERLAPS
%left <str> ELSE
/* ---------------- End of Dangling Else Resolution ------------------------- */
/* ---------------- Optional Expression Resolution -----------------------------
 * EMPTY_EXPR is used to resolve shift/reduce conflicts in optional expression
 * contexts (expression_opt, exec_param_list_opt). It has lower precedence than
 * expression-starting keywords (UPDATE, REPLACE), causing the parser to prefer
 * shifting those keywords over reducing the empty production.                  */
%nonassoc EMPTY_EXPR
%left UPDATE REPLACE
/* ---------------- End of Optional Expression Resolution ---------------------- */
%left <str> '=' '<' '>' LE GE NE NULL_SAFE_EQUAL IS LIKE REGEXP IN
%left <str> POSIX_REGEX POSIX_REGEX_CI POSIX_NOT_REGEX POSIX_NOT_REGEX_CI
%left <str> PATTERN_LIKE PATTERN_ILIKE PATTERN_NOT_LIKE PATTERN_NOT_ILIKE
%left <str> '|'
%left <str> '&'
%left <str> SHIFT_LEFT SHIFT_RIGHT
// PostgreSQL || (string concatenation) binds tighter than comparison and looser
// than additive, matching PostgreSQL's "any other operator" precedence tier.
// The rule is declared at the value_expression level (not the expression level)
// so that comparison operators — which are defined in condition rules over
// value_expression — naturally take || as a sub-expression. Only the PG-mode
// lexer emits CONCAT; other modes keep lexing || as OR.
%left <str> CONCAT
%left <str> '+' '-'
%left <str> CUSTOM_OP
%left <str> '*' '/' DIV '%' MOD
%left <str> '^'
%left <str> AT
%right <str> '~' UNARY
/* ---------------- Optional COLLATE Resolution ---------------------------------
 * LOWER_THAN_COLLATE is used to resolve shift/reduce conflicts in optional
 * collation contexts (collate_opt). It has lower precedence than COLLATE,
 * causing the parser to prefer shifting COLLATE over reducing the empty
 * production in collate_opt.                                                    */
%nonassoc LOWER_THAN_COLLATE
/* ---------------- End of Optional COLLATE Resolution ------------------------- */
%left <str> COLLATE
%right <str> BINARY UNDERSCORE_BINARY
%right <str> INTERVAL
/* ---------------- Optional Timezone Resolution --------------------------------
 * LOWER_THAN_WITH is used to resolve shift/reduce conflicts in optional timezone
 * contexts (time_zone_opt). It has lower precedence than WITH/WITHOUT, causing
 * the parser to prefer shifting WITH/WITHOUT over reducing the empty production
 * in time_zone_opt.                                                              */
%nonassoc LOWER_THAN_WITH
%left <str> WITH WITHOUT STRICT
/* ---------------- End of Optional Timezone Resolution ------------------------ */
/* ---------------- PostgreSQL WITH (...) Resolution ---------------------------
 * After "CREATE TABLE t (...)", WITH could also start a table_opt_name.
 * HIGHER_THAN_WITH on the empty table_partition_by_opt makes the parser reduce it and
 * read WITH as the PostgreSQL storage parameter clause instead.                    */
%nonassoc HIGHER_THAN_WITH
/* ---------------- End of PostgreSQL Table Suffix Resolution ------------------ */
/* ---------------- Optional IF NOT EXISTS Resolution ---------------------------
 * LOWER_THAN_IF is used to resolve shift/reduce conflicts in optional
 * if_not_exists_opt contexts. It has lower precedence than IF, causing the
 * parser to prefer shifting IF (for IF NOT EXISTS) over reducing the empty
 * production in if_not_exists_opt.                                               */
%nonassoc LOWER_THAN_IF
%left <str> IF
/* ---------------- End of Optional IF NOT EXISTS Resolution ------------------- */
%nonassoc <str> '.'

/* ---------------- Parenthesis Resolution --------------------------------------
 * These declarations resolve shift/reduce conflicts involving ')'.
 * LOWER_THAN_RPAREN has lower precedence than ')', causing the parser to prefer
 * shifting ')' over reducing productions marked with %prec LOWER_THAN_RPAREN.
 * This resolves conflicts in:
 * - value: INTEGRAL (vs length_opt: '(' INTEGRAL ')')
 * - expression: condition (vs row_tuple: '(' expression_list ')')
 * - select_expression_list reduction (vs function call completion)            */
%nonassoc LOWER_THAN_RPAREN
%left ')'
/* ---------------- End of Parenthesis Resolution ------------------------------ */

/* ---------------- PARTITION BY Resolution -------------------------------------
 * Resolves shift/reduce conflict when PARTITION appears in table options context.
 * When parsing "CREATE TABLE t (...) PARTITION BY ...", after seeing PARTITION,
 * the parser must choose between:
 * - Shift BY to continue parsing PARTITION BY clause
 * - Reduce PARTITION as non_reserved_keyword (for table_opt_name)
 * We prefer shifting BY, so LOWER_THAN_BY has lower precedence than BY.          */
%nonassoc LOWER_THAN_BY
%left <str> BY
/* ---------------- End of PARTITION BY Resolution ------------------------------ */

// There is no need to define precedence for the JSON
// operators because the syntax is restricted enough that
// they don't cause conflicts.
%token <empty> JSON_EXTRACT_OP JSON_UNQUOTE_EXTRACT_OP

// DDL Tokens
%token <str> CREATE ALTER DROP RENAME ANALYZE ADD GRANT REVOKE OPTION PRIVILEGES
%token <str> SCHEMA TABLE INDEX MATERIALIZED VIEW TO IGNORE PRIMARY COLUMN CONSTRAINT REFERENCES SPATIAL FULLTEXT FOREIGN KEY_BLOCK_SIZE POLICY WHILE EXTENSION EXCLUDE DOMAIN
%right <str> UNIQUE KEY PG_KEY PG_COMMENT
%token <str> SHOW DESCRIBE EXPLAIN DATE DATA ESCAPE REPAIR OPTIMIZE TRUNCATE EXEC EXECUTE ENGINE
%token <str> MAXVALUE PARTITION PARTITIONS REORGANIZE LESS THAN PROCEDURE TRIGGER TYPE RETURN RETURNS FUNCTION RANGE LIST HASH LINEAR COLUMNS
%token <str> STATUS VARIABLES
%token <str> RESTRICT CASCADE NO ACTION
%token <str> PERMISSIVE RESTRICTIVE PUBLIC CURRENT_USER SESSION_USER
%token <str> PAD_INDEX FILLFACTOR IGNORE_DUP_KEY STATISTICS_NORECOMPUTE STATISTICS_INCREMENTAL ALLOW_ROW_LOCKS ALLOW_PAGE_LOCKS DISTANCE M EUCLIDEAN COSINE
%token <str> BEFORE AFTER EACH ROW STATEMENT SCROLL CURSOR OPEN CLOSE FETCH PRIOR FIRST LAST DEALLOCATE INSTEAD OF OUTPUT INPUT
%token <str> HANDLER CONTINUE EXIT SQLEXCEPTION SQLWARNING SQLSTATE FOUND
%token <str> DEFERRABLE INITIALLY IMMEDIATE DEFERRED
%token <str> PERIOD
%token <str> CONCURRENTLY ASYNC
%token <str> NULLS
%token <str> SQL SECURITY
%token <str> RECURSIVE
%token <str> IMMUTABLE STABLE VOLATILE SETOF
%token <str> LEAKPROOF CALLED COST ROWS
%token <str> PARALLEL SAFE UNSAFE RESTRICTED

// Transaction Tokens
%token <str> BEGIN START TRANSACTION COMMIT ROLLBACK

// Type Tokens
%token <str> BIT TINYINT SMALLINT SMALLSERIAL MEDIUMINT INT INTEGER SERIAL BIGINT BIGSERIAL INTNUM
%token <str> REAL DOUBLE PRECISION FLOAT_TYPE DECIMAL NUMERIC SMALLMONEY MONEY
%token <str> TIME TIMESTAMP DATETIME YEAR DATETIMEOFFSET DATETIME2 SMALLDATETIME
%token <str> CHAR VARCHAR VARYING BOOL CHARACTER VARBINARY NCHAR NVARCHAR NTEXT UUID UNIQUEIDENTIFIER
%token <str> TEXT TINYTEXT MEDIUMTEXT LONGTEXT CITEXT
%token <str> TSTZRANGE TSRANGE INT4RANGE INT8RANGE NUMRANGE DATERANGE
%token <str> BLOB TINYBLOB MEDIUMBLOB LONGBLOB JSON JSONB ENUM
%token <str> GEOMETRY POINT LINESTRING POLYGON GEOMETRYCOLLECTION MULTIPOINT MULTILINESTRING MULTIPOLYGON
%token <str> VECTOR
%token <str> VARIADIC ARRAY OUT INOUT
%token <str> NOW GETDATE
%token <str> BPCHAR

// Type Modifiers
%token <str> NULLX AUTO_INCREMENT AUTO_RANDOM APPROXNUM SIGNED UNSIGNED ZEROFILL ZONE AUTOINCREMENT

// Supported SHOW tokens
%token <str> DATABASES TABLES VSCHEMA_TABLES EXTENDED FULL PROCESSLIST

// SET tokens
%token <str> NAMES CHARSET GLOBAL SESSION ISOLATION LEVEL READ WRITE ONLY REPEATABLE COMMITTED UNCOMMITTED SERIALIZABLE NEW

// SET option tokens
%token <str> CONCAT_NULL_YIELDS_NULL CURSOR_CLOSE_ON_COMMIT QUOTED_IDENTIFIER ARITHABORT FMTONLY NOCOUNT NOEXEC
%token <str> NUMERIC_ROUNDABORT ANSI_DEFAULTS ANSI_NULL_DFLT_OFF ANSI_NULL_DFLT_ON ANSI_NULLS ANSI_PADDING ANSI_WARNINGS
%token <str> FORCEPLAN SHOWPLAN_ALL SHOWPLAN_TEXT SHOWPLAN_XML IMPLICIT_TRANSACTIONS REMOTE_PROC_TRANSACTIONS XACT_ABORT

// Functions
%token <str> CURRENT_TIMESTAMP DATABASE CURRENT_DATE
%token <str> CURRENT_TIME LOCALTIME LOCALTIMESTAMP
%token <str> UTC_DATE UTC_TIME UTC_TIMESTAMP
%token <str> REPLACE
%token <str> CONVERT CAST TRY_CAST
%token <str> SUBSTR SUBSTRING EXTRACT TRIM
%token <str> GROUP_CONCAT SEPARATOR WITHIN
%token <str> INHERIT
%token <str> LEAD LAG GETUTCDATE NEWID SYSUTCDATETIME NEWSEQUENTIALID OPENJSON STRING_SPLIT

// Match
%token <str> MATCH AGAINST BOOLEAN LANGUAGE PARSER QUERY EXPANSION PARTIAL SIMPLE

// Context-aware WITH tokens
%token <str> WITH_DATA_OPTION WITH_ORDINALITY
%token <str> APPLY LATERAL

// MySQL reserved words that are unused by this grammar will map to this token.
%token <str> UNUSED

// MySQL PostgreSQL GENERATED ALWAYS AS
%token <str> VIRTUAL STORED
// PostgreSQL GENERATED AS IDENTITY
%token <str> GENERATED ALWAYS IDENTITY
// sequence
%token <str> SEQUENCE INCREMENT MINVALUE CACHE CYCLE OWNED OWNER NONE

// SQL Server PRIMARY KEY CLUSTERED
%token <str> CLUSTERED NONCLUSTERED
// SQL Server NOT FOR REPLICATION
%token <str> REPLICATION
// SQL SERVER COLUMNSTORE
%token <str> COLUMNSTORE
// index
%token <str> INCLUDE

// table hint
%token <str> HOLDLOCK NOLOCK NOWAIT PAGLOCK ROWLOCK TABLOCK UPDLOCK READUNCOMMITTED

// SQL SECURITY
%token <str> DEFINER INVOKER

// MySQL EVENT tokens
%token <str> EVENT SCHEDULE EVERY COMPLETION PRESERVE ENABLE DISABLE REPLICA SLAVE STARTS ENDS DO

%type <statement> statement
%type <selStmt> select_statement select_statement_no_with select_statement_core base_select parenthesized_select union_rhs
%type <withClause> with_clause
%type <commonTableExprs> common_table_expr_list
%type <commonTableExpr> common_table_expr
%type <statement> insert_statement update_statement delete_statement set_statement declare_statement cursor_statement while_statement exec_statement return_statement use_statement pragma_statement
%type <statement> if_statement matched_if_statement unmatched_if_statement trigger_statement_not_if
%type <blockStatement> simple_if_body
%type <statement> create_statement alter_statement drop_statement comment_statement
%type <statement> set_option_statement set_bool_option_statement
%type <ddl> create_table_prefix
%type <strs> comment_opt comment_list
%type <str> union_op insert_or_replace exec_keyword
%type <distinctClause> distinct_opt
%type <str> group_concat_distinct_opt straight_join_opt cache_opt match_option separator_opt
%type <expr> like_escape_opt
%type <selectExprs> select_expression_list select_expression_list_opt
%type <selectExpr> select_expression
%type <expr> expression
%type <tableExprs> from_opt table_references
%type <tableExpr> table_reference table_factor join_table
%type <joinCondition> join_condition join_condition_opt on_expression_opt
%type <tableNames> table_name_list
%type <str> inner_join outer_join straight_join natural_join
%type <tableName> table_name into_table_name
%type <objectName> object_name
%type <aliasedTableName> aliased_table_name
%type <indexHints> index_hint_list
%type <indexHint> index_hint
%type <str> index_hint_for_opt
%type <idents> index_hint_name_list_opt index_hint_name_list
%type <ident> index_hint_name
%type <expr> where_expression_opt exclude_where_opt
%type <expr> condition
%type <boolVal> boolean_value
%type <str> int_value statistics_target
%type <str> compare extract_field interval_unit
%type <ins> insert_data
%type <expr> value value_expression typed_literal
%type <expr> function_call_keyword function_call_nonkeyword function_call_generic function_call_conflict
%type <str> is_suffix
%type <colTuple> col_tuple
%type <exprs> expression_list exec_param_list_opt
%type <values> tuple_list
%type <valTuple> row_tuple tuple_or_empty
%type <expr> tuple_expression
%type <subquery> subquery
%type <funcExpr> table_function
%type <columns> table_column_list_opt
%type <boolVal> with_ordinality_opt
%type <colName> column_name
%type <whens> when_expression_list
%type <when> when_expression
%type <expr> expression_opt else_expression_opt
%type <exprs> group_by_opt
%type <expr> having_opt
%type <expr> top_opt
%type <orderBy> order_by_opt order_list
%type <order> order
%type <str> asc_desc_opt nulls_ordering_opt
%type <boolVal> nulls_not_distinct_opt
%type <limit> limit_opt
%type <str> lock_opt
%type <columns> ins_column_list column_list
%type <ident> ins_column
%type <columns> include_columns_opt
%type <partitions> opt_partition_clause partition_list
%type <updateExprs> on_dup_opt
%type <updateExprs> update_list
%type <setExprs> set_list transaction_chars
%type <str> charset_or_character_set
%type <updateExpr> update_expression
%type <setExpr> set_expression transaction_char isolation_level
%type <str> ignore_opt default_opt
%type <empty> if_not_exists_opt
%type <expr> when_expression_opt
%type <str> reserved_keyword non_reserved_keyword col_name_keyword type_func_name_keyword key_kw
%type <str> trim_direction
%type <ident> sql_id reserved_sql_id extension_name, col_alias col_label as_ci_opt
%type <boolVal> unique_opt
%type <expr> charset_value
%type <ident> table_id reserved_table_id as_opt_id
%type <empty> as_opt
%type <openJSONSchema> openjson_with_opt openjson_schema_list
%type <openJSONSchemaItem> openjson_schema_item
%type <str> charset
%type <str> set_session_or_global
%type <convertType> convert_type simple_convert_type named_convert_type keyword_convert_type
%type <columnType> column_type
%type <str> type_modifier_list type_modifier spatial_keyword
%type <columnType> bool_type numeric_type time_type char_type spatial_type
%type <str> int_type_keyword float_type_keyword decimal_type_keyword money_type_keyword numeric_bool_literal_type
%type <columnType> int_type_spec float_type_spec decimal_type_spec money_type_spec double_type_spec
%type <str> precision_opt varying_opt
%type <optVal> length_opt max_length_opt current_timestamp
%type <str> charset_opt collate_opt type_collate_opt collation_name collation_name_qualified_opt
%type <boolVal> unsigned_opt zero_fill_opt array_opt cast_array_opt time_zone_opt
%type <empty> array_brackets
%type <LengthScaleOption> float_length_opt decimal_length_opt
%type <strs> enum_values
%type <columnDefinition> column_definition
%type <columnType> column_definition_type
%type <indexDefinition> index_definition primary_key_definition unique_definition
%type <checkDefinition> check_definition
%type <exclusionDefinition> exclude_definition
%type <exclusionPairs> exclude_element_list
%type <exclusionPair> exclude_element
%type <foreignKeyDefinition> foreign_key_definition foreign_key_without_options
%type <ident> reference_option match_type_opt
%type <ident> sql_id_opt grantee
%type <idents> sql_id_list grantee_list
%type <privilege> privilege
%type <privileges> privilege_list
%type <str> index_or_key
%type <str> equal_opt
%type <TableSpec> table_spec table_column_list
%type <str> table_opt_name table_opt_value sqlite3_table_opt
%type <tableOptions> table_option_list table_storage_param_list table_storage_param table_storage_param_opt
%type <str> table_storage_param_name table_storage_param_value
%type <indexInfo> index_info
%type <indexColumn> index_column
%type <str> operator_class
%type <indexColumnsOrExpression> index_column_list_or_expression
%type <indexColumns> index_column_list
%type <indexPartition> index_partition_opt
%type <indexOptions> index_option_opt
%type <indexOption> index_option
%type <indexOptions> index_option_list mssql_index_option_list
%type <str> policy_as_opt policy_for_opt
%type <idents> policy_to_opt
%type <convertType> character_cast_opt
%type <expr> using_opt with_check_opt
%left <str> TYPECAST CHECK
%type <str> or_replace_opt
%type <boolVal> no_inherit_opt
%type <str> identity_behavior
%type <sequence> sequence_opt
%type <boolVal> clustered_opt not_for_replication_opt
%type <defaultExpression> default_definition
%type <expr> default_value_expression current_user_default
%type <optVal> srid_definition srid_val
%type <optVal> on_off
%type <optVal> index_distance_option_value
%type <optVal> vector_option_value
%type <str> trigger_time fetch_opt
%type <triggerEvent> trigger_event
%type <triggerEvents> trigger_event_list
%type <blockStatement> trigger_statements statement_block
%type <statement> trigger_statement
%type <localVariable> local_variable
%type <localVariables> declare_variable_list
%type <boolVal> scroll_opt
%type <str> handler_action
%type <handlerCondition> handler_condition
%type <handlerConditions> handler_condition_list
%type <statement> handler_statement
%type <strs> table_hint_list table_hint_opt
%type <str> table_hint
%type <newQualifierColName> new_qualifier_column_name
%type <boolValPtr> deferrable_opt initially_deferred_opt deferrable_clause initially_clause
%type <boolVal> variadic_opt
%type <str> with_data_opt
%type <constraintOpts> deferrable_option
%type <constraintOpts> trigger_deferrable_opt
%type <transitionTables> trigger_referencing
%type <str> trigger_for_each_opt trigger_exec_keyword
%type <empty> trigger_old_kw trigger_referencing_kw
%type <fkDeferOpts> fk_defer_opts
%type <domainConstraints> domain_constraints_opt domain_constraint
%type <functionArgs> function_args_opt function_args
%type <functionArg> function_arg
%type <str> function_arg_mode_opt
%type <expr> function_arg_default_opt
%type <str> function_return_type returns_opt function_option set_value_list set_value
%type <strs> function_options_opt function_options
%type <arrayConstructor> array_constructor
%type <exprs> array_element_list
%type <str> sql_security
%type <overExpr> over_expression window_spec
%token <str> OVER
%type <partitionBy> partition_by_list
%type <partition> partition
%type <partitionBoundSpec> partition_bound_spec
%type <tablePartition> table_partition_by_opt
%type <partDef> mysql_partition_def
%type <partDefs> mysql_partition_def_list mysql_partition_defs_opt
%type <boolVals> unique_clustered_opt
%type <byt> concurrently_opt
%type <empty> nonclustered_columnstore
%type <str> bool_option_name
%type <strs> bool_option_name_list
%type <str> event_schedule event_on_completion_opt event_status_opt event_comment_opt event_definer_user

%start program

%%

program:
  statement semicolon_opt
  {
    setParseTree(yylex, $1)
  }

semicolon_opt:
/* empty */ {}
| ';' {}

statement:
  create_statement
| alter_statement
| drop_statement
| comment_statement
| set_statement
| use_statement
| delete_statement
| pragma_statement

use_statement:
  USE sql_id
  {
    $$ = &Use{ DBName: $2 }
  }

comment_statement:
  COMMENT_KEYWORD ON TABLE table_name IS STRING
  {
    // Build Object as []Ident: [schema, table] or [table]
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Table: $4,
      Comment: &Comment{
        ObjectType: "OBJECT_TABLE",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON TABLE table_name IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Table: $4,
      Comment: &Comment{
        ObjectType: "OBJECT_TABLE",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON COLUMN column_name IS STRING
  {
    // Build Object as []Ident: [schema, table, column], [table, column], or [column]
    var obj []Ident
    if !$4.Qualifier.IsEmpty() {
      if !$4.Qualifier.Schema.IsEmpty() {
        obj = []Ident{$4.Qualifier.Schema, $4.Qualifier.Name, $4.Name}
      } else {
        obj = []Ident{$4.Qualifier.Name, $4.Name}
      }
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_COLUMN",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON COLUMN column_name IS NULL
  {
    var obj []Ident
    if !$4.Qualifier.IsEmpty() {
      if !$4.Qualifier.Schema.IsEmpty() {
        obj = []Ident{$4.Qualifier.Schema, $4.Qualifier.Name, $4.Name}
      } else {
        obj = []Ident{$4.Qualifier.Name, $4.Name}
      }
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_COLUMN",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON INDEX table_name IS STRING
  {
    // Build Object as []Ident: [schema, index] or [index]
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_INDEX",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON INDEX table_name IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_INDEX",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON CONSTRAINT sql_id ON table_name IS STRING
  {
    // Build Object as []Ident: [constraint, schema, table] or [constraint, table]
    var obj []Ident
    if !$6.Schema.IsEmpty() {
      obj = []Ident{$4, $6.Schema, $6.Name}
    } else {
      obj = []Ident{$4, $6.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_CONSTRAINT",
        Object: obj,
        Comment: $8,
      },
    }
  }
| COMMENT_KEYWORD ON CONSTRAINT sql_id ON table_name IS NULL
  {
    var obj []Ident
    if !$6.Schema.IsEmpty() {
      obj = []Ident{$4, $6.Schema, $6.Name}
    } else {
      obj = []Ident{$4, $6.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_CONSTRAINT",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON VIEW table_name IS STRING
  {
    // Build Object as []Ident: [schema, view] or [view]
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_VIEW",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON VIEW table_name IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_VIEW",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON FUNCTION object_name '(' function_args_opt ')' IS STRING
  {
    // Build Object as []Ident: [schema, function] or [function]
    // FunctionArgs stored separately
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_FUNCTION",
        Object: obj,
        FunctionArgs: $6,
        Comment: $9,
      },
    }
  }
| COMMENT_KEYWORD ON FUNCTION object_name '(' function_args_opt ')' IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_FUNCTION",
        Object: obj,
        FunctionArgs: $6,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON TYPE table_name IS STRING
  {
    // Build Object as []Ident: [schema, type] or [type]
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_TYPE",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON TYPE table_name IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_TYPE",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON DOMAIN table_name IS STRING
  {
    // Build Object as []Ident: [schema, domain] or [domain]
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_DOMAIN",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON DOMAIN table_name IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_DOMAIN",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON SCHEMA sql_id IS STRING
  {
    $$ = &DDL{Action: CommentOn, Comment: &Comment{ObjectType: "OBJECT_SCHEMA", Object: []Ident{$4}, Comment: $6}}
  }
| COMMENT_KEYWORD ON SCHEMA sql_id IS NULL
  {
    $$ = &DDL{Action: CommentOn, Comment: &Comment{ObjectType: "OBJECT_SCHEMA", Object: []Ident{$4}}}
  }
| COMMENT_KEYWORD ON SEQUENCE table_name IS STRING
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_SEQUENCE",
        Object: obj,
        Comment: $6,
      },
    }
  }
| COMMENT_KEYWORD ON SEQUENCE table_name IS NULL
  {
    var obj []Ident
    if !$4.Schema.IsEmpty() {
      obj = []Ident{$4.Schema, $4.Name}
    } else {
      obj = []Ident{$4.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_SEQUENCE",
        Object: obj,
        Comment: "",
      },
    }
  }
| COMMENT_KEYWORD ON TRIGGER sql_id ON table_name IS STRING
  {
    // Build Object as []Ident: [trigger, schema, table] or [trigger, table]
    var obj []Ident
    if !$6.Schema.IsEmpty() {
      obj = []Ident{$4, $6.Schema, $6.Name}
    } else {
      obj = []Ident{$4, $6.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_TRIGGER",
        Object: obj,
        Comment: $8,
      },
    }
  }
| COMMENT_KEYWORD ON TRIGGER sql_id ON table_name IS NULL
  {
    var obj []Ident
    if !$6.Schema.IsEmpty() {
      obj = []Ident{$4, $6.Schema, $6.Name}
    } else {
      obj = []Ident{$4, $6.Name}
    }
    $$ = &DDL{
      Action: CommentOn,
      Comment: &Comment{
        ObjectType: "OBJECT_TRIGGER",
        Object: obj,
        Comment: "",
      },
    }
  }

create_statement:
  create_table_prefix table_spec
  {
    $1.TableSpec = $2
    $$ = $1
  }
/* PostgreSQL CREATE TABLE ... PARTITION OF ... FOR VALUES ... */
| create_table_prefix PARTITION OF table_name partition_bound_spec
  {
    $1.PartitionOf = &PartitionOfSpec{
      ParentTable: $4,
      BoundSpec:   $5,
    }
    $$ = $1
  }
| CREATE unique_clustered_opt INDEX concurrently_opt sql_id_opt ON table_name '(' index_column_list_or_expression ')' include_columns_opt nulls_not_distinct_opt where_expression_opt index_option_opt index_partition_opt
  {
    $$ = &DDL{
      Action: CreateIndex,
      Table: $7,
      NewName: $7,
      IndexSpec: &IndexSpec{
        Name: $5,
        Type: NewIdent("", false),
        Unique: bool($2[0]),
        Clustered: bool($2[1]),
        Async: $4 == byte(2),
        Concurrently: $4 == byte(1),
        NullsNotDistinct: bool($12),
        Included: $11,
        Where: NewWhere(WhereStr, $13),
        Options: $14,
        Partition: $15,
      },
      IndexCols: $9.IndexCols,
      IndexExpr: $9.IndexExpr,
    }
  }
/* For PostgreSQL: CREATE INDEX IF NOT EXISTS */
| CREATE unique_clustered_opt INDEX concurrently_opt IF NOT EXISTS sql_id ON table_name '(' index_column_list_or_expression ')' include_columns_opt nulls_not_distinct_opt where_expression_opt index_option_opt index_partition_opt
  {
    $$ = &DDL{
      Action: CreateIndex,
      Table: $10,
      NewName: $10,
      IndexSpec: &IndexSpec{
        Name: $8,
        Type: NewIdent("", false),
        Unique: bool($2[0]),
        Clustered: bool($2[1]),
        Async: $4 == byte(2),
        Concurrently: $4 == byte(1),
        NullsNotDistinct: bool($15),
        Included: $14,
        Where: NewWhere(WhereStr, $16),
        Options: $17,
        Partition: $18,
      },
      IndexCols: $12.IndexCols,
      IndexExpr: $12.IndexExpr,
    }
  }
/* For MySQL */
| CREATE unique_clustered_opt INDEX concurrently_opt sql_id USING reserved_sql_id ON table_name '(' index_column_list ')' index_option_opt
  {
    $$ = &DDL{
      Action: CreateIndex,
      Table: $9,
      NewName: $9,
      IndexSpec: &IndexSpec{
        Name: $5,
        Type: $7,
        Unique: bool($2[0]),
        Async: $4 == byte(2),
        Concurrently: $4 == byte(1),
        Options: $13,
      },
      IndexCols: $11,
    }
  }
/* For PostgreSQL */
| CREATE unique_clustered_opt INDEX concurrently_opt sql_id_opt ON table_name USING reserved_sql_id '(' index_column_list_or_expression ')' include_columns_opt nulls_not_distinct_opt index_option_opt where_expression_opt
  {
    indexSpec := &IndexSpec{
      Name: $5,
      Type: $9,
      Unique: bool($2[0]),
      Async: $4 == byte(2),
      Concurrently: $4 == byte(1),
      NullsNotDistinct: bool($14),
      Where: NewWhere(WhereStr, $16),
      Included: $13,
    }
    if $15 != nil && len($15) > 0 {
      indexSpec.Options = $15
    }
    $$ = &DDL{
      Action: CreateIndex,
      Table: $7,
      NewName: $7,
      IndexSpec: indexSpec,
      IndexCols: $11.IndexCols,
      IndexExpr: $11.IndexExpr,
    }
  }
/* For PostgreSQL: CREATE INDEX IF NOT EXISTS ... USING */
| CREATE unique_clustered_opt INDEX concurrently_opt IF NOT EXISTS sql_id ON table_name USING reserved_sql_id '(' index_column_list_or_expression ')' include_columns_opt nulls_not_distinct_opt index_option_opt where_expression_opt
  {
    indexSpec := &IndexSpec{
      Name: $8,
      Type: $12,
      Unique: bool($2[0]),
      Async: $4 == byte(2),
      Concurrently: $4 == byte(1),
      NullsNotDistinct: bool($17),
      Where: NewWhere(WhereStr, $19),
      Included: $16,
    }
    if $18 != nil && len($18) > 0 {
      indexSpec.Options = $18
    }
    $$ = &DDL{
      Action: CreateIndex,
      Table: $10,
      NewName: $10,
      IndexSpec: indexSpec,
      IndexCols: $14.IndexCols,
      IndexExpr: $14.IndexExpr,
    }
  }
/* For SQL Server */
| CREATE nonclustered_columnstore INDEX sql_id ON table_name '(' column_list ')' where_expression_opt index_option_opt index_partition_opt
  {
    $$ = &DDL{
      Action: CreateIndex,
      Table: $6,
      NewName: $6,
      IndexSpec: &IndexSpec{
        Name: $4,
        Type: NewIdent("", false),
        Unique: false,
        Clustered: false,
        ColumnStore: true,
        Included: $8,
        Where: NewWhere(WhereStr, $10),
        Options: $11,
        Partition: $12,
      },
    }
  }
/* For MariaDB */
| CREATE VECTOR INDEX sql_id ON table_name '(' index_column_list ')' index_option_opt
  {
    $$ = &DDL{
      Action: CreateIndex,
      Table: $6,
      NewName: $6,
      IndexSpec: &IndexSpec{
        Name: $4,
        Type: NewIdent("VECTOR", false),
        Vector: true,
        Options: $10,
      },
      IndexCols: $8,
    }
  }
| CREATE or_replace_opt VIEW if_not_exists_opt table_name AS select_statement
  {
    $$ = &DDL{
      Action: CreateView,
      View: &View{
        Type: ViewStr,
        Name: $5.toViewName(),
        Definition: $7,
      },
    }
  }
| CREATE or_replace_opt SQL SECURITY sql_security VIEW if_not_exists_opt table_name AS select_statement
  {
    $$ = &DDL{
      Action: CreateView,
      View: &View{
        Type: SqlSecurityStr,
        SecurityType: $5,
        Name: $8.toViewName(),
        Definition: $10,
      },
    }
  }
| CREATE MATERIALIZED VIEW if_not_exists_opt table_name AS select_statement with_data_opt
  {
    $$ = &DDL{
      Action: CreateView,
      View: &View{
        Type: MaterializedViewStr,
        Name: $5.toViewName(),
        Definition: $7,
        WithData: $8 == "WITH DATA",
        WithNoData: $8 == "WITH NO DATA",
      },
    }
  }
| CREATE POLICY sql_id ON table_name policy_as_opt policy_for_opt policy_to_opt using_opt with_check_opt
  {
    $$ = &DDL{
      Action: CreatePolicy,
      Table: $5,
      Policy: &Policy{
        Name: $3,
        Permissive: Permissive($6),
        Scope: $7,
        To: $8,
        Using: NewWhere(WhereStr, $9),
        WithCheck: NewWhere(WhereStr, $10),
      },
    }
  }
/* For MySQL */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW trigger_statements
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        Body: $11,
      },
    }
  }
/* For MSSQL */
| CREATE TRIGGER column_name ON table_name trigger_time trigger_event_list AS trigger_statements
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: $3,
        TableName: $5,
        Time: $6,
        Event: $7,
        Body: $9,
      },
    }
  }
/* For SQLite3 (without FOR EACH ROW) */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name when_expression_opt BEGIN statement_block ';' END
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        When: $8,
        Body: $10,
      },
    }
  }
/* For SQLite3 (with FOR EACH ROW) */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW when_expression_opt BEGIN statement_block ';' END
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        When: $11,
        Body: $13,
      },
    }
  }
| CREATE TRIGGER IF NOT EXISTS sql_id trigger_time trigger_event_list ON table_name when_expression_opt BEGIN statement_block ';' END
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $6},
        TableName: $10,
        Time: $7,
        Event: $8,
        When: $11,
        Body: $13,
      },
    }
  }
| CREATE TRIGGER IF NOT EXISTS sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW when_expression_opt BEGIN statement_block ';' END
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $6},
        TableName: $10,
        Time: $7,
        Event: $8,
        When: $14,
        Body: $16,
      },
    }
  }
/* For PostgreSQL: CREATE TRIGGER ... [WHEN (...)] EXECUTE FUNCTION/PROCEDURE (without FOR EACH ROW) */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name when_expression_opt EXECUTE FUNCTION object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        When: $8,
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "FUNCTION",
            FuncName: $11,
            Args: SelectExprsToExprs($13),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name when_expression_opt EXECUTE PROCEDURE object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        When: $8,
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "PROCEDURE",
            FuncName: $11,
            Args: SelectExprsToExprs($13),
          },
        },
      },
    }
  }
/* For PostgreSQL: CREATE TRIGGER ... FOR EACH { ROW | STATEMENT } EXECUTE FUNCTION/PROCEDURE */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW EXECUTE FUNCTION object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "ROW",
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "FUNCTION",
            FuncName: $13,
            Args: SelectExprsToExprs($15),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH STATEMENT EXECUTE FUNCTION object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "STATEMENT",
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "FUNCTION",
            FuncName: $13,
            Args: SelectExprsToExprs($15),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW EXECUTE PROCEDURE object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "ROW",
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "PROCEDURE",
            FuncName: $13,
            Args: SelectExprsToExprs($15),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH STATEMENT EXECUTE PROCEDURE object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "STATEMENT",
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "PROCEDURE",
            FuncName: $13,
            Args: SelectExprsToExprs($15),
          },
        },
      },
    }
  }
/*
 * For PostgreSQL: CREATE CONSTRAINT TRIGGER ... FOR EACH ROW [WHEN (...)] EXECUTE FUNCTION/PROCEDURE
 * PostgreSQL requires FOR EACH ROW for constraint triggers.
 * The optional "FROM referenced_table_name" clause isn't supported yet.
 */
| CREATE CONSTRAINT TRIGGER sql_id trigger_time trigger_event_list ON table_name trigger_deferrable_opt FOR EACH ROW when_expression_opt EXECUTE FUNCTION object_name '(' select_expression_list_opt ')'
  {
    constraintOpts := $9
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $4},
        TableName: $8,
        Time: $5,
        Event: $6,
        ForEach: "ROW",
        When: $13,
        Constraint: true,
        ConstraintOptions: &constraintOpts,
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "FUNCTION",
            FuncName: $16,
            Args: SelectExprsToExprs($18),
          },
        },
      },
    }
  }
| CREATE CONSTRAINT TRIGGER sql_id trigger_time trigger_event_list ON table_name trigger_deferrable_opt FOR EACH ROW when_expression_opt EXECUTE PROCEDURE object_name '(' select_expression_list_opt ')'
  {
    constraintOpts := $9
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $4},
        TableName: $8,
        Time: $5,
        Event: $6,
        ForEach: "ROW",
        When: $13,
        Constraint: true,
        ConstraintOptions: &constraintOpts,
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "PROCEDURE",
            FuncName: $16,
            Args: SelectExprsToExprs($18),
          },
        },
      },
    }
  }
/* For PostgreSQL: CREATE TRIGGER ... FOR EACH { ROW | STATEMENT } WHEN (...) EXECUTE FUNCTION/PROCEDURE */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW WHEN '(' expression ')' EXECUTE FUNCTION object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "ROW",
        When: &ParenExpr{Expr: $13},
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "FUNCTION",
            FuncName: $17,
            Args: SelectExprsToExprs($19),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH STATEMENT WHEN '(' expression ')' EXECUTE FUNCTION object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "STATEMENT",
        When: &ParenExpr{Expr: $13},
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "FUNCTION",
            FuncName: $17,
            Args: SelectExprsToExprs($19),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH ROW WHEN '(' expression ')' EXECUTE PROCEDURE object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "ROW",
        When: &ParenExpr{Expr: $13},
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "PROCEDURE",
            FuncName: $17,
            Args: SelectExprsToExprs($19),
          },
        },
      },
    }
  }
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name FOR EACH STATEMENT WHEN '(' expression ')' EXECUTE PROCEDURE object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        ForEach: "STATEMENT",
        When: &ParenExpr{Expr: $13},
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: "PROCEDURE",
            FuncName: $17,
            Args: SelectExprsToExprs($19),
          },
        },
      },
    }
  }
/* For PostgreSQL: CREATE TRIGGER ... REFERENCING { OLD | NEW } TABLE [AS] name ... [FOR EACH { ROW | STATEMENT }] [WHEN (...)] EXECUTE FUNCTION/PROCEDURE */
| CREATE TRIGGER sql_id trigger_time trigger_event_list ON table_name trigger_referencing trigger_for_each_opt when_expression_opt EXECUTE trigger_exec_keyword object_name '(' select_expression_list_opt ')'
  {
    $$ = &DDL{
      Action: CreateTrigger,
      Trigger: &Trigger{
        Name: &ColName{Name: $3},
        TableName: $7,
        Time: $4,
        Event: $5,
        TransitionTables: $8,
        ForEach: $9,
        When: $10,
        Body: []Statement{
          &TriggerFuncExec{
            Keyword: $12,
            FuncName: $13,
            Args: SelectExprsToExprs($15),
          },
        },
      },
    }
  }
/* For MySQL: CREATE EVENT */
/* For MySQL: CREATE EVENT */
| CREATE EVENT sql_id ON SCHEDULE event_schedule event_on_completion_opt event_status_opt event_comment_opt DO trigger_statements
  {
    $$ = &DDL{
      Action: CreateEvent,
      Event: &Event{
        Name: &ColName{Name: $3},
        Schedule: $6,
        OnCompletion: $7,
        Status: $8,
        Comment: $9,
        Body: $11,
      },
    }
  }
| CREATE EVENT IF NOT EXISTS sql_id ON SCHEDULE event_schedule event_on_completion_opt event_status_opt event_comment_opt DO trigger_statements
  {
    $$ = &DDL{
      Action: CreateEvent,
      Event: &Event{
        Name: &ColName{Name: $6},
        IfNotExists: true,
        Schedule: $9,
        OnCompletion: $10,
        Status: $11,
        Comment: $12,
        Body: $14,
      },
    }
  }
| CREATE DEFINER '=' event_definer_user EVENT sql_id ON SCHEDULE event_schedule event_on_completion_opt event_status_opt event_comment_opt DO trigger_statements
  {
    $$ = &DDL{
      Action: CreateEvent,
      Event: &Event{
        Name: &ColName{Name: $6},
        Definer: $4,
        Schedule: $9,
        OnCompletion: $10,
        Status: $11,
        Comment: $12,
        Body: $14,
      },
    }
  }
| CREATE DEFINER '=' event_definer_user EVENT IF NOT EXISTS sql_id ON SCHEDULE event_schedule event_on_completion_opt event_status_opt event_comment_opt DO trigger_statements
  {
    $$ = &DDL{
      Action: CreateEvent,
      Event: &Event{
        Name: &ColName{Name: $9},
        IfNotExists: true,
        Definer: $4,
        Schedule: $12,
        OnCompletion: $13,
        Status: $14,
        Comment: $15,
        Body: $17,
      },
    }
  }
/* For PostgreSQL */
| CREATE SEQUENCE object_name sequence_opt
  {
    if yylex.(*Tokenizer).mode != ParserModePostgres {
      return abortParse(yylex, "CREATE SEQUENCE is supported only by PostgreSQL")
    }
    if $4.OwnedBy != "" && $4.OwnedBy != "NONE" {
      return abortParse(yylex, "CREATE SEQUENCE ... OWNED BY a column is not supported")
    }
    $4.Name = $3
    $$ = &DDL{
      Action: CreateSequence,
      SequenceDef: $4,
    }
  }
| CREATE SEQUENCE IF NOT EXISTS object_name sequence_opt
  {
    if yylex.(*Tokenizer).mode != ParserModePostgres {
      return abortParse(yylex, "CREATE SEQUENCE is supported only by PostgreSQL")
    }
    if $7.OwnedBy != "" && $7.OwnedBy != "NONE" {
      return abortParse(yylex, "CREATE SEQUENCE ... OWNED BY a column is not supported")
    }
    $7.Name = $6
    $7.IfNotExists = true
    $$ = &DDL{
      Action: CreateSequence,
      SequenceDef: $7,
    }
  }
| CREATE TYPE object_name AS column_type
  {
    $$ = &DDL{
      Action: CreateType,
      Type: &Type{
        Name: $3,
        Type: $5,
        EnumValues: $5.EnumValues,
      },
    }
  }
| CREATE DOMAIN object_name AS column_type domain_constraints_opt
  {
    domain := &Domain{
      Name: $3,
      DataType: $5,
      Default: $6.defaultDef,
      NotNull: $6.notNull,
      Collation: $6.collation,
      Constraints: $6.checks,
    }
    $$ = &DDL{
      Action: CreateDomain,
      Domain: domain,
    }
  }
/* For SQLite3, only to parse because alternation is not supported. // The Virtual Table Mechanism Of SQLite https://www.sqlite.org/vtab.html */
| CREATE VIRTUAL TABLE if_not_exists_opt table_name USING sql_id module_arguments_opt
  {
    $$ = &DDL{Action: CreateTable, NewName: $5, TableSpec: &TableSpec{}}
  }
/* For PostgreSQL: CREATE [OR REPLACE] FUNCTION - format 1: [RETURNS type] AS body LANGUAGE lang */
| CREATE or_replace_opt FUNCTION object_name '(' function_args_opt ')' returns_opt AS STRING LANGUAGE reserved_sql_id function_options_opt
  {
    $$ = &DDL{
      Action: CreateFunction,
      Function: &Function{
        Name: $4,
        Args: $6,
        ReturnType: $8,
        Body: $10,
        Language: $12.Name,
        OrReplace: $2 != "",
        Options: $13,
      },
    }
  }
/* For PostgreSQL: CREATE [OR REPLACE] FUNCTION - format 2: [RETURNS type] LANGUAGE lang AS body (pg_get_functiondef format) */
| CREATE or_replace_opt FUNCTION object_name '(' function_args_opt ')' returns_opt LANGUAGE reserved_sql_id AS STRING function_options_opt
  {
    $$ = &DDL{
      Action: CreateFunction,
      Function: &Function{
        Name: $4,
        Args: $6,
        ReturnType: $8,
        Body: $12,
        Language: $10.Name,
        OrReplace: $2 != "",
        Options: $13,
      },
    }
  }
/* For PostgreSQL: CREATE [OR REPLACE] FUNCTION - format 3: [RETURNS type] LANGUAGE lang options AS body (pg_get_functiondef format with options before AS) */
| CREATE or_replace_opt FUNCTION object_name '(' function_args_opt ')' returns_opt LANGUAGE reserved_sql_id function_options AS STRING
  {
    $$ = &DDL{
      Action: CreateFunction,
      Function: &Function{
        Name: $4,
        Args: $6,
        ReturnType: $8,
        Body: $13,
        Language: $10.Name,
        OrReplace: $2 != "",
        Options: $11,
      },
    }
  }
| GRANT privilege_list ON TABLE table_name_list TO grantee_list
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: GrantPrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: true,
          Privileges: privs,
          Grantees: grantees,
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: GrantPrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: true,
            Privileges: privs,
            Grantees: grantees,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| GRANT privilege_list ON TABLE table_name_list TO grantee_list WITH GRANT OPTION
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: GrantPrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: true,
          Privileges: privs,
          Grantees: grantees,
          WithGrantOption: true,
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: GrantPrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: true,
            Privileges: privs,
            Grantees: grantees,
            WithGrantOption: true,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| GRANT privilege_list ON table_name_list TO grantee_list
  {
    privs := $2
    grantees := make([]string, len($6))
    for i, g := range $6 {
      grantees[i] = g.Name
    }

    if len($4) == 1 {
      $$ = &DDL{
        Action: GrantPrivilege,
        Table: $4[0],
        Grant: &Grant{
          IsGrant: true,
          Privileges: privs,
          Grantees: grantees,
        },
      }
    } else {
      stmts := make([]Statement, len($4))
      for i, table := range $4 {
        stmts[i] = &DDL{
          Action: GrantPrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: true,
            Privileges: privs,
            Grantees: grantees,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| GRANT privilege_list ON table_name_list TO grantee_list WITH GRANT OPTION
  {
    privs := $2
    grantees := make([]string, len($6))
    for i, g := range $6 {
      grantees[i] = g.Name
    }

    if len($4) == 1 {
      $$ = &DDL{
        Action: GrantPrivilege,
        Table: $4[0],
        Grant: &Grant{
          IsGrant: true,
          Privileges: privs,
          Grantees: grantees,
          WithGrantOption: true,
        },
      }
    } else {
      stmts := make([]Statement, len($4))
      for i, table := range $4 {
        stmts[i] = &DDL{
          Action: GrantPrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: true,
            Privileges: privs,
            Grantees: grantees,
            WithGrantOption: true,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| GRANT privilege_list ON SEQUENCE table_name_list TO grantee_list
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: GrantPrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: true,
          Privileges: privs,
          Grantees: grantees,
          ObjectType: "SEQUENCE",
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: GrantPrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: true,
            Privileges: privs,
            Grantees: grantees,
            ObjectType: "SEQUENCE",
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| GRANT privilege_list ON SEQUENCE table_name_list TO grantee_list WITH GRANT OPTION
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: GrantPrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: true,
          Privileges: privs,
          Grantees: grantees,
          ObjectType: "SEQUENCE",
          WithGrantOption: true,
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: GrantPrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: true,
            Privileges: privs,
            Grantees: grantees,
            ObjectType: "SEQUENCE",
            WithGrantOption: true,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON SEQUENCE table_name_list FROM grantee_list
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
          ObjectType: "SEQUENCE",
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
            ObjectType: "SEQUENCE",
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON TABLE table_name_list FROM grantee_list
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON TABLE table_name_list FROM grantee_list CASCADE
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
          CascadeOption: true,
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
            CascadeOption: true,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON TABLE table_name_list FROM grantee_list RESTRICT
  {
    privs := $2
    grantees := make([]string, len($7))
    for i, g := range $7 {
      grantees[i] = g.Name
    }

    if len($5) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $5[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
          // RESTRICT is the default, no special flag needed
        },
      }
    } else {
      stmts := make([]Statement, len($5))
      for i, table := range $5 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
            // RESTRICT is the default, no special flag needed
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON table_name_list FROM grantee_list
  {
    privs := $2
    grantees := make([]string, len($6))
    for i, g := range $6 {
      grantees[i] = g.Name
    }

    if len($4) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $4[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
        },
      }
    } else {
      stmts := make([]Statement, len($4))
      for i, table := range $4 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON table_name_list FROM grantee_list CASCADE
  {
    privs := $2
    grantees := make([]string, len($6))
    for i, g := range $6 {
      grantees[i] = g.Name
    }

    if len($4) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $4[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
          CascadeOption: true,
        },
      }
    } else {
      stmts := make([]Statement, len($4))
      for i, table := range $4 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
            CascadeOption: true,
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| REVOKE privilege_list ON table_name_list FROM grantee_list RESTRICT
  {
    privs := $2
    grantees := make([]string, len($6))
    for i, g := range $6 {
      grantees[i] = g.Name
    }

    if len($4) == 1 {
      $$ = &DDL{
        Action: RevokePrivilege,
        Table: $4[0],
        Grant: &Grant{
          IsGrant: false,
          Privileges: privs,
          Grantees: grantees,
          // RESTRICT is the default, no special flag needed
        },
      }
    } else {
      stmts := make([]Statement, len($4))
      for i, table := range $4 {
        stmts[i] = &DDL{
          Action: RevokePrivilege,
          Table: table,
          Grant: &Grant{
            IsGrant: false,
            Privileges: privs,
            Grantees: grantees,
            // RESTRICT is the default, no special flag needed
          },
        }
      }
      $$ = &MultiStatement{Statements: stmts}
    }
  }
| CREATE SCHEMA if_not_exists_opt sql_id
  {
    $$ = &DDL{
      Action: CreateSchema,
      Schema: &Schema{
        Name: $4.Name,
      },
    }
  }
| CREATE EXTENSION if_not_exists_opt extension_name
  {
    $$ = &DDL{
      Action: CreateExtension,
      Extension: &Extension{Name: $4},
    }
  }

alter_statement:
  ALTER ignore_opt TABLE table_name ADD unique_opt alter_object_type_index sql_id '(' index_column_list ')'
  {
    $$ = &DDL{
      Action: AddIndex,
      Table: $4,
      NewName: $4,
      IndexSpec: &IndexSpec{
        Name: $8,
        Unique: bool($6),
        Primary: false,
      },
      IndexCols: $10,
    }
  }
| ALTER ignore_opt TABLE table_name ADD UNIQUE nulls_not_distinct_opt '(' index_column_list ')' include_columns_opt deferrable_opt initially_deferred_opt
  {
    $$ = &DDL{
      Action: AddIndex,
      Table: $4,
      NewName: $4,
      IndexSpec: &IndexSpec{
        Name: NewIdent("", false),
        Unique: true,
        Primary: false,
        Constraint: true,
        NullsNotDistinct: bool($7),
        Included: $11,
        ConstraintOptions: &ConstraintOptions{
          Deferrable: $12 != nil && bool(*$12),
          InitiallyDeferred: $13 != nil && bool(*$13),
        },
      },
      IndexCols: $9,
    }
  }
| ALTER ignore_opt TABLE table_name ADD PRIMARY key_kw '(' index_column_list ')' include_columns_opt
  {
    $$ = &DDL{
      Action: AddPrimaryKey,
      Table: $4,
      NewName: $4,
      IndexSpec: &IndexSpec{
        Name: NewIdent("", false),
        Type: NewIdent("PRIMARY KEY", false),
        Unique: true,
        Primary: true,
        Included: $11,
      },
      IndexCols: $9,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name ADD CONSTRAINT sql_id PRIMARY key_kw '(' index_column_list ')' include_columns_opt
  {
    $$ = &DDL{
      Action: AddPrimaryKey,
      Table: $5,
      NewName: $5,
      IndexSpec: &IndexSpec{
        Name: $8,
        Type: NewIdent("PRIMARY KEY", false),
        Unique: true,
        Primary: true,
        Included: $14,
      },
      IndexCols: $12,
    }
  }
| ALTER ignore_opt TABLE table_name ADD CONSTRAINT sql_id UNIQUE nulls_not_distinct_opt '(' index_column_list ')' include_columns_opt deferrable_opt initially_deferred_opt
  {
    $$ = &DDL{
      Action: AddIndex,
      Table: $4,
      NewName: $4,
      IndexSpec: &IndexSpec{
        Name: $7,
        Unique: true,
        Primary: false,
        Constraint: true,
        NullsNotDistinct: bool($9),
        Included: $13,
        ConstraintOptions: &ConstraintOptions{
          Deferrable: $14 != nil && bool(*$14),
          InitiallyDeferred: $15 != nil && bool(*$15),
        },
      },
      IndexCols: $11,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name ADD CONSTRAINT sql_id UNIQUE nulls_not_distinct_opt '(' index_column_list ')' include_columns_opt deferrable_opt initially_deferred_opt
  {
    $$ = &DDL{
      Action: AddIndex,
      Table: $5,
      NewName: $5,
      IndexSpec: &IndexSpec{
        Name: $8,
        Unique: true,
        Primary: false,
        Constraint: true,
        NullsNotDistinct: bool($10),
        Included: $14,
        ConstraintOptions: &ConstraintOptions{
          Deferrable: $15 != nil && bool(*$15),
          InitiallyDeferred: $16 != nil && bool(*$16),
        },
      },
      IndexCols: $12,
    }
  }
/* For SQL Server */
| ALTER ignore_opt TABLE table_name ADD CONSTRAINT sql_id UNIQUE CLUSTERED '(' index_column_list ')' index_option_opt index_partition_opt
  {
    $$ = &DDL{
      Action: AddIndex,
      Table: $4,
      NewName: $4,
      IndexSpec: &IndexSpec{
        Name: $7,
        Unique: true,
        Primary: false,
        Constraint: true,
        Clustered: true,
        Options: $13,
        Partition: $14,
      },
      IndexCols: $11,
    }
  }
| ALTER ignore_opt TABLE table_name ADD CONSTRAINT sql_id UNIQUE NONCLUSTERED '(' index_column_list ')' index_option_opt index_partition_opt
  {
    $$ = &DDL{
      Action: AddIndex,
      Table: $4,
      NewName: $4,
      IndexSpec: &IndexSpec{
        Name: $7,
        Unique: true,
        Primary: false,
        Constraint: true,
        Clustered: false,
        Options: $13,
        Partition: $14,
      },
      IndexCols: $11,
    }
  }
| ALTER ignore_opt TABLE table_name ADD exclude_definition
  {
    $$ = &DDL{
      Action: AddExclusion,
      Table: $4,
      Exclusion: $6,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name ADD exclude_definition
  {
    $$ = &DDL{
      Action: AddExclusion,
      Table: $5,
      Exclusion: $7,
    }
  }
| ALTER ignore_opt TABLE table_name ADD foreign_key_definition
  {
    $$ = &DDL{
      Action: AddForeignKey,
      Table: $4,
      NewName: $4,
      ForeignKey: $6,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name ADD foreign_key_definition
  {
    $$ = &DDL{
      Action: AddForeignKey,
      Table: $5,
      NewName: $5,
      ForeignKey: $7,
    }
  }
/* For PostgreSQL row level security */
| ALTER ignore_opt TABLE table_name OWNER TO grantee
  {
    $$ = &DDL{
      Action: SetTableOwner,
      Table: $4,
      OwnerRole: $7,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name OWNER TO grantee
  {
    $$ = &DDL{
      Action: SetTableOwner,
      Table: $5,
      OwnerRole: $8,
    }
  }
| ALTER ignore_opt TABLE IF EXISTS table_name OWNER TO grantee
  {
    $$ = &DDL{
      Action: SetTableOwner,
      IfExists: true,
      Table: $6,
      OwnerRole: $9,
    }
  }
| ALTER ignore_opt VIEW table_name OWNER TO grantee
  {
    $$ = &DDL{
      Action: SetTableOwner,
      Table: $4,
      OwnerRole: $7,
    }
  }
| ALTER ignore_opt MATERIALIZED VIEW table_name OWNER TO grantee
  {
    $$ = &DDL{
      Action: SetTableOwner,
      Table: $5,
      OwnerRole: $8,
    }
  }
| ALTER ignore_opt SEQUENCE table_name OWNER TO grantee
  {
    $$ = &DDL{Action: SetSequenceOwner, Table: $4, OwnerRole: $7}
  }
| ALTER ignore_opt TABLE IF EXISTS ONLY table_name OWNER TO grantee
  {
    $$ = &DDL{Action: SetTableOwner, IfExists: true, Table: $7, OwnerRole: $10}
  }
| ALTER ignore_opt VIEW IF EXISTS table_name OWNER TO grantee
  {
    $$ = &DDL{Action: SetTableOwner, IfExists: true, Table: $6, OwnerRole: $9}
  }
| ALTER ignore_opt MATERIALIZED VIEW IF EXISTS table_name OWNER TO grantee
  {
    $$ = &DDL{Action: SetTableOwner, IfExists: true, Table: $7, OwnerRole: $10}
  }
/* For PostgreSQL: ALTER TABLE [ONLY] name ALTER [COLUMN] column SET STATISTICS { integer | DEFAULT } */
| ALTER ignore_opt TABLE table_name ALTER column_opt reserved_sql_id SET ID statistics_target
  {
    ddl, err := newSetColumnStatistics(yylex.(*Tokenizer).mode, $4, $7, $9, $10)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = ddl
  }
| ALTER ignore_opt TABLE ONLY table_name ALTER column_opt reserved_sql_id SET ID statistics_target
  {
    ddl, err := newSetColumnStatistics(yylex.(*Tokenizer).mode, $5, $8, $10, $11)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = ddl
  }
| ALTER ignore_opt TABLE table_name ENABLE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: EnableRowLevelSecurity,
      Table: $4,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name ENABLE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: EnableRowLevelSecurity,
      Table: $5,
    }
  }
| ALTER ignore_opt TABLE table_name DISABLE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: DisableRowLevelSecurity,
      Table: $4,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name DISABLE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: DisableRowLevelSecurity,
      Table: $5,
    }
  }
| ALTER ignore_opt TABLE table_name FORCE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: ForceRowLevelSecurity,
      Table: $4,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name FORCE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: ForceRowLevelSecurity,
      Table: $5,
    }
  }
| ALTER ignore_opt TABLE table_name NO FORCE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: NoForceRowLevelSecurity,
      Table: $4,
    }
  }
| ALTER ignore_opt TABLE ONLY table_name NO FORCE ROW LEVEL SECURITY
  {
    $$ = &DDL{
      Action: NoForceRowLevelSecurity,
      Table: $5,
    }
  }

alter_object_type_index:
  INDEX
| KEY

with_clause:
  WITH common_table_expr_list
  {
    $$ = &With{CTEs: $2, Recursive: false}
  }
| WITH RECURSIVE common_table_expr_list
  {
    $$ = &With{CTEs: $3, Recursive: true}
  }

common_table_expr_list:
  common_table_expr
  {
    $$ = []*CommonTableExpr{$1}
  }
| common_table_expr_list ',' common_table_expr
  {
    $$ = append($1, $3)
  }

common_table_expr:
  table_id AS '(' select_statement ')'
  {
    $$ = &CommonTableExpr{Name: $1, Definition: $4}
  }
| table_id '(' column_list ')' AS '(' select_statement ')'
  {
    $$ = &CommonTableExpr{Name: $1, Columns: $3, Definition: $7}
  }

select_statement:
  select_statement_no_with
  {
    $$ = $1
  }
| with_clause select_statement_no_with
  {
    switch stmt := $2.(type) {
    case *Select:
      stmt.With = $1
      $$ = stmt
    case *Union:
      stmt.With = $1
      $$ = stmt
    default:
      panic("unreachable")
    }
  }

select_statement_no_with:
  select_statement_core order_by_opt limit_opt lock_opt
  {
    switch core := $1.(type) {
    case *Select:
      core.OrderBy = $2
      core.Limit = $3
      core.Lock = $4
      $$ = core
    case *Union:
      core.OrderBy = $2
      core.Limit = $3
      core.Lock = $4
      $$ = core
    default:
      panic("unreachable")
    }
  }

// select_statement_core is the SELECT body that can include set operations (UNION, INTERSECT, EXCEPT)
select_statement_core:
  base_select
  {
    $$ = $1
  }
| parenthesized_select union_op union_rhs
  {
    $$ = &Union{Type: $2, Left: $1, Right: $3}
  }
| select_statement_core union_op union_rhs
  {
    $$ = &Union{Type: $2, Left: $1, Right: $3}
  }

// base_select is an unparenthesized SELECT with no order by clause or beyond.
base_select:
  SELECT comment_opt cache_opt distinct_opt straight_join_opt top_opt select_expression_list from_opt where_expression_opt group_by_opt having_opt
  {
    $$ = &Select{Comments: Comments($2), Cache: $3, Distinct: $4, Hints: $5, Top: $6, SelectExprs: $7, From: $8, Where: NewWhere(WhereStr, $9), GroupBy: GroupBy($10), Having: NewWhere(HavingStr, $11)}
  }

top_opt:
  {
    $$ = nil
  }
// SQL Server TOP belongs syntactically to SELECT, not LIMIT/OFFSET, so model it
// here to keep the generic grammar's ordering and conflict surface manageable.
| TOP INTEGRAL
  {
    $$ = NewIntVal($2)
  }
| TOP '(' INTEGRAL ')'
  {
    $$ = NewIntVal($3)
  }

union_rhs:
  base_select
  {
    $$ = $1
  }
| parenthesized_select
  {
    $$ = $1
  }

parenthesized_select:
  '(' select_statement ')'
  {
    $$ = &ParenSelect{Select: $2}
  }


insert_statement:
  insert_or_replace comment_opt ignore_opt into_table_name opt_partition_clause insert_data on_dup_opt
  {
    // insert_data returns a *Insert pre-filled with Columns & Values
    ins := $6
    ins.Action = $1
    ins.Comments = $2
    ins.Ignore = $3
    ins.Table = $4
    ins.Partitions = $5
    ins.OnDup = OnDup($7)
    $$ = ins
  }
| insert_or_replace comment_opt ignore_opt into_table_name opt_partition_clause SET update_list on_dup_opt
  {
    cols := make(Columns, 0, len($7))
    vals := make(ValTuple, 0, len($7))
    for _, updateExpr := range $7 {
      cols = append(cols, updateExpr.Name.Name)
      vals = append(vals, updateExpr.Expr)
    }
    $$ = &Insert{
      Action: $1,
      Comments: Comments($2),
      Ignore: $3,
      Table: $4,
      Partitions: $5,
      Columns: cols,
      Rows: Values{vals},
      OnDup: OnDup($8),
    }
  }

insert_or_replace:
  INSERT
  {
    $$ = InsertStr
  }
| REPLACE
  {
    $$ = ReplaceStr
  }

update_statement:
  UPDATE comment_opt table_references SET update_list from_opt where_expression_opt order_by_opt limit_opt
  {
    $$ = &Update{Comments: Comments($2), TableExprs: $3, Exprs: $5, From: $6, Where: NewWhere(WhereStr, $7), OrderBy: $8, Limit: $9}
  }

delete_statement:
  DELETE comment_opt FROM table_name opt_partition_clause where_expression_opt order_by_opt limit_opt
  {
    $$ = &Delete{Comments: Comments($2), TableExprs:  TableExprs{&AliasedTableExpr{Expr:$4}}, Partitions: $5, Where: NewWhere(WhereStr, $6), OrderBy: $7, Limit: $8}
  }
| DELETE comment_opt FROM table_name_list USING table_references where_expression_opt
  {
    $$ = &Delete{Comments: Comments($2), Targets: $4, TableExprs: $6, Where: NewWhere(WhereStr, $7)}
  }
| DELETE comment_opt table_name_list from_or_using table_references where_expression_opt
  {
    $$ = &Delete{Comments: Comments($2), Targets: $3, TableExprs: $5, Where: NewWhere(WhereStr, $6)}
  }

// sqldef does not manage pragmas. This rule exists only so that schema exports
// which emit PRAGMA lines (Cloudflare D1, for one) parse instead of erroring;
// the statement is dropped by the caller.
pragma_statement:
  PRAGMA sql_id
  {
    $$ = &Pragma{Name: $2}
  }
| PRAGMA sql_id '=' pragma_value
  {
    $$ = &Pragma{Name: $2}
  }
| PRAGMA sql_id '(' pragma_value ')'
  {
    $$ = &Pragma{Name: $2}
  }

pragma_value:
  sql_id
| STRING
| INTEGRAL
| FLOAT
| ON
| OFF
| TRUE
| FALSE

from_or_using:
  FROM {}
| USING {}

table_name_list:
  table_name
  {
    $$ = TableNames{$1}
  }
| table_name_list ',' table_name
  {
    $$ = append($$, $3)
  }

opt_partition_clause:
  {
    $$ = nil
  }
| PARTITION '(' partition_list ')'
  {
    $$ = $3
  }

set_statement:
  SET comment_opt set_list
  {
    $$ = &Set{Comments: Comments($2), Exprs: $3}
  }
| SET comment_opt set_session_or_global set_list
  {
    $$ = &Set{Comments: Comments($2), Scope: $3, Exprs: $4}
  }
| SET comment_opt set_session_or_global TRANSACTION transaction_chars
  {
    $$ = &Set{Comments: Comments($2), Scope: $3, Exprs: $5}
  }
| SET comment_opt TRANSACTION transaction_chars
  {
    $$ = &Set{Comments: Comments($2), Exprs: $4}
  }

declare_statement:
  DECLARE declare_variable_list
  {
    $$ = &Declare{Type: declareVariable, Variables: $2}
  }
| DECLARE sql_id scroll_opt CURSOR FOR select_statement
  {
    $$ = &Declare{
      Type: declareCursor,
      Cursor: &CursorDefinition{
        Name: $2,
        Scroll: bool($3),
        Select: $6,
      },
    }
  }
| DECLARE handler_action HANDLER FOR handler_condition_list handler_statement
  {
    $$ = &Declare{
      Type: declareHandler,
      Handler: &HandlerDefinition{
        Action: $2,
        Conditions: $5,
        Statement: $6,
      },
    }
  }

declare_variable_list:
  local_variable
  {
    $$ = []*LocalVariable{$1}
  }
| declare_variable_list ',' local_variable
  {
    $$ = append($$, $3)
  }

local_variable:
  sql_id as_opt column_type
  {
    $$ = &LocalVariable{Name: $1, DataType: $3}
  }

scroll_opt:
  {
    $$ = BoolVal(false)
  }
| SCROLL
  {
    $$ = BoolVal(true)
  }

handler_action:
  CONTINUE
  {
    $$ = $1
  }
| EXIT
  {
    $$ = $1
  }

handler_condition_list:
  handler_condition
  {
    $$ = []HandlerCondition{$1}
  }
| handler_condition_list ',' handler_condition
  {
    $$ = append($$, $3)
  }

handler_condition:
  INTEGRAL
  {
    $$ = HandlerCondition{Type: handlerConditionMysqlErrorCode, Value: $1}
  }
| SQLSTATE STRING
  {
    $$ = HandlerCondition{Type: handlerConditionSqlstate, Value: $2}
  }
| SQLSTATE VALUE STRING
  {
    $$ = HandlerCondition{Type: handlerConditionSqlstate, Value: $3}
  }
| SQLWARNING
  {
    $$ = HandlerCondition{Type: handlerConditionSqlwarning}
  }
| NOT FOUND
  {
    $$ = HandlerCondition{Type: handlerConditionNotFound}
  }
| SQLEXCEPTION
  {
    $$ = HandlerCondition{Type: handlerConditionSqlexception}
  }
| sql_id
  {
    $$ = HandlerCondition{Type: handlerConditionName, Value: $1.Name}
  }

handler_statement:
  trigger_statement
  {
    $$ = $1
  }
| BEGIN END
  {
    $$ = &BeginEnd{
      Statements: []Statement{},
      SuppressSemicolon: false,
    }
  }
| BEGIN trigger_statements END
  {
    $$ = &BeginEnd{
      Statements: $2,
      SuppressSemicolon: false,
    }
  }
| BEGIN trigger_statements ';' END
  {
    $$ = &BeginEnd{
      Statements: $2,
      SuppressSemicolon: false,
    }
  }

cursor_statement:
  OPEN sql_id
  {
    $$ = &Cursor{
      Action: OpenStr,
      CursorName: $2,
    }
  }
| CLOSE sql_id
  {
    $$ = &Cursor{
      Action: CloseStr,
      CursorName: $2,
    }
  }
| DEALLOCATE sql_id
  {
    $$ = &Cursor{
      Action: DeallocateStr,
      CursorName: $2,
    }
  }
| FETCH fetch_opt sql_id
  {
    $$ = &Cursor{
      Action: FetchStr,
      Fetch: $2,
      CursorName: $3,
    }
  }
| FETCH fetch_opt sql_id INTO sql_id_list
  {
    $$ = &Cursor{
      Action: FetchStr,
      Fetch: $2,
      CursorName: $3,
      Into: $5,
    }
  }

fetch_opt:
  {
    $$ = ""
  }
| NEXT FROM
  {
    $$ = $1
  }
| PRIOR FROM
  {
    $$ = $1
  }
| FIRST FROM
  {
    $$ = $1
  }
| LAST FROM
  {
    $$ = $1
  }

while_statement:
  WHILE expression trigger_statement
  {
    $$ = &While{
      Condition: $2,
      Statements: []Statement{$3},
    }
  }
| WHILE expression BEGIN statement_block END
  {
    $$ = &While{
      Condition: $2,
      Statements: []Statement{
        &BeginEnd{
          Statements: $4,
          SuppressSemicolon: true,
        },
      },
    }
  }

statement_block:
  trigger_statement
  {
    $$ = []Statement{$1}
  }
| statement_block trigger_statement
  {
    $$ = append($$, $2)
  }
| statement_block ';' trigger_statement
  {
    $$ = append($$, $3)
  }

if_statement:
  // For MySQL
  IF expression THEN trigger_statements ';' END IF
  {
    $$ = &If{
      Condition: $2,
      IfStatements: $4,
      Keyword: $3,
    }
  }
| IF expression THEN trigger_statements ';' ELSE trigger_statements ';' END IF
  {
    $$ = &If{
      Condition: $2,
      IfStatements: $4,
      ElseStatements: $7,
      Keyword: $3,
    }
  }
// For MSSQL: Decompose into matched and unmatched statements to resolve ambiguity
| matched_if_statement %prec NO_ELSE
  {
    $$ = $1
  }
| unmatched_if_statement
  {
    $$ = $1
  }

matched_if_statement:
  // Recursive rule for 'ELSE IF' chains
  IF expression simple_if_body ELSE matched_if_statement
  {
    $$ = &If{
      Condition: $2,
      IfStatements: $3,
      ElseStatements: []Statement{$5},
      Keyword: "Mssql",
    }
  }
  // Base case rule for a simple, final 'ELSE'
| IF expression simple_if_body ELSE simple_if_body
  {
    $$ = &If{
      Condition: $2,
      IfStatements: $3,
      ElseStatements: $5,
      Keyword: "Mssql",
    }
  }

unmatched_if_statement:
  IF expression if_statement
  {
    $$ = &If{Condition: $2, IfStatements: []Statement{$3}, Keyword: "Mssql"}
  }
|
  IF expression matched_if_statement ELSE unmatched_if_statement
  {
    $$ = &If{Condition: $2, IfStatements: []Statement{$3}, ElseStatements: []Statement{$5}, Keyword: "Mssql"}
  }
|
  IF expression simple_if_body %prec NO_ELSE
  {
    $$ = &If{Condition: $2, IfStatements: $3, Keyword: "Mssql"}
  }

// A helper for any statement body that is not an unmatched IF statement
simple_if_body:
  trigger_statement_not_if
  {
    $$ = []Statement{$1}
  }
| BEGIN statement_block END
  {
    $$ = []Statement{
      &BeginEnd{
        Statements: $2,
        SuppressSemicolon: true,
      },
    }
  }

transaction_chars:
  transaction_char
  {
    $$ = SetExprs{$1}
  }
| transaction_chars ',' transaction_char
  {
    $$ = append($$, $3)
  }

transaction_char:
  ISOLATION LEVEL isolation_level
  {
    $$ = $3
  }
| READ WRITE
  {
    $$ = &SetExpr{Name: NewIdent("tx_read_only", false), Expr: NewIntVal("0")}
  }
| READ ONLY
  {
    $$ = &SetExpr{Name: NewIdent("tx_read_only", false), Expr: NewIntVal("1")}
  }

isolation_level:
  REPEATABLE READ
  {
    $$ = &SetExpr{Name: NewIdent("tx_isolation", false), Expr: NewStrVal("repeatable read")}
  }
| READ COMMITTED
  {
    $$ = &SetExpr{Name: NewIdent("tx_isolation", false), Expr: NewStrVal("read committed")}
  }
| READ UNCOMMITTED
  {
    $$ = &SetExpr{Name: NewIdent("tx_isolation", false), Expr: NewStrVal("read uncommitted")}
  }
| SERIALIZABLE
  {
    $$ = &SetExpr{Name: NewIdent("tx_isolation", false), Expr: NewStrVal("serializable")}
  }

sql_security:
  DEFINER
  {
    $$ = $1
  }
| INVOKER
  {
    $$ = $1
  }

set_session_or_global:
  SESSION
  {
    $$ = SessionStr
  }
| GLOBAL
  {
    $$ = GlobalStr
  }

module_arguments_opt:
  /* empty */
| '(' module_arguments ')'

/* mod - SQLite virtual table module arguments are opaque token sequences, not structured SQL.
   Accept arbitrary tokens since virtual table modules have custom syntax. */
module_arguments:
  /* empty */
| sql_id module_arguments
| '+' module_arguments
| '-' module_arguments
| '*' module_arguments
| '/' module_arguments
| '%' module_arguments
| '&' module_arguments
| '|' module_arguments
| '^' module_arguments
| '.' module_arguments
| '=' module_arguments
| '<' module_arguments
| '>' module_arguments
| STRING module_arguments
| ',' module_arguments
| '(' module_arguments ')' module_arguments  /* nested parens */
| INTEGRAL module_arguments
| FLOAT module_arguments
| HEXNUM module_arguments
| VALUE_ARG module_arguments
| non_reserved_keyword module_arguments
| int_type_keyword module_arguments
| float_type_keyword module_arguments
| decimal_type_keyword module_arguments
| money_type_keyword module_arguments
| TEXT module_arguments
| BLOB module_arguments
| TINYBLOB module_arguments
| MEDIUMBLOB module_arguments
| LONGBLOB module_arguments
| VARCHAR module_arguments
| CHAR module_arguments
| TINYTEXT module_arguments
| MEDIUMTEXT module_arguments
| LONGTEXT module_arguments
| NULL module_arguments
| NOT module_arguments
| AND module_arguments
| OR module_arguments
| IN module_arguments
| IS module_arguments
| LIKE module_arguments
| BETWEEN module_arguments
| CASE module_arguments
| WHEN module_arguments
| THEN module_arguments
| ELSE module_arguments
| END module_arguments
| CAST module_arguments
| CONVERT module_arguments
| SUBSTR module_arguments
| SUBSTRING module_arguments
| EXTRACT module_arguments
| DEFAULT module_arguments
| CONSTRAINT module_arguments
| PRIMARY module_arguments
| UNIQUE module_arguments
| CHECK module_arguments
| REFERENCES module_arguments

trigger_time:
  FOR
  {
    $$ = $1
  }
| BEFORE
  {
    $$ = $1
  }
| AFTER
  {
    $$ = $1
  }
| INSTEAD OF
  {
    $$ = $1 + " " + $2
  }

trigger_referencing:
  trigger_referencing_kw trigger_old_kw TABLE as_opt table_id
  {
    $$ = TriggerTransitionTables{Old: $5}
  }
| trigger_referencing_kw NEW TABLE as_opt table_id
  {
    $$ = TriggerTransitionTables{New: $5}
  }
| trigger_referencing_kw trigger_old_kw TABLE as_opt table_id NEW TABLE as_opt table_id
  {
    $$ = TriggerTransitionTables{Old: $5, New: $9}
  }
| trigger_referencing_kw NEW TABLE as_opt table_id trigger_old_kw TABLE as_opt table_id
  {
    $$ = TriggerTransitionTables{Old: $9, New: $5}
  }

// REFERENCING is matched as an identifier instead of a keyword token because keyword
// tokens are case-folded, which would change the name of a table or column named
// REFERENCING in other dialects (e.g. MySQL with lower_case_table_names=0).
trigger_referencing_kw:
  ID
  {
    if $1.Quoted || !strings.EqualFold($1.Name, "referencing") {
      return abortParse(yylex, fmt.Sprintf("syntax error around '%s'", $1.Name))
    }
    $$ = struct{}{}
  }

// OLD is matched as an identifier instead of a keyword token so that the
// OLD.column references in WHEN conditions and function bodies keep parsing as before.
trigger_old_kw:
  ID
  {
    if $1.Quoted || !strings.EqualFold($1.Name, "old") {
      return abortParse(yylex, fmt.Sprintf("syntax error around '%s'", $1.Name))
    }
    $$ = struct{}{}
  }

trigger_for_each_opt:
  {
    $$ = ""
  }
| FOR EACH ROW
  {
    $$ = "ROW"
  }
| FOR EACH STATEMENT
  {
    $$ = "STATEMENT"
  }

trigger_exec_keyword:
  FUNCTION
  {
    $$ = "FUNCTION"
  }
| PROCEDURE
  {
    $$ = "PROCEDURE"
  }

trigger_event:
  INSERT
  {
    $$ = TriggerEvent{Type: $1}
  }
| UPDATE
  {
    $$ = TriggerEvent{Type: $1}
  }
| DELETE
  {
    $$ = TriggerEvent{Type: $1}
  }
| TRUNCATE
  {
    $$ = TriggerEvent{Type: $1}
  }
/* For SQLite3 and PostgreSQL */
| UPDATE OF column_list
  {
    $$ = TriggerEvent{Type: $1, Columns: $3}
  }

trigger_event_list:
  trigger_event
  {
    $$ = []TriggerEvent{$1}
  }
| trigger_event_list ',' trigger_event
  {
    $$ = append($$, $3)
  }
| trigger_event_list OR trigger_event
  {
    $$ = append($$, $3)
  }

// MySQL EVENT schedule, ON COMPLETION, status, and comment clauses.
// Schedule is stored as a raw string to avoid complex expression grammar for timestamp arithmetic.
event_schedule:
  EVERY value_expression table_id
  {
    $$ = fmt.Sprintf("EVERY %s %s", String($2), $3.Name)
  }
| EVERY value_expression table_id STARTS value_expression
  {
    $$ = fmt.Sprintf("EVERY %s %s STARTS %s", String($2), $3.Name, String($5))
  }
| EVERY value_expression table_id STARTS value_expression ENDS value_expression
  {
    $$ = fmt.Sprintf("EVERY %s %s STARTS %s ENDS %s", String($2), $3.Name, String($5), String($7))
  }
| EVERY value_expression table_id ENDS value_expression
  {
    $$ = fmt.Sprintf("EVERY %s %s ENDS %s", String($2), $3.Name, String($5))
  }
| AT value_expression
  {
    $$ = fmt.Sprintf("AT %s", String($2))
  }

event_on_completion_opt:
  /* empty */
  {
    $$ = ""
  }
| ON COMPLETION PRESERVE
  {
    $$ = "PRESERVE"
  }
| ON COMPLETION NOT PRESERVE
  {
    $$ = "NOT PRESERVE"
  }

event_status_opt:
  /* empty */
  {
    $$ = ""
  }
| ENABLE
  {
    $$ = "ENABLE"
  }
| DISABLE
  {
    $$ = "DISABLE"
  }
| DISABLE ON REPLICA
  {
    $$ = "DISABLE ON REPLICA"
  }
| DISABLE ON SLAVE
  {
    $$ = "DISABLE ON SLAVE"
  }

event_comment_opt:
  /* empty */
  {
    $$ = ""
  }
| COMMENT_KEYWORD STRING
  {
    $$ = $2
  }

// event_definer_user matches MySQL DEFINER user specifications:
// - Single-quoted: 'user'@'host' (user-written SQL)
// - Backtick-quoted: `user`@`host` (SHOW CREATE EVENT output)
// - CURRENT_USER keyword
event_definer_user:
  STRING ID STRING
  {
    $$ = QuoteString($1, backslashEscapes(yylex)) + "@" + QuoteString($3, backslashEscapes(yylex))
  }
| sql_id ID sql_id
  {
    $$ = fmt.Sprintf("`%s`@`%s`", $1.Name, $3.Name)
  }
| CURRENT_USER
  {
    $$ = "CURRENT_USER"
  }

trigger_statements:
  trigger_statement
  {
    $$ = []Statement{$1}
  }
| trigger_statements ';' trigger_statement
  {
    $$ = append($$, $3)
  }
// For MySQL
| BEGIN trigger_statements ';' END
  {
    $$ = []Statement{
      &BeginEnd{
        Statements: $2,
      },
    }
  }
// For MSSQL
| trigger_statements trigger_statement
  {
    $$ = append($$, $2)
  }
| BEGIN trigger_statements END
  {
    $$ = []Statement{
      &BeginEnd{
        Statements: $2,
        SuppressSemicolon: true,
      },
    }
  }
| trigger_statements BEGIN trigger_statements END
  {
    $$ = append($$,
      &BeginEnd{
        Statements: $3,
        SuppressSemicolon: true,
      },
    )
  }

trigger_statement:
  trigger_statement_not_if
| if_statement

// A trigger statement that is NOT an if_statement. Used to resolve if_statement ambiguity.
trigger_statement_not_if:
  insert_statement
  {
    $$ = $1
  }
| delete_statement
| update_statement
| declare_statement
| set_statement
| cursor_statement
| while_statement
| exec_statement
| return_statement
| set_option_statement
| base_select order_by_opt limit_opt lock_opt
  {
    sel := $1.(*Select)
    sel.OrderBy = $2
    sel.Limit = $3
    sel.Lock = $4
    $$ = sel
  }

exec_statement:
  exec_keyword sql_id exec_param_list_opt
  {
    // EXEC sp_name param1, param2
    $$ = &Exec{Action: $1, Name: $2, Exprs: $3}
  }
| exec_keyword '(' exec_param_list_opt ')'
  {
    // EXEC ('SELECT * FROM ...')
    $$ = &Exec{Action: $1, Exprs: $3}
  }

exec_keyword:
  EXEC    { $$ = $1 }
| EXECUTE { $$ = $1 }

exec_param_list_opt:
  /* empty */ %prec EMPTY_EXPR { $$ = nil }
| expression_list { $$ = $1 }

return_statement:
  RETURN expression_opt
  {
    $$ = &Return{ Expr: $2 }
  }

policy_to_opt:
  {
    $$ = nil
  }
| TO sql_id_list
  {
    $$ = $2
  }

policy_as_opt:
  {
    $$ = ""
  }
| AS PERMISSIVE
  {
    $$ = $2
  }
| AS RESTRICTIVE
  {
    $$ = $2
  }

policy_for_opt:
  {
    $$ = ""
  }
| FOR ALL
  {
    $$ = $2
  }
| FOR SELECT
  {
    $$ = $2
  }
| FOR INSERT
  {
    $$ = $2
  }
| FOR UPDATE
  {
    $$ = $2
  }
| FOR DELETE
  {
    $$ = $2
  }

using_opt:
  {
    $$ = nil
  }
| USING expression
  {
    $$ = $2
  }
| USING '(' expression ')'
  {
    $$ = &ParenExpr{Expr: $3}
  }

with_check_opt:
  {
    $$ = nil
  }
| WITH CHECK expression
  {
    $$ = $3
  }
| WITH CHECK '(' expression ')'
  {
    $$ = &ParenExpr{Expr: $4}
  }

unique_opt:
  {
    $$ = BoolVal(false)
  }
| UNIQUE
  {
    $$ = BoolVal(true)
  }

or_replace_opt:
  {
    $$ = ""
  }
| OR REPLACE
  {
    $$ = "or replace"
  }

drop_statement:
  DROP INDEX sql_id
  {
    $$ = &DDL{
      Action: DropIndex,
      IndexSpec: &IndexSpec{
        Name: $3,
      },
    }
  }
| DROP INDEX IF EXISTS sql_id
  {
    $$ = &DDL{
      Action: DropIndex,
      IfExists: true,
      IndexSpec: &IndexSpec{
        Name: $5,
      },
    }
  }
| DROP INDEX sql_id ON table_name
  {
    $$ = &DDL{
      Action: DropIndex,
      Table: $5,
      IndexSpec: &IndexSpec{
        Name: $3,
      },
    }
  }
| DROP INDEX IF EXISTS sql_id ON table_name
  {
    $$ = &DDL{
      Action: DropIndex,
      IfExists: true,
      Table: $7,
      IndexSpec: &IndexSpec{
        Name: $5,
      },
    }
  }
/* DROP EXTENSION statement */
| DROP EXTENSION extension_name
  {
    $$ = &DDL{
      Action: DropExtension,
      Extension: &Extension{Name: $3},
    }
  }
| DROP EXTENSION IF EXISTS extension_name
  {
    $$ = &DDL{
      Action: DropExtension,
      IfExists: true,
      Extension: &Extension{Name: $5},
    }
  }
/* DROP POLICY statement */
| DROP POLICY sql_id ON table_name
  {
    $$ = &DDL{
      Action: DropPolicy,
      Table: $5,
      Policy: &Policy{Name: $3},
    }
  }
| DROP POLICY IF EXISTS sql_id ON table_name
  {
    $$ = &DDL{
      Action: DropPolicy,
      IfExists: true,
      Table: $7,
      Policy: &Policy{Name: $5},
    }
  }

create_table_prefix:
  CREATE TABLE if_not_exists_opt table_name
  {
    $$ = &DDL{Action: CreateTable, NewName: $4}
    setDDL(yylex, $$)
  }

table_spec:
  '(' table_column_list ')' table_option_list table_partition_by_opt table_storage_param_opt
  {
    $$ = $2
    $$.Options = $4
    $$.Partition = $5
    $$.StorageParams = $6
  }
| '(' table_column_list ',' error ')' table_option_list table_partition_by_opt table_storage_param_opt
  {
    return abortParse(yylex, "trailing comma is not allowed in column definitions")
  }

// PostgreSQL storage parameters
table_storage_param_opt:
  {
    $$ = nil
  }
| WITH '(' table_storage_param_list ')'
  {
    $$ = $3
  }

table_storage_param_list:
  table_storage_param
| table_storage_param_list ',' table_storage_param
  {
    $$ = $1
    for name, value := range $3 {
      $$[name] = value
    }
  }

// Names and unquoted values are lowercased the way PostgreSQL stores them in pg_class.reloptions.
table_storage_param:
  table_storage_param_name '=' table_storage_param_value
  {
    $$ = map[string]string{$1: $3}
  }
/* A parameter without a value is set to true */
| table_storage_param_name
  {
    $$ = map[string]string{$1: "true"}
  }

table_storage_param_name:
  reserved_sql_id
  {
    $$ = strings.ToLower($1.Name)
  }
| FILLFACTOR
  {
    $$ = strings.ToLower($1)
  }
| reserved_sql_id '.' reserved_sql_id
  {
    $$ = strings.ToLower($1.Name) + "." + strings.ToLower($3.Name)
  }

table_storage_param_value:
  reserved_sql_id
  {
    $$ = strings.ToLower($1.Name)
  }
| STRING
| INTEGRAL
  {
    $$ = canonicalStorageParamInteger($1)
  }
| '+' INTEGRAL
  {
    $$ = canonicalStorageParamInteger($2)
  }
| '-' INTEGRAL
  {
    $$ = canonicalStorageParamInteger("-" + $2)
  }
| FLOAT
| '+' FLOAT
  {
    $$ = $2
  }
| '-' FLOAT
  {
    $$ = "-" + $2
  }

// PostgreSQL PARTITION BY clause for partitioned tables
// Also supports MySQL partition syntax
table_partition_by_opt:
  %prec HIGHER_THAN_WITH
  {
    $$ = nil
  }
/* RANGE partitioning - PostgreSQL and MySQL */
| PARTITION BY RANGE '(' expression_list ')' mysql_partition_defs_opt
  {
    $$ = &TablePartition{Type: "RANGE", Expr: $5, Definitions: $7}
  }
/* RANGE COLUMNS partitioning - MySQL only */
| PARTITION BY RANGE COLUMNS '(' column_list ')' mysql_partition_defs_opt
  {
    $$ = &TablePartition{Type: "RANGE COLUMNS", Columns: $6, Definitions: $8}
  }
/* LIST partitioning - PostgreSQL and MySQL */
| PARTITION BY LIST '(' expression_list ')' mysql_partition_defs_opt
  {
    $$ = &TablePartition{Type: "LIST", Expr: $5, Definitions: $7}
  }
/* LIST COLUMNS partitioning - MySQL only */
| PARTITION BY LIST COLUMNS '(' column_list ')' mysql_partition_defs_opt
  {
    $$ = &TablePartition{Type: "LIST COLUMNS", Columns: $6, Definitions: $8}
  }
/* HASH partitioning - PostgreSQL and MySQL */
| PARTITION BY HASH '(' expression_list ')' mysql_partitions_opt
  {
    $$ = &TablePartition{Type: "HASH", Expr: $5}
  }
/* KEY partitioning - MySQL only */
| PARTITION BY KEY '(' column_list ')' mysql_partitions_opt
  {
    $$ = &TablePartition{Type: "KEY", Columns: $5}
  }
| PARTITION BY KEY '(' ')' mysql_partitions_opt
  {
    $$ = &TablePartition{Type: "KEY", Columns: nil}
  }
/* LINEAR HASH partitioning - MySQL only */
| PARTITION BY LINEAR HASH '(' expression_list ')' mysql_partitions_opt
  {
    $$ = &TablePartition{Type: "LINEAR HASH", Expr: $6}
  }
/* LINEAR KEY partitioning - MySQL only */
| PARTITION BY LINEAR KEY '(' column_list ')' mysql_partitions_opt
  {
    $$ = &TablePartition{Type: "LINEAR KEY", Columns: $6}
  }
| PARTITION BY LINEAR KEY '(' ')' mysql_partitions_opt
  {
    $$ = &TablePartition{Type: "LINEAR KEY", Columns: nil}
  }

// MySQL PARTITIONS n clause (optional, for HASH/KEY partitioning)
mysql_partitions_opt:
  {
    // empty - number of partitions not specified
  }
| PARTITIONS INTEGRAL
  {
    // PARTITIONS n - not stored as we don't need it for ADD/DROP PARTITION
  }

// MySQL partition definitions (optional, for RANGE/LIST partitioning)
mysql_partition_defs_opt:
  {
    $$ = nil
  }
| '(' mysql_partition_def_list ')'
  {
    $$ = $2
  }

mysql_partition_def_list:
  mysql_partition_def
  {
    $$ = []*PartitionDefinition{$1}
  }
| mysql_partition_def_list ',' mysql_partition_def
  {
    $$ = append($1, $3)
  }

mysql_partition_def:
  PARTITION sql_id VALUES LESS THAN '(' expression_list ')' partition_engine_opt
  {
    $$ = &PartitionDefinition{Name: $2, LessThan: $7}
  }
| PARTITION sql_id VALUES LESS THAN '(' MAXVALUE ')' partition_engine_opt
  {
    $$ = &PartitionDefinition{Name: $2, Maxvalue: true}
  }
| PARTITION sql_id VALUES LESS THAN MAXVALUE partition_engine_opt
  {
    $$ = &PartitionDefinition{Name: $2, Maxvalue: true}
  }
| PARTITION sql_id VALUES IN '(' expression_list ')' partition_engine_opt
  {
    $$ = &PartitionDefinition{Name: $2, In: $6}
  }

// Optional ENGINE clause for partition definitions (MariaDB exports this)
partition_engine_opt:
  {
    // empty
  }
| ENGINE '=' reserved_sql_id
  {
    // ENGINE = InnoDB - parsed but discarded
  }

// PostgreSQL partition bound specification for child partitions
partition_bound_spec:
  FOR VALUES FROM '(' expression_list ')' TO '(' expression_list ')'
  {
    $$ = &PartitionBoundSpec{From: $5, To: $9}
  }
| FOR VALUES IN '(' expression_list ')'
  {
    $$ = &PartitionBoundSpec{In: $5}
  }
| DEFAULT
  {
    $$ = &PartitionBoundSpec{IsDefault: true}
  }

table_column_list:
  {
    $$ = &TableSpec{}
  }
| column_definition
  {
    $$ = &TableSpec{}
    $$.addColumn($1)
  }
| table_column_list ',' column_definition
  {
    $$.addColumn($3)
  }
| table_column_list ',' index_definition
  {
    $$.addIndex($3)
  }
| table_column_list ',' foreign_key_definition
  {
    $$.addForeignKey($3)
  }
| table_column_list ',' primary_key_definition
  {
    $$.addIndex($3)
  }
| table_column_list ',' unique_definition
  {
    $$.addIndex($3)
  }
| table_column_list ',' check_definition
  {
    $$.addCheck($3)
  }
| table_column_list ',' exclude_definition
  {
    $$.addExclusion($3)
  }

exclude_definition:
  CONSTRAINT sql_id EXCLUDE '(' exclude_element_list ')' exclude_where_opt
  {
    $$ = &ExclusionDefinition{
      ConstraintName: $2,
      IndexType: NewIdent("", false), // Default index type
      Exclusions: $5,
      Where: NewWhere(WhereStr, $7),
    }
  }
| CONSTRAINT sql_id EXCLUDE USING reserved_sql_id '(' exclude_element_list ')' exclude_where_opt
  {
    $$ = &ExclusionDefinition{
      ConstraintName: $2,
      IndexType: $5, // GIST, btree, hash, etc.
      Exclusions: $7,
      Where: NewWhere(WhereStr, $9),
    }
  }
| EXCLUDE '(' exclude_element_list ')' exclude_where_opt
  {
    $$ = &ExclusionDefinition{
      IndexType: NewIdent("", false), // Default index type
      Exclusions: $3,
      Where: NewWhere(WhereStr, $5),
    }
  }
| EXCLUDE USING reserved_sql_id '(' exclude_element_list ')' exclude_where_opt
  {
    $$ = &ExclusionDefinition{
      IndexType: $3, // GIST, btree, hash, etc.
      Exclusions: $5,
      Where: NewWhere(WhereStr, $7),
    }
  }

// PostgreSQL EXCLUDE syntax requires parens around the predicate:
// EXCLUDE (...) WHERE ( predicate ). Consume the parens as syntax so the
// predicate AST is the raw expression, not a ParenExpr wrapper.
exclude_where_opt:
  {
    $$ = nil
  }
| WHERE '(' expression ')'
  {
    $$ = $3
  }

exclude_element_list:
  exclude_element
  {
    $$ = []ExclusionPair{$1}
  }
| exclude_element_list ',' exclude_element
  {
    $$ = append($1, $3)
  }

exclude_element:
  expression WITH '='
  {
    $$ = ExclusionPair{
      Expression: $1,
      Operator: "=",
    }
  }
| expression WITH AND
  {
    // AND token represents && in the lexer
    $$ = ExclusionPair{
      Expression: $1,
      Operator: "&&",
    }
  }
| expression WITH CONCAT
  {
    $$ = ExclusionPair{
      Expression: $1,
      Operator: "||",
    }
  }
| expression WITH sql_id
  {
    // Handle all other operators and GIST-specific operators
    $$ = ExclusionPair{
      Expression: $1,
      Operator: $3.Name,
    }
  }

column_definition:
  sql_id column_definition_type
  {
    $$ = &ColumnDefinition{Name: $1, Type: $2}
  }
| non_reserved_keyword column_definition_type
  {
    $$ = &ColumnDefinition{Name: NewIdent($1, false), Type: $2}
  }
| PG_KEY column_definition_type
  {
    $$ = &ColumnDefinition{Name: NewIdent($1, false), Type: $2}
  }
| PG_COMMENT column_definition_type
  {
    $$ = &ColumnDefinition{Name: NewIdent($1, false), Type: $2}
  }
/* For SQLite3 https://www.sqlite.org/lang_keywords.html */
| STRING column_definition_type
  {
    $$ = &ColumnDefinition{Name: NewIdent($1, false), Type: $2}
  }
/* SQLite3 */
| ROWID column_definition_type
  {
    $$ = &ColumnDefinition{Name: NewIdent($1, false), Type: $2}
  }
| PERIOD column_definition_type
  {
    $$ = &ColumnDefinition{Name: NewIdent($1, false), Type: $2}
  }

column_type:
  numeric_type unsigned_opt zero_fill_opt
  {
    $$ = $1
    $$.Unsigned = $2
    $$.Zerofill = $3
  }
| bool_type
| char_type
| time_type
| spatial_type
// TODO: avoid reduce-reduce conflicts here
| sql_id
  {
    // Custom type (e.g., domain name) - preserve quote information in TypeIdent
    $$ = ColumnType{Type: $1.Name, TypeIdent: $1}
  }
| sql_id '(' type_modifier_list ')'
  {
    // Custom type with a modifier, such as the PostGIS geometry(Point,4326).
    //
    // TypeIdent is deliberately left unset, unlike the rule above. It carries the quoting of a
    // custom type name, and the pgquery parser never sets it, while haveSameDataType reads an
    // empty one on one side as a different type. Until this PR every one of these statements
    // failed here and went to pgquery, so setting it would make a column that never changed
    // come out altered whenever the two schemas were read by different parsers.
    columnType, err := typeWithModifier(yylex, ColumnType{Type: $1.Name}, $3)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = columnType
  }
| ANY
  {
    $$ = ColumnType{Type: "ANY"}
  }
| STRING '.' STRING
  {
    $$ = ColumnType{Type: $1 + "." + $3}
  }
| ID '.' ID
  {
    $$ = ColumnType{Type: $1.Name + "." + $3.Name}
  }
| ID '.' ID '(' type_modifier_list ')'
  {
    // A schema-qualified type with a modifier, which is how PostgreSQL spells
    // the type when the extension's schema is not on the search_path:
    // public.geometry(Point,4326).
    columnType, err := typeWithModifier(yylex, ColumnType{Type: $1.Name + "." + $3.Name}, $5)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = columnType
  }
| ID '.' GEOMETRY '(' type_modifier_list ')'
  {
    // GEOMETRY is a keyword of this grammar, so the rule above does not cover
    // public.geometry(Point,4326).
    columnType, err := typeWithModifier(yylex, ColumnType{Type: $1.Name + "." + $3}, $5)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = columnType
  }
| ID '.' GEOMETRY
  {
    $$ = ColumnType{Type: $1.Name + "." + $3}
  }

column_definition_type:
  column_type array_opt type_collate_opt
  {
    if $3 != "" {
      $1.Collate = $3
    }
    $1.NotNull = nil
    $1.Default = nil
    $1.Srid = nil
    $1.OnUpdate = nil
    $1.Autoincrement = BoolVal(false)
    $1.KeyOpt = colKeyNone
    $1.Comment = nil
    $1.Identity = nil
    $1.Array = $2
    $$ = $1
  }
| column_definition_type NULL
  {
    $1.NotNull = NewBoolVal(false)
    $$ = $1
  }
| column_definition_type NOT NULL
  {
    $1.NotNull = NewBoolVal(true)
    $$ = $1
  }
// SQLite3, MySQL and PostgreSQL also accept COLLATE after other column constraints,
// e.g. "name text NOT NULL COLLATE NOCASE"; SQL Server does not
| column_definition_type COLLATE ID collate_after_constraints collation_name_qualified_opt
  {
    if $5 == "" {
      $1.Collate = collationNamePart(yylex, $3)
    } else {
      $1.Collate = collationNamePart(yylex, $3) + "." + $5
    }
    $$ = $1
  }
| column_definition_type default_definition
  {
    $1.Default = &DefaultDefinition{Expression: $2}
    $$ = $1
  }
| column_definition_type CONSTRAINT sql_id default_definition
  {
    $1.Default = &DefaultDefinition{ConstraintName: $3, Expression: $4}
    $$ = $1
  }
// for MySQL: Spatial data option
| column_definition_type srid_definition
  {
    $1.Srid = &SridDefinition{Value: $2}
    $$ = $1
  }
| column_definition_type ON UPDATE current_timestamp
  {
    $1.OnUpdate = $4
    $$ = $1
  }
| column_definition_type AUTO_INCREMENT
  {
    $1.Autoincrement = BoolVal(true)
    $$ = $1
  }
| column_definition_type AUTOINCREMENT
  {
    $1.Autoincrement = BoolVal(true)
    $$ = $1
  }
| column_definition_type AUTO_RANDOM
  {
    $1.AutoRandom = BoolVal(true)
    $$ = $1
  }
| column_definition_type AUTO_RANDOM '(' INTEGRAL ')'
  {
    $1.AutoRandom = BoolVal(true)
    shardBits, _ := strconv.Atoi($4)
    $1.AutoRandomShardBits = shardBits
    $$ = $1
  }
| column_definition_type AUTO_RANDOM '(' INTEGRAL ',' INTEGRAL ')'
  {
    $1.AutoRandom = BoolVal(true)
    shardBits, _ := strconv.Atoi($4)
    rangeBits, _ := strconv.Atoi($6)
    $1.AutoRandomShardBits = shardBits
    $1.AutoRandomRange = rangeBits
    $$ = $1
  }
| column_definition_type PRIMARY key_kw
  {
    $1.KeyOpt = colKeyPrimary
    $$ = $1
  }
| column_definition_type CONSTRAINT sql_id PRIMARY key_kw
  {
    // Named inline primary key constraint (e.g., "id INT CONSTRAINT pk_name PRIMARY KEY")
    $1.KeyOpt = colKeyPrimary
    // Note: The constraint name is stored in the column's KeyOpt but the name is lost
    // because ColumnType doesn't have a field for primary key constraint name.
    // This is acceptable as the behavior matches PostgreSQL which auto-generates names.
    $$ = $1
  }
| column_definition_type KEY
  {
    $1.KeyOpt = colKey
    $$ = $1
  }
| column_definition_type UNIQUE KEY
  {
    $1.KeyOpt = colKeyUniqueKey
    $$ = $1
  }
| column_definition_type UNIQUE
  {
    $1.KeyOpt = colKeyUnique
    $$ = $1
  }
| column_definition_type UNIQUE deferrable_option
  {
    $1.InlineUniques = append($1.InlineUniques, newInlineUnique(NewIdent("", false), $3))
    $$ = $1
  }
| column_definition_type CONSTRAINT sql_id UNIQUE
  {
    $1.InlineUniques = append($1.InlineUniques, newInlineUnique($3, ConstraintOptions{}))
    $$ = $1
  }
| column_definition_type CONSTRAINT sql_id UNIQUE deferrable_option
  {
    $1.InlineUniques = append($1.InlineUniques, newInlineUnique($3, $5))
    $$ = $1
  }
| column_definition_type CHECK not_for_replication_opt '(' expression ')' no_inherit_opt
  {
    $1.Check = &CheckDefinition{
      Where: *NewWhere(WhereStr, $5),
      NotForReplication: bool($3),
      NoInherit: $7,
    }
    $$ = $1
  }
| column_definition_type CONSTRAINT sql_id CHECK not_for_replication_opt '(' expression ')' no_inherit_opt
  {
    $1.Check = &CheckDefinition{
      ConstraintName: $3,
      Where: *NewWhere(WhereStr, $7),
      NotForReplication: bool($5),
      NoInherit: $9,
    }
    $$ = $1
  }
| column_definition_type COMMENT_KEYWORD STRING
  {
    $1.Comment = newStrVal(yylex, $3)
    $$ = $1
  }
| column_definition_type REFERENCES table_name
  {
    startColumnReference(yylex, &$1, $3)
    $$ = $1
  }
// PostgreSQL: inline foreign key with constraint options
| column_definition_type REFERENCES table_name '(' column_list ')' match_type_opt deferrable_opt initially_deferred_opt
  {
    startColumnReference(yylex, &$1, $3)
    $1.ReferenceNames       = $5
    $1.ReferenceMatch       = $7
    $1.ReferenceDeferrable  = $8
    $1.ReferenceInitDeferred = $9
    $$ = $1
  }
| column_definition_type REFERENCES table_name '(' column_list ')' match_type_opt ON DELETE reference_option fk_defer_opts
  {
    startColumnReference(yylex, &$1, $3)
    $1.ReferenceNames        = $5
    $1.ReferenceMatch        = $7
    $1.ReferenceOnDelete     = $10
    if $11.constraintOpts != nil {
      $1.ReferenceDeferrable  = NewBoolVal($11.constraintOpts.Deferrable)
      $1.ReferenceInitDeferred = NewBoolVal($11.constraintOpts.InitiallyDeferred)
    }
    $$ = $1
  }
| column_definition_type REFERENCES table_name '(' column_list ')' match_type_opt ON UPDATE reference_option fk_defer_opts
  {
    startColumnReference(yylex, &$1, $3)
    $1.ReferenceNames        = $5
    $1.ReferenceMatch        = $7
    $1.ReferenceOnUpdate     = $10
    if $11.constraintOpts != nil {
      $1.ReferenceDeferrable  = NewBoolVal($11.constraintOpts.Deferrable)
      $1.ReferenceInitDeferred = NewBoolVal($11.constraintOpts.InitiallyDeferred)
    }
    $$ = $1
  }
| column_definition_type REFERENCES table_name '(' column_list ')' match_type_opt ON DELETE reference_option ON UPDATE reference_option fk_defer_opts
  {
    startColumnReference(yylex, &$1, $3)
    $1.ReferenceNames        = $5
    $1.ReferenceMatch        = $7
    $1.ReferenceOnDelete     = $10
    $1.ReferenceOnUpdate     = $13
    if $14.constraintOpts != nil {
      $1.ReferenceDeferrable  = NewBoolVal($14.constraintOpts.Deferrable)
      $1.ReferenceInitDeferred = NewBoolVal($14.constraintOpts.InitiallyDeferred)
    }
    $$ = $1
  }
| column_definition_type REFERENCES table_name '(' column_list ')' match_type_opt ON UPDATE reference_option ON DELETE reference_option fk_defer_opts
  {
    startColumnReference(yylex, &$1, $3)
    $1.ReferenceNames        = $5
    $1.ReferenceMatch        = $7
    $1.ReferenceOnUpdate     = $10
    $1.ReferenceOnDelete     = $13
    if $14.constraintOpts != nil {
      $1.ReferenceDeferrable  = NewBoolVal($14.constraintOpts.Deferrable)
      $1.ReferenceInitDeferred = NewBoolVal($14.constraintOpts.InitiallyDeferred)
    }
    $$ = $1
  }
// for MSSQL: column-level FOREIGN KEY REFERENCES syntax
| column_definition_type FOREIGN key_kw REFERENCES table_name '(' column_list ')'
  {
    $1.References     = $5
    $1.ReferenceNames = $7
    $$ = $1
  }
// for MySQL, PostgreSQL, and SQLite3
| column_definition_type AS '(' expression ')' VIRTUAL
  {
    $1.Generated = &GeneratedColumn{Expr: $4, GeneratedType: "VIRTUAL"}
    $$ = $1
  }
| column_definition_type AS '(' expression ')' STORED
  {
    $1.Generated = &GeneratedColumn{Expr: $4, GeneratedType: "STORED"}
    $$ = $1
  }
// SQLite3: trailing VIRTUAL/STORED is optional and defaults to VIRTUAL
| column_definition_type AS '(' expression ')'
  {
    $1.Generated = &GeneratedColumn{Expr: $4, GeneratedType: "VIRTUAL"}
    $$ = $1
  }
| column_definition_type GENERATED identity_behavior AS '(' expression ')' VIRTUAL
  {
    $1.Generated = &GeneratedColumn{Expr: $6, GeneratedType: "VIRTUAL"}
    $$ = $1
  }
| column_definition_type GENERATED identity_behavior AS '(' expression ')' STORED
  {
    $1.Generated = &GeneratedColumn{Expr: $6, GeneratedType: "STORED"}
    $$ = $1
  }
// SQLite3: trailing VIRTUAL/STORED is optional and defaults to VIRTUAL
| column_definition_type GENERATED identity_behavior AS '(' expression ')'
  {
    $1.Generated = &GeneratedColumn{Expr: $6, GeneratedType: "VIRTUAL"}
    $$ = $1
  }
// for PostgreSQL
| column_definition_type GENERATED identity_behavior AS IDENTITY
  {
    $1.Identity = &IdentityOpt{Behavior: $3}
    $1.NotNull = NewBoolVal(true)
    $$ = $1
  }
| column_definition_type GENERATED identity_behavior AS IDENTITY '(' sequence_opt ')'
  {
    $1.Identity = &IdentityOpt{Behavior: $3, Sequence: $7}
    $1.NotNull = NewBoolVal(true)
    $$ = $1
  }
// for MSSQL
| column_definition_type IDENTITY '(' int_value ',' int_value ')'
  {
    $1.Identity = &IdentityOpt{Sequence: &Sequence{StartWith: NewIntVal($4), IncrementBy: NewIntVal($6)}, NotForReplication: false}
    $1.NotNull = NewBoolVal(true)
    $$ = $1
  }
// for MSSQL: IDENTITY(N,M) NOT FOR REPLICATION
| column_definition_type NOT FOR REPLICATION
  {
    $1.Identity.NotForReplication = true
    $$ = $1
  }
/* for SQLite3: Blob type */
| /* empty */
  {
    $$ = ColumnType{Type: ""}
  }

default_definition:
  DEFAULT default_value_expression
  {
    $$ = DefaultExpression{Expr: $2}
  }
| DEFAULT current_user_default
  {
    $$ = DefaultExpression{Expr: $2}
  }

// Apart from default_value_expression, which also takes parentheses: the expression in them already
// covers CURRENT_USER, and a second way to read it there would be a reduce/reduce conflict.
current_user_default:
  CURRENT_USER
  {
    $$ = &ColName{Name: NewIdent($1, false)}
  }
| CURRENT_USER TYPECAST simple_convert_type array_opt
  {
    $$ = &CastExpr{Expr: &ColName{Name: NewIdent($1, false)}, Type: arrayCastType($3, $4)}
  }

// Shared leaf so the supported <type> '<value>' forms can't drift between the
// default/value/array contexts.
typed_literal:
  DATE STRING
  {
    $$ = &TypedLiteral{Type: "date", Value: newStrVal(yylex, $2)}
  }
| TIME STRING
  {
    $$ = &TypedLiteral{Type: "time", Value: newStrVal(yylex, $2)}
  }
| TIMESTAMP STRING
  {
    $$ = &TypedLiteral{Type: "timestamp", Value: newStrVal(yylex, $2)}
  }
| numeric_bool_literal_type STRING
  {
    $$ = &TypedLiteral{Type: $1, Value: newStrVal(yylex, $2)}
  }
| money_type_keyword STRING
  {
    $$ = &TypedLiteral{Type: $1, Value: newStrVal(yylex, $2)}
  }
| JSON STRING
  {
    $$ = &TypedLiteral{Type: "json", Value: newStrVal(yylex, $2)}
  }
| JSONB STRING
  {
    $$ = &TypedLiteral{Type: "jsonb", Value: newStrVal(yylex, $2)}
  }
| UUID STRING
  {
    $$ = &TypedLiteral{Type: "uuid", Value: newStrVal(yylex, $2)}
  }

default_value_expression:
  STRING character_cast_opt
  {
    if $2 != nil {
      $$ = &CastExpr{Expr: newStrVal(yylex, $1), Type: $2}
    } else {
      $$ = newStrVal(yylex, $1)
    }
  }
| sql_id STRING
  {
    // MySQL charset introducer syntax: _charset_name'string'
    $$ = newStrVal(yylex, $2)
  }
| UNICODE_STRING
  {
    $$ = newUnicodeStrVal(yylex, $1)
  }
| INTEGRAL
  {
    $$ = NewIntVal($1)
  }
| FLOAT
  {
    $$ = NewFloatVal($1)
  }
| NULL character_cast_opt
  {
    if $2 != nil {
      $$ = &CastExpr{Expr: NewValArg($1), Type: $2}
    } else {
      $$ = NewValArg($1)
    }
  }
| current_timestamp
  {
    $$ = $1
  }
| BIT_LITERAL
  {
    $$ = NewBitVal($1)
  }
| boolean_value
  {
    $$ = NewBoolSQLVal(bool($1))
  }
| '(' expression ')'
  {
    $$ = &ParenExpr{Expr: $2}
  }
| function_call_generic
  {
    $$ = $1
  }
| function_call_keyword
  {
    $$ = $1
  }
| function_call_nonkeyword
  {
    $$ = $1
  }
| function_call_conflict
  {
    $$ = $1
  }
| typed_literal
  {
    $$ = $1
  }
| INTERVAL STRING
  {
    $$ = &IntervalExpr{Expr: newStrVal(yylex, $2)}
  }
| INTERVAL STRING interval_unit
  {
    $$ = &IntervalExpr{Expr: newStrVal(yylex, $2), Unit: $3}
  }
| variadic_opt array_constructor
  {
    $$ = $2
  }
| default_value_expression TYPECAST simple_convert_type array_opt
  {
    $$ = &CastExpr{Expr: $1, Type: arrayCastType($3, $4)}
  }
| default_value_expression TYPECAST DOUBLE PRECISION array_opt
  {
    t := "double precision"
    if $5 {
      t += "[]"
    }
    $$ = &CastExpr{Expr: $1, Type: &ConvertType{Type: t}}
  }
| default_value_expression '+' default_value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: PlusStr, Right: $3}
  }
| default_value_expression '-' default_value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: MinusStr, Right: $3}
  }
| default_value_expression '*' default_value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: MultStr, Right: $3}
  }
| default_value_expression '/' default_value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: DivStr, Right: $3}
  }
| '+' default_value_expression %prec UNARY
  {
    if num, ok := $2.(*SQLVal); ok && num.Type == IntVal {
      $$ = num
    } else {
      $$ = &UnaryExpr{Operator: UPlusStr, Expr: $2}
    }
  }
| '-' default_value_expression %prec UNARY
  {
    if num, ok := $2.(*SQLVal); ok && num.Type == IntVal {
      // Handle double negative
      if num.Val[0] == '-' {
        num.Val = num.Val[1:]
        $$ = num
      } else {
        $$ = NewIntVal("-" + string(num.Val))
      }
    } else if num, ok := $2.(*SQLVal); ok && num.Type == FloatVal {
      if num.Val[0] == '-' {
        num.Val = num.Val[1:]
        $$ = num
      } else {
        $$ = NewFloatVal("-" + string(num.Val))
      }
    } else {
      $$ = &UnaryExpr{Operator: UMinusStr, Expr: $2}
    }
  }
| '(' default_value_expression ')'
  {
    // Preserve the parentheses instead of collapsing them away: MySQL requires
    // the explicit DEFAULT (expr) form for BLOB/TEXT/JSON/GEOMETRY columns, even
    // when expr is a plain literal, so losing this wrapper here would make it
    // impossible for the generator to tell DEFAULT 'foo' and DEFAULT ('foo') apart.
    $$ = &ParenExpr{Expr: $2}
  }
| default_value_expression AT TIME ZONE default_value_expression %prec AT
  {
    $$ = &AtTimeZoneExpr{Expr: $1, Zone: $5}
  }

srid_definition:
  SRID srid_val
  {
    $$ = $2
  }

srid_val:
  INTEGRAL
  {
    $$ = NewIntVal($1)
  }

identity_behavior:
  ALWAYS
  {
    $$ = $1
  }
| BY DEFAULT
  {
    $$ = $1+" "+$2
  }

sequence_opt:
  {
    $$ = &Sequence{}
  }
| sequence_opt START WITH int_value
  {
    $1.StartWith = NewIntVal($4)
    $$ = $1
  }
| sequence_opt START int_value
  {
    $1.StartWith = NewIntVal($3)
    $$ = $1
  }
| sequence_opt INCREMENT BY int_value
  {
    $1.IncrementBy = NewIntVal($4)
    $$ = $1
  }
| sequence_opt INCREMENT int_value
  {
    $1.IncrementBy = NewIntVal($3)
    $$ = $1
  }
| sequence_opt MINVALUE int_value
  {
    $1.MinValue = NewIntVal($3)
    $$ = $1
  }
| sequence_opt MAXVALUE int_value
  {
    $1.MaxValue = NewIntVal($3)
    $$ = $1
  }
| sequence_opt CACHE INTEGRAL
  {
    $1.Cache = NewIntVal($3)
    $$ = $1
  }
| sequence_opt NO MINVALUE
  {
    $1.NoMinValue = NewBoolVal(true)
    $$ = $1
  }
| sequence_opt NO MAXVALUE
  {
    $1.NoMaxValue = NewBoolVal(true)
    $$ = $1
  }
| sequence_opt NO CYCLE
  {
    $1.NoCycle = NewBoolVal(true)
    $$ = $1
  }
| sequence_opt CYCLE
  {
    $1.Cycle = NewBoolVal(true)
    $$ = $1
  }
| sequence_opt AS column_type
  {
    $1.Type = $3.Type
    $$ = $1
  }
| sequence_opt OWNED BY NONE
  {
    $1.OwnedBy = "NONE"
    $$ = $1
  }
| sequence_opt OWNED BY table_id '.' reserved_sql_id
  {
    $1.OwnedBy = $4.Name + "." + $6.Name
    $$ = $1
  }

current_timestamp:
  CURRENT_TIMESTAMP length_opt
  {
    $$ = NewValArgWithOpt($1, $2)
  }
| CURRENT_TIMESTAMP '(' ')'
  {
    $$ = NewValArgWithOpt($1, nil)
  }
| CURRENT_TIME length_opt
  {
    $$ = NewValArgWithOpt($1, $2)
  }
| CURRENT_TIME '(' ')'
  {
    $$ = NewValArgWithOpt($1, nil)
  }
| CURRENT_DATE
  {
    $$ = NewValArgWithOpt($1, nil)
  }
| GETDATE '(' ')'
  {
    $$ = NewValArgWithOpt($1, nil)
  }

no_inherit_opt:
  {
    $$ = BoolVal(false)
  }
| NO INHERIT
  {
    $$ = BoolVal(true)
  }

domain_constraints_opt:
  {
    $$.defaultDef = nil
    $$.notNull = false
    $$.collation = ""
    $$.checks = nil
  }
| domain_constraints_opt domain_constraint
  {
    $$ = $1
    if $2.defaultDef != nil {
      $$.defaultDef = $2.defaultDef
    }
    if $2.notNull {
      $$.notNull = $2.notNull
    }
    if $2.collation != "" {
      $$.collation = $2.collation
    }
    if len($2.checks) > 0 {
      $$.checks = append($$.checks, $2.checks...)
    }
  }

domain_constraint:
  DEFAULT default_value_expression
  {
    $$.defaultDef = &DefaultDefinition{Expression: DefaultExpression{Expr: $2}}
    $$.notNull = false
    $$.collation = ""
    $$.checks = nil
  }
| NOT NULL
  {
    $$.defaultDef = nil
    $$.notNull = true
    $$.collation = ""
    $$.checks = nil
  }
| NULL
  {
    $$.defaultDef = nil
    $$.notNull = false
    $$.collation = ""
    $$.checks = nil
  }
| COLLATE collation_name
  {
    $$.defaultDef = nil
    $$.notNull = false
    $$.collation = $2
    $$.checks = nil
  }
| CHECK '(' expression ')'
  {
    $$.defaultDef = nil
    $$.notNull = false
    $$.collation = ""
    $$.checks = []*CheckDefinition{{Where: *NewWhere(WhereStr, $3)}}
  }
| CONSTRAINT sql_id CHECK '(' expression ')'
  {
    $$.defaultDef = nil
    $$.notNull = false
    $$.collation = ""
    $$.checks = []*CheckDefinition{{ConstraintName: $2, Where: *NewWhere(WhereStr, $5)}}
  }

/* Function-related grammar rules for PostgreSQL CREATE FUNCTION */
function_args_opt:
  {
    $$ = nil
  }
| function_args
  {
    $$ = $1
  }

function_args:
  function_arg
  {
    $$ = []FunctionArg{$1}
  }
| function_args ',' function_arg
  {
    $$ = append($1, $3)
  }

function_arg:
  function_arg_mode_opt sql_id column_type array_opt function_arg_default_opt
  {
    typeStr := $3.Type
    // The timezone flag is part of the type name, and the return type is
    // derived from it when RETURNS is omitted, so it must not be dropped.
    if $3.Timezone {
      typeStr += " with time zone"
    }
    if bool($4) {
      typeStr += "[]"
    }
    $$ = FunctionArg{
      Mode:    $1,
      Name:    $2,
      Type:    typeStr,
      Default: $5,
    }
  }
| function_arg_mode_opt column_type array_opt function_arg_default_opt
  {
    typeStr := $2.Type
    if $2.Timezone {
      typeStr += " with time zone"
    }
    if bool($3) {
      typeStr += "[]"
    }
    $$ = FunctionArg{
      Mode:    $1,
      Type:    typeStr,
      Default: $4,
    }
  }

function_arg_mode_opt:
  {
    $$ = ""
  }
| IN
  {
    $$ = "IN"
  }
| OUT
  {
    $$ = "OUT"
  }
| INOUT
  {
    $$ = "INOUT"
  }
| VARIADIC
  {
    $$ = "VARIADIC"
  }

function_arg_default_opt:
  {
    $$ = nil
  }
| DEFAULT expression
  {
    $$ = $2
  }
| '=' expression
  {
    $$ = $2
  }

/* PostgreSQL derives the return type from the OUT/INOUT parameters when RETURNS
   is omitted, so the clause is optional. */
returns_opt:
  {
    $$ = ""
  }
| RETURNS function_return_type
  {
    $$ = $2
  }

function_return_type:
  TRIGGER
  {
    $$ = "TRIGGER"
  }
| column_type array_opt
  {
    // Handle timestamp/time with time zone types
    if $1.Timezone {
      $$ = $1.Type + " with time zone"
    } else {
      $$ = $1.Type
    }
    if bool($2) {
      $$ += "[]"
    }
  }
| TABLE '(' function_table_columns ')'
  {
    $$ = "TABLE"
  }
| SETOF column_type array_opt
  {
    // Handle timestamp/time with time zone types in SETOF
    if $2.Timezone {
      $$ = "SETOF " + $2.Type + " with time zone"
    } else {
      $$ = "SETOF " + $2.Type
    }
    if bool($3) {
      $$ += "[]"
    }
  }

function_table_columns:
  function_table_column
| function_table_columns ',' function_table_column

function_table_column:
  sql_id column_type

function_options_opt:
  {
    $$ = nil
  }
| function_options
  {
    $$ = $1
  }

function_options:
  function_option
  {
    $$ = []string{$1}
  }
| function_options function_option
  {
    $$ = append($1, $2)
  }

function_option:
  IMMUTABLE
  {
    $$ = "IMMUTABLE"
  }
| STABLE
  {
    $$ = "STABLE"
  }
| VOLATILE
  {
    $$ = "VOLATILE"
  }
| STRICT
  {
    $$ = "STRICT"
  }
| CALLED ON NULL INPUT
  {
    $$ = "CALLED ON NULL INPUT"
  }
| RETURNS NULL ON NULL INPUT
  {
    $$ = "RETURNS NULL ON NULL INPUT"
  }
| SECURITY DEFINER
  {
    $$ = "SECURITY DEFINER"
  }
| SECURITY INVOKER
  {
    $$ = "SECURITY INVOKER"
  }
| LEAKPROOF
  {
    $$ = "LEAKPROOF"
  }
| PARALLEL SAFE
  {
    $$ = "PARALLEL SAFE"
  }
| PARALLEL UNSAFE
  {
    $$ = "PARALLEL UNSAFE"
  }
| PARALLEL RESTRICTED
  {
    $$ = "PARALLEL RESTRICTED"
  }
| COST INTEGRAL
  {
    $$ = "COST " + $2
  }
| COST FLOAT
  {
    $$ = "COST " + $2
  }
| ROWS INTEGRAL
  {
    $$ = "ROWS " + $2
  }
| ROWS FLOAT
  {
    $$ = "ROWS " + $2
  }
| SET sql_id '=' set_value_list
  {
    $$ = "SET " + $2.Name + " = " + $4
  }
| SET sql_id TO set_value_list
  {
    $$ = "SET " + $2.Name + " = " + $4
  }

set_value_list:
  set_value
  {
    $$ = $1
  }
| set_value_list ',' set_value
  {
    $$ = $1 + ", " + $3
  }

set_value:
  value_expression
  {
    $$ = String($1)
  }

character_cast_opt:
  /* empty */ %prec EMPTY_EXPR { $$ = nil }
| TYPECAST BPCHAR '(' INTEGRAL ')' character_cast_opt
  {
    if $6 != nil {
      $$ = $6
    } else {
      $$ = &ConvertType{Type: "character", Length: NewIntVal($4)}
    }
  }
| TYPECAST BPCHAR character_cast_opt
  {
    // Return the innermost type for chained casts like ::bpchar::text
    // The final cast in the chain is what matters
    if $3 != nil {
      $$ = $3
    } else {
      $$ = &ConvertType{Type: $2}
    }
  }
| TYPECAST ID '.' keyword_convert_type array_opt character_cast_opt
  {
    if $6 != nil {
      $$ = $6
    } else {
      t, err := qualifiedKeywordType(yylex, $2, $4)
      if err != nil {
        return abortParse(yylex, err.Error())
      }
      $$ = arrayCastType(t, $5)
    }
  }
| TYPECAST column_type array_opt character_cast_opt
  {
    // Return the innermost type for chained casts like ::varchar::text
    if $4 != nil {
      $$ = $4
    } else {
      // A type of pg_catalog is named as PostgreSQL writes it
      typeName := $2.Type
      if base, ok := strings.CutPrefix(typeName, "pg_catalog."); ok {
        typeName = PostgresTypeName(base)
      } else if !strings.Contains(typeName, ".") {
        typeName = PostgresTypeName(typeName)
      }
      // The time zone follows the precision, as in timestamp(3) with time zone
      timeZone := ""
      if base, ok := strings.CutSuffix(typeName, " with time zone"); ok {
        typeName, timeZone = base, " with time zone"
      }
      if $3 {
        typeName = typeName + "[]"
      }
      $$ = &ConvertType{Type: typeName, Length: $2.Length, Scale: $2.Scale, TimeZone: timeZone}
      if $$.Length == nil {
        // bit(n) keeps its length as a display width
        $$.Length = $2.DisplayWidth
      }
      if $2.Timezone {
        $$.TimeZone = " with time zone"
      }
    }
  }

numeric_type:
  int_type_spec
| float_type_spec
| double_type_spec
| decimal_type_spec
| money_type_spec

int_type_keyword:
  BIT
| TINYINT
| SMALLINT
| SMALLSERIAL
| MEDIUMINT
| INT
| INTEGER
| SERIAL
| BIGINT
| BIGSERIAL

int_type_spec:
  int_type_keyword length_opt
  {
    $$ = ColumnType{Type: $1, DisplayWidth: $2}
  }

float_type_keyword:
  REAL
| FLOAT_TYPE

float_type_spec:
  float_type_keyword float_length_opt
  {
    $$ = ColumnType{Type: $1}
    $$.Length = $2.Length
    $$.Scale = $2.Scale
  }

decimal_type_keyword:
  DECIMAL
| NUMERIC

// Type names usable in the PostgreSQL typed-literal syntax `<type> '<value>'`
// (e.g. numeric '1.5', int '1', boolean 'true'). Temporal types (date/time/
// timestamp/interval) have their own dedicated rules.
numeric_bool_literal_type:
  int_type_keyword
| float_type_keyword
| decimal_type_keyword
| DOUBLE PRECISION
  {
    $$ = $1 + " " + $2
  }
| BOOL
| BOOLEAN

decimal_type_spec:
  decimal_type_keyword decimal_length_opt
  {
    $$ = ColumnType{Type: $1}
    $$.Length = $2.Length
    $$.Scale = $2.Scale
  }

double_type_spec:
  DOUBLE precision_opt float_length_opt
  {
    $$ = ColumnType{Type: $1+$2}
    $$.Length = $3.Length
    $$.Scale = $3.Scale
  }

precision_opt:
  {
    $$ = ""
  }
| PRECISION
  {
    $$ = " " + $1
  }

float_length_opt:
  {
    $$ = LengthScaleOption{}
  }
| '(' INTEGRAL ',' INTEGRAL ')'
  {
    $$ = LengthScaleOption{
      Length: NewIntVal($2),
      Scale: NewIntVal($4),
    }
  }

decimal_length_opt:
  {
    $$ = LengthScaleOption{}
  }
| '(' INTEGRAL ')'
  {
    $$ = LengthScaleOption{
      Length: NewIntVal($2),
    }
  }
| '(' INTEGRAL ',' INTEGRAL ')'
  {
    $$ = LengthScaleOption{
      Length: NewIntVal($2),
      Scale: NewIntVal($4),
    }
  }

money_type_keyword:
  MONEY
| SMALLMONEY

money_type_spec:
  money_type_keyword
  {
    $$ = ColumnType{Type: $1}
  }

time_type:
  DATE
  {
    $$ = ColumnType{Type: $1}
  }
| TIME length_opt time_zone_opt
  {
    $$ = ColumnType{Type: $1, Length: $2, Timezone: $3}
  }
| TIMESTAMP length_opt time_zone_opt
  {
    $$ = ColumnType{Type: $1, Length: $2, Timezone: $3}
  }
| DATETIME length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }
| DATETIME2 length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }
| DATETIMEOFFSET length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }
| SMALLDATETIME
  {
    $$ = ColumnType{Type: $1}
  }
| YEAR length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }
| INTERVAL length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }

bool_type:
  BOOL
  {
    $$ = ColumnType{Type: $1}
  }
| BOOLEAN
  {
    $$ = ColumnType{Type: $1}
  }

char_type:
  CHAR length_opt charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Length: $2, Charset: $3, Collate: $4}
  }
| CHARACTER varying_opt length_opt charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1+$2, Length: $3, Charset: $4, Collate: $5}
  }
| VARCHAR max_length_opt charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Length: $2, Charset: $3, Collate: $4}
  }
| NCHAR length_opt charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Length: $2, Charset: $3, Collate: $4}
  }
| BIT VARYING length_opt
  {
    $$ = ColumnType{Type: $1 + " " + $2, Length: $3}
  }
| NVARCHAR max_length_opt charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Length: $2, Charset: $3, Collate: $4}
  }
| NTEXT
  {
    $$ = ColumnType{Type: $1}
  }
| BINARY length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }
| VARBINARY max_length_opt
  {
    $$ = ColumnType{Type: $1, Length: $2}
  }
| TEXT charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Charset: $2, Collate: $3}
  }
| TINYTEXT charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Charset: $2, Collate: $3}
  }
| MEDIUMTEXT charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Charset: $2, Collate: $3}
  }
| LONGTEXT charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Charset: $2, Collate: $3}
  }
| CITEXT charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, Charset: $2, Collate: $3}
  }
| BLOB
  {
    $$ = ColumnType{Type: $1}
  }
| TINYBLOB
  {
    $$ = ColumnType{Type: $1}
  }
| MEDIUMBLOB
  {
    $$ = ColumnType{Type: $1}
  }
| LONGBLOB
  {
    $$ = ColumnType{Type: $1}
  }
| JSON
  {
    $$ = ColumnType{Type: $1}
  }
| JSONB
  {
    $$ = ColumnType{Type: $1}
  }
| UUID
  {
    $$ = ColumnType{Type: $1}
  }
| UNIQUEIDENTIFIER
  {
    $$ = ColumnType{Type: $1}
  }
| TSRANGE
  {
    $$ = ColumnType{Type: $1}
  }
| TSTZRANGE
  {
    $$ = ColumnType{Type: $1}
  }
| INT4RANGE
  {
    $$ = ColumnType{Type: $1}
  }
| INT8RANGE
  {
    $$ = ColumnType{Type: $1}
  }
| NUMRANGE
  {
    $$ = ColumnType{Type: $1}
  }
| DATERANGE
  {
    $$ = ColumnType{Type: $1}
  }
| ENUM '(' enum_values ')' charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, EnumValues: $3, Charset: $5, Collate: $6, EnumBackslashEscapes: backslashEscapes(yylex)}
  }
// need set_values / SetValues ?
| SET '(' enum_values ')' charset_opt collate_opt
  {
    $$ = ColumnType{Type: $1, EnumValues: $3, Charset: $5, Collate: $6, EnumBackslashEscapes: backslashEscapes(yylex)}
  }

varying_opt:
  {
    $$ = ""
  }
| VARYING
  {
    $$ = " " + $1
  }

spatial_type:
  GEOMETRY
  {
    $$ = ColumnType{Type: $1}
  }
| GEOMETRY '(' type_modifier_list ')'
  {
    // PostGIS constrains a geometry column with a modifier that names a shape
    // and, optionally, an SRID: geometry(Point,4326).
    columnType, err := typeWithModifier(yylex, ColumnType{Type: $1}, $3)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = columnType
  }
| POINT
  {
    $$ = ColumnType{Type: $1}
  }
| LINESTRING
  {
    $$ = ColumnType{Type: $1}
  }
| POLYGON
  {
    $$ = ColumnType{Type: $1}
  }
| GEOMETRYCOLLECTION
  {
    $$ = ColumnType{Type: $1}
  }
| MULTIPOINT
  {
    $$ = ColumnType{Type: $1}
  }
| MULTILINESTRING
  {
    $$ = ColumnType{Type: $1}
  }
| MULTIPOLYGON
  {
    $$ = ColumnType{Type: $1}
  }
| VECTOR '(' INTEGRAL ')'
  {
    $$ = ColumnType{Type: $1, Length: NewIntVal($3)}
  }
| VECTOR
  {
    $$ = ColumnType{Type: $1}
  }

enum_values:
  STRING
  {
    $$ = make([]string, 0, 4)
    $$ = append($$, $1)
  }
| enum_values ',' STRING
  {
    $$ = append($1, $3)
  }

type_modifier_list:
  type_modifier
  {
    $$ = $1
  }
| type_modifier_list ',' type_modifier
  {
    $$ = $1 + "," + $3
  }

type_modifier:
  sql_id
  {
    // PostgreSQL downcases an unquoted identifier, and the pgquery parser
    // reports it downcased, so do the same here to keep both parsers in step.
    // A quoted one keeps its spelling, as PostgreSQL does.
    if $1.Quoted {
      $$ = $1.Name
    } else {
      $$ = strings.ToLower($1.Name)
    }
  }
| INTEGRAL
  {
    $$ = string($1)
  }
| spatial_keyword
  {
    // A shape name such as Point or MultiPolygon is a keyword of its own in this
    // grammar, so it does not reach the sql_id case above.
    $$ = strings.ToLower($1)
  }

spatial_keyword:
  GEOMETRY
| POINT
| LINESTRING
| POLYGON
| GEOMETRYCOLLECTION
| MULTIPOINT
| MULTILINESTRING
| MULTIPOLYGON

length_opt:
  {
    $$ = nil
  }
| '(' INTEGRAL ')'
  {
    $$ = NewIntVal($2)
  }

max_length_opt:
  {
    $$ = nil
  }
| '(' INTEGRAL ')'
  {
    $$ = NewIntVal($2)
  }
| '(' ID ')'
  {
    if !strings.EqualFold($2.Name, "max") {
      return abortParse(yylex, fmt.Sprintf("syntax error around '%s'", $2.Name))
    }
    $$ = newStrVal(yylex, $2.Name)
  }


time_zone_opt:
  %prec LOWER_THAN_WITH
  {
    $$ = BoolVal(false)
  }
| WITH TIME ZONE
  {
    $$ = BoolVal(true)
  }
| WITHOUT TIME ZONE
  {
    $$ = BoolVal(false)
  }

unsigned_opt:
  {
    $$ = BoolVal(false)
  }
| UNSIGNED
  {
    $$ = BoolVal(true)
  }

zero_fill_opt:
  {
    $$ = BoolVal(false)
  }
| ZEROFILL
  {
    $$ = BoolVal(true)
  }

array_opt:
  {
    $$ = BoolVal(false)
  }
| array_brackets
  {
    $$ = BoolVal(true)
  }
| ARRAY
  {
    $$ = BoolVal(true)
  }

/*
 * Unlike array_opt, this only accepts the ARRAY keyword, not array_brackets.
 * CAST(expr AS type ARRAY) is MySQL's multi-valued index syntax; CAST(expr
 * AS type[]) is a distinct PostgreSQL array cast that must keep going
 * through convert_type's existing `Type + "[]"` representation (see the
 * simple_convert_type/TYPECAST rules) instead of being folded into this
 * flag, or it would round-trip as "... ARRAY" and lose the "[]" spelling.
 */
cast_array_opt:
  {
    $$ = BoolVal(false)
  }
| ARRAY
  {
    $$ = BoolVal(true)
  }
| array_brackets
  {
    $$ = BoolVal(true)
  }

/* Handles [], [][], [][][], etc. - PostgreSQL treats all as equivalent */
array_brackets:
  '[' ']'
  {
    $$ = struct{}{}
  }
| array_brackets '[' ']'
  {
    $$ = struct{}{}
  }

charset_opt:
  {
    $$ = ""
  }
| CHARACTER SET ID
  {
    $$ = $3.Name
  }
| CHARACTER SET BINARY
  {
    $$ = $3
  }
| CHARSET ID
  {
    $$ = $2.Name
  }
| CHARSET BINARY
  {
    $$ = $2
  }

collate_opt:
  /* empty */ %prec LOWER_THAN_COLLATE
  {
    $$ = ""
  }
| BINARY
  {
    $$ = $1 // Set pseudo collation "binary" for BINARY attribute (deprecated in future MySQL versions)
  }
| COLLATE collation_name
  {
    $$ = $2
  }

// COLLATE right after a type that has no collate_opt of its own, e.g. SQL Server's sysname and ntext
type_collate_opt:
  /* empty */ %prec LOWER_THAN_COLLATE
  {
    $$ = ""
  }
| COLLATE collation_name
  {
    $$ = $2
  }

// PostgreSQL folds an unquoted collation name to lower case, and pg_catalog holds the built-in ones
// collate_after_constraints rejects COLLATE after other column constraints in SQL Server. It is
// reduced right after the collation's first name, before the parser reads ahead, so that the error
// points at that name.
collate_after_constraints:
  {
    if yylex.(*Tokenizer).mode == ParserModeMssql {
      return abortParse(yylex, "COLLATE must come right after the data type")
    }
  }

collation_name_qualified_opt:
  {
    $$ = ""
  }
| '.' ID
  {
    $$ = collationNamePart(yylex, $2)
  }

collation_name:
  ID
  {
    $$ = collationNamePart(yylex, $1)
  }
| ID '.' ID
  {
    $$ = collationNamePart(yylex, $1) + "." + collationNamePart(yylex, $3)
  }
| STRING
  {
    $$ = collationNamePart(yylex, NewIdent($1, true))
  }

index_definition:
  index_info '(' index_column_list ')' index_option_opt index_partition_opt
  {
    $$ = &IndexDefinition{Info: $1, Columns: $3, Options: $5, Partition: $6}
  }

index_option_opt:
  {
    $$ = []*IndexOption{}
  }
| index_option_list
  {
    $$ = $1
  }
| WITH '(' mssql_index_option_list ')'
  {
    $$ = $3
  }

index_option_list:
  index_option
  {
    $$ = []*IndexOption{$1}
  }
| index_option_list index_option
  {
    $$ = append($$, $2)
  }

mssql_index_option_list:
  index_option
  {
    $$ = []*IndexOption{$1}
  }
| mssql_index_option_list ',' index_option
  {
    $$ = append($$, $3)
  }

index_option:
  USING ID
  {
    $$ = &IndexOption{Name: $1, Value: newStrVal(yylex, $2.Name)}
  }
/* HASH is a reserved token (used by PARTITION BY HASH) but MariaDB allows it
 * inline as an index_type after USING, e.g. UNIQUE KEY k (k) USING HASH.
 * Without this rule, the lexer emits the HASH token instead of an ID and the
 * generic `USING ID` rule no longer matches. Regression introduced in #1036. */
| USING HASH
  {
    $$ = &IndexOption{Name: $1, Value: NewStrVal(strings.ToUpper($2))}
  }
| KEY_BLOCK_SIZE equal_opt INTEGRAL
  {
    // should not be string
    $$ = &IndexOption{Name: $1, Value: NewIntVal($3)}
  }
| COMMENT_KEYWORD STRING
  {
    $$ = &IndexOption{Name: $1, Value: newStrVal(yylex, $2)}
  }
| WITH PARSER sql_id
  {
    $$ = &IndexOption{Name: $2, Value: newStrVal(yylex, $3.Name)}
  }
| PAD_INDEX '=' on_off
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| FILLFACTOR '=' INTEGRAL
  {
    $$ = &IndexOption{Name: $1, Value: NewIntVal($3)}
  }
| FILLFACTOR '=' STRING
  {
    $$ = &IndexOption{Name: $1, Value: newStrVal(yylex, $3)}
  }
| IGNORE_DUP_KEY '=' on_off
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| STATISTICS_NORECOMPUTE '=' on_off
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| STATISTICS_INCREMENTAL '=' on_off
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| ALLOW_ROW_LOCKS '=' on_off
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| ALLOW_PAGE_LOCKS '=' on_off
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| DISTANCE '=' index_distance_option_value
  {
    $$ = &IndexOption{Name: $1, Value: $3}
  }
| M '=' INTEGRAL
  {
    $$ = &IndexOption{Name: $1, Value: NewIntVal($3)}
  }
| M '=' STRING
  {
    $$ = &IndexOption{Name: $1, Value: newStrVal(yylex, $3)}
  }
| ID '=' vector_option_value
  {
    id := strings.Trim(strings.ToLower($1.Name), "`")
    $$ = &IndexOption{Name: id, Value: $3}
  }
/* PostgreSQL index storage parameters with a word value, e.g. deduplicate_items = off as
 * pg_get_indexdef exports it */
| ID '=' reserved_sql_id
  {
    $$ = &IndexOption{Name: strings.ToLower($1.Name), Value: NewStrVal(strings.ToLower($3.Name))}
  }


equal_opt:
  /* empty */
  {
    $$ = ""
  }
| '='
  {
    $$ = $1
  }

on_off:
  ON
  {
    $$ = NewBoolSQLVal(true)
  }
| OFF
  {
    $$ = NewBoolSQLVal(false)
  }

index_distance_option_value:
  EUCLIDEAN
  {
    $$ = newStrVal(yylex, $1)
  }
| COSINE
  {
    $$ = newStrVal(yylex, $1)
  }

vector_option_value:
  index_distance_option_value
  {
    $$ = $1
  }
| INTEGRAL
  {
    $$ = NewIntVal($1)
  }
| STRING
  {
    $$ = newStrVal(yylex, $1)
  }

// for MSSQL
index_partition_opt:
  {
    $$ = nil
  }
| ON sql_id
  {
    $$ = &IndexPartition{Name: $2.Name}
  }
| ON sql_id '(' sql_id ')'
  {
    $$ = &IndexPartition{Name: $2.Name, Column: $4.Name}
  }

index_info:
  SPATIAL index_or_key ID
  {
    $$ = &IndexInfo{Type: $1 + " " + $2, Name: $3, Spatial: true, Unique: false}
  }
| FULLTEXT index_or_key ID
  {
    $$ = &IndexInfo{Type: $1 + " " + $2, Name: $3, Fulltext: true}
  }
| FULLTEXT ID
  {
    $$ = &IndexInfo{Type: $1, Name: $2, Fulltext: true}
  }
| VECTOR INDEX ID
  {
    $$ = &IndexInfo{Type: $1 + " " + $2, Name: $3, Vector: true}
  }
| VECTOR INDEX
  {
    $$ = &IndexInfo{Type: $1 + " " + $2, Name: NewIdent("", false), Vector: true}
  }
| VECTOR key_kw ID
  {
    $$ = &IndexInfo{Type: $1 + " " + $2, Name: $3, Vector: true}
  }
| UNIQUE index_or_key ID
  {
    $$ = &IndexInfo{Type: $1 + " " + $2, Name: $3, Unique: true}
  }
| UNIQUE ID
  {
    $$ = &IndexInfo{Type: $1, Name: $2, Unique: true}
  }
| UNIQUE INDEX
  {
    $$ = &IndexInfo{Type: $1, Name: NewIdent("", false), Unique: true}
  }
| index_or_key ID clustered_opt
  {
    $$ = &IndexInfo{Type: $1, Name: $2, Unique: false, Clustered: $3}
  }
| index_or_key ID UNIQUE clustered_opt
  {
    $$ = &IndexInfo{Type: $1, Name: $2, Unique: true, Clustered: $4}
  }

index_or_key:
  INDEX
  {
    $$ = $1
  }
| KEY
  {
    $$ = $1
  }

index_column_list_or_expression:
  index_column_list
  {
    $$ = IndexColumnsOrExpression{IndexCols: $1}
  }

index_column_list:
  index_column
  {
    $$ = []IndexColumn{$1}
  }
| index_column_list ',' index_column
  {
    $$ = append($$, $3)
  }

index_column:
  sql_id length_opt asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: $1, Length: $2, Direction: $3, NullsOrdering: $4}
  }
| non_reserved_keyword length_opt asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Length: $2, Direction: $3, NullsOrdering: $4}
  }
| col_name_keyword length_opt asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Length: $2, Direction: $3, NullsOrdering: $4}
  }
| type_func_name_keyword length_opt asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Length: $2, Direction: $3, NullsOrdering: $4}
  }
| sql_id COLLATE collation_name asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: $1, Collation: $3, Direction: $4, NullsOrdering: $5}
  }
| non_reserved_keyword COLLATE collation_name asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Collation: $3, Direction: $4, NullsOrdering: $5}
  }
| col_name_keyword COLLATE collation_name asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Collation: $3, Direction: $4, NullsOrdering: $5}
  }
| type_func_name_keyword COLLATE collation_name asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Collation: $3, Direction: $4, NullsOrdering: $5}
  }
| sql_id operator_class asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: $1, OperatorClass: $2, Direction: $3, NullsOrdering: $4}
  }
| non_reserved_keyword operator_class asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), OperatorClass: $2, Direction: $3, NullsOrdering: $4}
  }
| col_name_keyword operator_class asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), OperatorClass: $2, Direction: $3, NullsOrdering: $4}
  }
| type_func_name_keyword operator_class asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), OperatorClass: $2, Direction: $3, NullsOrdering: $4}
  }
| '(' expression ')' asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Expression: $2, Direction: $4, NullsOrdering: $5}
  }
| '(' expression ')' operator_class asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Expression: $2, OperatorClass: $4, Direction: $5, NullsOrdering: $6}
  }
| function_call_generic asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Expression: $1, Direction: $2, NullsOrdering: $3}
  }
| function_call_generic operator_class asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Expression: $1, OperatorClass: $2, Direction: $3, NullsOrdering: $4}
  }
| sql_id AT TIME ZONE value_expression asc_desc_opt nulls_ordering_opt %prec AT
  {
    $$ = IndexColumn{Expression: &AtTimeZoneExpr{Expr: &ColName{Name: $1}, Zone: $5}, Direction: $6, NullsOrdering: $7}
  }
| sql_id WITHOUT OVERLAPS
  {
    $$ = IndexColumn{Column: $1, WithoutOverlaps: true}
  }
| non_reserved_keyword WITHOUT OVERLAPS
  {
    $$ = IndexColumn{Column: NewIdent($1, false), WithoutOverlaps: true}
  }
| col_name_keyword WITHOUT OVERLAPS
  {
    $$ = IndexColumn{Column: NewIdent($1, false), WithoutOverlaps: true}
  }
| PERIOD length_opt asc_desc_opt nulls_ordering_opt
  {
    $$ = IndexColumn{Column: NewIdent($1, false), Length: $2, Direction: $3, NullsOrdering: $4}
  }
| PERIOD WITHOUT OVERLAPS
  {
    $$ = IndexColumn{Column: NewIdent($1, false), WithoutOverlaps: true}
  }
| type_func_name_keyword WITHOUT OVERLAPS
  {
    $$ = IndexColumn{Column: NewIdent($1, false), WithoutOverlaps: true}
  }

// https://www.postgresql.org/docs/9.5/brin-builtin-opclasses.html
operator_class:
  sql_id
  {
    $$ = $1.Name
  }

foreign_key_definition:
  foreign_key_without_options fk_defer_opts
  {
    $1.ConstraintOptions = $2.constraintOpts
    $1.NotForReplication = $2.notForReplication
    $$ = $1
  }
| foreign_key_without_options ON DELETE reference_option fk_defer_opts
  {
    $1.OnUpdate = NewIdent("", false)
    $1.OnDelete = $4
    $1.ConstraintOptions = $5.constraintOpts
    $1.NotForReplication = $5.notForReplication
    $$ = $1
  }
| foreign_key_without_options ON UPDATE reference_option fk_defer_opts
  {
    $1.OnUpdate = $4
    $1.OnDelete = NewIdent("", false)
    $1.ConstraintOptions = $5.constraintOpts
    $1.NotForReplication = $5.notForReplication
    $$ = $1
  }
| foreign_key_without_options ON DELETE reference_option ON UPDATE reference_option fk_defer_opts
  {
    $1.OnUpdate = $7
    $1.OnDelete = $4
    $1.ConstraintOptions = $8.constraintOpts
    $1.NotForReplication = $8.notForReplication
    $$ = $1
  }
| foreign_key_without_options ON UPDATE reference_option ON DELETE reference_option fk_defer_opts
  {
    $1.OnUpdate = $4
    $1.OnDelete = $7
    $1.ConstraintOptions = $8.constraintOpts
    $1.NotForReplication = $8.notForReplication
    $$ = $1
  }

foreign_key_without_options:
  CONSTRAINT sql_id_opt FOREIGN key_kw sql_id_opt '(' sql_id_list ')' REFERENCES table_name '(' sql_id_list ')' match_type_opt
  {
    $$ = &ForeignKeyDefinition{
      ConstraintName: $2,
      IndexName: $5,
      IndexColumns: $7,
      ReferenceName: $10,
      ReferenceColumns: $12,
      Match: $14,
    }
  }
/* For SQLite3 // SQLite Syntax: table-constraint https://www.sqlite.org/syntax/table-constraint.html */
| FOREIGN key_kw sql_id_opt '(' sql_id_list ')' REFERENCES table_name '(' sql_id_list ')' match_type_opt
  {
    $$ = &ForeignKeyDefinition{
      IndexName: $3,
      IndexColumns: $5,
      ReferenceName: $8,
      ReferenceColumns: $10,
      Match: $12,
    }
  }
/* PostgreSQL 18+ temporal FK: FOREIGN KEY (col, PERIOD range_col) REFERENCES ... (col, PERIOD range_col) */
| CONSTRAINT sql_id_opt FOREIGN key_kw sql_id_opt '(' sql_id_list ',' PERIOD reserved_sql_id ')' REFERENCES table_name '(' sql_id_list ',' PERIOD reserved_sql_id ')' match_type_opt
  {
    $$ = &ForeignKeyDefinition{
      ConstraintName: $2,
      IndexName: $5,
      IndexColumns: append($7, $10),
      ReferenceName: $13,
      ReferenceColumns: append($15, $18),
      Period: true,
      Match: $20,
    }
  }
| FOREIGN key_kw sql_id_opt '(' sql_id_list ',' PERIOD reserved_sql_id ')' REFERENCES table_name '(' sql_id_list ',' PERIOD reserved_sql_id ')' match_type_opt
  {
    $$ = &ForeignKeyDefinition{
      IndexName: $3,
      IndexColumns: append($5, $8),
      ReferenceName: $11,
      ReferenceColumns: append($13, $16),
      Period: true,
      Match: $18,
    }
  }

reference_option:
  RESTRICT
  {
    $$ = NewIdent("RESTRICT", false)
  }
| CASCADE
  {
    $$ = NewIdent("CASCADE", false)
  }
| SET NULL
  {
    $$ = NewIdent("SET NULL", false)
  }
| NO ACTION
  {
    $$ = NewIdent("NO ACTION", false)
  }
| SET DEFAULT
  {
    $$ = NewIdent("SET DEFAULT", false)
  }

match_type_opt:
  {
    $$ = Ident{}
  }
| MATCH FULL
  {
    $$ = NewIdent("MATCH FULL", false)
  }
| MATCH PARTIAL
  {
    $$ = NewIdent("MATCH PARTIAL", false)
  }
| MATCH SIMPLE
  {
    $$ = NewIdent("MATCH SIMPLE", false)
  }

primary_key_definition:
  CONSTRAINT sql_id PRIMARY key_kw clustered_opt '(' index_column_list ')' include_columns_opt index_option_opt index_partition_opt
  {
    $$ = &IndexDefinition{
      Info: &IndexInfo{Type: $3 + " " + $4, Name: $2, Primary: true, Unique: true, Clustered: $5},
      Columns: $7,
      Included: $9,
      Options: $10,
      Partition: $11,
    }
  }
/* For SQLite3 // SQLite Syntax: table-constraint https://www.sqlite.org/syntax/table-constraint.html */
| PRIMARY key_kw clustered_opt '(' index_column_list ')' include_columns_opt index_option_opt index_partition_opt
  {
    $$ = &IndexDefinition{
      Info: &IndexInfo{Type: $1 + " " + $2, Name: NewIdent("PRIMARY", false), Primary: true, Unique: true, Clustered: $3},
      Columns: $5,
      Included: $7,
      Options: $8,
      Partition: $9,
    }
  }

unique_definition:
  CONSTRAINT sql_id UNIQUE clustered_opt nulls_not_distinct_opt '(' index_column_list ')' include_columns_opt index_option_opt index_partition_opt deferrable_opt initially_deferred_opt
  {
    $$ = &IndexDefinition{
      Info: &IndexInfo{Type: $3, Name: $2, Primary: false, Unique: true, Clustered: $4},
      Columns: $7,
      NullsNotDistinct: bool($5),
      Included: $9,
      Options: $10,
      Partition: $11,
      ConstraintOptions: &ConstraintOptions{Deferrable: $12 != nil && bool(*$12), InitiallyDeferred: $13 != nil && bool(*$13)},
    }
  }
/* For PostgreSQL and SQLite3 */
| UNIQUE clustered_opt nulls_not_distinct_opt '(' index_column_list ')' include_columns_opt index_option_opt index_partition_opt deferrable_opt initially_deferred_opt
  {
    $$ = &IndexDefinition{
      Info: &IndexInfo{Type: $1, Primary: false, Unique: true, Clustered: $2},
      Columns: $5,
      NullsNotDistinct: bool($3),
      Included: $7,
      Options: $8,
      Partition: $9,
      ConstraintOptions: &ConstraintOptions{Deferrable: $10 != nil && bool(*$10), InitiallyDeferred: $11 != nil && bool(*$11)},
    }
  }

check_definition:
  CONSTRAINT sql_id CHECK '(' expression ')' no_inherit_opt
  {
    $$ = &CheckDefinition{
      ConstraintName: $2,
      Where: *NewWhere(WhereStr, $5),
      NoInherit: $7,
    }
  }
/* For SQLite3 // SQLite Syntax: table-options https://www.sqlite.org/syntax/table-options.html */
| CHECK '(' expression ')' no_inherit_opt
  {
    $$ = &CheckDefinition{
      Where: *NewWhere(WhereStr, $3),
      NoInherit: $5,
    }
  }

/* For SQL Server */
clustered_opt:
  {
    $$ = BoolVal(false)
  }
| CLUSTERED
  {
    $$ = BoolVal(true)
  }
| NONCLUSTERED
  {
    $$ = BoolVal(false)
  }

/* For SQL Server */
unique_clustered_opt:
  {
    $$ = []BoolVal { false, false }
  }
| CLUSTERED
  {
    $$ = []BoolVal { false, true }
  }
| NONCLUSTERED
  {
    $$ = []BoolVal { false, false }
  }
| UNIQUE
  {
    $$ = []BoolVal { true, false }
  }
| UNIQUE CLUSTERED
  {
    $$ = []BoolVal { true, true }
  }
| UNIQUE NONCLUSTERED
  {
    $$ = []BoolVal { true, false }
  }

/* For PostgreSQL and Aurora DSQL */
concurrently_opt:
  {
    $$ = byte(0) // no concurrency mode
  }
| CONCURRENTLY
  {
    $$ = byte(1) // PostgreSQL CONCURRENTLY
  }
| ASYNC
  {
    $$ = byte(2) // Aurora DSQL ASYNC
  }

/* For SQL Server */
nonclustered_columnstore:
  COLUMNSTORE {}
| NONCLUSTERED COLUMNSTORE {}

/* For SQL Server */
not_for_replication_opt:
  {
    $$ = BoolVal(false)
  }
| NOT FOR REPLICATION
  {
    $$ = BoolVal(true)
  }

/*
 * Constraint option rules without empty alternatives to avoid shift/reduce conflicts on NOT keyword.
 * Empty alternatives in deferrable/initially rules would create ambiguity when NOT appears,
 * since the parser cannot decide whether to reduce the empty production or shift NOT for
 * "NOT DEFERRABLE" / "NOT FOR REPLICATION".
 */

deferrable_clause:
  DEFERRABLE
  {
    $$ = NewBoolVal(true)
  }
| NOT DEFERRABLE
  {
    $$ = NewBoolVal(false)
  }

initially_clause:
  INITIALLY IMMEDIATE
  {
    $$ = NewBoolVal(false)
  }
| INITIALLY DEFERRED
  {
    $$ = NewBoolVal(true)
  }

deferrable_option:
  deferrable_clause
  {
    $$ = ConstraintOptions{Deferrable: bool(*$1), InitiallyDeferred: false}
  }
| deferrable_clause initially_clause
  {
    $$ = ConstraintOptions{Deferrable: bool(*$1), InitiallyDeferred: bool(*$2)}
  }
| initially_clause
  {
    // Per PostgreSQL, INITIALLY DEFERRED implies DEFERRABLE, INITIALLY IMMEDIATE implies NOT DEFERRABLE
    $$ = ConstraintOptions{Deferrable: bool(*$1), InitiallyDeferred: bool(*$1)}
  }

// CREATE CONSTRAINT TRIGGER's deferrable clause, unlike a table constraint's, is optional
// (defaults to NOT DEFERRABLE when omitted).
trigger_deferrable_opt:
  /* empty */
  {
    $$ = ConstraintOptions{Deferrable: false, InitiallyDeferred: false}
  }
| deferrable_option
  {
    $$ = $1
  }

fk_defer_opts:
  /* empty */
  {
    $$.constraintOpts = nil
    $$.notForReplication = false
  }
| deferrable_option
  {
    $$.constraintOpts = &ConstraintOptions{
      Deferrable:        $1.Deferrable,
      InitiallyDeferred: $1.InitiallyDeferred,
    }
    $$.notForReplication = false
  }
| NOT FOR REPLICATION
  {
    $$.constraintOpts = nil
    $$.notForReplication = true
  }
| deferrable_option NOT FOR REPLICATION
  {
    $$.constraintOpts = &ConstraintOptions{
      Deferrable:        $1.Deferrable,
      InitiallyDeferred: $1.InitiallyDeferred,
    }
    $$.notForReplication = true
  }

sql_id_opt:
  {
    $$ = NewIdent("", false)
  }
| sql_id
  {
    $$ = $1
  }

sql_id_list:
  reserved_sql_id
  {
    $$ = []Ident{$1}
  }
| sql_id_list ',' reserved_sql_id
  {
    $$ = append($1, $3)
  }

privilege:
  reserved_sql_id
  {
    $$ = NewPrivilege($1.Name, nil)
  }
/* USAGE etc. map to UNUSED; accept them as privilege names (GRANT USAGE ON SEQUENCE) */
| UNUSED
  {
    $$ = NewPrivilege($1, nil)
  }
/* Column-level privilege: GRANT SELECT (col1, col2) ON TABLE ... */
| reserved_sql_id '(' sql_id_list ')'
  {
    $$ = NewPrivilege($1.Name, $3)
  }
| ALL
  {
    $$ = NewPrivilege($1, nil)
  }
| ALL PRIVILEGES
  {
    $$ = NewPrivilege("ALL", nil)
  }
| REFERENCES
  {
    $$ = NewPrivilege($1, nil)
  }
| TRIGGER
  {
    $$ = NewPrivilege($1, nil)
  }
| TRUNCATE
  {
    $$ = NewPrivilege($1, nil)
  }

privilege_list:
  privilege
  {
    $$ = []Privilege{$1}
  }
| privilege_list ',' privilege
  {
    $$ = append($1, $3)
  }

/* For GRANT/REVOKE grantees - allows PUBLIC keyword */
grantee:
  sql_id
  {
    $$ = $1
  }
| PUBLIC
  {
    $$ = NewIdent($1, false)
  }

grantee_list:
  grantee
  {
    $$ = []Ident{$1}
  }
| grantee_list ',' grantee
  {
    $$ = append($1, $3)
  }

// rather than explicitly parsing the various keywords for table options,
// just accept any number of keywords, IDs, strings, numbers, and '='
table_option_list:
  /* STRICT/WITHOUT are non-reserved keywords, so after ')' they could also start
   * a "table_opt_name = value" option. Shift them as sqlite3_table_opt instead. */
  %prec LOWER_THAN_WITH
  {
    $$ = map[string]string{}
  }
| table_option_list table_opt_name '=' table_opt_value
  {
    $$ = $1
    $$[$2] = $4
  }
/* For SQLite3 // SQLite Syntax: table-options https://www.sqlite.org/syntax/table-options.html */
| sqlite3_table_opt
  {
    $$ = map[string]string{$1: ""}
  }
| table_option_list ',' sqlite3_table_opt
  {
    $$ = $1
    $$[$3] = ""
  }

sqlite3_table_opt:
  WITHOUT ROWID
  {
    $$ = "WITHOUT ROWID"
  }
| STRICT
  {
    $$ = "STRICT"
  }

table_opt_name:
  reserved_sql_id
  {
    $$ = $1.Name
  }
| table_opt_name reserved_sql_id
  {
    $$ = $1 + " " + $2.Name
  }
| table_opt_name CHARACTER SET
  {
    $$ = $1 + " " + "character set"
  }
| COMMENT_KEYWORD
  {
    $$ = $1
  }

table_opt_value:
  reserved_sql_id
  {
    $$ = $1.Name
  }
| STRING
  {
    $$ = QuoteString($1, backslashEscapes(yylex))
  }
| INTEGRAL
  {
    $$ = $1
  }

comment_opt:
  {
    setAllowComments(yylex, true)
  }
  comment_list
  {
    $$ = $2
    setAllowComments(yylex, false)
  }

comment_list:
  {
    $$ = nil
  }
| comment_list COMMENT
  {
    $$ = append($1, $2)
  }

union_op:
  UNION
  {
    $$ = UnionStr
  }
| UNION ALL
  {
    $$ = UnionAllStr
  }
| UNION DISTINCT
  {
    $$ = UnionDistinctStr
  }
| INTERSECT
  {
    $$ = IntersectStr
  }
| INTERSECT ALL
  {
    $$ = IntersectAllStr
  }
| EXCEPT
  {
    $$ = ExceptStr
  }
| EXCEPT ALL
  {
    $$ = ExceptAllStr
  }

cache_opt:
  {
    $$ = ""
  }
| SQL_NO_CACHE
  {
    $$ = SQLNoCacheStr
  }
| SQL_CACHE
  {
    $$ = SQLCacheStr
  }

distinct_opt:
  {
    $$ = nil
  }
| DISTINCT
  {
    $$ = &DistinctClause{}
  }
| DISTINCT ON '(' expression_list ')'
  {
    $$ = &DistinctClause{On: $4}
  }

group_concat_distinct_opt:
  {
    $$ = ""
  }
| DISTINCT
  {
    $$ = "distinct "
  }

straight_join_opt:
  {
    $$ = ""
  }
| STRAIGHT_JOIN
  {
    $$ = StraightJoinHint
  }

select_expression_list_opt:
  {
    $$ = nil
  }
| select_expression_list %prec LOWER_THAN_RPAREN
  {
    $$ = $1
  }

select_expression_list:
  select_expression
  {
    $$ = SelectExprs{$1}
  }
| select_expression_list ',' select_expression
  {
    $$ = append($$, $3)
  }

select_expression:
  '*'
  {
    $$ = &StarExpr{}
  }
| expression as_ci_opt
  {
    $$ = &AliasedExpr{Expr: $1, As: $2}
  }
| table_id '.' '*'
  {
    $$ = &StarExpr{TableName: TableName{Name: $1}}
  }
| table_id '.' reserved_table_id '.' '*'
  {
    $$ = &StarExpr{TableName: TableName{Schema: $1, Name: $3}}
  }

as_ci_opt:
  {
    $$ = Ident{}
  }
| col_alias
  {
    $$ = $1
  }
| AS col_label
  {
    $$ = $2
  }

// col_label: names allowed after AS, which include type and function names that PostgreSQL
// uses as default output names, as in "SELECT (1)::text AS text"
col_label:
  col_alias
| type_func_name_keyword
  {
    $$ = NewIdent($1, false)
  }
| TEXT
  {
    $$ = NewIdent($1, false)
  }
| INTERVAL
  {
    $$ = NewIdent($1, false)
  }

col_alias:
  sql_id
  {
    $$ = $1
  }
| STRING
  {
    $$ = NewIdent($1, false)
  }
| non_reserved_keyword
  {
    $$ = NewIdent($1, false)
  }
| col_name_keyword
  {
    $$ = NewIdent($1, false)
  }

over_expression:
  {
    $$ = nil
  }
| OVER '(' window_spec ')'
  {
    $$ = $3
  }

window_spec:
  /* empty */ %prec LOWER_THAN_RPAREN
  {
    $$ = &OverExpr{}
  }
| PARTITION BY partition_by_list %prec LOWER_THAN_RPAREN
  {
    $$ = &OverExpr{PartitionBy: $3}
  }
| ORDER BY order_list
  {
    $$ = &OverExpr{OrderBy: $3}
  }
| PARTITION BY partition_by_list ORDER BY order_list
  {
    $$ = &OverExpr{PartitionBy: $3, OrderBy: $6}
  }

from_opt:
  {
    $$ = TableExprs{}
  }
| FROM table_references
  {
    $$ = $2
  }

table_references:
  table_reference
  {
    $$ = TableExprs{$1}
  }
| table_references ',' table_reference
  {
    $$ = append($$, $3)
  }

table_reference:
  table_factor
| join_table

table_factor:
  aliased_table_name
  {
    $$ = $1
  }
| OPENJSON '(' select_expression_list ')' openjson_with_opt as_opt_id
  {
    $$ = &AliasedTableExpr{Expr: &OpenJSONTableExpr{Exprs: $3, With: $5}, As: $6}
  }
| STRING_SPLIT '(' select_expression_list ')' as_opt_id
  {
    $$ = &AliasedTableExpr{Expr: &FuncExpr{Name: NewIdent($1, false), Exprs: $3}, As: $5}
  }
| '(' VALUES tuple_list ')' AS col_alias '(' column_list ')'
  {
    $$ = &AliasedTableExpr{Expr: $3, As: $6, Columns: $8}
  }
| subquery as_opt table_id table_column_list_opt
  {
    $$ = &AliasedTableExpr{Expr:$1, As: $3, Columns: $4}
  }
| LATERAL subquery as_opt table_id table_column_list_opt
  {
    $$ = &AliasedTableExpr{Expr:$2, As: $4, Columns: $5, Lateral: true}
  }
| table_function with_ordinality_opt as_opt_id table_column_list_opt
  {
    expr, err := newTableFunctionExpr($1, $2, $3, $4, false)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = expr
  }
| LATERAL table_function with_ordinality_opt as_opt_id table_column_list_opt
  {
    expr, err := newTableFunctionExpr($2, $3, $4, $5, true)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = expr
  }
| '(' table_references ')'
  {
    $$ = &ParenTableExpr{Exprs: $2}
  }

with_ordinality_opt:
  {
    $$ = false
  }
| WITH_ORDINALITY ID
  {
    $$ = true
  }

table_column_list_opt:
  {
    $$ = nil
  }
| '(' column_list ')'
  {
    $$ = $2
  }

table_function:
  ID '(' select_expression_list_opt ')'
  {
    $$ = &FuncExpr{Name: $1, Exprs: $3}
  }
| table_id '.' reserved_table_id '(' select_expression_list_opt ')'
  {
    $$ = &FuncExpr{Qualifier: $1, Name: $3, Exprs: $5}
  }

openjson_with_opt:
  {
    $$ = nil
  }
| WITH '(' openjson_schema_list ')'
  {
    $$ = $3
  }

openjson_schema_list:
  openjson_schema_item
  {
    $$ = OpenJSONSchema{$1}
  }
| openjson_schema_list ',' openjson_schema_item
  {
    $$ = append($1, $3)
  }

openjson_schema_item:
  reserved_sql_id column_type STRING
  {
    $$ = &OpenJSONSchemaItem{Name: $1, Type: $2, Path: $3}
  }
| reserved_sql_id column_type STRING AS JSON
  {
    $$ = &OpenJSONSchemaItem{Name: $1, Type: $2, Path: $3, AsJSON: true}
  }
| reserved_sql_id column_type
  {
    $$ = &OpenJSONSchemaItem{Name: $1, Type: $2}
  }
| reserved_sql_id column_type AS JSON
  {
    $$ = &OpenJSONSchemaItem{Name: $1, Type: $2, AsJSON: true}
  }

table_hint_opt:
  {
    $$ = []string{}
  }
| WITH '(' table_hint_list ')'
  {
    $$ = $3
  }

table_hint_list:
  table_hint
  {
    $$ = []string{$1}
  }
| table_hint_list ',' table_hint
  {
    $$ = append($1, $3)
  }

table_hint:
  HOLDLOCK
  {
    $$ = $1
  }
| NOLOCK
  {
    $$ = $1
  }
| NOWAIT
  {
    $$ = $1
  }
| PAGLOCK
  {
    $$ = $1
  }
| ROWLOCK
  {
    $$ = $1
  }
| TABLOCK
  {
    $$ = $1
  }
| UPDLOCK
  {
    $$ = $1
  }
| READUNCOMMITTED
  {
    $$ = $1
  }

aliased_table_name:
  table_name as_opt_id index_hint_list table_hint_opt
  {
    $$ = &AliasedTableExpr{Expr:$1, As: $2, IndexHints: $3, TableHints: $4}
  }
| table_name PARTITION '(' partition_list ')' as_opt_id index_hint_list table_hint_opt
  {
    $$ = &AliasedTableExpr{Expr:$1, Partitions: $4, As: $6, IndexHints: $7, TableHints: $8}
  }

column_list:
  reserved_sql_id
  {
    $$ = Columns{$1}
  }
| column_list ',' reserved_sql_id
  {
    $$ = append($$, $3)
  }

partition_list:
  sql_id
  {
    $$ = Partitions{$1}
  }
| partition_list ',' sql_id
  {
    $$ = append($$, $3)
  }

// There is a grammar conflict here:
// 1: INSERT INTO a SELECT * FROM b JOIN c ON b.i = c.i
// 2: INSERT INTO a SELECT * FROM b JOIN c ON DUPLICATE KEY UPDATE a.i = 1
// When yacc encounters the ON clause, it cannot determine which way to
// resolve. The %prec override below makes the parser choose the
// first construct, which automatically makes the second construct a
// syntax error. This is the same behavior as MySQL.
join_table:
  table_reference inner_join table_factor join_condition_opt
  {
    $$ = &JoinTableExpr{LeftExpr: $1, Join: $2, RightExpr: $3, Condition: $4}
  }
| table_reference CROSS APPLY table_factor
  {
    $$ = &JoinTableExpr{LeftExpr: $1, Join: CrossApplyStr, RightExpr: $4}
  }
| table_reference OUTER APPLY table_factor
  {
    $$ = &JoinTableExpr{LeftExpr: $1, Join: OuterApplyStr, RightExpr: $4}
  }
| table_reference straight_join table_factor on_expression_opt
  {
    $$ = &JoinTableExpr{LeftExpr: $1, Join: $2, RightExpr: $3, Condition: $4}
  }
| table_reference outer_join table_reference join_condition
  {
    $$ = &JoinTableExpr{LeftExpr: $1, Join: $2, RightExpr: $3, Condition: $4}
  }
| table_reference natural_join table_factor
  {
    $$ = &JoinTableExpr{LeftExpr: $1, Join: $2, RightExpr: $3}
  }

join_condition:
  ON expression
  { $$ = JoinCondition{On: $2} }
| USING '(' column_list ')'
  { $$ = JoinCondition{Using: $3} }

join_condition_opt:
  %prec JOIN
  { $$ = JoinCondition{} }
| join_condition
  { $$ = $1 }

on_expression_opt:
  %prec JOIN
  { $$ = JoinCondition{} }
| ON expression
  { $$ = JoinCondition{On: $2} }

as_opt:
  { $$ = struct{}{} }
| AS
  { $$ = struct{}{} }

as_opt_id:
  {
    $$ = NewIdent("", false)
  }
| table_id
  {
    $$ = $1
  }
| AS table_id
  {
    $$ = $2
  }

inner_join:
  JOIN
  {
    $$ = JoinStr
  }
| INNER JOIN
  {
    $$ = JoinStr
  }
| CROSS JOIN
  {
    $$ = CrossJoinStr
  }

straight_join:
  STRAIGHT_JOIN
  {
    $$ = StraightJoinStr
  }

outer_join:
  LEFT JOIN
  {
    $$ = LeftJoinStr
  }
| LEFT OUTER JOIN
  {
    $$ = LeftJoinStr
  }
| RIGHT JOIN
  {
    $$ = RightJoinStr
  }
| RIGHT OUTER JOIN
  {
    $$ = RightJoinStr
  }

natural_join:
  NATURAL JOIN
  {
    $$ = NaturalJoinStr
  }
| NATURAL outer_join
  {
    if $2 == LeftJoinStr {
      $$ = NaturalLeftJoinStr
    } else {
      $$ = NaturalRightJoinStr
    }
  }

into_table_name:
  INTO table_name
  {
    $$ = $2
  }
| table_name
  {
    $$ = $1
  }

table_name:
  table_id
  {
    $$ = TableName{Name: $1}
  }
| table_id '.' reserved_table_id
  {
    $$ = TableName{Schema: $1, Name: $3}
  }

object_name:
  table_id
  {
    $$ = ObjectName{Name: $1}
  }
| table_id '.' reserved_table_id
  {
    $$ = ObjectName{Schema: $1, Name: $3}
  }

index_hint_list:
  {
    $$ = nil
  }
| index_hint_list index_hint
  {
    $$ = append($1, $2)
  }

index_hint:
  USE index_or_key index_hint_for_opt '(' index_hint_name_list_opt ')'
  {
    $$ = &IndexHint{Type: UseStr, For: $3, Indexes: $5}
  }
| IGNORE index_or_key index_hint_for_opt '(' index_hint_name_list ')'
  {
    $$ = &IndexHint{Type: IgnoreStr, For: $3, Indexes: $5}
  }
| FORCE index_or_key index_hint_for_opt '(' index_hint_name_list ')'
  {
    $$ = &IndexHint{Type: ForceStr, For: $3, Indexes: $5}
  }

index_hint_for_opt:
  {
    $$ = ""
  }
| FOR JOIN
  {
    $$ = "for join "
  }
| FOR ORDER BY
  {
    $$ = "for order by "
  }
| FOR GROUP BY
  {
    $$ = "for group by "
  }

index_hint_name_list_opt:
  {
    $$ = nil
  }
| index_hint_name_list
  {
    $$ = $1
  }

index_hint_name_list:
  index_hint_name
  {
    $$ = []Ident{$1}
  }
| index_hint_name_list ',' index_hint_name
  {
    $$ = append($1, $3)
  }

index_hint_name:
  reserved_sql_id
  {
    $$ = $1
  }
| PRIMARY
  {
    $$ = NewIdent("PRIMARY", false)
  }

where_expression_opt:
  {
    $$ = nil
  }
| WHERE expression
  {
    $$ = $2
  }

include_columns_opt:
  {
    $$ = nil
  }
| INCLUDE '(' column_list ')'
  {
    $$ = $3
  }

expression:
  condition %prec LOWER_THAN_RPAREN
  {
    $$ = $1
  }
| expression AND expression
  {
    $$ = &AndExpr{Left: $1, Right: $3}
  }
| expression OR expression
  {
    $$ = &OrExpr{Left: $1, Right: $3}
  }
| NOT expression
  {
    $$ = &NotExpr{Expr: $2}
  }
| expression IS is_suffix
  {
    $$ = &IsExpr{Operator: $3, Expr: $1}
  }
| expression IS DISTINCT FROM expression %prec IS
  {
    $$ = &ComparisonExpr{Left: $1, Operator: IsDistinctFromStr, Right: $5}
  }
| expression IS NOT DISTINCT FROM expression %prec IS
  {
    $$ = &ComparisonExpr{Left: $1, Operator: IsNotDistinctFromStr, Right: $6}
  }
| expression OVERLAPS expression %prec BETWEEN
  {
    $$ = &ComparisonExpr{Left: $1, Operator: OverlapsStr, Right: $3}
  }
| expression OUTPUT
  {
    $$ = &SuffixExpr{Expr: $1, Suffix: $2}
  }
| value_expression
  {
    $$ = $1
  }
| DEFAULT default_opt
  {
    $$ = &Default{ColName: $2}
  }

default_opt:
  /* empty */
  {
    $$ = ""
  }
| '(' ID ')'
  {
    $$ = $2.Name
  }

boolean_value:
  TRUE
  {
    $$ = BoolVal(true)
  }
| FALSE
  {
    $$ = BoolVal(false)
  }

condition:
  value_expression compare value_expression
  {
    $$ = &ComparisonExpr{Left: $1, Operator: $2, Right: $3}
  }
| value_expression compare ALL value_expression
  {
    $$ = &ComparisonExpr{Left: $1, Operator: $2, Right: $4, All: true}
  }
| value_expression compare ANY value_expression
  {
    $$ = &ComparisonExpr{Left: $1, Operator: $2, Right: $4, Any: true}
  }
| value_expression compare SOME value_expression
  {
    $$ = &ComparisonExpr{Left: $1, Operator: $2, Right: $4, Any: true}
  }
| value_expression IN col_tuple
  {
    $$ = &ComparisonExpr{Left: $1, Operator: InStr, Right: $3}
  }
| value_expression NOT IN col_tuple
  {
    $$ = &ComparisonExpr{Left: $1, Operator: NotInStr, Right: $4}
  }
| value_expression LIKE value_expression like_escape_opt
  {
    $$ = &ComparisonExpr{Left: $1, Operator: LikeStr, Right: $3, Escape: $4}
  }
| value_expression NOT LIKE value_expression like_escape_opt
  {
    $$ = &ComparisonExpr{Left: $1, Operator: NotLikeStr, Right: $4, Escape: $5}
  }
| value_expression REGEXP value_expression
  {
    $$ = &ComparisonExpr{Left: $1, Operator: RegexpStr, Right: $3}
  }
| value_expression NOT REGEXP value_expression
  {
    $$ = &ComparisonExpr{Left: $1, Operator: NotRegexpStr, Right: $4}
  }
| value_expression BETWEEN value_expression AND value_expression
  {
    $$ = &RangeCond{Left: $1, Operator: BetweenStr, From: $3, To: $5}
  }
| value_expression NOT BETWEEN value_expression AND value_expression
  {
    $$ = &RangeCond{Left: $1, Operator: NotBetweenStr, From: $4, To: $6}
  }
| EXISTS subquery
  {
    $$ = &ExistsExpr{Subquery: $2}
  }
/* For MSSQL */
| UPDATE '(' column_name ')'
  {
    $$ = &UpdateFuncExpr{Name: $3}
  }
| COLUMNS_UPDATED '(' ')'
  {
    $$ = &UpdateFuncExpr{Name: nil}
  }

is_suffix:
  NULL
  {
    $$ = IsNullStr
  }
| NOT NULL
  {
    $$ = IsNotNullStr
  }
| TRUE
  {
    $$ = IsTrueStr
  }
| NOT TRUE
  {
    $$ = IsNotTrueStr
  }
| FALSE
  {
    $$ = IsFalseStr
  }
| NOT FALSE
  {
    $$ = IsNotFalseStr
  }

compare:
  '='
  {
    $$ = EqualStr
  }
| '<'
  {
    $$ = LessThanStr
  }
| '>'
  {
    $$ = GreaterThanStr
  }
| LE
  {
    $$ = LessEqualStr
  }
| GE
  {
    $$ = GreaterEqualStr
  }
| NE
  {
    $$ = NotEqualStr
  }
| NULL_SAFE_EQUAL
  {
    $$ = NullSafeEqualStr
  }
| POSIX_REGEX
  {
    $$ = PosixRegexStr
  }
| POSIX_REGEX_CI
  {
    $$ = PosixRegexCiStr
  }
| POSIX_NOT_REGEX
  {
    $$ = PosixNotRegexStr
  }
| POSIX_NOT_REGEX_CI
  {
    $$ = PosixNotRegexCiStr
  }
| PATTERN_LIKE
  {
    $$ = LikeStr
  }
| PATTERN_ILIKE
  {
    $$ = ILikeStr
  }
| PATTERN_NOT_LIKE
  {
    $$ = NotLikeStr
  }
| PATTERN_NOT_ILIKE
  {
    $$ = NotILikeStr
  }

like_escape_opt:
  {
    $$ = nil
  }
| ESCAPE value_expression
  {
    $$ = $2
  }

col_tuple:
  row_tuple
  {
    $$ = $1
  }
| subquery
  {
    $$ = $1
  }
| LIST_ARG
  {
    $$ = ListArg($1)
  }

subquery:
  '(' select_statement ')'
  {
    $$ = &Subquery{$2}
  }

expression_list:
  expression
  {
    $$ = Exprs{$1}
  }
| expression_list ',' expression
  {
    $$ = append($1, $3)
  }

value_expression:
  value
  {
    $$ = $1
  }
| boolean_value
  {
    $$ = $1
  }
| column_name
  {
    $$ = $1
  }
| new_qualifier_column_name
  {
    $$ = $1
  }
| tuple_expression
  {
    $$ = $1
  }
| subquery
  {
    $$ = $1
  }
| value_expression '&' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: BitAndStr, Right: $3}
  }
| value_expression '|' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: BitOrStr, Right: $3}
  }
| value_expression '^' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: BitXorStr, Right: $3}
  }
| value_expression '+' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: PlusStr, Right: $3}
  }
| value_expression CONCAT value_expression
  {
    $$ = &ConcatExpr{Left: $1, Right: $3}
  }
| value_expression '-' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: MinusStr, Right: $3}
  }
| value_expression '*' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: MultStr, Right: $3}
  }
| value_expression '/' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: DivStr, Right: $3}
  }
| value_expression DIV value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: IntDivStr, Right: $3}
  }
| value_expression '%' value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: ModStr, Right: $3}
  }
| value_expression MOD value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: ModStr, Right: $3}
  }
| value_expression SHIFT_LEFT value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: ShiftLeftStr, Right: $3}
  }
| value_expression SHIFT_RIGHT value_expression
  {
    $$ = &BinaryExpr{Left: $1, Operator: ShiftRightStr, Right: $3}
  }
| value_expression CUSTOM_OP value_expression
  {
    // PostgreSQL user-defined operators
    // e.g., pgvector: <-> (L2), <=> (cosine), <#> (inner product), <+> (L1)
    $$ = &BinaryExpr{Left: $1, Operator: $2, Right: $3}
  }
| column_name JSON_EXTRACT_OP value
  {
    $$ = &BinaryExpr{Left: $1, Operator: JSONExtractOp, Right: $3}
  }
| column_name JSON_UNQUOTE_EXTRACT_OP value
  {
    $$ = &BinaryExpr{Left: $1, Operator: JSONUnquoteExtractOp, Right: $3}
  }
| value_expression COLLATE charset
  {
    $$ = &CollateExpr{Expr: $1, Charset: $3}
  }
| BINARY value_expression %prec UNARY
  {
    $$ = &UnaryExpr{Operator: BinaryStr, Expr: $2}
  }
| UNDERSCORE_BINARY value_expression %prec UNARY
  {
    $$ = &UnaryExpr{Operator: UBinaryStr, Expr: $2}
  }
| '+'  value_expression %prec UNARY
  {
    if num, ok := $2.(*SQLVal); ok && num.Type == IntVal {
      $$ = num
    } else {
      $$ = &UnaryExpr{Operator: UPlusStr, Expr: $2}
    }
  }
| '-'  value_expression %prec UNARY
  {
    if num, ok := $2.(*SQLVal); ok && num.Type == IntVal {
      // Handle double negative
      if num.Val[0] == '-' {
        num.Val = num.Val[1:]
        $$ = num
      } else {
        $$ = NewIntVal("-" + string(num.Val))
      }
    } else {
      $$ = &UnaryExpr{Operator: UMinusStr, Expr: $2}
    }
  }
| '~'  value_expression
  {
    $$ = &UnaryExpr{Operator: TildaStr, Expr: $2}
  }
| '!' value_expression %prec UNARY
  {
    $$ = &UnaryExpr{Operator: BangStr, Expr: $2}
  }
| INTERVAL value_expression
  {
    // This rule prevents the usage of INTERVAL
    // as a function. If support is needed for that,
    // we'll need to revisit this. The solution
    // will be non-trivial because of grammar conflicts.
    $$ = &IntervalExpr{Expr: $2}
  }
| INTERVAL value_expression interval_unit
  {
    // This rule prevents the usage of INTERVAL
    // as a function. If support is needed for that,
    // we'll need to revisit this. The solution
    // will be non-trivial because of grammar conflicts.
    $$ = &IntervalExpr{Expr: $2, Unit: $3}
  }
| typed_literal
  {
    $$ = $1
  }
| value_expression TYPECAST simple_convert_type array_opt
  {
    $$ = &CastExpr{Expr: $1, Type: arrayCastType($3, $4)}
  }
| value_expression TYPECAST DOUBLE PRECISION array_opt
  {
    t := "double precision"
    if $5 {
      t += "[]"
    }
    $$ = &CastExpr{Expr: $1, Type: &ConvertType{Type: t}}
  }
| value_expression TYPECAST TIMESTAMP WITH TIME ZONE
  {
    $$ = &CastExpr{Expr: $1, Type: &ConvertType{Type: "timestamp with time zone"}}
  }
| value_expression TYPECAST TIMESTAMP WITHOUT TIME ZONE
  {
    $$ = &CastExpr{Expr: $1, Type: &ConvertType{Type: "timestamp without time zone"}}
  }
| value_expression TYPECAST TIME WITH TIME ZONE
  {
    $$ = &CastExpr{Expr: $1, Type: &ConvertType{Type: "time with time zone"}}
  }
| value_expression TYPECAST TIME WITHOUT TIME ZONE
  {
    $$ = &CastExpr{Expr: $1, Type: &ConvertType{Type: "time without time zone"}}
  }
| value_expression AT TIME ZONE value_expression %prec AT
  {
    $$ = &AtTimeZoneExpr{Expr: $1, Zone: $5}
  }
| subquery '.' col_alias '(' expression_list ')'
  {
    $$ = &MethodCallExpr{Receiver: $1, Name: $3, Exprs: $5}
  }
| function_call_generic
| function_call_keyword
| function_call_nonkeyword
| function_call_conflict
| variadic_opt array_constructor
  {
    $$ = $2
  }
| CURRENT_USER
  {
    $$ = &ColName{Name: NewIdent($1, false)}
  }

/*
 * Regular function calls without special token or syntax, guaranteed to not
 * introduce side effects due to being a simple identifier
 */
function_call_generic:
  sql_id '(' ')'
  {
    $$ = &FuncExpr{Name: $1}
  }
| sql_id '(' DISTINCT select_expression_list ')'
  {
    $$ = &FuncExpr{Name: $1, Distinct: true, Exprs: $4}
  }
| sql_id '(' select_expression_list ')' WITHIN GROUP '(' ORDER BY order_list ')'
  {
    $$ = &FuncExpr{Name: $1, Exprs: $3, WithinGroup: $10}
  }
| sql_id '(' ')' WITHIN GROUP '(' ORDER BY order_list ')'
  {
    $$ = &FuncExpr{Name: $1, WithinGroup: $9}
  }
| sql_id '(' ')' OVER '(' window_spec ')'
  {
    $$ = &FuncExpr{Name: $1, Over: $6}
  }
| sql_id '(' select_expression_list ')' over_expression
  {
    $$ = &FuncExpr{Name: $1, Exprs: $3, Over: $5}
  }
| LAG '(' select_expression_list ')' over_expression
  {
    $$ = &FuncExpr{Name: NewIdent($1, false), Exprs: $3, Over: $5}
  }
| LEAD '(' select_expression_list ')' over_expression
  {
    $$ = &FuncExpr{Name: NewIdent($1, false), Exprs: $3, Over: $5}
  }
| table_id '.' reserved_sql_id '(' select_expression_list_opt ')'
  {
    $$ = &FuncExpr{Qualifier: $1, Name: $3, Exprs: $5}
  }

/*
 * Function calls using reserved keywords, with dedicated grammar rules
 * as a result
 */
function_call_keyword:
  LEFT '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("left", false), Exprs: $3}
  }
| RIGHT '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("right", false), Exprs: $3}
  }
| CONVERT '(' expression ',' convert_type ')'
  {
    $$ = &ConvertExpr{Expr: $3, Type: $5}
  }
// for MSSQL
| CONVERT '(' convert_type ',' expression ')'
  {
    $$ = &ConvertExpr{Action: Type1stStr, Type: $3, Expr: $5}
  }
| CONVERT '(' convert_type ',' expression ',' value_expression ')'
  {
    $$ = &ConvertExpr{Action: Type1stStr, Type: $3, Expr: $5, Style: $7}
   }
| CAST '(' expression AS convert_type cast_array_opt ')'
  {
    $5.Array = $6
    $$ = &ConvertExpr{Action: CastStr, Expr: $3, Type: $5}
  }
| CAST '(' expression AS named_convert_type array_opt ')'
  {
    if yylex.(*Tokenizer).mode != ParserModePostgres {
      return abortParse(yylex, "syntax error")
    }
    $$ = &ConvertExpr{Action: CastStr, Expr: $3, Type: arrayCastType($5, $6)}
  }
| TRY_CAST '(' expression AS convert_type ')'
  {
    $$ = &ConvertExpr{Action: TryCastStr, Expr: $3, Type: $5}
  }
| TRIM '(' expression FROM expression ')'
  {
    $$ = &TrimExpr{TrimChar: $3, String: $5}
  }
| TRIM '(' trim_direction FROM expression ')'
  {
    $$ = &TrimExpr{Direction: $3, String: $5}
  }
| TRIM '(' trim_direction expression FROM expression ')'
  {
    $$ = &TrimExpr{Direction: $3, TrimChar: $4, String: $6}
  }
| TRIM '(' expression ')'
  {
    $$ = &TrimExpr{String: $3}
  }
| CONVERT '(' expression USING charset ')'
  {
    $$ = &ConvertUsingExpr{Expr: $3, Type: $5}
  }
| SUBSTR '(' select_expression ',' value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: nil}
  }
| SUBSTR '(' select_expression ',' value_expression ',' value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: $7}
  }
| SUBSTR '(' select_expression FROM value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: nil}
  }
| SUBSTR '(' select_expression FROM value_expression FOR value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: $7}
  }
| SUBSTRING '(' select_expression ',' value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: nil}
  }
| SUBSTRING '(' select_expression ',' value_expression ',' value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: $7}
  }
| SUBSTRING '(' select_expression FROM value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: nil}
  }
| SUBSTRING '(' select_expression FROM value_expression FOR value_expression ')'
  {
    $$ = &SubstrExpr{Name: $3, From: $5, To: $7}
  }
| EXTRACT '(' extract_field FROM value_expression ')'
  {
    $$ = &ExtractExpr{Field: $3, Source: $5}
  }
| MATCH '(' select_expression_list ')' AGAINST '(' value_expression match_option ')'
  {
    $$ = &MatchExpr{Columns: $3, Expr: $7, Option: $8}
  }
| GROUP_CONCAT '(' group_concat_distinct_opt select_expression_list order_by_opt separator_opt ')'
  {
    $$ = &GroupConcatExpr{Distinct: $3, Exprs: $4, OrderBy: $5, Separator: $6}
  }
| CASE expression_opt when_expression_list else_expression_opt END
  {
    $$ = &CaseExpr{Expr: $2, Whens: $3, Else: $4}
  }
| VALUES '(' column_name ')'
  {
    $$ = &ValuesFuncExpr{Name: $3}
  }
/* SQL Server */
| NEXT VALUE FOR table_id
  {
    $$ = &NextSeqValExpr{SequenceName: $4}
  }
| UUID '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false)}
  }
| NOW '(' select_expression_list_opt ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false), Exprs: $3}
  }
| GETDATE '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false)}
  }
| DATE '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("date", false), Exprs: $3}
  }
| TIME '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("time", false), Exprs: $3}
  }
| TIMESTAMP '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("timestamp", false), Exprs: $3}
  }
// SQLite3: datetime(time-value, modifier, ...), where every argument is optional
| DATETIME '(' select_expression_list_opt ')'
  {
    $$ = &FuncExpr{Name: NewIdent("datetime", false), Exprs: $3}
  }
| YEAR '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("year", false), Exprs: $3}
  }

trim_direction:
  UNUSED
  {
    direction := strings.ToLower($1)
    switch direction {
    case "both", "leading", "trailing":
      $$ = direction
    default:
      return abortParse(yylex, fmt.Sprintf("invalid TRIM direction %q", $1))
    }
  }

/*
 * Function calls using non reserved keywords but with special syntax forms.
 * Dedicated grammar rules are needed because of the special syntax
 */
function_call_nonkeyword:
// for MSSQL
  CURRENT_TIMESTAMP
  {
    $$ = &ColName{Name: NewIdent($1, false)}
  }
| CURRENT_TIMESTAMP '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent("current_timestamp", false)}
  }
| UTC_TIMESTAMP func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("utc_timestamp", false)}
  }
| UTC_TIME func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("utc_time", false)}
  }
| UTC_DATE func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("utc_date", false)}
  }
// now
| LOCALTIME func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("localtime", false)}
  }
// now
| LOCALTIMESTAMP func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("localtimestamp", false)}
  }
// curdate
| CURRENT_DATE func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("current_date", false)}
  }
// curtime
| CURRENT_TIME func_datetime_precision_opt
  {
    $$ = &FuncExpr{Name: NewIdent("current_time", false)}
  }
| GETUTCDATE '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false)}
  }
| NEWID '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false)}
  }
| SYSUTCDATETIME '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false)}
  }
| NEWSEQUENTIALID '(' ')'
  {
    $$ = &FuncExpr{Name: NewIdent($1, false)}
  }
| TYPECAST simple_convert_type
  {
    $$ = &ConvertExpr{Type: $2}
  }

func_datetime_precision_opt:
/* empty */
| '(' ')'

/*
 * Function calls using non reserved keywords with *normal* syntax forms. Because
 * the names are non-reserved, they need a dedicated rule so as not to conflict
 */
function_call_conflict:
  IF '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("if", false), Exprs: $3}
  }
| DATABASE '(' select_expression_list_opt ')'
  {
    $$ = &FuncExpr{Name: NewIdent("database", false), Exprs: $3}
  }
| MOD '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("mod", false), Exprs: $3}
  }
| REPLACE '(' select_expression_list ')'
  {
    $$ = &FuncExpr{Name: NewIdent("replace", false), Exprs: $3}
  }
| ROW '(' expression_list ')'
  {
    // Normalize ROW() to ValTuple for consistent comparison
    // Both (a, b) and ROW(a, b) result in the same AST node
    $$ = ValTuple($3)
  }

extract_field:
  sql_id
  {
    if $1.Quoted {
      $$ = $1.Name
    } else {
      $$ = strings.ToLower($1.Name)
    }
  }
| YEAR
  {
    $$ = strings.ToLower($1)
  }

// YEAR is a reserved token; other units (day/hour/...) already lex as ID. Mirrors extract_field.
interval_unit:
  sql_id
  {
    $$ = $1.Name
  }
| YEAR
  {
    $$ = $1
  }

match_option:
  /* empty */
  {
    $$ = ""
  }
| IN BOOLEAN MODE
  {
    $$ = BooleanModeStr
  }
| IN NATURAL LANGUAGE MODE
  {
    $$ = NaturalLanguageModeStr
  }
| IN NATURAL LANGUAGE MODE WITH QUERY EXPANSION
  {
    $$ = NaturalLanguageModeWithQueryExpansionStr
  }
| WITH QUERY EXPANSION
  {
    $$ = QueryExpansionStr
  }

charset:
  ID
  {
    $$ = $1.Name
  }
| STRING
  {
    $$ = $1
  }

convert_type:
  BINARY length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| UNIQUEIDENTIFIER
  {
    $$ = &ConvertType{Type: $1}
  }
| CHAR length_opt charset_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2, Charset: $3, Operator: CharacterSetStr}
    if $2 == nil && yylex.(*Tokenizer).mode == ParserModePostgres {
      // char has a length of 1 in PostgreSQL, as in a cast written with ::
      $$ = withImplicitLength($$)
    }
  }
| CHAR length_opt ID
  {
    $$ = &ConvertType{Type: $1, Length: $2, Charset: $3.Name}
  }
| DATE
  {
    $$ = &ConvertType{Type: $1}
  }
| DATETIME length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| decimal_type_keyword decimal_length_opt
  {
    $$ = &ConvertType{Type: $1}
    $$.Length = $2.Length
    $$.Scale = $2.Scale
  }
| float_type_keyword float_length_opt
  {
    $$ = &ConvertType{Type: $1}
    $$.Length = $2.Length
    $$.Scale = $2.Scale
  }
| money_type_keyword
  {
    $$ = &ConvertType{Type: $1}
  }
| DOUBLE precision_opt float_length_opt
  {
    $$ = &ConvertType{Type: $1+$2}
    $$.Length = $3.Length
    $$.Scale = $3.Scale
  }
| JSON
  {
    $$ = &ConvertType{Type: $1}
  }
| JSONB
  {
    $$ = &ConvertType{Type: $1}
  }
| SIGNED
  {
    $$ = &ConvertType{Type: $1}
  }
| SIGNED INTEGER
  {
    $$ = &ConvertType{Type: $1}
  }
| TIME length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| UNSIGNED
  {
    $$ = &ConvertType{Type: $1}
  }
| UNSIGNED INTEGER
  {
    $$ = &ConvertType{Type: $1}
  }
| int_type_keyword length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
    if $2 == nil && strings.EqualFold($1, "bit") && yylex.(*Tokenizer).mode == ParserModePostgres {
      $$ = withImplicitLength($$)
    }
  }
| DATETIME2 length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| DATETIMEOFFSET length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| SMALLDATETIME
  {
    $$ = &ConvertType{Type: $1}
  }
| TEXT
  {
    $$ = &ConvertType{Type: $1}
  }
| VARCHAR max_length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| NCHAR length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| NTEXT
  {
    $$ = &ConvertType{Type: $1}
  }
| NVARCHAR max_length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }
| VARBINARY max_length_opt
  {
    $$ = &ConvertType{Type: $1, Length: $2}
  }

simple_convert_type:
  keyword_convert_type
| named_convert_type

// named_convert_type is a type written as a name rather than a keyword
named_convert_type:
  sql_id
  {
    $$ = &ConvertType{Type: castTypeName(yylex, $1)}
  }
| sql_id '(' INTEGRAL ')'
  {
    $$ = castTypeWithLength(castTypeName(yylex, $1), NewIntVal($3))
  }
| sql_id '.' sql_id
  {
    if IsPgCatalog($1) {
      $$ = &ConvertType{Type: castTypeName(yylex, $3)}
    } else {
      $$ = &ConvertType{Type: collationNamePart(yylex, $1) + "." + collationNamePart(yylex, $3)}
    }
  }
| sql_id '.' sql_id '(' INTEGRAL ')'
  {
    if IsPgCatalog($1) {
      $$ = castTypeWithLength(castTypeName(yylex, $3), NewIntVal($5))
    } else {
      $$ = &ConvertType{Type: collationNamePart(yylex, $1) + "." + collationNamePart(yylex, $3), Length: NewIntVal($5)}
    }
  }
| sql_id '.' keyword_convert_type
  {
    t, err := qualifiedKeywordType(yylex, $1, $3)
    if err != nil {
      return abortParse(yylex, err.Error())
    }
    $$ = t
  }

keyword_convert_type:
  BINARY
  {
    $$ = &ConvertType{Type: $1}
  }
| CHARACTER VARYING
  {
    $$ = &ConvertType{Type: $1+" "+$2}
  }
| BIT VARYING
  {
    $$ = &ConvertType{Type: $1+" "+$2}
  }
| BIT VARYING '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1+" "+$2, Length: NewIntVal($4)}
  }
| DATE
  {
    $$ = &ConvertType{Type: $1}
  }
| DATETIME
  {
    $$ = &ConvertType{Type: $1}
  }
| int_type_keyword
  {
    $$ = &ConvertType{Type: $1}
    // The keyword bit means bit(1)
    if strings.EqualFold($1, "bit") {
      $$ = withImplicitLength($$)
    }
  }
| bool_type
  {
    $$ = &ConvertType{Type: $1.Type}
  }
| TEXT
  {
    $$ = &ConvertType{Type: $1}
  }
| UUID
  {
    $$ = &ConvertType{Type: $1}
  }
| UNIQUEIDENTIFIER
  {
    $$ = &ConvertType{Type: $1}
  }
| NUMERIC
  {
    $$ = &ConvertType{Type: $1}
  }
| DECIMAL
  {
    $$ = &ConvertType{Type: $1}
  }
| NUMERIC '(' INTEGRAL ',' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3), Scale: NewIntVal($5)}
  }
| DECIMAL '(' INTEGRAL ',' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3), Scale: NewIntVal($5)}
  }
| VARCHAR
  {
    // Named as PostgreSQL stores it, so that it is compared like "character varying"
    $$ = &ConvertType{Type: "character varying"}
  }
| VARCHAR '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| CHARACTER VARYING '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1 + " " + $2, Length: NewIntVal($4)}
  }
| CHAR '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| BPCHAR
  {
    $$ = &ConvertType{Type: "bpchar"}
  }
| BPCHAR '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: "character", Length: NewIntVal($3)}
  }
| CHAR
  {
    $$ = withImplicitLength(&ConvertType{Type: $1})
  }
| CHARACTER '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| BIT '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| NUMERIC '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| DECIMAL '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| TIMESTAMP '(' INTEGRAL ')' time_zone_opt
  {
    ct := &ConvertType{Type: $1, Length: NewIntVal($3)}
    if bool($5) {
      ct.TimeZone = " with time zone"
    }
    $$ = ct
  }
| TIMESTAMP %prec LOWER_THAN_WITH
  {
    $$ = &ConvertType{Type: $1}
  }
| TIME '(' INTEGRAL ')' time_zone_opt
  {
    ct := &ConvertType{Type: $1, Length: NewIntVal($3)}
    if bool($5) {
      ct.TimeZone = " with time zone"
    }
    $$ = ct
  }
| TIME %prec LOWER_THAN_WITH
  {
    $$ = &ConvertType{Type: $1}
  }
| INTERVAL
  {
    $$ = &ConvertType{Type: $1}
  }
| REAL
  {
    $$ = &ConvertType{Type: $1}
  }
| FLOAT_TYPE
  {
    // Named as PostgreSQL stores it, so that it is compared like "double precision"
    $$ = &ConvertType{Type: "double precision"}
  }
| FLOAT_TYPE '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: postgresFloatTypeName($3)}
  }
| VECTOR '(' INTEGRAL ')'
  {
    $$ = &ConvertType{Type: $1, Length: NewIntVal($3)}
  }
| VECTOR
  {
    $$ = &ConvertType{Type: $1}
  }

expression_opt:
  /* empty */ %prec EMPTY_EXPR
  {
    $$ = nil
  }
| expression
  {
    $$ = $1
  }

separator_opt:
  {
    $$ = string("")
  }
| SEPARATOR STRING
  {
    $$ = " separator " + QuoteString($2, backslashEscapes(yylex))
  }

when_expression_list:
  when_expression
  {
    $$ = []*When{$1}
  }
| when_expression_list when_expression
  {
    $$ = append($1, $2)
  }

when_expression:
  WHEN expression THEN expression
  {
    $$ = &When{Cond: $2, Val: $4}
  }

when_expression_opt:
  { $$ = nil }
| WHEN expression
  { $$ = $2 }

else_expression_opt:
  {
    $$ = nil
  }
| ELSE expression
  {
    $$ = $2
  }

column_name:
  sql_id
  {
    $$ = &ColName{Name: $1}
  }
| non_reserved_keyword
  {
    $$ = &ColName{Name: NewIdent($1, false)}
  }
| VALUE
  {
    $$ = &ColName{Name: NewIdent("VALUE", false)}
  }
| PG_COMMENT
  {
    $$ = &ColName{Name: NewIdent($1, false)}
  }
| PG_KEY
  {
    $$ = &ColName{Name: NewIdent($1, false)}
  }
| table_id '.' reserved_sql_id
  {
    $$ = &ColName{Qualifier: TableName{Name: $1}, Name: $3}
  }
| table_id '.' reserved_table_id '.' reserved_sql_id
  {
    $$ = &ColName{Qualifier: TableName{Schema: $1, Name: $3}, Name: $5}
  }

new_qualifier_column_name:
  NEW '.' reserved_sql_id
  {
    $$ = &NewQualifierColName{Name: $3}
  }

value:
  STRING character_cast_opt
  {
    // Keep numeric/money/interval casts so normalize can fold them to match PG's
    // read-back ('1'::numeric); drop the rest as before.
    if $2 == nil {
      $$ = newStrVal(yylex, $1)
    } else {
      $$ = NewStringCast(newStrVal(yylex, $1), $2)
    }
  }
| UNICODE_STRING
  {
    $$ = newUnicodeStrVal(yylex, $1)
  }
// For MySQL
| sql_id STRING
  {
    // Ignoring _charset_name as a workaround
    $$ = newStrVal(yylex, $2)
  }
| HEX
  {
    $$ = NewHexVal($1)
  }
| BIT_LITERAL
  {
    $$ = NewBitVal($1)
  }
| INTEGRAL %prec LOWER_THAN_RPAREN
  {
    $$ = NewIntVal($1)
  }
| FLOAT
  {
    $$ = NewFloatVal($1)
  }
| HEXNUM
  {
    $$ = NewHexNum($1)
  }
| VALUE_ARG
  {
    $$ = NewValArg($1)
  }
| NULL
  {
    $$ = &NullVal{}
  }

int_value:
  INTEGRAL
  {
    $$ = $1
  }
| '-' INTEGRAL
  {
    $$ = "-" + $2
  }

column_opt:
  {}
| COLUMN
  {}

/* DEFAULT is the system default, which every supported PostgreSQL version also spells -1 */
statistics_target:
  int_value
| DEFAULT
  {
    $$ = "-1"
  }

group_by_opt:
  {
    $$ = nil
  }
| GROUP BY expression_list
  {
    $$ = $3
  }

having_opt:
  {
    $$ = nil
  }
| HAVING expression
  {
    $$ = $2
  }

partition_by_list:
  partition
  {
    $$ = PartitionBy{$1}
  }
| partition_by_list ',' partition
  {
    $$ = append($1, $3)
  }

partition:
  expression
  {
    $$ = &Partition{Expr: $1}
  }

order_by_opt:
  {
    $$ = nil
  }
| ORDER BY order_list
  {
    $$ = $3
  }

order_list:
  order
  {
    $$ = OrderBy{$1}
  }
| order_list ',' order
  {
    $$ = append($1, $3)
  }

order:
  expression asc_desc_opt
  {
    $$ = &Order{Expr: $1, Direction: $2}
  }

asc_desc_opt:
  {
    $$ = AscScr
  }
| ASC
  {
    $$ = AscScr
  }
| DESC
  {
    $$ = DescScr
  }

nulls_ordering_opt:
  {
    $$ = ""
  }
| NULLS FIRST
  {
    $$ = NullsFirst
  }
| NULLS LAST
  {
    $$ = NullsLast
  }

nulls_not_distinct_opt:
  {
    $$ = BoolVal(false)
  }
| NULLS NOT DISTINCT
  {
    $$ = BoolVal(true)
  }

limit_opt:
  {
    $$ = nil
  }
| LIMIT expression
  {
    $$ = &Limit{Rowcount: $2}
  }
| LIMIT expression ',' expression
  {
    $$ = &Limit{Offset: $2, Rowcount: $4}
  }
| LIMIT expression OFFSET expression
  {
    $$ = &Limit{Offset: $4, Rowcount: $2}
  }

lock_opt:
  {
    $$ = ""
  }
| FOR UPDATE
  {
    $$ = ForUpdateStr
  }
| LOCK IN SHARE MODE
  {
    $$ = ShareModeStr
  }
| FOR ID ID '(' STRING ')' ',' TYPE
  {
    $$ = " for xml path(" + String(newStrVal(yylex, $5)) + "), type"
  }
| FOR JSON ID
  {
    $$ = " for json path"
  }

// insert_data expands all combinations into a single rule.
// This avoids a shift/reduce conflict while encountering the
// following two possible constructs:
// insert into t1(a, b) (select * from t2)
// insert into t1(select * from t2)
// Because the rules are together, the parser can keep shifting
// the tokens until it disambiguates a as sql_id and select as keyword.
insert_data:
  VALUES tuple_list
  {
    $$ = &Insert{Rows: $2}
  }
| select_statement
  {
    $$ = &Insert{Rows: $1}
  }
| '(' select_statement ')'
  {
    // Drop the redundant parenthesis.
    $$ = &Insert{Rows: $2}
  }
| '(' ins_column_list ')' VALUES tuple_list
  {
    $$ = &Insert{Columns: $2, Rows: $5}
  }
| '(' ins_column_list ')' select_statement
  {
    $$ = &Insert{Columns: $2, Rows: $4}
  }
| '(' ins_column_list ')' '(' select_statement ')'
  {
    // Drop the redundant parenthesis.
    $$ = &Insert{Columns: $2, Rows: $5}
  }

ins_column_list:
  ins_column
  {
    $$ = Columns{$1}
  }
| ins_column_list ',' ins_column
  {
    $$ = append($1, $3)
  }

ins_column:
  sql_id
  {
    $$ = $1
  }
| sql_id '.' sql_id
  {
    $$ = $3
  }
| reserved_keyword
  {
    $$ = NewIdent($1, false)
  }
| non_reserved_keyword
  {
    $$ = NewIdent($1, false)
  }

on_dup_opt:
  {
    $$ = nil
  }
| ON DUPLICATE KEY UPDATE update_list
  {
    $$ = $5
  }

tuple_list:
  tuple_or_empty
  {
    $$ = Values{$1}
  }
| tuple_list ',' tuple_or_empty
  {
    $$ = append($1, $3)
  }

tuple_or_empty:
  row_tuple
  {
    $$ = $1
  }
| '(' ')'
  {
    $$ = ValTuple{}
  }

row_tuple:
  '(' expression_list ')'
  {
    $$ = ValTuple($2)
  }

tuple_expression:
  row_tuple
  {
    if len($1) == 1 {
      $$ = &ParenExpr{$1[0]}
    } else {
      $$ = $1
    }
  }

update_list:
  update_expression
  {
    $$ = UpdateExprs{$1}
  }
| update_list ',' update_expression
  {
    $$ = append($1, $3)
  }

update_expression:
  column_name '=' expression
  {
    $$ = &UpdateExpr{Name: $1, Expr: $3}
  }

set_list:
  set_expression
  {
    $$ = SetExprs{$1}
  }
| set_list ',' set_expression
  {
    $$ = append($1, $3)
  }

set_expression:
  reserved_sql_id '=' ON
  {
    $$ = &SetExpr{Name: $1, Expr: NewStrVal("on")}
  }
| reserved_sql_id '=' OFF
  {
    $$ = &SetExpr{Name: $1, Expr: NewStrVal("off")}
  }
| reserved_sql_id '=' expression
  {
    $$ = &SetExpr{Name: $1, Expr: $3}
  }
// PostgreSQL alternative syntax: SET name TO value
| reserved_sql_id TO ON
  {
    $$ = &SetExpr{Name: $1, Expr: NewStrVal("on")}
  }
| reserved_sql_id TO OFF
  {
    $$ = &SetExpr{Name: $1, Expr: NewStrVal("off")}
  }
| reserved_sql_id TO expression
  {
    $$ = &SetExpr{Name: $1, Expr: $3}
  }
// MySQL extension of triggers
| NEW '.' reserved_sql_id '=' expression
  {
    $$ = &SetExpr{Name: NewIdent("NEW." + $3.Name, false), Expr: $5}
  }
| charset_or_character_set charset_value collate_opt
  {
    $$ = &SetExpr{Name: NewIdent($1, false), Expr: $2}
  }

set_option_statement:
  set_bool_option_statement
  {
    $$ = $1
  }

set_bool_option_statement:
  SET bool_option_name_list on_off
  {
    $$ = &SetBoolOption{OptionNames: $2, Value: $3}
  }

charset_or_character_set:
  CHARSET
| CHARACTER SET
  {
    $$ = "charset"
  }
| NAMES

charset_value:
  sql_id
  {
    $$ = newStrVal(yylex, $1.Name)
  }
| STRING
  {
    $$ = newStrVal(yylex, $1)
  }
| DEFAULT
  {
    $$ = &Default{}
  }

if_not_exists_opt:
  %prec LOWER_THAN_IF
  { $$ = struct{}{} }
| IF NOT EXISTS
  { $$ = struct{}{} }

ignore_opt:
  { $$ = "" }
| IGNORE
  { $$ = IgnoreStr }

sql_id:
  ID
  {
    $$ = $1
  }

reserved_sql_id:
  sql_id
| CHARSET
  {
    $$ = NewIdent($1, false)
  }
| KEY_BLOCK_SIZE
  {
    $$ = NewIdent($1, false)
  }
| VALUE
  {
    $$ = NewIdent($1, false)
  }
| PG_COMMENT
  {
    $$ = NewIdent($1, false)
  }
| PG_KEY
  {
    $$ = NewIdent($1, false)
  }
| TEXT
  {
    $$ = NewIdent($1, false)
  }
| TINYTEXT
  {
    $$ = NewIdent($1, false)
  }
| MEDIUMTEXT
  {
    $$ = NewIdent($1, false)
  }
| LONGTEXT
  {
    $$ = NewIdent($1, false)
  }
| CITEXT
  {
    $$ = NewIdent($1, false)
  }
| reserved_keyword
  {
    $$ = NewIdent($1, false)
  }
| non_reserved_keyword
  {
    $$ = NewIdent($1, false)
  }

table_id:
  ID
  {
    $$ = $1
  }
| non_reserved_keyword
  {
    $$ = NewIdent($1, false)
  }
/* For SQLite3 https://www.sqlite.org/lang_keywords.html */
| STRING
  {
    $$ = NewIdent($1, false)
  }
/* For PostgreSQL. Allow UNUSED tokens as table-id https://www.postgresql.org/docs/current/sql-keywords-appendix.html */
| UNUSED
  {
    $$ = NewIdent($1, false)
  }
/* SEQUENCE is a real token (GRANT ... ON SEQUENCE) but PostgreSQL treats it as
   an unreserved keyword, so keep it usable as an identifier. */
| SEQUENCE
  {
    $$ = NewIdent($1, false)
  }

reserved_table_id:
  table_id
| reserved_keyword
  {
    $$ = NewIdent($1, false)
  }

// extension_name: identifiers that can be used as PostgreSQL extension names.
// This includes reserved_sql_id plus type-related keywords.
extension_name:
  reserved_sql_id
| STRING
  {
    $$ = NewIdent($1, false)
  }
| type_func_name_keyword
  {
    $$ = NewIdent($1, false)
  }

deferrable_opt:
  /* empty */
  {
    $$ = nil
  }
| deferrable_clause
  {
    $$ = $1
  }

initially_deferred_opt:
  /* empty */
  {
    $$ = nil
  }
| initially_clause
  {
    $$ = $1
  }

variadic_opt:
  /* empty */
  {
    $$ = BoolVal(false)
  }
| VARIADIC
  {
    $$ =BoolVal(true)
  }

/* For PostgreSQL. https://www.postgresql.org/docs/14/sql-expressions.html#SQL-SYNTAX-ARRAY-CONSTRUCTORS */
array_constructor:
  ARRAY '[' array_element_list ']'
  {
    $$ = &ArrayConstructor{Elements: $3}
  }

/* For PostgreSQL */
array_element_list:
  /* empty - allows ARRAY[] */
  {
    $$ = nil
  }
| value_expression
  {
    $$ = Exprs{$1}
  }
| array_element_list ',' value_expression
  {
    $$ = append($$, $3)
  }

bool_option_name_list:
  bool_option_name
  {
    $$ = []string{$1}
  }
| bool_option_name_list ',' bool_option_name
  {
    $$ = append($$, $3)
  }

bool_option_name:
  CONCAT_NULL_YIELDS_NULL
| CURSOR_CLOSE_ON_COMMIT
| QUOTED_IDENTIFIER
| ARITHABORT
| FMTONLY
| NOCOUNT
| NOEXEC
| NUMERIC_ROUNDABORT
| ANSI_DEFAULTS
| ANSI_NULL_DFLT_OFF
| ANSI_NULL_DFLT_ON
| ANSI_NULLS
| ANSI_PADDING
| ANSI_WARNINGS
| FORCEPLAN
| SHOWPLAN_ALL
| SHOWPLAN_TEXT
| SHOWPLAN_XML
| IMPLICIT_TRANSACTIONS
| REMOTE_PROC_TRANSACTIONS
| XACT_ABORT

/*
 * These are not all necessarily reserved in MySQL, but some are.
 *
 * These are more importantly reserved because they may conflict with our grammar.
 *
 * Sorted alphabetically
 */
reserved_keyword:
  ADD
| AFTER
| ALWAYS
| AND
| AS
| ASC
| AUTO_INCREMENT
| AUTO_RANDOM
| AUTOINCREMENT
| BEFORE
| BETWEEN
| BINARY
| BY
| CASE
| CLOSE
| CLUSTERED
| NONCLUSTERED
| COLLATE
| COLUMNS_UPDATED
| CONVERT
| CREATE
| CROSS
| CURRENT_DATE
| CURRENT_TIME
| CURRENT_TIMESTAMP
| CURSOR
| SUBSTR
| SUBSTRING
| DATABASE
| DATABASES
| DEALLOCATE
| DECLARE
| DEFAULT
| DELETE
| DESC
| DESCRIBE
| DISTINCT
| DIV
| DROP
| EACH
| ELSE
| END
| ESCAPE
| EXEC
| EXECUTE
| EXTRACT
| EXISTS
| EXPLAIN
| FALSE
| FETCH
| FIRST
| FOR
| FORCE
| FOREIGN
| FROM
| GENERATED
| GROUP
| HAVING
| HOLDLOCK
| IDENTITY
| IF
| IGNORE
| IN
| INCLUDE
| INNER
| INSERT
| INTERVAL
| INTO
| IS
| JOIN
| KEY
| LAST
| LATERAL
| LEFT
| LIKE
| LIMIT
| LOCALTIME
| LOCALTIMESTAMP
| LOCK
| MATCH
| MAXVALUE
| MOD
| NATURAL
| NEXT // next should be doable as non-reserved, but is not due to the special `select next num_val` query that the original parser supports
| NOLOCK
| NOT
| NOWAIT
| NULL
| ON
| ONLY
| OPEN
| OR
| ORDER
| OUTER
| OVERLAPS
| PAGLOCK
| PRIOR
| READUNCOMMITTED
| REGEXP
| RENAME
| REPLACE
| RETURN
| RIGHT
| ROW
| ROWLOCK
| SCHEMA
| SCROLL
| SELECT
| SEPARATOR
| SET
| SHOW
| STRAIGHT_JOIN
| TABLE
| TABLES
| TABLOCK
| THEN
| TO
| TRUE
| UNION
| UNIQUE
| UPDATE
| UPDLOCK
| USE
| USING
| UTC_DATE
| UTC_TIME
| UTC_TIMESTAMP
| VALUES
| WHEN
| WHERE
| WHILE
| WITH
| OFF

with_data_opt:
  {
    $$ = ""
  }
| WITH_DATA_OPTION NO DATA
  {
    $$ = "WITH NO DATA"
  }
| WITH_DATA_OPTION DATA
  {
    $$ = "WITH DATA"
  }

non_reserved_keyword:
  ACTION
| CALLED
| COST
| DATA
| DEFINER
| DISTANCE
| DOMAIN
| EXTENSION
| OWNER
| GEOMETRY
| GEOMETRYCOLLECTION
| INVOKER
| LEAKPROOF
| LINESTRING
| MULTILINESTRING
| MULTIPOINT
| MULTIPOLYGON
| PARALLEL
| POINT
| POLICY
| POLYGON
| PRAGMA
| RESTRICTED
| ROWS
| SAFE
| SQL
| STRICT
| TYPE
| STATEMENT
| STATUS
| UNSAFE
| VARIABLES
| WITHOUT
| ZONE
| LEVEL
| PRIVILEGES
| RECURSIVE
| RESTRICT
| CASCADE
| OPTION
| RANGE
| LIST
| HASH
| M
| INCREMENT
| LINEAR
| COLUMNS
| PARTITIONS
| PARTITION %prec LOWER_THAN_BY
| ENGINE
| MODE
| DO
| EVENT
| EVERY
| SCHEDULE
| COMPLETION
| PRESERVE
| ENABLE
| DISABLE
| REPLICA
| SLAVE
| STARTS
| ENDS
| TRIGGER
| INDEX
| NEWID
| NEWSEQUENTIALID
| GETUTCDATE
| SYSUTCDATETIME
| TRY_CAST
| OPENJSON
| STRING_SPLIT
| APPLY
| COLUMNSTORE
| PAD_INDEX
| IGNORE_DUP_KEY
| STATISTICS_NORECOMPUTE
| STATISTICS_INCREMENTAL
| ALLOW_ROW_LOCKS
| ALLOW_PAGE_LOCKS
| LANGUAGE
| UUID

// key_kw matches both KEY (default) and PG_KEY (PostgreSQL mode), so contexts
// like PRIMARY KEY / FOREIGN KEY / VECTOR KEY work in both dialects while
// PostgreSQL is free to lex bare `key` as a column name.
key_kw:
  KEY
  {
    $$ = $1
  }
| PG_KEY
  {
    $$ = $1
  }

// col_name_keyword: keywords that can be used as column names in index definitions.
// PostgreSQL allows these as unquoted identifiers in certain contexts.
// https://www.postgresql.org/docs/current/sql-keywords-appendix.html
col_name_keyword:
  DATE
| KEY
| PG_KEY
| PG_COMMENT
| TIME
| TIMESTAMP
| VALUE

// type_func_name_keyword: keywords that are type or function names.
// These can be used as identifiers in contexts like CREATE EXTENSION.
// Following PostgreSQL's keyword classification pattern.
type_func_name_keyword:
  ARRAY
| BIGINT
| BIGSERIAL
| BIT
| BLOB
| BOOL
| BPCHAR
| CHAR
| CHARACTER
| DATETIME
| DATETIME2
| DATETIMEOFFSET
| DATERANGE
| DECIMAL
| DOUBLE
| ENUM
| FLOAT_TYPE
| GETDATE
| INT
| INT4RANGE
| INT8RANGE
| INTEGER
| JSON
| JSONB
| LONGBLOB
| MEDIUMBLOB
| MEDIUMINT
| MONEY
| NCHAR
| NOW
| NTEXT
| NUMERIC
| NUMRANGE
| NVARCHAR
| REAL
| SERIAL
| SMALLDATETIME
| SMALLINT
| SMALLMONEY
| SMALLSERIAL
| TINYBLOB
| TINYINT
| TSRANGE
| TSTZRANGE
| VARBINARY
| VARCHAR
| VARYING
| VECTOR
| YEAR
