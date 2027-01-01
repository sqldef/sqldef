package parser

import "testing"

func TestSequenceIsPostgresOnly(t *testing.T) {
	for _, sql := range []string{
		"CREATE SEQUENCE s",
		"CREATE SEQUENCE IF NOT EXISTS s",
		"ALTER SEQUENCE sequence OWNED BY owner.owner",
		`ALTER SEQUENCE "App"."s.1" OWNED BY "App"."T"."my.id"`,
		"ALTER SEQUENCE s OWNED BY NONE",
	} {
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

func TestAlterSequenceOwnedByRequiresTable(t *testing.T) {
	for _, sql := range []string{
		"ALTER SEQUENCE s OWNED BY id",
		`ALTER SEQUENCE s OWNED BY "NONE"`,
	} {
		if _, err := ParseDDL(sql, ParserModePostgres); err == nil {
			t.Errorf("expected an error for %q", sql)
		}
	}
}
