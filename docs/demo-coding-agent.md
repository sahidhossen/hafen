# Demo: a coding agent on Hafen

This guide points an OpenAI-compatible coding agent at Hafen's router. The model is Qwen3.5-4B with tool calling. You watch Hafen scale it up under load and back to zero when the agent stops.

This guide is written from the code and has not been run end to end. The model name and memory numbers below are estimates. Check them on your first run.

## What it shows

- One endpoint, `/v1`, for the agent. The router picks the model by the `model` field.
- Tool calling works through the router, because `engine.args` passes the vLLM tool parser flags.
- A burst of long agent requests raises the queue depth, and the operator adds replicas (`ScaledUp`).
- When the agent is idle, the operator scales to zero (`ScaledToZero`). The next request is held by the router until a pod is ready (`ScaledFromZero`).

## What you need

Pick one path.

| | GPU cluster (recommended) | kind on CPU |
| --- | --- | --- |
| Hardware | One NVIDIA GPU per replica, 24 GB or more, with the NVIDIA device plugin | A machine with about 20 GiB of memory given to Docker |
| Speed | Usable for real tasks | Works, but each reply takes minutes |
| Pod request | `gpu: 1` | `gpu: 0`, `memory: 16Gi` |
| Disk | Cache volume, 20Gi by default | 15 GiB for images plus the model, and the 20Gi cache volume |

GPU pods run `vllm/vllm-openai:v0.34.0`. CPU pods run the pinned vLLM CPU image. Both come from the operator, so you do not set an image.

On the GPU path you also need the operator and router installed in the cluster. On the CPU path, `make dev` creates the kind cluster and does that for you. See [CONTRIBUTING.md](https://github.com/sahidhossen/hafen/blob/main/CONTRIBUTING.md#real-engine-test-local-only) for the local prerequisites (Docker, kind, kubectl).

### CPU memory

A 4B model in bf16 is about 8 GB of weights (4 billion parameters, 2 bytes each). The CPU profile splits a pod's memory like this:

```text
memory = 3 GiB baseline + weights + KV cache + headroom
default KV cache = (memory - 3 GiB) / 2
```

The default split is meant for small models. For 4B, set the KV cache yourself so the weights fit:

| Part | Size |
| --- | --- |
| vLLM CPU baseline (`CPUBaselineBytes`) | 3 GiB |
| Weights, bf16 | about 7.5 GiB |
| KV cache, `--kv-cache-memory-bytes 4294967296` | 4 GiB |
| Headroom for activations and `/dev/shm` | about 1.5 GiB |
| Pod memory request | `16Gi` |

Docker's VM must hold the pod and the rest of the cluster. On a Mac, give Docker or OrbStack at least 20 GiB.

Hafen sets `--max-model-len 8192` on CPU pods unless you pass your own. A coding agent sends long prompts, so this demo passes `--max-model-len 16384`. The KV cache must hold at least one sequence of that length, or vLLM will not start. How many bytes one token needs depends on the model's architecture. If vLLM reports that the cache is too small, raise `--kv-cache-memory-bytes` and the pod memory together. Each extra GiB of KV cache needs one extra GiB of memory, because you set the KV size directly. If you lower the memory instead, vLLM is OOM-killed in warmup.

## The ModelDeployment

GPU:

```yaml
apiVersion: serving.hafen.dev/v1alpha1
kind: ModelDeployment
metadata:
  name: qwen-coder
spec:
  runtime: vllm
  model:
    source: hf://Qwen/Qwen3.5-4B
    revision: main            # replace with a commit SHA from the model page to pin it
  engine:
    args:
      - --enable-auto-tool-choice
      - --tool-call-parser=qwen3_coder
      - --max-model-len=32768
  resources:
    gpu: 1
  scaling:
    minReplicas: 0
    maxReplicas: 3
    targetQueueDepth: 4
    scaleToZeroAfter: 5m
    coldStartTimeout: 600s
```

CPU on kind: replace `resources` and the context length.

```yaml
  engine:
    args:
      - --enable-auto-tool-choice
      - --tool-call-parser=qwen3_coder
      - --max-model-len=16384
      - --kv-cache-memory-bytes=4294967296
  resources:
    gpu: 0
    memory: 16Gi
  scaling:
    minReplicas: 0
    maxReplicas: 2          # each replica needs its own 16Gi, keep this at 1 if the VM is small
    targetQueueDepth: 4
    scaleToZeroAfter: 5m
    coldStartTimeout: 900s
```

Notes:

- `hf://Qwen/Qwen3.5-4B` is the repository id from the project spec. Open it on Hugging Face and confirm it before you apply the file. The model is not gated, so no token is needed.
- `model.revision` defaults to `main`. Pin a commit SHA for a repeatable demo.
- `coldStartTimeout` defaults to 180s. A first start downloads about 8 GB and loads it, so the default is too short. Requests held longer than this get a 503 with `Retry-After`.
- The tool parser flags are the ones vLLM documents for Qwen3.5 and Qwen3-Coder models. The weights must come from a repo that ships a matching chat template.
- The name must be DNS-1035 and at most 50 characters. The agent sends it as `model`.

Apply it and wait for the first pod. The first start downloads the weights into the cache volume.

```bash
kubectl apply -f qwen-coder.yaml
kubectl get md qwen-coder -w
```

With `minReplicas: 0` the operator may start at zero pods. The first request wakes it, so you can also send one request now to trigger the download (see the check below).

## Reach the router

The router is the `hafen-router` Service in `hafen-system`, port 80.

```bash
kubectl -n hafen-system port-forward svc/hafen-router 8080:80
```

Check that the model is listed and answers:

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen-coder","messages":[{"role":"user","content":"Say hi"}]}'
```

If the pod is at zero, this call waits while the pod starts. That is the hold. With a cold CPU pod, expect several minutes.

## Configure the agent

Any agent that speaks the OpenAI Chat Completions API works. Give it three values:

| Setting | Value |
| --- | --- |
| Base URL | `http://localhost:8080/v1` |
| Model | `qwen-coder` (the ModelDeployment name) |
| API key | any non-empty string, for example `unused`. The router does not check it. |

Many agents read the standard environment variables:

```bash
export OPENAI_BASE_URL=http://localhost:8080/v1
export OPENAI_API_KEY=unused
```

Then select the model `qwen-coder` in the agent's own settings. How you do that depends on the agent. The router serves `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings` and `GET /v1/models`. It has no Responses API route, so use the agent's chat-completions mode.

Set the agent's request timeout above `coldStartTimeout`, or the agent gives up before the router does.

## Give it a task

Use a repository you do not mind changing. A task that needs several tool calls and long context works best:

> Read the Go files in `internal/scaler`. Add a table-driven test for the case where the queue depth is zero and minReplicas is zero. Run `go test ./internal/scaler/...` and fix any failure.

The agent reads files, edits, runs tests and loops. Each step is a long request, so queue depth rises when you run several tasks at once. Open two or three agent sessions on different tasks to force a scale-up.

## Watch scaling

Use three terminals.

```bash
# 1. The ModelDeployment: phase, ready replicas, endpoint
kubectl get md qwen-coder -w

# 2. Scaling decisions, with the reason for each
kubectl get events -w --field-selector involvedObject.name=qwen-coder

# 3. Router metrics (the metrics port is not on the Service, so forward the Deployment)
kubectl -n hafen-system port-forward deploy/hafen-router 9090:9090
curl -s localhost:9090/metrics | grep -E 'hafen_router_(pending_requests|in_flight_requests|requests_total)'
```

`hafen_router_pending_requests` counts requests held while a model has no ready endpoint. `hafen_router_in_flight_requests` counts requests being served. `hafen_router_time_to_first_token_seconds` is the TTFT histogram.

## What to expect

| You do | You see |
| --- | --- |
| Send the first request to a model at zero | The request waits. Events show `ScaledFromZero`. `hafen_router_pending_requests` is above 0 until the pod is ready, then the reply comes back. |
| Run several agent sessions at once | Queue depth per pod passes `targetQueueDepth`. Events show `ScaledUp`, up to `maxReplicas`. |
| Stop the agents | After the scale-down delay (5m by default) replicas drop one at a time. Events show `ScaledDown`. |
| Wait `scaleToZeroAfter` with no traffic | Events show `ScaledToZero`, and `kubectl get md` shows 0 ready. |
| Send a request again | The router holds it and the cycle repeats. Weights are already in the cache volume, so the second start is faster. |

If a request is held longer than `coldStartTimeout`, the router answers 503 with `Retry-After`. If more than 1000 requests wait for one model, the router rejects the rest at once with 503. It does the same when the held requests of all models together pass 64 MiB.

On CPU, one replica can take minutes to answer a long prompt, so the queue builds quickly. That is a good way to see `ScaledUp`, but a second replica needs a second 16Gi of free memory, or its pod stays Pending.

## Clean up

```bash
kubectl delete md qwen-coder
```

On the kind path, `make kind-down` deletes the cluster.
