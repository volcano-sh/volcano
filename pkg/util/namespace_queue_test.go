/*
Copyright 2026 The Volcano Authors.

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

package util

import (
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
)

func TestValidateNamespaceQueueParentChange(t *testing.T) {
	tests := []struct {
		name      string
		oldQueue  *schedulingv1beta1.NamespaceQueue
		newParent string
		wantErr   bool
	}{
		{
			name:      "legacy empty parent can be repaired",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: ""}},
			newParent: "cluster/default",
		},
		{
			name:      "open drained queue can change parent",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}, Status: schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateOpen}},
			newParent: "cluster/production",
		},
		{
			name:      "open drained queue can move to a local parent",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}, Status: schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateOpen}},
			newParent: "platform",
		},
		{
			name:      "open queue with a running PodGroup cannot change parent",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}, Status: schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateOpen, Running: 1}},
			newParent: "cluster/production",
			wantErr:   true,
		},
		{
			name:      "open queue with a pending PodGroup cannot change parent",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}, Status: schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateOpen, Pending: 1}},
			newParent: "cluster/production",
			wantErr:   true,
		},
		{
			name: "open queue with allocated resources cannot change parent",
			oldQueue: &schedulingv1beta1.NamespaceQueue{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"},
				Spec:       schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"},
				Status: schedulingv1beta1.NamespaceQueueStatus{
					State:     schedulingv1beta1.QueueStateOpen,
					Allocated: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
				},
			},
			newParent: "cluster/production",
			wantErr:   true,
		},
		{
			name:      "open queue with only completed PodGroups can change parent",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}, Status: schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateOpen, Completed: 2}},
			newParent: "cluster/production",
		},
		{
			name:      "active queue can keep its parent",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}, Status: schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateOpen, Running: 1}},
			newParent: "cluster/research",
		},
		{
			name:      "new empty parent is invalid",
			oldQueue:  &schedulingv1beta1.NamespaceQueue{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"}},
			newParent: "",
			wantErr:   true,
		},
		{
			name: "closed and drained queue can change parent",
			oldQueue: &schedulingv1beta1.NamespaceQueue{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"},
				Spec:       schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"},
				Status:     schedulingv1beta1.NamespaceQueueStatus{State: schedulingv1beta1.QueueStateClosed},
			},
			newParent: "cluster/production",
		},
		{
			name: "closed queue with runtime usage cannot change parent",
			oldQueue: &schedulingv1beta1.NamespaceQueue{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"},
				Spec:       schedulingv1beta1.NamespaceQueueSpec{Parent: "cluster/research"},
				Status: schedulingv1beta1.NamespaceQueueStatus{
					State:     schedulingv1beta1.QueueStateClosed,
					Allocated: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
				},
			},
			newParent: "cluster/production",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newQueue := tt.oldQueue.DeepCopy()
			newQueue.Spec.Parent = tt.newParent
			err := ValidateNamespaceQueueParentChange(tt.oldQueue, newQueue)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateNamespaceQueueParentChange() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestNamespaceQueueDepth(t *testing.T) {
	parentLookupErr := errors.New("parent lookup failed")
	tests := []struct {
		name      string
		queue     *schedulingv1beta1.NamespaceQueue
		parents   map[string]*schedulingv1beta1.NamespaceQueue
		lookupErr error
		wantDepth int
		wantErr   error
	}{
		{
			name:      "cluster parent is depth one",
			queue:     namespaceQueueForDepthTest("team-a", "department", "cluster/research"),
			wantDepth: 1,
		},
		{
			name:  "local parents increase depth",
			queue: namespaceQueueForDepthTest("team-a", "training", "platform"),
			parents: map[string]*schedulingv1beta1.NamespaceQueue{
				"team-a/platform":   namespaceQueueForDepthTest("team-a", "platform", "department"),
				"team-a/department": namespaceQueueForDepthTest("team-a", "department", "cluster/research"),
			},
			wantDepth: 3,
		},
		{
			name:  "cycle is rejected",
			queue: namespaceQueueForDepthTest("team-a", "a", "b"),
			parents: map[string]*schedulingv1beta1.NamespaceQueue{
				"team-a/b": namespaceQueueForDepthTest("team-a", "b", "a"),
			},
			wantErr: ErrNamespaceQueueHierarchyCycle,
		},
		{
			name:      "parent lookup error is returned",
			queue:     namespaceQueueForDepthTest("team-a", "training", "platform"),
			lookupErr: parentLookupErr,
			wantErr:   parentLookupErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			depth, err := NamespaceQueueDepth(
				tt.queue,
				func(namespace, name string) (*schedulingv1beta1.NamespaceQueue, error) {
					if tt.lookupErr != nil {
						return nil, tt.lookupErr
					}
					return tt.parents[namespace+"/"+name], nil
				},
			)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("NamespaceQueueDepth() error = %v, want %v", err, tt.wantErr)
			}
			if err == nil && depth != tt.wantDepth {
				t.Fatalf("NamespaceQueueDepth() = %d, want %d", depth, tt.wantDepth)
			}
		})
	}
}

func namespaceQueueForDepthTest(namespace, name, parent string) *schedulingv1beta1.NamespaceQueue {
	return &schedulingv1beta1.NamespaceQueue{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       schedulingv1beta1.NamespaceQueueSpec{Parent: parent},
	}
}

func TestIsNamespaceQueueSchedulable(t *testing.T) {
	conditions := func(authorized, ready metav1.ConditionStatus, generation int64) []metav1.Condition {
		return []metav1.Condition{
			{Type: NamespaceQueueAuthorizedCondition, Status: authorized, ObservedGeneration: generation},
			{Type: NamespaceQueueReadyCondition, Status: ready, ObservedGeneration: generation},
		}
	}

	tests := []struct {
		name       string
		observed   string
		generation int64
		conditions []metav1.Condition
		want       bool
	}{
		{
			name:       "current authorized and ready conditions",
			observed:   "Open",
			generation: 1,
			conditions: conditions(metav1.ConditionTrue, metav1.ConditionTrue, 1),
			want:       true,
		},
		{
			name:       "authorization is required",
			observed:   "Open",
			generation: 1,
			conditions: conditions(metav1.ConditionUnknown, metav1.ConditionTrue, 1),
		},
		{
			name:       "ready is required",
			observed:   "Open",
			generation: 1,
			conditions: conditions(metav1.ConditionTrue, metav1.ConditionFalse, 1),
		},
		{
			name:       "stale conditions are rejected",
			observed:   "Open",
			generation: 2,
			conditions: conditions(metav1.ConditionTrue, metav1.ConditionTrue, 1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNamespaceQueueSchedulable(tt.generation, tt.observed, tt.conditions); got != tt.want {
				t.Fatalf("IsNamespaceQueueSchedulable() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestIsNamespaceAllowedByQueue(t *testing.T) {
	tests := []struct {
		name        string
		queue       *schedulingv1beta1.Queue
		namespace   string
		wantAllowed bool
	}{
		{
			name:        "wildcard allows every namespace",
			queue:       &schedulingv1beta1.Queue{Spec: schedulingv1beta1.QueueSpec{AllowedNamespaces: []string{"*"}}},
			namespace:   "team-a",
			wantAllowed: true,
		},
		{
			name:        "explicit namespace is allowed",
			queue:       &schedulingv1beta1.Queue{Spec: schedulingv1beta1.QueueSpec{AllowedNamespaces: []string{"team-a"}}},
			namespace:   "team-a",
			wantAllowed: true,
		},
		{
			name:        "other namespace is rejected",
			queue:       &schedulingv1beta1.Queue{Spec: schedulingv1beta1.QueueSpec{AllowedNamespaces: []string{"team-a"}}},
			namespace:   "team-b",
			wantAllowed: false,
		},
		{
			name:        "nil queue is rejected",
			namespace:   "team-a",
			wantAllowed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNamespaceAllowedByQueue(tt.queue, tt.namespace); got != tt.wantAllowed {
				t.Fatalf("IsNamespaceAllowedByQueue() = %t, want %t", got, tt.wantAllowed)
			}
		})
	}
}

func TestIsNamespaceQueueDrained(t *testing.T) {
	tests := []struct {
		name   string
		status schedulingv1beta1.NamespaceQueueStatus
		want   bool
	}{
		{name: "empty", want: true},
		{name: "completed does not block", status: schedulingv1beta1.NamespaceQueueStatus{Completed: 1}, want: true},
		{name: "pending blocks", status: schedulingv1beta1.NamespaceQueueStatus{Pending: 1}},
		{name: "running blocks", status: schedulingv1beta1.NamespaceQueueStatus{Running: 1}},
		{name: "unknown blocks", status: schedulingv1beta1.NamespaceQueueStatus{Unknown: 1}},
		{name: "inqueue blocks", status: schedulingv1beta1.NamespaceQueueStatus{Inqueue: 1}},
		{
			name: "allocated resource blocks",
			status: schedulingv1beta1.NamespaceQueueStatus{
				Allocated: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
			},
		},
		{
			name: "reservation node blocks",
			status: schedulingv1beta1.NamespaceQueueStatus{
				Reservation: schedulingv1beta1.Reservation{Nodes: []string{"node-1"}},
			},
		},
		{
			name: "reservation resource blocks",
			status: schedulingv1beta1.NamespaceQueueStatus{
				Reservation: schedulingv1beta1.Reservation{
					Resource: v1.ResourceList{v1.ResourceMemory: resource.MustParse("1Gi")},
				},
			},
		},
		{
			name: "zero runtime resources do not block",
			status: schedulingv1beta1.NamespaceQueueStatus{
				Allocated: v1.ResourceList{v1.ResourceCPU: resource.MustParse("0")},
				Reservation: schedulingv1beta1.Reservation{
					Resource: v1.ResourceList{v1.ResourceMemory: resource.MustParse("0")},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNamespaceQueueDrained(tt.status); got != tt.want {
				t.Fatalf("IsNamespaceQueueDrained() = %t, want %t", got, tt.want)
			}
		})
	}
}
