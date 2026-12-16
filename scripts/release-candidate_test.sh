#!/usr/bin/env bash
# Fixture tests for scripts/release-candidate.sh, the upgrade gate in
# scripts/release-ci-checks.sh, and the static shape of
# .github/workflows/release.yml. Uses throwaway git repositories only; no
# tags are pushed and nothing outside the temp directory is written.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
candidate_script="$repo/scripts/release-candidate.sh"
checks_script="$repo/scripts/release-ci-checks.sh"
workflow="$repo/.github/workflows/release.yml"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass_count=0
ok() { pass_count=$((pass_count + 1)); printf 'ok %d - %s\n' "$pass_count" "$1"; }

tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT

run_resolve() {
  # run_resolve <repo> <ref> <dry_run> <manifest> [out-file] [extra args...]
  local r="$1" ref="$2" dry="$3" manifest="$4"; shift 4
  bash "$candidate_script" resolve --repo "$r" --ref "$ref" --dry-run "$dry" \
    --main-ref main --manifest "$manifest" "$@" >"$tmp/last-stdout.json" 2>"$tmp/last-stderr.txt"
}

expect_resolve_fail() {
  # expect_resolve_fail <label> <pattern> <args... passed to resolve>
  local label="$1" pattern="$2"; shift 2
  if bash "$candidate_script" resolve --main-ref main "$@" >"$tmp/last-stdout.json" 2>"$tmp/last-stderr.txt"; then
    fail "$label: resolve unexpectedly succeeded"
  fi
  grep -Eq "$pattern" "$tmp/last-stderr.txt" \
    || fail "$label: stderr did not match /$pattern/: $(cat "$tmp/last-stderr.txt")"
  ok "$label"
}

manifest_field() { node -e "process.stdout.write(String(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8'))[process.argv[2]]))" "$1" "$2"; }

# ── Fixture repository ───────────────────────────────────────────────────────

fixture="$tmp/fixture"
mkdir -p "$fixture"
git -C "$fixture" init -q -b main
git -C "$fixture" config user.email test@example.invalid
git -C "$fixture" config user.name "Release Candidate Test"

commit_file() {
  # commit_file <message> <version> <changelog-heading-version>
  printf '%s\n' "$2" > "$fixture/VERSION"
  cat > "$fixture/CHANGELOG.md" <<EOF
# Changelog

## Unreleased

### Features

- Fixture entry.

## $3 — fixture release

### Features

- Fixture release.
EOF
  git -C "$fixture" add VERSION CHANGELOG.md
  git -C "$fixture" commit -q -m "$1"
}

commit_file "release 1.2.3" "1.2.3" "1.2.3"
c_stable="$(git -C "$fixture" rev-parse HEAD)"
commit_file "release 1.3.0-rc.1" "1.3.0-rc.1" "1.3.0-rc.1"
c_rc="$(git -C "$fixture" rev-parse HEAD)"

git -C "$fixture" checkout -q -b feature "$c_stable"
commit_file "feature release" "1.9.9" "1.9.9"
c_feature="$(git -C "$fixture" rev-parse HEAD)"
git -C "$fixture" checkout -q main

# ── Resolution: stable candidate by full SHA ─────────────────────────────────

run_resolve "$fixture" "$c_stable" true "$tmp/stable.json"
[[ "$(manifest_field "$tmp/stable.json" commitSha)" == "$c_stable" ]] || fail "stable commitSha"
[[ "$(manifest_field "$tmp/stable.json" version)" == "1.2.3" ]] || fail "stable version"
[[ "$(manifest_field "$tmp/stable.json" tag)" == "v1.2.3" ]] || fail "stable tag"
[[ "$(manifest_field "$tmp/stable.json" prerelease)" == "false" ]] || fail "stable prerelease"
[[ "$(manifest_field "$tmp/stable.json" dryRun)" == "true" ]] || fail "stable dryRun"
[[ "$(manifest_field "$tmp/stable.json" upgradeBaselineStatus)" == "missing" ]] || fail "stable baseline status"
[[ "$(manifest_field "$tmp/stable.json" upgradeBaselineCommit)" == "null" ]] || fail "stable baseline commit"
ok "stable candidate resolves by full SHA with derived version/tag"

# ── Resolution: prerelease by branch ref, short SHA pins full SHA ────────────

run_resolve "$fixture" main false "$tmp/rc.json"
[[ "$(manifest_field "$tmp/rc.json" commitSha)" == "$c_rc" ]] || fail "rc commitSha"
[[ "$(manifest_field "$tmp/rc.json" version)" == "1.3.0-rc.1" ]] || fail "rc version"
[[ "$(manifest_field "$tmp/rc.json" prerelease)" == "true" ]] || fail "rc prerelease"
[[ "$(manifest_field "$tmp/rc.json" dryRun)" == "false" ]] || fail "rc dryRun"
ok "prerelease candidate resolves by ref with prerelease status recorded"

run_resolve "$fixture" "${c_stable:0:8}" true "$tmp/short.json"
[[ "$(manifest_field "$tmp/short.json" commitSha)" == "$c_stable" ]] || fail "short SHA did not pin full SHA"
ok "short SHA input is pinned to the full candidate SHA"

# ── Resolution: GitHub outputs ───────────────────────────────────────────────

bash "$candidate_script" resolve --repo "$fixture" --ref "$c_stable" --dry-run true \
  --main-ref main --manifest "$tmp/out.json" --github-output "$tmp/gh-output.txt" >/dev/null
for expected in "commit=$c_stable" "version=1.2.3" "tag=v1.2.3" "prerelease=false" "dry_run=true" "candidate_id=1.2.3-$c_stable"; do
  grep -Fxq "$expected" "$tmp/gh-output.txt" || fail "github output missing: $expected"
done
ok "resolve emits candidate GitHub outputs bound to commit/version"

# ── Resolution: ancestry and ref safety ──────────────────────────────────────

expect_resolve_fail "non-main candidate is rejected" "not an ancestor of protected main" \
  --repo "$fixture" --ref "$c_feature" --dry-run true
expect_resolve_fail "unknown ref is rejected" "does not resolve" \
  --repo "$fixture" --ref no-such-ref --dry-run true
expect_resolve_fail "shell-metacharacter ref is rejected" "Invalid candidate ref" \
  --repo "$fixture" --ref 'main;touch' --dry-run true
expect_resolve_fail "option-like ref is rejected" "must not start" \
  --repo "$fixture" --ref --upload-pack=x --dry-run true
if bash "$candidate_script" resolve --repo "$fixture" --ref "$c_stable" --dry-run yes --main-ref main >"$tmp/last-stdout.json" 2>"$tmp/last-stderr.txt"; then
  fail "invalid dry-run value accepted"
fi
grep -q "exactly 'true' or 'false'" "$tmp/last-stderr.txt" || fail "dry-run validation message"
ok "invalid dry-run value is rejected (safe default is explicit true/false)"

# ── Resolution: changelog and VERSION at the candidate ───────────────────────

git -C "$fixture" checkout -q -B main "$c_rc"
printf '%s\n' "2.0.0" > "$fixture/VERSION"
cat > "$fixture/CHANGELOG.md" <<'EOF'
# Changelog

## Unreleased

### Features

- No 2.0.0 entry here yet.
EOF
git -C "$fixture" add VERSION CHANGELOG.md
git -C "$fixture" commit -q -m "version without changelog entry"
c_no_changelog="$(git -C "$fixture" rev-parse HEAD)"
expect_resolve_fail "missing changelog entry is rejected" "no release entry heading" \
  --repo "$fixture" --ref "$c_no_changelog" --dry-run true

printf '%s\n' "not-semver" > "$fixture/VERSION"
git -C "$fixture" add VERSION
git -C "$fixture" commit -q -m "bad version"
c_bad_version="$(git -C "$fixture" rev-parse HEAD)"
expect_resolve_fail "invalid VERSION at candidate is rejected" "Invalid product VERSION" \
  --repo "$fixture" --ref "$c_bad_version" --dry-run true
git -C "$fixture" update-ref refs/heads/main "$c_rc"
printf '1.3.0-rc.1\n\n' > "$fixture/VERSION"
git -C "$fixture" add VERSION
git -C "$fixture" commit -q -m "VERSION with a trailing blank line"
expect_resolve_fail "candidate with a trailing blank VERSION line is rejected" "VERSION .*must contain exactly one line" \
  --repo "$fixture" --ref main --dry-run true
git -C "$fixture" update-ref refs/heads/main "$c_rc"

# ── Resolution: tag conflicts and same-candidate retries ─────────────────────

git -C "$fixture" tag v1.2.3 "$c_rc"
expect_resolve_fail "tag for version at a different commit conflicts" "Release conflict.*already exists" \
  --repo "$fixture" --ref "$c_stable" --dry-run true
git -C "$fixture" tag -d v1.2.3 >/dev/null
git -C "$fixture" tag v1.2.3 "$c_stable"
run_resolve "$fixture" "$c_stable" true "$tmp/tag-at-candidate.json"
[[ "$(manifest_field "$tmp/tag-at-candidate.json" existingTagAtCandidate)" == "true" ]] || fail "existing candidate tag was not recorded"
ok "tag for version at the candidate is recorded for safe resume/idempotency"
git -C "$fixture" tag -d v1.2.3 >/dev/null
git -C "$fixture" tag v9.9.9 "$c_stable"
expect_resolve_fail "candidate already tagged with another version conflicts" "already tagged" \
  --repo "$fixture" --ref "$c_stable" --dry-run true
git -C "$fixture" tag -d v9.9.9 >/dev/null
run_resolve "$fixture" "$c_stable" true "$tmp/stable-again.json"
ok "candidate resolves cleanly once conflicting tags are removed"

# ── Resolution: upgrade baseline ─────────────────────────────────────────────

run_resolve "$fixture" "$c_rc" true "$tmp/with-baseline.json" --upgrade-baseline-commit "$c_stable"
[[ "$(manifest_field "$tmp/with-baseline.json" upgradeBaselineCommit)" == "$c_stable" ]] || fail "baseline commit"
[[ "$(manifest_field "$tmp/with-baseline.json" upgradeBaselineStatus)" == "supplied" ]] || fail "baseline status"
ok "older on-main baseline commit is recorded in the candidate manifest"

expect_resolve_fail "baseline equal to candidate is rejected" "must be older" \
  --repo "$fixture" --ref "$c_rc" --dry-run true --upgrade-baseline-commit "$c_rc"
expect_resolve_fail "non-ancestor baseline is rejected" "not an ancestor of candidate" \
  --repo "$fixture" --ref "$c_rc" --dry-run true --upgrade-baseline-commit "$c_feature"

# ── verify-candidate fixtures ────────────────────────────────────────────────

make_platform_artifact() {
  # make_platform_artifact <dir> <version> <commit> <os> <arch> [manifest-commit]
  local dir="$1" ver="$2" sha_in="$3" os="$4" arch="$5" man_commit="${6:-$3}"
  mkdir -p "$dir"
  local name="muxlio_${ver}_${os}_${arch}"
  printf 'fixture archive bytes for %s %s\n' "$os" "$arch" > "$dir/${name}.tar.gz"
  cat > "$dir/${name}.manifest.json" <<EOF
{"schemaVersion":"1","productVersion":"$ver","commitSha":"$man_commit","os":"$os","arch":"$arch","runtimeRequirements":{"node":">=20"},"components":{},"files":[]}
EOF
  (cd "$dir" && shasum -a 256 "${name}.tar.gz" > "${name}.tar.gz.sha256")
}

artifacts="$tmp/artifacts"
for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  make_platform_artifact "$artifacts" "1.2.3" "$c_stable" "${platform%%/*}" "${platform##*/}"
done

bash "$candidate_script" verify-candidate --manifest "$tmp/stable.json" \
  --artifacts-dir "$artifacts" --expect-dry-run true >"$tmp/verify-out.txt" 2>&1 \
  || fail "verify-candidate rejected a complete fixture bundle: $(cat "$tmp/verify-out.txt")"
grep -q "Candidate verification passed" "$tmp/verify-out.txt" || fail "verify-candidate success message"
ok "verify-candidate accepts a complete four-platform bundle"

expect_verify_fail() {
  local label="$1" pattern="$2"; shift 2
  if bash "$candidate_script" verify-candidate "$@" >"$tmp/verify-out.txt" 2>&1; then
    fail "$label: verify-candidate unexpectedly succeeded"
  fi
  grep -Eq "$pattern" "$tmp/verify-out.txt" || fail "$label: output did not match /$pattern/: $(cat "$tmp/verify-out.txt")"
  ok "$label"
}

missing_dir="$tmp/missing"
cp -R "$artifacts" "$missing_dir"
rm "$missing_dir/muxlio_1.2.3_linux_arm64.tar.gz"
expect_verify_fail "missing platform blocks verification" "missing platform archive: linux/arm64" \
  --manifest "$tmp/stable.json" --artifacts-dir "$missing_dir"

wrong_commit_dir="$tmp/wrong-commit"
cp -R "$artifacts" "$wrong_commit_dir"
make_platform_artifact "$wrong_commit_dir" "1.2.3" "$c_stable" darwin arm64 "$c_rc"
expect_verify_fail "wrong-commit platform manifest blocks verification" "manifest commitSha" \
  --manifest "$tmp/stable.json" --artifacts-dir "$wrong_commit_dir"

corrupt_dir="$tmp/corrupt"
cp -R "$artifacts" "$corrupt_dir"
printf 'tampered\n' >> "$corrupt_dir/muxlio_1.2.3_darwin_arm64.tar.gz"
expect_verify_fail "corrupted archive bytes block verification" "checksum mismatch" \
  --manifest "$tmp/stable.json" --artifacts-dir "$corrupt_dir"

expect_verify_fail "dry-run mismatch blocks verification" "does not match expected dry-run" \
  --manifest "$tmp/stable.json" --artifacts-dir "$artifacts" --expect-dry-run false

tampered_manifest="$tmp/tampered.json"
node -e "const fs=require('fs');const m=JSON.parse(fs.readFileSync(process.argv[1],'utf8'));m.prerelease=true;fs.writeFileSync(process.argv[2],JSON.stringify(m))" "$tmp/stable.json" "$tampered_manifest"
expect_verify_fail "tampered prerelease status blocks verification" "prerelease" \
  --manifest "$tampered_manifest" --artifacts-dir "$artifacts"

tampered_baseline="$tmp/tampered-baseline.json"
node -e "const fs=require('fs');const m=JSON.parse(fs.readFileSync(process.argv[1],'utf8'));m.upgradeBaselineStatus='supplied';fs.writeFileSync(process.argv[2],JSON.stringify(m))" "$tmp/stable.json" "$tampered_baseline"
expect_verify_fail "baseline claimed without a supplied commit blocks verification" "upgrade baseline" \
  --manifest "$tampered_baseline" --artifacts-dir "$artifacts"

tampered_candidate_id="$tmp/tampered-candidate-id.json"
node -e "const fs=require('fs');const m=JSON.parse(fs.readFileSync(process.argv[1],'utf8'));m.candidateId='9.9.9-deadbeef';fs.writeFileSync(process.argv[2],JSON.stringify(m))" "$tmp/stable.json" "$tampered_candidate_id"
expect_verify_fail "tampered candidate id blocks verification" "candidateId" \
  --manifest "$tampered_candidate_id" --artifacts-dir "$artifacts"

extra_dir="$tmp/extra"
cp -R "$artifacts" "$extra_dir"
make_platform_artifact "$extra_dir" "9.9.9" "$c_stable" linux arm64
expect_verify_fail "unexpected-version archive blocks verification" "unexpected archive" \
  --manifest "$tmp/stable.json" --artifacts-dir "$extra_dir"

# ── artifact-path ────────────────────────────────────────────────────────────

bash "$candidate_script" artifact-path --dir "$artifacts" --version 1.2.3 \
  --os linux --arch arm64 --commit "$c_stable" --github-output "$tmp/locate-output.txt" >/dev/null
grep -Fxq "archive=$artifacts/muxlio_1.2.3_linux_arm64.tar.gz" "$tmp/locate-output.txt" \
  || fail "artifact-path output archive"
grep -Fxq "manifest=$artifacts/muxlio_1.2.3_linux_arm64.manifest.json" "$tmp/locate-output.txt" \
  || fail "artifact-path output manifest"
ok "artifact-path locates one candidate-bound platform archive"

if bash "$candidate_script" artifact-path --dir "$artifacts" --version 1.2.3 \
    --os linux --arch arm64 --commit "$c_rc" >"$tmp/locate-out.txt" 2>&1; then
  fail "artifact-path accepted a wrong candidate commit"
fi
grep -q "candidate commit" "$tmp/locate-out.txt" || fail "artifact-path wrong-commit message"
ok "artifact-path rejects an archive from a different candidate commit"

wrong_platform_dir="$tmp/wrong-platform"
cp -R "$artifacts" "$wrong_platform_dir"
node -e "const fs=require('fs');const p=process.argv[1];const m=JSON.parse(fs.readFileSync(p,'utf8'));m.os='darwin';fs.writeFileSync(p,JSON.stringify(m))" \
  "$wrong_platform_dir/muxlio_1.2.3_linux_arm64.manifest.json"
if bash "$candidate_script" artifact-path --dir "$wrong_platform_dir" --version 1.2.3 \
    --os linux --arch arm64 --commit "$c_stable" >"$tmp/locate-out.txt" 2>&1; then
  fail "artifact-path accepted an archive whose manifest targets another platform"
fi
grep -q "manifest platform" "$tmp/locate-out.txt" || fail "artifact-path wrong-platform message"
ok "artifact-path rejects an archive manifest targeting a different platform"

corrupt_artifact_dir="$tmp/corrupt-artifact"
cp -R "$artifacts" "$corrupt_artifact_dir"
printf 'tampered\n' >> "$corrupt_artifact_dir/muxlio_1.2.3_linux_arm64.tar.gz"
if bash "$candidate_script" artifact-path --dir "$corrupt_artifact_dir" --version 1.2.3 \
    --os linux --arch arm64 --commit "$c_stable" >"$tmp/locate-out.txt" 2>&1; then
  fail "artifact-path accepted corrupted archive bytes"
fi
grep -q "checksum mismatch" "$tmp/locate-out.txt" || fail "artifact-path checksum message"
ok "artifact-path rejects corrupted archive bytes"

# ── Upgrade gate failure propagation ─────────────────────────────────────────

mkdir -p "$tmp/candidate-prefix/bin"
printf '#!/bin/sh\necho fixture\n' > "$tmp/candidate-prefix/bin/muxlio"
chmod +x "$tmp/candidate-prefix/bin/muxlio"

if bash "$checks_script" upgrade --candidate-prefix "$tmp/candidate-prefix" --baseline-prefix "" >"$tmp/upgrade-out.txt" 2>&1; then
  fail "upgrade gate passed without a baseline"
fi
grep -q "no pinned baseline" "$tmp/upgrade-out.txt" || fail "upgrade no-baseline message: $(cat "$tmp/upgrade-out.txt")"
ok "upgrade gate fails closed without a pinned baseline"

if bash "$checks_script" upgrade --candidate-prefix "$tmp/candidate-prefix" --baseline-prefix "$tmp/no-such-prefix" >"$tmp/upgrade-out.txt" 2>&1; then
  fail "upgrade gate passed with a missing baseline prefix"
fi
grep -q "baseline prefix" "$tmp/upgrade-out.txt" || fail "upgrade missing-baseline message"
ok "upgrade gate fails when the baseline prefix is missing"

mkdir -p "$tmp/baseline-prefix/bin"
cp "$tmp/candidate-prefix/bin/muxlio" "$tmp/baseline-prefix/bin/muxlio"
if bash "$checks_script" upgrade --candidate-prefix "$tmp/candidate-prefix" --baseline-prefix "$tmp/baseline-prefix" >"$tmp/upgrade-out.txt" 2>&1; then
  fail "upgrade gate passed without an archive"
fi
grep -q "requires the candidate archive" "$tmp/upgrade-out.txt" || fail "upgrade missing-archive message"
ok "upgrade gate requires the packaged candidate archive"

# ── Workflow validation (static contract) ────────────────────────────────────

[[ -f "$workflow" ]] || fail "release workflow missing: $workflow"
grep -Eq '^  workflow_dispatch:' "$workflow" || fail "workflow must be manually dispatched"
if grep -Eq '^[[:space:]]+(pull_request|push):' "$workflow"; then
  fail "release workflow must not trigger on push/pull_request"
fi
ok "workflow is workflow_dispatch-only"

for input in candidate_ref dry_run upgrade_baseline_commit real_agent_acceptance; do
  grep -Eq "^      ${input}:" "$workflow" || fail "workflow input missing: $input"
done
grep -A4 '^      dry_run:' "$workflow" | grep -Eq 'default:[[:space:]]*true' \
  || fail "dry_run must default to true"
grep -A3 '^      upgrade_baseline_commit:' "$workflow" | grep -Eq 'required:[[:space:]]*true' \
  || fail "dispatch must require the upgrade baseline"
ok "dispatch requires an upgrade baseline and dry_run defaults to true"

grep -Eq '^concurrency:' "$workflow" || fail "overall concurrency group missing"
grep -Eq 'group:[[:space:]]*release-candidate' "$workflow" || fail "release concurrency group missing"
grep -Eq 'cancel-in-progress:[[:space:]]*false' "$workflow" || fail "cancel-in-progress must be false"
grep -Eq 'queue:[[:space:]]*max' "$workflow" || fail "concurrency queue must be max so a pending dispatch is not silently replaced"
ok "overall release concurrency group never cancels in progress and queues dispatches"

# The acceptance/upgrade steps pipe their gated command through tee. With
# GitHub's default shell (`bash -e`, no pipefail) that pipeline would report
# tee's success and silently pass a failed gate, so every run step must use
# the explicit bash shell (`bash -eo pipefail`).
grep -Eq '^defaults:' "$workflow" || fail "workflow defaults missing (run steps need an explicit pipefail shell)"
grep -A3 '^defaults:' "$workflow" | grep -Eq 'shell:[[:space:]]*bash' \
  || fail "defaults.run.shell must be bash so piped gate failures propagate"
ok "run steps use the explicit bash shell so tee pipelines cannot mask failures"

grep -Eq '^permissions:' "$workflow" || fail "top-level permissions missing"
grep -Eq 'contents:[[:space:]]*read' "$workflow" || fail "contents: read missing"
publish_release_block="$(awk '/^  publish-release:/{flag=1} flag{print} /^  [a-z-]+:/{if(flag && NR>1 && $0 !~ /^  publish-release:/) exit}' "$workflow")"
if printf '%s\n' "$workflow" | awk '/^  publish-release:/{exit} {print}' | grep -Eq 'contents:[[:space:]]*write|attestations:[[:space:]]*write|id-token:[[:space:]]*write'; then
  fail "only publish-release may request write/attestation permissions"
fi
for permission in 'contents: write' 'id-token: write' 'attestations: write'; do
  printf '%s\n' "$publish_release_block" | grep -Fq "$permission" || fail "publish-release missing scoped permission: $permission"
done
secret_refs="$(grep -c 'secrets\.' "$workflow" || true)"
[[ "$secret_refs" == "2" ]] || fail "expected only the optional real-agent and protected publisher token references, found $secret_refs"
grep -q 'secrets.MUXLIO_REAL_CLIENTS' "$workflow" || fail "the single secret reference must be the isolated real-agent manifest"
grep -q 'secrets.GITHUB_TOKEN' "$workflow" || fail "protected publisher token reference is missing"
ok "write/attestation permissions and credentials are scoped to the protected publisher"

for forbidden in 'release-formula' 'gh release' 'git tag' 'git push' 'action-gh-release' 'softprops'; do
  if grep -Fq "$forbidden" "$workflow"; then
    fail "workflow must not create tags/releases/formula commits (found: $forbidden)"
  fi
done
ok "workflow creates no tags, releases, or formula commits"

for job in resolve typescript-checks go-checks build release-acceptance upgrade-compatibility real-agent-acceptance publish-candidate publish-release; do
  grep -Eq "^  ${job}:" "$workflow" || fail "workflow job missing: $job"
done
publish_block="$(awk '/^  publish-candidate:/{flag=1} flag{print} /^  [a-z-]+:/{if(flag && NR>1 && $0 !~ /^  publish-candidate:/) exit}' "$workflow")"
for need in resolve typescript-checks go-checks build release-acceptance upgrade-compatibility; do
  printf '%s\n' "$publish_block" | grep -q "$need" || fail "publish-candidate must need $need"
done
printf '%s\n' "$publish_block" | grep -q "real-agent-acceptance" \
  && fail "optional real-agent acceptance must not gate publication"
ok "publish gate needs every mandatory check (and not the optional real-agent job)"

printf '%s\n' "$publish_block" | grep -Fq -- '-release-acceptance-report' \
  || fail "publish bundle must download the release-acceptance reports"
printf '%s\n' "$publish_block" | grep -Fq -- '-upgrade-report' \
  || fail "publish bundle must download the upgrade-compatibility reports"
if printf '%s\n' "$publish_block" | grep -Fq -- '-*-report'; then
  fail "publish bundle must not sweep every *-report artifact (including the optional real-agent report) into the bundle"
fi
ok "publish bundle downloads only the mandatory acceptance and upgrade reports"

pinned_count="$(grep -c 'ref: ${{ needs.resolve.outputs.commit }}' "$workflow" || true)"
[[ "$pinned_count" -ge 4 ]] || fail "later jobs must check out the pinned candidate SHA (found $pinned_count)"
grep -Fq 'ref: ${{ needs.resolve.outputs.upgrade_baseline_commit }}' "$workflow" \
  || fail "upgrade baseline checkout must use the resolved baseline SHA, not the raw dispatch input"
if grep -Fq 'ref: ${{ inputs.upgrade_baseline_commit }}' "$workflow"; then
  fail "upgrade baseline checkout uses the raw dispatch input; a moved branch could change the baseline after resolution"
fi
for required in 'scripts/release-candidate.sh resolve' 'scripts/release-candidate.sh verify-candidate' \
    'scripts/release-ci-checks.sh typescript' 'scripts/release-ci-checks.sh go' \
    'scripts/release-ci-checks.sh upgrade' 'scripts/package-release.sh' 'scripts/release-acceptance.sh'; do
  grep -Fq "$required" "$workflow" || fail "workflow must delegate to reusable script: $required"
done
ok "jobs pin the candidate SHA and delegate logic to repository scripts"

for runner in ubuntu-24.04 ubuntu-24.04-arm macos-15 macos-15-intel; do
  grep -Fq "$runner" "$workflow" || fail "verified runner label missing: $runner"
done
for platform in 'os: darwin' 'arch: arm64' 'os: linux' 'arch: amd64'; do
  grep -Fq "$platform" "$workflow" || fail "platform matrix entry missing: $platform"
done
grep -Eq 'go-version:[[:space:]]*"1\.26"' "$workflow" || fail "Go 1.26 toolchain pin missing"
grep -Eq 'node-version:[[:space:]]*"22"' "$workflow" || fail "Node 22 toolchain pin missing"
node_pin_count="$(grep -c 'node-version:[[:space:]]*"22"' "$workflow" || true)"
[[ "$node_pin_count" -ge 8 ]] || fail "every job that runs Node-based scripts must pin Node 22 (found $node_pin_count setup-node pins; resolve and publish-candidate included)"
while IFS= read -r uses_line; do
  case "$uses_line" in
    *actions/checkout@11d5960a326750d5838078e36cf38b85af677262*|*actions/setup-go@40f1582b2485089dde7abd97c1529aa768e1baff*|*actions/setup-node@49933ea5288caeca8642d1e84afbd3f7d6820020*|*actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02*|*actions/download-artifact@d3f86a106a0bac45b974a628896c90dbdf5c8093*|*actions/attest-build-provenance@e8998f949152b193b063cb0ec769d69d929409be*) ;;
    *) fail "unpinned or unexpected action: $uses_line" ;;
  esac
done < <(grep -E '^[[:space:]-]*uses:' "$workflow")
ok "four native runner labels and pinned toolchains/actions"

grep -q 'if-no-files-found: error' "$workflow" || fail "missing artifacts must error, not warn"
grep -q 'muxlio-release-candidate-${{ needs.resolve.outputs.version }}-${{ needs.resolve.outputs.commit }}' "$workflow" \
  || fail "final bundle artifact name must be bound to candidate identity"
grep -q 'inputs.upgrade_baseline_commit' "$workflow" || fail "upgrade baseline must be wired into the workflow"
grep -q 'self-hosted, macOS, muxlio-acceptance' "$workflow" || fail "real-agent job must stay on the dedicated self-hosted runner"
grep -q 'environment: client-acceptance' "$workflow" || fail "real-agent job must require the client-acceptance environment"
ok "candidate-bound artifact names, fail-closed uploads, and isolated real-agent job"

# Step outputs are only visible to later steps, so the locate step's outputs
# may be consumed through a later step's env, never inside the locate step's
# own run block.
if grep 'steps\.locate\.outputs' "$workflow" | grep -Ev 'ARCHIVE:|MANIFEST:'; then
  fail "steps.locate.outputs must be consumed via a later step env (ARCHIVE:), not interpolated into the producing step"
fi
ok "locate step outputs are consumed by later steps only"

grep -Eq '^          path: baseline-checkout$' "$workflow" ||
  fail "baseline checkout must stay inside the GitHub workspace"
if grep -Eq '^      (BUNDLE|ASSETS):.*runner\.' "$workflow"; then
  fail "job-level env must not use the runner context"
fi
grep -Fq 'needs.publish-release.result' "$workflow" ||
  fail "the formula dispatch must depend on publication"
grep -Fq 'gh workflow run homebrew-formula.yml' "$workflow" ||
  fail "published releases need an explicit formula workflow dispatch"
ok "workflow uses runner paths in steps and dispatches Homebrew after publication"

# Parse the YAML when a parser is available; structural greps above remain
# the portable contract when a runner has none.
if python3 -c 'import yaml' >/dev/null 2>&1; then
  python3 -c 'import sys, yaml; yaml.safe_load(open(sys.argv[1]))' "$workflow" \
    || fail "release workflow is not valid YAML (python)"
  ok "workflow parses as YAML (python)"
elif ruby -e 'require "yaml"' >/dev/null 2>&1; then
  ruby -ryaml -e 'YAML.load_file(ARGV[0])' "$workflow" \
    || fail "release workflow is not valid YAML (ruby)"
  ok "workflow parses as YAML (ruby)"
else
  printf 'note: no YAML parser available; structural workflow checks already passed\n'
fi

printf 'release candidate validation passed (%d checks)\n' "$pass_count"
