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
		compare  func(QualifiedName, string) (bool, error)
		expected []string
	}{
		"different": {func(QualifiedName, string) (bool, error) { return false, nil }, recreated},
		"same":      {func(QualifiedName, string) (bool, error) { return true, nil }, []string{}},
		"invalid":   {func(QualifiedName, string) (bool, error) { return false, database.ErrInvalidQuery }, recreated},
		"failed":    {func(QualifiedName, string) (bool, error) { return false, errors.New("read-only") }, []string{}},
		"offline":   {nil, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			config := database.GeneratorConfig{EnableDrop: true}
			if tc.compare != nil {
				config.PostgresIsSameMaterializedView = func(view QualifiedName, query string) (bool, error) {
					assert.Equal(t, "public.mv", view.RawString())
					assert.Equal(t, "SELECT id FROM t WHERE a > 1", query)
					return tc.compare(view, query)
				}
			}
			ddls, err := GenerateIdempotentDDLs(GeneratorModePostgres, database.NewParser(parser.ParserModePostgres), desired, current, config, "public")
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.expected, ddls)
		})
	}
}
