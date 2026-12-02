# Pi adapter behavior

The `agent/pi` executor is implemented in `main.go` with its contract in
`adapter.json`. It requires operator authorization with `allow: true`, trusted
native execution, and Pi **v1.0.0** RPC on the worker `PATH`.

## Operator configuration

Muxlio does not install Pi, register providers, copy `models.json`,
`settings.json`, credentials, extensions, MCP definitions, or model weights.
The adapter runs `pi` with a sanitized parent environment from the worker
(`executors.agent/pi.env`, `secretEnv`, and ambient process variables minus
muxlio-internal keys). Pi reads operator-owned state from the usual locations
(`~/.pi`, project `.pi` when trusted).

Worker configuration surfaced to Pi:

| Worker field | Role |
| --- | --- |
| `env` / `secretEnv` | Operator API keys and Pi-native environment controls |
| `executablePath` / `executableSha256` | Optional pinned `pi` binary (worker F12) |
| `sessionConfigRevision` | Opaque revision for durable sessions when enabled |
| `authorization` | Execution policy and optional explicit model allowlist |

## Task parameters

Optional workflow `params`:

| Field | Meaning |
| --- | --- |
| `provider` | Pi `--provider`; requires `model` |
| `model` | Pi `--model` |

Omitted `provider` and `model` keep the operator's Pi default. When either is
set, the executor's operator `authorization.allowedModels` must authorize the
selection using `provider/model` or bare `model` entries. Arbitrary URLs, paths,
shell substitutions, executable overrides (`program` / `args`), and unknown JSON
fields are rejected. Muxlio does not fall back to another provider after a denied
selection.

## Project trust and tools

Trusted operator policy with `workspaceWrite: true` passes Pi `--approve`, which
enables trust-gated project-local `.pi` settings, skills, and MCP entries the
operator has already approved. Otherwise Pi runs with `--no-approve`, ignoring
project-local overrides that require trust. Pi tools, extensions, compaction,
and context limits follow the operator's Pi configuration; Muxlio does not add
bridges or installers.

Invocation always includes `--offline` (no catalog refresh) and RPC mode. One-shot
requests add `--no-session` for an in-memory run. Session v2 requests store native
Pi session files under an operator-authorized directory (`MUXLIO_PI_SESSION_DIR`,
`PI_CODING_AGENT_SESSION_DIR`, or `~/.muxlio/pi-sessions` via `agentHome`)
outside per-attempt scratch. The adapter passes `--session-dir` and `--session-id`,
sends `get_state` before and after a settled prompt, and records configured model
identity in diagnostics when Pi reports it. A display `name` is evidence of
provider-reported labeling, not proof of weights.

## Limitations
- No token usage (`usage: false`).
- No mid-run cancel over RPC.
- Prompt or tool filtering is not an OS security boundary.

Setup for inference servers, hardware, or Pi dependencies is out of scope for
this document; consult Pi's own documentation for those concerns.