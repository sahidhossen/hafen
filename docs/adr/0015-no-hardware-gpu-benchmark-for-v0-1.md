# 0015. v0.1.0 ships without a hardware GPU benchmark

- Status: Accepted
- Date: 2026-12-02

## Context

The plan ended with one benchmark on a rented GPU (a Scaleway L4 with k3s) comparing Hafen with a CPU-utilisation HorizontalPodAutoscaler, and a write-up of the numbers. The kit for it is in `bench/gpu/`. Hafen is an open source project run without a budget, and renting a GPU is gated on every major cloud: new accounts start with no GPU quota and need an identity check or a quota request, and L4 stock is often empty.

Everything except the GPU itself is already tested: the operator, router, autoscaling, scale to zero and canary rollouts run on kind in CI with the mock runtime, and real vLLM on CPU and Text Embeddings Inference run in `make e2e-real`. What a GPU run adds is proof that the GPU path works on hardware (the `nvidia.com/gpu` limit and vLLM's GPU arguments, covered by unit tests only) and real numbers.

## Decision

v0.1.0 ships without a hardware benchmark. The benchmark write-up uses a simulated run instead: the mock runtime with a fixed number of request slots, a queue and a time to first token, which behaves like a GPU server under load (low CPU, requests wait in a queue), on kind. The write-up says plainly that the numbers are simulated and show scaling behaviour, not model speed.

The GPU kit stays in the repository so anyone with a GPU can run it and share results. The README says GPU serving is implemented but not yet tested on real hardware.

## Options considered

- Rent a GPU for the run, as planned. Real numbers, but it costs money, and access depends on identity checks, quota requests and stock.
- A prepaid GPU provider without quota gates. Cheaper to start, but still a cost, and the kit would need porting to a provider that gives full virtual machines.
- Real vLLM on CPU instead of a GPU. Free, but CPU inference does load the CPU, so the CPU-based baseline looks far better than it would on a GPU and the comparison misleads.

## Consequences

The project makes no performance claims backed by hardware. The first user or contributor with a GPU can run `bench/gpu/` and the results can be added to the write-up. GPU-specific bugs, if any, will surface in user reports rather than before the release.
