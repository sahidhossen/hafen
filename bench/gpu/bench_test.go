// Package gpu holds the tests of the GPU benchmark kit: its manifests, its
// billing guards and its results summary. The kit itself is bash.
package gpu

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/runtime"
)

// rendered holds the objects of one setup's manifests.
type rendered struct {
	md         *servingv1alpha1.ModelDeployment
	deployment *appsv1.Deployment
	service    *corev1.Service
	hpa        *autoscalingv2.HorizontalPodAutoscaler
	pvc        *corev1.PersistentVolumeClaim
}

// runScript runs a kit script with env added to the test's environment and
// returns its stdout, stderr and error.
func runScript(t *testing.T, env []string, script string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// render runs bench.sh render and decodes every document strictly, so a
// misspelled or misplaced field fails the test instead of being dropped.
func render(t *testing.T, setup string, env ...string) rendered {
	t.Helper()
	out, stderr, err := runScript(t, env, "bench.sh", "render", setup)
	if err != nil {
		t.Fatalf("bench.sh render %s: %v\n%s", setup, err, stderr)
	}
	var r rendered
	reader := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(out)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read %s manifests: %v", setup, err)
		}
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			t.Fatalf("read kind: %v", err)
		}
		if meta.Kind == "" {
			continue
		}
		var obj any
		switch meta.Kind {
		case "ModelDeployment":
			r.md = &servingv1alpha1.ModelDeployment{}
			obj = r.md
		case "Deployment":
			r.deployment = &appsv1.Deployment{}
			obj = r.deployment
		case "Service":
			r.service = &corev1.Service{}
			obj = r.service
		case "HorizontalPodAutoscaler":
			r.hpa = &autoscalingv2.HorizontalPodAutoscaler{}
			obj = r.hpa
		case "PersistentVolumeClaim":
			r.pvc = &corev1.PersistentVolumeClaim{}
			obj = r.pvc
		default:
			t.Fatalf("%s manifests: unexpected kind %s", setup, meta.Kind)
		}
		if err := yaml.UnmarshalStrict(doc, obj); err != nil {
			t.Fatalf("%s manifests: decode %s: %v", setup, meta.Kind, err)
		}
	}
	return r
}

func TestManifests(t *testing.T) {
	tests := []struct {
		name        string
		env         []string
		model       string
		revision    string
		maxReplicas int32
	}{
		{
			name:        "defaults",
			model:       "mistralai/Mistral-7B-Instruct-v0.3",
			revision:    "main",
			maxReplicas: 1,
		},
		{
			name:        "overrides",
			env:         []string{"MODEL=Qwen/Qwen3.5-9B", "REVISION=0123abcd", "MAX_REPLICAS=4"},
			model:       "Qwen/Qwen3.5-9B",
			revision:    "0123abcd",
			maxReplicas: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := append([]string{"MODEL=", "REVISION=", "MAX_REPLICAS="}, tt.env...)
			h := render(t, "hafen", env...)
			b := render(t, "baseline", env...)

			checkHafen(t, h, tt.model, tt.revision, tt.maxReplicas)
			checkBaseline(t, b, h.md, tt.model, tt.revision, tt.maxReplicas)
		})
	}
}

func checkHafen(t *testing.T, h rendered, model, revision string, maxReplicas int32) {
	t.Helper()
	md := h.md
	if md == nil || h.deployment != nil || h.hpa != nil {
		t.Fatalf("hafen setup must be a single ModelDeployment, got %+v", h)
	}
	if md.Spec.Runtime != servingv1alpha1.RuntimeVLLM {
		t.Errorf("runtime = %q, want vllm", md.Spec.Runtime)
	}
	if got, want := md.Spec.Model.Source, "hf://"+model; got != want {
		t.Errorf("model source = %q, want %q", got, want)
	}
	if md.Spec.Model.Revision != revision {
		t.Errorf("model revision = %q, want %q", md.Spec.Model.Revision, revision)
	}
	if md.Spec.Resources == nil || md.Spec.Resources.GPU != 1 || md.Spec.Resources.Memory == nil {
		t.Fatalf("resources = %+v, want 1 GPU and a memory size", md.Spec.Resources)
	}
	s := md.Spec.Scaling
	if s == nil || s.MinReplicas == nil || *s.MinReplicas != 0 || s.MaxReplicas == nil || *s.MaxReplicas != maxReplicas {
		t.Errorf("scaling = %+v, want minReplicas 0 and maxReplicas %d", s, maxReplicas)
	}
	if md.Spec.HFTokenSecretRef == nil || md.Spec.HFTokenSecretRef.Name != "hf-token" {
		t.Errorf("hfTokenSecretRef = %+v, want the hf-token Secret", md.Spec.HFTokenSecretRef)
	}

}

func checkBaseline(t *testing.T, b rendered, md *servingv1alpha1.ModelDeployment, model, revision string, maxReplicas int32) {
	t.Helper()
	if b.deployment == nil || b.service == nil || b.hpa == nil || b.pvc == nil || b.md != nil {
		t.Fatalf("baseline setup must be a PVC, Deployment, Service and HPA, got %+v", b)
	}
	pod := b.deployment.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("baseline has %d containers, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	// Both setups must serve the same engine, model and flags, or the
	// comparison measures something other than the autoscaler.
	if c.Image != runtime.VLLMGPUImage {
		t.Errorf("baseline image = %q, want Hafen's vLLM GPU image %q", c.Image, runtime.VLLMGPUImage)
	}
	if len(c.Args) == 0 || c.Args[0] != model {
		t.Errorf("baseline args = %v, want model %q first", c.Args, model)
	}
	if !hasFlag(c.Args, "--revision", revision) {
		t.Errorf("baseline args = %v, want --revision %s", c.Args, revision)
	}
	if !hasFlag(c.Args, "--served-model-name", md.Name) {
		t.Errorf("baseline args = %v, want --served-model-name %s so one --model works for both", c.Args, md.Name)
	}
	for i := 0; i+1 < len(md.Spec.Engine.Args); i += 2 {
		if !hasFlag(c.Args, md.Spec.Engine.Args[i], md.Spec.Engine.Args[i+1]) {
			t.Errorf("baseline args = %v, want the Hafen engine flag %s %s", c.Args, md.Spec.Engine.Args[i], md.Spec.Engine.Args[i+1])
		}
	}
	gpus := c.Resources.Limits["nvidia.com/gpu"]
	if gpus.Value() != int64(md.Spec.Resources.GPU) {
		t.Errorf("baseline GPU limit = %s, want %d like Hafen", gpus.String(), md.Spec.Resources.GPU)
	}
	mem := c.Resources.Limits[corev1.ResourceMemory]
	if mem.Cmp(*md.Spec.Resources.Memory) != 0 {
		t.Errorf("baseline memory limit = %s, want %s like Hafen", mem.String(), md.Spec.Resources.Memory.String())
	}
	if cpu := c.Resources.Requests[corev1.ResourceCPU]; cpu.Cmp(resource.MustParse("1")) < 0 {
		t.Errorf("baseline CPU request = %s, the CPU HPA needs one", cpu.String())
	}
	if !hasSecretEnv(c.Env, "HF_TOKEN", "hf-token") {
		t.Errorf("baseline env = %+v, want HF_TOKEN from the hf-token Secret", c.Env)
	}

	for k, v := range b.service.Spec.Selector {
		if b.deployment.Spec.Template.Labels[k] != v {
			t.Errorf("service selector %s=%s does not match the pod labels %v", k, v, b.deployment.Spec.Template.Labels)
		}
	}
	hpa := b.hpa.Spec
	if hpa.ScaleTargetRef.Kind != "Deployment" || hpa.ScaleTargetRef.Name != b.deployment.Name {
		t.Errorf("HPA target = %+v, want Deployment %s", hpa.ScaleTargetRef, b.deployment.Name)
	}
	if hpa.MaxReplicas != maxReplicas {
		t.Errorf("HPA maxReplicas = %d, want %d like Hafen", hpa.MaxReplicas, maxReplicas)
	}
	if len(hpa.Metrics) != 1 || hpa.Metrics[0].Resource == nil ||
		hpa.Metrics[0].Resource.Name != corev1.ResourceCPU ||
		hpa.Metrics[0].Resource.Target.Type != autoscalingv2.UtilizationMetricType {
		t.Errorf("HPA metrics = %+v, want CPU utilisation only", hpa.Metrics)
	}
}

func hasFlag(args []string, flag, value string) bool {
	i := slices.Index(args, flag)
	return i >= 0 && i+1 < len(args) && args[i+1] == value
}

func hasSecretEnv(env []corev1.EnvVar, name, secret string) bool {
	for _, e := range env {
		if e.Name == name && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
			e.ValueFrom.SecretKeyRef.Name == secret {
			return true
		}
	}
	return false
}

// fakeTools puts scw and ssh stubs first on PATH. They log every call to
// calls.log and answer like the real CLI for the calls the kit makes.
func fakeTools(t *testing.T) (env []string, callLog string) {
	t.Helper()
	dir := t.TempDir()
	callLog = filepath.Join(dir, "calls.log")
	scw := `#!/usr/bin/env bash
echo "scw $*" >>"` + callLog + `"
case "$1 $2 $3" in
"instance server create") echo '{"id":"srv-1","commercial_type":"L4-1-24G","public_ip":{"address":"192.0.2.10"}}' ;;
"instance server list") echo '[{"id":"srv-9","name":"hafen-bench-other","state":"running"},'\
'{"id":"srv-8","name":"hafen-bench","state":"running"}]' ;;
esac
`
	ssh := `#!/usr/bin/env bash
echo "ssh $*" >>"` + callLog + `"
exit 1
`
	for name, body := range map[string]string{"scw": scw, "ssh": ssh} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return []string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"BENCH_STATE_DIR=" + filepath.Join(dir, "state"),
		"BENCH_NAME=hafen-bench",
		"HF_TOKEN=hf_test",
	}, callLog
}

func readCalls(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBillingGuard(t *testing.T) {
	tests := []struct {
		name   string
		script string
		args   []string
	}{
		{name: "create without flag", script: "instance.sh", args: []string{"create"}},
		{name: "create with a wrong flag", script: "instance.sh", args: []string{"create", "--yes"}},
		{name: "run without flag", script: "run.sh"},
		{name: "run with a wrong flag", script: "run.sh", args: []string{"--yes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, calls := fakeTools(t)
			_, stderr, err := runScript(t, env, tt.script, tt.args...)
			if err == nil {
				t.Fatal("script succeeded, want it to refuse")
			}
			if !strings.Contains(stderr, "refusing") || !strings.Contains(stderr, "--i-accept-billing") {
				t.Errorf("stderr = %q, want a refusal naming --i-accept-billing", stderr)
			}
			if got := readCalls(t, calls); got != "" {
				t.Errorf("cloud or ssh calls made without the flag:\n%s", got)
			}
		})
	}
}

func TestInstanceLifecycle(t *testing.T) {
	env, calls := fakeTools(t)
	if _, stderr, err := runScript(t, env, "instance.sh", "create", "--i-accept-billing"); err != nil {
		t.Fatalf("create: %v\n%s", err, stderr)
	}
	ip, stderr, err := runScript(t, env, "instance.sh", "ip")
	if err != nil {
		t.Fatalf("ip: %v\n%s", err, stderr)
	}
	if strings.TrimSpace(ip) != "192.0.2.10" {
		t.Errorf("ip = %q, want 192.0.2.10", ip)
	}
	if _, _, err := runScript(t, env, "instance.sh", "create", "--i-accept-billing"); err == nil {
		t.Error("second create succeeded, want it to refuse while an instance is recorded")
	}

	// The fake list only returns an instance with a longer name and one with
	// the same name but without the tag create sets. Status must not count
	// them and destroy must not delete them.
	if _, stderr, err := runScript(t, env, "instance.sh", "destroy"); err != nil {
		t.Fatalf("destroy: %v\n%s", err, stderr)
	}
	// Without a state file destroy looks the instance up by name.
	if _, stderr, err := runScript(t, env, "instance.sh", "destroy"); err != nil {
		t.Fatalf("destroy without state: %v\n%s", err, stderr)
	}
	got := readCalls(t, calls)
	wantDelete := "scw instance server delete srv-1 zone=fr-par-2 with-volumes=all with-ip=true force-shutdown=true"
	if !strings.Contains(got, wantDelete) {
		t.Errorf("calls:\n%s\nwant %q", got, wantDelete)
	}
	if strings.Contains(got, "delete srv-9") {
		t.Errorf("destroy deleted an instance with another name:\n%s", got)
	}
	if strings.Contains(got, "delete srv-8") {
		t.Errorf("destroy deleted an untagged instance it did not create:\n%s", got)
	}
	if strings.Count(got, "server create") != 1 {
		t.Errorf("calls:\n%s\nwant exactly one create", got)
	}
	if _, _, err := runScript(t, env, "instance.sh", "ip"); err == nil {
		t.Error("ip succeeded after destroy, want the state file gone")
	}
}

func TestSummarize(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/results")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runScript(t, []string{"PRICE_PER_GPU_HOUR=0.75"}, "summarize.sh", dir); err != nil {
		t.Fatalf("summarize: %v\n%s", err, stderr)
	}
	got, err := os.ReadFile(filepath.Join(dir, "summary.csv"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/summary.golden.csv")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("summary.csv:\n%s\nwant:\n%s", got, want)
	}
}

func TestSummarizeNoResults(t *testing.T) {
	if _, _, err := runScript(t, nil, "summarize.sh", t.TempDir()); err == nil {
		t.Error("summarize succeeded on an empty directory, want an error")
	}
}
