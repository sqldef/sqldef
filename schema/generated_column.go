package schema

import (
	"cmp"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/database"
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

	if g.readsReplacedColumn(currentTable, desiredTable, current) {
		return generatedColumnRecreate
	}
	if g.haveSameGenerationExpression(currentTable, desiredTable, current, desired) {
		// A change of the type alone would cast the stored values instead of generating them again
		if desired.generated.generatedType == GeneratedTypeStored && !g.haveSameColumnType(current, desired) {
			return generatedColumnRecreate
		}
		return generatedColumnUnchanged
	}
	// The new type may not take the values of the old expression, nor the old type those of the new one
	if !g.config.PostgresSetExpression || !g.haveSameColumnType(current, desired) {
		return generatedColumnRecreate
	}
	// PostgreSQL has no SET EXPRESSION for a virtual column of a table with a CHECK
	if desired.generated.generatedType == GeneratedTypeVirtual && (hasCheck(currentTable) || hasCheck(desiredTable)) {
		return generatedColumnRecreate
	}
	return generatedColumnSetExpression
}

// haveSameGenerationExpression has PostgreSQL compare the expressions, as it writes one back with casts,
// operators and constants of its own. Offline, only the forms that the parser knows compare equal.
func (g *Generator) haveSameGenerationExpression(currentTable, desiredTable *Table, current, desired *Column) bool {
	if same, ok := g.sameGenerationExpressions[desired.generated]; ok {
		return same
	}
	currentExpr := g.withRenamedColumns(current.generated.exprAST, currentTable, desiredTable)
	desiredExpr := withoutColumnQualifiers(desired.generated.exprAST)
	desiredText := g.formatGenerationExpression(desiredExpr)
	same := g.formatGenerationExpression(currentExpr) == desiredText
	if source := desired.generated.source; source != "" {
		// The parser may have misread it
		desiredText = parser.WithoutColumnQualifiers(source, parser.ParserModePostgres, func(names []Ident) bool {
			table := QualifiedName{Schema: desiredTable.name.Schema, Name: names[len(names)-1]}
			if len(names) == 2 {
				table.Schema = names[0]
			}
			return len(names) <= 2 && g.qualifiedNamesEqual(table, desiredTable.name)
		})
		same = same && source == current.generated.source
	}
	if !same && g.config.PostgresIsSameGenerationExpression != nil {
		renames := map[string]string{}
		for _, column := range desiredTable.columns {
			if renamed := g.renamedColumn(currentTable, column); renamed != nil {
				renames[renamed.name.Name] = g.storedName(column.name)
			}
		}
		var err error
		same, err = g.config.PostgresIsSameGenerationExpression(currentTable.name, current.name.Name, desiredText, renames)
		if err == nil {
			g.sameGenerationExpressions[desired.generated] = same
			return same
		}
		slog.Warn("PostgreSQL can't compare the expressions of a generated column in a temporary table, so psqldef compares them itself and may take the same one for another",
			"table", currentTable.name.RawString(), "column", current.name.Name, "error", err)
	}
	if !same {
		currentExpr, desiredExpr = g.typed(current.generated.exprAST, desired.generated.exprAST)
		same = g.areSameCheckExprs(g.withRenamedColumns(currentExpr, currentTable, desiredTable), withoutColumnQualifiers(desiredExpr))
	}
	g.sameGenerationExpressions[desired.generated] = same
	return same
}

// readsGenerationExpression reports whether the expression of a column in the database means the same
// after parsing and formatting it, as the parsers misread some instead of refusing them
func (g *Generator) readsGenerationExpression(table *Table, column *Column) bool {
	if g.config.PostgresIsSameGenerationExpression == nil {
		return true
	}
	same, err := g.config.PostgresIsSameGenerationExpression(table.name, column.name.Name, g.formatGenerationExpression(column.generated.exprAST), nil)
	return same || err != nil
}

// withoutColumnQualifiers returns an expression without the names of the table before its columns,
// which PostgreSQL leaves out where an expression reads one table
func withoutColumnQualifiers(expr parser.Expr) parser.Expr {
	if name, ok := expr.(*parser.ColName); ok {
		return &parser.ColName{Name: name.Name}
	}
	return mapChildExprs(expr, withoutColumnQualifiers)
}

func hasCheck(table *Table) bool {
	if len(table.checks) > 0 {
		return true
	}
	for _, column := range table.columns {
		if column.check != nil {
			return true
		}
	}
	return false
}

// haveSameColumnType compares the types of two columns, taking a serial for the integer it is
func (g *Generator) haveSameColumnType(current, desired *Column) bool {
	integer := func(column Column) Column {
		if isPostgresSerialType(column.typeName) {
			column.typeName = getSerialUnderlyingType(column.typeName)
			column.typeIdent = parser.NewIdent(column.typeName, false)
		}
		return column
	}
	a, b := integer(*current), integer(*desired)
	return g.haveSameDataType(a, b) && g.haveSameColumnCollation(a, b)
}

// readByUnreadable returns the columns that a current generated column reads whose expression psqldef can't
// read, and whether it is one
func (g *Generator) readByUnreadable(table *Table, column *Column) ([]string, bool) {
	names, ok := g.config.PostgresUnreadableGeneratedColumns[table.name.Schema.Name+"."+table.name.Name.Name+"."+column.name.Name]
	return names, ok
}

// generatedColumnReads reports whether a current column is a generated one that reads another column
func (g *Generator) generatedColumnReads(table *Table, column *Column, name Ident) bool {
	if column.generated != nil {
		return g.exprReadsColumn(column.generated.exprAST, name)
	}
	names, _ := g.readByUnreadable(table, column)
	return slices.Contains(names, name.Name)
}

// readsReplacedColumn reports whether a current generated column reads a column that changes its type
// or becomes a generated one, which PostgreSQL refuses while the generated column exists
func (g *Generator) readsReplacedColumn(currentTable, desiredTable *Table, generated *Column) bool {
	for _, desired := range desiredTable.columns {
		current := g.currentColumn(currentTable, desired)
		if current == nil || current.generated != nil || g.heldBackColumns[desired] != nil || !g.generatedColumnReads(currentTable, generated, current.name) {
			continue
		}
		if desired.generated != nil || !g.haveSameColumnType(current, desired) {
			return true
		}
	}
	return false
}

// readsOtherAddedGeneratedColumn reports whether the CHECK of a column to add reads another column that
// is generated and does not exist or gets its new expression yet
func (g *Generator) readsOtherAddedGeneratedColumn(check parser.Expr, currentTable, desiredTable *Table, column Ident) bool {
	for _, other := range desiredTable.columns {
		if other.generated == nil || g.identsEqual(other.name, column) || !g.exprReadsColumn(check, other.name) {
			continue
		}
		current := g.currentColumn(currentTable, other)
		if current == nil || g.heldBackColumns[other] == nil && g.postgresGeneratedColumnChange(currentTable, desiredTable, current, other) == generatedColumnSetExpression {
			return true
		}
	}
	return false
}

// sortColumnsGeneratedLast moves the generated columns after the others, which they may read, and
// keeps the order otherwise
func sortColumnsGeneratedLast(columns []*Column) {
	slices.SortStableFunc(columns, func(a, b *Column) int { return cmp.Compare(generatedRank(a), generatedRank(b)) })
}

func generatedRank(column *Column) int {
	if column.generated != nil {
		return 1
	}
	return 0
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
// recreated and the expressions of those that become regular columns. They come before all other
// changes, since PostgreSQL refuses to change the type of a column that a generated column reads, and
// since they may drop constraints and policies of any table. The current schema is left as the
// statements leave it, so that the comparison with the desired one adds the dropped columns back,
// along with what was dropped with them.
func (g *Generator) releasePostgresGeneratedColumns(desiredDDLs []DDL) ([]statement, error) {
	var ddls []statement
	for _, ddl := range desiredDDLs {
		create, ok := ddl.(*CreateTable)
		if !ok {
			continue
		}
		current := g.findTableByName(g.currentTables, create.table.name)
		if current == nil && !create.table.renamedFrom.IsEmpty() {
			current = g.findTableByName(g.currentTables, g.normalizeOldObjectName(create.table.renamedFrom, create.table.name))
		}
		if current == nil || !hasGeneratedColumn(current) && !hasGeneratedColumn(&create.table) && len(g.config.PostgresUnreadableGeneratedColumns) == 0 {
			continue
		}
		createsIndexOnOnly := slices.ContainsFunc(desiredDDLs, func(ddl DDL) bool {
			index, ok := ddl.(*CreateIndex)
			return ok && g.qualifiedNamesEqual(index.tableName, create.table.name) && isIndexOnOnly(index.statement)
		})
		tableDDLs, err := g.releaseGeneratedColumnsOf(current, &create.table, desiredDDLs, createsIndexOnOnly)
		if err != nil {
			return nil, err
		}
		ddls = append(ddls, tableDDLs...)
	}
	return ddls, nil
}

// resolveColumnNames gives the columns in the expressions of the desired tables the case they have in the
// database, as the schema may have them in another one where quotes are ignored
func (g *Generator) resolveColumnNames(desiredDDLs []DDL, currentTables []*Table) {
	var desiredTables []*Table
	for _, ddl := range desiredDDLs {
		if create, ok := ddl.(*CreateTable); ok {
			desiredTables = append(desiredTables, &create.table)
		}
	}
	resolverOf := func(table QualifiedName) *columnNameResolver {
		desired := g.findTableByName(desiredTables, table)
		if desired == nil {
			return nil
		}
		current := g.findTableByName(currentTables, desired.name)
		if current == nil && !desired.renamedFrom.IsEmpty() {
			current = g.findTableByName(currentTables, g.normalizeOldObjectName(desired.renamedFrom, desired.name))
		}
		if current == nil {
			// It is created by the statement in the schema
			return nil
		}
		return &columnNameResolver{g: g, current: current, desired: desired}
	}
	for _, ddl := range desiredDDLs {
		switch ddl := ddl.(type) {
		case *CreateTable:
			if r := resolverOf(ddl.table.name); r != nil {
				r.resolveTable(&ddl.table)
			}
		case *CreateIndex:
			if r := resolverOf(ddl.tableName); r != nil {
				r.resolveIndex(&ddl.index)
			}
		case *AddIndex:
			if r := resolverOf(ddl.tableName); r != nil {
				r.resolveIndex(&ddl.index)
			}
		case *AddExclusion:
			if r := resolverOf(ddl.tableName); r != nil {
				r.resolveExclusion(&ddl.exclusion)
			}
		case *Trigger:
			if r := resolverOf(ddl.tableName); r != nil {
				ddl.when = r.resolve(ddl.when)
			}
		}
	}
}

type columnNameResolver struct {
	g                *Generator
	current, desired *Table
}

// storedName returns the name that PostgreSQL gives a column that psqldef creates or renames with a name
func (g *Generator) storedName(name Ident) string {
	if name.Quoted || g.legacyIgnoreQuotes {
		return name.Name
	}
	return parser.FoldASCII(name.Name)
}

// actualName returns the name of a column that PostgreSQL would not find, or an empty string
func (r *columnNameResolver) actualName(name Ident) string {
	folded := name.Name
	if !name.Quoted {
		folded = parser.FoldASCII(name.Name)
	}
	for _, column := range r.current.columns {
		if column.name.Name == folded {
			return ""
		}
	}
	read := r.g.findColumnByName(r.desired.columns, name)
	if read == nil {
		return ""
	}
	actual := r.g.storedName(read.name)
	if was := r.g.findColumnByName(r.current.columns, read.name); was != nil {
		actual = was.name.Name
	}
	if folded == actual {
		return ""
	}
	return actual
}

func (r *columnNameResolver) resolve(expr parser.Expr) parser.Expr {
	switch name := expr.(type) {
	case nil:
		return nil
	case *parser.ColName:
		if actual := r.actualName(name.Name); actual != "" {
			return &parser.ColName{Name: parser.NewIdent(actual, true), Qualifier: name.Qualifier}
		}
		return expr
	case *parser.NewQualifierColName:
		if actual := r.actualName(name.Name); actual != "" {
			return &parser.NewQualifierColName{Name: parser.NewIdent(actual, true)}
		}
		return expr
	}
	return mapChildExprs(expr, r.resolve)
}

func (r *columnNameResolver) resolveTable(table *Table) {
	for _, column := range table.columns {
		if column.check != nil {
			column.check.definition = r.resolve(column.check.definition)
		}
		if column.generated != nil {
			written := r.g.formatGenerationExpression(column.generated.exprAST)
			column.generated.exprAST = r.resolve(column.generated.exprAST)
			column.generated.source = r.resolveSource(column.generated, written)
		}
	}
	for i := range table.checks {
		table.checks[i].definition = r.resolve(table.checks[i].definition)
	}
	for i := range table.indexes {
		r.resolveIndex(&table.indexes[i])
	}
	for i := range table.exclusions {
		r.resolveExclusion(&table.exclusions[i])
	}
}

func (r *columnNameResolver) resolveIndex(index *Index) {
	for i, column := range index.columns {
		if _, ok := column.columnExpr.(*parser.ColName); !ok {
			index.columns[i].columnExpr = r.resolve(column.columnExpr)
		}
	}
	index.where = r.resolve(index.where)
}

func (r *columnNameResolver) resolveExclusion(exclusion *Exclusion) {
	for i := range exclusion.exclusions {
		exclusion.exclusions[i].expression = r.resolve(exclusion.exclusions[i].expression)
	}
	exclusion.where = r.resolve(exclusion.where)
}

// resolveSource returns the source of a generation expression with the names of the resolved one, or an
// empty string if it does not read as that one, for it to be written from the AST. written is the expression before it was
// resolved.
func (r *columnNameResolver) resolveSource(generated *Generated, written string) string {
	source := parser.ReplaceIdentifiers(generated.source, parser.ParserModePostgres, func(name Ident) string {
		if actual := r.actualName(name); actual != "" {
			return parser.QuotePostgresIdent(actual)
		}
		return ""
	})
	resolved := r.g.formatGenerationExpression(generated.exprAST)
	if source == generated.source && resolved == written {
		return source
	}
	stmt, err := parser.ParseDDL("CREATE TABLE t (c text GENERATED ALWAYS AS ("+source+"\n) STORED)", parser.ParserModePostgres)
	if err != nil {
		return ""
	}
	expr := stmt.(*parser.DDL).TableSpec.Columns[0].Type.Generated.Expr
	if r.g.formatGenerationExpression(expr) != resolved {
		return ""
	}
	return source
}

// hasViewOptions reports whether a statement creates a view WITH options
func hasViewOptions(statement string) bool {
	tokenizer := parser.NewTokenizer(statement, parser.ParserModePostgres)
	for {
		switch token, _ := tokenizer.Scan(); token {
		case parser.WITH:
			return true
		case 0, parser.AS:
			return false
		}
	}
}

// isIndexOnOnly reports whether a statement creates an index ON ONLY a partitioned table
func isIndexOnOnly(statement string) bool {
	tokenizer := parser.NewTokenizer(statement, parser.ParserModePostgres)
	for {
		switch token, _ := tokenizer.Scan(); token {
		case parser.ONLY:
			return true
		case 0, '(':
			return false
		}
	}
}

// readsAddedEnumValue returns the constant of a generation expression that the schema adds to an enum
func (g *Generator) readsAddedEnumValue(column *Column, desiredDDLs []DDL) string {
	if column.generated == nil {
		return ""
	}
	added := map[string]bool{}
	for _, ddl := range desiredDDLs {
		if desired, ok := ddl.(*Type); ok {
			if current := g.findType(g.currentTypes, desired); current != nil {
				for _, value := range desired.enumValues {
					if value.renamedFrom.IsEmpty() && !containsEnumValue(current.enumValues, value.value) {
						added[value.value] = true
					}
				}
			}
		}
	}
	read := ""
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		if val, ok := v.Interface().(*parser.SQLVal); ok && added[string(val.Val)] {
			read = string(val.Val)
		}
		visitChildren(v, visit)
	}
	if len(added) > 0 {
		visit(reflect.ValueOf(column.generated.exprAST))
	}
	return read
}

func (g *Generator) releaseGeneratedColumnsOf(current, desired *Table, desiredDDLs []DDL, createsIndexOnOnly bool) ([]statement, error) {
	type release struct {
		change generatedColumnChange
		// desired is nil for a column to be removed
		current, desired *Column
	}
	var releases []release
	// left are the current columns that stay as they are although the schema has them otherwise
	var left []*Column
	plan := func() error {
		releases, left = nil, nil
		desiredCurrents := map[*Column]bool{}
		for _, desiredColumn := range getSortedColumns(desired.columns) {
			if currentColumn := g.currentColumn(current, desiredColumn); currentColumn != nil {
				desiredCurrents[currentColumn] = true
				if g.heldBackColumns[desiredColumn] != nil {
					left = append(left, currentColumn)
					continue
				}
				if _, isUnreadable := g.readByUnreadable(current, currentColumn); isUnreadable {
					left = append(left, currentColumn)
					g.heldBackColumns[desiredColumn] = currentColumn
					continue
				}
				change := g.postgresGeneratedColumnChange(current, desired, currentColumn, desiredColumn)
				if change != generatedColumnUnchanged && currentColumn.generated != nil && desiredColumn.generated != nil && !g.readsGenerationExpression(current, currentColumn) {
					slog.Warn("psqldef can't read the expression of a generated column, so it leaves the column as it is",
						"table", current.name.RawString(), "column", currentColumn.name.Name)
					left = append(left, currentColumn)
					g.heldBackColumns[desiredColumn] = currentColumn
					continue
				}
				if change != generatedColumnUnchanged && g.config.PostgresGeneratedColumnLimits != nil {
					limits, err := g.config.PostgresGeneratedColumnLimits(current.name, currentColumn.name.Name)
					if err != nil {
						return err
					}
					g.partitionNames[normalizeNameKey(current.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)] = limits.Partitions
					if change == generatedColumnSetExpression && (limits.KeyReaders || limits.NoVirtualSetExpression && desiredColumn.generated.generatedType == GeneratedTypeVirtual) {
						change = generatedColumnRecreate
					}
					isUnmanaged := func(name QualifiedName) bool { return !g.managesRelation(name) }
					hasOtherReaders := limits.OtherReaders || slices.ContainsFunc(limits.Readers, isUnmanaged)
					writesValues := change != generatedColumnDropExpression && desiredColumn.generated != nil && desiredColumn.generated.generatedType == GeneratedTypeStored
					reason := ""
					if value := g.readsAddedEnumValue(desiredColumn, desiredDDLs); value != "" && !(currentColumn.generated != nil && g.haveSameGenerationExpression(current, desired, currentColumn, desiredColumn)) {
						reason = "PostgreSQL can't use the value '" + value + "' in the transaction that adds it to an enum. Run psqldef again to change the column"
					} else if change == generatedColumnDropExpression && limits.NoDropExpression {
						reason = "this version of PostgreSQL can't make it a regular column, or would drop it along with a function that its expression reads"
					} else if limits.InRowType && writesValues {
						reason = "a table has a column of the row type of its table"
					} else if limits.PartitionExpressions && desiredColumn.generated != nil {
						reason = "a partition has an expression of its own for it"
					} else if change == generatedColumnRecreate && (hasOtherReaders || slices.ContainsFunc(limits.Referencing, isUnmanaged)) {
						reason = "something that psqldef doesn't create again reads it"
					} else if limits.UnwritableConstraint && (change == generatedColumnRecreate || change == generatedColumnSetExpression && g.isLinkedByForeignKey(current, currentColumn.name)) {
						reason = "a constraint on it has a clause, a name or a comment that psqldef can't write"
					} else if change == generatedColumnRecreate && g.isReadInOtherCase(current, desired, desiredColumn, desiredDDLs) {
						reason = "the schema has a statement to create again that reads a column in another case without quotes"
					} else if change == generatedColumnRecreate && limits.OwnsSequence {
						reason = "a sequence is owned by it, which would be dropped along with it"
					} else if change == generatedColumnRecreate && (limits.PartitionDependents || limits.PartitionIndexes && createsIndexOnOnly) {
						reason = "a partition has an index, a constraint or a setting for it that would be lost"
					} else if change == generatedColumnRecreate && currentColumn.name.Name != g.storedName(desiredColumn.name) && g.identsEqual(currentColumn.name, desiredColumn.name) {
						reason = "the schema has its name in another case, which would rename it"
					}
					if reason != "" {
						if currentColumn.generated != nil && desiredColumn.generated != nil && currentColumn.generated.generatedType == desiredColumn.generated.generatedType &&
							g.haveSameGenerationExpression(current, desired, currentColumn, desiredColumn) &&
							(g.haveSameColumnType(currentColumn, desiredColumn) || !hasOtherReaders && !limits.InRowType && !currentColumn.array && !desiredColumn.array && isWiderInteger(desiredColumn.typeName, currentColumn.typeName)) {
							// ALTER COLUMN TYPE casts the stored values in place, which are the same as generated again
							left = append(left, currentColumn)
							continue
						}
						slog.Warn("psqldef leaves a generated column as it is, as "+reason,
							"table", current.name.RawString(), "column", currentColumn.name.Name)
						left = append(left, currentColumn)
						g.heldBackColumns[desiredColumn] = currentColumn
						continue
					}
					// PostgreSQL changes the column of both tables at once, while the schema has two of them
					if slices.ContainsFunc(limits.Relatives, func(relative QualifiedName) bool {
						return change == generatedColumnRecreate || g.findTableByName(g.currentTables, relative) != nil
					}) {
						slog.Warn("psqldef leaves a generated column as it is, as another table inherits it or has it inherited",
							"table", current.name.RawString(), "column", currentColumn.name.Name)
						left = append(left, currentColumn)
						g.heldBackColumns[desiredColumn] = currentColumn
						continue
					}
				}
				releases = append(releases, release{change, currentColumn, desiredColumn})
			}
		}
		if g.config.EnableDrop {
			for _, column := range getSortedColumns(current.columns) {
				// A column left as it is stays, and PostgreSQL refuses the change of the column it reads
				if !desiredCurrents[column] && g.readsReplacedColumn(current, desired, column) {
					releases = append(releases, release{change: generatedColumnRecreate, current: column})
				}
			}
		}
		return nil
	}
	// A column that is left keeps those it reads, which other generated columns need not be recreated for then
	for planned := false; !planned; {
		if err := plan(); err != nil {
			return nil, err
		}
		planned = !g.leaveColumnsReadBy(left, current, desired)
	}
	// A regular column to be recreated goes after the generated ones, which may read it
	slices.SortStableFunc(releases, func(a, b release) int {
		return cmp.Compare(generatedRank(b.current), generatedRank(a.current))
	})

	var ddls []statement
	for _, r := range releases {
		switch r.change {
		case generatedColumnSetExpression:
			// The constraints may be declared outside of the CREATE TABLE
			ddls = append(ddls, g.releaseConstraintsForSetExpression(current, g.desiredTableOf(current), r.current.name)...)
		case generatedColumnDropExpression:
			drop := g.alterTable(current.name, dropExpressionAction{column: r.current.name})
			ddls = append(ddls, drop)
			if heldBack(g.config, drop) {
				left = append(left, r.current)
				g.heldBackColumns[r.desired] = r.current
				continue
			}
			regular := *r.current
			regular.generated = nil
			current.columns[r.current.name.Name] = &regular
		case generatedColumnRecreate:
			if r.desired != nil {
				*r.desired = g.withKeptCollation(*r.current, *r.desired)
			}
			drop := g.alterTable(current.name, dropColumnAction{column: r.current.name})
			if heldBack(g.config, drop) {
				// A CHECK is compared on its own
				added := *r.desired
				added.check = nil
				add, err := g.addColumn(added, true, columnPosition{})
				if err != nil {
					return nil, err
				}
				ddls = append(ddls, skippedStatements([]statement{drop, g.alterTable(current.name, add)})...)
				left = append(left, r.current)
				g.heldBackColumns[r.desired] = r.current
				continue
			}
			if r.desired != nil {
				if err := g.releaseUnreadDependents(current, desired, r.current, r.desired); err != nil {
					return nil, err
				}
			}
			ddls = append(ddls, g.releaseColumnDependents(current, r.current.name)...)
			ddls = g.appendColumnChange(ddls, current.name, r.current.name, drop)
			g.forgetColumn(current, r.current)
		}
	}
	g.leaveColumnsReadBy(left, current, desired)
	return ddls, nil
}

// leaveColumnsReadBy leaves the columns that the generated ones left as they are read, as PostgreSQL
// refuses to change their types and to drop them. It reports whether there are more of them.
func (g *Generator) leaveColumnsReadBy(left []*Column, currentTable, desiredTable *Table) bool {
	more := false
	isRead := func(column *Column) bool {
		return slices.ContainsFunc(left, func(other *Column) bool {
			return g.generatedColumnReads(currentTable, other, column.name)
		})
	}
	desiredCurrents := map[*Column]bool{}
	for _, desired := range getSortedColumns(desiredTable.columns) {
		current := g.currentColumn(currentTable, desired)
		if current == nil {
			continue
		}
		desiredCurrents[current] = true
		if current.generated == nil && g.heldBackColumns[desired] == nil && (desired.generated != nil || !g.haveSameColumnType(current, desired)) && isRead(current) {
			slog.Warn("psqldef leaves a column as it is, as a generated column that it leaves reads it",
				"table", currentTable.name.RawString(), "column", current.name.Name)
			g.heldBackColumns[desired] = current
			more = true
		}
	}
	for _, column := range getSortedColumns(currentTable.columns) {
		if g.config.EnableDrop && !desiredCurrents[column] && !g.keptColumns[column] && isRead(column) {
			slog.Warn("psqldef does not drop a column, as a generated column that it leaves reads it",
				"table", currentTable.name.RawString(), "column", column.name.Name)
			g.keptColumns[column] = true
		}
	}
	return more
}

// releaseUnreadDependents keeps the statements that bring back what PostgreSQL drops with a column and
// the current schema does not have
func (g *Generator) releaseUnreadDependents(currentTable, desiredTable *Table, current, desired *Column) error {
	if g.config.PostgresColumnDependents == nil {
		return nil
	}
	dependents, err := g.config.PostgresColumnDependents(currentTable.name, current.name.Name)
	if err != nil {
		return err
	}
	renamed := !g.qualifiedNamesEqual(currentTable.name, desiredTable.name) || !g.identsEqual(current.name, desired.name)
	kept, renamedColumns := map[string]bool{}, map[string]bool{}
	for _, column := range desiredTable.columns {
		if was := g.currentColumn(currentTable, column); was != nil {
			kept[was.name.Name] = true
			renamedColumns[was.name.Name] = !g.identsEqual(was.name, column.name)
		}
	}
	for _, add := range g.foreignKeysToSkippedTables {
		if !g.releasedForeignKeys[add] && g.qualifiedNamesEqual(add.tableName, desiredTable.name) && slices.ContainsFunc(add.foreignKey.indexColumns, func(name Ident) bool { return g.identsEqual(name, desired.name) }) {
			g.releasedForeignKeys[add] = true
			if slices.ContainsFunc(desiredTable.foreignKeys, func(foreignKey ForeignKey) bool {
				if foreignKey.constraintName.IsEmpty() {
					return g.foreignKeysMatchByColumns(foreignKey, add.foreignKey)
				}
				return g.identsEqual(foreignKey.constraintName, add.foreignKey.constraintName)
			}) {
				// It comes back as the schema has it
				continue
			}
			g.releasedLateDependents = append(g.releasedLateDependents, lateDependent{statement: g.alterTable(add.tableName, addForeignKeyAction{foreignKey: add.foreignKey})})
		}
	}
	for _, dependent := range dependents {
		if dependent.Grantee != "" && isManagedGrantee(g.config, dependent.Grantee) {
			continue
		}
		if g.config.EnableDrop && slices.ContainsFunc(dependent.Columns, func(name string) bool { return !kept[name] }) {
			// PostgreSQL drops it with the other column
			continue
		}
		if dependent.ObjectType == "constraint" {
			// Its definition may cast constants to a type that the column had, which another run would undo
			losesCasts := func(desired *Column) bool {
				current := g.currentColumn(currentTable, desired)
				return current != nil && slices.Contains(dependent.Columns, current.name.Name) && !g.haveSameColumnType(current, desired) && !areIntegersOrStrings(current, desired)
			}
			if (!strings.Contains(dependent.Statement, "::") || !slices.ContainsFunc(getSortedColumns(desiredTable.columns), losesCasts)) && !renamed && !slices.ContainsFunc(dependent.Columns, func(name string) bool { return renamedColumns[name] }) {
				g.restoreConstraint(currentTable, desiredTable, restoredConstraint{name: dependent.ObjectName, definition: dependent.Statement})
			}
			continue
		}
		name, isCreated := g.createdDependent(currentTable, dependent)
		if !isCreated {
			continue
		}
		if database.NeedsQuoting(name) {
			name = parser.QuotePostgresIdent(name)
		}
		dependent.Statement = strings.Replace(dependent.Statement, database.PostgresObjectNamePlaceholder, name, 1)
		var statement statement = rawStatement(dependent.Statement)
		if slices.Contains(g.releasedDependents, statement) || slices.ContainsFunc(g.releasedLateDependents, func(late lateDependent) bool { return late.statement == statement }) {
			// Another column that is created again has it too
			continue
		}
		if renamed || slices.ContainsFunc(dependent.Columns, func(name string) bool { return renamedColumns[name] }) {
			// The statement has the old names
			slog.Warn("A column is dropped and created again along with a rename, which loses what this statement created", "statement", dependent.Statement)
			continue
		}
		if dependent.OfType && !g.haveSameColumnType(current, desired) {
			slog.Warn("A column is dropped and created again with another type, which loses what this statement created", "statement", dependent.Statement)
			continue
		}
		if !dependent.Late {
			g.releasedDependents = append(g.releasedDependents, statement)
			continue
		}
		late := lateDependent{statement: statement}
		if dependent.ObjectType == "index" || dependent.ObjectType == "index setting" {
			late.table, late.index = dependent.ObjectTable, NewIdentWithQuoteDetected(dependent.ObjectName)
		}
		g.releasedLateDependents = append(g.releasedLateDependents, late)
	}
	return nil
}

// areIntegersOrStrings reports whether two columns are both integers or both strings, which take the same constants
func areIntegersOrStrings(a, b *Column) bool {
	isString := func(column *Column) bool {
		return isUnsizedStringCastType(&parser.ConvertType{Type: column.typeName})
	}
	return !a.array && !b.array && (isWiderInteger(a.typeName, b.typeName) || isWiderInteger(b.typeName, a.typeName) || isString(a) && isString(b))
}

// restoreConstraint has the constraint of the schema that is the same as one of the database take its definition
func (g *Generator) restoreConstraint(currentTable, desiredTable *Table, constraint restoredConstraint) {
	plan := g.buildPostgresCheckMatchPlan(currentTable, desiredTable)
	for i, current := range plan.current {
		if current.check.constraintName.Name == constraint.name && !g.postgresCheckNeedsDrop(plan, i) {
			plan.desired[plan.currentToDesired[i]].check.restored = constraint
		}
	}
	for _, current := range currentTable.exclusions {
		if current.constraintName.Name != constraint.name {
			continue
		}
		for i, desired := range desiredTable.exclusions {
			if (desired.constraintName.IsEmpty() || g.identsEqual(desired.constraintName, current.constraintName)) && desired.restored.definition == "" && g.areSameExclusions(current, desired) {
				desiredTable.exclusions[i].restored = constraint
				return
			}
		}
	}
}

// lateDependent is a statement that brings back a setting of what is created after the columns
type lateDependent struct {
	statement statement
	// The index that the statement changes, if any
	table QualifiedName
	index Ident
}

func (g *Generator) isLateDependentOf(late lateDependent, table QualifiedName, index Index) bool {
	return !index.name.IsEmpty() && g.identsEqual(late.index, index.name) && g.qualifiedNamesEqual(late.table, table)
}

// takeLateDependents returns the statements of the late dependents that match, which are not returned again
func (g *Generator) takeLateDependents(matches func(lateDependent) bool) []statement {
	var statements []statement
	g.releasedLateDependents = slices.DeleteFunc(g.releasedLateDependents, func(late lateDependent) bool {
		if !matches(late) {
			return false
		}
		statements = append(statements, late.statement)
		return true
	})
	return statements
}

func (g *Generator) hasDesiredComment(objectType string, object ...Ident) bool {
	return g.findCommentByObject(g.desiredComments, &parser.Comment{ObjectType: objectType, Object: object}) != nil
}

// createdDependent returns the name with which the object that a statement changes is created again, if
// any, and whether the desired schema has it
func (g *Generator) createdDependent(currentTable *Table, dependent database.PostgresColumnDependent) (string, bool) {
	isObject := func(name Ident) bool { return g.identsEqual(name, NewIdentWithQuoteDetected(dependent.ObjectName)) }
	// createdName is the name that a statement of the schema gives, or one that psqldef writes
	createdName := func(name Ident, isWritten bool) string {
		if isWritten || name.Quoted {
			return g.storedName(name)
		}
		return parser.FoldASCII(name.Name)
	}
	switch dependent.ObjectType {
	case "trigger":
		for _, trigger := range g.desiredTriggers {
			if isObject(trigger.name.Name) && g.sameTable(trigger.tableName, dependent.ObjectTable) {
				return createdName(trigger.name.Name, true), true
			}
		}
		return "", false
	case "policy":
		if table := g.findTableByName(g.desiredTables, dependent.ObjectTable); table != nil {
			for _, policy := range table.policies {
				if isObject(policy.name) {
					return createdName(policy.name, false), true
				}
			}
		}
		return "", false
	case "view", "view column":
		view := g.findViewByName(g.desiredViews, dependent.ObjectTable)
		if view == nil || dependent.ObjectType == "view" && strings.Contains(dependent.Statement, " SET (") && hasViewOptions(view.statement) {
			return "", false
		}
		if dependent.ObjectType == "view column" {
			if strings.HasPrefix(dependent.Statement, "COMMENT ") && g.hasDesiredComment("OBJECT_COLUMN", dependent.ObjectTable.Schema, dependent.ObjectTable.Name, NewIdentWithQuoteDetected(dependent.ObjectName)) {
				return "", false
			}
			if !slices.ContainsFunc(g.viewColumnTypes[view.definition], func(column relationColumn) bool { return isObject(column.name) }) {
				slog.Warn("A view is dropped and created again without a column that psqldef knows, which loses what this statement created", "statement", strings.Replace(dependent.Statement, database.PostgresObjectNamePlaceholder, view.name.Name.Name, 1))
				return "", false
			}
		}
		return createdName(view.name.Name, true), true
	case "index", "index setting":
		var indexes, currentIndexes []Index
		if view := g.findViewByName(g.desiredViews, dependent.ObjectTable); view != nil {
			indexes = view.indexes
			if view := g.findViewByName(g.currentViews, dependent.ObjectTable); view != nil {
				currentIndexes = view.indexes
			}
		} else if g.sameTable(currentTable.name, dependent.ObjectTable) {
			indexes, currentIndexes = g.desiredTableOf(currentTable).indexes, currentTable.indexes
		} else {
			return "", false
		}
		if strings.HasPrefix(dependent.Statement, "COMMENT ") && g.hasDesiredComment("OBJECT_INDEX", dependent.ObjectTable.Schema, NewIdentWithQuoteDetected(dependent.ObjectName)) {
			return "", false
		}
		for _, index := range indexes {
			if isObject(index.name) {
				if dependent.ObjectType == "index setting" && (len(index.options) > 0 || !slices.ContainsFunc(currentIndexes, func(current Index) bool {
					return g.identsEqual(current.name, index.name) && current.AccessMethod() == index.AccessMethod() && len(current.columns) == len(index.columns)
				})) {
					// The schema has its own, or another index
					return "", false
				}
				return createdName(index.name, index.constraint || index.primary), true
			}
		}
		if g.sameTable(currentTable.name, dependent.ObjectTable) {
			for _, exclusion := range g.desiredTableOf(currentTable).exclusions {
				if isObject(exclusion.constraintName) {
					return createdName(exclusion.constraintName, true), true
				}
				if exclusion.restored.name == dependent.ObjectName && strings.Contains(dependent.Statement, " SET (") {
					// Its definition has the storage parameters
					return "", false
				}
			}
		}
		slog.Warn("An index is dropped with a column and has no name in the schema, which loses what this statement created", "statement", strings.Replace(dependent.Statement, database.PostgresObjectNamePlaceholder, dependent.ObjectName, 1))
		return "", false
	}
	return "", true
}

// appendGeneratedColumnExpression appends the statement that changes the expression of a generated
// column in place, where releasePostgresGeneratedColumns did not drop the column
func (g *Generator) appendGeneratedColumnExpression(ddls []statement, currentTable, desiredTable *Table, current, desired *Column) []statement {
	if g.postgresGeneratedColumnChange(currentTable, desiredTable, current, desired) != generatedColumnSetExpression {
		return ddls
	}
	column := desired.name
	if g.identsEqual(current.name, desired.name) {
		// The schema may have the name in another case
		column = current.name
	}
	set := g.alterTable(desiredTable.name, setExpressionAction{column: column, generated: desired.generated})
	// PostgreSQL checks the constraints after each statement, which may read several of the columns
	i := slices.IndexFunc(ddls, func(ddl statement) bool {
		alter, ok := ddl.(*alterTableStatement)
		return ok && len(alter.actions) > 0 && isAction[setExpressionAction](alter.actions[0])
	})
	if i < 0 {
		return append(ddls, set)
	}
	set.actions = append(slices.Clone(ddls[i].(*alterTableStatement).actions), set.actions...)
	merged := slices.Clone(ddls[:i])
	var after []statement
	for _, ddl := range ddls[i+1:] {
		if alter, ok := ddl.(*alterTableStatement); ok && isAction[alterColumnNotNullAction](alter.actions[0]) && alter.actions[0].(alterColumnNotNullAction).notNull {
			// Only the new expression may give no nulls
			after = append(after, ddl)
		} else {
			merged = append(merged, ddl)
		}
	}
	return append(append(merged, set), after...)
}

func isAction[T alterTableAction](action alterTableAction) bool {
	_, ok := action.(T)
	return ok
}

// generatedColumnExpr returns the expression of a generated column for DDL
func (d dialect) generatedColumnExpr(generated *Generated) string {
	if d.mode != GeneratorModePostgres {
		return generated.expr
	}
	if generated.source != "" {
		// The parser may have misread it
		if strings.Contains(generated.source, "--") {
			return generated.source + "\n"
		}
		return generated.source
	}
	return d.formatGenerationExpression(generated.exprAST)
}

func (d dialect) formatGenerationExpression(expr parser.Expr) string {
	// A quoted name keeps its quotes in legacy mode too, where dropping them would fold its case
	d.legacyIgnoreQuotes = false
	return d.formatExprQuoteAware(asWritten(expr))
}

// asWritten returns an expression with what formatting it would lose: the casts of string constants that
// the parser sets aside, without which PostgreSQL may not find an operator, SUBSTRING and CURRENT_DATE
func asWritten(expr parser.Expr) parser.Expr {
	if val, ok := expr.(*parser.SQLVal); ok && val.DroppedCast != nil {
		return &parser.CastExpr{Expr: &parser.SQLVal{Type: val.Type, Val: val.Val}, Type: val.DroppedCast}
	}
	expr = mapChildExprs(expr, asWritten)
	switch expr := expr.(type) {
	case *parser.SubstrExpr:
		if expr.IsSubstring {
			return substringCall(expr)
		}
	case *parser.FuncExpr:
		if !expr.Name.Quoted && expr.Qualifier.IsEmpty() && len(expr.Exprs) == 0 {
			switch strings.ToLower(expr.Name.Name) {
			case "current_date", "current_time", "localtime", "localtimestamp":
				// These take no argument list
				return &parser.ColName{Name: expr.Name}
			}
		}
	}
	return expr
}

// substringCall returns SUBSTRING as a call, as the parser would format it as SUBSTR, which takes no pattern
func substringCall(substr *parser.SubstrExpr) *parser.FuncExpr {
	call := &parser.FuncExpr{Name: parser.NewIdent("substring", false), Exprs: parser.SelectExprs{substr.Name, &parser.AliasedExpr{Expr: substr.From}}}
	if substr.To != nil {
		call.Exprs = append(call.Exprs, &parser.AliasedExpr{Expr: substr.To})
	}
	return call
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

// releaseConstraintsForSetExpression drops the primary key, the unique indexes, the exclusions and the foreign keys that
// change or go away and read a generated column whose expression changes in place, as PostgreSQL checks
// the new values against them
func (g *Generator) releaseConstraintsForSetExpression(current, desired *Table, column Ident) []statement {
	isColumn := func(name Ident) bool { return g.identsEqual(name, column) }
	// UNIQUE and REFERENCES of a column are not among the indexes and the foreign keys to compare
	inline := func(names []Ident, declares func(*Column) bool) bool {
		return len(names) == 1 && slices.ContainsFunc(getSortedColumns(desired.columns), func(other *Column) bool {
			was := g.currentColumn(current, other)
			return was != nil && g.identsEqual(was.name, names[0]) && declares(other)
		})
	}
	// Without enable_drop, a table that the schema leaves out stays with its foreign keys
	staysUndeclared := func(referencing *Table, _ ForeignKey) bool {
		return !g.config.EnableDrop && g.desiredTableOf(referencing) == nil
	}
	named := func(desired, current Ident) bool { return desired.IsEmpty() || g.identsEqual(desired, current) }
	var ddls []statement
	forget := func(name Ident) {
		g.forgetComments("OBJECT_CONSTRAINT", current.name, name)
		g.forgetComments("OBJECT_INDEX", current.name, name)
	}
	current.indexes = without(current.indexes, func(index Index) bool {
		names := util.TransformSlice(index.columns, func(key IndexColumn) Ident {
			if name, ok := key.columnExpr.(*parser.ColName); ok {
				return name.Name
			}
			return Ident{}
		})
		if heldBack(g.config, g.generateDropIndex(current.name, index.name, index.constraint || index.primary)) {
			return false
		}
		if index.primary {
			return g.indexReadsColumn(index, column) && !g.areSamePrimaryKeys(current.columns, &index, desired.PrimaryKey())
		}
		return index.unique && g.indexReadsColumn(index, column) &&
			!inline(names, func(other *Column) bool { return other.keyOption.isUnique() }) && !slices.ContainsFunc(desired.indexes, func(other Index) bool {
			return (named(other.name, index.name) || g.identsEqual(other.renamedFrom, index.name)) && g.areSameIndexes(current.columns, index, other)
		})
	}, func(index Index) {
		ddls = append(ddls, g.releaseForeignKeysTo(current, column, staysUndeclared)...)
		ddls = append(ddls, g.generateDropIndex(current.name, index.name, index.constraint || index.primary))
		forget(index.name)
	})
	current.exclusions = without(current.exclusions, func(exclusion Exclusion) bool {
		return g.exclusionReadsColumn(exclusion, column) && !slices.ContainsFunc(desired.exclusions, func(other Exclusion) bool {
			return named(other.constraintName, exclusion.constraintName) && g.areSameExclusions(exclusion, other)
		})
	}, func(exclusion Exclusion) {
		ddls = append(ddls, g.alterTable(current.name, dropConstraintAction{name: exclusion.constraintName}))
		forget(exclusion.constraintName)
	})
	keepsForeignKey := func(referencing *Table, foreignKey ForeignKey) bool {
		table := g.desiredTableOf(referencing)
		if table != nil && !foreignKey.constraintName.IsEmpty() && g.setsExpressionsOfBothSides(referencing, foreignKey) {
			return false
		}
		return foreignKey.constraintName.IsEmpty() || staysUndeclared(referencing, foreignKey) || table != nil && slices.ContainsFunc(table.foreignKeys, func(other ForeignKey) bool {
			return named(other.constraintName, foreignKey.constraintName) && g.areSameForeignKeys(foreignKey, other)
		})
	}
	current.foreignKeys = without(current.foreignKeys, func(foreignKey ForeignKey) bool {
		return slices.ContainsFunc(foreignKey.indexColumns, isColumn) && !g.isForeignKeyCopy(current, foreignKey) && !keepsForeignKey(current, foreignKey)
	}, func(foreignKey ForeignKey) {
		ddls = append(ddls, g.alterTable(current.name, dropConstraintAction{name: foreignKey.constraintName}))
		forget(foreignKey.constraintName)
	})
	ddls = append(ddls, g.releaseForeignKeysTo(current, column, keepsForeignKey)...)
	return ddls
}

// setsExpressionOf reports whether one of the columns of a current table gets another generation expression in place
func (g *Generator) setsExpressionOf(current *Table, names []Ident) bool {
	desired := g.desiredTableOf(current)
	return desired != nil && slices.ContainsFunc(getSortedColumns(desired.columns), func(column *Column) bool {
		was := g.currentColumn(current, column)
		return was != nil && slices.ContainsFunc(names, func(name Ident) bool { return g.identsEqual(name, was.name) }) &&
			g.postgresGeneratedColumnChange(current, desired, was, column) == generatedColumnSetExpression
	})
}

// setsExpressionsOfBothSides reports whether a foreign key has to go while its columns change, as PostgreSQL would
// check the new values of one side against the old ones of the other
func (g *Generator) setsExpressionsOfBothSides(referencing *Table, foreignKey ForeignKey) bool {
	referenced := g.findTableByName(g.currentTables, foreignKey.referenceTableName)
	return referenced != nil && g.setsExpressionOf(referencing, foreignKey.indexColumns) && g.setsExpressionOf(referenced, foreignKey.referenceColumns)
}

// isLinkedByForeignKey reports whether such a foreign key has a column on one of its sides
func (g *Generator) isLinkedByForeignKey(table *Table, column Ident) bool {
	isColumn := func(name Ident) bool { return g.identsEqual(name, column) }
	return slices.ContainsFunc(g.currentTables, func(referencing *Table) bool {
		return slices.ContainsFunc(referencing.foreignKeys, func(foreignKey ForeignKey) bool {
			return (referencing == table && slices.ContainsFunc(foreignKey.indexColumns, isColumn) ||
				g.qualifiedNamesEqual(foreignKey.referenceTableName, table.name) && slices.ContainsFunc(foreignKey.referenceColumns, isColumn)) &&
				g.setsExpressionsOfBothSides(referencing, foreignKey)
		})
	})
}

// releaseColumnDependents drops the policies, the exclusions and the triggers that read a column of a table and the
// foreign keys that reference it, which PostgreSQL does not drop along with the column
func (g *Generator) releaseColumnDependents(table *Table, column Ident) []statement {
	var ddls []statement
	views := g.viewsReadingColumn(table.name, column)
	tables := g.withPartitions(table.name)
	isTable := func(name QualifiedName) bool {
		return slices.ContainsFunc(tables, func(t QualifiedName) bool { return g.qualifiedNamesEqual(t, name) })
	}
	for _, other := range g.currentTables {
		reads := func(expr parser.Expr) bool {
			return expr != nil && (other == table && g.exprReadsColumn(expr, column) || slices.ContainsFunc(tables, func(t QualifiedName) bool { return g.queryReadsColumn(expr, t, column) }) || g.readsAnyView(expr, views))
		}
		other.policies = without(other.policies, func(policy Policy) bool { return reads(policy.using) || reads(policy.withCheck) }, func(policy Policy) {
			ddls = append(ddls, dropPolicyStatement{d: g.dialect, name: policy.name, table: other.name})
		})
	}
	// PostgreSQL drops an exclusion along with a column that is one of its elements only
	table.exclusions = without(table.exclusions, func(exclusion Exclusion) bool {
		return g.exclusionReadsColumn(exclusion, column) && !slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool {
			name, ok := pair.expression.(*parser.ColName)
			return ok && g.identsEqual(name.Name, column)
		})
	}, func(exclusion Exclusion) {
		ddls = append(ddls, g.alterTable(table.name, dropConstraintAction{name: exclusion.constraintName}))
		g.forgetComments("OBJECT_CONSTRAINT", table.name, exclusion.constraintName)
	})
	g.currentTriggers = without(g.currentTriggers, func(trigger *Trigger) bool {
		return isTable(trigger.tableName) && (g.exprReadsColumn(trigger.when, column) || slices.ContainsFunc(trigger.event, func(event TriggerEvent) bool {
			return slices.ContainsFunc(event.columns, func(name Ident) bool { return g.identsEqual(name, column) })
		}))
	}, func(trigger *Trigger) {
		if g.isTriggerCopy(trigger) {
			return
		}
		ddls = append(ddls, dropTriggerStatement{d: g.dialect, name: trigger.name, table: trigger.tableName})
		g.forgetComments("OBJECT_TRIGGER", trigger.tableName, trigger.name.Name)
	})
	return append(ddls, g.releaseForeignKeysTo(table, column, func(*Table, ForeignKey) bool { return false })...)
}

// readsAnyView reports whether an expression has a query of one of the views
func (g *Generator) readsAnyView(expr parser.Expr, views []*View) bool {
	reads := false
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if reads || !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		if name, ok := v.Interface().(parser.TableName); ok {
			reads = slices.ContainsFunc(views, func(view *View) bool { return g.namesTable(name, view.name) })
			return
		}
		visitChildren(v, visit)
	}
	visit(reflect.ValueOf(expr))
	return reads
}

// isForeignKeyCopy reports whether PostgreSQL made a current foreign key for a partition, along with whose
// original it drops it
func (g *Generator) isForeignKeyCopy(table *Table, foreignKey ForeignKey) bool {
	return g.config.PostgresForeignKeyCopies[table.name.Schema.Name+"."+table.name.Name.Name+"."+foreignKey.constraintName.Name]
}

// releaseForeignKeysTo drops the foreign keys that reference a column of a table, but those to keep
func (g *Generator) releaseForeignKeysTo(table *Table, column Ident, keep func(*Table, ForeignKey) bool) []statement {
	var ddls []statement
	tables := g.withPartitions(table.name)
	// A foreign key depends on the unique index of the columns it references, which the column may be in
	referencesColumn := func(referencing *Table, foreignKey ForeignKey) bool {
		if g.isForeignKeyCopy(referencing, foreignKey) {
			return false
		}
		if foreignKey.constraintName.IsEmpty() || !slices.ContainsFunc(tables, func(t QualifiedName) bool { return g.qualifiedNamesEqual(t, foreignKey.referenceTableName) }) {
			return false
		}
		return slices.ContainsFunc(foreignKey.referenceColumns, func(name Ident) bool { return g.identsEqual(name, column) }) ||
			slices.ContainsFunc(table.indexes, func(index Index) bool {
				return (index.primary || index.unique) && g.indexReadsColumn(index, column) && len(index.columns) == len(foreignKey.referenceColumns) &&
					!slices.ContainsFunc(foreignKey.referenceColumns, func(name Ident) bool {
						return !slices.ContainsFunc(index.columns, func(key IndexColumn) bool { return g.exprReadsColumn(key.columnExpr, name) })
					})
			})
	}
	for _, referencing := range g.currentTables {
		referencing.foreignKeys = without(referencing.foreignKeys, func(foreignKey ForeignKey) bool {
			return referencesColumn(referencing, foreignKey) && !keep(referencing, foreignKey)
		}, func(foreignKey ForeignKey) {
			ddls = append(ddls, g.alterTable(referencing.name, dropConstraintAction{name: foreignKey.constraintName}))
			g.forgetComments("OBJECT_CONSTRAINT", referencing.name, foreignKey.constraintName)
		})
	}
	return ddls
}

// isReadInOtherCase reports whether a statement of the schema that reads a column has the name of one in a
// case that PostgreSQL does not find, as psqldef writes the statement as it is
func (g *Generator) isReadInOtherCase(current, desired *Table, column *Column, desiredDDLs []DDL) bool {
	resolver := columnNameResolver{g: g, current: current, desired: desired}
	return slices.ContainsFunc(desiredDDLs, func(ddl DDL) bool {
		switch ddl := ddl.(type) {
		case *CreateIndex:
			if !g.qualifiedNamesEqual(ddl.tableName, desired.name) {
				return false
			}
		case *AddPolicy:
			if !g.qualifiedNamesEqual(ddl.tableName, desired.name) {
				return false
			}
		case *Trigger:
			if !g.qualifiedNamesEqual(ddl.tableName, desired.name) {
				return false
			}
		case *View:
		default:
			return false
		}
		reads, inOtherCase := false, false
		for _, name := range parser.Identifiers(ddl.Statement(), parser.ParserModePostgres) {
			reads = reads || g.identsEqual(name, column.name)
			inOtherCase = inOtherCase || resolver.actualName(name) != ""
		}
		return reads && inOtherCase
	})
}

func (g *Generator) managesRelation(name QualifiedName) bool {
	for _, recreated := range g.recreatedViews {
		if g.qualifiedNamesEqual(recreated.view.name, name) {
			return true
		}
	}
	return g.findTableByName(g.currentTables, name) != nil || g.findPartitionOfByName(g.currentPartitionOfs, name) != nil || g.findViewByName(g.currentViews, name) != nil
}

// desiredTableOf returns the desired table that a current one becomes, or nil
func (g *Generator) desiredTableOf(current *Table) *Table {
	for _, names := range g.renamedTables {
		if g.qualifiedNamesEqual(names[0], current.name) && g.findTableByName(g.currentTables, names[1]) == nil {
			// Another table may take the old name afterwards
			return g.findTableByName(g.desiredTables, names[1])
		}
	}
	return g.findTableByName(g.desiredTables, current.name)
}

// dropChecksForSetExpression drops the CHECKs that change or go away and read a generated column
// whose expression changes in place, as PostgreSQL checks the new values against them
func (g *Generator) dropChecksForSetExpression(currentTable, desiredTable *Table) ([]statement, error) {
	ddls := []statement{}
	plan := g.postgresCheckMatchPlan(currentTable, desiredTable)
	for _, desired := range getSortedColumns(desiredTable.columns) {
		column := g.currentColumn(currentTable, desired)
		if column == nil || g.heldBackColumns[desired] != nil || g.postgresGeneratedColumnChange(currentTable, desiredTable, column, desired) != generatedColumnSetExpression {
			continue
		}
		for i, current := range plan.current {
			if plan.dropped[i] || !g.exprReadsColumn(current.check.definition, column.name) || !g.postgresCheckNeedsDrop(plan, i) {
				continue
			}
			drop, err := g.generatePostgresCheckDropDDL(currentTable, current.check)
			if err != nil {
				return nil, err
			}
			ddls = append(ddls, drop)
			plan.dropped[i] = true
		}
	}
	return ddls, nil
}

// forgetColumn removes a dropped column from the current schema with what PostgreSQL drops along
// with it: the indexes and the constraints that read it, its privileges and the comments on them
func (g *Generator) forgetColumn(table *Table, column *Column) {
	isColumn := func(name Ident) bool { return g.identsEqual(name, column.name) }
	delete(table.columns, column.name.Name)
	if column.check != nil {
		g.forgetComments("OBJECT_CONSTRAINT", table.name, column.check.constraintName)
	}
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
		return g.exclusionReadsColumn(exclusion, column.name)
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
		if g.defaultSchema == "" {
			// Without a database, a name has no schema unless it is written
			switch {
			case objectType == "OBJECT_COLUMN" && len(parts) == 2, objectType == "OBJECT_INDEX" && len(parts) == 1:
				parts = slices.Insert(slices.Clone(parts), 0, Ident{})
			case len(parts) == 2 && objectType != "OBJECT_INDEX":
				parts = slices.Insert(slices.Clone(parts), 1, Ident{})
			}
		}
		switch objectType {
		case "OBJECT_COLUMN":
			return g.qualifiedNamesEqual(QualifiedName{Schema: parts[0], Name: parts[1]}, table) && g.identsEqual(parts[2], name)
		case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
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

func (g *Generator) exclusionReadsColumn(exclusion Exclusion, column Ident) bool {
	return g.exprReadsColumn(exclusion.where, column) || slices.ContainsFunc(exclusion.exclusions, func(pair ExclusionPair) bool {
		return g.exprReadsColumn(pair.expression, column)
	})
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
		if name, ok := v.Interface().(*parser.NewQualifierColName); ok {
			reads = g.identsEqual(name.Name, column)
			return
		}
		visitChildren(v, visit)
	}
	visit(reflect.ValueOf(expr))
	return reads
}

// keepHeldBackColumns gives the desired columns what they keep, so that what reads them is compared with the types
// that they have
func (g *Generator) keepHeldBackColumns() {
	for desired, current := range g.heldBackColumns {
		*desired = keepHeldBackColumn(*current, *desired)
	}
	g.orderColumnsAsStored()
	if len(g.heldBackColumns) > 0 {
		g.resolveDesiredExpressionTypes()
	}
}

// keepHeldBackColumn returns a desired column as the current one that it keeps, under its own name
func keepHeldBackColumn(current, desired Column) Column {
	slog.Debug("Keeping a column whose recreation is held back", "column", desired.name.Name)
	kept := current
	// The constraints of the column are compared with those of the table
	kept.keyOption = desired.keyOption
	kept.references, kept.referenceDeferrable, kept.referenceInitiallyDeferred = desired.references, desired.referenceDeferrable, desired.referenceInitiallyDeferred
	if current.generated == nil && desired.generated == nil {
		// Only its type can't change, as a generated column reads it
		kept.notNull = desired.notNull
		kept.statisticsTarget = desired.statisticsTarget
		if areIntegersOrStrings(&current, &desired) || current.typeName == desired.typeName {
			kept.defaultDef = desired.defaultDef
			kept.identity, kept.sequence = desired.identity, desired.sequence
		} else if !reflect.DeepEqual(current.defaultDef, desired.defaultDef) {
			slog.Warn("psqldef keeps the default of a column along with its type", "column", desired.name.Name)
		}
	}
	kept.name = desired.name
	kept.renamedFrom = desired.renamedFrom
	kept.position = desired.position
	kept.check = desired.check
	return kept
}
