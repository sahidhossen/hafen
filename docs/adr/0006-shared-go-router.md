# 0006. One shared Go router, no service mesh or Gateway API

- Status: Accepted
- Date: 2026-12-01

## Context

Hafen needs one OpenAI-compatible endpoint for all models, a weighted split between stable and canary versions, and somewhere to hold requests while a model scales up from zero. Service meshes and Gateway API implementations can split traffic but add a large install and don't hold requests.

## Decision

Hafen ships a small Go reverse proxy, deployed once per cluster with two replicas. It routes by the request's `model` field, splits traffic using the weights in each `ModelDeployment` status, watches `ModelDeployment` resources and EndpointSlices itself, and holds requests at zero replicas until a pod is ready or `coldStartTimeout` passes. After the timeout it returns 503 with `Retry-After`.

## Options considered

- Istio or Linkerd for traffic splitting. Heavy to install and operate for small teams.
- Gateway API with an inference extension. Needs a compatible gateway and doesn't cover scale from zero on its own.
- One proxy sidecar per model. More pods and harder cross-model routing.

## Consequences

Install stays at one Helm chart. The router is on the request path, so it must be fast, stream responses and stay stateless. Advanced routing such as KV cache aware placement is out of scope.
