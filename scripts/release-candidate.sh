#!/usr/bin/env bash
# Resolve and verify a release-candidate identity for the manually dispatched
# release pipeline (.github/workflows/release.yml).
#
# Subcommands:
#   resolve           Pin a reviewed ref/SHA to a full commit on protected
#                     main, derive the product version and changelog entry
#                     from that exact commit, reject tag/version conflicts,
#                     and write a candidate manifest.
#   verify-candidate  Check that a candidate manifest is matched by exactly
#                     the four expected platform archives (bytes, sidecars,
#                     and per-platform manifests) in an artifact directory.
#   artifact-path     Locate one platform archive/manifest pair in an
#                     artifact directory and verify its candidate identity.
#
# `resolve` never writes git refs, tags, or remotes; it only reads them.
# Pass --github-output PATH (usually "$GITHUB_OUTPUT") to additionally
# append `key=value` job outputs for GitHub Actions.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd -- "$script_dir/.." && pwd)"
# shellcheck source=scripts/version.sh
source "$script_dir/version.sh"

platforms=("darwin/arm64" "darwin/amd64" "linux/arm64" "linux/amd64")

usage() {
  cat >&2 <<'EOF'
Usage:
  scripts/release-candidate.sh resolve --repo DIR --ref REF --dry-run true|false
      [--manifest PATH] [--github-output PATH]
      [--main-ref REF] [--upgrade-baseline-commit SHA]
  scripts/release-candidate.sh verify-candidate --manifest PATH
      --artifacts-dir DIR [--expect-dry-run true|false]
  scripts/release-candidate.sh artifact-path --dir DIR --version VERSION
      --os OS --arch ARCH --commit SHA [--github-output PATH]
EOF
}

fail2() { printf '%s\n' "$*" >&2; exit 2; }

# Reject refs that could be parsed as options or carry shell/refspec syntax.
# The value is only ever passed as a quoted git argument, but fail closed on
# anything outside a conservative ref/SHA alphabet.
validate_ref_syntax() {
  local ref="$1" label="$2"
  [[ -n "$ref" ]] || fail2 "$label must not be empty"
  case "$ref" in
    -*) fail2 "$label must not start with '-': $ref" ;;
  esac
  if [[ "$ref" =~ [^A-Za-z0-9._/-] ]] || [[ "$ref" == *".."* ]] || [[ "$ref" == *"//"* ]] \
      || [[ "$ref" == */ ]] || [[ "$ref" == .* ]] || [[ "$ref" == *.lock ]]; then
    fail2 "Invalid $label: $ref"
  fi
}

resolve_git_commit() {
  local repo="$1" ref="$2"
  git -C "$repo" rev-parse --verify --quiet "${ref}^{commit}" 2>/dev/null
}

write_github_output() {
  local path="$1"; shift
  [[ -n "$path" ]] || return 0
  local kv
  for kv in "$@"; do printf '%s\n' "$kv" >> "$path"; done
}

json_get() {
  # json_get FILE field
  node -e "
    const fs = require('fs');
    const doc = JSON.parse(fs.readFileSync(process.argv[1], 'utf8'));
    const value = doc[process.argv[2]];
    if (value === undefined) process.exit(1);
    process.stdout.write(typeof value === 'object' && value !== null ? JSON.stringify(value) : String(value));
  " "$1" "$2"
}

# ---------------------------------------------------------------- resolve ---

cmd_resolve() {
  local repo="" ref="" dry_run="" manifest_path="" github_output=""
  local main_ref="origin/main" baseline_in=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) [[ $# -ge 2 ]] || fail2 "--repo requires a value"; repo="$2"; shift 2 ;;
      --ref) [[ $# -ge 2 ]] || fail2 "--ref requires a value"; ref="$2"; shift 2 ;;
      --dry-run) [[ $# -ge 2 ]] || fail2 "--dry-run requires a value"; dry_run="$2"; shift 2 ;;
      --manifest) [[ $# -ge 2 ]] || fail2 "--manifest requires a value"; manifest_path="$2"; shift 2 ;;
      --github-output) [[ $# -ge 2 ]] || fail2 "--github-output requires a value"; github_output="$2"; shift 2 ;;
      --main-ref) [[ $# -ge 2 ]] || fail2 "--main-ref requires a value"; main_ref="$2"; shift 2 ;;
      --upgrade-baseline-commit) [[ $# -ge 2 ]] || fail2 "--upgrade-baseline-commit requires a value"; baseline_in="$2"; shift 2 ;;
      *) fail2 "Unknown resolve argument: $1" ;;
    esac
  done
  [[ -n "$repo" ]] || fail2 "resolve requires --repo DIR"
  [[ -n "$ref" ]] || fail2 "resolve requires --ref REF (the reviewed candidate commit or ref)"
  case "$dry_run" in
    true|false) ;;
    *) echo "--dry-run must be exactly 'true' or 'false' (default safe behavior is true), got: $dry_run" >&2; exit 2 ;;
  esac
  case "$repo" in /*) ;; *) echo "--repo must be an absolute path" >&2; exit 2 ;; esac
  validate_ref_syntax "$ref" "candidate ref"
  validate_ref_syntax "$main_ref" "main ref"
  git -C "$repo" rev-parse --git-dir >/dev/null 2>&1 || { echo "Not a git repository: $repo" >&2; exit 1; }

  local main_sha
  main_sha="$(resolve_git_commit "$repo" "$main_ref")" \
    || { echo "Protected main ref does not resolve: $main_ref (fetch it first, e.g. fetch-depth: 0)" >&2; exit 1; }

  local commit
  commit="$(resolve_git_commit "$repo" "$ref")" \
    || { echo "Candidate ref does not resolve to a commit: $ref" >&2; exit 1; }

  # Only candidates already on protected main may be released. Ancestry is
  # checked at dispatch time against the fetched main ref, and the full SHA
  # (never the input spelling) is what every later job pins.
  if ! git -C "$repo" merge-base --is-ancestor "$commit" "$main_sha"; then
    echo "Candidate $commit ($ref) is not an ancestor of protected main $main_ref ($main_sha); refusing" >&2
    exit 1
  fi

  # Version and changelog are read from the candidate commit itself, not
  # from the dispatch checkout, so a moved branch cannot change identity.
  local version_raw
  version_raw="$(git -C "$repo" show "$commit:VERSION" 2>/dev/null)" \
    || { echo "No VERSION file at candidate commit $commit" >&2; exit 1; }
  local version="${version_raw%%$'\n'*}"
  # `git show` output must be exactly one bare SemVer line.
  if [[ "$version_raw" != "$version" && "$version_raw" != "$version"$'\n'* ]] \
      || [[ "$(printf '%s' "$version_raw" | wc -l | tr -d ' ')" != "0" && -n "$(printf '%s\n' "$version_raw" | tail -n +2)" ]]; then
    echo "VERSION at $commit must contain exactly one line" >&2
    exit 1
  fi
  if ! validate_product_version "$version"; then
    echo "Invalid product VERSION at candidate commit $commit: $version" >&2
    exit 1
  fi

  local changelog
  changelog="$(git -C "$repo" show "$commit:CHANGELOG.md" 2>/dev/null)" \
    || { echo "No CHANGELOG.md at candidate commit $commit" >&2; exit 1; }
  local escaped
  escaped="$(printf '%s' "$version" | sed 's/[+.]/\\&/g')"
  if ! printf '%s\n' "$changelog" | grep -Eq "^## ${escaped}([[:space:]]|$)"; then
    echo "CHANGELOG.md at $commit has no release entry heading for version $version (expected '## $version ...')" >&2
    exit 1
  fi

  local without_build="${version%%+*}"
  local prerelease=false
  [[ "$without_build" == *-* ]] && prerelease=true
  local tag="v$version"

  # Tag/version conflicts. A tag already naming this version at a different
  # commit is a hard conflict. The same tag at this exact commit is recorded
  # for publication planning (resume / idempotent re-run), never moved.
  local tagged_at=""
  if [[ -n "$(git -C "$repo" rev-parse -q --verify "refs/tags/$tag" 2>/dev/null)" ]]; then
    tagged_at="$(git -C "$repo" rev-parse "$tag^{commit}")"
  fi
  if [[ -z "$tagged_at" ]] && git -C "$repo" remote get-url origin >/dev/null 2>&1; then
    # Advisory remote check for tags not yet fetched. Failure to query the
    # remote is not fatal: the fetched tags above remain authoritative.
    local remote_line remote_sha=""
    if remote_line="$(git -C "$repo" ls-remote --tags origin "refs/tags/$tag" "refs/tags/$tag^{}" 2>/dev/null)"; then
      while IFS=$'\t' read -r sha refname; do
        [[ "$refname" == *'^{}' ]] && remote_sha="$sha"
        [[ -z "$remote_sha" ]] && remote_sha="$sha"
      done <<< "$remote_line"
    else
      echo "warning: could not query remote tags for $tag; relying on fetched tags" >&2
    fi
    tagged_at="$remote_sha"
  fi
  # A tag at a *different* commit is a hard conflict: published tags are
  # never moved. A tag already at this exact commit is recorded instead of
  # rejected, so that re-running the separately permissioned publishing job
  # can resume an identical draft or recognize an identical published
  # release. The publishing job re-verifies tag, release, manifest, and
  # asset byte identity and fails closed on any conflict; resolution alone
  # publishes nothing.
  local existing_tag_at_candidate=false
  if [[ -n "$tagged_at" ]]; then
    if [[ "$tagged_at" == "$commit" ]]; then
      existing_tag_at_candidate=true
      echo "Note: tag $tag already exists at candidate commit $commit; publication planning will verify release/asset identity before resuming or succeeding idempotently" >&2
    else
      echo "Release conflict: tag $tag already exists at $tagged_at, not candidate commit $commit" >&2
      exit 1
    fi
  fi
  local existing_tags_at_commit
  # List the tags (other than v$version) that point at this commit. grep exits
  # non-zero when it filters out everything or gets no input, so tolerate that
  # under `set -euo pipefail`; an empty result means no conflicting tags.
  existing_tags_at_commit="$(git -C "$repo" tag --points-at "$commit" 2>/dev/null | grep -vx "$tag" | tr '\n' ' ' | sed 's/ *$//' || true)"
  if [[ -n "$existing_tags_at_commit" ]]; then
    echo "Release conflict: candidate commit $commit is already tagged ($existing_tags_at_commit) but VERSION is $version (tag $tag)" >&2
    exit 1
  fi

  # Optional pinned upgrade baseline: an older commit on main, recorded in
  # the manifest so the upgrade-compatibility job can build from it. An
  # absent baseline is recorded explicitly; that job refuses to claim
  # cross-version compatibility without one.
  local baseline_commit="" baseline_status="missing"
  if [[ -n "$baseline_in" ]]; then
    validate_ref_syntax "$baseline_in" "upgrade baseline commit"
    baseline_commit="$(resolve_git_commit "$repo" "$baseline_in")" \
      || { echo "Upgrade baseline does not resolve to a commit: $baseline_in" >&2; exit 1; }
    if [[ "$baseline_commit" == "$commit" ]]; then
      echo "Upgrade baseline must be older than the candidate, not the candidate itself: $baseline_commit" >&2
      exit 1
    fi
    if ! git -C "$repo" merge-base --is-ancestor "$baseline_commit" "$commit"; then
      echo "Upgrade baseline $baseline_commit is not an ancestor of candidate $commit; refusing" >&2
      exit 1
    fi
    baseline_status="supplied"
  fi

  local candidate_id="${version}-${commit}"
  local manifest_json
  manifest_json="$(node -e "
    const [version, tag, commitSha, mainSha, requestedRef, dryRun, prerelease, baseline, baselineStatus, candidateId, existingTagAtCandidate] = process.argv.slice(1);
    const platformList = process.argv.slice(12);
    const manifest = {
      schemaVersion: '1',
      kind: 'muxlio-release-candidate',
      candidateId,
      requestedRef,
      commitSha,
      mainSha,
      version,
      tag,
      prerelease: prerelease === 'true',
      dryRun: dryRun === 'true',
      upgradeBaselineCommit: baselineStatus === 'supplied' ? baseline : null,
      upgradeBaselineStatus: baselineStatus,
      existingTagAtCandidate: existingTagAtCandidate === 'true',
      platforms: platformList,
    };
    process.stdout.write(JSON.stringify(manifest, null, 2) + '\n');
  " "$version" "$tag" "$commit" "$main_sha" "$ref" "$dry_run" "$prerelease" "$baseline_commit" "$baseline_status" "$candidate_id" "$existing_tag_at_candidate" "${platforms[@]}")"

  if [[ -n "$manifest_path" ]]; then
    case "$manifest_path" in /*) ;; *) echo "--manifest must be an absolute path" >&2; exit 2 ;; esac
    mkdir -p "$(dirname -- "$manifest_path")"
    printf '%s' "$manifest_json" > "$manifest_path"
    echo "Candidate manifest written: $manifest_path" >&2
  fi
  write_github_output "$github_output" \
    "commit=$commit" \
    "version=$version" \
    "tag=$tag" \
    "prerelease=$prerelease" \
    "dry_run=$dry_run" \
    "candidate_id=$candidate_id" \
    "upgrade_baseline_commit=$baseline_commit" \
    "upgrade_baseline_status=$baseline_status" \
    "existing_tag_at_candidate=$existing_tag_at_candidate"
  printf '%s' "$manifest_json"
}

# --------------------------------------------------------- verify-candidate -

cmd_verify_candidate() {
  local manifest_path="" artifacts_dir="" expect_dry_run=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --manifest) [[ $# -ge 2 ]] || fail2 "--manifest requires a value"; manifest_path="$2"; shift 2 ;;
      --artifacts-dir) [[ $# -ge 2 ]] || fail2 "--artifacts-dir requires a value"; artifacts_dir="$2"; shift 2 ;;
      --expect-dry-run) [[ $# -ge 2 ]] || fail2 "--expect-dry-run requires a value"; expect_dry_run="$2"; shift 2 ;;
      *) fail2 "Unknown verify-candidate argument: $1" ;;
    esac
  done
  [[ -n "$manifest_path" && -f "$manifest_path" ]] || { echo "Candidate manifest not found: ${manifest_path:-<unset>}" >&2; exit 1; }
  [[ -n "$artifacts_dir" && -d "$artifacts_dir" ]] || { echo "Artifacts directory not found: ${artifacts_dir:-<unset>}" >&2; exit 1; }
  case "$expect_dry_run" in "") ;; true|false) ;; *) echo "--expect-dry-run must be 'true' or 'false'" >&2; exit 2 ;; esac

  local version commit tag prerelease dry_run baseline_status candidate_id main_sha baseline_commit
  version="$(json_get "$manifest_path" version)" || { echo "Candidate manifest is not valid JSON or lacks version" >&2; exit 1; }
  commit="$(json_get "$manifest_path" commitSha)" || { echo "Candidate manifest lacks commitSha" >&2; exit 1; }
  tag="$(json_get "$manifest_path" tag)" || { echo "Candidate manifest lacks tag" >&2; exit 1; }
  prerelease="$(json_get "$manifest_path" prerelease)" || { echo "Candidate manifest lacks prerelease" >&2; exit 1; }
  dry_run="$(json_get "$manifest_path" dryRun)" || { echo "Candidate manifest lacks dryRun" >&2; exit 1; }
  baseline_status="$(json_get "$manifest_path" upgradeBaselineStatus || true)"
  candidate_id="$(json_get "$manifest_path" candidateId || true)"
  main_sha="$(json_get "$manifest_path" mainSha || true)"
  baseline_commit="$(json_get "$manifest_path" upgradeBaselineCommit || true)"

  local errors=()
  local kind schema manifest_platforms
  kind="$(json_get "$manifest_path" kind || true)"
  schema="$(json_get "$manifest_path" schemaVersion || true)"
  manifest_platforms="$(json_get "$manifest_path" platforms || true)"
  [[ "$kind" == "muxlio-release-candidate" ]] || errors+=("manifest kind is '$kind', expected muxlio-release-candidate")
  [[ "$schema" == "1" ]] || errors+=("manifest schemaVersion is '$schema', expected 1")
  validate_product_version "$version" || errors+=("manifest version is not valid SemVer: $version")
  [[ "$tag" == "v$version" ]] || errors+=("manifest tag '$tag' is not v$version")
  [[ "$commit" =~ ^[0-9a-f]{40}$ ]] || errors+=("manifest commitSha is not a full 40-hex SHA: $commit")
  local expected_prerelease=false
  [[ "${version%%+*}" == *-* ]] && expected_prerelease=true
  [[ "$prerelease" == "$expected_prerelease" ]] || errors+=("manifest prerelease=$prerelease disagrees with version $version (expected $expected_prerelease)")
  if [[ -n "$expect_dry_run" && "$dry_run" != "$expect_dry_run" ]]; then
    errors+=("manifest dryRun=$dry_run does not match expected dry-run=$expect_dry_run")
  fi
  # Candidate identity must be self-consistent: candidateId and mainSha are
  # recorded provenance that a tampered manifest could otherwise rewrite.
  [[ "$candidate_id" == "${version}-${commit}" ]] \
    || errors+=("manifest candidateId is '$candidate_id', expected ${version}-${commit}")
  [[ "$main_sha" =~ ^[0-9a-f]{40}$ ]] \
    || errors+=("manifest mainSha is not a full 40-hex SHA: $main_sha")
  # existingTagAtCandidate is recorded at resolve time (an identical tag may
  # already exist for resume/idempotency). When present it must be a boolean;
  # publication re-verifies the actual tag/release identity regardless.
  local existing_tag_flag
  existing_tag_flag="$(json_get "$manifest_path" existingTagAtCandidate || true)"
  case "$existing_tag_flag" in
    true|false|"") ;;
    *) errors+=("manifest existingTagAtCandidate is '$existing_tag_flag', expected true or false") ;;
  esac
  # The upgrade baseline record must agree with itself: a supplied baseline
  # needs a distinct full SHA; a missing baseline must record null. Without
  # this a manifest could claim baseline evidence that was never supplied.
  case "$baseline_status" in
    supplied)
      [[ "$baseline_commit" =~ ^[0-9a-f]{40}$ ]] \
        || errors+=("manifest upgrade baseline status is supplied but upgradeBaselineCommit is '$baseline_commit', expected a full 40-hex SHA")
      [[ "$baseline_commit" != "$commit" ]] \
        || errors+=("manifest upgrade baseline is the candidate itself ($commit)")
      ;;
    missing)
      [[ "$baseline_commit" == "null" ]] \
        || errors+=("manifest upgrade baseline status is missing but upgradeBaselineCommit is '$baseline_commit', expected null")
      ;;
    *)
      errors+=("manifest upgradeBaselineStatus is '$baseline_status', expected supplied or missing")
      ;;
  esac
  local expected_platforms_json
  expected_platforms_json="$(printf '"%s",' "${platforms[@]}" | sed 's/,$//')"
  [[ "$manifest_platforms" == "[$expected_platforms_json]" ]] \
    || errors+=("manifest platforms are $manifest_platforms, expected the four release platforms")

  # Every expected platform archive must be present exactly once, with a
  # matching sidecar and a per-platform manifest for this candidate.
  local platform archive_name found_count archive manifest_file checksum_file sidecar_sha actual_sha p_version p_commit p_os p_arch
  local -a expected_names=()
  for platform in "${platforms[@]}"; do
    local os="${platform%%/*}" arch="${platform##*/}"
    archive_name="muxlio_${version}_${os}_${arch}.tar.gz"
    expected_names+=("$archive_name")
    found_count="$(find "$artifacts_dir" -type f -name "$archive_name" | wc -l | tr -d ' ')"
    if [[ "$found_count" == "0" ]]; then
      errors+=("missing platform archive: $platform ($archive_name)")
      continue
    fi
    if [[ "$found_count" != "1" ]]; then
      errors+=("duplicate platform archives for $platform ($archive_name): $found_count copies")
      continue
    fi
    archive="$(find "$artifacts_dir" -type f -name "$archive_name" | head -1)"
    manifest_file="${archive%.tar.gz}.manifest.json"
    checksum_file="${archive}.sha256"
    if [[ ! -f "$manifest_file" ]]; then
      errors+=("missing per-platform manifest for $platform: $manifest_file")
      continue
    fi
    if [[ ! -f "$checksum_file" ]]; then
      errors+=("missing SHA-256 sidecar for $platform: $checksum_file")
      continue
    fi
    sidecar_sha="$(awk '{print $1}' "$checksum_file")"
    actual_sha="$(shasum -a 256 "$archive" | awk '{print $1}')"
    [[ "$sidecar_sha" == "$actual_sha" ]] \
      || errors+=("archive checksum mismatch for $platform: sidecar $sidecar_sha != actual $actual_sha")
    p_version="$(json_get "$manifest_file" productVersion || true)"
    p_commit="$(json_get "$manifest_file" commitSha || true)"
    p_os="$(json_get "$manifest_file" os || true)"
    p_arch="$(json_get "$manifest_file" arch || true)"
    [[ "$p_version" == "$version" ]] || errors+=("$platform manifest productVersion is '$p_version', expected $version")
    [[ "$p_commit" == "$commit" ]] || errors+=("$platform manifest commitSha is '$p_commit', expected candidate $commit")
    [[ "$p_os" == "$os" && "$p_arch" == "$arch" ]] || errors+=("$platform manifest targets ${p_os}/${p_arch}, expected $platform")
  done

  # Any other versioned archive in the bundle is a wrong-candidate or
  # duplicate-version artifact and must block publication too.
  local extra
  while IFS= read -r extra; do
    [[ -n "$extra" ]] || continue
    local base expected match=false
    base="$(basename -- "$extra")"
    for expected in "${expected_names[@]}"; do [[ "$base" == "$expected" ]] && match=true; done
    [[ "$match" == true ]] || errors+=("unexpected archive in candidate bundle: $base")
  done < <(find "$artifacts_dir" -type f -name 'muxlio_*.tar.gz')

  if [[ ${#errors[@]} -gt 0 ]]; then
    printf 'Candidate verification failed:\n' >&2
    printf '  - %s\n' "${errors[@]}" >&2
    exit 1
  fi
  printf 'Candidate verification passed: %s tag=%s prerelease=%s dryRun=%s baseline=%s platforms=%s\n' \
    "$commit" "$tag" "$prerelease" "$dry_run" "${baseline_status:-missing}" "${platforms[*]}"
}

# ------------------------------------------------------------ artifact-path -

cmd_artifact_path() {
  local dir="" version="" os="" arch="" commit="" github_output=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --dir) [[ $# -ge 2 ]] || fail2 "--dir requires a value"; dir="$2"; shift 2 ;;
      --version) [[ $# -ge 2 ]] || fail2 "--version requires a value"; version="$2"; shift 2 ;;
      --os) [[ $# -ge 2 ]] || fail2 "--os requires a value"; os="$2"; shift 2 ;;
      --arch) [[ $# -ge 2 ]] || fail2 "--arch requires a value"; arch="$2"; shift 2 ;;
      --commit) [[ $# -ge 2 ]] || fail2 "--commit requires a value"; commit="$2"; shift 2 ;;
      --github-output) [[ $# -ge 2 ]] || fail2 "--github-output requires a value"; github_output="$2"; shift 2 ;;
      *) fail2 "Unknown artifact-path argument: $1" ;;
    esac
  done
  [[ -n "$dir" && -d "$dir" ]] || { echo "Artifact directory not found: ${dir:-<unset>}" >&2; exit 1; }
  validate_product_version "$version" || { echo "Invalid --version: $version" >&2; exit 2; }
  case "${os}/${arch}" in
    darwin/arm64|darwin/amd64|linux/arm64|linux/amd64) ;;
    *) echo "Unsupported platform: ${os}/${arch}" >&2; exit 2 ;;
  esac
  [[ "$commit" =~ ^[0-9a-f]{40}$ ]] || { echo "--commit must be a full 40-hex SHA, got: $commit" >&2; exit 2; }

  local archive_name="muxlio_${version}_${os}_${arch}.tar.gz"
  local count archive manifest_file checksum_file p_version p_commit p_os p_arch sidecar_sha actual_sha
  count="$(find "$dir" -type f -name "$archive_name" | wc -l | tr -d ' ')"
  [[ "$count" == "1" ]] || { echo "Expected exactly one $archive_name under $dir, found $count" >&2; exit 1; }
  archive="$(find "$dir" -type f -name "$archive_name" | head -1)"
  manifest_file="${archive%.tar.gz}.manifest.json"
  checksum_file="${archive}.sha256"
  [[ -f "$manifest_file" ]] || { echo "Missing per-platform manifest: $manifest_file" >&2; exit 1; }
  [[ -f "$checksum_file" ]] || { echo "Missing SHA-256 sidecar: $checksum_file" >&2; exit 1; }
  p_version="$(json_get "$manifest_file" productVersion || true)"
  p_commit="$(json_get "$manifest_file" commitSha || true)"
  p_os="$(json_get "$manifest_file" os || true)"
  p_arch="$(json_get "$manifest_file" arch || true)"
  [[ "$p_version" == "$version" ]] || { echo "Archive manifest version '$p_version' != candidate version $version" >&2; exit 1; }
  [[ "$p_commit" == "$commit" ]] || { echo "Archive manifest commit '$p_commit' != candidate commit $commit" >&2; exit 1; }
  # The manifest inside the archive must target the requested platform, not
  # merely sit next to a correctly named file; consumers that extract the
  # archive directly (upgrade/real-agent jobs) rely on this check.
  [[ "$p_os" == "$os" && "$p_arch" == "$arch" ]] || { echo "Archive manifest platform '${p_os}/${p_arch}' != requested ${os}/${arch}" >&2; exit 1; }
  # Bytes must match the sidecar before any consumer extracts them.
  sidecar_sha="$(awk '{print $1}' "$checksum_file")"
  actual_sha="$(shasum -a 256 "$archive" | awk '{print $1}')"
  [[ "$sidecar_sha" == "$actual_sha" ]] || { echo "Archive checksum mismatch: sidecar $sidecar_sha != actual $actual_sha for $archive" >&2; exit 1; }
  write_github_output "$github_output" "archive=$archive" "manifest=$manifest_file" "checksum=$checksum_file"
  printf '%s\n' "$archive"
}

main() {
  [[ $# -ge 1 ]] || { usage; exit 2; }
  local command="$1"; shift
  case "$command" in
    resolve) cmd_resolve "$@" ;;
    verify-candidate) cmd_verify_candidate "$@" ;;
    artifact-path) cmd_artifact_path "$@" ;;
    -h|--help|help) usage ;;
    *) echo "Unknown subcommand: $command" >&2; usage; exit 2 ;;
  esac
}

main "$@"
