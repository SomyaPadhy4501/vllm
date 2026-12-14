# Working agreement for Claude Code

The project owner's choices for how ModelFleet is built. The design is in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), production details in
[docs/PRODUCTION.md](docs/PRODUCTION.md).

## Language and layout

- Everything is Go: `gateway/`, `internal/routing/`, `rollout/` (Temporal
  workflow and worker), `workers/mock/`. Module path:
  `github.com/SomyaPadhy4501/modelfleet`.
- Prefer the Go standard library. Add a dependency only when clearly
  justified, and say why. (Temporal's SDK is the one big dependency.)
- Kubernetes config lives in `deploy/` (Kustomize: `base`, `overlays/local`,
  `overlays/gpu`).

## How to work

- Build deliberately, not by vibe-coding: small, commit-sized steps, each
  runnable with a verification command before the next begins.
- The owner is learning Go through this project. Before each step, briefly
  say what is being built and why it matters here. After it, explain any
  non-obvious Go concept it used (goroutines, channels, `context`,
  interfaces, pointers). Keep explanations short.
- Make surgical edits: only what the current step needs. No unrequested
  refactors or extra features.
- Pause after each step so the owner can review and ask questions.
- Never claim results that weren't measured. Resume numbers come only
  from saved runs; mock-worker timings are never inference performance.

## Testing on this PC (Windows)

- Windows Application Control blocks some of Go's test programs. Run
  `go vet ./...` and `go test ./...` in WSL (Ubuntu-24.04, Go at
  `~/.local/go/bin`), or rely on CI.
- `scripts/demo.sh` runs in WSL (the Temporal CLI is at `~/.local/bin`).
- Ask before starting Docker Desktop.

## Hardware

- The owner's GPU is an RTX 5070 Ti with 16 GB (Blackwell, sm_120): fine
  for small models only. The 2-GPU setup in `deploy/overlays/gpu` is for a
  cloud cluster.
