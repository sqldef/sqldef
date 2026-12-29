package schema

import (
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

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

	for _, value := range desired.enumValues {
		if value.renamedFrom.IsEmpty() || slices.Contains(values, value.value) {
			continue
		}
		if i := slices.Index(values, value.renamedFrom.Name); i >= 0 {
			ddls = append(ddls, renameEnumValueStatement{d: g.dialect, typeName: current.name, from: value.renamedFrom.Name, to: value.value})
			values[i] = value.value
		}
	}

	kept := slices.DeleteFunc(slices.Clone(desiredValues), func(value string) bool { return !slices.Contains(values, value) })
	recreates := !slices.Equal(values, kept)
	if recreates && g.config.EnableDrop {
		return append(ddls, g.recreateEnumType(current, desired)...)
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
	if recreates {
		ddls = append(ddls, skippedStatements(g.recreateEnumType(current, desired))...)
	}
	return ddls
}

func enumLabels(values []EnumValue) []string {
	return util.TransformSlice(values, func(value EnumValue) string { return value.value })
}

// recreateEnumType replaces an enum type with a new one of the same name and moves the columns
// that keep the type to it. The old type goes on under another name until the cleanup of obsolete
// types, as columns that this run drops or gives another type still have it.
//
// The expressions stored in the database hold on to the old type, so that PostgreSQL refuses to
// change the type of a column they compare with a value. The objects with such expressions are
// dropped here and forgotten, which makes the later steps create them again from the desired
// schema. An object sqldef cannot drop, such as a domain over the type, fails the final DROP TYPE.
func (g *Generator) recreateEnumType(current, desired *Type) []statement {
	oldName := QualifiedName{Schema: current.name.Schema, Name: replacedTypeName(current.name.Name)}
	columns := g.columnsKeepingType(current, desired)

	var ddls []statement
	if g.config.EnableDrop {
		ddls = g.dropEnumDependents(current.name, columns)
		g.forgetComments(func(objectType string, name QualifiedName, _ Ident) bool {
			return objectType == "OBJECT_TYPE" && g.qualifiedNamesEqual(name, current.name)
		})
		slog.Warn("An enum type is created again to remove or reorder its values. Its owner and privileges are not restored.",
			"type", current.name.RawString())
	}
	ddls = append(ddls,
		renameTypeStatement{d: g.dialect, from: current.name, to: oldName.Name},
		inputStatement{statement: desired.statement},
	)
	for _, table := range g.currentTables {
		for _, column := range columns[table] {
			if column.defaultDef != nil {
				ddls = append(ddls, g.alterTable(table.name, alterColumnDefaultAction{column: column.name}))
				if g.config.EnableDrop {
					// The diff of the table sets the desired default
					column.defaultDef = nil
				}
			}
			text := "::text"
			if column.array {
				text += "[]"
			}
			ddls = append(ddls, g.alterTable(table.name, alterColumnTypeAction{
				column: *column,
				using:  g.escapeColumnName(column) + text + "::" + g.generateDataType(*column),
			}))
		}
	}
	g.currentTypes = append(g.currentTypes, &Type{name: oldName})
	return ddls
}

// replacedTypeName is the name an enum type has while its replacement takes its place
func replacedTypeName(name Ident) Ident {
	const suffix = "_sqldef_old"
	const maxLen = 63 // PostgreSQL cuts a longer name
	for len(name.Name)+len(suffix) > maxLen {
		_, size := utf8.DecodeLastRuneInString(name.Name)
		name.Name = name.Name[:len(name.Name)-size]
	}
	name.Name += suffix
	return name
}

// columnsKeepingType returns the current columns of a type that have it in the desired schema too
func (g *Generator) columnsKeepingType(current, desired *Type) map[*Table][]*Column {
	columns := map[*Table][]*Column{}
	for _, table := range g.currentTables {
		desiredTable := g.findTableByName(g.desiredTables, table.name)
		if desiredTable == nil {
			i := slices.IndexFunc(g.desiredTables, func(t *Table) bool {
				return !t.renamedFrom.IsEmpty() && g.qualifiedNamesEqual(g.normalizeOldObjectName(t.renamedFrom, t.name), table.name)
			})
			if i < 0 {
				continue
			}
			desiredTable = g.desiredTables[i]
		}
		for _, column := range getSortedColumns(table.columns) {
			if !g.qualifiedNamesEqual(columnTypeName(*column), current.name) {
				continue
			}
			desiredColumn := g.findColumnByName(desiredTable.columns, column.name)
			if desiredColumn == nil {
				for _, c := range getSortedColumns(desiredTable.columns) {
					if !c.renamedFrom.IsEmpty() && g.identsEqual(c.renamedFrom, column.name) {
						desiredColumn = c
						break
					}
				}
			}
			if desiredColumn != nil && g.qualifiedNamesEqual(columnTypeName(*desiredColumn), desired.name) {
				columns[table] = append(columns[table], column)
			}
		}
	}
	return columns
}

// dropEnumDependents drops the objects that would keep the columns from changing their type or the
// type from being dropped, and removes them from the current schema
func (g *Generator) dropEnumDependents(typeName QualifiedName, columns map[*Table][]*Column) []statement {
	changes := func(table QualifiedName, column Ident) bool {
		for t, cols := range columns {
			if g.qualifiedNamesEqual(t.name, table) && slices.ContainsFunc(cols, func(c *Column) bool { return g.identsEqual(c.name, column) }) {
				return true
			}
		}
		return false
	}
	// dependsOnType reports whether an expression of a table names the type or a changed column of
	// the table or of a table its subqueries select from
	dependsOnType := func(table QualifiedName, expr any) bool {
		tables := []QualifiedName{table}
		anyNode(expr, func(node any) bool {
			if name, ok := node.(parser.TableName); ok && !name.Name.IsEmpty() {
				tables = append(tables, QualifiedName{Schema: name.Schema, Name: name.Name})
			}
			return false
		})
		return g.castsToType(expr, typeName) || anyNode(expr, func(node any) bool {
			col, ok := node.(*parser.ColName)
			return ok && slices.ContainsFunc(tables, func(t QualifiedName) bool { return changes(t, col.Name) })
		})
	}

	ddls := g.dropViewsReading(nil, func(view *View, deps []string) bool {
		if g.castsToType(view.definition, typeName) {
			return true
		}
		for table, cols := range columns {
			if slices.Contains(deps, normalizeNameKey(table.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)) &&
				slices.ContainsFunc(cols, func(c *Column) bool { return g.viewReadsColumn(view, table.name, c.name) }) {
				return true
			}
		}
		return false
	}, "type", typeName.RawString())

	g.currentTriggers = slices.DeleteFunc(g.currentTriggers, func(trigger *Trigger) bool {
		updatesColumn := slices.ContainsFunc(trigger.event, func(event TriggerEvent) bool {
			return slices.ContainsFunc(event.columns, func(column Ident) bool { return changes(trigger.tableName, column) })
		})
		if !updatesColumn && !dependsOnType(trigger.tableName, trigger.when) {
			return false
		}
		ddls = append(ddls, dropTriggerStatement{d: g.dialect, name: trigger.name, table: trigger.tableName})
		g.forgetTableObjectComment("OBJECT_TRIGGER", trigger.name.Name, trigger.tableName)
		return true
	})

	for _, table := range g.currentTables {
		dropConstraint := func(name Ident) {
			ddls = append(ddls, g.alterTable(table.name, dropConstraintAction{name: name}))
			g.forgetTableObjectComment("OBJECT_CONSTRAINT", name, table.name)
		}
		table.policies = slices.DeleteFunc(table.policies, func(policy Policy) bool {
			if !dependsOnType(table.name, policy.using) && !dependsOnType(table.name, policy.withCheck) {
				return false
			}
			ddls = append(ddls, dropPolicyStatement{d: g.dialect, name: policy.name, table: table.name})
			return true
		})
		table.foreignKeys = slices.DeleteFunc(table.foreignKeys, func(fk ForeignKey) bool {
			if !slices.ContainsFunc(fk.indexColumns, func(column Ident) bool { return changes(table.name, column) }) &&
				!slices.ContainsFunc(fk.referenceColumns, func(column Ident) bool { return changes(fk.referenceTableName, column) }) {
				return false
			}
			dropConstraint(fk.constraintName)
			return true
		})
		for _, column := range getSortedColumns(table.columns) {
			if column.check != nil && dependsOnType(table.name, column.check.definition) {
				dropConstraint(column.check.constraintName)
				column.check = nil
			}
		}
		table.checks = slices.DeleteFunc(table.checks, func(check CheckDefinition) bool {
			if !dependsOnType(table.name, check.definition) {
				return false
			}
			dropConstraint(check.constraintName)
			return true
		})
		table.exclusions = slices.DeleteFunc(table.exclusions, func(exclusion Exclusion) bool {
			if !dependsOnType(table.name, exclusion.where) &&
				!slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool { return dependsOnType(table.name, pair.expression) }) {
				return false
			}
			dropConstraint(exclusion.constraintName)
			return true
		})
		table.indexes = slices.DeleteFunc(table.indexes, func(index Index) bool {
			// PostgreSQL rebuilds an index on the column itself
			if !dependsOnType(table.name, index.where) && !slices.ContainsFunc(index.columns, func(column IndexColumn) bool {
				_, isColumn := column.columnExpr.(*parser.ColName)
				return !isColumn && dependsOnType(table.name, column.columnExpr)
			}) {
				return false
			}
			ddls = append(ddls, g.generateDropIndex(table.name, index.name, index.constraint))
			g.forgetComments(func(objectType string, name QualifiedName, _ Ident) bool {
				return objectType == "OBJECT_INDEX" && g.qualifiedNamesEqual(name, QualifiedName{Schema: table.name.Schema, Name: index.name})
			})
			return true
		})
	}

	g.currentFunctions = slices.DeleteFunc(g.currentFunctions, func(function *Function) bool {
		returnType := function.returnType
		if fields := strings.Fields(returnType); len(fields) > 1 && strings.EqualFold(fields[0], "SETOF") {
			returnType = strings.Join(fields[1:], " ")
		}
		if !g.namesType(returnType, typeName) && !slices.ContainsFunc(function.args, func(arg FunctionArg) bool { return g.namesType(arg.typ, typeName) }) {
			return false
		}
		drop := g.dropFunction(function)
		if heldBack(g.config, drop) {
			return false
		}
		ddls = append(ddls, drop)
		g.forgetComments(func(objectType string, name QualifiedName, _ Ident) bool {
			return objectType == "OBJECT_FUNCTION" && g.qualifiedNamesEqual(name, function.name)
		})
		return true
	})
	return ddls
}

// castsToType reports whether a cast in an AST names a type
func (g *Generator) castsToType(root any, typeName QualifiedName) bool {
	return anyNode(root, func(node any) bool {
		convertType, ok := node.(*parser.ConvertType)
		return ok && g.namesType(convertType.Type, typeName)
	})
}

// namesType reports whether a type name written in SQL, such as public.mood[], names a type or an
// array of it
func (g *Generator) namesType(written string, typeName QualifiedName) bool {
	for strings.HasSuffix(written, "[]") {
		written = strings.TrimSpace(strings.TrimSuffix(written, "[]"))
	}
	parts, ok := parser.SplitPostgresName(written)
	if !ok {
		return false
	}
	switch len(parts) {
	case 1:
		return g.qualifiedNamesEqual(QualifiedName{Name: parts[0]}, typeName)
	case 2:
		return g.qualifiedNamesEqual(QualifiedName{Schema: parts[0], Name: parts[1]}, typeName)
	}
	return false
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

// forgetTableObjectComment forgets the comment on a constraint or a trigger of a table
func (g *Generator) forgetTableObjectComment(kind string, object Ident, table QualifiedName) {
	g.forgetComments(func(objectType string, name QualifiedName, part Ident) bool {
		return objectType == kind && g.identsEqual(part, object) && g.qualifiedNamesEqual(name, table)
	})
}

// forgetComments removes the current comments that match. PostgreSQL drops a comment with its
// object, so that the desired one has to be written again. A constraint or a trigger is passed as
// the part of the table name.
func (g *Generator) forgetComments(match func(objectType string, name QualifiedName, part Ident) bool) {
	g.currentComments = slices.DeleteFunc(g.currentComments, func(comment *Comment) bool {
		object := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)
		var part Ident
		switch comment.comment.ObjectType {
		case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
			part, object = object[0], object[1:]
		}
		if len(object) < 2 {
			return false
		}
		return match(comment.comment.ObjectType, QualifiedName{Schema: object[0], Name: object[1]}, part)
	})
}
