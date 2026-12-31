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

package job

import (
	"fmt"
	"sort"
	"strconv"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	quotav1 "k8s.io/apiserver/pkg/quota/v1"
	"k8s.io/klog/v2"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/bus/v1alpha1"
	"volcano.sh/apis/pkg/apis/helpers"
	schedulingv2 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/controllers/apis"
	jobcache "volcano.sh/volcano/pkg/controllers/cache"
	jobhelpers "volcano.sh/volcano/pkg/controllers/job/helpers"
	"volcano.sh/volcano/pkg/controllers/job/state"
	"volcano.sh/volcano/pkg/controllers/util"
)

// MakePodName append podname,jobname,taskName and index and returns the string.
func MakePodName(jobName string, taskName string, index int) string {
	return fmt.Sprintf(jobhelpers.PodNameFmt, jobName, taskName, index)
}

func createJobPod(job *batch.Job, template *v1.PodTemplateSpec, ix int, jobForwarding bool, pg *schedulingv2.PodGroup, ts *batch.TaskSpec) *v1.Pod {
	templateCopy := template.DeepCopy()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobhelpers.MakePodName(job.Name, template.Name, ix),
			Namespace: job.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(job, helpers.JobKind),
			},
			Labels:      templateCopy.Labels,
			Annotations: templateCopy.Annotations,
		},
		Spec: templateCopy.Spec,
	}

	// If no scheduler name in Pod, use scheduler name from Job.
	if len(pod.Spec.SchedulerName) == 0 {
		pod.Spec.SchedulerName = job.Spec.SchedulerName
	}

	// If no priority class specified in pod template, use priority class specified in job
	if len(pod.Spec.PriorityClassName) == 0 && len(job.Spec.PriorityClassName) != 0 {
		pod.Spec.PriorityClassName = job.Spec.PriorityClassName
	}

	volumeMap := make(map[string]string)
	for _, volume := range job.Spec.Volumes {
		vcName := volume.VolumeClaimName
		name := fmt.Sprintf("%s-%s", job.Name, jobhelpers.GenRandomStr(12))
		if _, ok := volumeMap[vcName]; !ok {
			volume := v1.Volume{
				Name: name,
				VolumeSource: v1.VolumeSource{
					PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
						ClaimName: vcName,
					},
				},
			}
			pod.Spec.Volumes = append(pod.Spec.Volumes, volume)
			volumeMap[vcName] = name
		} else {
			// duplicate volumes, should be prevented
			continue
		}

		for i, c := range pod.Spec.Containers {
			vm := v1.VolumeMount{
				MountPath: volume.MountPath,
				Name:      name,
			}
			pod.Spec.Containers[i].VolumeMounts = append(c.VolumeMounts, vm)
		}
	}

	tsKey := templateCopy.Name
	if len(tsKey) == 0 {
		tsKey = batch.DefaultTaskSpec
	}

	if len(pod.Annotations) == 0 {
		pod.Annotations = make(map[string]string)
	}

	index := strconv.Itoa(ix)
	pod.Annotations[batch.TaskIndex] = index
	pod.Annotations[batch.TaskSpecKey] = tsKey
	pgName := job.Name + "-" + string(job.UID)
	pod.Annotations[schedulingv2.KubeGroupNameAnnotationKey] = pgName
	pod.Annotations[batch.JobNameKey] = job.Name
	pod.Annotations[batch.QueueNameKey] = job.Spec.Queue
	pod.Annotations[batch.JobVersion] = fmt.Sprintf("%d", job.Status.Version)
	pod.Annotations[batch.PodTemplateKey] = fmt.Sprintf("%s-%s", job.Name, template.Name)
	pod.Annotations[batch.JobRetryCountKey] = strconv.Itoa(int(job.Status.RetryCount))

	if ts.TopologyPolicy != "" {
		pod.Annotations[schedulingv2.NumaPolicyKey] = string(ts.TopologyPolicy)
	}

	if len(job.Annotations) > 0 {
		if value, found := job.Annotations[schedulingv2.PodPreemptable]; found {
			pod.Annotations[schedulingv2.PodPreemptable] = value
		}
		if value, found := job.Annotations[schedulingv2.CooldownTime]; found {
			pod.Annotations[schedulingv2.CooldownTime] = value
		}
		if value, found := job.Annotations[schedulingv2.RevocableZone]; found {
			pod.Annotations[schedulingv2.RevocableZone] = value
		}

		if value, found := job.Annotations[schedulingv2.JDBMinAvailable]; found {
			pod.Annotations[schedulingv2.JDBMinAvailable] = value
		} else if value, found := job.Annotations[schedulingv2.JDBMaxUnavailable]; found {
			pod.Annotations[schedulingv2.JDBMaxUnavailable] = value
		}
	}

	if len(pod.Labels) == 0 {
		pod.Labels = make(map[string]string)
	}

	// Set pod labels for Service.
	pod.Labels[batch.TaskIndex] = index
	pod.Labels[batch.JobNameKey] = job.Name
	pod.Labels[batch.TaskSpecKey] = tsKey
	pod.Labels[batch.JobNamespaceKey] = job.Namespace
	if len(validation.IsValidLabelValue(job.Spec.Queue)) == 0 {
		pod.Labels[batch.QueueNameKey] = job.Spec.Queue
	} else {
		// NamespaceQueue references such as namespace/training are valid queue
		// references but invalid Kubernetes label values. Remove any queue label
		// inherited from the Pod template instead of leaving stale metadata.
		delete(pod.Labels, batch.QueueNameKey)
	}
	if len(job.Labels) > 0 {
		if value, found := job.Labels[schedulingv2.PodPreemptable]; found {
			pod.Labels[schedulingv2.PodPreemptable] = value
		}
		if value, found := job.Labels[schedulingv2.CooldownTime]; found {
			pod.Labels[schedulingv2.CooldownTime] = value
		}
	}

	if jobForwarding {
		pod.Annotations[batch.JobForwardingKey] = "true"
		pod.Labels[batch.JobForwardingKey] = "true"
	}

	// Assign partition labels
	if ts.PartitionPolicy != nil {
		var partitionID int
		// Handle invalid partition size, default to partition 0
		if ts.PartitionPolicy.PartitionSize <= 0 {
			partitionID = 0
		} else {
			partitionID = ix / int(ts.PartitionPolicy.PartitionSize)
		}
		pod.Labels[batch.TaskPartitionID] = strconv.Itoa(partitionID)
	}

	return pod
}

func applyPolicies(job *batch.Job, req *apis.Request) (delayAct *delayAction) {
	delayAct = &delayAction{
		jobKey:     jobcache.JobKeyByReq(req),
		jobUID:     job.UID,
		jobVersion: job.Status.Version,
		event:      req.Event,
		preempted:  req.Preempted,
		taskName:   req.TaskName,
		podName:    req.PodName,
		podUID:     req.PodUID,
		partition:  req.PartitionID,
		// default action is sync job
		action: v1alpha1.SyncJobAction,
	}

	if len(req.Action) != 0 {
		delayAct.action = req.Action
		return
	}

	// If the event is an internal event, we do not need to perform any action
	if isInternalEvent(req.Event) {
		return
	}

	// Solve the scenario: When pod events accumulate and vcjobs with the same name are frequently created,
	// it is easy for the pod to cause abnormal status of the newly created vcjob with the same name.
	if len(req.JobUid) != 0 && job != nil && req.JobUid != job.UID {
		klog.V(2).Infof("The req belongs to job(%s/%s) and job uid is %v, but the uid of job(%s/%s) is %v in cache, perform %v action",
			req.Namespace, req.JobName, req.JobUid, job.Namespace, job.Name, job.UID, v1alpha1.SyncJobAction)
		return
	}

	// For all the requests triggered from discarded job resources will perform sync action instead
	if req.JobVersion < job.Status.Version {
		klog.Infof("Request %s is outdated, will perform sync instead.", req)
		return
	}

	// Overwrite Job level policies
	if len(req.TaskName) != 0 {
		// Parse task level policies
		for _, task := range job.Spec.Tasks {
			if task.Name == req.TaskName {
				for _, policy := range task.Policies {
					policyEvents := getEventlist(policy)

					if len(policyEvents) > 0 && len(req.Event) > 0 {
						if checkEventExist(policyEvents, req.Event) || checkEventExist(policyEvents, v1alpha1.AnyEvent) {
							// Check if the event requires a timeout configuration, and whether a timeout policy is specified.
							// If the event does not require a timeout (shouldConfigureTimeout returns false),
							// or if a timeout policy is already set (policy.Timeout != nil),
							// execute the corresponding delay action and set the delay time based on the policy's Timeout.Duration.
							// If a timeout policy is specified, set the delay to the timeout duration.
							if !shouldConfigureTimeout(req.Event) || policy.Timeout != nil {
								delayAct.action = policy.Action
								if policy.Timeout != nil {
									delayAct.delay = policy.Timeout.Duration
								}
								return
							}
						}
					}

					// 0 is not an error code, is prevented in validation admission controller
					if policy.ExitCode != nil && *policy.ExitCode == req.ExitCode {
						delayAct.action = policy.Action
						if policy.Timeout != nil {
							delayAct.delay = policy.Timeout.Duration
						}
						return
					}
				}
				break
			}
		}
	}

	// Parse Job level policies
	for _, policy := range job.Spec.Policies {
		policyEvents := getEventlist(policy)

		if len(policyEvents) > 0 && len(req.Event) > 0 {
			if checkEventExist(policyEvents, req.Event) || checkEventExist(policyEvents, v1alpha1.AnyEvent) {
				if !(shouldConfigureTimeout(req.Event) && policy.Timeout == nil) {
					delayAct.action = policy.Action
					if policy.Timeout != nil {
						delayAct.delay = policy.Timeout.Duration
					}
					return
				}
			}
		}

		// 0 is not an error code, is prevented in validation admission controller
		if policy.ExitCode != nil && *policy.ExitCode == req.ExitCode {
			delayAct.action = policy.Action
			if policy.Timeout != nil {
				delayAct.delay = policy.Timeout.Duration
			}
			return
		}
	}

	return
}

func shouldConfigureTimeout(event v1alpha1.Event) bool {
	return event == v1alpha1.PodPendingEvent
}

func getEventlist(policy batch.LifecyclePolicy) []v1alpha1.Event {
	policyEventsList := policy.Events
	if len(policy.Event) > 0 {
		policyEventsList = append(policyEventsList, policy.Event)
	}
	return policyEventsList
}

func checkEventExist(policyEvents []v1alpha1.Event, reqEvent v1alpha1.Event) bool {
	for _, event := range policyEvents {
		if event == reqEvent {
			return true
		}
	}
	return false
}

// TaskPriority structure.
type TaskPriority struct {
	priority int32

	batch.TaskSpec
}

// TasksPriority is a slice of TaskPriority.
type TasksPriority []TaskPriority

func (p TasksPriority) Len() int { return len(p) }

func (p TasksPriority) Less(i, j int) bool {
	return p[i].priority > p[j].priority
}

func (p TasksPriority) Swap(i, j int) { p[i], p[j] = p[j], p[i] }

func isControlledBy(obj metav1.Object, gvk schema.GroupVersionKind) bool {
	controllerRef := metav1.GetControllerOf(obj)
	if controllerRef == nil {
		return false
	}
	if controllerRef.APIVersion == gvk.GroupVersion().String() && controllerRef.Kind == gvk.Kind {
		return true
	}
	return false
}

// CalcFirstCountResources return the first count tasks resource, sorted by priority
func (p TasksPriority) CalcFirstCountResources(count int32) v1.ResourceList {
	sort.Sort(p)
	minReq := v1.ResourceList{}

	for _, task := range p {
		if count <= task.Replicas {
			minReq = quotav1.Add(minReq, util.CalTaskRequests(&v1.Pod{Spec: task.Template.Spec}, count))
			break
		} else {
			minReq = quotav1.Add(minReq, util.CalTaskRequests(&v1.Pod{Spec: task.Template.Spec}, task.Replicas))
			count -= task.Replicas
		}
	}
	return minReq
}

// CalcPGMinResources sums up all task's min available; if not enough, then fill up to jobMinAvailable via task's replicas
func (p TasksPriority) CalcPGMinResources(jobMinAvailable int32) v1.ResourceList {
	sort.Sort(p)
	minReq := v1.ResourceList{}
	podCnt := int32(0)

	// 1. first sum up those tasks whose MinAvailable is set
	for _, task := range p {
		if task.MinAvailable == nil { // actually, all task's min available is set by webhook
			continue
		}

		validReplics := *task.MinAvailable
		if left := jobMinAvailable - podCnt; left < validReplics {
			validReplics = left
		}
		minReq = quotav1.Add(minReq, util.CalTaskRequests(&v1.Pod{Spec: task.Template.Spec}, validReplics))
		podCnt += validReplics
		if podCnt >= jobMinAvailable {
			break
		}
	}

	if podCnt >= jobMinAvailable {
		return minReq
	}

	// 2. fill up the count of pod to jobMinAvailable with tasks whose replicas is not used up, higher priority first
	leftCnt := jobMinAvailable - podCnt
	for _, task := range p {
		left := task.Replicas
		if task.MinAvailable != nil {
			if *task.MinAvailable == task.Replicas {
				continue
			} else {
				left = task.Replicas - *task.MinAvailable
			}
		}

		if leftCnt >= left {
			minReq = quotav1.Add(minReq, util.CalTaskRequests(&v1.Pod{Spec: task.Template.Spec}, left))
			leftCnt -= left
		} else {
			minReq = quotav1.Add(minReq, util.CalTaskRequests(&v1.Pod{Spec: task.Template.Spec}, leftCnt))
			leftCnt = 0
		}
		if leftCnt <= 0 {
			break
		}
	}
	return minReq
}

// isInternalEvent checks if the event is an internal event
func isInternalEvent(event v1alpha1.Event) bool {
	switch event {
	case v1alpha1.OutOfSyncEvent,
		v1alpha1.CommandIssuedEvent,
		v1alpha1.PodRunningEvent:
		return true
	default:
		return false
	}
}

// isInternalAction checks if the action is an internal action
func isInternalAction(action v1alpha1.Action) bool {
	switch action {
	case v1alpha1.SyncJobAction,
		v1alpha1.EnqueueAction,
		v1alpha1.SyncQueueAction,
		v1alpha1.OpenQueueAction,
		v1alpha1.CloseQueueAction:
		return true
	default:
		return false
	}
}

func GetStateAction(delayAct *delayAction) state.Action {
	action := state.Action{Action: delayAct.action, Preempted: delayAct.preempted}

	if delayAct.action == v1alpha1.RestartTaskAction {
		action.Target = state.Target{TaskName: delayAct.taskName, Type: state.TargetTypeTask}
	} else if delayAct.action == v1alpha1.RestartPodAction {
		action.Target = state.Target{TaskName: delayAct.taskName, PodName: delayAct.podName, PodUID: delayAct.podUID, Type: state.TargetTypePod}
	} else if delayAct.action == v1alpha1.RestartPartitionAction {
		action.Target = state.Target{TaskName: delayAct.taskName, PodName: delayAct.podName, PartitionName: delayAct.partition, Type: state.TargetTypePartition}
	}

	return action
}

type ActionType int

const (
	JobAction ActionType = iota
	TaskAction
	PodAction
	PartitionAction
)

func GetActionType(action v1alpha1.Action) ActionType {
	switch action {
	case v1alpha1.AbortJobAction,
		v1alpha1.RestartJobAction,
		v1alpha1.TerminateJobAction,
		v1alpha1.CompleteJobAction,
		v1alpha1.ResumeJobAction:
		return JobAction
	case v1alpha1.RestartTaskAction:
		return TaskAction
	case v1alpha1.RestartPodAction:
		return PodAction
	case v1alpha1.RestartPartitionAction:
		return PartitionAction
	}
	return JobAction
}

// exitCodeOfMainContainer returns the exit code of the first container, the
// same code the pod event handler attaches to PodFailed events.
func exitCodeOfMainContainer(pod *v1.Pod) int32 {
	if len(pod.Status.ContainerStatuses) > 0 && pod.Status.ContainerStatuses[0].State.Terminated != nil {
		return pod.Status.ContainerStatuses[0].State.Terminated.ExitCode
	}
	return 0
}

// eligibleRestart reports the restart action configured for the job's failed
// pods that is still eligible to run. It mirrors the request-driven path:
// for each failed pod it synthesizes the PodFailed request the pod would
// have generated and resolves it through the same policy matching, so task
// and job level policy precedence, exit codes and timeouts behave
// identically to a request that had won the race.
func (cc *jobcontroller) eligibleRestart(jobInfo *apis.JobInfo) (state.Action, time.Duration, bool) {
	job := jobInfo.Job
	// Respect the same retry budget the restarting state enforces.
	if job.Status.RetryCount >= job.Spec.MaxRetry {
		return state.Action{}, 0, false
	}

	for _, taskName := range sortedTaskNames(jobInfo) {
		pods := jobInfo.Pods[taskName]
		// Deterministic order across map iterations.
		podNames := make([]string, 0, len(pods))
		for podName := range pods {
			podNames = append(podNames, podName)
		}
		sort.Strings(podNames)

		for _, podName := range podNames {
			pod := pods[podName]
			if pod.Status.Phase != v1.PodFailed || pod.DeletionTimestamp != nil {
				continue
			}

			req := apis.Request{
				Namespace:   job.Namespace,
				JobName:     job.Name,
				JobUid:      job.UID,
				TaskName:    taskName,
				PodName:     pod.Name,
				PodUID:      pod.UID,
				PartitionID: apis.GetPartitionID(pod),
				Event:       v1alpha1.PodFailedEvent,
				ExitCode:    exitCodeOfMainContainer(pod),
				Preempted:   isPodPreempted(pod),
				JobVersion:  job.Status.Version,
			}
			delayAct := applyPolicies(job, &req)
			if !state.IsRestartAction(delayAct.action) {
				continue
			}
			return GetStateAction(delayAct), delayAct.delay, true
		}
	}

	return state.Action{}, 0, false
}

// sortedTaskNames returns the task names of the job's pods in a
// deterministic order.
func sortedTaskNames(jobInfo *apis.JobInfo) []string {
	taskNames := make([]string, 0, len(jobInfo.Pods))
	for taskName := range jobInfo.Pods {
		taskNames = append(taskNames, taskName)
	}
	sort.Strings(taskNames)
	return taskNames
}

// scheduleRestart executes a restart decided at the terminal decision point.
// The request carries the action explicitly, so it does not depend on the
// policy matching being repeatable, and delayed policies keep their
// configured timeout through the same delayed-action machinery.
func (cc *jobcontroller) scheduleRestart(jobInfo *apis.JobInfo, action state.Action, delay time.Duration) {
	job := jobInfo.Job
	req := apis.Request{
		Namespace:   job.Namespace,
		JobName:     job.Name,
		JobUid:      job.UID,
		TaskName:    action.Target.TaskName,
		PodName:     action.Target.PodName,
		PodUID:      action.Target.PodUID,
		PartitionID: action.Target.PartitionName,
		Event:       v1alpha1.PodFailedEvent,
		Action:      action.Action,
		Preempted:   action.Preempted,
		JobVersion:  job.Status.Version,
	}

	if delay != 0 {
		klog.V(3).Infof("Schedule restart <%v> on Job <%s/%s> after <%s>",
			action.Action, job.Namespace, job.Name, delay.String())
		cc.AddDelayActionForJob(req, &delayAction{
			jobKey:     jobcache.JobKeyByReq(&req),
			jobUID:     job.UID,
			jobVersion: job.Status.Version,
			event:      req.Event,
			preempted:  req.Preempted,
			taskName:   req.TaskName,
			podName:    req.PodName,
			podUID:     req.PodUID,
			partition:  req.PartitionID,
			action:     req.Action,
			delay:      delay,
		})
		return
	}

	klog.V(3).Infof("Schedule restart <%v> on Job <%s/%s>", action.Action, job.Namespace, job.Name)
	cc.enqueueJobRequest(req)
}
