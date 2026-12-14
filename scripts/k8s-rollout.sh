#!/usr/bin/env bash
# Start a canary rollout inside the cluster and wait for its result.
#
#   scripts/k8s-rollout.sh A B                              # local mock workers
#   scripts/k8s-rollout.sh llm-v1 llm-v2 qwen3-32b qwen3-30b-a3b   # GPU cluster
#
# Arguments: stable deployment, candidate deployment, and (for vLLM) the
# model name each one serves. Each deployment's Service is its worker URL.
# It runs the Temporal CLI inside the Temporal pod, so nothing needs
# installing on your machine.
set -euo pipefail
stable=${1:?usage: k8s-rollout.sh <stable> <candidate> [stable-model] [candidate-model]}
candidate=${2:?usage: k8s-rollout.sh <stable> <candidate> [stable-model] [candidate-model]}
stable_model=${3:-} candidate_model=${4:-}
svc() { echo "http://$( [[ $1 == [A-Z] ]] && echo "mock-${1,,}" || echo "$1" )"; }

id="rollout-$(echo "$stable-to-$candidate" | tr 'A-Z' 'a-z')-$(date +%s)"
input=$(cat <<JSON
{"alias": "assistant-default",
 "stable":    {"id": "$stable",    "workers": ["$(svc "$stable")"],    "model": "$stable_model"},
 "candidate": {"id": "$candidate", "workers": ["$(svc "$candidate")"], "model": "$candidate_model"},
 "steps": [5, 25, 50, 100], "bake_seconds": ${BAKE_SECONDS:-30}, "max_error_rate": 0.02,
 "ready_timeout_seconds": ${READY_TIMEOUT_SECONDS:-900}}
JSON
)
t() { kubectl -n modelfleet exec deploy/temporal -- temporal "$@"; }
t workflow start --task-queue modelfleet-rollouts --type CanaryRollout --workflow-id "$id" --input "$input"
echo "started $id. Watch: kubectl -n modelfleet exec deploy/temporal -- temporal workflow query -w $id --type status"
t workflow result -w "$id"
