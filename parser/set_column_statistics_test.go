package parser

import "testing"

// The grammar is shared by every dialect, and only PostgreSQL has a per-column statistics target.
func TestSetColumnStatisticsIsPostgresOnly(t *testing.T) {
	sql := "ALTER TABLE users ALTER COLUMN name SET STATISTICS 1000"

	if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
		t.Errorf("postgres: %v", err)
	}

	for _, dialect := range []struct {
		name string
		mode ParserMode
	}{
		{"mysql", ParserModeMysql},
		{"mssql", ParserModeMssql},
		{"sqlite3", ParserModeSQLite3},
	} {
		if _, err := ParseDDL(sql, dialect.mode); err == nil {
			t.Errorf("%s: expected an error, got none", dialect.name)
		}
	}
}

func TestSetColumnStatisticsRejectsWhatPostgresRejects(t *testing.T) {
	for _, sql := range []string{
		`ALTER TABLE users ALTER COLUMN name SET "statistics" 1000`,
		"ALTER TABLE users ALTER COLUMN name SET foo 1000",
		"ALTER TABLE users ALTER COLUMN name SET STATISTICS -2",
		"ALTER TABLE users ALTER COLUMN name SET STATISTICS 2147483648",
	} {
		if _, err := ParseDDL(sql, ParserModePostgres); err == nil {
			t.Errorf("%s: expected an error, got none", sql)
		}
	}
}
