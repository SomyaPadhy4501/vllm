#!/usr/bin/env bash
# Demo of Temporal canary rollouts on one laptop (no GPU needed).
#
#   1. Move traffic from deployment A to B. Halfway, kill the rollout
#      worker with kill -9, then start it again: the rollout carries on.
#   2. Move traffic from B to C. C fails 20% of requests, so the rollout
#      sends everything back to B.
#
# Needs Go and the Temporal CLI (brew install temporal).
# While it runs, open the Temporal UI at http://localhost:8233
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p .demo
go build -o .demo/ ./gateway ./workers/mock ./rollout/worker

PIDS=()
trap 'kill "${PIDS[@]}" 2>/dev/null' EXIT
run() { local name=$1; shift; "$@" >".demo/$name.log" 2>&1 & PIDS+=($!); }

# Start a local Temporal server, unless one is already running.
if ! temporal operator cluster health 2>/dev/null | grep -q SERVING; then
  run temporal temporal server start-dev --headless
  until temporal operator cluster health 2>/dev/null | grep -q SERVING; do sleep 1; done
fi

run a1 .demo/mock -port 9001 -deployment A -worker A1 -token-delay 5ms
run a2 .demo/mock -port 9002 -deployment A -worker A2 -token-delay 5ms
run b1 .demo/mock -port 9003 -deployment B -worker B1 -token-delay 5ms -startup-delay 8s
run c1 .demo/mock -port 9004 -deployment C -worker C1 -token-delay 5ms -error-rate 0.2
run gateway .demo/gateway   # chat on :8080, admin API (used by the rollout worker) on :8081
sleep 1

# Steady traffic: 4 loops sending chat requests to the gateway.
for i in 1 2 3 4; do
  run "traffic$i" bash -c 'while true; do curl -s -o /dev/null -d "{\"model\":\"assistant-default\",\"max_tokens\":2}" localhost:8080/v1/chat/completions; done'
done

run worker .demo/worker
WORKER_PID=$!

echo "== Rollout 1: A -> B"
temporal workflow start --task-queue modelfleet-rollouts --type CanaryRollout --workflow-id rollout-a-to-b --input '{
  "alias": "assistant-default",
  "stable":    {"id": "A", "workers": ["http://localhost:9001", "http://localhost:9002"]},
  "candidate": {"id": "B", "workers": ["http://localhost:9003"]},
  "steps": [5, 25, 50, 100], "bake_seconds": 6, "max_error_rate": 0.02}'

until temporal workflow query -w rollout-a-to-b --type status 2>/dev/null | grep -q "Canary 25%"; do sleep 1; done
echo "== At 25%: killing the worker (kill -9) for 10 seconds"
kill -9 "$WORKER_PID"
sleep 10
echo "== Starting the worker again"
run worker .demo/worker
temporal workflow result -w rollout-a-to-b

echo "== Rollout 2: B -> C (C fails 20% of requests)"
temporal workflow start --task-queue modelfleet-rollouts --type CanaryRollout --workflow-id rollout-b-to-c --input '{
  "alias": "assistant-default",
  "stable":    {"id": "B", "workers": ["http://localhost:9003"]},
  "candidate": {"id": "C", "workers": ["http://localhost:9004"]},
  "steps": [5, 25, 50, 100], "bake_seconds": 6, "max_error_rate": 0.02}'
temporal workflow result -w rollout-b-to-c

echo "== Every route the gateway used:"
grep "route " .demo/gateway.log
