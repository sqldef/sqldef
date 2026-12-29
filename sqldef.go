package sqldef

import (
	"cmp"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/sqldef/sqldef/v3/database"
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
	if generatorMode == schema.GeneratorModePostgres && !schema.OnlySetsLimits(options.BeforeApply) {
		options.Config.PostgresKeepMaterializedViews = "--before-apply does more than SET what limits the run, such as lock_timeout, so the views may not be what they are now once it has run"
	}

	var recreatedViews []database.QualifiedName
	options.Config.PostgresOnRecreatedView = func(view database.QualifiedName) {
		recreatedViews = append(recreatedViews, view)
	}

	currentDDLs, err := db.ExportDDLs()
	if err != nil {
		log.Fatalf("Error on ExportDDLs: %s", err)
	}

	defaultSchema := db.GetDefaultSchema()

	var ddlSuffix string
	if generatorMode == schema.GeneratorModeMssql {
		ddlSuffix = "GO\n"
	} else {
		ddlSuffix = ""
	}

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

	ddls, err := schema.GenerateIdempotentDDLs(generatorMode, sqlParser, options.DesiredDDLs, currentDDLs, options.Config, defaultSchema)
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

	checkRecreatedViews := func(tx *sql.Tx) error {
		var unreadable unreadableViewsError
		for _, view := range recreatedViews {
			var viewType, definition string
			err := tx.QueryRow("SELECT CASE relkind WHEN 'm' THEN 'MATERIALIZED VIEW' ELSE 'VIEW' END, pg_get_viewdef(oid) FROM pg_catalog.pg_class WHERE oid = to_regclass($1)", writtenName(view, defaultSchema)).Scan(&viewType, &definition)
			if errors.Is(err, sql.ErrNoRows) {
				continue // The view is not created yet
			}
			if err != nil {
				return err
			}
			if err := schema.CheckReadable(generatorMode, sqlParser, currentDDLs, viewType, definition, defaultSchema); err != nil {
				unreadable.views = append(unreadable.views, view)
				unreadable.reasons = append(unreadable.reasons, fmt.Errorf("psqldef could not read the definition that PostgreSQL gave %s, and would fail from the next run on: %w", view.RawString(), err))
			}
		}
		if len(unreadable.views) > 0 {
			return unreadable
		}
		return nil
	}
	err = database.RunCheckedDDLs(db, ddls, options.BeforeApply, ddlSuffix, database.StdoutLogger{}, checkRecreatedViews)
	if err != nil && generatorMode == schema.GeneratorModePostgres && options.Config.PostgresKeepMaterializedViews == "" && canStartOver(err) {
		err = runWithoutMaterializedViewChanges(db, sqlParser, options, currentDDLs, ddls, err)
	}
	if err != nil {
		log.Fatal(err)
	}

	if options.Check {
		// Schema is out of sync: signal to CI without erroring.
		os.Exit(CheckExitCode)
	}
}

// runWithoutMaterializedViewChanges starts a failed run over if it changes materialized views, and leaves
// them as they are this time: whether they can be dropped and created again shows only when that is tried,
// and what else the run does should not depend on it. Otherwise, it returns the error of the failed run.
func runWithoutMaterializedViewChanges(db database.Database, sqlParser database.Parser, options *Options, currentDDLs string, failedDDLs []string, failure error) error {
	config := options.Config
	config.PostgresKeepMaterializedViews = "the run failed with a change of a materialized view"
	if unreadable, ok := errors.AsType[unreadableViewsError](failure); ok {
		config.PostgresUnreadableViews = unreadable.views
	}
	executed := func(ddls []string) []string {
		return slices.DeleteFunc(slices.Clone(ddls), database.IsCommentedOut)
	}
	ddls, err := schema.GenerateIdempotentDDLs(schema.GeneratorModePostgres, sqlParser, options.DesiredDDLs, currentDDLs, config, db.GetDefaultSchema())
	if err != nil || slices.Equal(executed(ddls), executed(failedDDLs)) {
		return failure
	}
	if _, ok := errors.AsType[database.PartlyAppliedError](failure); ok {
		// This goes on from what is committed, as the next run would
		if currentDDLs, err = db.ExportDDLs(); err != nil {
			return failure
		}
		if ddls, err = schema.GenerateIdempotentDDLs(schema.GeneratorModePostgres, sqlParser, options.DesiredDDLs, currentDDLs, config, db.GetDefaultSchema()); err != nil {
			return failure
		}
	}
	slog.Warn("The run failed, so it starts over and leaves the materialized views whose definitions change as they are", "reason", failure)
	if len(ddls) == 0 {
		fmt.Println("-- Nothing is modified --")
		return nil
	}
	return database.RunDDLs(db, ddls, options.BeforeApply, "", database.StdoutLogger{})
}

// writtenName returns a name as SQL writes it, so that PostgreSQL folds it as it folded the one in the schema
func writtenName(name database.QualifiedName, defaultSchema string) string {
	write := func(ident database.Ident) string {
		if ident.Quoted {
			return `"` + strings.ReplaceAll(ident.Name, `"`, `""`) + `"`
		}
		return ident.Name
	}
	return cmp.Or(write(name.Schema), `"`+defaultSchema+`"`) + "." + write(name.Name)
}

// unreadableViewsError is why a run that would have every later run fail is rolled back
type unreadableViewsError struct {
	views   []database.QualifiedName
	reasons []error
}

func (e unreadableViewsError) Error() string { return errors.Join(e.reasons...).Error() }

// canStartOver reports whether the run failed for a reason that is there in the next run too, unlike a lock
// timeout
func canStartOver(err error) bool {
	var state interface{ SQLState() string }
	if partly, ok := errors.AsType[database.PartlyAppliedError](err); ok && !partly.RolledBack {
		return false
	}
	if _, ok := errors.AsType[unreadableViewsError](err); ok {
		return true
	}
	if !errors.As(err, &state) {
		return false
	}
	code := state.SQLState()
	// Running out of memory or of disk space may be due to the query of a view
	return !slices.ContainsFunc([]string{"08", "40", "53300", "55P03", "57P"}, func(class string) bool {
		return strings.HasPrefix(code, class)
	})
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
