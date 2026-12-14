#!/usr/bin/env bash
# Local source install — despite the historical name, this script does NOT
# publish a release: it creates no tag, no GitHub release, and no external
# writes. It builds the current checkout and installs it into the local
# runtime prefix (${MUXLIO_HOME:-~/.muxlio}), the same install
# `npm run release` has always performed.
#
# Publishing is a separate, protected step: dispatch the Release workflow
# (.github/workflows/release.yml) from main with dry_run=false, which runs
# scripts/release-publish.mjs in the permissioned publish job. See
# muxlio-docs/release-candidate.md.
set -euo pipefail
repo_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
runtime_dir="${MUXLIO_HOME:-${HOME}/.muxlio}"
bash "$repo_dir/scripts/build-release.sh" "$runtime_dir"
