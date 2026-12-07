// Package loadtest measures an OpenAI-compatible endpoint under load: time
// to first token, latency, output tokens per second and error rate.
package loadtest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// scheduleTick is how often the runner re-reads the profile's target
// concurrency. It bounds how late a ramp step or burst edge takes effect.
const scheduleTick = 50 * time.Millisecond

// Sender sends one request and reports how it went.
type Sender interface {
	Send(ctx context.Context) Sample
}

// Interval summarizes the requests that completed during one reporting
// interval of a run.
type Interval struct {
	// Elapsed is the time since the run started, at the end of the interval.
	Elapsed time.Duration
	// Concurrency is the profile's target at the end of the interval.
	Concurrency int
	// InFlight is the number of requests running at the end of the interval.
	InFlight int
	// Completed and Failed count requests that finished in the interval.
	Completed int
	Failed    int
	// TTFTP95 is the p95 time to first token of the successful ones, in
	// seconds, or zero when none succeeded.
	TTFTP95 float64
}

// Options configure a run. At least one of Requests and Duration must be
// set; the run stops at whichever limit is reached first.
type Options struct {
	Sender  Sender
	Profile Profile
	// Requests is the total number of requests to send. Zero means no limit.
	Requests int
	// Duration is how long to keep sending. Zero means no limit.
	Duration time.Duration
	// ReportInterval, when positive, makes the run call OnInterval once per
	// interval while it sends.
	ReportInterval time.Duration
	OnInterval     func(Interval)

	// clock replaces real time in tests; the zero value uses real time.
	clock clock
}

func (o Options) validate() error {
	var errs []error
	if o.Sender == nil {
		errs = append(errs, errors.New("sender: must be set"))
	}
	if o.Profile == nil {
		errs = append(errs, errors.New("profile: must be set"))
	} else if err := o.Profile.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("%s profile: %w", o.Profile.Name(), err))
	}
	if o.Requests < 0 {
		errs = append(errs, fmt.Errorf("requests %d: must not be negative", o.Requests))
	}
	if o.Duration < 0 {
		errs = append(errs, fmt.Errorf("duration %v: must not be negative", o.Duration))
	}
	if o.Requests == 0 && o.Duration == 0 {
		errs = append(errs, errors.New("requests or duration: at least one must be set"))
	}
	if o.ReportInterval < 0 {
		errs = append(errs, fmt.Errorf("report interval %v: must not be negative", o.ReportInterval))
	}
	return errors.Join(errs...)
}

// clock is the time source of a run.
type clock struct {
	now  func() time.Time
	tick func(d time.Duration) (<-chan time.Time, func())
}

func (c clock) orReal() clock {
	if c.now == nil {
		c.now = time.Now
	}
	if c.tick == nil {
		c.tick = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		}
	}
	return c
}

// Run sends requests following o.Profile until the request count or
// duration is reached or ctx is cancelled, then waits for requests in flight
// and summarizes them. Cancelling ctx stops new requests but lets running
// ones finish, so an interrupted run still reports complete samples.
func Run(ctx context.Context, o Options) (Report, error) {
	if err := o.validate(); err != nil {
		return Report{}, fmt.Errorf("invalid options: %w", err)
	}
	clk := o.clock.orReal()

	stop := ctx
	if o.Duration > 0 {
		var cancel context.CancelFunc
		stop, cancel = context.WithTimeout(ctx, o.Duration)
		defer cancel()
	}
	requestCtx := context.WithoutCancel(ctx)

	var (
		mu        sync.Mutex
		samples   []Sample
		issued    atomic.Int64
		inFlight  atomic.Int64
		lastStart time.Duration
	)
	start := clk.now()
	issue := func() bool {
		if stop.Err() != nil {
			return false
		}
		if o.Requests > 0 && issued.Add(1) > int64(o.Requests) {
			return false
		}
		sent := clk.now().Sub(start)
		mu.Lock()
		lastStart = max(lastStart, sent)
		mu.Unlock()
		inFlight.Add(1)
		s := o.Sender.Send(requestCtx)
		inFlight.Add(-1)
		mu.Lock()
		samples = append(samples, s)
		mu.Unlock()
		// Ending as soon as the budget is spent matters for profiles with an
		// idle phase, whose workers would otherwise wait for the next burst.
		return o.Requests == 0 || issued.Load() < int64(o.Requests)
	}

	reportDone := make(chan struct{})
	var reporter sync.WaitGroup
	reported := 0
	var lastReported time.Duration
	if o.ReportInterval > 0 && o.OnInterval != nil {
		ticks, stopTicks := clk.tick(o.ReportInterval)
		reporter.Go(func() {
			defer stopTicks()
			for {
				select {
				case <-reportDone:
					return
				case <-ticks:
					elapsed := clk.now().Sub(start)
					mu.Lock()
					recent := samples[reported:]
					reported = len(samples)
					iv := summarizeInterval(recent)
					mu.Unlock()
					lastReported = elapsed
					iv.Elapsed = elapsed
					iv.Concurrency = o.Profile.Target(elapsed)
					iv.InFlight = int(inFlight.Load())
					o.OnInterval(iv)
				}
			}
		})
	}

	drive(stop, o.Profile, clk, issue)
	close(reportDone)
	reporter.Wait()
	if o.ReportInterval > 0 && o.OnInterval != nil {
		elapsed := clk.now().Sub(start)
		if elapsed > lastReported {
			mu.Lock()
			iv := summarizeInterval(samples[reported:])
			mu.Unlock()
			iv.Elapsed = elapsed
			iv.Concurrency = o.Profile.Target(elapsed)
			o.OnInterval(iv)
		}
	}

	r := Summarize(samples, clk.now().Sub(start))
	r.Profile = o.Profile.Name()
	r.SendDurationSeconds = lastStart.Seconds()
	r.Interrupted = ctx.Err() != nil
	return r, nil
}

// drive runs one worker per unit of the profile's peak concurrency. Worker
// i sends requests back to back while the target is above i and waits
// otherwise, so a lower target lets running requests finish. It returns once
// issue reports the run is over, or ctx is done, and every worker has
// stopped.
func drive(ctx context.Context, p Profile, clk clock, issue func() bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu      sync.Mutex
		target  = p.Target(0)
		stopped bool
	)
	cond := sync.NewCond(&mu)
	start := clk.now()
	ticks, stopTicks := clk.tick(scheduleTick)

	var controller sync.WaitGroup
	controller.Go(func() {
		defer stopTicks()
		for {
			select {
			case <-ctx.Done():
				mu.Lock()
				stopped = true
				mu.Unlock()
				cond.Broadcast()
				return
			case <-ticks:
				n := p.Target(clk.now().Sub(start))
				mu.Lock()
				target = n
				mu.Unlock()
				cond.Broadcast()
			}
		}
	})

	var workers sync.WaitGroup
	for i := range p.Peak() {
		workers.Go(func() {
			// Any worker that stops ends the run, which wakes idle workers.
			defer cancel()
			for {
				mu.Lock()
				for !stopped && i >= target {
					cond.Wait()
				}
				done := stopped
				mu.Unlock()
				if done || !issue() {
					return
				}
			}
		})
	}
	workers.Wait()
	cancel()
	controller.Wait()
}

func summarizeInterval(samples []Sample) Interval {
	var iv Interval
	ttft := make([]float64, 0, len(samples))
	for _, s := range samples {
		iv.Completed++
		if s.Err != nil {
			iv.Failed++
			continue
		}
		ttft = append(ttft, s.TTFT.Seconds())
	}
	iv.TTFTP95 = distribution(ttft).P95
	return iv
}
