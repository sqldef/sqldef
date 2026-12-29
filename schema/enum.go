package schema

import (
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/schema/pgcatalog"
	"github.com/sqldef/sqldef/v3/util"
)

// generateDDLsForEnumValues changes the values of an existing enum type. PostgreSQL can rename a
// value and add one anywhere, but it can neither remove nor move one, for which the type is
// created again. databaseName is the name that the type has before this run.
func (g *Generator) generateDDLsForEnumValues(current, desired *Type, databaseName QualifiedName) ([]statement, error) {
	var ddls []statement
	values := enumLabels(current.enumValues)
	desiredValues := enumLabels(desired.enumValues)
	if value := renamedInCycle(desired.enumValues); value != "" {
		// A later run could not tell whether they are renamed already
		return nil, fmt.Errorf("the values of enum type %s cannot swap their names by @renamed: '%s'", desired.name.RawString(), value)
	}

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
		recreation = g.newEnumRecreation(current, desired, databaseName)
		if !g.config.EnableDrop {
			// Shown as skipped, like every other drop
		} else if obstacle := recreation.prepare(values); obstacle != "" {
			slog.Warn("An enum type is not created again to remove or reorder its values.",
				"type", current.name.RawString(), "reason", obstacle)
		} else {
			return append(ddls, recreation.run()...), nil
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
	return ddls, nil
}

// renamedInCycle returns a value that takes the name of a renamed one, which directly or indirectly
// takes its own, or ""
func renamedInCycle(values []EnumValue) string {
	renamedFrom := map[string]string{}
	for _, value := range values {
		if !value.renamedFrom.IsEmpty() && value.renamedFrom.Name != value.value {
			renamedFrom[value.value] = value.renamedFrom.Name
		}
	}
	for _, value := range values {
		from, renamed := renamedFrom[value.value]
		for i := 0; renamed && i < len(values); i++ {
			if from == value.value {
				return from
			}
			from, renamed = renamedFrom[from]
		}
	}
	return ""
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
// disabled. Only the database knows all of them, and what else would make the run fail.
type enumRecreation struct {
	*Generator
	current, desired *Type
	names            []QualifiedName // the names that the current schema has for the type
	databaseName     QualifiedName   // the name of the type before this run
	oldName          QualifiedName   // the name of the old type while the new one takes its place
	columns          map[*Table][]*Column
	reordered        bool     // whether values that stay change their order
	leaving          []string // the columns of the type that this run drops or gives another type
	dependents       []enumDependent
	writtenNames     []string                    // of the type in the casts to create again
	access           database.PostgresTypeAccess // of the old type, to give to the new one
}

func (g *Generator) newEnumRecreation(current, desired *Type, databaseName QualifiedName) *enumRecreation {
	r := &enumRecreation{Generator: g, current: current, desired: desired, databaseName: databaseName, columns: map[*Table][]*Column{}}
	r.names = []QualifiedName{current.name}
	if !g.qualifiedNamesEqual(databaseName, current.name) {
		// The expressions of the current schema still name a type renamed in this run by its old name
		r.names = append(r.names, databaseName)
	}
	r.chooseOldName()
	for _, table := range g.currentTables {
		for _, column := range getSortedColumns(table.columns) {
			if !g.columnHasType(column, current) {
				continue
			}
			if desiredColumn := r.findDesiredColumn(table.name, column.name); desiredColumn != nil && g.columnHasType(desiredColumn, desired) {
				r.columns[table] = append(r.columns[table], column)
			} else {
				r.leaving = append(r.leaving, table.name.RawString()+"."+column.name.Name)
			}
		}
	}
	r.dependents = r.findDependents()
	return r
}

// findDesiredTable follows @renamed only if this run renames the table, not if it drops it
func (r *enumRecreation) findDesiredTable(name QualifiedName) *Table {
	table := r.Generator.findDesiredTable(name)
	if table != nil && !r.qualifiedNamesEqual(table.name, name) && r.findTableByName(r.currentTables, table.name) != nil {
		return nil
	}
	return table
}

// findDesiredColumn follows @renamed only if this run renames the column, not if it drops it
func (r *enumRecreation) findDesiredColumn(tableName QualifiedName, name Ident) *Column {
	if r.findDesiredTable(tableName) == nil {
		return nil
	}
	column := r.Generator.findDesiredColumn(tableName, name)
	if column != nil && !r.identsEqual(column.name, name) && r.findColumnByName(r.findTableByName(r.currentTables, tableName).columns, column.name) != nil {
		return nil
	}
	return column
}

func (r *enumRecreation) chooseOldName() {
	r.oldName = QualifiedName{Schema: r.current.name.Schema, Name: r.current.name.Name}
	for i := 1; i == 1 || r.findType(r.currentTypes, &Type{name: r.oldName}) != nil || slices.Contains(r.access.TakenNames, r.oldName.Name.Name); i++ {
		suffix := "_sqldef_old"
		if i > 1 {
			suffix += strconv.Itoa(i)
		}
		const maxLen = 63 // PostgreSQL cuts a longer name
		r.oldName.Name.Name = clipIdentifier(r.current.name.Name.Name, maxLen-len(suffix)) + suffix
	}
}

// enumDependent is a default, a CHECK constraint or an index to create again with the type
type enumDependent struct {
	table      *Table
	kind       enumDependentKind
	name       Ident // of the column of a default
	constraint bool  // whether an index is one of a constraint
}

type enumDependentKind int

const (
	enumDependentDefault enumDependentKind = iota
	enumDependentCheck
	enumDependentIndex
)

// prepare returns why the type is not created again, or "", which spares the run from failing.
// values are those of the current type under their names after this run.
func (r *enumRecreation) prepare(values []string) string {
	if r.keepsEnumTypes {
		return concurrentIndexObstacle
	}
	if r.config.DisableDdlTransaction {
		return "A failure would leave constraints and indexes dropped without a DDL transaction."
	}
	sameName := slices.DeleteFunc(slices.Clone(r.currentTypes), func(t *Type) bool { return !r.qualifiedNamesEqual(t.name, r.current.name) })
	if len(sameName) > 1 {
		return "Another type has the same name in another case, which legacy_ignore_quotes does not tell apart."
	}
	if _, builtin := pgcatalog.BuiltinTypeName(r.current.name.Name.Name); builtin {
		return "The type has the name of a built-in one, which the parser does not tell apart."
	}
	if parser.IsPostgresColumnNameKeyword(r.current.name.Schema.Name) {
		return "The schema of the type has the name of a SQL keyword, which PostgreSQL does not accept in the name of a type without quotes."
	}
	if len(r.leaving) > 0 {
		return r.leaving[0] + " still has the type before this run. Run again after it."
	}
	for _, dependent := range r.dependents {
		if dependent.name.IsEmpty() {
			return "A constraint or an index without a name in " + dependent.table.name.RawString() + " depends on the type."
		}
		if name := r.nameInOtherCase(dependent.table); r.legacyIgnoreQuotes && name != "" {
			return "The schema file has " + name + " in another case than the database, which legacy_ignore_quotes cannot refer to."
		}
		if r.takesName(dependent) {
			return "PostgreSQL could give the name of " + dependent.name.Name + " to another constraint or index that this run creates. Run again after it, or rename " + dependent.name.Name + "."
		}
		if dependent.kind != enumDependentIndex {
			continue
		}
		if difference := r.undeclaredIndexDifference(dependent); difference != "" {
			return "The schema file does not state the " + difference + " of " + dependent.name.Name + " in " + dependent.table.name.RawString() + "."
		}
	}
	stay := func(all, other []string) []string {
		return slices.DeleteFunc(slices.Clone(all), func(value string) bool { return !slices.Contains(other, value) })
	}
	desiredValues := enumLabels(r.desired.enumValues)
	r.reordered = !slices.Equal(stay(values, desiredValues), stay(desiredValues, values))
	for _, table := range r.currentTables {
		if desired := r.findDesiredTable(table.name); desired != nil {
			if reason := r.desiredObstacle(desired); reason != "" {
				return reason
			}
		}
	}
	if r.config.PostgresPrepareTypeRecreation == nil {
		slog.Warn("No database tells whether an enum type can be created again. It cannot when, for example, a view depends on it or a row has a removed value.",
			"type", r.current.name.RawString())
		return ""
	}

	recreation := database.PostgresTypeRecreation{Type: r.databaseName, WrittenNames: r.writtenNames, Reordered: r.reordered}
	recreation.RemovedValues = slices.DeleteFunc(slices.Clone(values), func(value string) bool { return slices.Contains(desiredValues, value) })
	for _, table := range r.currentTables {
		for _, column := range r.columns[table] {
			recreation.Columns = append(recreation.Columns, database.PostgresTablePart{Table: table.name, Name: column.name.Name})
		}
	}
	// Those dropped for another type are still in the database
	for _, dependent := range append(slices.Clone(r.droppedForEnums), r.dependents...) {
		part := database.PostgresTablePart{Table: dependent.table.name, Name: dependent.name.Name}
		switch dependent.kind {
		case enumDependentDefault:
			recreation.Defaults = append(recreation.Defaults, part)
		case enumDependentCheck:
			recreation.Constraints = append(recreation.Constraints, part)
		case enumDependentIndex:
			recreation.Indexes = append(recreation.Indexes, part)
		}
	}
	access, obstacle, err := r.config.PostgresPrepareTypeRecreation(recreation)
	if err != nil {
		return "The database does not tell whether it can be: " + err.Error()
	}
	r.access = access
	r.chooseOldName()
	return obstacle
}

// nameInOtherCase returns the name of a table or of a column of it that the schema file has in
// another case, or ""
func (r *enumRecreation) nameInOtherCase(table *Table) string {
	differs := func(name, desired Ident) bool {
		return name.Name != desired.Name && strings.EqualFold(name.Name, desired.Name)
	}
	desiredTable := r.findDesiredTable(table.name)
	if desiredTable == nil {
		return ""
	}
	if differs(table.name.Name, desiredTable.name.Name) {
		return table.name.RawString()
	}
	for _, column := range getSortedColumns(table.columns) {
		if desired := r.findDesiredColumn(table.name, column.name); desired != nil && differs(column.name, desired.name) {
			return table.name.RawString() + "." + column.name.Name
		}
	}
	return ""
}

// desiredIndex finds what a dependent index is in the desired schema
func (r *enumRecreation) desiredIndex(dependent enumDependent) *Index {
	desiredTable := r.findDesiredTable(dependent.table.name)
	if desiredTable == nil {
		return nil
	}
	current := r.findIndexByName(dependent.table.indexes, dependent.name)
	for _, matches := range []func(desired Index) bool{
		func(desired Index) bool { return r.identsEqual(desired.name, dependent.name) },
		func(desired Index) bool { return r.identsEqual(desired.renamedFrom, dependent.name) },
		func(desired Index) bool {
			return desired.name.IsEmpty() && desired.AccessMethod() == current.AccessMethod() && r.areSameIndexes(desiredTable.columns, *current, desired)
		},
		func(desired Index) bool {
			return desired.name.IsEmpty() && r.areSameIndexes(desiredTable.columns, *current, desired)
		},
	} {
		if i := slices.IndexFunc(desiredTable.indexes, matches); i >= 0 {
			return &desiredTable.indexes[i]
		}
	}
	return nil
}

// undeclaredIndexDifference returns what an index would lose, as the diff ignores it, or ""
func (r *enumRecreation) undeclaredIndexDifference(dependent enumDependent) string {
	desired := r.desiredIndex(dependent)
	if desired == nil {
		return ""
	}
	current := r.findIndexByName(dependent.table.indexes, dependent.name)
	if current.AccessMethod() != desired.AccessMethod() {
		return "access method " + current.AccessMethod()
	}
	for _, option := range current.options {
		if findIndexOptionByName(desired.options, option.optionName) == nil {
			return "option " + option.optionName
		}
	}
	return ""
}

// keepName gives the name of a constraint or an index to the desired one that has none, as
// PostgreSQL would generate another one
func (r *enumRecreation) keepName(dependent enumDependent) {
	switch dependent.kind {
	case enumDependentCheck:
		desiredTable := r.findDesiredTable(dependent.table.name)
		if desiredTable == nil {
			return
		}
		isDependent := func(check *CheckDefinition) bool { return r.identsEqual(check.constraintName, dependent.name) }
		desired := tableChecks(desiredTable)
		if slices.ContainsFunc(desired, isDependent) {
			return
		}
		current := tableChecks(dependent.table)
		current = slices.DeleteFunc(current, func(check *CheckDefinition) bool { return !isDependent(check) })
		for _, check := range desired {
			if check.constraintName.IsEmpty() && r.areSameCheckDefinition(current[0], check) {
				check.constraintName = dependent.name
				return
			}
		}
	case enumDependentIndex:
		if desired := r.desiredIndex(dependent); desired != nil && desired.name.IsEmpty() {
			desired.name = dependent.name
		}
	}
}

// takesName reports whether PostgreSQL could give the name of a dropped dependent to something that
// this run adds without a name
func (r *enumRecreation) takesName(dependent enumDependent) bool {
	if dependent.kind == enumDependentDefault {
		return false
	}
	// PostgreSQL joins the name of the table, the columns and a label, and shortens the first two
	name := strings.ToLower(strings.TrimRight(dependent.name.Name, "0123456789"))
	couldBeOf := func(table QualifiedName, labels []string) bool {
		const minLen = 26 // of the name of a table that PostgreSQL shortens, with the longest label
		return strings.HasPrefix(name, clipIdentifier(strings.ToLower(table.Name.Name), minLen)) &&
			slices.ContainsFunc(labels, func(label string) bool { return strings.HasSuffix(name, "_"+label) })
	}
	for _, desired := range r.desiredTables {
		current := &Table{}
		for _, table := range r.currentTables {
			if r.findDesiredTable(table.name) == desired {
				current = table
			}
		}
		// The names of indexes are those of their schema, and the names of checks those of their table
		if dependent.kind == enumDependentIndex && !r.identsEqual(desired.name.Schema, dependent.table.name.Schema) ||
			dependent.kind == enumDependentCheck && current != dependent.table {
			continue
		}
		labels := r.generatedNameLabels(current, desired)
		if couldBeOf(desired.name, labels) {
			return true
		}
		if dependent.kind == enumDependentIndex && r.namesPartitionIndexes(current, desired, labels, func(partition QualifiedName) bool {
			return r.identsEqual(partition.Schema, dependent.table.name.Schema) && couldBeOf(partition, indexNameLabels)
		}) {
			return true
		}
	}
	for _, desired := range r.desiredViews {
		var current []Index
		if view := r.findViewByName(r.currentViews, desired.name); view != nil {
			current = view.indexes
		}
		if dependent.kind == enumDependentIndex && r.identsEqual(desired.name.Schema, dependent.table.name.Schema) &&
			couldBeOf(desired.name, r.generatedNameLabels(&Table{indexes: current}, &Table{indexes: desired.indexes})) {
			return true
		}
	}
	return false
}

var indexNameLabels = []string{"idx", "key", "pkey", "excl"}

// namesPartitionIndexes reports whether PostgreSQL generates names for the indexes of a partition of
// a table that matches, as it does even if the ones of the table have a name. labels are the
// generatedNameLabels of the table.
func (r *enumRecreation) namesPartitionIndexes(current, desired *Table, labels []string, matches func(partition QualifiedName) bool) bool {
	addsIndex := slices.ContainsFunc(labels, func(label string) bool { return slices.Contains(indexNameLabels, label) }) ||
		slices.ContainsFunc(r.dependents, func(dependent enumDependent) bool {
			return dependent.kind == enumDependentIndex && dependent.table == current
		}) ||
		slices.ContainsFunc(desired.indexes, func(index Index) bool {
			return !slices.ContainsFunc(current.indexes, func(existing Index) bool { return r.areSameIndexes(desired.columns, existing, index) })
		}) ||
		slices.ContainsFunc(desired.exclusions, func(exclusion Exclusion) bool {
			return r.findExclusionByDefinition(current.exclusions, exclusion) == nil
		})
	var matchesBelow func(parent QualifiedName) bool
	matchesBelow = func(parent QualifiedName) bool {
		return slices.ContainsFunc(r.desiredPartitionOfs, func(partition *CreatePartitionOf) bool {
			if !r.qualifiedNamesEqual(partition.parentTable, parent) {
				return false
			}
			added := r.findPartitionOfByName(r.currentPartitionOfs, partition.tableName) == nil
			return (addsIndex || added) && matches(partition.tableName) || matchesBelow(partition.tableName)
		})
	}
	return matchesBelow(desired.name)
}

// generatedNameLabels returns how the names end that PostgreSQL generates for what a run adds to a
// table without a name
func (r *enumRecreation) generatedNameLabels(current, desired *Table) []string {
	var labels []string
	for _, column := range desired.columns {
		existing := &Column{}
		for _, currentColumn := range current.columns {
			if r.findDesiredColumn(current.name, currentColumn.name) == column {
				existing = currentColumn
			}
		}
		if column.keyOption.isUnique() && existing.name.IsEmpty() { // the diff ignores it for an existing column
			labels = append(labels, "key")
		}
		if column.keyOption == ColumnKeyPrimary && existing.keyOption != ColumnKeyPrimary && current.PrimaryKey() == nil {
			labels = append(labels, "pkey")
		}
		if !column.references.IsEmpty() && existing.references.IsEmpty() && !slices.ContainsFunc(current.foreignKeys, func(key ForeignKey) bool {
			return len(key.indexColumns) == 1 && r.identsEqual(key.indexColumns[0], existing.name)
		}) {
			labels = append(labels, "fkey")
		}
		if existing.name.IsEmpty() && strings.HasSuffix(column.typeName, "serial") || existing.identity == nil && column.identity != nil {
			labels = append(labels, "seq")
		}
		if isNotNull(desired, column) && !isNotNull(current, existing) {
			labels = append(labels, "not_null")
		}
	}
	for _, index := range desired.indexes {
		if !index.name.IsEmpty() && !index.primary || slices.ContainsFunc(current.indexes, func(existing Index) bool {
			return index.primary && existing.primary || r.areSameIndexes(desired.columns, existing, index)
		}) {
			continue
		}
		switch {
		case index.primary:
			labels = append(labels, "pkey")
		case index.unique: // a constraint or an index
			labels = append(labels, "key", "idx")
		default:
			labels = append(labels, "idx")
		}
	}
	for _, check := range tableChecks(desired) {
		if check.constraintName.IsEmpty() && !slices.ContainsFunc(tableChecks(current), func(existing *CheckDefinition) bool { return r.areSameCheckDefinition(existing, check) }) {
			labels = append(labels, "check")
		}
	}
	for _, key := range desired.foreignKeys {
		if key.constraintName.IsEmpty() && !slices.ContainsFunc(current.foreignKeys, func(existing ForeignKey) bool { return r.areSameForeignKeys(existing, key) }) {
			labels = append(labels, "fkey")
		}
	}
	for _, exclusion := range desired.exclusions {
		if exclusion.constraintName.IsEmpty() && r.findExclusionByDefinition(current.exclusions, exclusion) == nil {
			labels = append(labels, "excl")
		}
	}
	return labels
}

// isNotNull reports whether a column is NOT NULL, also without saying so
func isNotNull(table *Table, column *Column) bool {
	primaryKey := table.PrimaryKey()
	return column.notNull != nil && *column.notNull || column.identity != nil || column.keyOption == ColumnKeyPrimary ||
		strings.HasSuffix(column.typeName, "serial") ||
		primaryKey != nil && slices.ContainsFunc(primaryKey.columns, func(part IndexColumn) bool {
			return strings.EqualFold(part.ColumnName(), column.name.Name)
		})
}

func tableChecks(table *Table) []*CheckDefinition {
	var checks []*CheckDefinition
	for _, column := range getSortedColumns(table.columns) {
		if column.check != nil {
			checks = append(checks, column.check)
		}
	}
	for i := range table.checks {
		checks = append(checks, &table.checks[i])
	}
	return checks
}

// keptIndexName returns the name that keepName has given to an index without one
func (g *Generator) keptIndexName(tableName QualifiedName, index Index) Ident {
	table := g.findTableByName(g.desiredTables, tableName)
	if table == nil || !index.name.IsEmpty() || len(g.droppedForEnums) == 0 {
		return index.name
	}
	for _, desired := range table.indexes {
		// Another index can have the same definition, but only copies of one share its columns
		// (UNIQUE USING INDEX has none)
		if len(desired.columns) > 0 && len(index.columns) > 0 && &desired.columns[0] == &index.columns[0] {
			return desired.name
		}
	}
	return index.name
}

// The transaction of an enum type has to stay whole. Otherwise a failure leaves the indexes and
// checks dropped, and the tables without statistics.
const concurrentIndexObstacle = "This run creates an index concurrently, which ends the transaction. Run again after it."

// recreatesIndexForEnum reports whether this run has dropped a desired index to create an enum type
// again. It creates the index in the same transaction, as the next run would take one that
// CREATE INDEX CONCURRENTLY leaves invalid for the desired one.
func (g *Generator) recreatesIndexForEnum(table QualifiedName, index Index) bool {
	return slices.ContainsFunc(g.droppedForEnums, func(dependent enumDependent) bool {
		return dependent.kind == enumDependentIndex && g.qualifiedNamesEqual(dependent.table.name, table) &&
			(g.identsEqual(index.name, dependent.name) || g.identsEqual(index.renamedFrom, dependent.name))
	})
}

// desiredObstacle returns why a table cannot be brought to its desired definition again, or ""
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
	const lost = " depends on the type with an expression that sqldef may not be able to create again unchanged."

	for _, column := range getSortedColumns(table.columns) {
		if column.check != nil && unwritable(column.check.definition) {
			return "A CHECK constraint of " + table.name.RawString() + lost
		}
		if column.defaultDef == nil {
			continue
		}
		if hasType(column) {
			switch value := plainDefault(column).expression.(type) {
			case *parser.SQLVal:
				if value.Type != parser.StrVal && value.Type != parser.ValArg || value.DroppedCast != nil && value.DroppedCast.Dropped != nil {
					return "A default of " + table.name.RawString() + lost
				}
				continue
			case *parser.NullVal:
				continue
			}
		}
		if hasType(column) && !r.writable(table, column.defaultDef.expression) || unwritable(column.defaultDef.expression) {
			return "A default of " + table.name.RawString() + lost
		}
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
		switch expr.Expr.(type) {
		case *parser.AndExpr, *parser.OrExpr:
			return false // without the parentheses, which pgquery does not keep
		}
		return all(expr.Expr)
	case *parser.AndExpr:
		if slices.ContainsFunc([]parser.Expr{expr.Left, expr.Right}, func(operand parser.Expr) bool { _, isOr := operand.(*parser.OrExpr); return isOr }) {
			return false
		}
		return all(expr.Left, expr.Right)
	case *parser.OrExpr:
		return all(expr.Left, expr.Right)
	case *parser.IsExpr:
		return !isBoolOperation(expr.Expr) && all(expr.Expr)
	case *parser.ColName:
		return r.findColumnByName(table.columns, expr.Name) != nil &&
			!parser.IsPostgresValueKeyword(expr.Name.Name) &&
			!(r.legacyIgnoreQuotes && parser.PostgresTypeNameNeedsQuotes(expr.Name.Name))
	case *parser.CastExpr:
		if expr.Type.Dropped != nil {
			return false
		}
		if expr.Type.Type == "text" {
			return all(expr.Expr)
		}
		// A row may have a text that is no value of the new type. The cast is written without the
		// quotes of the type.
		_, isLiteral := unwrapParenExpr(expr.Expr).(*parser.SQLVal)
		if !r.castsToDesired(expr.Type) || !isLiteral || !all(expr.Expr) {
			return false
		}
		r.writtenNames = append(r.writtenNames, expr.Type.Type)
		name := r.current.name
		return !parser.IsPostgresColumnNameKeyword(name.Name.Name) &&
			!parser.PostgresTypeNameNeedsQuotes(name.Name.Name) && !parser.PostgresTypeNameNeedsQuotes(name.Schema.Name)
	case *parser.SQLVal:
		return expr.DroppedCast == nil
	case *parser.ComparisonExpr:
		if expr.All || expr.Any || expr.Escape != nil || isBoolOperation(expr.Left) || isBoolOperation(expr.Right) {
			return false
		}
		switch expr.Operator {
		case parser.LessThanStr, parser.GreaterThanStr, parser.LessEqualStr, parser.GreaterEqualStr:
			// Rows that satisfy a check, or are unique, may no longer be so in the new order
			if r.reordered && (r.isOfType(table, expr.Left) || r.isOfType(table, expr.Right)) {
				return false
			}
			fallthrough
		case parser.EqualStr, parser.NotEqualStr:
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

// isBoolOperation reports whether an operand of a comparison or of IS needs parentheses, which
// pgquery does not keep
func isBoolOperation(expr parser.Expr) bool {
	switch expr.(type) {
	case *parser.AndExpr, *parser.OrExpr, *parser.NotExpr, *parser.ComparisonExpr, *parser.IsExpr:
		return true
	}
	return false
}

// isOfType reports whether an operand of a desired expression has the type
func (r *enumRecreation) isOfType(table *Table, expr parser.Expr) bool {
	switch expr := unwrapParenExpr(expr).(type) {
	case *parser.ColName:
		column := r.findColumnByName(table.columns, expr.Name)
		return column != nil && r.columnHasType(column, r.desired)
	case *parser.CastExpr:
		return r.castsToDesired(expr.Type)
	case *parser.SQLVal:
		return expr.DroppedCast != nil && r.castsToDesired(expr.DroppedCast)
	}
	return false
}

// withoutImpliedCast returns a literal without its cast to the type of what it is compared with
func (r *enumRecreation) withoutImpliedCast(table *Table, expr, other parser.Expr) parser.Expr {
	literal, ok := unwrapParenExpr(expr).(*parser.SQLVal)
	if !ok || literal.DroppedCast == nil || literal.DroppedCast.Dropped != nil {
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
		implied = isText && other.Type.Type == "text"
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
	if cast, ok := unwrapParenExpr(column.defaultDef.expression).(*parser.CastExpr); ok && cast.Type.Dropped == nil {
		if literal, ok := cast.Expr.(*parser.SQLVal); ok && literal.Type == parser.StrVal {
			plain := *column.defaultDef
			plain.expression = literal
			return &plain
		}
	}
	return column.defaultDef
}

func (r *enumRecreation) run() []statement {
	r.recreatedEnums = append(r.recreatedEnums, r.current.name)
	for _, dependent := range r.dependents {
		r.keepName(dependent)
	}
	ddls := append(r.dropDependents(), r.replaceType()...)
	r.forgetComment("OBJECT_TYPE", r.current.name, Ident{})
	for _, table := range r.currentTables {
		if len(r.columns[table]) > 0 && !slices.Contains(r.rewrittenTables, table) {
			r.rewrittenTables = append(r.rewrittenTables, table)
		}
		for _, column := range r.columns[table] {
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
	ddls = append(ddls, r.restoreAccess()...)
	for _, table := range r.currentTables {
		// In one statement, as an index or a check may compare the columns
		var actions []alterTableAction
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
			actions = append(actions, alterColumnTypeAction{
				column: typed,
				using:  r.escapeColumnName(column) + text + "::" + r.generateDataType(typed),
			})
		}
		if len(actions) > 0 {
			ddls = append(ddls, r.alterTable(table.name, actions...))
		}
	}
	return append(ddls, dropObjectStatement{d: r.dialect, kind: "TYPE", name: r.oldName})
}

// restoreAccess gives the new type the owner and the privileges of the old one
func (r *enumRecreation) restoreAccess() []statement {
	var ddls []statement
	name := r.escapeQualifiedName(r.current.name)
	if r.access.Owner != "" {
		ddls = append(ddls, inputStatement{statement: fmt.Sprintf("ALTER TYPE %s OWNER TO %s", name, r.escapeGrantee(r.access.Owner))})
	}
	for _, grantee := range r.access.Revoked {
		ddls = append(ddls, inputStatement{statement: fmt.Sprintf("REVOKE ALL ON TYPE %s FROM %s", name, r.escapeGrantee(grantee))})
	}
	for _, grant := range r.access.Granted {
		ddl := fmt.Sprintf("GRANT USAGE ON TYPE %s TO %s", name, r.escapeGrantee(grant.Grantee))
		if grant.WithGrantOption {
			ddl += " WITH GRANT OPTION"
		}
		ddls = append(ddls, inputStatement{statement: ddl})
	}
	return ddls
}

// findDependents finds the checks, defaults and indexes that would keep the columns from changing
// their type or the type from being dropped
func (r *enumRecreation) findDependents() []enumDependent {
	var dependents []enumDependent
	for _, table := range r.currentTables {
		for _, column := range getSortedColumns(table.columns) {
			if column.check != nil && r.concerns(table.name, column.check.definition) {
				dependents = append(dependents, enumDependent{table: table, kind: enumDependentCheck, name: column.check.constraintName})
			}
			if column.defaultDef != nil && r.concerns(table.name, column.defaultDef.expression) {
				dependents = append(dependents, enumDependent{table: table, kind: enumDependentDefault, name: column.name})
			}
		}
		for _, check := range table.checks {
			if r.concerns(table.name, check.definition) {
				dependents = append(dependents, enumDependent{table: table, kind: enumDependentCheck, name: check.constraintName})
			}
		}
		// The database does not order the indexes
		indexes := slices.SortedFunc(slices.Values(table.indexes), func(a, b Index) int { return strings.Compare(a.name.Name, b.name.Name) })
		for _, index := range indexes {
			if r.concernsIndex(table.name, index) {
				dependents = append(dependents, enumDependent{table: table, kind: enumDependentIndex, name: index.name, constraint: index.constraint})
			}
		}
	}
	return dependents
}

// dropDependents drops the dependents and removes them from the current schema
func (r *enumRecreation) dropDependents() []statement {
	var ddls []statement
	for _, dependent := range r.dependents {
		table := dependent.table
		hasName := func(name Ident) bool { return name == dependent.name }
		switch dependent.kind {
		case enumDependentDefault:
			ddls = append(ddls, r.alterTable(table.name, alterColumnDefaultAction{column: dependent.name}))
			r.findColumnByName(table.columns, dependent.name).defaultDef = nil
		case enumDependentCheck:
			ddls = append(ddls, r.alterTable(table.name, dropConstraintAction{name: dependent.name}))
			r.forgetComment("OBJECT_CONSTRAINT", table.name, dependent.name)
			for _, column := range table.columns {
				if column.check != nil && hasName(column.check.constraintName) {
					column.check = nil
				}
			}
			table.checks = slices.DeleteFunc(table.checks, func(check CheckDefinition) bool { return hasName(check.constraintName) })
		case enumDependentIndex:
			ddls = append(ddls, r.generateDropIndex(table.name, dependent.name, dependent.constraint))
			r.forgetComment("OBJECT_INDEX", QualifiedName{Schema: table.name.Schema, Name: dependent.name}, Ident{})
			table.indexes = slices.DeleteFunc(table.indexes, func(index Index) bool { return hasName(index.name) })
		}
	}
	r.droppedForEnums = append(r.droppedForEnums, r.dependents...)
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
