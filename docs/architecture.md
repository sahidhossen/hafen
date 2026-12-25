# Architecture

This page describes how Hafen is built. Hafen is alpha: the API is `v1alpha1` and may change before v1. The reasons behind each choice are recorded as [architecture decisions](https://github.com/sahidhossen/hafen/blob/main/docs/adr/README.md).

## Overview

Hafen has two components and one custom resource:

- **`ModelDeployment`**, a namespaced custom resource that describes one model: which runtime serves it, where its weights come from, how it scales and how new versions roll out.
- **The operator**, a controller that turns each `ModelDeployment` into pods, Services and a weight cache, and decides how many replicas run and how traffic is split.
- **The router**, a small reverse proxy that gives every model one OpenAI-compatible endpoint. It sends each request to the right model and version, and holds requests while a model scales up from zero.

```mermaid
flowchart TB
    apps["Applications<br/>(one OpenAI-compatible URL)"] --> router
    md["ModelDeployment"] --> op
    router["Router<br/>routes by model, splits stable and canary,<br/>holds requests at zero"]
    op["Operator<br/>creates workloads,<br/>decides scaling and rollout"]
    router --> stable["Model server pods<br/>(stable)"]
    router --> canary["Model server pods<br/>(canary)"]
    op -- "manages" --> stable
    op -- "manages" --> canary
    stable -- "/metrics" --> op
    canary -- "/metrics" --> op
    router -- "pending requests" --> op
    cache[("Weight cache<br/>(PersistentVolumeClaim)")] --> stable
    cache --> canary
    stable -. "optional" .-> prom["Prometheus + Grafana"]
    canary -.-> prom
```

Hafen needs no service mesh, Gateway API implementation, KEDA or Prometheus adapter.

## Request path

1. An application sends an OpenAI-style request, for example `POST /v1/chat/completions`, to the router's Service.
2. The router reads the `model` field and looks up the matching `ModelDeployment`.
3. It picks the stable or canary version using the traffic weights in the resource's status.
4. It forwards the request to a ready pod of that version, found through EndpointSlices. Streaming responses are passed through as they arrive.

```mermaid
sequenceDiagram
    participant App
    participant Router
    participant Pod as Model server pod
    App->>Router: POST /v1/chat/completions {"model": "support-bot"}
    Router->>Router: find ModelDeployment, pick stable or canary by weight
    Router->>Pod: forward request
    Pod-->>Router: streamed tokens
    Router-->>App: streamed tokens
```

The router watches `ModelDeployment` resources and EndpointSlices itself, so nothing pushes configuration to it. It runs with two replicas and keeps no state that needs sharing.

## Control path

The operator reconciles each `ModelDeployment`:

1. It creates a weight cache PersistentVolumeClaim for the model. An init container in the first pod of each model version downloads the weights into it once, so later pods load from disk.
2. It creates a Deployment and Service for the stable version and, during a rollout, for the canary version. Pod settings come from the runtime (image, arguments, port, health and metrics endpoints).
3. On a regular interval it scrapes each pod's `/metrics` endpoint and the router's pending request count, decides the replica count, and runs the canary analysis.
4. It writes the result to the resource's status: phase, replica counts per version, traffic weights, the endpoint URL, conditions and the last rollout result.
5. It records a Kubernetes event for every scaling step and rollout decision, with the numbers behind it.

The operator reads metrics directly from pods and the router. Prometheus is optional and only used for dashboards.

## Autoscaling

Hafen scales on how many requests are waiting, because that is what users feel. GPU or CPU usage is a poor signal for LLM serving.

Each interval the operator computes the desired replica count:

1. Divide the waiting requests, summed across pods plus the requests the router holds, by `scaling.targetQueueDepth`, rounding up.
2. If any pod's KV cache usage is above `scaling.maxKvCacheUsage`, add one replica.
3. Clamp the result between `minReplicas` and `maxReplicas`.

The router holds requests only while no pod can serve the model, so this matters during a cold start: a single held request scales a model from zero to one replica, and a burst of held requests starts the pods it needs at once instead of one pod at a time.

Held requests keep their bodies in the router's memory, so each router pod caps them: 1000 requests per model and 64 MiB of bodies for all models together. Requests over a cap get 503 with `Retry-After`. They do not count as demand, so a model whose requests are all refused starts only when a retry fits.

Scaling up happens immediately. Scaling down waits until demand has stayed lower for five minutes, then removes one pod at a time, so the cost of loading a model is not paid twice. With no traffic for `scaleToZeroAfter`, the model scales to zero. Traffic is any running or waiting request, a rising request counter on a vLLM pod, or a rising per-model request counter or a request in flight on a router pod, so a custom runtime that answers fast and never queues stays up while it serves.

```mermaid
sequenceDiagram
    participant App
    participant Router
    participant Operator
    participant Pod as New pod
    App->>Router: request for a model at zero replicas
    Router->>Router: hold request, report pending count
    Operator->>Router: scrape pending requests
    Operator->>Pod: scale Deployment to 1
    Pod-->>Router: endpoint becomes ready
    Router->>Pod: forward held request
    Pod-->>App: response
    Note over Router: if no pod is ready within coldStartTimeout,<br/>return 503 with Retry-After
```

## Canary rollout and rollback

Setting `rollout.canary` starts a rollout. The new version gets a small share of traffic (`rollout.canary.weight`), and the operator checks its health every `rollout.analysis.interval`:

- p95 time to first token against `maxP95TTFT`
- error rate against `maxErrorRatePercent`
- canary pods ready and not crash looping

```mermaid
flowchart LR
    start["Canary starts<br/>with its traffic share"] --> limits{"Within limits?"}
    limits -- "no" --> rollback["Roll back<br/>canary to 0%, pods removed,<br/>event recorded"]
    limits -- "yes" --> healthy{"Healthy for<br/>promoteAfter?"}
    healthy -- "not yet" --> limits
    healthy -- "yes" --> promote["Promote<br/>canary becomes stable"]
```

The canary runs one pod next to the stable version, with its own Deployment, Service and `hafen.dev/version: canary` label, so the autoscaler only ever measures and scales stable pods. When the stable version scales to zero, the canary scales to zero with it, so an idle model does not keep a GPU busy. The router holds requests for both versions while the stable version wakes up, and the canary gets its traffic share back once its pod is ready again.

The operator measures the canary from the router, not from the canary pods. Every router pod reports per-version request, error and time to first token series, and each check takes the growth of the canary series since the previous check, pod by pod, so a router that restarts and resets its counters cannot hide or invent traffic. Too few requests are carried over to the next check rather than judged, so low traffic delays a promotion but never causes one. The analysis state lives in `status.analysis`, so an operator restart only costs one interval.

A single breach rolls the canary back: its weight goes to 0 at once, its pods are removed, the phase turns `RolledBack`, the `CanaryHealthy` condition names the metric that failed, and a `RolledBack` warning event carries the numbers. A rollback is never retried automatically; changing the canary spec starts a new rollout.

For a worked example and how to read status and events, see the [canary rollout guide](canary-rollouts.md).

On promotion the stable Deployment switches to the canary's model, traffic goes to 100% stable and the canary is removed. The operator never writes the spec, so GitOps tools stay in charge of it ([ADR 0013](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0013-status-only-promotion.md)). `status.lastRollout` records the promoted model and the `spec.model` it replaced, and the promoted model keeps serving for as long as `spec.model` is unchanged, whether `rollout.canary` stays, changes weight or is removed. Updating `spec.model` to the promoted version leaves the pods untouched; setting it to any other model rolls that model out. A decision is keyed on the canary's model only, so changing the weight never restarts or undoes it.

## Runtimes

The operator needs three things from a model server: a serving port, a health endpoint and a Prometheus `/metrics` endpoint with a queue depth metric. A ready pod whose metrics have other series but none of that metric gets a `QueueMetricMissing` warning event naming the pod and metric, once until the metric appears again, since its queue would otherwise count as empty. Hafen ships two runtimes:

- **`vllm`**, using the official vLLM images, including the CPU image for testing without a GPU.
  vLLM on CPU does not size its KV cache to the pod's memory, so Hafen does: it reserves 3GiB for the runtime and gives the KV cache half of the rest, with `--max-model-len 8192`. A CPU pod needs at least 6GiB of `resources.memory`; with less, Hafen creates no pod and sets `Degraded` with reason `InsufficientMemory`, because the pod would be OOM-killed in warmup. Setting `--kv-cache-memory-bytes` or `--max-model-len` in `engine.args` overrides the default, and `--kv-cache-memory-bytes` also lifts the minimum.
- **`custom`**, for any server that meets that contract. Hugging Face Text Embeddings Inference is the tested example. See the [runtime contract](runtime-contract.md).

## Observability

Every decision shows up as a metric, an event or a status field, so you can always answer "why did it scale?" or "why did it roll back?". The operator and router expose Prometheus metrics for time to first token, tokens per second, waiting requests, KV cache usage, desired and actual replicas, cold start time, error rate per version and estimated cost; [metrics.md](metrics.md) lists them. Logs are structured JSON.

## Planned code layout

| Path | Contents |
| --- | --- |
| `api/v1alpha1/` | `ModelDeployment` Go types |
| `cmd/operator/` | Operator entry point |
| `cmd/router/` | Router entry point |
| `cmd/loadtest/` | Load tester for OpenAI-compatible endpoints |
| `internal/controller/` | Reconcile loop |
| `internal/scaler/` | Scaling decisions, with no Kubernetes client |
| `internal/rollout/` | Canary analysis, with no Kubernetes client |
| `internal/router/` | Proxy, routing and cold start hold |
| `internal/metrics/` | Scraping and parsing pod metrics |
| `runtimes/mock/` | Fake vLLM server used in tests |
| `examples/` | Sample `ModelDeployment` resources |
| `charts/hafen/` | Helm chart and Grafana dashboard |
| `config/` | Kustomize manifests |
| `test/e2e/` | End-to-end tests on kind |

Scaling and rollout logic lives in plain Go packages so it can be unit tested without a cluster.
