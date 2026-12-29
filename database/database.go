// This package has database database layer. Never deal with DDL construction.
package database

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

type Config struct {
	DbName        string
	User          string
	Password      string
	Host          string
	Port          int
	Socket        string
	SkipView      bool
	SkipExtension bool
	SkipPartition bool

	// Only MySQL
	MySQLEnableCleartextPlugin bool

	// Only MySQL and PostgreSQL
	SslMode string

	// Only MySQL
	SslCa string

	// Only PostgreSQL
	TargetSchema []string

	// Only MySQL and PostgreSQL
	DumpConcurrency int

	// Only PostgreSQL, especially for Aurora DSQL limitation
	DisableDdlTransaction bool

	// Only MSSQL
	TrustedConnection bool   // Use Windows authentication
	Instance          string // Instance name
	TrustServerCert   bool   // Trust server certificate
}

var ErrInvalidQuery = errors.New("the query is not valid in the current schema")

type GeneratorConfig struct {
	TargetTables            []string
	SkipTables              []string
	SkipViews               []string
	TargetSchema            []string
	Algorithm               string
	Lock                    string
	DumpConcurrency         int
	ManagedRoles            []string // Roles whose privileges are managed by sqldef (empty means no privileges are managed)
	EnableDrop              bool     // Whether to enable DROP/REVOKE operations
	CreateIndexConcurrently bool     // Whether to add CONCURRENTLY to CREATE INDEX statements
	ClusteredPrimaryKey     bool     // Whether primary keys are clustered and implicitly include every other column (Aurora DSQL)
	DisableDdlTransaction   bool     // Do not use a transaction for DDL statements
	BulkAlter               bool     // Bundle multiple ALTER TABLE actions on the same table into a single statement (MySQL only)
	LegacyIgnoreQuotes      bool     // true = ignore quotes (legacy), false = preserve quotes
	SkipExtension           bool

	ManageExtensions *[]ManageObjectRule
	ManagePrivileges *[]ManageObjectRule // manage.privilege rules: which grantees' privileges are managed and whether REVOKE is allowed
	ManageFunctions  *[]ManageObjectRule // manage.function rules: which functions are managed and whether DROP is allowed
	ManageSequences  *[]ManageObjectRule // manage.sequence rules: which sequences are managed
	ManageOwner      *ManageOwnerConfig  // manage.owner: whose ownership is managed; nil when omitted

	// MySQL-specific: value of lower_case_table_names server variable.
	// 0 = case-sensitive (Linux default), 1 or 2 = case-insensitive (Windows/macOS).
	// Default is 0 (case-sensitive) for offline mode compatibility.
	MysqlLowerCaseTableNames int

	// PostgreSQL-specific: the default operator class of every access method, keyed by
	// "<access method>.<operator class>" in lower case, e.g. "btree.text_ops".
	// The database omits the default operator class from the DDL it exports, so one written
	// explicitly in the desired DDL has to compare equal to an omitted one.
	// Nil in offline mode, where an explicit operator class is compared as-is.
	// Every copy of the config shares one map that ExportDDLs() refills, so read it only after
	// exporting: the schema being applied may install an extension that registers operator classes.
	PostgresDefaultOperatorClasses map[string]bool

	// PostgreSQL-specific: whether date_part and EXTRACT return the same type and can be
	// compared as equivalent expressions. This is true before PostgreSQL 14.
	// Derived from server_version_num, so PostgreSQL-compatible servers are judged by
	// PostgreSQL's version numbering and semantics.
	// False in offline mode and when the server version cannot be determined.
	PostgresDatePartIsExtractAlias bool

	// PostgreSQL-specific: whether the materialized view in the database has the definition that
	// PostgreSQL would store for the query in the current schema with the changes.
	// The error is ErrInvalidQuery if that schema has no objects that the query reads.
	// Nil in offline mode.
	PostgresIsSameMaterializedView func(view QualifiedName, query string, changes SchemaChanges) (same bool, stored StoredQuery, err error)

	// PostgreSQL-specific: returns the objects that depend on a view, or an error if the view cannot be
	// dropped and created for another reason.
	// Nil in offline mode.
	PostgresViewDependents func(view QualifiedName) ([]ViewDependent, error)

	// PostgreSQL-specific: whether a materialized view exists without data.
	// Nil in offline mode.
	PostgresIsUnpopulated func(view QualifiedName) bool

	// PostgreSQL-specific: returns what a view has besides its definition.
	// Nil in offline mode.
	PostgresViewAttributes func(view QualifiedName) (ViewAttributes, error)

	// PostgreSQL-specific: is told which views this run drops and creates again to change a
	// materialized view.
	PostgresOnRecreatedView func(view QualifiedName)

	// PostgreSQL-specific: why to leave the existing materialized views as they are. Empty to change them.
	PostgresKeepMaterializedViews string

	// PostgreSQL-specific: the views whose new definitions psqldef could not read, and so has to leave as they are.
	PostgresUnreadableViews []QualifiedName
}

// StoredQuery is what PostgreSQL makes of the query of a view
type StoredQuery struct {
	Definition string
	Columns    []string
}

// ViewDependent is an object that keeps PostgreSQL from dropping a view
type ViewDependent struct {
	View        QualifiedName // Empty unless it is a view
	Description string
}

type ViewAttributes struct {
	Owner      string
	Options    map[string]string
	Tablespace string // Empty for the default one
	Grants     []ViewGrant
	// OwnerLacks are the privileges that the owner does not have
	OwnerLacks []string
	// TakesFromOwner is whether the role of the connection lacks privileges on what it creates
	TakesFromOwner bool
	// DefaultGrantees are the roles that get privileges on every new view
	DefaultGrantees []string
	Indexes         []string // The statements that create the indexes
	Parts           []ViewPart
}

// ViewPart is a comment, an extended statistics object, a rule or a comment on one of these, a column default or a column privilege
type ViewPart struct {
	Statement string
	IsComment bool
	Columns   []string // The columns of the view that it needs
	Grantee   string   // The role that it grants a privilege to, if any
	Index     string   // The index of the view that it needs, if any
	Option    string   // The storage option of the index that it sets, if any, or tablespace
	AnyKind   bool     // Whether both a view and a materialized view can have it
}

// IsAssignment reports whether the statement is only what WITH (...) has for the option
func (p ViewPart) IsAssignment() bool { return p.Option != "" && p.Option != "tablespace" }

type ViewGrant struct {
	Grantee         string
	Privileges      []string
	WithGrantOption bool
}

// SchemaChanges are the changes of a run that decide what the query of a view stands for
type SchemaChanges struct {
	// Tables are the changed tables that the view reads
	Tables []TableChange
	// OldTypeNames and OldEnumValues are the current names of the renamed ones, several if types of
	// several schemas or values of several enums get the same name
	OldTypeNames  map[string][]string
	OldEnumValues map[string][]string
}

type TableChange struct {
	Table          QualifiedName // The current name
	NewName        string        // Empty unless renamed
	RenamedColumns map[string]string
	AddedColumns   []string
	DroppedColumns []string
}

type ManageObjectRule struct {
	Target string `yaml:"target"`
	Drop   bool   `yaml:"drop"`
}

// ManageOwnerConfig is manage.owner: `true` sets All, a list of role names sets Roles, and
// `false` sets neither.
type ManageOwnerConfig struct {
	All   bool
	Roles []string
}

// ownerConfig resolves manage.owner. Until v4, an omitted manage.owner manages every owner
// whenever privileges are managed, as ownership management was tied to privilege management.
func (c GeneratorConfig) ownerConfig() ManageOwnerConfig {
	if c.ManageOwner != nil {
		return *c.ManageOwner
	}
	return ManageOwnerConfig{All: c.ManagesPrivileges()}
}

// ManagesPrivileges reports whether manage.privilege or the deprecated managed_roles is set.
func (c GeneratorConfig) ManagesPrivileges() bool {
	return c.ManagePrivileges != nil || len(c.ManagedRoles) > 0
}

// ManagesOwners reports whether the ownership of any role is managed.
func (c GeneratorConfig) ManagesOwners() bool {
	owner := c.ownerConfig()
	return owner.All || len(owner.Roles) > 0
}

// IsManagedOwner reports whether the ownership held by, or given to, role is managed.
func (c GeneratorConfig) IsManagedOwner(role string) bool {
	owner := c.ownerConfig()
	return owner.All || slices.Contains(owner.Roles, role)
}

// ManagesOwnersImplicitly reports whether owners are managed only because privileges are,
// which changes in v4.
func (c GeneratorConfig) ManagesOwnersImplicitly() bool {
	return c.ManageOwner == nil && c.ManagesOwners()
}

// ParseManageOwner converts a decoded manage.owner value: true, false, or a non-empty list of
// role names, which match exactly as written, like managed_roles. An empty value is rejected
// because an empty section means "everything" for the other manage: keys.
func ParseManageOwner(value any) (*ManageOwnerConfig, error) {
	switch v := value.(type) {
	case bool:
		return &ManageOwnerConfig{All: v}, nil
	case []any:
		if len(v) == 0 {
			break
		}
		roles := make([]string, 0, len(v))
		for _, role := range v {
			name, ok := role.(string)
			if !ok || name == "" {
				return nil, fmt.Errorf("manage.owner: invalid role name %v", role)
			}
			roles = append(roles, name)
		}
		return &ManageOwnerConfig{Roles: roles}, nil
	}
	return nil, fmt.Errorf("manage.owner must be true, false, or a non-empty list of role names")
}

type TransactionQueries struct {
	Begin    string
	Commit   string
	Rollback string
}

// Ident is an alias for parser.Ident.
// Represents an identifier with quote information for quote-aware identifier handling.
type Ident = parser.Ident

// NewIdent is an alias for parser.NewIdent.
var NewIdent = parser.NewIdent

// NewIdentWithQuoteDetected creates an Ident with the Quoted flag inferred from content:
//   - If the name contains uppercase letters, it must have been quoted
//     (PostgreSQL folds unquoted identifiers to lowercase)
//   - If the name contains special characters (dots, spaces, etc.), it requires quoting
//   - If the name is all lowercase without special chars, it's treated as unquoted.
//     This is correct because in PostgreSQL, "users" (quoted lowercase) and users
//     (unquoted) are semantically equivalent and can be referenced interchangeably.
//
// Note: This does NOT check for reserved keywords. Keywords are handled separately
// at DDL output time because:
//   - The Quoted flag represents whether quoting is needed to preserve the identifier's form
//   - Keyword escaping is a SQL syntax requirement, not an identifier property
//
// Use this for identifiers from the database or auto-generated constraint names.
func NewIdentWithQuoteDetected(name string) Ident {
	return Ident{Name: name, Quoted: hasNonStandardChars(name)}
}

// NeedsQuoting returns true if an identifier needs to be quoted in SQL output.
// This is the complete check for DDL generation, combining:
//   - Non-standard characters (uppercase, special chars, invalid start)
//   - Reserved keywords
//
// Use this when generating SQL output to determine if quoting is required.
func NeedsQuoting(name string) bool {
	return hasNonStandardChars(name) || parser.IsKeyword(name)
}

// hasNonStandardChars returns true if an identifier contains characters
// that require quoting to preserve the identifier's form. This checks:
//   - Uppercase letters (PostgreSQL folds unquoted to lowercase)
//   - Special characters that aren't allowed in unquoted identifiers
//   - Invalid first character (must be letter or underscore)
//
// This does NOT check for reserved keywords - use NeedsQuoting for that.
func hasNonStandardChars(name string) bool {
	if name == "" {
		return false
	}
	// Check if it has uppercase letters
	if strings.ToLower(name) != name {
		return true
	}
	for i, r := range name {
		if i == 0 {
			// First character: must be letter or underscore
			if !((r >= 'a' && r <= 'z') || r == '_') {
				return true
			}
		} else {
			// Remaining characters: letters, digits, underscores, or $ are allowed
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '$') {
				return true
			}
		}
	}
	return false
}

// NewNormalizedIdent normalizes an Ident for comparison:
//   - Quoted identifiers: preserve case, set Quoted based on whether name has uppercase
//   - Unquoted identifiers: normalize to lowercase, set Quoted=false
func NewNormalizedIdent(ident Ident) Ident {
	if ident.Quoted {
		return NewIdentWithQuoteDetected(ident.Name)
	}
	return Ident{Name: strings.ToLower(ident.Name), Quoted: false}
}

// QualifiedName represents a schema-qualified table name with quote information.
type QualifiedName struct {
	Schema Ident // empty if not specified (will use default schema)
	Name   Ident
}

// IsEmpty returns true if the qualified name has no name set.
func (q QualifiedName) IsEmpty() bool {
	return q.Name.IsEmpty()
}

// RawString returns the raw qualified name as "schema.name" or just "name" if no schema.
// This is NOT escaped for SQL output and NOT normalized for comparison.
// Use this for logging, debugging, or map keys.
func (q QualifiedName) RawString() string {
	if q.Schema.IsEmpty() {
		return q.Name.Name
	}
	return q.Schema.Name + "." + q.Name.Name
}

// Abstraction layer for multiple kinds of databases
type Database interface {
	ExportDDLs() (string, error)
	DB() *sql.DB
	Close() error
	GetDefaultSchema() string
	SetGeneratorConfig(config GeneratorConfig)
	GetGeneratorConfig() GeneratorConfig
	GetTransactionQueries() TransactionQueries
	GetConfig() Config

	// SetupSession configures the connection that applies the DDLs, before the first of them.
	// It changes session state, so it must not be run on a connection the pool may hand to
	// someone else.
	SetupSession(ctx context.Context, conn *sql.Conn) error
}

// DDLBatcher is a Database that can run several statements in one round trip.
type DDLBatcher interface {
	// ExecDDLs runs ddls in order in transaction until one fails. It returns how many succeeded,
	// and the error of the one that failed as running it on its own would give it, or
	// ErrDDLsNotRun when the server ran none of them and they have to run one at a time.
	ExecDDLs(transaction *sql.Tx, ddls []string) (int, error)
}

var ErrDDLsNotRun = errors.New("the server ran none of the statements")

func isDryRun(d Database) bool {
	_, isDryRun := d.(*DryRunDatabase)
	return isDryRun
}

// IsCommentedOut reports whether a DDL consists only of "--" comment lines
// (e.g. a statement commented out as "-- Skipped: ..."), and therefore must
// not be executed. A multi-line statement counts only if every non-empty line
// is a comment, so partially commented text is still executed (and fails)
// rather than being silently ignored.
func IsCommentedOut(s string) bool {
	if !strings.HasPrefix(s, "-- ") {
		return false
	}
	for line := range strings.SplitSeq(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
			return false
		}
	}
	return true
}

func RunDDLs(d Database, ddls []string, beforeApply string, ddlSuffix string, logger Logger) error {
	return RunCheckedDDLs(d, ddls, beforeApply, ddlSuffix, logger, nil)
}

// RunCheckedDDLs is RunDDLs with a check before every commit, which rolls the transaction back if it fails
func RunCheckedDDLs(d Database, ddls []string, beforeApply string, ddlSuffix string, logger Logger, check func(*sql.Tx) error) (err error) {
	if isDryRun(d) {
		logger.Println("-- dry run --")
	} else {
		logger.Println("-- Apply --")
	}

	// Every statement runs on one connection: a session setting made by SetupSession or
	// by beforeApply has to still be in effect when a later statement runs, and the pool would
	// otherwise hand out a connection that never saw it.
	conn, err := d.DB().Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()

	runner := ddlRunner{conn: conn, txQueries: d.GetTransactionQueries(), ddlSuffix: ddlSuffix, logger: logger}
	if !isDryRun(d) {
		runner.check = check
	}
	defer func() {
		if err != nil && runner.committed {
			err = PartlyAppliedError{err, !runner.failedOutside}
		}
	}()

	if err := d.SetupSession(context.Background(), conn); err != nil {
		return err
	}

	runBeforeApply := func() error {
		if len(beforeApply) == 0 {
			return nil
		}
		if err := runner.begin(); err != nil {
			return err
		}
		logger.Println(beforeApply)
		if _, err := runner.transaction.Exec(beforeApply); err != nil {
			runner.rollback()
			return err
		}
		if parser.EndsTransaction(beforeApply, parser.ParserModePostgres) {
			runner.committed = true
		}
		return nil
	}
	if err := runBeforeApply(); err != nil {
		return err
	}

	// A statement is executed in the order it was generated: a later statement may depend on
	// an earlier one (a COMMENT ON INDEX, or a foreign key over a unique index). Statements
	// that cannot run inside a transaction, such as CREATE INDEX CONCURRENTLY, therefore end
	// the transaction that precedes them rather than being deferred to the end.
	inTransaction := !d.GetConfig().DisableDdlTransaction
	batcher, _ := d.(DDLBatcher)
	// The statements before this index run one at a time, as the server ran none of them in a batch
	sequentialUntil := 0
	transactionStart := 0
	commitsEnumValues := false
	// PostgreSQL lets no statement use a value of an enum in the transaction that adds it, so the open
	// transaction, which is rolled back, runs again with a commit after such additions
	retry := func(err error) bool {
		var state interface{ SQLState() string }
		if commitsEnumValues || transactionStart == 0 && runner.committed || !errors.As(err, &state) || state.SQLState() != "55P04" || !slices.ContainsFunc(ddls[transactionStart:], enumValueAddition.MatchString) {
			return false
		}
		commitsEnumValues = true
		return true
	}
	// restart returns the index of the statement before the next one
	restart := func() (int, error) {
		sequentialUntil = 0
		if transactionStart > 0 {
			return transactionStart - 1, nil
		}
		return -1, runBeforeApply()
	}
	for i := 0; i < len(ddls); i++ {
		ddl := ddls[i]
		if commitsEnumValues && i > 0 && enumValueAddition.MatchString(ddls[i-1]) && !enumValueAddition.MatchString(ddl) {
			if err := runner.commit(); err != nil {
				return err
			}
		}
		if runner.transaction == nil {
			transactionStart = i
		}
		// A statement the generator commented out is only printed, so it must not decide
		// whether the transaction around it stays open.
		if IsCommentedOut(ddl) {
			logger.Printf("%s;\n", ddl)
			continue
		}

		if inTransaction && TransactionSupported(ddl) {
			if err := runner.begin(); err != nil {
				return err
			}
			if batcher != nil && i >= sequentialUntil {
				end := i + 1
				for end < len(ddls) && !(commitsEnumValues && enumValueAddition.MatchString(ddls[end-1])) && (IsCommentedOut(ddls[end]) || TransactionSupported(ddls[end])) {
					end++
				}
				err := runner.execBatch(batcher, ddls[i:end])
				if !errors.Is(err, ErrDDLsNotRun) {
					if retry(err) {
						if i, err = restart(); err != nil {
							return err
						}
						continue
					}
					if err != nil {
						return err
					}
					i = end - 1
					continue
				}
				sequentialUntil = end
			}
		} else if err := runner.commit(); err != nil {
			return err
		}

		if err := runner.exec(ddl); err != nil {
			if !retry(err) {
				return err
			}
			if i, err = restart(); err != nil {
				return err
			}
		}
	}

	return runner.commit()
}

// ddlRunner executes DDLs on one connection, keeping at most one open transaction.
type ddlRunner struct {
	conn          *sql.Conn
	txQueries     TransactionQueries
	ddlSuffix     string
	logger        Logger
	transaction   *sql.Tx
	committed     bool
	failedOutside bool // Whether a statement failed outside a transaction
	check         func(*sql.Tx) error
}

// PartlyAppliedError is the error of a run that has committed some of its statements
type PartlyAppliedError struct {
	error
	// RolledBack is whether the statement that failed left nothing behind, unlike CREATE INDEX CONCURRENTLY
	RolledBack bool
}

func (e PartlyAppliedError) Unwrap() error { return e.error }

func (r *ddlRunner) begin() error {
	if r.transaction != nil {
		return nil
	}
	transaction, err := r.conn.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	r.transaction = transaction
	r.logger.Printf("%s;\n", r.txQueries.Begin)
	return nil
}

func (r *ddlRunner) commit() error {
	if r.transaction == nil {
		return nil
	}
	if r.check != nil {
		if err := r.check(r.transaction); err != nil {
			r.rollback()
			return err
		}
	}
	transaction := r.transaction
	r.transaction = nil
	if err := transaction.Commit(); err != nil {
		return err
	}
	r.committed = true
	r.logger.Printf("%s;\n", r.txQueries.Commit)
	return nil
}

func (r *ddlRunner) rollback() {
	if r.transaction == nil {
		return
	}
	_ = r.transaction.Rollback()
	r.transaction = nil
	r.logger.Printf("%s;\n", r.txQueries.Rollback)
}

// execBatch runs the statements in the open transaction in one round trip. It prints what exec
// would have printed for them, but only after they have run: up to the one that failed, if any.
func (r *ddlRunner) execBatch(batcher DDLBatcher, ddls []string) error {
	var statements []string
	for _, ddl := range ddls {
		if !IsCommentedOut(ddl) {
			statements = append(statements, ddl)
		}
	}
	succeeded, err := batcher.ExecDDLs(r.transaction, statements)
	if errors.Is(err, ErrDDLsNotRun) {
		return err
	}

	printed := 0
	for _, ddl := range ddls {
		if err != nil && printed > succeeded {
			break
		}
		r.logger.Printf("%s;\n", ddl)
		if !IsCommentedOut(ddl) {
			r.logger.Print(r.ddlSuffix)
			printed++
		}
	}
	if err != nil {
		r.rollback()
		return err
	}
	return nil
}

func (r *ddlRunner) exec(ddl string) error {
	r.logger.Printf("%s;\n", ddl)
	r.logger.Print(r.ddlSuffix)
	var err error
	if r.transaction != nil {
		_, err = r.transaction.Exec(ddl)
	} else {
		_, err = r.conn.ExecContext(context.Background(), ddl)
		// One that fails may leave something behind, such as an invalid index
		r.committed = true
		r.failedOutside = err != nil
	}
	if err != nil {
		r.rollback()
		return err
	}
	return nil
}

// nonTransactionalDDL matches the statements PostgreSQL and Aurora DSQL refuse to run inside a
// transaction. The keyword is matched where the syntax puts it: looking for it anywhere in the
// statement would also find it in an identifier, a string literal or a comment.
var nonTransactionalDDL = regexp.MustCompile(`(?i)^\s*(?:CREATE(?:\s+UNIQUE)?\s+INDEX|DROP\s+INDEX)\s+(?:CONCURRENTLY|ASYNC)\b`)

var enumValueAddition = regexp.MustCompile(`(?s)^ALTER TYPE .+ ADD VALUE '(.*)'$`)

func TransactionSupported(ddl string) bool {
	return !nonTransactionalDDL.MatchString(ddl)
}

func MergeGeneratorConfigs(configs []GeneratorConfig) GeneratorConfig {
	var result GeneratorConfig
	for _, config := range configs {
		result = MergeGeneratorConfig(result, config)
	}
	return result
}

func ParseGeneratorConfigString(yamlString string, defaults GeneratorConfig) GeneratorConfig {
	if yamlString == "" {
		return defaults
	}
	return parseGeneratorConfigFromBytes([]byte(yamlString), defaults)
}

func ParseGeneratorConfig(configFile string, defaults GeneratorConfig) GeneratorConfig {
	if configFile == "" {
		return defaults
	}

	buf, err := os.ReadFile(configFile)
	if err != nil {
		log.Fatal(err)
	}
	return parseGeneratorConfigFromBytes(buf, defaults)
}

// MergeGeneratorConfig merges two configs, with the second one taking precedence
func MergeGeneratorConfig(base, override GeneratorConfig) GeneratorConfig {
	result := base

	// Override fields if they are set in the override config
	if override.TargetTables != nil {
		result.TargetTables = override.TargetTables
	}
	if override.SkipTables != nil {
		result.SkipTables = override.SkipTables
	}
	if override.SkipViews != nil {
		result.SkipViews = override.SkipViews
	}
	if override.TargetSchema != nil {
		result.TargetSchema = override.TargetSchema
	}
	if override.Algorithm != "" {
		result.Algorithm = override.Algorithm
	}
	if override.Lock != "" {
		result.Lock = override.Lock
	}
	if override.DumpConcurrency != 0 {
		result.DumpConcurrency = override.DumpConcurrency
	}
	if override.ManagedRoles != nil {
		result.ManagedRoles = override.ManagedRoles
	}
	if override.ManageExtensions != nil {
		result.ManageExtensions = override.ManageExtensions
	}
	if override.ManageFunctions != nil {
		result.ManageFunctions = override.ManageFunctions
	}
	if override.ManageSequences != nil {
		result.ManageSequences = override.ManageSequences
	}
	if override.ManagePrivileges != nil {
		result.ManagePrivileges = override.ManagePrivileges
	}
	if override.ManageOwner != nil {
		result.ManageOwner = override.ManageOwner
	}
	if override.EnableDrop {
		result.EnableDrop = override.EnableDrop
	}
	if override.CreateIndexConcurrently {
		result.CreateIndexConcurrently = override.CreateIndexConcurrently
	}
	if override.ClusteredPrimaryKey {
		result.ClusteredPrimaryKey = override.ClusteredPrimaryKey
	}
	if override.DisableDdlTransaction {
		result.DisableDdlTransaction = override.DisableDdlTransaction
	}
	if override.BulkAlter {
		result.BulkAlter = override.BulkAlter
	}
	// LegacyIgnoreQuotes: override always takes precedence (set by first config with database-specific default)
	result.LegacyIgnoreQuotes = override.LegacyIgnoreQuotes

	return result
}

func parseGeneratorConfigFromBytes(buf []byte, defaults GeneratorConfig) GeneratorConfig {
	var config struct {
		TargetTables            string                     `yaml:"target_tables"`
		SkipTables              string                     `yaml:"skip_tables"`
		SkipViews               string                     `yaml:"skip_views"`
		TargetSchema            string                     `yaml:"target_schema"`
		Algorithm               string                     `yaml:"algorithm"`
		Lock                    string                     `yaml:"lock"`
		DumpConcurrency         int                        `yaml:"dump_concurrency"`
		ManagedRoles            []string                   `yaml:"managed_roles"`
		EnableDrop              bool                       `yaml:"enable_drop"`
		CreateIndexConcurrently bool                       `yaml:"create_index_concurrently"`
		ClusteredPrimaryKey     bool                       `yaml:"clustered_primary_key"`
		DisableDdlTransaction   bool                       `yaml:"disable_ddl_transaction"`
		BulkAlter               bool                       `yaml:"bulk_alter"`
		LegacyIgnoreQuotes      *bool                      `yaml:"legacy_ignore_quotes"`
		Manage                  map[string]yaml.RawMessage `yaml:"manage"`
	}

	dec := yaml.NewDecoder(bytes.NewReader(buf), yaml.DisallowUnknownField())
	err := dec.Decode(&config)
	if err != nil {
		log.Fatal(err)
	}

	manageExtensions := parseManageRules(config.Manage, "extension")
	manageFunctions := parseManageRules(config.Manage, "function")
	managePrivileges := parseManageRules(config.Manage, "privilege")
	manageSequences := parseManageRules(config.Manage, "sequence")

	var manageOwner *ManageOwnerConfig
	if raw, ok := config.Manage["owner"]; ok {
		var value any
		if err := yaml.Unmarshal(raw, &value); err != nil {
			log.Fatal(err)
		}
		if manageOwner, err = ParseManageOwner(value); err != nil {
			log.Fatal(err)
		}
	}

	var targetTables []string
	if config.TargetTables != "" {
		targetTables = strings.Split(strings.Trim(config.TargetTables, "\n"), "\n")
	}

	var skipTables []string
	if config.SkipTables != "" {
		skipTables = strings.Split(strings.Trim(config.SkipTables, "\n"), "\n")
	}

	var skipViews []string
	if config.SkipViews != "" {
		skipViews = strings.Split(strings.Trim(config.SkipViews, "\n"), "\n")
	}

	var targetSchema []string
	if config.TargetSchema != "" {
		targetSchema = strings.Split(strings.Trim(config.TargetSchema, "\n"), "\n")
	}

	var algorithm string
	if config.Algorithm != "" {
		algorithm = strings.Trim(config.Algorithm, "\n")
	}

	var lock string
	if config.Lock != "" {
		lock = strings.Trim(config.Lock, "\n")
	}

	// Use the provided default, override if explicitly set in config
	legacyIgnoreQuotes := defaults.LegacyIgnoreQuotes
	if config.LegacyIgnoreQuotes != nil {
		legacyIgnoreQuotes = *config.LegacyIgnoreQuotes
	}

	return GeneratorConfig{
		TargetTables:            targetTables,
		SkipTables:              skipTables,
		SkipViews:               skipViews,
		TargetSchema:            targetSchema,
		Algorithm:               algorithm,
		Lock:                    lock,
		DumpConcurrency:         config.DumpConcurrency,
		ManagedRoles:            config.ManagedRoles,
		EnableDrop:              config.EnableDrop,
		CreateIndexConcurrently: config.CreateIndexConcurrently,
		ClusteredPrimaryKey:     config.ClusteredPrimaryKey,
		DisableDdlTransaction:   config.DisableDdlTransaction,
		BulkAlter:               config.BulkAlter,
		LegacyIgnoreQuotes:      legacyIgnoreQuotes,
		ManageExtensions:        manageExtensions,
		ManageFunctions:         manageFunctions,
		ManageSequences:         manageSequences,
		ManagePrivileges:        managePrivileges,
		ManageOwner:             manageOwner,
	}
}

// manageKnownKeys are the object-type keys defined by the manage: RFC (object-management.md).
// Keys missing from manageImplementedKeys are recognized but not implemented yet and get a
// warning. Any other key is a typo, not a forward-compatibility case, and is a hard error.
var manageKnownKeys = map[string]bool{
	"schema": true, "table": true, "view": true, "materialized_view": true,
	"index": true, "function": true, "procedure": true, "trigger": true,
	"sequence": true, "type": true, "domain": true, "policy": true,
	"extension": true, "privilege": true, "owner": true,
}

// CompileManageTarget compiles a manage: rule's target pattern into the anchored regexp
// used to match object names, wrapped in a non-capturing group so alternation (a|b) anchors
// correctly on both ends.
func CompileManageTarget(target string) (*regexp.Regexp, error) {
	return regexp.Compile("^(?:" + target + ")$")
}

// manageImplementedKeys are the manage: keys with a working implementation; the other
// recognized keys are parsed permissively and ignored with a warning.
var manageImplementedKeys = map[string]bool{
	"extension": true,
	"function":  true,
	"owner":     true,
	"privilege": true,
	"sequence":  true,
}

func parseManageRules(manage map[string]yaml.RawMessage, want string) *[]ManageObjectRule {
	if manage == nil {
		return nil
	}

	var result *[]ManageObjectRule
	for key, raw := range util.CanonicalMapIter(manage) {
		if key != want {
			if !manageKnownKeys[key] {
				log.Fatalf("manage.%s is not a recognized manage: key (typo?)", key)
			}
			if !manageImplementedKeys[key] && want == "extension" { // warn once, not per implemented key
				slog.Warn("manage key is not yet supported and will be ignored; only manage.extension, manage.function, manage.owner, manage.privilege and manage.sequence are currently implemented", "key", key)
			}
			continue
		}

		rules := []ManageObjectRule{}
		if len(bytes.TrimSpace(raw)) > 0 {
			dec := yaml.NewDecoder(bytes.NewReader(raw), yaml.DisallowUnknownField())
			if err := dec.Decode(&rules); err != nil {
				log.Fatal(err)
			}
		}
		for _, rule := range rules {
			if want == "sequence" && rule.Drop {
				log.Fatal("manage.sequence does not support drop: psqldef never drops a sequence")
			}
			if rule.Target == "" {
				continue
			}
			if _, err := CompileManageTarget(rule.Target); err != nil {
				log.Fatalf("manage.%s: invalid target regexp %q: %s", want, rule.Target, err)
			}
		}
		result = &rules
	}
	return result
}

// MatchManageObjectRule returns the first rule whose target matches name (first match
// wins). An empty rules list matches everything with drop disabled; an empty target
// matches everything. The second return reports whether any rule matched.
func MatchManageObjectRule(rules []ManageObjectRule, name string) (ManageObjectRule, bool) {
	if len(rules) == 0 {
		return ManageObjectRule{Drop: false}, true
	}
	for _, rule := range rules {
		if rule.Target == "" {
			return rule, true
		}
		re, err := CompileManageTarget(rule.Target)
		if err == nil && re.MatchString(name) {
			return rule, true
		}
	}
	return ManageObjectRule{}, false
}
