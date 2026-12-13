# ModelFleet

A small LLM serving platform. Clients call one **gateway**; the gateway
sends each request to a model **deployment**. When a new model version is
ready, a **canary rollout** moves traffic to it a little at a time and
moves it back if the new version starts failing.

The rollout is a [Temporal](https://temporal.io) workflow, so it survives
crashes: kill the process running it, start it again, and it carries on
from where it stopped.

The full design is in [ModelFleet_Architecture_Blueprint.md](ModelFleet_Architecture_Blueprint.md).
Workers here are mocks, so it runs on a laptop with no GPU.

## Files

| File | What it is |
|---|---|
| `workers/mock/main.go` | A fake model worker (can start slowly or fail on purpose) |
| `gateway/main.go` | The gateway, plus a small admin API to change routes and read stats |
| `internal/routing/routing.go` | The gateway's routing table |
| `rollout/workflow.go` | **The rollout workflow** (start reading here) |
| `rollout/activities.go` | The steps that call the gateway and workers |
| `rollout/worker/main.go` | The process that runs the workflow |
| `scripts/demo.sh` | Runs everything and shows a rollout end to end |

## Run the demo

```bash
brew install temporal   # Temporal CLI, includes a local server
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

## How a rollout works

1. Wait until the new deployment's workers are ready.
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

- A healthy candidate is promoted; a failing one is rolled back.
- The gateway ignores older routes.
- **Replay test:** `rollout/testdata` holds two real histories recorded
  from the demo. The test replays them against the current code, so if
  you change the workflow in a way that would break rollouts already
  running, it fails. (To make such a change safely, look up
  `workflow.GetVersion`.)

## Ideas to try next

- Add `pause` and `resume` signals.
- Also check latency, not just errors.
- Keep the old deployment running for a while after promotion, for fast rollback.
- Replace the mock workers with small vLLM models.
