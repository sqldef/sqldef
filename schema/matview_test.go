package schema

import (
	"errors"
	"slices"
	"strings"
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
		"invalid":   {func() (bool, error) { return false, database.ErrInvalidQuery }, []string{}},
		"failed":    {func() (bool, error) { return false, errors.New("read-only") }, []string{}},
		"offline":   {nil, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			config := database.GeneratorConfig{EnableDrop: true}
			if tc.compare != nil {
				config.PostgresIsSameMaterializedView = func(view QualifiedName, query string, _ database.SchemaChanges) (bool, database.StoredQuery, error) {
					assert.Equal(t, "public.mv", view.RawString())
					assert.Equal(t, "SELECT id FROM t WHERE a > 1", query)
					same, err := tc.compare()
					return same, database.StoredQuery{Definition: query, Columns: []string{"id"}}, err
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
	const current = table + "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t;\nCREATE VIEW v AS SELECT id FROM mv;\nCREATE VIEW w AS SELECT 'mv'::regclass AS w;\n"
	const desired = table + "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE a > 1;\nCREATE INDEX i ON mv (id);\nCREATE VIEW v AS SELECT id FROM mv;\nCREATE VIEW w AS SELECT 'mv'::regclass AS w;\n"
	view := func(name string) database.ViewDependent {
		return database.ViewDependent{View: QualifiedName{Name: NewIdentWithQuoteDetected(name)}, Description: "view " + name}
	}
	for name, tc := range map[string]struct {
		dependents []database.ViewDependent
		err        error
		isHeld     bool
	}{
		"view created again":    {[]database.ViewDependent{view("v")}, nil, false},
		"view that is not read": {[]database.ViewDependent{view("v"), view("w")}, nil, true},
		"unmanaged view":        {[]database.ViewDependent{view("x")}, nil, true},
		"function":              {[]database.ViewDependent{{Description: "function f()"}}, nil, true},
		"cannot be dropped":     {nil, errors.New("not the owner"), true},
	} {
		t.Run(name, func(t *testing.T) {
			config := database.GeneratorConfig{
				EnableDrop: true,
				PostgresIsSameMaterializedView: func(QualifiedName, string, database.SchemaChanges) (bool, database.StoredQuery, error) {
					return false, database.StoredQuery{Definition: "SELECT 1"}, nil
				},
				PostgresViewDependents: func(view QualifiedName) ([]database.ViewDependent, error) {
					if view.Name.Name != "mv" {
						return nil, nil
					}
					return tc.dependents, tc.err
				},
			}
			ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), desired, current, config, "public")
			require.NoError(t, err)
			assert.Contains(t, ddls, "CREATE INDEX i ON public.mv (id)")
			assert.Equal(t, tc.isHeld, !slices.Contains(ddls, "DROP MATERIALIZED VIEW public.mv"))
		})
	}
}

func TestCreateReadersOfChangedMaterializedView(t *testing.T) {
	const view = "CREATE MATERIALIZED VIEW mv AS SELECT id FROM t WHERE id > 1"
	const f = "CREATE FUNCTION f() RETURNS SETOF mv LANGUAGE sql AS 'SELECT * FROM mv'"
	const g = "CREATE FUNCTION g() RETURNS bigint LANGUAGE sql AS 'SELECT max(id) FROM f()'"
	const h = "CREATE FUNCTION h() RETURNS bigint LANGUAGE sql AS 'SELECT 1'"
	const p = "CREATE POLICY p ON t USING (id = g())"
	const q = "CREATE POLICY p ON t USING (id = h())"
	const v = "CREATE VIEW v AS SELECT g() AS g"
	const refresh = "REFRESH MATERIALIZED VIEW public.mv"
	recreated := []string{"DROP MATERIALIZED VIEW public.mv", view}
	recreatedEmpty := []string{"DROP MATERIALIZED VIEW public.mv", view + " WITH NO DATA"}
	config := database.GeneratorConfig{
		EnableDrop: true,
		PostgresIsSameMaterializedView: func(QualifiedName, string, database.SchemaChanges) (bool, database.StoredQuery, error) {
			return false, database.StoredQuery{Definition: "SELECT 1"}, nil
		},
		PostgresViewDependents: func(QualifiedName) ([]database.ViewDependent, error) {
			return nil, nil
		},
	}
	for name, tc := range map[string]struct {
		current, desired, expected []string
	}{
		"created after":     {nil, []string{f, g, h, p}, slices.Concat([]string{h}, recreatedEmpty, []string{f, g, p, refresh})},
		"dropped before":    {[]string{f, g, h, q}, []string{f, g, h, p}, slices.Concat([]string{"DROP POLICY p ON public.t"}, recreatedEmpty, []string{p, refresh})},
		"no longer reading": {[]string{f, g, h, p}, []string{f, g, h, q}, slices.Concat([]string{"DROP POLICY p ON public.t", q}, recreated)},
		"needed before":     {nil, []string{f, g, v}, slices.Concat([]string{f, g}, recreated, []string{v})},
	} {
		t.Run(name, func(t *testing.T) {
			schema := func(view string, others []string) string {
				return strings.Join(append([]string{"CREATE TABLE t (id bigint)", view}, others...), ";\n")
			}
			ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres),
				schema(view, tc.desired), schema("CREATE MATERIALIZED VIEW mv AS SELECT id FROM t", tc.current), config, "public")
			require.NoError(t, err)
			assert.Equal(t, tc.expected, ddls)
		})
	}
}

func TestOnlySetsLimits(t *testing.T) {
	for beforeApply, expected := range map[string]bool{
		"":                        true,
		"SET lock_timeout = '5s'": true,
		"/* c */ SET LOCAL lock_timeout = 1; set session Statement_Timeout TO '5 min';": true,
		"SET application_name = 'deploy; DROP'":                                         true,
		"SET lock_timeout = 1; SET ROLE app":                                            false,
		"SET search_path TO app":                                                        false,
		"SET default_tablespace = x":                                                    false,
		"SET SESSION AUTHORIZATION app":                                                 false,
		"SET TIME ZONE 'UTC'":                                                           false,
		"SELECT set_config('lock_timeout', '1', false)":                                 false,
		"DELETE FROM t WHERE j #>> '{a}' = '1'; SET lock_timeout = 1":                   false,
		"DROP VIEW v": false,
		"RESET ALL":   false,
	} {
		assert.Equal(t, expected, OnlySetsLimits(beforeApply), beforeApply)
	}
}

func TestUnmanagedPrivileges(t *testing.T) {
	view := &View{name: QualifiedName{Name: Ident{Name: "mv"}}}
	grant := func(privilege Privilege, withGrantOption bool) *GrantPrivilege {
		return &GrantPrivilege{tableName: view.name, grantees: []string{"r"}, privileges: []Privilege{privilege}, withGrantOption: withGrantOption}
	}
	selects := parser.NewPrivilege("SELECT", nil)
	for name, tc := range map[string]struct {
		drops    bool
		desired  *GrantPrivilege
		current  database.ViewGrant
		expected []string
	}{
		"revoked":        {true, grant(selects, false), database.ViewGrant{Privileges: []string{"INSERT", "MAINTAIN"}}, []string{"MAINTAIN"}},
		"granted":        {false, grant(selects, false), database.ViewGrant{Privileges: []string{"INSERT", "SELECT"}}, []string{"INSERT"}},
		"granted column": {false, grant(parser.NewPrivilege("SELECT", []Ident{{Name: "id"}}), false), database.ViewGrant{Privileges: []string{"SELECT"}}, []string{"SELECT"}},
		"grant option":   {false, grant(selects, false), database.ViewGrant{Privileges: []string{"SELECT"}, WithGrantOption: true}, []string{"SELECT"}},
		"all":            {false, grant(parser.NewPrivilege("ALL", nil), true), database.ViewGrant{Privileges: []string{"MAINTAIN", "SELECT"}, WithGrantOption: true}, []string{"MAINTAIN"}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.current.Grantee = "r"
			g := &Generator{mode: GeneratorModePostgres, defaultSchema: "public", desiredPrivileges: []*GrantPrivilege{tc.desired}}
			g.config.ManagePrivileges = &[]database.ManageObjectRule{{Target: "r", Drop: tc.drops}}
			assert.Equal(t, tc.expected, g.unmanagedPrivileges(view, tc.current))
		})
	}
}
