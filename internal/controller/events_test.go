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
	"strings"
	"testing"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	hafenruntime "github.com/sahidhossen/hafen/internal/runtime"
)

const testRouterEndpoint = "http://router.test.svc/v1"

const testDownloaderImage = "downloader:test"

// newTestReconciler returns a reconciler for envtest with a fake recorder.
// The buffer is large because a full FakeRecorder blocks the reconcile.
func newTestReconciler() (*ModelDeploymentReconciler, *events.FakeRecorder) {
	recorder := events.NewFakeRecorder(100)
	return &ModelDeploymentReconciler{
		Client:                k8sClient,
		Scheme:                k8sClient.Scheme(),
		Recorder:              recorder,
		RouterEndpoint:        testRouterEndpoint,
		WeightDownloaderImage: testDownloaderImage,
	}, recorder
}

// drainEvents returns the events recorded since the last call.
func drainEvents(recorder *events.FakeRecorder) []string {
	var got []string
	for {
		select {
		case e := <-recorder.Events:
			got = append(got, e)
		default:
			return got
		}
	}
}

var _ = Describe("ModelDeployment events", func() {
	const namespace = "default"

	var (
		reconciler *ModelDeploymentReconciler
		recorder   *events.FakeRecorder
		md         *servingv1alpha1.ModelDeployment
		stableKey  types.NamespacedName
		pvcKey     types.NamespacedName
	)

	reconcileMD := func() error {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
		return err
	}

	create := func(cache *servingv1alpha1.CacheSpec) {
		md = &servingv1alpha1.ModelDeployment{
			Name: uniqueName("events"), Namespace: namespace,
			Spec: servingv1alpha1.ModelDeploymentSpec{
				Runtime: servingv1alpha1.RuntimeVLLM,
				Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
				Cache:   cache,
			},
		}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		stableKey = types.NamespacedName{Name: md.Name + "-stable", Namespace: namespace}
		pvcKey = types.NamespacedName{Name: md.Name + "-weights", Namespace: namespace}
		// envtest has no garbage collector or pvc-protection controller.
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &appsv1.Deployment{Name: stableKey.Name, Namespace: namespace}))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: stableKey.Name, Namespace: namespace}))).To(Succeed())
			pvc := &corev1.PersistentVolumeClaim{}
			if err := k8sClient.Get(ctx, pvcKey, pvc); err == nil {
				pvc.Finalizers = nil
				Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pvc))).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	}

	BeforeEach(func() {
		reconciler, recorder = newTestReconciler()
	})

	It("records what the first reconcile created, then nothing while unchanged", func() {
		create(nil)
		Expect(reconcileMD()).To(Succeed())
		Expect(drainEvents(recorder)).To(ConsistOf(
			"Normal CacheCreated created pvc "+pvcKey.Name+" (20Gi)",
			"Normal WorkloadCreated created stable deployment "+stableKey.Name+" for Qwen/Qwen3-0.6B@main with 1 replicas",
			"Normal ServiceCreated created service "+stableKey.Name+" on port 8000 for the stable version",
			"Normal PhaseChanged None -> Pending, 0/0 stable replicas ready",
		))

		Expect(reconcileMD()).To(Succeed())
		Expect(drainEvents(recorder)).To(BeEmpty())
	})

	It("records phase changes and model rollouts", func() {
		create(nil)
		Expect(reconcileMD()).To(Succeed())
		drainEvents(recorder)

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, stableKey, dep)).To(Succeed())
		dep.Status = appsv1.DeploymentStatus{
			ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		Expect(reconcileMD()).To(Succeed())
		Expect(drainEvents(recorder)).To(ConsistOf("Normal PhaseChanged Pending -> Ready, 1/1 stable replicas ready"))

		oldHash := dep.Spec.Template.Annotations[annotationTemplateHash]
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		md.Spec.Model.Revision = "v2"
		Expect(k8sClient.Update(ctx, md)).To(Succeed())
		Expect(reconcileMD()).To(Succeed())

		Expect(k8sClient.Get(ctx, stableKey, dep)).To(Succeed())
		newHash := dep.Spec.Template.Annotations[annotationTemplateHash]
		Expect(drainEvents(recorder)).To(ConsistOf(
			"Normal WorkloadUpdated rolled stable to Qwen/Qwen3-0.6B@v2, template " + oldHash + " -> " + newHash + ", 1 replicas",
		))
	})

	It("records a failed reconcile once per distinct error", func() {
		create(nil)
		other := &corev1.ConfigMap{Name: uniqueName("owner"), Namespace: namespace}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, other)).To(Succeed()) })
		Expect(k8sClient.Create(ctx, &corev1.Service{
			Name: stableKey.Name, Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: other.Name, UID: other.UID, Controller: new(true),
			}},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
		})).To(Succeed())

		err := reconcileMD()
		Expect(err).To(HaveOccurred())
		Expect(drainEvents(recorder)).To(ContainElements(
			"Warning ReconcileFailed "+err.Error(),
			"Warning PhaseChanged None -> Failed, 0/0 stable replicas ready",
		))

		Expect(reconcileMD()).NotTo(Succeed())
		Expect(drainEvents(recorder)).To(BeEmpty())
	})

	It("records a cache resize", func() {
		class := &storagev1.StorageClass{
			Name:                 uniqueName("expandable"),
			Provisioner:          "example.com/fake",
			AllowVolumeExpansion: new(true),
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, class)).To(Succeed()) })
		create(&servingv1alpha1.CacheSpec{StorageClassName: new(class.Name)})
		Expect(reconcileMD()).To(Succeed())
		drainEvents(recorder)

		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		md.Spec.Cache.Size = new(resource.MustParse("30Gi"))
		Expect(k8sClient.Update(ctx, md)).To(Succeed())
		Expect(reconcileMD()).To(Succeed())
		Expect(drainEvents(recorder)).To(ConsistOf("Normal CacheResized resized pvc " + pvcKey.Name + " from 20Gi to 30Gi"))
	})

	It("refuses a vllm cpu pod without memory for the kv cache instead of rendering one", func() {
		create(nil)
		md.Spec.Resources = &servingv1alpha1.ResourcesSpec{Memory: new(resource.MustParse("4Gi"))}
		Expect(k8sClient.Update(ctx, md)).To(Succeed())

		Expect(reconcileMD()).To(MatchError(hafenruntime.ErrInsufficientMemory))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, stableKey, &appsv1.Deployment{}))).To(BeTrue(),
			"a pod that would be OOM-killed in warmup is never rendered")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		degraded := meta.FindStatusCondition(md.Status.Conditions, conditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Reason).To(Equal(reasonInsufficientMemory))
		Expect(md.Status.Phase).To(Equal(servingv1alpha1.PhaseFailed))
		Expect(drainEvents(recorder)).To(ContainElement(
			"Warning InsufficientMemory build stable runtime profile for default/" + md.Name +
				": memory too small for vllm on cpu: memory 4Gi leaves a 512Mi KV cache after the 3Gi runtime baseline; " +
				"request at least 6Gi or set --kv-cache-memory-bytes in engine.args"))

		By("starting the workload once the memory request is raised")
		md.Spec.Resources.Memory = new(resource.MustParse("6Gi"))
		Expect(k8sClient.Update(ctx, md)).To(Succeed())
		Expect(reconcileMD()).To(Succeed())
		Expect(k8sClient.Get(ctx, stableKey, &appsv1.Deployment{})).To(Succeed())
	})
})

func TestTruncateNote(t *testing.T) {
	tests := []struct {
		name    string
		note    string
		wantLen int
	}{
		{name: "short note is kept", note: "created pvc a-weights (20Gi)", wantLen: 28},
		{name: "exactly at the limit", note: strings.Repeat("a", maxEventNoteBytes), wantLen: maxEventNoteBytes},
		{name: "long note is cut", note: strings.Repeat("a", 5000), wantLen: maxEventNoteBytes},
		{name: "cut on a rune boundary", note: strings.Repeat("ü", 1000), wantLen: maxEventNoteBytes - 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateNote(tt.note)
			if len(got) != tt.wantLen || !utf8.ValidString(got) {
				t.Errorf("truncateNote() has %d bytes (valid UTF-8: %t), want %d", len(got), utf8.ValidString(got), tt.wantLen)
			}
			if len(tt.note) > maxEventNoteBytes && !strings.HasSuffix(got, "...") {
				t.Errorf("truncateNote() = %q, want a ... suffix", got[len(got)-10:])
			}
		})
	}
}
