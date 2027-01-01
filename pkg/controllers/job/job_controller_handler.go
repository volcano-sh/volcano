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
	"context"
	"fmt"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	"volcano.sh/apis/pkg/apis/helpers"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/controllers/apis"
	jobhelpers "volcano.sh/volcano/pkg/controllers/job/helpers"
	"volcano.sh/volcano/pkg/controllers/job/state"
)

func (cc *jobcontroller) addCommand(obj interface{}) {
	cmd, ok := obj.(*bus.Command)
	if !ok {
		klog.Errorf("obj is not Command")
		return
	}

	cc.commandQueue.Add(cmd)
}

func (cc *jobcontroller) addJob(obj interface{}) {
	job, ok := obj.(*batch.Job)
	if !ok {
		klog.Errorf("obj is not Job")
		return
	}

	req := apis.Request{
		Namespace: job.Namespace,
		JobName:   job.Name,
		JobUid:    job.UID,

		Event: bus.OutOfSyncEvent,
	}

	// TODO(k82cn): if failed to add job, the cache should be refresh
	if err := cc.cache.Add(job); err != nil {
		klog.Errorf("Failed to add job <%s/%s>: %v in cache",
			job.Namespace, job.Name, err)
	}
	key := jobhelpers.GetJobKeyByReq(&req)
	queue := cc.getWorkerQueue(key)
	queue.Add(req)
}

func (cc *jobcontroller) updateJob(oldObj, newObj interface{}) {
	newJob, ok := newObj.(*batch.Job)
	if !ok {
		klog.Errorf("newObj is not Job")
		return
	}

	oldJob, ok := oldObj.(*batch.Job)
	if !ok {
		klog.Errorf("oldJob is not Job")
		return
	}

	if oldJob.UID != newJob.UID {
		cc.deleteJob(oldJob)
		cc.addJob(newJob)
		return
	}

	// No need to update if ResourceVersion is not changed
	if newJob.ResourceVersion == oldJob.ResourceVersion {
		klog.V(6).Infof("No need to update because job is not modified.")
		return
	}

	if err := cc.cache.Update(newJob); err != nil {
		klog.Errorf("UpdateJob - Failed to update job <%s/%s>: %v in cache",
			newJob.Namespace, newJob.Name, err)
	}

	// NOTE: Since we only reconcile job based on Spec, we will ignore other attributes
	// For Job status, it's used internally and always been updated via our controller.
	if equality.Semantic.DeepEqual(newJob.Spec, oldJob.Spec) && newJob.Status.State.Phase == oldJob.Status.State.Phase {
		klog.V(6).Infof("Job update event is ignored since no update in 'Spec'.")
		return
	}

	req := apis.Request{
		Namespace: newJob.Namespace,
		JobName:   newJob.Name,
		JobUid:    newJob.UID,
		Event:     bus.OutOfSyncEvent,
	}
	key := jobhelpers.GetJobKeyByReq(&req)
	queue := cc.getWorkerQueue(key)
	queue.Add(req)
}

func (cc *jobcontroller) deleteJob(obj interface{}) {
	job, ok := obj.(*batch.Job)
	if !ok {
		// If we reached here it means the Job was deleted but its final state is unrecorded.
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("Couldn't get object from tombstone %#v", obj)
			return
		}
		job, ok = tombstone.Obj.(*batch.Job)
		if !ok {
			klog.Errorf("Tombstone contained object that is not a volcano Job: %#v", obj)
			return
		}
	}

	if err := cc.cache.Delete(job); err != nil {
		klog.Errorf("Failed to delete job <%s/%s>: %v in cache",
			job.Namespace, job.Name, err)
	}

	cc.cancelJobDelayActions(job.UID)

	// Delete job metrics
	state.DeleteJobMetrics(fmt.Sprintf("%s/%s", job.Namespace, job.Name), job.Spec.Queue)
}

func (cc *jobcontroller) addPod(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		klog.Errorf("Failed to convert %v to v1.Pod", obj)
		return
	}

	var jobUid types.UID
	// Filter out pods that are not created from volcano job
	if !isControlledBy(pod, helpers.JobKind) {
		return
	} else {
		jobUid = metav1.GetControllerOf(pod).UID
	}

	jobName, found := pod.Annotations[batch.JobNameKey]
	if !found {
		klog.Infof("Failed to find jobName of Pod <%s/%s>, skipping",
			pod.Namespace, pod.Name)
		return
	}

	version, found := pod.Annotations[batch.JobVersion]
	if !found {
		klog.Infof("Failed to find jobVersion of Pod <%s/%s>, skipping",
			pod.Namespace, pod.Name)
		return
	}

	dVersion, err := strconv.ParseInt(version, 10, 32)
	if err != nil {
		klog.Infof("Failed to convert jobVersion of Pod <%s/%s> into number, skipping",
			pod.Namespace, pod.Name)
		return
	}

	taskName, found := pod.Annotations[batch.TaskSpecKey]
	if !found {
		klog.Infof("Failed to find taskName of Pod <%s/%s>, skipping",
			pod.Namespace, pod.Name)
		return
	}

	if err := cc.cache.AddPod(pod); err != nil {
		klog.Errorf("Failed to add Pod <%s/%s>: %v to cache",
			pod.Namespace, pod.Name, err)
	}

	// A Pod can already be finished when it is first seen, for example after a
	// controller restart. Report its phase so its lifecycle policies still run.
	event := bus.PodPendingEvent
	var exitCode int32
	switch {
	case jobhelpers.IsOutOfSyncPod(pod):
		event = bus.OutOfSyncEvent
	case pod.Status.Phase == v1.PodFailed:
		event = bus.PodFailedEvent
		if len(pod.Status.ContainerStatuses) > 0 && pod.Status.ContainerStatuses[0].State.Terminated != nil {
			exitCode = pod.Status.ContainerStatuses[0].State.Terminated.ExitCode
		}
	case pod.Status.Phase == v1.PodSucceeded && cc.cache.TaskCompleted(jobUid, taskName):
		event = bus.TaskCompletedEvent
	}

	req := apis.Request{
		Namespace:   pod.Namespace,
		JobName:     jobName,
		JobUid:      jobUid,
		PodName:     pod.Name,
		PodUID:      pod.UID,
		TaskName:    taskName,
		PartitionID: apis.GetPartitionID(pod),
		Event:       event,
		ExitCode:    exitCode,
		JobVersion:  int32(dVersion),
	}

	cc.enqueueJobRequest(req)
}

func (cc *jobcontroller) updatePod(oldObj, newObj interface{}) {
	oldPod, ok := oldObj.(*v1.Pod)
	if !ok {
		klog.Errorf("Failed to convert %v to v1.Pod", oldObj)
		return
	}

	newPod, ok := newObj.(*v1.Pod)
	if !ok {
		klog.Errorf("Failed to convert %v to v1.Pod", newObj)
		return
	}

	replaced := oldPod.UID != newPod.UID
	if replaced {
		cc.deletePod(oldPod)
		// UpdatePod also inserts a newly observed instance. Continue below to
		// dispatch its actual phase, even when both instances have the same phase.
	}

	var jobUid types.UID
	// Filter out pods that are not created from volcano job
	if !isControlledBy(newPod, helpers.JobKind) {
		return
	} else {
		jobUid = metav1.GetControllerOf(newPod).UID
	}

	if !replaced && newPod.ResourceVersion == oldPod.ResourceVersion {
		return
	}

	taskName, found := newPod.Annotations[batch.TaskSpecKey]
	if !found {
		klog.Infof("Failed to find taskName of Pod <%s/%s>, skipping",
			newPod.Namespace, newPod.Name)
		return
	}

	jobName, found := newPod.Annotations[batch.JobNameKey]
	if !found {
		klog.Infof("Failed to find jobName of Pod <%s/%s>, skipping",
			newPod.Namespace, newPod.Name)
		return
	}

	version, found := newPod.Annotations[batch.JobVersion]
	if !found {
		klog.Infof("Failed to find jobVersion of Pod <%s/%s>, skipping",
			newPod.Namespace, newPod.Name)
		return
	}

	dVersion, err := strconv.ParseInt(version, 10, 32)
	if err != nil {
		klog.Infof("Failed to convert jobVersion of Pod into number <%s/%s>, skipping",
			newPod.Namespace, newPod.Name)
		return
	}

	if err := cc.cache.UpdatePod(newPod); err != nil {
		klog.Errorf("Failed to update Pod <%s/%s>: %v in cache",
			newPod.Namespace, newPod.Name, err)
	}

	event := bus.OutOfSyncEvent
	var exitCode int32

	switch newPod.Status.Phase {
	case v1.PodFailed:
		if replaced || oldPod.Status.Phase != v1.PodFailed {
			event = bus.PodFailedEvent
			// TODO: currently only one container pod is supported by volcano
			// Once multi containers pod is supported, update accordingly.
			if len(newPod.Status.ContainerStatuses) > 0 && newPod.Status.ContainerStatuses[0].State.Terminated != nil {
				exitCode = newPod.Status.ContainerStatuses[0].State.Terminated.ExitCode
			}
		}
	case v1.PodSucceeded:
		if (replaced || oldPod.Status.Phase != v1.PodSucceeded) &&
			cc.cache.TaskCompleted(jobUid, taskName) {
			event = bus.TaskCompletedEvent
		}
	case v1.PodRunning:
		if cc.cache.TaskFailed(jobUid, taskName) {
			event = bus.TaskFailedEvent
		}
		if replaced || oldPod.Status.Phase != v1.PodRunning {
			event = bus.PodRunningEvent
		}
	case v1.PodPending:
		if cc.cache.TaskFailed(jobUid, taskName) {
			event = bus.TaskFailedEvent
		}
		if replaced || oldPod.Status.Phase != v1.PodPending {
			event = bus.PodPendingEvent
		}
	}

	if jobhelpers.IsOutOfSyncPod(newPod) {
		event = bus.OutOfSyncEvent
	}

	req := apis.Request{
		Preempted:   event == bus.PodFailedEvent && isPodPreempted(newPod),
		Namespace:   newPod.Namespace,
		JobName:     jobName,
		JobUid:      jobUid,
		TaskName:    taskName,
		PodName:     newPod.Name,
		PodUID:      newPod.UID,
		PartitionID: apis.GetPartitionID(newPod),
		Event:       event,
		ExitCode:    exitCode,
		JobVersion:  int32(dVersion),
	}

	cc.enqueueJobRequest(req)
}

// A preempted pod may report Failed before the delete event arrives.
func isPodPreempted(pod *v1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.DisruptionTarget && condition.Status == v1.ConditionTrue &&
			condition.Reason == v1.PodReasonPreemptionByScheduler {
			return true
		}
	}
	return false
}

func (cc *jobcontroller) deletePod(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		// If we reached here it means the pod was deleted but its final state is unrecorded.
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("Couldn't get object from tombstone %#v", obj)
			return
		}
		pod, ok = tombstone.Obj.(*v1.Pod)
		if !ok {
			klog.Errorf("Tombstone contained object that is not a Pod: %#v", obj)
			return
		}
	}

	var jobUid types.UID
	// Filter out pods that are not created from volcano job
	if !isControlledBy(pod, helpers.JobKind) {
		return
	} else {
		jobUid = metav1.GetControllerOf(pod).UID
	}

	taskName, found := pod.Annotations[batch.TaskSpecKey]
	if !found {
		klog.Infof("Failed to find taskName of Pod <%s/%s>, skipping",
			pod.Namespace, pod.Name)
		return
	}

	jobName, found := pod.Annotations[batch.JobNameKey]
	if !found {
		klog.Infof("Failed to find jobName of Pod <%s/%s>, skipping",
			pod.Namespace, pod.Name)
		return
	}

	version, found := pod.Annotations[batch.JobVersion]
	if !found {
		klog.Infof("Failed to find jobVersion of Pod <%s/%s>, skipping",
			pod.Namespace, pod.Name)
		return
	}

	dVersion, err := strconv.ParseInt(version, 10, 32)
	if err != nil {
		klog.Infof("Failed to convert jobVersion of Pod <%s/%s> into number, skipping",
			pod.Namespace, pod.Name)
		return
	}

	event := bus.PodEvictedEvent
	if jobhelpers.IsOutOfSyncPod(pod) || !cc.cache.HasPod(pod) {
		event = bus.OutOfSyncEvent
	}

	req := apis.Request{
		Preempted:   event == bus.PodEvictedEvent && isPodPreempted(pod),
		Namespace:   pod.Namespace,
		JobName:     jobName,
		JobUid:      jobUid,
		TaskName:    taskName,
		PodName:     pod.Name,
		PodUID:      pod.UID,
		PartitionID: apis.GetPartitionID(pod),
		Event:       event,
		JobVersion:  int32(dVersion),
	}

	if err := cc.cache.DeletePod(pod); err != nil {
		klog.Errorf("Failed to delete Pod <%s/%s>: %v in cache",
			pod.Namespace, pod.Name, err)
	}

	cc.enqueueJobRequest(req)
}

func (cc *jobcontroller) recordJobEvent(req apis.Request, event batch.JobEvent, message string) {
	job, err := cc.cache.Get(req.JobUid)
	if err != nil {
		klog.Warningf("Failed to find job in cache when reporting job event <%s>: %v",
			req.JobUid, err)
		return
	}
	if !requestMatchesJob(req, job) {
		klog.Warningf("Ignoring event for <%v>: cached Job is <%s/%s> with UID <%s>", req, job.Namespace, job.Name, job.UID)
		return
	}
	cc.recorder.Event(job.Job, v1.EventTypeNormal, string(event), message)
}

func (cc *jobcontroller) handleCommands() {
	for cc.processNextCommand() {
	}
}

func (cc *jobcontroller) processNextCommand() bool {
	obj, shutdown := cc.commandQueue.Get()
	if shutdown {
		return false
	}
	cmd := obj.(*bus.Command)
	defer cc.commandQueue.Done(cmd)

	// Resolve legacy name-only commands once, before deleting the command.
	if cmd.TargetObject == nil {
		cc.commandQueue.Forget(cmd)
		return true
	}
	if cmd.TargetObject.UID == "" {
		job, err := cc.vcClient.BatchV1alpha1().Jobs(cmd.Namespace).Get(context.TODO(), cmd.TargetObject.Name, metav1.GetOptions{})
		if err != nil {
			cc.commandQueue.AddRateLimited(cmd)
			return true
		}
		cc.commandQueue.Forget(cmd)
		cmd = cmd.DeepCopy()
		cmd.TargetObject.UID = job.UID
	}

	if err := cc.vcClient.BusV1alpha1().Commands(cmd.Namespace).Delete(context.TODO(), cmd.Name, metav1.DeleteOptions{}); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("Failed to delete Command <%s/%s>.", cmd.Namespace, cmd.Name)
			cc.commandQueue.AddRateLimited(cmd)
		} else {
			cc.commandQueue.Forget(cmd)
		}
		return true
	}
	cc.commandQueue.Forget(cmd)
	req := apis.Request{
		Namespace: cmd.Namespace,
		JobName:   cmd.TargetObject.Name,
		JobUid:    cmd.TargetObject.UID,
		Event:     bus.CommandIssuedEvent,
		Action:    bus.Action(cmd.Action),
	}
	cc.recordJobEvent(req, batch.CommandIssued,
		fmt.Sprintf("Start to execute command %s, and clean it up to make sure executed not more than once.", cmd.Action))

	key := jobhelpers.GetJobKeyByReq(&req)
	queue := cc.getWorkerQueue(key)
	queue.Add(req)

	return true
}

func (cc *jobcontroller) updatePodGroup(oldObj, newObj interface{}) {
	oldPG, ok := oldObj.(*scheduling.PodGroup)
	if !ok {
		klog.Errorf("Failed to convert %v to PodGroup", newObj)
		return
	}

	newPG, ok := newObj.(*scheduling.PodGroup)
	if !ok {
		klog.Errorf("Failed to convert %v to PodGroup", newObj)
		return
	}

	owner := metav1.GetControllerOf(newPG)
	if owner == nil || owner.UID == "" || owner.Kind != helpers.JobKind.Kind || owner.APIVersion != helpers.JobKind.GroupVersion().String() {
		return
	}
	jobNameKey := owner.Name

	if newPG.Status.Phase != oldPG.Status.Phase {
		req := apis.Request{
			Namespace: newPG.Namespace,
			JobName:   jobNameKey,
			JobUid:    owner.UID,
		}
		switch newPG.Status.Phase {
		case scheduling.PodGroupUnknown:
			req.Event = bus.JobUnknownEvent
		}
		key := jobhelpers.GetJobKeyByReq(&req)
		queue := cc.getWorkerQueue(key)
		queue.Add(req)
	}
}

// TODO(k82cn): add handler for PodGroup unschedulable event.
