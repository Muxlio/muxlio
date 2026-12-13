/**
 * Packaging tests for scripts/package-release.sh and scripts/verify-package.sh.
 *
 * These tests cover:
 *   - package-release.sh argument validation
 *   - verify-package.sh on a valid archive
 *   - verify-package.sh rejection of malformed manifests
 *   - verify-package.sh rejection of corrupted file checksums
 *   - verify-package.sh rejection of missing required files
 *   - verify-package.sh rejection of extra files not in manifest
 *   - verify-package.sh rejection of unsafe archive paths (absolute symlinks)
 *   - verify-package.sh rejection of unsafe symlink targets
 *   - Manifest schema: missing required fields
 *   - Archive layout: versioned root directory
 *   - Relocatability: extracted path contains spaces
 *
 * Set MUXLIO_PACKAGE_ARCHIVE and MUXLIO_PACKAGE_MANIFEST environment variables
 * to test against an actual built archive. When these are unset, tests that
 * require a real archive are skipped, but structural/validation tests run
 * using synthetic fixtures.
 */
import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtemp, mkdir, writeFile, readFile, rm, copyFile, stat } from 'node:fs/promises';
import { createWriteStream, createReadStream } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve, dirname, basename } from 'node:path';
import { createHash } from 'node:crypto';
import { pipeline } from 'node:stream/promises';
import { createGzip } from 'node:zlib';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(__dirname, '..', '..');

// Paths to verify-package.sh (always present) and package-release.sh
const verifyScript = join(repoRoot, 'scripts', 'verify-package.sh');
const packageScript = join(repoRoot, 'scripts', 'package-release.sh');

// Optional: set these to run real-archive tests
const realArchive = process.env.MUXLIO_PACKAGE_ARCHIVE;
const realManifest = process.env.MUXLIO_PACKAGE_MANIFEST;
const haveRealArchive = !!(realArchive && realManifest);

function run(cmd, args, opts = {}) {
  return spawnSync(cmd, args, { encoding: 'utf8', ...opts });
}

function sha256(data) {
  return createHash('sha256').update(data).digest('hex');
}

/**
 * Build a minimal but structurally valid synthetic archive and manifest for
 * testing verify-package.sh without needing a real product build.
 */
async function buildSyntheticPackage(dir, { overrideManifest, extraFiles, missingFiles, corruptFile, unsafeSymlink, traversalSymlink } = {}) {
  const version = '0.0.1-test';
  const os = process.platform === 'darwin' ? 'darwin' : 'linux';
  const arch = process.arch === 'arm64' ? 'arm64' : 'amd64';
  const archiveName = `muxlio_${version}_${os}_${arch}.tar.gz`;
  const manifestName = `muxlio_${version}_${os}_${arch}.manifest.json`;
  const archiveRoot = `muxlio_${version}_${os}_${arch}`;

  // Build a minimal file tree in a staging directory
  const stageDir = join(dir, 'stage', archiveRoot);
  const dirs = [
    'bin',
    'libexec/muxlio/adapters',
    'share/muxlio/compiler/node_modules/@muxlio/sdk/dist',
    'share/muxlio/compiler/node_modules/tsx/dist',
    'share/muxlio/compiler/node_modules/esbuild',
    `share/muxlio/compiler/node_modules/@esbuild/${os}-${arch}/bin`,
    'share/muxlio/ui/dist',
    'share/muxlio/skills',
    'share/muxlio/templates',
    'skills',
  ];
  for (const d of dirs) await mkdir(join(stageDir, d), { recursive: true });

  // Minimal executable stubs
  const cliContent = Buffer.from(`#!/bin/sh\necho "muxlio ${version} (Plan IR v1.0)"\n`);
  const mcpContent = Buffer.from(`#!/bin/sh\necho "${version}"\n`);
  const adapterContent = Buffer.from(`#!/bin/sh\necho "${version}"\n`);

  const files = {
    'bin/muxlio': { content: cliContent, mode: 0o755 },
    'bin/muxlio-mcp': { content: mcpContent, mode: 0o755 },
    'libexec/muxlio/adapters/agent-a2a': { content: adapterContent, mode: 0o755 },
    'libexec/muxlio/adapters/agent-a2a.json': { content: Buffer.from('{"manifestVersion":"1","contractVersion":"1","executor":"agent/a2a","probeVersion":"1"}'), mode: 0o644 },
    'libexec/muxlio/adapters/command': { content: adapterContent, mode: 0o755 },
    'libexec/muxlio/adapters/command.json': { content: Buffer.from('{"manifestVersion":"1","contractVersion":"1","executor":"command","probeVersion":"1"}'), mode: 0o644 },
    'share/muxlio/compiler/register.mjs': { content: Buffer.from('// stub register'), mode: 0o644 },
    'share/muxlio/compiler/node_modules/@muxlio/sdk/dist/index.js': { content: Buffer.from('// sdk stub'), mode: 0o644 },
    'share/muxlio/compiler/node_modules/tsx/dist/loader.mjs': { content: Buffer.from('// tsx stub'), mode: 0o644 },
    'share/muxlio/compiler/node_modules/esbuild/package.json': { content: Buffer.from('{"version":"0.28.2"}'), mode: 0o644 },
    [`share/muxlio/compiler/node_modules/@esbuild/${os}-${arch}/bin/esbuild`]: { content: Buffer.from('#!/bin/sh\n'), mode: 0o755 },
    'share/muxlio/ui/index.html': { content: Buffer.from('<html>Durable agent workflows</html>'), mode: 0o644 },
    'share/muxlio/ui/logo.png': { content: Buffer.from('PNG'), mode: 0o644 },
    'share/muxlio/ui/favicon.ico': { content: Buffer.from('ICO'), mode: 0o644 },
    'share/muxlio/ui/dist/server.mjs': { content: Buffer.from('// server'), mode: 0o644 },
    'share/muxlio/ui/dist/app.js': { content: Buffer.from('// app'), mode: 0o644 },
    'share/muxlio/ui/dist/app.css': { content: Buffer.from('/* css */'), mode: 0o644 },
    'share/muxlio/skills/SKILL.md': { content: Buffer.from('---\nname: muxlio\n---\nstart_run'), mode: 0o644 },
    'skills/SKILL.md': { content: Buffer.from('---\nname: muxlio\n---\nstart_run'), mode: 0o644 },
    'share/muxlio/templates/echo.json': { content: Buffer.from('{}'), mode: 0o644 },
    'share/muxlio/templates/task.json': { content: Buffer.from('{}'), mode: 0o644 },
    'share/muxlio/LICENSE': { content: Buffer.from('Apache-2.0'), mode: 0o644 },
  };

  // Write all files
  for (const [relPath, { content, mode }] of Object.entries(files)) {
    const fullPath = join(stageDir, relPath);
    await mkdir(dirname(fullPath), { recursive: true });
    await writeFile(fullPath, content, { mode });
  }

  // Apply mutations for negative tests
  if (extraFiles) {
    for (const [relPath, content] of Object.entries(extraFiles)) {
      const fullPath = join(stageDir, relPath);
      await mkdir(dirname(fullPath), { recursive: true });
      await writeFile(fullPath, content);
    }
  }

  if (missingFiles) {
    for (const relPath of missingFiles) {
      const { unlink } = await import('node:fs/promises');
      await unlink(join(stageDir, relPath)).catch(() => {});
    }
  }

  if (corruptFile) {
    await writeFile(join(stageDir, corruptFile), Buffer.from('CORRUPTED_CONTENT_XYZ'));
  }

  if (unsafeSymlink) {
    // Create a symlink with an absolute target (unsafe)
    const { symlink } = await import('node:fs/promises');
    await symlink('/etc/passwd', join(stageDir, unsafeSymlink.path));
  }

  if (traversalSymlink) {
    const { symlink } = await import('node:fs/promises');
    await symlink('../../etc/secret', join(stageDir, traversalSymlink.path));
  }

  // Build manifest from actual written files (unless overriding)
  const fileEntries = [];
  async function walk(d, base) {
    const { readdir, lstat, readlink } = await import('node:fs/promises');
    const entries = await readdir(d, { withFileTypes: true });
    for (const entry of entries.sort((a, b) => a.name.localeCompare(b.name))) {
      const fullPath = join(d, entry.name);
      const relPath = fullPath.slice(base.length + 1);
      if (entry.isDirectory()) {
        await walk(fullPath, base);
      } else if (entry.isSymbolicLink()) {
        const target = await readlink(fullPath);
        fileEntries.push({ path: relPath, type: 'symlink', target });
      } else {
        const content = await readFile(fullPath);
        const mode = '0' + ((await lstat(fullPath)).mode & 0o777).toString(8);
        fileEntries.push({ path: relPath, type: 'file', size: content.length, mode, sha256: sha256(content) });
      }
    }
  }
  await walk(stageDir, stageDir);

  const manifest = overrideManifest ?? {
    schemaVersion: '1',
    productVersion: version,
    commitSha: 'a'.repeat(40),
    os,
    arch,
    runtimeRequirements: { node: '>=20', note: 'Go and npm not required' },
    components: {
      cli: fileEntries.filter(f => f.path.startsWith('bin/')).map(f => ({ path: f.path, sha256: f.sha256 })),
      mcp: fileEntries.filter(f => f.path === 'bin/muxlio-mcp').map(f => ({ path: f.path, sha256: f.sha256 })),
      adapters: fileEntries.filter(f => f.path.startsWith('libexec/')).map(f => f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      compiler: fileEntries.filter(f => f.path.startsWith('share/muxlio/compiler/')).map(f => f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      ui: fileEntries.filter(f => f.path.startsWith('share/muxlio/ui/')).map(f => f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      skills: fileEntries.filter(f => f.path.startsWith('share/muxlio/skills/') || f.path.startsWith('skills/')).map(f => f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      templates: fileEntries.filter(f => f.path.startsWith('share/muxlio/templates/')).map(f => ({ path: f.path, sha256: f.sha256 })),
      license: fileEntries.filter(f => f.path === 'share/muxlio/LICENSE').map(f => ({ path: f.path, sha256: f.sha256 })),
      other: [],
    },
    files: fileEntries,
  };

  // Write manifest
  const manifestPath = join(dir, manifestName);
  await writeFile(manifestPath, JSON.stringify(manifest, null, 2) + '\n');

  // Create archive
  const archivePath = join(dir, archiveName);
  const result = spawnSync('tar', ['czf', archivePath, archiveRoot], {
    cwd: join(dir, 'stage'),
    encoding: 'utf8',
  });
  if (result.status !== 0) {
    throw new Error('tar failed: ' + result.stderr);
  }

  // Write checksum
  const archiveBytes = await readFile(archivePath);
  const archiveSha = sha256(archiveBytes);
  await writeFile(archivePath + '.sha256', `${archiveSha}  ${archiveName}\n`);

  return { archivePath, manifestPath, archiveName, manifestName, archiveRoot, version, os, arch };
}

function runVerify(archivePath, manifestPath) {
  return spawnSync('bash', [verifyScript, archivePath, manifestPath], {
    encoding: 'utf8',
    env: { ...process.env },
  });
}

// ── Argument validation tests ─────────────────────────────────────────────────

test('package-release.sh: rejects missing arguments', () => {
  const result = run('bash', [packageScript], { env: process.env });
  assert.notEqual(result.status, 0, 'should fail with no arguments');
  assert.match(result.stderr + result.stdout, /Usage/i);
});

test('package-release.sh: rejects relative checkout path', () => {
  const result = run('bash', [packageScript, 'relative/path', '/tmp/out', 'a'.repeat(40), 'darwin', 'arm64'], { env: process.env });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /absolute/i);
});

test('package-release.sh: rejects relative output_dir path', () => {
  const result = run('bash', [packageScript, '/tmp/checkout', 'relative/out', 'a'.repeat(40), 'darwin', 'arm64'], { env: process.env });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /absolute/i);
});

test('package-release.sh: rejects invalid commit SHA', () => {
  const result = run('bash', [packageScript, '/tmp/checkout', '/tmp/out', 'not-a-sha', 'darwin', 'arm64'], { env: process.env });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /sha|commit/i);
});

test('package-release.sh: rejects unsupported os/arch', () => {
  const result = run('bash', [packageScript, '/tmp/checkout', '/tmp/out', 'a'.repeat(40), 'windows', 'arm64'], { env: process.env });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsupported|OS\/arch/i);
});

test('package-release.sh: rejects checkout missing VERSION file', async () => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  try {
    const result = run('bash', [packageScript, tmpDir, '/tmp/out', 'a'.repeat(40), 'darwin', 'arm64'], { env: process.env });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr + result.stdout, /VERSION|checkout/i);
  } finally {
    await rm(tmpDir, { recursive: true, force: true });
  }
});

// ── verify-package.sh argument tests ─────────────────────────────────────────

test('verify-package.sh: rejects missing arguments', () => {
  const result = run('bash', [verifyScript], { env: process.env });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /Usage/i);
});

// ── Synthetic archive tests ───────────────────────────────────────────────────

test('verify-package.sh: accepts a valid synthetic archive', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const result = runVerify(archivePath, manifestPath);
  assert.equal(result.status, 0, `verify failed:\nstdout: ${result.stdout}\nstderr: ${result.stderr}`);
  assert.match(result.stdout + result.stderr, /verification passed/i);
});

test('verify-package.sh: archive extracts into path with spaces', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio pkg test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  // The verify script itself uses a path with spaces; here we also put the
  // source archive in a directory with spaces.
  const result = runVerify(archivePath, manifestPath);
  assert.equal(result.status, 0, `verify in spaced path failed:\nstdout: ${result.stdout}\nstderr: ${result.stderr}`);
});

test('verify-package.sh: rejects malformed manifest (not JSON)', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  // Overwrite manifest with garbage
  await writeFile(manifestPath, 'this is not json {{{');
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /parse|JSON/i);
});

test('verify-package.sh: rejects manifest missing schemaVersion', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath, archiveRoot, version } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete manifest.schemaVersion;
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /schemaVersion/);
});

test('verify-package.sh: rejects manifest missing productVersion', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete manifest.productVersion;
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /productVersion/);
});

test('verify-package.sh: rejects manifest missing commitSha', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete manifest.commitSha;
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /commitSha/);
});

test('verify-package.sh: rejects manifest with invalid commitSha format', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.commitSha = 'not-a-sha';
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /commitSha|SHA/i);
});

test('verify-package.sh: rejects manifest with unsupported schemaVersion', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.schemaVersion = '99';
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /schemaVersion/i);
});

test('verify-package.sh: rejects manifest missing runtimeRequirements', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete manifest.runtimeRequirements;
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /runtimeRequirements/);
});

test('verify-package.sh: rejects manifest with invalid os/arch', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.os = 'windows';
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /os|arch/i);
});

test('verify-package.sh: rejects manifest with absolute path in files array', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.files.push({ path: '/etc/passwd', type: 'file', size: 1, mode: '0644', sha256: 'a'.repeat(64) });
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|absolute/i);
});

test('verify-package.sh: rejects manifest with traversal path in files array', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.files.push({ path: '../etc/secret', type: 'file', size: 1, mode: '0644', sha256: 'a'.repeat(64) });
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|traversal|\.\./i);
});

test('verify-package.sh: rejects manifest with absolute symlink target', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.files.push({ path: 'bin/evil-link', type: 'symlink', target: '/etc/passwd' });
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|absolute/i);
});

test('verify-package.sh: rejects corrupted file (checksum mismatch)', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  // Corrupt one file: change its sha256 in the manifest
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  const licenseEntry = manifest.files.find(f => f.path === 'share/muxlio/LICENSE');
  assert.ok(licenseEntry, 'LICENSE should be in manifest');
  licenseEntry.sha256 = 'f'.repeat(64); // wrong checksum
  // Also update the archive to include a corrupted file
  // We need to re-create the archive with a different LICENSE content
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Cc]hecksum|mismatch/i);
});

test('verify-package.sh: rejects archive with extra files not in manifest', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, {
    extraFiles: { 'bin/extra-binary': Buffer.from('#!/bin/sh\n') },
  });
  // Manifest was built before extra file was added... rebuild it without extra
  // Actually buildSyntheticPackage includes extraFiles in the archive and manifest,
  // so we need to build a package normally and then add an extra file to the archive
  // by rebuilding.
  // Instead, build normally, then remove the extra file entry from the manifest.
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.files = manifest.files.filter(f => f.path !== 'bin/extra-binary');
  manifest.components.cli = manifest.components.cli.filter(f => f.path !== 'bin/extra-binary');
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Ee]xtra|not in manifest/i);
});

test('verify-package.sh: rejects archive with manifest listing missing file', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  // Build a valid package, then add a ghost entry to the manifest that isn't in the archive
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  manifest.files.push({
    path: 'share/muxlio/nonexistent-file.txt',
    type: 'file',
    size: 10,
    mode: '0644',
    sha256: 'a'.repeat(64),
  });
  // Keep the component inventory consistent so verification reaches the
  // missing-file check instead of failing on the stale inventory first.
  manifest.components.other.push({
    path: 'share/muxlio/nonexistent-file.txt',
    sha256: 'a'.repeat(64),
  });
  await writeFile(manifestPath, JSON.stringify(manifest));
  const result = runVerify(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Mm]issing/i);
});

test('verify-package.sh: archive has versioned root directory', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath, archiveRoot } = await buildSyntheticPackage(tmpDir);

  // Extract and verify root dir name
  const extractDir = join(tmpDir, 'check');
  await mkdir(extractDir);
  execFileSync('tar', ['xzf', archivePath, '-C', extractDir]);
  const { readdir } = await import('node:fs/promises');
  const entries = await readdir(extractDir);
  assert.equal(entries.length, 1, 'Archive should have exactly one top-level entry');
  assert.equal(entries[0], archiveRoot, `Archive root should be "${archiveRoot}"`);
  assert.match(archiveRoot, /^muxlio_\d+\.\d+\.\d+.*_(darwin|linux)_(arm64|amd64)$/);
});

test('verify-package.sh: SHA-256 checksum file matches archive bytes', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath, archiveName } = await buildSyntheticPackage(tmpDir);
  const checksumFile = archivePath + '.sha256';
  const checksumContent = await readFile(checksumFile, 'utf8');
  const expectedSha = checksumContent.trim().split(/\s+/)[0];
  const archiveBytes = await readFile(archivePath);
  const actualSha = sha256(archiveBytes);
  assert.equal(actualSha, expectedSha, 'Archive SHA-256 should match .sha256 file');

  const result = runVerify(archivePath, manifestPath);
  assert.equal(result.status, 0, `verify failed: ${result.stderr}`);
  assert.match(result.stdout + result.stderr, /SHA-256 verified/i);
});

test('verify-package.sh: manifest self-reference is excluded from files (no manifest in archive)', async (t) => {
  // The manifest itself ships alongside the archive, not inside it.
  // This test verifies the archive does NOT contain the manifest file.
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-pkg-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));

  const { archivePath, manifestPath, manifestName } = await buildSyntheticPackage(tmpDir);
  const listing = execFileSync('tar', ['tzf', archivePath], { encoding: 'utf8' });
  assert.ok(!listing.includes(manifestName), 'Manifest file should not be inside the archive');
});

// ── Real archive tests (skipped when env vars not set) ───────────────────────

test('verify-package.sh: accepts a real built archive', { skip: !haveRealArchive }, async () => {
  const result = runVerify(realArchive, realManifest);
  assert.equal(result.status, 0, `Real archive verification failed:\nstdout: ${result.stdout}\nstderr: ${result.stderr}`);
  assert.match(result.stdout + result.stderr, /verification passed/i);
});

test('Real archive: manifest version matches archive filename', { skip: !haveRealArchive }, async () => {
  const manifest = JSON.parse(await readFile(realManifest, 'utf8'));
  const archiveName = basename(realArchive);
  assert.match(archiveName, new RegExp(`muxlio_${manifest.productVersion.replace(/\./g, '\\.')}_`), 'Archive filename should contain productVersion');
  assert.match(archiveName, new RegExp(`_${manifest.os}_${manifest.arch}\\.tar\\.gz$`), 'Archive filename should contain os/arch');
});

test('Real archive: manifest contains all required component categories', { skip: !haveRealArchive }, async () => {
  const manifest = JSON.parse(await readFile(realManifest, 'utf8'));
  const required = ['cli', 'mcp', 'adapters', 'compiler', 'ui', 'skills', 'templates', 'license'];
  for (const key of required) {
    assert.ok(Array.isArray(manifest.components[key]) && manifest.components[key].length > 0,
      `components.${key} should be non-empty`);
  }
});

test('Real archive: excludes credentials and config', { skip: !haveRealArchive }, async () => {
  const listing = execFileSync('tar', ['tzf', realArchive], { encoding: 'utf8' });
  const excluded = ['.db', 'config.json', '.key', '.pem', '.secret', 'service.pid'];
  for (const pattern of excluded) {
    const matched = listing.split('\n').filter(l => l.includes(pattern));
    assert.equal(matched.length, 0, `Archive should not contain ${pattern}: found ${matched.join(', ')}`);
  }
});
