# Getting started

This guide takes you from nothing to a first request on a local kind cluster in a few minutes. It uses Hafen's mock runtime, so it needs no GPU and downloads no model. The mock answers like vLLM and returns filler text.

The mock runtime is test tooling and is not published, so this guide builds the images and installs the chart from a checkout of this repository. To install the published release instead, see [Installing a release](#installing-a-release).

## What you need

- Docker, `kubectl`, `helm`, `make` and `curl`
- A checkout of this repository
- Kubernetes 1.30 or later (the kind node image the Makefile pins qualifies)

The Makefile downloads `kind` into `bin/` for you.

## 1. Create the cluster and load the images

```bash
make kind-up
make kind-load
```

`kind-up` creates a kind cluster named `hafen`. `kind-load` builds the operator, router, mock and load tester images and loads them into the cluster. On an Apple Silicon laptop `kind-up` took about 30 seconds and `kind-load` under a minute with the Go base images already pulled. A clean machine also pulls those images first.

## 2. Install Hafen

The images are local, so tell the chart not to pull them. `test/helm/values-kind.yaml` sets `pullPolicy: Never` and skips the weight download, which the mock does not need.

```bash
helm install hafen charts/hafen \
  --namespace hafen-system --create-namespace \
  -f test/helm/values-kind.yaml \
  --set operator.image.repository=hafen-operator --set operator.image.tag=dev \
  --set router.image.repository=hafen-router --set router.image.tag=dev \
  --wait --timeout 3m
```

This installs the `ModelDeployment` CRD, the operator and the router. Check them:

```bash
kubectl -n hafen-system get pods
```

You should see one `hafen-controller-manager` pod and two `hafen-router` pods, all `Running`.

## 3. Deploy a model

This is the mock sample from `config/samples`, with scale to zero added. `minReplicas: 0` allows zero pods. `scaleToZeroAfter` is how long the model must see no traffic first.

```bash
kubectl apply -f - <<'YAML'
apiVersion: serving.hafen.dev/v1alpha1
kind: ModelDeployment
metadata:
  name: mock
spec:
  runtime: custom
  model:
    source: hf://hafen/mock
  engine:
    image: hafen-mock:dev
    port: 8000
    healthPath: /health
    queueDepthMetric: vllm:num_requests_waiting
  resources:
    gpu: 0
    memory: 128Mi
  cache:
    size: 1Gi
  scaling:
    minReplicas: 0
    maxReplicas: 2
    scaleToZeroAfter: 60s
YAML
```

The `custom` runtime runs any server that follows the [runtime contract](runtime-contract.md). The mock loads no weights, so the model source only names the cache directory.

Wait for it:

```bash
kubectl wait modeldeployment/mock --for=condition=Ready --timeout=180s
kubectl get modeldeployment mock
```

This took about 20 seconds. The `PHASE` column reads `Ready` and `ENDPOINT` shows the router URL, `http://hafen-router.hafen-system.svc/v1`.

## 4. Send a request

The router gives every model one OpenAI-compatible endpoint. Forward it to your machine:

```bash
kubectl -n hafen-system port-forward svc/hafen-router 8080:80 &
```

Send a chat request. The `model` field is the `ModelDeployment` name:

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock","messages":[{"role":"user","content":"hello"}]}'
```

You get a normal chat completion with filler text. Any OpenAI client works the same way with its base URL set to `http://localhost:8080/v1`.

## 5. Watch it scale to zero and cold start

Stop sending requests. In a second terminal, watch the pods:

```bash
kubectl get pods -w
```

About a minute after the last request (70 seconds in our run) the operator removes the pod. Read why:

```bash
kubectl get events --field-selector reason=ScaledToZero
```

The message reads `no traffic for 1m0s >= scaleToZeroAfter 1m0s, replicas 1 -> 0`.

Now send a request again and time it:

```bash
time curl -s http://localhost:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock","messages":[{"role":"user","content":"hello again"}]}'
```

The router holds the request while the operator starts a pod, then forwards it. The call takes as long as the cold start, about 12 seconds with the mock, and does not fail. A held request waits at most `scaling.coldStartTimeout` (default `180s`) before the router answers 503. The `ScaledFromZero` event records the start:

```bash
kubectl get events --field-selector reason=ScaledFromZero
```

The message reads `no pods, queue depth 0 + 1 held in the router over target 5 needs 1, replicas 0 -> 1`. A burst of held requests starts as many pods as it needs at once: 12 held requests with the default target of 5 start 3 pods, up to `maxReplicas`.

## Clean up

```bash
kill %1   # stops the port-forward
kubectl delete modeldeployment mock
helm uninstall hafen --namespace hafen-system
make kind-down
```

## Next: a real model

The mock proves the install. To serve a real model on CPU, use the vLLM sample:

```bash
helm upgrade hafen charts/hafen --namespace hafen-system \
  --reuse-values \
  --set operator.weightDownloaderImage=vllm/vllm-openai-cpu:v0.34.0
kubectl apply -f config/samples/serving_v1alpha1_modeldeployment_cpu.yaml
kubectl wait modeldeployment/tiny-cpu --for=condition=Ready --timeout=15m
```

This runs Qwen3-0.6B on vLLM. Each pod needs at least 6Gi of memory, so give Docker enough for the pod and the rest of the cluster. The first start downloads the weights from Hugging Face into the cache volume. CPU inference is slow. Send requests with `"model":"tiny-cpu"`.

For a non-vLLM server, see the [TEI embeddings example](https://github.com/sahidhossen/hafen/blob/main/examples/tei-embeddings/README.md). It serves Qwen3-Embedding-0.6B through the custom runtime contract. To point a coding agent at Hafen, see the [coding agent demo](demo-coding-agent.md).

## Next: roll out a new version

Add `spec.rollout.canary` to send a share of traffic to a new model version. Hafen checks it and promotes it, or removes it if it breaches a limit. See [canary rollouts](canary-rollouts.md).

## Troubleshooting

- `kubectl describe modeldeployment mock` shows conditions and recent events.
- `ImagePullBackOff` on a Hafen pod means an image was not loaded. Run `make kind-load` again.
- A pod stuck `Pending` on a laptop usually means Docker has too little memory.
- For download failures, router responses, or missing metrics, see [Troubleshooting](troubleshooting.md).

## Installing a release

Install the published chart instead of the local one. It pulls the operator and router images from GHCR. Image and chart locations are in [releasing](releasing.md):

```bash
helm install hafen oci://ghcr.io/sahidhossen/charts/hafen --version 0.1.3 \
  --namespace hafen-system --create-namespace
```

The published chart downloads model weights from Hugging Face before each model starts. The mock model has no weights to download, so to run it on a release install add `--set operator.weightDownloaderImage=""` and load the mock image yourself as above.
