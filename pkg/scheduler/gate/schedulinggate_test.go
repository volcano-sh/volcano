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

package gate

import (
	"context"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"

	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
)

func TestSchGateManagerPolicySyncLifecycle(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "policy-pod",
			Namespace:   "default",
			UID:         types.UID("pod-1"),
			Annotations: map[string]string{scheduling.PodGroupPolicyRequiredRevisionAnnotationKey: "revision-1"},
		},
		Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}}},
	}
	client := kubefake.NewSimpleClientset(pod)
	manager := NewSchGateManager(client, 1)
	task := api.NewTaskInfo(pod)

	if manager.EnqueuePolicySync(task) {
		t.Fatal("EnqueuePolicySync accepted an operation before Start")
	}
	manager.Start()
	defer manager.Stop()
	if !manager.EnqueuePolicySync(task) {
		t.Fatal("EnqueuePolicySync rejected a valid operation")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		updated, err := client.CoreV1().Pods("default").Get(context.Background(), "policy-pod", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get pod: %v", err)
		}
		if !api.HasPodGroupPolicySyncGate(updated) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("policy synchronization gate was not removed")
}

func TestSchGateManagerRejectsEnqueueAfterStop(t *testing.T) {
	client := kubefake.NewSimpleClientset()
	manager := NewSchGateManager(client, 1)
	manager.Start()
	manager.Stop()

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "policy-pod",
		Namespace: "default",
		Annotations: map[string]string{
			scheduling.PodGroupPolicyRequiredRevisionAnnotationKey: "revision-1",
		},
	}, Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}}}}
	if manager.EnqueuePolicySync(api.NewTaskInfo(pod)) {
		t.Fatal("EnqueuePolicySync accepted an operation after Stop")
	}
}
