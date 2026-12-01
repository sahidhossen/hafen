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

// Package phase decides the lifecycle phase of a ModelDeployment from what
// the operator observed about its workload.
package phase

import (
	"time"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

// Input is what the phase decision is based on.
type Input struct {
	// Ready is true when the stable version can serve, including when it is
	// scaled to zero on purpose.
	Ready bool
	// Canary is true while a canary version exists next to the stable one.
	Canary bool
	// RolledBack is true while the canary spec in place is the one that was
	// last rolled back.
	RolledBack bool
	// Failure is true when the last reconcile hit an error that retrying
	// will not fix, such as a weight cache that cannot grow.
	Failure bool
	// Pods is the number of stable pods that exist, ready or not.
	Pods int32
	// DesiredPods is the stable replica count asked for.
	DesiredPods int32
	// NotReadySince is when the current wait for ready pods began. Zero
	// means unknown, which never times out.
	NotReadySince time.Time
	// ColdStartTimeout is how long pods may take to become ready.
	ColdStartTimeout time.Duration
	// Now is the current time.
	Now time.Time
}

// Result is the phase decision.
type Result struct {
	Phase servingv1alpha1.Phase
	// TimedOut is true when the phase is Failed because no pod became ready
	// within the cold start timeout.
	TimedOut bool
	// Requeue is how long until the phase turns Failed without any other
	// change, or 0 when it cannot.
	Requeue time.Duration
}

// Compute returns the phase for in. A version that serves is RollingOut
// while a canary exists, RolledBack while the rolled back canary spec is in
// place, Scaling while its pod count differs from the desired
// count and Ready otherwise, even when the reconcile has problems; those show
// in the conditions instead. A stable version that is not serving yet keeps
// its own phase during a rollout, since that is what needs attention.
func Compute(in Input) Result {
	if in.Ready {
		if in.Canary {
			return Result{Phase: servingv1alpha1.PhaseRollingOut}
		}
		if in.RolledBack {
			return Result{Phase: servingv1alpha1.PhaseRolledBack}
		}
		if in.Pods != in.DesiredPods {
			return Result{Phase: servingv1alpha1.PhaseScaling}
		}
		return Result{Phase: servingv1alpha1.PhaseReady}
	}
	if in.Failure {
		return Result{Phase: servingv1alpha1.PhaseFailed}
	}

	var remaining time.Duration
	if !in.NotReadySince.IsZero() {
		remaining = in.NotReadySince.Add(in.ColdStartTimeout).Sub(in.Now)
		if remaining <= 0 {
			return Result{Phase: servingv1alpha1.PhaseFailed, TimedOut: true}
		}
	}
	if in.Pods == 0 {
		return Result{Phase: servingv1alpha1.PhasePending, Requeue: remaining}
	}
	return Result{Phase: servingv1alpha1.PhaseLoading, Requeue: remaining}
}

// RolloutComplete reports whether a Deployment has finished rolling out:
// its controller has seen the latest spec and every desired pod runs the
// latest template and is available, with no old pods left.
func RolloutComplete(generation, observedGeneration int64, desired, replicas, updated, available int32) bool {
	return observedGeneration >= generation &&
		updated >= desired &&
		available >= desired &&
		replicas <= updated
}
