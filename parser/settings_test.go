package parser

import (
	"slices"
	"testing"
)

func TestPostgresSettings(t *testing.T) {
	for sql, want := range map[string][]string{
		"":               nil,
		"SET ROLE owner": {"SET ROLE owner"},
		"set lock_timeout = '5s'; SELECT 'a;SET b'; /* c; */ SET LOCAL ROLE \"a;b\";": {"set lock_timeout = '5s'", "/* c; */ SET LOCAL ROLE \"a;b\""},
		"SELECT f(a := 1); SET ROLE a; RESET ROLE":                                    {"SET ROLE a", "RESET ROLE"},
		"SET ROLE a; SELECT 'b":                                                       {"SET ROLE a"},
		"UPDATE c SET j = j #- '{a}'; SET ROLE a":                                     {"SET ROLE a"},
		"SELECT 1 // 2; SET ROLE a":                                                   {"SET ROLE a"},
		"/* a /* b; */ c; */ SET ROLE a; /*! */":                                      {"/* a /* b; */ c; */ SET ROLE a"},
		"SET ROLE é":                                                                  {"SET ROLE é"},
		"SET ROLE é; SELECT \"b":                                                      {"SET ROLE é"},
		"SELECT $a$ b":                                                                nil,
		"SELECT 1 /* b":                                                               nil,
		"SELECT E'a\\":                                                                nil,
		"UPDATE t SET a = 1; DO $$ BEGIN SET ROLE x; END $$":                          nil,
	} {
		if got, _, _ := PostgresSettings(sql); !slices.Equal(got, want) {
			t.Errorf("PostgresSettings(%q) = %q, want %q", sql, got, want)
		}
	}

	for sql, want := range map[string]bool{
		"":                                     false,
		"SET ROLE a; /* b */; RESET ROLE; ":    false,
		"SET ROLE a; UPDATE t SET a = 1":       true,
		"SELECT f(a := 1); SET lock_timeout=1": true,
	} {
		if _, others, _ := PostgresSettings(sql); others != want {
			t.Errorf("PostgresSettings(%q) reports others: %v, want %v", sql, others, want)
		}
	}

	for sql, want := range map[string]bool{
		"SET ROLE a; UPDATE t SET a = 1":          false,
		"SAVEPOINT a; DO $$ BEGIN COMMIT; END $$": false,
		"UPDATE t SET a = 1; COMMIT; BEGIN":       true,
		"end":                                     true, "Start Transaction": true, "ROLLBACK; SELECT 1": true, "ABORT": true, "/* a */ begin;": true,
	} {
		if _, _, controls := PostgresSettings(sql); controls != want {
			t.Errorf("PostgresSettings(%q) reports transaction control: %v, want %v", sql, controls, want)
		}
	}
}
