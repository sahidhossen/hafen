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

// Package runtime maps a ModelDeployment's runtime, model and engine settings
// to the container settings of a model server pod. It has no Kubernetes client.
package runtime

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

const (
	// VLLMGPUImage is the pinned vLLM image for GPU pods.
	VLLMGPUImage = "vllm/vllm-openai:v0.34.0"
	// VLLMCPUImage is the pinned vLLM image for CPU pods. It is multi-arch,
	// including arm64.
	VLLMCPUImage = "vllm/vllm-openai-cpu:v0.34.0"

	// DefaultPort is the port model servers listen on unless engine.port is set.
	DefaultPort int32 = 8000
	// ModelMountPath is where the weight cache volume is mounted.
	ModelMountPath = "/models"

	// EnvModelPath is the directory a custom runtime loads the model from.
	EnvModelPath = "MODEL_PATH"
	// EnvModelID is the Hugging Face repository, <org>/<name>.
	EnvModelID = "MODEL_ID"
	// EnvModelRevision is the model revision.
	EnvModelRevision = "MODEL_REVISION"
	// EnvServedModelName is the model id a custom runtime must accept in the
	// request's model field and report from /v1/models. It is the
	// ModelDeployment name, which the router routes on.
	EnvServedModelName = "SERVED_MODEL_NAME"
	// MetricsPath is the Prometheus endpoint every runtime serves.
	MetricsPath = "/metrics"

	// VLLMHealthPath is the vLLM readiness endpoint.
	VLLMHealthPath = "/health"
	// CustomHealthPath is the contract default for custom runtimes.
	CustomHealthPath = "/healthz"

	// VLLMQueueDepthMetric reports waiting requests in a vLLM pod.
	VLLMQueueDepthMetric = "vllm:num_requests_waiting"
	// VLLMKVCacheMetric reports KV cache usage in a vLLM pod, from 0 to 1.
	VLLMKVCacheMetric = "vllm:kv_cache_usage_perc"

	// CapSysNice lets vLLM's CPU backend pin threads and set NUMA policy.
	CapSysNice = "SYS_NICE"

	// CPUMaxModelLen is the context length of vLLM CPU pods unless engine.args
	// set --max-model-len. vLLM refuses to start when one sequence of the
	// model's full context does not fit the KV cache, and most models
	// advertise a context far longer than a CPU pod's cache holds.
	CPUMaxModelLen = 8192
	// CPUBaselineBytes is reserved for the vLLM CPU runtime before the rest of
	// a pod's memory is split. On kind, vLLM 0.34 used about 2.2GiB besides
	// the weights and KV cache (three Python processes with torch); the rest
	// is headroom for /dev/shm and warmup.
	CPUBaselineBytes int64 = 3 << 30
	// MinCPUKVCacheBytes is the smallest KV cache Hafen gives a vLLM CPU pod,
	// which makes 6GiB the smallest memory request. Qwen3-0.6B, about the
	// smallest model worth serving, loads as 2.1GiB of weights and needs
	// 0.9GiB of KV cache for one CPUMaxModelLen sequence; on kind it was
	// OOM-killed in warmup at 4GiB and 5GiB and served at 6GiB.
	MinCPUKVCacheBytes int64 = 1536 << 20
	// MinCPUMemoryBytes is the smallest memory request a vLLM CPU pod accepts
	// unless engine.args set --kv-cache-memory-bytes.
	MinCPUMemoryBytes = CPUBaselineBytes + 2*MinCPUKVCacheBytes

	hfScheme = "hf://"
)

// EnvVar is a container environment variable.
type EnvVar struct {
	Name  string
	Value string
}

// MetricNames are the Prometheus metrics the operator scrapes from each pod.
// An empty name means the runtime does not expose that signal.
type MetricNames struct {
	QueueDepth   string
	KVCacheUsage string
}

// Profile is everything the controller needs to build the model server container.
type Profile struct {
	Image          string
	Args           []string
	Env            []EnvVar
	Port           int32
	HealthPath     string
	MetricsPath    string
	Metrics        MetricNames
	ModelMountPath string
	// Capabilities are Linux capabilities to add to the container.
	Capabilities []string
}

// Input selects one model version of a ModelDeployment.
type Input struct {
	// ServedModelName is the name clients put in the request's model field.
	// It is the ModelDeployment name, because the router routes on it.
	ServedModelName string
	Runtime         servingv1alpha1.Runtime
	Model           servingv1alpha1.ModelSource
	Engine          *servingv1alpha1.EngineSpec
	Resources       *servingv1alpha1.ResourcesSpec
}

// ErrPortArg is returned when engine.args sets the port, which only
// engine.port may do.
var ErrPortArg = errors.New("engine.args must not set --port; use engine.port")

// ErrMissingImage is returned for a custom runtime without engine.image.
var ErrMissingImage = errors.New("engine.image is required for the custom runtime")

// ErrInsufficientMemory is returned for a vLLM CPU pod whose memory request
// leaves less than MinCPUKVCacheBytes for the KV cache.
var ErrInsufficientMemory = errors.New("memory too small for vllm on cpu")

// New returns the container profile for in.
func New(in Input) (Profile, error) {
	engine := in.Engine
	if engine == nil {
		engine = &servingv1alpha1.EngineSpec{}
	}
	port := DefaultPort
	if engine.Port != nil {
		port = *engine.Port
	}

	if slices.ContainsFunc(engine.Args, isPortArg) {
		return Profile{}, ErrPortArg
	}

	switch in.Runtime {
	case servingv1alpha1.RuntimeVLLM:
		return vllm(in, engine, port)
	case servingv1alpha1.RuntimeCustom:
		return custom(in, engine, port)
	default:
		return Profile{}, fmt.Errorf("unknown runtime %q", in.Runtime)
	}
}

// ForStable returns the profile of the stable version of md.
func ForStable(md *servingv1alpha1.ModelDeployment) (Profile, error) {
	return New(inputFor(md, md.Spec.Model))
}

// ForCanary returns the profile of the canary version of md, or an error if
// md has no canary.
func ForCanary(md *servingv1alpha1.ModelDeployment) (Profile, error) {
	if md.Spec.Rollout == nil || md.Spec.Rollout.Canary == nil {
		return Profile{}, fmt.Errorf("modeldeployment %s has no canary", md.Name)
	}
	return New(inputFor(md, md.Spec.Rollout.Canary.Model))
}

func inputFor(md *servingv1alpha1.ModelDeployment, model servingv1alpha1.ModelSource) Input {
	return Input{
		ServedModelName: md.Name,
		Runtime:         md.Spec.Runtime,
		Model:           model,
		Engine:          md.Spec.Engine,
		Resources:       md.Spec.Resources,
	}
}

func vllm(in Input, engine *servingv1alpha1.EngineSpec, port int32) (Profile, error) {
	modelID, revision, err := modelVersion(in.Model)
	if err != nil {
		return Profile{}, err
	}

	cpu := in.Resources == nil || in.Resources.GPU == 0
	p := Profile{
		Image: VLLMGPUImage,
		// The image entrypoint is "vllm serve", so args start with the model.
		// It is served from the weight cache the download init container
		// fills, so a pod never downloads on its own.
		Args: []string{
			modelDir(modelID, revision),
			"--served-model-name", in.ServedModelName,
			"--port", strconv.Itoa(int(port)),
		},
		Env:            []EnvVar{{Name: "HF_HOME", Value: ModelMountPath}},
		Port:           port,
		HealthPath:     orDefault(engine.HealthPath, VLLMHealthPath),
		MetricsPath:    MetricsPath,
		Metrics:        MetricNames{QueueDepth: orDefault(engine.QueueDepthMetric, VLLMQueueDepthMetric), KVCacheUsage: VLLMKVCacheMetric},
		ModelMountPath: ModelMountPath,
	}
	if cpu {
		p.Image = VLLMCPUImage
		p.Capabilities = []string{CapSysNice}
		args, err := cpuArgs(in.Resources, engine.Args)
		if err != nil {
			return Profile{}, err
		}
		p.Args = append(p.Args, args...)
	}
	// vLLM uses one GPU unless told otherwise, so the other GPUs of a
	// multi-GPU pod would sit idle and a model too big for one GPU would not
	// load. A tensor parallel size the user sets wins.
	if !cpu && in.Resources.GPU > 1 && !hasFlag(engine.Args, "--tensor-parallel-size") && !hasFlag(engine.Args, "-tp") {
		p.Args = append(p.Args, "--tensor-parallel-size", strconv.Itoa(int(in.Resources.GPU)))
	}
	p.Args = append(p.Args, engine.Args...)
	if engine.Image != "" {
		p.Image = engine.Image
	}
	return p, nil
}

// cpuArgs sizes a vLLM CPU pod to its memory request. vLLM sizes the CPU KV
// cache without regard to the pod's memory limit, so without an explicit size
// a small pod is OOM-killed. Flags the user already sets are left out.
//
// The KV cache gets half of what is left after CPUBaselineBytes; the other
// half holds the weights, activations and /dev/shm. A request that leaves less
// than MinCPUKVCacheBytes returns ErrInsufficientMemory, because such a pod
// would be OOM-killed in warmup over and over instead of failing once.
func cpuArgs(res *servingv1alpha1.ResourcesSpec, userArgs []string) ([]string, error) {
	var args []string
	if res != nil && res.Memory != nil && !hasFlag(userArgs, "--kv-cache-memory-bytes") {
		kvBytes, err := CPUKVCacheBytes(res.Memory.Value())
		if err != nil {
			return nil, err
		}
		args = append(args, "--kv-cache-memory-bytes", strconv.FormatInt(kvBytes, 10))
	}
	if !hasFlag(userArgs, "--max-model-len") {
		args = append(args, "--max-model-len", strconv.Itoa(CPUMaxModelLen))
	}
	return args, nil
}

// CPUKVCacheBytes returns the KV cache size of a vLLM CPU pod with
// memoryBytes of memory: (memoryBytes - CPUBaselineBytes) / 2. It returns
// ErrInsufficientMemory when that is below MinCPUKVCacheBytes.
func CPUKVCacheBytes(memoryBytes int64) (int64, error) {
	kv := (memoryBytes - CPUBaselineBytes) / 2
	if kv < MinCPUKVCacheBytes {
		return 0, fmt.Errorf("%w: memory %s leaves a %s KV cache after the %s runtime baseline; "+
			"request at least %s or set --kv-cache-memory-bytes in engine.args",
			ErrInsufficientMemory, quantity(memoryBytes), quantity(max(kv, 0)), quantity(CPUBaselineBytes), quantity(MinCPUMemoryBytes))
	}
	return kv, nil
}

func quantity(b int64) string {
	return resource.NewQuantity(b, resource.BinarySI).String()
}

// hasFlag reports whether args set flag, in --flag, --flag=v or the
// underscore spelling vLLM also accepts.
func hasFlag(args []string, flag string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		name, _, _ := strings.Cut(arg, "=")
		return strings.ReplaceAll(name, "_", "-") == flag
	})
}

// ModelPath returns the directory every runtime loads model from:
// /models/hf/<org>/<name>/<revision>. The weight download init container
// fills it, and stable and canary versions never share a directory.
func ModelPath(model servingv1alpha1.ModelSource) (string, error) {
	id, revision, err := modelVersion(model)
	if err != nil {
		return "", err
	}
	return modelDir(id, revision), nil
}

func modelDir(id, revision string) string {
	return path.Join(ModelMountPath, "hf", id, revision)
}

func custom(in Input, engine *servingv1alpha1.EngineSpec, port int32) (Profile, error) {
	if engine.Image == "" {
		return Profile{}, ErrMissingImage
	}
	id, revision, err := modelVersion(in.Model)
	if err != nil {
		return Profile{}, err
	}
	return Profile{
		Image: engine.Image,
		Args:  slices.Clone(engine.Args),
		Env: []EnvVar{
			{Name: EnvModelPath, Value: modelDir(id, revision)},
			{Name: EnvModelID, Value: id},
			{Name: EnvModelRevision, Value: revision},
			{Name: EnvServedModelName, Value: in.ServedModelName},
		},
		Port:           port,
		HealthPath:     orDefault(engine.HealthPath, CustomHealthPath),
		MetricsPath:    MetricsPath,
		Metrics:        MetricNames{QueueDepth: engine.QueueDepthMetric},
		ModelMountPath: ModelMountPath,
	}, nil
}

func modelVersion(model servingv1alpha1.ModelSource) (id, revision string, err error) {
	id, err = huggingFaceID(model.Source)
	if err != nil {
		return "", "", err
	}
	return id, orDefault(model.Revision, "main"), nil
}

func isPortArg(arg string) bool {
	return arg == "--port" || strings.HasPrefix(arg, "--port=")
}

func huggingFaceID(source string) (string, error) {
	id, ok := strings.CutPrefix(source, hfScheme)
	if !ok || strings.Count(id, "/") != 1 || strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") {
		return "", fmt.Errorf("model source %q is not of the form hf://<org>/<name>", source)
	}
	return id, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
