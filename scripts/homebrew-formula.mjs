#!/usr/bin/env node
// Update Formula/muxlio.rb from an already-published stable release.
//
// The aggregate release manifest, checksums.txt, and the GitHub release
// asset digests must all describe the same four prebuilt archives. The
// formula records those immutable URLs and SHA-256 values. Prereleases,
// drafts, and any checksum disagreement are rejected. A request for an
// older version than the formula already pins is skipped so a delayed
// retry cannot downgrade it. This script does not create tags, releases,
// or git commits.

import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { isPrerelease, validateProductVersion } from './release-publish.mjs';

const VERSION_BEGIN = '# BEGIN MUXLIO STABLE VERSION';
const VERSION_END = '# END MUXLIO STABLE VERSION';
const URL_BEGIN = '# BEGIN MUXLIO STABLE RELEASE';
const URL_END = '# END MUXLIO STABLE RELEASE';
const PLATFORMS = [
  ['darwin', 'arm64', 'on_macos', 'on_arm'],
  ['darwin', 'amd64', 'on_macos', 'on_intel'],
  ['linux', 'arm64', 'on_linux', 'on_arm'],
  ['linux', 'amd64', 'on_linux', 'on_intel'],
];
const SHA256_RE = /^[0-9a-f]{64}$/;
const SHA40_RE = /^[0-9a-f]{40}$/;

function fail(message) {
  const error = new Error(message);
  error.code = 1;
  throw error;
}

function sha256File(file) {
  return createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}

function archiveName(version, os, arch) {
  return `muxlio_${version}_${os}_${arch}.tar.gz`;
}

function releaseAssetUrl(version, name) {
  return `https://github.com/Muxlio/muxlio/releases/download/v${version}/${name}`;
}

function parseArgs(argv) {
  const out = { command: 'update' };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === 'check') {
      out.command = 'check';
      continue;
    }
    if (!arg.startsWith('--')) fail(`Unexpected argument: ${arg}`);
    const key = arg.slice(2);
    const value = argv[++i];
    if (value === undefined || value.startsWith('--')) fail(`Missing value for --${key}`);
    out[key] = value;
  }
  return out;
}

function readText(file, label) {
  if (!file || !fs.existsSync(file)) fail(`${label} not found: ${file || '(missing path)'}`);
  return fs.readFileSync(file, 'utf8');
}

function readJson(file, label) {
  const text = readText(file, label);
  try {
    return JSON.parse(text);
  } catch (error) {
    fail(`${label} is not JSON: ${error.message}`);
  }
}

function region(source, begin, end, label) {
  const start = source.indexOf(begin);
  const stop = source.indexOf(end);
  if (start < 0 || stop < 0 || stop < start) fail(`Formula is missing the ${label} markers`);
  if (source.indexOf(begin, start + begin.length) !== -1 || source.indexOf(end, stop + end.length) !== -1) {
    fail(`Formula has duplicate ${label} markers`);
  }
  const lineStart = source.lastIndexOf('\n', start) + 1;
  if (source.slice(lineStart, start) !== '  ') fail(`${label} markers must be indented in the formula class body`);
  const endLine = source.indexOf('\n', stop);
  return {
    before: source.slice(0, lineStart),
    body: source.slice(start + begin.length, stop).replace(/^\n/, '').replace(/\n$/, ''),
    after: endLine === -1 ? '\n' : source.slice(endLine),
  };
}

function replaceRegion(source, begin, end, label, rendered) {
  const parts = region(source, begin, end, label);
  const after = parts.after.startsWith('\n') ? parts.after : `\n${parts.after}`;
  return { source: `${parts.before}${rendered}${after}`, body: parts.body };
}

function versionInBlock(body) {
  const matches = [...body.matchAll(/^  version "([^"]*)"$/gm)];
  if (matches.length > 1) fail('Formula stable block has more than one version');
  return matches.length === 0 ? null : matches[0][1];
}

function compareStable(left, right) {
  const parse = (version) => version.split('+')[0].split('.').map((part) => Number(part));
  const a = parse(left);
  const b = parse(right);
  for (let i = 0; i < 3; i++) {
    if (a[i] !== b[i]) return a[i] < b[i] ? -1 : 1;
  }
  return 0;
}

function parseChecksums(text) {
  const map = new Map();
  for (const line of text.split('\n')) {
    if (!line.trim()) continue;
    const match = /^([0-9a-f]{64})  (\S+)$/.exec(line);
    if (!match) fail(`Invalid checksums.txt line: ${line}`);
    if (map.has(match[2])) fail(`Duplicate checksums.txt entry for ${match[2]}`);
    map.set(match[2], match[1]);
  }
  return map;
}

function assetDigest(asset) {
  const digest = asset && typeof asset.digest === 'string' ? asset.digest : '';
  if (!digest.startsWith('sha256:')) return null;
  const hex = digest.slice('sha256:'.length);
  return SHA256_RE.test(hex) ? hex : null;
}

function requireAsset(assets, name) {
  const found = assets.filter((asset) => asset && asset.name === name);
  if (found.length !== 1) fail(`GitHub release must contain exactly one ${name} asset, found ${found.length}`);
  return found[0];
}

function manifestAsset(manifest, name) {
  const found = (manifest.assets || []).filter((asset) => asset && asset.name === name);
  if (found.length !== 1) fail(`Release manifest must list exactly one ${name} asset, found ${found.length}`);
  return found[0];
}

function positiveSize(value, label) {
  if (!Number.isInteger(value) || value <= 0) fail(`${label} size must be a positive integer`);
  return value;
}

export function validateReleaseSet({ version, manifest, checksumsText, release, manifestSha256, checksumsSha256, versionFileText }) {
  const errors = [];
  const push = (message) => errors.push(message);
  if (!validateProductVersion(version)) push(`Invalid release version: ${version}`);
  if (isPrerelease(version)) push(`Refusing prerelease version ${version}`);
  if (!manifest || typeof manifest !== 'object') push('Release manifest is missing');
  if (!release || typeof release !== 'object') push('GitHub release payload is missing');
  if (errors.length) fail(errors.join('\n'));

  if (manifest.kind !== 'muxlio-release') push(`Release manifest kind is '${manifest.kind}', expected muxlio-release`);
  if (manifest.version !== version) push(`Release manifest version '${manifest.version}' does not match ${version}`);
  if (manifest.tag !== `v${version}`) push(`Release manifest tag '${manifest.tag}' does not match v${version}`);
  if (manifest.prerelease !== false) push(`Release manifest prerelease=${manifest.prerelease}; only a stable release can update the formula`);
  if (isPrerelease(String(manifest.version || ''))) push('Release manifest version is a prerelease');
  if (!SHA40_RE.test(manifest.commitSha || '')) push(`Release manifest commitSha is not a full SHA: '${manifest.commitSha || ''}'`);
  if (!Array.isArray(manifest.platforms) || manifest.platforms.length !== PLATFORMS.length) {
    push('Release manifest does not list the four release platforms');
  } else {
    const expected = PLATFORMS.map(([os, arch]) => `${os}/${arch}`);
    const actual = [...manifest.platforms];
    if (actual.slice().sort().join(',') !== expected.slice().sort().join(',')) {
      push(`Release manifest platforms are ${JSON.stringify(actual)}, expected ${JSON.stringify(expected)}`);
    }
  }
  if (release.tag_name !== `v${version}`) push(`GitHub release tag '${release.tag_name}' does not match v${version}`);
  if (release.draft !== false) push('GitHub release is a draft; refusing to publish a formula for it');
  if (release.prerelease !== false) push('GitHub release is a prerelease; refusing to update the stable formula');
  if (typeof release.target_commitish === 'string' && SHA40_RE.test(release.target_commitish) && release.target_commitish !== manifest.commitSha) {
    push(`GitHub release target ${release.target_commitish} does not match manifest commit ${manifest.commitSha}`);
  }
  const versionText = String(versionFileText ?? '').replace(/[\r\n]+$/, '');
  if (versionText !== version) push(`VERSION file '${versionText}' does not match ${version}`);
  if (errors.length) fail(errors.map((item) => `  - ${item}`).join('\n'));

  let checksums;
  try {
    checksums = parseChecksums(checksumsText);
  } catch (error) {
    fail(error.message);
  }
  const releaseAssets = Array.isArray(release.assets) ? release.assets : [];
  const manifestFile = requireAsset(releaseAssets, 'release-manifest.json');
  const checksumFile = requireAsset(releaseAssets, 'checksums.txt');
  const manifestDigest = assetDigest(manifestFile);
  const checksumDigest = assetDigest(checksumFile);
  if (!manifestDigest) push('GitHub release-manifest.json asset has no verifiable SHA-256 digest');
  else if (manifestDigest !== manifestSha256) push('release-manifest.json bytes do not match the GitHub asset digest');
  if (!checksumDigest) push('GitHub checksums.txt asset has no verifiable SHA-256 digest');
  else if (checksumDigest !== checksumsSha256) push('checksums.txt bytes do not match the GitHub asset digest');

  const archives = Array.isArray(manifest.archives) ? manifest.archives : [];
  if (archives.length !== PLATFORMS.length) push(`Release manifest has ${archives.length} archives, expected ${PLATFORMS.length}`);
  const byName = new Map();
  for (const archive of archives) {
    if (!archive || typeof archive.name !== 'string') {
      push('Release manifest archive is missing a name');
      continue;
    }
    if (byName.has(archive.name)) push(`Duplicate release manifest archive ${archive.name}`);
    byName.set(archive.name, archive);
  }

  const selected = [];
  for (const [os, arch] of PLATFORMS) {
    const name = archiveName(version, os, arch);
    const archive = byName.get(name);
    if (!archive) {
      push(`Release manifest is missing ${name}`);
      continue;
    }
    if (archive.platform !== `${os}/${arch}`) push(`${name} is listed as ${archive.platform}, expected ${os}/${arch}`);
    if (!SHA256_RE.test(archive.sha256 || '')) push(`${name} checksum is not a lowercase SHA-256`);
    const checksum = checksums.get(name);
    if (!checksum) push(`checksums.txt is missing ${name}`);
    else if (checksum !== archive.sha256) push(`${name} checksums.txt value does not match the release manifest`);
    const listed = manifestAsset(manifest, name);
    if (!SHA256_RE.test(listed.sha256 || '') || listed.sha256 !== archive.sha256) {
      push(`${name} asset inventory checksum does not match the archive record`);
    }
    const archiveSize = positiveSize(archive.size, name);
    const listedSize = positiveSize(listed.size, `${name} inventory`);
    if (archiveSize !== listedSize) push(`${name} archive size does not match the asset inventory`);
    const remote = requireAsset(releaseAssets, name);
    const remoteDigest = assetDigest(remote);
    if (!remoteDigest) push(`GitHub asset ${name} has no verifiable SHA-256 digest`);
    else if (remoteDigest !== archive.sha256) push(`GitHub asset ${name} digest does not match the release manifest`);
    if (!Number.isInteger(remote.size) || remote.size !== archiveSize) {
      push(`GitHub asset ${name} size does not match the release manifest`);
    }
    selected.push({ os, arch, name, sha256: archive.sha256 });
  }
  for (const name of byName.keys()) {
    if (!selected.some((item) => item.name === name)) push(`Unexpected archive in the release manifest: ${name}`);
  }
  if (errors.length) fail(`Refusing to update the formula:\n${errors.map((item) => `  - ${item}`).join('\n')}`);
  return { version, commitSha: manifest.commitSha, archives: selected };
}

function renderVersion(version) {
  return [`  ${VERSION_BEGIN}`, `  version "${version}"`, `  ${VERSION_END}`].join('\n');
}

function renderUrls({ version, commitSha, archives }) {
  const byKey = new Map(archives.map((archive) => [`${archive.os}/${archive.arch}`, archive]));
  const groups = [
    ['on_macos', ['arm64', 'amd64'], 'darwin'],
    ['on_linux', ['arm64', 'amd64'], 'linux'],
  ];
  const lines = [
    `  ${URL_BEGIN}`,
    `  # Tested prebuilt archives from the immutable v${version} release (${commitSha}).`,
    '  # URLs and SHA-256 values are the published release assets, not a source checkout.',
  ];
  for (const [outer, archs, os] of groups) {
    lines.push(`  ${outer} do`);
    for (const arch of archs) {
      const inner = arch === 'arm64' ? 'on_arm' : 'on_intel';
      const archive = byKey.get(`${os}/${arch}`);
      lines.push(`    ${inner} do`);
      lines.push(`      url "${releaseAssetUrl(version, archive.name)}"`);
      lines.push(`      sha256 "${archive.sha256}"`);
      lines.push('    end');
    }
    lines.push('  end');
  }
  lines.push(`  ${URL_END}`);
  return lines.join('\n');
}

function identityLines(body) {
  return body
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line.startsWith('url ') || line.startsWith('sha256 ') || line.startsWith('version '))
    .sort();
}

function stableIdentity(source) {
  const versionBody = region(source, VERSION_BEGIN, VERSION_END, 'stable version').body;
  const urlBody = region(source, URL_BEGIN, URL_END, 'stable release').body;
  return identityLines(`${versionBody}\n${urlBody}`).join('\n');
}

export function planFormulaUpdate(source, releaseSet) {
  const current = versionInBlock(region(source, VERSION_BEGIN, VERSION_END, 'stable version').body);
  if (current !== null && !validateProductVersion(current)) {
    fail(`Formula stable version '${current}' is not a valid product version`);
  }
  if (current !== null && isPrerelease(current)) fail(`Formula stable version '${current}' is a prerelease`);
  if (current !== null && compareStable(releaseSet.version, current) < 0) {
    return {
      status: 'skipped',
      message: `Refusing to downgrade Homebrew formula from ${current} to ${releaseSet.version}`,
      next: source,
    };
  }
  const versioned = replaceRegion(source, VERSION_BEGIN, VERSION_END, 'stable version', renderVersion(releaseSet.version)).source;
  const next = replaceRegion(versioned, URL_BEGIN, URL_END, 'stable release', renderUrls(releaseSet)).source;
  if (current !== null && compareStable(releaseSet.version, current) === 0 && stableIdentity(source) !== stableIdentity(next)) {
    fail(`Published checksums for ${current} do not match the formula; refusing to rewrite an immutable release`);
  }
  if (next === source) {
    return {
      status: 'unchanged',
      message: `Formula already matches published release v${releaseSet.version}`,
      next,
    };
  }
  return {
    status: 'updated',
    message: `Updated Homebrew formula to ${releaseSet.version} from published release v${releaseSet.version}`,
    next,
  };
}

export function updateFormula(options) {
  const manifestText = readText(options.manifest, 'Release manifest');
  const checksumsText = readText(options.checksums, 'checksums.txt');
  const release = readJson(options.release, 'GitHub release');
  let manifest;
  try {
    manifest = JSON.parse(manifestText);
  } catch (error) {
    fail(`Release manifest is not JSON: ${error.message}`);
  }
  const versionFileText = readText(options.versionFile, 'VERSION');
  const releaseSet = validateReleaseSet({
    version: options.version,
    manifest,
    checksumsText,
    release,
    manifestSha256: sha256File(options.manifest),
    checksumsSha256: sha256File(options.checksums),
    versionFileText,
  });
  const source = readText(options.formula, 'Formula');
  const plan = planFormulaUpdate(source, releaseSet);
  if (plan.status === 'updated' && plan.next !== source) {
    const temporary = `${options.formula}.tmp`;
    fs.writeFileSync(temporary, plan.next);
    fs.renameSync(temporary, options.formula);
  }
  return plan;
}

export function checkFormulaDowngrade(baseSource, proposedSource) {
  const base = versionInBlock(region(baseSource, VERSION_BEGIN, VERSION_END, 'stable version').body);
  const proposed = versionInBlock(region(proposedSource, VERSION_BEGIN, VERSION_END, 'stable version').body);
  if (base && !validateProductVersion(base)) fail(`Base formula version '${base}' is invalid`);
  if (proposed && !validateProductVersion(proposed)) fail(`Proposed formula version '${proposed}' is invalid`);
  if (base && !proposed) fail(`Proposed formula removes stable version ${base}`);
  if (base && proposed && compareStable(proposed, base) < 0) {
    fail(`Proposed Homebrew formula ${proposed} would downgrade ${base}`);
  }
  return { status: 'ok', base, proposed };
}

function usage() {
  return `Usage:
  scripts/homebrew-formula.mjs --formula FILE --version VERSION --manifest FILE --checksums FILE --release FILE --version-file FILE
  scripts/homebrew-formula.mjs check --base FILE --proposed FILE`;
}

function main(argv) {
  const args = parseArgs(argv);
  if (args.command === 'check') {
    if (!args.base || !args.proposed) fail(usage());
    const result = checkFormulaDowngrade(readText(args.base, 'Base formula'), readText(args.proposed, 'Proposed formula'));
    console.log(`status=${result.status}`);
    console.log('Formula version is not a downgrade.');
    return 0;
  }
  for (const key of ['formula', 'version', 'manifest', 'checksums', 'release', 'version-file']) {
    if (!args[key]) fail(usage());
  }
  const plan = updateFormula({
    formula: args.formula,
    version: args.version,
    manifest: args.manifest,
    checksums: args.checksums,
    release: args.release,
    versionFile: args['version-file'],
  });
  console.log(`status=${plan.status}`);
  console.log(plan.message);
  return 0;
}

const isMain = process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  try {
    process.exitCode = main(process.argv.slice(2));
  } catch (error) {
    console.error(error && error.message ? error.message : String(error));
    process.exitCode = 1;
  }
}
