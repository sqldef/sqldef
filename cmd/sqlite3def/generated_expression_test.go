package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSQLite3defGeneratedExpression(t *testing.T) {
	const current = `CREATE TABLE items (
  id INTEGER PRIMARY KEY,
  qty INTEGER,
  total INTEGER GENERATED ALWAYS AS (qty * 2) STORED
);
CREATE INDEX items_total_idx ON items(total);`
	desired := "CREATE TABLE extra (id INTEGER);\n" + strings.Replace(current, "qty * 2", "qty * 3", 1)

	for _, mode := range []string{"--check", "--dry-run", "--apply"} {
		t.Run(mode, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "items.db")
			require.NoError(t, sqlite3Exec(db, current))
			// Both expressions give zero for the only existing row.
			require.NoError(t, sqlite3Exec(db, "INSERT INTO items (id, qty) VALUES (1, 0)"))

			const schema = "SELECT sql FROM sqlite_schema ORDER BY name"
			before, err := sqlite3Query(db, schema)
			require.NoError(t, err)
			cmd := exec.Command("./sqlite3def", db, mode)
			if mode == "--apply" {
				cmd.Args = append(cmd.Args, "--enable-drop")
			}
			cmd.Stdin = strings.NewReader(desired)
			out, err := cmd.Output()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, 1, exit.ExitCode())
			require.Empty(t, out)
			require.Equal(t, `cannot change the generated column expression for "items"."total" in place. Rebuild the SQLite table manually`, strings.TrimSpace(string(exit.Stderr)))

			after, err := sqlite3Query(db, schema)
			require.NoError(t, err)
			require.Equal(t, before, after)
			initial, err := sqlite3Query(db, "SELECT id, qty, total FROM items")
			require.NoError(t, err)
			require.Equal(t, "1\t0\t0\n", initial)
			require.NoError(t, sqlite3Exec(db, "INSERT INTO items (id, qty) VALUES (2, 5)"))
			require.NoError(t, sqlite3Exec(db, "UPDATE items SET qty = 7 WHERE id = 1"))
			rows, err := sqlite3Query(db, "SELECT id, total FROM items INDEXED BY items_total_idx ORDER BY id")
			require.NoError(t, err)
			require.Equal(t, "1\t14\n2\t10\n", rows)
		})
	}
}

func TestSQLite3defGeneratedExpressionRename(t *testing.T) {
	const original = `CREATE TABLE items (
  id INTEGER PRIMARY KEY,
  qty INTEGER,
  total INTEGER AS (qty * 2) STORED
);
CREATE INDEX items_total_idx ON items(total);`
	const renamed = `CREATE TABLE items (
  id INTEGER PRIMARY KEY,
  qty INTEGER,
  subtotal INTEGER AS (qty * 2) STORED -- @renamed from=total
);
CREATE INDEX items_total_idx ON items(subtotal);`
	changed := "CREATE TABLE extra (id INTEGER PRIMARY KEY);\n" + strings.Replace(renamed, "qty * 2", "qty * 3", 1)
	db := filepath.Join(t.TempDir(), "items.db")
	require.NoError(t, sqlite3Exec(db, original))
	require.NoError(t, sqlite3Exec(db, "INSERT INTO items (id, qty) VALUES (1, 5), (2, 7)"))

	query := func(sql string) string {
		t.Helper()
		rows, err := sqlite3Query(db, sql)
		require.NoError(t, err)
		return rows
	}
	const schema = "SELECT name, sql FROM sqlite_schema ORDER BY name"
	before := query(schema)
	for _, mode := range []string{"--check", "--dry-run", "--apply"} {
		cmd := exec.Command("./sqlite3def", db, mode, "--enable-drop")
		cmd.Stdin = strings.NewReader(changed)
		out, err := cmd.Output()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode())
		require.Empty(t, out)
		require.Equal(t, `cannot change the generated column expression for "items"."subtotal" in place. Rebuild the SQLite table manually`, strings.TrimSpace(string(exit.Stderr)))
		require.Equal(t, before, query(schema))
		require.Equal(t, "1\t5\t10\n2\t7\t14\n", query("SELECT id, qty, total FROM items ORDER BY id"))
	}

	apply := exec.Command("./sqlite3def", db, "--apply")
	apply.Stdin = strings.NewReader(renamed)
	out, err := apply.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), `RENAME COLUMN "total" TO "subtotal"`)
	require.Equal(t, "10\n14\n", query("SELECT subtotal FROM items INDEXED BY items_total_idx ORDER BY id"))
	check := exec.Command("./sqlite3def", db, "--check")
	check.Stdin = strings.NewReader(renamed)
	out, err = check.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Equal(t, nothingModified, string(out))
}

func TestSQLite3defGeneratedExpressionBindings(t *testing.T) {
	for _, tc := range []struct {
		name, expr, want string
	}{
		{"new column name", `"amount" * 2`, "18\n14\n"},
		{"old name becomes a string", `"qty" * 2`, "0\n0\n"},
		{"strict reference", `[amount] * 2`, "18\n14\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "items.db")
			require.NoError(t, sqlite3Exec(db, "CREATE TABLE items (qty INTEGER); INSERT INTO items VALUES (5)"))
			desired := `CREATE TABLE items (
  label INTEGER AS (` + tc.expr + `) VIRTUAL,
  amount INTEGER -- @renamed from=qty
);
CREATE INDEX items_label ON items(label);`
			run := func(mode string) string {
				t.Helper()
				cmd := exec.Command("./sqlite3def", db, mode)
				cmd.Stdin = strings.NewReader(desired)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return string(out)
			}
			plan := run("--dry-run")
			require.Contains(t, plan, "RENAME COLUMN")
			require.Greater(t, strings.Index(plan, "ADD COLUMN"), strings.Index(plan, "RENAME COLUMN"))
			run("--apply")
			require.NoError(t, sqlite3Exec(db, "INSERT INTO items (amount) VALUES (7); UPDATE items SET amount = 9 WHERE amount = 5"))
			rows, err := sqlite3Query(db, "SELECT label FROM items INDEXED BY items_label ORDER BY rowid")
			require.NoError(t, err)
			require.Equal(t, tc.want, rows)
			require.Equal(t, nothingModified, run("--check"))
			require.Equal(t, nothingModified, run("--apply"))
		})
	}
}
