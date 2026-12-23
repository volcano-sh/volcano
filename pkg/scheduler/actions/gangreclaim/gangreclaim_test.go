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

package gangreclaim

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	schedulingapi "volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topology "volcano.sh/apis/pkg/apis/topology/v1alpha1"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/actions/utils"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/capacity"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	networktopologyaware "volcano.sh/volcano/pkg/scheduler/plugins/network-topology-aware"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestPickDomainsFromGradients_MaxDomainsAndDedup(t *testing.T) {
	gradients := [][]*api.HyperNodeInfo{
		{
			{Name: "d1"},
			{Name: "d2"},
		},
		{
			{Name: "d2"},
			{Name: "d3"},
		},
	}

	domains := utils.PickDomainsFromGradients(gradients, 3, "")
	assert.Equal(t, []string{"d1", "d2", "d3"}, domains)
}

func TestPickDomainsFromGradients_Fallback(t *testing.T) {
	domains := utils.PickDomainsFromGradients([][]*api.HyperNodeInfo{}, 8, "<cluster-top-hypernode>")
	assert.Equal(t, []string{"<cluster-top-hypernode>"}, domains)
}

func TestParseArguments(t *testing.T) {
	ssn := &framework.Session{
		Configurations: []conf.Configuration{
			{
				Name: "gangreclaim",
				Arguments: map[string]interface{}{
					MaxDomainsKey:              5,
					AllowWholeBundleKey:        false,
					utils.VictimOrderPolicyKey: string(utils.VictimOrderPriorityFirst),
				},
			},
		},
	}
	action := New()
	action.parseArguments(ssn)
	assert.Equal(t, 5, action.maxDomains)
	assert.False(t, action.allowWholeBundle)
	assert.Equal(t, utils.VictimOrderPriorityFirst, action.victimOrderPolicy)

	action.parseArguments(&framework.Session{})
	assert.Equal(t, defaultMaxDomains, action.maxDomains)
	assert.Equal(t, defaultWholeBundleOn, action.allowWholeBundle)
	assert.Equal(t, utils.VictimOrderSafeFirst, action.victimOrderPolicy)
}

func TestParseArguments_InvalidMaxDomainsFallsBackToDefault(t *testing.T) {
	cases := []struct {
		name  string
		value int
	}{
		{name: "zero", value: 0},
		{name: "negative", value: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ssn := &framework.Session{
				Configurations: []conf.Configuration{
					{
						Name: "gangreclaim",
						Arguments: map[string]interface{}{
							MaxDomainsKey: tc.value,
						},
					},
				},
			}
			action := New()
			action.parseArguments(ssn)
			assert.Equal(t, defaultMaxDomains, action.maxDomains)
		})
	}
}

func TestParseArguments_InvalidVictimOrderPolicyFallsBackToDefault(t *testing.T) {
	ssn := &framework.Session{
		Configurations: []conf.Configuration{
			{
				Name: "gangreclaim",
				Arguments: map[string]interface{}{
					utils.VictimOrderPolicyKey: "invalid",
				},
			},
		},
	}
	action := New()
	action.parseArguments(ssn)
	assert.Equal(t, utils.VictimOrderSafeFirst, action.victimOrderPolicy)
}

func TestSelectDomainVictims_ReclaimableCrossQueueOnly(t *testing.T) {
	reclaimerJobID := api.JobID("ns/reclaimer")
	victimJobID := api.JobID("ns/victim")
	otherJobID := api.JobID("ns/other")
	nodeName := "n1"

	reclaimer := testTask(reclaimerJobID, "reclaimer", "", api.Pending, 100, 1000)
	reclaimerJob := api.NewJobInfo(reclaimerJobID, reclaimer)
	reclaimerJob.Queue = "q1"

	victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q2"
	victimJob.Preemptable = true

	nonReclaimableVictim := testTask(otherJobID, "other", nodeName, api.Running, 10, 1000)
	otherJob := api.NewJobInfo(otherJobID, nonReclaimableVictim)
	otherJob.Queue = "q3"
	otherJob.Preemptable = true

	reclaimable := true
	nonReclaimable := false
	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			reclaimerJobID: reclaimerJob,
			victimJobID:    victimJob,
			otherJobID:     otherJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
			"q2": {UID: "q2", Name: "q2", Queue: &schedulingapi.Queue{Spec: schedulingapi.QueueSpec{Reclaimable: &reclaimable}}},
			"q3": {UID: "q3", Name: "q3", Queue: &schedulingapi.Queue{Spec: schedulingapi.QueueSpec{Reclaimable: &nonReclaimable}}},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-reclaim"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-reclaim", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{
		Name: nodeName,
		Tasks: map[api.TaskID]*api.TaskInfo{
			api.PodKey(victim.Pod):               victim,
			api.PodKey(nonReclaimableVictim.Pod): nonReclaimableVictim,
		},
	}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}

	action := New()
	action.allowWholeBundle = true
	pending := []*api.TaskInfo{reclaimer}
	jobNeed := utils.SumInitResreq(pending)
	victims := utils.FlattenBundles(slices.Collect(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1")))
	assert.Len(t, victims, 1)
	assert.Equal(t, api.TaskID(victim.UID), victims[0].UID)
}

func TestSelectDomainVictims_ReclaimableParentBoundary(t *testing.T) {
	nodeName := "n1"
	reclaimable := true
	nonReclaimable := false
	queue := func(name, parent string, reclaimable *bool) *api.QueueInfo {
		return &api.QueueInfo{UID: api.QueueID(name), Name: name, Queue: &schedulingapi.Queue{
			Spec: schedulingapi.QueueSpec{Parent: parent, Reclaimable: reclaimable},
		}}
	}

	// tenant-a is not reclaimable, so only a2 inside it can reclaim from a1.
	cases := []struct {
		name           string
		reclaimerQueue api.QueueID
		wantVictim     bool
	}{
		{name: "queue outside the protected parent", reclaimerQueue: "b1", wantVictim: false},
		{name: "queue inside the protected parent", reclaimerQueue: "a2", wantVictim: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reclaimerJobID := api.JobID("ns/reclaimer")
			victimJobID := api.JobID("ns/victim")

			reclaimer := testTask(reclaimerJobID, "reclaimer", "", api.Pending, 100, 1000)
			reclaimerJob := api.NewJobInfo(reclaimerJobID, reclaimer)
			reclaimerJob.Queue = tc.reclaimerQueue

			victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)
			victimJob := api.NewJobInfo(victimJobID, victim)
			victimJob.Queue = "a1"
			victimJob.Preemptable = true

			ssn := &framework.Session{
				Jobs: map[api.JobID]*api.JobInfo{
					reclaimerJobID: reclaimerJob,
					victimJobID:    victimJob,
				},
				Queues: map[api.QueueID]*api.QueueInfo{
					"root":     queue("root", "", &reclaimable),
					"tenant-a": queue("tenant-a", "root", &nonReclaimable),
					"a1":       queue("a1", "tenant-a", &reclaimable),
					"a2":       queue("a2", "tenant-a", &reclaimable),
					"tenant-b": queue("tenant-b", "root", &reclaimable),
					"b1":       queue("b1", "tenant-b", &reclaimable),
				},
				Tiers: []conf.Tier{
					{
						Plugins: []conf.PluginOption{
							{Name: "test-reclaim"},
						},
					},
				},
			}
			ssn.AddUnifiedEvictableFn("test-reclaim", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
				return candidates, 1
			})

			node := &api.NodeInfo{
				Name: nodeName,
				Tasks: map[api.TaskID]*api.TaskInfo{
					api.PodKey(victim.Pod): victim,
				},
			}
			ssn.RealNodesList = map[string][]*api.NodeInfo{
				"d1": {node},
			}

			action := New()
			action.allowWholeBundle = true
			pending := []*api.TaskInfo{reclaimer}
			jobNeed := utils.SumInitResreq(pending)
			victims := utils.FlattenBundles(slices.Collect(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1")))
			if tc.wantVictim {
				assert.Len(t, victims, 1)
				assert.Equal(t, api.TaskID(victim.UID), victims[0].UID)
			} else {
				assert.Empty(t, victims)
			}
		})
	}
}

func TestSelectDomainVictims_RespectVictimJobPreemptable(t *testing.T) {
	reclaimerJobID := api.JobID("ns/reclaimer")
	victimJobID := api.JobID("ns/victim")
	nodeName := "n1"

	reclaimer := testTask(reclaimerJobID, "reclaimer", "", api.Pending, 100, 1000)
	reclaimerJob := api.NewJobInfo(reclaimerJobID, reclaimer)
	reclaimerJob.Queue = "q1"

	victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q2"
	victimJob.Preemptable = false
	victimJob.PodGroup = &api.PodGroup{
		PodGroup: schedulingapi.PodGroup{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					v1beta1.PodPreemptable: "false",
				},
			},
		},
	}

	reclaimable := true
	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			reclaimerJobID: reclaimerJob,
			victimJobID:    victimJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
			"q2": {UID: "q2", Name: "q2", Queue: &schedulingapi.Queue{Spec: schedulingapi.QueueSpec{Reclaimable: &reclaimable}}},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-reclaim"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-reclaim", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{
		Name: nodeName,
		Tasks: map[api.TaskID]*api.TaskInfo{
			api.PodKey(victim.Pod): victim,
		},
	}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}

	action := New()
	action.allowWholeBundle = true
	pending := []*api.TaskInfo{reclaimer}
	jobNeed := utils.SumInitResreq(pending)
	victims := utils.FlattenBundles(slices.Collect(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1")))
	assert.Len(t, victims, 0)
}

func TestSelectDomainVictims_AllowVictimJobWhenPreemptableUnset(t *testing.T) {
	reclaimerJobID := api.JobID("ns/reclaimer")
	victimJobID := api.JobID("ns/victim")
	nodeName := "n1"

	reclaimer := testTask(reclaimerJobID, "reclaimer", "", api.Pending, 100, 1000)
	reclaimerJob := api.NewJobInfo(reclaimerJobID, reclaimer)
	reclaimerJob.Queue = "q1"

	victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q2"
	// Unset podgroup-level preemptability defaults to allowed for gang actions.
	victimJob.Preemptable = false
	victimJob.PodGroup = &api.PodGroup{
		PodGroup: schedulingapi.PodGroup{},
	}

	reclaimable := true
	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			reclaimerJobID: reclaimerJob,
			victimJobID:    victimJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
			"q2": {UID: "q2", Name: "q2", Queue: &schedulingapi.Queue{Spec: schedulingapi.QueueSpec{Reclaimable: &reclaimable}}},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-reclaim"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-reclaim", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{
		Name: nodeName,
		Tasks: map[api.TaskID]*api.TaskInfo{
			api.PodKey(victim.Pod): victim,
		},
	}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}

	action := New()
	action.allowWholeBundle = true
	pending := []*api.TaskInfo{reclaimer}
	jobNeed := utils.SumInitResreq(pending)
	victims := utils.FlattenBundles(slices.Collect(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1")))
	assert.Len(t, victims, 1)
	assert.Equal(t, api.TaskID(victim.UID), victims[0].UID)
}

func TestGangReclaimRespectsPreemptionPolicy(t *testing.T) {
	options.Default()

	preemptable := map[string]string{v1beta1.PodPreemptable: "true"}
	tests := []struct {
		name          string
		minAvailable  int32
		pods          []*v1.Pod
		expectEvicted []string
	}{
		{
			name:         "PreemptLowerPriority reclaims from the overused queue",
			minAvailable: 1,
			pods: []*v1.Pod{
				util.BuildPod("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg1", preemptable, nil),
				util.BuildPodWithPreemptionPolicy("c1", "reclaimer", "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "pg2", nil, nil, v1.PreemptLowerPriority),
			},
			expectEvicted: []string{"c1/victim"},
		},
		{
			name:         "default preemptionPolicy reclaims from the overused queue",
			minAvailable: 1,
			pods: []*v1.Pod{
				util.BuildPod("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg1", preemptable, nil),
				util.BuildPod("c1", "reclaimer", "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "pg2", nil, nil),
			},
			expectEvicted: []string{"c1/victim"},
		},
		{
			name:         "Never does not reclaim",
			minAvailable: 1,
			pods: []*v1.Pod{
				util.BuildPod("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("2", "2Gi"), "pg1", preemptable, nil),
				util.BuildPodWithPreemptionPolicy("c1", "reclaimer", "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "pg2", nil, nil, v1.PreemptNever),
			},
			expectEvicted: []string{},
		},
		{
			name:         "mixed policy gang does not reclaim for a Never task",
			minAvailable: 2,
			pods: []*v1.Pod{
				util.BuildPod("c1", "victim1", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", preemptable, nil),
				util.BuildPod("c1", "victim2", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", preemptable, nil),
				util.BuildPodWithPreemptionPolicy("c1", "never", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "pg2", nil, nil, v1.PreemptNever),
				util.BuildPodWithPreemptionPolicy("c1", "lower", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "pg2", nil, nil, v1.PreemptLowerPriority),
			},
			expectEvicted: []string{},
		},
	}

	trueValue := true
	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{
			{Name: conformance.PluginName},
			{Name: gang.PluginName, EnabledJobStarving: &trueValue, EnabledJobPipelined: &trueValue},
			{Name: capacity.PluginName, EnabledQueueOrder: &trueValue, EnablePreemptive: &trueValue},
		},
	}}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := uthelper.TestCommonStruct{
				Name: tt.name,
				Plugins: map[string]framework.PluginBuilder{
					conformance.PluginName: conformance.New,
					gang.PluginName:        gang.New,
					capacity.PluginName:    capacity.New,
				},
				PodGroups: []*v1beta1.PodGroup{
					util.BuildPodGroup("pg1", "c1", "q1", 1, nil, v1beta1.PodGroupRunning),
					util.BuildPodGroup("pg2", "c1", "q2", tt.minAvailable, nil, v1beta1.PodGroupInqueue),
				},
				Pods: tt.pods,
				Nodes: []*v1.Node{
					util.BuildNode("n1", api.BuildResourceList("2", "2Gi", api.ScalarResource{Name: "pods", Value: "10"}), nil),
				},
				Queues: []*v1beta1.Queue{
					util.BuildQueueWithResourcesQuantity("q1", api.BuildResourceList("0", "0Gi"), nil),
					util.BuildQueueWithResourcesQuantity("q2", api.BuildResourceList("2", "2Gi"), nil),
				},
				ExpectEvictNum: len(tt.expectEvicted),
				ExpectEvicted:  tt.expectEvicted,
			}
			test.RegisterSession(tiers, nil)
			defer test.Close()
			test.Run([]framework.Action{New()})
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func testTask(jobID api.JobID, name, node string, status api.TaskStatus, priority int32, milliCPU float64) *api.TaskInfo {
	res := (&api.Resource{MilliCPU: milliCPU}).Clone()
	return &api.TaskInfo{
		UID:         api.TaskID(name),
		Job:         jobID,
		Name:        name,
		Namespace:   "ns",
		Priority:    priority,
		Preemptable: true,
		Resreq:      res.Clone(),
		InitResreq:  res.Clone(),
		Pod: &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "ns",
				UID:       types.UID(name),
			},
		},
		NumaInfo: &api.TopologyInfo{
			ResMap: map[int]v1.ResourceList{},
		},
		TransactionContext: api.TransactionContext{
			NodeName: node,
			Status:   status,
		},
	}
}

func boolPtr(v bool) *bool { return &v }

func TestExecute_SequentialJobsReuseReleasing(t *testing.T) {
	previousOpts := options.Default()
	options.ServerOpts = options.NewServerOption()
	options.ServerOpts.MinNodesToFind = 1
	t.Cleanup(func() { options.ServerOpts = previousOpts })
	lowPriority, highPriority := int32(10), int32(100)
	podResources := api.BuildResourceList("1", "1Gi")
	nodeResources := api.BuildResourceList("1", "1Gi", api.ScalarResource{Name: "pods", Value: "1"})
	preemptable := map[string]string{v1beta1.PodPreemptable: "true"}
	nodes := []*v1.Node{
		util.BuildNode("n0", nodeResources, map[string]string{"domain": "hn-1"}),
		util.BuildNode("n1", nodeResources, map[string]string{"domain": "hn-1"}),
		util.BuildNode("n2", nodeResources, map[string]string{"domain": "hn-2"}),
		util.BuildNode("n3", nodeResources, map[string]string{"domain": "hn-2"}),
	}
	plugins := map[string]framework.PluginBuilder{
		gang.PluginName: gang.New, priority.PluginName: priority.New, predicates.PluginName: predicates.New,
		networktopologyaware.PluginName: networktopologyaware.New,
		proportion.PluginName:           proportion.New,
	}
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: priority.PluginName, EnabledJobOrder: boolPtr(true)},
		{Name: gang.PluginName, EnabledJobOrder: boolPtr(true), EnabledJobReady: boolPtr(true), EnabledJobPipelined: boolPtr(true), EnabledJobStarving: boolPtr(true)},
		{Name: predicates.PluginName, EnabledPredicate: boolPtr(true)},
		{Name: networktopologyaware.PluginName, EnabledHyperNodeGradient: boolPtr(true)},
		{Name: proportion.PluginName, EnabledReclaimable: boolPtr(true), EnabledOverused: boolPtr(true), EnabledAllocatable: boolPtr(true)},
	}}}
	topologyHighA := util.BuildPodGroupWithPrio("high-a", "ns", "infer", 1, nil, v1beta1.PodGroupInqueue, "high")
	topologyHighB := util.BuildPodGroupWithPrio("high-b", "ns", "infer", 1, nil, v1beta1.PodGroupInqueue, "high")
	domainTier := 1
	topologyHighA.Spec.NetworkTopology = &v1beta1.NetworkTopologySpec{Mode: "hard", HighestTierAllowed: &domainTier}
	topologyHighB.Spec.NetworkTopology = &v1beta1.NetworkTopologySpec{Mode: "hard", HighestTierAllowed: &domainTier}
	tests := []uthelper.TestCommonStruct{
		{
			Name:    "second requester reuses capacity released for the first",
			Plugins: plugins,
			Nodes:   nodes,
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("ns", "low-a-0", "n0", v1.PodRunning, podResources, "low-a", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "low-a-1", "n1", v1.PodRunning, podResources, "low-a", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "low-b-0", "n2", v1.PodRunning, podResources, "low-b", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "low-b-1", "n3", v1.PodRunning, podResources, "low-b", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "high-a-0", "", v1.PodPending, podResources, "high-a", nil, nil, &highPriority),
				util.BuildPodWithPriority("ns", "high-b-0", "", v1.PodPending, podResources, "high-b", nil, nil, &highPriority),
			},
			Queues:   []*v1beta1.Queue{util.BuildQueue("train", 1, nil), util.BuildQueue("infer", 1, nil)},
			PriClass: []*schedulingv1.PriorityClass{util.BuildPriorityClass("low", lowPriority), util.BuildPriorityClass("high", highPriority)},
			PodGroups: []*v1beta1.PodGroup{
				util.BuildPodGroupWithPrio("low-a", "ns", "train", 2, nil, v1beta1.PodGroupRunning, "low"),
				util.BuildPodGroupWithPrio("low-b", "ns", "train", 2, nil, v1beta1.PodGroupRunning, "low"),
				util.BuildPodGroupWithPrio("high-a", "ns", "infer", 1, nil, v1beta1.PodGroupInqueue, "high"),
				util.BuildPodGroupWithPrio("high-b", "ns", "infer", 1, nil, v1beta1.PodGroupInqueue, "high"),
			},

			ExpectEvicted:   []string{"ns/low-a-0", "ns/low-a-1"},
			ExpectEvictNum:  2,
			ExpectPipeLined: map[string][]string{"ns/high-a": {"n0", "n1"}, "ns/high-b": {"n0", "n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{
				"ns/low-b":  {api.Running: 2, api.Releasing: 0},
				"ns/low-a":  {api.Running: 0, api.Releasing: 2},
				"ns/high-a": {api.Pipelined: 1},
				"ns/high-b": {api.Pipelined: 1},
			},
		},
		{
			Name:    "first domain full: reuse releasing capacity in the second domain",
			Plugins: plugins,
			Nodes:   nodes,
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("ns", "low-a-0", "n0", v1.PodRunning, podResources, "low-a", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "low-a-1", "n1", v1.PodRunning, podResources, "low-a", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "low-b-0", "n2", v1.PodRunning, podResources, "low-b", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "low-b-1", "n3", v1.PodRunning, podResources, "low-b", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "high-a-0", "", v1.PodPending, podResources, "high-a", nil, map[string]string{"domain": "hn-2"}, &highPriority),
				util.BuildPodWithPriority("ns", "high-b-0", "", v1.PodPending, podResources, "high-b", nil, nil, &highPriority),
			},
			Queues:   []*v1beta1.Queue{util.BuildQueue("train", 1, nil), util.BuildQueue("infer", 1, nil)},
			PriClass: []*schedulingv1.PriorityClass{util.BuildPriorityClass("low", lowPriority), util.BuildPriorityClass("high", highPriority)},
			PodGroups: []*v1beta1.PodGroup{
				util.BuildPodGroupWithPrio("low-a", "ns", "train", 2, nil, v1beta1.PodGroupRunning, "low"),
				util.BuildPodGroupWithPrio("low-b", "ns", "train", 2, nil, v1beta1.PodGroupRunning, "low"),
				topologyHighA,
				topologyHighB,
			},
			HyperNodesMap: map[string]*api.HyperNodeInfo{
				"hn-1": api.NewHyperNodeInfo(&topology.HyperNode{ObjectMeta: metav1.ObjectMeta{Name: "hn-1"}, Spec: topology.HyperNodeSpec{Tier: 1}}),
				"hn-2": api.NewHyperNodeInfo(&topology.HyperNode{ObjectMeta: metav1.ObjectMeta{Name: "hn-2"}, Spec: topology.HyperNodeSpec{Tier: 1}}),
			},
			HyperNodes:          map[string]sets.Set[string]{"hn-1": sets.New("n0", "n1"), "hn-2": sets.New("n2", "n3")},
			HyperNodesSetByTier: map[int]sets.Set[string]{1: sets.New("hn-1", "hn-2")},
			ExpectEvicted:       []string{"ns/low-b-0", "ns/low-b-1"},
			ExpectEvictNum:      2,
			ExpectPipeLined:     map[string][]string{"ns/high-a": {"n2", "n3"}, "ns/high-b": {"n2", "n3"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{
				"ns/low-a":  {api.Running: 2, api.Releasing: 0},
				"ns/low-b":  {api.Running: 0, api.Releasing: 2},
				"ns/high-a": {api.Pipelined: 1},
				"ns/high-b": {api.Pipelined: 1},
			},
		},
	}
	for i, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			test.RegisterSession(tiers, nil)
			defer test.Close()
			test.Run([]framework.Action{New()})
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}
