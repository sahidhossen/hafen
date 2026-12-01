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

// RouterPending reads the requests the router holds for a ModelDeployment by
// scraping every ready router pod and summing hafen_router_pending_requests.
// Each router replica holds its own requests, so only the sum is the demand.
type RouterPending struct {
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

var _ PendingSource = (*RouterPending)(nil)

// Pending implements PendingSource. When some router pods fail to scrape it
// returns the sum over the pods that answered together with their errors, so
// a caller can still act on the demand it did see.
func (p *RouterPending) Pending(ctx context.Context, md types.NamespacedName) (int64, error) {
	pods := &corev1.PodList{}
	if err := p.Reader.List(ctx, pods, client.InNamespace(p.Namespace),
		client.MatchingLabelsSelector{Selector: p.Selector}); err != nil {
		return 0, fmt.Errorf("list router pods in %s: %w", p.Namespace, err)
	}
	var targets []metrics.Target
	for i := range pods.Items {
		pod := &pods.Items[i]
		// A router pod that is not ready receives no traffic, so it holds
		// no requests.
		if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" || !podReady(pod) {
			continue
		}
		targets = append(targets, metrics.Target{
			Name: pod.Name,
			URL:  "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(p.Port)) + "/metrics",
		})
	}
	if len(targets) == 0 {
		return 0, fmt.Errorf("no ready router pods match %s in %s", p.Selector, p.Namespace)
	}
	source := p.Metrics
	if source == nil {
		source = defaultMetricsSource
	}
	return sumPending(source.ScrapeAll(ctx, targets, scrapeConcurrency), md)
}

// sumPending adds the pending requests of md over the scraped router pods
// and joins the errors of the pods that failed.
func sumPending(results []metrics.Result, md types.NamespacedName) (int64, error) {
	filter := metrics.Filter{"namespace": md.Namespace, "model": md.Name}
	var total float64
	var errs []error
	for _, res := range results {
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
		return int64(total), fmt.Errorf("scrape %d of %d router pods failed: %w", len(errs), len(results), errors.Join(errs...))
	}
	return int64(total), nil
}
