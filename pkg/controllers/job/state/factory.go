/*
Copyright 2017 The Volcano Authors.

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

package state

import (
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	vcbatch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/bus/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/apis"
)

// PhaseMap to store the pod phases.
type PhaseMap map[v1.PodPhase]struct{}

// UpdateStatusFn updates the job status.
type UpdateStatusFn func(status *vcbatch.JobStatus) (jobPhaseChanged bool)

// ActionFn will create or delete Pods according to Job's spec.
type ActionFn func(job *apis.JobInfo, fn UpdateStatusFn) error

// KillActionFn kill all Pods of Job with phase not in podRetainPhase.
type KillActionFn func(job *apis.JobInfo, podRetainPhase PhaseMap, fn UpdateStatusFn) error

// KillPodFn kill the Task with given name.
type KillTargetFn func(job *apis.JobInfo, target Target, fn UpdateStatusFn) error

// PodRetainPhaseNone stores no phase.
var PodRetainPhaseNone = PhaseMap{}

// PodRetainPhaseSoft stores PodSucceeded and PodFailed Phase.
var PodRetainPhaseSoft = PhaseMap{
	v1.PodSucceeded: {},
	v1.PodFailed:    {},
}

var (
	// SyncJob will create or delete Pods according to Job's spec.
	SyncJob ActionFn
	// KillJob kill all Pods of Job with phase not in podRetainPhase.
	KillJob KillActionFn
	// KillTarget kill the target with given name.
	KillTarget KillTargetFn
	// FindEligibleRestart reports the restart action configured for the
	// job's failed pods that is still eligible to run, mirroring the
	// request-driven policy resolution. The returned delay honors policies
	// configured with a timeout.
	FindEligibleRestart func(job *apis.JobInfo) (action Action, delay time.Duration, found bool)
	// ScheduleRestart requests the controller to execute a restart decided
	// at the terminal decision point.
	ScheduleRestart func(job *apis.JobInfo, action Action, delay time.Duration)
)

type TargetType string

const (
	TargetTypeTask      TargetType = "task"
	TargetTypePod       TargetType = "pod"
	TargetTypePartition TargetType = "partition"
)

type Target struct {
	TaskName      string
	PodName       string
	PodUID        types.UID
	PartitionName string
	Type          TargetType
}

type Action struct {
	Action    v1alpha1.Action
	Target    Target
	Preempted bool
}

// A scheduler disruption runs the configured restart policy without
// consuming a retry intended for workload failures.
func (a Action) restart(job *apis.JobInfo) error {
	update := func(status *vcbatch.JobStatus) bool {
		status.State.Phase = vcbatch.Restarting
		// The restart intent, if any, is consumed by its execution.
		status.PendingRestart = nil
		if !a.Preempted {
			status.RetryCount++
		}
		return true
	}
	if a.Action != v1alpha1.RestartJobAction {
		return KillTarget(job, a.Target, update)
	}
	if a.Preempted {
		// Keep the retry exemption local to this kill, never in the cache.
		restartInfo := *job
		restartInfo.Preempted = true
		job = &restartInfo
	}
	return KillJob(job, PodRetainPhaseNone, update)
}

// State interface.
type State interface {
	// Execute executes the actions based on current state.
	Execute(act Action) error
}

// NewState gets the state from the volcano job Phase.
func NewState(jobInfo *apis.JobInfo) State {
	job := jobInfo.Job
	switch job.Status.State.Phase {
	case vcbatch.Pending:
		return &pendingState{job: jobInfo}
	case vcbatch.Running:
		return &runningState{job: jobInfo}
	case vcbatch.Restarting:
		return &restartingState{job: jobInfo}
	case vcbatch.Terminated, vcbatch.Completed, vcbatch.Failed:
		return &finishedState{job: jobInfo}
	case vcbatch.Terminating:
		return &terminatingState{job: jobInfo}
	case vcbatch.Aborting:
		return &abortingState{job: jobInfo}
	case vcbatch.Aborted:
		return &abortedState{job: jobInfo}
	case vcbatch.Completing:
		return &completingState{job: jobInfo}
	}

	// It's pending by default.
	return &pendingState{job: jobInfo}
}

// IsRestartAction reports whether the action restarts the job or a scope of it.
func IsRestartAction(action v1alpha1.Action) bool {
	switch action {
	case v1alpha1.RestartJobAction, v1alpha1.RestartTaskAction,
		v1alpha1.RestartPodAction, v1alpha1.RestartPartitionAction:
		return true
	}
	return false
}

// RestartFromPendingRestart returns the restart action recorded on the job
// status if the intent belongs to the current job round and has not been
// executed yet. Executing a restart clears the intent, so a recorded intent
// with a matching job version is by definition unexecuted, e.g. its request
// was dropped by a controller restart.
func RestartFromPendingRestart(jobInfo *apis.JobInfo) (Action, bool) {
	job := jobInfo.Job
	if job.Status.PendingRestart == nil {
		return Action{}, false
	}
	pr := job.Status.PendingRestart
	if pr.JobVersion != job.Status.Version || !IsRestartAction(pr.Action) {
		return Action{}, false
	}
	return Action{
		Action: pr.Action,
		Target: Target{
			TaskName:      pr.Target.TaskName,
			PodName:       pr.Target.PodName,
			PodUID:        types.UID(pr.Target.PodUID),
			PartitionName: pr.Target.PartitionName,
			Type:          TargetType(pr.Target.Type),
		},
		Preempted: pr.Preempted,
	}, true
}
