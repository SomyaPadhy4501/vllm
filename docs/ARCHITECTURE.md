# ModelFleet architecture

A shared LLM serving platform. Apps keep one stable API while the models
behind it change. A new model version is loaded next to the old one,
earns traffic in small steps, and is rolled back on its own if it gets
worse. Apps never notice.

This file is the design: what each part does and why. How it runs on
cloud GPUs is in [PRODUCTION.md](PRODUCTION.md). How to run it is in the
[README](../README.md). It replaces the October 2026 blueprint; most of
that blueprint's control plane (Python, a PostgreSQL management API,
controller leases) was replaced by a Temporal workflow.

## What it must show

Under continuous traffic:

1. Deployment A serves everything behind the alias `assistant-default`.
2. Model B is uploaded as an immutable version: a pinned model commit,
   checksummed files, a fixed runtime image and settings.
3. B starts next to A. **A keeps serving the whole time**, and B gets no
   traffic until it reports ready.
4. B gets 5%, then 25%, 50% and 100% of traffic, each step only if B's
   error rate stayed under the limit.
5. A good B is promoted. A bad B is rolled back after one step, and only
   that step's share of users ever saw it.
6. The process running the rollout can crash at any point; the rollout
   carries on from the same step.

## Names

| Name | Meaning |
|---|---|
| **Alias** | The name apps ask for (`assistant-default`). Never a server address. |
| **Deployment** | One model version with its settings, e.g. `llm-v1`. Never edited after it starts; a change is a new deployment. |
| **Worker** | One running copy of a deployment. In Kubernetes, a deployment's Service is its worker address. |
| **Incarnation** | A random ID a worker picks at start, so a restarted worker is never mistaken for its old self. |
| **Route** | How an alias's traffic is split: deployments with weights adding up to 100, and a generation number. |
| **Generation** | A route version number that only goes up. Older ones are rejected (a *fencing token*). |

## The parts

```mermaid
flowchart LR
  Apps --> GW[Gateway]
  GW -->|weighted split| A[Deployment A]
  GW -->|weighted split| B[Deployment B]
  RW[Rollout worker] -->|admin API: weights, error counts| GW
  RW <-->|history| T[Temporal]
```

**Gateway** (`gateway/`, Go). The one front door. It looks up the alias,
picks a deployment by weight and a ready worker inside it, puts that
deployment's model name into the request, and streams the answer back
token by token. If the client hangs up, the request to the worker is
cancelled too. It health-checks every worker every 2 seconds and never
sends traffic to one that isn't ready. It counts requests and errors per
deployment; that's what rollouts judge. A small admin API on its own
port changes routes and reads counts.

**Rollout** (`rollout/`, Go + Temporal). A Temporal workflow,
`CanaryRollout`: wait for the new deployment to be ready, then for each
step publish the new split, wait (the *bake*), read the new
deployment's error count, and roll back if it's too high. Temporal saves
every step, so the workflow survives crashes of the process running it.
It can be aborted with a signal and inspected with a query.

**Model workers.** vLLM servers in production (`deploy/overlays/gpu`),
or the mock worker (`workers/mock/`) for tests: it streams fake tokens
and can start slowly, fail a share of requests, or cut streams short on
purpose.

**Why Temporal and not a hand-written controller.** A rollout runs for
minutes, waits on timers, calls services that fail, and must never be
left half-done. Writing that by hand means saving state to a database,
resuming after crashes, retries, and making sure two controllers don't
both act (leases). Temporal provides all of it; the workflow code reads
like a plain loop.

## Rules that keep it safe

- **Never move a stream between models.** A rollback changes where *new*
  requests go. Answers already streaming finish on the model they started on.
- **Retries must be harmless.** Temporal retries failed steps, so a route
  update can arrive twice or late. Routes carry a generation: the same
  one again is ignored, an older one is rejected with 409.
- **The gateway keeps serving without the control side.** If Temporal or
  the rollout worker is down, the gateway keeps the last route it was
  given. Rollouts pause; users notice nothing.
- **Workflow code is deterministic.** No clocks, random numbers or network
  calls in the workflow itself, so Temporal can replay it after a crash.
  Anything that touches the outside world is an *activity*.
- **A dead deployment gets no traffic.** If every worker of a deployment
  fails its health check, its share goes to the other deployments.

## Release policy

| | Now | Planned |
|---|---|---|
| Steps | 5% → 25% → 50% → 100%, configurable | |
| Judged on | Error rate per step: 5xx, unreachable worker, stream cut before `[DONE]` | + p95 time to first token, + answer quality on fixed test prompts |
| Minimum evidence | None: a step with no traffic rolls back | A minimum number of requests before judging; too little traffic pauses instead of failing |
| Abort | `abort` signal → immediate rollback | |
| After promotion | Old deployment keeps running until scaled down by hand | Keep it warm for a set window, then scale to 0 as the last workflow step |

A candidate at 5% can look healthy just because it's lightly loaded, so
full-load capacity must be checked before 100% (planned).

## Capacity

Side-by-side rollouts need room for both versions: weights, KV cache and
working memory. On a GPU cluster, the new version's pod waits until a
node with free GPUs exists (Karpenter adds one); the old version is never
stopped to make room. Details and memory numbers are in
[PRODUCTION.md](PRODUCTION.md).

## Security

| Built | Planned |
|---|---|
| Admin API on its own port, token required, reachable only from the rollout worker (NetworkPolicy) | API keys per app; tenant identity derived on the server, never from a header |
| Model workers reachable only from the gateway and rollout worker | TLS at the public edge (an ALB Ingress) |
| Weights pinned to a commit and checked against SHA256SUMS before loading | Per-tenant limits on request size, tokens, concurrency |
| Read-only S3 access through the pod's identity, no stored keys | Signed model provenance |
| Containers run as non-root with read-only filesystems (except vLLM) | |

Prompts and answers are never logged.

## Roadmap

| # | Milestone | Status |
|---|---|---|
| 1 | Mock worker: identity, SSE streaming, slow start, failure injection | Done |
| 2 | Gateway: routing by alias, streaming, cancellation, readiness checks, timeouts | Done |
| 3 | Canary rollouts as a Temporal workflow, crash-safe, with abort and status | Done |
| 4 | Kubernetes: images, local overlay, GPU overlay (vLLM, 2 GPUs per model), CI | Local overlay tested on kind; GPU overlay not yet run |
| 5 | Real GPU run: upload a model, deploy, roll out, measure start-up and serving | Next |
| 6 | Better gates: minimum sample, latency, answer quality | Planned |
| 7 | Tenant limits: per-app concurrency caps, 429 when full, so a noisy app can't starve others | Planned |
| 8 | Several gateways: routes in a shared store the gateways watch | Planned |
| 9 | Autoscaling vLLM replicas on queue length | Planned |

## Benchmarks: what to measure

Results come only from saved runs. Never present mock-worker timings as
inference performance, and always report admitted, rejected and failed
counts next to latency.

| Priority | Measure | Shows |
|---|---|---|
| 1 | A's p95 time to first token before and while B loads and takes traffic | Whether a rollout disrupts users |
| 2 | Rollback time (decision → no new requests to B) and interrupted streams | Release safety |
| 3 | Cold-start stages on a new GPU node (node, image, weights, load) | The real cost of adding capacity |
| 4 | Gateway overhead: vLLM directly vs. through the gateway, same load | The project's own cost |
| 5 | Each tenant's p95 wait while another floods (after milestone 7) | Fairness |

Keep the GPU, model, prompt and output lengths, and load fixed across
compared runs, and run each scenario more than once.
