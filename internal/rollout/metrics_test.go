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

package rollout

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"
)

var inf = math.Inf(1)

func TestCounterDelta(t *testing.T) {
	tests := []struct {
		name            string
		prev, cur, want float64
	}{
		{"growth", 100, 150, 50},
		{"no change", 100, 100, 0},
		{"reset counts from zero", 100, 30, 30},
		{"first scrape", 0, 42, 42},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CounterDelta(tc.prev, tc.cur); got != tc.want {
				t.Errorf("CounterDelta(%v, %v) = %v, want %v", tc.prev, tc.cur, got, tc.want)
			}
		})
	}
}

func TestBucketDelta(t *testing.T) {
	prev := []Bucket{{0.1, 10}, {1, 20}, {inf, 25}}
	tests := []struct {
		name      string
		prev, cur []Bucket
		want      []Bucket
	}{
		{
			name: "per bucket growth",
			prev: prev, cur: []Bucket{{0.1, 15}, {1, 40}, {inf, 50}},
			want: []Bucket{{0.1, 5}, {1, 20}, {inf, 25}},
		},
		{
			name: "unsorted input is matched by bound",
			prev: []Bucket{{inf, 25}, {0.1, 10}, {1, 20}}, cur: []Bucket{{1, 40}, {inf, 50}, {0.1, 15}},
			want: []Bucket{{0.1, 5}, {1, 20}, {inf, 25}},
		},
		{
			name: "a bucket going down is a reset",
			prev: prev, cur: []Bucket{{0.1, 12}, {1, 15}, {inf, 16}},
			want: []Bucket{{0.1, 12}, {1, 15}, {inf, 16}},
		},
		{
			name: "a changed layout is a reset",
			prev: prev, cur: []Bucket{{0.2, 30}, {1, 40}, {inf, 50}},
			want: []Bucket{{0.2, 30}, {1, 40}, {inf, 50}},
		},
		{
			name: "no previous scrape",
			cur:  []Bucket{{inf, 3}, {1, 2}},
			want: []Bucket{{1, 2}, {inf, 3}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cur := slices.Clone(tc.cur)
			got := BucketDelta(tc.prev, tc.cur)
			if !slices.Equal(got, tc.want) {
				t.Errorf("BucketDelta = %v, want %v", got, tc.want)
			}
			if !slices.Equal(tc.cur, cur) {
				t.Errorf("BucketDelta changed its input: %v", tc.cur)
			}
		})
	}
}

func TestQuantile(t *testing.T) {
	// 100 observations: 50 at or below 0.1s, 40 in (0.1, 0.5], 9 in (0.5, 1], 1 above 1s.
	h := []Bucket{{0.1, 50}, {0.5, 90}, {1, 99}, {inf, 100}}
	tests := []struct {
		name    string
		q       float64
		buckets []Bucket
		want    float64
		ok      bool
	}{
		{name: "median in the first bucket", q: 0.5, buckets: h, want: 0.1, ok: true},
		{name: "interpolated inside a bucket", q: 0.7, buckets: h, want: 0.3, ok: true},
		{name: "p95", q: 0.95, buckets: h, want: 0.5 + 0.5*5.0/9.0, ok: true},
		{name: "rank in +Inf returns the highest finite bound", q: 0.995, buckets: h, want: 1, ok: true},
		{name: "q 1 lands in the last finite bucket", q: 1, buckets: []Bucket{{1, 10}, {inf, 10}}, want: 1, ok: true},
		{name: "q 0 with an empty first bucket", q: 0, buckets: []Bucket{{0.1, 0}, {1, 10}, {inf, 10}}, want: 0, ok: true},
		{name: "first bucket with a bound of 0", q: 0.5, buckets: []Bucket{{0, 10}, {1, 20}, {inf, 20}}, want: 0, ok: true},
		{name: "non-monotonic counts are evened out", q: 0.5, buckets: []Bucket{{0.1, 10}, {0.5, 8}, {inf, 20}},
			want: 0.1, ok: true},
		{name: "unsorted buckets", q: 0.7, buckets: []Bucket{{inf, 100}, {0.5, 90}, {0.1, 50}, {1, 99}}, want: 0.3, ok: true},
		{name: "no observations", q: 0.95, buckets: []Bucket{{1, 0}, {inf, 0}}},
		{name: "no +Inf bucket", q: 0.95, buckets: []Bucket{{0.1, 5}, {1, 10}}},
		{name: "only +Inf", q: 0.95, buckets: []Bucket{{inf, 10}}},
		{name: "empty", q: 0.95},
		{name: "q below 0", q: -0.1, buckets: h},
		{name: "q above 1", q: 1.1, buckets: h},
		{name: "q NaN", q: math.NaN(), buckets: h},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Quantile(tc.q, tc.buckets)
			if ok != tc.ok || math.Abs(got-tc.want) > 1e-9 {
				t.Errorf("Quantile(%v) = %v, %v; want %v, %v", tc.q, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestAddBuckets(t *testing.T) {
	a := []Bucket{{0.5, 1}, {1, 2}, {inf, 3}}
	tests := []struct {
		name string
		a, b []Bucket
		want []Bucket
	}{
		{"same layout sums", a, []Bucket{{inf, 30}, {0.5, 10}, {1, 20}}, []Bucket{{0.5, 11}, {1, 22}, {inf, 33}}},
		{"empty a", nil, a, a},
		{"empty b keeps a", a, nil, a},
		{"both empty", nil, nil, nil},
		{"changed layout keeps b", a, []Bucket{{0.2, 1}, {1, 2}, {inf, 3}}, []Bucket{{0.2, 1}, {1, 2}, {inf, 3}}},
		{"different length keeps b", a, []Bucket{{1, 2}, {inf, 3}}, []Bucket{{1, 2}, {inf, 3}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AddBuckets(tc.a, tc.b); !slices.Equal(got, tc.want) {
				t.Errorf("AddBuckets = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestP95(t *testing.T) {
	tests := []struct {
		name    string
		buckets []Bucket
		want    time.Duration
		ok      bool
	}{
		{name: "interpolated", buckets: []Bucket{{0.5, 0}, {1, 100}, {inf, 100}}, want: 975 * time.Millisecond, ok: true},
		{name: "all fast", buckets: []Bucket{{0.5, 20}, {1, 20}, {inf, 20}}, want: 475 * time.Millisecond, ok: true},
		{name: "no observations", buckets: []Bucket{{0.5, 0}, {inf, 0}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := P95(tc.buckets)
			if ok != tc.ok || got.Round(time.Millisecond) != tc.want {
				t.Errorf("P95 = %s, %v; want %s, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestBucketJSON(t *testing.T) {
	in := []Bucket{{0.25, 3}, {1, 7}, {inf, 9}}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"le":"0.25","count":3},{"le":"1","count":7},{"le":"+Inf","count":9}]`; string(raw) != want {
		t.Errorf("Marshal = %s, want %s", raw, want)
	}
	var out []Bucket
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out, in) {
		t.Errorf("round trip = %v, want %v", out, in)
	}
	for _, bad := range []string{`[{"le":"fast","count":1}]`, `[{"le":1}]`} {
		if err := json.Unmarshal([]byte(bad), &out); err == nil {
			t.Errorf("Unmarshal(%s) succeeded, want an error", bad)
		}
	}
}

func TestErrorRatePercent(t *testing.T) {
	tests := []struct {
		name             string
		requests, errors int64
		want             float64
	}{
		{"no errors", 100, 0, 0},
		{"no traffic", 0, 0, 0},
		{"some errors", 200, 5, 2.5},
		{"all failed", 10, 10, 100},
		{"more errors than requests", 3, 5, 100},
		{"errors without requests", 0, 2, 100},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ErrorRatePercent(tc.requests, tc.errors); got != tc.want {
				t.Errorf("ErrorRatePercent(%d, %d) = %v, want %v", tc.requests, tc.errors, got, tc.want)
			}
		})
	}
}
