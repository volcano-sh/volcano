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

package capacity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func buildTestHierarchicalQueue(name, parent string, capRes, desRes, guarRes v1.ResourceList) *schedulingv1beta1.Queue {
	return &schedulingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: schedulingv1beta1.QueueSpec{
			Weight:      1,
			Parent:      parent,
			Reclaimable: ptr.To(true),
			Capability:  capRes,
			Deserved:    desRes,
			Guarantee:   schedulingv1beta1.Guarantee{Resource: guarRes},
		},
		Status: schedulingv1beta1.QueueStatus{State: schedulingv1beta1.QueueStateOpen},
	}
}

func TestCapacityReclaimableChecksNonSharedAncestorCapability(t *testing.T) {
	tests := []struct {
		name               string
		childA1PodCPU      string
		childA1PodCount    int
		candidatePodNames  []string
		wantVictimPodNames []string
	}{
		{
			name:               "blocks cross-tenant reclaim when non-shared parent-a would exceed realCapability",
			childA1PodCPU:      "3",
			childA1PodCount:    2, // parent-a allocated=6, cap=8; child-a2 wants 4 -> 6+4=10 > 8
			candidatePodNames:  []string{"pod-b1-0", "pod-b1-1"},
			wantVictimPodNames: nil,
		},
		{
			name:               "permits intra-parent sibling reclaim even when shared parent-a is at realCapability",
			childA1PodCPU:      "4",
			childA1PodCount:    2, // parent-a allocated=8 (at cap 8), child-a1 guar=4 -> 1 pod reclaimable by sibling child-a2
			candidatePodNames:  []string{"pod-a1-0", "pod-a1-1"},
			wantVictimPodNames: []string{"pod-a1-0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			framework.CleanupPluginBuilders()
			defer framework.CleanupPluginBuilders()
			framework.RegisterPluginBuilder(PluginName, New)

			tiers := []conf.Tier{
				{
					Plugins: []conf.PluginOption{
						{
							Name:               PluginName,
							EnabledHierarchy:   ptr.To(true),
							EnabledReclaimable: ptr.To(true),
							EnablePreemptive:   ptr.To(true),
							EnabledAllocatable: ptr.To(true),
						},
					},
				},
			}

			sc := cache.NewCustomMockSchedulerCache("reclaim-ancestor-cap", util.NewFakeBinder(16), util.NewFakeEvictor(16), &util.FakeStatusUpdater{}, nil, nil)
			nodeRes := api.BuildResourceList("8", "8Gi", api.ScalarResource{Name: "pods", Value: "10"})
			sc.AddOrUpdateNode(util.BuildNode("node-1", nodeRes, nil))
			sc.AddOrUpdateNode(util.BuildNode("node-2", nodeRes, nil))

			queues := []*schedulingv1beta1.Queue{
				buildTestHierarchicalQueue("root", "", nil, nil, nil),
				buildTestHierarchicalQueue("parent-a", "root", api.BuildResourceList("8", "8Gi"), api.BuildResourceList("8", "8Gi"), api.BuildResourceList("8", "8Gi")),
				buildTestHierarchicalQueue("child-a1", "parent-a", api.BuildResourceList("8", "8Gi"), api.BuildResourceList("4", "4Gi"), api.BuildResourceList("4", "4Gi")),
				buildTestHierarchicalQueue("child-a2", "parent-a", api.BuildResourceList("8", "8Gi"), api.BuildResourceList("4", "4Gi"), api.BuildResourceList("4", "4Gi")),
				buildTestHierarchicalQueue("parent-b", "root", api.BuildResourceList("16", "16Gi"), nil, nil),
				buildTestHierarchicalQueue("child-b1", "parent-b", api.BuildResourceList("16", "16Gi"), nil, nil),
			}
			for _, q := range queues {
				sc.AddQueueV1beta1(q)
			}

			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-a1", "ns1", "child-a1", 1, nil, schedulingv1beta1.PodGroupRunning))
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-a2", "ns1", "child-a2", 1, nil, schedulingv1beta1.PodGroupInqueue))
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-b1", "ns1", "child-b1", 1, nil, schedulingv1beta1.PodGroupRunning))

			for i := 0; i < tt.childA1PodCount; i++ {
				name := "pod-a1-0"
				if i == 1 {
					name = "pod-a1-1"
				}
				sc.AddPod(util.BuildPod("ns1", name, "node-1", v1.PodRunning, api.BuildResourceList(tt.childA1PodCPU, tt.childA1PodCPU+"Gi"), "pg-a1", nil, nil))
			}
			sc.AddPod(util.BuildPod("ns1", "pod-b1-0", "node-2", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-b1", nil, nil))
			sc.AddPod(util.BuildPod("ns1", "pod-b1-1", "node-2", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-b1", nil, nil))
			sc.AddPod(util.BuildPod("ns1", "pod-a2-0", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-a2", nil, nil))

			ssn := framework.OpenSession(sc, tiers, nil)
			defer framework.CloseSession(ssn)

			byName := map[string]*api.TaskInfo{}
			for _, job := range ssn.Jobs {
				for _, task := range job.Tasks {
					byName[task.Name] = task
				}
			}

			reclaimer := byName["pod-a2-0"]
			require.NotNil(t, reclaimer)
			candidates := make([]*api.TaskInfo, 0, len(tt.candidatePodNames))
			for _, name := range tt.candidatePodNames {
				task := byName[name]
				require.NotNil(t, task, "missing candidate %s", name)
				candidates = append(candidates, task)
			}

			victims := ssn.Reclaimable(reclaimer, candidates)
			gotNames := make([]string, 0, len(victims))
			for _, v := range victims {
				gotNames = append(gotNames, v.Name)
			}
			if len(tt.wantVictimPodNames) == 0 {
				assert.Empty(t, gotNames)
			} else {
				assert.Len(t, gotNames, len(tt.wantVictimPodNames))
				for _, name := range gotNames {
					assert.Contains(t, tt.candidatePodNames, name)
				}
			}
		})
	}
}
