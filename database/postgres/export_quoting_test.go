package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sqldef/sqldef/v3/database"
)

// Primary key columns come straight from the catalog, so a column named a"b
// reaches the export with a raw double quote that must be doubled.
func TestBuildExportTableDDLEscapesPrimaryKeyColumns(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		d := &PostgresDatabase{generatorConfig: database.GeneratorConfig{LegacyIgnoreQuotes: legacy}}
		cols := []column{{Name: `a"b`, dataType: "integer", formattedDataType: "integer"}, {Name: "c", dataType: "integer", formattedDataType: "integer"}}

		ddl := d.buildExportTableDDL(TableDDLComponents{
			TableName:          "public.t",
			DefaultSchema:      "public",
			Columns:            cols,
			PrimaryKeyName:     "t_pkey",
			PrimaryKeyCols:     []string{`a"b`},
			PrimaryKeyIncluded: []string{"c"},
		})
		assert.Contains(t, ddl, `PRIMARY KEY ("a""b") INCLUDE ("c")`)

		ddl = d.buildExportTableDDL(TableDDLComponents{
			TableName:        "public.t",
			DefaultSchema:    "public",
			Columns:          cols,
			PrimaryKeyName:   "t_pkey",
			PrimaryKeyCols:   []string{"c", `a"b`},
			PrimaryKeyPeriod: true,
		})
		assert.Contains(t, ddl, `PRIMARY KEY ("c", "a""b" WITHOUT OVERLAPS)`)
	}
}
