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

package gang

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestGangPreemptableRespectsSubGroupAndMinTaskMember(t *testing.T) {
	tests := []struct {
		name           string
		setup          func(sc *cache.SchedulerCache) (reclaimer *api.TaskInfo, candidateNames []string)
		wantVictims    []string
		wantNotVictims []string
	}{
		{
			name: "protects MinSubGroups across multi-victim candidate list",
			setup: func(sc *cache.SchedulerCache) (*api.TaskInfo, []string) {
				pg := util.BuildPodGroup("pg-sg", "default", "q1", 2, nil, schedulingv1.PodGroupRunning)
				pg.Spec.SubGroupPolicy = []schedulingv1.SubGroupPolicySpec{
					{
						Name:         "worker",
						SubGroupSize: ptr.To[int32](2),
						MinSubGroups: ptr.To[int32](1),
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"role": "worker"},
						},
						MatchLabelKeys: []string{"partition"},
					},
				}
				sc.AddPodGroupV1beta1(pg)

				mkPod := func(name, node, partition string) {
					p := util.BuildPod("default", name, node, v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg-sg",
						map[string]string{"role": "worker", "partition": partition}, nil)
					p.UID = types.UID(name)
					sc.AddPod(p)
				}
				mkPod("sg0-0", "node0", "0")
				mkPod("sg0-1", "node1", "0")
				mkPod("sg1-0", "node0", "1")
				mkPod("sg1-1", "node1", "1")

				// Both sg1-0 and sg0-0 are candidates: evicting sg1-0 drops ready subGroups from 2 to 1,
				// so sg0-0 must be protected while sg1-1 (already-unready sg1) remains evictable.
				return nil, []string{"sg1-0", "sg0-0", "sg1-1"}
			},
			wantVictims:    []string{"sg1-0", "sg1-1"},
			wantNotVictims: []string{"sg0-0"},
		},
		{
			name: "protects sole master pod required by MinTaskMember while allowing excess worker eviction",
			setup: func(sc *cache.SchedulerCache) (*api.TaskInfo, []string) {
				minTaskMember := map[string]int32{"master": 1, "worker": 2}
				pg := util.BuildPodGroup("pg-role", "default", "q1", 3, minTaskMember, schedulingv1.PodGroupRunning)
				sc.AddPodGroupV1beta1(pg)

				mkPod := func(name, node, role string) {
					p := util.BuildPod("default", name, node, v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg-role",
						map[string]string{batch.TaskSpecKey: role}, nil)
					p.UID = types.UID(name)
					sc.AddPod(p)
				}
				mkPod("master-0", "node0", "master")
				mkPod("worker-0", "node1", "worker")
				mkPod("worker-1", "node1", "worker")
				mkPod("worker-2", "node1", "worker")

				// master-0 must be rejected (1 <= MinTaskMember["master"]=1);
				// worker-0 is evictable (3 -> 2 >= 2), then worker-1 is rejected (2 <= 2).
				return nil, []string{"master-0", "worker-0", "worker-1"}
			},
			wantVictims:    []string{"worker-0"},
			wantNotVictims: []string{"master-0", "worker-1"},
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
							EnabledReclaimable: ptr.To(true),
							EnabledPreemptable: ptr.To(true),
						},
					},
				},
			}

			sc := cache.NewCustomMockSchedulerCache("gang-reclaimable", util.NewFakeBinder(8), util.NewFakeEvictor(8), &util.FakeStatusUpdater{}, nil, nil)
			nodeRes := api.BuildResourceList("8", "16Gi", api.ScalarResource{Name: "pods", Value: "10"})
			sc.AddOrUpdateNode(util.BuildNode("node0", nodeRes, nil))
			sc.AddOrUpdateNode(util.BuildNode("node1", nodeRes, nil))
			sc.AddQueueV1beta1(util.BuildQueue("q1", 1, nil))

			reclaimer, candidateNames := tt.setup(sc)

			ssn := framework.OpenSession(sc, tiers, nil)
			defer framework.CloseSession(ssn)

			byName := map[string]*api.TaskInfo{}
			for _, job := range ssn.Jobs {
				for _, task := range job.Tasks {
					byName[task.Name] = task
				}
			}
			candidates := make([]*api.TaskInfo, 0, len(candidateNames))
			for _, name := range candidateNames {
				task, ok := byName[name]
				require.True(t, ok, "missing task %s", name)
				candidates = append(candidates, task)
			}

			reclaimVictims := ssn.Reclaimable(reclaimer, candidates)
			reclaimNames := make([]string, 0, len(reclaimVictims))
			for _, v := range reclaimVictims {
				reclaimNames = append(reclaimNames, v.Name)
			}
			assert.ElementsMatch(t, tt.wantVictims, reclaimNames)
			for _, protected := range tt.wantNotVictims {
				assert.NotContains(t, reclaimNames, protected)
			}

			preemptVictims := ssn.Preemptable(reclaimer, candidates)
			preemptNames := make([]string, 0, len(preemptVictims))
			for _, v := range preemptVictims {
				preemptNames = append(preemptNames, v.Name)
			}
			assert.ElementsMatch(t, tt.wantVictims, preemptNames)
		})
	}
}
