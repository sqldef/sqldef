package schema

import (
	"cmp"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

var (
	dataTypeAliases = map[string]string{
		"bool":    "boolean",
		"int":     "integer",
		"char":    "character",
		"numeric": "decimal",
		"varchar": "character varying",
	}
	postgresDataTypeAliases = map[string]string{
		"int2":               "smallint",
		"int4":               "integer",
		"int8":               "bigint",
		"float4":             "real",
		"float8":             "double precision",
		"float":              "double precision",
		"bpchar":             "character",
		"nchar":              "character",
		"national character": "character",
		"varbit":             "bit varying",

		// Timezone type aliases (the timezone flag is stored separately in Column.timezone)
		"timestamptz":                 "timestamp",
		"timestamp with time zone":    "timestamp",
		"timestamp without time zone": "timestamp",
		"timetz":                      "time",
		"time with time zone":         "time",
		"time without time zone":      "time",
	}
	// PostgreSQL serial types to their underlying integer types
	postgresSerialTypes = map[string]string{
		"smallserial": "smallint",
		"serial":      "integer",
		"bigserial":   "bigint",
	}
	postgresSerialsByWidth = []string{"smallserial", "serial", "bigserial"}
	mssqlDataTypeAliases   = map[string]string{}
	mysqlDataTypeAliases   = map[string]string{
		"boolean": "tinyint",
	}
)

// effectiveTypeName returns the comparison-canonical type of a column, after applying
// equivalences that depend on the column's full definition (charset/collate/CHECK), not
// just its declared typeName.
//
// MariaDB does not have a native JSON storage type: `CREATE TABLE t (j JSON)` is rewritten
// internally to `j longtext CHARACTER SET utf8mb4 COLLATE utf8mb4_bin CHECK (json_valid(j))`,
// and that is exactly what SHOW CREATE TABLE returns. Without this equivalence, every
// `--dry-run` and `--export` against a MariaDB database that contains JSON columns reports a
// spurious `CHANGE COLUMN ... json` for each one, because the desired side parses as `json`
// while the readback parses as `longtext`.
//
// The normalization is applied symmetrically: only when the *other* side is also a JSON
// column (either declared as `json` or already matching the MariaDB storage pattern). This
// preserves comparison parity on MySQL, where the same `longtext + inline CHECK` text in a
// user schema is stored with the CHECK lifted to a table-level constraint at readback —
// asymmetric inline-vs-table CHECK placement that would otherwise break this fix on MySQL.
func effectiveTypeName(col Column, other Column, mode GeneratorMode) string {
	if mode == GeneratorModeMysql && isMariaDBJSONColumn(col) {
		if isMariaDBJSONColumn(other) || strings.EqualFold(other.typeName, "json") {
			return "json"
		}
	}
	return normalizeTypeName(col.typeName, mode)
}

// isMariaDBJSONColumn returns true if col matches the longtext+utf8mb4_bin+json_valid()
// shape that MariaDB emits for JSON columns.
func isMariaDBJSONColumn(col Column) bool {
	if !strings.EqualFold(col.typeName, "longtext") {
		return false
	}
	if !strings.EqualFold(col.charset, "utf8mb4") || !strings.EqualFold(col.collate, "utf8mb4_bin") {
		return false
	}
	if col.check == nil || col.check.definition == nil {
		return false
	}
	funcExpr, ok := col.check.definition.(*parser.FuncExpr)
	if !ok || !strings.EqualFold(funcExpr.Name.Name, "json_valid") || len(funcExpr.Exprs) != 1 {
		return false
	}
	aliased, ok := funcExpr.Exprs[0].(*parser.AliasedExpr)
	if !ok {
		return false
	}
	colName, ok := aliased.Expr.(*parser.ColName)
	if !ok {
		return false
	}
	return strings.EqualFold(colName.Name.Name, col.name.Name)
}

// normalizeQuotedTypeName keeps the case of the quoted parts of a type name written in SQL. ok is
// false for a column's type name, which is stored without its quotes.
func normalizeQuotedTypeName(typeName string) (string, bool) {
	name := typeName
	for {
		base, ok := strings.CutSuffix(name, "[]")
		if !ok {
			break
		}
		name = base
	}
	parts, ok := parser.SplitPostgresName(name)
	if !ok {
		return "", false
	}
	return strings.Join(util.TransformSlice(parts, func(part Ident) string {
		if part.Quoted {
			return parser.QuotePostgresIdent(part.Name)
		}
		return strings.ToLower(part.Name)
	}), ".") + typeName[len(name):], true
}

// normalizeTypeName normalizes a type name using dataTypeAliases and mode-specific aliases.
// This is the central function for all type name normalization in the generator.
func normalizeTypeName(typeName string, mode GeneratorMode) string {
	if mode == GeneratorModePostgres && strings.Contains(typeName, `"`) {
		if normalized, ok := normalizeQuotedTypeName(typeName); ok {
			return normalized
		}
	}
	// Normalize to lowercase for case-insensitive comparison
	normalized := strings.ToLower(typeName)

	// Apply common aliases
	if alias, ok := dataTypeAliases[normalized]; ok {
		normalized = alias
	}

	// Apply database-specific aliases
	switch mode {
	case GeneratorModePostgres:
		if alias, ok := postgresDataTypeAliases[normalized]; ok {
			normalized = alias
		}
	case GeneratorModeMysql:
		if alias, ok := mysqlDataTypeAliases[normalized]; ok {
			normalized = alias
		}
	case GeneratorModeMssql:
		if alias, ok := mssqlDataTypeAliases[normalized]; ok {
			normalized = alias
		}
	}

	return normalized
}

// parsePostgresBoolLiteral interprets a string the way PostgreSQL's boolean input
// does (case-insensitive, surrounding whitespace ignored), e.g. the value carried by a
// `boolean 'true'` typed literal or a `'t'::boolean` cast. The bool result is reported
// alongside ok=false for unrecognized input so callers can leave such casts untouched.
func parsePostgresBoolLiteral(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "t", "true", "y", "yes", "on", "1":
		return true, true
	case "f", "false", "n", "no", "off", "0":
		return false, true
	}
	return false, false
}

// normalizeConvertType normalizes a ConvertType's type name.
// This handles type aliases like int -> integer and properly handles array types like int[] -> integer[]
func normalizeConvertType(convertType *parser.ConvertType, mode GeneratorMode) *parser.ConvertType {
	if convertType == nil {
		return nil
	}

	// Check if the type is an array type (ends with [])
	typeStr := convertType.Type
	isArray := strings.HasSuffix(typeStr, "[]")

	// normalizeTypeName folds timestamptz/timetz (and the spelled-out "with time
	// zone" forms) down to timestamp/time on the assumption that the timezone
	// flag lives elsewhere (Column.timezone). ConvertType has no such flag unless
	// the cast was written out in full and parsed by the generic grammar, so
	// recover it from the type name here before the alias erases it.
	timeZone := convertType.TimeZone
	if timeZone == "" && mode == GeneratorModePostgres {
		switch strings.ToLower(strings.TrimSuffix(typeStr, "[]")) {
		case "timestamptz", "timetz", "timestamp with time zone", "time with time zone":
			timeZone = " with time zone"
		}
	}

	// For array types, normalize the base type and then re-append the []
	if isArray {
		baseType := strings.TrimSuffix(typeStr, "[]")
		normalizedBase := normalizeTypeName(baseType, mode)
		typeStr = normalizedBase + "[]"
	} else {
		typeStr = normalizeTypeName(typeStr, mode)
	}

	scale := convertType.Scale
	// PostgreSQL writes numeric(p) as numeric(p,0)
	if mode == GeneratorModePostgres && scale == nil && convertType.Length != nil && strings.TrimSuffix(typeStr, "[]") == "decimal" {
		scale = parser.NewIntVal("0")
	}
	return &parser.ConvertType{
		Type:     typeStr,
		Length:   convertType.Length,
		Scale:    scale,
		Operator: convertType.Operator,
		Charset:  convertType.Charset,
		Array:    convertType.Array,
		TimeZone: timeZone,
	}
}

// normalizeMysqlConvertType normalizes the target type of CAST/CONVERT to the form MySQL stores.
// MySQL stores BINARY(N) as CHAR(N) CHARSET binary, and fills in the connection charset for CHAR
// without a charset. mysqldef always connects with the driver's default utf8mb4, so CHAR CHARSET
// utf8mb4 is what CHAR without a charset becomes when applied by mysqldef.
func normalizeMysqlConvertType(convertType *parser.ConvertType) *parser.ConvertType {
	normalized := *convertType
	switch strings.ToLower(normalized.Type) {
	case "binary":
		normalized.Type = "char"
		normalized.Charset = "binary"
		normalized.Operator = parser.CharacterSetStr
	case "char":
		if strings.EqualFold(normalized.Charset, "utf8mb4") {
			normalized.Charset = ""
		}
	}
	return &normalized
}

// checkConstraintNameMaxLen is shorter than SQL Server's 128-character limit so that the names
// match those of the constraints mssqldef has already added.
const checkConstraintNameMaxLen = 63

// buildMssqlCheckConstraintName names the column-level CHECK constraint mssqldef adds as
// <table>_<column>_check, truncating the table name first unless the column name is longer
// than 28 bytes.
func buildMssqlCheckConstraintName(tableName, columnName string) Ident {
	const suffix = "check"
	fullName := fmt.Sprintf("%s_%s_%s", tableName, columnName, suffix)
	if len(fullName) <= checkConstraintNameMaxLen {
		return NewIdentWithQuoteDetected(fullName)
	}

	overflow := len(fullName) - checkConstraintNameMaxLen
	tableLen := len(tableName)
	columnLen := len(columnName)

	tableRemove := 0
	columnRemove := 0

	if columnLen > 28 {
		// Column exceeds 28: reduce to 28 first, then put remaining overflow on table
		columnRemove = overflow
		if columnRemove > columnLen-28 {
			// Column can only be reduced to 28, put the rest on table
			tableRemove = columnRemove - (columnLen - 28)
			columnRemove = columnLen - 28
		}
	} else {
		// Column <= 28: always truncate table
		tableRemove = overflow
	}

	truncatedTable := tableName[:tableLen-tableRemove]
	truncatedColumn := columnName[:columnLen-columnRemove]

	return NewIdentWithQuoteDetected(fmt.Sprintf("%s_%s_%s", truncatedTable, truncatedColumn, suffix))
}

// buildMysqlForeignKeyName builds a MySQL auto-generated foreign key constraint name
// using the format {table}_{column}_fk (similar to PostgreSQL's {table}_{column}_fkey).
// MySQL's actual auto-generated names are {table}_ibfk_{N} but since we can't predict N,
// we use a column-based deterministic name instead.
func buildMysqlForeignKeyName(tableName, columnName string) string {
	return fmt.Sprintf("%s_%s_fk", tableName, columnName)
}

// buildMysqlForeignKeyNameIdent builds a MySQL auto-generated foreign key constraint name
// and returns it as an Ident.
func buildMysqlForeignKeyNameIdent(tableName, columnName string) Ident {
	name := buildMysqlForeignKeyName(tableName, columnName)
	return NewIdentWithQuoteDetected(name)
}

// buildMssqlForeignKeyName builds a MSSQL auto-generated foreign key constraint name
// using the format FK_{table}_{column}.
// Note: This is NOT the same as MSSQL's native auto-generated names which use
// the format FK__{table}__{column}__{hash} (e.g., "FK__posts__user_id__4CA06362").
// We use a deterministic column-based name for consistency and predictability.
func buildMssqlForeignKeyName(tableName, columnName string) string {
	return fmt.Sprintf("FK_%s_%s", tableName, columnName)
}

// buildMssqlForeignKeyNameIdent builds a MSSQL auto-generated foreign key constraint name
// and returns it as an Ident.
// Note: This is NOT the same as MSSQL's native auto-generated names which include
// a hash suffix. We use a deterministic column-based name for consistency.
func buildMssqlForeignKeyNameIdent(tableName, columnName string) Ident {
	name := buildMssqlForeignKeyName(tableName, columnName)
	return NewIdentWithQuoteDetected(name)
}

// normalizedCheckCastType names a cast type kept in a CHECK, with its length and scale in PostgreSQL
func normalizedCheckCastType(convertType *parser.ConvertType, normalizedTypeStr string, mode GeneratorMode) *parser.ConvertType {
	if mode != GeneratorModePostgres {
		return &parser.ConvertType{Type: normalizedTypeStr}
	}
	return &parser.ConvertType{Type: normalizedTypeStr, Length: convertType.Length, Scale: convertType.Scale}
}

// normalizeCheckExpr normalizes a CHECK constraint expression AST for comparison.
// mode parameter controls PostgreSQL-specific normalization (IN to ANY conversion).
func normalizeCheckExpr(expr parser.Expr, mode GeneratorMode) parser.Expr {
	return normalizeCheckExprWith(expr, mode, true)
}

// normalizeCheckExprForOutput normalizes a CHECK constraint expression for DDL generation.
// Unlike normalizeCheckExpr it keeps IN as written, which the DDL needs in order to run (see
// normalizeComparisonExpr), and leaves ANY/ALL array elements in the order they were written:
// comparison canonicalizes both sides anyway, so reordering here would only rewrite the
// author's schema, discarding an order that often carries meaning (a status lifecycle, say).
func normalizeCheckExprForOutput(expr parser.Expr, mode GeneratorMode) parser.Expr {
	return normalizeCheckExprWith(expr, mode, false)
}

// normalizeTrimFunction canonicalizes parser implementations that represent TRIM
// or PostgreSQL's trim-family functions as a function call. PostgreSQL parser
// implementations may emit these functions either qualified or unqualified, so
// only non-pg_catalog qualified functions are excluded.
func normalizeTrimFunction(e *parser.FuncExpr, exprs parser.SelectExprs) (parser.Expr, bool) {
	name := strings.ToLower(e.Name.Name)
	direction := ""
	switch name {
	case "trim", "btrim":
	case "ltrim":
		direction = "leading"
	case "rtrim":
		direction = "trailing"
	default:
		return nil, false
	}
	if !e.Qualifier.IsEmpty() && !strings.EqualFold(e.Qualifier.Name, "pg_catalog") {
		return nil, false
	}

	args := make([]parser.Expr, len(exprs))
	for i, expr := range exprs {
		aliased, ok := expr.(*parser.AliasedExpr)
		if !ok {
			return nil, false
		}
		args[i] = aliased.Expr
	}

	switch len(args) {
	case 1:
		return &parser.TrimExpr{Direction: direction, String: args[0]}, true
	case 2:
		return &parser.TrimExpr{Direction: direction, TrimChar: args[1], String: args[0]}, true
	default:
		return nil, false
	}
}

// expandVariadicArray returns the arguments of a call with the array of its VARIADIC argument
// expanded. PostgreSQL writes jsonb_extract_path(j, 'a', 'b') as jsonb_extract_path(j, VARIADIC
// ARRAY['a', 'b']), and the parser drops the VARIADIC. These are the functions of pg_catalog it does
// so for: a VARIADIC "any" keeps its arguments, for which an array means something else.
func expandVariadicArray(call *parser.FuncExpr, args parser.SelectExprs) parser.SelectExprs {
	if !call.Qualifier.IsEmpty() && !parser.IsPgCatalog(call.Qualifier) || len(args) == 0 {
		return args
	}
	switch strings.ToLower(call.Name.Name) {
	case "json_extract_path", "json_extract_path_text", "jsonb_extract_path", "jsonb_extract_path_text":
	default:
		return args
	}
	last, ok := args[len(args)-1].(*parser.AliasedExpr)
	if !ok {
		return args
	}
	array, ok := last.Expr.(*parser.ArrayConstructor)
	if !ok {
		return args
	}
	expanded := slices.Clone(args[:len(args)-1])
	for _, element := range array.Elements {
		expanded = append(expanded, &parser.AliasedExpr{Expr: element})
	}
	return expanded
}

// forComparison is on when comparing and off when generating DDL; see normalizeComparisonExpr.
func normalizeCheckExprWith(expr parser.Expr, mode GeneratorMode, forComparison bool) parser.Expr {
	recur := func(expr parser.Expr, mode GeneratorMode) parser.Expr {
		return normalizeCheckExprWith(expr, mode, forComparison)
	}
	if expr == nil {
		return nil
	}

	switch e := expr.(type) {
	case *parser.IntervalExpr:
		if mode == GeneratorModePostgres {
			return normalizeExpr(e, mode)
		}
		return expr
	case *parser.CastExpr:
		// Numeric/money/interval casts fold to a value-independent form, so reuse the
		// value-context path; otherwise CHECK keeps its own cast simplification below.
		if mode == GeneratorModePostgres && e.Type != nil && parser.IsFoldableValueCastTypeName(strings.ToLower(e.Type.Type)) {
			if !forComparison {
				return &parser.CastExpr{Expr: recur(e.Expr, mode), Type: e.Type, Resolved: e.Resolved}
			}
			return normalizeExpr(e, mode)
		}
		// Remove certain casts that PostgreSQL simplifies
		// - text, character varying: Removed unless they have a length (see isUnsizedStringCastType)
		// - date, timestamp without time zone: Removed when cast from string literals
		// - time, time without time zone: Kept but normalized (PostgreSQL preserves these for precision)
		if e.Type != nil {
			if isUnsizedStringCastType(e.Type) && !e.Resolved && forComparison {
				return recur(e.Expr, mode)
			}

			normalizedTypeStr := normalizeTypeName(e.Type.Type, mode)

			// Remove date/timestamp casts from string literals
			// PostgreSQL simplifies '2020-01-01'::date to '2020-01-01' in CHECK constraints
			if normalizedTypeStr == "date" || normalizedTypeStr == "timestamp" {
				if val, ok := e.Expr.(*parser.SQLVal); ok && val.Type == parser.StrVal {
					return recur(e.Expr, mode)
				}
			}

			// Remove redundant array typecasts on ARRAY constructors
			// PostgreSQL normalizes ARRAY['a'::varchar]::text[] to ARRAY['a'::varchar::text]
			// by pushing down the array typecast to each element. Since we strip ::text casts
			// on elements, we also need to strip ::text[] on the ARRAY constructor itself.
			// e.g., ARRAY['a'::varchar]::text[] -> ARRAY['a'::varchar] (after stripping ::text[])
			//       ARRAY['a'::varchar::text]   -> ARRAY['a'::varchar] (after stripping ::text on element)
			// Empty arrays (ARRAY[]) need the typecast or PostgreSQL can't determine the type.
			normalizedExpr := recur(e.Expr, mode)
			// (ARRAY[...])::text[] is ARRAY[...]::text[]
			if arrayConstructor, isArrayConstructor := unwrapParenExpr(normalizedExpr).(*parser.ArrayConstructor); isArrayConstructor {
				// The DDL keeps the cast, which castArrayElements may move onto elements that print without it
				if _, isArrayType := arrayElementType(e.Type); isArrayType && len(arrayConstructor.Elements) > 0 && forComparison {
					return recur(castArrayElements(arrayConstructor, e.Type, mode), mode)
				}
			}

			// For time types, keep the cast but use normalized type name
			return &parser.CastExpr{
				Expr:     normalizedExpr,
				Type:     normalizedCheckCastType(e.Type, normalizedTypeStr, mode),
				Resolved: e.Resolved,
			}
		}
		return &parser.CastExpr{
			Expr:     recur(e.Expr, mode),
			Type:     e.Type,
			Resolved: e.Resolved,
		}
	case *parser.ParenExpr:
		normalized := recur(e.Expr, mode)
		if paren, ok := normalized.(*parser.ParenExpr); ok {
			return paren
		}
		// Unwrap parentheses around simple expressions (literals, column names, etc.)
		// MSSQL/PostgreSQL may add unnecessary parens like (1) instead of 1 or (name) instead of name.
		// AtTimeZoneExpr self-parenthesizes and CASE ... END is self-delimiting, so a wrapper
		// around them is redundant too. MySQL wraps CASE in parentheses. A :: cast binds tighter
		// than any operator, and puts parentheses around its own operand when it needs them.
		switch normalized.(type) {
		case *parser.SQLVal, *parser.ColName, *parser.AtTimeZoneExpr, *parser.CaseExpr, *parser.CastExpr:
			return normalized
		}
		return &parser.ParenExpr{Expr: normalized}
	case *parser.TrimExpr:
		direction := strings.ToLower(e.Direction)
		if direction == "both" {
			direction = ""
		}
		return &parser.TrimExpr{
			Direction: direction,
			TrimChar:  recur(e.TrimChar, mode),
			String:    recur(e.String, mode),
		}
	case *parser.AndExpr:
		// Normalize operands and unwrap unnecessary parentheses around them
		left := recur(e.Left, mode)
		right := recur(e.Right, mode)
		// MySQL adds parentheses around each operand in AND chains, so unwrap them
		left = unwrapOutermostParenExpr(left)
		right = unwrapOutermostParenExpr(right)
		return &parser.AndExpr{
			Left:  left,
			Right: right,
		}
	case *parser.OrExpr:
		// Normalize operands and unwrap unnecessary parentheses around them
		left := recur(e.Left, mode)
		right := recur(e.Right, mode)
		// MySQL adds parentheses around each operand in OR chains, so unwrap them
		// Always safe to unwrap in OR chains since OR has the lowest precedence
		left = unwrapOutermostParenExpr(left)
		right = unwrapOutermostParenExpr(right)

		// Try to convert OR chain of equality comparisons to IN expression
		// MSSQL transforms IN (a, b, c) to col=a OR col=b OR col=c
		// We normalize back to IN for comparison only; generated DDL keeps the chain as written.
		// The folded IN goes through the same normalization as a written IN; otherwise the
		// two spellings would not compare equal. Its operands are already normalized.
		if forComparison {
			if inExpr := tryConvertOrChainToIn(&parser.OrExpr{Left: left, Right: right}); inExpr != nil {
				return normalizeComparisonExpr(inExpr, mode, func(e parser.Expr, _ GeneratorMode) parser.Expr { return e }, forComparison)
			}
		}

		return &parser.OrExpr{
			Left:  left,
			Right: right,
		}
	case *parser.ConcatExpr:
		return &parser.ConcatExpr{
			Left:  recur(e.Left, mode),
			Right: recur(e.Right, mode),
		}
	case *parser.NotExpr:
		return normalizeNotExpr(recur(e.Expr, mode))
	case *parser.ComparisonExpr:
		return normalizeComparisonExpr(e, mode, recur, forComparison)
	case *parser.BinaryExpr:
		return &parser.BinaryExpr{
			Operator: e.Operator,
			Left:     recur(e.Left, mode),
			Right:    recur(e.Right, mode),
		}
	case *parser.UnaryExpr:
		return &parser.UnaryExpr{
			Operator: e.Operator,
			Expr:     recur(e.Expr, mode),
		}
	case *parser.AtTimeZoneExpr:
		return &parser.AtTimeZoneExpr{
			Expr: recur(e.Expr, mode),
			Zone: recur(e.Zone, mode),
		}
	case *parser.FuncExpr:
		normalizedExprs := util.TransformSlice(e.Exprs, func(arg parser.SelectExpr) parser.SelectExpr {
			if aliased, ok := arg.(*parser.AliasedExpr); ok {
				return &parser.AliasedExpr{
					Expr: recur(aliased.Expr, mode),
					As:   aliased.As,
				}
			}
			return arg
		})
		if mode == GeneratorModePostgres && forComparison {
			normalizedExprs = expandVariadicArray(e, normalizedExprs)
		}
		if normalized, ok := normalizeTrimFunction(e, normalizedExprs); ok {
			return normalized
		}
		if atz, ok := atTimeZoneFromTimezoneCall(mode, e.Qualifier, strings.ToLower(e.Name.Name), normalizedExprs); ok {
			return atz
		}
		// PostgreSQL 13 and earlier write SUBSTRING(x FROM f FOR t) as "substring"(x, f, t)
		if mode == GeneratorModePostgres && e.Qualifier.Name == "" && strings.EqualFold(e.Name.Name, "substring") && e.Over == nil &&
			(len(normalizedExprs) == 2 || len(normalizedExprs) == 3) {
			if args, ok := aliasedExprs(normalizedExprs); ok {
				substr := &parser.SubstrExpr{Name: &parser.AliasedExpr{Expr: args[0]}, From: args[1]}
				if len(args) == 3 {
					substr.To = args[2]
				}
				return substr
			}
		}
		funcName := foldFuncName(e.Name, mode)
		return &parser.FuncExpr{
			Qualifier: e.Qualifier,
			Name:      funcName,
			Distinct:  e.Distinct,
			Exprs:     normalizedExprs,
			Over:      e.Over,
		}
	case *parser.CaseExpr:
		// Each operand is delimited by keywords, so parentheses around it (MySQL wraps each
		// WHEN condition) are redundant.
		recurUnwrapped := func(expr parser.Expr) parser.Expr {
			return unwrapParenExpr(recur(expr, mode))
		}
		return &parser.CaseExpr{
			Expr: recurUnwrapped(e.Expr),
			Whens: util.TransformSlice(e.Whens, func(when *parser.When) *parser.When {
				return &parser.When{Cond: recurUnwrapped(when.Cond), Val: recurUnwrapped(when.Val)}
			}),
			Else: recurUnwrapped(e.Else),
		}
	case *parser.SubstrExpr:
		name := e.Name
		if aliased, ok := name.(*parser.AliasedExpr); ok {
			name = &parser.AliasedExpr{Expr: recur(aliased.Expr, mode), As: aliased.As}
		}
		return &parser.SubstrExpr{
			Name: name,
			From: recur(e.From, mode),
			To:   recur(e.To, mode),
		}
	case *parser.ArrayConstructor:
		normalizedElements := util.TransformSlice(e.Elements, func(elem parser.Expr) parser.Expr {
			return recur(elem, mode)
		})
		return &parser.ArrayConstructor{Elements: normalizedElements}
	case *parser.IsExpr:
		return &parser.IsExpr{
			Operator: e.Operator,
			Expr:     recur(e.Expr, mode),
		}
	case *parser.RangeCond:
		// PostgreSQL normalizes BETWEEN to >= AND <=
		// e.g., "score BETWEEN 0 AND 100" becomes "score >= 0 AND score <= 100"
		if mode == GeneratorModePostgres {
			left := recur(e.Left, mode)
			from := recur(e.From, mode)
			to := recur(e.To, mode)

			if e.Operator == parser.BetweenStr {
				// x BETWEEN a AND b -> x >= a AND x <= b
				return &parser.AndExpr{
					Left:  &parser.ComparisonExpr{Left: left, Operator: parser.GreaterEqualStr, Right: from},
					Right: &parser.ComparisonExpr{Left: left, Operator: parser.LessEqualStr, Right: to},
				}
			} else if e.Operator == parser.NotBetweenStr {
				// x NOT BETWEEN a AND b -> x < a OR x > b
				return &parser.OrExpr{
					Left:  &parser.ComparisonExpr{Left: left, Operator: parser.LessThanStr, Right: from},
					Right: &parser.ComparisonExpr{Left: left, Operator: parser.GreaterThanStr, Right: to},
				}
			}
		}
		return &parser.RangeCond{
			Operator: e.Operator,
			Left:     recur(e.Left, mode),
			From:     recur(e.From, mode),
			To:       recur(e.To, mode),
		}
	case parser.ValTuple:
		normalizedTuple := util.TransformSlice(e, func(elem parser.Expr) parser.Expr {
			return recur(elem, mode)
		})
		return parser.ValTuple(normalizedTuple)
	case *parser.ColName:
		// MySQL column names are case-insensitive even when quoted, and MySQL stores column
		// references quoted in the column's own case, so compare them in lowercase.
		if mode == GeneratorModeMysql && forComparison {
			return &parser.ColName{
				Name:      parser.NewIdent(strings.ToLower(e.Name.Name), false),
				Qualifier: e.Qualifier,
			}
		}
		// Normalize column names while preserving quoting information:
		// - Quoted identifiers that are NOT all lowercase preserve their case and remain quoted
		// - Quoted identifiers that ARE all lowercase are normalized to unquoted (since "id" = id)
		// - Unquoted identifiers are normalized to lowercase
		var qualifier Ident
		if !e.Qualifier.Name.IsEmpty() {
			qualifier = NewNormalizedIdent(e.Qualifier.Name)
		}
		return &parser.ColName{
			Name:      NewNormalizedIdent(e.Name),
			Qualifier: parser.TableName{Name: qualifier},
		}
	case *parser.TypedLiteral:
		if mode == GeneratorModePostgres && parser.IsFoldableValueCastTypeName(normalizeTypeName(e.Type, mode)) {
			return normalizeExpr(e, mode)
		}
		// Strip the prefix for temporal/json/uuid: pg_get_constraintdef emits typed
		// literals but user SQL writes bare ones; dropping it on both sides compares equal.
		return recur(e.Value, mode)
	case *parser.ConvertExpr:
		if mode == GeneratorModeMysql {
			return &parser.ConvertExpr{
				Action: e.Action,
				Expr:   recur(e.Expr, mode),
				Type:   normalizeMysqlConvertType(e.Type),
				Style:  e.Style,
			}
		}
		return expr
	default:
		// For all other expression types (literals, etc.), return as-is
		return expr
	}
}

// atTimeZoneFromTimezoneCall converts a PostgreSQL timezone(zone, ts) call into
// an AtTimeZoneExpr. PostgreSQL <14 renders "ts AT TIME ZONE zone" via pg_get_expr
// as this underlying function call, while >=14 renders the operator syntax, so
// canonicalizing the function form keeps a schema comparing equal across server
// versions. The argument expressions must already be normalized.
func atTimeZoneFromTimezoneCall(mode GeneratorMode, qualifier parser.Ident, funcName string, exprs parser.SelectExprs) (*parser.AtTimeZoneExpr, bool) {
	if mode != GeneratorModePostgres || funcName != "timezone" || len(exprs) != 2 {
		return nil, false
	}
	if !qualifier.IsEmpty() && !strings.EqualFold(qualifier.Name, "pg_catalog") {
		return nil, false
	}
	zone, zoneOk := exprs[0].(*parser.AliasedExpr)
	ts, tsOk := exprs[1].(*parser.AliasedExpr)
	if !zoneOk || !tsOk {
		return nil, false
	}
	return &parser.AtTimeZoneExpr{Expr: ts.Expr, Zone: zone.Expr}, true
}

// arrayElementType returns the element type of an array type, written t[] or t ARRAY
func arrayElementType(t *parser.ConvertType) (*parser.ConvertType, bool) {
	elementType := *t
	if t.Array {
		elementType.Array = false
		return &elementType, true
	}
	if base, ok := strings.CutSuffix(t.Type, "[]"); ok {
		elementType.Type = base
		return &elementType, true
	}
	return nil, false
}

// castArrayElements moves the cast of an ARRAY constructor to an array type onto its elements, as
// PostgreSQL stores ARRAY[i]::bigint[] as ARRAY[i::bigint]. Where the type resolver does not
// know the type, a column is taken to have it already, as PostgreSQL adds no cast then.
func castArrayElements(array *parser.ArrayConstructor, arrayType *parser.ConvertType, mode GeneratorMode) parser.Expr {
	elementType, _ := arrayElementType(arrayType)
	elementKey := parser.String(normalizeConvertType(elementType, mode))
	elements := util.TransformSlice(array.Elements, func(element parser.Expr) parser.Expr {
		switch e := element.(type) {
		case *parser.ArrayConstructor:
			return castArrayElements(e, arrayType, mode)
		case *parser.ColName:
			return element
		case *parser.SQLVal:
			if e.Type == parser.StrVal && e.DroppedCast == nil {
				return normalizeExpr(parser.NewStringCast(e, elementType), mode)
			}
		case *parser.CastExpr:
			if parser.String(normalizeConvertType(e.Type, mode)) == elementKey {
				return element
			}
		}
		return normalizeExpr(&parser.CastExpr{Expr: element, Type: elementType}, mode)
	})
	return &parser.ArrayConstructor{Elements: elements}
}

// isUnsizedStringCastType reports whether a cast is to text or character varying without a length,
// which PostgreSQL adds implicitly where a string of another string type is expected. A cast with
// a length truncates, so PostgreSQL never adds one.
func isUnsizedStringCastType(t *parser.ConvertType) bool {
	return isStringCastType(t) && t.Length == nil
}

func isStringCastType(t *parser.ConvertType) bool {
	switch strings.ToLower(t.Type) {
	case "text", "character varying", "varchar":
		return true
	}
	return false
}

// stripFuncResultTextCasts removes text/character varying casts applied to
// function call results, e.g. current_setting(...)::text -> current_setting(...).
// PostgreSQL drops such casts when they are no-ops while storing policy
// expressions, so they must be ignored when comparing policies. This is only
// safe for comparison; do not use the result to generate DDLs because casts on
// functions returning non-text types are semantically meaningful.
func stripFuncResultTextCasts(expr parser.Expr) parser.Expr {
	if expr == nil {
		return nil
	}

	switch e := expr.(type) {
	case *parser.CastExpr:
		inner := e.Expr
		if paren, ok := inner.(*parser.ParenExpr); ok {
			inner = paren.Expr
		}
		if _, isFunc := inner.(*parser.FuncExpr); isFunc && e.Type != nil {
			typeStr := strings.ToLower(e.Type.Type)
			if typeStr == "text" || typeStr == "character varying" {
				return stripFuncResultTextCasts(inner)
			}
		}
		return &parser.CastExpr{Expr: stripFuncResultTextCasts(e.Expr), Type: e.Type}
	case *parser.ParenExpr:
		return &parser.ParenExpr{Expr: stripFuncResultTextCasts(e.Expr)}
	case *parser.NotExpr:
		return &parser.NotExpr{Expr: stripFuncResultTextCasts(e.Expr)}
	case *parser.AndExpr:
		return &parser.AndExpr{Left: stripFuncResultTextCasts(e.Left), Right: stripFuncResultTextCasts(e.Right)}
	case *parser.OrExpr:
		return &parser.OrExpr{Left: stripFuncResultTextCasts(e.Left), Right: stripFuncResultTextCasts(e.Right)}
	case *parser.ConcatExpr:
		return &parser.ConcatExpr{Left: stripFuncResultTextCasts(e.Left), Right: stripFuncResultTextCasts(e.Right)}
	case *parser.ComparisonExpr:
		return &parser.ComparisonExpr{
			Operator: e.Operator,
			Left:     stripFuncResultTextCasts(e.Left),
			Right:    stripFuncResultTextCasts(e.Right),
			Escape:   stripFuncResultTextCasts(e.Escape),
			All:      e.All,
			Any:      e.Any,
		}
	case *parser.BinaryExpr:
		return &parser.BinaryExpr{
			Operator: e.Operator,
			Left:     stripFuncResultTextCasts(e.Left),
			Right:    stripFuncResultTextCasts(e.Right),
		}
	case *parser.RangeCond:
		return &parser.RangeCond{
			Operator: e.Operator,
			Left:     stripFuncResultTextCasts(e.Left),
			From:     stripFuncResultTextCasts(e.From),
			To:       stripFuncResultTextCasts(e.To),
		}
	case *parser.IsExpr:
		return &parser.IsExpr{Operator: e.Operator, Expr: stripFuncResultTextCasts(e.Expr)}
	case *parser.FuncExpr:
		exprs := make(parser.SelectExprs, len(e.Exprs))
		for i, arg := range e.Exprs {
			if aliased, ok := arg.(*parser.AliasedExpr); ok {
				exprs[i] = &parser.AliasedExpr{Expr: stripFuncResultTextCasts(aliased.Expr), As: aliased.As}
			} else {
				exprs[i] = arg
			}
		}
		return &parser.FuncExpr{
			Qualifier:   e.Qualifier,
			Name:        e.Name,
			Distinct:    e.Distinct,
			Exprs:       exprs,
			WithinGroup: e.WithinGroup,
			Over:        e.Over,
		}
	default:
		// Other node types are returned as-is; casts nested inside them are
		// simply not stripped, which only makes the comparison more conservative
		return expr
	}
}

// normalizeExpr normalizes an expression.
// This is similar to normalizeCheckExpr but tailored for other contexts.
func normalizeExpr(expr parser.Expr, mode GeneratorMode) parser.Expr {
	if expr == nil {
		return nil
	}

	switch e := expr.(type) {
	case *parser.ColName:
		// Normalize column name and qualifier while preserving quoting:
		// - Quoted identifiers that are NOT all lowercase preserve their case and remain quoted
		// - Quoted identifiers that ARE all lowercase are normalized to unquoted (since "id" = id)
		// - Unquoted identifiers are normalized to lowercase
		// For Postgres and MySQL, remove table qualifiers (e.g., "users.name" -> "name")
		var qualifier Ident
		if !e.Qualifier.Name.IsEmpty() {
			// For Postgres and MySQL, remove table qualifiers
			if mode != GeneratorModePostgres && mode != GeneratorModeMysql {
				qualifier = NewNormalizedIdent(e.Qualifier.Name)
			}
		}
		return &parser.ColName{
			Name:      NewNormalizedIdent(e.Name),
			Qualifier: parser.TableName{Name: qualifier},
		}
	case *parser.ArrayConstructor:
		elements := util.TransformSlice(e.Elements, func(elem parser.Expr) parser.Expr {
			return normalizeExpr(elem, mode)
		})
		return &parser.ArrayConstructor{Elements: elements}
	case *parser.FuncExpr:
		funcName := strings.ToLower(e.Name.Name)
		// For PostgreSQL, normalize date/time function calls to keywords
		// The generic parser parses CURRENT_DATE in parentheses as a function call,
		// but without parentheses as a keyword (SQLVal with ValArg type)
		// e.g., (CURRENT_DATE) -> current_date(), but CURRENT_DATE -> current_date
		if mode == GeneratorModePostgres && len(e.Exprs) == 0 {
			switch funcName {
			case "current_date", "current_time", "current_timestamp":
				return parser.NewValArg(funcName)
			}
		}
		normalized := normalizeFuncExpr(e, mode, true)
		if atz, ok := atTimeZoneFromTimezoneCall(mode, e.Qualifier, funcName, normalized.Exprs); ok {
			return atz
		}
		return normalized
	case *parser.CastExpr:
		normalizedExpr := normalizeExpr(e.Expr, mode)
		// For PostgreSQL, unwrap unnecessary parentheses around simple expressions in casts
		// PostgreSQL adds parentheses like (amount)::numeric, but we want to normalize to amount::numeric
		if mode == GeneratorModePostgres {
			if parenExpr, ok := normalizedExpr.(*parser.ParenExpr); ok {
				if _, isColName := parenExpr.Expr.(*parser.ColName); isColName {
					normalizedExpr = parenExpr.Expr
				}
			}

			// Remove redundant casts that PostgreSQL adds for typed literals
			// PostgreSQL adds ::type casts when storing typed literals like DATE '2024-01-01'
			// We strip these redundant casts to generate cleaner DDL
			// However, we preserve necessary casts like ::interval, ::bpchar, ::json, ::jsonb, and numeric casts
			if e.Type != nil {
				typeStr := parser.PostgresTypeName(strings.ToLower(e.Type.Type))
				// Only strip casts on simple string literals (not in expressions)
				if sqlVal, ok := normalizedExpr.(*parser.SQLVal); ok {
					// Handle string literals
					if sqlVal.Type == parser.StrVal {
						// PostgreSQL stores negative numbers as string literals with casts like '-20'::integer
						// We convert these back to plain numeric literals
						switch typeStr {
						case "integer", "int", "bigint", "smallint":
							// Convert numeric string to actual numeric literal
							// This unwraps '-20'::integer -> -20
							return parser.NewIntVal(sqlVal.Val)
						case "numeric", "decimal", "real", "double precision":
							return parser.NewFloatVal(sqlVal.Val)
						case "boolean":
							// PostgreSQL folds `boolean 'true'` / `'t'::boolean` into the bare
							// constant `true`, so collapse the cast to a bool literal to match.
							if b, ok := parsePostgresBoolLiteral(sqlVal.Val); ok {
								return parser.NewBoolSQLVal(b)
							}
						case "text", "character varying":
							// Strip redundant text casts on string literals
							return normalizedExpr
						case "date", "time", "timestamp", "timestamp without time zone":
							// Strip date/time casts on literals (PostgreSQL adds these for typed literals)
							return normalizedExpr
						case "money", "smallmoney":
							// '1.00'::money and read-back '$1.00'::money must converge.
							if canon, ok := canonicalizeMoneyText(sqlVal.Val); ok {
								return &parser.CastExpr{Expr: parser.NewStrVal(canon), Type: &parser.ConvertType{Type: "money"}}
							}
						case "interval":
							if canon, ok := canonicalizeIntervalText(sqlVal.Val); ok {
								return &parser.CastExpr{Expr: parser.NewStrVal(canon), Type: &parser.ConvertType{Type: "interval"}}
							}
						default:
							slog.Debug("unhandled cast type in normalizeCastExpr", "type", typeStr)
						}
					} else if sqlVal.Type == parser.IntVal || sqlVal.Type == parser.FloatVal {
						// Handle numeric literals that already have explicit types
						// PostgreSQL adds redundant casts like 100::numeric or 3.14::double precision
						// Strip these redundant casts when casting to numeric types
						switch typeStr {
						case "integer", "int", "bigint", "smallint", "numeric", "decimal", "real", "double precision":
							// The value is already a numeric literal, no cast needed
							return normalizedExpr
						}
					}
				}
				// Strip redundant text/character varying casts on column names
				// PostgreSQL adds these implicitly when comparing varchar columns
				// e.g., (status)::text = 'active'::text → status = 'active'
				// A string cast under it is the c::character varying(3) that PostgreSQL wraps in an
				// implicit ::text
				if isUnsizedStringCastType(e.Type) && !e.Resolved {
					switch operand := normalizedExpr.(type) {
					case *parser.ColName:
						return normalizedExpr
					case *parser.CastExpr:
						if operand.Type != nil && isStringCastType(operand.Type) {
							return normalizedExpr
						}
					}
				}

				// Strip redundant casts on NULL values and normalize to lowercase
				// PostgreSQL stores DEFAULT NULL as NULL::type, but we normalize to just null
				// (matching the lexer's keyword normalization to lowercase)
				if sqlVal, ok := normalizedExpr.(*parser.SQLVal); ok && sqlVal.Type == parser.ValArg {
					if strings.EqualFold(sqlVal.Val, "null") {
						// Strip all type casts on NULL and return lowercase null (matching lexer)
						return parser.NewValArg("null")
					}
				}
				// Preserve all other casts (interval, bpchar, json, jsonb, etc.)

				// Remove redundant implicit casts that PostgreSQL adds for function arguments
				// e.g., expr::bigint::double precision -> expr::bigint
				// PostgreSQL adds these when a function expects double precision but gets bigint
				if typeStr == "double precision" || typeStr == "real" {
					if innerCast, ok := normalizedExpr.(*parser.CastExpr); ok {
						innerTypeStr := strings.ToLower(innerCast.Type.Type)
						// If the inner cast is to an integer type, remove the outer double precision cast
						if innerTypeStr == "bigint" || innerTypeStr == "integer" || innerTypeStr == "smallint" {
							return innerCast
						}
					}
				}

				// Remove redundant array typecasts on ARRAY constructors
				// PostgreSQL normalizes ARRAY[expr::type]::type[] to ARRAY[(expr)::type]
				// The array typecast is redundant since the ARRAY constructor already produces the right type
				// e.g., ARRAY[current_date::text]::text[] -> ARRAY[(CURRENT_DATE)::text]
				// HOWEVER: Empty arrays (ARRAY[]) NEED the typecast or PostgreSQL can't determine the type
				if arrayConstructor, isArrayConstructor := normalizedExpr.(*parser.ArrayConstructor); isArrayConstructor {
					if _, isArrayType := arrayElementType(e.Type); isArrayType {
						// This is an array type (e.g., text[], int[])
						// Only strip the typecast if the array is NOT empty
						if len(arrayConstructor.Elements) > 0 {
							return castArrayElements(arrayConstructor, e.Type, mode)
						}
						// Empty array: preserve the typecast (ARRAY[]::int[] is required)
					}
				}
			}
		}

		// Normalize the type name in the cast expression to handle type aliases
		// e.g., int[]::int[] should become int[]::integer[]
		return &parser.CastExpr{
			Expr:     normalizedExpr,
			Type:     normalizeConvertType(e.Type, mode),
			Resolved: e.Resolved,
		}
	case *parser.ParenExpr:
		normalizedInner := normalizeExpr(e.Expr, mode)
		// For PostgreSQL and MySQL, unwrap parentheses around most expressions to normalize
		// Both databases add parentheses around many expressions, but we want a canonical form
		// We always unwrap ParenExpr during normalization to get a canonical form
		// The only exception is when parentheses are around complex nested expressions
		// where they're needed for precedence (like CASE inside a larger expression)
		if mode == GeneratorModePostgres || mode == GeneratorModeMysql {
			// Preserve parentheses around COLLATE expressions, as they're semantically significant
			if _, isCollate := normalizedInner.(*parser.CollateExpr); isCollate {
				return &parser.ParenExpr{
					Expr: normalizedInner,
				}
			}
			// Always unwrap single-layer parentheses for normalization
			// This handles cases like (NOT deleted), (a = 1), ((col)::type), etc.
			return normalizedInner
		}
		return &parser.ParenExpr{
			Expr: normalizedInner,
		}
	case *parser.NotExpr:
		return normalizeNotExpr(normalizeExpr(e.Expr, mode))
	case *parser.ComparisonExpr:
		return normalizeComparisonExpr(e, mode, normalizeExpr, true)
	case *parser.AndExpr:
		return &parser.AndExpr{
			Left:  normalizeExpr(e.Left, mode),
			Right: normalizeExpr(e.Right, mode),
		}
	case *parser.OrExpr:
		return &parser.OrExpr{
			Left:  normalizeExpr(e.Left, mode),
			Right: normalizeExpr(e.Right, mode),
		}
	case *parser.ConcatExpr:
		return &parser.ConcatExpr{
			Left:  normalizeExpr(e.Left, mode),
			Right: normalizeExpr(e.Right, mode),
		}
	case *parser.BinaryExpr:
		return &parser.BinaryExpr{
			Operator: e.Operator,
			Left:     normalizeExpr(e.Left, mode),
			Right:    normalizeExpr(e.Right, mode),
		}
	case *parser.UnaryExpr:
		normalized := normalizeExpr(e.Expr, mode)

		// Collapse UnaryExpr with minus/plus on numeric literals to SQLVal
		// This ensures "-20" and "- 20" (unary minus on 20) are treated the same
		if sqlVal, ok := normalized.(*parser.SQLVal); ok {
			switch e.Operator {
			case parser.UMinusStr:
				switch sqlVal.Type {
				case parser.IntVal:
					// Create negative integer: -N
					if sqlVal.Val[0] == '-' {
						// Double negative: --N → N
						return parser.NewIntVal(sqlVal.Val[1:])
					} else {
						return parser.NewIntVal("-" + sqlVal.Val)
					}
				case parser.FloatVal:
					// Create negative float: -N.M
					if sqlVal.Val[0] == '-' {
						// Double negative: --N.M → N.M
						return parser.NewFloatVal(sqlVal.Val[1:])
					} else {
						return parser.NewFloatVal("-" + sqlVal.Val)
					}
				}
			case parser.UPlusStr:
				// Unary plus has no effect on numeric values
				switch sqlVal.Type {
				case parser.IntVal, parser.FloatVal:
					return sqlVal
				}
			}
		}

		return &parser.UnaryExpr{
			Operator: e.Operator,
			Expr:     normalized,
		}
	case *parser.IsExpr:
		return &parser.IsExpr{
			Operator: e.Operator,
			Expr:     normalizeExpr(e.Expr, mode),
		}
	case *parser.Subquery:
		// Recurse into subquery SELECT so that nested FROM clauses receive the
		// same normalization as the outer SELECT (notably database-prefix
		// stripping on MySQL — MariaDB's SHOW CREATE VIEW emits `db.table`
		// everywhere including subquery FROM clauses, but user-written DDL
		// rarely does, causing spurious view re-creations on every diff).
		return &parser.Subquery{
			Select: normalizeViewDefinition(e.Select, mode, nil),
		}
	case *parser.ExtractExpr:
		// Only the comparison for PostgreSQL puts back the parentheses that normalization drops
		return &parser.ExtractExpr{Field: e.Field, Source: canonicalParens(normalizeExpr(e.Source, mode))}
	case *parser.ExistsExpr:
		return &parser.ExistsExpr{Subquery: normalizeExpr(e.Subquery, mode).(*parser.Subquery)}
	case *parser.ConvertExpr:
		// Normalize CAST(expr AS type) to expr::type (CastExpr) for consistency
		// PostgreSQL represents both forms identically in its internal representation
		if mode == GeneratorModePostgres && e.Action == parser.CastStr {
			return normalizeExpr(&parser.CastExpr{
				Expr: e.Expr,
				Type: e.Type,
			}, mode)
		}
		convertType := e.Type
		if mode == GeneratorModeMysql {
			convertType = normalizeMysqlConvertType(convertType)
		}
		return &parser.ConvertExpr{
			Action: e.Action,
			Expr:   normalizeExpr(e.Expr, mode),
			Type:   convertType,
			Style:  e.Style,
		}
	case *parser.CollateExpr:
		return &parser.CollateExpr{
			Expr:    normalizeExpr(e.Expr, mode),
			Charset: strings.ToLower(e.Charset),
		}
	case *parser.AtTimeZoneExpr:
		// Recurse so the ::text cast PostgreSQL adds to the zone is stripped.
		return &parser.AtTimeZoneExpr{
			Expr: normalizeExpr(e.Expr, mode),
			Zone: normalizeExpr(e.Zone, mode),
		}
	case *parser.CaseExpr:
		normalizedWhens := make([]*parser.When, len(e.Whens))
		for i, when := range e.Whens {
			normalizedWhens[i] = &parser.When{
				Cond: normalizeExpr(when.Cond, mode),
				Val:  normalizeExpr(when.Val, mode),
			}
		}
		normalizedElse := normalizeExpr(e.Else, mode)
		// PostgreSQL adds ELSE NULL to CASE expressions, normalize it away
		if _, ok := normalizedElse.(*parser.NullVal); ok {
			normalizedElse = nil
		}
		// Also handle ELSE NULL::type (cast to null)
		if castExpr, ok := normalizedElse.(*parser.CastExpr); ok {
			if _, isNull := castExpr.Expr.(*parser.NullVal); isNull {
				normalizedElse = nil
			}
		}
		return &parser.CaseExpr{
			Expr:  normalizeExpr(e.Expr, mode),
			Whens: normalizedWhens,
			Else:  normalizedElse,
		}
	case *parser.TypedLiteral:
		// PostgreSQL folds a typed literal into a plain catalog constant and reads it back
		// without the type prefix. Temporal literals keep their value as a bare string
		// (DATE '2024-01-01' -> '2024-01-01', TIME '12:00:00' -> '12:00:00'), while
		// numeric/integer/boolean literals collapse further (numeric '1.5' -> 1.5,
		// int '1' -> 1, boolean 'true' -> true). Route the latter group through the cast
		// normalization that already canonicalizes the equivalent '1.5'::numeric read-back
		// form so the typed-literal spelling round-trips against the read-back state.
		if mode == GeneratorModePostgres {
			normalizedType := normalizeTypeName(e.Type, mode)
			switch normalizedType {
			case "integer", "bigint", "smallint", "decimal", "real", "double precision", "boolean",
				"money", "smallmoney":
				return normalizeExpr(&parser.CastExpr{
					Expr: e.Value,
					Type: &parser.ConvertType{Type: normalizedType},
				}, mode)
			}
			return normalizeExpr(e.Value, mode)
		}
		return expr
	case *parser.IntervalExpr:
		// Fold to `'<interval_out>'::interval` so `interval '1' year`, `interval '1 day'`
		// and PG's read-back all converge.
		if mode == GeneratorModePostgres {
			if strVal, ok := e.Expr.(*parser.SQLVal); ok && strVal.Type == parser.StrVal {
				text := strVal.Val
				if e.Unit != "" {
					// A field qualifier truncates the value to that field's precision.
					text = truncateNumericText(strVal.Val) + " " + e.Unit
				}
				if canon, ok := canonicalizeIntervalText(text); ok {
					return &parser.CastExpr{
						Expr: parser.NewStrVal(canon),
						Type: &parser.ConvertType{Type: "interval"},
					}
				}
			}
		}
		return expr
	default:
		// For literals and other types, return as-is
		return expr
	}
}

// foldFuncName lowercases an unquoted function name as PostgreSQL does. A quoted one keeps its
// case, since "MyFn" and myfn name different functions.
func foldFuncName(name parser.Ident, mode GeneratorMode) parser.Ident {
	if mode == GeneratorModePostgres && name.Quoted {
		return NewNormalizedIdent(name)
	}
	return parser.NewIdent(strings.ToLower(name.Name), false)
}

// normalizeFuncExpr normalizes a function call's name and arguments, keeping it a function call
func normalizeFuncExpr(e *parser.FuncExpr, mode GeneratorMode, flattenArrays bool) *parser.FuncExpr {
	funcName := strings.ToLower(e.Name.Name)
	normalizedExprs := parser.SelectExprs{}
	for _, arg := range e.Exprs {
		// For Postgres, check for ARRAY constructors BEFORE normalizing
		// PostgreSQL standardizes function arguments to use ARRAY['a', 'b'] notation
		// but users may write them expanded as 'a', 'b', so we expand for comparison
		// e.g., jsonb_extract_path_text(payload, ARRAY['amount']) -> jsonb_extract_path_text(payload, 'amount')
		// e.g., jsonb_extract_path_text(payload, ARRAY['a', 'b']) -> jsonb_extract_path_text(payload, 'a', 'b')
		// However, do NOT expand for ANY/ALL/SOME functions as they require the ARRAY constructor
		// The direct arguments of an ordered-set aggregate are not flattened either:
		// percentile_cont(ARRAY[0.5]) returns an array and percentile_cont(0.5) a scalar
		if flattenArrays && len(e.WithinGroup) == 0 && mode == GeneratorModePostgres && funcName != "any" && funcName != "all" && funcName != "some" {
			if aliased, ok := arg.(*parser.AliasedExpr); ok {
				if arrayConstr, ok := aliased.Expr.(*parser.ArrayConstructor); ok && len(arrayConstr.Elements) > 0 {
					// Expand ARRAY elements into separate normalized arguments
					for _, elem := range arrayConstr.Elements {
						normalizedExprs = append(normalizedExprs, &parser.AliasedExpr{
							Expr: normalizeExpr(elem, mode),
						})
					}
					continue
				}
			}
		}

		// Not an ARRAY, normalize normally
		normalized := normalizeSelectExpr(arg, mode)
		// See normalizeWithinGroup for the casts on the direct arguments of an ordered-set aggregate.
		// They are stripped after normalization, which turns CAST(x AS t) into a cast too.
		if aliased, ok := normalized.(*parser.AliasedExpr); ok && mode == GeneratorModePostgres && len(e.WithinGroup) > 0 {
			normalized = &parser.AliasedExpr{Expr: stripCastsAndParens(aliased.Expr), As: aliased.As}
		}
		normalizedExprs = append(normalizedExprs, normalized)
	}
	normalizedName := e.Name
	if mode == GeneratorModePostgres {
		normalizedName = foldFuncName(e.Name, mode)
	}
	// WITHIN GROUP is compared only for PostgreSQL, as it was ignored before ordered-set aggregates
	// were supported
	var withinGroup parser.OrderBy
	if len(e.WithinGroup) > 0 && mode == GeneratorModePostgres {
		withinGroup = normalizeWithinGroup(e.WithinGroup, mode)
	}
	return &parser.FuncExpr{
		Qualifier:   e.Qualifier,
		Name:        normalizedName,
		Distinct:    e.Distinct,
		Exprs:       normalizedExprs,
		WithinGroup: withinGroup,
		Over:        e.Over,
	}
}

// normalizeWithinGroup normalizes the ORDER BY of WITHIN GROUP. PostgreSQL casts the arguments of
// an ordered-set aggregate to its signature and, for a hypothetical-set aggregate such as rank(),
// to the common type of the direct arguments and the ordering, putting the casts on either side:
// percentile_cont(0.5) WITHIN GROUP (ORDER BY a) is stored as
// percentile_cont((0.5)::double precision) WITHIN GROUP (ORDER BY ((a)::double precision)).
// Which casts it adds is unknown without type lookups, so the casts on both are ignored.
func normalizeWithinGroup(orderBy parser.OrderBy, mode GeneratorMode) parser.OrderBy {
	normalized := normalizeOrderBy(orderBy, mode)
	for _, order := range normalized {
		order.Expr = stripCastsAndParens(order.Expr)
	}
	return normalized
}

// normalizeSelectExprs normalizes SELECT expressions for comparison
func normalizeSelectExprs(exprs parser.SelectExprs, mode GeneratorMode) parser.SelectExprs {
	normalized := make(parser.SelectExprs, len(exprs))
	for i, expr := range exprs {
		normalized[i] = normalizeOutputSelectExpr(expr, mode)
	}
	return normalized
}

// normalizeOutputSelectExpr normalizes an output column of a view's select list. When
// normalization changes its default name in PostgreSQL, such as by folding "1::integer" (int4)
// into "1" (?column?), the name is kept as an alias, as PostgreSQL stores "1 AS int4".
func normalizeOutputSelectExpr(expr parser.SelectExpr, mode GeneratorMode) parser.SelectExpr {
	normalized := normalizeSelectExpr(expr, mode)
	aliased, ok := expr.(*parser.AliasedExpr)
	if !ok || mode != GeneratorModePostgres {
		return normalized
	}
	normalizedAliased := normalized.(*parser.AliasedExpr)
	if !normalizedAliased.As.IsEmpty() {
		return normalized
	}
	// The name is the alias normalizeSelectExpr stripped as a default name, or the default name
	name := aliased.As
	if name.IsEmpty() {
		if name, ok = selectExprOutputName(aliased.Expr, mode); !ok {
			return normalized
		}
	}
	if name.Name == "?column?" {
		return normalized
	}
	if normalizedName, ok := selectExprOutputName(normalizedAliased.Expr, mode); ok && strings.EqualFold(normalizedName.Name, name.Name) {
		return normalized
	}
	return &parser.AliasedExpr{Expr: normalizedAliased.Expr, As: name}
}

// normalizeSelectExpr normalizes a single SELECT expression for views
func normalizeSelectExpr(expr parser.SelectExpr, mode GeneratorMode) parser.SelectExpr {
	switch e := expr.(type) {
	case *parser.AliasedExpr:
		as := e.As
		normalizedExpr := normalizeExpr(e.Expr, mode)
		// The parentheses normalizeExpr keeps around COLLATE are redundant for a whole output column
		if paren, ok := normalizedExpr.(*parser.ParenExpr); ok && mode == GeneratorModePostgres {
			normalizedExpr = paren.Expr
		}
		// For PostgreSQL, strip the aliases it adds when storing a view, such as "now() AS now",
		// "(a)::integer AS a" and "1 AS "?column?"". A quoted alias differing in case renames the column.
		if mode == GeneratorModePostgres && !as.IsEmpty() {
			if name, ok := selectExprOutputName(e.Expr, mode); (ok && NewNormalizedIdent(name) == NewNormalizedIdent(as)) || as.Name == "?column?" {
				as = parser.NewIdent("", false)
			}
		}
		// For MySQL, strip redundant aliases where the alias matches the column name
		// MySQL adds "column_name as column_name" which is redundant
		if mode == GeneratorModeMysql && !as.IsEmpty() {
			if colName, ok := e.Expr.(*parser.ColName); ok {
				if strings.EqualFold(colName.Name.Name, as.Name) {
					// The alias is the same as the column name, strip it
					as = parser.NewIdent("", false)
				}
			}
		}
		return &parser.AliasedExpr{
			Expr: normalizedExpr,
			As:   as,
		}
	case *parser.StarExpr:
		return e
	default:
		return expr
	}
}

// normalizeIndexHints rewrites index hints to one index per hint in a fixed order.
// MySQL stores `USE INDEX (a, b)` in a view as `USE INDEX (b) USE INDEX (a)`.
// The order matters to MySQL only when `USE INDEX ()` is combined with another USE INDEX,
// which this comparison does not tell apart.
func normalizeIndexHints(hints []*parser.IndexHint) []*parser.IndexHint {
	var normalized []*parser.IndexHint
	for _, hint := range hints {
		if len(hint.Indexes) == 0 {
			normalized = append(normalized, hint)
		}
		for _, index := range hint.Indexes {
			normalized = append(normalized, &parser.IndexHint{Type: hint.Type, For: hint.For, Indexes: []Ident{index}})
		}
	}
	slices.SortFunc(normalized, func(a, b *parser.IndexHint) int {
		return strings.Compare(strings.ToLower(parser.String(a)), strings.ToLower(parser.String(b)))
	})
	return normalized
}

// normalizeTableExprs normalizes FROM clause table expressions
func normalizeTableExprs(exprs parser.TableExprs, mode GeneratorMode, tableLookup TableLookupFunc) parser.TableExprs {
	normalized := make(parser.TableExprs, len(exprs))
	for i, expr := range exprs {
		normalized[i] = normalizeTableExpr(expr, mode, tableLookup)
	}
	return normalized
}

// normalizeTableExpr normalizes a single TableExpr
func normalizeTableExpr(expr parser.TableExpr, mode GeneratorMode, tableLookup TableLookupFunc) parser.TableExpr {
	if expr == nil {
		return nil
	}

	switch e := expr.(type) {
	case *parser.AliasedTableExpr:
		normalizedExpr := e.Expr
		switch tableExpr := e.Expr.(type) {
		case parser.TableName:
			// MySQL stores views with database.table references, but we want just table names.
			if mode == GeneratorModeMysql {
				// Remove the database/schema part, keep only the table name
				normalizedExpr = parser.TableName{
					Schema: Ident{}, // Remove schema/database
					Name:   tableExpr.Name,
				}
			}
		case *parser.Subquery:
			normalizedExpr = &parser.Subquery{
				Select: normalizeViewDefinition(tableExpr.Select, mode, tableLookup),
			}
		}
		as := e.As
		lateral := e.Lateral
		columns := e.Columns
		if mode == GeneratorModePostgres {
			switch tableExpr := e.Expr.(type) {
			case *parser.FuncExpr:
				// ARRAY[a, b] is not flattened: unnest(ARRAY[a, b]) and unnest(a, b) differ in FROM
				normalizedExpr = normalizeFuncExpr(tableExpr, mode, false)
				// LATERAL is a noise word for a function, and PostgreSQL adds it whenever the function
				// references an earlier FROM item
				lateral = false
				columns, as = completeTableFunctionAliases(tableExpr, e.WithOrdinality, as, columns)
			case *parser.Subquery:
				columns = completeSubqueryColumnAliases(tableExpr, normalizedExpr.(*parser.Subquery), columns)
			}
			if columns != nil {
				columns = util.TransformSlice(columns, NewNormalizedIdent)
			}
		}
		return &parser.AliasedTableExpr{
			Expr:           normalizedExpr,
			Partitions:     e.Partitions,
			As:             as,
			Columns:        columns,
			TableHints:     e.TableHints,
			IndexHints:     normalizeIndexHints(e.IndexHints),
			Lateral:        lateral,
			WithOrdinality: e.WithOrdinality,
		}
	case *parser.JoinTableExpr:
		return &parser.JoinTableExpr{
			LeftExpr:  normalizeTableExpr(e.LeftExpr, mode, tableLookup),
			Join:      e.Join,
			RightExpr: normalizeTableExpr(e.RightExpr, mode, tableLookup),
			Condition: normalizeJoinCondition(e.Condition, mode),
		}
	case *parser.ParenTableExpr:
		// PostgreSQL and MariaDB add parentheses around JOINs when storing views.
		// Unwrap these to get a canonical form.
		if (mode == GeneratorModePostgres || mode == GeneratorModeMysql) && len(e.Exprs) == 1 {
			// Single expression in parentheses - unwrap it
			return normalizeTableExpr(e.Exprs[0], mode, tableLookup)
		}
		// Multiple expressions - normalize but keep parens
		normalized := make(parser.TableExprs, len(e.Exprs))
		for i, expr := range e.Exprs {
			normalized[i] = normalizeTableExpr(expr, mode, tableLookup)
		}
		return &parser.ParenTableExpr{Exprs: normalized}
	default:
		return expr
	}
}

// completeTableFunctionAliases fills in the aliases PostgreSQL gives a function in FROM. A function
// without an alias is aliased by its name, and the only output column of a scalar function is
// named after the alias, followed by "ordinality" for WITH ORDINALITY:
// "unnest(x) WITH ORDINALITY" becomes "unnest(x) WITH ORDINALITY unnest(unnest, ordinality)".
// This assumes a scalar function. A function returning a composite type gets all its column names,
// which needs the function's signature.
func completeTableFunctionAliases(funcExpr *parser.FuncExpr, withOrdinality bool, as Ident, columns parser.Columns) (parser.Columns, Ident) {
	if as.IsEmpty() {
		as = funcExpr.Name
	}
	if len(columns) == 0 {
		columns = parser.Columns{as}
	}
	if withOrdinality && len(columns) == 1 {
		columns = append(slices.Clone(columns), parser.NewIdent("ordinality", false))
	}
	return columns, as
}

// completeSubqueryColumnAliases fills a partial column alias list with the subquery's own output
// names, as PostgreSQL does: "(SELECT 1, 2) s(x)" becomes
// "(SELECT 1 AS "?column?", 2 AS "?column?") s(x, "?column?")".
func completeSubqueryColumnAliases(subquery *parser.Subquery, normalized *parser.Subquery, columns parser.Columns) parser.Columns {
	if len(columns) == 0 {
		return columns
	}
	outputs := extractSelectOutputColumns(subquery.Select, normalized.Select, GeneratorModePostgres)
	if len(columns) >= len(outputs) {
		return columns
	}
	return append(slices.Clone(columns), outputs[len(columns):]...)
}

// normalizeJoinCondition normalizes the JOIN ON/USING condition
func normalizeJoinCondition(cond parser.JoinCondition, mode GeneratorMode) parser.JoinCondition {
	if cond.On != nil {
		// For PostgreSQL and MySQL, preserve table qualifiers in JOIN ON clauses
		// They're needed for disambiguation (e.g., "u.id = o.user_id")
		// We only normalize the expression structure (parentheses, etc.), not column qualifiers
		return parser.JoinCondition{
			On:    normalizeExprPreservingQualifiers(cond.On, mode),
			Using: cond.Using,
		}
	}
	return cond
}

// normalizeExprPreservingQualifiers is like normalizeExpr but preserves table qualifiers in column references
// This is used for JOIN ON clauses where qualifiers are semantically important
func normalizeExprPreservingQualifiers(expr parser.Expr, mode GeneratorMode) parser.Expr {
	if expr == nil {
		return nil
	}

	switch e := expr.(type) {
	case *parser.ColName:
		// Keep the qualifier but normalize the names to lowercase
		qualifierStr := ""
		if !e.Qualifier.Name.IsEmpty() {
			qualifierStr = normalizeName(e.Qualifier.Name.Name)
		}
		nameStr := normalizeName(e.Name.Name)

		return &parser.ColName{
			Name: parser.NewIdent(nameStr, false),
			Qualifier: parser.TableName{
				Name: parser.NewIdent(qualifierStr, false),
			},
		}
	case *parser.AndExpr:
		return &parser.AndExpr{
			Left:  normalizeExprPreservingQualifiers(e.Left, mode),
			Right: normalizeExprPreservingQualifiers(e.Right, mode),
		}
	case *parser.OrExpr:
		return &parser.OrExpr{
			Left:  normalizeExprPreservingQualifiers(e.Left, mode),
			Right: normalizeExprPreservingQualifiers(e.Right, mode),
		}
	case *parser.ConcatExpr:
		return &parser.ConcatExpr{
			Left:  normalizeExprPreservingQualifiers(e.Left, mode),
			Right: normalizeExprPreservingQualifiers(e.Right, mode),
		}
	case *parser.ComparisonExpr:
		return &parser.ComparisonExpr{
			Operator: normalizeOperator(e.Operator, mode),
			Left:     normalizeExprPreservingQualifiers(e.Left, mode),
			Right:    normalizeExprPreservingQualifiers(e.Right, mode),
			Escape:   normalizeExprPreservingQualifiers(e.Escape, mode),
		}
	case *parser.ParenExpr:
		normalizedInner := normalizeExprPreservingQualifiers(e.Expr, mode)
		// For PostgreSQL and MySQL, unwrap unnecessary parentheses
		if mode == GeneratorModePostgres || mode == GeneratorModeMysql {
			return normalizedInner
		}
		return &parser.ParenExpr{Expr: normalizedInner}
	default:
		// For other expressions, use the regular normalizeExpr
		return normalizeExpr(expr, mode)
	}
}

// normalizeWhere normalizes WHERE clause
func normalizeWhere(where *parser.Where, mode GeneratorMode) *parser.Where {
	if where == nil {
		return nil
	}
	return &parser.Where{
		Type: where.Type,
		Expr: normalizeExpr(where.Expr, mode),
	}
}

// normalizeGroupBy normalizes GROUP BY clause
func normalizeGroupBy(groupBy parser.GroupBy, mode GeneratorMode) parser.GroupBy {
	normalized := make(parser.GroupBy, len(groupBy))
	for i, expr := range groupBy {
		normalized[i] = normalizeExpr(expr, mode)
	}
	return normalized
}

// normalizeOrderBy normalizes ORDER BY clause
func normalizeOrderBy(orderBy parser.OrderBy, mode GeneratorMode) parser.OrderBy {
	normalized := make(parser.OrderBy, len(orderBy))
	for i, order := range orderBy {
		normalized[i] = &parser.Order{
			Expr:      normalizeExpr(order.Expr, mode),
			Direction: order.Direction,
		}
	}
	return normalized
}

// normalizeWith normalizes a WITH clause (Common Table Expressions) for comparison.
func normalizeWith(with *parser.With, mode GeneratorMode) *parser.With {
	if with == nil {
		return nil
	}

	normalizedCTEs := make([]*parser.CommonTableExpr, len(with.CTEs))
	for i, cte := range with.CTEs {
		normalizedCTEs[i] = &parser.CommonTableExpr{
			Name:       cte.Name,
			Columns:    cte.Columns,
			Definition: normalizeViewDefinition(cte.Definition, mode, nil),
		}
	}

	return &parser.With{
		CTEs:      normalizedCTEs,
		Recursive: with.Recursive,
	}
}

// TableLookupFunc is a function type for looking up a table by name.
// Used by normalizeViewDefinition to expand SELECT * expressions.
type TableLookupFunc func(name QualifiedName) *Table

// normalizeViewDefinition normalizes a view definition AST for comparison.
// This function removes database-specific formatting differences that don't affect the logical meaning.
// If tableLookup is provided, SELECT * expressions are expanded to explicit column names
// (PostgreSQL expands * when storing view definitions).
func normalizeViewDefinition(stmt parser.SelectStatement, mode GeneratorMode, tableLookup TableLookupFunc) parser.SelectStatement {
	if stmt == nil {
		return nil
	}

	switch s := stmt.(type) {
	case *parser.Select:
		normalizedFrom := normalizeTableExprs(s.From, mode, tableLookup)
		selectExprs := s.SelectExprs
		// Expand SELECT * if we have table lookup capability
		if tableLookup != nil && hasStarExpr(selectExprs) {
			if tableName := extractTableNameFromFrom(s.From); !tableName.IsEmpty() {
				if table := tableLookup(tableName); table != nil {
					selectExprs = expandStarExpr(selectExprs, table)
				}
			} else if columns := extractSubqueryColumnsFromFrom(s.From, normalizedFrom, mode); len(columns) > 0 {
				selectExprs = expandStarExprWithColumns(selectExprs, columns)
			}
		}
		return &parser.Select{
			Cache:       s.Cache,
			Comments:    nil, // Remove comments for view comparison - they don't affect semantic meaning
			Distinct:    s.Distinct,
			Hints:       s.Hints,
			SelectExprs: normalizeSelectExprs(selectExprs, mode),
			From:        normalizedFrom,
			Where:       normalizeWhere(s.Where, mode),
			GroupBy:     normalizeGroupBy(s.GroupBy, mode),
			Having:      normalizeWhere(s.Having, mode),
			OrderBy:     normalizeOrderBy(s.OrderBy, mode),
			Limit:       s.Limit,
			Lock:        s.Lock,
			With:        normalizeWith(s.With, mode),
		}
	case *parser.Union:
		return &parser.Union{
			Type:    s.Type,
			Left:    normalizeViewDefinition(s.Left, mode, tableLookup),
			Right:   withoutOutputAliases(normalizeViewDefinition(s.Right, mode, tableLookup)),
			OrderBy: normalizeOrderBy(s.OrderBy, mode),
			Limit:   s.Limit,
			Lock:    s.Lock,
			With:    normalizeWith(s.With, mode),
		}
	case *parser.ParenSelect:
		normalized := normalizeViewDefinition(s.Select, mode, tableLookup)
		if inner, ok := normalized.(*parser.Select); ok && len(inner.OrderBy) == 0 && inner.Limit == nil && inner.Lock == "" && inner.With == nil {
			return inner
		}
		return &parser.ParenSelect{Select: normalized}
	default:
		return stmt
	}
}

// withoutOutputAliases drops the aliases of a query whose output columns a set operation names
// after its first query, as PostgreSQL writes those names into the other queries
func withoutOutputAliases(stmt parser.SelectStatement) parser.SelectStatement {
	switch s := stmt.(type) {
	case *parser.Select:
		stripped := *s
		stripped.SelectExprs = util.TransformSlice(s.SelectExprs, func(expr parser.SelectExpr) parser.SelectExpr {
			if aliased, ok := expr.(*parser.AliasedExpr); ok {
				return &parser.AliasedExpr{Expr: aliased.Expr}
			}
			return expr
		})
		return &stripped
	case *parser.Union:
		stripped := *s
		stripped.Left = withoutOutputAliases(s.Left)
		stripped.Right = withoutOutputAliases(s.Right)
		return &stripped
	case *parser.ParenSelect:
		return &parser.ParenSelect{Select: withoutOutputAliases(s.Select)}
	}
	return stmt
}

// hasStarExpr checks if there's a StarExpr in the SELECT list.
func hasStarExpr(exprs parser.SelectExprs) bool {
	for _, expr := range exprs {
		if _, ok := expr.(*parser.StarExpr); ok {
			return true
		}
	}
	return false
}

// extractTableNameFromFrom extracts the table name from a simple FROM clause.
// Returns empty QualifiedName if the FROM clause is complex (joins, subqueries, etc.)
func extractTableNameFromFrom(from parser.TableExprs) QualifiedName {
	if len(from) != 1 {
		return QualifiedName{}
	}

	switch expr := from[0].(type) {
	case *parser.AliasedTableExpr:
		if tableName, ok := expr.Expr.(parser.TableName); ok {
			return QualifiedName{
				Schema: tableName.Schema,
				Name:   tableName.Name,
			}
		}
	}

	return QualifiedName{}
}

// extractSubqueryColumnsFromFrom returns the output columns of the only FROM item. The column
// alias lists come from the normalized FROM, where normalizeTableExpr has completed them.
func extractSubqueryColumnsFromFrom(from parser.TableExprs, normalizedFrom parser.TableExprs, mode GeneratorMode) parser.Columns {
	if len(from) != 1 {
		return nil
	}

	aliased, ok := from[0].(*parser.AliasedTableExpr)
	if !ok {
		return nil
	}
	normalizedAliased := normalizedFrom[0].(*parser.AliasedTableExpr)
	switch tableExpr := aliased.Expr.(type) {
	case *parser.Subquery:
		if len(normalizedAliased.Columns) > 0 {
			return normalizedAliased.Columns
		}
		return extractSelectOutputColumns(tableExpr.Select, normalizedAliased.Expr.(*parser.Subquery).Select, mode)
	case *parser.FuncExpr:
		return normalizedAliased.Columns
	}
	return nil
}

// extractSelectOutputColumns returns the output column names of a select. Names come from the
// original select, because normalization strips the aliases PostgreSQL adds and folds the casts
// its default names derive from ("SELECT 1::bigint" has an int8 column). The columns of a star
// come from the normalized select, where it is expanded.
func extractSelectOutputColumns(stmt parser.SelectStatement, normalized parser.SelectStatement, mode GeneratorMode) parser.Columns {
	// Normalization unwraps parenthesized selects, so the two sides are matched without them
	stmt, normalized = unwrapParenSelect(stmt), unwrapParenSelect(normalized)
	switch s := stmt.(type) {
	case *parser.Select:
		exprs := s.SelectExprs
		if hasStarExpr(exprs) {
			exprs = expandStarExprWithNormalized(exprs, normalized.(*parser.Select).SelectExprs)
			if exprs == nil {
				return nil
			}
		}
		columns := make(parser.Columns, 0, len(exprs))
		for _, selectExpr := range exprs {
			aliased, ok := selectExpr.(*parser.AliasedExpr)
			if !ok {
				return nil
			}
			if !aliased.As.IsEmpty() {
				columns = append(columns, aliased.As)
				continue
			}
			column, ok := selectExprOutputName(aliased.Expr, mode)
			if !ok {
				return nil
			}
			columns = append(columns, column)
		}
		return columns
	case *parser.Union:
		return extractSelectOutputColumns(s.Left, normalized.(*parser.Union).Left, mode)
	default:
		return nil
	}
}

func unwrapParenSelect(stmt parser.SelectStatement) parser.SelectStatement {
	for {
		paren, ok := stmt.(*parser.ParenSelect)
		if !ok {
			return stmt
		}
		stmt = paren.Select
	}
}

// expandStarExprWithNormalized replaces the only star of exprs with the columns it expands to in
// the normalized select exprs, which correspond to exprs one to one apart from the star
func expandStarExprWithNormalized(exprs parser.SelectExprs, normalized parser.SelectExprs) parser.SelectExprs {
	star := -1
	for i, expr := range exprs {
		if _, ok := expr.(*parser.StarExpr); ok {
			if star >= 0 {
				return nil
			}
			star = i
		}
	}
	after := len(exprs) - star - 1
	if hasStarExpr(normalized) || len(normalized) < star+after {
		return nil
	}
	expanded := slices.Clone(exprs[:star])
	expanded = append(expanded, normalized[star:len(normalized)-after]...)
	return append(expanded, exprs[star+1:]...)
}

// selectExprOutputName returns the column name the database gives an unaliased select expression,
// when it is known without looking up types
func selectExprOutputName(expr parser.Expr, mode GeneratorMode) (Ident, bool) {
	if mode != GeneratorModePostgres {
		if colName, ok := expr.(*parser.ColName); ok {
			return colName.Name, true
		}
		return Ident{}, false
	}
	name, strength := figureColname(expr)
	if strength == colnameUnknown || strength == colnameWeakUnnamed {
		return Ident{}, false
	}
	return name, true
}

// Strengths of a default output name, following FigureColnameInternal() in PostgreSQL:
// a cast keeps its operand's name unless the name is weak, in which case the cast names the
// column after the type ("1::text" is text, "(x AT TIME ZONE z)::date" is timezone)
const (
	colnameUnknown     = iota // not derivable without looking up types
	colnameWeakUnnamed        // weak, but the name is unknown, such as a string literal whose cast the parser drops
	colnameNone               // ?column?
	colnameWeak
	colnameStrong
)

func isWeakColname(strength int) bool {
	return strength >= colnameWeakUnnamed && strength <= colnameWeak
}

func figureColname(expr parser.Expr) (Ident, int) {
	switch e := unwrapParenExpr(expr).(type) {
	case *parser.ColName:
		return e.Name, colnameStrong
	case *parser.FuncExpr:
		return e.Name, colnameStrong
	case *parser.AtTimeZoneExpr:
		// timezone(zone, ts) is normalized into AT TIME ZONE, and PostgreSQL names both forms timezone
		return parser.NewIdent("timezone", false), colnameStrong
	case *parser.ExtractExpr:
		return parser.NewIdent("extract", false), colnameStrong
	case *parser.ArrayConstructor:
		return parser.NewIdent("array", false), colnameStrong
	case *parser.ExistsExpr:
		return parser.NewIdent("exists", false), colnameStrong
	case *parser.CollateExpr:
		return figureColname(e.Expr)
	case *parser.Subquery:
		// A scalar subquery is named after its output column
		if columns := extractSelectOutputColumns(e.Select, e.Select, GeneratorModePostgres); len(columns) > 0 {
			return columns[0], colnameStrong
		}
	case *parser.CaseExpr:
		if e.Else != nil {
			if name, strength := figureColname(e.Else); !isWeakColname(strength) {
				return name, strength
			}
		}
		return parser.NewIdent("case", false), colnameWeak
	case *parser.CastExpr:
		return figureCastColname(e.Expr, e.Type)
	case *parser.ConvertExpr:
		if e.Action == parser.CastStr {
			return figureCastColname(e.Expr, e.Type)
		}
	case *parser.SQLVal:
		switch e.Type {
		case parser.IntVal, parser.FloatVal:
			return parser.NewIdent("?column?", false), colnameNone
		case parser.StrVal:
			// The parser drops a cast on a string literal ('a'::text), which PostgreSQL would name after the type
			return Ident{}, colnameWeakUnnamed
		}
	case parser.BoolVal:
		// PostgreSQL 14 and earlier name a boolean constant bool, and later versions ?column?
		return Ident{}, colnameWeakUnnamed
	case *parser.NullVal, *parser.BinaryExpr, *parser.UnaryExpr, *parser.ComparisonExpr, *parser.ConcatExpr,
		*parser.AndExpr, *parser.OrExpr, *parser.NotExpr, *parser.IsExpr, *parser.RangeCond:
		return parser.NewIdent("?column?", false), colnameNone
	}
	return Ident{}, colnameUnknown
}

func figureCastColname(expr parser.Expr, typ *parser.ConvertType) (Ident, int) {
	name, strength := figureColname(expr)
	if !isWeakColname(strength) {
		return name, strength
	}
	return parser.NewIdent(castTypeColname(typ), false), colnameWeak
}

// castTypeColname returns the name PostgreSQL gives a column after a cast's type, which is the
// type's internal name ("integer" is int4, "character varying" is varchar)
func castTypeColname(typ *parser.ConvertType) string {
	name := strings.TrimSuffix(strings.ToLower(typ.Type), "[]")
	// The name of a schema-qualified type leaves out its schema
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	if typ.TimeZone != "" {
		name += typ.TimeZone
	}
	switch name {
	case "float":
		return "float8"
	case "int", "integer":
		return "int4"
	case "smallint":
		return "int2"
	case "bigint":
		return "int8"
	case "real":
		return "float4"
	case "double precision":
		return "float8"
	case "decimal", "dec":
		return "numeric"
	case "boolean":
		return "bool"
	case "char", "character", "nchar":
		return "bpchar"
	case "character varying":
		return "varchar"
	case "timestamp without time zone":
		return "timestamp"
	case "timestamp with time zone":
		return "timestamptz"
	case "time without time zone":
		return "time"
	case "time with time zone":
		return "timetz"
	}
	return name
}

// getSortedColumns converts a column map to a slice sorted by position.
// This is necessary because Go maps have non-deterministic iteration order,
// but column order matters for:
// - DDL generation (columns should appear in their original declaration order)
// - SELECT * expansion (PostgreSQL expands * to columns in ordinal position order)
func getSortedColumns(columns map[string]*Column) []*Column {
	result := make([]*Column, 0, len(columns))
	for _, col := range columns {
		result = append(result, col)
	}
	slices.SortFunc(result, func(a, b *Column) int {
		return a.position - b.position
	})
	return result
}

// expandStarExpr replaces StarExpr with explicit column references.
func expandStarExpr(exprs parser.SelectExprs, table *Table) parser.SelectExprs {
	columns := getSortedColumns(table.columns)
	columnNames := make(parser.Columns, 0, len(columns))
	for _, column := range columns {
		columnNames = append(columnNames, column.name)
	}
	return expandStarExprWithColumns(exprs, columnNames)
}

func expandStarExprWithColumns(exprs parser.SelectExprs, columns parser.Columns) parser.SelectExprs {
	var result parser.SelectExprs
	for _, expr := range exprs {
		if _, ok := expr.(*parser.StarExpr); !ok {
			result = append(result, expr)
			continue
		}
		for _, column := range columns {
			result = append(result, &parser.AliasedExpr{
				Expr: &parser.ColName{Name: column},
			})
		}
	}

	return result
}

// normalizeViewColumnsFromDefinition extracts and normalizes column names from a view definition.
// This handles differences in how PostgreSQL versions format column names:
// - PostgreSQL 13-15: includes table qualifiers (e.g., "users.id")
// - PostgreSQL 16+: omits unnecessary qualifiers (e.g., "id")
func normalizeViewColumnsFromDefinition(def parser.SelectStatement, mode GeneratorMode, opts parser.ComparisonOptions) []string {
	if def == nil {
		return nil
	}

	var selectExprs parser.SelectExprs
	switch stmt := def.(type) {
	case *parser.Select:
		selectExprs = stmt.SelectExprs
	default:
		// For other statement types (e.g., UNION), we can't easily extract columns
		return nil
	}

	return util.TransformSlice(selectExprs, func(expr parser.SelectExpr) string {
		normalized := normalizeOutputSelectExpr(expr, mode)
		return parser.ComparisonKey(normalized, opts)
	})
}

// normalizeOperator converts operator to lowercase and applies PostgreSQL-specific mappings.
// PostgreSQL stores certain operators in a canonical form:
// - LIKE is stored as ~~
// - NOT LIKE is stored as !~~
// - != is stored as <>
func normalizeOperator(op string, mode GeneratorMode) string {
	op = strings.ToLower(op)

	if mode == GeneratorModePostgres {
		switch op {
		case "like":
			return "~~"
		case "not like":
			return "!~~"
		case "!=":
			return "<>"
		}
	}

	return op
}

// normalizeName lowercases them for consistent comparison.
// TODO: Identifier case-sensitivity varies by RDBMS and settings:
//   - PostgreSQL: case-insensitive by default, case-sensitive when quoted
//   - MySQL: depends on settings, such as lower_case_table_names
//   - MSSQL: depends on collation settings
//     For now, we lowercase everything for normalization.
func normalizeName(name string) string {
	return strings.ToLower(name)
}

var postgresTablePrivilegeList = []string{
	"DELETE",
	"INSERT",
	"REFERENCES",
	"SELECT",
	"TRIGGER",
	"TRUNCATE",
	"UPDATE",
}

var postgresSequencePrivilegeList = []string{
	"SELECT",
	"UPDATE",
	"USAGE",
}

// privilegesFromNames builds table-level privileges from a list of keywords.
func privilegesFromNames(names []string) []Privilege {
	return util.TransformSlice(names, func(name string) Privilege {
		return Privilege{Name: name}
	})
}

func normalizePrivilegesForComparison(privileges []Privilege, objectType string) []Privilege {
	if len(privileges) == 1 && (privileges[0].String() == "ALL" || privileges[0].String() == "ALL PRIVILEGES") {
		if objectType == "SEQUENCE" {
			return privilegesFromNames(postgresSequencePrivilegeList)
		}
		return privilegesFromNames(postgresTablePrivilegeList)
	}
	return privileges
}

// Sort privileges in PostgreSQL canonical order. Column-level privileges are not
// in that list, so they sort after the table-level ones by their SQL spelling.
func sortPrivilegesByCanonicalOrder(privileges []Privilege) {
	orderMap := make(map[string]int)
	for i, priv := range postgresTablePrivilegeList {
		orderMap[priv] = i
	}

	slices.SortFunc(privileges, func(a, b Privilege) int {
		nameA, nameB := a.String(), b.String()
		orderA, hasA := orderMap[nameA]
		orderB, hasB := orderMap[nameB]
		if hasA && hasB {
			return cmp.Compare(orderA, orderB)
		}
		if !hasA && !hasB {
			return cmp.Compare(nameA, nameB)
		}
		if hasA {
			return -1
		}
		return 1
	})
}

// normalizeNotExpr folds NOT (a IS DISTINCT FROM b) into a IS NOT DISTINCT FROM b.
// PostgreSQL rewrites IS NOT DISTINCT FROM into the NOT-wrapped form when it stores an
// expression, so both spellings have to reach the same shape before they are compared.
// The fold is one-way: PostgreSQL keeps the extra NOT of NOT (a IS NOT DISTINCT FROM b),
// so folding only the inner comparison already lands both sides on the same shape.
//
// operand is the caller's already normalized operand.
func normalizeNotExpr(operand parser.Expr) parser.Expr {
	if comparison, ok := unwrapOutermostParenExpr(operand).(*parser.ComparisonExpr); ok && comparison.Operator == parser.IsDistinctFromStr {
		return &parser.ComparisonExpr{
			Operator: parser.IsNotDistinctFromStr,
			Left:     comparison.Left,
			Right:    comparison.Right,
		}
	}
	// AND and OR bind looser than NOT, so they need back the parentheses that
	// normalizeExpr strips. Without them NOT (a AND b) would print as the very
	// different NOT a AND b. Operands coming from normalizeCheckExprWith keep
	// their own ParenExpr, so this only fires for the normalizeExpr side.
	switch operand.(type) {
	case *parser.AndExpr, *parser.OrExpr:
		return &parser.NotExpr{Expr: &parser.ParenExpr{Expr: operand}}
	}
	return &parser.NotExpr{Expr: operand}
}

// normalizeComparisonExpr normalizes a comparison towards the form PostgreSQL stores.
//
// forComparison is on when comparing and off when generating DDL. When on, PostgreSQL's
// IN becomes = ANY (ARRAY[...]) and NOT IN becomes <> ALL (ARRAY[...]), IN lists and ANY/ALL
// arrays are sorted and deduplicated, and a single-element array collapses to a scalar
// comparison. That is what makes the spellings PostgreSQL may store compare equal.
// When off, IN stays IN: PostgreSQL resolves IN list literals against the left operand's
// type, but resolves an ARRAY[...] of untyped literals on its own (to text[]), so the ANY
// spelling fails with "operator does not exist" against an ENUM column.
//
// recur is the caller's own normalizer: CHECK constraints and value expressions share
// this comparison handling but normalize their operands differently. Keeping it in one
// place is deliberate — the two used to carry copies of this logic, and fixes to one
// repeatedly failed to reach the other (see #1182).
func normalizeComparisonExpr(e *parser.ComparisonExpr, mode GeneratorMode, recur func(parser.Expr, GeneratorMode) parser.Expr, forComparison bool) parser.Expr {
	left := recur(e.Left, mode)
	right := recur(e.Right, mode)
	op := normalizeOperator(e.Operator, mode)
	anyFlag := e.Any
	allFlag := e.All

	// PostgreSQL stores a row comparison by = or <> as the comparisons of its fields
	if expanded, ok := expandRowComparison(e, op, mode, forComparison); ok {
		return recur(expanded, mode)
	}

	// The generic parser may parse "= ANY(ARRAY[...])" as a FuncExpr on the right side.
	// Normalize this to set the Any/All flags properly.
	if funcExpr, ok := right.(*parser.FuncExpr); ok {
		funcName := strings.ToLower(funcExpr.Name.Name)
		switch funcName {
		case "any", "some":
			if len(funcExpr.Exprs) == 1 {
				if aliased, ok := funcExpr.Exprs[0].(*parser.AliasedExpr); ok {
					right = recur(aliased.Expr, mode)
					anyFlag = true
				}
			}
		case "all":
			if len(funcExpr.Exprs) == 1 {
				if aliased, ok := funcExpr.Exprs[0].(*parser.AliasedExpr); ok {
					right = recur(aliased.Expr, mode)
					allFlag = true
				}
			}
		}
	}

	// Unwrap ParenExpr from right side for ANY/ALL to ensure consistent formatting.
	// The parser may create ParenExpr(ArrayConstructor), which formats as ANY(ARRAY
	// instead of ANY (ARRAY.
	if anyFlag || allFlag {
		if parenExpr, ok := right.(*parser.ParenExpr); ok {
			right = parenExpr.Expr
		}
	}

	// Handle IN clauses based on mode.
	if op == "in" || op == "not in" {
		if tuple, ok := right.(parser.ValTuple); ok {
			if mode == GeneratorModePostgres && forComparison {
				// Elements are normalized by the ANY/ALL block below.
				right = &parser.ArrayConstructor{Elements: parser.Exprs(tuple)}
				if op == "in" {
					op = "="
					anyFlag = true
				} else { // "not in"
					op = "<>"
					allFlag = true
				}
			} else {
				// Keep IN for other databases, and for PostgreSQL DDL generation.
				normalizedElements := util.TransformSlice(tuple, func(elem parser.Expr) parser.Expr {
					return recur(elem, mode)
				})
				if forComparison {
					normalizedElements = sortAndDeduplicateValues(normalizedElements)
				}
				right = parser.ValTuple(normalizedElements)
			}
		}
	}

	// Normalize the array elements of ANY/ALL expressions, whether they were written as
	// such or converted from IN above.
	if anyFlag || allFlag {
		if arrayConst, ok := right.(*parser.ArrayConstructor); ok {
			normalizedElements := util.TransformSlice(arrayConst.Elements, func(elem parser.Expr) parser.Expr {
				return recur(elem, mode)
			})
			// Element order does not affect ANY/ALL, and PostgreSQL keeps whichever order
			// was written, so sorting is what lets the two sides compare equal.
			if forComparison {
				normalizedElements = sortAndDeduplicateValues(normalizedElements)
			}
			right = &parser.ArrayConstructor{Elements: normalizedElements}
		}

		// PostgreSQL folds a single-element IN into a scalar comparison (IN ('a') becomes
		// = 'a') but keeps the array for an explicitly written ANY/ALL, so both spellings
		// have to be folded to compare equal. A single element makes ANY and ALL collapse
		// to the same comparison whatever the operator is, so this holds beyond = and <>.
		if arrayConst, ok := right.(*parser.ArrayConstructor); ok && forComparison && len(arrayConst.Elements) == 1 {
			right = arrayConst.Elements[0]
			anyFlag = false
			allFlag = false
		}
	}

	return &parser.ComparisonExpr{
		Operator: op,
		Left:     left,
		Right:    right,
		Escape:   recur(e.Escape, mode),
		All:      allFlag,
		Any:      anyFlag,
	}
}

// expandRowComparison rewrites (a, b) = (c, d) into a = c AND b = d, and (a, b) <> (c, d) into a <> c OR b <> d
func expandRowComparison(e *parser.ComparisonExpr, op string, mode GeneratorMode, forComparison bool) (parser.Expr, bool) {
	if mode != GeneratorModePostgres || !forComparison || e.Any || e.All || (op != "=" && op != "<>") {
		return nil, false
	}
	left, ok := e.Left.(parser.ValTuple)
	if !ok || len(left) < 2 {
		return nil, false
	}
	right, ok := e.Right.(parser.ValTuple)
	if !ok || len(right) != len(left) {
		return nil, false
	}
	var expanded parser.Expr
	for i := range left {
		field := &parser.ComparisonExpr{Operator: op, Left: left[i], Right: right[i]}
		switch {
		case expanded == nil:
			expanded = field
		case op == "=":
			expanded = &parser.AndExpr{Left: expanded, Right: field}
		default:
			expanded = &parser.OrExpr{Left: expanded, Right: field}
		}
	}
	// The expansion stands for a single comparison, so it keeps its own precedence
	return &parser.ParenExpr{Expr: expanded}, true
}

// sortAndDeduplicateValues sorts and deduplicates a slice of expressions based on their string representation.
// This ensures that semantically equivalent lists are treated as identical regardless of order or duplicates.
// For example: [b, a, b] becomes [a, b]
func sortAndDeduplicateValues[T parser.Expr](values []T) []T {
	if len(values) <= 1 {
		return values
	}

	// The order does not depend on the parentheses written
	type keyed struct {
		key   string
		value T
	}
	keyedValues := util.TransformSlice(values, func(v T) keyed {
		return keyed{key: parser.String(canonicalParens(v)), value: v}
	})
	slices.SortStableFunc(keyedValues, func(a, b keyed) int { return cmp.Compare(a.key, b.key) })
	keyedValues = slices.CompactFunc(keyedValues, func(a, b keyed) bool { return a.key == b.key })
	return util.TransformSlice(keyedValues, func(k keyed) T { return k.value })
}

// tryConvertOrChainToIn attempts to convert an OR chain of equality comparisons
// (e.g., col=a OR col=b OR col=c) into an IN expression (e.g., col IN (a, b, c))
// Returns nil if the conversion is not applicable.
func tryConvertOrChainToIn(orExpr *parser.OrExpr) *parser.ComparisonExpr {
	var column parser.Expr
	var values []parser.Expr

	// Nested ORs arrive already folded: as IN (...), or as = ANY (ARRAY[...]) once
	// PostgreSQL's comparison normalization has converted that IN.
	extractValues := func(cmp *parser.ComparisonExpr) ([]parser.Expr, bool) {
		switch {
		case strings.EqualFold(cmp.Operator, "in"):
			tuple, ok := cmp.Right.(parser.ValTuple)
			return tuple, ok
		case cmp.Operator == "=" && cmp.Any:
			arrayConst, ok := cmp.Right.(*parser.ArrayConstructor)
			if !ok {
				return nil, false
			}
			return arrayConst.Elements, true
		case cmp.Operator == "=" && !cmp.All:
			return []parser.Expr{cmp.Right}, true
		}
		return nil, false
	}

	columnsEqual := func(col1, col2 parser.Expr) bool {
		return normalizeName(parser.String(col1)) == normalizeName(parser.String(col2))
	}

	var walk func(expr parser.Expr) bool
	walk = func(expr parser.Expr) bool {
		switch e := expr.(type) {
		case *parser.OrExpr:
			return walk(e.Left) && walk(e.Right)
		case *parser.ComparisonExpr:
			vals, ok := extractValues(e)
			if !ok {
				return false
			}
			if column == nil {
				column = e.Left
			} else if !columnsEqual(column, e.Left) {
				return false
			}
			values = append(values, vals...)
			return true
		default:
			return false
		}
	}

	if !walk(orExpr) || len(values) < 2 {
		return nil
	}

	return &parser.ComparisonExpr{
		Operator: "in",
		Left:     column,
		Right:    parser.ValTuple(values),
	}
}

// normalizeCommentObject returns a normalized object path for a COMMENT statement.
// For PostgreSQL, this prepends the default schema if missing:
//   - OBJECT_TABLE: [table] -> [schema, table]
//   - OBJECT_COLUMN: [table, column] -> [schema, table, column]
//   - INDEX/VIEW/TYPE/DOMAIN/FUNCTION: [name] -> [schema, name]
//   - CONSTRAINT/TRIGGER: [name, table] -> [name, schema, table]
//
// For other databases or when schema is already present, returns the original object.
func normalizeCommentObject(comment *parser.Comment, mode GeneratorMode, defaultSchema string) []Ident {
	if mode != GeneratorModePostgres || defaultSchema == "" {
		return comment.Object
	}

	var needsSchema bool
	switch comment.ObjectType {
	case "OBJECT_TABLE", "OBJECT_INDEX", "OBJECT_VIEW", "OBJECT_TYPE", "OBJECT_DOMAIN", "OBJECT_FUNCTION", "OBJECT_SEQUENCE":
		// These types need [schema, name]
		needsSchema = len(comment.Object) == 1
	case "OBJECT_SCHEMA":
		return comment.Object
	case "OBJECT_COLUMN":
		// COLUMN comments need [schema, table, column]
		needsSchema = len(comment.Object) == 2
	case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
		// These types need [name, schema, table] - schema is inserted at position 1
		needsSchema = len(comment.Object) == 2
		if needsSchema {
			schemaIdent := parser.NewIdent(defaultSchema, false)
			return []Ident{comment.Object[0], schemaIdent, comment.Object[1]}
		}
		return comment.Object
	default:
		panic("unexpected comment object type: " + comment.ObjectType)
	}

	if !needsSchema {
		return comment.Object
	}

	// Prepend default schema (unquoted)
	schemaIdent := parser.NewIdent(defaultSchema, false)
	return append([]Ident{schemaIdent}, comment.Object...)
}

func isPostgresSerialType(typeName string) bool {
	_, ok := postgresSerialTypes[strings.ToLower(typeName)]
	return ok
}

func getSerialUnderlyingType(typeName string) string {
	return postgresSerialTypes[strings.ToLower(typeName)]
}

// canonicalParens puts parentheses around exactly the operands that are operator expressions,
// which is where PostgreSQL writes them back. The tree already holds the grouping that the
// parentheses written in the schema gave it.
func canonicalParens(expr parser.Expr) parser.Expr {
	operand := func(e parser.Expr) parser.Expr {
		e = canonicalParens(e)
		switch e.(type) {
		case *parser.BinaryExpr, *parser.ComparisonExpr, *parser.ConcatExpr, *parser.AndExpr,
			*parser.OrExpr, *parser.NotExpr, *parser.IsExpr, *parser.RangeCond:
			return &parser.ParenExpr{Expr: e}
		}
		return e
	}
	switch e := expr.(type) {
	case *parser.ParenExpr:
		return canonicalParens(e.Expr)
	case *parser.BinaryExpr:
		return &parser.BinaryExpr{Operator: e.Operator, Left: operand(e.Left), Right: operand(e.Right)}
	case *parser.ComparisonExpr:
		resolved := *e
		resolved.Left = operand(e.Left)
		if e.Any || e.All {
			resolved.Right = canonicalParens(e.Right)
		} else {
			resolved.Right = operand(e.Right)
		}
		return &resolved
	case *parser.ConcatExpr:
		return &parser.ConcatExpr{Left: operand(e.Left), Right: operand(e.Right)}
	case *parser.UnaryExpr:
		return &parser.UnaryExpr{Operator: e.Operator, Expr: operand(e.Expr)}
	case *parser.AndExpr:
		left, right := canonicalParens(e.Left), canonicalParens(e.Right)
		if _, ok := left.(*parser.OrExpr); ok {
			left = &parser.ParenExpr{Expr: left}
		}
		if _, ok := right.(*parser.OrExpr); ok {
			right = &parser.ParenExpr{Expr: right}
		}
		return &parser.AndExpr{Left: left, Right: right}
	case *parser.OrExpr:
		return &parser.OrExpr{Left: canonicalParens(e.Left), Right: canonicalParens(e.Right)}
	case *parser.NotExpr:
		return &parser.NotExpr{Expr: operand(e.Expr)}
	case *parser.IsExpr:
		return &parser.IsExpr{Operator: e.Operator, Expr: operand(e.Expr)}
	case *parser.RangeCond:
		return &parser.RangeCond{Operator: e.Operator, Left: operand(e.Left), From: operand(e.From), To: operand(e.To)}
	case *parser.CollateExpr:
		return &parser.CollateExpr{Expr: operand(e.Expr), Charset: e.Charset}
	}
	// An operator inside another node keeps parentheses, so that the key tells apart what it binds to
	return mapChildExprs(expr, operand)
}

// treeWithCanonicalParens applies canonicalParens to every expression of an AST
func treeWithCanonicalParens[T any](tree T) T {
	value := reflect.ValueOf(&tree).Elem()
	value.Set(copyTree(value, replaceExprs(canonicalParens)))
	return tree
}

// aliasedExprs returns the expressions of function arguments that are all plain expressions
func aliasedExprs(args parser.SelectExprs) ([]parser.Expr, bool) {
	exprs := make([]parser.Expr, 0, len(args))
	for _, arg := range args {
		aliased, ok := arg.(*parser.AliasedExpr)
		if !ok || !aliased.As.IsEmpty() {
			return nil, false
		}
		exprs = append(exprs, aliased.Expr)
	}
	return exprs, true
}

// mapChildExprs returns a copy of an expression with f applied to the expressions it holds
func mapChildExprs(expr parser.Expr, f func(parser.Expr) parser.Expr) parser.Expr {
	return copyTree(reflect.ValueOf(expr), replaceExprs(f)).Interface().(parser.Expr)
}

// replaceExprs returns a copyTree replacement that applies f to each expression
func replaceExprs(f func(parser.Expr) parser.Expr) func(reflect.Value) (reflect.Value, bool) {
	exprType := reflect.TypeFor[parser.Expr]()
	return func(v reflect.Value) (reflect.Value, bool) {
		if v.Kind() != reflect.Interface || v.Type() != exprType || v.IsNil() {
			return reflect.Value{}, false
		}
		mapped := reflect.New(exprType).Elem()
		mapped.Set(reflect.ValueOf(f(v.Interface().(parser.Expr))))
		return mapped, true
	}
}

// copyTree deep copies the exported fields of an AST, replacing each value for which replace
// returns true
func copyTree(v reflect.Value, replace func(reflect.Value) (reflect.Value, bool)) reflect.Value {
	if replaced, ok := replace(v); ok {
		return replaced
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		copied := reflect.New(v.Type()).Elem()
		copied.Set(copyTree(v.Elem(), replace))
		return copied
	case reflect.Pointer:
		if v.IsNil() || v.Elem().Kind() != reflect.Struct {
			return v
		}
		copied := reflect.New(v.Elem().Type())
		copied.Elem().Set(copyTree(v.Elem(), replace))
		return copied
	case reflect.Struct:
		copied := reflect.New(v.Type()).Elem()
		copied.Set(v)
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				copied.Field(i).Set(copyTree(v.Field(i), replace))
			}
		}
		return copied
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		copied := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			copied.Index(i).Set(copyTree(v.Index(i), replace))
		}
		return copied
	}
	return v
}
