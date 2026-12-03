package postgres

import (
	"strings"
	"testing"
)

// TestSerialSequenceName checks serialSequenceName against the names PostgreSQL itself
// gives a bigserial column. Every want below was read back from pg_class after creating
// the table on PostgreSQL 16.14, not derived from the rule, because the rule is easy to
// get wrong: makeObjectName() shortens the table and the column -- the longer one first,
// one byte at a time -- until "<table>_<column>_seq" fits in NAMEDATALEN-1 bytes, and it
// never shortens the "_seq" label. Truncating the whole string instead, or splitting the
// budget evenly, agrees with PostgreSQL on the short cases and disagrees on the rest.
func TestSerialSequenceName(t *testing.T) {
	// a(n) builds an identifier of exactly n bytes: "a" followed by n-1 "x"es.
	a := func(n int) string { return "a" + strings.Repeat("x", n-1) }
	// b(n) does the same with "b" and "y"es, so the two parts stay distinguishable.
	b := func(n int) string { return "b" + strings.Repeat("y", n-1) }

	tests := []struct {
		name   string
		table  string
		column string
		want   string
	}{
		{
			name:   "far below the limit, nothing is shortened",
			table:  "t",
			column: "id",
			want:   "t_id_seq",
		},
		{
			name:   "exactly at the limit, nothing is shortened",
			table:  a(57),
			column: b(1),
			want:   a(57) + "_" + b(1) + "_seq",
		},
		{
			name:   "one byte over, the longer name loses one",
			table:  a(58),
			column: b(1),
			want:   a(57) + "_" + b(1) + "_seq",
		},
		{
			name:   "both at the maximum identifier length, shortened evenly",
			table:  a(63),
			column: b(63),
			want:   a(29) + "_" + b(29) + "_seq",
		},
		{
			name:   "only the table is long, only the table is shortened",
			table:  a(63),
			column: b(10),
			want:   a(48) + "_" + b(10) + "_seq",
		},
		{
			name:   "only the column is long, only the column is shortened",
			table:  a(10),
			column: b(55),
			want:   a(10) + "_" + b(48) + "_seq",
		},
		{
			name:   "the two names end up one byte apart",
			table:  a(31),
			column: b(31),
			want:   a(29) + "_" + b(29) + "_seq",
		},
		{
			// Names of the shape this change exists for: descriptive ones that fit when the
			// column is created and have to be shortened once a word is added.
			name:   "a descriptive pair that fits",
			table:  "app_customer_favorite_group",
			column: "f_customer_favorite_group_no",
			want:   "app_customer_favorite_group_f_customer_favorite_group_no_seq",
		},
		{
			name:   "the same pair with one more word, now shortened",
			table:  "app_customer_favorite_group_user",
			column: "f_customer_favorite_group_user_no",
			want:   "app_customer_favorite_group_u_f_customer_favorite_group_use_seq",
		},
		{
			name:   "longer still, shortened to the same widths",
			table:  "app_request_customer_favorite_group",
			column: "f_request_customer_favorite_group_no",
			want:   "app_request_customer_favorite_f_request_customer_favorite_g_seq",
		},
		{
			// PostgreSQL counts bytes but will not split a character, so the result here is
			// shorter than the byte budget would allow.
			name:   "multibyte names are cut on a character boundary",
			table:  "請求先マスタテーブル名前が長い場合のテスト",
			column: "請求先番号という名前の列です",
			want:   "請求先マスタテーブ_請求先番号という名_seq",
		},
		{
			name:   "short multibyte names are left alone",
			table:  "短い表",
			column: "短い列",
			want:   "短い表_短い列_seq",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := serialSequenceName(test.table, test.column)
			if got != test.want {
				t.Errorf("serialSequenceName(%q, %q)\n got %q (%d bytes)\nwant %q (%d bytes)",
					test.table, test.column, got, len(got), test.want, len(test.want))
			}
			// PostgreSQL stores an identifier in NAMEDATALEN bytes including the
			// terminator, so anything longer than 63 bytes would be cut by the server and
			// the name psqldef compares against would not be the one it asked for.
			if len(got) > 63 {
				t.Errorf("serialSequenceName(%q, %q) returned %d bytes, over the 63 PostgreSQL keeps",
					test.table, test.column, len(got))
			}
		})
	}
}
