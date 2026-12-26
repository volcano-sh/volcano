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

func TestAllocateForSubJobPipelinedAtomicity(t *testing.T) {
	tests := []struct {
		name              string
		includeIdleRackS2 bool
	}{
		{
			name:              "prefers SubJobReady idle rack s2 over SubJobPipelined draining rack s1",
			includeIdleRackS2: true,
		},
		{
			name:              "does not commit SubJobPipelined sj1 onto draining rack s1 when JobReady is already true",
			includeIdleRackS2: false,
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
							EnabledSubJobOrder:     ptr.To(true),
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
			sc := cache.NewCustomMockSchedulerCache("subjob-pipelined-atomicity", binder, evictor, &util.FakeStatusUpdater{}, nil, nil)
			stop := make(chan struct{})
			defer close(stop)
			sc.Run(stop)
			sc.WaitForCacheSync(stop)

			nodeRes := api.BuildResourceList("4", "8Gi", api.ScalarResource{Name: "pods", Value: "10"})
			node0 := util.BuildNode("node0", nodeRes, nil)
			node1a := util.BuildNode("node1a", nodeRes, nil)
			node1b := util.BuildNode("node1b", nodeRes, nil)
			node1b.Spec.Unschedulable = true
			sc.AddOrUpdateNode(node0)
			sc.AddOrUpdateNode(node1a)
			sc.AddOrUpdateNode(node1b)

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

			leafNames := []string{"s0", "s1"}
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s0", 1, topologyv1alpha1.MemberTypeNode, []string{"node0"})))
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s1", 1, topologyv1alpha1.MemberTypeNode, []string{"node1a", "node1b"})))

			if tt.includeIdleRackS2 {
				sc.AddOrUpdateNode(util.BuildNode("node2a", nodeRes, nil))
				sc.AddOrUpdateNode(util.BuildNode("node2b", nodeRes, nil))
				require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s2", 1, topologyv1alpha1.MemberTypeNode, []string{"node2a", "node2b"})))
				leafNames = append(leafNames, "s2")
			}
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s-root", 2, topologyv1alpha1.MemberTypeHyperNode, leafNames)))

			q := util.BuildQueue("default", 1, nil)
			sc.AddQueueV1beta1(q)

			// Terminating (Releasing) pod occupying 2 CPU on node1a so rack s1 only supports 1 Alloc + 1 Pipeline.
			pgRel := util.BuildPodGroup("pg-rel", "default", "default", 1, nil, schedulingv1.PodGroupRunning)
			sc.AddPodGroupV1beta1(pgRel)
			now := metav1.Now()
			relPod := util.BuildPod("default", "rel-pod", "node1a", v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg-rel", nil, nil)
			relPod.UID = types.UID("rel-pod")
			relPod.DeletionTimestamp = &now
			sc.AddPod(relPod)

			// Target PodGroup: 2 subGroups of size 2, MinSubGroups=1, hard tier-1 topology.
			pg := util.BuildPodGroup("pg-subgroups", "default", "default", 2, nil, schedulingv1.PodGroupInqueue)
			pg.Spec.SubGroupPolicy = []schedulingv1.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To[int32](2),
					MinSubGroups: ptr.To[int32](1),
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"role": "worker"},
					},
					MatchLabelKeys: []string{"partition"},
					NetworkTopology: &schedulingv1.NetworkTopologySpec{
						Mode:               schedulingv1.HardNetworkTopologyMode,
						HighestTierAllowed: ptr.To(1),
					},
				},
			}
			sc.AddPodGroupV1beta1(pg)

			mkPod := func(name, partition string) *v1.Pod {
				p := util.BuildPod("default", name, "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "pg-subgroups",
					map[string]string{"role": "worker", "partition": partition}, nil)
				p.UID = types.UID(name)
				return p
			}
			for _, p := range []*v1.Pod{
				mkPod("sj0-0", "0"),
				mkPod("sj0-1", "0"),
				mkPod("sj1-0", "1"),
				mkPod("sj1-1", "1"),
			} {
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
			snap := sc.Snapshot()
			job := snap.Jobs["default/pg-subgroups"]
			require.NotNil(t, job)

			findSubJob := func(taskName string) *api.SubJobInfo {
				for _, sj := range job.SubJobs {
					for _, task := range sj.Tasks {
						if task.Name == taskName {
							return sj
						}
					}
				}
				return nil
			}
			sj0 := findSubJob("sj0-0")
			sj1 := findSubJob("sj1-0")
			require.NotNil(t, sj0)
			require.NotNil(t, sj1)

			if tt.includeIdleRackS2 {
				// Both subGroups must bind atomically (2/2 pods each) onto idle racks s0 and s2, never touching draining s1.
				assert.Len(t, binds, 4, "all 4 pods across both subGroups should bind atomically")
				assert.ElementsMatch(t, []string{"s0", "s2"}, []string{sj0.AllocatedHyperNode, sj1.AllocatedHyperNode})
				for podName, nodeName := range binds {
					assert.NotEqual(t, "node1a", nodeName, "pod %s must not bind onto draining rack s1", podName)
					assert.NotEqual(t, "node1b", nodeName, "pod %s must not bind onto draining rack s1", podName)
				}
			} else {
				// Exactly one subGroup binds atomically onto s0; the other remains completely unbound (no partial bind on s1).
				assert.Len(t, binds, 2, "only the ready subGroup should bind onto s0")
				for podName, nodeName := range binds {
					assert.Equal(t, "node0", nodeName, "pod %s should bind to s0", podName)
				}
				assert.ElementsMatch(t, []string{"s0", ""}, []string{sj0.AllocatedHyperNode, sj1.AllocatedHyperNode})
			}
		})
	}
}
