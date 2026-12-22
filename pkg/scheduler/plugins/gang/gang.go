/*
Copyright 2018 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Enhanced gang scheduling validation with task-level validity checks
- Improved preemption logic to respect gang scheduling constraints
- Added support for job starving detection and enhanced pipeline state management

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
	"fmt"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/scheduler/plugins/util"
)

// PluginName indicates name of volcano scheduler plugin.
const PluginName = "gang"

type gangPlugin struct {
	// Arguments given for the plugin
	pluginArguments framework.Arguments
}

// New return gang plugin
func New(arguments framework.Arguments) framework.Plugin {
	return &gangPlugin{pluginArguments: arguments}
}

func (gp *gangPlugin) Name() string {
	return PluginName
}

func (gp *gangPlugin) OnSessionOpen(ssn *framework.Session) {
	validJobFn := func(obj interface{}) *api.ValidateResult {
		job, ok := obj.(*api.JobInfo)
		if !ok {
			return &api.ValidateResult{
				Pass:    false,
				Message: fmt.Sprintf("Failed to convert <%v> to *JobInfo", obj),
			}
		}

		if valid := job.CheckTaskValid(); !valid {
			return &api.ValidateResult{
				Pass:    false,
				Reason:  v1beta1.NotEnoughPodsOfTaskReason,
				Message: "Not enough valid pods of each task for gang-scheduling",
			}
		}

		if valid := job.CheckSubJobValid(); !valid {
			return &api.ValidateResult{
				Pass:    false,
				Reason:  v1beta1.NotEnoughPodsOfTaskReason,
				Message: "Not enough valid subGroups of each task for gang-scheduling",
			}
		}

		vtn := job.ValidTaskNum()
		if vtn < job.MinAvailable {
			return &api.ValidateResult{
				Pass:   false,
				Reason: v1beta1.NotEnoughPodsReason,
				Message: fmt.Sprintf("Not enough valid tasks for gang-scheduling, valid: %d, min: %d",
					vtn, job.MinAvailable),
			}
		}
		return nil
	}

	ssn.AddJobValidFn(gp.Name(), validJobFn)

	preemptableFn := func(preemptor *api.TaskInfo, preemptees []*api.TaskInfo) ([]*api.TaskInfo, int) {
		var victims []*api.TaskInfo
		jobOccupiedMap := map[api.JobID]int32{}
		jobRoleOccupiedMap := map[api.JobID]map[string]int32{}
		jobSubJobReadyTasks := map[api.JobID]map[api.SubJobID]int32{}
		jobReadySubGroups := map[api.JobID]map[api.SubJobGID]int32{}

		for _, preemptee := range preemptees {
			job := ssn.Jobs[preemptee.Job]
			if job == nil {
				klog.Warningf("[gang] Skip preemptee <%s/%s>: job <%s> not found in session (orphaned task from deleted PodGroup)",
					preemptee.Namespace, preemptee.Name, preemptee.Job)
				continue
			}

			if _, found := jobOccupiedMap[job.UID]; !found {
				jobOccupiedMap[job.UID] = job.ReadyTaskNum()

				if job.MinAvailable >= job.TaskMinAvailableTotal && len(job.TaskMinAvailable) > 0 {
					roleCounts := map[string]int32{}
					for status, tasks := range job.TaskStatusIndex {
						if api.AllocatedStatus(status) || status == api.Succeeded {
							for _, task := range tasks {
								roleCounts[task.TaskRole]++
							}
						} else if status == api.Pending {
							for _, task := range tasks {
								if !task.HasSchedulingResourceRequests() {
									roleCounts[task.TaskRole]++
								}
							}
						}
					}
					jobRoleOccupiedMap[job.UID] = roleCounts
				}

				if len(job.MinSubJobs) > 0 {
					sjReady := map[api.SubJobID]int32{}
					groupReady := map[api.SubJobGID]int32{}
					for sjID, subJob := range job.SubJobs {
						readyTasks := subJob.ReadyTaskNum() + subJob.PendingBestEffortTaskNum()
						sjReady[sjID] = readyTasks
						if readyTasks >= subJob.MinAvailable {
							groupReady[subJob.GID]++
						}
					}
					jobSubJobReadyTasks[job.UID] = sjReady
					jobReadySubGroups[job.UID] = groupReady
				}
			}

			if jobOccupiedMap[job.UID] <= job.MinAvailable {
				klog.V(4).Infof("Can not preempt task <%v/%v> because job %s ready num(%d) <= MinAvailable(%d) for gang-scheduling",
					preemptee.Namespace, preemptee.Name, job.Name, jobOccupiedMap[job.UID], job.MinAvailable)
				continue
			}

			if roleCounts, ok := jobRoleOccupiedMap[job.UID]; ok {
				if minRole, hasMin := job.TaskMinAvailable[preemptee.TaskRole]; hasMin && minRole > 0 && roleCounts[preemptee.TaskRole] <= minRole {
					klog.V(4).Infof("Can not preempt task <%v/%v> because job %s role %s ready num(%d) <= MinTaskMember(%d) for gang-scheduling",
						preemptee.Namespace, preemptee.Name, job.Name, preemptee.TaskRole, roleCounts[preemptee.TaskRole], minRole)
					continue
				}
			}

			var preempteeSubJob *api.SubJobInfo
			if sjReady, ok := jobSubJobReadyTasks[job.UID]; ok {
				if sjID, hasSJ := job.TaskToSubJob[preemptee.UID]; hasSJ {
					if sj, exists := job.SubJobs[sjID]; exists {
						preempteeSubJob = sj
						if minSubJobs := job.MinSubJobs[sj.GID]; minSubJobs > 0 {
							if sjReady[sj.UID] == sj.MinAvailable && jobReadySubGroups[job.UID][sj.GID] <= minSubJobs {
								klog.V(4).Infof("Can not preempt task <%v/%v> because job %s subGroup %s ready subGroups(%d) <= MinSubGroups(%d) for gang-scheduling",
									preemptee.Namespace, preemptee.Name, job.Name, sj.GID, jobReadySubGroups[job.UID][sj.GID], minSubJobs)
								continue
							}
						}
					}
				}
			}

			jobOccupiedMap[job.UID]--
			if roleCounts, ok := jobRoleOccupiedMap[job.UID]; ok {
				roleCounts[preemptee.TaskRole]--
			}
			if preempteeSubJob != nil {
				sjReady := jobSubJobReadyTasks[job.UID]
				if sjReady[preempteeSubJob.UID] == preempteeSubJob.MinAvailable {
					jobReadySubGroups[job.UID][preempteeSubJob.GID]--
				}
				sjReady[preempteeSubJob.UID]--
			}
			victims = append(victims, preemptee)
		}

		klog.V(4).Infof("Victims from Gang plugins, victims=%+v preemptor=%s", victims, preemptor)

		return victims, util.Permit
	}

	// TODO(k82cn): Support preempt/reclaim batch job.
	ssn.AddReclaimableFn(gp.Name(), preemptableFn)
	ssn.AddPreemptableFn(gp.Name(), preemptableFn)

	// Currently handles GangReclaim and GangPreempt only.
	// Support for legacy task-level preempt/reclaim will be added in the future.
	ssn.AddUnifiedEvictableFn(gp.Name(), func(_ *api.EvictionContext, candidates []*api.TaskInfo) ([]*api.TaskInfo, int) {
		// Gang-aware eviction uses the bundle model (safe/whole split) to manage
		// MinAvailable constraints, so the plugin permits all candidates here.
		return candidates, util.Permit
	})

	jobOrderFn := func(l, r interface{}) int {
		lv := l.(*api.JobInfo)
		rv := r.(*api.JobInfo)

		lReady := lv.IsReady()
		rReady := rv.IsReady()

		klog.V(4).Infof("Gang JobOrderFn: <%v/%v> is ready: %t, <%v/%v> is ready: %t",
			lv.Namespace, lv.Name, lReady, rv.Namespace, rv.Name, rReady)

		if lReady && rReady {
			return 0
		}

		if lReady {
			return 1
		}

		if rReady {
			return -1
		}

		return 0
	}
	ssn.AddJobOrderFn(gp.Name(), jobOrderFn)

	subJobOrderFn := func(l, r interface{}) int {
		lv := l.(*api.SubJobInfo)
		rv := r.(*api.SubJobInfo)

		lReady := lv.IsReady()
		rReady := rv.IsReady()

		klog.V(4).Infof("Gang SubJobOrderFn: <%v> is ready: %t, <%v> is ready: %t",
			lv.UID, lReady, rv.UID, rReady)

		if lReady && rReady {
			return 0
		}

		if lReady {
			return 1
		}

		if rReady {
			return -1
		}

		return 0
	}
	ssn.AddSubJobOrderFn(gp.Name(), subJobOrderFn)

	ssn.AddJobReadyFn(gp.Name(), func(obj interface{}) bool {
		ji := obj.(*api.JobInfo)
		if ji.CheckTaskReady() && ji.CheckSubJobReady() && ji.IsReady() {
			return true
		}
		return false
	})

	ssn.AddSubJobReadyFn(gp.Name(), func(obj interface{}) bool {
		sji := obj.(*api.SubJobInfo)
		return sji.IsReady()
	})

	pipelinedFn := func(obj interface{}) int {
		ji := obj.(*api.JobInfo)
		if ji.CheckTaskPipelined() && ji.CheckSubJobPipelined() && ji.IsPipelined() {
			return util.Permit
		}
		return util.Reject
	}
	ssn.AddJobPipelinedFn(gp.Name(), pipelinedFn)

	ssn.AddSubJobPipelinedFn(gp.Name(), func(obj interface{}) int {
		sji := obj.(*api.SubJobInfo)
		if sji.IsPipelined() {
			return util.Permit
		}
		return util.Reject
	})

	jobStarvingFn := func(obj interface{}) bool {
		ji := obj.(*api.JobInfo)
		// In the preemption scenario, the taskMinAvailable configuration is not concerned, only the jobMinAvailable is concerned
		return ji.IsStarving()
	}
	ssn.AddJobStarvingFns(gp.Name(), jobStarvingFn)
}

func (gp *gangPlugin) OnSessionClose(ssn *framework.Session) {
	var unreadyTaskCount int32
	var unScheduleJobCount int
	for _, job := range ssn.Jobs {
		// skip the jobs that have no tasks.
		if len(job.Tasks) == 0 {
			continue
		}
		if !job.IsReady() {
			if shouldSkipUnschedulableForReleasing(job) {
				continue
			}
			schedulableTaskNum := func() (num int32) {
				for _, task := range job.TaskStatusIndex[api.Pending] {
					ctx := task.GetTransactionContext()
					if task.LastTransaction != nil {
						ctx = *task.LastTransaction
					}
					if api.AllocatedStatus(ctx.Status) {
						num++
					}
				}
				return num + job.ReadyTaskNum()
			}
			unreadyTaskCount = job.MinAvailable - schedulableTaskNum()
			msg := fmt.Sprintf("%v/%v tasks in gang unschedulable: %v",
				unreadyTaskCount, len(job.Tasks), job.FitError())

			unScheduleJobCount++
			if !ssn.IsJobTerminated(job.UID) {
				metrics.RegisterJobRetries(job.Name)
			}

			// TODO: If the Job is gang-unschedulable due to scheduling gates
			// we need a new message and reason to tell users
			// More detail in design doc pod-scheduling-readiness.md
			jc := &scheduling.PodGroupCondition{
				Type:               scheduling.PodGroupUnschedulableType,
				Status:             v1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				TransitionID:       string(ssn.UID),
				Reason:             v1beta1.NotEnoughResourcesReason,
				Message:            msg,
			}

			if err := ssn.UpdatePodGroupCondition(job, jc); err != nil {
				klog.Errorf("Failed to update job <%s/%s> condition: %v",
					job.Namespace, job.Name, err)
			}
		} else {
			jc := &scheduling.PodGroupCondition{
				Type:               scheduling.PodGroupScheduled,
				Status:             v1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				TransitionID:       string(ssn.UID),
				Reason:             "tasks in gang are ready to be scheduled",
				Message:            "",
			}

			if err := ssn.UpdatePodGroupCondition(job, jc); err != nil {
				klog.Errorf("Failed to update job <%s/%s> condition: %v",
					job.Namespace, job.Name, err)
			}
		}
		if !ssn.IsJobTerminated(job.UID) {
			metrics.UpdateUnscheduleTaskCount(job.Name, int(unreadyTaskCount))
		}
		unreadyTaskCount = 0
	}

	metrics.UpdateUnscheduleJobCount(unScheduleJobCount)
}

// shouldSkipUnschedulableForReleasing reports whether an unready job has enough
// effective scheduled tasks to satisfy minAvailable. Releasing tasks still
// assigned to nodes count because their Pods continue to occupy gang slots.
// Pending or Pipelined tasks prevent this shortcut because they still require
// scheduling.
func shouldSkipUnschedulableForReleasing(job *api.JobInfo) bool {
	scheduledReleasing := job.ReleasingScheduledTaskNum()
	if scheduledReleasing == 0 {
		return false
	}

	// Pending or Pipelined tasks still require the normal gang condition so they
	// remain visible as work that needs to be scheduled.
	if len(job.TaskStatusIndex[api.Pending]) > 0 || len(job.TaskStatusIndex[api.Pipelined]) > 0 {
		return false
	}

	effectiveScheduled := job.ScheduledTaskNum() + scheduledReleasing
	return effectiveScheduled >= job.MinAvailable
}
