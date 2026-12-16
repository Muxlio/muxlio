#!/usr/bin/env bash
# Reusable release-pipeline checks against one exact candidate checkout.
#
# This is the script form of the command sequences in
# .github/workflows/ci.yml, so the release workflow does not embed large
# shell programs in YAML and local runs exercise the same logic:
#
#   typescript  npm ci, release-version + release-candidate fixture tests,
#               workspace build/test, packaging/release-acceptance
#               synthetic suites, and the standalone UI tests.
#   go          npm ci + TypeScript build (core tests need it), then the
#               adapters and core Go test suites.
#   upgrade     Run the installed-product suite upgrading from a pinned
#               older installed prefix to the candidate prefix built from
#               the final archive bytes. Fails closed with no baseline.
#
# When MUXLIO_EXPECTED_COMMIT is set, the checkout HEAD must equal it, so a
# job can never silently test a different commit than the pinned candidate.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd -- "$script_dir/.." && pwd)"
export PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD="${PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD:-1}"

usage() {
  cat >&2 <<'EOF'
Usage:
  scripts/release-ci-checks.sh typescript
  scripts/release-ci-checks.sh go
  scripts/release-ci-checks.sh upgrade --candidate-prefix DIR --archive FILE \
      --baseline-prefix DIR [--profile PROFILE]
EOF
}

verify_head() {
  if [[ -n "${MUXLIO_EXPECTED_COMMIT:-}" ]]; then
    local head
    head="$(git -C "$repo" rev-parse HEAD)"
    if [[ "$head" != "$MUXLIO_EXPECTED_COMMIT" ]]; then
      echo "Candidate checkout mismatch: HEAD is $head, expected pinned candidate $MUXLIO_EXPECTED_COMMIT" >&2
      exit 1
    fi
  fi
}

npm_ci() {
  (cd "$repo" && npm ci --include=dev)
}

cmd_typescript() {
  [[ $# -eq 0 ]] || { usage; exit 2; }
  verify_head
  npm_ci
  (cd "$repo" && npm run test:release-version)
  (cd "$repo" && npm run test:release-candidate)
  (cd "$repo" && npm run test:release-publish)
  (cd "$repo" && npm run build)
  (cd "$repo" && npm run test)
  # Synthetic archive suites (no MUXLIO_PACKAGE_* env): they validate the
  # packaging/acceptance scripts at this exact SHA without a real archive.
  (cd "$repo" && npm run test:packaging)
  (
    # Synthetic archives have their own commit and version identities.
    unset MUXLIO_EXPECTED_COMMIT MUXLIO_EXPECTED_VERSION
    cd "$repo" && npm run test:release-acceptance
  )
  (cd "$repo/muxlio-ui" && npm test)
}

cmd_go() {
  [[ $# -eq 0 ]] || { usage; exit 2; }
  verify_head
  npm_ci
  (cd "$repo" && npm run build)
  export PATH="$repo/node_modules/.bin:$PATH"
  (cd "$repo/muxlio-adapters" && go test ./...)
  (cd "$repo/muxlio-core" && go test ./...)
}

cmd_upgrade() {
  local candidate_prefix="" baseline_prefix="" archive="" profile="codex-0.167.0"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --candidate-prefix) [[ $# -ge 2 ]] || { echo "--candidate-prefix requires a value" >&2; exit 2; }; candidate_prefix="$2"; shift 2 ;;
      --baseline-prefix) [[ $# -ge 2 ]] || { echo "--baseline-prefix requires a value" >&2; exit 2; }; baseline_prefix="$2"; shift 2 ;;
      --archive) [[ $# -ge 2 ]] || { echo "--archive requires a value" >&2; exit 2; }; archive="$2"; shift 2 ;;
      --profile) [[ $# -ge 2 ]] || { echo "--profile requires a value" >&2; exit 2; }; profile="$2"; shift 2 ;;
      *) echo "Unknown upgrade argument: $1" >&2; usage; exit 2 ;;
    esac
  done
  verify_head
  [[ -n "$candidate_prefix" ]] || { echo "upgrade requires --candidate-prefix DIR" >&2; exit 2; }
  if [[ -z "$baseline_prefix" ]]; then
    echo "upgrade-compatibility: no pinned baseline prefix supplied; refusing to claim cross-version compatibility" >&2
    echo "Dispatch the release workflow with upgrade_baseline_commit set to an older full SHA on main." >&2
    exit 1
  fi
  if [[ ! -x "$candidate_prefix/bin/muxlio" ]]; then
    echo "Candidate prefix has no executable bin/muxlio: $candidate_prefix" >&2
    exit 1
  fi
  if [[ ! -x "$baseline_prefix/bin/muxlio" ]]; then
    echo "Upgrade baseline prefix has no executable bin/muxlio: $baseline_prefix" >&2
    exit 1
  fi
  if [[ ! -f "$archive" ]]; then
    echo "Upgrade compatibility requires the candidate archive (--archive FILE)" >&2
    exit 2
  fi
  archive="$(cd -- "$(dirname -- "$archive")" && pwd)/$(basename -- "$archive")"
  local candidate_real baseline_real
  candidate_real="$(cd -- "$candidate_prefix" && pwd)"
  baseline_real="$(cd -- "$baseline_prefix" && pwd)"
  if [[ "$candidate_real" == "$baseline_real" ]]; then
    echo "Upgrade baseline must be a different, older installed prefix than the candidate prefix" >&2
    exit 1
  fi
  # The installed suite seeds state under the baseline prefix, reinstalls
  # the candidate archive using the installer, and checks preserved state.
  # Its exit status propagates unchanged (set -e), so a failed upgrade
  # blocks the release-candidate publish gate.
  (
    cd "$repo"
    MUXLIO_ACCEPTANCE_PREFIX="$candidate_real" \
    MUXLIO_ACCEPTANCE_UPGRADE_FROM="$baseline_real" \
    MUXLIO_ACCEPTANCE_UPGRADE_ARCHIVE="$archive" \
    MUXLIO_ACCEPTANCE_PROFILE="$profile" \
      node --test --test-reporter=spec --test-reporter-destination=stdout \
        muxlio-testing/acceptance/installed.test.mjs
  )
}

main() {
  [[ $# -ge 1 ]] || { usage; exit 2; }
  local command="$1"; shift
  case "$command" in
    typescript) cmd_typescript "$@" ;;
    go) cmd_go "$@" ;;
    upgrade) cmd_upgrade "$@" ;;
    -h|--help|help) usage ;;
    *) echo "Unknown subcommand: $command" >&2; usage; exit 2 ;;
  esac
}

main "$@"
