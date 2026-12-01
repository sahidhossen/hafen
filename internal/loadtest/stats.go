package loadtest

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"time"
)

// Distribution summarizes a set of values, in seconds or tokens per second.
type Distribution struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	Max float64 `json:"max"`
}

// Report is the result of a load test run. Its JSON form is stable: fields
// may be added but are never renamed or removed.
type Report struct {
	// Profile names the traffic profile, such as "constant" or "burst".
	Profile string `json:"profile"`
	// Requests counts every request sent, successful or not.
	Requests int `json:"requests"`
	OK       int `json:"ok"`
	Failed   int `json:"failed"`
	// ErrorRate is Failed divided by Requests, zero when nothing was sent.
	ErrorRate float64 `json:"error_rate"`
	// Errors counts failures by kind, such as "http_500" or "timeout".
	Errors map[string]int `json:"errors,omitempty"`
	// DurationSeconds is the wall time from the first request to the end of
	// the last one.
	DurationSeconds float64 `json:"duration_seconds"`
	// SendDurationSeconds is the time from the first request to the start of
	// the last one. Requests still in flight when sending stops run on for up
	// to their timeout, so DurationSeconds can be much longer.
	SendDurationSeconds float64 `json:"send_duration_seconds"`
	// Interrupted is true when the run was stopped early, for example by Ctrl-C.
	Interrupted bool `json:"interrupted"`
	// TTFTSeconds is the time to first token of successful requests. For
	// non-streaming requests it equals the full latency.
	TTFTSeconds Distribution `json:"ttft_seconds"`
	// LatencySeconds is the end-to-end latency of successful requests.
	LatencySeconds Distribution `json:"latency_seconds"`
	// OutputTokens is the total output tokens of successful requests.
	OutputTokens int `json:"output_tokens"`
	// OutputTokensPerSecond is OutputTokens divided by the wall time, the
	// throughput the endpoint sustained under this load.
	OutputTokensPerSecond float64 `json:"output_tokens_per_second"`
	// DecodeTokensPerSecond is the per-request generation speed. When
	// streaming it excludes the first token and the time to reach it. For
	// non-streaming requests it is tokens over the full latency, so it
	// includes prefill and queueing.
	DecodeTokensPerSecond Distribution `json:"decode_tokens_per_second"`
}

// Sample is the outcome of one request.
type Sample struct {
	// TTFT is the time until the first content token, or the full latency
	// when the response was not streamed or carried no content.
	TTFT    time.Duration
	Latency time.Duration
	// OutputTokens is the number of generated tokens.
	OutputTokens int
	// Streamed is true when the response arrived as Server-Sent Events.
	Streamed bool
	// Err is non-nil when the request failed.
	Err error
}

// Summarize aggregates samples collected over wall time into a Report.
func Summarize(samples []Sample, wall time.Duration) Report {
	r := Report{
		Requests:        len(samples),
		DurationSeconds: wall.Seconds(),
	}
	var ttft, latency, decode []float64
	for _, s := range samples {
		if s.Err != nil {
			r.Failed++
			if r.Errors == nil {
				r.Errors = map[string]int{}
			}
			r.Errors[errorKind(s.Err)]++
			continue
		}
		r.OK++
		r.OutputTokens += s.OutputTokens
		ttft = append(ttft, s.TTFT.Seconds())
		latency = append(latency, s.Latency.Seconds())
		if rate, ok := decodeRate(s); ok {
			decode = append(decode, rate)
		}
	}
	if r.Requests > 0 {
		r.ErrorRate = float64(r.Failed) / float64(r.Requests)
	}
	if wall > 0 {
		r.OutputTokensPerSecond = float64(r.OutputTokens) / wall.Seconds()
	}
	r.TTFTSeconds = distribution(ttft)
	r.LatencySeconds = distribution(latency)
	r.DecodeTokensPerSecond = distribution(decode)
	return r
}

// ErrorKinds returns the error kinds in r in a stable order.
func (r Report) ErrorKinds() []string {
	return slices.Sorted(maps.Keys(r.Errors))
}

// decodeRate returns the generation speed of one request in tokens per
// second. A streamed request with a single token has no decode phase.
func decodeRate(s Sample) (float64, bool) {
	if s.Streamed {
		decodeTime := s.Latency - s.TTFT
		if s.OutputTokens < 2 || decodeTime <= 0 {
			return 0, false
		}
		return float64(s.OutputTokens-1) / decodeTime.Seconds(), true
	}
	if s.OutputTokens < 1 || s.Latency <= 0 {
		return 0, false
	}
	return float64(s.OutputTokens) / s.Latency.Seconds(), true
}

func distribution(values []float64) Distribution {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return Distribution{
		P50: percentile(sorted, 50),
		P95: percentile(sorted, 95),
		Max: percentile(sorted, 100),
	}
}

// percentile returns the p-th percentile, 0 to 100, of sorted values using
// the nearest-rank method, so the result is always an observed value. It
// returns 0 for an empty slice.
func percentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[n-1]
	}
	// p*n/100 rather than p/100*n keeps whole ranks exact in floating point.
	rank := int(math.Ceil(p * float64(n) / 100))
	return sorted[rank-1]
}

func errorKind(err error) string {
	if re, ok := errors.AsType[*requestError](err); ok {
		return re.kind
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout
	}
	return KindOther
}
