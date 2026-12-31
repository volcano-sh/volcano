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
	"fmt"

	v1 "k8s.io/api/core/v1"

	vcbatch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/bus/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/apis"
)

type runningState struct {
	job *apis.JobInfo
}

func (ps *runningState) Execute(action Action) error {
	switch action.Action {
	case v1alpha1.RestartJobAction, v1alpha1.RestartTaskAction, v1alpha1.RestartPodAction, v1alpha1.RestartPartitionAction:
		return action.restart(ps.job)
	case v1alpha1.AbortJobAction:
		return KillJob(ps.job, PodRetainPhaseSoft, func(status *vcbatch.JobStatus) bool {
			status.State.Phase = vcbatch.Aborting
			return true
		})
	case v1alpha1.TerminateJobAction:
		return KillJob(ps.job, PodRetainPhaseSoft, func(status *vcbatch.JobStatus) bool {
			status.State.Phase = vcbatch.Terminating
			return true
		})
	case v1alpha1.CompleteJobAction:
		return KillJob(ps.job, PodRetainPhaseSoft, func(status *vcbatch.JobStatus) bool {
			status.State.Phase = vcbatch.Completing
			return true
		})
	default:
		return SyncJob(ps.job, func(status *vcbatch.JobStatus) bool {
			jobReplicas := TotalTasks(ps.job.Job)
			if jobReplicas == 0 {
				// when scale down to zero, keep the current job phase
				return false
			}

			minSuccess := ps.job.Job.Spec.MinSuccess
			if minSuccess != nil && status.Succeeded >= *minSuccess {
				status.State.Phase = vcbatch.Completed
				UpdateJobCompleted(fmt.Sprintf("%s/%s", ps.job.Job.Namespace, ps.job.Job.Name), ps.job.Job.Spec.Queue)
				return true
			}

			totalTaskMinAvailable := TotalTaskMinAvailable(ps.job.Job)
			if status.Succeeded+status.Failed == jobReplicas {
				if ps.job.Job.Spec.MinAvailable >= totalTaskMinAvailable {
					for _, task := range ps.job.Job.Spec.Tasks {
						if task.MinAvailable == nil {
							continue
						}

						if taskStatus, ok := status.TaskStatusCount[task.Name]; ok {
							if taskStatus.Phase[v1.PodSucceeded] < *task.MinAvailable {
								if ps.scheduleRestartInsteadOfFailed(status) {
									return false
								}
								status.State.Phase = vcbatch.Failed
								UpdateJobFailed(fmt.Sprintf("%s/%s", ps.job.Job.Namespace, ps.job.Job.Name), ps.job.Job.Spec.Queue)
								return true
							}
						}
					}
				}

				if minSuccess != nil && status.Succeeded < *minSuccess {
					if ps.scheduleRestartInsteadOfFailed(status) {
						return false
					}
					status.State.Phase = vcbatch.Failed
					UpdateJobFailed(fmt.Sprintf("%s/%s", ps.job.Job.Namespace, ps.job.Job.Name), ps.job.Job.Spec.Queue)
				} else if status.Succeeded >= ps.job.Job.Spec.MinAvailable {
					status.State.Phase = vcbatch.Completed
					UpdateJobCompleted(fmt.Sprintf("%s/%s", ps.job.Job.Namespace, ps.job.Job.Name), ps.job.Job.Spec.Queue)
				} else {
					if ps.scheduleRestartInsteadOfFailed(status) {
						return false
					}
					status.State.Phase = vcbatch.Failed
					UpdateJobFailed(fmt.Sprintf("%s/%s", ps.job.Job.Namespace, ps.job.Job.Name), ps.job.Job.Spec.Queue)
				}
				return true
			}
			if status.Pending > jobReplicas-ps.job.Job.Spec.MinAvailable {
				status.State.Phase = vcbatch.Pending
				return true
			}
			return false
		})
	}
}

// scheduleRestartInsteadOfFailed handles the terminal decision that would
// mark the job Failed while a failed pod still has an eligible restart
// policy, see issue 3967. Instead of failing the job, the restart intent is
// recorded on the job status, which makes it durable across controller
// restarts, and its execution is scheduled; the job stays in its current
// phase until the restart executes.
func (ps *runningState) scheduleRestartInsteadOfFailed(status *vcbatch.JobStatus) bool {
	// An intent already recorded for this round means the restart was
	// scheduled: its request is either queued or will be replayed from the
	// status. The job must not be failed in the meantime.
	if pr := status.PendingRestart; pr != nil && pr.JobVersion == status.Version &&
		IsRestartAction(pr.Action) {
		return true
	}

	if FindEligibleRestart == nil || ScheduleRestart == nil {
		return false
	}

	action, delay, found := FindEligibleRestart(ps.job)
	if !found {
		return false
	}

	status.PendingRestart = &vcbatch.PendingRestart{
		Action:     action.Action,
		Target:     toBatchRestartTarget(action.Target),
		Preempted:  action.Preempted,
		JobVersion: status.Version,
	}
	ScheduleRestart(ps.job, action, delay)
	return true
}

// toBatchRestartTarget converts a scoped restart target to its status form.
func toBatchRestartTarget(target Target) vcbatch.RestartTarget {
	return vcbatch.RestartTarget{
		TaskName:      target.TaskName,
		PodName:       target.PodName,
		PodUID:        string(target.PodUID),
		PartitionName: target.PartitionName,
		Type:          string(target.Type),
	}
}
