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

package utils

import (
	"cmp"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestCreateJobBundles_SafeAndWhole(t *testing.T) {
	job := &api.JobInfo{
		MinAvailable: 3,
		TaskMinAvailable: map[string]int32{
			"worker": 3,
		},
		TaskMinAvailableTotal: 3,
		TaskStatusIndex: map[api.TaskStatus]api.TasksMap{
			api.Running: {},
		},
		Tasks: map[api.TaskID]*api.TaskInfo{},
	}

	// ReadyTaskNum == 5 => surplus 2
	local := make([]*api.TaskInfo, 0, 5)
	for i := 0; i < 5; i++ {
		task := &api.TaskInfo{
			UID:      api.TaskID(string(rune('a' + i))),
			TaskRole: "worker",
			Resreq:   (&api.Resource{MilliCPU: 1000}).Clone(),
			Priority: int32(i),
		}
		job.TaskStatusIndex[api.Running][task.UID] = task
		job.Tasks[task.UID] = task
		local = append(local, task)
	}

	bundles := CreateJobBundles(job, local)
	assert.Len(t, bundles, 2)
	assert.Equal(t, BundleSafe, bundles[0].Type)
	assert.Equal(t, 2, len(bundles[0].Tasks))
	assert.Equal(t, BundleWhole, bundles[1].Type)
	assert.Equal(t, 3, len(bundles[1].Tasks))
}

func TestCreateJobBundlesPendingBestEffort(t *testing.T) {
	for _, tc := range []struct {
		name              string
		running, wantSafe int
	}{
		{"at minimum", 1, 0},
		{"one spare worker", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := api.NewJobInfo("ns/job")
			job.MinAvailable = 2
			job.AddTaskInfo(api.NewTaskInfo(util.BuildPod("ns", "pending", "", v1.PodPending, nil, "job", nil, nil)))
			var local []*api.TaskInfo
			for i := 0; i < tc.running; i++ {
				pod := util.BuildPod("ns", fmt.Sprintf("worker-%d", i), "node", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "job", nil, nil)
				task := api.NewTaskInfo(pod)
				job.AddTaskInfo(task)
				local = append(local, task)
			}
			require.True(t, job.IsReady())
			bundles := slices.Collect(FilterVictimBundles(CreateJobBundles(job, local), false, func(tasks []*api.TaskInfo) []*api.TaskInfo { return tasks }))
			victims := FlattenBundles(bundles)
			assert.Len(t, victims, tc.wantSafe)
			for _, task := range victims {
				job.UpdateTaskStatus(task, api.Releasing)
			}
			assert.True(t, job.IsReady())
		})
	}
}

func TestFilterVictimBundlesEmptyVoteRetriesFirstCandidate(t *testing.T) {
	ssn := &framework.Session{Tiers: []conf.Tier{{Plugins: []conf.PluginOption{{Name: "budget"}}}}}
	ssn.AddUnifiedEvictableFn("budget", func(_ *api.EvictionContext, tasks []*api.TaskInfo) ([]*api.TaskInfo, int) {
		if len(tasks) == 1 && tasks[0].UID == "allowed" {
			return tasks, 1
		}
		return nil, 1
	})
	allowed := testBundle(BundleSafe, nil, "allowed", 1000, 0)
	protected := testBundle(BundleSafe, nil, "protected", 1000, 0)
	for _, bundles := range [][]*Bundle{{allowed, protected}, {protected, allowed}} {
		t.Run(string(bundles[0].Tasks[0].UID)+" first", func(t *testing.T) {
			filter := ssn.VictimBundleFilter(&api.EvictionContext{Kind: api.EvictionKindGangReclaim})
			assert.Equal(t, []*Bundle{allowed}, slices.Collect(FilterVictimBundles(bundles, true, filter)))
		})
	}
}

func TestFilterVictimBundlesRejectedWholes(t *testing.T) {
	var bundles []*Bundle
	for i := 0; i < 100; i++ {
		bundles = append(bundles, &Bundle{Type: BundleWhole, Tasks: []*api.TaskInfo{{UID: api.TaskID(fmt.Sprint(i))}}})
	}
	safe := &api.TaskInfo{UID: "safe", Resreq: api.EmptyResource()}
	bundles = append(bundles, &Bundle{Type: BundleSafe, Tasks: []*api.TaskInfo{safe}})
	examined := 0
	filter := func(tasks []*api.TaskInfo) []*api.TaskInfo {
		examined += len(tasks)
		if tasks[len(tasks)-1] == safe {
			return []*api.TaskInfo{safe}
		}
		return nil
	}
	selected := slices.Collect(FilterVictimBundles(bundles, true, filter))
	assert.Equal(t, []*api.TaskInfo{safe}, FlattenBundles(selected))
	assert.LessOrEqual(t, examined, 2*len(bundles))
}

func TestFilterVictimBundlesReusesApprovedSuffix(t *testing.T) {
	var bundles []*Bundle
	for i := 0; i < 1000; i++ {
		bundles = append(bundles, &Bundle{Type: BundleSafe, Tasks: []*api.TaskInfo{{UID: api.TaskID(fmt.Sprint(i))}}})
	}
	calls, examined := 0, 0
	filter := func(tasks []*api.TaskInfo) []*api.TaskInfo {
		calls++
		examined += len(tasks)
		var allowed []*api.TaskInfo
		for _, task := range tasks {
			if task.UID != "0" && task.UID != "1" {
				allowed = append(allowed, task)
			}
		}
		return allowed
	}
	selected := slices.Collect(FilterVictimBundles(bundles, true, filter))
	assert.Equal(t, bundles[2:], selected)
	assert.Equal(t, 2, calls)
	assert.Equal(t, 1001, examined)
}

func TestFilterVictimBundlesRetryReplacesInitialVote(t *testing.T) {
	disabled := testBundle(BundleWhole, nil, "disabled", 1000, 1000)
	first := testBundle(BundleSafe, nil, "first", 1000, 0)
	second := testBundle(BundleSafe, nil, "second", 1000, 0)
	selected := slices.Collect(FilterVictimBundles([]*Bundle{disabled, first, second}, false, func(tasks []*api.TaskInfo) []*api.TaskInfo {
		if tasks[0].UID == "disabled" {
			return second.Tasks
		}
		// Once the first Safe can use the freed allowance, the second no longer fits.
		return first.Tasks
	}))
	assert.Equal(t, first.Tasks, FlattenBundles(selected))
}

func TestFilterVictimBundles_WholeAtomicAndSafeShrink(t *testing.T) {
	safe := testBundle(BundleSafe, nil, "s1", 1000, 0)
	whole := testBundle(BundleWhole, nil, "w1", 1000, 4000)
	for _, b := range []*Bundle{safe, whole} {
		b.Tasks = append(b.Tasks, &api.TaskInfo{UID: b.Tasks[0].UID + "-extra", Resreq: b.LocalRes.Clone()})
		b.LocalRes = SumResreq(b.Tasks)
	}
	valid := slices.Collect(FilterVictimBundles([]*Bundle{safe, whole}, true, func([]*api.TaskInfo) []*api.TaskInfo {
		return []*api.TaskInfo{safe.Tasks[0], whole.Tasks[0]}
	}))
	assert.Equal(t, safe.Tasks[:1], FlattenBundles(valid))
	if assert.Len(t, valid, 1) {
		assert.Equal(t, safe.Tasks[0].Resreq, valid[0].LocalRes)
	}
}

func TestFilterVictimBundles_RespectsAllowWhole(t *testing.T) {
	safe := testBundle(BundleSafe, nil, "s", 1000, 0)
	whole := testBundle(BundleWhole, nil, "w", 2000, 3000)
	approveAll := func(tasks []*api.TaskInfo) []*api.TaskInfo { return tasks }
	assert.Equal(t, []*Bundle{safe}, slices.Collect(FilterVictimBundles([]*Bundle{safe, whole}, false, approveAll)))
	assert.Equal(t, []*Bundle{safe, whole}, slices.Collect(FilterVictimBundles([]*Bundle{safe, whole}, true, approveAll)))
}

func TestSortBundlesForPreempt_TypePriorityAndROI(t *testing.T) {
	lowPriJob := &api.JobInfo{UID: "low", Priority: 1}
	highPriJob := &api.JobInfo{UID: "high", Priority: 10}
	safe := &Bundle{
		Type:     BundleSafe,
		Job:      highPriJob,
		Tasks:    []*api.TaskInfo{{UID: "s1", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
		LocalRes: (&api.Resource{MilliCPU: 1000}).Clone(),
	}
	wholeLowROI := &Bundle{
		Type:      BundleWhole,
		Job:       &api.JobInfo{UID: "other-low", Priority: 1},
		Tasks:     []*api.TaskInfo{{UID: "w1", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
		LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
		GlobalRes: (&api.Resource{MilliCPU: 4000}).Clone(),
	}
	wholeHighROI := &Bundle{
		Type:      BundleWhole,
		Job:       lowPriJob,
		Tasks:     []*api.TaskInfo{{UID: "w2", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
		LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
		GlobalRes: (&api.Resource{MilliCPU: 2000}).Clone(),
	}
	wholeLowestPriority := &Bundle{
		Type:      BundleWhole,
		Job:       &api.JobInfo{UID: "lowest", Priority: -1},
		Tasks:     []*api.TaskInfo{{UID: "w3", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
		LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
		GlobalRes: (&api.Resource{MilliCPU: 8000}).Clone(),
	}
	bundles := []*Bundle{wholeLowROI, safe, wholeHighROI, wholeLowestPriority}

	SortBundlesForPreempt(bundles, (&api.Resource{MilliCPU: 1000}).Clone(), VictimOrderSafeFirst, func(l, r any) int {
		return cmp.Compare(r.(*api.JobInfo).Priority, l.(*api.JobInfo).Priority)
	})

	assert.Equal(t, api.TaskID("s1"), bundles[0].Tasks[0].UID)
	assert.Equal(t, api.TaskID("w3"), bundles[1].Tasks[0].UID)
	assert.Equal(t, api.TaskID("w2"), bundles[2].Tasks[0].UID)
	assert.Equal(t, api.TaskID("w1"), bundles[3].Tasks[0].UID)
}

func TestSortBundlesForReclaim_UsesQueueOrderThenROI(t *testing.T) {
	queues := map[api.QueueID]*api.QueueInfo{
		"qa": {UID: "qa", Name: "qa"},
		"qb": {UID: "qb", Name: "qb"},
	}
	a := testBundle(BundleWhole, &api.JobInfo{UID: "a", Queue: "qa"}, "a", 1000, 4000)
	b := testBundle(BundleWhole, &api.JobInfo{UID: "b", Queue: "qb"}, "b", 1000, 2000)
	lessQueue := func(l, r *api.QueueInfo) bool { return l.Name < r.Name }
	need := &api.Resource{MilliCPU: 1000}
	bundles := []*Bundle{b, a}
	SortBundlesForReclaim(bundles, need, VictimOrderSafeFirst, lessQueue, queues, nil)
	assert.Equal(t, []*Bundle{a, b}, bundles)

	// Equal-priority jobs in the same queue use ROI before the stable UID.
	b.Job.Queue = a.Job.Queue
	SortBundlesForReclaim(bundles, need, VictimOrderSafeFirst, lessQueue, queues, nil)
	assert.Equal(t, []*Bundle{b, a}, bundles)
}

func TestSameTypeBundlesUseVictimJobOrder(t *testing.T) {
	low := testBundle(BundleSafe, &api.JobInfo{UID: "low", Priority: 1}, "low", 1000, 0)
	high := testBundle(BundleSafe, &api.JobInfo{UID: "high", Priority: 10}, "high", 1000, 0)
	// This plugin prefers to schedule the lower-priority job first.
	jobOrder := func(l, r any) int { return cmp.Compare(l.(*api.JobInfo).Priority, r.(*api.JobInfo).Priority) }
	need := &api.Resource{MilliCPU: 1000}
	for _, tc := range []struct {
		policy VictimOrderPolicy
		want   *Bundle
	}{
		{VictimOrderSafeFirst, high},
		{VictimOrderPriorityFirst, low},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			bundles := []*Bundle{low, high}
			SortBundlesForPreempt(bundles, need, tc.policy, jobOrder)
			assert.Same(t, tc.want, bundles[0])

			bundles = []*Bundle{low, high}
			SortBundlesForReclaim(bundles, need, tc.policy, nil, nil, jobOrder)
			assert.Same(t, tc.want, bundles[0])
		})
	}
}

func TestSortBundlesForPreempt_DeterministicTieBreaker(t *testing.T) {
	tests := []struct {
		name     string
		jobA     api.JobID
		jobB     api.JobID
		createdA int64
		createdB int64
		want     []api.TaskID
	}{
		{name: "newer job first", jobA: "ja", jobB: "jb", createdA: 2, createdB: 1, want: []api.TaskID{"a", "b"}},
		{name: "older job last", jobA: "ja", jobB: "jb", createdA: 1, createdB: 2, want: []api.TaskID{"b", "a"}},
		{name: "equal timestamps use job UID", jobA: "ja", jobB: "jb", createdA: 1, createdB: 1, want: []api.TaskID{"a", "b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &Bundle{
				Type: BundleWhole,
				Job: &api.JobInfo{UID: tc.jobA, Priority: 10,
					CreationTimestamp: metav1.NewTime(time.Unix(tc.createdA, 0))},
				Tasks:     []*api.TaskInfo{{UID: "a", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
				LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
				GlobalRes: (&api.Resource{MilliCPU: 2000}).Clone(),
			}
			b := &Bundle{
				Type: BundleWhole,
				Job: &api.JobInfo{UID: tc.jobB, Priority: 10,
					CreationTimestamp: metav1.NewTime(time.Unix(tc.createdB, 0))},
				Tasks:     []*api.TaskInfo{{UID: "b", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
				LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
				GlobalRes: (&api.Resource{MilliCPU: 2000}).Clone(),
			}
			bundles := []*Bundle{b, a}
			SortBundlesForPreempt(bundles, (&api.Resource{MilliCPU: 1000}).Clone(), VictimOrderSafeFirst, nil)
			assert.Equal(t, tc.want, []api.TaskID{bundles[0].Tasks[0].UID, bundles[1].Tasks[0].UID})
		})
	}
}

func TestSortBundlesForPreempt_PluginOrderBeforeROI(t *testing.T) {
	tests := []struct {
		name         string
		pluginOrders bool
		want         []api.JobID
	}{
		{name: "plugin decision precedes ROI", pluginOrders: true, want: []api.JobID{"a", "z"}},
		{name: "plugin tie uses ROI before creation time and UID", want: []api.JobID{"z", "a"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			highROI := &Bundle{
				Type:      BundleWhole,
				Job:       &api.JobInfo{UID: "z", Priority: 10, CreationTimestamp: metav1.NewTime(time.Unix(1, 0))},
				LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
				GlobalRes: (&api.Resource{MilliCPU: 2000}).Clone(),
			}
			lowROI := &Bundle{
				Type:      BundleWhole,
				Job:       &api.JobInfo{UID: "a", Priority: 10, CreationTimestamp: metav1.NewTime(time.Unix(2, 0))},
				LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
				GlobalRes: (&api.Resource{MilliCPU: 4000}).Clone(),
			}
			bundles := []*Bundle{lowROI, highROI}
			SortBundlesForPreempt(bundles, &api.Resource{MilliCPU: 1000}, VictimOrderSafeFirst, func(l, r any) int {
				if !tc.pluginOrders {
					return 0
				}
				return cmp.Compare(r.(*api.JobInfo).UID, l.(*api.JobInfo).UID)
			})
			assert.Equal(t, tc.want, []api.JobID{bundles[0].Job.UID, bundles[1].Job.UID})
		})
	}
}

func TestSortBundlesForReclaim_DeterministicTieBreaker(t *testing.T) {
	jobA := &api.JobInfo{UID: "ja", Queue: "q"}
	jobB := &api.JobInfo{UID: "jb", Queue: "q"}
	queues := map[api.QueueID]*api.QueueInfo{
		"q": {UID: "q", Name: "q"},
	}
	a := &Bundle{
		Type:      BundleWhole,
		Job:       jobA,
		Tasks:     []*api.TaskInfo{{UID: "a", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
		LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
		GlobalRes: (&api.Resource{MilliCPU: 2000}).Clone(),
	}
	b := &Bundle{
		Type:      BundleWhole,
		Job:       jobB,
		Tasks:     []*api.TaskInfo{{UID: "b", Resreq: (&api.Resource{MilliCPU: 1000}).Clone()}},
		LocalRes:  (&api.Resource{MilliCPU: 1000}).Clone(),
		GlobalRes: (&api.Resource{MilliCPU: 2000}).Clone(),
	}
	bundles := []*Bundle{b, a}

	SortBundlesForReclaim(bundles, (&api.Resource{MilliCPU: 1000}).Clone(), VictimOrderSafeFirst, nil, queues, nil)
	assert.Equal(t, api.TaskID("a"), bundles[0].Tasks[0].UID)
	assert.Equal(t, api.TaskID("b"), bundles[1].Tasks[0].UID)
}

func TestSortBundlesForPreempt_VictimOrderPolicy(t *testing.T) {
	lowPriorityJob := &api.JobInfo{UID: "low", Priority: 10}
	highPriorityJob := &api.JobInfo{UID: "high", Priority: 50}
	lowWhole := testBundle(BundleWhole, lowPriorityJob, "low-whole", 1000, 2000)
	highSafe := testBundle(BundleSafe, highPriorityJob, "high-safe", 1000, 0)
	need := (&api.Resource{MilliCPU: 1000}).Clone()

	safeFirst := []*Bundle{lowWhole, highSafe}
	SortBundlesForPreempt(safeFirst, need, VictimOrderSafeFirst, nil)
	assert.Equal(t, api.TaskID("high-safe"), safeFirst[0].Tasks[0].UID)

	priorityFirst := []*Bundle{highSafe, lowWhole}
	SortBundlesForPreempt(priorityFirst, need, VictimOrderPriorityFirst, nil)
	assert.Equal(t, api.TaskID("low-whole"), priorityFirst[0].Tasks[0].UID)
}

func TestSortBundlesForReclaim_VictimOrderPolicy(t *testing.T) {
	lowPriorityJob := &api.JobInfo{UID: "low", Queue: "q", Priority: 10}
	highPriorityJob := &api.JobInfo{UID: "high", Queue: "q", Priority: 50}
	queues := map[api.QueueID]*api.QueueInfo{
		"q": {UID: "q", Name: "q"},
	}
	lowWhole := testBundle(BundleWhole, lowPriorityJob, "low-whole", 1000, 2000)
	highSafe := testBundle(BundleSafe, highPriorityJob, "high-safe", 1000, 0)
	need := (&api.Resource{MilliCPU: 1000}).Clone()

	safeFirst := []*Bundle{lowWhole, highSafe}
	SortBundlesForReclaim(safeFirst, need, VictimOrderSafeFirst, nil, queues, nil)
	assert.Equal(t, api.TaskID("high-safe"), safeFirst[0].Tasks[0].UID)

	priorityFirst := []*Bundle{highSafe, lowWhole}
	SortBundlesForReclaim(priorityFirst, need, VictimOrderPriorityFirst, nil, queues, nil)
	assert.Equal(t, api.TaskID("low-whole"), priorityFirst[0].Tasks[0].UID)
}

func TestSortBundlesForPreempt_PriorityFirstUsesSafeFirstForEqualPriority(t *testing.T) {
	jobA := &api.JobInfo{UID: "a", Priority: 10}
	jobB := &api.JobInfo{UID: "b", Priority: 10}
	bundles := []*Bundle{
		testBundle(BundleSafe, jobA, "a-safe", 1000, 0),
		testBundle(BundleWhole, jobB, "b-whole", 1000, 2000),
		testBundle(BundleWhole, jobA, "a-whole", 1000, 2000),
		testBundle(BundleSafe, jobB, "b-safe", 1000, 0),
	}
	jobOrder := func(l, r any) int { return cmp.Compare(l.(*api.JobInfo).UID, r.(*api.JobInfo).UID) }

	SortBundlesForPreempt(bundles, (&api.Resource{MilliCPU: 1000}).Clone(), VictimOrderPriorityFirst, jobOrder)

	assert.Equal(t, []api.TaskID{"b-safe", "a-safe", "b-whole", "a-whole"}, bundleTaskIDs(bundles))
}

func TestSortBundlesForReclaim_PriorityFirstUsesSafeFirstForEqualPriority(t *testing.T) {
	jobA := &api.JobInfo{UID: "a", Queue: "q", Priority: 10}
	jobB := &api.JobInfo{UID: "b", Queue: "q", Priority: 10}
	bundles := []*Bundle{
		testBundle(BundleSafe, jobB, "b-safe", 1000, 0),
		testBundle(BundleWhole, jobA, "a-whole", 1000, 2000),
		testBundle(BundleWhole, jobB, "b-whole", 1000, 2000),
		testBundle(BundleSafe, jobA, "a-safe", 1000, 0),
	}
	queues := map[api.QueueID]*api.QueueInfo{"q": {UID: "q", Name: "q"}}

	SortBundlesForReclaim(bundles, (&api.Resource{MilliCPU: 1000}).Clone(), VictimOrderPriorityFirst, nil, queues, nil)

	assert.Equal(t, []api.TaskID{"a-safe", "b-safe", "a-whole", "b-whole"}, bundleTaskIDs(bundles))
}

func testBundle(bundleType BundleType, job *api.JobInfo, taskID api.TaskID, localCPU, globalCPU float64) *Bundle {
	return &Bundle{
		Type:      bundleType,
		Job:       job,
		Tasks:     []*api.TaskInfo{{UID: taskID, Resreq: (&api.Resource{MilliCPU: localCPU}).Clone()}},
		LocalRes:  (&api.Resource{MilliCPU: localCPU}).Clone(),
		GlobalRes: (&api.Resource{MilliCPU: globalCPU}).Clone(),
	}
}

func bundleTaskIDs(bundles []*Bundle) []api.TaskID {
	ids := make([]api.TaskID, 0, len(bundles))
	for _, bundle := range bundles {
		ids = append(ids, bundle.Tasks[0].UID)
	}
	return ids
}

// addRunningTaskToSubJob wires a Running task into both the job-level indexes
// and the named sub-job. It also records the task -> sub-job mapping so the
// CreateJobBundles sub-job gate can resolve the task's sub-job.
func addRunningTaskToSubJob(job *api.JobInfo, sj *api.SubJobInfo, uid api.TaskID, role string, priority int32) *api.TaskInfo {
	task := &api.TaskInfo{
		UID:      uid,
		TaskRole: role,
		Resreq:   (&api.Resource{MilliCPU: 1000}).Clone(),
		Priority: priority,
	}
	if job.TaskStatusIndex[api.Running] == nil {
		job.TaskStatusIndex[api.Running] = api.TasksMap{}
	}
	job.TaskStatusIndex[api.Running][task.UID] = task
	job.Tasks[task.UID] = task
	job.TaskToSubJob[task.UID] = sj.UID
	if sj.TaskStatusIndex[api.Running] == nil {
		sj.TaskStatusIndex[api.Running] = api.TasksMap{}
	}
	sj.TaskStatusIndex[api.Running][task.UID] = task
	sj.Tasks[task.UID] = task
	return task
}

func newSubJob(gid api.SubJobGID, uid api.SubJobID, minAvailable int32) *api.SubJobInfo {
	return &api.SubJobInfo{
		GID:             gid,
		UID:             uid,
		MinAvailable:    minAvailable,
		Tasks:           map[api.TaskID]*api.TaskInfo{},
		TaskStatusIndex: map[api.TaskStatus]api.TasksMap{},
	}
}

func newJobForSubJobBundling(jobMinAvailable int32, minSubJobs map[api.SubJobGID]int32) *api.JobInfo {
	return &api.JobInfo{
		MinAvailable:    jobMinAvailable,
		MinSubJobs:      minSubJobs,
		TaskStatusIndex: map[api.TaskStatus]api.TasksMap{},
		Tasks:           map[api.TaskID]*api.TaskInfo{},
		SubJobs:         map[api.SubJobID]*api.SubJobInfo{},
		TaskToSubJob:    map[api.TaskID]api.SubJobID{},
	}
}

// Group slack (1) caps safe evictions even when jobSurplus (2) would allow more.
func TestCreateJobBundles_SubJobGroupSlackCapsSafe(t *testing.T) {
	const gid = api.SubJobGID("g")
	job := newJobForSubJobBundling(4, map[api.SubJobGID]int32{gid: 2})

	sj1 := newSubJob(gid, "sj1", 2)
	sj2 := newSubJob(gid, "sj2", 2)
	sj3 := newSubJob(gid, "sj3", 2)
	job.SubJobs["sj1"] = sj1
	job.SubJobs["sj2"] = sj2
	job.SubJobs["sj3"] = sj3

	addRunningTaskToSubJob(job, sj1, "t1a", "worker", 100)
	addRunningTaskToSubJob(job, sj1, "t1b", "worker", 101)
	addRunningTaskToSubJob(job, sj2, "t2a", "worker", 102)
	addRunningTaskToSubJob(job, sj2, "t2b", "worker", 103)
	addRunningTaskToSubJob(job, sj3, "t3a", "worker", 104)
	addRunningTaskToSubJob(job, sj3, "t3b", "worker", 105)

	local := []*api.TaskInfo{
		job.Tasks["t1a"], job.Tasks["t2a"], job.Tasks["t3a"],
	}

	bundles := CreateJobBundles(job, local)
	assert.Len(t, bundles, 2)
	assert.Equal(t, BundleSafe, bundles[0].Type)
	assert.Len(t, bundles[0].Tasks, 1)
	assert.Equal(t, api.TaskID("t1a"), bundles[0].Tasks[0].UID, "lowest-priority task should be the single safe eviction")
	assert.Equal(t, BundleWhole, bundles[1].Type)
	assert.Len(t, bundles[1].Tasks, 2)
}

// Role gate and sub-job gate compose: master (no role min) goes safe on m-g
// slack; worker (role-tight, sj_w1 broken) is rejected by role gate alone.
func TestCreateJobBundles_MixedLegacyAndSubJobBothEnforced(t *testing.T) {
	const mg = api.SubJobGID("m-g")
	const wg = api.SubJobGID("w-g")
	job := newJobForSubJobBundling(5, map[api.SubJobGID]int32{mg: 1, wg: 2})
	job.TaskMinAvailable = map[string]int32{"worker": 5}
	job.TaskMinAvailableTotal = 5

	sjM1 := newSubJob(mg, "sj_m1", 1)
	sjM2 := newSubJob(mg, "sj_m2", 1)
	sjW1 := newSubJob(wg, "sj_w1", 2)
	sjW2 := newSubJob(wg, "sj_w2", 2)
	sjW3 := newSubJob(wg, "sj_w3", 2)
	job.SubJobs["sj_m1"] = sjM1
	job.SubJobs["sj_m2"] = sjM2
	job.SubJobs["sj_w1"] = sjW1
	job.SubJobs["sj_w2"] = sjW2
	job.SubJobs["sj_w3"] = sjW3

	addRunningTaskToSubJob(job, sjM1, "m1", "master", 0)
	addRunningTaskToSubJob(job, sjM2, "m2", "master", 10)
	addRunningTaskToSubJob(job, sjW1, "w1a", "worker", 1)
	addRunningTaskToSubJob(job, sjW2, "w2a", "worker", 11)
	addRunningTaskToSubJob(job, sjW2, "w2b", "worker", 12)
	addRunningTaskToSubJob(job, sjW3, "w3a", "worker", 13)
	addRunningTaskToSubJob(job, sjW3, "w3b", "worker", 14)

	local := []*api.TaskInfo{job.Tasks["m1"], job.Tasks["w1a"]}

	bundles := CreateJobBundles(job, local)
	assert.Len(t, bundles, 2)
	assert.Equal(t, BundleSafe, bundles[0].Type)
	assert.Len(t, bundles[0].Tasks, 1)
	assert.Equal(t, api.TaskID("m1"), bundles[0].Tasks[0].UID)
	assert.Equal(t, BundleWhole, bundles[1].Type)
	assert.Len(t, bundles[1].Tasks, 1)
	assert.Equal(t, api.TaskID("w1a"), bundles[1].Tasks[0].UID)
}

// Already-broken sub-job stays evictable even when group slack is 0; ready
// sub-jobs in the same group are not.
func TestCreateJobBundles_AlreadyBrokenSubJobIsSubjectToFurtherEviction(t *testing.T) {
	const gid = api.SubJobGID("g")
	job := newJobForSubJobBundling(3, map[api.SubJobGID]int32{gid: 2})

	sj1 := newSubJob(gid, "sj1", 2)
	sj2 := newSubJob(gid, "sj2", 2)
	sj3 := newSubJob(gid, "sj3", 2)
	job.SubJobs["sj1"] = sj1
	job.SubJobs["sj2"] = sj2
	job.SubJobs["sj3"] = sj3

	addRunningTaskToSubJob(job, sj1, "sj1a", "worker", 1)
	addRunningTaskToSubJob(job, sj2, "sj2a", "worker", 2)
	addRunningTaskToSubJob(job, sj2, "sj2b", "worker", 3)
	addRunningTaskToSubJob(job, sj3, "sj3a", "worker", 4)
	addRunningTaskToSubJob(job, sj3, "sj3b", "worker", 5)

	local := []*api.TaskInfo{job.Tasks["sj1a"], job.Tasks["sj2a"], job.Tasks["sj3a"]}

	bundles := CreateJobBundles(job, local)
	assert.Len(t, bundles, 2)
	assert.Equal(t, BundleSafe, bundles[0].Type)
	assert.Len(t, bundles[0].Tasks, 1)
	assert.Equal(t, api.TaskID("sj1a"), bundles[0].Tasks[0].UID)
	assert.Equal(t, BundleWhole, bundles[1].Type)
	assert.Len(t, bundles[1].Tasks, 2)
	wholeUIDs := []api.TaskID{bundles[1].Tasks[0].UID, bundles[1].Tasks[1].UID}
	assert.Contains(t, wholeUIDs, api.TaskID("sj2a"))
	assert.Contains(t, wholeUIDs, api.TaskID("sj3a"))
}

// Job already not gang-ready (jobSurplus < 0): every local task goes safe
// regardless of role / sub-job state.
func TestCreateJobBundles_JobNotReadyShortCircuitsAllSafe(t *testing.T) {
	const gid = api.SubJobGID("g")
	job := newJobForSubJobBundling(10, map[api.SubJobGID]int32{gid: 2})

	sj1 := newSubJob(gid, "sj1", 3)
	job.SubJobs["sj1"] = sj1
	addRunningTaskToSubJob(job, sj1, "a", "worker", 0)
	addRunningTaskToSubJob(job, sj1, "b", "worker", 1)

	local := []*api.TaskInfo{job.Tasks["a"], job.Tasks["b"]}
	bundles := CreateJobBundles(job, local)
	assert.Len(t, bundles, 1)
	assert.Equal(t, BundleSafe, bundles[0].Type)
	assert.Len(t, bundles[0].Tasks, 2)
}

// No TaskMinAvailable entries: role gate is vacuously true, tasks are not
// misrejected on a zero-valued lookup for an unmapped role key.
func TestCreateJobBundles_NoTaskMinAvailableTreatsAllRolesAsUnconstrained(t *testing.T) {
	job := &api.JobInfo{
		MinAvailable: 2,
		TaskStatusIndex: map[api.TaskStatus]api.TasksMap{
			api.Running: {},
		},
		Tasks: map[api.TaskID]*api.TaskInfo{},
	}

	local := make([]*api.TaskInfo, 0, 4)
	for i := 0; i < 4; i++ {
		task := &api.TaskInfo{
			UID:      api.TaskID(string(rune('a' + i))),
			TaskRole: "worker",
			Resreq:   (&api.Resource{MilliCPU: 1000}).Clone(),
			Priority: int32(i),
		}
		job.TaskStatusIndex[api.Running][task.UID] = task
		job.Tasks[task.UID] = task
		local = append(local, task)
	}

	// ReadyTaskNum=4, MinAvailable=2 -> jobSurplus=2. No role mins, no sub-jobs:
	// 2 lowest-priority tasks go safe, remaining 2 go whole.
	bundles := CreateJobBundles(job, local)
	assert.Len(t, bundles, 2)
	assert.Equal(t, BundleSafe, bundles[0].Type)
	assert.Len(t, bundles[0].Tasks, 2)
	assert.Equal(t, BundleWhole, bundles[1].Type)
	assert.Len(t, bundles[1].Tasks, 2)
}
