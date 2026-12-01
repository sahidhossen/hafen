# 0004. Scale on queue depth and KV cache inside the operator

- Status: Accepted
- Date: 2026-12-01

## Context

CPU and GPU usage are poor signals for LLM serving. A GPU can look busy while users wait, or idle while requests queue up. The number of waiting requests and KV cache pressure track what users feel. Scale to zero also needs a signal while no pods exist.

## Decision

The operator computes desired replicas itself, from waiting requests per pod, KV cache usage and the router's pending requests. It scales up immediately, scales down one pod at a time after five minutes of lower demand, and scales to zero after `scaleToZeroAfter` with no traffic. It sets the Deployment replica count directly.

## Options considered

- HorizontalPodAutoscaler with a Prometheus adapter. Needs Prometheus and an adapter, and can't scale from zero.
- KEDA. A capable but extra dependency, and scale-from-zero still needs a component that holds requests.

## Consequences

Hafen installs without KEDA, Prometheus or an adapter, and every scaling decision can be explained in an event. We own the scaling logic and must test it well, so it lives in a pure Go package with table-driven tests.
