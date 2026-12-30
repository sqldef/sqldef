package schema

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

type foreignKeyAction int

const (
	foreignKeyKept foreignKeyAction = iota
	foreignKeyAdded
	foreignKeyRecreated
	foreignKeyObsolete
)

// plannedForeignKey is what becomes of a foreign key of an existing table, or of one that ALTER TABLE adds.
type plannedForeignKey struct {
	tableName QualifiedName
	action    foreignKeyAction
	current   *ForeignKey    // nil if added
	desired   *ForeignKey    // nil if obsolete, or if sqldef doesn't manage the referenced table
	input     *AddForeignKey // The statement that declares desired, if it isn't CREATE TABLE
	order     int            // of the declaration
	dropped   bool
}

// planForeignKeys pairs the desired foreign keys with the current ones, once and for all: every statement on
// foreign keys comes from the plan. A current foreign key is dropped at the first point that needs it gone, by
// dropForeignKeys, and all of them are added at the end, by addForeignKeys.
func (g *Generator) planForeignKeys(desiredDDLs []DDL) {
	type tablePlan struct {
		tableName QualifiedName
		desired   []*plannedForeignKey
	}
	var tables []*tablePlan
	planOf := func(tableName QualifiedName) *tablePlan {
		for _, table := range tables {
			if g.qualifiedNamesEqual(table.tableName, tableName) {
				return table
			}
		}
		tables = append(tables, &tablePlan{tableName: tableName})
		return tables[len(tables)-1]
	}
	for order, ddl := range desiredDDLs {
		switch stmt := ddl.(type) {
		case *CreateTable:
			if g.findTableByName(g.currentTables, stmt.table.name) == nil {
				continue // Created along with the table
			}
			table := planOf(stmt.table.name)
			for _, foreignKey := range stmt.table.foreignKeys {
				table.desired = append(table.desired, &plannedForeignKey{tableName: stmt.table.name, desired: &foreignKey, order: order})
			}
		case *AddForeignKey:
			table := planOf(stmt.tableName)
			foreignKey := stmt.foreignKey
			table.desired = append(table.desired, &plannedForeignKey{tableName: stmt.tableName, desired: &foreignKey, input: stmt, order: order})
		}
	}
	for _, currentTable := range g.currentTables {
		table := planOf(currentTable.name)
		table.desired = g.planForeignKeysOfTable(currentTable.foreignKeys, table.desired)
		for i := range currentTable.foreignKeys {
			current := &currentTable.foreignKeys[i]
			if j := slices.IndexFunc(table.desired, func(fk *plannedForeignKey) bool { return fk.current == current }); j >= 0 {
				g.foreignKeys = append(g.foreignKeys, table.desired[j])
				continue
			}
			action := foreignKeyObsolete
			if g.findTableByName(g.desiredTables, current.referenceTableName) == nil && g.findTableByName(g.currentTables, current.referenceTableName) == nil {
				action = foreignKeyKept // sqldef doesn't manage the referenced table, such as one in skip_tables
			}
			g.foreignKeys = append(g.foreignKeys, &plannedForeignKey{tableName: table.tableName, action: action, current: current})
		}
	}
	for _, table := range tables {
		if g.findTableByName(g.currentTables, table.tableName) == nil {
			table.desired = g.planForeignKeysOfTable(nil, table.desired)
		}
		for _, fk := range table.desired {
			if fk.current == nil {
				g.foreignKeys = append(g.foreignKeys, fk)
			}
		}
	}

	for _, fk := range g.foreignKeys {
		if fk.desired != nil && fk.input == nil && fk.desired.constraintName.IsEmpty() && fk.action != foreignKeyKept {
			fk.desired.constraintName = g.generateForeignKeyName(fk)
		}
	}
}

// planForeignKeysOfTable pairs the foreign keys of a table, the surest pairs first.
func (g *Generator) planForeignKeysOfTable(current []ForeignKey, desired []*plannedForeignKey) []*plannedForeignKey {
	isPaired := func(foreignKey *ForeignKey) bool {
		return slices.ContainsFunc(desired, func(fk *plannedForeignKey) bool { return fk.current == foreignKey })
	}
	pair := func(matches func(desired *ForeignKey, current *ForeignKey) bool) {
		for _, fk := range desired {
			for i := range current {
				if fk.current == nil && !isPaired(&current[i]) && matches(fk.desired, &current[i]) {
					fk.current = &current[i]
				}
			}
		}
	}

	if g.mode == GeneratorModeSQLite3 {
		// SQLite cannot change a foreign key. They have no name in most cases, so any stands for another.
		for _, fk := range desired {
			fk.action = foreignKeyKept
			if g.findForeignKeyByName(current, fk.desired.constraintName) == nil {
				fk.action = foreignKeyAdded
			}
		}
		return desired
	}

	pair(func(desired, current *ForeignKey) bool {
		return !desired.constraintName.IsEmpty() && g.identsEqual(desired.constraintName, current.constraintName)
	})
	pair(func(desired, current *ForeignKey) bool {
		return desired.constraintName.IsEmpty() && g.areSameForeignKeys(*desired, *current)
	})
	// Declaring a foreign key twice doesn't need another one
	desired = slices.DeleteFunc(slices.Clone(desired), func(fk *plannedForeignKey) bool {
		return fk.current == nil && fk.desired.constraintName.IsEmpty() && slices.ContainsFunc(desired, func(other *plannedForeignKey) bool {
			return other.current != nil && g.areSameForeignKeys(*other.current, *fk.desired) && g.areSameForeignKeys(*other.current, *other.desired)
		})
	})
	pair(func(desired, current *ForeignKey) bool {
		return desired.constraintName.IsEmpty() && g.foreignKeysMatchByColumns(*desired, *current)
	})
	// The rest replaces what the columns referred to before
	pair(func(desired, current *ForeignKey) bool {
		return slices.EqualFunc(desired.indexColumns, current.indexColumns, g.identsEqual)
	})

	var planned []*plannedForeignKey
	for _, fk := range desired {
		isManaged := fk.input == nil || !isToSkippedTable(*fk.desired, g.config)
		switch {
		case fk.current == nil && !isManaged:
			continue
		case fk.current == nil:
			fk.action = foreignKeyAdded
		case !isManaged || g.areSameForeignKeys(*fk.current, *fk.desired) &&
			(fk.desired.constraintName.IsEmpty() || g.identsEqual(fk.desired.constraintName, fk.current.constraintName)):
			fk.action = foreignKeyKept
		default:
			fk.action = foreignKeyRecreated
		}
		if fk.current != nil && fk.input == nil && fk.desired.constraintName.IsEmpty() && g.foreignKeysMatchByColumns(*fk.current, *fk.desired) {
			fk.desired.constraintName = fk.current.constraintName
		}
		planned = append(planned, fk)
	}
	return planned
}

// dropForeignKeys drops the foreign keys that match, unless they are gone already.
func (g *Generator) dropForeignKeys(matches func(fk *plannedForeignKey) bool) []statement {
	var ddls []statement
	for _, fk := range g.foreignKeys {
		if fk.current == nil || fk.dropped || !matches(fk) {
			continue
		}
		fk.dropped = true
		switch {
		case g.mode == GeneratorModeSQLite3:
		case fk.current.constraintName.IsEmpty(): // The current schema comes from a file that doesn't tell the name
		case g.mode == GeneratorModeMysql:
			// MySQL 5.7 has no DROP CONSTRAINT, and that of TiDB does not find foreign keys
			ddls = append(ddls, g.alterTable(fk.tableName, dropForeignKeyAction{name: fk.current.constraintName}))
		default:
			ddls = append(ddls, g.alterTable(fk.tableName, dropConstraintAction{name: fk.current.constraintName}))
		}
	}
	return ddls
}

// dropForeignKeysReferencing drops the foreign keys that refer to a table, to add them again if they are desired.
// currentTable is a copy of the current table.
func (g *Generator) dropForeignKeysReferencing(currentTable *Table) []statement {
	var ddls []statement
	for _, fk := range g.foreignKeys {
		if fk.current == nil || fk.dropped || !g.qualifiedNamesEqual(fk.current.referenceTableName, currentTable.name) {
			continue
		}
		if fk.action == foreignKeyKept && fk.desired != nil {
			fk.action = foreignKeyRecreated
		}
		ddls = append(ddls, g.dropForeignKeys(func(other *plannedForeignKey) bool { return other == fk })...)

		// Also drop the index that MySQL created for the foreign key
		if g.mode == GeneratorModeMysql {
			referencingTable := g.findTableByName(g.currentTables, fk.tableName)
			desiredTable := g.findTableByName(g.desiredTables, fk.tableName)
			isImplicit := func(index Index) bool {
				return g.identsEqual(index.name, fk.current.constraintName) &&
					(desiredTable == nil || g.findIndexByName(desiredTable.indexes, index.name) == nil)
			}
			if slices.ContainsFunc(referencingTable.indexes, isImplicit) {
				ddls = append(ddls, g.alterTable(fk.tableName, dropIndexAction{name: fk.current.constraintName}))
				referencingTable.indexes = slices.DeleteFunc(slices.Clone(referencingTable.indexes), isImplicit)
				if g.qualifiedNamesEqual(referencingTable.name, currentTable.name) {
					currentTable.indexes = referencingTable.indexes
				}
			}
		}
	}
	return ddls
}

// addForeignKeys adds the new and the recreated foreign keys. The latter go first, so that the server doesn't give
// their names to those without one.
func (g *Generator) addForeignKeys() []statement {
	foreignKeys := slices.Clone(g.foreignKeys)
	slices.SortStableFunc(foreignKeys, func(a, b *plannedForeignKey) int { return cmp.Compare(a.order, b.order) })
	var recreated, added []statement
	for _, fk := range foreignKeys {
		if fk.action != foreignKeyAdded && fk.action != foreignKeyRecreated {
			continue
		}
		var ddl statement = g.alterTable(fk.tableName, addForeignKeyAction{foreignKey: *fk.desired})
		if fk.input != nil {
			ddl = g.inputAlterTable(fk.input)
		}
		if fk.action == foreignKeyRecreated && !fk.desired.constraintName.IsEmpty() {
			recreated = append(recreated, ddl)
		} else {
			added = append(added, ddl)
		}
	}
	return append(recreated, added...)
}

// generateForeignKeyName names a foreign key that is added without a name after its first column. PostgreSQL does
// so by itself. The names are unique per database on MySQL and per schema on SQL Server.
func (g *Generator) generateForeignKeyName(foreignKey *plannedForeignKey) Ident {
	var build func(tableName, columnName, disambiguator string) Ident
	switch g.mode {
	case GeneratorModeMysql:
		build = buildMysqlForeignKeyName
	case GeneratorModeMssql:
		build = buildMssqlForeignKeyName
	default:
		return Ident{}
	}
	isTaken := func(name Ident) bool {
		return slices.ContainsFunc(g.desiredTables, func(table *Table) bool { return g.findForeignKeyByName(table.foreignKeys, name) != nil }) ||
			slices.ContainsFunc(g.foreignKeys, func(fk *plannedForeignKey) bool {
				return fk.current != nil && fk.action != foreignKeyRecreated && g.identsEqual(fk.current.constraintName, name) ||
					fk.desired != nil && g.identsEqual(fk.desired.constraintName, name)
			})
	}
	tableName, columnName := foreignKey.tableName.Name.Name, foreignKey.desired.indexColumns[0].Name
	name := build(tableName, columnName, "")
	for i := 2; isTaken(name); i++ {
		name = build(tableName, columnName, fmt.Sprintf("_%d", i))
	}
	return name
}

// nameCurrentForeignKeys names the foreign keys without a name in a current schema that comes from a file as
// PostgreSQL and MySQL do. SQL Server's names can't be predicted.
func (g *Generator) nameCurrentForeignKeys(ddls []DDL) {
	if g.mode != GeneratorModePostgres && g.mode != GeneratorModeMysql {
		return
	}
	names := make(map[string]bool)
	key := func(tableName QualifiedName, constraintName Ident) string {
		return normalizeNameKey(tableName, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames) +
			":" + normalizeIdentKey(constraintName, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	}
	build := func(tableName QualifiedName, foreignKey ForeignKey, number int) Ident {
		if g.mode == GeneratorModeMysql {
			return NewIdentWithQuoteDetected(fmt.Sprintf("%s_ibfk_%d", tableName.Name.Name, number+1))
		}
		var disambiguator string
		if number > 0 {
			disambiguator = strconv.Itoa(number)
		}
		columnNames := util.TransformSlice(foreignKey.indexColumns, func(column Ident) string { return column.Name })
		return buildPostgresForeignKeyName(tableName.Name.Name, strings.Join(columnNames, "_"), disambiguator)
	}
	setName := func(tableName QualifiedName, foreignKey *ForeignKey) {
		if foreignKey.constraintName.IsEmpty() {
			foreignKey.constraintName = build(tableName, *foreignKey, 0)
			for i := 1; names[key(tableName, foreignKey.constraintName)]; i++ {
				foreignKey.constraintName = build(tableName, *foreignKey, i)
			}
		}
		names[key(tableName, foreignKey.constraintName)] = true
	}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateTable:
			for i := range stmt.table.foreignKeys {
				setName(stmt.table.name, &stmt.table.foreignKeys[i])
			}
		case *AddForeignKey:
			setName(stmt.tableName, &stmt.foreignKey)
		}
	}
}

// areSameReferenceColumns compares the columns that two foreign keys to the same table refer to. Those that are
// unknown, because the referenced table isn't declared, are taken as the same as any.
func (g *Generator) areSameReferenceColumns(foreignKeyA, foreignKeyB ForeignKey) bool {
	columnsA, columnsB := foreignKeyA.referenceColumns, foreignKeyB.referenceColumns
	if len(columnsA) == 0 {
		columnsA = foreignKeyA.primaryKeyColumns
	}
	if len(columnsB) == 0 {
		columnsB = foreignKeyB.primaryKeyColumns
	}
	return len(columnsA) == 0 || len(columnsB) == 0 || slices.EqualFunc(columnsA, columnsB, g.identsEqual)
}

// resolvePrimaryKeyColumns looks up the columns that the foreign keys declared without the referenced columns
// refer to. They are for comparison: the generated statements leave them out as the declaration does. The
// referenced table is looked up in fallback when ddls don't have it.
func (g *Generator) resolvePrimaryKeyColumns(ddls []DDL, fallback []DDL) {
	resolve := func(foreignKey *ForeignKey) {
		if len(foreignKey.referenceColumns) > 0 {
			return
		}
		foreignKey.primaryKeyColumns = g.primaryKeyColumns(ddls, foreignKey.referenceTableName)
		if len(foreignKey.primaryKeyColumns) == 0 {
			foreignKey.primaryKeyColumns = g.primaryKeyColumns(fallback, foreignKey.referenceTableName)
		}
	}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateTable:
			for i := range stmt.table.foreignKeys {
				resolve(&stmt.table.foreignKeys[i])
			}
		case *AddForeignKey:
			resolve(&stmt.foreignKey)
		}
	}
}

func (g *Generator) primaryKeyColumns(ddls []DDL, tableName QualifiedName) []Ident {
	indexColumns := func(index Index) []Ident {
		return util.TransformSlice(index.columns, func(column IndexColumn) Ident {
			return column.columnExpr.(*parser.ColName).Name
		})
	}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateTable:
			if !g.qualifiedNamesEqual(stmt.table.name, tableName) {
				continue
			}
			for _, column := range stmt.table.columns {
				if column.keyOption == ColumnKeyPrimary {
					return []Ident{column.name}
				}
			}
			for _, index := range stmt.table.indexes {
				if index.primary {
					return indexColumns(index)
				}
			}
		case *AddPrimaryKey:
			if g.qualifiedNamesEqual(stmt.tableName, tableName) {
				return indexColumns(stmt.index)
			}
		case *AddIndex:
			if stmt.index.primary && g.qualifiedNamesEqual(stmt.tableName, tableName) {
				return indexColumns(stmt.index)
			}
		case *CreatePartitionOf:
			if g.qualifiedNamesEqual(stmt.tableName, tableName) {
				return g.primaryKeyColumns(ddls, stmt.parentTable)
			}
		}
	}
	return nil
}
