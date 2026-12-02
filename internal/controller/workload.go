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

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
)

const (
	labelVersion = "hafen.dev/version"

	// annotationTemplateHash records the inputs a pod template was built from.
	annotationTemplateHash = "hafen.dev/template-hash"
	// annotationModelSource and annotationModelRevision record the model a
	// pod template serves, so the status can report what is deployed rather
	// than what the spec asks for.
	annotationModelSource   = "hafen.dev/model-source"
	annotationModelRevision = "hafen.dev/model-revision"

	defaultRevision = "main"

	versionStable = "stable"
	versionCanary = "canary"

	containerName         = "model-server"
	downloadContainerName = "download-weights"
	portName              = "http"
	// servicePort is the port the router calls on every version Service,
	// whatever port the runtime listens on.
	servicePort int32 = 8000

	resourceGPU = corev1.ResourceName("nvidia.com/gpu")

	volumeWeights = "weights"
	volumeShm     = "shm"
	shmMountPath  = "/dev/shm"

	probePeriodSeconds = 10
	// preStopSleepSeconds keeps a terminating pod serving while the endpoint
	// removal reaches the router, so no new request lands on a pod that is
	// already shutting down.
	preStopSleepSeconds = 10
	// terminationGracePeriodSeconds covers the preStop sleep plus the time
	// the server needs to finish in-flight streams after SIGTERM.
	terminationGracePeriodSeconds = 60
	probeTimeoutSeconds           = 5
	defaultColdStartTimeout       = 180 * time.Second
	maxShmSize                    = 2 << 30
)

func versionName(md *servingv1alpha1.ModelDeployment, version string) string {
	return md.Name + "-" + version
}

// selectorLabels are the immutable Deployment selector and the Service
// selector, so they hold only what never changes for a version.
func selectorLabels(md *servingv1alpha1.ModelDeployment, version string) map[string]string {
	return map[string]string{
		labelModelDeployment: md.Name,
		labelVersion:         version,
	}
}

func versionLabels(md *servingv1alpha1.ModelDeployment, version string) map[string]string {
	labels := ownedLabels(md)
	maps.Copy(labels, selectorLabels(md, version))
	return labels
}

// desiredReplicas returns the replica count to write to dep. With scaling
// on, the scaler owns the count of an existing stable Deployment, so its live
// value is kept; reconcileScaling changes it. A new Deployment, or one without
// scaling, runs minReplicas but at least one pod, so the model loads and the
// scaler has a pod to measure.
func desiredReplicas(md *servingv1alpha1.ModelDeployment, dep *appsv1.Deployment) int32 {
	if scalingEnabled(md) && !dep.CreationTimestamp.IsZero() && dep.Spec.Replicas != nil {
		return *dep.Spec.Replicas
	}
	return max(scalingPolicy(md).MinReplicas, 1)
}

// startupFailureThreshold lets a pod take up to coldStartTimeout to load the
// model before the kubelet restarts it.
func startupFailureThreshold(md *servingv1alpha1.ModelDeployment) int32 {
	timeout := coldStartTimeout(md)
	period := time.Duration(probePeriodSeconds) * time.Second
	return max(int32((timeout+period-1)/period), 1)
}

func coldStartTimeout(md *servingv1alpha1.ModelDeployment) time.Duration {
	if s := md.Spec.Scaling; s != nil && s.ColdStartTimeout != nil {
		return s.ColdStartTimeout.Duration
	}
	return defaultColdStartTimeout
}

func containerResources(md *servingv1alpha1.ModelDeployment) corev1.ResourceRequirements {
	var req corev1.ResourceRequirements
	res := md.Spec.Resources
	if res == nil {
		return req
	}
	if res.Memory != nil {
		req.Requests = corev1.ResourceList{corev1.ResourceMemory: *res.Memory}
		req.Limits = corev1.ResourceList{corev1.ResourceMemory: *res.Memory}
	}
	if res.GPU > 0 {
		if req.Limits == nil {
			req.Limits = corev1.ResourceList{}
		}
		req.Limits[resourceGPU] = *resource.NewQuantity(int64(res.GPU), resource.DecimalSI)
	}
	return req
}

// podTemplate builds the pod template of one model version, with an init
// container that fills the weight cache when download is set. The returned
// template carries a hash of its own spec, so callers can tell whether a live
// template is out of date without comparing server-defaulted fields.
func podTemplate(
	md *servingv1alpha1.ModelDeployment, model servingv1alpha1.ModelSource, version string, p hafenruntime.Profile,
	download *hafenruntime.Download,
) (corev1.PodTemplateSpec, error) {
	env := envVars(p.Env)
	if download != nil && md.Spec.Runtime == servingv1alpha1.RuntimeVLLM {
		// The weights are on disk, so vLLM must not reach the Hub, which
		// would need the token only the init container gets.
		env = append(env, corev1.EnvVar{Name: "HF_HUB_OFFLINE", Value: "1"})
	}
	caps := make([]corev1.Capability, 0, len(p.Capabilities))
	for _, c := range p.Capabilities {
		caps = append(caps, corev1.Capability(c))
	}
	health := &corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{Path: p.HealthPath, Port: intstr.FromString(portName)},
	}

	spec := corev1.PodSpec{
		// The model server never talks to the Kubernetes API.
		AutomountServiceAccountToken:  new(false),
		TerminationGracePeriodSeconds: new(int64(terminationGracePeriodSeconds)),
		SecurityContext: &corev1.PodSecurityContext{
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		InitContainers: downloadContainers(md, download),
		Containers: []corev1.Container{{
			Name:  containerName,
			Image: p.Image,
			Args:  p.Args,
			Env:   env,
			Ports: []corev1.ContainerPort{{
				Name:          portName,
				ContainerPort: p.Port,
				Protocol:      corev1.ProtocolTCP,
			}},
			Resources: containerResources(md),
			StartupProbe: &corev1.Probe{
				ProbeHandler:     *health,
				PeriodSeconds:    probePeriodSeconds,
				FailureThreshold: startupFailureThreshold(md),
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler:     *health,
				PeriodSeconds:    probePeriodSeconds,
				TimeoutSeconds:   probeTimeoutSeconds,
				FailureThreshold: 3,
			},
			// Liveness tolerates a minute of slow answers, so a pod that is
			// busy at peak load is not restarted.
			LivenessProbe: &corev1.Probe{
				ProbeHandler:     *health,
				PeriodSeconds:    probePeriodSeconds,
				TimeoutSeconds:   probeTimeoutSeconds,
				FailureThreshold: 6,
			},
			// The sleep action runs in the kubelet, so it also works for
			// distroless images that have no shell.
			Lifecycle: &corev1.Lifecycle{
				PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: preStopSleepSeconds}},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: volumeWeights, MountPath: p.ModelMountPath},
				{Name: volumeShm, MountPath: shmMountPath},
			},
			// runAsNonRoot and a read-only root filesystem are not set: the
			// official vLLM images run as root and write caches under the
			// home directory, and custom images may do the same.
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: new(false),
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
					Add:  caps,
				},
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
		}},
		Volumes: []corev1.Volume{
			{
				Name:                  volumeWeights,
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: weightCacheName(md.Name)},
			},
			// vLLM uses shared memory between its workers, and the container
			// runtime default of 64Mi is too small.
			{
				Name:     volumeShm,
				EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: new(shmSize(md))},
			},
		},
	}

	labels := versionLabels(md, version)
	annotations := map[string]string{
		annotationModelSource:   model.Source,
		annotationModelRevision: modelRevision(model),
	}
	hash, err := templateHash(labels, annotations, spec)
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	annotations[annotationTemplateHash] = hash
	return corev1.PodTemplateSpec{
		Labels:      labels,
		Annotations: annotations,
		Spec:        spec,
	}, nil
}

// downloadContainers returns the init container that downloads the model into
// the weight cache, or none when download is nil. Only this container gets the
// Hugging Face token; the model server loads from disk.
func downloadContainers(md *servingv1alpha1.ModelDeployment, download *hafenruntime.Download) []corev1.Container {
	if download == nil {
		return nil
	}
	env := envVars(download.Env)
	if ref := md.Spec.HFTokenSecretRef; ref != nil {
		key := ref.Key
		if key == "" {
			key = hafenruntime.EnvHFToken
		}
		env = append(env, corev1.EnvVar{
			Name: hafenruntime.EnvHFToken,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				Name: ref.Name,
				Key:  key,
			}},
		})
	}
	return []corev1.Container{{
		Name:         downloadContainerName,
		Image:        download.Image,
		Command:      download.Command,
		Env:          env,
		VolumeMounts: []corev1.VolumeMount{{Name: volumeWeights, MountPath: download.ModelMountPath}},
		Resources:    downloadResources(),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}}
}

// downloadResources sizes the download init container so namespaces with a
// ResourceQuota or LimitRange admit the pod. Downloads stream to disk in
// chunks, so half a CPU and 512Mi cover python, huggingface_hub and its
// parallel workers. Requests equal limits so the init container never lowers
// the pod's QoS class.
func downloadResources() corev1.ResourceRequirements {
	res := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("512Mi"),
	}
	return corev1.ResourceRequirements{Requests: res, Limits: res.DeepCopy()}
}

func envVars(in []hafenruntime.EnvVar) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(in))
	for _, e := range in {
		env = append(env, corev1.EnvVar{Name: e.Name, Value: e.Value})
	}
	return env
}

// shmSize caps /dev/shm at 2Gi, or at half the memory request when that is
// smaller. A memory-backed emptyDir counts against the container's memory
// limit, so an uncapped one could take the memory the model needs.
func shmSize(md *servingv1alpha1.ModelDeployment) resource.Quantity {
	limit := resource.NewQuantity(maxShmSize, resource.BinarySI)
	if res := md.Spec.Resources; res != nil && res.Memory != nil {
		half := resource.NewQuantity(res.Memory.Value()/2, resource.BinarySI)
		if half.Cmp(*limit) < 0 {
			return *half
		}
	}
	return *limit
}

// deploymentStrategy rolls GPU pods by removing one before adding one, so a
// rollout works on a node with a single free GPU. CPU pods use the Kubernetes
// defaults, written out so switching from GPU to CPU resets them.
func deploymentStrategy(md *servingv1alpha1.ModelDeployment) appsv1.DeploymentStrategy {
	surge, unavailable := intstr.FromString("25%"), intstr.FromString("25%")
	if res := md.Spec.Resources; res != nil && res.GPU > 0 {
		surge, unavailable = intstr.FromInt32(0), intstr.FromInt32(1)
	}
	return appsv1.DeploymentStrategy{
		Type:          appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: &surge, MaxUnavailable: &unavailable},
	}
}

func templateHash(labels, annotations map[string]string, spec corev1.PodSpec) (string, error) {
	b, err := json.Marshal(struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		Spec        corev1.PodSpec    `json:"spec"`
	}{labels, annotations, spec})
	if err != nil {
		return "", fmt.Errorf("hash pod template: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8]), nil
}

func modelRevision(m servingv1alpha1.ModelSource) string {
	if m.Revision == "" {
		return defaultRevision
	}
	return m.Revision
}
