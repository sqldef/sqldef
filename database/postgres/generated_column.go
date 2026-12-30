package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/lib/pq"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/util"
)

// isSameGenerationExpression has PostgreSQL store both expressions in a temporary table, which is
// always rolled back, and compares what it reads back
func (d *PostgresDatabase) isSameGenerationExpression(table QualifiedName, column, expression string, columns map[string]string) (bool, error) {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	name := pq.QuoteIdentifier(table.Schema.Name) + "." + pq.QuoteIdentifier(table.Name.Name)
	var columnType, current string
	if err := tx.QueryRow(`
		SELECT format_type(a.atttypid, a.atttypmod), pg_get_expr(d.adbin, d.adrelid)
		FROM pg_attribute a
		JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = $1::regclass AND a.attname = $2
	`, name, column).Scan(&columnType, &current); err != nil {
		return false, err
	}

	if _, err := tx.Exec(fmt.Sprintf("CREATE TEMPORARY TABLE sqldef_generated (LIKE %s)", name)); err != nil {
		return false, err
	}
	// A prepared statement cannot hold several statements, which could end the transaction and run in a
	// dry run
	addColumn := func(column, expression string) error {
		statement, err := tx.Prepare(fmt.Sprintf("ALTER TABLE pg_temp.sqldef_generated ADD COLUMN %s %s GENERATED ALWAYS AS (%s\n) STORED", column, columnType, expression))
		if err != nil {
			return err
		}
		_, err = statement.Exec()
		return errors.Join(err, statement.Close())
	}
	storedExpression := func(column string) (text, tree string, err error) {
		err = tx.QueryRow(`
			SELECT pg_get_expr(d.adbin, d.adrelid), d.adbin::text
			FROM pg_attribute a
			JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			WHERE a.attrelid = 'pg_temp.sqldef_generated'::regclass AND a.attname = $1
		`, column).Scan(&text, &tree)
		return text, notationInTree.ReplaceAllString(tree, ""), err
	}
	if err := addColumn("sqldef_current", current); err != nil {
		return false, err
	}
	for oldName, newName := range util.CanonicalMapIter(columns) {
		if _, err := tx.Exec(fmt.Sprintf("ALTER TABLE pg_temp.sqldef_generated RENAME COLUMN %s TO %s", pq.QuoteIdentifier(oldName), pq.QuoteIdentifier(newName))); err != nil {
			return false, err
		}
	}
	if err := addColumn("sqldef_desired", expression); err != nil {
		if isInvalidExpression(err) {
			// It reads what this run creates
			return false, nil
		}
		return false, err
	}

	desired, desiredTree, err := storedExpression("sqldef_desired")
	if err != nil || desired == current {
		return desired == current, err
	}
	_, currentTree, err := storedExpression("sqldef_current")
	if err != nil || desiredTree == currentTree {
		return desiredTree == currentTree, err
	}
	// PostgreSQL may store an expression it has written differently from the one it was written for
	if err := addColumn("sqldef_settled", desired); err != nil {
		return false, err
	}
	_, settledTree, err := storedExpression("sqldef_settled")
	return settledTree == currentTree, err
}

// notationInTree matches what an expression tree tells about its notation alone, such as whether a
// function was called as SUBSTRING(x FROM y)
var notationInTree = regexp.MustCompile(` :(?:location|list_start|list_end|\w+format) -?\d+`)

// isInvalidExpression reports whether PostgreSQL refused an expression for what it reads, rather than
// for the privileges or the state of the session
func isInvalidExpression(err error) bool {
	pqErr, ok := errors.AsType[*pq.Error](err)
	if !ok || pqErr.Code == "42501" { // insufficient_privilege
		return false
	}
	// data_exception, invalid_schema_name and syntax_error_or_access_rule_violation
	class := pqErr.Code.Class()
	return class == "22" || class == "3F" || class == "42"
}

// generatedColumnLimits returns what restricts the changes to a generated column
func (d *PostgresDatabase) generatedColumnLimits(table QualifiedName, column string) (database.PostgresGeneratedColumnLimits, error) {
	var limits database.PostgresGeneratedColumnLimits
	name := pq.QuoteIdentifier(table.Schema.Name) + "." + pq.QuoteIdentifier(table.Name.Name)
	if err := d.db.QueryRow(`
		WITH RECURSIVE tables AS (
			SELECT $1::regclass::oid AS oid
			UNION
			SELECT i.inhrelid
			FROM pg_inherits i
			JOIN tables t ON t.oid = i.inhparent
		)
		SELECT EXISTS (SELECT 1 FROM pg_constraint c JOIN tables t ON t.oid = c.conrelid WHERE c.contype = 'c')
			OR EXISTS (SELECT 1 FROM pg_publication_rel p JOIN tables t ON t.oid = p.prrelid),
			(
				SELECT count(DISTINCT pg_get_expr(d.adbin, d.adrelid)) > 1
				FROM tables t
				JOIN pg_class c ON c.oid = t.oid AND (c.relispartition OR c.oid = $1::regclass)
				JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = $2 AND a.attgenerated <> ''
				JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			),
			EXISTS (
				SELECT 1
				FROM tables t
				JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = $2 AND NOT a.attisdropped
				JOIN pg_constraint c ON c.conrelid = t.oid AND a.attnum = ANY (c.conkey)
				JOIN pg_depend d ON d.refclassid = 'pg_constraint'::regclass AND d.refobjid = c.oid AND d.classid = 'pg_rewrite'::regclass
			),
			current_setting('server_version_num')::int < 130000 OR EXISTS (
				SELECT 1
				FROM tables t
				JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = $2 AND NOT a.attisdropped
				JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.objid = t.oid AND d.objsubid = a.attnum AND d.deptype = 'n'
				WHERE d.refclassid <> 'pg_class'::regclass
					AND NOT (d.refclassid = 'pg_type'::regclass AND d.refobjid = a.atttypid)
					AND NOT (d.refclassid = 'pg_collation'::regclass AND d.refobjid = a.attcollation)
			)
	`, name, column).Scan(&limits.NoVirtualSetExpression, &limits.PartitionExpressions, &limits.KeyReaders, &limits.NoDropExpression); err != nil {
		return limits, err
	}
	var err error
	if limits.Partitions, err = d.queryNames(`
		WITH RECURSIVE partitions AS (
			SELECT $1::regclass::oid AS oid
			UNION
			SELECT i.inhrelid
			FROM pg_inherits i
			JOIN partitions p ON p.oid = i.inhparent
		)
		SELECT n.nspname, c.relname
		FROM partitions p
		JOIN pg_class c ON c.oid = p.oid AND c.relispartition
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid <> $1::regclass AND $2 <> ''
		ORDER BY 1, 2
	`, name, column); err != nil {
		return limits, err
	}
	if limits.Relatives, err = d.queryNames(`
		SELECT n.nspname, c.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = CASE WHEN i.inhrelid = $1::regclass THEN i.inhparent ELSE i.inhrelid END AND NOT c.relispartition
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
		WHERE $1::regclass IN (i.inhrelid, i.inhparent)
		ORDER BY 1, 2
	`, name, column); err != nil {
		return limits, err
	}
	limits.Readers, err = d.queryNames(`
		WITH RECURSIVE columns AS (
			SELECT $1::regclass::oid AS oid
			UNION
			SELECT i.inhrelid
			FROM pg_inherits i
			JOIN columns c ON c.oid = i.inhparent
		), attributes AS (
			SELECT a.attrelid, a.attnum
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
		), views AS (
			SELECT r.ev_class AS oid
			FROM attributes a
			JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
			JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
			UNION
			SELECT r.ev_class
			FROM views v
			JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = v.oid
			JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
		)
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid IN (SELECT oid FROM views) OR EXISTS (
			SELECT 1
			FROM pg_policy p
			JOIN pg_depend d ON d.classid = 'pg_policy'::regclass AND d.objid = p.oid AND d.refclassid = 'pg_class'::regclass
			JOIN attributes a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE p.polrelid = c.oid
		)
		ORDER BY 1, 2
	`, name, column)
	if err != nil {
		return limits, err
	}
	limits.Referencing, err = d.queryNames(`
		WITH RECURSIVE columns AS (
			SELECT $1::regclass::oid AS oid
			UNION
			SELECT i.inhrelid
			FROM pg_inherits i
			JOIN columns c ON c.oid = i.inhparent
		)
		SELECT DISTINCT n.nspname, r.relname
		FROM columns c
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
		JOIN pg_constraint f ON f.contype = 'f' AND f.conparentid = 0 AND f.confrelid = c.oid AND a.attnum = ANY (f.confkey)
		JOIN pg_class r ON r.oid = f.conrelid
		JOIN pg_namespace n ON n.oid = r.relnamespace
		ORDER BY 1, 2
	`, name, column)
	if err != nil {
		return limits, err
	}
	return limits, d.db.QueryRow(`
		WITH RECURSIVE columns AS (
			SELECT $1::regclass::oid AS oid
			UNION
			SELECT i.inhrelid
			FROM pg_inherits i
			JOIN columns c ON c.oid = i.inhparent
		), views AS (
			SELECT r.ev_class AS oid
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
			JOIN pg_rewrite r ON r.oid = d.objid AND r.rulename = '_RETURN'
			UNION
			SELECT r.ev_class
			FROM views v
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = v.oid
			JOIN pg_rewrite r ON r.oid = d.objid AND r.rulename = '_RETURN'
		), read AS (
			SELECT 'pg_class'::regclass AS classid, a.attrelid AS objid, a.attnum::int AS objsubid
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
			UNION ALL
			SELECT 'pg_class'::regclass, oid, NULL FROM views
			UNION ALL
			SELECT 'pg_type'::regclass, t.oid, NULL
			FROM views v
			JOIN pg_type row ON row.typrelid = v.oid
			JOIN pg_type t ON t.oid IN (row.oid, row.typarray)
		), row_types AS (
			SELECT t.oid
			FROM columns c
			JOIN pg_type t ON t.typrelid = c.oid
			UNION
			SELECT t.oid
			FROM row_types r
			CROSS JOIN LATERAL (
				SELECT typarray FROM pg_type WHERE oid = r.oid AND typarray <> 0
				UNION ALL
				SELECT oid FROM pg_type WHERE typbasetype = r.oid
				UNION ALL
				SELECT c.reltype
				FROM pg_attribute a
				JOIN pg_class c ON c.oid = a.attrelid AND c.relkind = 'c'
				WHERE a.atttypid = r.oid AND a.attnum > 0 AND NOT a.attisdropped
			) t (oid)
		)
		SELECT EXISTS (
			SELECT 1
			FROM read r
			JOIN pg_depend d ON d.refclassid = r.classid AND d.refobjid = r.objid AND d.refobjsubid = COALESCE(r.objsubid, d.refobjsubid)
			WHERE d.deptype = 'n' AND r.classid = 'pg_type'::regclass
				OR d.deptype = 'n' AND d.classid NOT IN ('pg_class'::regclass, 'pg_rewrite'::regclass, 'pg_constraint'::regclass,
				'pg_trigger'::regclass, 'pg_policy'::regclass, 'pg_statistic_ext'::regclass, 'pg_attrdef'::regclass)
				OR d.classid = 'pg_rewrite'::regclass AND EXISTS (SELECT 1 FROM pg_rewrite rule WHERE rule.oid = d.objid AND rule.rulename <> '_RETURN')
		) OR EXISTS (
			SELECT 1 FROM pg_statistic_ext WHERE stxrelid IN (SELECT oid FROM views)
		), EXISTS (
			SELECT 1
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
			JOIN pg_attribute parent ON parent.attrelid = $1::regclass AND parent.attname = $2 AND NOT parent.attisdropped
			WHERE c.oid <> $1::regclass AND (
				a.attacl IS NOT NULL OR EXISTS (SELECT 1 FROM pg_options_to_table(a.attoptions) WHERE option_name LIKE 'n\_distinct%') OR (to_jsonb(a)->>'attstattarget')::int >= 0 OR to_jsonb(a)->>'attcompression' <> ''
				OR a.attstorage <> parent.attstorage OR a.attnotnull <> parent.attnotnull OR col_description(a.attrelid, a.attnum) IS NOT NULL
				OR EXISTS (
					SELECT 1
					FROM pg_depend d
					LEFT JOIN pg_constraint con ON d.classid = 'pg_constraint'::regclass AND con.oid = d.objid
					WHERE d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
						AND d.classid NOT IN ('pg_attrdef'::regclass, 'pg_rewrite'::regclass)
						-- PostgreSQL makes these again with those of the partitioned table
						AND NOT COALESCE(con.contype = 'n' OR obj_description(con.oid, 'pg_constraint') IS NULL AND (
							con.contype = 'c' AND NOT con.conislocal OR con.conparentid <> 0
						), false)
						AND NOT (d.classid = 'pg_class'::regclass AND EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhrelid = d.objid))
						AND NOT (d.classid = 'pg_trigger'::regclass AND obj_description(d.objid, 'pg_trigger') IS NULL AND EXISTS (
							SELECT 1 FROM pg_trigger t WHERE t.oid = d.objid AND to_jsonb(t)->>'tgparentid' <> '0'
						))
				)
				OR EXISTS (
					SELECT 1
					FROM pg_index i
					WHERE i.indrelid = c.oid AND a.attnum = ANY (i.indkey) AND (i.indisreplident OR i.indisclustered OR obj_description(i.indexrelid, 'pg_class') IS NOT NULL)
				)
				OR EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgrelid = c.oid AND t.tgenabled <> 'O')
			)
		), EXISTS (
			SELECT 1
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
			JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
			JOIN pg_inherits i ON i.inhrelid = d.objid
			WHERE c.oid <> $1::regclass
		), EXISTS (
			SELECT 1
			FROM pg_attribute a
			JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum AND d.deptype = 'a'
			JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
			WHERE a.attrelid = $1::regclass AND a.attname = $2
		), EXISTS (
			SELECT 1
			FROM pg_attribute a
			JOIN pg_class c ON c.oid = a.attrelid AND c.relkind IN ('r', 'm', 'p')
			WHERE a.atttypid IN (SELECT oid FROM row_types) AND a.attnum > 0 AND NOT a.attisdropped
		), EXISTS (
			SELECT 1
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
			JOIN pg_depend d ON d.classid = 'pg_constraint'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
			JOIN pg_constraint con ON con.oid = d.objid
			WHERE NOT con.convalidated
				OR to_jsonb(con)->>'confdelsetcols' IS NOT NULL
				OR con.contype = 'n' AND con.coninhcount = 0 AND (
					-- The name that PostgreSQL gives has those of the table and the column shortened or before a rename
					con.conname !~ '_not_null[0-9]*$'
					OR con.connoinherit OR obj_description(con.oid, 'pg_constraint') IS NOT NULL
				)
				OR con.contype = 'x' AND EXISTS (
					SELECT 1
					FROM pg_index i
					JOIN pg_attribute key ON key.attrelid = i.indexrelid
					JOIN pg_type t ON t.oid = key.atttypid
					LEFT JOIN pg_opclass o ON o.oid = i.indclass[key.attnum - 1]
					LEFT JOIN pg_attribute read ON read.attrelid = i.indrelid AND read.attnum = i.indkey[key.attnum - 1] AND read.attnum <> 0
					WHERE i.indexrelid = con.conindid AND (
						i.indnkeyatts < i.indnatts OR NOT o.opcdefault OR i.indoption[key.attnum - 1] <> 0
						OR key.attcollation <> COALESCE(read.attcollation, t.typcollation)
					)
				)
		)
	`, name, column).Scan(&limits.OtherReaders, &limits.PartitionDependents, &limits.PartitionIndexes, &limits.OwnsSequence, &limits.InRowType, &limits.UnwritableConstraint)
}

func (d *PostgresDatabase) columnsReadByGeneratedColumn(schema, table, column string) ([]string, error) {
	var names []string
	err := d.db.QueryRow(`
		SELECT ARRAY(
			SELECT DISTINCT r.attname::text
			FROM pg_namespace n
			JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = $2
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $3
			JOIN pg_attrdef def ON def.adrelid = c.oid AND def.adnum = a.attnum
			JOIN pg_depend d ON d.classid = 'pg_attrdef'::regclass AND d.objid = def.oid AND d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid
				OR d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.objsubid = a.attnum AND d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid
			JOIN pg_attribute r ON r.attrelid = c.oid AND r.attnum = d.refobjsubid AND r.attnum > 0 AND r.attnum <> a.attnum
			WHERE n.nspname = $1
			ORDER BY 1
		)
	`, schema, table, column).Scan(pq.Array(&names))
	return names, err
}

func (d *PostgresDatabase) queryNames(query string, args ...any) ([]QualifiedName, error) {
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []QualifiedName
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			return nil, err
		}
		names = append(names, QualifiedName{Schema: NewIdentWithQuoteDetected(schema), Name: NewIdentWithQuoteDetected(name)})
	}
	return names, rows.Err()
}

// columnDependents returns what PostgreSQL drops along with a column and the schema that psqldef reads
// does not have
func (d *PostgresDatabase) columnDependents(table QualifiedName, column string) ([]database.PostgresColumnDependent, error) {
	// to_jsonb reads the columns of the catalogs that only some versions have
	rows, err := d.db.Query(`
		WITH RECURSIVE columns AS (
			SELECT c.oid, a.attnum, a.attacl, a.attoptions, a.attstorage, typ.typstorage, to_jsonb(a)->>'attcompression' AS attcompression,
				format('%s ALTER COLUMN %I SET', c.oid::regclass, a.attname) AS set_column
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $3 AND NOT a.attisdropped
			JOIN pg_type typ ON typ.oid = a.atttypid
			WHERE n.nspname = $1 AND c.relname = $2
		), dependents AS (
			SELECT DISTINCT d.classid, d.objid
			FROM columns c
			JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid AND d.refobjsubid = c.attnum
		), tables AS (
			SELECT oid
			FROM columns
			UNION
			SELECT i.inhrelid
			FROM pg_inherits i
			JOIN tables t ON t.oid = i.inhparent
		), views AS (
			SELECT r.ev_class AS oid
			FROM tables t
			JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = $3 AND NOT a.attisdropped
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
			JOIN pg_rewrite r ON r.oid = d.objid AND r.rulename = '_RETURN'
			UNION
			SELECT r.ev_class
			FROM views v
			JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = v.oid
			JOIN pg_rewrite r ON r.oid = d.objid AND r.rulename = '_RETURN'
		), indexes AS (
			SELECT i.*, ic.relname, ic.relnamespace, ic.reloptions, ic.reltablespace, con.oid AS conoid
			FROM pg_index i
			JOIN pg_class ic ON ic.oid = i.indexrelid
			LEFT JOIN pg_constraint con ON con.conindid = i.indexrelid AND con.conrelid = i.indrelid AND con.contype IN ('p', 'u', 'x')
			WHERE i.indrelid IN (SELECT oid FROM views) OR i.indrelid IN (SELECT oid FROM columns) AND EXISTS (
				SELECT 1
				FROM dependents d
				WHERE d.classid = 'pg_class'::regclass AND d.objid = i.indexrelid OR d.classid = 'pg_constraint'::regclass AND d.objid = con.oid
			)
		), statistics AS (
			SELECT s.*, format('%I.%I', n.nspname, s.stxname) AS name, (to_jsonb(s)->>'stxstattarget')::int AS target
			FROM dependents d
			JOIN pg_statistic_ext s ON d.classid = 'pg_statistic_ext'::regclass AND s.oid = d.objid
			JOIN pg_namespace n ON n.oid = s.stxnamespace
		), statements (rank, classid, objid, statement, grantee, of_type, object_type, object_table, object_name) AS (
			SELECT 0, 'pg_constraint'::regclass, con.oid, pg_get_constraintdef(con.oid), '', false, 'constraint', con.conrelid, con.conname::text
			FROM pg_constraint con
			WHERE con.contype IN ('c', 'x') AND (
				con.oid IN (SELECT objid FROM dependents WHERE classid = 'pg_constraint'::regclass)
				-- The predicate of an exclusion depends on the column through its index
				OR con.oid IN (SELECT conoid FROM indexes)
			)
			UNION ALL
			SELECT 1, 'pg_statistic_ext'::regclass, oid, pg_get_statisticsobjdef(oid), '', false, '', 0::oid, ''
			FROM statistics
			UNION ALL
			SELECT 2, 'pg_statistic_ext'::regclass, oid, format('ALTER STATISTICS %s SET STATISTICS %s', name, target), '', false, '', 0, ''
			FROM statistics
			WHERE target >= 0
			UNION ALL
			SELECT 3, 'pg_statistic_ext'::regclass, oid, format('COMMENT ON STATISTICS %s IS %L', name, obj_description(oid, 'pg_statistic_ext')), '', false, '', 0, ''
			FROM statistics
			WHERE obj_description(oid, 'pg_statistic_ext') IS NOT NULL
			UNION ALL
			-- Unlike the other settings, the storage goes on to the partitions
			SELECT 4, 0, 0, format('ALTER TABLE %s STORAGE %s', set_column, CASE attstorage WHEN 'p' THEN 'PLAIN' WHEN 'e' THEN 'EXTERNAL' WHEN 'm' THEN 'MAIN' ELSE 'EXTENDED' END), '', true, '', 0, ''
			FROM columns
			WHERE attstorage <> typstorage
			UNION ALL
			SELECT 4, 0, 0, format('ALTER TABLE ONLY %s COMPRESSION %s', set_column, CASE attcompression WHEN 'p' THEN 'pglz' ELSE 'lz4' END), '', true, '', 0, ''
			FROM columns
			WHERE attcompression <> ''
			UNION ALL
			SELECT 4, 0, 0, format('ALTER TABLE ONLY %s (%s = %s)', set_column, option_name, option_value), '', false, '', 0, ''
			FROM columns, pg_options_to_table(attoptions)
			-- The others, such as pg_attver, are the server's own
			WHERE option_name IN ('n_distinct', 'n_distinct_inherited')
			UNION ALL
			SELECT 5, 0, 0, format('GRANT %s (%I) ON TABLE %s TO %s%s', acl.privilege_type, $3::text, c.oid::regclass,
				CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE acl.grantee::regrole::text END,
				CASE WHEN acl.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END),
				CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(acl.grantee)::text END, false, '', 0, ''
			FROM columns c, aclexplode(c.attacl) acl
			UNION ALL
			SELECT 9, 0, 0, format('ALTER %s %s.%s %s', CASE c.relkind WHEN 'm' THEN 'MATERIALIZED VIEW' ELSE 'VIEW' END, c.relnamespace::regnamespace, chr(1), setting.action), '', false, 'view', c.oid, c.relname::text
			FROM views v
			JOIN pg_class c ON c.oid = v.oid
			CROSS JOIN LATERAL (
				SELECT format('SET (%s)', string_agg(format('%s = %L', option_name, option_value), ', '))
				FROM pg_options_to_table(c.reloptions)
				HAVING count(*) > 0
				UNION ALL
				SELECT format('SET TABLESPACE %I', spcname) FROM pg_tablespace WHERE oid = c.reltablespace
			) setting (action)
			UNION ALL
			SELECT 9, 0, 0, format('COMMENT ON MATERIALIZED VIEW %s.%s IS %L', c.relnamespace::regnamespace, chr(1), obj_description(c.oid, 'pg_class')), '', false, 'view', c.oid, c.relname::text
			FROM views v
			JOIN pg_class c ON c.oid = v.oid AND c.relkind = 'm'
			WHERE obj_description(c.oid, 'pg_class') IS NOT NULL
			UNION ALL
			SELECT 9, 0, 0, setting.statement, '', false, 'view column', c.oid, a.attname::text
			FROM views v
			JOIN pg_class c ON c.oid = v.oid
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			CROSS JOIN LATERAL (
				SELECT format('ALTER VIEW %s.%s ALTER COLUMN %I SET DEFAULT %s', c.relnamespace::regnamespace, chr(1), a.attname, pg_get_expr(def.adbin, def.adrelid))
				FROM pg_attrdef def
				WHERE def.adrelid = c.oid AND def.adnum = a.attnum
				UNION ALL
				SELECT format('COMMENT ON COLUMN %s.%s.%I IS %L', c.relnamespace::regnamespace, chr(1), a.attname, col_description(c.oid, a.attnum))
				WHERE col_description(c.oid, a.attnum) IS NOT NULL
			) setting (statement)
			UNION ALL
			SELECT 9, 0, 0, format('ALTER MATERIALIZED VIEW %s.%s ALTER COLUMN %I SET %s', c.relnamespace::regnamespace, chr(1), a.attname, setting.action), '', setting.of_type, 'view column', c.oid, a.attname::text
			FROM views v
			JOIN pg_class c ON c.oid = v.oid AND c.relkind = 'm'
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			JOIN pg_type typ ON typ.oid = a.atttypid
			CROSS JOIN LATERAL (
				SELECT format('STATISTICS %s', to_jsonb(a)->>'attstattarget'), false
				WHERE (to_jsonb(a)->>'attstattarget')::int >= 0
				UNION ALL
				SELECT format('(%s = %s)', option_name, option_value), false
				FROM pg_options_to_table(a.attoptions)
				WHERE option_name IN ('n_distinct', 'n_distinct_inherited')
				UNION ALL
				SELECT format('STORAGE %s', CASE a.attstorage WHEN 'p' THEN 'PLAIN' WHEN 'e' THEN 'EXTERNAL' WHEN 'm' THEN 'MAIN' ELSE 'EXTENDED' END), true
				WHERE a.attstorage <> typ.typstorage
				UNION ALL
				SELECT format('COMPRESSION %s', CASE to_jsonb(a)->>'attcompression' WHEN 'p' THEN 'pglz' ELSE 'lz4' END), true
				WHERE to_jsonb(a)->>'attcompression' <> ''
			) setting (action, of_type)
			UNION ALL
			SELECT 9, 'pg_class'::regclass, i.indexrelid, format('COMMENT ON INDEX %s.%s IS %L', i.relnamespace::regnamespace, chr(1), obj_description(i.indexrelid, 'pg_class')), '', false, 'index', i.indrelid, i.relname::text
			FROM indexes i
			WHERE i.indrelid IN (SELECT oid FROM views) AND obj_description(i.indexrelid, 'pg_class') IS NOT NULL
			UNION ALL
			SELECT 9, 'pg_class'::regclass, i.indexrelid, format('ALTER INDEX %s.%s %s', i.relnamespace::regnamespace, chr(1), setting.action), '', false, 'index setting', i.indrelid, i.relname::text
			FROM indexes i
			CROSS JOIN LATERAL (
				SELECT format('SET (%s)', string_agg(format('%s = %L', option_name, option_value), ', '))
				FROM pg_options_to_table(i.reloptions)
				HAVING count(*) > 0
				UNION ALL
				SELECT format('SET TABLESPACE %I', spcname) FROM pg_tablespace WHERE oid = i.reltablespace
				UNION ALL
				SELECT format('ALTER COLUMN %s SET STATISTICS %s', a.attnum, to_jsonb(a)->>'attstattarget')
				FROM pg_attribute a
				WHERE a.attrelid = i.indexrelid AND (to_jsonb(a)->>'attstattarget')::int >= 0
			) setting (action)
			UNION ALL
			SELECT 9, 'pg_class'::regclass, i.indexrelid, format('ALTER TABLE %s %s %s', i.indrelid::regclass, mark.name, chr(1)), '', false, 'index', i.indrelid, i.relname::text
			FROM indexes i, (VALUES ('REPLICA IDENTITY USING INDEX'), ('CLUSTER ON')) mark (name)
			WHERE CASE mark.name WHEN 'CLUSTER ON' THEN i.indisclustered ELSE i.indisreplident END
			UNION ALL
			SELECT 9, 0, 0, format('ALTER TABLE ONLY %s %s TRIGGER %s', c.oid::regclass,
				CASE t.tgenabled WHEN 'D' THEN 'DISABLE' WHEN 'R' THEN 'ENABLE REPLICA' ELSE 'ENABLE ALWAYS' END, chr(1)), '', false, 'trigger', c.oid, t.tgname::text
			FROM columns c
			JOIN pg_trigger t ON t.tgrelid = c.oid AND NOT t.tgisinternal AND t.tgenabled <> 'O'
			JOIN dependents d ON d.classid = 'pg_trigger'::regclass AND d.objid = t.oid
			UNION ALL
			SELECT 10, 0, 0, format('COMMENT ON POLICY %s ON %s IS %L', chr(1), p.polrelid::regclass, obj_description(p.oid, 'pg_policy')), '', false, 'policy', p.polrelid, p.polname::text
			FROM pg_policy p
			WHERE obj_description(p.oid, 'pg_policy') IS NOT NULL AND EXISTS (
				SELECT 1
				FROM pg_depend d
				LEFT JOIN tables t ON t.oid = d.refobjid
				LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid AND a.attname = $3
				WHERE d.classid = 'pg_policy'::regclass AND d.objid = p.oid AND d.refclassid = 'pg_class'::regclass
					AND (a.attnum IS NOT NULL OR d.refobjid IN (SELECT oid FROM views))
			)
		)
		SELECT s.statement, s.grantee, s.of_type, s.rank >= 9, s.object_type, COALESCE(n.nspname, ''), COALESCE(o.relname, ''), s.object_name, ARRAY(
			SELECT DISTINCT a.attname::text
			FROM pg_depend d
			JOIN columns t ON t.oid = d.refobjid
			JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE d.refclassid = 'pg_class'::regclass AND a.attnum > 0 AND (d.classid = s.classid AND d.objid = s.objid
				-- The index of a constraint depends on the constraint alone
				OR d.classid = 'pg_constraint'::regclass AND s.classid = 'pg_class'::regclass AND d.objid IN (SELECT conoid FROM indexes WHERE indexrelid = s.objid)
				OR d.classid = 'pg_class'::regclass AND s.classid = 'pg_constraint'::regclass AND d.objid IN (SELECT indexrelid FROM indexes WHERE conoid = s.objid))
			ORDER BY 1
		)
		FROM statements s
		LEFT JOIN pg_class o ON o.oid = s.object_table
		LEFT JOIN pg_namespace n ON n.oid = o.relnamespace
		ORDER BY s.rank, s.statement
	`, table.Schema.Name, table.Name.Name, column)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dependents []database.PostgresColumnDependent
	for rows.Next() {
		var dependent database.PostgresColumnDependent
		var schema, name string
		if err := rows.Scan(&dependent.Statement, &dependent.Grantee, &dependent.OfType, &dependent.Late, &dependent.ObjectType, &schema, &name, &dependent.ObjectName, pq.Array(&dependent.Columns)); err != nil {
			return nil, err
		}
		dependent.ObjectTable = QualifiedName{Schema: NewIdentWithQuoteDetected(schema), Name: NewIdentWithQuoteDetected(name)}
		dependents = append(dependents, dependent)
	}
	return dependents, rows.Err()
}
