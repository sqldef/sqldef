package schema

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

func (g *Generator) sqliteRenameRequiresCopy(from, to Column) bool {
	return !g.haveSameDataType(from, to) ||
		!g.areSameDefaultValue(from.defaultDef, to.defaultDef, to.typeName) ||
		g.notNull(from) != g.notNull(to)
}

// A name must resolve against the table as it exists when SQLite parses the
// expression. Only RENAME COLUMN rewrites references in existing expressions.
type sqliteScope map[string]*Column

func sqliteColumns(table *Table) sqliteScope {
	names := make(sqliteScope)
	if table != nil {
		for _, col := range util.CanonicalMapIter(table.columns) {
			names[parser.FoldASCII(col.name.Name)] = col
		}
	}
	return names
}

type sqliteColumnPlan struct {
	before, after sqliteScope
	indexes       []Index
	source        map[*Column]*Column // desired column to its current counterpart
	moves         map[string]*Column  // old name to the column that replaces it
	copies        map[*Column]bool    // true for ADD/UPDATE/DROP
}

func (g *Generator) sqliteGeneratedColumns(current, desired *Table, columns []*Column) ([]*Column, error) {
	if !slices.ContainsFunc(columns, func(c *Column) bool { return c.generated != nil }) {
		return columns, nil
	}

	plan := sqliteColumnPlan{
		before: sqliteColumns(current),
		after:  sqliteColumns(desired),
		source: make(map[*Column]*Column),
		moves:  make(map[string]*Column),
		copies: make(map[*Column]bool),
	}
	if current != nil {
		plan.indexes = current.indexes
	}
	// Resolve the whole table first: generated columns can precede their inputs.
	for _, col := range columns {
		if current == nil || (col.generated == nil && col.renamedFrom.IsEmpty()) {
			continue
		}
		same, source, err := g.matchColumn(current, desired, col)
		if err != nil {
			return nil, err
		}
		if source == nil {
			plan.source[col] = same
			continue
		}
		old := parser.FoldASCII(source.name.Name)
		if other := plan.moves[old]; other != nil {
			return nil, fmt.Errorf("cannot rename column '%s' to both '%s' and '%s'", source.name.Name, other.name.Name, col.name.Name)
		}
		if (source.generated == nil) != (col.generated == nil) {
			return nil, fmt.Errorf("cannot change the generated status of %q.%q during a rename. Rebuild the SQLite table manually", desired.name.RawString(), col.name.Name)
		}
		plan.moves[old], plan.source[col] = col, source
		if g.sqliteRenameRequiresCopy(*source, *col) {
			plan.copies[col] = true
		} else {
			// The old spelling still binds in the current schema, but its
			// identity for comparison is the name SQLite will write.
			plan.before[old] = col
		}
	}

	deps := make(map[string][]string)
	for _, col := range columns {
		if col.generated == nil {
			continue
		}
		inputs, err := plan.dependencies(desired.name.RawString(), col, g.config.EnableDrop)
		if err != nil {
			return nil, err
		}
		if len(inputs) != 0 {
			deps[col.name.Name] = inputs
		}
	}
	if len(deps) == 0 {
		return columns, nil
	}
	ordered := topologicalSort(columns, deps, func(col *Column) string { return col.name.Name })
	if len(ordered) != len(columns) {
		return nil, fmt.Errorf("circular generated column dependency in SQLite table %q", desired.name.RawString())
	}
	return ordered, nil
}

func (p sqliteColumnPlan) dependencies(table string, col *Column, enableDrop bool) ([]string, error) {
	want, names, err := p.after.bind(col.generated.exprAST)
	if err != nil {
		return nil, fmt.Errorf("cannot bind generated column %q.%q: %w", table, col.name.Name, err)
	}
	// A rename or a dependent ADD cannot turn a regular input into a generated
	// one (or vice versa). Checking only new expressions misses renamed dependents.
	for _, name := range names {
		old, dep := p.before[name], p.after[name]
		if old != nil && dep != nil && (old.generated == nil) != (dep.generated == nil) {
			return nil, fmt.Errorf("cannot bind generated column %q.%q through unsupported conversion of column %q", table, col.name.Name, dep.name.Name)
		}
	}
	if old := p.source[col]; old != nil {
		if old.generated == nil {
			return nil, nil
		}
		have, refs, err := p.before.bind(old.generated.exprAST)
		// ADD can capture an existing double-quoted string, even if the
		// desired expression spells that same string with single quotes.
		captured := slices.ContainsFunc(refs, func(name string) bool {
			next := p.after[name]
			return p.before[name] == nil && next != nil && (p.source[next] == nil || p.copies[next])
		})
		if err != nil || captured || !reflect.DeepEqual(have, want) {
			return nil, fmt.Errorf("cannot change the generated column expression for %q.%q in place. Rebuild the SQLite table manually", table, col.name.Name)
		}
		if p.copies[col] {
			return nil, fmt.Errorf("cannot copy into generated column %q.%q. Rebuild the SQLite table manually", table, col.name.Name)
		}
		return nil, nil
	}

	var deps []string
	for _, name := range names {
		dep, old := p.after[name], p.before[name]
		if dep == nil {
			// A literal in the target may still be a real column now.
			if old == nil {
				continue
			}
			dep = p.moves[name]
		} else if old != nil {
			continue
		}
		if dep == nil || (p.copies[dep] && (!enableDrop || p.indexed(p.source[dep]))) {
			return nil, fmt.Errorf("cannot safely bind %q in generated column %q.%q before removing the old column", name, table, col.name.Name)
		}
		deps = append(deps, dep.name.Name)
	}
	return deps, nil
}

// A copy drops the old column before the index changes are applied.
func (p sqliteColumnPlan) indexed(source *Column) bool {
	name := parser.FoldASCII(source.name.Name)
	uses := func(expr parser.Expr) bool {
		_, refs, _ := p.before.bind(expr)
		return slices.Contains(refs, name)
	}
	for _, idx := range p.indexes {
		if idx.where != nil && uses(idx.where) {
			return true
		}
		for _, key := range idx.columns {
			if uses(key.columnExpr) {
				return true
			}
		}
	}
	return false
}

// bind returns a normalized copy and every name whose presence or absence
// matters, including names SQLite interprets as strings or boolean constants.
func (scope sqliteScope) bind(expr parser.Expr) (parser.Expr, []string, error) {
	var names []string
	var err error
	resolve := func(name string) *parser.ColName {
		key := parser.FoldASCII(name)
		names = append(names, key)
		col := scope[key]
		if col == nil {
			return nil
		}
		return &parser.ColName{Name: parser.NewIdent(parser.FoldASCII(col.name.Name), false)}
	}

	var normalize func(parser.Expr) parser.Expr
	normalize = func(expr parser.Expr) parser.Expr {
		switch e := expr.(type) {
		case *parser.ColName:
			if !e.Qualifier.IsEmpty() {
				err = fmt.Errorf("qualified column references are not allowed")
				return e
			}
			if col := resolve(e.Name.Name); col != nil {
				return col
			}
			if parser.SQLiteDoubleQuoted(e) {
				return parser.NewStrVal(e.Name.Name)
			}
			err = fmt.Errorf("no such column: %s", e.Name.Name)
			return e
		case parser.BoolVal:
			if col := resolve(parser.String(e)); col != nil {
				return col
			}
			return e
		case *parser.IsExpr:
			// The grammar stores the right operand of IS TRUE/FALSE in the operator.
			switch e.Operator {
			case parser.IsTrueStr, parser.IsNotTrueStr, parser.IsFalseStr, parser.IsNotFalseStr:
				name := "true"
				if e.Operator == parser.IsFalseStr || e.Operator == parser.IsNotFalseStr {
					name = "false"
				}
				if col := resolve(name); col != nil {
					op := "is"
					if e.Operator == parser.IsNotTrueStr || e.Operator == parser.IsNotFalseStr {
						op = "is not"
					}
					return &parser.ComparisonExpr{Left: normalize(e.Expr), Operator: op, Right: col}
				}
			}
		case *parser.ParenExpr:
			switch inner := unwrapParenExpr(e).(type) {
			case *parser.ColName, *parser.SQLVal, parser.BoolVal:
				return normalize(inner)
			}
		case *parser.CollateExpr:
			collate := *e
			collate.Charset = parser.FoldASCII(e.Charset)
			expr = &collate
		case *parser.FuncExpr:
			fn := *e
			fn.Name = parser.NewIdent(parser.FoldASCII(e.Name.Name), false)
			expr = &fn
		}
		return mapChildExprs(expr, normalize)
	}
	tree := normalize(unwrapParenExpr(expr))
	return tree, names, err
}
