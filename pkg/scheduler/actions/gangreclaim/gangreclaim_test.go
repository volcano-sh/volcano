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
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	schedulingapi "volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/actions/utils"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/capacity"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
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
					MaxDomainsKey:       5,
					AllowWholeBundleKey: false,
				},
			},
		},
	}
	action := New()
	action.parseArguments(ssn)
	assert.Equal(t, 5, action.maxDomains)
	assert.False(t, action.allowWholeBundle)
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
	victims := utils.FlattenBundles(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1"))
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
			victims := utils.FlattenBundles(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1"))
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
	victims := utils.FlattenBundles(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1"))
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
	victims := utils.FlattenBundles(action.selectDomainBundles(ssn, nil, reclaimerJob, pending, jobNeed, "d1"))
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
