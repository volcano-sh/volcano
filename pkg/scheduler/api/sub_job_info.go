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

package api

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"volcano.sh/apis/pkg/apis/scheduling"
)

type SubJobID types.UID

type SubJobGID types.UID // All subgroups within a SubGroupPolicy have the same SubJobGID.

type SubJobInfo struct {
	GID SubJobGID
	UID SubJobID
	Job JobID

	MinAvailable int32
	Priority     int32 // determined by the highest priority task in the subJob
	MatchIndex   int   // the first label value match to the pods in the subJob

	Tasks           map[TaskID]*TaskInfo
	TaskStatusIndex map[TaskStatus]TasksMap
	taskPriorities  map[int32]sets.Set[TaskID]

	AllocatedHyperNode string
	// NominatedHyperNode is the hyperNode chosen by gangpreempt/gangreclaim
	// for this subJob. allocate honors it via a per-subJob fast path and
	// clears it on commit. Held in the in-memory SchedulerCache; not persisted
	// across restarts.
	NominatedHyperNode string
	// NominatedAt is the first commit time of the current gang nomination.
	NominatedAt time.Time

	NetworkTopology *scheduling.NetworkTopologySpec
}

func NewSubJobInfo(gid SubJobGID, uid SubJobID, job JobID, policy *scheduling.SubGroupPolicySpec, matchValues []string) *SubJobInfo {
	sji := &SubJobInfo{
		GID:             gid,
		UID:             uid,
		Job:             job,
		MinAvailable:    1,
		Tasks:           make(map[TaskID]*TaskInfo),
		TaskStatusIndex: make(map[TaskStatus]TasksMap),
		taskPriorities:  make(map[int32]sets.Set[TaskID]),
	}
	if policy != nil {
		if policy.SubGroupSize != nil {
			sji.MinAvailable = *policy.SubGroupSize
		}
		if policy.NetworkTopology != nil {
			sji.NetworkTopology = policy.NetworkTopology.DeepCopy()
		}
	}
	if len(matchValues) > 0 {
		if v, err := strconv.Atoi(matchValues[0]); err == nil {
			sji.MatchIndex = v
		}
	}
	return sji
}

// IsHardTopologyMode return whether the subJob's network topology mode is hard and also return the highest allowed tier
func (sji *SubJobInfo) IsHardTopologyMode() (bool, int) {
	if sji.NetworkTopology == nil || sji.NetworkTopology.HighestTierAllowed == nil {
		return false, 0
	}

	return sji.NetworkTopology.Mode == scheduling.HardNetworkTopologyMode, *sji.NetworkTopology.HighestTierAllowed
}

// IsSoftTopologyMode returns whether the subJob has configured network topologies with soft mode.
func (sji *SubJobInfo) IsSoftTopologyMode() bool {
	if sji.NetworkTopology == nil {
		return false
	}
	return sji.NetworkTopology.Mode == scheduling.SoftNetworkTopologyMode
}

// WithNetworkTopology returns whether the subJob has configured network topologies
func (sji *SubJobInfo) WithNetworkTopology() bool {
	return sji.NetworkTopology != nil
}

// ConvertToHardTopology converts soft topology mode to hard mode with the given maxTier.
// This allows soft-mode SubJobs to reuse the hard mode scheduling path with no HyperNode filtering,
// since all real HyperNode tiers are less than maxTier (ClusterTopHyperNode tier).
func (sji *SubJobInfo) ConvertToHardTopology(maxTier int) {
	if sji.NetworkTopology == nil || sji.NetworkTopology.Mode != scheduling.SoftNetworkTopologyMode {
		return
	}
	sji.NetworkTopology.Mode = scheduling.HardNetworkTopologyMode
	sji.NetworkTopology.HighestTierAllowed = &maxTier
	sji.NetworkTopology.HighestTierName = ""
}

func (sji *SubJobInfo) addTask(ti *TaskInfo) {
	sji.Tasks[ti.UID] = ti

	if _, found := sji.TaskStatusIndex[ti.Status]; !found {
		sji.TaskStatusIndex[ti.Status] = TasksMap{}
	}
	sji.TaskStatusIndex[ti.Status][ti.UID] = ti

	if _, found := sji.taskPriorities[ti.Priority]; !found {
		sji.taskPriorities[ti.Priority] = sets.New[TaskID]()
	}
	sji.taskPriorities[ti.Priority].Insert(ti.UID)
	if ti.Priority > sji.Priority {
		sji.Priority = ti.Priority
	}
}

func (sji *SubJobInfo) deleteTask(ti *TaskInfo) {
	delete(sji.Tasks, ti.UID)

	if tasks, found := sji.TaskStatusIndex[ti.Status]; found {
		delete(tasks, ti.UID)
		if len(tasks) == 0 {
			delete(sji.TaskStatusIndex, ti.Status)
		}
	}

	if tasks, found := sji.taskPriorities[ti.Priority]; found {
		delete(tasks, ti.UID)
		if len(tasks) == 0 {
			delete(sji.taskPriorities, ti.Priority)
			if ti.Priority > sji.Priority {
				sji.Priority = sji.getTaskHighestPriority()
			}
		}
	}
}

func (sji *SubJobInfo) getTaskHighestPriority() int32 {
	var highestPriority int32
	for priority := range sji.taskPriorities {
		if priority > highestPriority {
			highestPriority = priority
		}
	}
	return highestPriority
}

// getSubJobMatchValues determines the match values for a subjob based on the pod's labels and the sub-group policy.
// It first checks if the pod matches the policy's label selector. If not, returns nil.
// Then, it collects values from the pod's labels corresponding to the policy's MatchLabelKeys.
// If any key is missing or has an empty value, returns nil.
// If no MatchLabelKeys are configured, returns an empty slice, and all matching pods share one subjob of the policy.
func getSubJobMatchValues(policy scheduling.SubGroupPolicySpec, pod *v1.Pod) []string {
	// Check if the pod matches the label selector specified in the policy
	if policy.LabelSelector != nil {
		selector, err := metav1.LabelSelectorAsSelector(policy.LabelSelector)
		if err != nil {
			klog.Errorf("Failed to convert label selector %v: %v", policy.LabelSelector, err)
			return nil
		}

		podLabels := labels.Set(pod.Labels)
		if !selector.Matches(podLabels) {
			klog.V(4).Infof("Pod %s/%s labels %v do not match selector %q", pod.Namespace, pod.Name, podLabels, selector.String())
			return nil
		}
		klog.V(4).Infof("Pod %s/%s labels %v match selector %q", pod.Namespace, pod.Name, podLabels, selector.String())
	}

	matchValues := make([]string, 0, len(policy.MatchLabelKeys))
	// Collect match values from pod labels based on policy's MatchLabelKeys
	if len(policy.MatchLabelKeys) > 0 {
		if pod.Labels == nil {
			klog.V(4).Infof("Pod %s/%s has no labels, cannot match MatchLabelKeys %v", pod.Namespace, pod.Name, policy.MatchLabelKeys)
			return nil
		}

		for _, key := range policy.MatchLabelKeys {
			value, ok := pod.Labels[key]
			if !ok || value == "" {
				klog.V(4).Infof("Pod %s/%s missing or empty label value for key %q, cannot match", pod.Namespace, pod.Name, key)
				return nil
			}
			matchValues = append(matchValues, value)
		}

		klog.V(4).Infof("Pod %s/%s matched MatchLabelKeys %v with values %v", pod.Namespace, pod.Name, policy.MatchLabelKeys, matchValues)
		return matchValues
	}

	// Log when no MatchLabelKeys are configured, so the pod uses the single subjob of the policy
	klog.V(4).Infof("No MatchLabelKeys configured for policy %q, pod %s/%s uses the single subjob of the policy", policy.Name, pod.Namespace, pod.Name)
	return matchValues
}

func getSubJobGID(job JobID, policy string) SubJobGID {
	return SubJobGID(fmt.Sprintf("%s/%s", job, policy))
}

func getSubJobID(job JobID, policy string, matchValues []string) SubJobID {
	id := strings.Join(matchValues, "-")
	if len(id) > 128 {
		hasher := fnv.New32a()
		_, _ = hasher.Write([]byte(id))
		id = rand.SafeEncodeString(fmt.Sprint(hasher.Sum32())) // todo handle collision
	}
	return SubJobID(fmt.Sprintf("%s/%s-%s", job, policy, id))
}

func (sji *SubJobInfo) IsReady() bool {
	return sji.ReadyTaskNum()+sji.PendingBestEffortTaskNum() >= sji.MinAvailable
}

func (sji *SubJobInfo) IsPipelined() bool {
	return sji.WaitingTaskNum()+sji.ReadyTaskNum()+sji.PendingBestEffortTaskNum() >= sji.MinAvailable
}

// ReadyTaskNum returns the number of tasks that are ready or that is best-effort.
func (sji *SubJobInfo) ReadyTaskNum() int32 {
	occupied := 0
	occupied += len(sji.TaskStatusIndex[Bound])
	occupied += len(sji.TaskStatusIndex[Binding])
	occupied += len(sji.TaskStatusIndex[Running])
	occupied += len(sji.TaskStatusIndex[Allocated])
	occupied += len(sji.TaskStatusIndex[Succeeded])

	return int32(occupied)
}

// PendingBestEffortTaskNum counts pending tasks without scheduling requests.
// These tasks can count toward sub-job readiness without allocation; DRA-only tasks cannot.
func (sji *SubJobInfo) PendingBestEffortTaskNum() int32 {
	count := 0
	for _, task := range sji.TaskStatusIndex[Pending] {
		if !task.IsPolicySyncBlocked() && !task.HasSchedulingResourceRequests() {
			count++
		}
	}
	return int32(count)
}

// WaitingTaskNum returns the number of tasks that are pipelined.
func (sji *SubJobInfo) WaitingTaskNum() int32 {
	return int32(len(sji.TaskStatusIndex[Pipelined]))
}

func (sji *SubJobInfo) AllocatedTaskNum() int32 {
	count := 0
	for status, tasks := range sji.TaskStatusIndex {
		if AllocatedStatus(status) {
			count += len(tasks)
		}
	}
	return int32(count)
}

// ClearNomination drops the gang placement hint without changing resource accounting.
func (sji *SubJobInfo) ClearNomination() {
	sji.NominatedHyperNode = ""
	sji.NominatedAt = time.Time{}
}

func (sji *SubJobInfo) CloneStatusFrom(source *SubJobInfo) {
	sji.AllocatedHyperNode = source.AllocatedHyperNode
	sji.NominatedHyperNode = source.NominatedHyperNode
	sji.NominatedAt = source.NominatedAt
}

// GetMinResources returns a conservative lower bound for the pending resources
// needed to reach MinAvailable. Each dimension sums the smallest remaining
// requests independently: heterogeneous tasks must not cause a false rejection
// merely because a different feasible subset could meet the gang minimum.
// Actual placement and gang checks remain authoritative.
func (sji *SubJobInfo) GetMinResources() *Resource {
	needed := int(sji.MinAvailable - sji.ReadyTaskNum() - sji.WaitingTaskNum() - sji.PendingBestEffortTaskNum())
	result := EmptyResource()
	if needed <= 0 {
		return result
	}
	requests := make([]*Resource, 0, len(sji.TaskStatusIndex[Pending]))
	names := sets.New[v1.ResourceName](v1.ResourceCPU, v1.ResourceMemory)
	for _, task := range sji.TaskStatusIndex[Pending] {
		if task.IsPolicySyncBlocked() || !task.HasSchedulingResourceRequests() {
			continue
		}
		requests = append(requests, task.InitResreq)
		for name := range task.InitResreq.ScalarResources {
			names.Insert(name)
		}
	}
	needed = min(needed, len(requests))
	values := make([]float64, len(requests))
	for name := range names {
		for i, request := range requests {
			values[i] = request.Get(name)
		}
		sort.Float64s(values)
		var total float64
		for _, value := range values[:needed] {
			total += value
		}
		switch name {
		case v1.ResourceCPU:
			result.MilliCPU = total
		case v1.ResourceMemory:
			result.Memory = total
		default:
			result.SetScalar(name, total)
		}
	}
	return result
}
