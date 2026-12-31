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
	"strings"
	"testing"

	"volcano.sh/volcano/pkg/scheduler/api"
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

// newTaskAllocatedInLastTransaction builds a pending task that was allocated in
// the last scheduling transaction. Its current status is Pending, but its
// LastTransaction context is Allocated, so it must count as already placed.
func newTaskAllocatedInLastTransaction(uid string, status api.TaskStatus, gated bool) *api.TaskInfo {
	return &api.TaskInfo{
		UID:        api.TaskID(uid),
		Namespace:  "default",
		Name:       uid,
		SchGated:   gated,
		Resreq:     api.EmptyResource(),
		InitResreq: api.EmptyResource(),
		TransactionContext: api.TransactionContext{
			Status: status,
		},
		LastTransaction: &api.TransactionContext{
			Status: api.Allocated,
		},
	}
}
func TestGangUnschedulableCondition(t *testing.T) {
	newTask := func(uid string, status api.TaskStatus, gated bool) *api.TaskInfo {
		return &api.TaskInfo{
			UID:        api.TaskID(uid),
			Namespace:  "default",
			Name:       uid,
			SchGated:   gated,
			Resreq:     api.EmptyResource(),
			InitResreq: api.EmptyResource(),
			TransactionContext: api.TransactionContext{
				Status: status,
			},
		}
	}

	tests := []struct {
		name           string
		tasks          []*api.TaskInfo
		min            int32
		unready        int32
		wantReason     string
		wantMsgContain string
	}{
		{
			name: "all pending tasks blocked by scheduling gates",
			tasks: []*api.TaskInfo{
				newTask("task-1", api.Pending, true),
				newTask("task-2", api.Pending, true),
			},
			min:            2,
			unready:        2,
			wantReason:     SchedulingGatedReason,
			wantMsgContain: "waiting for scheduling gates to be removed",
		},
		{
			name: "one running task, one gated pending task",
			tasks: []*api.TaskInfo{
				newTask("task-1", api.Running, false),
				newTask("task-2", api.Pending, true),
			},
			min:            2,
			unready:        1,
			wantReason:     SchedulingGatedReason,
			wantMsgContain: "1/2 tasks in gang unschedulable: waiting for scheduling gates to be removed",
		},
		{
			name: "pending task failed for lack of resources",
			tasks: []*api.TaskInfo{
				newTask("task-1", api.Pending, false),
			},
			min:            1,
			unready:        1,
			wantReason:     "NotEnoughResources",
			wantMsgContain: "tasks in gang unschedulable",
		},
		{
			name: "mixed gated and non-gated pending tasks",
			tasks: []*api.TaskInfo{
				newTask("task-1", api.Pending, true),
				newTask("task-2", api.Pending, false),
			},
			min:            2,
			unready:        2,
			wantReason:     "NotEnoughResources",
			wantMsgContain: "tasks in gang unschedulable",
		},
		{
			name: "pending task allocated in last transaction is ignored",
			tasks: []*api.TaskInfo{
				newTask("task-1", api.Pending, true),
				newTaskAllocatedInLastTransaction("task-2", api.Pending, false),
			},
			min:            2,
			unready:        1,
			wantReason:     SchedulingGatedReason,
			wantMsgContain: "waiting for scheduling gates to be removed",
		},
		{
			name: "no pending tasks",
			tasks: []*api.TaskInfo{
				newTask("task-1", api.Releasing, false),
			},
			min:            2,
			unready:        1,
			wantReason:     "NotEnoughResources",
			wantMsgContain: "tasks in gang unschedulable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := api.NewJobInfo("job-1", tc.tasks...)
			job.MinAvailable = tc.min
			reason, msg := gangUnschedulableCondition(job, tc.unready)
			if reason != tc.wantReason {
				t.Fatalf("gangUnschedulableCondition() reason = %v, want %v", reason, tc.wantReason)
			}
			if !strings.Contains(msg, tc.wantMsgContain) {
				t.Fatalf("gangUnschedulableCondition() message = %q, want it to contain %q", msg, tc.wantMsgContain)
			}
		})
	}
}
