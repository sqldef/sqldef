package sqldef

import "testing"

func TestChangesViewDefinitions(t *testing.T) {
	for beforeApply, expected := range map[string]bool{
		"":                                false,
		"SET lock_timeout = '5s'":         false,
		"SET app.schema_version = '1';":   false,
		"CREATE SCHEMA IF NOT EXISTS app": false,
		"SET SESSION AUTHORIZATION app":   true,
		"SET /* c */ search_path TO app":  true,
		"SET lock_timeout = '5 min'":      false,
		"DO $$ DECLARE s text; BEGIN s := 'app'; PERFORM set_config('search_path', s, false); END $$": true,
		"SET application_name = 'deploy: prod'":                                                       false,
		"DO $$ DECLARE x int; BEGIN x := 1; END $$":                                                   false,
		"SET LOCAL Search_Path TO app":                                                                true,
		"SET SCHEMA 'app'":                                                                            true,
		"SET lock_timeout = 1; SET ROLE app":                                                          true,
		"SET TIME ZONE 'Asia/Tokyo'":                                                                  true,
		"DO $$ BEGIN SET search_path TO app; END $$":                                                  true,
		"SET TimeZone = 'UTC'":                                                                        true,
		"SELECT set_config('search_path', 'app', false)":                                              true,
	} {
		if got := changesViewDefinitions(beforeApply); got != expected {
			t.Errorf("changesViewDefinitions(%q) = %v, want %v", beforeApply, got, expected)
		}
	}
}
