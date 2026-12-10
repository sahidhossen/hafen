/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Runtime names the model server that runs inside each pod.
// +kubebuilder:validation:Enum=vllm;custom
type Runtime string

const (
	// RuntimeVLLM runs the model with vLLM.
	RuntimeVLLM Runtime = "vllm"
	// RuntimeCustom runs a user-supplied image that follows the runtime contract.
	RuntimeCustom Runtime = "custom"
)

// ModelSource says where the model weights come from.
type ModelSource struct {
	// source is the model location. Only Hugging Face repositories in the form
	// hf://<org>/<name> are supported for now; other sources may be added later.
	// +required
	// +kubebuilder:validation:Pattern=`^hf://[^/]+/[^/]+$`
	// +kubebuilder:validation:MaxLength=253
	Source string `json:"source"`

	// revision is the branch, tag or commit of the model repository, for
	// example main, v1.0, a commit SHA or refs/pr/1. It becomes part of the
	// weight cache path, so ".." segments and leading or trailing slashes are
	// rejected.
	// +optional
	// +kubebuilder:default=main
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	// +kubebuilder:validation:XValidation:rule="!('/' + self + '/').contains('/../')",message="revision must not contain '..' path segments"
	Revision string `json:"revision,omitempty"`
}

// EngineSpec overrides how the runtime is started.
type EngineSpec struct {
	// image replaces the default runtime image. Required when runtime is custom.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image,omitempty"`

	// args are extra flags passed to the runtime, for example to enable tool
	// calling. They must not set --port; use port instead.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:XValidation:rule="!self.exists(a, a == '--port' || a.startsWith('--port='))",message="args must not set --port; use engine.port"
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=1024
	Args []string `json:"args,omitempty"`

	// port is the port the model server listens on.
	// +optional
	// +kubebuilder:default=8000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port *int32 `json:"port,omitempty"`

	// healthPath is the HTTP path that returns 200 once the model is loaded.
	// When unset it is /health for vllm and /healthz for custom.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^/[^\s?#]*$`
	HealthPath string `json:"healthPath,omitempty"`

	// queueDepthMetric is the Prometheus metric that reports waiting requests
	// per pod. When unset it is vllm:num_requests_waiting for vllm; a custom
	// runtime without it cannot be scaled on queue depth.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_:][a-zA-Z0-9_:]*$`
	QueueDepthMetric string `json:"queueDepthMetric,omitempty"`
}

// ResourcesSpec sets the compute each model pod gets.
type ResourcesSpec struct {
	// gpu is the number of GPUs per pod. 0 runs the model on CPU. With the
	// vllm runtime and more than one GPU, the model is split across them with
	// --tensor-parallel-size unless engine.args sets it.
	// +optional
	// +kubebuilder:validation:Minimum=0
	GPU int32 `json:"gpu,omitempty"`

	// memory is the memory request and limit per pod.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// ScalingSpec controls how the operator scales model pods.
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || !has(self.maxReplicas) || self.minReplicas <= self.maxReplicas",message="minReplicas must be less than or equal to maxReplicas"
type ScalingSpec struct {
	// minReplicas is the lowest replica count. 0 allows scale to zero. Values
	// above 1 need maxReplicas to be set too, since it defaults to 1.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// maxReplicas is the highest replica count. It defaults to 1, so setting
	// minReplicas above 1 also needs maxReplicas.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	MaxReplicas *int32 `json:"maxReplicas,omitempty"`

	// targetQueueDepth is the number of waiting requests per pod the operator aims for.
	// +optional
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=1
	TargetQueueDepth *int32 `json:"targetQueueDepth,omitempty"`

	// maxKvCacheUsagePercent is the KV cache usage, in percent, above which the
	// operator adds a replica.
	// +optional
	// +kubebuilder:default=80
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	MaxKVCacheUsagePercent *int32 `json:"maxKvCacheUsagePercent,omitempty"`

	// scaleToZeroAfter is how long a deployment must see no traffic before it
	// scales to zero. Only used when minReplicas is 0.
	// +optional
	// +kubebuilder:default="15m"
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="scaleToZeroAfter must be a positive duration such as 30s or 5m"
	ScaleToZeroAfter *metav1.Duration `json:"scaleToZeroAfter,omitempty"`

	// coldStartTimeout is how long the router holds a request while a pod starts
	// from zero before it answers 503.
	// +optional
	// +kubebuilder:default="180s"
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="coldStartTimeout must be a positive duration such as 30s or 5m"
	ColdStartTimeout *metav1.Duration `json:"coldStartTimeout,omitempty"`
}

// CanarySpec describes the new version under test.
type CanarySpec struct {
	// model is the new model version.
	// +required
	Model ModelSource `json:"model"`

	// weight is the percent of traffic sent to the canary.
	// +optional
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=99
	Weight int32 `json:"weight,omitempty"`
}

// AnalysisSpec holds the health limits that decide promote or rollback.
type AnalysisSpec struct {
	// interval is how often the canary is checked.
	// +optional
	// +kubebuilder:default="1m"
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="interval must be a positive duration such as 30s or 5m"
	Interval *metav1.Duration `json:"interval,omitempty"`

	// maxP95TTFT is the highest allowed p95 time to first token.
	// +optional
	// +kubebuilder:default="800ms"
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="maxP95TTFT must be a positive duration such as 30s or 5m"
	MaxP95TTFT *metav1.Duration `json:"maxP95TTFT,omitempty"`

	// maxErrorRatePercent is the highest allowed share of failed requests, in
	// percent. 0 rolls back on any failed request.
	// +optional
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	MaxErrorRatePercent *int32 `json:"maxErrorRatePercent,omitempty"`

	// promoteAfter is how long the canary must stay healthy before it is promoted.
	// +optional
	// +kubebuilder:default="10m"
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="promoteAfter must be a positive duration such as 30s or 5m"
	PromoteAfter *metav1.Duration `json:"promoteAfter,omitempty"`
}

// RolloutSpec describes a canary rollout of a new model version.
type RolloutSpec struct {
	// canary is the new version and its traffic share.
	// +optional
	Canary *CanarySpec `json:"canary,omitempty"`

	// analysis holds the limits that decide promote or rollback.
	// +optional
	// +kubebuilder:default={}
	Analysis *AnalysisSpec `json:"analysis,omitempty"`
}

// CacheAccessMode is how the weight cache volume can be mounted.
// +kubebuilder:validation:Enum=ReadWriteOnce;ReadWriteMany
type CacheAccessMode string

const (
	// CacheReadWriteOnce mounts the cache on one node at a time.
	CacheReadWriteOnce CacheAccessMode = "ReadWriteOnce"
	// CacheReadWriteMany mounts the cache on many nodes at once.
	CacheReadWriteMany CacheAccessMode = "ReadWriteMany"
)

// CacheSpec configures the PersistentVolumeClaim that holds downloaded model
// weights. One claim per ModelDeployment holds every model version, so the
// stable and canary versions share it.
type CacheSpec struct {
	// size is the capacity of the weight cache. Kubernetes can expand a claim
	// but never shrink one, so size may only be increased after creation; a
	// decrease is rejected here rather than failing later on the claim.
	// Growing it needs a storage class that allows volume expansion.
	// +optional
	// +kubebuilder:default="20Gi"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).compareTo(quantity('1Gi')) >= 0",message="cache.size must be at least 1Gi"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).compareTo(quantity(string(oldSelf))) >= 0",message="cache.size can only be increased"
	Size *resource.Quantity `json:"size,omitempty"`

	// storageClassName is the storage class of the cache claim. When unset the
	// cluster default is used. Changes after the claim exists are not applied.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	StorageClassName *string `json:"storageClassName,omitempty"`

	// accessMode is ReadWriteOnce or ReadWriteMany. ReadWriteOnce limits all
	// replicas to the node that holds the volume; ReadWriteMany, with a storage
	// class that supports it, lets replicas spread across nodes. Changes after
	// the claim exists are not applied.
	// +optional
	// +kubebuilder:default=ReadWriteOnce
	AccessMode CacheAccessMode `json:"accessMode,omitempty"`
}

// ModelDeploymentSpec defines the desired state of ModelDeployment.
// +kubebuilder:validation:XValidation:rule="self.runtime != 'custom' || (has(self.engine) && has(self.engine.image) && size(self.engine.image) > 0)",message="engine.image is required when runtime is custom"
// +kubebuilder:validation:XValidation:rule="!has(self.rollout) || !has(self.rollout.canary) || self.rollout.canary.model.source != self.model.source || self.rollout.canary.model.revision != self.model.revision",message="rollout.canary.model must differ from model in source or revision"
type ModelDeploymentSpec struct {
	// runtime is the model server, vllm or custom.
	// +required
	Runtime Runtime `json:"runtime"`

	// model is the stable model version.
	// +required
	Model ModelSource `json:"model"`

	// engine overrides the runtime image and flags.
	// +optional
	Engine *EngineSpec `json:"engine,omitempty"`

	// resources sets GPU count and memory per pod.
	// +optional
	Resources *ResourcesSpec `json:"resources,omitempty"`

	// scaling sets the replica range, scale targets and timeouts.
	// +optional
	// +kubebuilder:default={}
	Scaling *ScalingSpec `json:"scaling,omitempty"`

	// rollout describes a canary rollout of a new model version.
	// +optional
	Rollout *RolloutSpec `json:"rollout,omitempty"`

	// cache configures the volume that holds downloaded model weights.
	// +optional
	// +kubebuilder:default={}
	Cache *CacheSpec `json:"cache,omitempty"`

	// hfTokenSecretRef selects a key of a Secret in this namespace that holds
	// a Hugging Face token, for gated or private models. Only the weight
	// download init container reads it, for the stable and the canary model.
	// +optional
	HFTokenSecretRef *SecretKeyRef `json:"hfTokenSecretRef,omitempty"`
}

// SecretKeyRef selects a key of a Secret in the ModelDeployment's namespace.
type SecretKeyRef struct {
	// name is the name of the Secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="!format.dns1123Subdomain().validate(self).hasValue()",message="name must be a valid Secret name"
	Name string `json:"name"`

	// key is the key in the Secret's data that holds the token.
	// +optional
	// +kubebuilder:default=HF_TOKEN
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key,omitempty"`
}

// Phase is a short summary of where a ModelDeployment is in its lifecycle.
// +kubebuilder:validation:Enum=Pending;Loading;Ready;Scaling;RollingOut;RolledBack;Failed
type Phase string

const (
	// PhasePending means the deployment has been accepted but no pod has started.
	PhasePending Phase = "Pending"
	// PhaseLoading means pods are downloading or loading the model.
	PhaseLoading Phase = "Loading"
	// PhaseReady means the stable version is serving traffic.
	PhaseReady Phase = "Ready"
	// PhaseScaling means the replica count is changing.
	PhaseScaling Phase = "Scaling"
	// PhaseRollingOut means a canary is receiving traffic.
	PhaseRollingOut Phase = "RollingOut"
	// PhaseRolledBack means the last canary breached a limit and was removed.
	PhaseRolledBack Phase = "RolledBack"
	// PhaseFailed means the deployment cannot make progress without a change.
	PhaseFailed Phase = "Failed"
)

// RolloutResult is the outcome of a finished rollout.
// +kubebuilder:validation:Enum=Promoted;RolledBack
type RolloutResult string

const (
	// RolloutPromoted means the canary became the stable version.
	RolloutPromoted RolloutResult = "Promoted"
	// RolloutRolledBack means the canary was removed after a breach.
	RolloutRolledBack RolloutResult = "RolledBack"
)

// VersionStatus reports the pods of one model version.
type VersionStatus struct {
	// source is the model source this version serves.
	// +optional
	Source string `json:"source,omitempty"`

	// revision is the model revision this version serves.
	// +optional
	Revision string `json:"revision,omitempty"`

	// replicas is the number of pods for this version.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// readyReplicas is the number of pods for this version that are ready to serve.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
}

// TrafficStatus is the current traffic split, read by the router.
type TrafficStatus struct {
	// stableWeight is the percent of traffic sent to the stable version.
	// +optional
	StableWeight int32 `json:"stableWeight,omitempty"`

	// canaryWeight is the percent of traffic sent to the canary.
	// +optional
	CanaryWeight int32 `json:"canaryWeight,omitempty"`
}

// LastRolloutStatus records the outcome of the most recent rollout.
type LastRolloutStatus struct {
	// version is the canary model version that was rolled out, as
	// <repository>@<revision>.
	// +optional
	Version string `json:"version,omitempty"`

	// result is Promoted or RolledBack.
	// +optional
	Result RolloutResult `json:"result,omitempty"`

	// reason explains the result, for example which limit was breached.
	// +optional
	Reason string `json:"reason,omitempty"`

	// message explains the result with the numbers behind it.
	// +optional
	Message string `json:"message,omitempty"`

	// canaryHash identifies the model of the rollout.canary spec that was
	// decided. While rollout.canary still has this hash, the canary is not
	// started again. The weight is not part of it, so changing the weight
	// never restarts or undoes a decided rollout.
	// +optional
	CanaryHash string `json:"canaryHash,omitempty"`

	// promotedSource and promotedRevision are the model of the last
	// promotion. It keeps serving as the stable version for as long as
	// spec.model equals replacedSource and replacedRevision, whether or not
	// rollout.canary is still set. A later rollback carries them over.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	PromotedSource string `json:"promotedSource,omitempty"`

	// promotedRevision is the revision of promotedSource.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	PromotedRevision string `json:"promotedRevision,omitempty"`

	// replacedSource and replacedRevision are spec.model at the time of the
	// last promotion. Once spec.model differs from them, the promotion is
	// history and the stable version follows spec.model again.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	ReplacedSource string `json:"replacedSource,omitempty"`

	// replacedRevision is the revision of replacedSource.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	ReplacedRevision string `json:"replacedRevision,omitempty"`

	// time is when the rollout finished.
	// +optional
	Time metav1.Time `json:"time,omitzero"`
}

// HistogramBucket is one cumulative histogram bucket.
type HistogramBucket struct {
	// le is the bucket's upper bound in seconds, written like the Prometheus
	// "le" label, so the last bucket is +Inf.
	// +required
	// +kubebuilder:validation:MaxLength=32
	Le string `json:"le"`

	// count is the number of observations less than or equal to le.
	// +required
	Count int64 `json:"count"`
}

// AnalysisWindow is canary traffic gathered over checks but not judged yet,
// because it holds too few requests.
type AnalysisWindow struct {
	// requests is the number of canary requests in the window.
	// +optional
	Requests int64 `json:"requests,omitempty"`

	// errors is the number of failed canary requests in the window.
	// +optional
	Errors int64 `json:"errors,omitempty"`

	// ttft is the time to first token histogram of the window.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	TTFT []HistogramBucket `json:"ttft,omitempty"`
}

// AnalysisStatus is the state of the running canary analysis. It lives in
// the status so it survives operator restarts.
type AnalysisStatus struct {
	// canaryHash identifies the canary model under analysis. A different
	// model starts a new analysis; a weight change does not.
	// +optional
	CanaryHash string `json:"canaryHash,omitempty"`

	// lastCheck is when the canary was last checked.
	// +optional
	LastCheck metav1.Time `json:"lastCheck,omitzero"`

	// notReadySince is since when canary pods have not all been ready.
	// +optional
	NotReadySince metav1.Time `json:"notReadySince,omitzero"`

	// healthyFor is how long the canary has been healthy in a row.
	// +optional
	HealthyFor metav1.Duration `json:"healthyFor,omitzero"`

	// consecutiveHealthy is the number of healthy checks in a row.
	// +optional
	ConsecutiveHealthy int32 `json:"consecutiveHealthy,omitempty"`

	// window is the canary traffic not judged yet.
	// +optional
	Window AnalysisWindow `json:"window,omitzero"`

	// verdict is the outcome of the last check: Continue, Promote or Rollback.
	// +optional
	Verdict string `json:"verdict,omitempty"`

	// reason is the rule that decided the last check, for example Healthy,
	// InsufficientTraffic or TTFTExceeded.
	// +optional
	Reason string `json:"reason,omitempty"`

	// message explains the last check with the numbers behind it.
	// +optional
	Message string `json:"message,omitempty"`
}

// ScalingDecision is the outcome of one autoscaler tick.
type ScalingDecision struct {
	// reason is the rule that decided the replica count, for example ScaleUp,
	// ScaleDown, ScaleToZero, ScaleFromZero, Clamp or Hold.
	// +optional
	Reason string `json:"reason,omitempty"`

	// message explains the decision with the numbers behind it.
	// +optional
	Message string `json:"message,omitempty"`
}

// ScalingStatus is what the autoscaler decided last and what it remembers
// between ticks. It lives in the status so it survives operator restarts.
type ScalingStatus struct {
	// desiredReplicas is the stable replica count the autoscaler asked for last.
	// +optional
	DesiredReplicas *int32 `json:"desiredReplicas,omitempty"`

	// lastScaleTime is when the autoscaler last changed the replica count.
	// +optional
	LastScaleTime metav1.Time `json:"lastScaleTime,omitzero"`

	// lastTrafficTime is when traffic was last seen.
	// +optional
	LastTrafficTime metav1.Time `json:"lastTrafficTime,omitzero"`

	// belowSince is since when demand has stayed below the current replica
	// count. It is unset when demand is not below.
	// +optional
	BelowSince metav1.Time `json:"belowSince,omitzero"`

	// lastDecision is the outcome of the last autoscaler tick.
	// +optional
	LastDecision ScalingDecision `json:"lastDecision,omitzero"`
}

// ModelDeploymentStatus defines the observed state of ModelDeployment.
type ModelDeploymentStatus struct {
	// phase is a short summary of the deployment state.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// observedGeneration is the spec generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// endpoint is the OpenAI-compatible URL that serves this model.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// conditions describe the current state of the ModelDeployment.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// stable reports the pods of the stable version.
	// +optional
	Stable VersionStatus `json:"stable,omitzero"`

	// canary reports the pods of the canary version, when a rollout is running.
	// +optional
	Canary *VersionStatus `json:"canary,omitempty"`

	// traffic is the current split between stable and canary.
	// +optional
	Traffic TrafficStatus `json:"traffic,omitzero"`

	// lastRollout records the outcome of the most recent rollout.
	// +optional
	LastRollout *LastRolloutStatus `json:"lastRollout,omitempty"`

	// analysis is the state of the canary analysis while a canary runs.
	// +optional
	Analysis *AnalysisStatus `json:"analysis,omitempty"`

	// scaling is the autoscaler's last decision and the state it keeps
	// between ticks. It is set while the replica count can change, that is
	// while minReplicas is 0 or below maxReplicas.
	// +optional
	Scaling *ScalingStatus `json:"scaling,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=md
// +kubebuilder:printcolumn:name="Runtime",type=string,JSONPath=`.spec.runtime`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.stable.readyReplicas`
// +kubebuilder:printcolumn:name="Canary",type=integer,JSONPath=`.status.traffic.canaryWeight`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ModelDeployment deploys and serves one model on the cluster. Its name
// prefixes the names of its children, such as <name>-weights, <name>-stable
// and <name>-canary, so it must be a DNS-1035 label, as Service names are,
// and at most 50 characters so those names stay within the 63-character limit.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 50",message="metadata.name must be at most 50 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="metadata.name must be a DNS-1035 label: lowercase letters, digits and '-', starting with a letter"
type ModelDeployment struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ModelDeployment
	// +required
	Spec ModelDeploymentSpec `json:"spec"`

	// status defines the observed state of ModelDeployment
	// +optional
	Status ModelDeploymentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ModelDeploymentList contains a list of ModelDeployment.
type ModelDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ModelDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ModelDeployment{}, &ModelDeploymentList{})
		return nil
	})
}
