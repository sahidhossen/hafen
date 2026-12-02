# GPU benchmark kit

This kit runs Hafen and a plain CPU-utilisation HorizontalPodAutoscaler side by side on a real GPU, serving the same vLLM model, and records how each one handles the same bursty load.

> [!WARNING]
> The benchmark creates a Scaleway GPU instance that is **billed per minute until it is deleted**. The scripts delete it when they exit, including on errors and Ctrl-C. A crashed laptop or a dropped network cannot run that cleanup, so always check with `bench/gpu/instance.sh status` afterwards. Nothing is created unless you pass `--i-accept-billing`.

## What it compares

| | Hafen | Baseline |
| --- | --- | --- |
| Manifest | [`manifests/hafen.yaml`](manifests/hafen.yaml): one `ModelDeployment`, `runtime: vllm`, 1 GPU per replica | [`manifests/baseline.yaml`](manifests/baseline.yaml): `Deployment`, `Service`, `HorizontalPodAutoscaler`, cache PVC |
| Engine | `vllm/vllm-openai:v0.34.0` | the same image, model, revision and engine flags |
| Scales on | vLLM queue depth and KV cache usage, to zero when idle | CPU utilisation (60%), never below 1 replica |
| Traffic path | Hafen router | the Service directly |
| Replica limit | GPUs on the node | GPUs on the node |

Both setups run one after the other on the same node, so they get the same GPUs. Each one first answers a warm-up request, which downloads the weights into its cache. Hafen then waits until it is back at zero replicas, so its measured run starts from zero, the way it is meant to idle. The baseline starts from one ready replica.

The load is the repo's own load tester (`cmd/loadtest`) with the burst profile: 32 requests in flight for 2 minutes, then nothing for 3 minutes, for 15 minutes, 256 output tokens per request. The idle gap is longer than Hafen's `scaleToZeroAfter` (2 minutes), so the later bursts hit a cold start. After the load ends, replicas are sampled for 5 more minutes to see how each setup scales down. `bench_test.go` checks that both manifests serve the same model with the same flags and limits.

## Prerequisites

- A Scaleway account with a project that can create GPU instances in `fr-par-2`, and its API key.
- The [`scw` CLI](https://github.com/scaleway/scaleway-cli), configured with `scw init` or through `SCW_ACCESS_KEY`, `SCW_SECRET_KEY` and `SCW_DEFAULT_PROJECT_ID`.
- An SSH public key added to the Scaleway project, so the instance accepts `ssh root@<ip>`.
- A Hugging Face token in `HF_TOKEN`. The default model, `mistralai/Mistral-7B-Instruct-v0.3`, is gated: accept its terms on Hugging Face with the same account first.
- `jq`, `git`, `ssh` and `tar` on your machine.

Secrets only come from the environment. The token travels to the instance over SSH stdin into a root-only file and into a Kubernetes Secret, both deleted with the instance. Nothing is written to the repository: the results directory `bench/gpu/results/` is git-ignored, and the instance state lives in `~/.hafen-bench/`.

## Cost

| Instance | GPUs | Price (check [Scaleway's pricing](https://www.scaleway.com/en/pricing/gpu/) before you run) |
| --- | --- | --- |
| `L4-1-24G` (default) | 1 x L4 24 GB | about €0.75 per hour, billed per minute |
| `L4-2-24G` | 2 x L4 24 GB | about twice that |

A full run takes about 90 minutes: 15 for the node setup and image builds, then about 35 per setup (weight download, warm-up, 15 minutes of load, 5 of observation). That is roughly €1.20 on `L4-1-24G`, plus the block volume for the same time.

With one GPU neither setup can go above one replica, so the run compares cold starts, scale to zero, queueing and GPU-hours. To also see scale-up, use `SCW_INSTANCE_TYPE=L4-2-24G`.

## Run it

1. Commit what you want to benchmark. The kit uploads `git archive HEAD`, so uncommitted changes and untracked files stay on your machine.

2. Check that no earlier run is still billed:

   ```bash
   bench/gpu/instance.sh status
   ```

3. Run everything. This creates the instance, installs k3s, the NVIDIA device plugin and Helm, builds the Hafen images on the instance, installs `charts/hafen`, runs both setups, copies the results back and deletes the instance:

   ```bash
   export HF_TOKEN=hf_...
   bench/gpu/run.sh --i-accept-billing
   ```

4. Confirm the instance is gone:

   ```bash
   bench/gpu/instance.sh status
   ```

### Settings

Set any of these in the environment before `run.sh`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `SCW_ZONE` | `fr-par-2` | Zone of the instance |
| `SCW_INSTANCE_TYPE` | `L4-1-24G` | Instance type |
| `SCW_IMAGE` | `ubuntu_jammy_gpu_os_12` | Image with the NVIDIA driver and container toolkit (`scw instance image list`) |
| `SCW_ROOT_VOLUME` | `b:150G` | Root volume (`scw instance server create --help`) |
| `MODEL`, `REVISION` | `mistralai/Mistral-7B-Instruct-v0.3`, `main` | Model for both setups; pin `REVISION` to a commit for a repeatable run |
| `MAX_REPLICAS` | GPUs on the node | Replica limit of both setups |
| `SETUPS` | `hafen baseline` | Setups to run, in order |
| `BURST_CONCURRENCY`, `BURST_LENGTH`, `BURST_IDLE`, `IDLE_CONCURRENCY` | `32`, `2m`, `3m`, `0` | Burst profile |
| `LOAD_DURATION`, `MAX_TOKENS`, `REQUEST_TIMEOUT` | `15m`, `256`, `15m` | Load length and request shape |
| `OBSERVE_AFTER`, `SAMPLE_INTERVAL` | `5m`, `5` | Replica sampling after the load, and its interval in seconds |
| `PRICE_PER_GPU_HOUR` | `0.75` | Used by `summarize.sh` for the cost column |

### Step by step

`run.sh` only chains these. To run the steps by hand, for example to look around on the node:

```bash
bench/gpu/instance.sh create --i-accept-billing
ip=$(bench/gpu/instance.sh ip)
git archive HEAD | ssh root@$ip 'mkdir -p /root/hafen && tar -x -C /root/hafen'
printf '%s' "$HF_TOKEN" | ssh root@$ip 'umask 077 && cat > /root/.hf_token'
ssh root@$ip 'cd /root/hafen && bench/gpu/setup-node.sh'
ssh root@$ip 'cd /root/hafen && RESULTS_DIR=/root/hafen-results bench/gpu/bench.sh run'
mkdir -p bench/gpu/results/manual
ssh root@$ip 'tar -C /root/hafen-results -c .' | tar -x -C bench/gpu/results/manual
bench/gpu/summarize.sh bench/gpu/results/manual
bench/gpu/instance.sh destroy
```

When you run the steps by hand, nothing deletes the instance for you: run `instance.sh destroy` yourself, also when a step fails.

## Results

Each run writes `bench/gpu/results/<UTC time>/`:

| File | Content |
| --- | --- |
| `meta.json` | Model, revision, GPU, load settings, commit |
| `<setup>/loadtest.json` | Load tester report: requests, errors, TTFT and latency percentiles, output tokens per second |
| `<setup>/timeline.csv` | `t_seconds,desired,ready,gpu_pods` every `SAMPLE_INTERVAL` seconds from the start of the load |
| `<setup>/events.txt`, `pods.txt` | Kubernetes events and pods of the run |
| `<setup>/modeldeployment.yaml` or `hpa.txt` | Final ModelDeployment status, or the HPA description |
| `summary.json`, `summary.csv` | One row per setup, see below |

Summary columns:

- `ttft_p50_seconds`, `ttft_p95_seconds`, `latency_p95_seconds`, `output_tokens_per_second`, `requests`, `ok`, `failed`, `error_rate`: from the load tester.
- `first_scale_up_seconds`: time from the start of the load until more replicas were ready than at the start.
- `cold_start_seconds`: the same, when the setup started from zero ready replicas (Hafen).
- `max_ready_replicas`: the most ready replicas seen.
- `gpu_hours`: pods holding a GPU integrated over the sampled time, the load plus `OBSERVE_AFTER`. A pod counts from the moment it is scheduled, since it holds its GPU while it loads.
- `gpu_cost`: `gpu_hours` times `PRICE_PER_GPU_HOUR`.

## Tear down

`run.sh` always deletes the instance with its volumes and its public IP on exit. If it says the teardown failed, or after a manual run:

```bash
bench/gpu/instance.sh destroy   # deletes the recorded instance, or every instance named hafen-bench
bench/gpu/instance.sh status    # exits non-zero while one is still there
```

You can also delete the `hafen-bench` instance, its volume and its flexible IP in the Scaleway console under Instances.

## Tests

`make bench-lint` runs shellcheck on the scripts. `go test ./bench/gpu/` renders both setups and decodes them strictly into the Kubernetes and Hafen types, checks that both serve the same model and limits, checks that nothing calls `scw` or `ssh` without `--i-accept-billing` (with stub CLIs), and checks the summary against a fixture. None of it touches the cloud.
