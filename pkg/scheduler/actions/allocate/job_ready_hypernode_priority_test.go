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

package allocate

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	"volcano.sh/volcano/pkg/scheduler/actions/enqueue"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	networktopologyaware "volcano.sh/volcano/pkg/scheduler/plugins/network-topology-aware"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestAllocateForJobPrefersReadyHyperNodeOverPipelined(t *testing.T) {
	tests := []struct {
		name              string
		includeIdleRackS1 bool
		wantBoundCount    int
		wantHyperNode     string
	}{
		{
			name:              "prefers JobReady idle rack s1 over higher-scoring JobPipelined draining rack s0",
			includeIdleRackS1: true,
			wantBoundCount:    2,
			wantHyperNode:     "s1",
		},
		{
			name:              "keeps gang Pending without partial binds when only JobPipelined rack s0 exists",
			includeIdleRackS1: false,
			wantBoundCount:    0,
			wantHyperNode:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			framework.CleanupPluginBuilders()
			defer framework.CleanupPluginBuilders()
			framework.RegisterPluginBuilder(priority.PluginName, priority.New)
			framework.RegisterPluginBuilder(gang.PluginName, gang.New)
			framework.RegisterPluginBuilder(predicates.PluginName, predicates.New)
			framework.RegisterPluginBuilder(proportion.PluginName, proportion.New)
			framework.RegisterPluginBuilder(networktopologyaware.PluginName, networktopologyaware.New)

			tiers := []conf.Tier{
				{
					Plugins: []conf.PluginOption{
						{Name: priority.PluginName, EnabledJobOrder: ptr.To(true), EnabledTaskOrder: ptr.To(true)},
						{
							Name:                   gang.PluginName,
							EnabledJobReady:        ptr.To(true),
							EnabledJobPipelined:    ptr.To(true),
							EnabledJobOrder:        ptr.To(true),
							EnabledSubJobReady:     ptr.To(true),
							EnabledSubJobPipelined: ptr.To(true),
							EnabledPreemptable:     ptr.To(false),
						},
					},
				},
				{
					Plugins: []conf.PluginOption{
						{Name: predicates.PluginName, EnabledPredicate: ptr.To(true)},
						{Name: proportion.PluginName, EnabledQueueOrder: ptr.To(true), EnabledOverused: ptr.To(true), EnabledAllocatable: ptr.To(true), EnabledJobEnqueued: ptr.To(true)},
						{Name: networktopologyaware.PluginName, EnabledHyperNodeOrder: ptr.To(true), EnabledHyperNodeGradient: ptr.To(true), EnabledNodeOrder: ptr.To(true)},
					},
				},
			}

			binder := util.NewFakeBinder(32)
			evictor := util.NewFakeEvictor(32)
			sc := cache.NewCustomMockSchedulerCache("job-ready-hypernode", binder, evictor, &util.FakeStatusUpdater{}, nil, nil)
			stop := make(chan struct{})
			defer close(stop)
			sc.Run(stop)
			sc.WaitForCacheSync(stop)

			buildHyperNode := func(name string, tier int, memberType topologyv1alpha1.MemberType, members []string) *topologyv1alpha1.HyperNode {
				hn := &topologyv1alpha1.HyperNode{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec:       topologyv1alpha1.HyperNodeSpec{Tier: tier},
				}
				for _, m := range members {
					hn.Spec.Members = append(hn.Spec.Members, topologyv1alpha1.MemberSpec{
						Type:     memberType,
						Selector: topologyv1alpha1.MemberSelector{ExactMatch: &topologyv1alpha1.ExactMatch{Name: m}},
					})
				}
				return hn
			}

			nodeRes := api.BuildResourceList("4", "8Gi", api.ScalarResource{Name: "pods", Value: "10"})
			node0a := util.BuildNode("node0a", nodeRes, nil)
			node0b := util.BuildNode("node0b", nodeRes, nil)
			node0b.Spec.Unschedulable = true
			sc.AddOrUpdateNode(node0a)
			sc.AddOrUpdateNode(node0b)

			leafNames := []string{"s0"}
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s0", 1, topologyv1alpha1.MemberTypeNode, []string{"node0a", "node0b"})))

			if tt.includeIdleRackS1 {
				sc.AddOrUpdateNode(util.BuildNode("node1a", nodeRes, nil))
				sc.AddOrUpdateNode(util.BuildNode("node1b", nodeRes, nil))
				require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s1", 1, topologyv1alpha1.MemberTypeNode, []string{"node1a", "node1b"})))
				leafNames = append(leafNames, "s1")
			}
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s-root", 2, topologyv1alpha1.MemberTypeHyperNode, leafNames)))

			sc.AddQueueV1beta1(util.BuildQueue("default", 1, nil))

			// Releasing pod on node0a makes s0 a higher-scoring JobPipelined rack (score 75 vs s1's 50).
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-rel", "default", "default", 1, nil, schedulingv1.PodGroupRunning))
			now := metav1.Now()
			relPod := util.BuildPod("default", "rel-pod", "node0a", v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg-rel", nil, nil)
			relPod.UID = types.UID("rel-pod")
			relPod.DeletionTimestamp = &now
			sc.AddPod(relPod)

			pg := util.BuildPodGroup("pg-gang", "default", "default", 2, nil, schedulingv1.PodGroupInqueue)
			pg.Spec.NetworkTopology = &schedulingv1.NetworkTopologySpec{
				Mode:               schedulingv1.HardNetworkTopologyMode,
				HighestTierAllowed: ptr.To(1),
			}
			sc.AddPodGroupV1beta1(pg)

			for _, name := range []string{"gang-0", "gang-1"} {
				p := util.BuildPod("default", name, "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "pg-gang", nil, nil)
				p.UID = types.UID(name)
				sc.AddPod(p)
			}

			conf.EnabledActionMap = map[string]bool{"enqueue": true, "allocate": true}
			acts := []framework.Action{enqueue.New(), New()}

			for cycle := 0; cycle < 3; cycle++ {
				ssn := framework.OpenSession(sc, tiers, nil)
				for _, act := range acts {
					act.Initialize()
					act.Execute(ssn)
					act.UnInitialize()
				}
				framework.CloseSession(ssn)
				time.Sleep(30 * time.Millisecond)
			}

			binds := binder.Binds()
			assert.Len(t, binds, tt.wantBoundCount)
			for podName, nodeName := range binds {
				assert.Contains(t, []string{"node1a", "node1b"}, nodeName, "pod %s should bind onto idle rack s1", podName)
			}

			snap := sc.Snapshot()
			job := snap.Jobs["default/pg-gang"]
			require.NotNil(t, job)
			assert.Equal(t, tt.wantHyperNode, job.AllocatedHyperNode)
		})
	}
}
