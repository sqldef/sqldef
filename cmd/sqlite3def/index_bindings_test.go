package main

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	tu "github.com/sqldef/sqldef/v3/testutil"
)

func TestSQLite3defIndexStringBecomesColumn(t *testing.T) {
	for _, key := range []string{"qty", `"QTY"`} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			open := func() *sql.DB {
				db, err := connectDatabaseByName(path)
				require.NoError(t, err)
				conn := db.DB()
				conn.SetMaxOpenConns(1)
				_, err = conn.Exec("PRAGMA foreign_keys = ON")
				require.NoError(t, err)
				var enabled int
				require.NoError(t, conn.QueryRow("PRAGMA foreign_keys").Scan(&enabled))
				require.Equal(t, 1, enabled)
				return conn
			}
			db := open()
			_, err := db.Exec(`
				CREATE TABLE t (id INTEGER PRIMARY KEY);
				CREATE INDEX idx ON t ("QTY");
				INSERT INTO t VALUES (1), (2);`)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			desired := `
				CREATE TABLE earlier (id INTEGER PRIMARY KEY);
				CREATE TABLE t (id INTEGER PRIMARY KEY, qty INTEGER DEFAULT 7);
				CREATE INDEX idx ON t (` + key + `);`
			run := func(args ...string) error {
				cmd := exec.Command("./sqlite3def", append([]string{path}, args...)...)
				cmd.Stdin = strings.NewReader(desired)
				_, err := cmd.Output()
				return err
			}
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			var exit *exec.ExitError
			require.ErrorAs(t, run("--apply"), &exit)
			require.Equal(t, 1, exit.ExitCode())
			require.Contains(t, string(exit.Stderr), "--enable-drop")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.NoError(t, run("--apply", "--enable-drop"))
			require.NoError(t, run("--check"))

			// The schema can look correct after reopening even when the old
			// index keys still contain the string "QTY" instead of 7.
			db = open()
			defer db.Close()
			var result string
			require.NoError(t, db.QueryRow("PRAGMA integrity_check").Scan(&result))
			require.Equal(t, "ok", result)
			for _, hint := range []string{"INDEXED BY idx", "NOT INDEXED"} {
				var count int
				require.NoError(t, db.QueryRow("SELECT count(*) FROM t "+hint+" WHERE qty = 7").Scan(&count))
				require.Equal(t, 2, count)
			}
		})
	}
}

func TestSQLite3defIndexColumnBecomesString(t *testing.T) {
	tests, err := tu.ReadTests("tests_index_bindings.yml")
	require.NoError(t, err)
	tc := tests["IndexColumnBecomesStringWithoutDrop"]
	for _, key := range []string{`"old_qty"`, `"OLD_QTY"`} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			require.NoError(t, sqlite3Exec(path, tc.Current+"INSERT INTO t VALUES (7);"))
			desired := strings.Replace(tc.Desired, `"old_qty"`, key, 1)
			for _, flag := range []string{"--apply", "--check"} {
				cmd := exec.Command("./sqlite3def", path, flag, "--enable-drop")
				cmd.Stdin = strings.NewReader(desired)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
				if flag == "--apply" {
					// An index on the constant rejects even a different value.
					require.ErrorContains(t, sqlite3Exec(path, "INSERT INTO t VALUES (8)"), "UNIQUE constraint failed")
				}
			}
		})
	}
}
