/*
Copyright 2018 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Added k8s client integration and event recording capabilities
- Enhanced with HyperNode support for network topology aware scheduling
- Extended plugin system with additional extension points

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
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	k8sframework "k8s.io/kubernetes/pkg/scheduler/framework"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingscheme "volcano.sh/apis/pkg/apis/scheduling/scheme"
	vcv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	vcclient "volcano.sh/apis/pkg/client/clientset/versioned"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/features"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/gate"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const (
	// ClusterTopHyperNode is the common root for all HyperNodes in the snapshot.
	// During the session open phase, a virtual cluster-level top-tier HyperNode is created in the snapshot, simplifying subsequent scheduling logic.
	// Its Tier value is set to the maximum existing Tier + 1 among real HyperNodes. This is recalculated every time a session opens.
	// If no real HyperNodes exist in the cluster, this virtual top-tier HyperNode will still exist with Tier = 1 and will encompass all Nodes in the cluster.
	ClusterTopHyperNode = "<cluster-top-hypernode>"

	// rootQueueID is the root of the queue hierarchy, created by the scheduler cache.
	rootQueueID api.QueueID = "root"
)

// Session information for the current session
type Session struct {
	UID types.UID

	kubeClient            kubernetes.Interface
	vcClient              vcclient.Interface
	recorder              record.EventRecorder
	cache                 cache.Cache
	unschedulableJobCache unschedulableJobCache
	restConfig            *rest.Config
	informerFactory       informers.SharedInformerFactory

	TotalResource *api.Resource
	// PodGroupOldState contains podgroup status and annotations during schedule
	// This should not be mutated after initiated
	PodGroupOldState *api.PodGroupOldState
	// DirtyJobs include the jobs that need to flush to SchedulerCache on session close
	DirtyJobs sets.Set[api.JobID]

	// schGateManager is the scheduler gate manager, passed in from the Scheduler.
	// Nil when SchedulingGatesQueueAdmission feature gate is disabled.
	schGateManager *gate.SchGateManager

	Jobs           map[api.JobID]*api.JobInfo
	Nodes          map[string]*api.NodeInfo
	CSINodesStatus map[string]*api.CSINodeStatusInfo
	RevocableNodes map[string]*api.NodeInfo
	Queues         map[api.QueueID]*api.QueueInfo
	NamespaceInfo  map[api.NamespaceName]*api.NamespaceInfo

	// NodeMap is like Nodes except that it uses k8s NodeInfo api and should only
	// be used in k8s compatible api scenarios such as in predicates and nodeorder plugins.
	NodeMap   map[string]fwk.NodeInfo
	PodLister *PodLister

	Tiers          []conf.Tier
	Configurations []conf.Configuration
	NodeList       []*api.NodeInfo
	// HyperNodes stores the HyperNodeInfo of each HyperNode
	HyperNodes           api.HyperNodeInfoMap
	HyperNodeTierNameMap api.HyperNodeTierNameMap
	// HyperNodesSetByTier contains a set of hyperNodes by tier from down to top, nodes under the same hyperNode
	// have the same topology domain, e.g., nodes under the same switch or tor, jobs allocated in the same
	// hyperNode can gain a better performance, the lower the tier of hyperNode, the better performance.
	HyperNodesSetByTier map[int]sets.Set[string]
	HyperNodesTiers     []int
	// RealNodesList maps hyperNode Name -> nodes under the hyperNode.
	RealNodesList             map[string][]*api.NodeInfo
	RealNodesSet              map[string]sets.Set[string]
	HyperNodesReadyToSchedule bool
	HyperNodeGeneration       uint64
	// podGroupPlacementJobs contains policy owners and peers selected by enabled
	// group topology rules in this Session. Unrelated Jobs do not track placement.
	podGroupPlacementJobs    sets.Set[api.JobID]
	hyperNodeIndex           *api.HyperNodeIndex
	hyperNodeIndexGeneration uint64

	plugins             map[string]Plugin
	eventHandlers       []*EventHandler
	jobOrderFns         map[string]api.CompareFn
	queueOrderFns       map[string]api.CompareFn
	victimQueueOrderFns map[string]api.VictimCompareFn
	taskOrderFns        map[string]api.CompareFn
	clusterOrderFns     map[string]api.CompareFn
	queueNodeFilterFns  map[string]api.QueueNodeFilterFn
	predicateFns        map[string]api.PredicateFn
	prePredicateFns     map[string]api.PrePredicateFn
	bestNodeFns         map[string]api.BestNodeFn
	nodeOrderFns        map[string]api.NodeOrderFn
	batchNodeOrderFns   map[string]api.BatchNodeOrderFn
	nodeMapFns          map[string]api.NodeMapFn
	nodeReduceFns       map[string]api.NodeReduceFn
	hyperNodeOrderFns   map[string]api.HyperNodeOrderFn
	preemptableFns      map[string]api.EvictableFn
	reclaimableFns      map[string]api.EvictableFn
	unifiedEvictableFns map[string]api.UnifiedEvictableFn
	overusedFns         map[string]api.ValidateFn
	// preemptiveFns means whether current queue can reclaim from other queue,
	// while reclaimableFns means whether current queue's resources can be reclaimed.
	preemptiveFns                 map[string]api.ValidateWithCandidateFn
	allocatableFns                map[string]api.AllocatableFn
	jobReadyFns                   map[string]api.ValidateFn
	jobPipelinedFns               map[string]api.VoteFn
	jobValidFns                   map[string]api.ValidateExFn
	jobEnqueueableFns             map[string]api.VoteFn
	jobEnqueuedFns                map[string]api.JobEnqueuedFn
	targetJobFns                  map[string]api.TargetJobFn
	reservedNodesFns              map[string]api.ReservedNodesFn
	victimTasksFns                map[string][]api.VictimTasksFn
	jobStarvingFns                map[string]api.ValidateFn
	simulateRemoveTaskFns         map[string]api.SimulateRemoveTaskFn
	simulateAddTaskFns            map[string]api.SimulateAddTaskFn
	simulatePredicateFns          map[string]api.SimulatePredicateFn
	simulateAllocatableFns        map[string]api.SimulateAllocatableFn
	subJobReadyFns                map[string]api.ValidateFn
	subJobPipelinedFns            map[string]api.VoteFn
	subJobOrderFns                map[string]api.CompareFn
	hyperNodeGradientForJobFns    map[string]api.HyperNodeGradientForJobFn
	hyperNodeGradientForSubJobFns map[string]api.HyperNodeGradientForSubJobFn
	hyperNodeCandidateFns         map[string]api.HyperNodeCandidateFn

	// cycleStatesMap is used to temporarily store the scheduling status of each pod, its life cycle is same as Session.
	// Because state needs to be passed between different extension points (not only used in PreFilter and Filter),
	// in order to avoid different Pod scheduling states from being overwritten,
	// the state needs to be temporarily stored in cycleStatesMap when an extension point is executed.
	// The key is task's UID, value is the CycleState.
	cycleStatesMap sync.Map

	// jobRejections records confirmed rejections and isolates rejections produced
	// by nested Job and SubJob evaluations.
	jobRejections                jobRejectionTracker
	unschedulableJobCacheEnabled bool

	NodesInShard sets.Set[string]
}

func openSession(schedulerCache cache.Cache, unschedulableJobCache unschedulableJobCache) *Session {
	schedulerCache.OnSessionOpen()
	// Feature gate flags initialization
	unschedulableJobCacheEnabled := utilfeature.DefaultFeatureGate.Enabled(features.UnschedulableJobCache)
	if unschedulableJobCacheEnabled && unschedulableJobCache == nil {
		klog.Error("UnschedulableJobCache feature gate is enabled, but no unschedulable cache instance was provided")
		unschedulableJobCacheEnabled = false
	}

	ssn := &Session{
		UID:                   uuid.NewUUID(),
		kubeClient:            schedulerCache.Client(),
		vcClient:              schedulerCache.VCClient(),
		restConfig:            schedulerCache.ClientConfig(),
		recorder:              schedulerCache.EventRecorder(),
		cache:                 schedulerCache,
		unschedulableJobCache: unschedulableJobCache,
		informerFactory:       schedulerCache.SharedInformerFactory(),

		TotalResource: api.EmptyResource(),
		PodGroupOldState: &api.PodGroupOldState{
			Status:      map[api.JobID]scheduling.PodGroupStatus{},
			Annotations: map[api.JobID]map[string]string{},
		},
		DirtyJobs:      sets.New[api.JobID](),
		Jobs:           map[api.JobID]*api.JobInfo{},
		Nodes:          map[string]*api.NodeInfo{},
		CSINodesStatus: map[string]*api.CSINodeStatusInfo{},
		RevocableNodes: map[string]*api.NodeInfo{},
		Queues:         map[api.QueueID]*api.QueueInfo{},

		plugins:                       map[string]Plugin{},
		jobOrderFns:                   map[string]api.CompareFn{},
		queueOrderFns:                 map[string]api.CompareFn{},
		victimQueueOrderFns:           map[string]api.VictimCompareFn{},
		taskOrderFns:                  map[string]api.CompareFn{},
		clusterOrderFns:               map[string]api.CompareFn{},
		queueNodeFilterFns:            map[string]api.QueueNodeFilterFn{},
		predicateFns:                  map[string]api.PredicateFn{},
		prePredicateFns:               map[string]api.PrePredicateFn{},
		bestNodeFns:                   map[string]api.BestNodeFn{},
		nodeOrderFns:                  map[string]api.NodeOrderFn{},
		batchNodeOrderFns:             map[string]api.BatchNodeOrderFn{},
		nodeMapFns:                    map[string]api.NodeMapFn{},
		nodeReduceFns:                 map[string]api.NodeReduceFn{},
		hyperNodeOrderFns:             map[string]api.HyperNodeOrderFn{},
		preemptableFns:                map[string]api.EvictableFn{},
		reclaimableFns:                map[string]api.EvictableFn{},
		unifiedEvictableFns:           map[string]api.UnifiedEvictableFn{},
		overusedFns:                   map[string]api.ValidateFn{},
		preemptiveFns:                 map[string]api.ValidateWithCandidateFn{},
		allocatableFns:                map[string]api.AllocatableFn{},
		jobReadyFns:                   map[string]api.ValidateFn{},
		jobPipelinedFns:               map[string]api.VoteFn{},
		jobValidFns:                   map[string]api.ValidateExFn{},
		jobEnqueueableFns:             map[string]api.VoteFn{},
		jobEnqueuedFns:                map[string]api.JobEnqueuedFn{},
		targetJobFns:                  map[string]api.TargetJobFn{},
		reservedNodesFns:              map[string]api.ReservedNodesFn{},
		victimTasksFns:                map[string][]api.VictimTasksFn{},
		jobStarvingFns:                map[string]api.ValidateFn{},
		simulateRemoveTaskFns:         map[string]api.SimulateRemoveTaskFn{},
		simulateAddTaskFns:            map[string]api.SimulateAddTaskFn{},
		simulatePredicateFns:          map[string]api.SimulatePredicateFn{},
		simulateAllocatableFns:        map[string]api.SimulateAllocatableFn{},
		subJobReadyFns:                map[string]api.ValidateFn{},
		subJobPipelinedFns:            map[string]api.VoteFn{},
		subJobOrderFns:                map[string]api.CompareFn{},
		hyperNodeGradientForJobFns:    map[string]api.HyperNodeGradientForJobFn{},
		hyperNodeGradientForSubJobFns: map[string]api.HyperNodeGradientForSubJobFn{},
		unschedulableJobCacheEnabled:  unschedulableJobCacheEnabled,
	}
	if unschedulableJobCacheEnabled {
		unschedulableJobCache.BeginSession()
	}

	snapshot := schedulerCache.Snapshot()
	taskCountsByQueue := make(map[api.QueueID]map[string]int, len(snapshot.Queues))

	ssn.Jobs = snapshot.Jobs
	for _, job := range ssn.Jobs {
		if job.PodGroup != nil {
			ssn.PodGroupOldState.Status[job.UID] = *job.PodGroup.Status.DeepCopy()
			ssn.PodGroupOldState.Annotations[job.UID] = maps.Clone(job.PodGroup.GetAnnotations())
		}
		if taskCountsByQueue[job.Queue] == nil {
			taskCountsByQueue[job.Queue] = make(map[string]int)
		}
		for status, tasks := range job.TaskStatusIndex {
			taskCountsByQueue[job.Queue][strings.ToLower(status.String())] += len(tasks)
		}
	}
	for queueID, queue := range snapshot.Queues {
		metrics.UpdateQueueTaskCounts(queue.Name, taskCountsByQueue[queueID])
	}
	ssn.NodeList = util.GetNodeList(snapshot.Nodes, snapshot.NodeList)

	ssn.HyperNodes = snapshot.HyperNodes
	ssn.HyperNodesSetByTier = snapshot.HyperNodesSetByTier
	ssn.HyperNodeTierNameMap = snapshot.HyperNodeTierNameMap
	ssn.RealNodesList, ssn.RealNodesSet = util.GetRealNodesByHyperNode(snapshot.RealNodesSet, snapshot.Nodes)
	ssn.HyperNodesReadyToSchedule = snapshot.HyperNodesReadyToSchedule
	ssn.HyperNodeGeneration = snapshot.HyperNodeGeneration
	ssn.addClusterTopHyperNode(ssn.NodeList)
	ssn.parseHyperNodesTiers()
	ssn.adjustNetworkTopologySpec()

	if ssn.HyperNodesReadyToSchedule {
		for _, job := range ssn.Jobs {
			if job.ContainsNetworkTopology() || job.ContainsSubJobPolicy() {
				ssn.refreshAllocatedHyperNode(job)
			}
		}
	}

	if klog.V(5).Enabled() {
		for _, hn := range ssn.HyperNodes {
			klog.InfoS("hyperNode in session", "name", hn.Name, "tier", hn.Tier(), "parent", hn.Parent, "children", hn.Children)
		}
	}

	ssn.Nodes = snapshot.Nodes
	ssn.CSINodesStatus = snapshot.CSINodesStatus
	ssn.RevocableNodes = snapshot.RevocableNodes
	ssn.Queues = snapshot.Queues
	ssn.NamespaceInfo = snapshot.NamespaceInfo
	// calculate all nodes' resource only once in each schedule cycle, other plugins can clone it when need
	for _, n := range ssn.Nodes {
		ssn.TotalResource.Add(n.Allocatable)
	}

	ssn.NodesInShard = snapshot.NodesInShard

	klog.V(3).Infof("Open Session %v with <%d> Job and <%d> Queues. HyperNodesReadyToSchedule: %v",
		ssn.UID, len(ssn.Jobs), len(ssn.Queues), ssn.HyperNodesReadyToSchedule)

	return ssn
}

// addClusterTopHyperNode adds a virtual top hyperNode of all hyperNodes in the cluster into the session
func (ssn *Session) addClusterTopHyperNode(nodes []*api.NodeInfo) {
	topTier := 1
	for tier := range ssn.HyperNodesSetByTier {
		if tier >= topTier {
			topTier = tier + 1 // topTier should be greater than the highest tier of real hyperNodes
		}
	}

	topHn := &topologyv1alpha1.HyperNode{}
	topHn.Name = ClusterTopHyperNode
	topHn.Spec.Tier = topTier
	topHni := api.NewHyperNodeInfo(topHn)

	for _, hni := range ssn.HyperNodes {
		if hni.Parent != "" {
			continue
		}
		hni.Parent = topHn.Name
		topHni.Children.Insert(hni.Name)
	}

	ssn.HyperNodes[topHni.Name] = topHni
	ssn.HyperNodesSetByTier[topHni.Tier()] = sets.New(topHni.Name)
	ssn.RealNodesList[topHni.Name] = nodes
	ssn.RealNodesSet[topHni.Name] = sets.New[string]()
	for _, node := range nodes {
		ssn.RealNodesSet[topHni.Name].Insert(node.Name)
	}
}

// HyperNodeIndex lazily builds the reverse topology index. Ordinary scheduling
// without topology consumers does not pay for constructing or querying it.
func (ssn *Session) HyperNodeIndex() *api.HyperNodeIndex {
	if ssn.hyperNodeIndex == nil || ssn.hyperNodeIndexGeneration != ssn.HyperNodeGeneration {
		ssn.hyperNodeIndex = api.NewHyperNodeIndex(ssn.HyperNodes, ssn.RealNodesSet)
		ssn.hyperNodeIndexGeneration = ssn.HyperNodeGeneration
	}
	return ssn.hyperNodeIndex
}

// EnablePodGroupPlacement registers a policy owner or selected peer before
// scheduling starts, reconciling its placement against the Session snapshot.
func (ssn *Session) EnablePodGroupPlacement(job *api.JobInfo) {
	if job == nil || !ssn.HyperNodesReadyToSchedule || ssn.PodGroupPlacementEnabled(job.UID) {
		return
	}
	if ssn.podGroupPlacementJobs == nil {
		ssn.podGroupPlacementJobs = sets.New[api.JobID]()
	}
	ssn.podGroupPlacementJobs.Insert(job.UID)
	ssn.refreshAllocatedHyperNode(job)
}

// PodGroupPlacementEnabled reports whether a group topology rule needs this Job's placement.
func (ssn *Session) PodGroupPlacementEnabled(jobID api.JobID) bool {
	return ssn.podGroupPlacementJobs.Has(jobID)
}

func (ssn *Session) refreshAllocatedHyperNode(job *api.JobInfo) {
	if !job.AllocatedHyperNodeDirty && job.AllocatedHyperNodeGeneration == ssn.HyperNodeGeneration && job.AllocatedTaskPlacementGeneration == job.TaskPlacementGeneration {
		return
	}
	if ssn.reconcileAllocatedHyperNode(job) {
		job.AllocatedHyperNodeDirty = false
		job.AllocatedHyperNodeGeneration = ssn.HyperNodeGeneration
		job.AllocatedTaskPlacementGeneration = job.TaskPlacementGeneration
		// Persist the internal generation even when the placement itself did
		// not change, so subsequent sessions stay on the cheap path.
		ssn.MarkJobDirty(job.UID)
	}
}

// reconcileAllocatedHyperNode refreshes persisted Job/SubJob placement from the
// tasks' actual nodes after task placement or the HyperNode topology changes. It returns
// false when a placed task cannot yet be mapped into the current topology; in
// that case the old placement and generation are retained so a later session can
// retry without temporarily widening the scheduling domain.
func (ssn *Session) reconcileAllocatedHyperNode(job *api.JobInfo) bool {
	complete := true
	for _, subJob := range job.SubJobs {
		expected := ""
		if subJob.HasTopologyDomainTasks() {
			expected = ssn.HyperNodeIndex().SubJobAllocatedHyperNode(subJob)
			if expected == "" {
				complete = false
				klog.V(3).InfoS("Defer reconciling subJob allocated HyperNode because task placement cannot be mapped to current topology",
					"job", job.UID, "subJob", subJob.UID, "allocatedHyperNode", subJob.AllocatedHyperNode,
					"hyperNodeGeneration", ssn.HyperNodeGeneration)
				continue
			}
		}

		if subJob.AllocatedHyperNode != expected {
			old := subJob.AllocatedHyperNode
			subJob.AllocatedHyperNode = expected
			ssn.MarkJobDirty(job.UID)
			klog.V(3).InfoS("Reconciled subJob allocated HyperNode after topology change",
				"job", job.UID, "subJob", subJob.UID, "old", old, "new", expected,
				"hyperNodeGeneration", ssn.HyperNodeGeneration)
		}
	}

	// Do not derive a partial Job placement when any SubJob with placed tasks
	// could not be mapped. Keeping the previous value fails closed until the
	// HyperNode and Node informer views converge.
	if !complete {
		return false
	}

	expected := ""
	if job.HasTopologyDomainTasks() {
		expected = ssn.HyperNodeIndex().JobAllocatedHyperNode(job)
		if expected == "" {
			klog.V(3).InfoS("Defer reconciling job allocated HyperNode because task placement cannot be mapped to current topology",
				"job", job.UID, "allocatedHyperNode", job.AllocatedHyperNode,
				"hyperNodeGeneration", ssn.HyperNodeGeneration)
			return false
		}
	}

	if job.AllocatedHyperNode != expected {
		old := job.AllocatedHyperNode
		job.AllocatedHyperNode = expected
		ssn.MarkJobDirty(job.UID)
		klog.V(3).InfoS("Reconciled job allocated HyperNode after topology change",
			"job", job.UID, "old", old, "new", expected,
			"hyperNodeGeneration", ssn.HyperNodeGeneration)
	}
	return true
}

func (ssn *Session) parseHyperNodesTiers() {
	if len(ssn.HyperNodesSetByTier) == 0 {
		return
	}

	// sort to guarantee the traverse order is from down to top.
	var tiers []int
	for tier := range ssn.HyperNodesSetByTier {
		tiers = append(tiers, tier)
	}
	sort.Ints(tiers)
	ssn.HyperNodesTiers = tiers
}

func addNodeSharableDeviceUsage(ssn *Session, task *api.TaskInfo) {
	node, ok := ssn.Nodes[task.NodeName]
	taskReq := task.Resreq
	if ok {
		for _, sharedDevices := range node.Others {
			if devices, ok := sharedDevices.(api.Devices); ok && devices.HasDeviceRequest(task.Pod) {
				sResources := devices.AddQueueResource(task.Pod)
				for k, v := range sResources {
					taskReq.ScalarResources[v1.ResourceName(k)] = v
				}
			}
		}
	}
}

// calculateQueueAllocatedResources adds each task to its queue once,
// then rolls queue totals up from leaves to root.
func calculateQueueAllocatedResources(ssn *Session) (
	map[api.QueueID]*api.Resource,
	map[api.QueueID]map[string]*api.DRAResource,
	error,
) {
	allocatedResources := make(map[api.QueueID]*api.Resource, len(ssn.Queues))
	var allocatedDRAResources map[api.QueueID]*queueDRAAllocation
	for queueID := range ssn.Queues {
		allocatedResources[queueID] = api.EmptyResource()
	}
	if len(ssn.Queues) == 0 {
		return allocatedResources, nil, nil
	}

	root, found := ssn.Queues[rootQueueID]
	if !found || root == nil || root.Queue == nil {
		return nil, nil, fmt.Errorf("queue hierarchy root queue <%s> does not exist", rootQueueID)
	}
	if root.Queue.Spec.Parent != "" {
		return nil, nil, fmt.Errorf("root queue <%s> must not have parent <%s>", rootQueueID, root.Queue.Spec.Parent)
	}

	parents := make(map[api.QueueID]api.QueueID, len(ssn.Queues)-1)
	for queueID, queue := range ssn.Queues {
		if queue == nil || queue.Queue == nil {
			return nil, nil, fmt.Errorf("queue <%s> has no queue object", queueID)
		}
		if queueID == rootQueueID {
			continue
		}

		parent := rootQueueID
		if queue.Queue.Spec.Parent != "" {
			parent = api.QueueID(queue.Queue.Spec.Parent)
		}
		if _, found := ssn.Queues[parent]; !found {
			return nil, nil, fmt.Errorf("parent queue <%s> of queue <%s> does not exist", parent, queueID)
		}
		parents[queueID] = parent
	}

	const (
		queueVisiting uint8 = iota + 1
		queueVisited
	)
	visitState := make(map[api.QueueID]uint8, len(ssn.Queues))
	parentFirstOrder := make([]api.QueueID, 0, len(ssn.Queues))
	var visitQueue func(api.QueueID) error
	visitQueue = func(queueID api.QueueID) error {
		switch visitState[queueID] {
		case queueVisiting:
			return fmt.Errorf("queue hierarchy contains a cycle at queue <%s>", queueID)
		case queueVisited:
			return nil
		}

		visitState[queueID] = queueVisiting
		if queueID != rootQueueID {
			if err := visitQueue(parents[queueID]); err != nil {
				return err
			}
		}
		visitState[queueID] = queueVisited
		parentFirstOrder = append(parentFirstOrder, queueID)
		return nil
	}
	for queueID := range ssn.Queues {
		if err := visitQueue(queueID); err != nil {
			return nil, nil, err
		}
	}

	for jobID, job := range ssn.Jobs {
		if job == nil {
			return nil, nil, fmt.Errorf("job <%s> has no job object", jobID)
		}
		queueValidated := false
		for status, tasks := range job.TaskStatusIndex {
			if !api.AllocatedStatus(status) {
				continue
			}
			if len(tasks) > 0 && !queueValidated {
				if _, found := allocatedResources[job.Queue]; !found {
					return nil, nil, fmt.Errorf("queue <%s> of job <%s> does not exist", job.Queue, jobID)
				}
				queueValidated = true
			}
			for taskID, task := range tasks {
				if task == nil || task.Resreq == nil {
					return nil, nil, fmt.Errorf("allocated task <%s> of job <%s> has no resource request", taskID, jobID)
				}
				addNodeSharableDeviceUsage(ssn, task)
				allocatedResources[job.Queue].Add(task.Resreq)
				if len(task.DRAResreq) > 0 || len(task.ResourceClaimDRAResreq) > 0 {
					if allocatedDRAResources == nil {
						allocatedDRAResources = make(map[api.QueueID]*queueDRAAllocation)
					}
					allocated := allocatedDRAResources[job.Queue]
					if allocated == nil {
						allocated = newQueueDRAAllocation()
						allocatedDRAResources[job.Queue] = allocated
					}
					allocated.addTask(task)
				}
			}
		}
	}

	for i := len(parentFirstOrder) - 1; i >= 0; i-- {
		queueID := parentFirstOrder[i]
		if queueID == rootQueueID {
			continue
		}
		parentID := parents[queueID]
		allocatedResources[parentID].Add(allocatedResources[queueID])
		childDRA := allocatedDRAResources[queueID]
		if childDRA == nil || childDRA.empty() {
			continue
		}
		parentDRA := allocatedDRAResources[parentID]
		if parentDRA == nil {
			parentDRA = newQueueDRAAllocation()
			allocatedDRAResources[parentID] = parentDRA
		}
		parentDRA.addChild(childDRA)
	}

	var queueDRAResources map[api.QueueID]map[string]*api.DRAResource
	for queueID, allocated := range allocatedDRAResources {
		total := allocated.total()
		if len(total) == 0 {
			continue
		}
		if queueDRAResources == nil {
			queueDRAResources = make(map[api.QueueID]map[string]*api.DRAResource, len(allocatedDRAResources))
		}
		queueDRAResources[queueID] = total
	}
	return allocatedResources, queueDRAResources, nil
}

// updateQueueStatus updates allocated field in queue status on session close.
func updateQueueStatus(ssn *Session) {
	allocatedResources, allocatedDRAResources, err := calculateQueueAllocatedResources(ssn)
	if err != nil {
		klog.Errorf("failed to calculate queue allocated resources: %s", err.Error())
		return
	}

	updates := make([]*api.QueueInfo, 0, len(ssn.Queues))
	for queueID := range ssn.Queues {
		queueStatus := util.ConvertRes2ResList(allocatedResources[queueID]).DeepCopy()
		queueStatus = mergeDRAAllocatedIntoResourceList(queueStatus, allocatedDRAResources[queueID])

		if equality.Semantic.DeepEqual(ssn.Queues[queueID].Queue.Status.Allocated, queueStatus) {
			klog.V(5).Infof("Queue <%s> allocated resource keeps equal, no need to update queue status <%v>.",
				queueID, ssn.Queues[queueID].Queue.Status.Allocated)
			continue
		}

		ssn.Queues[queueID].Queue.Status.Allocated = queueStatus
		updates = append(updates, ssn.Queues[queueID])
	}

	workqueue.ParallelizeUntil(context.TODO(), options.GetQueueUpdaterWorkerNum(), len(updates), func(piece int) {
		queue := updates[piece]
		if err := ssn.cache.UpdateQueueStatus(queue); err != nil {
			klog.Errorf("failed to update queue <%s> status: %s", queue.Name, err.Error())
		}
	})
}

func closeSession(ssn *Session) {
	ju := NewJobUpdater(ssn)
	ju.UpdateAll()

	updateQueueStatus(ssn)
	ssn.reconcileUnschedulableCache()

	ssn.Jobs = nil
	ssn.Nodes = nil
	ssn.RevocableNodes = nil
	ssn.plugins = nil
	ssn.eventHandlers = nil
	ssn.jobOrderFns = nil
	ssn.queueOrderFns = nil
	ssn.clusterOrderFns = nil
	ssn.queueNodeFilterFns = nil
	ssn.NodeList = nil
	ssn.TotalResource = nil

	ssn.cache.OnSessionClose()

	klog.V(3).Infof("Close Session %v", ssn.UID)
}

func getPodGroupPhase(jobInfo *api.JobInfo, unschedulable bool) scheduling.PodGroupPhase {
	// Latch the terminal phase: once a PodGroup reached Completed, keep it
	// Completed while every remaining member task is itself in a terminal
	// state. Pod deletion (TTL/GC/workload controller) is not atomic and
	// usually spans multiple sessions; without this latch a partially or
	// fully deleted group is recomputed below minMember, downgraded back to
	// Pending/Inqueue, re-admitted by the enqueue action, and the
	// capacity/proportion plugins reserve its MinResources queue quota again
	// even though it can never run again. A remaining non-completed task
	// (e.g. a fresh Pending pod) still falls through to the normal recompute.
	if jobInfo.PodGroup.Status.Phase == scheduling.PodGroupCompleted {
		allCompleted := true
		for _, task := range jobInfo.Tasks {
			if !api.CompletedStatus(task.Status) {
				allCompleted = false
				break
			}
		}
		if allCompleted {
			return scheduling.PodGroupCompleted
		}
	}

	// If running tasks && unschedulable, unknown phase
	if len(jobInfo.TaskStatusIndex[api.Running]) != 0 && unschedulable {
		return scheduling.PodGroupUnknown
	}

	scheduled := int(jobInfo.ScheduledTaskNum())
	completed := 0
	for s, tasks := range jobInfo.TaskStatusIndex {
		if api.CompletedStatus(s) {
			completed += len(tasks)
		}
	}
	// Releasing tasks that were already scheduled (pods with deletionTimestamp
	// gracefully terminating on a node) still occupy their slots, so count them
	// as scheduled to keep the PodGroup phase from flipping to Pending/Inqueue
	// during termination. Never-scheduled Releasing tasks are excluded so that
	// deleting pending pods does not promote the PodGroup to Running.
	scheduled += int(jobInfo.ReleasingScheduledTaskNum())

	if int32(scheduled) >= jobInfo.PodGroup.Spec.MinMember {
		// If all scheduled tasks are completed, then the podgroup is completed
		if scheduled == completed {
			return scheduling.PodGroupCompleted
		}
		return scheduling.PodGroupRunning
	}

	if jobInfo.PodGroup.Status.Phase != scheduling.PodGroupInqueue {
		return scheduling.PodGroupPending
	}

	return jobInfo.PodGroup.Status.Phase
}

func jobStatus(ssn *Session, jobInfo *api.JobInfo) scheduling.PodGroupStatus {
	status := jobInfo.PodGroup.Status

	unschedulable := false
	for _, c := range status.Conditions {
		if c.Type == scheduling.PodGroupUnschedulableType &&
			c.Status == v1.ConditionTrue &&
			c.TransitionID == string(ssn.UID) {
			unschedulable = true
			break
		}
	}

	status.Phase = getPodGroupPhase(jobInfo, unschedulable)
	status.Running = int32(len(jobInfo.TaskStatusIndex[api.Running]))
	status.Failed = int32(len(jobInfo.TaskStatusIndex[api.Failed]))
	status.Succeeded = int32(len(jobInfo.TaskStatusIndex[api.Succeeded]))

	return status
}

// FilterOutUnschedulableAndUnresolvableNodesForTask filter out those node that has UnschedulableAndUnresolvable
func (ssn *Session) FilterOutUnschedulableAndUnresolvableNodesForTask(task *api.TaskInfo) []*api.NodeInfo {
	fitErrors, ok1 := ssn.Jobs[task.Job]
	if !ok1 {
		return ssn.NodeList
	}
	fitErr, ok2 := fitErrors.NodesFitErrors[task.UID]
	if !ok2 {
		return ssn.NodeList
	}

	skipNodes := fitErr.GetUnschedulableAndUnresolvableNodes()
	if len(skipNodes) == 0 {
		return ssn.NodeList
	}

	ret := make([]*api.NodeInfo, 0, len(ssn.Nodes))
	for _, node := range ssn.Nodes {
		if _, ok := skipNodes[node.Name]; !ok {
			ret = append(ret, node)
		}
	}

	return ret
}

// PredicateForAllocateAction checks if the predicate error contains
// - Unschedulable
// - UnschedulableAndUnresolvable
// - ErrorSkipOrWait
func (ssn *Session) PredicateForAllocateAction(task *api.TaskInfo, node *api.NodeInfo) error {
	err := ssn.PredicateFn(task, node)
	if err == nil {
		return nil
	}

	fitError, ok := err.(*api.FitError)
	if !ok {
		return api.NewFitError(task, node, err.Error())
	}

	statusSets := fitError.Status
	if statusSets.ContainsUnschedulable() || statusSets.ContainsUnschedulableAndUnresolvable() ||
		statusSets.ContainsErrorSkipOrWait() {
		return fitError
	}
	return nil
}

// PredicateForPreemptAction checks if the predicate error contains:
// - UnschedulableAndUnresolvable
// - ErrorSkipOrWait
func (ssn *Session) PredicateForPreemptAction(task *api.TaskInfo, node *api.NodeInfo) error {
	for _, tier := range ssn.Tiers {
		for _, plugin := range tier.Plugins {
			if !isEnabled(plugin.EnabledPredicate) {
				continue
			}
			pfn, found := ssn.predicateFns[plugin.Name]
			if !found {
				continue
			}
			err := pfn(task, node)
			if err == nil {
				continue
			}
			fitError, ok := err.(*api.FitError)
			if !ok {
				return api.NewFitError(task, node, err.Error())
			}
			// A resolvable failure (e.g. Unschedulable because evicting victims
			// frees resources) does not exclude the node from preemption. Keep
			// evaluating the remaining plugins so a later
			// UnschedulableAndUnresolvable status is not masked by the first
			// plugin's error (PredicateFn short-circuits on the first failure).
			statusSets := fitError.Status
			if statusSets.ContainsUnschedulableAndUnresolvable() || statusSets.ContainsErrorSkipOrWait() {
				return fitError
			}
		}
	}
	return nil
}

// Statement returns new statement object
func (ssn *Session) Statement() *Statement {
	return &Statement{
		ssn: ssn,
	}
}

// Pipeline  the task to the node in the session
func (ssn *Session) Pipeline(task *api.TaskInfo, hostname string) error {
	// Only update status in session
	job, found := ssn.Jobs[task.Job]
	if found {
		job.UpdateTaskStatus(task, api.Pipelined)
	} else {
		klog.Errorf("Failed to find Job <%s> in Session <%s> index when pipeline.",
			task.Job, ssn.UID)
		return fmt.Errorf("failed to find job %s when pipeline", task.Job)
	}

	task.NodeName = hostname

	if node, found := ssn.Nodes[hostname]; found {
		if err := node.AddTask(task); err != nil {
			klog.Errorf("Failed to add task <%v/%v> to node <%v> when pipeline in Session <%v>: %v",
				task.Namespace, task.Name, hostname, ssn.UID, err)
			return err
		}
		klog.V(3).Infof("After pipelined Task <%v/%v> to Node <%v>: idle <%v>, used <%v>, releasing <%v>",
			task.Namespace, task.Name, node.Name, node.Idle, node.Used, node.Releasing)
	} else {
		klog.Errorf("Failed to find Node <%s> in Session <%s> index when pipeline.",
			hostname, ssn.UID)
		return fmt.Errorf("failed to find node %s", hostname)
	}

	for _, eh := range ssn.eventHandlers {
		if eh.AllocateFunc != nil {
			eh.AllocateFunc(&Event{
				Task: task,
			})
		}
	}

	return nil
}

// Allocate the task to the node in the session
func (ssn *Session) Allocate(task *api.TaskInfo, nodeInfo *api.NodeInfo) (err error) {
	hostname := nodeInfo.Name
	task.Pod.Spec.NodeName = hostname

	// Only update status in session
	job, found := ssn.Jobs[task.Job]
	if found {
		job.UpdateTaskStatus(task, api.Allocated)
	} else {
		klog.Errorf("Failed to find Job <%s> in Session <%s> index when binding.",
			task.Job, ssn.UID)
		return fmt.Errorf("failed to find job %s", task.Job)
	}

	task.NodeName = hostname

	if node, found := ssn.Nodes[hostname]; found {
		if err := node.AddTask(task); err != nil {
			klog.Errorf("Failed to add task <%v/%v> to node <%v>  when binding in Session <%v>: %v",
				task.Namespace, task.Name, hostname, ssn.UID, err)
			return err
		}
		klog.V(3).Infof("After allocated Task <%v/%v> to Node <%v>: idle <%v>, used <%v>, releasing <%v>",
			task.Namespace, task.Name, node.Name, node.Idle, node.Used, node.Releasing)
	} else {
		klog.Errorf("Failed to find Node <%s> in Session <%s> index when binding.",
			hostname, ssn.UID)
		return fmt.Errorf("failed to find node %s", hostname)
	}

	// Callbacks
	for _, eh := range ssn.eventHandlers {
		if eh.AllocateFunc != nil {
			eh.AllocateFunc(&Event{
				Task: task,
			})
		}
	}

	if ssn.JobReady(job) {
		for _, task := range job.TaskStatusIndex[api.Allocated] {
			if err := ssn.dispatch(task); err != nil {
				klog.Errorf("Failed to dispatch task <%v/%v>: %v",
					task.Namespace, task.Name, err)
				return err
			}
		}
	}

	return nil
}

func (ssn *Session) dispatch(task *api.TaskInfo) error {
	bindContext := ssn.CreateBindContext(task)
	if err := ssn.cache.AddBindTask(bindContext); err != nil {
		return err
	}

	// Update status in session
	if job, found := ssn.Jobs[task.Job]; found {
		job.UpdateTaskStatus(task, api.Binding)
	} else {
		klog.Errorf("Failed to find Job <%s> in Session <%s> index when binding.",
			task.Job, ssn.UID)
		return fmt.Errorf("failed to find job %s", task.Job)
	}

	return nil
}

func (ssn *Session) CreateBindContext(task *api.TaskInfo) *cache.BindContext {
	bindContext := &cache.BindContext{
		TaskInfo:   task,
		Extensions: make(map[string]cache.BindContextExtension),
	}

	for _, plugin := range ssn.plugins {
		// If the plugin implements the BindContextHandler interface, call the SetupBindContextExtension method.
		if handler, ok := plugin.(BindContextHandler); ok {
			state := ssn.GetCycleState(task.UID)
			handler.SetupBindContextExtension(state, bindContext)
		}
	}

	return bindContext
}

func (ssn *Session) InitCycleState() {
	// init cycleStatesMap for each pending pod
	for _, job := range ssn.Jobs {
		if vr := ssn.JobValid(job); vr != nil && !vr.Pass {
			klog.V(4).Infof("Job <%s/%s> is not valid, reason: %s, message %s, skip initing cycle state for tasks in it",
				job.Namespace, job.Name, vr.Reason, vr.Message)
			continue
		}

		for _, task := range job.TaskStatusIndex[api.Pending] {
			// Skip tasks whose pod are scheduling gated
			if task.SchGated {
				continue
			}

			// Init cycle state for the pod to share it with other extension points
			state := k8sframework.NewCycleState()
			ssn.cycleStatesMap.Store(task.UID, state)
		}
	}
}

func (ssn *Session) GetCycleState(taskID api.TaskID) *k8sframework.CycleState {
	obj, exist := ssn.cycleStatesMap.Load(taskID)
	if !exist {
		// There may be existing pods that are already running, and their cycleState was not initialized during OpenSession,
		// because initialization was only done for pending pods during OpenSession
		state := k8sframework.NewCycleState()
		ssn.cycleStatesMap.Store(taskID, state)
		return state
	}

	return obj.(*k8sframework.CycleState)
}

// Evict the task in the session
func (ssn *Session) Evict(reclaimee *api.TaskInfo, reason string) error {
	if err := ssn.cache.Evict(reclaimee, reason); err != nil {
		return err
	}

	// Update status in session
	job, found := ssn.Jobs[reclaimee.Job]
	if found {
		job.UpdateTaskStatus(reclaimee, api.Releasing)
	} else {
		klog.Errorf("Failed to find Job <%s> in Session <%s> index when evicting.",
			reclaimee.Job, ssn.UID)
		return fmt.Errorf("failed to find job %s", reclaimee.Job)
	}

	// Update task in node.
	if node, found := ssn.Nodes[reclaimee.NodeName]; found {
		node.UpdateTask(reclaimee)
	}

	for _, eh := range ssn.eventHandlers {
		if eh.DeallocateFunc != nil {
			eh.DeallocateFunc(&Event{
				Task: reclaimee,
			})
		}
	}

	return nil
}

// BindPodGroup bind PodGroup to specified cluster
func (ssn *Session) BindPodGroup(job *api.JobInfo, cluster string) error {
	return ssn.cache.BindPodGroup(job, cluster)
}

// UpdatePodGroupCondition update job condition accordingly.
func (ssn *Session) UpdatePodGroupCondition(jobInfo *api.JobInfo, cond *scheduling.PodGroupCondition) error {
	job, ok := ssn.Jobs[jobInfo.UID]
	if !ok {
		return fmt.Errorf("failed to find job <%s/%s>", jobInfo.Namespace, jobInfo.Name)
	}

	index := -1
	for i, c := range job.PodGroup.Status.Conditions {
		if c.Type == cond.Type {
			index = i
			break
		}
	}

	// Update condition to the new condition.
	if index < 0 {
		job.PodGroup.Status.Conditions = append(job.PodGroup.Status.Conditions, *cond)
	} else {
		job.PodGroup.Status.Conditions[index] = *cond
	}

	return nil
}

// AddEventHandler add event handlers
func (ssn *Session) AddEventHandler(eh *EventHandler) {
	ssn.eventHandlers = append(ssn.eventHandlers, eh)
}

// AddUnassignedNumaPods add the pods that are newly-scheduled but has not been allocated resources to nodes' UnassignedNumaPods
func (ssn *Session) AddUnassignedNumaPods(allocatedSets map[api.PodMeta]map[string]api.ResNumaSets) {
	ssn.cache.AddUnassignedNumaPods(allocatedSets)
}

// KubeClient returns the kubernetes client
func (ssn *Session) KubeClient() kubernetes.Interface {
	return ssn.kubeClient
}

// SchGateManager returns the scheduler gate manager.
// Returns nil when SchedulingGatesQueueAdmission feature gate is disabled.
func (ssn *Session) SchGateManager() *gate.SchGateManager {
	return ssn.schGateManager
}

// SetSchGateManager sets the gate manager on the session.
func (ssn *Session) SetSchGateManager(m *gate.SchGateManager) {
	ssn.schGateManager = m
}

// VCClient returns the volcano client
func (ssn *Session) VCClient() vcclient.Interface {
	return ssn.vcClient
}

// ClientConfig returns the rest client
func (ssn *Session) ClientConfig() *rest.Config {
	return ssn.restConfig
}

// InformerFactory returns the scheduler ShareInformerFactory
func (ssn *Session) InformerFactory() informers.SharedInformerFactory {
	return ssn.informerFactory
}

// RecordPodGroupEvent records podGroup events
func (ssn *Session) RecordPodGroupEvent(podGroup *api.PodGroup, eventType, reason, msg string) {
	if podGroup == nil {
		return
	}

	pg := &vcv1beta1.PodGroup{}
	if err := schedulingscheme.Scheme.Convert(&podGroup.PodGroup, pg, nil); err != nil {
		klog.Errorf("Error while converting PodGroup to v1alpha1.PodGroup with error: %v", err)
		return
	}
	ssn.recorder.Eventf(pg, eventType, reason, "%s", msg)
}

// SharedDRAManager returns the shared DRAManager from cache
func (ssn *Session) SharedDRAManager() fwk.SharedDRAManager {
	return ssn.cache.SharedDRAManager()
}

// GetMetricsConf returns the metrics server related configuration from cache
func (ssn *Session) GetMetricsConf() map[string]string {
	return ssn.cache.GetMetricsConf()
}

// HierarchyEnabled returns whether plugin enabled hierarchical queues
func (ssn *Session) HierarchyEnabled(pluginName string) bool {
	for _, tier := range ssn.Tiers {
		for _, plugin := range tier.Plugins {
			if plugin.Name != pluginName {
				continue
			}
			return plugin.EnabledHierarchy != nil && *plugin.EnabledHierarchy
		}
	}
	return false
}

func (ssn *Session) MarkJobDirty(jobID api.JobID) {
	ssn.DirtyJobs.Insert(jobID)
}

// String return nodes and jobs information in the session
func (ssn *Session) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %v: \n", ssn.UID)

	for _, job := range ssn.Jobs {
		fmt.Fprintf(&b, "%v\n", job)
	}

	for _, node := range ssn.Nodes {
		fmt.Fprintf(&b, "%v\n", node)
	}

	return b.String()
}

func (ssn *Session) IsJobTerminated(jobId api.JobID) bool {
	return ssn.cache.IsJobTerminated(jobId)
}

// adjustNetworkTopologySpec translates highestTierName in scheduler-internal network topology copies into highestTierAllowed,
// and converts soft topology mode to hard mode with ClusterTopHyperNode tier as maxTier.
// As a result, once adjustNetworkTopologySpec is invoked, it is no need to consider highestTierName or soft mode anymore.
func (ssn *Session) adjustNetworkTopologySpec() {
	klog.V(3).Infof("Start adjusting jobs' network topology spec according to hyperNodeTierNameMap %v", ssn.HyperNodeTierNameMap)
	defer klog.V(3).Infof("Finish adjusting jobs' network topology spec according to hyperNodeTierNameMap %v", ssn.HyperNodeTierNameMap)

	for _, job := range ssn.Jobs {
		if !job.ContainsNetworkTopology() {
			continue
		}

		translated, err := translateHighestTierNameToAllowed(job.NetworkTopology, ssn.HyperNodeTierNameMap)
		if err != nil {
			klog.Warningf("Failed to translate highestTierName for job %s/%s: %v, skip translation", job.Namespace, job.Name, err)
		} else if translated {
			klog.V(4).Infof("Translated highestTierName for job %s/%s, new highestTierAllowed is %d",
				job.Namespace, job.Name, *job.NetworkTopology.HighestTierAllowed)
		}

		// NetworkTopology of SubJob is derived from the original job or SubGroupPolicy NetworkTopology,
		// and will be used by plugins like network-topology-aware.
		for _, subJob := range job.SubJobs {
			translated, err = translateHighestTierNameToAllowed(subJob.NetworkTopology, ssn.HyperNodeTierNameMap)
			if err != nil {
				klog.Warningf("Failed to translate highestTierName for subJob %s of job %s/%s: %v, skip translation",
					subJob.UID, job.Namespace, job.Name, err)
			} else if translated {
				klog.V(4).Infof("Translated highestTierName for subJob %s of job %s/%s, new highestTierAllowed is %d",
					subJob.UID, job.Namespace, job.Name, *subJob.NetworkTopology.HighestTierAllowed)
			}
		}
	}

	// Convert soft topology to hard topology with ClusterTopHyperNode tier as maxTier,
	// so that soft-mode jobs reuse the hard-mode scheduling path without any HyperNode filtering.
	clusterTopHyperNode, exists := ssn.HyperNodes[ClusterTopHyperNode]
	if !exists {
		return
	}
	maxTier := clusterTopHyperNode.Tier()
	for _, job := range ssn.Jobs {
		if !job.ContainsNetworkTopology() {
			continue
		}
		convertSoftToHardTopology(job, maxTier)
	}
}

// convertSoftToHardTopology converts all soft network topology constraints in the job to hard mode.
// Conversion strategy:
//   - Job-level soft: converted with maxTier (ClusterTopHyperNode tier), achieving no HyperNode
//     filtering (full soft affinity across the cluster).
//   - SubJob-level soft: converted with the effective job-level tier (subJobMaxTier).
//     If the job has a hard tier limit (either user-specified or from the job-level conversion above),
//     subgroup soft affinity is bounded by that limit. This properly handles the mixed-mode scenario
//     where job is hard but subgroup is soft: the subgroup prefers lower tiers but never exceeds
//     the job's hard tier constraint.
func convertSoftToHardTopology(job *api.JobInfo, maxTier int) {
	if job.PodGroup == nil {
		return
	}

	// Convert job-level soft topology to hard mode with maxTier.
	if job.NetworkTopology != nil &&
		job.NetworkTopology.Mode == scheduling.SoftNetworkTopologyMode {
		klog.V(3).InfoS("Converting job-level soft topology to hard mode",
			"job", job.UID, "maxTier", maxTier)
		job.NetworkTopology.Mode = scheduling.HardNetworkTopologyMode
		job.NetworkTopology.HighestTierAllowed = &maxTier
		job.NetworkTopology.HighestTierName = ""
	}

	// Determine the effective maxTier for SubJob conversion.
	// If the job has an effective tier limit (from hard mode or job-level soft→hard conversion above),
	// subgroup soft affinity must be bounded by it. Otherwise, fall back to the cluster-wide maxTier.
	subJobMaxTier := maxTier
	if job.NetworkTopology != nil &&
		job.NetworkTopology.HighestTierAllowed != nil {
		subJobMaxTier = *job.NetworkTopology.HighestTierAllowed
	}

	// Convert SubJob-level topology (SubJobInfo has its own deep-copied networkTopology).
	for _, subJob := range job.SubJobs {
		subJob.ConvertToHardTopology(subJobMaxTier)
	}
}

func translateHighestTierNameToAllowed(spec *scheduling.NetworkTopologySpec, nameMap api.HyperNodeTierNameMap) (bool, error) {
	if spec != nil && spec.HighestTierAllowed == nil && spec.HighestTierName != "" {
		if tier, ok := nameMap[spec.HighestTierName]; ok {
			spec.HighestTierAllowed = &tier
			spec.HighestTierName = ""
			return true, nil
		} else {
			return false, fmt.Errorf("failed to find hypernode tier name %s", spec.HighestTierName)
		}
	}
	return false, nil
}

// QueueReclaimableBy reports whether a job in the reclaimer queue can reclaim from jobs in the victim queue.
// The victim queue and its ancestors below the lowest common ancestor with the reclaimer queue must all
// be reclaimable, so reclaimable=false on a parent queue protects its subtree from queues outside it.
func (ssn *Session) QueueReclaimableBy(victim, reclaimer api.QueueID) bool {
	if victim == reclaimer {
		return false
	}
	if !ssn.Queues[victim].Reclaimable() {
		return false
	}
	reclaimerScope := ssn.queueScope(reclaimer)
	for _, id := range ssn.queueScope(victim)[1:] {
		if id == rootQueueID || slices.Contains(reclaimerScope, id) {
			// Reached the lowest common ancestor. Root is an ancestor of every queue,
			// even one whose parent is not set yet, so its own flag is never a boundary.
			return true
		}
		if q, found := ssn.Queues[id]; found && !q.Reclaimable() {
			return false
		}
	}
	return true
}

// queueScope returns queueID together with its ancestor queues, walking
// Queue.Spec.Parent through ssn.Queues. Quota-plugin hints use the result to
// scope Queue-local changes. The walk stops at the root, a missing parent, or a
// cycle.
func (ssn *Session) queueScope(queueID api.QueueID) []api.QueueID {
	scope := []api.QueueID{queueID}
	seen := map[api.QueueID]struct{}{queueID: {}}
	current := queueID
	for {
		qi, ok := ssn.Queues[current]
		if !ok || qi.Queue == nil || qi.Queue.Spec.Parent == "" {
			break
		}
		parent := api.QueueID(qi.Queue.Spec.Parent)
		if _, dup := seen[parent]; dup {
			break
		}
		seen[parent] = struct{}{}
		scope = append(scope, parent)
		current = parent
	}
	return scope
}
