package postgres

import (
	"testing"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSameMaterializedView(t *testing.T) {
	db := setupTestDatabase(t)
	defer db.Close()
	_, err := db.DB().Exec("CREATE TABLE t (id int); CREATE MATERIALIZED VIEW mv AS SELECT * FROM t WHERE id IN (1, 2)")
	require.NoError(t, err)
	mv := QualifiedName{Schema: NewIdentWithQuoteDetected("public"), Name: NewIdentWithQuoteDetected("mv")}

	for _, tc := range []struct {
		query string
		same  bool
		err   error
	}{
		{query: "SELECT id FROM t WHERE id = ANY (ARRAY[1, 2])", same: true},
		{query: "SELECT id FROM t WHERE id IN (1, 3)"},
		{query: "SELECT nope FROM t", err: database.ErrInvalidQuery},
		{query: "SELECT id FROM t; COMMIT; DROP TABLE t CASCADE", err: database.ErrInvalidQuery},
	} {
		same, _, err := db.isSameMaterializedView(mv, tc.query, database.SchemaChanges{})
		assert.ErrorIs(t, err, tc.err, tc.query)
		assert.Equal(t, tc.same, same, tc.query)
	}

	var relations int
	require.NoError(t, db.DB().QueryRow("SELECT count(*) FROM pg_class WHERE relname IN ('t', 'mv', 'sqldef_definition')").Scan(&relations))
	assert.Equal(t, 2, relations)
}
