# Changelog

All notable changes to Hafen are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/). Release notes for each version live in [docs/release-notes](docs/release-notes/).

## [Unreleased]

## [0.1.0] - unreleased

First release. See the [v0.1.0 release notes](docs/release-notes/v0.1.0.md).

### Added

- `ModelDeployment` CRD (`serving.hafen.dev/v1alpha1`) with spec/status, conditions and CEL validation.
- Operator: model workloads, per-model weight cache PVC with a download init container, autoscaling on queue depth and KV cache usage, scale to zero, canary rollouts with analysis, promotion and rollback, Kubernetes events.
- Router: one OpenAI-compatible endpoint, weighted stable/canary routing, requests held while a model scales from zero.
- Runtimes: vLLM (GPU and CPU profiles) and custom runtimes through the runtime contract; Text Embeddings Inference example.
- Metrics: per-model serving metrics and an optional cost estimate from a GPU price per hour.
- Helm chart with optional ServiceMonitor, PodMonitor, NetworkPolicy and Grafana dashboard.
- Mock runtime and load tester for tests and benchmarks; a simulated benchmark and a GPU benchmark kit.
- Documentation site at https://sahidhossen.github.io/hafen/.

[Unreleased]: https://github.com/sahidhossen/hafen/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/sahidhossen/hafen/releases/tag/v0.1.0
