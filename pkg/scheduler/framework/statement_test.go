/*
Copyright 2025 The Volcano Authors.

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
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"

	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestStatementHasEvictions(t *testing.T) {
	task := &api.TaskInfo{Name: "task"}

	tests := []struct {
		name       string
		operations []operation
		want       bool
	}{
		{
			name: "empty statement",
		},
		{
			name: "statement without eviction",
			operations: []operation{
				{name: Pipeline, task: task},
				{name: Allocate, task: task},
			},
		},
		{
			name: "statement with eviction",
			operations: []operation{
				{name: Pipeline, task: task},
				{name: Evict, task: task, reason: "preempt"},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt := &Statement{operations: tt.operations}
			if got := stmt.HasEvictions(); got != tt.want {
				t.Fatalf("HasEvictions() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStatementMerge(t *testing.T) {
	makeTask := func(name string) *api.TaskInfo {
		return &api.TaskInfo{
			Name: name,
		}
	}

	t.Run("merge transfers operations from source to target", func(t *testing.T) {
		target := &Statement{}
		source := &Statement{
			operations: []operation{
				{name: Evict, task: makeTask("t1"), reason: "preempt"},
				{name: Pipeline, task: makeTask("t2")},
			},
		}

		target.Merge(source)

		if len(target.operations) != 2 {
			t.Fatalf("expected 2 operations in target, got %d", len(target.operations))
		}
		if target.operations[0].task.Name != "t1" || target.operations[0].name != Evict {
			t.Errorf("first operation mismatch: got %v", target.operations[0])
		}
		if target.operations[1].task.Name != "t2" || target.operations[1].name != Pipeline {
			t.Errorf("second operation mismatch: got %v", target.operations[1])
		}
	})

	t.Run("source operations cleared after merge", func(t *testing.T) {
		target := &Statement{}
		source := &Statement{
			operations: []operation{
				{name: Evict, task: makeTask("t1"), reason: "preempt"},
			},
		}

		target.Merge(source)

		if source.operations != nil {
			t.Errorf("expected source operations to be nil after merge, got %v", source.operations)
		}
	})

	t.Run("merge multiple sources", func(t *testing.T) {
		target := &Statement{
			operations: []operation{
				{name: Allocate, task: makeTask("t0")},
			},
		}
		src1 := &Statement{
			operations: []operation{
				{name: Evict, task: makeTask("t1"), reason: "preempt"},
			},
		}
		src2 := &Statement{
			operations: []operation{
				{name: Pipeline, task: makeTask("t2")},
				{name: Evict, task: makeTask("t3"), reason: "preempt"},
			},
		}

		target.Merge(src1, src2)

		if len(target.operations) != 4 {
			t.Fatalf("expected 4 operations in target, got %d", len(target.operations))
		}
		// Verify order: existing target ops first, then src1, then src2
		expectedNames := []string{"t0", "t1", "t2", "t3"}
		for i, name := range expectedNames {
			if target.operations[i].task.Name != name {
				t.Errorf("operation %d: expected task %s, got %s", i, name, target.operations[i].task.Name)
			}
		}
		if src1.operations != nil {
			t.Errorf("expected src1 operations to be nil after merge")
		}
		if src2.operations != nil {
			t.Errorf("expected src2 operations to be nil after merge")
		}
	})

	t.Run("merge empty source is no-op", func(t *testing.T) {
		target := &Statement{
			operations: []operation{
				{name: Evict, task: makeTask("t1"), reason: "preempt"},
			},
		}
		empty := &Statement{}

		target.Merge(empty)

		if len(target.operations) != 1 {
			t.Errorf("expected 1 operation in target after merging empty, got %d", len(target.operations))
		}
	})

	t.Run("merge into empty target", func(t *testing.T) {
		target := &Statement{}
		source := &Statement{
			operations: []operation{
				{name: Pipeline, task: makeTask("t1")},
			},
		}

		target.Merge(source)

		if len(target.operations) != 1 {
			t.Fatalf("expected 1 operation in target, got %d", len(target.operations))
		}
		if target.operations[0].task.Name != "t1" {
			t.Errorf("expected task t1, got %s", target.operations[0].task.Name)
		}
	})

	t.Run("merge with no arguments is no-op", func(t *testing.T) {
		target := &Statement{
			operations: []operation{
				{name: Evict, task: makeTask("t1"), reason: "preempt"},
			},
		}

		target.Merge()

		if len(target.operations) != 1 {
			t.Errorf("expected 1 operation after no-arg merge, got %d", len(target.operations))
		}
	})
}

// newTestSession creates a minimal session with one queue, one job (with a pending task), and one node.
// The returned task is in Pending status and belongs to the job.
func newTestSession(t *testing.T) (ssn *Session, job *api.JobInfo, task *api.TaskInfo, node *api.NodeInfo) {
	t.Helper()
	scherCache := cache.NewDefaultMockSchedulerCache("test-scheduler")

	scherCache.AddOrUpdateNode(
		util.BuildNode("n1", api.BuildResourceList("4", "8Gi", api.ScalarResource{Name: "pods", Value: "10"}), nil),
	)
	scherCache.AddPod(
		util.BuildPod("ns1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "pg1", map[string]string{"volcano.sh/task-spec": "worker"}, nil),
	)
	scherCache.AddPodGroupV1beta1(
		util.BuildPodGroup("pg1", "ns1", "q1", 1, nil, schedulingv1.PodGroupInqueue),
	)
	scherCache.AddQueueV1beta1(
		util.BuildQueue("q1", 1, nil),
	)

	ssn = OpenSession(scherCache, nil, nil)
	t.Cleanup(func() { CloseSession(ssn) })

	for _, j := range ssn.Jobs {
		job = j
		break
	}
	if job == nil {
		t.Fatal("no job found in session")
	}
	for _, tk := range job.Tasks {
		task = tk
		break
	}
	if task == nil {
		t.Fatal("no task found in job")
	}
	for _, nd := range ssn.Nodes {
		node = nd
		break
	}
	return
}

func TestPipelineAutoRollbackOnError(t *testing.T) {
	t.Run("successful pipeline records operation", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		err := stmt.Pipeline(task, node.Name, false)
		if err != nil {
			t.Fatalf("expected Pipeline to succeed, got: %v", err)
		}
		if len(stmt.operations) != 1 {
			t.Fatalf("expected 1 operation, got %d", len(stmt.operations))
		}
		if stmt.operations[0].name != Pipeline {
			t.Errorf("expected Pipeline operation, got %v", stmt.operations[0].name)
		}
		if task.NodeName != node.Name {
			t.Errorf("expected task on node %s, got %s", node.Name, task.NodeName)
		}
	})

	t.Run("pipeline to missing node returns error and rolls back", func(t *testing.T) {
		ssn, job, task, _ := newTestSession(t)
		stmt := NewStatement(ssn)

		err := stmt.Pipeline(task, "nonexistent-node", false)
		if err == nil {
			t.Fatal("expected Pipeline to fail for nonexistent node")
		}

		// Auto-rollback should ensure no operations are recorded.
		if len(stmt.operations) != 0 {
			t.Errorf("expected 0 operations after rollback, got %d", len(stmt.operations))
		}
		// Task should have been rolled back to Pending status.
		if task.Status != api.Pending {
			t.Errorf("expected task status Pending after rollback, got %v", task.Status)
		}
		// Task should not be assigned to any node after rollback.
		if task.NodeName != "" {
			t.Errorf("expected empty NodeName after rollback, got %s", task.NodeName)
		}
		// Job should still know about the task.
		if _, found := job.Tasks[task.UID]; !found {
			t.Error("task should still exist in the job after rollback")
		}
	})

	t.Run("pipeline to missing job returns error and rolls back", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		// Remove the job from the session to trigger the "job not found" error path.
		delete(ssn.Jobs, task.Job)

		err := stmt.Pipeline(task, node.Name, false)
		if err == nil {
			t.Fatal("expected Pipeline to fail when job is missing")
		}
		if len(stmt.operations) != 0 {
			t.Errorf("expected 0 operations after rollback, got %d", len(stmt.operations))
		}
	})

	t.Run("duplicate task keeps existing pipeline", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		if err := NewStatement(ssn).Pipeline(task, node.Name, false); err != nil {
			t.Fatalf("setup pipeline failed: %v", err)
		}
		pipelinedBefore := node.Pipelined.Clone()
		nodeTaskBefore := node.Tasks[api.PodKey(task.Pod)]
		duplicate := task.Clone()
		if err := NewStatement(ssn).Pipeline(duplicate, node.Name, false); err == nil {
			t.Fatal("expected duplicate pipeline to fail")
		}
		if node.Tasks[api.PodKey(task.Pod)] != nodeTaskBefore {
			t.Fatal("failed pipeline removed the pre-existing node task")
		}
		if !node.Pipelined.Equal(pipelinedBefore, api.Zero) {
			t.Fatalf("failed pipeline changed node pipelined resources: got %v, want %v", node.Pipelined, pipelinedBefore)
		}
	})

	t.Run("callback rollback failure is reported", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		cleanupFailure := errors.New("device cleanup failed")
		ssn.AddEventHandler(&EventHandler{
			AllocateFunc:   func(event *Event) { event.Err = errors.New("device reserve failed") },
			DeallocateFunc: func(event *Event) { event.Err = cleanupFailure },
		})
		stmt := NewStatement(ssn)
		err := stmt.Pipeline(task, node.Name, false)
		if !errors.Is(err, ErrRollbackFailed) || !errors.Is(err, cleanupFailure) {
			t.Fatalf("Pipeline error = %v, want rollback and cleanup errors", err)
		}
		if len(stmt.Operations()) != 0 || task.NodeName != "" {
			t.Fatalf("failed pipeline left operations or task node: %d %q", len(stmt.Operations()), task.NodeName)
		}
	})
}

func TestAllocateAutoRollbackOnError(t *testing.T) {
	t.Run("failed callback is deallocated once", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		allocations, deallocations := 0, 0
		ssn.AddEventHandler(&EventHandler{
			AllocateFunc: func(event *Event) {
				allocations++
				event.Err = errors.New("reserve failed")
			},
			DeallocateFunc: func(event *Event) { deallocations++ },
		})
		stmt := NewStatement(ssn)
		if err := stmt.Allocate(task, node); err == nil {
			t.Fatal("expected callback failure")
		}
		if err := stmt.DiscardWithError(); err != nil {
			t.Fatalf("discard failed: %v", err)
		}
		if allocations != 1 || deallocations != 1 {
			t.Fatalf("callback counts = allocate %d, deallocate %d; want 1 each", allocations, deallocations)
		}
	})

	t.Run("successful allocate records operation", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		err := stmt.Allocate(task, node)
		if err != nil {
			t.Fatalf("expected Allocate to succeed, got: %v", err)
		}
		if len(stmt.operations) != 1 {
			t.Fatalf("expected 1 operation, got %d", len(stmt.operations))
		}
		if stmt.operations[0].name != Allocate {
			t.Errorf("expected Allocate operation, got %v", stmt.operations[0].name)
		}
		if task.NodeName != node.Name {
			t.Errorf("expected task on node %s, got %s", node.Name, task.NodeName)
		}
	})

	t.Run("allocate to missing node returns error and rolls back", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		// Remove the node from the session to trigger the "node not found" error path.
		delete(ssn.Nodes, node.Name)
		fakeNode := &api.NodeInfo{Name: "nonexistent-node"}

		err := stmt.Allocate(task, fakeNode)
		if err == nil {
			t.Fatal("expected Allocate to fail for nonexistent node")
		}
		if len(stmt.operations) != 0 {
			t.Errorf("expected 0 operations after rollback, got %d", len(stmt.operations))
		}
		// After auto-rollback, task should be back to Pending.
		if task.Status != api.Pending {
			t.Errorf("expected task status Pending after rollback, got %v", task.Status)
		}
		if task.NodeName != "" {
			t.Errorf("expected empty NodeName after rollback, got %s", task.NodeName)
		}
	})

	t.Run("allocate with missing job returns error and rolls back", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		delete(ssn.Jobs, task.Job)

		err := stmt.Allocate(task, node)
		if err == nil {
			t.Fatal("expected Allocate to fail when job is missing")
		}
		if len(stmt.operations) != 0 {
			t.Errorf("expected 0 operations after rollback, got %d", len(stmt.operations))
		}
	})

	t.Run("failed duplicate task keeps existing node assignment", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		if err := NewStatement(ssn).Allocate(task, node); err != nil {
			t.Fatalf("setup allocation failed: %v", err)
		}
		idleBefore := node.Idle.Clone()
		nodeTaskBefore := node.Tasks[api.PodKey(task.Pod)]
		duplicate := task.Clone()
		if err := NewStatement(ssn).Allocate(duplicate, node); err == nil {
			t.Fatal("expected duplicate task allocation to fail")
		}
		if node.Tasks[api.PodKey(task.Pod)] != nodeTaskBefore {
			t.Fatal("failed allocation removed the pre-existing node task")
		}
		if !node.Idle.Equal(idleBefore, api.Zero) {
			t.Fatalf("failed allocation changed node idle: got %v, want %v", node.Idle, idleBefore)
		}
		if task.Pod.Spec.NodeName != node.Name {
			t.Fatalf("failed allocation changed original Pod node: got %q, want %q", task.Pod.Spec.NodeName, node.Name)
		}
	})
}

func TestDiscardReversesOperations(t *testing.T) {
	t.Run("discard reverses pipeline operation", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		err := stmt.Pipeline(task, node.Name, false)
		if err != nil {
			t.Fatalf("Pipeline failed: %v", err)
		}
		if task.Status != api.Pipelined {
			t.Fatalf("expected Pipelined status, got %v", task.Status)
		}

		stmt.Discard()

		// After discard, task should be reverted to Pending.
		if task.Status != api.Pending {
			t.Errorf("expected task status Pending after Discard, got %v", task.Status)
		}
		if task.NodeName != "" {
			t.Errorf("expected empty NodeName after Discard, got %s", task.NodeName)
		}
	})

	t.Run("discard clears live EvictionOccurred but keeps the snapshot", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		if err := stmt.Pipeline(task, node.Name, true); err != nil {
			t.Fatalf("Pipeline failed: %v", err)
		}
		if !task.EvictionOccurred {
			t.Fatalf("expected EvictionOccurred true after Pipeline")
		}

		stmt.Discard()

		if task.EvictionOccurred {
			t.Errorf("expected live EvictionOccurred cleared after Discard")
		}
		if task.LastTransaction == nil || !task.LastTransaction.EvictionOccurred {
			t.Errorf("expected LastTransaction to retain the EvictionOccurred snapshot")
		}
	})

	t.Run("discard reverses allocate operation", func(t *testing.T) {
		ssn, _, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		err := stmt.Allocate(task, node)
		if err != nil {
			t.Fatalf("Allocate failed: %v", err)
		}
		if task.Status != api.Allocated {
			t.Fatalf("expected Allocated status, got %v", task.Status)
		}

		if err := stmt.DiscardWithError(); err != nil {
			t.Fatalf("DiscardWithError failed: %v", err)
		}

		if task.Status != api.Pending {
			t.Errorf("expected task status Pending after Discard, got %v", task.Status)
		}
		if task.NodeName != "" {
			t.Errorf("expected empty NodeName after Discard, got %s", task.NodeName)
		}
		if task.Pod.Spec.NodeName != "" {
			t.Errorf("expected empty Pod.Spec.NodeName after Discard, got %s", task.Pod.Spec.NodeName)
		}
	})

	t.Run("discard reverses evict operation", func(t *testing.T) {
		ssn, job, task, node := newTestSession(t)

		// First allocate the task so it's on the node, then mark Running, then evict.
		if err := NewStatement(ssn).Allocate(task, node); err != nil {
			t.Fatalf("setup allocate failed: %v", err)
		}
		job.UpdateTaskStatus(task, api.Running)

		var allocateEvents []*Event
		ssn.AddEventHandler(&EventHandler{
			AllocateFunc: func(event *Event) {
				allocateEvents = append(allocateEvents, event)
			},
		})

		stmt := NewStatement(ssn)
		stmt.Evict(task, "test-reclaim")

		if task.Status != api.Releasing {
			t.Fatalf("expected Releasing status after Evict, got %v", task.Status)
		}

		stmt.Discard()

		// After discard, unevict should restore the task to Running.
		if task.Status != api.Running {
			t.Errorf("expected task status Running after Discard of Evict, got %v", task.Status)
		}
		// The task was never really deallocated, so handlers must be told that
		// they are restoring state instead of admitting the task again.
		if len(allocateEvents) != 1 {
			t.Fatalf("expected 1 allocate event from Discard of Evict, got %d", len(allocateEvents))
		}
		if !allocateEvents[0].Restore {
			t.Errorf("expected the allocate event of an unevicted task to be marked as a restore")
		}
	})
}

func TestRecoverOperationsRollsBackEarlierAllocations(t *testing.T) {
	ssn, job, task, node := newTestSession(t)
	deallocations := make(map[api.TaskID]int)
	ssn.AddEventHandler(&EventHandler{DeallocateFunc: func(event *Event) {
		deallocations[event.Task.UID]++
	}})
	idleBefore := node.Idle.Clone()
	first := task.Clone()
	first.NodeName = node.Name
	second := task.Clone()
	second.Pod = task.Pod.DeepCopy()
	second.Pod.Name = "p2"
	second.Pod.Spec.NodeName = ""
	second.UID = "p2"
	second.Name = "p2"
	second.Job = "missing-job"
	second.NodeName = node.Name

	saved := &Statement{operations: []operation{
		{name: Allocate, task: first},
		{name: Allocate, task: second},
	}}
	recovered := NewStatement(ssn)
	if err := recovered.RecoverOperations(saved); err == nil {
		t.Fatal("expected the second allocation to fail")
	}
	if len(recovered.Operations()) != 0 {
		t.Fatalf("partial recovery retained %d operations", len(recovered.Operations()))
	}
	if task.Status != api.Pending || task.NodeName != "" || task.Pod.Spec.NodeName != "" {
		t.Fatalf("first task was not restored: status=%v taskNode=%q podNode=%q", task.Status, task.NodeName, task.Pod.Spec.NodeName)
	}
	if len(node.Tasks) != 0 {
		t.Fatalf("node retained %d tasks after partial recovery", len(node.Tasks))
	}
	if current := job.Tasks[task.UID]; current == nil || current.Status != api.Pending {
		t.Fatalf("job retained an allocated task after partial recovery: %+v", current)
	}
	if !node.Idle.Equal(idleBefore, api.Zero) {
		t.Fatalf("node idle changed after partial recovery: got %v, want %v", node.Idle, idleBefore)
	}
	if deallocations[first.UID] != 1 || deallocations[second.UID] != 1 {
		t.Fatalf("partial recovery deallocation counts = %v, want one per task", deallocations)
	}
	if err := recovered.DiscardWithError(); err != nil {
		t.Fatalf("discard after failed recovery: %v", err)
	}
	if deallocations[first.UID] != 1 || deallocations[second.UID] != 1 {
		t.Fatalf("discard repeated deallocation: %v", deallocations)
	}
}

func TestRecoverOperationsPreservesExistingOperationsOnFailure(t *testing.T) {
	ssn, _, task, node := newTestSession(t)
	stmt := NewStatement(ssn)
	if err := stmt.Allocate(task, node); err != nil {
		t.Fatalf("allocate existing task: %v", err)
	}
	idleAfterExistingAllocation := node.Idle.Clone()

	invalid := task.Clone()
	invalid.Pod = task.Pod.DeepCopy()
	invalid.Pod.Name = "another-pod"
	invalid.Pod.Spec.NodeName = ""
	invalid.UID = "another-pod"
	invalid.Name = "another-pod"
	invalid.Job = "missing-job"
	invalid.NodeName = node.Name
	plan := &Statement{operations: []operation{{name: Allocate, task: invalid}}}
	if err := stmt.RecoverOperations(plan); err == nil {
		t.Fatal("expected recovery to fail for missing job")
	}
	if len(stmt.Operations()) != 1 || stmt.Operations()[0].task != task {
		t.Fatalf("recovery failure discarded preexisting operation: %+v", stmt.Operations())
	}
	if task.Status != api.Allocated || task.NodeName != node.Name || task.Pod.Spec.NodeName != node.Name {
		t.Fatalf("existing task changed after recovery failure: status=%v taskNode=%q podNode=%q", task.Status, task.NodeName, task.Pod.Spec.NodeName)
	}
	if !node.Idle.Equal(idleAfterExistingAllocation, api.Zero) {
		t.Fatalf("existing allocation changed node idle: got %v, want %v", node.Idle, idleAfterExistingAllocation)
	}
}

func TestDiscardWithErrorReportsDeallocateFailure(t *testing.T) {
	for _, test := range []struct {
		name     string
		pipeline bool
	}{
		{name: "allocate"},
		{name: "pipeline", pipeline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ssn, _, task, node := newTestSession(t)
			cleanupFailure := errors.New("device cleanup failed")
			ssn.AddEventHandler(&EventHandler{DeallocateFunc: func(event *Event) {
				event.Err = cleanupFailure
			}})
			stmt := NewStatement(ssn)
			var err error
			if test.pipeline {
				err = stmt.Pipeline(task, node.Name, false)
			} else {
				err = stmt.Allocate(task, node)
			}
			if err != nil {
				t.Fatalf("placement failed: %v", err)
			}
			if err := stmt.DiscardWithError(); !errors.Is(err, cleanupFailure) {
				t.Fatalf("DiscardWithError = %v, want cleanup error", err)
			}
			if task.NodeName != "" || task.Pod.Spec.NodeName != "" {
				t.Fatalf("task and Pod node fields retained after cleanup: %q %q", task.NodeName, task.Pod.Spec.NodeName)
			}
		})
	}
}

func TestDiscardWithErrorReportsMissingNodeTask(t *testing.T) {
	for _, test := range []struct {
		name     string
		pipeline bool
	}{
		{name: "allocate"},
		{name: "pipeline", pipeline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ssn, _, task, node := newTestSession(t)
			stmt := NewStatement(ssn)
			var err error
			if test.pipeline {
				err = stmt.Pipeline(task, node.Name, false)
			} else {
				err = stmt.Allocate(task, node)
			}
			if err != nil {
				t.Fatalf("placement failed: %v", err)
			}
			delete(node.Tasks, api.PodKey(task.Pod))
			if err := stmt.DiscardWithError(); err == nil {
				t.Fatal("expected rollback to report the missing node task")
			}
		})
	}
}

// TestTaskSchedulingReasonNominationLifecycle asserts the NominatedNodeName
// published by TaskSchedulingReason across the real Pipeline/Discard/Commit
// paths. The nomination follows the live transaction, not the reason snapshot.
func TestTaskSchedulingReasonNominationLifecycle(t *testing.T) {
	for _, commit := range []bool{false, true} {
		name := "recovered nomination without eviction is discarded"
		if commit {
			name = "recovered nomination without eviction is committed"
		}
		t.Run(name, func(t *testing.T) {
			ssn, job, task, node := newTestSession(t)
			trial := NewStatement(ssn)
			if err := trial.Pipeline(task, node.Name, false); err != nil {
				t.Fatal(err)
			}
			task.PreserveNomination = true
			plan := SaveOperations(trial)
			trial.Discard()
			if task.PreserveNomination {
				t.Fatal("discard retained the live nomination flag")
			}
			recovered := NewStatement(ssn)
			if err := recovered.RecoverOperations(plan); err != nil {
				t.Fatal(err)
			}
			if recovered.HasEvictions() {
				t.Fatal("nomination must not introduce eviction operations")
			}
			if commit {
				recovered.Commit()
			} else {
				recovered.Discard()
			}
			want := ""
			if commit {
				want = node.Name
			}
			if _, _, got := job.TaskSchedulingReason(task.UID); got != want {
				t.Errorf("nomination = %q, want %q", got, want)
			}
			if job.Tasks[task.UID].EvictionOccurred {
				t.Error("zero-eviction nomination was marked as an eviction")
			}
		})
	}
	t.Run("discarded preemption publishes no nomination", func(t *testing.T) {
		ssn, job, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		if err := stmt.Pipeline(task, node.Name, true); err != nil {
			t.Fatalf("Pipeline failed: %v", err)
		}
		// Live attempt nominates the node.
		if _, _, nominated := job.TaskSchedulingReason(task.UID); nominated != node.Name {
			t.Fatalf("pre-discard nomination = %q, want %q", nominated, node.Name)
		}

		stmt.Discard()

		// Rolled back to Pending, so nothing is nominated.
		if _, _, nominated := job.TaskSchedulingReason(task.UID); nominated != "" {
			t.Errorf("post-discard nomination = %q, want empty", nominated)
		}
	})

	t.Run("committed preemption retains nomination", func(t *testing.T) {
		ssn, job, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		if err := stmt.Pipeline(task, node.Name, true); err != nil {
			t.Fatalf("Pipeline failed: %v", err)
		}

		stmt.Commit()

		if _, _, nominated := job.TaskSchedulingReason(task.UID); nominated != node.Name {
			t.Errorf("post-commit nomination = %q, want %q", nominated, node.Name)
		}
	})

	t.Run("committed non-eviction pipeline publishes no nomination", func(t *testing.T) {
		ssn, job, task, node := newTestSession(t)
		stmt := NewStatement(ssn)

		// No eviction, so nothing to nominate.
		if err := stmt.Pipeline(task, node.Name, false); err != nil {
			t.Fatalf("Pipeline failed: %v", err)
		}

		stmt.Commit()

		if _, _, nominated := job.TaskSchedulingReason(task.UID); nominated != "" {
			t.Errorf("post-commit nomination = %q, want empty", nominated)
		}
	})
}
