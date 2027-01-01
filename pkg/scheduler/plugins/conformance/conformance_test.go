/*
Copyright 2024 The Volcano Authors.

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

package conformance

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/kubernetes/pkg/apis/scheduling"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestConformancePlugin(t *testing.T) {
	var (
		// prepare preemptor and preemptees
		task1 = api.NewTaskInfo(
			util.BuildPod("kube-system", "test-pod",
				"test-node", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", make(map[string]string), make(map[string]string)),
		)
		task2 = api.NewTaskInfo(
			util.BuildPod("test-namespace", "test-pod",
				"test-node", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", make(map[string]string), make(map[string]string)),
		)
	)
	criticalTask := func(name, priorityClass string) *api.TaskInfo {
		pod := util.BuildPod("test-namespace", name, "test-node", v1.PodRunning,
			api.BuildResourceList("1", "1Gi"), "pg1", nil, nil)
		pod.Spec.PriorityClassName = priorityClass
		return api.NewTaskInfo(pod)
	}
	tests := []struct {
		uthelper.TestCommonStruct
		preemptees    []*api.TaskInfo
		expectVictims []*api.TaskInfo
	}{
		{
			TestCommonStruct: uthelper.TestCommonStruct{
				Name:    "protect kube-system pods",
				Plugins: map[string]framework.PluginBuilder{PluginName: New},
			},
			preemptees:    []*api.TaskInfo{task1, task2},
			expectVictims: []*api.TaskInfo{task2},
		},
		{
			TestCommonStruct: uthelper.TestCommonStruct{
				Name:    "protect critical priority classes outside kube-system",
				Plugins: map[string]framework.PluginBuilder{PluginName: New},
			},
			preemptees: []*api.TaskInfo{
				criticalTask("cluster-critical", scheduling.SystemClusterCritical),
				task2,
				criticalTask("node-critical", scheduling.SystemNodeCritical),
			},
			expectVictims: []*api.TaskInfo{task2},
		},
	}

	for _, test := range tests {
		trueValue := true
		tiers := []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{
						Name:               PluginName,
						EnabledPreemptable: &trueValue,
						EnabledReclaimable: &trueValue,
					},
				},
			},
		}
		t.Run(test.Name, func(t *testing.T) {
			ssn := test.RegisterSession(tiers, nil)
			defer test.Close()
			checkVictims := func(action string, victims []*api.TaskInfo) {
				t.Helper()
				if !equality.Semantic.DeepEqual(victims, test.expectVictims) {
					t.Errorf("%s: expected victims %v, got %v", action, test.expectVictims, victims)
				}
			}
			checkVictims("preempt", ssn.Preemptable(&api.TaskInfo{}, test.preemptees))
			checkVictims("reclaim", ssn.Reclaimable(&api.TaskInfo{}, test.preemptees))
			checkVictims("gangpreempt", ssn.UnifiedEvictable(&api.EvictionContext{Kind: api.EvictionKindGangPreempt}, test.preemptees))
			checkVictims("gangreclaim", ssn.UnifiedEvictable(&api.EvictionContext{Kind: api.EvictionKindGangReclaim}, test.preemptees))
		})
	}
}
