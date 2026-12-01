package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

const (
	// NameIndex is the field index on ModelDeployment names that
	// CacheDirectory needs to resolve a bare model name across namespaces.
	NameIndex = "metadata.name"

	// LabelModelDeployment is set by the operator on every version Service
	// and copied by Kubernetes onto its EndpointSlices.
	LabelModelDeployment = "hafen.dev/model-deployment"

	// VersionStable is the version every model has.
	VersionStable = "stable"

	// servicePortName must match the port name the operator gives each
	// version Service.
	servicePortName = "http"
)

// ErrModelNotFound means no ModelDeployment matches the requested model.
var ErrModelNotFound = errors.New("model not found")

// AmbiguousModelError means a bare model name matches ModelDeployments in
// more than one namespace.
type AmbiguousModelError struct {
	Name       string
	Candidates []string
}

func (e *AmbiguousModelError) Error() string {
	return fmt.Sprintf("model %q exists in more than one namespace, use one of %s",
		e.Name, strings.Join(e.Candidates, ", "))
}

// Model is a ModelDeployment the router can send requests to.
type Model struct {
	types.NamespacedName
	Created time.Time
	Traffic servingv1alpha1.TrafficStatus
}

// ModelInfo is one entry of the model list.
type ModelInfo struct {
	ID      string
	Created time.Time
}

// Directory finds models and their ready endpoints.
type Directory interface {
	// Resolve maps a request's model field to a Model. It returns
	// ErrModelNotFound or an *AmbiguousModelError when it cannot.
	Resolve(ctx context.Context, model string) (Model, error)
	// Endpoints returns the ready host:port addresses of one version of m.
	Endpoints(ctx context.Context, m types.NamespacedName, version string) ([]string, error)
	// Models lists every model with the ID clients should use for it.
	Models(ctx context.Context) ([]ModelInfo, error)
}

// CacheDirectory is a Directory backed by a controller-runtime cache that
// holds ModelDeployments, indexed by NameIndex, and EndpointSlices.
type CacheDirectory struct {
	Reader client.Reader
}

var _ Directory = (*CacheDirectory)(nil)

// CacheOptions returns the cache options a CacheDirectory needs. The operator
// labels every version Service, and Kubernetes copies Service labels onto
// EndpointSlices, so the cache skips all other slices in the cluster.
func CacheOptions() (cache.Options, error) {
	hafenSlices, err := labels.NewRequirement(LabelModelDeployment, selection.Exists, nil)
	if err != nil {
		return cache.Options{}, fmt.Errorf("build endpoint slice selector: %w", err)
	}
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&discoveryv1.EndpointSlice{}: {Label: labels.NewSelector().Add(*hafenSlices)},
		},
	}, nil
}

// SetupCache adds the index a CacheDirectory needs to c and starts the
// informers it reads from, so that WaitForCacheSync covers them.
func SetupCache(ctx context.Context, c cache.Cache) error {
	if err := c.IndexField(ctx, &servingv1alpha1.ModelDeployment{}, NameIndex, indexModelName); err != nil {
		return fmt.Errorf("index model names: %w", err)
	}
	for _, obj := range []client.Object{&servingv1alpha1.ModelDeployment{}, &discoveryv1.EndpointSlice{}} {
		if _, err := c.GetInformer(ctx, obj); err != nil {
			return fmt.Errorf("get informer for %T: %w", obj, err)
		}
	}
	return nil
}

func indexModelName(obj client.Object) []string {
	return []string{obj.GetName()}
}

// Resolve implements Directory. model is either a ModelDeployment name or
// namespace/name.
func (d *CacheDirectory) Resolve(ctx context.Context, model string) (Model, error) {
	if ns, name, ok := strings.Cut(model, "/"); ok {
		if ns == "" || name == "" || strings.Contains(name, "/") {
			return Model{}, ErrModelNotFound
		}
		var md servingv1alpha1.ModelDeployment
		err := d.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &md)
		if apierrors.IsNotFound(err) {
			return Model{}, ErrModelNotFound
		}
		if err != nil {
			return Model{}, fmt.Errorf("get model %s: %w", model, err)
		}
		return toModel(&md), nil
	}

	var list servingv1alpha1.ModelDeploymentList
	if err := d.Reader.List(ctx, &list, client.MatchingFields{NameIndex: model}, client.UnsafeDisableDeepCopy); err != nil {
		return Model{}, fmt.Errorf("list models named %s: %w", model, err)
	}
	switch len(list.Items) {
	case 0:
		return Model{}, ErrModelNotFound
	case 1:
		return toModel(&list.Items[0]), nil
	}
	candidates := make([]string, 0, len(list.Items))
	for i := range list.Items {
		candidates = append(candidates, list.Items[i].Namespace+"/"+list.Items[i].Name)
	}
	slices.Sort(candidates)
	return Model{}, &AmbiguousModelError{Name: model, Candidates: candidates}
}

// Endpoints implements Directory.
func (d *CacheDirectory) Endpoints(ctx context.Context, m types.NamespacedName, version string) ([]string, error) {
	var list discoveryv1.EndpointSliceList
	err := d.Reader.List(ctx, &list, client.InNamespace(m.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: m.Name + "-" + version}, client.UnsafeDisableDeepCopy)
	if err != nil {
		return nil, fmt.Errorf("list endpoint slices of %s %s: %w", m, version, err)
	}
	return readyAddresses(list.Items), nil
}

// Models implements Directory.
func (d *CacheDirectory) Models(ctx context.Context) ([]ModelInfo, error) {
	var list servingv1alpha1.ModelDeploymentList
	if err := d.Reader.List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return nil, fmt.Errorf("list models: %w", err)
	}
	models := make([]Model, 0, len(list.Items))
	for i := range list.Items {
		models = append(models, toModel(&list.Items[i]))
	}
	return modelInfos(models), nil
}

func toModel(md *servingv1alpha1.ModelDeployment) Model {
	return Model{
		Namespace: md.Namespace, Name: md.Name,
		Created: md.CreationTimestamp.Time,
		Traffic: md.Status.Traffic,
	}
}

// modelInfos names each model by its bare name when that is unique and by
// namespace/name otherwise, matching what Resolve accepts.
func modelInfos(models []Model) []ModelInfo {
	count := map[string]int{}
	for _, m := range models {
		count[m.Name]++
	}
	infos := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		id := m.Name
		if count[m.Name] > 1 {
			id = m.Namespace + "/" + m.Name
		}
		infos = append(infos, ModelInfo{ID: id, Created: m.Created})
	}
	slices.SortFunc(infos, func(a, b ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return infos
}

// readyAddresses returns the sorted, unique host:port addresses of the ready
// endpoints in slices, using the port named servicePortName.
func readyAddresses(eps []discoveryv1.EndpointSlice) []string {
	var addrs []string
	for i := range eps {
		port, ok := slicePort(&eps[i])
		if !ok {
			continue
		}
		for _, ep := range eps[i].Endpoints {
			// A nil Ready means unknown, which consumers treat as ready.
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			for _, a := range ep.Addresses {
				addrs = append(addrs, net.JoinHostPort(a, strconv.Itoa(int(port))))
			}
		}
	}
	slices.Sort(addrs)
	return slices.Compact(addrs)
}

func slicePort(s *discoveryv1.EndpointSlice) (int32, bool) {
	if s.AddressType == discoveryv1.AddressTypeFQDN {
		return 0, false
	}
	for _, p := range s.Ports {
		if p.Name != nil && *p.Name == servicePortName && p.Port != nil {
			return *p.Port, true
		}
	}
	return 0, false
}
