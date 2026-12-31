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

package gangpreempt

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	pdbPolicy "k8s.io/api/policy/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	schedulingapi "volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topology "volcano.sh/apis/pkg/apis/topology/v1alpha1"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/actions/utils"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	networktopologyaware "volcano.sh/volcano/pkg/scheduler/plugins/network-topology-aware"
	"volcano.sh/volcano/pkg/scheduler/plugins/pdb"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestExecute_MinimizesVictimBundles(t *testing.T) {
	previousOpts := options.ServerOpts
	options.ServerOpts = options.NewServerOption()
	options.ServerOpts.MinNodesToFind = 1
	t.Cleanup(func() { options.ServerOpts = previousOpts })

	// Four 1-GPU victim jobs sort ahead of one 7-GPU victim job, so greedy
	// accumulation first selects all five bundles (11 GPUs) for a 7-GPU
	// preemptor. Only the 7-GPU victim actually has to go. One small victim
	// sits on the same node as the large one, so off-node pruning cannot
	// drop it: without bundle reprieve this test evicts it too and fails.
	// The other small victims are on nodes kept occupied by non-preemptable
	// 7-GPU fillers.
	tests := []struct {
		name            string
		smallMinMembers int32 // 1 => WHOLE bundles, 0 => SAFE bundles
	}{
		{name: "whole bundles", smallMinMembers: 1},
		{name: "safe bundles", smallMinMembers: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lowPriority, highPriority := int32(10), int32(100)
			preemptable := map[string]string{v1beta1.PodPreemptable: "true"}
			gpu := func(n string) v1.ResourceList {
				return api.BuildResourceListWithGPU("1", "1Gi", n)
			}
			nodeResources := api.BuildResourceListWithGPU("16", "16Gi", "8", api.ScalarResource{Name: "pods", Value: "10"})

			nodes := []*v1.Node{util.BuildNode("n-big", nodeResources, nil)}
			pods := []*v1.Pod{
				util.BuildPodWithPriority("ns", "z-big-0", "n-big", v1.PodRunning, gpu("7"), "z-big", preemptable, nil, &lowPriority),
				util.BuildPodWithPriority("ns", "preemptor-0", "", v1.PodPending, gpu("7"), "preemptor", nil, nil, &highPriority),
			}
			bigPG := util.BuildPodGroupWithPrio("z-big", "ns", "q1", 1, nil, v1beta1.PodGroupRunning, "low")
			bigPG.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			podGroups := []*v1beta1.PodGroup{
				bigPG,
				util.BuildPodGroupWithPrio("preemptor", "ns", "q1", 1, nil, v1beta1.PodGroupInqueue, "high"),
			}
			for i := 0; i < 4; i++ {
				small := fmt.Sprintf("a-small-%d", i)
				smallPG := util.BuildPodGroupWithPrio(small, "ns", "q1", tc.smallMinMembers, nil, v1beta1.PodGroupRunning, "low")
				smallPG.CreationTimestamp = metav1.NewTime(time.Unix(int64(2+i), 0))
				podGroups = append(podGroups, smallPG)
				if i == 0 {
					// Redundant small victim on the placed node itself.
					pods = append(pods,
						util.BuildPodWithPriority("ns", small+"-0", "n-big", v1.PodRunning, gpu("1"), small, preemptable, nil, &lowPriority))
					continue
				}
				node := fmt.Sprintf("n-small-%d", i)
				filler := fmt.Sprintf("filler-%d", i)
				nodes = append(nodes, util.BuildNode(node, nodeResources, nil))
				pods = append(pods,
					util.BuildPodWithPriority("ns", small+"-0", node, v1.PodRunning, gpu("1"), small, preemptable, nil, &lowPriority),
					util.BuildPodWithPriority("ns", filler+"-0", node, v1.PodRunning, gpu("7"), filler, nil, nil, &highPriority),
				)
				podGroups = append(podGroups,
					util.BuildPodGroupWithPrio(filler, "ns", "q1", 1, nil, v1beta1.PodGroupRunning, "high"))
			}

			test := uthelper.TestCommonStruct{
				Name: tc.name,
				Plugins: map[string]framework.PluginBuilder{
					gang.PluginName: gang.New, priority.PluginName: priority.New, predicates.PluginName: predicates.New,
				},
				Nodes:          nodes,
				Pods:           pods,
				Queues:         []*v1beta1.Queue{util.BuildQueue("q1", 1, nil)},
				PriClass:       []*schedulingv1.PriorityClass{util.BuildPriorityClass("low", lowPriority), util.BuildPriorityClass("high", highPriority)},
				PodGroups:      podGroups,
				ExpectEvicted:  []string{"ns/z-big-0"},
				ExpectEvictNum: 1,
				ExpectPipeLined: map[string][]string{
					"ns/preemptor": {"n-big"},
				},
			}
			tiers := []conf.Tier{{Plugins: []conf.PluginOption{
				{Name: priority.PluginName, EnabledJobOrder: boolPtr(true)},
				{Name: gang.PluginName, EnabledJobOrder: boolPtr(true), EnabledJobReady: boolPtr(true), EnabledJobPipelined: boolPtr(true), EnabledJobStarving: boolPtr(true)},
				{Name: predicates.PluginName, EnabledPredicate: boolPtr(true)},
			}}}
			test.RegisterSession(tiers, nil)
			defer test.Close()
			test.Run([]framework.Action{New()})
			if err := test.CheckAll(0); err != nil {
				t.Fatal(err)
			}
		})
	}
}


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

	domains := utils.PickDomainsFromGradients(gradients, 2, "")
	assert.Equal(t, []string{"d1", "d2"}, domains)
}

func TestPickDomainsFromGradients_Fallback(t *testing.T) {
	domains := utils.PickDomainsFromGradients(nil, 8, "<cluster-top-hypernode>")
	assert.Equal(t, []string{"<cluster-top-hypernode>"}, domains)
}

func TestParseArguments(t *testing.T) {
	ssn := &framework.Session{
		Configurations: []conf.Configuration{
			{
				Name: "gangpreempt",
				Arguments: map[string]interface{}{
					MaxDomainsKey:       3,
					AllowWholeBundleKey: false,
				},
			},
		},
	}
	action := New()
	action.parseArguments(ssn)
	assert.Equal(t, 3, action.maxDomains)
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
						Name: "gangpreempt",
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

func TestSelectDomainVictims_RespectAllowWholeBundle(t *testing.T) {
	preemptorJobID := api.JobID("ns/preemptor")
	victimJobID := api.JobID("ns/victim")
	nodeName := "n1"

	preemptor := testTask(preemptorJobID, "preemptor", nodeName, api.Pending, 100, 1000)
	victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)

	preemptorJob := api.NewJobInfo(preemptorJobID, preemptor)
	preemptorJob.Queue = "q1"
	preemptorJob.Priority = 100
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q1"
	victimJob.Priority = 10
	victimJob.Preemptable = true
	victimJob.MinAvailable = 1 // one running task => whole bundle only

	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			preemptorJobID: preemptorJob,
			victimJobID:    victimJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-preempt"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-preempt", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{Name: nodeName, Tasks: map[api.TaskID]*api.TaskInfo{api.PodKey(victim.Pod): victim}}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}
	action := New()

	pending := []*api.TaskInfo{preemptor}
	jobNeed := utils.SumInitResreq(pending)

	action.allowWholeBundle = false
	victimsNoWhole := utils.FlattenBundles(action.selectDomainBundles(ssn, preemptorJob, pending, jobNeed, "d1"))
	assert.Len(t, victimsNoWhole, 0)

	action.allowWholeBundle = true
	victimsWhole := utils.FlattenBundles(action.selectDomainBundles(ssn, preemptorJob, pending, jobNeed, "d1"))
	assert.Len(t, victimsWhole, 1)
	assert.Equal(t, api.TaskID(victim.UID), victimsWhole[0].UID)
}

func TestSelectDomainVictims_RespectVictimJobPreemptable(t *testing.T) {
	preemptorJobID := api.JobID("ns/preemptor")
	victimJobID := api.JobID("ns/victim")
	nodeName := "n1"

	preemptor := testTask(preemptorJobID, "preemptor", nodeName, api.Pending, 100, 1000)
	victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)

	preemptorJob := api.NewJobInfo(preemptorJobID, preemptor)
	preemptorJob.Queue = "q1"
	preemptorJob.Priority = 100
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q1"
	victimJob.Priority = 10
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

	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			preemptorJobID: preemptorJob,
			victimJobID:    victimJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-preempt"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-preempt", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{Name: nodeName, Tasks: map[api.TaskID]*api.TaskInfo{api.PodKey(victim.Pod): victim}}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}
	action := New()
	action.allowWholeBundle = true

	pending := []*api.TaskInfo{preemptor}
	jobNeed := utils.SumInitResreq(pending)
	victims := utils.FlattenBundles(action.selectDomainBundles(ssn, preemptorJob, pending, jobNeed, "d1"))
	assert.Len(t, victims, 0)
}

func TestSelectDomainVictims_AllowVictimJobWhenPreemptableUnset(t *testing.T) {
	preemptorJobID := api.JobID("ns/preemptor")
	victimJobID := api.JobID("ns/victim")
	nodeName := "n1"

	preemptor := testTask(preemptorJobID, "preemptor", nodeName, api.Pending, 100, 1000)
	victim := testTask(victimJobID, "victim", nodeName, api.Running, 10, 1000)

	preemptorJob := api.NewJobInfo(preemptorJobID, preemptor)
	preemptorJob.Queue = "q1"
	preemptorJob.Priority = 100
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q1"
	victimJob.Priority = 10
	// Unset podgroup-level preemptability defaults to allowed for gang actions.
	victimJob.Preemptable = false
	victimJob.PodGroup = &api.PodGroup{
		PodGroup: schedulingapi.PodGroup{},
	}

	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			preemptorJobID: preemptorJob,
			victimJobID:    victimJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-preempt"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-preempt", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{Name: nodeName, Tasks: map[api.TaskID]*api.TaskInfo{api.PodKey(victim.Pod): victim}}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}
	action := New()
	action.allowWholeBundle = true

	pending := []*api.TaskInfo{preemptor}
	jobNeed := utils.SumInitResreq(pending)
	victims := utils.FlattenBundles(action.selectDomainBundles(ssn, preemptorJob, pending, jobNeed, "d1"))
	assert.Len(t, victims, 1)
	assert.Equal(t, api.TaskID(victim.UID), victims[0].UID)
}

func TestGangPreemptRespectsPreemptionPolicy(t *testing.T) {
	options.Default()

	const (
		namespace = "ns"
		queueName = "q1"
		nodeName  = "n1"
	)

	lowPriority := util.BuildPriorityClass("low", 0)
	highPriority := util.BuildPriorityClass("high", 100)
	preemptable := map[string]string{v1beta1.PodPreemptable: "true"}

	tests := []struct {
		name          string
		minAvailable  int32
		pods          []*v1.Pod
		expectEvicted []string
	}{
		{
			name:         "PreemptLowerPriority evicts lower priority victim",
			minAvailable: 1,
			pods: []*v1.Pod{
				util.BuildPod(namespace, "victim", nodeName, v1.PodRunning, api.BuildResourceList("2", "2Gi"), "victim", preemptable, nil),
				util.BuildPodWithPreemptionPolicy(namespace, "preemptor", "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "preemptor", nil, nil, v1.PreemptLowerPriority),
			},
			expectEvicted: []string{"ns/victim"},
		},
		{
			name:         "default preemptionPolicy evicts lower priority victim",
			minAvailable: 1,
			pods: []*v1.Pod{
				util.BuildPod(namespace, "victim", nodeName, v1.PodRunning, api.BuildResourceList("2", "2Gi"), "victim", preemptable, nil),
				util.BuildPod(namespace, "preemptor", "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "preemptor", nil, nil),
			},
			expectEvicted: []string{"ns/victim"},
		},
		{
			name:         "Never does not evict",
			minAvailable: 1,
			pods: []*v1.Pod{
				util.BuildPod(namespace, "victim", nodeName, v1.PodRunning, api.BuildResourceList("2", "2Gi"), "victim", preemptable, nil),
				util.BuildPodWithPreemptionPolicy(namespace, "preemptor", "", v1.PodPending, api.BuildResourceList("2", "2Gi"), "preemptor", nil, nil, v1.PreemptNever),
			},
			expectEvicted: []string{},
		},
		{
			name:         "mixed policy gang does not evict for a Never task",
			minAvailable: 2,
			pods: []*v1.Pod{
				util.BuildPod(namespace, "victim1", nodeName, v1.PodRunning, api.BuildResourceList("1", "1Gi"), "victim", preemptable, nil),
				util.BuildPod(namespace, "victim2", nodeName, v1.PodRunning, api.BuildResourceList("1", "1Gi"), "victim", preemptable, nil),
				util.BuildPodWithPreemptionPolicy(namespace, "never", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "preemptor", nil, nil, v1.PreemptNever),
				util.BuildPodWithPreemptionPolicy(namespace, "lower", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "preemptor", nil, nil, v1.PreemptLowerPriority),
			},
			expectEvicted: []string{},
		},
	}

	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{
			Name:                   gang.PluginName,
			EnabledJobReady:        boolPtr(true),
			EnabledJobPipelined:    boolPtr(true),
			EnabledJobStarving:     boolPtr(true),
			EnabledSubJobReady:     boolPtr(true),
			EnabledSubJobPipelined: boolPtr(true),
			EnabledSubJobOrder:     boolPtr(true),
		},
		{
			Name:               priority.PluginName,
			EnabledJobOrder:    boolPtr(true),
			EnabledTaskOrder:   boolPtr(true),
			EnabledSubJobOrder: boolPtr(true),
			EnabledJobStarving: boolPtr(true),
		},
	}}}
	plugins := map[string]framework.PluginBuilder{
		gang.PluginName:     gang.New,
		priority.PluginName: priority.New,
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := uthelper.TestCommonStruct{
				Name:    tt.name,
				Plugins: plugins,
				PriClass: []*schedulingv1.PriorityClass{
					lowPriority,
					highPriority,
				},
				PodGroups: []*v1beta1.PodGroup{
					util.BuildPodGroupWithPrio("victim", namespace, queueName, 1, nil, v1beta1.PodGroupRunning, lowPriority.Name),
					util.BuildPodGroupWithPrio("preemptor", namespace, queueName, tt.minAvailable, nil, v1beta1.PodGroupInqueue, highPriority.Name),
				},
				Pods: tt.pods,
				Nodes: []*v1.Node{
					util.BuildNode(nodeName, api.BuildResourceList("2", "2Gi", api.ScalarResource{Name: "pods", Value: "10"}), nil),
				},
				Queues: []*v1beta1.Queue{
					util.BuildQueue(queueName, 1, nil),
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

func TestSelectDomainVictims_PDBProtectedMembers(t *testing.T) {
	const protectedLabel = "protected"

	tests := []struct {
		name             string
		members          []string // "a-prot-*" members carry the PDB label; bundles are built in name order, so they are the first (safe) candidates
		minAvailable     int32
		disruptions      int32
		withPDB          bool
		allowWholeBundle bool
		want             []string
	}{
		{
			name:             "safe bundle of PDB-protected members is dropped, the free members are evicted as a whole bundle",
			members:          []string{"a-prot-1", "a-prot-2", "b-free-1", "b-free-2"},
			minAvailable:     2,
			withPDB:          true,
			allowWholeBundle: true,
			want:             []string{"b-free-1", "b-free-2"},
		},
		{
			name:             "safe bundle keeps only the members the PDB allows to evict",
			members:          []string{"a-prot-1", "b-free-1", "b-free-2"},
			minAvailable:     1,
			withPDB:          true,
			allowWholeBundle: false,
			want:             []string{"b-free-1"},
		},
		{
			name:             "whole bundle is dropped when one member is PDB-protected",
			members:          []string{"a-prot-1", "b-free-1"},
			minAvailable:     2,
			withPDB:          true,
			allowWholeBundle: true,
			want:             []string{},
		},
		{
			name:             "PDB budget is spent across members of the podgroup",
			members:          []string{"a-prot-1", "a-prot-2", "a-prot-3"},
			minAvailable:     1,
			disruptions:      1,
			withPDB:          true,
			allowWholeBundle: true,
			want:             []string{"a-prot-1"},
		},
		{
			name:             "without a PDB every member stays evictable",
			members:          []string{"a-prot-1", "b-free-1", "b-free-2"},
			minAvailable:     1,
			withPDB:          false,
			allowWholeBundle: true,
			want:             []string{"a-prot-1", "b-free-1", "b-free-2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			preemptorJobID := api.JobID("ns/preemptor")
			victimJobID := api.JobID("ns/victim")
			nodeName := "n1"

			preemptor := testTask(preemptorJobID, "preemptor", nodeName, api.Pending, 100, 1000)
			nodeTasks := map[api.TaskID]*api.TaskInfo{}
			victims := make([]*api.TaskInfo, 0, len(tc.members))
			for _, name := range tc.members {
				task := testTask(victimJobID, name, nodeName, api.Running, 10, 1000)
				// The pdb plugin skips pods without labels, so every member is labelled.
				task.Pod.Labels = map[string]string{"app": "unprotected"}
				if strings.HasPrefix(name, "a-prot-") {
					task.Pod.Labels = map[string]string{"app": protectedLabel}
				}
				victims = append(victims, task)
				nodeTasks[api.PodKey(task.Pod)] = task
			}

			preemptorJob := api.NewJobInfo(preemptorJobID, preemptor)
			preemptorJob.Queue = "q1"
			preemptorJob.Priority = 100
			victimJob := api.NewJobInfo(victimJobID, victims...)
			victimJob.Queue = "q1"
			victimJob.Priority = 10
			victimJob.Preemptable = true
			victimJob.MinAvailable = tc.minAvailable

			client := fake.NewSimpleClientset()
			informerFactory := informers.NewSharedInformerFactory(client, 0)
			if tc.withPDB {
				err := informerFactory.Policy().V1().PodDisruptionBudgets().Informer().GetStore().Add(&pdbPolicy.PodDisruptionBudget{
					ObjectMeta: metav1.ObjectMeta{Name: "protected-pdb", Namespace: "ns"},
					Spec: pdbPolicy.PodDisruptionBudgetSpec{
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": protectedLabel}},
					},
					Status: pdbPolicy.PodDisruptionBudgetStatus{DisruptionsAllowed: tc.disruptions},
				})
				assert.NoError(t, err)
			}
			schedulerCache := cache.NewDefaultMockSchedulerCache("volcano")
			schedulerCache.SetSharedInformerFactory(informerFactory)

			ssn := framework.OpenSession(schedulerCache, []conf.Tier{
				{Plugins: []conf.PluginOption{{Name: pdb.PluginName}}},
			}, nil)
			origJobs, origQueues := ssn.Jobs, ssn.Queues
			defer func() {
				ssn.Jobs, ssn.Queues = origJobs, origQueues
				framework.CloseSession(ssn)
			}()
			pdb.New(framework.Arguments{}).OnSessionOpen(ssn)

			ssn.Jobs = map[api.JobID]*api.JobInfo{preemptorJobID: preemptorJob, victimJobID: victimJob}
			ssn.Queues = map[api.QueueID]*api.QueueInfo{"q1": {UID: "q1", Name: "q1"}}
			ssn.RealNodesList = map[string][]*api.NodeInfo{"d1": {{Name: nodeName, Tasks: nodeTasks}}}

			action := New()
			action.allowWholeBundle = tc.allowWholeBundle
			pending := []*api.TaskInfo{preemptor}
			bundles := action.selectDomainBundles(ssn, preemptorJob, pending, utils.SumInitResreq(pending), "d1")

			got := []string{}
			for _, task := range utils.FlattenBundles(bundles) {
				got = append(got, task.Name)
			}
			sort.Strings(got)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSelectDomainBundles_VictimOrder(t *testing.T) {
	tests := []struct {
		name          string
		largePriority int32
		largeTasks    int
		largeCreated  int64
		want          []api.JobID
	}{
		{
			name: "ROI precedes creation time for equal priorities", largePriority: 10,
			largeTasks: 4, largeCreated: 2, want: []api.JobID{"a-small", "z-large"},
		},
		{
			name: "ROI precedes UID for equal creation times", largePriority: 10,
			largeTasks: 4, largeCreated: 1, want: []api.JobID{"a-small", "z-large"},
		},
		{
			name: "lower priority precedes higher ROI", largePriority: 5,
			largeTasks: 4, largeCreated: 2, want: []api.JobID{"z-large", "a-small"},
		},
		{
			name: "newer job breaks equal ROI tie", largePriority: 10,
			largeTasks: 2, largeCreated: 2, want: []api.JobID{"z-large", "a-small"},
		},
		{
			name: "UID breaks equal ROI and creation time tie", largePriority: 10,
			largeTasks: 2, largeCreated: 1, want: []api.JobID{"a-small", "z-large"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			preemptor := testTask("preemptor", "preemptor", "", api.Pending, 100, 1000)
			preemptorJob := api.NewJobInfo("preemptor", preemptor)
			preemptorJob.Priority = 100
			preemptorJob.Queue = "q1"
			ssn := framework.OpenSession(cache.NewDefaultMockSchedulerCache("volcano"), nil, nil)
			originalJobs := ssn.Jobs
			defer func() {
				ssn.Jobs = originalJobs
				framework.CloseSession(ssn)
			}()
			ssn.Jobs = map[api.JobID]*api.JobInfo{"preemptor": preemptorJob}
			ssn.RealNodesList = map[string][]*api.NodeInfo{}
			ssn.Tiers = []conf.Tier{{Plugins: []conf.PluginOption{
				{Name: priority.PluginName, EnabledJobOrder: boolPtr(true)},
				{Name: "drf", EnabledJobOrder: boolPtr(false)},
				{Name: "test-preempt"},
			}}}
			priority.New(nil).OnSessionOpen(ssn)
			for _, victim := range []struct {
				id       api.JobID
				priority int32
				tasks    int
				created  int64
			}{
				{id: "a-small", priority: 10, tasks: 2, created: 1},
				{id: "z-large", priority: tc.largePriority, tasks: tc.largeTasks, created: tc.largeCreated},
			} {
				job := api.NewJobInfo(victim.id)
				job.Priority = victim.priority
				job.Queue = "q1"
				job.Preemptable = true
				job.MinAvailable = int32(victim.tasks)
				job.CreationTimestamp = metav1.NewTime(time.Unix(victim.created, 0))
				for i := 0; i < victim.tasks; i++ {
					name := fmt.Sprintf("%s-%d", victim.id, i)
					task := testTask(victim.id, name, name, api.Running, victim.priority, 1000)
					job.AddTaskInfo(task)
					// Each job contributes one task in this domain; its other
					// running tasks still contribute to the whole-bundle cost.
					if i == 0 {
						ssn.RealNodesList["d1"] = append(ssn.RealNodesList["d1"], &api.NodeInfo{
							Name: name, Tasks: map[api.TaskID]*api.TaskInfo{task.UID: task},
						})
					}
				}
				ssn.Jobs[job.UID] = job
			}
			var approvedOrder []api.JobID
			ssn.AddUnifiedEvictableFn("test-preempt", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
				for _, task := range candidates {
					approvedOrder = append(approvedOrder, task.Job)
				}
				return candidates, 1
			})
			pending := []*api.TaskInfo{preemptor}
			bundles := New().selectDomainBundles(ssn, preemptorJob, pending, utils.SumInitResreq(pending), "d1")
			var got []api.JobID
			for _, bundle := range bundles {
				got = append(got, bundle.Job.UID)
			}
			assert.Equal(t, tc.want, approvedOrder, "order presented to eviction plugins")
			assert.Equal(t, tc.want, got, "order after plugin approval")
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
	previousOpts := options.ServerOpts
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
	}
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: priority.PluginName, EnabledJobOrder: boolPtr(true)},
		{Name: gang.PluginName, EnabledJobOrder: boolPtr(true), EnabledJobReady: boolPtr(true), EnabledJobPipelined: boolPtr(true), EnabledJobStarving: boolPtr(true)},
		{Name: predicates.PluginName, EnabledPredicate: boolPtr(true)},
		{Name: networktopologyaware.PluginName, EnabledHyperNodeGradient: boolPtr(true)},
	}}}
	topologyHighA := util.BuildPodGroupWithPrio("high-a", "ns", "q1", 1, nil, v1beta1.PodGroupInqueue, "high")
	topologyHighB := util.BuildPodGroupWithPrio("high-b", "ns", "q1", 1, nil, v1beta1.PodGroupInqueue, "high")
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
			Queues:   []*v1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			PriClass: []*schedulingv1.PriorityClass{util.BuildPriorityClass("low", lowPriority), util.BuildPriorityClass("high", highPriority)},
			PodGroups: []*v1beta1.PodGroup{
				util.BuildPodGroupWithPrio("low-a", "ns", "q1", 2, nil, v1beta1.PodGroupRunning, "low"),
				util.BuildPodGroupWithPrio("low-b", "ns", "q1", 2, nil, v1beta1.PodGroupRunning, "low"),
				util.BuildPodGroupWithPrio("high-a", "ns", "q1", 1, nil, v1beta1.PodGroupInqueue, "high"),
				util.BuildPodGroupWithPrio("high-b", "ns", "q1", 1, nil, v1beta1.PodGroupInqueue, "high"),
			},

			// Equal plugin order, ROI and creation time use ascending Job UID.
			ExpectEvicted:   []string{"ns/low-a-0", "ns/low-a-1"},
			ExpectEvictNum:  2,
			ExpectPipeLined: map[string][]string{"ns/high-a": {"n0", "n1"}, "ns/high-b": {"n0", "n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{
				"ns/low-a":  {api.Running: 0, api.Releasing: 2},
				"ns/low-b":  {api.Running: 2, api.Releasing: 0},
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
			Queues:   []*v1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			PriClass: []*schedulingv1.PriorityClass{util.BuildPriorityClass("low", lowPriority), util.BuildPriorityClass("high", highPriority)},
			PodGroups: []*v1beta1.PodGroup{
				util.BuildPodGroupWithPrio("low-a", "ns", "q1", 2, nil, v1beta1.PodGroupRunning, "low"),
				util.BuildPodGroupWithPrio("low-b", "ns", "q1", 2, nil, v1beta1.PodGroupRunning, "low"),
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

func TestExecute_ZeroVictimCapacityFilter(t *testing.T) {
	previousOpts := options.ServerOpts
	options.ServerOpts = options.NewServerOption()
	options.ServerOpts.MinNodesToFind = 1
	t.Cleanup(func() { options.ServerOpts = previousOpts })
	tests := []struct {
		name            string
		cpu             string
		npu             string
		optionalSubJobs bool
		wantCalls       int
		wantPipelined   int
	}{
		{name: "full domain skips simulation", cpu: "0"},
		{name: "insufficient capacity for one whole subjob skips simulation", cpu: "1"},
		{name: "sufficient capacity runs simulation", cpu: "2", wantCalls: 2, wantPipelined: 2},
		{name: "optional subjobs still require total capacity before simulation", cpu: "1", optionalSubJobs: true},
		{name: "total capacity permits existing partial startup behavior", cpu: "2", optionalSubJobs: true, wantCalls: 1, wantPipelined: 1},
		{name: "insufficient extended resource skips simulation", cpu: "2", npu: "0"},
		{name: "sufficient extended resource runs simulation", cpu: "2", npu: "2", wantCalls: 2, wantPipelined: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pg := util.BuildPodGroup("target", "ns", "q1", 2, nil, v1beta1.PodGroupInqueue)
			if tc.optionalSubJobs {
				pg.Spec.MinMember = 1
				pg.Spec.SubGroupPolicy = []v1beta1.SubGroupPolicySpec{util.BuildSubGroupPolicyWithMinSubGroups("workers", []string{"replica"}, "", 0, 1, 1)}
			}
			nodeResources := api.BuildResourceList(tc.cpu, "2Gi", api.ScalarResource{Name: "pods", Value: "2"})
			taskResources := api.BuildResourceList("1", "1Gi")
			if tc.npu != "" {
				nodeResources["example.com/npu"] = resource.MustParse(tc.npu)
				taskResources["example.com/npu"] = resource.MustParse("1")
			}
			fixture := uthelper.TestCommonStruct{
				Name:      tc.name,
				Plugins:   map[string]framework.PluginBuilder{gang.PluginName: gang.New, priority.PluginName: priority.New},
				Nodes:     []*v1.Node{util.BuildNode("n1", nodeResources, nil)},
				Queues:    []*v1beta1.Queue{util.BuildQueue("q1", 1, nil)},
				PodGroups: []*v1beta1.PodGroup{pg},
			}
			for i := 0; i < 2; i++ {
				fixture.Pods = append(fixture.Pods, util.BuildPod("ns", fmt.Sprintf("target-%d", i), "", v1.PodPending, taskResources, "target", map[string]string{"replica": fmt.Sprint(i)}, nil))
			}
			tiers := []conf.Tier{{Plugins: []conf.PluginOption{
				{Name: gang.PluginName, EnabledJobReady: boolPtr(true), EnabledJobPipelined: boolPtr(true), EnabledJobStarving: boolPtr(true)},
				{Name: priority.PluginName, EnabledJobOrder: boolPtr(true)},
			}}}
			ssn := fixture.RegisterSession(tiers, nil)
			defer fixture.Close()
			ssn.Tiers = append(ssn.Tiers, conf.Tier{Plugins: []conf.PluginOption{{Name: "count-trials", EnabledPredicate: boolPtr(true)}}})
			calls := 0
			ssn.AddPrePredicateFn("count-trials", func(*api.TaskInfo) error { calls++; return nil })
			fixture.Run([]framework.Action{New()})
			assert.Equal(t, tc.wantCalls, calls)
			assert.Equal(t, tc.wantPipelined, len(ssn.Jobs["ns/target"].TaskStatusIndex[api.Pipelined]))
			if err := fixture.CheckEvict(0); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSelectDomainVictims_AllocatedTask(t *testing.T) {
	preemptorJobID := api.JobID("ns/preemptor")
	victimJobID := api.JobID("ns/victim")
	nodeName := "n1"

	preemptor := testTask(preemptorJobID, "preemptor", nodeName, api.Pending, 100, 1000)
	victim := testTask(victimJobID, "victim", nodeName, api.Allocated, 10, 1000)

	preemptorJob := api.NewJobInfo(preemptorJobID, preemptor)
	preemptorJob.Queue = "q1"
	preemptorJob.Priority = 100
	victimJob := api.NewJobInfo(victimJobID, victim)
	victimJob.Queue = "q1"
	victimJob.Priority = 10
	// Unset podgroup-level preemptability defaults to allowed for gang actions.
	victimJob.Preemptable = false
	victimJob.PodGroup = &api.PodGroup{
		PodGroup: schedulingapi.PodGroup{},
	}

	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			preemptorJobID: preemptorJob,
			victimJobID:    victimJob,
		},
		Queues: map[api.QueueID]*api.QueueInfo{
			"q1": {UID: "q1", Name: "q1"},
		},
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "test-preempt"},
				},
			},
		},
	}
	ssn.AddUnifiedEvictableFn("test-preempt", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return candidates, 1
	})

	node := &api.NodeInfo{Name: nodeName, Tasks: map[api.TaskID]*api.TaskInfo{api.PodKey(victim.Pod): victim}}
	ssn.RealNodesList = map[string][]*api.NodeInfo{
		"d1": {node},
	}
	action := New()
	action.allowWholeBundle = true

	pending := []*api.TaskInfo{preemptor}
	jobNeed := utils.SumInitResreq(pending)
	victims := utils.FlattenBundles(action.selectDomainBundles(ssn, preemptorJob, pending, jobNeed, "d1"))
	assert.Len(t, victims, 1)
	assert.Equal(t, api.TaskID(victim.UID), victims[0].UID)
}
