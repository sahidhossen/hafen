# 0009. Per-model PVC as the weight cache

- Status: Accepted
- Date: 2026-12-01

## Context

Model weights are gigabytes in size. Downloading them on every pod start makes scale-up and scale from zero slow and depends on Hugging Face being reachable.

## Decision

The operator creates one PersistentVolumeClaim per model to hold downloaded weights. Pods mount it and load from disk. Weights are downloaded once, on first use.

## Options considered

- Download on every start. Simple, but slow and network bound.
- Bake weights into images. Huge images and a rebuild per model version.
- A node-local cache daemon. Faster on warm nodes but another component to run.

## Consequences

Scale-up after the first download is limited by disk speed, not the network. Sharing a claim across pods on different nodes needs a ReadWriteMany storage class. Without one, pods are limited to the node holding the volume. Storage class and size are configurable.
