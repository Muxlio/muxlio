# System One decision contract

Use the shared executor request and result envelopes with normal execute nodes.
The package supplies pure JSON codecs. It reads no files and performs no HTTP,
credential lookup, or provider discovery.

## Request

Pass the original adapter stdin stream to `decision.ReadRequest` with an
operator-configured map of provider names to protocol and default model. The
protocol may be Ollama, TypeSafe, or OpenRouter. The workflow must explicitly
name a configured provider in `params.provider`. An explicit `params.model`
must appear in the worker-owned authorization policy as an exact model ID or
as the configured provider name followed by `/` and the model ID. An omitted
model selects that provider's configured default.

Declare exactly one inline output port named `decision`. Use
`application/json` or leave the MIME type empty for the default JSON behavior.
The authored schema applies to the complete port value.

Supply `inputs.state` as nonblank text, a JSON object, or an array. Objects and
arrays become compact JSON text with sorted object keys and preserved JSON
number lexemes. All state goes on the wire as a string, including arrays that
contain media-shaped objects. Text is preserved as authored. The provider body
contains only `model`, `state`, and `questions`. Task descriptions, other
input ports, workspace contents and paths, files, tools, and secrets are never
added to that body.

Author `params.questions` as a static object with 1–64 question names.
Names have 1–64 ASCII letters, digits, underscores, or hyphens. Names tied to
JavaScript object prototypes, such as `__proto__` and `constructor`, are
reserved. Names and choice keys are case-sensitive and preserved exactly.
Every question requires a nonblank string `instructions` and one of these forms.

| Type | Criteria |
| --- | --- |
| `noul` | Optional object containing exactly `true` and `false` with nonblank string values |
| `choice` | Map of 2–26 nonblank option keys to nonblank descriptions |
| `score` | Array of 2–10 distinct nonblank descriptions, ordered from low to high |

`executionPolicy`, `secretRefs`, `isolation`, and
`requireSupervisorIsolation` are existing host security parameters. They stay
with the executor envelope. Unknown decision parameters and question fields
fail validation. Sessions, session inputs, remote operations, file outputs,
assets, and arbitrary provider payloads are unsupported.

Both raw boundaries reject documents over 4 MiB, nesting over 64 containers,
invalid UTF-8 or unpaired surrogates, trailing JSON, numbers that overflow the
finite float64 range, and duplicate object keys at any depth. Duplicate checking
compares decoded keys, including escaped spellings. Duplicates removed by
upstream decoding and reserialization are already lost. In addition, the
encoded Ollama body is limited to 64 KiB. Operator configuration can lower the
body, question, choice, and score level limits. Limit violations fail before an
encoded provider body becomes available.

## Result

After any transport checks, give the raw successful response body to
`Request.ReadResult`. It returns a shared executor result with either an error
or this value directly in the `decision` port.

```json
{
  "version": "1",
  "provider": "configured-provider",
  "requestedModel": "requested-model",
  "reportedModel": "serving-model",
  "upstreamProvider": "upstream-provider",
  "requestId": "request-id",
  "answers": {
    "check": {"type": "noul", "noul": 0.9},
    "pick": {"type": "choice", "choice": "first", "probabilities": {"first": 1, "second": 0}},
    "rank": {"type": "score", "score": 0.75, "legend": {"0": "Low", "1": "High"}},
    "skipped": {"type": "refusal"}
  }
}
```

- A response must include exactly one answer under each authored question name.
  Each answer must match its question type or be an explicit, fieldless
  `refusal` apart from its type tag. Missing or malformed answers fail the
  executor invocation.
- Noul, probabilities and optional confidence use the inclusive range [0, 1].
  Confidence records provider-reported concentration or strength. It does not
  measure calibrated correctness.
- OpenRouter permits absent choice and score distributions. An omitted
  distribution stays absent. A supplied distribution must contain all and only
  the authored option keys or zero-based score indices. A chosen option must
  have maximum probability, with ties accepted.
- Scores may be fractional and must be within [0, N−1] for N authored levels,
  even without a distribution. When probabilities are available, the score
  must agree with their zero-based weighted sum. A supplied legend must match
  every authored criterion exactly. An omitted legend is derived from the
  authored criteria in array order.
- Tolerances allow rounding each reported value to four decimal places.
  Distribution totals may differ from 1 by up to `0.00005 × N`. Weighted scores
  may differ by up to `0.00005 × (1 + N(N−1)/2)`. Numeric comparisons use exact
  decimals, and the output preserves number lexemes without renormalizing.
  Answer numbers are bounded to 1,024 bytes with exponent magnitude at most
  1,024 to bound arithmetic work.
- `reportedModel` is optional and comes from the serving-model field documented
  by TypeSafe or OpenRouter. Ollama documents its model field as a request echo,
  so it is omitted from `reportedModel`. OpenRouter can also supply optional
  `upstreamProvider` and `requestId`. The codec retains no raw provider body,
  annotations, or usage payload.

Protocol references

- [Ollama System One](https://docs.ollama.com/api/systemone)
- [Ollama decision guide](https://docs.ollama.com/capabilities/decision)
- [TypeSafe System One](https://docs.typesafe.ai/api/system-one)
- [OpenRouter Decisions schema](https://openrouter.ai/docs/guides/features/decisions-schema)
