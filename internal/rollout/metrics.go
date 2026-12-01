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
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

// Counters and histograms reset when a pod restarts, and each pod resets on
// its own. Callers must therefore take CounterDelta and BucketDelta per pod,
// then sum the deltas over the canary pods; deltas of sums would hide a reset
// behind the growth of the other pods.

// Bucket is one Prometheus histogram bucket: the cumulative number of
// observations less than or equal to UpperBound.
type Bucket struct {
	// UpperBound is the bucket's "le" label, in seconds. The last bucket of a
	// histogram is +Inf.
	UpperBound float64
	// Count is the cumulative count.
	Count float64
}

type bucketJSON struct {
	Le    string  `json:"le"`
	Count float64 `json:"count"`
}

// MarshalJSON writes the bound as a string, like the Prometheus "le" label,
// because JSON has no +Inf.
func (b Bucket) MarshalJSON() ([]byte, error) {
	return json.Marshal(bucketJSON{Le: strconv.FormatFloat(b.UpperBound, 'g', -1, 64), Count: b.Count})
}

// UnmarshalJSON reads a bucket written by MarshalJSON.
func (b *Bucket) UnmarshalJSON(data []byte) error {
	var v bucketJSON
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("decode bucket: %w", err)
	}
	ub, err := strconv.ParseFloat(v.Le, 64)
	if err != nil {
		return fmt.Errorf("decode bucket bound %q: %w", v.Le, err)
	}
	*b = Bucket{UpperBound: ub, Count: v.Count}
	return nil
}

// CounterDelta returns how much a Prometheus counter grew between two
// scrapes. A counter that went down was reset, for example by a pod restart,
// so everything it counted since the reset is new.
func CounterDelta(prev, cur float64) float64 {
	if cur < prev {
		return cur
	}
	return cur - prev
}

// BucketDelta returns the observations recorded between two scrapes of the
// same histogram. When any bucket went down, or the bucket layout changed,
// the histogram was reset and cur alone is returned. The result is sorted by
// UpperBound.
func BucketDelta(prev, cur []Bucket) []Bucket {
	out := sortedBuckets(cur)
	p := sortedBuckets(prev)
	if len(p) != len(out) {
		return out
	}
	for i := range out {
		if p[i].UpperBound != out[i].UpperBound || out[i].Count < p[i].Count {
			return sortedBuckets(cur)
		}
		out[i].Count -= p[i].Count
	}
	return out
}

// Quantile estimates the q quantile (0 <= q <= 1) of a histogram the way
// Prometheus histogram_quantile does: it finds the bucket holding the rank
// and interpolates linearly inside it, taking 0 as the lower bound of the
// first bucket. A rank in the +Inf bucket returns the highest finite bound.
// It returns false when there are no observations or no finite bucket.
func Quantile(q float64, buckets []Bucket) (float64, bool) {
	b := sortedBuckets(buckets)
	if len(b) < 2 || !math.IsInf(b[len(b)-1].UpperBound, 1) || math.IsNaN(q) || q < 0 || q > 1 {
		return 0, false
	}
	// Counts from separate series can be scraped a moment apart and come out
	// slightly non-monotonic; Prometheus evens them out the same way.
	for i := 1; i < len(b); i++ {
		b[i].Count = max(b[i].Count, b[i-1].Count)
	}
	total := b[len(b)-1].Count
	if total <= 0 {
		return 0, false
	}
	rank := q * total
	i, _ := slices.BinarySearchFunc(b, rank, func(x Bucket, r float64) int { return cmp.Compare(x.Count, r) })
	if i == len(b)-1 {
		return b[len(b)-2].UpperBound, true
	}
	if i == 0 && b[0].UpperBound <= 0 {
		return b[0].UpperBound, true
	}
	start, below := 0.0, 0.0
	if i > 0 {
		start, below = b[i-1].UpperBound, b[i-1].Count
	}
	end := b[i].UpperBound
	if b[i].Count == below {
		// Only q = 0 lands in an empty bucket.
		return start, true
	}
	return start + (end-start)*(rank-below)/(b[i].Count-below), true
}

// AddBuckets sums two histograms with the same bucket layout, such as the
// deltas of several pods or of several checks. When the layouts differ, b
// alone is returned, because counts of different buckets cannot be merged.
// An empty b returns a. The result is sorted by UpperBound.
func AddBuckets(a, b []Bucket) []Bucket {
	if len(b) == 0 {
		return sortedBuckets(a)
	}
	out := sortedBuckets(b)
	x := sortedBuckets(a)
	if len(x) != len(out) {
		return out
	}
	for i := range out {
		if x[i].UpperBound != out[i].UpperBound {
			return sortedBuckets(b)
		}
		out[i].Count += x[i].Count
	}
	return out
}

// P95 returns the p95 of a histogram in seconds, such as a time to first
// token histogram, as a duration. It returns false when it holds no
// observations.
func P95(buckets []Bucket) (time.Duration, bool) {
	s, ok := Quantile(0.95, buckets)
	if !ok {
		return 0, false
	}
	return time.Duration(s * float64(time.Second)), true
}

// ErrorRatePercent returns errors as a percentage of requests. Errors above
// requests count as 100%, which also covers errors with no requests.
func ErrorRatePercent(requests, errors int64) float64 {
	if errors <= 0 {
		return 0
	}
	if requests <= errors {
		return 100
	}
	return float64(errors) * 100 / float64(requests)
}

func sortedBuckets(b []Bucket) []Bucket {
	out := slices.Clone(b)
	slices.SortFunc(out, func(x, y Bucket) int { return cmp.Compare(x.UpperBound, y.UpperBound) })
	return out
}
