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

package hintutil

import (
	"context"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	fwk "k8s.io/kube-scheduler/framework"

	"volcano.sh/apis/pkg/apis/scheduling"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
)

func TestNodeHint(t *testing.T) {
	node := func(cpu, memory string) *v1.Node {
		return &v1.Node{Status: v1.NodeStatus{Allocatable: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse(cpu),
			v1.ResourceMemory: resource.MustParse(memory),
		}}}
	}
	taskRequest := api.NewResource(v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
	task := &api.TaskInfo{UID: "task", Resreq: taskRequest.Clone(), InitResreq: taskRequest}
	taskJob := api.NewJobInfo("job", task)
	taskRejection := unschedulable.Rejection{Source: unschedulable.RejectionAllocatable, Tasks: []api.TaskID{task.UID}}
	enqueueJob := api.NewJobInfo("enqueue-job")
	enqueueJob.PodGroup = &api.PodGroup{PodGroup: scheduling.PodGroup{Spec: scheduling.PodGroupSpec{
		MinResources: &v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
	}}}

	tests := []struct {
		name      string
		job       *api.JobInfo
		rejection unschedulable.Rejection
		oldNode   *v1.Node
		newNode   *v1.Node
		want      unschedulable.HintResult
	}{
		{name: "Node Add with requested CPU wakes task rejection", job: taskJob, rejection: taskRejection, newNode: node("1", "1Gi"), want: unschedulable.HintWakeup},
		{name: "requested CPU increase wakes task rejection", job: taskJob, rejection: taskRejection, oldNode: node("1", "1Gi"), newNode: node("2", "1Gi"), want: unschedulable.HintWakeup},
		{name: "requested CPU decrease is skipped", job: taskJob, rejection: taskRejection, oldNode: node("2", "1Gi"), newNode: node("1", "1Gi"), want: unschedulable.HintSkip},
		{name: "unrequested memory increase is skipped", job: taskJob, rejection: taskRejection, oldNode: node("1", "1Gi"), newNode: node("1", "2Gi"), want: unschedulable.HintSkip},
		{name: "MinResources CPU increase wakes enqueue rejection", job: enqueueJob, rejection: unschedulable.Rejection{Source: unschedulable.RejectionEnqueue}, oldNode: node("1", "1Gi"), newNode: node("2", "1Gi"), want: unschedulable.HintWakeup},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := NodeHint(test.job, test.rejection, test.oldNode, test.newNode)
			if err != nil {
				t.Fatalf("NodeHint() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("NodeHint() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestUsageReleasedForRequest(t *testing.T) {
	request := api.NewResource(v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
	usage := func(cpu, memory string) *api.Resource {
		return api.NewResource(v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse(cpu),
			v1.ResourceMemory: resource.MustParse(memory),
		})
	}

	tests := []struct {
		name     string
		oldUsage *api.Resource
		newUsage *api.Resource
		want     bool
	}{
		{name: "requested CPU released", oldUsage: usage("2", "1Gi"), newUsage: usage("1", "1Gi"), want: true},
		{name: "full release on deletion", oldUsage: usage("2", "1Gi"), newUsage: api.EmptyResource(), want: true},
		{name: "only unrequested memory released", oldUsage: usage("1", "2Gi"), newUsage: usage("1", "1Gi"), want: false},
		{name: "no release", oldUsage: usage("1", "1Gi"), newUsage: usage("1", "1Gi"), want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := UsageReleasedForRequest(request, test.oldUsage, test.newUsage); got != test.want {
				t.Fatalf("UsageReleasedForRequest() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestResourceLimitRelaxed(t *testing.T) {
	resources := func(values map[v1.ResourceName]string) v1.ResourceList {
		result := make(v1.ResourceList, len(values))
		for name, value := range values {
			result[name] = resource.MustParse(value)
		}
		return result
	}

	tests := []struct {
		name     string
		oldLimit v1.ResourceList
		newLimit v1.ResourceList
		want     bool
	}{
		{
			name:     "increasing an existing limit is relaxed",
			oldLimit: resources(map[v1.ResourceName]string{v1.ResourceCPU: "1"}),
			newLimit: resources(map[v1.ResourceName]string{v1.ResourceCPU: "2"}),
			want:     true,
		},
		{
			name:     "removing an existing limit is relaxed",
			oldLimit: resources(map[v1.ResourceName]string{v1.ResourceCPU: "1"}),
			newLimit: v1.ResourceList{},
			want:     true,
		},
		{
			name:     "adding a new limit is not relaxed",
			oldLimit: v1.ResourceList{},
			newLimit: resources(map[v1.ResourceName]string{v1.ResourceCPU: "10"}),
		},
		{
			name: "adding one limit while retaining another is not relaxed",
			oldLimit: resources(map[v1.ResourceName]string{
				v1.ResourceMemory: "1Gi",
			}),
			newLimit: resources(map[v1.ResourceName]string{
				v1.ResourceCPU:    "10",
				v1.ResourceMemory: "1Gi",
			}),
		},
		{
			name:     "decreasing an existing limit is not relaxed",
			oldLimit: resources(map[v1.ResourceName]string{v1.ResourceCPU: "2"}),
			newLimit: resources(map[v1.ResourceName]string{v1.ResourceCPU: "1"}),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ResourceLimitRelaxed(test.oldLimit, test.newLimit); got != test.want {
				t.Fatalf("ResourceLimitRelaxed() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPodGroupReleasedQuota(t *testing.T) {
	pg := func(queue string, phase scheduling.PodGroupPhase) *api.PodGroup {
		return &api.PodGroup{PodGroup: scheduling.PodGroup{
			Spec:   scheduling.PodGroupSpec{Queue: queue},
			Status: scheduling.PodGroupStatus{Phase: phase},
		}}
	}

	tests := []struct {
		name  string
		oldPg *api.PodGroup
		newPg *api.PodGroup
		want  bool
	}{
		{name: "leaves consuming phase", oldPg: pg("q", scheduling.PodGroupRunning), newPg: pg("q", scheduling.PodGroupCompleted), want: true},
		{name: "moves to another queue", oldPg: pg("q", scheduling.PodGroupRunning), newPg: pg("other", scheduling.PodGroupRunning), want: true},
		{name: "stays consuming in same queue", oldPg: pg("q", scheduling.PodGroupRunning), newPg: pg("q", scheduling.PodGroupInqueue), want: false},
		{name: "was not consuming", oldPg: pg("q", scheduling.PodGroupPending), newPg: pg("q", scheduling.PodGroupRunning), want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PodGroupReleasedQuota(test.oldPg, test.newPg); got != test.want {
				t.Fatalf("PodGroupReleasedQuota() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestResourceProviderEvents(t *testing.T) {
	events, err := NewResourceProvider().EventsToRegister(context.Background())
	if err != nil {
		t.Fatalf("EventsToRegister() error = %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("EventsToRegister() returned %d events, want 3", len(events))
	}
	if events[0].Event.Resource != fwk.Node || events[1].Event.Resource != fwk.Pod || events[2].Event.Resource != unschedulable.PodGroupEvent {
		t.Fatalf("unexpected event resources: %#v", events)
	}
}

func TestPodHint(t *testing.T) {
	request := api.NewResource(v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
	task := &api.TaskInfo{UID: "task", Resreq: request.Clone(), InitResreq: request}
	job := api.NewJobInfo("job", task)
	rejection := unschedulable.Rejection{Source: unschedulable.RejectionPredicate, Tasks: []api.TaskID{task.UID}}
	pod := func(cpu string) *v1.Pod {
		return &v1.Pod{Spec: v1.PodSpec{Containers: []v1.Container{{
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)}},
		}}}}
	}

	tests := []struct {
		name   string
		oldPod *v1.Pod
		newPod *v1.Pod
		want   unschedulable.HintResult
	}{
		{name: "requested CPU released on delete", oldPod: pod("2"), want: unschedulable.HintWakeup},
		{name: "requested CPU released on scale down", oldPod: pod("2"), newPod: pod("1"), want: unschedulable.HintWakeup},
		{name: "unrelated memory release is skipped", oldPod: &v1.Pod{Spec: v1.PodSpec{Containers: []v1.Container{{
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("1Gi")}},
		}}}}, want: unschedulable.HintSkip},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := PodHint(job, rejection, test.oldPod, test.newPod)
			if err != nil {
				t.Fatalf("PodHint() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("PodHint() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPodGroupHint(t *testing.T) {
	enqueueJob := api.NewJobInfo("enqueue-job")
	enqueueJob.PodGroup = &api.PodGroup{PodGroup: scheduling.PodGroup{Spec: scheduling.PodGroupSpec{
		MinResources: &v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
	}}}
	rejection := unschedulable.Rejection{Source: unschedulable.RejectionEnqueue}
	pg := func(phase scheduling.PodGroupPhase) *api.PodGroup {
		return &api.PodGroup{PodGroup: scheduling.PodGroup{
			Spec:   scheduling.PodGroupSpec{MinResources: &v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}},
			Status: scheduling.PodGroupStatus{Phase: phase},
		}}
	}

	got, err := PodGroupHint(enqueueJob, rejection, pg(scheduling.PodGroupRunning), nil)
	if err != nil {
		t.Fatalf("PodGroupHint() error = %v", err)
	}
	if got != unschedulable.HintWakeup {
		t.Fatalf("PodGroupHint() = %v, want %v", got, unschedulable.HintWakeup)
	}

	got, err = PodGroupHint(enqueueJob, rejection, pg(scheduling.PodGroupPending), nil)
	if err != nil {
		t.Fatalf("PodGroupHint() error = %v", err)
	}
	if got != unschedulable.HintSkip {
		t.Fatalf("PodGroupHint() = %v, want %v", got, unschedulable.HintSkip)
	}
}
