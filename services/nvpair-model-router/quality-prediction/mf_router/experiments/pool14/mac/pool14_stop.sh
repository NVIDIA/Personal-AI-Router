#!/bin/sh
# pool14_stop.sh qwen36|gemma
# Stop the server this experiment started (the pid recorded by
# pool14_serve.sh, after checking its command line).  No other process is
# touched.
NAME=${1:?usage: pool14_stop.sh qwen36|gemma}
ROOT="$HOME/vllm_apc_bench/pool14"
PID_FILE="$ROOT/$NAME.pid"
[ -f "$PID_FILE" ] || { echo "$NAME: no pid file, nothing to stop"; exit 0; }
PID=$(cat "$PID_FILE")
if ! kill -0 "$PID" 2>/dev/null; then
  echo "$NAME: pid $PID is not running"
  rm -f "$PID_FILE"
  exit 0
fi
COMMAND=$(ps -o command= -p "$PID")
case "$NAME:$COMMAND" in
  qwen36:*"server.server"*"--model Qwen/Qwen3.6-35B-A3B"*"--port 18081"*) ;;
  gemma:*"mlx_lm.server"*"--port 18091"*) ;;
  *)
    echo "$NAME: pid $PID is not our server, left alone: $COMMAND" >&2
    exit 1
    ;;
esac
kill "$PID"
i=0
while kill -0 "$PID" 2>/dev/null && [ $i -lt 12 ]; do sleep 5; i=$((i + 1)); done
if kill -0 "$PID" 2>/dev/null; then kill -9 "$PID"; sleep 2; fi
rm -f "$PID_FILE"
echo "$NAME stopped (pid $PID)"
