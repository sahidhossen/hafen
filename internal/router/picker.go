package router

import (
	"math/rand/v2"
	"sync"
)

// VersionCanary is the version a model has while a rollout is in progress.
const VersionCanary = "canary"

// WeightedPicker returns a VersionPicker that follows the model's
// status.traffic: it picks the canary with probability canaryWeight/100 and
// the stable version otherwise. A nil src uses the global source of
// math/rand/v2; tests pass a seeded one.
func WeightedPicker(src rand.Source) VersionPicker {
	intN := rand.IntN
	if src != nil {
		var mu sync.Mutex
		r := rand.New(src)
		// A rand.Rand is not safe for concurrent use, and the picker runs
		// on every request goroutine.
		intN = func(n int) int {
			mu.Lock()
			defer mu.Unlock()
			return r.IntN(n)
		}
	}
	return func(m Model) string {
		if w := m.Traffic.CanaryWeight; w > 0 && intN(100) < int(w) {
			return VersionCanary
		}
		return VersionStable
	}
}

// fallbackVersion returns the version to try when version has no ready
// endpoint. The canary is only a fallback while it has traffic weight, so a
// canary that was rolled back or not yet admitted never receives requests.
func fallbackVersion(m Model, version string) (string, bool) {
	switch version {
	case VersionCanary:
		return VersionStable, true
	case VersionStable:
		if m.Traffic.CanaryWeight > 0 {
			return VersionCanary, true
		}
	}
	return "", false
}
