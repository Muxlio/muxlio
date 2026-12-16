#!/usr/bin/env bash
set -euo pipefail
repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
source "$repo/scripts/version.sh"

for version in 0.2.0 1.0.0 12.34.56 0.0.0 1.2.3-alpha 1.2.3-alpha.1 1.2.3-0 1.2.3-0.3.7 1.2.3-a01 1.2.3+build.7 1.2.3+001 1.2.3+build-01 1.2.3-alpha+001 1.2.3-rc.2+build.7; do
  validate_product_version "$version" || { printf 'Expected valid version: %s\n' "$version" >&2; exit 1; }
done
for version in '' v0.2.0 V0.2.0 01.2.3 1.02.3 1.2.03 1.2 1.2.3.4 1.2.3-01 1.2.3-00 1.2.3-alpha.01 1.2.3-alpha..1 1.2.3-alpha_beta ' 1.2.3' '1.2.3 ' 1.2.3- 1.2.3+; do
  if validate_product_version "$version"; then
    printf 'Expected invalid version: %s\n' "$version" >&2
    exit 1
  fi
done

validate_product_tag 0.2.0 v0.2.0
validate_product_tag 1.2.3-rc.1 v1.2.3-rc.1
validate_product_tag '1.2.3+build-01' 'v1.2.3+build-01'
if validate_product_tag 0.2.0 0.2.0 || validate_product_tag 0.2.0 v0.2.1 || validate_product_tag 0.2.0 V0.2.0 || validate_product_tag 0.2.0 '' || validate_product_tag 1.2.3-rc.1 v1.2.3-rc.2; then
  echo 'Accepted a mismatched release tag' >&2
  exit 1
fi

# The canonical value is read from VERSION itself, so this test keeps passing
# across an ordinary reviewed version bump instead of pinning one release.
expected="$(cat "$repo/VERSION")"
[[ "$(read_product_version "$repo")" == "$expected" ]]

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# read_product_version accepts exactly one bare SemVer value from VERSION.
mkdir -p "$tmp/valid" "$tmp/no-newline" "$tmp/vprefix" "$tmp/short" "$tmp/space" "$tmp/blank-line"
printf '9.9.9\n' > "$tmp/valid/VERSION"
printf '9.9.9' > "$tmp/no-newline/VERSION"
printf 'v9.9.9\n' > "$tmp/vprefix/VERSION"
printf '9.9\n' > "$tmp/short/VERSION"
printf '9.9.9 \n' > "$tmp/space/VERSION"
printf '9.9.9\n\n' > "$tmp/blank-line/VERSION"
[[ "$(read_product_version "$tmp/valid")" == 9.9.9 ]]
[[ "$(read_product_version "$tmp/no-newline")" == 9.9.9 ]]
for bad in vprefix short space blank-line missing; do
  if read_product_version "$tmp/$bad" >/dev/null 2>&1; then
    printf 'read_product_version accepted the %s VERSION case\n' "$bad" >&2
    exit 1
  fi
done

# Source builds that are not stamped by scripts/build-release.sh report the
# Go fallback versions below, so each must mirror VERSION and be updated in
# the same reviewed pull request as a version bump.
assert_go_default() {
  local file="$1" name="$2"
  if [[ "$(grep -E "^var $name = \"" "$file")" != "var $name = \"$expected\"" ]]; then
    printf 'Go fallback %s in %s does not match VERSION %s\n' "$name" "$file" "$expected" >&2
    exit 1
  fi
}
assert_go_default "$repo/muxlio-core/cmd/muxlio/upgrade.go" CurrentVersion
assert_go_default "$repo/muxlio-core/cmd/muxlio-mcp/main.go" Version
assert_go_default "$repo/muxlio-core/internal/mcp/main.go" Version

# A mismatched release tag supplied to a release build is rejected before any
# build step runs, so this check needs neither Go nor Node.js.
if out="$(MUXLIO_RELEASE_TAG="v${expected}-mismatch" bash "$repo/scripts/build-release.sh" "$tmp/dest" 2>&1)"; then
  echo 'build-release.sh accepted a mismatched release tag' >&2
  exit 1
fi
[[ "$out" == *"does not match VERSION"* ]]

# release-formula.sh validates its bare version argument (and an optional
# MUXLIO_RELEASE_TAG) against VERSION before touching git. Stub git and curl
# on PATH so that, even if a validation regressed, this test could never tag,
# push, or download on a clean checkout.
mkdir -p "$tmp/stubbin"
for stub in git curl; do
  printf '#!/bin/sh\nexit 99\n' > "$tmp/stubbin/$stub"
  chmod +x "$tmp/stubbin/$stub"
done
mismatch_version=9.9.9
[[ "$expected" != 9.9.9 ]] || mismatch_version=8.8.8
formula_out() {
  PATH="$tmp/stubbin:$PATH" bash "$repo/scripts/release-formula.sh" "$@" 2>&1
}
if out="$(formula_out "v$expected")"; then echo 'release-formula.sh accepted a v-prefixed version' >&2; exit 1; fi
[[ "$out" == *"Invalid release version"* ]]
if out="$(formula_out "$mismatch_version")"; then echo 'release-formula.sh accepted a version that disagrees with VERSION' >&2; exit 1; fi
[[ "$out" == *"does not match VERSION"* ]]
if out="$(formula_out "$expected" extra)"; then echo 'release-formula.sh accepted extra arguments' >&2; exit 1; fi
[[ "$out" == *"exactly one bare release version"* ]]
if out="$(MUXLIO_RELEASE_TAG="v$mismatch_version" formula_out "$expected")"; then echo 'release-formula.sh accepted a mismatched release tag' >&2; exit 1; fi
[[ "$out" == *"does not match VERSION"* ]]

# Release builds propagate the same canonical value to every product binary
# and the bundled UI. Keep this contract visible even in fast script tests.
main=false mcp=false adapters=false ui=false
while IFS= read -r line; do
  [[ "$line" == *'-X main.CurrentVersion=$version'* ]] && main=true
  [[ "$line" == *'-X main.Version=$version'* ]] && mcp=true
  [[ "$line" == *'adapter.ReleaseVersion=$version'* ]] && adapters=true
  [[ "$line" == *'MUXLIO_UI_RELEASE_VERSION="$version"'* ]] && ui=true
done < "$repo/scripts/build-release.sh"
[[ "$main" == true && "$mcp" == true && "$adapters" == true && "$ui" == true ]]
echo 'product version validation passed'
