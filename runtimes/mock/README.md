# Mock runtime

A small model server that behaves like vLLM's OpenAI-compatible API without
loading a model. Hafen's tests use it to exercise scaling, cold starts and
rollouts on machines with no GPU. It returns filler text (`token0 token1 ...`)
and exposes the vLLM metrics the operator scrapes.

Run it locally:

```sh
go run ./runtimes/mock
curl localhost:8000/v1/chat/completions \
  -d '{"model":"mock-model","messages":[{"role":"user","content":"hi"}]}'
```

## Run under Hafen

The mock meets Hafen's runtime contract, so it runs as a `custom` runtime.
Hafen sets `SERVED_MODEL_NAME` to the ModelDeployment name, and the mock
serves under that name, which is what clients and the router put in the
`model` field.

`make dev` is the entry point for a local kind cluster: it builds the operator
and mock images, loads them into the cluster and deploys the operator. Plain
`make deploy` needs an `IMG` the cluster can pull, such as a pushed image.
Then apply the sample, which is left out of `config/samples/kustomization.yaml`
because it uses the locally built `hafen-mock:dev` image:

```sh
make dev
kubectl apply -f config/samples/serving_v1alpha1_modeldeployment_mock.yaml
```

## Endpoints

| Endpoint | Description |
| --- | --- |
| `GET /health` | 200 once the startup delay has passed, 503 before that and during shutdown. |
| `GET /metrics` | Prometheus metrics, listed below. |
| `GET /v1/models` | Lists the one configured model. |
| `POST /v1/chat/completions` | Chat completions, with `stream: true` for Server-Sent Events. |
| `POST /v1/completions` | Text completions, with `stream: true` for Server-Sent Events. |

Both completion endpoints honour `max_tokens` and
`stream_options.include_usage`. `prompt_tokens` is a word count, not a real
token count. A completion `prompt` must be a string or a one-element array.

## Configuration

All settings are environment variables. Invalid values stop the server at
startup with an error naming the variable.

| Variable | Default | Description |
| --- | --- | --- |
| `MOCK_PORT` | `8000` | Port to listen on. |
| `MOCK_MODEL_NAME` | `SERVED_MODEL_NAME`, else `mock-model` | Model id reported by `/v1/models`, required in requests and used as the `model_name` metric label. Requests for any other model get a 404. |
| `SERVED_MODEL_NAME` | unset | Set by Hafen on every `custom` runtime to the ModelDeployment name. Used as the model id when `MOCK_MODEL_NAME` is unset. |
| `MOCK_OUTPUT_TOKENS` | `16` | Tokens generated per response, unless `max_tokens` is lower. |
| `MOCK_RESPONSE_TEXT` | unset | When set, streamed word by word in place of the filler tokens, repeating from the start when a response needs more tokens than it has words. Unset keeps the filler tokens. |
| `MOCK_TOKENS_PER_SECOND` | `0` | Pace of token generation, for streaming and non-streaming responses. `0` means no delay. |
| `MOCK_TTFT` | `0s` | Time to first token, as a Go duration such as `200ms`. When set, it replaces the per-token delay for the first token. |
| `MOCK_ERROR_RATE` | `0` | Fraction of completion requests, from `0` to `1`, answered with a 500 and an OpenAI-style error. |
| `MOCK_MAX_CONCURRENCY` | `0` | Maximum requests generating at once. Extra requests wait in a first-in, first-out queue until a slot frees or the client disconnects. `0` means unlimited. |
| `MOCK_KV_CACHE_PER_REQUEST` | `0.1` | KV cache fraction each running request uses, from `0` to `1`. Reported usage is capped at 1. The default means ten running requests fill the cache, so cache pressure shows up at small test loads. |
| `MOCK_STARTUP_DELAY` | `0s` | How long `/health` returns 503 after start, like a model loading. |
| `MOCK_FAULT_REVISION` | unset | When set, `MOCK_ERROR_RATE` and `MOCK_TTFT` apply only if `MODEL_REVISION` equals it. A stable version and its canary share one engine image and differ only in revision, so this makes just the canary unhealthy. |

## Metrics

Names and types match vLLM, so the operator scrapes the mock exactly like the
real engine. Every metric has a `model_name` label, and the `vllm:` metrics
also carry `engine="0"`, as vLLM V1 labels each engine.

| Metric | Type | Description |
| --- | --- | --- |
| `vllm:num_requests_waiting` | gauge | Requests queued behind `MOCK_MAX_CONCURRENCY`. |
| `vllm:num_requests_running` | gauge | Requests generating tokens. |
| `vllm:kv_cache_usage_perc` | gauge | Running requests times `MOCK_KV_CACHE_PER_REQUEST`, capped at 1. |
| `vllm:gpu_cache_usage_perc` | gauge | Same value under the name older vLLM versions use. |
| `vllm:time_to_first_token_seconds` | histogram | Time from request arrival, including queueing, to the first token. Uses vLLM's buckets. |
| `vllm:request_success_total` | counter | Completed requests, with a `finished_reason` label of `stop` or `length`. |
| `vllm:generation_tokens_total` | counter | Tokens generated, counted as each one is produced. |
| `mock:request_errors_total` | counter | Requests failed on purpose by `MOCK_ERROR_RATE`. Not a vLLM metric. |

Requests rejected for bad input or an unknown model are not counted.
