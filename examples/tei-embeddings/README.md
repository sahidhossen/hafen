# Embeddings with Text Embeddings Inference

This example serves [Qwen/Qwen3-Embedding-0.6B](https://huggingface.co/Qwen/Qwen3-Embedding-0.6B) with Hugging Face [Text Embeddings Inference](https://github.com/huggingface/text-embeddings-inference) (TEI) on CPU. It shows that a model server other than vLLM plugs into Hafen through the [custom runtime contract](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0008-runtime-contract.md) with no wrapper code:

- Hafen downloads the pinned model revision into the weight cache and passes its directory as `MODEL_PATH`. TEI loads it with `--model-id=$(MODEL_PATH)`.
- Hafen sets `SERVED_MODEL_NAME` to the ModelDeployment name. TEI reads that variable as the model id of its OpenAI-compatible API, so the router can route on the `model` field.
- TEI answers `/health` once the model is loaded and serves Prometheus metrics on `/metrics`. Hafen scales on its `te_queue_size` gauge, the number of requests waiting for a batch.

## Run it

Deploy Hafen first, for example with `make deploy IMG=<operator image>` from the repository root. On arm64 nodes, for example kind on Apple Silicon, change the image to `ghcr.io/huggingface/text-embeddings-inference:cpu-arm64-1.9.4`, since TEI publishes a separate CPU image per architecture.

```bash
kubectl apply -f examples/tei-embeddings/modeldeployment.yaml
kubectl wait modeldeployment/qwen3-embedding --for=condition=Ready --timeout=15m
```

Send a request through the router:

```bash
kubectl -n hafen-system port-forward svc/hafen-router 8080:80 &
curl -s http://localhost:8080/v1/embeddings \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3-embedding","input":"Hafen is a harbour for models."}' |
  jq '.data[0].embedding | length'
```

The answer is `1024`, the size of a Qwen3-Embedding-0.6B vector.

## Watch it scale

Each pod aims for four waiting requests (`targetQueueDepth: 4`). Send many long inputs at once and the operator adds the second replica:

```bash
kubectl get events --field-selector reason=ScaledUp -w
```

The event note shows the queue depth behind the decision, for example `queue depth 14 over target 4 needs 4, clamped to [1, 2]`. Once the queue stays empty, the operator removes the extra pod after the scale down delay.

## Sizing

Each pod gets 3 GiB and uses about 1.5 GiB once warm. Two flags keep it there on CPU:

- `--dtype=float16`. TEI otherwise widens the bfloat16 weights to float32, which runs out of 3 GiB during warmup.
- `--max-batch-tokens=2048`. With TEI's default of 16384, warmup allocates attention buffers of many GiB. Inputs longer than 2048 tokens are truncated.
