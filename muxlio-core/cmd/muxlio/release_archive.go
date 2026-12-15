package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

// Archive installation reuses the source installer's staging, validation and
// activation semantics (installRelease): a verified tree is extracted into a
// .muxlio-stage.* directory on the destination filesystem, validated by the
// candidate binaries themselves, and only then published by flipping the
// .muxlio-active pointer. Mutable state (data/, config.json, credentials,
// artifacts, schedules in the database, user-installed adapters) lives outside
// the staged tree and is never part of a release archive.

const (
	maxArchiveEntries    = 200000
	maxArchiveBytes      = 4 << 30
	releaseManifestName  = ".manifest.json"
	releaseArchiveSuffix = ".tar.gz"
	tarBlockSize         = 512
	// GNU tar's default record holds 20 blocks, so alignment adds at most 19.
	maxReleaseArchivePadding = 19 * tarBlockSize
)

type releaseManifestFile struct {
	Path   string `json:"path"`
	Type   string `json:"type,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Mode   string `json:"mode,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Target string `json:"target,omitempty"`
}

type releaseManifest struct {
	SchemaVersion       string `json:"schemaVersion"`
	ProductVersion      string `json:"productVersion"`
	CommitSHA           string `json:"commitSha"`
	OS                  string `json:"os"`
	Arch                string `json:"arch"`
	RuntimeRequirements struct {
		Node string `json:"node"`
	} `json:"runtimeRequirements"`
	Components map[string]json.RawMessage `json:"components"`
	Files      []releaseManifestFile      `json:"files"`
}

func (m *releaseManifest) archiveRoot() string {
	return fmt.Sprintf("muxlio_%s_%s_%s", m.ProductVersion, m.OS, m.Arch)
}

func (m *releaseManifest) fileMap() map[string]releaseManifestFile {
	out := make(map[string]releaseManifestFile, len(m.Files))
	for _, f := range m.Files {
		out[f.Path] = f
	}
	return out
}

func validProductVersion(v string) bool {
	if v == "" || len(v) > 64 {
		return false
	}
	validIDs := func(s string, prerelease bool) bool {
		if s == "" {
			return false
		}
		for _, id := range strings.Split(s, ".") {
			if id == "" {
				return false
			}
			numeric := true
			for _, r := range id {
				if r >= '0' && r <= '9' {
					continue
				}
				numeric = false
				if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-') {
					return false
				}
			}
			if prerelease && numeric && len(id) > 1 && id[0] == '0' {
				return false
			}
		}
		return true
	}
	core := v
	if i := strings.IndexByte(core, '+'); i >= 0 {
		if !validIDs(core[i+1:], false) {
			return false
		}
		core = core[:i]
	}
	if i := strings.IndexByte(core, '-'); i >= 0 {
		if !validIDs(core[i+1:], true) {
			return false
		}
		core = core[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" || (len(p) > 1 && p[0] == '0') {
			return false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func validArchiveRelPath(p string) bool {
	if p == "" || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) || path.IsAbs(p) {
		return false
	}
	if p != path.Clean(p) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// Mutable runtime state must never ship inside (or be overwritten from) a
// release archive.
func archivePathIsMutable(p string) bool {
	switch {
	case p == "config.json" || p == "service.lock" || p == "service.pid" || p == "service.shutdown":
		return true
	case strings.HasPrefix(p, "data/"), strings.HasPrefix(p, "artifacts/"), strings.HasPrefix(p, "work/"),
		strings.HasPrefix(p, releaseRoot+"/"), p == activeRelease,
		strings.HasPrefix(p, ".muxlio-stage."), strings.HasPrefix(p, ".muxlio-link-"):
		return true
	case strings.HasSuffix(p, ".db"), strings.HasSuffix(p, ".db-wal"), strings.HasSuffix(p, ".db-shm"):
		return true
	}
	return false
}

func loadReleaseManifest(manifestPath, archivePath string) (*releaseManifest, error) {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read release manifest: %w", err)
	}
	var m releaseManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse release manifest: %w", err)
	}
	if m.SchemaVersion != "1" {
		return nil, fmt.Errorf("unsupported release manifest schemaVersion %q (expected \"1\")", m.SchemaVersion)
	}
	if !validProductVersion(m.ProductVersion) {
		return nil, fmt.Errorf("release manifest has invalid productVersion %q", m.ProductVersion)
	}
	if len(m.CommitSHA) != 40 {
		return nil, fmt.Errorf("release manifest commitSha must be a 40-character hex SHA, got %q", m.CommitSHA)
	}
	for _, r := range m.CommitSHA {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return nil, fmt.Errorf("release manifest commitSha must be lowercase hex, got %q", m.CommitSHA)
		}
	}
	supported := map[string]bool{
		"darwin/arm64": true, "darwin/amd64": true,
		"linux/arm64": true, "linux/amd64": true,
	}
	target := m.OS + "/" + m.Arch
	if !supported[target] {
		return nil, fmt.Errorf("release manifest has unsupported os/arch %q", target)
	}
	if host := runtime.GOOS + "/" + runtime.GOARCH; target != host {
		return nil, fmt.Errorf("release archive is for %s but this host is %s; refusing platform-mismatched archive", target, host)
	}
	if m.RuntimeRequirements.Node == "" {
		return nil, fmt.Errorf("release manifest is missing runtimeRequirements.node")
	}
	for _, key := range []string{"cli", "adapters", "compiler", "ui", "skills", "templates", "license"} {
		rawComponent, ok := m.Components[key]
		if !ok {
			return nil, fmt.Errorf("release manifest is missing components.%s", key)
		}
		var arr []json.RawMessage
		if err := json.Unmarshal(rawComponent, &arr); err != nil {
			return nil, fmt.Errorf("release manifest components.%s must be an array", key)
		}
	}
	if len(m.Files) == 0 {
		return nil, fmt.Errorf("release manifest files array is empty")
	}
	seen := map[string]bool{}
	for _, f := range m.Files {
		if !validArchiveRelPath(f.Path) {
			return nil, fmt.Errorf("release manifest has unsafe path %q", f.Path)
		}
		if archivePathIsMutable(f.Path) {
			return nil, fmt.Errorf("release manifest must not contain mutable state path %q", f.Path)
		}
		if seen[f.Path] {
			return nil, fmt.Errorf("release manifest contains duplicate path %q", f.Path)
		}
		seen[f.Path] = true
		if f.Type == "symlink" {
			if f.Target == "" || path.IsAbs(f.Target) || strings.Contains(f.Target, "\\") {
				return nil, fmt.Errorf("release manifest symlink %q has unsafe target %q", f.Path, f.Target)
			}
			resolved := path.Clean(path.Join(path.Dir(f.Path), f.Target))
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				return nil, fmt.Errorf("release manifest symlink %q escapes the archive root", f.Path)
			}
		} else {
			if len(f.SHA256) != 64 {
				return nil, fmt.Errorf("release manifest file %q has invalid sha256", f.Path)
			}
			if _, err := hex.DecodeString(f.SHA256); err != nil {
				return nil, fmt.Errorf("release manifest file %q has invalid sha256", f.Path)
			}
			if f.Size < 0 {
				return nil, fmt.Errorf("release manifest file %q has negative size", f.Path)
			}
		}
	}
	if base := filepath.Base(archivePath); base != m.archiveRoot()+releaseArchiveSuffix {
		return nil, fmt.Errorf("archive name %q does not match manifest version/platform (expected %q)", base, m.archiveRoot()+releaseArchiveSuffix)
	}
	return &m, nil
}

func verifyArchiveChecksum(archive string) error {
	sidecar := archive + ".sha256"
	raw, err := os.ReadFile(sidecar)
	if err != nil {
		return fmt.Errorf("archive checksum sidecar is required for installation (%s): refuse to activate an unverified archive: %w", sidecar, err)
	}
	fields := strings.Fields(strings.TrimSpace(string(raw)))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return fmt.Errorf("invalid archive checksum sidecar %s", sidecar)
	}
	expected := strings.ToLower(fields[0])
	if _, err := hex.DecodeString(expected); err != nil {
		return fmt.Errorf("invalid archive checksum in %s", sidecar)
	}
	if len(fields) > 1 && fields[1] != filepath.Base(archive) {
		return fmt.Errorf("archive checksum sidecar names %q, not %q", fields[1], filepath.Base(archive))
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash archive: %w", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("archive checksum mismatch: expected %s (from %s), got %s; refusing corrupt or tampered archive", expected, sidecar, actual)
	}
	return nil
}

func ensureSafeParent(stage, rel string) error {
	dir := filepath.Dir(filepath.Join(stage, filepath.FromSlash(rel)))
	relToStage, err := filepath.Rel(stage, dir)
	if err != nil {
		return err
	}
	if relToStage == "." {
		return nil
	}
	current := stage
	for _, part := range strings.Split(relToStage, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		if info, err := os.Lstat(current); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("unsafe archive path component %s", current)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return os.MkdirAll(dir, 0755)
}

func extractReleaseArchive(archive string, manifest *releaseManifest, stage string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	compressed := bufio.NewReader(f)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return fmt.Errorf("open release archive: %w", err)
	}
	defer gz.Close()
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	root := manifest.archiveRoot()
	want := manifest.fileMap()
	extracted := map[string]bool{}
	var total int64
	count := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read release archive (corrupt or incomplete): %w", err)
		}
		count++
		if count > maxArchiveEntries {
			return fmt.Errorf("release archive exceeds entry limit")
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if name == root {
			if hdr.Typeflag != tar.TypeDir {
				return fmt.Errorf("unexpected archive root entry %q", hdr.Name)
			}
			continue
		}
		if !strings.HasPrefix(name, root+"/") {
			return fmt.Errorf("archive entry %q is outside the expected root %q", hdr.Name, root)
		}
		rel := strings.TrimPrefix(name, root+"/")
		if !validArchiveRelPath(rel) {
			return fmt.Errorf("unsafe archive path %q", hdr.Name)
		}
		dest := filepath.Join(stage, filepath.FromSlash(rel))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureSafeParent(stage, rel); err != nil {
				return err
			}
			if err := os.MkdirAll(dest, 0755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			entry, ok := want[rel]
			if !ok || entry.Type == "symlink" {
				return fmt.Errorf("archive file %q is not listed in the manifest", rel)
			}
			if extracted[rel] {
				return fmt.Errorf("duplicate archive entry %q", rel)
			}
			if entry.Size != 0 && hdr.Size != entry.Size {
				return fmt.Errorf("archive file %q size %d does not match manifest size %d", rel, hdr.Size, entry.Size)
			}
			total += hdr.Size
			if total > maxArchiveBytes {
				return fmt.Errorf("release archive exceeds size limit")
			}
			if err := ensureSafeParent(stage, rel); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode & 0777)
			if mode&0400 == 0 {
				mode |= 0600
			}
			out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return fmt.Errorf("extract %q: %w", rel, err)
			}
			h := sha256.New()
			_, copyErr := io.Copy(out, io.LimitReader(io.TeeReader(tr, h), hdr.Size+1))
			closeErr := out.Close()
			if copyErr != nil {
				os.Remove(dest)
				return fmt.Errorf("extract %q: %w", rel, copyErr)
			}
			if closeErr != nil {
				os.Remove(dest)
				return closeErr
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != entry.SHA256 {
				os.Remove(dest)
				return fmt.Errorf("archive file %q checksum mismatch: expected %s, got %s (corrupt candidate)", rel, entry.SHA256, got)
			}
			extracted[rel] = true
		case tar.TypeSymlink:
			entry, ok := want[rel]
			if !ok || entry.Type != "symlink" {
				return fmt.Errorf("archive symlink %q is not listed in the manifest", rel)
			}
			if extracted[rel] {
				return fmt.Errorf("duplicate archive entry %q", rel)
			}
			if hdr.Linkname != entry.Target {
				return fmt.Errorf("archive symlink %q target %q does not match manifest", rel, hdr.Linkname)
			}
			if err := ensureSafeParent(stage, rel); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, dest); err != nil {
				return fmt.Errorf("extract symlink %q: %w", rel, err)
			}
			extracted[rel] = true
		default:
			return fmt.Errorf("unsupported archive entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
	padding, err := io.ReadAll(io.LimitReader(gz, maxReleaseArchivePadding+1))
	if err != nil {
		return fmt.Errorf("invalid archive trailer: %w", err)
	}
	if len(padding) > maxReleaseArchivePadding || len(padding)%tarBlockSize != 0 || bytes.Count(padding, []byte{0}) != len(padding) {
		return fmt.Errorf("invalid archive trailer: expected at most %d bytes of zero-filled tar blocks", maxReleaseArchivePadding)
	}
	if _, err := compressed.Peek(1); err != io.EOF {
		if err != nil {
			return fmt.Errorf("invalid archive trailer: %w", err)
		}
		return fmt.Errorf("invalid archive trailer: data follows the gzip member")
	}
	for rel := range want {
		if !extracted[rel] {
			return fmt.Errorf("incomplete release archive: manifest file %q is missing from the archive", rel)
		}
	}
	if len(extracted) != len(want) {
		return fmt.Errorf("release archive inventory mismatch: extracted %d files, manifest lists %d", len(extracted), len(want))
	}
	return nil
}

// checkMigrationBackup enforces the backup policy for schema migrations: an
// archive upgrade that will migrate a populated database must be accompanied
// by an explicit, verified, consistent backup of that exact schema version.
// Fresh installs and same-schema upgrades need no backup. An installer never
// silently restores (or deletes) an older database.
func checkMigrationBackup(dbPath, backupPath string, targetSchema int) error {
	version, hasRuns, exists, err := sqlite.ExistingSchemaVersion(dbPath)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if version < 0 || version > targetSchema {
		return fmt.Errorf("SQLite schema version %d is incompatible with this release (supports 0-%d); refusing archive upgrade; use a compatible release or restore an explicit backup into a new runtime directory", version, targetSchema)
	}
	if !hasRuns && version == 0 {
		return nil
	}
	verify := func() error {
		manifest, errs, err := verifyBackupArchive(backupPath)
		if err != nil {
			return fmt.Errorf("required migration backup %q could not be verified: %w", backupPath, err)
		}
		if len(errs) > 0 {
			return fmt.Errorf("required migration backup %q failed verification: %s", backupPath, strings.Join(errs, "; "))
		}
		if manifest.SchemaVersion != version {
			return fmt.Errorf("migration backup schema version %d does not match existing database schema version %d; refusing", manifest.SchemaVersion, version)
		}
		return nil
	}
	if version == targetSchema {
		if backupPath != "" {
			return verify()
		}
		return nil
	}
	// First start of the new release will migrate the
	// schema in place. Require an explicit consistent backup taken offline.
	if backupPath == "" {
		return fmt.Errorf("refusing archive upgrade: it will migrate SQLite schema %d -> %d in place; stop the service, take an explicit consistent backup (muxlio runtime backup --output <file> with the service stopped), then retry with --backup <file>", version, targetSchema)
	}
	return verify()
}

// installReleaseArchive installs and activates a verified prebuilt archive
// into an explicit self-contained prefix, preserving all mutable state.
func installReleaseArchive(prefix, archive, manifestPath, backupPath string) (string, error) {
	if prefix == "" || archive == "" {
		return "", fmt.Errorf("archive installation requires an explicit target prefix and archive")
	}
	absPrefix, err := filepath.Abs(prefix)
	if err != nil {
		return "", err
	}
	prefix = filepath.Clean(absPrefix)
	if err := checkRuntimeOwnership(prefix); err != nil {
		return "", err
	}
	archiveAbs, err := filepath.Abs(archive)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(archiveAbs); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("release archive must be a regular file: %s", archiveAbs)
	}
	archive = archiveAbs
	if manifestPath == "" {
		manifestPath = strings.TrimSuffix(archive, releaseArchiveSuffix) + releaseManifestName
	}
	manifestAbs, err := filepath.Abs(manifestPath)
	if err != nil {
		return "", err
	}
	manifest, err := loadReleaseManifest(manifestAbs, archive)
	if err != nil {
		return "", err
	}
	if err := verifyArchiveChecksum(archive); err != nil {
		return "", err
	}
	if err := os.MkdirAll(prefix, 0755); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(prefix, ".muxlio-stage.")
	if err != nil {
		return "", err
	}
	activated := false
	defer func() {
		if !activated {
			os.RemoveAll(stage)
		}
	}()
	if err := extractReleaseArchive(archive, manifest, stage); err != nil {
		return "", err
	}
	// Embed the validated manifest in the release tree so installedRelease
	// diagnostics (muxlio version --json, muxlio doctor --integrity) can
	// later verify shipped files against it. The manifest is not part of the
	// archive inventory; like the installer-written env/version files, it is
	// added to the stage before publication so it activates atomically with
	// the release.
	manifestRaw, err := os.ReadFile(manifestAbs)
	if err != nil {
		return "", fmt.Errorf("read release manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stage, releaseManifestName), manifestRaw, 0644); err != nil {
		return "", fmt.Errorf("embed release manifest: %w", err)
	}
	if err := installRelease("runtime", prefix, stage, manifest.ProductVersion, func(dbPath string) error {
		targetSchema, err := probeReleaseSchema(stage)
		if err != nil {
			return fmt.Errorf("read candidate SQLite schema version: %w", err)
		}
		return checkMigrationBackup(dbPath, backupPath, targetSchema)
	}); err != nil {
		return "", err
	}
	activated = true
	return manifest.ProductVersion, nil
}

type releaseDirInfo struct {
	dir     string
	version string
	updated time.Time
	hasTime bool
	modTime time.Time
}

func readReleaseDirInfo(dir string) (releaseDirInfo, error) {
	info := releaseDirInfo{dir: dir}
	if st, err := os.Stat(dir); err == nil {
		info.modTime = st.ModTime()
	}
	raw, err := os.ReadFile(filepath.Join(dir, "version"))
	if err != nil {
		return info, err
	}
	for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if i == 0 {
			info.version = line
			continue
		}
		if strings.HasPrefix(line, "updated=") {
			if t, err := time.Parse(time.RFC3339, strings.TrimPrefix(line, "updated=")); err == nil {
				info.updated = t
				info.hasTime = true
			}
		}
	}
	if info.version == "" {
		return info, fmt.Errorf("release at %s has no recorded version", dir)
	}
	return info, nil
}

func listReleaseDirs(prefix string) ([]releaseDirInfo, error) {
	releases := filepath.Join(prefix, releaseRoot)
	entries, err := os.ReadDir(releases)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []releaseDirInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := readReleaseDirInfo(filepath.Join(releases, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].hasTime && out[j].hasTime && !out[i].updated.Equal(out[j].updated) {
			return out[i].updated.Before(out[j].updated)
		}
		return out[i].modTime.Before(out[j].modTime)
	})
	return out, nil
}

func probeReleaseSchema(releaseDir string) (int, error) {
	binary := filepath.Join(releaseDir, "bin", "muxlio")
	out, err := exec.Command(binary, "release-install", "schema").Output()
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid schema version %q", strings.TrimSpace(string(out)))
	}
	return n, nil
}

// rollbackRelease flips the active-release pointer back to a previously
// activated release. It never touches the database: it refuses unless the
// target release positively proves (via its own binary) that it supports the
// on-disk schema version. Unknown or newer schemas fail closed.
func rollbackRelease(prefix, toVersion string) (fromVersion, targetVersion string, err error) {
	absPrefix, err := filepath.Abs(prefix)
	if err != nil {
		return "", "", err
	}
	prefix = filepath.Clean(absPrefix)
	if err := checkRuntimeOwnership(prefix); err != nil {
		return "", "", err
	}
	upgradeLock, err := takeReleaseLock(prefix, ".muxlio-upgrade.lock")
	if err != nil {
		return "", "", fmt.Errorf("lock upgrade: %w", err)
	}
	defer upgradeLock.Close()

	active, err := currentRelease(prefix)
	if err != nil {
		return "", "", err
	}
	if active == "" {
		return "", "", fmt.Errorf("no active release to roll back from at %s", prefix)
	}
	activeInfo, err := readReleaseDirInfo(active)
	if err != nil {
		return "", "", fmt.Errorf("read active release: %w", err)
	}
	fromVersion = activeInfo.version

	candidates, err := listReleaseDirs(prefix)
	if err != nil {
		return "", "", err
	}
	var target *releaseDirInfo
	for i := range candidates {
		if candidates[i].dir == active {
			continue
		}
		if toVersion != "" && candidates[i].version != toVersion {
			continue
		}
		// listReleaseDirs is oldest-first; keep the last match (newest).
		c := candidates[i]
		target = &c
	}
	if target == nil {
		if toVersion != "" {
			return "", "", fmt.Errorf("no previously activated release with version %q at %s; refusing rollback", toVersion, prefix)
		}
		return "", "", fmt.Errorf("no previously activated release to roll back to at %s; refusing rollback", prefix)
	}
	targetVersion = target.version

	// Minimal integrity re-check: the target was fully validated when it was
	// activated; here we confirm its tree is still well-formed and its binary
	// still reports the recorded version.
	targetPaths, err := releaseFiles(target.dir)
	if err != nil {
		return "", "", fmt.Errorf("previously activated release %s is not intact: %w", target.dir, err)
	}
	out, err := exec.Command(filepath.Join(target.dir, "bin", "muxlio"), "version").Output()
	if err != nil || strings.TrimSpace(string(out)) != "muxlio "+targetVersion+" (Plan IR v1.0)" {
		return "", "", fmt.Errorf("previously activated release %s binary does not report version %s; refusing rollback", target.dir, targetVersion)
	}
	supported, err := probeReleaseSchema(target.dir)
	if err != nil {
		return "", "", fmt.Errorf("cannot establish schema compatibility of release %s (%s): %v; refusing rollback (fail closed). Upgrade to a release that reports its supported schema, or recover from an explicit backup per the release-upgrade docs", targetVersion, target.dir, err)
	}
	dbVersion, hasRuns, exists, err := sqlite.ExistingSchemaVersion(filepath.Join(prefix, "data", "coordinator.db"))
	if err != nil {
		return "", "", err
	}
	if exists && hasRuns && dbVersion > supported {
		return "", "", fmt.Errorf("refusing rollback: database schema version %d is newer than release %s supports (max %d); rolling back would make current state unreadable and could lose newer state. Restore an explicit backup into a new runtime directory instead of rolling back in place", dbVersion, targetVersion, supported)
	}
	for _, p := range targetPaths {
		if err := checkReleasePath(prefix, active, p); err != nil {
			return "", "", err
		}
	}
	lock, err := lockServiceForRelease(prefix)
	if err != nil {
		return "", "", err
	}
	defer lock.Close()
	bundle, err := takeReleaseLock(prefix, bundleLock)
	if err != nil {
		return "", "", fmt.Errorf("lock installed bundle (stop other processes using the release): %w", err)
	}
	defer bundle.Close()
	// Re-check compatibility under the service lock: the database must not
	// have been migrated by a racing process since the probe above.
	dbVersion, hasRuns, exists, err = sqlite.ExistingSchemaVersion(filepath.Join(prefix, "data", "coordinator.db"))
	if err != nil {
		return "", "", err
	}
	if exists && hasRuns && dbVersion > supported {
		return "", "", fmt.Errorf("refusing rollback: database schema version %d is newer than release %s supports (max %d)", dbVersion, targetVersion, supported)
	}
	activePaths, err := releaseFiles(active)
	if err != nil {
		return "", "", err
	}
	inTarget := map[string]bool{}
	for _, p := range targetPaths {
		inTarget[p] = true
	}
	var retired []string
	for _, p := range activePaths {
		if !inTarget[p] {
			retired = append(retired, p)
		}
	}
	if err := prepareReleaseLinks(prefix, active, targetPaths); err != nil {
		return "", "", err
	}
	if err := replaceReleaseLink(filepath.Join(prefix, activeRelease), filepath.Join(releaseRoot, filepath.Base(target.dir))); err != nil {
		return "", "", err
	}
	for _, p := range retired {
		live := filepath.Join(prefix, p)
		if tgt, err := os.Readlink(live); err != nil || tgt != forwardingTarget(p) {
			continue
		}
		if err := os.Remove(live); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "release rolled back; clean up retired link %s: %v\n", live, err)
		}
	}
	return fromVersion, targetVersion, nil
}
