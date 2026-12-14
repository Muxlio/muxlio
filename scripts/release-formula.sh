#!/usr/bin/env bash
# Prepare the Homebrew formula update for an ALREADY-PUBLISHED release.
#
# This script intentionally does not create or push any tag: publication is
# owned by the protected publish job in .github/workflows/release.yml
# (scripts/release-publish.mjs), which creates the annotated v<VERSION> tag
# tied to the exact tested commit and publishes the immutable GitHub
# release. Run this script only after that release exists; it downloads the
# published tag archive, verifies it by computing its SHA-256, and rewrites
# Formula/muxlio.rb for maintainer review/commit.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repo/scripts/version.sh"
formula="$repo/Formula/muxlio.rb"
version="${1:?Usage: scripts/release-formula.sh <version> (must match VERSION, without the v prefix)}"
if [[ "$#" -ne 1 ]]; then
  echo 'Expected exactly one bare release version' >&2
  exit 2
fi
canonical_version="$(read_product_version "$repo")"
if ! validate_product_version "$version"; then
  echo "Invalid release version: $version" >&2
  exit 2
fi
if [[ "$version" != "$canonical_version" ]]; then
  printf 'Release version %s does not match VERSION %s\n' "$version" "$canonical_version" >&2
  exit 2
fi
tag="v$version"
# When MUXLIO_RELEASE_TAG is supplied it must match the published tag exactly.
if [[ -n "${MUXLIO_RELEASE_TAG:-}" ]] && ! validate_product_tag "$version" "$MUXLIO_RELEASE_TAG"; then
  printf 'Release tag %s does not match VERSION %s (expected %s)\n' "$MUXLIO_RELEASE_TAG" "$version" "$tag" >&2
  exit 2
fi
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

if ! git -C "$repo" diff --quiet || ! git -C "$repo" diff --cached --quiet; then
  echo "Commit or stash tracked changes before updating the formula" >&2
  exit 1
fi

# The tag and release must already exist (created/published by the release
# workflow's protected publish job). Never create, move, or push one here.
archive="$workdir/muxlio-$tag.tar.gz"
if ! curl --fail --location --silent --show-error \
  "https://github.com/Muxlio/muxlio/archive/refs/tags/$tag.tar.gz" \
  --output "$archive"; then
  echo "Could not download the published $tag archive." >&2
  echo "Publish the release first (Release workflow dispatch with dry_run=false); this script creates no tag or release. An already-published identical release needs no action here beyond updating the formula." >&2
  exit 1
fi
sha="$(shasum -a 256 "$archive" | awk '{print $1}')"

python3 - "$formula" "$version" "$tag" "$sha" <<'PY'
from pathlib import Path
import re
import sys

path = Path(sys.argv[1])
version, tag, sha = sys.argv[2:]
source = path.read_text()
if not re.search(r'^  url ', source, re.M):
    source = source.replace('  head ', f'  url "https://github.com/Muxlio/muxlio/archive/refs/tags/{tag}.tar.gz"\n  version "{version}"\n  sha256 "{sha}"\n  head ', 1)

source, url_count = re.subn(r'url "https://github\.com/Muxlio/muxlio/archive/refs/tags/[^" ]+\.tar\.gz"',
                            f'url "https://github.com/Muxlio/muxlio/archive/refs/tags/{tag}.tar.gz"', source, count=1)
source, version_count = re.subn(r'version "[^"]+"', f'version "{version}"', source, count=1)
source, sha_count = re.subn(r'sha256 "[^"]+"', f'sha256 "{sha}"', source, count=1)
if url_count != 1 or version_count != 1 or sha_count != 1:
    raise SystemExit("Could not uniquely update formula URL, version, and sha256")
path.write_text(source)
PY

printf 'Published release archive for %s, archive sha256 %s\nUpdated %s\n' "$tag" "$sha" "$formula"
printf 'Review and commit Formula/muxlio.rb, then push the formula repository update. The %s tag/release was not created or modified by this script.\n' "$tag"
