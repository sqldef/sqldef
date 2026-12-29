package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/lib/pq"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

// isSameMaterializedView reports whether PostgreSQL would store the query as the definition that the
// materialized view has
func (d *PostgresDatabase) isSameMaterializedView(view QualifiedName, query string, changes database.SchemaChanges) (bool, error) {
	same, err := d.compareDefinitions(view, query, changes)
	copyErr, ok := errors.AsType[tableCopyError](err)
	if !ok {
		return same, err
	}
	renames := slices.ContainsFunc(changes.Tables, func(change database.TableChange) bool {
		return change.NewName != "" || len(change.RenamedColumns) > 0
	})
	changes.Tables = nil
	same, err = d.compareDefinitions(view, query, changes)
	if renames && errors.Is(err, database.ErrInvalidQuery) {
		// The query may only name what is not renamed yet
		return false, copyErr
	}
	return same, err
}

// tableCopyError is why temporary tables cannot stand for the changed ones, such as a function that
// takes the row type of a table
type tableCopyError struct{ error }

// compareDefinitions has PostgreSQL store the query as a temporary view, which is always rolled
// back, and compares the definition it reads back with that of the materialized view.
func (d *PostgresDatabase) compareDefinitions(view QualifiedName, query string, changes database.SchemaChanges) (bool, error) {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var current string
	if err := tx.QueryRow("SELECT pg_get_viewdef($1::regclass)", quoteQualifiedName(view)).Scan(&current); err != nil {
		return false, err
	}

	if len(changes.Tables) > 0 {
		if current, err = changeTables(tx, current, changes.Tables); err != nil {
			return false, tableCopyError{err}
		}
		query = readTemporaryTables(query, changes.Tables)
	}

	query, desired, err := storedWithOldNames(tx, query, changes)
	if isInvalidQuery(err) {
		return false, fmt.Errorf("%w: %w", database.ErrInvalidQuery, err)
	}
	if err != nil {
		return false, err
	}
	if desired == current {
		return true, nil
	}
	// PostgreSQL may store a definition it has written, as a dump or an export has it, differently
	// from the query it was written for
	if current, err = settledDefinition(tx, current); err != nil {
		return false, err
	}
	if desired, err = settledDefinition(tx, desired); err != nil {
		return false, err
	}
	if desired != current && differsInCurrentTime(tx, query, current, desired) {
		return false, errors.New("PostgreSQL stores a literal such as 'now'::timestamptz as the time the view is created; use now() for the time it is refreshed")
	}
	return desired == current, nil
}

// changeTables makes the changes in temporary copies of the tables, and returns the definition as
// PostgreSQL has it follow them. The tables themselves would have to be locked.
func changeTables(tx *sql.Tx, definition string, changes []database.TableChange) (string, error) {
	var alterations []string
	for _, change := range changes {
		// An unqualified name stands for a temporary table first
		for _, name := range []string{change.Table.Name.Name, cmp.Or(change.NewName, change.Table.Name.Name)} {
			var hidden sql.NullString
			if err := tx.QueryRow("SELECT nullif(to_regclass($1), $2::regclass)::text", pq.QuoteIdentifier(name), quoteQualifiedName(change.Table)).Scan(&hidden); err != nil {
				return "", err
			}
			if hidden.Valid {
				return "", fmt.Errorf("a temporary table would hide %s", hidden.String)
			}
		}
		name := pq.QuoteIdentifier(change.Table.Name.Name)
		// A primary key lets a query select columns that it does not group by
		if _, err := tx.Exec(fmt.Sprintf("CREATE TEMPORARY TABLE %s (LIKE %s INCLUDING INDEXES)", name, quoteQualifiedName(change.Table))); err != nil {
			return "", err
		}
		alter := "ALTER TABLE pg_temp." + name
		for newName, oldName := range util.CanonicalMapIter(change.RenamedColumns) {
			alterations = append(alterations, fmt.Sprintf("%s RENAME COLUMN %s TO %s", alter, pq.QuoteIdentifier(oldName), pq.QuoteIdentifier(newName)))
		}
		for _, column := range change.AddedColumns {
			// A definition that reads the column differs, whatever its type
			alterations = append(alterations, fmt.Sprintf("%s ADD COLUMN %s text", alter, pq.QuoteIdentifier(column)))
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
		return "", err
	}
	for _, alteration := range alterations {
		if _, err := tx.Exec(alteration); err != nil {
			return "", err
		}
	}
	err := tx.QueryRow("SELECT pg_get_viewdef('pg_temp.sqldef_current'::regclass)").Scan(&definition)
	return definition, err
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
func storedWithOldNames(tx *sql.Tx, query string, changes database.SchemaChanges) (string, string, error) {
	untried := map[int][]string{}
	for {
		definition, err := storedDefinition(tx, query)
		if !isInvalidQuery(err) {
			return query, definition, err
		}
		pqErr, _ := errors.AsType[*pq.Error](err)
		position, atoiErr := strconv.Atoi(pqErr.Position)
		if atoiErr != nil {
			return query, "", err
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
			return query, "", err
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
		other, err := storedDefinition(tx, parser.ReplaceCurrentTime(query, parser.ParserModePostgres, time[0], time[1]))
		if err == nil {
			other, err = settledDefinition(tx, other)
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
		if stored == definition {
			break
		}
		definition = stored
	}
	return definition, nil
}

func storedDefinition(tx *sql.Tx, query string) (string, error) {
	if _, err := tx.Exec("SAVEPOINT sqldef_definition"); err != nil {
		return "", err
	}
	var definition string
	// A prepared statement cannot hold several statements, which could end the transaction and run in a
	// dry run
	statement, err := tx.Prepare(createDefinition + query)
	if err == nil {
		_, err = statement.Exec()
		err = errors.Join(err, statement.Close())
	}
	if err == nil {
		err = tx.QueryRow("SELECT pg_get_viewdef('pg_temp.sqldef_definition'::regclass)").Scan(&definition)
	}
	if _, rollbackErr := tx.Exec("ROLLBACK TO SAVEPOINT sqldef_definition"); rollbackErr != nil {
		return "", errors.Join(err, fmt.Errorf("failed to roll back a temporary view: %w", rollbackErr))
	}
	return definition, err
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
func (d *PostgresDatabase) viewDependents(view QualifiedName) (views []QualifiedName, others []string, err error) {
	// A function or a table that uses the row type depends on the type
	rows, err := d.db.Query(`
		select distinct coalesce(n.nspname, ''), coalesce(c.relname, ''), pg_describe_object(d.classid, d.objid, d.objsubid)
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
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var schema, name, description string
		if err := rows.Scan(&schema, &name, &description); err != nil {
			return nil, nil, err
		}
		if name == "" {
			others = append(others, description)
		} else {
			views = append(views, QualifiedName{Schema: database.NewIdentWithQuoteDetected(schema), Name: database.NewIdentWithQuoteDetected(name)})
		}
	}
	return views, others, rows.Err()
}

func quoteQualifiedName(name QualifiedName) string {
	if name.Schema.IsEmpty() {
		return pq.QuoteIdentifier(name.Name.Name)
	}
	return pq.QuoteIdentifier(name.Schema.Name) + "." + pq.QuoteIdentifier(name.Name.Name)
}
