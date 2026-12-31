#!/usr/bin/env bash
# EIP-7966 comparison: the same load with eth_sendRawTransaction (async) and eth_sendRawTransactionSync (sync).
# Every run gets a fresh anvil behind a delay proxy (HTTP and WebSocket); setup bypasses the proxy.
# Override any of the variables below, e.g. DUR=10s REPS=1 RTTS="0" bash scripts/bench-7966.sh
set -euo pipefail
cd "$(dirname "$0")/.."
ANVIL=${ANVIL:-anvil}
BIN=${BIN:-./bin/poc-facilitator}
PROXY=${PROXY:-./bin/delayproxy}
PORT=${PORT:-8645}
PROXY_PORT=${PROXY_PORT:-8646}
DUR=${DUR:-30s}
REPS=${REPS:-3}
BLOCKS=${BLOCKS:-"2 0.2"}
RTTS=${RTTS:-"0 50 100"}
MODES=${MODES:-"baseline pipeline"}
OUT=${OUT:-results/eip7966}
mkdir -p "$OUT" logs/eip7966
node_pid= proxy_pid=
stop() {
  for p in $proxy_pid $node_pid; do kill "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; done
  node_pid= proxy_pid=
}
trap stop EXIT

run() { # block rtt mode send rep
  local name="b$1-rtt$2-$3-$4-r$5" gl=60000000 flags="-wallets 20 -max-pending 16"
  [ "$1" = 0.2 ] && gl=30000000
  [ "$3" = baseline ] && flags="-wallets 300"
  [ -s "$OUT/$name.json" ] && return 0 # already measured: re-running the script resumes; delete a file to redo it
  echo "$(date "+%F %T") $name"
  "$ANVIL" --block-time "$1" --gas-limit "$gl" --port "$PORT" --silent >"logs/eip7966/$name.anvil.log" 2>&1 & node_pid=$!
  "$PROXY" -listen "127.0.0.1:$PROXY_PORT" -target "127.0.0.1:$PORT" -rtt "$2ms" >"logs/eip7966/$name.proxy.log" 2>&1 & proxy_pid=$!
  sleep 2
  "$BIN" -artifacts contracts/out -duration "$DUR" -label "$name" -out "$OUT/$name.json" \
    -setup-rpc "http://127.0.0.1:$PORT" -rpc "http://127.0.0.1:$PROXY_PORT" -ws "ws://127.0.0.1:$PROXY_PORT" \
    -mode "$3" -send "$4" -sync-timeout 6s $flags >"logs/eip7966/$name.log" 2>&1 || echo "FAILED $name (logs/eip7966/$name.log)"
  stop
  sleep 1
}

for rep in $(seq "$REPS"); do
  # alternate which one goes first, so drift on the machine does not favour one side
  order="async sync"; [ $((rep % 2)) = 0 ] && order="sync async"
  for b in $BLOCKS; do for rtt in $RTTS; do for mode in $MODES; do for send in $order; do
    run "$b" "$rtt" "$mode" "$send" "$rep"
  done; done; done; done
done
echo done
