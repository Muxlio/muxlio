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

## Accounting

The adapter reports Pi usage in canonical attempt snapshots. It compares live
session statistics before the prompt and after settlement, with an observed
empty baseline for ephemeral sessions. Pi v1.0.0 aggregates the append-only
session entries, including inactive branches, retries omitted from model
context, compaction, branch summaries and tracked tool usage. It reports cache
reads and writes separately from uncached input. Muxlio adds these three
components to produce inclusive input. Reasoning is a subset of output and is
available only where Pi supplies the split. Context-window occupancy is
excluded from consumption.

Assistant responses with provider response IDs, tool results with call IDs,
and matched compaction results can contribute interim readings. The final
delta contributes a componentwise remainder only when those observations
can be reconciled with the same session's statistics. Usage in that remainder
has no per-call attribution. Confirmed interim readings survive failures and
missing stats. Coverage is partial when readings exist because Pi can omit
usage and may supply provider-specific estimates. The readings are exact
transformations of the reported counters and do not establish provider metering.

Pinned source: [usage type](https://github.com/earendil-works/pi/blob/v1.0.0/packages/ai/src/types.ts#L402),
[usage accumulator](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/src/core/usage-totals.ts#L20),
and [session statistics](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/src/core/agent-session.ts#L3871).

The adapter reports the request, Pi's model selection, and any concrete model
reported in an assistant response as distinct evidence. Cost stays unknown.
Pi's tariff totals lack the provenance needed for canonical model pricing, and
a configured zero rate says nothing about local operating cost.

## Limitations
- No mid-run cancel over RPC.
- Prompt or tool filtering is not an OS security boundary.

Setup for inference servers, hardware, or Pi dependencies is out of scope for
this document; consult Pi's own documentation for those concerns.
