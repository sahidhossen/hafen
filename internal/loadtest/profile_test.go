package loadtest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProfileTarget(t *testing.T) {
	ramp := Ramp{Start: 1, End: 5, Duration: 4 * time.Second}
	rampDown := Ramp{Start: 6, End: 2, Duration: 4 * time.Second}
	burst := Burst{High: 8, HighFor: 2 * time.Second, Low: 0, LowFor: 3 * time.Second}
	tests := []struct {
		name    string
		profile Profile
		at      time.Duration
		want    int
	}{
		{name: "constant at start", profile: Constant{Concurrency: 3}, at: 0, want: 3},
		{name: "constant later", profile: Constant{Concurrency: 3}, at: time.Hour, want: 3},

		{name: "ramp at start", profile: ramp, at: 0, want: 1},
		{name: "ramp just after start", profile: ramp, at: time.Millisecond, want: 1},
		{name: "ramp at a quarter", profile: ramp, at: time.Second, want: 2},
		{name: "ramp between steps rounds toward start", profile: ramp, at: 1999 * time.Millisecond, want: 2},
		{name: "ramp at half", profile: ramp, at: 2 * time.Second, want: 3},
		{name: "ramp just before the end", profile: ramp, at: 4*time.Second - time.Nanosecond, want: 4},
		{name: "ramp at the end", profile: ramp, at: 4 * time.Second, want: 5},
		{name: "ramp holds after the end", profile: ramp, at: time.Hour, want: 5},
		{name: "ramp from zero", profile: Ramp{Start: 0, End: 10, Duration: 10 * time.Second}, at: 3 * time.Second, want: 3},
		{name: "ramp down at half", profile: rampDown, at: 2 * time.Second, want: 4},
		{name: "ramp down at the end", profile: rampDown, at: 4 * time.Second, want: 2},

		{name: "burst starts high", profile: burst, at: 0, want: 8},
		{name: "burst still high", profile: burst, at: 2*time.Second - time.Nanosecond, want: 8},
		{name: "burst idle at the edge", profile: burst, at: 2 * time.Second, want: 0},
		{name: "burst idle", profile: burst, at: 4 * time.Second, want: 0},
		{name: "burst second period high", profile: burst, at: 5 * time.Second, want: 8},
		{name: "burst second period idle", profile: burst, at: 7500 * time.Millisecond, want: 0},
		{name: "burst many periods later", profile: burst, at: 100*time.Second + time.Second, want: 8},
		{
			name:    "burst with a low level",
			profile: Burst{High: 4, HighFor: time.Second, Low: 1, LowFor: time.Second},
			at:      1500 * time.Millisecond, want: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.profile.Target(tt.at); got != tt.want {
				t.Errorf("%s.Target(%v) = %d, want %d", tt.profile.Name(), tt.at, got, tt.want)
			}
			if got := tt.profile.Target(tt.at); got > tt.profile.Peak() {
				t.Errorf("Target(%v) = %d exceeds Peak() = %d", tt.at, got, tt.profile.Peak())
			}
		})
	}
}

func TestProfilePeak(t *testing.T) {
	tests := []struct {
		profile Profile
		want    int
	}{
		{profile: Constant{Concurrency: 3}, want: 3},
		{profile: Ramp{Start: 1, End: 5, Duration: time.Second}, want: 5},
		{profile: Ramp{Start: 6, End: 2, Duration: time.Second}, want: 6},
		{profile: Burst{High: 8, Low: 0, HighFor: time.Second, LowFor: time.Second}, want: 8},
	}
	for _, tt := range tests {
		if got := tt.profile.Peak(); got != tt.want {
			t.Errorf("%+v.Peak() = %d, want %d", tt.profile, got, tt.want)
		}
	}
}

func TestProfileValidate(t *testing.T) {
	tests := []struct {
		name    string
		profile Profile
		wantErr string
	}{
		{name: "constant ok", profile: Constant{Concurrency: 1}},
		{name: "constant zero", profile: Constant{}, wantErr: "concurrency 0"},
		{name: "ramp ok", profile: Ramp{Start: 0, End: 1, Duration: time.Second}},
		{name: "ramp negative start", profile: Ramp{Start: -1, End: 1, Duration: time.Second}, wantErr: "start concurrency -1"},
		{name: "ramp zero end", profile: Ramp{Start: 1, End: 0, Duration: time.Second}, wantErr: "concurrency 0"},
		{name: "ramp zero duration", profile: Ramp{Start: 1, End: 2}, wantErr: "ramp duration 0s"},
		{name: "burst ok with idle", profile: Burst{High: 1, HighFor: time.Second, LowFor: time.Second}},
		{name: "burst zero high", profile: Burst{HighFor: time.Second, LowFor: time.Second}, wantErr: "burst concurrency 0"},
		{name: "burst negative low", profile: Burst{High: 1, Low: -1, HighFor: time.Second, LowFor: time.Second}, wantErr: "concurrency -1"},
		{
			name:    "burst idle above high",
			profile: Burst{High: 1, Low: 2, HighFor: time.Second, LowFor: time.Second},
			wantErr: "burst idle concurrency 2: must not exceed burst concurrency 1",
		},
		{name: "burst zero length", profile: Burst{High: 1, LowFor: time.Second}, wantErr: "burst length 0s"},
		{name: "burst zero idle", profile: Burst{High: 1, HighFor: time.Second}, wantErr: "burst idle 0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.profile.Validate()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Validate() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// fakeClock is a manual clock. Its tickers fire only when the test calls
// fire, so tests never sleep.
type fakeClock struct {
	mu    sync.Mutex
	t     time.Time
	ticks map[time.Duration]chan time.Time
}

func newFakeClock(tickers ...time.Duration) *fakeClock {
	c := &fakeClock{t: time.Unix(0, 0), ticks: map[time.Duration]chan time.Time{}}
	for _, d := range tickers {
		c.ticks[d] = make(chan time.Time)
	}
	return c
}

func (c *fakeClock) clock() clock {
	return clock{
		now: c.now,
		// A ticker the test did not create is a nil channel, which never fires.
		tick: func(d time.Duration) (<-chan time.Time, func()) { return c.ticks[d], func() {} },
	}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fireSchedule ticks the schedule twice. The second send blocks until the
// driver has finished handling the first, so the new target is in effect
// when it returns.
func (c *fakeClock) fireSchedule() {
	ch := c.ticks[scheduleTick]
	ch <- c.now()
	ch <- c.now()
}

// gatedSender holds every request until the test releases it.
type gatedSender struct {
	started chan struct{}
	release chan struct{}
}

func newGatedSender() *gatedSender {
	return &gatedSender{started: make(chan struct{}, 100), release: make(chan struct{})}
}

func (g *gatedSender) Send(context.Context) Sample {
	g.started <- struct{}{}
	<-g.release
	return Sample{TTFT: 10 * time.Millisecond, Latency: 20 * time.Millisecond, OutputTokens: 1}
}

func (g *gatedSender) waitStarts(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-g.started:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %d requests to start", n)
		}
	}
}

func (g *gatedSender) releaseN(n int) {
	for range n {
		g.release <- struct{}{}
	}
}

func (g *gatedSender) assertNoExtraStarts(t *testing.T) {
	t.Helper()
	if n := len(g.started); n != 0 {
		t.Fatalf("%d requests started that the profile did not allow", n)
	}
}

type runResult struct {
	report Report
	err    error
}

func startRun(ctx context.Context, o Options) <-chan runResult {
	out := make(chan runResult, 1)
	go func() {
		r, err := Run(ctx, o)
		out <- runResult{r, err}
	}()
	return out
}

func TestDriveBurstLetsInFlightFinish(t *testing.T) {
	fc := newFakeClock(scheduleTick)
	g := newGatedSender()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, Options{
		Sender:   g,
		Profile:  Burst{High: 3, HighFor: time.Second, Low: 0, LowFor: time.Second},
		Duration: time.Hour,
		clock:    fc.clock(),
	})

	g.waitStarts(t, 3)

	// Drop to idle while three requests are running: they must complete,
	// and no worker may start another one.
	fc.advance(1500 * time.Millisecond)
	fc.fireSchedule()
	g.releaseN(3)
	fc.fireSchedule()
	g.assertNoExtraStarts(t)

	// The next burst starts three requests again.
	fc.advance(time.Second)
	fc.fireSchedule()
	g.waitStarts(t, 3)
	g.assertNoExtraStarts(t)

	cancel()
	g.releaseN(3)
	res := <-done
	if res.err != nil {
		t.Fatalf("Run() error = %v", res.err)
	}
	if r := res.report; r.Requests != 6 || r.OK != 6 || r.Profile != ProfileBurst {
		t.Errorf("report = %d requests, %d ok, profile %q; want 6, 6, burst", r.Requests, r.OK, r.Profile)
	}
}

func TestDriveRampAddsWorkers(t *testing.T) {
	fc := newFakeClock(scheduleTick)
	g := newGatedSender()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, Options{
		Sender:   g,
		Profile:  Ramp{Start: 1, End: 3, Duration: time.Second},
		Duration: time.Hour,
		clock:    fc.clock(),
	})

	g.waitStarts(t, 1)
	fc.fireSchedule()
	g.assertNoExtraStarts(t)

	fc.advance(500 * time.Millisecond)
	fc.fireSchedule()
	g.waitStarts(t, 1)
	g.assertNoExtraStarts(t)

	fc.advance(time.Second)
	fc.fireSchedule()
	g.waitStarts(t, 1)
	g.assertNoExtraStarts(t)

	cancel()
	g.releaseN(3)
	res := <-done
	if res.err != nil {
		t.Fatalf("Run() error = %v", res.err)
	}
	if r := res.report; r.Requests != 3 || r.Failed != 0 || r.Profile != ProfileRamp {
		t.Errorf("report = %d requests, %d failed, profile %q; want 3, 0, ramp", r.Requests, r.Failed, r.Profile)
	}
}

func TestDriveRequestBudgetEndsIdleRun(t *testing.T) {
	fc := newFakeClock(scheduleTick)
	g := newGatedSender()
	done := startRun(context.Background(), Options{
		Sender:   g,
		Profile:  Burst{High: 2, HighFor: time.Second, Low: 0, LowFor: time.Hour},
		Requests: 2,
		clock:    fc.clock(),
	})

	g.waitStarts(t, 2)
	fc.advance(2 * time.Second)
	fc.fireSchedule()
	// The next burst is an hour away, but the spent budget ends the run now.
	g.releaseN(2)
	res := <-done
	if res.err != nil {
		t.Fatalf("Run() error = %v", res.err)
	}
	if res.report.Requests != 2 {
		t.Errorf("requests = %d, want 2", res.report.Requests)
	}
}

func TestReportInterval(t *testing.T) {
	const interval = 5 * time.Second
	fc := newFakeClock(scheduleTick, interval)
	g := newGatedSender()
	intervals := make(chan Interval, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, Options{
		Sender:         g,
		Profile:        Constant{Concurrency: 2},
		Duration:       time.Hour,
		ReportInterval: interval,
		OnInterval:     func(iv Interval) { intervals <- iv },
		clock:          fc.clock(),
	})

	g.waitStarts(t, 2)
	g.releaseN(2)
	// Workers start their next request only after recording the last one.
	g.waitStarts(t, 2)

	fc.advance(interval)
	fc.ticks[interval] <- fc.now()
	iv := <-intervals
	want := Interval{Elapsed: interval, Concurrency: 2, InFlight: 2, Completed: 2, TTFTP95: 0.01}
	if iv != want {
		t.Errorf("interval = %+v, want %+v", iv, want)
	}

	fc.advance(interval)
	fc.ticks[interval] <- fc.now()
	if iv := <-intervals; iv.Completed != 0 || iv.TTFTP95 != 0 {
		t.Errorf("second interval = %+v, want nothing completed", iv)
	}

	cancel()
	g.releaseN(2)
	if res := <-done; res.err != nil || res.report.Requests != 4 {
		t.Errorf("Run() = %d requests, error %v; want 4 requests", res.report.Requests, res.err)
	}
}
