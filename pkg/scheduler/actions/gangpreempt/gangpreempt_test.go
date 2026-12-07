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

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	pdbPolicy "k8s.io/api/policy/v1"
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
	"volcano.sh/volcano/pkg/scheduler/plugins/pdb"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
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

func TestPreemptJobInDomains(t *testing.T) {
	previousOpts := options.ServerOpts
	options.ServerOpts = options.NewServerOption()
	options.ServerOpts.MinNodesToFind = 1
	t.Cleanup(func() { options.ServerOpts = previousOpts })
	tests := []struct {
		name          string
		idleNode      bool
		releasing     bool
		reserved      bool
		candidate     bool
		wantEvictions bool
		wantPlacement bool
	}{
		{name: "idle resource without victims", idleNode: true, wantPlacement: true},
		{name: "idle resource with an eligible victim", idleNode: true, candidate: true, wantPlacement: true},
		{name: "reuse releasing resource without victims", releasing: true, wantPlacement: true},
		{name: "reuse releasing resource with an eligible victim", releasing: true, candidate: true, wantPlacement: true},
		{name: "do not reuse reserved releasing resource", releasing: true, reserved: true},
		{name: "fall back to eviction", candidate: true, wantEvictions: true, wantPlacement: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobID := api.JobID("ns/target")
			task := testTask(jobID, "target", "", api.Pending, 100, 1000)
			job := api.NewJobInfo(jobID, task)
			job.Queue, job.Priority = "q1", 100
			job.MinAvailable = 1
			jobs := map[api.JobID]*api.JobInfo{jobID: job}
			nodes := map[string]*api.NodeInfo{}
			var domainNodes []*api.NodeInfo
			addNode := func(name string) *api.NodeInfo {
				node := api.NewNodeInfo(&v1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Status:     v1.NodeStatus{Allocatable: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}},
				})
				nodes[name] = node
				domainNodes = append(domainNodes, node)
				return node
			}
			addTask := func(node *api.NodeInfo, name string, status api.TaskStatus) {
				id := api.JobID("ns/" + name)
				member := testTask(id, name, node.Name, status, 10, 1000)
				victimJob := api.NewJobInfo(id, member)
				victimJob.Queue, victimJob.Priority, victimJob.MinAvailable = "q1", 10, 1
				jobs[id] = victimJob
				if err := node.AddTask(member); err != nil {
					t.Fatal(err)
				}
			}
			if tt.idleNode || tt.releasing {
				node := addNode("available")
				if tt.releasing {
					addTask(node, "releasing", api.Releasing)
				}
				if tt.reserved {
					addTask(node, "reserved", api.Pipelined)
				}
			}
			if tt.candidate {
				addTask(addNode("victim"), "victim", api.Running)
			}
			domain := framework.ClusterTopHyperNode
			ssn := &framework.Session{
				Jobs: jobs, Nodes: nodes,
				Queues:        map[api.QueueID]*api.QueueInfo{"q1": {UID: "q1", Name: "q1"}},
				HyperNodes:    api.HyperNodeInfoMap{domain: {Name: domain}},
				RealNodesList: map[string][]*api.NodeInfo{domain: domainNodes},
				Tiers:         []conf.Tier{{Plugins: []conf.PluginOption{{Name: "permit"}}}},
			}
			ssn.AddUnifiedEvictableFn("permit", func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) { return candidates, 1 })
			stmt := framework.NewStatement(ssn)
			nominations := New().preemptJobInDomains(ssn, stmt, ssn.Queues[job.Queue], job)
			assert.Equal(t, tt.wantEvictions, stmt.HasEvictions())
			assert.Equal(t, tt.wantPlacement, len(nominations) > 0)
			if tt.wantPlacement {
				assert.Equal(t, api.Pipelined, job.Tasks[task.UID].Status)
				live := job.Tasks[task.UID]
				_, _, nominated := job.TaskSchedulingReason(task.UID)
				assert.Equal(t, live.NodeName, nominated, "zero-victim placement must publish its node nomination")
				assert.Equal(t, tt.wantEvictions, live.EvictionOccurred)
			}
			stmt.Discard()
			assert.Equal(t, api.Pending, job.Tasks[task.UID].Status)
			assert.False(t, job.Tasks[task.UID].PreserveNomination)
			_, _, nominated := job.TaskSchedulingReason(task.UID)
			assert.Empty(t, nominated)
		})
	}
}

func TestExecute_SequentialJobsReuseReleasing(t *testing.T) {
	previousOpts := options.ServerOpts
	options.ServerOpts = options.NewServerOption()
	options.ServerOpts.MinNodesToFind = 1
	t.Cleanup(func() { options.ServerOpts = previousOpts })
	for _, multiDomain := range []bool{false, true} {
		t.Run(fmt.Sprintf("multiple domains=%t", multiDomain), func(t *testing.T) {
			fixture := uthelper.TestCommonStruct{
				Name: "sequential gangs reuse one whole-bundle eviction",
				Plugins: map[string]framework.PluginBuilder{
					gang.PluginName: gang.New, priority.PluginName: priority.New, predicates.PluginName: predicates.New,
				},
				Queues:         []*v1beta1.Queue{util.BuildQueue("q1", 1, nil)},
				ExpectEvictNum: 2,
				ExpectEvicted:  []string{"ns/low-b-0", "ns/low-b-1"},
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
				fixture.PodGroups = append(fixture.PodGroups, util.BuildPodGroupWithPrio(name, "ns", "q1", int32(count), nil, phase, class))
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
				{Name: predicates.PluginName, EnabledPredicate: boolPtr(true)},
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
				case "low-a":
					assert.Equal(t, 2, len(job.TaskStatusIndex[api.Running]))
				case "low-b":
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
