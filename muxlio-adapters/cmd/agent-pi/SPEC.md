# Pi adapter behavior

The `agent/pi` executor is implemented in `main.go` with its contract in
`adapter.json`. It requires operator authorization with `allow: true`, trusted
native execution, and Pi **v1.0.0, v1.7.0, or v1.9.1** on the worker `PATH`.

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
| `executablePath` / `executableSha256` | Optional pin for the Muxlio adapter executable. Pi itself resolves from worker `PATH`. |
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
requests add `--no-session` for an in-memory run. Persistent session requests store native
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

## Readiness probe

The non-generating probe (`agent-pi --muxlio-probe`) checks only what the worker can
verify without starting inference, loading weights, or refreshing catalogs.

| Check | Meaning |
| --- | --- |
| `binary` | `pi` is on the worker `PATH`. |
| `version` | `pi --version` reports a supported release (`1.0.0`, `1.7.0`, or `1.9.1`). |
| `configuration` | Checks bounded JSON syntax of readable global `settings.json` and `models.json` when present. The effective selection, credentials, and project overrides remain unverified. |
| `session-storage` | Checks write and search access on the closest existing parent of each durable session path. Session creation and resume require execution. |
| `backend` | Records whether the runner version is qualified for JSONL RPC. RPC startup, provider/model availability, authentication, and quota remain unverified. |

Malformed global configuration or inaccessible session storage marks the probe
not ready. A passed backend check does not imply a model can run.

## Failure and availability signals

| Situation | Muxlio behavior |
| --- | --- |
| Pi **v1.0.0** rejects the correlated prompt with the qualified local missing-credential diagnostic for the configured provider | `authentication_failed` for the worker/executor binding when using its default selection on a fresh turn. An explicit model selection or resumed session receives an ordinary attempt failure. |
| Credential-looking tool output or assistant text | Stays in its original event or output context. It has no effect on executor availability. |
| Generic `HTTP 429`, ambiguous auth/network errors, missing model, or unsupported stop reasons | Ordinary execution failure. The adapter has no qualified quota signal for this release. |
| Partial usage before failure | Interim Pi-reported counters remain in attempt accounting with partial coverage. A failed or interrupted turn may have side effects and does not advance the durable session binding. |

The authentication check is tied to Pi's [prompt rejection path](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/src/modes/rpc/rpc-mode.ts#L368) and [local credential diagnostic](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/src/core/auth-guidance.ts#L20). The adapter omits raw Pi stderr and diagnostic paths from persisted logs.

Unsupported capability requests (`cancel`, `remoteTask`, `typedResult`) fail
explicitly. Mid-run cancel over RPC is not advertised.

## Known limitations

- No mid-run cancel over RPC.
- Prompt or tool filtering is not an OS security boundary.
- Provider quota exhaustion is not inferred without a qualified Pi signal; most
  provider errors remain ordinary failures.

Setup for inference servers, hardware, or Pi dependencies is out of scope for
this document; consult Pi's own documentation for those concerns.

## Opt-in real-run conformance

From `muxlio-core`, run `MUXLIO_PI_REAL=1 go test -v ./tests/integration -run '^TestPiRealConformance$' -count=1` with an operator-installed `pi` on `PATH`. A missing runner skips the test and failing probe checks fail it. The probe reports the runner version and readiness evidence.

Set `MUXLIO_PI_REAL_GENERATE=1` as well to have the Muxlio worker check a small prompt's terminal reply and declared file. This request can consume provider allowance. The test inherits the operator's home and `PI_CODING_AGENT_DIR`. To pass additional environment variables to the worker, set `MUXLIO_PI_REAL_ENV` to a space-separated list of their names. The test uses disposable work and session paths and reports a fingerprint of Pi's selected model identity when available. The Go test output shows which checks passed, failed, or skipped. Default CI skips this target.
