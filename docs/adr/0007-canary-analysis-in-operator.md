# 0007. Canary analysis and automatic rollback inside the operator

- Status: Accepted
- Date: 2026-12-01

## Context

New model versions arrive often, and a bad one can hurt latency or quality in production. Teams want new versions to get a small share of traffic and be rolled back automatically if they misbehave.

## Decision

The operator runs the canary analysis itself. Each `rollout.analysis.interval` it checks the canary's p95 time to first token, error rate and pod health against the configured limits. One breach rolls back: weight goes to 0, canary pods are removed, and the status and an event record the failing metric. After `promoteAfter` of healthy checks the canary becomes stable. A rollback is never retried automatically.

## Options considered

- Argo Rollouts or Flagger. Extra controllers to install, and built around Deployments and meshes rather than model versions.
- Manual promotion only. Slower and error prone.

## Consequences

Rollouts work with nothing else installed, and the decision logic lives in a pure Go package that is easy to test. Hafen supports one canary at a time and only the checks listed above.
