package schema

import (
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

// normalizeIdentKey returns a normalized string representation of an Ident
// for use as a map key in dependency graphs. This ensures that identifiers
// which refer to the same database object produce the same key.
//
// When legacyIgnoreQuotes is true, all identifiers are normalized to lowercase
// for case-insensitive matching (backward compatible behavior).
//
// When legacyIgnoreQuotes is false, behavior per database:
//   - PostgreSQL: Unquoted fold to lowercase, quoted preserve case
//   - MySQL: Respects mysqlLowerCaseTableNames (0=case-sensitive, 1/2=case-insensitive)
//   - MSSQL/SQLite3: Always case-insensitive (fold all to lowercase)
func normalizeIdentKey(ident Ident, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) string {
	// Legacy mode: case-insensitive matching for all databases
	if legacyIgnoreQuotes {
		return strings.ToLower(ident.Name)
	}

	switch mode {
	case GeneratorModePostgres:
		if ident.Quoted {
			return ident.Name
		}
		return strings.ToLower(ident.Name)
	case GeneratorModeMysql:
		if mysqlLowerCaseTableNames == 0 {
			// Case-sensitive: preserve case
			return ident.Name
		}
		// Case-insensitive (1 or 2): fold to lowercase
		return strings.ToLower(ident.Name)
	default:
		// MSSQL/SQLite3: always case-insensitive
		return strings.ToLower(ident.Name)
	}
}

// normalizeNameKey returns a normalized string representation of a
// QualifiedName for use as a map key in dependency graphs.
func normalizeNameKey(name QualifiedName, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) string {
	schema := name.Schema.Name
	if schema == "" {
		schema = defaultSchema
	} else {
		schema = normalizeIdentKey(name.Schema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
	}

	tableName := normalizeIdentKey(name.Name, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)

	if schema != "" {
		return schema + "." + tableName
	}
	return tableName
}

// isReachable reports whether to is from itself or can be reached from it along the edges.
func isReachable(edges map[string][]string, from, to string) bool {
	visited := map[string]bool{from: true}
	stack := []string{from}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if node == to {
			return true
		}
		for _, next := range edges[node] {
			if !visited[next] {
				visited[next] = true
				stack = append(stack, next)
			}
		}
	}
	return false
}

// topologicalSort performs a stable topological sort on items based on their dependencies
// using Kahn's algorithm (BFS-based). It returns the sorted items in dependency order,
// or an empty slice if a circular dependency is detected.
//
// The algorithm is stable: when multiple items have no dependencies between them
// (independent items), they are output in their original input order. This ensures
// deterministic and predictable output.
//
// Time complexity: O(V + E) where V is the number of items and E is the number of dependencies.
func topologicalSort[T any](items []T, dependencies map[string][]string, getID func(T) string) []T {
	// Build item map and track original indices for stable sorting
	itemMap := make(map[string]T)
	itemIndices := make(map[string]int)
	inDegree := make(map[string]int)
	dependents := make(map[string][]string)

	for i, item := range items {
		id := getID(item)
		itemMap[id] = item
		itemIndices[id] = i
		inDegree[id] = 0
		dependents[id] = []string{}
	}

	// Calculate in-degrees (number of dependencies each item has)
	// and build reverse dependency map (dependents) for efficiency
	// Use items order (not map iteration) for deterministic behavior
	for _, item := range items {
		id := getID(item)
		for _, dep := range dependencies[id] {
			if _, exists := itemMap[dep]; exists {
				inDegree[id]++
				dependents[dep] = append(dependents[dep], id)
			}
		}
	}

	// Priority queue: nodes with zero in-degree, maintained in sorted order by original index
	// Using a simple slice here; items are kept sorted by original index for stable output
	type queueItem struct {
		id    string
		index int
	}
	var queue []queueItem

	// Initialize queue with all nodes that have no dependencies
	for _, item := range items {
		id := getID(item)
		if inDegree[id] == 0 {
			queue = append(queue, queueItem{id, itemIndices[id]})
		}
	}

	// Sort initial queue by original index to ensure stable output
	sort.Slice(queue, func(i, j int) bool {
		return queue[i].index < queue[j].index
	})

	var sorted []T

	for len(queue) > 0 {
		// Process node with smallest original index (maintains input order for independent items)
		curr := queue[0]
		queue = queue[1:]

		sorted = append(sorted, itemMap[curr.id])

		// Reduce in-degree for all items that depend on curr
		for _, dependentID := range dependents[curr.id] {
			inDegree[dependentID]--
			if inDegree[dependentID] == 0 {
				// This item is now ready (all its dependencies have been processed)
				// Insert into queue maintaining sorted order by original index
				newItem := queueItem{dependentID, itemIndices[dependentID]}

				// Binary search to find insertion position
				pos := sort.Search(len(queue), func(i int) bool {
					return queue[i].index > newItem.index
				})

				// Insert at position while maintaining order
				queue = append(queue[:pos], append([]queueItem{newItem}, queue[pos:]...)...)
			}
		}
	}

	// Check if all nodes were processed (if not, there's a circular dependency)
	if len(sorted) != len(items) {
		return []T{} // Circular dependency detected
	}

	return sorted
}

// SortTablesByDependencies sorts CREATE TYPE/DOMAIN/FUNCTION/TABLE/VIEW DDLs
// by a unified dependency graph, ensuring objects are created in the correct
// order (dependencies before dependents). CREATE EXTENSION/SCHEMA stay at the
// front (no inbound edges from sorted kinds) and other DDLs stay at the tail.
//
// Edges harvested:
//   - Table -> Table (foreign keys)
//   - Table -> Function (column DEFAULT / CHECK / generated expressions)
//   - Table -> Type/Domain (column type references)
//   - Domain -> Function (Domain CHECK expressions)
//   - Domain -> Type/Domain (Domain underlying data type)
//   - Function -> Type/Domain (argument and return types)
//   - View -> Table/View (SELECT body)
func SortTablesByDependencies(ddls []DDL, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) []DDL {
	var createExtensions []*Extension
	var createSchemas []*Schema
	// createSequences are the sequences a column can reference in its DEFAULT nextval(),
	// so they are replayed right after the schemas and before any table.
	var createSequences []*CreateSequence
	var createTypes []*Type
	var createDomains []*Domain
	var createFunctions []*Function
	var createTables []*CreateTable
	var views []*View
	var otherDDLs []DDL

	for _, ddl := range ddls {
		if ext, ok := ddl.(*Extension); ok {
			createExtensions = append(createExtensions, ext)
		} else if schema, ok := ddl.(*Schema); ok {
			createSchemas = append(createSchemas, schema)
		} else if seq, ok := ddl.(*CreateSequence); ok {
			createSequences = append(createSequences, seq)
		} else if typ, ok := ddl.(*Type); ok {
			createTypes = append(createTypes, typ)
		} else if domain, ok := ddl.(*Domain); ok {
			createDomains = append(createDomains, domain)
		} else if fn, ok := ddl.(*Function); ok {
			createFunctions = append(createFunctions, fn)
		} else if ct, ok := ddl.(*CreateTable); ok {
			createTables = append(createTables, ct)
		} else if view, ok := ddl.(*View); ok {
			views = append(views, view)
		} else {
			otherDDLs = append(otherDDLs, ddl)
		}
	}

	normalize := func(name QualifiedName) string {
		return normalizeNameKey(name, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
	}

	typeKeys := make([]string, len(createTypes))
	knownTypes := make(map[string]bool, len(createTypes))
	for i, t := range createTypes {
		typeKeys[i] = normalize(t.name)
		knownTypes[typeKeys[i]] = true
	}
	domainKeys := make([]string, len(createDomains))
	knownDomains := make(map[string]bool, len(createDomains))
	for i, d := range createDomains {
		domainKeys[i] = normalize(d.name)
		knownDomains[domainKeys[i]] = true
	}
	functionKeys := make([]string, len(createFunctions))
	knownFunctions := make(map[string]bool, len(createFunctions))
	for i, fn := range createFunctions {
		functionKeys[i] = normalize(fn.name)
		knownFunctions[functionKeys[i]] = true
	}
	tableKeys := make([]string, len(createTables))
	knownTables := make(map[string]bool, len(createTables))
	for i, ct := range createTables {
		tableKeys[i] = normalize(ct.table.name)
		knownTables[tableKeys[i]] = true
	}
	viewKeys := make([]string, len(views))
	knownViews := make(map[string]bool, len(views))
	for i, v := range views {
		viewKeys[i] = normalize(v.name)
		knownViews[viewKeys[i]] = true
	}

	// resolvableObjects gates the expensive column/expression walks: when no
	// types/domains/functions exist (typical for MySQL/SQLite and many plain
	// PostgreSQL schemas), every edge harvested below would resolve to nothing.
	hasResolvableTypes := len(knownTypes)+len(knownDomains) > 0
	hasResolvableFunctions := len(knownFunctions) > 0

	dependencies := make(map[string][]string)

	appendFunctionDeps := func(deps []string, expr parser.Expr, ownKey string) []string {
		if !hasResolvableFunctions {
			return deps
		}
		for _, dep := range extractFunctionCallNames(expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) {
			if dep != ownKey {
				deps = append(deps, dep)
			}
		}
		return deps
	}

	appendTypeDep := func(deps []string, typeName, ownKey string) []string {
		if !hasResolvableTypes {
			return deps
		}
		if depKey, ok := resolveTypeReference(typeName, knownTypes, knownDomains, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames); ok && depKey != ownKey {
			deps = append(deps, depKey)
		}
		return deps
	}

	for i, fn := range createFunctions {
		key := functionKeys[i]
		deps := dependencies[key]
		for _, arg := range fn.args {
			deps = appendTypeDep(deps, arg.typ, key)
		}
		deps = appendTypeDep(deps, fn.returnType, key)
		dependencies[key] = deps
	}

	for i, d := range createDomains {
		key := domainKeys[i]
		deps := dependencies[key]
		deps = appendTypeDep(deps, d.dataType, key)
		for _, c := range d.constraints {
			deps = appendFunctionDeps(deps, c.expression, key)
		}
		dependencies[key] = deps
	}

	tableReferences := make(map[string][]string)
	for i, ct := range createTables {
		for _, fk := range ct.table.foreignKeys {
			tableReferences[tableKeys[i]] = append(tableReferences[tableKeys[i]], normalize(fk.referenceTableName))
		}
	}

	for i, ct := range createTables {
		key := tableKeys[i]
		deps := dependencies[key]

		for _, refKey := range tableReferences[key] {
			// Tables that reference each other have no order, and must not keep the others from having one
			if refKey != "" && !isReachable(tableReferences, refKey, key) {
				deps = append(deps, refKey)
			}
		}

		if hasResolvableTypes || hasResolvableFunctions {
			for _, col := range ct.table.columns {
				deps = appendTypeDep(deps, col.typeName, key)
				if col.defaultDef != nil {
					deps = appendFunctionDeps(deps, col.defaultDef.expression, key)
				}
				if col.check != nil {
					deps = appendFunctionDeps(deps, col.check.definition, key)
				}
				if col.generated != nil {
					deps = appendFunctionDeps(deps, col.generated.exprAST, key)
				}
			}
			for _, chk := range ct.table.checks {
				deps = appendFunctionDeps(deps, chk.definition, key)
			}
			for _, idx := range ct.table.indexes {
				if idx.where != nil {
					deps = appendFunctionDeps(deps, idx.where, key)
				}
			}
		}

		dependencies[key] = deps
	}

	for i, view := range views {
		key := viewKeys[i]
		rawDeps := extractViewDependencies(view.definition, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
		deps := dependencies[key]
		for _, dep := range rawDeps {
			if dep == key {
				continue
			}
			if knownTables[dep] || knownViews[dep] {
				deps = append(deps, dep)
			}
		}
		dependencies[key] = deps
	}

	// A serial column creates its sequence with its table, so whatever names that sequence comes
	// after the table.
	withoutSequences := maps.Clone(dependencies)
	sequenceUsers := collectSequenceUsers(ddls, mode)
	serialSequences := make(map[string]string)
	for _, user := range sequenceUsers {
		if user.serial {
			serialSequences[normalize(user.sequence)] = normalize(user.table)
		}
	}
	for _, user := range sequenceUsers {
		key := normalize(user.table)
		if user.view != nil {
			key = normalize(user.view.name)
		} else if user.domain != nil {
			key = normalize(user.domain.name)
		}
		if owner, ok := serialSequences[normalize(user.sequence)]; ok && owner != key {
			dependencies[key] = append(slices.Clone(dependencies[key]), owner)
		}
	}

	// sortItems is arranged in fixed-bucket order (types -> domains -> functions
	// -> tables -> views) so the topological sort's stable tie-breaking falls
	// back to that order for independent items, and so does the cycle fallback.
	sortItems := make([]DDL, 0, len(createTypes)+len(createDomains)+len(createFunctions)+len(createTables)+len(views))
	itemKeys := make(map[DDL]string, cap(sortItems))
	for i, t := range createTypes {
		sortItems = append(sortItems, t)
		itemKeys[DDL(t)] = typeKeys[i]
	}
	for i, d := range createDomains {
		sortItems = append(sortItems, d)
		itemKeys[DDL(d)] = domainKeys[i]
	}
	for i, fn := range createFunctions {
		sortItems = append(sortItems, fn)
		itemKeys[DDL(fn)] = functionKeys[i]
	}
	for i, ct := range createTables {
		sortItems = append(sortItems, ct)
		itemKeys[DDL(ct)] = tableKeys[i]
	}
	for i, v := range views {
		sortItems = append(sortItems, v)
		itemKeys[DDL(v)] = viewKeys[i]
	}

	// Multiple items can share a dependency key: overloaded PostgreSQL functions
	// have the same name but different argument types. topologicalSort keys nodes
	// by id, so passing duplicates would collapse them (one representative wins
	// and gets replayed, the others dropped). Sort one representative per key,
	// then expand each back to all its items in their original order.
	reps := make([]DDL, 0, len(sortItems))
	groups := make(map[string][]DDL, len(sortItems))
	for _, item := range sortItems {
		key := itemKeys[item]
		if _, seen := groups[key]; !seen {
			reps = append(reps, item)
		}
		groups[key] = append(groups[key], item)
	}

	sortedReps := topologicalSort(reps, dependencies, func(d DDL) string { return itemKeys[d] })
	if len(sortedReps) == 0 {
		// A sequence and a foreign key can depend on each other
		sortedReps = topologicalSort(reps, withoutSequences, func(d DDL) string { return itemKeys[d] })
	}
	if len(sortedReps) == 0 {
		sortedReps = reps
	}

	sorted := make([]DDL, 0, len(sortItems))
	for _, rep := range sortedReps {
		sorted = append(sorted, groups[itemKeys[rep]]...)
	}

	var result []DDL
	for _, ext := range createExtensions {
		result = append(result, ext)
	}
	for _, schema := range createSchemas {
		result = append(result, schema)
	}
	for _, sequence := range createSequences {
		result = append(result, sequence)
	}
	result = append(result, sorted...)
	result = append(result, otherDDLs...)

	return result
}

// resolveTypeReference resolves a type-name string (possibly schema-qualified)
// to a normalized dependency-graph key, returning (key, true) only if the
// reference matches an entry in knownTypes or knownDomains. PostgreSQL only:
// the other engines do not surface user-defined TYPE/DOMAIN.
func resolveTypeReference(typeName string, knownTypes, knownDomains map[string]bool, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) (string, bool) {
	if mode != GeneratorModePostgres {
		return "", false
	}
	typeName = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(typeName), "[]"))
	if typeName == "" {
		return "", false
	}
	schema, name := splitTableName(typeName, defaultSchema)
	key := normalizeNameKey(
		QualifiedName{Schema: Ident{Name: schema}, Name: Ident{Name: name}},
		defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames,
	)
	if knownTypes[key] || knownDomains[key] {
		return key, true
	}
	return "", false
}

// extractFunctionCallNames walks an expression and returns the normalized
// names of every function call that matches an entry in knownFunctions.
func extractFunctionCallNames(expr parser.Expr, knownFunctions map[string]bool, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) []string {
	if expr == nil || len(knownFunctions) == 0 {
		return nil
	}
	deps := make(map[string]bool)
	walkExprForFunctionCalls(expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	var result []string
	for dep := range util.CanonicalMapIter(deps) {
		result = append(result, dep)
	}
	return result
}

func walkExprForFunctionCalls(expr parser.Expr, knownFunctions map[string]bool, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int, deps map[string]bool) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *parser.AndExpr:
		walkExprForFunctionCalls(e.Left, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.Right, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.OrExpr:
		walkExprForFunctionCalls(e.Left, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.Right, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.ConcatExpr:
		walkExprForFunctionCalls(e.Left, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.Right, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.NotExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.ParenExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.ComparisonExpr:
		walkExprForFunctionCalls(e.Left, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.Right, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.RangeCond:
		walkExprForFunctionCalls(e.Left, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.From, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.To, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.IsExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.BinaryExpr:
		walkExprForFunctionCalls(e.Left, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.Right, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.UnaryExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.IntervalExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.TypedLiteral:
		walkExprForFunctionCalls(e.Value, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.CollateExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.AtTimeZoneExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		walkExprForFunctionCalls(e.Zone, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.CastExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.ConvertExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.CaseExpr:
		walkExprForFunctionCalls(e.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		for _, when := range e.Whens {
			walkExprForFunctionCalls(when.Cond, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
			walkExprForFunctionCalls(when.Val, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		}
		walkExprForFunctionCalls(e.Else, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
	case *parser.FuncExpr:
		key := normalizeNameKey(QualifiedName{Schema: e.Qualifier, Name: e.Name}, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
		if knownFunctions[key] {
			deps[key] = true
		}
		for _, arg := range e.Exprs {
			if alias, ok := arg.(*parser.AliasedExpr); ok {
				walkExprForFunctionCalls(alias.Expr, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
			}
		}
	case *parser.FuncCallExpr:
		key := normalizeNameKey(QualifiedName{Name: e.Name}, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
		if knownFunctions[key] {
			deps[key] = true
		}
		for _, arg := range e.Exprs {
			walkExprForFunctionCalls(arg, knownFunctions, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames, deps)
		}
	}
}

// extractViewDependencies extracts all table/view names that a view depends on
// by walking the SelectStatement AST and collecting the relations it selects from,
// including those in subqueries anywhere in the statement.
// Returns normalized names suitable for use as dependency graph keys.
func extractViewDependencies(stmt parser.SelectStatement, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) []string {
	e := dependencyExtractor{defaultSchema: defaultSchema, mode: mode, legacyIgnoreQuotes: legacyIgnoreQuotes, mysqlLowerCaseTableNames: mysqlLowerCaseTableNames, deps: map[string]bool{}}
	e.visit(reflect.ValueOf(stmt), nil)

	// Convert map to slice in deterministic order
	var result []string
	for dep := range util.CanonicalMapIter(e.deps) {
		result = append(result, dep)
	}
	return result
}

type dependencyExtractor struct {
	defaultSchema            string
	mode                     GeneratorMode
	legacyIgnoreQuotes       bool
	mysqlLowerCaseTableNames int
	deps                     map[string]bool
}

// visit collects the relations under an AST value. ctes holds the keys of the CTE names in scope,
// which an unqualified name refers to instead of a relation.
func (e *dependencyExtractor) visit(v reflect.Value, ctes map[string]bool) {
	v = unwrapInterface(v)
	if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
		return
	}
	switch node := v.Interface().(type) {
	case *parser.Select:
		if node.With != nil {
			withoutWith := *node
			withoutWith.With = nil
			e.visitWith(node.With, reflect.ValueOf(withoutWith), ctes)
			return
		}
	case *parser.Union:
		if node.With != nil {
			withoutWith := *node
			withoutWith.With = nil
			e.visitWith(node.With, reflect.ValueOf(withoutWith), ctes)
			return
		}
	case *parser.AliasedTableExpr:
		if name, ok := node.Expr.(parser.TableName); ok && (!name.Schema.IsEmpty() || !ctes[e.identKey(name.Name)]) {
			e.deps[e.relationKey(name)] = true
		}
	}
	visitChildren(v, func(child reflect.Value) { e.visit(child, ctes) })
}

// visitWith visits the CTEs of a WITH clause and the query they are in
func (e *dependencyExtractor) visitWith(with *parser.With, query reflect.Value, ctes map[string]bool) {
	scope := maps.Clone(ctes)
	if scope == nil {
		scope = map[string]bool{}
	}
	if with.Recursive {
		for _, cte := range with.CTEs {
			scope[e.identKey(cte.Name)] = true
		}
	}
	// A CTE is in scope in the CTEs after it and in the main query
	for _, cte := range with.CTEs {
		e.visit(reflect.ValueOf(cte.Definition), scope)
		scope[e.identKey(cte.Name)] = true
	}
	visitChildren(query, func(child reflect.Value) { e.visit(child, scope) })
}

func (e *dependencyExtractor) identKey(ident parser.Ident) string {
	return normalizeIdentKey(ident, e.mode, e.legacyIgnoreQuotes, e.mysqlLowerCaseTableNames)
}

func (e *dependencyExtractor) relationKey(name parser.TableName) string {
	schema := e.defaultSchema
	if !name.Schema.IsEmpty() {
		schema = e.identKey(name.Schema)
	}
	if schema == "" {
		return e.identKey(name.Name)
	}
	return schema + "." + e.identKey(name.Name)
}
