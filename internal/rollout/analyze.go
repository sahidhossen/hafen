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

// Package rollout decides whether a canary model version keeps running, is
// promoted or is rolled back. It holds no Kubernetes client and takes the
// current time as an argument, so every rule is a plain function call.
package rollout

import (
	"fmt"
	"time"
)

// MinRequests is the number of canary requests, gathered over one or more
// checks, needed before their latency and error rate are judged.
const MinRequests int64 = 10

// DefaultStartupGrace is how long canary pods may stay not ready, while the
// model loads, before the canary is rolled back.
const DefaultStartupGrace = 10 * time.Minute

// Verdict is what to do with the canary after a check.
type Verdict string

const (
	// VerdictContinue keeps the canary at its current weight.
	VerdictContinue Verdict = "Continue"
	// VerdictPromote makes the canary the stable version.
	VerdictPromote Verdict = "Promote"
	// VerdictRollback sets the canary weight to 0 and removes its pods.
	VerdictRollback Verdict = "Rollback"
)

// Reason says which rule decided a Verdict.
type Reason string

const (
	// ReasonHealthy means the canary was within every limit.
	ReasonHealthy Reason = "Healthy"
	// ReasonTTFTExceeded means the canary p95 time to first token was above the limit.
	ReasonTTFTExceeded Reason = "TTFTExceeded"
	// ReasonErrorRateExceeded means the canary error rate was above the limit.
	ReasonErrorRateExceeded Reason = "ErrorRateExceeded"
	// ReasonCanaryNotReady means some canary pods were not ready.
	ReasonCanaryNotReady Reason = "CanaryNotReady"
	// ReasonCrashLooping means a canary pod was crash looping.
	ReasonCrashLooping Reason = "CrashLooping"
	// ReasonInsufficientTraffic means the canary has served fewer than
	// MinRequests requests since the last judged check. The traffic carries over
	// to the next check and the healthy time does not advance.
	ReasonInsufficientTraffic Reason = "InsufficientTraffic"
	// ReasonTTFTUnknown means a window held enough requests but no latency
	// data. The window is dropped and the healthy time does not advance.
	ReasonTTFTUnknown Reason = "TTFTUnknown"
)

// Limits are the analysis settings, taken from rollout.analysis.
type Limits struct {
	// MaxP95TTFT is the highest allowed p95 time to first token. 0 or less
	// disables the latency check.
	MaxP95TTFT time.Duration
	// MaxErrorRatePercent is the highest allowed share of failed requests, in
	// percent. 0 rolls back on any failed request.
	MaxErrorRatePercent int32
	// PromoteAfter is how long the canary must stay healthy before it is promoted.
	PromoteAfter time.Duration
	// StartupGrace is how long canary pods may stay not ready, counted from
	// when they went not ready. 0 or less means DefaultStartupGrace.
	StartupGrace time.Duration
}

// Observation is what the caller measured on the canary since the last check.
type Observation struct {
	// Requests is the number of canary requests since the last check.
	Requests int64
	// Errors is the number of failed canary requests since the last check.
	Errors int64
	// TTFT is the time to first token histogram of the canary requests since
	// the last check, in seconds. Nil means no latency was recorded.
	TTFT []Bucket
	// ReadyPods is the number of canary pods that are ready.
	ReadyPods int32
	// DesiredPods is the number of canary pods that should run.
	DesiredPods int32
	// Restarts is the total container restart count of the canary pods. It
	// only appears in messages.
	Restarts int32
	// CrashLooping is true when a canary container is in CrashLoopBackOff.
	CrashLooping bool
}

// Window is the canary traffic gathered over the checks that are not judged
// yet, because together they hold fewer than MinRequests requests.
type Window struct {
	// Requests is the number of canary requests in the window.
	Requests int64 `json:"requests,omitempty"`
	// Errors is the number of failed canary requests in the window.
	Errors int64 `json:"errors,omitempty"`
	// TTFT is the time to first token histogram of the window.
	TTFT []Bucket `json:"ttft,omitempty"`
}

// State is what Analyze needs to remember between checks of one canary. The
// caller stores it, for example in the ModelDeployment status, and passes it
// back unchanged. When the canary spec changes the caller must pass the zero
// State, which starts a new analysis.
type State struct {
	// LastCheck is the time of the last check. Zero means none yet.
	LastCheck time.Time `json:"lastCheck,omitzero"`
	// NotReadySince is when canary pods were last seen going not ready. Zero
	// means they were all ready on the last check.
	NotReadySince time.Time `json:"notReadySince,omitzero"`
	// HealthyFor is how long the canary has been healthy in the current run.
	HealthyFor time.Duration `json:"healthyFor,omitempty"`
	// ConsecutiveHealthy is the number of healthy checks in the current run.
	ConsecutiveHealthy int32 `json:"consecutiveHealthy,omitempty"`
	// Window is the traffic not judged yet.
	Window Window `json:"window,omitzero"`
	// LastVerdict is the verdict of the last check.
	LastVerdict Verdict `json:"lastVerdict,omitempty"`
	// LastReason is the reason of the last check.
	LastReason Reason `json:"lastReason,omitempty"`
}

// Result is the outcome of one check.
type Result struct {
	// Verdict is what to do with the canary.
	Verdict Verdict
	// Reason is the rule that decided Verdict.
	Reason Reason
	// Message explains the verdict with the numbers behind it.
	Message string
	// State is the state to pass to the next Analyze call.
	State State
}

// Analyze judges one check of the canary. Any breach rolls back at once: a
// crash looping pod, pods still not ready after the startup grace, an error
// rate or p95 time to first token above its limit. Traffic is gathered over
// checks until it holds MinRequests requests, and only then judged. A canary
// that has been healthy for PromoteAfter is promoted. Promote and Rollback
// are final: later calls return them again until the caller passes the zero
// State for a changed canary spec.
func Analyze(l Limits, o Observation, st State, now time.Time) Result {
	if st.LastVerdict == VerdictPromote || st.LastVerdict == VerdictRollback {
		return Result{
			Verdict: st.LastVerdict, Reason: st.LastReason, State: st,
			Message: fmt.Sprintf("canary already decided: %s (%s)", st.LastVerdict, st.LastReason),
		}
	}
	sinceLast := now.Sub(st.LastCheck)
	st.LastCheck = now
	st.Window = Window{
		Requests: st.Window.Requests + o.Requests,
		Errors:   st.Window.Errors + o.Errors,
		TTFT:     AddBuckets(st.Window.TTFT, o.TTFT),
	}
	r := func(v Verdict, reason Reason, format string, args ...any) Result {
		st.LastVerdict, st.LastReason = v, reason
		return Result{Verdict: v, Reason: reason, Message: fmt.Sprintf(format, args...), State: st}
	}

	if o.CrashLooping {
		return r(VerdictRollback, ReasonCrashLooping, "canary pod crash looping, %d restarts", o.Restarts)
	}
	desired := max(o.DesiredPods, 1)
	if o.ReadyPods < desired {
		if st.NotReadySince.IsZero() {
			st.NotReadySince = now
		}
		grace := l.StartupGrace
		if grace <= 0 {
			grace = DefaultStartupGrace
		}
		waited := now.Sub(st.NotReadySince)
		if waited < grace {
			// Healthy must be continuous, so a pod that drops out ends the run.
			st.HealthyFor, st.ConsecutiveHealthy = 0, 0
			return r(VerdictContinue, ReasonCanaryNotReady, "%d of %d canary pods ready for %s, within startup grace %s",
				o.ReadyPods, desired, waited.Round(time.Second), grace)
		}
		return r(VerdictRollback, ReasonCanaryNotReady, "%d of %d canary pods ready for %s >= startup grace %s",
			o.ReadyPods, desired, waited.Round(time.Second), grace)
	}
	st.NotReadySince = time.Time{}

	w := st.Window
	rate := ErrorRatePercent(w.Requests, w.Errors)
	// A limit of 0 means no failed request is allowed, so one error is a breach
	// even before the window is big enough to judge a percentage.
	if w.Errors > 0 && (w.Requests >= MinRequests || l.MaxErrorRatePercent <= 0) && rate > float64(l.MaxErrorRatePercent) {
		return r(VerdictRollback, ReasonErrorRateExceeded, "error rate %.2f%% (%d of %d requests) > limit %d%%",
			rate, w.Errors, w.Requests, l.MaxErrorRatePercent)
	}

	// A p95 or error rate over a handful of requests is noise, so a small
	// window is neither healthy nor a breach. The traffic carries over to the
	// next check and the healthy time stands still: low traffic delays
	// promotion but cannot block it, and every verdict rests on enough data.
	if w.Requests < MinRequests {
		return r(VerdictContinue, ReasonInsufficientTraffic, "%d of minimum %d requests so far, canary not judged yet",
			w.Requests, MinRequests)
	}
	st.Window = Window{}
	p95, known := P95(w.TTFT)
	if !known {
		return r(VerdictContinue, ReasonTTFTUnknown, "%d requests but no p95 TTFT, canary not judged", w.Requests)
	}
	if l.MaxP95TTFT > 0 && p95 > l.MaxP95TTFT {
		return r(VerdictRollback, ReasonTTFTExceeded, "p95 TTFT %s > limit %s over %d requests",
			p95.Round(time.Millisecond), l.MaxP95TTFT, w.Requests)
	}

	// The first healthy check opens the run; later ones add the time since
	// the check before, which leaves out the time of unjudged checks.
	if st.ConsecutiveHealthy > 0 {
		st.HealthyFor += sinceLast
	}
	st.ConsecutiveHealthy++
	if st.HealthyFor >= l.PromoteAfter {
		return r(VerdictPromote, ReasonHealthy, "p95 TTFT %s, error rate %.2f%% over %d requests, healthy for %s >= promoteAfter %s",
			p95.Round(time.Millisecond), rate, w.Requests, st.HealthyFor.Round(time.Second), l.PromoteAfter)
	}
	return r(VerdictContinue, ReasonHealthy, "p95 TTFT %s, error rate %.2f%% over %d requests, healthy for %s of %s (%d checks)",
		p95.Round(time.Millisecond), rate, w.Requests, st.HealthyFor.Round(time.Second), l.PromoteAfter, st.ConsecutiveHealthy)
}
