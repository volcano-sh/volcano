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

func buildGuaranteeTestQueue(name, parent string, capRes, desRes, guarRes v1.ResourceList) *schedulingv1beta1.Queue {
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

func TestCapacityReclaimableEnforcesAncestorGuaranteeFloor(t *testing.T) {
	tests := []struct {
		name                 string
		ancestorReclaimLevel int
		reclaimerQueue       string
		childA1PodCPUs       []string
		wantVictimCount      int
	}{
		{
			name:                 "default ancestorReclaimLevel=0 protects parent-a at 8 CPU guarantee floor from unrelated parent-b",
			ancestorReclaimLevel: 0,
			reclaimerQueue:       "child-b1",
			childA1PodCPUs:       []string{"4", "4"}, // parent-a=8 == guarantee 8 -> 0 victims
			wantVictimCount:      0,
		},
		{
			name:                 "explicit ancestorReclaimLevel=1 protects parent-a at 9 CPU when evicting 4 CPU drops below 8 CPU guarantee",
			ancestorReclaimLevel: 1,
			reclaimerQueue:       "child-b1",
			childA1PodCPUs:       []string{"5", "4"}, // parent-a=9; 9-4=5 < 8 -> 0 victims
			wantVictimCount:      0,
		},
		{
			name:                 "allows reclaiming surplus down to parent-a guarantee floor and stops before breaching it",
			ancestorReclaimLevel: 0,
			reclaimerQueue:       "child-b1",
			childA1PodCPUs:       []string{"4", "4", "4"}, // parent-a=12; 12-4=8 >= 8 (1 victim), then 8-4=4 < 8 (stop)
			wantVictimCount:      1,
		},
		{
			name:                 "allows intra-parent sibling child-a2 to reclaim from child-a1 even when parent-a is at guarantee floor",
			ancestorReclaimLevel: 0,
			reclaimerQueue:       "child-a2",
			childA1PodCPUs:       []string{"4", "4"}, // shared parent-a keeps 8 CPU total -> 1 victim allowed
			wantVictimCount:      1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			framework.CleanupPluginBuilders()
			defer framework.CleanupPluginBuilders()
			framework.RegisterPluginBuilder(PluginName, New)

			args := framework.Arguments{}
			if tt.ancestorReclaimLevel > 0 {
				args["ancestorReclaimLevel"] = tt.ancestorReclaimLevel
			}
			tiers := []conf.Tier{
				{
					Plugins: []conf.PluginOption{
						{
							Name:               PluginName,
							EnabledHierarchy:   ptr.To(true),
							EnabledReclaimable: ptr.To(true),
							EnablePreemptive:   ptr.To(true),
							EnabledAllocatable: ptr.To(true),
							Arguments:          args,
						},
					},
				},
			}

			sc := cache.NewCustomMockSchedulerCache("reclaim-ancestor-guarantee", util.NewFakeBinder(16), util.NewFakeEvictor(16), &util.FakeStatusUpdater{}, nil, nil)
			nodeRes := api.BuildResourceList("16", "16Gi", api.ScalarResource{Name: "pods", Value: "10"})
			sc.AddOrUpdateNode(util.BuildNode("node-1", nodeRes, nil))

			queues := []*schedulingv1beta1.Queue{
				buildGuaranteeTestQueue("root", "", nil, nil, nil),
				buildGuaranteeTestQueue("parent-a", "root", api.BuildResourceList("16", "16Gi"), api.BuildResourceList("8", "8Gi"), api.BuildResourceList("8", "8Gi")),
				buildGuaranteeTestQueue("child-a1", "parent-a", api.BuildResourceList("16", "16Gi"), api.BuildResourceList("4", "4Gi"), nil),
				buildGuaranteeTestQueue("child-a2", "parent-a", api.BuildResourceList("16", "16Gi"), api.BuildResourceList("4", "4Gi"), nil),
				buildGuaranteeTestQueue("parent-b", "root", api.BuildResourceList("16", "16Gi"), api.BuildResourceList("8", "8Gi"), nil),
				buildGuaranteeTestQueue("child-b1", "parent-b", api.BuildResourceList("16", "16Gi"), api.BuildResourceList("8", "8Gi"), nil),
			}
			for _, q := range queues {
				sc.AddQueueV1beta1(q)
			}

			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-a1", "ns1", "child-a1", 1, nil, schedulingv1beta1.PodGroupRunning))
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-rec", "ns1", tt.reclaimerQueue, 1, nil, schedulingv1beta1.PodGroupInqueue))

			podNames := []string{"pod-a1-0", "pod-a1-1", "pod-a1-2"}
			for i, cpu := range tt.childA1PodCPUs {
				sc.AddPod(util.BuildPod("ns1", podNames[i], "node-1", v1.PodRunning, api.BuildResourceList(cpu, cpu+"Gi"), "pg-a1", nil, nil))
			}
			sc.AddPod(util.BuildPod("ns1", "pod-rec-0", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-rec", nil, nil))

			ssn := framework.OpenSession(sc, tiers, nil)
			defer framework.CloseSession(ssn)

			byName := map[string]*api.TaskInfo{}
			for _, job := range ssn.Jobs {
				for _, task := range job.Tasks {
					byName[task.Name] = task
				}
			}

			reclaimer := byName["pod-rec-0"]
			require.NotNil(t, reclaimer)
			candidates := make([]*api.TaskInfo, 0, len(tt.childA1PodCPUs))
			for i := range tt.childA1PodCPUs {
				candidates = append(candidates, byName[podNames[i]])
			}

			victims := ssn.Reclaimable(reclaimer, candidates)
			assert.Len(t, victims, tt.wantVictimCount)

			// Verify UnifiedEvictableFn (GangReclaim) enforces the exact same ancestor guarantee floor.
			evictCtx := &api.EvictionContext{
				Kind: api.EvictionKindGangReclaim,
				Job:  ssn.Jobs[reclaimer.Job],
			}
			unifiedVictims := ssn.UnifiedEvictable(evictCtx, candidates)
			assert.Len(t, unifiedVictims, tt.wantVictimCount)
		})
	}
}
