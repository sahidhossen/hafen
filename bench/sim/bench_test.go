// Package sim holds the tests of the simulated benchmark: its manifests and
// the mock settings both setups share. The benchmark itself is bash.
package sim

import (
	"bufio"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

// objects holds the decoded objects of one setup's manifest.
type objects struct {
	md         *servingv1alpha1.ModelDeployment
	deployment *appsv1.Deployment
	service    *corev1.Service
	hpa        *autoscalingv2.HorizontalPodAutoscaler
}

// decode reads a manifest and decodes every document strictly, so a
// misspelled or misplaced field fails the test instead of being dropped.
func decode(t *testing.T, path string) objects {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var o objects
	reader := utilyaml.NewYAMLReader(bufio.NewReader(f))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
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
			o.md = &servingv1alpha1.ModelDeployment{}
			obj = o.md
		case "Deployment":
			o.deployment = &appsv1.Deployment{}
			obj = o.deployment
		case "Service":
			o.service = &corev1.Service{}
			obj = o.service
		case "HorizontalPodAutoscaler":
			o.hpa = &autoscalingv2.HorizontalPodAutoscaler{}
			obj = o.hpa
		default:
			t.Fatalf("%s: unexpected kind %s", path, meta.Kind)
		}
		if err := yaml.UnmarshalStrict(doc, obj); err != nil {
			t.Fatalf("%s: decode %s: %v", path, meta.Kind, err)
		}
	}
	return o
}

// mockEnv reads mock.env, the settings run.sh bakes into the image.
func mockEnv(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("mock.env")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" || v == "" || strings.ContainsAny(v, " \"'") {
			t.Fatalf("mock.env line %q: want KEY=value with no spaces or quotes, since run.sh turns it into ENV", line)
		}
		env[k] = v
	}
	return env
}

func TestMockSettings(t *testing.T) {
	env := mockEnv(t)
	cfg, err := server.ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("mock.env is not a valid mock configuration: %v", err)
	}
	// These make the mock behave like a GPU server; without any of them
	// the benchmark would not compare what it claims to.
	for _, k := range []string{
		server.EnvMaxConcurrency, server.EnvTTFT, server.EnvTokensPerSecond, server.EnvStartupDelay,
	} {
		if env[k] == "" {
			t.Errorf("mock.env does not set %s", k)
		}
	}
	if cfg.MaxConcurrency < 1 {
		t.Errorf("MOCK_MAX_CONCURRENCY = %d, want a slot limit so requests queue", cfg.MaxConcurrency)
	}
	md := decode(t, "manifests/hafen.yaml").md
	if md == nil {
		t.Fatal("manifests/hafen.yaml has no ModelDeployment")
	}
	// The baseline sets no environment, so the model name the load tester
	// asks for has to come from the image, and match the Hafen name.
	if cfg.ModelName != md.Name {
		t.Errorf("mock model name = %q, want the ModelDeployment name %q so one --model works for both", cfg.ModelName, md.Name)
	}
}

func TestManifests(t *testing.T) {
	h := decode(t, "manifests/hafen.yaml")
	b := decode(t, "manifests/baseline.yaml")
	checkHafen(t, h)
	checkBaseline(t, b, h.md)
}

func checkHafen(t *testing.T, h objects) {
	t.Helper()
	md := h.md
	if md == nil || h.deployment != nil || h.hpa != nil || h.service != nil {
		t.Fatalf("hafen setup must be a single ModelDeployment, got %+v", h)
	}
	if md.Spec.Runtime != servingv1alpha1.RuntimeCustom {
		t.Errorf("runtime = %q, want custom", md.Spec.Runtime)
	}
	if md.Spec.Engine == nil || !strings.HasPrefix(md.Spec.Engine.Image, "hafen-mock-sim:") {
		t.Fatalf("engine = %+v, want the hafen-mock-sim image run.sh builds", md.Spec.Engine)
	}
	if md.Spec.Resources == nil || md.Spec.Resources.GPU != 0 || md.Spec.Resources.Memory == nil {
		t.Fatalf("resources = %+v, want no GPU and a memory size", md.Spec.Resources)
	}
	s := md.Spec.Scaling
	if s == nil || s.MinReplicas == nil || *s.MinReplicas != 0 || s.MaxReplicas == nil {
		t.Fatalf("scaling = %+v, want minReplicas 0 and a maxReplicas", s)
	}
}

// checkBaseline checks the baseline runs the same server as the Hafen
// ModelDeployment md, with the same limits.
func checkBaseline(t *testing.T, b objects, md *servingv1alpha1.ModelDeployment) {
	t.Helper()
	if b.deployment == nil || b.service == nil || b.hpa == nil || b.md != nil {
		t.Fatalf("baseline setup must be a Deployment, Service and HPA, got %+v", b)
	}
	pod := b.deployment.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("baseline has %d containers, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	// Same image and no environment of its own: both setups run the same
	// simulated server, or the comparison measures something other than the
	// autoscaler.
	if c.Image != md.Spec.Engine.Image {
		t.Errorf("baseline image = %q, want %q like Hafen", c.Image, md.Spec.Engine.Image)
	}
	if len(c.Env) != 0 || len(c.EnvFrom) != 0 || len(c.Args) != 0 || len(c.Command) != 0 {
		t.Errorf("baseline container sets env %v, envFrom %v, args %v, command %v; the mock settings must come from the image only",
			c.Env, c.EnvFrom, c.Args, c.Command)
	}
	if c.ImagePullPolicy != corev1.PullNever {
		t.Errorf("baseline imagePullPolicy = %q, want Never for the image loaded into kind", c.ImagePullPolicy)
	}
	if c.Resources.Limits.Memory().Cmp(*md.Spec.Resources.Memory) != 0 ||
		c.Resources.Requests.Memory().Cmp(*md.Spec.Resources.Memory) != 0 {
		t.Errorf("baseline memory = %v / %v, want request and limit %s like Hafen",
			c.Resources.Requests.Memory(), c.Resources.Limits.Memory(), md.Spec.Resources.Memory)
	}
	if c.Resources.Requests.Cpu().IsZero() {
		t.Error("baseline has no CPU request; the CPU HPA needs one")
	}
	if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != md.Spec.Engine.HealthPath {
		t.Errorf("baseline readiness probe = %+v, want %s like Hafen", c.ReadinessProbe, md.Spec.Engine.HealthPath)
	}

	for k, v := range b.service.Spec.Selector {
		if b.deployment.Spec.Template.Labels[k] != v {
			t.Errorf("service selector %s=%s does not match the pod labels %v", k, v, b.deployment.Spec.Template.Labels)
		}
	}
	checkHPA(t, b, *md.Spec.Scaling.MaxReplicas)
}

func checkHPA(t *testing.T, b objects, maxReplicas int32) {
	t.Helper()
	hpa := b.hpa.Spec
	if hpa.ScaleTargetRef.Kind != "Deployment" || hpa.ScaleTargetRef.Name != b.deployment.Name {
		t.Errorf("HPA target = %+v, want Deployment %s", hpa.ScaleTargetRef, b.deployment.Name)
	}
	if hpa.MaxReplicas != maxReplicas {
		t.Errorf("HPA maxReplicas = %d, want %d like Hafen", hpa.MaxReplicas, maxReplicas)
	}
	if hpa.MinReplicas == nil || *hpa.MinReplicas != 1 {
		t.Errorf("HPA minReplicas = %v, want 1", hpa.MinReplicas)
	}
	if len(hpa.Metrics) != 1 || hpa.Metrics[0].Resource == nil ||
		hpa.Metrics[0].Resource.Name != corev1.ResourceCPU ||
		hpa.Metrics[0].Resource.Target.Type != autoscalingv2.UtilizationMetricType {
		t.Errorf("HPA metrics = %+v, want CPU utilisation only", hpa.Metrics)
	}
}
