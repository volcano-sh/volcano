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

package rescheduling

import (
	"fmt"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"volcano.sh/volcano/pkg/scheduler/api"
)

func buildUtilizationTestNode(name string) *v1.Node {
	rl := v1.ResourceList{
		v1.ResourceCPU:    resource.MustParse("4"),
		v1.ResourceMemory: resource.MustParse("4Gi"),
	}
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     v1.NodeStatus{Capacity: rl, Allocatable: rl},
	}
}

func buildOneCPUPods(nodeName string, n int) ([]*v1.Pod, []*api.TaskInfo) {
	pods := make([]*v1.Pod, 0, n)
	tasks := make([]*api.TaskInfo, 0, n)
	for i := 0; i < n; i++ {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("pod-%d", i),
				Namespace: "default",
				UID:       types.UID(fmt.Sprintf("uid-%d", i)),
			},
			Spec: v1.PodSpec{
				NodeName: nodeName,
				Containers: []v1.Container{{
					Name: "c",
					Resources: v1.ResourceRequirements{
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
					},
				}},
			},
		}
		pods = append(pods, pod)
		tasks = append(tasks, api.NewTaskInfo(pod))
	}
	return pods, tasks
}

// TestEvictPodsStopsWhenTargetHeadroomIsUsedUp checks that eviction stops once
// the room left on the low nodes (up to their target thresholds) is used up,
// including when the last victim's request is larger than the room that was
// left, so the remaining room goes negative instead of hitting exactly zero.
func TestEvictPodsStopsWhenTargetHeadroomIsUsedUp(t *testing.T) {
	config := LowNodeUtilizationConf{
		Thresholds:       map[string]float64{"cpu": 45, "memory": 45},
		TargetThresholds: map[string]float64{"cpu": 50, "memory": 50},
	}

	tests := []struct {
		name              string
		targetCPUUsage    float64
		wantVictims       int
		targetHeadroomCPU string
	}{
		{
			// 50% - 25% of 4 CPU = 1 CPU of room: one 1-CPU pod fits exactly.
			name:              "room is used up exactly",
			targetCPUUsage:    25,
			wantVictims:       1,
			targetHeadroomCPU: "1",
		},
		{
			// 50% - 40% of 4 CPU = 400m of room: after the first 1-CPU pod
			// the room is -600m, so no more pods should be evicted.
			name:              "room goes negative after the first victim",
			targetCPUUsage:    40,
			wantVictims:       1,
			targetHeadroomCPU: "400m",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pods, tasks := buildOneCPUPods("source", 3)
			source := &NodeUtilization{
				nodeInfo: buildUtilizationTestNode("source"),
				utilization: map[v1.ResourceName]float64{
					v1.ResourceCPU:    90,
					v1.ResourceMemory: 10,
				},
				pods: pods,
			}
			target := &NodeUtilization{
				nodeInfo: buildUtilizationTestNode("target"),
				utilization: map[v1.ResourceName]float64{
					v1.ResourceCPU:    tc.targetCPUUsage,
					v1.ResourceMemory: 10,
				},
			}

			victims := evictPodsFromSourceNodes([]*NodeUtilization{source}, []*NodeUtilization{target}, tasks, isContinueEvictPods, config)
			if len(victims) != tc.wantVictims {
				t.Errorf("target node has %s CPU of room, want %d victim(s), got %d", tc.targetHeadroomCPU, tc.wantVictims, len(victims))
			}
		})
	}
}

func TestIsContinueEvictPods(t *testing.T) {
	config := LowNodeUtilizationConf{
		TargetThresholds: map[string]float64{"cpu": 50, "memory": 50},
	}
	overused := &NodeUtilization{
		utilization: map[v1.ResourceName]float64{v1.ResourceCPU: 90, v1.ResourceMemory: 10},
	}

	tests := []struct {
		name string
		cpu  string
		want bool
	}{
		{name: "room left", cpu: "500m", want: true},
		{name: "no room left", cpu: "0", want: false},
		{name: "negative room", cpu: "-600m", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cpu := resource.MustParse(tc.cpu)
			mem := resource.MustParse("1Gi")
			room := map[v1.ResourceName]*resource.Quantity{
				v1.ResourceCPU:    &cpu,
				v1.ResourceMemory: &mem,
			}
			if got := isContinueEvictPods(overused, room, config); got != tc.want {
				t.Errorf("isContinueEvictPods() with %s CPU of room = %v, want %v", tc.cpu, got, tc.want)
			}
		})
	}
}
