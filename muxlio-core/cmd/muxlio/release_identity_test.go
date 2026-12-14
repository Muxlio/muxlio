package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildIdentityManifest creates a minimal valid releaseManifest for a given
// prefix/stage directory. It computes real SHA256s for the given files so
// the integrity verifier can pass.
func buildIdentityManifest(t *testing.T, dir, version string, files map[string]string) *releaseManifest {
	t.Helper()
	m := &releaseManifest{
		SchemaVersion:  "1",
		ProductVersion: version,
		CommitSHA:      strings.Repeat("a", 40),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
	}
	m.RuntimeRequirements.Node = ">=20"
	m.Components = map[string]json.RawMessage{
		"cli": []byte("[]"), "mcp": []byte("[]"), "adapters": []byte("[]"), "compiler": []byte("[]"),
		"ui": []byte("[]"), "skills": []byte("[]"), "templates": []byte("[]"), "license": []byte("[]"), "other": []byte("[]"),
	}
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		m.Files = append(m.Files, releaseManifestFile{
			Path:   rel,
			SHA256: hex.EncodeToString(sum[:]),
			Size:   int64(len(content)),
		})
	}
	return m
}

// writeManifest serialises a releaseManifest and writes it to path.
func writeManifest(t *testing.T, path string, m *releaseManifest) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
}

// TestReleaseIntegrityValidManifest verifies that a fully intact install
// passes every integrity check.
func TestReleaseIntegrityValidManifest(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"bin/muxlio":           "binary\n",
		"share/muxlio/LICENSE": "Apache-2.0\n",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	result := verifyInstalledFiles(dir, m)
	if !result.OK {
		t.Fatalf("valid install failed integrity: missing=%v corrupt=%v", result.MissingFiles, result.CorruptFiles)
	}
	if result.CheckedCount != len(files) {
		t.Fatalf("checked %d files, expected %d", result.CheckedCount, len(files))
	}
}

// TestReleaseIntegrityCorruptFile detects a file whose bytes have changed.
func TestReleaseIntegrityCorruptFile(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"bin/muxlio":           "binary\n",
		"share/muxlio/LICENSE": "Apache-2.0\n",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	// Corrupt one file after manifest is built.
	if err := os.WriteFile(filepath.Join(dir, "share", "muxlio", "LICENSE"), []byte("tampered\n"), 0644); err != nil {
		t.Fatal(err)
	}
	result := verifyInstalledFiles(dir, m)
	if result.OK {
		t.Fatal("corrupt file not detected")
	}
	if len(result.CorruptFiles) != 1 || result.CorruptFiles[0] != "share/muxlio/LICENSE" {
		t.Fatalf("unexpected corrupt files: %v", result.CorruptFiles)
	}
	if len(result.MissingFiles) != 0 {
		t.Fatalf("unexpected missing files: %v", result.MissingFiles)
	}
}

// TestReleaseIntegrityMissingFile detects a file listed in the manifest that
// is absent from disk.
func TestReleaseIntegrityMissingFile(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"bin/muxlio":           "binary\n",
		"share/muxlio/LICENSE": "Apache-2.0\n",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	// Remove one file after manifest is built.
	if err := os.Remove(filepath.Join(dir, "share", "muxlio", "LICENSE")); err != nil {
		t.Fatal(err)
	}
	result := verifyInstalledFiles(dir, m)
	if result.OK {
		t.Fatal("missing file not detected")
	}
	if len(result.MissingFiles) != 1 || result.MissingFiles[0] != "share/muxlio/LICENSE" {
		t.Fatalf("unexpected missing files: %v", result.MissingFiles)
	}
}

// TestReleaseIntegritySkipsInstallerRegeneratedFiles verifies that the
// installer-owned env/version metadata files are not treated as corrupt when
// their contents differ from the manifest (the installer regenerates them
// for the target prefix at activation time).
func TestReleaseIntegritySkipsInstallerRegeneratedFiles(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"bin/muxlio": "binary\n",
		"version":    "1.0.0\nupdated=2024-01-01T00:00:00Z\n",
		"env":        "# build prefix\n",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte("1.0.0\nupdated=2025-06-01T00:00:00Z\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte("# install prefix\n"), 0644); err != nil {
		t.Fatal(err)
	}
	result := verifyInstalledFiles(dir, m)
	if !result.OK {
		t.Fatalf("installer-regenerated files flagged: %+v", result)
	}
	if result.CheckedCount != 1 {
		t.Fatalf("checked %d files, expected 1 (bin/muxlio only)", result.CheckedCount)
	}
}

// TestReleaseIntegrityMultipleIssues tracks both missing and corrupt files.
func TestReleaseIntegrityMultipleIssues(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"bin/muxlio":                 "binary\n",
		"share/muxlio/LICENSE":       "Apache-2.0\n",
		"share/muxlio/compiler/x.js": "code\n",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	// Remove one and corrupt another.
	if err := os.Remove(filepath.Join(dir, "share", "muxlio", "LICENSE")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "share", "muxlio", "compiler", "x.js"), []byte("bad\n"), 0644); err != nil {
		t.Fatal(err)
	}
	result := verifyInstalledFiles(dir, m)
	if result.OK {
		t.Fatal("issues not detected")
	}
	if len(result.MissingFiles) != 1 || len(result.CorruptFiles) != 1 {
		t.Fatalf("missing=%v corrupt=%v", result.MissingFiles, result.CorruptFiles)
	}
}

// TestReleaseIntegritySymlinks verifies manifest-declared symlink targets.
func TestReleaseIntegritySymlinks(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"bin/muxlio": "binary\n",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	if err := os.Symlink("muxlio", filepath.Join(dir, "bin", "muxlio-alias")); err != nil {
		t.Fatal(err)
	}
	m.Files = append(m.Files, releaseManifestFile{
		Path:   "bin/muxlio-alias",
		Type:   "symlink",
		Target: "muxlio",
	})
	result := verifyInstalledFiles(dir, m)
	if !result.OK {
		t.Fatalf("symlink entry caused failure: %+v", result)
	}
	if err := os.Remove(filepath.Join(dir, "bin", "muxlio-alias")); err != nil {
		t.Fatal(err)
	}
	result = verifyInstalledFiles(dir, m)
	if result.OK || len(result.MissingFiles) != 1 {
		t.Fatalf("missing symlink was not detected: %+v", result)
	}
	// A symlink pointing at the wrong target is corrupt, not missing.
	if err := os.Symlink("other", filepath.Join(dir, "bin", "muxlio-alias")); err != nil {
		t.Fatal(err)
	}
	result = verifyInstalledFiles(dir, m)
	if result.OK || len(result.CorruptFiles) != 1 || len(result.MissingFiles) != 0 {
		t.Fatalf("wrong-target symlink not classified as corrupt: %+v", result)
	}
	// A regular file where the symlink belongs is also corrupt, not missing.
	if err := os.Remove(filepath.Join(dir, "bin", "muxlio-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "muxlio-alias"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	result = verifyInstalledFiles(dir, m)
	if result.OK || len(result.CorruptFiles) != 1 || len(result.MissingFiles) != 0 {
		t.Fatalf("regular file in place of symlink not classified as corrupt: %+v", result)
	}
}

// TestReleaseIntegrityMixedVersion detects executables that report a different
// version than the manifest declares. The fixtures answer only their own
// version flag, like the real binaries: the CLI answers "version", adapters
// answer "--muxlio-release-version" and otherwise emit a JSON error response
// with exit 0 (adapter.Fail), and muxlio-mcp answers "--version". Probing a
// correct adapter with the wrong flag must not flag it as mixed-version.
func TestReleaseIntegrityMixedVersion(t *testing.T) {
	dir := t.TempDir()
	cliScript := "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'muxlio 1.0.0 (Plan IR v1.0)'; exit 0; fi\nexit 2\n"
	goodAdapterScript := "#!/bin/sh\nif [ \"$1\" = --muxlio-release-version ]; then echo 1.0.0; exit 0; fi\necho '{\"outputs\":{},\"error\":\"adapter: reading request: EOF\"}'; exit 0\n"
	wrongAdapterScript := "#!/bin/sh\nif [ \"$1\" = --muxlio-release-version ]; then echo 9.8.7; exit 0; fi\necho '{\"outputs\":{},\"error\":\"adapter: reading request: EOF\"}'; exit 0\n"
	mcpScript := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 1.0.0; exit 0; fi\nexit 0\n"
	files := map[string]string{
		"bin/muxlio":                           cliScript,
		"bin/muxlio-mcp":                       mcpScript,
		releaseAdapterDir + "/agent-good":      goodAdapterScript,
		releaseAdapterDir + "/agent-stale":     wrongAdapterScript,
		releaseAdapterDir + "/agent-good.json": "{}",
	}
	m := buildIdentityManifest(t, dir, "1.0.0", files)
	for i := range m.Files {
		m.Files[i].Mode = "0755"
	}
	// buildIdentityManifest writes files mode 0644; make the binaries executable.
	for rel := range files {
		if strings.HasSuffix(rel, ".json") {
			continue
		}
		if err := os.Chmod(filepath.Join(dir, filepath.FromSlash(rel)), 0755); err != nil {
			t.Fatal(err)
		}
	}
	result := verifyInstalledFiles(dir, m)
	if result.OK {
		t.Fatal("mixed-version binary not detected")
	}
	if len(result.MixedVersionFiles) != 1 {
		t.Fatalf("expected 1 mixed-version file, got %v", result.MixedVersionFiles)
	}
	if result.MixedVersionFiles[0] != releaseAdapterDir+"/agent-stale" {
		t.Fatalf("wrong file flagged as mixed-version: %v", result.MixedVersionFiles)
	}
	// Checksums should still pass (not corrupt).
	if len(result.CorruptFiles) != 0 {
		t.Fatalf("unexpected corrupt files: %v", result.CorruptFiles)
	}
}
func TestNodeSatisfiesRequirement(t *testing.T) {
	cases := []struct {
		node string
		req  string
		want bool
	}{
		{"v22.5.0", ">=20", true},
		{"v20.0.0", ">=20", true},
		{"v18.0.0", ">=20", false},
		{"v19.9.9", ">=20", false},
		{"v22.0.0", ">=22", true},
		{"v21.0.0", ">=22", false},
		{"v20.5.1", ">=20.5", true},
		{"v20.4.9", ">=20.5", false},
		{"v20.5.0", ">=20.5.1", false},
		{"v20.5.1", ">=20.5.1", true},
		{"v20.5.1", ">=20.6", false},
		{"v22.15.0-rc.1", ">=22.15", true},
		{"v22.14.0+build", ">=22.15", false},
		// Non-range and malformed versions do not satisfy a minimum.
		{"v18.0.0", "^18", false},
		{"vx.y.z", ">=20", false},
		{"v20.0.0", ">=99999999999999999999", false},
	}
	for _, tc := range cases {
		got := nodeSatisfiesRequirement(tc.node, tc.req)
		if got != tc.want {
			t.Errorf("nodeSatisfiesRequirement(%q, %q) = %v, want %v", tc.node, tc.req, got, tc.want)
		}
	}
}

func TestNodeRequirementSupport(t *testing.T) {
	for _, tc := range []struct {
		req  string
		want bool
	}{{">=20", true}, {">=22.3", true}, {"^20", false}, {">=", false}, {">=20x", false}, {">=20.", false}, {">=20.0.0-rc", false}, {">=99999999999999999999", false}} {
		if got := nodeRequirementSupported(tc.req); got != tc.want {
			t.Errorf("nodeRequirementSupported(%q) = %v, want %v", tc.req, got, tc.want)
		}
	}
}

func TestReleaseComponentsConsistency(t *testing.T) {
	dir := t.TempDir()
	m := buildIdentityManifest(t, dir, "1.0.0", map[string]string{"bin/muxlio": "binary"})
	m.Files[0].Type = "file"
	m.Components["cli"] = []byte(`[{"path":"bin/muxlio","sha256":"` + m.Files[0].SHA256 + `"}]`)
	if !releaseComponentsConsistent(m) {
		t.Fatal("valid component index reported inconsistent")
	}
	m.Components["cli"] = []byte(`[{"path":"bin/missing","sha256":"bad"}]`)
	if releaseComponentsConsistent(m) {
		t.Fatal("incomplete component index reported consistent")
	}
	m.Components["cli"] = []byte("[]")
	m.Components["other"] = []byte(`[{"path":"bin/muxlio","sha256":"` + m.Files[0].SHA256 + `"}]`)
	if releaseComponentsConsistent(m) {
		t.Fatal("file listed in the wrong component category reported consistent")
	}
}

// TestReleaseIdentityDoctorChecksLegacyInstall verifies that a source/legacy
// install (no manifest) is reported as a source install without failure.
func TestReleaseIdentityDoctorChecksLegacyInstall(t *testing.T) {
	// loadInstalledIdentity uses os.Executable to find the manifest path; in
	// tests the binary is not under a .muxlio-releases tree so installedManifestPath
	// returns "" → source install is reported.
	checks := releaseIdentityDoctorChecks(false)
	if len(checks) == 0 {
		t.Fatal("no checks returned for source install")
	}
	found := false
	for _, c := range checks {
		if c.Name == "Release identity" {
			found = true
			if !c.Passed {
				t.Fatalf("source install flagged as failure: %+v", c)
			}
			if !strings.Contains(c.Message, "source") && !strings.Contains(c.Message, "version") {
				t.Fatalf("message lacks version or install mode: %q", c.Message)
			}
		}
	}
	if !found {
		t.Fatal("Release identity check not found")
	}
}

func TestLoadInstalledIdentitySource(t *testing.T) {
	id := loadInstalledIdentity(false)
	if id.ProductVersion != CurrentVersion || id.InstallMode != "source" {
		t.Fatalf("unexpected source identity: %+v", id)
	}
	if id.OS != runtime.GOOS || id.Arch != runtime.GOARCH {
		t.Fatalf("source platform was not reported: %+v", id)
	}
	if id.Prefix != "" {
		t.Fatalf("test executable produced a misleading installation prefix %q", id.Prefix)
	}
}

// TestReleaseFilesIncludesEmbeddedManifest verifies that the installer can
// publish a stage carrying the embedded release manifest: archive installs
// write .manifest.json into the stage (see installReleaseArchive), and the
// release-file allowlist must accept and forward it.
func TestReleaseFilesIncludesEmbeddedManifest(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{"bin/muxlio", "version", releaseManifestName} {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := releaseFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range paths {
		if p == releaseManifestName {
			found = true
		}
	}
	if !found {
		t.Fatalf("embedded manifest missing from release files: %v", paths)
	}
}

// TestReleaseIdentityDoctorChecksWithIntegrity exercises the integrity path
// directly via verifyInstalledFiles, ensuring no crash on an empty manifest.
func TestReleaseIdentityDoctorChecksWithIntegrity(t *testing.T) {
	dir := t.TempDir()
	m := &releaseManifest{
		SchemaVersion:  "1",
		ProductVersion: "1.0.0",
		CommitSHA:      strings.Repeat("a", 40),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
	}
	m.RuntimeRequirements.Node = ">=20"
	result := verifyInstalledFiles(dir, m)
	if !result.OK || result.CheckedCount != 0 {
		t.Fatalf("empty manifest integrity: %+v", result)
	}
}

// TestDoctorReleaseIdentityChecksIncludedInOutput verifies that the doctor
// command includes Release identity checks in its JSON output even for a
// source install.
func TestDoctorReleaseIdentityChecksIncludedInOutput(t *testing.T) {
	dir := t.TempDir()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	// Use an unreachable server address to avoid coordinator connection.
	code := cmdDoctor([]string{"--server", "http://127.0.0.1:1", "--json"}, dir, true)
	_ = w.Close()
	os.Stdout = oldStdout

	buf := make([]byte, 64*1024)
	n, _ := r.Read(buf)
	r.Close()
	raw := buf[:n]

	// Doctor may return 0 or 1; we care about structure.
	_ = code
	var out struct {
		Checks []struct {
			Name   string `json:"name"`
			Passed bool   `json:"passed"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("non-JSON doctor output: %s: %v", raw, err)
	}
	found := false
	for _, c := range out.Checks {
		if c.Name == "Release identity" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Release identity check missing from doctor output: %s", raw)
	}
	r, w, err = os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	_ = cmdDoctor([]string{"--server", "http://127.0.0.1:1", "--json", "--integrity"}, dir, true)
	_ = w.Close()
	os.Stdout = oldStdout
	buf = make([]byte, 64*1024)
	n, _ = r.Read(buf)
	r.Close()
	if err := json.Unmarshal(buf[:n], &out); err != nil {
		t.Fatalf("non-JSON integrity doctor output: %s: %v", buf[:n], err)
	}
	skipped := false
	for _, c := range out.Checks {
		if c.Name == "Shipped-file integrity" {
			skipped = c.Passed
		}
	}
	if !skipped {
		t.Fatalf("source install integrity check was not reported as skipped: %s", buf[:n])
	}
}

func TestReleaseIntegrityDoesNotFollowReplacementSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	content := "binary\n"
	if err := os.WriteFile(outside, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	m := buildIdentityManifest(t, dir, "1.0.0", map[string]string{"bin/muxlio": content})
	if err := os.Remove(filepath.Join(dir, "bin", "muxlio")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "bin", "muxlio")); err != nil {
		t.Fatal(err)
	}
	result := verifyInstalledFiles(dir, m)
	if result.OK || len(result.CorruptFiles) != 1 || result.CorruptFiles[0] != "bin/muxlio" {
		t.Fatalf("replacement symlink was not corrupt: %+v", result)
	}
}

func TestReleaseIntegrityRejectsMutableAndEscapingEntries(t *testing.T) {
	dir := t.TempDir()
	m := buildIdentityManifest(t, dir, "1.0.0", map[string]string{"bin/muxlio": "binary\n"})
	m.Files = append(m.Files, releaseManifestFile{Path: "data/coordinator.db", SHA256: strings.Repeat("ab", 32), Size: 4})
	m.Files = append(m.Files, releaseManifestFile{Path: "bin/escape", Type: "symlink", Target: "../../secret"})
	result := verifyInstalledFiles(dir, m)
	if result.OK || len(result.MissingFiles) != 0 || len(result.CorruptFiles) != 2 {
		t.Fatalf("unsafe entries were read or misclassified: %+v", result)
	}
}

func TestReleaseIntegrityUppercaseChecksumAndSizeMismatch(t *testing.T) {
	dir := t.TempDir()
	m := buildIdentityManifest(t, dir, "1.0.0", map[string]string{"bin/muxlio": "binary\n"})
	m.Files[0].SHA256 = strings.ToUpper(m.Files[0].SHA256)
	result := verifyInstalledFiles(dir, m)
	if !result.OK {
		t.Fatalf("uppercase checksum treated as corrupt: %+v", result)
	}
	m.Files[0].Size = 99
	result = verifyInstalledFiles(dir, m)
	if result.OK || len(result.CorruptFiles) != 1 {
		t.Fatalf("size mismatch not corrupt: %+v", result)
	}
}

func TestLoadInstalledIdentityLayouts(t *testing.T) {
	prefix := t.TempDir()
	releaseDir := filepath.Join(prefix, releaseRoot, "rel")
	if err := os.MkdirAll(filepath.Join(releaseDir, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(releaseDir, "bin", "muxlio")
	if err := os.WriteFile(exe, []byte("binary\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(releaseRoot, "rel"), filepath.Join(prefix, activeRelease)); err != nil {
		t.Fatal(err)
	}
	legacy := loadInstalledIdentityAt(exe, true)
	if legacy.InstallMode != "legacy" || legacy.ManifestError != "release manifest is missing" || legacy.IntegrityResult != nil {
		t.Fatalf("linked install without manifest: %+v", legacy)
	}
	checks := doctorChecksForIdentity(legacy, true)
	if check := findDoctorCheck(t, checks, "Release identity"); check.Passed || !strings.Contains(check.Message, "missing") {
		t.Fatalf("legacy identity check: %+v", check)
	}
	if check := findDoctorCheck(t, checks, "Shipped-file integrity"); check.Passed {
		t.Fatalf("legacy integrity was available: %+v", check)
	}

	m := buildIdentityManifest(t, releaseDir, CurrentVersion, map[string]string{"bin/muxlio": "binary\n"})
	m.Components["cli"] = []byte(`[{"path":"bin/muxlio","sha256":"` + m.Files[0].SHA256 + `"}]`)
	writeManifest(t, filepath.Join(releaseDir, releaseManifestName), m)
	installed := loadInstalledIdentityAt(exe, true)
	if installed.InstallMode != "archive" || installed.CommitSHA != m.CommitSHA || installed.ProductVersion != CurrentVersion {
		t.Fatalf("archive identity: %+v", installed)
	}
	if installed.ComponentsConsistent == nil || !*installed.ComponentsConsistent {
		t.Fatalf("archive components: %+v", installed.ComponentsConsistent)
	}
	if installed.IntegrityResult == nil || !installed.IntegrityResult.OK {
		t.Fatalf("archive integrity: %+v", installed.IntegrityResult)
	}

	raw, err := os.ReadFile(filepath.Join(releaseDir, releaseManifestName))
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), `"schemaVersion":"1"`, `"schemaVersion":"99"`, 1))
	if err := os.WriteFile(filepath.Join(releaseDir, releaseManifestName), raw, 0644); err != nil {
		t.Fatal(err)
	}
	unsupported := loadInstalledIdentityAt(exe, false)
	if unsupported.InstallMode != "legacy" || !strings.Contains(unsupported.ManifestError, "unsupported") {
		t.Fatalf("unsupported schema: %+v", unsupported)
	}

	cellar := filepath.Join(t.TempDir(), "Cellar", "muxlio", "0.2.0")
	if err := os.MkdirAll(filepath.Join(cellar, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	cellarExe := filepath.Join(cellar, "bin", "muxlio")
	if err := os.WriteFile(cellarExe, []byte("x"), 0755); err != nil {
		t.Fatal(err)
	}
	packaged := loadInstalledIdentityAt(cellarExe, true)
	if !packaged.PackageManaged || packaged.InstallMode != "package" || packaged.IntegrityResult != nil {
		t.Fatalf("package install without manifest: %+v", packaged)
	}
	if check := findDoctorCheck(t, doctorChecksForIdentity(packaged, false), "Release identity"); !check.Passed || !strings.Contains(check.Message, "not installed") {
		t.Fatalf("package identity: %+v", check)
	}
	if check := findDoctorCheck(t, doctorChecksForIdentity(packaged, true), "Shipped-file integrity"); check.Passed {
		t.Fatalf("package integrity should be unavailable: %+v", check)
	}

	flat := t.TempDir()
	if err := os.MkdirAll(filepath.Join(flat, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	flatExe := filepath.Join(flat, "bin", "muxlio")
	flatManifest := buildIdentityManifest(t, flat, CurrentVersion, map[string]string{"bin/muxlio": "binary\n"})
	flatManifest.Components["cli"] = []byte(`[{"path":"bin/muxlio","sha256":"` + flatManifest.Files[0].SHA256 + `"}]`)
	writeManifest(t, filepath.Join(flat, releaseManifestName), flatManifest)
	flatID := loadInstalledIdentityAt(flatExe, true)
	if flatID.InstallMode != "archive" || flatID.Prefix != flat || flatID.IntegrityResult == nil || !flatID.IntegrityResult.OK {
		t.Fatalf("flat manifest install: %+v", flatID)
	}
}

func findDoctorCheck(t *testing.T, checks []doctorCheck, name string) doctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("missing doctor check %s", name)
	return doctorCheck{}
}
