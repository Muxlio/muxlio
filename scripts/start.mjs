import { spawn, spawnSync } from 'node:child_process';
import { mkdirSync, openSync, closeSync, readFileSync, writeFileSync, unlinkSync, rmdirSync } from 'node:fs';
import { homedir } from 'node:os';
import { dirname, resolve, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const repo = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const root = join(homedir(), '.muxlio');
const argv = process.argv.slice(2);
const restarting = argv[0] === 'restart';
if (restarting) argv.shift();
const [service = 'server', ...args] = argv;
if (!['server', 'ui'].includes(service)) {
  console.error('Usage: bash scripts/start.sh [restart] [server|ui] [options]');
  process.exit(2);
}
if (service === 'ui') {
  const build = spawnSync('npm', ['run', 'build', '--workspace', 'muxlio-ui'], { cwd: repo, stdio: 'inherit' });
  if (build.error) throw build.error;
  if (build.status !== 0) process.exit(build.status || 1);
}
mkdirSync(join(root, 'logs'), { recursive: true });
mkdirSync(join(root, 'data'), { recursive: true });
const pidPath = join(root, service + '.pid');
// The PID file stores the PID on line 1 and the OS process start identity
// (from `ps -o lstart=`) on line 2, so a saved PID is only ever signalled
// while it still belongs to the process that was launched. A PID-only file
// is a legacy record: a live PID in one cannot be verified.
// Shutdown grace periods default to 10s/2s and can be shortened via
// MUXLIO_START_SIGTERM_TIMEOUT_MS / MUXLIO_START_SIGKILL_TIMEOUT_MS.
function timeoutFromEnv(name, fallback) {
 const value = Number(process.env[name]);
 return Number.isSafeInteger(value) && value > 0 ? value : fallback;
}
const sigtermTimeoutMs = timeoutFromEnv('MUXLIO_START_SIGTERM_TIMEOUT_MS', 10000);
const sigkillTimeoutMs = timeoutFromEnv('MUXLIO_START_SIGKILL_TIMEOUT_MS', 2000);
function readProcessStart(pid) {
 const result = spawnSync('ps', ['-o', 'lstart=', '-p', String(pid)], { encoding: 'utf8' });
 if (result.error) throw result.error;
 const start = result.stdout ? result.stdout.trim() : '';
 if (result.status !== 0 || !start) {
  const error = new Error('ps could not read the start time of PID ' + pid + (result.stderr && result.stderr.trim() ? ': ' + result.stderr.trim() : ''));
  error.code = 'EPS';
  throw error;
 }
 return start;
}
function probeProcess(pid) {
 try { process.kill(pid, 0); } catch (error) {
  if (error.code === 'ESRCH') return { state: 'missing' };
  return { state: 'unverifiable', error };
 }
 try { return { state: 'alive', identity: readProcessStart(pid) }; }
 catch (error) { return { state: 'unverifiable', error }; }
}
function originalExited(pid, identity) {
 const probe = probeProcess(pid);
 return probe.state === 'missing' || (probe.state === 'alive' && probe.identity !== identity);
}
async function waitForExit(pid, identity, timeoutMs) {
 const start = Date.now();
 while (Date.now() - start < timeoutMs) {
  if (originalExited(pid, identity)) return true;
  await new Promise(resolve => setTimeout(resolve, 100));
 }
 return originalExited(pid, identity);
}
// Signal only while the PID still belongs to the original process. Returns
// false when the original has already exited (missing, or a different
// process now owns the PID); throws when the identity cannot be verified.
function signalOriginal(pid, identity, signal) {
 const probe = probeProcess(pid);
 if (probe.state === 'missing') return false;
 if (probe.state === 'unverifiable') throw new Error(service + ' startup aborted: the identity of PID ' + pid + ' could not be verified (' + probe.error.message + '); refusing to signal it. PID record kept: ' + pidPath);
 if (probe.identity !== identity) return false;
 try { process.kill(pid, signal); } catch (error) {
  if (error.code === 'ESRCH') return false;
  throw new Error(service + ' startup aborted: could not send ' + signal + ' to PID ' + pid + ' (' + error.message + '); refusing to proceed. PID record kept: ' + pidPath);
 }
 return true;
}
async function shutdownOriginal(pid, identity) {
 if (signalOriginal(pid, identity, 'SIGTERM') && !await waitForExit(pid, identity, sigtermTimeoutMs)) {
  if (signalOriginal(pid, identity, 'SIGKILL') && !await waitForExit(pid, identity, sigkillTimeoutMs)) {
   throw new Error(service + ' restart aborted: PID ' + pid + ' did not exit after SIGTERM and SIGKILL; its exit is uncertain, so no replacement was started. PID record kept: ' + pidPath);
  }
 }
}
const lockPath = pidPath + '.lock';
try { mkdirSync(lockPath); } catch (error) {
  console.error(error.code === 'EEXIST' ? service + ' startup is already in progress' : error.message);
  process.exit(1);
}
let log;
try {
  let pid;
  let recordedIdentity;
  try {
    const lines = readFileSync(pidPath, 'utf8').split('\n');
    pid = Number(lines[0].trim());
    recordedIdentity = lines[1] && lines[1].trim() ? lines[1].trim() : undefined;
  }
  catch (error) { if (error.code !== 'ENOENT') throw error; }
  if (Number.isSafeInteger(pid) && pid > 0) {
    const probe = probeProcess(pid);
    if (probe.state === 'missing') {
      unlinkSync(pidPath);
      pid = undefined;
    } else if (probe.state === 'unverifiable') {
      throw new Error(service + ' startup aborted: the identity of PID ' + pid + ' in ' + pidPath + ' could not be verified (' + probe.error.message + '); refusing to signal it or start a replacement. PID record kept.');
    } else if (!recordedIdentity) {
      throw new Error(service + ' startup aborted: PID record ' + pidPath + ' for live PID ' + pid + ' has no process start identity (legacy record); refusing to signal it or start a replacement. PID record kept.');
    } else if (probe.identity !== recordedIdentity) {
      throw new Error(service + ' startup aborted: PID ' + pid + ' now belongs to a different process (its start identity does not match ' + pidPath + '); refusing to signal it or start a replacement. PID record kept.');
    } else if (restarting) {
      await shutdownOriginal(pid, recordedIdentity);
      unlinkSync(pidPath);
      pid = undefined;
    } else {
      console.log(service + ' is already running (PID ' + pid + ')');
      process.exitCode = 0;
    }
  } else if (pid !== undefined) {
    throw new Error('Invalid PID file: ' + pidPath);
  }
  if (!pid) {
    log = openSync(join(root, 'logs', service + '.log'), 'a', 0o600);
    const command = service === 'server' ? join(repo, '.bin', 'muxlio') : process.execPath;
    const commandArgs = service === 'server' ? ['server', 'start', ...args] : [join(repo, 'muxlio-ui', 'dist', 'server.mjs'), ...args];
    const child = spawn(command, commandArgs, { cwd: repo, env: { ...process.env, ...(service === 'ui' ? { HOST: process.env.HOST || '127.0.0.1' } : {}) }, detached: true, stdio: ['ignore', log, log] });
    await new Promise((resolve, reject) => {
      child.once('error', reject);
      child.once('spawn', resolve);
    });
    // Save the PID and its OS process start identity together, under the
    // startup lock, so later runs can verify this PID still belongs to the
    // process that was launched before reporting it or signalling it.
    let startIdentity;
    try { startIdentity = readProcessStart(child.pid); } catch (error) { startIdentity = undefined; }
    writeFileSync(pidPath, String(child.pid) + '\n' + (startIdentity ? startIdentity + '\n' : ''), { mode: 0o600 });
    // Catch immediate startup failures, such as a port already being occupied.
    await new Promise(resolve => setTimeout(resolve, 300));
    if (child.exitCode !== null || child.signalCode !== null) {
      unlinkSync(pidPath);
      throw new Error(service + ' exited during startup; see ' + join(root, 'logs', service + '.log'));
    }
    child.unref();
    console.log(service + ' started (PID ' + child.pid + '); PID file: ' + pidPath);
  }
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
} finally {
  if (log !== undefined) closeSync(log);
  rmdirSync(lockPath);
}
