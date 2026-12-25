# Changelog

All notable changes to Hafen are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/). Release notes for each version live in [docs/release-notes](docs/release-notes/).

## [Unreleased]

## [0.1.3] - 2026-12-25

See the [v0.1.3 release notes](docs/release-notes/v0.1.3.md).

### Added

- `--max-held-bytes` on the router, and the chart value `router.maxHeldBytes`, cap the request bodies one router pod holds for all models together, 64 MiB by default. Requests that do not fit get 503 with code `router_overloaded` (#166).
- Troubleshooting guide for models that do not start, scale or answer (#162).

### Changed

- Dependency updates: `go.uber.org/zap` 1.28.0 and a newer Go build image for the operator.

## [0.1.2] - 2026-12-11

See the [v0.1.2 release notes](docs/release-notes/v0.1.2.md).

### Added

- vLLM pods with more than one GPU get `--tensor-parallel-size` set to the GPU count unless `engine.args` sets it (#153).

### Fixed

- Scale from zero starts the replicas the held requests need in one step, and held requests keep loading pods (#129).

## [0.1.1] - 2026-12-10

See the [v0.1.1 release notes](docs/release-notes/v0.1.1.md).

### Added

- Chart value `router.bodyReadTimeout` for the router's `--body-read-timeout` (#140).
- Mock runtime: `MOCK_RESPONSE_TEXT` for readable responses (#142).

### Fixed

- Load tester: report the final partial interval and reject a burst idle level above the burst level (#143).

### Changed

- Dependency updates: Prometheus `client_golang` 1.25.0 and `common` 0.74.0, `golang.org/x/sync` 0.25.0.

## [0.1.0] - 2026-12-02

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

[Unreleased]: https://github.com/sahidhossen/hafen/compare/v0.1.3...HEAD
[0.1.3]: https://github.com/sahidhossen/hafen/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/sahidhossen/hafen/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/sahidhossen/hafen/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/sahidhossen/hafen/releases/tag/v0.1.0
