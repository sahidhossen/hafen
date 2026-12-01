package server

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"
)

type loadRecorder struct {
	mu               sync.Mutex
	running, waiting int
}

func (r *loadRecorder) set(running, waiting int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running, r.waiting = running, waiting
}

func (r *loadRecorder) get() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running, r.waiting
}

func (r *loadRecorder) waitFor(t *testing.T, running, waiting int) {
	t.Helper()
	eventually(t, func() bool {
		gotR, gotW := r.get()
		return gotR == running && gotW == waiting
	}, "running=%d waiting=%d", running, waiting)
}

func TestLimiterUnlimited(t *testing.T) {
	rec := &loadRecorder{}
	l := newLimiter(0, rec.set)
	for range 5 {
		if err := l.acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	rec.waitFor(t, 5, 0)
	for range 5 {
		l.release()
	}
	rec.waitFor(t, 0, 0)
}

func TestLimiterFIFO(t *testing.T) {
	rec := &loadRecorder{}
	l := newLimiter(1, rec.set)
	if err := l.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	order := make(chan int, 3)
	for i := 1; i <= 3; i++ {
		go func() {
			if err := l.acquire(context.Background()); err != nil {
				t.Errorf("acquire %d: %v", i, err)
				return
			}
			order <- i
		}()
		// Queue the waiters one at a time so their arrival order is known.
		rec.waitFor(t, 1, i)
	}

	for want := 1; want <= 3; want++ {
		l.release()
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("waiter %d ran, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("waiter %d never ran", want)
		}
		rec.waitFor(t, 1, 3-want)
	}
	l.release()
	rec.waitFor(t, 0, 0)
}

func TestLimiterCancelWhileWaiting(t *testing.T) {
	rec := &loadRecorder{}
	l := newLimiter(1, rec.set)
	if err := l.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- l.acquire(ctx) }()
	rec.waitFor(t, 1, 1)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	rec.waitFor(t, 1, 0)

	l.release()
	rec.waitFor(t, 0, 0)
	// The cancelled waiter must not have kept a slot.
	if err := l.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec.waitFor(t, 1, 0)
}

// TestLimiterCancelRacesHandoff stresses the case where release hands a slot
// to a waiter whose context is cancelled at the same moment. Leaked or double
// counted slots show up as a non-zero count or a wrong capacity afterwards.
func TestLimiterCancelRacesHandoff(t *testing.T) {
	const maxSlots, workers = 2, 200
	rec := &loadRecorder{}
	l := newLimiter(maxSlots, rec.set)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			// Timeouts in the same range as hold times make cancellation land
			// both before and during a handoff.
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.IntN(200))*time.Microsecond)
			defer cancel()
			if err := l.acquire(ctx); err != nil {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("acquire: %v", err)
				}
				return
			}
			time.Sleep(time.Duration(rand.IntN(50)) * time.Microsecond)
			l.release()
		})
	}
	wg.Wait()

	l.mu.Lock()
	running, waiting := l.running, len(l.queue)
	l.mu.Unlock()
	if running != 0 || waiting != 0 {
		t.Fatalf("after stress: running=%d waiting=%d, want 0 and 0", running, waiting)
	}
	if r, w := rec.get(); r != 0 || w != 0 {
		t.Fatalf("observer after stress: running=%d waiting=%d, want 0 and 0", r, w)
	}

	for i := range maxSlots {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := l.acquire(ctx)
		cancel()
		if err != nil {
			t.Fatalf("acquire %d of %d after stress: %v", i+1, maxSlots, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire beyond capacity: got %v, want it to block until the deadline", err)
	}
	rec.waitFor(t, maxSlots, 0)
}

func eventually(t *testing.T, cond func() bool, format string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within 5s: "+format, args...)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
