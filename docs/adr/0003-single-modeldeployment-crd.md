# 0003. One namespaced ModelDeployment CRD

- Status: Accepted
- Date: 2026-12-01

## Context

Users want to deploy a model with one YAML file. Splitting the model, its runtime, scaling and rollout settings across several resources makes the common case harder and needs cross-resource validation.

## Decision

Hafen has one namespaced custom resource, `ModelDeployment`, in the API group `serving.hafen.dev` at version `v1alpha1`. Its spec holds the runtime, model source, engine settings, resources, scaling and rollout. Its status holds the phase, replica counts per version, traffic weights, the endpoint, conditions and the last rollout result.

## Options considered

- Separate resources for model, runtime and rollout, as larger platforms do. More flexible, but much more to learn and operate.
- A cluster-scoped resource. Doesn't fit teams that own their own namespaces.

## Consequences

The whole configuration of a model is in one place, and validation can use CEL rules within the resource. The API starts at `v1alpha1` and may change before `v1beta1`. Sharing runtime settings across many models is not possible in v1.
