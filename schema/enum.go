package schema

import (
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
	for renamed := true; renamed; {
		renamed = false
		for _, value := range desired.enumValues {
			if value.renamedFrom.IsEmpty() || slices.Contains(values, value.value) {
				continue
			}
			if i := slices.Index(values, value.renamedFrom.Name); i >= 0 {
				ddls = append(ddls, renameEnumValueStatement{d: g.dialect, typeName: current.name, from: value.renamedFrom.Name, to: value.value})
				values[i] = value.value
				renamed = true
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
			slog.Warn("An enum type is not created again to remove or reorder its values, as an object that sqldef does not drop depends on it.",
				"type", current.name.RawString(), "object", obstacle)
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
// change the type of a column they compare with a value. The objects with such expressions are
// dropped and forgotten, which makes the later steps create them again from the desired schema.
type enumRecreation struct {
	*Generator
	current, desired *Type
	oldName          QualifiedName // the name of the old type while the new one takes its place
	columns          map[*Table][]*Column
	leavesColumns    bool        // whether a column that this run drops or gives another type has the old type
	functions        []*Function // the functions that take or return the type
}

func (g *Generator) newEnumRecreation(current, desired *Type) *enumRecreation {
	r := &enumRecreation{Generator: g, current: current, desired: desired, columns: map[*Table][]*Column{}}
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
				r.leavesColumns = true
			}
		}
	}
	for _, function := range g.currentFunctions {
		if g.functionNamesType(function, current.name) {
			r.functions = append(r.functions, function)
		}
	}
	return r
}

// obstacle returns an object that depends on the type and that sqldef does not drop, or "". It
// spares the run from failing for objects sqldef knows of. PostgreSQL refuses to drop the type for
// others, which rolls the run back.
func (r *enumRecreation) obstacle() string {
	for _, function := range r.functions {
		if heldBack(r.config, r.dropFunction(function)) {
			return function.name.RawString()
		}
	}
	for _, domain := range r.currentDomains {
		if r.namesType(domain.baseType, r.current.name) {
			return domain.name.RawString()
		}
	}
	for _, table := range r.currentTables {
		for _, column := range getSortedColumns(table.columns) {
			if column.generated != nil && r.concerns(table.name, column.generated.exprAST) {
				return table.name.RawString() + "." + column.name.Name
			}
		}
	}
	for _, ddl := range r.unmanagedDDLs {
		switch ddl := ddl.(type) {
		case *CreateTable:
			for _, column := range getSortedColumns(ddl.table.columns) {
				if r.columnHasType(column, r.current) {
					return ddl.table.name.RawString()
				}
			}
		case *View:
			if r.concernsView(ddl, r.viewDependencies(ddl)) {
				return ddl.name.RawString()
			}
		case *Function:
			if r.functionNamesType(ddl, r.current.name) {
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
	if r.leavesColumns {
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
		inputStatement{statement: r.desired.statement},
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
	r.currentTriggers = slices.DeleteFunc(r.currentTriggers, func(trigger *Trigger) bool {
		updatesColumn := slices.ContainsFunc(trigger.event, func(event TriggerEvent) bool {
			return slices.ContainsFunc(event.columns, func(column Ident) bool { return r.changes(trigger.tableName, column) })
		})
		if !updatesColumn && !r.concerns(trigger.tableName, trigger.when) {
			return false
		}
		ddls = append(ddls, dropTriggerStatement{d: r.dialect, name: trigger.name, table: trigger.tableName})
		r.forgetComment("OBJECT_TRIGGER", trigger.tableName, trigger.name.Name)
		return true
	})
	for _, table := range r.currentTables {
		table.policies = slices.DeleteFunc(table.policies, func(policy Policy) bool {
			if !r.concerns(table.name, policy.using) && !r.concerns(table.name, policy.withCheck) {
				return false
			}
			ddls = append(ddls, dropPolicyStatement{d: r.dialect, name: policy.name, table: table.name})
			return true
		})
	}
	ddls = r.dropViewsReading(ddls, r.concernsView, "type", r.current.name.RawString())

	for _, table := range r.currentTables {
		dropConstraintIf := func(depends bool, name Ident) bool {
			if depends {
				ddls = append(ddls, r.alterTable(table.name, dropConstraintAction{name: name}))
				r.forgetComment("OBJECT_CONSTRAINT", table.name, name)
			}
			return depends
		}
		table.foreignKeys = slices.DeleteFunc(table.foreignKeys, func(fk ForeignKey) bool {
			return dropConstraintIf(
				slices.ContainsFunc(fk.indexColumns, func(column Ident) bool { return r.changes(table.name, column) }) ||
					slices.ContainsFunc(fk.referenceColumns, func(column Ident) bool { return r.changes(fk.referenceTableName, column) }),
				fk.constraintName)
		})
		for _, column := range getSortedColumns(table.columns) {
			if column.check != nil && dropConstraintIf(r.concerns(table.name, column.check.definition), column.check.constraintName) {
				column.check = nil
			}
			if column.defaultDef != nil && r.concerns(table.name, column.defaultDef.expression) {
				ddls = append(ddls, r.alterTable(table.name, alterColumnDefaultAction{column: column.name}))
				column.defaultDef = nil
			}
		}
		table.checks = slices.DeleteFunc(table.checks, func(check CheckDefinition) bool {
			return dropConstraintIf(r.concerns(table.name, check.definition), check.constraintName)
		})
		table.exclusions = slices.DeleteFunc(table.exclusions, func(exclusion Exclusion) bool {
			return dropConstraintIf(
				r.concerns(table.name, exclusion.where) ||
					slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool { return r.concerns(table.name, pair.expression) }),
				exclusion.constraintName)
		})
		table.indexes = slices.DeleteFunc(table.indexes, func(index Index) bool {
			// PostgreSQL rebuilds an index on the column itself
			if !r.concerns(table.name, index.where) && !slices.ContainsFunc(index.columns, func(column IndexColumn) bool {
				_, isColumn := column.columnExpr.(*parser.ColName)
				return !isColumn && r.concerns(table.name, column.columnExpr)
			}) {
				return false
			}
			ddls = append(ddls, r.generateDropIndex(table.name, index.name, index.constraint))
			r.forgetComment("OBJECT_INDEX", QualifiedName{Schema: table.name.Schema, Name: index.name}, Ident{})
			return true
		})
	}

	for _, function := range r.functions {
		// The parser loses the quotes of the types of the arguments
		named := *function
		named.args = slices.Clone(function.args)
		for i, arg := range named.args {
			if r.namesType(arg.typ, r.current.name) {
				named.args[i].typ = r.escapeQualifiedName(r.current.name) + arg.typ[len(strings.TrimSuffix(arg.typ, "[]")):]
			}
		}
		ddls = append(ddls, r.dropFunction(&named))
		r.forgetComment("OBJECT_FUNCTION", function.name, Ident{})
	}
	r.currentFunctions = slices.DeleteFunc(r.currentFunctions, func(function *Function) bool { return slices.Contains(r.functions, function) })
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

// concerns reports whether an expression of a table names the type, calls a function that takes or
// returns it, or reads a column that moves to the new type, of the table or of a table its
// subqueries select from
func (r *enumRecreation) concerns(table QualifiedName, expr parser.Expr) bool {
	if r.namedIn(expr) {
		return true
	}
	tables := []QualifiedName{table}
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

func (r *enumRecreation) concernsView(view *View, deps []string) bool {
	if r.namedIn(view.definition) {
		return true
	}
	for table, columns := range r.columns {
		if slices.Contains(deps, normalizeNameKey(table.name, r.defaultSchema, r.mode, r.legacyIgnoreQuotes, r.config.MysqlLowerCaseTableNames)) &&
			slices.ContainsFunc(columns, func(c *Column) bool { return r.viewReadsColumn(view, table.name, c.name) }) {
			return true
		}
	}
	return false
}

// namedIn reports whether an AST casts to the type or calls a function that takes or returns it
func (r *enumRecreation) namedIn(root any) bool {
	return anyNode(root, func(node any) bool {
		switch node := node.(type) {
		case *parser.ConvertType:
			return r.namesType(node.Type, r.current.name)
		case *parser.FuncExpr:
			return slices.ContainsFunc(r.functions, func(function *Function) bool {
				return r.qualifiedNamesEqual(function.name, QualifiedName{Schema: node.Qualifier, Name: node.Name})
			})
		}
		return false
	})
}

// columnHasType reports whether the type of a column is typ or an array of it. The parser loses
// the quotes of a type name written with its schema, so that such a name matches as it is too.
func (g *Generator) columnHasType(column *Column, typ *Type) bool {
	name := columnTypeName(*column)
	if g.qualifiedNamesEqual(name, typ.name) {
		return true
	}
	return column.typeIdent.IsEmpty() && name.Name.Name == typ.name.Name.Name && name.Schema.Name == typ.name.Schema.Name
}

// functionNamesType reports whether a current function takes or returns a type
func (g *Generator) functionNamesType(function *Function, typeName QualifiedName) bool {
	names := func(written string) bool {
		return g.namesType(strings.TrimPrefix(written, "SETOF "), typeName)
	}
	if names(function.returnType) || slices.ContainsFunc(function.args, func(arg FunctionArg) bool { return names(arg.typ) }) {
		return true
	}
	// The parser leaves out the columns of RETURNS TABLE. Creating a function again that only
	// mentions the name does no harm.
	return function.returnType == "TABLE" && strings.Contains(function.statement, typeName.Name.Name)
}

// namesType reports whether a type name in the current schema, such as public.mood[], names a type
// or an array of it. The parser loses the quotes of some names, which match as they are.
func (g *Generator) namesType(written string, typeName QualifiedName) bool {
	written = strings.TrimSuffix(written, "[]")
	if written == typeName.Name.Name || written == typeName.Schema.Name+"."+typeName.Name.Name {
		return true
	}
	parts, ok := parser.SplitPostgresName(written)
	if !ok || len(parts) == 0 || len(parts) > 2 {
		return false
	}
	name := QualifiedName{Name: parts[len(parts)-1]}
	if len(parts) == 2 {
		name.Schema = parts[0]
	}
	return g.qualifiedNamesEqual(name, typeName)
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
