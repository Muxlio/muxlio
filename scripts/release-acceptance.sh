#!/usr/bin/env bash
# Gate a release on deterministic acceptance tests against the exact packaged archive.
#
# Usage:
#   scripts/release-acceptance.sh <archive> <manifest>
#
#   <archive>  - path to muxlio_<version>_<os>_<arch>.tar.gz
#   <manifest> - path to muxlio_<version>_<os>_<arch>.manifest.json
#
# Optional environment:
#   MUXLIO_EXPECTED_VERSION - exact product version string to assert.
#                             Defaults to manifest's productVersion field.
#   MUXLIO_EXPECTED_COMMIT  - 40-char hex SHA to assert against manifest commitSha.
#                             When set, the manifest's commitSha must match exactly.
#
# The script:
#   1. Verifies the archive's SHA-256 against the .sha256 sidecar (required here).
#   2. Validates the manifest (schema, required fields, paths, checksums) via
#      scripts/verify-package.sh.
#   3. Extracts the archive into a fresh isolated prefix whose path contains
#      spaces, verifying relocatability.
#   4. Verifies the manifest-declared component inventory is present and
#      checksums match in the extracted tree.
#   5. Verifies the declared OS/arch matches this host, and that the
#      platform-specific compiler binary executes.
#   6. Runs scripts/verify-install.sh on the extracted prefix, which exercises
#      the full installed-prefix lifecycle including: exact version checks,
#      bundled SDK compilation (relative imports, no npm install), JSON
#      template/check/test/submit, deterministic fixture-adapter execution,
#      MCP handshake/tool invocation, UI/API health, service
#      start/stop/restart, queued workflow recovery, scheduled run firing,
#      persisted run state, single-dispatch assertions for queued runs, and
#      durable reconciliation blocking (no redispatch) for a run interrupted
#      mid-execution. No claim is made about exactly-once external effects.
#
# No network access beyond loopback, no credentials, no paid services.
# All temporary state is cleaned up even on failure.
set -euo pipefail

if [[ $# -lt 2 ]]; then
  echo "Usage: scripts/release-acceptance.sh <archive> <manifest>" >&2
  exit 2
fi

archive="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
manifest_file="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
verify_package_sh="$script_dir/verify-package.sh"
verify_install_sh="$script_dir/verify-install.sh"

for f in "$verify_package_sh" "$verify_install_sh"; do
  if [[ ! -f "$f" ]]; then
    echo "Required script not found: $f" >&2
    exit 1
  fi
done

if [[ ! -f "$archive" ]]; then
  echo "Archive not found: $archive" >&2
  exit 1
fi

if [[ ! -f "$manifest_file" ]]; then
  echo "Manifest not found: $manifest_file" >&2
  exit 1
fi

# SHA-256 sidecar is required for release acceptance (unlike verify-package.sh
# which skips the check when the .sha256 file is absent).
checksum_file="${archive}.sha256"
if [[ ! -f "$checksum_file" ]]; then
  echo "Required SHA-256 sidecar not found: ${checksum_file}" >&2
  echo "Package the archive with scripts/package-release.sh to produce the sidecar." >&2
  exit 1
fi

for tool in tar node shasum; do
  if ! command -v "$tool" &>/dev/null; then
    echo "Required tool not found: $tool" >&2
    exit 1
  fi
done

# ── Step 1: Verify archive checksum before touching any archive contents ─────

echo "Verifying archive SHA-256 checksum..." >&2
expected_sha="$(awk '{print $1}' "$checksum_file")"
if [[ -z "$expected_sha" ]]; then
  echo "SHA-256 sidecar is empty: $checksum_file" >&2
  exit 1
fi
actual_sha="$(shasum -a 256 "$archive" | awk '{print $1}')"
if [[ "$expected_sha" != "$actual_sha" ]]; then
  echo "Archive checksum mismatch:" >&2
  echo "  Archive: $archive" >&2
  echo "  Expected: $expected_sha" >&2
  echo "  Actual:   $actual_sha" >&2
  exit 1
fi
echo "Archive SHA-256 verified: $actual_sha" >&2

# ── Step 2: Validate manifest and checksums via verify-package.sh ─────────────
# This covers: schema, required fields, path safety, file checksums, extra/missing
# files, symlink safety, and CLI smoke execution from the relocated path.

echo "Running package verification..." >&2
bash "$verify_package_sh" "$archive" "$manifest_file"

# ── Step 3: Extract to an isolated fresh prefix with spaces in the path ───────
# Use a separate extraction from verify-package.sh's; this is the prefix
# passed to verify-install.sh to run the full lifecycle suite.

tmp="$(mktemp -d -t "muxlio-release-acceptance-XXXXXX")"
# Cleanup is unconditional: also fires on assertion failures and signals.
trap 'rm -rf "$tmp"' EXIT

prefix="$tmp/installed product"
mkdir -p "$prefix"

archive_base="$(basename "$archive" .tar.gz)"

# Re-validate member names before this extraction as well (defense in depth:
# verify-package.sh already checked the same checksum-verified archive, but
# this script must never extract members it has not itself validated).
node -e '
const { spawnSync } = require("child_process");
const path = require("path");
const archive = process.argv[1];
const expectedRoot = process.argv[2];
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
' "$archive" "$archive_base"

echo "Extracting archive for lifecycle tests..." >&2
tar xzf "$archive" -C "$tmp/installed product" --strip-components=1

if [[ ! -f "$prefix/bin/muxlio" ]]; then
  echo "Extraction did not produce expected bin/muxlio in prefix" >&2
  exit 1
fi

# ── Step 4: Verify manifest version/commit against the extracted prefix ───────

manifest_version="$(node -e "process.stdout.write(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).productVersion)" "$manifest_file")"
manifest_commit="$(node -e "process.stdout.write(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).commitSha)" "$manifest_file")"
manifest_os="$(node -e "process.stdout.write(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).os)" "$manifest_file")"
manifest_arch="$(node -e "process.stdout.write(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).arch)" "$manifest_file")"

# Assert expected version if supplied
expected_version="${MUXLIO_EXPECTED_VERSION:-$manifest_version}"
if [[ "$manifest_version" != "$expected_version" ]]; then
  echo "Manifest productVersion ($manifest_version) does not match MUXLIO_EXPECTED_VERSION ($expected_version)" >&2
  exit 1
fi

# Assert expected commit if supplied
if [[ -n "${MUXLIO_EXPECTED_COMMIT:-}" ]]; then
  if [[ "$manifest_commit" != "$MUXLIO_EXPECTED_COMMIT" ]]; then
    echo "Manifest commitSha ($manifest_commit) does not match MUXLIO_EXPECTED_COMMIT ($MUXLIO_EXPECTED_COMMIT)" >&2
    exit 1
  fi
fi

# ── Step 5: Verify this archive is for the current host platform ──────────────

host_os="$(uname -s | tr '[:upper:]' '[:lower:]')"
host_arch_raw="$(uname -m)"
case "$host_arch_raw" in
  x86_64)       host_arch="amd64" ;;
  arm64|aarch64) host_arch="arm64" ;;
  *)
    echo "Unsupported host architecture: $host_arch_raw" >&2
    exit 1
    ;;
esac

if [[ "$manifest_os" != "$host_os" || "$manifest_arch" != "$host_arch" ]]; then
  echo "Archive is for ${manifest_os}/${manifest_arch} but host is ${host_os}/${host_arch}" >&2
  echo "Release acceptance must run on a matching host." >&2
  exit 1
fi

# Verify the platform-specific compiler binary executes.
# npm maps amd64->x64 for esbuild package directory names.
case "$host_arch" in
  amd64) esbuild_arch="x64" ;;
  arm64) esbuild_arch="arm64" ;;
esac
esbuild_bin="$prefix/share/muxlio/compiler/node_modules/@esbuild/${host_os}-${esbuild_arch}/bin/esbuild"
if [[ ! -x "$esbuild_bin" ]]; then
  echo "Platform compiler binary not executable: $esbuild_bin" >&2
  exit 1
fi
esbuild_out="$("$esbuild_bin" --version 2>/dev/null || true)"
if [[ -z "$esbuild_out" ]]; then
  echo "Platform compiler binary did not execute: $esbuild_bin" >&2
  exit 1
fi
echo "Platform compiler binary (esbuild $esbuild_out) verified." >&2

# ── Step 6: Full lifecycle via verify-install.sh ──────────────────────────────

echo "Running installed-prefix lifecycle acceptance..." >&2
MUXLIO_EXPECTED_VERSION="$expected_version" bash "$verify_install_sh" "$prefix"

echo ""
echo "Release acceptance passed for: $(basename "$archive") (${manifest_version} ${manifest_os}/${manifest_arch} commit ${manifest_commit})"
