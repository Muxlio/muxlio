#!/usr/bin/env bash
# Verify a built prefix from a temporary copy, with no checkout at runtime.
# Usage: scripts/verify-install.sh /absolute/path/to/installed/prefix
#
# Optional environment:
#   MUXLIO_EXPECTED_VERSION - exact product version the installed binaries
#                             must report. When unset, the version is read
#                             from the prefix's own `version` file if present.
#
# The prefix is copied into a fresh temporary directory whose path contains
# spaces (proving relocation), with a clean HOME and no ambient MUXLIO_*
# variables. All traffic is loopback-only on an ephemeral port; the only
# executors are deterministic fixtures written by this script.
set -euo pipefail

source="${1:?Usage: scripts/verify-install.sh /absolute/path/to/installed/prefix}"
source="$(cd -- "$source" && pwd)"

tmp="$(mktemp -d -t muxlio-install-test-XXXXXX)"
trap 'rm -rf "$tmp"' EXIT

# A spaced path proves the installed tree does not embed its build prefix.
prefix="$tmp/installed product"
runtime="$tmp/runtime"
workspace="$tmp/workspace"
home="$tmp/home"
mkdir -p "$workspace" "$home"
printf '%s\n' 'authorized workspace' > "$workspace/acceptance-source.txt"

cp -r "$source/." "$prefix"

# Capture the expected version before stripping ambient MUXLIO_* variables.
expected_version="${MUXLIO_EXPECTED_VERSION:-}"

# Strip any ambient MUXLIO_ env vars so this test uses its own isolated state.
while IFS='=' read -r key _; do
  case "$key" in MUXLIO_*) unset "$key" ;; esac
done < <(env)
export HOME="$home"
export XDG_CONFIG_HOME="$home/.config"
mkdir -p "$XDG_CONFIG_HOME"

# Exact candidate version, wherever the product exposes it.
if [ -z "$expected_version" ] && [ -f "$prefix/version" ]; then
  expected_version="$(head -n 1 "$prefix/version" | tr -d ' \r')"
fi
if [ -n "$expected_version" ]; then
  actual_cli_version="$("$prefix/bin/muxlio" version)"
  if [ "$actual_cli_version" != "muxlio $expected_version (Plan IR v1.0)" ]; then
    echo "CLI version mismatch: expected 'muxlio $expected_version (Plan IR v1.0)', got '$actual_cli_version'" >&2
    exit 1
  fi
  actual_mcp_version="$("$prefix/bin/muxlio-mcp" --version)"
  if [ "$actual_mcp_version" != "$expected_version" ]; then
    echo "MCP version mismatch: expected '$expected_version', got '$actual_mcp_version'" >&2
    exit 1
  fi
  ui_version="$(tr -d ' \r\n' < "$prefix/share/muxlio/ui/dist/version")"
  if [ "$ui_version" != "$expected_version" ]; then
    echo "UI version mismatch: expected '$expected_version', got '$ui_version'" >&2
    exit 1
  fi
fi

# Compile a multi-file TypeScript workflow in a directory with no npm setup.
cat > "$workspace/value.ts" <<'EOF'
export const name: string = "bundled compiler";
EOF
cat > "$workspace/workflow.ts" <<'EOF'
import { defineWorkflow } from "@muxlio/sdk";
import { name } from "./value.js";

export default defineWorkflow({
  name,
  build(g) {
    g.output({ message: { expr: g.literal("hello") } });
  },
});
EOF
(cd "$workspace" && "$prefix/bin/muxlio" build workflow.ts --out "$tmp/compiled.json")

# The workspace has no npm setup: compilation must use only the bundled SDK
# and compiler shipped in the prefix (relative import included above).
if [ -e "$workspace/package.json" ] || [ -e "$workspace/package-lock.json" ] || [ -e "$workspace/node_modules" ]; then
  echo "bundled-compiler smoke test unexpectedly created npm project files in the workspace" >&2
  exit 1
fi

# The platform-specific esbuild binary bundled for tsx must be the one for
# this host and must execute.
host_os="$(uname -s | tr '[:upper:]' '[:lower:]')"
host_arch_raw="$(uname -m)"
case "$host_arch_raw" in
  x86_64) host_arch="amd64"; esbuild_arch="x64" ;;
  arm64|aarch64) host_arch="arm64"; esbuild_arch="arm64" ;;
  *) echo "unsupported host architecture: $host_arch_raw" >&2; exit 1 ;;
esac
esbuild_bin="$prefix/share/muxlio/compiler/node_modules/@esbuild/${host_os}-${esbuild_arch}/bin/esbuild"
if [ ! -x "$esbuild_bin" ]; then
  echo "bundled esbuild binary for ${host_os}/${host_arch} missing or not executable: $esbuild_bin" >&2
  exit 1
fi
esbuild_version="$("$esbuild_bin" --version 2>/dev/null || true)"
if [ -z "$esbuild_version" ]; then
  echo "bundled esbuild binary for ${host_os}/${host_arch} did not run" >&2
  exit 1
fi
for wrong_arch in arm64 x64; do
  wrong_dir="$prefix/share/muxlio/compiler/node_modules/@esbuild/${host_os}-${wrong_arch}"
  if [ "$wrong_arch" != "$esbuild_arch" ] && [ -e "$wrong_dir" ]; then
    echo "unexpected esbuild package for the wrong architecture: $wrong_dir" >&2
    exit 1
  fi
done

# JSON authoring path: shipped templates match the CLI output, and both a
# template and the compiled plan pass check; the compiled plan also passes
# the fake-executor test command with no network or credentials.
"$prefix/bin/muxlio" template echo > "$workspace/template-echo.json"
if ! diff -q "$prefix/share/muxlio/templates/echo.json" "$workspace/template-echo.json" >/dev/null; then
  echo "muxlio template echo does not match the shipped echo.json template" >&2
  exit 1
fi
"$prefix/bin/muxlio" template task > "$workspace/template-task.json"
if ! diff -q "$prefix/share/muxlio/templates/task.json" "$workspace/template-task.json" >/dev/null; then
  echo "muxlio template task does not match the shipped task.json template" >&2
  exit 1
fi
"$prefix/bin/muxlio" check "$workspace/template-echo.json" >/dev/null
"$prefix/bin/muxlio" check "$workspace/template-task.json" >/dev/null
"$prefix/bin/muxlio" check "$tmp/compiled.json" >/dev/null
printf '{}' > "$workspace/input.json"
"$prefix/bin/muxlio" test "$tmp/compiled.json" --input "$workspace/input.json" --json > "$tmp/test-result.json"
node -e '
  const r = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
  if (r.test !== "passed" || r.state !== "succeeded" || r.output !== "hello") {
    console.error("bundled test command failed:", JSON.stringify(r));
    process.exit(1);
  }
' "$tmp/test-result.json"

# Write the fake-echo adapter. A fake-slow adapter is written later, in the
# interrupted-execution phase, where its plan declares the effect
# reconcilable so an unknown outcome must stay blocked for reconciliation
# instead of being redispatched.
adapter="$prefix/libexec/muxlio/adapters/fake-echo"
cat > "$adapter" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "--muxlio-probe" ]; then
  printf '%s' '{"ready":true,"checks":[{"name":"binary","passed":true}]}'
  exit 0
fi
cat > request.json
sleep 0.2
printf '%s' '{"outputs":{"result":"installed result"}}'
EOF
chmod 700 "$adapter"
printf '%s\n' '{"manifestVersion":"1","contractVersion":"1","executor":"fake/echo","probeVersion":"1"}' > "$adapter.json"

# Pick a free port
port="$(node -e 'const s = require("node:net").createServer().listen(0, "127.0.0.1", () => { console.log(s.address().port); s.close(); });')"
base="http://127.0.0.1:${port}"
binary="$prefix/bin/muxlio"
config_path="$tmp/config.json"
log="$tmp/service.log"

# Bound every loopback HTTP request as well as the surrounding poll loops. A
# stalled local handler must not turn a bounded smoke check into an unbounded
# wait.
curl() {
  command curl --max-time 3 "$@"
}

# Always stop the detached service, including after a failed assertion.
cleanup() {
  "$binary" service stop --config "$config_path" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

json_field() {
  local key="$1"
  node -e "let d='';process.stdin.on('data',c=>d+=c);process.stdin.on('end',()=>{const obj=JSON.parse(d);const v=obj['$key'];console.log(typeof v==='object'?JSON.stringify(v):v);})"
}

write_config() {
  local caps="$1"
  printf '{"runtimeDir":"%s","workspace":"%s","addr":"127.0.0.1:%s","capabilities":[%s]}' \
    "$runtime" "$workspace" "$port" "$caps" > "$config_path"
}

# Strip any ambient MUXLIO_ env vars so this test uses its own isolated state.
while IFS='=' read -r key _; do
  case "$key" in MUXLIO_*) unset "$key" ;; esac
done < <(env)
export MUXLIO_CONFIG="$config_path"

start_service() {
  write_config "$1"
  > "$log"
  "$binary" service start --config "$config_path" >> "$log" 2>&1
  # Wait up to 5 s for /healthz
  local i=0
  while [ "$i" -lt 200 ]; do
    if curl -sf "$base/healthz" -o /dev/null 2>/dev/null; then
      return
    fi
    sleep 0.025
    i=$((i + 1))
  done
  echo "service did not become healthy" >&2
  cat "$log" >&2
  exit 1
}

stop_service() {
  "$binary" service stop --config "$config_path" >> "$log" 2>&1
  local i=0
  while [ -f "$runtime/service.pid" ]; do
    sleep 0.1
    i=$((i + 1))
    if [ "$i" -gt 150 ]; then
      echo "service did not stop in time" >&2
      exit 1
    fi
  done
  if [ -f "$runtime/service.pid" ]; then
    echo "service.pid still exists after stop" >&2
    exit 1
  fi
}

cli() {
  local action="$1"
  shift
  "$binary" "$action" --server "$base" "$@"
}

# ── Phase 1: start with a capability the plan doesn't need ──────────────────
start_service '"fake/other"'

# UI present
body="$(curl -sf "$base/" 2>/dev/null)"
case "$body" in
  *"Durable agent workflows"*) ;;
  *) echo "installed UI missing" >&2; exit 1 ;;
esac

# Runs API accessible unauthenticated
status="$(curl -o /dev/null -sw '%{http_code}' "$base/v1/runs")"
if [ "$status" != "200" ]; then
  echo "runs API returned $status, expected 200" >&2; exit 1
fi

# Exercise the packaged stdio MCP server against only the loopback coordinator.
# initialize is the protocol handshake; server_health proves tool dispatch and
# response decoding work from the relocated installed binary.
node - "$prefix/bin/muxlio-mcp" "$base" <<'NODE'
const { spawnSync } = require('node:child_process');
const [binary, server] = process.argv.slice(2);
const requests = [
  { jsonrpc: '2.0', id: 1, method: 'initialize', params: {
    protocolVersion: '2025-11-25', capabilities: {},
    clientInfo: { name: 'muxlio-release-acceptance', version: '1' },
  } },
  { jsonrpc: '2.0', id: 2, method: 'tools/call', params: {
    name: 'server_health', arguments: {},
  } },
];
const run = spawnSync(binary, ['--server', server], {
  input: requests.map(r => JSON.stringify(r)).join('\n') + '\n',
  encoding: 'utf8', timeout: 5000,
});
if (run.error || run.status !== 0) {
  console.error('MCP fixture failed:', run.error || run.stderr || run.status);
  process.exit(1);
}
const responses = run.stdout.trim().split(/\r?\n/).map(line => JSON.parse(line));
if (responses.length !== requests.length || responses.some(r => r.error || !r.result)) {
  console.error('MCP handshake/tool invocation failed:', run.stdout);
  process.exit(1);
}
if (!responses[0].result.protocolVersion || responses[1].result.isError === true) {
  console.error('MCP handshake/tool response invalid:', run.stdout);
  process.exit(1);
}
NODE

# Write plan + input
plan_path="$tmp/plan.json"
input_path="$tmp/input.json"
cat > "$plan_path" <<'EOF'
{
  "irVersion": "1.0",
  "name": "queued installed task",
  "root": "root",
  "subgraphs": {
    "root": {
      "nodes": [
        {"id": "work", "kind": "execute", "executor": "fake/echo", "outputs": {"result": {}}}
      ]
    }
  }
}
EOF
printf '{}' > "$input_path"

run_id="$(cli submit "$plan_path" "$input_path" | json_field runId)"

# Submission client has exited. No capable worker yet — run should still be running.
sleep 0.25
state="$(cli status "$run_id" | json_field state)"
if [ "$state" != "running" ]; then
  echo "expected state=running after submit with no capable worker, got: $state" >&2; exit 1
fi

stop_service

# ── Phase 2: restart with matching capability ────────────────────────────────
start_service '"fake/echo"'

i=0
while [ "$i" -lt 150 ]; do
  result="$(cli status "$run_id")"
  state="$(printf '%s' "$result" | json_field state)"
  if [ "$state" = "succeeded" ]; then break; fi
  if [ "$state" = "failed" ]; then
    echo "run failed: $result" >&2; exit 1
  fi
  sleep 0.1
  i=$((i + 1))
done
if [ "$state" != "succeeded" ]; then
  echo "run did not succeed: $result" >&2; exit 1
fi

output="$(printf '%s' "$result" | json_field output)"
if [ "$output" != "installed result" ]; then
  echo "unexpected output: $output" >&2; exit 1
fi

# Exactly one execution request on disk
requests="$(find "$runtime/runs" -name "request.json" -path "*/execution-*" 2>/dev/null | wc -l | tr -d ' ')"
if [ "$requests" != "1" ]; then
  echo "expected 1 execution request, found $requests" >&2; exit 1
fi
req_file="$(find "$runtime/runs" -name "request.json" -path "*/execution-*" | head -1)"
req_workspace="$(node -e "console.log(JSON.parse(require('fs').readFileSync(process.argv[1],'utf8')).workspace)" "$req_file")"
if [ "$(cat "$req_workspace/acceptance-source.txt")" != 'authorized workspace' ]; then
  echo "request workspace snapshot did not contain the authorized source" >&2; exit 1
fi

stop_service

# ── Phase 3: result persists across a second restart ────────────────────────
start_service '"fake/echo"'

output2="$(cli status "$run_id" | json_field output)"
if [ "$output2" != "installed result" ]; then
  echo "persisted output mismatch after restart: $output2" >&2; exit 1
fi

stop_service

# ── Phase 4: a due schedule fires and its run succeeds ─────────────────────────
start_service '"fake/echo"'

printf '%s' '{"workflowId":"acceptance-scheduled","plan":{"irVersion":"1.0","name":"scheduled installed task","root":"root","subgraphs":{"root":{"nodes":[{"id":"work","kind":"execute","executor":"fake/echo","outputs":{"result":{}}}]}}}}' \
  | curl -sf -X POST "$base/v1/workflows" -H 'Content-Type: application/json' -d @- > "$tmp/workflow.json"
digest="$(json_field currentDigest < "$tmp/workflow.json")"
if [ -z "$digest" ]; then
  echo "workflow registration returned no currentDigest: $(cat "$tmp/workflow.json")" >&2; exit 1
fi
past_start="$(node -e 'console.log(new Date(Date.now() - 60000).toISOString())')"
printf '{"id":"acceptance-once","workflowDigest":"%s","input":{},"kind":"once","startAt":"%s","overlap":"allow","maxCatchUp":1}' \
  "$digest" "$past_start" > "$tmp/schedule.json"
curl -sf -X POST "$base/v1/schedules" -H 'Content-Type: application/json' -d @"$tmp/schedule.json" > "$tmp/schedule-created.json"

sched_run=""
fires=""
i=0
while [ "$i" -lt 150 ]; do
  fires="$(curl -sf "$base/v1/schedules/acceptance-once/fires" 2>/dev/null || true)"
  sched_run="$(printf '%s' "$fires" | node -e 'let d="";process.stdin.on("data",c=>d+=c);process.stdin.on("end",()=>{try{const o=JSON.parse(d);const arr=Array.isArray(o)?o:(o.fires||o.items||[]);const f=arr.find(x=>x.runId||x.runID);process.stdout.write(f?(f.runId||f.runID):"");}catch(e){process.stdout.write("");}});')"
  if [ -n "$sched_run" ]; then break; fi
  sleep 0.1
  i=$((i + 1))
done
if [ -z "$sched_run" ]; then
  echo "schedule did not fire within 15s; fires: $fires" >&2; exit 1
fi

i=0
state=""
while [ "$i" -lt 150 ]; do
  result="$(cli status "$sched_run")"
  state="$(printf '%s' "$result" | json_field state)"
  if [ "$state" = "succeeded" ]; then break; fi
  if [ "$state" = "failed" ]; then
    echo "scheduled run failed: $result" >&2; exit 1
  fi
  sleep 0.1
  i=$((i + 1))
done
if [ "$state" != "succeeded" ]; then
  echo "scheduled run did not succeed: $result" >&2; exit 1
fi
if [ "$(printf '%s' "$result" | json_field output)" != "installed result" ]; then
  echo "scheduled run output mismatch: $result" >&2; exit 1
fi
if [ "$(printf '%s' "$result" | json_field originLabel)" != "schedule:acceptance-once" ]; then
  echo "scheduled run origin mismatch: $result" >&2; exit 1
fi

stop_service

# ── Phase 5: interrupting a reconcilable execution stays blocked ─────────────
# fake/slow records that it started, then sleeps well past any shutdown grace
# period. Its plan declares retry.effect=reconcilable, so the interrupted
# attempt has an unknown outcome: after restart it must durably require
# manual reconciliation and must never be redispatched. (This asserts nothing
# about exactly-once external side effects, which no orchestrator can promise
# for an interrupted external execution.)
adapter_slow="$prefix/libexec/muxlio/adapters/fake-slow"
cat > "$adapter_slow" <<EOF
#!/bin/sh
if [ "\${1:-}" = "--muxlio-probe" ]; then
  printf '%s' '{"ready":true,"checks":[{"name":"binary","passed":true}]}'
  exit 0
fi
cat > request.json
touch "$tmp/slow-started"
sleep 30
printf '%s' '{"outputs":{"result":"slow result"}}'
EOF
chmod 700 "$adapter_slow"
printf '%s\n' '{"manifestVersion":"1","contractVersion":"1","executor":"fake/slow","probeVersion":"1"}' > "$adapter_slow.json"

assert_slow_blocked() {
  local st="$1"
  case "$st" in
    *"manual reconciliation required"*) ;;
    *) echo "interrupted run is not blocked for reconciliation: $st" >&2; exit 1 ;;
  esac
  if [ "$(printf '%s' "$st" | json_field state)" != "failed" ]; then
    echo "interrupted run should be failed/blocked, got: $st" >&2; exit 1
  fi
  local n
  n="$(find "$runtime/runs/$slow_run_id" -name "request.json" -path "*/execution-*" 2>/dev/null | wc -l | tr -d ' ')"
  if [ "$n" != "1" ]; then
    echo "interrupted run was redispatched: expected 1 execution request, found $n" >&2; exit 1
  fi
}

start_service '"fake/slow"'
cat > "$tmp/slow-plan.json" <<'EOF'
{
  "irVersion": "1.0",
  "name": "interrupted installed task",
  "root": "root",
  "subgraphs": {
    "root": {
      "nodes": [
        {"id": "work", "kind": "execute", "executor": "fake/slow", "retry": {"effect": "reconcilable"}, "outputs": {"result": {}}}
      ]
    }
  }
}
EOF
slow_run_id="$(cli submit "$tmp/slow-plan.json" "$input_path" | json_field runId)"

i=0
while [ "$i" -lt 100 ]; do
  if [ -f "$tmp/slow-started" ]; then break; fi
  sleep 0.1
  i=$((i + 1))
done
if [ ! -f "$tmp/slow-started" ]; then
  echo "fake/slow adapter never started" >&2; exit 1
fi
if [ "$(cli status "$slow_run_id" | json_field state)" != "running" ]; then
  echo "interrupted run was not running mid-flight" >&2; exit 1
fi

# Interrupt mid-flight, then restart: the run must come back blocked for
# reconciliation, not redispatched.
stop_service
start_service '"fake/slow"'
blocked=0
i=0
while [ "$i" -lt 150 ]; do
  slow_status="$(cli status "$slow_run_id")"
  case "$slow_status" in
    *"manual reconciliation required"*) blocked=1; break ;;
  esac
  sleep 0.1
  i=$((i + 1))
done
if [ "$blocked" != 1 ]; then
  echo "interrupted run did not require reconciliation after restart: $slow_status" >&2; exit 1
fi
sleep 2
assert_slow_blocked "$slow_status"
stop_service

# The block is durable: another restart still shows the same reconciling
# state and still exactly one dispatch.
start_service '"fake/slow"'
assert_slow_blocked "$(cli status "$slow_run_id")"
stop_service

echo "Installed-prefix lifecycle, MCP handshake/tool call, unauthenticated submit/status, queued restart recovery, scheduled run firing, interrupted-run reconciliation block, explicit workspace and persisted result passed"
