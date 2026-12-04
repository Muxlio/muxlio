package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestSchemaCompatibilityRejectsNewerDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future ? #.db")
	db, err := sql.Open("sqlite", sqliteDSN(path, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	if err := CheckCompatibility(path); err == nil || !strings.Contains(err.Error(), "version 999") {
		t.Fatalf("compatibility check accepted a newer database: %v", err)
	}
	if store, err := Open(path); err == nil {
		store.Close()
		t.Fatal("opened a newer database")
	}
	var version, tables int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 999 {
		t.Fatalf("schema version changed to %d: %v", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("incompatible database changed: %d objects, %v", tables, err)
	}
}

func TestFailedSchemaMigrationLeavesLegacyVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", sqliteDSN(path, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// An unrelated or corrupt table conflicts with one of the late indexes.
	if _, err := db.Exec("CREATE TABLE dispatch_history (wrong_column TEXT)"); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(path); err == nil {
		store.Close()
		t.Fatal("expected conflicting legacy schema to fail migration")
	}
	var version, tables int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("failed migration advanced schema to %d: %v", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("failed migration persisted changes: %d tables, %v", tables, err)
	}
}
