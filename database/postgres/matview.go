package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lib/pq"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

// isSameMaterializedView reports whether PostgreSQL would store the query as the definition that the
// materialized view has
func (d *PostgresDatabase) isSameMaterializedView(view QualifiedName, query string, changes database.SchemaChanges) (same bool, stored database.StoredQuery, err error) {
	same, stored, err = d.compareDefinitions(view, query, changes)
	copyErr, ok := errors.AsType[tableCopyError](err)
	if !ok {
		return same, stored, err
	}
	renames := slices.ContainsFunc(changes.Tables, func(change database.TableChange) bool {
		return change.NewName != "" || len(change.RenamedColumns) > 0
	})
	tables := changes.Tables
	changes.Tables = nil
	same, stored, err = d.compareDefinitions(view, query, changes)
	if renames && errors.Is(err, database.ErrInvalidQuery) || err == nil && !same && mayReadDropped(stored.Definition, tables) {
		// The query may only name what is not renamed yet, or have a * for a column that is dropped
		return false, stored, copyErr
	}
	return same, stored, err
}

// tableCopyError is why temporary tables cannot stand for the changed ones, such as a function that
// takes the row type of a table
type tableCopyError struct{ error }

// mayReadDropped reports whether a query has the name of a column that this run drops
func mayReadDropped(query string, changes []database.TableChange) bool {
	words := parser.Words(query, parser.ParserModePostgres)
	return slices.ContainsFunc(changes, func(change database.TableChange) bool {
		return slices.ContainsFunc(change.DroppedColumns, func(column string) bool { return slices.Contains(words, column) })
	})
}

var errReadsDropped = errors.New("the desired query reads a column that this run drops, so the next run compares them")

// compareDefinitions has PostgreSQL store the query as a temporary view, which is always rolled
// back, and compares the definition it reads back with that of the materialized view.
func (d *PostgresDatabase) compareDefinitions(view QualifiedName, query string, changes database.SchemaChanges) (same bool, stored database.StoredQuery, err error) {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, stored, err
	}
	defer func() { _ = tx.Rollback() }()

	var current string
	if err := tx.QueryRow("SELECT pg_get_viewdef($1::regclass)", quoteQualifiedName(view)).Scan(&current); err != nil {
		return false, stored, err
	}

	var drops []string
	if len(changes.Tables) > 0 {
		for _, change := range changes.Tables {
			if schema := change.Table.Schema.Name; parser.IsUsedAsAlias(current, parser.ParserModePostgres, schema) || parser.IsUsedAsAlias(query, parser.ParserModePostgres, schema) {
				return false, stored, tableCopyError{fmt.Errorf("the query uses the name of the schema %s for something else", schema)}
			}
		}
		if current, drops, err = changeTables(tx, current, changes.Tables); err != nil {
			return false, stored, tableCopyError{err}
		}
		query = readTemporaryTables(query, changes.Tables)
	}

	query, stored, err = storedWithOldNames(tx, query, changes)
	if isInvalidQuery(err) {
		return false, stored, fmt.Errorf("%w: %w", database.ErrInvalidQuery, err)
	}
	if err != nil {
		return false, stored, err
	}
	// The run creates the view before it drops the columns
	readsDropped := false
	if len(drops) > 0 {
		withDropped := stored
		for _, drop := range drops {
			if _, err := tx.Exec(drop); err != nil {
				return false, stored, tableCopyError{err}
			}
		}
		stored, err = storedDefinition(tx, query)
		if err != nil {
			return false, stored, fmt.Errorf("%w: %w", errReadsDropped, err)
		}
		readsDropped = stored.Definition != withDropped.Definition
	}
	desired := stored.Definition
	if desired == current {
		return true, stored, nil
	}
	// PostgreSQL may store a definition it has written, as a dump or an export has it, differently
	// from the query it was written for
	if current, err = settledDefinition(tx, current); isInvalidQuery(err) && len(drops) > 0 {
		// It reads a column that is dropped
	} else if err != nil {
		return false, stored, err
	}
	if desired, err = settledDefinition(tx, desired); err != nil {
		return false, stored, err
	}
	if desired != current && differsInCurrentTime(tx, query, current, desired) {
		return false, stored, errors.New("PostgreSQL stores a literal such as 'now'::timestamptz as the time the view is created; use now() for the time it is refreshed")
	}
	if desired != current && readsDropped {
		return false, stored, errReadsDropped
	}
	return desired == current, stored, nil
}

// changeTables makes the changes in temporary copies of the tables, and returns the definition as
// PostgreSQL has it follow them, with the statements that drop columns, which are left to the caller. The
// tables themselves would have to be locked.
func changeTables(tx *sql.Tx, definition string, changes []database.TableChange) (string, []string, error) {
	var alterations, drops []string
	for _, change := range changes {
		// An unqualified name stands for a temporary table first
		for _, name := range []string{change.Table.Name.Name, cmp.Or(change.NewName, change.Table.Name.Name)} {
			var hidden sql.NullString
			if err := tx.QueryRow("SELECT nullif(to_regclass($1), $2::regclass)::text", pq.QuoteIdentifier(name), quoteQualifiedName(change.Table)).Scan(&hidden); err != nil {
				return "", nil, err
			}
			if hidden.Valid {
				return "", nil, fmt.Errorf("a temporary table would hide %s", hidden.String)
			}
		}
		name := pq.QuoteIdentifier(change.Table.Name.Name)
		// A primary key lets a query select columns that it does not group by
		if _, err := tx.Exec(fmt.Sprintf("CREATE TEMPORARY TABLE %s (LIKE %s INCLUDING INDEXES)", name, quoteQualifiedName(change.Table))); err != nil {
			return "", nil, err
		}
		alter := "ALTER TABLE pg_temp." + name
		for newName, oldName := range util.CanonicalMapIter(change.RenamedColumns) {
			alterations = append(alterations, fmt.Sprintf("%s RENAME COLUMN %s TO %s", alter, pq.QuoteIdentifier(oldName), pq.QuoteIdentifier(newName)))
		}
		for _, column := range change.AddedColumns {
			// A definition that reads the column differs, whatever its type
			alterations = append(alterations, fmt.Sprintf("%s ADD COLUMN %s text", alter, pq.QuoteIdentifier(column)))
		}
		for _, column := range change.DroppedColumns {
			drops = append(drops, fmt.Sprintf("ALTER TABLE pg_temp.%s DROP COLUMN %s CASCADE", pq.QuoteIdentifier(cmp.Or(change.NewName, change.Table.Name.Name)), pq.QuoteIdentifier(column)))
		}
		if change.NewName != "" {
			alterations = append(alterations, fmt.Sprintf("%s RENAME TO %s", alter, pq.QuoteIdentifier(change.NewName)))
		}
	}
	definition = parser.ReplaceQualifiers(definition, parser.ParserModePostgres, "pg_temp", func(schema, name string) bool {
		return slices.ContainsFunc(changes, func(change database.TableChange) bool {
			return change.Table.Schema.Name == schema && change.Table.Name.Name == name
		})
	})
	if _, err := tx.Exec("CREATE TEMPORARY VIEW sqldef_current AS " + definition); err != nil {
		return "", nil, err
	}
	for _, alteration := range alterations {
		if _, err := tx.Exec(alteration); err != nil {
			return "", nil, err
		}
	}
	if err := tx.QueryRow("SELECT pg_get_viewdef('pg_temp.sqldef_current'::regclass)").Scan(&definition); err != nil {
		return "", nil, err
	}
	return definition, drops, nil
}

// readTemporaryTables has a query read the tables that changeTables changed. An unqualified name
// already stands for a temporary table first.
func readTemporaryTables(query string, changes []database.TableChange) string {
	return parser.ReplaceQualifiers(query, parser.ParserModePostgres, "pg_temp", func(schema, name string) bool {
		return slices.ContainsFunc(changes, func(change database.TableChange) bool {
			return change.Table.Schema.Name == schema && cmp.Or(change.NewName, change.Table.Name.Name) == name
		})
	})
}

// storedWithOldNames stores a query with the types and the enum values that PostgreSQL does not find
// by their current names
func storedWithOldNames(tx *sql.Tx, query string, changes database.SchemaChanges) (string, database.StoredQuery, error) {
	untried := map[int][]string{}
	for {
		stored, err := storedDefinition(tx, query)
		if !isInvalidQuery(err) {
			return query, stored, err
		}
		pqErr, _ := errors.AsType[*pq.Error](err)
		position, atoiErr := strconv.Atoi(pqErr.Position)
		if atoiErr != nil {
			return query, stored, err
		}
		// PostgreSQL counts characters, from 1
		characters := []rune(createDefinition + query)
		offset := len(string(characters[:position-1])) - len(createDefinition)
		name, literal, index := parser.NameAt(query, parser.ParserModePostgres, offset)
		if _, ok := untried[index]; !ok {
			if literal {
				untried[index] = changes.OldEnumValues[name]
			} else {
				untried[index] = changes.OldTypeNames[name]
			}
		}
		if len(untried[index]) == 0 {
			return query, stored, err
		}
		replacement := pq.QuoteIdentifier(untried[index][0])
		if literal {
			replacement = pq.QuoteLiteral(untried[index][0])
		}
		untried[index] = untried[index][1:]
		query = parser.ReplaceToken(query, parser.ParserModePostgres, index, replacement)
	}
}

// differsInCurrentTime reports whether definitions may only differ in the time they were stored at,
// which PostgreSQL replaces a literal such as 'now'::timestamptz with
func differsInCurrentTime(tx *sql.Tx, query, current, desired string) bool {
	_, literals := parser.SplitLiterals(query, parser.ParserModePostgres)
	if !slices.ContainsFunc(literals, parser.NamesCurrentTime) {
		return false
	}
	currentRest, currentLiterals := parser.SplitLiterals(current, parser.ParserModePostgres)
	desiredRest, desiredLiterals := parser.SplitLiterals(desired, parser.ParserModePostgres)
	if currentRest != desiredRest {
		return false
	}
	// The literals that differ between definitions stored for two other times hold the time
	var others [2][]string
	for i, time := range [2][2]string{{"2001-01-01", "01:01:01"}, {"2002-02-02", "02:02:02"}} {
		var other string
		stored, err := storedDefinition(tx, parser.ReplaceCurrentTime(query, parser.ParserModePostgres, time[0], time[1]))
		if err == nil {
			other, err = settledDefinition(tx, stored.Definition)
		}
		if err != nil {
			return false
		}
		_, others[i] = parser.SplitLiterals(other, parser.ParserModePostgres)
		if len(others[i]) != len(desiredLiterals) {
			return false
		}
	}
	for i, literal := range desiredLiterals {
		holdsTime := others[0][i] != others[1][i] && !parser.NamesCurrentTime(literal)
		if literal != currentLiterals[i] && !holdsTime {
			return false
		}
	}
	return true
}

const createDefinition = "CREATE TEMPORARY VIEW sqldef_definition AS "

// settledDefinition stores a definition again until PostgreSQL writes it back unchanged
func settledDefinition(tx *sql.Tx, definition string) (string, error) {
	for range 5 {
		stored, err := storedDefinition(tx, definition)
		if err != nil {
			return "", err
		}
		if stored.Definition == definition {
			break
		}
		definition = stored.Definition
	}
	return definition, nil
}

func storedDefinition(tx *sql.Tx, query string) (stored database.StoredQuery, err error) {
	if _, err := tx.Exec("SAVEPOINT sqldef_definition"); err != nil {
		return stored, err
	}
	// A prepared statement cannot hold several statements, which could end the transaction and run in a
	// dry run
	statement, err := tx.Prepare(createDefinition + query)
	if err == nil {
		_, err = statement.Exec()
		err = errors.Join(err, statement.Close())
	}
	if err == nil {
		err = tx.QueryRow(`
			SELECT pg_get_viewdef(c.oid), array(SELECT attname::text FROM pg_catalog.pg_attribute WHERE attrelid = c.oid AND attnum > 0 ORDER BY attnum)
			FROM pg_catalog.pg_class c WHERE c.oid = 'pg_temp.sqldef_definition'::regclass
		`).Scan(&stored.Definition, pq.Array(&stored.Columns))
	}
	if _, rollbackErr := tx.Exec("ROLLBACK TO SAVEPOINT sqldef_definition"); rollbackErr != nil {
		return stored, errors.Join(err, fmt.Errorf("failed to roll back a temporary view: %w", rollbackErr))
	}
	return stored, err
}

// isInvalidQuery reports whether PostgreSQL refused a query for what it reads, rather than for the
// privileges or the state of the session
func isInvalidQuery(err error) bool {
	pqErr, ok := errors.AsType[*pq.Error](err)
	if !ok || pqErr.Code == "42501" { // insufficient_privilege
		return false
	}
	// data_exception, such as a value that an enum does not have, invalid_schema_name and
	// syntax_error_or_access_rule_violation
	return slices.Contains([]pq.ErrorClass{"22", "3F", "42"}, pqErr.Code.Class())
}

// viewDependents returns what keeps PostgreSQL from dropping a view
func (d *PostgresDatabase) viewDependents(view QualifiedName) ([]database.ViewDependent, error) {
	var mayCreate bool
	if err := d.db.QueryRow(`
		select (pg_has_role(v.relowner, 'usage') or pg_has_role(n.nspowner, 'usage')) and has_schema_privilege(n.oid, 'create')
		from pg_catalog.pg_class v
		inner join pg_catalog.pg_namespace n on n.oid = v.relnamespace
		where v.oid = $1::regclass
	`, quoteQualifiedName(view)).Scan(&mayCreate); err != nil {
		return nil, err
	}
	if !mayCreate {
		return nil, fmt.Errorf("the role of the connection may not drop and create %s", view.RawString())
	}

	// A function or a table that uses the row type depends on the type
	rows, err := d.db.Query(`
		select distinct coalesce(n.nspname, ''), coalesce(c.relname, ''),
			case when c.oid is null then pg_describe_object(d.classid, d.objid, d.objsubid) else format('view %I.%I', n.nspname, c.relname) end
		from pg_catalog.pg_class v
		inner join pg_catalog.pg_type t on t.oid = v.reltype
		inner join pg_catalog.pg_depend d on d.deptype = 'n' and (
			d.refclassid = 'pg_catalog.pg_class'::regclass and d.refobjid = v.oid
			or d.refclassid = 'pg_catalog.pg_type'::regclass and d.refobjid in (t.oid, t.typarray)
		)
		left join pg_catalog.pg_rewrite r on d.classid = 'pg_catalog.pg_rewrite'::regclass and r.oid = d.objid
		left join pg_catalog.pg_class c on c.oid = r.ev_class and c.relkind in ('v', 'm')
		left join pg_catalog.pg_namespace n on n.oid = c.relnamespace
		where v.oid = $1::regclass and r.ev_class is distinct from v.oid
		order by 3
	`, quoteQualifiedName(view))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dependents []database.ViewDependent
	for rows.Next() {
		var schema, name string
		var dependent database.ViewDependent
		if err := rows.Scan(&schema, &name, &dependent.Description); err != nil {
			return nil, err
		}
		if name != "" {
			dependent.View = QualifiedName{Schema: database.NewIdentWithQuoteDetected(schema), Name: database.NewIdentWithQuoteDetected(name)}
		}
		dependents = append(dependents, dependent)
	}
	return dependents, rows.Err()
}

// viewAttributes returns what a view loses when it is dropped and created again. The owner is empty if it
// is the role of the connection, which owns what it creates.
func (d *PostgresDatabase) viewAttributes(view QualifiedName) (attributes database.ViewAttributes, err error) {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return attributes, err
	}
	defer func() { _ = tx.Rollback() }()
	var oid int64
	if err := tx.QueryRow("select $1::regclass::oid", quoteQualifiedName(view)).Scan(&oid); err != nil {
		return attributes, err
	}
	// PostgreSQL then writes every name with its schema
	if _, err := tx.Exec("set local search_path = ''"); err != nil {
		return attributes, err
	}

	var options []string
	if err := tx.QueryRow(`
		select case when c.relowner = (select oid from pg_catalog.pg_roles where rolname = current_user) then '' else pg_get_userbyid(c.relowner) end, coalesce(t.spcname, ''),
			c.reloptions || array(select 'toast.' || o from pg_catalog.pg_class toast, unnest(toast.reloptions) o where toast.oid = c.reltoastrelid),
			array(
				select privilege_type from aclexplode(acldefault('r', c.relowner)) where c.relacl is not null
				except select privilege_type from aclexplode(c.relacl) where grantee = c.relowner
				order by 1
			),
			array(select pg_get_indexdef(indexrelid) from pg_catalog.pg_index where indrelid = c.oid order by indexrelid)
		from pg_catalog.pg_class c
		left join pg_catalog.pg_tablespace t on t.oid = c.reltablespace
		where c.oid = $1::oid
	`, oid).Scan(&attributes.Owner, &attributes.Tablespace, pq.Array(&options), pq.Array(&attributes.OwnerLacks), pq.Array(&attributes.Indexes)); err != nil {
		return attributes, err
	}
	attributes.Options = map[string]string{}
	for _, option := range options {
		name, value, _ := strings.Cut(option, "=")
		attributes.Options[name] = value
	}

	rows, err := tx.Query(`
		select case when a.grantee = 0 then 'PUBLIC' else pg_get_userbyid(a.grantee) end, array_agg(a.privilege_type order by a.privilege_type), a.is_grantable
		from pg_catalog.pg_class c, aclexplode(c.relacl) a
		where c.oid = $1::oid and a.grantee <> c.relowner
		group by a.grantee, a.is_grantable
		order by 1, 3
	`, oid)
	if err != nil {
		return attributes, err
	}
	defer rows.Close()
	for rows.Next() {
		var grant database.ViewGrant
		if err := rows.Scan(&grant.Grantee, pq.Array(&grant.Privileges), &grant.WithGrantOption); err != nil {
			return attributes, err
		}
		attributes.Grants = append(attributes.Grants, grant)
	}
	if err := rows.Err(); err != nil {
		return attributes, err
	}

	if err := tx.QueryRow(`
		select array(
			select distinct case when a.grantee = 0 then 'PUBLIC' else pg_get_userbyid(a.grantee) end
			from pg_catalog.pg_default_acl d, aclexplode(d.defaclacl) a
			where d.defaclobjtype = 'r' and d.defaclrole = (select oid from pg_catalog.pg_roles where rolname = current_user) and d.defaclnamespace in (0, c.relnamespace) and a.grantee <> d.defaclrole
			order by 1
		), exists(
			select from pg_catalog.pg_default_acl d, aclexplode(acldefault('r', d.defaclrole)) a
			where d.defaclobjtype = 'r' and d.defaclrole = (select oid from pg_catalog.pg_roles where rolname = current_user) and d.defaclnamespace = 0
				and not exists(select from aclexplode(d.defaclacl) given where given.grantee = d.defaclrole and given.privilege_type = a.privilege_type)
		)
		from pg_catalog.pg_class c
		where c.oid = $1::oid
	`, oid).Scan(pq.Array(&attributes.DefaultGrantees), &attributes.TakesFromOwner); err != nil {
		return attributes, err
	}

	parts, err := tx.Query(`
		with c as (select * from pg_catalog.pg_class where oid = $1::oid),
		a as (select * from pg_catalog.pg_attribute where attrelid = $1::oid and attnum > 0 and not attisdropped)
		select format('COMMENT ON MATERIALIZED VIEW %s IS %L', c.oid::regclass, obj_description(c.oid, 'pg_class')), true, array[]::text[], '', false, '', ''
		from c where c.relkind = 'm' and obj_description(c.oid, 'pg_class') is not null
		union all
		select format('COMMENT ON COLUMN %s.%I IS %L', a.attrelid::regclass, a.attname, col_description(a.attrelid, a.attnum)), true, array[a.attname::text], '', true, '', ''
		from a where col_description(a.attrelid, a.attnum) is not null
		union all
		select format('COMMENT ON INDEX %s IS %L', i.indexrelid::regclass, obj_description(i.indexrelid, 'pg_class')), true, array[]::text[], ic.relname, false, '', ''
		from c
		inner join pg_catalog.pg_index i on i.indrelid = c.oid
		inner join pg_catalog.pg_class ic on ic.oid = i.indexrelid
		where obj_description(i.indexrelid, 'pg_class') is not null
		union all
		select format('%s = %L', split_part(o, '=', 1), substr(o, strpos(o, '=') + 1)), false, array[]::text[], ic.relname, false, '', split_part(o, '=', 1)
		from c
		inner join pg_catalog.pg_index i on i.indrelid = c.oid
		inner join pg_catalog.pg_class ic on ic.oid = i.indexrelid, unnest(ic.reloptions) o
		union all
		select format('ALTER INDEX %s SET TABLESPACE %I', i.indexrelid::regclass, t.spcname), false, array[]::text[], ic.relname, false, '', 'tablespace'
		from c
		inner join pg_catalog.pg_index i on i.indrelid = c.oid
		inner join pg_catalog.pg_class ic on ic.oid = i.indexrelid
		inner join pg_catalog.pg_tablespace t on t.oid = ic.reltablespace
		union all
		select pg_get_statisticsobjdef(s.oid), false, array(select a.attname::text from a where a.attnum = any(s.stxkeys)), '', false, '', ''
		from c inner join pg_catalog.pg_statistic_ext s on s.stxrelid = c.oid
		union all
		select rtrim(pg_get_ruledef(r.oid), ';'), false, array[]::text[], '', false, '', ''
		from c inner join pg_catalog.pg_rewrite r on r.ev_class = c.oid and r.rulename <> '_RETURN'
		union all
		select format('COMMENT ON STATISTICS %I.%I IS %L', n.nspname, s.stxname, obj_description(s.oid, 'pg_statistic_ext')), false, array(select a.attname::text from a where a.attnum = any(s.stxkeys)), '', false, '', ''
		from c
		inner join pg_catalog.pg_statistic_ext s on s.stxrelid = c.oid
		inner join pg_catalog.pg_namespace n on n.oid = s.stxnamespace
		where obj_description(s.oid, 'pg_statistic_ext') is not null
		union all
		select format('ALTER STATISTICS %I.%I OWNER TO %I', n.nspname, s.stxname, pg_get_userbyid(s.stxowner)), false, array(select a.attname::text from a where a.attnum = any(s.stxkeys)), '', false, '', ''
		from c
		inner join pg_catalog.pg_statistic_ext s on s.stxrelid = c.oid
		inner join pg_catalog.pg_namespace n on n.oid = s.stxnamespace
		where pg_get_userbyid(s.stxowner) <> current_user
		union all
		select format('COMMENT ON RULE %I ON %s IS %L', r.rulename, c.oid::regclass, obj_description(r.oid, 'pg_rewrite')), false, array[]::text[], '', false, '', ''
		from c inner join pg_catalog.pg_rewrite r on r.ev_class = c.oid
		where obj_description(r.oid, 'pg_rewrite') is not null
		union all
		select format('ALTER VIEW %s ALTER COLUMN %I SET DEFAULT %s', a.attrelid::regclass, a.attname, pg_get_expr(d.adbin, d.adrelid)), false, array[a.attname::text], '', false, '', ''
		from a inner join pg_catalog.pg_attrdef d on d.adrelid = a.attrelid and d.adnum = a.attnum
		union all
		select format('GRANT %s (%I) ON %s TO %s%s', g.privilege_type, a.attname, a.attrelid::regclass,
			case when g.grantee = 0 then 'PUBLIC' else quote_ident(pg_get_userbyid(g.grantee)) end, case when g.is_grantable then ' WITH GRANT OPTION' end),
			false, array[a.attname::text], '', true, case when g.grantee = 0 then 'PUBLIC' else pg_get_userbyid(g.grantee) end, ''
		from a, aclexplode(a.attacl) g
	`, oid)
	if err != nil {
		return attributes, err
	}
	defer parts.Close()
	for parts.Next() {
		var part database.ViewPart
		if err := parts.Scan(&part.Statement, &part.IsComment, pq.Array(&part.Columns), &part.Index, &part.AnyKind, &part.Grantee, &part.Option); err != nil {
			return attributes, err
		}
		attributes.Parts = append(attributes.Parts, part)
	}
	return attributes, parts.Err()
}

func (d *PostgresDatabase) isUnpopulated(view QualifiedName) bool {
	var unpopulated bool
	// No row if the view does not exist yet
	err := d.db.QueryRow("select not relispopulated from pg_catalog.pg_class where oid = to_regclass($1)", quoteQualifiedName(view)).Scan(&unpopulated)
	return err == nil && unpopulated
}

func quoteQualifiedName(name QualifiedName) string {
	if name.Schema.IsEmpty() {
		return pq.QuoteIdentifier(name.Name.Name)
	}
	return pq.QuoteIdentifier(name.Schema.Name) + "." + pq.QuoteIdentifier(name.Name.Name)
}
