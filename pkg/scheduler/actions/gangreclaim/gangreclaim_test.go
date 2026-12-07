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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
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
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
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
	previousOpts := options.ServerOpts
	options.ServerOpts = options.NewServerOption()
	options.ServerOpts.MinNodesToFind = 1
	t.Cleanup(func() { options.ServerOpts = previousOpts })
	for _, multiDomain := range []bool{false, true} {
		t.Run(fmt.Sprintf("multiple domains=%t", multiDomain), func(t *testing.T) {
			evictedJob, untouchedJob := "low-a", "low-b"
			if multiDomain {
				evictedJob, untouchedJob = "low-b", "low-a"
			}
			fixture := uthelper.TestCommonStruct{
				Name: "sequential gangs reuse one whole-bundle eviction",
				Plugins: map[string]framework.PluginBuilder{
					gang.PluginName: gang.New, priority.PluginName: priority.New, predicates.PluginName: predicates.New, proportion.PluginName: proportion.New,
				},
				Queues:         []*v1beta1.Queue{util.BuildQueue("train", 1, nil), util.BuildQueue("infer", 1, nil)},
				ExpectEvictNum: 2,
				ExpectEvicted:  []string{"ns/" + evictedJob + "-0", "ns/" + evictedJob + "-1"},
			}
			fixture.PriClass = append(fixture.PriClass, util.BuildPriorityClass("low", 10), util.BuildPriorityClass("high", 100))
			for i := 0; i < 4; i++ {
				name := fmt.Sprintf("n%d", i)
				fixture.Nodes = append(fixture.Nodes, util.BuildNode(name, api.BuildResourceList("1", "1Gi", api.ScalarResource{Name: "pods", Value: "1"}), map[string]string{"domain": fmt.Sprintf("hn-%d", i/2+1)}))
			}
			for _, name := range []string{"low-a", "low-b", "high-a", "high-b"} {
				count, class, phase := 2, "low", v1beta1.PodGroupRunning
				if strings.HasPrefix(name, "high") {
					count, class, phase = 1, "high", v1beta1.PodGroupInqueue
				}
				queue := "train"
				if class == "high" {
					queue = "infer"
				}
				fixture.PodGroups = append(fixture.PodGroups, util.BuildPodGroupWithPrio(name, "ns", queue, int32(count), nil, phase, class))
				for i := 0; i < count; i++ {
					node, status, priorityValue := "", v1.PodPending, int32(100)
					if class == "low" {
						offset := 0
						if name == "low-b" {
							offset = 2
						}
						node, status, priorityValue = fmt.Sprintf("n%d", offset+i), v1.PodRunning, 10
					}
					pod := util.BuildPodWithPriority("ns", fmt.Sprintf("%s-%d", name, i), node, status, api.BuildResourceList("1", "1Gi"), name, map[string]string{v1beta1.PodPreemptable: "true"}, nil, &priorityValue)
					if multiDomain && name == "high-a" {
						pod.Spec.NodeSelector = map[string]string{"domain": "hn-2"}
					}
					fixture.Pods = append(fixture.Pods, pod)
				}
			}
			if multiDomain {
				fixture.HyperNodesMap = map[string]*api.HyperNodeInfo{}
				fixture.HyperNodes = map[string]sets.Set[string]{"hn-1": sets.New("n0", "n1"), "hn-2": sets.New("n2", "n3")}
				fixture.HyperNodesSetByTier = map[int]sets.Set[string]{1: sets.New("hn-1", "hn-2")}
				for _, name := range []string{"hn-1", "hn-2"} {
					fixture.HyperNodesMap[name] = api.NewHyperNodeInfo(&topology.HyperNode{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: topology.HyperNodeSpec{Tier: 1}})
				}
			}
			tiers := []conf.Tier{{Plugins: []conf.PluginOption{
				{Name: priority.PluginName, EnabledJobOrder: boolPtr(true)},
				{Name: gang.PluginName, EnabledJobOrder: boolPtr(true), EnabledJobReady: boolPtr(true), EnabledJobPipelined: boolPtr(true), EnabledJobStarving: boolPtr(true)},
				{Name: predicates.PluginName, EnabledPredicate: boolPtr(true)}, {Name: proportion.PluginName, EnabledReclaimable: boolPtr(true), EnabledOverused: boolPtr(true), EnabledAllocatable: boolPtr(true)},
			}}}
			ssn := fixture.RegisterSession(tiers, nil)
			defer fixture.Close()
			if multiDomain {
				// Control the topology provider's domain order; resource accounting,
				// gang admission, predicates and eviction still use the production path.
				ssn.Tiers = append(ssn.Tiers, conf.Tier{Plugins: []conf.PluginOption{{Name: "test-domains", EnabledHyperNodeGradient: boolPtr(true)}}})
				ssn.AddHyperNodeGradientForJobFn("test-domains", func(_ *api.JobInfo, _ *api.HyperNodeInfo, _ api.SearchPurpose) api.HyperNodeGradientResult {
					return api.HyperNodeGradientResult{Gradients: [][]*api.HyperNodeInfo{{ssn.HyperNodes["hn-1"], ssn.HyperNodes["hn-2"]}}}
				})
			}
			fixture.Run([]framework.Action{New()})
			if err := fixture.CheckEvict(0); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"low-a", "low-b", "high-a", "high-b"} {
				job := ssn.Jobs[api.JobID("ns/"+name)]
				if !assert.NotNil(t, job) {
					continue
				}
				switch name {
				case untouchedJob:
					assert.Equal(t, 2, len(job.TaskStatusIndex[api.Running]))
				case evictedJob:
					assert.Equal(t, 2, len(job.TaskStatusIndex[api.Releasing]))
				default:
					assert.Equal(t, 1, len(job.TaskStatusIndex[api.Pipelined]))
					for _, task := range job.Tasks {
						_, _, nominated := job.TaskSchedulingReason(task.UID)
						assert.Equal(t, task.NodeName, nominated)
						assert.Equal(t, name == "high-a", task.EvictionOccurred)
						assert.True(t, task.PreserveNomination)
						if multiDomain {
							assert.Contains(t, []string{"n2", "n3"}, task.NodeName)
						}
					}
				}
			}
		})
	}
}
