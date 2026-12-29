package schema

import (
	"strings"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
)

type (
	Ident         = database.Ident
	QualifiedName = database.QualifiedName
	Privilege     = parser.Privilege
)

var (
	NewIdentWithQuoteDetected = database.NewIdentWithQuoteDetected
	NewNormalizedIdent        = database.NewNormalizedIdent
)

// identsEqual compares two Idents with quote-awareness based on database mode.
// This is for general identifiers (columns, indexes, constraints) - NOT table names.
//
// For MySQL: Column/index/constraint names are always case-insensitive.
// For PostgreSQL in quote-aware mode: unquoted identifiers are normalized to lowercase.
// For other databases: always uses case-insensitive comparison.
func identsEqual(a, b Ident, mode GeneratorMode, legacyIgnoreQuotes bool) bool {
	if legacyIgnoreQuotes {
		return strings.EqualFold(a.Name, b.Name)
	}

	switch mode {
	case GeneratorModePostgres:
		// Quote-aware comparison: normalize unquoted identifiers to lowercase
		aName := a.Name
		bName := b.Name
		if !a.Quoted {
			aName = strings.ToLower(aName)
		}
		if !b.Quoted {
			bName = strings.ToLower(bName)
		}
		return aName == bName
	default:
		// MySQL/MSSQL/SQLite3: always case-insensitive for non-table identifiers
		return strings.EqualFold(a.Name, b.Name)
	}
}

// tableIdentsEqual compares two table/schema name Idents with quote-awareness.
// This respects MySQL's lower_case_table_names setting which only affects table names.
//
// For MySQL: respects mysqlLowerCaseTableNames setting:
//   - 0 (Linux default): Case-sensitive comparison
//   - 1 or 2 (Windows/macOS): Case-insensitive comparison
//
// For PostgreSQL in quote-aware mode: unquoted identifiers are normalized to lowercase.
// For other databases: always uses case-insensitive comparison.
func tableIdentsEqual(a, b Ident, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) bool {
	if legacyIgnoreQuotes {
		return strings.EqualFold(a.Name, b.Name)
	}

	switch mode {
	case GeneratorModeMysql:
		if mysqlLowerCaseTableNames == 0 {
			// Case-sensitive: exact match required
			return a.Name == b.Name
		}
		// Case-insensitive (1 or 2)
		return strings.EqualFold(a.Name, b.Name)
	case GeneratorModePostgres:
		// Quote-aware comparison: normalize unquoted identifiers to lowercase
		aName := a.Name
		bName := b.Name
		if !a.Quoted {
			aName = strings.ToLower(aName)
		}
		if !b.Quoted {
			bName = strings.ToLower(bName)
		}
		return aName == bName
	default:
		// MSSQL/SQLite3: always case-insensitive
		return strings.EqualFold(a.Name, b.Name)
	}
}

// qualifiedNamesEqual compares two QualifiedNames (table names) with quote-awareness.
// Uses tableIdentsEqual since this is specifically for table name comparison.
func qualifiedNamesEqual(a, b QualifiedName, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) bool {
	aSchema := a.Schema
	bSchema := b.Schema
	if aSchema.IsEmpty() && defaultSchema != "" {
		aSchema = Ident{Name: defaultSchema, Quoted: false}
	}
	if bSchema.IsEmpty() && defaultSchema != "" {
		bSchema = Ident{Name: defaultSchema, Quoted: false}
	}
	if !tableIdentsEqual(aSchema, bSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) {
		return false
	}
	return tableIdentsEqual(a.Name, b.Name, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
}

type DDL interface {
	Statement() string
}

type CreateTable struct {
	statement string
	table     Table
}

type CreateIndex struct {
	statement string
	tableName QualifiedName
	index     Index
}

type AddIndex struct {
	statement  string
	tableName  QualifiedName
	constraint bool
	index      Index
}

type AddPrimaryKey struct {
	statement string
	tableName QualifiedName
	index     Index
}

type AddForeignKey struct {
	statement  string
	tableName  QualifiedName
	foreignKey ForeignKey
}

type AddExclusion struct {
	statement string
	tableName QualifiedName
	exclusion Exclusion
}

type AddPolicy struct {
	statement string
	tableName QualifiedName
	policy    Policy
}

// SetRowLevelSecurity represents PostgreSQL
// ALTER TABLE ... {ENABLE|DISABLE|FORCE|NO FORCE} ROW LEVEL SECURITY
type SetRowLevelSecurity struct {
	statement string
	tableName QualifiedName
	force     bool // true: FORCE/NO FORCE, false: ENABLE/DISABLE
	value     bool
}

// SetTableOwner represents PostgreSQL ALTER TABLE ... OWNER TO (tables and,
// via the same syntax, views/materialized views).
type SetTableOwner struct {
	sequence  bool // ALTER SEQUENCE ... OWNER TO, with the sequence in tableName
	ifExists  bool
	statement string
	tableName QualifiedName
	owner     string
}

// SetColumnStatistics represents PostgreSQL ALTER TABLE ... ALTER COLUMN ... SET STATISTICS
type SetColumnStatistics struct {
	statement string
	tableName QualifiedName
	column    Ident
	target    *int // nil: the system default
}

type GrantPrivilege struct {
	statement       string
	tableName       QualifiedName
	grantees        []string
	privileges      []Privilege
	withGrantOption bool
	objectType      string // "TABLE" or "SEQUENCE"
}

type RevokePrivilege struct {
	statement     string
	tableName     QualifiedName
	grantees      []string
	privileges    []Privilege
	cascadeOption bool   // CASCADE option for REVOKE
	objectType    string // "TABLE" or "SEQUENCE"
}

// CreatePartitionOf represents a PostgreSQL CREATE TABLE ... PARTITION OF statement
type CreatePartitionOf struct {
	statement   string
	tableName   QualifiedName
	parentTable QualifiedName
	boundSpec   PartitionBound
	owner       string // PostgreSQL owner role ("" = not tracked/declared)
}

// PartitionBound represents the partition bound specification
type PartitionBound struct {
	// For RANGE partitions: FROM (values) TO (values)
	From parser.Exprs
	To   parser.Exprs
	// For LIST partitions: IN (values)
	In parser.Exprs
	// For DEFAULT partition
	IsDefault bool
}

type Table struct {
	name          QualifiedName
	columns       map[string]*Column
	indexes       []Index
	checks        []CheckDefinition
	foreignKeys   []ForeignKey
	exclusions    []Exclusion
	policies      []Policy
	privileges    []TablePrivilege
	options       map[string]string
	renamedFrom   Ident             // Previous table name if renamed via @renamed annotation
	partition     *TablePartition   // Partition definition (MySQL/MariaDB)
	rlsEnabled    bool              // PostgreSQL ROW LEVEL SECURITY enabled
	rlsForced     bool              // PostgreSQL ROW LEVEL SECURITY forced
	owner         string            // PostgreSQL owner role ("" = not tracked/declared)
	storageParams map[string]string // PostgreSQL storage parameters, keyed and valued as in pg_class.reloptions
}

// TablePartition represents partition information for a table
type TablePartition struct {
	Type        string                // RANGE, RANGE COLUMNS, LIST, LIST COLUMNS, HASH, LINEAR HASH, KEY, LINEAR KEY
	Definitions []PartitionDefinition // Individual partition definitions
}

// PartitionDefinition represents a single partition
type PartitionDefinition struct {
	Name     Ident
	LessThan parser.Exprs // For RANGE: VALUES LESS THAN
	In       parser.Exprs // For LIST: VALUES IN
	Maxvalue bool         // For VALUES LESS THAN MAXVALUE
}

type Column struct {
	name      Ident
	position  int
	typeName  string
	typeIdent Ident // Type name with quote information (for custom types like domains)
	// typeModifier is a type modifier that is not a length, such as the PostGIS
	// geometry(Point,4326). length and scale cannot represent it.
	typeModifier               string
	unsigned                   bool
	notNull                    *bool
	autoIncrement              bool
	autoRandom                 bool
	autoRandomShardBits        int
	autoRandomRange            int
	array                      bool
	defaultDef                 *DefaultDefinition
	sridDef                    *SridDefinition
	length                     *Value
	scale                      *Value
	displayWidth               *Value
	check                      *CheckDefinition
	charset                    string
	collate                    string
	timezone                   bool // for Postgres `with time zone`
	keyOption                  ColumnKeyOption
	onUpdate                   *Value
	comment                    *Value
	enumValues                 []string
	references                 Ident
	referenceDeferrable        *bool // for Postgres: DEFERRABLE, NOT DEFERRABLE, or nil
	referenceInitiallyDeferred *bool // for Postgres: INITIALLY DEFERRED, INITIALLY IMMEDIATE, or nil
	identity                   *Identity
	sequence                   *Sequence
	generated                  *Generated
	renamedFrom                Ident // Previous column name if renamed via @renamed annotation
	statisticsTarget           *int  // for Postgres SET STATISTICS; nil is the system default
	// TODO: keyopt
	// XXX: zerofill?
}

const (
	// defaultStatisticsTarget is how SET STATISTICS spells the system default.
	defaultStatisticsTarget = -1
	// maxStatisticsTarget is the largest statistics target PostgreSQL keeps.
	maxStatisticsTarget = 10000
)

// statisticsTargetValue returns the statistics target of the column as SET STATISTICS takes it.
func (c *Column) statisticsTargetValue() int {
	if c.statisticsTarget == nil {
		return defaultStatisticsTarget
	}
	return *c.statisticsTarget
}

type Index struct {
	name              Ident
	indexType         string // Parsed only in "create table" but not parsed in "add index". Only used inside `generateDDLsForCreateTable`.
	columns           []IndexColumn
	primary           bool
	unique            bool
	vector            bool // for MariaDB vector indexes
	constraint        bool // for Postgres/MSSQL `ADD CONSTRAINT UNIQUE`
	async             bool // for Aurora DSQL
	concurrently      bool // for PostgreSQL
	nullsNotDistinct  bool // for PostgreSQL 15+ UNIQUE indexes and constraints
	constraintOptions *ConstraintOptions
	where             parser.Expr    // for Postgres `Partial Indexes`
	included          []Ident        // `INCLUDE` columns for Postgres/MSSQL; the key columns for an MSSQL columnstore index
	clustered         bool           // for MSSQL
	partition         IndexPartition // for MSSQL
	options           []IndexOption
	renamedFrom       Ident // Previous index name if renamed via @renamed annotation
}

// AccessMethod returns the index access method, e.g. "btree" or "gin". A DDL without a USING
// clause leaves indexType holding the kind of the index instead, which means the default method.
func (i Index) AccessMethod() string {
	indexType := strings.ToLower(i.indexType)
	switch indexType {
	case "", "index", "key", "primary key", "unique":
		return "btree"
	default:
		return indexType
	}
}

type IndexColumn struct {
	columnExpr    parser.Expr // never nil as it's always initialized in the parser
	length        *int
	direction     string
	nullsOrdering string // "first" or "last" for NULLS FIRST/LAST
	collation     string
	operatorClass string

	withoutOverlaps bool
}

// NullsOrdering returns the NULLS ordering, resolving the default one implied by the sort
// direction: PostgreSQL sorts nulls last when ascending and first when descending.
func (ic IndexColumn) NullsOrdering() string {
	if ic.nullsOrdering != "" {
		return strings.ToLower(ic.nullsOrdering)
	}
	if ic.direction == DescScr {
		return "first"
	}
	return "last"
}

// ColumnName returns the column name if this is a simple column reference.
// For functional indexes or expressions, it returns the string representation.
// FIXME: parser.String(ic.columnExpr) is not actually a correct column name.
func (ic IndexColumn) ColumnName() string {
	// Check if it's a simple column reference (ColName)
	if colName, ok := ic.columnExpr.(*parser.ColName); ok {
		return colName.Name.Name
	}
	// For expressions, return the full expression string
	return parser.String(ic.columnExpr)
}

// IndexColumn.direction
const (
	AscScr  = "asc"
	DescScr = "desc"
)

type IndexOption struct {
	optionName string
	value      *Value
}

type IndexPartition struct {
	partitionName string
	column        string
}

type ConstraintOptions struct {
	deferrable        bool
	initiallyDeferred bool
}

type ForeignKey struct {
	constraintName     Ident
	indexName          Ident
	indexColumns       []Ident
	referenceTableName QualifiedName
	referenceColumns   []Ident
	matchFull          bool
	hasMatch           bool // MATCH is written, SIMPLE or not
	inline             bool // REFERENCES of a column
	onDelete           string
	onUpdate           string
	notForReplication  bool
	constraintOptions  *ConstraintOptions
	period             bool
}

type Exclusion struct {
	constraintName Ident
	indexType      string
	where          parser.Expr
	exclusions     []ExclusionPair
	options        ConstraintOptions
	restored       restoredConstraint
}

type ExclusionPair struct {
	expression parser.Expr
	operator   string
}

type Policy struct {
	name          Ident
	referenceName string
	permissive    string
	scope         string
	roles         []string
	using         parser.Expr
	withCheck     parser.Expr
}

type TablePrivilege struct {
	tableName       string
	grantee         string
	privileges      []string
	withGrantOption bool
}

type View struct {
	statement    string
	viewType     string
	securityType string
	name         QualifiedName
	definition   parser.SelectStatement // never nil
	indexes      []Index
	columns      []string
	withData     bool   // true for "WITH DATA"
	withNoData   bool   // true for "WITH NO DATA"
	owner        string // PostgreSQL owner role ("" = not tracked/declared)
}

// TriggerEvent represents a single trigger event (INSERT, UPDATE, DELETE, TRUNCATE, or UPDATE OF columns)
type TriggerEvent struct {
	eventType string  // "INSERT", "UPDATE", "DELETE", "TRUNCATE"
	columns   []Ident // For UPDATE OF col1, col2 - nil for INSERT/DELETE/TRUNCATE/plain UPDATE
}

type Trigger struct {
	statement         string
	name              QualifiedName
	tableName         QualifiedName
	time              string
	event             []TriggerEvent
	oldTable          Ident       // REFERENCING OLD TABLE name; empty if not declared
	newTable          Ident       // REFERENCING NEW TABLE name; empty if not declared
	forEach           string      // "ROW", "STATEMENT", or "" when the FOR EACH clause is omitted
	when              parser.Expr // nil when there is no WHEN clause
	body              []string
	constraint        bool // true for PostgreSQL's CREATE CONSTRAINT TRIGGER
	constraintOptions *ConstraintOptions
}

// Event represents a MySQL scheduled event for schema comparison and DDL generation.
// Events are compared by schedule, completion, status, comment, and body.
// Definer is stored but excluded from comparison (MySQL normalizes it in SHOW CREATE EVENT).
type Event struct {
	statement    string
	name         QualifiedName
	definer      string
	schedule     string // e.g., "EVERY 1 DAY", "AT '2024-01-01'"
	onCompletion string // "PRESERVE", "NOT PRESERVE", or ""
	status       string // "ENABLE", "DISABLE", "DISABLE ON REPLICA", or ""
	comment      string
	body         []string
}

// Function represents a PostgreSQL CREATE FUNCTION statement
type Function struct {
	statement  string
	name       QualifiedName
	args       []FunctionArg
	returnType string
	body       string
	language   string
	orReplace  bool
	options    []string // Additional options like IMMUTABLE, SECURITY DEFINER, SET timezone = 'UTC', etc.
}

// FunctionArg is the schema-level representation of a function argument.
// Used by dependency analysis to detect Function -> Type/Domain edges.
type FunctionArg struct {
	mode string // "", "IN", "OUT", "INOUT", "VARIADIC" ("" means IN)
	name Ident
	typ  string
}

type Value struct {
	valueType ValueType
	raw       string

	// ValueType-specific (behaves like a union)
	strVal   string  // ValueTypeStr
	intVal   int     // ValueTypeInt
	floatVal float64 // ValueTypeFloat
	bitVal   bool    // ValueTypeBit, ValueTypeBool
}

type ValueType int

const (
	ValueTypeStr = ValueType(iota)
	ValueTypeInt
	ValueTypeFloat
	ValueTypeHexNum
	ValueTypeHex
	ValueTypeValArg
	ValueTypeBit
	ValueTypeBool
)

type ColumnKeyOption int

const (
	ColumnKeyNone = ColumnKeyOption(iota)
	ColumnKeyPrimary
	ColumnKeySpatialKey
	ColumnKeyUnique
	ColumnKeyUniqueKey
	ColumnKey
)

type Identity struct {
	behavior          string
	notForReplication bool
}

// CreateSequence is a sequence declared in its own right with CREATE SEQUENCE. The
// options of an identity column are a Sequence instead, which has no name of its own.
type CreateSequence struct {
	name      QualifiedName
	statement string
	// ifNotExists records whether the declaration said IF NOT EXISTS. It does not affect
	// the diff -- an existing sequence is found through name either way -- but it is part
	// of the statement that gets replayed when the sequence is missing.
	ifNotExists bool
	options     *Sequence
	owner       string
}

type Sequence struct {
	Name        string
	IfNotExists bool
	Type        string
	IncrementBy *int64
	MinValue    *int64
	NoMinValue  bool
	MaxValue    *int64
	NoMaxValue  bool
	StartWith   *int64
	Cache       *int64
	Cycle       bool
	NoCycle     bool
	OwnedBy     string
}

type DefaultDefinition struct {
	expression     parser.Expr // never nil
	constraintName Ident       // only for MSSQL
}

type SridDefinition struct {
	value *Value
}

type CheckDefinition struct {
	definition        parser.Expr // never nil
	constraintName    Ident
	notForReplication bool
	noInherit         bool
	restored          restoredConstraint
}

// restoredConstraint is a PostgreSQL constraint that goes with a column to create again and that the
// schema has as it is. It comes back as the database has it, since formatting it may change it.
type restoredConstraint struct {
	name       string
	definition string
}

// EnumValue represents a single enum value with optional rename information
type EnumValue struct {
	value       string
	renamedFrom Ident // Previous enum value if renamed via @renamed annotation
}

// TODO: include type information
type Type struct {
	name        QualifiedName
	statement   string
	enumValues  []EnumValue
	renamedFrom Ident // Previous type name if renamed via @renamed annotation
}

type Domain struct {
	name      QualifiedName
	statement string
	dataType  string
	baseType  string
	// baseTimezone and baseArray are the time zone and the array of the base type, which
	// baseType leaves out
	baseTimezone bool
	baseArray    bool
	defaultValue *DefaultDefinition
	notNull      bool
	collation    string
	constraints  []DomainConstraint
}

type DomainConstraint struct {
	name       string
	expression parser.Expr
}

type Generated struct {
	expr          string
	exprAST       parser.Expr // preserved for dependency analysis (function calls in the expression)
	source        string      // the expression as written, if known
	generatedType GeneratedType
}

type GeneratedType int

const (
	GeneratedTypeVirtual = GeneratedType(iota)
	GeneratedTypeStored
)

type Comment struct {
	statement string
	comment   parser.Comment
}

type Extension struct {
	statement string
	extension parser.Extension
}

type Schema struct {
	statement string
	schema    parser.Schema
}

func (c *CreateTable) Statement() string {
	return c.statement
}

func (c *CreateSequence) Statement() string {
	return c.statement
}

func (c *CreateIndex) Statement() string {
	return c.statement
}

func (a *AddIndex) Statement() string {
	return a.statement
}

func (a *AddPrimaryKey) Statement() string {
	return a.statement
}

func (a *AddForeignKey) Statement() string {
	return a.statement
}

func (a *AddExclusion) Statement() string {
	return a.statement
}

func (a *AddPolicy) Statement() string {
	return a.statement
}

func (s *SetTableOwner) Statement() string {
	return s.statement
}

func (s *SetRowLevelSecurity) Statement() string {
	return s.statement
}

func (s *SetColumnStatistics) Statement() string {
	return s.statement
}

func (g *GrantPrivilege) Statement() string {
	return g.statement
}

func (r *RevokePrivilege) Statement() string {
	return r.statement
}

func (c *CreatePartitionOf) Statement() string {
	return c.statement
}

func (v *View) Statement() string {
	return v.statement
}

func (t *Trigger) Statement() string {
	return t.statement
}

func (e *Event) Statement() string {
	return e.statement
}

func (f *Function) Statement() string {
	return f.statement
}

func (t *Type) Statement() string {
	return t.statement
}

func (d *Domain) Statement() string {
	return d.statement
}

func (t *Comment) Statement() string {
	return t.statement
}

func (t *Extension) Statement() string {
	return t.statement
}

func (t *Schema) Statement() string {
	return t.statement
}

func (t *Table) PrimaryKey() *Index {
	for _, index := range t.indexes {
		if index.primary {
			return &index
		}
	}

	primaryColumns := []IndexColumn{}
	for _, column := range t.columns {
		if column.keyOption == ColumnKeyPrimary {
			primaryColumns = append(primaryColumns, IndexColumn{
				columnExpr: &parser.ColName{Name: parser.NewIdent(column.name.Name, column.name.Quoted)},
			})
		}
	}

	if len(primaryColumns) == 0 {
		return nil
	}

	return &Index{
		name:      Ident{Name: "PRIMARY", Quoted: false},
		indexType: "primary key",
		columns:   primaryColumns,
		primary:   true,
		unique:    true,
		clustered: true,
	}
}

func (keyOption ColumnKeyOption) isUnique() bool {
	return keyOption == ColumnKeyUnique || keyOption == ColumnKeyUniqueKey
}
