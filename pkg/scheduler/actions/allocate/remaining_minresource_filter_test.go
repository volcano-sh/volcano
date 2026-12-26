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
	"fmt"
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

func TestAllocateForJobRemainingMinResourceAfterSucceededTask(t *testing.T) {
	tests := []struct {
		name           string
		succeededCount int
		pendingCount   int
		wantBoundCount int
	}{
		{
			name:           "schedules remaining pending pod when sibling Succeeded cleared AllocatedHyperNode",
			succeededCount: 1,
			pendingCount:   1,
			wantBoundCount: 1,
		},
		{
			name:           "bounds filter demand by remaining MinAvailable rather than sum of all pending pods",
			succeededCount: 1,
			pendingCount:   3,
			wantBoundCount: 1,
		},
		{
			name:           "fresh job with no Succeeded tasks still requires full static MinResources",
			succeededCount: 0,
			pendingCount:   2,
			wantBoundCount: 0,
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
			sc := cache.NewCustomMockSchedulerCache("remaining-minresource", binder, evictor, &util.FakeStatusUpdater{}, nil, nil)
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
			sc.AddOrUpdateNode(util.BuildNode("node0", nodeRes, nil))
			sc.AddOrUpdateNode(util.BuildNode("node1", nodeRes, nil))
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s0", 1, topologyv1alpha1.MemberTypeNode, []string{"node0"})))
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s1", 1, topologyv1alpha1.MemberTypeNode, []string{"node1"})))
			require.NoError(t, sc.HyperNodesInfo.UpdateHyperNode(buildHyperNode("s-root", 2, topologyv1alpha1.MemberTypeHyperNode, []string{"s0", "s1"})))

			sc.AddQueueV1beta1(util.BuildQueue("default", 1, nil))

			// Occupy 2 CPU on each node so each rack has exactly 2 CPU idle (< static MinResources 4 CPU).
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg-bg", "default", "default", 2, nil, schedulingv1.PodGroupRunning))
			for i, nodeName := range []string{"node0", "node1"} {
				bg := util.BuildPod("default", fmt.Sprintf("bg-%d", i), nodeName, v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg-bg", nil, nil)
				bg.UID = types.UID(fmt.Sprintf("bg-%d", i))
				sc.AddPod(bg)
			}

			minRes := api.BuildResourceList("4", "4Gi")
			pg := util.BuildPodGroup("pg-job", "default", "default", 2, nil, schedulingv1.PodGroupInqueue)
			pg.Spec.MinResources = &minRes
			pg.Spec.NetworkTopology = &schedulingv1.NetworkTopologySpec{
				Mode:               schedulingv1.HardNetworkTopologyMode,
				HighestTierAllowed: ptr.To(1),
			}
			sc.AddPodGroupV1beta1(pg)

			for i := 0; i < tt.succeededCount; i++ {
				p := util.BuildPod("default", fmt.Sprintf("done-%d", i), "node0", v1.PodSucceeded, api.BuildResourceList("2", "2Gi"), "pg-job", nil, nil)
				p.UID = types.UID(fmt.Sprintf("done-%d", i))
				sc.AddPod(p)
			}
			for i := 0; i < tt.pendingCount; i++ {
				p := util.BuildPod("default", fmt.Sprintf("pend-%d", i), "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "pg-job", nil, nil)
				p.UID = types.UID(fmt.Sprintf("pend-%d", i))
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
		})
	}
}
