# decision-systemone fixtures

## Real local captures (Ollama)

- `ollama-tev1-mixed.request.json` and `ollama-tev1-mixed.response.json`:
  Paired request/response captured from Yamini's local Ollama endpoint
  (`POST http://127.0.0.1:11434/v1/systemone`) running `tev1:4b-q4_K_M`.
  Two identical invocations completed in 1.030s and 1.023s wall time (latency is
  recorded here for provenance only and is not a test assertion).
- `ollama-tev1-is_bug.request.json` and `ollama-tev1-is_bug.response.json`:
  Single-question `is_bug` fixture derived from the same `tev1:4b-q4_K_M`
  request and answer, with `usage` reporting `input_tokens: 112` and
  `output_tokens: 0`.

## Documentation-derived fixtures (not live captures)

Hosted provider support is documentation/mock qualified until an explicitly
authorized live test passes. The following fixtures are derived from official
provider documentation and must not be treated as live captures:

- `ollama-nonzero-usage.documentation-derived.response.json`:
  Derived from [Ollama System One docs](https://docs.ollama.com/api/systemone),
  verifying nonzero `output_tokens` in `usage`.
- `typesafe-mixed.documentation-derived.request.json`,
  `typesafe-mixed.documentation-derived.response.json`, and
  `typesafe-refusal.documentation-derived.response.json`:
  Derived from [TypeSafe System One docs](https://docs.typesafe.ai/api/system-one),
  including serving `model` metadata, `usage` (`input_tokens`, nonzero
  `output_tokens`), full distributions, and per-question `refusal`.
- `openrouter-mixed-unrestricted.documentation-derived.request.json`,
  `openrouter-mixed-restricted.documentation-derived.request.json`,
  `openrouter-mixed.documentation-derived.response.json`, and
  `openrouter-distributions-null-provider.documentation-derived.response.json`:
  Derived from [OpenRouter Decisions docs](https://openrouter.ai/docs/guides/features/decisions)
  and [Decisions schema](https://openrouter.ai/docs/guides/features/decisions-schema),
  including `id`, `model`, `provider` (both string and `null`), per-question
  `refusal`, optional distributions (both omitted and present), `usage` with
  `cost`, and restricted `provider: {"only": [...], "allow_fallbacks": false}`
  vs unrestricted outbound payloads.
