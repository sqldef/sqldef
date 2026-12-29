package postgres

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	pgquery "github.com/pganalyze/pg_query_go/v6"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
	go_pgquery "github.com/wasilibs/go-pgquery"
)

// validationError is an error that should not trigger fallback to the generic parser
type validationError struct {
	msg string
}

func (e validationError) Error() string {
	return e.msg
}

// PsqldefParserMode defines the parsing strategy for psqldef
type PsqldefParserMode int

const (
	// PsqldefParserModeAuto is the default migration mode that prefers the generic parser
	// but falls back to pgquery when needed. This mode helps with gradual migration:
	// 1. First tries generic parser on the full SQL
	// 2. If that fails, uses pgquery to split SQL into statements
	// 3. For each statement, tries to convert pgquery AST to generic AST
	// 4. If conversion fails for a statement, tries generic parser on that statement
	PsqldefParserModeAuto PsqldefParserMode = iota
	// PsqldefParserModePgquery uses only pgquery without any fallback to generic parser
	PsqldefParserModePgquery
	// PsqldefParserModeGeneric uses only the generic parser without any fallback to pgquery
	PsqldefParserModeGeneric
)

type PostgresParser struct {
	parser database.GenericParser
	mode   PsqldefParserMode
	// keepsCasts keeps the casts that are dropped where expressions are compared without PostgreSQL
	keepsCasts bool
}

func NewParser() PostgresParser {
	return NewParserWithMode(PsqldefParserModeAuto)
}

func NewParserWithMode(mode PsqldefParserMode) PostgresParser {
	if envParser := os.Getenv("PSQLDEF_PARSER"); envParser != "" {
		switch envParser {
		case "generic":
			mode = PsqldefParserModeGeneric
			slog.Debug("Using generic parser only mode (PSQLDEF_PARSER=generic)")
		case "pgquery":
			mode = PsqldefParserModePgquery
			slog.Debug("Using pgquery parser only mode (PSQLDEF_PARSER=pgquery)")
		}
	}
	return PostgresParser{
		parser: database.NewParser(parser.ParserModePostgres),
		mode:   mode,
	}
}

func (p PostgresParser) Parse(sql string) ([]database.DDLStatement, error) {
	// Workaround for comments (not needed?)
	//re := regexp.MustCompilePOSIX("^ *--.*")
	//sql = re.ReplaceAllString(sql, "")

	// If generic parser only mode is enabled, skip pgquery entirely
	if p.mode == PsqldefParserModeGeneric {
		return p.parser.Parse(sql)
	}

	// If pgquery only mode is enabled, skip generic parser entirely
	if p.mode == PsqldefParserModePgquery {
		return p.parsePgquery(sql)
	}

	// Auto mode: Try generic parser first for faster path and better error messages.
	// If generic parser succeeds, we're done. If it fails, fall back to pgquery
	// which can handle more PostgreSQL-specific syntax and provides statement splitting.
	statements, err := p.parser.Parse(sql)
	if err != nil {
		// Generic parser couldn't handle this SQL, use pgquery as fallback.
		// This is expected during the migration period as the generic parser
		// may not support all PostgreSQL features yet.
		slog.Warn("Generic parser failed on full SQL, using pgquery fallback", "error", err.Error())
		return p.parseWithPgquery(sql)
	}

	return statements, nil
}

// parsePgquery parses SQL using the pgquery parser
func (p PostgresParser) parsePgquery(sql string) ([]database.DDLStatement, error) {
	result, err := go_pgquery.Parse(sql)
	if err != nil {
		return nil, err
	}

	var statements []database.DDLStatement
	for _, rawStmt := range result.Stmts {
		var ddl string
		if rawStmt.StmtLen == 0 {
			ddl = sql[rawStmt.StmtLocation:]
		} else {
			ddl = sql[rawStmt.StmtLocation : rawStmt.StmtLocation+rawStmt.StmtLen]
		}
		ddl = strings.TrimSpace(ddl)

		// Attempt to convert pgquery AST to our generic AST format
		stmt, err := p.parseStmt(rawStmt.Stmt)
		if err != nil {
			// Check if this is a validation error (should not fallback)
			if _, ok := err.(validationError); ok {
				return nil, err
			}

			// In Auto mode, if we can't convert the pgquery AST to generic AST,
			// try parsing this individual statement with the generic parser directly.
			// This handles cases where the generic parser can parse the statement
			// but we haven't implemented the AST conversion from pgquery yet.
			var stmts []database.DDLStatement
			if p.mode == PsqldefParserModeAuto {
				slog.Debug("pgquery AST conversion failed, trying generic parser for this statement", "error", err.Error())
				stmts, err = p.parser.Parse(ddl)
			}
			if err != nil {
				return nil, err
			}

			statements = append(statements, stmts...)
			continue
		}

		// In Auto mode, an Ignore means pgquery has no AST conversion for this node
		// type (e.g. CREATE FUNCTION). The generic parser does support these, so retry
		// the single statement before keeping the Ignore. Without this the desired
		// schema silently loses the statement while the current schema (introspected
		// from the DB) keeps it, producing a destructive diff such as a spurious
		// DROP FUNCTION. Pgquery-only mode keeps the Ignore unchanged (PR #1116 intent).
		if _, isIgnore := stmt.(*parser.Ignore); isIgnore && p.mode == PsqldefParserModeAuto {
			stmts, retryErr := p.parser.Parse(ddl)
			if retryErr == nil {
				statements = append(statements, stmts...)
				continue
			}
			if _, isSequence := rawStmt.Stmt.Node.(*pgquery.Node_CreateSeqStmt); isSequence {
				return nil, retryErr
			}
			slog.Debug("generic parser also failed for Ignore-d statement, keeping Ignore", "error", retryErr.Error())
		}

		p.readGenerationSources(stmt, ddl)
		statements = append(statements, database.DDLStatement{
			DDL:       ddl,
			Statement: stmt,
		})
	}

	return statements, nil
}

// parseWithPgquery parses statements that the generic parser does not take. pgquery reads them all where
// it has to read more than generation expressions, since the parsers read some constraints differently
// and the other schema may have them in a form that needs the same one.
func (p PostgresParser) parseWithPgquery(sql string) ([]database.DDLStatement, error) {
	if statements, ok := p.parseEachStatement(sql, p.parseGenerationExpressionsApart); ok {
		return statements, nil
	}
	statements, err := p.parsePgquery(sql)
	if err == nil {
		return statements, nil
	}
	// Neither parser takes them all, as pgquery has no VIRTUAL
	if statements, ok := p.parseEachStatement(sql, func(statement string) ([]database.DDLStatement, error) {
		if statements, err := p.parseGenerationExpressionsApart(statement); err == nil {
			return statements, nil
		}
		return p.parsePgquery(statement)
	}); ok {
		return statements, nil
	}
	return nil, err
}

// parseEachStatement parses statements with the generic parser, and with another function those that it
// does not take
func (p PostgresParser) parseEachStatement(sql string, fallback func(statement string) ([]database.DDLStatement, error)) ([]database.DDLStatement, bool) {
	scanned, err := go_pgquery.Scan(sql)
	if err != nil {
		return nil, false
	}
	var statements []database.DDLStatement
	parse := func(statement string) bool {
		parsed, err := p.parser.Parse(statement)
		if err != nil {
			parsed, err = fallback(statement)
		}
		if err != nil {
			return false
		}
		statements = append(statements, parsed...)
		return true
	}
	start, atomic := 0, false
	for _, token := range scanned.Tokens {
		if token.Token == pgquery.Token_ATOMIC {
			atomic = true
		}
		if token.Token != pgquery.Token_ASCII_59 {
			continue
		}
		if parse(sql[start:token.Start]) {
			start, atomic = int(token.End), false
		} else if !atomic {
			// Only the body of a function with BEGIN ATOMIC has semicolons of its own
			return nil, false
		}
	}
	return statements, parse(sql[start:])
}

// generationExpressionRanges returns where the generation expressions of a CREATE TABLE start and end
func generationExpressionRanges(statement string) ([][2]int, error) {
	scanned, err := go_pgquery.Scan(statement)
	if err != nil {
		return nil, err
	}
	tokens := scanned.Tokens
	var ranges [][2]int
	for i := 3; i < len(tokens); i++ {
		if tokens[i-3].Token != pgquery.Token_GENERATED || tokens[i-2].Token != pgquery.Token_ALWAYS || tokens[i-1].Token != pgquery.Token_AS || tokens[i].Token != pgquery.Token_ASCII_40 {
			continue
		}
		start := int(tokens[i].End)
		for depth := 1; depth > 0; {
			i++
			if i == len(tokens) {
				return nil, errors.New("unclosed generation expression")
			}
			switch tokens[i].Token {
			case pgquery.Token_ASCII_40:
				depth++
			case pgquery.Token_ASCII_41:
				depth--
			}
		}
		ranges = append(ranges, [2]int{start, int(tokens[i].Start)})
	}
	return ranges, nil
}

// readGenerationSources gives the generated columns that pgquery has read their expressions as written, as
// the conversion of its tree loses some of them, such as the fields of an interval
func (p PostgresParser) readGenerationSources(stmt parser.Statement, statement string) {
	ddl, ok := stmt.(*parser.DDL)
	if !ok || ddl.TableSpec == nil {
		return
	}
	var generated []*parser.GeneratedColumn
	for _, column := range ddl.TableSpec.Columns {
		if column.Type.Generated != nil {
			generated = append(generated, column.Type.Generated)
		}
	}
	ranges, err := generationExpressionRanges(statement)
	if err != nil || len(ranges) != len(generated) {
		return
	}
	for i, span := range ranges {
		generated[i].Source = strings.TrimSpace(statement[span[0]:span[1]])
		if expr, err := p.parseGenerationExpression(generated[i].Source); err == nil {
			generated[i].Expr = expr
		}
	}
}

// parseGenerationExpressionsApart parses a CREATE TABLE with the generic parser but for the generation
// expressions that it does not take, so that pgquery does not read the rest of the table
func (p PostgresParser) parseGenerationExpressionsApart(statement string) ([]database.DDLStatement, error) {
	ranges, err := generationExpressionRanges(statement)
	if err != nil {
		return nil, err
	}
	var expressions []parser.Expr
	var sources []string
	var rest strings.Builder
	copied := 0
	for _, span := range ranges {
		start, end := span[0], span[1]
		expr, err := p.parseGenerationExpression(statement[start:end])
		if err != nil {
			return nil, err
		}
		expressions = append(expressions, expr)
		sources = append(sources, strings.TrimSpace(statement[start:end]))
		rest.WriteString(statement[copied:start])
		rest.WriteString("NULL")
		copied = end
	}
	if len(expressions) == 0 {
		return nil, errors.New("no generation expression")
	}
	rest.WriteString(statement[copied:])
	statements, err := p.parser.Parse(rest.String())
	if err != nil {
		return nil, err
	}
	if len(statements) != 1 {
		return nil, errors.New("not a single statement")
	}
	ddl, ok := statements[0].Statement.(*parser.DDL)
	if !ok || ddl.TableSpec == nil {
		return nil, errors.New("not a CREATE TABLE")
	}
	for _, column := range ddl.TableSpec.Columns {
		if column.Type.Generated != nil {
			if len(expressions) == 0 {
				return nil, errors.New("a generation expression is missing")
			}
			column.Type.Generated.Expr, column.Type.Generated.Source = expressions[0], sources[0]
			expressions, sources = expressions[1:], sources[1:]
		}
	}
	if len(expressions) > 0 {
		return nil, errors.New("a generation expression has no column")
	}
	statements[0].DDL = strings.TrimSpace(statement)
	return statements, nil
}

func (p PostgresParser) parseGenerationExpression(expression string) (parser.Expr, error) {
	statements, err := p.parser.Parse("CREATE TABLE t (c text GENERATED ALWAYS AS (" + expression + ") STORED)")
	if err == nil {
		return statements[0].Statement.(*parser.DDL).TableSpec.Columns[0].Type.Generated.Expr, nil
	}
	result, err := go_pgquery.Parse("SELECT (" + expression + "\n)")
	if err != nil {
		return nil, err
	}
	p.keepsCasts = true
	return p.parseExpr(result.Stmts[0].Stmt.GetSelectStmt().TargetList[0].GetResTarget().Val)
}

// precedence returns how tightly the operator of an expression binds in PostgreSQL
func precedence(expr parser.Expr) int {
	operator := func(op string) int {
		switch op {
		case "<", ">", "=", "<=", ">=", "<>", "!=":
			return 5
		// ~~, which LIKE is parsed as, is written as the operator, which binds like any other one
		case "in", "not in":
			return 6
		case "+", "-":
			return 8
		case "*", "/", "%":
			return 9
		case "^":
			return 10
		}
		return 7
	}
	switch e := expr.(type) {
	case *parser.OrExpr:
		return 1
	case *parser.AndExpr:
		return 2
	case *parser.NotExpr:
		return 3
	case *parser.IsExpr:
		return 4
	case *parser.ComparisonExpr:
		return operator(e.Operator)
	case *parser.UnaryExpr:
		if e.Operator == "-" || e.Operator == "+" {
			return 12
		}
		return 7
	}
	return 100
}

// operand returns an operand with the parentheses that pgquery drops, where it binds less tightly
// than the operator needs
func operand(expr parser.Expr, needed int) parser.Expr {
	if precedence(expr) < needed {
		return &parser.ParenExpr{Expr: expr}
	}
	return expr
}

func (p PostgresParser) parseStmt(node *pgquery.Node) (parser.Statement, error) {
	switch stmt := node.Node.(type) {
	case *pgquery.Node_CreateStmt:
		return p.parseCreateStmt(stmt.CreateStmt)
	case *pgquery.Node_IndexStmt:
		return p.parseIndexStmt(stmt.IndexStmt)
	case *pgquery.Node_ViewStmt:
		return p.parseViewStmt(stmt.ViewStmt)
	case *pgquery.Node_CommentStmt:
		return p.parseCommentStmt(stmt.CommentStmt)
	case *pgquery.Node_CreateExtensionStmt:
		return p.parseExtensionStmt(stmt.CreateExtensionStmt)
	case *pgquery.Node_AlterTableStmt:
		return p.parseAlterTableStmt(stmt.AlterTableStmt)
	case *pgquery.Node_CreateSchemaStmt:
		return p.parseCreateSchemaStmt(stmt.CreateSchemaStmt)
	case *pgquery.Node_CreatePolicyStmt:
		return p.parseCreatePolicyStmt(stmt.CreatePolicyStmt)
	case *pgquery.Node_GrantStmt:
		return p.parseGrantStmt(stmt.GrantStmt)
	case *pgquery.Node_CreateFunctionStmt, *pgquery.Node_CreateSeqStmt:
		// The pgquery parser ignores functions and sequences.
		return &parser.Ignore{}, nil
	default:
		return nil, fmt.Errorf("unknown node in parseStmt: %#v", stmt)
	}
}

func (p PostgresParser) parseCreateStmt(stmt *pgquery.CreateStmt) (parser.Statement, error) {
	if stmt.Constraints != nil {
		return nil, fmt.Errorf("unhandled node in parseCreateStmt: %#v", stmt)
	}

	tableName, err := p.parseTableName(stmt.Relation)
	if err != nil {
		return nil, err
	}

	var columns []*parser.ColumnDefinition
	var indexes []*parser.IndexDefinition
	var foreignKeys []*parser.ForeignKeyDefinition
	var checks []*parser.CheckDefinition
	var exclusions []*parser.ExclusionDefinition
	for _, elt := range stmt.TableElts {
		switch node := elt.Node.(type) {
		case *pgquery.Node_ColumnDef:
			column, foreignKey, err := p.parseColumnDef(node.ColumnDef, tableName)
			if err != nil {
				return nil, err
			}
			columns = append(columns, column)
			if foreignKey != nil {
				foreignKeys = append(foreignKeys, foreignKey)
			}
		case *pgquery.Node_Constraint:
			var indexCols []parser.IndexColumn
			for _, key := range node.Constraint.Keys {
				indexCol := parser.IndexColumn{
					Column:    database.NewIdentWithQuoteDetected(key.Node.(*pgquery.Node_String_).String_.Sval),
					Direction: "asc",
				}
				indexCols = append(indexCols, indexCol)
			}
			switch node.Constraint.Contype {
			case pgquery.ConstrType_CONSTR_PRIMARY:
				index := &parser.IndexDefinition{
					Info: &parser.IndexInfo{
						Type:      "primary key",
						Name:      database.NewIdentWithQuoteDetected(node.Constraint.Conname),
						Unique:    true,
						Primary:   true,
						Clustered: true,
					},
					Columns: indexCols,
					Options: []*parser.IndexOption{},
				}
				indexes = append(indexes, index)
			case pgquery.ConstrType_CONSTR_UNIQUE:
				index := &parser.IndexDefinition{
					Info: &parser.IndexInfo{
						Type:   "UNIQUE",
						Name:   database.NewIdentWithQuoteDetected(node.Constraint.Conname),
						Unique: true,
					},
					Columns:          indexCols,
					Options:          []*parser.IndexOption{},
					NullsNotDistinct: node.Constraint.NullsNotDistinct,
					ConstraintOptions: &parser.ConstraintOptions{
						Deferrable:        node.Constraint.Deferrable,
						InitiallyDeferred: node.Constraint.Initdeferred,
					},
				}
				indexes = append(indexes, index)
			case pgquery.ConstrType_CONSTR_FOREIGN:
				fk, err := p.parseForeignKey(node.Constraint)
				if err != nil {
					return nil, err
				}
				foreignKeys = append(foreignKeys, fk)
			case pgquery.ConstrType_CONSTR_CHECK:
				check, err := p.parseCheckConstraint(node.Constraint)
				if err != nil {
					return nil, err
				}
				checks = append(checks, check)
			case pgquery.ConstrType_CONSTR_EXCLUSION:
				exclusion, err := p.parseExclusion(node.Constraint)
				if err != nil {
					return nil, err
				}
				exclusions = append(exclusions, exclusion)
			default:
				return nil, fmt.Errorf("unknown Constraint type: %#v", node)
			}
		default:
			return nil, fmt.Errorf("unknown node in parseCreateStmt: %#v", node)
		}
	}

	storageParams, err := parseStorageParams(stmt.Options)
	if err != nil {
		return nil, err
	}

	return &parser.DDL{
		Action:  parser.CreateTable,
		NewName: tableName,
		TableSpec: &parser.TableSpec{
			Columns:       columns,
			Indexes:       indexes,
			ForeignKeys:   foreignKeys,
			Checks:        checks,
			Exclusions:    exclusions,
			Options:       map[string]string{},
			StorageParams: storageParams,
		},
	}, nil
}

// parseStorageParams renders WITH (...) values the way the generic parser and pg_class.reloptions
// do. Dropping them instead would make every parameter look removed and reset it under enable_drop.
func parseStorageParams(options []*pgquery.Node) (map[string]string, error) {
	// nil, not empty, when absent, matching the generic parser's AST.
	if len(options) == 0 {
		return nil, nil
	}
	params := map[string]string{}
	for _, option := range options {
		def := option.GetDefElem()
		value, err := parseStorageParamValue(def)
		if err != nil {
			return nil, err
		}
		name := def.Defname
		if def.Defnamespace != "" {
			name = def.Defnamespace + "." + name
		}
		params[name] = value.Val
	}
	return params, nil
}

func parseStorageParamValue(def *pgquery.DefElem) (*parser.SQLVal, error) {
	// A parameter written without a value is set to true.
	if def.Arg == nil {
		return parser.NewStrVal("true"), nil
	}
	switch arg := def.Arg.Node.(type) {
	case *pgquery.Node_Integer:
		return parser.NewIntVal(fmt.Sprint(arg.Integer.Ival)), nil
	case *pgquery.Node_Float:
		return parser.NewStrVal(arg.Float.Fval), nil
	case *pgquery.Node_String_:
		return parser.NewStrVal(arg.String_.Sval), nil
	case *pgquery.Node_TypeName:
		return parser.NewStrVal(lastNameOf(arg.TypeName.Names)), nil
	default:
		return nil, fmt.Errorf("unsupported value for storage parameter %s: %#v", def.Defname, arg)
	}
}

func (p PostgresParser) parseIndexStmt(stmt *pgquery.IndexStmt) (parser.Statement, error) {
	table, err := p.parseTableName(stmt.Relation)
	if err != nil {
		return nil, err
	}

	var where *parser.Where
	if stmt.WhereClause != nil {
		whereExpr, err := p.parseExpr(stmt.WhereClause)
		if err != nil {
			return nil, err
		}
		where = &parser.Where{
			Type: "where",
			Expr: whereExpr,
		}
	}

	var indexCols []parser.IndexColumn
	for _, indexParam := range stmt.IndexParams {
		indexCol, err := p.parseIndexColumn(indexParam)
		if err != nil {
			return nil, err
		}
		indexCols = append(indexCols, indexCol)
	}

	// INCLUDE takes plain column names, never expressions.
	var included []parser.Ident
	for _, includingParam := range stmt.IndexIncludingParams {
		node, ok := includingParam.Node.(*pgquery.Node_IndexElem)
		if !ok {
			return nil, fmt.Errorf("unexpected node type in INCLUDE: %#v", includingParam)
		}
		included = append(included, NewIdentWithQuoteDetected(node.IndexElem.Name))
	}

	var options []*parser.IndexOption
	for _, option := range stmt.Options {
		def := option.GetDefElem()
		value, err := parseStorageParamValue(def)
		if err != nil {
			return nil, err
		}
		options = append(options, &parser.IndexOption{Name: def.Defname, Value: value})
	}

	return &parser.DDL{
		Action:  parser.CreateIndex,
		Table:   table,
		NewName: table,
		IndexSpec: &parser.IndexSpec{
			Name:             database.NewIdentWithQuoteDetected(stmt.Idxname),
			Type:             database.NewIdentWithQuoteDetected(stmt.AccessMethod),
			Unique:           stmt.Unique,
			Concurrently:     stmt.Concurrent,
			Async:            false, // pg_query doesn't parse ASYNC
			NullsNotDistinct: stmt.NullsNotDistinct,
			Where:            where,
			Included:         included,
			Options:          options,
		},
		IndexCols: indexCols,
	}, nil
}

func (p PostgresParser) parseViewStmt(stmt *pgquery.ViewStmt) (parser.Statement, error) {
	viewName, err := p.parseTableName(stmt.View)
	if err != nil {
		return nil, err
	}

	var definition parser.SelectStatement
	switch node := stmt.Query.Node.(type) {
	case *pgquery.Node_SelectStmt:
		definition, err = p.parseSelectStmt(node.SelectStmt)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown node in parseViewStmt: %#v", node)
	}

	return &parser.DDL{
		Action: parser.CreateView,
		View: &parser.View{
			Type:       parser.ViewStr,
			Name:       viewName,
			Definition: definition,
		},
	}, nil
}

func (p PostgresParser) parseSelectStmt(stmt *pgquery.SelectStmt) (parser.SelectStatement, error) {
	if stmt.SortClause != nil ||
		stmt.LimitOffset != nil ||
		stmt.LimitCount != nil ||
		stmt.LimitOption != pgquery.LimitOption_LIMIT_OPTION_DEFAULT ||
		stmt.WithClause != nil ||
		stmt.LockingClause != nil {
		return nil, fmt.Errorf("unhandled node in parseSelectStmt: %#v", stmt)
	}

	if stmt.Op != pgquery.SetOperation_SETOP_NONE {
		left, err := p.parseSelectStmt(stmt.Larg)
		if err != nil {
			return nil, err
		}
		right, err := p.parseSelectStmt(stmt.Rarg)
		if err != nil {
			return nil, err
		}

		var opType string
		switch stmt.Op {
		case pgquery.SetOperation_SETOP_UNION:
			if stmt.All {
				opType = parser.UnionAllStr
			} else {
				opType = parser.UnionStr
			}
		case pgquery.SetOperation_SETOP_INTERSECT:
			if stmt.All {
				opType = parser.IntersectAllStr
			} else {
				opType = parser.IntersectStr
			}
		case pgquery.SetOperation_SETOP_EXCEPT:
			if stmt.All {
				opType = parser.ExceptAllStr
			} else {
				opType = parser.ExceptStr
			}
		default:
			return nil, fmt.Errorf("unsupported set operation in parseSelectStmt: %d", stmt.Op)
		}
		return &parser.Union{Type: opType, Left: left, Right: right}, nil
	}

	if stmt.IntoClause != nil ||
		stmt.WindowClause != nil ||
		stmt.ValuesLists != nil {
		return nil, fmt.Errorf("unhandled node in parseSelectStmt: %#v", stmt)
	}

	var selectExprs parser.SelectExprs
	for _, target := range stmt.TargetList {
		switch node := target.Node.(type) {
		case *pgquery.Node_ResTarget:
			selectExpr, err := p.parseResTarget(node.ResTarget)
			if err != nil {
				return nil, err
			}
			selectExprs = append(selectExprs, selectExpr)
		default:
			return nil, fmt.Errorf("unknown node in parseSelectStmt: %#v", node)
		}
	}

	from := parser.TableExprs{}
	if len(stmt.FromClause) > 1 {
		return nil, fmt.Errorf("unhandled multiple FROM entries in parseSelectStmt: %#v", stmt.FromClause)
	}
	if len(stmt.FromClause) == 1 {
		var fromExpr parser.SimpleTableExpr
		var aliasName string
		var aliasCols parser.Columns
		switch node := stmt.FromClause[0].Node.(type) {
		case *pgquery.Node_RangeVar:
			tableName, err := p.parseTableName(node.RangeVar)
			if err != nil {
				return nil, err
			}
			fromExpr = tableName
			if node.RangeVar.Alias != nil {
				aliasName = node.RangeVar.Alias.Aliasname
			}
		case *pgquery.Node_RangeSubselect:
			if node.RangeSubselect.Lateral {
				return nil, fmt.Errorf("unhandled lateral subquery in parseSelectStmt")
			}
			subNode, ok := node.RangeSubselect.Subquery.Node.(*pgquery.Node_SelectStmt)
			if !ok {
				return nil, fmt.Errorf("unknown subquery node in parseSelectStmt: %#v", node.RangeSubselect.Subquery.Node)
			}
			sub, err := p.parseSelectStmt(subNode.SelectStmt)
			if err != nil {
				return nil, err
			}
			fromExpr = &parser.Subquery{Select: sub}
			if node.RangeSubselect.Alias != nil {
				aliasName = node.RangeSubselect.Alias.Aliasname
				for _, col := range node.RangeSubselect.Alias.Colnames {
					if s, ok := col.Node.(*pgquery.Node_String_); ok {
						aliasCols = append(aliasCols, database.NewIdentWithQuoteDetected(s.String_.Sval))
					}
				}
			}
		default:
			return nil, fmt.Errorf("unknown node in parseSelectStmt: %#v", node)
		}
		from = parser.TableExprs{
			&parser.AliasedTableExpr{
				Expr:       fromExpr,
				Columns:    aliasCols,
				TableHints: []string{},
				As:         database.NewIdentWithQuoteDetected(aliasName),
			},
		}
	}

	var distinct *parser.DistinctClause
	if stmt.DistinctClause != nil {
		distinct = &parser.DistinctClause{}
		// pgquery's DistinctClause contains the DISTINCT ON expressions, if any
		for _, node := range stmt.DistinctClause {
			expr, err := p.parseExpr(node)
			if err != nil {
				return nil, err
			}
			distinct.On = append(distinct.On, expr)
		}
	}

	var where *parser.Where
	if stmt.WhereClause != nil {
		expr, err := p.parseExpr(stmt.WhereClause)
		if err != nil {
			return nil, err
		}
		where = &parser.Where{
			Type: parser.WhereStr,
			Expr: expr,
		}
	}

	var groupBy parser.GroupBy
	if stmt.GroupClause != nil {
		for _, group := range stmt.GroupClause {
			expr, err := p.parseExpr(group)
			if err != nil {
				return nil, err
			}
			groupBy = append(groupBy, expr)
		}
	}

	var having *parser.Where
	if stmt.HavingClause != nil {
		expr, err := p.parseExpr(stmt.HavingClause)
		if err != nil {
			return nil, err
		}
		having = &parser.Where{
			Type: parser.HavingStr,
			Expr: expr,
		}
	}

	return &parser.Select{
		SelectExprs: selectExprs,
		Distinct:    distinct,
		From:        from,
		Where:       where,
		GroupBy:     groupBy,
		Having:      having,
	}, nil
}

func (p PostgresParser) parseResTarget(stmt *pgquery.ResTarget) (parser.SelectExpr, error) {
	if node, ok := stmt.Val.Node.(*pgquery.Node_ColumnRef); ok {
		fields := node.ColumnRef.Fields
		fieldsLen := len(fields)
		column := fields[fieldsLen-1]
		if _, ok := column.Node.(*pgquery.Node_AStar); ok {
			var tableName string
			var schemaName string
			if fieldsLen >= 2 {
				tableField := fields[fieldsLen-2]
				tableNode, ok := tableField.Node.(*pgquery.Node_String_)
				if !ok {
					return nil, fmt.Errorf("Invalid table field node type: %#v", tableField)
				}
				tableName = tableNode.String_.Sval

				if fieldsLen >= 3 {
					schemaField := fields[fieldsLen-3]
					schemaNode, ok := schemaField.Node.(*pgquery.Node_String_)
					if !ok {
						return nil, fmt.Errorf("Invalid schema field node type: %#v", schemaField)
					}
					schemaName = schemaNode.String_.Sval
				}
			}

			return &parser.StarExpr{
				TableName: parser.TableName{
					Name:   database.NewIdentWithQuoteDetected(tableName),
					Schema: database.NewIdentWithQuoteDetected(schemaName),
				},
			}, nil
		}
	}

	expr, err := p.parseExpr(stmt.Val)
	if err != nil {
		return nil, err
	}

	return &parser.AliasedExpr{
		Expr: expr,
		As:   database.NewIdentWithQuoteDetected(stmt.Name),
	}, nil
}

func (p PostgresParser) parseExpr(stmt *pgquery.Node) (parser.Expr, error) {
	switch node := stmt.Node.(type) {
	case *pgquery.Node_AArrayExpr:
		var elements parser.Exprs
		for _, element := range node.AArrayExpr.Elements {
			node, err := p.parseExpr(element)
			if err != nil {
				return nil, err
			}

			elem, err := p.parseArrayElement(node)
			if err != nil {
				return nil, err
			}
			elements = append(elements, elem)
		}
		return &parser.ArrayConstructor{
			Elements: elements,
		}, nil
	case *pgquery.Node_AConst:
		switch cNode := node.AConst.Val.(type) {
		case *pgquery.A_Const_Ival:
			return parser.NewIntVal(fmt.Sprint(cNode.Ival.Ival)), nil
		case *pgquery.A_Const_Fval:
			return parser.NewFloatVal(fmt.Sprint(cNode.Fval.Fval)), nil
		case *pgquery.A_Const_Boolval:
			return parser.NewBoolVal(cNode.Boolval.Boolval), nil
		case *pgquery.A_Const_Sval:
			return parser.NewStrVal(cNode.Sval.Sval), nil
		case *pgquery.A_Const_Bsval:
			return parser.NewBitVal(cNode.Bsval.Bsval), nil
		case nil:
			return &parser.NullVal{}, nil
		default:
			return nil, fmt.Errorf("unknown AConst val type in parseExpr: %#v", cNode)
		}
	case *pgquery.Node_BoolExpr:
		expr, err := p.parseExpr(node.BoolExpr.Args[0])
		if err != nil {
			return nil, err
		}

		if node.BoolExpr.Boolop == pgquery.BoolExprType_NOT_EXPR {
			return &parser.NotExpr{
				Expr: operand(expr, 4),
			}, nil
		}

		for _, arg := range node.BoolExpr.Args[1:] {
			right, err := p.parseExpr(arg)
			if err != nil {
				return nil, err
			}

			switch node.BoolExpr.Boolop {
			case pgquery.BoolExprType_AND_EXPR:
				expr = &parser.AndExpr{
					Left:  operand(expr, 2),
					Right: operand(right, 2),
				}
			case pgquery.BoolExprType_OR_EXPR:
				expr = &parser.OrExpr{
					Left:  expr,
					Right: right,
				}
			default:
				return nil, fmt.Errorf("unexpected boolop: %d", node.BoolExpr.Boolop)
			}
		}

		return expr, nil
	case *pgquery.Node_CaseExpr:
		caseStmt := stmt.GetCaseExpr()

		var caseExpr parser.Expr
		var err error
		if caseStmt.Arg != nil {
			caseExpr, err = p.parseExpr(caseStmt.Arg)
			if err != nil {
				return nil, err
			}
		}

		var whenExprs []*parser.When
		for _, arg := range caseStmt.Args {
			caseWhen := arg.Node.(*pgquery.Node_CaseWhen).CaseWhen

			cond, err := p.parseExpr(caseWhen.Expr)
			if err != nil {
				return nil, err
			}

			result, err := p.parseExpr(caseWhen.Result)
			if err != nil {
				return nil, err
			}

			whenExpr := &parser.When{
				Cond: cond,
				Val:  result,
			}
			whenExprs = append(whenExprs, whenExpr)
		}

		var elseExpr parser.Expr
		if caseStmt.Defresult == nil {
			elseExpr = &parser.NullVal{} // normalize
		} else {
			elseExpr, err = p.parseExpr(caseStmt.Defresult)
			if err != nil {
				return nil, err
			}
		}

		return &parser.CaseExpr{
			Expr:  caseExpr,
			Whens: whenExprs,
			Else:  elseExpr,
		}, nil
	case *pgquery.Node_ColumnRef:
		field := node.ColumnRef.Fields[len(node.ColumnRef.Fields)-1] // Ignore table name for easy comparison
		name := database.NewIdentWithQuoteDetected(field.Node.(*pgquery.Node_String_).String_.Sval)
		// Without quotes, it would be the function
		name.Quoted = name.Quoted || parser.IsPostgresValueKeyword(name.Name)
		return &parser.ColName{Name: name}, nil
	case *pgquery.Node_FuncCall:
		var exprs parser.SelectExprs

		for _, arg := range stmt.GetFuncCall().Args {
			expr, err := p.parseExpr(arg)
			if err != nil {
				return nil, err
			}

			exprs = append(exprs, &parser.AliasedExpr{
				Expr: expr,
			})
		}
		if node.FuncCall.FuncVariadic {
			last := exprs[len(exprs)-1].(*parser.AliasedExpr)
			inner := last.Expr
			if cast, ok := inner.(*parser.CastExpr); ok {
				inner = cast.Expr
			}
			if array, ok := inner.(*parser.ArrayConstructor); ok {
				array.Variadic = true
			} else {
				last.Expr = &parser.UnaryExpr{Operator: "VARIADIC ", Expr: last.Expr}
			}
		}
		var tableName string
		var funcName string
		switch len(node.FuncCall.Funcname) {
		case 1:
			tableName = ""
			funcName = node.FuncCall.Funcname[0].Node.(*pgquery.Node_String_).String_.Sval
		case 2:
			tableName = node.FuncCall.Funcname[0].Node.(*pgquery.Node_String_).String_.Sval
			funcName = node.FuncCall.Funcname[1].Node.(*pgquery.Node_String_).String_.Sval
		default:
			return nil, fmt.Errorf("unexpected number of funcname: %#v", node.FuncCall.Funcname)
		}

		// EXTRACT(field FROM source) is parsed into a call to pg_catalog.extract
		if tableName == "pg_catalog" && funcName == "extract" && len(exprs) == 2 {
			field, fieldOK := exprs[0].(*parser.AliasedExpr)
			source, sourceOK := exprs[1].(*parser.AliasedExpr)
			if fieldOK && sourceOK {
				if literal, ok := field.Expr.(*parser.SQLVal); ok && literal.Type == parser.StrVal {
					return &parser.ExtractExpr{Field: literal.Val, Source: source.Expr}, nil
				}
			}
		}

		return &parser.FuncExpr{
			Qualifier: database.NewIdentWithQuoteDetected(tableName),
			Name:      database.NewIdentWithQuoteDetected(funcName),
			Exprs:     exprs,
		}, nil
	case *pgquery.Node_Integer:
		return parser.NewIntVal(fmt.Sprint(node.Integer.Ival)), nil
	case *pgquery.Node_NullTest:
		expr, err := p.parseExpr(node.NullTest.Arg)
		if err != nil {
			return nil, err
		}
		expr = operand(expr, 5)

		switch node.NullTest.Nulltesttype {
		case pgquery.NullTestType_IS_NOT_NULL:
			return &parser.IsExpr{
				Operator: parser.IsNotNullStr,
				Expr:     expr,
			}, nil
		case pgquery.NullTestType_IS_NULL:
			return &parser.IsExpr{
				Operator: parser.IsNullStr,
				Expr:     expr,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected nulltesttype: %d", node.NullTest.Nulltesttype)
		}
	case *pgquery.Node_String_:
		return parser.NewStrVal(node.String_.Sval), nil
	case *pgquery.Node_TypeCast:
		expr, err := p.parseExpr(node.TypeCast.Arg)
		if err != nil {
			return nil, err
		}
		columnType, err := p.parseTypeName(node.TypeCast.TypeName)
		if err != nil {
			return nil, err
		}
		if !p.keepsCasts && shouldDeleteTypeCast(node.TypeCast.Arg, columnType) {
			// Like the generic parser, keep the cast dropped from a string literal
			if val, ok := expr.(*parser.SQLVal); ok && val.Type == parser.StrVal {
				val.DroppedCast = p.castType(node.TypeCast.TypeName, columnType)
			}
			return expr, nil
		}
		return &parser.CastExpr{Type: p.castType(node.TypeCast.TypeName, columnType), Expr: expr}, nil
	case *pgquery.Node_SqlvalueFunction:
		switch node.SqlvalueFunction.Op {
		case pgquery.SQLValueFunctionOp_SVFOP_CURRENT_TIMESTAMP:
			return &parser.SQLVal{
				Type: parser.ValArg,
				Val:  "current_timestamp",
			}, nil
		case pgquery.SQLValueFunctionOp_SVFOP_CURRENT_TIME:
			return &parser.SQLVal{
				Type: parser.ValArg,
				Val:  "current_time",
			}, nil
		case pgquery.SQLValueFunctionOp_SVFOP_CURRENT_DATE:
			return &parser.SQLVal{
				Type: parser.ValArg,
				Val:  "current_date",
			}, nil
		default:
			return nil, fmt.Errorf("unexpected SqlvalueFunction: %#v", node)
		}
	case *pgquery.Node_AExpr:
		opNode, ok := node.AExpr.GetName()[0].Node.(*pgquery.Node_String_)
		if !ok {
			return nil, fmt.Errorf("unexpected AExpr operation node: %#v", node)
		}

		// Convert lower case for compatibility with legacy parser
		op := strings.ToLower(opNode.String_.Sval)

		switch node.AExpr.Kind {
		case pgquery.A_Expr_Kind_AEXPR_OP,
			pgquery.A_Expr_Kind_AEXPR_LIKE,
			pgquery.A_Expr_Kind_AEXPR_ILIKE,
			pgquery.A_Expr_Kind_AEXPR_OP_ALL,
			pgquery.A_Expr_Kind_AEXPR_OP_ANY,
			pgquery.A_Expr_Kind_AEXPR_IN:
			right, err := p.parseExpr(node.AExpr.GetRexpr())
			if err != nil {
				return nil, err
			}
			if node.AExpr.GetLexpr() == nil {
				unary := &parser.UnaryExpr{Operator: op}
				unary.Expr = operand(right, precedence(unary)+1)
				return unary, nil
			}
			left, err := p.parseExpr(node.AExpr.GetLexpr())
			if err != nil {
				return nil, err
			}
			binding := precedence(&parser.ComparisonExpr{Operator: op})
			if binding < 7 {
				// The comparison operators do not associate
				left = operand(left, binding+1)
			} else {
				left = operand(left, binding)
			}
			if node.AExpr.Kind == pgquery.A_Expr_Kind_AEXPR_IN && p.keepsCasts {
				// PostgreSQL gives the constants of an array without casts another type
				operator := parser.InStr
				if op == "<>" {
					operator = parser.NotInStr
				}
				return &parser.ComparisonExpr{Operator: operator, Left: left, Right: right}, nil
			}
			// PostgreSQL stores IN as = ANY (ARRAY[...]) and NOT IN as <> ALL (ARRAY[...])
			isIn := node.AExpr.Kind == pgquery.A_Expr_Kind_AEXPR_IN
			anyFlag := node.AExpr.Kind == pgquery.A_Expr_Kind_AEXPR_OP_ANY || isIn && op != "<>"
			allFlag := node.AExpr.Kind == pgquery.A_Expr_Kind_AEXPR_OP_ALL || isIn && op == "<>"
			if !anyFlag && !allFlag {
				right = operand(right, binding+1)
			}

			// For IN expressions, convert ValTuple to ArrayConstructor
			if node.AExpr.Kind == pgquery.A_Expr_Kind_AEXPR_IN {
				if valTuple, ok := right.(parser.ValTuple); ok {
					// Convert ValTuple to ArrayConstructor
					var elements parser.Exprs
					for _, expr := range valTuple {
						elem, err := p.parseArrayElement(expr)
						if err != nil {
							return nil, err
						}
						elements = append(elements, elem)
					}
					right = &parser.ArrayConstructor{
						Elements: elements,
					}
				}
			}

			return &parser.ComparisonExpr{
				Operator: op,
				Left:     left,
				Right:    right,
				All:      allFlag,
				Any:      anyFlag,
			}, nil
		default:
			return nil, fmt.Errorf("unknown AExpr kind in parseExpr: %#v", node.AExpr)
		}
	case *pgquery.Node_CoalesceExpr:
		var selectExprs parser.SelectExprs
		for _, arg := range node.CoalesceExpr.Args {
			expr, err := p.parseExpr(arg)
			if err != nil {
				return nil, err
			}
			selectExprs = append(selectExprs, &parser.AliasedExpr{
				Expr: expr,
			})
		}
		return &parser.FuncExpr{
			Name:  parser.NewIdent("coalesce", false),
			Exprs: selectExprs,
		}, nil
	case *pgquery.Node_BooleanTest:
		expr, err := p.parseExpr(node.BooleanTest.Arg)
		if err != nil {
			return nil, err
		}
		expr = operand(expr, 5)

		switch node.BooleanTest.Booltesttype {
		case pgquery.BoolTestType_IS_TRUE:
			return &parser.IsExpr{
				Expr:     expr,
				Operator: parser.IsTrueStr,
			}, nil
		case pgquery.BoolTestType_IS_NOT_TRUE:
			return &parser.IsExpr{
				Expr:     expr,
				Operator: parser.IsNotTrueStr,
			}, nil
		case pgquery.BoolTestType_IS_FALSE:
			return &parser.IsExpr{
				Expr:     expr,
				Operator: parser.IsFalseStr,
			}, nil
		case pgquery.BoolTestType_IS_NOT_FALSE:
			return &parser.IsExpr{
				Expr:     expr,
				Operator: parser.IsNotFalseStr,
			}, nil
		case pgquery.BoolTestType_IS_UNKNOWN:
			return &parser.IsExpr{
				Expr:     expr,
				Operator: parser.IsUnknownStr,
			}, nil
		case pgquery.BoolTestType_IS_NOT_UNKNOWN:
			return &parser.IsExpr{
				Expr:     expr,
				Operator: parser.IsNotUnknownStr,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected boolean test type: %d", node.BooleanTest.Booltesttype)
		}
	case *pgquery.Node_List:
		// Handle list of values (used in IN expressions)
		var exprs parser.Exprs
		for _, item := range node.List.Items {
			expr, err := p.parseExpr(item)
			if err != nil {
				return nil, err
			}
			exprs = append(exprs, expr)
		}
		return parser.ValTuple(exprs), nil
	default:
		return nil, fmt.Errorf("unknown node in parseExpr: %#v", node)
	}
}

func (p PostgresParser) parseIndexColumn(stmt *pgquery.Node) (parser.IndexColumn, error) {
	node, ok := stmt.Node.(*pgquery.Node_IndexElem)
	if !ok {
		return parser.IndexColumn{}, fmt.Errorf("unexpected node type in parseIndexColumn: %#v", stmt)
	}
	elem := node.IndexElem

	var direction string
	switch elem.Ordering {
	case pgquery.SortByDir_SORTBY_ASC:
		direction = parser.AscScr
	case pgquery.SortByDir_SORTBY_DESC:
		direction = parser.DescScr
	case pgquery.SortByDir_SORTBY_DEFAULT:
		direction = ""
	default:
		return parser.IndexColumn{}, fmt.Errorf("unexpected direction in parseIndexColumn: %d", elem.Ordering)
	}

	var nullsOrdering string
	switch elem.NullsOrdering {
	case pgquery.SortByNulls_SORTBY_NULLS_FIRST:
		nullsOrdering = "first"
	case pgquery.SortByNulls_SORTBY_NULLS_LAST:
		nullsOrdering = "last"
	case pgquery.SortByNulls_SORTBY_NULLS_DEFAULT:
		nullsOrdering = ""
	default:
		return parser.IndexColumn{}, fmt.Errorf("unexpected nulls ordering in parseIndexColumn: %d", elem.NullsOrdering)
	}

	indexColumn := parser.IndexColumn{
		Direction:     direction,
		NullsOrdering: nullsOrdering,
		Collation:     collationName(elem.Collation),
		OperatorClass: lastNameOf(elem.Opclass),
	}

	if elem.Expr != nil {
		expr, err := p.parseExpr(elem.Expr)
		if err != nil {
			return parser.IndexColumn{}, err
		}
		indexColumn.Expression = expr
	} else {
		indexColumn.Column = NewIdentWithQuoteDetected(elem.Name)
	}
	return indexColumn, nil
}

// lastNameOf returns the name of a possibly schema-qualified pgquery name list, which is how a
// collation and an operator class reach the index column.
func lastNameOf(names []*pgquery.Node) string {
	if len(names) == 0 {
		return ""
	}
	name, ok := names[len(names)-1].Node.(*pgquery.Node_String_)
	if !ok {
		return ""
	}
	return name.String_.Sval
}

func (p PostgresParser) parseArrayElement(node parser.Expr) (parser.Expr, error) {
	switch node := node.(type) {
	case *parser.SQLVal:
		return node, nil
	case *parser.CollateExpr:
		return p.parseArrayElement(node.Expr)
	case *parser.CastExpr:
		return node, nil
	default:
		return nil, fmt.Errorf("unknown expr in parseArrayElement: %#v", node)
	}
}

func (p PostgresParser) parseCommentStmt(stmt *pgquery.CommentStmt) (parser.Statement, error) {
	var object []parser.Ident
	switch node := stmt.Object.Node.(type) {
	case *pgquery.Node_List:
		var err error
		object, err = p.parseIdentList(node.List)
		if err != nil {
			return nil, err
		}
	case *pgquery.Node_String_:
		if stmt.Objtype != pgquery.ObjectType_OBJECT_SCHEMA {
			return nil, fmt.Errorf("unsupported object type in parseCommentStmt: %s", stmt.Objtype)
		}
		object = []parser.Ident{database.NewIdentWithQuoteDetected(node.String_.Sval)}
	default:
		return nil, fmt.Errorf("unknown node in parseColumnStmt: %#v", node)
	}

	return &parser.DDL{
		Action: parser.CommentOn,
		Comment: &parser.Comment{
			ObjectType: pgquery.ObjectType_name[int32(stmt.Objtype)],
			Object:     object,
			Comment:    stmt.Comment,
		},
	}, nil
}

// parseIdentList converts a pgquery list of strings to []parser.Ident.
// pgquery doesn't preserve quoting information, so a name is taken as quoted when it has to be.
func (p PostgresParser) parseIdentList(list *pgquery.List) ([]parser.Ident, error) {
	var idents []parser.Ident
	for _, node := range list.Items {
		switch n := node.Node.(type) {
		case *pgquery.Node_String_:
			idents = append(idents, database.NewIdentWithQuoteDetected(n.String_.Sval))
		}
	}
	return idents, nil
}

func (p PostgresParser) parseTableName(relation *pgquery.RangeVar) (parser.TableName, error) {
	if relation.Catalogname != "" {
		return parser.TableName{}, fmt.Errorf("unhandled node in parseTableName: %#v", relation)
	}
	return parser.TableName{
		Schema: database.NewIdentWithQuoteDetected(relation.Schemaname),
		Name:   database.NewIdentWithQuoteDetected(relation.Relname),
	}, nil
}

func (p PostgresParser) parseExtensionStmt(stmt *pgquery.CreateExtensionStmt) (parser.Statement, error) {
	return &parser.DDL{
		Action: parser.CreateExtension,
		Extension: &parser.Extension{
			Name: database.NewIdentWithQuoteDetected(stmt.Extname),
		},
	}, nil
}

func (p PostgresParser) parseAlterTableStmt(stmt *pgquery.AlterTableStmt) (parser.Statement, error) {
	tableName, err := p.parseTableName(stmt.Relation)
	if err != nil {
		return nil, err
	}

	if len(stmt.Cmds) > 1 {
		return nil, fmt.Errorf("multiple actions are not supported in parseAlterTableStmt")
	}

	cmd := stmt.Cmds[0].Node.(*pgquery.Node_AlterTableCmd).AlterTableCmd

	// Many ALTER TABLE subtypes (e.g. OWNER TO, SET SCHEMA, SET TABLESPACE,
	// DROP NOT NULL) carry their argument outside Def, leaving Def nil. Guard
	// against it so unsupported subtypes surface as an error instead of
	// dereferencing a nil node and crashing.
	if cmd.Def == nil {
		return nil, fmt.Errorf("unhandled alter table subtype in parseAlterTableStmt: %v", cmd.Subtype)
	}

	switch node := cmd.Def.Node.(type) {
	case *pgquery.Node_Constraint:
		return p.parseConstraint(node.Constraint, tableName)
	default:
		return nil, fmt.Errorf("unhandled node in parseAlterTableStmt: %#v", node)
	}
}

func (p PostgresParser) parseConstraint(constraint *pgquery.Constraint, tableName parser.TableName) (parser.Statement, error) {
	switch constraint.Contype {
	case pgquery.ConstrType_CONSTR_UNIQUE:
		cols := util.TransformSlice(constraint.Keys, func(key *pgquery.Node) parser.IndexColumn {
			return parser.IndexColumn{
				Column:    database.NewIdentWithQuoteDetected(key.Node.(*pgquery.Node_String_).String_.Sval),
				Direction: "asc",
			}
		})
		return &parser.DDL{
			Action:  parser.AddIndex,
			Table:   tableName,
			NewName: tableName,
			IndexSpec: &parser.IndexSpec{
				Name:             database.NewIdentWithQuoteDetected(constraint.Conname),
				Constraint:       true,
				Unique:           true,
				NullsNotDistinct: constraint.NullsNotDistinct,
				ConstraintOptions: &parser.ConstraintOptions{
					Deferrable:        constraint.Deferrable,
					InitiallyDeferred: constraint.Initdeferred,
				},
			},
			IndexCols: cols,
		}, nil
	case pgquery.ConstrType_CONSTR_FOREIGN:
		fk, err := p.parseForeignKey(constraint)
		if err != nil {
			return nil, err
		}
		return &parser.DDL{
			Action:     parser.AddForeignKey,
			Table:      tableName,
			NewName:    tableName,
			ForeignKey: fk,
		}, nil
	case pgquery.ConstrType_CONSTR_EXCLUSION:
		ex, err := p.parseExclusion(constraint)
		if err != nil {
			return nil, err
		}
		return &parser.DDL{
			Action:    parser.AddExclusion,
			Table:     tableName,
			NewName:   tableName,
			Exclusion: ex,
		}, nil
	default:
		return nil, fmt.Errorf("unhandled constraint type in parseAlterTableStmt: %d", constraint.Contype)
	}
}

func (p PostgresParser) parseExclusion(constraint *pgquery.Constraint) (*parser.ExclusionDefinition, error) {
	var exs []parser.ExclusionPair
	for _, ex := range constraint.Exclusions {
		nl := ex.GetList()
		if nl == nil {
			return nil, fmt.Errorf("require node list on exclusion: %#v", ex)
		}
		nItems := nl.GetItems()
		if nItems == nil {
			return nil, fmt.Errorf("require items on node list: %#v", nl)
		}
		excludeElement := nItems[0].GetIndexElem()
		if excludeElement == nil {
			return nil, errors.New("require exclude element")
		}
		var expr parser.Expr
		if n := excludeElement.GetExpr(); n != nil {
			parsedExpr, err := p.parseExpr(n)
			if err != nil {
				return nil, err
			}
			expr = parsedExpr
		} else {
			// If there's no expression, just use the column name as an expression
			expr = &parser.ColName{Name: database.NewIdentWithQuoteDetected(excludeElement.Name)}
		}

		opList := nItems[1].GetList()
		opItems := opList.GetItems()
		exs = append(exs, parser.ExclusionPair{
			Expression: expr,
			Operator:   opItems[0].Node.(*pgquery.Node_String_).String_.Sval},
		)
	}
	var whereExpr parser.Expr
	if whereClause := constraint.GetWhereClause(); whereClause != nil {
		expr, err := p.parseExpr(whereClause)
		if err != nil {
			return nil, err
		}
		whereExpr = expr
	}
	return &parser.ExclusionDefinition{
		ConstraintName: database.NewIdentWithQuoteDetected(constraint.Conname),
		IndexType:      database.NewIdentWithQuoteDetected(constraint.GetAccessMethod()),
		Exclusions:     exs,
		Where:          parser.NewWhere(parser.WhereStr, whereExpr),
		ConstraintOptions: parser.ConstraintOptions{
			Deferrable:        constraint.Deferrable,
			InitiallyDeferred: constraint.Initdeferred,
		},
	}, nil
}

func (p PostgresParser) parseForeignKey(constraint *pgquery.Constraint) (*parser.ForeignKeyDefinition, error) {
	idxCols := util.TransformSlice(constraint.FkAttrs, func(fkAttr *pgquery.Node) parser.Ident {
		v := fkAttr.Node.(*pgquery.Node_String_).String_.Sval
		return database.NewIdentWithQuoteDetected(v)
	})
	refCols := util.TransformSlice(constraint.PkAttrs, func(pkAttr *pgquery.Node) parser.Ident {
		v := pkAttr.Node.(*pgquery.Node_String_).String_.Sval
		return database.NewIdentWithQuoteDetected(v)
	})

	refName, err := p.parseTableName(constraint.Pktable)
	if err != nil {
		return nil, err
	}
	var match parser.Ident
	if constraint.FkMatchtype == "f" {
		match = parser.NewIdent("MATCH FULL", false)
	}
	return &parser.ForeignKeyDefinition{
		Match:            match,
		ConstraintName:   database.NewIdentWithQuoteDetected(constraint.Conname),
		IndexColumns:     idxCols,
		ReferenceColumns: refCols,
		ReferenceName:    refName,
		OnDelete:         p.parseFkAction(constraint.FkDelAction),
		OnUpdate:         p.parseFkAction(constraint.FkUpdAction),
		ConstraintOptions: &parser.ConstraintOptions{
			Deferrable:        constraint.Deferrable,
			InitiallyDeferred: constraint.Initdeferred,
		},
	}, nil
}

func (p PostgresParser) parseFkAction(action string) parser.Ident {
	// https://github.com/pganalyze/pg_query_go/blob/v2.2.0/parser/include/nodes/parsenodes.h#L2145-L2149C23
	switch action {
	case "a":
		// pgquery cannot distinguish between unspecified action and no action.
		// Empty for no action to match existing behavior.
		return parser.NewIdent("", false)
	case "r":
		return parser.NewIdent("RESTRICT", false)
	case "c":
		return parser.NewIdent("CASCADE", false)
	case "n":
		return parser.NewIdent("SET NULL", false)
	case "d":
		return parser.NewIdent("SET DEFAULT", false)
	default:
		return parser.NewIdent("", false)
	}
}

func (p PostgresParser) parseColumnDef(columnDef *pgquery.ColumnDef, tableName parser.TableName) (*parser.ColumnDefinition, *parser.ForeignKeyDefinition, error) {
	if columnDef.Inhcount != 0 || columnDef.Identity != "" || columnDef.Generated != "" || columnDef.Storage != "" {
		return nil, nil, fmt.Errorf("unhandled node in parseColumnDef: %#v", columnDef)
	}

	columnType, err := p.parseTypeName(columnDef.TypeName)
	if err != nil {
		return nil, nil, err
	}
	if columnDef.CollClause != nil {
		columnType.Collate = collationName(columnDef.CollClause.Collname)
	}

	var foreignKey *parser.ForeignKeyDefinition

	for _, columnConstraint := range columnDef.Constraints {
		constraint := columnConstraint.Node.(*pgquery.Node_Constraint).Constraint
		switch constraint.Contype {
		case pgquery.ConstrType_CONSTR_ATTR_DEFERRABLE, pgquery.ConstrType_CONSTR_ATTR_NOT_DEFERRABLE,
			pgquery.ConstrType_CONSTR_ATTR_DEFERRED, pgquery.ConstrType_CONSTR_ATTR_IMMEDIATE:
			if foreignKey == nil {
				return nil, nil, fmt.Errorf("DEFERRABLE and INITIALLY on column %q are only supported after REFERENCES", columnDef.Colname)
			}
		}
		switch constraint.Contype {
		case pgquery.ConstrType_CONSTR_NULL:
			columnType.NotNull = parser.NewBoolVal(false)
		case pgquery.ConstrType_CONSTR_NOTNULL:
			columnType.NotNull = parser.NewBoolVal(true)
		case pgquery.ConstrType_CONSTR_DEFAULT:
			defaultValue, err := p.parseDefaultValue(constraint.RawExpr)
			if err != nil {
				return nil, nil, err
			}
			columnType.Default = defaultValue
		case pgquery.ConstrType_CONSTR_CHECK:
			check, err := p.parseCheckConstraint(constraint)
			if err != nil {
				return nil, nil, err
			}
			columnType.Check = check
		case pgquery.ConstrType_CONSTR_PRIMARY:
			columnType.KeyOpt = parser.ColumnKeyOption(1)
		case pgquery.ConstrType_CONSTR_UNIQUE:
			columnType.KeyOpt = parser.ColumnKeyOption(3)
		case pgquery.ConstrType_CONSTR_FOREIGN:
			foreignKey, err = p.parseForeignKey(constraint)
			if err != nil {
				return nil, nil, err
			}
			foreignKey.IndexColumns = []parser.Ident{database.NewIdentWithQuoteDetected(columnDef.Colname)}
		case pgquery.ConstrType_CONSTR_ATTR_DEFERRABLE:
			foreignKey.ConstraintOptions.Deferrable = true
		case pgquery.ConstrType_CONSTR_ATTR_NOT_DEFERRABLE:
			foreignKey.ConstraintOptions.Deferrable = false
		case pgquery.ConstrType_CONSTR_ATTR_DEFERRED:
			foreignKey.ConstraintOptions.InitiallyDeferred = true
		case pgquery.ConstrType_CONSTR_ATTR_IMMEDIATE:
			foreignKey.ConstraintOptions.InitiallyDeferred = false
		case pgquery.ConstrType_CONSTR_GENERATED:
			withCasts := p
			withCasts.keepsCasts = true
			expr, err := withCasts.parseExpr(constraint.RawExpr)
			if err != nil {
				return nil, nil, err
			}
			columnType.Generated = &parser.GeneratedColumn{
				Expr: expr,
				// Postgres only supports stored generated column
				GeneratedType: "STORED",
			}
		default:
			return nil, nil, fmt.Errorf("unhandled contype: %d", constraint.Contype)
		}
	}

	return &parser.ColumnDefinition{
		Name: database.NewIdentWithQuoteDetected(columnDef.Colname),
		Type: columnType,
	}, foreignKey, nil
}

func (p PostgresParser) parseDefaultValue(rawExpr *pgquery.Node) (*parser.DefaultDefinition, error) {
	node, err := p.parseExpr(rawExpr)
	if err != nil {
		return nil, err
	}
	switch expr := node.(type) {
	case *parser.NullVal:
		return &parser.DefaultDefinition{
			Expression: parser.DefaultExpression{
				Expr: parser.NewValArg("null"),
			},
		}, nil
	case *parser.SQLVal:
		return &parser.DefaultDefinition{
			Expression: parser.DefaultExpression{
				Expr: expr,
			},
		}, nil
	case *parser.BoolVal:
		return &parser.DefaultDefinition{
			Expression: parser.DefaultExpression{
				Expr: parser.NewBoolSQLVal(bool(*expr)),
			},
		}, nil
	case *parser.ArrayConstructor:
		return &parser.DefaultDefinition{
			Expression: parser.DefaultExpression{
				Expr: expr,
			},
		}, nil
	case *parser.CastExpr:
		// Preserve CastExpr nodes in defaults (fix for incorrect normalization)
		// PostgreSQL stores defaults with explicit casts, so we should preserve them
		// Special case: Convert NullVal to SQLVal for consistency
		if nullVal, ok := expr.Expr.(*parser.NullVal); ok {
			_ = nullVal // Mark as used
			// Handle NULL::type casts by converting NullVal to SQLVal
			// PostgreSQL represents NULL as NullVal in pg_query AST but we use SQLVal
			// Preserve the cast by wrapping the SQLVal in a CastExpr
			// Use lowercase null to match the lexer's keyword normalization
			return &parser.DefaultDefinition{
				Expression: parser.DefaultExpression{
					Expr: &parser.CastExpr{
						Expr: parser.NewValArg("null"),
						Type: expr.Type,
					},
				},
			}, nil
		}
		// For other CastExpr cases, check if the cast is semantically meaningful
		// Strip redundant casts like ::text, ::character varying on string literals
		// But preserve important casts like ::interval, ::bpchar, ::json, ::jsonb, ::integer[], and numeric casts
		if expr.Type != nil {
			typeStr := strings.ToLower(expr.Type.Type)
			// Check if this is a redundant cast that should be stripped
			if sqlVal, ok := expr.Expr.(*parser.SQLVal); ok && sqlVal.Type == parser.StrVal {
				switch typeStr {
				case "integer", "bigint", "smallint":
					return &parser.DefaultDefinition{
						Expression: parser.DefaultExpression{
							Expr: parser.NewIntVal(sqlVal.Val),
						},
					}, nil
				case "numeric", "decimal", "real", "double precision":
					return &parser.DefaultDefinition{
						Expression: parser.DefaultExpression{
							Expr: parser.NewFloatVal(sqlVal.Val),
						},
					}, nil
				case "text", "character varying", "varchar":
					return &parser.DefaultDefinition{
						Expression: parser.DefaultExpression{
							Expr: sqlVal,
						},
					}, nil
				default:
					slog.Debug("unhandled cast type in parseDefaultValue", "type", typeStr)
				}
			}
		}
		// Preserve all other casts (interval, bpchar, json, jsonb, integer[], timestamp, numeric casts on strings, etc.)
		return &parser.DefaultDefinition{
			Expression: parser.DefaultExpression{
				Expr: expr,
			},
		}, nil
	case *parser.CollateExpr:
		switch expr := expr.Expr.(type) {
		case *parser.SQLVal:
			return &parser.DefaultDefinition{
				Expression: parser.DefaultExpression{
					Expr: expr,
				},
			}, nil
		case *parser.ArrayConstructor:
			return &parser.DefaultDefinition{
				Expression: parser.DefaultExpression{
					Expr: expr,
				},
			}, nil
		default:
			return nil, fmt.Errorf("unhandled default CollateExpr node: %#v", expr)
		}
	case *parser.ComparisonExpr, *parser.FuncExpr:
		return &parser.DefaultDefinition{
			Expression: parser.DefaultExpression{
				Expr: expr,
			},
		}, nil
	default:
		return nil, fmt.Errorf("unhandled default node: %#v", expr)
	}
}

// getRawTypeName returns the type name of a cast without the pg_catalog schema, with an internal
// name such as int4 resolved to integer as the generic parser does, and quoted where the name needs
// quotes. Other names, such as bpchar and varchar, are kept as is.
func (p PostgresParser) getRawTypeName(node *pgquery.TypeName) string {
	if node == nil || node.Names == nil {
		return ""
	}

	var typeNames []string
	for _, name := range node.Names {
		if n, ok := name.Node.(*pgquery.Node_String_); ok {
			typeNames = append(typeNames, n.String_.Sval)
		}
	}
	if len(typeNames) == 0 {
		return ""
	}
	// A keyword such as bit or char is resolved to a pg_catalog name, while the quoted name, which
	// names another type, is not
	resolved := typeNames[0] == "pg_catalog"
	if resolved {
		typeNames = typeNames[1:]
	}
	if len(typeNames) == 1 && typeNames[0] == "char" {
		return `"char"`
	}
	quoted := util.TransformSlice(typeNames, func(name string) string {
		if !resolved && parser.PostgresTypeNameNeedsQuotes(name) {
			return parser.QuotePostgresIdent(name)
		}
		return name
	})
	if len(quoted) == 1 {
		return parser.PostgresTypeName(quoted[0])
	}
	return strings.Join(quoted, ".")
}

func (p PostgresParser) parseTypeName(node *pgquery.TypeName) (parser.ColumnType, error) {
	columnType := parser.ColumnType{}
	if node.TypeOid != 0 || node.Setof != false || node.PctType != false || node.Typemod != -1 {
		return columnType, fmt.Errorf("unhandled node in parseTypeName: %#v", node)
	}

	if node.ArrayBounds != nil {
		columnType.Array = true
	}

	var typeNames []string
	for _, name := range node.Names {
		if n, ok := name.Node.(*pgquery.Node_String_); ok {
			typeNames = append(typeNames, n.String_.Sval)
		} else {
			return columnType, fmt.Errorf("non-Node_String_ name in parseCreateStmt: %#v", name)
		}
	}

	if len(typeNames) == 1 || (len(typeNames) == 2 && typeNames[0] == "pg_catalog") {
		typeName := typeNames[len(typeNames)-1]
		switch typeName {
		case "int2":
			columnType.Type = "smallint"
		case "int4":
			columnType.Type = "integer"
		case "int8":
			columnType.Type = "bigint"
		case "float4":
			columnType.Type = "real"
		case "float8":
			columnType.Type = "double precision"
		case "bool":
			if len(typeNames) == 1 {
				// For test compatibility, keep bool as bool.
				// TODO: Delete this exception.
				columnType.Type = typeName
			} else {
				columnType.Type = "boolean"
			}
		case "bpchar":
			// The character keyword has a length, while bpchar written as such has none
			if len(node.Typmods) > 0 {
				columnType.Type = "character"
			} else {
				columnType.Type = typeName
			}
		case "boolean", "varchar", "interval", "numeric", "timestamp", "time": // TODO: use this pattern more, fixing failed tests as well
			columnType.Type = typeName
		case "timetz":
			columnType.Type = "time"
			columnType.Timezone = true
		case "timestamptz":
			columnType.Type = "timestamp"
			columnType.Timezone = true
		case "json":
			columnType.Type = "json"
		default:
			if len(typeNames) == 2 {
				return columnType, fmt.Errorf("unhandled type in parseTypeName: %s", typeName)
			} else {
				// TODO: Whitelist types explicitly. We're missing 'json' and 'text' at least.
				columnType.Type = typeName
			}
		}
	} else if len(typeNames) == 2 {
		// Schema-qualified type: store schema prefix with trailing dot in References.Name
		// This is for backward compatibility with how the pgquery parser stores schema prefixes
		columnType.References = parser.TableName{Name: parser.NewIdent(typeNames[0]+".", false)}
		columnType.Type = typeNames[1]
	} else {
		return columnType, fmt.Errorf("unexpected length in parseTypeName: %d", len(typeNames))
	}

	typmods, err := p.parseTypmods(node.Typmods)
	if err != nil {
		// A modifier that is not a list of numbers cannot go into Length and
		// Scale. PostGIS spells one as geometry(Point,4326). Keep it verbatim so
		// the column round-trips instead of failing the whole statement.
		if modifier, ok := p.typmodText(node.Typmods); ok {
			columnType.TypeModifier = modifier
			return columnType, nil
		}
		return columnType, err
	}
	switch len(typmods) {
	case 1:
		columnType.Length = typmods[0]
	case 2:
		columnType.Length = typmods[0]
		columnType.Scale = typmods[1]
	}

	return columnType, nil
}

// typmodText renders a type modifier that parseTypmods cannot represent as
// numbers. The parts are joined the way PostgreSQL's format_type() prints them,
// so that a column declared as geometry(Point,4326) and the same column read
// back from the catalog produce the same text.
func (p PostgresParser) typmodText(typmods []*pgquery.Node) (string, bool) {
	if len(typmods) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(typmods))
	for _, mod := range typmods {
		expr, err := p.parseExpr(mod)
		if err != nil {
			return "", false
		}
		parts = append(parts, parser.String(expr))
	}
	return strings.Join(parts, ","), true
}

func (p PostgresParser) parseTypmods(typmods []*pgquery.Node) ([]*parser.SQLVal, error) {
	if typmods == nil {
		return []*parser.SQLVal{}, nil
	}

	values := make([]*parser.SQLVal, len(typmods))
	for i, mod := range typmods {
		modExpr, err := p.parseExpr(mod)
		if err != nil {
			return nil, err
		}

		switch expr := modExpr.(type) {
		case *parser.SQLVal:
			if expr.Type == parser.IntVal {
				values[i] = expr
			} else {
				return nil, fmt.Errorf("unexpected SQLVal type in parseTypeName: %d", expr.Type)
			}
		default:
			return nil, fmt.Errorf("unexpected typmod type in parseTypeName: %#v", expr)
		}
	}

	return values, nil
}

func (p PostgresParser) parseStringList(list *pgquery.List) (string, error) {
	var objects []string
	for _, node := range list.Items {
		switch n := node.Node.(type) {
		case *pgquery.Node_String_:
			objects = append(objects, n.String_.Sval)
		}
	}
	return strings.Join(objects, "."), nil
}

func (p PostgresParser) parseCheckConstraint(constraint *pgquery.Constraint) (*parser.CheckDefinition, error) {
	expr, err := p.parseExpr(constraint.RawExpr)

	if err != nil {
		return nil, err
	}

	return &parser.CheckDefinition{
		Where:          *parser.NewWhere(parser.WhereStr, expr),
		ConstraintName: database.NewIdentWithQuoteDetected(constraint.Conname),
		NoInherit:      parser.BoolVal(constraint.IsNoInherit),
	}, nil
}

func (p PostgresParser) parseCreateSchemaStmt(stmt *pgquery.CreateSchemaStmt) (parser.Statement, error) {
	return &parser.DDL{
		Action: parser.CreateSchema,
		Schema: &parser.Schema{
			Name: stmt.Schemaname,
		},
	}, nil
}

func (p PostgresParser) parseCreatePolicyStmt(stmt *pgquery.CreatePolicyStmt) (parser.Statement, error) {
	tableName, err := p.parseTableName(stmt.Table)
	if err != nil {
		return nil, err
	}

	permissive := parser.Permissive("RESTRICTIVE")
	if stmt.Permissive {
		permissive = parser.Permissive("PERMISSIVE")
	}

	var roles []parser.Ident
	for _, roleNode := range stmt.Roles {
		roleSpec, ok := roleNode.Node.(*pgquery.Node_RoleSpec)
		if !ok {
			return nil, fmt.Errorf("unexpected role type in create policy statement")
		}

		switch roleSpec.RoleSpec.Roletype {
		case pgquery.RoleSpecType_ROLESPEC_CSTRING:
			roles = append(roles, database.NewIdentWithQuoteDetected(roleSpec.RoleSpec.Rolename))
		case pgquery.RoleSpecType_ROLESPEC_PUBLIC:
			roles = append(roles, parser.NewIdent("public", false))
		default:
			return nil, fmt.Errorf("unsupported role type in create policy statement")
		}
	}

	var using *parser.Where
	if stmt.Qual != nil {
		expr, err := p.parseExpr(stmt.Qual)
		if err != nil {
			return nil, err
		}
		using = parser.NewWhere(parser.WhereStr, expr)
	}

	var withCheck *parser.Where
	if stmt.WithCheck != nil {
		expr, err := p.parseExpr(stmt.WithCheck)
		if err != nil {
			return nil, err
		}
		withCheck = parser.NewWhere(parser.WhereStr, expr)
	}

	return &parser.DDL{
		Action: parser.CreatePolicy,
		Table:  tableName,
		Policy: &parser.Policy{
			Name:       database.NewIdentWithQuoteDetected(stmt.PolicyName),
			Permissive: permissive,
			Scope:      strings.ToUpper(stmt.CmdName),
			To:         roles,
			Using:      using,
			WithCheck:  withCheck,
		},
	}, nil
}

// This is a workaround to handle cases where PostgreSQL automatically adds or removes type casting.
//
// Example:
//
// ```
// $ cat schema.sql
// CREATE TABLE test (
// t text CHECK (t ~ '[0-9]'),
// i integer CHECK (i = ANY (ARRAY[1,2,3]::integer[]))
// );
//
// $ psql sandbox < schema.sql
// $ psqldef sandbox --export
// CREATE TABLE "public"."test" (
// "t" text CONSTRAINT test_t_check CHECK (t ~ '[0-9]'::text),
// "i" integer CONSTRAINT test_i_check CHECK (i = ANY (ARRAY[1, 2, 3]))
// );
// ```
//
// Looking at the export result, PostgreSQL automatically adds `::text` type casting to '[0-9]',
// and removes `::integer[]` from `ARRAY[1,2,3]`. In such cases, if you don't remove the type casting,
// the generator will fail to calculate the diff.
//
// Ideally, the generator should be smart enough to handle the calculation of diff while keeping the type casting.
// However, as a workaround, it is handled by the parser.
//
// Since this function's support is not complete, updates will be necessary in the future.
func shouldDeleteTypeCast(sourceNode *pgquery.Node, targetType parser.ColumnType) bool {
	switch sourceNode.Node.(type) {
	case *pgquery.Node_AConst:
		if targetType.Array {
			// Do not delete type cast from '{1,2,3}'::integer[]
			return false
		}
		// Delete type cast from '[0-9]'::text
		if targetType.Type == "text" {
			return true
		}
		// Delete type cast from '2022-01-01'::date
		if targetType.Type == "date" {
			return true
		}
		// Do not delete type cast from '1 day'::interval
		return false
	case *pgquery.Node_AArrayExpr, *pgquery.Node_TypeCast:
		// Delete type cast from ARRAY[1,2,3]::integer[]
		return true
	default:
		return false
	}
}

func (p PostgresParser) parseGrantStmt(stmt *pgquery.GrantStmt) (parser.Statement, error) {
	var objectType string
	switch stmt.Objtype {
	case pgquery.ObjectType_OBJECT_TABLE:
		objectType = "TABLE"
	case pgquery.ObjectType_OBJECT_SEQUENCE:
		objectType = "SEQUENCE"
	default:
		// For now, only support table and sequence grants
		return nil, fmt.Errorf("only table and sequence grants are supported")
	}

	if len(stmt.Objects) == 0 {
		return nil, fmt.Errorf("no objects specified in grant statement")
	}

	// Check for unsupported CASCADE/RESTRICT (for REVOKE)
	// Note: DROP_RESTRICT is the default behavior and is allowed
	if !stmt.IsGrant && stmt.Behavior == pgquery.DropBehavior_DROP_CASCADE {
		return nil, validationError{"CASCADE/RESTRICT options are not supported yet"}
	}

	// Handle multiple tables - return multiple DDL statements
	var statements []parser.Statement

	for _, obj := range stmt.Objects {
		var tableName parser.TableName
		if rangeVar, ok := obj.Node.(*pgquery.Node_RangeVar); ok {
			parsedName, err := p.parseTableName(rangeVar.RangeVar)
			if err != nil {
				return nil, err
			}
			tableName = parsedName
		} else {
			return nil, fmt.Errorf("unexpected object type in grant statement")
		}

		var privileges []parser.Privilege
		if stmt.Privileges == nil {
			// ALL PRIVILEGES case
			privileges = []parser.Privilege{parser.NewPrivilege("ALL", nil)}
		} else {
			for _, priv := range stmt.Privileges {
				if accessPriv, ok := priv.Node.(*pgquery.Node_AccessPriv); ok {
					// Column-level privilege: GRANT SELECT (col1, col2) ON ...
					var cols []parser.Ident
					for _, colNode := range accessPriv.AccessPriv.Cols {
						if str, ok := colNode.Node.(*pgquery.Node_String_); ok {
							cols = append(cols, database.NewIdentWithQuoteDetected(str.String_.Sval))
						}
					}
					privileges = append(privileges, parser.NewPrivilege(accessPriv.AccessPriv.PrivName, cols))
				}
			}
		}

		if len(stmt.Grantees) == 0 {
			return nil, fmt.Errorf("no grantees specified in grant statement")
		}

		var grantees []string
		for _, granteeNode := range stmt.Grantees {
			if roleSpec, ok := granteeNode.Node.(*pgquery.Node_RoleSpec); ok {
				switch roleSpec.RoleSpec.Roletype {
				case pgquery.RoleSpecType_ROLESPEC_CSTRING:
					grantees = append(grantees, roleSpec.RoleSpec.Rolename)
				case pgquery.RoleSpecType_ROLESPEC_PUBLIC:
					grantees = append(grantees, "PUBLIC")
				default:
					return nil, fmt.Errorf("unsupported role type in grant statement")
				}
			} else {
				return nil, fmt.Errorf("unexpected grantee type in grant statement")
			}
		}

		grant := &parser.Grant{
			IsGrant:         stmt.IsGrant,
			Privileges:      privileges,
			TableName:       tableName,
			Grantees:        grantees,
			ObjectType:      objectType,
			WithGrantOption: stmt.GrantOption,
			CascadeOption:   false, // Always false since we error on CASCADE/RESTRICT above
		}

		action := parser.GrantPrivilege
		if !stmt.IsGrant {
			action = parser.RevokePrivilege
		}

		ddl := &parser.DDL{
			Action: action,
			Table:  tableName,
			Grant:  grant,
		}

		statements = append(statements, ddl)
	}

	// If we have multiple statements, return a composite statement
	if len(statements) == 1 {
		return statements[0], nil
	}

	// Return a MultiStatement wrapper for multiple tables
	return &parser.MultiStatement{
		Statements: statements,
	}, nil
}

// castType returns the type of a cast. It uses the raw type name from pgquery to preserve "bpchar"
// instead of "character", which matches what the generic parser produces from ::bpchar syntax.
func (p PostgresParser) castType(typeName *pgquery.TypeName, columnType parser.ColumnType) *parser.ConvertType {
	name := p.getRawTypeName(typeName)
	if name == "" {
		// Fallback to normalized type if raw extraction fails
		slog.Debug("Failed to extract raw type name from TypeCast, falling back to normalized type",
			"normalized_type", columnType.Type,
			"type_node", fmt.Sprintf("%#v", typeName))
		name = columnType.Type
	}
	// The generic parser keeps the time zone of a type with a precision apart, as in
	// timestamp(3) with time zone
	var timeZone string
	if base, ok := strings.CutSuffix(name, " with time zone"); ok && columnType.Length != nil {
		name, timeZone = base, " with time zone"
	}
	if columnType.Array {
		name += "[]"
	}
	return &parser.ConvertType{
		Type:     name,
		Length:   columnType.Length,
		Scale:    columnType.Scale,
		Charset:  columnType.Charset,
		TimeZone: timeZone,
	}
}

// collationName returns a collation name as SQL, as the generic parser gives it
func collationName(names []*pgquery.Node) string {
	parts := util.TransformSlice(names, func(name *pgquery.Node) string {
		return parser.PostgresString(parser.NewIdent(name.GetString_().GetSval(), true))
	})
	return strings.Join(parts, ".")
}
