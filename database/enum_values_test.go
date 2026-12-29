package database

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUsedEnumValueAdditions(t *testing.T) {
	const addID, addQuoted = "ALTER TYPE e ADD VALUE 'id'", "ALTER TYPE public.e ADD VALUE 'it''s'"
	for _, tc := range []struct {
		ddls     []string
		expected map[int]bool
	}{
		{[]string{addID, "ALTER TABLE t ADD COLUMN user_id bigint"}, map[int]bool{}},
		{[]string{addID, "COMMENT ON TABLE t IS 'the id'"}, map[int]bool{}},
		{[]string{addID, "CREATE FUNCTION f() RETURNS e LANGUAGE sql AS $$ SELECT 'id'::e $$"}, map[int]bool{0: true}},
		{[]string{addID, "-- Skipped: SELECT 'id'"}, map[int]bool{}},
		{[]string{addID, addQuoted, "SELECT 1", "SELECT 'id'::e"}, map[int]bool{1: true}},
		{[]string{addQuoted, "SELECT '{a,it''s}'::e[]"}, map[int]bool{0: true}},
	} {
		assert.Equal(t, tc.expected, usedEnumValueAdditions(tc.ddls), tc.ddls)
	}
}
