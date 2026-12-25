package router

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"
)

// holds tracks the requests waiting for a model to get a ready endpoint and
// wakes them when its endpoints may have changed.
type holds struct {
	maxPerModel int
	maxBytes    int64

	mu     sync.Mutex
	bytes  int64
	models map[types.NamespacedName]*heldModel
}

type heldModel struct {
	waiters int
	// wake is closed and replaced on every endpoint change, which wakes all
	// current waiters at once.
	wake chan struct{}
}

func newHolds(maxPerModel int, maxBytes int64) *holds {
	return &holds{maxPerModel: maxPerModel, maxBytes: maxBytes, models: map[types.NamespacedName]*heldModel{}}
}

// enter registers a waiter for m with a body of size bytes. It returns
// errTooManyPending when m has the maximum number of waiters, and
// errHeldBytesFull when the body does not fit next to those held for all
// models.
func (h *holds) enter(m types.NamespacedName, size int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.models[m]
	if ok && e.waiters >= h.maxPerModel {
		return errTooManyPending
	}
	if size > h.maxBytes-h.bytes {
		return errHeldBytesFull
	}
	if !ok {
		e = &heldModel{wake: make(chan struct{})}
		h.models[m] = e
	}
	e.waiters++
	h.bytes += size
	return nil
}

// leave removes a waiter that enter registered with the same size.
func (h *holds) leave(m types.NamespacedName, size int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.models[m]
	if !ok {
		return
	}
	h.bytes -= size
	if e.waiters--; e.waiters <= 0 {
		delete(h.models, m)
	}
}

// wakeup returns the channel that is closed on the next change to m. A waiter
// must take it before it reads the endpoints, so a change between the read
// and the wait is not lost.
func (h *holds) wakeup(m types.NamespacedName) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.models[m]; ok {
		return e.wake
	}
	return nil
}

// notify wakes every waiter of m.
func (h *holds) notify(m types.NamespacedName) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.models[m]; ok {
		close(e.wake)
		e.wake = make(chan struct{})
	}
}

// pending returns the number of waiters of m.
func (h *holds) pending(m types.NamespacedName) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.models[m]; ok {
		return e.waiters
	}
	return 0
}
