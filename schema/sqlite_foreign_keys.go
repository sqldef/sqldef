package schema

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/util"
)

// A change of type, default or nullability takes the column-copy path. Only
// a native RENAME COLUMN updates references to the column in SQLite.
func (g *Generator) sqliteCanRenameColumn(current, desired Column) bool {
	return g.haveSameDataType(current, desired) &&
		g.areSameDefaultValue(current.defaultDef, desired.defaultDef, desired.typeName) &&
		g.notNull(current) == g.notNull(desired)
}

// Match tables before simulating any DDL. An existing target takes precedence
// over its historical rename annotation. Two claims on the same source are ambiguous.
func (g *Generator) sqliteTableTargets() map[*Table]*Table {
	targets := make(map[*Table]*Table)
	for _, desired := range g.desiredTables {
		current := g.findTableByName(g.currentTables, desired.name)
		if current == nil && !desired.renamedFrom.IsEmpty() {
			old := g.normalizeOldObjectName(desired.renamedFrom, desired.name)
			current = g.findTableByName(g.currentTables, old)
		}
		if current != nil {
			if _, claimed := targets[current]; claimed {
				targets[current] = nil
			} else {
				targets[current] = desired
			}
		}
	}
	return targets
}

func (g *Generator) sqliteColumnRenames(targets map[*Table]*Table) map[*Column]Ident {
	renames := make(map[*Column]Ident)
	for _, current := range g.currentTables {
		desired := targets[current]
		if desired == nil {
			continue
		}
		for _, col := range util.CanonicalMapIter(desired.columns) {
			if col.renamedFrom.IsEmpty() || g.findColumnByName(current.columns, col.name) != nil {
				continue
			}
			old := g.findColumnByName(current.columns, col.renamedFrom)
			if old == nil {
				continue
			}
			if _, claimed := renames[old]; claimed || g.findColumnByName(desired.columns, old.name) != nil ||
				!g.sqliteCanRenameColumn(*old, *col) {
				// Do not pair this column under either name.
				renames[old] = Ident{}
			} else {
				renames[old] = col.name
			}
		}
	}
	return renames
}

func (g *Generator) checkSQLiteForeignKeyActions(targets map[*Table]*Table) error {
	if !slices.ContainsFunc(g.desiredTables, func(t *Table) bool { return len(t.foreignKeys) > 0 }) {
		return nil
	}
	renames := g.sqliteColumnRenames(targets)
	// Resolve each side in its own table. The generator still needs the original
	// slices and names when it plans the renames.
	columns := func(table *Table, names []Ident) []Ident {
		if len(renames) == 0 {
			return names
		}
		result := slices.Clone(names)
		for i, name := range names {
			if to, ok := renames[g.findColumnByName(table.columns, name)]; ok {
				if to.IsEmpty() {
					return nil
				}
				result[i] = to
			}
		}
		return result
	}
	for _, current := range g.currentTables {
		desired := targets[current]
		if desired == nil || len(desired.foreignKeys) == 0 {
			continue
		}
		keys := make([]ForeignKey, 0, len(current.foreignKeys))
		for _, fk := range current.foreignKeys {
			fk.indexColumns = columns(current, fk.indexColumns)
			parent := g.findTableByName(g.currentTables, fk.referenceTableName)
			if target, found := targets[parent]; found {
				if target == nil {
					continue
				}
				fk.referenceTableName = target.name
				fk.referenceColumns = columns(parent, fk.referenceColumns)
			}
			if len(fk.indexColumns) > 0 && len(fk.referenceColumns) > 0 {
				keys = append(keys, fk)
			}
		}
		if err := g.compareSQLiteForeignKeyActions(keys, desired); err != nil {
			return err
		}
	}
	return nil
}

func (g *Generator) compareSQLiteForeignKeyActions(remaining []ForeignKey, desired *Table) error {
	// SQLite allows multiple foreign keys with the same mapping. Cancel unchanged
	// definitions one at a time so reordering them cannot look like an action change.
	var unmatched []ForeignKey
	for _, want := range desired.foreignKeys {
		i := slices.IndexFunc(remaining, func(have ForeignKey) bool {
			return g.identsEqual(have.constraintName, want.constraintName) && g.areSameForeignKeys(have, want)
		})
		if i < 0 {
			unmatched = append(unmatched, want)
		} else {
			remaining = slices.Delete(remaining, i, i+1)
		}
	}

	for _, want := range unmatched {
		have := g.uniqueSQLiteForeignKey(remaining, want)
		if have == nil || g.uniqueSQLiteForeignKey(unmatched, want) == nil {
			continue
		}

		var changes []string
		if old, new := g.normalizeReferenceOption(have.onDelete), g.normalizeReferenceOption(want.onDelete); old != new {
			changes = append(changes, "ON DELETE "+old+" -> "+new)
		}
		if old, new := g.normalizeReferenceOption(have.onUpdate), g.normalizeReferenceOption(want.onUpdate); old != new {
			changes = append(changes, "ON UPDATE "+old+" -> "+new)
		}
		if len(changes) == 0 {
			continue
		}

		name := g.escapeSQLIdent(want.constraintName)
		if want.constraintName.IsEmpty() {
			name = "(" + strings.Join(util.TransformSlice(want.indexColumns, g.escapeSQLIdent), ", ") + ")"
		}
		return fmt.Errorf("sqlite3def cannot automatically change foreign key %s on table %s (%s). Rebuild the table manually",
			name, g.escapeTableName(desired), strings.Join(changes, ", "))
	}
	return nil
}

func (g *Generator) uniqueSQLiteForeignKey(keys []ForeignKey, target ForeignKey) *ForeignKey {
	var match *ForeignKey
	for i, key := range keys {
		if !g.identsEqual(key.constraintName, target.constraintName) || !g.foreignKeysMatchByColumns(key, target) {
			continue
		}
		if match != nil {
			return nil
		}
		match = &keys[i]
	}
	return match
}
