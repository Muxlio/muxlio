#!/usr/bin/env bash
# Produce a relocatable platform-specific Muxlio release archive.
#
# Usage:
#   scripts/package-release.sh <checkout> <output_dir> <commit_sha> <os> <arch>
#
#   <checkout>   - absolute path to a clean Muxlio source checkout
#   <output_dir> - absolute path where the archive and checksums are written
#   <commit_sha> - explicit candidate commit identity (40-char hex SHA)
#   <os>         - target OS:   darwin | linux
#   <arch>       - target arch: arm64  | amd64
#
# The script builds natively and therefore <os>/<arch> must match the host.
# It calls scripts/build-release.sh from <checkout> to perform the product
# build, then packages the resulting "package" layout into an archive.
#
# Output:
#   <output_dir>/muxlio_<version>_<os>_<arch>.tar.gz
#   <output_dir>/muxlio_<version>_<os>_<arch>.tar.gz.sha256
#   <output_dir>/muxlio_<version>_<os>_<arch>.manifest.json
set -euo pipefail

# ── Argument validation ──────────────────────────────────────────────────────

if [[ $# -ne 5 ]]; then
  echo "Usage: scripts/package-release.sh <checkout> <output_dir> <commit_sha> <os> <arch>" >&2
  exit 2
fi

checkout="${1}"
output_dir="${2}"
commit_sha="${3}"
target_os="${4}"
target_arch="${5}"

# Require absolute paths
case "$checkout"   in /*) ;; *) echo "checkout must be an absolute path" >&2; exit 2 ;; esac
case "$output_dir" in /*) ;; *) echo "output_dir must be an absolute path" >&2; exit 2 ;; esac

# Validate commit SHA (40 hex chars)
if ! [[ "$commit_sha" =~ ^[0-9a-f]{40}$ ]]; then
  echo "commit_sha must be a 40-character lowercase hex SHA, got: $commit_sha" >&2
  exit 2
fi

# Validate OS/arch combination
case "${target_os}/${target_arch}" in
  darwin/arm64|darwin/amd64|linux/arm64|linux/amd64) ;;
  *)
    echo "Unsupported OS/arch: ${target_os}/${target_arch}" >&2
    echo "Supported: darwin/arm64, darwin/amd64, linux/arm64, linux/amd64" >&2
    exit 2
    ;;
esac

# ── Prerequisite checks ──────────────────────────────────────────────────────

# Verify checkout exists
if [[ ! -f "$checkout/VERSION" ]]; then
  echo "No VERSION found in checkout: $checkout" >&2
  exit 1
fi

if ! command -v git &>/dev/null; then
  echo "Required tool not found: git (needed to verify the clean checkout and candidate SHA)" >&2
  exit 1
fi
if [[ -n "$(git -C "$checkout" status --porcelain --untracked-files=normal)" ]]; then
  echo "Checkout must be clean: $checkout" >&2
  exit 1
fi
head_sha="$(git -C "$checkout" rev-parse HEAD)"
if [[ "$head_sha" != "$commit_sha" ]]; then
  echo "Candidate commit SHA does not match checkout HEAD ($head_sha)" >&2
  exit 1
fi

# Verify native build matches target platform
host_os="$(uname -s | tr '[:upper:]' '[:lower:]')"
host_arch_raw="$(uname -m)"
case "$host_arch_raw" in
  x86_64)  host_arch="amd64" ;;
  arm64|aarch64) host_arch="arm64" ;;
  *) host_arch="$host_arch_raw" ;;
esac

if [[ "$host_os" != "$target_os" || "$host_arch" != "$target_arch" ]]; then
  echo "Native build mismatch: host is ${host_os}/${host_arch}, target is ${target_os}/${target_arch}" >&2
  echo "Cross-compilation is not supported; run on a matching host." >&2
  exit 1
fi

# Check required tools
for tool in go node npm tar shasum; do
  if ! command -v "$tool" &>/dev/null; then
    echo "Required tool not found: $tool" >&2
    exit 1
  fi
done

# Pin toolchain versions for reproducibility
min_go_major=1; min_go_minor=26
go_version_raw="$(go version | grep -oE '[0-9]+\.[0-9]+' | head -1)"
go_major="${go_version_raw%%.*}"
go_minor="${go_version_raw#*.}"
if (( go_major < min_go_major || (go_major == min_go_major && go_minor < min_go_minor) )); then
  echo "Go >= ${min_go_major}.${min_go_minor} required, found: $(go version)" >&2
  exit 1
fi

min_node_major=20
node_major="$(node -e 'console.log(process.version.match(/^v(\d+)/)[1])')"
if (( node_major < min_node_major )); then
  echo "Node.js >= ${min_node_major} required, found: $(node --version)" >&2
  exit 1
fi

# ── Read version from checkout ───────────────────────────────────────────────

source "$checkout/scripts/version.sh"
version="$(read_product_version "$checkout")"

archive_name="muxlio_${version}_${target_os}_${target_arch}.tar.gz"
manifest_name="muxlio_${version}_${target_os}_${target_arch}.manifest.json"
checksum_name="${archive_name}.sha256"

echo "Packaging Muxlio ${version} for ${target_os}/${target_arch} (commit ${commit_sha})" >&2
echo "  Checkout:   $checkout" >&2
echo "  Output dir: $output_dir" >&2

# ── Prepare output directory ─────────────────────────────────────────────────

mkdir -p "$output_dir"

# Use a temp directory on the same filesystem as output_dir to allow atomic rename
work_dir="$(mktemp -d "$output_dir/.muxlio-pkg.XXXXXXXX")"
trap 'rm -rf -- "$work_dir"' EXIT

# ── Dependency preparation ───────────────────────────────────────────────────
# Separate from compilation: install the exact npm dependency tree from the
# lockfile. Existing node_modules contents are not a trusted build input.

echo "Preparing dependencies..." >&2
(
  cd "$checkout"
  PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD="${PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD:-1}" \
    npm ci --include=dev
)

# Verify required esbuild platform package is present for the target
esbuild_pkg="@esbuild/${target_os}-${target_arch}"
# npm maps amd64->x64 for esbuild
case "$target_arch" in
  amd64) esbuild_npm_arch="x64" ;;
  arm64) esbuild_npm_arch="arm64" ;;
esac
esbuild_pkg_npm="@esbuild/${target_os}-${esbuild_npm_arch}"
if [[ ! -d "$checkout/node_modules/${esbuild_pkg_npm}" ]]; then
  echo "Required esbuild platform package not installed: ${esbuild_pkg_npm}" >&2
  echo "Run: npm ci --include=dev  in the checkout, then retry." >&2
  exit 1
fi

# ── Build using build-release.sh package mode ────────────────────────────────

echo "Building product..." >&2
pkg_prefix="$work_dir/prefix"
mkdir -p "$pkg_prefix"

# build-release.sh expects GOARCH/GOOS set for cross-compilation; since we
# already enforce native-only above, these always match the host but we set
# them explicitly for determinism.
export GOOS="$target_os"
export GOARCH="$target_arch"
# build-release.sh writes to stderr; pass through
"$checkout/scripts/build-release.sh" "$pkg_prefix" package

# build-release.sh "package" mode calls `release-install package` which calls
# publishPackage(), moving staged files into pkg_prefix. Verify the layout.
echo "Validating build output..." >&2

required_dirs=(
  "bin"
  "libexec/muxlio/adapters"
  "share/muxlio"
  "share/muxlio/compiler"
  "share/muxlio/compiler/node_modules"
  "share/muxlio/skills"
  "share/muxlio/templates"
  "share/muxlio/ui"
  "skills"
)
for d in "${required_dirs[@]}"; do
  if [[ ! -d "$pkg_prefix/$d" ]]; then
    echo "Missing required directory in build output: $d" >&2
    exit 1
  fi
done

required_files=(
  "bin/muxlio"
  "bin/muxlio-mcp"
  "share/muxlio/LICENSE"
  "share/muxlio/skills/SKILL.md"
  "skills/SKILL.md"
  "share/muxlio/templates/echo.json"
  "share/muxlio/templates/task.json"
  "share/muxlio/compiler/register.mjs"
  "share/muxlio/compiler/node_modules/@muxlio/sdk/dist/index.js"
  "share/muxlio/compiler/node_modules/tsx/dist/loader.mjs"
  "share/muxlio/ui/index.html"
  "share/muxlio/ui/logo.png"
  "share/muxlio/ui/favicon.ico"
  "share/muxlio/ui/dist/server.mjs"
  "share/muxlio/ui/dist/app.js"
  "share/muxlio/ui/dist/app.css"
)
for f in "${required_files[@]}"; do
  if [[ ! -f "$pkg_prefix/$f" ]]; then
    echo "Missing required file in build output: $f" >&2
    exit 1
  fi
done

# Verify executable bits
for exe in "bin/muxlio" "bin/muxlio-mcp"; do
  if [[ ! -x "$pkg_prefix/$exe" ]]; then
    echo "Missing executable bit: $exe" >&2
    exit 1
  fi
done

# Verify esbuild platform package is present in the compiler directory
esbuild_compiler_dir="$pkg_prefix/share/muxlio/compiler/node_modules/${esbuild_pkg_npm}"
if [[ ! -d "$esbuild_compiler_dir" ]]; then
  echo "Missing esbuild platform package in compiler: ${esbuild_pkg_npm}" >&2
  exit 1
fi

# Verify all expected adapters are present
node -e "
const path = require('path');
const fs = require('fs');
const adaptersDir = path.join(process.argv[1], 'libexec/muxlio/adapters');
const entries = fs.readdirSync(adaptersDir);
const adapters = entries.filter(e => !e.endsWith('.json'));
const manifests = new Set(entries.filter(e => e.endsWith('.json')).map(e => e.slice(0,-5)));
for (const a of adapters) {
  if (!manifests.has(a)) { console.error('Adapter missing manifest: ' + a); process.exit(1); }
  const info = fs.statSync(path.join(adaptersDir, a));
  if ((info.mode & 0o111) === 0) { console.error('Adapter not executable: ' + a); process.exit(1); }
}
for (const m of manifests) {
  if (!adapters.includes(m)) { console.error('Manifest missing adapter binary: ' + m); process.exit(1); }
  const manifest = JSON.parse(fs.readFileSync(path.join(adaptersDir, m + '.json'), 'utf8'));
  if (!manifest.executor) { console.error('Adapter manifest missing executor field: ' + m); process.exit(1); }
}
console.log('Adapter layout valid: ' + adapters.length + ' adapters');
" "$pkg_prefix"

# ── Sanitize: exclude credentials, config, databases, logs, caches, absolute refs ──

echo "Sanitizing archive contents..." >&2

# Strip any files that must not ship
excluded_patterns=(
  "*.db"
  "*.db-shm"
  "*.db-wal"
  "*.log"
  "data"
  "config.json"
  "service.pid"
  "service.lock"
  ".muxlio-*.lock"
  "*.key"
  "*.pem"
  "*.secret"
)

for pattern in "${excluded_patterns[@]}"; do
  find "$pkg_prefix" -name "$pattern" -not -path "*/node_modules/*" -exec rm -rf {} + 2>/dev/null || true
done

# The 'env' file written by release-install contains the absolute build prefix.
# It is regenerated at run time by `muxlio env`; exclude it from the archive.
rm -f "$pkg_prefix/env"

# The 'version' file is likewise regenerated by release-install at install
# time (fresh updated= timestamp for the target prefix); exclude it from the
# archive and manifest so integrity checks compare only shipped files.
rm -f "$pkg_prefix/version"

# Reject any remaining symlinks that point outside the archive root (absolute
# or traversal via ..) — these would be unsafe archive paths.
check_unsafe_symlinks() {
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

unsafe_links="$(check_unsafe_symlinks "$pkg_prefix")"
if [[ -n "$unsafe_links" ]]; then
  echo "Unsafe symlinks found in archive:" >&2
  printf '%b\n' "$unsafe_links" >&2
  exit 1
fi

# ── Build component inventory and checksums ──────────────────────────────────

echo "Building manifest..." >&2

manifest_tmp="$work_dir/manifest.json"

# Collect all files with sha256 checksums
# node generates the JSON manifest
node -e "
const path = require('path');
const fs = require('fs');
const crypto = require('crypto');

const prefix = process.argv[1];
const version = process.argv[2];
const commitSha = process.argv[3];
const targetOs = process.argv[4];
const targetArch = process.argv[5];
const manifestPath = process.argv[6];

function sha256file(filePath) {
  return new Promise((resolve, reject) => {
    const hash = crypto.createHash('sha256');
    const stream = fs.createReadStream(filePath);
    stream.on('data', d => hash.update(d));
    stream.on('end', () => resolve(hash.digest('hex')));
    stream.on('error', reject);
  });
}

async function collectFiles(dir, baseDir) {
  const results = [];
  const entries = fs.readdirSync(dir, { withFileTypes: true });
  for (const entry of entries.sort((a, b) => a.name.localeCompare(b.name))) {
    const full = path.join(dir, entry.name);
    const rel = path.relative(baseDir, full);
    if (entry.isDirectory()) {
      results.push(...await collectFiles(full, baseDir));
    } else if (entry.isSymbolicLink()) {
      // Relative symlinks within the archive are allowed; record them
      const target = fs.readlinkSync(full);
      results.push({ path: rel, type: 'symlink', target });
    } else if (entry.isFile()) {
      const stat = fs.statSync(full);
      const mode = '0' + (stat.mode & 0o777).toString(8);
      const checksum = await sha256file(full);
      results.push({ path: rel, type: 'file', size: stat.size, mode, sha256: checksum });
    }
  }
  return results;
}

(async () => {
  const files = await collectFiles(prefix, prefix);

  // Categorize components
  const components = {
    cli: files.filter(f => f.path.startsWith('bin/')),
    adapters: files.filter(f => f.path.startsWith('libexec/muxlio/adapters/')),
    compiler: files.filter(f => f.path.startsWith('share/muxlio/compiler/')),
    ui: files.filter(f => f.path.startsWith('share/muxlio/ui/')),
    skills: files.filter(f => f.path.startsWith('share/muxlio/skills/') || f.path.startsWith('skills/')),
    templates: files.filter(f => f.path.startsWith('share/muxlio/templates/')),
    license: files.filter(f => f.path === 'share/muxlio/LICENSE'),
    other: files.filter(f =>
      !f.path.startsWith('bin/') &&
      !f.path.startsWith('libexec/muxlio/adapters/') &&
      !f.path.startsWith('share/muxlio/compiler/') &&
      !f.path.startsWith('share/muxlio/ui/') &&
      !f.path.startsWith('share/muxlio/skills/') &&
      !f.path.startsWith('skills/') &&
      !f.path.startsWith('share/muxlio/templates/') &&
      f.path !== 'share/muxlio/LICENSE'
    ),
  };

  const manifest = {
    schemaVersion: '1',
    productVersion: version,
    commitSha,
    os: targetOs,
    arch: targetArch,
    runtimeRequirements: {
      node: '>=20',
      note: 'Go and npm are not required to run packaged workflows'
    },
    components: {
      cli: components.cli.map(f => ({ path: f.path, sha256: f.sha256 })),
      mcp: components.cli.filter(f => f.path === 'bin/muxlio-mcp').map(f => ({ path: f.path, sha256: f.sha256 })),
      adapters: components.adapters.map(f => f.type === 'file' ? { path: f.path, sha256: f.sha256 } : { path: f.path, type: 'symlink', target: f.target }),
      compiler: components.compiler.map(f => f.type === 'file' ? { path: f.path, sha256: f.sha256 } : { path: f.path, type: 'symlink', target: f.target }),
      ui: components.ui.map(f => f.type === 'file' ? { path: f.path, sha256: f.sha256 } : { path: f.path, type: 'symlink', target: f.target }),
      skills: components.skills.map(f => f.type === 'file' ? { path: f.path, sha256: f.sha256 } : { path: f.path, type: 'symlink', target: f.target }),
      templates: components.templates.map(f => ({ path: f.path, sha256: f.sha256 })),
      license: components.license.map(f => ({ path: f.path, sha256: f.sha256 })),
      other: components.other.map(f => f.type === 'file' ? { path: f.path, sha256: f.sha256 } : { path: f.path, type: 'symlink', target: f.target }),
    },
    files,
  };

  fs.writeFileSync(manifestPath, JSON.stringify(manifest, null, 2) + '\n');
  console.log('Manifest written: ' + files.length + ' files inventoried');
})().catch(e => { console.error(e.message); process.exit(1); });
" "$pkg_prefix" "$version" "$commit_sha" "$target_os" "$target_arch" "$manifest_tmp"

# ── Create the archive ───────────────────────────────────────────────────────

echo "Creating archive..." >&2

archive_tmp="$work_dir/${archive_name}"
archive_root="muxlio_${version}_${target_os}_${target_arch}"

# Create archive with a versioned root directory, preserving symlinks and
# executable bits. Use --no-xattrs / --no-acls for portability.
(
  cd "$work_dir"
  # Rename prefix to versioned root for archive layout
  cp -RL "$pkg_prefix" "$archive_root" 2>/dev/null || {
    # If copy fails (e.g. broken symlinks treated as links), use cp -R
    cp -R "$pkg_prefix/." "$archive_root/"
  }
  # Restore symlinks that cp -RL would have followed
  # Re-copy from pkg_prefix preserving symlinks
  rm -rf "$archive_root"
  mkdir "$archive_root"
  # Use tar to copy preserving links
  ( cd "$pkg_prefix" && tar cf - . ) | ( cd "$archive_root" && tar xf - )

  # Verify no absolute paths are encoded in the archive root
  while IFS= read -r symlink; do
    tgt="$(readlink "$symlink")"
    case "$tgt" in
      /*) echo "Absolute symlink in archive root: $symlink -> $tgt" >&2; exit 1 ;;
    esac
  done < <(find "$archive_root" -type l)

  # Create the gzipped archive with the versioned root dir
  tar czf "$archive_name" "$archive_root"
)

# Verify the archive can be listed without errors
tar tzf "$archive_tmp" > /dev/null

echo "Archive created: $archive_name" >&2

# ── Write final outputs ──────────────────────────────────────────────────────

echo "Computing archive checksum..." >&2

# SHA-256 of the archive bytes, written outside the archive
checksum_value="$(shasum -a 256 "$archive_tmp" | awk '{print $1}')"
checksum_line="${checksum_value}  ${archive_name}"

# Move outputs to final location
mv "$archive_tmp"   "$output_dir/${archive_name}"
cp "$manifest_tmp"  "$output_dir/${manifest_name}"
printf '%s\n' "$checksum_line" > "$output_dir/${checksum_name}"

# Report
echo "" >&2
echo "Release archive ready:" >&2
echo "  $output_dir/${archive_name}" >&2
echo "  $output_dir/${manifest_name}" >&2
echo "  $output_dir/${checksum_name}" >&2
echo "" >&2
echo "Archive SHA-256: ${checksum_value}" >&2
printf '%s\n' "$version"
