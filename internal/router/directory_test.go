package router

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

func slice(name, addrType string, port *int32, eps ...discoveryv1.Endpoint) discoveryv1.EndpointSlice {
	s := discoveryv1.EndpointSlice{
		Name:        name,
		AddressType: discoveryv1.AddressType(addrType),
		Endpoints:   eps,
	}
	if port != nil {
		s.Ports = []discoveryv1.EndpointPort{{Name: new(servicePortName), Port: port}}
	}
	return s
}

func endpoint(ready *bool, addrs ...string) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{Addresses: addrs, Conditions: discoveryv1.EndpointConditions{Ready: ready}}
}

func TestReadyAddresses(t *testing.T) {
	port := new(int32(8000))
	tests := []struct {
		name   string
		slices []discoveryv1.EndpointSlice
		want   []string
	}{
		{name: "no slices"},
		{
			name: "ready, unknown and not ready",
			slices: []discoveryv1.EndpointSlice{slice("s1", "IPv4", port,
				endpoint(new(true), "10.0.0.2"), endpoint(nil, "10.0.0.1"), endpoint(new(false), "10.0.0.3"))},
			want: []string{"10.0.0.1:8000", "10.0.0.2:8000"},
		},
		{
			name: "dedup across slices and ipv6",
			slices: []discoveryv1.EndpointSlice{
				slice("s1", "IPv4", port, endpoint(new(true), "10.0.0.1")),
				slice("s2", "IPv4", port, endpoint(new(true), "10.0.0.1")),
				slice("s3", "IPv6", port, endpoint(new(true), "fd00::1")),
			},
			want: []string{"10.0.0.1:8000", "[fd00::1]:8000"},
		},
		{
			name:   "slice without the http port",
			slices: []discoveryv1.EndpointSlice{slice("s1", "IPv4", nil, endpoint(new(true), "10.0.0.1"))},
		},
		{
			name:   "fqdn slice",
			slices: []discoveryv1.EndpointSlice{slice("s1", "FQDN", port, endpoint(new(true), "pod.example"))},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := readyAddresses(tt.slices); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestModelInfos(t *testing.T) {
	created := time.Unix(1700000000, 0)
	models := []Model{
		{Namespace: "b", Name: "llama", Created: created},
		{Namespace: "a", Name: "qwen", Created: created},
		{Namespace: "a", Name: "llama", Created: created},
	}
	ids := make([]string, 0, len(models))
	for _, m := range modelInfos(models) {
		ids = append(ids, m.ID)
	}
	if want := []string{"a/llama", "b/llama", "qwen"}; !slices.Equal(ids, want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
}

func modelDeployment(ns, name string) *servingv1alpha1.ModelDeployment {
	return &servingv1alpha1.ModelDeployment{Namespace: ns, Name: name}
}

func TestCacheDirectoryResolve(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := servingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&servingv1alpha1.ModelDeployment{}, NameIndex, indexModelName).
		WithObjects(modelDeployment("a", "llama"), modelDeployment("b", "llama"), modelDeployment("a", "qwen")).
		Build()
	d := &CacheDirectory{Reader: c}

	tests := []struct {
		model     string
		want      types.NamespacedName
		notFound  bool
		ambiguous []string
	}{
		{model: "qwen", want: types.NamespacedName{Namespace: "a", Name: "qwen"}},
		{model: "a/qwen", want: types.NamespacedName{Namespace: "a", Name: "qwen"}},
		{model: "b/llama", want: types.NamespacedName{Namespace: "b", Name: "llama"}},
		{model: "llama", ambiguous: []string{"a/llama", "b/llama"}},
		{model: "mistral", notFound: true},
		{model: "b/qwen", notFound: true},
		{model: "/qwen", notFound: true},
		{model: "a/", notFound: true},
		{model: "a/b/qwen", notFound: true},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			m, err := d.Resolve(context.Background(), tt.model)
			switch {
			case tt.notFound:
				if !errors.Is(err, ErrModelNotFound) {
					t.Fatalf("got %v, want ErrModelNotFound", err)
				}
			case tt.ambiguous != nil:
				amb, ok := errors.AsType[*AmbiguousModelError](err)
				if !ok || !slices.Equal(amb.Candidates, tt.ambiguous) {
					t.Fatalf("got %v, want ambiguity between %v", err, tt.ambiguous)
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			case m.NamespacedName != tt.want:
				t.Fatalf("got %s, want %s", m.NamespacedName, tt.want)
			}
		})
	}
}
