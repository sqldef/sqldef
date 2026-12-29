package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lib/pq"
	"github.com/sqldef/sqldef/v3/database"
)

// prepareTypeRecreation asks the catalog what would make the run fail or lose something when an
// enum type is created again, before the run takes any lock.
func (d *PostgresDatabase) prepareTypeRecreation(recreation database.PostgresTypeRecreation) (database.PostgresTypeAccess, string, error) {
	var access database.PostgresTypeAccess
	tx, err := d.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return access, "", err
	}
	defer tx.Rollback()
	// The role that runs the DDLs decides on the access. Without row_security, a policy that hides
	// rows is an error.
	for _, setting := range append(slices.Clone(d.generatorConfig.PostgresSettings), "SET LOCAL row_security = off") {
		if _, err := tx.Exec(setting); err != nil {
			return access, "", err
		}
	}

	obstacle, err := typeRecreationObstacle(tx, recreation)
	if err != nil || obstacle != "" {
		return access, obstacle, err
	}
	// Other statements of --before-apply may update the rows, so that the transaction has to tell
	if !d.generatorConfig.PostgresUpdatesBefore {
		obstacle, err = removedValueObstacle(tx, recreation)
		if err != nil || obstacle != "" {
			return access, obstacle, err
		}
	}
	if access, err = typeAccess(tx, recreation.Type, d.generatorConfig.PostgresUpdatesBefore); err != nil {
		return access, "", err
	}
	// Tables and other relations have a type of their name, too
	err = tx.QueryRow(`SELECT array_agg(typname::text) FROM pg_type WHERE typnamespace = $1::regnamespace AND typname LIKE '%\_sqldef\_old%'`,
		forceQuoteIdentifier(recreation.Type.Schema.Name)).Scan(pq.Array(&access.TakenNames))
	return access, "", err
}

// typeRecreationObstacle finds what depends on the type, on the columns that change their type, or
// on the row type of their tables, other than what the generator drops and what PostgreSQL
// maintains itself. It rebuilds the indexes, checks and statistics that read the columns, unless
// their expressions name the type. In a new order, the rows may not satisfy a check or a unique
// index, unless the generator has looked at its expression.
//
// An object of a parent table stands for those that its partitions inherit.
func typeRecreationObstacle(tx *sql.Tx, recreation database.PostgresTypeRecreation) (string, error) {
	const query = `
WITH RECURSIVE enum AS (
	SELECT t.oid, t.typarray, t.typowner, t.typnamespace
	FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
	WHERE n.nspname = $1 AND t.typname = $2
), part AS (
	SELECT p.kind, c.oid AS relid, p.name
	FROM unnest($3::text[], $4::text[], $5::text[], $6::text[]) AS p(kind, schema, relation, name)
	JOIN pg_namespace n ON n.nspname = p.schema
	JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = p.relation
), col AS (
	SELECT a.attrelid AS relid, a.attnum, a.attname, a.attinhcount::int, a.attrelid AS root, a.attnum AS rootnum,
		bool_or(part.kind = 'column') AS changes
	FROM part JOIN pg_attribute a ON a.attrelid = part.relid AND a.attname = part.name
	WHERE part.kind IN ('column', 'default')
	GROUP BY a.attrelid, a.attnum, a.attname, a.attinhcount
	UNION
	SELECT a.attrelid, a.attnum, a.attname, 0, col.root, col.rootnum, col.changes
	FROM col JOIN pg_inherits i ON i.inhparent = col.relid
	JOIN pg_class c ON c.oid = i.inhrelid AND (c.relispartition OR NOT col.changes)
	JOIN pg_attribute a ON a.attrelid = i.inhrelid AND a.attname = col.attname
), con AS (
	SELECT c.oid, c.conrelid, c.conname, c.convalidated
	FROM part JOIN pg_constraint c ON c.conrelid = part.relid AND c.conname = part.name
	WHERE part.kind = 'constraint'
	UNION
	SELECT c.oid, c.conrelid, c.conname, c.convalidated
	FROM con JOIN pg_inherits i ON i.inhparent = con.conrelid
	JOIN pg_constraint c ON c.conrelid = i.inhrelid AND c.conname = con.conname AND NOT c.conislocal
), idx AS (
	SELECT i.indexrelid, i.indexrelid AS root
	FROM part JOIN pg_index i ON i.indrelid = part.relid JOIN pg_class c ON c.oid = i.indexrelid AND c.relname = part.name
	WHERE part.kind = 'index'
	UNION
	SELECT i.inhrelid, idx.root FROM idx JOIN pg_inherits i ON i.inhparent = idx.indexrelid
), rebuilt AS (
	-- The indexes that PostgreSQL creates again with the column
	SELECT i.indexrelid
	FROM col JOIN pg_index i ON i.indrelid = col.relid
	WHERE col.changes AND (col.attnum = ANY (i.indkey) OR EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = i.indexrelid
		AND d.refclassid = 'pg_class'::regclass AND d.refobjid = col.relid AND d.refobjsubid = col.attnum))
	UNION
	SELECT indexrelid FROM idx
), clone AS (
	-- Those of a partition, which only take after the index of the parent, and the names that PostgreSQL gives them
	SELECT c.oid, c.relname, c.reloptions, c.reltablespace, i.indisclustered, i.indisreplident, con.oid AS conoid,
		parent.reloptions AS parentoptions, parent.reltablespace AS parenttablespace,
		partition.relname || CASE WHEN i.indisprimary THEN '_pkey' ELSE
			(SELECT string_agg('_' || a.attname, '' ORDER BY a.attnum) FROM pg_attribute a WHERE a.attrelid = c.oid)
			|| CASE con.contype WHEN 'u' THEN '_key' WHEN 'x' THEN '_excl' ELSE '_idx' END
		END AS defaultname
	FROM rebuilt JOIN pg_index i ON i.indexrelid = rebuilt.indexrelid JOIN pg_class c ON c.oid = i.indexrelid
	JOIN pg_class partition ON partition.oid = i.indrelid
	JOIN pg_inherits h ON h.inhrelid = c.oid JOIN pg_class parent ON parent.oid = h.inhparent
	LEFT JOIN pg_constraint con ON con.conindid = c.oid AND con.conrelid = i.indrelid AND con.contype IN ('p', 'u', 'x')
), def AS (
	SELECT col.*, d.oid, pg_get_expr(d.adbin, d.adrelid) AS expr
	FROM col JOIN pg_attribute a ON a.attrelid = col.relid AND a.attnum = col.attnum AND a.attgenerated = ''
	LEFT JOIN pg_attrdef d ON d.adrelid = col.relid AND d.adnum = col.attnum
), dependent AS (
	SELECT d.classid, d.objid, d.objsubid
	FROM pg_depend d JOIN enum ON d.refobjid IN (enum.oid, enum.typarray)
	WHERE d.refclassid = 'pg_type'::regclass AND NOT (d.classid = 'pg_type'::regclass AND d.objid = enum.typarray)
	UNION
	SELECT d.classid, d.objid, d.objsubid
	FROM pg_depend d JOIN col ON col.changes AND d.refobjid = col.relid AND d.refobjsubid = col.attnum
	WHERE d.refclassid = 'pg_class'::regclass
		AND d.classid <> 'pg_statistic_ext'::regclass
		AND NOT (d.classid = 'pg_constraint'::regclass AND d.objid IN (SELECT oid FROM pg_constraint WHERE contype IN ('p', 'u', 'n') OR contype = 'c' AND NOT $7))
		AND NOT (d.classid = 'pg_class'::regclass AND d.objid IN (SELECT indexrelid FROM pg_index WHERE NOT $7 OR NOT indisunique OR indexprs IS NULL AND indpred IS NULL))
	UNION
	SELECT d.classid, d.objid, d.objsubid
	FROM col JOIN pg_type t ON col.changes AND t.typrelid = col.relid
	JOIN pg_depend d ON d.refclassid = 'pg_type'::regclass AND d.refobjid IN (t.oid, t.typarray)
	WHERE d.classid = 'pg_class'::regclass AND (d.objsubid > 0 OR d.objid IN (SELECT indexrelid FROM pg_index))
		OR d.classid = 'pg_type'::regclass AND d.objid IN (SELECT oid FROM pg_type WHERE typtype = 'd')
)
SELECT reason FROM (
	SELECT 1, 'The connecting role does not own the type or cannot create one in its schema.'
	FROM enum WHERE NOT pg_has_role(typowner, 'USAGE') OR NOT has_schema_privilege(typnamespace, 'CREATE')
	UNION ALL
	SELECT 1, 'The connecting role cannot give a type to its owner ' || pg_get_userbyid(typowner) || '.'
	FROM enum JOIN pg_roles r ON r.rolname = current_user
	WHERE typowner <> r.oid AND pg_has_role(typowner, 'USAGE') AND NOT r.rolsuper AND NOT (has_schema_privilege(typowner, typnamespace, 'CREATE')
		AND pg_has_role(typowner, CASE WHEN current_setting('server_version_num')::int >= 160000 THEN 'SET' ELSE 'MEMBER' END))
	UNION ALL
	SELECT 2, 'The connecting role does not own ' || c.oid::regclass || ' or cannot create an index in its schema.'
	FROM pg_class c WHERE c.oid IN (SELECT relid FROM part UNION SELECT relid FROM col)
		AND (NOT pg_has_role(c.relowner, 'USAGE')
			OR NOT has_schema_privilege(c.relnamespace, 'CREATE') AND c.oid IN (SELECT relid FROM part WHERE kind = 'index'))
	UNION ALL
	SELECT 3, pg_describe_object('pg_class'::regclass, relid, attnum) || ' is an inherited one.'
	FROM col WHERE changes AND attinhcount > 0
	UNION ALL
	SELECT 4, pg_describe_object(classid, objid, objsubid) || ' depends on the type, and sqldef does not create it again.'
	FROM dependent
	WHERE NOT (classid = 'pg_class'::regclass AND (objid, objsubid) IN (SELECT relid, attnum FROM col WHERE changes))
		AND NOT (classid = 'pg_attrdef'::regclass AND objid IN (SELECT oid FROM def WHERE oid IS NOT NULL))
		AND NOT (classid = 'pg_constraint'::regclass AND objid IN (SELECT oid FROM con))
		AND NOT (classid = 'pg_class'::regclass AND objid IN (SELECT indexrelid FROM idx))
	UNION ALL
	SELECT 5, pg_describe_object('pg_class'::regclass, col.relid, col.attnum) || ' is part of a partition key.'
	FROM col JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.objid = col.relid AND d.objsubid = col.attnum AND d.deptype = 'i'
	JOIN pg_partitioned_table p ON d.refclassid = 'pg_class'::regclass AND d.refobjid = p.partrelid AND p.partrelid = col.relid
	WHERE col.changes
	UNION ALL
	SELECT 6, pg_describe_object('pg_class'::regclass, def.relid, def.attnum) || ' has another default than its parent.'
	FROM def JOIN def parent ON parent.relid = def.root AND parent.attnum = def.rootnum
	WHERE def.expr IS DISTINCT FROM parent.expr
	UNION ALL
	SELECT 7, 'The name ' || name || ' in a dependent expression does not name the type with the search_path of the connection.'
	FROM enum, unnest($8::text[]) AS name, parse_ident(name) AS ident
	WHERE cardinality(ident) = 1 AND typnamespace IS DISTINCT FROM (
		-- The type may only get the name in this run
		SELECT n.oid FROM unnest(current_schemas(true)) WITH ORDINALITY AS path(name, position) JOIN pg_namespace n ON n.nspname = path.name
		WHERE n.oid = typnamespace OR EXISTS (SELECT 1 FROM pg_type t WHERE t.typnamespace = n.oid AND t.typname = ident[1])
		ORDER BY position LIMIT 1)
	UNION ALL
	SELECT 7, pg_describe_object('pg_constraint'::regclass, oid, 0) || ' is not validated, which creating it again would do.'
	FROM con WHERE NOT convalidated
	UNION ALL
	SELECT 7, pg_describe_object('pg_constraint'::regclass, con.oid, 0) || ' has a comment, which sqldef does not restore in a partition.'
	FROM con JOIN pg_constraint c ON c.oid = con.oid
	WHERE NOT c.conislocal AND obj_description(c.oid, 'pg_constraint') IS NOT NULL
	UNION ALL
	SELECT 8, pg_describe_object('pg_class'::regclass, c.oid, 0) || ' has a tablespace, CLUSTER, a statistics target, operator class parameters or an extension to depend on, which sqldef does not restore.'
	FROM idx JOIN pg_class c ON c.oid = idx.indexrelid JOIN pg_index i ON i.indexrelid = c.oid
	WHERE c.reltablespace <> 0 OR i.indisclustered
		OR EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND (a.attstattarget >= 0 OR a.attoptions IS NOT NULL))
		OR EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'x')
	UNION ALL
	SELECT 8, pg_describe_object('pg_class'::regclass, oid, 0) || ' has a name, options, a tablespace, CLUSTER, REPLICA IDENTITY or a comment that the index of the parent table does not give it.'
	FROM clone
	WHERE reloptions IS DISTINCT FROM parentoptions OR reltablespace <> parenttablespace OR indisclustered OR indisreplident
		OR obj_description(oid, 'pg_class') IS NOT NULL OR obj_description(conoid, 'pg_constraint') IS NOT NULL
		-- PostgreSQL shortens a longer name, and adds a number to one that is taken
		OR octet_length(defaultname) < 64 AND rtrim(relname, '0123456789') <> defaultname
	UNION ALL
	SELECT 9, pg_describe_object('pg_class'::regclass, i.indexrelid, 0) || ' has a statistics target or an extension to depend on, which PostgreSQL resets.'
	FROM rebuilt i
	WHERE EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = i.indexrelid AND a.attstattarget >= 0)
		OR EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = 'pg_class'::regclass AND x.objid = i.indexrelid AND x.deptype = 'x')
	UNION ALL
	SELECT 9, pg_describe_object('pg_class'::regclass, a.attrelid, a.attnum) || ' has a storage or a compression of its own, which PostgreSQL resets.'
	FROM col JOIN pg_attribute a ON a.attrelid = col.relid AND a.attnum = col.attnum JOIN pg_type t ON t.oid = a.atttypid
	WHERE col.changes AND (a.attstorage <> t.typstorage OR to_jsonb(a)->>'attcompression' <> '')
	UNION ALL
	SELECT 9, pg_describe_object('pg_statistic_ext'::regclass, s.oid, 0) || ' has a statistics target, which PostgreSQL resets.'
	FROM pg_statistic_ext s JOIN col ON col.changes AND s.stxrelid = col.relid AND (to_jsonb(s)->>'stxstattarget')::int >= 0
	WHERE EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_statistic_ext'::regclass AND d.objid = s.oid
		AND d.refclassid = 'pg_class'::regclass AND d.refobjid = col.relid AND d.refobjsubid = col.attnum)
) AS obstacle(priority, reason)
ORDER BY priority, reason
LIMIT 1`

	var kinds, schemas, relations, names []string
	add := func(kind string, parts []database.PostgresTablePart) {
		for _, part := range parts {
			kinds = append(kinds, kind)
			schemas = append(schemas, part.Table.Schema.Name)
			relations = append(relations, part.Table.Name.Name)
			names = append(names, part.Name)
		}
	}
	add("column", recreation.Columns)
	add("default", recreation.Defaults)
	add("constraint", recreation.Constraints)
	add("index", recreation.Indexes)

	var obstacle string
	err := tx.QueryRow(query, recreation.Type.Schema.Name, recreation.Type.Name.Name,
		pq.Array(kinds), pq.Array(schemas), pq.Array(relations), pq.Array(names), recreation.Reordered, pq.Array(recreation.WrittenNames)).Scan(&obstacle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return obstacle, err
}

// removedValueObstacle finds a row with a value that the new type does not have
func removedValueObstacle(tx *sql.Tx, recreation database.PostgresTypeRecreation) (string, error) {
	if len(recreation.RemovedValues) == 0 {
		return "", nil
	}
	typeName := forceQuoteIdentifier(recreation.Type.Schema.Name) + "." + forceQuoteIdentifier(recreation.Type.Name.Name)
	for _, column := range recreation.Columns {
		table := forceQuoteIdentifier(column.Table.Schema.Name) + "." + forceQuoteIdentifier(column.Table.Name.Name)
		name := forceQuoteIdentifier(column.Name)
		var isArray bool
		if err := tx.QueryRow(`SELECT atttypid <> $1::regtype FROM pg_attribute WHERE attrelid = $2::regclass AND attname = $3`,
			typeName, table, column.Name).Scan(&isArray); err != nil {
			return "", err
		}
		condition := fmt.Sprintf("%s = ANY ($1::%s[])", name, typeName)
		if isArray {
			condition = fmt.Sprintf("%s && $1::%s[]", name, typeName)
		}
		var used bool
		if err := tx.QueryRow(fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s WHERE %s)", table, condition),
			pq.Array(recreation.RemovedValues)).Scan(&used); err != nil {
			return "", err
		}
		if used {
			return fmt.Sprintf("Rows of %s.%s have a removed value (%s). Update them first.",
				column.Table.RawString(), column.Name, strings.Join(recreation.RemovedValues, ", ")), nil
		}
	}
	return "", nil
}

// typeAccess compares the owner and the privileges of a type with those that a type gets when the
// connecting role creates it, which ALTER DEFAULT PRIVILEGES can change. With byAnyRole, another role
// may create it, as statements of --before-apply such as set_config can change the role.
func typeAccess(tx *sql.Tx, name database.QualifiedName, byAnyRole bool) (database.PostgresTypeAccess, error) {
	var access database.PostgresTypeAccess
	rows, err := tx.Query(`
WITH enum AS (
	SELECT t.typowner, t.typacl, t.typnamespace, r.oid AS creator
	FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
	JOIN pg_roles r ON r.rolname = current_user
	WHERE n.nspname = $1 AND t.typname = $2
), old AS (
	SELECT a.grantee, bool_or(a.is_grantable) AS grantable
	FROM enum, aclexplode(coalesce(typacl, acldefault('T', typowner))) a
	WHERE a.grantee <> typowner
	GROUP BY a.grantee
), creators AS (
	SELECT creator AS role FROM enum
	UNION
	-- The other roles without default privileges all give the same ones
	SELECT oid FROM pg_roles WHERE $3 AND (oid IN (SELECT defaclrole FROM pg_default_acl WHERE defaclobjtype = 'T')
		OR oid = (SELECT min(oid::bigint) FROM pg_roles WHERE oid NOT IN (SELECT defaclrole FROM pg_default_acl WHERE defaclobjtype = 'T')))
), new AS (
	SELECT creators.role AS creator, a.grantee, bool_or(a.is_grantable) AS grantable
	FROM enum
	CROSS JOIN creators
	CROSS JOIN LATERAL (
		SELECT coalesce((SELECT defaclacl FROM pg_default_acl WHERE defaclrole = creators.role AND defaclnamespace = 0 AND defaclobjtype = 'T'),
			acldefault('T', creators.role)) AS acl
		UNION ALL
		SELECT defaclacl FROM pg_default_acl WHERE defaclrole = creators.role AND defaclnamespace = typnamespace AND defaclobjtype = 'T'
	) acls
	CROSS JOIN LATERAL aclexplode(acls.acl) a
	WHERE a.grantee NOT IN (typowner, creators.role)
	GROUP BY creators.role, a.grantee
), change AS (
	SELECT 'owner' AS kind, typowner AS role, false AS grantable FROM enum WHERE typowner <> creator OR $3
	UNION
	SELECT 'revoke', grantee, false FROM new WHERE (grantee, grantable) NOT IN (SELECT grantee, grantable FROM old)
	UNION
	SELECT 'grant', grantee, grantable FROM old CROSS JOIN creators
	WHERE (grantee, grantable) NOT IN (SELECT grantee, grantable FROM new WHERE creator = creators.role)
)
SELECT kind, CASE WHEN role = 0 THEN '' ELSE pg_get_userbyid(role) END AS role, grantable
FROM change ORDER BY kind, role`, name.Schema.Name, name.Name.Name, byAnyRole)
	if err != nil {
		return access, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, role string
		var grantable bool
		if err := rows.Scan(&kind, &role, &grantable); err != nil {
			return access, err
		}
		switch kind {
		case "owner":
			access.Owner = role
		case "revoke":
			access.Revoked = append(access.Revoked, role)
		case "grant":
			access.Granted = append(access.Granted, database.PostgresTypeGrant{Grantee: role, WithGrantOption: grantable})
		}
	}
	return access, rows.Err()
}
