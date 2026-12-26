package schema

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/sqldef/sqldef/v3/database"
)

// FilterSequenceOwnedBy omits references to tables absent from --export. The diff
// still needs the original dependency to avoid detaching a filtered-out column.
func FilterSequenceOwnedBy(ddls []DDL, config database.GeneratorConfig) []DDL {
	// A retained t cannot stand in for the excluded owner "T".
	config.LegacyIgnoreQuotes = false
	var tables map[string]bool
	return slices.DeleteFunc(ddls, func(ddl DDL) bool {
		binding, ok := ddl.(*SetSequenceOwnedBy)
		if !ok || binding.table.IsEmpty() {
			return false
		}
		if tables == nil {
			tables = createdObjectNames(ddls, config)
		}
		return !tables[normalizeNameKey(binding.table, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)]
	})
}

// A partition follows its parent on both DROP TABLE and DROP COLUMN.
// An ordinary inheritance edge can propagate only the column drop.
type ownerRelation struct {
	name       QualifiedName
	columnOnly bool
}

type sequenceOwner struct {
	binding   *SetSequenceOwnedBy
	relations []ownerRelation
}

func postgresRelationKey(name QualifiedName) [2]string {
	return [2]string{foldedIdentName(name.Schema), foldedIdentName(name.Name)}
}

func (g *Generator) collectSequenceOwners(current []DDL) {
	parents := make(map[[2]string]QualifiedName)
	var inheritedFrom map[[2]string]QualifiedName
	var bindings []*SetSequenceOwnedBy
	if deps := g.config.PostgresSequenceDependencies; deps != nil {
		maps.Copy(parents, deps.PartitionParents)
		inheritedFrom = deps.InheritedFrom
		for _, owner := range deps.Owners {
			bindings = append(bindings, &SetSequenceOwnedBy{sequence: owner.Sequence, table: owner.Table, column: owner.Column})
		}
	}
	for _, ddl := range current {
		switch stmt := ddl.(type) {
		case *CreatePartitionOf:
			parents[postgresRelationKey(stmt.tableName)] = stmt.parentTable
		case *SetSequenceOwnedBy:
			if !stmt.table.IsEmpty() {
				bindings = append(bindings, stmt)
			}
		}
	}
	for _, binding := range bindings {
		relations := []ownerRelation{{name: binding.table}}
		for range len(parents) {
			parent, ok := parents[postgresRelationKey(relations[len(relations)-1].name)]
			if !ok {
				break
			}
			relations = append(relations, ownerRelation{name: parent})
		}
		if parent, ok := inheritedFrom[postgresRelationKey(binding.sequence)]; ok {
			relations = append(relations, ownerRelation{name: parent, columnOnly: true})
		}
		g.sequenceOwners = append(g.sequenceOwners, sequenceOwner{binding: binding, relations: relations})
	}
}

// Legacy ALTER and DROP quote the original spelling, even for unquoted input.
func (d dialect) plannedIdent(id Ident) string {
	if d.legacyIgnoreQuotes {
		return id.Name
	}
	return foldedIdentName(id)
}

func (d dialect) plannedRelation(name QualifiedName) [2]string {
	return [2]string{d.plannedIdent(d.normalizeDefaultSchema(name.Schema)), d.plannedIdent(name.Name)}
}

// Follow the actual plan. Skipped drops are wrapped in skipped, and a prior
// OWNED BY has already released the old column.
func (owner sequenceOwner) dropsColumn(relation ownerRelation, plan []statement) bool {
	key := postgresRelationKey(relation.name)
	column := foldedIdentName(owner.binding.column)
	for _, ddl := range plan {
		switch stmt := ddl.(type) {
		case alterSequenceStatement:
			if stmt.changesBinding && stmt.d.plannedRelation(stmt.sequence) == postgresRelationKey(owner.binding.sequence) {
				return false
			}
		case dropObjectStatement:
			if !relation.columnOnly && stmt.d.plannedRelation(stmt.name) == key &&
				(stmt.kind == "TABLE" || stmt.kind == "VIEW" || stmt.kind == "MATERIALIZED VIEW") {
				return true
			}
		case *alterTableStatement:
			if stmt.d.plannedRelation(stmt.table.name) != key {
				continue
			}
			for _, action := range stmt.actions {
				switch a := action.(type) {
				case renameTableAction:
					key[1] = stmt.d.plannedIdent(a.to)
				case renameColumnAction:
					if stmt.d.plannedIdent(a.from) == column {
						column = stmt.d.plannedIdent(a.to)
					}
				case dropColumnAction:
					if stmt.d.plannedIdent(a.column) == column {
						return true
					}
				}
			}
		}
	}
	return false
}

func (g *Generator) protectSequenceOwners(plan []statement) ([]statement, error) {
	var detach []statement
	for _, owner := range g.sequenceOwners {
		binding := owner.binding
		if !slices.ContainsFunc(owner.relations, func(relation ownerRelation) bool {
			return owner.dropsColumn(relation, plan)
		}) {
			continue
		}
		if g.findSequenceByName(g.currentSequences, binding.sequence) == nil {
			return nil, fmt.Errorf("dropping %s.%s would drop unmanaged sequence %s", binding.table.RawString(), binding.column.Name, binding.sequence.RawString())
		}
		desired := g.findSequenceByName(g.desiredSequences, binding.sequence)
		if desired == nil {
			continue
		}
		if desired.ownedBy != nil {
			return nil, fmt.Errorf("dropping %s.%s would drop sequence %s before its requested OWNED BY can take effect", binding.table.RawString(), binding.column.Name, binding.sequence.RawString())
		}
		detach = append(detach, g.alterSequenceOwnership(binding.sequence, nil))
	}
	if len(detach) == 0 {
		return plan, nil
	}
	return append(detach, plan...), nil
}

func (g *Generator) currentBinding(name QualifiedName) *SetSequenceOwnedBy {
	if current := g.findSequenceByName(g.currentSequences, name); current != nil {
		if current.ownedBy == nil || current.ownedBy.table.IsEmpty() {
			return nil
		}
		return current.ownedBy
	}
	for _, user := range g.sequenceUsers {
		if user.serial && g.sameSequence(name, user.sequence) {
			return &SetSequenceOwnedBy{sequence: name, table: user.table, column: user.column}
		}
	}
	return nil
}

// OWNED BY refers to a specific PostgreSQL relation even in legacy mode.
// A partition or view can retain a binding but cannot accept a new one.
func (g *Generator) sequenceTarget(name QualifiedName, tables []*Table, partitions []*CreatePartitionOf, views []*View) (*Table, bool) {
	table := findTableQuoteAware(tables, name, g.defaultSchema, g.mode, false, 0)
	return table, table != nil ||
		findPartitionOfQuoteAware(partitions, name, g.defaultSchema, g.mode, false, 0) != nil ||
		findViewQuoteAware(views, name, g.defaultSchema, g.mode, false, 0) != nil
}

// sequenceBinding runs before table changes. Detachments precede OWNER TO and drops.
// PostgreSQL can move a dependency in one ALTER once the new column exists, before
// obsolete columns and tables are dropped.
func (g *Generator) sequenceBinding(sequence *CreateSequence) (detach bool, bind statement, err error) {
	want := sequence.ownedBy
	have := g.currentBinding(sequence.name)
	if have != nil {
		if _, managed := g.sequenceTarget(have.table, g.currentTables, g.currentPartitionOfs, g.currentViews); !managed {
			want = nil
		}
	}
	var table *Table
	var declared bool
	if want != nil && !want.table.IsEmpty() {
		table, declared = g.sequenceTarget(want.table, g.desiredTables, g.desiredPartitionOfs, g.desiredViews)
		if !declared && skipTables([]string{foldedQualifiedName(want.table).RawString()}, g.config) {
			want = nil
		}
	}
	if want == nil {
		detach = g.losesOwner(sequence.name)
		if !detach && have != nil && sequence.owner != "" {
			err = g.checkSequenceRole(sequence, have, have.table, g.desiredSequenceTable(have.table))
		}
		return detach, nil, err
	}
	if want.table.IsEmpty() {
		return have != nil, nil, nil
	}
	if declared && table == nil {
		if have != nil && postgresRelationKey(have.table) == postgresRelationKey(want.table) && foldedIdentName(have.column) == foldedIdentName(want.column) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("setting OWNED BY on a partition child or view is not supported: %s", want.statement)
	}
	if table == nil || findColumnQuoteAware(table.columns, want.column, g.mode, false) == nil {
		return false, nil, fmt.Errorf("OWNED BY requires a declared column: %s", want.statement)
	}
	if foldedIdentName(sequence.name.Schema) != foldedIdentName(table.name.Schema) {
		return false, nil, fmt.Errorf("sequence and table must be in the same schema: %s", want.statement)
	}
	name := table.name
	if !table.renamedFrom.IsEmpty() && g.findTableByName(g.currentTables, name) == nil {
		name = g.normalizeOldObjectName(table.renamedFrom, name)
	}
	if err := g.checkSequenceRole(sequence, have, name, table); err != nil {
		return false, nil, err
	}
	if have != nil && postgresRelationKey(have.table) != postgresRelationKey(name) {
		old := g.desiredSequenceTable(have.table)
		detach = sequence.owner != "" || old != nil && old.owner != ""
	} else if have != nil && foldedIdentName(have.column) == foldedIdentName(want.column) {
		return false, nil, nil
	}
	return detach, g.alterSequenceOwnership(sequence.name, want), nil
}

// PostgreSQL transfers the attached sequences with ALTER TABLE ... OWNER TO.
// A serial sequence has no independent OWNER TO in the plan.
func (g *Generator) checkSequenceRole(sequence *CreateSequence, have *SetSequenceOwnedBy, name QualifiedName, table *Table) error {
	var desiredRole string
	if table != nil {
		desiredRole = table.owner
	}
	tableRole := g.relationOwner(name, desiredRole)
	sequenceRole := g.relationOwner(sequence.name, sequence.owner)
	if have != nil && postgresRelationKey(have.table) == postgresRelationKey(name) && sequence.owner == "" {
		return nil
	}
	if g.isSerialSequence(sequence.name) && have != nil && postgresRelationKey(have.table) != postgresRelationKey(name) {
		sequenceRole = g.relationOwner(sequence.name, "")
	}
	if sequenceRole != "" && tableRole != "" && sequenceRole != tableRole {
		return fmt.Errorf("sequence %s and table %s must have the same owner", sequence.name.RawString(), name.RawString())
	}
	return nil
}

// Unquoted input folds even in legacy mode, where the generated ALTER quotes every name.
func foldedQualifiedName(q QualifiedName) QualifiedName {
	q.Schema.Name = foldedIdentName(q.Schema)
	q.Name.Name = foldedIdentName(q.Name)
	return q
}

func (g *Generator) alterSequenceOwnership(name QualifiedName, binding *SetSequenceOwnedBy) statement {
	target := "NONE"
	if binding != nil {
		column := binding.column
		column.Name = foldedIdentName(column)
		target = g.escapeQualifiedName(foldedQualifiedName(binding.table)) + "." + g.escapeSQLIdent(column)
	}
	return alterSequenceStatement{d: g.dialect, sequence: foldedQualifiedName(name), changesBinding: true, options: []string{"OWNED BY " + target}}
}

// The server enforces equal role ownership even when manage.owner is disabled.
func (g *Generator) relationOwner(name QualifiedName, desired string) string {
	key := postgresRelationKey(name)
	current := g.config.PostgresRelationOwners[key]
	if current != "" && !g.config.IsManagedOwner(current) {
		return current
	}
	return cmp.Or(desired, current, g.config.PostgresCurrentUser)
}
