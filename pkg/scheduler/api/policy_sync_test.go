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

package api

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	scheduling "volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
)

func TestPodGroupPolicySyncHelpers(t *testing.T) {
	pg := &PodGroup{PodGroup: scheduling.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				schedulingv1beta1.PodGroupPolicyRevisionAnnotationKey: "revision-2",
			},
		},
	}}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{
			schedulingv1beta1.PodGroupPolicyRequiredRevisionAnnotationKey: "revision-2",
		},
	}, Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{
		{Name: "example.com/other"},
		{Name: schedulingv1beta1.PodGroupPolicySyncGateKey},
	}}}

	if got := PodGroupPolicyRevision(pg); got != "revision-2" {
		t.Fatalf("PodGroupPolicyRevision = %q, want revision-2", got)
	}
	if got := PodGroupPolicyRequiredRevision(pod); got != "revision-2" {
		t.Fatalf("PodGroupPolicyRequiredRevision = %q, want revision-2", got)
	}
	if !HasPodGroupPolicySyncGate(pod) {
		t.Fatal("HasPodGroupPolicySyncGate = false, want true")
	}
	if HasPodGroupPolicySyncGate(&v1.Pod{}) {
		t.Fatal("HasPodGroupPolicySyncGate returned true for a pod without the gate")
	}

	withoutRevision := &PodGroup{PodGroup: scheduling.PodGroup{
		ObjectMeta: metav1.ObjectMeta{Generation: 3},
	}}
	if got := PodGroupPolicyRevision(withoutRevision); got != "" {
		t.Fatalf("PodGroupPolicyRevision without annotation = %q, want empty", got)
	}
}

func TestTaskInfoClonePreservesPolicySyncBlocked(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "policy-pod",
		Namespace: "default",
		UID:       "pod-1",
	}}
	task := NewTaskInfo(pod)
	task.PolicySyncBlocked = true
	clone := task.Clone()
	if !clone.PolicySyncBlocked {
		t.Fatal("TaskInfo.Clone did not preserve PolicySyncBlocked")
	}
}

func TestGetSchGatedPodResourcesIncludesPolicyBlockedTasks(t *testing.T) {
	task := &TaskInfo{
		UID:               "task-1",
		Resreq:            &Resource{MilliCPU: 1000},
		InitResreq:        &Resource{MilliCPU: 1000},
		PolicySyncBlocked: true,
		Pod:               &v1.Pod{},
		NumaInfo:          &TopologyInfo{ResMap: map[int]v1.ResourceList{}},
		TransactionContext: TransactionContext{
			Status: Pending,
		},
	}
	job := &JobInfo{Tasks: TasksMap{task.UID: task}}
	if got := job.GetSchGatedPodResources().MilliCPU; got != 1000 {
		t.Fatalf("policy-blocked resources = %v, want 1000", got)
	}
	job.TaskStatusIndex = map[TaskStatus]TasksMap{Pending: {task.UID: task}}
	if got := job.PendingBestEffortTaskNum(); got != 0 {
		t.Fatalf("policy-blocked best-effort tasks = %d, want 0", got)
	}
	subJob := &SubJobInfo{MinAvailable: 1, Tasks: TasksMap{task.UID: task}, TaskStatusIndex: map[TaskStatus]TasksMap{Pending: {task.UID: task}}}
	if got := subJob.PendingBestEffortTaskNum(); got != 0 {
		t.Fatalf("policy-blocked sub-job best-effort tasks = %d, want 0", got)
	}

	queueGatedTask := task.Clone()
	queueGatedTask.UID = "task-2"
	queueGatedTask.PolicySyncBlocked = false
	queueGatedTask.SchGated = true
	queueGatedTask.Pod = &v1.Pod{Spec: v1.PodSpec{SchedulingGates: []v1.PodSchedulingGate{{Name: schedulingv1beta1.QueueAllocationGateKey}}}}
	job.Tasks[queueGatedTask.UID] = queueGatedTask
	if got := job.GetSchGatedPodResources().MilliCPU; got != 1000 {
		t.Fatalf("queue-only gated resources = %v, want only policy-blocked 1000", got)
	}
}
