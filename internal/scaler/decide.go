/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package scaler

import (
	"fmt"
	"time"
)

// Reason says why a Decision was made.
type Reason string

const (
	// ReasonScaleUp means demand needs more pods; it applies at once.
	ReasonScaleUp Reason = "ScaleUp"
	// ReasonScaleDown means demand stayed lower for the scale down delay, so
	// one pod is removed.
	ReasonScaleDown Reason = "ScaleDown"
	// ReasonScaleToZero means there was no traffic for ScaleToZeroAfter.
	ReasonScaleToZero Reason = "ScaleToZero"
	// ReasonScaleFromZero means the router holds requests while no pod exists.
	ReasonScaleFromZero Reason = "ScaleFromZero"
	// ReasonClamp means the current replica count is outside the policy range.
	ReasonClamp Reason = "Clamp"
	// ReasonHold means the replica count stays as it is.
	ReasonHold Reason = "Hold"
)

// State is what Decide needs to remember between ticks. The caller stores it,
// for example in the ModelDeployment status, and passes it back unchanged.
type State struct {
	// LastTrafficTime is when traffic was last seen. Zero means never, and
	// Decide starts the idle clock on the first tick.
	LastTrafficTime time.Time `json:"lastTrafficTime,omitzero"`
	// BelowSince is since when the target has stayed below the current
	// replica count. Zero means it is not below.
	BelowSince time.Time `json:"belowSince,omitzero"`
}

// Decision is the replica count to apply and why.
type Decision struct {
	// Replicas is the desired replica count.
	Replicas int32
	// Reason is the rule that decided Replicas.
	Reason Reason
	// Message explains the decision with the numbers behind it.
	Message string
	// State is the state to pass to the next Decide call.
	State State
}

// Decide returns the desired replica count for one tick. It scales up at
// once, scales down one pod at a time once the target has stayed lower for
// the scale down delay, scales to zero after ScaleToZeroAfter without traffic
// when MinReplicas is 0, and scales from zero when the router holds requests.
func Decide(p Policy, s Signals, st State, now time.Time) Decision {
	if s.TrafficSeen || s.Waiting > 0 || s.Running > 0 || s.RouterPending > 0 || st.LastTrafficTime.IsZero() {
		st.LastTrafficTime = now
	}
	t := ComputeTarget(p, s)
	cur := s.Replicas
	maxR := max(p.MaxReplicas, p.MinReplicas)
	// Every path except the scale down wait clears BelowSince, so any rise in
	// demand restarts the delay.
	belowSince := st.BelowSince
	st.BelowSince = time.Time{}
	d := func(replicas int32, reason Reason, format string, args ...any) Decision {
		return Decision{Replicas: replicas, Reason: reason, Message: fmt.Sprintf(format, args...), State: st}
	}

	if cur <= 0 {
		switch {
		case s.RouterPending > 0:
			want := min(max(1, p.MinReplicas, t.Replicas), maxR)
			return d(want, ReasonScaleFromZero, "router pending %d with no pods, replicas 0 -> %d", s.RouterPending, want)
		case p.MinReplicas > 0:
			return d(t.Replicas, ReasonClamp, "replicas 0 below minReplicas %d, replicas 0 -> %d", p.MinReplicas, t.Replicas)
		}
		return d(0, ReasonHold, "router pending 0, no traffic for %s, replicas stay at 0",
			now.Sub(st.LastTrafficTime).Round(time.Second))
	}

	// Loading pods are left alone, or a short scaleToZeroAfter would remove
	// pods during every cold start.
	idle := now.Sub(st.LastTrafficTime)
	if p.MinReplicas == 0 && p.ScaleToZeroAfter > 0 && idle >= p.ScaleToZeroAfter && s.ReadyReplicas >= cur {
		return d(0, ReasonScaleToZero, "no traffic for %s >= scaleToZeroAfter %s, replicas %d -> 0",
			idle.Round(time.Second), p.ScaleToZeroAfter.Round(time.Second), cur)
	}
	if cur > maxR {
		return d(maxR, ReasonClamp, "replicas %d above maxReplicas %d, replicas %d -> %d", cur, maxR, cur, maxR)
	}
	if cur < p.MinReplicas {
		return d(t.Replicas, ReasonClamp, "replicas %d below minReplicas %d, replicas %d -> %d",
			cur, p.MinReplicas, cur, t.Replicas)
	}
	if t.Replicas > cur {
		return d(t.Replicas, ReasonScaleUp, "%s, replicas %d -> %d", t, cur, t.Replicas)
	}

	// Below one pod is the job of scale to zero, not of the normal scale down.
	floor := max(t.Replicas, 1)
	if floor >= cur {
		return d(cur, ReasonHold, "%s, replicas stay at %d", t, cur)
	}
	if s.ReadyReplicas < cur {
		// Loading pods report no waiting requests, so a low queue says nothing yet.
		return d(cur, ReasonHold, "%s, but %d of %d pods are not ready, replicas stay at %d",
			t, cur-s.ReadyReplicas, cur, cur)
	}

	delay := p.ScaleDownDelay
	if delay <= 0 {
		delay = DefaultScaleDownDelay
	}
	if belowSince.IsZero() {
		belowSince = now
	}
	below := now.Sub(belowSince).Round(time.Second)
	delay = delay.Round(time.Second)
	if below < delay {
		st.BelowSince = belowSince
		return d(cur, ReasonHold, "%s, below %d replicas for %s of %s, replicas stay at %d", t, cur, below, delay, cur)
	}
	if floor < cur-1 {
		// Each further step down waits a full delay again.
		st.BelowSince = now
	}
	return d(cur-1, ReasonScaleDown, "%s, below %d replicas for %s >= %s, replicas %d -> %d",
		t, cur, below, delay, cur, cur-1)
}
