#!/usr/bin/env bash
# Verify a Muxlio release archive by extracting it into a directory whose
# path differs from the build prefix, including paths containing spaces.
#
# Usage:
#   scripts/verify-package.sh <archive> <manifest>
#
#   <archive>  - path to muxlio_<version>_<os>_<arch>.tar.gz
#   <manifest> - path to muxlio_<version>_<os>_<arch>.manifest.json
#
# The archive is extracted into a temporary directory with spaces in the path
# to verify relocatability. The script then:
#   1. Verifies the manifest schema and required fields
#   2. Verifies checksums of all shipped files against the manifest
#   3. Verifies no manifest-listed file is missing
#   4. Verifies no files outside the manifest are present (no extras)
#   5. Verifies the CLI binary runs and reports a version
#   6. Verifies no absolute paths or unsafe symlinks
#   7. Verifies the archive SHA-256 matches the .sha256 file if present
set -euo pipefail

if [[ $# -lt 2 ]]; then
  echo "Usage: scripts/verify-package.sh <archive> <manifest>" >&2
  exit 2
fi

archive="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
manifest_file="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"

if [[ ! -f "$archive" || ! -f "$manifest_file" ]]; then
  echo "Archive and manifest must both exist" >&2
  exit 1
fi

for tool in tar node shasum; do
  if ! command -v "$tool" &>/dev/null; then
    echo "Required tool not found: $tool" >&2
    exit 1
  fi
done

# Validate archive member names before extraction. GNU tar rejects many unsafe
# names while extracting, but relying on extraction behavior can still permit
# paths to escape on other tar implementations.
node -e '
const { spawnSync } = require("child_process");
const path = require("path");
const archive = process.argv[1];
const expectedRoot = require("path").basename(archive, ".tar.gz");
const result = spawnSync("tar", ["tzf", archive], { encoding: "utf8" });
if (result.status !== 0) { console.error(result.stderr || "Unable to list archive"); process.exit(1); }
for (const raw of result.stdout.split("\n")) {
  if (!raw) continue;
  const member = raw.replace(/\/$/, "");
  if (member.startsWith("/") || member.split("/").some(part => part === ".." || part === ".") || path.posix.isAbsolute(member)) {
    console.error("Unsafe archive path: " + raw); process.exit(1);
  }
  if (member !== expectedRoot && !member.startsWith(expectedRoot + "/")) {
    console.error("Unexpected path outside archive root " + expectedRoot + ": " + raw); process.exit(1);
  }
}
' "$archive"

# Create extraction root with spaces in the path
tmp_root="$(mktemp -d -t "muxlio pkg test XXXXXX")"
trap 'rm -rf -- "$tmp_root"' EXIT

# Extract into a directory with spaces
extract_dir="$tmp_root/installed product dir"
mkdir -p "$extract_dir"

echo "Extracting archive to path with spaces: $extract_dir" >&2
tar xzf "$archive" -C "$extract_dir"

# Find the versioned root dir inside the extraction
archive_base="$(basename "$archive" .tar.gz)"
extracted_root="$extract_dir/$archive_base"

if [[ ! -d "$extracted_root" ]]; then
  echo "Archive does not contain expected root directory: $archive_base" >&2
  echo "Contents: $(ls "$extract_dir")" >&2
  exit 1
fi

echo "Archive extracted to: $extracted_root" >&2

# ── 1. Parse and validate manifest schema ────────────────────────────────────

node -e "
const fs = require('fs');
const manifestPath = process.argv[1];
let manifest;
try {
  manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
} catch (e) {
  console.error('Failed to parse manifest JSON: ' + e.message);
  process.exit(1);
}

const required = ['schemaVersion', 'productVersion', 'commitSha', 'os', 'arch', 'runtimeRequirements', 'components', 'files'];
for (const field of required) {
  if (manifest[field] === undefined || manifest[field] === null) {
    console.error('Manifest missing required field: ' + field);
    process.exit(1);
  }
}

if (manifest.schemaVersion !== '1') {
  console.error('Unsupported manifest schemaVersion: ' + manifest.schemaVersion);
  process.exit(1);
}

// Validate commit SHA format
if (!/^[0-9a-f]{40}$/.test(manifest.commitSha)) {
  console.error('Manifest commitSha is not a valid 40-char hex SHA: ' + manifest.commitSha);
  process.exit(1);
}

// Validate OS/arch
const validTargets = ['darwin/arm64', 'darwin/amd64', 'linux/arm64', 'linux/amd64'];
if (!validTargets.includes(manifest.os + '/' + manifest.arch)) {
  console.error('Manifest has invalid os/arch: ' + manifest.os + '/' + manifest.arch);
  process.exit(1);
}

// Validate runtimeRequirements
if (!manifest.runtimeRequirements.node) {
  console.error('Manifest runtimeRequirements.node is missing');
  process.exit(1);
}

// Validate components structure
const componentKeys = ['cli', 'adapters', 'compiler', 'ui', 'skills', 'templates', 'license'];
for (const key of componentKeys) {
  if (!Array.isArray(manifest.components[key])) {
    console.error('Manifest components.' + key + ' is not an array');
    process.exit(1);
  }
}

// Validate files array
if (!Array.isArray(manifest.files) || manifest.files.length === 0) {
  console.error('Manifest files array is empty or missing');
  process.exit(1);
}

// Validate each file entry has required fields
for (const f of manifest.files) {
  if (!f.path) { console.error('File entry missing path'); process.exit(1); }
  if (f.type === 'symlink') {
    if (!f.target) { console.error('Symlink entry missing target: ' + f.path); process.exit(1); }
  } else {
    if (!f.sha256 || !/^[0-9a-f]{64}$/.test(f.sha256)) {
      console.error('File entry missing or invalid sha256: ' + f.path);
      process.exit(1);
    }
  }
  // Reject unsafe paths (charCode 92 = backslash, avoids quoting in shell -e context)
  if (typeof f.path !== 'string' || f.path.indexOf(String.fromCharCode(92)) >= 0 || f.path.split('/').some(part => !part || part === '.' || part === '..') || f.path.startsWith('/')) {
    console.error('Unsafe path in manifest: ' + f.path);
    process.exit(1);
  }
  const resolvedTarget = typeof f.target === 'string' ? require('path').posix.normalize(require('path').posix.join(require('path').posix.dirname(f.path), f.target)) : '';
  if (f.type === 'symlink' && (typeof f.target !== 'string' || f.target.indexOf(String.fromCharCode(92)) >= 0 || require('path').posix.isAbsolute(f.target) || resolvedTarget === '..' || resolvedTarget.startsWith('../'))) {
    console.error('Unsafe symlink target in manifest: ' + f.path + ' -> ' + f.target);
    process.exit(1);
  }
}

console.log('Manifest schema valid: ' + manifest.files.length + ' entries, schemaVersion=' + manifest.schemaVersion + ', productVersion=' + manifest.productVersion + ', os=' + manifest.os + '/' + manifest.arch);
" "$manifest_file"

# ── 2 & 3 & 4. Verify checksums and check for missing/extra files ────────────

node -e "
const path = require('path');
const fs = require('fs');
const crypto = require('crypto');

const extractedRoot = process.argv[1];
const manifestPath = process.argv[2];

const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));

function sha256file(filePath) {
  return new Promise((resolve, reject) => {
    const hash = crypto.createHash('sha256');
    const stream = fs.createReadStream(filePath);
    stream.on('data', d => hash.update(d));
    stream.on('end', () => resolve(hash.digest('hex')));
    stream.on('error', reject);
  });
}

function collectActualFiles(dir, baseDir) {
  const results = new Set();
  const entries = fs.readdirSync(dir, { withFileTypes: true });
  for (const entry of entries) {
    const full = path.join(dir, entry.name);
    const rel = path.relative(baseDir, full);
    if (entry.isDirectory()) {
      for (const sub of collectActualFiles(full, baseDir)) results.add(sub);
    } else {
      results.add(rel);
    }
  }
  return results;
}

(async () => {
  const manifestFiles = new Map(manifest.files.map(f => [f.path, f]));
  // Component inventories are part of the release contract. Require each
  // category to describe exactly its corresponding files, including hashes
  // and symlink targets, so a valid file list cannot hide a stale inventory.
  const componentPrefixes = {
    cli: f => f.path.startsWith('bin/'),
    mcp: f => f.path === 'bin/muxlio-mcp',
    adapters: f => f.path.startsWith('libexec/muxlio/adapters/'),
    compiler: f => f.path.startsWith('share/muxlio/compiler/'),
    ui: f => f.path.startsWith('share/muxlio/ui/'),
    skills: f => f.path.startsWith('share/muxlio/skills/') || f.path.startsWith('skills/'),
    templates: f => f.path.startsWith('share/muxlio/templates/'),
    license: f => f.path === 'share/muxlio/LICENSE',
    other: f => !f.path.startsWith('bin/') &&
      !f.path.startsWith('libexec/muxlio/adapters/') &&
      !f.path.startsWith('share/muxlio/compiler/') &&
      !f.path.startsWith('share/muxlio/ui/') &&
      !f.path.startsWith('share/muxlio/skills/') &&
      !f.path.startsWith('skills/') &&
      !f.path.startsWith('share/muxlio/templates/') &&
      f.path !== 'share/muxlio/LICENSE',
  };
  function inventoryEntry(f) {
    return f.type === 'symlink'
      ? { path: f.path, type: 'symlink', target: f.target }
      : { path: f.path, sha256: f.sha256 };
  }
  for (const [component, belongs] of Object.entries(componentPrefixes)) {
    const expected = manifest.files.filter(belongs).map(inventoryEntry).sort((a, b) => a.path.localeCompare(b.path));
    const actualRaw = manifest.components[component];
    if (!Array.isArray(actualRaw)) {
      console.error('Manifest components.' + component + ' is not an array');
      process.exit(1);
    }
    const actual = actualRaw.slice().sort((a, b) => String(a.path).localeCompare(String(b.path)));
    if (JSON.stringify(actual) !== JSON.stringify(expected)) {
      console.error('Component inventory mismatch: components.' + component);
      process.exit(1);
    }
  }
  const actualFiles = collectActualFiles(extractedRoot, extractedRoot);

  let errors = 0;

  // Check for missing files
  for (const [relPath, entry] of manifestFiles) {
    const fullPath = path.join(extractedRoot, relPath);
    if (!fs.existsSync(fullPath)) {
      console.error('Missing file listed in manifest: ' + relPath);
      errors++;
    }
  }

  // Check for extra files not in manifest
  for (const actual of actualFiles) {
    if (!manifestFiles.has(actual)) {
      console.error('Extra file not in manifest: ' + actual);
      errors++;
    }
  }

  // Verify checksums
  let checked = 0;
  for (const [relPath, entry] of manifestFiles) {
    const fullPath = path.join(extractedRoot, relPath);
    if (entry.type === 'symlink') {
      const target = fs.readlinkSync(fullPath);
      if (target !== entry.target) {
        console.error('Symlink target mismatch for ' + relPath + ': expected ' + entry.target + ', got ' + target);
        errors++;
      }
    } else {
      if (!fs.existsSync(fullPath)) continue; // already reported above
      const actual = await sha256file(fullPath);
      if (actual !== entry.sha256) {
        console.error('Checksum mismatch for ' + relPath + ': expected ' + entry.sha256 + ', got ' + actual);
        errors++;
      } else {
        checked++;
      }
    }
  }

  if (errors > 0) {
    console.error(errors + ' verification error(s) found');
    process.exit(1);
  }
  console.log('File verification passed: ' + checked + ' checksums verified, ' + (manifestFiles.size - checked) + ' symlinks verified');
})().catch(e => { console.error(e.message); process.exit(1); });
" "$extracted_root" "$manifest_file"

# ── 5. Verify CLI binary runs and reports a version ──────────────────────────

echo "Verifying CLI binary executes from relocated path..." >&2

cli_binary="$extracted_root/bin/muxlio"
if [[ ! -x "$cli_binary" ]]; then
  echo "CLI binary is not executable: $cli_binary" >&2
  exit 1
fi

cli_version="$("$cli_binary" version 2>/dev/null || echo "")"
if [[ -z "$cli_version" ]]; then
  echo "CLI binary did not output a version string" >&2
  exit 1
fi

manifest_version="$(node -e "process.stdout.write(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).productVersion)" "$manifest_file")"
if ! echo "$cli_version" | grep -qF "$manifest_version"; then
  echo "CLI version output ($cli_version) does not contain manifest productVersion ($manifest_version)" >&2
  exit 1
fi
echo "CLI version: $cli_version" >&2

# ── 6. Verify no unsafe symlinks in extracted content ────────────────────────

unsafe_symlink_check() {
  local root="$1"
  local found=""
  while IFS= read -r symlink; do
    local tgt
    tgt="$(readlink "$symlink")"
    case "$tgt" in
      /*)    found="${found}absolute symlink: $symlink -> $tgt\n" ;;
      *../*) found="${found}traversal symlink: $symlink -> $tgt\n" ;;
      ../*)  found="${found}traversal symlink: $symlink -> $tgt\n" ;;
    esac
  done < <(find "$root" -type l)
  printf '%s' "$found"
}

unsafe="$(unsafe_symlink_check "$extracted_root")"
if [[ -n "$unsafe" ]]; then
  echo "Unsafe symlinks found in extracted archive:" >&2
  printf '%b\n' "$unsafe" >&2
  exit 1
fi

# ── 7. Verify archive SHA-256 against .sha256 file if present ────────────────

checksum_file="${archive}.sha256"
if [[ -f "$checksum_file" ]]; then
  expected_sha="$(awk '{print $1}' "$checksum_file")"
  actual_sha="$(shasum -a 256 "$archive" | awk '{print $1}')"
  if [[ "$expected_sha" != "$actual_sha" ]]; then
    echo "Archive checksum mismatch:" >&2
    echo "  Expected: $expected_sha" >&2
    echo "  Actual:   $actual_sha" >&2
    exit 1
  fi
  echo "Archive SHA-256 verified: $actual_sha" >&2
else
  echo "No .sha256 file found alongside archive; skipping archive checksum verification" >&2
fi

echo ""
echo "Package verification passed for: $(basename "$archive")"
