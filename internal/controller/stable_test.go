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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
)

var _ = Describe("Stable Deployment and Service", func() {
	const namespace = "default"

	var (
		reconciler *ModelDeploymentReconciler
		md         *servingv1alpha1.ModelDeployment
		key        types.NamespacedName
	)

	reconcileOnce := func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
		Expect(err).NotTo(HaveOccurred())
	}

	getDeployment := func() *appsv1.Deployment {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		return dep
	}

	getService := func() *corev1.Service {
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		return svc
	}

	create := func(spec servingv1alpha1.ModelDeploymentSpec) {
		md = &servingv1alpha1.ModelDeployment{Name: uniqueName("stable"), Namespace: namespace, Spec: spec}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		key = types.NamespacedName{Name: md.Name + "-stable", Namespace: namespace}
		// envtest has no garbage collector, so owned objects are removed here.
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{Name: key.Name, Namespace: namespace}))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: key.Name, Namespace: namespace}))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	}

	expectOwned := func(obj metav1.Object) {
		owner := metav1.GetControllerOf(obj)
		Expect(owner).NotTo(BeNil())
		Expect(owner.Kind).To(Equal("ModelDeployment"))
		Expect(owner.UID).To(Equal(md.UID))
		Expect(obj.GetLabels()).To(Equal(map[string]string{
			"app.kubernetes.io/name":       "hafen",
			"app.kubernetes.io/managed-by": "hafen",
			"hafen.dev/model-deployment":   md.Name,
			"hafen.dev/version":            "stable",
		}))
	}

	modelServer := func(dep *appsv1.Deployment) corev1.Container {
		Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
		c := dep.Spec.Template.Spec.Containers[0]
		Expect(c.Name).To(Equal("model-server"))
		return c
	}

	BeforeEach(func() {
		reconciler, _ = newTestReconciler()
	})

	It("builds a GPU vLLM Deployment and its Service", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
			Engine:    &servingv1alpha1.EngineSpec{Args: []string{"--enable-auto-tool-choice"}},
			Resources: &servingv1alpha1.ResourcesSpec{GPU: 2, Memory: new(resource.MustParse("24Gi"))},
		})
		reconcileOnce()

		dep := getDeployment()
		expectOwned(dep)
		selector := map[string]string{"hafen.dev/model-deployment": md.Name, "hafen.dev/version": "stable"}
		Expect(dep.Spec.Selector.MatchLabels).To(Equal(selector))
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)))

		tpl := dep.Spec.Template
		Expect(tpl.Labels).To(HaveKeyWithValue("hafen.dev/version", "stable"))
		Expect(tpl.Annotations).To(HaveKey("hafen.dev/template-hash"))
		Expect(*tpl.Spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(tpl.Spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))

		c := modelServer(dep)
		Expect(c.Image).To(Equal(hafenruntime.VLLMGPUImage))
		Expect(c.Args).To(ContainElements("/models/hf/Qwen/Qwen3-0.6B/main", "--enable-auto-tool-choice"))
		Expect(c.Env).To(ContainElement(corev1.EnvVar{Name: "HF_HOME", Value: "/models"}))
		Expect(c.Ports).To(ConsistOf(corev1.ContainerPort{Name: "http", ContainerPort: 8000, Protocol: corev1.ProtocolTCP}))

		Expect(c.Resources.Limits.Name("nvidia.com/gpu", resource.DecimalSI).Value()).To(Equal(int64(2)))
		Expect(c.Resources.Limits.Memory().Cmp(resource.MustParse("24Gi"))).To(Equal(0))
		Expect(c.Resources.Requests.Memory().Cmp(resource.MustParse("24Gi"))).To(Equal(0))
		Expect(c.Resources.Requests).NotTo(HaveKey(corev1.ResourceName("nvidia.com/gpu")))

		for _, probe := range []*corev1.Probe{c.StartupProbe, c.ReadinessProbe, c.LivenessProbe} {
			Expect(probe).NotTo(BeNil())
			Expect(probe.HTTPGet.Path).To(Equal("/health"))
			Expect(probe.HTTPGet.Port).To(Equal(intstr.FromString("http")))
			Expect(probe.PeriodSeconds).To(Equal(int32(10)))
		}
		Expect(c.StartupProbe.FailureThreshold).To(Equal(int32(18)), "180s coldStartTimeout / 10s period")
		Expect(c.ReadinessProbe.TimeoutSeconds).To(Equal(int32(5)))
		Expect(c.ReadinessProbe.FailureThreshold).To(Equal(int32(3)))
		Expect(c.LivenessProbe.TimeoutSeconds).To(Equal(int32(5)))
		Expect(c.LivenessProbe.FailureThreshold).To(Equal(int32(6)))
		Expect(*tpl.Spec.TerminationGracePeriodSeconds).To(Equal(int64(60)))
		Expect(c.Lifecycle.PreStop.Sleep).To(Equal(&corev1.SleepAction{Seconds: 10}), "native sleep works without a shell")

		Expect(dep.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
		Expect(*dep.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromInt32(0)))
		Expect(*dep.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromInt32(1)))

		Expect(*c.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(c.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
		Expect(c.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		Expect(c.SecurityContext.Capabilities.Add).To(BeEmpty())

		Expect(c.VolumeMounts).To(ConsistOf(
			corev1.VolumeMount{Name: "weights", MountPath: "/models"},
			corev1.VolumeMount{Name: "shm", MountPath: "/dev/shm"},
		))
		volumes := map[string]corev1.VolumeSource{}
		for _, v := range tpl.Spec.Volumes {
			volumes[v.Name] = v.VolumeSource
		}
		Expect(volumes["weights"].PersistentVolumeClaim.ClaimName).To(Equal(md.Name + "-weights"))
		Expect(volumes["shm"].EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory))
		Expect(volumes["shm"].EmptyDir.SizeLimit.Cmp(resource.MustParse("2Gi"))).To(Equal(0), "capped at 2Gi")

		svc := getService()
		expectOwned(svc)
		Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		Expect(svc.Spec.Selector).To(Equal(selector))
		Expect(svc.Spec.Ports).To(ConsistOf(corev1.ServicePort{
			Name: "http", Port: 8000, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP,
		}))
	})

	It("builds a CPU vLLM Deployment with SYS_NICE and no GPU", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
			Resources: &servingv1alpha1.ResourcesSpec{GPU: 0, Memory: new(resource.MustParse("6Gi"))},
		})
		reconcileOnce()

		dep := getDeployment()
		Expect(*dep.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromString("25%")))
		Expect(*dep.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromString("25%")))
		Expect(dep.Spec.Template.Spec.Volumes[1].EmptyDir.SizeLimit.Cmp(resource.MustParse("2Gi"))).To(Equal(0),
			"half of 6Gi is not below the 2Gi cap")

		c := modelServer(dep)
		Expect(c.Image).To(Equal(hafenruntime.VLLMCPUImage))
		Expect(c.SecurityContext.Capabilities.Add).To(ConsistOf(corev1.Capability("SYS_NICE")))
		Expect(c.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		Expect(c.Args).To(ContainElements("--kv-cache-memory-bytes", "1610612736", "--max-model-len", "8192"),
			"the KV cache gets half of the 6Gi memory request above the 3Gi baseline")
		Expect(c.Resources.Limits).NotTo(HaveKey(corev1.ResourceName("nvidia.com/gpu")))
		Expect(c.Resources.Limits.Memory().Cmp(resource.MustParse("6Gi"))).To(Equal(0))
	})

	It("downloads the weights in an init container with the token from a Secret", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime:          servingv1alpha1.RuntimeVLLM,
			Model:            servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "v1"},
			HFTokenSecretRef: &servingv1alpha1.SecretKeyRef{Name: "hf"},
		})
		reconcileOnce()

		spec := getDeployment().Spec.Template.Spec
		Expect(spec.InitContainers).To(HaveLen(1))
		init := spec.InitContainers[0]
		Expect(init.Name).To(Equal("download-weights"))
		Expect(init.Image).To(Equal(testDownloaderImage))
		Expect(init.Command[:2]).To(Equal([]string{"python3", "-c"}))
		Expect(init.VolumeMounts).To(Equal([]corev1.VolumeMount{{Name: "weights", MountPath: "/models"}}))
		Expect(init.Env).To(ContainElements(
			corev1.EnvVar{Name: "MODEL_PATH", Value: "/models/hf/Qwen/Qwen3-0.6B/v1"},
			corev1.EnvVar{Name: "MODEL_ID", Value: "Qwen/Qwen3-0.6B"},
			corev1.EnvVar{Name: "MODEL_REVISION", Value: "v1"},
			corev1.EnvVar{Name: "HF_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				Name: "hf", Key: "HF_TOKEN",
			}}},
		), "the key defaults to HF_TOKEN")
		Expect(init.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		Expect(*init.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(init.Resources.Requests).To(Equal(init.Resources.Limits), "requests equal limits")
		Expect(init.Resources.Limits.Cpu().Cmp(resource.MustParse("500m"))).To(Equal(0))
		Expect(init.Resources.Limits.Memory().Cmp(resource.MustParse("512Mi"))).To(Equal(0))

		c := modelServer(getDeployment())
		Expect(c.Args[0]).To(Equal("/models/hf/Qwen/Qwen3-0.6B/v1"), "vLLM serves the downloaded copy")
		Expect(c.Env).NotTo(ContainElement(HaveField("Name", "HF_TOKEN")), "only the downloader sees the token")
		Expect(c.Env).To(ContainElement(corev1.EnvVar{Name: "HF_HUB_OFFLINE", Value: "1"}), "vLLM never reaches the Hub")
	})

	It("skips the download when no downloader image is set", func() {
		reconciler.WeightDownloaderImage = ""
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
		})
		reconcileOnce()

		Expect(getDeployment().Spec.Template.Spec.InitContainers).To(BeEmpty())
		Expect(modelServer(getDeployment()).Env).NotTo(ContainElement(HaveField("Name", "HF_HUB_OFFLINE")),
			"set only when the init container downloads")
	})

	It("builds a custom runtime Deployment", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeCustom,
			Model:   servingv1alpha1.ModelSource{Source: "hf://org/model", Revision: "v1.0"},
			Engine:  &servingv1alpha1.EngineSpec{Image: "ghcr.io/org/server:1.0", Port: new(int32(9000))},
			Scaling: &servingv1alpha1.ScalingSpec{
				MinReplicas:      new(int32(2)),
				MaxReplicas:      new(int32(4)),
				ColdStartTimeout: &metav1.Duration{Duration: 65 * time.Second},
			},
		})
		reconcileOnce()

		dep := getDeployment()
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
		c := modelServer(dep)
		Expect(c.Image).To(Equal("ghcr.io/org/server:1.0"))
		Expect(c.Env).To(ContainElement(corev1.EnvVar{Name: "MODEL_PATH", Value: "/models/hf/org/model/v1.0"}))
		Expect(c.Ports[0].ContainerPort).To(Equal(int32(9000)))
		Expect(c.ReadinessProbe.HTTPGet.Path).To(Equal("/healthz"))
		Expect(c.StartupProbe.FailureThreshold).To(Equal(int32(7)), "65s rounded up to whole 10s periods")
		Expect(c.Resources.Limits).To(BeEmpty())
		Expect(dep.Spec.Template.Spec.Volumes[1].EmptyDir.SizeLimit.Cmp(resource.MustParse("2Gi"))).To(Equal(0))

		Expect(getService().Spec.Ports[0].Port).To(Equal(int32(8000)))
	})

	It("runs at least one replica when minReplicas is 0", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://org/model"},
			Scaling: &servingv1alpha1.ScalingSpec{MinReplicas: new(int32(0))},
		})
		reconcileOnce()
		Expect(*getDeployment().Spec.Replicas).To(Equal(int32(1)))
	})

	It("caps shared memory at half a small memory request and stays idempotent on CPU", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     servingv1alpha1.ModelSource{Source: "hf://org/model"},
			Engine:    &servingv1alpha1.EngineSpec{Args: []string{"--kv-cache-memory-bytes=268435456"}},
			Resources: &servingv1alpha1.ResourcesSpec{Memory: new(resource.MustParse("3Gi"))},
		})
		reconcileOnce()
		dep := getDeployment()
		Expect(dep.Spec.Template.Spec.Volumes[1].EmptyDir.SizeLimit.Cmp(resource.MustParse("1536Mi"))).To(Equal(0))

		reconcileOnce()
		Expect(getDeployment().ResourceVersion).To(Equal(dep.ResourceVersion))
	})

	It("updates the pod template when the spec changes", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://org/model"},
		})
		reconcileOnce()
		oldHash := getDeployment().Spec.Template.Annotations["hafen.dev/template-hash"]

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		md.Spec.Engine = &servingv1alpha1.EngineSpec{Args: []string{"--max-model-len=4096"}}
		Expect(k8sClient.Update(ctx, md)).To(Succeed())
		reconcileOnce()

		dep := getDeployment()
		Expect(dep.Spec.Template.Annotations["hafen.dev/template-hash"]).NotTo(Equal(oldHash))
		Expect(modelServer(dep).Args).To(ContainElement("--max-model-len=4096"))
	})

	It("makes no changes on a second reconcile", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     servingv1alpha1.ModelSource{Source: "hf://org/model"},
			Resources: &servingv1alpha1.ResourcesSpec{GPU: 1},
		})
		reconcileOnce()
		depVersion := getDeployment().ResourceVersion
		svcVersion := getService().ResourceVersion

		reconcileOnce()
		Expect(getDeployment().ResourceVersion).To(Equal(depVersion))
		Expect(getService().ResourceVersion).To(Equal(svcVersion))
	})

	It("recreates a deleted Deployment", func() {
		create(servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeVLLM,
			Model:   servingv1alpha1.ModelSource{Source: "hf://org/model"},
		})
		reconcileOnce()
		dep := getDeployment()
		oldUID := dep.UID

		Expect(k8sClient.Delete(ctx, dep)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))
		}).Should(BeTrue())

		reconcileOnce()
		Expect(getDeployment().UID).NotTo(Equal(oldUID))
	})
})
