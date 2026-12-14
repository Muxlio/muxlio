package main

import (
	"context"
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
	"strings"
	"time"
)

// releaseIdentity carries machine-readable facts about the installed product.
// Fields are only populated when a verifiable manifest is present; zero values
// indicate a source/legacy install or a genuinely absent attribute.
type releaseIdentity struct {
	// From manifest or fallback version string
	ProductVersion string `json:"productVersion,omitempty"`
	// Commit SHA from manifest (empty for source installs)
	CommitSHA string `json:"commitSha,omitempty"`
	// OS/arch from manifest (empty for source installs without manifest)
	OS   string `json:"os,omitempty"`
	Arch string `json:"arch,omitempty"`
	// Installation mode: "archive" (from a release manifest), "source" (built
	// from source without a manifest), or "package" (Homebrew/package manager).
	InstallMode string `json:"installMode,omitempty"`
	// Declared runtime requirement from manifest
	NodeRequirement string `json:"nodeRequirement,omitempty"`
	// Installation prefix; empty when unresolvable
	Prefix string `json:"prefix,omitempty"`
	// Whether the prefix is package-manager owned
	PackageManaged bool `json:"packageManaged"`
	// Installed Node.js version for comparison against requirement
	NodeVersion string `json:"nodeVersion,omitempty"`
	// Whether the installed Node satisfies the declared requirement
	NodeSatisfied            *bool  `json:"nodeSatisfied,omitempty"`
	NodeRequirementSupported *bool  `json:"nodeRequirementSupported,omitempty"`
	ManifestError            string `json:"manifestError,omitempty"`
	ComponentsConsistent     *bool  `json:"componentsConsistent,omitempty"`
	// Component checksums reported by the manifest (populated only for
	// explicit integrity checks; not on routine invocations)
	IntegrityResult *releaseIntegrityResult `json:"integrity,omitempty"`
	// Manifest schema version
	ManifestSchemaVersion string `json:"manifestSchemaVersion,omitempty"`
}

// releaseIntegrityResult records the outcome of a manifest-guided checksum
// walk. It is expensive so it only runs when explicitly requested (doctor).
type releaseIntegrityResult struct {
	// OK means all checked files matched their manifest checksums.
	OK bool `json:"ok"`
	// MissingFiles lists files declared in the manifest that are absent.
	MissingFiles []string `json:"missingFiles,omitempty"`
	// CorruptFiles lists files whose checksum did not match the manifest.
	CorruptFiles []string `json:"corruptFiles,omitempty"`
	// MixedVersionFiles lists files whose executable version string does not
	// match the manifest's productVersion.
	MixedVersionFiles []string `json:"mixedVersionFiles,omitempty"`
	// CheckedCount is the number of files whose checksums were verified.
	CheckedCount int `json:"checkedCount"`
}

const maxManifestBytes = 128 << 20

// locateInstalledManifest finds the release manifest for exe without following
// a pointer or manifest symlink outside the installation prefix. releaseDir is
// the tree integrity checks may read. problem is a static diagnostic when a
// linked install should have a manifest but does not.
func locateInstalledManifest(exe string) (manifestPath, releaseDir, problem string) {
	if exe == "" || filepath.Base(filepath.Dir(exe)) != "bin" {
		return "", "", ""
	}
	prefix := installationPrefix(exe)
	if !isLinkedReleasePath(exe) {
		flat := filepath.Join(prefix, releaseManifestName)
		info, err := os.Lstat(flat)
		if err == nil && info.Mode().IsRegular() && info.Size() <= maxManifestBytes {
			return flat, prefix, ""
		}
		return "", "", ""
	}
	target, err := os.Readlink(filepath.Join(prefix, activeRelease))
	if err != nil || !validActiveReleaseTarget(target) {
		return "", "", "release manifest is missing"
	}
	releaseDir = filepath.Join(prefix, filepath.FromSlash(filepath.ToSlash(target)))
	info, err := os.Lstat(releaseDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", "", "release manifest is missing"
	}
	manifestPath = filepath.Join(releaseDir, releaseManifestName)
	info, err = os.Lstat(manifestPath)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Size() <= maxManifestBytes:
		return manifestPath, releaseDir, ""
	case err == nil && info.Mode().IsRegular():
		return "", "", "invalid release manifest"
	case err != nil && !os.IsNotExist(err):
		return "", "", "unable to read release manifest"
	default:
		return "", "", "release manifest is missing"
	}
}

func validActiveReleaseTarget(target string) bool {
	if target == "" || filepath.IsAbs(target) || strings.Contains(target, "\\") || strings.Contains(target, "..") {
		return false
	}
	if filepath.Dir(target) != releaseRoot {
		return false
	}
	name := filepath.Base(target)
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}

func isLinkedReleasePath(exe string) bool {
	return filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(exe)))) == releaseRoot
}

// loadInstalledIdentity constructs a releaseIdentity from the current
// executable context. It never reads credentials or user configuration.
//
// When withIntegrity is true it verifies file checksums from the manifest;
// this is intentionally expensive and must only be called from explicit
// diagnostic paths (doctor), never on every command invocation.
//
// User-installed adapters (files in the adapters directory not present in the
// manifest) are neither scanned nor treated as corrupt.
func loadInstalledIdentity(withIntegrity bool) releaseIdentity {
	exe, err := os.Executable()
	if err != nil {
		return releaseIdentity{
			ProductVersion: CurrentVersion,
			OS:             runtime.GOOS,
			Arch:           runtime.GOARCH,
			InstallMode:    "source",
			NodeVersion:    probeNodeVersion(),
		}
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return loadInstalledIdentityAt(exe, withIntegrity)
}

func loadInstalledIdentityAt(exe string, withIntegrity bool) releaseIdentity {
	id := releaseIdentity{
		ProductVersion: CurrentVersion,
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		NodeVersion:    probeNodeVersion(),
	}
	if filepath.Base(filepath.Dir(exe)) == "bin" {
		prefix := installationPrefix(exe)
		id.Prefix = prefix
		if ownershipErr := checkRuntimeOwnership(prefix); ownershipErr != nil && strings.Contains(ownershipErr.Error(), "package-manager managed") {
			id.PackageManaged = true
			id.InstallMode = "package"
		}
	}

	manifestPath, releaseDir, problem := locateInstalledManifest(exe)
	if manifestPath == "" {
		switch {
		case isLinkedReleasePath(exe):
			id.InstallMode = "legacy"
			id.ManifestError = problem
			if id.ManifestError == "" {
				id.ManifestError = "release manifest is missing"
			}
		case id.PackageManaged:
			id.InstallMode = "package"
			id.ManifestError = "release manifest is not installed"
		default:
			id.InstallMode = "source"
		}
		return id
	}

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		id.InstallMode = "legacy"
		id.ManifestError = "unable to read release manifest"
		return id
	}
	var m releaseManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		id.InstallMode = "legacy"
		id.ManifestError = "invalid release manifest"
		return id
	}
	if m.SchemaVersion != "1" {
		id.InstallMode = "legacy"
		id.ManifestError = "unsupported release manifest schema"
		return id
	}

	id.ManifestSchemaVersion = m.SchemaVersion
	id.ProductVersion = m.ProductVersion
	id.CommitSHA = m.CommitSHA
	id.OS = m.OS
	id.Arch = m.Arch
	id.NodeRequirement = m.RuntimeRequirements.Node
	if id.NodeRequirement != "" {
		supported := nodeRequirementSupported(id.NodeRequirement)
		id.NodeRequirementSupported = &supported
	}
	consistent := releaseComponentsConsistent(&m)
	id.ComponentsConsistent = &consistent
	if id.InstallMode != "package" {
		id.InstallMode = "archive"
	}

	if id.NodeVersion != "" && id.NodeRequirement != "" && id.NodeRequirementSupported != nil && *id.NodeRequirementSupported {
		sat := nodeSatisfiesRequirement(id.NodeVersion, id.NodeRequirement)
		id.NodeSatisfied = &sat
	}
	if withIntegrity {
		id.IntegrityResult = verifyInstalledFiles(releaseDir, &m)
	}
	return id
}

// probeNodeVersion returns the installed Node.js version string (e.g. "v22.5.0")
// or "" when node is not on PATH. The probe is time-bounded because identity
// loading also runs on routine commands (version --json, doctor); a hung or
// shimmed node on PATH must not hang them.
func probeNodeVersion() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "node", "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// nodeSatisfiesRequirement performs a simple ">=X.Y.Z" check against a Node
// version string, comparing dot-separated numeric components (missing
// components count as zero). It handles the >=N syntax shipped in release
// manifests without importing a semver library. Unsupported requirement
// forms report false; callers check nodeRequirementSupported separately.
func nodeSatisfiesRequirement(nodeVersion, requirement string) bool {
	req := strings.TrimSpace(requirement)
	if !strings.HasPrefix(req, ">=") {
		return false
	}
	want := parseVersionParts(strings.TrimPrefix(req, ">="))
	got := parseVersionParts(nodeVersionCore(nodeVersion))
	if want == nil || got == nil {
		return false
	}
	for i := 0; i < len(want) || i < len(got); i++ {
		var w, g int
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if g != w {
			return g > w
		}
	}
	return true
}

// parseVersionParts splits a dotted numeric version into its components, or
// returns nil when any component is empty or non-numeric.
func parseVersionParts(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ".")
	out := make([]int, len(parts))
	for i, part := range parts {
		if part == "" {
			return nil
		}
		n := 0
		for _, r := range part {
			if r < '0' || r > '9' {
				return nil
			}
			if n > (int(^uint(0)>>1)-int(r-'0'))/10 {
				return nil
			}
			n = n*10 + int(r-'0')
		}
		out[i] = n
	}
	return out
}

func nodeVersionCore(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	v = strings.TrimPrefix(v, "V")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	return v
}

func nodeRequirementSupported(requirement string) bool {
	req := strings.TrimSpace(requirement)
	if !strings.HasPrefix(req, ">=") || strings.ContainsAny(req[2:], "-+") {
		return false
	}
	return parseVersionParts(strings.TrimPrefix(req, ">=")) != nil
}

// releaseComponentsConsistent confirms each manifest component category lists
// exactly the shipped files that belong to it. Checksums and symlink targets
// must match the file inventory. Component versions are not compared with the
// product version; those namespaces stay independent.
func releaseComponentsConsistent(m *releaseManifest) bool {
	if m == nil || len(m.fileMap()) != len(m.Files) {
		return false
	}
	files := m.fileMap()
	for _, class := range releaseComponentClasses {
		raw, ok := m.Components[class.key]
		if !ok {
			return false
		}
		var entries []componentInventoryEntry
		if json.Unmarshal(raw, &entries) != nil {
			return false
		}
		seen := make(map[string]bool, len(entries))
		expected := 0
		for path, file := range files {
			if !class.match(path) {
				continue
			}
			expected++
			if !seenComponentMatch(entries, seen, file) {
				return false
			}
		}
		if len(entries) != expected || len(seen) != expected {
			return false
		}
	}
	return true
}

type componentInventoryEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Type   string `json:"type"`
	Target string `json:"target"`
}

type releaseComponentClass struct {
	key   string
	match func(string) bool
}

var releaseComponentClasses = []releaseComponentClass{
	{"cli", func(p string) bool { return strings.HasPrefix(p, "bin/") }},
	{"mcp", func(p string) bool { return p == "bin/muxlio-mcp" }},
	{"adapters", func(p string) bool { return strings.HasPrefix(p, releaseAdapterDir+"/") }},
	{"compiler", func(p string) bool { return strings.HasPrefix(p, "share/muxlio/compiler/") }},
	{"ui", func(p string) bool { return strings.HasPrefix(p, "share/muxlio/ui/") }},
	{"skills", func(p string) bool {
		return strings.HasPrefix(p, "share/muxlio/skills/") || strings.HasPrefix(p, "skills/")
	}},
	{"templates", func(p string) bool { return strings.HasPrefix(p, "share/muxlio/templates/") }},
	{"license", func(p string) bool { return p == "share/muxlio/LICENSE" }},
	{"other", releasePathIsOtherComponent},
}

func releasePathIsOtherComponent(p string) bool {
	return !strings.HasPrefix(p, "bin/") &&
		!strings.HasPrefix(p, releaseAdapterDir+"/") &&
		!strings.HasPrefix(p, "share/muxlio/compiler/") &&
		!strings.HasPrefix(p, "share/muxlio/ui/") &&
		!strings.HasPrefix(p, "share/muxlio/skills/") &&
		!strings.HasPrefix(p, "skills/") &&
		!strings.HasPrefix(p, "share/muxlio/templates/") &&
		p != "share/muxlio/LICENSE"
}

func seenComponentMatch(entries []componentInventoryEntry, seen map[string]bool, file releaseManifestFile) bool {
	for _, entry := range entries {
		if entry.Path != file.Path || seen[entry.Path] {
			continue
		}
		if !componentEntryMatches(file, entry) {
			return false
		}
		seen[entry.Path] = true
		return true
	}
	return false
}

func componentEntryMatches(file releaseManifestFile, entry componentInventoryEntry) bool {
	if file.Type == "symlink" || entry.Type == "symlink" {
		return file.Type == "symlink" && entry.Type == "symlink" && entry.Target == file.Target && entry.SHA256 == ""
	}
	if entry.Target != "" || (entry.Type != "" && entry.Type != "file" && entry.Type != file.Type) {
		return false
	}
	return strings.EqualFold(entry.SHA256, file.SHA256)
}

// verifyInstalledFiles walks the files declared in the manifest and verifies
// their checksums against the installed tree. It skips user-installed adapters
// (executables in the adapters directory that are not listed in the manifest).
// It never reads outside the active release directory.
//
// Mixed-version detection: for executable files whose Mode includes the execute
// bit (or whose path is in bin/ or the adapters directory), if a version flag
// is available the binary's self-reported version is compared against the
// manifest's productVersion. Files that disagree are listed in MixedVersionFiles.
func verifyInstalledFiles(releaseDir string, m *releaseManifest) *releaseIntegrityResult {
	result := &releaseIntegrityResult{OK: true}
	for _, entry := range m.Files {
		// The env and version files at the release root are regenerated by
		// the installer for the target prefix (environment script and
		// updated= timestamp); they are installer-owned metadata, not
		// shipped files, so a checksum mismatch there is not corruption.
		if entry.Path == "env" || entry.Path == "version" {
			continue
		}
		if !validArchiveRelPath(entry.Path) || archivePathIsMutable(entry.Path) || !safeDeclaredSymlink(entry) {
			result.OK = false
			result.CorruptFiles = append(result.CorruptFiles, sanitizeDiag(entry.Path))
			continue
		}
		absPath, kind := inspectReleasePath(releaseDir, entry.Path)
		switch kind {
		case releasePathMissing:
			result.OK = false
			result.MissingFiles = append(result.MissingFiles, entry.Path)
			continue
		case releasePathOther:
			result.OK = false
			result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			continue
		}
		if entry.Type == "symlink" {
			if kind != releasePathSymlink {
				result.OK = false
				result.CorruptFiles = append(result.CorruptFiles, entry.Path)
				continue
			}
			target, err := os.Readlink(absPath)
			if err != nil || target != entry.Target {
				result.OK = false
				result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			}
			continue
		}
		if kind == releasePathSymlink {
			// A shipped regular file replaced by a symlink is corrupt. Do not
			// follow it: the target may be user data, a FIFO, or another release.
			result.OK = false
			result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			continue
		}
		info, err := os.Lstat(absPath)
		if err != nil || !info.Mode().IsRegular() {
			result.OK = false
			result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			continue
		}
		// A different length cannot have the declared checksum. Skip the read
		// so a replaced huge file cannot stall an explicit integrity check.
		if entry.Size > 0 && info.Size() != entry.Size {
			result.OK = false
			result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			continue
		}
		actual, err := hashRegularFile(absPath)
		if err != nil {
			result.OK = false
			if os.IsNotExist(err) {
				result.MissingFiles = append(result.MissingFiles, entry.Path)
			} else {
				result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			}
			continue
		}
		if !strings.EqualFold(actual, entry.SHA256) {
			result.OK = false
			result.CorruptFiles = append(result.CorruptFiles, entry.Path)
			result.CheckedCount++
			continue
		}
		result.CheckedCount++

		// Mixed-version check: probe executables in bin/ and the adapters
		// directory for their self-reported version. This catches a release
		// tree where some binaries are from a different version — e.g. a
		// partially-interrupted upgrade that did not flip the pointer atomically.
		if m.ProductVersion != "" && isVersionedExecutablePath(entry.Path, entry.Mode) {
			if mixed := checkBinaryVersion(absPath, m.ProductVersion); mixed {
				result.OK = false
				result.MixedVersionFiles = append(result.MixedVersionFiles, entry.Path)
			}
		}
	}
	return result
}

type releasePathKind int

const (
	releasePathMissing releasePathKind = iota
	releasePathRegular
	releasePathSymlink
	releasePathOther
)

// inspectReleasePath walks rel under root without following symlinks. A symlink
// parent, a path that leaves root, or a non-file leaf is not opened.
func inspectReleasePath(root, rel string) (string, releasePathKind) {
	current := root
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return current, releasePathMissing
			}
			return current, releasePathOther
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if i == len(parts)-1 {
				return current, releasePathSymlink
			}
			return current, releasePathOther
		}
		if i == len(parts)-1 {
			if info.Mode().IsRegular() {
				return current, releasePathRegular
			}
			return current, releasePathOther
		}
		if !info.IsDir() {
			return current, releasePathOther
		}
	}
	return current, releasePathOther
}

func safeDeclaredSymlink(entry releaseManifestFile) bool {
	if entry.Type != "symlink" {
		return true
	}
	target := entry.Target
	if target == "" || filepath.IsAbs(target) || strings.Contains(target, "\\") || strings.Contains(target, "\x00") {
		return false
	}
	resolved := path.Clean(path.Join(path.Dir(entry.Path), target))
	return resolved != ".." && !strings.HasPrefix(resolved, "../")
}

func hashRegularFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|openNonblockNoFollow, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sanitizeDiag(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, s)
}

// isVersionedExecutablePath returns true for paths that carry a version flag:
// binaries in bin/ and adapter binaries (not .json adapter descriptors). The
// execute bit itself is checked against the filesystem in checkBinaryVersion,
// so the manifest mode string is not needed here.
func isVersionedExecutablePath(relPath, _ string) bool {
	return strings.HasPrefix(relPath, "bin/") ||
		(strings.HasPrefix(relPath, releaseAdapterDir+"/") && !strings.HasSuffix(relPath, ".json"))
}

// checkBinaryVersion runs the binary with its version flag and returns true
// when the binary is reachable but reports a different product version.
// A binary that refuses to run, times out, or cannot be parsed is not flagged
// as mixed-version; only a confirmed mismatch is reported.
//
// The flag is selected per binary, mirroring validateRelease: the muxlio CLI
// answers "version", muxlio-mcp answers "--version", and adapter binaries
// answer "--muxlio-release-version". Probing every binary with every flag is
// wrong: adapters treat an unknown argument as a request read and exit 0 with
// a JSON error on stdout, which would be misread as a version mismatch.
func checkBinaryVersion(binaryPath, expectedVersion string) bool {
	info, err := os.Stat(binaryPath)
	if err != nil || info.Mode()&0111 == 0 {
		return false // not executable; skip
	}
	var args []string
	switch filepath.Base(binaryPath) {
	case "muxlio":
		args = []string{"version"} // "muxlio <ver> (Plan IR v1.0)"
	case "muxlio-mcp":
		args = []string{"--version"}
	default: // adapter binaries
		args = []string{"--muxlio-release-version"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binaryPath, args...).Output()
	if err != nil {
		return false // could not determine version; do not flag
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return false
	}
	// Accept any output that contains the expected version string.
	for _, field := range strings.Fields(line) {
		if strings.Trim(field, "()[],:;") == expectedVersion {
			return false // version matches
		}
	}
	return true // binary responded with a different version
}

// releaseIdentityDoctorChecks builds doctor checks from the installed identity.
// withIntegrity triggers the full checksum walk; it is only enabled from the
// doctor command to avoid slowing down every command.
func releaseIdentityDoctorChecks(withIntegrity bool) []doctorCheck {
	return doctorChecksForIdentity(loadInstalledIdentity(withIntegrity), withIntegrity)
}

func doctorChecksForIdentity(id releaseIdentity, withIntegrity bool) []doctorCheck {
	var checks []doctorCheck

	// 1. Product version and commit identity.
	switch id.InstallMode {
	case "archive":
		checks = append(checks, doctorCheck{
			Name:    "Release identity",
			Passed:  id.ProductVersion == CurrentVersion,
			Message: releaseIdentityMessage(id, "installed at "+id.Prefix),
			Fix:     releaseIdentityFix(id),
		})
	case "source":
		checks = append(checks, doctorCheck{
			Name:    "Release identity",
			Passed:  true,
			Message: fmt.Sprintf("version %s built from source (no release manifest; HEAD install)", id.ProductVersion),
		})
	case "legacy":
		reason := id.ManifestError
		if reason == "" {
			reason = "unreadable release manifest"
		}
		checks = append(checks, doctorCheck{
			Name:    "Release identity",
			Passed:  false,
			Message: fmt.Sprintf("version %s: %s", id.ProductVersion, sanitizeDiag(reason)),
			Fix:     "Reinstall from a verified release archive",
		})
	case "package":
		detail := "package-managed installation at " + id.Prefix
		if id.ManifestSchemaVersion == "" && id.ManifestError != "" {
			detail += " (" + id.ManifestError + ")"
		}
		passed := id.ManifestSchemaVersion == "" || id.ProductVersion == CurrentVersion
		checks = append(checks, doctorCheck{
			Name:    "Release identity",
			Passed:  passed,
			Message: releaseIdentityMessage(id, detail),
			Fix:     releaseIdentityFix(id),
		})
	default:
		checks = append(checks, doctorCheck{
			Name:    "Release identity",
			Passed:  true,
			Message: fmt.Sprintf("version %s", id.ProductVersion),
		})
	}
	if id.ManifestSchemaVersion != "" && (id.OS != runtime.GOOS || id.Arch != runtime.GOARCH) {
		checks = append(checks, doctorCheck{
			Name:    "Release platform",
			Passed:  false,
			Message: fmt.Sprintf("manifest declares %s/%s but this process is %s/%s", id.OS, id.Arch, runtime.GOOS, runtime.GOARCH),
			Fix:     "Install the archive built for this OS and architecture",
		})
	}

	// 2. Node.js requirement check.
	if id.NodeRequirement != "" {
		if id.NodeRequirementSupported == nil || !*id.NodeRequirementSupported {
			checks = append(checks, doctorCheck{Name: "Node.js requirement", Passed: false, Message: fmt.Sprintf("unsupported Node.js requirement in release manifest: %s", id.NodeRequirement), Fix: "Install a release with a supported Node requirement declaration"})
		} else if id.NodeVersion == "" {
			checks = append(checks, doctorCheck{
				Name:    "Node.js requirement",
				Passed:  false,
				Message: fmt.Sprintf("manifest requires Node %s but node is not on PATH", id.NodeRequirement),
				Fix:     "Install Node.js to satisfy the runtime requirement for TypeScript workflow compilation",
			})
		} else if id.NodeSatisfied != nil && !*id.NodeSatisfied {
			checks = append(checks, doctorCheck{
				Name:    "Node.js requirement",
				Passed:  false,
				Message: fmt.Sprintf("manifest requires Node %s but installed version is %s", id.NodeRequirement, id.NodeVersion),
				Fix:     fmt.Sprintf("Upgrade Node.js to satisfy Node %s", id.NodeRequirement),
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:    "Node.js requirement",
				Passed:  true,
				Message: fmt.Sprintf("Node %s satisfies manifest requirement %s", id.NodeVersion, id.NodeRequirement),
			})
		}
	}
	if id.ComponentsConsistent != nil && !*id.ComponentsConsistent {
		checks = append(checks, doctorCheck{Name: "Bundled component inventory", Passed: false, Message: "manifest component entries do not match the shipped-file inventory", Fix: "Reinstall from a verified release archive"})
	}

	// 3. Integrity check (only when withIntegrity is true).
	if withIntegrity && id.IntegrityResult == nil {
		switch id.InstallMode {
		case "source":
			checks = append(checks, doctorCheck{
				Name:    "Shipped-file integrity",
				Passed:  true,
				Message: "skipped: source install has no release manifest",
			})
		case "package":
			checks = append(checks, doctorCheck{
				Name:    "Shipped-file integrity",
				Passed:  false,
				Message: "unavailable: package installation has no release manifest",
				Fix:     "Use a manifest-bearing archive install for checksum verification; package-managed prefixes are not rewritten by scripts/install-archive.sh",
			})
		default:
			reason := id.ManifestError
			if reason == "" {
				reason = "no release manifest is installed"
			}
			checks = append(checks, doctorCheck{
				Name:    "Shipped-file integrity",
				Passed:  false,
				Message: "unavailable: " + sanitizeDiag(reason),
				Fix:     "Reinstall from a verified release archive",
			})
		}
	}
	if withIntegrity && id.IntegrityResult != nil {
		r := id.IntegrityResult
		if r.OK {
			checks = append(checks, doctorCheck{
				Name:    "Shipped-file integrity",
				Passed:  true,
				Message: fmt.Sprintf("manifest-declared files and symlink targets verified (%d file checksums)", r.CheckedCount),
			})
		} else {
			var parts []string
			if len(r.MissingFiles) > 0 {
				parts = append(parts, fmt.Sprintf("%d missing", len(r.MissingFiles)))
			}
			if len(r.CorruptFiles) > 0 {
				parts = append(parts, fmt.Sprintf("%d corrupt", len(r.CorruptFiles)))
			}
			if len(r.MixedVersionFiles) > 0 {
				parts = append(parts, fmt.Sprintf("%d mixed-version", len(r.MixedVersionFiles)))
			}
			msg := strings.Join(parts, ", ") + " files in release"
			details := append(append([]string{}, r.MissingFiles...), r.CorruptFiles...)
			details = append(details, r.MixedVersionFiles...)
			if len(details) > 0 && len(details) <= 5 {
				for i, detail := range details {
					details[i] = sanitizeDiag(detail)
				}
				msg += ": " + strings.Join(details, ", ")
			}
			checks = append(checks, doctorCheck{
				Name:    "Shipped-file integrity",
				Passed:  false,
				Message: msg,
				Fix:     "Re-install this release with scripts/install-archive.sh or brew reinstall",
			})
		}
	}

	return checks
}

func releaseIdentityMessage(id releaseIdentity, where string) string {
	if id.ManifestSchemaVersion == "" {
		return sanitizeDiag(fmt.Sprintf("version %s %s", id.ProductVersion, where))
	}
	msg := fmt.Sprintf("version %s commit %s (%s/%s) %s [manifest schema v%s]", id.ProductVersion, shortCommit(id.CommitSHA), id.OS, id.Arch, where, id.ManifestSchemaVersion)
	if id.ProductVersion != CurrentVersion {
		msg += fmt.Sprintf("; running binary reports %s", CurrentVersion)
	}
	return sanitizeDiag(msg)
}

func releaseIdentityFix(id releaseIdentity) string {
	if id.ManifestSchemaVersion != "" && id.ProductVersion != CurrentVersion {
		return "Reinstall from a verified release archive so the running binary matches the manifest"
	}
	return ""
}

func shortCommit(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
