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
	"context"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestIsTransient(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "timeout", err: apierrors.NewServerTimeout(schema.GroupResource{Resource: "models"}, "read", 1), want: true},
		{name: "too many requests", err: apierrors.NewTooManyRequests("busy", 1), want: true},
		{name: "internal", err: apierrors.NewInternalError(fmt.Errorf("backend")), want: true},
		{name: "service unavailable", err: apierrors.NewServiceUnavailable("offline"), want: true},
		{name: "deadline", err: context.DeadlineExceeded, want: true},
		{
			name: "already exists",
			err:  apierrors.NewAlreadyExists(schema.GroupResource{Group: "apps", Resource: "deployments"}, "name"),
			want: true,
		},
		{
			name: "conflict",
			err: fmt.Errorf("update status: %w", apierrors.NewConflict(
				schema.GroupResource{Group: "serving.hafen.dev", Resource: "modeldeployments"}, "name", fmt.Errorf("stale"))),
			want: true,
		},
		{name: "wrapped", err: fmt.Errorf("retry: %w", apierrors.NewTooManyRequests("busy", 1)), want: true},
		{
			name: "validation",
			err: apierrors.NewInvalid(
				schema.GroupKind{Group: "serving.hafen.dev", Kind: "ModelDeployment"}, "name", nil,
			),
			want: false,
		},
		{
			name: "forbidden",
			err: apierrors.NewForbidden(
				schema.GroupResource{Group: "serving.hafen.dev", Resource: "modeldeployments"},
				"name", fmt.Errorf("denied"),
			),
			want: false,
		},
		{
			name: "not found",
			err: apierrors.NewNotFound(
				schema.GroupResource{Group: "serving.hafen.dev", Resource: "modeldeployments"}, "name",
			),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransient(tt.err); got != tt.want {
				t.Fatalf("isTransient(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
