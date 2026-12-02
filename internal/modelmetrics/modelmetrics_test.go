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

package modelmetrics

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/sahidhossen/hafen/internal/rollout"
)

func TestWindowApply(t *testing.T) {
	inf := math.Inf(1)
	// 8 requests under 0.1s and 2 between 1s and 2s.
	ttft := []rollout.Bucket{{UpperBound: 0.1, Count: 8}, {UpperBound: 1, Count: 8}, {UpperBound: 2, Count: 10}, {UpperBound: inf, Count: 10}}
	tests := []struct {
		name       string
		window     Window
		wantTokens *float64
		wantErrors *float64
		wantTTFT   map[float64]float64
	}{
		{
			name: "nothing known",
		},
		{
			name:       "tokens over the interval",
			window:     Window{Elapsed: 15 * time.Second, Tokens: new(300.0)},
			wantTokens: new(20.0),
		},
		{
			name:       "no tokens generated is a rate of zero",
			window:     Window{Elapsed: 15 * time.Second, Tokens: new(0.0)},
			wantTokens: new(0.0),
		},
		{
			name:   "tokens without elapsed time have no rate",
			window: Window{Tokens: new(300.0)},
		},
		{
			name:       "errors and latency of the routed requests",
			window:     Window{Requests: 10, Errors: 1, TTFT: ttft},
			wantErrors: new(0.1),
			wantTTFT:   map[float64]float64{0.5: 0.1 * 5 / 8, 0.95: 1.75},
		},
		{
			name:   "no requests has no error ratio",
			window: Window{Errors: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s Snapshot
			tt.window.Apply(&s)
			assertPtr(t, "tokens per second", s.TokensPerSecond, tt.wantTokens)
			assertPtr(t, "error ratio", s.ErrorRatio, tt.wantErrors)
			if len(s.TTFT) != len(tt.wantTTFT) {
				t.Fatalf("TTFT = %v, want %v", s.TTFT, tt.wantTTFT)
			}
			for q, want := range tt.wantTTFT {
				if math.Abs(s.TTFT[q]-want) > 1e-9 {
					t.Errorf("TTFT p%v = %v, want %v", q*100, s.TTFT[q], want)
				}
			}
		})
	}
}

func assertPtr(t *testing.T, what string, got, want *float64) {
	t.Helper()
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil:
		t.Errorf("%s = %v, want %v", what, got, want)
	case math.Abs(*got-*want) > 1e-9:
		t.Errorf("%s = %v, want %v", what, *got, *want)
	}
}

func TestEstimateCost(t *testing.T) {
	tests := []struct {
		name        string
		snap        Snapshot
		price       float64
		gpus        int32
		wantHour    *float64
		wantMillion *float64
	}{
		{
			name:  "ready GPU pods generating tokens",
			snap:  Snapshot{ReadyReplicas: 3, TokensPerSecond: new(500.0)},
			price: 2.5, gpus: 2,
			// 3 pods x 2 GPUs x 2.5 = 15 per hour; 15 / (500 x 3600) x 1e6.
			wantHour: new(15.0), wantMillion: new(15.0 / 1.8),
		},
		{
			name:  "unknown token rate leaves out the cost per token",
			snap:  Snapshot{ReadyReplicas: 1},
			price: 2, gpus: 1, wantHour: new(2.0),
		},
		{
			name:  "no tokens generated leaves out the cost per token",
			snap:  Snapshot{ReadyReplicas: 1, TokensPerSecond: new(0.0)},
			price: 2, gpus: 1, wantHour: new(2.0),
		},
		{
			name:  "scaled to zero costs nothing per hour",
			snap:  Snapshot{ReadyReplicas: 0, TokensPerSecond: new(0.0)},
			price: 2, gpus: 1, wantHour: new(0.0),
		},
		{
			name: "no price turns the estimate off",
			snap: Snapshot{ReadyReplicas: 2, TokensPerSecond: new(100.0)},
			gpus: 1,
		},
		{
			name:  "a CPU model has no GPU cost",
			snap:  Snapshot{ReadyReplicas: 2, TokensPerSecond: new(100.0)},
			price: 2,
		},
		{
			name:  "a stale estimate is cleared",
			snap:  Snapshot{ReadyReplicas: 2, CostPerHour: new(1.0), CostPerMillionTokens: new(1.0)},
			price: 0, gpus: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.snap
			s.EstimateCost(tt.price, tt.gpus)
			assertPtr(t, "cost per hour", s.CostPerHour, tt.wantHour)
			assertPtr(t, "cost per million tokens", s.CostPerMillionTokens, tt.wantMillion)
		})
	}
}

func TestValidateGPUPrice(t *testing.T) {
	tests := []struct {
		price   float64
		wantErr bool
	}{
		{price: 0},
		{price: 2.5},
		{price: -1, wantErr: true},
		{price: math.NaN(), wantErr: true},
		{price: math.Inf(1), wantErr: true},
	}
	for _, tt := range tests {
		if err := ValidateGPUPrice(tt.price); (err != nil) != tt.wantErr {
			t.Errorf("ValidateGPUPrice(%v) = %v, want error %v", tt.price, err, tt.wantErr)
		}
	}
}

func TestRecorder(t *testing.T) {
	stable := Key{Namespace: "default", Model: "chat", Version: "stable"}
	canary := Key{Namespace: "default", Model: "chat", Version: "canary"}
	other := Key{Namespace: "default", Model: "embed", Version: "stable"}
	full := Snapshot{
		DesiredReplicas: 2, ReadyReplicas: 1, Waiting: new(3.0), KVCachePercent: new(70.0),
		TokensPerSecond: new(12.5), TTFT: map[float64]float64{0.5: 0.2, 0.95: 0.9}, ErrorRatio: new(0.01),
		CostPerHour: new(4.0), CostPerMillionTokens: new(88.9),
	}

	tests := []struct {
		name string
		act  func(r *Recorder)
		want string
	}{
		{
			name: "every series of a known version",
			act: func(r *Recorder) {
				r.Record(stable, full)
				r.ColdStart(stable, 42*time.Second)
			},
			want: `
hafen_model_cold_start_seconds{model="chat",namespace="default",version="stable"} 42
hafen_model_cost_per_hour{model="chat",namespace="default",version="stable"} 4
hafen_model_cost_per_million_tokens{model="chat",namespace="default",version="stable"} 88.9
hafen_model_desired_replicas{model="chat",namespace="default",version="stable"} 2
hafen_model_error_ratio{model="chat",namespace="default",version="stable"} 0.01
hafen_model_generation_tokens_per_second{model="chat",namespace="default",version="stable"} 12.5
hafen_model_kv_cache_usage_percent{model="chat",namespace="default",version="stable"} 70
hafen_model_ready_replicas{model="chat",namespace="default",version="stable"} 1
hafen_model_time_to_first_token_seconds{model="chat",namespace="default",quantile="0.5",version="stable"} 0.2
hafen_model_time_to_first_token_seconds{model="chat",namespace="default",quantile="0.95",version="stable"} 0.9
hafen_model_waiting_requests{model="chat",namespace="default",version="stable"} 3
`,
		},
		{
			name: "unknown values drop their series and keep the cold start",
			act: func(r *Recorder) {
				r.Record(stable, full)
				r.ColdStart(stable, 42*time.Second)
				r.Record(stable, Snapshot{DesiredReplicas: 0})
			},
			want: `
hafen_model_cold_start_seconds{model="chat",namespace="default",version="stable"} 42
hafen_model_desired_replicas{model="chat",namespace="default",version="stable"} 0
hafen_model_ready_replicas{model="chat",namespace="default",version="stable"} 0
`,
		},
		{
			name: "forgetting a version keeps the other version",
			act: func(r *Recorder) {
				r.Record(stable, Snapshot{DesiredReplicas: 1, ReadyReplicas: 1})
				r.Record(canary, full)
				r.Forget(canary)
			},
			want: `
hafen_model_desired_replicas{model="chat",namespace="default",version="stable"} 1
hafen_model_ready_replicas{model="chat",namespace="default",version="stable"} 1
`,
		},
		{
			name: "forgetting a model keeps the other models",
			act: func(r *Recorder) {
				r.Record(stable, full)
				r.ColdStart(stable, time.Second)
				r.Record(canary, full)
				r.Record(other, Snapshot{DesiredReplicas: 1, ReadyReplicas: 1})
				r.ForgetModel("default", "chat")
			},
			want: `
hafen_model_desired_replicas{model="embed",namespace="default",version="stable"} 1
hafen_model_ready_replicas{model="embed",namespace="default",version="stable"} 1
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := prometheus.NewPedanticRegistry()
			r, err := NewRecorder(reg)
			if err != nil {
				t.Fatalf("new recorder: %v", err)
			}
			tt.act(r)
			if got, want := gathered(t, reg), strings.TrimSpace(tt.want); got != want {
				t.Errorf("series:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestNewRecorderTwice(t *testing.T) {
	reg := prometheus.NewRegistry()
	if _, err := NewRecorder(reg); err != nil {
		t.Fatalf("first registration: %v", err)
	}
	if _, err := NewRecorder(reg); err == nil {
		t.Error("second registration on the same registry succeeded, want an error")
	}
}

// gathered renders every series of reg as name{labels} value, sorted, so
// the cases above compare both the series present and the ones dropped.
func gathered(t *testing.T, reg prometheus.Gatherer) string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var lines []string
	for _, f := range families {
		for _, m := range f.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", l.GetName(), l.GetValue()))
			}
			lines = append(lines, fmt.Sprintf("%s{%s} %g", f.GetName(), strings.Join(labels, ","), m.GetGauge().GetValue()))
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
