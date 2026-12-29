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

func (d *PostgresDatabase) isSameGenerationExpression(table QualifiedName, column, expression string, columns map[string]string) (bool, error) {
	return d.areSameGenerationExpressions(table, column, "", expression, columns)
}

// areSameGenerationExpressions has PostgreSQL store both expressions in a temporary table, which is
// always rolled back, and compares what it reads back. An empty expression is that of the column.
func (d *PostgresDatabase) areSameGenerationExpressions(table QualifiedName, column, expression, other string, columns map[string]string) (bool, error) {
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
	if expression == "" {
		if err := addColumn("sqldef_current", current); err != nil {
			return false, err
		}
	}
	for oldName, newName := range util.CanonicalMapIter(columns) {
		if _, err := tx.Exec(fmt.Sprintf("ALTER TABLE pg_temp.sqldef_generated RENAME COLUMN %s TO %s", pq.QuoteIdentifier(oldName), pq.QuoteIdentifier(newName))); err != nil {
			return false, err
		}
	}
	if expression != "" {
		if err := addColumn("sqldef_current", expression); err != nil {
			return false, err
		}
		if current, _, err = storedExpression("sqldef_current"); err != nil {
			return false, err
		}
	}
	if err := addColumn("sqldef_desired", other); err != nil {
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
			)
	`, name, column).Scan(&limits.NoVirtualSetExpression, &limits.PartitionExpressions); err != nil {
		return limits, err
	}
	var err error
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
			FROM pg_constraint f
			JOIN attributes a ON a.attrelid = f.confrelid AND a.attnum = ANY (f.confkey)
			WHERE f.contype = 'f' AND f.conparentid = 0 AND f.conrelid = c.oid
		)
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
		)
		SELECT EXISTS (
			SELECT 1
			FROM columns c
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $2 AND NOT a.attisdropped
			JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = a.attrelid AND d.refobjsubid = a.attnum
			WHERE d.deptype = 'n' AND d.classid NOT IN ('pg_class'::regclass, 'pg_rewrite'::regclass, 'pg_constraint'::regclass,
				'pg_trigger'::regclass, 'pg_policy'::regclass, 'pg_statistic_ext'::regclass, 'pg_attrdef'::regclass)
		)
	`, name, column).Scan(&limits.OtherReaders)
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
		WITH RECURSIVE tables AS (
			SELECT c.oid, 0 AS depth
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2
			UNION ALL
			SELECT i.inhrelid, t.depth + 1
			FROM pg_inherits i
			JOIN tables t ON t.oid = i.inhparent
		), columns AS (
			SELECT t.oid, t.depth, a.attnum, a.attacl, a.attoptions, a.attstorage, typ.typstorage, a.attnotnull,
				to_jsonb(a)->>'attcompression' AS attcompression, (to_jsonb(a)->>'attstattarget')::int AS attstattarget,
				format('ALTER TABLE ONLY %s ALTER COLUMN %I SET', t.oid::regclass, a.attname) AS set_column
			FROM tables t
			JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = $3 AND NOT a.attisdropped
			JOIN pg_type typ ON typ.oid = a.atttypid
		), dependents AS (
			SELECT DISTINCT d.classid, d.objid
			FROM columns c
			JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid AND d.refobjsubid = c.attnum
		), constraints AS (
			SELECT con.*, c.depth
			FROM dependents d
			JOIN pg_constraint con ON d.classid = 'pg_constraint'::regclass AND con.oid = d.objid
			JOIN columns c ON c.oid = con.conrelid
			WHERE con.contype IN ('c', 'f', 'p', 'u', 'x')
		), indexes AS (
			SELECT i.*, c.depth, ic.relname, con.oid AS conoid
			FROM pg_index i
			JOIN columns c ON c.oid = i.indrelid
			JOIN pg_class ic ON ic.oid = i.indexrelid
			LEFT JOIN constraints con ON con.conindid = i.indexrelid AND con.conrelid = i.indrelid
			WHERE con.oid IS NOT NULL OR EXISTS (SELECT 1 FROM dependents d WHERE d.classid = 'pg_class'::regclass AND d.objid = i.indexrelid)
		), statistics AS (
			SELECT s.*, format('%I.%I', n.nspname, s.stxname) AS name, (to_jsonb(s)->>'stxstattarget')::int AS target
			FROM dependents d
			JOIN pg_statistic_ext s ON d.classid = 'pg_statistic_ext'::regclass AND s.oid = d.objid
			JOIN pg_namespace n ON n.oid = s.stxnamespace
		), statements (rank, depth, classid, objid, statement, grantee, of_type, object_type, object_table, object_name) AS (
			SELECT CASE WHEN contype = 'f' THEN 9 ELSE 1 END, depth, 'pg_constraint'::regclass, oid, format('ALTER TABLE %s ADD CONSTRAINT %I %s', conrelid::regclass, conname, pg_get_constraintdef(oid)), '', false, '', 0::oid, ''
			FROM constraints
			WHERE depth > 0 AND conparentid = 0 AND coninhcount = 0
			UNION ALL
			SELECT 2, depth, 'pg_class'::regclass, indexrelid, pg_get_indexdef(indexrelid), '', false, '', 0, ''
			FROM indexes
			WHERE depth > 0 AND conoid IS NULL AND NOT EXISTS (SELECT 1 FROM pg_inherits h WHERE h.inhrelid = indexrelid)
			UNION ALL
			SELECT 3, depth, 'pg_constraint'::regclass, oid, format('COMMENT ON CONSTRAINT %I ON %s IS %L', conname, conrelid::regclass, obj_description(oid, 'pg_constraint')), '', false, '', 0, ''
			FROM constraints
			WHERE depth > 0 AND contype <> 'f' AND obj_description(oid, 'pg_constraint') IS NOT NULL
			UNION ALL
			SELECT 3, depth, 'pg_class'::regclass, indexrelid, format('COMMENT ON INDEX %s IS %L', indexrelid::regclass, obj_description(indexrelid, 'pg_class')), '', false, '', 0, ''
			FROM indexes
			WHERE depth > 0 AND obj_description(indexrelid, 'pg_class') IS NOT NULL
			UNION ALL
			SELECT 3, 0, 'pg_statistic_ext'::regclass, oid, pg_get_statisticsobjdef(oid), '', false, '', 0, ''
			FROM statistics
			UNION ALL
			SELECT 4, 0, 'pg_statistic_ext'::regclass, oid, format('ALTER STATISTICS %s SET STATISTICS %s', name, target), '', false, '', 0, ''
			FROM statistics
			WHERE target >= 0
			UNION ALL
			SELECT 5, 0, 'pg_statistic_ext'::regclass, oid, format('COMMENT ON STATISTICS %s IS %L', name, obj_description(oid, 'pg_statistic_ext')), '', false, '', 0, ''
			FROM statistics
			WHERE obj_description(oid, 'pg_statistic_ext') IS NOT NULL
			UNION ALL
			SELECT 6, depth, 0, 0, format('%s STORAGE %s', set_column, CASE attstorage WHEN 'p' THEN 'PLAIN' WHEN 'e' THEN 'EXTERNAL' WHEN 'm' THEN 'MAIN' ELSE 'EXTENDED' END), '', true, '', 0, ''
			FROM columns
			WHERE attstorage <> typstorage
			UNION ALL
			SELECT 6, depth, 0, 0, format('%s COMPRESSION %s', set_column, CASE attcompression WHEN 'p' THEN 'pglz' ELSE 'lz4' END), '', true, '', 0, ''
			FROM columns
			WHERE attcompression <> ''
			UNION ALL
			SELECT 6, depth, 0, 0, format('%s (%s = %s)', set_column, option_name, option_value), '', false, '', 0, ''
			FROM columns, pg_options_to_table(attoptions)
			-- The others, such as pg_attver, are the server's own
			WHERE option_name IN ('n_distinct', 'n_distinct_inherited')
			UNION ALL
			SELECT 6, depth, 0, 0, format('%s STATISTICS %s', set_column, attstattarget), '', false, '', 0, ''
			FROM columns
			WHERE depth > 0 AND attstattarget >= 0
			UNION ALL
			SELECT 6, depth, 0, 0, format('%s NOT NULL', set_column), '', false, '', 0, ''
			FROM columns
			WHERE depth > 0 AND attnotnull AND NOT (SELECT attnotnull FROM columns WHERE depth = 0)
			UNION ALL
			SELECT 7, c.depth, 0, 0, format('GRANT %s (%I) ON TABLE %s TO %s%s', acl.privilege_type, $3::text, c.oid::regclass,
				CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE acl.grantee::regrole::text END,
				CASE WHEN acl.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END),
				CASE WHEN c.depth > 0 THEN '' WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(acl.grantee)::text END, false, '', 0, ''
			FROM columns c, aclexplode(c.attacl) acl
			UNION ALL
			SELECT 8, depth, 0, 0, format('COMMENT ON COLUMN %s.%I IS %L', oid::regclass, $3::text, col_description(oid, attnum)), '', false, '', 0, ''
			FROM columns
			WHERE depth > 0 AND col_description(oid, attnum) IS NOT NULL
			UNION ALL
			SELECT 10, depth, 'pg_constraint'::regclass, oid, format('COMMENT ON CONSTRAINT %I ON %s IS %L', conname, conrelid::regclass, obj_description(oid, 'pg_constraint')), '', false, '', 0, ''
			FROM constraints
			WHERE depth > 0 AND contype = 'f' AND obj_description(oid, 'pg_constraint') IS NOT NULL
			UNION ALL
			SELECT 10, i.depth, 'pg_class'::regclass, i.indexrelid, format('ALTER TABLE %s %s %I', i.indrelid::regclass, mark.name, i.relname), '', false,
				CASE WHEN i.depth = 0 THEN 'index' ELSE '' END, i.indrelid, i.relname::text
			FROM indexes i, (VALUES ('REPLICA IDENTITY USING INDEX'), ('CLUSTER ON')) mark (name)
			WHERE CASE mark.name WHEN 'CLUSTER ON' THEN i.indisclustered ELSE i.indisreplident END
			UNION ALL
			SELECT 10, c.depth, 0, 0, format('ALTER TABLE ONLY %s %s TRIGGER %I', c.oid::regclass,
				CASE t.tgenabled WHEN 'D' THEN 'DISABLE' WHEN 'R' THEN 'ENABLE REPLICA' ELSE 'ENABLE ALWAYS' END, t.tgname), '', false, 'trigger', c.oid, t.tgname::text
			FROM columns c
			JOIN pg_trigger t ON t.tgrelid = c.oid AND (NOT t.tgisinternal OR (to_jsonb(t)->>'tgparentid')::oid <> 0) AND t.tgenabled <> 'O'
			-- The trigger of a partition depends on that of the partitioned table alone
			JOIN pg_trigger read ON read.oid = t.oid OR (to_jsonb(t)->>'tgparentid')::oid <> 0 AND read.tgname = t.tgname
			JOIN dependents d ON d.classid = 'pg_trigger'::regclass AND d.objid = read.oid
			UNION ALL
			SELECT 11, 0, 0, 0, format('COMMENT ON POLICY %I ON %s IS %L', p.polname, p.polrelid::regclass, obj_description(p.oid, 'pg_policy')), '', false, 'policy', p.polrelid, p.polname::text
			FROM dependents d
			JOIN pg_policy p ON d.classid = 'pg_policy'::regclass AND p.oid = d.objid
			WHERE obj_description(p.oid, 'pg_policy') IS NOT NULL
		)
		SELECT s.statement, s.grantee, s.of_type, s.rank >= 9, s.object_type, COALESCE(n.nspname, ''), COALESCE(o.relname, ''), s.object_name, ARRAY(
			SELECT DISTINCT a.attname::text
			FROM pg_depend d
			JOIN tables t ON t.oid = d.refobjid
			JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE d.refclassid = 'pg_class'::regclass AND a.attnum > 0 AND (d.classid = s.classid AND d.objid = s.objid
				-- The index of a constraint depends on the constraint alone
				OR d.classid = 'pg_constraint'::regclass AND s.classid = 'pg_class'::regclass AND d.objid IN (SELECT conoid FROM indexes WHERE indexrelid = s.objid))
			ORDER BY 1
		)
		FROM statements s
		LEFT JOIN pg_class o ON o.oid = s.object_table
		LEFT JOIN pg_namespace n ON n.oid = o.relnamespace
		ORDER BY s.rank, s.depth, s.statement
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
