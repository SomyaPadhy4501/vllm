# Running ModelFleet on cloud GPUs

How ModelFleet runs in production: where the GPUs come from, how model
weights get from Hugging Face onto those GPUs, how a new model version
is rolled out, and how GPUs are given back when they're not needed.

The examples use **AWS EKS with Karpenter**, the most common setup. GKE
notes are at the end. The Kubernetes config described here is in
[`deploy/`](../deploy/); the section [What is built](#what-is-built-and-what-isnt)
says what has and hasn't been run.

## The picture

```mermaid
flowchart LR
  HF[Hugging Face] -- "1. publish-model.sh<br/>(once per version)" --> S3[(S3 model bucket<br/>models/MODEL/COMMIT/)]
  Apps[Apps] -- "POST /v1/chat/completions<br/>model: assistant-default" --> GW[Gateway]
  subgraph EKS cluster
    subgraph CPU nodes
      GW
      RW[Rollout worker x2]
      T[Temporal]
    end
    subgraph "GPU node: g6.12xlarge, 4x L4 24 GB"
      V1[llm-v1: vLLM<br/>GPUs 0+1]
      V2[llm-v2: vLLM<br/>GPUs 2+3]
      NVMe[(local NVMe<br/>model weights)]
    end
    K[Karpenter]
  end
  GW -- weighted split --> V1
  GW -- weighted split --> V2
  RW -- "admin API: set weights,<br/>read error counts" --> GW
  RW <--> T
  S3 -- "2. fetch-model<br/>(each pod start)" --> NVMe
  NVMe -- "3. vLLM loads<br/>onto 2 GPUs" --> V1
  K -- "adds and removes<br/>GPU nodes" --> V1
```

| Part | Where it runs | Why there |
|---|---|---|
| Gateway, rollout worker, Temporal | Small CPU nodes (e.g. 2x m7i.large) | Cheap, always on. They must keep working while GPU nodes come and go. |
| vLLM servers | GPU nodes from the Karpenter `gpu` pool | Created when a model needs GPUs, removed when empty. |
| Model weights | S3, same region as the GPUs | One copy per model version, never changed after upload. |
| Container images | GHCR (built by CI); mirror to ECR in-region for faster pulls | |
| Rollout history | Temporal | Survives crashes; see the README. |

## 1. Uploading a model ("publishing")

GPU nodes **never download from Hugging Face**. A model version is
uploaded once, by [`scripts/publish-model.sh`](../scripts/publish-model.sh):

1. Look up the exact Hugging Face commit the model points at now, and use
   that commit from then on. "Qwen3-32B" can change; commit `a1b2c3…` can't.
2. Download that commit.
3. Write `SHA256SUMS`: a checksum for every file.
4. Upload the files to `s3://<bucket>/models/<model>/<commit>/`, and
   `SHA256SUMS` **last**. A folder without `SHA256SUMS` is an unfinished
   upload, and a pod pointed at it fails its check instead of loading
   half a model.
5. Print the URI. It goes into the Deployment's `MODEL_URI`.

A folder is never overwritten. A new version means a new commit, which
means a new folder, so the version a pod loads is exactly the one that
was tested.

**Why not download from Hugging Face at pod start?** Rate limits and
outages there would stop your GPUs from starting; gated models would need
a Hugging Face token inside the cluster; and "the same model" could
silently change between two pods.

**Cost trap:** put an **S3 gateway VPC endpoint** in the cluster's VPC.
Without one, a 33 GB download from a private subnet goes through the NAT
gateway, which charges per GB processed, on every pod start. With it, S3
traffic in the same region is free.

## 2. Getting GPUs ("scaling up")

The GPU pool is defined in
[`deploy/cloud/aws/karpenter-gpu.yaml`](../deploy/cloud/aws/karpenter-gpu.yaml).
Nothing in the cluster asks for a GPU node directly. Instead:

1. A vLLM pod is created asking for `nvidia.com/gpu: 2`. No node has 2
   free GPUs, so the pod is **Pending**.
2. **Karpenter** sees the pending pod and launches an instance that fits:
   a **g6.12xlarge** (4x NVIDIA L4, 24 GB each, plus 4x 940 GB of local
   NVMe), or a g5.12xlarge (4x A10G) if none is available. One node fits
   two models of 2 GPUs each, which is exactly what a canary needs: the
   old version and the new one side by side.
3. The node boots **Bottlerocket**'s NVIDIA build, which ships the GPU
   driver and the device plugin. The device plugin tells Kubernetes the
   node has 4 `nvidia.com/gpu`, and the pod is scheduled.
4. The pod starts in three stages:

| Stage | What happens | Rough time\* |
|---|---|---|
| Node launch | EC2 starts the instance, it joins the cluster | 1–3 min |
| Image pull | The vLLM image is several GB | 1–3 min |
| `fetch-model` | `s5cmd` copies the weights from S3 to the local NVMe disk, many files in parallel | 30–90 s for 33 GB |
| `verify-model` | Every file is checked against `SHA256SUMS` | about 1 min |
| vLLM start | Load the weights onto the 2 GPUs, reserve the KV cache, warm up | 1–3 min |
| Ready | `/health` returns 200; the gateway's next check (every 2 s) starts sending traffic | seconds |

\* Estimates, not measurements. **Measure them** on your first run (the
pod events and vLLM's log have timestamps): they're real numbers for a
resume.

So a model on a **new node** takes roughly **5–10 minutes** to start; on
a node that already has the image, roughly **3–5 minutes**.

### Tensor parallelism: one model on 2 GPUs

`Qwen3-32B-FP8` is about 33 GB of weights. One L4 has 24 GB. vLLM's
`--tensor-parallel-size=2` splits **every layer** across the two GPUs:
each GPU holds half of every weight matrix, both work on every token,
and they combine their halves after each layer (an *all-reduce*, done by
NCCL). That's why the pod mounts a large `/dev/shm`: the two GPU
processes exchange data through shared memory.

Both GPUs must be **in the same machine**. L4s have no NVLink, so that
exchange goes over PCIe: fine for 2 GPUs, but to split across 4 or 8 you'd
want NVLink machines (p4d, p5). *Pipeline* parallelism (different layers on
different GPUs) is for models too big for one machine; it isn't needed here.

### GPU memory, per model (estimates)

With `--gpu-memory-utilization=0.90`, vLLM may use 90% of each GPU.

| | llm-v1: Qwen3-32B-FP8 | llm-v2: Qwen3-30B-A3B-FP8 |
|---|---|---|
| Usable on 2x L4 | 2 x 21.6 GB = 43.2 GB | 43.2 GB |
| Weights | about 33 GB | about 31 GB |
| Working memory, CUDA graphs | about 2–3 GB | about 2–3 GB |
| **Left for the KV cache** | **about 7–8 GB** | **about 9–10 GB** |
| KV cache per token | 64 layers x 8 KV heads x 128 x 2 (K and V) x 2 bytes = 256 KB | 48 x 4 x 128 x 2 x 2 = 96 KB |
| **Tokens in flight, all requests together** | **about 30,000** | **about 100,000** |

So llm-v1 can hold one 16k-token conversation plus a few short ones at
once. `--kv-cache-dtype=fp8` would roughly double that, at a small
quality cost worth measuring. vLLM prints the real number at startup
("GPU KV cache size: N tokens"); use that, not this table.

### Making starts faster (in order of payoff)

1. **Keep one GPU node warm.** Run a low-priority "placeholder" pod that
   asks for 2 GPUs. A real vLLM pod preempts it instantly, and Karpenter
   then launches a node for the placeholder in the background. This
   removes node launch from the critical path, for the price of idle GPUs.
2. **Images:** mirror the vLLM image to ECR in the same region, or bake it
   into a node volume snapshot so new nodes start with it.
3. **Weights:** vLLM can stream weights from S3 straight into GPU memory
   (`--load-format runai_streamer` with an `s3://` model path). Downloading
   and loading then overlap, and the local disk isn't needed.
4. **Keep weights across pod restarts** with a per-node cache (a DaemonSet
   and a host directory on the NVMe disk), so a restarted pod skips the
   download.

## 3. Rolling out a new model version

This is where the GPU lifecycle and the Temporal workflow meet:

1. Upload the new model (section 1) and add a Deployment for it
   (`llm-v2.yaml`): new name, new `MODEL_URI`, new `--served-model-name`.
   Running versions are never edited in place.
2. `kubectl apply`. If no node has 2 free GPUs, Karpenter adds one
   (section 2). **llm-v1 keeps serving everything meanwhile.**
3. Start the rollout: `scripts/k8s-rollout.sh llm-v1 llm-v2 qwen3-32b qwen3-30b-a3b`.
4. The workflow waits until llm-v2 answers `/health` (Temporal retries
   that check for up to `ready_timeout_seconds`, which the script sets to
   15 minutes to cover a cold node), then moves
   5% → 25% → 50% → 100% of traffic, checking llm-v2's error rate after
   each step. The gateway swaps the model name in each request, so apps
   keep sending `assistant-default`.
5. **Promoted:** scale llm-v1 to 0 (`kubectl scale deploy/llm-v1 --replicas=0`).
   Its 2 GPUs are now free; once a node has no GPU pods for 15 minutes,
   Karpenter removes it.
   **Rolled back:** traffic is back on llm-v1; scale llm-v2 to 0 instead.

If llm-v2's pod dies during the rollout, the gateway's health checks
stop sending it traffic within 2 seconds (its share goes back to llm-v1),
and the step's check rolls back: llm-v2 either got no traffic or failed
the requests it had in progress.

## 4. Giving GPUs back ("scaling down")

GPUs are billed per second while the node exists, so idle ones must go:

- **Empty nodes are removed** 15 minutes after their last GPU pod
  (`consolidationPolicy: WhenEmpty`). The 15 minutes stop a node from
  being removed and re-created during a deploy.
- **Running models are never moved to save money.** vLLM pods carry
  `karpenter.sh/do-not-disrupt`, and the pool never squeezes pods onto
  fewer nodes, because each move would cost minutes of reloading.
- **Planned replacement:** nodes expire after 30 days (`expireAfter`) to
  pick up OS and driver fixes. Do it like a rollout: start the model on a
  new node, move traffic, then remove the old pod.
- **A hard cap:** `limits: nvidia.com/gpu: 8` stops a bug from launching
  unlimited GPU nodes.
- **No Spot GPUs** for serving: Spot can take a node with 2 minutes'
  notice, less than one model start.

## 5. Security

| Concern | How it's handled |
|---|---|
| Reading weights | The `model-loader` ServiceAccount gets read-only S3 access through EKS Pod Identity. No keys stored anywhere. |
| Changing routes | Admin API on its own port, reachable only from the rollout worker (NetworkPolicy), and it needs a token. |
| Reaching models | Only the gateway and the rollout worker can reach vLLM pods (NetworkPolicy). |
| Tampered or partial weights | `SHA256SUMS` check before vLLM loads anything. |
| Images | Built by CI, tagged with the commit (`sha-xxxxxxx`). Pin those tags in production. |
| Public endpoint | **Not built yet.** Put an ALB Ingress with TLS in front of the gateway, plus API keys per app. |

## What is built and what isn't

| | Status |
|---|---|
| Gateway: readiness checks, model-name swap, error counting, admin token, graceful shutdown | Built, unit-tested |
| Temporal canary rollouts, crash recovery | Built, tested (including replay tests) |
| Kubernetes config, local overlay | Tested on kind: both rollouts under traffic, rollout workers deleted mid-rollout, network rules |
| Kubernetes config, GPU overlay and Karpenter pool | Written and schema-checked; **not yet deployed** |
| `k8s-local.sh`, `k8s-rollout.sh` | Run on kind |
| `publish-model.sh` | Written; **not yet run** |
| Several gateway replicas | Not built: routes live in one gateway's memory. Next step: keep routes in a shared store (a ConfigMap the gateways watch, or Postgres) |
| Autoscaling on load | Not built. Next step: KEDA scaling vLLM replicas on its `vllm:num_requests_waiting` metric |
| Scaling the old version to 0 after a rollout | Manual. Next step: a final workflow activity |
| Latency and answer-quality gates | Not built: rollouts judge errors only |

## On GKE instead

- **GPU machine:** `g2-standard-24` has exactly **2 L4 GPUs**, one model per node.
- GKE taints GPU nodes `nvidia.com/gpu=present:NoSchedule` and adds the
  toleration to pods that ask for GPUs itself. Change the `nodeSelector`
  to `cloud.google.com/gke-accelerator: nvidia-l4`.
- Node autoscaling comes from the node pool's autoscaler (or node
  auto-provisioning) instead of Karpenter.
- Store weights in GCS and give the pod access with Workload Identity;
  vLLM's streamer also reads `gs://` paths.
