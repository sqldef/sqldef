package schema

import (
	"cmp"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sqldef/sqldef/v3/database"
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

// sequenceArgument returns the sequence that a call of a sequence function names.
func sequenceArgument(call *parser.FuncExpr) (QualifiedName, bool) {
	switch strings.ToLower(call.Name.Name) {
	case "nextval", "currval", "setval":
	default:
		return QualifiedName{}, false
	}
	if len(call.Exprs) == 0 {
		return QualifiedName{}, false
	}
	arg, ok := call.Exprs[0].(*parser.AliasedExpr)
	if !ok {
		return QualifiedName{}, false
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
		return QualifiedName{}, false
	}
	return parseRegclass(val.Val), true
}

// sequencesIn returns the sequences that the calls anywhere under an AST value name.
func sequencesIn(node any) []QualifiedName {
	var sequences []QualifiedName
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		if call, ok := v.Interface().(*parser.FuncExpr); ok {
			if sequence, ok := sequenceArgument(call); ok {
				sequences = append(sequences, sequence)
			}
		}
		visitChildren(v, visit)
	}
	visit(reflect.ValueOf(node))
	return sequences
}

func sequencesInDefault(def *DefaultDefinition) []QualifiedName {
	if def == nil {
		return nil
	}
	return sequencesIn(def.expression)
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

// serialSequence returns the sequence that serial creates for a column.
func serialSequence(table QualifiedName, column Ident) QualifiedName {
	fold := func(ident Ident) string {
		if ident.Quoted {
			return ident.Name
		}
		return parser.FoldASCII(ident.Name)
	}
	return QualifiedName{Schema: table.Schema, Name: database.NewIdentWithQuoteDetected(SerialSequenceName(fold(table.Name), fold(column)))}
}

// asSerial reads an integer column that defaults to a sequence as the serial type of its width.
func (g *Generator) asSerial(column Column) (Column, QualifiedName, bool) {
	if column.defaultDef == nil || column.array {
		return column, QualifiedName{}, false
	}
	call, ok := column.defaultDef.expression.(*parser.FuncExpr)
	if !ok || !strings.EqualFold(call.Name.Name, "nextval") {
		return column, QualifiedName{}, false
	}
	sequence, ok := sequenceArgument(call)
	if !ok {
		return column, QualifiedName{}, false
	}
	for _, serial := range postgresSerialsByWidth {
		if g.haveSameDataType(column, Column{typeName: postgresSerialTypes[serial]}) {
			column.typeName = serial
			column.typeIdent = parser.NewIdent(serial, false)
			column.defaultDef = nil
			return column, sequence, true
		}
	}
	return column, QualifiedName{}, false
}

// alignSerial makes a serial column comparable with one written as an integer type and a
// DEFAULT nextval(). The export folds a column into serial only when it owns the sequence that
// serial would create, but a schema that says serial accepts whichever sequence the column has.
// The returned sequence is the one the current column draws from.
func (g *Generator) alignSerial(table QualifiedName, current, desired Column) (_, _ Column, sequence QualifiedName) {
	if !isPostgresSerialType(current.typeName) {
		if isPostgresSerialType(desired.typeName) {
			if serial, sequence, ok := g.asSerial(current); ok {
				return serial, desired, sequence
			}
		}
		return current, desired, QualifiedName{}
	}
	sequence = g.currentSerialSequence(table, current.name)
	if isPostgresSerialType(desired.typeName) || desired.defaultDef == nil {
		return current, desired, sequence
	}
	if serial, desiredSequence, ok := g.asSerial(desired); ok && g.qualifiedNamesEqual(desiredSequence, sequence) {
		// serial implies NOT NULL when it is not written, but the export writes it, and an
		// integer type does not imply it.
		return withExplicitNotNull(current), withExplicitNotNull(serial), sequence
	}
	current.typeName = getSerialUnderlyingType(current.typeName)
	current.typeIdent = parser.NewIdent(current.typeName, false)
	return current, desired, sequence
}

func withExplicitNotNull(column Column) Column {
	if column.notNull == nil {
		nullable := false
		column.notNull = &nullable
	}
	return column
}

func isWiderSerial(a, b string) bool {
	width := func(serial string) int {
		return slices.Index(postgresSerialsByWidth, strings.ToLower(serial))
	}
	return width(a) > width(b)
}

// appendSerialTypeChange changes the width of a serial column and of its sequence. The type that
// CREATE SEQUENCE declares wins over the width of the column. Another column may draw from a
// sequence serial did not name, so that one is only widened.
func (g *Generator) appendSerialTypeChange(ddls []statement, currentTable *Table, current Column, table QualifiedName, desired Column, sequence QualifiedName) []statement {
	if strings.EqualFold(current.typeName, desired.typeName) {
		return ddls
	}
	underlyingType := getSerialUnderlyingType(desired.typeName)
	change := []statement{g.alterTable(table, alterColumnTypeAction{column: desired, serialType: underlyingType})}

	declaredType := ""
	if declared := g.findSequenceByName(g.desiredSequences, sequence); declared != nil {
		declaredType = declared.options.Type
	}
	sequenceType := cmp.Or(declaredType, underlyingType)
	alter := declaredType == "" && isWiderSerial(desired.typeName, current.typeName) && g.managesSequence(sequence)
	if alter || g.isSerialSequence(sequence) {
		change = append(change, alterSequenceStatement{d: g.dialect, sequence: sequence, options: []string{"AS " + sequenceType}})
	}
	return g.appendColumnTypeChange(ddls, currentTable.name, current.name, change...)
}

func (g *Generator) managesSequence(sequence QualifiedName) bool {
	return g.config.ManageSequences == nil || isManagedSequence(g.config, g.defaultSchema, sequence.Schema.Name, sequence.Name.Name)
}

// sequenceUser is something that needs a sequence: a column, or else a view or a domain.
type sequenceUser struct {
	sequence QualifiedName
	table    QualifiedName
	column   Ident
	serial   bool // the column is written as serial, which creates the sequence
	view     *View
	domain   *Domain
	managed  bool // false when the configuration leaves the user out of the current schema
}

func collectSequenceUsers(ddls []DDL, mode GeneratorMode) []sequenceUser {
	if mode != GeneratorModePostgres {
		return nil
	}
	var users []sequenceUser
	for _, ddl := range ddls {
		switch ddl := ddl.(type) {
		case *CreateTable:
			for _, column := range getSortedColumns(ddl.table.columns) {
				if isPostgresSerialType(column.typeName) {
					users = append(users, sequenceUser{sequence: serialSequence(ddl.table.name, column.name), table: ddl.table.name, column: column.name, serial: true})
				}
				for _, sequence := range sequencesInDefault(column.defaultDef) {
					users = append(users, sequenceUser{sequence: sequence, table: ddl.table.name, column: column.name})
				}
			}
		case *View:
			for _, sequence := range sequencesIn(ddl.definition) {
				users = append(users, sequenceUser{sequence: sequence, view: ddl})
			}
		case *Domain:
			for _, sequence := range sequencesInDefault(ddl.defaultValue) {
				users = append(users, sequenceUser{sequence: sequence, domain: ddl})
			}
		}
	}
	return users
}

func (g *Generator) isManagedSequenceUser(user sequenceUser) bool {
	switch {
	case user.view != nil:
		return g.findViewByName(g.currentViews, user.view.name) != nil
	case user.domain != nil:
		return g.findDomainByName(g.currentDomains, user.domain.name) != nil
	default:
		return g.findTableByName(g.currentTables, user.table) != nil
	}
}

func (g *Generator) isSerialSequence(sequence QualifiedName) bool {
	return slices.ContainsFunc(g.sequenceUsers, func(user sequenceUser) bool {
		return user.serial && g.qualifiedNamesEqual(user.sequence, sequence)
	})
}

// currentSerialSequence returns the sequence of a serial column of the current schema. A table
// renamed in this run is given by its new name, but its sequence keeps the old one.
func (g *Generator) currentSerialSequence(table QualifiedName, column Ident) QualifiedName {
	names := []QualifiedName{table}
	if desired := g.findTableByName(g.desiredTables, table); desired != nil && !desired.renamedFrom.IsEmpty() {
		names = append(names, g.normalizeOldObjectName(desired.renamedFrom, table))
	}
	for _, name := range names {
		for _, user := range g.sequenceUsers {
			if user.serial && g.qualifiedNamesEqual(user.table, name) && g.identsEqual(user.column, column) {
				return user.sequence
			}
		}
	}
	return serialSequence(table, column)
}

// sequenceDropDependencies adds, for each dropped table with a serial column, the dropped tables
// that draw from its sequence, because PostgreSQL refuses to drop it before them.
func (g *Generator) sequenceDropDependencies(dropped map[string]*Table, dependencies map[string][]string) {
	for _, owner := range g.sequenceUsers {
		ownerName := owner.table.RawString()
		if !owner.serial || dropped[ownerName] == nil {
			continue
		}
		for _, user := range g.sequenceUsers {
			userName := user.table.RawString()
			if !user.serial && userName != ownerName && dropped[userName] != nil && g.qualifiedNamesEqual(user.sequence, owner.sequence) {
				dependencies[ownerName] = append(dependencies[ownerName], userName)
			}
		}
	}
}

func (g *Generator) isPrivilegeOnDroppedSequence(priv *GrantPrivilege) bool {
	return priv.objectType == "SEQUENCE" && slices.ContainsFunc(g.droppedSequences, func(name QualifiedName) bool {
		return g.qualifiedNamesEqual(priv.tableName, name)
	})
}

// obsoleteSequences returns the sequences of the current schema that the desired schema does not
// declare, including those that serial columns leave behind when they move to another one.
func (g *Generator) obsoleteSequences() []QualifiedName {
	var obsolete []QualifiedName
	for _, sequence := range g.currentSequences {
		if g.findSequenceByName(g.desiredSequences, sequence.name) == nil {
			obsolete = append(obsolete, sequence.name)
		}
	}
	for _, user := range g.sequenceUsers {
		if !user.serial || !user.managed || !g.managesSequence(user.sequence) || g.findSequenceByName(g.desiredSequences, user.sequence) != nil {
			continue
		}
		if column := g.findDesiredSequenceUser(user); column != nil && column.defaultDef != nil {
			obsolete = append(obsolete, user.sequence)
		}
	}
	return obsolete
}

// dropSequence returns the DROP of a sequence the desired schema does not declare, or nil while
// something still needs it.
func (g *Generator) dropSequence(sequence QualifiedName) statement {
	for _, user := range g.desiredSequenceUsers {
		if !user.serial && g.qualifiedNamesEqual(user.sequence, sequence) {
			return nil
		}
	}
	drop := dropObjectStatement{d: g.dialect, kind: "SEQUENCE", name: sequence}
	for _, user := range g.sequenceUsers {
		if !g.qualifiedNamesEqual(user.sequence, sequence) {
			continue
		}
		if !user.managed {
			return nil
		}
		var gone bool
		switch {
		case user.view != nil:
			gone = g.findViewByName(g.desiredViews, user.view.name) == nil
		case user.domain != nil:
			gone = g.findDomainByName(g.desiredDomains, user.domain.name) == nil
		default:
			column := g.findDesiredSequenceUser(user)
			if column != nil && isPostgresSerialType(column.typeName) {
				return nil
			}
			gone = column == nil
			// The column takes the sequence with it when it owns it.
			drop.ifExists = drop.ifExists || gone
		}
		if gone && !g.config.EnableDrop {
			return nil
		}
	}
	return drop
}

// losesOwner reports whether this run drops a column that may own the sequence, which PostgreSQL
// would drop along with the column.
func (g *Generator) losesOwner(sequence QualifiedName) bool {
	return g.config.EnableDrop && slices.ContainsFunc(g.sequenceUsers, func(user sequenceUser) bool {
		return user.view == nil && user.domain == nil && user.managed &&
			g.qualifiedNamesEqual(user.sequence, sequence) && g.findDesiredSequenceUser(user) == nil
	})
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
