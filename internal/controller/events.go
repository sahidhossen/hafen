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

package controller

import (
	"fmt"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

const (
	eventCacheCreated      = "CacheCreated"
	eventCacheResized      = "CacheResized"
	eventCacheResizeFailed = "CacheResizeFailed"
	eventWorkloadCreated   = "WorkloadCreated"
	eventWorkloadUpdated   = "WorkloadUpdated"
	eventServiceCreated    = "ServiceCreated"
	eventReconcileFailed   = "ReconcileFailed"
	eventInsufficientMem   = "InsufficientMemory"
	eventPhaseChanged      = "PhaseChanged"
	eventCanaryCreated     = "CanaryCreated"
	eventCanaryReady       = "CanaryReady"
	eventCanaryRemoved     = "CanaryRemoved"
	eventPromoted          = "Promoted"
	eventRolledBack        = "RolledBack"

	actionCreate    = "Create"
	actionUpdate    = "Update"
	actionResize    = "Resize"
	actionReconcile = "Reconcile"
	actionDelete    = "Delete"

	// maxEventNoteBytes keeps notes under the 1 KB the events API allows.
	maxEventNoteBytes = 1000
)

// modelVersion names a model version the way users write it, for example
// Qwen/Qwen3-0.6B@main.
func modelVersion(m servingv1alpha1.ModelSource) string {
	return strings.TrimPrefix(m.Source, "hf://") + "@" + modelRevision(m)
}

// eventf records an event whose note is cut to fit the events API limit,
// since notes can carry long API error messages.
func (r *ModelDeploymentReconciler) eventf(
	regarding, related runtime.Object, eventType, reason, action, note string, args ...any,
) {
	r.Recorder.Eventf(regarding, related, eventType, reason, action, "%s", truncateNote(fmt.Sprintf(note, args...)))
}

func truncateNote(note string) string {
	if len(note) <= maxEventNoteBytes {
		return note
	}
	const ellipsis = "..."
	cut := maxEventNoteBytes - len(ellipsis)
	// Back up to a rune boundary so the note stays valid UTF-8.
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}
	return note[:cut] + ellipsis
}

// recordStatusEvents emits events for what changed between the stored
// status and the one just written, so a steady state emits nothing.
func (r *ModelDeploymentReconciler) recordStatusEvents(
	md *servingv1alpha1.ModelDeployment, previous, current *servingv1alpha1.ModelDeploymentStatus,
) {
	if c := meta.FindStatusCondition(current.Conditions, conditionDegraded); c != nil && c.Status == metav1.ConditionTrue {
		old := meta.FindStatusCondition(previous.Conditions, conditionDegraded)
		if old == nil || old.Status != c.Status || old.Reason != c.Reason || old.Message != c.Message {
			reason := eventReconcileFailed
			switch c.Reason {
			case reasonCacheResizeFailed:
				reason = eventCacheResizeFailed
			case reasonInsufficientMemory:
				reason = eventInsufficientMem
			}
			r.eventf(md, nil, corev1.EventTypeWarning, reason, actionReconcile, "%s", c.Message)
		}
	}

	if previous.Traffic.CanaryWeight == 0 && current.Traffic.CanaryWeight > 0 && current.Canary != nil {
		c := current.Canary
		r.eventf(md, nil, corev1.EventTypeNormal, eventCanaryReady, actionReconcile,
			"canary %s ready with %d/%d replicas, traffic stable %d / canary %d",
			modelVersion(servingv1alpha1.ModelSource{Source: c.Source, Revision: c.Revision}),
			c.ReadyReplicas, c.Replicas, current.Traffic.StableWeight, current.Traffic.CanaryWeight)
	}

	if previous.Phase != current.Phase {
		eventType := corev1.EventTypeNormal
		if current.Phase == servingv1alpha1.PhaseFailed {
			eventType = corev1.EventTypeWarning
		}
		from := previous.Phase
		if from == "" {
			from = "None"
		}
		r.eventf(md, nil, eventType, eventPhaseChanged, actionReconcile, "%s -> %s, %d/%d stable replicas ready",
			from, current.Phase, current.Stable.ReadyReplicas, current.Stable.Replicas)
	}
}
