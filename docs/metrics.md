# Metrics

The operator and the router expose Prometheus metrics on `/metrics`. Set
`serviceMonitor.enabled=true` in the Helm chart to have the Prometheus Operator
scrape both (a ServiceMonitor for the operator, a PodMonitor for the router).
Both set `honorLabels`, so the `namespace` label stays the ModelDeployment's
namespace instead of the operator's. If you scrape with your own config, do the
same.

Every metric has the labels `namespace` and `model`, the ModelDeployment name.
Metrics per version also have `version`, which is `stable` or `canary`. A
model's series are deleted when its ModelDeployment is deleted, and a version's
series when that version stops running, for example when a canary is promoted
or removed.

## Operator

The operator collects these every 15 seconds from the model pods and the
router pods. Only the leader replica exports them. Rates and quantiles cover the
last interval, so they show up from the second collection on. A series whose
value is unknown, such as the error ratio of a version that got no requests,
is left out rather than reported as zero.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `hafen_model_desired_replicas` | gauge | namespace, model, version | Replicas the operator asks for. |
| `hafen_model_ready_replicas` | gauge | namespace, model, version | Ready pods. |
| `hafen_model_waiting_requests` | gauge | namespace, model, version | Requests queued in the model pods, summed over the ready pods. 0 when no pod runs; requests the router holds for a cold model are in `hafen_router_pending_requests`. |
| `hafen_model_kv_cache_usage_percent` | gauge | namespace, model, version | KV cache usage of the fullest ready pod, from 0 to 100. Absent for runtimes that do not expose it. |
| `hafen_model_generation_tokens_per_second` | gauge | namespace, model, version | Tokens generated per second over the last interval, summed over the pods. Read from `vllm:generation_tokens_total`, so absent for custom runtimes. |
| `hafen_model_time_to_first_token_seconds` | gauge | namespace, model, version, quantile | Time to first token as the router measures it, at the `0.5` and `0.95` quantiles of the requests that got their first token in the last interval. |
| `hafen_model_error_ratio` | gauge | namespace, model, version | Share of the requests routed in the last interval that failed with a 5xx or a proxy error, from 0 to 1. |
| `hafen_model_cold_start_seconds` | gauge | namespace, model, version | Seconds from the last scale from zero decision to the first ready stable pod. |
| `hafen_model_cost_per_hour` | gauge | namespace, model, version | Estimated cost per hour of the ready pods. Only with a GPU price set and for versions with `resources.gpu` above 0. |
| `hafen_model_cost_per_million_tokens` | gauge | namespace, model, version | Estimated cost of generating one million tokens at the current rate. Absent while the token rate is unknown or 0. |

Example queries:

```promql
# Desired vs actual replicas of one model
hafen_model_desired_replicas{model="chat"} - hafen_model_ready_replicas{model="chat"}

# p95 TTFT of the canary against the stable version
hafen_model_time_to_first_token_seconds{model="chat", quantile="0.95"}

# Estimated GPU spend per hour over all models
sum(hafen_model_cost_per_hour)
```

### Cost estimate

Set the price of one GPU for one hour with the operator flag
`--gpu-price-per-hour` (Helm value `gpuPricePerHour`). The price has no
currency; the cost metrics are in whatever currency you use. The default, 0,
leaves both cost metrics out, and a negative price stops the operator at
startup.

```text
cost_per_hour             = ready replicas x resources.gpu x gpu price per hour
cost_per_million_tokens   = cost_per_hour / (generation tokens per second x 3600) x 1,000,000
```

This is an estimate. It counts only ready GPU pods, so pods that are starting,
CPU pods and the operator and router are left out, as is node overhead such as
CPU, memory, disks and GPUs that sit idle on a node. A version scaled to zero
reports a cost per hour of 0.

## Router

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `hafen_router_pending_requests` | gauge | namespace, model | Requests held while the model has no ready endpoint. |
| `hafen_router_requests_total` | counter | namespace, model, version, code | Requests routed to a version, by response status code. |
| `hafen_router_in_flight_requests` | gauge | namespace, model, version | Requests being proxied to a version. |
| `hafen_router_time_to_first_token_seconds` | histogram | namespace, model, version | Seconds from sending a request upstream to its first token, for responses below 400. Uses vLLM's buckets. |
| `hafen_router_request_errors_total` | counter | namespace, model, version | Requests that failed with an upstream 5xx or a proxy error. |
| `hafen_router_version_fallbacks_total` | counter | namespace, model, version | Requests sent to the other version because the picked one had no ready endpoint. |

Each router replica counts its own requests, so sum over the replicas:

```promql
histogram_quantile(0.95, sum by (le, model, version) (
  rate(hafen_router_time_to_first_token_seconds_bucket[5m])))
```

Both processes also expose the standard Go and process metrics, and the
operator the controller-runtime metrics.

## Grafana dashboard

The chart ships a Grafana dashboard in
[`charts/hafen/files/dashboards/hafen.json`](https://github.com/sahidhossen/hafen/blob/main/charts/hafen/files/dashboards/hafen.json).
It has one row per model with replicas, waiting requests, KV cache usage,
tokens per second, TTFT, error ratio, router request rate and in-flight
requests, the last cold start and the cost estimate. Legends split the stable
and canary versions. The cost panels show "No GPU price set" until
`gpuPricePerHour` is set.

With the Grafana sidecar (for example from kube-prometheus-stack), let the
chart create a ConfigMap the sidecar loads:

```bash
helm upgrade --install hafen charts/hafen -n hafen-system \
  --set serviceMonitor.enabled=true \
  --set grafana.dashboard.enabled=true \
  --set grafana.dashboard.namespace=monitoring
```

The ConfigMap has the label `grafana_dashboard: "1"`; change it with
`grafana.dashboard.labelKey` and `grafana.dashboard.labelValue`, and pick a
folder with an annotation such as `grafana.dashboard.annotations.grafana_folder`.
Without the sidecar, import the JSON by hand in Grafana under Dashboards >
New > Import and pick your Prometheus data source.
