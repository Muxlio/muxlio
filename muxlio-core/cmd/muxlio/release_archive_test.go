package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

type syntheticEntry struct {
	rel     string // path relative to archive root; "" = root dir
	content string
	mode    int64
	link    string // non-empty => symlink
	dir     bool
}

func writeSyntheticArchive(t *testing.T, dir, version string, entries []syntheticEntry, tamperFile map[string]string, mutate func(*releaseManifest)) (archivePath, manifestPath string, manifest *releaseManifest) {
	t.Helper()
	root := fmt.Sprintf("muxlio_%s_%s_%s", version, runtime.GOOS, runtime.GOARCH)
	manifest = &releaseManifest{
		SchemaVersion:  "1",
		ProductVersion: version,
		CommitSHA:      strings.Repeat("a", 40),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
	}
	manifest.RuntimeRequirements.Node = ">=20"
	manifest.Components = map[string]json.RawMessage{
		"cli": []byte("[]"), "adapters": []byte("[]"), "compiler": []byte("[]"),
		"ui": []byte("[]"), "skills": []byte("[]"), "templates": []byte("[]"), "license": []byte("[]"),
	}
	for _, e := range entries {
		if e.dir || e.rel == "" {
			continue
		}
		if e.link != "" {
			manifest.Files = append(manifest.Files, releaseManifestFile{Path: e.rel, Type: "symlink", Target: e.link})
			continue
		}
		content := e.content
		sum := sha256.Sum256([]byte(content))
		manifest.Files = append(manifest.Files, releaseManifestFile{
			Path: e.rel, Size: int64(len(content)), Mode: "0644", SHA256: hex.EncodeToString(sum[:]),
		})
	}
	if mutate != nil {
		mutate(manifest)
	}
	archivePath = filepath.Join(dir, root+".tar.gz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	writeEntry := func(name string, e syntheticEntry) {
		hdr := &tar.Header{Name: name, Mode: e.mode}
		if e.dir || e.rel == "" {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0755
		} else if e.link != "" {
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = e.link
			hdr.Mode = 0777
		} else {
			hdr.Typeflag = tar.TypeReg
			content := e.content
			if tamperFile != nil {
				if c, ok := tamperFile[e.rel]; ok {
					content = c
				}
			}
			hdr.Size = int64(len(content))
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: root + "/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.rel == "" {
			continue
		}
		if e.mode == 0 && e.link == "" && !e.dir {
			e.mode = 0644
		}
		writeEntry(root+"/"+e.rel, e)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	manifestPath = filepath.Join(dir, root+".manifest.json")
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, raw, 0644); err != nil {
		t.Fatal(err)
	}
	archiveRaw, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archiveRaw)
	if err := os.WriteFile(archivePath+".sha256", []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), filepath.Base(archivePath))), 0644); err != nil {
		t.Fatal(err)
	}
	return archivePath, manifestPath, manifest
}

func defaultSyntheticEntries() []syntheticEntry {
	return []syntheticEntry{
		{rel: "bin/muxlio", content: "#!/bin/sh\necho 'muxlio 9.9.9 (Plan IR v1.0)'\n", mode: 0755},
		{rel: "share/muxlio/LICENSE", content: "Apache-2.0\n"},
		{rel: "share/muxlio/ui/dist/version", content: "9.9.9\n"},
	}
}

func TestLoadReleaseManifestRejectsPlatformMismatch(t *testing.T) {
	otherOS := "linux"
	if runtime.GOOS == "linux" {
		otherOS = "darwin"
	}
	archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, func(m *releaseManifest) {
		m.OS = otherOS
	})
	if _, err := loadReleaseManifest(manifestPath, archive); err == nil || !strings.Contains(err.Error(), "refusing platform-mismatched") {
		t.Fatalf("platform mismatch accepted: %v", err)
	}
}

func TestLoadReleaseManifestRejectsUnsafeMutableAndBadVersion(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*releaseManifest)
		want   string
	}{
		{"bad version", func(m *releaseManifest) { m.ProductVersion = "not-a-version" }, "invalid productVersion"},
		{"mutable db path", func(m *releaseManifest) {
			m.Files = append(m.Files, releaseManifestFile{Path: "data/coordinator.db", SHA256: strings.Repeat("b", 64), Size: 3})
		}, "must not contain mutable state"},
		{"config path", func(m *releaseManifest) {
			m.Files = append(m.Files, releaseManifestFile{Path: "config.json", SHA256: strings.Repeat("b", 64), Size: 3})
		}, "must not contain mutable state"},
		{"traversal", func(m *releaseManifest) {
			m.Files = append(m.Files, releaseManifestFile{Path: "../evil", SHA256: strings.Repeat("b", 64), Size: 3})
		}, "unsafe path"},
		{"duplicate", func(m *releaseManifest) { m.Files = append(m.Files, m.Files[0]) }, "duplicate"},
		{"symlink escape", func(m *releaseManifest) {
			m.Files = append(m.Files, releaseManifestFile{Path: "bin/escape", Type: "symlink", Target: "../../etc/passwd"})
		}, "escapes the archive root"},
		{"bad commit", func(m *releaseManifest) { m.CommitSHA = "xyz" }, "commitSha"},
		{"unsupported schema", func(m *releaseManifest) { m.SchemaVersion = "99" }, "schemaVersion"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, tc.mutate)
			if _, err := loadReleaseManifest(manifestPath, archive); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("manifest accepted (%v), want %q", err, tc.want)
			}
		})
	}
}

func TestVerifyArchiveChecksumFailClosed(t *testing.T) {
	archive, _, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, nil)
	if err := os.Remove(archive + ".sha256"); err != nil {
		t.Fatal(err)
	}
	if err := verifyArchiveChecksum(archive); err == nil || !strings.Contains(err.Error(), "sidecar is required") {
		t.Fatalf("missing sidecar accepted: %v", err)
	}
	if err := os.WriteFile(archive+".sha256", []byte(strings.Repeat("0", 64)+"  "+filepath.Base(archive)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := verifyArchiveChecksum(archive); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("wrong checksum accepted: %v", err)
	}
}

func TestExtractReleaseArchiveVerifiesInventory(t *testing.T) {
	t.Run("happy path preserves executable bit", func(t *testing.T) {
		archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, nil)
		manifest, err := loadReleaseManifest(manifestPath, archive)
		if err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		if err := extractReleaseArchive(archive, manifest, stage); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(stage, "bin", "muxlio"))
		if err != nil || info.Mode()&0111 == 0 {
			t.Fatalf("executable bit lost: %v %v", info, err)
		}
	})
	t.Run("tampered file content fails checksum", func(t *testing.T) {
		archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), map[string]string{"share/muxlio/LICENSE": "Xpache-2.0\n"}, nil)
		manifest, err := loadReleaseManifest(manifestPath, archive)
		if err != nil {
			t.Fatal(err)
		}
		if err := extractReleaseArchive(archive, manifest, t.TempDir()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("tampered content accepted: %v", err)
		}
	})
	t.Run("incomplete archive fails closed", func(t *testing.T) {
		entries := defaultSyntheticEntries()[:2]
		archive, manifestPath, manifest := writeSyntheticArchive(t, t.TempDir(), "9.9.9", entries, nil, nil)
		// Manifest claims one more file than the archive contains.
		manifest.Files = append(manifest.Files, releaseManifestFile{Path: "share/muxlio/ui/dist/version", SHA256: strings.Repeat("c", 64), Size: 6})
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifestPath, raw, 0644); err != nil {
			t.Fatal(err)
		}
		loaded, err := loadReleaseManifest(manifestPath, archive)
		if err != nil {
			t.Fatal(err)
		}
		if err := extractReleaseArchive(archive, loaded, t.TempDir()); err == nil || !strings.Contains(err.Error(), "missing from the archive") {
			t.Fatalf("incomplete archive accepted: %v", err)
		}
	})
}

func TestExtractReleaseArchiveValidatesTrailer(t *testing.T) {
	archive, _, manifest := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, nil)
	compressed, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		padding []byte
		mutate  func([]byte) []byte
		want    string
	}{
		{name: "one tar block", padding: make([]byte, 512)},
		{name: "two tar blocks", padding: make([]byte, 1024)},
		{name: "maximum GNU tar padding", padding: make([]byte, 19*512)},
		{name: "partial tar block", padding: make([]byte, 511), want: "zero-filled tar blocks"},
		{name: "excessive padding", padding: make([]byte, 20*512), want: "zero-filled tar blocks"},
		{name: "nonzero payload", padding: append(make([]byte, 511), 1), want: "zero-filled tar blocks"},
		{name: "invalid gzip checksum", padding: make([]byte, 512), mutate: func(raw []byte) []byte {
			raw[len(raw)-8] ^= 0xff
			return raw
		}, want: "invalid checksum"},
		{name: "truncated gzip trailer", mutate: func(raw []byte) []byte {
			return raw[:len(raw)-1]
		}, want: "unexpected EOF"},
		{name: "concatenated gzip member", mutate: func(raw []byte) []byte {
			return append(raw, compressed...)
		}, want: "data follows the gzip member"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var archiveBytes bytes.Buffer
			gz := gzip.NewWriter(&archiveBytes)
			if _, err := gz.Write(payload); err != nil {
				t.Fatal(err)
			}
			if _, err := gz.Write(tc.padding); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			data := archiveBytes.Bytes()
			if tc.mutate != nil {
				data = tc.mutate(data)
			}
			path := filepath.Join(t.TempDir(), filepath.Base(archive))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			err := extractReleaseArchive(path, manifest, t.TempDir())
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("extractReleaseArchive() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestInstallReleaseArchiveCorruptLeavesPrefixUntouched(t *testing.T) {
	archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, nil)
	// Corrupt the archive bytes without updating the sidecar.
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xFF
	if err := os.WriteFile(archive, raw, 0644); err != nil {
		t.Fatal(err)
	}
	prefix := t.TempDir()
	config := filepath.Join(prefix, "config.json")
	if err := os.WriteFile(config, []byte(`{"token":"keep-me"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := installReleaseArchive(prefix, archive, manifestPath, ""); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("corrupt archive installed: %v", err)
	}
	if got, err := os.ReadFile(config); err != nil || string(got) != `{"token":"keep-me"}` {
		t.Fatalf("config changed: %q %v", got, err)
	}
	entries, err := os.ReadDir(prefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".muxlio-stage.") || e.Name() == activeRelease {
			t.Fatalf("failed install left activation state behind: %s", e.Name())
		}
	}
}

func TestInstallReleaseArchiveIncompleteCandidateNotActivated(t *testing.T) {
	// Structurally consistent archive (manifest matches tar), but the release
	// tree is incomplete: candidate binaries fail validateRelease.
	archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, nil)
	prefix := filepath.Join(t.TempDir(), "prefix")
	if _, err := installReleaseArchive(prefix, archive, manifestPath, ""); err == nil || !(strings.Contains(err.Error(), "incomplete release") || strings.Contains(err.Error(), "invalid bundled")) {
		t.Fatalf("incomplete candidate activated: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(prefix, activeRelease)); !os.IsNotExist(err) {
		t.Fatalf("active pointer created for incomplete candidate: %v", err)
	}
	entries, err := os.ReadDir(prefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".muxlio-stage.") {
			t.Fatalf("stage leftover after failed validation: %s", e.Name())
		}
	}
}

func TestInstallReleaseArchiveRefusesManagedPrefix(t *testing.T) {
	archive, manifestPath, _ := writeSyntheticArchive(t, t.TempDir(), "9.9.9", defaultSyntheticEntries(), nil, nil)
	keg := filepath.Join(t.TempDir(), "Cellar", "muxlio", "9.9.9")
	if err := os.MkdirAll(keg, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := installReleaseArchive(keg, archive, manifestPath, ""); err == nil || !strings.Contains(err.Error(), "package-manager managed") {
		t.Fatalf("Homebrew-managed prefix accepted: %v", err)
	}
}

func setUserVersion(t *testing.T, dbPath string, version int) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteDSN(dbPath, "rwc"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckMigrationBackupPolicy(t *testing.T) {
	targetSchema := sqlite.CurrentSchemaVersion()
	// Fresh prefix: no database, no backup needed.
	if err := checkMigrationBackup(filepath.Join(t.TempDir(), "data", "coordinator.db"), "", targetSchema); err != nil {
		t.Fatalf("fresh install required a backup: %v", err)
	}
	// Same-schema database: no migration, backup optional.
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "coordinator.db")
	openAndCloseDB(t, dbPath)
	if err := checkMigrationBackup(dbPath, "", targetSchema); err != nil {
		t.Fatalf("same-schema upgrade required a backup: %v", err)
	}
	if err := checkMigrationBackup(dbPath, "", targetSchema+1); err == nil || !strings.Contains(err.Error(), "explicit consistent backup") {
		t.Fatalf("migration to a newer candidate schema without backup accepted: %v", err)
	}
	// Downgrade the on-disk version to simulate a populated legacy database
	// that the candidate will migrate in place.
	setUserVersion(t, dbPath, 1)
	if err := checkMigrationBackup(dbPath, "", targetSchema); err == nil || !strings.Contains(err.Error(), "explicit consistent backup") {
		t.Fatalf("migration without backup accepted: %v", err)
	}
	// A backup of the wrong schema must not satisfy the gate.
	backupV2Root := t.TempDir()
	openAndCloseDB(t, filepath.Join(backupV2Root, "data", "coordinator.db"))
	backupV2 := filepath.Join(t.TempDir(), "backup-v2.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", backupV2}, backupV2Root); code != 0 {
		t.Fatal("backup creation failed")
	}
	if err := checkMigrationBackup(dbPath, backupV2, targetSchema); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("wrong-schema backup accepted: %v", err)
	}
	// A consistent backup at the pre-migration schema satisfies the gate.
	backupV1Root := t.TempDir()
	openAndCloseDB(t, filepath.Join(backupV1Root, "data", "coordinator.db"))
	setUserVersion(t, filepath.Join(backupV1Root, "data", "coordinator.db"), 1)
	backupV1 := filepath.Join(t.TempDir(), "backup-v1.tar.gz")
	if code := cmdRuntimeBackup([]string{"--output", backupV1}, backupV1Root); code != 0 {
		t.Fatal("v1 backup creation failed")
	}
	if err := checkMigrationBackup(dbPath, backupV1, targetSchema); err != nil {
		t.Fatalf("matching backup rejected: %v", err)
	}
	// Newer-than-supported schema fails closed regardless of backup.
	setUserVersion(t, dbPath, 999)
	if err := checkMigrationBackup(dbPath, backupV1, targetSchema); err == nil || !strings.Contains(err.Error(), "999") {
		t.Fatalf("incompatible schema accepted: %v", err)
	}
}

func writeSyntheticRelease(t *testing.T, prefix, name, version string, supportedSchema int, withProbe bool, extra map[string]string) string {
	t.Helper()
	dir := filepath.Join(prefix, releaseRoot, name)
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	probe := "exit 2"
	if withProbe {
		probe = fmt.Sprintf("echo %d; exit 0", supportedSchema)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"version\" ]; then printf 'muxlio " + version + " (Plan IR v1.0)\\n'; exit 0; fi\n" +
		"if [ \"$1\" = \"release-install\" ] && [ \"$2\" = \"schema\" ]; then " + probe + "; fi\n" +
		"exit 2\n"
	if err := os.WriteFile(filepath.Join(binDir, "muxlio"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte(version+"\nupdated="+time.Now().UTC().Format(time.RFC3339)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	shareDir := filepath.Join(dir, "share", "muxlio")
	if err := os.MkdirAll(shareDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shareDir, "LICENSE"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for rel, content := range extra {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func activateSyntheticRelease(t *testing.T, prefix, dir string) {
	t.Helper()
	paths, err := releaseFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareReleaseLinks(prefix, dir, paths); err != nil {
		t.Fatal(err)
	}
	if err := replaceReleaseLink(filepath.Join(prefix, activeRelease), filepath.Join(releaseRoot, filepath.Base(dir))); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackReleaseRefusesNewerSchemaAndSucceedsWhenCompatible(t *testing.T) {
	prefix := t.TempDir()
	oldDir := writeSyntheticRelease(t, prefix, "r-old", "1.0.0", 1, true, nil)
	newDir := writeSyntheticRelease(t, prefix, "r-new", "2.0.0", 2, true, map[string]string{"share/muxlio/newonly.txt": "new\n"})
	activateSyntheticRelease(t, prefix, newDir)
	if out, err := exec.Command(filepath.Join(prefix, "bin", "muxlio"), "version").Output(); err != nil || !strings.Contains(string(out), "2.0.0") {
		t.Fatalf("setup active release wrong: %q %v", out, err)
	}
	dbPath := filepath.Join(prefix, "data", "coordinator.db")
	openAndCloseDB(t, dbPath) // schema 2
	if _, _, err := rollbackRelease(prefix, "1.0.0"); err == nil || !strings.Contains(err.Error(), "newer than release") {
		t.Fatalf("rollback to schema-1 release with schema-2 db accepted: %v", err)
	}
	if active, err := currentRelease(prefix); err != nil || active != newDir {
		t.Fatalf("active release changed after refused rollback: %q %v", active, err)
	}
	setUserVersion(t, dbPath, 1)
	from, to, err := rollbackRelease(prefix, "1.0.0")
	if err != nil || from != "2.0.0" || to != "1.0.0" {
		t.Fatalf("compatible rollback failed: %q -> %q (%v)", from, to, err)
	}
	if active, err := currentRelease(prefix); err != nil || active != oldDir {
		t.Fatalf("active release not flipped: %q %v", active, err)
	}
	if out, err := exec.Command(filepath.Join(prefix, "bin", "muxlio"), "version").Output(); err != nil || !strings.Contains(string(out), "1.0.0") {
		t.Fatalf("live binary after rollback wrong: %q %v", out, err)
	}
	if _, err := os.Lstat(filepath.Join(prefix, "share", "muxlio", "newonly.txt")); !os.IsNotExist(err) {
		t.Fatalf("retired link left behind after rollback: %v", err)
	}
}

func TestRollbackReleaseRefusesUnknownSchemaSupport(t *testing.T) {
	prefix := t.TempDir()
	_ = writeSyntheticRelease(t, prefix, "r-old", "1.0.0", 0, false, nil)
	newDir := writeSyntheticRelease(t, prefix, "r-new", "2.0.0", 2, true, nil)
	activateSyntheticRelease(t, prefix, newDir)
	dbPath := filepath.Join(prefix, "data", "coordinator.db")
	openAndCloseDB(t, dbPath)
	setUserVersion(t, dbPath, 1)
	if _, _, err := rollbackRelease(prefix, "1.0.0"); err == nil || !strings.Contains(err.Error(), "cannot establish schema compatibility") {
		t.Fatalf("rollback without schema probe accepted: %v", err)
	}
	if active, err := currentRelease(prefix); err != nil || active != newDir {
		t.Fatalf("active release changed after refused rollback: %q %v", active, err)
	}
}
