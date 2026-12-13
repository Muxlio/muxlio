#!/usr/bin/env bash
set -euo pipefail
repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repo/scripts/version.sh"
destination="${1:?Usage: scripts/build-release.sh /absolute/output/prefix}"
case "$destination" in /*) ;; *) echo 'Output prefix must be absolute' >&2; exit 2;; esac
mode="${2:-runtime}"
case "$mode" in runtime|package) ;; *) echo 'Expected runtime or package mode' >&2; exit 2;; esac
version="$(read_product_version "$repo")"
# A release pipeline may supply its tag via MUXLIO_RELEASE_TAG; when set it
# must be exactly v<VERSION>. Source installations leave it unset.
if [[ -n "${MUXLIO_RELEASE_TAG:-}" ]] && ! validate_product_tag "$version" "$MUXLIO_RELEASE_TAG"; then
  printf 'Release tag %s does not match VERSION %s (expected v%s)\n' "$MUXLIO_RELEASE_TAG" "$version" "$version" >&2
  exit 1
fi

{
  if [ "$mode" = runtime ]; then
    (cd "$repo/muxlio-core" && go run ./cmd/muxlio release-install check "$destination")
  fi

  # Stage on the destination filesystem. Only the installer publishes this tree.
  mkdir -p "$destination"
  stage="$(mktemp -d "$destination/.muxlio-stage.XXXXXXXX")"
  trap 'rm -rf -- "$stage"' EXIT

  mkdir -p "$stage/bin" "$stage/libexec/muxlio/adapters" "$stage/share/muxlio/ui" "$stage/share/muxlio/skills" "$stage/skills"
  (cd "$repo/muxlio-core" && go build -trimpath -ldflags "-X main.CurrentVersion=$version" -o "$stage/bin/muxlio" ./cmd/muxlio)
  (cd "$repo/muxlio-core" && go build -trimpath -ldflags "-X main.Version=$version" -o "$stage/bin/muxlio-mcp" ./cmd/muxlio-mcp)
  for adapter in agent-a2a agent-acp agent-antigravity agent-claude agent-codex agent-cursor agent-kiro agent-pi command decision-systemone; do
    (cd "$repo/muxlio-adapters" && go build -trimpath -ldflags "-X github.com/muxlio/muxlio-adapters/adapter.ReleaseVersion=$version" -o "$stage/libexec/muxlio/adapters/$adapter" "./cmd/$adapter") || {
      status=$?
      printf 'Failed to build adapter %s\n' "$adapter" >&2
      exit "$status"
    }
    cp "$repo/muxlio-adapters/cmd/$adapter/adapter.json" "$stage/libexec/muxlio/adapters/$adapter.json"
  done
  # The compiler bundle and UI use the release checkout's pinned dependencies.
  if [ ! -e "$repo/node_modules/typescript" ] || [ ! -e "$repo/node_modules/tsx" ]; then
    (cd "$repo" && PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD="${PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD:-1}" npm ci --include=dev)
  fi
  compiler="$stage/share/muxlio/compiler"
  sdk="$compiler/node_modules/@muxlio/sdk"
  mkdir -p "$sdk"
  cp "$repo/muxlio-compiler/src/register.mjs" "$compiler/"
  cp -RL "$repo/node_modules/"{tsx,esbuild,@esbuild,zod} "$compiler/node_modules/"
  cp "$repo/muxlio-sdk/package.json" "$sdk/"
  (cd "$repo" && npm run build --workspace @muxlio/sdk -- --outDir "$sdk/dist")

  (cd "$repo" && MUXLIO_UI_BUILD_DIR="$stage/share/muxlio/ui/dist" MUXLIO_UI_RELEASE_VERSION="$version" npm run build --workspace muxlio-ui) || {
    status=$?
    printf 'Failed to build the bundled UI\n' >&2
    exit "$status"
  }
  cp "$repo/muxlio-ui/index.html" "$repo/muxlio-ui/logo.png" "$repo/muxlio-ui/favicon.ico" \
    "$stage/share/muxlio/ui/"
  cp "$repo/LICENSE" "$stage/share/muxlio/LICENSE"
  if [ -f "$repo/muxlio-skills/SKILL.md" ]; then
    cp -R "$repo/muxlio-skills/." "$stage/share/muxlio/skills/"
    cp -R "$repo/muxlio-skills/." "$stage/skills/"
  fi

  # Ship the same data-only templates embedded in the binaries. No npm packages
  # are needed to author, validate, test, or submit JSON workflows.
  mkdir -p "$stage/share/muxlio/templates"
  cp "$repo/muxlio-core/internal/authoring/templates/"*.json "$stage/share/muxlio/templates/"

  (cd "$repo/muxlio-core" && go run ./cmd/muxlio release-install "$mode" "$destination" "$stage" "$version")
} >&2
if [ "${MUXLIO_REPORT_RELEASE_VERSION:-}" = 1 ]; then
  printf '%s\n' "$version"
fi
