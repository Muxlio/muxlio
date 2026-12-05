package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/state"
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

func TestSchemaV2PreservesLegacyAttemptArchives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateRun(&state.Run{ID: "legacy"}); err != nil {
		t.Fatal(err)
	}
	const activation = "legacy:work"
	const logical = "legacy:work-attempt-1"
	const archive = "worker-execution-legacy"
	for _, id := range []string{logical, archive} {
		if err := store.RecordExecutionAttempt(state.ExecutionAttempt{ID: id, RunID: "legacy", ActivationID: activation, RetryNumber: 1, State: "failed"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{`ALTER TABLE execution_attempts DROP COLUMN archived_execution`, `PRAGMA user_version=1`} {
		if _, err := store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	attempts, err := store.ListExecutionAttempts("legacy", activation)
	if err != nil || len(attempts) != 2 || attempts[0].ID != archive || attempts[1].ID != logical {
		t.Fatalf("legacy archives lost their identity or order: %+v, %v", attempts, err)
	}
}
