# Which adapter should I use?

--8<-- "snippets/root-context.md"

Muxlio runs workflow steps through **executor capabilities** (for example
`agent/codex` or `agent/a2a`). Each capability is implemented by an **adapter**
binary on the worker. Pick an adapter based on where the agent runs, how you
authenticate, and which protocol features you need.

This guide explains the three onboarding paths. **Configuration limits and
protocol details for ACP and A2A remain authoritative in the
[CLI and SDK reference — Run with real adapters](architecture/developer-reference.md#run-with-real-adapters).**
A2A recovery and polling are summarized under
[Recovery and limits](architecture/service-reference.md#recovery-and-limits) in the
service reference.

## Three ways to run an agent step

### Native CLI adapters (recommended when a provider CLI is installed)

Shipped executors: `agent/antigravity`, `agent/claude`, `agent/codex`,
`agent/cursor`, `agent/kiro`, opt-in `agent/pi`, and opt-in `decision-systemone`.

Each adapter runs that vendor's installed CLI in the attempt workspace. Setup is
the same as using the CLI directly: install it, sign in, and include the
capability in `capabilities` in `~/.muxlio/config.json` when you restrict
workers. Steps run **locally** on the
worker. Provider streaming and tool activity appear in Muxlio live logs when the
CLI emits them (`progress` capability). These adapters report **token usage** when
the provider supplies it; they do not treat context-window occupancy as consumed
tokens.

Use a native adapter when you want provider-specific behavior (models, tools,
billing) without implementing a protocol yourself.

`agent/pi` is shipped with releases but **not** enabled by `muxlio init`. Enable
it explicitly in `executors` with operator authorization and host execution
(`allow: true`). The adapter speaks Pi RPC over JSONL with
`progress` and `artifacts`; it requires trusted native execution and does not
install or download Pi.

Pi owns provider credentials, models, tools, extensions, MCP, compaction, and
context windows. Configure them with Pi's normal CLI and files; map secrets
through the worker's executor `env` / `secretEnv`. Optional workflow
`params.provider` and `params.model` forward to Pi's native selectors only when
listed in `authorization.allowedModels`. Otherwise the operator's default model
applies. With trusted policy and `workspaceWrite`, Pi may load approved
project-local `.pi` configuration; otherwise project overrides that require trust
are ignored (`--no-approve`). See `muxlio-adapters/cmd/agent-pi/SPEC.md` for the
executor-facing contract.

**Capability / version matrix (shipped manifest)**

| Surface | `agent/pi` |
| --- | --- |
| Protocol | Pi RPC JSONL with runner `1.0.0`, `1.7.0`, or `1.9.1` |
| Setup | Opt-in `executors.agent/pi.allow: true`; operator provides `pi` and configuration |
| `artifacts`, `progress`, `usage` | Supported |
| `session` | Supported (persistent Pi files under operator session dir) |
| `cancel`, `remoteTask`, `typedResult` | Unsupported (explicit errors) |
| Accounting | Canonical tokens when Pi reports usage; cost unknown |
| Probe | Checks the binary, version, bounded local JSON syntax, and session path permissions. Effective configuration and provider/model availability remain unverified. |
| Availability | The qualified Pi v1.0.0 missing-credential rejection can block a worker's default Pi binding. Quota classification is unavailable. |

For persistent sessions, give the worker persistent state via `PI_CODING_AGENT_SESSION_DIR`, `MUXLIO_PI_SESSION_DIR`, or its persistent home. Set `sessionConfigRevision` when changing the operator configuration used by existing sessions.

In an ordinary SDK workflow's `build` callback, an execute step can use the operator's default Pi configuration:

```ts
const writeNote = task({
  executor: 'agent/pi',
  task: 'Write a short status note to the declared note file.',
  outputs: { note: { mime: 'text/plain', path: 'note.txt' } },
});
const result = step('write-note', writeNote, {});
return { note: result.note };
```

From `muxlio-core`, run `MUXLIO_PI_REAL=1 go test -v ./tests/integration -run '^TestPiRealConformance$' -count=1` to probe the operator's runner through the Muxlio worker. Add `MUXLIO_PI_REAL_GENERATE=1` to verify a live response and declared file.

### System One decision executor (`decision-systemone`)

Shipped opt-in executor for a **single** text-only System One decision POST per
attempt. The operator configures provider, endpoint, model, and credentials on
the worker (`executors.decision-systemone.env`, `secretEnv`, and ambient
variables). Muxlio does not install models, fetch API keys, or call cloud
services unless the worker is explicitly allowed and configured.

Enable with `executors.decision-systemone.allow: true`, restricted
`authorization` (network `allowed`, isolation `native`, `allowedModels` listing
every model the workflow may request), and the `DECISION_*` environment
variables documented in `muxlio-adapters/decision/README.md`. `muxlio init` does
**not** add this capability to `capabilities` or create an executor policy.

`any`, `agent/any`, and other agent selectors never pick `decision-systemone`.
Pin the executor on decision nodes. Provider in task `params` must match
`DECISION_PROVIDER`; mismatch is rejected before any outbound request.

| Surface | `decision-systemone` |
| --- | --- |
| Protocol | One-shot System One JSON over HTTP(S) |
| Setup | Opt-in `allow: true`; operator endpoint and model configuration |
| `usage` | Supported when the provider returns usage |
| `session`, `cancel`, `remoteTask`, `artifacts` | Unsupported |
| Probe | Validates operator configuration and credential availability; does not run inference or install models |
| Accounting | Canonical tokens when reported; otherwise unavailable |

Authoring helpers and runnable examples (command, decision, agent, concurrent
map, branch routing) live under
[`examples/systemone/`](https://github.com/Muxlio/muxlio/tree/main/examples/systemone).
Compile and dry-run without live inference:

```sh
npm run build
muxlio test examples/systemone/tev1-trio.workflow.ts \
  --input examples/systemone/tev1-trio.input.json \
  --fake-config examples/systemone/tev1-trio.fake.json --json
```

Operator setup (Ollama on `127.0.0.1:11434`, TypeSafe/OpenRouter bearer secrets,
curl smoke test, doctor/preflight) is documented in
[`examples/systemone/README.md`](https://github.com/Muxlio/muxlio/tree/main/examples/systemone/README.md).

### Generic local agents — Agent Client Protocol (ACP)

Executor: `agent/acp`.

Runs any **ACP protocol version 1** agent over stdio (`program` + `args` in task
params). The agent must speak JSON-RPC on stdin/stdout. This path is for
**local** agents you build or install separately (placeholders such as
`/absolute/path/to/acp-compatible-agent` in examples).

Setup highlights:

- **Executable and args** — passed directly; no shell.
- **Host authorization** — `executors.agent/acp.allow: true` in worker config
  (`requiresHostExecution`).
- **Authentication** — configure the agent's credentials in the executor
  environment; authenticate the agent **before** running workflows (Muxlio does
  not invent ACP login commands).

ACP negotiates **protocol v1** only. Permission prompts, durable sessions,
session loading, client FS/terminal services, remote tasks, and native typed
generation are **unsupported** even if the agent advertises them. Token usage is
**unavailable**; context-window or cost hints from the agent are not token
totals.

### Remote agents — Agent2Agent (A2A)

Executor: `agent/a2a`.

Talks to a **remote** agent over HTTP using **A2A 0.3.0** JSON-RPC. The worker
submits work and can exit while the remote task continues (**remote task**
capability). Durable workflows should set `retry.effect` to `reconcilable` (or
`reconcile`) and `requiredCapabilities: { remoteTask: "1" }` so polls and
reconciliation use the remote task identity without resubmitting.

Setup highlights:

- **Agent Card** — discovered at `/.well-known/agent-card.json` from `params.url`
  (optional `cardUrl` on the same origin).
- **Bearer secret** — map `A2A_TOKEN` through the worker
  [shared request secret](architecture/execution-security.md) mechanism, not workflow
  parameters or URLs.
- **Remote capabilities** — the card must expose a compatible JSON-RPC interface;
  `stream: true` requires advertised streaming.
- **Cancellation** — local cancel stops the adapter process; it does **not**
  cancel remote work.

Submissions without a task ID stay **inconclusive** on reconcile. The adapter does
not advertise **idempotency keys** (A2A message IDs are not deduplication
guarantees). Token usage is **unavailable**.

## Capability comparison (bundled adapters)

Values below come from shipped `adapter.json` manifests and adapter behavior as
of this release. **Unsupported** means the capability flag is absent or false and
the adapter must not emulate it. **Unavailable** for accounting means usage/cost is
not reported (missing usage stays nil; reported zero is zero).

| Capability | Native CLI (`agent/claude`, `codex`, `cursor`, `kiro`, `antigravity`) | `agent/acp` | `agent/a2a` | `command` |
| --- | --- | --- | --- | --- |
| Protocol | Provider CLI (no single protocol version) | [ACP v1](https://agentclientprotocol.com/protocol/v1/initialization) | [A2A 0.3.0 JSON-RPC](https://a2a-protocol.org/v0.3.0/specification/) | Child process argv |
| Setup / auth | Install + sign in to vendor CLI; optional `agentHome` | `allow: true`, agent env + out-of-band agent login | `A2A_TOKEN` bearer secret, HTTPS (loopback HTTP allowed) | `allow: true` for host execution |
| Execution locality | Local worker | Local stdio child | Remote HTTP agent | Local child process |
| Artifacts / outputs | Yes (`artifacts`) | Yes | Yes (bounded; no URI fetch) | Yes |
| Live progress / streaming | Yes (`progress`); provider-dependent | Yes (session updates in logs) | Yes (`progress`); optional `stream: true` + resubscribe | Yes (command output previews) |
| Mid-run cancel | No (`cancel` not advertised) | Yes (`session/cancel`) | No remote cancel; local stop only | Yes (signal child) |
| Durable sessions | Yes (`session` v2 on `agent/codex`, `agent/claude`, and opt-in `agent/pi`); No on `cursor`, `kiro`, `antigravity` | Yes (`session`; resume via ACP `session/load`) | No | No |
| Interactive permissions | Provider-defined | Denied explicitly | N/A (remote agent) | N/A |
| Remote task handoff | No | No | Yes (`remoteTask`) | No |
| Reconcile / idempotency | No reconcile; no `idempotencyKey` | No | Reconcile yes; idempotency keys **not** advertised | No |
| Token / credit / cost reporting | Canonical `accounting` when the provider reports consumption | Token counts from the prompt-result `usage` object (`usage` capability); cost/credit delta only with a pre-prompt baseline | Unavailable | Unknown unless explicitly reported |
| Host execution gate | No | Required | No | Required |

For persistent sessions, set an opaque `sessionConfigRevision` in the worker's
executor configuration when the executor uses secret handles. Increment the
revision when changing the provider principal, default model, or effective
provider configuration. The worker uses the revision to reject a resume after
the configuration changes.

!!! note "Do not expect full protocol coverage"
    ACP and A2A adapters implement the subsets documented in
    [Run with real adapters](architecture/developer-reference.md#run-with-real-adapters).
    Unsupported card extensions, auth modes, input modes, or protocol versions fail
    closed at invocation.

## Minimal examples

Compile and dry-run without live agents using the fake executor (same pattern as
other `examples/` workflows):

```sh
npm run build
muxlio check examples/acp.workflow.ts --json
muxlio check examples/a2a.workflow.ts --json
muxlio test examples/acp.workflow.ts --input examples/acp.input.json \
  --fake-config examples/acp.fake.json --json
muxlio test examples/a2a.workflow.ts --input examples/a2a.input.json \
  --fake-config examples/a2a.fake.json --json
```

### ACP — local stdio agent

Workflow: [`examples/acp.workflow.ts`](https://github.com/Muxlio/muxlio/tree/main/examples/acp.workflow.ts).

1. Build or install an ACP v1-compatible agent binary.
2. In `~/.muxlio/config.json`:

```json
{
  "executors": {
    "agent/acp": {
      "allow": true,
      "env": {
        "MUXLIO_ACP_PROGRAM": "/absolute/path/to/acp-compatible-agent"
      }
    }
  }
}
```

3. Authenticate the agent using its own instructions, then run:

```sh
muxlio run examples/acp.workflow.ts examples/acp.input.json \
  --server http://127.0.0.1:7600 --json
```

Replace `params.program` in the workflow or rely on `MUXLIO_ACP_PROGRAM` for the
default executable used by the probe.

### A2A — remote Agent Card

Workflow: [`examples/a2a.workflow.ts`](https://github.com/Muxlio/muxlio/tree/main/examples/a2a.workflow.ts).

1. Deploy or select an A2A 0.3.0 agent with `remoteTask` support on the card.
2. Configure a worker secret handle that resolves to `A2A_TOKEN` (see
   [execution security → secret handles](architecture/execution-security.md)). For example, map
   the handle to the name of an environment variable that contains your token:

```json
{
  "executors": {
    "agent/a2a": {
      "secretEnv": { "a2a-production": "A2A_TOKEN" }
    }
  }
}
```

   The example workflow declares `secretRefs` and allows that secret name; the
   token value never belongs in the workflow or its input file.
3. Set `params.url` to the agent origin (placeholder `https://agent.example` in
   the example). The adapter discovers the Agent Card at
   `/.well-known/agent-card.json`; the card must advertise A2A 0.3.0 and a
   compatible JSON-RPC endpoint.
4. Run through the service so reconcile and polling apply. Muxlio polls by the
   durable remote task identity. Local cancellation stops its adapter process
   but leaves remote work running:

```sh
muxlio run examples/a2a.workflow.ts examples/a2a.input.json \
  --server http://127.0.0.1:7600 --json
```

For ambiguous remote outcomes, see
[Recovery and limits](architecture/service-reference.md#recovery-and-limits) and
[Run with real adapters — agent/a2a](architecture/developer-reference.md#run-with-real-adapters).

## Where the worker runs

Adapter choice is separate from **where the worker process runs** and from
**per-attempt isolation** on that worker.

| Placement | Typical use | Read next |
| --- | --- | --- |
| Host `local` worker (`muxlio service start`) | Default install; native CLIs use operator login on the machine | [Service Guide](service.md) |
| Outbound remote worker | Coordinator on one host, execution on another | [Worker protocol](architecture/worker-protocol.md) |
| Worker inside [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/) (`sbx`) | Private Git clone, Docker-managed agent credentials, coordinator on host loopback | [Docker Sandbox walkthrough](docker-sandbox.md), [Docker Sandboxes and Muxlio workers](architecture/execution-security.md#docker-sandboxes-sbx-and-muxlio-workers) |
| `params.isolation` with `bwrap` / `oci` / `docker-vm` | Enforced boundaries for a **single attempt** on a worker that advertises backends | [Per-attempt isolation](architecture/execution-security.md#per-attempt-isolation-backends) |

Native CLI adapters still invoke the vendor CLI on the **worker**; they do not by
themselves move execution to a vendor cloud unless that CLI does. Secret handles,
scoped API tokens, and executor `authorization` policies apply in every placement.
See [Execution security](architecture/execution-security.md).

## Providing a compatible agent

| Path | You provide |
| --- | --- |
| Native CLI | Vendor CLI on PATH or in `agentHome`, already authenticated |
| ACP | Executable implementing ACP v1 initialize → `session/new` → prompt → declared output files under paths Muxlio passes |
| A2A | HTTPS (or loopback) origin with valid Agent Card, JSON-RPC task API, artifacts named for output ports; bearer auth if required |

Conformance fixtures in `muxlio-adapters/tests/conformance/` exercise ACP and A2A
adapters without paid external services.

## Documentation site (GitHub Pages)

Published docs: **https://muxlio.github.io/muxlio/**

- Build: `pip install -r .github/requirements-docs.txt && mkdocs build --strict`
- Deploy: `.github/workflows/docs.yml` on pushes to `main` (docs paths only).
  Pull requests **build and upload a preview artifact**; they do **not** deploy.
- **Repository setting (one-time):** GitHub → Settings → Pages → **Build and
  deployment → Source: GitHub Actions** (not a branch). No extra permissions are
  required beyond the workflow's scoped `pages: write` on deploy jobs.
