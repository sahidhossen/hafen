package router

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"
)

// holds tracks the requests waiting for a model to get a ready endpoint and
// wakes them when its endpoints may have changed.
type holds struct {
	max int

	mu     sync.Mutex
	models map[types.NamespacedName]*heldModel
}

type heldModel struct {
	waiters int
	// wake is closed and replaced on every endpoint change, which wakes all
	// current waiters at once.
	wake chan struct{}
}

func newHolds(maxPerModel int) *holds {
	return &holds{max: maxPerModel, models: map[types.NamespacedName]*heldModel{}}
}

// enter registers a waiter for m. It returns false when m already has the
// maximum number of waiters.
func (h *holds) enter(m types.NamespacedName) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.models[m]
	if !ok {
		e = &heldModel{wake: make(chan struct{})}
		h.models[m] = e
	}
	if e.waiters >= h.max {
		return false
	}
	e.waiters++
	return true
}

// leave removes a waiter that enter registered.
func (h *holds) leave(m types.NamespacedName) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.models[m]
	if !ok {
		return
	}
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
