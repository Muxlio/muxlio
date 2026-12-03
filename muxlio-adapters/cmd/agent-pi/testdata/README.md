The sanitized synthetic transcript targets the [Pi v1.0.0 RPC lifecycle](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/docs/rpc.md) and its [wire event shapes](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/docs/json.md). Correlation IDs match adapter commands. The recovery case deliberately interleaves acceptance with activity and includes an intermediate end with `willRetry: false` before overflow recovery.

`pi-1.0.0-usage.json` contains sanitized accounting fields from the released
Pi v1.0.0 darwin-arm64 runner against an existing local Ollama endpoint.
The captures cover an ephemeral prompt, a new durable session, a tool that
reports usage from its own local model request, and a resumed session that
automatically compacts before settlement. Text, paths and opaque IDs were
removed or replaced. The historical cache-write observation is the usage object
from the assistant message at 2025-12-08T22:42:00.888Z in the upstream
[before-compaction session fixture](https://github.com/earendil-works/pi/blob/v1.0.0/packages/coding-agent/test/fixtures/before-compaction.jsonl).
The Go tests replay these records offline.
