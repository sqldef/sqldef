package main

import (
	"testing"

	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/require"
)

func TestPsqldefSequenceOwnerDrops(t *testing.T) {
	const (
		both      = "CREATE TABLE old_t (id bigint); CREATE TABLE new_t (id bigint);"
		rename    = "CREATE TABLE new_t /* @renamed from=old_t */ (id bigint);"
		child     = "CREATE TABLE c PARTITION OF p FOR VALUES FROM (0) TO (100);"
		partition = "CREATE TABLE p (k int, id bigint) PARTITION BY RANGE (k);" + child
		dropID    = "CREATE TABLE p (k int) PARTITION BY RANGE (k);" + child
		view      = "CREATE VIEW v AS SELECT 1::int AS id;"
	)
	for _, tc := range []struct{ name, initial, owner, desired string }{
		{"ExistingTarget", both, "old_t", rename},
		{"LegacyQuotedTarget", `CREATE TABLE "T" (k int, id bigint);`, `"T"`, "CREATE TABLE T (k int);"},
		{"ParentColumn", partition, "c", dropID},
		{"View", view, "v", ""},
		{"RecreatedView", view, "v", "CREATE VIEW v AS SELECT 1::int AS other;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, tc.initial+`
                CREATE SEQUENCE s;
                ALTER SEQUENCE s OWNED BY `+tc.owner+`.id;
                SELECT setval('s', 123, true);`)
			query := func(sql string) string {
				t.Helper()
				result, err := pgQuery(testDatabaseName, sql)
				require.NoError(t, err)
				return result
			}
			const state = "SELECT 's'::regclass::oid, last_value, is_called FROM s"
			before := query(state)
			desired := "CREATE SEQUENCE s;" + tc.desired
			args := psqldefArgs(testDatabaseName, "--apply", "--disable-ddl-transaction", "--enable-drop", "-f", "schema.sql")
			// Even a non-transactional apply must fail before the first unrelated DDL.
			tu.WriteFile("schema.sql", "CREATE TABLE earlier (x int);"+desired)
			output, err := tu.Execute("./psqldef", append(args, "--config-inline", "manage: {sequence: [{target: other}]}")...)
			require.Error(t, err)
			require.Contains(t, output, "would drop unmanaged sequence")
			require.Equal(t, "true\n", query("SELECT to_regclass('earlier') IS NULL"))
			require.Equal(t, before, query(state))

			if tc.owner == "c" {
				tu.WriteFile("schema.sql", desired+"ALTER SEQUENCE s OWNED BY c.id;")
				output, err = tu.Execute("./psqldef", args...)
				require.Error(t, err)
				require.Contains(t, output, "c.id")
				require.Equal(t, before, query(state))
			}

			tu.WriteFile("schema.sql", desired)
			output = tu.MustExecute(t, "./psqldef", args...)
			require.Contains(t, output, "OWNED BY NONE")
			require.Equal(t, before, query(state))
			require.Equal(t, "true\n", query(`
                SELECT NOT EXISTS (SELECT FROM pg_depend
                    WHERE classid = 'pg_class'::regclass AND objid = 's'::regclass AND deptype = 'a')`))
			require.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))
		})
	}
}

func TestPsqldefSequenceOwnerRename(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
        CREATE TABLE old_t (id bigint);
        CREATE SEQUENCE s;
        ALTER SEQUENCE s OWNED BY old_t.id;
    `)
	const dependency = `
        SELECT objid, refobjid, refobjsubid FROM pg_depend
        WHERE classid = 'pg_class'::regclass AND objid = 's'::regclass AND deptype = 'a'`
	before, err := pgQuery(testDatabaseName, dependency)
	require.NoError(t, err)
	require.NotEmpty(t, before)
	tu.WriteFile("schema.sql", `
        CREATE SEQUENCE s;
        CREATE TABLE new_t /* @renamed from=old_t */ (id bigint);
    `)
	args := psqldefArgs(testDatabaseName, "--apply", "--enable-drop", "-f", "schema.sql")
	output := tu.MustExecute(t, "./psqldef", args...)
	require.Contains(t, output, "RENAME TO")
	require.NotContains(t, output, "OWNED BY")
	require.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))
	after, err := pgQuery(testDatabaseName, dependency)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestPsqldefSequenceOnExcludedPartition(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
        CREATE SCHEMA app;
        CREATE TABLE app.p (k integer, id bigint) PARTITION BY RANGE (k);
        CREATE TABLE public.c PARTITION OF app.p FOR VALUES FROM (0) TO (100);
        CREATE SEQUENCE public.s;
        ALTER SEQUENCE public.s OWNED BY public.c.id;
        SELECT setval('public.s', 123, true);
    `)
	const config = "target_schema: app\nmanage: {sequence: [{target: other}]}"
	args := psqldefArgs(testDatabaseName, "--config-inline", config, "--enable-drop")
	export := tu.MustExecute(t, "./psqldef", append(args, "--export")...)
	require.NotContains(t, export, "PARTITION OF")
	require.NotContains(t, export, "CREATE SEQUENCE")
	const parent = "CREATE SCHEMA app; CREATE TABLE app.p (k integer, id bigint) PARTITION BY RANGE (k);"
	tu.WriteFile("schema.sql", parent)
	require.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", append(args, "--check", "-f", "schema.sql")...))
	tu.WriteFile("schema.sql", `
        CREATE SCHEMA app;
        CREATE TABLE app.earlier (n int);
        CREATE TABLE app.p (k integer) PARTITION BY RANGE (k);
    `)
	output, err := tu.Execute("./psqldef", append(args, "--apply", "--disable-ddl-transaction", "-f", "schema.sql")...)
	require.Error(t, err)
	require.Contains(t, output, "dropping public.c.id would drop unmanaged sequence public.s")
	result, err := pgQuery(testDatabaseName, "SELECT to_regclass('app.earlier') IS NULL, last_value, is_called FROM public.s")
	require.NoError(t, err)
	require.Equal(t, "true\t123\ttrue\n", result)

	// Pgquery ignores sequence declarations and does not preserve PARTITION OF.
	t.Setenv("PSQLDEF_PARSER", "pgquery")
	tu.WriteFile("schema.sql", `
        CREATE SCHEMA app;
        CREATE TABLE app.p (k integer) PARTITION BY RANGE (k);
        CREATE TABLE public.c PARTITION OF app.p FOR VALUES FROM (0) TO (100);
        CREATE SEQUENCE public.s;
    `)
	output, err = tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "--check", "--enable-drop", "-f", "schema.sql")...)
	require.Error(t, err)
	require.Contains(t, output, "would drop unmanaged sequence public.s")
}

func TestPsqldefSequenceRuleFoldsUnquotedName(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
        CREATE TABLE public.t (id bigint);
        CREATE SEQUENCE public.s;
        CREATE SEQUENCE public."S";
    `)
	tu.WriteFile("schema.sql", `
        CREATE TABLE public.t (id bigint);
        CREATE SEQUENCE public.s;
        ALTER SEQUENCE public.S OWNED BY public.t.id;
        CREATE SEQUENCE public."S";
        ALTER SEQUENCE public."S" OWNED BY public.t.id;
    `)
	args := psqldefArgs(testDatabaseName, "--config-inline", "manage: {sequence: [{target: s}]}", "-f", "schema.sql")
	tu.MustExecute(t, "./psqldef", append(args, "--apply")...)
	result, err := pgQuery(testDatabaseName, `
        SELECT objid = 'public.s'::regclass FROM pg_depend
        WHERE classid = 'pg_class'::regclass AND refclassid = 'pg_class'::regclass
          AND refobjid = 'public.t'::regclass AND refobjsubid = 1 AND deptype = 'a'`)
	require.NoError(t, err)
	require.Equal(t, "true\n", result)
	require.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", append(args, "--check")...))
}

func TestPsqldefInheritedSequenceColumn(t *testing.T) {
	const parent = "CREATE SCHEMA app; CREATE TABLE app.p (k int, id bigint)"
	const desired = "CREATE SCHEMA app; CREATE TABLE app.p (k int)"
	const partition = " PARTITION BY RANGE (k); CREATE TABLE public.c PARTITION OF app.p FOR VALUES FROM (0) TO (100);"
	const sequence = `
        CREATE SEQUENCE public.c_id_seq;
        ALTER SEQUENCE public.c_id_seq OWNED BY public.c.id;
    `
	for _, tc := range []struct{ name, initial, want, scope string }{
		{"PartitionDefault", parent + partition + sequence + `
            ALTER TABLE public.c ALTER COLUMN id SET DEFAULT nextval('public.c_id_seq'::regclass);`,
			desired + partition, "target_schema: |\n  app\n  public"},
		{"InheritedOnly", parent + "; CREATE TABLE public.c () INHERITS (app.p);" + sequence,
			desired + ";", "target_schema: app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetTestDatabase()
			mustPgExec(testDatabaseName, tc.initial)
			tu.WriteFile("schema.sql", tc.want)
			args := psqldefArgs(testDatabaseName, "--check", "--enable-drop", "-f", "schema.sql",
				"--config-inline", tc.scope+"\nmanage: {sequence: [{target: other}]}")
			output, err := tu.Execute("./psqldef", args...)
			require.Error(t, err)
			require.Contains(t, output, "dropping public.c.id would drop unmanaged sequence public.c_id_seq")
		})
	}
}

func TestPsqldefSequenceFilteredOwnerCase(t *testing.T) {
	resetTestDatabase()
	const table = "CREATE TABLE t (id bigint); CREATE SEQUENCE s;"
	mustPgExec(testDatabaseName, table+`
		CREATE TABLE "T" (id bigint);
		ALTER SEQUENCE s OWNED BY "T".id;
	`)
	args := psqldefArgs(testDatabaseName, "--config-inline", "legacy_ignore_quotes: true\ntarget_tables: 'public\\.t'")
	tu.WriteFile("schema.sql", table+"ALTER SEQUENCE s OWNED BY T.id;")
	export := tu.MustExecute(t, "./psqldef", append(args, "--export")...)
	require.NotContains(t, export, "OWNED BY")
	require.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", append(args, "--apply", "-f", "schema.sql")...))
}
