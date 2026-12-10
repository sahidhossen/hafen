# Benchmark: Hafen vs a CPU-utilisation HPA

> [!IMPORTANT]
> **Simulated, not measured on a GPU.** These numbers come from a local kind cluster where Hafen's mock runtime stands in for a GPU model server. They show how each autoscaler reacts to the same bursty load. They say nothing about model speed, GPU memory or real cold-start times. Why there is no hardware run for v0.1.0 is in [ADR 0015](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0015-no-hardware-gpu-benchmark-for-v0-1.md).

## Method

Both setups run the same mock server image with the same settings, one after the other, on one kind cluster. The mock is set up to behave like a GPU server under load ([`bench/sim/mock.env`](https://github.com/sahidhossen/hafen/blob/main/bench/sim/mock.env)):

| Setting | Value | GPU behaviour it imitates |
| --- | --- | --- |
| `MOCK_MAX_CONCURRENCY` | 4 | A fixed batch: 4 requests generate at once, the rest wait in a queue |
| `MOCK_TTFT` | 500ms | Prefill time before the first token |
| `MOCK_TOKENS_PER_SECOND` | 25 | Decode speed per request |
| `MOCK_STARTUP_DELAY` | 25s | Model load before `/health` turns ready |

Generating tokens costs the mock almost no CPU, like a GPU server whose work happens on the GPU. That is the point of the comparison: a CPU-based autoscaler cannot see this load.

| | Hafen | Baseline |
| --- | --- | --- |
| Manifest | [`bench/sim/manifests/hafen.yaml`](https://github.com/sahidhossen/hafen/blob/main/bench/sim/manifests/hafen.yaml): one `ModelDeployment`, `runtime: custom` | [`bench/sim/manifests/baseline.yaml`](https://github.com/sahidhossen/hafen/blob/main/bench/sim/manifests/baseline.yaml): `Deployment`, `Service`, `HorizontalPodAutoscaler` |
| Server | `hafen-mock-sim:bench`, 128Mi memory | the same image and memory, 50m CPU request |
| Scales on | Queue depth (target 4 waiting per pod), to zero after 1 minute idle | CPU utilisation 60%, never below 1 replica |
| Scale down | One pod per minute (`--scale-down-delay=1m`) | 1 minute stabilisation window |
| Replicas | 0 to 4 | 1 to 4 |
| Traffic path | Hafen router | the Service directly |

Each setup first answers one warm-up request. Hafen then waits until it is back at zero replicas, so its measured run starts from zero, the way it idles. The baseline starts from one ready replica.

The load is the repo's load tester (`cmd/loadtest`), run as a pod in the cluster, with the burst profile: 24 requests in flight for 90 seconds, then nothing for 3 minutes, for 6 minutes in total, so two bursts. Each request streams 128 tokens. The idle gap is longer than Hafen's 1 minute `scaleToZeroAfter`, so both bursts hit Hafen at zero. Replicas are sampled every 5 seconds during the load and for 3 minutes after it.

"GPU-hours" here are **pod-hours**: model pods integrated over the sampled time (about 9.5 minutes per setup), counted from the moment a pod is scheduled, since a GPU pod holds its GPU while it loads. The cost column multiplies them by €0.75, the price of one L4 for an hour, only to show the scale.

## Results

One run on 10 December 2026, on an Apple Silicon laptop (OrbStack, kind with `kindest/node:v1.37.0`), commit `ef87211`. Raw summary: [`summary.csv`](benchmark/summary.csv), [`summary.json`](benchmark/summary.json), run settings: [`meta.json`](benchmark/meta.json).

| Metric | Hafen | Baseline (CPU HPA) |
| --- | --- | --- |
| Requests completed (failed) | 318 (0) | 168 (0) |
| TTFT p50 | 6.1 s | 29.6 s |
| TTFT p95 | 49.6 s | 29.7 s |
| Latency p95 | 54.9 s | 35.0 s |
| Output tokens/s (over the 6 minutes) | 111.0 | 54.8 |
| First scale-up | 36 s | never |
| Cold start (zero to first ready pod) | 36 s, both bursts | none, always 1 pod |
| Max ready replicas | 4 | 1 |
| Pod-hours ("GPU-hours") | 0.355 | 0.160 |
| Cost at €0.75 per pod-hour | €0.27 | €0.12 |

## Reading the results

- **The CPU HPA never scaled.** Generating tokens costs the mock almost no CPU, so the baseline pod stayed far below its 60% CPU target and the HPA kept one replica for the whole run while 20 of 24 requests waited. Most requests waited about 30 seconds for their first token.
- **Hafen served almost twice as much, and most requests faster.** It scaled to 4 pods in each burst, completed 318 requests against 168, produced about twice the tokens per second, and cut the time most requests waited to about a fifth: median TTFT 6.1 s against 29.6 s.
- **Scale from zero starts every pod the burst needs at once.** With 24 requests held and a target of 4 waiting per pod, Hafen asked for 6 pods, capped at `maxReplicas` 4, and went from 0 to 4 in one step. All 4 pods were ready 36 seconds after the burst started. Before [#129](https://github.com/sahidhossen/hafen/issues/129), Hafen scaled 0 to 1 first and reached 4 ready pods about 30 seconds later; in that run (v0.1.1) it completed 183 requests with a p95 TTFT of 57.0 s.
- **Hafen's tail is still worse, because of cold starts.** Every burst found Hafen at zero, and the first requests of each burst waited the 36 seconds the pods took to start. That makes its p95 TTFT 49.6 s against the baseline's 29.7 s. The baseline never pays a cold start because it always keeps one pod running, even when idle. If a wait of about 30 seconds after idle is not acceptable, set `minReplicas: 1`.
- **Hafen used more pod-hours in this run, not fewer.** With two bursts in under 10 minutes, the 4 pods Hafen started for each burst outweigh the minutes it spent at zero; the baseline held one pod the whole time but left its users waiting. Scale to zero saves pod-hours when idle periods are long compared with bursts (nights, weekends, rarely used models), which this short run does not show.
- **Both scaled down as configured.** Hafen went from 4 to 3 about a minute after each burst ended and to zero once its last request finished and `scaleToZeroAfter` passed.

## Reproduce

You need Docker (about 8 GB of memory is enough), kubectl, Helm, jq and make. No GPU and no model download.

```bash
make bench-sim
```

It creates a kind cluster called `hafen-bench-sim` with its own kubeconfig in `bin/`, builds and loads the images, installs metrics-server (kind has none, and the HPA needs it) and Hafen from `charts/hafen`, runs both setups, writes `bench/sim/results/<UTC time>/` (git-ignored, same files as the [GPU kit](https://github.com/sahidhossen/hafen/blob/main/bench/gpu/README.md#results)) and deletes the cluster on exit, including on errors and Ctrl-C. A run takes about 25 minutes. Set `BENCH_SIM_KEEP=1` to keep the cluster, and `BURST_CONCURRENCY`, `BURST_LENGTH`, `BURST_IDLE`, `LOAD_DURATION`, `MAX_TOKENS` or `OBSERVE_AFTER` to change the load. `go test ./bench/sim/` checks that both setups run the same image, settings and limits.

## On a real GPU

[`bench/gpu/`](https://github.com/sahidhossen/hafen/blob/main/bench/gpu/README.md) runs the same comparison with vLLM on a rented GPU and writes the same summary columns. If you have a GPU, run it and share the results in an issue; they will be added here next to the simulated ones.
