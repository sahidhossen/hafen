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
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sahidhossen/hafen/internal/metrics"
)

const routerBody = `# TYPE hafen_router_pending_requests gauge
hafen_router_pending_requests{namespace="default",model="chat"} %s
hafen_router_pending_requests{namespace="default",model="other"} 7
hafen_router_pending_requests{namespace="team",model="chat"} 9
# TYPE hafen_router_requests_total counter
hafen_router_requests_total{namespace="default",model="chat",version="stable",code="200"} 4
hafen_router_requests_total{namespace="default",model="chat",version="stable",code="500"} 1
hafen_router_requests_total{namespace="team",model="chat",version="stable",code="200"} 8
# TYPE hafen_router_in_flight_requests gauge
hafen_router_in_flight_requests{namespace="default",model="chat",version="stable"} 1
hafen_router_in_flight_requests{namespace="default",model="chat",version="canary"} 1
hafen_router_in_flight_requests{namespace="team",model="chat",version="stable"} 6
`

func routerSample(t *testing.T, chat string) metrics.Sample {
	t.Helper()
	body := strings.Replace(routerBody, "%s", chat, 1)
	if chat == "" {
		// A router that never held a request for the model has no series.
		body = strings.Replace(routerBody, "hafen_router_pending_requests{namespace=\"default\",model=\"chat\"} %s\n", "", 1)
	}
	s, err := metrics.Parse([]byte(body), "")
	if err != nil {
		t.Fatalf("parse sample: %v", err)
	}
	return s
}

func TestSumPending(t *testing.T) {
	chat := types.NamespacedName{Namespace: "default", Name: "chat"}
	ok := func(name, chat string) metrics.Result {
		return metrics.Result{Target: metrics.Target{Name: name}, Sample: routerSample(t, chat)}
	}
	failed := func(name string) metrics.Result {
		return metrics.Result{Target: metrics.Target{Name: name}, Err: errors.New("connection refused")}
	}

	tests := []struct {
		name    string
		results []metrics.Result
		want    int64
		wantErr string
	}{
		{name: "no router pods", want: 0},
		{name: "sums across router pods", results: []metrics.Result{ok("a", "2"), ok("b", "3")}, want: 5},
		{name: "a pod without the series counts as zero", results: []metrics.Result{ok("a", "2"), ok("b", "")}, want: 2},
		{
			name:    "keeps the pods that answered on a partial failure",
			results: []metrics.Result{ok("a", "2"), failed("b"), ok("c", "1")},
			want:    3,
			wantErr: "scrape 1 of 3 router pods failed: router pod b: connection refused",
		},
		{
			name:    "every pod failed",
			results: []metrics.Result{failed("a"), failed("b")},
			want:    0,
			wantErr: "scrape 2 of 2 router pods failed: router pod a: connection refused\nrouter pod b: connection refused",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sumPending(tt.results, chat)
			if got != tt.want {
				t.Errorf("pending = %d, want %d", got, tt.want)
			}
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr):
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// routerScrapes answers scrapes by URL and records which URLs were asked.
type routerScrapes struct {
	samples map[string]metrics.Sample
	errs    map[string]error
	asked   []string
}

func (f *routerScrapes) ScrapeAll(_ context.Context, targets []metrics.Target, _ int) []metrics.Result {
	out := make([]metrics.Result, len(targets))
	for i, tgt := range targets {
		f.asked = append(f.asked, tgt.URL)
		out[i] = metrics.Result{Target: tgt, Sample: f.samples[tgt.URL], Err: f.errs[tgt.URL]}
	}
	return out
}

func TestRouterListsReadyRouterPods(t *testing.T) {
	routerLabels := map[string]string{
		"app.kubernetes.io/name": "hafen", "app.kubernetes.io/component": "router", labelManagedBy: appName,
	}
	pod := func(name, namespace, ip string, podLabels map[string]string, ready bool) client.Object {
		status := corev1.ConditionTrue
		if !ready {
			status = corev1.ConditionFalse
		}
		return &corev1.Pod{
			Name: name, Namespace: namespace, Labels: podLabels,
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning, PodIP: ip,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			},
		}
	}
	modelLabels := map[string]string{"app.kubernetes.io/name": "hafen", labelManagedBy: appName}
	c := fake.NewClientBuilder().WithObjects(
		pod("router-a", "hafen-system", "10.0.0.1", routerLabels, true),
		pod("router-b", "hafen-system", "10.0.0.2", routerLabels, true),
		pod("router-starting", "hafen-system", "10.0.0.3", routerLabels, false),
		pod("router-elsewhere", "default", "10.0.0.4", routerLabels, true),
		pod("model", "hafen-system", "10.0.0.5", modelLabels, true),
	).Build()

	scrapes := &routerScrapes{
		samples: map[string]metrics.Sample{
			"http://10.0.0.1:9090/metrics": routerSample(t, "2"),
			"http://10.0.0.2:9090/metrics": routerSample(t, "1"),
		},
		errs: map[string]error{},
	}
	src := &Router{
		Reader:    c,
		Namespace: DefaultRouterNamespace,
		Selector:  labels.SelectorFromSet(labels.Set{"app.kubernetes.io/component": "router"}),
		Port:      DefaultRouterMetricsPort,
		Metrics:   scrapes,
	}
	chat := types.NamespacedName{Namespace: "default", Name: "chat"}

	got, err := src.Load(t.Context(), chat)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := RouterLoad{
		Pending:    3,
		Requests:   map[string]map[string]float64{"router-a": {"stable": 5}, "router-b": {"stable": 5}},
		InFlight:   4,
		Unanswered: []string{"router-starting"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("load = %+v, want %+v", got, want)
	}
	if len(scrapes.asked) != 2 {
		t.Errorf("scraped %v, want only the two ready router pods in hafen-system", scrapes.asked)
	}

	results, err := src.ScrapeRouters(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var notReady []string
	for _, res := range results {
		if errors.Is(res.Err, errRouterNotReady) {
			notReady = append(notReady, res.Target.Name)
		}
	}
	if !reflect.DeepEqual(notReady, []string{"router-starting"}) {
		t.Errorf("not ready router pods = %v, want [router-starting], so their baselines are kept", notReady)
	}

	empty := *src
	empty.Namespace = "router-gone"
	if _, err := empty.Load(t.Context(), chat); err == nil ||
		err.Error() != "no ready router pods match app.kubernetes.io/component=router in router-gone" {
		t.Errorf("error without router pods = %v", err)
	}

	scrapes.errs["http://10.0.0.2:9090/metrics"] = errors.New("timeout")
	got, err = src.Load(t.Context(), chat)
	if err == nil {
		t.Error("expected the failed router pod to be reported")
	}
	if got.Pending != 2 || got.InFlight != 2 {
		t.Errorf("pending, in flight on partial failure = %d, %v, want 2, 2", got.Pending, got.InFlight)
	}
	if _, ok := got.Requests["router-b"]; ok || !slices.Contains(got.Unanswered, "router-b") {
		t.Errorf("failed router pod in load = %+v, want it unanswered", got)
	}
}
