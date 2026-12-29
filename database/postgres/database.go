package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/sqldef/sqldef/v3/database"
	schemaLib "github.com/sqldef/sqldef/v3/schema"
	"github.com/sqldef/sqldef/v3/util"
)

type (
	QualifiedName = database.QualifiedName
)

var (
	NewIdentWithQuoteDetected = database.NewIdentWithQuoteDetected
)

const indent = "    "

type PostgresDatabase struct {
	config           database.Config
	generatorConfig  database.GeneratorConfig
	db               *sql.DB
	defaultSchema    *string
	hasConperiod     *bool           // cached: whether pg_constraint has conperiod column (PG18+)
	hasIndnkeyatts   *bool           // cached: whether pg_index has indnkeyatts column (PG11+)
	defaultOpclasses map[string]bool // cached: see defaultOperatorClasses()
	// unreadableGeneratedColumns is what the last export set, shared with the generator config
	unreadableGeneratedColumns map[string]bool
}

func NewDatabase(config database.Config) (database.Database, error) {
	dsn := postgresBuildDSN(config)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open PostgreSQL connection: %w", err)
	}

	return &PostgresDatabase{
		db:                         db,
		config:                     config,
		unreadableGeneratedColumns: map[string]bool{},
	}, nil
}

func (d *PostgresDatabase) SetGeneratorConfig(config database.GeneratorConfig) {
	if d.defaultOpclasses == nil {
		d.defaultOpclasses = map[string]bool{}
	}
	config.PostgresDefaultOperatorClasses = d.defaultOpclasses
	config.PostgresUnreadableGeneratedColumns = d.unreadableGeneratedColumns
	config.PostgresDatePartIsExtractAlias = false
	config.PostgresSetExpression = false
	var serverVersionNum int
	if err := d.db.QueryRow("SHOW server_version_num").Scan(&serverVersionNum); err != nil {
		slog.Warn(
			"Failed to get PostgreSQL server_version_num; EXTRACT and date_part are compared as different expressions, and generated columns are recreated to change their expressions",
			"error", err,
		)
	} else {
		config.PostgresDatePartIsExtractAlias = datePartIsExtractAlias(serverVersionNum)
		config.PostgresSetExpression = serverVersionNum >= setExpressionVersionNum
		slog.Debug(
			"Determined whether date_part is an alias of EXTRACT",
			"server_version_num", serverVersionNum,
			"date_part_is_extract_alias", config.PostgresDatePartIsExtractAlias,
		)
	}
	config.PostgresColumnDependents = d.columnDependents
	config.PostgresTimeZone = nil
	var timeZone string
	if err := d.db.QueryRow("SHOW timezone").Scan(&timeZone); err != nil {
		slog.Debug("Failed to get the time zone", "error", err)
	} else if location, err := time.LoadLocation(timeZone); err != nil {
		slog.Debug("Unknown time zone", "error", err)
	} else {
		config.PostgresTimeZone = location
	}
	d.generatorConfig = config
	// Sync TargetSchema to d.config for backward compatibility
	// (other methods read from d.config.TargetSchema)
	d.config.TargetSchema = config.TargetSchema
}

// PostgreSQL 14 changed EXTRACT to return numeric, while date_part still returns double precision.
const extractReturnsNumericVersionNum = 140000

const setExpressionVersionNum = 170000

func datePartIsExtractAlias(serverVersionNum int) bool {
	return serverVersionNum < extractReturnsNumericVersionNum
}

// refreshDefaultOperatorClasses reloads the default operator class of every access method, keyed by
// "<access method>.<operator class>". pg_get_indexdef() omits an operator class from its output when
// it's the default one, so the generator needs this to tell an omitted operator class apart from a
// removed one.
//
// The map is the very one handed out to every GeneratorConfig copy, so it's refilled in place:
// an extension that the schema itself installs (pgvector, say) registers operator classes that
// weren't in the catalog when the config was built.
func (d *PostgresDatabase) refreshDefaultOperatorClasses() {
	if d.defaultOpclasses == nil {
		return
	}
	rows, err := d.db.Query(`
		SELECT am.amname, opc.opcname
		FROM pg_opclass opc
		JOIN pg_am am ON am.oid = opc.opcmethod
		WHERE opc.opcdefault
	`)
	if err != nil {
		slog.Debug("Failed to get default operator classes", "error", err)
		return
	}
	defer rows.Close()
	opclasses := map[string]bool{}
	for rows.Next() {
		var accessMethod, opclass string
		if err := rows.Scan(&accessMethod, &opclass); err != nil {
			slog.Debug("Failed to scan default operator classes", "error", err)
			return
		}
		opclasses[strings.ToLower(accessMethod)+"."+strings.ToLower(opclass)] = true
	}
	clear(d.defaultOpclasses)
	maps.Copy(d.defaultOpclasses, opclasses)
}

func (d *PostgresDatabase) GetGeneratorConfig() database.GeneratorConfig {
	return d.generatorConfig
}

// supportsConperiod returns true if pg_constraint has the conperiod column (PG18+).
// The result is cached after the first call.
func (d *PostgresDatabase) supportsConperiod() bool {
	if d.hasConperiod != nil {
		return *d.hasConperiod
	}
	var exists bool
	err := d.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM pg_attribute
			WHERE attrelid = 'pg_constraint'::regclass AND attname = 'conperiod'
		)
	`).Scan(&exists)
	if err != nil {
		exists = false
	}
	d.hasConperiod = &exists
	return exists
}

// supportsIndexIncluding returns true if pg_index has the indnkeyatts column (PG11+), which is
// also the version that introduced INCLUDE columns. The result is cached after the first call.
func (d *PostgresDatabase) supportsIndexIncluding() bool {
	if d.hasIndnkeyatts != nil {
		return *d.hasIndnkeyatts
	}
	var exists bool
	err := d.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM pg_attribute
			WHERE attrelid = 'pg_index'::regclass AND attname = 'indnkeyatts'
		)
	`).Scan(&exists)
	if err != nil {
		exists = false
	}
	d.hasIndnkeyatts = &exists
	return exists
}

// SetupSession turns off function body validation while the DDLs are applied. A function
// body is validated against the objects it references, and functions are created before the
// tables they read, so a SQL-language function would fail to be created on an empty database.
// pg_dump turns the check off for the same reason. A server that does not support the setting,
// such as Aurora DSQL, has no check to turn off.
func (d *PostgresDatabase) SetupSession(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "SET check_function_bodies = off")
	if isFeatureNotSupported(err) {
		return nil
	}
	return err
}

func isFeatureNotSupported(err error) bool {
	pqErr, ok := errors.AsType[*pq.Error](err)
	return ok && pqErr.Code == pqerror.FeatureNotSupported
}

func (d *PostgresDatabase) GetTransactionQueries() database.TransactionQueries {
	return database.TransactionQueries{
		Begin:    "BEGIN",
		Commit:   "COMMIT",
		Rollback: "ROLLBACK",
	}
}

func (d *PostgresDatabase) GetConfig() database.Config {
	return d.config
}

func (d *PostgresDatabase) ExportDDLs() (string, error) {
	// The generator compares the exported DDLs right after this, so the catalog is read here to
	// pick up operator classes registered since the generator config was built.
	d.refreshDefaultOperatorClasses()

	var ddls []string

	schemaDDLs, err := d.schemas()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, schemaDDLs...)

	extensionDDLs, err := d.extensions()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, extensionDDLs...)

	typeDDLs, err := d.types()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, typeDDLs...)

	domainDDLs, err := d.domains()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, domainDDLs...)

	sequenceDDLs, err := d.sequences()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, sequenceDDLs...)

	functionDDLs, err := d.functions()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, functionDDLs...)

	tableNames, err := d.tableNames()
	if err != nil {
		return "", err
	}

	cache, err := d.buildTableDDLComponentsCache(tableNames)
	if err != nil {
		return "", err
	}
	d.omitUnreadableExpressions(tableNames, cache)
	tableDDLs, err := database.ConcurrentMapFuncWithError(
		tableNames,
		d.config.DumpConcurrency,
		func(tableName string) (string, error) {
			return d.exportTableDDL(tableName, cache)
		})
	if err != nil {
		return "", err
	}
	ddls = append(ddls, tableDDLs...)

	// Export partition child tables (CREATE TABLE ... PARTITION OF)
	partitionDDLs, err := d.partitionChildTables()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, partitionDDLs...)

	triggerDDLs, err := d.triggers()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, triggerDDLs...)

	viewDDLs, err := d.views()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, viewDDLs...)

	matViewDDLs, err := d.materializedViews()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, matViewDDLs...)

	seqPrivilegeDDLs, err := d.sequencePrivileges()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, seqPrivilegeDDLs...)

	ownerDDLs, err := d.objectOwners()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, ownerDDLs...)

	return strings.Join(ddls, "\n\n"), nil
}

// objectOwners exports ALTER TABLE ... OWNER TO statements for tables, views,
// and materialized views when owners or privileges are managed. Every owner is exported, even an
// unmanaged one: the generator needs it to leave an unmanaged role's object alone and to restore
// the owner of a recreated view. schema.FilterOwners keeps only the managed ones in --export.
// Extension-owned objects are excluded.
func (d *PostgresDatabase) objectOwners() ([]string, error) {
	if !d.generatorConfig.ManagesOwners() && !d.generatorConfig.ManagesPrivileges() {
		return nil, nil
	}

	// The relkind, relpersistence and relispartition filters have to agree with tableNames() and
	// views(): an owner exported for an object those skip has no CREATE to attach to, and the
	// generator aborts with "ALTER TABLE ... OWNER TO performed before CREATE TABLE".
	relkinds := "'r'"
	partitions := ""
	if d.config.SkipPartition {
		partitions = "AND c.relispartition = false"
	} else {
		relkinds += ", 'p'"
	}
	if !d.config.SkipView {
		relkinds += ", 'v', 'm'"
	}
	query := fmt.Sprintf(`
		SELECT
			n.nspname AS schema_name,
			c.relname AS relation_name,
			pg_get_userbyid(c.relowner) AS owner
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN (%s)
		AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'sys')
		AND c.relpersistence IN ('p', 'u')
		%s
		AND NOT EXISTS (
			SELECT 1 FROM pg_depend dep
			WHERE dep.classid = 'pg_class'::regclass AND dep.objid = c.oid AND dep.deptype = 'e'
		)
		ORDER BY n.nspname, c.relname
	`, relkinds, partitions)

	rows, err := d.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to query object owners: %w", err)
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var schemaName, relationName, owner string
		if err := rows.Scan(&schemaName, &relationName, &owner); err != nil {
			return nil, fmt.Errorf("failed to scan object owner row: %w", err)
		}
		// Apply the same TargetSchema filter as the other export helpers
		// (tables, sequences, types, domains, ...). Without this, owners of
		// objects in schemas outside TargetSchema leak into the export and the
		// generator aborts with "ALTER TABLE ... OWNER TO performed before
		// CREATE TABLE" because there is no matching CREATE in the desired DDL.
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, schemaName) {
			continue
		}
		objName := fmt.Sprintf("%s.%s", d.quoteIdentifierIfNeeded(schemaName), d.quoteIdentifierIfNeeded(relationName))
		ddls = append(ddls, fmt.Sprintf("ALTER TABLE %s OWNER TO %s;", objName, d.quoteIdentifierIfNeeded(owner)))
	}

	return ddls, rows.Err()
}

// sequencePrivileges exports GRANT ... ON SEQUENCE statements for the managed
// roles. Sequences are not managed as objects by psqldef, so their privileges
// are emitted as standalone GRANTs rather than attached to an object's DDL.
// Extension-owned sequences are excluded, mirroring how psqldef skips
// extension-owned objects elsewhere.

// managedGranteeArgs returns the SQL role-filter array for privilege export.
// In legacy managed_roles mode it returns the role list (SQL-side filtering);
// with manage.privilege it returns NULL so every grantee is fetched and
// filtered in Go via the regexp rules (isExportedGrantee).
func (d *PostgresDatabase) managedGranteeArgs() any {
	if d.generatorConfig.ManagePrivileges != nil {
		return pq.Array([]string(nil))
	}
	return pq.Array(d.generatorConfig.ManagedRoles)
}

// isExportedGrantee reports whether a fetched grantee's privileges belong in
// the export under manage.privilege; in legacy mode SQL already filtered.
func (d *PostgresDatabase) isExportedGrantee(grantee string) bool {
	if d.generatorConfig.ManagePrivileges == nil {
		return true
	}
	_, matched := database.MatchManageObjectRule(*d.generatorConfig.ManagePrivileges, grantee)
	return matched
}

func (d *PostgresDatabase) sequencePrivileges() ([]string, error) {
	if !d.generatorConfig.ManagesPrivileges() {
		return nil, nil
	}

	// The ACL holds one entry per grantor; see getPrivilegeDefsForTables.
	const query = `
		WITH sequence_privileges AS (
			SELECT
				n.nspname || '.' || c.relname AS seq_name,
				CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(acl.grantee) END AS grantee,
				bool_or(acl.is_grantable) AS is_grantable,
				acl.privilege_type
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			CROSS JOIN LATERAL aclexplode(c.relacl) AS acl
			WHERE c.relkind = 'S'
			AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			AND acl.grantee <> c.relowner
			AND NOT EXISTS (
				SELECT 1 FROM pg_depend dep
				WHERE dep.classid = 'pg_class'::regclass AND dep.objid = c.oid AND dep.deptype = 'e'
			)
			GROUP BY n.nspname, c.relname, acl.grantee, acl.privilege_type
		)
		SELECT
			seq_name, grantee, is_grantable,
			string_agg(privilege_type, ', ' ORDER BY privilege_type) AS privileges
		FROM sequence_privileges
		WHERE $1::text[] IS NULL OR grantee = ANY($1::text[])
		GROUP BY seq_name, grantee, is_grantable
		ORDER BY seq_name, grantee, is_grantable
	`

	rows, err := d.db.Query(query, d.managedGranteeArgs())
	if err != nil {
		return nil, fmt.Errorf("failed to query sequence privileges: %w", err)
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var seqName, grantee, privileges string
		var isGrantable bool
		if err := rows.Scan(&seqName, &grantee, &isGrantable, &privileges); err != nil {
			return nil, fmt.Errorf("failed to scan sequence privilege row: %w", err)
		}
		if !d.isExportedGrantee(grantee) {
			continue
		}

		escapedGrantee := grantee
		if grantee != "PUBLIC" {
			// PUBLIC is a special keyword and should not be quoted
			escapedGrantee = d.quoteIdentifierIfNeeded(grantee)
		}

		grant := fmt.Sprintf("GRANT %s ON SEQUENCE %s TO %s", privileges, seqName, escapedGrantee)
		if isGrantable {
			grant += " WITH GRANT OPTION"
		}
		ddls = append(ddls, grant+";")
	}

	return ddls, rows.Err()
}

func (d *PostgresDatabase) tableNames() ([]string, error) {
	// When SkipPartition is true, exclude partitioned parent tables (relkind='p').
	// Otherwise, include both regular tables ('r') and partitioned parent tables ('p').
	relkindCondition := "c.relkind in ('r', 'p')"
	if d.config.SkipPartition {
		relkindCondition = "c.relkind = 'r'"
	}

	query := fmt.Sprintf(`
		SELECT n.nspname AS table_schema, relname AS table_name FROM pg_catalog.pg_class c
		INNER JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		WHERE n.nspname NOT IN ('information_schema', 'pg_catalog', 'sys')
		AND %s
		AND c.relpersistence IN ('p', 'u')
		AND c.relispartition = false
		AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE c.oid = d.objid AND d.classid = (SELECT oid FROM pg_catalog.pg_class WHERE relname = 'pg_class') AND d.deptype = 'e')
		ORDER BY n.nspname ASC, relname ASC;
	`, relkindCondition)

	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := []string{}
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, schema) {
			continue
		}
		tables = append(tables, schema+"."+name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

// partitionChildTables exports CREATE TABLE ... PARTITION OF statements for partition child tables
func (d *PostgresDatabase) partitionChildTables() ([]string, error) {
	// Skip partition child tables when SkipPartition is enabled
	if d.config.SkipPartition {
		return []string{}, nil
	}

	// Query partition child tables with their parent table name and partition bound
	query := `
		SELECT
			n.nspname AS partition_schema,
			c.relname AS partition_name,
			pn.nspname AS parent_schema,
			pc.relname AS parent_name,
			pg_get_expr(c.relpartbound, c.oid) AS partition_bound
		FROM pg_catalog.pg_class c
		INNER JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		INNER JOIN pg_catalog.pg_inherits i ON c.oid = i.inhrelid
		INNER JOIN pg_catalog.pg_class pc ON i.inhparent = pc.oid
		INNER JOIN pg_catalog.pg_namespace pn ON pc.relnamespace = pn.oid
		WHERE c.relispartition = true
		AND c.relpartbound IS NOT NULL
		AND n.nspname NOT IN ('information_schema', 'pg_catalog', 'sys')
		AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE c.oid = d.objid AND d.classid = (SELECT oid FROM pg_catalog.pg_class WHERE relname = 'pg_class') AND d.deptype = 'e')
		ORDER BY n.nspname ASC, c.relname ASC;
	`

	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var partitionSchema, partitionName, parentSchema, parentName, partitionBound string
		if err := rows.Scan(&partitionSchema, &partitionName, &parentSchema, &parentName, &partitionBound); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, partitionSchema) {
			continue
		}

		// Build the CREATE TABLE ... PARTITION OF statement
		partitionTable := fmt.Sprintf("%s.%s",
			d.quoteIdentifierIfNeeded(partitionSchema),
			d.quoteIdentifierIfNeeded(partitionName))
		parentTableStr := fmt.Sprintf("%s.%s",
			d.quoteIdentifierIfNeeded(parentSchema),
			d.quoteIdentifierIfNeeded(parentName))

		ddl := fmt.Sprintf("CREATE TABLE %s PARTITION OF %s\n  %s;",
			partitionTable, parentTableStr, partitionBound)
		ddls = append(ddls, ddl)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return ddls, nil
}

var (
	suffixSemicolon = regexp.MustCompile(`;$`)
	spaces          = regexp.MustCompile(`[ ]+`)
)

func (d *PostgresDatabase) views() ([]string, error) {
	if d.config.SkipView {
		return []string{}, nil
	}

	// Order views so a view is emitted after the views it selects from (topological
	// order), with a name tie-break within each dependency level. This keeps the dump
	// deterministic AND valid to load in order (e.g. psql -f), independent of the
	// unstable pg_class scan order. depth = longest chain of view-on-view dependencies.
	rows, err := d.db.Query(`
		with recursive
		target as (
			select c.oid, n.nspname, c.relname
			from pg_catalog.pg_class c inner join pg_catalog.pg_namespace n on c.relnamespace = n.oid
			where n.nspname not in ('information_schema', 'pg_catalog', 'sys')
			and c.relkind = 'v'
			and not exists (select 1 from pg_catalog.pg_depend d where c.oid = d.objid and d.classid = (select oid from pg_catalog.pg_class where relname = 'pg_class') and d.deptype = 'e')
		),
		view_edges as (
			select distinct r.ev_class as dependent, d.refobjid as dependency
			from pg_catalog.pg_depend d
			inner join pg_catalog.pg_rewrite r on r.oid = d.objid
			where d.classid = 'pg_rewrite'::regclass and d.refclassid = 'pg_class'::regclass
			and d.deptype = 'n' and r.ev_class <> d.refobjid
			and r.ev_class in (select oid from target) and d.refobjid in (select oid from target)
		),
		view_depth as (
			select t.oid, 0 as depth from target t where not exists (select 1 from view_edges e where e.dependent = t.oid)
			union all
			select e.dependent, vd.depth + 1 from view_edges e inner join view_depth vd on e.dependency = vd.oid
		),
		view_rank as (select oid, max(depth) as depth from view_depth group by oid)
		select t.nspname as table_schema, t.relname as table_name, pg_get_viewdef(t.oid) as definition,
		       obj_description(t.oid, 'pg_class') as view_comment
		from target t inner join view_rank vr on vr.oid = t.oid
		order by vr.depth, t.nspname, t.relname
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var schema, name, definition string
		var viewComment sql.NullString
		if err := rows.Scan(&schema, &name, &definition, &viewComment); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, schema) {
			continue
		}
		ddls = append(
			ddls, fmt.Sprintf(
				"CREATE VIEW %s.%s AS %s;", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(name), definition,
			),
		)

		// Add comment if exists
		if viewComment.Valid {
			ddls = append(ddls, fmt.Sprintf(
				"COMMENT ON VIEW %s.%s IS %s;",
				d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(name), schemaLib.StringConstant(viewComment.String),
			))
		}
		privileges, err := d.getPrivilegeDefsForTables([]string{schema + "." + name})
		if err != nil {
			return nil, err
		}
		for _, grant := range privileges[schema+"."+name] {
			ddls = append(ddls, grant+";")
		}
	}
	return ddls, rows.Err()
}

func (d *PostgresDatabase) materializedViews() ([]string, error) {
	if d.config.SkipView {
		return []string{}, nil
	}

	// Order materialized views topologically (a matview after the matviews it selects
	// from), name tie-break within a level. Deterministic and valid to load in order,
	// independent of pg_class scan order. See views() for the same pattern.
	rows, err := d.db.Query(`
		with recursive
		target as (
			select c.oid, n.nspname, c.relname
			from pg_catalog.pg_class c inner join pg_catalog.pg_namespace n on c.relnamespace = n.oid
			where c.relkind = 'm'
			and not exists (select 1 from pg_catalog.pg_depend d where c.oid = d.objid and d.classid = (select oid from pg_catalog.pg_class where relname = 'pg_class') and d.deptype = 'e')
		),
		matview_edges as (
			select distinct r.ev_class as dependent, d.refobjid as dependency
			from pg_catalog.pg_depend d
			inner join pg_catalog.pg_rewrite r on r.oid = d.objid
			where d.classid = 'pg_rewrite'::regclass and d.refclassid = 'pg_class'::regclass
			and d.deptype = 'n' and r.ev_class <> d.refobjid
			and r.ev_class in (select oid from target) and d.refobjid in (select oid from target)
		),
		matview_depth as (
			select t.oid, 0 as depth from target t where not exists (select 1 from matview_edges e where e.dependent = t.oid)
			union all
			select e.dependent, md.depth + 1 from matview_edges e inner join matview_depth md on e.dependency = md.oid
		),
		matview_rank as (select oid, max(depth) as depth from matview_depth group by oid)
		select t.nspname as schemaname, t.relname as matviewname, pg_get_viewdef(t.oid) as definition
		from target t inner join matview_rank mr on mr.oid = t.oid
		order by mr.depth, t.nspname, t.relname
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var schema, name, definition string
		if err := rows.Scan(&schema, &name, &definition); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, schema) {
			continue
		}
		definition = strings.TrimSpace(definition)
		definition = strings.ReplaceAll(definition, "\n", " ")
		definition = suffixSemicolon.ReplaceAllString(definition, "")
		definition = spaces.ReplaceAllString(definition, " ")
		ddls = append(
			ddls, fmt.Sprintf(
				"CREATE MATERIALIZED VIEW %s.%s AS %s;", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(name), definition,
			),
		)

		indexDefs, err := d.getIndexDefs(schema + "." + name)
		if err != nil {
			return ddls, err
		}
		for _, indexDef := range indexDefs {
			ddls = append(ddls, fmt.Sprintf("%s;", indexDef))
		}
		privileges, err := d.getPrivilegeDefsForTables([]string{schema + "." + name})
		if err != nil {
			return nil, err
		}
		for _, grant := range privileges[schema+"."+name] {
			ddls = append(ddls, grant+";")
		}
	}
	return ddls, rows.Err()
}

func (d *PostgresDatabase) schemas() ([]string, error) {
	rows, err := d.db.Query(`
		SELECT nspname, obj_description(oid, 'pg_namespace')
		FROM pg_namespace
		WHERE nspname NOT LIKE 'pg\_%'
		AND nspname not in ('information_schema', 'sys')
		ORDER BY nspname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var name string
		var comment sql.NullString
		if err := rows.Scan(&name, &comment); err != nil {
			return nil, err
		}
		// Apply the same TargetSchema filter as the other export helpers.
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, name) {
			continue
		}
		// Every database has the public schema
		if name != "public" {
			ddls = append(ddls, fmt.Sprintf("CREATE SCHEMA %s;", d.quoteIdentifierIfNeeded(name)))
		}
		if comment.Valid {
			ddls = append(ddls, fmt.Sprintf("COMMENT ON SCHEMA %s IS %s;", d.quoteIdentifierIfNeeded(name), schemaLib.StringConstant(comment.String)))
		}
	}
	return ddls, rows.Err()
}

func (d *PostgresDatabase) extensions() ([]string, error) {
	if d.config.SkipExtension {
		return []string{}, nil
	}

	rows, err := d.db.Query(`
		SELECT extname FROM pg_extension
		WHERE extname != 'plpgsql'
		ORDER BY extname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		ddls = append(
			ddls, fmt.Sprintf(
				"CREATE EXTENSION %s;", d.quoteIdentifierIfNeeded(name),
			),
		)
	}
	return ddls, nil
}

func (d *PostgresDatabase) types() ([]string, error) {
	// Use quote_literal() to properly escape enum labels containing special characters
	// (single quotes, spaces, etc.) and preserve the order with enumsortorder
	rows, err := d.db.Query(`
		SELECT n.nspname AS type_schema,
		       t.typname,
		       string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder),
		       obj_description(t.oid, 'pg_type')
		FROM pg_enum e
		JOIN pg_type t ON e.enumtypid = t.oid
		INNER JOIN pg_catalog.pg_namespace n ON t.typnamespace = n.oid
		WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = t.oid AND d.classid = (SELECT oid FROM pg_catalog.pg_class WHERE relname = 'pg_type') AND d.deptype = 'e')
		GROUP BY n.nspname, t.typname, t.oid
		ORDER BY n.nspname, t.typname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var typeSchema, typeName, enumLabels string
		var comment sql.NullString
		if err := rows.Scan(&typeSchema, &typeName, &enumLabels, &comment); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, typeSchema) {
			continue
		}
		ddls = append(
			ddls, fmt.Sprintf(
				"CREATE TYPE %s.%s AS ENUM (%s);", d.quoteIdentifierIfNeeded(typeSchema), d.quoteIdentifierIfNeeded(typeName), enumLabels,
			),
		)
		if comment.Valid {
			ddls = append(ddls, fmt.Sprintf(
				"COMMENT ON TYPE %s.%s IS %s;",
				d.quoteIdentifierIfNeeded(typeSchema), d.quoteIdentifierIfNeeded(typeName), schemaLib.StringConstant(comment.String),
			))
		}
	}
	return ddls, nil
}

// sequences returns the CREATE SEQUENCE statements of the sequences that a schema file has
// to declare by name. A sequence that carries the name schema.SerialSequenceName gives it is left
// out: the serial or IDENTITY column that created it already declares it, and emitting it
// here as well would declare the same object twice.
//
// A sequence whose name differs from that -- a column renamed after creation leaves one
// behind -- is emitted by name. Without this, the export of such a table does not describe
// it: see the comment on schema.SerialSequenceName. OWNED BY is not part of what is emitted, so
// the column keeps the sequence by naming it in its DEFAULT and not through pg_depend: the
// comment on the statement below says why, and what that costs.
//
// Ownership is read from pg_depend, the same place getColumnsForTables reads it from, with
// the direction reversed: there the question is whether the sequence behind a column's
// default belongs to that column, here it is whether any column at all claims this
// sequence. deptype 'a' covers serial, 'i' covers IDENTITY.
//
// IDENTITY is always left out, whatever its sequence is called. The sequence of an IDENTITY
// column cannot be declared separately -- GENERATED AS IDENTITY names no sequence and
// CREATE SEQUENCE cannot create one that an IDENTITY column would adopt -- so emitting it
// would produce a schema file that does not apply.
func (d *PostgresDatabase) sequences() ([]string, error) {
	rows, err := d.db.Query(`
		SELECT n.nspname AS sequence_schema,
		       c.relname AS sequence_name,
		       format_type(s.seqtypid, NULL) AS data_type,
		       s.seqstart,
		       s.seqincrement,
		       s.seqmin,
		       s.seqmax,
		       s.seqcache,
		       s.seqcycle,
		       pg_get_userbyid(c.relowner),
		       obj_description(c.oid, 'pg_class') AS sequence_comment,
		       owner.table_name,
		       owner.column_name,
		       owner.deptype
		  FROM pg_class c
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		  JOIN pg_sequence s ON s.seqrelid = c.oid
		  LEFT JOIN (
		    SELECT dep.objid AS sequence_oid,
		           tc.relname AS table_name,
		           a.attname AS column_name,
		           dep.deptype
		      FROM pg_depend dep
		      JOIN pg_class tc ON tc.oid = dep.refobjid
		      JOIN pg_attribute a ON a.attrelid = dep.refobjid AND a.attnum = dep.refobjsubid
		     WHERE dep.classid = 'pg_class'::regclass
		       AND dep.refclassid = 'pg_class'::regclass
		       AND (dep.deptype = 'i' OR dep.deptype = 'a' AND EXISTS (
		         SELECT 1 FROM pg_depend used
		           JOIN pg_attrdef def ON def.oid = used.objid
		          WHERE used.classid = 'pg_attrdef'::regclass
		            AND used.refclassid = 'pg_class'::regclass
		            AND used.refobjid = dep.objid
		            AND def.adrelid = dep.refobjid
		            AND def.adnum = dep.refobjsubid
		            -- Only such a column is exported as serial, which stands for the sequence
		            AND a.atttypid IN ('smallint'::regtype, 'integer'::regtype, 'bigint'::regtype)
		            AND pg_get_expr(def.adbin, def.adrelid) LIKE 'nextval(%'
		       ))
		  ) owner ON owner.sequence_oid = c.oid
		 WHERE c.relkind = 'S'
		   AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		   AND n.nspname NOT LIKE 'pg_toast%'
		   AND n.nspname NOT LIKE 'pg_temp%'
		   AND NOT EXISTS (
		     SELECT 1 FROM pg_depend ext
		      WHERE ext.classid = 'pg_class'::regclass
		        AND ext.objid = c.oid
		        AND ext.deptype = 'e'
		   )
		 ORDER BY n.nspname, c.relname
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var schema, name, dataType, owner string
		var start, increment, min, max, cache int64
		var cycle bool
		var comment, ownerTable, ownerColumn, ownerDeptype sql.NullString
		if err := rows.Scan(&schema, &name, &dataType, &start, &increment, &min, &max, &cache, &cycle, &owner, &comment, &ownerTable, &ownerColumn, &ownerDeptype); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, schema) {
			continue
		}
		// An IDENTITY column's sequence cannot be declared on its own, whatever it is
		// called, and a sequence under the name a serial column gives it is already
		// declared by that column. Everything else has to be declared by name.
		if ownerDeptype.String == "i" ||
			ownerTable.Valid && name == schemaLib.SerialSequenceName(ownerTable.String, ownerColumn.String) {
			continue
		}

		var ddl strings.Builder
		ddl.WriteString(fmt.Sprintf("CREATE SEQUENCE %s.%s", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(name)))
		// Every option is written out, as pg_dump does: a value left out would read as the
		// default for the type, which is not what the sequence necessarily has.
		ddl.WriteString(fmt.Sprintf(" AS %s", dataType))
		ddl.WriteString(fmt.Sprintf(" START WITH %d", start))
		ddl.WriteString(fmt.Sprintf(" INCREMENT BY %d", increment))
		ddl.WriteString(fmt.Sprintf(" MINVALUE %d", min))
		ddl.WriteString(fmt.Sprintf(" MAXVALUE %d", max))
		ddl.WriteString(fmt.Sprintf(" CACHE %d", cache))
		if cycle {
			ddl.WriteString(" CYCLE")
		} else {
			ddl.WriteString(" NO CYCLE")
		}
		// OWNED BY is deliberately not written, even for a sequence a column owns. The
		// ownership cannot be declared in one statement together with the column that needs
		// the sequence: CREATE SEQUENCE ... OWNED BY requires the table, and the table's
		// DEFAULT nextval() requires the sequence. pg_dump breaks that circle with a third
		// statement, ALTER SEQUENCE ... OWNED BY, which psqldef does not parse. So the
		// export round-trips the sequence's name -- which is what the schema needs, since a
		// GRANT or a DEFAULT names it -- but not the pg_depend entry behind it.
		ddl.WriteString(";")
		ddls = append(ddls, ddl.String())

		// The owner is read for the same reasons as those of tables: see objectOwners
		if d.generatorConfig.ManagesOwners() || d.generatorConfig.ManagesPrivileges() {
			ddls = append(ddls, fmt.Sprintf(
				"ALTER SEQUENCE %s.%s OWNER TO %s;",
				d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(name), d.quoteIdentifierIfNeeded(owner),
			))
		}

		if comment.Valid {
			ddls = append(ddls, fmt.Sprintf(
				"COMMENT ON SEQUENCE %s.%s IS %s;",
				d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(name), schemaLib.StringConstant(comment.String),
			))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return ddls, nil
}

func (d *PostgresDatabase) domains() ([]string, error) {
	rows, err := d.db.Query(`
		SELECT n.nspname AS domain_schema,
		       t.typname AS domain_name,
		       pg_catalog.format_type(t.typbasetype, t.typtypmod) AS data_type,
		       t.typdefault AS default_value,
		       t.typnotnull AS not_null,
		       CASE WHEN c.collname = 'default' THEN NULL
		            WHEN cn.nspname = 'pg_catalog' THEN quote_ident(c.collname)
		            ELSE quote_ident(cn.nspname) || '.' || quote_ident(c.collname) END AS collation,
		       obj_description(t.oid, 'pg_type') AS domain_comment
		FROM pg_catalog.pg_type t
		INNER JOIN pg_catalog.pg_namespace n ON t.typnamespace = n.oid
		LEFT JOIN pg_catalog.pg_collation c ON t.typcollation = c.oid AND t.typcollation <> 0
		LEFT JOIN pg_catalog.pg_namespace cn ON cn.oid = c.collnamespace
		WHERE t.typtype = 'd'
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast', 'sys')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = t.oid AND d.classid = (SELECT oid FROM pg_catalog.pg_class WHERE relname = 'pg_type') AND d.deptype = 'e')
		ORDER BY n.nspname, t.typname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type domainInfo struct {
		schema, name, dataType  string
		defaultValue, collation sql.NullString
		notNull                 bool
		comment                 sql.NullString
	}

	var domains []domainInfo
	for rows.Next() {
		var di domainInfo
		if err := rows.Scan(&di.schema, &di.name, &di.dataType, &di.defaultValue, &di.notNull, &di.collation, &di.comment); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, di.schema) {
			continue
		}
		domains = append(domains, di)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Now fetch constraints for domains, applying the same TargetSchema filter
	constraintRows, err := d.db.Query(`
		SELECT n.nspname AS domain_schema,
		       t.typname AS domain_name,
		       con.conname AS constraint_name,
		       pg_catalog.pg_get_constraintdef(con.oid, true) AS constraint_def
		FROM pg_catalog.pg_constraint con
		INNER JOIN pg_catalog.pg_type t ON con.contypid = t.oid
		INNER JOIN pg_catalog.pg_namespace n ON t.typnamespace = n.oid
		WHERE t.typtype = 'd'
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast', 'sys')
		ORDER BY n.nspname, t.typname, con.conname;
	`)
	if err != nil {
		return nil, err
	}
	defer constraintRows.Close()

	// Map of domain (schema.name) to list of constraint definitions
	constraintsMap := make(map[string][]string)
	for constraintRows.Next() {
		var domainSchema, domainName, constraintName string
		var constraintDef string
		if err := constraintRows.Scan(&domainSchema, &domainName, &constraintName, &constraintDef); err != nil {
			return nil, err
		}
		// Apply TargetSchema filter to constraints as well
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, domainSchema) {
			continue
		}
		key := domainSchema + "." + domainName
		constraintsMap[key] = append(constraintsMap[key], exportCheckConstraintDef(constraintDef))
	}
	if err := constraintRows.Err(); err != nil {
		return nil, err
	}

	// Build CREATE DOMAIN statements
	var ddls []string
	for _, di := range domains {
		var ddl strings.Builder
		ddl.WriteString(fmt.Sprintf("CREATE DOMAIN %s.%s AS %s", d.quoteIdentifierIfNeeded(di.schema), d.quoteIdentifierIfNeeded(di.name), di.dataType))

		if di.collation.Valid {
			ddl.WriteString(" COLLATE " + di.collation.String)
		}

		if di.defaultValue.Valid {
			ddl.WriteString(fmt.Sprintf(" DEFAULT %s", di.defaultValue.String))
		}

		if di.notNull {
			ddl.WriteString(" NOT NULL")
		}

		// Add all CHECK constraints
		key := di.schema + "." + di.name
		if constraints, ok := constraintsMap[key]; ok {
			for _, constraintDef := range constraints {
				ddl.WriteString(fmt.Sprintf(" %s", constraintDef))
			}
		}

		ddl.WriteString(";")
		ddls = append(ddls, ddl.String())

		// Add comment if exists
		if di.comment.Valid {
			ddls = append(ddls, fmt.Sprintf(
				"COMMENT ON DOMAIN %s.%s IS %s;",
				d.quoteIdentifierIfNeeded(di.schema), d.quoteIdentifierIfNeeded(di.name), schemaLib.StringConstant(di.comment.String),
			))
		}
	}
	return ddls, nil
}

// functions fetches user-defined functions from the database
func (d *PostgresDatabase) functions() ([]string, error) {
	// Query to get user-defined functions (excluding system functions and extension functions)
	// We use pg_get_functiondef to get the complete function definition
	// pg_get_function_identity_arguments gives us the function signature for comments
	rows, err := d.db.Query(`
		SELECT n.nspname AS func_schema,
		       p.proname AS func_name,
		       pg_get_functiondef(p.oid) AS func_def,
		       pg_get_function_identity_arguments(p.oid) AS func_args,
		       obj_description(p.oid, 'pg_proc') AS func_comment
		FROM pg_catalog.pg_proc p
		INNER JOIN pg_catalog.pg_namespace n ON p.pronamespace = n.oid
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast', 'sys')
		  AND p.prokind = 'f'
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = p.oid AND d.classid = (SELECT oid FROM pg_catalog.pg_class WHERE relname = 'pg_proc') AND d.deptype = 'e')
		ORDER BY n.nspname, p.proname, pg_get_function_identity_arguments(p.oid);
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var funcSchema, funcName, funcDef, funcArgs string
		var funcComment sql.NullString
		if err := rows.Scan(&funcSchema, &funcName, &funcDef, &funcArgs, &funcComment); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, funcSchema) {
			continue
		}
		// pg_get_functiondef returns the complete CREATE FUNCTION statement
		// We just need to ensure it ends with a semicolon
		funcDef = strings.TrimSpace(funcDef)
		if !strings.HasSuffix(funcDef, ";") {
			funcDef += ";"
		}
		ddls = append(ddls, funcDef)

		// Add comment if exists
		if funcComment.Valid {
			ddls = append(ddls, fmt.Sprintf(
				"COMMENT ON FUNCTION %s.%s(%s) IS %s;",
				d.quoteIdentifierIfNeeded(funcSchema), d.quoteIdentifierIfNeeded(funcName), funcArgs, schemaLib.StringConstant(funcComment.String),
			))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ddls, nil
}

// columnDependents returns what PostgreSQL drops along with a column and the schema that psqldef reads
// does not have: extended statistics, the indexes and the constraints of a partition alone, the
// privileges on the column, the comments on it in partitions, and the states of triggers
func (d *PostgresDatabase) columnDependents(schema, table, column string) ([]database.PostgresColumnDependent, error) {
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
			SELECT t.oid, t.depth, a.attnum, a.attacl
			FROM tables t
			JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = $3 AND NOT a.attisdropped
		), dependents AS (
			SELECT DISTINCT d.classid, d.objid
			FROM columns c
			JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid AND d.refobjsubid = c.attnum
		)
		SELECT 1 AS rank, c.depth, format('ALTER TABLE %s ADD CONSTRAINT %I %s', c.oid::regclass, con.conname, pg_get_constraintdef(con.oid)) AS statement, '' AS grantee, '' AS trigger
		FROM dependents d
		JOIN pg_constraint con ON d.classid = 'pg_constraint'::regclass AND con.oid = d.objid
		JOIN columns c ON c.oid = con.conrelid AND c.depth > 0
		WHERE con.contype IN ('c', 'f', 'p', 'u', 'x') AND con.conparentid = 0 AND con.coninhcount = 0
		UNION ALL
		SELECT 2, c.depth, pg_get_indexdef(i.indexrelid), '', ''
		FROM dependents d
		JOIN pg_index i ON d.classid = 'pg_class'::regclass AND i.indexrelid = d.objid
		JOIN columns c ON c.oid = i.indrelid AND c.depth > 0
		WHERE NOT EXISTS (SELECT 1 FROM pg_inherits h WHERE h.inhrelid = i.indexrelid)
		AND NOT EXISTS (SELECT 1 FROM pg_constraint con WHERE con.conindid = i.indexrelid AND con.conrelid = i.indrelid)
		UNION ALL
		SELECT 3, 0, pg_get_statisticsobjdef(d.objid), '', ''
		FROM dependents d
		WHERE d.classid = 'pg_statistic_ext'::regclass
		UNION ALL
		SELECT 4, c.depth, format('GRANT %s (%I) ON TABLE %s TO %s%s', acl.privilege_type, $3::text, c.oid::regclass,
			CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE acl.grantee::regrole::text END,
			CASE WHEN acl.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END),
			CASE WHEN c.depth > 0 THEN '' WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(acl.grantee)::text END, ''
		FROM columns c, aclexplode(c.attacl) acl
		UNION ALL
		SELECT 5, c.depth, format('COMMENT ON COLUMN %s.%I IS %L', c.oid::regclass, $3::text, col_description(c.oid, c.attnum)), '', ''
		FROM columns c
		WHERE c.depth > 0 AND col_description(c.oid, c.attnum) IS NOT NULL
		UNION ALL
		SELECT 6, c.depth, format('ALTER TABLE %s %s TRIGGER %I', c.oid::regclass,
			CASE t.tgenabled WHEN 'D' THEN 'DISABLE' WHEN 'R' THEN 'ENABLE REPLICA' ELSE 'ENABLE ALWAYS' END, t.tgname), '', t.tgname::text
		FROM columns c
		JOIN pg_trigger t ON t.tgrelid = c.oid AND NOT t.tgisinternal AND t.tgenabled <> 'O'
		JOIN dependents d ON d.classid = 'pg_trigger'::regclass AND d.objid = t.oid
		ORDER BY rank, depth, statement
	`, schema, table, column)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dependents []database.PostgresColumnDependent
	for rows.Next() {
		var rank, depth int
		var dependent database.PostgresColumnDependent
		if err := rows.Scan(&rank, &depth, &dependent.Statement, &dependent.Grantee, &dependent.Trigger); err != nil {
			return nil, err
		}
		dependents = append(dependents, dependent)
	}
	return dependents, rows.Err()
}

// triggers fetches user-defined triggers from the database
func (d *PostgresDatabase) triggers() ([]string, error) {
	// Query to get user-defined triggers (excluding internal triggers and extension triggers)
	// We use pg_get_triggerdef to get the complete trigger definition
	rows, err := d.db.Query(`
		SELECT n.nspname AS trigger_schema,
		       c.relname AS table_name,
		       t.tgname AS trigger_name,
		       pg_get_triggerdef(t.oid) AS trigger_def,
		       obj_description(t.oid, 'pg_trigger') AS trigger_comment
		FROM pg_catalog.pg_trigger t
		INNER JOIN pg_catalog.pg_class c ON t.tgrelid = c.oid
		INNER JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast', 'sys')
		  AND NOT t.tgisinternal
		  -- Nor the copies of a trigger on the partitions of its table
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_trigger'::regclass AND d.objid = t.oid AND d.refclassid = 'pg_trigger'::regclass)
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = t.oid AND d.classid = (SELECT oid FROM pg_catalog.pg_class WHERE relname = 'pg_trigger') AND d.deptype = 'e')
		ORDER BY n.nspname, c.relname, t.tgname;
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var triggerSchema, tableName, triggerName, triggerDef string
		var triggerComment sql.NullString
		if err := rows.Scan(&triggerSchema, &tableName, &triggerName, &triggerDef, &triggerComment); err != nil {
			return nil, err
		}
		if d.config.TargetSchema != nil && !slices.Contains(d.config.TargetSchema, triggerSchema) {
			continue
		}
		// pg_get_triggerdef returns the complete CREATE TRIGGER statement
		// We just need to ensure it ends with a semicolon
		triggerDef = strings.TrimSpace(triggerDef)
		if !strings.HasSuffix(triggerDef, ";") {
			triggerDef += ";"
		}
		ddls = append(ddls, triggerDef)

		// Add comment if exists
		if triggerComment.Valid {
			ddls = append(ddls, fmt.Sprintf(
				"COMMENT ON TRIGGER %s ON %s.%s IS %s;",
				d.quoteIdentifierIfNeeded(triggerName), d.quoteIdentifierIfNeeded(triggerSchema), d.quoteIdentifierIfNeeded(tableName), schemaLib.StringConstant(triggerComment.String),
			))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ddls, nil
}

// CheckConstraint holds a CHECK constraint's name and definition, and the
// column it references when it references exactly one.
type CheckConstraint struct {
	Name       string
	Definition string
	column     string
}

type TableDDLComponents struct {
	TableName          string
	Columns            []column
	PrimaryKeyName     string
	PrimaryKeyCols     []string
	PrimaryKeyPeriod   bool
	PrimaryKeyIncluded []string
	IndexDefs          []string
	ForeignDefs        []string
	ExclusionDefs      []string
	RLSDefs            []string
	PolicyDefs         []string
	Comments           []string
	CheckConstraints   []CheckConstraint
	UniqueConstraints  map[string]string
	PrivilegeDefs      []string
	StorageParams      string
	DefaultSchema      string
}

func (d *PostgresDatabase) exportTableDDL(table string, cache *TableDDLComponentsCache) (string, error) {
	components := TableDDLComponents{
		TableName:     table,
		DefaultSchema: d.GetDefaultSchema(),
	}

	components.Columns = cache.columns[table]
	components.PrimaryKeyCols = cache.primaryKeyCols[table]
	// if pkey cols exist, retrieve the pkey name
	if len(components.PrimaryKeyCols) > 0 {
		pkInfo, ok := cache.primaryKeyInfos[table]
		if !ok {
			return "", fmt.Errorf("failed to get primary key name for table %s", table)
		}
		components.PrimaryKeyName = pkInfo.name
		components.PrimaryKeyPeriod = pkInfo.period
		components.PrimaryKeyIncluded = pkInfo.included
	}
	components.IndexDefs = cache.indexDefs[table]
	components.ForeignDefs = cache.foreignDefs[table]
	components.RLSDefs = cache.rlsDefs[table]
	components.PolicyDefs = cache.policyDefs[table]
	components.CheckConstraints = cache.checkConstraints[table]
	components.UniqueConstraints = cache.uniqueConstraints[table]
	if components.UniqueConstraints == nil {
		components.UniqueConstraints = make(map[string]string)
	}
	components.ExclusionDefs = cache.exclusionDefs[table]
	components.Comments = cache.comments[table]
	components.PrivilegeDefs = cache.privilegeDefs[table]
	components.StorageParams = cache.storageParams[table]
	return d.buildExportTableDDL(components), nil
}

// omitUnreadableExpressions leaves the generation expressions out of the export that can't be read
// back, on their own or next to the rest of the table, which would keep psqldef from handling the
// rest of the schema
func (d *PostgresDatabase) omitUnreadableExpressions(tableNames []string, cache *TableDDLComponentsCache) {
	clear(d.unreadableGeneratedColumns)
	for _, table := range tableNames {
		columns := cache.columns[table]
		if !slices.ContainsFunc(columns, func(col column) bool { return col.GeneratedExpr != "" }) {
			continue
		}
		readable := func(columns []column) bool {
			ddl, _, _ := strings.Cut(d.buildExportTableDDL(TableDDLComponents{
				TableName:        table,
				DefaultSchema:    d.GetDefaultSchema(),
				Columns:          columns,
				CheckConstraints: cache.checkConstraints[table],
			}), "\n);")
			return canParse(ddl + "\n)")
		}
		if readable(columns) {
			continue
		}
		exported := slices.Clone(columns)
		for i := range exported {
			exported[i].GeneratedExpr = ""
		}
		for i, col := range columns {
			if col.GeneratedExpr == "" {
				continue
			}
			exported[i].GeneratedExpr = col.GeneratedExpr
			if readable(exported) {
				continue
			}
			exported[i].GeneratedExpr = ""
			d.unreadableGeneratedColumns[table+"."+col.Name] = true
			slog.Warn("psqldef can't read the expression of a generated column, so it leaves the column as it is",
				"table", table, "column", col.Name, "expression", col.GeneratedExpr)
		}
		cache.columns[table] = exported
	}
}

// canParse reports whether a statement can be read in the current parser mode
func canParse(ddl string) bool {
	p := NewParser()
	if p.mode != PsqldefParserModePgquery {
		if _, err := p.parser.Parse(ddl); err == nil {
			return true
		}
	}
	if p.mode == PsqldefParserModeGeneric {
		return false
	}
	_, err := p.parsePgquery(ddl)
	return err == nil
}

func (d *PostgresDatabase) buildExportTableDDL(components TableDDLComponents) string {
	var queryBuilder strings.Builder
	schema, table := splitTableName(components.TableName, components.DefaultSchema)
	fmt.Fprintf(&queryBuilder, "CREATE TABLE %s.%s (", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table))
	inlineChecks, tableChecks := splitInlineChecks(components.CheckConstraints)
	for i, col := range components.Columns {
		if i > 0 {
			fmt.Fprint(&queryBuilder, ",")
		}
		fmt.Fprint(&queryBuilder, "\n"+indent)
		fmt.Fprintf(&queryBuilder, "%s %s", d.quoteIdentifierIfNeeded(col.Name), d.escapeDataTypeName(col.GetDataType()))
		if col.Collation != "" {
			fmt.Fprintf(&queryBuilder, " COLLATE %s", col.Collation)
		}
		if !col.Nullable {
			fmt.Fprint(&queryBuilder, " NOT NULL")
		}
		if col.Default != "" && !col.IsAutoIncrement {
			fmt.Fprintf(&queryBuilder, " DEFAULT %s", col.Default)
		}
		if col.IdentityGeneration != "" {
			fmt.Fprintf(&queryBuilder, " GENERATED %s AS IDENTITY", col.IdentityGeneration)
		}
		if col.GeneratedExpr != "" {
			fmt.Fprintf(&queryBuilder, " GENERATED ALWAYS AS (%s) %s", col.GeneratedExpr, col.GeneratedType)
		}
		if check, ok := inlineChecks[col.Name]; ok {
			fmt.Fprintf(&queryBuilder, " CONSTRAINT %s %s", d.quoteIdentifierIfNeeded(check.Name), check.Definition)
		}
	}
	if len(components.PrimaryKeyCols) > 0 {
		fmt.Fprint(&queryBuilder, ",\n"+indent)
		if components.PrimaryKeyPeriod {
			lastIdx := len(components.PrimaryKeyCols) - 1
			var quotedCols []string
			for i, col := range components.PrimaryKeyCols {
				quoted := forceQuoteIdentifier(col)
				if i == lastIdx {
					quoted += " WITHOUT OVERLAPS"
				}
				quotedCols = append(quotedCols, quoted)
			}
			fmt.Fprintf(&queryBuilder, "CONSTRAINT %s PRIMARY KEY (%s)", d.quoteIdentifierIfNeeded(components.PrimaryKeyName), strings.Join(quotedCols, ", "))
		} else {
			fmt.Fprintf(&queryBuilder, "CONSTRAINT %s PRIMARY KEY (%s)", d.quoteIdentifierIfNeeded(components.PrimaryKeyName), strings.Join(util.TransformSlice(components.PrimaryKeyCols, forceQuoteIdentifier), ", "))
		}
		if len(components.PrimaryKeyIncluded) > 0 {
			fmt.Fprintf(&queryBuilder, " INCLUDE (%s)", strings.Join(util.TransformSlice(components.PrimaryKeyIncluded, forceQuoteIdentifier), ", "))
		}
	}

	for _, check := range tableChecks {
		fmt.Fprint(&queryBuilder, ",\n"+indent)
		fmt.Fprintf(&queryBuilder, "CONSTRAINT %s %s", d.quoteIdentifierIfNeeded(check.Name), check.Definition)
	}

	fmt.Fprint(&queryBuilder, "\n)")
	if components.StorageParams != "" {
		fmt.Fprintf(&queryBuilder, " WITH (%s)", components.StorageParams)
	}
	fmt.Fprint(&queryBuilder, ";\n")
	for _, v := range components.IndexDefs {
		fmt.Fprintf(&queryBuilder, "%s;\n", v)
	}
	for _, v := range components.ForeignDefs {
		fmt.Fprintf(&queryBuilder, "%s;\n", v)
	}
	for _, v := range components.ExclusionDefs {
		fmt.Fprintf(&queryBuilder, "%s;\n", v)
	}
	for _, v := range components.RLSDefs {
		fmt.Fprintf(&queryBuilder, "%s;\n", v)
	}
	for _, col := range components.Columns {
		if col.StatisticsTarget != nil {
			// ONLY, as pg_dump writes it: the partitions and the inheritance children keep their own target
			fmt.Fprintf(&queryBuilder, "ALTER TABLE ONLY %s.%s ALTER COLUMN %s SET STATISTICS %d;\n",
				d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table), d.quoteIdentifierIfNeeded(col.Name), *col.StatisticsTarget)
		}
	}
	for _, v := range components.PolicyDefs {
		fmt.Fprintf(&queryBuilder, "%s;\n", v)
	}

	for _, constraintDef := range util.CanonicalMapIter(components.UniqueConstraints) {
		fmt.Fprintf(&queryBuilder, "%s;\n", constraintDef)
	}

	for _, v := range components.Comments {
		fmt.Fprintf(&queryBuilder, "%s\n", v)
	}
	for _, v := range components.PrivilegeDefs {
		fmt.Fprintf(&queryBuilder, "%s;\n", v)
	}
	return strings.TrimSuffix(queryBuilder.String(), "\n")
}

type column struct {
	Name               string
	dataType           string
	formattedDataType  string
	Nullable           bool
	Default            string
	IsAutoIncrement    bool
	IdentityGeneration string
	GeneratedExpr      string
	GeneratedType      string // "STORED" or "VIRTUAL"
	Collation          string
	StatisticsTarget   *int // nil is the system default
}

func (c *column) GetDataType() string {
	switch c.dataType {
	case "smallint":
		if c.IsAutoIncrement {
			return "smallserial" + strings.TrimPrefix(c.formattedDataType, "smallint")
		}
		return c.dataType
	case "integer":
		if c.IsAutoIncrement {
			return "serial" + strings.TrimPrefix(c.formattedDataType, "integer")
		}
		return c.dataType
	case "bigint":
		if c.IsAutoIncrement {
			return "bigserial" + strings.TrimPrefix(c.formattedDataType, "bigint")
		}
		return c.dataType
	case "timestamp without time zone":
		// Note:
		// The SQL standard requires that writing just timestamp be equivalent to timestamp without time zone, and PostgreSQL honors that behavior.
		// timestamptz is accepted as an abbreviation for timestamp with time zone; this is a PostgreSQL extension.
		// https://www.postgresql.org/docs/9.6/datatype-datetime.html
		return strings.TrimSuffix(c.formattedDataType, " without time zone")
	case "time without time zone":
		return strings.TrimSuffix(c.formattedDataType, " without time zone")
	default:
		return c.formattedDataType
	}
}

func (d *PostgresDatabase) getIndexDefs(table string) ([]string, error) {
	// Exclude indexes that are implicitly created for primary keys or unique constraints or exclusion constraints.
	const query = `WITH
	  exclude_constraints AS (
	    SELECT con.conname AS name
	    FROM   pg_constraint con
	    JOIN   pg_namespace nsp ON nsp.oid = con.connamespace
	    JOIN   pg_class cls ON cls.oid = con.conrelid
	    WHERE  con.contype IN ('p', 'u', 'x')
	    AND    nsp.nspname = $1
	    AND    cls.relname = $2
	  )
	SELECT indexName, indexdef
	FROM   pg_indexes
	WHERE  schemaname = $1
	AND    tablename = $2
	AND    indexName NOT IN (SELECT name FROM exclude_constraints)
	ORDER BY indexdef
	`
	schema, table := splitTableName(table, d.GetDefaultSchema())
	rows, err := d.db.Query(query, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	indexes := make([]string, 0)
	for rows.Next() {
		var indexName, indexdef string
		err = rows.Scan(&indexName, &indexdef)
		if err != nil {
			return nil, err
		}
		indexName = strings.Trim(indexName, `" `)

		indexes = append(indexes, indexdef)
	}
	return indexes, nil
}

// exportCheckConstraintDef turns pg_get_constraintdef output into SQL that is
// legal inside CREATE TABLE and CREATE DOMAIN. pg_get_constraintdef appends
// " NOT VALID" to an unvalidated check, and that suffix is legal only on
// ALTER TABLE and ALTER DOMAIN. Stripping it makes the exported check
// validated. An existing NOT VALID check is left in place when the expression
// matches.
func exportCheckConstraintDef(constraintDef string) string {
	return strings.TrimSuffix(normalizePostgresTypeCasts(constraintDef), " NOT VALID")
}

// normalizePostgresTypeCasts normalizes PostgreSQL's verbose type cast syntax for generic parser compatibility.
// The generic parser has difficulty parsing ::time casts, so we convert them to TypedLiteral format (time 'value').
func normalizePostgresTypeCasts(sql string) string {
	// Convert ::time without time zone casts to typed literal format
	// PostgreSQL returns: '09:00:00'::time without time zone
	// Convert to: time '09:00:00' (which the generic parser can handle)
	re := regexp.MustCompile(`'([^']+)'::time without time zone`)
	sql = re.ReplaceAllString(sql, "time '$1'")

	re = regexp.MustCompile(`'([^']+)'::timestamp without time zone`)
	sql = re.ReplaceAllString(sql, "timestamp '$1'")

	return sql
}

type primaryKeyInfo struct {
	name     string
	period   bool
	included []string
}

var (
	policyRolesPrefixRegex = regexp.MustCompile(`^{`)
	policyRolesSuffixRegex = regexp.MustCompile(`}$`)
)

func (d *PostgresDatabase) DB() *sql.DB {
	return d.db
}

func (d *PostgresDatabase) Close() error {
	return d.db.Close()
}

func (d *PostgresDatabase) GetDefaultSchema() string {
	if d.defaultSchema != nil {
		return *d.defaultSchema
	}

	var defaultSchema string
	query := `
		SELECT current_schema()
	`

	err := d.db.QueryRow(query).Scan(&defaultSchema)
	if err != nil {
		return ""
	}

	d.defaultSchema = &defaultSchema

	return defaultSchema
}

func postgresBuildDSN(config database.Config) string {
	dsn := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(config.User, config.Password),
		Path:   "/" + config.DbName,
	}

	options := url.Values{}
	// lib/pq otherwise sends a query with parameters in two round trips, one to describe the
	// statement and one to run it. This also sends []byte parameters as binary; psqldef passes none.
	options.Set("binary_parameters", "yes")

	if config.Socket == "" {
		dsn.Host = fmt.Sprintf("%s:%d", config.Host, config.Port)
	} else {
		// Socket connection uses the host query parameter
		options.Set("host", config.Socket)
	}

	// Use config.SslMode if set, otherwise check environment variable
	if config.SslMode != "" {
		options.Set("sslmode", config.SslMode)
	} else if sslmode, ok := os.LookupEnv("PGSSLMODE"); ok {
		options.Set("sslmode", sslmode)
	}

	// TODO: Add SslRootCert, SslCert, SslKey fields to database.Config for consistency with SslMode,
	// or allow passing a raw DSN string to avoid field-by-field mapping entirely.
	if sslrootcert, ok := os.LookupEnv("PGSSLROOTCERT"); ok {
		options.Set("sslrootcert", sslrootcert)
	}
	if sslcert, ok := os.LookupEnv("PGSSLCERT"); ok {
		options.Set("sslcert", sslcert)
	}
	if sslkey, ok := os.LookupEnv("PGSSLKEY"); ok {
		options.Set("sslkey", sslkey)
	}

	if pgoptions, ok := os.LookupEnv("PGOPTIONS"); ok {
		options.Set("options", pgoptions)
	}

	dsn.RawQuery = options.Encode()
	return dsn.String()
}

func forceQuoteIdentifier(name string) string {
	return fmt.Sprintf("\"%s\"", strings.ReplaceAll(name, "\"", "\"\""))
}

// quoteIdentifierIfNeeded quotes an identifier for DDL output.
// In legacy mode: always quote to preserve exact case.
// In quote-aware mode: quote only when necessary (non-standard chars or keywords).
func (d *PostgresDatabase) quoteIdentifierIfNeeded(name string) string {
	if d.generatorConfig.LegacyIgnoreQuotes {
		return forceQuoteIdentifier(name)
	}
	if database.NeedsQuoting(name) {
		return forceQuoteIdentifier(name)
	}
	return name
}

// escapeDataTypeName quotes a data type name appropriately.
// Handles array types and schema-qualified names.
// Uses case detection to determine if quoting is needed:
//   - All lowercase names (built-in types or unquoted custom types) are not quoted
//   - Names with uppercase letters (quoted custom types) are quoted to preserve case
func (d *PostgresDatabase) escapeDataTypeName(typeName string) string {
	// Handle array types: preserve the [] suffix
	arraySuffix := ""
	if strings.HasSuffix(typeName, "[]") {
		arraySuffix = "[]"
		typeName = strings.TrimSuffix(typeName, "[]")
	}

	// Split off a type modifier before the case detection below. format_type()
	// returns the modifier as part of the name for non-built-in types, and a
	// modifier may contain identifiers rather than numbers -- PostGIS spells one
	// as geometry(Point,4326). Its uppercase letter would otherwise quote the
	// whole string, yielding a type that does not exist:
	//
	//     "geometry(Point,4326)"  ->  pq: type "geometry(Point,4326)" does not exist
	//
	// The modifier is reattached unchanged: it is not an identifier, so it needs
	// no quoting of its own. A name that is itself quoted is left alone, since
	// the parenthesis would then belong to the quoted spelling.
	typeModifier := ""
	if idx := strings.Index(typeName, "("); idx > 0 && !strings.Contains(typeName[:idx], `"`) {
		typeModifier = typeName[idx:]
		typeName = typeName[:idx]
	}
	arraySuffix = typeModifier + arraySuffix

	// If already quoted (from format_type()), return as-is
	if strings.HasPrefix(typeName, "\"") && strings.HasSuffix(typeName, "\"") {
		return typeName + arraySuffix
	}

	// Handle schema-qualified types (e.g., "public.my_type")
	if idx := strings.Index(typeName, "."); idx > 0 {
		schema := typeName[:idx]
		baseType := typeName[idx+1:]
		// Quote each part only if it has uppercase letters
		escapedSchema := schema
		if strings.ToLower(schema) != schema {
			escapedSchema = d.quoteIdentifierIfNeeded(schema)
		}
		escapedType := baseType
		if strings.ToLower(baseType) != baseType {
			escapedType = d.quoteIdentifierIfNeeded(baseType)
		}
		return escapedSchema + "." + escapedType + arraySuffix
	}

	// For simple type names, use case detection:
	// - All lowercase: don't quote (built-in types like "integer", or custom types created without quotes)
	// - Has uppercase: quote to preserve case (custom types created with quotes like "UserStatus")
	if strings.ToLower(typeName) == typeName {
		return typeName + arraySuffix
	}

	return d.quoteIdentifierIfNeeded(typeName) + arraySuffix
}

func splitTableName(table string, defaultSchema string) (string, string) {
	schema := defaultSchema
	schemaTable := strings.SplitN(table, ".", 2)
	if len(schemaTable) == 2 {
		schema = schemaTable[0]
		table = schemaTable[1]
	}
	return schema, table
}

// TableDDLComponentsCache holds pre-fetched schema data for all tables in a single batch,
// keyed by qualified table name (schema.table format).
type TableDDLComponentsCache struct {
	columns           map[string][]column
	primaryKeyCols    map[string][]string
	primaryKeyInfos   map[string]primaryKeyInfo
	indexDefs         map[string][]string
	foreignDefs       map[string][]string
	rlsDefs           map[string][]string
	policyDefs        map[string][]string
	checkConstraints  map[string][]CheckConstraint
	uniqueConstraints map[string]map[string]string
	exclusionDefs     map[string][]string
	comments          map[string][]string
	privilegeDefs     map[string][]string
	storageParams     map[string]string
}

func (d *PostgresDatabase) buildTableDDLComponentsCache(tableNames []string) (*TableDDLComponentsCache, error) {
	cache := &TableDDLComponentsCache{
		columns:           make(map[string][]column),
		primaryKeyCols:    make(map[string][]string),
		primaryKeyInfos:   make(map[string]primaryKeyInfo),
		indexDefs:         make(map[string][]string),
		foreignDefs:       make(map[string][]string),
		rlsDefs:           make(map[string][]string),
		policyDefs:        make(map[string][]string),
		checkConstraints:  make(map[string][]CheckConstraint),
		uniqueConstraints: make(map[string]map[string]string),
		exclusionDefs:     make(map[string][]string),
		comments:          make(map[string][]string),
		privilegeDefs:     make(map[string][]string),
	}
	if len(tableNames) == 0 {
		return cache, nil
	}

	var err error
	cache.columns, err = d.getColumnsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.primaryKeyCols, err = d.getPrimaryKeyColumnsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.primaryKeyInfos, err = d.getPrimaryKeyInfosForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.indexDefs, err = d.getIndexDefsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.foreignDefs, err = d.getForeignDefsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.rlsDefs, err = d.getRowLevelSecurityDefsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.policyDefs, err = d.getPolicyDefsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.checkConstraints, err = d.getCheckConstraintsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.uniqueConstraints, err = d.getUniqueConstraintsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.exclusionDefs, err = d.getExclusionDefsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.comments, err = d.getCommentsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.privilegeDefs, err = d.getPrivilegeDefsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	cache.storageParams, err = d.getStorageParamsForTables(tableNames)
	if err != nil {
		return nil, err
	}
	return cache, nil
}

func (d *PostgresDatabase) getStorageParamsForTables(tableNames []string) (map[string]string, error) {
	// toast.* parameters are stored on the table's TOAST relation.
	const query = `
		SELECT
		  n.nspname || '.' || c.relname AS qualified_table_name,
		  array_to_string(array_cat(c.reloptions, ARRAY(SELECT 'toast.' || o FROM unnest(t.reloptions) AS o)), ', ')
		FROM pg_class c
		INNER JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_class t ON t.oid = c.reltoastrelid
		WHERE n.nspname || '.' || c.relname = ANY($1::text[])
		  AND (c.reloptions IS NOT NULL OR t.reloptions IS NOT NULL)
	`
	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]string, len(tableNames))
	for rows.Next() {
		var qualifiedTableName, params string
		if err := rows.Scan(&qualifiedTableName, &params); err != nil {
			return nil, err
		}
		result[qualifiedTableName] = params
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (d *PostgresDatabase) getColumnsForTables(tableNames []string) (map[string][]column, error) {
	const query = `SELECT
	  n.nspname || '.' || c.relname AS qualified_table_name,
	  f.attname,
	  CASE WHEN f.attgenerated = '' THEN pg_get_expr(d.adbin, d.adrelid) END,
	  CASE WHEN f.attgenerated <> '' THEN pg_get_expr(d.adbin, d.adrelid) END,
	  CASE f.attgenerated WHEN 's' THEN 'STORED' WHEN 'v' THEN 'VIRTUAL' END,
	  -- information_schema says NO for a column of a NOT NULL domain, which itself is nullable
	  CASE WHEN f.attnotnull THEN 'NO' ELSE 'YES' END,
	  CASE
	  -- Domain types ('d') and enum types ('e'): return the type name with schema prefix
	  WHEN t.typtype IN ('d', 'e') THEN
	    CASE
	      WHEN tn.nspname = 'public' THEN t.typname
	      ELSE tn.nspname || '.' || t.typname
	    END
	  -- A built-in type other than an array is named without its modifier, as information_schema.columns.data_type does
	  WHEN tn.nspname = 'pg_catalog' AND NOT (t.typelem <> 0 AND t.typlen = -1) THEN format_type(f.atttypid, NULL)
	  ELSE format_type(f.atttypid, f.atttypmod)
	  END,
	  -- formattedDataType: also return type name for domain and enum types
	  CASE
	  WHEN t.typtype IN ('d', 'e') THEN
	    CASE
	      WHEN tn.nspname = 'public' THEN t.typname
	      ELSE tn.nspname || '.' || t.typname
	    END
	  ELSE format_type(f.atttypid, f.atttypmod)
	  END,
	  CASE f.attidentity WHEN 'a' THEN 'ALWAYS' WHEN 'd' THEN 'BY DEFAULT' END,
	  -- The collation is written only when it differs from the type's, as pg_dump does
	  CASE WHEN f.attcollation <> t.typcollation THEN
	    CASE WHEN cn.nspname = 'pg_catalog' THEN quote_ident(co.collname)
	    ELSE quote_ident(cn.nspname) || '.' || quote_ident(co.collname) END
	  END,
	  -- owned_sequence_name: the name of the sequence this column both owns and defaults to,
	  -- or NULL. A column may own other sequences, and defaulting to one it does not own
	  -- does not make it a serial column.
	  -- The pg_class join keeps this to sequences on purpose: an index on the column
	  -- carries an auto dependency on it as well, and would otherwise pass for one.
	  (
	    SELECT seq.relname FROM pg_depend dep
	     JOIN pg_class seq ON seq.oid = dep.objid AND seq.relkind = 'S'
	     WHERE dep.classid = 'pg_class'::regclass
	       AND dep.refclassid = 'pg_class'::regclass
	       AND dep.refobjid = c.oid
	       AND dep.refobjsubid = f.attnum
	       AND dep.deptype = 'a'
	       AND EXISTS (
	         SELECT 1 FROM pg_depend used
	         WHERE used.classid = 'pg_attrdef'::regclass
	           AND used.objid = d.oid
	           AND used.refclassid = 'pg_class'::regclass
	           AND used.refobjid = seq.oid
	       )
	     ORDER BY seq.relname
	     LIMIT 1
	  ),
	  -- The table name on its own, which is what a serial column's sequence is named after
	  c.relname,
	  -- The system default is -1 until PostgreSQL 16 and NULL from 17
	  CASE WHEN f.attstattarget >= 0 THEN f.attstattarget END
	FROM pg_attribute f
	JOIN pg_class c ON c.oid = f.attrelid JOIN pg_type t ON t.oid = f.atttypid
	LEFT JOIN pg_namespace tn ON tn.oid = t.typnamespace
	LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = f.attnum
	LEFT JOIN pg_namespace n ON n.oid = c.relnamespace
	LEFT JOIN pg_collation co ON co.oid = f.attcollation
	LEFT JOIN pg_namespace cn ON cn.oid = co.collnamespace
	WHERE c.relkind in ('r', 'p')
	AND n.nspname || '.' || c.relname = ANY($1::text[])
	AND f.attnum > 0
	ORDER BY n.nspname, c.relname, f.attnum`

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]column, len(tableNames))
	for rows.Next() {
		col := column{}
		var tableName, colName, isNullable, dataType, formattedDataType string
		var colDefault, generatedExpr, generatedType, idGen, collation, ownedSequence *string
		var relName string
		err = rows.Scan(&tableName, &colName, &colDefault, &generatedExpr, &generatedType, &isNullable, &dataType, &formattedDataType, &idGen, &collation, &ownedSequence, &relName, &col.StatisticsTarget)
		if err != nil {
			return nil, err
		}
		col.Name = strings.Trim(colName, `" `)
		if colDefault != nil {
			col.Default = *colDefault
		}
		if colDefault != nil && strings.HasPrefix(*colDefault, "nextval(") && ownedSequence != nil {
			// Fold the column into serial only when its sequence carries the name a serial
			// column on this table would be given. A column renamed after it was created
			// keeps the old name on its sequence, and folding would drop that name from the
			// schema -- see schema.SerialSequenceName. Such a column is written out in full, as
			// the type plus a DEFAULT nextval() naming the sequence, and sequences() emits
			// the sequence itself.
			col.IsAutoIncrement = *ownedSequence == schemaLib.SerialSequenceName(relName, col.Name)
		}
		col.Nullable = isNullable == "YES"
		col.dataType = dataType
		col.formattedDataType = formattedDataType
		if generatedExpr != nil {
			col.GeneratedExpr = *generatedExpr
			col.GeneratedType = *generatedType
		}
		if idGen != nil {
			col.IdentityGeneration = *idGen
		}
		if collation != nil {
			col.Collation = *collation
		}
		result[tableName] = append(result[tableName], col)
	}
	return result, nil
}

func (d *PostgresDatabase) getPrimaryKeyColumnsForTables(tableNames []string) (map[string][]string, error) {
	const query = `SELECT
	n.nspname || '.' || c.relname AS qualified_table_name,
	a.attname
FROM pg_constraint con
JOIN pg_class c ON c.oid = con.conrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS key(attnum, ord)
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = key.attnum
WHERE con.contype = 'p'
AND n.nspname || '.' || c.relname = ANY($1::text[])
ORDER BY n.nspname, c.relname, key.ord`

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]string, len(tableNames))
	for rows.Next() {
		var tableName, columnName string
		err = rows.Scan(&tableName, &columnName)
		if err != nil {
			return nil, err
		}
		result[tableName] = append(result[tableName], columnName)
	}
	return result, nil
}

func (d *PostgresDatabase) getPrimaryKeyInfosForTables(tableNames []string) (map[string]primaryKeyInfo, error) {
	var selectCols string
	if d.supportsConperiod() {
		selectCols = "con.conname, con.conperiod"
	} else {
		selectCols = "con.conname, false"
	}
	// The columns past indnkeyatts are the INCLUDE columns of a covering primary key.
	includedCols := "NULL::text[]"
	if d.supportsIndexIncluding() {
		includedCols = `(SELECT array_agg(att.attname ORDER BY key.ord)
		   FROM unnest(idx.indkey) WITH ORDINALITY AS key(attnum, ord)
		   JOIN pg_attribute att ON att.attrelid = cls.oid AND att.attnum = key.attnum
		   WHERE key.ord > idx.indnkeyatts)`
	}
	query := fmt.Sprintf(`
		SELECT nsp.nspname || '.' || cls.relname AS qualified_table_name, %s, %s
		FROM pg_constraint con
		JOIN pg_class cls ON cls.oid = con.conrelid
		JOIN pg_namespace nsp ON nsp.oid = cls.relnamespace
		JOIN pg_index idx ON idx.indexrelid = con.conindid
		WHERE nsp.nspname || '.' || cls.relname = ANY($1::text[])
		AND con.contype = 'p'
	`, selectCols, includedCols)

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]primaryKeyInfo, len(tableNames))
	for rows.Next() {
		var tableName, keyName string
		var period bool
		var included []string
		err = rows.Scan(&tableName, &keyName, &period, pq.Array(&included))
		if err != nil {
			return nil, err
		}
		result[tableName] = primaryKeyInfo{
			name:     keyName,
			period:   period,
			included: included,
		}
	}
	return result, nil
}

func (d *PostgresDatabase) getIndexDefsForTables(tableNames []string) (map[string][]string, error) {
	// Exclude indexes that are implicitly created for primary keys or unique constraints or exclusion constraints.
	const query = `WITH
	  exclude_constraints AS (
	    SELECT con.conname AS name, nsp.nspname || '.' || cls.relname AS qualified_table_name
	    FROM   pg_constraint con
	    JOIN   pg_namespace nsp ON nsp.oid = con.connamespace
	    JOIN   pg_class cls ON cls.oid = con.conrelid
	    WHERE  con.contype IN ('p', 'u', 'x')
	    AND    nsp.nspname || '.' || cls.relname = ANY($1::text[])
	  )
	SELECT schemaname || '.' || tablename AS qualified_table_name, indexName, indexdef
	FROM   pg_indexes
	WHERE  schemaname || '.' || tablename = ANY($1::text[])
	AND    NOT EXISTS (
	    SELECT 1 FROM exclude_constraints
	    WHERE  name = indexName
	    AND    qualified_table_name = schemaname || '.' || tablename
	)
	ORDER BY schemaname, tablename, indexdef
	`

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]string, len(tableNames))
	for rows.Next() {
		var tableName, indexName, indexdef string
		err = rows.Scan(&tableName, &indexName, &indexdef)
		if err != nil {
			return nil, err
		}
		indexName = strings.Trim(indexName, `" `)
		result[tableName] = append(result[tableName], indexdef)
	}
	return result, nil
}

// refs: https://gist.github.com/PickledDragon/dd41f4e72b428175354d
func (d *PostgresDatabase) getForeignDefsForTables(tableNames []string) (map[string][]string, error) {
	var periodCol string
	if d.supportsConperiod() {
		periodCol = "c.conperiod"
	} else {
		periodCol = "false"
	}
	query := fmt.Sprintf(`SELECT
		nc.nspname AS constraint_schema,
		n1.nspname AS table_schema,
		c.conname  AS constraint_name,
		r1.relname AS table_name,
		a1.attname AS column_name,
		n2.nspname AS foreign_table_schema,
		r2.relname AS foreign_table_name,
		a2.attname AS foreign_column_name,
		CASE c.confupdtype
			WHEN 'c' THEN 'CASCADE'
			WHEN 'n' THEN 'SET NULL'
			WHEN 'd' THEN 'SET DEFAULT'
			WHEN 'r' THEN 'RESTRICT'
			WHEN 'a' THEN 'NO ACTION'
		END AS foreign_update_rule,
		CASE c.confdeltype
			WHEN 'c' THEN 'CASCADE'
			WHEN 'n' THEN 'SET NULL'
			WHEN 'd' THEN 'SET DEFAULT'
			WHEN 'r' THEN 'RESTRICT'
			WHEN 'a' THEN 'NO ACTION'
		END AS foreign_delete_rule,
		c.condeferrable AS deferrable,
		c.condeferred AS initially_deferred,
		%s AS period
	FROM pg_constraint      AS c
	INNER JOIN pg_namespace AS nc ON nc.oid = c.connamespace
	INNER JOIN pg_class     AS r1 ON r1.oid = c.conrelid
	INNER JOIN pg_class     AS r2 ON r2.oid = c.confrelid
	INNER JOIN pg_namespace AS n1 ON n1.oid = r1.relnamespace
	INNER JOIN pg_namespace AS n2 ON n2.oid = r2.relnamespace
	CROSS JOIN UNNEST(c.conkey, c.confkey) with ordinality AS k(key1, key2, ordinality)
	INNER JOIN pg_attribute AS a1
		ON  a1.attrelid = c.conrelid
		AND a1.attnum   = k.key1
	INNER JOIN pg_attribute AS a2
		ON  a2.attrelid = c.confrelid
		AND a2.attnum   = k.key2
	WHERE c.contype = 'f' AND n1.nspname || '.' || r1.relname = ANY($1::text[])
	ORDER BY constraint_schema, table_schema, table_name, constraint_name, k.ordinality
	`, periodCol)

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type identifier struct {
		constraintSchema string
		tableSchema      string
		tableName        string
		constraintName   string
	}
	type constraint struct {
		tableSchema, constraintName, tableName, foreignTableSchema, foreignTableName, foreignUpdateRule, foreignDeleteRule string
		columns, foreignColumns                                                                                            []string
		deferrable, initiallyDeferred, period                                                                              bool
	}

	constraints := make(map[identifier]constraint)

	for rows.Next() {
		var constraintSchema, tableSchema, constraintName, tableName, columnName, foreignTableSchema, foreignTableName, foreignColumnName, foreignUpdateRule, foreignDeleteRule string
		var deferrable, initiallyDeferred, period bool
		err = rows.Scan(&constraintSchema, &tableSchema, &constraintName, &tableName, &columnName, &foreignTableSchema, &foreignTableName, &foreignColumnName, &foreignUpdateRule, &foreignDeleteRule, &deferrable, &initiallyDeferred, &period)
		if err != nil {
			return nil, err
		}
		key := identifier{
			constraintSchema: constraintSchema,
			tableSchema:      tableSchema,
			tableName:        tableName,
			constraintName:   constraintName,
		}
		if _, exist := constraints[key]; !exist {
			constraints[key] = constraint{
				tableSchema, constraintName, tableName, foreignTableSchema, foreignTableName, foreignUpdateRule, foreignDeleteRule,
				[]string{}, []string{},
				deferrable, initiallyDeferred, period,
			}
		}
		c := constraints[key]
		c.columns = append(c.columns, columnName)
		c.foreignColumns = append(c.foreignColumns, foreignColumnName)
		constraints[key] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var keys []identifier
	for key := range constraints {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b identifier) int {
		return cmp.Or(
			cmp.Compare(a.constraintSchema, b.constraintSchema),
			cmp.Compare(a.tableSchema, b.tableSchema),
			cmp.Compare(a.tableName, b.tableName),
			cmp.Compare(a.constraintName, b.constraintName),
		)
	})

	result := make(map[string][]string, len(tableNames))
	for _, key := range keys {
		c := constraints[key]
		var escapedColumns []string
		for i := range c.columns {
			escaped := d.quoteIdentifierIfNeeded(c.columns[i])
			if c.period && i == len(c.columns)-1 {
				escaped = "PERIOD " + escaped
			}
			escapedColumns = append(escapedColumns, escaped)
		}
		var escapedForeignColumns []string
		for i := range c.foreignColumns {
			escaped := d.quoteIdentifierIfNeeded(c.foreignColumns[i])
			if c.period && i == len(c.foreignColumns)-1 {
				escaped = "PERIOD " + escaped
			}
			escapedForeignColumns = append(escapedForeignColumns, escaped)
		}
		var constraintOptions string
		if c.deferrable {
			if c.initiallyDeferred {
				constraintOptions = " DEFERRABLE INITIALLY DEFERRED"
			} else {
				constraintOptions = " DEFERRABLE INITIALLY IMMEDIATE"
			}
		}
		def := fmt.Sprintf(
			"ALTER TABLE ONLY %s.%s ADD CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s.%s (%s) ON UPDATE %s ON DELETE %s%s",
			d.quoteIdentifierIfNeeded(c.tableSchema), d.quoteIdentifierIfNeeded(c.tableName), d.quoteIdentifierIfNeeded(c.constraintName), strings.Join(escapedColumns, ", "),
			d.quoteIdentifierIfNeeded(c.foreignTableSchema), d.quoteIdentifierIfNeeded(c.foreignTableName), strings.Join(escapedForeignColumns, ", "), c.foreignUpdateRule, c.foreignDeleteRule,
			constraintOptions,
		)
		tableName := c.tableSchema + "." + c.tableName
		result[tableName] = append(result[tableName], def)
	}
	return result, nil
}

func (d *PostgresDatabase) getRowLevelSecurityDefsForTables(tableNames []string) (map[string][]string, error) {
	const query = `
		SELECT nsp.nspname || '.' || cls.relname AS qualified_table_name, nsp.nspname, cls.relname, cls.relrowsecurity, cls.relforcerowsecurity
		FROM pg_class cls
		INNER JOIN pg_namespace nsp ON nsp.oid = cls.relnamespace
		WHERE nsp.nspname || '.' || cls.relname = ANY($1::text[])
		  AND (cls.relrowsecurity OR cls.relforcerowsecurity)
	`
	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]string, len(tableNames))
	for rows.Next() {
		var qualifiedTableName, schemaName, tableName string
		var rowSecurity, forceRowSecurity bool
		if err := rows.Scan(&qualifiedTableName, &schemaName, &tableName, &rowSecurity, &forceRowSecurity); err != nil {
			return nil, err
		}
		escapedTableName := fmt.Sprintf("%s.%s", d.quoteIdentifierIfNeeded(schemaName), d.quoteIdentifierIfNeeded(tableName))
		if rowSecurity {
			result[qualifiedTableName] = append(result[qualifiedTableName], fmt.Sprintf("ALTER TABLE %s ENABLE ROW LEVEL SECURITY;", escapedTableName))
		}
		if forceRowSecurity {
			result[qualifiedTableName] = append(result[qualifiedTableName], fmt.Sprintf("ALTER TABLE %s FORCE ROW LEVEL SECURITY;", escapedTableName))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (d *PostgresDatabase) getPolicyDefsForTables(tableNames []string) (map[string][]string, error) {
	const query = `
		SELECT schemaname || '.' || tablename AS qualified_table_name, schemaname, tablename, policyname, permissive, roles, cmd, qual, with_check
		FROM pg_policies
		WHERE schemaname || '.' || tablename = ANY($1::text[])
	`
	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]string, len(tableNames))
	for rows.Next() {
		var (
			qualifiedTableName, schemaName, tableName, policyName, permissive, roles, cmd string
			using, withCheck                                                              sql.NullString
		)
		err = rows.Scan(&qualifiedTableName, &schemaName, &tableName, &policyName, &permissive, &roles, &cmd, &using, &withCheck)
		if err != nil {
			return nil, err
		}
		roles = policyRolesPrefixRegex.ReplaceAllString(roles, "")
		roles = policyRolesSuffixRegex.ReplaceAllString(roles, "")
		// Qualify the table name with its schema; otherwise policies on tables
		// outside the default schema resolve to the wrong table when re-parsed
		def := fmt.Sprintf(
			"CREATE POLICY %s ON %s.%s AS %s FOR %s TO %s",
			policyName, d.quoteIdentifierIfNeeded(schemaName), d.quoteIdentifierIfNeeded(tableName), permissive, cmd, roles,
		)
		if using.Valid {
			def += fmt.Sprintf(" USING (%s)", using.String)
		}
		if withCheck.Valid {
			def += fmt.Sprintf(" WITH CHECK %s", withCheck.String)
		}
		result[qualifiedTableName] = append(result[qualifiedTableName], def+";")
	}
	return result, nil
}

func (d *PostgresDatabase) getCheckConstraintsForTables(tableNames []string) (map[string][]CheckConstraint, error) {
	const query = `SELECT nsp.nspname || '.' || cls.relname, con.conname, pg_get_constraintdef(con.oid, true), att.attname
	FROM   pg_constraint con
	JOIN   pg_namespace nsp ON nsp.oid = con.connamespace
	JOIN   pg_class cls ON cls.oid = con.conrelid
	LEFT JOIN pg_attribute att ON att.attrelid = con.conrelid
	                          AND array_length(con.conkey, 1) = 1
	                          AND att.attnum = con.conkey[1]
	WHERE  con.contype = 'c'
	AND    nsp.nspname || '.' || cls.relname = ANY($1::text[])
	ORDER BY nsp.nspname, cls.relname, con.conname`

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]CheckConstraint, len(tableNames))
	for rows.Next() {
		var tableName, constraintName, constraintDef string
		var columnName *string
		err = rows.Scan(&tableName, &constraintName, &constraintDef, &columnName)
		if err != nil {
			return nil, err
		}
		constraintDef = exportCheckConstraintDef(constraintDef)
		check := CheckConstraint{
			Name:       constraintName,
			Definition: constraintDef,
		}
		if columnName != nil {
			check.column = *columnName
		}
		result[tableName] = append(result[tableName], check)
	}
	return result, nil
}

// splitInlineChecks returns the CHECKs to export inline, keyed by column name,
// and the rest as table constraints. A column holds at most one inline CHECK,
// so a column with several keeps all of them as table constraints.
func splitInlineChecks(checks []CheckConstraint) (map[string]CheckConstraint, []CheckConstraint) {
	checksPerColumn := make(map[string]int)
	for _, check := range checks {
		checksPerColumn[check.column]++
	}
	inlineChecks := make(map[string]CheckConstraint)
	var tableChecks []CheckConstraint
	for _, check := range checks {
		if check.column != "" && checksPerColumn[check.column] == 1 {
			inlineChecks[check.column] = check
		} else {
			tableChecks = append(tableChecks, check)
		}
	}
	return inlineChecks, tableChecks
}

func (d *PostgresDatabase) getUniqueConstraintsForTables(tableNames []string) (map[string]map[string]string, error) {
	const query = `SELECT nsp.nspname || '.' || cls.relname AS qualified_table_name, nsp.nspname, cls.relname, con.conname, pg_get_constraintdef(con.oid)
	FROM   pg_constraint con
	JOIN   pg_namespace nsp ON nsp.oid = con.connamespace
	JOIN   pg_class cls ON cls.oid = con.conrelid
	WHERE  con.contype = 'u'
	AND    nsp.nspname || '.' || cls.relname = ANY($1::text[])`

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]map[string]string, len(tableNames))
	for rows.Next() {
		var tableName, schema, table, constraintName, constraintDef string
		err = rows.Scan(&tableName, &schema, &table, &constraintName, &constraintDef)
		if err != nil {
			return nil, err
		}
		if result[tableName] == nil {
			result[tableName] = make(map[string]string)
		}
		result[tableName][constraintName] = fmt.Sprintf("ALTER TABLE %s.%s ADD CONSTRAINT %s %s",
			d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table),
			d.quoteIdentifierIfNeeded(constraintName), constraintDef,
		)
	}
	return result, nil
}

func (d *PostgresDatabase) getExclusionDefsForTables(tableNames []string) (map[string][]string, error) {
	const query = `SELECT nsp.nspname || '.' || cls.relname AS qualified_table_name, nsp.nspname, cls.relname, con.conname, pg_get_constraintdef(con.oid, true)
	FROM   pg_constraint con
	JOIN   pg_namespace nsp ON nsp.oid = con.connamespace
	JOIN   pg_class cls ON cls.oid = con.conrelid
	WHERE  con.contype = 'x'
	AND    nsp.nspname || '.' || cls.relname = ANY($1::text[])`

	rows, err := d.db.Query(query, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]string, len(tableNames))
	for rows.Next() {
		var tableName, schema, table, constraintName, constraintDef string
		err = rows.Scan(&tableName, &schema, &table, &constraintName, &constraintDef)
		if err != nil {
			return nil, err
		}
		result[tableName] = append(result[tableName], fmt.Sprintf("ALTER TABLE %s.%s ADD CONSTRAINT %s %s",
			d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table),
			d.quoteIdentifierIfNeeded(constraintName), constraintDef,
		))
	}
	return result, nil
}

func (d *PostgresDatabase) getCommentsForTables(tableNames []string) (map[string][]string, error) {
	result := make(map[string][]string, len(tableNames))

	// Table comments
	tableRows, err := d.db.Query(`
		SELECT n.nspname || '.' || c.relname AS qualified_table_name, obj_description(c.oid)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind in ('r', 'p')
		AND obj_description(c.oid) IS NOT NULL
		AND n.nspname || '.' || c.relname = ANY($1::text[])
	`, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer tableRows.Close()
	for tableRows.Next() {
		var tableName, comment string
		if err := tableRows.Scan(&tableName, &comment); err != nil {
			return nil, err
		}
		schema, table := splitTableName(tableName, d.GetDefaultSchema())
		result[tableName] = append(result[tableName], fmt.Sprintf("COMMENT ON TABLE %s.%s IS %s;", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table), schemaLib.StringConstant(comment)))
	}

	// Column comments
	columnRows, err := d.db.Query(`
		SELECT
			n.nspname || '.' || c.relname AS qualified_table_name,
			a.attname AS column_name,
			col_description(a.attrelid, a.attnum) AS comment
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p')
		  AND n.nspname || '.' || c.relname = ANY($1::text[])
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		  AND col_description(a.attrelid, a.attnum) IS NOT NULL
		ORDER BY n.nspname, c.relname, a.attnum;
	`, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer columnRows.Close()
	for columnRows.Next() {
		var tableName, columnName, comment string
		if err := columnRows.Scan(&tableName, &columnName, &comment); err != nil {
			return nil, err
		}
		schema, table := splitTableName(tableName, d.GetDefaultSchema())
		result[tableName] = append(result[tableName], fmt.Sprintf("COMMENT ON COLUMN %s.%s.%s IS %s;", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table), d.quoteIdentifierIfNeeded(columnName), schemaLib.StringConstant(comment)))
	}

	// Index comments (for indexes on this table)
	indexRows, err := d.db.Query(`
		SELECT n.nspname || '.' || t.relname AS qualified_table_name, i.relname AS index_name, obj_description(i.oid, 'pg_class') AS comment
		FROM pg_class t
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_index ix ON t.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		WHERE t.relkind IN ('r', 'p')
		  AND n.nspname || '.' || t.relname = ANY($1::text[])
		  AND obj_description(i.oid, 'pg_class') IS NOT NULL
	`, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer indexRows.Close()
	for indexRows.Next() {
		var tableName, indexName, comment string
		if err := indexRows.Scan(&tableName, &indexName, &comment); err != nil {
			return nil, err
		}
		schema, _ := splitTableName(tableName, d.GetDefaultSchema())
		result[tableName] = append(result[tableName], fmt.Sprintf("COMMENT ON INDEX %s.%s IS %s;", d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(indexName), schemaLib.StringConstant(comment)))
	}

	// Constraint comments
	constraintRows, err := d.db.Query(`
		SELECT n.nspname || '.' || c.relname AS qualified_table_name, con.conname AS constraint_name, obj_description(con.oid, 'pg_constraint') AS comment
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname || '.' || c.relname = ANY($1::text[])
		  AND obj_description(con.oid, 'pg_constraint') IS NOT NULL
	`, pq.Array(tableNames))
	if err != nil {
		return nil, err
	}
	defer constraintRows.Close()
	for constraintRows.Next() {
		var tableName, constraintName, comment string
		if err := constraintRows.Scan(&tableName, &constraintName, &comment); err != nil {
			return nil, err
		}
		schema, table := splitTableName(tableName, d.GetDefaultSchema())
		result[tableName] = append(result[tableName], fmt.Sprintf("COMMENT ON CONSTRAINT %s ON %s.%s IS %s;", d.quoteIdentifierIfNeeded(constraintName), d.quoteIdentifierIfNeeded(schema), d.quoteIdentifierIfNeeded(table), schemaLib.StringConstant(comment)))
	}

	return result, nil
}

func (d *PostgresDatabase) getPrivilegeDefsForTables(tableNames []string) (map[string][]string, error) {
	// If no roles are specified to include, don't query privileges at all
	if !d.generatorConfig.ManagesPrivileges() {
		return map[string][]string{}, nil
	}

	// Privileges are read from pg_class.relacl rather than
	// information_schema.table_privileges, which reports
	//
	//     is_grantable = pg_has_role(grantee, relowner, 'USAGE') OR <ACL grant option>
	//
	// so every grantee that holds the table owner role (directly or through
	// another role) is reported as grantable even when the ACL carries no grant
	// option. The diff then emits REVOKE GRANT OPTION FOR ... on every run, and
	// the REVOKE cannot take a grant option away from an ACL that never had one,
	// so the schema never converges. The same view also hides rows from anyone
	// who is neither the grantor nor a member of the grantee, which leaves a
	// non-superuser connection seeing no privileges at all.
	//
	// relkind and privilege_type keep the coverage the view had ('r', 'v', 'f',
	// 'p' and the seven SQL-standard privileges) plus the materialized views
	// added in #1376, so MAINTAIN (PostgreSQL 17+) is not read as an extra
	// privilege to revoke.
	//
	// The ACL holds one entry per grantor, so a privilege granted to the same
	// grantee by several roles is collapsed into one row that is grantable when
	// any grantor gave the grant option.
	const query = `
		WITH relation_privileges AS (
			SELECT
				n.nspname AS table_schema,
				c.relname AS table_name,
				CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(acl.grantee) END AS grantee,
				CASE WHEN bool_or(acl.is_grantable) THEN 'YES' ELSE 'NO' END AS is_grantable,
				acl.privilege_type
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace,
			LATERAL aclexplode(c.relacl) AS acl
			WHERE c.relkind IN ('r', 'v', 'f', 'p', 'm')
			AND acl.grantee <> c.relowner
			AND acl.privilege_type IN ('SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE', 'REFERENCES', 'TRIGGER')
			GROUP BY n.nspname, c.relname, acl.grantee, acl.privilege_type
		)
		SELECT
			table_schema, table_name,
			grantee,
			is_grantable,
			string_agg(privilege_type, ', ' ORDER BY privilege_type) AS privileges
		FROM relation_privileges
		WHERE table_schema || '.' || table_name = ANY($1::text[])
		AND ($2::text[] IS NULL OR grantee = ANY($2::text[]))
		GROUP BY table_schema, table_name, grantee, is_grantable
		ORDER BY table_schema, table_name, grantee, is_grantable
	`

	rows, err := d.db.Query(query, pq.Array(tableNames), d.managedGranteeArgs())
	if err != nil {
		return nil, fmt.Errorf("failed to query privileges: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]string, len(tableNames))
	for rows.Next() {
		var schemaName, relationName, grantee, isGrantable, privileges string
		if err := rows.Scan(&schemaName, &relationName, &grantee, &isGrantable, &privileges); err != nil {
			return nil, fmt.Errorf("failed to scan privilege row: %w", err)
		}
		if !d.isExportedGrantee(grantee) {
			continue
		}

		escapedGrantee := grantee
		if grantee != "PUBLIC" {
			// PUBLIC is a special keyword and should not be quoted
			escapedGrantee = d.quoteIdentifierIfNeeded(grantee)
		}

		tableName := schemaName + "." + relationName
		quotedTable := d.quoteIdentifierIfNeeded(schemaName) + "." + d.quoteIdentifierIfNeeded(relationName)
		grant := fmt.Sprintf("GRANT %s ON TABLE %s TO %s", privileges, quotedTable, escapedGrantee)
		if isGrantable == "YES" {
			grant += " WITH GRANT OPTION"
		}
		result[tableName] = append(result[tableName], grant)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Column-level privileges (pg_attribute.attacl). Unlike
	// information_schema.column_privileges, attacl contains only explicit
	// column grants, not ones implied by table-level grants. As with table
	// privileges, entries from several grantors are collapsed per column.
	const columnQuery = `
		WITH column_privileges AS (
			SELECT
				n.nspname, c.relname,
				CASE WHEN acl.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(acl.grantee) END AS grantee,
				bool_or(acl.is_grantable) AS is_grantable,
				acl.privilege_type,
				at.attname
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_attribute at ON at.attrelid = c.oid AND at.attacl IS NOT NULL AND NOT at.attisdropped,
			LATERAL aclexplode(at.attacl) AS acl
			WHERE n.nspname || '.' || c.relname = ANY($1::text[])
			AND acl.grantee <> c.relowner
			GROUP BY n.nspname, c.relname, acl.grantee, acl.privilege_type, at.attname
		)
		SELECT
			nspname, relname, grantee, is_grantable, privilege_type,
			string_agg(attname, ', ' ORDER BY attname) AS columns
		FROM column_privileges
		WHERE $2::text[] IS NULL OR grantee = ANY($2::text[])
		GROUP BY nspname, relname, grantee, is_grantable, privilege_type
		ORDER BY nspname, relname, grantee, privilege_type, is_grantable
	`

	colRows, err := d.db.Query(columnQuery, pq.Array(tableNames), d.managedGranteeArgs())
	if err != nil {
		return nil, fmt.Errorf("failed to query column privileges: %w", err)
	}
	defer colRows.Close()

	for colRows.Next() {
		var schemaName, relationName, grantee, privilegeType, columns string
		var isGrantable bool
		if err := colRows.Scan(&schemaName, &relationName, &grantee, &isGrantable, &privilegeType, &columns); err != nil {
			return nil, fmt.Errorf("failed to scan column privilege row: %w", err)
		}
		if !d.isExportedGrantee(grantee) {
			continue
		}

		escapedGrantee := grantee
		if grantee != "PUBLIC" {
			escapedGrantee = d.quoteIdentifierIfNeeded(grantee)
		}

		colNames := strings.Split(columns, ", ")
		escapedCols := make([]string, len(colNames))
		for i, col := range colNames {
			escapedCols[i] = d.quoteIdentifierIfNeeded(col)
		}

		tableName := schemaName + "." + relationName
		quotedTable := d.quoteIdentifierIfNeeded(schemaName) + "." + d.quoteIdentifierIfNeeded(relationName)
		grant := fmt.Sprintf("GRANT %s (%s) ON TABLE %s TO %s",
			privilegeType, strings.Join(escapedCols, ", "), quotedTable, escapedGrantee)
		if isGrantable {
			grant += " WITH GRANT OPTION"
		}
		result[tableName] = append(result[tableName], grant)
	}

	return result, colRows.Err()
}
