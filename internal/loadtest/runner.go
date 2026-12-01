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

// Sender sends one request and reports how it went.
type Sender interface {
	Send(ctx context.Context) Sample
}

// Profile decides when requests start. Run calls issue to send one request;
// issue blocks until that request finishes and returns false once no more
// requests should be sent. Run must return only after every issue call it
// started has returned.
type Profile interface {
	Run(ctx context.Context, issue func() bool)
}

// ClosedLoop keeps Concurrency requests in flight: each worker sends its
// next request as soon as the previous one finishes.
type ClosedLoop struct {
	Concurrency int
}

// Run starts the workers and waits for them to stop.
func (p ClosedLoop) Run(ctx context.Context, issue func() bool) {
	var wg sync.WaitGroup
	for range max(p.Concurrency, 1) {
		wg.Go(func() {
			for ctx.Err() == nil {
				if !issue() {
					return
				}
			}
		})
	}
	wg.Wait()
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
}

func (o Options) validate() error {
	var errs []error
	if o.Sender == nil {
		errs = append(errs, errors.New("sender: must be set"))
	}
	if o.Profile == nil {
		errs = append(errs, errors.New("profile: must be set"))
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
	return errors.Join(errs...)
}

// Run sends requests until the request count or duration is reached or ctx
// is cancelled, then waits for requests in flight and summarizes them.
// Cancelling ctx stops new requests but lets running ones finish, so an
// interrupted run still reports complete samples.
func Run(ctx context.Context, o Options) (Report, error) {
	if err := o.validate(); err != nil {
		return Report{}, fmt.Errorf("invalid options: %w", err)
	}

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
		lastStart time.Duration
	)
	start := time.Now()
	issue := func() bool {
		if stop.Err() != nil {
			return false
		}
		if o.Requests > 0 && issued.Add(1) > int64(o.Requests) {
			return false
		}
		sent := time.Since(start)
		mu.Lock()
		lastStart = max(lastStart, sent)
		mu.Unlock()
		s := o.Sender.Send(requestCtx)
		mu.Lock()
		samples = append(samples, s)
		mu.Unlock()
		return true
	}

	o.Profile.Run(stop, issue)
	r := Summarize(samples, time.Since(start))
	r.SendDurationSeconds = lastStart.Seconds()
	r.Interrupted = ctx.Err() != nil
	return r, nil
}
