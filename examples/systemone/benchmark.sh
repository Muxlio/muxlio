#!/usr/bin/env bash
# Opt-in System One evaluation harness. Offline by default; live calls require
# MUXLIO_DECISION_BENCHMARK_LIVE=1 and operator-configured endpoints.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"

echo "Muxlio System One evaluation (offline metrics)"
npm run build --workspace @muxlio/sdk --if-present >/dev/null 2>&1 || npm run build --workspace muxlio-sdk
node --import tsx --test examples/systemone/evaluation.test.mjs examples/systemone/examples.test.mjs

if [[ "${MUXLIO_DECISION_BENCHMARK_LIVE:-}" != "1" ]]; then
  echo "Skipping live latency probes (set MUXLIO_DECISION_BENCHMARK_LIVE=1 to enable)."
  echo "Illustrative local baseline (not a CI target): 3-question tev1:4b-q4_K_M"
  echo "  usage input_tokens=434 output_tokens=0 wall ~1.030s and ~1.023s for two identical requests"
  exit 0
fi

ENDPOINT="${DECISION_ENDPOINT:-http://127.0.0.1:11434/v1/systemone}"
MODEL="${DECISION_MODEL:-tev1:4b-q4_K_M}"
REQUEST="$(mktemp)"
RESPONSE="$(mktemp)"
trap 'rm -f "$REQUEST" "$RESPONSE"' EXIT

cat >"$REQUEST" <<EOF
{"model":"$MODEL","state":"Benchmark probe text.","questions":{"is_bug":{"type":"noul","instructions":"Benchmark gate?"}}}
EOF

echo "Live smoke POST $ENDPOINT model=$MODEL"
curl -sS -o "$RESPONSE" -w "http_code=%{http_code} time_total=%{time_total}\n" \
  -H 'Content-Type: application/json' \
  -d @"$REQUEST" \
  "$ENDPOINT"
head -c 400 "$RESPONSE"
echo