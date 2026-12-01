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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

const validationNamespace = "default"

var nameCounter int

func uniqueName(prefix string) string {
	nameCounter++
	return fmt.Sprintf("%s-%d", prefix, nameCounter)
}

func objectFromYAML(manifest string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	Expect(yaml.Unmarshal([]byte(manifest), &obj.Object)).To(Succeed())
	obj.SetNamespace(validationNamespace)
	return obj
}

// specManifest wraps a spec body in a ModelDeployment with a unique name.
func specManifest(spec string) *unstructured.Unstructured {
	obj := objectFromYAML("apiVersion: serving.hafen.dev/v1alpha1\nkind: ModelDeployment\nspec:\n" + spec)
	obj.SetName(uniqueName("md"))
	return obj
}

func deleteObject(obj *unstructured.Unstructured) {
	DeferCleanup(func() {
		Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
	})
}

var _ = Describe("ModelDeployment validation", func() {
	DescribeTable("accepts the samples and examples",
		func(file string) {
			manifest, err := os.ReadFile(filepath.Join("..", "..", file))
			Expect(err).NotTo(HaveOccurred())
			obj := objectFromYAML(string(manifest))
			obj.SetName(uniqueName(obj.GetName()))
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			deleteObject(obj)
		},
		Entry("full sample", "config/samples/serving_v1alpha1_modeldeployment.yaml"),
		Entry("CPU sample", "config/samples/serving_v1alpha1_modeldeployment_cpu.yaml"),
		Entry("TEI embeddings example", "examples/tei-embeddings/modeldeployment.yaml"),
	)

	It("applies defaults to a minimal object", func() {
		md := &servingv1alpha1.ModelDeployment{
			Name:      uniqueName("defaults"),
			Namespace: validationNamespace,
			Spec: servingv1alpha1.ModelDeploymentSpec{
				Runtime: servingv1alpha1.RuntimeVLLM,
				Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
				Rollout: &servingv1alpha1.RolloutSpec{
					Canary: &servingv1alpha1.CanarySpec{
						Model: servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3.5-0.8B"},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, md)).To(Succeed()) })

		got := &servingv1alpha1.ModelDeployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: md.Name, Namespace: validationNamespace}, got)).To(Succeed())

		Expect(got.Spec.Model.Revision).To(Equal("main"))
		s := got.Spec.Scaling
		Expect(s).NotTo(BeNil())
		Expect(*s.MinReplicas).To(Equal(int32(1)))
		Expect(*s.MaxReplicas).To(Equal(int32(1)))
		Expect(*s.TargetQueueDepth).To(Equal(int32(5)))
		Expect(*s.MaxKVCacheUsagePercent).To(Equal(int32(80)))
		Expect(s.ScaleToZeroAfter.Duration).To(Equal(15 * time.Minute))
		Expect(s.ColdStartTimeout.Duration).To(Equal(180 * time.Second))

		c := got.Spec.Cache
		Expect(c).NotTo(BeNil())
		Expect(c.Size.String()).To(Equal("20Gi"))
		Expect(c.AccessMode).To(Equal(servingv1alpha1.CacheReadWriteOnce))
		Expect(c.StorageClassName).To(BeNil())

		r := got.Spec.Rollout
		Expect(r.Canary.Weight).To(Equal(int32(10)))
		Expect(r.Canary.Model.Revision).To(Equal("main"))
		Expect(r.Analysis).NotTo(BeNil())
		Expect(r.Analysis.Interval.Duration).To(Equal(time.Minute))
		Expect(r.Analysis.PromoteAfter.Duration).To(Equal(10 * time.Minute))
		Expect(r.Analysis.MaxP95TTFT.Duration).To(Equal(800 * time.Millisecond))
		Expect(*r.Analysis.MaxErrorRatePercent).To(Equal(int32(2)))
	})

	It("defaults the engine port for a custom runtime", func() {
		md := &servingv1alpha1.ModelDeployment{
			Name:      uniqueName("custom"),
			Namespace: validationNamespace,
			Spec: servingv1alpha1.ModelDeploymentSpec{
				Runtime: servingv1alpha1.RuntimeCustom,
				Model:   servingv1alpha1.ModelSource{Source: "hf://org/model"},
				Engine: &servingv1alpha1.EngineSpec{
					Image:            "ghcr.io/org/server:1.0",
					HealthPath:       "/ready",
					QueueDepthMetric: "te_queue_size",
				},
			},
		}
		Expect(k8sClient.Create(ctx, md)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, md)).To(Succeed()) })

		got := &servingv1alpha1.ModelDeployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: md.Name, Namespace: validationNamespace}, got)).To(Succeed())
		Expect(*got.Spec.Engine.Port).To(Equal(int32(8000)))
		Expect(got.Spec.Engine.HealthPath).To(Equal("/ready"))
		Expect(got.Spec.Engine.QueueDepthMetric).To(Equal("te_queue_size"))
	})

	It("caps the name at 50 characters", func() {
		ok := specManifest("  runtime: vllm\n  model: {source: hf://org/model}\n")
		ok.SetName(strings.Repeat("a", 50))
		Expect(k8sClient.Create(ctx, ok)).To(Succeed())
		deleteObject(ok)

		tooLong := specManifest("  runtime: vllm\n  model: {source: hf://org/model}\n")
		tooLong.SetName(strings.Repeat("a", 51))
		err := k8sClient.Create(ctx, tooLong)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring("metadata.name must be at most 50 characters"))
	})

	DescribeTable("rejects names that are not DNS-1035 labels",
		func(name string) {
			obj := specManifest("  runtime: vllm\n  model: {source: hf://org/model}\n")
			obj.SetName(name)
			err := k8sClient.Create(ctx, obj)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got %v", err)
			Expect(err.Error()).To(ContainSubstring("metadata.name must be a DNS-1035 label"))
		},
		Entry("leading digit", "1bot"),
		Entry("dot", "a.b"),
	)

	DescribeTable("accepts valid specs",
		func(spec string) {
			obj := specManifest(spec)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			deleteObject(obj)
		},
		Entry("CPU mode with custom runtime", `
  runtime: custom
  model: {source: hf://org/model}
  engine: {image: ghcr.io/org/server:1.0}
  resources: {gpu: 0, memory: 4Gi}`),
		Entry("minReplicas equal to maxReplicas", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {minReplicas: 3, maxReplicas: 3}`),
		Entry("percent limits at their bounds", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {maxKvCacheUsagePercent: 100}
  rollout: {analysis: {maxErrorRatePercent: 0}}`),
		Entry("canary with the stable source and a new revision", `
  runtime: vllm
  model: {source: hf://org/a, revision: v1}
  rollout: {canary: {model: {source: hf://org/a, revision: v2}}}`),
		Entry("revision with a path, a SHA and a tag", `
  runtime: vllm
  model: {source: hf://org/a, revision: refs/pr/1}
  rollout: {canary: {model: {source: hf://org/a, revision: 2f9c1e0b8a7d6c5e4f3a2b1c0d9e8f7a6b5c4d3e}}}`),
		Entry("revision v1.0 with dots inside a segment", `
  runtime: vllm
  model: {source: hf://org/a, revision: v1.0..rc1}`),
		Entry("cache size of exactly 1Gi", `
  runtime: vllm
  model: {source: hf://org/model}
  cache: {size: 1Gi}`),
		Entry("canary weight 99", `
  runtime: vllm
  model: {source: hf://org/a}
  rollout: {canary: {model: {source: hf://org/b}, weight: 99}}`),
		Entry("hf token secret with a custom key", `
  runtime: vllm
  model: {source: hf://org/model}
  hfTokenSecretRef: {name: hf.token-1, key: token}`),
	)

	DescribeTable("rejects invalid specs",
		func(spec, wantMessage string) {
			err := k8sClient.Create(ctx, specManifest(spec))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got %v", err)
			Expect(err.Error()).To(ContainSubstring(wantMessage))
		},
		Entry("missing runtime", `
  model: {source: hf://org/model}`, "spec.runtime: Required value"),
		Entry("unknown runtime", `
  runtime: tgi
  model: {source: hf://org/model}`, `spec.runtime: Unsupported value: "tgi"`),
		Entry("missing model source", `
  runtime: vllm
  model: {revision: main}`, "spec.model.source: Required value"),
		Entry("model source without hf scheme", `
  runtime: vllm
  model: {source: Qwen/Qwen3-0.6B}`, "spec.model.source: Invalid value"),
		Entry("model source with extra path", `
  runtime: vllm
  model: {source: hf://org/model/extra}`, "spec.model.source: Invalid value"),
		Entry("negative gpu", `
  runtime: vllm
  model: {source: hf://org/model}
  resources: {gpu: -1}`, "spec.resources.gpu"),
		Entry("minReplicas above maxReplicas", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {minReplicas: 3, maxReplicas: 2}`, "minReplicas must be less than or equal to maxReplicas"),
		Entry("minReplicas above defaulted maxReplicas", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {minReplicas: 2}`, "minReplicas must be less than or equal to maxReplicas"),
		Entry("maxReplicas of zero", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {minReplicas: 0, maxReplicas: 0}`, "spec.scaling.maxReplicas"),
		Entry("maxKvCacheUsagePercent of zero", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {maxKvCacheUsagePercent: 0}`, "spec.scaling.maxKvCacheUsagePercent"),
		Entry("maxKvCacheUsagePercent above 100", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {maxKvCacheUsagePercent: 101}`, "spec.scaling.maxKvCacheUsagePercent"),
		Entry("negative maxErrorRatePercent", `
  runtime: vllm
  model: {source: hf://org/model}
  rollout: {analysis: {maxErrorRatePercent: -1}}`, "spec.rollout.analysis.maxErrorRatePercent"),
		Entry("maxErrorRatePercent above 100", `
  runtime: vllm
  model: {source: hf://org/model}
  rollout: {analysis: {maxErrorRatePercent: 101}}`, "spec.rollout.analysis.maxErrorRatePercent"),
		Entry("fractional maxErrorRatePercent", `
  runtime: vllm
  model: {source: hf://org/model}
  rollout: {analysis: {maxErrorRatePercent: 0.5}}`, "spec.rollout.analysis.maxErrorRatePercent"),
		Entry("canary weight zero", `
  runtime: vllm
  model: {source: hf://org/a}
  rollout: {canary: {model: {source: hf://org/b}, weight: 0}}`, "spec.rollout.canary.weight"),
		Entry("canary weight 100", `
  runtime: vllm
  model: {source: hf://org/a}
  rollout: {canary: {model: {source: hf://org/b}, weight: 100}}`, "spec.rollout.canary.weight"),
		Entry("canary with the stable model source", `
  runtime: vllm
  model: {source: hf://org/a}
  rollout: {canary: {model: {source: hf://org/a}}}`, "rollout.canary.model must differ from model in source or revision"),
		Entry("hf token secret without a name", `
  runtime: vllm
  model: {source: hf://org/model}
  hfTokenSecretRef: {key: token}`, "spec.hfTokenSecretRef.name: Required value"),
		Entry("hf token secret with an invalid name", `
  runtime: vllm
  model: {source: hf://org/model}
  hfTokenSecretRef: {name: Bad_Name}`, "name must be a valid Secret name"),
		Entry("hf token secret with an invalid key", `
  runtime: vllm
  model: {source: hf://org/model}
  hfTokenSecretRef: {name: hf, key: "a/b"}`, "spec.hfTokenSecretRef.key"),
		Entry("empty revision", `
  runtime: vllm
  model: {source: hf://org/model, revision: ""}`, "spec.model.revision"),
		Entry("cache size of zero", `
  runtime: vllm
  model: {source: hf://org/model}
  cache: {size: 0}`, "cache.size must be at least 1Gi"),
		Entry("negative cache size", `
  runtime: vllm
  model: {source: hf://org/model}
  cache: {size: -5Gi}`, "cache.size must be at least 1Gi"),
		Entry("cache size below 1Gi", `
  runtime: vllm
  model: {source: hf://org/model}
  cache: {size: 1m}`, "cache.size must be at least 1Gi"),
		Entry("cache size of 1000Mi", `
  runtime: vllm
  model: {source: hf://org/model}
  cache: {size: 1000Mi}`, "cache.size must be at least 1Gi"),
		Entry("unknown cache access mode", `
  runtime: vllm
  model: {source: hf://org/model}
  cache: {accessMode: ReadOnlyMany}`, `spec.cache.accessMode: Unsupported value: "ReadOnlyMany"`),
		Entry("revision that climbs out", `
  runtime: vllm
  model: {source: hf://org/model, revision: ../x}`, "revision must not contain '..' path segments"),
		Entry("revision with a .. segment in the middle", `
  runtime: vllm
  model: {source: hf://org/model, revision: a/../b}`, "revision must not contain '..' path segments"),
		Entry("revision that is only ..", `
  runtime: vllm
  model: {source: hf://org/model, revision: ".."}`, "revision must not contain '..' path segments"),
		Entry("revision ending in ..", `
  runtime: vllm
  model: {source: hf://org/model, revision: a/..}`, "revision must not contain '..' path segments"),
		Entry("canary revision with a .. segment", `
  runtime: vllm
  model: {source: hf://org/a}
  rollout: {canary: {model: {source: hf://org/a, revision: ../main}}}`, "spec.rollout.canary.model.revision"),
		Entry("revision with a leading slash", `
  runtime: vllm
  model: {source: hf://org/model, revision: /main}`, "spec.model.revision: Invalid value"),
		Entry("revision with a trailing slash", `
  runtime: vllm
  model: {source: hf://org/model, revision: main/}`, "spec.model.revision: Invalid value"),
		Entry("revision with an empty segment", `
  runtime: vllm
  model: {source: hf://org/model, revision: a//b}`, "spec.model.revision: Invalid value"),
		Entry("revision with a space", `
  runtime: vllm
  model: {source: hf://org/model, revision: "my branch"}`, "spec.model.revision: Invalid value"),
		Entry("source with empty org", `
  runtime: vllm
  model: {source: "hf:///x"}`, "spec.model.source: Invalid value"),
		Entry("source with empty name", `
  runtime: vllm
  model: {source: "hf://org/"}`, "spec.model.source: Invalid value"),
		Entry("malformed duration", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {coldStartTimeout: abc}`, "coldStartTimeout must be a positive duration"),
		Entry("negative duration", `
  runtime: vllm
  model: {source: hf://org/model}
  rollout: {analysis: {promoteAfter: -5m}}`, "promoteAfter must be a positive duration"),
		Entry("zero duration", `
  runtime: vllm
  model: {source: hf://org/model}
  scaling: {scaleToZeroAfter: 0s}`, "scaleToZeroAfter must be a positive duration"),
		Entry("too many engine args", `
  runtime: vllm
  model: {source: hf://org/model}
  engine: {args: [`+strings.Repeat("x, ", 64)+`x]}`, "spec.engine.args"),
		Entry("custom runtime without engine", `
  runtime: custom
  model: {source: hf://org/model}`, "engine.image is required when runtime is custom"),
		Entry("custom runtime with empty image", `
  runtime: custom
  model: {source: hf://org/model}
  engine: {image: ""}`, "engine.image is required when runtime is custom"),
		Entry("port zero", `
  runtime: vllm
  model: {source: hf://org/model}
  engine: {port: 0}`, "spec.engine.port"),
		Entry("port above 65535", `
  runtime: vllm
  model: {source: hf://org/model}
  engine: {port: 65536}`, "spec.engine.port"),
		Entry("health path without leading slash", `
  runtime: vllm
  model: {source: hf://org/model}
  engine: {healthPath: healthz}`, "spec.engine.healthPath"),
		Entry("invalid queue depth metric name", `
  runtime: custom
  model: {source: hf://org/model}
  engine: {image: img, queueDepthMetric: "queue-depth"}`, "spec.engine.queueDepthMetric"),
		Entry("port flag in engine args", `
  runtime: vllm
  model: {source: hf://org/model}
  engine: {args: ["--port", "9000"]}`, "args must not set --port"),
		Entry("port flag with value in engine args", `
  runtime: vllm
  model: {source: hf://org/model}
  engine: {args: ["--port=9000"]}`, "args must not set --port"),
	)
})
