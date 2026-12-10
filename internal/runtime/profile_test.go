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

package runtime

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

var (
	qwen    = servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "main"}
	qwenEnv = []EnvVar{
		{Name: "MODEL_PATH", Value: "/models/hf/Qwen/Qwen3-0.6B/main"},
		{Name: "MODEL_ID", Value: "Qwen/Qwen3-0.6B"},
		{Name: "MODEL_REVISION", Value: "main"},
		{Name: "SERVED_MODEL_NAME", Value: "embed"},
	}
)

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		in      Input
		want    Profile
		wantErr bool
	}{
		{
			name: "vllm on GPU",
			in: Input{
				ServedModelName: "support-bot",
				Runtime:         servingv1alpha1.RuntimeVLLM,
				Model:           qwen,
				Engine:          &servingv1alpha1.EngineSpec{Args: []string{"--enable-auto-tool-choice"}},
				Resources:       &servingv1alpha1.ResourcesSpec{GPU: 1},
			},
			want: Profile{
				Image: VLLMGPUImage,
				Args: []string{"/models/hf/Qwen/Qwen3-0.6B/main", "--served-model-name", "support-bot",
					"--port", "8000", "--enable-auto-tool-choice"},
				Env:            []EnvVar{{Name: "HF_HOME", Value: "/models"}},
				Port:           8000,
				HealthPath:     "/health",
				MetricsPath:    "/metrics",
				Metrics:        MetricNames{QueueDepth: "vllm:num_requests_waiting", KVCacheUsage: "vllm:kv_cache_usage_perc"},
				ModelMountPath: "/models",
			},
		},
		{
			name: "vllm on CPU with no resources and empty revision",
			in: Input{
				ServedModelName: "tiny",
				Runtime:         servingv1alpha1.RuntimeVLLM,
				Model:           servingv1alpha1.ModelSource{Source: "hf://org/model"},
			},
			want: Profile{
				Image: VLLMCPUImage,
				Args: []string{"/models/hf/org/model/main", "--served-model-name", "tiny", "--port", "8000",
					"--max-model-len", "8192"},
				Env:            []EnvVar{{Name: "HF_HOME", Value: "/models"}},
				Port:           8000,
				HealthPath:     "/health",
				MetricsPath:    "/metrics",
				Metrics:        MetricNames{QueueDepth: "vllm:num_requests_waiting", KVCacheUsage: "vllm:kv_cache_usage_perc"},
				ModelMountPath: "/models",
				Capabilities:   []string{"SYS_NICE"},
			},
		},
		{
			name: "vllm with engine overrides",
			in: Input{
				ServedModelName: "bot",
				Runtime:         servingv1alpha1.RuntimeVLLM,
				Model:           servingv1alpha1.ModelSource{Source: "hf://org/model", Revision: "v2"},
				Engine: &servingv1alpha1.EngineSpec{
					Image: "registry.local/vllm:dev", Port: new(int32(9000)), HealthPath: "/ready", QueueDepthMetric: "my_queue",
				},
				Resources: &servingv1alpha1.ResourcesSpec{GPU: 0},
			},
			want: Profile{
				Image: "registry.local/vllm:dev",
				Args: []string{"/models/hf/org/model/v2", "--served-model-name", "bot", "--port", "9000",
					"--max-model-len", "8192"},
				Env:            []EnvVar{{Name: "HF_HOME", Value: "/models"}},
				Port:           9000,
				HealthPath:     "/ready",
				MetricsPath:    "/metrics",
				Metrics:        MetricNames{QueueDepth: "my_queue", KVCacheUsage: "vllm:kv_cache_usage_perc"},
				ModelMountPath: "/models",
				Capabilities:   []string{"SYS_NICE"},
			},
		},
		{
			name: "custom with contract defaults",
			in: Input{
				ServedModelName: "embed",
				Runtime:         servingv1alpha1.RuntimeCustom,
				Model:           qwen,
				Engine:          &servingv1alpha1.EngineSpec{Image: "ghcr.io/org/server:1.0"},
			},
			want: Profile{
				Image:          "ghcr.io/org/server:1.0",
				Env:            qwenEnv,
				Port:           8000,
				HealthPath:     "/healthz",
				MetricsPath:    "/metrics",
				ModelMountPath: "/models",
			},
		},
		{
			name: "custom with overrides",
			in: Input{
				ServedModelName: "embed",
				Runtime:         servingv1alpha1.RuntimeCustom,
				Model:           qwen,
				Engine: &servingv1alpha1.EngineSpec{
					Image: "ghcr.io/org/server:1.0", Args: []string{"--json"}, Port: new(int32(8080)),
					HealthPath: "/health", QueueDepthMetric: "te_queue_size",
				},
				Resources: &servingv1alpha1.ResourcesSpec{GPU: 1},
			},
			want: Profile{
				Image:          "ghcr.io/org/server:1.0",
				Args:           []string{"--json"},
				Env:            qwenEnv,
				Port:           8080,
				HealthPath:     "/health",
				MetricsPath:    "/metrics",
				Metrics:        MetricNames{QueueDepth: "te_queue_size"},
				ModelMountPath: "/models",
			},
		},
		{
			name:    "custom without image",
			in:      Input{Runtime: servingv1alpha1.RuntimeCustom, Model: qwen},
			wantErr: true,
		},
		{
			name:    "vllm with non hf source",
			in:      Input{Runtime: servingv1alpha1.RuntimeVLLM, Model: servingv1alpha1.ModelSource{Source: "s3://bucket/model"}},
			wantErr: true,
		},
		{
			name:    "vllm with empty org",
			in:      Input{Runtime: servingv1alpha1.RuntimeVLLM, Model: servingv1alpha1.ModelSource{Source: "hf:///model"}},
			wantErr: true,
		},
		{
			name: "vllm user args come after the defaults",
			in: Input{
				ServedModelName: "bot",
				Runtime:         servingv1alpha1.RuntimeVLLM,
				Model:           qwen,
				Engine:          &servingv1alpha1.EngineSpec{Args: []string{"--served-model-name", "alias"}},
				Resources:       &servingv1alpha1.ResourcesSpec{GPU: 1},
			},
			want: Profile{
				Image: VLLMGPUImage,
				Args: []string{"/models/hf/Qwen/Qwen3-0.6B/main", "--served-model-name", "bot",
					"--port", "8000", "--served-model-name", "alias"},
				Env:            []EnvVar{{Name: "HF_HOME", Value: "/models"}},
				Port:           8000,
				HealthPath:     "/health",
				MetricsPath:    "/metrics",
				Metrics:        MetricNames{QueueDepth: "vllm:num_requests_waiting", KVCacheUsage: "vllm:kv_cache_usage_perc"},
				ModelMountPath: "/models",
			},
		},
		{
			name: "vllm with --port in args",
			in: Input{Runtime: servingv1alpha1.RuntimeVLLM, Model: qwen,
				Engine: &servingv1alpha1.EngineSpec{Args: []string{"--port", "9000"}}},
			wantErr: true,
		},
		{
			name: "custom with --port= in args",
			in: Input{Runtime: servingv1alpha1.RuntimeCustom, Model: qwen,
				Engine: &servingv1alpha1.EngineSpec{Image: "img", Args: []string{"--port=9000"}}},
			wantErr: true,
		},
		{
			name: "custom with non hf source",
			in: Input{Runtime: servingv1alpha1.RuntimeCustom, Model: servingv1alpha1.ModelSource{Source: "s3://b/m"},
				Engine: &servingv1alpha1.EngineSpec{Image: "img"}},
			wantErr: true,
		},
		{
			name:    "unknown runtime",
			in:      Input{Runtime: "tgi", Model: qwen},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("New() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("New() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

func TestNewCustomWithoutImageIsErrMissingImage(t *testing.T) {
	_, err := New(Input{Runtime: servingv1alpha1.RuntimeCustom, Model: qwen})
	if !errors.Is(err, ErrMissingImage) {
		t.Fatalf("error = %v, want ErrMissingImage", err)
	}
}

func TestEngineArgsAreNotShared(t *testing.T) {
	engine := &servingv1alpha1.EngineSpec{Image: "img", Args: []string{"--a"}}
	p, err := New(Input{Runtime: servingv1alpha1.RuntimeCustom, Model: qwen, Engine: engine})
	if err != nil {
		t.Fatal(err)
	}
	p.Args[0] = "--changed"
	if engine.Args[0] != "--a" {
		t.Fatalf("profile args alias engine args")
	}
}

func TestStableAndCanary(t *testing.T) {
	md := &servingv1alpha1.ModelDeployment{
		Name: "support-bot",
		Spec: servingv1alpha1.ModelDeploymentSpec{
			Runtime:   servingv1alpha1.RuntimeVLLM,
			Model:     qwen,
			Resources: &servingv1alpha1.ResourcesSpec{GPU: 1},
		},
	}
	stable, err := ForStable(md)
	if err != nil {
		t.Fatal(err)
	}
	if stable.Args[0] != "/models/hf/Qwen/Qwen3-0.6B/main" || stable.Args[2] != "support-bot" {
		t.Errorf("stable args = %v", stable.Args)
	}

	if _, err := ForCanary(md); err == nil {
		t.Fatal("ForCanary without a canary: want error")
	}

	md.Spec.Rollout = &servingv1alpha1.RolloutSpec{Canary: &servingv1alpha1.CanarySpec{
		Model: servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3.5-0.8B", Revision: "main"},
	}}
	canary, err := ForCanary(md)
	if err != nil {
		t.Fatal(err)
	}
	if canary.Args[0] != "/models/hf/Qwen/Qwen3.5-0.8B/main" || canary.Args[2] != "support-bot" {
		t.Errorf("canary args = %v, want the canary model served under the deployment name", canary.Args)
	}
}

func TestCustomStableAndCanaryLoadDifferentModels(t *testing.T) {
	md := &servingv1alpha1.ModelDeployment{
		Name: "embed",
		Spec: servingv1alpha1.ModelDeploymentSpec{
			Runtime: servingv1alpha1.RuntimeCustom,
			Model:   servingv1alpha1.ModelSource{Source: "hf://org/model", Revision: "v1"},
			Engine:  &servingv1alpha1.EngineSpec{Image: "img"},
			Rollout: &servingv1alpha1.RolloutSpec{Canary: &servingv1alpha1.CanarySpec{
				Model: servingv1alpha1.ModelSource{Source: "hf://org/model", Revision: "v2"},
			}},
		},
	}
	stable, err := ForStable(md)
	if err != nil {
		t.Fatal(err)
	}
	canary, err := ForCanary(md)
	if err != nil {
		t.Fatal(err)
	}
	wantStable := []EnvVar{
		{Name: "MODEL_PATH", Value: "/models/hf/org/model/v1"},
		{Name: "MODEL_ID", Value: "org/model"},
		{Name: "MODEL_REVISION", Value: "v1"},
		{Name: "SERVED_MODEL_NAME", Value: "embed"},
	}
	wantCanary := []EnvVar{
		{Name: "MODEL_PATH", Value: "/models/hf/org/model/v2"},
		{Name: "MODEL_ID", Value: "org/model"},
		{Name: "MODEL_REVISION", Value: "v2"},
		{Name: "SERVED_MODEL_NAME", Value: "embed"},
	}
	if !reflect.DeepEqual(stable.Env, wantStable) {
		t.Errorf("stable env = %v, want %v", stable.Env, wantStable)
	}
	if !reflect.DeepEqual(canary.Env, wantCanary) {
		t.Errorf("canary env = %v, want %v", canary.Env, wantCanary)
	}
}

func TestModelPath(t *testing.T) {
	got, err := ModelPath(servingv1alpha1.ModelSource{Source: "hf://org/model"})
	if err != nil || got != "/models/hf/org/model/main" {
		t.Errorf("ModelPath() = %q, %v; want /models/hf/org/model/main", got, err)
	}
	if _, err := ModelPath(servingv1alpha1.ModelSource{Source: "org/model"}); err == nil {
		t.Error("ModelPath() without hf scheme: want error")
	}
}

func TestVLLMCPUArgs(t *testing.T) {
	sixGi := resource.MustParse("6Gi")
	tests := []struct {
		name      string
		resources *servingv1alpha1.ResourcesSpec
		userArgs  []string
		wantExtra []string
	}{
		{
			name:      "kv cache gets half of the memory above the baseline",
			resources: &servingv1alpha1.ResourcesSpec{Memory: &sixGi},
			wantExtra: []string{"--kv-cache-memory-bytes", "1610612736", "--max-model-len", "8192"},
		},
		{
			name:      "no memory leaves the kv cache to vllm",
			wantExtra: []string{"--max-model-len", "8192"},
		},
		{
			name:      "user flags win and are not duplicated",
			resources: &servingv1alpha1.ResourcesSpec{Memory: &sixGi},
			userArgs:  []string{"--max-model-len=4096", "--kv_cache_memory_bytes", "512"},
			wantExtra: []string{"--max-model-len=4096", "--kv_cache_memory_bytes", "512"},
		},
		{
			name:      "user kv cache size skips the memory floor",
			resources: &servingv1alpha1.ResourcesSpec{Memory: new(resource.MustParse("2Gi"))},
			userArgs:  []string{"--kv-cache-memory-bytes=268435456"},
			wantExtra: []string{"--max-model-len", "8192", "--kv-cache-memory-bytes=268435456"},
		},
		{
			name:      "gpu pods get no cpu args",
			resources: &servingv1alpha1.ResourcesSpec{GPU: 1, Memory: &sixGi},
		},
		{
			name:      "gpu pods skip the memory floor",
			resources: &servingv1alpha1.ResourcesSpec{GPU: 1, Memory: new(resource.MustParse("1Gi"))},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New(Input{
				ServedModelName: "bot",
				Runtime:         servingv1alpha1.RuntimeVLLM,
				Model:           qwen,
				Engine:          &servingv1alpha1.EngineSpec{Args: tt.userArgs},
				Resources:       tt.resources,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			want := append([]string{"/models/hf/Qwen/Qwen3-0.6B/main", "--served-model-name", "bot",
				"--port", "8000"}, tt.wantExtra...)
			if !slices.Equal(p.Args, want) {
				t.Errorf("args = %q, want %q", p.Args, want)
			}
		})
	}
}

func TestVLLMTensorParallel(t *testing.T) {
	base := []string{"/models/hf/Qwen/Qwen3-0.6B/main", "--served-model-name", "bot", "--port", "8000"}
	tests := []struct {
		name      string
		gpu       int32
		userArgs  []string
		wantExtra []string
	}{
		{name: "one GPU adds no flag", gpu: 1},
		{name: "four GPUs split the model over four", gpu: 4, wantExtra: []string{"--tensor-parallel-size", "4"}},
		{
			name: "user flag wins", gpu: 4, userArgs: []string{"--tensor-parallel-size", "2"},
			wantExtra: []string{"--tensor-parallel-size", "2"},
		},
		{
			name: "user flag with equals wins", gpu: 4, userArgs: []string{"--tensor_parallel_size=2"},
			wantExtra: []string{"--tensor_parallel_size=2"},
		},
		{name: "user short flag wins", gpu: 2, userArgs: []string{"-tp", "1"}, wantExtra: []string{"-tp", "1"}},
		{name: "user short flag with equals wins", gpu: 2, userArgs: []string{"-tp=2"}, wantExtra: []string{"-tp=2"}},
		{
			name: "flag comes before other user args", gpu: 2, userArgs: []string{"--enforce-eager"},
			wantExtra: []string{"--tensor-parallel-size", "2", "--enforce-eager"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New(Input{
				ServedModelName: "bot",
				Runtime:         servingv1alpha1.RuntimeVLLM,
				Model:           qwen,
				Engine:          &servingv1alpha1.EngineSpec{Args: tt.userArgs},
				Resources:       &servingv1alpha1.ResourcesSpec{GPU: tt.gpu},
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			want := append(slices.Clone(base), tt.wantExtra...)
			if !slices.Equal(p.Args, want) {
				t.Errorf("Args = %q, want %q", p.Args, want)
			}
		})
	}
}

func TestVLLMOnCPUHasNoTensorParallel(t *testing.T) {
	for _, res := range []*servingv1alpha1.ResourcesSpec{nil, {GPU: 0}} {
		p, err := New(Input{ServedModelName: "bot", Runtime: servingv1alpha1.RuntimeVLLM, Model: qwen, Resources: res})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if hasFlag(p.Args, "--tensor-parallel-size") {
			t.Errorf("resources %+v: Args = %q, want no --tensor-parallel-size", res, p.Args)
		}
	}
}

func TestCPUKVCacheBytes(t *testing.T) {
	const gi, mi = int64(1 << 30), int64(1 << 20)
	tests := []struct {
		name    string
		memory  int64
		want    int64
		wantErr bool
	}{
		{name: "smallest accepted memory gets the floor", memory: 6 * gi, want: 1536 * mi},
		{name: "one byte under the minimum is refused", memory: 6*gi - 1, wantErr: true},
		{name: "4Gi is refused", memory: 4 * gi, wantErr: true},
		{name: "memory below the baseline is refused", memory: 2 * gi, wantErr: true},
		{name: "zero memory is refused", memory: 0, wantErr: true},
		{name: "8Gi", memory: 8 * gi, want: 2560 * mi},
		{name: "16Gi", memory: 16 * gi, want: 6656 * mi},
		{name: "odd byte rounds down", memory: 7*gi + 1, want: 2 * gi},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CPUKVCacheBytes(tt.memory)
			if tt.wantErr {
				if !errors.Is(err, ErrInsufficientMemory) {
					t.Fatalf("CPUKVCacheBytes(%d) error = %v, want ErrInsufficientMemory", tt.memory, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("CPUKVCacheBytes(%d) = %d, %v; want %d", tt.memory, got, err, tt.want)
			}
		})
	}
}

func TestNewVLLMCPUWithTooLittleMemory(t *testing.T) {
	_, err := New(Input{
		ServedModelName: "bot",
		Runtime:         servingv1alpha1.RuntimeVLLM,
		Model:           qwen,
		Resources:       &servingv1alpha1.ResourcesSpec{Memory: new(resource.MustParse("4Gi"))},
	})
	if !errors.Is(err, ErrInsufficientMemory) {
		t.Fatalf("New() error = %v, want ErrInsufficientMemory", err)
	}
	want := "memory 4Gi leaves a 512Mi KV cache after the 3Gi runtime baseline; request at least 6Gi"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("New() error = %q, want it to contain %q", err, want)
	}
}
