# API Reference

## Packages
- [serving.hafen.dev/v1alpha1](#servinghafendevv1alpha1)


## serving.hafen.dev/v1alpha1

Package v1alpha1 contains API Schema definitions for the serving v1alpha1 API group.

### Resource Types
- [ModelDeployment](#modeldeployment)



#### AnalysisSpec



AnalysisSpec holds the health limits that decide promote or rollback.



_Appears in:_
- [RolloutSpec](#rolloutspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `interval` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#duration-v1-meta)_ | interval is how often the canary is checked. | 1m | Optional: \{\} <br /> |
| `maxP95TTFT` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#duration-v1-meta)_ | maxP95TTFT is the highest allowed p95 time to first token. | 800ms | Optional: \{\} <br /> |
| `maxErrorRatePercent` _integer_ | maxErrorRatePercent is the highest allowed share of failed requests, in<br />percent. 0 rolls back on any failed request. | 2 | Maximum: 100 <br />Minimum: 0 <br />Optional: \{\} <br /> |
| `promoteAfter` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#duration-v1-meta)_ | promoteAfter is how long the canary must stay healthy before it is promoted. | 10m | Optional: \{\} <br /> |


#### AnalysisStatus



AnalysisStatus is the state of the running canary analysis. It lives in
the status so it survives operator restarts.



_Appears in:_
- [ModelDeploymentStatus](#modeldeploymentstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `canaryHash` _string_ | canaryHash identifies the canary model under analysis. A different<br />model starts a new analysis; a weight change does not. |  | Optional: \{\} <br /> |
| `lastCheck` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#time-v1-meta)_ | lastCheck is when the canary was last checked. |  | Optional: \{\} <br /> |
| `notReadySince` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#time-v1-meta)_ | notReadySince is since when canary pods have not all been ready. |  | Optional: \{\} <br /> |
| `healthyFor` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#duration-v1-meta)_ | healthyFor is how long the canary has been healthy in a row. |  | Optional: \{\} <br /> |
| `consecutiveHealthy` _integer_ | consecutiveHealthy is the number of healthy checks in a row. |  | Optional: \{\} <br /> |
| `window` _[AnalysisWindow](#analysiswindow)_ | window is the canary traffic not judged yet. |  | Optional: \{\} <br /> |
| `verdict` _string_ | verdict is the outcome of the last check: Continue, Promote or Rollback. |  | Optional: \{\} <br /> |
| `reason` _string_ | reason is the rule that decided the last check, for example Healthy,<br />InsufficientTraffic or TTFTExceeded. |  | Optional: \{\} <br /> |
| `message` _string_ | message explains the last check with the numbers behind it. |  | Optional: \{\} <br /> |


#### AnalysisWindow



AnalysisWindow is canary traffic gathered over checks but not judged yet,
because it holds too few requests.



_Appears in:_
- [AnalysisStatus](#analysisstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `requests` _integer_ | requests is the number of canary requests in the window. |  | Optional: \{\} <br /> |
| `errors` _integer_ | errors is the number of failed canary requests in the window. |  | Optional: \{\} <br /> |
| `ttft` _[HistogramBucket](#histogrambucket) array_ | ttft is the time to first token histogram of the window. |  | MaxItems: 64 <br />Optional: \{\} <br /> |


#### CacheAccessMode

_Underlying type:_ _string_

CacheAccessMode is how the weight cache volume can be mounted.

_Validation:_
- Enum: [ReadWriteOnce ReadWriteMany]

_Appears in:_
- [CacheSpec](#cachespec)

| Field | Description |
| --- | --- |
| `ReadWriteOnce` | CacheReadWriteOnce mounts the cache on one node at a time.<br /> |
| `ReadWriteMany` | CacheReadWriteMany mounts the cache on many nodes at once.<br /> |


#### CacheSpec



CacheSpec configures the PersistentVolumeClaim that holds downloaded model
weights. One claim per ModelDeployment holds every model version, so the
stable and canary versions share it.



_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `size` _[Quantity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#quantity-resource-api)_ | size is the capacity of the weight cache. Kubernetes can expand a claim<br />but never shrink one, so size may only be increased after creation; a<br />decrease is rejected here rather than failing later on the claim.<br />Growing it needs a storage class that allows volume expansion. | 20Gi | Optional: \{\} <br /> |
| `storageClassName` _string_ | storageClassName is the storage class of the cache claim. When unset the<br />cluster default is used. Changes after the claim exists are not applied. |  | MaxLength: 253 <br />Optional: \{\} <br /> |
| `accessMode` _[CacheAccessMode](#cacheaccessmode)_ | accessMode is ReadWriteOnce or ReadWriteMany. ReadWriteOnce limits all<br />replicas to the node that holds the volume; ReadWriteMany, with a storage<br />class that supports it, lets replicas spread across nodes. Changes after<br />the claim exists are not applied. | ReadWriteOnce | Enum: [ReadWriteOnce ReadWriteMany] <br />Optional: \{\} <br /> |


#### CanarySpec



CanarySpec describes the new version under test.



_Appears in:_
- [RolloutSpec](#rolloutspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `model` _[ModelSource](#modelsource)_ | model is the new model version. |  | Required: \{\} <br /> |
| `weight` _integer_ | weight is the percent of traffic sent to the canary. | 10 | Maximum: 99 <br />Minimum: 1 <br />Optional: \{\} <br /> |


#### EngineSpec



EngineSpec overrides how the runtime is started.



_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `image` _string_ | image replaces the default runtime image. Required when runtime is custom. |  | MaxLength: 512 <br />Optional: \{\} <br /> |
| `args` _string array_ | args are extra flags passed to the runtime, for example to enable tool<br />calling. They must not set --port; use port instead. |  | MaxItems: 64 <br />items:MaxLength: 1024 <br />Optional: \{\} <br /> |
| `port` _integer_ | port is the port the model server listens on. | 8000 | Maximum: 65535 <br />Minimum: 1 <br />Optional: \{\} <br /> |
| `healthPath` _string_ | healthPath is the HTTP path that returns 200 once the model is loaded.<br />When unset it is /health for vllm and /healthz for custom. |  | MaxLength: 256 <br />Pattern: `^/[^\s?#]*$` <br />Optional: \{\} <br /> |
| `queueDepthMetric` _string_ | queueDepthMetric is the Prometheus metric that reports waiting requests<br />per pod. When unset it is vllm:num_requests_waiting for vllm; a custom<br />runtime without it cannot be scaled on queue depth. |  | MaxLength: 256 <br />Pattern: `^[a-zA-Z_:][a-zA-Z0-9_:]*$` <br />Optional: \{\} <br /> |


#### HistogramBucket



HistogramBucket is one cumulative histogram bucket.



_Appears in:_
- [AnalysisWindow](#analysiswindow)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `le` _string_ | le is the bucket's upper bound in seconds, written like the Prometheus<br />"le" label, so the last bucket is +Inf. |  | MaxLength: 32 <br />Required: \{\} <br /> |
| `count` _integer_ | count is the number of observations less than or equal to le. |  | Required: \{\} <br /> |


#### LastRolloutStatus



LastRolloutStatus records the outcome of the most recent rollout.



_Appears in:_
- [ModelDeploymentStatus](#modeldeploymentstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `version` _string_ | version is the canary model version that was rolled out, as<br /><repository>@<revision>. |  | Optional: \{\} <br /> |
| `result` _[RolloutResult](#rolloutresult)_ | result is Promoted or RolledBack. |  | Enum: [Promoted RolledBack] <br />Optional: \{\} <br /> |
| `reason` _string_ | reason explains the result, for example which limit was breached. |  | Optional: \{\} <br /> |
| `message` _string_ | message explains the result with the numbers behind it. |  | Optional: \{\} <br /> |
| `canaryHash` _string_ | canaryHash identifies the model of the rollout.canary spec that was<br />decided. While rollout.canary still has this hash, the canary is not<br />started again. The weight is not part of it, so changing the weight<br />never restarts or undoes a decided rollout. |  | Optional: \{\} <br /> |
| `promotedSource` _string_ | promotedSource and promotedRevision are the model of the last<br />promotion. It keeps serving as the stable version for as long as<br />spec.model equals replacedSource and replacedRevision, whether or not<br />rollout.canary is still set. A later rollback carries them over. |  | MaxLength: 253 <br />Optional: \{\} <br /> |
| `promotedRevision` _string_ | promotedRevision is the revision of promotedSource. |  | MaxLength: 128 <br />Optional: \{\} <br /> |
| `replacedSource` _string_ | replacedSource and replacedRevision are spec.model at the time of the<br />last promotion. Once spec.model differs from them, the promotion is<br />history and the stable version follows spec.model again. |  | MaxLength: 253 <br />Optional: \{\} <br /> |
| `replacedRevision` _string_ | replacedRevision is the revision of replacedSource. |  | MaxLength: 128 <br />Optional: \{\} <br /> |
| `time` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#time-v1-meta)_ | time is when the rollout finished. |  | Optional: \{\} <br /> |


#### ModelDeployment



ModelDeployment deploys and serves one model on the cluster. Its name
prefixes the names of its children, such as <name>-weights, <name>-stable
and <name>-canary, so it must be a DNS-1035 label, as Service names are,
and at most 50 characters so those names stay within the 63-character limit.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `serving.hafen.dev/v1alpha1` | | |
| `kind` _string_ | `ModelDeployment` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  | Optional: \{\} <br /> |
| `spec` _[ModelDeploymentSpec](#modeldeploymentspec)_ | spec defines the desired state of ModelDeployment |  | Required: \{\} <br /> |
| `status` _[ModelDeploymentStatus](#modeldeploymentstatus)_ | status defines the observed state of ModelDeployment |  | Optional: \{\} <br /> |


#### ModelDeploymentSpec



ModelDeploymentSpec defines the desired state of ModelDeployment.



_Appears in:_
- [ModelDeployment](#modeldeployment)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `runtime` _[Runtime](#runtime)_ | runtime is the model server, vllm or custom. |  | Enum: [vllm custom] <br />Required: \{\} <br /> |
| `model` _[ModelSource](#modelsource)_ | model is the stable model version. |  | Required: \{\} <br /> |
| `engine` _[EngineSpec](#enginespec)_ | engine overrides the runtime image and flags. |  | Optional: \{\} <br /> |
| `resources` _[ResourcesSpec](#resourcesspec)_ | resources sets GPU count and memory per pod. |  | Optional: \{\} <br /> |
| `scaling` _[ScalingSpec](#scalingspec)_ | scaling sets the replica range, scale targets and timeouts. | \{  \} | Optional: \{\} <br /> |
| `rollout` _[RolloutSpec](#rolloutspec)_ | rollout describes a canary rollout of a new model version. |  | Optional: \{\} <br /> |
| `cache` _[CacheSpec](#cachespec)_ | cache configures the volume that holds downloaded model weights. | \{  \} | Optional: \{\} <br /> |
| `hfTokenSecretRef` _[SecretKeyRef](#secretkeyref)_ | hfTokenSecretRef selects a key of a Secret in this namespace that holds<br />a Hugging Face token, for gated or private models. Only the weight<br />download init container reads it, for the stable and the canary model. |  | Optional: \{\} <br /> |


#### ModelDeploymentStatus



ModelDeploymentStatus defines the observed state of ModelDeployment.



_Appears in:_
- [ModelDeployment](#modeldeployment)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `phase` _[Phase](#phase)_ | phase is a short summary of the deployment state. |  | Enum: [Pending Loading Ready Scaling RollingOut RolledBack Failed] <br />Optional: \{\} <br /> |
| `observedGeneration` _integer_ | observedGeneration is the spec generation this status describes. |  | Optional: \{\} <br /> |
| `endpoint` _string_ | endpoint is the OpenAI-compatible URL that serves this model. |  | Optional: \{\} <br /> |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#condition-v1-meta) array_ | conditions describe the current state of the ModelDeployment. |  | Optional: \{\} <br /> |
| `stable` _[VersionStatus](#versionstatus)_ | stable reports the pods of the stable version. |  | Optional: \{\} <br /> |
| `canary` _[VersionStatus](#versionstatus)_ | canary reports the pods of the canary version, when a rollout is running. |  | Optional: \{\} <br /> |
| `traffic` _[TrafficStatus](#trafficstatus)_ | traffic is the current split between stable and canary. |  | Optional: \{\} <br /> |
| `lastRollout` _[LastRolloutStatus](#lastrolloutstatus)_ | lastRollout records the outcome of the most recent rollout. |  | Optional: \{\} <br /> |
| `analysis` _[AnalysisStatus](#analysisstatus)_ | analysis is the state of the canary analysis while a canary runs. |  | Optional: \{\} <br /> |
| `scaling` _[ScalingStatus](#scalingstatus)_ | scaling is the autoscaler's last decision and the state it keeps<br />between ticks. It is set while the replica count can change, that is<br />while minReplicas is 0 or below maxReplicas. |  | Optional: \{\} <br /> |


#### ModelSource



ModelSource says where the model weights come from.



_Appears in:_
- [CanarySpec](#canaryspec)
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `source` _string_ | source is the model location. Only Hugging Face repositories in the form<br />hf://<org>/<name> are supported for now; other sources may be added later. |  | MaxLength: 253 <br />Pattern: `^hf://[^/]+/[^/]+$` <br />Required: \{\} <br /> |
| `revision` _string_ | revision is the branch, tag or commit of the model repository, for<br />example main, v1.0, a commit SHA or refs/pr/1. It becomes part of the<br />weight cache path, so ".." segments and leading or trailing slashes are<br />rejected. | main | MaxLength: 128 <br />MinLength: 1 <br />Pattern: `^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$` <br />Optional: \{\} <br /> |


#### Phase

_Underlying type:_ _string_

Phase is a short summary of where a ModelDeployment is in its lifecycle.

_Validation:_
- Enum: [Pending Loading Ready Scaling RollingOut RolledBack Failed]

_Appears in:_
- [ModelDeploymentStatus](#modeldeploymentstatus)

| Field | Description |
| --- | --- |
| `Pending` | PhasePending means the deployment has been accepted but no pod has started.<br /> |
| `Loading` | PhaseLoading means pods are downloading or loading the model.<br /> |
| `Ready` | PhaseReady means the stable version is serving traffic.<br /> |
| `Scaling` | PhaseScaling means the replica count is changing.<br /> |
| `RollingOut` | PhaseRollingOut means a canary is receiving traffic.<br /> |
| `RolledBack` | PhaseRolledBack means the last canary breached a limit and was removed.<br /> |
| `Failed` | PhaseFailed means the deployment cannot make progress without a change.<br /> |


#### ResourcesSpec



ResourcesSpec sets the compute each model pod gets.



_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `gpu` _integer_ | gpu is the number of GPUs per pod. 0 runs the model on CPU. With the<br />vllm runtime and more than one GPU, the model is split across them with<br />--tensor-parallel-size unless engine.args sets it. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `memory` _[Quantity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#quantity-resource-api)_ | memory is the memory request and limit per pod. |  | Optional: \{\} <br /> |


#### RolloutResult

_Underlying type:_ _string_

RolloutResult is the outcome of a finished rollout.

_Validation:_
- Enum: [Promoted RolledBack]

_Appears in:_
- [LastRolloutStatus](#lastrolloutstatus)

| Field | Description |
| --- | --- |
| `Promoted` | RolloutPromoted means the canary became the stable version.<br /> |
| `RolledBack` | RolloutRolledBack means the canary was removed after a breach.<br /> |


#### RolloutSpec



RolloutSpec describes a canary rollout of a new model version.



_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `canary` _[CanarySpec](#canaryspec)_ | canary is the new version and its traffic share. |  | Optional: \{\} <br /> |
| `analysis` _[AnalysisSpec](#analysisspec)_ | analysis holds the limits that decide promote or rollback. | \{  \} | Optional: \{\} <br /> |


#### Runtime

_Underlying type:_ _string_

Runtime names the model server that runs inside each pod.

_Validation:_
- Enum: [vllm custom]

_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description |
| --- | --- |
| `vllm` | RuntimeVLLM runs the model with vLLM.<br /> |
| `custom` | RuntimeCustom runs a user-supplied image that follows the runtime contract.<br /> |


#### ScalingDecision



ScalingDecision is the outcome of one autoscaler tick.



_Appears in:_
- [ScalingStatus](#scalingstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `reason` _string_ | reason is the rule that decided the replica count, for example ScaleUp,<br />ScaleDown, ScaleToZero, ScaleFromZero, Clamp or Hold. |  | Optional: \{\} <br /> |
| `message` _string_ | message explains the decision with the numbers behind it. |  | Optional: \{\} <br /> |


#### ScalingSpec



ScalingSpec controls how the operator scales model pods.



_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `minReplicas` _integer_ | minReplicas is the lowest replica count. 0 allows scale to zero. Values<br />above 1 need maxReplicas to be set too, since it defaults to 1. | 1 | Minimum: 0 <br />Optional: \{\} <br /> |
| `maxReplicas` _integer_ | maxReplicas is the highest replica count. It defaults to 1, so setting<br />minReplicas above 1 also needs maxReplicas. | 1 | Minimum: 1 <br />Optional: \{\} <br /> |
| `targetQueueDepth` _integer_ | targetQueueDepth is the number of waiting requests per pod the operator aims for. | 5 | Minimum: 1 <br />Optional: \{\} <br /> |
| `maxKvCacheUsagePercent` _integer_ | maxKvCacheUsagePercent is the KV cache usage, in percent, above which the<br />operator adds a replica. | 80 | Maximum: 100 <br />Minimum: 1 <br />Optional: \{\} <br /> |
| `scaleToZeroAfter` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#duration-v1-meta)_ | scaleToZeroAfter is how long a deployment must see no traffic before it<br />scales to zero. Only used when minReplicas is 0. | 15m | Optional: \{\} <br /> |
| `coldStartTimeout` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#duration-v1-meta)_ | coldStartTimeout is how long the router holds a request while a pod starts<br />from zero before it answers 503. | 180s | Optional: \{\} <br /> |


#### ScalingStatus



ScalingStatus is what the autoscaler decided last and what it remembers
between ticks. It lives in the status so it survives operator restarts.



_Appears in:_
- [ModelDeploymentStatus](#modeldeploymentstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `desiredReplicas` _integer_ | desiredReplicas is the stable replica count the autoscaler asked for last. |  | Optional: \{\} <br /> |
| `lastScaleTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#time-v1-meta)_ | lastScaleTime is when the autoscaler last changed the replica count. |  | Optional: \{\} <br /> |
| `lastTrafficTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#time-v1-meta)_ | lastTrafficTime is when traffic was last seen. |  | Optional: \{\} <br /> |
| `belowSince` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.37/#time-v1-meta)_ | belowSince is since when demand has stayed below the current replica<br />count. It is unset when demand is not below. |  | Optional: \{\} <br /> |
| `lastDecision` _[ScalingDecision](#scalingdecision)_ | lastDecision is the outcome of the last autoscaler tick. |  | Optional: \{\} <br /> |


#### SecretKeyRef



SecretKeyRef selects a key of a Secret in the ModelDeployment's namespace.



_Appears in:_
- [ModelDeploymentSpec](#modeldeploymentspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | name is the name of the Secret. |  | MaxLength: 253 <br />MinLength: 1 <br />Required: \{\} <br /> |
| `key` _string_ | key is the key in the Secret's data that holds the token. | HF_TOKEN | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[-._a-zA-Z0-9]+$` <br />Optional: \{\} <br /> |


#### TrafficStatus



TrafficStatus is the current traffic split, read by the router.



_Appears in:_
- [ModelDeploymentStatus](#modeldeploymentstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `stableWeight` _integer_ | stableWeight is the percent of traffic sent to the stable version. |  | Optional: \{\} <br /> |
| `canaryWeight` _integer_ | canaryWeight is the percent of traffic sent to the canary. |  | Optional: \{\} <br /> |


#### VersionStatus



VersionStatus reports the pods of one model version.



_Appears in:_
- [ModelDeploymentStatus](#modeldeploymentstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `source` _string_ | source is the model source this version serves. |  | Optional: \{\} <br /> |
| `revision` _string_ | revision is the model revision this version serves. |  | Optional: \{\} <br /> |
| `replicas` _integer_ | replicas is the number of pods for this version. |  | Optional: \{\} <br /> |
| `readyReplicas` _integer_ | readyReplicas is the number of pods for this version that are ready to serve. |  | Optional: \{\} <br /> |


