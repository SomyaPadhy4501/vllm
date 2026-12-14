#!/usr/bin/env bash
# Run the whole system on a local Kubernetes cluster (kind), no GPU:
# gateway, rollout worker, Temporal and three mock model deployments.
#
# Needs: Docker running, kind and kubectl.
#   scripts/k8s-local.sh          # create the cluster (once), build, load, deploy
#   scripts/k8s-local.sh delete   # remove the cluster
set -euo pipefail
cd "$(dirname "$0")/.."
cluster=modelfleet

if [[ ${1:-} == delete ]]; then
  kind delete cluster --name "$cluster"
  exit 0
fi

kind get clusters | grep -qx "$cluster" || kind create cluster --name "$cluster"

for app in gateway:gateway rollout-worker:rollout/worker mock-worker:workers/mock; do
  name=${app%%:*} path=${app#*:}
  docker build --build-arg APP="$path" -t "modelfleet/$name:dev" .
  kind load docker-image --name "$cluster" "modelfleet/$name:dev"
done

kubectl apply -k deploy/overlays/local
# Pods keep the old image when the tag ("dev") hasn't changed, so restart them.
kubectl -n modelfleet rollout restart deployment gateway rollout-worker mock-a mock-b mock-c
kubectl -n modelfleet rollout status deployment --timeout=180s

cat <<'MSG'

Running. In other terminals:
  kubectl -n modelfleet port-forward svc/gateway 8080:80        # chat API
  kubectl -n modelfleet port-forward svc/temporal 8233:8233     # Temporal UI
Then:
  curl -N localhost:8080/v1/chat/completions -d '{"model":"assistant-default","max_tokens":5}'
  scripts/k8s-rollout.sh A B      # canary from A to B (promoted)
  scripts/k8s-rollout.sh B C      # canary from B to C (C fails, rolled back)
MSG
