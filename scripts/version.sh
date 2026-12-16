#!/usr/bin/env bash

# Product versions follow SemVer 2.0.0. Inputs are bare versions; release tags
# use the single canonical spelling v<VERSION>.
validate_product_version() {
  local version="${1:-}"
  local prerelease identifier
  local core='(0|[1-9][0-9]*)'
  local identifier='[0-9A-Za-z-]+'
  local identifiers="${identifier}(\\.${identifier})*"
  local version_re="^${core}\\.${core}\\.${core}(-${identifiers})?(\\+${identifiers})?$"
  [[ "$version" =~ $version_re ]] || return 1

  # Strip build metadata first: build identifiers may contain hyphens and
  # leading zeroes (1.2.3+build-01 is valid). SemVer disallows leading zeroes
  # only in numeric prerelease identifiers.
  prerelease="${version%%+*}"
  [[ "$prerelease" == *-* ]] || return 0
  prerelease="${prerelease#*-}"
  local IFS=.
  for identifier in $prerelease; do
    if [[ "$identifier" =~ ^[0-9]+$ && "$identifier" != 0 && "$identifier" == 0* ]]; then
      return 1
    fi
  done
  return 0
}

validate_product_tag() {
  local version="${1:-}" tag="${2:-}"
  validate_product_version "$version" && [[ "$tag" == "v$version" ]]
}

read_product_version_line() {
  local label="$1" version
  # Read to NUL or EOF so trailing newlines survive validation.
  if IFS= read -r -d '' version; then
    printf '%s must contain exactly one line\n' "$label" >&2
    return 1
  fi
  version="${version%$'\n'}"
  if [[ "$version" == *$'\n'* ]]; then
    printf '%s must contain exactly one line\n' "$label" >&2
    return 1
  fi
  if ! validate_product_version "$version"; then
    printf 'Invalid product %s: %s\n' "$label" "$version" >&2
    return 1
  fi
  printf '%s\n' "$version"
}

read_product_version() {
  local repo="${1:-}"
  if [[ ! -f "$repo/VERSION" ]]; then
    printf 'Product VERSION not found: %s\n' "$repo/VERSION" >&2
    return 1
  fi
  read_product_version_line VERSION < "$repo/VERSION"
}
