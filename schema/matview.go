package schema

import (
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

type viewComparison int

const (
	sameView viewComparison = iota
	differentView
	invalidView   // The current schema lacks what the desired query reads
	undecidedView // The definition may have changed, and PostgreSQL cannot tell
)

// findChangedMaterializedViews finds the views to drop and create again, before any statement is generated,
// as PostgreSQL compares the materialized views in the current schema.
//
// A difference drops the view and runs its query again, so unlike for plain views, comparing ASTs is
// not enough: it takes some of PostgreSQL's rewrites of a query for changes, on every run.
func (g *Generator) findChangedMaterializedViews() {
	g.changedMaterializedViews = map[string]bool{}
	g.heldViews = map[string]bool{}
	undecided := map[string]bool{}
	desiredDeps := g.viewDependencies(g.desiredViews)
	for _, desired := range g.desiredViews {
		current := g.findViewByName(g.currentViews, desired.name)
		if current == nil || current.viewType != "MATERIALIZED VIEW" && desired.viewType != "MATERIALIZED VIEW" {
			continue
		}
		key := g.viewKey(current)
		comparison := differentView
		if current.viewType == desired.viewType {
			comparison = g.compareMaterializedView(current, desired)
		}
		switch comparison {
		case undecidedView:
			undecided[key] = true
		case differentView, invalidView:
			g.heldViews[key] = comparison == invalidView && g.readsHeldView(desired, desiredDeps) || g.isHeldByDependents(current)
			g.changedMaterializedViews[key] = !g.heldViews[key]
		}
	}
	// Dropping a view would drop one that is held with it
	for _, view := range slices.Backward(g.currentViews) {
		if key := g.viewKey(view); g.changedMaterializedViews[key] && slices.ContainsFunc(g.findDependentViews(view.name), func(dependent *View) bool {
			return g.heldViews[g.viewKey(dependent)]
		}) {
			slog.Warn("This run leaves a materialized view as it is because a view that is left as it is reads it", "view", view.name.RawString())
			g.heldViews[key] = true
			g.changedMaterializedViews[key] = false
		}
	}
	// A view that reads one that is dropped and created again is dropped with it, so it cannot be left
	// as it is. Its desired definition may no longer read the other view, and be created before it.
	for _, view := range g.currentViews {
		desired := g.findViewByName(g.desiredViews, view.name)
		if desired == nil || g.areSameViews(view, desired) || !g.shouldDropAndCreateView(view, desired) {
			continue
		}
		for _, dependent := range g.findDependentViews(view.name) {
			if key := g.viewKey(dependent); undecided[key] {
				g.changedMaterializedViews[key] = true
			}
		}
	}
}

func (g *Generator) viewDependencies(views []*View) map[string][]string {
	deps := map[string][]string{}
	for _, view := range views {
		deps[g.viewKey(view)] = extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	}
	return deps
}

// readsHeldView reports whether the desired query of a view, which the current schema has no objects
// for, reads a view that is left as it is, and so may never have them in this run
func (g *Generator) readsHeldView(view *View, deps map[string][]string) bool {
	for held, isHeld := range util.CanonicalMapIter(g.heldViews) {
		if isHeld && dependsOn(g.viewKey(view), held, deps, map[string]bool{}) {
			slog.Warn("This run leaves a materialized view as it is because the desired one reads a view that is left as it is",
				"view", view.name.RawString(), "reads", held)
			return true
		}
	}
	return false
}

// isHeldByDependents reports whether PostgreSQL refuses to drop a view because of what depends on it,
// or on a view that is dropped with it, other than the views that this run creates again
func (g *Generator) isHeldByDependents(view *View) bool {
	if g.config.PostgresViewDependents == nil || !g.config.EnableDrop {
		return false
	}
	var holders []string
	for _, dropped := range append(g.findDependentViews(view.name), view) {
		views, others, err := g.config.PostgresViewDependents(dropped.name)
		if err != nil {
			others = append(others, err.Error())
		}
		holders = append(holders, others...)
		for _, dependent := range views {
			if g.findViewByName(g.currentViews, dependent) == nil {
				holders = append(holders, "view "+dependent.RawString())
			}
		}
	}
	if len(holders) == 0 {
		return false
	}
	slog.Warn("A view has to be dropped to change it, but this run leaves it as it is because objects that sqldef does not create again depend on it. Drop them first, and create them again afterwards.",
		"view", view.name.RawString(), "dependents", strings.Join(holders, ", "))
	return true
}

// lacksIndexColumns reports whether a view that is left as it is cannot have an index of the desired one
func (g *Generator) lacksIndexColumns(current *View, index Index) bool {
	if !g.heldViews[g.viewKey(current)] {
		return false
	}
	if current.viewType != "MATERIALIZED VIEW" {
		return true
	}
	columns := extractSelectOutputColumns(current.definition, current.definition, g.mode)
	if columns == nil {
		return false
	}
	names := append(slices.Clone(index.included), columnNames(reflect.ValueOf(index.where))...)
	for _, column := range index.columns {
		names = append(names, columnNames(reflect.ValueOf(column.columnExpr))...)
	}
	return slices.ContainsFunc(names, func(name Ident) bool {
		return !slices.ContainsFunc(columns, func(column Ident) bool { return g.identsEqual(column, name) })
	})
}

// columnNames returns the names of the columns that an expression reads
func columnNames(v reflect.Value) []Ident {
	v = unwrapInterface(v)
	if !v.IsValid() {
		return nil
	}
	if column, ok := v.Interface().(*parser.ColName); ok && column != nil {
		return []Ident{column.Name}
	}
	var names []Ident
	visitChildren(v, func(child reflect.Value) { names = append(names, columnNames(child)...) })
	return names
}

func (g *Generator) compareMaterializedView(current *View, desired *View) viewComparison {
	var reason string
	switch {
	case g.config.PostgresIsSameMaterializedView == nil:
		reason = "there is no database to compare them"
	case g.legacyIgnoreQuotes && parser.DifferInQuotes(current.statement, desired.statement, parser.ParserModePostgres):
		reason = "they differ in the quotes of identifiers, which legacy_ignore_quotes ignores"
	default:
		query := parser.MaterializedViewQuery(desired.statement, parser.ParserModePostgres)
		same, err := g.config.PostgresIsSameMaterializedView(current.name, query, g.changesReadBy(desired))
		switch {
		case same:
			return sameView
		case err == nil:
			return differentView
		// The query of the current view is valid, so an invalid one is another. Without a transaction,
		// a mistake in it would leave no view, so the next run compares it, when what it reads is there.
		case errors.Is(err, database.ErrInvalidQuery) && !g.config.DisableDdlTransaction:
			return invalidView
		}
		reason = err.Error()
	}
	if g.areSameViewDefinitions(current, desired) {
		return sameView
	}
	if g.readsDropped(current) {
		return differentView
	}
	slog.Warn("The definition of a materialized view may have changed, but this run leaves it as it is because PostgreSQL cannot compare the definitions",
		"view", current.name.RawString(), "reason", reason)
	return undecidedView
}

// changesReadBy returns the changes of this run to the types, and to the tables that a view reads
func (g *Generator) changesReadBy(view *View) database.SchemaChanges {
	storedName := func(name Ident) string {
		if name.Quoted {
			return name.Name
		}
		return strings.ToLower(name.Name)
	}
	changes := database.SchemaChanges{OldTypeNames: map[string][]string{}, OldEnumValues: map[string][]string{}}
	for _, desired := range g.desiredTypes {
		current := g.findType(g.currentTypes, desired)
		if current == nil && !desired.renamedFrom.IsEmpty() {
			current = g.findType(g.currentTypes, &Type{name: g.normalizeOldObjectName(desired.renamedFrom, desired.name)})
			if current != nil {
				name := storedName(desired.name.Name)
				changes.OldTypeNames[name] = append(changes.OldTypeNames[name], current.name.Name.Name)
			}
		}
		if current == nil {
			continue
		}
		for _, value := range desired.enumValues {
			if !value.renamedFrom.IsEmpty() && containsEnumValue(current.enumValues, value.renamedFrom.Name) {
				changes.OldEnumValues[value.value] = append(changes.OldEnumValues[value.value], value.renamedFrom.Name)
			}
		}
	}

	deps := extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	for _, desired := range g.desiredTables {
		if !slices.Contains(deps, normalizeNameKey(desired.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)) {
			continue
		}
		change := database.TableChange{RenamedColumns: map[string]string{}}
		current := g.findTableByName(g.currentTables, desired.name)
		if current == nil && !desired.renamedFrom.IsEmpty() {
			current = g.findTableByName(g.currentTables, g.normalizeOldObjectName(desired.renamedFrom, desired.name))
			change.NewName = storedName(desired.name.Name)
		}
		if current == nil {
			continue
		}
		change.Table = current.name
		if change.Table.Schema.IsEmpty() {
			change.Table.Schema = database.NewIdentWithQuoteDetected(g.defaultSchema)
		}
		for _, column := range getSortedColumns(desired.columns) {
			if g.findColumnByName(current.columns, column.name) != nil {
				continue
			}
			if old := g.findColumnByName(current.columns, column.renamedFrom); !column.renamedFrom.IsEmpty() && old != nil {
				change.RenamedColumns[storedName(column.name)] = old.name.Name
			} else {
				change.AddedColumns = append(change.AddedColumns, storedName(column.name))
			}
		}
		if change.NewName != "" || len(change.RenamedColumns) > 0 || len(change.AddedColumns) > 0 {
			changes.Tables = append(changes.Tables, change)
		}
	}
	return changes
}

// createFilledView creates a view, and fills one that is created WITH NO DATA when the query of a
// materialized view that is created with data reads it, which PostgreSQL refuses otherwise
func (g *Generator) createFilledView(view View) []statement {
	statements := []statement{g.createView(view, false)}
	if !view.withNoData {
		return statements
	}
	deps := g.viewDependencies(g.desiredViews)
	if slices.ContainsFunc(g.desiredViews, func(reader *View) bool {
		return reader.viewType == "MATERIALIZED VIEW" && !reader.withNoData && !g.qualifiedNamesEqual(reader.name, view.name) &&
			dependsOn(g.viewKey(reader), g.viewKey(&view), deps, map[string]bool{})
	}) {
		statements = append(statements, rawStatement("REFRESH MATERIALIZED VIEW "+g.escapeQualifiedName(view.name)))
	}
	return statements
}

// readsDropped reports whether a current view reads a table, a column or a view that this run drops, which
// PostgreSQL refuses while the view is there
func (g *Generator) readsDropped(view *View) bool {
	deps := extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	for _, other := range g.currentViews {
		if slices.Contains(deps, g.viewKey(other)) && g.findViewByName(g.desiredViews, other.name) == nil {
			return true
		}
	}
	return slices.ContainsFunc(g.currentTables, func(current *Table) bool {
		desired := g.findTableByName(g.desiredTables, current.name)
		if desired == nil {
			i := slices.IndexFunc(g.desiredTables, func(table *Table) bool {
				return !table.renamedFrom.IsEmpty() && g.qualifiedNamesEqual(g.normalizeOldObjectName(table.renamedFrom, table.name), current.name)
			})
			if i < 0 {
				return slices.Contains(deps, normalizeNameKey(current.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames))
			}
			desired = g.desiredTables[i]
		}
		for _, column := range util.CanonicalMapIter(current.columns) {
			kept := g.findColumnByName(desired.columns, column.name) != nil
			for _, other := range util.CanonicalMapIter(desired.columns) {
				kept = kept || !other.renamedFrom.IsEmpty() && g.identsEqual(other.renamedFrom, column.name)
			}
			if !kept && g.viewReadsColumn(view, current.name, column.name) {
				return true
			}
		}
		return false
	})
}

// DropsObjects reports whether --before-apply may drop what depends on a view
func DropsObjects(beforeApply string) bool {
	tkn := parser.NewTokenizer(beforeApply, parser.ParserModePostgres)
	for scanned := -1; tkn.Position > scanned; {
		scanned = tkn.Position
		typ, val := tkn.Scan()
		// A literal may hold statements, such as the body of a DO
		if typ == parser.DROP || typ == parser.STRING && DropsObjects(val) {
			return true
		}
	}
	return false
}

// ChangesViewDefinitions reports whether --before-apply sets what changes what the names and the
// literals of a query stand for. The role may be the "$user" of the search_path.
func ChangesViewDefinitions(beforeApply string) bool {
	settings := []string{"search_path", "schema", "role", "authorization", "time", "timezone", "datestyle", "intervalstyle"}
	tkn := parser.NewTokenizer(beforeApply, parser.ParserModePostgres)
	afterSet := false
	for scanned := -1; tkn.Position > scanned; {
		scanned = tkn.Position
		typ, val := tkn.Scan()
		val = strings.ToLower(val)
		switch {
		case typ == 0:
			return false
		case typ == parser.COMMENT, typ == parser.LEX_ERROR:
			continue
		case typ == parser.STRING:
			// The name that set_config takes, or statements such as the body of a DO
			if slices.Contains(settings, val) || ChangesViewDefinitions(val) {
				return true
			}
		case afterSet && slices.Contains(settings, val):
			return true
		}
		afterSet = val == "set" || val == "reset" || afterSet && (val == "session" || val == "local")
	}
	return false
}
