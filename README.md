# Hafen

Hafen is a Kubernetes operator for serving open LLMs on your own cluster. You describe a model in one `ModelDeployment` resource, and Hafen runs it, scales it on real LLM load and rolls out new versions safely.

> **Status: pre-alpha.** Hafen is not ready for use yet. The API will change. Follow the [milestones](https://github.com/sahidhossen/hafen/milestones) to see progress.

## Why

Running your own models keeps data private and avoids per-token pricing, but serving them well on Kubernetes is hard:

- **CPU is the wrong scaling signal.** A GPU can look busy while users wait, or idle while requests pile up.
- **Model upgrades are risky.** New versions come out every few weeks, and swapping one in can break production.
- **Existing platforms are large.** They often need a service mesh, a gateway and a platform team.

## Planned features

- One CRD, `ModelDeployment`, to deploy a model
- Install with one `helm install`, no service mesh or extra gateway
- Autoscaling on queue depth and KV cache usage, including scale to zero
- Canary rollouts between model versions with automatic rollback
- vLLM and custom model servers, with Hugging Face TEI as a tested example
- One OpenAI-compatible endpoint for all models
- Prometheus metrics, Kubernetes events that explain every scaling and rollout decision, and a Grafana dashboard
- Runs on a single GPU, or on CPU for testing

A planned `ModelDeployment` looks like this:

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
        source: hf://Qwen/Qwen3.5-0.8B
      weight: 10
```

## When to use something else

Hafen targets small teams running 1 to 8 GPUs who want something they can install in minutes and read in an afternoon. Other projects are a better fit when:

- **[llm-d](https://github.com/llm-d/llm-d)**: you serve large models across many nodes, or want prefill and decode split onto separate pods.
- **[KServe](https://github.com/kserve/kserve)**: you serve many kinds of models, not only LLMs, and need enterprise features.
- **[KubeAI](https://github.com/kubeai-project/kubeai)**: you want simple LLM serving with scale from zero and do not need canary rollouts with automatic rollback.

## Guides

- [Canary rollouts](docs/canary-rollouts.md)
- [Demo: a coding agent on Hafen](docs/demo-coding-agent.md)

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Please follow the [Code of Conduct](CODE_OF_CONDUCT.md) and report security issues as described in [SECURITY.md](SECURITY.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
