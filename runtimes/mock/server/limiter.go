package server

import (
	"context"
	"slices"
	"sync"
)

// limiter admits up to max concurrent requests and queues the rest in FIFO
// order, mirroring how vLLM's scheduler holds requests as "waiting" until it
// can run them. A max of zero admits everything.
type limiter struct {
	max int
	// onChange is called with the new running and waiting counts while the
	// lock is held, so observers never see a torn pair.
	onChange func(running, waiting int)

	mu      sync.Mutex
	running int
	queue   []chan struct{}
}

func newLimiter(maxConcurrent int, onChange func(running, waiting int)) *limiter {
	if onChange == nil {
		onChange = func(int, int) {}
	}
	return &limiter{max: maxConcurrent, onChange: onChange}
}

// acquire blocks until the caller may run or ctx is done. On success the
// caller must call release exactly once.
func (l *limiter) acquire(ctx context.Context) error {
	l.mu.Lock()
	if l.max == 0 || (l.running < l.max && len(l.queue) == 0) {
		l.running++
		l.onChange(l.running, len(l.queue))
		l.mu.Unlock()
		return nil
	}
	ready := make(chan struct{})
	l.queue = append(l.queue, ready)
	l.onChange(l.running, len(l.queue))
	l.mu.Unlock()

	select {
	case <-ready:
		return nil
	case <-ctx.Done():
	}

	l.mu.Lock()
	if i := slices.Index(l.queue, ready); i >= 0 {
		l.queue = slices.Delete(l.queue, i, i+1)
		l.onChange(l.running, len(l.queue))
		l.mu.Unlock()
		return ctx.Err()
	}
	l.mu.Unlock()
	// release handed us a slot at the same moment ctx was cancelled; pass it on.
	l.release()
	return ctx.Err()
}

// release frees a slot, handing it straight to the oldest waiter if any.
func (l *limiter) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.queue) > 0 {
		next := l.queue[0]
		l.queue = l.queue[1:]
		close(next)
	} else {
		l.running--
	}
	l.onChange(l.running, len(l.queue))
}
