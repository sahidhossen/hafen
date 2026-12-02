# Architecture decision records

Each file records one decision, why it was made and what it costs. See [0001](0001-record-architecture-decisions.md) for how we use them.

| ADR | Decision | Status |
| --- | --- | --- |
| [0001](0001-record-architecture-decisions.md) | Record architecture decisions | Accepted |
| [0002](0002-go-kubebuilder-controller-runtime.md) | Build with Go, Kubebuilder v4 and controller-runtime | Accepted |
| [0003](0003-single-modeldeployment-crd.md) | One namespaced ModelDeployment CRD | Accepted |
| [0004](0004-scale-on-queue-depth-in-operator.md) | Scale on queue depth and KV cache inside the operator | Accepted |
| [0005](0005-scrape-metrics-directly.md) | Operator scrapes metrics directly, Prometheus is optional | Accepted |
| [0006](0006-shared-go-router.md) | One shared Go router, no service mesh or Gateway API | Accepted |
| [0007](0007-canary-analysis-in-operator.md) | Canary analysis and automatic rollback inside the operator | Accepted, extended by 0013 |
| [0008](0008-runtime-contract.md) | Runtime contract for vLLM and custom servers | Accepted, extended by 0012 |
| [0009](0009-per-model-weight-cache-pvc.md) | Per-model PVC as the weight cache | Accepted, extended by 0014 |
| [0010](0010-testing-strategy.md) | Testing with envtest, a mock runtime and kind with Chainsaw | Accepted |
| [0011](0011-fractional-limits-as-integer-percent.md) | Fractional limits as integer percentages | Accepted |
| [0012](0012-served-model-name-for-custom-runtimes.md) | Served model name for custom runtimes | Accepted |
| [0013](0013-status-only-promotion.md) | Promotion records the new stable version in status only | Accepted |
| [0014](0014-weight-download-init-container.md) | Weights are downloaded by an init container into the cache | Accepted |
| [0015](0015-no-hardware-gpu-benchmark-for-v0-1.md) | v0.1.0 ships without a hardware GPU benchmark | Accepted |

## Writing a new ADR

Copy the structure of an existing record: Context, Decision, Options considered, Consequences. Use the next free number. Never change an accepted decision; write a new ADR that supersedes it.
