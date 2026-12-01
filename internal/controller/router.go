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
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sahidhossen/hafen/internal/metrics"
	"github.com/sahidhossen/hafen/internal/router"
)

const (
	// DefaultRouterNamespace is the namespace the router is deployed to.
	DefaultRouterNamespace = "hafen-system"
	// DefaultRouterSelector matches the pod labels of the router Deployment.
	DefaultRouterSelector = "app.kubernetes.io/name=hafen,app.kubernetes.io/component=router"
	// DefaultRouterMetricsPort is the port the router serves /metrics on.
	DefaultRouterMetricsPort = 9090
)

// errRouterNotReady marks a router pod that exists but was not scraped
// because it is not ready.
var errRouterNotReady = errors.New("router pod not ready")

// RouterMetricsSource scrapes the router pods, whose per-version request,
// error and time to first token series measure a canary.
type RouterMetricsSource interface {
	// ScrapeRouters scrapes every ready router pod. Each result names its
	// pod in Target.Name. A failed pod is reported in its result, not in the
	// error, which only means no ready router pod could be listed. A router
	// pod that exists but is not ready gets a result with errRouterNotReady,
	// so callers can tell it from a pod that is gone.
	ScrapeRouters(ctx context.Context) ([]metrics.Result, error)
}

// Router scrapes every ready router pod. Each router replica counts its own
// requests, so only the sum over the replicas is the whole picture.
type Router struct {
	// Reader lists the router pods.
	Reader client.Reader
	// Namespace holds the router pods.
	Namespace string
	// Selector matches the router pods.
	Selector labels.Selector
	// Port serves the router's /metrics.
	Port int
	// Metrics scrapes the router pods. Nil means a metrics.Client with defaults.
	Metrics MetricsSource
}

var (
	_ PendingSource       = (*Router)(nil)
	_ RouterMetricsSource = (*Router)(nil)
)

// ScrapeRouters implements RouterMetricsSource.
func (p *Router) ScrapeRouters(ctx context.Context) ([]metrics.Result, error) {
	pods := &corev1.PodList{}
	if err := p.Reader.List(ctx, pods, client.InNamespace(p.Namespace),
		client.MatchingLabelsSelector{Selector: p.Selector}); err != nil {
		return nil, fmt.Errorf("list router pods in %s: %w", p.Namespace, err)
	}
	var targets []metrics.Target
	var notReady []metrics.Result
	for i := range pods.Items {
		pod := &pods.Items[i]
		// A router pod that is not ready receives no traffic, so it holds
		// no requests.
		if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" || !podReady(pod) {
			notReady = append(notReady, metrics.Result{Target: metrics.Target{Name: pod.Name}, Err: errRouterNotReady})
			continue
		}
		targets = append(targets, metrics.Target{
			Name: pod.Name,
			URL:  "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(p.Port)) + "/metrics",
		})
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no ready router pods match %s in %s", p.Selector, p.Namespace)
	}
	source := p.Metrics
	if source == nil {
		source = defaultMetricsSource
	}
	return append(source.ScrapeAll(ctx, targets, scrapeConcurrency), notReady...), nil
}

// Load implements PendingSource from one scrape of the router pods. When
// some router pods fail to scrape it returns what the pods that answered
// report together with their errors, so a caller can still act on the demand
// it did see.
func (p *Router) Load(ctx context.Context, md types.NamespacedName) (RouterLoad, error) {
	results, err := p.ScrapeRouters(ctx)
	if err != nil {
		return RouterLoad{}, err
	}
	load := RouterLoad{Requests: routerRequests(results, md), InFlight: sumInFlight(results, md)}
	for _, res := range results {
		if res.Err != nil {
			load.Unanswered = append(load.Unanswered, res.Target.Name)
		}
	}
	load.Pending, err = sumPending(results, md)
	return load, err
}

// routerFilter selects the router series of md, of one version unless version
// is empty.
func routerFilter(md types.NamespacedName, version string) metrics.Filter {
	f := metrics.Filter{"namespace": md.Namespace, "model": md.Name}
	if version != "" {
		f["version"] = version
	}
	return f
}

// routerRequests reads md's request counters from each router pod that
// answered, keyed by pod name and then by model version. A router that has
// not routed a request to a version has no series for it.
func routerRequests(results []metrics.Result, md types.NamespacedName) map[string]map[string]float64 {
	out := make(map[string]map[string]float64, len(results))
	for _, res := range results {
		if res.Err != nil {
			continue
		}
		versions := map[string]float64{}
		for _, v := range []string{router.VersionStable, router.VersionCanary} {
			if total, ok := res.Sample.Sum(router.MetricRequestsTotal, routerFilter(md, v)); ok {
				versions[v] = total
			}
		}
		out[res.Target.Name] = versions
	}
	return out
}

// sumInFlight adds the requests to md that the router pods that answered are
// proxying right now. The request counter rises only when a request ends, so
// this is what shows a long request that is still running.
func sumInFlight(results []metrics.Result, md types.NamespacedName) float64 {
	filter := routerFilter(md, "")
	var total float64
	for _, res := range results {
		if res.Err != nil {
			continue
		}
		v, _ := res.Sample.Sum(router.MetricInFlightRequests, filter)
		total += v
	}
	return total
}

// sumPending adds the pending requests of md over the scraped router pods
// and joins the errors of the pods that failed.
func sumPending(results []metrics.Result, md types.NamespacedName) (int64, error) {
	filter := routerFilter(md, "")
	var total float64
	var errs []error
	scraped := 0
	for _, res := range results {
		if errors.Is(res.Err, errRouterNotReady) {
			continue
		}
		scraped++
		if res.Err != nil {
			errs = append(errs, fmt.Errorf("router pod %s: %w", res.Target.Name, res.Err))
			continue
		}
		// A router that never held a request for md has no series for it,
		// which means zero.
		v, _ := res.Sample.Sum(router.MetricPendingRequests, filter)
		total += v
	}
	if len(errs) > 0 {
		return int64(total), fmt.Errorf("scrape %d of %d router pods failed: %w", len(errs), scraped, errors.Join(errs...))
	}
	return int64(total), nil
}
