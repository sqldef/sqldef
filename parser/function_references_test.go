package parser

import (
	"reflect"
	"testing"
)

func TestPostgresFunctionReferences(t *testing.T) {
	for sql, want := range map[string][][]string{
		`CREATE FUNCTION public.mood(mood text, IN a s."Mood", s.mood, OUT status integer) RETURNS SETOF v AS $$ x $$`: {
			{"text"}, {"s", "Mood"}, {"integer"},
		},
		`CREATE FUNCTION f(a text DEFAULT 'ok'::public.mood) RETURNS TABLE(id integer, "in" mood) LANGUAGE sql AS $$ x $$`: {
			{"text"}, {"default"}, {"::"}, {"public", "mood"}, {"integer"}, {"mood"},
		},
	} {
		if got := PostgresFunctionReferences(sql); !reflect.DeepEqual(got, want) {
			t.Errorf("PostgresFunctionReferences(%q) = %q, want %q", sql, got, want)
		}
	}
}
