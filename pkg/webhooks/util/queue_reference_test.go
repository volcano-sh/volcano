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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/features"
	commonutil "volcano.sh/volcano/pkg/util"
)

type fakeQueueReferenceLookup struct {
	queues                 map[string]*schedulingv1beta1.Queue
	namespaceQueues        map[string]*schedulingv1beta1.NamespaceQueue
	childQueues            map[string][]*schedulingv1beta1.Queue
	childNamespaceQueues   map[string][]*schedulingv1beta1.NamespaceQueue
	getQueueErr            error
	getNamespaceQueueErr   error
	getQueuesByParentErr   error
	getNSQueuesByParentErr error
}

func (f *fakeQueueReferenceLookup) GetQueue(name string) (*schedulingv1beta1.Queue, error) {
	if f.getQueueErr != nil {
		return nil, f.getQueueErr
	}
	q, ok := f.queues[name]
	if !ok {
		return nil, errors.New("queue not found")
	}
	return q, nil
}

func (f *fakeQueueReferenceLookup) GetNamespaceQueue(namespace, name string) (*schedulingv1beta1.NamespaceQueue, error) {
	if f.getNamespaceQueueErr != nil {
		return nil, f.getNamespaceQueueErr
	}
	q, ok := f.namespaceQueues[namespace+"/"+name]
	if !ok {
		return nil, errors.New("namespacequeue not found")
	}
	return q, nil
}

func (f *fakeQueueReferenceLookup) GetQueuesByParent(name string) ([]*schedulingv1beta1.Queue, error) {
	if f.getQueuesByParentErr != nil {
		return nil, f.getQueuesByParentErr
	}
	return f.childQueues[name], nil
}

func (f *fakeQueueReferenceLookup) GetNamespaceQueuesByParent(parent commonutil.ResolvedQueueReference, namespace string) ([]*schedulingv1beta1.NamespaceQueue, error) {
	if f.getNSQueuesByParentErr != nil {
		return nil, f.getNSQueuesByParentErr
	}
	key := string(parent.Scope) + ":" + parent.Namespace + "/" + parent.Name + ":" + namespace
	return f.childNamespaceQueues[key], nil
}

func TestToAdmissionResponse(t *testing.T) {
	err := errors.New("invalid queue")
	resp := ToAdmissionResponse(err)
	if resp.Allowed {
		t.Fatalf("ToAdmissionResponse() Allowed = true, want false")
	}
	if resp.Result == nil || resp.Result.Message != err.Error() {
		t.Fatalf("ToAdmissionResponse() Result = %#v, want message %q", resp.Result, err.Error())
	}
}

func TestResolveQueueReference(t *testing.T) {
	tests := []struct {
		name              string
		nsQueueEnabled    bool
		workloadNamespace string
		reference         string
		defaultQueue      string
		want              commonutil.ResolvedQueueReference
		wantErrContains   string
	}{
		{
			name:         "cluster queue using default",
			defaultQueue: "default",
			want: commonutil.ResolvedQueueReference{
				Scope: commonutil.ClusterQueueReferenceScope,
				Name:  "default",
			},
		},
		{
			name:            "invalid DNS1123 subdomain name",
			reference:       "Invalid_Queue",
			wantErrContains: "invalid queue name",
		},
		{
			name:              "namespace queue rejected when feature gate disabled",
			nsQueueEnabled:    false,
			workloadNamespace: "team-a",
			reference:         "namespace/train",
			wantErrContains:   "NamespaceQueue feature is disabled",
		},
		{
			name:              "namespace queue resolved when feature gate enabled",
			nsQueueEnabled:    true,
			workloadNamespace: "team-a",
			reference:         "namespace/train",
			want: commonutil.ResolvedQueueReference{
				Scope:     commonutil.NamespaceQueueReferenceScope,
				Namespace: "team-a",
				Name:      "train",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NamespaceQueue, tt.nsQueueEnabled)
			got, err := ResolveQueueReference(tt.workloadNamespace, tt.reference, tt.defaultQueue)
			if tt.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("ResolveQueueReference() error = %v, want substring %q", err, tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveQueueReference() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("ResolveQueueReference() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestValidateWorkloadQueueReference_ClusterQueue(t *testing.T) {
	openQueue := func(name string) *schedulingv1beta1.Queue {
		return &schedulingv1beta1.Queue{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     schedulingv1beta1.QueueStatus{State: schedulingv1beta1.QueueStateOpen},
		}
	}

	tests := []struct {
		name            string
		nsQueueEnabled  bool
		reference       string
		defaultQueue    string
		config          QueueReferenceLookup
		options         QueueReferenceValidationOptions
		wantErrContains string
	}{
		{
			name:            "nil config returns error",
			reference:       "default",
			config:          nil,
			wantErrContains: "config is nil",
		},
		{
			name:            "missing cluster queue",
			reference:       "missing",
			config:          &fakeQueueReferenceLookup{},
			wantErrContains: "unable to find queue",
		},
		{
			name:      "non-open cluster queue rejected",
			reference: "closed-q",
			config: &fakeQueueReferenceLookup{
				queues: map[string]*schedulingv1beta1.Queue{
					"closed-q": {
						ObjectMeta: metav1.ObjectMeta{Name: "closed-q"},
						Status:     schedulingv1beta1.QueueStatus{State: schedulingv1beta1.QueueStateClosed},
					},
				},
			},
			wantErrContains: "state `Open`",
		},
		{
			name:      "root queue rejected when leaf required",
			reference: "root",
			options:   QueueReferenceValidationOptions{RequireClusterQueueLeaf: true},
			config: &fakeQueueReferenceLookup{
				queues: map[string]*schedulingv1beta1.Queue{
					"root": openQueue("root"),
				},
			},
			wantErrContains: "can not submit workload to root queue",
		},
		{
			name:      "GetQueuesByParent error propagated",
			reference: "parent-q",
			options:   QueueReferenceValidationOptions{RequireClusterQueueLeaf: true},
			config: &fakeQueueReferenceLookup{
				queues:               map[string]*schedulingv1beta1.Queue{"parent-q": openQueue("parent-q")},
				getQueuesByParentErr: errors.New("lister failed"),
			},
			wantErrContains: "failed to get child queues",
		},
		{
			name:      "cluster queue with child queues rejected when leaf required",
			reference: "parent-q",
			options:   QueueReferenceValidationOptions{RequireClusterQueueLeaf: true},
			config: &fakeQueueReferenceLookup{
				queues: map[string]*schedulingv1beta1.Queue{"parent-q": openQueue("parent-q")},
				childQueues: map[string][]*schedulingv1beta1.Queue{
					"parent-q": {openQueue("child-q")},
				},
			},
			wantErrContains: "has 1 child queues",
		},
		{
			name:           "GetNamespaceQueuesByParent error propagated when feature enabled",
			nsQueueEnabled: true,
			reference:      "parent-q",
			config: &fakeQueueReferenceLookup{
				queues:                 map[string]*schedulingv1beta1.Queue{"parent-q": openQueue("parent-q")},
				getNSQueuesByParentErr: errors.New("ns lister failed"),
			},
			wantErrContains: "failed to get NamespaceQueue children",
		},
		{
			name:           "cluster queue with NamespaceQueue children rejected",
			nsQueueEnabled: true,
			reference:      "parent-q",
			config: &fakeQueueReferenceLookup{
				queues: map[string]*schedulingv1beta1.Queue{"parent-q": openQueue("parent-q")},
				childNamespaceQueues: map[string][]*schedulingv1beta1.NamespaceQueue{
					"cluster:/parent-q:": {{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "sub"}}},
				},
			},
			wantErrContains: "has 1 NamespaceQueue children",
		},
		{
			name:           "valid open leaf cluster queue succeeds",
			nsQueueEnabled: true,
			reference:      "leaf-q",
			options:        QueueReferenceValidationOptions{RequireClusterQueueLeaf: true},
			config: &fakeQueueReferenceLookup{
				queues: map[string]*schedulingv1beta1.Queue{"leaf-q": openQueue("leaf-q")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NamespaceQueue, tt.nsQueueEnabled)
			err := ValidateWorkloadQueueReference("team-a", tt.reference, tt.defaultQueue, tt.config, tt.options)
			if tt.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("ValidateWorkloadQueueReference() error = %v, want substring %q", err, tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateWorkloadQueueReference() unexpected error: %v", err)
			}
		})
	}
}

func TestValidateWorkloadQueueReference_NamespaceQueue(t *testing.T) {
	readyConditions := func(gen int64, readyStatus, authStatus metav1.ConditionStatus, readyMsg, authMsg string) []metav1.Condition {
		return []metav1.Condition{
			{
				Type:               commonutil.NamespaceQueueReadyCondition,
				Status:             readyStatus,
				ObservedGeneration: gen,
				Message:            readyMsg,
			},
			{
				Type:               commonutil.NamespaceQueueAuthorizedCondition,
				Status:             authStatus,
				ObservedGeneration: gen,
				Message:            authMsg,
			},
		}
	}

	makeNSQueue := func(gen int64, state schedulingv1beta1.QueueState, conditions []metav1.Condition) *schedulingv1beta1.NamespaceQueue {
		return &schedulingv1beta1.NamespaceQueue{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "team-a",
				Name:       "train",
				Generation: gen,
			},
			Status: schedulingv1beta1.NamespaceQueueStatus{
				State:      state,
				Conditions: conditions,
			},
		}
	}

	tests := []struct {
		name            string
		config          QueueReferenceLookup
		wantErrContains string
	}{
		{
			name:            "missing namespace queue",
			config:          &fakeQueueReferenceLookup{},
			wantErrContains: "unable to find NamespaceQueue",
		},
		{
			name: "non-open namespace queue rejected",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(1, schedulingv1beta1.QueueStateClosed, nil),
				},
			},
			wantErrContains: "state `Open`",
		},
		{
			name: "GetNamespaceQueuesByParent error propagated",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(1, schedulingv1beta1.QueueStateOpen, readyConditions(1, metav1.ConditionTrue, metav1.ConditionTrue, "", "")),
				},
				getNSQueuesByParentErr: errors.New("ns lister error"),
			},
			wantErrContains: "failed to get child NamespaceQueues",
		},
		{
			name: "namespace queue with children rejected",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(1, schedulingv1beta1.QueueStateOpen, readyConditions(1, metav1.ConditionTrue, metav1.ConditionTrue, "", "")),
				},
				childNamespaceQueues: map[string][]*schedulingv1beta1.NamespaceQueue{
					"namespace:team-a/train:team-a": {{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "child"}}},
				},
			},
			wantErrContains: "has 1 child queues",
		},
		{
			name: "ready condition false for current generation",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(2, schedulingv1beta1.QueueStateOpen, readyConditions(2, metav1.ConditionFalse, metav1.ConditionTrue, "parent not synced", "")),
				},
			},
			wantErrContains: "is not ready: parent not synced",
		},
		{
			name: "authorized condition false for current generation",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(2, schedulingv1beta1.QueueStateOpen, []metav1.Condition{
						{
							Type:               commonutil.NamespaceQueueAuthorizedCondition,
							Status:             metav1.ConditionFalse,
							ObservedGeneration: 2,
							Message:            "quota exceeded",
						},
					}),
				},
			},
			wantErrContains: "is not authorized: quota exceeded",
		},
		{
			name: "stale ready condition while authorized is current",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(2, schedulingv1beta1.QueueStateOpen, []metav1.Condition{
						{
							Type:               commonutil.NamespaceQueueReadyCondition,
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 1,
							Message:            "old generation ready",
						},
						{
							Type:               commonutil.NamespaceQueueAuthorizedCondition,
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 2,
						},
					}),
				},
			},
			wantErrContains: "is not ready: old generation ready",
		},
		{
			name: "valid open ready authorized leaf namespace queue succeeds",
			config: &fakeQueueReferenceLookup{
				namespaceQueues: map[string]*schedulingv1beta1.NamespaceQueue{
					"team-a/train": makeNSQueue(3, schedulingv1beta1.QueueStateOpen, readyConditions(3, metav1.ConditionTrue, metav1.ConditionTrue, "", "")),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NamespaceQueue, true)
			err := ValidateWorkloadQueueReference("team-a", "namespace/train", "", tt.config, QueueReferenceValidationOptions{})
			if tt.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("ValidateWorkloadQueueReference() error = %v, want substring %q", err, tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateWorkloadQueueReference() unexpected error: %v", err)
			}
		})
	}
}
