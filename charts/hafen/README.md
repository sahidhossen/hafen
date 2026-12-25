# Hafen Helm chart

Installs the Hafen operator, the shared OpenAI-compatible router, the `ModelDeployment` CRD and their RBAC into the release namespace.

```bash
helm install hafen charts/hafen --namespace hafen-system --create-namespace
```

Requires Kubernetes 1.30 or later. The CRD lives in `crds/`, so Helm installs it on the first install but does not upgrade or delete it. After a chart upgrade that changes the CRD, apply it yourself:

```bash
kubectl apply --server-side -f charts/hafen/crds/
```

## Values

| Key | Default | Description |
| --- | --- | --- |
| `operator.image.repository` | `ghcr.io/sahidhossen/hafen-operator` | Operator image. |
| `operator.image.tag` | chart `appVersion` | Operator image tag. |
| `operator.replicas` | `1` | Extra replicas are standbys behind leader election. |
| `operator.leaderElect` | `true` | `--leader-elect` |
| `operator.scaleDownDelay` | `5m` | `--scale-down-delay`: how long demand must stay low before one pod is removed. |
| `operator.weightDownloaderImage` | `vllm/vllm-openai-cpu:v0.34.0` | `--weight-downloader-image`. `""` skips the download; the cache PVC must then hold the weights. |
| `operator.enableHTTP2` | `false` | `--enable-http2` for the metrics server. |
| `operator.extraArgs` | `[]` | More operator flags, for example `--zap-log-level=debug`. |
| `operator.resources` | 10m/64Mi requests, 500m/128Mi limits | |
| `router.image.repository` | `ghcr.io/sahidhossen/hafen-router` | Router image. |
| `router.image.tag` | chart `appVersion` | Router image tag. |
| `router.replicas` | `2` | |
| `router.maxBodyBytes` | `10485760` | `--max-body-bytes` |
| `router.bodyReadTimeout` | `30s` | `--body-read-timeout`: how long a request body may take before the proxy answers 408. |
| `router.maxPendingPerModel` | `1000` | `--max-pending-per-model`: requests held per model while it scales up from zero. |
| `router.maxHeldBytes` | `67108864` | `--max-held-bytes`: request body bytes one router pod holds for all models together. Requests that do not fit get 503. Keep it at least `router.maxBodyBytes`, and raise `router.resources.limits.memory` with it. |
| `router.metricsPort` | `9090` | Router `/metrics` port, also passed to the operator. |
| `router.extraArgs` | `[]` | More router flags. |
| `router.service.type` / `.port` | `ClusterIP` / `80` | The endpoint is `http://<release>-router.<namespace>.svc/v1`. |
| `router.podDisruptionBudget.enabled` | `true` | Keeps `minAvailable: 1` router pod during drains. |
| `router.resources` | 100m/64Mi requests, 1/256Mi limits | |
| `gpuPricePerHour` | `""` | `--gpu-price-per-hour`: price of one GPU for one hour, in any currency. Turns on the cost estimate metrics in [docs/metrics.md](https://github.com/sahidhossen/hafen/blob/main/docs/metrics.md). |
| `userRoles.enabled` | `true` | Admin, editor and viewer ClusterRoles for `ModelDeployment`. |
| `serviceMonitor.enabled` | `false` | ServiceMonitor for the operator and PodMonitor for the router. Needs the Prometheus Operator CRDs. The metrics are listed in [docs/metrics.md](https://github.com/sahidhossen/hafen/blob/main/docs/metrics.md). |
| `serviceMonitor.labels` | `{}` | Labels your Prometheus selects monitors by. |
| `grafana.dashboard.enabled` | `false` | ConfigMap with the Grafana dashboard from `files/dashboards/hafen.json`, for the Grafana sidecar. See [docs/metrics.md](https://github.com/sahidhossen/hafen/blob/main/docs/metrics.md#grafana-dashboard). |
| `grafana.dashboard.namespace` | release namespace | Namespace of the dashboard ConfigMap, for a sidecar that only watches the Grafana namespace. |
| `grafana.dashboard.labelKey` / `.labelValue` | `grafana_dashboard` / `"1"` | Label the Grafana sidecar selects dashboards by. |
| `grafana.dashboard.annotations` | `{}` | For example `grafana_folder: Hafen`. |
| `networkPolicy.enabled` | `false` | Allows ingress to the operator metrics port only from namespaces matching `networkPolicy.namespaceSelector`. |

Every component also takes `podAnnotations`, `podLabels`, `nodeSelector`, `tolerations`, `affinity` and `serviceAccount.name`/`.annotations`. `imagePullSecrets`, `nameOverride` and `fullnameOverride` apply to the whole release.

The operator metrics are served over HTTPS on port 8443 and need a token allowed by the `<release>-metrics-reader` ClusterRole.

## Development

`crds/` and `files/rbac/` are copies of `config/crd/bases` and `config/rbac`, made by `make manifests` (`make helm-sync`). Do not edit them by hand; `make verify` fails when they drift.

```bash
make helm-lint   # helm lint --strict with default and test values
make helm-test   # install on a fresh kind cluster with local images, check a mock model answers
```
