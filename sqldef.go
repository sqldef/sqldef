package sqldef

import (
	_ "embed"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/sqldef/sqldef/v3/schema"
	"github.com/sqldef/sqldef/v3/util"
)

//go:embed VERSION
var version string

// GetVersion returns the version of sqldef read from VERSION file.
func GetVersion() string {
	return strings.TrimSpace(version)
}

// GetRevision returns the git revision of sqldef.
// It is automatically populated from Go's embedded VCS info.
// Returns empty string if vcs.revision is not available (e.g., when built without .git directory).
func GetRevision() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && len(setting.Value) >= 7 {
				return setting.Value[:7]
			}
		}
	}
	return ""
}

// GetFullVersion returns the version string for --version output.
// Returns "X.Y.Z (abc1234)" if revision is available, otherwise just "X.Y.Z".
func GetFullVersion() string {
	if rev := GetRevision(); rev != "" {
		return fmt.Sprintf("%s (%s)", GetVersion(), rev)
	}
	return GetVersion()
}

type Options struct {
	DesiredDDLs string
	CurrentFile string
	DryRun      bool
	Export      bool
	Check       bool // Like --dry-run, but exit 2 when DDL would be applied (CI gate).
	BeforeApply string
	Config      database.GeneratorConfig
}

// CheckExitCode is the exit code returned by --check when the database schema
// diverges from the desired schema (i.e. one or more DDL statements would have
// been applied). Matches the convention of diff(1) and `terraform plan -detailed-exitcode`.
const CheckExitCode = 2

// Main function shared by all commands
func Run(generatorMode schema.GeneratorMode, db database.Database, sqlParser database.Parser, options *Options) {
	if generatorMode == schema.GeneratorModePostgres {
		options.Config.PostgresSettings, options.Config.PostgresUpdatesBefore, options.Config.PostgresCommitsBefore = parser.PostgresSettings(options.BeforeApply)
		if options.Config.ManagesOwnersImplicitly() {
			slog.Warn("manage.owner is not set, so ownership of all roles is managed because manage.privilege or managed_roles is set. From psqldef v4, an unset manage.owner will not manage ownership. Set manage.owner to true, false, or a list of role names.")
		}
	} else {
		if options.Config.ManageOwner != nil {
			slog.Warn("manage.owner is supported only by psqldef and will be ignored")
		}
		// Only PostgreSQL has owners; privilege management must not turn owner declarations on.
		options.Config.ManageOwner = &database.ManageOwnerConfig{}
	}

	// Set the generator config on the database for privilege filtering
	// Note: MySQL will populate MysqlLowerCaseTableNames from the server
	db.SetGeneratorConfig(options.Config)
	options.Config = db.GetGeneratorConfig()

	currentDDLs, err := db.ExportDDLs()
	if err != nil {
		log.Fatalf("Error on ExportDDLs: %s", err)
	}

	defaultSchema := db.GetDefaultSchema()

	ddlSuffix := ddlSuffixOf(generatorMode)

	if options.Export {
		if currentDDLs == "" {
			fmt.Printf("-- No table exists --\n")
		} else {
			ddls, err := schema.ParseDDLs(generatorMode, sqlParser, currentDDLs, defaultSchema)
			if err != nil {
				log.Fatal(err)
			}
			ddls = schema.FilterObjects(ddls, options.Config, generatorMode, defaultSchema)
			ddls = schema.FilterOwners(ddls, options.Config)
			ddls = schema.FilterPrivileges(ddls, options.Config)
			ddls = schema.FilterExtensions(ddls, options.Config)
			ddls = schema.FilterFunctions(ddls, options.Config, defaultSchema)
			ddls = schema.FilterSequences(ddls, options.Config, defaultSchema)
			ddls = schema.FilterSequenceOwnedBy(ddls, options.Config)
			ddls = schema.FilterInitialSchemaComment(ddls)
			if len(ddls) == 0 {
				fmt.Printf("-- No table exists --\n")
			}
			for i, ddl := range ddls {
				if i > 0 {
					fmt.Println()
				}
				fmt.Printf("%s;\n", ddl.Statement())
				fmt.Print(ddlSuffix)
			}
		}
		return
	}

	ddls, recreatedEnums, err := schema.GenerateIdempotentDDLsKeepingEnumTypes(generatorMode, sqlParser, options.DesiredDDLs, currentDDLs, options.Config, defaultSchema, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(ddls) == 0 {
		fmt.Println("-- Nothing is modified --")
		return
	}

	if options.DryRun || options.Check || len(options.CurrentFile) > 0 {
		dryRunDB, err := database.NewDryRunDatabase(db)
		if err != nil {
			log.Fatal(err)
		}
		defer dryRunDB.Close()
		db = dryRunDB
	}

	err = RunDDLs(generatorMode, db, sqlParser, options, currentDDLs, ddls, recreatedEnums, database.StdoutLogger{})
	if err != nil {
		log.Fatal(err)
	}

	if options.Check {
		// Schema is out of sync: signal to CI without erroring.
		os.Exit(CheckExitCode)
	}
}

// RunDDLs runs the DDLs generated for the options and the current schema. If PostgreSQL rejects them
// while they create enum types again, it goes on as if run again for the other changes only, and
// then for each of the types alone. A run that is a single transaction leaves the database as
// before if it fails.
func RunDDLs(generatorMode schema.GeneratorMode, db database.Database, sqlParser database.Parser, options *Options, currentDDLs string, ddls []string, recreatedEnums []string, logger database.Logger) error {
	ddlSuffix := ddlSuffixOf(generatorMode)
	err := database.RunDDLs(db, ddls, options.BeforeApply, ddlSuffix, logger)
	if err == nil || len(recreatedEnums) == 0 || !database.IsRejection(err) {
		return err
	}

	// The settings of --before-apply must not reach the next export and run
	db.DB().SetMaxIdleConns(0)

	// Its updates must run once, so that no more than one of the following runs may commit them
	updatesBefore := options.Config.PostgresUpdatesBefore
	// The only type is to blame, unless another one that is not created again has new values
	retries := len(recreatedEnums) > 1 || database.IsUseOfNewEnumValue(err)
	const reason = "PostgreSQL rejected the migration that creates it again: "
	untried := "PostgreSQL rejected the whole migration. The type is tried alone after the other changes: "
	if updatesBefore {
		untried = "PostgreSQL rejected the whole migration. Run psqldef again to try the type alone if this run ends without it: "
	}
	kept := map[string]string{}
	for _, name := range recreatedEnums {
		if retries {
			kept[name] = untried + err.Error()
		} else {
			kept[name] = reason + err.Error()
		}
	}
	generate := func(kept map[string]string) ([]string, []string, error) {
		return schema.GenerateIdempotentDDLsKeepingEnumTypes(generatorMode, sqlParser, options.DesiredDDLs, currentDDLs, options.Config, db.GetDefaultSchema(), kept)
	}
	run := func(ddls []string) error {
		return database.RunDDLs(db, ddls, options.BeforeApply, ddlSuffix, logger)
	}

	others, _, err := generate(kept)
	if err != nil {
		return err
	}
	hasOthers := slices.ContainsFunc(others, func(ddl string) bool { return !database.IsCommentedOut(ddl) })
	if hasOthers || !retries || !updatesBefore {
		// Also tells whether the types are to blame, before their tables are written again
		err = run(others)
		if database.IsUseOfNewEnumValue(err) && !updatesBefore {
			// The new values of a type that is not created again have to be committed before their use
			if err := run(throughAddedEnumValues(others)); err != nil {
				return err
			}
			if currentDDLs, err = db.ExportDDLs(); err != nil {
				return err
			}
			if others, _, err = generate(kept); err != nil {
				return err
			}
			err = run(others)
		}
		if updatesBefore && database.IsUseOfNewEnumValue(err) {
			// One of the types may be the one with the new value
		} else if err != nil || updatesBefore || !retries {
			return err
		}
	}

	for _, name := range recreatedEnums {
		if currentDDLs, err = db.ExportDDLs(); err != nil {
			return err
		}
		allButOne := maps.Clone(kept)
		delete(allButOne, name)
		ddls, recreated, err := generate(allButOne)
		if err != nil {
			return err
		}
		if len(recreated) == 0 {
			continue
		}
		if err := run(ddls); database.IsRejection(err) {
			kept[name] = reason + err.Error()
			slog.Warn("An enum type is not created again to remove or reorder its values.", "type", name, "reason", kept[name])
		} else if err != nil || updatesBefore {
			return err
		}
	}
	if updatesBefore {
		return run(others)
	}
	return nil
}

// throughAddedEnumValues returns the DDLs up to the last one that adds a value to an enum type,
// which come before those that use the value
func throughAddedEnumValues(ddls []string) []string {
	for i, ddl := range slices.Backward(ddls) {
		if strings.HasPrefix(ddl, "ALTER TYPE ") && strings.Contains(ddl, " ADD VALUE ") {
			return ddls[:i+1]
		}
	}
	return nil
}

func ddlSuffixOf(generatorMode schema.GeneratorMode) string {
	if generatorMode == schema.GeneratorModeMssql {
		return "GO\n"
	}
	return ""
}

func ParseFiles(files []string) []string {
	if len(files) == 0 {
		panic("ParseFiles got empty files") // assume default:"-"
	}

	result := make([]string, 0, len(files))
	for _, f := range files {
		result = append(result, strings.Split(f, ",")...)
	}

	return util.TransformSlice(result, func(r string) string {
		return strings.TrimSpace(r)
	})
}

func ReadFiles(filepaths []string) (string, error) {
	var result strings.Builder
	for _, filepath := range filepaths {
		f, err := ReadFile(filepath)
		if err != nil {
			return "", err
		}
		_, err = result.WriteString(f)
		if err != nil {
			return "", err
		}
	}
	return result.String(), nil
}

func ReadFile(filepath string) (string, error) {
	var err error
	var buf []byte

	if filepath == "-" {
		stat, _ := os.Stdin.Stat()
		if (stat.Mode() & os.ModeCharDevice) != 0 {
			return "", fmt.Errorf("stdin is not piped")
		}

		buf, err = io.ReadAll(os.Stdin)
	} else {
		buf, err = os.ReadFile(filepath)
	}

	if err != nil {
		return "", err
	}
	return string(buf), nil
}

func ParseSkipTables(skipFile string) []string {
	skipTables := []string{}
	if raw, err := ReadFile(skipFile); err == nil {
		trimmedRaw := strings.TrimSpace(raw)
		if trimmedRaw == "" {
			return []string{}
		}
		skipTables = strings.Split(strings.Trim(trimmedRaw, "\n"), "\n")
	}

	return skipTables
}
