package router

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

// envtestBinaryDir finds the binaries `make setup-envtest` downloads, so the
// test also runs outside make when KUBEBUILDER_ASSETS is unset.
func envtestBinaryDir() string {
	entries, err := os.ReadDir(filepath.Join("..", "..", "bin", "k8s"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join("..", "..", "bin", "k8s", e.Name())
		}
	}
	return ""
}

func TestCacheDirectoryEnvtest(t *testing.T) {
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: envtestBinaryDir(),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := servingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k8s, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	for _, ns := range []string{"team-a", "team-b"} {
		mustCreate(t, k8s, &corev1.Namespace{Name: ns})
	}
	for _, ref := range []types.NamespacedName{{Namespace: "team-a", Name: "llama"}, {Namespace: "team-b", Name: "llama"},
		{Namespace: "team-a", Name: "qwen"}} {
		mustCreate(t, k8s, &servingv1alpha1.ModelDeployment{
			Namespace: ref.Namespace, Name: ref.Name,
			Spec: servingv1alpha1.ModelDeploymentSpec{
				Runtime: servingv1alpha1.RuntimeVLLM,
				Model:   servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B"},
			},
		})
	}
	hafenLabels := map[string]string{discoveryv1.LabelServiceName: "qwen-stable", LabelModelDeployment: "qwen"}
	mustCreate(t, k8s, endpointSlice("qwen-stable-abc", hafenLabels, "10.0.0.1", "10.0.0.2"))
	// Not labelled by the operator, so the cache must not see it.
	mustCreate(t, k8s, endpointSlice("qwen-stable-xyz", map[string]string{discoveryv1.LabelServiceName: "qwen-stable"}, "10.0.0.9"))

	opts, err := CacheOptions()
	if err != nil {
		t.Fatal(err)
	}
	opts.Scheme = scheme
	c, err := cache.New(cfg, opts)
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	if err := SetupCache(ctx, c); err != nil {
		t.Fatalf("set up cache: %v", err)
	}
	go func() { _ = c.Start(ctx) }()
	if !c.WaitForCacheSync(ctx) {
		t.Fatal("cache did not sync")
	}
	d := &CacheDirectory{Reader: c}

	eventually(t, func() error {
		m, err := d.Resolve(ctx, "qwen")
		if err != nil {
			return err
		}
		if m.Namespace != "team-a" {
			return errors.New("qwen resolved to the wrong namespace")
		}
		return nil
	})
	if _, err := d.Resolve(ctx, "llama"); !isAmbiguous(err) {
		t.Fatalf("got %v, want an ambiguity error", err)
	}
	if m, err := d.Resolve(ctx, "team-b/llama"); err != nil || m.Namespace != "team-b" {
		t.Fatalf("got %v, %v for team-b/llama", m, err)
	}
	if _, err := d.Resolve(ctx, "mistral"); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("got %v, want ErrModelNotFound", err)
	}

	addrs, err := d.Endpoints(ctx, types.NamespacedName{Namespace: "team-a", Name: "qwen"}, VersionStable)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"10.0.0.1:8000", "10.0.0.2:8000"}; !slices.Equal(addrs, want) {
		t.Fatalf("got endpoints %v, want %v", addrs, want)
	}

	changed := make(chan string, 64)
	if err := WatchModels(ctx, c, ModelEvents{
		Changed:        func(m types.NamespacedName) { changed <- "changed " + m.String() },
		ModelDeleted:   func(m types.NamespacedName) { changed <- "deleted " + m.String() },
		VersionDeleted: func(m types.NamespacedName, v string) { changed <- "deleted " + m.String() + " " + v },
	}); err != nil {
		t.Fatalf("watch models: %v", err)
	}
	slice := endpointSlice("llama-stable-abc",
		map[string]string{discoveryv1.LabelServiceName: "llama-stable", LabelModelDeployment: "llama"}, "10.0.1.1")
	mustCreate(t, k8s, slice)
	expectEvent(t, changed, "changed team-a/llama")
	if err := k8s.Delete(ctx, slice); err != nil {
		t.Fatal(err)
	}
	expectEvent(t, changed, "deleted team-a/llama stable")

	infos, err := d.Models(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(infos))
	for _, m := range infos {
		ids = append(ids, m.ID)
	}
	if want := []string{"qwen", "team-a/llama", "team-b/llama"}; !slices.Equal(ids, want) {
		t.Fatalf("got models %v, want %v", ids, want)
	}

	if err := k8s.Delete(ctx, &servingv1alpha1.ModelDeployment{Namespace: "team-b", Name: "llama"}); err != nil {
		t.Fatal(err)
	}
	expectEvent(t, changed, "deleted team-b/llama")
}

func endpointSlice(name string, labels map[string]string, addrs ...string) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{
		Namespace: "team-a", Name: name, Labels: labels,
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: new(servicePortName), Port: new(int32(8000))}},
	}
	for _, a := range addrs {
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{
			Addresses:  []string{a},
			Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
		})
	}
	return s
}

func mustCreate(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

func isAmbiguous(err error) bool {
	_, ok := errors.AsType[*AmbiguousModelError](err)
	return ok
}

func eventually(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// expectEvent reads events until want arrives.
func expectEvent(t *testing.T, events <-chan string, want string) {
	t.Helper()
	for {
		select {
		case got := <-events:
			if got == want {
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no event %q", want)
		}
	}
}
