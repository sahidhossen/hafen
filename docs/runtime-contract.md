# Runtime contract

A `custom` runtime lets you serve any model with your own container image. This page lists what Hafen gives that container, what the container must provide, and walks through Hugging Face Text Embeddings Inference (TEI) as a working example. The reasoning behind the contract is in [ADR 0008](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0008-runtime-contract.md), [0012](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0012-served-model-name-for-custom-runtimes.md) and [0014](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0014-weight-download-init-container.md).

A minimal custom runtime:

```yaml
apiVersion: serving.hafen.dev/v1alpha1
kind: ModelDeployment
metadata:
  name: my-model
spec:
  runtime: custom
  model:
    source: hf://my-org/my-model
    revision: main
  engine:
    image: registry.example.com/my-server:1.0   # required
    port: 8000                                   # default 8000
    healthPath: /healthz                         # default /healthz
    queueDepthMetric: my_queue_size              # needed to scale
```

## What Hafen gives the container

```mermaid
flowchart LR
    init["init container<br/>download-weights"] -- "fills" --> pvc[("weight cache PVC<br/>/models")]
    pvc --> server["your container"]
    router["router"] -- "POST /v1/..." --> server
    op["operator"] -- "GET /metrics" --> server
    kubelet["kubelet"] -- "GET healthPath" --> server
```

**Weights on disk before the container starts.** An init container downloads the model from Hugging Face into the weight cache and writes a `.hafen-complete` marker. Your container never needs to download anything, and has no Hugging Face token (only the init container gets `hfTokenSecretRef`). The weight cache PVC is mounted at `/models`.

**Environment variables.** Hafen sets these on every custom container:

| Variable | Value | Example |
| --- | --- | --- |
| `MODEL_PATH` | Directory with the downloaded model | `/models/hf/Qwen/Qwen3-Embedding-0.6B/97b0c614...` |
| `SERVED_MODEL_NAME` | The ModelDeployment name | `qwen3-embedding` |
| `MODEL_ID` | The Hub id, `<org>/<name>` | `Qwen/Qwen3-Embedding-0.6B` |
| `MODEL_REVISION` | `model.revision`, `main` when unset | `97b0c614...` |

`MODEL_PATH` is always `/models/hf/<org>/<name>/<revision>`. Stable and canary versions get different directories. Only `hf://<org>/<name>` model sources are supported.

`engine.args` are passed to the container as is. Kubernetes expands `$(MODEL_PATH)` and the other variables above inside them.

**Security context.** The container runs with all Linux capabilities dropped, no privilege escalation and the runtime default seccomp profile. Hafen sets neither `runAsNonRoot` nor a read-only root filesystem, so the image's own user applies. The pod has no Kubernetes API token. `/dev/shm` is a memory-backed volume.

## What the container must provide

### Listen port

Listen on `engine.port`, 8000 by default. Hafen sends the router's requests, the health probes and the metrics scrape to this one port.

`engine.args` must not set `--port` or `--port=...`. The validation rejects it with `args must not set --port; use engine.port`. If your image fixes its port through an environment variable or a default, set `engine.port` to match it (see the TEI example).

### OpenAI-compatible endpoints

The router proxies exactly these requests, and answers `404` for any other path:

| Request | Use |
| --- | --- |
| `POST /v1/chat/completions` | chat |
| `POST /v1/completions` | text completion |
| `POST /v1/embeddings` | embeddings |

`GET /v1/models` is answered by the router itself from the ModelDeployments, not by your server. Still report `SERVED_MODEL_NAME` from your own `/v1/models`, as OpenAI clients and some servers check it.

The router reads the `model` field of the JSON body and picks the ModelDeployment with that name (or `<namespace>/<name>`). It rewrites a namespace-qualified name to the bare name before forwarding. Your server must therefore accept `SERVED_MODEL_NAME` as the `model` value and must not reject it as unknown.

Streaming is optional. If your server answers with `Content-Type: text/event-stream`, the router flushes each write at once and records time to first token at the first event that carries generated output. A response that is not a stream is timed at the response headers, so for non-streaming servers the figure includes the whole request. That is normal for embeddings.

### Health endpoint

`GET <healthPath>` returns `200` once the model is loaded. `healthPath` defaults to `/healthz` and must start with `/`.

Hafen uses it for all three probes, every 10 seconds:

| Probe | Failure threshold | Effect |
| --- | --- | --- |
| startup | `scaling.coldStartTimeout` divided by 10s (default 180s, so 18) | the kubelet restarts the container |
| readiness | 3 | the pod leaves the router's endpoints |
| liveness | 6 | the kubelet restarts the container |

Readiness and liveness time out after 5 seconds. Do not return `200` before the model can serve, and keep the endpoint answering under load. If loading takes longer than 180 seconds, raise `scaling.coldStartTimeout`.

### Graceful shutdown

When a pod is removed by a scale down or a rollout, the container first gets a `preStop` sleep of 10 seconds while it keeps serving, so the router stops sending to it before shutdown starts. Then the container receives `SIGTERM`. Finish the requests already in flight, including open streams, and exit. The pod's `terminationGracePeriodSeconds` is 60, so anything still running 50 seconds after `SIGTERM` is killed. The vLLM server already shuts down this way.

The sleep uses the native `lifecycle.preStop.sleep` action, which needs no shell in the image and requires Kubernetes 1.30 or later.

### Prometheus metrics

`GET /metrics` in the Prometheus text format, on the same port. The operator scrapes every ready pod, with a 2 second timeout.

Scaling needs one gauge that counts requests waiting in your server, per pod. Name it with `engine.queueDepthMetric`. The value should be the number of requests accepted but not yet being processed, so 0 when idle. Hafen sums every series with that name in the pod, ignores labels, and skips `NaN` and infinite values. Then it aims for `scaling.targetQueueDepth` waiting requests per pod (default 5).

If `queueDepthMetric` is unset, the operator reads the queue as 0. The model serves, but it never scales up. If it is set and a ready pod serves metrics but none named `queueDepthMetric`, the queue also counts as 0, and the operator emits one `QueueMetricMissing` Warning event on the ModelDeployment naming the metric and the pods, once until the metric comes back. A pod whose `/metrics` is still empty, as TEI's is until its first request, is not warned about.

Hafen reads no other metric from a custom runtime. Idle detection for `scaling.scaleToZeroAfter` sees traffic through this gauge and through the router: its pending count, its per-model request counter and its in-flight request count. So a server whose queue is always empty at scrape time stays up while requests reach it through the router, including one long request that has not finished yet. Requests sent straight to the pod, around the router, are not seen.

## Optional

| Field | Default | When to set it |
| --- | --- | --- |
| `engine.args` | none | flags for your server, at most 64 |
| `engine.port` | 8000 | your image listens elsewhere |
| `engine.healthPath` | `/healthz` | your health route differs |
| `engine.queueDepthMetric` | none | always, for autoscaling |
| `scaling.coldStartTimeout` | 180s | slow model load |
| `resources.memory` | none | sets both request and limit |
| `resources.gpu` | 0 | GPUs per pod |

## Checklist

- [ ] The image runs without network access to the Hugging Face Hub, and loads the model from `MODEL_PATH`.
- [ ] It does not read `MODEL_ID` as a model to download.
- [ ] It listens on `engine.port`, and `engine.args` does not set the port.
- [ ] `healthPath` returns 200 only once the model is loaded.
- [ ] `/models/hf/...` is the only place it needs to read. Any other directory it writes to is writable by the image's user.
- [ ] `POST /v1/chat/completions`, `/v1/completions` or `/v1/embeddings` accepts `SERVED_MODEL_NAME` as `model`.
- [ ] `/metrics` exposes a queue depth gauge, and `queueDepthMetric` names it.
- [ ] It works with all capabilities dropped.
- [ ] On `SIGTERM` it finishes in-flight requests within 50 seconds and exits.

## Worked example: TEI

[`examples/tei-embeddings/modeldeployment.yaml`](https://github.com/sahidhossen/hafen/blob/main/examples/tei-embeddings/modeldeployment.yaml) serves Qwen3-Embedding-0.6B on TEI's CPU image, with no wrapper code. TEI already speaks the OpenAI embeddings API and exposes Prometheus metrics. Each part of the file, against the contract:

```yaml
spec:
  runtime: custom
  model:
    source: hf://Qwen/Qwen3-Embedding-0.6B
    revision: 97b0c614be4d77ee51c0cef4e5f07c00f9eb65b3
```

The init container downloads this revision to `/models/hf/Qwen/Qwen3-Embedding-0.6B/97b0c614...` and exports that path as `MODEL_PATH`. A commit hash pins the weights. A branch such as `main` is frozen at the commit of its first download ([ADR 0014](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0014-weight-download-init-container.md)).

```yaml
  engine:
    image: ghcr.io/huggingface/text-embeddings-inference:cpu-1.9.4
```

`engine.image` is required for `custom`. TEI publishes a separate CPU image for arm64, `cpu-arm64-1.9.4`. Use it on Apple Silicon nodes.

```yaml
    args:
      - --model-id=$(MODEL_PATH)
```

TEI reads the `MODEL_ID` environment variable as the model to load. Hafen sets `MODEL_ID` to the Hub id, so without this flag TEI would try to download the model itself. The flag overrides the variable and points TEI at the local directory instead. Any server that treats `MODEL_ID` as a download request needs the same fix.

```yaml
      - --max-batch-tokens=2048
      - --dtype=float16
```

Both are TEI settings, not Hafen's. The default batch of 16384 tokens makes warmup on CPU allocate attention buffers of many GiB, so inputs longer than 2048 tokens are truncated. The checkpoint is bfloat16 and TEI widens it to float32 on CPU, which runs out of 3Gi in warmup. `float16` avoids that.

```yaml
    port: 80
    healthPath: /health
    queueDepthMetric: te_queue_size
```

The TEI image sets `PORT=80`, and `engine.args` cannot set a port, so `engine.port` matches the image. TEI's health route is `/health`, not Hafen's default `/healthz`. `te_queue_size` is TEI's gauge of requests waiting for a batch. It is the queue depth metric, and it is what the operator scales on.

TEI reads `SERVED_MODEL_NAME` as the model id of its OpenAI-compatible API, so it accepts `qwen3-embedding` in the `model` field without an extra flag.

```yaml
  resources:
    gpu: 0
    memory: 3Gi
  cache:
    size: 3Gi
  scaling:
    minReplicas: 1
    maxReplicas: 2
    targetQueueDepth: 4
```

The pod uses about 1.5 GiB once warm. 3Gi leaves room for warmup and full batches, and is both request and limit. The cache holds one copy of the weights. With `targetQueueDepth: 4`, the operator adds the second pod when more than four requests wait per pod.

Try it:

```bash
kubectl apply -f examples/tei-embeddings/modeldeployment.yaml
kubectl wait modeldeployment/qwen3-embedding --for=condition=Ready --timeout=15m
curl -s http://localhost:8080/v1/embeddings \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3-embedding","input":"Hafen is a harbour for models."}'
```

The router must be reachable on port 8080, for example with `kubectl -n hafen-system port-forward svc/hafen-router 8080:80`. The example's [README](https://github.com/sahidhossen/hafen/blob/main/examples/tei-embeddings/README.md) has the full steps.

## Troubleshooting

**The pod is not ready.**

```bash
kubectl describe pod -l hafen.dev/model-deployment=<name>
kubectl logs <pod> -c download-weights
kubectl logs <pod>
```

- Stuck in `Init`: the weight download is running or failed. A directory that has files but no `.hafen-complete` marker makes the init container fail on purpose.
- Restarting with probe failures: check that `healthPath` and `engine.port` match what the server really serves. A server on another port fails every probe.
- Restarting during load, with the startup probe failing: loading takes longer than `scaling.coldStartTimeout`. Raise it.
- `OOMKilled`: raise `resources.memory`. The TEI example failed this way before `--dtype=float16`.
- The server tries to reach `huggingface.co`: it read `MODEL_ID`. Pass `$(MODEL_PATH)` explicitly.

**The model never scales.**

- `engine.queueDepthMetric` is unset, or does not match a metric name on `/metrics`. Check from inside the cluster: `kubectl exec <pod> -- curl -s localhost:<port>/metrics | grep <name>`. A missing metric counts as 0. When `/metrics` serves other series, a `QueueMetricMissing` Warning event names the metric and the pods (`kubectl describe modeldeployment <name>`).
- The gauge is always 0 because the server answers faster than the queue builds. Lower `scaling.targetQueueDepth`.
- `kubectl get events --field-selector reason=ScaledUp` shows the queue depth behind each decision.

**The router answers 404.**

- `model` does not match a ModelDeployment name. The body of the error says the model was not found.
- The path is not one of the three above. Rerank, tokenize and other routes are not proxied.
- A `400` about an ambiguous model means two namespaces have a ModelDeployment with that name. Use `<namespace>/<name>` as the model.

**The router answers 200 but the server rejects the request.** The server does not accept `SERVED_MODEL_NAME` as the `model` value. Check that it reads the variable, or pass it in `engine.args` with `$(SERVED_MODEL_NAME)`.
