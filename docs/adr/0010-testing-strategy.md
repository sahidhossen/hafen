# 0010. Testing with envtest, a mock runtime and kind with Chainsaw

- Status: Accepted
- Date: 2026-12-01

## Context

Hafen's behaviour depends on model servers, GPUs and real traffic. Contributors and CI usually have no GPU, and real models are slow to load.

## Decision

We test in layers. All but the last two run in CI with no GPU:

1. Unit tests for scaling and rollout logic, table driven.
2. envtest for reconcilers, checking the Deployments, Services and claims they create.
3. A mock runtime, a small Go server that fakes vLLM's API and metrics, with latency and errors set by environment variables.
4. End-to-end tests on kind with Chainsaw and a Go load tester, covering scale up, scale down, scale to zero, cold start, rollback and promotion.
5. Real small models on CPU (vLLM and TEI) on kind, run locally.
6. An occasional benchmark on a single cloud GPU.

## Options considered

- Ginkgo-based end-to-end tests. More code to express the same declarative checks Chainsaw handles.
- Real models in CI. Slow, flaky and expensive.

## Consequences

Most behaviour is tested on every pull request in minutes. The mock runtime must stay close to vLLM's metric names and behaviour. Real-engine problems may only show up in the local or benchmark layers.
