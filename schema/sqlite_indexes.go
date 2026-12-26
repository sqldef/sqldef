package schema

import (
	"fmt"
	"maps"
	"reflect"

	"github.com/sqldef/sqldef/v3/parser"
)

func sqliteColumnNames(table *Table) map[string]bool {
	names := make(map[string]bool, len(table.columns))
	for _, col := range table.columns {
		names[parser.FoldASCII(col.name.Name)] = true
	}
	return names
}

// Resolve both sides before mergeTable combines their columns. Adding a column
// can turn a string into a column reference without updating the stored keys.
// Conversely, RENAME COLUMN rewrites existing references, while the old name
// in the desired index can now denote a string. Recreate either kind of index.
func (g *Generator) dropSQLiteReboundIndexes(targets map[*Table]*Table) ([]statement, error) {
	var drops []statement
	for _, current := range g.currentTables {
		desired := targets[current]
		if desired == nil || len(current.indexes) == 0 {
			continue
		}
		before, after := sqliteColumnNames(current), sqliteColumnNames(desired)
		if maps.Equal(before, after) {
			continue
		}
		literals := make(map[string]string)
		for _, want := range desired.indexes {
			if name := sqliteReboundName(want, after, before); name != "" {
				old := g.findIndexByName(current.indexes, want.name)
				if old == nil && !want.renamedFrom.IsEmpty() {
					old = g.findIndexByName(current.indexes, want.renamedFrom)
				}
				if old != nil {
					literals[old.name.Name] = name
				}
			}
		}
		kept := current.indexes[:0]
		for _, index := range current.indexes {
			name := sqliteReboundName(index, before, after)
			literal := literals[index.name.Name]
			if name == "" && literal == "" {
				kept = append(kept, index)
				continue
			}
			drop := g.generateDropIndex(current.name, index.name, index.constraint)
			if heldBack(g.config, drop) {
				if name == "" {
					return nil, fmt.Errorf("sqlite3def cannot change index %q on table %q from a column reference to the string %q without rebuilding it. Use --enable-drop to drop the index first",
						index.name.Name, current.name.RawString(), literal)
				}
				return nil, fmt.Errorf("sqlite3def cannot add column %q to table %q because index %q would read the column instead of a string literal. Use --enable-drop to drop the index first",
					name, current.name.RawString(), index.name.Name)
			}
			drops = append(drops, drop)
		}
		current.indexes = kept
	}
	return drops, nil
}

// Find a double-quoted string in this index that binds to a column in the other schema.
func sqliteReboundName(index Index, own, other map[string]bool) string {
	var name string
	var visit func(reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if name != "" || !v.IsValid() {
			return
		}
		if col, ok := v.Interface().(*parser.ColName); ok {
			if col != nil && col.Name.Quoted && col.Qualifier.IsEmpty() {
				key := parser.FoldASCII(col.Name.Name)
				if !own[key] && other[key] {
					name = col.Name.Name
				}
			}
			return
		}
		visitChildren(v, visit)
	}
	for _, col := range index.columns {
		visit(reflect.ValueOf(col.columnExpr))
	}
	visit(reflect.ValueOf(index.where))
	return name
}
