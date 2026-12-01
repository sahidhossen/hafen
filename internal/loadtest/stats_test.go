package loadtest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	oneToTwenty := make([]float64, 20)
	for i := range oneToTwenty {
		oneToTwenty[i] = float64(i + 1)
	}
	tests := []struct {
		name   string
		sorted []float64
		p      float64
		want   float64
	}{
		{name: "empty", sorted: nil, p: 50, want: 0},
		{name: "single value p50", sorted: []float64{7}, p: 50, want: 7},
		{name: "single value p95", sorted: []float64{7}, p: 95, want: 7},
		{name: "p0 is the minimum", sorted: []float64{1, 2, 3}, p: 0, want: 1},
		{name: "p100 is the maximum", sorted: []float64{1, 2, 3}, p: 100, want: 3},
		{name: "p50 of odd count is the median", sorted: []float64{1, 2, 3}, p: 50, want: 2},
		{name: "p50 of even count is the lower middle", sorted: []float64{1, 2, 3, 4}, p: 50, want: 2},
		{name: "p95 of twenty is the nineteenth", sorted: oneToTwenty, p: 95, want: 19},
		{name: "p50 of twenty is the tenth", sorted: oneToTwenty, p: 50, want: 10},
		{name: "p95 of ten rounds up to the last", sorted: oneToTwenty[:10], p: 95, want: 10},
		{name: "p99 of a hundred", sorted: hundred(), p: 99, want: 99},
		{name: "duplicates", sorted: []float64{5, 5, 5, 9}, p: 95, want: 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := percentile(tt.sorted, tt.p); got != tt.want {
				t.Errorf("percentile(%v, %v) = %v, want %v", tt.sorted, tt.p, got, tt.want)
			}
		})
	}
}

func hundred() []float64 {
	v := make([]float64, 100)
	for i := range v {
		v[i] = float64(i + 1)
	}
	return v
}

func TestDistributionSortsInput(t *testing.T) {
	in := []float64{3, 1, 2}
	got := distribution(in)
	want := Distribution{P50: 2, P95: 3, Max: 3}
	if got != want {
		t.Errorf("distribution(%v) = %+v, want %+v", in, got, want)
	}
	if in[0] != 3 {
		t.Errorf("distribution modified its input: %v", in)
	}
}

func TestDecodeRate(t *testing.T) {
	tests := []struct {
		name   string
		sample Sample
		want   float64
		ok     bool
	}{
		{
			name:   "streamed excludes the first token",
			sample: Sample{Streamed: true, TTFT: time.Second, Latency: 3 * time.Second, OutputTokens: 11},
			want:   5, ok: true,
		},
		{
			name:   "streamed single token has no decode phase",
			sample: Sample{Streamed: true, TTFT: time.Second, Latency: 2 * time.Second, OutputTokens: 1},
		},
		{
			name:   "streamed with no time after the first token",
			sample: Sample{Streamed: true, TTFT: time.Second, Latency: time.Second, OutputTokens: 4},
		},
		{
			name:   "non-streamed uses the full latency",
			sample: Sample{TTFT: 2 * time.Second, Latency: 2 * time.Second, OutputTokens: 10},
			want:   5, ok: true,
		},
		{
			name:   "non-streamed without tokens",
			sample: Sample{TTFT: time.Second, Latency: time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decodeRate(tt.sample)
			if ok != tt.ok || math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("decodeRate() = %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestSummarize(t *testing.T) {
	ok := func(ttft, latency time.Duration, tokens int) Sample {
		return Sample{Streamed: true, TTFT: ttft, Latency: latency, OutputTokens: tokens}
	}
	tests := []struct {
		name    string
		samples []Sample
		wall    time.Duration
		check   func(t *testing.T, r Report)
	}{
		{
			name: "no samples",
			wall: time.Second,
			check: func(t *testing.T, r Report) {
				if r.Requests != 0 || r.ErrorRate != 0 || r.OutputTokensPerSecond != 0 || r.Errors != nil {
					t.Errorf("unexpected report for no samples: %+v", r)
				}
			},
		},
		{
			name: "all successful",
			samples: []Sample{
				ok(100*time.Millisecond, time.Second, 10),
				ok(200*time.Millisecond, 2*time.Second, 20),
				ok(300*time.Millisecond, 3*time.Second, 30),
			},
			wall: 2 * time.Second,
			check: func(t *testing.T, r Report) {
				if r.Requests != 3 || r.OK != 3 || r.Failed != 0 || r.ErrorRate != 0 {
					t.Errorf("counts = %d/%d/%d rate %v, want 3/3/0 rate 0", r.Requests, r.OK, r.Failed, r.ErrorRate)
				}
				if r.OutputTokens != 60 || r.OutputTokensPerSecond != 30 {
					t.Errorf("tokens = %d at %v/s, want 60 at 30/s", r.OutputTokens, r.OutputTokensPerSecond)
				}
				if r.TTFTSeconds != (Distribution{P50: 0.2, P95: 0.3, Max: 0.3}) {
					t.Errorf("ttft = %+v", r.TTFTSeconds)
				}
				if r.LatencySeconds != (Distribution{P50: 2, P95: 3, Max: 3}) {
					t.Errorf("latency = %+v", r.LatencySeconds)
				}
				if r.DurationSeconds != 2 {
					t.Errorf("duration = %v, want 2", r.DurationSeconds)
				}
			},
		},
		{
			name: "failures are counted by kind and left out of latency",
			samples: []Sample{
				ok(time.Second, time.Second, 5),
				{Latency: time.Hour, Err: &requestError{kind: "http_500", err: errors.New("boom")}},
				{Latency: time.Hour, Err: &requestError{kind: "http_500", err: errors.New("boom")}},
				{Latency: time.Hour, Err: fmt.Errorf("wrapped: %w", context.DeadlineExceeded)},
				{Latency: time.Hour, Err: errors.New("unknown")},
			},
			wall: time.Second,
			check: func(t *testing.T, r Report) {
				if r.Requests != 5 || r.OK != 1 || r.Failed != 4 || r.ErrorRate != 0.8 {
					t.Errorf("counts = %d/%d/%d rate %v, want 5/1/4 rate 0.8", r.Requests, r.OK, r.Failed, r.ErrorRate)
				}
				want := map[string]int{"http_500": 2, KindTimeout: 1, KindOther: 1}
				if fmt.Sprint(r.Errors) != fmt.Sprint(want) {
					t.Errorf("errors = %v, want %v", r.Errors, want)
				}
				if r.LatencySeconds.Max != 1 {
					t.Errorf("latency max = %v, failed requests must not count", r.LatencySeconds.Max)
				}
				if got := fmt.Sprint(r.ErrorKinds()); got != "[http_500 other timeout]" {
					t.Errorf("ErrorKinds() = %s", got)
				}
			},
		},
		{
			name:    "zero wall time does not divide by zero",
			samples: []Sample{ok(time.Millisecond, time.Millisecond, 3)},
			check: func(t *testing.T, r Report) {
				if r.OutputTokensPerSecond != 0 {
					t.Errorf("tokens per second = %v, want 0", r.OutputTokensPerSecond)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.check(t, Summarize(tt.samples, tt.wall))
		})
	}
}
