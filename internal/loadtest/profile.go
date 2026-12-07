package loadtest

import (
	"errors"
	"fmt"
	"time"
)

// Profile names, as reported in Report.Profile.
const (
	ProfileConstant = "constant"
	ProfileRamp     = "ramp"
	ProfileBurst    = "burst"
)

// Profile sets how many requests are kept in flight at each moment of a
// run. It is a pure function of elapsed time, so schedules are tested
// without a clock. When the target drops, requests in flight finish and the
// workers above the target wait; nothing is cancelled.
type Profile interface {
	// Name identifies the profile in reports.
	Name() string
	// Target is the number of requests to keep in flight at elapsed.
	Target(elapsed time.Duration) int
	// Peak is the highest Target ever returns; it sizes the worker pool.
	Peak() int
	// Validate reports invalid settings.
	Validate() error
}

// Constant keeps Concurrency requests in flight for the whole run: each
// worker sends its next request as soon as the previous one finishes.
type Constant struct {
	Concurrency int
}

// Name returns "constant".
func (Constant) Name() string { return ProfileConstant }

// Target returns the fixed concurrency.
func (p Constant) Target(time.Duration) int { return p.Concurrency }

// Peak returns the fixed concurrency.
func (p Constant) Peak() int { return p.Concurrency }

// Validate checks that at least one request is kept in flight.
func (p Constant) Validate() error {
	if p.Concurrency < 1 {
		return fmt.Errorf("concurrency %d: must be at least 1", p.Concurrency)
	}
	return nil
}

// Ramp changes concurrency linearly from Start to End over Duration, then
// holds End until the run ends.
type Ramp struct {
	Start    int
	End      int
	Duration time.Duration
}

// Name returns "ramp".
func (Ramp) Name() string { return ProfileRamp }

// Target interpolates between Start and End, rounding toward Start so
// End is reached exactly at Duration.
func (p Ramp) Target(elapsed time.Duration) int {
	if p.Duration <= 0 || elapsed >= p.Duration {
		return p.End
	}
	if elapsed <= 0 {
		return p.Start
	}
	step := int(int64(p.End-p.Start) * int64(elapsed) / int64(p.Duration))
	return p.Start + step
}

// Peak returns the larger of Start and End.
func (p Ramp) Peak() int { return max(p.Start, p.End) }

// Validate checks the ramp bounds and duration.
func (p Ramp) Validate() error {
	var errs []error
	if p.Start < 0 {
		errs = append(errs, fmt.Errorf("start concurrency %d: must not be negative", p.Start))
	}
	if p.End < 1 {
		errs = append(errs, fmt.Errorf("concurrency %d: must be at least 1", p.End))
	}
	if p.Duration <= 0 {
		errs = append(errs, fmt.Errorf("ramp duration %v: must be positive", p.Duration))
	}
	return errors.Join(errs...)
}

// Burst alternates High requests in flight for HighFor with Low for LowFor,
// starting with the burst. Low may be zero, leaving the server idle so it
// can scale to zero between bursts.
type Burst struct {
	High    int
	HighFor time.Duration
	Low     int
	LowFor  time.Duration
}

// Name returns "burst".
func (Burst) Name() string { return ProfileBurst }

// Target returns High during a burst and Low between bursts.
func (p Burst) Target(elapsed time.Duration) int {
	period := p.HighFor + p.LowFor
	if period <= 0 || elapsed < 0 {
		return p.High
	}
	if elapsed%period < p.HighFor {
		return p.High
	}
	return p.Low
}

// Peak returns the larger of High and Low.
func (p Burst) Peak() int { return max(p.High, p.Low) }

// Validate checks the levels and phase lengths.
func (p Burst) Validate() error {
	var errs []error
	if p.High < 1 {
		errs = append(errs, fmt.Errorf("burst concurrency %d: must be at least 1", p.High))
	}
	if p.Low < 0 {
		errs = append(errs, fmt.Errorf("concurrency %d: must not be negative", p.Low))
	}
	if p.Low > p.High {
		errs = append(errs, fmt.Errorf("burst idle concurrency %d: must not exceed burst concurrency %d", p.Low, p.High))
	}
	if p.HighFor <= 0 {
		errs = append(errs, fmt.Errorf("burst length %v: must be positive", p.HighFor))
	}
	if p.LowFor <= 0 {
		errs = append(errs, fmt.Errorf("burst idle %v: must be positive", p.LowFor))
	}
	return errors.Join(errs...)
}
