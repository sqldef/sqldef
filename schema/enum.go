package schema

import (
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/sqldef/sqldef/v3/parser"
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
		ddls = append(ddls, skippedStatements(append(recreation.replaceType(), recreation.dropOldType()))...)
	}
	return ddls
}

func enumLabels(values []EnumValue) []string {
	return util.TransformSlice(values, func(value EnumValue) string { return value.value })
}

// enumRecreation replaces an enum type with a new one of the same name and moves the columns that
// keep the type to it.
//
// The expressions stored in the database hold on to the old type, so that PostgreSQL refuses to
// change the type of a column they compare with a value. The views, policies, checks, indexes and
// defaults with such expressions are dropped and forgotten, which makes the later steps create them
// again from the desired schema. Other objects are obstacles, as creating them again would lose what
// sqldef does not export, such as the privileges of a function and whether a trigger is disabled.
type enumRecreation struct {
	*Generator
	current, desired *Type
	names            []QualifiedName // the names that the current schema has for the type
	oldName          QualifiedName   // the name of the old type while the new one takes its place
	columns          map[*Table][]*Column
	leaving          map[*Table][]*Column // the columns of the type that this run drops or gives another type
}

func (g *Generator) newEnumRecreation(current, desired *Type) *enumRecreation {
	r := &enumRecreation{Generator: g, current: current, desired: desired, columns: map[*Table][]*Column{}, leaving: map[*Table][]*Column{}}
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
				r.leaving[table] = append(r.leaving[table], column)
			}
		}
	}
	return r
}

// obstacle returns why the type is not created again, or ""
func (r *enumRecreation) obstacle() string {
	if r.config.DisableDdlTransaction {
		return "A failure on a row with a removed value would leave policies and constraints dropped without a DDL transaction."
	}
	if r.config.CreateIndexConcurrently && len(r.leaving) > 0 {
		return "A column of the type is dropped or changed in the same run, which create_index_concurrently splits into transactions."
	}
	if object := r.obstacleObject(); object != "" {
		return object + " depends on the type, and sqldef does not create it again."
	}
	return ""
}

// obstacleObject returns an object that depends on the type and that is not created again, or "".
// It spares the run from failing for objects sqldef knows of. PostgreSQL refuses to drop the type
// for others, which rolls the run back.
func (r *enumRecreation) obstacleObject() string {
	views, _ := r.viewsReading(r.concernsView)
	names := append(util.TransformSlice(views, func(view *View) QualifiedName { return view.name }), r.names...)
	for _, function := range r.currentFunctions {
		if r.functionNames(function, names) {
			return function.name.RawString()
		}
	}
	for _, trigger := range r.currentTriggers {
		if r.concernsTrigger(trigger) {
			return trigger.name.RawString()
		}
	}
	for _, domain := range r.currentDomains {
		if r.concernsDomain(domain) {
			return domain.name.RawString()
		}
	}
	readsView := func(expr parser.Expr) bool {
		return slices.ContainsFunc(tablesIn(expr), func(name QualifiedName) bool { return r.findViewByName(views, name) != nil })
	}
	holdsCheck := func(table *Table, check *CheckDefinition) bool {
		// Without a name, as in a schema file, it cannot be dropped
		return r.concerns(table.name, check.definition) && (check.constraintName.IsEmpty() || r.losesQuotes(check.definition))
	}
	for _, table := range r.currentTables {
		// Policies are created before views
		if slices.ContainsFunc(table.policies, func(policy Policy) bool { return readsView(policy.using) || readsView(policy.withCheck) }) ||
			slices.ContainsFunc(table.foreignKeys, func(fk ForeignKey) bool { return r.concernsForeignKey(table, fk) }) ||
			slices.ContainsFunc(table.exclusions, func(exclusion Exclusion) bool { return r.concernsExclusion(table, exclusion) }) ||
			slices.ContainsFunc(table.checks, func(check CheckDefinition) bool { return holdsCheck(table, &check) }) ||
			slices.ContainsFunc(table.indexes, func(index Index) bool {
				return r.concernsIndex(table, index) && (index.name.IsEmpty() || r.losesQuotes(index.where) ||
					slices.ContainsFunc(index.columns, func(column IndexColumn) bool {
						_, isColumn := column.columnExpr.(*parser.ColName)
						return !isColumn && r.losesQuotes(column.columnExpr)
					}))
			}) {
			return table.name.RawString()
		}
		// The current schema does not tell the partition key
		if desired := r.findDesiredTable(table.name); desired != nil && desired.partition != nil &&
			slices.ContainsFunc(desired.partition.Expr, func(expr parser.Expr) bool { return r.concerns(table.name, expr) }) {
			return table.name.RawString()
		}
		for _, column := range getSortedColumns(table.columns) {
			if column.check != nil && holdsCheck(table, column.check) {
				return table.name.RawString()
			}
			// The current schema may not tell a generated column from others
			for _, c := range []*Column{column, r.findDesiredColumn(table.name, column.name)} {
				if c != nil && c.generated != nil && (r.columnHasType(column, r.current) || r.concerns(table.name, c.generated.exprAST)) {
					return table.name.RawString() + "." + column.name.Name
				}
			}
		}
	}
	for _, ddl := range r.unmanagedDDLs {
		switch ddl := ddl.(type) {
		case *CreateTable:
			if r.concernsTable(&ddl.table) {
				return ddl.table.name.RawString()
			}
		case *CreateIndex:
			if r.concernsIndex(&Table{name: ddl.tableName}, ddl.index) {
				return ddl.tableName.RawString()
			}
		case *AddForeignKey:
			if r.concernsForeignKey(&Table{name: ddl.tableName}, ddl.foreignKey) {
				return ddl.tableName.RawString()
			}
		case *AddExclusion:
			if r.concernsExclusion(&Table{name: ddl.tableName}, ddl.exclusion) {
				return ddl.tableName.RawString()
			}
		case *AddPolicy:
			if r.concernsPolicy(&Table{name: ddl.tableName}, ddl.policy) || readsView(ddl.policy.using) || readsView(ddl.policy.withCheck) {
				return ddl.tableName.RawString()
			}
		case *View:
			if r.concernsView(ddl, r.viewDependencies(ddl)) {
				return ddl.name.RawString()
			}
		case *Function:
			if r.functionNames(ddl, names) {
				return ddl.name.RawString()
			}
		case *Trigger:
			if r.concernsTrigger(ddl) {
				return ddl.name.RawString()
			}
		case *Domain:
			if r.concernsDomain(ddl) {
				return ddl.name.RawString()
			}
		}
	}
	return ""
}

func (r *enumRecreation) run() []statement {
	slog.Warn("An enum type is created again to remove or reorder its values. Its owner and privileges are not restored.",
		"type", r.current.name.RawString())
	ddls := append(r.dropDependents(), r.replaceType()...)
	r.forgetComment("OBJECT_TYPE", r.current.name, Ident{})
	for _, columns := range r.columns {
		for _, column := range columns {
			// The diff of the table sets the desired default
			column.defaultDef = nil
		}
	}
	if len(r.leaving) > 0 {
		// The cleanup of obsolete types drops it
		r.currentTypes = append(r.currentTypes, &Type{name: r.oldName})
		return ddls
	}
	// Dropped before CREATE INDEX CONCURRENTLY commits the transaction, so that a failure rolls
	// everything back
	return append(ddls, r.dropOldType())
}

func (r *enumRecreation) dropOldType() statement {
	return dropObjectStatement{d: r.dialect, kind: "TYPE", name: r.oldName}
}

// replaceType creates the new type and moves the columns to it. They change here rather than with
// their table, as a function created before the tables may compare them with a value of the new type.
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
	return ddls
}

// dropDependents drops the objects that would keep the columns from changing their type or the
// type from being dropped, and removes them from the current schema
func (r *enumRecreation) dropDependents() []statement {
	var ddls []statement
	for _, table := range r.currentTables {
		table.policies = slices.DeleteFunc(table.policies, func(policy Policy) bool {
			if !r.concernsPolicy(table, policy) {
				return false
			}
			ddls = append(ddls, dropPolicyStatement{d: r.dialect, name: policy.name, table: table.name})
			return true
		})
	}
	ddls = r.dropViewsReading(ddls, r.concernsView, "type", r.current.name.RawString())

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
			if !r.concernsIndex(table, index) {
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
	tables := append(tablesIn(expr), table)
	return anyNode(expr, func(node any) bool {
		col, ok := node.(*parser.ColName)
		return ok && slices.ContainsFunc(tables, func(t QualifiedName) bool { return r.changes(t, col.Name) })
	})
}

// tablesIn returns the tables and views that the subqueries of an expression select from, among
// the qualifiers of its columns
func tablesIn(expr parser.Expr) []QualifiedName {
	var tables []QualifiedName
	anyNode(expr, func(node any) bool {
		if name, ok := node.(parser.TableName); ok && !name.Name.IsEmpty() {
			tables = append(tables, QualifiedName{Schema: name.Schema, Name: name.Name})
		}
		return false
	})
	return tables
}

// concernsTable reports whether a table has a column of the type or an expression that concerns it
func (r *enumRecreation) concernsTable(table *Table) bool {
	return slices.ContainsFunc(getSortedColumns(table.columns), func(column *Column) bool {
		return r.columnHasType(column, r.current) ||
			column.check != nil && r.concerns(table.name, column.check.definition) ||
			column.defaultDef != nil && r.concerns(table.name, column.defaultDef.expression) ||
			column.generated != nil && r.concerns(table.name, column.generated.exprAST)
	}) ||
		slices.ContainsFunc(table.checks, func(check CheckDefinition) bool { return r.concerns(table.name, check.definition) }) ||
		slices.ContainsFunc(table.indexes, func(index Index) bool { return r.concernsIndex(table, index) }) ||
		slices.ContainsFunc(table.foreignKeys, func(fk ForeignKey) bool { return r.concernsForeignKey(table, fk) }) ||
		slices.ContainsFunc(table.exclusions, func(exclusion Exclusion) bool { return r.concernsExclusion(table, exclusion) })
}

func (r *enumRecreation) concernsForeignKey(table *Table, fk ForeignKey) bool {
	return slices.ContainsFunc(fk.indexColumns, func(column Ident) bool { return r.changes(table.name, column) }) ||
		slices.ContainsFunc(fk.referenceColumns, func(column Ident) bool { return r.changes(fk.referenceTableName, column) })
}

func (r *enumRecreation) concernsExclusion(table *Table, exclusion Exclusion) bool {
	return r.concerns(table.name, exclusion.where) ||
		slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool { return r.concerns(table.name, pair.expression) })
}

// concernsIndex reports whether an index has an expression that concerns the type. PostgreSQL
// rebuilds an index on a column itself.
func (r *enumRecreation) concernsIndex(table *Table, index Index) bool {
	return r.concerns(table.name, index.where) || slices.ContainsFunc(index.columns, func(column IndexColumn) bool {
		_, isColumn := column.columnExpr.(*parser.ColName)
		return !isColumn && r.concerns(table.name, column.columnExpr)
	})
}

func (r *enumRecreation) concernsPolicy(table *Table, policy Policy) bool {
	return r.concerns(table.name, policy.using) || r.concerns(table.name, policy.withCheck)
}

func (r *enumRecreation) concernsTrigger(trigger *Trigger) bool {
	return r.concerns(trigger.tableName, trigger.when) || slices.ContainsFunc(trigger.event, func(event TriggerEvent) bool {
		return slices.ContainsFunc(event.columns, func(column Ident) bool { return r.changes(trigger.tableName, column) })
	})
}

func (r *enumRecreation) concernsDomain(domain *Domain) bool {
	return r.namesType(domain.baseType) || domain.defaultValue != nil && r.namedIn(domain.defaultValue.expression) ||
		slices.ContainsFunc(domain.constraints, func(constraint DomainConstraint) bool { return r.namedIn(constraint.expression) })
}

func (r *enumRecreation) concernsView(view *View, deps []string) bool {
	if r.namedIn(view.definition) {
		return true
	}
	reads := func(columnsOf map[*Table][]*Column) bool {
		for table, columns := range columnsOf {
			if slices.Contains(deps, normalizeNameKey(table.name, r.defaultSchema, r.mode, r.legacyIgnoreQuotes, r.config.MysqlLowerCaseTableNames)) &&
				slices.ContainsFunc(columns, func(c *Column) bool { return r.viewReadsColumn(view, table.name, c.name) }) {
				return true
			}
		}
		return false
	}
	// A view cannot be replaced by one whose column changes from the old type to the new one
	return reads(r.columns) || reads(r.leaving)
}

// functionNames reports whether a function depends on one of the types or views, whose rows it may
// take or return
func (r *enumRecreation) functionNames(function *Function, names []QualifiedName) bool {
	// The parser leaves out the defaults of arguments, the columns of RETURNS TABLE and the body of
	// SQL-standard functions
	return slices.ContainsFunc(parser.PostgresFunctionReferences(function.statement), func(reference []string) bool {
		schema := r.defaultSchema
		if len(reference) > 1 {
			schema = reference[len(reference)-2]
		}
		return slices.ContainsFunc(names, func(name QualifiedName) bool {
			return strings.EqualFold(reference[len(reference)-1], name.Name.Name) && strings.EqualFold(schema, name.Schema.Name)
		})
	}) ||
		slices.ContainsFunc(function.args, func(arg FunctionArg) bool { return r.namesOneOf(names, arg.typ) })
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
	return slices.ContainsFunc(names, func(n QualifiedName) bool { return r.namesEqualUnquoted(name, n) })
}

// columnHasType reports whether the type of a column is typ or an array of it. The parser loses
// the quotes of a type name written with its schema, which matches as it is too.
func (g *Generator) columnHasType(column *Column, typ *Type) bool {
	name := columnTypeName(*column)
	if !column.typeIdent.IsEmpty() {
		return g.qualifiedNamesEqual(name, typ.name)
	}
	return g.namesEqualUnquoted(name, typ.name)
}

// namesEqualUnquoted compares a name that may have lost its quotes, which matches as it is too
func (g *Generator) namesEqualUnquoted(name, other QualifiedName) bool {
	if g.qualifiedNamesEqual(name, other) {
		return true
	}
	name.Name.Quoted = true
	if g.qualifiedNamesEqual(name, other) {
		return true
	}
	name.Schema.Quoted = true
	return g.qualifiedNamesEqual(name, other)
}

// losesQuotes reports whether an expression names a column that legacy mode would write without the
// quotes it needs
func (r *enumRecreation) losesQuotes(expr parser.Expr) bool {
	return r.legacyIgnoreQuotes && anyNode(expr, func(node any) bool {
		col, ok := node.(*parser.ColName)
		return ok && parser.PostgresTypeNameNeedsQuotes(col.Name.Name)
	})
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
// object, so that the desired one has to be written again. A constraint or a trigger is the part
// of the table name.
func (g *Generator) forgetComment(objectType string, name QualifiedName, part Ident) {
	g.forgetComments(func(t string, n QualifiedName, p Ident) bool {
		return t == objectType && g.qualifiedNamesEqual(n, name) && g.identsEqual(p, part)
	})
}

// forgetComments removes the current comments that match, given the type and the name of their
// object. A column, a constraint or a trigger is passed as the part of its table.
func (g *Generator) forgetComments(match func(objectType string, name QualifiedName, part Ident) bool) {
	g.currentComments = slices.DeleteFunc(g.currentComments, func(comment *Comment) bool {
		object := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)
		var part Ident
		switch comment.comment.ObjectType {
		case "OBJECT_COLUMN":
			part, object = object[len(object)-1], object[:len(object)-1]
		case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
			part, object = object[0], object[1:]
		}
		name := QualifiedName{Name: object[len(object)-1]}
		if len(object) > 1 {
			name.Schema = object[0]
		}
		return match(comment.comment.ObjectType, name, part)
	})
}
