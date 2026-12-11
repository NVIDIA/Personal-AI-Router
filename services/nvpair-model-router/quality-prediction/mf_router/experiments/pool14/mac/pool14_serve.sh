#!/bin/sh
# pool14_serve.sh qwen36|gemma
# Start one model server for the pool-14 collection and wait until it is
# ready.  Launch arguments are those of the baseline sweep of the same model;
# logs and the pid file stay in ~/vllm_apc_bench/pool14.  Nothing else on the
# machine is stopped or changed.
set -u
export PATH="/opt/homebrew/bin:$PATH"
NAME=${1:?usage: pool14_serve.sh qwen36|gemma}
ROOT="$HOME/vllm_apc_bench/pool14"
mkdir -p "$ROOT/hf_hub_cache"
case "$NAME" in
  qwen36)
    PORT=18081
    READY_URL="http://127.0.0.1:$PORT/ready"
    SERVER_ENV=""
    SERVER_ARGS="serve --model Qwen/Qwen3.6-35B-A3B --model-dir $HOME/Models/splash/Qwen3.6-35B-A3B-GGUF/Qwen3.6-35B-A3B-UD-Q4_K_M.gguf --draft-model $HOME/Models/splash/Qwen3.6-35B-A3B-DFlash2 --language-only --offline --host 127.0.0.1 --port 18081 --max-context 32K --max-memory 40G --kv-format int8 --state-format bf16 --verify-rows all --queue-size 4 --request-timeout 30m --idle-release 10m"
    SERVER_BIN=/opt/homebrew/bin/splash
    ;;
  gemma)
    PORT=18091
    READY_URL="http://127.0.0.1:$PORT/v1/models"
    SERVER_ENV="HF_HUB_CACHE=$ROOT/hf_hub_cache"
    SERVER_ARGS="--model /Users/synco/Models/gemma-4-26b-a4b-it-4bit --host 127.0.0.1 --port 18091 --max-tokens 10000 --temp 0 --prompt-cache-size 0 --log-level INFO"
    SERVER_BIN=/opt/homebrew/bin/mlx_lm.server
    ;;
  *) echo "unknown model: $NAME" >&2; exit 2 ;;
esac
if [ -f "$ROOT/$NAME.pid" ] && kill -0 "$(cat "$ROOT/$NAME.pid")" 2>/dev/null; then
  echo "$NAME already running (pid $(cat "$ROOT/$NAME.pid"))"
  exit 0
fi
if lsof -nP -iTCP:$PORT -sTCP:LISTEN >/dev/null 2>&1; then
  echo "port $PORT is in use by another process; not touching it" >&2
  exit 1
fi
cd "$ROOT" || exit 1
env $SERVER_ENV nohup "$SERVER_BIN" $SERVER_ARGS \
  > "$ROOT/$NAME.server.log" 2>&1 < /dev/null &
SERVER=$!
echo "$SERVER" > "$ROOT/$NAME.pid"
nohup caffeinate -i -s -w "$SERVER" > /dev/null 2>&1 &
nohup sh "$ROOT/pool14_rss.sh" "$SERVER" "$ROOT/$NAME.rss" \
  > /dev/null 2>&1 < /dev/null &
i=0
while [ $i -lt 180 ]; do
  if curl -fsS -m 5 "$READY_URL" >/dev/null 2>&1; then
    echo "$NAME ready after $((i * 5)) s, pid $SERVER, rss $(ps -o rss= -p $SERVER | tr -d ' ') KB"
    curl -fsS -m 5 "http://127.0.0.1:$PORT/v1/models"
    echo
    exit 0
  fi
  if ! kill -0 "$SERVER" 2>/dev/null; then
    echo "$NAME exited during start-up; last log lines:" >&2
    tail -n 30 "$ROOT/$NAME.server.log" >&2
    rm -f "$ROOT/$NAME.pid"
    exit 1
  fi
  sleep 5
  i=$((i + 1))
done
echo "$NAME not ready after 15 min; it keeps running (pid $SERVER)" >&2
exit 1
