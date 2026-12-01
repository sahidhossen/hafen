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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

var _ = Describe("Weight cache PVC", func() {
	const namespace = "default"

	var (
		reconciler *ModelDeploymentReconciler
		md         *servingv1alpha1.ModelDeployment
		pvcKey     types.NamespacedName
	)

	newModelDeployment := func(cache *servingv1alpha1.CacheSpec) *servingv1alpha1.ModelDeployment {
		return &servingv1alpha1.ModelDeployment{
			Name: uniqueName("cache"), Namespace: namespace,
			Spec: servingv1alpha1.ModelDeploymentSpec{
				Runtime: servingv1alpha1.RuntimeVLLM,
				Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
				Cache:   cache,
			},
		}
	}

	reconcileOnce := func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(md)})
		Expect(err).NotTo(HaveOccurred())
	}

	getPVC := func() *corev1.PersistentVolumeClaim {
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		return pvc
	}

	// envtest runs no controller manager, so neither the garbage collector nor
	// the pvc-protection finalizer controller cleans up after a test.
	deletePVC := func() {
		pvc := &corev1.PersistentVolumeClaim{}
		if err := k8sClient.Get(ctx, pvcKey, pvc); apierrors.IsNotFound(err) {
			return
		}
		Expect(k8sClient.Delete(ctx, pvc)).To(Succeed())
		Eventually(func(g Gomega) {
			current := &corev1.PersistentVolumeClaim{}
			err := k8sClient.Get(ctx, pvcKey, current)
			if apierrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			current.Finalizers = nil
			g.Expect(k8sClient.Update(ctx, current)).To(Succeed())
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, pvcKey, current))).To(BeTrue())
		}).Should(Succeed())
	}

	create := func(cache *servingv1alpha1.CacheSpec) {
		md = newModelDeployment(cache)
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		pvcKey = types.NamespacedName{Name: md.Name + "-weights", Namespace: namespace}
		DeferCleanup(func() {
			deletePVC()
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, md))).To(Succeed())
		})
	}

	BeforeEach(func() {
		reconciler = &ModelDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	It("creates the PVC with defaults, labels and an owner reference", func() {
		create(nil)
		reconcileOnce()

		pvc := getPVC()
		Expect(pvc.Spec.AccessModes).To(ConsistOf(corev1.ReadWriteOnce))
		Expect(pvc.Spec.StorageClassName).To(BeNil())
		Expect(pvc.Spec.Resources.Requests.Storage().Cmp(resource.MustParse("20Gi"))).To(Equal(0))
		Expect(pvc.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "hafen"))
		Expect(pvc.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "hafen"))
		Expect(pvc.Labels).To(HaveKeyWithValue("hafen.dev/model-deployment", md.Name))

		owner := metav1.GetControllerOf(pvc)
		Expect(owner).NotTo(BeNil())
		Expect(owner.Kind).To(Equal("ModelDeployment"))
		Expect(owner.Name).To(Equal(md.Name))
		Expect(owner.UID).To(Equal(md.UID))
	})

	It("creates the PVC with the configured size, class and access mode", func() {
		create(&servingv1alpha1.CacheSpec{
			Size:             new(resource.MustParse("50Gi")),
			StorageClassName: new("shared-nfs"),
			AccessMode:       servingv1alpha1.CacheReadWriteMany,
		})
		reconcileOnce()

		pvc := getPVC()
		Expect(pvc.Spec.AccessModes).To(ConsistOf(corev1.ReadWriteMany))
		Expect(pvc.Spec.StorageClassName).To(Equal(new("shared-nfs")))
		Expect(pvc.Spec.Resources.Requests.Storage().Cmp(resource.MustParse("50Gi"))).To(Equal(0))
	})

	It("makes no changes on a second reconcile", func() {
		create(nil)
		reconcileOnce()
		before := getPVC().ResourceVersion

		reconcileOnce()
		Expect(getPVC().ResourceVersion).To(Equal(before))
	})

	It("recreates a deleted PVC", func() {
		create(nil)
		reconcileOnce()
		oldUID := getPVC().UID

		deletePVC()
		reconcileOnce()
		Expect(getPVC().UID).NotTo(Equal(oldUID))
	})

	It("does not change storage class or access mode of an existing PVC", func() {
		create(nil)
		reconcileOnce()

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		md.Spec.Cache.StorageClassName = new("other")
		md.Spec.Cache.AccessMode = servingv1alpha1.CacheReadWriteMany
		Expect(k8sClient.Update(ctx, md)).To(Succeed())
		before := getPVC().ResourceVersion

		reconcileOnce()
		pvc := getPVC()
		Expect(pvc.ResourceVersion).To(Equal(before))
		Expect(pvc.Spec.StorageClassName).To(BeNil())
		Expect(pvc.Spec.AccessModes).To(ConsistOf(corev1.ReadWriteOnce))
	})

	It("grows a bound PVC when the size increases", func() {
		class := &storagev1.StorageClass{
			Name:                 uniqueName("expandable"),
			Provisioner:          "example.com/fake",
			AllowVolumeExpansion: new(true),
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, class)).To(Succeed()) })

		create(&servingv1alpha1.CacheSpec{StorageClassName: new(class.Name)})
		reconcileOnce()

		By("waiting while the claim is unbound")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		md.Spec.Cache.Size = new(resource.MustParse("30Gi"))
		Expect(k8sClient.Update(ctx, md)).To(Succeed())
		reconcileOnce()
		Expect(getPVC().Spec.Resources.Requests.Storage().Cmp(resource.MustParse("20Gi"))).To(Equal(0))

		By("growing once the claim is bound")
		pvc := getPVC()
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
		reconcileOnce()
		Expect(getPVC().Spec.Resources.Requests.Storage().Cmp(resource.MustParse("30Gi"))).To(Equal(0))
	})

	It("rejects a smaller cache size", func() {
		create(&servingv1alpha1.CacheSpec{Size: new(resource.MustParse("50Gi"))})

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(md), md)).To(Succeed())
		md.Spec.Cache.Size = new(resource.MustParse("40Gi"))
		err := k8sClient.Update(ctx, md)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring("cache.size can only be increased"))
	})

	It("does nothing for a missing ModelDeployment", func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "missing", Namespace: namespace})
		Expect(err).NotTo(HaveOccurred())
	})
})
