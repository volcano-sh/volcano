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

package hintprovider

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/deviceclass/extendedresourcecache"
	"k8s.io/klog/v2/ktesting"
	fwk "k8s.io/kube-scheduler/framework"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
)

func TestResourceFitPodHint(t *testing.T) {
	targetPod := podWithCPU("target", "2")
	task := api.NewTaskInfo(targetPod)
	job := api.NewJobInfo("job", task)
	rejection := unschedulable.Rejection{Tasks: []api.TaskID{task.UID}}

	tests := []struct {
		name     string
		oldPod   *v1.Pod
		newPod   *v1.Pod
		expected unschedulable.HintResult
	}{
		{
			name:     "scheduled pod deletion frees resources",
			oldPod:   scheduledPodWithCPU("deleted", "1"),
			expected: unschedulable.HintWakeup,
		},
		{
			name:     "unscheduled pod deletion does not free node resources",
			oldPod:   podWithCPU("deleted", "1"),
			expected: unschedulable.HintSkip,
		},
		{
			name:     "rejected pending pod deletion changes the job",
			oldPod:   podWithCPU("target", "2"),
			expected: unschedulable.HintWakeup,
		},
		{
			name:     "rejected pending pod request decreases",
			oldPod:   podWithCPU("target", "2"),
			newPod:   podWithCPU("target", "1"),
			expected: unschedulable.HintWakeup,
		},
		{
			name:     "scheduled pod request decreases",
			oldPod:   scheduledPodWithCPU("resized", "2"),
			newPod:   scheduledPodWithCPU("resized", "1"),
			expected: unschedulable.HintWakeup,
		},
		{
			name:     "scheduled pod update does not change resources",
			oldPod:   scheduledPodWithCPU("updated", "1"),
			newPod:   scheduledPodWithCPU("updated", "1"),
			expected: unschedulable.HintSkip,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var newObj any
			if test.newPod != nil {
				newObj = test.newPod
			}
			result, err := resourceFitPodHint(job, rejection, test.oldPod, newObj)
			if err != nil {
				t.Fatalf("resourceFitPodHint() error = %v", err)
			}
			if result != test.expected {
				t.Fatalf("resourceFitPodHint() = %v, want %v", result, test.expected)
			}
		})
	}
}

func TestResourceFitNodeHint(t *testing.T) {
	task := api.NewTaskInfo(podWithCPU("target", "2"))
	job := api.NewJobInfo("job", task)
	rejection := unschedulable.Rejection{Tasks: []api.TaskID{task.UID}}

	oldNode := nodeWithResources("1", "1Gi")
	tests := []struct {
		name   string
		oldObj any
		newObj any
		want   unschedulable.HintResult
	}{
		{
			name:   "CPU increase makes rejected task fit",
			oldObj: oldNode,
			newObj: nodeWithResources("2", "1Gi"),
			want:   unschedulable.HintWakeup,
		},
		{
			name:   "CPU increase remains insufficient",
			oldObj: oldNode,
			newObj: nodeWithResources("1500m", "1Gi"),
			want:   unschedulable.HintSkip,
		},
		{
			name:   "unrequested resource increase is skipped",
			oldObj: oldNode,
			newObj: nodeWithResources("1", "2Gi"),
			want:   unschedulable.HintSkip,
		},
		{
			name:   "new Node cannot fit rejected task",
			newObj: oldNode,
			want:   unschedulable.HintSkip,
		},
		{
			name:   "new Node can fit rejected task",
			newObj: nodeWithResources("2", "1Gi"),
			want:   unschedulable.HintWakeup,
		},
		{
			name:   "oversubscription annotation increase makes rejected task fit",
			oldObj: nodeWithOversubscriptionCPU("1", "0"),
			newObj: nodeWithOversubscriptionCPU("1", "1000"),
			want:   unschedulable.HintWakeup,
		},
		{
			name:   "new Node oversubscription makes rejected task fit",
			newObj: nodeWithOversubscriptionCPU("1", "1000"),
			want:   unschedulable.HintWakeup,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := (&ResourceFitHintProvider{}).resourceFitNodeHint(job, rejection, test.oldObj, test.newObj)
			if err != nil {
				t.Fatalf("resourceFitNodeHint() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("resourceFitNodeHint() = %v, want %v", got, test.want)
			}
		})
	}
}

// TestResourceFitNodeHintWithDRAExtendedResource covers KEP-5004: a node without allocatable for an
// extended resource that is mapped to a DeviceClass can fit the rejected task, so node events must wake it.
func TestResourceFitNodeHintWithDRAExtendedResource(t *testing.T) {
	const gpu v1.ResourceName = "nvidia.com/gpu"
	pod := podWithCPU("target", "1")
	pod.Spec.Containers[0].Resources.Requests[gpu] = resource.MustParse("1")
	task := api.NewTaskInfo(pod)
	job := api.NewJobInfo("job", task)
	rejection := unschedulable.Rejection{Tasks: []api.TaskID{task.UID}}

	mapGPU := []v1.ResourceName{gpu}
	draOnlyNode := nodeWithResources("2", "1Gi")
	gpuNode := nodeWithResources("2", "1Gi")
	gpuNode.Status.Allocatable[gpu] = resource.MustParse("1")

	tests := []struct {
		name   string
		mapped []v1.ResourceName
		oldObj any
		newObj any
		want   unschedulable.HintResult
	}{
		{
			name:   "new DRA-only node can fit the pod once the DRA resource is excluded",
			mapped: mapGPU,
			newObj: draOnlyNode,
			want:   unschedulable.HintWakeup,
		},
		{
			name:   "new DRA-only node without a DeviceClass mapping cannot fit the pod",
			newObj: draOnlyNode,
			want:   unschedulable.HintSkip,
		},
		{
			name:   "new node advertising the resource still fits through normal accounting",
			mapped: mapGPU,
			newObj: gpuNode,
			want:   unschedulable.HintWakeup,
		},
		{
			name:   "CPU increase on a DRA-only node wakes the pod",
			mapped: mapGPU,
			oldObj: nodeWithResources("0", "1Gi"),
			newObj: draOnlyNode,
			want:   unschedulable.HintWakeup,
		},
		{
			name:   "CPU increase on a DRA-only node without a DeviceClass mapping is skipped",
			oldObj: nodeWithResources("0", "1Gi"),
			newObj: draOnlyNode,
			want:   unschedulable.HintSkip,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := &ResourceFitHintProvider{DRAResolver: newTestDRAResolver(t, test.mapped...)}

			got, err := provider.resourceFitNodeHint(job, rejection, test.oldObj, test.newObj)
			if err != nil {
				t.Fatalf("resourceFitNodeHint() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("resourceFitNodeHint() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestResourceFitHintsWakeWhenRejectedTaskIsMissing(t *testing.T) {
	task := api.NewTaskInfo(podWithCPU("target", "3"))
	job := api.NewJobInfo("job", task)
	oneCPU := api.NewResource(v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
	twoCPUs := api.NewResource(v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")})
	hints := []struct {
		name string
		hint func(unschedulable.Rejection) unschedulable.HintResult
	}{
		{
			name: "new Node",
			hint: func(rejection unschedulable.Rejection) unschedulable.HintResult {
				return newNodeFitHint(job, rejection, nil, nil, twoCPUs)
			},
		},
		{
			name: "Pod resource release",
			hint: func(rejection unschedulable.Rejection) unschedulable.HintResult {
				return resourceReleaseHint(job, rejection, twoCPUs, oneCPU)
			},
		},
		{
			name: "Node allocatable increase",
			hint: func(rejection unschedulable.Rejection) unschedulable.HintResult {
				return allocatableIncreaseHint(job, rejection, nil, nil, oneCPU, twoCPUs)
			},
		},
	}

	rejections := []struct {
		name  string
		tasks []api.TaskID
	}{
		{name: "missing task first", tasks: []api.TaskID{"missing-task", task.UID}},
		{name: "missing task last", tasks: []api.TaskID{task.UID, "missing-task"}},
	}
	for _, hint := range hints {
		for _, rejection := range rejections {
			t.Run(hint.name+"/"+rejection.name, func(t *testing.T) {
				got := hint.hint(unschedulable.Rejection{Tasks: rejection.tasks})
				if got != unschedulable.HintWakeup {
					t.Fatalf("hint result = %v, want %v for missing rejected task", got, unschedulable.HintWakeup)
				}
			})
		}
	}
}

func podWithCPU(name, cpu string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name: "container",
			Resources: v1.ResourceRequirements{Requests: v1.ResourceList{
				v1.ResourceCPU: resource.MustParse(cpu),
			}},
		}}},
	}
}

func scheduledPodWithCPU(name, cpu string) *v1.Pod {
	pod := podWithCPU(name, cpu)
	pod.Spec.NodeName = "node"
	return pod
}

func nodeWithResources(cpu, memory string) *v1.Node {
	return &v1.Node{Status: v1.NodeStatus{Allocatable: v1.ResourceList{
		v1.ResourceCPU:    resource.MustParse(cpu),
		v1.ResourceMemory: resource.MustParse(memory),
		v1.ResourcePods:   resource.MustParse("100"),
	}}}
}

func nodeWithOversubscriptionCPU(cpu, oversubscriptionMilliCPU string) *v1.Node {
	node := nodeWithResources(cpu, "1Gi")
	node.Annotations = map[string]string{api.OversubscriptionCPU: oversubscriptionMilliCPU}
	return node
}

// newTestDRAResolver returns the DeviceClass resolver used by the DRA manager, populated with one
// DeviceClass per extended resource name in mapped.
func newTestDRAResolver(t *testing.T, mapped ...v1.ResourceName) fwk.DeviceClassResolver {
	logger, _ := ktesting.NewTestContext(t)
	resolver := extendedresourcecache.NewExtendedResourceCache(logger)
	for _, name := range mapped {
		resourceName := string(name)
		resolver.OnAdd(&resourceapi.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: "class-" + resourceName},
			Spec:       resourceapi.DeviceClassSpec{ExtendedResourceName: &resourceName},
		}, true)
	}
	return resolver
}
