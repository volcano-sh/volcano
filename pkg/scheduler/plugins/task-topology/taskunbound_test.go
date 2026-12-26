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

package tasktopology

import (
	"maps"
	"reflect"
	"sort"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type bucketState struct {
	tasks       map[types.UID]struct{}
	taskNameSet map[string]int
	reqScore    float64
	request     api.Resource
	boundTask   int
	node        map[string]int
}

type managerState struct {
	buckets     []bucketState
	nodeTaskSet map[string]map[string]int
}

func snapshotManager(jm *JobManager) managerState {
	state := managerState{
		buckets:     make([]bucketState, len(jm.buckets)),
		nodeTaskSet: make(map[string]map[string]int, len(jm.nodeTaskSet)),
	}
	for index, bucket := range jm.buckets {
		tasks := make(map[types.UID]struct{}, len(bucket.tasks))
		for uid := range bucket.tasks {
			tasks[uid] = struct{}{}
		}
		state.buckets[index] = bucketState{
			tasks:       tasks,
			taskNameSet: maps.Clone(bucket.taskNameSet),
			reqScore:    bucket.reqScore,
			request:     *bucket.request.Clone(),
			boundTask:   bucket.boundTask,
			node:        maps.Clone(bucket.node),
		}
	}
	for node, taskSet := range jm.nodeTaskSet {
		state.nodeTaskSet[node] = maps.Clone(taskSet)
	}
	return state
}

func buildWorker(name, nodeName string, phase v1.PodPhase) *v1.Pod {
	pod := util.BuildPod("ns1", name, nodeName, phase, api.BuildResourceList("1", "1Gi"), "pg1", nil, nil)
	pod.Annotations[batchv1alpha1.TaskSpecKey] = "worker"
	return pod
}

// openTopologySession opens a session for the job in podgroup pg1 and returns the
// plugin, the job's manager and the job's tasks sorted by name.
func openTopologySession(t *testing.T, annotations map[string]string, nodeNames []string, pods ...*v1.Pod) (*framework.Session, *taskTopologyPlugin, *JobManager, []*api.TaskInfo) {
	t.Helper()

	schedulerCache := cache.NewDefaultMockSchedulerCache("test-scheduler")
	for _, nodeName := range nodeNames {
		schedulerCache.AddOrUpdateNode(
			util.BuildNode(nodeName, api.BuildResourceList("4", "8Gi", api.ScalarResource{Name: "pods", Value: "10"}), nil),
		)
	}
	for _, pod := range pods {
		schedulerCache.AddPod(pod)
	}
	podGroup := util.BuildPodGroup("pg1", "ns1", "q1", 1, nil, v1beta1.PodGroupInqueue)
	podGroup.Annotations = annotations
	schedulerCache.AddPodGroupV1beta1(podGroup)
	schedulerCache.AddQueueV1beta1(util.BuildQueue("q1", 1, nil))

	session := framework.OpenSession(schedulerCache, nil, nil)
	plugin := New(framework.Arguments{}).(*taskTopologyPlugin)
	plugin.OnSessionOpen(session)
	t.Cleanup(func() {
		plugin.OnSessionClose(session)
		framework.CloseSession(session)
		cache.ShutdownMockSchedulerCache(schedulerCache)
	})

	var job *api.JobInfo
	for _, candidate := range session.Jobs {
		job = candidate
		break
	}
	if job == nil {
		t.Fatal("session has no job")
	}
	manager := plugin.managers[job.UID]
	if manager == nil {
		t.Fatal("task-topology manager was not initialized")
	}

	tasks := make([]*api.TaskInfo, 0, len(job.Tasks))
	for _, task := range job.Tasks {
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })

	return session, plugin, manager, tasks
}

func newRollbackSession(t *testing.T, withBoundTask bool) (*framework.Session, *JobManager, []*api.TaskInfo, *api.NodeInfo) {
	t.Helper()

	firstWorker := buildWorker("worker-0", "", v1.PodPending)
	if withBoundTask {
		firstWorker = buildWorker("worker-0", "n1", v1.PodRunning)
	}
	session, _, manager, tasks := openTopologySession(t,
		map[string]string{JobAffinityAnnotations: "worker"},
		[]string{"n1"},
		firstWorker, buildWorker("worker-1", "", v1.PodPending),
	)
	return session, manager, tasks, session.Nodes["n1"]
}

func TestStatementRollbackRestoresTaskTopologyState(t *testing.T) {
	placements := []struct {
		name  string
		place func(*framework.Statement, *api.TaskInfo, *api.NodeInfo) error
	}{
		{
			name: "allocate",
			place: func(statement *framework.Statement, task *api.TaskInfo, node *api.NodeInfo) error {
				return statement.Allocate(task, node)
			},
		},
		{
			name: "pipeline",
			place: func(statement *framework.Statement, task *api.TaskInfo, node *api.NodeInfo) error {
				return statement.Pipeline(task, node.Name, false)
			},
		},
	}
	for _, placement := range placements {
		t.Run(placement.name+" discard", func(t *testing.T) {
			session, manager, tasks, node := newRollbackSession(t, false)
			before := snapshotManager(manager)
			statement := framework.NewStatement(session)

			for _, task := range tasks {
				if err := placement.place(statement, task, node); err != nil {
					t.Fatalf("%s %s: %v", placement.name, task.Name, err)
				}
			}
			if got := manager.nodeTaskSet[node.Name]["worker"]; got != len(tasks) {
				t.Fatalf("placed worker count = %d, want %d", got, len(tasks))
			}

			statement.Discard()
			if after := snapshotManager(manager); !reflect.DeepEqual(before, after) {
				t.Fatalf("discard did not restore task-topology state\nbefore: %#v\nafter:  %#v", before, after)
			}

			statement.Discard()
			if after := snapshotManager(manager); !reflect.DeepEqual(before, after) {
				t.Fatalf("repeated discard changed task-topology state\nbefore: %#v\nafter:  %#v", before, after)
			}
		})

		t.Run("failed "+placement.name, func(t *testing.T) {
			session, manager, tasks, _ := newRollbackSession(t, false)
			before := snapshotManager(manager)

			err := placement.place(framework.NewStatement(session), tasks[0], &api.NodeInfo{Name: "missing"})
			if err == nil {
				t.Fatalf("%s to missing node succeeded", placement.name)
			}
			if after := snapshotManager(manager); !reflect.DeepEqual(before, after) {
				t.Fatalf("failed %s did not restore task-topology state\nbefore: %#v\nafter:  %#v", placement.name, before, after)
			}
		})
	}

	t.Run("discard eviction", func(t *testing.T) {
		session, manager, tasks, _ := newRollbackSession(t, true)
		before := snapshotManager(manager)
		boundTask := tasks[0]
		if boundTask.NodeName == "" {
			boundTask = tasks[1]
		}

		statement := framework.NewStatement(session)
		statement.Evict(boundTask, "test")
		statement.Discard()

		if after := snapshotManager(manager); !reflect.DeepEqual(before, after) {
			t.Fatalf("eviction discard did not restore task-topology state\nbefore: %#v\nafter:  %#v", before, after)
		}
	})
}

func TestEvictionKeepsVictimOutOfPendingBucket(t *testing.T) {
	session, manager, tasks, node := newRollbackSession(t, true)
	victim := tasks[0]
	bucket := manager.GetBucket(victim)
	want := snapshotManager(manager)
	want.buckets[bucket.index].boundTask--
	delete(want.buckets[bucket.index].node, node.Name)
	delete(want.nodeTaskSet, node.Name)

	framework.NewStatement(session).Evict(victim, "test")

	if got := snapshotManager(manager); !reflect.DeepEqual(want, got) {
		t.Fatalf("eviction did not only release the victim's node\nwant: %#v\ngot:  %#v", want, got)
	}
}

func TestAntiAffinityIgnoresTasksThatLeftTheirNode(t *testing.T) {
	releasing := buildWorker("worker-2", "n1", v1.PodRunning)
	deletedAt := metav1.Now()
	releasing.DeletionTimestamp = &deletedAt
	session, plugin, _, tasks := openTopologySession(t,
		map[string]string{JobAntiAffinityAnnotations: "worker"},
		[]string{"n1", "n2", "n3"},
		buildWorker("worker-0", "n1", v1.PodSucceeded),
		buildWorker("worker-1", "n1", v1.PodFailed),
		releasing,
		buildWorker("worker-3", "n2", v1.PodRunning),
		buildWorker("worker-4", "", v1.PodPending),
	)
	pending := tasks[4]

	scores := make(map[string]float64, len(session.Nodes))
	for name, node := range session.Nodes {
		score, err := plugin.NodeOrderFn(pending, node)
		if err != nil {
			t.Fatalf("score %s: %v", name, err)
		}
		scores[name] = score
	}
	if scores["n1"] != scores["n3"] {
		t.Errorf("node with only finished and releasing workers scored %v, want the empty node's %v", scores["n1"], scores["n3"])
	}
	if scores["n2"] >= scores["n3"] {
		t.Errorf("node with a running worker scored %v, want less than the empty node's %v", scores["n2"], scores["n3"])
	}
}
