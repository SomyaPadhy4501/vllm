# ModelFleet

A small LLM serving platform. Apps call one **gateway** with a stable
model name (`assistant-default`); the gateway sends each request to a
model **deployment**, a vLLM server that can span several GPUs. When a new
model version is ready, a **canary rollout** moves traffic to it a little
at a time and moves it back if the new version starts failing.

- The rollout is a [Temporal](https://temporal.io) workflow, so it
  survives crashes: kill the process running it, start it again, and it
  carries on from where it stopped.
- It runs on **Kubernetes**: locally on kind with mock workers (no GPU),
  or on a GPU cluster where each model is split across **2 GPUs** with
  vLLM's tensor parallelism.
- The design: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). How it runs
  in production (GPU nodes, model downloads, scaling down):
  [docs/PRODUCTION.md](docs/PRODUCTION.md).

## Files

| File | What it is |
|---|---|
| `gateway/` | The gateway: proxy and streaming (`proxy.go`), worker health checks (`health.go`), admin API (`admin.go`) |
| `internal/routing/routing.go` | The gateway's routing table: weights, ready workers, generations |
| `rollout/workflow.go` | **The rollout workflow** (start reading here) |
| `rollout/activities.go` | The steps that call the gateway and workers |
| `rollout/worker/main.go` | The process that runs the workflow |
| `workers/mock/main.go` | A fake model worker (can start slowly or fail on purpose) |
| `Dockerfile` | One image per program (`--build-arg APP=...`) |
| `deploy/base/` | Kubernetes: gateway, rollout worker, Temporal, network rules |
| `deploy/overlays/local/` | + three mock model deployments, for kind |
| `deploy/overlays/gpu/` | + two vLLM deployments on 2 GPUs each |
| `deploy/cloud/aws/karpenter-gpu.yaml` | GPU nodes on EKS: created on demand, removed when empty |
| `scripts/demo.sh` | Everything as plain processes, one rollout that survives a crash, one rolled back |
| `scripts/k8s-local.sh`, `scripts/k8s-rollout.sh` | The same on a local Kubernetes cluster |
| `scripts/publish-model.sh` | Upload a model from Hugging Face to S3, pinned and checksummed |

## The gateway

- **Ports:** `8080` serves `POST /v1/chat/completions` (OpenAI format) and
  `/healthz`, `/readyz`. `8081` is the admin API the rollout uses; set
  `ADMIN_TOKEN` to require `Authorization: Bearer <token>`.
- **Only ready workers get traffic.** It checks every worker's `/health`
  every 2 seconds. If a deployment has no ready worker, its share of
  traffic goes to the others; if none is ready, the client gets a 503
  with `Retry-After`.
- **Apps only know the alias.** Each deployment in a route can name the
  model its vLLM server serves (`"model": "qwen3-32b"`); the gateway
  puts it in the request.
- **Errors are counted per deployment** for the rollout to judge: a 5xx,
  an unreachable worker, or a stream that stops before `data: [DONE]`.
  A client hanging up doesn't count.
- **Graceful shutdown:** on SIGTERM it fails `/readyz`, then lets
  running streams finish (up to `-drain-timeout`).

## Run the demo (no Kubernetes)

```bash
brew install temporal   # or: the Temporal CLI from https://temporal.download
./scripts/demo.sh       # watch it at http://localhost:8233
```

It does two rollouts under steady traffic:

1. **A → B.** At 25% it kills the rollout worker with `kill -9` for 10
   seconds. Traffic keeps flowing. When the worker comes back, the
   rollout continues and B gets promoted.
2. **B → C.** C fails 20% of its requests, so after the first step the
   rollout sends all traffic back to B.

While a rollout runs you can also try:

```bash
temporal workflow query  -w rollout-a-to-b --type status          # where is it?
temporal workflow signal -w rollout-a-to-b --name abort --input '"bad answers"'   # roll back now
```

## Run it on Kubernetes

**Locally, no GPU** (needs Docker, [kind](https://kind.sigs.k8s.io) and kubectl):

```bash
./scripts/k8s-local.sh            # cluster, images, deploy
kubectl -n modelfleet port-forward svc/gateway 8080:80 &
curl -N localhost:8080/v1/chat/completions -d '{"model":"assistant-default","max_tokens":5}'
./scripts/k8s-rollout.sh A B      # promoted
./scripts/k8s-rollout.sh B C      # rolled back
```

**On GPUs** (EKS): follow the steps at the top of
`deploy/overlays/gpu/kustomization.yaml`, then

```bash
kubectl apply -f deploy/cloud/aws/karpenter-gpu.yaml
kubectl apply -k deploy/overlays/gpu
./scripts/k8s-rollout.sh llm-v1 llm-v2 qwen3-32b qwen3-30b-a3b
```

[docs/PRODUCTION.md](docs/PRODUCTION.md) explains what happens: where
the GPUs come from, how the weights get onto them, and what each step costs
in time.

## How a rollout works

1. Wait until the new deployment's workers are ready (up to
   `ready_timeout_seconds`, default 5 minutes).
2. For each step (5%, 25%, 50%, 100%): send that share of traffic to the
   new deployment, wait a while ("bake"), then check its error rate.
   Too many errors → send everything back to the old deployment.
3. All steps passed → the new deployment gets 100%.

### Two ideas worth knowing

**Workflows must be deterministic.** After a crash, Temporal re-runs the
workflow code against its saved history to rebuild its state. So the
code must make the same choices every time: no `time.Now()`, no random
numbers, no network calls inside the workflow. Network calls go in
activities, and waiting uses Temporal timers.

**Retries can arrive late, so routes have a generation number.** Temporal
retries a failed activity, so the same "change the route" call can reach
the gateway twice, or arrive after a newer one. Each route has a
generation that only goes up. The gateway ignores anything older than
the route it has (HTTP 409). This idea is called a *fencing token*.

## Tests

```bash
go test ./...
```

- Gateway: model-name swap, failures counted (5xx, stream cut short),
  503 when no worker is ready, health checks, admin token.
- Routing: only ready workers get traffic and weights still hold; bad
  routes are rejected; older routes are ignored.
- Rollout: a healthy candidate is promoted; a failing one is rolled back.
- **Replay test:** `rollout/testdata` holds two real histories recorded
  from the demo. The test replays them against the current code, so if
  you change the workflow in a way that would break rollouts already
  running, it fails. (To make such a change safely, look up
  `workflow.GetVersion`.)

CI (`.github/workflows/ci.yml`) also schema-checks the Kubernetes config
and, on `master`, pushes the images to `ghcr.io`.

On Windows, Application Control may block Go's test programs; run the
tests in WSL instead.

## Ideas to try next

- Keep routes in a shared store so several gateways can run.
- Scale vLLM replicas on queue length (KEDA and `vllm:num_requests_waiting`).
- Also check latency and answer quality, not just errors.
- Scale the old deployment to 0 as the workflow's last step.
- Add `pause` and `resume` signals.
