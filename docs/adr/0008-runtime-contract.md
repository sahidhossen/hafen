# 0008. Runtime contract for vLLM and custom servers

- Status: Accepted. Extended by [0012](0012-served-model-name-for-custom-runtimes.md)
- Date: 2026-12-01

## Context

vLLM covers chat and text models, but teams also run embeddings, vision and other servers. Hafen should support them without code changes for each server.

## Decision

Hafen defines a small contract any model server can meet:

- listen on a configurable port, 8000 by default
- a health endpoint that returns 200 once the model is loaded
- `GET /metrics` in Prometheus format with a queue depth metric whose name is configurable
- read the model location from the `MODEL_PATH` environment variable

There are two runtimes. `vllm` uses the official vLLM images and metrics. `custom` uses the user's image and the contract above. Hugging Face Text Embeddings Inference is the tested custom example.

## Options considered

- Built-in support for each server. Doesn't scale and couples Hafen to every server's release cycle.
- Wrapper sidecars that translate metrics. More moving parts per pod.

## Consequences

Many existing servers work as they are. Servers without a queue depth metric need a small change or a wrapper before Hafen can autoscale them.
