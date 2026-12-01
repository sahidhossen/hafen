package loadtest

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSender returns successful samples, optionally after a delay, and
// records the peak number of concurrent calls.
type fakeSender struct {
	delay    time.Duration
	inFlight atomic.Int64
	peak     atomic.Int64
	started  chan struct{}
}

func (f *fakeSender) Send(ctx context.Context) Sample {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return Sample{Err: ctx.Err()}
	}
	return Sample{TTFT: f.delay, Latency: f.delay, OutputTokens: 2}
}

func TestRunValidation(t *testing.T) {
	one := Constant{Concurrency: 1}
	tests := []struct {
		name    string
		opts    Options
		wantErr string
	}{
		{name: "no limits", opts: Options{Sender: &fakeSender{}, Profile: Constant{Concurrency: 1}}, wantErr: "at least one"},
		{name: "no sender", opts: Options{Profile: Constant{Concurrency: 1}, Requests: 1}, wantErr: "sender"},
		{name: "no profile", opts: Options{Sender: &fakeSender{}, Requests: 1}, wantErr: "profile"},
		{name: "negative requests", opts: Options{Sender: &fakeSender{}, Profile: one, Requests: -1}, wantErr: "requests -1"},
		{name: "negative duration", opts: Options{Sender: &fakeSender{}, Profile: one, Duration: -time.Second}, wantErr: "duration -1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Run(context.Background(), tt.opts)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Run() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestRunRequestBudget(t *testing.T) {
	tests := []struct {
		name        string
		requests    int
		concurrency int
		wantPeak    int64
	}{
		{name: "one worker", requests: 5, concurrency: 1, wantPeak: 1},
		{name: "more workers than requests", requests: 3, concurrency: 10, wantPeak: 3},
		{name: "many requests", requests: 200, concurrency: 8, wantPeak: 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeSender{delay: time.Millisecond}
			r, err := Run(context.Background(), Options{
				Sender:   f,
				Profile:  Constant{Concurrency: tt.concurrency},
				Requests: tt.requests,
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if r.Requests != tt.requests || r.OK != tt.requests {
				t.Errorf("requests = %d (ok %d), want %d", r.Requests, r.OK, tt.requests)
			}
			if r.OutputTokens != 2*tt.requests {
				t.Errorf("output tokens = %d, want %d", r.OutputTokens, 2*tt.requests)
			}
			if p := f.peak.Load(); p > tt.wantPeak {
				t.Errorf("peak concurrency = %d, must not exceed %d", p, tt.wantPeak)
			}
			if r.Interrupted {
				t.Error("run was not interrupted")
			}
		})
	}
}

func TestRunDuration(t *testing.T) {
	const d = 50 * time.Millisecond
	r, err := Run(context.Background(), Options{
		Sender:   &fakeSender{delay: 5 * time.Millisecond},
		Profile:  Constant{Concurrency: 2},
		Duration: d,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if r.Requests == 0 || r.Failed != 0 {
		t.Errorf("requests = %d, failed = %d; want some requests and no failures", r.Requests, r.Failed)
	}
	if r.DurationSeconds < d.Seconds() {
		t.Errorf("duration = %vs, want at least %v", r.DurationSeconds, d)
	}
	if r.SendDurationSeconds > r.DurationSeconds {
		t.Errorf("send duration = %vs, must not exceed duration %vs", r.SendDurationSeconds, r.DurationSeconds)
	}
	if r.Interrupted {
		t.Error("reaching the duration is not an interruption")
	}
}

func TestRunStopsAtFirstLimit(t *testing.T) {
	r, err := Run(context.Background(), Options{
		Sender:   &fakeSender{},
		Profile:  Constant{Concurrency: 4},
		Requests: 10,
		Duration: time.Hour,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if r.Requests != 10 {
		t.Errorf("requests = %d, want 10", r.Requests)
	}
}

func TestRunCancelWaitsForInFlight(t *testing.T) {
	const delay = 50 * time.Millisecond
	f := &fakeSender{delay: delay, started: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-f.started
		cancel()
	}()

	r, err := Run(ctx, Options{Sender: f, Profile: Constant{Concurrency: 3}, Duration: time.Hour})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !r.Interrupted {
		t.Error("Interrupted = false, want true")
	}
	if r.Requests == 0 || r.Failed != 0 {
		t.Errorf("requests = %d, failed = %d; in-flight requests must finish, not fail", r.Requests, r.Failed)
	}
	if r.LatencySeconds.P50 < delay.Seconds() {
		t.Errorf("latency p50 = %v, want at least %v", r.LatencySeconds.P50, delay)
	}
}
