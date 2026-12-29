package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"
	"github.com/sqldef/sqldef/v3/database"
)

// isSameMaterializedView has PostgreSQL store the query as a temporary view, which is always rolled
// back, and compares the definition it reads back with that of the materialized view.
func (d *PostgresDatabase) isSameMaterializedView(view QualifiedName, query string) (bool, error) {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var current string
	name := pq.QuoteIdentifier(view.Name.Name)
	if !view.Schema.IsEmpty() {
		name = pq.QuoteIdentifier(view.Schema.Name) + "." + name
	}
	if err := tx.QueryRow("SELECT pg_get_viewdef($1::regclass)", name).Scan(&current); err != nil {
		return false, err
	}

	desired, err := storedDefinition(tx, query)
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
	return desired == current, nil
}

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
	statement, err := tx.Prepare("CREATE TEMPORARY VIEW sqldef_definition AS " + query)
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

// isInvalidQuery reports whether PostgreSQL refused a query for the objects it reads, rather than for
// the privileges or the state of the session. A value that an enum does not have yet is not such an
// object: it can only be used once the transaction that adds it is committed.
func isInvalidQuery(err error) bool {
	pqErr, ok := errors.AsType[*pq.Error](err)
	if !ok || pqErr.Code == "42501" { // insufficient_privilege
		return false
	}
	class := pqErr.Code.Class()
	return class == "3F" || class == "42" // invalid_schema_name, syntax_error_or_access_rule_violation
}
