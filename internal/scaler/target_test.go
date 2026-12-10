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

import "testing"

func TestComputeTarget(t *testing.T) {
	policy := Policy{MinReplicas: 1, MaxReplicas: 4, TargetQueueDepth: 5, MaxKVCacheUsagePercent: 80}
	tests := []struct {
		name        string
		policy      Policy
		signals     Signals
		wantBase    int64
		wantKV      bool
		wantReplica int32
		wantClamped bool
		wantString  string
	}{
		{
			name:        "empty queue clamps up to min",
			policy:      policy,
			wantReplica: 1,
			wantClamped: true,
			wantString:  "queue depth 0 over target 5 needs 0, clamped to [1, 4]",
		},
		{
			name:        "empty queue with min zero",
			policy:      Policy{MinReplicas: 0, MaxReplicas: 4, TargetQueueDepth: 5, MaxKVCacheUsagePercent: 80},
			wantReplica: 0,
			wantString:  "queue depth 0 over target 5 needs 0",
		},
		{
			name:        "exact multiple",
			policy:      policy,
			signals:     Signals{Waiting: 10},
			wantBase:    2,
			wantReplica: 2,
			wantString:  "queue depth 10 over target 5 needs 2",
		},
		{
			name:        "held router requests count like waiting ones",
			policy:      policy,
			signals:     Signals{Waiting: 3, RouterPending: 8},
			wantBase:    3,
			wantReplica: 3,
			wantString:  "queue depth 3 + 8 held in the router over target 5 needs 3",
		},
		{
			name:        "rounds up",
			policy:      policy,
			signals:     Signals{Waiting: 14},
			wantBase:    3,
			wantReplica: 3,
		},
		{
			name:        "one waiting request needs one pod",
			policy:      policy,
			signals:     Signals{Waiting: 1},
			wantBase:    1,
			wantReplica: 1,
		},
		{
			name:        "running requests do not count",
			policy:      policy,
			signals:     Signals{Waiting: 0, Running: 50},
			wantReplica: 1,
			wantClamped: true,
		},
		{
			name:        "kv cache above max asks for one more than running",
			policy:      policy,
			signals:     Signals{Replicas: 2, ReadyReplicas: 2, Waiting: 6, MaxKVCachePercent: 91.4},
			wantBase:    2,
			wantKV:      true,
			wantReplica: 3,
			wantString:  "queue depth 6 over target 5 needs 2, kv cache 91% > 80% needs 3",
		},
		{
			name:        "full kv cache with an empty queue keeps growing",
			policy:      policy,
			signals:     Signals{Replicas: 2, ReadyReplicas: 2, MaxKVCachePercent: 100},
			wantKV:      true,
			wantReplica: 3,
		},
		{
			name:        "kv cache pressure holds while a pod loads",
			policy:      policy,
			signals:     Signals{Replicas: 2, ReadyReplicas: 1, MaxKVCachePercent: 90},
			wantKV:      true,
			wantReplica: 2,
			wantString:  "queue depth 0 over target 5 needs 0, kv cache 90% > 80% needs 2 while 1 pods load",
		},
		{
			name:        "queue need still scales up while a pod loads",
			policy:      policy,
			signals:     Signals{Replicas: 2, ReadyReplicas: 1, Waiting: 15, MaxKVCachePercent: 90},
			wantBase:    3,
			wantKV:      true,
			wantReplica: 3,
		},
		{
			name:        "full kv cache with an empty queue is capped at max",
			policy:      policy,
			signals:     Signals{Replicas: 4, ReadyReplicas: 4, MaxKVCachePercent: 100},
			wantKV:      true,
			wantReplica: 4,
			wantClamped: true,
		},
		{
			name:        "queue need above kv need wins",
			policy:      policy,
			signals:     Signals{Replicas: 1, ReadyReplicas: 1, Waiting: 15, MaxKVCachePercent: 95},
			wantBase:    3,
			wantKV:      true,
			wantReplica: 3,
		},
		{
			name:        "kv cache at max adds nothing",
			policy:      policy,
			signals:     Signals{Waiting: 6, MaxKVCachePercent: 80},
			wantBase:    2,
			wantReplica: 2,
		},
		{
			name:        "kv cache alone lifts min zero to one",
			policy:      Policy{MinReplicas: 0, MaxReplicas: 4, TargetQueueDepth: 5, MaxKVCacheUsagePercent: 80},
			signals:     Signals{MaxKVCachePercent: 95},
			wantKV:      true,
			wantReplica: 1,
		},
		{
			name:        "clamps to max",
			policy:      policy,
			signals:     Signals{Replicas: 3, ReadyReplicas: 3, Waiting: 40, MaxKVCachePercent: 99},
			wantBase:    8,
			wantKV:      true,
			wantReplica: 4,
			wantClamped: true,
			wantString:  "queue depth 40 over target 5 needs 8, kv cache 99% > 80% needs 4, clamped to [1, 4]",
		},
		{
			name:        "huge queue does not overflow",
			policy:      policy,
			signals:     Signals{Waiting: 1 << 40},
			wantBase:    (1<<40 + 4) / 5,
			wantReplica: 4,
			wantClamped: true,
		},
		{
			name:        "negative waiting counts as zero",
			policy:      Policy{MaxReplicas: 4, TargetQueueDepth: 5},
			signals:     Signals{Waiting: -3},
			wantReplica: 0,
		},
		{
			name:        "zero target queue depth is treated as one",
			policy:      Policy{MinReplicas: 1, MaxReplicas: 10},
			signals:     Signals{Waiting: 3},
			wantBase:    3,
			wantReplica: 3,
		},
		{
			name:        "max below min uses min",
			policy:      Policy{MinReplicas: 3, MaxReplicas: 1, TargetQueueDepth: 5},
			signals:     Signals{Waiting: 100},
			wantBase:    20,
			wantReplica: 3,
			wantClamped: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ComputeTarget(tt.policy, tt.signals)
			if got.Base != tt.wantBase || got.KVCachePressure != tt.wantKV ||
				got.Replicas != tt.wantReplica || got.Clamped != tt.wantClamped {
				t.Errorf("ComputeTarget() = base %d kv %t replicas %d clamped %t, want base %d kv %t replicas %d clamped %t",
					got.Base, got.KVCachePressure, got.Replicas, got.Clamped,
					tt.wantBase, tt.wantKV, tt.wantReplica, tt.wantClamped)
			}
			if tt.wantString != "" && got.String() != tt.wantString {
				t.Errorf("String() = %q, want %q", got.String(), tt.wantString)
			}
		})
	}
}
