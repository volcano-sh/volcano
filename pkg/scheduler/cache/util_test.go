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

package cache

import (
	"context"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes/fake"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/features"
)

func TestResolveQueueReference(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NamespaceQueue, true)
	tests := []struct {
		name      string
		namespace string
		reference string
		defaultQ  string
		want      string
		wantErr   bool
	}{
		{name: "cluster", namespace: "team-a", reference: "compute", want: "compute"},
		{name: "namespace", namespace: "team-a", reference: "namespace/compute", want: "team-a/compute"},
		{name: "default", namespace: "team-a", defaultQ: "compute", want: "compute"},
		{name: "invalid namespace reference", namespace: "team-a", reference: "namespace/", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveQueueReference(tt.namespace, tt.reference, tt.defaultQ)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr = %t", err, tt.wantErr)
			}
			if !tt.wantErr && string(got) != tt.want {
				t.Fatalf("QueueID = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveQueueReferenceRejectsNamespaceQueueWhenDisabled(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NamespaceQueue, false)
	if _, err := resolveQueueReference("team-a", "namespace/compute", ""); err == nil {
		t.Fatal("accepted NamespaceQueue reference while feature gate is disabled")
	}
}

func TestRemoveVolcanoSchGate(t *testing.T) {
	tests := []struct {
		name         string
		initialGates []v1.PodSchedulingGate
		want         []v1.PodSchedulingGate
	}{
		{
			name: "remove volcano gate from pod with only volcano gate",
			initialGates: []v1.PodSchedulingGate{
				{Name: scheduling.QueueAllocationGateKey},
			},
			want: nil,
		},
		{
			name: "remove volcano gate from pod with multiple gates",
			initialGates: []v1.PodSchedulingGate{
				{Name: "some-other-gate"},
				{Name: scheduling.QueueAllocationGateKey},
				{Name: "another-custom-gate"},
			},
			want: []v1.PodSchedulingGate{
				{Name: "some-other-gate"},
				{Name: "another-custom-gate"},
			},
		},
		{
			name: "idempotent: pod without volcano gate",
			initialGates: []v1.PodSchedulingGate{
				{Name: "some-other-gate"},
			},
			want: []v1.PodSchedulingGate{
				{Name: "some-other-gate"},
			},
		},
		{
			name:         "idempotent: pod with nil gates",
			initialGates: nil,
			want:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 1. Setup the initial Pod
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: v1.PodSpec{
					SchedulingGates: tt.initialGates,
				},
			}

			kubeClient := fake.NewSimpleClientset(pod)

			err := RemoveVolcanoSchGate(kubeClient, pod.Namespace, pod.Name)
			if err != nil {
				t.Fatalf("RemoveVolcanoSchGate returned an unexpected error: %v", err)
			}

			updatedPod, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to fetch updated pod: %v", err)
			}

			if len(updatedPod.Spec.SchedulingGates) != len(tt.want) {
				t.Fatalf("Expected %d gates, got %d", len(tt.want), len(updatedPod.Spec.SchedulingGates))
			}

			for i, expectedGate := range tt.want {
				if updatedPod.Spec.SchedulingGates[i].Name != expectedGate.Name {
					t.Errorf("Mismatch at index %d: expected gate %q, got %q",
						i, expectedGate.Name, updatedPod.Spec.SchedulingGates[i].Name)
				}
			}
		})
	}
}

func TestRemoveVolcanoPolicySyncGate(t *testing.T) {
	tests := []struct {
		name             string
		pod              *v1.Pod
		expectedUID      types.UID
		expectedRevision string
		wantGates        []v1.PodSchedulingGate
		wantErrContains  string
	}{
		{
			name: "removes only the policy gate",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "policy-pod",
					Namespace:   "default",
					UID:         types.UID("pod-1"),
					Annotations: map[string]string{scheduling.PodGroupPolicyRequiredRevisionAnnotationKey: "7"},
				},
				Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{
					{Name: "example.com/other"},
					{Name: scheduling.PodGroupPolicySyncGateKey},
				}},
			},
			expectedUID:      types.UID("pod-1"),
			expectedRevision: "7",
			wantGates:        []v1.PodSchedulingGate{{Name: "example.com/other"}},
		},
		{
			name: "revision mismatch leaves pod unchanged",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "policy-pod",
					Namespace:   "default",
					UID:         types.UID("pod-1"),
					Annotations: map[string]string{scheduling.PodGroupPolicyRequiredRevisionAnnotationKey: "8"},
				},
				Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}}},
			},
			expectedUID:      types.UID("pod-1"),
			expectedRevision: "7",
			wantGates:        []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}},
		},
		{
			name: "uid mismatch rejects update",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "policy-pod",
					Namespace:   "default",
					UID:         types.UID("replacement"),
					Annotations: map[string]string{scheduling.PodGroupPolicyRequiredRevisionAnnotationKey: "7"},
				},
				Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}}},
			},
			expectedUID:      types.UID("pod-1"),
			expectedRevision: "7",
			wantGates:        []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}},
			wantErrContains:  "was replaced",
		},
		{
			name:             "missing pod is idempotent",
			expectedUID:      types.UID("pod-1"),
			expectedRevision: "7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var kubeClient *fake.Clientset
			if tt.pod != nil {
				kubeClient = fake.NewSimpleClientset(tt.pod)
			} else {
				kubeClient = fake.NewSimpleClientset()
			}

			err := RemoveVolcanoPolicySyncGate(kubeClient, "default", "policy-pod", tt.expectedUID, tt.expectedRevision)
			if tt.wantErrContains == "" {
				if err != nil {
					t.Fatalf("RemoveVolcanoPolicySyncGate returned an unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantErrContains)
			}

			if tt.pod == nil {
				return
			}
			updatedPod, err := kubeClient.CoreV1().Pods("default").Get(context.Background(), "policy-pod", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to fetch updated pod: %v", err)
			}
			if len(updatedPod.Spec.SchedulingGates) != len(tt.wantGates) {
				t.Fatalf("gates = %v, want %v", updatedPod.Spec.SchedulingGates, tt.wantGates)
			}
			for i := range tt.wantGates {
				if updatedPod.Spec.SchedulingGates[i].Name != tt.wantGates[i].Name {
					t.Errorf("gate %d = %q, want %q", i, updatedPod.Spec.SchedulingGates[i].Name, tt.wantGates[i].Name)
				}
			}
		})
	}
}
