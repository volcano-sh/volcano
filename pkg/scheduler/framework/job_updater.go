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
	"context"
	"math/rand"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/api"
)

// TimeJitterAfter means: new after old + duration + jitter
func TimeJitterAfter(new, old time.Time, duration, maxJitter time.Duration) bool {
	var jitter int64
	if maxJitter > 0 {
		jitter = rand.Int63n(int64(maxJitter))
	}
	return new.After(old.Add(duration + time.Duration(jitter)))
}

type JobUpdater struct {
	ssn      *Session
	jobQueue []*api.JobInfo
}

func NewJobUpdater(ssn *Session) *JobUpdater {
	queue := make([]*api.JobInfo, 0, len(ssn.Jobs))
	for _, job := range ssn.Jobs {
		queue = append(queue, job)
	}

	ju := &JobUpdater{
		ssn:      ssn,
		jobQueue: queue,
	}
	return ju
}

func (ju *JobUpdater) UpdateAll() {
	workqueue.ParallelizeUntil(context.TODO(), options.GetJobUpdaterWorkerNum(), len(ju.jobQueue), ju.updateJob)
}

func isPodGroupConditionsUpdated(newCondition, oldCondition []scheduling.PodGroupCondition) bool {
	if len(newCondition) != len(oldCondition) {
		return true
	}

	for index, newCond := range newCondition {
		oldCond := oldCondition[index]

		newTime := newCond.LastTransitionTime
		oldTime := oldCond.LastTransitionTime

		// if newCond is not new enough, we treat it the same as the old one
		newCond.LastTransitionTime = oldTime

		// comparing should ignore the TransitionID
		newTransitionID := newCond.TransitionID
		newCond.TransitionID = oldCond.TransitionID

		shouldUpdate := !equality.Semantic.DeepEqual(&newCond, &oldCond)

		newCond.LastTransitionTime = newTime
		newCond.TransitionID = newTransitionID
		if shouldUpdate {
			return true
		}
	}

	return false
}

func isPodGroupStatusUpdated(newStatus, oldStatus scheduling.PodGroupStatus) bool {
	newCondition := newStatus.Conditions
	newStatus.Conditions = nil
	oldCondition := oldStatus.Conditions
	oldStatus.Conditions = nil

	return !equality.Semantic.DeepEqual(newStatus, oldStatus) || isPodGroupConditionsUpdated(newCondition, oldCondition)
}

func (ju *JobUpdater) isJobAllocatedHyperNodeChanged(job *api.JobInfo) bool {
	oldHyperNode := ju.ssn.PodGroupOldState.Annotations[job.UID][api.JobAllocatedHyperNode]
	return oldHyperNode != job.PodGroup.GetAnnotations()[api.JobAllocatedHyperNode]
}

// syncAllocatedHyperNodeAnnotation serializes the in-memory placement so the
// cache writeback persists allocation and scale-in changes across sessions.
func syncAllocatedHyperNodeAnnotation(job *api.JobInfo) {
	if job.PodGroup == nil {
		return
	}
	annotations := job.PodGroup.GetAnnotations()
	current := ""
	if annotations != nil {
		current = annotations[api.JobAllocatedHyperNode]
	}
	if current == job.AllocatedHyperNode {
		return
	}
	if job.AllocatedHyperNode == "" {
		if annotations != nil {
			delete(annotations, api.JobAllocatedHyperNode)
		}
		return
	}
	if annotations == nil {
		annotations = map[string]string{}
		job.PodGroup.SetAnnotations(annotations)
	}
	annotations[api.JobAllocatedHyperNode] = job.AllocatedHyperNode
}

// updateJob update specified job
func (ju *JobUpdater) updateJob(index int) {
	job := ju.jobQueue[index]
	ssn := ju.ssn

	job.PodGroup.Status = jobStatus(ssn, job)
	syncAllocatedHyperNodeAnnotation(job)
	oldStatus, found := ssn.PodGroupOldState.Status[job.UID]
	updatePGStatus := !found || isPodGroupStatusUpdated(job.PodGroup.Status, oldStatus)
	updatePGAnnotations := ju.isJobAllocatedHyperNodeChanged(job)
	updateJobInfo := ssn.DirtyJobs.Has(job.UID)
	if _, err := ssn.cache.UpdateJobStatus(job, updatePGStatus, updatePGAnnotations, updateJobInfo); err != nil {
		klog.Errorf("Failed to update job <%s/%s>: %v",
			job.Namespace, job.Name, err)
	}
}

type inqueueFlushItem struct {
	jobUID api.JobID
	pg     *api.PodGroup
	status scheduling.PodGroupStatus
}

type inqueueFlushResult struct {
	jobUID        api.JobID
	updatedPG     *api.PodGroup
	flushedStatus scheduling.PodGroupStatus
	succeeded     bool
}

// FlushInqueuePodGroupsAsync asynchronously flushes the Inqueue status of newly
// enqueued PodGroups to the apiserver without blocking the scheduling session.
// Each PodGroup is cloned synchronously before spawning background workers so
// subsequent actions in the session can safely mutate job.PodGroup without races.
// CloseSession waits for completion and reconciles ResourceVersion and
// PodGroupOldState before running JobUpdater.UpdateAll.
func (ssn *Session) FlushInqueuePodGroupsAsync(jobs []*api.JobInfo) {
	if ssn == nil || ssn.cache == nil || len(jobs) == 0 {
		return
	}

	items := make([]inqueueFlushItem, 0, len(jobs))
	for _, job := range jobs {
		if job == nil || job.PodGroup == nil {
			continue
		}
		pgClone := job.PodGroup.Clone()
		items = append(items, inqueueFlushItem{
			jobUID: job.UID,
			pg:     pgClone,
			status: *pgClone.Status.DeepCopy(),
		})
	}
	if len(items) == 0 {
		return
	}

	workers := options.GetJobUpdaterWorkerNum()
	if workers <= 0 {
		workers = 1
	}

	ssn.inqueueFlushWg.Add(1)
	go func() {
		defer ssn.inqueueFlushWg.Done()

		results := make([]inqueueFlushResult, len(items))
		workqueue.ParallelizeUntil(context.TODO(), workers, len(items), func(index int) {
			item := items[index]
			updatedPG, err := ssn.cache.UpdatePodGroupStatus(item.pg)
			if err != nil {
				klog.Errorf("Failed to asynchronously flush PodGroup <%s/%s> status to Inqueue: %v",
					item.pg.Namespace, item.pg.Name, err)
				return
			}
			results[index] = inqueueFlushResult{
				jobUID:        item.jobUID,
				updatedPG:     updatedPG,
				flushedStatus: item.status,
				succeeded:     true,
			}
		})

		ssn.inqueueFlushMu.Lock()
		ssn.inqueueFlushResults = append(ssn.inqueueFlushResults, results...)
		ssn.inqueueFlushMu.Unlock()
	}()
}

// waitForInqueueFlush waits for any in-flight async Inqueue PodGroup flushes
// from this session to complete, then updates PodGroupOldState and
// ResourceVersion so JobUpdater avoids redundant updates and 409 conflicts.
func (ssn *Session) waitForInqueueFlush() {
	if ssn == nil {
		return
	}
	ssn.inqueueFlushWg.Wait()

	ssn.inqueueFlushMu.Lock()
	results := ssn.inqueueFlushResults
	ssn.inqueueFlushResults = nil
	ssn.inqueueFlushMu.Unlock()

	for _, res := range results {
		if !res.succeeded {
			continue
		}
		if ssn.PodGroupOldState != nil && ssn.PodGroupOldState.Status != nil {
			ssn.PodGroupOldState.Status[res.jobUID] = res.flushedStatus
		}
		if job, ok := ssn.Jobs[res.jobUID]; ok && job != nil && job.PodGroup != nil &&
			res.updatedPG != nil && res.updatedPG.ResourceVersion != "" {
			job.PodGroup.ResourceVersion = res.updatedPG.ResourceVersion
		}
	}
}
