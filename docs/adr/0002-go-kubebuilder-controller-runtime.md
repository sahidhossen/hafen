# 0002. Build with Go, Kubebuilder v4 and controller-runtime

- Status: Accepted
- Date: 2026-12-01

## Context

Hafen is a Kubernetes operator plus a small reverse proxy. It should be easy to read, follow common operator conventions and use well-tested Kubernetes client libraries.

## Decision

We write the operator, the router and the test tools in Go. The operator uses the Kubebuilder v4 project layout and controller-runtime. CRD manifests, RBAC and deep-copy code are generated with controller-gen.

## Options considered

- Operator SDK. Builds on Kubebuilder and adds features Hafen does not need.
- Plain client-go. More boilerplate for caching, leader election and reconcile loops.
- Rust with kube-rs. Smaller pool of Kubernetes contributors and less shared tooling.

## Consequences

Contributors familiar with other Kubebuilder projects can find their way around. Generated files must be committed and kept in sync, which CI checks with `make verify`. Logic that does not need a cluster lives in plain Go packages so it can be unit tested.
