package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	tu "github.com/sqldef/sqldef/v3/testutil"
)

func TestSQLite3defForeignKeyActionStopsPlan(t *testing.T) {
	current := tu.StripHeredoc(`
		CREATE TABLE parent (id INTEGER PRIMARY KEY);
		CREATE TABLE child (
		  id INTEGER PRIMARY KEY,
		  pid INTEGER,
		  CONSTRAINT fk FOREIGN KEY (pid) REFERENCES parent(id) ON DELETE CASCADE
		);`)
	desired := strings.Replace(current, "CASCADE", "SET NULL", 1)
	t.Run("SameColumn", func(t *testing.T) {
		checkForeignKeyActionStopsPlan(t, current, desired, "1, 7", "SELECT pid FROM child WHERE id = 1", `"fk"`)
	})
	t.Run("RenamedColumn", func(t *testing.T) {
		renamed := strings.Replace(desired, "pid INTEGER,", "pid2 INTEGER, -- @renamed from=pid", 1)
		renamed = strings.Replace(renamed, "FOREIGN KEY (pid)", "FOREIGN KEY (pid2)", 1)
		checkForeignKeyActionStopsPlan(t, current, renamed, "1, 7", "SELECT pid FROM child WHERE id = 1", `"fk"`)
	})
	t.Run("UnicodeSwap", func(t *testing.T) {
		tests, err := tu.ReadTests("tests_fk_actions.yml")
		require.NoError(t, err)
		tc := tests["ForeignKeyActionUnicodeSwap"]
		checkForeignKeyActionStopsPlan(t, tc.Current, tc.Desired, "7, NULL", `SELECT "Ä" FROM child WHERE "ä" IS NULL`, `("Ä")`)
	})
}

func checkForeignKeyActionStopsPlan(t *testing.T, current, desired, values, query, key string) {
	dir := t.TempDir()
	path := filepath.Join(dir, "current.db")
	file := filepath.Join(dir, "desired.sql")
	tu.WriteFile(file, "CREATE TABLE earlier (id INTEGER PRIMARY KEY);\n"+desired)

	db, err := connectDatabaseByName(path)
	require.NoError(t, err)
	defer db.Close()
	conn, err := db.DB().Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	run := func(sql string) {
		t.Helper()
		_, err := conn.ExecContext(t.Context(), sql)
		require.NoError(t, err)
	}
	check := func(sql string, want int) {
		t.Helper()
		var got int
		require.NoError(t, conn.QueryRowContext(t.Context(), sql).Scan(&got))
		require.Equal(t, want, got)
	}
	run("PRAGMA foreign_keys = ON")
	check("PRAGMA foreign_keys", 1)
	run(current)
	run("INSERT INTO parent VALUES (7); INSERT INTO child VALUES (" + values + ");")

	for _, flag := range []string{"--check", "--dry-run", "--apply"} {
		cmd := exec.Command("./sqlite3def", path, flag, "--enable-drop", "--file", file)
		out, err := cmd.Output()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, flag)
		require.Equal(t, 1, exit.ExitCode(), flag)
		require.Empty(t, out, flag)
		require.Equal(t, "sqlite3def cannot automatically change foreign key "+key+" on table \"child\" (ON DELETE CASCADE -> SET NULL). Rebuild the table manually\n", string(exit.Stderr), flag)
	}

	check("SELECT count(*) FROM sqlite_schema WHERE name = 'earlier'", 0)
	check(query, 7)
	run("DELETE FROM parent WHERE id = 7")
	check("SELECT count(*) FROM child", 0)
}
