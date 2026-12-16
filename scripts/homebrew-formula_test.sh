#!/usr/bin/env bash
# Fixture tests for Homebrew formula generation. No tags, releases, or
# network calls are made. Installation into a real Homebrew prefix is covered
# separately by scripts/homebrew-formula-install-test.sh.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
script="$repo/scripts/homebrew-formula.mjs"
formula_src="$repo/Formula/muxlio.rb"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass_count=0
ok() { pass_count=$((pass_count + 1)); printf 'ok %d - %s\n' "$pass_count" "$1"; }

tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT

# Build a consistent manifest, checksums.txt, VERSION, and GitHub release
# payload. Arguments: dest-dir version [mutate]
# mutate: checksum | digest | prerelease | draft | missing | name | shuffle
write_fixture() {
  node --input-type=module - "$1" "$2" "${3:-}" <<'NODE'
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

const dest = process.argv[2];
const version = process.argv[3];
const mutate = process.argv[4] || '';
fs.mkdirSync(dest, { recursive: true });
const sha = (text) => createHash('sha256').update(text).digest('hex');
const commit = 'ab'.repeat(20);
const platforms = [
  ['darwin', 'arm64'],
  ['darwin', 'amd64'],
  ['linux', 'arm64'],
  ['linux', 'amd64'],
];
let archives = platforms.map(([os, arch], index) => {
  const name = `muxlio_${version}_${os}_${arch}.tar.gz`;
  return {
    name,
    platform: `${os}/${arch}`,
    sha256: sha(`archive-${version}-${os}-${arch}`),
    size: 1000 + index,
  };
});
if (mutate === 'shuffle') archives = archives.slice().reverse();
if (mutate === 'name') archives[0] = { ...archives[0], name: `muxlio-${version}.tar.gz` };
if (mutate === 'missing') archives = archives.slice(1);
const manifest = {
  schemaVersion: '1',
  kind: 'muxlio-release',
  version,
  tag: `v${version}`,
  commitSha: commit,
  prerelease: mutate === 'prerelease',
  platforms: ['darwin/arm64', 'darwin/amd64', 'linux/arm64', 'linux/amd64'],
  archives,
  assets: archives.map((archive) => ({
    name: archive.name,
    sha256: archive.sha256,
    size: archive.size,
    platform: archive.platform,
  })),
};
if (mutate === 'checksum') {
  manifest.archives[0] = { ...manifest.archives[0], sha256: sha('tampered') };
  manifest.assets[0] = { ...manifest.assets[0], sha256: manifest.archives[0].sha256 };
}
const manifestPath = path.join(dest, 'release-manifest.json');
fs.writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);
const checksumLines = archives
  .map((archive) => `${mutate === 'checksum' ? sha(`checksum-only-${archive.name}`) : archive.sha256}  ${archive.name}`)
  .sort()
  .join('\n');
const checksumPath = path.join(dest, 'checksums.txt');
fs.writeFileSync(checksumPath, `${checksumLines}\n`);
fs.writeFileSync(path.join(dest, 'VERSION'), `${version}\n`);
const fileSha = (file) => createHash('sha256').update(fs.readFileSync(file)).digest('hex');
const assets = archives.map((archive) => ({
  name: archive.name,
  size: archive.size,
  digest: `sha256:${mutate === 'digest' && archive.name.endsWith('darwin_arm64.tar.gz') ? sha('remote-tamper') : (mutate === 'checksum' ? manifest.archives.find((item) => item.name === archive.name).sha256 : archive.sha256)}`,
}));
assets.push({
  name: 'release-manifest.json',
  size: fs.statSync(manifestPath).size,
  digest: `sha256:${fileSha(manifestPath)}`,
});
assets.push({
  name: 'checksums.txt',
  size: fs.statSync(checksumPath).size,
  digest: `sha256:${fileSha(checksumPath)}`,
});
fs.writeFileSync(path.join(dest, 'release.json'), `${JSON.stringify({
  tag_name: `v${version}`,
  draft: mutate === 'draft',
  prerelease: mutate === 'prerelease',
  target_commitish: commit,
  assets,
}, null, 2)}\n`);
NODE
}

run_update() {
  local formula="$1" version="$2" dir="$3"
  node "$script" \
    --formula "$formula" \
    --version "$version" \
    --manifest "$dir/release-manifest.json" \
    --checksums "$dir/checksums.txt" \
    --release "$dir/release.json" \
    --version-file "$dir/VERSION"
}

grep -q 'BEGIN MUXLIO STABLE RELEASE' "$formula_src" || fail "formula is missing stable markers"
grep -q 'END MUXLIO STABLE RELEASE' "$formula_src" || fail "formula is missing the stable end marker"
grep -q 'if build.head?' "$formula_src" || fail "formula must keep the HEAD source build"
grep -q 'scripts/build-release.sh' "$formula_src" || fail "HEAD install must use build-release.sh"
grep -q 'bin.install "bin/muxlio", "bin/muxlio-mcp"' "$formula_src" || fail "stable install must place the real CLI and MCP binaries in bin"
grep -q 'libexec.install "libexec/muxlio"' "$formula_src" || fail "stable install must keep the adapter prefix layout"
grep -q 'depends_on "node"' "$formula_src" || fail "formula must depend on Node at runtime"
grep -q 'depends_on "go" => :build' "$formula_src" || fail "Go must stay a HEAD build dependency"
if grep -q 'service do' "$formula_src"; then fail "formula must not add a brew service"; fi
if grep -q 'release-install' "$formula_src"; then
  # The comment explains why the self-updater is not invoked. The install
  # method must not execute it.
  if grep -q 'system .*release-install' "$formula_src"; then
    fail "formula must not run release-install inside the Cellar"
  fi
fi
ruby -c "$formula_src" >/dev/null
ok "committed formula keeps HEAD source builds and a prebuilt install path"

if [[ -e "$repo/scripts/update-homebrew.rb" ]]; then
  fail "scripts/update-homebrew.rb must not remain; it rewrote the formula incorrectly"
fi
if grep -Eq 'git tag|git push' "$repo/scripts/release-formula.sh"; then
  fail "release-formula.sh must not create or push tags"
fi
grep -Fq 'already-published' "$repo/scripts/release-formula.sh" || fail "release-formula.sh must describe an already-published release"
grep -Fq 'HOMEBREW_FORMULA_TOKEN' "$repo/.github/workflows/homebrew-formula.yml" || fail "formula workflow must require a dedicated token"
grep -Fq 'contents: read' "$repo/.github/workflows/homebrew-formula.yml" || fail "formula workflow must keep GITHUB_TOKEN read-only"
grep -A6 'name: Update the formula from the published release' "$repo/.github/workflows/homebrew-formula.yml" \
  | grep -Fq 'GITHUB_TOKEN: ${{ github.token }}' || fail "formula workflow must authenticate the release metadata lookup"
if grep -q 'pull_request_target' "$repo/.github/workflows/homebrew-formula.yml"; then
  fail "formula workflow must not use pull_request_target"
fi
if grep -Eq 'contents: write' "$repo/.github/workflows/homebrew-formula.yml"; then
  fail "formula workflow must not grant GITHUB_TOKEN contents write"
fi
grep -Fq 'Refusing to push the protected default branch' "$repo/scripts/homebrew-formula-pr.sh" \
  || fail "formula PR script must refuse the default branch"
ok "formula automation stays on a pull request and does not push the protected branch"

write_fixture "$tmp/rel-a" 1.2.3
write_fixture "$tmp/rel-b" 1.2.3 shuffle
cp "$formula_src" "$tmp/formula.rb"
out="$(run_update "$tmp/formula.rb" 1.2.3 "$tmp/rel-a")"
grep -q 'status=updated' <<<"$out" || fail "expected status=updated, got: $out"
cp "$tmp/formula.rb" "$tmp/formula-a.rb"
cp "$formula_src" "$tmp/formula-shuffle.rb"
run_update "$tmp/formula-shuffle.rb" 1.2.3 "$tmp/rel-b" >/dev/null
cmp -s "$tmp/formula-a.rb" "$tmp/formula-shuffle.rb" || fail "formula generation depends on manifest archive order"
out="$(run_update "$tmp/formula.rb" 1.2.3 "$tmp/rel-a")"
grep -q 'status=unchanged' <<<"$out" || fail "second generation should be unchanged: $out"
grep -q 'https://github.com/Muxlio/muxlio/releases/download/v1.2.3/muxlio_1.2.3_darwin_arm64.tar.gz' "$tmp/formula.rb" \
  || fail "missing darwin arm64 release URL"
grep -q 'https://github.com/Muxlio/muxlio/releases/download/v1.2.3/muxlio_1.2.3_linux_amd64.tar.gz' "$tmp/formula.rb" \
  || fail "missing linux amd64 release URL"
grep -q 'depends_on "node"' "$tmp/formula.rb" || fail "generated formula dropped the Node dependency"
grep -q 'if build.head?' "$tmp/formula.rb" || fail "generated formula dropped the HEAD build"
ruby -c "$tmp/formula.rb" >/dev/null
ok "generation is deterministic and keeps the HEAD build beside the prebuilt URLs"

write_fixture "$tmp/rel-new" 1.3.0
cp "$tmp/formula.rb" "$tmp/formula-new.rb"
out="$(run_update "$tmp/formula-new.rb" 1.3.0 "$tmp/rel-new")"
grep -q 'status=updated' <<<"$out" || fail "newer release should update: $out"
grep -q 'version "1.3.0"' "$tmp/formula-new.rb" || fail "newer version was not written"
ok "a newer published release replaces the stable block"

cp "$tmp/formula-new.rb" "$tmp/formula-old.rb"
before="$(cksum "$tmp/formula-old.rb")"
out="$(run_update "$tmp/formula-old.rb" 1.2.3 "$tmp/rel-a")"
grep -q 'status=skipped' <<<"$out" || fail "older release should skip: $out"
grep -q 'Refusing to downgrade' <<<"$out" || fail "downgrade message missing: $out"
after="$(cksum "$tmp/formula-old.rb")"
[[ "$before" == "$after" ]] || fail "downgrade retry modified the formula"
ok "a delayed older release cannot downgrade a newer formula"

cp "$tmp/formula.rb" "$tmp/formula-same.rb"
write_fixture "$tmp/rel-bad-checksum" 1.2.3 checksum
if out="$(run_update "$tmp/formula-same.rb" 1.2.3 "$tmp/rel-bad-checksum" 2>&1)"; then
  fail "checksum mismatch was accepted"
fi
grep -q 'checksums.txt' <<<"$out" || fail "checksum mismatch message missing: $out"
cmp -s "$tmp/formula.rb" "$tmp/formula-same.rb" || fail "checksum mismatch rewrote the formula"
ok "a checksum mismatch for the same version is rejected"

for mutate in prerelease draft digest missing name; do
  write_fixture "$tmp/rel-$mutate" 1.2.3 "$mutate"
  cp "$formula_src" "$tmp/formula-$mutate.rb"
  if out="$(run_update "$tmp/formula-$mutate.rb" 1.2.3 "$tmp/rel-$mutate" 2>&1)"; then
    fail "$mutate fixture was accepted"
  fi
  cmp -s "$formula_src" "$tmp/formula-$mutate.rb" || fail "$mutate fixture modified the formula"
  ok "rejected $mutate release input"
done

cp "$formula_src" "$tmp/formula-pre.rb"
printf '1.2.3-rc.1\n' > "$tmp/pre-version"
write_fixture "$tmp/rel-pre" 1.2.3
# The fixture version is stable; the requested version is the prerelease.
if out="$(node "$script" --formula "$tmp/formula-pre.rb" --version 1.2.3-rc.1 \
  --manifest "$tmp/rel-pre/release-manifest.json" --checksums "$tmp/rel-pre/checksums.txt" \
  --release "$tmp/rel-pre/release.json" --version-file "$tmp/pre-version" 2>&1)"; then
  fail "prerelease version was accepted"
fi
grep -q 'prerelease' <<<"$out" || fail "prerelease message missing: $out"
ok "prerelease versions are rejected"

cp "$formula_src" "$tmp/shell-formula.rb"
write_fixture "$tmp/shell-rel" 1.2.3
shell_out="$(
  MUXLIO_HOMEBREW_FORMULA="$tmp/shell-formula.rb" \
  MUXLIO_HOMEBREW_MANIFEST="$tmp/shell-rel/release-manifest.json" \
  MUXLIO_HOMEBREW_CHECKSUMS="$tmp/shell-rel/checksums.txt" \
  MUXLIO_HOMEBREW_RELEASE="$tmp/shell-rel/release.json" \
  MUXLIO_HOMEBREW_VERSION_FILE="$tmp/shell-rel/VERSION" \
  MUXLIO_HOMEBREW_FROM_RELEASE=1 \
  bash "$repo/scripts/release-formula.sh" 1.2.3
)"
grep -q 'status=updated' <<<"$shell_out" || fail "release-formula.sh did not update: $shell_out"
grep -q 'already-published' <<<"$shell_out" || fail "release-formula.sh success text missing"
ok "release-formula.sh updates a formula copy from fixture files"

node "$script" check --base "$formula_src" --proposed "$tmp/formula.rb" >/dev/null
if out="$(node "$script" check --base "$tmp/formula-new.rb" --proposed "$tmp/formula.rb" 2>&1)"; then
  fail "downgrade check accepted an older proposed formula"
fi
grep -q 'downgrade' <<<"$out" || fail "downgrade check message missing: $out"
ok "pull request version check rejects a downgrade"

printf 'homebrew formula generation passed (%d checks)\n' "$pass_count"
