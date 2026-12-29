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

package predicates

import (
	"context"
	"maps"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	kubeschedulerconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/util"
)

const (
	volumeBindingTimeoutSecondsKey = "volumebinding.bindTimeoutSeconds"
	volumeBindingShapeKey          = "volumebinding.shape"
	volumeBindingWeightKey         = "volumebinding.weight"
	defaultBindTimeoutSeconds      = 600
	draFilterTimeoutSecondsKey     = "dynamicresources.filterTimeoutSeconds"
	defaultDRAFilterTimeout        = 10 * time.Second
)

type wrapVolumeBindingArgs struct {
	Weight int
	*kubeschedulerconfig.VolumeBindingArgs
}

type wrapDynamicResourcesArgs struct {
	*kubeschedulerconfig.DynamicResourcesArgs
}

func defaultVolumeBindingArgs() *wrapVolumeBindingArgs {
	args := &wrapVolumeBindingArgs{
		Weight: 1,
		VolumeBindingArgs: &kubeschedulerconfig.VolumeBindingArgs{
			BindTimeoutSeconds: defaultBindTimeoutSeconds,
		},
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.StorageCapacityScoring) {
		// default shape setting if VolumeCapacityPriority is enabled
		args.Shape = []kubeschedulerconfig.UtilizationShapePoint{
			{
				Utilization: 0,
				Score:       int32(kubeschedulerconfig.MaxCustomPriorityScore),
			},
			{
				Utilization: 100,
				Score:       0,
			},
		}
	}

	return args
}

// setUpVolumeBindingArgs sets up volume binding arguments from scheduler configuration.
//
// Example configuration in scheduler yaml:
//
//	actions: "enqueue, allocate, backfill"
//	tiers:
//	- plugins:
//	  - name: predicates
//	    arguments:
//	      volumebinding.bindTimeoutSeconds: 600
//	      volumebinding.weight: 1
//	      volumebinding.shape:
//	      - utilization: 0
//	        score: 10
//	      - utilization: 40
//	        score: 8
//	      - utilization: 80
//	        score: 4
//	      - utilization: 100
//	        score: 0
//		  ...
func setUpVolumeBindingArgs(vbArgs *wrapVolumeBindingArgs, rawArgs framework.Arguments) {
	if weight, ok := framework.Get[int](rawArgs, volumeBindingWeightKey); ok {
		vbArgs.Weight = weight
	}

	if timeout, ok := framework.Get[int64](rawArgs, volumeBindingTimeoutSecondsKey); ok {
		vbArgs.BindTimeoutSeconds = timeout
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.StorageCapacityScoring) {
		shape, _ := framework.Get[[]kubeschedulerconfig.UtilizationShapePoint](rawArgs, volumeBindingShapeKey)
		if len(shape) != 0 {
			vbArgs.Shape = shape
		}
	}
}

func defaultDynamicResourcesArgs() *wrapDynamicResourcesArgs {
	return &wrapDynamicResourcesArgs{
		DynamicResourcesArgs: &kubeschedulerconfig.DynamicResourcesArgs{
			FilterTimeout: &metav1.Duration{Duration: defaultDRAFilterTimeout},
		},
	}
}

// setUp DynamicResourcesArg populates args from volcano framework arguments.
//
//	Supported override:
//	 - dynamicresources.filterTimeoutSeconds: integer seconds (e.g., 15)
func setUpDynamicResourcesArgs(dra *wrapDynamicResourcesArgs, rawArgs framework.Arguments) {
	if rawArgs == nil {
		return
	}

	if secs, ok := framework.Get[int](rawArgs, draFilterTimeoutSecondsKey); ok {
		if secs >= 0 {
			dra.FilterTimeout = &metav1.Duration{Duration: time.Duration(secs) * time.Second}
		}
	}
}

// draRecheckFilterResult rechecks a node rejected by the DRA filter.
//
//	If the claims fit once the releasing pods are gone, the task will transition to
//	the 'pipeline' state.If other pods on the node use claims,then evicting these tasks
//	from the node is considered beneficial to the execution of the current task.
func (pp *PredicatesPlugin) draRecheckFilterResult(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, cs fwk.CycleState, status *api.Status) *api.Status {
	// Drop the mark of an earlier run of the filter for this node.
	util.UnmarkDRAFutureIdle(cs, node.Name)
	if status.Code != api.UnschedulableAndUnresolvable {
		return status
	}
	if devices, fits := pp.draFitsAfterRelease(ctx, task, node, cs); fits {
		util.MarkDRAFutureIdle(cs, node.Name, devices)
		return &api.Status{Code: api.Success}
	}
	if pp.draPreemptionMightHelp(task, node) {
		status.Code = api.Unschedulable
	}
	return status
}

// draReservePipelined replaces the DRA Reserve for a pipelined task.
//
//	If the node is marked DRAFutureIdle and the devices picked by the filter are not
//	promised to another task,then promise them to the task.Otherwise, pick devices again
//	and promise them
func (pp *PredicatesPlugin) draReservePipelined(ssn *framework.Session, task *api.TaskInfo, cs fwk.CycleState, upstream fwk.ReservePlugin) *fwk.Status {
	picked, marked := util.DRAFutureIdleDevices(cs, task.NodeName)
	if marked && !pp.draPipelined.promisedToOthers(task.NodeName, task.UID, picked) {
		pp.draPipelined.set(task.UID, task.NodeName, picked)
		return nil
	}

	status := upstream.Reserve(context.TODO(), cs, task.Pod, task.Pod.Spec.NodeName)
	if status.IsSuccess() {
		return status
	}

	// Pick again. Either another task got a picked device after the node was
	// filtered, or the node was filtered by a preemption dry run, which
	// marks a copy of the CycleState.
	node, found := ssn.Nodes[task.NodeName]
	if !found {
		return status
	}
	picked, fits := pp.draFitsAfterRelease(context.TODO(), task, node, cs)
	if !fits {
		return status
	}
	pp.draPipelined.set(task.UID, node.Name, picked)
	return nil
}

// draFitsAfterRelease runs the DRA allocator as if the releasing pods were
// gone, and returns the devices which it picked for the task.
//
//	taken = allocated now - being released + promised to other pipelined tasks
func (pp *PredicatesPlugin) draFitsAfterRelease(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, cs fwk.CycleState) (*structured.AllocatedState, bool) {
	mgr := pp.Handle.SharedDRAManager()
	if mgr == nil {
		return nil, false
	}

	taken, err := util.DRAAllocatedNow(mgr)
	if err != nil {
		klog.V(4).InfoS("Failed to list the allocated DRA devices", "err", err)
		return nil, false
	}

	beingReleased := draDevicesBeingReleased(mgr, node, cs, pp.features.EnableDRAConsumableCapacity)
	if beingReleased == nil || (beingReleased.AllocatedDevices.Len() == 0 && len(beingReleased.AllocatedSharedDeviceIDs) == 0 && len(beingReleased.AggregatedCapacity) == 0) {
		// Nobody leaves the node with devices, so waiting does not help.
		return nil, false
	}
	claims, usable := util.DRAClaimsWithoutDevices(mgr, task.Pod, node.Node)
	if !usable || len(claims) == 0 {
		return nil, false
	}

	// Subtract first: a promised device is usually one which is being released.
	util.SubtractAllocatedState(taken, beingReleased)
	util.MergeAllocatedState(taken, pp.draPipelined.onNode(node.Name, task.UID))

	slices, err := mgr.ResourceSlices().ListWithDeviceTaintRules()
	if err != nil {
		return nil, false
	}
	allocator, err := structured.NewAllocator(ctx, dynamicresources.AllocatorFeatures(pp.features), *taken, mgr.DeviceClasses(), slices, pp.draCELCache())
	if err != nil {
		return nil, false
	}
	results, err := allocator.Allocate(ctx, node.Node, claims)
	if err != nil || len(results) != len(claims) {
		return nil, false
	}

	picked := util.NewAllocatedState()
	for i := range results {
		util.MergeAllocatedState(picked, util.ParseDRAAllocation(&results[i], pp.features.EnableDRAConsumableCapacity))
	}
	klog.V(4).InfoS("ResourceClaims fit once devices are released", "task", klog.KObj(task.Pod), "node", node.Name)
	return picked, true
}

// draPreemptionMightHelp reports whether evicting pods could free devices for
// the task: only devices are missing, and other pods on the node use claims.
func (pp *PredicatesPlugin) draPreemptionMightHelp(task *api.TaskInfo, node *api.NodeInfo) bool {
	mgr := pp.Handle.SharedDRAManager()
	if mgr == nil {
		return false
	}
	if claims, usable := util.DRAClaimsWithoutDevices(mgr, task.Pod, node.Node); !usable || len(claims) == 0 {
		return false
	}
	for _, other := range node.Tasks {
		if other.UID != task.UID && other.Pod != nil && len(other.Pod.Spec.ResourceClaims) > 0 {
			return true
		}
	}
	return false
}

// draDevicesBeingReleased returns the devices held by pods leaving the node.
func draDevicesBeingReleased(mgr fwk.SharedDRAManager, node *api.NodeInfo, cs fwk.CycleState, enableConsumableCapacity bool) *structured.AllocatedState {
	leaving := draLeavingPods(node, cs)
	if len(leaving) == 0 {
		return nil
	}
	beingReleased := util.NewAllocatedState()
	usedByStayingPods := sets.New[types.NamespacedName]()
	for _, task := range node.Tasks {
		if task.Pod != nil && leaving[task.Pod.UID] == nil {
			usedByStayingPods.Insert(util.DRAClaimNames(task.Pod)...)
		}
	}
	countedClaims := make(map[types.NamespacedName]bool)
	for _, pod := range leaving {
		for _, name := range util.DRAClaimNames(pod) {
			if usedByStayingPods.Has(name) {
				continue
			}
			claim, err := mgr.ResourceClaims().Get(name.Namespace, name.Name)
			if err != nil {
				continue
			}
			allocation := util.DRAAllocation(mgr, claim)
			if allocation == nil || draReservedForOthers(claim, leaving) {
				continue
			}
			if _, ok := countedClaims[name]; !ok {
				countedClaims[name] = true
				util.MergeAllocatedState(beingReleased, util.ParseDRAAllocation(allocation, enableConsumableCapacity))
			}
		}
	}
	return beingReleased
}

// draLeavingPods returns the pods with claims which leave the node: tasks in
// Releasing status, and pods removed by a preemption dry run.
func draLeavingPods(node *api.NodeInfo, cs fwk.CycleState) map[types.UID]*v1.Pod {
	leaving := map[types.UID]*v1.Pod{}
	for _, task := range node.Tasks {
		if task.Status == api.Releasing && task.Pod != nil && len(task.Pod.Spec.ResourceClaims) > 0 {
			leaving[task.Pod.UID] = task.Pod
		}
	}
	if sim := draSimulationOf(cs); sim != nil {
		maps.Copy(leaving, sim.removed)
	}
	return leaving
}

// draReservedForOthers reports whether the claim is reserved for a consumer
// which is not a leaving pod.
func draReservedForOthers(claim *resourceapi.ResourceClaim, leaving map[types.UID]*v1.Pod) bool {
	for _, consumer := range claim.Status.ReservedFor {
		if leaving[consumer.UID] == nil {
			return true
		}
	}
	return false
}

// draPipelinedDevices are the devices promised to the tasks pipelined in this
// session, so that two tasks do not wait for the same device.
type draPipelinedDevices struct {
	mu     sync.RWMutex
	byTask map[api.TaskID]draTaskPreAllocated
}

type draTaskPreAllocated struct {
	node      string
	allocated *structured.AllocatedState
}

func (p *draPipelinedDevices) set(task api.TaskID, node string, allocated *structured.AllocatedState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byTask == nil {
		p.byTask = map[api.TaskID]draTaskPreAllocated{}
	}
	p.byTask[task] = draTaskPreAllocated{node: node, allocated: allocated}
}

func (p *draPipelinedDevices) drop(task api.TaskID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.byTask, task)
}

// onNode returns the devices promised on node to tasks other than except.
func (p *draPipelinedDevices) onNode(node string, except api.TaskID) *structured.AllocatedState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	allocated := util.NewAllocatedState()
	for task, promised := range p.byTask {
		if promised.node == node && task != except {
			util.MergeAllocatedState(allocated, promised.allocated)
		}
	}
	return allocated
}

// promisedToOthers reports whether one of devices is promised on node to a
// task other than except.
func (p *draPipelinedDevices) promisedToOthers(node string, except api.TaskID, devices *structured.AllocatedState) bool {
	promised := p.onNode(node, except)
	promisedDevices := promised.AllocatedDevices.Clone()
	for sharedID := range promised.AllocatedSharedDeviceIDs {
		promisedDevices.Insert(sharedID.GetDeviceID())
	}
	for deviceID := range promised.AggregatedCapacity {
		promisedDevices.Insert(deviceID)
	}

	pickedDevices := devices.AllocatedDevices.Clone()
	for sharedID := range devices.AllocatedSharedDeviceIDs {
		pickedDevices.Insert(sharedID.GetDeviceID())
	}
	for deviceID := range devices.AggregatedCapacity {
		pickedDevices.Insert(deviceID)
	}
	return pickedDevices.Intersection(promisedDevices).Len() > 0
}

const draSimulationKey fwk.StateKey = "volcano.sh/dra-simulation"

// draSimulation are the pods with claims which a preemption dry run removed
// from the node. It is kept in the copy of the CycleState of the dry run.
type draSimulation struct {
	removed map[types.UID]*v1.Pod
}

// Clone implements fwk.StateData.
func (s *draSimulation) Clone() fwk.StateData {
	return &draSimulation{removed: maps.Clone(s.removed)}
}

func draSimulationOf(cs fwk.CycleState) *draSimulation {
	if v, err := cs.Read(draSimulationKey); err == nil {
		if s, ok := v.(*draSimulation); ok {
			return s
		}
	}
	return nil
}

// draSimulateRemove records that a preemption dry run removed the pod.
func draSimulateRemove(cs fwk.CycleState, pod *v1.Pod) {
	if len(pod.Spec.ResourceClaims) == 0 {
		return
	}
	sim := draSimulationOf(cs)
	if sim == nil {
		sim = &draSimulation{removed: map[types.UID]*v1.Pod{}}
		cs.Write(draSimulationKey, sim)
	}
	sim.removed[pod.UID] = pod
}

// draSimulateAdd undoes draSimulateRemove.
func draSimulateAdd(cs fwk.CycleState, pod *v1.Pod) {
	if sim := draSimulationOf(cs); sim != nil {
		delete(sim.removed, pod.UID)
	}
}

var (
	draCELCacheOnce sync.Once
	draCELCache     *cel.Cache
)

// draCELCache returns the cache of compiled CEL selectors for the allocator.
func (pp *PredicatesPlugin) draCELCache() *cel.Cache {
	draCELCacheOnce.Do(func() {
		draCELCache = cel.NewCache(10, cel.Features{
			EnableConsumableCapacity: pp.features.EnableDRAConsumableCapacity,
			EnableListTypeAttributes: pp.features.EnableDRAListTypeAttributes,
		})
	})
	return draCELCache
}
