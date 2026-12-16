#!/usr/bin/env bash
# Prepare the Homebrew formula update for an ALREADY-PUBLISHED stable release.
#
# Publication is owned by the protected publish job in
# .github/workflows/release.yml (scripts/release-publish.mjs). Run this
# script only after that release exists. It reads the published
# release-manifest.json, checksums.txt, and GitHub release asset digests,
# and rewrites the stable block in Formula/muxlio.rb. It does not create a
# tag or release, and it does not push a branch.
#
# A delayed run for an older release leaves a newer formula untouched.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repo/scripts/version.sh"
default_formula="$repo/Formula/muxlio.rb"
formula="${MUXLIO_HOMEBREW_FORMULA:-$default_formula}"
version="${1:?Usage: scripts/release-formula.sh <version> (must match VERSION, without the v prefix)}"
if [[ "$#" -ne 1 ]]; then
  echo 'Expected exactly one bare release version' >&2
  exit 2
fi
if ! validate_product_version "$version"; then
  echo "Invalid release version: $version" >&2
  exit 2
fi
tag="v$version"
# When MUXLIO_RELEASE_TAG is supplied it must match the published tag exactly.
if [[ -n "${MUXLIO_RELEASE_TAG:-}" ]] && ! validate_product_tag "$version" "$MUXLIO_RELEASE_TAG"; then
  printf 'Release tag %s does not match VERSION %s (expected %s)\n' "$MUXLIO_RELEASE_TAG" "$version" "$tag" >&2
  exit 2
fi

from_release="${MUXLIO_HOMEBREW_FROM_RELEASE:-}"
if [[ "$from_release" != "1" ]]; then
  canonical_version="$(read_product_version "$repo")"
  if [[ "$version" != "$canonical_version" ]]; then
    printf 'Release version %s does not match VERSION %s\n' "$version" "$canonical_version" >&2
    exit 2
  fi
fi

if [[ "$formula" == "$default_formula" ]]; then
  if ! git -C "$repo" diff --quiet || ! git -C "$repo" diff --cached --quiet; then
    echo "Commit or stash tracked changes before updating the formula" >&2
    exit 1
  fi
fi

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

manifest="$workdir/release-manifest.json"
checksums="$workdir/checksums.txt"
release_json="$workdir/release.json"
version_file="$workdir/VERSION"

if [[ -n "${MUXLIO_HOMEBREW_MANIFEST:-}${MUXLIO_HOMEBREW_CHECKSUMS:-}${MUXLIO_HOMEBREW_RELEASE:-}" ]]; then
  if [[ -z "${MUXLIO_HOMEBREW_MANIFEST:-}" || -z "${MUXLIO_HOMEBREW_CHECKSUMS:-}" || -z "${MUXLIO_HOMEBREW_RELEASE:-}" ]]; then
    echo "Fixture mode requires manifest, checksums, and release files together" >&2
    exit 2
  fi
  cp "$MUXLIO_HOMEBREW_MANIFEST" "$manifest"
  cp "$MUXLIO_HOMEBREW_CHECKSUMS" "$checksums"
  cp "$MUXLIO_HOMEBREW_RELEASE" "$release_json"
else
  # The tag and release must already exist. Never create, move, or push one here.
  curl_args=(--fail --location --silent --show-error --retry 3 --retry-delay 2)
  curl_args+=(-H "User-Agent: muxlio-homebrew-formula" -H "Accept: application/vnd.github+json")
  api_curl_args=("${curl_args[@]}")
  token="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
  if [[ -n "$token" ]]; then
    api_curl_args+=(-H "Authorization: Bearer ${token}")
  fi
  if ! curl "${curl_args[@]}" \
    "https://github.com/Muxlio/muxlio/releases/download/${tag}/release-manifest.json" \
    --output "$manifest"; then
    echo "Could not download the published ${tag} release-manifest.json." >&2
    echo "Publish the stable release first. An already-published release is retried here without creating another tag or release." >&2
    exit 1
  fi
  if ! curl "${curl_args[@]}" \
    "https://github.com/Muxlio/muxlio/releases/download/${tag}/checksums.txt" \
    --output "$checksums"; then
    echo "Could not download the published ${tag} checksums.txt." >&2
    exit 1
  fi
  if ! curl "${api_curl_args[@]}" \
    "https://api.github.com/repos/Muxlio/muxlio/releases/tags/${tag}" \
    --output "$release_json"; then
    echo "Could not read the published ${tag} GitHub release." >&2
    exit 1
  fi
fi

if [[ -n "${MUXLIO_HOMEBREW_VERSION_FILE:-}" ]]; then
  cp "$MUXLIO_HOMEBREW_VERSION_FILE" "$version_file"
elif [[ "$from_release" == "1" ]]; then
  if [[ -z "${curl_args[*]+x}" ]]; then
    echo "Reading VERSION from the published commit requires the downloaded release manifest" >&2
    exit 2
  fi
  commit="$(node -e "const m=JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')); if(!/^[0-9a-f]{40}$/.test(m.commitSha||'')) process.exit(2); process.stdout.write(m.commitSha)" "$manifest")" || {
    echo "Published release manifest has no full commit SHA" >&2
    exit 1
  }
  if ! curl "${curl_args[@]}" \
    "https://raw.githubusercontent.com/Muxlio/muxlio/${commit}/VERSION" \
    --output "$version_file"; then
    echo "Could not read VERSION at published commit ${commit}." >&2
    exit 1
  fi
else
  cp "$repo/VERSION" "$version_file"
fi

node "$repo/scripts/homebrew-formula.mjs" \
  --formula "$formula" \
  --version "$version" \
  --manifest "$manifest" \
  --checksums "$checksums" \
  --release "$release_json" \
  --version-file "$version_file"

printf 'Prepared the Homebrew formula for already-published %s from release-manifest.json. Review the formula diff and open a pull request. This script does not create a tag or release.\n' "$tag"
