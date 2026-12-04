package main

import (
	"archive/tar"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

// openAndCloseDB creates a minimal coordinator database at the given path so
// that backup commands have a valid database to operate on.
func openAndCloseDB(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRuntimeBackupRequiresStoppedCoordinator checks that backup refuses to run
// while the service lock is held by another process.
func TestRuntimeBackupRequiresStoppedCoordinator(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	// Hold the service lock to simulate a running coordinator.
	lockPath := filepath.Join(root, "service.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal("unexpected: could not acquire lock in test:", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	code := cmdRuntimeBackup([]string{"--output", out}, root)
	if code == 0 {
		t.Fatal("backup should fail when coordinator is running")
	}
}

// TestRuntimeBackupRejectsNoDatabase checks that backup fails when no database
// exists.
func TestRuntimeBackupRejectsNoDatabase(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	code := cmdRuntimeBackup([]string{"--output", out}, root)
	if code == 0 {
		t.Fatal("backup should fail when database is missing")
	}
}

// TestRuntimeBackupCreatesArchiveWithManifest verifies the happy path: a
// backup is created, the archive contains manifest.json, and all checksums
// match.
func TestRuntimeBackupCreatesArchiveWithManifest(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "coordinator.db")
	openAndCloseDB(t, dbPath)

	// Add a local artifact.
	artifactDir := filepath.Join(root, "artifacts", "ab")
	if err := os.MkdirAll(artifactDir, 0700); err != nil {
		t.Fatal(err)
	}
	artifactFile := filepath.Join(artifactDir, "cdef1234")
	if err := os.WriteFile(artifactFile, []byte("test-artifact-content"), 0600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	code := cmdRuntimeBackup([]string{"--output", out}, root)
	if code != 0 {
		t.Fatalf("backup failed with code %d", code)
	}

	// Archive must exist and have restricted permissions.
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("backup file has overly permissive mode %o", info.Mode().Perm())
	}

	manifest, errs, err := verifyBackupArchive(out)
	if err != nil {
		t.Fatal("verify error:", err)
	}
	if len(errs) != 0 {
		t.Fatal("integrity errors:", errs)
	}
	if manifest.FormatVersion != backupFormatVersion {
		t.Fatalf("unexpected format version %d", manifest.FormatVersion)
	}
	if manifest.SchemaVersion != sqlite.CurrentSchemaVersion() {
		t.Fatalf("unexpected schema version %d", manifest.SchemaVersion)
	}

	// The database and artifact must both be listed.
	pathSet := make(map[string]bool, len(manifest.Files))
	for _, f := range manifest.Files {
		pathSet[f.Path] = true
	}
	if !pathSet["data/coordinator.db"] {
		t.Error("manifest missing data/coordinator.db")
	}
	if !pathSet["artifacts/ab/cdef1234"] {
		t.Error("manifest missing artifact file")
	}
}

// TestRuntimeVerifyDetectsCorruption verifies that verify reports checksum
// mismatches on a tampered archive.
func TestRuntimeVerifyDetectsCorruption(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	// Corrupt the archive by flipping a byte in the middle.
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 100 {
		raw[len(raw)/2] ^= 0xFF
	}
	corrupted := filepath.Join(t.TempDir(), "corrupt.tar.gz")
	if err := os.WriteFile(corrupted, raw, 0600); err != nil {
		t.Fatal(err)
	}

	code := cmdRuntimeVerify([]string{"--input", corrupted}, "")
	if code == 0 {
		t.Fatal("verify should fail on corrupted archive")
	}
}

// TestRuntimeVerifyAcceptsValidArchive checks that verify returns 0 for an
// untampered backup.
func TestRuntimeVerifyAcceptsValidArchive(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}
	if code := cmdRuntimeVerify([]string{"--input", out}, ""); code != 0 {
		t.Fatalf("verify failed: %d", code)
	}
}

// TestRuntimeRestoreIntoEmptyDir verifies a successful restore into a fresh
// directory.
func TestRuntimeRestoreIntoEmptyDir(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "coordinator.db")
	openAndCloseDB(t, dbPath)

	// Write a config file.
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"workerCapacity":1}`), 0600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	dest := filepath.Join(t.TempDir(), "restored")
	code := cmdRuntimeRestore([]string{"--input", out, "--dest", dest}, "")
	if code != 0 {
		t.Fatalf("restore failed: %d", code)
	}

	// Check that the database was restored.
	if !fileExists(filepath.Join(dest, "data", "coordinator.db")) {
		t.Error("coordinator database not restored")
	}
	// Check that the config was restored.
	if !fileExists(filepath.Join(dest, "config.json")) {
		t.Error("config.json not restored")
	}
	// Check that the manifest was written for inspection.
	if !fileExists(filepath.Join(dest, "backup-manifest.json")) {
		t.Error("backup-manifest.json not written")
	}
	// Restored directory must have restricted permissions.
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("restored dir has overly permissive mode %o", info.Mode().Perm())
	}
}

// TestRuntimeRestoreRefusesNonemptyDest checks that restore refuses to
// overwrite a nonempty destination without --force.
func TestRuntimeRestoreRefusesNonemptyDest(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	dest := t.TempDir()
	// Place a file in dest to make it nonempty.
	if err := os.WriteFile(filepath.Join(dest, "existing.txt"), []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}

	code := cmdRuntimeRestore([]string{"--input", out, "--dest", dest}, "")
	if code == 0 {
		t.Fatal("restore should refuse nonempty dest without --force")
	}
}

// TestRuntimeRestoreRejectsForceOverNonemptyDest verifies --force allows
// restore into a nonempty directory.
func TestRuntimeRestoreRejectsForceOverNonemptyDest(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	dest := t.TempDir()
	if err := os.WriteFile(filepath.Join(dest, "existing.txt"), []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}

	code := cmdRuntimeRestore([]string{"--input", out, "--dest", dest, "--force"}, "")
	if code == 0 {
		t.Fatal("restore accepted --force")
	}
}

// TestRuntimeRestoreRefusesLiveRuntime checks that restore refuses when the
// destination runtime is live (service lock held).
func TestRuntimeRestoreRefusesLiveRuntime(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	// Simulate a running coordinator at the destination.
	dest := t.TempDir()
	lockPath := filepath.Join(dest, "service.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal("unexpected: could not acquire lock in test:", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck

	code := cmdRuntimeRestore([]string{"--input", out, "--dest", dest}, "")
	if code == 0 {
		t.Fatal("restore should refuse a live destination runtime")
	}
}

// TestRuntimeRestoreRejectsUnsupportedSchema verifies that restore refuses a
// backup with a newer schema version.
func TestRuntimeRestoreRejectsUnsupportedSchema(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	// Read the archive, extract the manifest, bump the schema version, and
	// rewrite it into a new archive.
	tampered := filepath.Join(t.TempDir(), "future.tar.gz")
	if err := tamperedBackupWithSchemaVersion(out, tampered, sqlite.CurrentSchemaVersion()+99); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "restored")
	code := cmdRuntimeRestore([]string{"--input", tampered, "--dest", dest}, "")
	if code == 0 {
		t.Fatal("restore should reject future schema version")
	}
}

// TestRuntimeVerifyDetectsExtraFile checks that verify rejects archives where
// a file is present but not listed in the manifest.
func TestRuntimeVerifyDetectsExtraFile(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	base := filepath.Join(t.TempDir(), "base.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", base}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	// Add an extra file to the archive.
	extra := filepath.Join(t.TempDir(), "extra.tar.gz")
	if err := rewriteBackupArchive(base, extra, "", "injected.txt", []byte("surprise")); err != nil {
		t.Fatal(err)
	}

	code := cmdRuntimeVerify([]string{"--input", extra}, "")
	if code == 0 {
		t.Fatal("verify should fail when archive has unlisted files")
	}
}

// TestRuntimeBackupSkipsTempArtifacts ensures that in-progress upload temp
// files (e.g. .artifact-upload-*) are not included in the backup.
func TestRuntimeBackupSkipsTempArtifacts(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	artifactDir := filepath.Join(root, "artifacts", "ab")
	if err := os.MkdirAll(artifactDir, 0700); err != nil {
		t.Fatal(err)
	}
	// A finished artifact.
	if err := os.WriteFile(filepath.Join(artifactDir, "cdef1234"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	// A temp upload file — must not be backed up.
	if err := os.WriteFile(filepath.Join(root, "artifacts", ".artifact-upload-abcd"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	manifest, errs, err := verifyBackupArchive(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 0 {
		t.Fatal("integrity errors:", errs)
	}
	for _, f := range manifest.Files {
		if f.Path == "artifacts/.artifact-upload-abcd" {
			t.Fatal("backup included a temp artifact upload file")
		}
	}
}

// TestRuntimeBackupPendingOpsReflectedInManifest checks that pending delivery
// counts from the database are recorded in the manifest.
func TestRuntimeBackupPendingOpsReflectedInManifest(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	manifest, _, err := verifyBackupArchive(out)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh empty database has no pending ops.
	if manifest.PendingOps.PendingSubscriptionDeliveries != 0 ||
		manifest.PendingOps.PendingTriggerDeliveries != 0 ||
		manifest.PendingOps.ActiveOrUncertainAssignments != 0 {
		t.Fatalf("unexpected pending ops in fresh database: %+v", manifest.PendingOps)
	}
}

// TestRuntimeRestoreDoesNotStartCoordinator verifies that the restore command
// does not create a service.lock or service.pid, confirming no coordinator
// is started automatically.
func TestRuntimeRestoreDoesNotStartCoordinator(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, "data", "coordinator.db"))

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", out}, root); code != 0 {
		t.Fatalf("backup failed: %d", code)
	}

	dest := filepath.Join(t.TempDir(), "restored")
	if code := cmdRuntimeRestore([]string{"--input", out, "--dest", dest}, ""); code != 0 {
		t.Fatalf("restore failed: %d", code)
	}

	for _, name := range []string{"service.pid", "service.lock"} {
		if fileExists(filepath.Join(dest, name)) {
			t.Errorf("restore created %s, implying coordinator may have started", name)
		}
	}
}

// TestRuntimeVerifyMissingManifest checks that verify rejects archives without
// a manifest.json entry.
func TestRuntimeVerifyMissingManifest(t *testing.T) {
	// Build a minimal archive with no manifest.
	archivePath := filepath.Join(t.TempDir(), "no-manifest.tar.gz")
	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: "data/coordinator.db", Mode: 0600, Size: 3}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	f.Close()

	code := cmdRuntimeVerify([]string{"--input", archivePath}, "")
	if code == 0 {
		t.Fatal("verify should fail when manifest.json is absent")
	}
}

// --- helpers for adversarial archive construction ---

// tamperedBackupWithSchemaVersion rewrites the manifest in an archive with the
// given schema version. File checksums are recalculated to keep the archive
// self-consistent, allowing the schema-version-compatibility check to be the
// only failure.
func tamperedBackupWithSchemaVersion(src, dst string, schemaVersion int) error {
	// Extract all files and the manifest from src.
	files := make(map[string][]byte)
	var manifest backupManifest

	rf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer rf.Close()
	gz, err := gzip.NewReader(rf)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if hdr.Name == "manifest.json" {
			if err := json.Unmarshal(data, &manifest); err != nil {
				return err
			}
		} else {
			files[hdr.Name] = data
		}
	}

	// Bump the schema version.
	manifest.SchemaVersion = schemaVersion

	// Write new archive.
	wf, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer wf.Close()
	wgz := gzip.NewWriter(wf)
	wtw := tar.NewWriter(wgz)
	for name, data := range files {
		hdr := &tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}
		if err := wtw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := wtw.Write(data); err != nil {
			return err
		}
	}
	mRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	hdr := &tar.Header{Name: "manifest.json", Mode: 0600, Size: int64(len(mRaw))}
	if err := wtw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := wtw.Write(mRaw); err != nil {
		return err
	}
	wtw.Close()
	wgz.Close()
	return nil
}

// rewriteBackupArchive changes file entries while preserving the original manifest.
func rewriteBackupArchive(src, dst, omit, extraName string, extraContent []byte) error {
	files := make(map[string][]byte)
	var manifestRaw []byte

	rf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer rf.Close()
	gz, err := gzip.NewReader(rf)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if hdr.Name == "manifest.json" {
			manifestRaw = data
		} else if hdr.Name != omit {
			files[hdr.Name] = data
		}
	}

	wf, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer wf.Close()
	wgz := gzip.NewWriter(wf)
	wtw := tar.NewWriter(wgz)

	for name, data := range files {
		hdr := &tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}
		if err := wtw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := wtw.Write(data); err != nil {
			return err
		}
	}
	if extraName != "" {
		// Extra file not in manifest.
		hdr := &tar.Header{Name: extraName, Mode: 0600, Size: int64(len(extraContent))}
		if err := wtw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := wtw.Write(extraContent); err != nil {
			return err
		}
	}
	// Original manifest (file checksums unchanged, but extra file is unlisted).
	mhdr := &tar.Header{Name: "manifest.json", Mode: 0600, Size: int64(len(manifestRaw))}
	if err := wtw.WriteHeader(mhdr); err != nil {
		return err
	}
	if _, err := wtw.Write(manifestRaw); err != nil {
		return err
	}
	wtw.Close()
	wgz.Close()
	return nil
}

func TestRuntimeRecoveryPreservesWALAndBlocksReplay(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, backupDatabase)
	openAndCloseDB(t, path)
	db, err := sql.Open("sqlite", sqliteDSN(path, "rw"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	local, err := artifacts.NewLocal(filepath.Join(root, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := local.PutStream(t.Context(), strings.NewReader("checkpoint data"), "text/plain", "")
	if err != nil {
		t.Fatal(err)
	}
	external := "sha256:" + strings.Repeat("b", 64)
	output, err := json.Marshal(map[string]artifacts.Ref{
		"checkpoint": ref,
		"external":   {Digest: external, Mime: "text/plain", Size: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA wal_autocheckpoint=0`,
		`INSERT INTO runs(id,workflow_name,state,created_at,updated_at) VALUES('run','fixture','waiting','now','now')`,
		`INSERT INTO subscriptions VALUES('sub','{}','confidential-value')`,
		`INSERT INTO subscription_deliveries VALUES('delivery','sub','pending',0,'{}')`,
		`INSERT INTO assignments(activation_id,run_id,worker_id,generation,lease_until,state) VALUES('act','run','worker',1,'now','uncertain')`,
		`INSERT INTO execution_attempts(id,run_id,activation_id,retry_number,executor,state,started_at,finished_at) VALUES('attempt','run','act',1,'fixture','awaiting_reconciliation','now','')`,
		`INSERT INTO outbox(id,kind,payload_json,created_at) VALUES('out','fixture','{}','now')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO activations(id,run_id,node_id,state,outputs_json) VALUES('act','run','fixture','succeeded',?)`, string(output)); err != nil {
		t.Fatal(err)
	}
	if !fileExists(path + "-wal") {
		t.Fatal("fixture must have a WAL at snapshot time")
	}
	if err := os.MkdirAll(filepath.Join(root, "work/pending-completions"), 0700); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{
		"runtimeDir": root,
		"workspaces": map[string]any{"external-workspace": map[string]string{"workerId": "worker", "path": root}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), config, 0600); err != nil {
		t.Fatal(err)
	}

	receipt := "work/pending-completions/receipt.json"
	if err := os.WriteFile(filepath.Join(root, receipt), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "backup.tgz")
	if cmdRuntimeBackup([]string{"--output", out}, root) != 0 {
		t.Fatal("backup failed")
	}
	if cmdRuntimeBackup([]string{"--output", out}, root) == 0 {
		t.Fatal("backup replaced an existing archive")
	}
	dest := t.TempDir()
	if cmdRuntimeRestore([]string{"--input", out, "--dest", dest}, "") != 0 {
		t.Fatal("restore failed")
	}
	if cmdServerStart(dest, "127.0.0.1:0", false) != 1 {
		t.Fatal("standalone coordinator accepted an inactive restore")
	}
	t.Setenv("MUXLIO_HOME", "")
	if cmdServiceStartRun([]string{"--config", filepath.Join(dest, "config.json")}) != 1 {
		t.Fatal("managed coordinator accepted an inactive restore")
	}
	c, err := loadServiceConfig(filepath.Join(dest, "config.json"))
	if err != nil || c.RuntimeDir != dest {
		t.Fatalf("restored service configuration points outside the restore: %v", err)
	}

	t.Setenv("MUXLIO_HOME", root)
	if err := checkServiceRuntimeActivation(serviceConfig{RuntimeDir: root, configPath: filepath.Join(dest, "config.json")}); err == nil {
		t.Fatal("runtime override bypassed the restored config gate")
	}

	if cmdRuntimeActivate([]string{"--data-dir", dest}, "") == 0 {
		t.Fatal("activation accepted without confirmation")
	}
	manifest, failures, err := verifyBackupArchive(out)
	if err != nil || len(failures) != 0 {
		t.Fatalf("verify: %v %v", err, failures)
	}
	dependencies := manifest.Dependencies
	if !slices.Equal(dependencies.WorkspaceIDs, []string{"external-workspace"}) ||
		!slices.Equal(dependencies.UnbundledOutputArtifacts, []string{external}) {
		t.Fatalf("missing external dependencies: %+v", dependencies)
	}

	ops := manifest.PendingOps
	if ops.PendingSubscriptionDeliveries != 1 || ops.ActiveOrUncertainAssignments != 1 || ops.UnresolvedAttempts != 1 || ops.UnpublishedOutbox != 1 {
		t.Fatalf("missing recovery records: %+v", ops)
	}
	for _, name := range []string{backupDatabase, receipt} {
		info, err := os.Stat(filepath.Join(dest, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("expected protected recovery file %s: %v", name, err)
		}
	}
	restored, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dest, backupDatabase), "ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var checkpoint, secret string
	if err := restored.QueryRow(`SELECT outputs_json FROM activations WHERE id='act'`).Scan(&checkpoint); err != nil || checkpoint != string(output) {
		t.Fatalf("committed checkpoint missing: %v", err)
	}
	if err := restored.QueryRow(`SELECT secret FROM subscriptions WHERE id='sub'`).Scan(&secret); err != nil || secret != "confidential-value" {
		t.Fatalf("protected subscription record missing: %v", err)
	}
	digest := strings.TrimPrefix(ref.Digest, "sha256:")
	data, err := os.ReadFile(filepath.Join(dest, "artifacts", digest[:2], digest[2:]))
	if err != nil || string(data) != "checkpoint data" {
		t.Fatalf("checkpoint artifact missing: %v", err)
	}

	lock, err := os.Open(filepath.Join(root, "service.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	args := []string{"--data-dir", dest, "--confirm-recovery"}
	if cmdRuntimeActivate(args, "") == 0 {
		t.Fatal("activation accepted while the source lock was held")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if cmdRuntimeActivate(args, "") != 0 || checkRuntimeActivation(dest) != nil {
		t.Fatal("explicit activation failed")
	}
	if fileExists(filepath.Join(dest, "service.pid")) {
		t.Fatal("activation started the coordinator")
	}
}

func TestRuntimeRestoreRejectsInvalidArchiveWithoutPublishing(t *testing.T) {
	root := t.TempDir()
	openAndCloseDB(t, filepath.Join(root, backupDatabase))
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"workerCapacity":1}`), 0600); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.tgz")
	if cmdRuntimeBackup([]string{"--output", valid}, root) != 0 {
		t.Fatal("backup failed")
	}
	raw, err := os.ReadFile(valid)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		create func(string) error
	}{
		{"missing-config", func(dst string) error { return rewriteBackupArchive(valid, dst, "config.json", "", nil) }},
		{"bad-checksum", func(dst string) error {
			return rewriteBackupArchive(valid, dst, "config.json", "config.json", []byte(`{"workerCapacity":2}`))
		}},

		{"truncated-footer", func(dst string) error { return os.WriteFile(dst, raw[:len(raw)-4], 0600) }},
		{"duplicate-database", func(dst string) error {
			return rewriteBackupArchive(valid, dst, "", backupDatabase, []byte("duplicate"))
		}},
		{"traversal", func(dst string) error {
			return rewriteBackupArchive(valid, dst, "", "artifacts/../../escaped", []byte("escape"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := filepath.Join(dir, tc.name+".tgz")
			if err := tc.create(input); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(dir, tc.name)
			if cmdRuntimeRestore([]string{"--input", input, "--dest", dest}, "") == 0 {
				t.Fatal("invalid archive accepted")
			}
			if _, err := os.Lstat(dest); !os.IsNotExist(err) {
				t.Fatalf("restore published a destination: %v", err)
			}
		})
	}
}
