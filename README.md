# Hafen

[![Release](https://img.shields.io/github/v/release/sahidhossen/hafen)](https://github.com/sahidhossen/hafen/releases)
[![CI](https://github.com/sahidhossen/hafen/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sahidhossen/hafen/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-sahidhossen.github.io%2Fhafen-blue)](https://sahidhossen.github.io/hafen/)
[![License](https://img.shields.io/github/license/sahidhossen/hafen)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/sahidhossen/hafen)](go.mod)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/hafen)](https://artifacthub.io/packages/helm/hafen/hafen)

Hafen is a Kubernetes operator for serving open LLMs on your own cluster. You describe a model in one `ModelDeployment` resource. Hafen runs it, scales it on queue depth and KV cache usage, gives it one OpenAI-compatible endpoint, and rolls out new versions as canaries with automatic rollback.

Documentation: https://sahidhossen.github.io/hafen/

> **Status: alpha.** The latest release is [v0.1.2](https://github.com/sahidhossen/hafen/releases/tag/v0.1.2). The API is `v1alpha1` and can change before v1.

![Hafen demo: deploy a model, stream a response, scale to zero, start three pods for a burst of held requests, and roll back a bad canary](docs/assets/hafen-demo.gif)

The demo runs v0.1.2 from GHCR on kind with Hafen's mock model server, so it needs no GPU. Waits are shortened; the commands and output are real.

## Why

Running your own models keeps data private and avoids per-token pricing. Serving them well on Kubernetes is harder than serving a web app:

- **CPU is the wrong scaling signal.** A GPU can look busy while users wait, or idle while requests pile up. Hafen scales on waiting requests and KV cache usage.
- **GPUs are expensive when idle.** Hafen can scale a model to zero. The router holds incoming requests until a pod is ready, so callers wait instead of failing.
- **Model upgrades are risky.** Hafen sends a share of traffic to the new version, compares it with the old one, and removes it if it breaches a limit.
- **Runtimes differ.** vLLM is built in. Any server with an OpenAI-compatible API can run through the [runtime contract](docs/runtime-contract.md).

## Architecture

```mermaid
flowchart LR
    apps["Applications<br/>OpenAI API"] --> router
    md["ModelDeployment"] --> op
    router["Router<br/>routes by model,<br/>splits canary traffic,<br/>holds requests at zero"]
    op["Operator<br/>creates workloads,<br/>scales, analyses canaries"]
    router --> stable["Model pods<br/>stable"]
    router --> canary["Model pods<br/>canary"]
    op -- "manages" --> stable
    op -- "manages" --> canary
    stable -- "scraped metrics" --> op
    canary -- "scraped metrics" --> op
    router -- "pending requests" --> op
    stable -. "optional" .-> prom["Prometheus + Grafana"]
    router -.-> prom
    op -.-> prom
```

The operator scrapes pod metrics itself. It does not need Prometheus. See [architecture](docs/architecture.md) for the request path and control path.

## Install

Needs Kubernetes 1.30 or later and Helm.

```bash
helm install hafen oci://ghcr.io/sahidhossen/charts/hafen --version 0.1.2 \
  --namespace hafen-system --create-namespace
```

Then deploy a model with a `ModelDeployment`; [getting started](docs/getting-started.md) walks through one.

## Quick start

To try Hafen on a laptop with no GPU, run it on kind from a checkout with the mock runtime. You need Docker, kubectl, Helm and make; there is no model download.

```bash
make kind-up
make kind-load
helm install hafen charts/hafen --namespace hafen-system --create-namespace \
  -f test/helm/values-kind.yaml \
  --set operator.image.repository=hafen-operator --set operator.image.tag=dev \
  --set router.image.repository=hafen-router --set router.image.tag=dev
kubectl apply -f config/samples/serving_v1alpha1_modeldeployment_mock.yaml
```

Then send a request, watch scale to zero and try a real model in [docs/getting-started.md](docs/getting-started.md).

A `ModelDeployment` looks like this:

```yaml
apiVersion: serving.hafen.dev/v1alpha1
kind: ModelDeployment
metadata:
  name: support-bot
spec:
  runtime: vllm
  model:
    source: hf://Qwen/Qwen3-0.6B
  resources:
    gpu: 1
  scaling:
    minReplicas: 0
    maxReplicas: 4
    targetQueueDepth: 5
  rollout:
    canary:
      model:
        source: hf://Qwen/Qwen3-0.6B
        revision: v2
      weight: 10
```

## Features

- One CRD, `ModelDeployment`, per model
- Install with one `helm install`. No service mesh, gateway, KEDA or Prometheus adapter
- One OpenAI-compatible endpoint for all models, with streaming
- Autoscaling on queue depth and KV cache usage, including scale to zero
- The router holds requests while a model starts from zero
- Canary rollouts with automatic analysis (p95 time to first token, error rate), promotion and rollback
- vLLM, and custom runtimes through a small contract. Text Embeddings Inference is the tested example
- A per-model weight cache on a PersistentVolumeClaim
- Kubernetes events that explain each scaling and rollout decision
- Runs on one GPU, or on CPU for testing. GPU serving is implemented but not yet tested on real hardware; see [ADR 0015](docs/adr/0015-no-hardware-gpu-benchmark-for-v0-1.md)

## Monitoring

Hafen exposes metrics in Prometheus format from the operator and the router. Prometheus and Grafana are optional, and the operator never depends on them. The chart can create a ServiceMonitor and PodMonitor (`serviceMonitor.enabled`), and a Grafana dashboard ships in the chart. See [docs/metrics.md](docs/metrics.md).

## When to use Hafen

Hafen is built for small teams running a handful of GPUs who want LLM serving they can install in minutes and read in an afternoon. It has been tested at small scale. It serves one model per pod on one node. Serving very large models split across many nodes, or model types other than LLMs, is out of scope.

## Documentation

| Doc | What it covers |
| --- | --- |
| [Getting started](docs/getting-started.md) | Install on kind, first model, first request |
| [Architecture](docs/architecture.md) | Components, request path, control path |
| [Canary rollouts](docs/canary-rollouts.md) | Start, watch and roll back a rollout |
| [Runtime contract](docs/runtime-contract.md) | Run your own model server |
| [CRD reference](docs/crd-reference.md) | Every `ModelDeployment` field |
| [Metrics](docs/metrics.md) | Prometheus metrics and the Grafana dashboard |
| [Benchmark](docs/benchmark.md) | Hafen vs a CPU HPA under bursty load (simulated) |
| [Helm chart](charts/hafen/README.md) | Chart values |
| [TEI embeddings example](examples/tei-embeddings/README.md) | A non-vLLM runtime |
| [Coding agent demo](docs/demo-coding-agent.md) | Point a coding agent at Hafen |
| [Architecture decisions](docs/adr/README.md) | Why Hafen is built this way |
| [Releasing](docs/releasing.md) | How releases are cut |

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Please follow the [Code of Conduct](CODE_OF_CONDUCT.md) and report security issues as described in [SECURITY.md](SECURITY.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
