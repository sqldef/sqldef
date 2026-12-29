package schema

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/util"
)

type GeneratorMode int

const (
	GeneratorModeMysql = GeneratorMode(iota)
	GeneratorModePostgres
	GeneratorModeSQLite3
	GeneratorModeMssql
)

// tidbTableOption defines a TiDB-specific table option that the generator
// should compare between current and desired schemas.
type tidbTableOption struct {
	key          string // option key as it appears in the options map (e.g. "SHARD_ROW_ID_BITS")
	defaultValue string // value to use when the option is removed from desired
}

// tidbTableOptions is the single source of truth for TiDB table options
// that the generator manages. When adding a new TiDB table option:
//  1. Add an entry here
//  2. If the option uses /*T![feature] ... */ comment syntax,
//     add the feature name to extractTiDBComment in parser/token.go
var tidbTableOptions = []tidbTableOption{
	{key: "SHARD_ROW_ID_BITS", defaultValue: "0"},
	{key: "PRE_SPLIT_REGIONS", defaultValue: "0"},
	{key: "AUTO_ID_CACHE", defaultValue: "0"},
}

type postgresCheckLocation struct {
	columnName Ident
	isColumn   bool
}

type postgresCheckEntry struct {
	check    *CheckDefinition
	location postgresCheckLocation
}

type postgresCheckMatchPlan struct {
	current          []postgresCheckEntry
	desired          []postgresCheckEntry
	currentToDesired []int
	desiredToCurrent []int
	generated        bool
	// dropped are the current ones that are dropped ahead of the changes to columns
	dropped map[int]bool
}

type postgresIndexMatchPlan struct {
	// columns resolves omitted index collations; nil for a materialized view.
	columns          map[string]*Column
	current          []Index
	desired          []Index
	currentToDesired []int
	desiredToCurrent []int
	claimed          []bool
}

// dialect renders SQL for one database. It holds only what rendering depends on, so a
// generated statement can carry it and be rendered after the generator has moved on.
type dialect struct {
	mode               GeneratorMode
	defaultSchema      string
	legacyIgnoreQuotes bool
	// comparing formats expressions for comparison instead of DDL
	comparing bool
	// noOpCast reports the casts of columns that a comparison leaves out
	noOpCast parser.NoOpCastFunc
}

func newDialect(mode GeneratorMode, config database.GeneratorConfig, defaultSchema string) dialect {
	return dialect{mode: mode, defaultSchema: defaultSchema, legacyIgnoreQuotes: config.LegacyIgnoreQuotes}
}

// This struct holds simulated schema states during GenerateIdempotentDDLs().
type Generator struct {
	dialect

	desiredTables []*Table
	currentTables []*Table
	// desiredSizedVarcharColumns are the desired columns of type character varying(n), for noOpCast
	desiredSizedVarcharColumns map[string][]*Column
	// typedExprs are the expressions of the tables with the casts that resolving their types
	// implies, which the comparisons take
	typedExprs           map[parser.Expr]typedForms[parser.Expr]
	typedViewDefinitions map[parser.SelectStatement]typedForms[parser.SelectStatement]
	// exprTypes are the resolved types of the output columns of the views
	exprTypes map[parser.Expr]exprType
	// viewColumnTypes are the output columns of the views whose names and types are all known
	viewColumnTypes map[parser.SelectStatement][]relationColumn

	desiredViews []*View
	currentViews []*View

	desiredTriggers []*Trigger
	currentTriggers []*Trigger

	// releasedDependents bring back what the schema does not have and PostgreSQL drops with a column to
	// recreate. The late ones need the indexes, the constraints, the triggers or the policies.
	releasedDependents     []statement
	releasedLateDependents []lateDependent
	// storedTables are the desired tables with their columns in the order of the database
	storedTables map[*Table]*Table
	// sameGenerationExpressions caches whether desired generated columns have their current expressions
	sameGenerationExpressions map[*Generated]bool
	// heldBackColumns are the current columns, by the desired ones, that keep their generation
	// expression, or the lack of one, as enable_drop holds the change back
	heldBackColumns map[*Column]*Column
	// keptColumns are the current columns that are not dropped, as a generated column that stays reads them
	keptColumns map[*Column]bool

	desiredEvents []*Event
	currentEvents []*Event

	desiredFunctions []*Function
	currentFunctions []*Function

	desiredTypes []*Type
	currentTypes []*Type

	desiredDomains []*Domain
	currentDomains []*Domain

	desiredSequences []*CreateSequence
	currentSequences []*CreateSequence
	sequenceUsers    []sequenceUser // in the current schema

	// foreignKeysToSkippedTables are the current foreign keys, by the table that has them, that the
	// filters leave out along with the table they reference, while the desired table may declare them
	foreignKeysToSkippedTables []*AddForeignKey
	// releasedForeignKeys are those of them that go with a column to be created again
	releasedForeignKeys map[*AddForeignKey]bool

	// renamedTables are the names of the tables that this run renames, before and after
	renamedTables [][2]QualifiedName

	desiredPartitionOfs []*CreatePartitionOf
	currentPartitionOfs []*CreatePartitionOf
	// partitionNames has the partitions of the tables whose generated columns change, as pgquery reads a
	// partition as a table of its own
	partitionNames map[string][]QualifiedName

	// Track FKs that have been handled during primary key changes
	handledForeignKeys map[string]bool

	// Track tables that have been dropped to skip COMMENT cleanup for them
	droppedTables map[string]bool

	// Qualified names of the tables dropped in this run. Privilege cleanup
	// compares them through the default-schema normalization, which a
	// droppedTables key lookup does not apply.
	droppedTableNames []QualifiedName

	// Track columns that have been dropped to skip COMMENT cleanup for them
	// Key is "schema.table.column"
	droppedColumns map[string]bool

	// Track indexes that have been dropped to skip COMMENT cleanup for them
	// Key is "schema.index_name"
	droppedIndexes map[string]bool

	// Track indexes whose recreation enable_drop held back, under both the name they still
	// have and the name they would have had. A COMMENT on either would describe an index
	// that was never recreated.
	// Key is "schema.index_name"
	heldBackIndexes map[string]bool

	// Map index names to their owning tables (for comment cleanup after table drops)
	// Key is "schema.index_name", value is the table's QualifiedName
	indexToTable map[string]QualifiedName

	postgresCheckPlans map[string]*postgresCheckMatchPlan
	postgresIndexPlans map[string]*postgresIndexMatchPlan

	// Privilege changes already emitted, so that a grantee listed in several
	// desired GRANTs on the same object gets each change once.
	// Key is "action|object type|object|grantee|privilege"
	emittedPrivileges map[string]bool

	desiredComments []*Comment
	currentComments []*Comment
	recreatedViews  map[string]recreatedView

	desiredExtensions []*Extension
	currentExtensions []*Extension

	desiredSchemas []*Schema
	currentSchemas []*Schema

	desiredPrivileges []*GrantPrivilege
	currentPrivileges []*GrantPrivilege

	algorithm string
	lock      string

	config database.GeneratorConfig
}

// Parse argument DDLs and call `generateDDLs()`
func GenerateIdempotentDDLs(mode GeneratorMode, sqlParser database.Parser, desiredSQL string, currentSQL string, config database.GeneratorConfig, defaultSchema string) ([]string, error) {
	// TODO: invalidate duplicated tables, columns
	desiredDDLs, err := ParseDDLs(mode, sqlParser, desiredSQL, defaultSchema)
	if err != nil {
		return nil, err
	}
	desiredDDLs = FilterObjects(desiredDDLs, config, mode, defaultSchema)
	desiredDDLs = FilterSchemas(desiredDDLs, config)
	desiredDDLs = filterDesiredOwners(desiredDDLs, config)
	desiredDDLs = FilterPrivileges(desiredDDLs, config)
	desiredDDLs = FilterExtensions(desiredDDLs, config)
	desiredDDLs = FilterFunctions(desiredDDLs, config, defaultSchema)
	desiredDDLs = FilterSequences(desiredDDLs, config, defaultSchema)

	desiredDDLs = SortTablesByDependencies(desiredDDLs, defaultSchema, mode, config.LegacyIgnoreQuotes, config.MysqlLowerCaseTableNames)

	currentDDLs, err := ParseDDLs(mode, sqlParser, currentSQL, defaultSchema)
	if err != nil {
		return nil, err
	}
	sequenceUsers := collectSequenceUsers(currentDDLs, mode)
	foreignKeysToSkippedTables := collectForeignKeysToSkippedTables(currentDDLs, config)
	currentDDLs = FilterObjects(currentDDLs, config, mode, defaultSchema)
	currentDDLs = FilterSchemas(currentDDLs, config)
	currentDDLs = FilterPrivileges(currentDDLs, config)
	currentDDLs = FilterExtensions(currentDDLs, config)
	currentDDLs = FilterFunctions(currentDDLs, config, defaultSchema)
	currentDDLs = FilterSequences(currentDDLs, config, defaultSchema)

	currentDDLs = SortTablesByDependencies(currentDDLs, defaultSchema, mode, config.LegacyIgnoreQuotes, config.MysqlLowerCaseTableNames)

	if mode == GeneratorModePostgres {
		folder := &Generator{dialect: newDialect(mode, config, defaultSchema), config: config}
		desiredDDLs, currentDDLs = folder.foldPrimaryKeys(desiredDDLs), folder.foldPrimaryKeys(currentDDLs)
		folder.leaveUnknownReferences(desiredDDLs)
		folder.alignPartitions(desiredDDLs, currentDDLs)
		folder.foldPostgresCreateTableIndexes(desiredDDLs)
		folder.foldPostgresCreateTableIndexes(currentDDLs)
	}

	aggregated, err := aggregateDDLsToSchema(currentDDLs, mode, defaultSchema, config.LegacyIgnoreQuotes, config.MysqlLowerCaseTableNames)
	if err != nil {
		return nil, err
	}

	if mode == GeneratorModePostgres {
		resolver := &Generator{dialect: newDialect(mode, config, defaultSchema), config: config}
		if config.LegacyIgnoreQuotes {
			resolver.resolveColumnNames(desiredDDLs, aggregated.Tables)
		}
		resolver.keepMatchFull(desiredDDLs, aggregated.Tables, foreignKeysToSkippedTables)
	}

	desiredAggregated, err := aggregateDDLsToSchema(desiredDDLs, mode, defaultSchema, config.LegacyIgnoreQuotes, config.MysqlLowerCaseTableNames)
	if err != nil {
		return nil, err
	}

	generator := Generator{
		dialect:                   newDialect(mode, config, defaultSchema),
		desiredTables:             desiredAggregated.Tables,
		currentTables:             aggregated.Tables,
		desiredViews:              desiredAggregated.Views,
		currentViews:              aggregated.Views,
		desiredTriggers:           desiredAggregated.Triggers,
		currentTriggers:           aggregated.Triggers,
		desiredEvents:             desiredAggregated.Events,
		currentEvents:             aggregated.Events,
		desiredFunctions:          desiredAggregated.Functions,
		currentFunctions:          aggregated.Functions,
		desiredTypes:              desiredAggregated.Types,
		currentTypes:              aggregated.Types,
		desiredDomains:            desiredAggregated.Domains,
		currentDomains:            aggregated.Domains,
		desiredSequences:          desiredAggregated.Sequences,
		currentSequences:          aggregated.Sequences,
		desiredPartitionOfs:       desiredAggregated.PartitionOfs,
		currentPartitionOfs:       aggregated.PartitionOfs,
		partitionNames:            make(map[string][]QualifiedName),
		desiredComments:           desiredAggregated.Comments,
		currentComments:           aggregated.Comments,
		recreatedViews:            make(map[string]recreatedView),
		desiredExtensions:         desiredAggregated.Extensions,
		currentExtensions:         aggregated.Extensions,
		desiredSchemas:            desiredAggregated.Schemas,
		currentSchemas:            aggregated.Schemas,
		desiredPrivileges:         desiredAggregated.Privileges,
		currentPrivileges:         aggregated.Privileges,
		algorithm:                 config.Algorithm,
		lock:                      config.Lock,
		config:                    config,
		heldBackColumns:           make(map[*Column]*Column),
		keptColumns:               make(map[*Column]bool),
		sameGenerationExpressions: make(map[*Generated]bool),
		handledForeignKeys:        make(map[string]bool),
		releasedForeignKeys:       make(map[*AddForeignKey]bool),
		droppedTables:             make(map[string]bool),
		droppedColumns:            make(map[string]bool),
		droppedIndexes:            make(map[string]bool),
		heldBackIndexes:           make(map[string]bool),
		indexToTable:              make(map[string]QualifiedName),
		postgresCheckPlans:        make(map[string]*postgresCheckMatchPlan),
		emittedPrivileges:         make(map[string]bool),
		postgresIndexPlans:        make(map[string]*postgresIndexMatchPlan),
	}
	if mode == GeneratorModePostgres {
		generator.desiredSizedVarcharColumns = sizedVarcharColumns(desiredAggregated.Tables, mode)
		generator.orderColumnsAsStored()
		generator.resolveExpressionTypes()
	}
	// Build index-to-table mapping before any tables are dropped
	generator.buildIndexToTableMap()
	generator.sequenceUsers = sequenceUsers
	generator.renamedTables = generator.findRenamedTables()
	generator.foreignKeysToSkippedTables = util.TransformSlice(foreignKeysToSkippedTables, generator.withRenamedForeignKey)
	for _, user := range collectSequenceUsers(desiredDDLs, mode) {
		if user.serial && generator.findSequenceByName(generator.desiredSequences, user.sequence) != nil {
			return nil, fmt.Errorf("CREATE SEQUENCE %s declares the sequence that the serial column %s.%s creates", user.sequence.RawString(), user.table.RawString(), user.column.Name)
		}
	}
	return generator.generateDDLs(desiredDDLs)
}

// sortIndexesByName returns indexes sorted by name.
// This ensures deterministic DDL ordering when processing indexes from the database,
// which may return indexes in different orders (e.g., MySQL vs TiDB).
func sortIndexesByName(indexes []Index) []Index {
	result := make([]Index, len(indexes))
	copy(result, indexes)
	slices.SortStableFunc(result, func(a, b Index) int {
		return strings.Compare(a.name.Name, b.name.Name)
	})
	return result
}

// Main part of DDL generation
func (g *Generator) generateDDLs(desiredDDLs []DDL) ([]string, error) {
	// These variables are used to control the output order of the DDL.
	// `CREATE SCHEMA` should execute first, and DDLs that add indexes and foreign keys should execute last.
	// Other DDLs are stored in interDDLs.
	createExtensionDDLs := []statement{}
	createSchemaDDLs := []statement{}
	interDDLs := []statement{}
	indexDDLs := []statement{}
	settledIndexDDLs := []statement{}      // Indexes to give settings that the schema does not have
	indexCommentDDLs := []statement{}      // Comments on indexes must come after CREATE INDEX
	constraintCommentDDLs := []statement{} // Nor may comments on constraints come before any constraint
	foreignKeyDDLs := []statement{}
	exclusionDDLs := []statement{}
	viewDDLs := []statement{}
	viewTriggerDDLs := []statement{}
	ownerDDLs := []statement{} // Owners must come after CREATE VIEW, which resets them
	// PostgreSQL refuses to give a sequence another owner than that of the table it is tied to
	sequenceOwnerDDLs := []statement{}
	metadataDDLs := []statement{}

	// bulkAlter fuses per-table ALTER TABLE actions when --bulk-alter is set (MySQL only).
	bulkAlter := newAlterBundler(g, g.config.BulkAlter && g.mode == GeneratorModeMysql)

	if g.mode == GeneratorModePostgres {
		var err error
		if interDDLs, err = g.releasePostgresGeneratedColumns(desiredDDLs); err != nil {
			return nil, err
		}
		g.orderColumnsAsStored()
	}

	// Incrementally examine desiredDDLs
	for _, ddl := range desiredDDLs {
		switch desired := ddl.(type) {
		case *CreateTable:
			if currentTable := g.findTableByName(g.currentTables, desired.table.name); currentTable != nil {
				// Table already exists, guess required DDLs.
				tableDDLs, mergedIndexes, err := g.generateDDLsForCreateTable(*currentTable, *desired)
				if err != nil {
					return nil, err
				}
				for _, tableDDL := range tableDDLs {
					if addsForeignKey(tableDDL) {
						foreignKeyDDLs = append(foreignKeyDDLs, tableDDL)
					} else if out := bulkAlter.emit(&desired.table, tableDDL); out != nil {
						interDDLs = append(interDDLs, out)
					}
				}
				g.mergeTable(currentTable, desired.table, mergedIndexes)
			} else {
				// Table not found. Check if it's a rename from another table.
				if !desired.table.renamedFrom.IsEmpty() {
					oldTableName := g.normalizeOldObjectName(desired.table.renamedFrom, desired.table.name)
					oldTable := g.findTableByName(g.currentTables, oldTableName)
					if oldTable != nil {
						// Found the old table, generate rename DDL
						renameDDL := g.generateRenameTableDDL(oldTableName, desired.table.name)
						interDDLs = append(interDDLs, renameDDL)
						// PostgreSQL automatically transfers comments when renaming tables
						g.droppedTables[oldTableName.RawString()] = true
						// Privileges are carried over to the new name as well, so from
						// here on they are the current state of the renamed table.
						g.renameCurrentPrivileges(oldTableName, desired.table.name)

						// Update the old table's name to the new name
						oldTable.name = desired.table.name

						// Now generate DDLs for any column/index changes
						tableDDLs, mergedIndexes, err := g.generateDDLsForCreateTable(*oldTable, *desired)
						if err != nil {
							return nil, err
						}
						for _, tableDDL := range tableDDLs {
							if addsForeignKey(tableDDL) {
								foreignKeyDDLs = append(foreignKeyDDLs, tableDDL)
							} else if out := bulkAlter.emit(&desired.table, tableDDL); out != nil {
								interDDLs = append(interDDLs, out)
							}
						}
						g.mergeTable(oldTable, desired.table, mergedIndexes)
					} else {
						// Old table not found, create as new table
						interDDLs = append(interDDLs, rawStatement(desired.statement))
						interDDLs = append(interDDLs, g.generateDDLsForStatisticsTargets(nil, desired.table.name)...)
						table := desired.table // copy table
						g.currentTables = append(g.currentTables, &table)
						g.claimCreatedTablePostgresIndexes(table)
					}
				} else {
					// Table not found and no rename, create table.
					interDDLs = append(interDDLs, rawStatement(desired.statement))
					interDDLs = append(interDDLs, g.generateDDLsForStatisticsTargets(nil, desired.table.name)...)
					table := desired.table // copy table
					g.currentTables = append(g.currentTables, &table)
					g.claimCreatedTablePostgresIndexes(table)
				}
			}
			// Only add to desiredTables if it doesn't already exist (it may have been pre-populated from aggregation)
			if g.findTableByName(g.desiredTables, desired.table.name) == nil {
				table := desired.table // copy table
				g.desiredTables = append(g.desiredTables, &table)
			}
		case *CreatePartitionOf:
			// Check if this partition child table already exists
			currentPartition := g.findPartitionOfByName(g.currentPartitionOfs, desired.tableName)
			if currentPartition == nil {
				// Partition child table doesn't exist, create it
				interDDLs = append(interDDLs, rawStatement(desired.statement))
				partitionOf := *desired // copy
				g.currentPartitionOfs = append(g.currentPartitionOfs, &partitionOf)
			}
			// For now, we don't support modifying partition bounds - only create or keep as-is
		case *CreateIndex:
			idxDDLs, err := g.generateDDLsForCreateIndex(desired.tableName, desired.index, desired)
			if err != nil {
				return nil, err
			}
			if settings := g.takeLateDependents(func(late lateDependent) bool { return g.isLateDependentOf(late, desired.tableName, desired.index) }); len(settings) > 0 {
				settledIndexDDLs = append(append(settledIndexDDLs, idxDDLs...), settings...)
			} else {
				indexDDLs = append(indexDDLs, idxDDLs...)
			}
		case *AddIndex:
			idxDDLs, err := g.generateDDLsForCreateIndex(desired.tableName, desired.index, desired)
			if err != nil {
				return nil, err
			}
			if settings := g.takeLateDependents(func(late lateDependent) bool { return g.isLateDependentOf(late, desired.tableName, desired.index) }); len(settings) > 0 {
				settledIndexDDLs = append(append(settledIndexDDLs, idxDDLs...), settings...)
			} else {
				indexDDLs = append(indexDDLs, idxDDLs...)
			}
		case *AddPrimaryKey:
			// aggregateDDLsToSchema has already folded this into the desired table, and the
			// primary key of a table is diffed there.
		case *AddForeignKey:
			fkeyDDLs, err := g.generateDDLsForAddForeignKey(desired.tableName, desired.foreignKey, desired)
			if err != nil {
				return nil, err
			}
			foreignKeyDDLs = append(foreignKeyDDLs, fkeyDDLs...)
		case *AddExclusion:
			exDDLs, err := g.generateDDLsForAddExclusion(desired.tableName, desired.exclusion, desired)
			if err != nil {
				return nil, err
			}
			if settings := g.takeLateDependents(func(late lateDependent) bool {
				return g.isLateDependentOf(late, desired.tableName, Index{name: desired.exclusion.constraintName})
			}); len(settings) > 0 {
				settledIndexDDLs = append(append(settledIndexDDLs, exDDLs...), settings...)
			} else {
				exclusionDDLs = append(exclusionDDLs, exDDLs...)
			}
		case *AddPolicy:
			policyDDLs, err := g.generateDDLsForCreatePolicy(desired.tableName, desired.policy, "CREATE POLICY", ddl.Statement())
			if err != nil {
				return nil, err
			}
			if g.readsAnyView(desired.policy.using, g.desiredViews) || g.readsAnyView(desired.policy.withCheck, g.desiredViews) {
				for _, policyDDL := range policyDDLs {
					// The current policy may read a view to be dropped
					if _, isDrop := policyDDL.(dropPolicyStatement); isDrop {
						interDDLs = append(interDDLs, policyDDL)
					} else {
						viewDDLs = append(viewDDLs, policyDDL)
					}
				}
			} else {
				interDDLs = append(interDDLs, policyDDLs...)
			}
		case *SetTableOwner:
			ddls, err := g.generateDDLsForSetTableOwner(desired)
			if err != nil {
				return nil, err
			}
			if desired.sequence {
				sequenceOwnerDDLs = append(sequenceOwnerDDLs, ddls...)
			} else {
				ownerDDLs = append(ownerDDLs, ddls...)
			}
		case *SetRowLevelSecurity:
			rlsDDLs, err := g.generateDDLsForSetRowLevelSecurity(desired)
			if err != nil {
				return nil, err
			}
			interDDLs = append(interDDLs, rlsDDLs...)
		case *SetColumnStatistics:
			// aggregateDDLsToSchema has already folded this into the column in desiredTables,
			// and the columns of a table are diffed with the table.
		case *View:
			ddls, err := g.generateDDLsForCreateView(desired)
			if err != nil {
				return nil, err
			}
			viewDDLs = append(viewDDLs, ddls...)
		case *Trigger:
			if g.isPartitionTrigger(desired) {
				continue
			}
			if source := g.sourceOfPartitionTrigger(desired); source != nil {
				if !g.config.EnableDrop {
					continue
				}
				// PostgreSQL drops its copy, which has the name, along with it
				interDDLs = append(interDDLs, dropTriggerStatement{d: g.dialect, name: source.name, table: source.tableName})
				g.currentTriggers = without(g.currentTriggers, func(trigger *Trigger) bool {
					return trigger == source || g.sourceOfPartitionTrigger(trigger) == source
				}, func(*Trigger) {})
			}
			triggerDDLs, err := g.generateDDLsForCreateTrigger(desired.name, desired)
			if err != nil {
				return nil, err
			}
			if g.findViewByName(g.desiredViews, desired.tableName) != nil {
				// A view may be created or recreated among viewDDLs
				viewTriggerDDLs = append(viewTriggerDDLs, triggerDDLs...)
			} else {
				interDDLs = append(interDDLs, triggerDDLs...)
			}
		case *Event:
			eventDDLs, err := g.generateDDLsForCreateEvent(desired)
			if err != nil {
				return nil, err
			}
			interDDLs = append(interDDLs, eventDDLs...)
		case *Function:
			functionDDLs, err := g.generateDDLsForCreateFunction(desired)
			if err != nil {
				return nil, err
			}
			interDDLs = append(interDDLs, functionDDLs...)
		case *Type:
			typeDDLs, err := g.generateDDLsForCreateType(desired)
			if err != nil {
				return nil, err
			}
			interDDLs = append(interDDLs, typeDDLs...)
		case *Domain:
			domainDDLs, err := g.generateDDLsForCreateDomain(desired)
			if err != nil {
				return nil, err
			}
			interDDLs = append(interDDLs, domainDDLs...)
		case *CreateSequence:
			interDDLs = append(interDDLs, g.generateDDLsForCreateSequence(desired)...)
		case *Comment:
			commentDDLs, err := g.generateDDLsForComment(desired)
			if err != nil {
				return nil, err
			}
			switch desired.comment.ObjectType {
			case "OBJECT_INDEX":
				// Index comments must come after CREATE INDEX statements
				indexCommentDDLs = append(indexCommentDDLs, rawStatements(commentDDLs)...)
			case "OBJECT_CONSTRAINT":
				constraintCommentDDLs = append(constraintCommentDDLs, rawStatements(commentDDLs)...)
			default:
				metadataDDLs = append(metadataDDLs, rawStatements(commentDDLs)...)
			}
		case *Extension:
			extensionDDLs, err := g.generateDDLsForExtension(desired)
			if err != nil {
				return nil, err
			}
			createExtensionDDLs = append(createExtensionDDLs, extensionDDLs...)
		case *Schema:
			schemaDDLs, err := g.generateDDLsForSchema(desired)
			if err != nil {
				return nil, err
			}
			createSchemaDDLs = append(createSchemaDDLs, schemaDDLs...)
		case *GrantPrivilege:
			// Desired GRANTs for the same object, grantees, and grant option are
			// merged into one entry of g.desiredPrivileges, which keeps the first
			// statement of the group and carries every privilege they declare.
			// Diffing only those entries emits the REVOKE/GRANT once instead of
			// once per source statement.
			if !slices.Contains(g.desiredPrivileges, desired) {
				break
			}
			privilegeDDLs, err := g.generateDDLsForGrantPrivilege(desired)
			if err != nil {
				return nil, err
			}
			metadataDDLs = append(metadataDDLs, privilegeDDLs...)
		case *RevokePrivilege:
			revokeDDLs, err := g.generateDDLsForRevokePrivilege(desired)
			if err != nil {
				return nil, err
			}
			metadataDDLs = append(metadataDDLs, revokeDDLs...)
		default:
			return nil, fmt.Errorf("unexpected ddl type in generateDDLs: %v", desired)
		}
	}

	ddls := []statement{}
	ddls = append(ddls, createExtensionDDLs...)
	ddls = append(ddls, createSchemaDDLs...)
	ddls = append(ddls, interDDLs...)
	ddls = append(ddls, g.releasedDependents...)
	ddls = append(ddls, viewDDLs...)
	ddls = append(ddls, viewTriggerDDLs...)
	ddls = append(ddls, metadataDDLs...)
	ddls = append(ddls, g.takeLateDependents(func(lateDependent) bool { return true })...)
	// After viewDDLs: a recreated view is owned by the connecting role until this runs.
	ddls = append(ddls, ownerDDLs...)
	ddls = append(ddls, sequenceOwnerDDLs...)
	// In the transaction that dropped the indexes, as their settings are lost if a later one fails
	ddls = append(ddls, settledIndexDDLs...)
	ddls = append(ddls, indexDDLs...)
	ddls = append(ddls, indexCommentDDLs...) // Index comments must come after CREATE INDEX
	ddls = append(ddls, foreignKeyDDLs...)
	ddls = append(ddls, exclusionDDLs...)
	ddls = append(ddls, constraintCommentDDLs...)

	// Clean up obsoleted triggers BEFORE dropping tables
	// Triggers must be dropped before their associated tables to avoid "relation does not exist" errors
	for _, currentTrigger := range g.currentTriggers {
		desiredTrigger := g.findTrigger(g.desiredTriggers, currentTrigger)
		if desiredTrigger == nil && !g.isTriggerCopy(currentTrigger) {
			switch g.mode {
			case GeneratorModePostgres, GeneratorModeSQLite3, GeneratorModeMssql:
				ddls = append(ddls, dropTriggerStatement{d: g.dialect, name: currentTrigger.name, table: currentTrigger.tableName})
			}
		}
	}

	// Clean up obsoleted events
	for _, currentEvent := range g.currentEvents {
		if g.findEventByName(g.desiredEvents, currentEvent.name) == nil {
			ddls = append(ddls, dropObjectStatement{d: g.dialect, kind: "EVENT", name: currentEvent.name})
		}
	}

	// Clean up obsoleted views BEFORE dropping columns
	// Views must be dropped before columns they depend on to avoid "other objects depend on it" errors
	for _, currentView := range g.currentViews {
		if g.findViewByName(g.desiredViews, currentView.name) != nil {
			continue
		}
		g.forgetViewMetadata(currentView)
		ddls = append(ddls, g.dropView(currentView))
	}

	var tablesToDrop []*Table
	for _, currentTable := range g.currentTables {
		desiredTable := g.findTableByName(g.desiredTables, currentTable.name)
		if desiredTable == nil {
			tablesToDrop = append(tablesToDrop, currentTable)
		}
	}

	// Sort tables to be dropped by dependencies (dependent tables first)
	if len(tablesToDrop) > 0 {
		dropTableDDLs := g.generateDropTableDDLsWithDependencies(tablesToDrop)
		ddls = append(ddls, dropTableDDLs...)

		// Remove dropped tables from currentTables and track them for later
		// (to skip generating COMMENT cleanup DDLs for dropped tables)
		for _, table := range tablesToDrop {
			g.currentTables = removeTableByName(g.currentTables, table.name.RawString())
			g.droppedTables[table.name.RawString()] = true
			g.droppedTableNames = append(g.droppedTableNames, table.name)
		}
	}

	// Drop partition child tables that no longer exist in desired schema
	for _, currentPartition := range g.currentPartitionOfs {
		desiredPartition := g.findPartitionOfByName(g.desiredPartitionOfs, currentPartition.tableName)
		if desiredPartition == nil {
			ddls = append(ddls, dropObjectStatement{d: g.dialect, kind: "TABLE", name: currentPartition.tableName})
		}
	}

	// Clean up obsoleted indexes, columns in remaining tables. Cleanup drops are
	// routed through appendDDL so bulk_alter can fuse them with the table's
	// diff-phase ALTER TABLE.
	for _, currentTable := range g.currentTables {
		desiredTable := g.findTableByName(g.desiredTables, currentTable.name)
		if desiredTable == nil {
			continue // Already handled in drop tables above
		}

		appendDDL := func(in ...statement) {
			for _, ddl := range in {
				if out := bulkAlter.emit(desiredTable, ddl); out != nil {
					ddls = append(ddls, out)
				}
			}
		}

		// Table is expected to exist. Drop foreign keys prior to index deletion
		for _, foreignKey := range currentTable.foreignKeys {
			// Skip foreign keys without constraint names - they're likely from column-level REFERENCES
			// that haven't been fully processed yet
			if foreignKey.constraintName.IsEmpty() {
				continue
			}

			// Check if FK exists in desired state by name
			fkExpectedToExist := g.findForeignKeyByName(desiredTable.foreignKeys, foreignKey.constraintName) != nil

			// Also check if there's a matching FK by columns (for unnamed FKs in desired schema)
			// This applies to all databases that support named FK constraints (not SQLite3)
			if !fkExpectedToExist && g.mode != GeneratorModeSQLite3 {
				fkExpectedToExist = g.findMatchingDesiredForeignKey(desiredTable.foreignKeys, foreignKey) != nil
			}

			if fkExpectedToExist {
				continue // Foreign key is expected to exist.
			}

			// Skip if referenced table is being dropped - already handled in generateDropTableDDLsWithDependencies
			if g.findTableByName(g.desiredTables, foreignKey.referenceTableName) == nil {
				continue
			}

			// The foreign key seems obsoleted. Check and drop it as needed.
			foreignKeyDDLs := g.generateDDLsForAbsentForeignKey(foreignKey, *currentTable, *desiredTable)
			appendDDL(foreignKeyDDLs...)
			// TODO: simulate to remove foreign key from `currentTable.foreignKeys`?
		}

		// Table is expected to exist. Drop exclusion constraints.
		for _, exclusion := range currentTable.exclusions {
			if g.findExclusionByName(desiredTable.exclusions, exclusion.constraintName) != nil {
				continue // Exclusion constraint is expected to exist.
			}

			// An unnamed desired exclusion lives in the DB under a server-generated name; not obsolete.
			if g.findUnnamedExclusionByDefinition(desiredTable.exclusions, exclusion) != nil {
				continue
			}

			appendDDL(g.alterTable(currentTable.name, dropConstraintAction{name: exclusion.constraintName}))
		}

		// Check indexes
		// Sort current indexes by name for deterministic DDL ordering (DB may return indexes in different order)
		currentIndexes := sortIndexesByName(currentTable.indexes)
		indexExpected := func(_ int, index Index) bool {
			return g.findIndexByName(desiredTable.indexes, index.name) != nil
		}
		if g.mode == GeneratorModePostgres {
			// The plan holds the indexes as they were before this run added any, sorted by name.
			plan := g.postgresTableIndexPlan(currentTable)
			currentIndexes = plan.current
			indexExpected = func(currentIndex int, _ Index) bool {
				return plan.currentToDesired[currentIndex] >= 0
			}
		}
		for currentIndex, index := range currentIndexes {
			// Alter statement for primary key index should be generated above.
			if index.primary || indexExpected(currentIndex, index) {
				continue
			}

			// Also check foreign key index names (these are plain strings)
			if slices.Contains(convertForeignKeysToIndexNames(desiredTable.foreignKeys), index.name.Name) {
				continue
			}
			// For MySQL, also check if this index supports an unnamed FK (the FK index name might be the column name)
			if g.mode == GeneratorModeMysql && g.indexSupportsUnnamedForeignKey(index, desiredTable.foreignKeys) {
				continue
			}

			// Check if this index was renamed (don't drop if it was renamed)
			isRenamed := false
			for _, desiredIndex := range desiredTable.indexes {
				if !desiredIndex.renamedFrom.IsEmpty() && g.identsEqual(desiredIndex.renamedFrom, index.name) {
					isRenamed = true
					break
				}
			}
			if isRenamed {
				continue // Index was renamed, don't drop it
			}

			// The index seems obsoleted. Check and drop it as needed.
			indexDDLs, err := g.generateDDLsForAbsentIndex(index, *currentTable, *desiredTable)
			if err != nil {
				return nil, err
			}
			if len(indexDDLs) > 0 && index.name.IsEmpty() {
				return nil, g.unnamedPostgresIndexDropError(currentTable.name, index)
			}
			appendDDL(indexDDLs...)
			g.trackDroppedIndex(currentTable.name, index)
			// TODO: simulate to remove index from `currentTable.indexes`?
		}

		// Check CHECK constraints BEFORE dropping columns.
		// This is important because CHECK constraints may reference columns that are about to be dropped.
		// Databases require CHECK constraints to be dropped before the columns they reference.
		if g.mode == GeneratorModePostgres {
			plan := g.postgresCheckMatchPlan(currentTable, desiredTable)
			if !plan.generated {
				for currentIndex, current := range plan.current {
					if !g.postgresCheckNeedsDrop(plan, currentIndex) {
						continue
					}
					dropDDL, err := g.generatePostgresCheckDropDDL(currentTable, current.check)
					if err != nil {
						return nil, err
					}
					appendDDL(dropDDL)
				}
			}
		} else {
			for _, check := range currentTable.checks {
				// First try to find by name
				if g.findCheckConstraintInTable(desiredTable, check.constraintName) != nil {
					continue
				}

				// Also check if this constraint matches any CHECK by definition
				// This handles auto-generated constraint names for column-level CHECKs (MySQL/MSSQL).
				if g.findCheckConstraintByDefinition(desiredTable, &check) != nil {
					continue
				}

				// DROP CONSTRAINT is supported across all targets that enforce CHECK:
				// MySQL 8.0.16+, MariaDB 10.2+, TiDB, PostgreSQL, MSSQL, SQLite. MySQL
				// 5.7 parses but does not enforce CHECK, so this branch never fires for
				// it. MariaDB does not accept DROP CHECK <name>, only DROP CONSTRAINT.
				appendDDL(g.alterTable(currentTable.name, dropConstraintAction{name: check.constraintName}))
			}
		}

		// Check columns.
		// Use sorted columns to ensure deterministic DDL ordering
		// Drop columns in reverse order (last column first) to be more intuitive
		sortedColumns := getSortedColumns(currentTable.columns)
		if g.mode == GeneratorModePostgres {
			// PostgreSQL refuses to drop a column that a generated column reads
			sortColumnsGeneratedLast(sortedColumns)
		}
		for _, column := range slices.Backward(sortedColumns) {
			if g.findColumnByName(desiredTable.columns, column.name) != nil {
				continue // Column is expected to exist.
			}
			if g.keptColumns[column] {
				continue
			}

			// Check if this column is being renamed (not dropped)
			isRenamed := false
			for _, desiredColumn := range getSortedColumns(desiredTable.columns) {
				if !desiredColumn.renamedFrom.IsEmpty() && g.identsEqual(desiredColumn.renamedFrom, column.name) {
					isRenamed = true
					break
				}
			}

			if !isRenamed {
				// Column is obsoleted. Drop column.
				columnDDLs := g.generateDDLsForAbsentColumn(currentTable, desiredTable, column)
				appendDDL(columnDDLs...)
				// Track dropped column for later (to skip generating COMMENT cleanup DDLs)
				g.trackDroppedColumn(currentTable, column)
			}
		}

		// Check policies.
		for _, policy := range currentTable.policies {
			if g.findPolicyByName(desiredTable.policies, policy.name) != nil {
				continue
			}
			appendDDL(dropPolicyStatement{d: g.dialect, name: policy.name, table: currentTable.name})
		}

		// Check row level security.
		if currentTable.rlsForced && !desiredTable.rlsForced {
			ddls = append(ddls, g.alterTable(currentTable.name, disableRowLevelSecurityAction{force: true}))
		}
		if currentTable.rlsEnabled && !desiredTable.rlsEnabled {
			ddls = append(ddls, g.alterTable(currentTable.name, disableRowLevelSecurityAction{}))
		}
	}

	// Clean up obsoleted indexes on remaining materialized views
	if g.mode == GeneratorModePostgres {
		for _, currentView := range g.currentViews {
			if currentView.viewType != "MATERIALIZED VIEW" {
				continue
			}
			desiredView := g.findViewByName(g.desiredViews, currentView.name)
			if desiredView == nil {
				continue // Already handled in drop views above
			}
			plan := g.postgresIndexMatchPlan(currentView.name, nil, currentView.indexes, desiredView.indexes)
			for currentIndex, index := range plan.current {
				if plan.currentToDesired[currentIndex] >= 0 {
					continue
				}
				if index.name.IsEmpty() {
					return nil, g.unnamedPostgresIndexDropError(currentView.name, index)
				}
				ddls = append(ddls, g.generateDropIndex(currentView.name, index.name, index.constraint))
				g.trackDroppedIndex(currentView.name, index)
			}
		}
	}

	// Clean up obsoleted domains
	for _, currentDomain := range g.currentDomains {
		if g.findDomainByName(g.desiredDomains, currentDomain.name) != nil {
			continue
		}
		ddls = append(ddls, dropObjectStatement{d: g.dialect, kind: "DOMAIN", name: currentDomain.name})
	}

	// Clean up obsoleted extensions
	for _, currentExtension := range g.currentExtensions {
		if g.findExtensionByName(g.desiredExtensions, currentExtension.extension.Name) != nil {
			continue
		}
		ddls = append(ddls, dropExtensionStatement{d: g.dialect, name: currentExtension.extension.Name})
	}

	// Clean up obsoleted functions. The drops are collected and sorted so that
	// an overloaded name produces the same plan on every run: the order the
	// functions come back in is not stable, and the plan is something people
	// read and diff.
	functionDrops := make([]dropFunctionStatement, 0, len(g.currentFunctions))
	for _, currentFunction := range g.currentFunctions {
		if g.findFunctionIdentity(g.desiredFunctions, currentFunction) != nil || g.pairedFunction(g.currentFunctions, g.desiredFunctions, currentFunction) != nil {
			continue
		}
		// A bare DROP FUNCTION is ambiguous once the name is overloaded, and
		// PostgreSQL rejects it -- taking the whole apply with it:
		//
		//     DROP FUNCTION "public"."fn_calc";
		//     pq: function name "public.fn_calc" is not unique (42725)
		//
		// Name the argument types for those, which is what the signature-change
		// path already emits. A name with a single function keeps the bare form,
		// as do MySQL and SQL Server, which have no overloads to disambiguate
		// and do not accept argument types there.
		drop := dropFunctionStatement{d: g.dialect, name: currentFunction.name}
		if g.mode == GeneratorModePostgres && g.isOverloadedFunctionName(currentFunction) {
			drop = g.dropFunction(currentFunction)
		}
		functionDrops = append(functionDrops, drop)
	}
	slices.SortFunc(functionDrops, func(a, b dropFunctionStatement) int {
		return strings.Compare(a.Render(), b.Render())
	})
	for _, drop := range functionDrops {
		ddls = append(ddls, drop)
	}

	// Clean up obsoleted types
	for _, currentType := range g.currentTypes {
		if g.findType(g.desiredTypes, currentType) != nil {
			continue
		}
		ddls = append(ddls, dropObjectStatement{d: g.dialect, kind: "TYPE", name: currentType.name})
	}

	// Clean up obsoleted comments
	for _, currentComment := range g.currentComments {
		// Skip comments for tables that have been dropped
		// PostgreSQL automatically removes comments when the table is dropped
		if g.isCommentOnDroppedTable(currentComment) {
			slog.Debug("Skipping comment cleanup for dropped table",
				"object", currentComment.comment.Object)
			continue
		}

		// Skip comments for columns that have been dropped
		// PostgreSQL automatically removes column comments when the column is dropped
		if g.isCommentOnDroppedColumn(currentComment) {
			slog.Debug("Skipping comment cleanup for dropped column",
				"object", currentComment.comment.Object)
			continue
		}

		// Skip comments for indexes that have been dropped
		// PostgreSQL automatically removes index comments when the index is dropped
		if g.isCommentOnDroppedIndex(currentComment) {
			slog.Debug("Skipping comment cleanup for dropped index",
				"object", currentComment.comment.Object)
			continue
		}

		if g.isCommentOnUndeclaredSequence(currentComment) {
			continue
		}

		// Schema files written before these comments were managed cannot have declared them
		if currentComment.comment.ObjectType == "OBJECT_SCHEMA" {
			continue
		}

		if g.isCommentOnHeldBackIndex(currentComment) {
			slog.Debug("Skipping comment cleanup for held back index",
				"object", currentComment.comment.Object)
			continue
		}

		// Check if this comment still exists in desired comments
		desiredComment := g.findCommentByObject(g.desiredComments, &currentComment.comment)
		// Only generate NULL statement if the comment is completely absent from desired schema
		// If desiredComment exists but is empty, it means the desired schema has "COMMENT ... IS NULL",
		// which will be handled by generateDDLsForComment
		if desiredComment == nil {
			// Comment was completely removed, generate COMMENT ... IS NULL
			slog.Debug("Generating NULL statement for removed comment",
				"object", currentComment.comment.Object,
				"statement", currentComment.statement)
			nullStmt := g.generateCommentNullStatement(currentComment)
			slog.Debug("Generated NULL statement", "stmt", nullStmt)
			ddls = append(ddls, rawStatement(nullStmt))
		}
	}

	if g.mode == GeneratorModePostgres {
		for _, currentPriv := range g.currentPrivileges {
			if g.isPrivilegeOnDroppedTable(currentPriv) {
				continue
			}
			// Check each grantee individually for orphaned privileges
			for _, grantee := range currentPriv.grantees {
				// Skip grantees whose privileges are not managed (manage.privilege
				// rules when present, else the legacy managed_roles list; an empty
				// managed_roles means "manage no roles")
				if !isManagedGrantee(g.config, grantee) {
					continue
				}

				// Check if this grantee exists in any desired privilege for the same table
				found := false
				for _, desiredPriv := range g.desiredPrivileges {
					if g.qualifiedNamesEqual(currentPriv.tableName, desiredPriv.tableName) &&
						currentPriv.objectType == desiredPriv.objectType &&
						slices.Contains(desiredPriv.grantees, grantee) {
						found = true
						break
					}
				}

				if !found {
					if err := validateGrantee(grantee); err != nil {
						return nil, err
					}
					ddls = append(ddls, revokeStatement{d: g.dialect, privileges: currentPriv.privileges, spellAll: true, objectType: currentPriv.objectType, object: currentPriv.tableName, grantee: grantee})
				}
			}
		}
	}

	for i, ddl := range ddls {
		if heldBack(g.config, ddl) {
			ddls[i] = skipped{ddl}
		}
	}
	return renderStatements(ddls, generatorModeToParserMode(g.mode)), nil
}

// heldBack reports whether a statement is kept from running, and is the only place that
// decides it. enable_drop gates every destructive statement, except that manage.privilege and
// manage.function, when set, alone decide the REVOKEs and the function drops. manage.extension
// can only hold a drop back further.
func heldBack(config database.GeneratorConfig, s statement) bool {
	if s.Skipped() || !s.Destructive() {
		return false
	}
	switch s := s.(type) {
	case revokeStatement:
		if config.ManagePrivileges != nil {
			return !ruleAllowsDrop(*config.ManagePrivileges, s.grantee)
		}
	case dropFunctionStatement:
		if config.ManageFunctions != nil {
			// A rule names the function alone, whatever its schema.
			return !ruleAllowsDrop(*config.ManageFunctions, s.name.Name.Name)
		}
	case dropExtensionStatement:
		if config.ManageExtensions != nil && !ruleAllowsDrop(*config.ManageExtensions, s.name.Name) {
			return true
		}
	}
	return !config.EnableDrop
}

// appendRecreateStatements appends a recreation and reports whether it will run. When
// heldBack holds back a drop in it, the whole recreation is held back: the rest would run
// against the object that is still there and fail with "already exists". The caller must then
// leave the object as it is in its model of the current schema, or a later statement, such as
// a COMMENT ON the recreated object, would be generated for an object that was never
// recreated.
func (g *Generator) appendRecreateStatements(ddls []statement, r recreate) ([]statement, bool) {
	if !slices.ContainsFunc(r.statements, func(s statement) bool { return heldBack(g.config, s) }) {
		return append(ddls, r.statements...), true
	}
	return append(ddls, skippedStatements(r.statements)...), false
}

func (g *Generator) alterTarget(name QualifiedName) alterTarget {
	return alterTarget{name: name, key: normalizeNameKey(name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)}
}

func (g *Generator) alterTable(table QualifiedName, actions ...alterTableAction) *alterTableStatement {
	return &alterTableStatement{
		d:             g.dialect,
		table:         g.alterTarget(table),
		actions:       actions,
		algorithmLock: algorithmLock{algorithm: g.algorithm, lock: g.lock},
	}
}

func (g *Generator) inputAlterTable(input DDL) inputAlterTableStatement {
	return inputAlterTableStatement{input: input, algorithmLock: algorithmLock{algorithm: g.algorithm, lock: g.lock}}
}

func addsForeignKey(s statement) bool {
	alter, ok := s.(*alterTableStatement)
	return ok && alter.addsForeignKey()
}

// alterBundler fuses the ALTER TABLE actions on one table into a single
// `ALTER TABLE t a1, a2, ...` statement (--bulk-alter, MySQL only).
type alterBundler struct {
	g       *Generator
	enabled bool
	byTable map[string]*alterTableStatement // keyed by alterTarget.key
}

func newAlterBundler(g *Generator, enabled bool) *alterBundler {
	b := &alterBundler{g: g, enabled: enabled}
	if enabled {
		b.byTable = map[string]*alterTableStatement{}
	}
	return b
}

// emit records s as actions of table's bundle and returns what to append in its place. When
// bundling is off, s is not an ALTER TABLE of table, s holds a standalone action, or
// enable_drop holds s back, s is returned unchanged. The first statement of a table is
// returned as the bundle itself, which the later ones fold into; for those emit returns nil.
func (b *alterBundler) emit(table *Table, s statement) statement {
	if !b.enabled {
		return s
	}
	alter, ok := s.(*alterTableStatement)
	if !ok || alter.standalone() || heldBack(b.g.config, alter) {
		// A held-back statement cannot be fused, because the gate would then
		// apply to the safe actions bundled with it.
		return s
	}
	name := b.g.alterTarget(table.name)
	if alter.table.key != name.key {
		return s
	}
	bundle := b.byTable[name.key]
	if bundle == nil {
		b.byTable[name.key] = alter
		return alter
	}
	// A statement built from the current schema carries the table name as the database
	// quotes it; a fused one is named the way the desired schema names the table.
	bundle.table = name
	bundle.actions = append(bundle.actions, alter.actions...)
	return nil
}

func (g *Generator) generateDDLsForAbsentColumn(currentTable *Table, desiredTable *Table, column *Column) []statement {
	ddls := []statement{}

	// Only MSSQL has column default constraints. They need to be deleted before dropping the column.
	if g.mode == GeneratorModeMssql {
		if column.defaultDef != nil && !column.defaultDef.constraintName.IsEmpty() {
			ddls = append(ddls, g.alterTable(desiredTable.name, dropConstraintAction{name: column.defaultDef.constraintName}))
		}
	}

	return append(ddls, g.alterTable(desiredTable.name, dropColumnAction{column: column.name}))
}

// In the caller, `mergeTable` manages `g.currentTables`. The returned indexes are the desired
// ones for it to merge, with each unnamed index that matched a current one carrying its name.
func (g *Generator) generateDDLsForCreateTable(currentTable Table, desired CreateTable) ([]statement, []Index, error) {
	ddls := []statement{}
	mergedIndexes := desired.table.indexes
	var indexPlan *postgresIndexMatchPlan
	if g.mode == GeneratorModePostgres {
		var err error
		if ddls, err = g.dropChecksForSetExpression(&currentTable, &desired.table); err != nil {
			return nil, nil, err
		}
		indexPlan = g.postgresTableIndexPlan(&currentTable)
		mergedIndexes = slices.Clone(desired.table.indexes)
	}
	// Track foreign keys that need to be recreated after primary key changes
	var fkRecreationDDLs []statement
	var desiredColumns = make([]*Column, len(desired.table.columns))
	for _, col := range desired.table.columns {
		desiredColumns[col.position] = col
	}
	if g.mode == GeneratorModePostgres {
		// A generated column may read a column after it, which has to exist first
		sortColumnsGeneratedLast(desiredColumns)
	}

	// Examine each column
	for _, desiredColumnPtr := range desiredColumns {
		// deep copy to avoid modifying the original
		desiredColumn := *desiredColumnPtr
		if kept, ok := g.heldBackColumns[desiredColumnPtr]; ok {
			desiredColumn = keepHeldBackColumn(*kept, desiredColumn)
		}

		if !desiredColumn.renamedFrom.IsEmpty() {
			// Check for conflict: can't rename a column if the old name still exists
			if g.findColumnByName(desired.table.columns, desiredColumn.renamedFrom) != nil {
				return ddls, nil, fmt.Errorf("cannot rename column '%s' to '%s' - column '%s' still exists",
					desiredColumn.renamedFrom.Name, desiredColumn.name.Name, desiredColumn.renamedFrom.Name)
			}
		}

		currentColumn := g.findColumnByName(currentTable.columns, desiredColumn.name)
		if currentColumn == nil || !currentColumn.autoIncrement {
			// We may not be able to add AUTO_INCREMENT yet. It will be added after adding keys (primary or not) at the "Add new AUTO_INCREMENT" place.
			// prevent to
			desiredColumn.autoIncrement = false
		}
		if currentColumn == nil || !currentColumn.autoRandom {
			desiredColumn.autoRandom = false
		}
		if currentColumn == nil {
			// Check if this is a renamed column
			renameFromColumn := g.renamedColumn(&currentTable, &desiredColumn)

			if renameFromColumn != nil {
				// Generate RENAME COLUMN DDL
				// Use quote info from renamedFrom annotation, not from the found column
				// (database exports always quote identifiers)
				switch g.mode {
				case GeneratorModePostgres:
					ddls = append(ddls, g.alterTable(desired.table.name, renameColumnAction{from: desiredColumn.renamedFrom, to: desiredColumn.name}))
					// PostgreSQL automatically transfers comments when renaming columns
					g.trackDroppedColumn(&currentTable, renameFromColumn)
					// Column-level privileges are carried over under the new column
					// name as well.
					g.renameCurrentPrivilegeColumn(desired.table.name, desiredColumn.renamedFrom, desiredColumn.name)

					// After renaming, check if type/constraints need to be changed
					alignedColumn, alignedDesired, sequence := g.alignSerial(desired.table.name, *renameFromColumn, desiredColumn)
					renameFromColumn, desiredColumn = &alignedColumn, alignedDesired
					if isPostgresSerialType(renameFromColumn.typeName) && isPostgresSerialType(desiredColumn.typeName) {
						ddls = g.appendSerialTypeChange(ddls, &currentTable, *renameFromColumn, desired.table.name, desiredColumn, sequence)
					} else if !g.haveSameDataType(*renameFromColumn, desiredColumn) || !g.haveSameColumnCollation(*renameFromColumn, desiredColumn) {
						ddls = g.appendColumnChange(ddls, currentTable.name, renameFromColumn.name,
							g.alterTable(desired.table.name, alterColumnTypeAction{column: g.withKeptCollation(*renameFromColumn, desiredColumn)}))
					}

					changesNotNull := !g.isPrimaryKey(*renameFromColumn, currentTable)
					if changesNotNull && g.notNull(*renameFromColumn) && !g.notNull(desiredColumn) {
						ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: false}))
					}
					// Only the new expression may give the nulls, or the lack of them, that NOT NULL is changed for
					ddls = g.appendGeneratedColumnExpression(ddls, &currentTable, &desired.table, renameFromColumn, &desiredColumn)
					if changesNotNull && !g.notNull(*renameFromColumn) && g.notNull(desiredColumn) {
						ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: true}))
					}

					// A change of IDENTITY is left to the next run, and it has to come before the default
					if renameFromColumn.identity == nil && desiredColumn.identity == nil && !g.areSameDefaultValue(renameFromColumn.defaultDef, desiredColumn.defaultDef, desiredColumn.typeName) {
						action, err := g.alterColumnDefault(desiredColumn.name, desiredColumn.defaultDef)
						if err != nil {
							return ddls, nil, err
						}
						ddls = append(ddls, g.alterTable(desired.table.name, action))
					}
				case GeneratorModeMysql:
					// MySQL uses CHANGE COLUMN for rename
					action, err := g.changeColumn(renameFromColumn.name, desiredColumn, true, columnPosition{})
					if err != nil {
						return ddls, nil, err
					}
					ddls = append(ddls, g.alterTable(desired.table.name, action))
				case GeneratorModeMssql:
					// SQL Server uses sp_rename
					ddls = append(ddls, spRenameStatement{d: g.dialect, table: desired.table.name, object: renameFromColumn.name.Name, newName: desiredColumn.name.Name, kind: "COLUMN"})
					schema := desired.table.name.Schema.Name
					if schema == "" {
						schema = g.defaultSchema
					}
					tableName := desired.table.name.Name

					// After renaming, check if type/constraints need to be changed
					// Skip if the column is part of the current primary key - the primary key handling logic
					// will properly handle foreign key dependencies
					if !g.isPrimaryKey(*renameFromColumn, currentTable) && (!g.haveSameDataType(*renameFromColumn, desiredColumn) ||
						!g.areSameDefaultValue(renameFromColumn.defaultDef, desiredColumn.defaultDef, desiredColumn.typeName) ||
						(g.notNull(*renameFromColumn) != g.notNull(desiredColumn))) {
						action, err := g.alterColumnDefinition(desiredColumn)
						if err != nil {
							return ddls, nil, err
						}
						// Use consistent table name format (without default schema prefix)
						alterName := QualifiedName{Name: tableName}
						if schema != "" && schema != g.defaultSchema {
							alterName.Schema = Ident{Name: schema, Quoted: true}
						}
						ddls = append(ddls, g.alterTable(alterName, action))
					}
				case GeneratorModeSQLite3:
					// For SQLite, when type needs to change:
					// 1. Add new column with new name and type
					// 2. Copy data from old column to new column
					// 3. Drop old column
					if !g.haveSameDataType(*renameFromColumn, desiredColumn) ||
						!g.areSameDefaultValue(renameFromColumn.defaultDef, desiredColumn.defaultDef, desiredColumn.typeName) ||
						(g.notNull(*renameFromColumn) != g.notNull(desiredColumn)) {

						action, err := g.addColumn(desiredColumn, true, columnPosition{})
						if err != nil {
							return ddls, nil, err
						}

						// 1. Add new column with desired name and definition
						ddls = append(ddls, g.alterTable(desired.table.name, action))

						// 2. Copy data from old column to new column
						ddls = append(ddls, rawStatement(fmt.Sprintf("UPDATE %s SET %s = %s",
							g.escapeTableName(&desired.table),
							g.escapeColumnName(&desiredColumn),
							g.escapeSQLIdent(renameFromColumn.name))))

						// 3. Drop the old column
						ddls = append(ddls, g.alterTable(desired.table.name, dropColumnAction{column: renameFromColumn.name}))
					} else {
						// Simple rename without type change
						ddls = append(ddls, g.alterTable(desired.table.name, renameColumnAction{from: renameFromColumn.name, to: desiredColumn.name}))
					}
				default:
					// Fallback to regular ADD for unsupported databases
					action, err := g.addColumn(desiredColumn, true, columnPosition{})
					if err != nil {
						return ddls, nil, err
					}
					ddls = append(ddls, g.alterTable(desired.table.name, action))
				}
			} else {
				// Regular column addition (not a rename)
				if g.mode == GeneratorModePostgres && desiredColumn.check != nil {
					plan := g.postgresCheckMatchPlan(&currentTable, &desired.table)
					if !g.postgresColumnCheckCanBeAddedInline(plan, &currentTable, &desired.table, desiredColumn.name) {
						desiredColumn.check = nil
					}
				}
				// Column not found, add column.
				var position columnPosition
				if g.mode == GeneratorModeMysql {
					position = mysqlColumnPosition(desiredColumns, desiredColumn.position)
				}
				action, err := g.addColumn(desiredColumn, true, position)
				if err != nil {
					return ddls, nil, err
				}
				ddls = append(ddls, g.alterTable(desired.table.name, action))
			}
		} else {
			// Change column data type or order as needed.
			switch g.mode {
			case GeneratorModeMysql:
				currentPos := currentColumn.position
				desiredPos := desiredColumn.position
				changeOrder := currentPos > desiredPos && currentPos-desiredPos > len(currentTable.columns)-len(desired.table.columns)

				// Change column type and orders, *except* AUTO_INCREMENT and UNIQUE KEY.
				if !g.haveSameColumnDefinition(*currentColumn, desiredColumn) || !g.areSameDefaultValue(currentColumn.defaultDef, desiredColumn.defaultDef, desiredColumn.typeName) || !g.areSameGenerated(currentColumn.generated, desiredColumn.generated) || changeOrder {
					// MySQL has limitations (Error 3106) with generated columns that require using
					// DROP COLUMN + ADD COLUMN instead of CHANGE COLUMN in these cases:
					// 1. Changing storage type (VIRTUAL <-> STORED)
					// 2. Converting regular column to generated column
					// 3. Converting generated column to regular column
					// For all other generated column modifications (expression changes, attribute changes, etc.),
					// CHANGE COLUMN works correctly and is more efficient than DROP+ADD.
					useDropAdd := false
					if desiredColumn.generated != nil && currentColumn.generated != nil {
						// Both columns are generated - check if storage type is changing
						if desiredColumn.generated.generatedType != currentColumn.generated.generatedType {
							useDropAdd = true
						}
					} else if (desiredColumn.generated == nil) != (currentColumn.generated == nil) {
						// One column is generated and the other is not - MySQL requires DROP+ADD
						useDropAdd = true
					}

					if useDropAdd {
						action, err := g.addColumn(desiredColumn, false, mysqlColumnPosition(desiredColumns, desiredColumn.position))
						if err != nil {
							return ddls, nil, err
						}
						ddls = append(ddls,
							g.alterTable(desired.table.name, dropColumnAction{column: currentColumn.name}),
							g.alterTable(desired.table.name, action),
						)
					} else {
						var position columnPosition
						if changeOrder {
							position = mysqlColumnPosition(desiredColumns, desiredColumn.position)
						}
						action, err := g.changeColumn(currentColumn.name, desiredColumn, false, position)
						if err != nil {
							return ddls, nil, err
						}
						ddls = append(ddls, g.alterTable(desired.table.name, action))
					}
				}

				// Add UNIQUE KEY. TODO: Probably it should be just normalized to an index after the parser phase.
				currentIndex := g.findIndexByName(currentTable.indexes, desiredColumn.name)
				if desiredColumn.keyOption.isUnique() && !currentColumn.keyOption.isUnique() && currentIndex == nil { // TODO: deal with a case that the index is not a UNIQUE KEY.
					ddls = append(ddls, g.alterTable(desired.table.name, addColumnUniqueKeyAction{column: desiredColumn.name}))
				}
			case GeneratorModePostgres:
				alignedColumn, alignedDesired, sequence := g.alignSerial(desired.table.name, *currentColumn, desiredColumn)
				currentColumn, desiredColumn = &alignedColumn, alignedDesired
				slog.Debug("Comparing column types",
					"table", desired.table.name.RawString(),
					"column", currentColumn.name.Name,
					"currentTypeName", currentColumn.typeName,
					"currentTypeIdent", currentColumn.typeIdent,
					"desiredTypeName", desiredColumn.typeName,
					"desiredTypeIdent", desiredColumn.typeIdent)
				// enumTypeChange is true when the type change involves an enum on
				// either side. In that case the column default must be re-applied
				// around the ALTER (see classifyEnumTypeChange's docstring).
				var enumTypeChange bool
				if !g.haveSameDataType(*currentColumn, desiredColumn) || !g.haveSameColumnCollation(*currentColumn, desiredColumn) {
					// Serial types require changing both column type and sequence type
					if isPostgresSerialType(currentColumn.typeName) && isPostgresSerialType(desiredColumn.typeName) {
						ddls = g.appendSerialTypeChange(ddls, &currentTable, *currentColumn, desired.table.name, desiredColumn, sequence)
					} else {
						usingClause, enumInvolved := g.classifyEnumTypeChange(*currentColumn, desiredColumn)
						enumTypeChange = enumInvolved
						if enumTypeChange && currentColumn.defaultDef != nil {
							ddls = append(ddls, g.alterTable(desired.table.name, alterColumnDefaultAction{column: desiredColumn.name}))
						}
						// Change type - use desiredColumn for escaping to match user's quote style
						ddls = g.appendColumnChange(ddls, currentTable.name, currentColumn.name,
							g.alterTable(desired.table.name, alterColumnTypeAction{column: g.withKeptCollation(*currentColumn, desiredColumn), using: usingClause}))
					}
				}

				// Handle IDENTITY and NOT NULL in the correct order for PostgreSQL:
				// - When adding IDENTITY: must SET NOT NULL first (IDENTITY requires NOT NULL)
				// - When removing IDENTITY: must DROP IDENTITY first (can't drop NOT NULL from IDENTITY column)
				addingIdentity := currentColumn.identity == nil && desiredColumn.identity != nil
				removingIdentity := currentColumn.identity != nil && desiredColumn.identity == nil

				// Step 1: When removing IDENTITY, drop it first
				if removingIdentity {
					ddls = append(ddls, g.alterTable(currentTable.name, dropIdentityAction{column: currentColumn.name}))
				}

				// Step 2: When adding IDENTITY, set NOT NULL first if needed
				if addingIdentity && !g.isPrimaryKey(*currentColumn, currentTable) && !g.notNull(*currentColumn) {
					ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: true}))
				}

				// Step 3: Add or modify IDENTITY
				if addingIdentity {
					ddls = append(ddls, g.alterTable(desired.table.name, addIdentityAction{column: desiredColumn.name, behavior: desiredColumn.identity.behavior, sequence: desiredColumn.sequence}))
				} else if currentColumn.identity != nil && desiredColumn.identity != nil && !areSameIdentityDefinition(currentColumn.identity, desiredColumn.identity) {
					// Modify existing IDENTITY (not adding or removing)
					ddls = append(ddls, g.alterTable(desired.table.name, setIdentityAction{column: desiredColumn.name, behavior: desiredColumn.identity.behavior}))
				}

				// Step 4: Handle NOT NULL changes unrelated to IDENTITY
				changesNotNull := !addingIdentity && !removingIdentity && !g.isPrimaryKey(*currentColumn, currentTable)
				if changesNotNull && g.notNull(*currentColumn) && !g.notNull(desiredColumn) {
					ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: false}))
				}
				ddls = g.appendGeneratedColumnExpression(ddls, &currentTable, &desired.table, currentColumn, &desiredColumn)
				if changesNotNull && !g.notNull(*currentColumn) && g.notNull(desiredColumn) {
					ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: true}))
				}

				// Step 5: After removing IDENTITY, drop NOT NULL if needed
				if removingIdentity && !g.isPrimaryKey(*currentColumn, currentTable) && g.notNull(*currentColumn) && !g.notNull(desiredColumn) {
					ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: false}))
				}

				// default
				if enumTypeChange {
					// The default was already dropped (if present) before the ALTER
					// COLUMN TYPE above; re-apply the desired default in the new type.
					if desiredColumn.defaultDef != nil {
						action, err := g.alterColumnDefault(desiredColumn.name, desiredColumn.defaultDef)
						if err != nil {
							return ddls, nil, err
						}
						ddls = append(ddls, g.alterTable(desired.table.name, action))
					}
				} else if !g.areSameDefaultValue(currentColumn.defaultDef, desiredColumn.defaultDef, desiredColumn.typeName) {
					// A nil default drops it.
					action, err := g.alterColumnDefault(desiredColumn.name, desiredColumn.defaultDef)
					if err != nil {
						return ddls, nil, err
					}
					ddls = append(ddls, g.alterTable(desired.table.name, action))
				}

				// TODO: support adding a column's `references`
			case GeneratorModeMssql:
				// Skip if the column is part of the current primary key - the primary key handling logic
				// will properly handle foreign key dependencies when the PK changes
				if !g.haveSameColumnDefinition(*currentColumn, desiredColumn) && !g.isPrimaryKey(*currentColumn, currentTable) {
					// Change column definition
					action, err := g.alterColumnDefinition(desiredColumn)
					if err != nil {
						return ddls, nil, err
					}
					ddls = append(ddls, g.alterTable(desired.table.name, action))
				}

				if !g.areSameCheckDefinition(currentColumn.check, desiredColumn.check) {
					// For MSSQL, column-level CHECKs might actually be table-level CHECKs that MSSQL converted
					// Check if the current column-level CHECK matches a table-level CHECK in desired
					skipDrop := false
					if currentColumn.check != nil && desiredColumn.check == nil {
						// Current has column-level CHECK, desired doesn't
						// Check if it matches a table-level CHECK in desired
						if g.findCheckConstraintByName(desired.table.checks, currentColumn.check.constraintName) != nil ||
							g.findCheckConstraintByDefinitionInList(desired.table.checks, currentColumn.check) != nil {
							// This column-level CHECK is actually a table-level CHECK
							// It will be handled in the table-level CHECK processing
							skipDrop = true
						}
					}

					if !skipDrop {
						tableName := desired.table.name.Name.Name
						columnNameForCheck := desiredColumn.name.Name
						constraintNameIdent := buildMssqlCheckConstraintName(tableName, columnNameForCheck)
						if currentColumn.check != nil {
							currentConstraintNameIdent := currentColumn.check.constraintName
							if currentConstraintNameIdent.IsEmpty() {
								currentConstraintNameIdent = Ident{Name: currentColumn.check.constraintName.Name, Quoted: false}
							}
							ddls = append(ddls, g.alterTable(desired.table.name, dropConstraintAction{name: currentConstraintNameIdent}))
						}
						if desiredColumn.check != nil {
							desiredConstraintNameIdent := desiredColumn.check.constraintName
							if desiredConstraintNameIdent.IsEmpty() {
								desiredConstraintNameIdent = constraintNameIdent
							}
							ddls = append(ddls, g.alterTable(desired.table.name, addCheckAction{
								name:              desiredConstraintNameIdent,
								expr:              desiredColumn.check.definition,
								notForReplication: desiredColumn.check.notForReplication,
							}))
						}
					}
				}

				// IDENTITY
				if !areSameIdentityDefinition(currentColumn.identity, desiredColumn.identity) {
					if currentColumn.identity != nil {
						// remove
						ddls = append(ddls, g.alterTable(currentTable.name, dropColumnAction{column: currentColumn.name}))
					}
					if desiredColumn.identity != nil {
						action, err := g.addColumn(desiredColumn, true, columnPosition{})
						if err != nil {
							return ddls, nil, err
						}
						ddls = append(ddls, g.alterTable(desired.table.name, action))
					}
				}

				// DEFAULT
				if !g.areSameDefaultValue(currentColumn.defaultDef, desiredColumn.defaultDef, desiredColumn.typeName) {
					if currentColumn.defaultDef != nil {
						// drop
						ddls = append(ddls, g.alterTable(currentTable.name, dropConstraintAction{name: currentColumn.defaultDef.constraintName}))
					}
					if desiredColumn.defaultDef != nil {
						// set
						action, err := g.addDefaultConstraint(desiredColumn.defaultDef.constraintName, *desiredColumn.defaultDef, currentColumn.name)
						if err != nil {
							return ddls, nil, err
						}
						ddls = append(ddls, g.alterTable(currentTable.name, action))
					}
				}
			default:
			}
		}
	}
	if g.mode == GeneratorModePostgres {
		ddls = append(ddls, g.generateDDLsForStatisticsTargets(&currentTable, desired.table.name)...)

		checkDDLs, err := g.generatePostgresCheckDDLs(&currentTable, &desired.table)
		if err != nil {
			return nil, nil, err
		}
		ddls = append(ddls, checkDDLs...)
	}

	currentPrimaryKey := currentTable.PrimaryKey()
	desiredPrimaryKey := desired.table.PrimaryKey()
	// Aurora DSQL forces a clustered primary key that implicitly includes every other column.
	if g.config.ClusteredPrimaryKey && currentPrimaryKey != nil && desiredPrimaryKey != nil && len(desiredPrimaryKey.included) == 0 {
		withoutIncluded := *currentPrimaryKey
		withoutIncluded.included = nil
		currentPrimaryKey = &withoutIncluded
	}

	primaryKeysChanged := !g.areSamePrimaryKeys(currentTable.columns, currentPrimaryKey, desiredPrimaryKey)

	// Remove old AUTO_INCREMENT/AUTO_RANDOM from deleted column before deleting key (primary or not)
	// and if primary key changed
	if g.mode == GeneratorModeMysql {
		for _, currentColumn := range currentTable.columns {
			desiredColumn := g.findColumnByName(desired.table.columns, currentColumn.name)
			needsChange := false
			if currentColumn.autoIncrement && (primaryKeysChanged || desiredColumn == nil || !desiredColumn.autoIncrement) {
				currentColumn.autoIncrement = false
				needsChange = true
			}
			if currentColumn.autoRandom && (primaryKeysChanged || desiredColumn == nil || !desiredColumn.autoRandom) {
				currentColumn.autoRandom = false
				currentColumn.autoRandomShardBits = 0
				currentColumn.autoRandomRange = 0
				needsChange = true
			}
			if needsChange {
				action, err := g.changeColumn(currentColumn.name, *currentColumn, false, columnPosition{})
				if err != nil {
					return ddls, nil, err
				}
				ddls = append(ddls, g.alterTable(currentTable.name, action))
			}
		}
	}

	// Examine primary key
	if primaryKeysChanged {
		// Check if there are foreign keys referencing this table's primary key
		referencingFKs := g.findForeignKeysReferencingTable(desired.table.name)

		var dropFKDDLs []statement
		var recreateFKDDLs []statement

		// If there are foreign keys referencing this table,
		// we need to drop them first before modifying the primary key
		if len(referencingFKs) > 0 {
			// Track dropped FKs to avoid duplicates using normalized names for case-insensitive comparison
			droppedFKs := make(map[string]bool)
			for _, refFK := range referencingFKs {
				// Create a unique key for this FK using normalized names
				normalizedTableName := normalizeNameKey(refFK.tableName, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
				normalizedConstraintName := normalizeIdentKey(refFK.foreignKey.constraintName, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
				fkKey := normalizedTableName + ":" + normalizedConstraintName
				if droppedFKs[fkKey] {
					continue // Already processed this FK
				}
				droppedFKs[fkKey] = true

				switch g.mode {
				case GeneratorModeMysql:
					dropFKDDLs = append(dropFKDDLs, g.alterTable(refFK.tableName, dropForeignKeyAction{name: refFK.foreignKey.constraintName}))
				case GeneratorModePostgres, GeneratorModeMssql:
					dropFKDDLs = append(dropFKDDLs, g.alterTable(refFK.tableName, dropConstraintAction{name: refFK.foreignKey.constraintName}))
				}

				// Update the current state to reflect that we've dropped this FK
				// This prevents duplicate FK creation when processing the referencing table
				for _, table := range g.currentTables {
					if g.qualifiedNamesEqual(table.name, refFK.tableName) {
						// Remove the FK from the current table's FK list
						newFKs := []ForeignKey{}
						for _, fk := range table.foreignKeys {
							if !g.identsEqual(fk.constraintName, refFK.foreignKey.constraintName) {
								newFKs = append(newFKs, fk)
							}
						}
						table.foreignKeys = newFKs
						break
					}
				}

				// Also drop the index if it exists (MySQL creates implicit indexes for FKs)
				// PostgreSQL and SQL Server don't create implicit indexes for FKs
				if g.mode == GeneratorModeMysql {
					dropFKDDLs = append(dropFKDDLs, g.alterTable(refFK.tableName, dropIndexAction{name: refFK.foreignKey.constraintName}))
				}

				// Look for the corresponding desired foreign key to get updated columns
				// We need to find the desired table that references our table
				var desiredFK *ForeignKey
				var desiredTableExists bool
				for _, desiredTable := range g.desiredTables {
					if g.qualifiedNamesEqual(desiredTable.name, refFK.tableName) {
						desiredTableExists = true
						desiredFK = g.findForeignKeyByName(desiredTable.foreignKeys, refFK.foreignKey.constraintName)
						break
					}
				}

				// Only recreate the foreign key if:
				// 1. The referencing table exists in the desired schema, AND
				// 2. The foreign key exists in the desired schema
				if desiredTableExists && desiredFK != nil {
					recreateFKDDLs = append(recreateFKDDLs, g.alterTable(refFK.tableName, addForeignKeyAction{foreignKey: *desiredFK}))
					// Mark this FK as globally handled so we don't add it again in normal FK processing
					// Use normalized names for case-insensitive deduplication
					normalizedTableName := normalizeNameKey(refFK.tableName, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
					normalizedConstraintName := normalizeIdentKey(desiredFK.constraintName, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
					g.handledForeignKeys[normalizedTableName+":"+normalizedConstraintName] = true
				}
				// If the table doesn't exist in desired schema or the FK doesn't exist,
				// we don't recreate it (it will be dropped with the table)
			}

			// Add the DROP FK statements before we modify the primary key
			ddls = append(ddls, dropFKDDLs...)
		}

		if currentPrimaryKey != nil {
			switch g.mode {
			case GeneratorModeMysql:
				ddls = append(ddls, g.alterTable(desired.table.name, dropPrimaryKeyAction{}))
			case GeneratorModePostgres, GeneratorModeMssql:
				ddls = append(ddls, g.alterTable(desired.table.name, dropConstraintAction{name: currentPrimaryKey.name}))
			default:
			}

			// When dropping PRIMARY KEY, also drop implicit NOT NULL if the column should be nullable
			// PRIMARY KEY implicitly adds NOT NULL, so we need to remove it when reverting
			for _, pkCol := range currentPrimaryKey.columns {
				// Extract column name from the index column expression
				if colName, ok := pkCol.columnExpr.(*parser.ColName); ok {
					// Find the column in the desired table to check if it should be nullable
					desiredColumn := g.findColumnByName(desired.table.columns, colName.Name)
					if desiredColumn != nil && (desiredColumn.notNull == nil || !*desiredColumn.notNull) {
						// Column should be nullable, remove the implicit NOT NULL
						switch g.mode {
						case GeneratorModeMysql:
							// MySQL doesn't support ALTER COLUMN ... DROP NOT NULL
							// Instead, we use CHANGE COLUMN with the full column definition
							action, err := g.changeColumn(desiredColumn.name, *desiredColumn, true, columnPosition{})
							if err != nil {
								return ddls, nil, err
							}
							ddls = append(ddls, g.alterTable(desired.table.name, action))
						case GeneratorModeMssql:
							// MSSQL doesn't support ALTER COLUMN ... DROP NOT NULL either
							// Instead, we use ALTER COLUMN with the full column definition
							action, err := g.alterColumnDefinition(*desiredColumn)
							if err != nil {
								return ddls, nil, err
							}
							ddls = append(ddls, g.alterTable(desired.table.name, action))
						case GeneratorModePostgres:
							ddls = append(ddls, g.alterTable(desired.table.name, alterColumnNotNullAction{column: desiredColumn.name, notNull: false}))
						}
					}
				}
			}
		}
		if desiredPrimaryKey != nil {
			ddls = append(ddls, g.generateAddIndex(desired.table.name, *desiredPrimaryKey))
		}

		// Store the FK recreation DDLs to be added at the end
		if len(recreateFKDDLs) > 0 {
			fkRecreationDDLs = append(fkRecreationDDLs, recreateFKDDLs...)
		}
	}

	// Examine each index
	for i, desiredIndex := range desired.table.indexes {
		if desiredIndex.primary {
			continue
		}

		if indexPlan != nil && desiredIndex.name.IsEmpty() {
			if matched := g.claimPostgresIndex(indexPlan, desiredIndex); matched != nil {
				mergedIndexes[i].name = matched.name
			} else {
				ddls = append(ddls, g.generateAddIndex(desired.table.name, desiredIndex))
			}
		} else if currentIndex := g.findIndexByName(currentTable.indexes, desiredIndex.name); currentIndex != nil {
			// Drop and add index as needed.
			if !g.areSameIndexes(currentTable.columns, *currentIndex, desiredIndex) {
				ddls, _ = g.appendRecreateStatements(ddls, recreate{statements: []statement{
					g.generateDropIndex(desired.table.name, desiredIndex.name, desiredIndex.constraint),
					g.generateAddIndex(desired.table.name, desiredIndex),
				}})
			}
		} else {
			// Check if this is a renamed index
			var renameFromIndex *Index
			if !desiredIndex.renamedFrom.IsEmpty() {
				renameFromIndex = g.findIndexByName(currentTable.indexes, desiredIndex.renamedFrom)
			}

			if renameFromIndex != nil {
				if g.areSameIndexes(currentTable.columns, *renameFromIndex, desiredIndex) {
					renameDDLs := g.generateRenameIndex(desired.table.name, renameFromIndex.name, desiredIndex.name, &desiredIndex)
					ddls = append(ddls, renameDDLs...)
				} else {
					// See generateDDLsForCreateIndex: a changed definition cannot be renamed into place.
					ddls, _ = g.appendRecreateStatements(ddls, recreate{statements: []statement{
						g.generateDropIndex(desired.table.name, renameFromIndex.name, renameFromIndex.constraint),
						g.generateAddIndex(desired.table.name, desiredIndex),
					}})
				}
			} else {
				// Index not found and not a rename, add index.
				ddls = append(ddls, g.generateAddIndex(desired.table.name, desiredIndex))
			}
		}
	}

	// Add new AUTO_INCREMENT/AUTO_RANDOM after adding index and primary key
	if g.mode == GeneratorModeMysql {
		for _, desiredColumn := range desired.table.columns {
			currentColumn := g.findColumnByName(currentTable.columns, desiredColumn.name)
			needsChange := false
			if desiredColumn.autoIncrement && (primaryKeysChanged || currentColumn == nil || !currentColumn.autoIncrement) {
				needsChange = true
			}
			if desiredColumn.autoRandom && (primaryKeysChanged || currentColumn == nil || !currentColumn.autoRandom) {
				needsChange = true
			}
			if needsChange {
				action, err := g.changeColumn(desiredColumn.name, *desiredColumn, false, columnPosition{})
				if err != nil {
					return ddls, nil, err
				}
				ddls = append(ddls, g.alterTable(currentTable.name, action))
			}
		}
	}

	// Examine each foreign key
	currentForeignKeys := slices.Clone(currentTable.foreignKeys)
	for _, add := range g.foreignKeysToSkippedTables {
		if g.qualifiedNamesEqual(add.tableName, desired.table.name) && !g.releasedForeignKeys[add] {
			currentForeignKeys = append(currentForeignKeys, add.foreignKey)
		}
	}
	for _, desiredForeignKey := range desired.table.foreignKeys {
		// Auto-generate constraint name if not specified
		constraintName := desiredForeignKey.constraintName
		var matchedCurrentFK *ForeignKey

		if constraintName.IsEmpty() && len(desiredForeignKey.indexColumns) > 0 && g.mode != GeneratorModeSQLite3 {
			// When desired FK has no explicit constraint name, first try to find
			// a matching FK in current state by columns. This handles the case where
			// databases auto-generate names (e.g., MySQL's "books_ibfk_1", PostgreSQL's
			// "table_column_fkey", or MSSQL's "FK__posts__user_id__...") but the user's
			// schema doesn't specify a name.
			matchedCurrentFK = g.findForeignKeyByColumns(currentForeignKeys, desiredForeignKey)
			if matchedCurrentFK != nil {
				// Use the existing constraint name from the current state
				constraintName = matchedCurrentFK.constraintName
			}

			// If no matching FK found in current state, generate a deterministic name.
			// PostgreSQL names it when the FK is added without one.
			if constraintName.IsEmpty() {
				tableName := desired.table.name.Name.Name
				// Use the first column name for the constraint name
				columnName := desiredForeignKey.indexColumns[0].Name
				switch g.mode {
				case GeneratorModeMysql:
					constraintName = buildMysqlForeignKeyNameIdent(tableName, columnName)
				case GeneratorModeMssql:
					constraintName = buildMssqlForeignKeyNameIdent(tableName, columnName)
				}
			}
		}

		// Create a modified ForeignKey with the generated constraint name if needed
		fkWithName := desiredForeignKey
		if desiredForeignKey.constraintName.IsEmpty() && !constraintName.IsEmpty() {
			fkWithName.constraintName = constraintName
		}

		// Use the matched FK from earlier if we found one, otherwise look up by name
		currentForeignKey := matchedCurrentFK
		if currentForeignKey == nil {
			currentForeignKey = g.findForeignKeyByName(currentForeignKeys, constraintName)
		}
		if currentForeignKey != nil {
			// Drop and add foreign key as needed.
			if !g.areSameForeignKeys(*currentForeignKey, fkWithName) {
				var drop alterTableAction
				switch g.mode {
				case GeneratorModeMysql:
					drop = dropForeignKeyAction{name: currentForeignKey.constraintName}
				case GeneratorModePostgres, GeneratorModeMssql:
					drop = dropConstraintAction{name: currentForeignKey.constraintName}
				default:
				}
				if drop != nil {
					ddls = append(ddls,
						g.alterTable(desired.table.name, drop),
						g.alterTable(desired.table.name, addForeignKeyAction{foreignKey: fkWithName}),
					)
				}
			}
		} else {
			// Foreign key not found, add foreign key.
			// But first check if we've already handled this FK during primary key changes
			normalizedTableName := normalizeNameKey(desired.table.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
			normalizedConstraintName := normalizeIdentKey(constraintName, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
			fkKey := normalizedTableName + ":" + normalizedConstraintName
			if !g.handledForeignKeys[fkKey] {
				ddls = append(ddls, g.alterTable(desired.table.name, addForeignKeyAction{foreignKey: fkWithName}))
			}
		}
	}

	// Examine each exclusion
	for _, desiredExclusion := range desired.table.exclusions {
		// Unnamed exclusions match by definition (PostgreSQL auto-names them); named ones by name.
		var currentExclusion *Exclusion
		if desiredExclusion.constraintName.IsEmpty() {
			if g.mode == GeneratorModePostgres {
				currentExclusion = g.findExclusionByDefinition(currentTable.exclusions, desiredExclusion)
			}
		} else {
			currentExclusion = g.findExclusionByName(currentTable.exclusions, desiredExclusion.constraintName)
		}

		if currentExclusion != nil {
			if !g.areSameExclusions(*currentExclusion, desiredExclusion) {
				ddls = append(ddls,
					g.alterTable(desired.table.name, dropConstraintAction{name: currentExclusion.constraintName}),
					g.alterTable(desired.table.name, addExclusionAction{exclusion: desiredExclusion}))
			}
		} else {
			// Exclusion not found, add exclusion.
			ddls = append(ddls, g.alterTable(desired.table.name, addExclusionAction{exclusion: desiredExclusion}))
		}
	}

	// Examine each check
	if g.mode != GeneratorModePostgres {
		for _, desiredCheck := range desired.table.checks {
			// First try to find by name
			currentCheck := g.findCheckConstraintInTable(&currentTable, desiredCheck.constraintName)

			// Also try to find by definition if not found by name.
			// This handles auto-generated constraint names for MySQL/MSSQL.
			if currentCheck == nil && (g.mode == GeneratorModeMysql || g.mode == GeneratorModeMssql) {
				currentCheck = g.findCheckConstraintByDefinition(&currentTable, &desiredCheck)
			}

			if currentCheck != nil {
				if !g.areSameCheckDefinition(currentCheck, &desiredCheck) {
					// Constraint exists but has different definition, need to replace it
					currentNameIdent := currentCheck.constraintName
					desiredNameIdent := desiredCheck.constraintName
					switch g.mode {
					case GeneratorModeMssql, GeneratorModeMysql:
						// DROP CONSTRAINT works on MySQL 8.0.16+, MariaDB 10.2+, TiDB,
						// and MSSQL. MariaDB does not accept DROP CHECK.
						ddls = append(ddls,
							g.alterTable(desired.table.name, dropConstraintAction{name: currentNameIdent}),
							g.alterTable(desired.table.name, addCheckAction{name: desiredNameIdent, expr: desiredCheck.definition}),
						)
					case GeneratorModeSQLite3:
						// SQLite does not support ALTER TABLE for CHECK constraints
						// Modifying CHECK constraints requires recreating the table, which is not supported
					}
				} else if currentCheck.constraintName.Name != desiredCheck.constraintName.Name {
					// Constraint exists with same definition but different name
					// Don't generate DDL for renaming - constraint names don't matter if the definition is the same
					// This handles cases where MSSQL auto-generates names like CK__table__column__hash
					// and sqldef auto-generates names like table_column_check
				}
			} else {
				// Constraint doesn't exist, add it
				desiredNameIdent := desiredCheck.constraintName
				ddls = append(ddls, g.alterTable(desired.table.name, addCheckAction{name: desiredNameIdent, expr: desiredCheck.definition}))
			}
		}
	}

	// Examine table comment
	if currentTable.options["comment"] != desired.table.options["comment"] {
		ddls = append(ddls, g.alterTable(desired.table.name, tableCommentAction{comment: desired.table.options["comment"]}))
	}

	// Examine TiDB table options
	if g.mode == GeneratorModeMysql {
		for _, opt := range tidbTableOptions {
			currentVal := currentTable.options[opt.key]
			desiredVal := desired.table.options[opt.key]
			if currentVal != desiredVal {
				if desiredVal == "" {
					desiredVal = opt.defaultValue
				}
				ddls = append(ddls, g.alterTable(desired.table.name, tableOptionAction{key: opt.key, value: desiredVal}))
			}
		}
	}

	// Examine PostgreSQL storage parameters (parseTable rejects them for other databases)
	var setParams, resetParams []string
	for key, value := range util.CanonicalMapIter(desired.table.storageParams) {
		if currentTable.storageParams[key] != value {
			setParams = append(setParams, key+" = "+value)
		}
	}
	for key := range util.CanonicalMapIter(currentTable.storageParams) {
		if _, ok := desired.table.storageParams[key]; !ok {
			resetParams = append(resetParams, key)
		}
	}
	if len(setParams) > 0 {
		ddls = append(ddls, g.alterTable(desired.table.name, setStorageParamsAction{params: setParams}))
	}
	if len(resetParams) > 0 {
		ddls = append(ddls, g.alterTable(desired.table.name, resetStorageParamsAction{params: resetParams}))
	}

	// Compare partitions (MySQL/MariaDB only)
	if g.mode == GeneratorModeMysql {
		partitionDDLs := g.generatePartitionDDLs(currentTable, desired.table)
		ddls = append(ddls, partitionDDLs...)
	}

	// Add FK recreation DDLs at the end (they will be executed after all table modifications)
	if len(fkRecreationDDLs) > 0 {
		ddls = append(ddls, fkRecreationDDLs...)
	}

	return ddls, mergedIndexes, nil
}

// generatePartitionDDLs compares partitions between current and desired tables
// and generates ADD PARTITION / DROP PARTITION statements
func (g *Generator) generatePartitionDDLs(currentTable Table, desiredTable Table) []statement {
	ddls := []statement{}

	// If neither has partitions, nothing to do
	if currentTable.partition == nil && desiredTable.partition == nil {
		return ddls
	}

	// If only current has partitions (desired removes all partitioning), we don't handle
	// removing partitioning entirely - that would require REMOVE PARTITIONING
	if desiredTable.partition == nil {
		return ddls
	}

	// If only desired has partitions, the table creation should handle it
	if currentTable.partition == nil {
		return ddls
	}

	// Both have partitions - compare partition definitions
	// Find partitions to add (in desired but not in current)
	for _, desiredPart := range desiredTable.partition.Definitions {
		found := false
		for _, currentPart := range currentTable.partition.Definitions {
			if g.identsEqual(desiredPart.Name, currentPart.Name) {
				found = true
				break
			}
		}
		if !found {
			ddls = append(ddls, g.alterTable(desiredTable.name, addPartitionAction{partition: desiredPart}))
		}
	}

	// Find partitions to drop (in current but not in desired)
	for _, currentPart := range currentTable.partition.Definitions {
		found := false
		for _, desiredPart := range desiredTable.partition.Definitions {
			if g.identsEqual(currentPart.Name, desiredPart.Name) {
				found = true
				break
			}
		}
		if !found {
			ddls = append(ddls, g.alterTable(desiredTable.name, dropPartitionAction{name: currentPart.Name.Name}))
		}
	}

	return ddls
}

// escapePartitionName quotes a partition name only if it needs quoting.
// MySQL/MariaDB partition names need quoting if they contain spaces or special characters.
func (d dialect) escapePartitionName(name string) string {
	if database.NeedsQuoting(name) {
		return d.forceEscapeSQLName(name)
	}
	return name
}

// formatExprs formats parser.Exprs for use in DDL statements
func (d dialect) formatExprs(exprs parser.Exprs) string {
	parts := make([]string, len(exprs))
	for i, expr := range exprs {
		parts[i] = parser.String(expr)
	}
	return strings.Join(parts, ", ")
}

// Shared by `CREATE INDEX` and `ALTER TABLE ADD INDEX`.
// This manages `g.currentTables` unlike `generateDDLsForCreateTable`...
func (g *Generator) generateDDLsForCreateIndex(tableName QualifiedName, desiredIndex Index, input DDL) ([]statement, error) {
	var indexDDL statement
	hasSettings := slices.ContainsFunc(g.releasedLateDependents, func(late lateDependent) bool { return g.isLateDependentOf(late, tableName, desiredIndex) })
	concurrently := g.config.CreateIndexConcurrently && !hasSettings
	switch input := input.(type) {
	case *CreateIndex:
		// For CREATE INDEX, handle statement regeneration based on mode
		if g.mode == GeneratorModePostgres && !g.legacyIgnoreQuotes {
			// Quote-aware mode: always regenerate to ensure proper schema qualification and quoting
			desiredIndex.concurrently = concurrently || desiredIndex.concurrently && !hasSettings
			indexDDL = createIndexStatement{d: g.dialect, table: tableName, index: desiredIndex}
		} else {
			createIndex := input.statement
			if hasSettings && desiredIndex.concurrently {
				createIndex = removeConcurrentlyFromCreateIndex(createIndex)
				desiredIndex.concurrently = false
			} else if g.mode == GeneratorModePostgres && concurrently && !desiredIndex.concurrently {
				// Legacy mode with CONCURRENTLY config: insert CONCURRENTLY into original statement
				// This preserves the original formatting while adding the keyword
				createIndex = insertConcurrentlyIntoCreateIndex(createIndex)
				desiredIndex.concurrently = true
			}
			// Otherwise: use the original statement as-is
			indexDDL = inputStatement{statement: createIndex}
		}
	default:
		indexDDL = g.inputAlterTable(input)
	}

	ddls := []statement{}

	currentTable := g.findTableByName(g.currentTables, tableName)
	if currentTable == nil { // Views or non-existent tables
		currentView := g.findViewByName(g.currentViews, tableName)
		if currentView != nil {
			if g.mode == GeneratorModePostgres {
				// Built before this statement changes currentView.indexes, even for a named index.
				desiredView := g.findViewByName(g.desiredViews, tableName)
				plan := g.postgresIndexMatchPlan(currentView.name, nil, currentView.indexes, desiredView.indexes)
				if desiredIndex.name.IsEmpty() {
					if g.claimPostgresIndex(plan, desiredIndex) == nil {
						ddls = append(ddls, indexDDL)
						currentView.indexes = append(currentView.indexes, desiredIndex)
					}
					return ddls, nil
				}
			}
			currentIndex := g.findIndexByName(currentView.indexes, desiredIndex.name)
			if currentIndex == nil {
				// Index not found, add index.
				ddls = append(ddls, indexDDL)
				currentView.indexes = append(currentView.indexes, desiredIndex)
			} else if !g.areSameIndexes(nil, *currentIndex, desiredIndex) {
				// An index on a materialized view is changed the same way as one on a table.
				var recreated bool
				ddls, recreated = g.appendRecreateStatements(ddls, recreate{statements: []statement{
					g.generateDropIndex(tableName, currentIndex.name, currentIndex.constraint),
					indexDDL,
				}})
				if recreated {
					currentView.indexes = g.replaceIndex(currentView.indexes, desiredIndex.name, desiredIndex)
				} else {
					g.trackHeldBackIndex(tableName, desiredIndex.name)
				}
			}
		} else {
			// Check if the view exists in desired views (might be created in the same migration)
			desiredView := g.findViewByName(g.desiredViews, tableName)
			if desiredView != nil {
				// View will be created, add the index
				ddls = append(ddls, indexDDL)
				desiredView.indexes = append(desiredView.indexes, desiredIndex)
			} else {
				// Check if it's a desired table that hasn't been created yet
				desiredTable := g.findTableByName(g.desiredTables, tableName)
				if desiredTable != nil {
					// Table will be created, add the index
					ddls = append(ddls, indexDDL)
					desiredTable.indexes = append(desiredTable.indexes, desiredIndex)
				} else {
					// Creating index on non-existent table/view, just add the statement
					ddls = append(ddls, indexDDL)
				}
			}
		}
		return ddls, nil
	}

	var plan *postgresIndexMatchPlan
	if g.mode == GeneratorModePostgres {
		// Built before this statement changes currentTable.indexes, even for a named index.
		plan = g.postgresTableIndexPlan(currentTable)
	}

	if plan != nil && desiredIndex.name.IsEmpty() {
		if matched := g.claimPostgresIndex(plan, desiredIndex); matched != nil {
			desiredIndex.name = matched.name
		} else {
			ddls = append(ddls, indexDDL)
			currentTable.indexes = append(currentTable.indexes, desiredIndex)
		}
	} else if currentIndex := g.findIndexByName(currentTable.indexes, desiredIndex.name); currentIndex == nil {
		// Check if this is a renamed index
		var renameFromIndex *Index
		if !desiredIndex.renamedFrom.IsEmpty() {
			renameFromIndex = g.findIndexByName(currentTable.indexes, desiredIndex.renamedFrom)
		}

		if renameFromIndex != nil {
			renamed := true
			if g.areSameIndexes(currentTable.columns, *renameFromIndex, desiredIndex) {
				renameDDLs := g.generateRenameIndex(currentTable.name, renameFromIndex.name, desiredIndex.name, &desiredIndex)
				ddls = append(ddls, renameDDLs...)
			} else {
				// A changed definition has to be rebuilt anyway, so there is nothing for the
				// rename to preserve.
				ddls, renamed = g.appendRecreateStatements(ddls, recreate{statements: []statement{
					g.generateDropIndex(currentTable.name, renameFromIndex.name, renameFromIndex.constraint),
					indexDDL,
				}})
			}
			if renamed {
				// PostgreSQL automatically transfers comments when renaming indexes
				g.trackDroppedIndex(currentTable.name, *renameFromIndex)
				currentTable.indexes = g.replaceIndex(currentTable.indexes, renameFromIndex.name, desiredIndex)
			} else {
				g.trackHeldBackIndex(currentTable.name, renameFromIndex.name)
				g.trackHeldBackIndex(currentTable.name, desiredIndex.name)
			}
		} else {
			// Index not found and not a rename, add index.
			ddls = append(ddls, indexDDL)
			currentTable.indexes = append(currentTable.indexes, desiredIndex)
		}
	} else {
		// Index found. If it's different, drop and add index.
		if !g.areSameIndexes(currentTable.columns, *currentIndex, desiredIndex) {
			var recreated bool
			ddls, recreated = g.appendRecreateStatements(ddls, recreate{statements: []statement{
				g.generateDropIndex(currentTable.name, currentIndex.name, currentIndex.constraint),
				indexDDL,
			}})
			if recreated {
				// simulate index change. TODO: use []*Index in table and destructively modify it
				currentTable.indexes = g.replaceIndex(currentTable.indexes, desiredIndex.name, desiredIndex)
			} else {
				g.trackHeldBackIndex(currentTable.name, desiredIndex.name)
			}
		}
	}

	desiredTable := g.findTableByName(g.desiredTables, tableName)
	if desiredTable != nil {
		desiredTable.indexes = append(desiredTable.indexes, desiredIndex)
	}

	return ddls, nil
}

func (g *Generator) generateDDLsForAddForeignKey(tableName QualifiedName, desiredForeignKey ForeignKey, input *AddForeignKey) ([]statement, error) {
	var ddls []statement

	// Unnamed foreign key: match the server-named one by columns.
	findForeignKey := func(foreignKeys []ForeignKey) *ForeignKey {
		if g.mode == GeneratorModePostgres && desiredForeignKey.constraintName.IsEmpty() {
			return g.findForeignKeyByColumns(foreignKeys, desiredForeignKey)
		}
		return g.findForeignKeyByName(foreignKeys, desiredForeignKey.constraintName)
	}

	currentTable := g.findTableByName(g.currentTables, tableName)
	currentForeignKey := findForeignKey(currentTable.foreignKeys)
	if currentForeignKey == nil {
		// Foreign Key not found, add foreign key
		ddls = append(ddls, g.inputAlterTable(input))
		currentTable.foreignKeys = append(currentTable.foreignKeys, desiredForeignKey)
	} else {
		// Foreign key found, If it's different, drop and add or alter foreign key.
		if !g.areSameForeignKeys(*currentForeignKey, desiredForeignKey) {
			ddls = append(ddls, g.alterTable(currentTable.name, dropConstraintAction{name: currentForeignKey.constraintName}))
			ddls = append(ddls, g.inputAlterTable(input))
		}
	}

	// Examine indexes in desiredTable to delete obsoleted indexes later
	desiredTable := g.findTableByName(g.desiredTables, tableName)
	// Only add to desiredTable.foreignKeys if it doesn't already exist (it may have been pre-populated from aggregation)
	if findForeignKey(desiredTable.foreignKeys) == nil {
		desiredTable.foreignKeys = append(desiredTable.foreignKeys, desiredForeignKey)
	}

	return ddls, nil
}

func (g *Generator) generateDDLsForAddExclusion(tableName QualifiedName, desiredExclusion Exclusion, input *AddExclusion) ([]statement, error) {
	var ddls []statement

	currentTable := g.findTableByName(g.currentTables, tableName)
	currentExclusion := g.findExclusionByName(currentTable.exclusions, desiredExclusion.constraintName)
	// Unnamed exclusion: match the server-named one by definition.
	if currentExclusion == nil && g.mode == GeneratorModePostgres && desiredExclusion.constraintName.IsEmpty() {
		currentExclusion = g.findExclusionByDefinition(currentTable.exclusions, desiredExclusion)
	}
	if currentExclusion == nil {
		// Exclusion not found, add exclusion
		ddls = append(ddls, g.inputAlterTable(input))
		currentTable.exclusions = append(currentTable.exclusions, desiredExclusion)
	} else {
		// Exclusion key found, If it's different, drop and add or alter exclusion.
		if !g.areSameExclusions(*currentExclusion, desiredExclusion) {
			ddls = append(ddls, g.alterTable(currentTable.name, dropConstraintAction{name: currentExclusion.constraintName}))
			ddls = append(ddls, g.inputAlterTable(input))
		}
	}

	// Examine indexes in desiredTable to delete obsoleted indexes later
	desiredTable := g.findTableByName(g.desiredTables, tableName)
	// Only add to desiredTable.exclusions if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findExclusionByName(desiredTable.exclusions, desiredExclusion.constraintName) == nil {
		desiredTable.exclusions = append(desiredTable.exclusions, desiredExclusion)
	}

	return ddls, nil
}

func (g *Generator) generateDDLsForCreatePolicy(tableName QualifiedName, desiredPolicy Policy, action string, input string) ([]statement, error) {
	var ddls []statement
	tableNameStr := tableName.RawString()

	currentTable := g.findTableByName(g.currentTables, tableName)
	if currentTable == nil {
		return nil, fmt.Errorf("%s is performed for inexistent table '%s': '%s'", action, tableNameStr, input)
	}

	currentPolicy := g.findPolicyByName(currentTable.policies, desiredPolicy.name)
	if currentPolicy == nil {
		// Policy not found, add policy.
		ddls = append(ddls, inputStatement{statement: input})
		currentTable.policies = append(currentTable.policies, desiredPolicy)
	} else {
		// policy found. If it's different, drop and add or alter policy.
		if !g.areSamePolicies(*currentPolicy, desiredPolicy) {
			ddls, _ = g.appendRecreateStatements(ddls, recreate{statements: []statement{
				dropPolicyStatement{d: g.dialect, name: currentPolicy.name, table: currentTable.name},
				inputStatement{statement: input},
			}})
		}
	}

	// Examine policies in desiredTable to delete obsoleted policies later
	desiredTable := g.findTableByName(g.desiredTables, tableName)
	if desiredTable == nil {
		return nil, fmt.Errorf("%s is performed before create table '%s': '%s'", action, tableNameStr, input)
	}
	// Only add to desiredTable.policies if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findPolicyByName(desiredTable.policies, desiredPolicy.name) == nil {
		desiredTable.policies = append(desiredTable.policies, desiredPolicy)
	}

	return ddls, nil
}

// generateDDLsForStatisticsTargets brings the statistics targets of the columns to the ones
// declared for the desired table. current is nil for a table that is being created.
func (g *Generator) generateDDLsForStatisticsTargets(current *Table, desiredName QualifiedName) []statement {
	if g.mode != GeneratorModePostgres {
		return nil
	}
	desired := g.findTableByName(g.desiredTables, desiredName)
	var ddls []statement
	for _, desiredColumn := range getSortedColumns(desired.columns) {
		currentTarget := defaultStatisticsTarget
		if current != nil {
			// PostgreSQL keeps the target of a column through RENAME COLUMN.
			if currentColumn := g.currentColumn(current, desiredColumn); currentColumn != nil {
				currentTarget = currentColumn.statisticsTargetValue()
			}
		}
		if desiredTarget := desiredColumn.statisticsTargetValue(); desiredTarget != currentTarget {
			ddls = append(ddls, setColumnStatisticsStatement{d: g.dialect, table: desired.name, column: desiredColumn.name, target: desiredTarget})
		}
	}
	return ddls
}

func (g *Generator) generateDDLsForSetRowLevelSecurity(desired *SetRowLevelSecurity) ([]statement, error) {
	var ddls []statement

	currentTable := g.findTableByName(g.currentTables, desired.tableName)
	if currentTable == nil {
		return nil, fmt.Errorf("ALTER TABLE ... ROW LEVEL SECURITY is performed for inexistent table '%s': '%s'", desired.tableName.RawString(), desired.statement)
	}
	desiredTable := g.findTableByName(g.desiredTables, desired.tableName)
	if desiredTable == nil {
		return nil, fmt.Errorf("ALTER TABLE ... ROW LEVEL SECURITY is performed before create table '%s': '%s'", desired.tableName.RawString(), desired.statement)
	}

	if desired.force {
		if currentTable.rlsForced != desired.value {
			ddls = append(ddls, g.inputAlterTable(desired))
			currentTable.rlsForced = desired.value
		}
		desiredTable.rlsForced = desired.value
	} else {
		if currentTable.rlsEnabled != desired.value {
			ddls = append(ddls, g.inputAlterTable(desired))
			currentTable.rlsEnabled = desired.value
		}
		desiredTable.rlsEnabled = desired.value
	}

	return ddls, nil
}

// keepsUnmanagedOwner reports whether an object has to stay with its current owner because
// manage.owner does not list that owner: psqldef never takes an object away from an unmanaged
// role. A new object has no current owner yet.
func (g *Generator) keepsUnmanagedOwner(desired *SetTableOwner, currentOwner string) bool {
	if currentOwner == "" || g.config.IsManagedOwner(currentOwner) {
		return false
	}
	slog.Warn("ALTER TABLE ... OWNER TO is ignored because the current owner is not listed in manage.owner", "table", desired.tableName.RawString(), "current_owner", currentOwner, "owner", desired.owner)
	return true
}

func (g *Generator) generateDDLsForSetSequenceOwner(desired *SetTableOwner) []statement {
	current := g.findSequenceByName(g.currentSequences, desired.tableName)
	if current == nil {
		// The sequence of a serial column has the owner of its table
		if g.isSerialSequence(desired.tableName) {
			return nil
		}
		return []statement{inputStatement{statement: desired.statement}}
	}
	if current.owner == desired.owner || g.keepsUnmanagedOwner(desired, current.owner) {
		return nil
	}
	current.owner = desired.owner
	return []statement{inputStatement{statement: desired.statement}}
}

// generateDDLsForSetTableOwner converges the owner of a table or view when the
// desired schema declares one (declare-to-manage: undeclared objects are left
// untouched). Ownership has to be managed for this, because --export only emits current owners
// in that case; otherwise the declaration is ignored with a warning.
func (g *Generator) generateDDLsForSetTableOwner(desired *SetTableOwner) ([]statement, error) {
	// The desired owner is already on the desired table or view: aggregateDDLsToSchema folds
	// every SetTableOwner in before the diff runs. Only the current side has to be updated, so
	// that a second declaration for the same object does not emit the ALTER again.
	var ddls []statement
	if desired.sequence {
		return g.generateDDLsForSetSequenceOwner(desired), nil
	}
	if currentTable := g.findTableByName(g.currentTables, desired.tableName); currentTable != nil {
		if g.findTableByName(g.desiredTables, desired.tableName) == nil {
			return nil, fmt.Errorf("ALTER TABLE ... OWNER TO is performed before create table '%s': '%s'", desired.tableName.RawString(), desired.statement)
		}
		if currentTable.owner != desired.owner && !g.keepsUnmanagedOwner(desired, currentTable.owner) {
			ddls = append(ddls, g.inputAlterTable(desired))
			currentTable.owner = desired.owner
		}
		return ddls, nil
	}
	if currentView := findViewQuoteAware(g.currentViews, desired.tableName, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames); currentView != nil {
		if currentView.owner != desired.owner && !g.keepsUnmanagedOwner(desired, currentView.owner) {
			ddls = append(ddls, g.inputAlterTable(desired))
			currentView.owner = desired.owner
		}
		return ddls, nil
	}
	if currentPartition := g.findPartitionOfByName(g.currentPartitionOfs, desired.tableName); currentPartition != nil {
		if g.findPartitionOfByName(g.desiredPartitionOfs, desired.tableName) == nil {
			return nil, fmt.Errorf("ALTER TABLE ... OWNER TO is performed before create table '%s': '%s'", desired.tableName.RawString(), desired.statement)
		}
		if currentPartition.owner != desired.owner && !g.keepsUnmanagedOwner(desired, currentPartition.owner) {
			ddls = append(ddls, g.inputAlterTable(desired))
			currentPartition.owner = desired.owner
		}
		return ddls, nil
	}
	if desired.ifExists {
		return nil, nil
	}
	return nil, fmt.Errorf("ALTER TABLE ... OWNER TO is performed for inexistent table '%s': '%s'", desired.tableName.RawString(), desired.statement)
}

// quotedOutputAliases returns the output column names of a normalized view definition, with the
// case of quoted ones
func quotedOutputAliases(stmt parser.SelectStatement) []string {
	stmt = unwrapParenSelect(stmt)
	if union, ok := stmt.(*parser.Union); ok {
		return quotedOutputAliases(union.Left)
	}
	sel, ok := stmt.(*parser.Select)
	if !ok {
		return nil
	}
	return util.TransformSlice(sel.SelectExprs, func(expr parser.SelectExpr) string {
		aliased, ok := expr.(*parser.AliasedExpr)
		if !ok {
			return ""
		}
		name := aliased.As
		if name.IsEmpty() {
			name, _ = selectExprOutputName(aliased.Expr, GeneratorModePostgres)
		}
		if name.Quoted {
			return name.Name
		}
		return strings.ToLower(name.Name)
	})
}

// quoteAwareOutputAliases returns quotedOutputAliases when quotes are significant
func (g *Generator) quoteAwareOutputAliases(stmt parser.SelectStatement) []string {
	if g.mode != GeneratorModePostgres || g.legacyIgnoreQuotes {
		return nil
	}
	return quotedOutputAliases(stmt)
}

func (g *Generator) shouldDropAndCreateView(currentView *View, desiredView *View) bool {
	if g.mode == GeneratorModeSQLite3 || g.mode == GeneratorModeMssql {
		return true
	}

	// In the case of PostgreSQL, if there are any deletions or changes to columns,
	// you cannot use REPLACE VIEW, so you need to DROP and CREATE VIEW.
	//
	// ref: https://www.postgresql.org/docs/current/sql-createview.html
	//
	// > CREATE OR REPLACE VIEW is similar, but if a view of the same name already exists, it is replaced.
	// > The new query must generate the same columns that were generated by the existing view query
	// > (that is, the same column names in the same order and with the same data types), but it may add additional
	// > columns to the end of the list. The calculations giving rise to the output columns may be completely different.
	if g.mode == GeneratorModePostgres {
		// A quoted output column renamed only in case is a renamed column
		if !g.legacyIgnoreQuotes {
			tableLookup := g.createTableLookup()
			currentAliases := quotedOutputAliases(normalizeViewDefinition(currentView.definition, g.mode, tableLookup))
			desiredAliases := quotedOutputAliases(normalizeViewDefinition(desiredView.definition, g.mode, tableLookup))
			if len(currentAliases) <= len(desiredAliases) && !slices.Equal(currentAliases, desiredAliases[:len(currentAliases)]) {
				return true
			}
		}

		// CREATE OR REPLACE VIEW keeps the names and the types of the existing columns
		currentColumns, currentKnown := g.viewColumnTypes[currentView.definition]
		desiredColumns, desiredKnown := g.viewColumnTypes[desiredView.definition]
		if currentKnown && desiredKnown {
			if len(currentColumns) > len(desiredColumns) {
				return true
			}
			for i, column := range currentColumns {
				if !g.identsEqual(column.name, desiredColumns[i].name) || column.typ != desiredColumns[i].typ {
					return true
				}
			}
			return false
		}

		// Without the types, columns are compared like definitions, but case-insensitively, as a
		// column that differs only in the case of a quoted name it reads is more likely the same one
		opts := g.viewComparisonOptions()
		opts.FoldQuoted = true
		// Literals compare as written, so that a column whose literal PostgreSQL rewrote is recreated
		// rather than replaced by one without its cast
		opts.ReduceLiteralNames = false
		currentTyped, desiredTyped := g.typedViews(currentView.definition, desiredView.definition)
		currentNormalized := normalizeViewColumnsFromDefinition(currentTyped, g.mode, opts)
		desiredNormalized := normalizeViewColumnsFromDefinition(desiredTyped, g.mode, opts)

		// If we couldn't extract columns from the definitions, fall back to DROP and CREATE
		if currentNormalized == nil || desiredNormalized == nil {
			return true
		}

		// If columns are removed, we need to DROP and CREATE.
		if len(currentNormalized) > len(desiredNormalized) {
			return true
		}

		if swapsExtractForDatePart(currentTyped, desiredTyped) {
			return true
		}

		// If all existing columns are identical and only a new column is added, use REPLACE; otherwise, execute DROP and CREATE.
		return !reflect.DeepEqual(currentNormalized, desiredNormalized[:len(currentNormalized)])
	}

	return false
}

// swapsExtractForDatePart reports whether a column of a subquery or a common table expression of a
// view changes from EXTRACT to date_part or back. The types of the two differ, and so may those of
// the columns that the view reads from there.
func swapsExtractForDatePart(current, desired parser.SelectStatement) bool {
	currentCalls, desiredCalls := datePartCallsByColumn(current), datePartCallsByColumn(desired)
	for name, calls := range currentCalls {
		if desired, ok := desiredCalls[name]; ok && !slices.Equal(calls, desired) {
			return true
		}
	}
	return false
}

// datePartCallsByColumn returns which of EXTRACT and date_part the columns of the subqueries and the
// common table expressions of a view call, by column name. A cast hides the type of a call.
func datePartCallsByColumn(definition parser.SelectStatement) map[string][]string {
	calls := map[string][]string{}
	var visitCalls func(v reflect.Value, name string)
	visitCalls = func(v reflect.Value, name string) {
		v = unwrapInterface(v)
		if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		switch node := v.Interface().(type) {
		case *parser.CastExpr, *parser.ConvertExpr:
			return
		case *parser.ExtractExpr:
			calls[name] = append(calls[name], "extract")
		case *parser.FuncExpr:
			if strings.EqualFold(node.Name.Name, "date_part") {
				calls[name] = append(calls[name], "date_part")
			}
		}
		visitChildren(v, func(child reflect.Value) { visitCalls(child, name) })
	}
	var visitQueries func(v reflect.Value)
	visitQueries = func(v reflect.Value) {
		v = unwrapInterface(v)
		if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		query, ok := v.Interface().(*parser.Select)
		if !ok {
			visitChildren(v, visitQueries)
			return
		}
		for _, selectExpr := range query.SelectExprs {
			aliased, ok := selectExpr.(*parser.AliasedExpr)
			if !ok {
				continue
			}
			name := aliased.As
			if name.IsEmpty() {
				name, _ = selectExprOutputName(aliased.Expr, GeneratorModePostgres)
			}
			key := strings.ToLower(name.Name)
			// A column without calls is a key too
			calls[key] = slices.Clone(calls[key])
			visitCalls(reflect.ValueOf(aliased.Expr), key)
		}
		visitQueries(reflect.ValueOf(query.From))
		visitQueries(reflect.ValueOf(query.With))
	}
	if query, ok := definition.(*parser.Select); ok {
		visitQueries(reflect.ValueOf(query.From))
		visitQueries(reflect.ValueOf(query.With))
	}
	return calls
}

// recreatedView is a view that the recreation of a view it depends on dropped. Its CREATE comes
// later, when the desired schema reaches it, and runs only when that recreation does.
type recreatedView struct {
	view     *View
	heldBack bool
}

func (g *Generator) generateDDLsForCreateView(desiredView *View) ([]statement, error) {
	var ddls []statement

	currentView := g.findViewByName(g.currentViews, desiredView.name)
	if currentView == nil {
		view := *desiredView
		key := g.viewKey(&view)
		if previous, ok := g.recreatedViews[key]; ok {
			// The dependent view was dropped by the recreation of a view it depends on, which
			// decided whether this CREATE runs too.
			view.owner = previous.view.owner
			recreateDDLs := []statement{g.createView(view, false)}
			if owner, ok := g.restoreViewOwner(&view); ok {
				recreateDDLs = append(recreateDDLs, owner)
			}
			if previous.heldBack {
				ddls = append(ddls, skippedStatements(recreateDDLs)...)
				// A held-back recreation keeps its existing indexes.
				view = *previous.view
			} else {
				ddls = append(ddls, recreateDDLs...)
				view.indexes = nil
			}
		} else {
			ddls = append(ddls, inputStatement{statement: desiredView.statement})
			view.indexes = nil
		}
		g.currentViews = append(g.currentViews, &view)
	} else if desiredView.viewType == "VIEW" { // TODO: Fix the definition comparison for materialized views and enable this
		// View found. If it's different, create or replace view.
		// Use AST-based comparison with table lookup for SELECT * expansion
		tableLookup := g.createTableLookup()
		currentTyped, desiredTyped := g.typedViews(currentView.definition, desiredView.definition)
		currentNormalizedAST := normalizeViewDefinition(currentTyped, g.mode, tableLookup)
		desiredNormalizedAST := normalizeViewDefinition(desiredTyped, g.mode, tableLookup)
		if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
			slog.Debug("Comparing view definitions",
				"current_before_norm", parser.String(currentView.definition),
				"desired_before_norm", parser.String(desiredView.definition),
				"current_after_norm", parser.String(currentNormalizedAST),
				"desired_after_norm", parser.String(desiredNormalizedAST),
			)
		}
		// Only PostgreSQL keeps the case of quoted identifiers; the other databases' exports quote
		// every identifier
		var sameDefinitions bool
		if g.mode == GeneratorModePostgres {
			// Normalization drops parentheses, which canonicalParens puts back where the tree needs them
			sameDefinitions = parser.SameForComparison(treeWithCanonicalParens(currentNormalizedAST), treeWithCanonicalParens(desiredNormalizedAST), g.viewComparisonOptions())
		} else {
			sameDefinitions = strings.EqualFold(parser.String(currentNormalizedAST), parser.String(desiredNormalizedAST))
		}

		currentAliases, desiredAliases := g.quoteAwareOutputAliases(currentNormalizedAST), g.quoteAwareOutputAliases(desiredNormalizedAST)
		if !sameDefinitions || !slices.Equal(currentAliases, desiredAliases) {
			if g.shouldDropAndCreateView(currentView, desiredView) {
				var recreateDDLs []statement
				var dependents []*View
				if g.mode == GeneratorModePostgres {
					// Drop current dependents first. The main loop recreates them in desired
					// dependency order, which may differ from the current graph.
					for _, depView := range slices.Backward(g.findDependentViews(desiredView.name)) {
						recreateDDLs = append(recreateDDLs, g.dropView(depView))
						dependents = append(dependents, depView)
						g.forgetViewMetadata(depView)
						g.currentViews = slices.DeleteFunc(g.currentViews, func(v *View) bool { return v == depView })
					}
				}
				recreateDDLs = append(recreateDDLs,
					g.dropView(currentView),
					g.createView(*desiredView, false),
				)
				g.forgetViewMetadata(currentView)
				if owner, ok := g.restoreViewOwner(currentView); ok {
					recreateDDLs = append(recreateDDLs, owner)
				}

				var recreated bool
				ddls, recreated = g.appendRecreateStatements(ddls, recreate{statements: recreateDDLs})
				for _, depView := range dependents {
					g.recreatedViews[g.viewKey(depView)] = recreatedView{view: depView, heldBack: !recreated}
				}
			} else {
				ddls = append(ddls, g.createView(*desiredView, true))
			}
		}
	} else if desiredView.viewType == "SQL SECURITY" {
		// VIEW with the specified security type found. If it's different, create or replace view.
		if !strings.EqualFold(currentView.securityType, desiredView.securityType) {
			ddls = append(ddls, createViewStatement{d: g.dialect, view: *desiredView, orReplace: true})
		}
	}

	if currentView != nil && (g.config.EnableDrop || !g.shouldDropAndCreateView(currentView, desiredView)) {
		currentView.definition = desiredView.definition
	}

	// Examine policies in desiredTable to delete obsoleted policies later
	// Only add to desiredViews if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findViewByName(g.desiredViews, desiredView.name) == nil {
		g.desiredViews = append(g.desiredViews, desiredView)
	}

	return ddls, nil
}

// createView creates a desired view. PostgreSQL's view is created as written, as sqldef cannot
// write the casts of its literals back, which give its columns their types.
func (g *Generator) createView(view View, orReplace bool) statement {
	if g.mode != GeneratorModePostgres {
		return createViewStatement{d: g.dialect, view: view, orReplace: orReplace}
	}
	ddl := view.statement
	if g.legacyIgnoreQuotes {
		// Legacy mode quotes every name, which the following statements on the view expect
		ddl = parser.ReplaceViewName(ddl, parser.ParserModePostgres, g.escapeQualifiedName(view.name))
	}
	if orReplace {
		ddl = parser.CreateOrReplace(ddl, parser.ParserModePostgres)
	}
	return inputStatement{statement: ddl}
}

// appendColumnChange appends the statements that change the type of a column or drop it. PostgreSQL
// refuses to do so to a column that a view reads, so the views that read it, and the
// views that depend on those, are dropped first and created again from the desired schema. Without
// drops, the change is left to fail as before, since a view may only seem to read the column.
func (g *Generator) appendColumnChange(ddls []statement, table QualifiedName, column Ident, statements ...statement) []statement {
	if g.mode != GeneratorModePostgres || !g.config.EnableDrop {
		return append(ddls, statements...)
	}
	dependents := g.viewsReadingColumn(table, column)
	if len(dependents) == 0 {
		return append(ddls, statements...)
	}
	// Sorted in reverse, so that dropping it backward keeps the order of independent views
	slices.Reverse(dependents)
	viewDeps := map[string][]string{}
	for _, view := range dependents {
		viewDeps[g.viewKey(view)] = g.viewDependencies(view)
	}
	sorted := topologicalSort(dependents, viewDeps, g.viewKey)
	if len(sorted) != len(dependents) {
		// Views whose names compare equal in legacy mode collapse in the sort; drop them in the
		// reverse of their order
		slices.Reverse(dependents)
		sorted = dependents
	}
	// Drop the views that depend on others first
	for _, view := range slices.Backward(sorted) {
		ddls = append(ddls, g.dropView(view))
		g.forgetViewMetadata(view)
		g.currentViews = slices.DeleteFunc(g.currentViews, func(v *View) bool { return v == view })
		g.recreatedViews[g.viewKey(view)] = recreatedView{view: view}
		slog.Warn("A view is dropped and created again to change a column it reads. Privileges of roles that sqldef does not manage are not restored.",
			"view", view.name.RawString(), "column", column.Name)
	}
	return append(ddls, statements...)
}

// withPartitions returns the name of a current table and those of its partitions, which its columns are
// of too
func (g *Generator) withPartitions(table QualifiedName) []QualifiedName {
	tables := append([]QualifiedName{table}, g.partitionNames[normalizeNameKey(table, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)]...)
	for _, partition := range g.currentPartitionOfs {
		if g.qualifiedNamesEqual(partition.parentTable, table) {
			tables = append(tables, g.withPartitions(partition.tableName)...)
		}
	}
	return tables
}

// viewsReadingColumn returns the current views that read a column of a table, and those that read them
func (g *Generator) viewsReadingColumn(table QualifiedName, column Ident) []*View {
	tables := g.withPartitions(table)
	// The current views still name a table renamed in this run by its old name
	if desired := g.findTableByName(g.desiredTables, table); desired != nil && !desired.renamedFrom.IsEmpty() {
		tables = append(tables, g.withPartitions(g.normalizeOldObjectName(desired.renamedFrom, table))...)
	}
	viewDeps := map[string][]string{}
	dropped := map[string]bool{}
	for _, view := range g.currentViews {
		key := g.viewKey(view)
		viewDeps[key] = g.viewDependencies(view)
		dropped[key] = slices.ContainsFunc(tables, func(t QualifiedName) bool {
			return slices.Contains(viewDeps[key], normalizeNameKey(t, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)) && g.viewReadsColumn(view, t, column)
		})
	}
	for changed := true; changed; {
		changed = false
		for key, deps := range util.CanonicalMapIter(viewDeps) {
			if !dropped[key] && slices.ContainsFunc(deps, func(dep string) bool { return dropped[dep] }) {
				dropped[key] = true
				changed = true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(g.currentViews), func(view *View) bool { return !dropped[g.viewKey(view)] })
}

func (g *Generator) viewDependencies(view *View) []string {
	return extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
}

func (g *Generator) viewKey(view *View) string {
	return normalizeNameKey(view.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
}

// viewReadsColumn reports whether a view may read a column of a table it selects from: it names a
// column of the name qualified with the table's name or alias, or unqualified in a query selecting
// from the table or in its subqueries, joins USING it or naturally there, selects * there, or reads
// a whole row of the table
func (g *Generator) viewReadsColumn(view *View, table QualifiedName, column Ident) bool {
	return g.queryReadsColumn(view.definition, table, column)
}

// queryReadsColumn is viewReadsColumn for a query, or for an expression that holds queries
func (g *Generator) queryReadsColumn(query parser.SQLNode, table QualifiedName, column Ident) bool {
	// An unqualified name of the table reads its whole row unless it has a column of that name
	var columnNames []Ident
	if current := g.findTableByName(g.currentTables, table); current != nil {
		for _, col := range current.columns {
			columnNames = append(columnNames, col.name)
		}
	}
	hasColumn := func(name Ident) bool {
		return slices.ContainsFunc(columnNames, func(col Ident) bool { return g.identsEqual(col, name) })
	}
	reads := false
	// names are the names the table goes by in the query and the queries enclosing it. inScope
	// tells whether it is in the FROM of any of them, so that an unqualified name may be its
	// column. own tells whether it is in the FROM of the query itself, which * and joins read.
	var visit func(v reflect.Value, names []Ident, inScope, own bool)
	visit = func(v reflect.Value, names []Ident, inScope, own bool) {
		v = unwrapInterface(v)
		if reads || !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		named := func(ident Ident) bool {
			return slices.ContainsFunc(names, func(name Ident) bool { return g.identsEqual(name, ident) })
		}
		switch node := v.Interface().(type) {
		case *parser.Select:
			var ownNames, bound []Ident
			for _, item := range fromItems(node.From) {
				name := item.As
				if tableName, ok := item.Expr.(parser.TableName); ok {
					if name.IsEmpty() {
						name = tableName.Name
					}
					if g.namesTable(tableName, table) {
						ownNames = append(ownNames, name)
						// A column alias list renames the columns, which sqldef does not map to the table's
						reads = reads || len(item.Columns) > 0
					}
				}
				bound = append(bound, name)
			}
			// A name in the FROM of the query hides the same name of an enclosing query
			names = slices.DeleteFunc(slices.Clone(names), func(name Ident) bool {
				return slices.ContainsFunc(bound, func(b Ident) bool { return g.identsEqual(b, name) })
			})
			names = append(names, ownNames...)
			own = len(ownNames) > 0
			inScope = inScope || own
		case *parser.ColName:
			switch {
			case node.Qualifier.Name.IsEmpty():
				reads = inScope && g.identsEqual(node.Name, column) || named(node.Name) && !hasColumn(node.Name)
			case !node.Qualifier.Schema.IsEmpty():
				reads = g.namesTable(node.Qualifier, table) && g.identsEqual(node.Name, column)
			default:
				reads = named(node.Qualifier.Name) && g.identsEqual(node.Name, column)
			}
			return
		case *parser.StarExpr:
			if node.TableName.Name.IsEmpty() {
				reads = own
			} else if !node.TableName.Schema.IsEmpty() {
				reads = g.namesTable(node.TableName, table)
			} else {
				reads = named(node.TableName.Name)
			}
			return
		case *parser.JoinTableExpr:
			// A natural join compares the columns of the same name
			reads = own && strings.HasPrefix(node.Join, "natural ")
		case parser.JoinCondition:
			reads = own && slices.ContainsFunc(node.Using, func(using Ident) bool { return g.identsEqual(using, column) })
		case *parser.FuncExpr:
			// The * of count(*) reads no column, unlike a whole row such as count(t.*)
			if len(node.Exprs) == 1 {
				if star, ok := node.Exprs[0].(*parser.StarExpr); ok && star.TableName.Name.IsEmpty() {
					visit(reflect.ValueOf(node.Over), names, inScope, own)
					return
				}
			}
		}
		visitChildren(v, func(child reflect.Value) { visit(child, names, inScope, own) })
	}
	visit(reflect.ValueOf(query), nil, false, false)
	return reads
}

// fromItems returns the tables, subqueries and functions of a FROM clause
func fromItems(exprs parser.TableExprs) []*parser.AliasedTableExpr {
	var items []*parser.AliasedTableExpr
	for _, expr := range exprs {
		switch expr := expr.(type) {
		case *parser.AliasedTableExpr:
			items = append(items, expr)
		case *parser.JoinTableExpr:
			items = append(items, fromItems(parser.TableExprs{expr.LeftExpr, expr.RightExpr})...)
		case *parser.ParenTableExpr:
			items = append(items, fromItems(expr.Exprs)...)
		}
	}
	return items
}

// namesTable reports whether a table name in a query names a table, an unqualified one in the
// default schema
func (g *Generator) namesTable(name parser.TableName, table QualifiedName) bool {
	return g.qualifiedNamesEqual(QualifiedName{Schema: name.Schema, Name: name.Name}, table)
}

// unwrapInterface returns the value an interface holds, so that a node is visited once
func unwrapInterface(v reflect.Value) reflect.Value {
	for v.IsValid() && v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

// visitChildren calls visit for the exported fields and elements of an AST value
func visitChildren(v reflect.Value, visit func(reflect.Value)) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			visit(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				visit(v.Field(i))
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			visit(v.Index(i))
		}
	}
}

// findDependentViews finds all views that reference the given view name in their definitions.
// Returns views in topological order (views with no dependents first, most dependent last).
// Uses the proper dependency extraction from ddl_ordering.go.
func (g *Generator) findDependentViews(viewName QualifiedName) []*View {
	// Normalize the target view name for comparison
	targetName := normalizeNameKey(viewName, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)

	// Build dependency graph for all views
	viewDeps := make(map[string][]string)
	viewMap := make(map[string]*View)

	for _, view := range g.currentViews {
		normalizedName := normalizeNameKey(view.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
		viewMap[normalizedName] = view

		// Extract dependencies using the proper AST-based extraction
		if view.definition != nil {
			deps := extractViewDependencies(view.definition, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
			viewDeps[normalizedName] = deps
		}
	}

	// Find views that directly or indirectly depend on the target view
	var dependents []*View
	for viewKey := range util.CanonicalMapIter(viewDeps) {
		// Skip the target view itself
		if viewKey == targetName {
			continue
		}

		// Follow the current graph: changing a desired definition does not remove an existing dependency.
		if dependsOn(viewKey, targetName, viewDeps, map[string]bool{}) {
			dependents = append(dependents, viewMap[viewKey])
		}
	}

	// Sort dependents in topological order using the dependency graph
	if len(dependents) > 1 {
		sorted := topologicalSort(dependents, viewDeps, func(v *View) string {
			return normalizeNameKey(v.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
		})
		if len(sorted) > 0 {
			dependents = sorted
		}
	}

	return dependents
}

func dependsOn(name, target string, deps map[string][]string, visited map[string]bool) bool {
	if visited[name] {
		return false
	}
	visited[name] = true
	for _, dep := range deps[name] {
		if dep == target || dependsOn(dep, target, deps, visited) {
			return true
		}
	}
	return false
}

// createTableLookup returns a TableLookupFunc that looks up tables from both
// desired and current table lists.
func (g *Generator) createTableLookup() TableLookupFunc {
	return func(name QualifiedName) *Table {
		if table := g.findTableByName(g.desiredTables, name); table != nil {
			return g.asStored(table)
		}
		return g.findTableByName(g.currentTables, name)
	}
}

// orderColumnsAsStored keeps the desired tables with their columns in the order that the database has them
// in, which PostgreSQL expands * to, as it adds a column after the others wherever the schema has it
func (g *Generator) orderColumnsAsStored() {
	g.storedTables = map[*Table]*Table{}
	for _, desired := range g.desiredTables {
		current := g.findTableByName(g.currentTables, desired.name)
		if current == nil && !desired.renamedFrom.IsEmpty() {
			current = g.findTableByName(g.currentTables, g.normalizeOldObjectName(desired.renamedFrom, desired.name))
		}
		if current == nil {
			continue
		}
		last := 0
		for _, column := range current.columns {
			last = max(last, column.position)
		}
		stored := *desired
		stored.columns = make(map[string]*Column, len(desired.columns))
		for name, column := range desired.columns {
			copied := *column
			if was := g.currentColumn(current, column); was != nil {
				copied.position = was.position
			} else {
				copied.position += last + 1
			}
			stored.columns[name] = &copied
		}
		g.storedTables[desired] = &stored
	}
}

// asStored returns a table with its columns in the order of the database, if it has the table
func (g *Generator) asStored(table *Table) *Table {
	if stored := g.storedTables[table]; stored != nil {
		return stored
	}
	return table
}

// normalizeTriggerForEach resolves an omitted FOR EACH clause to ROW.
//
// PostgreSQL itself defaults an omitted FOR EACH clause to STATEMENT, but sqldef has
// always created such triggers as row-level ones. Following PostgreSQL here would
// silently drop and recreate every existing row-level trigger as a statement-level one,
// so the v3 behavior is kept and v4 requires the clause to be written explicitly
// (see v4-migration.md). Definitions read back from the database are unaffected:
// pg_get_triggerdef() always prints the FOR EACH clause explicitly.
func normalizeTriggerForEach(forEach string) string {
	if forEach == "" {
		return "ROW"
	}
	return forEach
}

func (d dialect) formatTriggerEvent(event TriggerEvent) string {
	if len(event.columns) == 0 {
		return event.eventType
	}
	escapedCols := util.TransformSlice(event.columns, func(col Ident) string {
		return d.escapeSQLIdent(col)
	})
	return event.eventType + " OF " + strings.Join(escapedCols, ", ")
}

func (d dialect) formatTriggerEvents(events []TriggerEvent, sep string) string {
	var parts []string
	for _, event := range events {
		parts = append(parts, d.formatTriggerEvent(event))
	}
	return strings.Join(parts, sep)
}

// Transition table names are referenced by name from the trigger function body, which
// sqldef passes through verbatim. legacy_ignore_quotes would quote an unquoted New_Rows
// as "New_Rows" and compare names case-insensitively, so the function's FROM new_rows
// would no longer resolve and a change from "rows" to "Rows" would go undetected.
// They always follow PostgreSQL's identifier rules instead.
var transitionTableDialect = dialect{mode: GeneratorModePostgres, legacyIgnoreQuotes: false}

func escapeTransitionTableName(name Ident) string {
	return transitionTableDialect.escapeSQLIdent(name)
}

func transitionTableNamesEqual(a, b Ident) bool {
	return identsEqual(a, b, GeneratorModePostgres, false)
}

func (g *Generator) generateDDLsForCreateTrigger(triggerName QualifiedName, desiredTrigger *Trigger) ([]statement, error) {
	var ddls []statement
	currentTrigger := g.findTrigger(g.currentTriggers, desiredTrigger)

	if currentTrigger == nil {
		// Trigger not found, add trigger.
		ddls = append(ddls, createTriggerStatement{d: g.dialect, trigger: *desiredTrigger})
	} else {
		// Trigger found. If it's different, drop and recreate (or alter for MSSQL).
		if !g.areSameTriggerDefinition(currentTrigger, desiredTrigger) {
			if g.mode == GeneratorModeMssql {
				ddls = append(ddls, createTriggerStatement{d: g.dialect, trigger: *desiredTrigger, orAlter: true})
			} else {
				ddls, _ = g.appendRecreateStatements(ddls, recreate{statements: []statement{
					dropTriggerStatement{d: g.dialect, name: triggerName, table: desiredTrigger.tableName},
					createTriggerStatement{d: g.dialect, trigger: *desiredTrigger},
				}})
			}
		}
	}

	// Only add to desiredTriggers if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findTrigger(g.desiredTriggers, desiredTrigger) == nil {
		g.desiredTriggers = append(g.desiredTriggers, desiredTrigger)
	}

	return ddls, nil
}

// generateDDLsForCreateFunction generates DDLs for CREATE FUNCTION statements
func (g *Generator) generateDDLsForCreateFunction(desired *Function) ([]statement, error) {
	var ddls []statement

	currentFunction := g.findReplaceTargetFunction(desired)
	if currentFunction == nil {
		// Function does not exist, create it
		ddls = append(ddls, inputStatement{statement: desired.statement})
	} else if !g.areSameFunctionDefinition(currentFunction, desired) {
		// PostgreSQL can update a function in place with CREATE OR REPLACE, but
		// only while the signature (argument modes/names/types and return type)
		// stays the same: changing the return type is an error, and changing
		// argument types would create an overload instead of replacing. So:
		// same signature -> CREATE OR REPLACE (no drop, dependent objects
		// survive); changed signature -> DROP + CREATE, the only way PostgreSQL
		// allows it. Other dialects keep the previous behavior.
		if g.mode == GeneratorModePostgres {
			if replacement, ok := g.functionReplacementDDL(currentFunction, desired); ok {
				ddls = append(ddls, inputStatement{statement: replacement})
			} else {
				// Signature changed: PostgreSQL requires DROP + CREATE.
				ddls, _ = g.appendRecreateStatements(ddls, recreate{statements: []statement{
					g.dropFunction(currentFunction),
					inputStatement{statement: desired.statement},
				}})
			}
		} else if desired.orReplace {
			ddls = append(ddls, inputStatement{statement: desired.statement})
		} else {
			ddls, _ = g.appendRecreateStatements(ddls, recreate{statements: []statement{
				dropFunctionStatement{d: g.dialect, name: currentFunction.name},
				inputStatement{statement: desired.statement},
			}})
		}
	}

	// Track the function as processed
	if g.findFunctionByName(g.desiredFunctions, desired.name) == nil {
		g.desiredFunctions = append(g.desiredFunctions, desired)
	}

	return ddls, nil
}

// isOverloadedFunctionName reports whether another function in the current
// schema shares this one's name. Only then does a bare DROP FUNCTION become
// ambiguous, so only then are the argument types needed.
func (g *Generator) isOverloadedFunctionName(target *Function) bool {
	seen := 0
	for _, f := range g.currentFunctions {
		if qualifiedNamesEqual(f.name, target.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames) {
			seen++
			if seen > 1 {
				return true
			}
		}
	}
	return false
}

func (g *Generator) findFunctionByName(functions []*Function, name QualifiedName) *Function {
	for _, f := range functions {
		if qualifiedNamesEqual(f.name, name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames) {
			return f
		}
	}
	return nil
}

// findReplaceTargetFunction picks the current function that desired should be
// compared against, or nil when desired is a new function (or a new overload).
func (g *Generator) findReplaceTargetFunction(desired *Function) *Function {
	if current := g.findFunctionIdentity(g.currentFunctions, desired); current != nil {
		return current
	}
	return g.pairedFunction(g.desiredFunctions, g.currentFunctions, desired)
}

// findFunctionIdentity returns the function in functions that f would replace
// rather than overload: in PostgreSQL the same name and input argument types,
// elsewhere just the same name.
func (g *Generator) findFunctionIdentity(functions []*Function, f *Function) *Function {
	for _, other := range functions {
		if !qualifiedNamesEqual(other.name, f.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames) {
			continue
		}
		if g.mode != GeneratorModePostgres || slices.Equal(g.functionIdentityArgTypes(other), g.functionIdentityArgTypes(f)) {
			return other
		}
	}
	return nil
}

// pairedFunction returns the function in others that f (from own) changes the
// input argument types of. A change can only be told apart from adding one
// overload and removing another when f and the paired function are the only
// ones of their name without an identity match on the other side.
func (g *Generator) pairedFunction(own, others []*Function, f *Function) *Function {
	unmatchedOwn := g.functionsWithoutIdentity(own, others, f.name)
	unmatchedOthers := g.functionsWithoutIdentity(others, own, f.name)
	if len(unmatchedOwn) == 1 && unmatchedOwn[0] == f && len(unmatchedOthers) == 1 {
		return unmatchedOthers[0]
	}
	return nil
}

func (g *Generator) functionsWithoutIdentity(functions, others []*Function, name QualifiedName) []*Function {
	var result []*Function
	for _, f := range g.functionsNamed(functions, name) {
		if g.findFunctionIdentity(others, f) == nil {
			result = append(result, f)
		}
	}
	return result
}

func (g *Generator) functionsNamed(functions []*Function, name QualifiedName) []*Function {
	var result []*Function
	for _, f := range functions {
		if qualifiedNamesEqual(f.name, name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames) {
			result = append(result, f)
		}
	}
	return result
}

// functionIdentityArgTypes returns the argument types PostgreSQL identifies a
// function by. OUT arguments are not part of it.
func (g *Generator) functionIdentityArgTypes(f *Function) []string {
	var types []string
	for _, arg := range f.args {
		if functionArgMode(arg.mode) != "OUT" {
			types = append(types, normalizePGFunctionType(arg.typ))
		}
	}
	return types
}

// functionReplacementDDL returns the single in-place replacement statement for
// a changed PostgreSQL function, or ok=false when the change needs DROP +
// CREATE (signature changed, or the statement cannot be rewritten).
func (g *Generator) functionReplacementDDL(current, desired *Function) (string, bool) {
	if !g.areSameFunctionSignature(current, desired) {
		return "", false
	}
	if desired.orReplace {
		return desired.statement, true
	}
	return insertOrReplaceIntoCreateFunction(desired.statement)
}

// areSameFunctionSignature reports whether two functions share the identity
// PostgreSQL requires for CREATE OR REPLACE: the same argument list (modes,
// names, and types, in order) and the same return type. Types are compared
// after normalizing common PostgreSQL aliases (int/integer, varchar/character
// varying, ...) because the current side comes from pg_get_functiondef, which
// always prints canonical names. Any remaining mismatch is conservative and
// falls back to DROP + CREATE.
func (g *Generator) areSameFunctionSignature(a, b *Function) bool {
	// The grammar collapses RETURNS TABLE(...) to "TABLE", dropping the column
	// list, so table-returning functions can never be proven replaceable.
	if strings.EqualFold(a.returnType, "TABLE") || strings.EqualFold(b.returnType, "TABLE") {
		return false
	}
	// PostgreSQL allows adding a name to a previously unnamed parameter, but not
	// renaming an existing one.
	return g.areSameFunctionReturnType(a, b) && g.areSameFunctionArgs(a, b, true)
}

// areSameFunctionArgs compares argument lists in order. Argument names fold
// like identifiers (unquoted ones lower-case); with allowNameAdded, a name on
// b where a has none still counts as the same.
func (g *Generator) areSameFunctionArgs(a, b *Function, allowNameAdded bool) bool {
	if len(a.args) != len(b.args) {
		return false
	}
	for i := range a.args {
		ca, da := a.args[i], b.args[i]
		if functionArgMode(ca.mode) != functionArgMode(da.mode) {
			return false
		}
		can, dan := foldedIdentName(ca.name), foldedIdentName(da.name)
		if can != dan && !(allowNameAdded && can == "") {
			return false
		}
		if g.mode == GeneratorModePostgres {
			if normalizePGFunctionType(ca.typ) != normalizePGFunctionType(da.typ) {
				return false
			}
		} else if ca.typ != da.typ {
			return false
		}
	}
	return true
}

func functionArgMode(mode string) string {
	if mode == "" {
		return "IN"
	}
	return strings.ToUpper(mode)
}

// foldedIdentName returns the identifier name as PostgreSQL resolves it:
// quoted identifiers keep their exact case, unquoted ones fold to lower case.
func foldedIdentName(id Ident) string {
	if id.Quoted {
		return id.Name
	}
	return strings.ToLower(id.Name)
}

// pgFunctionTypeAliases maps PostgreSQL type spellings to the canonical names
// pg_get_functiondef prints. Only exact aliases are listed; timestamptz maps to
// "timestamp with time zone" (the same type), never to plain timestamp.
var pgFunctionTypeAliases = map[string]string{
	"int":         "integer",
	"int4":        "integer",
	"int2":        "smallint",
	"int8":        "bigint",
	"bool":        "boolean",
	"varchar":     "character varying",
	"char":        "character",
	"bpchar":      "character",
	"float4":      "real",
	"float8":      "double precision",
	"float":       "double precision",
	"decimal":     "numeric",
	"timestamptz": "timestamp with time zone",
	"timetz":      "time with time zone",
}

// normalizePGFunctionType canonicalizes a function argument/return type for
// comparison: lower-cased, whitespace-collapsed, with common aliases mapped to
// the names pg_get_functiondef prints. Array suffixes are preserved.
func normalizePGFunctionType(typ string) string {
	t := strings.ToLower(strings.TrimSpace(typ))
	t = strings.Join(strings.Fields(t), " ")
	// SETOF modifies the return type rather than being part of the type name,
	// so it has to be stripped before the alias lookup.
	prefix := ""
	if rest, ok := strings.CutPrefix(t, "setof "); ok {
		prefix, t = "setof ", rest
	}
	var suffix strings.Builder
	for strings.HasSuffix(t, "[]") {
		t = strings.TrimSpace(strings.TrimSuffix(t, "[]"))
		suffix.WriteString("[]")
	}
	if canonical, ok := pgFunctionTypeAliases[t]; ok {
		t = canonical
	}
	return prefix + t + suffix.String()
}

// dropFunction drops current. In PostgreSQL the identity argument types are
// appended when known so the drop stays unambiguous under overloads; OUT
// parameters are not part of the identity, so the bare form is kept when any
// non-input argument is present.
func (g *Generator) dropFunction(current *Function) dropFunctionStatement {
	drop := dropFunctionStatement{d: g.dialect, name: current.name}
	argTypes := make([]string, 0, len(current.args))
	for _, arg := range current.args {
		switch functionArgMode(arg.mode) {
		case "IN":
			argTypes = append(argTypes, arg.typ)
		case "VARIADIC":
			argTypes = append(argTypes, "VARIADIC "+arg.typ)
		default: // OUT/INOUT: play safe with the bare form
			return drop
		}
	}
	drop.withArgs = true
	drop.argTypes = argTypes
	return drop
}

// insertOrReplaceIntoCreateFunction splices OR REPLACE after the leading
// CREATE keyword. The decision that the statement lacks OR REPLACE comes from
// the parser (desired.orReplace); this only performs the insertion. ok is
// false when the statement doesn't begin with the CREATE keyword (e.g. an
// attached leading comment); callers then fall back to DROP + CREATE.
func insertOrReplaceIntoCreateFunction(stmt string) (string, bool) {
	trimmed := strings.TrimLeft(stmt, " \t\r\n")
	if len(trimmed) > 6 && strings.EqualFold(trimmed[:6], "CREATE") {
		switch trimmed[6] {
		case ' ', '\t', '\r', '\n':
			lead := stmt[:len(stmt)-len(trimmed)]
			return lead + trimmed[:6] + " OR REPLACE" + trimmed[6:], true
		}
	}
	return stmt, false
}

// areSameFunctionReturnType compares two return types the way the target
// dialect resolves them. Only PostgreSQL gets the alias normalization and the
// derivation from output parameters; other dialects keep the raw comparison
// because pgFunctionTypeAliases is not the right canonicalization for them.
func (g *Generator) areSameFunctionReturnType(a, b *Function) bool {
	if g.mode != GeneratorModePostgres {
		return a.returnType == b.returnType
	}
	return normalizePGFunctionType(pgFunctionReturnType(a)) == normalizePGFunctionType(pgFunctionReturnType(b))
}

// pgFunctionReturnType returns the return type to compare against. PostgreSQL
// lets CREATE FUNCTION omit RETURNS when the function has output parameters and
// derives the type from them, while pg_get_functiondef always prints it
// explicitly, so the derivation has to happen on the desired side. SETOF cannot
// be written without RETURNS, so it never takes part in the derivation.
func pgFunctionReturnType(f *Function) string {
	if f.returnType != "" {
		return f.returnType
	}
	outCount, lastOutType := 0, ""
	for _, arg := range f.args {
		switch functionArgMode(arg.mode) {
		case "OUT", "INOUT":
			outCount++
			lastOutType = arg.typ
		}
	}
	switch outCount {
	case 0:
		return ""
	case 1:
		return lastOutType
	default:
		return "record"
	}
}

func (g *Generator) areSameFunctionDefinition(a, b *Function) bool {
	// Compare function properties
	if !g.areSameFunctionReturnType(a, b) ||
		(g.mode == GeneratorModePostgres && !g.areSameFunctionArgs(a, b, false)) ||
		a.body != b.body ||
		a.language != b.language {
		return false
	}

	// Compare options (order-independent, case-insensitive for option names)
	return g.areSameFunctionOptions(a.options, b.options)
}

// areSameFunctionOptions compares two sets of function options.
// Options are compared in a normalized way to handle differences in formatting.
func (g *Generator) areSameFunctionOptions(a, b []string) bool {
	// Normalize and filter out default options
	normalizedA := normalizeFunctionOptions(a)
	normalizedB := normalizeFunctionOptions(b)

	if len(normalizedA) != len(normalizedB) {
		return false
	}

	slices.Sort(normalizedA)
	slices.Sort(normalizedB)

	for i := range normalizedA {
		if normalizedA[i] != normalizedB[i] {
			return false
		}
	}

	return true
}

// normalizeFunctionOptions normalizes a list of function options for comparison.
// It removes default options that PostgreSQL doesn't export.
func normalizeFunctionOptions(options []string) []string {
	// PostgreSQL default options (not exported by pg_get_functiondef)
	defaultOptions := map[string]bool{
		"volatile":             true, // default volatility
		"called on null input": true, // default null behavior
		"security invoker":     true, // default security
		"parallel unsafe":      true, // default parallel safety
	}

	var result []string
	for _, opt := range options {
		normalized := normalizeFunctionOption(opt)
		// Skip default options
		if !defaultOptions[normalized] {
			result = append(result, normalized)
		}
	}
	return result
}

// normalizeFunctionOption normalizes a function option for comparison.
// Handles differences like:
// - "TimeZone" vs timezone (quoted vs unquoted identifiers)
// - SET x TO y vs SET x = y
// - 'value' vs value (quoted vs unquoted values)
// - RETURNS NULL ON NULL INPUT vs STRICT
// - Case differences
func normalizeFunctionOption(opt string) string {
	opt = strings.TrimSpace(opt)
	opt = strings.ToLower(opt)

	// Remove double quotes from identifiers (e.g., "timezone" -> timezone)
	opt = strings.ReplaceAll(opt, "\"", "")

	// Remove single quotes from values (e.g., 'public' -> public)
	// This normalizes SET search_path = 'public', 'pg_temp' to SET search_path = public, pg_temp
	opt = strings.ReplaceAll(opt, "'", "")

	// Normalize SET clause: replace " to " with " = " for consistency
	// Match patterns like "set x to y" and convert to "set x = y"
	if strings.HasPrefix(opt, "set ") {
		// Replace " to " with " = " but be careful not to replace within values
		// Simple approach: replace the first occurrence of " to " after "set "
		parts := strings.SplitN(opt, " to ", 2)
		if len(parts) == 2 {
			opt = parts[0] + " = " + parts[1]
		}
	}

	// Normalize whitespace
	opt = strings.Join(strings.Fields(opt), " ")

	// Normalize equivalent options
	// RETURNS NULL ON NULL INPUT is equivalent to STRICT
	if opt == "returns null on null input" {
		opt = "strict"
	}

	return opt
}

func (g *Generator) generateDDLsForCreateType(desired *Type) ([]statement, error) {
	var ddls []statement

	currentType := g.findType(g.currentTypes, desired)
	if currentType == nil && !desired.renamedFrom.IsEmpty() {
		// Looking the desired name up first is what keeps this idempotent: once the rename
		// has been applied, the new name is found and this branch is never entered again.
		oldName := g.normalizeOldObjectName(desired.renamedFrom, desired.name)
		if oldType := g.findType(g.currentTypes, &Type{name: oldName}); oldType != nil {
			slog.Debug("Renaming enum type", "from", oldName.RawString(), "to", desired.name.RawString())
			ddls = append(ddls, renameTypeStatement{d: g.dialect, from: oldName, to: desired.name.Name})
			// Must run before oldType is renamed, as they match against the old name.
			g.renameEnumTypeInCurrentColumns(oldType, desired.name)
			g.renameTypeInCurrentComments(oldName, desired.name)
			// g.currentTypes holds pointers, and the obsolete-type cleanup only compares
			// names against desiredTypes. Without this the run drops the type it just renamed.
			oldType.name = desired.name
			currentType = oldType
		}
	}

	if currentType != nil {
		// Handle RENAME VALUE for values with @renamed annotation in desired
		for _, enumValue := range desired.enumValues {
			if !enumValue.renamedFrom.IsEmpty() {
				if containsEnumValue(currentType.enumValues, enumValue.renamedFrom.Name) {
					ddls = append(ddls, renameEnumValueStatement{d: g.dialect, typeName: currentType.name, from: enumValue.renamedFrom.Name, to: enumValue.value})
				}
			}
		}

		// Handle ADD VALUE for new values (not renamed)
		for _, enumValue := range desired.enumValues {
			if enumValue.renamedFrom.IsEmpty() && !containsEnumValue(currentType.enumValues, enumValue.value) {
				ddls = append(ddls, addEnumValueStatement{d: g.dialect, typeName: currentType.name, value: enumValue.value})
			}
		}
	} else {
		// Type not found, add type.
		ddls = append(ddls, inputStatement{statement: desired.statement})
	}
	// Only add to desiredTypes if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findType(g.desiredTypes, desired) == nil {
		g.desiredTypes = append(g.desiredTypes, desired)
	}

	return ddls, nil
}

// containsEnumValue checks if the given value exists in the enum values.
func containsEnumValue(enumValues []EnumValue, value string) bool {
	for _, ev := range enumValues {
		if ev.value == value {
			return true
		}
	}
	return false
}

func (g *Generator) generateDDLsForCreateDomain(desired *Domain) ([]statement, error) {
	var ddls []statement

	if currentDomain := g.findDomainByName(g.currentDomains, desired.name); currentDomain != nil {
		alterDDLs, err := g.generateAlterDomainDDLs(currentDomain, desired)
		if err != nil {
			return nil, err
		}
		ddls = append(ddls, alterDDLs...)
	} else {
		ddls = append(ddls, inputStatement{statement: desired.statement})
	}
	// Only add to desiredDomains if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findDomainByName(g.desiredDomains, desired.name) == nil {
		g.desiredDomains = append(g.desiredDomains, desired)
	}

	return ddls, nil
}

// generateDDLsForCreateSequence emits the declaration of a sequence the current schema
// does not have, or an ALTER SEQUENCE bringing the options of one it already has in line
// with the declaration.
func (g *Generator) generateDDLsForCreateSequence(desired *CreateSequence) []statement {
	var ddls []statement

	if currentSequence := g.findSequenceByName(g.currentSequences, desired.name); currentSequence != nil {
		if options := sequenceOptionChanges(currentSequence.options, desired.options); len(options) > 0 {
			ddls = append(ddls, alterSequenceStatement{d: g.dialect, sequence: desired.name, options: options})
		}
	} else if g.isSerialSequence(desired.name) {
		if options := sequenceOptionChanges(&Sequence{}, desired.options); len(options) > 0 {
			slog.Warn("the options of a sequence that a serial column owns are not compared", "sequence", desired.name.RawString(), "options", strings.Join(options, " "))
		}
	} else {
		ddls = append(ddls, inputStatement{statement: desired.statement})
	}
	if g.losesOwner(desired.name) {
		ddls = append(ddls, alterSequenceStatement{d: g.dialect, sequence: desired.name, options: []string{"OWNED BY NONE"}})
	}
	if g.findSequenceByName(g.desiredSequences, desired.name) == nil {
		g.desiredSequences = append(g.desiredSequences, desired)
	}

	return ddls
}

// sequenceOptionChanges returns the options an ALTER SEQUENCE needs to bring current in
// line with desired, in the order CREATE SEQUENCE writes them.
//
// Only options the declaration states are compared. A declaration that leaves one out is
// not read as asking for its default: "CREATE SEQUENCE s;" against a sequence someone gave
// a MAXVALUE to says nothing about that MAXVALUE, and resetting it would undo a decision
// the schema file never spoke about. The options a sequence was created with are always
// written out on export, so a schema file produced by --export does state them all.
func sequenceOptionChanges(current, desired *Sequence) []string {
	if current == nil || desired == nil {
		return nil
	}
	var options []string

	if desired.Type != "" && normalizeTypeName(desired.Type, GeneratorModePostgres) != normalizeTypeName(current.Type, GeneratorModePostgres) {
		options = append(options, "AS "+desired.Type)
	}
	if desired.StartWith != nil && (current.StartWith == nil || *desired.StartWith != *current.StartWith) {
		options = append(options, fmt.Sprintf("START WITH %d", *desired.StartWith))
	}
	if desired.IncrementBy != nil && (current.IncrementBy == nil || *desired.IncrementBy != *current.IncrementBy) {
		options = append(options, fmt.Sprintf("INCREMENT BY %d", *desired.IncrementBy))
	}
	defaultMin, defaultMax := sequenceDefaultBounds(current, desired)
	if desired.NoMinValue {
		// The catalog always reports a MINVALUE, so NO MINVALUE has to be compared against
		// the value PostgreSQL gives a sequence declared without one. Comparing it against
		// "has a MINVALUE at all" emitted NO MINVALUE on every run.
		if current.MinValue != nil && *current.MinValue != defaultMin {
			options = append(options, "NO MINVALUE")
		}
	} else if desired.MinValue != nil && (current.MinValue == nil || *desired.MinValue != *current.MinValue) {
		options = append(options, fmt.Sprintf("MINVALUE %d", *desired.MinValue))
	}
	if desired.NoMaxValue {
		if current.MaxValue != nil && *current.MaxValue != defaultMax {
			options = append(options, "NO MAXVALUE")
		}
	} else if desired.MaxValue != nil && (current.MaxValue == nil || *desired.MaxValue != *current.MaxValue) {
		options = append(options, fmt.Sprintf("MAXVALUE %d", *desired.MaxValue))
	}
	if desired.Cache != nil && (current.Cache == nil || *desired.Cache != *current.Cache) {
		options = append(options, fmt.Sprintf("CACHE %d", *desired.Cache))
	}
	if desired.Cycle && !current.Cycle {
		options = append(options, "CYCLE")
	} else if desired.NoCycle && current.Cycle {
		options = append(options, "NO CYCLE")
	}

	return options
}

func (g *Generator) generateAlterDomainDDLs(current, desired *Domain) ([]statement, error) {
	var ddls []statement
	alter := func(action alterDomainAction) {
		ddls = append(ddls, alterDomainStatement{d: g.dialect, domain: current.name, action: action})
	}

	if !g.areSameDefaultValue(current.defaultValue, desired.defaultValue, current.dataType) {
		if desired.defaultValue == nil {
			alter(domainDefaultAction{})
		} else {
			alter(domainDefaultAction{expr: normalizeDefaultExpr(desired.defaultValue.expression, g.mode)})
		}
	}

	if current.notNull != desired.notNull {
		alter(domainNotNullAction{notNull: desired.notNull})
	}

	for _, currentConstraint := range current.constraints {
		if !g.findDomainConstraintByExpression(desired.constraints, currentConstraint.expression) {
			if currentConstraint.name != "" {
				alter(dropDomainConstraintAction{name: currentConstraint.name})
			}
		}
	}

	for _, desiredConstraint := range desired.constraints {
		if !g.findDomainConstraintByExpression(current.constraints, desiredConstraint.expression) {
			alter(addDomainCheckAction{name: desiredConstraint.name, expr: desiredConstraint.expression})
		}
	}

	// Note: We don't handle collation changes as PostgreSQL doesn't support changing collation via ALTER DOMAIN
	// The user would need to drop and recreate the domain to change collation

	return ddls, nil
}

func (g *Generator) findDomainConstraintByExpression(constraints []DomainConstraint, expression parser.Expr) bool {
	for _, c := range constraints {
		if g.areSameCheckExprs(g.typed(c.expression, expression)) {
			return true
		}
	}
	return false
}

func (g *Generator) generateDDLsForComment(desired *Comment) ([]string, error) {
	ddls := []string{}

	if err := g.checkSequenceComment(desired); err != nil {
		return nil, err
	}

	if g.isCommentOnHeldBackIndex(desired) {
		return ddls, nil
	}

	currentComment := g.findCommentByObject(g.currentComments, &desired.comment)

	// If both current and desired comments are NULL/empty, no change is needed.
	if currentComment == nil && desired.comment.Comment == "" {
		return ddls, nil
	}

	if currentComment == nil || currentComment.comment.Comment != desired.comment.Comment {
		// Comment not found or different. Generate statement from normalized AST.
		normalizedStmt := g.generateNormalizedCommentStatement(desired)
		ddls = append(ddls, normalizedStmt)
	}

	return ddls, nil
}

// escapeCommentObjectParts returns the escaped object parts for a COMMENT statement.
// Object is []Ident representing: [schema, table] for TABLE, [schema, table, column] for COLUMN.
// The object is first normalized (schema prepended if missing), then the schema part
// is normalized if it matches the default schema.
func (g *Generator) escapeCommentObjectParts(comment *Comment) []string {
	normalizedObject := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)

	// Determine schema position based on object type
	// CONSTRAINT and TRIGGER have schema at position 1: [name, schema, table]
	// All others have schema at position 0: [schema, name, ...]
	schemaPos := 0
	if comment.comment.ObjectType == "OBJECT_CONSTRAINT" || comment.comment.ObjectType == "OBJECT_TRIGGER" {
		schemaPos = 1
	}

	escapedParts := make([]string, len(normalizedObject))
	for i, ident := range normalizedObject {
		if i == schemaPos && len(normalizedObject) > 1 {
			// This element is the schema - normalize if it's the default schema
			normalizedSchema := g.normalizeDefaultSchema(ident)
			escapedParts[i] = g.escapeSQLIdent(normalizedSchema)
		} else {
			escapedParts[i] = g.escapeSQLNameQuoteAware(ident.Name, ident.Quoted)
		}
	}
	return escapedParts
}

// generateNormalizedCommentStatement creates a COMMENT statement with normalized identifiers.
func (g *Generator) generateNormalizedCommentStatement(comment *Comment) string {
	sqlObjectType := strings.TrimPrefix(comment.comment.ObjectType, "OBJECT_")
	parts := g.escapeCommentObjectParts(comment)

	// Build the SQL statement based on object type
	var objectClause string
	switch comment.comment.ObjectType {
	case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
		// These have syntax: COMMENT ON CONSTRAINT/TRIGGER name ON [schema.]table IS ...
		// parts is [name, schema, table] or [name, table]
		if len(parts) >= 2 {
			name := parts[0]
			tablePath := strings.Join(parts[1:], ".")
			objectClause = fmt.Sprintf("%s %s ON %s", sqlObjectType, name, tablePath)
		} else {
			objectClause = fmt.Sprintf("%s %s", sqlObjectType, strings.Join(parts, "."))
		}
	case "OBJECT_FUNCTION":
		// FUNCTION has syntax: COMMENT ON FUNCTION [schema.]name(args) IS ...
		funcSignature := g.buildFunctionSignature(comment)
		objectClause = fmt.Sprintf("%s %s", sqlObjectType, funcSignature)
	default:
		// Standard syntax: COMMENT ON TYPE [schema.]name IS ...
		objectClause = fmt.Sprintf("%s %s", sqlObjectType, strings.Join(parts, "."))
	}

	if comment.comment.Comment == "" {
		return fmt.Sprintf("COMMENT ON %s IS NULL", objectClause)
	}

	return fmt.Sprintf("COMMENT ON %s IS %s", objectClause, StringConstant(comment.comment.Comment))
}

// buildFunctionSignature builds a function signature string for COMMENT ON FUNCTION.
func (g *Generator) buildFunctionSignature(comment *Comment) string {
	parts := g.escapeCommentObjectParts(comment)
	escapedObject := strings.Join(parts, ".")
	var args []string
	for _, arg := range comment.comment.FunctionArgs {
		args = append(args, arg.Type)
	}
	return fmt.Sprintf("%s(%s)", escapedObject, strings.Join(args, ", "))
}

func (g *Generator) generateDDLsForExtension(desired *Extension) ([]statement, error) {
	var ddls []statement

	if currentExtension := g.findExtensionByName(g.currentExtensions, desired.extension.Name); currentExtension == nil {
		// Extension not found, add extension.
		ddls = append(ddls, inputStatement{statement: desired.statement})
		extension := *desired // copy extension
		g.currentExtensions = append(g.currentExtensions, &extension)
	}

	// Only add to desiredExtensions if it doesn't already exist (it may have been pre-populated from aggregation)
	if g.findExtensionByName(g.desiredExtensions, desired.extension.Name) == nil {
		g.desiredExtensions = append(g.desiredExtensions, desired)
	}

	return ddls, nil
}

func (g *Generator) generateDDLsForSchema(desired *Schema) ([]statement, error) {
	var ddls []statement

	if currentSchema := findSchemaByName(g.currentSchemas, desired.schema.Name); currentSchema == nil {
		// Schema not found, add schema.
		ddls = append(ddls, inputStatement{statement: desired.statement})
		schema := *desired // copy schema
		g.currentSchemas = append(g.currentSchemas, &schema)
	}

	// Only add to desiredSchemas if it doesn't already exist (it may have been pre-populated from aggregation)
	if findSchemaByName(g.desiredSchemas, desired.schema.Name) == nil {
		g.desiredSchemas = append(g.desiredSchemas, desired)
	}

	return ddls, nil
}

// Even though simulated table doesn't have a foreign key, references could exist in column definitions.
// This carefully generates DROP CONSTRAINT for such situations.
func (g *Generator) generateDDLsForAbsentForeignKey(currentForeignKey ForeignKey, currentTable Table, desiredTable Table) []statement {
	ddls := []statement{}

	switch g.mode {
	case GeneratorModeMysql:
		ddls = append(ddls, g.alterTable(desiredTable.name, dropForeignKeyAction{name: currentForeignKey.constraintName}))
	case GeneratorModePostgres, GeneratorModeMssql:
		var referencesColumn *Column
		for _, column := range desiredTable.columns {
			if column.references.Name == currentForeignKey.referenceTableName.RawString() {
				referencesColumn = column
				break
			}
		}

		if referencesColumn == nil {
			ddls = append(ddls, g.alterTable(desiredTable.name, dropConstraintAction{name: currentForeignKey.constraintName}))
		}
	default:
	}

	return ddls
}

// Even though simulated table doesn't have an index, primary or unique could exist in column definitions.
// This carefully generates DROP INDEX for such situations.
func (g *Generator) generateDDLsForAbsentIndex(currentIndex Index, currentTable Table, desiredTable Table) ([]statement, error) {
	ddls := []statement{}

	if currentIndex.primary {
		var primaryKeyColumn *Column
		for _, column := range desiredTable.columns {
			if column.keyOption == ColumnKeyPrimary {
				primaryKeyColumn = column
				break
			}
		}

		if primaryKeyColumn == nil {
			// If nil, it will be `DROP COLUMN`-ed and we can usually ignore it.
			// However, it seems like you need to explicitly drop it first for MSSQL.
			if g.mode == GeneratorModeMssql {
				ddls = append(ddls, g.alterTable(currentTable.name, dropConstraintAction{name: currentIndex.name}))
			}
		} else if primaryKeyColumn.name.Name != currentIndex.columns[0].ColumnName() { // TODO: check length of currentIndex.columns
			// TODO: handle this. Rename primary key column...?
			return ddls, fmt.Errorf(
				"primary key column name of '%s' should be '%s' but currently '%s'. This is not handled yet.",
				currentTable.name.RawString(), primaryKeyColumn.name.Name, currentIndex.columns[0].ColumnName(),
			)
		}
	} else if currentIndex.unique {
		var uniqueKeyColumn *Column
		// Columns become empty if the index is a PostgreSQL's expression index.
		if len(currentIndex.columns) > 0 {
			currentColName := currentIndex.columns[0].ColumnName()
			for _, column := range desiredTable.columns {
				// Match by current name or by renamed-from name
				// (PostgreSQL automatically updates constraint column references on RENAME COLUMN)
				nameMatches := column.name.Name == currentColName ||
					(!column.renamedFrom.IsEmpty() && column.renamedFrom.Name == currentColName)
				if nameMatches && column.keyOption.isUnique() {
					uniqueKeyColumn = column
					break
				}
			}
		}

		if uniqueKeyColumn == nil {
			// No unique column. Drop unique key index.
			ddls = append(ddls, g.generateDropIndex(currentTable.name, currentIndex.name, currentIndex.constraint))
		}
	} else {
		ddls = append(ddls, g.generateDropIndex(currentTable.name, currentIndex.name, currentIndex.constraint))
	}

	return ddls, nil
}

func (d dialect) generateDataType(column Column) string {
	suffix := ""
	if column.timezone {
		suffix += " WITH TIME ZONE"
	}
	if column.array {
		suffix += "[]"
	}

	// Determine the full type name including schema qualification
	typeName := column.typeName

	// Normalize PostgreSQL shortcuts to their canonical forms for output
	// Note: We DON'T normalize general aliases like varchar->character varying or numeric->decimal
	// Those are preserved as-is in the output. We only normalize PostgreSQL-specific shortcuts.
	if d.mode == GeneratorModePostgres {
		switch typeName {
		case "int":
			typeName = "integer"
		}
		// Note: timestamptz and timetz are already normalized by the parsers
		// (they set the timezone flag and convert the type name to timestamp/time)
	}

	// Only qualify type names with schema for PostgreSQL when:
	// 1. references is not empty (including "public." for enum types)
	// 2. the type name doesn't already contain a dot
	// 3. it's not a built-in type (built-in types shouldn't have references set to non-empty schema)
	if d.mode == GeneratorModePostgres && strings.HasSuffix(column.references.Name, ".") && !strings.Contains(typeName, ".") {
		typeName = column.references.Name + typeName
	}

	// Preserve quoting for case-sensitive types like domains.
	if column.typeIdent.Quoted {
		typeName = d.escapeSQLIdent(column.typeIdent)
	}

	// A modifier that is not a length, such as the PostGIS geometry(Point,4326).
	// Without it an added column would be created unconstrained, which is not what
	// the schema declared.
	if column.typeModifier != "" {
		return fmt.Sprintf("%s(%s)%s", typeName, column.typeModifier, suffix)
	}

	if column.displayWidth != nil {
		return fmt.Sprintf("%s(%s)%s", typeName, column.displayWidth.raw, suffix)
	} else if column.length != nil {
		if column.scale != nil {
			return fmt.Sprintf("%s(%s, %s)%s", typeName, column.length.raw, column.scale.raw, suffix)
		} else {
			return fmt.Sprintf("%s(%s)%s", typeName, column.length.raw, suffix)
		}
	} else {
		switch column.typeName {
		case "enum", "set":
			quotedValues := make([]string, len(column.enumValues))
			for i, v := range column.enumValues {
				quotedValues[i] = parser.QuoteString(v, d.mode == GeneratorModeMysql)
			}
			return fmt.Sprintf("%s(%s)%s", column.typeName, strings.Join(quotedValues, ", "), suffix)
		default:
			return fmt.Sprintf("%s%s", typeName, suffix)
		}
	}
}

func (d dialect) generateColumnDefinition(column Column, enableUnique bool) (string, error) {
	// TODO: make string concatenation faster?

	definition := fmt.Sprintf("%s %s ", d.escapeColumnName(&column), d.generateDataType(column))

	if column.unsigned {
		definition += "UNSIGNED "
	}

	// [CHARACTER SET] and [COLLATE] should be placed before [NOT NULL | NULL] on MySQL
	if column.charset != "" {
		definition += fmt.Sprintf("CHARACTER SET %s ", column.charset)
	}
	if column.collate != "" {
		definition += fmt.Sprintf("COLLATE %s ", column.collate)
	}

	if column.generated == nil {
		if column.identity == nil && ((column.notNull != nil && *column.notNull) || column.keyOption == ColumnKeyPrimary) {
			definition += "NOT NULL "
		} else if column.notNull != nil && !*column.notNull {
			definition += "NULL "
		}
	}

	if column.sridDef != nil && column.sridDef.value != nil {
		def, err := generateSridDefinition(*column.sridDef.value)
		if err != nil {
			return "", fmt.Errorf("%s in column: %#v", err.Error(), column)
		}
		definition += def + " "
	}

	if column.defaultDef != nil {
		def, err := d.generateDefaultDefinition(*column.defaultDef)
		if err != nil {
			return "", fmt.Errorf("%s in column: %#v", err.Error(), column)
		}
		definition += def + " "
	}

	if column.generated != nil {
		// Generated column definitions have this syntax on MySQL
		// col_name data_type [GENERATED ALWAYS] AS (expr)
		//  [VIRTUAL | STORED] [NOT NULL | NULL]
		//  [UNIQUE [KEY]] [[PRIMARY] KEY]
		//  [COMMENT 'string']
		if column.autoIncrement {
			return "", fmt.Errorf("%s in column: %#v", "The AUTO_INCREMENT attribute cannot be used in a generated column definition.", column)
		}
		definition += "GENERATED ALWAYS AS (" + d.generatedColumnExpr(column.generated) + ") "
		switch column.generated.generatedType {
		case GeneratedTypeVirtual:
			definition += "VIRTUAL "
		case GeneratedTypeStored:
			definition += "STORED "
		}

		if column.identity == nil && ((column.notNull != nil && *column.notNull) || column.keyOption == ColumnKeyPrimary) {
			definition += "NOT NULL "
		} else if column.notNull != nil && !*column.notNull {
			definition += "NULL "
		}
	}

	if column.autoIncrement {
		if column.generated != nil {
			return "", fmt.Errorf("%s in column: %#v", "The AUTO_INCREMENT attribute cannot be used in a generated column definition.", column)
		}
		definition += "AUTO_INCREMENT "
	}

	if column.autoRandom {
		definition += "AUTO_RANDOM"
		if column.autoRandomShardBits > 0 {
			if column.autoRandomRange > 0 {
				definition += fmt.Sprintf("(%d, %d) ", column.autoRandomShardBits, column.autoRandomRange)
			} else {
				definition += fmt.Sprintf("(%d) ", column.autoRandomShardBits)
			}
		} else {
			definition += " "
		}
	}

	if column.onUpdate != nil {
		definition += fmt.Sprintf("ON UPDATE %s ", column.onUpdate.raw)
	}

	if column.comment != nil {
		definition += fmt.Sprintf("COMMENT %s ", parser.QuoteString(column.comment.raw, d.mode == GeneratorModeMysql))
	}

	if column.check != nil {
		definition += "CHECK "
		if column.check.notForReplication {
			definition += "NOT FOR REPLICATION "
		}
		// Normalize CHECK expression to match PostgreSQL's output
		// This ensures typed literals are properly converted (e.g., time '...' -> '...'::time)
		definition += fmt.Sprintf("(%s) ", d.normalizeCheckExprString(column.check.definition))
		if column.check.noInherit {
			definition += "NO INHERIT "
		}
	}

	switch column.keyOption {
	case ColumnKeyNone:
		// noop
	case ColumnKeyUnique:
		if enableUnique {
			definition += "UNIQUE "
		}
	case ColumnKeyUniqueKey:
		if enableUnique {
			definition += "UNIQUE KEY "
		}
	case ColumnKeyPrimary:
		// noop
	default:
		return "", fmt.Errorf("unsupported column key (keyOption: '%d') in column: %#v", column.keyOption, column)
	}

	if column.identity != nil && column.identity.behavior != "" {
		definition += "GENERATED " + column.identity.behavior + " AS IDENTITY "
		if column.sequence != nil {
			definition += "(" + generateSequenceClause(column.sequence) + ") "
		}
	} else if d.mode == GeneratorModeMssql && column.sequence != nil {
		definition += fmt.Sprintf("IDENTITY(%d,%d)", *column.sequence.StartWith, *column.sequence.IncrementBy)
		if column.identity.notForReplication {
			definition += " NOT FOR REPLICATION"
		}
	}

	definition = strings.TrimSuffix(definition, " ")
	return definition, nil
}

type AggregatedSchema struct {
	Tables       []*Table
	PartitionOfs []*CreatePartitionOf // PostgreSQL partition child tables
	Views        []*View
	Triggers     []*Trigger
	Events       []*Event
	Functions    []*Function
	Types        []*Type
	Domains      []*Domain
	Sequences    []*CreateSequence
	Comments     []*Comment
	Extensions   []*Extension
	Schemas      []*Schema
	Privileges   []*GrantPrivilege
}

// indexExprNeedsParens reports whether an index expression needs its own
// parentheses. PostgreSQL parenthesizes general expressions (e.g. ((a + b))) but
// leaves bare column references and function calls unparenthesized.
func indexExprNeedsParens(expr parser.Expr) bool {
	switch expr.(type) {
	case *parser.ColName, *parser.FuncExpr, *parser.FuncCallExpr, *parser.ParenExpr, *parser.AtTimeZoneExpr:
		return false
	default:
		return true
	}
}

// indexKeyPartNeedsParens reports whether an index key-part expression needs
// its own wrapping parentheses for the current generator mode. MySQL is
// stricter than PostgreSQL: any functional key part (anything that isn't a
// bare column reference, including `if(...)` / `case ... end`) MUST be
// wrapped, otherwise MySQL rejects the DDL with error 1064
// (https://dev.mysql.com/doc/refman/8.0/en/create-index.html). For the other
// modes, fall back to the PostgreSQL-flavored helper.
func (d dialect) indexKeyPartNeedsParens(expr parser.Expr) bool {
	if d.mode == GeneratorModeMysql {
		if _, alreadyWrapped := expr.(*parser.ParenExpr); alreadyWrapped {
			return false
		}
		_, isCol := expr.(*parser.ColName)
		return !isCol
	}
	return indexExprNeedsParens(expr)
}

// generateIndexColumnDefinition generates one key part of an index column list, with proper quoting.
// The clauses have to keep this order: PostgreSQL accepts a collation only before the operator
// class, an operator class only before ASC/DESC, and NULLS FIRST/LAST only after them.
func (d dialect) generateIndexColumnDefinition(indexColumn IndexColumn) string {
	var column string
	// For simple column references (ColName), use escapeSQLIdent to preserve quoting
	if colName, ok := indexColumn.columnExpr.(*parser.ColName); ok {
		column = d.escapeSQLIdent(colName.Name)
	} else {
		// For expressions (functional indexes), format with quote awareness
		if d.mode == GeneratorModePostgres {
			column = d.formatPostgresExpr(indexColumn.columnExpr)
		} else if !d.legacyIgnoreQuotes {
			column = d.formatExprQuoteAware(indexColumn.columnExpr)
		} else {
			// Legacy mode: use parser.String for backward compatibility
			column = parser.String(indexColumn.columnExpr)
		}
		if d.indexKeyPartNeedsParens(indexColumn.columnExpr) {
			column = "(" + column + ")"
		}
	}
	if indexColumn.length != nil {
		column += fmt.Sprintf("(%d)", *indexColumn.length)
	}
	if indexColumn.collation != "" {
		column += fmt.Sprintf(" COLLATE %s", d.quotedCollationName(indexColumn.collation))
	}
	if indexColumn.operatorClass != "" {
		column += " " + indexColumn.operatorClass
	}
	if indexColumn.direction == DescScr {
		column += fmt.Sprintf(" %s", indexColumn.direction)
	}
	if indexColumn.nullsOrdering != "" {
		column += fmt.Sprintf(" nulls %s", strings.ToLower(indexColumn.nullsOrdering))
	}
	if indexColumn.withoutOverlaps {
		column += " WITHOUT OVERLAPS"
	}
	return column
}

// generateCreateIndexStatement generates a CREATE INDEX statement from an Index struct.
// This is used to regenerate CREATE INDEX statements with proper schema-qualified table names.
func (d dialect) generateCreateIndexStatement(table QualifiedName, index Index) string {
	columns := util.TransformSlice(index.columns, d.generateIndexColumnDefinition)

	// Start building the statement
	// PostgreSQL syntax: CREATE [UNIQUE] INDEX [CONCURRENTLY] name ON table
	ddl := "CREATE"
	if index.unique {
		ddl += " UNIQUE"
	}
	ddl += " INDEX"
	if index.concurrently {
		ddl += " CONCURRENTLY"
	}
	if index.async {
		ddl += " ASYNC"
	}
	if !index.name.IsEmpty() {
		ddl += " " + d.escapeSQLIdent(index.name)
	}
	ddl += " ON " + d.escapeQualifiedName(table)

	// Add index method if specified (e.g., USING btree)
	if index.indexType != "" && !strings.EqualFold(index.indexType, "INDEX") &&
		!strings.EqualFold(index.indexType, "KEY") &&
		!strings.EqualFold(index.indexType, "PRIMARY KEY") &&
		!strings.EqualFold(index.indexType, "UNIQUE") {
		ddl += fmt.Sprintf(" USING %s", strings.ToLower(index.indexType))
	}

	ddl += fmt.Sprintf(" (%s)", strings.Join(columns, ", "))

	if len(index.included) > 0 {
		ddl += fmt.Sprintf(" INCLUDE (%s)", d.escapeAndJoinNames(index.included))
	}

	if index.nullsNotDistinct {
		ddl += " NULLS NOT DISTINCT"
	}

	// Add index options (WITH clause must come before WHERE in PostgreSQL)
	optionDef := d.generateIndexOptionDefinition(index.options)
	if optionDef != "" {
		ddl += optionDef
	}

	// Add WHERE clause for partial indexes
	if index.where != nil {
		if d.mode == GeneratorModePostgres {
			ddl += fmt.Sprintf(" WHERE %s", d.formatPostgresExpr(index.where))
		} else if d.legacyIgnoreQuotes {
			ddl += fmt.Sprintf(" WHERE %s", parser.String(index.where))
		} else {
			ddl += fmt.Sprintf(" WHERE %s", d.formatExprQuoteAware(index.where))
		}
	}

	return ddl
}

// removeConcurrentlyFromCreateIndex removes the keyword from a statement that has it, before any name
func removeConcurrentlyFromCreateIndex(statement string) string {
	const keyword = "CONCURRENTLY"
	pos := strings.Index(strings.ToUpper(statement), keyword)
	return statement[:pos] + strings.TrimLeft(statement[pos+len(keyword):], " ")
}

// insertConcurrentlyIntoCreateIndex inserts the CONCURRENTLY keyword into a CREATE INDEX statement.
// It handles both "CREATE INDEX" and "CREATE UNIQUE INDEX" statements.
func insertConcurrentlyIntoCreateIndex(statement string) string {
	upperStatement := strings.ToUpper(statement)
	if idx := strings.Index(upperStatement, "CREATE UNIQUE INDEX "); idx != -1 {
		insertPos := idx + len("CREATE UNIQUE INDEX ")
		return statement[:insertPos] + "CONCURRENTLY " + statement[insertPos:]
	}
	if idx := strings.Index(upperStatement, "CREATE INDEX "); idx != -1 {
		insertPos := idx + len("CREATE INDEX ")
		return statement[:insertPos] + "CONCURRENTLY " + statement[insertPos:]
	}
	// Fallback: return original statement
	return statement
}

// generateAddIndex generates DDL to add an index.
func (g *Generator) generateAddIndex(table QualifiedName, index Index) statement {
	if g.mode == GeneratorModeMssql && !index.primary {
		return createIndexStatement{d: g.dialect, table: table, index: index}
	}
	return g.alterTable(table, addIndexAction{index: index})
}

func (d dialect) generateIndexOptionDefinition(indexOptions []IndexOption) string {
	var optionDefinition string
	if len(indexOptions) > 0 {
		switch d.mode {
		case GeneratorModeMysql:
			// The vector index options M and DISTANCE come first, in this order
			ordered := slices.Clone(indexOptions)
			rank := func(option IndexOption) int {
				switch strings.ToUpper(option.optionName) {
				case "M":
					return 0
				case "DISTANCE":
					return 1
				}
				return 2
			}
			slices.SortStableFunc(ordered, func(a, b IndexOption) int { return rank(a) - rank(b) })
			for _, indexOption := range ordered {
				switch {
				case strings.EqualFold(indexOption.optionName, "M"):
					optionDefinition += fmt.Sprintf(" M=%s", indexOption.value.raw)
				case strings.EqualFold(indexOption.optionName, "DISTANCE"):
					optionDefinition += fmt.Sprintf(" DISTANCE=%s", indexOption.value.raw)
				case indexOption.optionName == "parser":
					optionDefinition += fmt.Sprintf(" WITH parser %s", indexOption.value.raw)
				case indexOption.optionName == "comment":
					optionDefinition += fmt.Sprintf(" COMMENT %s", parser.QuoteString(indexOption.value.raw, true))
				default:
					optionDefinition += fmt.Sprintf(" %s %s", indexOption.optionName, indexOption.value.raw)
				}
			}
		case GeneratorModeMssql:
			options := util.TransformSlice(indexOptions, func(indexOption IndexOption) string {
				var optionValue string
				switch indexOption.value.valueType {
				case ValueTypeBool:
					if indexOption.value.bitVal {
						optionValue = "ON"
					} else {
						optionValue = "OFF"
					}
				default:
					optionValue = indexOption.value.raw
				}
				return fmt.Sprintf("%s = %s", indexOption.optionName, optionValue)
			})
			optionDefinition = fmt.Sprintf(" WITH (%s)", strings.Join(options, ", "))
		case GeneratorModePostgres:
			options := util.TransformSlice(indexOptions, func(indexOption IndexOption) string {
				return fmt.Sprintf("%s = %s", indexOption.optionName, indexOption.value.raw)
			})
			optionDefinition = fmt.Sprintf(" WITH (%s)", strings.Join(options, ", "))
		}
	}
	return optionDefinition
}

func (d dialect) generateConstraintOptions(ConstraintOptions *ConstraintOptions) string {
	if ConstraintOptions != nil && ConstraintOptions.deferrable {
		if ConstraintOptions.initiallyDeferred {
			return " DEFERRABLE INITIALLY DEFERRED"
		} else {
			return " DEFERRABLE INITIALLY IMMEDIATE"
		}
	}
	return ""
}

func (d dialect) generateForeignKeyDefinition(foreignKey ForeignKey) string {
	// TODO: make string concatenation faster?

	definition := ""
	if !foreignKey.constraintName.IsEmpty() {
		definition = fmt.Sprintf("CONSTRAINT %s ", d.escapeSQLIdent(foreignKey.constraintName))
	}
	definition += "FOREIGN KEY "

	if !foreignKey.indexName.IsEmpty() {
		definition += fmt.Sprintf("%s ", d.escapeSQLIdent(foreignKey.indexName))
	}

	var indexColumns, referenceColumns []string
	for i, column := range foreignKey.indexColumns {
		escaped := d.escapeSQLIdent(column)
		if foreignKey.period && i == len(foreignKey.indexColumns)-1 {
			escaped = "PERIOD " + escaped
		}
		indexColumns = append(indexColumns, escaped)
	}
	for i, column := range foreignKey.referenceColumns {
		escaped := d.escapeSQLIdent(column)
		if foreignKey.period && i == len(foreignKey.referenceColumns)-1 {
			escaped = "PERIOD " + escaped
		}
		referenceColumns = append(referenceColumns, escaped)
	}

	definition += fmt.Sprintf("(%s) REFERENCES %s ", strings.Join(indexColumns, ", "), d.escapeQualifiedName(foreignKey.referenceTableName))
	if len(referenceColumns) > 0 {
		definition += fmt.Sprintf("(%s) ", strings.Join(referenceColumns, ", "))
	}

	if foreignKey.matchFull && d.mode == GeneratorModePostgres {
		definition += "MATCH FULL "
	}
	if len(foreignKey.onDelete) > 0 {
		definition += fmt.Sprintf("ON DELETE %s ", foreignKey.onDelete)
	}
	if len(foreignKey.onUpdate) > 0 {
		definition += fmt.Sprintf("ON UPDATE %s ", foreignKey.onUpdate)
	}

	if foreignKey.notForReplication {
		definition += "NOT FOR REPLICATION "
	}

	return strings.TrimSuffix(definition, " ")
}

func (d dialect) generateExclusionDefinition(exclusion Exclusion) string {
	if definition := exclusion.restored.definition; definition != "" {
		if exclusion.constraintName.IsEmpty() {
			return definition
		}
		return "CONSTRAINT " + d.escapeSQLIdent(exclusion.constraintName) + " " + definition
	}
	var ex []string
	for _, exclusionPair := range exclusion.exclusions {
		ex = append(ex, fmt.Sprintf("%s WITH %s", d.formatPostgresExpr(exclusionPair.expression), exclusionPair.operator))
	}
	// Unnamed: let PostgreSQL generate the name.
	var definition string
	if exclusion.constraintName.IsEmpty() {
		definition = fmt.Sprintf("EXCLUDE USING %s (%s)", exclusion.indexType, strings.Join(ex, ", "))
	} else {
		definition = fmt.Sprintf("CONSTRAINT %s EXCLUDE USING %s (%s)", d.escapeSQLIdent(exclusion.constraintName), exclusion.indexType, strings.Join(ex, ", "))
	}
	if exclusion.where != nil {
		definition += fmt.Sprintf(" WHERE (%s)", d.formatPostgresExpr(exclusion.where))
	}
	if exclusion.options.deferrable {
		definition += " DEFERRABLE"
	}
	if exclusion.options.initiallyDeferred {
		definition += " INITIALLY DEFERRED"
	}
	return definition
}

// generateRenameIndex generates DDL statements to rename an index.
func (g *Generator) generateRenameIndex(tableName QualifiedName, oldIndexName Ident, newIndexName Ident, desiredIndex *Index) []statement {
	ddls := []statement{}

	switch g.mode {
	case GeneratorModeMysql:
		ddls = append(ddls, g.alterTable(tableName, renameIndexAction{from: oldIndexName, to: newIndexName}))
	case GeneratorModePostgres:
		// Qualify the old index name with schema
		ddls = append(ddls, renameIndexStatement{d: g.dialect, table: tableName, from: oldIndexName, to: newIndexName})
	case GeneratorModeMssql:
		ddls = append(ddls, spRenameStatement{d: g.dialect, table: tableName, object: oldIndexName.Name, newName: newIndexName.Name, kind: "INDEX"})
	case GeneratorModeSQLite3:
		// SQLite doesn't support renaming indexes directly - drop and recreate
		if desiredIndex != nil {
			ddls = append(ddls,
				g.generateDropIndex(tableName, oldIndexName, desiredIndex.constraint),
				createIndexStatement{d: g.dialect, table: tableName, index: *desiredIndex},
			)
		} else {
			ddls = append(ddls, rawStatement(fmt.Sprintf("-- Warning: Cannot rename index %s to %s in SQLite without index definition",
				oldIndexName.Name, newIndexName.Name)))
		}
	}

	return ddls
}

// replaceIndex returns indexes with the one named name replaced by replacement.
func (g *Generator) replaceIndex(indexes []Index, name Ident, replacement Index) []Index {
	result := make([]Index, 0, len(indexes))
	for _, index := range indexes {
		if g.identsEqual(index.name, name) {
			result = append(result, replacement)
		} else {
			result = append(result, index)
		}
	}
	return result
}

func (g *Generator) generateDropIndex(tableName QualifiedName, indexName Ident, constraint bool) statement {
	switch g.mode {
	case GeneratorModeMysql:
		return g.alterTable(tableName, dropIndexAction{name: indexName})
	case GeneratorModePostgres, GeneratorModeMssql:
		if constraint {
			return g.alterTable(tableName, dropConstraintAction{name: indexName})
		}
	}
	return dropIndexStatement{d: g.dialect, table: tableName, name: indexName}
}

// escapeQualifiedName escapes a QualifiedName using quote-aware logic.
// Both schema and table names use quote-aware logic when legacy_ignore_quotes is false.
func (d dialect) escapeQualifiedName(name QualifiedName) string {
	switch d.mode {
	case GeneratorModePostgres, GeneratorModeMssql:
		// If schema is empty, don't add schema prefix
		if name.Schema.IsEmpty() {
			return d.escapeSQLIdent(name.Name)
		}
		schema := d.normalizeDefaultSchema(name.Schema)
		return d.escapeSQLIdent(schema) + "." + d.escapeSQLIdent(name.Name)
	default:
		return d.escapeSQLIdent(name.Name)
	}
}

// escapeTableName escapes a table name using quote-aware logic.
// Both schema and table names use quote-aware logic when legacy_ignore_quotes is false.
func (d dialect) escapeTableName(table *Table) string {
	return d.escapeQualifiedName(table.name)
}

// escapeColumnName escapes a column name using quote-aware logic.
func (d dialect) escapeColumnName(column *Column) string {
	return d.escapeSQLIdent(column.name)
}

// A DROP removes this metadata. Comparing against it would suppress the DDLs that restore a
// recreated view's metadata, and would emit REVOKE or COMMENT for a view that no longer exists.
func (g *Generator) forgetViewMetadata(view *View) {
	if g.mode != GeneratorModePostgres || !g.config.EnableDrop {
		return
	}
	indexes := view.indexes
	view.indexes = nil
	g.currentTriggers = slices.DeleteFunc(g.currentTriggers, func(trigger *Trigger) bool {
		return g.qualifiedNamesEqual(trigger.tableName, view.name)
	})
	g.currentPrivileges = slices.DeleteFunc(g.currentPrivileges, func(priv *GrantPrivilege) bool {
		return priv.objectType == "TABLE" && g.qualifiedNamesEqual(priv.tableName, view.name)
	})
	g.currentComments = slices.DeleteFunc(g.currentComments, func(comment *Comment) bool {
		// The name of the object, or of the table or view it is on, without the schema it may omit
		objectName := func(parts []Ident) QualifiedName {
			if len(parts) == 1 {
				return QualifiedName{Name: parts[0]}
			}
			return QualifiedName{Schema: parts[0], Name: parts[1]}
		}
		switch comment.comment.ObjectType {
		case "OBJECT_VIEW", "OBJECT_TABLE":
			return g.qualifiedNamesEqual(objectName(normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)), view.name)
		case "OBJECT_COLUMN":
			parts := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)
			return g.qualifiedNamesEqual(objectName(parts[:len(parts)-1]), view.name)
		case "OBJECT_TRIGGER":
			// The trigger's name comes first
			return g.qualifiedNamesEqual(objectName(normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)[1:]), view.name)
		case "OBJECT_INDEX":
			name := objectName(normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema))
			return slices.ContainsFunc(indexes, func(index Index) bool {
				return g.qualifiedNamesEqual(name, QualifiedName{Schema: view.name.Schema, Name: index.name})
			})
		}
		return false
	})
}

// restoreViewOwner gives a view that is about to be dropped and created again its owner back.
// The recreated view belongs to the connecting role, which would silently reassign an object the
// desired schema may say nothing about. A declaration that wants a different owner converges on
// top of this, in generateDDLsForSetTableOwner. ok is false for a view without a known owner.
func (g *Generator) restoreViewOwner(view *View) (s viewOwnerStatement, ok bool) {
	if view.owner == "" {
		return viewOwnerStatement{}, false
	}
	return viewOwnerStatement{d: g.dialect, viewType: view.viewType, name: view.name, owner: view.owner}, true
}

func (g *Generator) dropView(view *View) dropObjectStatement {
	kind := "VIEW"
	if view.viewType == "MATERIALIZED VIEW" {
		kind = "MATERIALIZED VIEW"
	}
	return dropObjectStatement{d: g.dialect, kind: kind, name: view.name}
}

// quotedCollationName writes an index collation. The legacy mode quotes a PostgreSQL name as written,
// as sqldef has always written it, and the quote-aware mode keeps the quotes as written.
func (d dialect) quotedCollationName(collation string) string {
	if d.mode == GeneratorModePostgres && d.legacyIgnoreQuotes {
		return strings.Join(util.TransformSlice(parser.PostgresNameParts(collation), func(part Ident) string {
			return d.forceEscapeSQLName(part.Name)
		}), ".")
	}
	return collation
}

func (d dialect) forceEscapeSQLName(name string) string {
	switch d.mode {
	case GeneratorModeMssql:
		escaped := strings.ReplaceAll(name, "]", "]]")
		return fmt.Sprintf("[%s]", escaped)
	case GeneratorModeMysql:
		escaped := strings.ReplaceAll(name, "`", "``")
		return fmt.Sprintf("`%s`", escaped)
	default: // standard SQL (PostgreSQL, SQLite)
		escaped := strings.ReplaceAll(name, "\"", "\"\"")
		return fmt.Sprintf("\"%s\"", escaped)
	}
}

// escapeSQLIdent escapes an Ident for SQL output, respecting the quote-aware normalization setting.
// When legacy_ignore_quotes is false:
//   - Quoted identifiers preserve their case and are always quoted in output
//   - Unquoted identifiers are normalized to lowercase and are NOT quoted in output
func (d dialect) escapeSQLIdent(ident Ident) string {
	return d.escapeSQLNameQuoteAware(ident.Name, ident.Quoted)
}

// escapeSQLNameQuoteAware escapes an identifier name for SQL output,
// taking into account whether it was originally quoted and the legacy_ignore_quotes setting.
func (d dialect) escapeSQLNameQuoteAware(name string, wasQuoted bool) string {
	// Legacy mode: always quote everything (backward compatible behavior)
	if d.legacyIgnoreQuotes {
		return d.forceEscapeSQLName(name)
	}

	// Quote-aware mode
	switch d.mode {
	case GeneratorModePostgres:
		if wasQuoted {
			// Originally quoted: preserve case and quote in output
			return d.forceEscapeSQLName(name)
		} else if folded := strings.ToLower(name); parser.IsPostgresReservedKeyword(folded) || parser.IsPostgresValueKeyword(folded) {
			// A reserved word is a name only where quoted, as PostgreSQL may have exported it
			return d.forceEscapeSQLName(folded)
		} else {
			// Originally unquoted: normalize to lowercase and don't quote
			return folded
		}
	default:
		if wasQuoted {
			// Originally quoted: preserve case and quote in output
			return d.forceEscapeSQLName(name)
		} else {
			// Originally unquoted: do nothing since the RDBMS here is case-insensitive
			return name
		}
	}
}

// identsEqual compares two Ident values (columns, indexes, constraints) for equality.
// This does NOT use MysqlLowerCaseTableNames because that only affects table names.
//
// When legacy_ignore_quotes is false (quote-aware mode for PostgreSQL):
//   - Unquoted identifiers are normalized to lowercase before comparison
//   - Quoted identifiers preserve their case
//   - `users` (unquoted) == `"users"` (quoted lowercase) because unquoted normalizes to lowercase
//   - `"Users"` (quoted) != `"users"` (quoted) because case differs
//
// When legacy_ignore_quotes is true or nil (legacy mode):
//   - Compare case-insensitively (backward compatible behavior)
func (g *Generator) identsEqual(a, b Ident) bool {
	return identsEqual(a, b, g.mode, g.legacyIgnoreQuotes)
}

// qualifiedNamesEqual compares two QualifiedName values for equality.
// An empty schema is treated as equivalent to the default schema.
// When legacy_ignore_quotes is true (or nil), schema names are compared case-insensitively.
// When legacy_ignore_quotes is false, schema names use quote-aware comparison
// (quoted "MySchema" is different from unquoted myschema).
func (g *Generator) qualifiedNamesEqual(a, b QualifiedName) bool {
	return qualifiedNamesEqual(a, b, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
}

// normalizeDefaultSchema returns an Ident for a schema, treating the default schema
// (e.g., "public") as unquoted when it's lowercase. This ensures consistent output where
// the default schema appears without quotes. For non-default schemas, the original
// quote status is preserved.
func (d dialect) normalizeDefaultSchema(schema Ident) Ident {
	if schema.IsEmpty() {
		return Ident{Name: d.defaultSchema, Quoted: false}
	}
	if strings.EqualFold(schema.Name, d.defaultSchema) && strings.ToLower(schema.Name) == schema.Name {
		return Ident{Name: d.defaultSchema, Quoted: false}
	}
	return schema
}

// escapeAndJoinNames escapes a list of names with comma separation
func (d dialect) escapeAndJoinNames(names []Ident) string {
	escapedNames := util.TransformSlice(names, func(ident Ident) string {
		return d.escapeSQLIdent(ident)
	})
	return strings.Join(escapedNames, ", ")
}

// validateAndEscapeGrantee validates and escapes a grantee name to prevent SQL injection
func (g *Generator) validateAndEscapeGrantee(grantee string) (string, error) {
	if err := validateGrantee(grantee); err != nil {
		return "", err
	}
	return g.escapeGrantee(grantee), nil
}

// validateGrantee rejects a grantee name that could inject SQL.
func validateGrantee(grantee string) error {
	// Check for potentially dangerous characters that shouldn't be in role names
	// PostgreSQL role names can contain letters, digits, underscores, and some special chars
	// but we'll be conservative to prevent injection
	// Note: quotes, backticks, and brackets are allowed as escapeSQLName handles them
	if strings.ContainsAny(grantee, ";\n\r\t\x00") {
		return fmt.Errorf("invalid characters in grantee name: %s", grantee)
	}
	return nil
}

func (d dialect) escapeGrantee(grantee string) string {
	// PUBLIC is a special keyword and should not be quoted
	if grantee == "PUBLIC" {
		return "PUBLIC"
	}
	// Use escapeSQLName which handles proper escaping including quotes/brackets/backticks
	return d.forceEscapeSQLName(grantee)
}

// normalizeOldObjectName creates a QualifiedName from a renamedFrom Ident,
// using the schema from the new object name if not specified.
func (g *Generator) normalizeOldObjectName(oldName Ident, newObject QualifiedName) QualifiedName {
	// Use the schema from the new object name
	return QualifiedName{
		Schema: newObject.Schema,
		Name:   oldName,
	}
}

// generateRenameTableDDL generates a DDL statement to rename a table.
// Uses quote-aware escaping for both old and new table names.
func (g *Generator) generateRenameTableDDL(oldTable QualifiedName, newTable QualifiedName) statement {
	if g.mode == GeneratorModeMssql {
		return spRenameStatement{d: g.dialect, table: oldTable, newName: newTable.Name.Name}
	}
	// The old name must be qualified and the new one must not be.
	return g.alterTable(oldTable, renameTableAction{to: newTable.Name})
}

func (g *Generator) notNull(column Column) bool {
	if column.notNull == nil {
		switch g.mode {
		case GeneratorModePostgres:
			return column.typeName == "serial" || column.typeName == "bigserial"
		default:
			return false
		}
	} else {
		return *column.notNull
	}
}

// isPrimaryKey checks if a column is part of the table's primary key.
//
// TODO: This function uses direct string comparison (indexColumn.ColumnName() == column.name.Name)
// instead of quote-aware comparison via identsEqual(). This could cause incorrect results
// when the column name and index column name have different case representations in the parsed SQL
// (e.g., column "UserId" vs PRIMARY KEY (userid)). In practice, this doesn't manifest for
// PostgreSQL because database exports normalize identifiers consistently. However, it could
// cause issues in offline mode where SQL is parsed directly without database normalization.
// Consider using g.identsEqual() or normalizeIdentKey() for correctness.
func (g *Generator) isPrimaryKey(column Column, table Table) bool {
	if column.keyOption == ColumnKeyPrimary {
		return true
	}

	for _, index := range table.indexes {
		if index.primary {
			for _, indexColumn := range index.columns {
				if indexColumn.ColumnName() == column.name.Name {
					return true
				}
			}
		}
	}
	return false
}

// Destructively modify table1 to have table2 columns and the given indexes
func (g *Generator) mergeTable(table1 *Table, table2 Table, indexes []Index) {
	// Update/add all columns from table2
	for _, column := range table2.columns {
		if current, ok := table1.columns[column.name.Name]; ok && g.mode == GeneratorModePostgres {
			// An omitted collation keeps the current one (see haveSameColumnCollation)
			merged := g.withKeptCollation(*current, *column)
			table1.columns[column.name.Name] = &merged
			continue
		}
		table1.columns[column.name.Name] = column
	}

	// Add indexes that don't exist in table1. An unnamed index here is one that was added
	// without a name, so there is nothing to deduplicate it by.
	for _, index := range indexes {
		if index.name.IsEmpty() || !slices.Contains(convertIndexesToIndexNames(table1.indexes), index.name.Name) {
			table1.indexes = append(table1.indexes, index)
		}
	}
}

func aggregateDDLsToSchema(ddls []DDL, mode GeneratorMode, defaultSchema string, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) (*AggregatedSchema, error) {
	aggregated := &AggregatedSchema{
		Tables:       []*Table{},
		PartitionOfs: []*CreatePartitionOf{},
		Views:        []*View{},
		Triggers:     []*Trigger{},
		Events:       []*Event{},
		Types:        []*Type{},
		Domains:      []*Domain{},
		Sequences:    []*CreateSequence{},
		Comments:     []*Comment{},
		Extensions:   []*Extension{},
		Schemas:      []*Schema{},
		Privileges:   []*GrantPrivilege{},
	}

	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateTable:
			table := stmt.table // copy table
			aggregated.Tables = append(aggregated.Tables, &table)
		case *CreatePartitionOf:
			// Copy the partition of statement
			partitionOf := *stmt
			aggregated.PartitionOfs = append(aggregated.PartitionOfs, &partitionOf)
		case *CreateIndex:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				view := findViewQuoteAware(aggregated.Views, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
				if view == nil {
					return nil, fmt.Errorf("CREATE INDEX is performed before CREATE TABLE: %s", ddl.Statement())
				}
				// TODO: check duplicated creation
				view.indexes = append(view.indexes, stmt.index)
			} else {
				// TODO: check duplicated creation
				table.indexes = append(table.indexes, stmt.index)
			}
		case *AddIndex:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				return nil, fmt.Errorf("ADD INDEX is performed before CREATE TABLE: %s", ddl.Statement())
			}
			// TODO: check duplicated creation
			table.indexes = append(table.indexes, stmt.index)
		case *AddPrimaryKey:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				return nil, fmt.Errorf("ADD PRIMARY KEY is performed before CREATE TABLE: %s", ddl.Statement())
			}

			newColumns := map[string]*Column{}
			for _, column := range table.columns {
				if column.name.Name == stmt.index.columns[0].ColumnName() { // TODO: multi-column primary key?
					column.keyOption = ColumnKeyPrimary
				}
				newColumns[column.name.Name] = column
			}
			table.columns = newColumns
		case *AddForeignKey:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				return nil, fmt.Errorf("ADD FOREIGN KEY is performed before CREATE TABLE: %s", ddl.Statement())
			}

			table.foreignKeys = append(table.foreignKeys, stmt.foreignKey)
		case *AddExclusion:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				return nil, fmt.Errorf("ADD EXCLUDE is performed before CREATE TABLE: %s", ddl.Statement())
			}

			table.exclusions = append(table.exclusions, stmt.exclusion)
		case *AddPolicy:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				return nil, fmt.Errorf("ADD POLICY performed before CREATE TABLE: %s", ddl.Statement())
			}

			table.policies = append(table.policies, stmt.policy)
		case *SetTableOwner:
			if stmt.sequence {
				index := slices.IndexFunc(aggregated.Sequences, func(sequence *CreateSequence) bool {
					return qualifiedNamesEqual(sequence.name, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
				})
				if index < 0 {
					return nil, fmt.Errorf("ALTER SEQUENCE ... OWNER TO performed before CREATE SEQUENCE: %s", ddl.Statement())
				}
				aggregated.Sequences[index].owner = stmt.owner
			} else if table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames); table != nil {
				table.owner = stmt.owner
			} else if view := findViewQuoteAware(aggregated.Views, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames); view != nil {
				view.owner = stmt.owner
			} else if partitionOf := findPartitionOfQuoteAware(aggregated.PartitionOfs, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames); partitionOf != nil {
				partitionOf.owner = stmt.owner
			} else if !stmt.ifExists {
				return nil, fmt.Errorf("ALTER TABLE ... OWNER TO performed before CREATE TABLE: %s", ddl.Statement())
			}
		case *SetColumnStatistics:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				if findPartitionOfQuoteAware(aggregated.PartitionOfs, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) != nil {
					return nil, fmt.Errorf("ALTER TABLE ... ALTER COLUMN ... SET STATISTICS is not supported for a partition: %s", ddl.Statement())
				}
				return nil, fmt.Errorf("ALTER TABLE ... ALTER COLUMN ... SET STATISTICS performed before CREATE TABLE: %s", ddl.Statement())
			}
			column := findColumnQuoteAware(table.columns, stmt.column, mode, legacyIgnoreQuotes)
			if column == nil {
				return nil, fmt.Errorf("ALTER TABLE ... ALTER COLUMN ... SET STATISTICS performed for a column that is not in CREATE TABLE: %s", ddl.Statement())
			}

			column.statisticsTarget = stmt.target
		case *SetRowLevelSecurity:
			table := findTableQuoteAware(aggregated.Tables, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
			if table == nil {
				return nil, fmt.Errorf("ALTER TABLE ... ROW LEVEL SECURITY performed before CREATE TABLE: %s", ddl.Statement())
			}

			if stmt.force {
				table.rlsForced = stmt.value
			} else {
				table.rlsEnabled = stmt.value
			}
		case *View:
			view := *stmt // copy view, so that SetTableOwner below does not write through to the DDL
			aggregated.Views = append(aggregated.Views, &view)
		case *Trigger:
			aggregated.Triggers = append(aggregated.Triggers, stmt)
		case *Event:
			aggregated.Events = append(aggregated.Events, stmt)
		case *Function:
			aggregated.Functions = append(aggregated.Functions, stmt)
		case *Type:
			aggregated.Types = append(aggregated.Types, stmt)
		case *Domain:
			aggregated.Domains = append(aggregated.Domains, stmt)
		case *CreateSequence:
			aggregated.Sequences = append(aggregated.Sequences, stmt)
		case *Comment:
			aggregated.Comments = append(aggregated.Comments, stmt)
		case *Extension:
			aggregated.Extensions = append(aggregated.Extensions, stmt)
		case *Schema:
			aggregated.Schemas = append(aggregated.Schemas, stmt)
		case *GrantPrivilege:
			merged := false
			for i, existing := range aggregated.Privileges {
				if qualifiedNamesEqual(existing.tableName, stmt.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) &&
					existing.withGrantOption == stmt.withGrantOption &&
					existing.objectType == stmt.objectType &&
					sameGranteeSet(existing.grantees, stmt.grantees) {
					aggregated.Privileges[i].privileges = mergePrivileges(existing.privileges, stmt.privileges)
					merged = true
					break
				}
			}
			if !merged {
				aggregated.Privileges = append(aggregated.Privileges, stmt)
			}
		case *RevokePrivilege:
			// Note: REVOKE statements in desired schemas are not recommended
			// The desired schema should describe the target state with GRANTs only
			// This case is kept for backwards compatibility but may be removed
		default:
			return nil, fmt.Errorf("unexpected ddl type in convertDDLsToTablesAndViews: %#v", stmt)
		}
	}
	return aggregated, nil
}

// grantStatementWithoutGrantOption splits a trailing " WITH GRANT OPTION" off a
// GRANT statement, so the grantee list is the end of what remains.
func grantStatementWithoutGrantOption(statement string) (body, tail string) {
	const withGrantOption = " WITH GRANT OPTION"
	if strings.HasSuffix(strings.ToUpper(statement), withGrantOption) {
		cut := len(statement) - len(withGrantOption)
		return statement[:cut], statement[cut:]
	}
	return statement, ""
}

// granteeTextInGrantStatement returns how statement spells grantee in its
// grantee list. The list is matched as a suffix rather than by looking for
// " TO ", because a quoted grantee name may contain " TO " itself. It reports
// false when the spelling cannot be recognized, so callers can leave the
// statement alone instead of rewriting it into something invalid.
func granteeTextInGrantStatement(statement, grantee string) (string, bool) {
	body, _ := grantStatementWithoutGrantOption(statement)
	quoted := `"` + strings.ReplaceAll(grantee, `"`, `""`) + `"`
	for _, candidate := range []string{quoted, grantee} {
		if strings.HasSuffix(body, " TO "+candidate) {
			return candidate, true
		}
	}
	return "", false
}

// appendGranteeToGrantStatement adds granteeText to the end of the grantee list
// of statement, keeping any trailing WITH GRANT OPTION last.
func appendGranteeToGrantStatement(statement, granteeText string) string {
	body, tail := grantStatementWithoutGrantOption(statement)
	return body + ", " + granteeText + tail
}

// grantObjectKeyword returns the SQL object keyword used in GRANT/REVOKE
// statements for the given privilege object type ("TABLE" by default).
func grantObjectKeyword(objectType string) string {
	if objectType == "SEQUENCE" {
		return "SEQUENCE"
	}
	return "TABLE"
}

// formatPrivilegeList renders privileges as they appear after GRANT or REVOKE.
func formatPrivilegeList(privileges []Privilege) string {
	return strings.Join(util.TransformSlice(privileges, Privilege.String), ", ")
}

func formatPrivilegesForGrant(privileges []Privilege) string {
	if len(privileges) == 1 && privileges[0].String() == "ALL" {
		return "ALL PRIVILEGES"
	}
	if len(privileges) == len(postgresTablePrivilegeList) {
		privMap := make(map[string]bool)
		for _, priv := range privileges {
			privMap[priv.String()] = true
		}
		allPresent := true
		for _, reqPriv := range postgresTablePrivilegeList {
			if !privMap[reqPriv] {
				allPresent = false
				break
			}
		}
		if allPresent {
			return "ALL PRIVILEGES"
		}
	}
	return formatPrivilegeList(privileges)
}

// sameGranteeSet reports whether two grantee lists contain the same grantees
// regardless of the order they were written in. GRANT ... TO a, b and
// GRANT ... TO b, a target the same grantees, so they must aggregate together.
func sameGranteeSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := slices.Clone(a)
	bs := slices.Clone(b)
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
}

// claimPrivilegeChanges returns the privileges whose change has not been
// emitted yet for the grantee on the desired object, and marks them emitted.
// Desired GRANTs are aggregated only when their grantee lists and grant options
// match, so a grantee can still appear in several of them (e.g. TO a, b and
// TO a). The changes for a grantee are derived from every desired GRANT on the
// object, so each of those statements would otherwise emit the same change.
func (g *Generator) claimPrivilegeChanges(action string, desired *GrantPrivilege, grantee string, privileges []Privilege) []Privilege {
	var claimed []Privilege
	for _, priv := range privileges {
		key := strings.Join([]string{action, desired.objectType, g.escapeQualifiedName(desired.tableName), grantee, priv.String()}, "|")
		if !g.emittedPrivileges[key] {
			g.emittedPrivileges[key] = true
			claimed = append(claimed, priv)
		}
	}
	return claimed
}

// desiredWithGrantOption reports whether any desired GRANT gives the grantee
// the privilege on the object WITH GRANT OPTION. PostgreSQL keeps the grant
// option when the same privilege is also granted without it, so such a GRANT
// decides the desired state even if another desired GRANT omits the option.
func (g *Generator) desiredWithGrantOption(desired *GrantPrivilege, grantee string, priv Privilege) bool {
	for _, other := range g.desiredPrivileges {
		if other.withGrantOption &&
			g.qualifiedNamesEqual(other.tableName, desired.tableName) &&
			other.objectType == desired.objectType &&
			slices.Contains(other.grantees, grantee) &&
			containsPrivilege(normalizePrivilegesForComparison(other.privileges, other.objectType), priv) {
			return true
		}
	}
	return false
}

func (g *Generator) generateDDLsForGrantPrivilege(desired *GrantPrivilege) ([]statement, error) {
	// Grantees should already be filtered by FilterPrivileges
	// If multiple grantees made it here, they all have the same privileges to grant

	var ddls []statement
	desiredNormalized := normalizePrivilegesForComparison(desired.privileges, desired.objectType)

	// Track REVOKE operations per grantee
	revokesByGrantee := make(map[string][]Privilege)
	// Track REVOKE GRANT OPTION FOR operations per grantee (downgrade: keep the
	// privilege but drop its grant option)
	revokeGrantOptionByGrantee := make(map[string][]Privilege)
	// Track GRANT operations grouped by privileges to grant
	type grantGroup struct {
		privileges []Privilege
		grantees   []string
	}
	grantsByPrivileges := make(map[string]*grantGroup) // privileges key -> grant group

	for _, grantee := range desired.grantees {
		// Keyed by the privilege's SQL spelling, which is canonical: the same
		// privilege written differently maps to the same key.
		existingPrivilegesMap := make(map[string]Privilege)
		// Per-privilege grant option state in the current schema.
		existingGrantableMap := make(map[string]bool)
		for _, currentPriv := range g.currentPrivileges {
			if g.qualifiedNamesEqual(currentPriv.tableName, desired.tableName) &&
				currentPriv.objectType == desired.objectType {
				if slices.Contains(currentPriv.grantees, grantee) {
					normalized := normalizePrivilegesForComparison(currentPriv.privileges, currentPriv.objectType)
					for _, priv := range normalized {
						existingPrivilegesMap[priv.String()] = priv
						if currentPriv.withGrantOption {
							existingGrantableMap[priv.String()] = true
						}
					}
				}
			}
		}

		var existingNormalized []Privilege
		for _, priv := range existingPrivilegesMap {
			existingNormalized = append(existingNormalized, priv)
		}
		if len(existingNormalized) > 0 {
			sortPrivilegesByCanonicalOrder(existingNormalized)
		}

		// The grant option matches only when every desired privilege already has
		// the desired grant option state in the current schema.
		grantOptionMatches := true
		for _, priv := range desiredNormalized {
			if existingGrantableMap[priv.String()] != g.desiredWithGrantOption(desired, grantee, priv) {
				grantOptionMatches = false
				break
			}
		}

		if len(existingNormalized) > 0 && equalPrivileges(existingNormalized, desiredNormalized) && grantOptionMatches {
			continue
		}

		var privilegesToRevoke []Privilege
		if len(existingNormalized) > 0 {
			desiredMap := make(map[string]bool)
			for _, priv := range desiredNormalized {
				desiredMap[priv.String()] = true
			}
			for _, priv := range existingNormalized {
				if !desiredMap[priv.String()] {
					// Before revoking, check if this privilege is granted by any other
					// desired GRANT statement for the same grantee and table
					grantedByOtherStatement := false
					for _, otherDesired := range g.desiredPrivileges {
						if g.qualifiedNamesEqual(otherDesired.tableName, desired.tableName) &&
							otherDesired.objectType == desired.objectType &&
							slices.Contains(otherDesired.grantees, grantee) {
							otherNormalized := normalizePrivilegesForComparison(otherDesired.privileges, otherDesired.objectType)
							if containsPrivilege(otherNormalized, priv) {
								grantedByOtherStatement = true
								break
							}
						}
					}
					if !grantedByOtherStatement {
						privilegesToRevoke = append(privilegesToRevoke, priv)
					}
				}
			}
			privilegesToRevoke = g.claimPrivilegeChanges("REVOKE", desired, grantee, privilegesToRevoke)
			if len(privilegesToRevoke) > 0 {
				sortPrivilegesByCanonicalOrder(privilegesToRevoke)
				revokesByGrantee[grantee] = privilegesToRevoke
			}
		}

		var privilegesToGrant []Privilege
		if len(existingNormalized) > 0 {
			existingMap := make(map[string]bool)
			for _, priv := range existingNormalized {
				existingMap[priv.String()] = true
			}
			for _, priv := range desiredNormalized {
				// Grant a privilege that is missing, or re-grant an existing one to
				// add the grant option (upgrade). Re-granting WITH GRANT OPTION is
				// idempotent in PostgreSQL.
				if !existingMap[priv.String()] || (desired.withGrantOption && !existingGrantableMap[priv.String()]) {
					privilegesToGrant = append(privilegesToGrant, priv)
				}
			}

			// Downgrade: a privilege kept in the desired schema but without its
			// current grant option needs REVOKE GRANT OPTION FOR.
			if !desired.withGrantOption {
				var toRevokeOption []Privilege
				for _, priv := range desiredNormalized {
					if existingGrantableMap[priv.String()] && !g.desiredWithGrantOption(desired, grantee, priv) {
						toRevokeOption = append(toRevokeOption, priv)
					}
				}
				toRevokeOption = g.claimPrivilegeChanges("REVOKE GRANT OPTION", desired, grantee, toRevokeOption)
				if len(toRevokeOption) > 0 {
					sortPrivilegesByCanonicalOrder(toRevokeOption)
					revokeGrantOptionByGrantee[grantee] = toRevokeOption
				}
			}
		} else {
			privilegesToGrant = slices.Clone(desiredNormalized)
		}
		grantAction := "GRANT WITH GRANT OPTION"
		if !desired.withGrantOption {
			grantAction = "GRANT"
			// The desired GRANT ... WITH GRANT OPTION for the same privilege grants it.
			privilegesToGrant = slices.DeleteFunc(privilegesToGrant, func(priv Privilege) bool {
				return g.desiredWithGrantOption(desired, grantee, priv)
			})
		}
		privilegesToGrant = g.claimPrivilegeChanges(grantAction, desired, grantee, privilegesToGrant)
		if len(privilegesToGrant) > 0 {
			privilegesCopy := slices.Clone(privilegesToGrant)
			sortPrivilegesByCanonicalOrder(privilegesCopy)
			privilegesKey := privilegeListKey(privilegesCopy)

			if group, exists := grantsByPrivileges[privilegesKey]; exists {
				group.grantees = append(group.grantees, grantee)
			} else {
				grantsByPrivileges[privilegesKey] = &grantGroup{
					privileges: privilegesToGrant,
					grantees:   []string{grantee},
				}
			}
		}
	}

	for grantee, privileges := range util.CanonicalMapIter(revokesByGrantee) {
		if err := validateGrantee(grantee); err != nil {
			return nil, err
		}
		ddls = append(ddls, revokeStatement{d: g.dialect, privileges: privileges, objectType: desired.objectType, object: desired.tableName, grantee: grantee})
	}

	for grantee, privileges := range util.CanonicalMapIter(revokeGrantOptionByGrantee) {
		if err := validateGrantee(grantee); err != nil {
			return nil, err
		}
		ddls = append(ddls, revokeStatement{d: g.dialect, privileges: privileges, grantOption: true, objectType: desired.objectType, object: desired.tableName, grantee: grantee})
	}

	var privilegeKeys []string
	for key := range grantsByPrivileges {
		privilegeKeys = append(privilegeKeys, key)
	}
	slices.Sort(privilegeKeys)

	for _, key := range privilegeKeys {
		group := grantsByPrivileges[key]
		escapedGrantees := []string{}
		for _, grantee := range group.grantees {
			escapedGrantee, err := g.validateAndEscapeGrantee(grantee)
			if err != nil {
				return nil, err
			}
			escapedGrantees = append(escapedGrantees, escapedGrantee)
		}
		slices.Sort(escapedGrantees)
		grant := fmt.Sprintf("GRANT %s ON %s %s TO %s",
			formatPrivilegesForGrant(group.privileges),
			grantObjectKeyword(desired.objectType),
			g.escapeQualifiedName(desired.tableName),
			strings.Join(escapedGrantees, ", "))
		if desired.withGrantOption {
			grant += " WITH GRANT OPTION"
		}
		ddls = append(ddls, rawStatement(grant))
	}

	// DO NOT update current privileges here - this breaks idempotency
	// The state should only be updated after DDLs are successfully applied

	return ddls, nil
}

func (g *Generator) generateDDLsForRevokePrivilege(desired *RevokePrivilege) ([]statement, error) {
	if g.config.ManagesPrivileges() && len(desired.grantees) > 0 {
		hasIncludedGrantee := false
		for _, grantee := range desired.grantees {
			if isManagedGrantee(g.config, grantee) {
				hasIncludedGrantee = true
				break
			}
		}
		if !hasIncludedGrantee {
			return nil, nil
		}
	}

	if err := validateGrantee(desired.grantees[0]); err != nil {
		return nil, err
	}
	revoke := revokeStatement{d: g.dialect, privileges: desired.privileges, spellAll: true, objectType: desired.objectType, object: desired.tableName, grantee: desired.grantees[0], cascade: desired.cascadeOption}

	// DO NOT update current privileges here - this breaks idempotency
	// The state should only be updated after DDLs are successfully applied

	return []statement{revoke}, nil
}

// containsPrivilege reports whether privileges holds priv, comparing the
// privileges by their canonical SQL spelling.
func containsPrivilege(privileges []Privilege, priv Privilege) bool {
	return slices.ContainsFunc(privileges, func(p Privilege) bool {
		return p.String() == priv.String()
	})
}

// privilegeListKey builds a map key identifying a list of privileges.
func privilegeListKey(privileges []Privilege) string {
	return strings.Join(util.TransformSlice(privileges, Privilege.String), ",")
}

// mergePrivileges returns the union of two privilege lists, in a deterministic
// order.
func mergePrivileges(a, b []Privilege) []Privilege {
	privMap := make(map[string]Privilege)
	for _, priv := range slices.Concat(a, b) {
		privMap[priv.String()] = priv
	}
	merged := make([]Privilege, 0, len(privMap))
	for _, priv := range util.CanonicalMapIter(privMap) {
		merged = append(merged, priv)
	}
	return merged
}

func equalPrivileges(a, b []Privilege) bool {
	if len(a) != len(b) {
		return false
	}
	aMap := make(map[string]bool)
	for _, priv := range a {
		aMap[priv.String()] = true
	}
	for _, priv := range b {
		if !aMap[priv.String()] {
			return false
		}
	}
	return true
}

func (g *Generator) findTableByName(tables []*Table, name QualifiedName) *Table {
	for _, table := range tables {
		if g.qualifiedNamesEqual(table.name, name) {
			return table
		}
	}
	return nil
}

// findPartitionOfQuoteAware finds a partition child using quote-aware comparison without
// requiring a Generator.
func findPartitionOfQuoteAware(partitionOfs []*CreatePartitionOf, name QualifiedName, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) *CreatePartitionOf {
	target := normalizeNameKey(name, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames)
	for _, partitionOf := range partitionOfs {
		if normalizeNameKey(partitionOf.tableName, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) == target {
			return partitionOf
		}
	}
	return nil
}

func (g *Generator) findPartitionOfByName(partitionOfs []*CreatePartitionOf, name QualifiedName) *CreatePartitionOf {
	for _, partitionOf := range partitionOfs {
		if g.qualifiedNamesEqual(partitionOf.tableName, name) {
			return partitionOf
		}
	}
	return nil
}

// findTableQuoteAware finds a table using quote-aware comparison without requiring a Generator.
func findTableQuoteAware(tables []*Table, name QualifiedName, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) *Table {
	for _, table := range tables {
		if qualifiedNamesEqual(table.name, name, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) {
			return table
		}
	}
	return nil
}

// findViewQuoteAware finds a view using quote-aware comparison without requiring a Generator.
func findViewQuoteAware(views []*View, name QualifiedName, defaultSchema string, mode GeneratorMode, legacyIgnoreQuotes bool, mysqlLowerCaseTableNames int) *View {
	for _, view := range views {
		if qualifiedNamesEqual(view.name, name, defaultSchema, mode, legacyIgnoreQuotes, mysqlLowerCaseTableNames) {
			return view
		}
	}
	return nil
}

// findColumnByName finds a column using quote-aware comparison
func (g *Generator) findColumnByName(columns map[string]*Column, name Ident) *Column {
	return findColumnQuoteAware(columns, name, g.mode, g.legacyIgnoreQuotes)
}

// findColumnQuoteAware finds a column using quote-aware comparison without requiring a Generator.
func findColumnQuoteAware(columns map[string]*Column, name Ident, mode GeneratorMode, legacyIgnoreQuotes bool) *Column {
	for _, column := range util.CanonicalMapIter(columns) {
		if identsEqual(column.name, name, mode, legacyIgnoreQuotes) {
			return column
		}
	}
	return nil
}

// findIndexByName finds an index by its identifier using quote-aware comparison.
func (g *Generator) findIndexByName(indexes []Index, name Ident) *Index {
	for _, index := range indexes {
		if g.identsEqual(index.name, name) {
			return &index
		}
	}
	return nil
}

func findIndexOptionByName(options []IndexOption, name string) *IndexOption {
	for _, option := range options {
		if option.optionName == name {
			return &option
		}
	}
	return nil
}

func (g *Generator) findCheckConstraintInTable(table *Table, constraintName Ident) *CheckDefinition {
	// First, look for table-level check constraints
	for _, check := range table.checks {
		if g.identsEqual(check.constraintName, constraintName) {
			return &check
		}
	}

	// Then, look for column-level check constraints
	for _, column := range table.columns {
		if column.check != nil && g.identsEqual(column.check.constraintName, constraintName) {
			return column.check
		}
	}

	return nil
}

func flattenPostgresChecks(table *Table) []postgresCheckEntry {
	checks := make([]postgresCheckEntry, 0, len(table.columns)+len(table.checks))
	for _, column := range getSortedColumns(table.columns) {
		if column.check == nil {
			continue
		}
		checks = append(checks, postgresCheckEntry{
			check: column.check,
			location: postgresCheckLocation{
				columnName: column.name,
				isColumn:   true,
			},
		})
	}
	for i := range table.checks {
		checks = append(checks, postgresCheckEntry{
			check:    &table.checks[i],
			location: postgresCheckLocation{},
		})
	}
	return checks
}

func (g *Generator) buildPostgresCheckMatchPlan(currentTable, desiredTable *Table) *postgresCheckMatchPlan {
	plan := &postgresCheckMatchPlan{
		dropped: map[int]bool{},
		current: flattenPostgresChecks(currentTable),
		desired: flattenPostgresChecks(desiredTable),
	}
	plan.currentToDesired, plan.desiredToCurrent = matchByNameThenDefinition(
		plan.current, plan.desired,
		func(entry postgresCheckEntry) (Ident, bool) { return entry.check.constraintName, true },
		g.identsEqual,
		func(current, desired postgresCheckEntry) bool {
			return g.areSameCheckDefinition(current.check, desired.check)
		},
	)
	return plan
}

// matchByNameThenDefinition pairs current and desired objects of a table, returning for each
// side the index of its counterpart on the other side, or -1. An object each side is excluded
// from, as ident reports with a false, stays unpaired. Each object is paired at most once.
// Named desired objects are paired by name first so that an unnamed desired object cannot
// consume a named desired object's identity; unnamed ones are then paired by definition.
func matchByNameThenDefinition[T any](current, desired []T, ident func(T) (Ident, bool), identsEqual func(a, b Ident) bool, sameDefinition func(current, desired T) bool) (currentToDesired, desiredToCurrent []int) {
	currentToDesired = make([]int, len(current))
	for i := range currentToDesired {
		currentToDesired[i] = -1
	}
	desiredToCurrent = make([]int, len(desired))
	for i := range desiredToCurrent {
		desiredToCurrent[i] = -1
	}

	match := func(desiredIndex int, same func(current, desired T) bool) {
		for currentIndex := range current {
			if currentToDesired[currentIndex] >= 0 {
				continue
			}
			if _, ok := ident(current[currentIndex]); !ok {
				continue
			}
			if !same(current[currentIndex], desired[desiredIndex]) {
				continue
			}
			currentToDesired[currentIndex] = desiredIndex
			desiredToCurrent[desiredIndex] = currentIndex
			return
		}
	}
	sameName := func(current, desired T) bool {
		currentName, _ := ident(current)
		desiredName, _ := ident(desired)
		return identsEqual(currentName, desiredName)
	}

	for desiredIndex := range desired {
		if name, ok := ident(desired[desiredIndex]); ok && !name.IsEmpty() {
			match(desiredIndex, sameName)
		}
	}
	for desiredIndex := range desired {
		if name, ok := ident(desired[desiredIndex]); ok && name.IsEmpty() {
			match(desiredIndex, sameDefinition)
		}
	}
	return currentToDesired, desiredToCurrent
}

func (g *Generator) postgresCheckMatchPlan(currentTable, desiredTable *Table) *postgresCheckMatchPlan {
	key := normalizeNameKey(desiredTable.name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	if plan := g.postgresCheckPlans[key]; plan != nil {
		return plan
	}
	plan := g.buildPostgresCheckMatchPlan(currentTable, desiredTable)
	g.postgresCheckPlans[key] = plan
	return plan
}

func (g *Generator) postgresCheckNeedsDrop(plan *postgresCheckMatchPlan, currentIndex int) bool {
	desiredIndex := plan.currentToDesired[currentIndex]
	return desiredIndex < 0 || !g.areSameCheckDefinition(plan.current[currentIndex].check, plan.desired[desiredIndex].check)
}

func (g *Generator) postgresCheckNeedsAdd(plan *postgresCheckMatchPlan, desiredIndex int) bool {
	currentIndex := plan.desiredToCurrent[desiredIndex]
	return currentIndex < 0 || !g.areSameCheckDefinition(plan.current[currentIndex].check, plan.desired[desiredIndex].check)
}

func (g *Generator) postgresColumnCheckCanBeAddedInline(plan *postgresCheckMatchPlan, currentTable, desiredTable *Table, columnName Ident) bool {
	for desiredIndex, desired := range plan.desired {
		if desired.location.isColumn && g.identsEqual(desired.location.columnName, columnName) {
			return plan.desiredToCurrent[desiredIndex] < 0 && desired.check.constraintName.IsEmpty() && desired.check.restored.definition == "" &&
				!g.readsOtherAddedGeneratedColumn(desired.check.definition, currentTable, desiredTable, columnName)
		}
	}
	panic("PostgreSQL desired column CHECK constraint not found")
}

func (g *Generator) generatePostgresCheckAddDDL(table *Table, check *CheckDefinition) statement {
	return g.alterTable(table.name, addCheckAction{name: check.constraintName, expr: check.definition, noInherit: check.noInherit, restored: check.restored})
}

func (g *Generator) generatePostgresCheckDropDDL(table *Table, check *CheckDefinition) (statement, error) {
	if check.constraintName.IsEmpty() {
		return nil, fmt.Errorf("cannot drop unnamed PostgreSQL CHECK constraint on table %s: the current schema does not contain the constraint name required by DROP CONSTRAINT; export the current schema from a live database or specify the constraint name explicitly", g.escapeTableName(table))
	}
	return g.alterTable(table.name, dropConstraintAction{name: check.constraintName}), nil
}

func (g *Generator) generatePostgresCheckDDLs(currentTable, desiredTable *Table) ([]statement, error) {
	plan := g.postgresCheckMatchPlan(currentTable, desiredTable)
	ddls := []statement{}
	for currentIndex, current := range plan.current {
		if plan.dropped[currentIndex] || !g.postgresCheckNeedsDrop(plan, currentIndex) {
			continue
		}
		dropDDL, err := g.generatePostgresCheckDropDDL(desiredTable, current.check)
		if err != nil {
			return nil, err
		}
		ddls = append(ddls, dropDDL)
	}
	for desiredIndex, desired := range plan.desired {
		if !g.postgresCheckNeedsAdd(plan, desiredIndex) {
			continue
		}
		if desired.location.isColumn && g.findColumnByName(currentTable.columns, desired.location.columnName) == nil {
			desiredColumn := g.findColumnByName(desiredTable.columns, desired.location.columnName)
			if desiredColumn == nil {
				panic("PostgreSQL desired CHECK constraint column not found")
			}
			regularColumnAddition := desiredColumn.renamedFrom.IsEmpty() || g.findColumnByName(currentTable.columns, desiredColumn.renamedFrom) == nil
			if regularColumnAddition && g.postgresColumnCheckCanBeAddedInline(plan, currentTable, desiredTable, desired.location.columnName) {
				continue
			}
		}
		ddls = append(ddls, g.generatePostgresCheckAddDDL(desiredTable, desired.check))
	}
	plan.generated = true
	return ddls, nil
}

// foldPostgresCreateTableIndexes drops each unnamed index constraint of a CREATE TABLE that
// PostgreSQL does not create: one with the definition of a named one, or of an earlier unnamed
// one, in the same statement. PostgreSQL creates a single index for them, under the name if one
// is given. Separate statements are not folded.
func (g *Generator) foldPostgresCreateTableIndexes(ddls []DDL) {
	for _, ddl := range ddls {
		createTable, ok := ddl.(*CreateTable)
		if !ok {
			continue
		}
		indexes := createTable.table.indexes
		folded := make([]Index, 0, len(indexes))
		for i, index := range indexes {
			if !g.isFoldedPostgresCreateTableIndex(createTable.table.columns, indexes, i) {
				folded = append(folded, index)
			}
		}
		createTable.table.indexes = folded
	}
}

func (g *Generator) isFoldedPostgresCreateTableIndex(columns map[string]*Column, indexes []Index, i int) bool {
	index := indexes[i]
	if index.primary || !index.name.IsEmpty() {
		return false
	}
	for j, other := range indexes {
		if j == i || other.primary || (j > i && other.name.IsEmpty()) {
			continue
		}
		if g.areSameIndexes(columns, other, index) {
			return true
		}
	}
	return false
}

func (g *Generator) buildPostgresIndexMatchPlan(columns map[string]*Column, currentIndexes, desiredIndexes []Index) *postgresIndexMatchPlan {
	plan := &postgresIndexMatchPlan{
		columns: columns,
		// Sorted by name so that, of current indexes with the same definition, the first one by
		// name is kept and the rest are dropped.
		current: sortIndexesByName(currentIndexes),
		desired: slices.Clone(desiredIndexes),
	}
	// A primary key is diffed with the table, not matched here.
	plan.currentToDesired, plan.desiredToCurrent = matchByNameThenDefinition(
		plan.current, plan.desired,
		func(index Index) (Ident, bool) { return index.name, !index.primary },
		g.identsEqual,
		func(current, desired Index) bool { return g.areSameIndexes(columns, current, desired) },
	)
	plan.claimed = make([]bool, len(plan.desired))
	return plan
}

// postgresIndexMatchPlan returns the plan of the table or materialized view, building it on
// first use. The first use must come before this run adds any index to currentIndexes.
func (g *Generator) postgresIndexMatchPlan(name QualifiedName, columns map[string]*Column, currentIndexes, desiredIndexes []Index) *postgresIndexMatchPlan {
	key := normalizeNameKey(name, g.defaultSchema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	if plan := g.postgresIndexPlans[key]; plan != nil {
		return plan
	}
	plan := g.buildPostgresIndexMatchPlan(columns, currentIndexes, desiredIndexes)
	g.postgresIndexPlans[key] = plan
	return plan
}

func (g *Generator) postgresTableIndexPlan(currentTable *Table) *postgresIndexMatchPlan {
	desiredTable := g.findTableByName(g.desiredTables, currentTable.name)
	return g.postgresIndexMatchPlan(currentTable.name, currentTable.columns, currentTable.indexes, desiredTable.indexes)
}

// claimPostgresIndex takes the next unnamed desired index of the plan with the definition of
// desiredIndex and returns the current index it matched, or nil if it has to be added. Unnamed
// indexes with the same definition are interchangeable, so which of them is taken does not matter.
func (g *Generator) claimPostgresIndex(plan *postgresIndexMatchPlan, desiredIndex Index) *Index {
	for i, desired := range plan.desired {
		if plan.claimed[i] || desired.primary || !desired.name.IsEmpty() || !g.areSameIndexes(plan.columns, desired, desiredIndex) {
			continue
		}
		plan.claimed[i] = true
		if currentIndex := plan.desiredToCurrent[i]; currentIndex >= 0 {
			return &plan.current[currentIndex]
		}
		return nil
	}
	panic("PostgreSQL desired index not found")
}

// claimCreatedTablePostgresIndexes plans a table created in this run. Its inline indexes are
// added by the CREATE TABLE itself, so they are claimed before a later statement with the same
// definition could be matched to one of them.
func (g *Generator) claimCreatedTablePostgresIndexes(table Table) {
	if g.mode != GeneratorModePostgres {
		return
	}
	desiredTable := g.findTableByName(g.desiredTables, table.name)
	plan := g.postgresIndexMatchPlan(table.name, table.columns, nil, desiredTable.indexes)
	for _, index := range table.indexes {
		if !index.primary && index.name.IsEmpty() {
			g.claimPostgresIndex(plan, index)
		}
	}
}

func (g *Generator) unnamedPostgresIndexDropError(tableName QualifiedName, index Index) error {
	if index.constraint {
		return fmt.Errorf("cannot drop unnamed PostgreSQL UNIQUE constraint on table %s: the current schema does not contain the constraint name required by DROP CONSTRAINT; export the current schema from a live database or specify the constraint name explicitly", g.escapeQualifiedName(tableName))
	}
	return fmt.Errorf("cannot drop unnamed PostgreSQL index on table %s: the current schema does not contain the index name required by DROP INDEX; export the current schema from a live database or specify the index name explicitly", g.escapeQualifiedName(tableName))
}

// findCheckConstraintByName finds a CHECK constraint in a list by name
func (g *Generator) findCheckConstraintByName(checks []CheckDefinition, constraintName Ident) *CheckDefinition {
	for _, check := range checks {
		if g.identsEqual(check.constraintName, constraintName) {
			return &check
		}
	}
	return nil
}

// findCheckConstraintByDefinitionInList finds a CHECK constraint in a list by comparing definitions
func (g *Generator) findCheckConstraintByDefinitionInList(checks []CheckDefinition, check *CheckDefinition) *CheckDefinition {
	if check == nil {
		return nil
	}

	for _, currentCheck := range checks {
		if g.areSameCheckDefinition(&currentCheck, check) {
			return &currentCheck
		}
	}
	return nil
}

// findCheckConstraintByDefinition finds a CHECK constraint in a table by comparing definitions.
// This is used for MySQL when column-level CHECKs are converted to table-level CONSTRAINTs
// with auto-generated names.
func (g *Generator) findCheckConstraintByDefinition(table *Table, check *CheckDefinition) *CheckDefinition {
	if check == nil {
		return nil
	}

	// Search table-level checks
	for _, currentCheck := range table.checks {
		if g.areSameCheckDefinition(&currentCheck, check) {
			return &currentCheck
		}
	}

	// Search column-level checks
	for _, column := range table.columns {
		if column.check != nil && g.areSameCheckDefinition(column.check, check) {
			return column.check
		}
	}

	return nil
}

// findForeignKeyByName finds a foreign key by its constraint name. PostgreSQL names every foreign
// key, so an unnamed one is never found by name there; it is matched by columns instead.
func (g *Generator) findForeignKeyByName(foreignKeys []ForeignKey, constraintName Ident) *ForeignKey {
	if g.mode == GeneratorModePostgres && constraintName.IsEmpty() {
		return nil
	}
	for _, foreignKey := range foreignKeys {
		if g.identsEqual(foreignKey.constraintName, constraintName) {
			return &foreignKey
		}
	}
	return nil
}

// findForeignKeyByColumns finds a foreign key by matching its columns and reference table/columns.
// This is used when the desired FK has no explicit constraint name, to match against existing FKs
// that may have auto-generated names (e.g., MySQL's "table_ibfk_N" pattern).
func (g *Generator) findForeignKeyByColumns(foreignKeys []ForeignKey, desired ForeignKey) *ForeignKey {
	for i := range foreignKeys {
		fk := &foreignKeys[i]
		if g.foreignKeysMatchByColumns(*fk, desired) {
			return fk
		}
	}
	return nil
}

// findMatchingDesiredForeignKey finds an unnamed desired foreign key that the current FK (with an
// auto-generated name) stands for, to decide whether the current FK should be kept or dropped.
// MySQL and MSSQL match by source columns only: an FK whose reference changed is recreated under
// the same generated name, so it must not be dropped here. PostgreSQL adds such an FK under a name
// of the server's choosing, so the current one is kept only if the whole reference matches.
func (g *Generator) findMatchingDesiredForeignKey(desiredForeignKeys []ForeignKey, current ForeignKey) *ForeignKey {
	match := g.foreignKeysMatchBySourceColumns
	if g.mode == GeneratorModePostgres {
		match = g.foreignKeysMatchByColumns
	}
	for i := range desiredForeignKeys {
		fk := &desiredForeignKeys[i]
		// Only match against desired FKs that don't have explicit names
		if !fk.constraintName.IsEmpty() {
			continue
		}
		if match(*fk, current) {
			return fk
		}
	}
	return nil
}

// foreignKeysMatchBySourceColumns checks if two foreign keys have the same source columns.
// This is used to determine if an FK should be kept for modification (even if reference table changes).
func (g *Generator) foreignKeysMatchBySourceColumns(fk1, fk2 ForeignKey) bool {
	if len(fk1.indexColumns) != len(fk2.indexColumns) {
		return false
	}
	for j, col := range fk1.indexColumns {
		if !g.identsEqual(col, fk2.indexColumns[j]) {
			return false
		}
	}
	return true
}

// foreignKeysMatchByColumns checks if two foreign keys match by their columns and reference table/columns.
func (g *Generator) foreignKeysMatchByColumns(fk1, fk2 ForeignKey) bool {
	// Match by index columns
	if len(fk1.indexColumns) != len(fk2.indexColumns) {
		return false
	}
	for j, col := range fk1.indexColumns {
		if !g.identsEqual(col, fk2.indexColumns[j]) {
			return false
		}
	}

	// Match by reference table
	if !g.sameTable(fk1.referenceTableName, fk2.referenceTableName) {
		return false
	}

	// Match by reference columns
	return g.haveSameReferencedColumns(fk1, fk2)
}

// indexSupportsUnnamedForeignKey checks if an index supports an unnamed foreign key.
// MySQL creates implicit indexes for foreign keys, named after the first column.
// TiDB creates implicit indexes with names like fk_1, fk_2, etc.
// This function checks if the index supports any unnamed FK by:
// 1. Matching index name to the FK's first column (MySQL behavior)
// 2. Matching index columns to the FK's columns (TiDB and general case)
func (g *Generator) indexSupportsUnnamedForeignKey(index Index, foreignKeys []ForeignKey) bool {
	for _, fk := range foreignKeys {
		// Only check unnamed FKs
		if !fk.constraintName.IsEmpty() {
			continue
		}
		if len(fk.indexColumns) > 0 {
			// Check if index name matches the first column of the FK (MySQL behavior)
			if g.identsEqual(index.name, fk.indexColumns[0]) {
				return true
			}
			// Check if index columns match the FK columns (TiDB behavior: fk_N naming)
			if g.indexColumnsMatchForeignKey(index, fk) {
				return true
			}
		}
	}
	return false
}

// indexColumnsMatchForeignKey checks if the index columns match the foreign key columns.
func (g *Generator) indexColumnsMatchForeignKey(index Index, fk ForeignKey) bool {
	if len(index.columns) != len(fk.indexColumns) {
		return false
	}
	for i, col := range index.columns {
		if !g.identsEqual(NewIdentWithQuoteDetected(col.ColumnName()), fk.indexColumns[i]) {
			return false
		}
	}
	return true
}

// findForeignKeysReferencingTable finds all foreign keys from all tables that reference the given table
func (g *Generator) findForeignKeysReferencingTable(referencedTable QualifiedName) []struct {
	tableName  QualifiedName
	foreignKey ForeignKey
} {
	var referencingFKs []struct {
		tableName  QualifiedName
		foreignKey ForeignKey
	}

	// Check all current tables for foreign keys that reference this table
	for _, table := range g.currentTables {
		for _, fk := range table.foreignKeys {
			if g.qualifiedNamesEqual(fk.referenceTableName, referencedTable) {
				referencingFKs = append(referencingFKs, struct {
					tableName  QualifiedName
					foreignKey ForeignKey
				}{
					tableName:  table.name,
					foreignKey: fk,
				})
			}
		}
	}

	return referencingFKs
}

func (g *Generator) findExclusionByName(exclusions []Exclusion, constraintName Ident) *Exclusion {
	for _, exclusion := range exclusions {
		if g.identsEqual(exclusion.constraintName, constraintName) {
			return &exclusion
		}
	}
	return nil
}

func (g *Generator) findPolicyByName(policies []Policy, name Ident) *Policy {
	for _, policy := range policies {
		if g.identsEqual(policy.name, name) {
			return &policy
		}
	}
	return nil
}

func (g *Generator) findViewByName(views []*View, name QualifiedName) *View {
	for _, view := range views {
		if g.qualifiedNamesEqual(view.name, name) {
			return view
		}
	}
	return nil
}

func (g *Generator) findTrigger(triggers []*Trigger, target *Trigger) *Trigger {
	for _, trigger := range triggers {
		// The triggers of different tables may have the same name in PostgreSQL
		if g.qualifiedNamesEqual(trigger.name, target.name) && (g.mode != GeneratorModePostgres || g.sameTable(trigger.tableName, target.tableName)) {
			return trigger
		}
	}
	return nil
}

// isPartitionTrigger reports whether PostgreSQL makes a trigger itself for that of a partitioned table.
// Schemas that older versions exported have both.
func (g *Generator) isPartitionTrigger(trigger *Trigger) bool {
	var parent QualifiedName
	if partition := g.findPartitionOfByName(g.desiredPartitionOfs, trigger.tableName); partition != nil {
		parent = partition.parentTable
	} else if table, ok := g.config.PostgresPartitionTriggers[trigger.tableName.Schema.Name+"."+trigger.tableName.Name.Name+"."+trigger.name.Name.Name]; ok {
		// pgquery reads a partition as a table of its own
		parent = table
	} else {
		return false
	}
	return slices.ContainsFunc(g.desiredTriggers, func(other *Trigger) bool {
		return g.identsEqual(other.name.Name, trigger.name.Name) && g.qualifiedNamesEqual(other.tableName, parent) && hasCopies(other)
	}) || g.isPartitionTrigger(&Trigger{name: trigger.name, tableName: parent})
}

// keepMatchFull has the desired foreign keys without a MATCH keep the MATCH FULL of the database when they
// are added again, as MATCH is not compared
func (g *Generator) keepMatchFull(desiredDDLs []DDL, currentTables []*Table, foreignKeysToSkippedTables []*AddForeignKey) {
	for _, ddl := range desiredDDLs {
		create, ok := ddl.(*CreateTable)
		if !ok {
			continue
		}
		var currentForeignKeys []ForeignKey
		was := func(name QualifiedName) bool {
			return g.qualifiedNamesEqual(name, create.table.name) ||
				!create.table.renamedFrom.IsEmpty() && g.qualifiedNamesEqual(name, g.normalizeOldObjectName(create.table.renamedFrom, create.table.name))
		}
		for _, table := range currentTables {
			if was(table.name) {
				currentForeignKeys = append(currentForeignKeys, table.foreignKeys...)
			}
		}
		for _, add := range foreignKeysToSkippedTables {
			if was(add.tableName) {
				currentForeignKeys = append(currentForeignKeys, add.foreignKey)
			}
		}
		keep := func(foreignKey *ForeignKey) {
			foreignKey.matchFull = foreignKey.matchFull || !foreignKey.hasMatch && slices.ContainsFunc(currentForeignKeys, func(current ForeignKey) bool {
				if foreignKey.constraintName.IsEmpty() {
					return current.matchFull && slices.EqualFunc(current.indexColumns, foreignKey.indexColumns, g.identsEqual)
				}
				return current.matchFull && g.identsEqual(current.constraintName, foreignKey.constraintName)
			})
		}
		for i := range create.table.foreignKeys {
			keep(&create.table.foreignKeys[i])
		}
		for _, ddl := range desiredDDLs {
			if add, ok := ddl.(*AddForeignKey); ok && g.qualifiedNamesEqual(add.tableName, create.table.name) {
				keep(&add.foreignKey)
			}
		}
	}
}

// leaveUnknownReferences takes REFERENCES without columns to a table that the schema lacks out of the foreign
// keys to compare, as psqldef drops such a table along with the foreign keys to it
func (g *Generator) leaveUnknownReferences(desiredDDLs []DDL) {
	hasTable := func(name QualifiedName) bool {
		return slices.ContainsFunc(desiredDDLs, func(ddl DDL) bool {
			switch ddl := ddl.(type) {
			case *CreateTable:
				return g.qualifiedNamesEqual(ddl.table.name, name)
			case *CreatePartitionOf:
				return g.qualifiedNamesEqual(ddl.tableName, name)
			}
			return false
		})
	}
	isUnmanaged := func(name QualifiedName) bool {
		return skipTables([]string{name.RawString()}, g.config) || len(g.config.TargetSchema) > 0 && !slices.Contains(g.config.TargetSchema, name.Schema.Name)
	}
	for _, ddl := range desiredDDLs {
		create, ok := ddl.(*CreateTable)
		if !ok {
			continue
		}
		create.table.foreignKeys = slices.DeleteFunc(create.table.foreignKeys, func(foreignKey ForeignKey) bool {
			name := foreignKey.referenceTableName
			if !foreignKey.inline || len(foreignKey.referenceColumns) > 0 ||
				hasTable(name) || isUnmanaged(name) {
				return false
			}
			slog.Warn("psqldef does not add the foreign key of a column, as the schema lacks the table that it references",
				"table", create.table.name.RawString(), "column", foreignKey.indexColumns[0].Name, "references", name.RawString())
			column := g.findColumnByName(create.table.columns, foreignKey.indexColumns[0])
			if column.references.IsEmpty() {
				column.references = foreignKey.referenceTableName.Name
			}
			return true
		})
	}
}

// foldPrimaryKeys puts the primary keys that ALTER TABLE adds into the CREATE TABLE statements
func (g *Generator) foldPrimaryKeys(ddls []DDL) []DDL {
	return slices.DeleteFunc(ddls, func(ddl DDL) bool {
		add, ok := ddl.(*AddPrimaryKey)
		if !ok {
			return false
		}
		for _, ddl := range ddls {
			if create, ok := ddl.(*CreateTable); ok && g.qualifiedNamesEqual(create.table.name, add.tableName) {
				create.table.indexes = append(create.table.indexes, add.index)
				return true
			}
		}
		return false
	})
}

// alignPartitions reads the partitions of the current schema as those of the desired one where pgquery
// has read them as tables of their own
func (g *Generator) alignPartitions(desiredDDLs, currentDDLs []DDL) {
	for i, ddl := range currentDDLs {
		create, ok := ddl.(*CreateTable)
		if !ok || len(create.table.columns) > 0 {
			continue
		}
		for _, ddl := range desiredDDLs {
			if partition, ok := ddl.(*CreatePartitionOf); ok && g.qualifiedNamesEqual(partition.tableName, create.table.name) {
				currentDDLs[i] = &CreatePartitionOf{statement: create.statement, tableName: create.table.name, parentTable: partition.parentTable}
			}
		}
	}
}

// sourceOfPartitionTrigger returns the current trigger of a partitioned table that a trigger with the
// name on a partition comes from, or nil
func (g *Generator) sourceOfPartitionTrigger(trigger *Trigger) *Trigger {
	table, isCopy := trigger.tableName, false
	for {
		parent, ok := g.config.PostgresPartitionTriggers[table.Schema.Name+"."+table.Name.Name+"."+trigger.name.Name.Name]
		if !ok {
			break
		}
		table, isCopy = parent, true
	}
	if !isCopy {
		return nil
	}
	return g.findTrigger(g.currentTriggers, &Trigger{name: trigger.name, tableName: table})
}

// isTriggerCopy reports whether PostgreSQL made a current trigger of a partition for that of the
// partitioned table, along with which it drops it
func (g *Generator) isTriggerCopy(trigger *Trigger) bool {
	if _, ok := g.config.PostgresPartitionTriggers[trigger.tableName.Schema.Name+"."+trigger.tableName.Name.Name+"."+trigger.name.Name.Name]; ok {
		return true
	}
	partition := g.findPartitionOfByName(g.currentPartitionOfs, trigger.tableName)
	if partition == nil {
		return false
	}
	source := g.findTrigger(g.currentTriggers, &Trigger{name: trigger.name, tableName: partition.parentTable})
	return source != nil && hasCopies(source)
}

// hasCopies reports whether PostgreSQL gives the partitions a trigger of their table too
func hasCopies(trigger *Trigger) bool {
	return normalizeTriggerForEach(trigger.forEach) == "ROW"
}

// sameTable reports whether two names are those of one table, which this run may rename
func (g *Generator) sameTable(a, b QualifiedName) bool {
	return g.qualifiedNamesEqual(a, b) || slices.ContainsFunc(g.renamedTables, func(names [2]QualifiedName) bool {
		return g.qualifiedNamesEqual(names[0], a) && g.qualifiedNamesEqual(names[1], b) ||
			g.qualifiedNamesEqual(names[0], b) && g.qualifiedNamesEqual(names[1], a)
	})
}

func (g *Generator) findRenamedTables() [][2]QualifiedName {
	var renamed [][2]QualifiedName
	for _, desired := range g.desiredTables {
		if desired.renamedFrom.IsEmpty() || g.findTableByName(g.currentTables, desired.name) != nil {
			continue
		}
		if from := g.normalizeOldObjectName(desired.renamedFrom, desired.name); g.findTableByName(g.currentTables, from) != nil {
			renamed = append(renamed, [2]QualifiedName{from, desired.name})
		}
	}
	return renamed
}

// findType finds a type by matching both schema and name with quote-aware comparison.
// This handles both exact matches and case-insensitive matches for unquoted names.
func (g *Generator) findType(types []*Type, desiredType *Type) *Type {
	for _, createType := range types {
		if g.qualifiedNamesEqual(createType.name, desiredType.name) {
			return createType
		}
	}
	return nil
}

// isEnumCastableStringType reports whether typeName is a PostgreSQL string-like
// type that can be safely cast to/from an enum via "USING col::enum" for both
// empty and populated tables.
//
// Fixed-length character(N) / bpchar is intentionally excluded: its values are
// space-padded on the right, so "USING col::enum" would compare e.g.
// 'active  ' against enum labels and fail at runtime. Supporting it would
// require emitting rtrim() inside USING, which silently corrupts enum labels
// that legitimately end with whitespace.
func isEnumCastableStringType(typeName string) bool {
	switch normalizeTypeName(typeName, GeneratorModePostgres) {
	case "text", "character varying", "citext", "name":
		return true
	}
	return false
}

// classifyEnumTypeChange inspects an ALTER COLUMN ... TYPE change that may
// involve a PostgreSQL enum.
//
// using is the body of a USING expression when the cast has no implicit form:
//   - string -> enum:                "col::enum_t"
//   - enum_a -> enum_b (different):  "col::text::enum_b" (no direct cast)
//
// PostgreSQL has an assignment cast from enum to string types (text, varchar,
// citext, name), so enum -> string returns no USING.
//
// enumInvolved is true whenever either side resolves to an enum (regardless of
// whether USING is needed). Callers use it to drop and re-apply the column
// default around the ALTER, since the existing default still references the
// old type after the cast and would otherwise block DROP TYPE.
func (g *Generator) classifyEnumTypeChange(currentColumn, desiredColumn Column) (using string, enumInvolved bool) {
	if g.mode != GeneratorModePostgres {
		return "", false
	}

	currentEnum := g.findEnumTypeForColumn(currentColumn, g.currentTypes)
	desiredEnum := g.findEnumTypeForColumn(desiredColumn, g.desiredTypes)
	enumInvolved = currentEnum != nil || desiredEnum != nil

	stringToEnum := desiredEnum != nil && currentEnum == nil && isEnumCastableStringType(currentColumn.typeName)
	enumToEnum := currentEnum != nil && desiredEnum != nil && !g.qualifiedNamesEqual(currentEnum.name, desiredEnum.name)
	if !stringToEnum && !enumToEnum {
		return "", enumInvolved
	}

	column := g.escapeColumnName(&desiredColumn)
	target := g.generateDataType(desiredColumn)
	if enumToEnum {
		return fmt.Sprintf("%s::text::%s", column, target), enumInvolved
	}
	return fmt.Sprintf("%s::%s", column, target), enumInvolved
}

// findDomainForColumn returns the domain that is the type of the column
func (g *Generator) findDomainForColumn(column Column, domains []*Domain) *Domain {
	if g.mode != GeneratorModePostgres || column.typeName == "" {
		return nil
	}
	return g.findDomainByName(domains, columnTypeName(column))
}

// columnTypeName returns the qualified name of a column's user-defined type
func columnTypeName(column Column) QualifiedName {
	// typeIdent carries the quote info and is set for user-defined types
	// (domains, enums, ...). The generic parser leaves it empty when the
	// source SQL writes a schema-qualified custom type like "myschema.item",
	// because parseTable splits "myschema.item" into references="myschema."
	// + typeName="item" before typeIdent gets populated. Fall back to
	// typeName so quoted schemas still find their unquoted enum.
	typeIdent := column.typeIdent
	if typeIdent.IsEmpty() {
		typeIdent = Ident{Name: column.typeName}
	}
	return QualifiedName{
		Schema: Ident{
			Name:   strings.TrimSuffix(column.references.Name, "."),
			Quoted: column.references.Quoted,
		},
		Name: typeIdent,
	}
}

// findEnumTypeForColumn looks up the enum type that the column refers to in the given
// types list, or returns nil if the column does not refer to an enum type.
func (g *Generator) findEnumTypeForColumn(column Column, types []*Type) *Type {
	if g.mode != GeneratorModePostgres || column.typeName == "" {
		return nil
	}

	found := g.findType(types, &Type{name: columnTypeName(column)})
	if found == nil || len(found.enumValues) == 0 {
		return nil
	}
	return found
}

// renameEnumTypeInCurrentColumns rewrites the enum type name recorded on the current-state
// columns that refer to oldType. Column types are compared by name, so leaving the old name
// behind would make the generator emit "ALTER COLUMN ... TYPE ... USING", the full-table
// rewrite that renaming the type exists to avoid.
func (g *Generator) renameEnumTypeInCurrentColumns(oldType *Type, newName QualifiedName) {
	for _, table := range g.currentTables {
		for _, column := range getSortedColumns(table.columns) {
			if g.findEnumTypeForColumn(*column, g.currentTypes) != oldType {
				continue
			}
			// typeIdent is empty when the source SQL wrote the type schema-qualified; keep it
			// that way so the column keeps rendering its schema prefix from references.
			if !column.typeIdent.IsEmpty() {
				column.typeIdent = newName.Name
			}
			column.typeName = newName.Name.Name
		}
	}
}

// renameTypeInCurrentComments retargets the current-state COMMENT ON TYPE of oldName at newName.
// PostgreSQL carries the comment over on ALTER TYPE ... RENAME TO, so a comment left pointing at
// the old name would make the obsolete-comment cleanup emit COMMENT ON TYPE <old> IS NULL against
// a type that no longer exists, failing the whole run.
func (g *Generator) renameTypeInCurrentComments(oldName, newName QualifiedName) {
	target := &parser.Comment{ObjectType: "OBJECT_TYPE", Object: []Ident{oldName.Schema, oldName.Name}}
	if comment := g.findCommentByObject(g.currentComments, target); comment != nil {
		comment.comment.Object = []Ident{newName.Schema, newName.Name}
	}
}

// findDomainByName finds a domain using quote-aware comparison including schema
func (g *Generator) findDomainByName(domains []*Domain, name QualifiedName) *Domain {
	for _, domain := range domains {
		if g.qualifiedNamesEqual(domain.name, name) {
			return domain
		}
	}
	return nil
}

// findSequenceByName finds a sequence using quote-aware comparison including schema
func (g *Generator) findSequenceByName(sequences []*CreateSequence, name QualifiedName) *CreateSequence {
	for _, sequence := range sequences {
		if g.qualifiedNamesEqual(sequence.name, name) {
			return sequence
		}
	}
	return nil
}

// findCommentByObject finds a comment by its object path using quote-aware comparison.
// Objects are normalized (schema prepended if missing) before comparison.
func (g *Generator) findCommentByObject(comments []*Comment, targetComment *parser.Comment) *Comment {
	normalizedTarget := normalizeCommentObject(targetComment, g.mode, g.defaultSchema)
	for _, comment := range comments {
		if comment.comment.ObjectType != targetComment.ObjectType {
			continue
		}
		normalizedCandidate := normalizeCommentObject(&comment.comment, g.mode, g.defaultSchema)
		if g.identsSliceEqual(normalizedCandidate, normalizedTarget) {
			return comment
		}
	}
	return nil
}

// isPrivilegeOnDroppedTable checks if a privilege belongs to a table that this
// run drops. PostgreSQL removes privileges together with the table, so a REVOKE
// would only fail with "relation does not exist".
func (g *Generator) isPrivilegeOnDroppedTable(priv *GrantPrivilege) bool {
	// Without enable_drop the DROP TABLE is only commented out and the table stays.
	if !g.config.EnableDrop {
		return false
	}
	for _, dropped := range g.droppedTableNames {
		if g.qualifiedNamesEqual(priv.tableName, dropped) {
			return true
		}
	}
	return false
}

// renameCurrentPrivileges re-points the privileges of a renamed table to its new
// name. PostgreSQL keeps the privileges on the renamed table, so they describe
// the current state of the new name and have to be diffed against the desired
// GRANTs written under that name: dropping them instead would leave a privilege
// removed in the same run un-revoked.
func (g *Generator) renameCurrentPrivileges(oldName, newName QualifiedName) {
	for _, priv := range g.currentPrivileges {
		if g.qualifiedNamesEqual(priv.tableName, oldName) {
			priv.tableName = newName
		}
	}
}

// renameCurrentPrivilegeColumn rewrites a renamed column's name in the
// column-level privileges of the current schema. PostgreSQL rewrites the column
// name a privilege carries when the column is renamed, so the current privileges
// have to follow it: otherwise the diff against the desired GRANT revokes a
// column name that no longer exists, and the REVOKE fails with 42703.
func (g *Generator) renameCurrentPrivilegeColumn(tableName QualifiedName, oldColumn, newColumn Ident) {
	for _, priv := range g.currentPrivileges {
		if !g.qualifiedNamesEqual(priv.tableName, tableName) {
			continue
		}
		// A GRANT on several tables shares its privileges between them, so the
		// renamed ones are built anew rather than modified in place.
		priv.privileges = util.TransformSlice(priv.privileges, func(privilege Privilege) Privilege {
			return g.renamePrivilegeColumn(privilege, oldColumn, newColumn)
		})
	}
}

// renamePrivilegeColumn renames a column in the column list of a column-level
// privilege ("SELECT (id, secret)"). A privilege without a column list, or one
// that does not mention the column, is returned unchanged.
func (g *Generator) renamePrivilegeColumn(privilege Privilege, oldColumn, newColumn Ident) Privilege {
	privilege.Columns = util.TransformSlice(privilege.Columns, func(column Ident) Ident {
		if g.identsEqual(column, oldColumn) {
			return newColumn
		}
		return column
	})
	return privilege
}

// isCommentOnDroppedTable checks if a comment belongs to a table that has been dropped.
// This is used to skip generating COMMENT ... IS NULL for dropped tables,
// since PostgreSQL automatically removes comments when a table is dropped.
func (g *Generator) isCommentOnDroppedTable(comment *Comment) bool {
	objectType := comment.comment.ObjectType
	object := comment.comment.Object

	// Extract table qualified name based on object type
	// Different object types have different structures:
	// - OBJECT_TABLE: [schema, table]
	// - OBJECT_COLUMN: [schema, table, column]
	// - OBJECT_CONSTRAINT: [constraint, schema, table]
	// - OBJECT_TRIGGER: [trigger, schema, table]
	// - OBJECT_INDEX: [schema, index] - need to look up table from index
	var tableName QualifiedName

	switch objectType {
	case "OBJECT_TABLE", "OBJECT_COLUMN":
		// Structure: [schema, table, ...] or [table, ...]
		if len(object) >= 2 {
			tableName = QualifiedName{
				Schema: object[0],
				Name:   object[1],
			}
		} else if len(object) == 1 {
			tableName = QualifiedName{
				Schema: parser.NewIdent(g.defaultSchema, false),
				Name:   object[0],
			}
		}

	case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
		// Structure: [name, schema, table] or [name, table]
		if len(object) >= 3 {
			tableName = QualifiedName{
				Schema: object[1],
				Name:   object[2],
			}
		} else if len(object) == 2 {
			tableName = QualifiedName{
				Schema: parser.NewIdent(g.defaultSchema, false),
				Name:   object[1],
			}
		}

	case "OBJECT_INDEX":
		// Structure: [schema, index] or [index]
		// Need to find which table this index belongs to
		tableName = g.findTableForIndex(object)

	default:
		return false
	}

	if tableName.IsEmpty() {
		return false
	}

	return g.droppedTables[tableName.RawString()]
}

// trackDroppedColumn records a column as dropped for later use in comment cleanup.
func (g *Generator) trackDroppedColumn(table *Table, column *Column) {
	tableSchema := table.name.Schema
	if tableSchema.IsEmpty() {
		tableSchema = parser.NewIdent(g.defaultSchema, false)
	}
	key := g.droppedColumnKey(tableSchema, table.name.Name, column.name)
	g.droppedColumns[key] = true
}

// droppedColumnKey returns a normalized key for tracking dropped columns.
// Uses normalizeIdentKey to handle case-insensitive matching for unquoted identifiers.
func (g *Generator) droppedColumnKey(schema, table, column Ident) string {
	schemaKey := normalizeIdentKey(schema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	tableKey := normalizeIdentKey(table, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	columnKey := normalizeIdentKey(column, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	return fmt.Sprintf("%s.%s.%s", schemaKey, tableKey, columnKey)
}

// isCommentOnDroppedColumn checks if a comment belongs to a column that has been dropped.
// This is used to skip generating COMMENT ... IS NULL for dropped columns,
// since PostgreSQL automatically removes column comments when the column is dropped.
func (g *Generator) isCommentOnDroppedColumn(comment *Comment) bool {
	if comment.comment.ObjectType != "OBJECT_COLUMN" {
		return false
	}

	object := comment.comment.Object
	// Column comment structure: [schema, table, column] or [table, column]
	var schemaIdent, tableIdent, columnIdent Ident
	if len(object) >= 3 {
		schemaIdent = object[0]
		tableIdent = object[1]
		columnIdent = object[2]
	} else if len(object) == 2 {
		schemaIdent = parser.NewIdent(g.defaultSchema, false)
		tableIdent = object[0]
		columnIdent = object[1]
	} else {
		return false
	}

	key := g.droppedColumnKey(schemaIdent, tableIdent, columnIdent)
	return g.droppedColumns[key]
}

// trackDroppedIndex records an index as dropped for later use in comment cleanup.
func (g *Generator) trackDroppedIndex(tableName QualifiedName, index Index) {
	tableSchema := tableName.Schema
	if tableSchema.IsEmpty() {
		tableSchema = parser.NewIdent(g.defaultSchema, false)
	}
	key := g.droppedIndexKey(tableSchema, index.name)
	g.droppedIndexes[key] = true
}

// droppedIndexKey returns a normalized key for tracking dropped indexes.
func (g *Generator) droppedIndexKey(schema, indexName Ident) string {
	schemaKey := normalizeIdentKey(schema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	indexKey := normalizeIdentKey(indexName, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	return fmt.Sprintf("%s.%s", schemaKey, indexKey)
}

// isCommentOnDroppedIndex checks if a comment belongs to an index that has been dropped.
// This is used to skip generating COMMENT ... IS NULL for dropped indexes,
// since PostgreSQL automatically removes index comments when the index is dropped.
func (g *Generator) isCommentOnDroppedIndex(comment *Comment) bool {
	key, ok := g.commentIndexKey(comment)
	return ok && g.droppedIndexes[key]
}

// isCommentOnHeldBackIndex checks if a comment belongs to an index whose recreation was held
// back by enable_drop, and which therefore is not the index the comment describes.
func (g *Generator) isCommentOnHeldBackIndex(comment *Comment) bool {
	key, ok := g.commentIndexKey(comment)
	return ok && g.heldBackIndexes[key]
}

// commentIndexKey returns the index-tracking key of a COMMENT ON INDEX statement.
func (g *Generator) commentIndexKey(comment *Comment) (string, bool) {
	if comment.comment.ObjectType != "OBJECT_INDEX" {
		return "", false
	}

	object := comment.comment.Object
	var schemaIdent, indexIdent Ident
	if len(object) >= 2 {
		schemaIdent = object[0]
		indexIdent = object[1]
	} else if len(object) == 1 {
		schemaIdent = parser.NewIdent(g.defaultSchema, false)
		indexIdent = object[0]
	} else {
		return "", false
	}

	return g.droppedIndexKey(schemaIdent, indexIdent), true
}

// trackHeldBackIndex records an index whose recreation enable_drop held back.
func (g *Generator) trackHeldBackIndex(table QualifiedName, indexName Ident) {
	tableSchema := table.Schema
	if tableSchema.IsEmpty() {
		tableSchema = parser.NewIdent(g.defaultSchema, false)
	}
	g.heldBackIndexes[g.droppedIndexKey(tableSchema, indexName)] = true
}

// buildIndexToTableMap builds a mapping from index names to their owning tables.
// This must be called before any tables are dropped, as it uses currentTables.
func (g *Generator) buildIndexToTableMap() {
	for _, table := range g.currentTables {
		tableSchema := table.name.Schema
		if tableSchema.IsEmpty() {
			tableSchema = parser.NewIdent(g.defaultSchema, false)
		}

		for _, idx := range table.indexes {
			key := g.indexMapKey(tableSchema, idx.name)
			g.indexToTable[key] = table.name
		}
	}
}

// findTableForIndex finds the table that owns the given index.
// object is [schema, index] or [index] from an OBJECT_INDEX comment.
// Returns empty QualifiedName if the index is not found.
func (g *Generator) findTableForIndex(object []Ident) QualifiedName {
	var indexSchema, indexName Ident
	if len(object) >= 2 {
		indexSchema = object[0]
		indexName = object[1]
	} else if len(object) == 1 {
		indexSchema = parser.NewIdent(g.defaultSchema, false)
		indexName = object[0]
	} else {
		return QualifiedName{}
	}

	key := g.indexMapKey(indexSchema, indexName)
	return g.indexToTable[key]
}

// indexMapKey generates a map key for index lookup using quote-aware normalization.
func (g *Generator) indexMapKey(schema, name Ident) string {
	schemaKey := normalizeIdentKey(schema, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	nameKey := normalizeIdentKey(name, g.mode, g.legacyIgnoreQuotes, g.config.MysqlLowerCaseTableNames)
	return schemaKey + "." + nameKey
}

// identsSliceEqual compares two []Ident slices for equality using quote-aware comparison.
// For PostgreSQL in quote-aware mode (legacy_ignore_quotes: false):
//   - Quoted identifiers preserve case and are compared case-sensitively
//   - Unquoted identifiers are normalized to lowercase before comparison
//
// For legacy mode or non-PostgreSQL databases, comparison is case-insensitive.
func (g *Generator) identsSliceEqual(a, b []Ident) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !g.identsEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// generateCommentNullStatement creates a COMMENT ... IS NULL statement.
func (g *Generator) generateCommentNullStatement(comment *Comment) string {
	nullComment := *comment
	nullComment.comment.Comment = ""
	return g.generateNormalizedCommentStatement(&nullComment)
}

func (g *Generator) findExtensionByName(extensions []*Extension, name Ident) *Extension {
	for _, extension := range extensions {
		if g.identsEqual(extension.extension.Name, name) {
			return extension
		}
	}
	return nil
}

func findSchemaByName(schemas []*Schema, name string) *Schema {
	for _, schema := range schemas {
		if schema.schema.Name == name {
			return schema
		}
	}
	return nil
}

func (g *Generator) haveSameColumnDefinition(current Column, desired Column) bool {
	// Not examining AUTO_INCREMENT, AUTO_RANDOM, and UNIQUE KEY because it'll be added in a later stage
	return g.haveSameDataType(current, desired) &&
		(current.unsigned == desired.unsigned) &&
		((current.notNull != nil && *current.notNull) == ((desired.notNull != nil && *desired.notNull) || desired.keyOption == ColumnKeyPrimary)) && // `PRIMARY KEY` implies `NOT NULL`
		(current.timezone == desired.timezone) &&
		// (current.check == desired.check) && /* workaround. CHECK handling in general should be improved later */
		(desired.charset == "" || current.charset == desired.charset) && // detect change column only when set explicitly. TODO: can we calculate implicit charset?
		(desired.collate == "" || current.collate == desired.collate) && // detect change column only when set explicitly. TODO: can we calculate implicit collate?
		reflect.DeepEqual(current.onUpdate, desired.onUpdate) &&
		reflect.DeepEqual(current.comment, desired.comment)
}

// haveSameColumnCollation compares a PostgreSQL column collation only when the desired column sets
// one, like haveSameColumnDefinition does for MySQL, so an omitted one keeps the current collation.
// The export writes a collation only where it differs from the one of the column's type.
func (g *Generator) haveSameColumnCollation(current Column, desired Column) bool {
	collation := g.managedCollation(desired.collate)
	if collation == "" {
		return true
	}
	return g.sameCollations(g.columnCollation(current, g.currentDomains), collation)
}

// managedCollation returns a desired column collation that sqldef manages. The legacy mode matches
// an unquoted name as if it were quoted, but has always written it as written, which PostgreSQL
// folds, so it manages only a quoted name.
func (g *Generator) managedCollation(collation string) string {
	if g.legacyIgnoreQuotes && collation != "" {
		if parts := parser.PostgresNameParts(collation); !parts[len(parts)-1].Quoted {
			return ""
		}
	}
	return collation
}

// sameCollations compares two column collations. The export qualifies a collation outside
// pg_catalog, which may be on the search path that sqldef does not know, so an unqualified name
// matches a qualified one of the same name.
func (g *Generator) sameCollations(a, b string) bool {
	a, b = g.canonicalCollation(a), g.canonicalCollation(b)
	if a == b {
		return true
	}
	partsA, partsB := parser.PostgresNameParts(a), parser.PostgresNameParts(b)
	if len(partsA) == 0 || len(partsB) == 0 || (len(partsA) == 1) == (len(partsB) == 1) {
		return false
	}
	return partsA[len(partsA)-1] == partsB[len(partsB)-1]
}

// columnCollation returns the collation of a column, which is the one of its type if it sets none:
// a domain's, or "C" for name, which the export leaves out as it does any collation of a type
func (g *Generator) columnCollation(column Column, domains []*Domain) string {
	if column.collate == "" {
		if domain := g.findDomainForColumn(column, domains); domain != nil {
			return domain.collation
		}
		if strings.EqualFold(strings.TrimSuffix(column.typeName, "[]"), "name") {
			return `"C"`
		}
	}
	return column.collate
}

// canonicalCollation resolves a PostgreSQL collation name written in SQL, dropping a schema on the
// search path, which the export leaves out, and resolving "default" to an omitted collation, which
// the export writes only for a domain that has its own. The legacy mode folds every name.
func (g *Generator) canonicalCollation(collation string) string {
	return g.canonicalCollationFolding(collation, true)
}

// canonicalCollationFolding is canonicalCollation, which keeps the case of every name as written
// unless fold is set
func (g *Generator) canonicalCollationFolding(collation string, fold bool) string {
	if g.mode != GeneratorModePostgres {
		return collation
	}
	parts := util.TransformSlice(parser.PostgresNameParts(collation), func(part Ident) string {
		if fold && (!part.Quoted || g.legacyIgnoreQuotes) {
			return parser.FoldASCII(part.Name)
		}
		return part.Name
	})
	defaultSchema := g.defaultSchema
	if fold && g.legacyIgnoreQuotes {
		defaultSchema = parser.FoldASCII(defaultSchema)
	}
	if len(parts) == 2 && (parts[0] == "pg_catalog" || parts[0] == defaultSchema) {
		parts = parts[1:]
	}
	if len(parts) == 1 && parts[0] == "default" {
		return ""
	}
	return strings.Join(util.TransformSlice(parts, g.forceEscapeSQLName), ".")
}

// withKeptCollation returns the desired column with the current collation when it omits one, as
// ALTER COLUMN TYPE without COLLATE resets the column to the type's default collation
func (g *Generator) withKeptCollation(current Column, desired Column) Column {
	desired.collate = g.managedCollation(desired.collate)
	if desired.collate == "" && g.takesCollationOf(current, desired) {
		desired.collate = current.collate
	}
	// The current collation is written as PostgreSQL resolved it
	if current.collate != "" && desired.collate != "" && g.sameCollations(current.collate, desired.collate) {
		desired.collate = current.collate
	}
	return desired
}

// takesCollationOf reports whether the desired column's type takes a collation that can be carried
// over from the current column: the same type, a built-in collatable type, or a domain over one that
// sets no collation of its own
func (g *Generator) takesCollationOf(current Column, desired Column) bool {
	// A quoted type name is not a built-in one except "char", which takes no collation
	builtin := !desired.typeIdent.Quoted
	if strings.EqualFold(current.typeName, desired.typeName) || (builtin && isCollatableType(desired.typeName)) {
		return true
	}
	domain := g.findDomainForColumn(desired, g.desiredDomains)
	return domain != nil && domain.collation == "" && isCollatableType(domain.baseType)
}

// isCollatableType reports whether a built-in type takes a collation
func isCollatableType(typeName string) bool {
	switch strings.ToLower(typeName) {
	case "text", "character varying", "varchar", "character", "char", "bpchar", "name", "citext":
		return true
	}
	return false
}

func (g *Generator) areSameGenerated(generatedA, generatedB *Generated) bool {
	if generatedA == nil && generatedB == nil {
		return true
	}
	if generatedA == nil || generatedB == nil {
		return false
	}
	if generatedA.generatedType != generatedB.generatedType {
		return false
	}
	// MySQL rewrites generated expressions (e.g. adds the implicit charset to CAST AS CHAR), so compare
	// the normalized ASTs. Like CHECK, compare case-sensitively to detect case changes in string literals.
	if g.mode == GeneratorModeMysql && g.areSameCheckExprs(generatedA.exprAST, generatedB.exprAST) {
		return true
	}
	// TODO: Difference between bracketed and unbracketed, as Expr values are not fully comparable.
	return generatedA.expr == generatedB.expr || generatedA.expr == "("+generatedB.expr+")"
}

func (g *Generator) haveSameDataType(current Column, desired Column) bool {
	// A quoted name in lowercase names the same type as the unquoted one
	caseSensitive := func(column Column) bool {
		return column.typeIdent.Quoted && column.typeIdent.Name != parser.FoldASCII(column.typeIdent.Name)
	}
	if !g.legacyIgnoreQuotes && g.mode == GeneratorModePostgres && (caseSensitive(current) || caseSensitive(desired)) {
		// Quote-aware comparison for custom types (domains, etc.). Other names compare below,
		// where an alias such as int4 resolves to its type.
		//
		// PostgreSQL's format_type returns the internal type name without quotes.
		// For a domain created with CREATE DOMAIN "PositiveInt", it returns "PositiveInt".
		// For a domain created with CREATE DOMAIN PositiveInt, it returns "positiveint".
		//
		// The canonical form for comparison is:
		// - Quoted identifiers: use the exact name (case-sensitive)
		// - Unquoted identifiers: lowercase the name
		canonical := func(column Column) string {
			if caseSensitive(column) {
				return column.typeIdent.Name
			}
			return strings.ToLower(column.typeName)
		}
		currentCanonical, desiredCanonical := canonical(current), canonical(desired)
		slog.Debug("haveSameDataType quote-aware comparison",
			"column", current.name.Name,
			"current.typeIdent", current.typeIdent,
			"desired.typeIdent", desired.typeIdent,
			"currentCanonical", currentCanonical,
			"desiredCanonical", desiredCanonical,
			"equal", currentCanonical == desiredCanonical)
		if currentCanonical != desiredCanonical {
			return false
		}
	} else {
		// Legacy behavior: case-insensitive normalized comparison
		if effectiveTypeName(current, desired, g.mode) != effectiveTypeName(desired, current, g.mode) {
			return false
		}
	}
	if !reflect.DeepEqual(current.enumValues, desired.enumValues) {
		return false
	}

	// A modifier that is not a length distinguishes two columns of the same type
	// name: geometry(Point,4326) and geometry(MultiPolygon,3857) are both
	// "geometry". Without this an SRID or shape change is silently ignored.
	if current.typeModifier != desired.typeModifier {
		return false
	}

	currentLength := current.length
	desiredLength := desired.length
	currentScale := current.scale
	desiredScale := desired.scale

	// Normalize length for MySQL YEAR type.
	// MySQL's YEAR(4) is deprecated and equivalent to YEAR. MySQL's SHOW CREATE TABLE
	// returns just "year" without a length, so we ignore the length for comparison.
	if g.mode == GeneratorModeMysql {
		normalizedType := normalizeTypeName(current.typeName, g.mode)
		if normalizedType == "year" {
			currentLength = nil
			desiredLength = nil
		}
	}

	if g.mode == GeneratorModePostgres {
		currentLength, desiredLength = postgresTypeLength(current), postgresTypeLength(desired)
	}

	// Normalize default precision/scale for numeric/decimal types.
	if g.mode == GeneratorModeMssql || g.mode == GeneratorModeMysql {
		normalizedType := normalizeTypeName(current.typeName, g.mode)
		if normalizedType == "decimal" {
			var defaultPrecision int
			switch g.mode {
			case GeneratorModeMysql:
				defaultPrecision = 10
			case GeneratorModeMssql:
				defaultPrecision = 18
			}

			if currentLength == nil {
				currentLength = &Value{valueType: ValueTypeInt, intVal: defaultPrecision, raw: fmt.Sprintf("%d", defaultPrecision)}
			}
			if desiredLength == nil {
				desiredLength = &Value{valueType: ValueTypeInt, intVal: defaultPrecision, raw: fmt.Sprintf("%d", defaultPrecision)}
			}
			if currentScale == nil {
				currentScale = &Value{valueType: ValueTypeInt, intVal: 0, raw: "0"}
			}
			if desiredScale == nil {
				desiredScale = &Value{valueType: ValueTypeInt, intVal: 0, raw: "0"}
			}
		}
	}

	// Length is typically an integer value, but MSSQL can use "max".
	// For example, VARCHAR(MAX)
	if !g.areSameIdentifiers(currentLength, desiredLength) {
		return false
	}

	if currentScale == nil && (desiredScale != nil && desiredScale.intVal != 0) || (currentScale != nil && currentScale.intVal != 0) && desiredScale == nil {
		return false
	}
	if currentScale != nil && desiredScale != nil && currentScale.intVal != desiredScale.intVal {
		return false
	}
	if current.array != desired.array {
		return false
	}
	if current.timezone != desired.timezone {
		return false
	}
	return true
}

// postgresTypeLength returns the length of a PostgreSQL column type, which the parser reads as a
// display width for bit(n), and which is 1 for character and bit written without one
func postgresTypeLength(column Column) *Value {
	switch {
	case column.length != nil:
		return column.length
	case column.displayWidth != nil:
		return column.displayWidth
	case !column.typeIdent.Quoted && defaultLength(strings.ToLower(column.typeName)) != "":
		return &Value{valueType: ValueTypeInt, intVal: 1, raw: "1"}
	}
	return nil
}

func (g *Generator) areSameCheckDefinition(checkA *CheckDefinition, checkB *CheckDefinition) bool {
	if checkA == nil && checkB == nil {
		return true
	}
	if checkA == nil || checkB == nil {
		return false
	}

	return g.areSameCheckExprs(g.typed(checkA.definition, checkB.definition)) &&
		checkA.notForReplication == checkB.notForReplication &&
		checkA.noInherit == checkB.noInherit
}

// areSameCheckExprs compares two expressions with the CHECK constraint normalization,
// case-sensitively except where PostgreSQL rewrites a constant in its own case.
func (g *Generator) areSameCheckExprs(exprA, exprB parser.Expr) bool {
	normalizedA := normalizeCheckExpr(exprA, g.mode)
	normalizedB := normalizeCheckExpr(exprB, g.mode)

	// Unwrap outermost parentheses if present (MySQL adds extra parens)
	normalizedA = unwrapOutermostParenExpr(normalizedA)
	normalizedB = unwrapOutermostParenExpr(normalizedB)

	if g.mode == GeneratorModePostgres {
		opts := g.comparisonOptions(false)
		opts.UnknownTypesCaseSensitive = true
		normalizedA, normalizedB = canonicalParens(normalizedA), canonicalParens(normalizedB)
		if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
			slog.Debug("Generator#areSameCheckExprs", "a", parser.ComparisonKey(normalizedA, opts), "b", parser.ComparisonKey(normalizedB, opts))
		}
		return parser.SameForComparison(normalizedA, normalizedB, opts)
	}
	if g.mode == GeneratorModeMysql {
		// MySQL adds parentheses to a stored expression and MariaDB removes redundant ones,
		// so only the grouping is compared
		normalizedA, normalizedB = canonicalParens(normalizedA), canonicalParens(normalizedB)
	}
	return parser.String(normalizedA) == parser.String(normalizedB)
}

// unwrapOutermostParenExpr removes the outermost ParenExpr if the expression is wrapped in one.
// This is needed because some databases (like MySQL) add extra parentheses around CHECK expressions.
// It preserves parentheses around OR expressions to maintain correct operator precedence.
func unwrapOutermostParenExpr(expr parser.Expr) parser.Expr {
	for {
		paren, ok := expr.(*parser.ParenExpr)
		if !ok {
			return expr
		}
		if _, isOr := paren.Expr.(*parser.OrExpr); isOr {
			return expr
		}
		expr = paren.Expr
	}
}

// normalizeCheckExprString returns a normalized string representation of a CHECK constraint expression
// for DDL generation.
func (d dialect) normalizeCheckExprString(expr parser.Expr) string {
	if d.mode == GeneratorModePostgres {
		normalized := normalizeCheckExprForOutput(expr, d.mode)
		// Unwrap outermost parentheses for consistent output (comparison does this too)
		normalized = unwrapOutermostParenExpr(normalized)
		return d.formatPostgresExpr(normalized)
	}
	return parser.String(expr)
}

// formatPostgresExpr formats an expression for DDL
func (d dialect) formatPostgresExpr(expr parser.Expr) string {
	expr = asWritten(expr)
	if d.legacyIgnoreQuotes && !hasQuotedColumn(expr) {
		return parser.String(expr)
	}
	d.legacyIgnoreQuotes = false
	return d.formatExprQuoteAware(expr)
}

// hasQuotedColumn reports whether an expression names a column that needs quotes
func hasQuotedColumn(expr parser.Expr) bool {
	needsQuotes := func(name Ident) bool {
		folded := parser.FoldASCII(name.Name)
		return name.Quoted || parser.IsPostgresReservedKeyword(folded) && !parser.IsPostgresValueKeyword(folded)
	}
	found := false
	var visit func(v reflect.Value)
	visit = func(v reflect.Value) {
		v = unwrapInterface(v)
		if found || !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return
		}
		if name, ok := v.Interface().(*parser.ColName); ok {
			found = needsQuotes(name.Name)
			return
		}
		if name, ok := v.Interface().(*parser.NewQualifierColName); ok {
			found = needsQuotes(name.Name)
			return
		}
		visitChildren(v, visit)
	}
	visit(reflect.ValueOf(expr))
	return found
}

// formatExprQuoteAware formats an expression with quote-aware column name handling.
// This walks the AST and uses escapeSQLIdent for column names to preserve quoting.
func (d dialect) formatExprQuoteAware(expr parser.Expr) string {
	if expr == nil {
		return ""
	}

	switch e := expr.(type) {
	case *parser.ColName:
		// The parser reads current_user and the like as column names
		if d.mode == GeneratorModePostgres && e.Qualifier.IsEmpty() && !e.Name.Quoted && parser.IsPostgresValueKeyword(strings.ToLower(e.Name.Name)) {
			return strings.ToLower(e.Name.Name)
		}
		var result string
		if !e.Qualifier.IsEmpty() {
			result = parser.String(e.Qualifier) + "."
		}
		result += d.escapeSQLIdent(e.Name)
		return result
	case *parser.NewQualifierColName:
		return "NEW." + d.escapeSQLIdent(e.Name)
	case *parser.ParenExpr:
		return "(" + d.formatExprQuoteAware(e.Expr) + ")"
	case *parser.ArrayConstructor:
		elements := util.TransformSlice(e.Elements, d.formatExprQuoteAware)
		array := "ARRAY[" + strings.Join(elements, ", ") + "]"
		if e.Variadic {
			return "VARIADIC " + array
		}
		return array
	case parser.ValTuple:
		elements := util.TransformSlice(e, d.formatExprQuoteAware)
		return "(" + strings.Join(elements, ", ") + ")"
	case *parser.ComparisonExpr:
		result := d.formatExprQuoteAware(e.Left) + " " + e.Operator + " "
		if e.All {
			result += "ALL "
		} else if e.Any {
			result += "ANY "
		}
		if (e.All || e.Any) && parser.NeedsAnyAllParens(e.Right) {
			return result + "(" + d.formatExprQuoteAware(e.Right) + ")"
		}
		result += d.formatExprQuoteAware(e.Right)
		if e.Escape != nil {
			result += " ESCAPE " + d.formatExprQuoteAware(e.Escape)
		}
		return result
	case *parser.AndExpr:
		return d.formatExprQuoteAware(e.Left) + " AND " + d.formatExprQuoteAware(e.Right)
	case *parser.OrExpr:
		return d.formatExprQuoteAware(e.Left) + " OR " + d.formatExprQuoteAware(e.Right)
	case *parser.ConcatExpr:
		return d.formatExprQuoteAware(e.Left) + " || " + d.formatExprQuoteAware(e.Right)
	case *parser.NotExpr:
		return "NOT " + d.formatExprQuoteAware(e.Expr)
	case *parser.BinaryExpr:
		return d.formatExprQuoteAware(e.Left) + " " + e.Operator + " " + d.formatExprQuoteAware(e.Right)
	case *parser.UnaryExpr:
		operand := d.formatExprQuoteAware(e.Expr)
		if parser.StartsWithOperator(operand) {
			return e.Operator + " " + operand
		}
		return e.Operator + operand
	case *parser.IsExpr:
		// IsExpr has Operator (e.g., "is null", "is not null") and Expr
		return d.formatExprQuoteAware(e.Expr) + " " + e.Operator
	case *parser.CastExpr:
		if col, ok := e.Expr.(*parser.ColName); ok && d.noOpCast != nil && d.noOpCast(col, e.Type) {
			return d.formatExprQuoteAware(e.Expr)
		}
		if parser.NeedsParensAsCastOperand(e.Expr) {
			return "(" + d.formatExprQuoteAware(e.Expr) + ")::" + parser.String(e.Type)
		}
		return d.formatExprQuoteAware(e.Expr) + "::" + parser.String(e.Type)
	case *parser.AtTimeZoneExpr:
		return "(" + d.formatExprQuoteAware(e.Expr) + " at time zone " + d.formatExprQuoteAware(e.Zone) + ")"
	case *parser.FuncExpr:
		if d.mode == GeneratorModePostgres {
			return d.postgresFoldedString(e)
		}
		args := make([]string, len(e.Exprs))
		for i, arg := range e.Exprs {
			args[i] = d.formatSelectExprQuoteAware(arg)
		}
		funcName := strings.ToLower(e.Name.Name)
		return funcName + "(" + strings.Join(args, ", ") + ")"
	case *parser.RangeCond:
		return d.formatExprQuoteAware(e.Left) + " " + strings.ToUpper(e.Operator) + " " + d.formatExprQuoteAware(e.From) + " AND " + d.formatExprQuoteAware(e.To)
	case *parser.CaseExpr:
		var result string
		result = "CASE"
		if e.Expr != nil {
			result += " " + d.formatExprQuoteAware(e.Expr)
		}
		for _, when := range e.Whens {
			result += " WHEN " + d.formatExprQuoteAware(when.Cond) + " THEN " + d.formatExprQuoteAware(when.Val)
		}
		if e.Else != nil {
			result += " ELSE " + d.formatExprQuoteAware(e.Else)
		}
		result += " END"
		return result
	default:
		if d.mode == GeneratorModePostgres {
			return d.postgresFoldedString(expr)
		}
		return parser.String(expr)
	}
}

// postgresFoldedString formats an expression of an index. DDL leaves out only pg_catalog, as a
// function in the default schema would otherwise resolve to one of the same name in pg_catalog. A
// comparison leaves out every schema, as pg_get_indexdef() leaves out the schemas on the search path.
func (d dialect) postgresFoldedString(expr parser.Expr) string {
	if d.comparing {
		return parser.PostgresFoldedStringWithoutSchemas(expr, d.noOpCast)
	}
	return parser.PostgresFoldedString(expr, "pg_catalog")
}

// comparisonDialect returns the dialect that formats expressions for comparison
func (g *Generator) comparisonDialect() dialect {
	d := g.dialect
	d.comparing = true
	if g.mode == GeneratorModePostgres {
		d.noOpCast = g.noOpCast
	}
	return d
}

// noOpCast reports whether PostgreSQL drops a cast of a column, as it does one to character
// varying(n) where the column already has the type. sqldef does not resolve the table of a column,
// so a desired column of the name with the type in any table matches.
func (g *Generator) noOpCast(col *parser.ColName, t *parser.ConvertType) bool {
	if !parser.IsSizedStringCast(t) || normalizeTypeName(t.Type, g.mode) != "character varying" {
		return false
	}
	for _, column := range g.desiredSizedVarcharColumns[parser.FoldASCII(col.Name.Name)] {
		if column.length.raw == t.Length.Val && g.identsEqual(column.name, col.Name) {
			return true
		}
	}
	return false
}

// sizedVarcharColumns returns the columns of type character varying(n) by their folded names
func sizedVarcharColumns(tables []*Table, mode GeneratorMode) map[string][]*Column {
	columns := map[string][]*Column{}
	for _, table := range tables {
		for _, column := range util.CanonicalMapIter(table.columns) {
			if !column.array && column.length != nil && normalizeTypeName(column.typeName, mode) == "character varying" {
				key := parser.FoldASCII(column.name.Name)
				columns[key] = append(columns[key], column)
			}
		}
	}
	return columns
}

// formatSelectExprQuoteAware formats a SelectExpr (used in function arguments) with quote awareness.
func (d dialect) formatSelectExprQuoteAware(expr parser.SelectExpr) string {
	switch e := expr.(type) {
	case *parser.AliasedExpr:
		return d.formatExprQuoteAware(e.Expr)
	case *parser.StarExpr:
		return parser.String(e)
	default:
		return parser.String(expr)
	}
}

func areSameIdentityDefinition(identityA *Identity, identityB *Identity) bool {
	if identityA == nil && identityB == nil {
		return true
	}
	if identityA == nil || identityB == nil {
		return false
	}
	return identityA.behavior == identityB.behavior && identityA.notForReplication == identityB.notForReplication
}

func (g *Generator) areSameDefaultValue(currentDefault *DefaultDefinition, desiredDefault *DefaultDefinition, columnType string) bool {
	// Normalize: DEFAULT NULL is the same as no default
	currentIsNull := currentDefault == nil || isNullDefault(currentDefault)
	desiredIsNull := desiredDefault == nil || isNullDefault(desiredDefault)

	// Both null (or absent) - they're the same
	if currentIsNull && desiredIsNull {
		return true
	}
	// One is null, the other isn't - they're different
	if currentIsNull || desiredIsNull {
		return false
	}

	// Normalize expressions first to handle typed literals and other database-specific normalizations
	// This ensures that TypedLiterals are converted to their underlying values before comparison
	slog.Debug("Generator#areSameDefaultValue (before normalization)",
		"currentExpr", parser.String(currentDefault.expression),
		"desiredExpr", parser.String(desiredDefault.expression),
		"columnType", columnType,
	)

	// Strip type casts remaining after normalizeExpr on literals (e.g., custom types like
	// ENUMs/domains). PostgreSQL stores defaults with explicit casts (e.g., 'pending'::order_status),
	// but users write DEFAULT 'pending' without the cast. Both are semantically identical.
	// Also strip any parentheses a user wrote around a default (e.g. DEFAULT ('foo'));
	// normalizeExpr only unwraps those for some modes (see its ParenExpr case), but parentheses
	// are pure syntax noise for equality regardless of dialect.
	normalizedCurrent := unwrapLiteralCastAndParens(normalizeExpr(currentDefault.expression, g.mode))
	normalizedDesired := unwrapLiteralCastAndParens(normalizeExpr(desiredDefault.expression, g.mode))
	normalizedCurrent, normalizedDesired = stripElidableCasts(normalizedCurrent, normalizedDesired)

	// Check if both are simple SQLVal (vs complex expressions) after normalization
	currSQLVal, currentIsSQLVal := normalizedCurrent.(*parser.SQLVal)
	desSQLVal, desiredIsSQLVal := normalizedDesired.(*parser.SQLVal)

	// If both are simple values (SQLVal), use value comparison
	if currentIsSQLVal && desiredIsSQLVal {
		currentVal := parseValue(currSQLVal)
		desiredVal := parseValue(desSQLVal)

		if isNullValue(currentVal) {
			currentVal = nil
		}
		if isNullValue(desiredVal) {
			desiredVal = nil
		}

		return g.areSameValue(currentVal, desiredVal, columnType)
	}

	// If one is SQLVal and the other is not, they're different
	if currentIsSQLVal != desiredIsSQLVal {
		return false
	}

	// Both are complex expressions - use string comparison on already-normalized expressions
	if g.mode == GeneratorModePostgres {
		// A default has always matched with the default schema of a function left out
		opts := g.comparisonOptions(false)
		opts.OmittedSchemas = append(opts.OmittedSchemas, g.defaultSchema)
		return parser.SameForComparison(normalizedCurrent, normalizedDesired, opts)
	}
	var currentExprSchema, currentExpr string
	var desiredExprSchema, desiredExpr string

	currentExprSchema, currentExpr = splitTableName(parser.String(normalizedCurrent), g.defaultSchema)
	desiredExprSchema, desiredExpr = splitTableName(parser.String(normalizedDesired), g.defaultSchema)
	slog.Debug("Generator#areSameDefaultValue (complex expressions)",
		"currentExpr", currentExpr,
		"desiredExpr", desiredExpr,
		"columnType", columnType,
	)
	return strings.EqualFold(currentExprSchema, desiredExprSchema) && strings.EqualFold(currentExpr, desiredExpr)
}

// comparisonOptions compares PostgreSQL expressions as the database reads them back. It leaves out
// pg_catalog, which is searched first, but not the default schema, as a function there may have the
// name of one in pg_catalog.
func (g *Generator) comparisonOptions(dropQualifiers bool) parser.ComparisonOptions {
	return parser.ComparisonOptions{
		FoldQuoted:     g.legacyIgnoreQuotes,
		DropQualifiers: dropQualifiers,
		OmittedSchemas: []string{"pg_catalog"},
		// pg_get_viewdef() leaves out every schema on the search path, which sqldef does not know
		DropSchemas:        dropQualifiers,
		OmittedTypeSchemas: []string{g.defaultSchema},
		NoOpCast:           g.noOpCast,
	}
}

// viewComparisonOptions are the options for comparing view definitions
func (g *Generator) viewComparisonOptions() parser.ComparisonOptions {
	opts := g.comparisonOptions(true)
	opts.UntypedRegLiterals = true
	opts.ReduceLiteralNames = true
	return opts
}

// unwrapCast strips a type cast from an expression, returning the inner expression.
// This handles custom type casts (e.g., ENUM, domain) that normalizeExpr does not strip.
func unwrapCast(expr parser.Expr) parser.Expr {
	castExpr, ok := expr.(*parser.CastExpr)
	if !ok || castExpr.Resolved {
		return expr
	}
	return castExpr.Expr
}

// stripCastsAndParens repeatedly strips type casts and parentheses, in either order or nesting
func stripCastsAndParens(expr parser.Expr) parser.Expr {
	for {
		next := unwrapParenExpr(unwrapCast(expr))
		if next == expr {
			return expr
		}
		expr = next
	}
}

// unwrapLiteralCastAndParens repeatedly strips type casts and parentheses (in either
// order/nesting, e.g. `('pending'::order_status)` or `('foo')::text`) down to
// a literal, for equality comparison purposes. Casts on anything else are kept:
// they change the value (e.g. now()::timestamp vs now()::timestamptz).
func unwrapLiteralCastAndParens(expr parser.Expr) parser.Expr {
	inner := stripCastsAndParens(expr)
	if _, ok := inner.(*parser.SQLVal); ok {
		return inner
	}
	return unwrapParenExpr(expr)
}

// stripElidableCasts peels matching casts off both sides, and a cast present on only one side.
// PostgreSQL elides a cast to the type the expression already has, at any depth (e.g.
// gen_random_uuid()::uuid::text is stored as (gen_random_uuid())::text), so such a cast is not a
// difference. It stops at casts to different types, which remain in the comparison.
func stripElidableCasts(current, desired parser.Expr) (parser.Expr, parser.Expr) {
	for {
		currentCast, currentIsCast := current.(*parser.CastExpr)
		desiredCast, desiredIsCast := desired.(*parser.CastExpr)
		switch {
		case currentIsCast && desiredIsCast:
			if !strings.EqualFold(parser.String(currentCast.Type), parser.String(desiredCast.Type)) {
				return current, desired
			}
			current, desired = unwrapParenExpr(currentCast.Expr), unwrapParenExpr(desiredCast.Expr)
		case currentIsCast:
			current = unwrapParenExpr(currentCast.Expr)
		case desiredIsCast:
			desired = unwrapParenExpr(desiredCast.Expr)
		default:
			return current, desired
		}
	}
}

// isNumericColumnType determines if a column type should be compared numerically.
// This is used to decide how to compare default values.
func (g *Generator) isNumericColumnType(typeName string) bool {
	switch normalizeTypeName(typeName, g.mode) {
	case "tinyint", "smallint", "mediumint", "integer", "bigint",
		"decimal", "float", "double", "real":
		return true
	default:
		return false
	}
}

// areSameValue compares two default values with knowledge of the column type.
func (g *Generator) areSameValue(current, desired *Value, columnType string) bool {
	slog.Debug("Generator#areSameValueForDefault",
		"current", current,
		"desired", desired,
		"columnType", columnType,
	)

	if current == nil && desired == nil {
		return true
	}
	if current == nil || desired == nil {
		return false
	}

	currentRaw := current.raw
	desiredRaw := desired.raw

	// Special handling for MySQL boolean values (BOOLEAN is stored as TINYINT(1))
	// MySQL converts: false → 0, true → 1
	if g.mode == GeneratorModeMysql && desired.valueType == ValueTypeBool {
		if desired.bitVal {
			desiredRaw = "1"
		} else {
			desiredRaw = "0"
		}
	}

	if g.isNumericColumnType(columnType) {
		// For numeric types (DECIMAL, INT, FLOAT, etc.): use numeric comparison
		// This handles DECIMAL precision normalization: '0.1' vs '0.10'
		// Use 256 bits of precision to safely handle DECIMAL(65,30) (MySQL's max)
		// 65 decimal digits * 3.32 bits/digit ≈ 216 bits, so 256 bits is safe
		if currentFloat, _, err := big.ParseFloat(currentRaw, 10, 256, big.ToNearestEven); err == nil {
			if desiredFloat, _, err := big.ParseFloat(desiredRaw, 10, 256, big.ToNearestEven); err == nil {
				return currentFloat.Cmp(desiredFloat) == 0
			}
		}
		// Fallback to string comparison if parse fails
	}

	// For string types (VARCHAR, CHAR, TEXT, etc.): use exact string comparison
	// This ensures '1.00' != '1.0000' for VARCHAR columns
	return currentRaw == desiredRaw
}

// areSameIdentifiers compares two values for identifiers/keywords (case-insensitive).
func (g *Generator) areSameIdentifiers(current, desired *Value) bool {
	if current == nil && desired == nil {
		return true
	}
	if current == nil || desired == nil {
		return false
	}
	return strings.EqualFold(current.raw, desired.raw)
}

// areSameEvents compares two TriggerEvent slices for equality.
// Events are sorted before comparison because PostgreSQL reorders them alphabetically
// e.g., "INSERT OR UPDATE OR DELETE" becomes "INSERT OR DELETE OR UPDATE" in pg_get_triggerdef
func areSameEvents(eventsA, eventsB []TriggerEvent) bool {
	if len(eventsA) != len(eventsB) {
		return false
	}

	toKey := func(event TriggerEvent) string {
		if len(event.columns) == 0 {
			return strings.ToLower(event.eventType)
		}
		cols := util.TransformSlice(event.columns, func(col Ident) string {
			return strings.ToLower(col.Name)
		})
		slices.Sort(cols)
		return strings.ToLower(event.eventType) + " OF " + strings.Join(cols, ",")
	}

	keysA := util.TransformSlice(eventsA, toKey)
	keysB := util.TransformSlice(eventsB, toKey)
	slices.Sort(keysA)
	slices.Sort(keysB)
	return slices.Equal(keysA, keysB)
}

func (g *Generator) areSameTriggerDefinition(triggerA, triggerB *Trigger) bool {
	if triggerA.time != triggerB.time {
		return false
	}
	if normalizeTriggerForEach(triggerA.forEach) != normalizeTriggerForEach(triggerB.forEach) {
		return false
	}
	if !transitionTableNamesEqual(triggerA.oldTable, triggerB.oldTable) || !transitionTableNamesEqual(triggerA.newTable, triggerB.newTable) {
		return false
	}
	if !areSameEvents(triggerA.event, triggerB.event) {
		return false
	}
	// Compare table names using quote-aware comparison
	if !g.qualifiedNamesEqual(triggerA.tableName, triggerB.tableName) {
		return false
	}
	if triggerA.constraint != triggerB.constraint {
		return false
	}
	if triggerA.constraint && *triggerA.constraintOptions != *triggerB.constraintOptions {
		return false
	}
	// pg_get_triggerdef() parenthesizes every operand of AND/OR, so compare the ASTs
	// rather than the text: only parentheses that change the grouping matter.
	if !g.areSameExprs(triggerA.when, triggerB.when) {
		return false
	}
	if len(triggerA.body) != len(triggerB.body) {
		return false
	}
	for i := 0; i < len(triggerA.body); i++ {
		bodyA := strings.ReplaceAll(triggerA.body[i], " ", "")
		bodyB := strings.ReplaceAll(triggerB.body[i], " ", "")
		// Normalize PROCEDURE to FUNCTION for PostgreSQL compatibility
		// pg_get_triggerdef() always returns EXECUTE FUNCTION even if created with EXECUTE PROCEDURE
		bodyA = strings.ReplaceAll(strings.ToLower(bodyA), "executeprocedure", "executefunction")
		bodyB = strings.ReplaceAll(strings.ToLower(bodyB), "executeprocedure", "executefunction")
		if bodyA != bodyB {
			return false
		}
	}
	return true
}

func (g *Generator) findEventByName(events []*Event, name QualifiedName) *Event {
	for _, event := range events {
		if g.qualifiedNamesEqual(event.name, name) {
			return event
		}
	}
	return nil
}

// generateDDLsForCreateEvent generates DDLs for MySQL CREATE EVENT statements.
// Uses ALTER EVENT for modifications instead of DROP+CREATE.
func (g *Generator) generateDDLsForCreateEvent(desiredEvent *Event) ([]statement, error) {
	var ddls []statement
	currentEvent := g.findEventByName(g.currentEvents, desiredEvent.name)

	if currentEvent == nil {
		ddls = append(ddls, inputStatement{statement: desiredEvent.statement})
	} else if !g.areSameEventDefinition(currentEvent, desiredEvent) {
		ddls = append(ddls, alterEventStatement{d: g.dialect, event: *desiredEvent})
	}

	if g.findEventByName(g.desiredEvents, desiredEvent.name) == nil {
		g.desiredEvents = append(g.desiredEvents, desiredEvent)
	}

	return ddls, nil
}

func (g *Generator) areSameEventDefinition(a, b *Event) bool {
	if !strings.EqualFold(normalizeEventSchedule(a.schedule), normalizeEventSchedule(b.schedule)) {
		return false
	}
	if normalizeEventOnCompletion(a.onCompletion) != normalizeEventOnCompletion(b.onCompletion) {
		return false
	}
	if normalizeEventStatus(a.status) != normalizeEventStatus(b.status) {
		return false
	}
	if a.comment != b.comment {
		return false
	}
	if len(a.body) != len(b.body) {
		return false
	}
	for i := range a.body {
		bodyA := strings.ReplaceAll(a.body[i], " ", "")
		bodyB := strings.ReplaceAll(b.body[i], " ", "")
		if !strings.EqualFold(bodyA, bodyB) {
			return false
		}
	}
	return true
}

// normalizeEventSchedule strips MySQL's auto-generated STARTS timestamp from
// EVERY schedules. MySQL always adds STARTS even if not specified by the user.
func normalizeEventSchedule(s string) string {
	upper := strings.ToUpper(s)
	if !strings.HasPrefix(upper, "EVERY ") {
		return s
	}
	if idx := strings.Index(upper, " STARTS "); idx != -1 {
		endsIdx := strings.Index(upper[idx:], " ENDS ")
		if endsIdx != -1 {
			return s[:idx] + s[idx+endsIdx:]
		}
		return s[:idx]
	}
	return s
}

// normalizeEventOnCompletion normalizes MySQL's ON COMPLETION default.
// MySQL defaults to NOT PRESERVE when not specified.
func normalizeEventOnCompletion(s string) string {
	if s == "" || strings.EqualFold(s, "NOT PRESERVE") {
		return "NOT PRESERVE"
	}
	return strings.ToUpper(s)
}

// normalizeEventStatus normalizes MySQL's event status default.
// MySQL defaults to ENABLE when not specified.
func normalizeEventStatus(s string) string {
	if s == "" || strings.EqualFold(s, "ENABLE") {
		return "ENABLE"
	}
	return strings.ToUpper(s)
}

func isNullValue(value *Value) bool {
	return value != nil && value.valueType == ValueTypeValArg && strings.EqualFold(value.raw, "null")
}

// unwrapParenExpr strips any number of nested parentheses (e.g. `((expr))`)
// down to the innermost expression, e.g. as written by a user around a
// literal default value (`DEFAULT ('foo')`).
func unwrapParenExpr(expr parser.Expr) parser.Expr {
	for {
		paren, ok := expr.(*parser.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.Expr
	}
}

func isNullDefault(def *DefaultDefinition) bool {
	if def == nil || def.expression == nil {
		return false
	}
	expr := unwrapParenExpr(def.expression)

	// Check if it's a direct SQLVal
	if sqlVal, ok := expr.(*parser.SQLVal); ok {
		val := parseValue(sqlVal)
		return isNullValue(val)
	}

	// Check if it's a CastExpr wrapping a NULL value (e.g., NULL::character varying)
	if castExpr, ok := expr.(*parser.CastExpr); ok {
		if sqlVal, ok := castExpr.Expr.(*parser.SQLVal); ok {
			val := parseValue(sqlVal)
			return isNullValue(val)
		}
	}

	return false
}

func (g *Generator) areSamePrimaryKeys(columns map[string]*Column, primaryKeyA *Index, primaryKeyB *Index) bool {
	if primaryKeyA != nil && primaryKeyB != nil {
		// For MSSQL, when comparing PRIMARY KEY constraints,
		// ignore the name if one is auto-generated (PK__*) and the other is unnamed/synthetic ("PRIMARY")
		if g.mode == GeneratorModeMssql && primaryKeyA.primary && primaryKeyB.primary {
			// Check if one has an auto-generated name and the other is synthetic
			if (strings.HasPrefix(primaryKeyA.name.Name, "PK__") && primaryKeyB.name.Name == "PRIMARY") ||
				(strings.HasPrefix(primaryKeyB.name.Name, "PK__") && primaryKeyA.name.Name == "PRIMARY") {
				// Compare everything except the name
				return g.areSamePrimaryKeyColumns(*primaryKeyA, *primaryKeyB)
			}
		}
		return g.areSameIndexes(columns, *primaryKeyA, *primaryKeyB)
	} else {
		return primaryKeyA == nil && primaryKeyB == nil
	}
}

// areSamePrimaryKeyColumns compares primary keys without checking the name
func (g *Generator) areSamePrimaryKeyColumns(indexA Index, indexB Index) bool {
	if !indexA.primary || !indexB.primary {
		return false
	}
	if len(indexA.columns) != len(indexB.columns) {
		return false
	}
	for i, indexAColumn := range indexA.columns {
		dirA := indexAColumn.direction
		if dirA == "" {
			dirA = AscScr
		}
		dirB := indexB.columns[i].direction
		if dirB == "" {
			dirB = AscScr
		}

		normalizedA := g.formatIndexExprForComparison(indexA.columns[i].columnExpr)
		normalizedB := g.formatIndexExprForComparison(indexB.columns[i].columnExpr)
		if normalizedA != normalizedB || dirA != dirB {
			return false
		}
		if indexA.columns[i].withoutOverlaps != indexB.columns[i].withoutOverlaps {
			return false
		}
	}
	// A covering primary key differs in its INCLUDE columns; the rest (where, options) cannot
	// appear on a primary key.
	return g.identsSliceEqual(indexA.included, indexB.included)
}

// indexColumnCollation returns the collation the index column sorts with. PostgreSQL omits the
// COLLATE clause from the DDL it exports whenever it names the collation the column already has, so
// an omitted clause has to compare equal to one that restates it. "default" names the database
// default, which the export never writes out either. An index on a materialized view has no column
// definitions to resolve against, so its collation is compared as written. The legacy mode keeps the
// case of names as written, as quotedCollationName quotes them.
func (g *Generator) indexColumnCollation(columns map[string]*Column, indexColumn IndexColumn) string {
	fold := !g.legacyIgnoreQuotes
	if indexColumn.collation != "" {
		return g.canonicalCollationFolding(indexColumn.collation, fold)
	}
	if colName, ok := indexColumn.columnExpr.(*parser.ColName); ok {
		if column := g.findColumnByName(columns, colName.Name); column != nil {
			collation := g.columnCollation(*column, g.currentDomains)
			if collation == "" {
				collation = g.columnCollation(*column, g.desiredDomains)
			}
			return g.canonicalCollationFolding(collation, fold)
		}
	}
	return ""
}

// areSameCollations compares two index-column collation names. PostgreSQL collation names are
// case-sensitive identifiers ("C" and "c" name different collations); the other engines fold case.
func (g *Generator) areSameCollations(a, b string) bool {
	if g.mode == GeneratorModePostgres {
		return a == b
	}
	return strings.EqualFold(a, b)
}

// areSameOperatorClasses reports whether two index columns use the same operator class.
// Operator classes are unquoted identifiers, so they're compared case-insensitively. The database
// omits the default operator class from the DDL it exports, so a default written explicitly in the
// desired DDL has to compare equal to an omitted one.
func (g *Generator) areSameOperatorClasses(indexA Index, indexB Index, columnIndex int) bool {
	operatorClassA := indexA.columns[columnIndex].operatorClass
	operatorClassB := indexB.columns[columnIndex].operatorClass
	if strings.EqualFold(operatorClassA, operatorClassB) {
		return true
	}
	if operatorClassA != "" && operatorClassB != "" {
		return false
	}
	// Exactly one side specifies an operator class here. It matches the omitted one only if the
	// access method defaults to it.
	specified, index := operatorClassA, indexA
	if specified == "" {
		specified, index = operatorClassB, indexB
	}
	return g.config.PostgresDefaultOperatorClasses[index.AccessMethod()+"."+strings.ToLower(specified)]
}

func (g *Generator) areSameIndexes(columns map[string]*Column, indexA Index, indexB Index) bool {
	if indexA.unique != indexB.unique {
		return false
	}
	if indexA.primary != indexB.primary {
		return false
	}
	if indexA.vector != indexB.vector {
		return false
	}
	if indexA.nullsNotDistinct != indexB.nullsNotDistinct {
		return false
	}
	if len(indexA.columns) != len(indexB.columns) {
		return false
	}
	for i, indexAColumn := range indexA.columns {
		if indexAColumn.direction == "" {
			indexAColumn.direction = AscScr
		}
		if indexB.columns[i].direction == "" {
			indexB.columns[i].direction = AscScr
		}
		// TODO: check length?
		var normalizedA, normalizedB string
		typedA, typedB := g.typed(indexA.columns[i].columnExpr, indexB.columns[i].columnExpr)
		normalizedA = g.formatIndexExprForComparison(typedA)
		normalizedB = g.formatIndexExprForComparison(typedB)
		if normalizedA != normalizedB ||
			indexAColumn.direction != indexB.columns[i].direction {
			return false
		}
		if indexA.columns[i].NullsOrdering() != indexB.columns[i].NullsOrdering() {
			return false
		}
		if !g.areSameCollations(g.indexColumnCollation(columns, indexA.columns[i]), g.indexColumnCollation(columns, indexB.columns[i])) {
			return false
		}
		if indexA.columns[i].withoutOverlaps != indexB.columns[i].withoutOverlaps {
			return false
		}
		if !g.areSameOperatorClasses(indexA, indexB, i) {
			return false
		}
	}
	if !g.areSameWhereClause(g.typed(indexA.where, indexB.where)) {
		return false
	}

	if !g.identsSliceEqual(indexA.included, indexB.included) {
		return false
	}

	// For MSSQL UNIQUE constraints (not regular indexes), don't compare options
	// Inline constraints don't include WITH options in their DDL, but the database
	// still has default options that show up in sys.indexes
	// Only skip options comparison for constraints, not regular unique indexes
	if !(g.mode == GeneratorModeMssql && indexA.constraint && indexB.constraint && indexA.unique && indexB.unique) {
		indexAOptions := indexA.options
		indexBOptions := indexB.options
		// MySQL defaults an index to B-tree (but not a vector index), which TiDB never writes out
		if g.mode == GeneratorModeMysql {
			withDefaultUsing := func(index Index, options []IndexOption) []IndexOption {
				if index.vector || findIndexOptionByName(options, "using") != nil {
					return options
				}
				return append(slices.Clone(options), IndexOption{optionName: "using", value: &Value{valueType: ValueTypeStr, raw: "btree", strVal: "btree"}})
			}
			indexAOptions = withDefaultUsing(indexA, indexAOptions)
			indexBOptions = withDefaultUsing(indexB, indexBOptions)
		}
		for _, optionB := range indexBOptions {
			if optionA := findIndexOptionByName(indexAOptions, optionB.optionName); optionA != nil {
				if !g.areSameIdentifiers(optionA.value, optionB.value) {
					return false
				}
			} else {
				return false
			}
		}
	}

	// For MSSQL and MySQL, constraint vs index distinction doesn't matter
	// MSSQL: doesn't support PostgreSQL-style deferrable constraint options
	// MySQL: CONSTRAINT name UNIQUE and UNIQUE KEY name are equivalent
	if g.mode != GeneratorModeMssql && g.mode != GeneratorModeMysql {
		if indexA.constraint != indexB.constraint {
			return false
		}
		if (indexA.constraintOptions != nil) != (indexB.constraintOptions != nil) {
			return false
		}
		if indexA.constraintOptions != nil && indexB.constraintOptions != nil {
			if indexA.constraintOptions.deferrable != indexB.constraintOptions.deferrable {
				return false
			}
			if indexA.constraintOptions.initiallyDeferred != indexB.constraintOptions.initiallyDeferred {
				return false
			}
		}
	}

	return true
}

func (g *Generator) formatIndexExprForComparison(expr parser.Expr) string {
	normalized := normalizeExpr(expr, g.mode)

	if !g.legacyIgnoreQuotes {
		if g.mode == GeneratorModePostgres {
			return g.comparisonDialect().formatExprQuoteAware(normalized)
		}
		if g.mode == GeneratorModeMssql {
			if colName, ok := normalized.(*parser.ColName); ok {
				// SQL Server metadata does not preserve whether a simple identifier was
				// written as `name` or `[name]`, so compare index/PK column refs by their
				// underlying identifier instead of their exported bracket style.
				return strings.ToLower(colName.Name.Name)
			}
		}
	}

	return g.formatLegacyExprForComparison(normalized)
}

// formatLegacyExprForComparison formats an expression for the legacy mode's comparisons, leaving out
// the PostgreSQL schemas that pg_get_indexdef() and pg_get_expr() leave out of function names
func (g *Generator) formatLegacyExprForComparison(expr parser.Expr) string {
	if g.mode == GeneratorModePostgres {
		return parser.StringWithoutSchemas(expr, g.noOpCast, "pg_catalog")
	}
	return parser.String(expr)
}

func (g *Generator) areSameWhereClause(whereA, whereB parser.Expr) bool {
	return g.sameNormalizedExpr(whereA, whereB)
}

// sameNormalizedExpr compares two expressions after normalization, case-sensitively and quote-aware.
func (g *Generator) sameNormalizedExpr(a, b parser.Expr) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}

	normalizedA := normalizeExpr(a, g.mode)
	normalizedB := normalizeExpr(b, g.mode)
	if g.mode == GeneratorModePostgres {
		// Normalization drops parentheses, which canonicalParens puts back where the tree needs them
		normalizedA, normalizedB = canonicalParens(normalizedA), canonicalParens(normalizedB)
	}

	if !g.legacyIgnoreQuotes {
		d := g.comparisonDialect()
		return d.formatExprQuoteAware(normalizedA) == d.formatExprQuoteAware(normalizedB)
	}
	return g.formatLegacyExprForComparison(normalizedA) == g.formatLegacyExprForComparison(normalizedB)
}

// referencedColumns returns the columns that a foreign key references, which are those of the primary key
// where PostgreSQL's REFERENCES names none
func (g *Generator) referencedColumns(foreignKey ForeignKey) []Ident {
	if g.mode != GeneratorModePostgres || len(foreignKey.referenceColumns) > 0 {
		return foreignKey.referenceColumns
	}
	referenced := g.findTableByName(g.desiredTables, foreignKey.referenceTableName)
	if referenced == nil {
		return nil
	}
	primaryKey := referenced.PrimaryKey()
	if primaryKey == nil {
		return nil
	}
	return util.TransformSlice(primaryKey.columns, func(column IndexColumn) Ident { return column.columnExpr.(*parser.ColName).Name })
}

func (g *Generator) haveSameReferencedColumns(a, b ForeignKey) bool {
	columnsA, columnsB := g.referencedColumns(a), g.referencedColumns(b)
	if g.mode == GeneratorModePostgres && (len(columnsA) == 0 || len(columnsB) == 0) {
		// The schema does not have the primary key that the one without columns references
		return len(a.indexColumns) == len(b.indexColumns)
	}
	return slices.EqualFunc(columnsA, columnsB, g.identsEqual)
}

func (g *Generator) areSameForeignKeys(foreignKeyA ForeignKey, foreignKeyB ForeignKey) bool {
	// Compare index columns (source columns of the FK)
	if len(foreignKeyA.indexColumns) != len(foreignKeyB.indexColumns) {
		return false
	}
	for i, col := range foreignKeyA.indexColumns {
		if !g.identsEqual(col, foreignKeyB.indexColumns[i]) {
			return false
		}
	}

	if !g.sameTable(foreignKeyA.referenceTableName, foreignKeyB.referenceTableName) {
		return false
	}

	if !g.haveSameReferencedColumns(foreignKeyA, foreignKeyB) {
		return false
	}

	// Compare ON UPDATE/DELETE actions
	if g.normalizeReferenceOption(foreignKeyA.onUpdate) != g.normalizeReferenceOption(foreignKeyB.onUpdate) {
		return false
	}
	if g.normalizeReferenceOption(foreignKeyA.onDelete) != g.normalizeReferenceOption(foreignKeyB.onDelete) {
		return false
	}
	if foreignKeyA.notForReplication != foreignKeyB.notForReplication {
		return false
	}
	if foreignKeyA.period != foreignKeyB.period {
		return false
	}
	optsA := foreignKeyA.constraintOptions
	optsB := foreignKeyB.constraintOptions
	// Treat nil as equivalent to &ConstraintOptions{false, false} (the default).
	// The pgquery parser always creates a non-nil ConstraintOptions even without
	// a DEFERRABLE clause, while the generic parser creates nil.
	if optsA != nil || optsB != nil {
		da, ia := false, false
		if optsA != nil {
			da, ia = optsA.deferrable, optsA.initiallyDeferred
		}
		db, ib := false, false
		if optsB != nil {
			db, ib = optsB.deferrable, optsB.initiallyDeferred
		}
		if da != db || ia != ib {
			return false
		}
	}

	return true
}

func (g *Generator) areSameExclusions(exclusionA Exclusion, exclusionB Exclusion) bool {
	if exclusionA.indexType != exclusionB.indexType || exclusionA.options != exclusionB.options {
		return false
	}
	if len(exclusionA.exclusions) != len(exclusionB.exclusions) {
		return false
	}
	if !g.areSameWhereClause(g.typed(exclusionA.where, exclusionB.where)) {
		return false
	}
	for i := range exclusionA.exclusions {
		a := exclusionA.exclusions[i]
		b := exclusionB.exclusions[i]
		if a.operator != b.operator || !g.sameNormalizedExpr(g.typed(a.expression, b.expression)) {
			return false
		}
	}
	return true
}

// findExclusionByDefinition returns the first exclusion matching the target by definition, ignoring its name.
func (g *Generator) findExclusionByDefinition(exclusions []Exclusion, target Exclusion) *Exclusion {
	for i := range exclusions {
		if g.areSameExclusions(exclusions[i], target) {
			return &exclusions[i]
		}
	}
	return nil
}

// findUnnamedExclusionByDefinition is like findExclusionByDefinition but skips named exclusions, so a named rename still drops the old one.
func (g *Generator) findUnnamedExclusionByDefinition(exclusions []Exclusion, target Exclusion) *Exclusion {
	for i := range exclusions {
		if exclusions[i].constraintName.IsEmpty() && g.areSameExclusions(exclusions[i], target) {
			return &exclusions[i]
		}
	}
	return nil
}

func (g *Generator) areSameExprs(exprA, exprB parser.Expr) bool {
	if exprA == nil && exprB == nil {
		return true
	}
	if exprA == nil || exprB == nil {
		return false
	}
	normalizedA := normalizeExpr(exprA, g.mode)
	normalizedB := normalizeExpr(exprB, g.mode)
	normalizedA = unwrapOutermostParenExpr(normalizedA)
	normalizedB = unwrapOutermostParenExpr(normalizedB)

	if g.mode == GeneratorModePostgres {
		normalizedA, normalizedB = canonicalParens(normalizedA), canonicalParens(normalizedB)
		return parser.SameForComparison(normalizedA, normalizedB, g.comparisonOptions(false))
	}
	// TODO: case-insensitive comparison is not always correct
	return strings.EqualFold(parser.String(normalizedA), parser.String(normalizedB))
}

// areSamePolicyExprs compares policy expressions. In addition to the generic
// comparison, PostgreSQL drops no-op text casts on function call results
// (e.g. current_setting(...)::text) while storing policy expressions, so
// retry the comparison with such casts stripped from both sides.
func (g *Generator) areSamePolicyExprs(exprA, exprB parser.Expr) bool {
	if g.areSameExprs(exprA, exprB) {
		return true
	}
	if g.mode != GeneratorModePostgres {
		return false
	}
	return g.areSameExprs(stripFuncResultTextCasts(exprA), stripFuncResultTextCasts(exprB))
}

func (g *Generator) areSamePolicies(policyA, policyB Policy) bool {
	if !strings.EqualFold(policyA.scope, policyB.scope) {
		return false
	}
	if !strings.EqualFold(policyA.permissive, policyB.permissive) {
		return false
	}
	if !g.areSamePolicyExprs(g.typed(policyA.using, policyB.using)) {
		return false
	}
	if !g.areSamePolicyExprs(g.typed(policyA.withCheck, policyB.withCheck)) {
		return false
	}
	if len(policyA.roles) != len(policyB.roles) {
		return false
	}
	rolesA := util.SortedCopy(policyA.roles)
	rolesB := util.SortedCopy(policyB.roles)
	for i := range rolesA {
		if !strings.EqualFold(rolesA[i], rolesB[i]) {
			return false
		}
	}
	return true
}

func (g *Generator) normalizeReferenceOption(action string) string {
	if g.mode == GeneratorModeMysql && action == "" {
		return "RESTRICT"
	} else if (g.mode == GeneratorModePostgres || g.mode == GeneratorModeMssql) && action == "" {
		return "NO ACTION"
	} else {
		return action
	}
}

// TODO: Use interface to avoid defining following functions?

func convertIndexesToIndexNames(indexes []Index) []string {
	indexNames := []string{}
	for _, index := range indexes {
		indexNames = append(indexNames, index.name.Name)
	}
	return indexNames
}

func convertForeignKeysToIndexNames(foreignKeys []ForeignKey) []string {
	indexNames := []string{}
	for _, foreignKey := range foreignKeys {
		if !foreignKey.indexName.IsEmpty() {
			indexNames = append(indexNames, foreignKey.indexName.Name)
		} else if !foreignKey.constraintName.IsEmpty() {
			indexNames = append(indexNames, foreignKey.constraintName.Name)
		} // unexpected to reach else (really?)
	}
	return indexNames
}

func removeTableByName(tables []*Table, name string) []*Table {
	removed := false
	ret := []*Table{}

	for _, table := range tables {
		if name == table.name.RawString() {
			removed = true
		} else {
			ret = append(ret, table)
		}
	}

	if !removed {
		log.Fatalf("Failed to removeTableByName: Table `%s` is not found in `%v`", name, tables)
	}
	return ret
}

func generateSequenceClause(sequence *Sequence) string {
	ddl := ""
	if sequence.Name != "" {
		ddl += fmt.Sprintf("SEQUENCE NAME %s ", sequence.Name)
	}
	if sequence.StartWith != nil {
		ddl += fmt.Sprintf("START WITH %d ", *sequence.StartWith)
	}
	if sequence.IncrementBy != nil {
		ddl += fmt.Sprintf("INCREMENT BY %d ", *sequence.IncrementBy)
	}
	if sequence.MinValue != nil {
		ddl += fmt.Sprintf("MINVALUE %d ", *sequence.MinValue)
	}
	if sequence.NoMinValue {
		ddl += "NO MINVALUE "
	}
	if sequence.MaxValue != nil {
		ddl += fmt.Sprintf("MAXVALUE %d ", *sequence.MaxValue)
	}
	if sequence.NoMaxValue {
		ddl += "NO MAXVALUE "
	}
	if sequence.Cache != nil {
		ddl += fmt.Sprintf("CACHE %d ", *sequence.Cache)
	}
	if sequence.Cycle {
		ddl += "CYCLE "
	}
	if sequence.NoCycle {
		ddl += "NO CYCLE "
	}

	return strings.TrimSpace(ddl)
}

// formatDefaultLiteral formats a simple literal default value (string, bool,
// int, float, bit, or ValArg like NULL/CURRENT_TIMESTAMP), without the
// leading "DEFAULT " keyword.
func formatDefaultLiteral(sqlVal *parser.SQLVal) (string, error) {
	defaultVal := parseValue(sqlVal)
	switch defaultVal.valueType {
	case ValueTypeStr:
		return parser.QuoteString(defaultVal.strVal, sqlVal.BackslashEscapes), nil
	case ValueTypeBool:
		return fmt.Sprintf("%t", defaultVal.bitVal), nil
	case ValueTypeInt:
		return fmt.Sprintf("%d", defaultVal.intVal), nil
	case ValueTypeFloat:
		return fmt.Sprintf("%f", defaultVal.floatVal), nil
	case ValueTypeBit:
		// Emit the full bit string; deriving a single bit from bitVal collapsed
		// multi-bit literals like b'101' to b'0'.
		return fmt.Sprintf("b'%s'", defaultVal.raw), nil
	case ValueTypeValArg: // NULL, CURRENT_TIMESTAMP, ...
		return defaultVal.raw, nil
	default:
		return "", fmt.Errorf("unsupported default value type (valueType: '%d')", defaultVal.valueType)
	}
}

// needsMySQLDefaultParens reports whether a literal default value of this type
// must keep the parenthesized DEFAULT (expr) form on MySQL. TEXT/BLOB/JSON/
// GEOMETRY columns reject a bare literal default (error 1101) but accept a
// string or numeric literal wrapped in parentheses. ValArg (CURRENT_TIMESTAMP,
// NULL, ...) and bool defaults are unaffected and keep round-tripping without
// parentheses, as before.
// https://dev.mysql.com/doc/refman/8.0/en/data-type-defaults.html#data-type-defaults-explicit
func needsMySQLDefaultParens(valueType ValueType) bool {
	switch valueType {
	case ValueTypeStr, ValueTypeInt, ValueTypeFloat, ValueTypeBit:
		return true
	default:
		return false
	}
}

// normalizeDefaultExpr normalizes a default for DDL. Normalization moves the cast of an ARRAY
// constructor onto the elements, where a cast of a string literal or a column does not print, so
// the cast of a default that is one is kept to give the array its type.
func normalizeDefaultExpr(expr parser.Expr, mode GeneratorMode) parser.Expr {
	if cast, ok := expr.(*parser.CastExpr); ok && mode == GeneratorModePostgres {
		if _, isArray := cast.Expr.(*parser.ArrayConstructor); isArray {
			return &parser.CastExpr{Expr: normalizeExpr(cast.Expr, mode), Type: normalizeConvertType(cast.Type, mode)}
		}
	}
	return normalizeExpr(expr, mode)
}

func (d dialect) generateDefaultDefinition(defaultDefinition DefaultDefinition) (string, error) {
	expr := defaultDefinition.expression

	if d.mode == GeneratorModeMysql {
		if paren, ok := expr.(*parser.ParenExpr); ok {
			if sqlVal, ok := unwrapParenExpr(paren.Expr).(*parser.SQLVal); ok {
				if needsMySQLDefaultParens(parseValue(sqlVal).valueType) {
					literal, err := formatDefaultLiteral(sqlVal)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("DEFAULT(%s)", literal), nil
				}
			}
		}
	}
	// Every other case (non-MySQL dialects, or a MySQL literal kind that doesn't
	// require the parenthesized form) ignores parentheses a user wrote around a
	// literal default value.
	expr = unwrapParenExpr(expr)

	// Type assertion: Check if it's a simple SQLVal
	if sqlVal, ok := expr.(*parser.SQLVal); ok {
		// Simple value path - maintain existing formatting behavior
		literal, err := formatDefaultLiteral(sqlVal)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("DEFAULT %s", literal), nil
	}

	// Complex expression path
	// Normalize the expression to handle typed literals and other database-specific normalizations
	normalizedExpr := normalizeDefaultExpr(expr, d.mode)
	var exprStr string
	if d.mode == GeneratorModePostgres && !d.legacyIgnoreQuotes {
		exprStr = parser.PostgresFoldedString(normalizedExpr)
	} else {
		exprStr = parser.String(normalizedExpr)
	}
	if d.mode == GeneratorModeMysql || d.mode == GeneratorModeSQLite3 {
		// Enclose expression with parentheses to avoid syntax error
		// https://dev.mysql.com/doc/refman/8.0/en/data-type-defaults.html#data-type-defaults-explicit
		// https://www.sqlite.org/syntax/column-constraint.html
		return fmt.Sprintf("DEFAULT(%s)", exprStr), nil
	}
	return fmt.Sprintf("DEFAULT %s", exprStr), nil
}

func generateSridDefinition(sridVal Value) (string, error) {
	switch sridVal.valueType {
	case ValueTypeInt:
		// SRID option is only for MySQL 8.0.3 or later
		return fmt.Sprintf("/*!80003 SRID %d */", sridVal.intVal), nil
	default:
		return "", fmt.Errorf("unsupported SRID value type (valueType: '%d')", sridVal.valueType)
	}
}

// Ignore owner declarations that manage.owner leaves unmanaged before aggregation, which requires
// each owner to have an object.
func filterDesiredOwners(ddls []DDL, config database.GeneratorConfig) []DDL {
	for _, ddl := range ddls {
		owner, ok := ddl.(*SetTableOwner)
		if !ok || config.IsManagedOwner(owner.owner) {
			continue
		}
		switch {
		case config.ManagesOwners():
			slog.Warn("ALTER TABLE ... OWNER TO is ignored because the role is not listed in manage.owner", "table", owner.tableName.RawString(), "owner", owner.owner)
		case config.ManageOwner != nil:
			slog.Warn("ALTER TABLE ... OWNER TO is ignored because manage.owner is false", "table", owner.tableName.RawString())
		default:
			slog.Warn("ALTER TABLE ... OWNER TO is ignored without manage.owner; owner cannot be diffed against the database", "table", owner.tableName.RawString())
		}
	}
	return FilterOwners(ddls, config)
}

// FilterOwners drops the ALTER ... OWNER TO statements of the roles manage.owner leaves unmanaged.
func FilterOwners(ddls []DDL, config database.GeneratorConfig) []DDL {
	return slices.DeleteFunc(ddls, func(ddl DDL) bool {
		owner, ok := ddl.(*SetTableOwner)
		return ok && !config.IsManagedOwner(owner.owner)
	})
}

// FilterInitialSchemaComment drops the comment that PostgreSQL gives the public schema of every new
// database, which would only be noise in an exported schema file.
func FilterInitialSchemaComment(ddls []DDL) []DDL {
	return slices.DeleteFunc(slices.Clone(ddls), func(ddl DDL) bool {
		comment, ok := ddl.(*Comment)
		return ok && comment.comment.ObjectType == "OBJECT_SCHEMA" &&
			comment.comment.Object[0].Name == "public" && comment.comment.Comment == "standard public schema"
	})
}

// FilterSchemas drops CREATE SCHEMA and COMMENT ON SCHEMA for names outside TargetSchema.
// Export already omits those schemas. A desired file that still declares one
// would try to create a schema that already exists.
func FilterSchemas(ddls []DDL, config database.GeneratorConfig) []DDL {
	if config.TargetSchema == nil {
		return ddls
	}
	filtered := make([]DDL, 0, len(ddls))
	for _, ddl := range ddls {
		schema, ok := ddl.(*Schema)
		if ok && !slices.Contains(config.TargetSchema, schema.schema.Name) {
			continue
		}
		comment, ok := ddl.(*Comment)
		if ok && comment.comment.ObjectType == "OBJECT_SCHEMA" && !slices.ContainsFunc(config.TargetSchema, func(target string) bool {
			return normalizeIdentKey(comment.comment.Object[0], GeneratorModePostgres, config.LegacyIgnoreQuotes, 0) ==
				normalizeIdentKey(parser.NewIdent(target, true), GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)
		}) {
			continue
		}
		filtered = append(filtered, ddl)
	}
	return filtered
}

// FilterObjects applies the table and view filters, then drops the statements that belong to an
// object the filters leave out: its ALTER ... OWNER TO, its triggers and its comments. None of
// them can go through the filters themselves, because they name a table or a view and, running
// before aggregation, the filters cannot tell which, so each would be judged by both target_tables
// and skip_views.
func FilterObjects(ddls []DDL, config database.GeneratorConfig, mode GeneratorMode, defaultSchema string) []DDL {
	filtered := FilterViews(FilterTables(ddls, config), config)
	if !filtersObjects(config) {
		return filtered
	}

	declared := createdObjectNames(ddls, config)
	dropped := maps.Clone(declared)
	for name := range util.CanonicalMapIter(createdObjectNames(filtered, config)) {
		delete(dropped, name)
	}

	indexTables := indexToTableNames(ddls)
	// excluded reports whether the filters leave an object out, so that what belongs to it can be
	// left out with it. An object these DDLs create is judged by what the filters did to it, which
	// tells a table from a view for certain. One they do not create is judged by name against both
	// filters, because nothing is left to say which it is: that is the schema which leaves the
	// object out, and the statements it still carries for it have to go the same way as the ones
	// the other schema carries, or the two stop agreeing about an object neither manages.
	excluded := func(name database.QualifiedName) bool {
		key := normalizeNameKey(name, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)
		if declared[key] {
			return dropped[key]
		}
		raw := []string{name.RawString()}
		return skipTables(raw, config) || skipViews(raw, config)
	}

	result := make([]DDL, 0, len(filtered))
	for _, ddl := range filtered {
		switch stmt := ddl.(type) {
		case *SetTableOwner:
			// An owner statement whose object was never created stays, so that aggregation still
			// reports it as performed before CREATE TABLE.
			if dropped[normalizeNameKey(stmt.tableName, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)] {
				continue
			}
		case *SetColumnStatistics:
			// A statistics target goes with its table the same way.
			if dropped[normalizeNameKey(stmt.tableName, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)] {
				continue
			}
		case *Trigger:
			// A trigger belongs to its table, so a schema that leaves the table out leaves the
			// trigger out too and the trigger reads as obsolete. enable_drop holds the DROP TRIGGER
			// back in a plan, but a run that enables it drops a trigger of a table the filters were
			// told to leave alone.
			if excluded(stmt.tableName) {
				continue
			}
		case *Comment:
			// A comment describes an object rather than naming one, so it has to go wherever the
			// object went: left behind, it would be a comment of the current schema that the
			// desired schema can no longer declare, and the obsolete-comment cleanup would reset it
			// with COMMENT ... IS NULL. That statement carries no DROP, so enable_drop does not hold
			// it back, and a comment of an object the filters exclude cannot be declared back.
			if name, ok := commentObjectName(stmt.comment, indexTables, mode, defaultSchema); ok && excluded(name) {
				continue
			}
		}
		result = append(result, ddl)
	}
	return result
}

// filtersObjects reports whether any of the table and view filters is configured, and therefore
// whether an object can be left out at all.
func filtersObjects(config database.GeneratorConfig) bool {
	return config.TargetTables != nil || len(config.SkipTables) > 0 || len(config.SkipViews) > 0
}

// indexToTableNames maps every index the DDLs create to its table, so that a COMMENT ON INDEX can
// be traced back to the object the filters judged: the comment names the index, not its table. An
// index is keyed by its own name together with the schema of its table, because CREATE INDEX never
// qualifies the index name while COMMENT ON INDEX does, and two schemas may hold indexes of the
// same name.
func indexToTableNames(ddls []DDL) map[string]database.QualifiedName {
	indexTables := map[string]database.QualifiedName{}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateTable:
			for _, index := range stmt.table.indexes {
				indexTables[indexSchemaKey(stmt.table.name.Schema, index.name)] = stmt.table.name
			}
		case *CreateIndex:
			indexTables[indexSchemaKey(stmt.tableName.Schema, stmt.index.name)] = stmt.tableName
		case *AddIndex:
			indexTables[indexSchemaKey(stmt.tableName.Schema, stmt.index.name)] = stmt.tableName
		}
	}
	return indexTables
}

// indexSchemaKey keys an index by the schema it lives in and its own name.
func indexSchemaKey(schema, indexName Ident) string {
	return schema.Name + "\x00" + indexName.Name
}

// commentObjectName returns the table or view a COMMENT describes, so that the comment can be
// matched against the objects the filters removed. A comment on something that is neither, such as
// a type or a function, returns false and is left alone.
func commentObjectName(comment parser.Comment, indexTables map[string]database.QualifiedName, mode GeneratorMode, defaultSchema string) (database.QualifiedName, bool) {
	// The object of a COMMENT is still spelled as it was written, while the name of a table has
	// already been qualified with the default schema, so the comment is qualified the same way
	// before the two are compared.
	object := normalizeCommentObject(&comment, mode, defaultSchema)
	switch comment.ObjectType {
	case "OBJECT_TABLE", "OBJECT_VIEW":
		// [schema, object] or [object]
		return qualifiedNameOf(object)
	case "OBJECT_COLUMN":
		// [schema, object, column] or [object, column]
		if len(object) < 2 {
			return database.QualifiedName{}, false
		}
		return qualifiedNameOf(object[:len(object)-1])
	case "OBJECT_CONSTRAINT", "OBJECT_TRIGGER":
		// [name, schema, object] or [name, object]
		if len(object) < 2 {
			return database.QualifiedName{}, false
		}
		return qualifiedNameOf(object[1:])
	case "OBJECT_INDEX":
		// [schema, index] or [index]: the object is the one the index was created on.
		if len(object) == 0 || len(object) > 2 {
			return database.QualifiedName{}, false
		}
		var schema Ident
		if len(object) == 2 {
			schema = object[0]
		}
		table, ok := indexTables[indexSchemaKey(schema, object[len(object)-1])]
		return table, ok
	default:
		return database.QualifiedName{}, false
	}
}

// qualifiedNameOf reads a [schema, name] or [name] object path as a qualified name.
func qualifiedNameOf(object []Ident) (database.QualifiedName, bool) {
	switch len(object) {
	case 1:
		return database.QualifiedName{Name: object[0]}, true
	case 2:
		return database.QualifiedName{Schema: object[0], Name: object[1]}, true
	default:
		return database.QualifiedName{}, false
	}
}

// createdObjectNames collects the names of the tables and views that the DDLs create.
func createdObjectNames(ddls []DDL, config database.GeneratorConfig) map[string]bool {
	names := map[string]bool{}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateTable:
			names[normalizeNameKey(stmt.table.name, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)] = true
		case *CreatePartitionOf:
			names[normalizeNameKey(stmt.tableName, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)] = true
		case *View:
			names[normalizeNameKey(stmt.name, "", GeneratorModePostgres, config.LegacyIgnoreQuotes, 0)] = true
		}
	}
	return names
}

func collectForeignKeysToSkippedTables(ddls []DDL, config database.GeneratorConfig) []*AddForeignKey {
	var foreignKeys []*AddForeignKey
	for _, ddl := range ddls {
		if add, ok := ddl.(*AddForeignKey); ok && skipTables([]string{add.foreignKey.referenceTableName.RawString()}, config) {
			foreignKeys = append(foreignKeys, add)
		}
	}
	return foreignKeys
}

// withRenamedForeignKey returns a current foreign key as PostgreSQL has it once this run has renamed
// its table and columns
func (g *Generator) withRenamedForeignKey(add *AddForeignKey) *AddForeignKey {
	current := g.findTableByName(g.currentTables, add.tableName)
	if current == nil {
		return add
	}
	desired := g.desiredTableOf(current)
	if desired == nil {
		return add
	}
	renamed := *add
	renamed.tableName = desired.name
	renamed.foreignKey.indexColumns = util.TransformSlice(add.foreignKey.indexColumns, func(name Ident) Ident {
		for _, column := range desired.columns {
			if was := g.renamedColumn(current, column); was != nil && g.identsEqual(was.name, name) {
				return column.name
			}
		}
		return name
	})
	return &renamed
}

func FilterTables(ddls []DDL, config database.GeneratorConfig) []DDL {
	filtered := []DDL{}

	for _, ddl := range ddls {
		tables := []string{}

		switch stmt := ddl.(type) {
		case *CreateTable:
			tables = append(tables, stmt.table.name.RawString())
		case *CreatePartitionOf:
			tables = append(tables, stmt.tableName.RawString())
		case *CreateIndex:
			tables = append(tables, stmt.tableName.RawString())
		case *AddPrimaryKey:
			tables = append(tables, stmt.tableName.RawString())
		case *AddForeignKey:
			tables = append(tables, stmt.tableName.RawString())
			tables = append(tables, stmt.foreignKey.referenceTableName.RawString())
		case *AddIndex:
			tables = append(tables, stmt.tableName.RawString())
		}

		if skipTables(tables, config) {
			continue
		}

		filtered = append(filtered, ddl)
	}

	return filtered
}

func skipTables(tables []string, config database.GeneratorConfig) bool {
	if config.TargetTables != nil {
		for _, t := range tables {
			if !containsRegexpString(config.TargetTables, t) {
				return true
			}
		}
	}

	for _, t := range tables {
		if containsRegexpString(config.SkipTables, t) {
			return true
		}
	}
	return false
}

func FilterViews(ddls []DDL, config database.GeneratorConfig) []DDL {
	filtered := []DDL{}

	for _, ddl := range ddls {
		views := []string{}

		switch stmt := ddl.(type) {
		case *CreateIndex:
			views = append(views, stmt.tableName.RawString())
		case *View:
			views = append(views, stmt.name.RawString())
		}

		if skipViews(views, config) {
			continue
		}

		filtered = append(filtered, ddl)
	}

	return filtered
}

func FilterPrivileges(ddls []DDL, config database.GeneratorConfig) []DDL {
	if config.ManagePrivileges != nil && len(config.ManagedRoles) > 0 {
		slog.Warn("both manage.privilege and managed_roles are set; managed_roles is ignored (deprecated by the manage: RFC)")
	}

	// If no roles specified, exclude all privileges
	if !config.ManagesPrivileges() {
		filtered := []DDL{}
		for _, ddl := range ddls {
			switch ddl.(type) {
			case *GrantPrivilege, *RevokePrivilege:
				// Skip all privilege-related DDLs
				continue
			default:
				filtered = append(filtered, ddl)
			}
		}
		return filtered
	}

	// Filter privileges to only include specified roles
	filtered := []DDL{}
	// Map to consolidate grants by table and privileges
	grantsByTableAndPrivs := make(map[string]*GrantPrivilege)
	grantsOrder := []string{} // Track order of insertion
	revokesByTableAndGrantee := make(map[string]*RevokePrivilege)
	revokesOrder := []string{} // Track order of insertion

	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *GrantPrivilege:
			// Filter grantees to only include those in config
			includedGrantees := []string{}
			for _, grantee := range stmt.grantees {
				if isManagedGrantee(config, grantee) {
					includedGrantees = append(includedGrantees, grantee)
				}
			}

			if len(includedGrantees) > 0 {
				// Sort privileges for consistent key. WITH GRANT OPTION is part of
				// the key so grants that differ only by grant option are not merged.
				sortedPrivs := util.SortedCopy(util.TransformSlice(stmt.privileges, Privilege.String))
				key := fmt.Sprintf("%s:%s:%s:%t", stmt.objectType, stmt.tableName.RawString(), strings.Join(sortedPrivs, ","), stmt.withGrantOption)

				if existing, ok := grantsByTableAndPrivs[key]; ok {
					// Add grantees to existing grant with same table and privileges
					added := 0
					for _, grantee := range includedGrantees {
						if !slices.Contains(existing.grantees, grantee) {
							existing.grantees = append(existing.grantees, grantee)
							added++
						}
					}
					// Keep the statement text in step with the grantee list. The
					// consolidated entry is emitted verbatim by --export, so a
					// grantee that is only recorded in the field would be dropped
					// from the exported schema, and re-applying that export would
					// revoke its privileges.
					//
					// Only a statement that contributes exactly one grantee is
					// merged into the text: that is the shape the exporter emits,
					// and it lets the grantee be spelled the way its own statement
					// spells it. Anything else keeps the previous behavior rather
					// than risking a rewritten statement that names a grantee the
					// configuration excluded.
					if added == 1 && len(includedGrantees) == 1 {
						if granteeText, ok := granteeTextInGrantStatement(stmt.statement, includedGrantees[0]); ok {
							existing.statement = appendGranteeToGrantStatement(existing.statement, granteeText)
						}
					}
				} else {
					// Create new grant with filtered grantees
					grantsByTableAndPrivs[key] = &GrantPrivilege{
						statement:       stmt.statement,
						tableName:       stmt.tableName,
						grantees:        includedGrantees,
						privileges:      stmt.privileges,
						withGrantOption: stmt.withGrantOption,
						objectType:      stmt.objectType,
					}
					grantsOrder = append(grantsOrder, key)
				}
			}
		case *RevokePrivilege:
			// Process each grantee separately and consolidate
			for _, grantee := range stmt.grantees {
				if isManagedGrantee(config, grantee) {
					key := fmt.Sprintf("%s:%s:%s", stmt.objectType, stmt.tableName.RawString(), grantee)
					if existing, ok := revokesByTableAndGrantee[key]; ok {
						existing.privileges = mergePrivileges(existing.privileges, stmt.privileges)
					} else {
						// Create new revoke for this grantee
						revokesByTableAndGrantee[key] = &RevokePrivilege{
							statement:     stmt.statement,
							tableName:     stmt.tableName,
							grantees:      []string{grantee},
							privileges:    stmt.privileges,
							cascadeOption: stmt.cascadeOption,
							objectType:    stmt.objectType,
						}
						revokesOrder = append(revokesOrder, key)
					}
				}
			}
		default:
			// Include all non-privilege DDLs
			filtered = append(filtered, ddl)
		}
	}

	// Add all consolidated grants to the result in original order
	for _, key := range grantsOrder {
		filtered = append(filtered, grantsByTableAndPrivs[key])
	}

	for _, key := range revokesOrder {
		filtered = append(filtered, revokesByTableAndGrantee[key])
	}

	return filtered
}

func skipViews(views []string, config database.GeneratorConfig) bool {
	for _, v := range views {
		if containsRegexpString(config.SkipViews, v) {
			return true
		}
	}
	return false
}

func containsRegexpString(strs []string, str string) bool {
	for _, s := range strs {
		if regexp.MustCompile("^" + s + "$").MatchString(str) {
			return true
		}
	}
	return false
}

func FilterExtensions(ddls []DDL, config database.GeneratorConfig) []DDL {
	if !config.SkipExtension && config.ManageExtensions == nil {
		return ddls
	}

	filtered := []DDL{}
	for _, ddl := range ddls {
		if stmt, ok := ddl.(*Extension); ok {
			if config.SkipExtension {
				slog.Debug("--skip-extension is enabled; excluding extension from management", "extension", stmt.extension.Name.Name)
				continue
			}
			name := stmt.extension.Name.Name
			if _, matched := matchManageObjectRule(*config.ManageExtensions, name); !matched {
				slog.Debug("extension matches no manage.extension rule; excluding it from management", "extension", name)
				continue
			}
		}
		filtered = append(filtered, ddl)
	}
	return filtered
}

func matchManageObjectRule(rules []database.ManageObjectRule, name string) (database.ManageObjectRule, bool) {
	return database.MatchManageObjectRule(rules, name)
}

// FilterFunctions drops CREATE/COMMENT FUNCTION DDLs whose function is not
// managed by manage.function, so unmanaged functions are excluded from the diff
// on both the desired and current sides (allow-list model). When manage.function
// is unset, all functions are managed (unchanged behavior).
//
// A rule's target matches against the function name only; manage.function is
// scoped to the schemas target_schema names, or to the default schema when
// target_schema is unset (matching the manage: RFC, where a rule with no schema
// field defaults to the default schema). Functions in other schemas are left
// untouched. Schema-qualified rules are not implemented yet.
func FilterFunctions(ddls []DDL, config database.GeneratorConfig, defaultSchema string) []DDL {
	if config.ManageFunctions == nil {
		return ddls
	}

	filtered := []DDL{}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *Function:
			if !isManagedFunction(config, defaultSchema, stmt.name.Schema.Name, stmt.name.Name.Name) {
				slog.Debug("function is not managed by any manage.function rule; excluding it", "schema", stmt.name.Schema.Name, "function", stmt.name.Name.Name)
				continue
			}
		case *Comment:
			// The parser writes the object type as OBJECT_FUNCTION, the form every other
			// comparison in this package uses. Matching it against "FUNCTION" never held,
			// so no comment was ever excluded here.
			if stmt.comment.ObjectType == "OBJECT_FUNCTION" && len(stmt.comment.Object) > 0 {
				schema := ""
				if len(stmt.comment.Object) >= 2 {
					schema = stmt.comment.Object[len(stmt.comment.Object)-2].Name
				}
				name := stmt.comment.Object[len(stmt.comment.Object)-1].Name
				if !isManagedFunction(config, defaultSchema, schema, name) {
					continue
				}
			}
		}
		filtered = append(filtered, ddl)
	}
	return filtered
}

// FilterSequences drops the CREATE SEQUENCE, OWNER TO and COMMENT ON SEQUENCE DDLs of sequences
// manage.sequence does not manage, on both the desired and the current side, so an
// unmanaged sequence takes no part in the diff (allow-list model). With manage.sequence
// unset every sequence is managed, which is the behavior without this setting.
//
// A rule's target is matched against the sequence name alone, and manage.sequence is scoped
// by schema the same way manage.function is: see inManagedSchema. Sequences in a schema the
// rules do not reach are left alone, and schema-qualified rules are not implemented yet.
//
// The comment of an unmanaged sequence is dropped here as well. A comment belongs to the
// object it describes, and keeping it would compare a comment whose sequence is out of
// scope -- which emits COMMENT ON SEQUENCE ... IS NULL, a statement that carries no DROP
// for enable_drop to hold back and whose wording cannot be restored from a declaration
// that was never made.
func FilterSequences(ddls []DDL, config database.GeneratorConfig, defaultSchema string) []DDL {
	if config.ManageSequences == nil {
		return ddls
	}

	filtered := []DDL{}
	for _, ddl := range ddls {
		switch stmt := ddl.(type) {
		case *CreateSequence:
			if !isManagedSequence(config, defaultSchema, stmt.name.Schema.Name, stmt.name.Name.Name) {
				slog.Debug("sequence is not managed by any manage.sequence rule; excluding it", "schema", stmt.name.Schema.Name, "sequence", stmt.name.Name.Name)
				continue
			}
		case *SetTableOwner:
			if stmt.sequence && !isManagedSequence(config, defaultSchema, stmt.tableName.Schema.Name, stmt.tableName.Name.Name) {
				continue
			}
		case *Comment:
			if stmt.comment.ObjectType == "OBJECT_SEQUENCE" && len(stmt.comment.Object) > 0 {
				schema := ""
				if len(stmt.comment.Object) >= 2 {
					schema = stmt.comment.Object[len(stmt.comment.Object)-2].Name
				}
				name := stmt.comment.Object[len(stmt.comment.Object)-1].Name
				if !isManagedSequence(config, defaultSchema, schema, name) {
					continue
				}
			}
		}
		filtered = append(filtered, ddl)
	}
	return filtered
}

// sequenceDefaultBounds returns the MINVALUE and MAXVALUE PostgreSQL gives a sequence
// whose declaration states neither, which depend on the sequence's type and on the sign of
// its increment: counting up it starts at 1 and stops at the type's maximum, counting down
// it starts at -1 and stops at the type's minimum.
// https://www.postgresql.org/docs/current/sql-createsequence.html
func sequenceDefaultBounds(current, desired *Sequence) (int64, int64) {
	typ := current.Type
	if desired.Type != "" {
		typ = desired.Type
	}
	var low, high int64
	switch normalizeTypeName(typ, GeneratorModePostgres) {
	case "smallint":
		low, high = math.MinInt16, math.MaxInt16
	case "integer":
		low, high = math.MinInt32, math.MaxInt32
	default: // bigint, and whatever else PostgreSQL would have rejected
		low, high = math.MinInt64, math.MaxInt64
	}

	increment := int64(1)
	if current.IncrementBy != nil {
		increment = *current.IncrementBy
	}
	if desired.IncrementBy != nil {
		increment = *desired.IncrementBy
	}
	if increment < 0 {
		return low, -1
	}
	return 1, high
}

func isManagedSequence(config database.GeneratorConfig, defaultSchema, schema, name string) bool {
	if !inManagedSchema(config, defaultSchema, schema) {
		return false
	}
	_, matched := matchManageObjectRule(*config.ManageSequences, name)
	return matched
}

// inManagedSchema reports whether a manage.* rule can reach an object in schema: the
// schemas target_schema names when it is set, and the default schema otherwise. An empty
// schema means the default. manage.function and manage.sequence share it, so that a config
// naming the schema it manages does not end up managing functions there but no sequences.
func inManagedSchema(config database.GeneratorConfig, defaultSchema, schema string) bool {
	if schema == "" {
		schema = defaultSchema
	}
	if len(config.TargetSchema) > 0 {
		return slices.Contains(config.TargetSchema, schema)
	}
	return schema == defaultSchema
}

// isManagedFunction reports whether a function is managed by manage.function: it
// must live in a schema the rules reach (an empty schema means the default) and
// its name must match a rule.
//
// The rules reach the schemas target_schema names when it is set, and the default
// schema otherwise. The default schema is current_schema(), which comes from the
// connection's search_path, so without this a config that names the schema it
// manages would still have its functions selected by the session: on a database
// whose functions live in the schema target_schema names, turning on
// manage.function at all stops every function being diffed, and the apply still
// succeeds.
func isManagedFunction(config database.GeneratorConfig, defaultSchema, schema, name string) bool {
	if !inManagedSchema(config, defaultSchema, schema) {
		return false
	}
	_, matched := matchManageObjectRule(*config.ManageFunctions, name)
	return matched
}

// isManagedGrantee reports whether privileges for grantee are managed: by
// manage.privilege rules when present, else by the legacy managed_roles list.
func isManagedGrantee(config database.GeneratorConfig, grantee string) bool {
	if config.ManagePrivileges != nil {
		_, matched := database.MatchManageObjectRule(*config.ManagePrivileges, grantee)
		return matched
	}
	return slices.Contains(config.ManagedRoles, grantee)
}

// ruleAllowsDrop reports whether a manage.* rule matches name and lets it be dropped.
func ruleAllowsDrop(rules []database.ManageObjectRule, name string) bool {
	rule, matched := matchManageObjectRule(rules, name)
	return matched && rule.Drop
}

// generateDropTableDDLsWithDependencies generates DROP TABLE statements in the correct order
// considering foreign key dependencies. Tables that reference other tables are dropped first.
// It also generates DROP CONSTRAINT statements for foreign keys from tables that will NOT be
// dropped but reference tables that WILL be dropped.
func (g *Generator) generateDropTableDDLsWithDependencies(tablesToDrop []*Table) []statement {
	var sortedTablesToDrop []*Table

	// Build a set of tables to be dropped for quick lookup
	tablesToDropSet := make(map[string]bool)
	for _, table := range tablesToDrop {
		tablesToDropSet[table.name.RawString()] = true
	}

	if len(tablesToDrop) <= 1 {
		// If there are no or only one table to drop, no sorting needed.
		sortedTablesToDrop = tablesToDrop
	} else {
		// Build reverse dependency graph for drops
		// For drops: if table A references table B, then B depends on A (B can't be dropped until A is dropped)
		tableDependencies := make(map[string][]string)
		tableMap := make(map[string]*Table)

		// First, build a map of tables to be dropped for quick lookup
		for _, table := range tablesToDrop {
			tableMap[table.name.RawString()] = table
			tableDependencies[table.name.RawString()] = []string{}
		}

		// Now build reverse dependencies
		// For each table, find which other tables (in the drop list) reference it
		for _, table := range tablesToDrop {
			for _, fk := range table.foreignKeys {
				// Skip self-referential FKs using quote-aware comparison
				if g.qualifiedNamesEqual(table.name, fk.referenceTableName) {
					continue
				}
				refTableName := fk.referenceTableName.RawString()
				if refTableName != "" {
					// If the referenced table is also being dropped
					if _, exists := tableMap[refTableName]; exists {
						// The referenced table depends on this table being dropped first
						tableDependencies[refTableName] = append(tableDependencies[refTableName], table.name.RawString())
					}
				}
			}
		}

		g.sequenceDropDependencies(tableMap, tableDependencies)

		sorted := topologicalSort(tablesToDrop, tableDependencies, func(t *Table) string {
			return t.name.RawString()
		})

		if len(sorted) != 0 {
			sortedTablesToDrop = sorted
		} else {
			// If circular dependency is detected, fall back to the original order.
			sortedTablesToDrop = tablesToDrop
		}
	}

	var ddls []statement

	// Drop foreign key constraints from tables that will NOT be dropped
	// but reference tables that WILL be dropped
	for _, currentTable := range g.currentTables {
		// Skip tables that will be dropped (their FKs will be dropped with the table)
		if tablesToDropSet[currentTable.name.RawString()] {
			continue
		}

		for _, fk := range currentTable.foreignKeys {
			// Skip foreign keys without constraint names
			if fk.constraintName.IsEmpty() {
				continue
			}

			// Skip self-referential FKs
			if g.qualifiedNamesEqual(currentTable.name, fk.referenceTableName) {
				continue
			}

			refTableName := fk.referenceTableName.RawString()
			// If the referenced table is being dropped, we need to drop this FK first
			if tablesToDropSet[refTableName] {
				ddls = append(ddls, g.alterTable(currentTable.name, dropConstraintAction{name: fk.constraintName}))
			}
		}
	}

	for _, table := range sortedTablesToDrop {
		ddls = append(ddls, dropObjectStatement{d: g.dialect, kind: "TABLE", name: table.name})
	}
	return ddls
}

func splitTableName(table string, defaultSchema string) (string, string) {
	schemaTable := strings.SplitN(table, ".", 2)
	if len(schemaTable) == 2 {
		return schemaTable[0], schemaTable[1]
	} else {
		return defaultSchema, table
	}
}

func isValidAlgorithm(algorithm string) bool {
	switch strings.ToUpper(algorithm) {
	case "INPLACE", "COPY", "INSTANT":
		return true
	default:
		return false
	}
}

func isValidLock(lock string) bool {
	switch strings.ToUpper(lock) {
	case "DEFAULT", "NONE", "SHARED", "EXCLUSIVE":
		return true
	default:
		return false
	}
}

// Escape a string and add quotes to form a legal SQL string constant.
func StringConstant(s string) string {
	return parser.QuoteString(s, false)
}
