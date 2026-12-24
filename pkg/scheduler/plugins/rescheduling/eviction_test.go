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
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestEvictPodsFromSourceNodes(t *testing.T) {
	capacity := api.BuildResourceList("10", "16Gi")
	requests := api.BuildResourceList("1", "1Gi")
	hotPod := util.BuildPod("team-a", "worker", "hot", v1.PodRunning, requests, "pg", nil, nil)
	coldPod := util.BuildPod("team-b", "worker", "cold", v1.PodRunning, requests, "pg", nil, nil)
	hotTask, coldTask := api.NewTaskInfo(hotPod), api.NewTaskInfo(coldPod)
	config := NewLowNodeUtilizationConf()
	config.TargetThresholds["cpu"] = 70

	for _, tc := range []struct {
		name  string
		tasks []*api.TaskInfo
		want  []*api.TaskInfo
	}{
		{
			name:  "same name in another namespace appears first",
			tasks: []*api.TaskInfo{coldTask, hotTask},
			want:  []*api.TaskInfo{hotTask},
		},
		{
			name:  "only the other namespace has an eligible task",
			tasks: []*api.TaskInfo{coldTask},
			want:  []*api.TaskInfo{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := []*NodeUtilization{{
				nodeInfo:    util.BuildNode("hot", capacity, nil),
				utilization: map[v1.ResourceName]float64{v1.ResourceCPU: 90, v1.ResourceMemory: 10},
				pods:        []*v1.Pod{hotPod},
			}}
			targets := []*NodeUtilization{{
				nodeInfo:    util.BuildNode("cold", capacity, nil),
				utilization: map[v1.ResourceName]float64{v1.ResourceCPU: 10, v1.ResourceMemory: 10},
				pods:        []*v1.Pod{coldPod},
			}}
			victims := evictPodsFromSourceNodes(sources, targets, tc.tasks, isContinueEvictPods, *config)
			require.Equal(t, tc.want, victims)
		})
	}
}
