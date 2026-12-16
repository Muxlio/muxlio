#!/usr/bin/env node
// Publish a validated release-candidate bundle as an immutable GitHub release.
//
// Subcommands:
//   assemble  Recheck the candidate manifest, VERSION, and changelog at the
//             exact candidate commit, verify the four validated platform
//             archives and their SHA-256 sidecars, and write the release
//             asset set (copied archives/manifests/sidecars, checksums.txt,
//             release-manifest.json, and CycloneDX SBOMs). Never rebuilds.
//   plan      Pure planning against a recorded GitHub state fixture:
//             create-draft, resume-draft, already-published, or conflict.
//   publish   Execute the plan against the GitHub REST API: draft release,
//             resumable uploads, completeness verification, annotated tag,
//             then publish. Conflicts fail closed; no existing tag, draft,
//             published release, or asset is ever moved or overwritten.
//
// Credentials are read only from GITHUB_TOKEN in the environment and are
// never printed. Release notes are read from the candidate commit's
// CHANGELOG.md file content and sent as a JSON body value by this script;
// they are never interpolated into a shell command.
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const PLATFORMS = ['darwin/arm64', 'darwin/amd64', 'linux/arm64', 'linux/amd64'];
const SEMVER_RE = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:[0-9A-Za-z-]+)(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$/;
const SHA40_RE = /^[0-9a-f]{40}$/;
const SHA256_RE = /^[0-9a-f]{64}$/;

export class PublishError extends Error {
  constructor(message, code = 1, plan = null) {
    super(message);
    this.code = code;
    this.plan = plan;
  }
}

function fail(message, code = 1) {
  throw new PublishError(message, code);
}

export function validateProductVersion(version) {
  const m = SEMVER_RE.exec(version || '');
  if (!m) return false;
  if (m[4]) {
    for (const id of m[4].split('.')) {
      if (/^\d+$/.test(id) && id.length > 1 && id.startsWith('0')) return false;
    }
  }
  return true;
}

export function isPrerelease(version) {
  const core = String(version).split('+')[0];
  return core.includes('-');
}

export function sha256File(file) {
  const hash = createHash('sha256');
  hash.update(fs.readFileSync(file));
  return hash.digest('hex');
}

export function sha256Buffer(buf) {
  return createHash('sha256').update(buf).digest('hex');
}

function readJson(file, label) {
  try {
    return JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch (e) {
    fail(`${label} is not valid JSON: ${file} (${e.message})`);
  }
}

function walkFiles(dir) {
  const out = [];
  if (!fs.existsSync(dir)) return out;
  const stack = [dir];
  while (stack.length) {
    const cur = stack.pop();
    for (const entry of fs.readdirSync(cur, { withFileTypes: true })) {
      const full = path.join(cur, entry.name);
      if (entry.isDirectory()) stack.push(full);
      else if (entry.isFile()) out.push(full);
    }
  }
  return out.sort();
}

function parseArgs(argv) {
  const opts = {};
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (!a.startsWith('--')) fail(`Unexpected argument: ${a}`, 2);
    const key = a.slice(2);
    if (i + 1 >= argv.length) fail(`--${key} requires a value`, 2);
    opts[key] = argv[++i];
  }
  return opts;
}

function requireOpt(opts, key, label) {
  if (!opts[key]) fail(`Missing required --${key} (${label})`, 2);
  return opts[key];
}

function gitShow(repo, commit, filePath) {
  try {
    return execFileSync('git', ['-C', repo, 'show', `${commit}:${filePath}`], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] });
  } catch {
    return null;
  }
}

function readRepoText(repo, commit, filePath) {
  const fromGit = commit ? gitShow(repo, commit, filePath) : null;
  if (fromGit !== null) return fromGit;
  const full = path.join(repo, filePath);
  return fs.existsSync(full) ? fs.readFileSync(full, 'utf8') : null;
}

function gitIsAncestor(repo, ancestor, descendant) {
  try {
    execFileSync('git', ['-C', repo, 'merge-base', '--is-ancestor', ancestor, descendant], { stdio: 'ignore' });
    return true;
  } catch {
    return false;
  }
}

function gitObjectExists(repo, sha) {
  try {
    execFileSync('git', ['-C', repo, 'cat-file', '-e', `${sha}^{commit}`], { stdio: 'ignore' });
    return true;
  } catch {
    return false;
  }
}

// Recheck candidate identity and the exact validated bytes. Returns the
// candidate manifest plus per-platform archive records. This is the same
// contract scripts/release-candidate.sh verify-candidate enforces, plus
// commit-derived VERSION/changelog rechecks and the expected dry-run mode.
export function verifyCandidate({ repo, manifestPath, artifactsDir, expectCommit = '', expectVersion = '', expectDryRun = false }) {
  const errors = [];
  const candidate = readJson(manifestPath, 'Candidate manifest');
  const version = candidate.version;
  const commit = candidate.commitSha;
  const tag = candidate.tag;
  if (candidate.kind !== 'muxlio-release-candidate') errors.push(`manifest kind is '${candidate.kind}', expected muxlio-release-candidate`);
  if (String(candidate.schemaVersion) !== '1') errors.push(`manifest schemaVersion is '${candidate.schemaVersion}', expected 1`);
  if (!validateProductVersion(version || '')) errors.push(`manifest version is not valid SemVer: ${version}`);
  if (tag !== `v${version}`) errors.push(`manifest tag '${tag}' is not v${version}`);
  if (!SHA40_RE.test(commit || '')) errors.push(`manifest commitSha is not a full 40-hex SHA: ${commit}`);
  if (candidate.candidateId !== `${version}-${commit}`) errors.push(`manifest candidateId is '${candidate.candidateId}', expected ${version}-${commit}`);
  if (!SHA40_RE.test(candidate.mainSha || '')) errors.push(`manifest mainSha is not a full 40-hex SHA: ${candidate.mainSha}`);
  const expectedPrerelease = validateProductVersion(version || '') ? isPrerelease(version) : null;
  if (expectedPrerelease !== null && candidate.prerelease !== expectedPrerelease) {
    errors.push(`manifest prerelease=${candidate.prerelease} disagrees with version ${version} (expected ${expectedPrerelease})`);
  }
  if (candidate.dryRun !== expectDryRun) {
    errors.push(expectDryRun
      ? 'manifest dryRun is not true: dry-run assembly requires a dry-run candidate'
      : 'manifest dryRun is not false: publication requires explicit non-dry-run authorization (dispatch with dry_run=false)');
  }
  const expectedPlatforms = JSON.stringify(PLATFORMS);
  if (JSON.stringify(candidate.platforms) !== expectedPlatforms) {
    errors.push(`manifest platforms are ${JSON.stringify(candidate.platforms)}, expected the four release platforms`);
  }
  if (expectCommit && expectCommit !== commit) errors.push(`expected commit ${expectCommit} does not match manifest commitSha ${commit}`);
  if (expectVersion && expectVersion !== version) errors.push(`expected version ${expectVersion} does not match manifest version ${version}`);

  // Commit-derived rechecks: VERSION and the changelog heading are read from
  // the candidate commit object, never from a movable branch or worktree.
  const versionRaw = gitShow(repo, commit, 'VERSION');
  if (versionRaw === null) {
    errors.push(`no VERSION file at candidate commit ${commit}`);
  } else if (versionRaw !== version && versionRaw !== `${version}\n`) {
    errors.push(`VERSION at ${commit} is ${JSON.stringify(versionRaw)}, expected exactly one line containing '${version}'`);
  }
  const changelog = gitShow(repo, commit, 'CHANGELOG.md');
  if (changelog === null) {
    errors.push(`no CHANGELOG.md at candidate commit ${commit}`);
  } else {
    const escaped = String(version).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    if (!new RegExp(`^## ${escaped}([ \\t]|$)`, 'm').test(changelog)) {
      errors.push(`CHANGELOG.md at ${commit} has no release entry heading for version ${version}`);
    }
  }
  if (SHA40_RE.test(candidate.mainSha || '') && SHA40_RE.test(commit || '')) {
    if (!gitObjectExists(repo, candidate.mainSha)) {
      errors.push(`recorded main ${candidate.mainSha} is not present in this checkout; fetch full history (e.g. actions/checkout fetch-depth: 0) so candidate ancestry can be verified`);
    } else if (!gitIsAncestor(repo, commit, candidate.mainSha)) {
      errors.push(`candidate ${commit} is not an ancestor of recorded main ${candidate.mainSha}`);
    }
  }

  const allFiles = walkFiles(artifactsDir);
  const byBasename = new Map();
  for (const f of allFiles) {
    const base = path.basename(f);
    if (!byBasename.has(base)) byBasename.set(base, []);
    byBasename.get(base).push(f);
  }
  const platforms = [];
  const expectedArchiveNames = [];
  for (const platform of PLATFORMS) {
    const [os, arch] = platform.split('/');
    const stem = `muxlio_${version}_${os}_${arch}`;
    const archiveName = `${stem}.tar.gz`;
    expectedArchiveNames.push(archiveName);
    const found = byBasename.get(archiveName) || [];
    if (found.length === 0) {
      errors.push(`missing platform archive: ${platform} (${archiveName}); if the validated bundle artifact has expired, re-run the release-candidate pipeline to produce a new validated bundle (publication never rebuilds or mixes rebuilt bytes)`);
      continue;
    }
    if (found.length !== 1) {
      errors.push(`duplicate platform archives for ${platform} (${archiveName}): ${found.length} copies`);
      continue;
    }
    const archivePath = found[0];
    const manifestPathP = `${archivePath.replace(/\.tar\.gz$/, '')}.manifest.json`;
    const sidecarPath = `${archivePath}.sha256`;
    if (!fs.existsSync(manifestPathP)) { errors.push(`missing per-platform manifest for ${platform}`); continue; }
    if (!fs.existsSync(sidecarPath)) { errors.push(`missing SHA-256 sidecar for ${platform}`); continue; }
    const per = readJson(manifestPathP, `Per-platform manifest for ${platform}`);
    if (per.productVersion !== version) errors.push(`${platform} manifest productVersion is '${per.productVersion}', expected ${version}`);
    if (per.commitSha !== commit) errors.push(`${platform} manifest commitSha is '${per.commitSha}', expected candidate ${commit}`);
    if (per.os !== os || per.arch !== arch) errors.push(`${platform} manifest targets ${per.os}/${per.arch}, expected ${platform}`);
    const sidecarSha = fs.readFileSync(sidecarPath, 'utf8').trim().split(/\s+/)[0] || '';
    const actualSha = sha256File(archivePath);
    if (!SHA256_RE.test(sidecarSha)) errors.push(`${platform} sidecar is not a SHA-256 value: '${sidecarSha}'`);
    else if (sidecarSha !== actualSha) errors.push(`archive checksum mismatch for ${platform}: sidecar ${sidecarSha} != actual ${actualSha}`);
    platforms.push({
      platform, os, arch, stem, archiveName, archivePath, manifestPath: manifestPathP, sidecarPath,
      perPlatformManifest: per, sha256: actualSha, size: fs.statSync(archivePath).size,
    });
  }
  for (const f of allFiles) {
    const base = path.basename(f);
    if (base.startsWith('muxlio_') && base.endsWith('.tar.gz') && !expectedArchiveNames.includes(base)) {
      errors.push(`unexpected archive in candidate bundle: ${base}`);
    }
  }
  if (errors.length) {
    throw new PublishError(`Candidate re-verification failed:\n${errors.map((e) => `  - ${e}`).join('\n')}`, 1);
  }
  return { candidate, platforms, changelog };
}

export function extractChangelogSection(changelog, version) {
  const escaped = String(version).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const re = new RegExp(`^## ${escaped}([ \\t][^\\n]*)?\\n`, 'm');
  const m = re.exec(changelog);
  if (!m) fail(`CHANGELOG.md has no release entry heading for version ${version}`);
  const start = m.index + m[0].length;
  const rest = changelog.slice(start);
  const next = rest.search(/^## /m);
  const section = (next === -1 ? rest : rest.slice(0, next)).trim();
  if (!section) fail(`CHANGELOG.md entry for version ${version} is empty`);
  return section;
}

// ── SBOM (CycloneDX) ────────────────────────────────────────────────────────

function parseGoModComponents(text, sourceLabel) {
  const components = [];
  if (!text) return components;
  const lines = text.split('\n');
  let inRequire = false;
  for (const raw of lines) {
    const line = raw.trim();
    if (line.startsWith('require (')) { inRequire = true; continue; }
    if (inRequire && line === ')') { inRequire = false; continue; }
    let entry = null;
    if (inRequire) entry = line;
    else if (line.startsWith('require ')) entry = line.slice('require '.length).trim();
    if (!entry) continue;
    const cleaned = entry.replace(/\s*\/\/.*$/, '').trim();
    if (!cleaned) continue;
    const parts = cleaned.split(/\s+/);
    if (parts.length < 2) continue;
    const [mod, ver] = parts;
    components.push({
      type: 'library', name: mod, version: ver,
      purl: `pkg:golang/${mod}@${ver}`,
      properties: [{ name: 'muxlio:source', value: sourceLabel }],
    });
  }
  return components;
}

function collectGoComponents(repo, commit, version) {
  const out = [];
  out.push(...parseGoModComponents(readRepoText(repo, commit, 'muxlio-core/go.mod'), 'muxlio-core/go.mod'));
  out.push(...parseGoModComponents(readRepoText(repo, commit, 'muxlio-adapters/go.mod'), 'muxlio-adapters/go.mod'));
  // Local replace directives ship the product's own modules at this version.
  for (const mod of ['github.com/muxlio/muxlio-core', 'github.com/muxlio/muxlio-adapters']) {
    out.push({
      type: 'library', name: mod, version,
      purl: `pkg:golang/${mod}@${version}`,
      properties: [{ name: 'muxlio:source', value: 'local module shipped in this release' }],
    });
  }
  return out;
}

function parseGoVersionM(output) {
  const components = [];
  for (const line of String(output).split('\n')) {
    const parts = line.trim().split(/\s+/);
    if (parts[0] === 'dep' && parts.length >= 3) {
      const [, mod, ver] = parts;
      components.push({
        type: 'library', name: mod, version: ver,
        purl: `pkg:golang/${mod}@${ver}`,
        properties: [{ name: 'muxlio:source', value: 'go version -m on shipped binary' }],
      });
    }
  }
  return components;
}

function collectNodeComponentsFromLockfile(text) {
  const components = [];
  if (!text) return components;
  let lock;
  try { lock = JSON.parse(text); } catch { return components; }
  const packages = lock.packages || {};
  for (const [key, info] of Object.entries(packages)) {
    if (!key || !info || !info.version) continue;
    const name = info.name || key.split('node_modules/').pop();
    if (!name) continue;
    components.push({
      type: 'library', name, version: info.version,
      purl: `pkg:npm/${name}@${info.version}`,
      properties: [{ name: 'muxlio:source', value: 'package-lock.json' }],
    });
  }
  return components;
}

function collectShippedFromArchive(archivePath) {
  const result = { node: [], go: [], extracted: false };
  // Never extract a validated archive onto disk as a tree: a tampered bundle
  // (with a recomputed sidecar) could otherwise plant files or symlinks via
  // tar member paths (`../`, absolute targets) that persist into the later,
  // credentialed publish step on the same runner. Instead, list members,
  // reject unsafe member paths outright, and stream only the specific
  // package.json / binary members we need to stdout.
  let members;
  try {
    members = execFileSync('tar', ['-tzf', archivePath], { encoding: 'utf8', maxBuffer: 32 * 1024 * 1024 })
      .split('\n').filter(Boolean);
  } catch {
    fail(`validated archive is not a readable tar.gz (refusing to guess its SBOM contents): ${path.basename(archivePath)}`);
  }
  for (const member of members) {
    const normalized = member.replace(/\\/g, '/');
    if (normalized.startsWith('/') || /^[A-Za-z]:\//.test(normalized) || normalized.split('/').includes('..')) {
      fail(`unsafe tar member path in validated archive ${path.basename(archivePath)}: ${member}`);
    }
  }
  result.extracted = true;
  for (const member of members) {
    if (!member.includes('/node_modules/') || !member.endsWith('/package.json')) continue;
    try {
      const data = spawnSync('tar', ['-xOzf', archivePath, member], { encoding: 'utf8', maxBuffer: 8 * 1024 * 1024 });
      if (data.error || data.status !== 0 || !data.stdout) continue;
      const pkg = JSON.parse(data.stdout);
      if (pkg && pkg.name && pkg.version) {
        result.node.push({
          type: 'library', name: pkg.name, version: pkg.version,
          purl: `pkg:npm/${pkg.name}@${pkg.version}`,
          properties: [{ name: 'muxlio:source', value: 'shipped compiler node_modules package.json' }],
        });
      }
    } catch { /* ignore malformed package.json in fixture archives */ }
  }
  // Prefer module metadata embedded in the shipped Go binaries when the
  // Go toolchain is available on the publishing runner. Binaries are
  // streamed to a fixed temp filename we choose (never the member name).
  const bins = members.filter((f) => /\/(bin|libexec\/muxlio\/adapters)\/[^/]+$/.test(f) && !f.endsWith('.json')).slice(0, 16);
  if (bins.length) {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'muxlio-sbom-'));
    try {
      bins.forEach((member, i) => {
        const dest = path.join(tmp, `bin-${i}`);
        let fd;
        try {
          fd = fs.openSync(dest, 'w');
          execFileSync('tar', ['-xOzf', archivePath, member], { stdio: ['ignore', fd, 'ignore'] });
        } catch { return; } finally { if (fd !== undefined) fs.closeSync(fd); }
        try {
          const out = execFileSync('go', ['version', '-m', dest], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] });
          result.go.push(...parseGoVersionM(out));
        } catch { /* not a Go binary or no toolchain; go.mod inventory applies */ }
      });
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  }
  return result;
}

function dedupeComponents(components) {
  const seen = new Map();
  for (const c of components) {
    const platformProp = (c.properties || []).find((p) => p.name === 'muxlio:platform');
    const key = `${c.purl || c.name}@${c.version || ''}|${platformProp ? platformProp.value : ''}|${(c.hashes || []).map((h) => h.content).join(',')}`;
    if (!seen.has(key)) seen.set(key, c);
  }
  return [...seen.values()].sort((a, b) => String(a.purl || a.name).localeCompare(String(b.purl || b.name)));
}

function cyclonedx({ version, commit, platformLabel, components }) {
  return {
    bomFormat: 'CycloneDX',
    specVersion: '1.5',
    version: 1,
    metadata: {
      component: { type: 'application', name: 'muxlio', version, 'bom-ref': `muxlio@${version}` },
      properties: [
        { name: 'muxlio:commitSha', value: commit },
        { name: 'muxlio:platform', value: platformLabel },
      ],
    },
    components,
  };
}

// ── assemble ────────────────────────────────────────────────────────────────

export function assembleRelease({ repo, manifestPath, artifactsDir, outputDir, expectCommit = '', expectVersion = '', expectDryRun = false }) {
  const { candidate, platforms, changelog } = verifyCandidate({ repo, manifestPath, artifactsDir, expectCommit, expectVersion, expectDryRun });
  const { version, commitSha: commit, tag, prerelease } = candidate;
  fs.mkdirSync(outputDir, { recursive: true });

  const assets = []; // {name, sha256, size, platform?}
  const recordAsset = (name, filePath, platformLabel) => {
    const rec = { name, sha256: sha256File(filePath), size: fs.statSync(filePath).size };
    if (platformLabel) rec.platform = platformLabel;
    assets.push(rec);
    return rec;
  };

  for (const p of platforms) {
    const destArchive = path.join(outputDir, p.archiveName);
    fs.copyFileSync(p.archivePath, destArchive);
    recordAsset(p.archiveName, destArchive, p.platform);
    const manifestName = `${p.stem}.manifest.json`;
    const destManifest = path.join(outputDir, manifestName);
    fs.copyFileSync(p.manifestPath, destManifest);
    recordAsset(manifestName, destManifest, p.platform);
    const sidecarName = `${p.archiveName}.sha256`;
    const destSidecar = path.join(outputDir, sidecarName);
    fs.copyFileSync(p.sidecarPath, destSidecar);
    recordAsset(sidecarName, destSidecar, p.platform);
  }

  const candidateCopy = path.join(outputDir, 'candidate-manifest.json');
  fs.copyFileSync(manifestPath, candidateCopy);
  recordAsset('candidate-manifest.json', candidateCopy);

  // Per-platform and aggregate SBOMs. Go coverage comes from the candidate
  // commit's go.mod files (plus go version -m on shipped binaries when
  // extraction succeeds); Node coverage comes from the shipped compiler
  // node_modules package.json files, falling back to package-lock.json.
  const baseGo = collectGoComponents(repo, commit, version);
  const lockText = readRepoText(repo, commit, 'package-lock.json');
  const lockNode = collectNodeComponentsFromLockfile(lockText);
  const perPlatformSboms = {};
  const aggregateComponents = [];
  for (const p of platforms) {
    const shipped = collectShippedFromArchive(p.archivePath);
    const nodeComponents = shipped.extracted && shipped.node.length ? shipped.node : lockNode;
    const productComponents = [];
    for (const f of (p.perPlatformManifest.files || [])) {
      if (f.type === 'file' && f.sha256 && (f.path.startsWith('bin/') || f.path.startsWith('libexec/muxlio/adapters/'))) {
        productComponents.push({
          type: 'application', name: f.path, version,
          hashes: [{ alg: 'SHA-256', content: f.sha256 }],
          properties: [{ name: 'muxlio:platform', value: p.platform }],
        });
      }
    }
    const components = dedupeComponents([...baseGo, ...shipped.go, ...nodeComponents, ...productComponents]);
    perPlatformSboms[p.platform] = components;
    aggregateComponents.push(...components);
    const sbomName = `sbom-${p.os}-${p.arch}.cdx.json`;
    const sbomPath = path.join(outputDir, sbomName);
    fs.writeFileSync(sbomPath, `${JSON.stringify(cyclonedx({ version, commit, platformLabel: p.platform, components }), null, 2)}\n`);
    recordAsset(sbomName, sbomPath, p.platform);
  }
  const aggregateSbomPath = path.join(outputDir, 'sbom.cyclonedx.json');
  fs.writeFileSync(aggregateSbomPath, `${JSON.stringify(cyclonedx({ version, commit, platformLabel: 'all', components: dedupeComponents(aggregateComponents) }), null, 2)}\n`);
  recordAsset('sbom.cyclonedx.json', aggregateSbomPath);

  // checksums.txt covers every asset assembled so far: archives, per-platform
  // manifests and sidecars, candidate manifest, and SBOMs. The aggregate
  // manifest hashes checksums.txt itself; neither metadata file can hash
  // itself, so release-manifest.json is verified by its signed digest and its
  // internally recorded asset inventory.
  const checksumLines = [...assets]
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((a) => `${a.sha256}  ${a.name}`);
  const checksumsPath = path.join(outputDir, 'checksums.txt');
  fs.writeFileSync(checksumsPath, `${checksumLines.join('\n')}\n`);
  recordAsset('checksums.txt', checksumsPath);

  const releaseNotes = extractChangelogSection(changelog, version);
  fs.writeFileSync(path.join(outputDir, 'release-notes.md'), `${releaseNotes}\n`);

  const sortedAssets = [...assets].sort((a, b) => a.name.localeCompare(b.name));
  const expectedReleaseName = `Muxlio ${tag}`;
  const expectedReleaseBody = releaseBody(releaseNotes, { tag, commitSha: commit });
  const releaseManifest = {
    schemaVersion: '1',
    kind: 'muxlio-release',
    version,
    tag,
    commitSha: commit,
    mainSha: candidate.mainSha,
    candidateId: candidate.candidateId,
    prerelease: prerelease === true,
    dryRun: candidate.dryRun,
    releaseName: expectedReleaseName,
    releaseBodySha256: sha256Buffer(Buffer.from(expectedReleaseBody, 'utf8')),
    upgradeBaselineCommit: candidate.upgradeBaselineCommit ?? null,
    upgradeBaselineStatus: candidate.upgradeBaselineStatus ?? 'missing',
    platforms: PLATFORMS,
    archives: platforms.map((p) => ({ name: p.archiveName, platform: p.platform, sha256: p.sha256, size: p.size })),
    sboms: [
      'sbom.cyclonedx.json',
      ...PLATFORMS.map((pl) => { const [os, arch] = pl.split('/'); return `sbom-${os}-${arch}.cdx.json`; }),
    ],
    assets: sortedAssets,
    notes: {
      checksums: 'checksums.txt lists SHA-256 hashes of every release asset assembled before checksums.txt and release-manifest.json, including archives, manifests, sidecars, candidate manifest, and SBOMs.',
      selfReference: 'release-manifest.json lists every uploaded asset except itself; verify it by name and size, then verify all listed hashes.',
      integrityVsAuthenticity: 'checksums.txt and release-manifest.json prove integrity (bytes match the recorded hashes). Authenticity (bytes came from the protected release workflow at the recorded commit) additionally requires the GitHub artifact attestation for the archive digest; see muxlio-docs/release-candidate.md.',
      immutableReleases: 'Publish with the repository immutable-releases setting enabled where available; published tags and assets are never modified, moved, or overwritten by this tooling.',
    },
  };
  const releaseManifestPath = path.join(outputDir, 'release-manifest.json');
  fs.writeFileSync(releaseManifestPath, `${JSON.stringify(releaseManifest, null, 2)}\n`);
  return { candidate, platforms, releaseManifest, releaseManifestPath, releaseNotes, outputDir };
}

export function expectedUploads(releaseManifest, assetsDir) {
  // release-manifest.json uploads alongside the assets it lists (it cannot
  // list its own hash). Local identity is recomputed from disk.
  const files = new Map();
  for (const a of releaseManifest.assets || []) {
    files.set(a.name, { name: a.name, sha256: a.sha256, size: a.size, platform: a.platform || null });
  }
  const selfPath = path.join(assetsDir, 'release-manifest.json');
  if (fs.existsSync(selfPath)) {
    files.set('release-manifest.json', {
      name: 'release-manifest.json', sha256: sha256File(selfPath), size: fs.statSync(selfPath).size, platform: null,
    });
  }
  return [...files.values()].sort((x, y) => x.name.localeCompare(y.name));
}

// ── plan (pure, fixture-driven) ─────────────────────────────────────────────
// GitHub state fixture shape:
//   { "release": null | { id, tag_name, target_commitish, draft, prerelease,
//                         name, html_url, assets: [{name, size, digest}] },
//     "tag": null | { objectSha, objectType: "tag"|"commit", peeledCommitSha?,
//                     sha?, type? } }
export function computePlan(releaseManifest, assetsDir, ghState = {}) {
  const errors = [];
  const warnings = [];
  const { version, tag, commitSha: commit, prerelease } = releaseManifest;
  if (!validateProductVersion(version || '')) errors.push(`release manifest version is not valid SemVer: ${version}`);
  if (tag !== `v${version}`) errors.push(`release manifest tag '${tag}' is not v${version}`);
  if (!SHA40_RE.test(commit || '')) errors.push(`release manifest commitSha is not a full 40-hex SHA: ${commit}`);
  if (releaseManifest.prerelease !== isPrerelease(version || '')) {
    errors.push(`release manifest prerelease=${releaseManifest.prerelease} disagrees with version ${version}`);
  }
  if (releaseManifest.dryRun !== false) errors.push('release manifest dryRun is not false; publication needs explicit non-dry-run authorization');
  if (releaseManifest.releaseName !== undefined && releaseManifest.releaseName !== `Muxlio ${tag}`) {
    errors.push(`release manifest releaseName is '${releaseManifest.releaseName}', expected 'Muxlio ${tag}'`);
  }
  if (releaseManifest.releaseBodySha256 !== undefined && !SHA256_RE.test(String(releaseManifest.releaseBodySha256))) {
    errors.push(`release manifest releaseBodySha256 is not a SHA-256 value: ${releaseManifest.releaseBodySha256}`);
  }

  // Local byte identity is recomputed, never trusted from the manifest alone.
  const expected = [];
  for (const rec of releaseManifest.assets || []) {
    const full = path.join(assetsDir, rec.name);
    if (!fs.existsSync(full)) { errors.push(`expected asset missing locally: ${rec.name}`); continue; }
    const actualSha = sha256File(full);
    const size = fs.statSync(full).size;
    if (actualSha !== rec.sha256) errors.push(`local asset ${rec.name} SHA-256 ${actualSha} != manifest ${rec.sha256}`);
    if (size !== rec.size) errors.push(`local asset ${rec.name} size ${size} != manifest ${rec.size}`);
    expected.push({ name: rec.name, sha256: actualSha, size, platform: rec.platform || null });
  }
  const selfPath = path.join(assetsDir, 'release-manifest.json');
  if (fs.existsSync(selfPath)) {
    expected.push({ name: 'release-manifest.json', sha256: sha256File(selfPath), size: fs.statSync(selfPath).size, platform: null });
  } else {
    errors.push('release-manifest.json missing locally');
  }
  expected.sort((a, b) => a.name.localeCompare(b.name));
  const expectedByName = new Map(expected.map((e) => [e.name, e]));

  const release = ghState.release || null;
  const tagInfo = ghState.tag || null;
  let peeledCommit = null;
  if (tagInfo) {
    peeledCommit = tagInfo.peeledCommitSha
      || (tagInfo.objectType === 'tag' || tagInfo.type === 'tag' ? null : (tagInfo.objectSha || tagInfo.sha || null));
  }

  let action = 'create-draft';
  const uploads = [];
  const skips = [];

  const tagType = tagInfo ? (tagInfo.objectType || tagInfo.type || null) : null;
  if (tagInfo && tagType && tagType !== 'tag') {
    errors.push(`tag ${tag} already exists as a ${tagType}, not an annotated tag; refusing to publish against a non-annotated tag`);
  }
  if (tagInfo && !peeledCommit) {
    errors.push(`tag ${tag} exists but its commit target could not be verified; refusing to guess tag identity`);
  }
  if (tagInfo && peeledCommit && peeledCommit !== commit) {
    errors.push(`tag ${tag} already exists at commit ${peeledCommit}, not candidate ${commit}; refusing to move or overwrite it`);
  }

  if (release) {
    if (release.tag_name !== tag) errors.push(`existing release tag_name is '${release.tag_name}', expected ${tag}; refusing to modify a different release`);
    const targetOk = release.target_commitish === commit || peeledCommit === commit;
    if (!targetOk) {
      errors.push(`existing release target_commitish is '${release.target_commitish || '<missing>'}', not candidate ${commit} (and tag does not peel to it)`);
    }
    const expectedName = releaseManifest.releaseName || `Muxlio ${tag}`;
    if (release.name !== expectedName) {
      errors.push(`existing release name is '${release.name ?? '<missing>'}', expected '${expectedName}'; refusing to modify a different release`);
    }
    if (releaseManifest.releaseBodySha256 && SHA256_RE.test(String(releaseManifest.releaseBodySha256))) {
      if (!release.body || sha256Buffer(Buffer.from(String(release.body), 'utf8')) !== releaseManifest.releaseBodySha256) {
        errors.push('existing release body does not match the manifest releaseBodySha256; refusing to modify a release with different notes/metadata');
      }
    }
    if (Boolean(release.prerelease) !== Boolean(prerelease)) {
      errors.push(`existing release prerelease=${release.prerelease} disagrees with manifest prerelease=${prerelease}`);
    }
    // A published release is only an idempotent success when GitHub's tag
    // ref itself is present and verified above to peel to this candidate.
    // target_commitish is creation metadata and is not proof of the current
    // tag target; accepting it alone could bless a missing or moved tag.
    if (!release.draft && !tagInfo) {
      errors.push(`published release ${tag} exists but its tag ref could not be verified; refusing to treat target_commitish as tag identity`);
    }
    const remoteByName = new Map();
    for (const a of release.assets || []) {
      if (remoteByName.has(a.name)) errors.push(`duplicate remote asset: ${a.name}`);
      remoteByName.set(a.name, a);
    }
    for (const extra of remoteByName.keys()) {
      if (!expectedByName.has(extra)) errors.push(`unexpected remote asset on existing release: ${extra}; refusing to modify it`);
    }
    for (const exp of expected) {
      const remote = remoteByName.get(exp.name);
      if (!remote) { uploads.push(exp.name); continue; }
      const remoteSha = remote.digest && String(remote.digest).startsWith('sha256:') ? String(remote.digest).slice('sha256:'.length) : null;
      if (!remoteSha || !SHA256_RE.test(remoteSha)) {
        errors.push(`remote asset ${exp.name} has no verifiable SHA-256 digest; refusing to treat matching size as byte identity`);
      } else if (remoteSha !== exp.sha256) {
        errors.push(`remote asset ${exp.name} SHA-256 ${remoteSha} != expected ${exp.sha256}; conflicting bytes fail closed`);
      } else if (typeof remote.size === 'number' && remote.size !== exp.size) {
        errors.push(`remote asset ${exp.name} size ${remote.size} != expected ${exp.size}`);
      } else {
        skips.push(exp.name);
      }
    }
    if (release.draft) {
      action = errors.length ? 'conflict' : 'resume-draft';
    } else {
      action = errors.length ? 'conflict' : 'already-published';
      if (!errors.length && uploads.length) {
        errors.push(`published release is incomplete (missing: ${uploads.join(', ')}) and immutable releases cannot be completed in place; publish a new patch release instead`);
        action = 'conflict';
      }
    }
  } else if (tagInfo) {
    action = errors.length ? 'conflict' : 'create-draft-reuse-tag';
    uploads.push(...expected.map((e) => e.name));
  } else {
    action = errors.length ? 'conflict' : 'create-draft';
    uploads.push(...expected.map((e) => e.name));
  }
  if (release && release.draft && !errors.length) uploads.sort();

  const ok = errors.length === 0;
  return {
    schemaVersion: '1',
    kind: 'muxlio-release-publication-plan',
    ok,
    action: ok ? action : 'conflict',
    version, tag, commitSha: commit, prerelease: Boolean(prerelease),
    errors, warnings,
    uploads: ok ? uploads : [],
    skips: ok ? skips : [],
    expectedAssets: expected,
    releaseId: release && release.id !== undefined ? release.id : null,
    releaseUrl: release && release.html_url ? release.html_url : null,
    draft: release ? Boolean(release.draft) : true,
  };
}

// ── GitHub REST client ──────────────────────────────────────────────────────

class GitHubClient {
  constructor({ apiBase, slug, token }) {
    this.apiBase = String(apiBase).replace(/\/$/, '');
    this.slug = slug;
    this.token = token;
  }
  async request(method, urlPath, body) {
    const url = /^https?:\/\//.test(urlPath) ? urlPath : `${this.apiBase}${urlPath}`;
    const headers = {
      Authorization: `Bearer ${this.token}`,
      Accept: 'application/vnd.github+json',
      'X-GitHub-Api-Version': '2022-11-28',
      'User-Agent': 'muxlio-release-publish',
    };
    let payload;
    if (body !== undefined && body !== null && !Buffer.isBuffer(body)) {
      headers['Content-Type'] = 'application/json';
      payload = JSON.stringify(body);
    } else if (Buffer.isBuffer(body)) {
      headers['Content-Type'] = 'application/octet-stream';
      payload = body;
    }
    let res;
    try {
      res = await fetch(url, { method, headers, body: payload });
    } catch (e) {
      fail(`GitHub request failed (${method} ${new URL(url).pathname}): ${e.message}`);
    }
    const text = await res.text();
    let data = null;
    if (text) { try { data = JSON.parse(text); } catch { data = null; } }
    if (!res.ok) {
      const ghMsg = data && data.message ? String(data.message).slice(0, 300) : `HTTP ${res.status}`;
      const err = new PublishError(`GitHub API ${method} ${new URL(url).pathname} failed: ${ghMsg}`, res.status === 404 ? 404 : 1);
      err.status = res.status;
      err.data = data;
      throw err;
    }
    return data;
  }
  async getReleaseByTag(tag) {
    try {
      return await this.request('GET', `/repos/${this.slug}/releases/tags/${encodeURIComponent(tag)}`);
    } catch (e) {
      if (e.status !== 404) throw e;
      return null;
    }
  }
  async listReleases() {
    const out = [];
    for (let page = 1; page <= 10; page += 1) {
      const list = await this.request('GET', `/repos/${this.slug}/releases?per_page=100&page=${page}`);
      if (!Array.isArray(list) || !list.length) break;
      out.push(...list);
      if (list.length < 100) break;
    }
    return out;
  }
  async getTagRef(tag) {
    try {
      const ref = await this.request('GET', `/repos/${this.slug}/git/refs/tags/${encodeURIComponent(tag)}`);
      return normalizeTagRef(ref);
    } catch (e) {
      if (e.status !== 404) throw e;
      return null;
    }
  }
}

function normalizeTagRef(ref) {
  if (!ref || !ref.object) return null;
  return { objectSha: ref.object.sha, objectType: ref.object.type };
}

async function fetchGhState(client, tag) {
  let release = await client.getReleaseByTag(tag);
  if (!release) {
    const drafts = await client.listReleases().catch(() => []);
    release = drafts.find((r) => r.tag_name === tag) || null;
  }
  let tagInfo = await client.getTagRef(tag);
  if (tagInfo && tagInfo.objectType === 'tag') {
    try {
      const obj = await client.request('GET', `/repos/${client.slug}/git/tags/${tagInfo.objectSha}`);
      tagInfo = { ...tagInfo, peeledCommitSha: obj && obj.object ? obj.object.sha : null };
    } catch { /* peeled unknown; plan will fail closed if a release also disagrees */ }
  }
  return { release, tag: tagInfo };
}

function releaseBody(notes, manifest) {
  const footer = [
    '',
    '---',
    `Muxlio ${manifest.tag} published from commit ${manifest.commitSha} by the protected release workflow.`,
    'Verify integrity with checksums.txt / release-manifest.json, and authenticity with the GitHub artifact attestation for the archive digest (see the release-candidate documentation).',
    'Published releases are immutable: defects are fixed by publishing a new patch release, never by modifying these assets.',
  ].join('\n');
  return `${notes}\n${footer}`;
}

async function ensureAnnotatedTag(client, slug, tag, commit) {
  const existing = await client.getTagRef(tag);
  if (existing) {
    if (existing.objectType !== 'tag') {
      fail(`tag ${tag} already exists as a ${existing.objectType || 'unknown'} ref, not an annotated tag; refusing to publish against a non-annotated tag`);
    }
    let peeled = existing.peeledCommitSha || null;
    if (!peeled && existing.objectType === 'tag') {
      const obj = await client.request('GET', `/repos/${slug}/git/tags/${existing.objectSha}`);
      peeled = obj && obj.object ? obj.object.sha : null;
    }
    if (peeled !== commit) {
      fail(`tag ${tag} already exists and peels to ${peeled || '<unknown>'}, not candidate ${commit}; refusing to move it`);
    }
    return { created: false, sha: existing.objectSha };
  }
  const tagObject = await client.request('POST', `/repos/${slug}/git/tags`, {
    tag,
    message: `Muxlio ${tag}`,
    object: commit,
    type: 'commit',
    tagger: { name: 'github-actions[bot]', email: '41898282+github-actions[bot]@users.noreply.github.com' },
  });
  try {
    await client.request('POST', `/repos/${slug}/git/refs`, { ref: `refs/tags/${tag}`, sha: tagObject.sha });
  } catch (e) {
    if (e.status !== 422) throw e;
    // A concurrent/previous attempt created the ref. Accept only an exact
    // peel to the candidate commit; never move an existing tag.
    const after = await client.getTagRef(tag);
    if (after && after.objectType !== 'tag') fail(`tag ${tag} was created concurrently as a ${after.objectType || 'unknown'} ref, not an annotated tag; refusing`);
    let peeled = null;
    if (after && after.objectType === 'tag') {
      const obj = await client.request('GET', `/repos/${slug}/git/tags/${after.objectSha}`);
      peeled = obj && obj.object ? obj.object.sha : null;
    }
    if (!after || peeled !== commit) fail(`tag ${tag} was created concurrently but does not peel to candidate ${commit}; refusing`);
  }
  return { created: true, sha: tagObject.sha };
}

export async function publishRelease(opts) {
  const token = process.env.GITHUB_TOKEN || '';
  if (!token) fail('GITHUB_TOKEN is required for publish (it is read from the environment and never printed)', 2);
  const slug = opts.repoSlug || process.env.GITHUB_REPOSITORY || '';
  if (!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(slug)) fail(`--repo-slug must be owner/repo, got: ${slug || '<unset>'}`, 2);
  const apiBase = opts.apiBase || process.env.GITHUB_API_URL || 'https://api.github.com';
  const client = new GitHubClient({ apiBase, slug, token });

  const assembled = assembleRelease({
    repo: opts.repo, manifestPath: opts.manifest, artifactsDir: opts.artifactsDir,
    outputDir: opts.outputDir, expectCommit: opts.expectCommit || '', expectVersion: opts.expectVersion || '',
  });
  const { releaseManifest } = assembled;
  const warnings = [];
  let immutability;
  try {
    immutability = await client.request('GET', `/repos/${slug}/immutable-releases`);
  } catch (e) {
    // The release token may lack Administration read permission.
    if (e.status !== 403 && e.status !== 404) throw e;
  }
  if (immutability?.enabled === false) {
    fail('repository immutable_releases is disabled. Enable release immutability in GitHub Settings before publishing. See muxlio-docs/release-candidate.md');
  }
  if (immutability?.enabled !== true) {
    warnings.push('could not verify repository release immutability. Check Settings > Releases with a repository administrator');
  }

  const state = await fetchGhState(client, releaseManifest.tag);
  const plan = computePlan(releaseManifest, assembled.outputDir, state);
  plan.warnings.push(...warnings);
  if (!plan.ok) {
    throw new PublishError(`Publication plan conflict; failing closed without changes:\n${plan.errors.map((e) => `  - ${e}`).join('\n')}`, 1, plan);
  }
  if (plan.action === 'already-published') {
    return { ...plan, published: true, idempotent: true, url: plan.releaseUrl };
  }

  // All candidate and acceptance gates have passed before this separately
  // permissioned command is invoked. Create an annotated tag through the Git
  // database API before creating the release: GitHub's release API may create
  // a lightweight tag implicitly when tag_name is absent, which would violate
  // the annotated-tag identity contract. A failed later upload remains
  // resumable against this exact immutable tag and byte identity.
  const tagResult = await ensureAnnotatedTag(client, slug, releaseManifest.tag, releaseManifest.commitSha);

  let release = state.release;
  if (!release) {
    release = await client.request('POST', `/repos/${slug}/releases`, {
      tag_name: releaseManifest.tag,
      target_commitish: releaseManifest.commitSha,
      name: `Muxlio ${releaseManifest.tag}`,
      body: releaseBody(assembled.releaseNotes, releaseManifest),
      draft: true,
      prerelease: Boolean(releaseManifest.prerelease),
    });
  }
  const uploadBase = String(release.upload_url || '').replace(/\{\?name,label\}$/, '');
  if (!uploadBase) fail('GitHub release response did not include an upload_url; refusing to guess upload endpoints');

  const byName = new Map(expectedUploads(releaseManifest, assembled.outputDir).map((e) => [e.name, e]));
  for (const name of plan.uploads) {
    const rec = byName.get(name);
    const bytes = fs.readFileSync(path.join(assembled.outputDir, name));
    const sep = uploadBase.includes('?') ? '&' : '?';
    await client.request('POST', `${uploadBase}${sep}name=${encodeURIComponent(name)}`, bytes);
    if (sha256Buffer(bytes) !== rec.sha256) fail(`internal error: uploaded bytes for ${name} changed during publication`);
  }

  // Verify completeness and checksum identity on the draft before it is
  // published. The annotated tag already exists at the exact candidate SHA.
  const afterUploads = await client.request('GET', `/repos/${slug}/releases/${release.id}`).catch(async () => {
    const list = await client.listReleases();
    return list.find((r) => r.id === release.id) || null;
  });
  const verifyPlan = computePlan(releaseManifest, assembled.outputDir, { release: afterUploads || release, tag: state.tag });
  if (!verifyPlan.ok || verifyPlan.uploads.length) {
    throw new PublishError(`Draft release ${afterUploads ? afterUploads.id : release.id} is incomplete or mismatched after upload; it stays a resumable draft and was not published:\n${[...verifyPlan.errors, ...verifyPlan.uploads.map((n) => `missing asset: ${n}`)].map((e) => `  - ${e}`).join('\n')}`, 1, verifyPlan);
  }

  const published = await client.request('PATCH', `/repos/${slug}/releases/${release.id}`, {
    draft: false,
    prerelease: Boolean(releaseManifest.prerelease),
    // Never advance stable/latest to a prerelease; stable releases are
    // explicitly latest, prereleases explicitly are not.
    make_latest: releaseManifest.prerelease ? 'false' : 'latest',
  });

  const finalState = await fetchGhState(client, releaseManifest.tag);
  const finalPlan = computePlan(releaseManifest, assembled.outputDir, finalState);
  if (!finalPlan.ok || finalPlan.action !== 'already-published' || finalPlan.uploads.length) {
    throw new PublishError(`Post-publish verification failed for ${releaseManifest.tag}; investigate immediately (published releases are immutable and are never edited in place):\n${finalPlan.errors.map((e) => `  - ${e}`).join('\n')}`, 1, finalPlan);
  }
  return {
    ...finalPlan, published: true, idempotent: false,
    action: plan.action === 'resume-draft' ? 'resumed-and-published' : 'published',
    url: published.html_url || finalPlan.releaseUrl,
    tagObjectSha: tagResult.sha, tagCreated: tagResult.created,
    warnings,
  };
}

// ── CLI ─────────────────────────────────────────────────────────────────────

function usage() {
  return [
    'Usage:',
    '  node scripts/release-publish.mjs assemble --repo DIR --manifest candidate.json --artifacts-dir DIR --output-dir DIR [--expect-commit SHA] [--expect-version VER] [--expect-dry-run true|false]',
    '  node scripts/release-publish.mjs plan --manifest release-manifest.json --assets-dir DIR --github-state state.json',
    '  node scripts/release-publish.mjs publish --repo DIR --manifest candidate.json --artifacts-dir DIR --output-dir DIR --repo-slug owner/repo [--api-base URL] [--expect-commit SHA] [--expect-version VER]',
  ].join('\n');
}

async function main(argv) {
  const [command, ...rest] = argv;
  if (!command || command === '-h' || command === '--help') { console.error(usage()); return command ? 0 : 2; }
  const opts = parseArgs(rest);
  const camel = (o) => ({
    repo: o.repo || '', manifest: o.manifest || '', manifestPath: o.manifest || '', artifactsDir: o['artifacts-dir'] || '',
    outputDir: o['output-dir'] || '', assetsDir: o['assets-dir'] || '',
    expectCommit: o['expect-commit'] || '', expectVersion: o['expect-version'] || '',
    repoSlug: o['repo-slug'] || '', apiBase: o['api-base'] || '',
  });
  if (command === 'assemble') {
    const a = camel(opts);
    requireOpt(opts, 'repo', 'checkout at the candidate commit');
    requireOpt(opts, 'manifest', 'candidate manifest path');
    requireOpt(opts, 'artifacts-dir', 'validated bundle directory');
    requireOpt(opts, 'output-dir', 'assembled release assets directory');
    const expectDryRun = opts['expect-dry-run'] ?? 'false';
    if (expectDryRun !== 'true' && expectDryRun !== 'false') fail('--expect-dry-run must be true or false', 2);
    const result = assembleRelease({ ...a, expectDryRun: expectDryRun === 'true' });
    console.log(JSON.stringify({
      ok: true, version: result.releaseManifest.version, tag: result.releaseManifest.tag,
      commitSha: result.releaseManifest.commitSha, prerelease: result.releaseManifest.prerelease,
      assets: result.releaseManifest.assets.map((x) => x.name),
    }, null, 2));
    return 0;
  }
  if (command === 'plan') {
    requireOpt(opts, 'manifest', 'aggregate release-manifest.json');
    requireOpt(opts, 'assets-dir', 'assembled assets directory');
    requireOpt(opts, 'github-state', 'recorded GitHub state JSON fixture');
    const manifest = readJson(opts.manifest, 'Release manifest');
    const state = readJson(opts['github-state'], 'GitHub state fixture');
    const plan = computePlan(manifest, opts['assets-dir'], state);
    console.log(JSON.stringify(plan, null, 2));
    return plan.ok ? 0 : 1;
  }
  if (command === 'publish') {
    const a = camel(opts);
    requireOpt(opts, 'repo', 'checkout at the candidate commit');
    requireOpt(opts, 'manifest', 'candidate manifest path');
    requireOpt(opts, 'artifacts-dir', 'validated bundle directory');
    requireOpt(opts, 'output-dir', 'assembled release assets directory');
    const result = await publishRelease(a);
    console.log(JSON.stringify({
      ok: true, action: result.action, idempotent: Boolean(result.idempotent),
      version: result.version, tag: result.tag, commitSha: result.commitSha,
      prerelease: result.prerelease, url: result.url || null,
      uploaded: result.action === 'already-published' ? [] : undefined,
      warnings: result.warnings || [],
    }, null, 2));
    return 0;
  }
  console.error(`Unknown subcommand: ${command}\n${usage()}`);
  return 2;
}

const isMain = process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  main(process.argv.slice(2))
    .then((code) => { process.exitCode = code; })
    .catch((e) => {
      if (e instanceof PublishError) {
        console.error(e.message);
        if (e.plan) console.error(JSON.stringify(e.plan, null, 2));
        process.exitCode = e.code === 404 ? 1 : e.code;
      } else {
        console.error(e && e.stack ? e.stack : String(e));
        process.exitCode = 1;
      }
    });
}
