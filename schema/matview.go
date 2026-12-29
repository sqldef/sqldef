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

// findChangedMaterializedViews compares the materialized views before any statement is generated,
// as PostgreSQL compares them in the current schema.
//
// A difference drops the view and runs its query again, so unlike for plain views, comparing ASTs is
// not enough: it takes some of PostgreSQL's rewrites of a query for changes, on every run.
func (g *Generator) findChangedMaterializedViews() {
	g.changedMaterializedViews = map[string]bool{}
	undecided := map[string]bool{}
	for _, desired := range g.desiredViews {
		current := g.findViewByName(g.currentViews, desired.name)
		if current == nil || current.viewType != "MATERIALIZED VIEW" || desired.viewType != "MATERIALIZED VIEW" {
			continue
		}
		key := g.viewKey(current)
		same, decided := g.isSameMaterializedView(current, desired)
		g.changedMaterializedViews[key] = !same || g.addsColumnsToStar(desired)
		undecided[key] = !decided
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

// isSameMaterializedView reports a view as the same but undecided when its definition may have changed
// and PostgreSQL cannot tell
func (g *Generator) isSameMaterializedView(current *View, desired *View) (same bool, decided bool) {
	var reason string
	switch {
	case g.config.PostgresIsSameMaterializedView == nil:
		reason = "there is no database to compare them"
	case g.legacyIgnoreQuotes && parser.DifferInQuotes(current.statement, desired.statement, parser.ParserModePostgres):
		reason = "they differ in the quotes of identifiers, which legacy_ignore_quotes ignores"
	default:
		query := parser.MaterializedViewQuery(desired.statement, parser.ParserModePostgres)
		same, err := g.config.PostgresIsSameMaterializedView(current.name, query)
		if err == nil && same {
			return true, true
		}
		// PostgreSQL has the view follow a rename, which has not run yet
		if renames := g.currentNames(desired); len(renames) > 0 && !g.outputsRenamed(desired.definition, renames) {
			same, renamedErr := g.config.PostgresIsSameMaterializedView(current.name, parser.RenameIdentifiers(query, parser.ParserModePostgres, renames))
			if renamedErr == nil && same {
				return true, true
			}
		}
		if err == nil {
			return false, true
		}
		// The query of the current view is valid, so an invalid one is another. Without a transaction,
		// a mistake in it would leave no view, so the next run compares it, when what it reads is there.
		if errors.Is(err, database.ErrInvalidQuery) && !g.config.DisableDdlTransaction {
			return false, true
		}
		reason = err.Error()
	}
	if g.areSameViewDefinitions(current, desired) {
		return true, true
	}
	if g.readsDropped(current) {
		return false, true
	}
	slog.Warn("The definition of a materialized view may have changed, but this run leaves it as it is because PostgreSQL cannot compare the definitions",
		"view", current.name.RawString(), "reason", reason)
	return true, false
}

// currentNames maps the names that this run gives to types, and to the tables that a view reads and
// their columns, to the current ones
func (g *Generator) currentNames(view *View) map[string]string {
	deps := extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	names := map[string]string{}
	add := func(name Ident, current Ident) {
		key := name.Name
		if !name.Quoted {
			key = strings.ToLower(key)
		}
		names[key] = current.Name
	}
	findType := func(name QualifiedName) *Type {
		for _, t := range g.currentTypes {
			if g.qualifiedNamesEqual(t.name, name) {
				return t
			}
		}
		return nil
	}
	for _, desired := range g.desiredTypes {
		if desired.renamedFrom.IsEmpty() || findType(desired.name) != nil {
			continue
		}
		if current := findType(g.normalizeOldObjectName(desired.renamedFrom, desired.name)); current != nil {
			add(desired.name.Name, current.name.Name)
		}
	}
	for _, desired := range g.desiredTables {
		if !slices.Contains(deps, normalizeNameKey(desired.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)) {
			continue
		}
		current := g.findTableByName(g.currentTables, desired.name)
		if current == nil && !desired.renamedFrom.IsEmpty() {
			if current = g.findTableByName(g.currentTables, g.normalizeOldObjectName(desired.renamedFrom, desired.name)); current != nil {
				add(desired.name.Name, current.name.Name)
			}
		}
		if current == nil {
			continue
		}
		for _, column := range util.CanonicalMapIter(desired.columns) {
			if column.renamedFrom.IsEmpty() || g.findColumnByName(current.columns, column.name) != nil {
				continue
			}
			if old := g.findColumnByName(current.columns, column.renamedFrom); old != nil {
				add(column.name, old.name)
			}
		}
	}
	return names
}

// outputsRenamed reports whether a query names an output column after a renamed column. PostgreSQL
// keeps the name of the output column when it has a view follow a rename.
func (g *Generator) outputsRenamed(query parser.SelectStatement, renames map[string]string) bool {
	switch query := query.(type) {
	case *parser.Union:
		return g.outputsRenamed(query.Left, renames)
	case *parser.ParenSelect:
		return g.outputsRenamed(query.Select, renames)
	case *parser.Select:
		return slices.ContainsFunc(query.SelectExprs, func(expr parser.SelectExpr) bool {
			aliased, ok := expr.(*parser.AliasedExpr)
			if !ok {
				return false
			}
			output := aliased.As
			if output.IsEmpty() {
				output, _ = selectExprOutputName(aliased.Expr, g.mode)
			}
			name := output.Name
			if !output.Quoted {
				name = strings.ToLower(name)
			}
			_, renamed := renames[name]
			return renamed
		})
	}
	return false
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

// addsColumnsToStar reports whether this run adds columns to a table that the view reads through
// SELECT *, which PostgreSQL expands to the columns of the current schema. Those it does not find,
// such as in joins, are compared in the next run, as recreating a view for nothing is worse.
func (g *Generator) addsColumnsToStar(view *View) bool {
	// A CTE may have the name of a table
	if containsWith(reflect.ValueOf(view.definition)) {
		return false
	}
	adds := false
	normalizeViewDefinition(view.definition, g.mode, func(name QualifiedName) *Table {
		current, desired := g.findTableByName(g.currentTables, name), g.findTableByName(g.desiredTables, name)
		if current != nil && desired != nil {
			for _, column := range util.CanonicalMapIter(desired.columns) {
				adds = adds || g.findColumnByName(current.columns, column.name) == nil
			}
		}
		return desired
	})
	return adds
}

func containsWith(v reflect.Value) bool {
	v = unwrapInterface(v)
	if !v.IsValid() {
		return false
	}
	if with, ok := v.Interface().(*parser.With); ok {
		return with != nil
	}
	found := false
	visitChildren(v, func(child reflect.Value) { found = found || containsWith(child) })
	return found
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
