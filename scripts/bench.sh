#!/usr/bin/env bash
# Runs the whole measurement matrix. Each run gets a fresh anvil devnet.
# Needs: anvil (Foundry) on PATH or ANVIL=/path/to/anvil, and the Go binary built by `make build`.
set -euo pipefail
cd "$(dirname "$0")/.."
ANVIL=${ANVIL:-anvil}
BIN=${BIN:-./bin/poc-facilitator}
DUR=${DUR:-60s}
mkdir -p results logs

run() { # name blocktime gaslimit -- facilitator flags...
  local name=$1 bt=$2 gl=$3; shift 3
  echo "=== $name (block ${bt}s, gas limit $gl): $*"
  "$ANVIL" --block-time "$bt" --gas-limit "$gl" --port 8545 --silent >"logs/anvil-$name.log" 2>&1 &
  local pid=$!
  sleep 2
  "$BIN" -artifacts contracts/out -duration "$DUR" -label "$name" -out "results/$name.json" "$@" >"logs/$name.log" 2>&1 || echo "run $name failed (see logs/$name.log)"
  kill $pid; wait $pid 2>/dev/null || true
  sleep 1
}

# L1-like: 12 s blocks, 60M gas (Ethereum mainnet gas limit since Nov 2025)
run l1-baseline-600w   12 60000000 -mode baseline -wallets 600 -rate 100
run l1-pipeline-50w    12 60000000 -mode pipeline -wallets 50 -max-pending 32 -rate 100
run l1-batch-4w        12 60000000 -mode batch    -wallets 4  -batch-wait 1s -batch-max 200 -rate 100

# L2-like: 2 s blocks (OP Stack default), 60M gas
run l2-baseline-50w    2 60000000 -mode baseline -wallets 50  -rate 100
run l2-baseline-300w   2 60000000 -mode baseline -wallets 300 -rate 100
run l2-pipeline-20w    2 60000000 -mode pipeline -wallets 20 -max-pending 16 -rate 100
run l2-batch-4w        2 60000000 -mode batch    -wallets 4  -batch-wait 250ms -rate 100
run l2-pipeline-20w-300tps 2 60000000 -mode pipeline -wallets 20 -max-pending 32 -rate 300
run l2-batch-4w-300tps     2 60000000 -mode batch    -wallets 4  -batch-wait 250ms -rate 300

# Fast L2 (Base-like 200 ms blocks), 30M gas per block
run fast-baseline-50w  0.2 30000000 -mode baseline -wallets 50 -rate 100
run fast-pipeline-10w  0.2 30000000 -mode pipeline -wallets 10 -max-pending 16 -rate 100
run fast-batch-2w      0.2 30000000 -mode batch    -wallets 2  -batch-wait 200ms -rate 100
echo done
