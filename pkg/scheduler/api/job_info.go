/*
Copyright 2017 The Kubernetes Authors.
Copyright 2017-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Added support for task roles and per-role minimum availability in gang scheduling
- Enhanced job lifecycle management with comprehensive status tracking
- Added resource topology awareness and NUMA support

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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/utils/ptr"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcanofeatures "volcano.sh/volcano/pkg/features"
)

type subJobCondition func(*SubJobInfo) bool

// DisruptionBudget define job min pod available and max pod unavailable value
type DisruptionBudget struct {
	MinAvailable   string
	MaxUnavailable string
}

// NewDisruptionBudget create disruption budget for job
func NewDisruptionBudget(minAvailable, maxUnavailable string) *DisruptionBudget {
	disruptionBudget := &DisruptionBudget{
		MinAvailable:   minAvailable,
		MaxUnavailable: maxUnavailable,
	}
	return disruptionBudget
}

// Clone return a clone of DisruptionBudget
func (db *DisruptionBudget) Clone() *DisruptionBudget {
	return &DisruptionBudget{
		MinAvailable:   db.MinAvailable,
		MaxUnavailable: db.MaxUnavailable,
	}
}

// JobWaitingTime is maximum waiting time that a job could stay Pending in service level agreement
// when job waits longer than waiting time, it should enqueue at once, and cluster should reserve resources for it
const JobWaitingTime = "sla-waiting-time"

// TaskID is UID type for Task
type TaskID types.UID

// TransactionContext holds all the fields that needed by scheduling transaction
type TransactionContext struct {
	NodeName         string
	EvictionOccurred bool
	// PreserveNomination keeps a planned node across sessions even when this
	// transaction reuses releasing resources without evicting additional tasks.
	PreserveNomination    bool
	JobAllocatedHyperNode string
	Status                TaskStatus
}

// NominatedNodeName returns the planned node while a task waits for allocation.
// A pipelined task needs a nomination after an eviction, or when its plan reuses
// resources released by an earlier eviction without evicting additional tasks.
func (tc TransactionContext) NominatedNodeName() string {
	if tc.Status == Pipelined && (tc.EvictionOccurred || tc.PreserveNomination) {
		return tc.NodeName
	}
	return ""
}

// Clone returns a clone of TransactionContext
func (ctx *TransactionContext) Clone() *TransactionContext {
	if ctx == nil {
		return nil
	}
	clone := *ctx
	return &clone
}

type TopologyInfo struct {
	Policy string
	ResMap map[int]v1.ResourceList // key: numa ID
}

func (info *TopologyInfo) Clone() *TopologyInfo {
	copyInfo := &TopologyInfo{
		Policy: info.Policy,
		ResMap: make(map[int]v1.ResourceList),
	}

	for numaID, resList := range info.ResMap {
		copyInfo.ResMap[numaID] = resList.DeepCopy()
	}

	return copyInfo
}

// TaskInfo will have all infos about the task
type TaskInfo struct {
	UID TaskID
	Job JobID

	Name      string
	Namespace string
	TaskRole  string // value of "volcano.sh/task-spec"

	// Resreq is the resource that used when task running.
	Resreq *Resource
	// InitResreq is the resource that used to launch a task.
	InitResreq *Resource
	// DRAResreq aggregates DRA resource requests per DeviceClass
	DRAResreq map[string]*DRAResource
	// ResourceClaimKeys lists namespaced ResourceClaims referenced by this task.
	ResourceClaimKeys []string
	// ResourceClaimDRAResreq stores per-claim DRA resources for shared-claim deduplication.
	ResourceClaimDRAResreq map[string]map[string]*DRAResource

	TransactionContext
	// LastTransaction holds the context of last scheduling transaction
	LastTransaction *TransactionContext

	Priority    int32
	VolumeReady bool
	Preemptable bool
	// BestEffort is true when the task has no ordinary resource requests or DRA claims.
	// DRA-only Pods may have Kubernetes BestEffort QoS, but this field is false
	// because they still need device allocation and gang checks.
	BestEffort                  bool
	HasRestartableInitContainer bool
	SchGated                    bool
	// PolicySyncBlocked is true while the task requires a PodGroup policy
	// revision that is not yet available in the scheduler session.
	PolicySyncBlocked bool

	// RevocableZone supports setting volcano.sh/revocable-zone annotation or label for pod/podgroup
	// we only support empty value or * value for this version and we will support specify revocable zone name for future releases
	// empty value means workload can not use revocable node
	// * value means workload can use all the revocable node for during node active revocable time.
	RevocableZone string

	NumaInfo *TopologyInfo
	Pod      *v1.Pod
	// ExpiredNominatedNode identifies the stale hint until its status clear succeeds.
	// A new nomination takes precedence over a pending clear.
	ExpiredNominatedNode string

	// PodAnnotations is the scheduler-owned annotation set that will be submitted
	// with the Pod bind request.
	//
	// TaskInfo intentionally keeps Pod as a shared informer object instead of
	// deep-copying the whole Pod during scheduler snapshots. Mutating
	// Pod.Annotations from scheduling callbacks can race with informer event
	// handling because the underlying map may still be shared with the cache.
	// PodAnnotations is initialized from a cloned Pod.Annotations map and is the
	// only mutable annotation state that scheduling plugins should use.
	//
	// This map is owned by one scheduling session. Plugins may merge final
	// annotations after a node has been selected, such as in AllocateFunc, or
	// immediately before the bind request is enqueued. Predicate callbacks that
	// evaluate candidate nodes in parallel must not write to this map.
	PodAnnotations map[string]string

	// CustomBindErrHandler is a custom callback func called when task bind err.
	CustomBindErrHandler func() error `json:"-"`
	// CustomBindErrHandlerSucceeded indicates whether CustomBindErrHandler is executed successfully.
	CustomBindErrHandlerSucceeded bool
}

func getJobID(pod *v1.Pod) JobID {
	if gn, found := pod.Annotations[v1beta1.KubeGroupNameAnnotationKey]; found && len(gn) != 0 {
		// Make sure Pod and PodGroup belong to the same namespace.
		jobID := fmt.Sprintf("%s/%s", pod.Namespace, gn)
		return JobID(jobID)
	}

	return ""
}

func getTaskRole(pod *v1.Pod) string {
	if pod == nil {
		return ""
	}
	if ts, found := pod.Annotations[batch.TaskSpecKey]; found && len(ts) != 0 {
		return ts
	}
	// keep searching pod labels, as it is also added in labels in job controller
	if ts, found := pod.Labels[batch.TaskSpecKey]; found && len(ts) != 0 {
		return ts
	}

	return ""
}

const TaskPriorityAnnotation = "volcano.sh/task-priority"

// NewTaskInfo creates new taskInfo object for a Pod
func NewTaskInfo(pod *v1.Pod) *TaskInfo {
	initResReq := GetPodResourceRequest(pod)
	resReq := initResReq
	preemptable := GetPodPreemptable(pod)
	revocableZone := GetPodRevocableZone(pod)
	topologyInfo := GetPodTopologyInfo(pod)
	role := getTaskRole(pod)
	hasRestartableInitContainer := hasRestartableInitContainer(pod)
	// initialize pod scheduling gates info here since it will not change in a scheduling cycle
	schGated := calSchedulingGated(pod)
	jobID := getJobID(pod)

	ti := &TaskInfo{
		UID:                         TaskID(pod.UID),
		Job:                         jobID,
		Name:                        pod.Name,
		Namespace:                   pod.Namespace,
		TaskRole:                    role,
		Priority:                    1,
		Pod:                         pod,
		PodAnnotations:              maps.Clone(pod.Annotations),
		Resreq:                      resReq,
		InitResreq:                  initResReq,
		Preemptable:                 preemptable,
		HasRestartableInitContainer: hasRestartableInitContainer,
		RevocableZone:               revocableZone,
		NumaInfo:                    topologyInfo,
		SchGated:                    schGated,
		TransactionContext: TransactionContext{
			NodeName: pod.Spec.NodeName,
			Status:   GetTaskStatus(pod),
		},
	}

	ti.UpdateSchedulingBestEffort()

	if pod.Spec.Priority != nil {
		ti.Priority = *pod.Spec.Priority
	}

	if taskPriority, ok := pod.Annotations[TaskPriorityAnnotation]; ok {
		if priority, err := strconv.ParseInt(taskPriority, 10, 32); err == nil {
			ti.Priority = int32(priority)
		}
	}

	return ti
}

// HasInitResourceRequests checks InitResreq for ordinary requests, including CPU,
// memory and extended resources. DRA claims are not included, so DRA-only tasks return false.
func (ti *TaskInfo) HasInitResourceRequests() bool {
	return !ti.InitResreq.IsEmpty()
}

// HasSchedulingResourceRequests checks for ordinary requests, DRA claims or persistent volumes
// that need allocation. Persistent volumes count because attach limits (NodeVolumeLimits) make
// them node-constrained, so a PVC-only pod is not best-effort and can preempt like any other pod.
// Pending tasks with any of these cannot count toward gang readiness before allocation.
func (ti *TaskInfo) HasSchedulingResourceRequests() bool {
	if ti.HasInitResourceRequests() {
		return true
	}
	if ti.Pod == nil {
		return false
	}
	return len(ti.Pod.Spec.ResourceClaims) > 0 || usesPersistentVolumes(ti.Pod)
}

// usesPersistentVolumes reports whether the pod mounts a PVC or a generic ephemeral volume,
// the volume kinds counted against a node's CSI attach limit.
func usesPersistentVolumes(pod *v1.Pod) bool {
	for _, vol := range pod.Spec.Volumes {
		if vol.PersistentVolumeClaim != nil || vol.Ephemeral != nil {
			return true
		}
	}
	return false
}

// UpdateSchedulingBestEffort refreshes BestEffort after resource requests change.
func (ti *TaskInfo) UpdateSchedulingBestEffort() {
	ti.BestEffort = !ti.HasSchedulingResourceRequests()
}

// GetTransactionContext get transaction context of a task
func (ti *TaskInfo) GetTransactionContext() TransactionContext {
	return ti.TransactionContext
}

// GenerateLastTxContext generate and set context of last transaction for a task
func (ti *TaskInfo) GenerateLastTxContext() {
	ctx := ti.GetTransactionContext()
	ti.LastTransaction = &ctx
}

// ClearLastTxContext clear context of last transaction for a task
func (ti *TaskInfo) ClearLastTxContext() {
	ti.LastTransaction = nil
}

// Return if the pod of a task is scheduling gated by checking if length of sch gates is zero
// When the Pod is not yet created or sch gates field not set, return false
func calSchedulingGated(pod *v1.Pod) bool {
	// Volcano's policy synchronization gate is interpreted by Volcano even
	// when Kubernetes PodSchedulingReadiness is disabled. It is a workload
	// contract used to prevent stale policy decisions from being scheduled.
	if utilfeature.DefaultFeatureGate.Enabled(volcanofeatures.PodGroupPolicySync) && pod != nil {
		for _, gate := range pod.Spec.SchedulingGates {
			if gate.Name == v1beta1.PodGroupPolicySyncGateKey {
				return true
			}
		}
	}
	// Only enable if features.PodSchedulingReadiness feature gate is enabled
	if utilfeature.DefaultFeatureGate.Enabled(features.PodSchedulingReadiness) {
		return pod != nil && pod.Spec.SchedulingGates != nil && len(pod.Spec.SchedulingGates) != 0
	}
	return false
}

func (ti *TaskInfo) MergePodAnnotations(annotations map[string]string) {
	if ti == nil || len(annotations) == 0 {
		return
	}
	if ti.PodAnnotations == nil {
		ti.PodAnnotations = map[string]string{}
	}
	maps.Copy(ti.PodAnnotations, annotations)
}

func (ti *TaskInfo) DeletePodAnnotations(keys ...string) {
	if ti == nil || ti.PodAnnotations == nil || len(keys) == 0 {
		return
	}
	for _, key := range keys {
		delete(ti.PodAnnotations, key)
	}
}

func (ti *TaskInfo) SetPodResourceDecision() error {
	if ti.NumaInfo == nil || len(ti.NumaInfo.ResMap) == 0 {
		return nil
	}

	klog.V(4).Infof("%v/%v resource decision: %v", ti.Namespace, ti.Name, ti.NumaInfo.ResMap)
	decision := PodResourceDecision{
		NUMAResources: ti.NumaInfo.ResMap,
	}

	layout, err := json.Marshal(&decision)
	if err != nil {
		return err
	}

	ti.MergePodAnnotations(map[string]string{topologyDecisionAnnotation: string(layout)})
	return nil
}

func (ti *TaskInfo) UnsetPodResourceDecision() {
	ti.DeletePodAnnotations(topologyDecisionAnnotation)
}

// Clone is used for cloning a task
func (ti *TaskInfo) Clone() *TaskInfo {
	res := &TaskInfo{
		UID:                         ti.UID,
		Job:                         ti.Job,
		Name:                        ti.Name,
		Namespace:                   ti.Namespace,
		TaskRole:                    ti.TaskRole,
		Priority:                    ti.Priority,
		Pod:                         ti.Pod,
		PodAnnotations:              maps.Clone(ti.PodAnnotations),
		Resreq:                      ti.Resreq.Clone(),
		InitResreq:                  ti.InitResreq.Clone(),
		VolumeReady:                 ti.VolumeReady,
		Preemptable:                 ti.Preemptable,
		BestEffort:                  ti.BestEffort,
		HasRestartableInitContainer: ti.HasRestartableInitContainer,
		RevocableZone:               ti.RevocableZone,
		NumaInfo:                    ti.NumaInfo.Clone(),
		SchGated:                    ti.SchGated,
		PolicySyncBlocked:           ti.PolicySyncBlocked,
		TransactionContext: TransactionContext{
			NodeName:           ti.NodeName,
			Status:             ti.Status,
			PreserveNomination: ti.PreserveNomination,
		},
		LastTransaction: ti.LastTransaction.Clone(),
	}

	// A failed status update leaves the informer Pod untouched. Hide only
	// the expired hint from the next scheduling session and retry the clear.
	if ti.ExpiredNominatedNode != "" && ti.Pod != nil {
		switch ti.Pod.Status.NominatedNodeName {
		case ti.ExpiredNominatedNode:
			res.Pod = ti.Pod.DeepCopy()
			res.Pod.Status.NominatedNodeName = ""
			res.ExpiredNominatedNode = ti.ExpiredNominatedNode
		case "":
			res.ExpiredNominatedNode = ti.ExpiredNominatedNode
		}
	}
	if ti.DRAResreq != nil {
		res.DRAResreq = make(map[string]*DRAResource, len(ti.DRAResreq))
		for k, v := range ti.DRAResreq {
			res.DRAResreq[k] = v.Clone()
		}
	}
	if len(ti.ResourceClaimKeys) > 0 {
		res.ResourceClaimKeys = append([]string(nil), ti.ResourceClaimKeys...)
	}
	if ti.ResourceClaimDRAResreq != nil {
		res.ResourceClaimDRAResreq = cloneResourceClaimDRAResreq(ti.ResourceClaimDRAResreq)
	}
	return res
}

// hasRestartableInitContainer returns whether pod has restartable container.
func hasRestartableInitContainer(pod *v1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == v1.ContainerRestartPolicyAlways {
			return true
		}
	}
	return false
}

// String returns the taskInfo details in a string
func (ti TaskInfo) String() string {
	res := fmt.Sprintf("Task (%v:%v/%v): taskSpec %s, job %v, nodeName %v, status %v, pri %v, "+
		"resreq %v, preemptable %v, revocableZone %v",
		ti.UID, ti.Namespace, ti.Name, ti.TaskRole, ti.Job, ti.NodeName, ti.Status, ti.Priority,
		ti.Resreq, ti.Preemptable, ti.RevocableZone)

	if ti.NumaInfo != nil {
		res += fmt.Sprintf(", numaInfo %v", *ti.NumaInfo)
	}

	return res
}

// JobID is the type of JobInfo's ID.
type JobID types.UID

type TasksMap map[TaskID]*TaskInfo

// NodeResourceMap stores resource in a node
type NodeResourceMap map[string]*Resource

// SkipDecision describes the scheduling work skipped for a Job in one session.
type SkipDecision struct {
	// Enqueue skips the JobEnqueueable check.
	Enqueue bool

	// Allocate skips the allocate and backfill actions.
	Allocate bool

	// Tasks lists tasks skipped by allocate and backfill when Allocate is false.
	Tasks map[TaskID]struct{}
}

// Skipped reports whether any scheduling work is skipped.
func (d SkipDecision) Skipped() bool {
	return d.Enqueue || d.Allocate || len(d.Tasks) > 0
}

// SkipTask reports whether a task is skipped.
func (d SkipDecision) SkipTask(taskID TaskID) bool {
	if d.Allocate {
		return true
	}
	_, ok := d.Tasks[taskID]
	return ok
}

// JobInfo will have all info of a Job
type JobInfo struct {
	UID   JobID
	PgUID types.UID

	Name      string
	Namespace string

	Queue QueueID

	Priority int32

	MinAvailable int32

	WaitingTime *time.Duration

	JobFitErrors   string
	NodesFitErrors map[TaskID]*FitErrors

	AllocatedHyperNode string
	// AllocatedHyperNodeGeneration records the effective HyperNode topology
	// generation used to derive Job/SubJob placement. It is scheduler-internal
	// state and is intentionally not persisted in the PodGroup API.
	AllocatedHyperNodeGeneration uint64
	// AllocatedHyperNodeDirty invalidates placement derived from Session-only
	// allocations or pipelines. Cache task generations do not reflect these
	// reservations, so the next Session must reconcile them against actual tasks.
	AllocatedHyperNodeDirty bool
	// TaskPlacementGeneration changes only for cache task events that affect
	// placement. The reconciled generation prevents stale Session writeback from
	// clearing newer changes that arrived after the scheduling snapshot.
	TaskPlacementGeneration          uint64
	AllocatedTaskPlacementGeneration uint64
	NetworkTopology                  *scheduling.NetworkTopologySpec
	SubJobs                          map[SubJobID]*SubJobInfo
	TaskToSubJob                     map[TaskID]SubJobID
	MinSubJobs                       map[SubJobGID]int32 // key is name of "PodGroup.Spec.SubGroupPolicy", value is minSubGroups

	// All tasks of the Job.
	TaskStatusIndex       map[TaskStatus]TasksMap
	Tasks                 TasksMap
	TaskMinAvailable      map[string]int32 // key is value of "volcano.sh/task-spec", value is number
	TaskMinAvailableTotal int32

	Allocated    *Resource
	TotalRequest *Resource

	CreationTimestamp metav1.Time
	PodGroup          *PodGroup

	ScheduleStartTimestamp metav1.Time

	Preemptable bool

	// RevocableZone support set volcano.sh/revocable-zone annotation or label for pod/podgroup
	// we only support empty value or * value for this version and we will support specify revocable zone name for future release
	// empty value means workload can not use revocable node
	// * value means workload can use all the revocable node for during node active revocable time.
	RevocableZone string
	Budget        *DisruptionBudget

	// Skip is derived from the unschedulable-job cache at OpenSession. enqueue
	// reads Skip.Enqueue; allocate and backfill read Skip.Allocate and Skip.Tasks.
	// Zero value means the Job is evaluated normally this session.
	Skip SkipDecision
}

// NewJobInfo creates a new jobInfo for set of tasks
func NewJobInfo(uid JobID, tasks ...*TaskInfo) *JobInfo {
	job := &JobInfo{
		UID:              uid,
		MinAvailable:     0,
		NodesFitErrors:   make(map[TaskID]*FitErrors),
		Allocated:        EmptyResource(),
		TotalRequest:     EmptyResource(),
		TaskStatusIndex:  map[TaskStatus]TasksMap{},
		Tasks:            TasksMap{},
		TaskMinAvailable: map[string]int32{},
		SubJobs:          map[SubJobID]*SubJobInfo{},
		TaskToSubJob:     map[TaskID]SubJobID{},
		MinSubJobs:       map[SubJobGID]int32{},
	}

	for _, task := range tasks {
		job.AddTaskInfo(task)
	}

	return job
}

func cloneNetworkTopology(spec *scheduling.NetworkTopologySpec) *scheduling.NetworkTopologySpec {
	if spec == nil {
		return nil
	}
	return spec.DeepCopy()
}

// UnsetPodGroup removes podGroup details from a job
func (ji *JobInfo) UnsetPodGroup() {
	ji.PodGroup = nil
	ji.NetworkTopology = nil

	clear(ji.SubJobs)
	for _, task := range ji.Tasks {
		ji.addTaskToSubJob(task)
	}
}

// SetPodGroup sets podGroup details to a job
func (ji *JobInfo) SetPodGroup(pg *PodGroup) {
	ji.Name = pg.Name
	ji.Namespace = pg.Namespace
	ji.MinAvailable = pg.Spec.MinMember
	ji.Queue = QueueID(pg.Spec.Queue)
	ji.CreationTimestamp = pg.GetCreationTimestamp()

	var err error
	ji.WaitingTime, err = ji.extractWaitingTime(pg, v1beta1.JobWaitingTime)
	if err != nil {
		klog.Warningf("Error occurs in parsing waiting time for job <%s/%s>, err: %s.",
			pg.Namespace, pg.Name, err.Error())
		ji.WaitingTime = nil
	}
	if ji.WaitingTime == nil {
		ji.WaitingTime, err = ji.extractWaitingTime(pg, JobWaitingTime)
		if err != nil {
			klog.Warningf("Error occurs in parsing waiting time for job <%s/%s>, err: %s.",
				pg.Namespace, pg.Name, err.Error())
			ji.WaitingTime = nil
		}
	}

	ji.Preemptable = ji.extractPreemptable(pg)
	ji.RevocableZone = ji.extractRevocableZone(pg)
	ji.Budget = ji.extractBudget(pg)

	ji.ParseMinMemberInfo(pg)

	oldPG := ji.PodGroup
	ji.PgUID = pg.UID
	ji.PodGroup = pg
	ji.NetworkTopology = cloneNetworkTopology(pg.Spec.NetworkTopology)

	if oldPG == nil || !equality.Semantic.DeepEqual(oldPG.Spec.SubGroupPolicy, pg.Spec.SubGroupPolicy) {
		// Regrouping invalidates SubJob placement even when task Nodes did not change.
		ji.TaskPlacementGeneration++
		clear(ji.SubJobs)
		for _, task := range ji.Tasks {
			ji.addTaskToSubJob(task)
		}
		clear(ji.MinSubJobs)
		for _, policy := range pg.Spec.SubGroupPolicy {
			groupID := getSubJobGID(ji.UID, policy.Name)
			if policy.MinSubGroups == nil {
				ji.MinSubJobs[groupID] = 0
			} else {
				ji.MinSubJobs[groupID] = *policy.MinSubGroups
			}
		}
	}
}

// extractWaitingTime reads sla waiting time for job from podgroup annotations
// TODO: should also read from given field in volcano job spec
func (ji *JobInfo) extractWaitingTime(pg *PodGroup, waitingTimeKey string) (*time.Duration, error) {
	if _, exist := pg.Annotations[waitingTimeKey]; !exist {
		return nil, nil
	}

	jobWaitingTime, err := time.ParseDuration(pg.Annotations[waitingTimeKey])
	if err != nil {
		return nil, err
	}

	if jobWaitingTime <= 0 {
		return nil, errors.New("invalid sla waiting time")
	}

	return &jobWaitingTime, nil
}

// extractPreemptable return volcano.sh/preemptable value for job
func (ji *JobInfo) extractPreemptable(pg *PodGroup) bool {
	// check annotation first
	if len(pg.Annotations) > 0 {
		if value, found := pg.Annotations[v1beta1.PodPreemptable]; found {
			b, err := strconv.ParseBool(value)
			if err != nil {
				klog.Warningf("invalid %s=%s", v1beta1.PodPreemptable, value)
				return false
			}
			return b
		}
	}

	// it annotation does not exit, check label
	if len(pg.Labels) > 0 {
		if value, found := pg.Labels[v1beta1.PodPreemptable]; found {
			b, err := strconv.ParseBool(value)
			if err != nil {
				klog.Warningf("invalid %s=%s", v1beta1.PodPreemptable, value)
				return false
			}
			return b
		}
	}

	return false
}

// extractRevocableZone return volcano.sh/revocable-zone value for pod/podgroup
func (ji *JobInfo) extractRevocableZone(pg *PodGroup) string {
	// check annotation first
	if len(pg.Annotations) > 0 {
		if value, found := pg.Annotations[v1beta1.RevocableZone]; found {
			if value != "*" {
				return ""
			}
			return value
		}

		if value, found := pg.Annotations[v1beta1.PodPreemptable]; found {
			if b, err := strconv.ParseBool(value); err == nil && b {
				return "*"
			}
		}
	}

	return ""
}

// extractBudget return budget value for job
func (ji *JobInfo) extractBudget(pg *PodGroup) *DisruptionBudget {
	if len(pg.Annotations) > 0 {
		if value, found := pg.Annotations[v1beta1.JDBMinAvailable]; found {
			return NewDisruptionBudget(value, "")
		} else if value, found := pg.Annotations[v1beta1.JDBMaxUnavailable]; found {
			return NewDisruptionBudget("", value)
		}
	}

	return NewDisruptionBudget("", "")
}

// ParseMinMemberInfo set the information about job's min member
// 1. set number of each role to TaskMinAvailable
// 2. calculate sum of all roles' min members and set to TaskMinAvailableTotal
func (ji *JobInfo) ParseMinMemberInfo(pg *PodGroup) {
	taskMinAvailableTotal := int32(0)
	clear(ji.TaskMinAvailable)
	for task, member := range pg.Spec.MinTaskMember {
		ji.TaskMinAvailable[task] = member
		taskMinAvailableTotal += member
	}
	ji.TaskMinAvailableTotal = taskMinAvailableTotal
}

// GetMinResources return the min resources of podgroup.
func (ji *JobInfo) GetMinResources() *Resource {
	if ji.PodGroup == nil || ji.PodGroup.Spec.MinResources == nil {
		return EmptyResource()
	}

	return NewResource(*ji.PodGroup.Spec.MinResources)
}

// Get the total resources of tasks whose pod is scheduling gated or waiting
// for a PodGroup policy revision
// By definition, if a pod is scheduling gated, it's status is Pending
// Note: Tasks that are only Volcano scheduling gated (scheduling.volcano.sh/queue-allocation-gate)
// are excluded from this calculation, as they should be counted in inqueue resources.
func (ji *JobInfo) GetSchGatedPodResources() *Resource {
	res := EmptyResource()
	for _, task := range ji.Tasks {
		if task.SchGated || task.IsPolicySyncBlocked() {
			// Exclude tasks that are only Volcano scheduling gated
			// These should be counted in inqueue resources, not deducted
			if task.SchGated && !task.IsPolicySyncBlocked() && HasOnlyVolcanoSchedulingGate(task.Pod) {
				continue
			}
			res.Add(task.Resreq)
		}
	}
	return res
}

// DeductSchGatedResources deduct resources of scheduling gated pod from Resource res;
// If resource is less than gated resources, return zero;
// Note: The purpose of this functionis to deduct the resources of scheduling gated tasks
// in a job when calculating inqueued resources so that it will not block other jobs from being inqueued.
func (ji *JobInfo) DeductSchGatedResources(res *Resource) *Resource {
	schGatedResource := ji.GetSchGatedPodResources()
	// Most jobs do not have any scheduling gated tasks, hence we add this short cut
	if schGatedResource.IsEmpty() {
		return res
	}

	result := res.Clone()
	// schGatedResource can be larger than MinResource because minAvailable of a job can be smaller than number of replica
	result.MilliCPU = max(result.MilliCPU-schGatedResource.MilliCPU, 0)
	result.Memory = max(result.Memory-schGatedResource.Memory, 0)

	// If a scalar resource is present in schGatedResource but not in minResource, skip it
	for name, resource := range res.ScalarResources {
		if schGatedRes, ok := schGatedResource.ScalarResources[name]; ok {
			result.ScalarResources[name] = max(resource-schGatedRes, 0)
		}
	}
	klog.V(3).Infof("Gated resources: %s, MinResource: %s: Result: %s", schGatedResource.String(), res.String(), result.String())
	return result
}

// GetElasticResources returns those partly resources in allocated which are more than its minResource
func (ji *JobInfo) GetElasticResources() *Resource {
	if ji.Allocated == nil {
		return EmptyResource()
	}
	minResource := ji.GetMinResources()
	elastic := ExceededPart(ji.Allocated, minResource)

	return elastic
}

func (ji *JobInfo) addTaskIndex(ti *TaskInfo) {
	if _, found := ji.TaskStatusIndex[ti.Status]; !found {
		ji.TaskStatusIndex[ti.Status] = TasksMap{}
	}
	ji.TaskStatusIndex[ti.Status][ti.UID] = ti
}

// AddTaskInfo is used to add a task to a job
func (ji *JobInfo) AddTaskInfo(ti *TaskInfo) {
	ji.Tasks[ti.UID] = ti
	ji.addTaskIndex(ti)
	ji.TotalRequest.Add(ti.Resreq)
	if AllocatedStatus(ti.Status) {
		ji.Allocated.Add(ti.Resreq)
	}
	ji.addTaskToSubJob(ti)
}

// UpdateTaskStatus is used to update task's status in a job.
func (ji *JobInfo) UpdateTaskStatus(task *TaskInfo, status TaskStatus) {
	// First remove the task (if exist) from the task list.
	if _, found := ji.Tasks[task.UID]; found {
		// Reindexing the last task is not a scale-down to zero.
		ji.removeTaskInfo(task)
	}

	// Update task's status to the target status once task addition is guaranteed to succeed.
	task.Status = status
	ji.AddTaskInfo(task)
}

func (ji *JobInfo) deleteTaskIndex(ti *TaskInfo) {
	if tasks, found := ji.TaskStatusIndex[ti.Status]; found {
		delete(tasks, ti.UID)

		if len(tasks) == 0 {
			delete(ji.TaskStatusIndex, ti.Status)
		}
	}
}

// DeleteTaskInfo is used to delete a task from a job
func (ji *JobInfo) DeleteTaskInfo(ti *TaskInfo) {
	sj := ji.SubJobs[ji.TaskToSubJob[ti.UID]]
	ji.removeTaskInfo(ti)
	if sj != nil && len(sj.Tasks) == 0 {
		sj.ClearNomination()
	}
}

func (ji *JobInfo) removeTaskInfo(ti *TaskInfo) {
	if task, found := ji.Tasks[ti.UID]; found {
		ji.TotalRequest.Sub(task.Resreq)
		if AllocatedStatus(task.Status) {
			ji.Allocated.Sub(task.Resreq)
		}
		delete(ji.Tasks, task.UID)
		ji.deleteTaskIndex(task)
		ji.deleteTaskFromSubJob(ti)
		return
	}

	klog.Warningf("failed to find task <%v/%v> in job <%v/%v>", ti.Namespace, ti.Name, ji.Namespace, ji.Name)
}

// Clone is used to clone a jobInfo object
func (ji *JobInfo) Clone() *JobInfo {
	info := &JobInfo{
		UID:       ji.UID,
		PgUID:     ji.PgUID,
		Name:      ji.Name,
		Namespace: ji.Namespace,
		Queue:     ji.Queue,
		Priority:  ji.Priority,

		MinAvailable:   ji.MinAvailable,
		WaitingTime:    ji.WaitingTime,
		JobFitErrors:   ji.JobFitErrors,
		NodesFitErrors: make(map[TaskID]*FitErrors),
		Allocated:      EmptyResource(),
		TotalRequest:   EmptyResource(),

		PodGroup: func() *PodGroup {
			if ji.PodGroup != nil {
				return ji.PodGroup.Clone()
			}
			return nil
		}(),

		TaskStatusIndex:       map[TaskStatus]TasksMap{},
		TaskMinAvailable:      make(map[string]int32, len(ji.TaskMinAvailable)),
		TaskMinAvailableTotal: ji.TaskMinAvailableTotal,
		Tasks:                 TasksMap{},
		Preemptable:           ji.Preemptable,
		RevocableZone:         ji.RevocableZone,

		Budget: func() *DisruptionBudget {
			if ji.Budget != nil {
				return ji.Budget.Clone()
			}
			return nil
		}(),

		AllocatedHyperNode:               ji.AllocatedHyperNode,
		AllocatedHyperNodeGeneration:     ji.AllocatedHyperNodeGeneration,
		AllocatedHyperNodeDirty:          ji.AllocatedHyperNodeDirty,
		TaskPlacementGeneration:          ji.TaskPlacementGeneration,
		AllocatedTaskPlacementGeneration: ji.AllocatedTaskPlacementGeneration,
		NetworkTopology:                  cloneNetworkTopology(ji.NetworkTopology),
		SubJobs:                          map[SubJobID]*SubJobInfo{},
		TaskToSubJob:                     map[TaskID]SubJobID{},
		MinSubJobs:                       maps.Clone(ji.MinSubJobs),
	}

	ji.CreationTimestamp.DeepCopyInto(&info.CreationTimestamp)

	for task, minAvailable := range ji.TaskMinAvailable {
		info.TaskMinAvailable[task] = minAvailable
	}
	for _, task := range ji.Tasks {
		info.AddTaskInfo(task.Clone())
	}

	for subJobID, subJob := range ji.SubJobs {
		if sji, found := info.SubJobs[subJobID]; found {
			sji.CloneStatusFrom(subJob)
		} else if len(subJob.Tasks) > 0 {
			klog.Errorf("Failed to clone subJob %s for job %s", subJob.UID, ji.UID)
		}
	}

	return info
}

// String returns a jobInfo object in string format
func (ji JobInfo) String() string {
	res := ""

	i := 0
	for _, task := range ji.Tasks {
		res += fmt.Sprintf("\n\t %d: %v", i, task)
		i++
	}

	return fmt.Sprintf("Job (%v): namespace %v (%v), name %v, minAvailable %d, podGroup %+v, preemptable %+v, revocableZone %+v, budget %+v",
		ji.UID, ji.Namespace, ji.Queue, ji.Name, ji.MinAvailable, ji.PodGroup, ji.Preemptable, ji.RevocableZone, ji.Budget) + res
}

// FitError returns detailed information on why a job's task failed to fit on
// each available node
func (ji *JobInfo) FitError() string {
	sortReasonsHistogram := func(reasons map[string]int) []string {
		reasonStrings := []string{}
		for k, v := range reasons {
			reasonStrings = append(reasonStrings, fmt.Sprintf("%v %v", v, k))
		}
		sort.Strings(reasonStrings)
		return reasonStrings
	}

	// Stat histogram for all tasks of the job
	reasons := make(map[string]int)
	for status, taskMap := range ji.TaskStatusIndex {
		reasons[status.String()] += len(taskMap)
	}
	reasons["minAvailable"] = int(ji.MinAvailable)

	podGroupStatus := scheduling.PodGroupNotReady
	if ji.IsReady() {
		podGroupStatus = scheduling.PodGroupReady
	}
	reasonMsg := fmt.Sprintf("%v, %v", podGroupStatus, strings.Join(sortReasonsHistogram(reasons), ", "))

	// Stat histogram for pending tasks only
	reasons = make(map[string]int)
	for uid := range ji.TaskStatusIndex[Pending] {
		reason, _, _ := ji.TaskSchedulingReason(uid)
		reasons[reason]++
	}
	if len(reasons) > 0 {
		reasonMsg += "; " + fmt.Sprintf("%s: %s", Pending.String(), strings.Join(sortReasonsHistogram(reasons), ", "))
	}

	if dimensions := ji.schedulingDimensions(""); dimensions != "" {
		reasonMsg += ". " + dimensions
	}

	return reasonMsg
}

func (ji *JobInfo) schedulingDimensions(taskID TaskID) string {
	var nodeSummary string
	if taskID != "" {
		if fe := ji.NodesFitErrors[taskID]; fe != nil {
			nodeSummary = fe.Error()
		}
	} else {
		var selectedTask *TaskInfo
		var selectedError *FitErrors
		// Show one task's failure details to keep the job summary concise.
		// Select by name for stable output across map iterations and same-name
		// Pod recreation, avoiding status updates and events for unchanged failures.
		for uid, fe := range ji.NodesFitErrors {
			if fe == nil {
				continue
			}
			task := ji.Tasks[uid]
			if task == nil {
				continue
			}
			if selectedTask == nil || task.Name < selectedTask.Name {
				selectedTask = task
				selectedError = fe
			}
		}
		if selectedTask != nil {
			nodeSummary = fmt.Sprintf("%s: %s", selectedTask.Name, selectedError.Error())
		}
	}
	return FormatSchedulingDimensions(ji.JobFitErrors, nodeSummary)
}

// TaskSchedulingReason get detailed reason and message of the given task
// It returns detailed reason and message for tasks based on last scheduling transaction.
func (ji *JobInfo) TaskSchedulingReason(tid TaskID) (reason, msg, nominatedNodeName string) {
	taskInfo, exists := ji.Tasks[tid]
	if !exists {
		return "", "", ""
	}

	// Get detailed scheduling reason based on LastTransaction
	ctx := taskInfo.GetTransactionContext()
	if taskInfo.LastTransaction != nil {
		ctx = *taskInfo.LastTransaction
	}

	switch status := ctx.Status; status {
	case Allocated:
		msg = AppendSchedulingDimensions(
			fmt.Sprintf("Pod %s/%s can possibly be assigned to %s, once minAvailable is satisfied", taskInfo.Namespace, taskInfo.Name, ctx.NodeName),
			ji.JobFitErrors, "",
		)
		return PodReasonSchedulable, msg, ""
	case Pipelined:
		msg = AppendSchedulingDimensions(
			fmt.Sprintf("Pod %s/%s can possibly be assigned to %s, once resource is released and minAvailable is satisfied", taskInfo.Namespace, taskInfo.Name, ctx.NodeName),
			ji.JobFitErrors, "",
		)
		// Derive the nomination from the live transaction, not the LastTransaction snapshot used for the message above.
		liveCtx := taskInfo.GetTransactionContext()
		nominatedNodeName = liveCtx.NominatedNodeName()
		return PodReasonUnschedulable, msg, nominatedNodeName
	case Pending:
		var nodeSummary string
		if fe := ji.NodesFitErrors[tid]; fe != nil {
			nodeSummary = fe.Error()
		}
		return PodReasonUnschedulable, FormatSchedulingDimensions(ji.JobFitErrors, nodeSummary), ""
	default:
		return status.String(), FormatSchedulingDimensions(ji.JobFitErrors, ""), ""
	}
}

// ReadyTaskNum returns the number of tasks that are ready or that is best-effort.
func (ji *JobInfo) ReadyTaskNum() int32 {
	occupied := 0
	occupied += len(ji.TaskStatusIndex[Bound])
	occupied += len(ji.TaskStatusIndex[Binding])
	occupied += len(ji.TaskStatusIndex[Running])
	occupied += len(ji.TaskStatusIndex[Allocated])
	occupied += len(ji.TaskStatusIndex[Succeeded])

	return int32(occupied)
}

// WaitingTaskNum returns the number of tasks that are pipelined.
func (ji *JobInfo) WaitingTaskNum() int32 {
	return int32(len(ji.TaskStatusIndex[Pipelined]))
}

// PendingBestEffortTaskNum counts pending tasks without scheduling requests.
// These tasks can count toward gang readiness without allocation; DRA-only tasks cannot.
func (ji *JobInfo) PendingBestEffortTaskNum() int32 {
	count := 0
	for _, task := range ji.TaskStatusIndex[Pending] {
		if !task.IsPolicySyncBlocked() && !task.HasSchedulingResourceRequests() {
			count++
		}
	}
	return int32(count)
}

func (ji *JobInfo) AllocatedTaskNum() int32 {
	count := 0
	for status, tasks := range ji.TaskStatusIndex {
		if AllocatedStatus(status) {
			count += len(tasks)
		}
	}
	return int32(count)
}

// FitFailedRoles returns the job roles' failed fit records
func (ji *JobInfo) FitFailedRoles(subJob SubJobID) map[string]struct{} {
	failedRoles := map[string]struct{}{}
	for tid := range ji.NodesFitErrors {
		if ji.TaskToSubJob[tid] != subJob {
			continue
		}
		task := ji.Tasks[tid]
		failedRoles[task.TaskRole] = struct{}{}
	}
	return failedRoles
}

// TaskHasFitErrors checks if the task has fit errors and can continue try predicating
func (ji *JobInfo) TaskHasFitErrors(subJob SubJobID, task *TaskInfo) bool {
	// if the task didn't set the spec key, should not use the cache
	if len(task.TaskRole) == 0 {
		return false
	}

	_, exist := ji.FitFailedRoles(subJob)[task.TaskRole]
	return exist
}

// NeedContinueAllocating checks whether it can continue on allocating for current job
// when its one pod predicated failed, there are two cases to continue:
//  1. job's total allocatable number meet its minAvailable(each task role has no independent minMember setting):
//     because there are cases that some of the pods are not allocatable, but other pods are allocatable and
//     the number of this kind pods can meet the gang-scheduling
//  2. each task's allocable number meet its independent minAvailable
//     this is for the case that each task role has its own independent minMember.
//     eg, current role's pod has a failed predicating result but its allocated number has meet its minMember,
//     the other roles' pods which have no failed predicating results can continue on
//
// performance analysis:
//
//	As the failed predicating role has been pre-checked when it was popped from queue,
//	this function will only be called at most as the number of roles in this job.
func (ji *JobInfo) NeedContinueAllocating(subJobID SubJobID) bool {
	// Ensures all tasks must be running; if any pod allocation fails, further execution stops
	if int(ji.MinAvailable) == len(ji.Tasks) {
		return false
	}
	if subJob, found := ji.SubJobs[subJobID]; found {
		if int(subJob.MinAvailable) >= len(subJob.Tasks) {
			return false
		}
	}

	// todo: job contains subJob policy does not supports the strategies below
	if ji.ContainsSubJobPolicy() {
		return true
	}

	failedRoles := ji.FitFailedRoles(subJobID)

	pending := map[string]int32{}
	for _, task := range ji.TaskStatusIndex[Pending] {
		pending[task.TaskRole]++
	}
	// 1. don't consider each role's min, just consider total allocatable number vs job's MinAvailable
	if ji.MinAvailable < ji.TaskMinAvailableTotal {
		left := int32(0)
		for role, cnt := range pending {
			if _, ok := failedRoles[role]; !ok {
				left += cnt
			}
		}
		return ji.ReadyTaskNum()+left >= ji.MinAvailable
	}

	// 2. if each task role has its independent minMember, check it
	allocated := ji.getJobAllocatedRoles()
	for role := range failedRoles {
		min := ji.TaskMinAvailable[role]
		if min == 0 {
			continue
		}
		// current role predicated failed and it means the left task with same role can not be allocated,
		// and allocated number less than minAvailable, it can not be ready
		if allocated[role] < min {
			return false
		}
	}

	return true
}

// getJobAllocatedRoles returns result records each role's allocated number
func (ji *JobInfo) getJobAllocatedRoles() map[string]int32 {
	occupiedMap := map[string]int32{}
	for status, tasks := range ji.TaskStatusIndex {
		if AllocatedStatus(status) ||
			status == Succeeded {
			for _, task := range tasks {
				occupiedMap[task.TaskRole]++
			}
			continue
		}

		if status == Pending {
			for _, task := range tasks {
				if !task.IsPolicySyncBlocked() && !task.HasSchedulingResourceRequests() {
					occupiedMap[task.TaskRole]++
				}
			}
		}
	}
	return occupiedMap
}

// CheckTaskValid returns whether each task of job is valid.
func (ji *JobInfo) CheckTaskValid() bool {
	// if job minAvailable is less than sum of(task minAvailable), skip this check
	if ji.MinAvailable < ji.TaskMinAvailableTotal {
		return true
	}

	actual := map[string]int32{}
	for status, tasks := range ji.TaskStatusIndex {
		if AllocatedStatus(status) ||
			status == Succeeded ||
			status == Pipelined ||
			status == Pending {
			for _, task := range tasks {
				actual[task.TaskRole]++
			}
		}
	}

	klog.V(4).Infof("job %s/%s actual: %+v, ji.TaskMinAvailable: %+v", ji.Name, ji.Namespace, actual, ji.TaskMinAvailable)
	for task, minAvailable := range ji.TaskMinAvailable {
		if minAvailable == 0 {
			continue
		}
		if act, ok := actual[task]; !ok || act < minAvailable {
			return false
		}
	}

	return true
}

// CheckTaskReady return whether each task of job is ready.
func (ji *JobInfo) CheckTaskReady() bool {
	if ji.MinAvailable < ji.TaskMinAvailableTotal {
		return true
	}
	occupiedMap := ji.getJobAllocatedRoles()
	for taskSpec, minNum := range ji.TaskMinAvailable {
		if occupiedMap[taskSpec] < minNum {
			klog.V(4).Infof("Job %s/%s Task %s occupied %v less than task min available", ji.Namespace, ji.Name, taskSpec, occupiedMap[taskSpec])
			return false
		}
	}
	return true
}

// CheckTaskPipelined return whether each task of job is pipelined.
func (ji *JobInfo) CheckTaskPipelined() bool {
	if ji.MinAvailable < ji.TaskMinAvailableTotal {
		return true
	}
	occupiedMap := map[string]int32{}
	for status, tasks := range ji.TaskStatusIndex {
		if AllocatedStatus(status) ||
			status == Succeeded ||
			status == Pipelined {
			for _, task := range tasks {
				occupiedMap[task.TaskRole]++
			}
			continue
		}

		if status == Pending {
			for _, task := range tasks {
				if !task.IsPolicySyncBlocked() && !task.HasSchedulingResourceRequests() {
					occupiedMap[task.TaskRole]++
				}
			}
		}
	}
	for taskSpec, minNum := range ji.TaskMinAvailable {
		if occupiedMap[taskSpec] < minNum {
			klog.V(4).Infof("Job %s/%s Task %s occupied %v less than task min available", ji.Namespace, ji.Name, taskSpec, occupiedMap[taskSpec])
			return false
		}
	}
	return true
}

// CheckTaskStarving return whether job has at least one task which is starving.
func (ji *JobInfo) CheckTaskStarving() bool {
	if ji.MinAvailable < ji.TaskMinAvailableTotal {
		return true
	}
	occupiedMap := map[string]int32{}
	for status, tasks := range ji.TaskStatusIndex {
		if AllocatedStatus(status) ||
			status == Succeeded ||
			status == Pipelined {
			for _, task := range tasks {
				occupiedMap[task.TaskRole]++
			}
			continue
		}
	}
	for taskSpec, minNum := range ji.TaskMinAvailable {
		if occupiedMap[taskSpec] < minNum {
			klog.V(4).Infof("Job %s/%s Task %s occupied %v less than task min available", ji.Namespace, ji.Name, taskSpec, occupiedMap[taskSpec])
			return true
		}
	}
	return false
}

// ValidTaskNum returns the number of tasks that are valid.
func (ji *JobInfo) ValidTaskNum() int32 {
	occupied := 0
	for status, tasks := range ji.TaskStatusIndex {
		if AllocatedStatus(status) ||
			status == Succeeded ||
			status == Pipelined ||
			status == Pending {
			occupied += len(tasks)
		}
	}

	return int32(occupied)
}

func (ji *JobInfo) CheckSubJobValid() bool {
	subJobs := map[SubJobGID]int32{}
	for _, subJob := range ji.SubJobs {
		if _, ok := subJobs[subJob.GID]; !ok {
			subJobs[subJob.GID] = 0
		}
		subJobs[subJob.GID]++
	}
	for subJobGID, minSubJobs := range ji.MinSubJobs {
		if subJobs[subJobGID] < minSubJobs {
			return false
		}
	}
	return true
}

func (ji *JobInfo) checkSubJobCondition(condition subJobCondition) error {
	allocatedSubJobs := map[SubJobGID]int32{}
	for _, subJob := range ji.SubJobs {
		if _, ok := allocatedSubJobs[subJob.GID]; !ok {
			allocatedSubJobs[subJob.GID] = 0
		}
		if condition(subJob) {
			allocatedSubJobs[subJob.GID]++
		}
	}
	for subJobGID, minSubJobs := range ji.MinSubJobs {
		if minSubJobs == 0 {
			continue
		}
		if allocatedSubJobs[subJobGID] < minSubJobs {
			return fmt.Errorf("the number of allocated subGroups %d is less than the number of subGroups %d with the minSubGroups attribute in subGroupPolicy %s.",
				allocatedSubJobs[subJobGID], minSubJobs, subJobGID)
		}
	}
	return nil
}

func (ji *JobInfo) CheckSubJobReady() bool {
	if err := ji.checkSubJobCondition(func(subJob *SubJobInfo) bool {
		return subJob.IsReady()
	}); err != nil {
		klog.V(4).Infof("Job %s/%s SubJob not ready, reason: %v", ji.Namespace, ji.Name, err.Error())
		return false
	}
	return true
}

func (ji *JobInfo) CheckSubJobPipelined() bool {
	if err := ji.checkSubJobCondition(func(subJob *SubJobInfo) bool {
		return subJob.IsPipelined()
	}); err != nil {
		klog.V(4).Infof("Job %s/%s SubJob not pipelined, reason: %v", ji.Namespace, ji.Name, err.Error())
		return false
	}
	return true
}

func (ji *JobInfo) IsReady() bool {
	return ji.ReadyTaskNum()+ji.PendingBestEffortTaskNum() >= ji.MinAvailable
}

func (ji *JobInfo) IsPipelined() bool {
	return ji.WaitingTaskNum()+ji.ReadyTaskNum()+ji.PendingBestEffortTaskNum() >= ji.MinAvailable
}

func (ji *JobInfo) IsStarving() bool {
	return ji.WaitingTaskNum()+ji.ReadyTaskNum() < ji.MinAvailable
}

// ScheduledTaskNum returns the number of tasks in a status that indicates they
// have already been scheduled.
func (ji *JobInfo) ScheduledTaskNum() int32 {
	count := 0
	for status, tasks := range ji.TaskStatusIndex {
		if ScheduledStatus(status) {
			count += len(tasks)
		}
	}
	return int32(count)
}

// ReleasingScheduledTaskNum returns the number of Releasing tasks that were
// already scheduled to a node (pods with deletionTimestamp whose containers may
// still be running and occupying node resources). Releasing tasks that were
// never scheduled (deleted while pending) are not counted.
func (ji *JobInfo) ReleasingScheduledTaskNum() int32 {
	count := 0
	for _, task := range ji.TaskStatusIndex[Releasing] {
		if task.NodeName != "" {
			count++
		}
	}
	return int32(count)
}

// IsPending returns whether job is in pending status
func (ji *JobInfo) IsPending() bool {
	return ji.PodGroup == nil ||
		ji.PodGroup.Status.Phase == scheduling.PodGroupPending ||
		ji.PodGroup.Status.Phase == ""
}

// HasPendingTasks return whether job has pending tasks
func (ji *JobInfo) HasPendingTasks() bool {
	return len(ji.TaskStatusIndex[Pending]) != 0
}

// IsHardTopologyMode return whether the job's network topology mode is hard and also return the highest allowed tier
func (ji *JobInfo) IsHardTopologyMode() (bool, int) {
	if ji.NetworkTopology == nil || ji.NetworkTopology.HighestTierAllowed == nil {
		return false, 0
	}

	return ji.NetworkTopology.Mode == scheduling.HardNetworkTopologyMode, *ji.NetworkTopology.HighestTierAllowed
}

// IsSoftTopologyMode returns whether the job has configured network topologies with soft mode.
func (ji *JobInfo) IsSoftTopologyMode() bool {
	if ji.NetworkTopology == nil {
		return false
	}
	return ji.NetworkTopology.Mode == scheduling.SoftNetworkTopologyMode
}

// WithNetworkTopology returns whether the job has configured network topologies
func (ji *JobInfo) WithNetworkTopology() bool {
	return ji.NetworkTopology != nil
}

// ResetFitErr clears node-level fit errors between HyperNode dry-run attempts.
func (ji *JobInfo) ResetFitErr() {
	ji.NodesFitErrors = make(map[TaskID]*FitErrors)
}

// SetHyperNodeFitErrors stores HyperNode-tier scheduling diagnostics in JobFitErrors.
func (ji *JobInfo) SetHyperNodeFitErrors(
	stats *HyperNodeGradientStats,
	resourceStats *HyperNodeMinResourceFilterStats,
	minResource *Resource,
	hyperNodesSetByTier map[int]sets.Set[string],
	tierNameMap HyperNodeTierNameMap,
	hyperNodes HyperNodeInfoMap,
) {
	if stats == nil {
		return
	}
	ji.JobFitErrors = FormatHyperNodeFitSummary(stats, resourceStats, minResource, hyperNodesSetByTier, tierNameMap, hyperNodes)
}

// MergeSubJobHyperNodeFitErrors appends SubJob diagnostics to the Job baseline.
func (ji *JobInfo) MergeSubJobHyperNodeFitErrors(
	baseline string,
	subJobID SubJobID,
	stats *HyperNodeGradientStats,
	resourceStats *HyperNodeMinResourceFilterStats,
	minResource *Resource,
	hyperNodesSetByTier map[int]sets.Set[string],
	tierNameMap HyperNodeTierNameMap,
	hyperNodes HyperNodeInfoMap,
) {
	if stats == nil {
		ji.JobFitErrors = baseline
		return
	}
	summary := FormatHyperNodeFitSummary(stats, resourceStats, minResource, hyperNodesSetByTier, tierNameMap, hyperNodes)
	ji.JobFitErrors = MergeHyperNodeFitSummary(baseline, string(subJobID), summary)
}

// ResetSubJobFitErr will set subJob's node fit err to nil.
func (ji *JobInfo) ResetSubJobFitErr(subJob SubJobID) {
	maps.DeleteFunc(ji.NodesFitErrors, func(taskID TaskID, _ *FitErrors) bool {
		return ji.TaskToSubJob[taskID] == subJob
	})
}

func (ji *JobInfo) DefaultSubJobGID() SubJobGID {
	return SubJobGID(ji.UID)
}

func (ji *JobInfo) DefaultSubJobID() SubJobID {
	return SubJobID(ji.UID)
}

func (ji *JobInfo) getOrCreateDefaultSubJob() *SubJobInfo {
	defaultSubJobGID := ji.DefaultSubJobGID()
	defaultSubJob := ji.DefaultSubJobID()
	if _, found := ji.SubJobs[defaultSubJob]; !found {
		policy := &scheduling.SubGroupPolicySpec{}
		if !ji.ContainsSubJobPolicy() {
			policy.SubGroupSize = ptr.To(ji.MinAvailable)
		}
		if ji.NetworkTopology != nil {
			policy.NetworkTopology = cloneNetworkTopology(ji.NetworkTopology)
		}
		ji.SubJobs[defaultSubJob] = NewSubJobInfo(defaultSubJobGID, defaultSubJob, ji.UID, policy, nil)
	}
	return ji.SubJobs[defaultSubJob]
}

func (ji *JobInfo) getOrCreateSubJob(ti *TaskInfo) *SubJobInfo {
	if ji.PodGroup == nil {
		return ji.getOrCreateDefaultSubJob()
	}

	for _, policy := range ji.PodGroup.Spec.SubGroupPolicy {
		// An empty non-nil slice means the pod matches a policy without MatchLabelKeys.
		if matchValues := getSubJobMatchValues(policy, ti.Pod); matchValues != nil {
			groupID := getSubJobGID(ji.UID, policy.Name)
			subJobID := getSubJobID(ji.UID, policy.Name, matchValues)
			if _, found := ji.SubJobs[subJobID]; !found {
				ji.SubJobs[subJobID] = NewSubJobInfo(groupID, subJobID, ji.UID, &policy, matchValues)
			}
			return ji.SubJobs[subJobID]
		}
	}

	return ji.getOrCreateDefaultSubJob()
}

func (ji *JobInfo) addTaskToSubJob(ti *TaskInfo) {
	subJob := ji.getOrCreateSubJob(ti)
	subJob.addTask(ti)

	ji.TaskToSubJob[ti.UID] = subJob.UID
}

func (ji *JobInfo) deleteTaskFromSubJob(ti *TaskInfo) {
	subJobID := ji.TaskToSubJob[ti.UID]
	if subJob, found := ji.SubJobs[subJobID]; found {
		subJob.deleteTask(ti)
	}

	delete(ji.TaskToSubJob, ti.UID)
}

// ContainsSubJobPolicy returns whether the job has any other subJobs besides the virtual default subJob
func (ji *JobInfo) ContainsSubJobPolicy() bool {
	if ji.PodGroup == nil {
		return false
	}
	return len(ji.PodGroup.Spec.SubGroupPolicy) > 0
}

// ContainsHardTopologyInSubJob returns whether the subJobs in the job contain hard network topology
func (ji *JobInfo) ContainsHardTopologyInSubJob() bool {
	for _, subJob := range ji.SubJobs {
		if hard, _ := subJob.IsHardTopologyMode(); hard {
			return true
		}
	}
	return false
}

// ContainsHardTopology returns whether the job and the subJobs in the job contain hard network topology
func (ji *JobInfo) ContainsHardTopology() bool {
	if hard, _ := ji.IsHardTopologyMode(); hard || ji.ContainsHardTopologyInSubJob() {
		return true
	}
	return false
}

// RequiresHyperNodeAllocate returns whether the job needs HyperNode-level allocation.
func (ji *JobInfo) RequiresHyperNodeAllocate() bool {
	return ji.ContainsHardTopology() || ji.ContainsSubJobPolicy() ||
		ji.ContainsHardPodGroupAntiAffinity() || ji.HasPreferredPodGroupAntiAffinity()
}

// ContainsNetworkTopologyInSubJob returns whether the subJobs in the job contain network topology
func (ji *JobInfo) ContainsNetworkTopologyInSubJob() bool {
	for _, subJob := range ji.SubJobs {
		if subJob.WithNetworkTopology() {
			return true
		}
	}
	return false
}

// ContainsNetworkTopology returns whether the job and the subJobs in the job contain network topology
func (ji *JobInfo) ContainsNetworkTopology() bool {
	return ji.WithNetworkTopology() || ji.ContainsNetworkTopologyInSubJob()
}

// DRAResource represents aggregated DRA resource request for a single DeviceClass
type DRAResource struct {
	// Count is the total number of devices requested
	Count int64
	// Capacity maps dimension name to total requested quantity
	Capacity map[string]resource.Quantity
}

func cloneResourceClaimDRAResreq(in map[string]map[string]*DRAResource) map[string]map[string]*DRAResource {
	if in == nil {
		return nil
	}
	out := make(map[string]map[string]*DRAResource, len(in))
	for claimKey, resources := range in {
		out[claimKey] = make(map[string]*DRAResource, len(resources))
		for deviceClass, res := range resources {
			out[claimKey][deviceClass] = res.Clone()
		}
	}
	return out
}

// Clone returns a deep copy of DRAResource
func (d *DRAResource) Clone() *DRAResource {
	if d == nil {
		return nil
	}
	out := &DRAResource{
		Count: d.Count,
	}
	if d.Capacity != nil {
		out.Capacity = make(map[string]resource.Quantity, len(d.Capacity))
		for k, v := range d.Capacity {
			out.Capacity[k] = v.DeepCopy()
		}
	}
	return out
}

// Add adds another DRAResource into this one
func (d *DRAResource) Add(other *DRAResource) {
	if other == nil {
		return
	}
	d.Count = SaturatingAdd(d.Count, other.Count)
	if other.Capacity != nil {
		if d.Capacity == nil {
			d.Capacity = make(map[string]resource.Quantity)
		}
		for k, v := range other.Capacity {
			if existing, ok := d.Capacity[k]; ok {
				existing.Add(v)
				d.Capacity[k] = existing
			} else {
				d.Capacity[k] = v.DeepCopy()
			}
		}
	}
}

// Sub subtracts another DRAResource from this one, ensuring values do not drop below zero
func (d *DRAResource) Sub(other *DRAResource) {
	if other == nil {
		return
	}
	d.Count -= other.Count
	if d.Count < 0 {
		d.Count = 0
	}
	if other.Capacity != nil && d.Capacity != nil {
		zeroQuantity := resource.MustParse("0")
		for k, v := range other.Capacity {
			if existing, ok := d.Capacity[k]; ok {
				existing.Sub(v)
				if existing.Cmp(zeroQuantity) < 0 {
					existing = zeroQuantity.DeepCopy()
				}
				d.Capacity[k] = existing
			}
		}
	}
}

// GetMinDRAResources returns the minimum DRA resources required by the job based on TaskMinAvailable
func (ji *JobInfo) GetMinDRAResources() map[string]*DRAResource {
	if len(ji.Tasks) == 0 {
		return nil
	}

	result := make(map[string]*DRAResource)
	addResource := func(res map[string]*DRAResource, times int32) {
		for deviceClass, request := range res {
			if _, exists := result[deviceClass]; !exists {
				result[deviceClass] = &DRAResource{
					Count:    0,
					Capacity: make(map[string]resource.Quantity),
				}
			}

			result[deviceClass].Count = SaturatingAdd(result[deviceClass].Count, SaturatingMul(request.Count, int64(times)))
			for dim, cap := range request.Capacity {
				// Add the capacity contributed by the task instances.
				totalCap := cap.DeepCopy()
				totalCap.Mul(int64(times))

				if existing, exists := result[deviceClass].Capacity[dim]; exists {
					existing.Add(totalCap)
					result[deviceClass].Capacity[dim] = existing
				} else {
					result[deviceClass].Capacity[dim] = totalCap
				}
			}
		}
	}

	if len(ji.TaskMinAvailable) == 0 {
		minAvailable := ji.MinAvailable
		if minAvailable <= 0 {
			return nil
		}

		tasks := make([]*TaskInfo, 0, len(ji.Tasks))
		for _, task := range ji.Tasks {
			if task.DRAResreq != nil {
				tasks = append(tasks, task)
			}
		}
		sort.Slice(tasks, func(i, j int) bool {
			if tasks[i].Namespace != tasks[j].Namespace {
				return tasks[i].Namespace < tasks[j].Namespace
			}
			if tasks[i].Name != tasks[j].Name {
				return tasks[i].Name < tasks[j].Name
			}
			return tasks[i].UID < tasks[j].UID
		})

		for i, task := range tasks {
			if int32(i) >= minAvailable {
				break
			}
			addResource(task.DRAResreq, 1)
		}

		if len(result) == 0 {
			return nil
		}
		return result
	}

	// Since DRA requests can vary per task/pod, we aggregate them based on TaskMinAvailable
	processedRoles := make(map[string]struct{})
	for _, task := range ji.Tasks {
		if task.DRAResreq == nil {
			continue
		}

		// Calculate how many times this task type needs to run
		taskType := task.TaskRole
		minNum, ok := ji.TaskMinAvailable[taskType]
		if !ok || minNum <= 0 {
			continue
		}
		if _, seen := processedRoles[taskType]; seen {
			continue
		}
		processedRoles[taskType] = struct{}{}

		addResource(task.DRAResreq, minNum)
	}

	if len(result) == 0 {
		return nil
	}
	return result
}
