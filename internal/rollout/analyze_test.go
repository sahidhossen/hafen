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
	"reflect"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return t0.Add(d) }

var limits = Limits{
	MaxP95TTFT:          800 * time.Millisecond,
	MaxErrorRatePercent: 2,
	PromoteAfter:        10 * time.Minute,
	StartupGrace:        5 * time.Minute,
}

// fast holds n requests that all got a first token within 500ms (p95 475ms);
// slow holds n requests between 500ms and 1s (p95 975ms).
func fast(n float64) []Bucket { return []Bucket{{0.5, n}, {1, n}, {inf, n}} }
func slow(n float64) []Bucket { return []Bucket{{0.5, 0}, {1, n}, {inf, n}} }

// good is a healthy canary window: 2 pods ready, p95 475ms, 1% errors.
var good = Observation{Requests: 100, Errors: 1, TTFT: fast(100), ReadyPods: 2, DesiredPods: 2}

// loading is a window where the canary pods are not ready and serve nothing.
var loading = Observation{DesiredPods: 2}

// quiet is a ready canary that served too few requests to judge.
var quiet = Observation{Requests: 3, TTFT: fast(3), ReadyPods: 2, DesiredPods: 2}

func obs(f func(*Observation)) Observation { o := good; f(&o); return o }

func TestAnalyze(t *testing.T) {
	healthy := func(lastCheck time.Duration, healthyFor time.Duration, n int32) State {
		return State{LastCheck: at(lastCheck), HealthyFor: healthyFor, ConsecutiveHealthy: n,
			LastVerdict: VerdictContinue, LastReason: ReasonHealthy}
	}
	running := healthy(4*time.Minute, 3*time.Minute, 3)
	with := func(st State, f func(*State)) State { f(&st); return st }
	tests := []struct {
		name      string
		limits    Limits
		obs       Observation
		state     State
		now       time.Time
		verdict   Verdict
		reason    Reason
		message   string
		wantState State
	}{
		{
			name: "first healthy check starts the run", limits: limits, obs: good, now: t0,
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 475ms, error rate 1.00% over 100 requests, healthy for 0s of 10m0s (1 checks)",
			wantState: healthy(0, 0, 1),
		},
		{
			name: "healthy run continues", limits: limits, obs: good, state: running, now: at(5 * time.Minute),
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 475ms, error rate 1.00% over 100 requests, healthy for 4m0s of 10m0s (4 checks)",
			wantState: healthy(5*time.Minute, 4*time.Minute, 4),
		},
		{
			name: "healthy for promoteAfter promotes", limits: limits, obs: good, now: at(5 * time.Minute),
			state:   healthy(4*time.Minute, 9*time.Minute, 9),
			verdict: VerdictPromote, reason: ReasonHealthy,
			message: "p95 TTFT 475ms, error rate 1.00% over 100 requests, healthy for 10m0s >= promoteAfter 10m0s",
			wantState: with(healthy(5*time.Minute, 10*time.Minute, 10), func(s *State) {
				s.LastVerdict = VerdictPromote
			}),
		},
		{
			name: "just under promoteAfter is not rounded up", limits: limits, obs: good, now: at(5 * time.Minute),
			state:   healthy(4*time.Minute, 9*time.Minute-400*time.Millisecond, 9),
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 475ms, error rate 1.00% over 100 requests, healthy for 10m0s of 10m0s (10 checks)",
			wantState: healthy(5*time.Minute, 10*time.Minute-400*time.Millisecond, 10),
		},
		{
			name: "p95 above limit rolls back", limits: limits, state: running, now: at(5 * time.Minute),
			obs:     obs(func(o *Observation) { o.TTFT = slow(100) }),
			verdict: VerdictRollback, reason: ReasonTTFTExceeded, message: "p95 TTFT 975ms > limit 800ms over 100 requests",
			wantState: with(running, func(s *State) {
				s.LastCheck, s.LastVerdict, s.LastReason = at(5*time.Minute), VerdictRollback, ReasonTTFTExceeded
			}),
		},
		{
			name: "p95 at the limit is healthy", limits: limits, now: t0,
			obs:     obs(func(o *Observation) { o.TTFT = []Bucket{{0.8, 95}, {inf, 100}} }),
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 800ms, error rate 1.00% over 100 requests, healthy for 0s of 10m0s (1 checks)",
			wantState: healthy(0, 0, 1),
		},
		{
			name: "no TTFT limit skips the latency check", now: t0,
			limits:  Limits{MaxErrorRatePercent: 2, PromoteAfter: time.Minute},
			obs:     obs(func(o *Observation) { o.TTFT = slow(100) }),
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 975ms, error rate 1.00% over 100 requests, healthy for 0s of 1m0s (1 checks)",
			wantState: healthy(0, 0, 1),
		},
		{
			name: "error rate above limit rolls back", limits: limits, state: running, now: at(5 * time.Minute),
			obs:     obs(func(o *Observation) { o.Errors = 5 }),
			verdict: VerdictRollback, reason: ReasonErrorRateExceeded,
			message: "error rate 5.00% (5 of 100 requests) > limit 2%",
			wantState: with(running, func(s *State) {
				s.LastCheck, s.LastVerdict, s.LastReason = at(5*time.Minute), VerdictRollback, ReasonErrorRateExceeded
				s.Window = Window{Requests: 100, Errors: 5, TTFT: fast(100)}
			}),
		},
		{
			name: "error rate at the limit is healthy", limits: limits, now: t0,
			obs:     obs(func(o *Observation) { o.Errors = 2 }),
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 475ms, error rate 2.00% over 100 requests, healthy for 0s of 10m0s (1 checks)",
			wantState: healthy(0, 0, 1),
		},
		{
			name: "limit 0 rolls back on one error even with little traffic", now: t0,
			limits:  Limits{MaxP95TTFT: time.Second, PromoteAfter: time.Minute},
			obs:     obs(func(o *Observation) { o.Requests, o.Errors, o.TTFT = 3, 1, fast(3) }),
			verdict: VerdictRollback, reason: ReasonErrorRateExceeded,
			message: "error rate 33.33% (1 of 3 requests) > limit 0%",
			wantState: State{LastCheck: t0, Window: Window{Requests: 3, Errors: 1, TTFT: fast(3)},
				LastVerdict: VerdictRollback, LastReason: ReasonErrorRateExceeded},
		},
		{
			name: "a small window carries over and holds the healthy time", limits: limits, now: at(5 * time.Minute),
			state: with(running, func(s *State) { s.Window = Window{Requests: 4, Errors: 1, TTFT: fast(4)} }),
			obs:   quiet, verdict: VerdictContinue, reason: ReasonInsufficientTraffic,
			message: "7 of minimum 10 requests so far, canary not judged yet",
			wantState: with(running, func(s *State) {
				s.LastCheck, s.LastVerdict, s.LastReason = at(5*time.Minute), VerdictContinue, ReasonInsufficientTraffic
				s.Window = Window{Requests: 7, Errors: 1, TTFT: fast(7)}
			}),
		},
		{
			name: "a slow p95 on a small window is not judged", limits: limits, now: t0,
			obs:     obs(func(o *Observation) { o.Requests, o.Errors, o.TTFT = 9, 0, slow(9) }),
			verdict: VerdictContinue, reason: ReasonInsufficientTraffic,
			message: "9 of minimum 10 requests so far, canary not judged yet",
			wantState: State{LastCheck: t0, Window: Window{Requests: 9, TTFT: slow(9)},
				LastVerdict: VerdictContinue, LastReason: ReasonInsufficientTraffic},
		},
		{
			name: "a full window is judged on all its requests", limits: limits, now: at(5 * time.Minute),
			state: with(running, func(s *State) { s.Window = Window{Requests: 7, Errors: 1, TTFT: fast(7)} }),
			obs:   quiet, verdict: VerdictRollback, reason: ReasonErrorRateExceeded,
			message: "error rate 10.00% (1 of 10 requests) > limit 2%",
			wantState: with(running, func(s *State) {
				s.LastCheck, s.LastVerdict, s.LastReason = at(5*time.Minute), VerdictRollback, ReasonErrorRateExceeded
				s.Window = Window{Requests: 10, Errors: 1, TTFT: fast(10)}
			}),
		},
		{
			name: "a healthy full window counts only the time since the last check", limits: limits, now: at(6 * time.Minute),
			state: with(running, func(s *State) {
				s.LastCheck, s.Window = at(5*time.Minute), Window{Requests: 7, TTFT: fast(7)}
			}),
			obs: quiet, verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 475ms, error rate 0.00% over 10 requests, healthy for 4m0s of 10m0s (4 checks)",
			wantState: healthy(6*time.Minute, 4*time.Minute, 4),
		},
		{
			name: "traffic without latency data is not judged", limits: limits, state: running, now: at(5 * time.Minute),
			obs:     obs(func(o *Observation) { o.TTFT = nil }),
			verdict: VerdictContinue, reason: ReasonTTFTUnknown,
			message: "100 requests but no p95 TTFT, canary not judged",
			wantState: with(running, func(s *State) {
				s.LastCheck, s.LastReason = at(5*time.Minute), ReasonTTFTUnknown
			}),
		},
		{
			name: "crash looping rolls back", limits: limits, state: running, now: at(5 * time.Minute),
			obs:     Observation{CrashLooping: true, Restarts: 4, ReadyPods: 1, DesiredPods: 2},
			verdict: VerdictRollback, reason: ReasonCrashLooping, message: "canary pod crash looping, 4 restarts",
			wantState: with(running, func(s *State) {
				s.LastCheck, s.LastVerdict, s.LastReason = at(5*time.Minute), VerdictRollback, ReasonCrashLooping
			}),
		},
		{
			name: "not ready after a long healthy run gets a fresh grace", limits: limits, now: at(time.Hour),
			state: healthy(59*time.Minute, 9*time.Minute, 9), obs: loading,
			verdict: VerdictContinue, reason: ReasonCanaryNotReady,
			message: "0 of 2 canary pods ready for 0s, within startup grace 5m0s",
			wantState: State{LastCheck: at(time.Hour), NotReadySince: at(time.Hour),
				LastVerdict: VerdictContinue, LastReason: ReasonCanaryNotReady},
		},
		{
			name: "just under the grace is not rounded up", limits: limits, now: at(5*time.Minute - 400*time.Millisecond),
			state: State{NotReadySince: t0}, obs: loading,
			verdict: VerdictContinue, reason: ReasonCanaryNotReady,
			message: "0 of 2 canary pods ready for 5m0s, within startup grace 5m0s",
			wantState: State{LastCheck: at(5*time.Minute - 400*time.Millisecond), NotReadySince: t0,
				LastVerdict: VerdictContinue, LastReason: ReasonCanaryNotReady},
		},
		{
			name: "not ready after the grace rolls back", limits: limits, now: at(5 * time.Minute),
			state: State{NotReadySince: t0}, obs: loading,
			verdict: VerdictRollback, reason: ReasonCanaryNotReady,
			message: "0 of 2 canary pods ready for 5m0s >= startup grace 5m0s",
			wantState: State{LastCheck: at(5 * time.Minute), NotReadySince: t0,
				LastVerdict: VerdictRollback, LastReason: ReasonCanaryNotReady},
		},
		{
			name: "ready pods clear the not ready time", limits: limits, now: at(time.Minute),
			state: State{NotReadySince: t0}, obs: good,
			verdict: VerdictContinue, reason: ReasonHealthy,
			message:   "p95 TTFT 475ms, error rate 1.00% over 100 requests, healthy for 0s of 10m0s (1 checks)",
			wantState: healthy(time.Minute, 0, 1),
		},
		{
			name: "no desired pods counts as not ready, default grace", now: t0,
			limits:  Limits{MaxP95TTFT: time.Second, PromoteAfter: time.Minute},
			obs:     Observation{},
			verdict: VerdictContinue, reason: ReasonCanaryNotReady,
			message: "0 of 1 canary pods ready for 0s, within startup grace 10m0s",
			wantState: State{LastCheck: t0, NotReadySince: t0,
				LastVerdict: VerdictContinue, LastReason: ReasonCanaryNotReady},
		},
		{
			name: "rollback is final", limits: limits, obs: good, now: at(time.Hour),
			state:   State{LastCheck: t0, LastVerdict: VerdictRollback, LastReason: ReasonTTFTExceeded},
			verdict: VerdictRollback, reason: ReasonTTFTExceeded,
			message:   "canary already decided: Rollback (TTFTExceeded)",
			wantState: State{LastCheck: t0, LastVerdict: VerdictRollback, LastReason: ReasonTTFTExceeded},
		},
		{
			name: "promote is final", limits: limits, now: at(time.Hour),
			obs:     obs(func(o *Observation) { o.CrashLooping = true }),
			state:   State{LastCheck: t0, LastVerdict: VerdictPromote, LastReason: ReasonHealthy},
			verdict: VerdictPromote, reason: ReasonHealthy,
			message:   "canary already decided: Promote (Healthy)",
			wantState: State{LastCheck: t0, LastVerdict: VerdictPromote, LastReason: ReasonHealthy},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Analyze(tc.limits, tc.obs, tc.state, tc.now)
			if got.Verdict != tc.verdict || got.Reason != tc.reason {
				t.Errorf("verdict = %s/%s, want %s/%s (%s)", got.Verdict, got.Reason, tc.verdict, tc.reason, got.Message)
			}
			if got.Message != tc.message {
				t.Errorf("message = %q, want %q", got.Message, tc.message)
			}
			if !reflect.DeepEqual(got.State, tc.wantState) {
				t.Errorf("state = %+v, want %+v", got.State, tc.wantState)
			}
		})
	}
}

// check is one step of a scenario.
type check struct {
	at      time.Duration
	obs     Observation
	verdict Verdict
	reason  Reason
}

// run feeds the checks to Analyze in order, starting from st and carrying
// the state through a JSON round trip as the controller does through the
// status. It returns the last state.
func run(t *testing.T, st State, checks []check) State {
	t.Helper()
	for i, c := range checks {
		got := Analyze(limits, c.obs, st, at(c.at))
		if got.Verdict != c.verdict || got.Reason != c.reason {
			t.Fatalf("check %d at %s: verdict = %s/%s, want %s/%s (%s)",
				i, c.at, got.Verdict, got.Reason, c.verdict, c.reason, got.Message)
		}
		raw, err := json.Marshal(got.State)
		if err != nil {
			t.Fatal(err)
		}
		st = State{}
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// every repeats a Continue check once a minute from from to to.
func every(from, to time.Duration, o Observation, r Reason) []check {
	var out []check
	for d := from; d <= to; d += time.Minute {
		out = append(out, check{at: d, obs: o, verdict: VerdictContinue, reason: r})
	}
	return out
}

func TestScenarios(t *testing.T) {
	slowObs := obs(func(o *Observation) { o.TTFT = slow(100) })
	failing := obs(func(o *Observation) { o.Errors = 20 })

	// A canary with 3 requests a minute fills a window every fourth check, and
	// each judged check adds the one minute since the check before.
	trickle := make([]check, 0, 44)
	for m := range 44 {
		c := check{at: time.Duration(m) * time.Minute, obs: quiet, verdict: VerdictContinue, reason: ReasonInsufficientTraffic}
		if m%4 == 3 {
			c.reason = ReasonHealthy
		}
		if m == 43 {
			c.verdict = VerdictPromote
		}
		trickle = append(trickle, c)
	}

	tests := []struct {
		name   string
		checks []check
	}{
		{
			name: "good canary is promoted after promoteAfter",
			checks: append(append(
				every(0, 2*time.Minute, loading, ReasonCanaryNotReady),
				every(3*time.Minute, 12*time.Minute, good, ReasonHealthy)...),
				check{at: 13 * time.Minute, obs: good, verdict: VerdictPromote, reason: ReasonHealthy},
				check{at: 14 * time.Minute, obs: slowObs, verdict: VerdictPromote, reason: ReasonHealthy},
			),
		},
		{
			name: "latency spike rolls back",
			checks: append(every(0, 6*time.Minute, good, ReasonHealthy),
				check{at: 7 * time.Minute, obs: slowObs, verdict: VerdictRollback, reason: ReasonTTFTExceeded},
				check{at: 8 * time.Minute, obs: good, verdict: VerdictRollback, reason: ReasonTTFTExceeded},
			),
		},
		{
			name: "error spike rolls back",
			checks: append(every(0, 9*time.Minute, good, ReasonHealthy),
				check{at: 10 * time.Minute, obs: failing, verdict: VerdictRollback, reason: ReasonErrorRateExceeded},
			),
		},
		{
			name:   "low traffic delays promotion but does not block it",
			checks: trickle,
		},
		{
			name: "no traffic is never promoted",
			checks: every(0, time.Hour, obs(func(o *Observation) { o.Requests, o.Errors, o.TTFT = 0, 0, nil }),
				ReasonInsufficientTraffic),
		},
		{
			name: "a quiet check pauses the healthy time",
			checks: append(append(
				every(0, 8*time.Minute, good, ReasonHealthy),
				check{at: 9 * time.Minute, obs: quiet, verdict: VerdictContinue, reason: ReasonInsufficientTraffic},
				check{at: 10 * time.Minute, obs: good, verdict: VerdictContinue, reason: ReasonHealthy}),
				check{at: 11 * time.Minute, obs: good, verdict: VerdictPromote, reason: ReasonHealthy},
			),
		},
		{
			name: "pods never become ready",
			checks: append(every(0, 4*time.Minute, loading, ReasonCanaryNotReady),
				check{at: 5 * time.Minute, obs: loading, verdict: VerdictRollback, reason: ReasonCanaryNotReady},
			),
		},
		{
			name: "pods dropping out late get a fresh grace",
			checks: append(append(
				every(0, 8*time.Minute, good, ReasonHealthy),
				every(30*time.Minute, 34*time.Minute, loading, ReasonCanaryNotReady)...),
				check{at: 35 * time.Minute, obs: loading, verdict: VerdictRollback, reason: ReasonCanaryNotReady},
			),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { run(t, State{}, tc.checks) })
	}
}

// TestNewSpecAfterRollback checks that the zero State, which the caller passes
// when the canary spec changes, starts a new analysis after a rollback.
func TestNewSpecAfterRollback(t *testing.T) {
	st := run(t, State{}, []check{
		{at: 0, obs: good, verdict: VerdictContinue, reason: ReasonHealthy},
		{at: time.Minute, obs: obs(func(o *Observation) { o.TTFT = slow(100) }),
			verdict: VerdictRollback, reason: ReasonTTFTExceeded},
	})
	if st.LastVerdict != VerdictRollback {
		t.Fatalf("last verdict = %s, want %s", st.LastVerdict, VerdictRollback)
	}
	run(t, State{}, append(every(2*time.Minute, 11*time.Minute, good, ReasonHealthy),
		check{at: 12 * time.Minute, obs: good, verdict: VerdictPromote, reason: ReasonHealthy}))
}

// TestScenarioCounterReset feeds Analyze from raw scrapes of one pod, which
// restarts half way so every counter and histogram drops back to zero.
func TestScenarioCounterReset(t *testing.T) {
	type scrape struct {
		requests, errors float64
		ttft             []Bucket
	}
	hist := func(fast, slow float64) []Bucket {
		return []Bucket{{0.5, fast}, {1, fast + slow}, {inf, fast + slow}}
	}
	scrapes := []scrape{
		{0, 0, hist(0, 0)},
		{100, 1, hist(100, 0)},
		{200, 2, hist(200, 0)},
		{50, 0, hist(50, 0)}, // pod restarted
		{150, 1, hist(150, 0)},
		{200, 1, hist(150, 50)}, // latency spike
	}
	want := []Verdict{VerdictContinue, VerdictContinue, VerdictContinue, VerdictContinue, VerdictRollback}

	var st State
	for i := 1; i < len(scrapes); i++ {
		prev, cur := scrapes[i-1], scrapes[i]
		o := Observation{
			Requests:  int64(CounterDelta(prev.requests, cur.requests)),
			Errors:    int64(CounterDelta(prev.errors, cur.errors)),
			TTFT:      BucketDelta(prev.ttft, cur.ttft),
			ReadyPods: 1, DesiredPods: 1,
		}
		got := Analyze(limits, o, st, at(time.Duration(i)*time.Minute))
		if got.Verdict != want[i-1] {
			t.Fatalf("scrape %d: verdict = %s, want %s (%s)", i, got.Verdict, want[i-1], got.Message)
		}
		st = got.State
	}
	if st.LastReason != ReasonTTFTExceeded {
		t.Errorf("last reason = %s, want %s", st.LastReason, ReasonTTFTExceeded)
	}
}
