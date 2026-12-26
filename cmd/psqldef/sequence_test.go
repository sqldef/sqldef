package main

import (
	"testing"

	tu "github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
)

func TestPsqldefSerialAcceptsSequenceOfRenamedColumn(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE TABLE users (id serial NOT NULL);
		ALTER TABLE users RENAME COLUMN id TO user_id;
	`)

	tu.WriteFile("schema.sql", "CREATE TABLE users (user_id serial NOT NULL);")
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--enable-drop", "-f", "schema.sql")...))

	tu.WriteFile("schema.sql", "CREATE TABLE users (user_id bigserial NOT NULL);")
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)

	sequence, err := pgQuery(testDatabaseName, "SELECT seqrelid::regclass, seqtypid::regtype FROM pg_sequence")
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "users_id_seq\tbigint\n", sequence)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))
}

func TestPsqldefExportLeavesOutSequenceOfExtension(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE SEQUENCE ext_seq;
		ALTER EXTENSION plpgsql ADD SEQUENCE ext_seq;
	`)
	t.Cleanup(func() {
		mustPgExec(testDatabaseName, "ALTER EXTENSION plpgsql DROP SEQUENCE ext_seq; DROP SEQUENCE ext_seq;")
	})

	assert.NotContains(t, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...), "ext_seq")
}

func TestPsqldefColumnOwningAnotherSequence(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE TABLE a (id bigserial NOT NULL);
		CREATE SEQUENCE a_other_seq OWNED BY a.id;
		CREATE TABLE b (id bigserial NOT NULL);
		CREATE SEQUENCE shared_seq;
		ALTER TABLE b ALTER COLUMN id SET DEFAULT nextval('shared_seq');
	`)

	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Contains(t, export, `"id" bigserial NOT NULL`)
	assert.Contains(t, export, `"id" bigint NOT NULL DEFAULT nextval('shared_seq'::regclass)`)
	assert.Contains(t, export, `CREATE SEQUENCE "public"."a_other_seq"`)
	assert.Contains(t, export, `CREATE SEQUENCE "public"."b_id_seq"`)

	tu.WriteFile("schema.sql", export)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))

	resetTestDatabase()
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Equal(t, export, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...))
}

func TestPsqldefExportSequenceUsedInsideExpression(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE TABLE t (code text);
		CREATE SEQUENCE t_code_seq OWNED BY t.code;
		ALTER TABLE t ALTER COLUMN code SET DEFAULT 'A-' || nextval('t_code_seq');
		CREATE TABLE s (id serial NOT NULL);
	`)

	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Contains(t, export, `CREATE SEQUENCE "public"."t_code_seq"`)
	assert.NotContains(t, export, `CREATE SEQUENCE "public"."s_id_seq"`)

	tu.WriteFile("schema.sql", export)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))

	resetTestDatabase()
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	assert.Equal(t, export, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...))
}

func TestPsqldefPgqueryIgnoresSequences(t *testing.T) {
	resetTestDatabase()
	t.Setenv("PSQLDEF_PARSER", "pgquery")

	mustPgExec(testDatabaseName, `
		CREATE SEQUENCE s;
		COMMENT ON SEQUENCE s IS 'x';
		CREATE TABLE a (id bigint NOT NULL);
		ALTER SEQUENCE s OWNED BY a.id;
	`)

	tu.WriteFile("schema.sql", "CREATE TABLE a (id bigint NOT NULL);")
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))
}

func TestPsqldefUnsupportedSequenceIsNotIgnored(t *testing.T) {
	resetTestDatabase()
	t.Setenv("PSQLDEF_PARSER", "auto")

	for sql, message := range map[string]string{
		"CREATE UNLOGGED SEQUENCE s;":                                  "syntax error",
		"CREATE TABLE t (id bigint); CREATE SEQUENCE s OWNED BY t.id;": "CREATE SEQUENCE ... OWNED BY a column is not supported",
	} {
		tu.WriteFile("schema.sql", sql)
		out, err := tu.Execute("./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
		assert.Error(t, err)
		assert.Contains(t, out, message)
	}
}

func TestPsqldefRebuiltSequenceHasItsOwner(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE TABLE a (id bigserial NOT NULL, n int);
		ALTER TABLE a RENAME id TO no;
		ALTER TABLE a OWNER TO readonly_user;
	`)

	config := "manage: {owner: true, privilege: []}"
	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...)
	assert.Contains(t, export, `ALTER SEQUENCE "public"."a_id_seq" OWNER TO`)
	tu.WriteFile("schema.sql", export)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...))

	resetTestDatabase()
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--config-inline", config)...)
	mustPgExec(testDatabaseName, "SET ROLE readonly_user; INSERT INTO a (n) VALUES (1); RESET ROLE;")
	assert.Equal(t, export, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...))
}

func TestPsqldefRenameIdentityColumnToDefault(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, "CREATE TABLE a (x bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY);")

	tu.WriteFile("schema.sql", "CREATE TABLE a (\n  y bigint NOT NULL DEFAULT 0 -- @renamed from=x\n);\n")
	for range 2 {
		tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...)
	}
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql")...))
}

func TestPsqldefDroppedRenamedSerialKeepsDeclaredSequence(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
		CREATE TABLE a (id bigserial NOT NULL, n int);
		ALTER TABLE a RENAME id TO no;
		SELECT setval('a_id_seq', 50);
	`)

	tu.WriteFile("schema.sql", "CREATE SEQUENCE a_id_seq; CREATE TABLE a (n int);")
	tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "-f", "schema.sql", "--enable-drop")...)
	mustPgExec(testDatabaseName, "DO $$ BEGIN ASSERT nextval('a_id_seq') = 51; END $$;")
}

func TestPsqldefManageSequenceWithTargetSchema(t *testing.T) {
	resetTestDatabase()

	mustPgExec(testDatabaseName, `
		CREATE SCHEMA schema_a;
		CREATE SEQUENCE schema_a.app_order_seq;
		CREATE SEQUENCE schema_a.app_stale_seq;
		CREATE SEQUENCE schema_a.other_seq;
		CREATE SEQUENCE public.app_outside_seq;
	`)

	config := "target_schema: schema_a\nmanage: {sequence: [{target: app_.*}]}"

	// As with manage.function, target_schema decides which schema the rules reach:
	// both app_ sequences in schema_a are managed, other_seq matches no rule, and
	// app_outside_seq lives in public, which target_schema does not name.
	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export", "--config-inline", config)...)
	assert.Contains(t, export, "app_order_seq")
	assert.Contains(t, export, "app_stale_seq")
	assert.NotContains(t, export, "other_seq")
	assert.NotContains(t, export, "app_outside_seq")

	tu.WriteFile("schema.sql", tu.StripHeredoc(`
		CREATE SCHEMA schema_a;
		CREATE SEQUENCE schema_a.app_order_seq;
		`,
	))

	dryRun := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--dry-run", "--file", "schema.sql", "--config-inline", config)...)
	assert.Equal(t, nothingModified, dryRun)
}

func TestPsqldefSequenceOwnershipRoundTrip(t *testing.T) {
	resetTestDatabase()
	mustPgExec(testDatabaseName, `
		CREATE SEQUENCE numbers;
		CREATE TABLE tickets (id bigint DEFAULT nextval('numbers'), audit_no bigint);
		ALTER SEQUENCE numbers OWNED BY tickets.audit_no;
	`)

	export := tu.MustExecute(t, "./psqldef", psqldefArgs(testDatabaseName, "--export")...)
	assert.Contains(t, export, `ALTER SEQUENCE "public"."numbers" OWNED BY "public"."tickets"."audit_no";`)
	tu.WriteFile("schema.sql", export)
	resetTestDatabase()
	args := psqldefArgs(testDatabaseName, "--apply", "-f", "schema.sql")
	tu.MustExecute(t, "./psqldef", args...)
	assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", args...))

	mustPgExec(testDatabaseName, "ALTER TABLE tickets DROP COLUMN id")
	result, err := pgQuery(testDatabaseName, "SELECT to_regclass('numbers') IS NOT NULL")
	assert.NoError(t, err)
	assert.Equal(t, "true\n", result)
	mustPgExec(testDatabaseName, "ALTER TABLE tickets DROP COLUMN audit_no")
	result, err = pgQuery(testDatabaseName, "SELECT to_regclass('numbers') IS NULL")
	assert.NoError(t, err)
	assert.Equal(t, "true\n", result)
}

func TestPsqldefFilteredSequenceOwnership(t *testing.T) {
	resetTestDatabase()
	const ddl = "CREATE SEQUENCE s; CREATE TABLE a (id bigint); CREATE TABLE b (n bigint);"
	mustPgExec(testDatabaseName, ddl+"ALTER SEQUENCE s OWNED BY a.id;")

	for _, config := range []string{"skip_tables: public.a", "manage: {sequence: [{target: other}]}"} {
		args := psqldefArgs(testDatabaseName, "--config-inline", config)
		export := tu.MustExecute(t, "./psqldef", append(args, "--export")...)
		assert.NotContains(t, export, "OWNED BY")
		tu.WriteFile("schema.sql", ddl+"ALTER SEQUENCE s OWNED BY NONE;")
		assert.Equal(t, nothingModified, tu.MustExecute(t, "./psqldef", append(args, "--check", "-f", "schema.sql")...))
	}
}
