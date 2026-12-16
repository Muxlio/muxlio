#!/usr/bin/env bash
# Fixture tests for scripts/release-publish.mjs: publication planning and
# retry/conflict behavior against recorded GitHub state fixtures, plus full
# publish flows against a local fake GitHub REST server. No real tags,
# releases, or network publication happen here; the only HTTP server is a
# loopback fake bound to an ephemeral port for the duration of each case.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
publish_script="$repo/scripts/release-publish.mjs"
candidate_script="$repo/scripts/release-candidate.sh"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass_count=0
ok() { pass_count=$((pass_count + 1)); printf 'ok %d - %s\n' "$pass_count" "$1"; }

tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT

json_field() { node -e "process.stdout.write(String(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8'))[process.argv[2]]))" "$1" "$2"; }

# ── Fixture repository ───────────────────────────────────────────────────────

fixture="$tmp/fixture"
mkdir -p "$fixture/muxlio-core" "$fixture/muxlio-adapters"
git -C "$fixture" init -q -b main
git -C "$fixture" config user.email test@example.invalid
git -C "$fixture" config user.name "Release Publish Test"

commit_release() {
  # commit_release <message> <version>
  printf '%s\n' "$2" > "$fixture/VERSION"
  cat > "$fixture/CHANGELOG.md" <<EOF
# Changelog

## Unreleased

### Features

- Fixture entry.

## $2 — fixture release

### Features

- Fixture release notes for $2.
EOF
  cat > "$fixture/muxlio-core/go.mod" <<'EOF'
module github.com/muxlio/muxlio-core

go 1.26.0

require example.com/dep v1.2.3 // indirect
EOF
  cat > "$fixture/muxlio-adapters/go.mod" <<'EOF'
module github.com/muxlio/muxlio-adapters

go 1.25.0

require example.com/adapterdep v0.7.0
EOF
  printf '{"name":"root","lockfileVersion":3,"packages":{"":{"name":"root"},"node_modules/tsx":{"version":"4.23.15"},"node_modules/zod":{"version":"3.23.0"}}}' > "$fixture/package-lock.json"
  git -C "$fixture" add -A
  git -C "$fixture" commit -q -m "$1"
}

commit_release "release 1.2.3" "1.2.3"
c_stable="$(git -C "$fixture" rev-parse HEAD)"
commit_release "release 1.3.0-rc.1" "1.3.0-rc.1"
c_rc="$(git -C "$fixture" rev-parse HEAD)"

make_bundle() {
  # make_bundle <dir> <version> <commit>
  local dir="$1" ver="$2" sha_in="$3" platform os arch name
  mkdir -p "$dir"
  for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
    os="${platform%%/*}"; arch="${platform##*/}"
    name="muxlio_${ver}_${os}_${arch}"
    local stage="$tmp/stage-$os-$arch"
    mkdir -p "$stage/share/muxlio/compiler/node_modules/tsx" "$stage/share/muxlio/compiler/node_modules/zod" "$stage/bin"
    printf '{"name":"tsx","version":"4.23.15"}' > "$stage/share/muxlio/compiler/node_modules/tsx/package.json"
    printf '{"name":"zod","version":"3.23.0"}' > "$stage/share/muxlio/compiler/node_modules/zod/package.json"
    printf 'fixture binary for %s/%s\n' "$os" "$arch" > "$stage/bin/muxlio"
    tar -czf "$dir/${name}.tar.gz" -C "$stage" .
    rm -rf "$stage"
    node -e "
      const fs=require('fs'),crypto=require('crypto');
      const archive=process.argv[1], manifest=process.argv[2], commit=process.argv[3], os=process.argv[4], arch=process.argv[5], ver=process.argv[6];
      const data=fs.readFileSync(archive);
      const h=crypto.createHash('sha256').update(data).digest('hex');
      const base=archive.split('/').pop();
      fs.writeFileSync(manifest, JSON.stringify({schemaVersion:'1',productVersion:ver,commitSha:commit,os,arch,runtimeRequirements:{node:'>=20'},components:{},files:[{path:'bin/muxlio',type:'file',size:data.length,sha256:h}]})+'\n');
      fs.writeFileSync(archive+'.sha256', h+'  '+base+'\n');
    " "$dir/${name}.tar.gz" "$dir/${name}.manifest.json" "$sha_in" "$os" "$arch" "$ver"
  done
}

resolve() {
  # resolve <ref> <dry-run> <manifest>
  bash "$candidate_script" resolve --repo "$fixture" --ref "$1" --dry-run "$2" \
    --main-ref main --manifest "$3" >"$tmp/last-stdout.json" 2>"$tmp/last-stderr.txt"
}

# Stable non-dry-run candidate and bundle.
resolve "$c_stable" false "$tmp/stable-candidate.json"
stable_artifacts="$tmp/stable-artifacts"
make_bundle "$stable_artifacts" "1.2.3" "$c_stable"
stable_out="$tmp/stable-out"

# ── assemble ─────────────────────────────────────────────────────────────────

node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/stable-candidate.json" \
  --artifacts-dir "$stable_artifacts" --output-dir "$stable_out" \
  --expect-commit "$c_stable" --expect-version 1.2.3 >"$tmp/assemble-out.json" \
  || fail "assemble failed: $(node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/stable-candidate.json" --artifacts-dir "$stable_artifacts" --output-dir "$stable_out" --expect-commit "$c_stable" --expect-version 1.2.3 2>&1)"
ok "assemble accepts the validated stable bundle"

for f in checksums.txt release-manifest.json sbom.cyclonedx.json sbom-darwin-arm64.cdx.json \
    sbom-linux-amd64.cdx.json candidate-manifest.json release-notes.md; do
  [[ -f "$stable_out/$f" ]] || fail "assemble did not produce $f"
done
for platform in darwin_arm64 darwin_amd64 linux_arm64 linux_amd64; do
  for suffix in tar.gz manifest.json tar.gz.sha256; do
    [[ -f "$stable_out/muxlio_1.2.3_${platform}.${suffix}" || -f "$stable_out/muxlio_1.2.3_${platform}.tar.gz.sha256" ]] \
      || fail "assembled assets missing muxlio_1.2.3_${platform}.${suffix}"
  done
done
ok "assemble produces checksums, aggregate manifest, SBOMs, and copied archives"

[[ "$(json_field "$stable_out/release-manifest.json" version)" == "1.2.3" ]] || fail "release manifest version"
[[ "$(json_field "$stable_out/release-manifest.json" tag)" == "v1.2.3" ]] || fail "release manifest tag"
[[ "$(json_field "$stable_out/release-manifest.json" commitSha)" == "$c_stable" ]] || fail "release manifest commit"
[[ "$(json_field "$stable_out/release-manifest.json" prerelease)" == "false" ]] || fail "release manifest prerelease"
asset_count="$(node -e "process.stdout.write(String(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).assets.length))" "$stable_out/release-manifest.json")"
[[ "$asset_count" == "19" ]] || fail "release manifest should list 19 assets (20 uploads incl. itself), got $asset_count"
grep -q "Fixture release notes for 1.2.3" "$stable_out/release-notes.md" || fail "release notes extracted from changelog"
ok "aggregate release manifest is bound to version/tag/commit with full asset inventory"

(cd "$stable_out" && shasum -a 256 -c checksums.txt >/dev/null) || fail "checksums.txt does not verify"
lines="$(wc -l < "$stable_out/checksums.txt" | tr -d ' ')"
expected_checksums=$((asset_count - 1)) # all listed assets except checksums.txt itself
[[ "$lines" == "$expected_checksums" ]] || fail "checksums.txt should cover every other assembled asset ($expected_checksums), got $lines lines"
ok "checksums.txt verifies all archives, manifests, sidecars, candidate metadata, and SBOMs"

grep -Fq 'pkg:golang/example.com/dep@v1.2.3' "$stable_out/sbom.cyclonedx.json" || fail "SBOM missing core Go dependency"
grep -Fq 'pkg:golang/example.com/adapterdep@v0.7.0' "$stable_out/sbom.cyclonedx.json" || fail "SBOM missing adapter Go dependency"
grep -Fq 'pkg:npm/tsx@4.23.15' "$stable_out/sbom.cyclonedx.json" || fail "SBOM missing shipped Node component tsx"
grep -Fq 'pkg:npm/zod@3.23.0' "$stable_out/sbom.cyclonedx.json" || fail "SBOM missing shipped Node component zod"
grep -Fq '"bomFormat": "CycloneDX"' "$stable_out/sbom-darwin-arm64.cdx.json" || fail "per-platform SBOM is not CycloneDX"
ok "SBOMs cover shipped Go and Node components (aggregate and per-platform)"

# ── assemble failures fail closed ────────────────────────────────────────────

resolve "$c_stable" true "$tmp/dry-candidate.json"
if node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/dry-candidate.json" \
    --artifacts-dir "$stable_artifacts" --output-dir "$tmp/dry-out" >"$tmp/fail-out.txt" 2>&1; then
  fail "assemble accepted a dry-run candidate for publication"
fi
grep -q "non-dry-run authorization" "$tmp/fail-out.txt" || fail "dry-run refusal message"
ok "assemble refuses a dry-run candidate (explicit non-dry-run authorization required)"

node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/dry-candidate.json" \
  --artifacts-dir "$stable_artifacts" --output-dir "$tmp/dry-out" --expect-dry-run true >"$tmp/dry-assemble.json"
(cd "$tmp/dry-out" && shasum -a 256 -c checksums.txt >/dev/null) || fail "dry-run asset checksums do not verify"
for sbom in sbom.cyclonedx.json sbom-linux-arm64.cdx.json; do
  cmp "$stable_out/$sbom" "$tmp/dry-out/$sbom" >/dev/null || fail "dry-run $sbom differs from release assembly"
done
printf '{}\n' > "$tmp/dry-github-state.json"
if node "$publish_script" plan --manifest "$tmp/dry-out/release-manifest.json" \
    --assets-dir "$tmp/dry-out" --github-state "$tmp/dry-github-state.json" >"$tmp/dry-plan.json"; then
  fail "publication planning accepted assembled dry-run assets"
fi
grep -q "non-dry-run authorization" "$tmp/dry-plan.json" || fail "dry-run planning refusal message"
ok "dry-run assembly generates release SBOMs and stays ineligible for publication"

corrupt="$tmp/corrupt-artifacts"
cp -R "$stable_artifacts" "$corrupt"
printf 'tampered\n' >> "$corrupt/muxlio_1.2.3_linux_arm64.tar.gz"
if node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/stable-candidate.json" \
    --artifacts-dir "$corrupt" --output-dir "$tmp/corrupt-out" >"$tmp/fail-out.txt" 2>&1; then
  fail "assemble accepted corrupted archive bytes"
fi
grep -q "checksum mismatch" "$tmp/fail-out.txt" || fail "corruption message"
ok "assemble refuses corrupted archive bytes"

missing="$tmp/missing-artifacts"
cp -R "$stable_artifacts" "$missing"
rm "$missing/muxlio_1.2.3_darwin_amd64.tar.gz"
if node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/stable-candidate.json" \
    --artifacts-dir "$missing" --output-dir "$tmp/missing-out" >"$tmp/fail-out.txt" 2>&1; then
  fail "assemble accepted a bundle with a missing platform"
fi
grep -q "missing platform archive" "$tmp/fail-out.txt" || fail "missing platform message"
grep -q "expired" "$tmp/fail-out.txt" || fail "missing-bundle message must mention expiry/operator recovery"
ok "missing/expired validated artifacts fail explicitly instead of rebuilding"

if node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/stable-candidate.json" \
    --artifacts-dir "$stable_artifacts" --output-dir "$tmp/wrong-out" --expect-commit "$c_rc" >"$tmp/fail-out.txt" 2>&1; then
  fail "assemble accepted a mismatched expected commit"
fi
grep -q "does not match manifest commitSha" "$tmp/fail-out.txt" || fail "expected-commit message"
ok "assemble refuses when the expected commit disagrees with the candidate manifest"

# A bundle whose archive bytes were replaced (and sidecar recomputed) with a
# tar containing a traversal member must fail closed during SBOM collection,
# without extracting anything to disk.
trav="$tmp/trav-artifacts"
cp -R "$stable_artifacts" "$trav"
python3 - "$trav/muxlio_1.2.3_linux_arm64.tar.gz" <<'PYEOF'
import io, sys, tarfile
path = sys.argv[1]
with tarfile.open(path, "w:gz") as tf:
    for name, data in [("../evil.txt", b"pwned"), ("muxlio_1.2.3_linux_arm64/bin/muxlio", b"fixture\n")]:
        info = tarfile.TarInfo(name)
        info.size = len(data)
        tf.addfile(info, io.BytesIO(data))
PYEOF
(cd "$trav" && shasum -a 256 muxlio_1.2.3_linux_arm64.tar.gz > muxlio_1.2.3_linux_arm64.tar.gz.sha256)
if node "$publish_script" assemble --repo "$fixture" --manifest "$tmp/stable-candidate.json" \
    --artifacts-dir "$trav" --output-dir "$tmp/trav-out" >"$tmp/fail-out.txt" 2>&1; then
  fail "assemble accepted an archive with an unsafe tar member path"
fi
grep -q "unsafe tar member" "$tmp/fail-out.txt" || fail "unsafe tar member message: $(cat "$tmp/fail-out.txt")"
[[ ! -e "$tmp/evil.txt" && ! -e "$trav/../evil.txt" ]] || fail "unsafe tar member was extracted to disk"
ok "archive with a traversal tar member fails closed without extracting to disk"
# ── plan against recorded GitHub state ───────────────────────────────────────

build_state() {
  # build_state <out.json> <mode> [extra node args...]
  # Modes derive their remote assets from the assembled release manifest so
  # digests/sizes are the real local identities unless a mode corrupts one.
  local out="$1" mode="$2"; shift 2
  node -e "
    const fs=require('fs');
    const manifest=JSON.parse(fs.readFileSync(process.argv[1],'utf8'));
    const mode=process.argv[2];
    const commit=manifest.commitSha, tag=manifest.tag;
    const notes=fs.readFileSync(process.argv[3]+'/release-notes.md','utf8').replace(/\n$/,'');
    const body=notes+'\n'+['','---','Muxlio '+tag+' published from commit '+commit+' by the protected release workflow.','Verify integrity with checksums.txt / release-manifest.json, and authenticity with the GitHub artifact attestation for the archive digest (see the release-candidate documentation).','Published releases are immutable: defects are fixed by publishing a new patch release, never by modifying these assets.'].join('\n');
    const all=[...manifest.assets.map(a=>({name:a.name,size:a.size,digest:'sha256:'+a.sha256})),{name:'release-manifest.json',size:fs.statSync(process.argv[3]+'/release-manifest.json').size,digest:'sha256:'+require('crypto').createHash('sha256').update(fs.readFileSync(process.argv[3]+'/release-manifest.json')).digest('hex')}];
    const draft=(assets,extra={})=>({release:{id:7,tag_name:tag,target_commitish:commit,draft:true,prerelease:manifest.prerelease,name:'Muxlio '+tag,body,html_url:'https://example.invalid/releases/7',assets,...extra},tag:null});
    let state;
    switch(mode){
      case 'empty': state={release:null,tag:null}; break;
      case 'draft-partial': state=draft(all.slice(0,3)); break;
      case 'draft-conflict': { const a=all.map(x=>({...x})); a[1]={...a[1],digest:'sha256:'+'0'.repeat(64)}; state=draft(a); break; }
      case 'draft-no-digest': { const a=all.map(x=>({...x})); delete a[0].digest; state=draft(a); break; }
      case 'published-identical': state={release:{id:7,tag_name:tag,target_commitish:commit,draft:false,prerelease:manifest.prerelease,name:'Muxlio '+tag,body,assets:all},tag:{objectSha:'a'.repeat(40),objectType:'tag',peeledCommitSha:commit}}; break;
      case 'published-missing-tag': state={release:{id:7,tag_name:tag,target_commitish:commit,draft:false,prerelease:manifest.prerelease,name:'Muxlio '+tag,body,assets:all},tag:null}; break;
      case 'published-different': { const a=all.map(x=>({...x})); a[0]={...a[0],digest:'sha256:'+'1'.repeat(64)}; state={release:{id:7,tag_name:tag,target_commitish:commit,draft:false,prerelease:manifest.prerelease,name:'Muxlio '+tag,body,assets:a},tag:{objectSha:'a'.repeat(40),objectType:'tag',peeledCommitSha:commit}}; break; }
      case 'tag-conflict': state={release:null,tag:{objectSha:'b'.repeat(40),objectType:'commit'}}; break;
      case 'tag-reuse': state={release:null,tag:{objectSha:'c'.repeat(40),objectType:'tag',peeledCommitSha:commit}}; break;
      case 'lightweight-tag': state={release:null,tag:{objectSha:commit,objectType:'commit'}}; break;
      case 'tag-unknown-peel': state={release:null,tag:{objectSha:'d'.repeat(40),objectType:'tag'}}; break;
      case 'missing-target': { const s=draft(all); delete s.release.target_commitish; state=s; break; }
      case 'name-mismatch': { const s=draft(all); s.release.name='Something else'; state=s; break; }
      case 'body-mismatch': { const s=draft(all); s.release.body='tampered notes'; state=s; break; }
      case 'prerelease-mismatch': { const s=draft(all); s.release.prerelease=!manifest.prerelease; state=s; break; }
      case 'extra-asset': { const s=draft([...all,{name:'unexpected.txt',size:3,digest:'sha256:'+'2'.repeat(64)}]); state=s; break; }
      default: throw new Error('unknown mode '+mode);
    }
    fs.writeFileSync(process.argv[4], JSON.stringify(state));
  " "$stable_out/release-manifest.json" "$mode" "$stable_out" "$out"
}

run_plan() {
  # run_plan <label> <mode> <expected-action> <expect-success true|false> [pattern]
  local label="$1" mode="$2" expected="$3" success="$4" pattern="${5:-}"
  build_state "$tmp/plan-state.json" "$mode"
  if node "$publish_script" plan --manifest "$stable_out/release-manifest.json" \
      --assets-dir "$stable_out" --github-state "$tmp/plan-state.json" >"$tmp/plan-out.json" 2>"$tmp/plan-err.txt"; then
    [[ "$success" == "true" ]] || fail "$label: plan succeeded but conflict was expected"
  else
    [[ "$success" == "false" ]] || fail "$label: plan failed: $(cat "$tmp/plan-err.txt") $(cat "$tmp/plan-out.json")"
  fi
  local action
  action="$(json_field "$tmp/plan-out.json" action)"
  [[ "$action" == "$expected" ]] || fail "$label: action is '$action', expected '$expected'"
  if [[ -n "$pattern" ]]; then
    grep -Eq "$pattern" "$tmp/plan-out.json" || fail "$label: plan output missing /$pattern/"
  fi
  ok "$label"
}

run_plan "empty GitHub state plans a fresh draft with all uploads" empty create-draft true
uploads="$(node -e "process.stdout.write(String(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).uploads.length))" "$tmp/plan-out.json")"
[[ "$uploads" == "20" ]] || fail "fresh draft should upload all 20 assets, got $uploads"

run_plan "partial draft with identical bytes resumes (uploads only the rest)" draft-partial resume-draft true
uploads="$(node -e "process.stdout.write(String(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).uploads.length))" "$tmp/plan-out.json")"
skips="$(node -e "process.stdout.write(String(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).skips.length))" "$tmp/plan-out.json")"
[[ "$uploads" == "17" && "$skips" == "3" ]] || fail "resume plan uploads/skips = $uploads/$skips, expected 17/3"

run_plan "draft asset with conflicting bytes fails closed" draft-conflict conflict false "conflicting bytes fail closed"
run_plan "draft assets without remote SHA-256 fail closed even when sizes match" draft-no-digest conflict false "no verifiable SHA-256 digest"
run_plan "already published identical release is an idempotent success" published-identical already-published true
run_plan "published release without a verifiable tag ref fails closed" published-missing-tag conflict false "tag ref could not be verified"
run_plan "already published release with different bytes fails closed" published-different conflict false
run_plan "existing tag at a different commit fails closed" tag-conflict conflict false "already exists at commit"
run_plan "annotated tag already at the candidate is reused for a new draft" tag-reuse create-draft-reuse-tag true
run_plan "prerelease flag mismatch fails closed" prerelease-mismatch conflict false "prerelease="
run_plan "unexpected remote asset fails closed" extra-asset conflict false "unexpected remote asset"
run_plan "lightweight tag at the candidate fails closed (annotated tag required)" lightweight-tag conflict false "not an annotated tag"
run_plan "annotated tag whose peel cannot be verified fails closed" tag-unknown-peel conflict false "could not be verified"
run_plan "existing release without target_commitish fails closed" missing-target conflict false "target_commitish is"
run_plan "existing release with a different name fails closed" name-mismatch conflict false "existing release name is"
run_plan "existing release with different body/notes fails closed" body-mismatch conflict false "release body does not match"

# A locally tampered asset must never reach the plan as trusted.
tampered_out="$tmp/tampered-out"
cp -R "$stable_out" "$tampered_out"
printf 'x' >> "$tampered_out/checksums.txt"
build_state "$tmp/plan-state.json" empty
if node "$publish_script" plan --manifest "$tampered_out/release-manifest.json" \
    --assets-dir "$tampered_out" --github-state "$tmp/plan-state.json" >"$tmp/plan-out.json" 2>&1; then
  fail "plan trusted locally tampered asset bytes"
fi
grep -Eq "SHA-256.*!= manifest" "$tmp/plan-out.json" || fail "tampered-asset plan message"
ok "plan recomputes local SHA-256 identity instead of trusting the manifest"

# ── Fake GitHub REST server ──────────────────────────────────────────────────

fake_server="$tmp/fake-github.mjs"
cat > "$fake_server" <<'EOF'
import fs from 'node:fs';
import http from 'node:http';
import crypto from 'node:crypto';

const args = process.argv.slice(2);
const opt = (k) => { const i = args.indexOf(k); return i >= 0 ? args[i + 1] : ''; };
const stateFile = opt('--state');
const logFile = opt('--log');
const portFile = opt('--port-file');
let state = JSON.parse(fs.readFileSync(stateFile, 'utf8'));
state.releases = state.releases || [];
state.refs = state.refs || {};
state.tagObjects = state.tagObjects || {};
state.nextId = state.nextId || 42;
if (state.immutable_releases === undefined) state.immutable_releases = true;
let tagCounter = 0;

function persist() { fs.writeFileSync(stateFile, JSON.stringify(state, null, 2)); }
function log(line) { fs.appendFileSync(logFile, line + '\n'); }
function send(res, status, body) {
  res.writeHead(status, { 'Content-Type': 'application/json' });
  res.end(body === undefined ? '' : JSON.stringify(body));
}
function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', () => resolve(Buffer.concat(chunks)));
  });
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://127.0.0.1');
  const seg = url.pathname.split('/').filter(Boolean);
  log(`${req.method} ${url.pathname}${url.search ? '?' + url.search.slice(1, 60) : ''}`);
  try {
    // /repos/:owner/:repo/...
    if (seg[0] !== 'repos' || seg.length < 3) return send(res, 404, { message: 'Not Found' });
    const rest = seg.slice(3);
    if (rest.length === 0 && req.method === 'GET') {
      return send(res, 200, { full_name: `${seg[1]}/${seg[2]}` });
    }
    if (rest.length === 1 && rest[0] === 'immutable-releases' && req.method === 'GET') {
      if (state.immutable_releases === null) return send(res, 403, { message: 'Resource not accessible by integration' });
      return send(res, 200, { enabled: state.immutable_releases });
    }
    const withUploadUrl = (rel) => { if (rel) rel.upload_url = `http://${req.headers.host}/repos/${seg[1]}/${seg[2]}/releases/${rel.id}/assets{?name,label}`; return rel; };
    if (rest[0] === 'releases' && rest[1] === 'tags' && req.method === 'GET') {
      const rel = state.releases.find((r) => r.tag_name === decodeURIComponent(rest[2]));
      return rel ? send(res, 200, withUploadUrl(rel)) : send(res, 404, { message: 'Not Found' });
    }
    if (rest[0] === 'releases' && rest.length === 1 && req.method === 'GET') {
      return send(res, 200, state.releases.map(withUploadUrl));
    }
    if (rest[0] === 'releases' && rest.length === 1 && req.method === 'POST') {
      const body = JSON.parse((await readBody(req)).toString() || '{}');
      const id = state.nextId++;
      const host = req.headers.host;
      const rel = {
        id, tag_name: body.tag_name, target_commitish: body.target_commitish,
        name: body.name, body: body.body, draft: Boolean(body.draft),
        prerelease: Boolean(body.prerelease), make_latest: body.make_latest || null,
        html_url: `http://${host}/releases/${id}`,
        upload_url: `http://${host}/repos/${seg[1]}/${seg[2]}/releases/${id}/assets{?name,label}`,
        assets: [],
      };
      state.releases.push(rel); persist();
      return send(res, 201, rel);
    }
    if (rest[0] === 'releases' && rest[2] === 'assets' && req.method === 'POST') {
      const rel = state.releases.find((r) => String(r.id) === rest[1]);
      if (!rel) return send(res, 404, { message: 'Not Found' });
      const name = url.searchParams.get('name') || '';
      if (rel.assets.some((a) => a.name === name)) return send(res, 422, { message: 'already_exists' });
      const data = await readBody(req);
      rel.assets.push({ name, size: data.length, digest: 'sha256:' + crypto.createHash('sha256').update(data).digest('hex') });
      persist();
      return send(res, 201, rel.assets[rel.assets.length - 1]);
    }
    if (rest[0] === 'releases' && rest.length === 2 && req.method === 'GET') {
      const rel = state.releases.find((r) => String(r.id) === rest[1]);
      return rel ? send(res, 200, withUploadUrl(rel)) : send(res, 404, { message: 'Not Found' });
    }
    if (rest[0] === 'releases' && rest.length === 2 && req.method === 'PATCH') {
      const rel = state.releases.find((r) => String(r.id) === rest[1]);
      if (!rel) return send(res, 404, { message: 'Not Found' });
      const body = JSON.parse((await readBody(req)).toString() || '{}');
      if (body.draft !== undefined) rel.draft = Boolean(body.draft);
      if (body.prerelease !== undefined) rel.prerelease = Boolean(body.prerelease);
      if (body.make_latest !== undefined) rel.make_latest = body.make_latest;
      persist();
      return send(res, 200, rel);
    }
    if (rest[0] === 'git' && rest[1] === 'tags' && rest.length === 2 && req.method === 'POST') {
      const body = JSON.parse((await readBody(req)).toString() || '{}');
      tagCounter += 1;
      const sha = crypto.createHash('sha1').update(JSON.stringify(body) + tagCounter).digest('hex');
      const obj = { sha, tag: body.tag, message: body.message, object: { sha: body.object, type: body.type }, tagger: body.tagger };
      state.tagObjects[sha] = obj; persist();
      return send(res, 201, obj);
    }
    if (rest[0] === 'git' && rest[1] === 'tags' && rest.length === 3 && req.method === 'GET') {
      const obj = state.tagObjects[rest[2]];
      return obj ? send(res, 200, obj) : send(res, 404, { message: 'Not Found' });
    }
    if (rest[0] === 'git' && rest[1] === 'refs' && rest[2] === 'tags' && rest.length === 4 && req.method === 'GET') {
      const ref = state.refs[decodeURIComponent(rest[3])];
      return ref ? send(res, 200, ref) : send(res, 404, { message: 'Not Found' });
    }
    if (rest[0] === 'git' && rest[1] === 'refs' && rest.length === 2 && req.method === 'POST') {
      const body = JSON.parse((await readBody(req)).toString() || '{}');
      const name = String(body.ref).replace('refs/tags/', '');
      if (state.refs[name]) return send(res, 422, { message: 'Reference already exists' });
      const type = state.tagObjects[body.sha] ? 'tag' : 'commit';
      state.refs[name] = { ref: body.ref, object: { sha: body.sha, type } };
      persist();
      return send(res, 201, state.refs[name]);
    }
    return send(res, 404, { message: 'Not Found' });
  } catch (e) {
    return send(res, 500, { message: String(e && e.message || e) });
  }
});
server.listen(0, '127.0.0.1', () => {
  fs.writeFileSync(portFile, String(server.address().port));
});
EOF

start_fake() {
  # start_fake <state-file> <log-file> <port-file>
  node "$fake_server" --state "$1" --log "$2" --port-file "$3" >"$tmp/fake-stdout.txt" 2>&1 &
  FAKE_PID=$!
  for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30 31 32 33 34 35 36 37 38 39 40 41 42 43 44 45 46 47 48 49 50; do
    [[ -s "$3" ]] && return 0
    sleep 0.1
  done
  fail "fake GitHub server did not start: $(cat "$tmp/fake-stdout.txt")"
}
stop_fake() { kill "$FAKE_PID" 2>/dev/null || true; wait "$FAKE_PID" 2>/dev/null || true; }

run_publish() {
  # run_publish <port> <candidate-manifest> <artifacts-dir> <out-dir> <expect-commit>
  local port="$1"
  GITHUB_TOKEN="test-token-not-a-real-credential" node "$publish_script" publish \
    --repo "$fixture" --manifest "$2" --artifacts-dir "$3" --output-dir "$4" \
    --repo-slug Muxlio/muxlio --api-base "http://127.0.0.1:$port" --expect-commit "$5"
}

# Scenario A: fresh publish creates draft, uploads everything, tags, publishes.
state_a="$tmp/state-a.json"; log_a="$tmp/log-a.txt"; port_a_file="$tmp/port-a.txt"
printf '{"releases":[],"refs":{},"tagObjects":{},"immutable_releases":true}' > "$state_a"
: > "$log_a"
start_fake "$state_a" "$log_a" "$port_a_file"
port_a="$(cat "$port_a_file")"
run_publish "$port_a" "$tmp/stable-candidate.json" "$stable_artifacts" "$tmp/pub-a-out" "$c_stable" >"$tmp/pub-a.json" 2>"$tmp/pub-a-err.txt" \
  || fail "fresh publish failed: $(cat "$tmp/pub-a-err.txt")"
stop_fake
[[ "$(json_field "$tmp/pub-a.json" action)" == "published" ]] || fail "fresh publish action: $(cat "$tmp/pub-a.json")"
node -e "
  const s=JSON.parse(require('fs').readFileSync(process.argv[1],'utf8'));
  const rel=s.releases[0];
  if(!rel) throw new Error('no release created');
  if(rel.draft!==false) throw new Error('release is still a draft');
  if(rel.prerelease!==false) throw new Error('stable release marked prerelease');
  if(rel.make_latest!=='latest') throw new Error('stable make_latest='+rel.make_latest);
  if(rel.assets.length!==20) throw new Error('assets='+rel.assets.length);
  const ref=s.refs['v1.2.3'];
  if(!ref||ref.object.type!=='tag') throw new Error('annotated tag ref missing: '+JSON.stringify(ref));
  const tagObj=s.tagObjects[ref.object.sha];
  if(!tagObj||tagObj.object.sha!==process.argv[2]) throw new Error('tag does not peel to candidate');
" "$state_a" "$c_stable" || fail "fresh publish state assertions failed"
grep -Eq '^DELETE ' "$log_a" && fail "publish must never DELETE anything" || true
ok "fresh publish: draft uploads, annotated tag at candidate, then publish (stable = latest)"

# Scenario B: re-running against the identical published release is idempotent.
log_b="$tmp/log-b.txt"; port_b_file="$tmp/port-b.txt"
: > "$log_b"
start_fake "$state_a" "$log_b" "$port_b_file"
port_b="$(cat "$port_b_file")"
run_publish "$port_b" "$tmp/stable-candidate.json" "$stable_artifacts" "$tmp/pub-b-out" "$c_stable" >"$tmp/pub-b.json" 2>"$tmp/pub-b-err.txt" \
  || fail "idempotent re-publish failed: $(cat "$tmp/pub-b-err.txt")"
stop_fake
[[ "$(json_field "$tmp/pub-b.json" action)" == "already-published" ]] || fail "re-publish action: $(cat "$tmp/pub-b.json")"
if grep -Eq 'assets\?name=' "$log_b"; then fail "idempotent re-publish uploaded assets again"; fi
if grep -Eq '^PATCH ' "$log_b"; then fail "idempotent re-publish patched the release again"; fi
ok "identical published release re-runs as idempotent success with no uploads or edits"

# Scenario C: partial draft resumes with only the missing assets.
state_c="$tmp/state-c.json"; log_c="$tmp/log-c.txt"; port_c_file="$tmp/port-c.txt"
node -e "
  const fs=require('fs'),crypto=require('crypto');
  const dir=process.argv[2];
  const manifest=JSON.parse(fs.readFileSync(dir+'/release-manifest.json','utf8'));
  const all=[...manifest.assets.map(a=>({name:a.name,size:a.size,digest:'sha256:'+a.sha256})),{name:'release-manifest.json',size:fs.statSync(dir+'/release-manifest.json').size,digest:'sha256:'+crypto.createHash('sha256').update(fs.readFileSync(dir+'/release-manifest.json')).digest('hex')}];
  const seed={releases:[{id:42,tag_name:manifest.tag,target_commitish:manifest.commitSha,name:'Muxlio '+manifest.tag,body:JSON.parse(fs.readFileSync(process.argv[3],'utf8')).releases[0].body,draft:true,prerelease:false,html_url:'http://example.invalid/releases/42',upload_url:'http://127.0.0.1/upload{?name,label}',assets:all.slice(0,3)}],refs:{},tagObjects:{},immutable_releases:true,nextId:43};
  // fix upload_url host at server start is unnecessary: publish uses id-based asset path via upload_url from GET responses persisted here; rewrite per-run below.
  fs.writeFileSync(process.argv[1], JSON.stringify(seed));
" "$state_c" "$stable_out" "$state_a"
: > "$log_c"
start_fake "$state_c" "$log_c" "$port_c_file"
port_c="$(cat "$port_c_file")"
node -e "const fs=require('fs');const p=process.argv[1];const s=JSON.parse(fs.readFileSync(p,'utf8'));s.releases[0].upload_url='http://127.0.0.1:'+process.argv[2]+'/repos/Muxlio/muxlio/releases/42/assets{?name,label}';fs.writeFileSync(p,JSON.stringify(s))" "$state_c" "$port_c"
# Restart so the server reloads the corrected upload_url.
stop_fake
: > "$port_c_file"
start_fake "$state_c" "$log_c" "$port_c_file"
port_c="$(cat "$port_c_file")"
run_publish "$port_c" "$tmp/stable-candidate.json" "$stable_artifacts" "$tmp/pub-c-out" "$c_stable" >"$tmp/pub-c.json" 2>"$tmp/pub-c-err.txt" \
  || fail "resume publish failed: $(cat "$tmp/pub-c-err.txt")"
stop_fake
[[ "$(json_field "$tmp/pub-c.json" action)" == "resumed-and-published" ]] || fail "resume action: $(cat "$tmp/pub-c.json")"
asset_posts="$(grep -c 'assets?name=' "$log_c" || true)"
[[ "$asset_posts" == "17" ]] || fail "resume should upload only the 17 missing assets, got $asset_posts posts"
node -e "const s=JSON.parse(require('fs').readFileSync(process.argv[1],'utf8'));if(s.releases[0].draft!==false)throw new Error('resumed release not published');if(s.releases[0].assets.length!==20)throw new Error('assets='+s.releases[0].assets.length)" "$state_c" \
  || fail "resume final state assertions failed"
ok "partial draft resumes: identical assets skipped, missing assets uploaded, then published"

# Scenario D: conflicting draft bytes fail closed before any upload/publish.
state_d="$tmp/state-d.json"; log_d="$tmp/log-d.txt"; port_d_file="$tmp/port-d.txt"
node -e "
  const fs=require('fs');
  const s=JSON.parse(fs.readFileSync(process.argv[2],'utf8'));
  s.releases[0].draft=true; s.releases[0].assets=[{name:'checksums.txt',size:1,digest:'sha256:'+'0'.repeat(64)}];
  delete s.refs['v1.2.3'];
  fs.writeFileSync(process.argv[1], JSON.stringify(s));
" "$state_d" "$state_a"
: > "$log_d"
start_fake "$state_d" "$log_d" "$port_d_file"
port_d="$(cat "$port_d_file")"
if run_publish "$port_d" "$tmp/stable-candidate.json" "$stable_artifacts" "$tmp/pub-d-out" "$c_stable" >"$tmp/pub-d.json" 2>"$tmp/pub-d-err.txt"; then
  stop_fake
  fail "publish accepted conflicting draft asset bytes"
fi
stop_fake
grep -q "conflicting bytes fail closed" "$tmp/pub-d-err.txt" || fail "conflict message: $(cat "$tmp/pub-d-err.txt")"
if grep -Eq 'assets\?name=' "$log_d"; then fail "conflicting publish uploaded assets before failing"; fi
if grep -Eq '^PATCH ' "$log_d"; then fail "conflicting publish patched/published the release"; fi
ok "conflicting draft fails closed before any upload or publish call"

# Scenario E: prerelease publishes marked prerelease and never latest.
resolve "$c_rc" false "$tmp/rc-candidate.json"
rc_artifacts="$tmp/rc-artifacts"
make_bundle "$rc_artifacts" "1.3.0-rc.1" "$c_rc"
state_e="$tmp/state-e.json"; log_e="$tmp/log-e.txt"; port_e_file="$tmp/port-e.txt"
printf '{"releases":[],"refs":{},"tagObjects":{},"immutable_releases":null}' > "$state_e"
: > "$log_e"
start_fake "$state_e" "$log_e" "$port_e_file"
port_e="$(cat "$port_e_file")"
run_publish "$port_e" "$tmp/rc-candidate.json" "$rc_artifacts" "$tmp/pub-e-out" "$c_rc" >"$tmp/pub-e.json" 2>"$tmp/pub-e-err.txt" \
  || fail "prerelease publish failed: $(cat "$tmp/pub-e-err.txt")"
stop_fake
grep -q 'could not verify repository release immutability' "$tmp/pub-e.json" \
  || fail "publication with limited token permissions must report that immutability could not be verified"
node -e "
  const s=JSON.parse(require('fs').readFileSync(process.argv[1],'utf8'));
  const rel=s.releases[0];
  if(!rel||rel.draft!==false) throw new Error('prerelease not published');
  if(rel.prerelease!==true) throw new Error('prerelease flag not set');
  if(rel.make_latest!=='false') throw new Error('prerelease advanced latest: '+rel.make_latest);
" "$state_e" || fail "prerelease state assertions failed"
ok "SemVer prerelease publishes as prerelease and never advances latest"

# Scenario F: a repository reporting immutable releases disabled fails closed
# before any tag or release is created.
state_f="$tmp/state-f.json"; log_f="$tmp/log-f.txt"; port_f_file="$tmp/port-f.txt"
printf '{"releases":[],"refs":{},"tagObjects":{},"immutable_releases":false}' > "$state_f"
: > "$log_f"
start_fake "$state_f" "$log_f" "$port_f_file"
port_f="$(cat "$port_f_file")"
if run_publish "$port_f" "$tmp/stable-candidate.json" "$stable_artifacts" "$tmp/pub-f-out" "$c_stable" >"$tmp/pub-f.json" 2>"$tmp/pub-f-err.txt"; then
  stop_fake
  fail "publish proceeded against a repository with immutable_releases disabled"
fi
stop_fake
grep -q "immutable_releases is disabled" "$tmp/pub-f-err.txt" || fail "immutable-disabled message: $(cat "$tmp/pub-f-err.txt")"
if grep -Eq '^POST ' "$log_f"; then fail "immutable-disabled publish created a tag or release"; fi
node -e "const s=JSON.parse(require('fs').readFileSync(process.argv[1],'utf8'));if(s.releases.length||Object.keys(s.refs).length)throw new Error('tag/release written')" "$state_f" \
  || fail "immutable-disabled publish wrote GitHub state"
ok "repository with immutable releases disabled fails closed before creating a tag or release"

# Scenario G: a pre-existing lightweight tag at the candidate fails closed.
state_g="$tmp/state-g.json"; log_g="$tmp/log-g.txt"; port_g_file="$tmp/port-g.txt"
printf '{"releases":[],"refs":{"v1.2.3":{"ref":"refs/tags/v1.2.3","object":{"sha":"%s","type":"commit"}}},"tagObjects":{},"immutable_releases":true}' "$c_stable" > "$state_g"
: > "$log_g"
start_fake "$state_g" "$log_g" "$port_g_file"
port_g="$(cat "$port_g_file")"
if run_publish "$port_g" "$tmp/stable-candidate.json" "$stable_artifacts" "$tmp/pub-g-out" "$c_stable" >"$tmp/pub-g.json" 2>"$tmp/pub-g-err.txt"; then
  stop_fake
  fail "publish accepted a lightweight tag at the candidate"
fi
stop_fake
grep -q "not an annotated tag" "$tmp/pub-g-err.txt" || fail "lightweight-tag message: $(cat "$tmp/pub-g-err.txt")"
if grep -Eq '^POST ' "$log_g"; then fail "lightweight-tag publish created a release"; fi
ok "pre-existing lightweight tag at the candidate fails closed (annotated tag required)"

# ── Static contracts ─────────────────────────────────────────────────────────

if grep -Eq 'git tag|git push' "$repo/scripts/release-formula.sh"; then
  fail "release-formula.sh must not create/push tags (publication owns tagging)"
fi
grep -Fq 'already-published' "$repo/scripts/release-formula.sh" \
  || fail "release-formula.sh must require the published release tag"
ok "release-formula.sh no longer creates or pushes tags"

if grep -Eq 'git[[:space:]]+(tag|push)|gh release|action-gh-release|softprops' "$repo/.github/workflows/release.yml"; then
  # The workflow delegates to scripts/release-publish.mjs; direct tag/release
  # shell commands and third-party release actions stay forbidden.
  fail "release workflow must publish only via scripts/release-publish.mjs"
fi
grep -Fq 'publish-release:' "$repo/.github/workflows/release.yml" || fail "release workflow is missing the separately permissioned publishing job"
grep -Fq "github.ref == 'refs/heads/main'" "$repo/.github/workflows/release.yml" || fail "publishing job must be restricted to workflow_dispatch from main"
grep -Fq "needs.resolve.outputs.dry_run == 'false'" "$repo/.github/workflows/release.yml" || fail "publishing job must require explicit dry_run=false authorization"
grep -Fq 'environment: release' "$repo/.github/workflows/release.yml" || fail "publishing job must use the protected release environment"
grep -Fq 'actions/attest-build-provenance@e8998f949152b193b063cb0ec769d69d929409be' "$repo/.github/workflows/release.yml" || fail "publishing job must create pinned GitHub build provenance attestations"
publish_release_block="$(awk '/^  publish-release:/{flag=1} flag{print}' "$repo/.github/workflows/release.yml")"
printf '%s\n' "$publish_release_block" | grep -Fq 'fetch-depth: 0' || fail "publishing job must check out full history so candidate ancestry against recorded main can be verified"
printf '%s\n' "$publish_release_block" | grep -Fq 'actions/setup-go@40f1582b2485089dde7abd97c1529aa768e1baff' || fail "publishing job must pin the Go toolchain used for shipped-binary SBOM metadata"
ok "workflow gates publication behind all acceptance jobs, main, non-dry-run authorization, protected environment, and pinned provenance"
printf 'release publication validation passed (%d checks)\n' "$pass_count"

