#!/usr/bin/env bash
# Install/activate a verified prebuilt Muxlio release archive into an explicit
# self-contained prefix. This is the packaged-release counterpart of
# scripts/upgrade.sh (which builds from source): both publish through the same
# staged, validated, pointer-flip activation in `muxlio release-install`.
#
# Usage:
#   scripts/install-archive.sh --prefix /absolute/prefix \
#     --archive muxlio_<version>_<os>_<arch>.tar.gz \
#     [--manifest muxlio_<version>_<os>_<arch>.manifest.json] \
#     [--backup runtime-backup.tar.gz]
#
# The archive's .sha256 sidecar is required and verified, the manifest's
# platform/version/file checksums are verified before anything is activated,
# and the target prefix must not be package-manager owned (the installer
# refuses Homebrew/Cellar and similar prefixes). All mutable state in the
# prefix (config, credentials, data/coordinator.db, artifacts, schedules,
# user-installed adapters) is preserved. See muxlio-docs/release-upgrade.md.
#
# The installer binary is resolved in this order:
#   $MUXLIO_BIN, `muxlio` on PATH, then `go run ./cmd/muxlio` in this checkout.
# For a first upgrade from a release that predates archive installation, use
# the candidate checkout's copy of this script (or the candidate binary
# extracted from the new archive).
set -euo pipefail

prefix=""
archive=""
manifest=""
backup=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --prefix)   [[ $# -ge 2 ]] || { echo "--prefix requires a value" >&2; exit 2; }; prefix="$2"; shift 2 ;;
    --archive)  [[ $# -ge 2 ]] || { echo "--archive requires a value" >&2; exit 2; }; archive="$2"; shift 2 ;;
    --manifest) [[ $# -ge 2 ]] || { echo "--manifest requires a value" >&2; exit 2; }; manifest="$2"; shift 2 ;;
    --backup)   [[ $# -ge 2 ]] || { echo "--backup requires a value" >&2; exit 2; }; backup="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: scripts/install-archive.sh --prefix /absolute/prefix --archive <archive.tar.gz> [--manifest <manifest.json>] [--backup <backup.tar.gz>]" >&2
      exit 2 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done

if [[ -z "$prefix" ]]; then
  echo "error: an explicit --prefix /absolute/path is required" >&2
  exit 2
fi
case "$prefix" in
  /*) ;;
  *) echo "error: --prefix must be an absolute path" >&2; exit 2 ;;
esac
if [[ -z "$archive" ]]; then
  echo "error: --archive <archive.tar.gz> is required" >&2
  exit 2
fi
if [[ ! -f "$archive" ]]; then
  echo "error: archive not found: $archive" >&2
  exit 2
fi

repo_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"

args=(upgrade --archive "$archive" --prefix "$prefix")
if [[ -n "$manifest" ]]; then
  args+=(--manifest "$manifest")
fi
if [[ -n "$backup" ]]; then
  args+=(--backup "$backup")
fi

if [[ -n "${MUXLIO_BIN:-}" ]]; then
  exec "$MUXLIO_BIN" "${args[@]}"
elif command -v muxlio >/dev/null 2>&1; then
  exec muxlio "${args[@]}"
elif [[ -f "$repo_dir/muxlio-core/go.mod" ]] && command -v go >/dev/null 2>&1; then
  cd "$repo_dir/muxlio-core"
  exec go run ./cmd/muxlio "${args[@]}"
else
  echo "error: no muxlio installer binary available; set MUXLIO_BIN, put muxlio on PATH, or run from a source checkout with go installed" >&2
  exit 1
fi
