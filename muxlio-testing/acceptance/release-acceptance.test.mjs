/**
 * Release acceptance tests for scripts/release-acceptance.sh.
 *
 * These tests gate a release on the exact packaged archive. They cover:
 *
 *   Negative cases:
 *     - Missing archive
 *     - Missing manifest
 *     - Missing .sha256 sidecar (required for release acceptance)
 *     - Corrupted archive (checksum mismatch)
 *     - Wrong/mismatched version assertion (MUXLIO_EXPECTED_VERSION mismatch)
 *     - Wrong/mismatched commit assertion (MUXLIO_EXPECTED_COMMIT mismatch)
 *     - Wrong host architecture (archive built for a different arch)
 *     - Missing required argument
 *     - Corrupt manifest (not JSON)
 *     - Manifest with missing required field
 *     - Manifest with wrong commitSha format
 *     - Archive with a file not in the manifest (extra file)
 *     - Archive with a manifest-listed file missing from the archive
 *     - Archive with a checksum mismatch for a file
 *     - Unsafe symlink in archive (absolute target)
 *     - smoke test failure (CLI binary returns wrong version)
 *
 *   Positive cases:
 *     - Valid synthetic archive accepted end-to-end
 *     - Archive extracts into a path with spaces (relocatability)
 *     - MUXLIO_EXPECTED_VERSION matching manifest accepted
 *     - MUXLIO_EXPECTED_COMMIT matching manifest accepted
 *
 * Set MUXLIO_PACKAGE_ARCHIVE and MUXLIO_PACKAGE_MANIFEST to test against an
 * actual built archive. When unset, tests that require a real archive are
 * skipped; structural/negative tests run using synthetic fixtures.
 *
 * To run locally:
 *   node --test muxlio-testing/acceptance/release-acceptance.test.mjs
 *
 * To run against a real built archive:
 *   MUXLIO_PACKAGE_ARCHIVE=/path/to/muxlio_<v>_<os>_<arch>.tar.gz \
 *   MUXLIO_PACKAGE_MANIFEST=/path/to/muxlio_<v>_<os>_<arch>.manifest.json \
 *   node --test muxlio-testing/acceptance/release-acceptance.test.mjs
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtemp, mkdir, writeFile, readFile, rm, copyFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve, dirname, basename } from 'node:path';
import { createHash } from 'node:crypto';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(__dirname, '..', '..');

const releaseAcceptanceScript = join(repoRoot, 'scripts', 'release-acceptance.sh');
const verifyPackageScript = join(repoRoot, 'scripts', 'verify-package.sh');

// Optional: set these to run real-archive tests
const realArchive = process.env.MUXLIO_PACKAGE_ARCHIVE;
const realManifest = process.env.MUXLIO_PACKAGE_MANIFEST;
const haveRealArchive = !!(realArchive && realManifest);

function sha256(data) {
  return createHash('sha256').update(data).digest('hex');
}

function run(cmd, args, opts = {}) {
  return spawnSync(cmd, args, { encoding: 'utf8', timeout: 60000, ...opts });
}

function runAcceptance(archivePath, manifestPath, env = {}, opts = {}) {
  return run('bash', [releaseAcceptanceScript, archivePath, manifestPath], {
    env: { ...process.env, ...env },
    timeout: opts.timeout ?? 60000,
  });
}

/**
 * Build a minimal but structurally valid synthetic archive and manifest for
 * testing release-acceptance.sh without a real product build.
 *
 * The archive is structurally valid: correct manifest schema, real checksums,
 * real .sha256 sidecar, and stub executables that print the right version.
 * However, since verify-install.sh runs the actual installed CLI binaries, the
 * lifecycle phase of release-acceptance.sh is only exercised against a real
 * built archive (haveRealArchive tests).
 *
 * The synthetic package is used to exercise all checks that happen *before*
 * verify-install.sh is invoked: checksum verification, manifest validation,
 * path safety, file integrity, and platform/version/commit assertions.
 */
async function buildSyntheticPackage(dir, opts = {}) {
  const {
    overrideManifest = null,
    version = '0.0.1-test',
    commitSha = 'a'.repeat(40),
    // Allow caller to override os/arch for wrong-platform tests
    os = process.platform === 'darwin' ? 'darwin' : 'linux',
    arch = process.arch === 'arm64' ? 'arm64' : 'amd64',
    // Mutations
    extraFiles = null,
    missingFiles = null,
    corruptFileChecksum = null,
    unsafeSymlinkPath = null,
    wrongCliVersion = false,
    skipChecksumFile = false,
    corruptArchive = false,
  } = opts;

  const archiveName = `muxlio_${version}_${os}_${arch}.tar.gz`;
  const manifestName = `muxlio_${version}_${os}_${arch}.manifest.json`;
  const archiveRoot = `muxlio_${version}_${os}_${arch}`;

  // Map arch to esbuild npm convention
  const esbuildArch = arch === 'amd64' ? 'x64' : 'arm64';

  const stageDir = join(dir, 'stage', archiveRoot);

  const dirStructure = [
    'bin',
    'libexec/muxlio/adapters',
    'share/muxlio/compiler/node_modules/@muxlio/sdk/dist',
    'share/muxlio/compiler/node_modules/tsx/dist',
    'share/muxlio/compiler/node_modules/esbuild',
    `share/muxlio/compiler/node_modules/@esbuild/${os}-${esbuildArch}/bin`,
    'share/muxlio/ui/dist',
    'share/muxlio/skills',
    'share/muxlio/templates',
    'skills',
  ];
  for (const d of dirStructure) await mkdir(join(stageDir, d), { recursive: true });

  // CLI binary: prints the expected version string when given "version"
  const cliVersion = wrongCliVersion ? '9.9.9' : version;
  const cliContent = Buffer.from(
    `#!/bin/sh\nif [ "\${1:-}" = "version" ]; then echo "muxlio ${cliVersion} (Plan IR v1.0)"; exit 0; fi\necho "${cliVersion}"\n`
  );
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
    // Compiler binary: runs and prints a version
    [`share/muxlio/compiler/node_modules/@esbuild/${os}-${esbuildArch}/bin/esbuild`]: {
      content: Buffer.from(`#!/bin/sh\nif [ "\${1:-}" = "--version" ]; then echo "0.28.2"; fi\n`),
      mode: 0o755,
    },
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

  for (const [relPath, { content, mode }] of Object.entries(files)) {
    const fullPath = join(stageDir, relPath);
    await mkdir(dirname(fullPath), { recursive: true });
    await writeFile(fullPath, content, { mode });
  }

  if (extraFiles) {
    for (const [relPath, content] of Object.entries(extraFiles)) {
      const fullPath = join(stageDir, relPath);
      await mkdir(dirname(fullPath), { recursive: true });
      await writeFile(fullPath, typeof content === 'string' ? Buffer.from(content) : content);
    }
  }

  if (missingFiles) {
    const { unlink } = await import('node:fs/promises');
    for (const relPath of missingFiles) {
      await unlink(join(stageDir, relPath)).catch(() => {});
    }
  }

  if (unsafeSymlinkPath) {
    const { symlink } = await import('node:fs/promises');
    await symlink('/etc/passwd', join(stageDir, unsafeSymlinkPath));
  }

  // Build manifest from the stage tree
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
        const stat = await lstat(fullPath);
        const mode = '0' + (stat.mode & 0o777).toString(8);
        fileEntries.push({ path: relPath, type: 'file', size: content.length, mode, sha256: sha256(content) });
      }
    }
  }
  await walk(stageDir, stageDir);

  // Optionally corrupt one file's checksum in the manifest
  const manifestFiles = fileEntries.map(f => {
    if (corruptFileChecksum && f.path === corruptFileChecksum && f.type === 'file') {
      return { ...f, sha256: 'f'.repeat(64) };
    }
    return f;
  });

  const manifest = overrideManifest ?? {
    schemaVersion: '1',
    productVersion: version,
    commitSha,
    os,
    arch,
    runtimeRequirements: { node: '>=20', note: 'Go and npm not required' },
    components: {
      cli: manifestFiles.filter(f => f.path.startsWith('bin/')).map(f => ({ path: f.path, sha256: f.sha256 })),
      mcp: manifestFiles.filter(f => f.path === 'bin/muxlio-mcp').map(f => ({ path: f.path, sha256: f.sha256 })),
      adapters: manifestFiles.filter(f => f.path.startsWith('libexec/')).map(f =>
        f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      compiler: manifestFiles.filter(f => f.path.startsWith('share/muxlio/compiler/')).map(f =>
        f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      ui: manifestFiles.filter(f => f.path.startsWith('share/muxlio/ui/')).map(f =>
        f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      skills: manifestFiles.filter(f => f.path.startsWith('share/muxlio/skills/') || f.path.startsWith('skills/')).map(f =>
        f.type === 'symlink' ? { path: f.path, type: 'symlink', target: f.target } : { path: f.path, sha256: f.sha256 }),
      templates: manifestFiles.filter(f => f.path.startsWith('share/muxlio/templates/')).map(f => ({ path: f.path, sha256: f.sha256 })),
      license: manifestFiles.filter(f => f.path === 'share/muxlio/LICENSE').map(f => ({ path: f.path, sha256: f.sha256 })),
      other: [],
    },
    files: manifestFiles,
  };

  const manifestPath = join(dir, manifestName);
  await writeFile(manifestPath, JSON.stringify(manifest, null, 2) + '\n');

  const archivePath = join(dir, archiveName);
  const tarResult = spawnSync('tar', ['czf', archivePath, archiveRoot], {
    cwd: join(dir, 'stage'),
    encoding: 'utf8',
  });
  if (tarResult.status !== 0) throw new Error('tar failed: ' + tarResult.stderr);

  const archiveBytes = await readFile(archivePath);
  const archiveSha = sha256(archiveBytes);

  if (!skipChecksumFile) {
    if (corruptArchive) {
      // Write a wrong checksum to simulate a tampered archive
      await writeFile(archivePath + '.sha256', `${'0'.repeat(64)}  ${archiveName}\n`);
    } else {
      await writeFile(archivePath + '.sha256', `${archiveSha}  ${archiveName}\n`);
    }
  }

  return { archivePath, manifestPath, archiveName, manifestName, archiveRoot, version, os, arch, commitSha };
}

// ── Argument validation ───────────────────────────────────────────────────────

test('release-acceptance.sh: rejects missing arguments', () => {
  const result = run('bash', [releaseAcceptanceScript]);
  assert.notEqual(result.status, 0, 'should fail with no arguments');
  assert.match(result.stderr + result.stdout, /Usage/i);
});

test('release-acceptance.sh: rejects missing archive', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const result = runAcceptance(join(tmpDir, 'nonexistent.tar.gz'), join(tmpDir, 'nonexistent.manifest.json'));
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /not found|no such/i);
});

test('release-acceptance.sh: rejects missing manifest', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  // Write a placeholder archive but no manifest
  await writeFile(join(tmpDir, 'muxlio_0.0.0_linux_amd64.tar.gz'), 'placeholder');
  const result = runAcceptance(
    join(tmpDir, 'muxlio_0.0.0_linux_amd64.tar.gz'),
    join(tmpDir, 'muxlio_0.0.0_linux_amd64.manifest.json')
  );
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /not found|no such/i);
});

// ── SHA-256 sidecar required ──────────────────────────────────────────────────

test('release-acceptance.sh: rejects missing .sha256 sidecar', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, { skipChecksumFile: true });
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /sha256|sidecar|required/i);
});

// ── Archive checksum failures ─────────────────────────────────────────────────

test('release-acceptance.sh: rejects corrupted archive (checksum mismatch)', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, { corruptArchive: true });
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Cc]hecksum|mismatch/i);
});

test('release-acceptance.sh: rejects archive with tampered bytes after correct .sha256', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  // Flip some bytes in the archive after the sidecar was written
  const bytes = await readFile(archivePath);
  bytes[bytes.length - 1] ^= 0xff;
  await writeFile(archivePath, bytes);
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Cc]hecksum|mismatch/i);
});

// ── Version and commit assertions ─────────────────────────────────────────────

test('release-acceptance.sh: rejects MUXLIO_EXPECTED_VERSION mismatch', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  // The manifest says 0.0.1-test but we demand 9.9.9
  const result = runAcceptance(archivePath, manifestPath, { MUXLIO_EXPECTED_VERSION: '9.9.9' });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /version|mismatch/i);
});

test('release-acceptance.sh: accepts MUXLIO_EXPECTED_VERSION matching manifest', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath, version } = await buildSyntheticPackage(tmpDir);
  // Set the expected version to what the manifest contains; steps before
  // verify-install.sh (which needs a real CLI) must pass.
  // We test only up to the platform check for synthetic packages by supplying
  // a matching version. The script will ultimately fail at verify-install.sh
  // because the stubs are not real binaries; that is acceptable for this test.
  const result = runAcceptance(archivePath, manifestPath, { MUXLIO_EXPECTED_VERSION: version });
  const output = result.stderr + result.stdout;
  // The version check must pass and execution must reach the
  // installed-prefix lifecycle (where the synthetic stubs legitimately fail).
  assert.ok(
    !output.includes('does not match MUXLIO_EXPECTED_VERSION'),
    `Version check should pass but got: ${output}`
  );
  assert.match(output, /Running installed-prefix lifecycle acceptance/,
    `Matching version should reach the lifecycle phase: ${output}`);
});

test('release-acceptance.sh: rejects MUXLIO_EXPECTED_COMMIT mismatch', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const commitSha = 'a'.repeat(40);
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, { commitSha });
  const wrongCommit = 'b'.repeat(40);
  const result = runAcceptance(archivePath, manifestPath, { MUXLIO_EXPECTED_COMMIT: wrongCommit });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /commit|SHA|mismatch/i);
});

test('release-acceptance.sh: accepts MUXLIO_EXPECTED_COMMIT matching manifest', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const commitSha = 'c'.repeat(40);
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, { commitSha });
  const result = runAcceptance(archivePath, manifestPath, { MUXLIO_EXPECTED_COMMIT: commitSha });
  const output = result.stderr + result.stdout;
  // The commit check must pass and execution must reach the installed-prefix
  // lifecycle (where the synthetic stubs legitimately fail).
  assert.ok(
    !output.includes('does not match MUXLIO_EXPECTED_COMMIT'),
    `Commit check should pass but got: ${output}`
  );
  assert.match(output, /Running installed-prefix lifecycle acceptance/,
    `Matching commit should reach the lifecycle phase: ${output}`);
});

// ── Wrong host architecture ───────────────────────────────────────────────────

test('release-acceptance.sh: rejects archive built for the wrong architecture', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  // Build an archive claiming to target the other arch
  const hostArch = process.arch === 'arm64' ? 'arm64' : 'amd64';
  const wrongArch = hostArch === 'arm64' ? 'amd64' : 'arm64';
  const os = process.platform === 'darwin' ? 'darwin' : 'linux';
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, { os, arch: wrongArch });
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /arch|platform|host/i);
});

// ── Manifest field failures ───────────────────────────────────────────────────

test('release-acceptance.sh: rejects corrupt manifest (not JSON)', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  await writeFile(manifestPath, 'this is not json {{{');
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /parse|JSON/i);
});

test('release-acceptance.sh: rejects manifest missing schemaVersion', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete m.schemaVersion;
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /schemaVersion/);
});

test('release-acceptance.sh: rejects manifest missing productVersion', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete m.productVersion;
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /productVersion/);
});

test('release-acceptance.sh: rejects a stale component inventory', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.components.ui.pop();
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /component inventory mismatch/i);
});

test('release-acceptance.sh: rejects manifest missing commitSha', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete m.commitSha;
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /commitSha/);
});

test('release-acceptance.sh: rejects manifest with invalid commitSha format', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.commitSha = 'not-a-sha';
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /commitSha|SHA/i);
});

test('release-acceptance.sh: rejects manifest missing runtimeRequirements', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  delete m.runtimeRequirements;
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /runtimeRequirements/);
});

test('release-acceptance.sh: rejects manifest with unsupported schemaVersion', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.schemaVersion = '99';
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /schemaVersion/i);
});

// ── File integrity failures ───────────────────────────────────────────────────

test('release-acceptance.sh: rejects file with wrong checksum in manifest', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, {
    corruptFileChecksum: 'share/muxlio/LICENSE',
  });
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Cc]hecksum|mismatch/i);
});

test('release-acceptance.sh: rejects archive with extra file not in manifest', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, {
    extraFiles: { 'bin/extra-binary': Buffer.from('#!/bin/sh\n') },
  });
  // Remove extra-binary from the manifest so the archive has it but the manifest doesn't
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.files = m.files.filter(f => f.path !== 'bin/extra-binary');
  m.components.cli = m.components.cli.filter(f => f.path !== 'bin/extra-binary');
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Ee]xtra|not in manifest/i);
});

test('release-acceptance.sh: rejects manifest listing a file missing from the archive', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  // Add a ghost entry to the manifest
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.files.push({
    path: 'share/muxlio/nonexistent.txt',
    type: 'file',
    size: 5,
    mode: '0644',
    sha256: 'a'.repeat(64),
  });
  m.components.other.push({ path: 'share/muxlio/nonexistent.txt', sha256: 'a'.repeat(64) });
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Mm]issing/i);
});

// ── Path safety failures ──────────────────────────────────────────────────────

test('release-acceptance.sh: rejects manifest with absolute path in files array', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.files.push({ path: '/etc/passwd', type: 'file', size: 1, mode: '0644', sha256: 'a'.repeat(64) });
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|absolute/i);
});

test('release-acceptance.sh: rejects manifest with traversal path', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.files.push({ path: '../etc/secret', type: 'file', size: 1, mode: '0644', sha256: 'a'.repeat(64) });
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|traversal|\.\./i);
});

test('release-acceptance.sh: rejects manifest with absolute symlink target', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const m = JSON.parse(await readFile(manifestPath, 'utf8'));
  m.files.push({ path: 'bin/evil-link', type: 'symlink', target: '/etc/passwd' });
  await writeFile(manifestPath, JSON.stringify(m));
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|absolute/i);
});

// ── Failed smoke test ─────────────────────────────────────────────────────────

test('release-acceptance.sh: rejects archive whose CLI smoke test reports the wrong version', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, { wrongCliVersion: true });
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Cc]LI version|productVersion|version output/i);
});

test('release-acceptance.sh: rejects archive containing an absolute symlink', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir, {
    unsafeSymlinkPath: 'libexec/muxlio/adapters/evil-link',
  });
  const result = runAcceptance(archivePath, manifestPath);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr + result.stdout, /[Uu]nsafe|absolute/i);
});

// ── Nominal flow with synthetic package ───────────────────────────────────────
// The synthetic package passes all pre-install-sh checks. verify-install.sh
// will fail because the stubs are not real product binaries — that is expected
// and correct behavior. This test asserts the script reached verify-install.sh
// (i.e. all prior checks passed) by confirming the failure is not in the
// checksum/manifest/platform phases.

test('release-acceptance.sh: synthetic archive passes all pre-verify-install checks', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio-ra-test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath, version } = await buildSyntheticPackage(tmpDir);
  const result = runAcceptance(archivePath, manifestPath);
  const output = result.stderr + result.stdout;
  // These are the checks that must NOT be the cause of failure
  const preInstallErrors = [
    'checksum mismatch',
    'sidecar',
    'Failed to parse manifest',
    'Manifest missing required field',
    'Manifest commitSha is not a valid',
    'does not match MUXLIO_EXPECTED_VERSION',
    'does not match MUXLIO_EXPECTED_COMMIT',
    'Archive is for',
    'Platform compiler binary not executable',
    'Platform compiler binary did not execute',
    'Unsafe path',
    'Unsafe symlink',
    'Extra file not in manifest',
    'Missing file listed in manifest',
    'Checksum mismatch for',
  ];
  for (const errText of preInstallErrors) {
    assert.ok(
      !output.includes(errText),
      `Pre-verify-install check failed unexpectedly with "${errText}": ${output}`
    );
  }
  // If the script succeeds fully (possible if stubs are runnable), that's also fine.
  // The key assertion: either it passed, or it reached and failed inside verify-install.sh.
  if (result.status !== 0) {
    // Verify it got past archive/manifest validation at minimum
    assert.match(output, /Running installed-prefix lifecycle acceptance|Archive SHA-256 verified|Package verification|Extracting archive/i);
  }
});

test('release-acceptance.sh: archive in a path with spaces passes pre-install checks', async (t) => {
  const tmpDir = await mkdtemp(join(tmpdir(), 'muxlio ra test-'));
  t.after(() => rm(tmpDir, { recursive: true, force: true }));
  const { archivePath, manifestPath } = await buildSyntheticPackage(tmpDir);
  const result = runAcceptance(archivePath, manifestPath);
  const output = result.stderr + result.stdout;
  // Must reach at least the archive extraction/verification phase without
  // path-handling errors
  assert.ok(
    !output.includes('no such file or directory') || output.includes('Running installed-prefix'),
    `Path-with-spaces handling failed: ${output}`
  );
  // The specific pre-install checks must still pass
  assert.ok(!output.includes('checksum mismatch'), `Checksum check failed: ${output}`);
  assert.ok(!output.includes('Manifest missing required field'), `Manifest check failed: ${output}`);
});

// ── Real archive tests (skipped when env vars not set) ────────────────────────

test('release-acceptance.sh: accepts a real built archive end-to-end',
  { skip: !haveRealArchive },
  async () => {
    const result = runAcceptance(realArchive, realManifest, {}, { timeout: 300000 });
    assert.equal(
      result.status, 0,
      `Real archive release acceptance failed:\nstdout: ${result.stdout}\nstderr: ${result.stderr}`
    );
    assert.match(result.stdout + result.stderr, /Release acceptance passed/i);
  }
);

test('release-acceptance.sh: real archive with matching MUXLIO_EXPECTED_VERSION',
  { skip: !haveRealArchive },
  async () => {
    const m = JSON.parse(await readFile(realManifest, 'utf8'));
    const result = runAcceptance(realArchive, realManifest, {
      MUXLIO_EXPECTED_VERSION: m.productVersion,
    }, { timeout: 300000 });
    assert.equal(
      result.status, 0,
      `Version-pinned release acceptance failed:\nstdout: ${result.stdout}\nstderr: ${result.stderr}`
    );
  }
);

test('release-acceptance.sh: real archive with matching MUXLIO_EXPECTED_COMMIT',
  { skip: !haveRealArchive },
  async () => {
    const m = JSON.parse(await readFile(realManifest, 'utf8'));
    const result = runAcceptance(realArchive, realManifest, {
      MUXLIO_EXPECTED_COMMIT: m.commitSha,
    }, { timeout: 300000 });
    assert.equal(
      result.status, 0,
      `Commit-pinned release acceptance failed:\nstdout: ${result.stdout}\nstderr: ${result.stderr}`
    );
  }
);

test('release-acceptance.sh: real archive rejects wrong MUXLIO_EXPECTED_VERSION',
  { skip: !haveRealArchive },
  async () => {
    const result = runAcceptance(realArchive, realManifest, {
      MUXLIO_EXPECTED_VERSION: '0.0.0-wrong',
    });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr + result.stdout, /version|mismatch/i);
  }
);

test('release-acceptance.sh: real archive rejects wrong MUXLIO_EXPECTED_COMMIT',
  { skip: !haveRealArchive },
  async () => {
    const result = runAcceptance(realArchive, realManifest, {
      MUXLIO_EXPECTED_COMMIT: 'f'.repeat(40),
    });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr + result.stdout, /commit|SHA|mismatch/i);
  }
);

test('Real archive: .sha256 sidecar is present and correct',
  { skip: !haveRealArchive },
  async () => {
    const checksumFile = realArchive + '.sha256';
    const checksumContent = await readFile(checksumFile, 'utf8');
    const expectedSha = checksumContent.trim().split(/\s+/)[0];
    const archiveBytes = await readFile(realArchive);
    assert.equal(sha256(archiveBytes), expectedSha, 'Archive SHA-256 must match .sha256 sidecar');
  }
);

test('Real archive: manifest version matches archive filename',
  { skip: !haveRealArchive },
  async () => {
    const m = JSON.parse(await readFile(realManifest, 'utf8'));
    const name = basename(realArchive);
    assert.match(name, new RegExp(`muxlio_${m.productVersion.replace(/\./g, '\\.')}_`));
    assert.match(name, new RegExp(`_${m.os}_${m.arch}\\.tar\\.gz$`));
  }
);

test('Real archive: manifest contains all required component categories',
  { skip: !haveRealArchive },
  async () => {
    const m = JSON.parse(await readFile(realManifest, 'utf8'));
    for (const key of ['cli', 'mcp', 'adapters', 'compiler', 'ui', 'skills', 'templates', 'license']) {
      assert.ok(
        Array.isArray(m.components[key]) && m.components[key].length > 0,
        `components.${key} should be non-empty`
      );
    }
  }
);

test('Real archive: excludes credentials and config',
  { skip: !haveRealArchive },
  async () => {
    const { execFileSync } = await import('node:child_process');
    const listing = execFileSync('tar', ['tzf', realArchive], { encoding: 'utf8' });
    for (const pattern of ['.db', 'config.json', '.key', '.pem', '.secret', 'service.pid']) {
      const matched = listing.split('\n').filter(l => l.includes(pattern));
      assert.equal(matched.length, 0, `Archive should not contain ${pattern}: found ${matched.join(', ')}`);
    }
  }
);
