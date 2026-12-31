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

package resourcefit

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
)

func makeResource(cpu, mem string, scalars map[v1.ResourceName]string) *api.Resource {
	rl := v1.ResourceList{}
	if cpu != "" {
		rl[v1.ResourceCPU] = resource.MustParse(cpu)
	}
	if mem != "" {
		rl[v1.ResourceMemory] = resource.MustParse(mem)
	}
	for name, val := range scalars {
		rl[name] = resource.MustParse(val)
	}
	return api.NewResource(rl)
}

func makePodWithResources(uid, nodeName, cpu, mem string, scalars map[v1.ResourceName]string) *v1.Pod {
	req := v1.ResourceList{}
	if cpu != "" {
		req[v1.ResourceCPU] = resource.MustParse(cpu)
	}
	if mem != "" {
		req[v1.ResourceMemory] = resource.MustParse(mem)
	}
	for name, val := range scalars {
		req[name] = resource.MustParse(val)
	}
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uid),
			Namespace: "default",
			Name:      uid,
		},
		Spec: v1.PodSpec{
			NodeName: nodeName,
			Containers: []v1.Container{
				{
					Name: "app",
					Resources: v1.ResourceRequirements{
						Requests: req,
					},
				},
			},
		},
	}
}

func makeNode(name, cpu, mem string, scalars map[v1.ResourceName]string) *v1.Node {
	alloc := v1.ResourceList{}
	if cpu != "" {
		alloc[v1.ResourceCPU] = resource.MustParse(cpu)
	}
	if mem != "" {
		alloc[v1.ResourceMemory] = resource.MustParse(mem)
	}
	for name, val := range scalars {
		alloc[name] = resource.MustParse(val)
	}
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: v1.NodeStatus{
			Allocatable: alloc,
		},
	}
}

func TestRejectionKeys(t *testing.T) {
	task := &api.TaskInfo{
		UID:        "task-1",
		InitResreq: makeResource("2", "4Gi", nil),
	}
	nodes := map[string]*api.NodeInfo{
		"node-a": {
			Name:        "node-a",
			Allocatable: makeResource("4", "8Gi", nil),
		},
		"node-b": {
			Name:        "node-b",
			Allocatable: makeResource("1", "8Gi", nil),
		},
	}

	t.Run("nil inputs return false", func(t *testing.T) {
		if keys, ok := RejectionKeys(nil, api.NewFitErrors(), nodes); ok || keys != nil {
			t.Fatalf("RejectionKeys(nil task) = (%v, %t), want (nil, false)", keys, ok)
		}
		if keys, ok := RejectionKeys(&api.TaskInfo{UID: "t"}, api.NewFitErrors(), nodes); ok || keys != nil {
			t.Fatalf("RejectionKeys(nil InitResreq) = (%v, %t), want (nil, false)", keys, ok)
		}
		if keys, ok := RejectionKeys(task, nil, nodes); ok || keys != nil {
			t.Fatalf("RejectionKeys(nil fitErrors) = (%v, %t), want (nil, false)", keys, ok)
		}
	})

	t.Run("no provider errors returns false", func(t *testing.T) {
		fitErrs := api.NewFitErrors()
		fitErrs.SetNodeError("node-a", api.NewFitErrWithStatus(task, nodes["node-a"], &api.Status{
			Code:   api.Unschedulable,
			Plugin: "other-plugin",
		}))
		if keys, ok := RejectionKeys(task, fitErrs, nodes); ok || keys != nil {
			t.Fatalf("RejectionKeys() = (%v, %t), want (nil, false)", keys, ok)
		}
	})

	t.Run("empty insufficient resource dimensions fails open", func(t *testing.T) {
		fitErrs := api.NewFitErrors()
		fitErrs.SetNodeError("node-a", api.NewFitErrWithStatus(task, nodes["node-a"], &api.Status{
			Code:   api.Unschedulable,
			Plugin: ProviderName,
		}))
		if keys, ok := RejectionKeys(task, fitErrs, nodes); ok || keys != nil {
			t.Fatalf("RejectionKeys() = (%v, %t), want (nil, false)", keys, ok)
		}
	})

	t.Run("missing node returns false", func(t *testing.T) {
		fitErrs := api.NewFitErrors()
		fitErrs.SetNodeError("node-missing", api.NewFitErrWithStatus(task, &api.NodeInfo{Name: "node-missing"}, &api.Status{
			Code:                  api.Unschedulable,
			Plugin:                ProviderName,
			InsufficientResources: []string{"cpu"},
		}))
		if keys, ok := RejectionKeys(task, fitErrs, nodes); ok || keys != nil {
			t.Fatalf("RejectionKeys() = (%v, %t), want (nil, false)", keys, ok)
		}
	})

	t.Run("emits sorted pod-release and node-growth keys based on node allocatable", func(t *testing.T) {
		fitErrs := api.NewFitErrors()
		fitErrs.SetNodeError("node-a", api.NewFitErrWithStatus(task, nodes["node-a"], &api.Status{
			Code:                  api.Unschedulable,
			Plugin:                ProviderName,
			InsufficientResources: []string{"cpu"},
		}))
		fitErrs.SetNodeError("node-b", api.NewFitErrWithStatus(task, nodes["node-b"], &api.Status{
			Code:                  api.Unschedulable,
			Plugin:                ProviderName,
			InsufficientResources: []string{"cpu"},
		}))

		got, ok := RejectionKeys(task, fitErrs, nodes)
		if !ok {
			t.Fatalf("RejectionKeys() ok = false, want true")
		}
		want := []unschedulable.HintKey{
			NodeGrowthKey("node-a", "cpu"),
			NodeGrowthKey("node-b", "cpu"),
			PodReleaseKey("node-a", "cpu"),
			RejectedTaskKey("task-1"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("RejectionKeys() = %v, want %v", got, want)
		}
	})

	t.Run("exceeding MaxHintKeysPerPluginEvent returns false", func(t *testing.T) {
		fitErrs := api.NewFitErrors()
		manyNodes := make(map[string]*api.NodeInfo)
		for i := range unschedulable.MaxHintKeysPerPluginEvent + 1 {
			name := fmt.Sprintf("node-%03d", i)
			nodeInfo := &api.NodeInfo{
				Name:        name,
				Allocatable: makeResource("4", "8Gi", nil),
			}
			manyNodes[name] = nodeInfo
			fitErrs.SetNodeError(name, api.NewFitErrWithStatus(task, nodeInfo, &api.Status{
				Code:                  api.Unschedulable,
				Plugin:                ProviderName,
				InsufficientResources: []string{"cpu"},
			}))
		}
		if keys, ok := RejectionKeys(task, fitErrs, manyNodes); ok || keys != nil {
			t.Fatalf("RejectionKeys() over limit = (%v, %t), want (nil, false)", keys, ok)
		}
	})
}

func TestPodReleaseKeys(t *testing.T) {
	t.Run("PodReleaseJobKeys", func(t *testing.T) {
		if _, err := PodReleaseJobKeys(nil, unschedulable.Rejection{}); err == nil {
			t.Fatal("PodReleaseJobKeys() expected error for empty HintKeys")
		}
		got, err := PodReleaseJobKeys(nil, unschedulable.Rejection{
			HintKeys: []unschedulable.HintKey{
				NodeGrowthKey("node-a", "cpu"),
				PodReleaseKey("node-a", "cpu"),
				RejectedTaskKey("task-1"),
			},
		})
		if err != nil {
			t.Fatalf("PodReleaseJobKeys() unexpected error: %v", err)
		}
		want := []unschedulable.HintKey{
			PodReleaseKey("node-a", "cpu"),
			RejectedTaskKey("task-1"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("PodReleaseJobKeys() = %v, want %v", got, want)
		}
	})

	t.Run("PodReleaseEventKeys", func(t *testing.T) {
		if _, err := PodReleaseEventKeys("not-a-pod", nil); err == nil {
			t.Fatal("expected error for invalid oldObj")
		}

		pendingPod := makePodWithResources("pod-pending", "", "1", "1Gi", nil)
		got, err := PodReleaseEventKeys(pendingPod, nil)
		if err != nil {
			t.Fatalf("unexpected error for pending pod: %v", err)
		}
		if want := []unschedulable.HintKey{RejectedTaskKey("pod-pending")}; !reflect.DeepEqual(got, want) {
			t.Fatalf("pending pod keys = %v, want %v", got, want)
		}

		scheduledPod := makePodWithResources("pod-1", "node-a", "2", "4Gi", map[v1.ResourceName]string{"nvidia.com/gpu": "1"})
		if _, err := PodReleaseEventKeys(scheduledPod, "not-a-pod"); err == nil {
			t.Fatal("expected error for invalid newObj")
		}

		got, err = PodReleaseEventKeys(scheduledPod, nil)
		if err != nil {
			t.Fatalf("unexpected error for deleted pod: %v", err)
		}
		sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
		wantDeleted := []unschedulable.HintKey{
			PodReleaseKey("node-a", "cpu"),
			PodReleaseKey("node-a", "memory"),
			PodReleaseKey("node-a", "nvidia.com/gpu"),
			PodReleaseKey("node-a", "pods"),
			RejectedTaskKey("pod-1"),
		}
		sort.Slice(wantDeleted, func(i, j int) bool { return wantDeleted[i] < wantDeleted[j] })
		if !reflect.DeepEqual(got, wantDeleted) {
			t.Fatalf("deleted pod keys = %v, want %v", got, wantDeleted)
		}

		scaledDownPod := makePodWithResources("pod-1", "node-a", "1", "4Gi", map[v1.ResourceName]string{"nvidia.com/gpu": "1"})
		got, err = PodReleaseEventKeys(scheduledPod, scaledDownPod)
		if err != nil {
			t.Fatalf("unexpected error for scaled-down pod: %v", err)
		}
		wantScaled := []unschedulable.HintKey{
			RejectedTaskKey("pod-1"),
			PodReleaseKey("node-a", "cpu"),
		}
		if !reflect.DeepEqual(got, wantScaled) {
			t.Fatalf("scaled-down pod keys = %v, want %v", got, wantScaled)
		}
	})
}

func TestNodeGrowthKeys(t *testing.T) {
	t.Run("NodeGrowthJobKeys", func(t *testing.T) {
		if _, err := NodeGrowthJobKeys(nil, unschedulable.Rejection{}); err == nil {
			t.Fatal("expected error for empty HintKeys")
		}
		got, err := NodeGrowthJobKeys(nil, unschedulable.Rejection{
			HintKeys: []unschedulable.HintKey{
				NodeGrowthKey("node-a", "cpu"),
				PodReleaseKey("node-a", "cpu"),
				RejectedTaskKey("task-1"),
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []unschedulable.HintKey{NodeGrowthKey("node-a", "cpu")}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("NodeGrowthJobKeys() = %v, want %v", got, want)
		}
	})

	t.Run("NodeGrowthEventKeys", func(t *testing.T) {
		oldNode := makeNode("node-a", "4", "8Gi", map[v1.ResourceName]string{"nvidia.com/gpu": "1"})
		if _, err := NodeGrowthEventKeys("bad", oldNode); err == nil {
			t.Fatal("expected error for invalid oldObj")
		}
		if _, err := NodeGrowthEventKeys(oldNode, "bad"); err == nil {
			t.Fatal("expected error for invalid newObj")
		}

		unchanged, err := NodeGrowthEventKeys(oldNode, oldNode.DeepCopy())
		if err != nil || unchanged != nil {
			t.Fatalf("unchanged NodeGrowthEventKeys() = (%v, %v), want (nil, nil)", unchanged, err)
		}

		grownNode := makeNode("node-a", "8", "8Gi", map[v1.ResourceName]string{"nvidia.com/gpu": "2"})
		got, err := NodeGrowthEventKeys(oldNode, grownNode)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
		want := []unschedulable.HintKey{
			NodeGrowthKey("node-a", "cpu"),
			NodeGrowthKey("node-a", "nvidia.com/gpu"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("NodeGrowthEventKeys() = %v, want %v", got, want)
		}
	})
}

func TestNodeAddKeys(t *testing.T) {
	t.Run("NodeAddJobKeys errors", func(t *testing.T) {
		if _, err := NodeAddJobKeys(nil, unschedulable.Rejection{}); err == nil {
			t.Fatal("expected error for nil job")
		}
		job := &api.JobInfo{
			Tasks: map[api.TaskID]*api.TaskInfo{
				"no-res":   {UID: "no-res"},
				"zero-res": {UID: "zero-res", InitResreq: api.EmptyResource()},
			},
		}
		if _, err := NodeAddJobKeys(job, unschedulable.Rejection{Tasks: []api.TaskID{"missing"}}); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("expected missing task error, got %v", err)
		}
		if _, err := NodeAddJobKeys(job, unschedulable.Rejection{Tasks: []api.TaskID{"no-res"}}); err == nil || !strings.Contains(err.Error(), "InitResreq") {
			t.Fatalf("expected nil InitResreq error, got %v", err)
		}
		if _, err := NodeAddJobKeys(job, unschedulable.Rejection{Tasks: []api.TaskID{"zero-res"}}); err == nil || !strings.Contains(err.Error(), "no requested dimensions") {
			t.Fatalf("expected zero dimensions error, got %v", err)
		}
	})

	t.Run("NodeAddJobKeys success", func(t *testing.T) {
		job := &api.JobInfo{
			Tasks: map[api.TaskID]*api.TaskInfo{
				"t1": {UID: "t1", InitResreq: makeResource("2", "", map[v1.ResourceName]string{"nvidia.com/gpu": "1"})},
				"t2": {UID: "t2", InitResreq: makeResource("", "4Gi", nil)},
			},
		}
		got, err := NodeAddJobKeys(job, unschedulable.Rejection{Tasks: []api.TaskID{"t1", "t2"}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []unschedulable.HintKey{
			NodeAddKey("cpu"),
			NodeAddKey("memory"),
			NodeAddKey("nvidia.com/gpu"),
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("NodeAddJobKeys() = %v, want %v", got, want)
		}
	})

	t.Run("NodeAddEventKeys", func(t *testing.T) {
		if _, err := NodeAddEventKeys(nil, "bad"); err == nil {
			t.Fatal("expected error for invalid node")
		}
		if _, err := NodeAddEventKeys(nil, makeNode("empty", "", "", nil)); err == nil {
			t.Fatal("expected error for node with no allocatable dimensions")
		}
		node := makeNode("node-a", "4", "8Gi", map[v1.ResourceName]string{"nvidia.com/gpu": "2"})
		got, err := NodeAddEventKeys(nil, node)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("NodeAddEventKeys() len = %d (%v), want 3", len(got), got)
		}
	})
}
