package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	_ "modernc.org/sqlite"
)

// backupManifest is the versioned index written inside every backup archive.
// It records enough information to verify integrity before restore, to report
// external dependencies and unresolved operations for recovery.
type backupManifest struct {
	FormatVersion    int                `json:"formatVersion"`
	CreatedAt        string             `json:"createdAt"`
	RuntimeVersion   string             `json:"runtimeVersion"`
	SchemaVersion    int                `json:"schemaVersion"`
	SourceRuntime    string             `json:"sourceRuntime"`
	Files            []backupFile       `json:"files"`
	Dependencies     backupDependencies `json:"dependencies"`
	ExternalWarnings []string           `json:"externalWarnings"`
	PendingOps       backupPendingOps   `json:"pendingOps"`
}

type backupDependencies struct {
	WorkspaceIDs             []string `json:"configuredWorkspaceIds,omitempty"`
	LegacyWorkspace          bool     `json:"configuredLegacyWorkspace"`
	NativeSessionBindings    int      `json:"nativeSessionBindings"`
	UnbundledOutputArtifacts []string `json:"unbundledOutputArtifacts,omitempty"`
}

// backupFile records a single entry in the backup with its path inside the
// archive and its SHA-256 checksum over the uncompressed content.
type backupFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// backupPendingOps summarises operations that were in-flight at snapshot time.
// A restored runtime must not replay these automatically; the operator must
// review them before activating the runtime.
type backupPendingOps struct {
	PendingSubscriptionDeliveries int `json:"pendingSubscriptionDeliveries"`
	PendingTriggerDeliveries      int `json:"pendingTriggerDeliveries"`
	UnresolvedAttempts            int `json:"unresolvedAttempts"`
	QueuedScheduleFires           int `json:"queuedScheduleFires"`
	UnpublishedOutbox             int `json:"unpublishedOutbox"`
	ActiveOrUncertainAssignments  int `json:"activeOrUncertainAssignments"`
}

const (
	backupFormatVersion   = 1
	maxBackupManifestSize = 32 << 20
)

// backupWarning is printed to stderr so operators notice it even when stdout is
// redirected. Never echo it to stdout or into log files alongside secrets.
const backupWarning = `WARNING: This backup may contain workflow data, credentials, subscription
secrets, and trigger secrets. Store it in a location accessible only to authorized operators.
Do not log, transmit, or share backup files without appropriate controls.`

func cmdRuntime(args []string, globalDataDir string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime <backup|verify|restore|activate> [flags]")
		return 2
	}
	switch args[0] {
	case "backup":
		return cmdRuntimeBackup(args[1:], globalDataDir)
	case "verify":
		return cmdRuntimeVerify(args[1:], globalDataDir)
	case "activate":
		return cmdRuntimeActivate(args[1:], globalDataDir)
	case "restore":
		return cmdRuntimeRestore(args[1:], globalDataDir)
	default:
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime <backup|verify|restore|activate> [flags]")
		return 2
	}
}

// cmdRuntimeBackup creates a consistent offline snapshot of the runtime.
// It requires the coordinator to be stopped (confirmed by the service lock).
func cmdRuntimeBackup(args []string, globalDataDir string) int {
	fs := flag.NewFlagSet("runtime backup", flag.ContinueOnError)
	dataDir := fs.String("data-dir", globalDataDir, "runtime data directory (default: ~/.muxlio)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime backup --output <path.tar.gz> [--data-dir <dir>] (stop the coordinator and other runtime writers first)")
		fs.PrintDefaults()
	}
	output := fs.String("output", "", "destination archive path (required)")

	if err := fs.Parse(reorderArgs(args)); err != nil {
		return 2
	}
	if *output == "" {
		fmt.Fprintln(os.Stderr, "error: --output is required")
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime backup --output <path.tar.gz> [--data-dir <dir>]")
		return 2
	}

	root := *dataDir
	if root == "" {
		root = defaultRuntime()
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	root, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	absOutput, err := filepath.Abs(*output)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	// Require the coordinator to be stopped: acquire the exclusive lock without
	// blocking. This is the same check used by gc.
	lock, err := os.OpenFile(filepath.Join(root, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error opening service lock:", err)
		return 1
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintln(os.Stderr, "error: stop the coordinator before taking a backup")
		return 1
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck

	dbPath := filepath.Join(root, "data", "coordinator.db")
	if !fileExists(dbPath) {
		fmt.Fprintln(os.Stderr, "error: coordinator database not found; nothing to back up")
		return 1
	}

	// VACUUM INTO creates a standalone SQLite snapshot including committed WAL data.
	stage, err := os.MkdirTemp("", "muxlio-backup-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(stage)
	canonicalStage, err := filepath.EvalSymlinks(stage)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	snapshot := filepath.Join(canonicalStage, "coordinator.db")
	if err := snapshotDatabase(dbPath, snapshot); err != nil {
		fmt.Fprintln(os.Stderr, "error taking SQLite snapshot:", err)
		return 1
	}
	schemaVersion, pendingOps, sessionBindings, err := inspectDatabaseOffline(snapshot)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error inspecting snapshot:", err)
		return 1
	}

	// Collect the files to include.
	entries, err := collectBackupEntries(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error collecting backup entries:", err)
		return 1
	}

	deps, err := inspectWorkspaceDependencies(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	deps.NativeSessionBindings = sessionBindings
	manifest := backupManifest{
		FormatVersion:  backupFormatVersion,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		RuntimeVersion: runtimeVersion(),
		SchemaVersion:  schemaVersion,
		SourceRuntime:  root,
		Dependencies:   deps,
		ExternalWarnings: []string{
			"External shared workspaces are not included in this backup.",
			"Remote artifact objects require the original object store or a separately recovered copy.",
			"An output digest absent from the local snapshot may be remote, expired, or already missing; confirm availability during recovery.",
			"Native provider sessions and agent logins require separate recovery.",
			"External config files, TLS and token files, installed adapters and UI require separate provisioning.",
			"Subscription and trigger endpoints are external; reconcile deliveries before activation.",
		},
		PendingOps: pendingOps,
	}

	// Warn if there are unresolved outbound operations; the operator must
	// review them before activating a restored runtime.

	// Write the archive to a temporary file in the same directory as the
	// intended output, then publish without replacing an existing path.
	dir := filepath.Dir(absOutput)
	if err := os.MkdirAll(dir, 0700); err != nil {
		fmt.Fprintln(os.Stderr, "error creating output directory:", err)
		return 1
	}
	tmp, err := os.CreateTemp(dir, ".muxlio-backup-*.tar.gz.tmp")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error creating temporary file:", err)
		return 1
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	// Use restrictive permissions: backups contain secrets.
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		fmt.Fprintln(os.Stderr, "error setting backup permissions:", err)
		return 1
	}

	if err := writeFullBackupArchive(tmp, root, snapshot, entries, &manifest); err != nil {
		tmp.Close()
		fmt.Fprintln(os.Stderr, "error writing backup:", err)
		return 1
	}

	if err := tmp.Sync(); err != nil {
		tmp.Close()
		fmt.Fprintln(os.Stderr, "error syncing backup:", err)
		return 1
	}
	if err := tmp.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "error closing backup:", err)
		return 1
	}
	if err := os.Link(tmpName, absOutput); err != nil {
		fmt.Fprintln(os.Stderr, "error publishing backup:", err)
		return 1
	}

	// Warn about sensitive contents on stderr only, never on stdout.
	fmt.Fprintln(os.Stderr, backupWarning)

	fmt.Printf("backup written to %s\n", absOutput)
	fmt.Printf("schema version: %d, files: %d\n", schemaVersion, len(manifest.Files))
	printRecoveryCounts(pendingOps)
	return 0
}

// cmdRuntimeVerify checks a backup archive for integrity and compatibility
// without restoring it.
func cmdRuntimeVerify(args []string, _ string) int {
	fs := flag.NewFlagSet("runtime verify", flag.ContinueOnError)
	input := fs.String("input", "", "backup archive to verify (required)")

	if err := fs.Parse(reorderArgs(args)); err != nil {
		return 2
	}
	if *input == "" && fs.NArg() == 1 {
		v := fs.Arg(0)
		input = &v
	}
	if *input == "" {
		fmt.Fprintln(os.Stderr, "error: --input is required")
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime verify --input <path.tar.gz>")
		return 2
	}

	manifest, errs, err := verifyBackupArchive(*input)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintln(os.Stderr, "integrity error:", e)
		}
		return 1
	}

	fmt.Printf("backup OK: format=%d schema=%d runtime=%q created=%s source=%q files=%d\n",
		manifest.FormatVersion, manifest.SchemaVersion, manifest.RuntimeVersion, manifest.CreatedAt,
		manifest.SourceRuntime, len(manifest.Files))

	printRecoveryCounts(manifest.PendingOps)
	printBackupDependencies(manifest)
	return 0
}

// cmdRuntimeRestore extracts a verified backup into a new, separate directory.
// It refuses to overwrite a live runtime or a nonempty destination.
// Starting the restored runtime is an explicit separate step.
func cmdRuntimeRestore(args []string, _ string) int {
	fs := flag.NewFlagSet("runtime restore", flag.ContinueOnError)
	input := fs.String("input", "", "backup archive to restore (required)")
	dest := fs.String("dest", "", "destination directory to restore into (required; must be empty)")

	if err := fs.Parse(reorderArgs(args)); err != nil {
		return 2
	}
	if *input == "" {
		fmt.Fprintln(os.Stderr, "error: --input is required")
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime restore --input <path.tar.gz> --dest <dir>")
		return 2
	}
	if *dest == "" {
		fmt.Fprintln(os.Stderr, "error: --dest is required")
		fmt.Fprintln(os.Stderr, "usage: muxlio runtime restore --input <path.tar.gz> --dest <dir>")
		return 2
	}

	absDest, err := filepath.Abs(*dest)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	entries, err := os.ReadDir(absDest)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "error checking destination:", err)
		return 1
	}
	if len(entries) > 0 {
		fmt.Fprintln(os.Stderr, "error: destination directory is not empty; choose a different directory")
		return 1
	}

	if info, err := os.Lstat(absDest); err == nil && !info.IsDir() {
		fmt.Fprintln(os.Stderr, "error: destination must be a real directory")
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(absDest), 0700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	stage, err := os.MkdirTemp(filepath.Dir(absDest), ".muxlio-restore-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(stage)
	manifest, errs, err := readBackupArchive(*input, stage, true)
	if err != nil || len(errs) != 0 {
		fmt.Fprintln(os.Stderr, "error verifying backup:", err, errs)
		return 1
	}
	if err := bindRestoredConfig(stage, absDest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(stage, recoveryPending), nil, 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Rmdir only removes an empty directory, including on platforms where
	// rename cannot replace one. Never remove an existing file or symlink.
	removeErr := syscall.Rmdir(absDest)
	if removeErr != nil && !os.IsNotExist(removeErr) {
		fmt.Fprintln(os.Stderr, "error reserving restore destination:", removeErr)
		return 1
	}
	// A coordinator creates its lock before opening SQLite, so a concurrent
	// coordinator makes the destination nonempty and prevents publication.
	if err := os.Rename(stage, absDest); err != nil {
		if removeErr == nil {
			_ = os.Mkdir(absDest, 0700)
		}
		fmt.Fprintln(os.Stderr, "error publishing restored runtime:", err)
		return 1
	}

	fmt.Fprintln(os.Stderr, backupWarning)

	fmt.Printf("restored to %s\n", absDest)
	fmt.Printf("schema version: %d, files: %d\n", manifest.SchemaVersion, len(manifest.Files))
	fmt.Println()
	fmt.Println("IMPORTANT: The restored runtime is not started automatically.")
	fmt.Println("Before starting it:")
	fmt.Println("  1. Ensure the original runtime is fenced (stopped and not restarted).")
	fmt.Println("  2. Inspect assignments, execution_attempts, subscription_deliveries, schedule_fires, outbox, and local worker receipts.")
	fmt.Println("  3. Reconcile external effects, including effects that may have occurred after the snapshot.")
	fmt.Println("  4. Review the restored service config, environment overrides, and external dependencies.")
	fmt.Println("  5. Run muxlio runtime activate --data-dir <restored-dir> --confirm-recovery, then start explicitly.")
	printRecoveryCounts(manifest.PendingOps)
	printBackupDependencies(manifest)
	return 0
}

const backupDatabase = "data/coordinator.db"

func collectBackupEntries(root string) ([]string, error) {
	entries := []string{backupDatabase}
	for _, name := range []string{"config.json", "artifacts", "work/pending-completions", "work/session-receipts"} {
		full := filepath.Join(root, name)
		if _, err := os.Lstat(full); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := filepath.WalkDir(full, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || strings.HasPrefix(d.Name(), ".artifact-") || (name == "artifacts" && strings.HasPrefix(d.Name(), ".upload-")) {
				return nil
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("unsupported backup entry: %s", path)
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			entries = append(entries, rel)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func writeFullBackupArchive(dst io.Writer, root, snapshot string, entries []string, manifest *backupManifest) error {
	gz := gzip.NewWriter(dst)
	tw := tar.NewWriter(gz)
	for _, rel := range entries {
		if !allowedBackupPath(filepath.ToSlash(rel)) {
			return fmt.Errorf("invalid backup path %q", rel)
		}
		src := filepath.Join(root, rel)
		if rel == backupDatabase {
			src = snapshot
		}
		bf, err := addFileToArchive(tw, src, rel)
		if err != nil {
			return err
		}
		if err := checkLocalArtifact(bf); err != nil {
			return err
		}
		manifest.Files = append(manifest.Files, bf)
	}

	unbundled, err := unbundledOutputArtifacts(snapshot, manifest.Files)
	if err != nil {
		return err
	}
	manifest.Dependencies.UnbundledOutputArtifacts = unbundled

	// Write manifest as the last entry.
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding manifest: %w", err)
	}
	if len(manifestJSON) > maxBackupManifestSize {
		return fmt.Errorf("backup manifest exceeds size limit")
	}
	hdr := &tar.Header{
		Name:    "manifest.json",
		Mode:    0600,
		Size:    int64(len(manifestJSON)),
		ModTime: time.Now().UTC(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("writing manifest header: %w", err)
	}
	if _, err := tw.Write(manifestJSON); err != nil {
		return fmt.Errorf("writing manifest: %w", err)
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("closing tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("closing gzip: %w", err)
	}
	return nil
}

// addFileToArchive adds a single file to the tar writer and returns its
// checksum entry. The archive path uses forward slashes and is relative to root.
func addFileToArchive(tw *tar.Writer, abs, rel string) (backupFile, error) {
	if resolved, err := filepath.EvalSymlinks(abs); err != nil || resolved != abs {
		return backupFile{}, fmt.Errorf("backup requires a regular file without symbolic links: %s", rel)
	}
	f, err := os.Open(abs)
	if err != nil {
		return backupFile{}, fmt.Errorf("opening %s: %w", rel, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return backupFile{}, fmt.Errorf("stat %s: %w", rel, err)
	}

	hdr := &tar.Header{
		Name:    filepath.ToSlash(rel),
		Mode:    0600,
		Size:    info.Size(),
		ModTime: info.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return backupFile{}, fmt.Errorf("writing header for %s: %w", rel, err)
	}

	h := sha256.New()
	n, err := io.Copy(tw, io.TeeReader(f, h))
	if err != nil {
		return backupFile{}, fmt.Errorf("copying %s: %w", rel, err)
	}

	return backupFile{
		Path:   filepath.ToSlash(rel),
		Size:   n,
		SHA256: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func verifyBackupArchive(archive string) (*backupManifest, []string, error) {
	stage, err := os.MkdirTemp("", "muxlio-verify-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(stage)
	return readBackupArchive(archive, stage, false)
}

func allowedBackupPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.Contains(name, "\\") {
		return false
	}
	return name == backupDatabase || name == "config.json" ||
		strings.HasPrefix(name, "artifacts/") ||
		strings.HasPrefix(name, "work/pending-completions/") ||
		strings.HasPrefix(name, "work/session-receipts/")
}

// Stage and hash the same bytes from one open archive. Only the private
// staging directory is modified until verification succeeds.
func readBackupArchive(archive, stage string, restore bool) (*backupManifest, []string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string]backupFile{}
	var manifestRaw []byte
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if hdr.Typeflag != tar.TypeReg || manifestRaw != nil {
			return nil, nil, fmt.Errorf("invalid archive entry")
		}
		if hdr.Name == "manifest.json" {
			if hdr.Size > maxBackupManifestSize {
				return nil, nil, fmt.Errorf("backup manifest exceeds size limit")
			}
			manifestRaw, err = io.ReadAll(tr)
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		if !allowedBackupPath(hdr.Name) || files[hdr.Name].Path != "" {
			return nil, nil, fmt.Errorf("unexpected or duplicate archive path %q", hdr.Name)
		}
		h := sha256.New()
		if restore || hdr.Name == backupDatabase || hdr.Name == "config.json" {
			dst := filepath.Join(stage, filepath.FromSlash(hdr.Name))
			if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
				return nil, nil, err
			}
			if err := writeExtractedFile(dst, io.TeeReader(tr, h), 0600); err != nil {
				return nil, nil, err
			}
		} else if _, err := io.Copy(h, tr); err != nil {
			return nil, nil, err
		}

		entry := backupFile{Path: hdr.Name, Size: hdr.Size, SHA256: hex.EncodeToString(h.Sum(nil))}
		if err := checkLocalArtifact(entry); err != nil {
			return nil, nil, err
		}
		files[hdr.Name] = entry
	}
	// Reading through the gzip footer verifies its checksum and length.
	if n, err := io.Copy(io.Discard, gz); err != nil || n != 0 {
		return nil, nil, fmt.Errorf("invalid archive trailer: %d extra bytes, error %v", n, err)
	}
	if manifestRaw == nil {
		return nil, nil, fmt.Errorf("backup archive is missing manifest.json")
	}
	var manifest backupManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, nil, err
	}
	if manifest.FormatVersion != backupFormatVersion {
		return nil, nil, fmt.Errorf("unsupported backup format version %d", manifest.FormatVersion)
	}
	if manifest.SchemaVersion < 0 || manifest.SchemaVersion > sqlite.CurrentSchemaVersion() {
		return nil, nil, fmt.Errorf("unsupported backup schema version %d", manifest.SchemaVersion)
	}
	if files[backupDatabase].Size == 0 {
		return nil, nil, fmt.Errorf("backup is missing the coordinator database")
	}
	if !filepath.IsAbs(manifest.SourceRuntime) {
		return nil, nil, fmt.Errorf("invalid source runtime in manifest")
	}
	if _, err := time.Parse(time.RFC3339, manifest.CreatedAt); err != nil {
		return nil, nil, fmt.Errorf("invalid snapshot timestamp")
	}
	var errs []string
	for _, entry := range manifest.Files {
		if got, ok := files[entry.Path]; !ok || got != entry {
			errs = append(errs, fmt.Sprintf("%q: missing, duplicate, or size/checksum mismatch", entry.Path))
		}
		delete(files, entry.Path)
	}
	for name := range files {
		errs = append(errs, fmt.Sprintf("%q: in archive but not in manifest", name))
	}
	if len(errs) != 0 {
		return &manifest, errs, nil
	}
	version, ops, sessionBindings, err := inspectDatabaseOffline(filepath.Join(stage, backupDatabase))
	if err != nil {
		return nil, nil, err
	}
	if version != manifest.SchemaVersion || ops != manifest.PendingOps || sessionBindings != manifest.Dependencies.NativeSessionBindings {
		return nil, nil, fmt.Errorf("SQLite snapshot metadata differs from manifest")
	}
	deps, err := inspectWorkspaceDependencies(stage)
	if err != nil {
		return nil, nil, err
	}
	if deps.LegacyWorkspace != manifest.Dependencies.LegacyWorkspace || !slices.Equal(deps.WorkspaceIDs, manifest.Dependencies.WorkspaceIDs) {
		return nil, nil, fmt.Errorf("workspace configuration differs from manifest")
	}
	unbundled, err := unbundledOutputArtifacts(filepath.Join(stage, backupDatabase), manifest.Files)
	if err != nil {
		return nil, nil, err
	}
	if !slices.Equal(unbundled, manifest.Dependencies.UnbundledOutputArtifacts) {
		return nil, nil, fmt.Errorf("output artifact dependencies differ from manifest")
	}

	if err := os.WriteFile(filepath.Join(stage, "backup-manifest.json"), manifestRaw, 0600); err != nil {
		return nil, nil, err
	}
	return &manifest, nil, nil
}

func writeExtractedFile(dst string, src io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("creating %s: %w", dst, err)
	}
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		os.Remove(dst)
		return fmt.Errorf("writing %s: %w", dst, err)
	}
	return f.Close()
}

// inspectDatabaseOffline opens the database read-only to read its schema
// version and count unresolved outbound operations.
func inspectDatabaseOffline(dbPath string) (schemaVersion int, ops backupPendingOps, sessionBindings int, err error) {
	db, err := sql.Open("sqlite", sqliteDSN(dbPath, "ro"))
	if err != nil {
		return 0, ops, 0, fmt.Errorf("opening database: %w", err)
	}
	defer db.Close()

	if err := db.QueryRow("PRAGMA user_version").Scan(&schemaVersion); err != nil {
		return 0, ops, 0, fmt.Errorf("reading schema version: %w", err)
	}

	var check string
	if schemaVersion < 0 || schemaVersion > sqlite.CurrentSchemaVersion() {
		return 0, ops, 0, fmt.Errorf("unsupported SQLite schema version %d", schemaVersion)
	}
	if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		return 0, ops, 0, fmt.Errorf("checking SQLite integrity: %w", err)
	}
	if check != "ok" {
		return 0, ops, 0, fmt.Errorf("SQLite integrity check failed")
	}
	for _, item := range []struct {
		query string
		count *int
	}{
		{`SELECT COUNT(*) FROM subscription_deliveries WHERE state IN ('pending','requeued')`, &ops.PendingSubscriptionDeliveries},
		{`SELECT COUNT(*) FROM trigger_deliveries WHERE state IN ('pending','requeued')`, &ops.PendingTriggerDeliveries},
		{`SELECT COUNT(*) FROM assignments WHERE state IN ('active','uncertain')`, &ops.ActiveOrUncertainAssignments},
		{`SELECT COUNT(*) FROM execution_attempts WHERE state NOT IN ('succeeded','failed','cancelled','resolved') OR await_reconciliation_reason<>''`, &ops.UnresolvedAttempts},
		{`SELECT COUNT(*) FROM schedule_fires WHERE state='queued'`, &ops.QueuedScheduleFires},
		{`SELECT COUNT(*) FROM outbox WHERE published_at IS NULL`, &ops.UnpublishedOutbox},
	} {
		if err := db.QueryRow(item.query).Scan(item.count); err != nil {
			if schemaVersion == 0 && (strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no such column")) {
				continue
			}
			return 0, ops, 0, fmt.Errorf("counting recovery records: %w", err)
		}
	}

	if _, err := db.Exec("SELECT id FROM runs LIMIT 0"); err != nil {
		return 0, ops, 0, fmt.Errorf("snapshot does not contain a coordinator runs table: %w", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM session_bindings WHERE handle_json IS NOT NULL AND CAST(handle_json AS TEXT) NOT IN ('','null')`).Scan(&sessionBindings); err != nil && !(schemaVersion == 0 && strings.Contains(err.Error(), "no such table")) {
		return 0, ops, 0, err
	}
	return schemaVersion, ops, sessionBindings, nil
}

func snapshotDatabase(source, dest string) error {
	for _, name := range []string{source, source + "-wal", source + "-shm", source + "-journal"} {
		info, err := os.Lstat(name)
		if os.IsNotExist(err) && name != source {
			continue
		}
		resolved, resolveErr := filepath.EvalSymlinks(name)
		if err != nil || resolveErr != nil || resolved != name || !info.Mode().IsRegular() {
			return fmt.Errorf("invalid SQLite file %q", name)
		}
	}
	// Create the SQLite destination privately even when umask is permissive.
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", sqliteDSN(source, "ro"))
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec("VACUUM INTO ?", dest)
	return err
}

func sqliteDSN(filePath, mode string) string {
	u := url.URL{Scheme: "file", Path: filePath, RawQuery: "mode=" + mode + "&_pragma=busy_timeout(5000)"}
	return u.String()
}

// runtimeVersion reads the VERSION file from the installation prefix.
func runtimeVersion() string {
	exe, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	prefix := installationPrefix(exe)
	// Try installation tree first (released builds).
	for _, candidate := range []string{
		filepath.Join(prefix, "share", "muxlio", "VERSION"),
		filepath.Join(prefix, "VERSION"),
	} {
		if raw, err := os.ReadFile(candidate); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		version := info.Main.Version
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return version + " (" + setting.Value + ")"
			}
		}
		if version != "" {
			return version
		}
	}

	return "unknown"
}

func printRecoveryCounts(ops backupPendingOps) {
	fmt.Printf("Recovery records at snapshot: subscriptions=%d triggers=%d assignments=%d attempts=%d queuedSchedules=%d outbox=%d\n",
		ops.PendingSubscriptionDeliveries, ops.PendingTriggerDeliveries, ops.ActiveOrUncertainAssignments, ops.UnresolvedAttempts, ops.QueuedScheduleFires, ops.UnpublishedOutbox)
}

func printBackupDependencies(manifest *backupManifest) {
	deps := manifest.Dependencies
	fmt.Printf("External workspace IDs: %q; legacy workspace configured: %t; native session bindings: %d\n",
		deps.WorkspaceIDs, deps.LegacyWorkspace, deps.NativeSessionBindings)
	if len(deps.UnbundledOutputArtifacts) > 0 {
		fmt.Printf("Output artifacts absent from the local snapshot: %d (digests in manifest)\n", len(deps.UnbundledOutputArtifacts))
	}
	for _, warning := range manifest.ExternalWarnings {
		fmt.Printf("external: %q\n", warning)
	}
}

// An existing content-addressed blob must match its address as well as
// the checksum in the archive index.
func checkLocalArtifact(entry backupFile) error {
	parts := strings.Split(entry.Path, "/")
	if len(parts) != 3 || parts[0] != "artifacts" || len(parts[1]) != 2 || len(parts[2]) != 62 {
		return nil
	}
	digest := parts[1] + parts[2]
	if _, err := hex.DecodeString(digest); err == nil && digest != entry.SHA256 {
		return fmt.Errorf("local artifact %q does not match its content address", entry.Path)
	}
	return nil
}

func inspectWorkspaceDependencies(root string) (backupDependencies, error) {
	var deps backupDependencies
	path := filepath.Join(root, "config.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return deps, nil
	}
	if err != nil {
		return deps, err
	}
	if !info.Mode().IsRegular() {
		return deps, fmt.Errorf("runtime config must be a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return deps, err
	}
	var config *struct {
		Workspace  string                     `json:"workspace"`
		Workspaces map[string]json.RawMessage `json:"workspaces"`
	}
	if err := json.Unmarshal(raw, &config); err != nil || config == nil {
		return deps, fmt.Errorf("runtime config must be a JSON object")
	}
	deps.LegacyWorkspace = config.Workspace != ""
	for id := range config.Workspaces {
		deps.WorkspaceIDs = append(deps.WorkspaceIDs, id)
	}
	sort.Strings(deps.WorkspaceIDs)
	return deps, nil
}

func bindRestoredConfig(stage, dest string) error {
	path := filepath.Join(stage, "config.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(raw, &config); err != nil || config == nil {
		return fmt.Errorf("restored service config must be a JSON object")
	}
	config["runtimeDir"], _ = json.Marshal(dest)
	raw, err = json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0600)
}

// The persisted output shape has no storage location. List references absent
// from the captured artifact tree without guessing why a blob is absent.
func unbundledOutputArtifacts(dbPath string, files []backupFile) ([]string, error) {
	bundled := make(map[string]bool, len(files))
	for _, file := range files {
		bundled[file.Path] = true
	}
	db, err := sql.Open("sqlite", sqliteDSN(dbPath, "ro"))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT DISTINCT j.atom
		FROM activations a, json_tree(CASE WHEN json_valid(a.outputs_json) THEN a.outputs_json END) j
		WHERE j.key='digest' AND j.type='text' AND length(j.atom)=71 AND substr(j.atom,1,7)='sha256:'
		ORDER BY j.atom`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		digest := strings.TrimPrefix(ref, "sha256:")
		if _, err := hex.DecodeString(digest); err == nil && !bundled["artifacts/"+digest[:2]+"/"+digest[2:]] {
			missing = append(missing, ref)
		}
	}
	return missing, rows.Err()
}
