package schema

import (
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/schema/pgcatalog"
	"github.com/sqldef/sqldef/v3/util"
)

// generateDDLsForEnumValues changes the values of an existing enum type. PostgreSQL can rename a
// value and add one anywhere, but it can neither remove nor move one, for which the type is
// created again.
func (g *Generator) generateDDLsForEnumValues(current, desired *Type) []statement {
	var ddls []statement
	values := enumLabels(current.enumValues)
	desiredValues := enumLabels(desired.enumValues)

	// A value can take the name of another one only after that one is renamed. A value whose new
	// name stays taken was renamed by an earlier run.
	renamed := make([]bool, len(values))
	for again := true; again; {
		again = false
		for _, value := range desired.enumValues {
			if value.renamedFrom.IsEmpty() || slices.Contains(values, value.value) {
				continue
			}
			if i := slices.Index(values, value.renamedFrom.Name); i >= 0 && !renamed[i] {
				ddls = append(ddls, renameEnumValueStatement{d: g.dialect, typeName: current.name, from: value.renamedFrom.Name, to: value.value})
				values[i] = value.value
				renamed[i] = true
				again = true
			}
		}
	}

	kept := slices.DeleteFunc(slices.Clone(desiredValues), func(value string) bool { return !slices.Contains(values, value) })
	var recreation *enumRecreation
	if !slices.Equal(values, kept) {
		recreation = g.newEnumRecreation(current, desired)
		if !g.config.EnableDrop {
			// Shown as skipped, like every other drop
		} else if obstacle := recreation.obstacle(); obstacle != "" {
			slog.Warn("An enum type is not created again to remove or reorder its values.",
				"type", current.name.RawString(), "reason", obstacle)
		} else {
			return append(ddls, recreation.run()...)
		}
	}

	for i, value := range desiredValues {
		if slices.Contains(values, value) {
			continue
		}
		add := addEnumValueStatement{d: g.dialect, typeName: current.name, value: value}
		if next := slices.IndexFunc(desiredValues[i:], func(v string) bool { return slices.Contains(values, v) }); next >= 0 {
			add.before = &desiredValues[i+next]
		}
		ddls = append(ddls, add)
	}
	if recreation != nil {
		ddls = append(ddls, skippedStatements(recreation.replaceType())...)
	}
	return ddls
}

func enumLabels(values []EnumValue) []string {
	return util.TransformSlice(values, func(value EnumValue) string { return value.value })
}

// enumRecreation replaces an enum type with a new one of the same name and moves the columns of the
// type to it.
//
// The expressions stored in the database hold on to the old type, so that PostgreSQL refuses to
// change the type of a column they compare with a value. The defaults, checks and indexes with such
// expressions are dropped and forgotten, which makes the later steps create them again from the
// desired schema. Any other object is an obstacle, as creating it again would lose what sqldef does
// not export, such as the options of a view, the privileges of a function, and whether a trigger is
// disabled.
type enumRecreation struct {
	*Generator
	current, desired *Type
	names            []QualifiedName // the names that the current schema has for the type
	oldName          QualifiedName   // the name of the old type while the new one takes its place
	columns          map[*Table][]*Column
	leaving          []string // the columns of the type that this run drops or gives another type
}

func (g *Generator) newEnumRecreation(current, desired *Type) *enumRecreation {
	r := &enumRecreation{Generator: g, current: current, desired: desired, columns: map[*Table][]*Column{}}
	r.names = []QualifiedName{current.name}
	if !desired.renamedFrom.IsEmpty() {
		// The expressions of the current schema still name a type renamed in this run by its old name
		if name := g.normalizeOldObjectName(desired.renamedFrom, desired.name); g.findType(g.currentTypes, &Type{name: name}) == nil {
			r.names = append(r.names, name)
		}
	}
	r.oldName = QualifiedName{Schema: current.name.Schema, Name: current.name.Name}
	for i := 1; i == 1 || g.findType(g.currentTypes, &Type{name: r.oldName}) != nil; i++ {
		suffix := "_sqldef_old"
		if i > 1 {
			suffix += strconv.Itoa(i)
		}
		const maxLen = 63 // PostgreSQL cuts a longer name
		r.oldName.Name.Name = clipIdentifier(current.name.Name.Name, maxLen-len(suffix)) + suffix
	}
	for _, table := range g.currentTables {
		for _, column := range getSortedColumns(table.columns) {
			if !g.columnHasType(column, current) {
				continue
			}
			if desiredColumn := g.findDesiredColumn(table.name, column.name); desiredColumn != nil && g.columnHasType(desiredColumn, desired) {
				r.columns[table] = append(r.columns[table], column)
			} else {
				r.leaving = append(r.leaving, table.name.RawString()+"."+column.name.Name)
			}
		}
	}
	return r
}

// obstacle returns why the type is not created again, or "". It spares the run from failing for
// objects sqldef knows of. PostgreSQL refuses to drop the type for others, which rolls the run back.
func (r *enumRecreation) obstacle() string {
	if r.config.DisableDdlTransaction {
		return "A failure on a row with a removed value would leave constraints and indexes dropped without a DDL transaction."
	}
	sameName := slices.DeleteFunc(slices.Clone(r.currentTypes), func(t *Type) bool { return !r.qualifiedNamesEqual(t.name, r.current.name) })
	if len(sameName) > 1 {
		return "Another type has the same name in another case, which legacy_ignore_quotes does not tell apart."
	}
	if _, builtin := pgcatalog.BuiltinTypeName(r.current.name.Name.Name); builtin {
		return "The type has the name of a built-in one, which the parser does not tell apart."
	}
	if len(r.leaving) > 0 {
		return r.leaving[0] + " still has the type before this run. Run again after it."
	}
	for _, ddls := range [][]DDL{
		toDDLs(r.currentViews), toDDLs(r.currentFunctions), toDDLs(r.currentTriggers), toDDLs(r.currentDomains), r.unmanagedDDLs,
	} {
		for _, ddl := range ddls {
			if name := r.dependent(ddl); name != "" {
				return name + " depends on the type, and sqldef does not create it again."
			}
		}
	}
	for _, table := range r.currentTables {
		if slices.ContainsFunc(table.policies, func(policy Policy) bool { return r.concernsPolicy(table.name, policy) }) ||
			slices.ContainsFunc(table.foreignKeys, func(fk ForeignKey) bool { return r.concernsForeignKey(table.name, fk) }) ||
			slices.ContainsFunc(table.exclusions, func(exclusion Exclusion) bool { return r.concernsExclusion(table.name, exclusion) }) {
			return "A policy, a foreign key or an exclusion constraint of " + table.name.RawString() + " depends on the type, and sqldef does not create it again."
		}
		if r.dependsOnColumns(table) {
			return "A generated column, a column of a row type or a constraint without a name in " + table.name.RawString() + " depends on the type."
		}
		if desired := r.findDesiredTable(table.name); desired != nil {
			hasPartitions := slices.ContainsFunc(r.currentPartitionOfs, func(partition *CreatePartitionOf) bool {
				return r.qualifiedNamesEqual(partition.parentTable, table.name)
			})
			if hasPartitions && desired.partition == nil && len(r.columns[table]) > 0 {
				// As in an exported schema file
				return "The schema file does not tell the partition key of " + table.name.RawString() + ", which may be of the type."
			}
			if reason := r.desiredObstacle(desired); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func toDDLs[T DDL](objects []T) []DDL {
	return util.TransformSlice(objects, func(object T) DDL { return object })
}

// dependent returns the name of a current object other than a managed table if it depends on the
// type, or ""
func (r *enumRecreation) dependent(ddl DDL) string {
	name, depends := QualifiedName{}, false
	switch ddl := ddl.(type) {
	case *View:
		name, depends = ddl.name, r.concernsView(ddl)
	case *Function:
		name, depends = ddl.name, r.concernsFunction(ddl)
	case *Trigger:
		name = ddl.name
		depends = r.concerns(ddl.tableName, ddl.when) || slices.ContainsFunc(ddl.event, func(event TriggerEvent) bool {
			return slices.ContainsFunc(event.columns, func(column Ident) bool { return r.changes(ddl.tableName, column) })
		})
	case *Domain:
		name = ddl.name
		depends = r.namesType(ddl.baseType) || ddl.defaultValue != nil && r.namedIn(ddl.defaultValue.expression) ||
			slices.ContainsFunc(ddl.constraints, func(constraint DomainConstraint) bool { return r.namedIn(constraint.expression) })
	case *CreateTable:
		table := &ddl.table
		name = table.name
		depends = r.dependsOnColumns(table) ||
			slices.ContainsFunc(getSortedColumns(table.columns), func(column *Column) bool {
				return r.columnHasType(column, r.current) ||
					column.check != nil && r.concerns(name, column.check.definition) ||
					column.defaultDef != nil && r.concerns(name, column.defaultDef.expression)
			}) ||
			slices.ContainsFunc(table.checks, func(check CheckDefinition) bool { return r.concerns(name, check.definition) }) ||
			slices.ContainsFunc(table.indexes, func(index Index) bool { return r.concernsIndex(name, index) }) ||
			slices.ContainsFunc(table.foreignKeys, func(fk ForeignKey) bool { return r.concernsForeignKey(name, fk) }) ||
			slices.ContainsFunc(table.exclusions, func(exclusion Exclusion) bool { return r.concernsExclusion(name, exclusion) })
	case *CreateIndex:
		name, depends = ddl.tableName, r.concernsIndex(ddl.tableName, ddl.index)
	case *AddForeignKey:
		name, depends = ddl.tableName, r.concernsForeignKey(ddl.tableName, ddl.foreignKey)
	case *AddExclusion:
		name, depends = ddl.tableName, r.concernsExclusion(ddl.tableName, ddl.exclusion)
	case *AddPolicy:
		name, depends = ddl.tableName, r.concernsPolicy(ddl.tableName, ddl.policy)
	}
	if !depends {
		return ""
	}
	return name.RawString()
}

// dependsOnColumns reports whether a table has a generated column of the type or of a column that
// changes, a column of the row type of a table that changes, or a constraint or an index that has no
// name to drop it by, as in a schema file
func (r *enumRecreation) dependsOnColumns(table *Table) bool {
	return slices.ContainsFunc(getSortedColumns(table.columns), func(column *Column) bool {
		return column.generated != nil && (r.columnHasType(column, r.current) || r.concerns(table.name, column.generated.exprAST)) ||
			column.check != nil && column.check.constraintName.IsEmpty() && r.concerns(table.name, column.check.definition) ||
			slices.ContainsFunc(r.currentTables, func(t *Table) bool {
				return len(r.columns[t]) > 0 && r.columnHasType(column, &Type{name: t.name})
			})
	}) ||
		slices.ContainsFunc(table.checks, func(check CheckDefinition) bool {
			return check.constraintName.IsEmpty() && r.concerns(table.name, check.definition)
		}) ||
		slices.ContainsFunc(table.indexes, func(index Index) bool { return index.name.IsEmpty() && r.concernsIndex(table.name, index) })
}

// desiredObstacle returns why a table cannot be brought to its desired definition again, or "". The
// current schema does not tell a partition key, nor in some versions a generated column.
func (r *enumRecreation) desiredObstacle(table *Table) string {
	hasType := func(column *Column) bool { return r.columnHasType(column, r.desired) }
	concerns := func(expr parser.Expr) bool {
		return anyNode(expr, func(node any) bool {
			switch node := node.(type) {
			case *parser.ColName:
				column := r.findColumnByName(table.columns, node.Name)
				return column != nil && hasType(column)
			case *parser.ConvertType:
				return r.namesOneOf([]QualifiedName{r.desired.name}, node.Type)
			}
			return false
		})
	}
	unwritable := func(expr parser.Expr) bool { return concerns(expr) && !r.writable(table, expr) }
	const lost = " depends on the type with an expression that sqldef may not write back unchanged."

	for _, column := range getSortedColumns(table.columns) {
		if column.generated != nil && (hasType(column) || concerns(column.generated.exprAST)) {
			return "The generated column " + table.name.RawString() + "." + column.name.Name + " depends on the type."
		}
		if column.check != nil && unwritable(column.check.definition) {
			return "A CHECK constraint of " + table.name.RawString() + lost
		}
		if column.defaultDef == nil {
			continue
		}
		if table.partition != nil && hasType(column) {
			return "The partitions of " + table.name.RawString() + " may have defaults of their own, which sqldef does not export."
		}
		if hasType(column) {
			switch plainDefault(column).expression.(type) {
			case *parser.SQLVal, *parser.NullVal:
				continue
			}
		}
		if hasType(column) && !r.writable(table, column.defaultDef.expression) || unwritable(column.defaultDef.expression) {
			return "A default of " + table.name.RawString() + lost
		}
	}
	if table.partition != nil && slices.ContainsFunc(table.partition.Expr, concerns) {
		return "The partition key of " + table.name.RawString() + " depends on the type."
	}
	if slices.ContainsFunc(table.checks, func(check CheckDefinition) bool { return unwritable(check.definition) }) {
		return "A CHECK constraint of " + table.name.RawString() + lost
	}
	for _, index := range table.indexes {
		exprs := append(indexExpressions(index), index.where)
		if !slices.ContainsFunc(exprs, concerns) {
			continue
		}
		// All of the index is written again, not only the part that depends on the type
		if slices.ContainsFunc(exprs, func(expr parser.Expr) bool { return !r.writable(table, expr) }) {
			return "The index " + index.name.Name + lost
		}
		if index.unique && (r.config.CreateIndexConcurrently || index.concurrently) {
			return "Nothing would enforce the unique index " + index.name.Name + " while it is created again concurrently."
		}
	}
	return ""
}

// writable reports whether an expression of a table is one that DDL is known to state unchanged.
// Writing others can fail, or even change what they mean, as it leaves out casts of literals, the
// time zone of a type, ESCAPE, and in legacy mode quotes.
func (r *enumRecreation) writable(table *Table, expr parser.Expr) bool {
	all := func(exprs ...parser.Expr) bool {
		return !slices.ContainsFunc(exprs, func(expr parser.Expr) bool { return !r.writable(table, expr) })
	}
	switch expr := expr.(type) {
	case nil, *parser.NullVal, *parser.BoolVal, parser.BoolVal:
		return true
	case *parser.ParenExpr:
		return all(expr.Expr)
	case *parser.NotExpr:
		return all(expr.Expr)
	case *parser.AndExpr:
		return all(expr.Left, expr.Right)
	case *parser.OrExpr:
		return all(expr.Left, expr.Right)
	case *parser.IsExpr:
		return all(expr.Expr)
	case *parser.ColName:
		return r.findColumnByName(table.columns, expr.Name) != nil &&
			!(r.legacyIgnoreQuotes && parser.PostgresTypeNameNeedsQuotes(expr.Name.Name))
	case *parser.CastExpr:
		if expr.Type.Type == "text" {
			return all(expr.Expr)
		}
		// The cast is written without the quotes of the type
		return r.castsToDesired(expr.Type) && all(expr.Expr) &&
			!parser.PostgresTypeNameNeedsQuotes(r.current.name.Name.Name) && !parser.PostgresTypeNameNeedsQuotes(r.current.name.Schema.Name)
	case *parser.SQLVal:
		return expr.DroppedCast == nil
	case *parser.ComparisonExpr:
		if expr.All || expr.Any || expr.Escape != nil {
			return false
		}
		switch expr.Operator {
		case parser.EqualStr, parser.NotEqualStr, parser.LessThanStr, parser.GreaterThanStr, parser.LessEqualStr, parser.GreaterEqualStr:
			return all(r.withoutImpliedCast(table, expr.Left, expr.Right), r.withoutImpliedCast(table, expr.Right, expr.Left))
		case parser.InStr, parser.NotInStr:
			tuple, ok := expr.Right.(parser.ValTuple)
			return ok && all(expr.Left) && !slices.ContainsFunc(tuple, func(element parser.Expr) bool {
				return !all(r.withoutImpliedCast(table, element, expr.Left))
			})
		}
	}
	return false
}

// withoutImpliedCast returns a literal without its cast to the type of what it is compared with
func (r *enumRecreation) withoutImpliedCast(table *Table, expr, other parser.Expr) parser.Expr {
	literal, ok := unwrapParenExpr(expr).(*parser.SQLVal)
	if !ok || literal.DroppedCast == nil {
		return expr
	}
	isText := literal.DroppedCast.Type == "text"
	implied := false
	switch other := unwrapParenExpr(other).(type) {
	case *parser.ColName:
		if column := r.findColumnByName(table.columns, other.Name); column != nil && !column.array {
			implied = isText && column.typeName == "text" || r.castsToDesired(literal.DroppedCast) && r.columnHasType(column, r.desired)
		}
	case *parser.CastExpr:
		implied = isText && other.Type.Type == "text" || r.castsToDesired(literal.DroppedCast) && r.castsToDesired(other.Type)
	}
	if !implied {
		return expr
	}
	plain := *literal
	plain.DroppedCast = nil
	return &plain
}

// castsToDesired reports whether a cast of the desired schema is one to the type, not to an array
func (r *enumRecreation) castsToDesired(t *parser.ConvertType) bool {
	return !strings.HasSuffix(t.Type, "[]") && r.namesOneOf([]QualifiedName{r.desired.name}, t.Type)
}

// plainDefault returns the default of a column without the cast of a literal, which the column
// implies
func plainDefault(column *Column) *DefaultDefinition {
	if cast, ok := unwrapParenExpr(column.defaultDef.expression).(*parser.CastExpr); ok {
		if literal, ok := cast.Expr.(*parser.SQLVal); ok && literal.Type == parser.StrVal {
			plain := *column.defaultDef
			plain.expression = literal
			return &plain
		}
	}
	return column.defaultDef
}

func (r *enumRecreation) run() []statement {
	slog.Warn("An enum type is created again to remove or reorder its values. Its owner and privileges are not restored.",
		"type", r.current.name.RawString())
	ddls := append(r.dropDependents(), r.replaceType()...)
	r.forgetComment("OBJECT_TYPE", r.current.name, Ident{})
	for table, columns := range r.columns {
		for _, column := range columns {
			// The diff of the table sets the desired default
			column.defaultDef = nil
			if desired := r.findDesiredColumn(table.name, column.name); desired.defaultDef != nil {
				desired.defaultDef = plainDefault(desired)
			}
		}
	}
	return ddls
}

// replaceType creates the new type, moves the columns to it, and drops the old one. The columns
// change here rather than with their table, as a function created before the tables may compare them
// with a value of the new type, and as CREATE INDEX CONCURRENTLY commits the transaction.
func (r *enumRecreation) replaceType() []statement {
	ddls := []statement{
		renameTypeStatement{d: r.dialect, from: r.current.name, to: r.oldName.Name},
		// Not the statement of the schema file, which may write the name in another case in legacy mode
		inputStatement{statement: fmt.Sprintf("CREATE TYPE %s AS ENUM (%s)", r.escapeQualifiedName(r.current.name),
			strings.Join(util.TransformSlice(enumLabels(r.desired.enumValues), StringConstant), ", "))},
	}
	for _, table := range r.currentTables {
		for _, column := range r.columns[table] {
			if column.defaultDef != nil {
				ddls = append(ddls, r.alterTable(table.name, alterColumnDefaultAction{column: column.name}))
			}
			// The parser loses the quotes of a type name written with its schema
			typed := *column
			typed.references, typed.typeIdent = Ident{}, Ident{}
			typed.typeName = r.escapeQualifiedName(r.current.name)
			text := "::text"
			if column.array {
				text += "[]"
			}
			ddls = append(ddls, r.alterTable(table.name, alterColumnTypeAction{
				column: typed,
				using:  r.escapeColumnName(column) + text + "::" + r.generateDataType(typed),
			}))
		}
	}
	return append(ddls, dropObjectStatement{d: r.dialect, kind: "TYPE", name: r.oldName})
}

// dropDependents drops the checks, defaults and indexes that would keep the columns from changing
// their type or the type from being dropped, and removes them from the current schema
func (r *enumRecreation) dropDependents() []statement {
	var ddls []statement
	for _, table := range r.currentTables {
		dropCheckIf := func(check *CheckDefinition) bool {
			if !r.concerns(table.name, check.definition) {
				return false
			}
			ddls = append(ddls, r.alterTable(table.name, dropConstraintAction{name: check.constraintName}))
			r.forgetComment("OBJECT_CONSTRAINT", table.name, check.constraintName)
			return true
		}
		for _, column := range getSortedColumns(table.columns) {
			if column.check != nil && dropCheckIf(column.check) {
				column.check = nil
			}
			if column.defaultDef != nil && r.concerns(table.name, column.defaultDef.expression) {
				ddls = append(ddls, r.alterTable(table.name, alterColumnDefaultAction{column: column.name}))
				column.defaultDef = nil
			}
		}
		table.checks = slices.DeleteFunc(table.checks, func(check CheckDefinition) bool { return dropCheckIf(&check) })
		table.indexes = slices.DeleteFunc(table.indexes, func(index Index) bool {
			if !r.concernsIndex(table.name, index) {
				return false
			}
			ddls = append(ddls, r.generateDropIndex(table.name, index.name, index.constraint))
			r.forgetComment("OBJECT_INDEX", QualifiedName{Schema: table.name.Schema, Name: index.name}, Ident{})
			return true
		})
	}
	return ddls
}

// changes reports whether a column moves to the new type
func (r *enumRecreation) changes(table QualifiedName, column Ident) bool {
	for t, columns := range r.columns {
		if r.qualifiedNamesEqual(t.name, table) && slices.ContainsFunc(columns, func(c *Column) bool { return r.identsEqual(c.name, column) }) {
			return true
		}
	}
	return false
}

// concerns reports whether an expression of a table names the type or reads a column that moves to
// the new type, of the table or of a table its subqueries select from
func (r *enumRecreation) concerns(table QualifiedName, expr parser.Expr) bool {
	if r.namedIn(expr) {
		return true
	}
	tables := []QualifiedName{table}
	// The subqueries, among the qualifiers of the columns
	anyNode(expr, func(node any) bool {
		if name, ok := node.(parser.TableName); ok && !name.Name.IsEmpty() {
			tables = append(tables, QualifiedName{Schema: name.Schema, Name: name.Name})
		}
		return false
	})
	return anyNode(expr, func(node any) bool {
		col, ok := node.(*parser.ColName)
		return ok && slices.ContainsFunc(tables, func(t QualifiedName) bool { return r.changes(t, col.Name) })
	})
}

func (r *enumRecreation) concernsForeignKey(table QualifiedName, fk ForeignKey) bool {
	return slices.ContainsFunc(fk.indexColumns, func(column Ident) bool { return r.changes(table, column) }) ||
		slices.ContainsFunc(fk.referenceColumns, func(column Ident) bool { return r.changes(fk.referenceTableName, column) })
}

func (r *enumRecreation) concernsExclusion(table QualifiedName, exclusion Exclusion) bool {
	return r.concerns(table, exclusion.where) ||
		slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool { return r.concerns(table, pair.expression) })
}

func (r *enumRecreation) concernsPolicy(table QualifiedName, policy Policy) bool {
	return r.concerns(table, policy.using) || r.concerns(table, policy.withCheck)
}

// concernsIndex reports whether an index has an expression that concerns the type. PostgreSQL
// rebuilds an index on a column itself.
func (r *enumRecreation) concernsIndex(table QualifiedName, index Index) bool {
	return r.concerns(table, index.where) ||
		slices.ContainsFunc(indexExpressions(index), func(expr parser.Expr) bool { return r.concerns(table, expr) })
}

// indexExpressions returns the key parts of an index other than plain columns
func indexExpressions(index Index) []parser.Expr {
	var exprs []parser.Expr
	for _, column := range index.columns {
		if _, isColumn := column.columnExpr.(*parser.ColName); !isColumn {
			exprs = append(exprs, column.columnExpr)
		}
	}
	return exprs
}

func (r *enumRecreation) concernsView(view *View) bool {
	if r.namedIn(view.definition) || slices.ContainsFunc(view.indexes, func(index Index) bool { return r.concernsIndex(view.name, index) }) {
		return true
	}
	deps := extractViewDependencies(view.definition, r.defaultSchema, r.mode, r.legacyIgnoreQuotes, r.config.MysqlLowerCaseTableNames)
	for table, columns := range r.columns {
		if slices.Contains(deps, normalizeNameKey(table.name, r.defaultSchema, r.mode, r.legacyIgnoreQuotes, r.config.MysqlLowerCaseTableNames)) &&
			slices.ContainsFunc(columns, func(c *Column) bool { return r.viewReadsColumn(view, table.name, c.name) }) {
			return true
		}
	}
	return false
}

// concernsFunction reports whether the signature of a function names the type
func (r *enumRecreation) concernsFunction(function *Function) bool {
	// The parser leaves out the defaults of arguments and the columns of RETURNS TABLE
	return slices.ContainsFunc(parser.PostgresFunctionReferences(function.statement), func(reference []string) bool {
		schema := r.defaultSchema
		if len(reference) > 1 {
			schema = reference[len(reference)-2]
		}
		return slices.ContainsFunc(r.names, func(name QualifiedName) bool {
			return strings.EqualFold(reference[len(reference)-1], name.Name.Name) && strings.EqualFold(schema, name.Schema.Name)
		})
	}) ||
		r.namesType(strings.TrimPrefix(function.returnType, "SETOF ")) ||
		slices.ContainsFunc(function.args, func(arg FunctionArg) bool { return r.namesType(arg.typ) })
}

// namedIn reports whether an AST casts to the type
func (r *enumRecreation) namedIn(root any) bool {
	return anyNode(root, func(node any) bool {
		convertType, ok := node.(*parser.ConvertType)
		return ok && r.namesType(convertType.Type)
	})
}

// namesType reports whether a type name in the current schema, such as public.mood[], names the
// type or an array of it
func (r *enumRecreation) namesType(written string) bool {
	return r.namesOneOf(r.names, written)
}

func (r *enumRecreation) namesOneOf(names []QualifiedName, written string) bool {
	parts, ok := parser.SplitPostgresName(strings.TrimSuffix(written, "[]"))
	if !ok || len(parts) == 0 || len(parts) > 2 {
		return false
	}
	name := QualifiedName{Name: parts[len(parts)-1]}
	if len(parts) == 2 {
		name.Schema = parts[0]
	}
	return slices.ContainsFunc(names, func(n QualifiedName) bool { return r.unquotedNamesEqual(name, n) })
}

// columnHasType reports whether the type of a column is typ or an array of it
func (g *Generator) columnHasType(column *Column, typ *Type) bool {
	name := columnTypeName(*column)
	if !column.typeIdent.IsEmpty() {
		return g.qualifiedNamesEqual(name, typ.name)
	}
	return g.unquotedNamesEqual(name, typ.name)
}

// unquotedNamesEqual compares the name of a type that the parser may have taken the quotes from. It
// is the one of a type that has exactly this name, if any.
func (g *Generator) unquotedNamesEqual(name, typeName QualifiedName) bool {
	exact := name
	exact.Name.Quoted = true
	exact.Schema.Quoted = true
	if g.qualifiedNamesEqual(exact, typeName) {
		return true
	}
	return g.qualifiedNamesEqual(name, typeName) &&
		!slices.ContainsFunc(g.currentTypes, func(t *Type) bool { return g.qualifiedNamesEqual(exact, t.name) })
}

// anyNode reports whether match holds for a node of an AST
func anyNode(root any, match func(node any) bool) bool {
	found := false
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if found || !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		if match(v.Interface()) {
			found = true
			return
		}
		visitChildren(v, visit)
	}
	visit(reflect.ValueOf(root))
	return found
}

// forgetComment removes the current comment on an object. PostgreSQL drops a comment with its
// object, so that the desired one has to be written again. A constraint is passed as the part of its
// table.
func (g *Generator) forgetComment(objectType string, name QualifiedName, part Ident) {
	g.currentComments = slices.DeleteFunc(g.currentComments, func(comment *Comment) bool {
		if comment.comment.ObjectType != objectType {
			return false
		}
		object := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)
		if objectType == "OBJECT_CONSTRAINT" {
			if !g.identsEqual(object[0], part) {
				return false
			}
			object = object[1:]
		}
		commented := QualifiedName{Name: object[len(object)-1]}
		if len(object) > 1 {
			commented.Schema = object[0]
		}
		return g.qualifiedNamesEqual(commented, name)
	})
}
