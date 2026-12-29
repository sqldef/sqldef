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
		"UPDATE t SET a = 1; DO $$ BEGIN SET ROLE x; END $$":                          nil,
	} {
		if got := PostgresSettings(sql); !slices.Equal(got, want) {
			t.Errorf("PostgresSettings(%q) = %q, want %q", sql, got, want)
		}
	}
}
