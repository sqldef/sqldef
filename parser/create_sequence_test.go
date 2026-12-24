package parser

import "testing"

func TestCreateSequenceIsPostgresOnly(t *testing.T) {
	for _, sql := range []string{"CREATE SEQUENCE s", "CREATE SEQUENCE IF NOT EXISTS s"} {
		if _, err := ParseDDL(sql, ParserModePostgres); err != nil {
			t.Errorf("postgres: %v", err)
		}
		for _, mode := range []ParserMode{ParserModeMysql, ParserModeMssql, ParserModeSQLite3} {
			if _, err := ParseDDL(sql, mode); err == nil {
				t.Errorf("mode %v: expected an error for %q", mode, sql)
			}
		}
	}
}
