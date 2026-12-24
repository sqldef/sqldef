package schema

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sqldef/sqldef/v3/parser"
)

// SerialSequenceName returns the name PostgreSQL gives the sequence of a serial column on
// that table, which is what `serial` in a schema file asks for.
//
// This mirrors makeObjectName() in PostgreSQL's src/backend/commands/indexcmds.c: the name
// is "<table>_<column>_seq", and when that does not fit in NAMEDATALEN the two names -- not
// the "_seq" label -- are shortened, the longer one first, until it does.
//
// It is needed because the name is part of the schema. A column renamed after it was created
// keeps its sequence under the old column's name, so folding such a column into `serial`
// would drop a name the database still uses, and a GRANT or a DEFAULT written against it
// would break on a database rebuilt from the export.
func SerialSequenceName(table, column string) string {
	const nameDataLen = 64 // NAMEDATALEN in PostgreSQL
	const label = "seq"
	// "_seq", plus the "_" that joins the table and the column.
	overhead := len(label) + 1 + 1
	availChars := nameDataLen - 1 - overhead

	tableChars, columnChars := len(table), len(column)
	for tableChars+columnChars > availChars {
		if tableChars > columnChars {
			tableChars--
		} else {
			columnChars--
		}
	}
	return clipIdentifier(table, tableChars) + "_" + clipIdentifier(column, columnChars) + "_" + label
}

// clipIdentifier cuts s to at most n bytes without splitting a character, the way
// PostgreSQL's pg_mbcliplen does for a multibyte encoding.
func clipIdentifier(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// nextvalSequence returns the sequence a DEFAULT nextval('...') names, as the SQL text in it.
func nextvalSequence(def *DefaultDefinition) (string, bool) {
	if def == nil {
		return "", false
	}
	call, ok := def.expression.(*parser.FuncExpr)
	if !ok || !strings.EqualFold(call.Name.Name, "nextval") || len(call.Exprs) != 1 {
		return "", false
	}
	arg, ok := call.Exprs[0].(*parser.AliasedExpr)
	if !ok {
		return "", false
	}
	expr := arg.Expr
	for {
		if cast, ok := expr.(*parser.CastExpr); ok {
			expr = cast.Expr
		} else if paren, ok := expr.(*parser.ParenExpr); ok {
			expr = paren.Expr
		} else {
			break
		}
	}
	val, ok := expr.(*parser.SQLVal)
	if !ok || val.Type != parser.StrVal {
		return "", false
	}
	return val.Val, true
}

// parseRegclass reads the text of a regclass literal, such as public."Seq".
func parseRegclass(text string) QualifiedName {
	var parts []Ident
	var name strings.Builder
	quoted, inQuotes := false, false
	flush := func() {
		part := name.String()
		if !quoted {
			part = strings.ToLower(part)
		}
		parts = append(parts, Ident{Name: part, Quoted: quoted})
		name.Reset()
		quoted = false
	}
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '"' && inQuotes && i+1 < len(text) && text[i+1] == '"':
			name.WriteByte(c)
			i++
		case c == '"':
			inQuotes = !inQuotes
			quoted = true
		case c == '.' && !inQuotes:
			flush()
		default:
			name.WriteByte(c)
		}
	}
	flush()
	qualified := QualifiedName{Name: parts[len(parts)-1]}
	if len(parts) > 1 {
		qualified.Schema = parts[len(parts)-2]
	}
	return qualified
}

// asSerial reads an integer column that defaults to a sequence as the serial type of its width,
// and returns the sequence as the default names it.
func (g *Generator) asSerial(column Column) (Column, string, bool) {
	sequence, ok := nextvalSequence(column.defaultDef)
	if !ok {
		return column, "", false
	}
	for _, serial := range postgresSerialsByWidth {
		integer := Column{typeName: postgresSerialTypes[serial]}
		if !column.array && g.haveSameDataType(column, integer) {
			column.typeName = serial
			column.typeIdent = parser.NewIdent(serial, false)
			column.defaultDef = nil
			return column, sequence, true
		}
	}
	return column, "", false
}

// alignSerial makes a serial column comparable with one written as an integer type and a
// DEFAULT nextval(). The export folds a column into serial only when it owns the sequence that
// serial would create, but a schema that says serial accepts whichever sequence the column has.
// sequence is what the current column draws from when serial did not name it.
func (g *Generator) alignSerial(table QualifiedName, current, desired Column) (_, _ Column, sequence string) {
	if isPostgresSerialType(desired.typeName) {
		if serial, sequence, ok := g.asSerial(current); ok {
			return serial, desired, sequence
		}
	} else if isPostgresSerialType(current.typeName) {
		if serial, sequence, ok := g.asSerial(desired); ok && g.isSerialSequence(parseRegclass(sequence), table, desired.name) {
			// serial implies NOT NULL when it is not written, but the export writes it, and an
			// integer type does not imply it.
			return withExplicitNotNull(current), withExplicitNotNull(serial), ""
		}
	}
	return current, desired, ""
}

func withExplicitNotNull(column Column) Column {
	if column.notNull == nil {
		nullable := false
		column.notNull = &nullable
	}
	return column
}

// isSerialSequence reports whether sequence is the one a serial column creates.
func (g *Generator) isSerialSequence(sequence, table QualifiedName, column Ident) bool {
	return strings.EqualFold(sequence.Name.Name, SerialSequenceName(table.Name.Name, column.Name)) &&
		g.qualifiedNamesEqual(QualifiedName{Schema: sequence.Schema, Name: table.Name}, table)
}

// findSerialSequence reports whether a serial column of the current schema already has this sequence.
func (g *Generator) findSerialSequence(sequence QualifiedName) bool {
	for _, table := range g.currentTables {
		for _, column := range table.columns {
			if isPostgresSerialType(column.typeName) && g.isSerialSequence(sequence, table.name, column.name) {
				return true
			}
		}
	}
	return false
}

func isWiderSerial(a, b string) bool {
	width := func(serial string) int {
		return slices.Index(postgresSerialsByWidth, strings.ToLower(serial))
	}
	return width(a) > width(b)
}

// appendSerialTypeChange changes the width of a serial column and of its sequence. Another column
// may draw from a sequence serial did not name, so that one is only widened.
func (g *Generator) appendSerialTypeChange(ddls []statement, currentTable *Table, current Column, table QualifiedName, desired Column, sequence string) []statement {
	if strings.EqualFold(current.typeName, desired.typeName) {
		return ddls
	}
	underlyingType := getSerialUnderlyingType(desired.typeName)
	change := []statement{g.alterTable(table, alterColumnTypeAction{column: desired, serialType: underlyingType})}
	if sequence == "" || isWiderSerial(desired.typeName, current.typeName) {
		change = append(change, alterSequenceStatement{d: g.dialect, table: table, column: current.name, underlyingType: underlyingType, sequence: sequence})
	}
	return g.appendColumnTypeChange(ddls, currentTable.name, current.name, change...)
}

// sequenceUser is a column of the current schema that draws from a sequence serial did not name.
type sequenceUser struct {
	table    QualifiedName
	column   Ident
	sequence QualifiedName
	managed  bool // false when target_tables or skip_tables leaves the table out
}

func collectSequenceUsers(ddls []DDL) []sequenceUser {
	var users []sequenceUser
	for _, ddl := range ddls {
		create, ok := ddl.(*CreateTable)
		if !ok {
			continue
		}
		for _, column := range getSortedColumns(create.table.columns) {
			if sequence, ok := nextvalSequence(column.defaultDef); ok {
				users = append(users, sequenceUser{table: create.table.name, column: column.name, sequence: parseRegclass(sequence)})
			}
		}
	}
	return users
}

// sequenceUsersFirst moves the tables that draw from the sequence of another table's serial column
// ahead of the rest, because PostgreSQL refuses to drop that other table before them.
func (g *Generator) sequenceUsersFirst(tables []*Table) []*Table {
	usesSerialSequence := func(table *Table) bool {
		return slices.ContainsFunc(g.sequenceUsers, func(user sequenceUser) bool {
			return g.qualifiedNamesEqual(user.table, table.name) && g.findSerialSequence(user.sequence)
		})
	}
	var users, others []*Table
	for _, table := range tables {
		if usesSerialSequence(table) {
			users = append(users, table)
		} else {
			others = append(others, table)
		}
	}
	return append(users, others...)
}

func (g *Generator) isPrivilegeOnDroppedSequence(priv *GrantPrivilege) bool {
	return priv.objectType == "SEQUENCE" && slices.ContainsFunc(g.droppedSequences, func(name QualifiedName) bool {
		return g.qualifiedNamesEqual(priv.tableName, name)
	})
}

// dropSequence returns the DROP of a sequence the desired schema does not declare, or nil while a
// column still draws from it.
func (g *Generator) dropSequence(sequence QualifiedName) statement {
	drop := dropObjectStatement{d: g.dialect, kind: "SEQUENCE", name: sequence}
	for _, user := range g.sequenceUsers {
		if !g.qualifiedNamesEqual(user.sequence, sequence) {
			continue
		}
		if !user.managed {
			return nil
		}
		column := g.findDesiredSequenceUser(user)
		if column == nil {
			if !g.config.EnableDrop {
				return nil
			}
			// The column takes the sequence with it when it owns it.
			drop.ifExists = true
			continue
		}
		if isPostgresSerialType(column.typeName) {
			return nil
		}
		if desired, ok := nextvalSequence(column.defaultDef); ok && g.qualifiedNamesEqual(parseRegclass(desired), sequence) {
			return nil
		}
	}
	return drop
}

func (g *Generator) findDesiredSequenceUser(user sequenceUser) *Column {
	table := g.findTableByName(g.desiredTables, user.table)
	if table == nil {
		for _, desired := range g.desiredTables {
			if !desired.renamedFrom.IsEmpty() && g.qualifiedNamesEqual(g.normalizeOldObjectName(desired.renamedFrom, desired.name), user.table) {
				table = desired
				break
			}
		}
	}
	if table == nil {
		return nil
	}
	for _, column := range getSortedColumns(table.columns) {
		if g.identsEqual(column.name, user.column) || (!column.renamedFrom.IsEmpty() && g.identsEqual(column.renamedFrom, user.column)) {
			return column
		}
	}
	return nil
}

// isCommentOnUndeclaredSequence reports whether a comment is on a sequence that the desired schema
// does not declare. The sequence is dropped with its comment, or left alone with it.
func (g *Generator) isCommentOnUndeclaredSequence(comment *Comment) bool {
	object := comment.comment.Object
	if comment.comment.ObjectType != "OBJECT_SEQUENCE" || len(object) == 0 {
		return false
	}
	name := QualifiedName{Name: object[len(object)-1]}
	if len(object) >= 2 {
		name.Schema = object[len(object)-2]
	}
	return g.findSequenceByName(g.desiredSequences, name) == nil
}
