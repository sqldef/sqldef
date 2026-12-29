package schema

import (
	"cmp"
	"log/slog"
	"reflect"
	"slices"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

// generatedColumnChange is how PostgreSQL gets a column from its current generation expression, if
// any, to the desired one
type generatedColumnChange int

const (
	generatedColumnUnchanged generatedColumnChange = iota
	// generatedColumnSetExpression is SET EXPRESSION, of PostgreSQL 17
	generatedColumnSetExpression
	// generatedColumnDropExpression makes a stored generated column a regular one with its values
	generatedColumnDropExpression
	// generatedColumnRecreate drops the column and adds it again
	generatedColumnRecreate
)

func (g *Generator) postgresGeneratedColumnChange(currentTable, desiredTable *Table, current, desired *Column) generatedColumnChange {
	switch {
	case current.generated == desired.generated:
		// Neither is generated, or a held-back column keeps its expression
		return generatedColumnUnchanged
	case current.generated == nil:
		return generatedColumnRecreate
	case desired.generated == nil:
		if current.generated.generatedType == GeneratedTypeStored {
			return generatedColumnDropExpression
		}
		return generatedColumnRecreate
	case current.generated.generatedType != desired.generated.generatedType:
		return generatedColumnRecreate
	}

	currentExpr, desiredExpr := g.typed(current.generated.exprAST, desired.generated.exprAST)
	if g.areSameCheckExprs(g.withRenamedColumns(currentExpr, currentTable, desiredTable), desiredExpr) {
		return generatedColumnUnchanged
	}
	// The new type may not take the values of the old expression, nor the old type those of the new one
	if g.config.PostgresSetExpression && g.haveSameDataType(*current, *desired) && g.haveSameColumnCollation(*current, *desired) {
		return generatedColumnSetExpression
	}
	return generatedColumnRecreate
}

// sortColumnsGeneratedLast moves the generated columns after the others, which they may read, and
// keeps the order otherwise
func sortColumnsGeneratedLast(columns []*Column) {
	rank := func(column *Column) int {
		if column.generated != nil {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(columns, func(a, b *Column) int { return cmp.Compare(rank(a), rank(b)) })
}

// withRenamedColumns returns an expression of the current table as PostgreSQL rewrites it when the
// columns that the desired table renames are renamed
func (g *Generator) withRenamedColumns(expr parser.Expr, currentTable, desiredTable *Table) parser.Expr {
	var renamed []*Column
	for _, column := range getSortedColumns(desiredTable.columns) {
		if g.renamedColumn(currentTable, column) != nil {
			renamed = append(renamed, column)
		}
	}
	if len(renamed) == 0 {
		return expr
	}
	var rename func(expr parser.Expr) parser.Expr
	rename = func(expr parser.Expr) parser.Expr {
		if name, ok := expr.(*parser.ColName); ok {
			for _, column := range renamed {
				if g.identsEqual(name.Name, column.renamedFrom) {
					return &parser.ColName{Name: column.name, Qualifier: name.Qualifier}
				}
			}
			return expr
		}
		return mapChildExprs(expr, rename)
	}
	return rename(expr)
}

// renamedColumn returns the current column that a desired column renames, or nil
func (g *Generator) renamedColumn(currentTable *Table, desired *Column) *Column {
	if desired.renamedFrom.IsEmpty() || g.findColumnByName(currentTable.columns, desired.name) != nil {
		return nil
	}
	return g.findColumnByName(currentTable.columns, desired.renamedFrom)
}

// currentColumn returns the current column that becomes a desired one, by its name or by a rename, or nil
func (g *Generator) currentColumn(currentTable *Table, desired *Column) *Column {
	if column := g.findColumnByName(currentTable.columns, desired.name); column != nil {
		return column
	}
	return g.renamedColumn(currentTable, desired)
}

func hasGeneratedColumn(table *Table) bool {
	for _, column := range table.columns {
		if column.generated != nil {
			return true
		}
	}
	return false
}

// releasePostgresGeneratedColumns returns the statements that drop the generated columns to be
// recreated and the expressions of those that become regular columns. They come before the other
// changes to the table, since PostgreSQL refuses to change the type of a column that a generated
// column reads. The current table is left as the statements leave it, so that the comparison with
// the desired table adds the dropped columns back, along with what PostgreSQL dropped with them.
//
// heldBackColumns are the current columns, by the names of the desired ones, whose changes
// enable_drop holds back.
func (g *Generator) releasePostgresGeneratedColumns(current, desired *Table) (ddls []statement, heldBackColumns map[string]*Column, err error) {
	if !hasGeneratedColumn(current) && !hasGeneratedColumn(desired) {
		return nil, nil, nil
	}
	heldBackColumns = map[string]*Column{}
	for _, desiredColumn := range getSortedColumns(desired.columns) {
		currentColumn := g.currentColumn(current, desiredColumn)
		if currentColumn == nil {
			continue
		}
		switch g.postgresGeneratedColumnChange(current, desired, currentColumn, desiredColumn) {
		case generatedColumnDropExpression:
			drop := g.alterTable(desired.name, dropExpressionAction{column: currentColumn.name})
			ddls = append(ddls, drop)
			if heldBack(g.config, drop) {
				heldBackColumns[desiredColumn.name.Name] = currentColumn
				continue
			}
			regular := *currentColumn
			regular.generated = nil
			current.columns[currentColumn.name.Name] = &regular
		case generatedColumnRecreate:
			drop := g.alterTable(desired.name, dropColumnAction{column: currentColumn.name})
			if heldBack(g.config, drop) {
				// A CHECK is compared on its own
				added := *desiredColumn
				added.check = nil
				add, err := g.addColumn(added, true, columnPosition{})
				if err != nil {
					return nil, nil, err
				}
				ddls = append(ddls, skippedStatements([]statement{drop, g.alterTable(desired.name, add)})...)
				heldBackColumns[desiredColumn.name.Name] = currentColumn
				continue
			}
			ddls = append(ddls, g.releaseColumnDependents(current, currentColumn.name)...)
			ddls = g.appendColumnChange(ddls, current.name, currentColumn.name, drop)
			g.forgetColumn(current, currentColumn)
		}
	}
	return ddls, heldBackColumns, nil
}

// appendGeneratedColumnExpression appends the statement that changes the expression of a generated
// column in place, where releasePostgresGeneratedColumns did not drop the column
func (g *Generator) appendGeneratedColumnExpression(ddls []statement, currentTable, desiredTable *Table, current, desired *Column) []statement {
	if g.postgresGeneratedColumnChange(currentTable, desiredTable, current, desired) != generatedColumnSetExpression {
		return ddls
	}
	return append(ddls, g.alterTable(desiredTable.name, setExpressionAction{column: desired.name, generated: desired.generated}))
}

// generatedColumnExpr returns the expression of a generated column for DDL
func (d dialect) generatedColumnExpr(generated *Generated) string {
	if d.mode != GeneratorModePostgres {
		return generated.expr
	}
	// A quoted name keeps its quotes in legacy mode too, where dropping them would fold its case
	d.legacyIgnoreQuotes = false
	return d.formatExprQuoteAware(generated.exprAST)
}

// without returns a copy of the items that leaves out those to drop, and calls dropped with each
func without[T any](items []T, drop func(T) bool, dropped func(T)) []T {
	var kept []T
	for _, item := range items {
		if drop(item) {
			dropped(item)
		} else {
			kept = append(kept, item)
		}
	}
	return kept
}

// releaseColumnDependents drops the policies of a table that read a column and the foreign keys of
// other columns that reference it, which PostgreSQL does not drop along with the column
func (g *Generator) releaseColumnDependents(table *Table, column Ident) []statement {
	var ddls []statement
	table.policies = without(table.policies, func(policy Policy) bool {
		return g.exprReadsColumn(policy.using, column) || g.exprReadsColumn(policy.withCheck, column)
	}, func(policy Policy) {
		ddls = append(ddls, dropPolicyStatement{d: g.dialect, name: policy.name, table: table.name})
	})
	primaryKey := table.PrimaryKey()
	referencesColumn := func(foreignKey ForeignKey) bool {
		if foreignKey.constraintName.IsEmpty() || !g.qualifiedNamesEqual(foreignKey.referenceTableName, table.name) {
			return false
		}
		if len(foreignKey.referenceColumns) == 0 {
			return primaryKey != nil && g.indexReadsColumn(*primaryKey, column)
		}
		return slices.ContainsFunc(foreignKey.referenceColumns, func(name Ident) bool { return g.identsEqual(name, column) })
	}
	for _, referencing := range g.currentTables {
		referencing.foreignKeys = without(referencing.foreignKeys, referencesColumn, func(foreignKey ForeignKey) {
			ddls = append(ddls, g.alterTable(referencing.name, dropConstraintAction{name: foreignKey.constraintName}))
			g.forgetComments("OBJECT_CONSTRAINT", referencing.name, foreignKey.constraintName)
		})
	}
	return ddls
}

// forgetColumn removes a dropped column from the current schema with what PostgreSQL drops along
// with it: the indexes and the constraints that read it, its privileges and the comments on them
func (g *Generator) forgetColumn(table *Table, column *Column) {
	isColumn := func(name Ident) bool { return g.identsEqual(name, column.name) }
	delete(table.columns, column.name.Name)
	for name, other := range util.CanonicalMapIter(table.columns) {
		if other.check != nil && g.exprReadsColumn(other.check.definition, column.name) {
			unchecked := *other
			unchecked.check = nil
			table.columns[name] = &unchecked
			g.forgetComments("OBJECT_CONSTRAINT", table.name, other.check.constraintName)
		}
	}
	table.indexes = without(table.indexes, func(index Index) bool { return g.indexReadsColumn(index, column.name) }, func(index Index) {
		g.forgetComments("OBJECT_INDEX", table.name, index.name)
		g.forgetComments("OBJECT_CONSTRAINT", table.name, index.name)
	})
	table.checks = without(table.checks, func(check CheckDefinition) bool { return g.exprReadsColumn(check.definition, column.name) }, func(check CheckDefinition) {
		g.forgetComments("OBJECT_CONSTRAINT", table.name, check.constraintName)
	})
	table.foreignKeys = without(table.foreignKeys, func(foreignKey ForeignKey) bool { return slices.ContainsFunc(foreignKey.indexColumns, isColumn) }, func(foreignKey ForeignKey) {
		g.forgetComments("OBJECT_CONSTRAINT", table.name, foreignKey.constraintName)
	})
	table.exclusions = without(table.exclusions, func(exclusion Exclusion) bool {
		return g.exprReadsColumn(exclusion.where, column.name) || slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool {
			return g.exprReadsColumn(pair.expression, column.name)
		})
	}, func(exclusion Exclusion) {
		g.forgetComments("OBJECT_CONSTRAINT", table.name, exclusion.constraintName)
	})
	g.forgetComments("OBJECT_COLUMN", table.name, column.name)
	for _, priv := range g.currentPrivileges {
		if !g.qualifiedNamesEqual(priv.tableName, table.name) {
			continue
		}
		// A GRANT on several tables shares its privileges between them, so they are built anew
		var privileges []Privilege
		for _, privilege := range priv.privileges {
			if len(privilege.Columns) > 0 {
				privilege.Columns = slices.DeleteFunc(slices.Clone(privilege.Columns), isColumn)
				if len(privilege.Columns) == 0 {
					continue
				}
			}
			privileges = append(privileges, privilege)
		}
		priv.privileges = privileges
	}
	g.currentPrivileges = slices.DeleteFunc(g.currentPrivileges, func(priv *GrantPrivilege) bool { return len(priv.privileges) == 0 })
}

// forgetComments removes the comment on an object of a table from the current schema
func (g *Generator) forgetComments(objectType string, table QualifiedName, name Ident) {
	g.currentComments = slices.DeleteFunc(g.currentComments, func(comment *Comment) bool {
		if comment.comment.ObjectType != objectType {
			return false
		}
		parts := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)
		switch objectType {
		case "OBJECT_COLUMN":
			return g.qualifiedNamesEqual(QualifiedName{Schema: parts[0], Name: parts[1]}, table) && g.identsEqual(parts[2], name)
		case "OBJECT_CONSTRAINT":
			return g.identsEqual(parts[0], name) && g.qualifiedNamesEqual(QualifiedName{Schema: parts[1], Name: parts[2]}, table)
		case "OBJECT_INDEX":
			return g.qualifiedNamesEqual(QualifiedName{Schema: parts[0], Name: parts[1]}, QualifiedName{Schema: table.Schema, Name: name})
		default:
			panic("unexpected comment object type: " + objectType)
		}
	})
}

func (g *Generator) indexReadsColumn(index Index, column Ident) bool {
	return slices.ContainsFunc(index.columns, func(key IndexColumn) bool { return g.exprReadsColumn(key.columnExpr, column) }) ||
		slices.ContainsFunc(index.included, func(name Ident) bool { return g.identsEqual(name, column) }) ||
		g.exprReadsColumn(index.where, column)
}

// exprReadsColumn reports whether an expression of a table names one of its columns
func (g *Generator) exprReadsColumn(expr parser.Expr, column Ident) bool {
	reads := false
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if reads || !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		if name, ok := v.Interface().(*parser.ColName); ok {
			reads = g.identsEqual(name.Name, column)
			return
		}
		visitChildren(v, visit)
	}
	visit(reflect.ValueOf(expr))
	return reads
}

// keepHeldBackColumn returns a desired column as the current one that it keeps, under its own name
func keepHeldBackColumn(current, desired Column) Column {
	slog.Debug("Keeping a column whose recreation is held back", "column", desired.name.Name)
	kept := current
	kept.name = desired.name
	kept.renamedFrom = desired.renamedFrom
	kept.position = desired.position
	kept.check = desired.check
	return kept
}
