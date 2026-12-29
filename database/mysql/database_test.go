//go:build !windows

package mysql

import (
	"strings"
	"testing"

	"github.com/sqldef/sqldef/v3/database"
	"github.com/sqldef/sqldef/v3/testutil"
	"github.com/stretchr/testify/assert"
)

func TestUnixSocketConnection(t *testing.T) {
	sock := testutil.StartDummyUnixSocket(t, "mysql-socket-test", "mysql.sock")
	defer sock.Close()

	config := database.Config{
		DbName:   "testdb",
		User:     "testuser",
		Password: "testpass",
		Socket:   sock.Path,
	}

	db, err := NewDatabase(config)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	err = db.DB().Ping()
	if err == nil {
		t.Fatal("expected connection to fail with protocol error")
	}

	// "connection refused" means socket path was not used (fell back to TCP).
	// Any other error (e.g., "malformed packet") indicates the socket was used.
	if strings.Contains(err.Error(), "connection refused") {
		t.Errorf("expected socket to be used, got: %v", err)
	}
}

func TestInlineReferences(t *testing.T) {
	for version, expected := range map[string]database.MysqlInlineReferences{
		"5.7.44":                    database.MysqlInlineReferencesIgnored,
		"8.0.46":                    database.MysqlInlineReferencesIgnored,
		"8.0.11-TiDB-v8.5.4":        database.MysqlInlineReferencesIgnored,
		"9.7.4":                     database.MysqlInlineReferencesPrimaryKey,
		"10.4.34-MariaDB":           database.MysqlInlineReferencesIgnored,
		"10.11.6-MariaDB-0+deb12u1": database.MysqlInlineReferencesSameColumn,
		"11.8.2-MariaDB-ubu2404":    database.MysqlInlineReferencesSameColumn,
		"":                          database.MysqlInlineReferencesIgnored,
	} {
		assert.Equal(t, expected, inlineReferences(version), version)
	}
}
