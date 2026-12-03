/*
Copyright 2024 The Volcano Authors.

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

package framework

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func newFitErr(taskName, nodeName string, sts ...*api.Status) *api.FitError {
	return api.NewFitErrWithStatus(&api.TaskInfo{Name: taskName}, &api.NodeInfo{Name: nodeName}, sts...)
}

func TestFilterOutPreemptMayNotHelpNodes(t *testing.T) {
	tests := []struct {
		Name      string
		PodGroups []*schedulingv1.PodGroup
		Pods      []*v1.Pod
		Nodes     []*v1.Node
		Queues    []*schedulingv1.Queue
		status    map[api.TaskID]*api.FitError
		want      map[api.TaskID][]string // task's nodes name list which is helpful for preemption
	}{
		{
			Name:      "all are helpful for preemption",
			PodGroups: []*schedulingv1.PodGroup{util.BuildPodGroup("pg1", "c1", "c1", 1, nil, schedulingv1.PodGroupInqueue)},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("2", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "master"}, nil),
				util.BuildPod("c1", "p2", "", v1.PodPending, api.BuildResourceList("2", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "worker"}, nil),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "4Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{"nodeRole": "worker"}),
				util.BuildNode("n2", api.BuildResourceList("2", "4Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{"nodeRole": "worker"}),
			},
			Queues: []*schedulingv1.Queue{util.BuildQueue("c1", 1, nil)},
			status: map[api.TaskID]*api.FitError{},
			want:   map[api.TaskID][]string{"c1-p2": {"n1", "n2"}, "c1-p1": {"n1", "n2"}},
		},
		{
			Name:      "master predicate failed: node selector does not match",
			PodGroups: []*schedulingv1.PodGroup{util.BuildPodGroup("pg1", "c1", "c1", 1, nil, schedulingv1.PodGroupInqueue)},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("2", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "master"}, map[string]string{"nodeRole": "master"}),
				util.BuildPod("c1", "p2", "", v1.PodPending, api.BuildResourceList("2", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "worker"}, map[string]string{"nodeRole": "worker"}),
			},
			Nodes:  []*v1.Node{util.BuildNode("n1", api.BuildResourceList("2", "4Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{"nodeRole": "worker"})},
			Queues: []*schedulingv1.Queue{util.BuildQueue("c1", 1, nil)},
			status: map[api.TaskID]*api.FitError{"c1-p1": newFitErr("c1-p1", "n1", &api.Status{Reason: "node(s) didn't match Pod's node selector", Code: api.UnschedulableAndUnresolvable})},
			want:   map[api.TaskID][]string{"c1-p2": {"n1"}, "c1-p1": {}},
		},
		{
			Name:      "p1,p3 has node fit error",
			PodGroups: []*schedulingv1.PodGroup{util.BuildPodGroup("pg1", "c1", "c1", 2, map[string]int32{"master": 1, "worker": 1}, schedulingv1.PodGroupInqueue)},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "p0", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "master"}, map[string]string{"nodeRole": "master"}),
				util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "master"}, map[string]string{"nodeRole": "master"}),
				util.BuildPod("c1", "p2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "worker"}, map[string]string{"nodeRole": "worker"}),
				util.BuildPod("c1", "p3", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", map[string]string{"volcano.sh/task-spec": "worker"}, map[string]string{"nodeRole": "worker"}),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("1", "2Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{"nodeRole": "master"}),
				util.BuildNode("n2", api.BuildResourceList("1", "2Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{"nodeRole": "worker"}),
			},
			Queues: []*schedulingv1.Queue{util.BuildQueue("c1", 1, nil)},
			status: map[api.TaskID]*api.FitError{
				"c1-p1": newFitErr("c1-p1", "n2", &api.Status{Reason: "node(s) didn't match Pod's node selector", Code: api.UnschedulableAndUnresolvable}),
				"c1-p3": newFitErr("c1-p3", "n1", &api.Status{Reason: "node(s) didn't match Pod's node selector", Code: api.UnschedulableAndUnresolvable}),
			},
			// notes that are useful for preempting
			want: map[api.TaskID][]string{
				"c1-p0": {"n1", "n2"},
				"c1-p1": {"n1"},
				"c1-p2": {"n1", "n2"},
				"c1-p3": {"n2"},
			},
		},
	}

	for i, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			scherCache := cache.NewDefaultMockSchedulerCache("test-scheduler")
			for _, node := range test.Nodes {
				scherCache.AddOrUpdateNode(node)
			}
			for _, pod := range test.Pods {
				scherCache.AddPod(pod)
			}
			for _, pg := range test.PodGroups {
				scherCache.AddPodGroupV1beta1(pg)
			}
			for _, queue := range test.Queues {
				scherCache.AddQueueV1beta1(queue)
			}
			ssn := OpenSession(scherCache, nil, nil)
			defer CloseSession(ssn)
			for _, job := range ssn.Jobs {
				for _, task := range job.TaskStatusIndex[api.Pending] {
					if fitErr, exist := test.status[task.UID]; exist {
						fe := api.NewFitErrors()
						fe.SetNodeError(fitErr.NodeName, fitErr)
						job.NodesFitErrors[task.UID] = fe
					}

					// check potential nodes
					potentialNodes := ssn.FilterOutUnschedulableAndUnresolvableNodesForTask(task)
					want := test.want[task.UID]
					got := make([]string, 0, len(potentialNodes))
					for _, node := range potentialNodes {
						got = append(got, node.Name)
					}
					assert.Equal(t, want, got, fmt.Sprintf("case %d: task %s", i, task.UID))
				}
			}
		})
	}
}

func TestUnifiedEvictable_TierWalkAndIntersection(t *testing.T) {
	taskA := &api.TaskInfo{UID: "a"}
	taskB := &api.TaskInfo{UID: "b"}
	taskC := &api.TaskInfo{UID: "c"}
	candidates := []*api.TaskInfo{taskA, taskB, taskC}
	ctx := &api.EvictionContext{Kind: api.EvictionKindGangPreempt}

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "p1"},
					{Name: "p2"},
				},
			},
		},
		unifiedEvictableFns: map[string]api.UnifiedEvictableFn{},
	}

	ssn.AddUnifiedEvictableFn("p1", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return []*api.TaskInfo{taskA, taskB}, 1
	})
	ssn.AddUnifiedEvictableFn("p2", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return []*api.TaskInfo{taskB, taskC}, 1
	})

	result := ssn.UnifiedEvictable(ctx, candidates)
	assert.Len(t, result, 1)
	assert.Equal(t, api.TaskID("b"), result[0].UID)
}

func TestUnifiedEvictable_AbstainSkipped(t *testing.T) {
	taskA := &api.TaskInfo{UID: "a"}
	ctx := &api.EvictionContext{Kind: api.EvictionKindGangPreempt}

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "abstainer"},
					{Name: "permitter"},
				},
			},
		},
		unifiedEvictableFns: map[string]api.UnifiedEvictableFn{},
	}

	ssn.AddUnifiedEvictableFn("abstainer", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return nil, 0
	})
	ssn.AddUnifiedEvictableFn("permitter", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return []*api.TaskInfo{taskA}, 1
	})

	result := ssn.UnifiedEvictable(ctx, []*api.TaskInfo{taskA})
	assert.Len(t, result, 1)
	assert.Equal(t, api.TaskID("a"), result[0].UID)
}

func TestUnifiedEvictable_EmptyCandidatesBlocksTier(t *testing.T) {
	taskA := &api.TaskInfo{UID: "a"}
	ctx := &api.EvictionContext{Kind: api.EvictionKindGangReclaim}

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "blocker"},
					{Name: "permitter"},
				},
			},
			{
				Plugins: []conf.PluginOption{
					{Name: "fallback"},
				},
			},
		},
		unifiedEvictableFns: map[string]api.UnifiedEvictableFn{},
	}

	ssn.AddUnifiedEvictableFn("blocker", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return []*api.TaskInfo{}, 1 // non-abstain + empty => block
	})
	ssn.AddUnifiedEvictableFn("permitter", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return []*api.TaskInfo{taskA}, 1
	})
	ssn.AddUnifiedEvictableFn("fallback", func(_ *api.EvictionContext, c []*api.TaskInfo) ([]*api.TaskInfo, int) {
		return []*api.TaskInfo{taskA}, 1
	})

	result := ssn.UnifiedEvictable(ctx, []*api.TaskInfo{taskA})
	// blocker in tier 0 returns empty with Permit, which sets victims=nil and breaks.
	// victims is nil after the tier-0 loop so tier 1 is tried and fallback returns taskA.
	assert.Len(t, result, 1)
	assert.Equal(t, api.TaskID("a"), result[0].UID)
}

func TestUnifiedEvictable_NoPluginsReturnsNil(t *testing.T) {
	ctx := &api.EvictionContext{Kind: api.EvictionKindGangPreempt}
	ssn := &Session{
		Tiers: []conf.Tier{
			{Plugins: []conf.PluginOption{{Name: "noop"}}},
		},
		unifiedEvictableFns: map[string]api.UnifiedEvictableFn{},
	}

	result := ssn.UnifiedEvictable(ctx, []*api.TaskInfo{{UID: "a"}})
	assert.Nil(t, result)
}

func TestUnifiedEvictable_ContextPassedThrough(t *testing.T) {
	taskA := &api.TaskInfo{UID: "a"}
	job := &api.JobInfo{UID: "job1", Priority: 42}
	ctx := &api.EvictionContext{
		Kind:      api.EvictionKindGangReclaim,
		Job:       job,
		HyperNode: "hn1",
	}

	var receivedCtx *api.EvictionContext
	ssn := &Session{
		Tiers: []conf.Tier{
			{Plugins: []conf.PluginOption{{Name: "spy"}}},
		},
		unifiedEvictableFns: map[string]api.UnifiedEvictableFn{},
	}
	ssn.AddUnifiedEvictableFn("spy", func(c *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		receivedCtx = c
		return candidates, 1
	})

	ssn.UnifiedEvictable(ctx, []*api.TaskInfo{taskA})
	assert.Equal(t, api.EvictionKindGangReclaim, receivedCtx.Kind)
	assert.Equal(t, api.JobID("job1"), receivedCtx.Job.UID)
	assert.Equal(t, "hn1", receivedCtx.HyperNode)
}

func TestHyperNodeGradientForJobFn_ForwardsPurposeAndIntersectsPlugins(t *testing.T) {
	enabled := true
	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "p1", EnabledHyperNodeGradient: &enabled},
					{Name: "p2", EnabledHyperNodeGradient: &enabled},
				},
			},
		},
		hyperNodeGradientForJobFns: map[string]api.HyperNodeGradientForJobFn{},
	}

	root := &api.HyperNodeInfo{Name: "root"}
	hn1 := &api.HyperNodeInfo{Name: "hn1"}
	hn2 := &api.HyperNodeInfo{Name: "hn2"}

	var gotPurpose api.SearchPurpose
	ssn.AddHyperNodeGradientForJobFn("p1", func(job *api.JobInfo, hyperNode *api.HyperNodeInfo, purpose api.SearchPurpose) api.HyperNodeGradientResult {
		gotPurpose = purpose
		return api.HyperNodeGradientResult{Gradients: [][]*api.HyperNodeInfo{{hn1}}}
	})
	ssn.AddHyperNodeGradientForJobFn("p2", func(job *api.JobInfo, hyperNode *api.HyperNodeInfo, purpose api.SearchPurpose) api.HyperNodeGradientResult {
		return api.HyperNodeGradientResult{Gradients: [][]*api.HyperNodeInfo{{hn2}}}
	})

	result, stats := ssn.HyperNodeGradientForJobFn(&api.JobInfo{}, root, api.PurposeEvict)
	assert.Equal(t, api.PurposeEvict, gotPurpose)
	assert.Empty(t, result)
	assert.NotNil(t, stats)
}

func TestHyperNodeGradientForJobFn_NoPluginKeepsCurrentFallback(t *testing.T) {
	ssn := &Session{
		hyperNodeGradientForJobFns: map[string]api.HyperNodeGradientForJobFn{},
	}
	root := &api.HyperNodeInfo{Name: "root"}
	result, _ := ssn.HyperNodeGradientForJobFn(&api.JobInfo{}, root, api.PurposeEvict)
	assert.Equal(t, [][]*api.HyperNodeInfo{{root}}, result)
}

func TestPrePredicateFnRecordsUnschedulablePlugin(t *testing.T) {
	enabled := true
	newSession := func(fn api.PrePredicateFn) *Session {
		ssn := &Session{
			Tiers:                        []conf.Tier{{Plugins: []conf.PluginOption{{Name: "predicates", EnabledPredicate: &enabled}}}},
			prePredicateFns:              make(map[string]api.PrePredicateFn),
			unschedulableJobCacheEnabled: true,
		}
		ssn.AddPrePredicateFn("predicates", fn)
		return ssn
	}
	task := &api.TaskInfo{UID: "task", Job: "job"}

	ssn := newSession(func(*api.TaskInfo) error {
		return &api.PrePredicateError{Plugin: "NodeAffinity", Reason: "no matching node"}
	})
	assert.EqualError(t, ssn.PrePredicateFn(task), "no matching node")
	assert.Equal(t, []unschedulable.Rejection{{
		Plugin: "NodeAffinity",
		Source: unschedulable.RejectionPredicate,
		Tasks:  []api.TaskID{"task"},
	}}, ssn.rejectionsForJob("job"))

	ssn = newSession(func(*api.TaskInfo) error { return fmt.Errorf("internal failure") })
	assert.EqualError(t, ssn.PrePredicateFn(task), "internal failure")
	assert.Empty(t, ssn.rejectionsForJob("job"))
}

type fakeUnschedulableCache struct {
	cached    map[api.JobID][]unschedulable.Rejection
	recorded  map[api.JobID][]unschedulable.Rejection
	forgotten sets.Set[api.JobID]
}

func (f *fakeUnschedulableCache) AddHintProvider(string, unschedulable.HintProvider) {}

func (f *fakeUnschedulableCache) BeginSession() {}

func (f *fakeUnschedulableCache) Record(job *api.JobInfo, rejections []unschedulable.Rejection) {
	f.recorded[job.UID] = rejections
}

func (f *fakeUnschedulableCache) CachedRejections(job *api.JobInfo) []unschedulable.Rejection {
	return f.cached[job.UID]
}

func (f *fakeUnschedulableCache) Forget(jobID api.JobID) {
	f.forgotten.Insert(jobID)
}

func TestApplyCachedSkips(t *testing.T) {
	tests := []struct {
		name       string
		minMembers int32
		tasks      int
		want       api.SkipDecision
	}{
		{
			name:       "skips rejected task when gang remains reachable",
			minMembers: 1,
			tasks:      2,
			want:       api.SkipDecision{Tasks: map[api.TaskID]struct{}{"task-0": {}}},
		},
		{
			name:       "skips allocation when gang becomes unreachable",
			minMembers: 2,
			tasks:      2,
			want:       api.SkipDecision{Allocate: true},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pending := api.TasksMap{}
			for i := range test.tasks {
				id := api.TaskID(fmt.Sprintf("task-%d", i))
				pending[id] = &api.TaskInfo{UID: id}
			}
			job := &api.JobInfo{
				UID:              "job",
				MinAvailable:     test.minMembers,
				TaskStatusIndex:  map[api.TaskStatus]api.TasksMap{api.Pending: pending},
				TaskMinAvailable: map[string]int32{},
				SubJobs:          map[api.SubJobID]*api.SubJobInfo{},
				MinSubJobs:       map[api.SubJobGID]int32{},
			}
			fakeCache := &fakeUnschedulableCache{
				cached: map[api.JobID][]unschedulable.Rejection{
					job.UID: {{Plugin: "plugin", Source: unschedulable.RejectionPredicate, Tasks: []api.TaskID{"task-0"}}},
				},
			}
			ssn := &Session{
				Jobs:                         map[api.JobID]*api.JobInfo{job.UID: job},
				unschedulableJobCache:        fakeCache,
				unschedulableJobCacheEnabled: true,
			}

			ssn.applyCachedSkips()

			assert.Equal(t, test.want, job.Skip)
		})
	}
}

func TestReconcileUnschedulableCache(t *testing.T) {
	tests := []struct {
		name      string
		prepare   func(*Session, *api.JobInfo)
		wantState string
	}{
		{
			name: "forgets ready Job",
			prepare: func(_ *Session, job *api.JobInfo) {
				job.MinAvailable = 1
				job.TaskStatusIndex[api.Running] = api.TasksMap{"task": {UID: "task"}}
			},
			wantState: "forgotten",
		},
		{
			name: "records fresh rejection for ready elastic Job",
			prepare: func(ssn *Session, job *api.JobInfo) {
				job.MinAvailable = 1
				job.TaskStatusIndex[api.Running] = api.TasksMap{"running": {UID: "running"}}
				ssn.AddRejection(job.UID, "plugin", unschedulable.RejectionPredicate, "extra")
			},
			wantState: "recorded",
		},
		{
			name: "forgets pipelined Job",
			prepare: func(_ *Session, job *api.JobInfo) {
				job.TaskStatusIndex[api.Pipelined] = api.TasksMap{"task": {UID: "task"}}
			},
			wantState: "forgotten",
		},
		{
			name: "records fresh rejection",
			prepare: func(ssn *Session, job *api.JobInfo) {
				ssn.AddRejection(job.UID, "plugin", unschedulable.RejectionPredicate, "task")
			},
			wantState: "recorded",
		},
		{
			name: "keeps record for skipped Job",
			prepare: func(_ *Session, job *api.JobInfo) {
				job.Skip.Enqueue = true
			},
			wantState: "unchanged",
		},
		{
			name:      "forgets stale record",
			prepare:   func(*Session, *api.JobInfo) {},
			wantState: "forgotten",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			job := api.NewJobInfo("job")
			job.MinAvailable = 1
			fakeCache := &fakeUnschedulableCache{
				recorded:  map[api.JobID][]unschedulable.Rejection{},
				forgotten: sets.New[api.JobID](),
			}
			ssn := &Session{
				Jobs:                         map[api.JobID]*api.JobInfo{job.UID: job},
				Queues:                       map[api.QueueID]*api.QueueInfo{},
				unschedulableJobCache:        fakeCache,
				unschedulableJobCacheEnabled: true,
			}
			test.prepare(ssn, job)

			ssn.reconcileUnschedulableCache()

			gotState := "unchanged"
			if fakeCache.forgotten.Has(job.UID) {
				gotState = "forgotten"
			} else if len(fakeCache.recorded[job.UID]) > 0 {
				gotState = "recorded"
			}
			if gotState != test.wantState {
				t.Fatalf("cache state = %q, want %q", gotState, test.wantState)
			}
		})
	}
}

func TestQueueScope(t *testing.T) {
	queue := func(name, parent string) *api.QueueInfo {
		return api.NewQueueInfo(&scheduling.Queue{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       scheduling.QueueSpec{Parent: parent},
		})
	}
	tests := []struct {
		name   string
		queues map[api.QueueID]*api.QueueInfo
		want   []api.QueueID
	}{
		{
			name:   "returns Job queue",
			queues: map[api.QueueID]*api.QueueInfo{"child": queue("child", "")},
			want:   []api.QueueID{"child"},
		},
		{
			name: "includes ancestor queues",
			queues: map[api.QueueID]*api.QueueInfo{
				"child":  queue("child", "parent"),
				"parent": queue("parent", "root"),
				"root":   queue("root", ""),
			},
			want: []api.QueueID{"child", "parent", "root"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ssn := &Session{Queues: test.queues}
			assert.Equal(t, test.want, ssn.queueScope("child"))
		})
	}
}

func TestHyperNodeGradientForJobFn_NilCallbackFailsClosed(t *testing.T) {
	enabled := true
	ssn := &Session{
		Tiers:                      []conf.Tier{{Plugins: []conf.PluginOption{{Name: "nil-gradient", EnabledHyperNodeGradient: &enabled}}}},
		hyperNodeGradientForJobFns: map[string]api.HyperNodeGradientForJobFn{},
	}
	ssn.AddHyperNodeGradientForJobFn("nil-gradient", func(*api.JobInfo, *api.HyperNodeInfo, api.SearchPurpose) api.HyperNodeGradientResult {
		return api.HyperNodeGradientResult{}
	})
	result, stats := ssn.HyperNodeGradientForJobFn(&api.JobInfo{}, &api.HyperNodeInfo{Name: "root"}, api.PurposeAllocate)
	assert.NotNil(t, result)
	assert.Empty(t, result)
	assert.NotNil(t, stats)
}

// TestPredicateForPreemptAction covers Session.PredicateForPreemptAction in its
// entirety against a realistic tier layout. The tier mirrors production: the
// predicate plugins register predicate fns (resourcefit, predicates), while a
// plugin like nodeorder registers none and is skipped. A node stays a preemption
// candidate unless some plugin reports an UnschedulableAndUnresolvable (or
// Error/Skip/Wait) failure; a resolvable Unschedulable failure must not stop the
// tier walk and mask a later unresolvable one.
func TestPredicateForPreemptAction(t *testing.T) {
	task := &api.TaskInfo{Name: "preemptor"}
	node := &api.NodeInfo{Name: "n1"}

	resolvable := func(*api.TaskInfo, *api.NodeInfo) error {
		return api.NewFitErrWithStatus(task, node,
			&api.Status{Code: api.Unschedulable, Reason: "insufficient resources"})
	}
	unresolvable := func(*api.TaskInfo, *api.NodeInfo) error {
		return api.NewFitErrWithStatus(task, node,
			&api.Status{Code: api.UnschedulableAndUnresolvable, Reason: "node taint is not tolerated"})
	}

	newSession := func(predicateFns map[string]api.PredicateFn) *Session {
		enabled := true
		ssn := &Session{
			Tiers: []conf.Tier{{Plugins: []conf.PluginOption{
				{Name: "resourcefit", EnabledPredicate: &enabled},
				{Name: "predicates", EnabledPredicate: &enabled},
				// Non-predicate plugins (nodeorder, proportion, ...) appear in a
				// real tier without a registered predicate fn and must be skipped.
				{Name: "nodeorder", EnabledPredicate: &enabled},
			}}},
			predicateFns: map[string]api.PredicateFn{},
		}
		for name, fn := range predicateFns {
			if fn != nil {
				ssn.AddPredicateFn(name, fn)
			}
		}
		return ssn
	}

	tests := []struct {
		name          string
		resourcefitFn api.PredicateFn
		predicatesFn  api.PredicateFn
		wantErr       bool
	}{
		{
			name:          "all plugins pass, node stays a candidate",
			resourcefitFn: nil,
			predicatesFn:  nil,
		},
		{
			name:          "only resolvable failures, node stays a candidate",
			resourcefitFn: resolvable,
		},
		{
			// The core fix: a later unresolvable failure must not be masked by an
			// earlier resolvable one.
			name:          "later unresolvable is not masked by an earlier resolvable failure",
			resourcefitFn: resolvable,
			predicatesFn:  unresolvable,
			wantErr:       true,
		},
		{
			name:          "unresolvable first excludes the node identically",
			resourcefitFn: unresolvable,
			wantErr:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ssn := newSession(map[string]api.PredicateFn{
				"resourcefit": tc.resourcefitFn,
				"predicates":  tc.predicatesFn,
			})

			err := ssn.PredicateForPreemptAction(task, node)
			if !tc.wantErr {
				assert.NoError(t, err, "node should stay a preemption candidate")
				return
			}
			fe, ok := err.(*api.FitError)
			if !assert.True(t, ok, "want FitError, got: %v", err) {
				return
			}
			assert.True(t, fe.Status.ContainsUnschedulableAndUnresolvable(),
				"an unresolvable failure must exclude the node from preemption candidates, got statuses: %v", fe.Status)
		})
	}
}

func TestHyperNodeGradientThreeStates(t *testing.T) {
	root := api.NewHyperNodeInfo(api.BuildHyperNode("root", 3, nil))
	rack := api.NewHyperNodeInfo(api.BuildHyperNode("rack", 2, nil))
	a := api.NewHyperNodeInfo(api.BuildHyperNode("a", 1, nil))
	b := api.NewHyperNodeInfo(api.BuildHyperNode("b", 1, nil))
	outside := api.NewHyperNodeInfo(api.BuildHyperNode("outside", 1, nil))
	root.Children = sets.New(rack.Name, outside.Name)
	rack.Children = sets.New(b.Name, a.Name)
	hyperNodes := api.HyperNodeInfoMap{root.Name: root, rack.Name: rack, a.Name: a, b.Name: b, outside.Name: outside}
	unconstrained := api.HyperNodeGradientResult{Unconstrained: true}
	onlyA := api.HyperNodeGradientResult{Gradients: [][]*api.HyperNodeInfo{{a}}}
	onlyB := api.HyperNodeGradientResult{Gradients: [][]*api.HyperNodeInfo{{b}}}
	both := api.HyperNodeGradientResult{Gradients: [][]*api.HyperNodeInfo{{b, a}}}
	tests := []struct {
		name     string
		results  []api.HyperNodeGradientResult
		disabled bool
		want     [][]*api.HyperNodeInfo
	}{
		{name: "no callbacks", want: [][]*api.HyperNodeInfo{{rack}}},
		{name: "disabled callback", results: []api.HyperNodeGradientResult{unconstrained}, disabled: true, want: [][]*api.HyperNodeInfo{{rack}}},
		{name: "one unconstrained", results: []api.HyperNodeGradientResult{unconstrained}, want: [][]*api.HyperNodeInfo{{a, b}, {rack}}},
		{name: "all unconstrained", results: []api.HyperNodeGradientResult{unconstrained, unconstrained}, want: [][]*api.HyperNodeInfo{{a, b}, {rack}}},
		{name: "unconstrained then candidates", results: []api.HyperNodeGradientResult{unconstrained, onlyA}, want: [][]*api.HyperNodeInfo{{a}}},
		{name: "candidates then unconstrained", results: []api.HyperNodeGradientResult{onlyB, unconstrained}, want: [][]*api.HyperNodeInfo{{b}}},
		{name: "overlapping candidates", results: []api.HyperNodeGradientResult{both, onlyA}, want: [][]*api.HyperNodeInfo{{a}}},
		{name: "disjoint candidates", results: []api.HyperNodeGradientResult{onlyA, onlyB}, want: [][]*api.HyperNodeInfo{}},
		{name: "zero result rejects", results: []api.HyperNodeGradientResult{{}, unconstrained}, want: [][]*api.HyperNodeInfo{}},
		{name: "explicit empty rejects", results: []api.HyperNodeGradientResult{unconstrained, {Gradients: [][]*api.HyperNodeInfo{}}}, want: [][]*api.HyperNodeInfo{}},
		{name: "rejection overrides candidates", results: []api.HyperNodeGradientResult{both, {}}, want: [][]*api.HyperNodeInfo{}},
		{name: "invalid unconstrained result rejects", results: []api.HyperNodeGradientResult{{Unconstrained: true, Gradients: both.Gradients}}, want: [][]*api.HyperNodeInfo{}},
	}
	for _, tc := range tests {
		for _, purpose := range []api.SearchPurpose{api.PurposeAllocate, api.PurposeEvict} {
			for _, subJobCallback := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/purpose=%d/subJob=%t", tc.name, purpose, subJobCallback), func(t *testing.T) {
					ssn := &Session{
						HyperNodes:                    hyperNodes,
						hyperNodeGradientForJobFns:    map[string]api.HyperNodeGradientForJobFn{},
						hyperNodeGradientForSubJobFns: map[string]api.HyperNodeGradientForSubJobFn{},
					}
					enabled := !tc.disabled
					options := []conf.PluginOption{{Name: "unregistered", EnabledHyperNodeGradient: &enabled}}
					calls := 0
					for i, result := range tc.results {
						name := fmt.Sprintf("p%d", i)
						options = append(options, conf.PluginOption{Name: name, EnabledHyperNodeGradient: &enabled})
						callback := func(input *api.HyperNodeInfo, gotPurpose api.SearchPurpose) api.HyperNodeGradientResult {
							calls++
							assert.Same(t, rack, input)
							assert.Equal(t, purpose, gotPurpose)
							return result
						}
						ssn.AddHyperNodeGradientForJobFn(name, func(_ *api.JobInfo, input *api.HyperNodeInfo, p api.SearchPurpose) api.HyperNodeGradientResult {
							return callback(input, p)
						})
						ssn.AddHyperNodeGradientForSubJobFn(name, func(_ *api.SubJobInfo, input *api.HyperNodeInfo, p api.SearchPurpose) api.HyperNodeGradientResult {
							return callback(input, p)
						})
					}
					ssn.Tiers = []conf.Tier{{Plugins: options}}
					var got [][]*api.HyperNodeInfo
					var stats *api.HyperNodeGradientStats
					if subJobCallback {
						got, stats = ssn.HyperNodeGradientForSubJobFn(&api.SubJobInfo{}, rack, purpose)
					} else {
						got, stats = ssn.HyperNodeGradientForJobFn(&api.JobInfo{}, rack, purpose)
					}
					want := append([][]*api.HyperNodeInfo{}, tc.want...)
					if purpose == api.PurposeEvict {
						for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
							want[i], want[j] = want[j], want[i]
						}
					}
					assert.Equal(t, want, got)
					if tc.disabled || len(tc.results) == 0 {
						assert.Zero(t, calls)
						assert.Nil(t, stats)
						return
					}
					assert.Equal(t, len(tc.results), calls)
					if !assert.NotNil(t, stats) {
						return
					}
					assert.Equal(t, hyperNodeCountByTier(got), stats.IntersectedByTier)
					for i, result := range tc.results {
						if result.Unconstrained && len(result.Gradients) == 0 {
							assert.NotContains(t, stats.PluginEligibleByTier, fmt.Sprintf("p%d", i), "unconstrained plugins must not report exclusions")
						} else {
							assert.Contains(t, stats.PluginEligibleByTier, fmt.Sprintf("p%d", i))
						}
					}
				})
			}
		}
	}
}

func TestQueueNodeFilterFn(t *testing.T) {
	nodes := []*api.NodeInfo{{Name: "n1"}, {Name: "n2"}, {Name: "n3"}}
	enabled, disabled := true, false
	ssn := &Session{
		queueNodeFilterFns: make(map[string]api.QueueNodeFilterFn),
		Tiers: []conf.Tier{{Plugins: []conf.PluginOption{
			{Name: "disabled", EnabledPredicate: &disabled},
			{Name: "first", EnabledPredicate: &enabled},
			{Name: "second", EnabledPredicate: &enabled},
		}}},
	}
	queue := &api.QueueInfo{}
	assert.Equal(t, nodes, ssn.QueueNodeFilterFn(queue, nodes), "unregistered filters must not change nodes")
	ssn.AddQueueNodeFilterFn("disabled", func(*api.QueueInfo, []*api.NodeInfo) []*api.NodeInfo {
		t.Fatal("disabled predicate must not filter candidates")
		return nil
	})
	ssn.AddQueueNodeFilterFn("first", func(_ *api.QueueInfo, input []*api.NodeInfo) []*api.NodeInfo {
		return input[1:]
	})
	ssn.AddQueueNodeFilterFn("second", func(_ *api.QueueInfo, input []*api.NodeInfo) []*api.NodeInfo {
		assert.Equal(t, nodes[1:], input)
		return input[:1]
	})
	assert.Equal(t, nodes[1:2], ssn.QueueNodeFilterFn(queue, nodes))
	assert.Len(t, nodes, 3)
}

func TestQueueNodeFilterEnablement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		predicate *bool
		filter    *bool
		wantCalls int
	}{
		{name: "unset flags"},
		{name: "inherits enabled predicate", predicate: ptr.To(true), wantCalls: 1},
		{name: "inherits disabled predicate", predicate: ptr.To(false)},
		{name: "explicitly disabled", predicate: ptr.To(true), filter: ptr.To(false)},
		{name: "explicitly enabled", predicate: ptr.To(false), filter: ptr.To(true), wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssn := &Session{
				queueNodeFilterFns: make(map[string]api.QueueNodeFilterFn),
				Tiers: []conf.Tier{{Plugins: []conf.PluginOption{{
					Name: "filter", EnabledPredicate: tc.predicate, EnabledQueueNodeFilter: tc.filter,
				}}}},
			}
			calls := 0
			ssn.AddQueueNodeFilterFn("filter", func(_ *api.QueueInfo, nodes []*api.NodeInfo) []*api.NodeInfo {
				calls++
				return nodes
			})
			ssn.QueueNodeFilterFn(&api.QueueInfo{}, []*api.NodeInfo{{Name: "n1"}})
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestBatchPredicate_ChainedTierWalk(t *testing.T) {
	nodeA := &api.NodeInfo{Name: "nodeA"}
	nodeB := &api.NodeInfo{Name: "nodeB"}
	nodeC := &api.NodeInfo{Name: "nodeC"}
	task := &api.TaskInfo{Namespace: "ns", Name: "task"}
	enabled := true

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "p0", EnabledBatchPredicate: &enabled},
					{Name: "p1", EnabledBatchPredicate: &enabled},
				},
			},
		},
		batchPredicateFns: map[string]api.BatchPredicateFn{},
	}

	ssn.AddBatchPredicateFn("p0", func(_ *api.TaskInfo, nodes []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		return []*api.NodeInfo{nodeA, nodeB}, map[string][]*api.Status{
			"nodeC": {{Code: api.Unschedulable, Reason: "p0 rejects", Plugin: "p0"}},
		}, nil
	})
	ssn.AddBatchPredicateFn("p1", func(_ *api.TaskInfo, nodes []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		for _, node := range nodes {
			if node.Name == "nodeC" {
				t.Fatal("p1 observed nodeC which p0 already rejected")
			}
		}
		return []*api.NodeInfo{nodeB}, map[string][]*api.Status{
			"nodeA": {{Code: api.Unschedulable, Reason: "p1 rejects", Plugin: "p1"}},
		}, nil
	})

	survivors, statusByNode, err := ssn.BatchPredicateFn(task, []*api.NodeInfo{nodeA, nodeB, nodeC})

	assert.NoError(t, err)
	assert.Equal(t, []*api.NodeInfo{nodeB}, survivors)
	if !assert.NotNil(t, statusByNode) {
		return
	}
	assert.Equal(t, "p1 rejects", statusByNode["nodeA"][0].Reason)
	assert.Equal(t, "p0 rejects", statusByNode["nodeC"][0].Reason)
	assert.NotContains(t, statusByNode, "nodeB")
}

func TestBatchPredicate_ShortCircuitsOnEmptySurvivors(t *testing.T) {
	task := &api.TaskInfo{Namespace: "ns", Name: "task"}
	nodeA := &api.NodeInfo{Name: "nodeA"}
	enabled := true
	p1Invoked := false

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "p0", EnabledBatchPredicate: &enabled},
					{Name: "p1", EnabledBatchPredicate: &enabled},
				},
			},
		},
		batchPredicateFns: map[string]api.BatchPredicateFn{},
	}

	ssn.AddBatchPredicateFn("p0", func(_ *api.TaskInfo, _ []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		return nil, map[string][]*api.Status{
			"nodeA": {{Code: api.Unschedulable, Reason: "no pooled node fits", Plugin: "p0"}},
		}, nil
	})
	ssn.AddBatchPredicateFn("p1", func(_ *api.TaskInfo, _ []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		p1Invoked = true
		return []*api.NodeInfo{nodeA}, nil, nil
	})

	survivors, statusByNode, err := ssn.BatchPredicateFn(task, []*api.NodeInfo{nodeA})

	assert.NoError(t, err)
	assert.Empty(t, survivors)
	assert.False(t, p1Invoked, "next plugins must not run once no candidate survives")
	assert.Equal(t, "no pooled node fits", statusByNode["nodeA"][0].Reason)
}

func TestBatchPredicate_ErrorStopsWalk(t *testing.T) {
	task := &api.TaskInfo{Namespace: "ns", Name: "task"}
	enabled := true
	p1Invoked := false

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "p0", EnabledBatchPredicate: &enabled},
					{Name: "p1", EnabledBatchPredicate: &enabled},
				},
			},
		},
		batchPredicateFns: map[string]api.BatchPredicateFn{},
	}

	ssn.AddBatchPredicateFn("p0", func(_ *api.TaskInfo, _ []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		return nil, nil, fmt.Errorf("extender unreachable")
	})
	ssn.AddBatchPredicateFn("p1", func(_ *api.TaskInfo, _ []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		p1Invoked = true
		return nil, nil, nil
	})

	survivors, _, err := ssn.BatchPredicateFn(task, []*api.NodeInfo{{Name: "nodeA"}})

	assert.ErrorContains(t, err, "extender unreachable")
	assert.Nil(t, survivors)
	assert.False(t, p1Invoked, "next plugins must not run after a whole-batch failure")
}

func TestBatchPredicate_DisabledAndUnregisteredPluginsSkipped(t *testing.T) {
	task := &api.TaskInfo{Namespace: "ns", Name: "task"}
	nodeA := &api.NodeInfo{Name: "nodeA"}
	nodeB := &api.NodeInfo{Name: "nodeB"}
	enabled := true
	disabled := false
	pDisabledInvoked := false

	ssn := &Session{
		Tiers: []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{Name: "pDisabled", EnabledBatchPredicate: &disabled},
					{Name: "pUnregistered", EnabledBatchPredicate: &enabled},
					{Name: "pEnabled", EnabledBatchPredicate: &enabled},
				},
			},
		},
		batchPredicateFns: map[string]api.BatchPredicateFn{},
	}

	ssn.AddBatchPredicateFn("pDisabled", func(_ *api.TaskInfo, _ []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		pDisabledInvoked = true
		return nil, nil, nil
	})
	ssn.AddBatchPredicateFn("pEnabled", func(_ *api.TaskInfo, nodes []*api.NodeInfo) ([]*api.NodeInfo, map[string][]*api.Status, error) {
		return nodes, nil, nil
	})

	survivors, statusByNode, err := ssn.BatchPredicateFn(task, []*api.NodeInfo{nodeA, nodeB})

	assert.NoError(t, err)
	assert.False(t, pDisabledInvoked, "disabled batch predicate plugins must be skipped")
	assert.Equal(t, []*api.NodeInfo{nodeA, nodeB}, survivors)
	assert.Empty(t, statusByNode)
}
