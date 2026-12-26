package postgres

import (
	"testing"

	"github.com/sqldef/sqldef/v3/parser"
	"github.com/stretchr/testify/require"
)

func TestPgquerySequenceOwnedBy(t *testing.T) {
	t.Setenv("PSQLDEF_PARSER", "")
	for _, target := range []string{"t.id", "NONE"} {
		sql := "ALTER SEQUENCE s OWNED BY " + target
		_, err := NewParserWithMode(PsqldefParserModePgquery).Parse(sql)
		require.ErrorContains(t, err, "PSQLDEF_PARSER=generic")

		// In auto mode a different statement can send the whole file through pgquery.
		stmts, err := NewParser().parsePgquery(sql)
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		require.IsType(t, &parser.DDL{}, stmts[0].Statement)
		require.Equal(t, parser.SetSequenceOwnedBy, stmts[0].Statement.(*parser.DDL).Action)
	}
}
