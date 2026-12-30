package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	_ "github.com/microsoft/go-mssqldb"
	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/util"
)

const indent = "    "

type databaseInfo struct {
	tableName   []string
	columns     map[string][]column
	indexDefs   map[string][]*indexDef
	foreignDefs map[string][]string
	checkDefs   map[string][]string
}

type MssqlDatabase struct {
	config          database.Config
	db              *sql.DB
	defaultSchema   *string
	info            databaseInfo
	generatorConfig database.GeneratorConfig
}

func NewDatabase(config database.Config) (database.Database, error) {
	db, err := sql.Open("sqlserver", mssqlBuildDSN(config))
	if err != nil {
		return nil, err
	}

	return &MssqlDatabase{
		db:     db,
		config: config,
	}, nil
}

func (d *MssqlDatabase) ExportDDLs() (string, error) {
	var ddls []string

	err := d.updateDatabaesInfo()
	if err != nil {
		return "", err
	}

	tableNames := d.tableNames()
	for _, tableName := range tableNames {
		ddl, err := d.exportTableDDL(tableName)
		if err != nil {
			return "", err
		}

		ddls = append(ddls, ddl)
	}

	viewDDLs, err := d.views()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, viewDDLs...)

	triggerDDLs, err := d.triggers()
	if err != nil {
		return "", err
	}
	ddls = append(ddls, triggerDDLs...)

	return strings.Join(ddls, "\n\n"), nil
}

func (d *MssqlDatabase) updateDatabaesInfo() error {
	var err error

	err = d.updateTableNames()
	if err != nil {
		return err
	}
	err = d.updateColumns()
	if err != nil {
		return err
	}
	err = d.updateIndexDefs()
	if err != nil {
		return err
	}
	err = d.updateForeignDefs()
	if err != nil {
		return err
	}
	err = d.updateCheckDefs()
	if err != nil {
		return err
	}

	return nil
}

func (d *MssqlDatabase) updateTableNames() error {
	rows, err := d.db.Query(`
		SELECT
			schema_name(schema_id) AS table_schema,
			name
		FROM sys.objects
		WHERE type = 'U'
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	tables := []string{}
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			return err
		}
		tables = append(tables, schema+"."+name)
	}
	d.info.tableName = tables
	return nil
}

func (d *MssqlDatabase) tableNames() []string {
	return d.info.tableName
}

func (d *MssqlDatabase) exportTableDDL(table string) (string, error) {
	cols := d.getColumns(table)
	indexDefs := d.getIndexDefs(table)
	foreignDefs := d.getForeignDefs(table)
	checkDefs := d.getCheckDefs(table)
	return d.buildExportTableDDL(table, cols, indexDefs, foreignDefs, checkDefs), nil
}

func (d *MssqlDatabase) buildExportTableDDL(table string, columns []column, indexDefs []*indexDef, foreignDefs []string, checkDefs []string) string {
	var queryBuilder strings.Builder
	fmt.Fprintf(&queryBuilder, "CREATE TABLE %s (", table)
	for i, col := range columns {
		if i > 0 {
			fmt.Fprint(&queryBuilder, ",")
		}
		fmt.Fprint(&queryBuilder, "\n"+indent)
		fmt.Fprintf(&queryBuilder, "%s %s", d.quoteIdentifier(col.Name), col.dataType)
		if length, ok := col.getLength(); ok {
			fmt.Fprintf(&queryBuilder, "(%s)", length)
		}
		if !col.Nullable {
			fmt.Fprint(&queryBuilder, " NOT NULL")
		}
		if col.DefaultName != "" {
			fmt.Fprintf(&queryBuilder, " CONSTRAINT %s DEFAULT %s", d.quoteIdentifier(col.DefaultName), col.DefaultVal)
		}
		if col.Identity != nil {
			fmt.Fprintf(&queryBuilder, " IDENTITY(%s,%s)", col.Identity.SeedValue, col.Identity.IncrementValue)
			if col.Identity.NotForReplication {
				fmt.Fprint(&queryBuilder, " NOT FOR REPLICATION")
			}
		}
		if col.Check != nil {
			fmt.Fprintf(&queryBuilder, " CONSTRAINT %s CHECK", d.quoteIdentifier(col.Check.Name))
			if col.Check.NotForReplication {
				fmt.Fprint(&queryBuilder, " NOT FOR REPLICATION")
			}
			fmt.Fprintf(&queryBuilder, " %s", col.Check.Definition)
		}
	}

	// PRIMARY KEY
	for _, indexDef := range indexDefs {
		if !indexDef.primary {
			continue
		}
		fmt.Fprint(&queryBuilder, ",\n"+indent)
		fmt.Fprintf(&queryBuilder, "CONSTRAINT %s PRIMARY KEY", d.quoteIdentifier(indexDef.name))

		if indexDef.indexType == "CLUSTERED" || indexDef.indexType == "NONCLUSTERED" {
			fmt.Fprintf(&queryBuilder, " %s", indexDef.indexType)
		}
		fmt.Fprintf(&queryBuilder, " (%s)", strings.Join(indexDef.columns, ", "))
		if len(indexDef.options) > 0 {
			fmt.Fprint(&queryBuilder, " WITH (")
			for i, option := range indexDef.options {
				if i > 0 {
					fmt.Fprint(&queryBuilder, ",")
				}
				fmt.Fprintf(&queryBuilder, " %s", fmt.Sprintf("%s = %s", option.name, option.value))
			}
			fmt.Fprint(&queryBuilder, " )")
		}
	}

	// UNIQUE CONSTRAINTS (that were created as constraints, not indexes)
	for _, indexDef := range indexDefs {
		if indexDef.primary || !indexDef.unique || !indexDef.constraint {
			continue
		}
		fmt.Fprint(&queryBuilder, ",\n"+indent)
		fmt.Fprintf(&queryBuilder, "CONSTRAINT %s UNIQUE", d.quoteIdentifier(indexDef.name))

		if indexDef.indexType == "CLUSTERED" || indexDef.indexType == "NONCLUSTERED" {
			fmt.Fprintf(&queryBuilder, " %s", indexDef.indexType)
		}
		fmt.Fprintf(&queryBuilder, " (%s)", strings.Join(indexDef.columns, ", "))
	}

	for _, v := range checkDefs {
		fmt.Fprint(&queryBuilder, ",\n"+indent)
		fmt.Fprint(&queryBuilder, v)
	}

	for _, v := range foreignDefs {
		fmt.Fprint(&queryBuilder, ",\n"+indent)
		fmt.Fprint(&queryBuilder, v)
	}
	fmt.Fprintf(&queryBuilder, "\n);\n")

	for _, indexDef := range indexDefs {
		if indexDef.primary {
			continue
		}
		// Skip unique constraints - they're already handled inside the table definition
		if indexDef.unique && indexDef.constraint {
			continue
		}
		if indexDef.unique {
			fmt.Fprint(&queryBuilder, "CREATE UNIQUE")
		} else {
			fmt.Fprint(&queryBuilder, "CREATE")
		}
		switch indexDef.indexType {
		case "CLUSTERED", "NONCLUSTERED", "NONCLUSTERED COLUMNSTORE":
			fmt.Fprintf(&queryBuilder, " %s", indexDef.indexType)
		}
		if !indexDef.constraint {
			fmt.Fprintf(&queryBuilder, " INDEX %s ON %s", d.quoteIdentifier(indexDef.name), table)
		}
		if indexDef.indexType == "NONCLUSTERED COLUMNSTORE" {
			fmt.Fprintf(&queryBuilder, " (%s)", strings.Join(indexDef.included, ", "))
		} else {
			fmt.Fprintf(&queryBuilder, " (%s)", strings.Join(indexDef.columns, ", "))
			if len(indexDef.included) > 0 {
				fmt.Fprintf(&queryBuilder, " INCLUDE (%s)", strings.Join(indexDef.included, ", "))
			}
		}
		if indexDef.filter != nil {
			fmt.Fprintf(&queryBuilder, " WHERE %s", *indexDef.filter)
		}
		if len(indexDef.options) > 0 {
			fmt.Fprint(&queryBuilder, " WITH (")
			for i, option := range indexDef.options {
				if i > 0 {
					fmt.Fprint(&queryBuilder, ",")
				}
				fmt.Fprintf(&queryBuilder, " %s", fmt.Sprintf("%s = %s", option.name, option.value))
			}
			fmt.Fprint(&queryBuilder, " )")
		}
		fmt.Fprintf(&queryBuilder, ";")
	}
	return strings.TrimSuffix(queryBuilder.String(), "\n")
}

type column struct {
	Name        string
	dataType    string
	MaxLength   string
	Scale       string
	Nullable    bool
	Identity    *identity
	DefaultName string
	DefaultVal  string
	Check       *check
}

func (c column) getLength() (string, bool) {
	switch c.dataType {
	case "char", "varchar", "binary", "varbinary":
		if c.MaxLength == "-1" {
			return "max", true
		}
		return c.MaxLength, true
	case "nvarchar", "nchar":
		if c.MaxLength == "-1" {
			return "max", true
		}
		maxLength, err := strconv.Atoi(c.MaxLength)
		if err != nil {
			return "", false
		}
		return strconv.Itoa(int(maxLength / 2)), true
	case "datetimeoffset", "datetime2":
		if c.Scale == "7" {
			return "", false
		}
		return c.Scale, true
	case "numeric", "decimal":
		if c.Scale == "0" {
			if c.MaxLength == "18" { // The default precision is 18.
				return "", false
			}
			return c.MaxLength, true
		}
		return c.MaxLength + ", " + c.Scale, true
	}
	return "", false
}

type identity struct {
	SeedValue         string
	IncrementValue    string
	NotForReplication bool
}

type check struct {
	Name              string
	Definition        string
	NotForReplication bool
}

func (d *MssqlDatabase) updateColumns() error {
	query := `SELECT
	schema_name = SCHEMA_NAME(o.schema_id),
	table_name = OBJECT_NAME(o.object_id),
	c.name,
	[type_name] = tp.name,
	c.max_length,
	c.precision,
	c.scale,
	c.is_nullable,
	c.is_identity,
	ic.seed_value,
	ic.increment_value,
	ic.is_not_for_replication,
	c.default_object_id,
	default_name = OBJECT_NAME(c.default_object_id),
	default_definition = OBJECT_DEFINITION(c.default_object_id),
	cc.name,
	cc.definition,
	cc.is_not_for_replication
FROM sys.objects o WITH(NOLOCK)
JOIN sys.columns c WITH(NOLOCK) on o.object_id = c.object_id
JOIN sys.types tp WITH(NOLOCK) ON c.user_type_id = tp.user_type_id
LEFT JOIN sys.check_constraints cc WITH(NOLOCK) ON c.[object_id] = cc.parent_object_id AND cc.parent_column_id = c.column_id
	-- A column can hold one CHECK here. When it has several, updateCheckDefs() exports them.
	AND (cc.is_not_for_replication = 1 OR NOT EXISTS (
		SELECT 1 FROM sys.check_constraints other WITH(NOLOCK)
		WHERE other.parent_object_id = cc.parent_object_id AND other.parent_column_id = cc.parent_column_id AND other.[object_id] <> cc.[object_id]
	))
LEFT JOIN sys.identity_columns ic WITH(NOLOCK) ON c.[object_id] = ic.[object_id] AND ic.[column_id] = c.[column_id]
WHERE o.type = 'U'
ORDER BY c.object_id, COLUMNPROPERTY(c.object_id, c.name, 'ordinal')
`

	rows, err := d.db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()

	allCols := make(map[string][]column)
	for rows.Next() {
		col := column{}
		var colName, dataType, maxLen, precision, scale, defaultId string
		var seedValue, incrementValue, defaultName, defaultVal, checkName, checkDefinition *string
		var schemaName, tableName *string
		var isNullable, isIdentity bool
		var identityNotForReplication, checkNotForReplication *bool
		err = rows.Scan(&schemaName, &tableName, &colName, &dataType, &maxLen, &precision, &scale, &isNullable, &isIdentity, &seedValue, &incrementValue, &identityNotForReplication, &defaultId, &defaultName, &defaultVal, &checkName, &checkDefinition, &checkNotForReplication)
		if err != nil {
			return err
		}
		col.Name = colName
		col.MaxLength = maxLen
		switch dataType {
		case "numeric", "decimal":
			col.MaxLength = precision
		}
		col.Scale = scale
		if defaultId != "0" {
			col.DefaultName = *defaultName
			col.DefaultVal = *defaultVal
		}
		col.Nullable = isNullable
		col.dataType = dataType
		if isIdentity {
			col.Identity = &identity{
				SeedValue:         *seedValue,
				IncrementValue:    *incrementValue,
				NotForReplication: *identityNotForReplication,
			}
		}
		if checkName != nil {
			col.Check = &check{
				Name:              *checkName,
				Definition:        *checkDefinition,
				NotForReplication: *checkNotForReplication,
			}
		}
		key := *schemaName + "." + *tableName
		_, ok := allCols[key]
		if !ok {
			allCols[key] = []column{}
		}
		allCols[key] = append(allCols[key], col)
	}

	d.info.columns = allCols
	return nil
}

func (d *MssqlDatabase) getColumns(table string) []column {
	schema, table := splitTableName(table, d.GetDefaultSchema())
	cols, ok := d.info.columns[schema+"."+table]

	if ok {
		return cols
	} else {
		return []column{}
	}
}

type indexDef struct {
	name       string
	columns    []string
	primary    bool
	unique     bool
	constraint bool
	indexType  string
	filter     *string
	included   []string
	options    []indexOption
}

type indexOption struct {
	name  string
	value string
}

func (d *MssqlDatabase) updateIndexDefs() error {
	query := `SELECT
	SCHEMA_NAME(obj.schema_id) as schema_name,
    obj.name as table_name,
	ind.name AS index_name,
	ind.is_primary_key,
	ind.is_unique,
	ind.is_unique_constraint,
	ind.type_desc,
	ind.filter_definition,
	ind.is_padded,
	ind.fill_factor,
	ind.ignore_dup_key,
	st.no_recompute,
	st.is_incremental,
	ind.allow_row_locks,
	ind.allow_page_locks,
    COL_NAME(ic.object_id, ic.column_id) as column_name,
    ic.is_descending_key,
    ic.is_included_column
FROM sys.objects obj
INNER JOIN sys.indexes ind ON obj.object_id = ind.object_id
INNER JOIN sys.stats st ON ind.object_id = st.object_id AND ind.index_id = st.stats_id
INNER JOIN sys.index_columns ic ON ind.index_id = ic.index_id AND ind.object_id = ic.object_id
WHERE obj.type = 'U'
ORDER BY obj.object_id, ind.index_id, ic.key_ordinal
`

	// `sys.stats.is_incremental` only exists SQL Server 2014 (12.x) and above.
	// https://learn.microsoft.com/en-us/sql/relational-databases/system-catalog-views/sys-stats-transact-sql?view=sql-server-ver16
	var hasIncremental int
	err := d.db.QueryRow(`
		SELECT 1
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_NAME = 'sys.stats' AND COLUMN_NAME = 'is_incremental'
	`).Scan(&hasIncremental)
	if err != nil && err != sql.ErrNoRows {
		return nil
	}

	if hasIncremental != 1 {
		query = strings.Replace(query, "st.is_incremental", "0 as is_incremental", 1)
	}

	rows, err := d.db.Query(query)
	if err != nil {
		return nil
	}

	indexMap := make(map[string]map[string]*indexDef)
	var schemaName, tableName, columnName, indexName, typeDesc, fillfactor string
	var filter *string
	var isPrimary, isUnique, isConstraint, padIndex, ignoreDupKey, noRecompute, incremental, rowLocks, pageLocks, isDescending, isIncluded bool

	for rows.Next() {
		err = rows.Scan(&schemaName, &tableName, &indexName, &isPrimary, &isUnique, &isConstraint, &typeDesc, &filter, &padIndex, &fillfactor, &ignoreDupKey, &noRecompute, &incremental, &rowLocks, &pageLocks, &columnName, &isDescending, &isIncluded)
		if err != nil {
			return err
		}
		defer rows.Close()

		indexes, ok := indexMap[schemaName+"."+tableName]
		if !ok {
			indexes = make(map[string]*indexDef)
			indexMap[schemaName+"."+tableName] = indexes
		}

		definition, ok := indexes[indexName]

		if !ok {
			options := []indexOption{
				{name: "PAD_INDEX", value: boolToOnOff((padIndex))},
			}

			if padIndex {
				options = append(options, indexOption{name: "FILLFACTOR", value: fillfactor})
			}

			options = append(options, []indexOption{
				{name: "IGNORE_DUP_KEY", value: boolToOnOff(ignoreDupKey)},
				{name: "STATISTICS_NORECOMPUTE", value: boolToOnOff(noRecompute)},
				{name: "STATISTICS_INCREMENTAL", value: boolToOnOff(incremental)},
				{name: "ALLOW_ROW_LOCKS", value: boolToOnOff(rowLocks)},
				{name: "ALLOW_PAGE_LOCKS", value: boolToOnOff(pageLocks)},
			}...)

			definition = &indexDef{name: indexName, columns: []string{}, primary: isPrimary, unique: isUnique, constraint: isConstraint, indexType: typeDesc, filter: filter, included: []string{}, options: options}
			indexes[indexName] = definition
		}

		columnDefinition := d.quoteIdentifier(columnName)

		if isIncluded {
			definition.included = append(definition.included, columnDefinition)
		} else {
			if isDescending {
				columnDefinition += " DESC"
			}
			definition.columns = append(definition.columns, columnDefinition)
		}
	}

	indexDefs := make(map[string][]*indexDef)

	for tableName, indexes := range indexMap {
		tableIndexes := []*indexDef{}

		for _, indexDef := range util.CanonicalMapIter(indexes) {
			tableIndexes = append(tableIndexes, indexDef)
		}

		indexDefs[tableName] = tableIndexes
	}

	d.info.indexDefs = indexDefs

	return nil
}

func (d *MssqlDatabase) getIndexDefs(table string) []*indexDef {
	schema, table := splitTableName(table, d.GetDefaultSchema())

	indexDefs, ok := d.info.indexDefs[schema+"."+table]
	if ok {
		return indexDefs
	} else {
		return []*indexDef{}
	}
}

// foreignKeyInfo holds the aggregated information for a composite foreign key
type foreignKeyInfo struct {
	constraintName    string
	columns           []string
	foreignSchemaName string
	foreignTableName  string
	foreignColumns    []string
	foreignUpdateRule string
	foreignDeleteRule string
	notForReplication bool
}

func (d *MssqlDatabase) updateForeignDefs() error {
	// Order by constraint_column_id to get columns in the correct order for composite keys
	query := `SELECT
	SCHEMA_NAME(obj.schema_id),
    obj.name as table_name,
    f.name as constraint_name,
    COL_NAME(obj.object_id, fc.parent_column_id) as column_name,
    OBJECT_SCHEMA_NAME(f.referenced_object_id) as ref_schema_name,
    OBJECT_NAME(f.referenced_object_id) as ref_table_name,
    COL_NAME(f.referenced_object_id, fc.referenced_column_id) as ref_column_name,
    f.update_referential_action_desc,
	f.delete_referential_action_desc,
	f.is_not_for_replication,
	fc.constraint_column_id
FROM sys.objects obj
INNER JOIN sys.foreign_keys f ON f.parent_object_id = obj.object_id
INNER JOIN sys.foreign_key_columns fc ON f.object_id = fc.constraint_object_id
WHERE obj.type = 'U'
ORDER BY SCHEMA_NAME(obj.schema_id), obj.name, f.name, fc.constraint_column_id`

	rows, err := d.db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()

	// First pass: aggregate columns by constraint name
	// Key: schema.table:constraint_name
	fkInfos := make(map[string]*foreignKeyInfo)
	tableConstraints := make(map[string][]string) // schema.table -> list of constraint names (in order)

	for rows.Next() {
		var schemaName, tableName, constraintName, columnName, foreignSchemaName, foreignTableName, foreignColumnName, foreignUpdateRule, foreignDeleteRule string
		var notForReplication bool
		var columnId int

		err = rows.Scan(&schemaName, &tableName, &constraintName, &columnName, &foreignSchemaName, &foreignTableName, &foreignColumnName, &foreignUpdateRule, &foreignDeleteRule, &notForReplication, &columnId)
		if err != nil {
			return err
		}

		tableKey := schemaName + "." + tableName
		fkKey := tableKey + ":" + constraintName

		if fk, exists := fkInfos[fkKey]; exists {
			// Add column to existing FK
			fk.columns = append(fk.columns, columnName)
			fk.foreignColumns = append(fk.foreignColumns, foreignColumnName)
		} else {
			// New FK
			foreignUpdateRule = strings.Replace(foreignUpdateRule, "_", " ", -1)
			foreignDeleteRule = strings.Replace(foreignDeleteRule, "_", " ", -1)

			fkInfos[fkKey] = &foreignKeyInfo{
				constraintName:    constraintName,
				columns:           []string{columnName},
				foreignSchemaName: foreignSchemaName,
				foreignTableName:  foreignTableName,
				foreignColumns:    []string{foreignColumnName},
				foreignUpdateRule: foreignUpdateRule,
				foreignDeleteRule: foreignDeleteRule,
				notForReplication: notForReplication,
			}
			tableConstraints[tableKey] = append(tableConstraints[tableKey], constraintName)
		}
	}

	// Second pass: generate FK definitions
	defs := make(map[string][]string)
	for tableKey, constraintNames := range tableConstraints {
		for _, constraintName := range constraintNames {
			fkKey := tableKey + ":" + constraintName
			fk := fkInfos[fkKey]

			// Build column list: [col1],[col2],...
			columns := d.joinQuotedIdentifiers(fk.columns)
			foreignColumns := d.joinQuotedIdentifiers(fk.foreignColumns)

			def := fmt.Sprintf("CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s.%s (%s) ON UPDATE %s ON DELETE %s",
				d.quoteIdentifier(fk.constraintName), columns, d.quoteIdentifier(fk.foreignSchemaName), d.quoteIdentifier(fk.foreignTableName), foreignColumns,
				fk.foreignUpdateRule, fk.foreignDeleteRule)
			if fk.notForReplication {
				def += " NOT FOR REPLICATION"
			}

			defs[tableKey] = append(defs[tableKey], def)
		}
	}

	d.info.foreignDefs = defs

	return nil
}

func (d *MssqlDatabase) getForeignDefs(table string) []string {
	schema, table := splitTableName(table, d.GetDefaultSchema())

	if defs, ok := d.info.foreignDefs[schema+"."+table]; ok {
		return defs
	} else {
		return make([]string, 0)
	}
}

func (d *MssqlDatabase) updateCheckDefs() error {
	// Query for CHECK constraints exported as table constraints: those without a parent_column_id,
	// and those sharing a column with another one. The rest are handled in updateColumns().
	// NOT FOR REPLICATION stays on the column, as the parser only accepts it there.
	query := `
		SELECT
			SCHEMA_NAME(obj.schema_id) as schema_name,
			obj.name as table_name,
			cc.name as constraint_name,
			cc.definition as check_definition
		FROM sys.objects obj
		INNER JOIN sys.check_constraints cc ON cc.parent_object_id = obj.object_id
		WHERE obj.type = 'U'
			AND (cc.parent_column_id = 0 OR (cc.is_not_for_replication = 0 AND EXISTS (
				SELECT 1 FROM sys.check_constraints other
				WHERE other.parent_object_id = cc.parent_object_id AND other.parent_column_id = cc.parent_column_id AND other.[object_id] <> cc.[object_id]
			)))
	`

	rows, err := d.db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()

	defs := make(map[string][]string)

	for rows.Next() {
		var schemaName, tableName, constraintName, checkDefinition string

		err = rows.Scan(&schemaName, &tableName, &constraintName, &checkDefinition)
		if err != nil {
			return err
		}

		def := fmt.Sprintf("CONSTRAINT %s CHECK %s", d.quoteIdentifier(constraintName), checkDefinition)
		defs[schemaName+"."+tableName] = append(defs[schemaName+"."+tableName], def)
	}

	d.info.checkDefs = defs

	return nil
}

func (d *MssqlDatabase) getCheckDefs(table string) []string {
	schema, table := splitTableName(table, d.GetDefaultSchema())

	if defs, ok := d.info.checkDefs[schema+"."+table]; ok {
		return defs
	} else {
		return make([]string, 0)
	}
}

func boolToOnOff(in bool) string {
	if in {
		return "ON"
	} else {
		return "OFF"
	}
}

var (
	suffixSemicolon = regexp.MustCompile(`;$`)
	spaces          = regexp.MustCompile(`[ ]+`)
	lineComment     = regexp.MustCompile(`(?m)--.*$`)
)

func (d *MssqlDatabase) views() ([]string, error) {
	query := `SELECT
	sys.views.name as name,
	sys.sql_modules.definition as definition
FROM sys.views
INNER JOIN sys.objects ON
	sys.objects.object_id = sys.views.object_id
INNER JOIN sys.schemas ON
	sys.schemas.schema_id = sys.objects.schema_id
INNER JOIN sys.sql_modules
	ON sys.sql_modules.object_id = sys.objects.object_id
`

	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ddls []string
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return nil, err
		}
		definition = lineComment.ReplaceAllString(definition, "") //XXX - Line comments should be removed before removing newlines.
		definition = strings.TrimSpace(definition)
		definition = strings.ReplaceAll(definition, "\n", " ")
		definition = suffixSemicolon.ReplaceAllString(definition, "")
		definition = spaces.ReplaceAllString(definition, " ")
		ddls = append(ddls, definition+";")
	}
	return ddls, nil
}

func (d *MssqlDatabase) triggers() ([]string, error) {
	query := `SELECT
	s.definition
FROM sys.triggers tr
INNER JOIN sys.all_sql_modules s ON s.object_id = tr.object_id`

	rows, err := d.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	triggers := make([]string, 0)
	for rows.Next() {
		var definition string
		err = rows.Scan(&definition)
		if err != nil {
			return nil, err
		}
		triggers = append(triggers, definition+";")
	}

	return triggers, nil
}

func (d *MssqlDatabase) DB() *sql.DB {
	return d.db
}

func (d *MssqlDatabase) Close() error {
	return d.db.Close()
}

func (d *MssqlDatabase) GetDefaultSchema() string {
	if d.defaultSchema != nil {
		return *d.defaultSchema
	}

	var defaultSchema string
	query := `
		SELECT schema_name()
	`

	err := d.db.QueryRow(query).Scan(&defaultSchema)
	if err != nil {
		return ""
	}

	d.defaultSchema = &defaultSchema

	return defaultSchema
}

func mssqlBuildDSN(config database.Config) string {
	query := url.Values{}
	query.Add("database", config.DbName)
	if config.TrustServerCert {
		query.Add("TrustServerCertificate", "true")
	}

	var user *url.Userinfo
	if config.TrustedConnection {
		user = nil
	} else {
		user = url.UserPassword(config.User, config.Password)
	}

	u := &url.URL{
		Scheme:   "sqlserver",
		User:     user,
		Host:     fmt.Sprintf("%s:%d", config.Host, config.Port),
		Path:     config.Instance,
		RawQuery: query.Encode(),
	}
	return u.String()
}

func splitTableName(table string, defaultSchmea string) (string, string) {
	schema := defaultSchmea
	schemaTable := strings.SplitN(table, ".", 2)
	if len(schemaTable) == 2 {
		schema = schemaTable[0]
		table = schemaTable[1]
	}
	return schema, table
}

func forceQuoteName(name string) string {
	return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
}

func (d *MssqlDatabase) quoteIdentifier(name string) string {
	// SQL Server exports are canonicalized with brackets so round-trips are stable
	// even when the original schema mixed quoted and unquoted identifier styles.
	return forceQuoteName(name)
}

func (d *MssqlDatabase) joinQuotedIdentifiers(names []string) string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, d.quoteIdentifier(name))
	}
	return strings.Join(quoted, ", ")
}

func (d *MssqlDatabase) SetGeneratorConfig(config database.GeneratorConfig) {
	d.generatorConfig = config
}

func (d *MssqlDatabase) GetGeneratorConfig() database.GeneratorConfig {
	return d.generatorConfig
}

func (d *MssqlDatabase) SetupSession(ctx context.Context, conn *sql.Conn) error {
	return nil
}

func (d *MssqlDatabase) GetTransactionQueries() database.TransactionQueries {
	return database.TransactionQueries{
		Begin:    "BEGIN TRANSACTION",
		Commit:   "COMMIT TRANSACTION",
		Rollback: "ROLLBACK TRANSACTION",
	}
}

func (d *MssqlDatabase) GetConfig() database.Config {
	return d.config
}
