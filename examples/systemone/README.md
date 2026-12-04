# System One decision examples

Illustrative workflows and authoring helpers for the opt-in `decision-systemone`
executor. Types, Zod schemas, and `decisionTask()` live beside these examples;
`muxlio-sdk/src` stays domain-agnostic.

## Operator setup

Muxlio does not download models or store API keys in workflows. Configure the
worker (`~/.muxlio/config.json` or deployment config) and keep secrets in the
environment.

### Local Ollama

Assumes an operator-managed Ollama instance (for example already listening on
`127.0.0.1:11434`) and a **previously pulled** model such as `tev1:4b-q4_K_M`.
Muxlio does not install or manage Ollama.

```json
{
  "capabilities": ["command", "agent/codex", "decision-systemone"],
  "executors": {
    "decision-systemone": {
      "allow": true,
      "authorization": {
        "mode": "restricted",
        "network": "allowed",
        "isolation": "native",
        "allowedModels": ["ollama/tev1:4b-q4_K_M", "tev1:4b-q4_K_M"]
      },
      "env": {
        "DECISION_PROVIDER": "ollama",
        "DECISION_ENDPOINT": "http://127.0.0.1:11434/v1/systemone",
        "DECISION_MODEL": "tev1:4b-q4_K_M",
        "DECISION_AUTH_MODE": "none"
      }
    }
  }
}
```

`params.provider` in the workflow must equal `DECISION_PROVIDER`.

### TypeSafe (hosted)

```json
"env": {
  "DECISION_PROVIDER": "typesafe",
  "DECISION_ENDPOINT": "https://api.typesafe.ai/v1/systemone",
  "DECISION_MODEL": "jev-latest",
  "DECISION_AUTH_MODE": "bearer",
  "DECISION_CREDENTIAL_ENV": "TYPESAFE_API_KEY"
}
```

Export `TYPESAFE_API_KEY` on the worker host. Use exact model IDs in
`allowedModels`.

### OpenRouter (hosted)

```json
"env": {
  "DECISION_PROVIDER": "openrouter",
  "DECISION_ENDPOINT": "https://openrouter.ai/api/v1/chat/completions",
  "DECISION_MODEL": "your-router-model-id",
  "DECISION_AUTH_MODE": "bearer",
  "DECISION_CREDENTIAL_ENV": "OPENROUTER_API_KEY"
}
```

Optional upstream restriction: `DECISION_OPENROUTER_UPSTREAMS` (JSON array of
provider slugs). See `muxlio-adapters/decision/README.md` for protocol limits.

## Direct curl smoke test

```sh
curl -sS -H 'Content-Type: application/json' \
  -d @muxlio-adapters/cmd/decision-systemone/testdata/ollama-tev1-is_bug.request.json \
  http://127.0.0.1:11434/v1/systemone
```

## Run from a registered workspace

```sh
npm run build
muxlio check examples/systemone/tev1-trio.workflow.ts --json
muxlio test examples/systemone/tev1-trio.workflow.ts \
  --input examples/systemone/tev1-trio.input.json \
  --fake-config examples/systemone/tev1-trio.fake.json --json
# Live (after operator setup + preflight):
muxlio run examples/systemone/tev1-trio.workflow.ts \
  examples/systemone/tev1-trio.input.json \
  --server http://127.0.0.1:7600 --json
```

## Doctor and preflight

- `muxlio integrations doctor` — authoring MCP when using an assistant.
- Adapter probe: configured worker runs `decision-systemone --muxlio-probe`
  (validates env, endpoint, credentials; **no inference**).
- `preflight_run` / `muxlio preflight` — feasibility before submission; a ready
  probe does not guarantee model context fits your `state` length.

## Notes

| Topic | Guidance |
| --- | --- |
| Context limits | Keep `inputs.state` within provider body limits (64 KiB encoded for Ollama; see adapter README). |
| Model aliases | Workflow `params.model` must match `allowedModels` exactly or `provider/model`. |
| `reportedModel` | Populated when the provider documents a serving model (TypeSafe/OpenRouter); omitted for Ollama echo fields. |
| Confidence | Provider-reported strength; not calibrated accuracy. |
| Refusal | Explicit `{ "type": "refusal" }` per question; route in workflow, do not rely on runtime escalation. |
| Costs | OpenRouter may return usage `cost`; local Ollama is host compute. Missing token meters stay **unavailable**, not zero. |
| Baseline | Illustrative local capture: three-question `tev1:4b-q4_K_M` mixed case reported `input_tokens: 434`, `output_tokens: 0`, ~1.030s / ~1.023s for two identical requests (provenance in adapter testdata README; not a CI target). |

## Examples

| Workflow | Shows |
| --- | --- |
| `tev1-trio.workflow.ts` | `task`/`step`: command → decision → agent |
| `semantic-route.workflow.ts` | `defineWorkflow` branch on refusal / low noul + command verification |
| `classify-batch.workflow.ts` | Concurrent `each` map with per-item decisions |

## Evaluation harness

Offline (default):

```sh
./examples/systemone/benchmark.sh
```

The test files (`evaluation.test.mjs`, `examples.test.mjs`) import `.workflow.ts`
files directly and require `--import tsx` to run. `tsx` is a workspace-root
devDependency. The benchmark script passes this flag automatically; to run the
tests directly use:

```sh
node --import tsx --test examples/systemone/evaluation.test.mjs examples/systemone/examples.test.mjs
```

Set `MUXLIO_DECISION_BENCHMARK_LIVE=1` to add a live curl smoke timing line
(incurs local inference; hosted runs bill the operator account). The harness
does not claim linear batching gains from duplicate requests.