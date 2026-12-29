package schema

import (
	"errors"
	"fmt"
	"log/slog"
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
	heldView      // The definition differs, but the view has to stay as it is
)

// findChangedMaterializedViews finds the views to drop and create again, before any statement is generated,
// as PostgreSQL compares the materialized views in the current schema.
//
// A difference drops the view and runs its query again, so unlike for plain views, comparing ASTs is
// not enough: it takes some of PostgreSQL's rewrites of a query for changes, on every run.
//
// What it cannot foresee makes the change fail, and then the run starts over without such changes.
func (g *Generator) findChangedMaterializedViews(desiredDDLs []DDL) {
	g.changedMaterializedViews = map[string]bool{}
	if g.config.PostgresKeepMaterializedViews != "" {
		for _, desired := range g.desiredViews {
			current := g.findViewByName(g.currentViews, desired.name)
			if current == nil || current.viewType != "MATERIALIZED VIEW" && desired.viewType != "MATERIALIZED VIEW" ||
				current.viewType == desired.viewType && g.areSameViewDefinitions(current, desired) {
				continue
			}
			isUnreadable := slices.ContainsFunc(g.config.PostgresUnreadableViews, func(name QualifiedName) bool { return g.qualifiedNamesEqual(name, desired.name) })
			if g.changesToOtherView(current, desired) && !isUnreadable {
				g.changedMaterializedViews[g.viewKey(current)] = true
				continue
			}
			slog.Warn("The definition of a materialized view may have changed, but this run leaves it as it is", "view", current.name.RawString(), "reason", g.config.PostgresKeepMaterializedViews)
		}
		return
	}
	held := map[string]bool{}
	undecided := map[string]bool{}
	desiredDeps := g.viewDependencies(g.desiredViews)
	for _, desired := range g.desiredViews {
		current := g.findViewByName(g.currentViews, desired.name)
		if current == nil || current.viewType != "MATERIALIZED VIEW" && desired.viewType != "MATERIALIZED VIEW" {
			continue
		}
		key := g.viewKey(current)
		if g.findViewByName(g.desiredViews, desired.name) != desired {
			continue // As with IF NOT EXISTS, the first of several definitions counts
		}
		if g.changesToOtherView(current, desired) {
			if g.config.PostgresIsSameMaterializedView != nil {
				query := parser.MaterializedViewQuery(desired.statement, parser.ParserModePostgres)
				if _, stored, err := g.config.PostgresIsSameMaterializedView(current.name, query, g.changesReadBy(desired)); err == nil {
					held[key] = g.storeAs(desired, stored) == heldView
				}
			}
			g.changedMaterializedViews[key] = !held[key]
			continue
		}
		comparison := differentView
		if current.viewType == desired.viewType {
			comparison = g.compareMaterializedView(current, desired)
		} else {
			comparison = g.checkOtherViewType(current, desired)
		}
		if g.config.DisableDdlTransaction && desired.viewType == "MATERIALIZED VIEW" && (comparison == differentView || comparison == invalidView) {
			slog.Warn("This run leaves a view as it is because without a transaction, there would be no view if the query of the materialized view failed", "view", current.name.RawString())
			comparison = undecidedView
		}
		switch comparison {
		case undecidedView:
			undecided[key] = true
		case heldView:
			held[key] = true
		case differentView, invalidView:
			if comparison == invalidView && g.readsUnchangedView(desired, desiredDeps, held, undecided) || g.isHeldByDependents(current) {
				held[key] = true
			}
			g.changedMaterializedViews[key] = !held[key]
		}
	}
	// Dropping a view would drop one that is held with it
	for _, view := range slices.Backward(g.currentViews) {
		if key := g.viewKey(view); g.changedMaterializedViews[key] && !g.changesToOtherView(view, g.findViewByName(g.desiredViews, view.name)) && slices.ContainsFunc(g.findDependentViews(view.name), func(dependent *View) bool {
			return held[g.viewKey(dependent)]
		}) {
			slog.Warn("This run leaves a materialized view as it is because a view that is left as it is reads it", "view", view.name.RawString())
			held[key] = true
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
			if key := g.viewKey(dependent); undecided[key] || held[key] {
				g.changedMaterializedViews[key] = true
			}
		}
	}
	g.findReadersOfChangedViews(desiredDDLs)
}

func (g *Generator) viewDependencies(views []*View) map[string][]string {
	deps := map[string][]string{}
	for _, view := range views {
		deps[g.viewKey(view)] = extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	}
	return deps
}

// readsUnchangedView reports whether the desired query of a view, which the current schema has no objects
// for, reads a view whose change this run leaves out, and so may not have them after this run either
func (g *Generator) readsUnchangedView(view *View, deps map[string][]string, held, undecided map[string]bool) bool {
	for key := range util.CanonicalMapIter(deps) {
		if (held[key] || undecided[key]) && dependsOn(g.viewKey(view), key, deps, map[string]bool{}) {
			slog.Warn("This run leaves a materialized view as it is because the desired one reads a view that is left as it is",
				"view", view.name.RawString(), "reads", key)
			return true
		}
	}
	return false
}

// renamesByQuotes reports whether a view that is created again from the desired schema, or an index of it,
// has names that differ in what legacy_ignore_quotes ignores. A nil view is not created again.
func (g *Generator) renamesByQuotes(current, desired *View) bool {
	if !g.legacyIgnoreQuotes || desired == nil {
		return false
	}
	return parser.DifferInQuotes(current.statement, desired.statement, parser.ParserModePostgres) || slices.ContainsFunc(current.indexes, func(index Index) bool {
		return slices.ContainsFunc(desired.indexes, func(other Index) bool {
			return strings.EqualFold(index.name.Name, other.name.Name) && foldedIdentName(index.name) != foldedIdentName(other.name)
		})
	})
}

// isHeldByDependents reports whether this run has to leave a view because of what creating the views that
// depend on it again would rename, or because PostgreSQL refuses to drop a view because of what depends on it,
// or on a view that is dropped with it, other than the views that this run creates again
func (g *Generator) isHeldByDependents(view *View) bool {
	if g.config.PostgresViewDependents == nil || !g.config.EnableDrop {
		return false
	}
	droppedViews := append(g.findDependentViews(view.name), view)
	for _, dropped := range droppedViews {
		if g.renamesByQuotes(dropped, g.findViewByName(g.desiredViews, dropped.name)) {
			slog.Warn("This run leaves a view as it is because creating it again would rename what differs from the desired schema in the quotes of identifiers, which legacy_ignore_quotes ignores",
				"view", view.name.RawString(), "differs", dropped.name.RawString())
			return true
		}
	}
	var holders []string
	for _, dropped := range droppedViews {
		dependents, err := g.config.PostgresViewDependents(dropped.name)
		if err != nil {
			holders = append(holders, err.Error())
		}
		if g.config.PostgresViewAttributes != nil {
			if _, err := g.config.PostgresViewAttributes(dropped.name); err != nil {
				holders = append(holders, err.Error())
			}
		}
		for _, dependent := range dependents {
			if dependent.View.Name.IsEmpty() || g.findViewByName(droppedViews, dependent.View) == nil {
				holders = append(holders, dependent.Description)
			}
		}
	}
	if len(holders) == 0 {
		return false
	}
	slog.Warn("A view has to be dropped to change it, but this run leaves it as it is because PostgreSQL would refuse to drop it. Drop first what depends on it, if anything.",
		"view", view.name.RawString(), "reasons", strings.Join(holders, ", "))
	return true
}

// functionsBeforeViews returns the functions that have to exist before this run changes the views, because
// something else than a function or a policy may call them
func (g *Generator) functionsBeforeViews(desiredDDLs []DDL) map[*Function]bool {
	names := map[string]bool{}
	addCalled := func(sql string) {
		for _, word := range parser.CalledNames(sql, parser.ParserModePostgres) {
			names[strings.ToLower(word)] = true
		}
	}
	for _, ddl := range desiredDDLs {
		switch ddl.(type) {
		case *Function, *AddPolicy, *Comment:
		default:
			addCalled(ddl.Statement())
		}
	}
	functions := map[*Function]bool{}
	for count := -1; count != len(functions); {
		count = len(functions)
		for _, ddl := range desiredDDLs {
			if function, ok := ddl.(*Function); ok && !functions[function] && names[strings.ToLower(function.name.Name.Name)] {
				functions[function] = true
				addCalled(function.statement)
			}
		}
	}
	return functions
}

// findReadersOfChangedViews finds the functions and the policies to create after the views, as they would
// keep PostgreSQL from dropping the views otherwise. It goes by the names, as creating more of them
// after the views does no harm.
func (g *Generator) findReadersOfChangedViews(desiredDDLs []DDL) {
	g.createdAfterViews = map[DDL]bool{}
	names := map[string]bool{}
	for _, view := range g.currentViews {
		if g.changedMaterializedViews[g.viewKey(view)] {
			for _, dropped := range append(g.findDependentViews(view.name), view) {
				names[strings.ToLower(dropped.name.Name.Name)] = true
			}
		}
	}
	// Without a transaction, a policy would be missing if a view failed
	if len(names) == 0 || !g.config.EnableDrop || g.config.DisableDdlTransaction {
		return
	}
	functionsBefore := g.functionsBeforeViews(desiredDDLs)
	for count := -1; count != len(g.createdAfterViews); {
		count = len(g.createdAfterViews)
		for _, ddl := range desiredDDLs {
			function, isFunction := ddl.(*Function)
			if _, isPolicy := ddl.(*AddPolicy); !isPolicy && !isFunction || functionsBefore[function] || g.createdAfterViews[ddl] {
				continue
			}
			if slices.ContainsFunc(parser.Words(ddl.Statement(), parser.ParserModePostgres), func(word string) bool { return names[strings.ToLower(word)] }) {
				g.createdAfterViews[ddl] = true
				g.fillsViewsLate = g.fillsViewsLate || !isFunction
				if isFunction {
					names[strings.ToLower(function.name.Name.Name)] = true
				}
			}
		}
	}
}

func hasName(sql string, name QualifiedName) bool {
	return slices.ContainsFunc(parser.Words(sql, parser.ParserModePostgres), func(word string) bool {
		return strings.EqualFold(word, name.Name.Name)
	})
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
		same, stored, err := g.config.PostgresIsSameMaterializedView(current.name, query, g.changesReadBy(desired))
		switch {
		case same:
			return sameView
		case err == nil:
			return g.storeAs(desired, stored)
		// The query of the current view is valid, so an invalid one is another
		case errors.Is(err, database.ErrInvalidQuery) && g.addsWhatIsRead(desired):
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

// changesToOtherView reports whether a materialized view becomes a plain one with other columns. Every run
// makes this change, whatever keeps it from changing materialized views, unless psqldef could not read the
// new view: it runs no query, and the rest of the run may drop what only the current view reads.
func (g *Generator) changesToOtherView(current *View, desired *View) bool {
	return desired.viewType != "MATERIALIZED VIEW" && !g.areSameViewDefinitions(current, desired) && g.changesViewColumns(current, desired)
}

// checkOtherViewType decides whether a view can become a materialized view, or the reverse
func (g *Generator) checkOtherViewType(current *View, desired *View) viewComparison {
	if g.legacyIgnoreQuotes && parser.DifferInQuotes(current.statement, desired.statement, parser.ParserModePostgres) {
		slog.Warn("This run leaves a view as it is because the definitions differ in the quotes of identifiers, which legacy_ignore_quotes ignores", "view", current.name.RawString())
		return undecidedView
	}
	if g.config.DisableDdlTransaction && desired.viewType != "MATERIALIZED VIEW" {
		slog.Warn("This run leaves a view as it is because without a transaction, there would be no view if the desired query failed", "view", current.name.RawString())
		return undecidedView
	}
	if g.config.PostgresIsSameMaterializedView == nil {
		return differentView
	}
	query := parser.MaterializedViewQuery(desired.statement, parser.ParserModePostgres)
	_, stored, err := g.config.PostgresIsSameMaterializedView(current.name, query, g.changesReadBy(desired))
	if err == nil {
		return g.storeAs(desired, stored)
	}
	return differentView
}

// addsWhatIsRead reports whether this run adds or changes anything that a view may read
func (g *Generator) addsWhatIsRead(view *View) bool {
	changes := g.changesReadBy(view)
	if slices.ContainsFunc(changes.Tables, func(change database.TableChange) bool {
		return change.NewName != "" || len(change.RenamedColumns) > 0 || len(change.AddedColumns) > 0
	}) {
		return true
	}
	_, literals := parser.SplitLiterals(view.statement, parser.ParserModePostgres)
	return slices.ContainsFunc(g.desiredTables, func(table *Table) bool {
		return hasName(view.statement, table.name) && g.findTableByName(g.currentTables, table.name) == nil
	}) || slices.ContainsFunc(g.desiredViews, func(other *View) bool {
		if other == view || !hasName(view.statement, other.name) {
			return false
		}
		current := g.findViewByName(g.currentViews, other.name)
		return current == nil || !g.areSameViews(current, other) || !g.areSameViewDefinitions(current, other)
	}) || slices.ContainsFunc(g.desiredFunctions, func(function *Function) bool {
		if !hasName(view.statement, function.name) {
			return false
		}
		current := g.findReplaceTargetFunction(function)
		return current == nil || !g.areSameFunctionDefinition(current, function)
	}) || slices.ContainsFunc(g.desiredDomains, func(domain *Domain) bool {
		return hasName(view.statement, domain.name) && g.findDomainByName(g.currentDomains, domain.name) == nil
	}) || slices.ContainsFunc(g.desiredTypes, func(typ *Type) bool {
		current := g.findType(g.currentTypes, typ)
		if current == nil {
			return hasName(view.statement, typ.name)
		}
		return slices.ContainsFunc(typ.enumValues, func(value EnumValue) bool {
			return slices.Contains(literals, value.value) && !containsEnumValue(current.enumValues, value.value)
		})
	}) || slices.ContainsFunc(g.desiredExtensions, func(extension *Extension) bool {
		return g.findExtensionByName(g.currentExtensions, extension.extension.Name) == nil
	})
}

// changesReadBy returns the changes of this run to the types, and to the tables that a view reads
func (g *Generator) changesReadBy(view *View) database.SchemaChanges {
	storedName := func(name Ident) string {
		if name.Quoted || g.legacyIgnoreQuotes {
			return name.Name // The run quotes every name in the legacy mode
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
		for _, column := range getSortedColumns(current.columns) {
			if g.config.EnableDrop && g.isDroppedColumn(desired, column.name) {
				change.DroppedColumns = append(change.DroppedColumns, column.name.Name)
			}
		}
		if change.NewName != "" || len(change.RenamedColumns) > 0 || len(change.AddedColumns) > 0 || len(change.DroppedColumns) > 0 {
			changes.Tables = append(changes.Tables, change)
		}
	}
	return changes
}

// recreateView returns the statements that create a dropped view again. If it is restored, the view also
// gets back what the current one has and the desired schema does not have.
func (g *Generator) recreateView(current, desired *View, restored bool) []statement {
	create := g.createView(*desired, false)
	owner, hasOwner := g.restoreViewOwner(desired)
	if !restored || g.config.PostgresViewAttributes == nil {
		statements := g.createFilledView(desired, create, nil, false)
		if hasOwner {
			statements = append(statements, owner)
		}
		return statements
	}
	if g.config.EnableDrop {
		g.restoredViews[g.viewKey(desired)] = true
		if g.config.PostgresOnRecreatedView != nil {
			g.config.PostgresOnRecreatedView(desired.name)
		}
	}
	attributes, err := g.config.PostgresViewAttributes(current.name)
	if err != nil {
		slog.Warn("The owner, the options and the privileges of a view that is created again are not restored", "view", current.name.RawString(), "reason", err)
	}

	plan := g.buildPostgresIndexMatchPlan(nil, current.indexes, g.findViewByName(g.desiredViews, desired.name).indexes)
	for i, index := range plan.desired {
		if currentIndex := plan.desiredToCurrent[i]; currentIndex >= 0 && index.name.IsEmpty() {
			g.restoredIndexNames[g.viewKey(desired)] = append(g.restoredIndexNames[g.viewKey(desired)], plan.current[currentIndex])
		}
	}

	name := g.escapeQualifiedName(desired.name)
	alter := "ALTER " + desired.viewType + " " + name
	var restoration []statement
	if attributes.TakesFromOwner {
		restoration = append(restoration, rawStatement(fmt.Sprintf("GRANT ALL ON TABLE %s TO CURRENT_USER", name)))
	}
	for _, grantee := range attributes.DefaultGrantees {
		restoration = append(restoration, rawStatement(fmt.Sprintf("REVOKE ALL ON TABLE %s FROM %s", name, g.escapeGrantee(grantee))))
	}
	// The files of a view are written with the options that it has when it is filled
	setsOptions := false
	if current.viewType == desired.viewType {
		for option, value := range util.CanonicalMapIter(attributes.Options) {
			if !setsOption(desired.statement, option) {
				setsOptions = true
				restoration = append(restoration, rawStatement(fmt.Sprintf("%s SET (%s = %s)", alter, option, StringConstant(value))))
			}
		}
		if attributes.Tablespace != "" {
			restoration = append(restoration, rawStatement(alter+" SET TABLESPACE "+g.forceEscapeSQLName(attributes.Tablespace)))
		}
	}
	// target_tables and skip_tables leave the indexes of a view out, but not the view
	hidesIndexes := skipTables([]string{current.name.RawString()}, g.config)
	if hidesIndexes && current.viewType == desired.viewType {
		for _, index := range attributes.Indexes {
			restoration = append(restoration, rawStatement(index))
		}
	}
	columns := g.outputColumns(desired)
	for _, part := range attributes.Parts {
		lacksColumn := columns != nil && slices.ContainsFunc(part.Columns, func(name string) bool {
			return !slices.ContainsFunc(columns, func(column string) bool { return strings.EqualFold(column, name) })
		})
		switch {
		case hidesIndexes && part.IsAssignment(): // The definition of the index has it
		case lacksColumn || current.viewType != desired.viewType && !part.AnyKind || part.Grantee != "" && g.isRevoked(part.Grantee) || !hidesIndexes && g.hasDesiredComment(desired.name, part):
		case part.Index != "" && !hidesIndexes:
			key := g.viewKey(&View{name: QualifiedName{Schema: desired.name.Schema, Name: database.NewIdentWithQuoteDetected(part.Index)}})
			g.restoredIndexParts[key] = append(g.restoredIndexParts[key], part)
		default:
			restoration = append(restoration, rawStatement(part.Statement))
		}
	}
	if !hasOwner && attributes.Owner != "" {
		owner, hasOwner = viewOwnerStatement{d: g.dialect, viewType: desired.viewType, name: desired.name, owner: attributes.Owner}, true
	}
	if hasOwner {
		restoration = append(restoration, owner)
	}
	if len(attributes.OwnerLacks) > 0 {
		role := "CURRENT_USER"
		if hasOwner {
			role = g.escapeGrantee(owner.owner)
		}
		restoration = append(restoration, rawStatement(fmt.Sprintf("REVOKE %s ON TABLE %s FROM %s", strings.Join(attributes.OwnerLacks, ", "), name, role)))
	}
	for _, grant := range attributes.Grants {
		privileges := g.unmanagedPrivileges(desired, grant)
		if len(privileges) == 0 {
			continue
		}
		sql := fmt.Sprintf("GRANT %s ON TABLE %s TO %s", strings.Join(privileges, ", "), name, g.escapeGrantee(grant.Grantee))
		if grant.WithGrantOption {
			sql += " WITH GRANT OPTION"
		}
		restoration = append(restoration, rawStatement(sql))
	}

	// Row level security may hide rows from the owner, as whom REFRESH runs the query
	return g.createFilledView(desired, create, restoration, attributes.Owner != "" || setsOptions)
}

// hasDesiredComment reports whether a part of a view is a comment for which the desired schema has another
func (g *Generator) hasDesiredComment(view QualifiedName, part database.ViewPart) bool {
	comment := &parser.Comment{ObjectType: "OBJECT_COLUMN"}
	name := view
	switch {
	case !part.IsComment:
		return false
	case part.Index != "":
		comment.ObjectType = "OBJECT_INDEX"
		name.Name = database.NewIdentWithQuoteDetected(part.Index)
	case len(part.Columns) == 0:
		return false
	}
	if !name.Schema.IsEmpty() {
		comment.Object = append(comment.Object, name.Schema)
	}
	comment.Object = append(comment.Object, name.Name)
	for _, column := range part.Columns {
		comment.Object = append(comment.Object, database.NewIdentWithQuoteDetected(column))
	}
	return g.findCommentByObject(g.desiredComments, comment) != nil
}

func (g *Generator) escapeGrantee(grantee string) string {
	if grantee == "PUBLIC" {
		return grantee
	}
	return g.forceEscapeSQLName(grantee)
}

// isRevoked reports whether a role keeps only the privileges that the desired schema grants
func (g *Generator) isRevoked(grantee string) bool {
	return isManagedGrantee(g.config, grantee) && (g.config.ManagePrivileges == nil || ruleAllowsDrop(*g.config.ManagePrivileges, grantee))
}

// unmanagedPrivileges returns the privileges on a view that the desired schema neither grants nor may revoke
func (g *Generator) unmanagedPrivileges(view *View, grant database.ViewGrant) []string {
	// The export leaves out the others, such as MAINTAIN
	isTablePrivilege := func(privilege string) bool { return slices.Contains(postgresTablePrivilegeList, privilege) }
	if !isManagedGrantee(g.config, grant.Grantee) {
		return grant.Privileges
	}
	if g.isRevoked(grant.Grantee) {
		return slices.DeleteFunc(slices.Clone(grant.Privileges), isTablePrivilege)
	}
	return slices.DeleteFunc(slices.Clone(grant.Privileges), func(privilege string) bool {
		return isTablePrivilege(privilege) && slices.ContainsFunc(g.desiredPrivileges, func(desired *GrantPrivilege) bool {
			return g.qualifiedNamesEqual(desired.tableName, view.name) && slices.Contains(desired.grantees, grant.Grantee) && (desired.withGrantOption || !grant.WithGrantOption) &&
				slices.ContainsFunc(desired.privileges, func(granted Privilege) bool {
					return len(granted.Columns) == 0 && (granted.Name == privilege || granted.Name == "ALL")
				})
		})
	})
}

// refreshViews returns the statements that fill the views at this point, if they are not filled late
func (g *Generator) refreshViews(views ...*View) []statement {
	var statements []statement
	for _, view := range views {
		statements = append(statements, rawStatement("REFRESH MATERIALIZED VIEW "+g.escapeQualifiedName(view.name)))
	}
	if g.fillsViewsLate {
		g.lateFills = append(g.lateFills, statements...)
		return nil
	}
	return statements
}

// createFilledView returns the statement that creates a view, and those to run after it. The materialized
// views without data that the query of a materialized view with data reads are filled first, as
// PostgreSQL refuses to read them otherwise. If this run creates one of them, that is after its creation.
// With byRefresh, REFRESH fills the view after the other statements.
func (g *Generator) createFilledView(view *View, create statement, after []statement, byRefresh bool) []statement {
	statements := append([]statement{create}, after...)
	if g.mode != GeneratorModePostgres || view.viewType != "MATERIALIZED VIEW" {
		return statements
	}
	// Without --enable-drop, what this run creates again stays as it is
	if g.config.EnableDrop {
		g.filledViews[g.viewKey(view)] = true
	}
	if view.withNoData && !g.fillsForReader(view) {
		return statements
	}
	fills := g.refreshViews(g.findEmptySources(view)...)
	if view.withNoData {
		statements = append(statements, g.refreshViews(view)...)
	} else if byRefresh || g.fillsViewsLate {
		statements[0] = inputStatement{statement: parser.WithNoData(create.Render(), parser.ParserModePostgres)}
		statements = append(statements, g.refreshViews(view)...)
	}
	return append(fills, statements...)
}

// findMaterializedSources returns the desired materialized views whose data the query of a view reads: itself
// or through plain views, but not through the data of another materialized view
func (g *Generator) findMaterializedSources(view *View) []*View {
	if sources, ok := g.materializedSources[g.viewKey(view)]; ok {
		return sources
	}
	if g.desiredViewDependencies == nil {
		g.desiredViewDependencies = g.viewDependencies(g.desiredViews)
	}
	var sources []*View
	visited := map[string]bool{}
	var visit func(key string)
	visit = func(key string) {
		for _, dep := range g.desiredViewDependencies[key] {
			i := slices.IndexFunc(g.desiredViews, func(other *View) bool { return g.viewKey(other) == dep })
			if i < 0 || visited[dep] {
				continue
			}
			visited[dep] = true
			if source := g.desiredViews[i]; source.viewType == "MATERIALIZED VIEW" {
				sources = append(sources, source)
			} else {
				visit(dep)
			}
		}
	}
	visit(g.viewKey(view))
	g.materializedSources[g.viewKey(view)] = sources
	return sources
}

// findEmptySources returns the views to fill before one that reads them, in this order
func (g *Generator) findEmptySources(view *View) []*View {
	var empty []*View
	for _, source := range g.findMaterializedSources(view) {
		if key := g.viewKey(source); !g.filledViews[key] && g.config.PostgresIsUnpopulated != nil && g.config.PostgresIsUnpopulated(source.name) {
			g.filledViews[key] = true
			empty = append(append(empty, g.findEmptySources(source)...), source)
		}
	}
	return empty
}

// fillsForReader reports whether a view that is created without data needs it for one created after it
func (g *Generator) fillsForReader(view *View) bool {
	key := g.viewKey(view)
	if fills, ok := g.fillsForReaders[key]; ok {
		return fills
	}
	g.fillsForReaders[key] = false // Views whose names differ only in what legacy_ignore_quotes ignores may seem to read each other
	g.fillsForReaders[key] = slices.ContainsFunc(g.desiredViews, func(reader *View) bool {
		if reader.viewType != "MATERIALIZED VIEW" || g.qualifiedNamesEqual(reader.name, view.name) || !slices.ContainsFunc(g.findMaterializedSources(reader), func(source *View) bool {
			return g.qualifiedNamesEqual(source.name, view.name)
		}) {
			return false
		}
		current := g.findViewByName(g.currentViews, reader.name)
		isCreated := current == nil || g.config.EnableDrop && !g.areSameViews(current, reader)
		return isCreated && (!reader.withNoData || g.fillsForReader(reader))
	})
	return g.fillsForReaders[key]
}

// isDroppedColumn reports whether this run drops a column of the current table
func (g *Generator) isDroppedColumn(desired *Table, column Ident) bool {
	return g.findColumnByName(desired.columns, column) == nil && !slices.ContainsFunc(getSortedColumns(desired.columns), func(other *Column) bool {
		return !other.renamedFrom.IsEmpty() && g.identsEqual(other.renamedFrom, column)
	})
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
			if g.isDroppedColumn(desired, column.name) && g.viewReadsColumn(view, current.name, column.name) {
				return true
			}
		}
		return false
	})
}

// setsOption reports whether the statement of a view or an index sets a storage option, such as fillfactor
// or toast.autovacuum_enabled
func setsOption(sql, option string) bool {
	return slices.Contains(parser.StorageOptions(sql, parser.ParserModePostgres), strings.ToLower(option))
}

// withRestoredName gives an index that has no name the one that it has on the view that is created again
func (g *Generator) withRestoredName(desired *CreateIndex) *CreateIndex {
	key := g.viewKey(&View{name: desired.tableName})
	i := slices.IndexFunc(g.restoredIndexNames[key], func(current Index) bool { return g.areSameIndexes(nil, current, desired.index) })
	if !desired.index.name.IsEmpty() || i < 0 {
		return desired
	}
	named := *desired
	named.index.name = g.restoredIndexNames[key][i].name
	named.statement = parser.WithIndexName(desired.statement, g.escapeSQLIdent(named.index.name), parser.ParserModePostgres)
	g.restoredIndexNames[key] = slices.Delete(g.restoredIndexNames[key], i, i+1)
	return &named
}

// restoreIndex adds what an index has on the view that is created again to the statements that end with its
// creation, if any, unless it has the option itself. PostgreSQL applies most options only when it builds an index.
func (g *Generator) restoreIndex(desired *CreateIndex, statements []statement) []statement {
	if len(statements) == 0 {
		return nil
	}
	create := statements[len(statements)-1].Render()
	var after []statement
	for _, part := range g.restoredIndexParts[g.viewKey(&View{name: QualifiedName{Schema: desired.tableName.Schema, Name: desired.index.name}})] {
		switch {
		case part.Option != "" && setsOption(desired.statement, part.Option):
		case part.IsAssignment():
			create = parser.WithIndexOption(create, part.Statement, parser.ParserModePostgres)
		default:
			after = append(after, rawStatement(part.Statement))
		}
	}
	return slices.Concat(statements[:len(statements)-1], []statement{inputStatement{statement: create}}, after)
}

// CheckReadable returns an error if the next run could not read the current schema with the definition of
// a view in it. One statement may have another parser read all of the schema. The parsers panic on some
// definitions, which the next run could not read either.
func CheckReadable(mode GeneratorMode, sqlParser database.Parser, currentSQL, viewType, definition, defaultSchema string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the parser panicked: %v", r)
		}
	}()
	statement := "CREATE " + viewType + " sqldef_definition AS " + strings.TrimSuffix(definition, ";")
	_, err = ParseDDLs(mode, sqlParser, currentSQL+"\n;\n"+statement+";", defaultSchema)
	return err
}

// storeAs decides whether a view can get the definition that PostgreSQL makes of the desired query
func (g *Generator) storeAs(desired *View, stored database.StoredQuery) viewComparison {
	if err := CheckReadable(g.mode, g.sqlParser, g.currentSQL, desired.viewType, stored.Definition, g.defaultSchema); err != nil {
		slog.Warn("This run leaves a view as it is because psqldef could not read the definition that PostgreSQL would give it, and would fail from the next run on",
			"view", desired.name.RawString(), "reason", err)
		return heldView
	}
	g.storedColumns[g.viewKey(desired)] = stored.Columns
	return differentView
}

// outputColumns returns the names of the columns that a desired view has, or nil if they are not known
func (g *Generator) outputColumns(view *View) []string {
	if columns, ok := g.storedColumns[g.viewKey(view)]; ok {
		return columns
	}
	if starsFunction(view.definition) {
		return nil
	}
	columns := extractSelectOutputColumns(view.definition, normalizeViewDefinition(view.definition, g.mode, g.createTableLookup()), g.mode)
	if columns == nil {
		return nil
	}
	return util.TransformSlice(columns, func(column Ident) string { return column.Name })
}

// starsFunction reports whether a * in a query may stand for the columns of a function, which only the
// database knows
func starsFunction(stmt parser.SelectStatement) bool {
	switch stmt := unwrapParenSelect(stmt).(type) {
	case *parser.Select:
		return hasStarExpr(stmt.SelectExprs) && slices.ContainsFunc(stmt.From, fromFunction)
	case *parser.Union:
		return starsFunction(stmt.Left)
	}
	return false
}

func fromFunction(expr parser.TableExpr) bool {
	switch expr := expr.(type) {
	case *parser.AliasedTableExpr:
		switch source := expr.Expr.(type) {
		case *parser.FuncExpr:
			return true
		case *parser.Subquery:
			return starsFunction(source.Select)
		}
	case *parser.JoinTableExpr:
		return fromFunction(expr.LeftExpr) || fromFunction(expr.RightExpr)
	case *parser.ParenTableExpr:
		return slices.ContainsFunc(expr.Exprs, fromFunction)
	}
	return false
}

// OnlySetsLimits reports whether --before-apply only sets parameters that change neither what the current
// schema is nor what the statements of the run make of it
func OnlySetsLimits(beforeApply string) bool {
	return !slices.ContainsFunc(parser.SetParameters(beforeApply, parser.ParserModePostgres), func(parameter string) bool {
		return !strings.HasSuffix(parameter, "_timeout") && !strings.HasSuffix(parameter, "_mem") && !strings.HasSuffix(parameter, "_workers") &&
			parameter != "application_name" && parameter != "client_min_messages"
	})
}
