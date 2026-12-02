# Canary rollouts

A canary rollout tests a new model version on a share of real traffic. If it stays healthy, it becomes the stable version. If it breaches a limit, Hafen removes it. You describe the canary in the same `ModelDeployment`.

## Start a rollout

Add `spec.rollout.canary` to a running `ModelDeployment`. `spec.model` stays the current stable version.

```yaml
apiVersion: serving.hafen.dev/v1alpha1
kind: ModelDeployment
metadata:
  name: support-bot
spec:
  runtime: vllm
  model:
    source: hf://Qwen/Qwen3-0.6B
    revision: main
  resources:
    gpu: 1
  rollout:
    canary:
      model:
        source: hf://Qwen/Qwen3-0.6B
        revision: v2
      weight: 10
    analysis:
      interval: 1m
      maxP95TTFT: 800ms
      maxErrorRatePercent: 2
      promoteAfter: 30m
```

The canary model must differ from `spec.model` in `source` or `revision`. The API server rejects it otherwise.

| Field | Default | Meaning |
| --- | --- | --- |
| `rollout.canary.weight` | `10` | Percent of traffic for the canary, 1 to 99. |
| `rollout.analysis.interval` | `1m` | How often the canary is checked. |
| `rollout.analysis.maxP95TTFT` | `800ms` | Highest allowed p95 time to first token. |
| `rollout.analysis.maxErrorRatePercent` | `2` | Highest allowed share of failed requests, as a whole percent from 0 to 100. `0` rolls back on any failed request. |
| `rollout.analysis.promoteAfter` | `10m` | How long the canary must stay healthy before promotion. |

Limits are whole percents, not fractions ([ADR 0011](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0011-fractional-limits-as-integer-percent.md)). The smallest error rate limit you can set above zero is 1%.

## How traffic shifts

The operator starts one canary pod next to the stable pods. It has its own Deployment and Service, and the autoscaler never counts it.

Traffic moves only when the canary is ready. Until one canary pod is ready, the split stays 100 stable, 0 canary. A canary that is loading a large model gets no requests. When the pod is ready, the split becomes `100 - weight` and `weight`. The router reads the split from `status.traffic`.

If the stable version scales to zero, the canary scales to zero with it. The router holds requests while stable wakes up, and the canary gets its share back once its pod is ready again.

## How the decision is made

Every `interval` the operator reads the canary's metrics and decides: continue, promote or roll back.

A rollback happens at once on any of these:

| Reason | Trigger |
| --- | --- |
| `TTFTExceeded` | p95 time to first token above `maxP95TTFT`. |
| `ErrorRateExceeded` | Error rate above `maxErrorRatePercent`. |
| `CrashLooping` | A canary container is in `CrashLoopBackOff`. |
| `CanaryNotReady` | Canary pods were not ready for 10 minutes, counted from when they went not ready. |

Latency and error rate are judged only over at least 10 canary requests. With fewer, the reason is `InsufficientTraffic`: the requests carry over to the next check and the canary keeps running. Low traffic delays promotion but does not block it. The exception is `maxErrorRatePercent: 0`, where one failed request rolls back immediately.

Each judged check inside the limits counts as healthy. The canary is promoted once it has been healthy for `promoteAfter` (reason `Healthy`). A pod that drops out of ready ends the healthy run and the clock starts over.

A decision is final. Editing `weight` never restarts or undoes it. Changing the canary's model starts a new rollout.

## Read the status

```shell
kubectl get modeldeployment support-bot
```

```text
NAME          PHASE        READY   CANARY   ENDPOINT   AGE
support-bot   RollingOut   1       10       ...        12m
```

`CANARY` is `status.traffic.canaryWeight`. The phase is `RollingOut` while a canary exists, then `RolledBack` after a rollback.

For the details, read the whole resource:

```shell
kubectl get modeldeployment support-bot -o yaml
```

A running rollout looks like this (trimmed):

```yaml
status:
  phase: RollingOut
  stable:
    source: hf://Qwen/Qwen3-0.6B
    revision: main
    replicas: 1
    readyReplicas: 1
  canary:
    source: hf://Qwen/Qwen3-0.6B
    revision: v2
    replicas: 1
    readyReplicas: 1
  traffic:
    stableWeight: 90
    canaryWeight: 10
  analysis:
    verdict: Continue
    reason: Healthy
    healthyFor: 4m0s
    consecutiveHealthy: 5
  conditions:
  - type: CanaryHealthy
    status: "True"
    reason: Healthy
    message: p95 TTFT 310ms, error rate 0.00% over 84 requests, healthy for 4m0s of 30m0s (5 checks)
```

| Field | What it tells you |
| --- | --- |
| `status.traffic` | The split the router applies now. |
| `status.canary` | Pods of the canary. Absent when no canary runs. |
| `status.analysis` | The running check: `verdict` (`Continue`, `Promote`, `Rollback`), `reason`, `healthyFor`, and `window`, the requests not judged yet. |
| `status.lastRollout` | The outcome of the last decided rollout. |
| `CanaryHealthy` condition | `Unknown` before the first check (`AnalysisPending`), `True` while healthy or after promotion, `False` after rollback. `reason` and `message` carry the numbers. |

### Events

Hafen records an event for each step of a rollout.

```shell
kubectl get events --field-selector involvedObject.name=support-bot
kubectl get events --field-selector involvedObject.name=support-bot,reason=Promoted
```

| Reason | Type | When |
| --- | --- | --- |
| `CanaryCreated` | Normal | The canary Deployment was created. |
| `CanaryReady` | Normal | The canary is ready and traffic moved to it. |
| `Promoted` | Normal | The canary passed analysis. |
| `RolledBack` | Warning | The canary breached a limit. The note names the reason and the numbers. |
| `CanaryRemoved` | Normal | The canary Deployment was deleted, after either decision. |
| `PhaseChanged` | Normal | The phase changed, for example `Ready -> RollingOut`. |

## After Promoted

The canary is now the stable version, and traffic is back to 100/0 on it. Hafen does not edit your spec, so tools such as Argo CD or Flux do not fight it ([ADR 0013](https://github.com/sahidhossen/hafen/blob/main/docs/adr/0013-status-only-promotion.md)). The result is in `status.lastRollout`:

```yaml
status:
  lastRollout:
    version: Qwen/Qwen3-0.6B@v2
    result: Promoted
    reason: Healthy
    message: p95 TTFT 310ms, error rate 0.00% over 91 requests, healthy for 30m0s >= promoteAfter 30m0s
    promotedSource: hf://Qwen/Qwen3-0.6B
    promotedRevision: v2
    replacedSource: hf://Qwen/Qwen3-0.6B
    replacedRevision: main
  stable:
    revision: v2
```

`status.stable` shows what is serving. Your spec still says `main`. The pods keep serving `v2` for as long as `spec.model` equals the replaced model (`main`). Make the spec match:

```yaml
spec:
  model:
    source: hf://Qwen/Qwen3-0.6B
    revision: v2
  # rollout.canary removed
```

Set `spec.model` to the promoted version and remove `rollout.canary`, in one change or in two. Neither moves the pods. Until you do, a change of `spec.model` to any other model ends the promotion and rolls out that model. Going back to the old model also takes a change to `spec.model`, because leaving it in place is what keeps the promotion serving.

## After RolledBack

The canary pods are removed, traffic is 100/0 on stable, and the phase is `RolledBack`. `status.lastRollout` says why:

```yaml
status:
  lastRollout:
    version: Qwen/Qwen3-0.6B@v2
    result: RolledBack
    reason: TTFTExceeded
    message: p95 TTFT 1.2s > limit 800ms over 57 requests
```

The stable version was never replaced, so nothing needs fixing to keep serving. The canary does not start again while `rollout.canary` still names the same model. Then:

- To try again with a fixed model, change `rollout.canary.model`. That starts a new rollout with a fresh analysis.
- To give up, remove `rollout.canary`.
- To accept a higher limit, raise it in `rollout.analysis` and change the canary model to start a new run. Raising a limit alone does not restart a decided rollout.
