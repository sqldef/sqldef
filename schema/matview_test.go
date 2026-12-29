package schema

import (
	"errors"
	"testing"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaterializedViewComparison(t *testing.T) {
	const table = "CREATE TABLE t (id bigint, a int);\n"
	const current = table + "CREATE MATERIALIZED VIEW public.mv AS SELECT id FROM t;"
	const desired = table + "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE a > 1 WITH NO DATA;"
	recreated := []string{
		"DROP MATERIALIZED VIEW public.mv",
		"CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE a > 1 WITH NO DATA",
	}
	for name, tc := range map[string]struct {
		compare  func() (bool, error)
		expected []string
	}{
		"different": {func() (bool, error) { return false, nil }, recreated},
		"same":      {func() (bool, error) { return true, nil }, []string{}},
		"invalid":   {func() (bool, error) { return false, database.ErrInvalidQuery }, recreated},
		"failed":    {func() (bool, error) { return false, errors.New("read-only") }, []string{}},
		"offline":   {nil, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			config := database.GeneratorConfig{EnableDrop: true}
			if tc.compare != nil {
				config.PostgresIsSameMaterializedView = func(view QualifiedName, query string, _ database.SchemaChanges) (bool, error) {
					assert.Equal(t, "public.mv", view.RawString())
					assert.Equal(t, "SELECT id FROM t WHERE a > 1", query)
					return tc.compare()
				}
			}
			ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), desired, current, config, "public")
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.expected, ddls)
		})
	}
}

func TestMaterializedViewHeldByDependents(t *testing.T) {
	const table = "CREATE TABLE t (id bigint, a int);\n"
	const current = table + "CREATE MATERIALIZED VIEW public.mv AS SELECT id FROM t;\nCREATE INDEX i ON public.mv (id);\n"
	config := database.GeneratorConfig{
		EnableDrop: true,
		PostgresIsSameMaterializedView: func(QualifiedName, string, database.SchemaChanges) (bool, error) {
			return false, nil
		},
		PostgresViewDependents: func(QualifiedName) ([]QualifiedName, []string, error) {
			return nil, []string{"function f()"}, nil
		},
	}
	for desired, expected := range map[string][]string{
		"CREATE MATERIALIZED VIEW mv AS SELECT id, a FROM t; CREATE INDEX i ON mv (id); CREATE INDEX j ON mv (a); CREATE INDEX k ON mv (id) WHERE a > 1; CREATE INDEX l ON mv ((id + 1));": {
			"CREATE INDEX l ON public.mv ((id + 1))",
		},
		"CREATE VIEW mv AS SELECT id FROM t;": {},
	} {
		ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), table+desired, current, config, "public")
		require.NoError(t, err)
		assert.Equal(t, expected, ddls, desired)
	}
}

func TestDropsObjects(t *testing.T) {
	for beforeApply, expected := range map[string]bool{
		"": false,
		"SET lock_timeout = '5s'; -- drop nothing": false,
		"SET x = 1; drop view if exists v":         true,
		"DO $$ BEGIN DROP VIEW v; END $$":          true,
	} {
		assert.Equal(t, expected, DropsObjects(beforeApply), beforeApply)
	}
}

func TestChangesViewDefinitions(t *testing.T) {
	for beforeApply, expected := range map[string]bool{
		"":                                false,
		"SET lock_timeout = '5s'":         false,
		"SET app.schema_version = '1';":   false,
		"CREATE SCHEMA IF NOT EXISTS app": false,
		"SET SESSION AUTHORIZATION app":   true,
		"SET /* c */ search_path TO app":  true,
		"SET lock_timeout = '5 min'":      false,
		"DO $$ DECLARE s text; BEGIN s := 'app'; PERFORM set_config('search_path', s, false); END $$": true,
		"SET application_name = 'deploy: prod'":                                                       false,
		"DO $$ DECLARE x int; BEGIN x := 1; END $$":                                                   false,
		"SET LOCAL Search_Path TO app":                                                                true,
		"SET SCHEMA 'app'":                                                                            true,
		"SET lock_timeout = 1; SET ROLE app":                                                          true,
		"SET TIME ZONE 'Asia/Tokyo'":                                                                  true,
		"DO $$ BEGIN SET search_path TO app; END $$":                                                  true,
		"SET TimeZone = 'UTC'":                                                                        true,
		"SELECT set_config('search_path', 'app', false)":                                              true,
	} {
		if got := ChangesViewDefinitions(beforeApply); got != expected {
			t.Errorf("ChangesViewDefinitions(%q) = %v, want %v", beforeApply, got, expected)
		}
	}
}
