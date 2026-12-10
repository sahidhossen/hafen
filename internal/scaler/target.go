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

// Package scaler decides how many model pods a ModelDeployment needs. It has
// no Kubernetes client and no clock: the caller passes the signals and the
// current time on each tick and stores the returned State between ticks.
package scaler

import (
	"fmt"
	"time"
)

// DefaultScaleDownDelay is how long the target must stay below the current
// replica count before one pod is removed.
const DefaultScaleDownDelay = 5 * time.Minute

// Policy holds the scaling settings of one ModelDeployment.
type Policy struct {
	// MinReplicas is the lowest replica count. 0 allows scale to zero.
	MinReplicas int32
	// MaxReplicas is the highest replica count.
	MaxReplicas int32
	// TargetQueueDepth is the number of waiting requests per pod to aim for.
	TargetQueueDepth int32
	// MaxKVCacheUsagePercent is the KV cache usage above which one replica is added.
	MaxKVCacheUsagePercent int32
	// ScaleToZeroAfter is how long without traffic before scaling to zero.
	// Only used when MinReplicas is 0; 0 or less disables scale to zero.
	ScaleToZeroAfter time.Duration
	// ScaleDownDelay is how long the target must stay lower before one pod is
	// removed. 0 means DefaultScaleDownDelay.
	ScaleDownDelay time.Duration
}

// Signals is what the caller observed on this tick.
type Signals struct {
	// Replicas is the current replica count of the workload.
	Replicas int32
	// ReadyReplicas is the number of pods that are ready to serve.
	ReadyReplicas int32
	// Waiting is the number of waiting requests summed over all pods.
	Waiting int64
	// Running is the number of running requests summed over all pods.
	Running int64
	// MaxKVCachePercent is the highest KV cache usage of any pod, from 0 to 100.
	MaxKVCachePercent float64
	// RouterPending is the number of requests the router holds because no
	// pod can serve them yet.
	RouterPending int64
	// TrafficSeen is true when any request arrived since the last tick.
	TrafficSeen bool
}

// Target is the replica count the demand calls for, with the numbers behind it.
type Target struct {
	// Base is ceil((Waiting + RouterPending) / TargetQueueDepth).
	Base int64
	// KVCachePressure is true when a pod is above MaxKVCacheUsagePercent,
	// which asks for one replica more than are running.
	KVCachePressure bool
	// Replicas is the larger of Base and the KV cache need, clamped to the
	// policy range.
	Replicas int32
	// Clamped is true when the clamp changed the replica count.
	Clamped bool

	waiting  int64
	held     int64
	perPod   int64
	kvWant   int64
	loading  int32
	kv       float64
	maxKV    int32
	min, max int32
}

// ComputeTarget applies the queue depth rule, the KV cache rule and the
// replica range to s.
//
// When any pod's KV cache is above MaxKVCacheUsagePercent the target is at
// least one more than the current replica count, not Base plus one: adding a
// replica means one more than is running, so full caches never shrink the
// fleet even when the queue is empty. While any pod is still loading the KV
// cache rule holds at the current count instead: the full caches belong to
// the ready pods, and the loading pod is the replica already added for them.
//
// Requests the router holds count towards the base like waiting ones. They
// exist only while no pod can serve the model, so at zero the first decision
// already starts the pods the held burst needs instead of one pod, and a
// loading pod's empty queue does not hide them.
//
// Only waiting requests count towards the base, not running ones: running
// requests are already being served, and a pod that keeps up with its load
// has nothing waiting. A busy deployment with an empty queue therefore
// drifts down to one replica, slowly, through the scale down delay.
func ComputeTarget(p Policy, s Signals) Target {
	minR, maxR := p.MinReplicas, max(p.MaxReplicas, p.MinReplicas)
	perPod := max(int64(p.TargetQueueDepth), 1)
	queued := max(s.Waiting, 0) + max(s.RouterPending, 0)
	t := Target{
		Base:            (queued + perPod - 1) / perPod,
		KVCachePressure: s.MaxKVCachePercent > float64(p.MaxKVCacheUsagePercent),
		waiting:         s.Waiting,
		held:            max(s.RouterPending, 0),
		perPod:          perPod,
		kv:              s.MaxKVCachePercent,
		maxKV:           p.MaxKVCacheUsagePercent,
		min:             minR,
		max:             maxR,
	}
	want := t.Base
	if t.KVCachePressure {
		t.kvWant = int64(max(s.Replicas, 0))
		if s.ReadyReplicas >= s.Replicas {
			t.kvWant++
		} else {
			t.loading = s.Replicas - max(s.ReadyReplicas, 0)
		}
		want = max(want, t.kvWant)
	}
	clamped := min(max(want, int64(minR)), int64(maxR))
	t.Replicas = int32(clamped)
	t.Clamped = clamped != want
	return t
}

// String explains the target, for example
// "queue depth 14 over target 5 needs 3, kv cache 91% > 80% needs 4, clamped to [1, 3]".
// Held router requests show as "queue depth 0 + 24 held in the router".
func (t Target) String() string {
	queue := fmt.Sprintf("queue depth %d", t.waiting)
	if t.held > 0 {
		queue += fmt.Sprintf(" + %d held in the router", t.held)
	}
	msg := fmt.Sprintf("%s over target %d needs %d", queue, t.perPod, t.Base)
	if t.KVCachePressure {
		msg += fmt.Sprintf(", kv cache %.0f%% > %d%% needs %d", t.kv, t.maxKV, t.kvWant)
		if t.loading > 0 {
			msg += fmt.Sprintf(" while %d pods load", t.loading)
		}
	}
	if t.Clamped {
		msg += fmt.Sprintf(", clamped to [%d, %d]", t.min, t.max)
	}
	return msg
}
