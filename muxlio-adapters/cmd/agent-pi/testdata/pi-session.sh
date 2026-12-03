#!/bin/sh
if [ "$1" = --version ]; then echo 1.0.0; exit 0; fi
SESSION_DIR=""
SESSION_ID=""
for i in "$@"; do
  case "$PREV" in
    --session-dir) SESSION_DIR="$i" ;;
    --session-id) SESSION_ID="$i" ;;
  esac
  PREV="$i"
done
if [ -z "$SESSION_DIR" ] || [ -z "$SESSION_ID" ]; then
  echo "missing session flags" >&2
  exit 2
fi
if echo "$@" | /usr/bin/grep -q -- --no-session; then
  echo "unexpected --no-session" >&2
  exit 2
fi
/bin/mkdir -p "$SESSION_DIR/--$SESSION_ID--"
SESSION_FILE="$SESSION_DIR/--$SESSION_ID--/2024_01_01_$SESSION_ID.jsonl"
if [ ! -f "$SESSION_FILE" ]; then
  echo '{"type":"session","version":3,"id":"'"$SESSION_ID"'","timestamp":"2024-12-03T14:00:00.000Z","cwd":"'"$PWD"'"}' > "$SESSION_FILE"
fi
read -r STATE_LINE
printf '{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model"},"sessionId":"%s","sessionFile":"%s"}}\n' "$SESSION_ID" "$SESSION_FILE"
read -r BASELINE_LINE
TURNS="$(($(/usr/bin/wc -l < "$SESSION_FILE") - 1))"
case "$TURNS" in
  0) TEXT="created turn 1"; BASE_INPUT=0; BASE_OUTPUT=0; BASE_READ=0; BASE_WRITE=0 ;;
  1) TEXT="resumed turn"; BASE_INPUT=100; BASE_OUTPUT=20; BASE_READ=10; BASE_WRITE=5 ;;
  *) TEXT="resumed turn"; BASE_INPUT=120; BASE_OUTPUT=30; BASE_READ=13; BASE_WRITE=7 ;;
esac
BASE_TOTAL="$((BASE_INPUT + BASE_OUTPUT + BASE_READ + BASE_WRITE))"
printf '{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":true,"data":{"sessionId":"%s","sessionFile":"%s","tokens":{"input":%s,"output":%s,"cacheRead":%s,"cacheWrite":%s,"total":%s}}}\n' "$SESSION_ID" "$SESSION_FILE" "$BASE_INPUT" "$BASE_OUTPUT" "$BASE_READ" "$BASE_WRITE" "$BASE_TOTAL"
read -r PROMPT_LINE
echo '{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":"seed"}}' >> "$SESSION_FILE"
printf '{"type":"response","id":"muxlio-prompt","command":"prompt","success":true,"data":{"disposition":"started"}}\n'
printf '{"type":"agent_start"}\n'
printf '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"%s"}]}],"willRetry":false}\n' "$TEXT"
printf '{"type":"agent_settled"}\n'
read -r FINAL_LINE
printf '{"type":"response","id":"muxlio-final-state","command":"get_state","success":true,"data":{"sessionId":"%s","sessionFile":"%s"}}\n' "$SESSION_ID" "$SESSION_FILE"
read -r FINAL_STATS_LINE
if [ "$TURNS" = 0 ]; then
  FINAL_INPUT=100; FINAL_OUTPUT=20; FINAL_READ=10; FINAL_WRITE=5
else
  FINAL_INPUT="$((BASE_INPUT + 20))"; FINAL_OUTPUT="$((BASE_OUTPUT + 10))"
  FINAL_READ="$((BASE_READ + 3))"; FINAL_WRITE="$((BASE_WRITE + 2))"
fi
FINAL_TOTAL="$((FINAL_INPUT + FINAL_OUTPUT + FINAL_READ + FINAL_WRITE))"
printf '{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"%s","sessionFile":"%s","tokens":{"input":%s,"output":%s,"cacheRead":%s,"cacheWrite":%s,"total":%s}}}\n' "$SESSION_ID" "$SESSION_FILE" "$FINAL_INPUT" "$FINAL_OUTPUT" "$FINAL_READ" "$FINAL_WRITE" "$FINAL_TOTAL"
