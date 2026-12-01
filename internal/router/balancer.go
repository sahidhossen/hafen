package router

import "sync"

// Balancer spreads requests over the endpoints of a pool, sending each one to
// the endpoint with the fewest requests in flight on this router replica.
type Balancer struct {
	mu       sync.Mutex
	inFlight map[string]int
	next     map[string]int
}

// NewBalancer returns an empty Balancer.
func NewBalancer() *Balancer {
	return &Balancer{inFlight: map[string]int{}, next: map[string]int{}}
}

// Acquire picks an endpoint from addrs, which must not be empty, and counts a
// request against it until release is called. pool names the set of
// endpoints, so ties rotate per model version rather than globally.
func (b *Balancer) Acquire(pool string, addrs []string) (addr string, release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := b.next[pool]
	i := pickLeastLoaded(addrs, func(a string) int { return b.inFlight[a] }, start)
	b.next[pool] = (i + 1) % len(addrs)
	addr = addrs[i]
	b.inFlight[addr]++

	var once sync.Once
	return addr, func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.inFlight[addr]--; b.inFlight[addr] <= 0 {
				delete(b.inFlight, addr)
			}
		})
	}
}

// InFlight returns the number of requests in flight to addr.
func (b *Balancer) InFlight(addr string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inFlight[addr]
}

// pickLeastLoaded returns the index of the address with the lowest load.
// Scanning starts at start, so among equally loaded addresses the first one
// at or after start wins, which gives round-robin when start advances.
func pickLeastLoaded(addrs []string, load func(string) int, start int) int {
	n := len(addrs)
	start %= n
	best, bestLoad := start, load(addrs[start])
	for k := 1; k < n; k++ {
		i := (start + k) % n
		if l := load(addrs[i]); l < bestLoad {
			best, bestLoad = i, l
		}
	}
	return best
}
