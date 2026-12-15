import { test, after } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const START_MJS = fileURLToPath(new URL('./start.mjs', import.meta.url));

// Mock service: logs launches and received signals, stays alive, and exits
// on SIGTERM unless MOCK_IGNORE_SIGTERM=1. Used for both `server`
// (.bin/muxlio) and `ui` (muxlio-ui/dist/server.mjs).
function mockSource(esm) {
  const header = esm
    ? "import { appendFileSync } from 'node:fs';\n"
    : "const { appendFileSync } = require('node:fs');\n";
  return header + [
    "const spawnLog = process.env.MOCK_SPAWN_LOG;",
    "const signalLog = process.env.MOCK_SIGNAL_LOG;",
    "if (spawnLog) appendFileSync(spawnLog, 'launched ' + process.pid + ' ' + process.argv.slice(2).join(' ') + '\\n');",
    "function note(signal) { if (signalLog) appendFileSync(signalLog, signal + ' ' + process.pid + '\\n'); }",
    "process.on('SIGTERM', () => { note('SIGTERM'); if (process.env.MOCK_IGNORE_SIGTERM !== '1') process.exit(0); });",
    "process.on('SIGINT', () => { note('SIGINT'); process.exit(0); });",
    'setInterval(() => {}, 60000);',
    '',
  ].join('\n');
}

// Fake `ps`: answers `ps -o lstart= -p <pid>` from a JSON state file so
// tests can simulate PID reuse (identity changes between calls), missing
// processes (null entries exit 1) and unverifiable identity (fail: true).
const FAKE_PS_SOURCE = [
  "const fs = require('node:fs');",
  'const args = process.argv.slice(2);',
  "const at = args.indexOf('-p');",
  "const pid = at >= 0 ? String(args[at + 1]) : '';",
  'const statePath = process.env.MOCK_PS_STATE;',
  'let state = { identities: {}, counts: {}, fail: false };',
  "try { state = { ...state, ...JSON.parse(fs.readFileSync(statePath, 'utf8')) }; } catch (error) {}",
  "if (state.fail) { console.error('mock ps: simulated failure'); process.exit(3); }",
  'const counts = state.counts || {};',
  'const index = counts[pid] || 0;',
  'counts[pid] = index + 1;',
  'state.counts = counts;',
  'try { fs.writeFileSync(statePath, JSON.stringify(state)); } catch (error) {}',
  'const sequence = (state.identities || {})[pid];',
  'const value = Array.isArray(sequence) ? sequence[Math.min(index, sequence.length - 1)] : state.defaultIdentity;',
  "if (value === null || value === undefined) { console.error('ps: ' + pid + ': no such process'); process.exit(1); }",
  'console.log(value);',
  '',
].join('\n');

const startedPids = [];
function track(pid) {
  if (pid) startedPids.push(pid);
  return pid;
}
function killStarted() {
  for (const pid of startedPids) {
    try { process.kill(pid, 'SIGKILL'); } catch (error) {}
  }
}
after(killStarted);

function isAlive(pid) {
  try { process.kill(pid, 0); return true; } catch (error) { return error.code !== 'ESRCH'; }
}

async function waitFor(check, timeoutMs = 5000) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    if (check()) return true;
    await new Promise((resolve) => setTimeout(resolve, 25));
  }
  return check();
}

function makeFixture() {
  const base = mkdtempSync(join(tmpdir(), 'muxlio-start-test-'));
  const repoDir = join(base, 'repo');
  const home = join(base, 'home');
  const mockbin = join(base, 'mockbin');
  mkdirSync(join(repoDir, 'scripts'), { recursive: true });
  mkdirSync(join(repoDir, '.bin'), { recursive: true });
  mkdirSync(join(repoDir, 'muxlio-ui', 'dist'), { recursive: true });
  mkdirSync(home, { recursive: true });
  mkdirSync(mockbin, { recursive: true });
  const scriptPath = join(repoDir, 'scripts', 'start.mjs');
  copyFileSync(START_MJS, scriptPath);
  const serverMock = join(repoDir, '.bin', 'muxlio');
  writeFileSync(serverMock, '#!' + process.execPath + '\n' + mockSource(false), { mode: 0o755 });
  writeFileSync(join(repoDir, 'muxlio-ui', 'dist', 'server.mjs'), mockSource(true));
  return {
    base,
    home,
    mockbin,
    scriptPath,
    serverMock,
    spawnLog: join(base, 'spawn.log'),
    signalLog: join(base, 'signal.log'),
    pidFile: (service) => join(home, '.muxlio', service + '.pid'),
    cleanup() { rmSync(base, { recursive: true, force: true }); },
  };
}

function runStart(fx, args, extraEnv = {}) {
  const env = {
    ...process.env,
    HOME: fx.home,
    MOCK_SPAWN_LOG: fx.spawnLog,
    MOCK_SIGNAL_LOG: fx.signalLog,
    MUXLIO_START_SIGTERM_TIMEOUT_MS: '5000',
    MUXLIO_START_SIGKILL_TIMEOUT_MS: '2000',
    ...extraEnv,
  };
  return spawnSync(process.execPath, [fx.scriptPath, ...args], { env, encoding: 'utf8', timeout: 20000 });
}

function readStateFile(path) {
  return existsSync(path) ? readFileSync(path, 'utf8') : '';
}

function launches(fx) {
  return readStateFile(fx.spawnLog).split('\n').filter((line) => line.startsWith('launched '));
}

function signals(fx) {
  return readStateFile(fx.signalLog).split('\n').filter(Boolean);
}

function writeRecord(fx, service, pid, identity) {
  mkdirSync(dirname(fx.pidFile(service)), { recursive: true });
  writeFileSync(fx.pidFile(service), String(pid) + '\n' + (identity ? identity + '\n' : ''));
}

function readRecord(fx, service) {
  const lines = readFileSync(fx.pidFile(service), 'utf8').split('\n');
  return { pid: Number(lines[0]), identity: lines[1] && lines[1].trim() ? lines[1].trim() : undefined };
}

function realStart(pid) {
  const result = spawnSync('ps', ['-o', 'lstart=', '-p', String(pid)], { encoding: 'utf8' });
  assert.equal(result.status, 0, 'real ps should read the start time');
  return result.stdout.trim();
}

// Spawn a mock service directly (not via start.mjs) as the "other process"
// that owns a saved PID. Waits until its signal handlers are installed.
async function spawnHolder(fx, { ignoreSigterm = false, spawnLog } = {}) {
  const env = { ...process.env, MOCK_SIGNAL_LOG: fx.signalLog };
  if (ignoreSigterm) env.MOCK_IGNORE_SIGTERM = '1';
  if (spawnLog) env.MOCK_SPAWN_LOG = spawnLog;
  const child = spawn(process.execPath, [fx.serverMock], { env, stdio: 'ignore' });
  track(child.pid);
  if (spawnLog) {
    const ready = await waitFor(() => readStateFile(spawnLog).includes('launched ' + child.pid));
    assert.equal(ready, true, 'holder did not start');
  }
  return child.pid;
}

function installFakePs(fx, state) {
  const statePath = join(fx.base, 'mock-ps-state.json');
  writeFileSync(statePath, JSON.stringify(state));
  writeFileSync(join(fx.mockbin, 'ps'), '#!' + process.execPath + '\n' + FAKE_PS_SOURCE, { mode: 0o755 });
  return { MOCK_PS_STATE: statePath, PATH: fx.mockbin + delimiter + process.env.PATH };
}

function installFakeNpm(fx) {
  writeFileSync(join(fx.mockbin, 'npm'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
}

test('first start records the PID together with its OS start identity', async () => {
  const fx = makeFixture();
  try {
    const result = runStart(fx, ['server']);
    assert.equal(result.status, 0, result.stderr);
    assert.match(result.stdout, /server started \(PID \d+\)/);
    const record = readRecord(fx, 'server');
    track(record.pid);
    assert.equal(launches(fx).length, 1);
    assert.ok(record.identity, 'identity line must be recorded');
    assert.equal(record.identity, realStart(record.pid));
  } finally {
    fx.cleanup();
  }
});

test('plain start reports a verified live service without signalling it', async () => {
  const fx = makeFixture();
  try {
    assert.equal(runStart(fx, ['server']).status, 0);
    const record = readRecord(fx, 'server');
    track(record.pid);
    const again = runStart(fx, ['server']);
    assert.equal(again.status, 0, again.stderr);
    assert.match(again.stdout, /already running \(PID \d+\)/);
    assert.equal(launches(fx).length, 1, 'no second launch');
    assert.deepEqual(signals(fx), [], 'no signals sent');
  } finally {
    fx.cleanup();
  }
});

test('normal restart sends one SIGTERM and launches the replacement only after exit', async () => {
  const fx = makeFixture();
  try {
    assert.equal(runStart(fx, ['server']).status, 0);
    const first = readRecord(fx, 'server');
    track(first.pid);
    const result = runStart(fx, ['restart', 'server']);
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(signals(fx), [`SIGTERM ${first.pid}`]);
    assert.equal(await waitFor(() => !isAlive(first.pid)), true, 'original exited');
    assert.equal(launches(fx).length, 2, 'replacement launched');
    const second = readRecord(fx, 'server');
    track(second.pid);
    assert.notEqual(second.pid, first.pid);
    assert.equal(second.identity, realStart(second.pid));
  } finally {
    fx.cleanup();
  }
});

test('dead PID record is cleaned up and a service is started instead', async () => {
  const fx = makeFixture();
  try {
    const dead = spawnSync(process.execPath, ['-e', '']);
    assert.ok(!isAlive(dead.pid), 'fixture PID must be dead');
    writeRecord(fx, 'server', dead.pid, 'Wed Jan 01 00:00:00 2020');
    const result = runStart(fx, ['server']);
    assert.equal(result.status, 0, result.stderr);
    assert.match(result.stdout, /server started/);
    const record = readRecord(fx, 'server');
    track(record.pid);
    assert.notEqual(record.pid, dead.pid);
    assert.deepEqual(signals(fx), []);
    assert.equal(launches(fx).length, 1);
  } finally {
    fx.cleanup();
  }
});

test('invalid PID file is rejected without launching', async () => {
  const fx = makeFixture();
  try {
    mkdirSync(dirname(fx.pidFile('server')), { recursive: true });
    writeFileSync(fx.pidFile('server'), 'banana\n');
    const result = runStart(fx, ['server']);
    assert.equal(result.status, 1);
    assert.match(result.stderr, /Invalid PID file/);
    assert.equal(existsSync(fx.spawnLog), false);
  } finally {
    fx.cleanup();
  }
});

test('mismatched live PID aborts start and restart with zero signals and zero launches', async () => {
  const fx = makeFixture();
  try {
    const holderPid = await spawnHolder(fx, {});
    // The saved PID now belongs to an unrelated process: the recorded
    // start identity does not match the holder's real one.
    writeRecord(fx, 'server', holderPid, 'Wed Jan 01 00:00:00 2020');
    const before = readFileSync(fx.pidFile('server'), 'utf8');
    for (const args of [['restart', 'server'], ['server']]) {
      const result = runStart(fx, args);
      assert.equal(result.status, 1, args.join(' '));
      assert.match(result.stderr, /belongs to a different process|does not match/);
      assert.doesNotMatch(result.stdout, /already running/);
    }
    assert.equal(isAlive(holderPid), true, 'unrelated process untouched');
    assert.deepEqual(signals(fx), [], 'zero signals');
    assert.equal(existsSync(fx.spawnLog), false, 'zero launches');
    assert.equal(readFileSync(fx.pidFile('server'), 'utf8'), before, 'record kept');
  } finally {
    fx.cleanup();
  }
});

test('legacy PID-only record for a live PID aborts with zero signals and zero launches', async () => {
  const fx = makeFixture();
  try {
    const holderPid = await spawnHolder(fx, {});
    writeRecord(fx, 'server', holderPid, undefined);
    const before = readFileSync(fx.pidFile('server'), 'utf8');
    const result = runStart(fx, ['restart', 'server']);
    assert.equal(result.status, 1);
    assert.match(result.stderr, /legacy record/);
    assert.doesNotMatch(result.stdout, /already running/);
    assert.equal(isAlive(holderPid), true);
    assert.deepEqual(signals(fx), [], 'zero signals');
    assert.equal(existsSync(fx.spawnLog), false, 'zero launches');
    assert.equal(readFileSync(fx.pidFile('server'), 'utf8'), before, 'record kept');
  } finally {
    fx.cleanup();
  }
});

test('unverifiable identity (ps failure) aborts with zero signals and zero launches', async () => {
  const fx = makeFixture();
  try {
    const holderPid = await spawnHolder(fx, {});
    writeRecord(fx, 'server', holderPid, realStart(holderPid));
    const before = readFileSync(fx.pidFile('server'), 'utf8');
    const fakePs = installFakePs(fx, { fail: true });
    const result = runStart(fx, ['restart', 'server'], fakePs);
    assert.equal(result.status, 1);
    assert.match(result.stderr, /could not be verified/);
    assert.equal(isAlive(holderPid), true);
    assert.deepEqual(signals(fx), [], 'zero signals');
    assert.equal(existsSync(fx.spawnLog), false, 'zero launches');
    assert.equal(readFileSync(fx.pidFile('server'), 'utf8'), before, 'record kept');
  } finally {
    fx.cleanup();
  }
});

test('identity change between signals means the original exited: replacement is never signalled', async () => {
  const fx = makeFixture();
  try {
    const holderLog = join(fx.base, 'holder.log');
    // The process at the saved PID ignores SIGTERM. The fake ps reports the
    // recorded identity for the initial and pre-SIGTERM probes, then a new
    // identity afterwards, simulating PID reuse after the original exit.
    const holderPid = await spawnHolder(fx, { ignoreSigterm: true, spawnLog: holderLog });
    writeRecord(fx, 'server', holderPid, 'T1');
    const fakePs = installFakePs(fx, {
      identities: { [String(holderPid)]: ['T1', 'T1', 'T2'] },
      defaultIdentity: 'T-DEFAULT',
    });
    const result = runStart(fx, ['restart', 'server'], fakePs);
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(signals(fx), [`SIGTERM ${holderPid}`], 'only SIGTERM, never SIGKILL');
    assert.equal(isAlive(holderPid), true, 'the replacement process was never signalled');
    assert.equal(launches(fx).length, 1, 'replacement service launched');
    const record = readRecord(fx, 'server');
    track(record.pid);
    assert.notEqual(record.pid, holderPid);
  } finally {
    fx.cleanup();
  }
});

test('exit still uncertain after SIGKILL keeps the record and launches nothing', async () => {
  const fx = makeFixture();
  try {
    // The mock service runs under a parent that never reaps it (the shell
    // execs `sleep`), so after SIGKILL it stays as a zombie: kill(pid, 0)
    // and ps keep reporting the original process, exactly like a process
    // stuck in uninterruptible sleep. Exit is genuinely uncertain.
    const holderScript = join(fx.base, 'holder.sh');
    const holderPidFile = join(fx.base, 'holder.pid');
    writeFileSync(holderScript, '#!/bin/sh\nnode "$1" &\necho $! > "$2"\nexec sleep 60\n', { mode: 0o755 });
    const parent = spawn('sh', [holderScript, fx.serverMock, holderPidFile], {
      env: { ...process.env, MOCK_SIGNAL_LOG: fx.signalLog, MOCK_IGNORE_SIGTERM: '1' },
      stdio: 'ignore',
    });
    track(parent.pid);
    assert.equal(await waitFor(() => existsSync(holderPidFile)), true, 'holder did not start');
    const holderPid = track(Number(readFileSync(holderPidFile, 'utf8').trim()));
    const identity = realStart(holderPid);
    writeRecord(fx, 'server', holderPid, identity);
    const before = readFileSync(fx.pidFile('server'), 'utf8');
    const result = runStart(fx, ['restart', 'server'], {
      MUXLIO_START_SIGTERM_TIMEOUT_MS: '400',
      MUXLIO_START_SIGKILL_TIMEOUT_MS: '400',
    });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /did not exit after SIGTERM and SIGKILL/);
    assert.match(result.stderr, /no replacement was started/);
    assert.deepEqual(signals(fx), [`SIGTERM ${holderPid}`], 'SIGTERM was delivered');
    assert.equal(existsSync(fx.spawnLog), false, 'no replacement launched');
    assert.equal(readFileSync(fx.pidFile('server'), 'utf8'), before, 'record kept');
  } finally {
    fx.cleanup();
  }
});

test('ui: normal restart works through the mocked build and service', async () => {
  const fx = makeFixture();
  try {
    installFakeNpm(fx);
    const env = { PATH: fx.mockbin + delimiter + process.env.PATH };
    assert.equal(runStart(fx, ['ui'], env).status, 0);
    const first = readRecord(fx, 'ui');
    track(first.pid);
    const result = runStart(fx, ['restart', 'ui'], env);
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(signals(fx), [`SIGTERM ${first.pid}`]);
    assert.equal(launches(fx).length, 2);
    const second = readRecord(fx, 'ui');
    track(second.pid);
    assert.notEqual(second.pid, first.pid);
    assert.equal(second.identity, realStart(second.pid));
  } finally {
    fx.cleanup();
  }
});

test('ui: mismatched live PID aborts restart with zero signals and zero launches', async () => {
  const fx = makeFixture();
  try {
    installFakeNpm(fx);
    const holderPid = await spawnHolder(fx, {});
    writeRecord(fx, 'ui', holderPid, 'Wed Jan 01 00:00:00 2020');
    const result = runStart(fx, ['restart', 'ui'], { PATH: fx.mockbin + delimiter + process.env.PATH });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /belongs to a different process|does not match/);
    assert.equal(isAlive(holderPid), true);
    assert.deepEqual(signals(fx), [], 'zero signals');
    assert.equal(existsSync(fx.spawnLog), false, 'zero launches');
  } finally {
    fx.cleanup();
  }
});


