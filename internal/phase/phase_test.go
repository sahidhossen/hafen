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

package phase

import (
	"testing"
	"time"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

func TestCompute(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	timeout := 3 * time.Minute

	tests := []struct {
		name string
		in   Input
		want Result
	}{
		{
			name: "no pods yet",
			in:   Input{NotReadySince: now.Add(-time.Minute)},
			want: Result{Phase: servingv1alpha1.PhasePending, Requeue: 2 * time.Minute},
		},
		{
			name: "pods loading",
			in:   Input{Pods: 1, NotReadySince: now.Add(-30 * time.Second)},
			want: Result{Phase: servingv1alpha1.PhaseLoading, Requeue: 150 * time.Second},
		},
		{
			name: "pods not ready past the cold start timeout",
			in:   Input{Pods: 1, NotReadySince: now.Add(-timeout)},
			want: Result{Phase: servingv1alpha1.PhaseFailed, TimedOut: true},
		},
		{
			name: "no pods past the cold start timeout",
			in:   Input{NotReadySince: now.Add(-time.Hour)},
			want: Result{Phase: servingv1alpha1.PhaseFailed, TimedOut: true},
		},
		{
			name: "unknown start never times out",
			in:   Input{Pods: 2},
			want: Result{Phase: servingv1alpha1.PhaseLoading},
		},
		{
			name: "ready",
			in:   Input{Ready: true, Pods: 1, DesiredPods: 1, NotReadySince: now.Add(-time.Hour)},
			want: Result{Phase: servingv1alpha1.PhaseReady},
		},
		{
			name: "ready wins over a failure",
			in:   Input{Ready: true, Failure: true, Pods: 1, DesiredPods: 1},
			want: Result{Phase: servingv1alpha1.PhaseReady},
		},
		{
			name: "canary next to a serving stable",
			in:   Input{Ready: true, Canary: true, Pods: 1, DesiredPods: 1},
			want: Result{Phase: servingv1alpha1.PhaseRollingOut},
		},
		{
			name: "rolling out wins over scaling",
			in:   Input{Ready: true, Canary: true, Pods: 1, DesiredPods: 3},
			want: Result{Phase: servingv1alpha1.PhaseRollingOut},
		},
		{
			name: "rolled back canary next to a serving stable",
			in:   Input{Ready: true, RolledBack: true, Pods: 1, DesiredPods: 2},
			want: Result{Phase: servingv1alpha1.PhaseRolledBack},
		},
		{
			name: "rolled back canary next to a loading stable",
			in:   Input{RolledBack: true, Pods: 1, DesiredPods: 1},
			want: Result{Phase: servingv1alpha1.PhaseLoading},
		},
		{
			name: "canary next to a loading stable",
			in:   Input{Canary: true, Pods: 1, DesiredPods: 1},
			want: Result{Phase: servingv1alpha1.PhaseLoading},
		},
		{
			name: "scaling up while serving",
			in:   Input{Ready: true, Pods: 1, DesiredPods: 3},
			want: Result{Phase: servingv1alpha1.PhaseScaling},
		},
		{
			name: "scaling down while serving",
			in:   Input{Ready: true, Pods: 3, DesiredPods: 2},
			want: Result{Phase: servingv1alpha1.PhaseScaling},
		},
		{
			name: "pods still stopping after scale to zero",
			in:   Input{Ready: true, Pods: 1},
			want: Result{Phase: servingv1alpha1.PhaseScaling},
		},
		{
			name: "scaled to zero",
			in:   Input{Ready: true},
			want: Result{Phase: servingv1alpha1.PhaseReady},
		},
		{
			name: "scaling from zero loads first",
			in:   Input{DesiredPods: 1, NotReadySince: now.Add(-time.Second)},
			want: Result{Phase: servingv1alpha1.PhasePending, Requeue: timeout - time.Second},
		},
		{
			name: "failure while loading",
			in:   Input{Failure: true, Pods: 1, NotReadySince: now.Add(-time.Second)},
			want: Result{Phase: servingv1alpha1.PhaseFailed},
		},
		{
			name: "failure before any pod",
			in:   Input{Failure: true},
			want: Result{Phase: servingv1alpha1.PhaseFailed},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.in.Now = now
			tt.in.ColdStartTimeout = timeout
			if got := Compute(tt.in); got != tt.want {
				t.Errorf("Compute() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRolloutComplete(t *testing.T) {
	tests := []struct {
		name                           string
		generation, observedGeneration int64
		desired, replicas              int32
		updated, available             int32
		want                           bool
	}{
		{name: "complete", generation: 2, observedGeneration: 2, desired: 2, replicas: 2, updated: 2, available: 2, want: true},
		{name: "spec not observed", generation: 3, observedGeneration: 2, desired: 2, replicas: 2, updated: 2, available: 2},
		{name: "pods not updated", generation: 2, observedGeneration: 2, desired: 2, replicas: 2, updated: 1, available: 2},
		{name: "pods not available", generation: 2, observedGeneration: 2, desired: 2, replicas: 2, updated: 2, available: 1},
		{name: "old pods left", generation: 2, observedGeneration: 2, desired: 2, replicas: 3, updated: 2, available: 2},
		{name: "scaled to zero", generation: 4, observedGeneration: 4, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RolloutComplete(tt.generation, tt.observedGeneration, tt.desired, tt.replicas, tt.updated, tt.available)
			if got != tt.want {
				t.Errorf("RolloutComplete() = %t, want %t", got, tt.want)
			}
		})
	}
}
