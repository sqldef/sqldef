package parser

import "testing"

// The grammar is shared by every dialect, and only PostgreSQL has a per-column statistics target.
func TestSetColumnStatisticsIsPostgresOnly(t *testing.T) {
	sql := "ALTER TABLE users ALTER COLUMN name SET STATISTICS 1000"

	if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
		t.Errorf("postgres: %v", err)
	}

	for name, mode := range map[string]ParserMode{
		"mysql":   ParserModeMysql,
		"mssql":   ParserModeMssql,
		"sqlite3": ParserModeSQLite3,
	} {
		if _, err := ParseDDL(sql, mode); err == nil {
			t.Errorf("%s: expected an error, got none", name)
		}
	}
}
