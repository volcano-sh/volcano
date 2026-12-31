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

package preempt

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/capacity"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestTopologyAwarePreemptSelectVictimsChecksQueueAllocatable(t *testing.T) {
	tests := []struct {
		name           string
		quotaPlugin    string
		peerCPU        string
		lowCPU         string
		highCPU        string
		wantEvictNames []string
	}{
		{
			name:           "capacity plugin: skips eviction when peer pod still leaves queue over 4 CPU capability",
			quotaPlugin:    capacity.PluginName,
			peerCPU:        "2",
			lowCPU:         "2",
			highCPU:        "3", // 2 + 3 = 5 > 4 cap
			wantEvictNames: nil,
		},
		{
			name:           "proportion plugin: skips eviction when peer pod still leaves queue over 4 CPU capability",
			quotaPlugin:    proportion.PluginName,
			peerCPU:        "2",
			lowCPU:         "2",
			highCPU:        "3", // 2 + 3 = 5 > 4 cap
			wantEvictNames: nil,
		},
		{
			name:           "capacity plugin: permits eviction when removing victim makes queue allocatable within 4 CPU capability",
			quotaPlugin:    capacity.PluginName,
			peerCPU:        "1",
			lowCPU:         "3",
			highCPU:        "3", // 1 + 3 = 4 <= 4 cap
			wantEvictNames: []string{"ns1/pod-low"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			framework.CleanupPluginBuilders()
			defer framework.CleanupPluginBuilders()
			framework.RegisterPluginBuilder(priority.PluginName, priority.New)
			framework.RegisterPluginBuilder(gang.PluginName, gang.New)
			framework.RegisterPluginBuilder(predicates.PluginName, predicates.New)
			framework.RegisterPluginBuilder(capacity.PluginName, capacity.New)
			framework.RegisterPluginBuilder(proportion.PluginName, proportion.New)

			tiers := []conf.Tier{
				{
					Plugins: []conf.PluginOption{
						{
							Name:               priority.PluginName,
							EnabledJobOrder:    ptr.To(true),
							EnabledTaskOrder:   ptr.To(true),
							EnabledJobStarving: ptr.To(true),
							EnabledPreemptable: ptr.To(true),
						},
						{
							Name:                gang.PluginName,
							EnabledJobReady:     ptr.To(true),
							EnabledJobPipelined: ptr.To(true),
							EnabledJobStarving:  ptr.To(true),
							EnabledJobOrder:     ptr.To(true),
							EnabledPreemptable:  ptr.To(false),
						},
					},
				},
				{
					Plugins: []conf.PluginOption{
						{Name: predicates.PluginName, EnabledPredicate: ptr.To(true)},
						{
							Name:               tt.quotaPlugin,
							EnabledQueueOrder:  ptr.To(true),
							EnabledAllocatable: ptr.To(true),
							EnabledOverused:    ptr.To(true),
							EnabledJobEnqueued: ptr.To(true),
							EnabledPredicate:   ptr.To(true),
						},
					},
				},
			}

			configurations := []conf.Configuration{
				{
					Name: "preempt",
					Arguments: map[string]interface{}{
						"enableTopologyAwarePreemption": true,
					},
				},
			}

			binder := util.NewFakeBinder(16)
			evictor := util.NewFakeEvictor(16)
			sc := cache.NewCustomMockSchedulerCache("preempt-allocatable-check", binder, evictor, &util.FakeStatusUpdater{}, nil, nil)
			stop := make(chan struct{})
			defer close(stop)
			sc.Run(stop)
			sc.WaitForCacheSync(stop)

			nodeRes := api.BuildResourceList("8", "8Gi", api.ScalarResource{Name: "pods", Value: "10"})
			sc.AddOrUpdateNode(util.BuildNode("node-1", nodeRes, nil))
			sc.AddOrUpdateNode(util.BuildNode("node-2", nodeRes, nil))

			sc.AddPriorityClass(&schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "low-prio"}, Value: 10})
			sc.AddPriorityClass(&schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "high-prio"}, Value: 1000})

			q := &schedulingv1beta1.Queue{
				ObjectMeta: metav1.ObjectMeta{Name: "q1"},
				Spec: schedulingv1beta1.QueueSpec{
					Weight:     1,
					Capability: api.BuildResourceList("4", "4Gi"),
					Deserved:   api.BuildResourceList("4", "4Gi"),
				},
				Status: schedulingv1beta1.QueueStatus{State: schedulingv1beta1.QueueStateOpen},
			}
			sc.AddQueueV1beta1(q)

			pgLow := util.BuildPodGroup("pg-low", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning)
			pgLow.Spec.PriorityClassName = "low-prio"
			pgPeer := util.BuildPodGroup("pg-peer", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning)
			pgPeer.Spec.PriorityClassName = "high-prio"
			pgHigh := util.BuildPodGroup("pg-high", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue)
			pgHigh.Spec.PriorityClassName = "high-prio"
			sc.AddPodGroupV1beta1(pgLow)
			sc.AddPodGroupV1beta1(pgPeer)
			sc.AddPodGroupV1beta1(pgHigh)

			podLow := util.BuildPod("ns1", "pod-low", "node-1", v1.PodRunning, api.BuildResourceList(tt.lowCPU, tt.lowCPU+"Gi"), "pg-low", nil, nil)
			podLow.Spec.PriorityClassName = "low-prio"
			podLow.Spec.Priority = ptr.To[int32](10)
			podPeer := util.BuildPod("ns1", "pod-peer", "node-2", v1.PodRunning, api.BuildResourceList(tt.peerCPU, tt.peerCPU+"Gi"), "pg-peer", nil, nil)
			podPeer.Spec.PriorityClassName = "high-prio"
			podPeer.Spec.Priority = ptr.To[int32](1000)
			podHigh := util.BuildPod("ns1", "pod-high", "", v1.PodPending, api.BuildResourceList(tt.highCPU, tt.highCPU+"Gi"), "pg-high", nil, nil)
			podHigh.Spec.PriorityClassName = "high-prio"
			podHigh.Spec.Priority = ptr.To[int32](1000)
			sc.AddPod(podLow)
			sc.AddPod(podPeer)
			sc.AddPod(podHigh)

			conf.EnabledActionMap = map[string]bool{"preempt": true}
			act := New()
			ssn := framework.OpenSession(sc, tiers, configurations)
			act.Initialize()
			act.Execute(ssn)
			act.UnInitialize()
			framework.CloseSession(ssn)

			if len(tt.wantEvictNames) == 0 {
				assert.Empty(t, evictor.Evicts())
			} else {
				assert.Equal(t, tt.wantEvictNames, evictor.Evicts())
			}
		})
	}
}
