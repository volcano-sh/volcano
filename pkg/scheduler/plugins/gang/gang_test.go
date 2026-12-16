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

package gang

import (
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestShouldSkipUnschedulableForReleasing(t *testing.T) {
	newTask := func(uid string, status api.TaskStatus, nodeName string) *api.TaskInfo {
		return &api.TaskInfo{
			UID: api.TaskID(uid),
			TransactionContext: api.TransactionContext{
				Status:   status,
				NodeName: nodeName,
			},
			Resreq: api.EmptyResource(),
		}
	}

	tests := []struct {
		name     string
		min      int32
		tasks    []*api.TaskInfo
		expected bool
	}{
		{
			name: "partial termination",
			min:  2,
			tasks: []*api.TaskInfo{
				newTask("running", api.Running, "node-1"),
				newTask("releasing", api.Releasing, "node-2"),
			},
			expected: true,
		},
		{
			name: "pending replacement still needs condition",
			min:  2,
			tasks: []*api.TaskInfo{
				newTask("running", api.Running, "node-1"),
				newTask("releasing", api.Releasing, "node-2"),
				newTask("replacement", api.Pending, ""),
			},
		},
		{
			name: "pipelined replacement still needs condition",
			min:  2,
			tasks: []*api.TaskInfo{
				newTask("running", api.Running, "node-1"),
				newTask("releasing", api.Releasing, "node-2"),
				newTask("replacement", api.Pipelined, "node-3"),
			},
		},
		{
			name: "never scheduled releasing task is not counted",
			min:  1,
			tasks: []*api.TaskInfo{
				newTask("releasing", api.Releasing, ""),
			},
		},
		{
			name: "scheduled tasks below minAvailable",
			min:  3,
			tasks: []*api.TaskInfo{
				newTask("running", api.Running, "node-1"),
				newTask("releasing", api.Releasing, "node-2"),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := api.NewJobInfo("job-1", tc.tasks...)
			job.MinAvailable = tc.min
			if got := shouldSkipUnschedulableForReleasing(job); got != tc.expected {
				t.Fatalf("shouldSkipUnschedulableForReleasing() = %v, want %v", got, tc.expected)
			}
		})
	}
}

// openGangSession opens a session whose only plugin is gang, with every
// gang extension point enabled, over the given pod groups and pods.
func openGangSession(t *testing.T, pgs []*schedulingv1.PodGroup, pods []*v1.Pod) *framework.Session {
	t.Helper()

	test := uthelper.TestCommonStruct{
		Plugins:   map[string]framework.PluginBuilder{PluginName: New},
		PodGroups: pgs,
		Pods:      pods,
		Queues:    []*schedulingv1.Queue{util.BuildQueue("q1", 1, nil)},
		Nodes:     []*v1.Node{util.BuildNode("n1", api.BuildResourceList("16", "32Gi", []api.ScalarResource{{Name: "pods", Value: "110"}}...), nil)},
	}

	enabled := true
	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{{
			Name:                PluginName,
			EnabledPreemptable:  &enabled,
			EnabledReclaimable:  &enabled,
			EnabledJobOrder:     &enabled,
			EnabledJobReady:     &enabled,
			EnabledJobPipelined: &enabled,
			EnabledJobStarving:  &enabled,
		}},
	}}

	ssn := test.RegisterSession(tiers, nil)
	t.Cleanup(test.Close)
	return ssn
}

func runningPod(name, pg string) *v1.Pod {
	return util.BuildPod("ns1", name, "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), pg, nil, nil)
}

func pendingPod(name, pg string) *v1.Pod {
	return util.BuildPod("ns1", name, "", v1.PodPending, api.BuildResourceList("1", "1Gi"), pg, nil, nil)
}

func withTaskRole(pod *v1.Pod, role string) *v1.Pod {
	pod.Labels = map[string]string{batch.TaskSpecKey: role}
	return pod
}

func podGroup(name string, minMember int32, taskMinMember map[string]int32) *schedulingv1.PodGroup {
	return util.BuildPodGroup(name, "ns1", "q1", minMember, taskMinMember, schedulingv1.PodGroupRunning)
}

func jobID(pg string) api.JobID {
	return api.JobID("ns1/" + pg)
}

// tasksOf returns the job's tasks sorted by name so victim order is deterministic.
func tasksOf(t *testing.T, ssn *framework.Session, pg string) []*api.TaskInfo {
	t.Helper()
	job, found := ssn.Jobs[jobID(pg)]
	require.True(t, found, "job %s not in session", pg)

	tasks := make([]*api.TaskInfo, 0, len(job.Tasks))
	for _, task := range job.Tasks {
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })
	return tasks
}

func taskNames(tasks []*api.TaskInfo) []string {
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		names = append(names, task.Name)
	}
	return names
}

func TestGangPreemptableAndReclaimable(t *testing.T) {
	tests := []struct {
		name        string
		pgs         []*schedulingv1.PodGroup
		pods        []*v1.Pod
		preemptees  []string // pod group names, in order; each entry takes that group's next task
		orphan      bool     // append a preemptee whose job is not in the session
		wantVictims []string
	}{
		{
			name:        "running tasks above minAvailable can be evicted down to minAvailable",
			pgs:         []*schedulingv1.PodGroup{podGroup("pg1", 1, nil)},
			pods:        []*v1.Pod{runningPod("p1", "pg1"), runningPod("p2", "pg1"), runningPod("p3", "pg1")},
			preemptees:  []string{"pg1", "pg1", "pg1"},
			wantVictims: []string{"p1", "p2"},
		},
		{
			name:        "job exactly at minAvailable gives no victims",
			pgs:         []*schedulingv1.PodGroup{podGroup("pg1", 2, nil)},
			pods:        []*v1.Pod{runningPod("p1", "pg1"), runningPod("p2", "pg1")},
			preemptees:  []string{"pg1", "pg1"},
			wantVictims: nil,
		},
		{
			name: "each job keeps its own minAvailable budget",
			pgs:  []*schedulingv1.PodGroup{podGroup("pg1", 1, nil), podGroup("pg2", 2, nil)},
			pods: []*v1.Pod{
				runningPod("a1", "pg1"), runningPod("a2", "pg1"),
				runningPod("b1", "pg2"), runningPod("b2", "pg2"),
			},
			preemptees:  []string{"pg1", "pg2", "pg1", "pg2"},
			wantVictims: []string{"a1"},
		},
		{
			name:        "preemptee whose job is not in the session is skipped",
			pgs:         []*schedulingv1.PodGroup{podGroup("pg1", 1, nil)},
			pods:        []*v1.Pod{runningPod("p1", "pg1"), runningPod("p2", "pg1")},
			preemptees:  []string{"pg1", "pg1"},
			orphan:      true,
			wantVictims: []string{"p1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ssn := openGangSession(t, tc.pgs, tc.pods)

			next := map[string]int{}
			var preemptees []*api.TaskInfo
			for _, pg := range tc.preemptees {
				tasks := tasksOf(t, ssn, pg)
				require.Less(t, next[pg], len(tasks), "not enough tasks in %s", pg)
				preemptees = append(preemptees, tasks[next[pg]])
				next[pg]++
			}
			if tc.orphan {
				preemptees = append(preemptees, &api.TaskInfo{
					UID: "orphan", Name: "orphan", Namespace: "ns1", Job: jobID("deleted-pg"),
				})
			}

			preemptor := &api.TaskInfo{Name: "preemptor", Namespace: "ns1"}
			assert.ElementsMatch(t, tc.wantVictims, taskNames(ssn.Preemptable(preemptor, preemptees)), "Preemptable")
			assert.ElementsMatch(t, tc.wantVictims, taskNames(ssn.Reclaimable(preemptor, preemptees)), "Reclaimable")
		})
	}
}

func TestGangJobValid(t *testing.T) {
	tests := []struct {
		name        string
		pg          *schedulingv1.PodGroup
		pods        []*v1.Pod
		wantPass    bool
		wantReason  string
		wantMessage string
	}{
		{
			name:     "enough pending tasks for minAvailable",
			pg:       podGroup("pg1", 2, nil),
			pods:     []*v1.Pod{pendingPod("p1", "pg1"), pendingPod("p2", "pg1")},
			wantPass: true,
		},
		{
			name:        "fewer valid tasks than minAvailable",
			pg:          podGroup("pg1", 3, nil),
			pods:        []*v1.Pod{pendingPod("p1", "pg1"), pendingPod("p2", "pg1")},
			wantReason:  schedulingv1.NotEnoughPodsReason,
			wantMessage: "valid: 2, min: 3",
		},
		{
			name: "a task role below its own minAvailable",
			pg:   podGroup("pg1", 3, map[string]int32{"ps": 1, "worker": 2}),
			pods: []*v1.Pod{
				withTaskRole(pendingPod("ps-0", "pg1"), "ps"),
				withTaskRole(pendingPod("ps-1", "pg1"), "ps"),
				withTaskRole(pendingPod("worker-0", "pg1"), "worker"),
			},
			wantReason:  schedulingv1.NotEnoughPodsOfTaskReason,
			wantMessage: "Not enough valid pods of each task",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ssn := openGangSession(t, []*schedulingv1.PodGroup{tc.pg}, tc.pods)
			job, found := ssn.Jobs[jobID(tc.pg.Name)]
			require.True(t, found)

			result := ssn.JobValid(job)
			if tc.wantPass {
				assert.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			assert.False(t, result.Pass)
			assert.Equal(t, tc.wantReason, result.Reason)
			assert.Contains(t, result.Message, tc.wantMessage)
		})
	}

	t.Run("object that is not a JobInfo", func(t *testing.T) {
		ssn := openGangSession(t, nil, nil)
		result := ssn.JobValid("not-a-job")
		require.NotNil(t, result)
		assert.False(t, result.Pass)
	})
}

func TestGangJobOrder(t *testing.T) {
	ssn := openGangSession(t,
		[]*schedulingv1.PodGroup{
			podGroup("ready-a", 1, nil), podGroup("ready-b", 1, nil),
			podGroup("unready-a", 1, nil), podGroup("unready-b", 1, nil),
		},
		[]*v1.Pod{
			runningPod("ra", "ready-a"), runningPod("rb", "ready-b"),
			pendingPod("ua", "unready-a"), pendingPod("ub", "unready-b"),
		},
	)

	// Jobs of equal readiness get no gang order, so the session falls back to
	// creation time and then UID, which puts the "-a" job first.
	tests := []struct {
		name string
		l, r string
		want bool
	}{
		{name: "unready before ready", l: "unready-a", r: "ready-a", want: true},
		{name: "ready not before unready", l: "ready-a", r: "unready-a", want: false},
		{name: "two ready jobs use the fallback order", l: "ready-a", r: "ready-b", want: true},
		{name: "two ready jobs use the fallback order, reversed", l: "ready-b", r: "ready-a", want: false},
		{name: "two unready jobs use the fallback order", l: "unready-a", r: "unready-b", want: true},
		{name: "two unready jobs use the fallback order, reversed", l: "unready-b", r: "unready-a", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l, r := ssn.Jobs[jobID(tc.l)], ssn.Jobs[jobID(tc.r)]
			require.NotNil(t, l)
			require.NotNil(t, r)
			assert.Equal(t, tc.want, ssn.JobOrderFn(l, r))
		})
	}
}

func TestGangJobReadyPipelinedStarving(t *testing.T) {
	tests := []struct {
		name          string
		pods          []*v1.Pod
		pipeline      []string // pending pods to move to Pipelined before checking
		wantReady     bool
		wantPipelined bool
		wantStarving  bool
	}{
		{
			name:          "all minAvailable tasks running",
			pods:          []*v1.Pod{runningPod("p1", "pg1"), runningPod("p2", "pg1")},
			wantReady:     true,
			wantPipelined: true,
		},
		{
			name:         "one task still pending",
			pods:         []*v1.Pod{runningPod("p1", "pg1"), pendingPod("p2", "pg1")},
			wantStarving: true,
		},
		{
			name:          "pending task pipelined",
			pods:          []*v1.Pod{runningPod("p1", "pg1"), pendingPod("p2", "pg1")},
			pipeline:      []string{"p2"},
			wantPipelined: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ssn := openGangSession(t, []*schedulingv1.PodGroup{podGroup("pg1", 2, nil)}, tc.pods)
			job := ssn.Jobs[jobID("pg1")]
			require.NotNil(t, job)

			for _, task := range job.Tasks {
				if slices.Contains(tc.pipeline, task.Name) {
					job.UpdateTaskStatus(task, api.Pipelined)
				}
			}

			assert.Equal(t, tc.wantReady, ssn.JobReady(job), "JobReady")
			assert.Equal(t, tc.wantPipelined, ssn.JobPipelined(job), "JobPipelined")
			assert.Equal(t, tc.wantStarving, ssn.JobStarving(job), "JobStarving")
		})
	}
}

func TestGangOnSessionCloseSetsPodGroupConditions(t *testing.T) {
	ssn := openGangSession(t,
		[]*schedulingv1.PodGroup{podGroup("ready", 1, nil), podGroup("unready", 2, nil), podGroup("empty", 1, nil)},
		[]*v1.Pod{runningPod("r1", "ready"), runningPod("u1", "unready"), pendingPod("u2", "unready")},
	)

	(&gangPlugin{}).OnSessionClose(ssn)

	conditionOf := func(pg string) []scheduling.PodGroupCondition {
		job, found := ssn.Jobs[jobID(pg)]
		require.True(t, found, "job %s not in session", pg)
		return job.PodGroup.Status.Conditions
	}

	ready := conditionOf("ready")
	require.Len(t, ready, 1)
	assert.Equal(t, scheduling.PodGroupScheduled, ready[0].Type)
	assert.Equal(t, v1.ConditionTrue, ready[0].Status)

	unready := conditionOf("unready")
	require.Len(t, unready, 1)
	assert.Equal(t, scheduling.PodGroupUnschedulableType, unready[0].Type)
	assert.Equal(t, schedulingv1.NotEnoughResourcesReason, unready[0].Reason)
	assert.Contains(t, unready[0].Message, "1/2 tasks in gang unschedulable")

	assert.Empty(t, conditionOf("empty"), "job without tasks should get no condition")
}
