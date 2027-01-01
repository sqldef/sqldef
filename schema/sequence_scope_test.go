package schema

import (
	"testing"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSequenceTargetSchemaFoldsOnlyUnquotedNames(t *testing.T) {
	const current = `
		CREATE SEQUENCE APP.s CACHE 1;
		CREATE TABLE app.t (id bigint);
	`
	const desired = `
		CREATE SEQUENCE APP.s CACHE 7;
		CREATE TABLE app.t (id bigint);
		ALTER SEQUENCE APP.s OWNED BY APP.t.id;
		CREATE SEQUENCE "APP".s;
		ALTER SEQUENCE "APP".s OWNED BY NONE;
	`
	for _, legacy := range []bool{false, true} {
		cfg := database.GeneratorConfig{TargetSchema: []string{"app"}, LegacyIgnoreQuotes: legacy}
		ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), desired, current, cfg, "public")
		require.NoError(t, err)
		want := []string{"ALTER SEQUENCE app.s CACHE 7", "ALTER SEQUENCE app.s OWNED BY app.t.id"}
		if legacy {
			want = []string{`ALTER SEQUENCE "app"."s" CACHE 7`, `ALTER SEQUENCE "app"."s" OWNED BY "app"."t"."id"`}
		}
		assert.Equal(t, want, ddls, "legacy_ignore_quotes=%t", legacy)
	}
}

func TestSequenceBindingsDistinguishQuotedNames(t *testing.T) {
	const current = `
        CREATE TABLE t (id bigint, k bigint);
        CREATE SEQUENCE "S";
        CREATE SEQUENCE s;
        ALTER SEQUENCE "S" OWNED BY t.id;
    `
	parse := database.NewParser(parser.ParserModePostgres)
	cfg := database.GeneratorConfig{LegacyIgnoreQuotes: true, EnableDrop: true}
	desired := `
        CREATE TABLE t (id bigint, k bigint);
        CREATE SEQUENCE s;
        ALTER SEQUENCE s OWNED BY t.id;
    `
	ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, parse, desired, current, cfg, "public")
	require.NoError(t, err)
	assert.Equal(t, []string{`ALTER SEQUENCE "public"."s" OWNED BY "public"."t"."id"`}, ddls)

	cfg.ManageSequences = &[]database.ManageObjectRule{{Target: "s"}}
	desired = `
        CREATE TABLE t (k bigint);
        CREATE SEQUENCE s;
        ALTER SEQUENCE s OWNED BY t.k;
    `
	_, err = GenerateIdempotentDDLs(GeneratorModePostgres, parse, desired, current, cfg, "public")
	require.ErrorContains(t, err, "would drop unmanaged sequence public.S")
}

func TestSequenceBindingIdentifiers(t *testing.T) {
	const table = `CREATE TABLE t (id bigint, "ID" bigint); CREATE SEQUENCE s;`
	const serial = "CREATE TABLE t (id serial NOT NULL, k integer);"
	parse := database.NewParser(parser.ParserModePostgres)
	cfg := database.GeneratorConfig{LegacyIgnoreQuotes: true, TargetTables: []string{`public\.t`}}
	for _, tc := range []struct {
		name, current, desired string
		want                   []string
	}{
		{"FoldTable", table, table + "ALTER SEQUENCE s OWNED BY T.id;",
			[]string{`ALTER SEQUENCE "public"."s" OWNED BY "public"."t"."id"`}},
		{"ExcludedTable", table, table + `ALTER SEQUENCE s OWNED BY "T".id;`, []string{}},
		{"QuotedColumn", table + "ALTER SEQUENCE s OWNED BY t.id;", table + `ALTER SEQUENCE s OWNED BY t."ID";`,
			[]string{`ALTER SEQUENCE "public"."s" OWNED BY "public"."t"."ID"`}},
		{"DistinctFromSerial", serial, serial + `CREATE SEQUENCE "T_ID_SEQ"; ALTER SEQUENCE "T_ID_SEQ" OWNED BY t.k;`,
			[]string{`CREATE SEQUENCE "T_ID_SEQ"`, `ALTER SEQUENCE "public"."T_ID_SEQ" OWNED BY "public"."t"."k"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := GenerateIdempotentDDLs(GeneratorModePostgres, parse, tc.desired, tc.current, cfg, "public")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSequenceDefaultSchemaCase(t *testing.T) {
	const current = `CREATE SEQUENCE "APP".s CACHE 1; CREATE SEQUENCE app.s CACHE 1;`
	parse := database.NewParser(parser.ParserModePostgres)
	for _, tc := range []struct{ scope, ref, sql string }{
		{"APP", "s", `ALTER SEQUENCE "APP"."s" CACHE 7`},
		{"app", "s", ""},
		{"app", "app.s", `ALTER SEQUENCE "app"."s" CACHE 7`},
	} {
		cfg := database.GeneratorConfig{LegacyIgnoreQuotes: true, TargetSchema: []string{tc.scope}}
		got, err := GenerateIdempotentDDLs(GeneratorModePostgres, parse, "CREATE SEQUENCE "+tc.ref+" CACHE 7;", current, cfg, "APP")
		require.NoError(t, err)
		if tc.sql == "" {
			assert.Empty(t, got)
		} else {
			assert.Equal(t, []string{tc.sql}, got)
		}
	}
}

func TestFilterSequenceOwnedByKeepsOnlyExportedOwners(t *testing.T) {
	const sql = `
		CREATE SEQUENCE a;
		CREATE SEQUENCE b;
		CREATE TABLE tickets (id bigint);
		CREATE TABLE "Tickets" (id bigint);
		ALTER SEQUENCE a OWNED BY "Tickets".id;
		ALTER SEQUENCE b OWNED BY tickets.id;
	`
	ddls, err := ParseDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), sql, "public")
	require.NoError(t, err)
	cfg := database.GeneratorConfig{LegacyIgnoreQuotes: true, TargetTables: []string{`public\.tickets`}}
	ddls = FilterObjects(ddls, cfg, GeneratorModePostgres, "public")
	var got []string
	for _, ddl := range FilterSequenceOwnedBy(ddls, cfg) {
		got = append(got, ddl.Statement())
	}
	assert.Equal(t, []string{
		"CREATE SEQUENCE a",
		"CREATE SEQUENCE b",
		"CREATE TABLE tickets (id bigint)",
		"ALTER SEQUENCE b OWNED BY tickets.id",
	}, got)
}

func TestSequenceOwnerColumnDroppedAfterTableRename(t *testing.T) {
	const current = `
		CREATE SEQUENCE s;
		CREATE TABLE old_t (id bigint, k integer);
		ALTER SEQUENCE s OWNED BY old_t.id;
	`
	const desired = `
		CREATE SEQUENCE s;
		CREATE TABLE new_t /* @renamed from=old_t */ (k integer);
	`
	cfg := database.GeneratorConfig{EnableDrop: true}
	ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), desired, current, cfg, "public")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"ALTER SEQUENCE public.s OWNED BY NONE",
		"ALTER TABLE public.old_t RENAME TO new_t",
		"ALTER TABLE public.new_t DROP COLUMN id",
	}, ddls)
}
