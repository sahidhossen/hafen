# Troubleshooting

Start with the model's conditions, events and pods. Use the namespace where you
created the ModelDeployment.

```bash
kubectl describe modeldeployment <model>
kubectl get events --field-selector involvedObject.kind=ModelDeployment
kubectl get pods
```

## Model stays in Loading

If a pod has not reached its serving container, check the init container:

```bash
kubectl describe pod <pod>
kubectl logs <pod> -c download-weights
```

If the download is denied, check that the Hugging Face account has access to
the gated model and that `spec.hfTokenSecretRef` names the correct Secret
key in the deployment's namespace. If the download cannot find the model
revision, check the model ID and `spec.model.revision`. Only the init container
reads the token; don't include Secret values in logs you share.

When the download finishes but the model still cannot serve, check the runtime
container's logs and startup probe in `kubectl describe pod <pod>`. If the
ModelDeployment has `Ready=False` with reason `ColdStartTimeoutExceeded` and the
runtime is progressing normally, increase `spec.scaling.coldStartTimeout`. See
the [runtime contract](runtime-contract.md#health-endpoint) for how Hafen sets the probes.

## CPU deployment: InsufficientMemory

Look for `Degraded=True` with reason `InsufficientMemory` in the
ModelDeployment conditions and a Warning event of the same name. The default
vLLM CPU configuration needs a memory request of at least `6Gi`; Hafen does not
create the pod when that request is too small. Raise `spec.resources.memory` and
make sure the cluster can schedule it. See [runtime sizing](architecture.md)
if you intentionally override the KV cache.

## Router response codes

| Response | Check and fix |
| --- | --- |
| `404` / `model_not_found` | Compare the JSON `model` value with the ModelDeployment name (or `namespace/name` if needed). Verify the deployment exists and correct the value if needed. |
| `503` with `Retry-After` | Check the response message and the ModelDeployment's conditions. The router can still be starting, or a request held while a model starts can hit its cold-start deadline. Follow `Retry-After` and check pod events if retries keep failing. |
| `503` / `model_overloaded` | One model has `router.maxPendingPerModel` requests waiting for it to start. Send fewer at once, or keep a pod up with `scaling.minReplicas: 1`. |
| `503` / `router_overloaded` | The requests a router pod holds for all starting models reached `router.maxHeldBytes`. Retry once a model is up, or raise the value together with `router.resources.limits.memory`. |
| `408` / `request_timeout` | The request body did not arrive within `router.bodyReadTimeout`. Check the client upload or proxy for stalls. For intentionally slow uploads, allow more time in the router configuration. |

## Custom runtime: QueueMetricMissing

The `QueueMetricMissing` Warning event names the missing metric and the
affected pods. Check that the runtime's metrics endpoint returns the
configured `engine.queueDepthMetric`:

```bash
kubectl exec <pod> -- curl -s localhost:<port>/metrics | grep '<metric>'
```

Set the metric name to the one the runtime actually exports, or configure the
runtime to emit it. While it is missing, Hafen treats the queue depth as zero.
See the [runtime contract](runtime-contract.md) for the expected metric format.
