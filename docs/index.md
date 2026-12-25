---
title: LLM serving on Kubernetes
hide:
  - navigation
  - toc
---

<div class="hf-hero" markdown>

# Hafen

Serve open LLMs on your own Kubernetes cluster. Describe a model in one `ModelDeployment`. Hafen runs it, scales it on queue depth, and rolls out new versions as canaries.

[Get started](getting-started.md){ .md-button .md-button--primary }
[GitHub](https://github.com/sahidhossen/hafen){ .md-button }

</div>

!!! note "Status: alpha"
    The API is `v1alpha1` and can change. GPU serving is implemented but has not been tested on real GPU hardware yet. The [benchmark](benchmark.md) is simulated. The latest release is [v0.1.2](https://github.com/sahidhossen/hafen/releases/tag/v0.1.2).

![Hafen demo: deploy a model, stream a response, scale to zero, start three pods for a burst of held requests, and roll back a bad canary](assets/hafen-demo.gif)

Hafen v0.1.2 on kind with the mock model server, so no GPU. Waits are shortened; the commands and output are real.

## The problem

- **CPU is the wrong scaling signal.** A GPU can look busy while users wait, or idle while requests pile up. Hafen scales on waiting requests and KV cache usage.
- **GPUs are expensive when idle.** Hafen can scale a model to zero. The router holds requests until a pod is ready, so callers wait instead of failing.
- **Model upgrades are risky.** Hafen sends a share of traffic to the new version, compares it with the old one, and removes it if it breaches a limit.

## How it works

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
```

The operator scrapes pod metrics itself. It does not need Prometheus. See [architecture](architecture.md) for the request path and control path.

## Features

<div class="grid cards" markdown>

-   **One resource per model**

    One CRD, `ModelDeployment`. Install with one `helm install`. No service mesh, gateway, KEDA or Prometheus adapter.

-   **One OpenAI-compatible endpoint**

    The router serves all models on one URL, with streaming. The `model` field is the `ModelDeployment` name.

-   **Autoscaling and scale to zero**

    Scales on queue depth and KV cache usage. The router holds requests while a model starts from zero. See [architecture](architecture.md#autoscaling).

-   **Canary rollouts**

    Automatic analysis of p95 time to first token and error rate, then promotion or rollback. See [canary rollouts](canary-rollouts.md).

-   **vLLM and custom runtimes**

    vLLM is built in. Any server with an OpenAI-compatible API runs through the [runtime contract](runtime-contract.md). Text Embeddings Inference is the tested example.

-   **Weight cache and events**

    A per-model weight cache on a PersistentVolumeClaim. Kubernetes events explain each scaling and rollout decision.

</div>

## Install

Needs Kubernetes 1.30 or later and Helm.

```bash
helm install hafen oci://ghcr.io/sahidhossen/charts/hafen --version 0.1.2 \
  --namespace hafen-system --create-namespace
```

## Try it on a laptop

No GPU and no model download: run Hafen on kind from a checkout with the mock runtime. You need Docker, kubectl, Helm and make.

```bash
make kind-up
make kind-load
helm install hafen charts/hafen --namespace hafen-system --create-namespace \
  -f test/helm/values-kind.yaml \
  --set operator.image.repository=hafen-operator --set operator.image.tag=dev \
  --set router.image.repository=hafen-router --set router.image.tag=dev
kubectl apply -f config/samples/serving_v1alpha1_modeldeployment_mock.yaml
```

Then send a request, watch scale to zero and try a real model in [getting started](getting-started.md).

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
