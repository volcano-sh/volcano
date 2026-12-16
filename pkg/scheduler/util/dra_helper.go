/*
Copyright 2026 The Volcano Authors.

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

package util

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	corev1nodeaffinity "k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	k8sfeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/utils/ptr"

	"volcano.sh/volcano/pkg/scheduler/api"
)

const (
	// gatherAllocatedStateMaxRetries bounds the number of GatherAllocatedState retries.
	gatherAllocatedStateMaxRetries = 5
	// gatherAllocatedStateRetryInterval is the interval between two retries.
	gatherAllocatedStateRetryInterval = 20 * time.Millisecond
)

var (
	draCelCacheOnce sync.Once
	draCelCache     *cel.Cache
)

func draFeatures() feature.Features {
	return feature.Features{
		EnableDRAAdminAccess:               utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRAAdminAccess),
		EnableDRAPrioritizedList:           utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRAPrioritizedList),
		EnableDRAPartitionableDevices:      utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRAPartitionableDevices),
		EnableDRADeviceTaints:              utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRADeviceTaints),
		EnableDRADeviceBindingConditions:   utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRADeviceBindingConditions),
		EnableDRAResourceClaimDeviceStatus: utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRAResourceClaimDeviceStatus),
		EnableDRAConsumableCapacity:        utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRAConsumableCapacity),
	}
}

// DraIdleCheck validates whether the task's DRA device requirements can be satisfied on the
// node via the node.Idle path.
func DraIdleCheck(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, draManager fwk.SharedDRAManager) (*api.DRADeviceInfo, error) {
	// A nil draManager means DRA is disabled; the check degrades to a pass-through.
	if draManager == nil {
		return nil, nil
	}
	return checkFit(ctx, task, node, node.DraAllocated, draManager)
}

// FutureDRAIdleCheck validates whether the task's DRA device requirements can be satisfied on
// the node via the node.FutureIdle() path. victims, when non-empty, are preemption/reclaim
// victims selected but not yet evicted: their claim devices are simulated as released (on top
// of node.DraReleasing) so the check reflects the node state after all victims are evicted.
// The released set is computed by getVictimReleasedDevices, which deduplicates claims shared
// by multiple victims and skips every claim still referenced by a non-victim active task.
func FutureDRAIdleCheck(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, draManager fwk.SharedDRAManager, victims []*api.TaskInfo) (*api.DRADeviceInfo, error) {
	// A nil draManager means DRA is disabled; the check degrades to a pass-through.
	if draManager == nil {
		return nil, nil
	}
	base := node.DraAllocated.Clone()
	for _, v := range node.DraReleasing {
		base.Subtract(v)
	}
	if victims != nil {
		base.Subtract(getVictimReleasedDevices(node, victims))
	}
	base.Merge(node.DraPipelined)
	return checkFit(ctx, task, node, base, draManager)
}

// getVictimReleasedDevices aggregates the DRA devices that are actually released
// after the victims are evicted:
//  1. Deduplicate by claimKey: multiple victims may share the same resourceClaim
//     (e.g. together with the consumable capacity feature).
//  2. Eviction actually releases a claim's allocation only when every referrer of
//     the claim on the node is in the victims set.
func getVictimReleasedDevices(node *api.NodeInfo, victims []*api.TaskInfo) *api.DRADeviceInfo {
	devices := api.NewDRADeviceState()
	victimUIDs := make(map[api.TaskID]bool)
	claimKeys := make(map[string]bool)
	for _, victim := range victims {
		victimUIDs[victim.UID] = true
		for claimKey := range victim.DRAResourceClaimKeys {
			claimKeys[claimKey] = true
		}
	}
	for claimKey := range claimKeys {
		activeClaim, ok := node.DraActiveClaims[claimKey]
		if !ok {
			continue
		}
		releasable := true
		for taskId := range activeClaim.Refs {
			if _, ok := victimUIDs[taskId]; !ok {
				releasable = false
			}
		}
		if !releasable {
			continue
		}
		devices.Merge(api.DRADeviceStateFromAllocationResults(
			[]resourceapi.AllocationResult{*activeClaim.ResourceClaim.Status.Allocation},
			utilfeature.DefaultFeatureGate.Enabled(k8sfeatures.DRAConsumableCapacity)))
	}
	return devices
}

// checkFit is the core logic of the DRA validation.
func checkFit(
	ctx context.Context,
	task *api.TaskInfo,
	node *api.NodeInfo,
	allocatedState *api.DRADeviceInfo,
	draManager fwk.SharedDRAManager,
) (*api.DRADeviceInfo, error) {
	claimsToAllocate := make([]*resourceapi.ResourceClaim, 0, len(task.DRAResourceClaimKeys))
	for claimKey := range task.DRAResourceClaimKeys {
		activeClaim := node.DraActiveClaims[claimKey]
		if activeClaim == nil {
			resourceClaim, err := getResourceClaim(draManager, claimKey)
			if err != nil {
				return nil, err
			}
			activeClaim = &api.ActiveClaim{
				ResourceClaim: resourceClaim,
			}
		}
		if activeClaim.ResourceClaim.Status.Allocation != nil {
			if !claimAvailableOnNode(activeClaim.ResourceClaim, node.Node) {
				return nil, fmt.Errorf("task claim %s allocated on another node, does not match node %s", claimKey, node.Name)
			}
			continue
		}
		claimsToAllocate = append(claimsToAllocate, activeClaim.ResourceClaim)
	}

	if len(claimsToAllocate) == 0 {
		return nil, nil
	}

	allocator, err := newAllocator(ctx, allocatedState, node, draManager)
	if err != nil {
		return nil, err
	}

	results, err := allocator.Allocate(ctx, node.Node, claimsToAllocate)
	if err != nil {
		return nil, fmt.Errorf("DRA device allocation check failed: %w", err)
	}
	if results == nil {
		return nil, fmt.Errorf("node %s: %s for task %s/%s",
			node.Name, api.DRAInsufficientDevicesMessage, task.Namespace, task.Name)
	}

	return api.DRADeviceStateFromAllocationResults(results, draFeatures().EnableDRAConsumableCapacity), nil
}

func getResourceClaim(draManager fwk.SharedDRAManager, claimKey string) (*resourceapi.ResourceClaim, error) {
	ns, name, ok := splitClaimKey(claimKey)
	if !ok {
		return nil, fmt.Errorf("invalid task claim key %q", claimKey)
	}
	claim, err := draManager.ResourceClaims().Get(ns, name)
	if err != nil {
		return nil, fmt.Errorf("failed to get task claim %s: %w", claimKey, err)
	}
	return claim, nil
}

// splitClaimKey splits a claim key in "namespace/claimName" format into namespace and name.
func splitClaimKey(key string) (namespace, name string, ok bool) {
	idx := strings.Index(key, "/")
	if idx <= 0 || idx == len(key)-1 {
		return "", "", false
	}
	return key[:idx], key[idx+1:], true
}

// newAllocator creates an allocator from the node's allocated devices and the
// node's ResourceSlices.
func newAllocator(ctx context.Context, allocatedState *api.DRADeviceInfo, node *api.NodeInfo, draManager fwk.SharedDRAManager) (structured.Allocator, error) {
	allocator, err := structured.NewAllocator(ctx, dynamicresources.AllocatorFeatures(draFeatures()), structured.AllocatedState{
		AllocatedDevices:         allocatedState.Devices,
		AllocatedSharedDeviceIDs: allocatedState.SharedDevices,
		AggregatedCapacity:       allocatedState.AggregatedCapacity,
	},
		draManager.DeviceClasses(), node.DraSlices, sharedCELCache())
	if err != nil {
		return nil, fmt.Errorf("failed to create DRA allocator: %w", err)
	}
	return allocator, nil
}

// claimAvailableOnNode validates whether the allocated claim's node selector matches the given node.
func claimAvailableOnNode(claim *resourceapi.ResourceClaim, node *v1.Node) bool {
	if claim.Status.Allocation == nil {
		return true
	}
	if claim.Status.Allocation.NodeSelector == nil {
		return true
	}
	selector, err := corev1nodeaffinity.NewNodeSelector(claim.Status.Allocation.NodeSelector)
	if err != nil {
		klog.V(4).Infof("DRA check: failed to parse node selector for claim %s/%s: %v",
			claim.Namespace, claim.Name, err)
		return false
	}
	return selector.Match(node)
}

// BuildDRASnapshot performs one DRA accounting snapshot build and writes the
// results directly into the session nodes (nodeInfo):
//  1. GatherAllocatedState obtains the cluster-wide allocated DRA resources
//     (bounded retries, see gatherAllocatedStateMaxRetries);
//  2. List the cluster ResourceSlices and map the allocated DRA resources from
//     step 1 onto the nodes;
//  3. Gather all active ResourceClaims in the cluster (including in-flight
//     allocations), and build the referencing (non-Pending) tasks of each
//     ResourceClaim per node;
//  4. Compute DraReleasing for each node.
func BuildDRASnapshot(mgr fwk.SharedDRAManager, nodes map[string]*api.NodeInfo) error {
	if mgr == nil {
		return nil
	}

	// Gather the cluster-wide allocated DRA resources.
	allocatedState, err := gatherAllocatedState(mgr)
	if err != nil {
		return err
	}

	// List the ResourceSlices.
	resourceSlices, err := mgr.ResourceSlices().ListWithDeviceTaintRules()
	if err != nil {
		return fmt.Errorf("failed to get ResourceSlices: %w", err)
	}

	// Gather the active ResourceClaims (including in-flight allocations).
	activeClaims, err := gatherActiveClaims(mgr)
	if err != nil {
		return err
	}

	nSlices := nodeSlices{
		slices: resourceSlices,
	}
	nSlices.buildLocalDevices()

	for _, ni := range nodes {
		ni.DraSlices = nSlices.forNode(ni.Name)
		ni.ComputeAllocatedState(allocatedState)
		ni.ComputeActiveClaimRefs(activeClaims, nSlices.localDevicesByNode[ni.Name])
		ni.ComputeDraReleasing()
	}
	return nil
}

// sharedCELCache returns the process-wide shared DRA CEL compilation cache.
func sharedCELCache() *cel.Cache {
	draCelCacheOnce.Do(func() {
		draCelCache = cel.NewCache(10, cel.Features{EnableConsumableCapacity: draFeatures().EnableDRAConsumableCapacity})
	})
	return draCelCache
}

// gatherAllocatedState collects the cluster-wide allocated DRA resources, with
// bounded retries on conflicting concurrent modification errors.
func gatherAllocatedState(mgr fwk.SharedDRAManager) (*structured.AllocatedState, error) {
	for attempt := 0; attempt < gatherAllocatedStateMaxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(gatherAllocatedStateRetryInterval)
		}
		state, err := mgr.ResourceClaims().GatherAllocatedState()
		if err != nil {
			if strings.Contains(err.Error(), "conflicting concurrent modification") {
				klog.V(4).Info("Conflicting modification during GatherAllocatedState, trying again")
				continue
			}
			return nil, err
		}
		if state == nil {
			return nil, errors.New("nil allocated state")
		}
		return state, nil
	}
	return nil, fmt.Errorf("failed to gather DRA allocated state")
}

// gatherActiveClaims collects all active claims (status.Allocation != nil) in the
// cluster, including in-flight ones.
func gatherActiveClaims(mgr fwk.SharedDRAManager) (map[string]*api.ActiveClaim, error) {
	claims, err := mgr.ResourceClaims().List()
	if err != nil {
		return nil, fmt.Errorf("failed to list ResourceClaims: %w", err)
	}
	activeClaims := make(map[string]*api.ActiveClaim)
	for _, claim := range claims {
		if claim == nil {
			continue
		}
		activeClaim := claim
		claimKey := claim.Namespace + "/" + claim.Name
		if claim.Status.Allocation == nil {
			// Fill in the in-flight allocation: modify only a copy, never pollute the
			// informer-cached object.
			result := mgr.ResourceClaims().GetPendingAllocation(claim.UID)
			if result == nil {
				continue
			}
			activeClaim = claim.DeepCopy()
			activeClaim.Status.Allocation = result
		}
		activeClaims[claimKey] = &api.ActiveClaim{
			ResourceClaim: activeClaim,
			Refs:          make(map[api.TaskID]bool),
		}
	}
	return activeClaims, nil
}

// nodeSlices lazily indexes PreFilter's ResourceSlices by node on first use,
// avoiding the indexing cost when preemption never runs. Each index is built
// once and only read afterwards, so concurrent Filter calls need no locking.
type nodeSlices struct {
	slices []*resourceapi.ResourceSlice

	indexOnce sync.Once
	// byPool has all slices of each pool, of every generation. nodePools
	// has the pools with a slice for a node via spec.nodeName, sharedPools
	// those with a slice without spec.nodeName.
	byPool      map[poolID][]*resourceapi.ResourceSlice
	nodePools   map[string]sets.Set[poolID]
	sharedPools sets.Set[poolID]

	// devicesOnce is separate from indexOnce because Filter on a node with a
	// hold only needs forNode, and building the devices of every node there
	// would be wasted.
	devicesOnce sync.Once
	// localDevicesByNode holds the IDs of the devices restricted to each
	// node, either via slice-level spec.nodeName or device-level nodeName
	// under PerDeviceNodeSelection, in the latest generation of each pool.
	localDevicesByNode map[string]sets.Set[structured.DeviceID]
}

type poolID struct {
	driver, pool string
}

func (s *nodeSlices) buildIndex() {
	s.indexOnce.Do(func() {
		s.byPool = make(map[poolID][]*resourceapi.ResourceSlice)
		s.nodePools = make(map[string]sets.Set[poolID])
		s.sharedPools = sets.New[poolID]()
		for _, slice := range s.slices {
			id := poolID{driver: slice.Spec.Driver, pool: slice.Spec.Pool.Name}
			s.byPool[id] = append(s.byPool[id], slice)
			nodeName := ptr.Deref(slice.Spec.NodeName, "")
			if nodeName == "" {
				s.sharedPools.Insert(id)
				continue
			}
			if s.nodePools[nodeName] == nil {
				s.nodePools[nodeName] = sets.New[poolID]()
			}
			s.nodePools[nodeName].Insert(id)
		}
	})
}

// forNode returns all slices of the pools which have a slice for nodeName or a
// slice without spec.nodeName. Pools are returned whole because the allocator
// checks the completeness and the generation of a pool against all of its
// slices. Leaving out the pools of other nodes keeps per-node allocators small.
func (s *nodeSlices) forNode(nodeName string) []*resourceapi.ResourceSlice {
	s.buildIndex()
	var result []*resourceapi.ResourceSlice
	for id := range s.nodePools[nodeName].Union(s.sharedPools) {
		result = append(result, s.byPool[id]...)
	}
	return result
}

// buildLocalDevices build the local devices only of the nodes being checked (nodePools plus
// PerDeviceNodeSelection slices) instead of every node.
func (s *nodeSlices) buildLocalDevices() {
	s.devicesOnce.Do(func() {
		// The allocator only uses each pool's latest generation, so ignore
		// older slices.
		latest := make(map[poolID]int64)
		for _, slice := range s.slices {
			id := poolID{driver: slice.Spec.Driver, pool: slice.Spec.Pool.Name}
			latest[id] = max(latest[id], slice.Spec.Pool.Generation)
		}
		s.localDevicesByNode = make(map[string]sets.Set[structured.DeviceID])
		for _, slice := range s.slices {
			if slice.Spec.Pool.Generation < latest[poolID{driver: slice.Spec.Driver, pool: slice.Spec.Pool.Name}] {
				continue
			}
			sliceNodeName := ptr.Deref(slice.Spec.NodeName, "")
			if sliceNodeName == "" && !ptr.Deref(slice.Spec.PerDeviceNodeSelection, false) {
				continue
			}
			for _, device := range slice.Spec.Devices {
				nodeName := sliceNodeName
				if nodeName == "" {
					nodeName = ptr.Deref(device.NodeName, "")
				}
				if nodeName == "" {
					continue
				}
				devices := s.localDevicesByNode[nodeName]
				if devices == nil {
					devices = sets.New[structured.DeviceID]()
					s.localDevicesByNode[nodeName] = devices
				}
				devices.Insert(structured.MakeDeviceID(slice.Spec.Driver, slice.Spec.Pool.Name, device.Name))
			}
		}
	})
}
