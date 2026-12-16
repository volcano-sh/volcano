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
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/structured"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/utils/ptr"

	"volcano.sh/volcano/pkg/scheduler/api"
)

// conflictingModificationErr matches the marker that gatherAllocatedState retries on.
var conflictingModificationErr = errors.New("Operation cannot be fulfilled: conflicting concurrent modification")

// fakeClaimTracker implements fwk.ResourceClaimTracker with only the methods
// exercised by the DRA preemption paths.
type fakeClaimTracker struct {
	claims      map[string]*resourceapi.ResourceClaim
	gatherState *structured.AllocatedState
	gatherErr   error

	// list, when non-nil, replaces the claims map as the result of List, so
	// tests can feed nil entries. listErr fails List directly.
	list    []*resourceapi.ResourceClaim
	listErr error

	// pending holds in-flight allocations returned by GetPendingAllocation.
	pending map[types.UID]*resourceapi.AllocationResult

	// gatherErrs are returned, in order, by the first len(gatherErrs)
	// GatherAllocatedState calls; gatherCalls counts all invocations.
	gatherErrs  []error
	gatherCalls int
}

func (f *fakeClaimTracker) List() ([]*resourceapi.ResourceClaim, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.list != nil {
		return f.list, nil
	}
	result := make([]*resourceapi.ResourceClaim, 0, len(f.claims))
	for _, claim := range f.claims {
		result = append(result, claim)
	}
	return result, nil
}

func (f *fakeClaimTracker) Get(namespace, claimName string) (*resourceapi.ResourceClaim, error) {
	claim, found := f.claims[namespace+"/"+claimName]
	if !found {
		return nil, fmt.Errorf("resource claim %s/%s not found", namespace, claimName)
	}
	return claim, nil
}

func (f *fakeClaimTracker) ListAllAllocatedDevices() (sets.Set[structured.DeviceID], error) {
	return sets.New[structured.DeviceID](), nil
}

func (f *fakeClaimTracker) GatherAllocatedState() (*structured.AllocatedState, error) {
	f.gatherCalls++
	if f.gatherCalls <= len(f.gatherErrs) {
		return nil, f.gatherErrs[f.gatherCalls-1]
	}
	if f.gatherErr != nil {
		return nil, f.gatherErr
	}
	return f.gatherState, nil
}

func (f *fakeClaimTracker) AssumeClaimAfterAPICall(*resourceapi.ResourceClaim) error { return nil }
func (f *fakeClaimTracker) SignalClaimPendingAllocation(types.UID, *resourceapi.ResourceClaim) error {
	return nil
}
func (f *fakeClaimTracker) GetPendingAllocation(uid types.UID) *resourceapi.AllocationResult {
	return f.pending[uid]
}
func (f *fakeClaimTracker) MaybeRemoveClaimPendingAllocation(types.UID, bool) bool { return false }
func (f *fakeClaimTracker) AssumedClaimRestore(string, string)                     {}

// fakeSliceLister implements fwk.ResourceSliceLister.
type fakeSliceLister struct {
	slices []*resourceapi.ResourceSlice
}

func (f *fakeSliceLister) ListWithDeviceTaintRules() ([]*resourceapi.ResourceSlice, error) {
	return f.slices, nil
}

// fakeClassLister implements fwk.DeviceClassLister.
type fakeClassLister struct{}

func (f *fakeClassLister) List() ([]*resourceapi.DeviceClass, error) { return nil, nil }
func (f *fakeClassLister) Get(string) (*resourceapi.DeviceClass, error) {
	return nil, fmt.Errorf("not found")
}

// fakeDRAManager implements fwk.SharedDRAManager.
type fakeDRAManager struct {
	claims  *fakeClaimTracker
	slices  *fakeSliceLister
	classes *fakeClassLister
}

func (f *fakeDRAManager) ResourceClaims() fwk.ResourceClaimTracker { return f.claims }
func (f *fakeDRAManager) ResourceSlices() fwk.ResourceSliceLister  { return f.slices }
func (f *fakeDRAManager) DeviceClasses() fwk.DeviceClassLister     { return f.classes }
func (f *fakeDRAManager) DeviceClassResolver() fwk.DeviceClassResolver {
	return nil
}
func (f *fakeDRAManager) PodGroups() fwk.PodGroupLister { return nil }

func newFakeDRAManager(claims map[string]*resourceapi.ResourceClaim) *fakeDRAManager {
	return &fakeDRAManager{
		claims:  &fakeClaimTracker{claims: claims, gatherState: &structured.AllocatedState{}},
		slices:  &fakeSliceLister{},
		classes: &fakeClassLister{},
	}
}

// newAllocatedClaim builds an allocated claim whose node selector (if any) matches the
// given topology label.
func newAllocatedClaim(namespace, name string, reservedFor []types.UID, matchLabels map[string]string) *resourceapi.ResourceClaim {
	refs := make([]resourceapi.ResourceClaimConsumerReference, 0, len(reservedFor))
	for _, uid := range reservedFor {
		refs = append(refs, resourceapi.ResourceClaimConsumerReference{UID: uid})
	}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{},
		},
	}
	if matchLabels != nil {
		claim.Status.Allocation.NodeSelector = &v1.NodeSelector{
			NodeSelectorTerms: []v1.NodeSelectorTerm{{
				MatchExpressions: []v1.NodeSelectorRequirement{{
					Key:      "topology",
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{matchLabels["topology"]},
				}},
			}},
		}
	}
	claim.Status.ReservedFor = refs
	return claim
}

func newDRATestTask(uid types.UID, claimKeys ...string) *api.TaskInfo {
	draClaimKeys := make(map[string]bool, len(claimKeys))
	for _, key := range claimKeys {
		draClaimKeys[key] = true
	}
	return &api.TaskInfo{
		UID:                  api.TaskID(uid),
		Namespace:            "default",
		Name:                 string(uid),
		Pod:                  &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: string(uid), UID: uid}},
		DRAResourceClaimKeys: draClaimKeys,
	}
}

func newDRATestNode(name string, labels map[string]string) *api.NodeInfo {
	return &api.NodeInfo{
		Name: name,
		Node: &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}},
	}
}

func TestIdleCheckNilManager(t *testing.T) {
	task := newDRATestTask(types.UID("t1"), "default/claim1")
	results, err := DraIdleCheck(context.TODO(), task, newDRATestNode("n1", nil), nil)
	if err != nil || results != nil {
		t.Fatalf("nil manager must degrade to a pass-through, got results=%v err=%v", results, err)
	}
}

func TestIdleCheckErrorPaths(t *testing.T) {
	t.Run("claim does not exist", func(t *testing.T) {
		manager := newFakeDRAManager(map[string]*resourceapi.ResourceClaim{})
		_, err := DraIdleCheck(context.TODO(), newDRATestTask(types.UID("t1"), "default/missing"), newDRATestNode("n1", nil), manager)
		if err == nil {
			t.Fatal("expected an error, got nil")
		}
	})

	t.Run("claim allocated on another node", func(t *testing.T) {
		claim := newAllocatedClaim("default", "claim1", nil, map[string]string{"topology": "rack2"})
		manager := newFakeDRAManager(map[string]*resourceapi.ResourceClaim{"default/claim1": claim})
		_, err := DraIdleCheck(context.TODO(), newDRATestTask(types.UID("t1"), "default/claim1"),
			newDRATestNode("n1", map[string]string{"topology": "rack1"}), manager)
		if err == nil {
			t.Fatal("expected an error, got nil")
		}
	})

	t.Run("allocated claims pass without touching the allocator", func(t *testing.T) {
		claim := newAllocatedClaim("default", "claim1", nil, map[string]string{"topology": "rack1"})
		manager := newFakeDRAManager(map[string]*resourceapi.ResourceClaim{"default/claim1": claim})
		task := newDRATestTask(types.UID("t1"), "default/claim1")
		results, err := DraIdleCheck(context.TODO(), task, newDRATestNode("n1", map[string]string{"topology": "rack1"}), manager)
		if err != nil {
			t.Fatalf("expected the check to pass, got %v", err)
		}
		if results != nil {
			t.Fatalf("allocated claims need no re-allocation, expected nil results, got %v", results)
		}
		if task.DRAPreAllocatedDevices != nil {
			t.Fatal("allocator was not invoked, expected DRAPreAllocatedDevices to stay nil")
		}
	})
}

func TestFutureIdleCheck(t *testing.T) {
	t.Run("allocated claims pass with victims carrying nil devices", func(t *testing.T) {
		claim := newAllocatedClaim("default", "claim1", nil, map[string]string{"topology": "rack1"})
		manager := newFakeDRAManager(map[string]*resourceapi.ResourceClaim{"default/claim1": claim})
		node := newDRATestNode("n1", map[string]string{"topology": "rack1"})
		node.DraReleasing = make(map[string]*api.DRADeviceInfo)
		node.DraPipelined = api.NewDRADeviceState()
		victim := newDRATestTask(types.UID("victim"))
		results, err := FutureDRAIdleCheck(context.TODO(), newDRATestTask(types.UID("t1"), "default/claim1"), node, manager, []*api.TaskInfo{victim})
		if err != nil {
			t.Fatalf("expected the check to pass, got %v", err)
		}
		if results != nil {
			t.Fatalf("allocated claims need no re-allocation, expected nil results, got %v", results)
		}
	})

	t.Run("claim does not exist", func(t *testing.T) {
		manager := newFakeDRAManager(map[string]*resourceapi.ResourceClaim{})
		node := newDRATestNode("n1", nil)
		node.DraReleasing = make(map[string]*api.DRADeviceInfo)
		node.DraPipelined = api.NewDRADeviceState()
		_, err := FutureDRAIdleCheck(context.TODO(), newDRATestTask(types.UID("t1"), "default/missing"), node, manager, nil)
		if err == nil {
			t.Fatal("expected an error, got nil")
		}
	})

	t.Run("nil manager degrades to a pass-through", func(t *testing.T) {
		results, err := FutureDRAIdleCheck(context.TODO(), newDRATestTask(types.UID("t1"), "default/claim1"), newDRATestNode("n1", nil), nil, nil)
		if err != nil || results != nil {
			t.Fatalf("nil manager must degrade to a pass-through, got results=%v err=%v", results, err)
		}
	})
}

func TestClaimAvailableOnNode(t *testing.T) {
	node := newDRATestNode("n1", map[string]string{"topology": "rack1"}).Node

	buildClaim := func(values []string, operator v1.NodeSelectorOperator) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			Status: resourceapi.ResourceClaimStatus{
				Allocation: &resourceapi.AllocationResult{
					NodeSelector: &v1.NodeSelector{
						NodeSelectorTerms: []v1.NodeSelectorTerm{{
							MatchExpressions: []v1.NodeSelectorRequirement{{
								Key: "topology", Operator: operator, Values: values,
							}},
						}},
					},
				},
			},
		}
	}

	tests := []struct {
		name     string
		claim    *resourceapi.ResourceClaim
		expected bool
	}{
		{name: "unallocated claim is available", claim: &resourceapi.ResourceClaim{}, expected: true},
		{name: "allocation without node selector is available", claim: newAllocatedClaim("d", "c", nil, nil), expected: true},
		{name: "selector matches", claim: buildClaim([]string{"rack1"}, v1.NodeSelectorOpIn), expected: true},
		{name: "selector does not match", claim: buildClaim([]string{"rack2"}, v1.NodeSelectorOpIn), expected: false},
		{name: "invalid selector is unavailable", claim: buildClaim([]string{"rack1"}, "InvalidOp"), expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := claimAvailableOnNode(tt.claim, node); got != tt.expected {
				t.Fatalf("expected %v, got %v", tt.expected, got)
			}
		})
	}
}

func TestGetVictimReleasedDevices(t *testing.T) {
	deviceOf := func(driver, pool, device string) structured.DeviceID {
		return structured.MakeDeviceID(driver, pool, device)
	}

	claimA := allocatedClaimWithDevice("default", "claim-a", "gpu.com", "pool-a", "device-0")
	claimShared := allocatedClaimWithDevice("default", "claim-shared", "gpu.com", "pool-a", "device-1")

	tests := []struct {
		name     string
		claims   map[string]*api.ActiveClaim
		victims  []*api.TaskInfo
		released []structured.DeviceID
	}{
		{
			name: "claim whose referrers are all victims is released",
			claims: map[string]*api.ActiveClaim{
				"default/claim-a": {ResourceClaim: claimA, Refs: map[api.TaskID]bool{"v1": true}},
			},
			victims:  []*api.TaskInfo{newDRATestTask(types.UID("v1"), "default/claim-a")},
			released: []structured.DeviceID{deviceOf("gpu.com", "pool-a", "device-0")},
		},
		{
			name: "claim still referenced by a non-victim task is not released",
			claims: map[string]*api.ActiveClaim{
				"default/claim-shared": {ResourceClaim: claimShared, Refs: map[api.TaskID]bool{"v1": true, "other": true}},
			},
			victims:  []*api.TaskInfo{newDRATestTask(types.UID("v1"), "default/claim-shared")},
			released: nil,
		},
		{
			name: "claim shared by several victims is released once",
			claims: map[string]*api.ActiveClaim{
				"default/claim-shared": {ResourceClaim: claimShared, Refs: map[api.TaskID]bool{"v1": true, "v2": true}},
			},
			victims: []*api.TaskInfo{
				newDRATestTask(types.UID("v1"), "default/claim-shared"),
				newDRATestTask(types.UID("v2"), "default/claim-shared"),
			},
			released: []structured.DeviceID{deviceOf("gpu.com", "pool-a", "device-1")},
		},
		{
			name:     "claim unknown to the node is skipped",
			claims:   map[string]*api.ActiveClaim{},
			victims:  []*api.TaskInfo{newDRATestTask(types.UID("v1"), "default/missing")},
			released: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := newDRATestNode("n1", nil)
			node.DraActiveClaims = tt.claims
			devices := getVictimReleasedDevices(node, tt.victims)

			if tt.released == nil {
				assert.Equal(t, 0, devices.Devices.Len(), "no device should be released")
				return
			}
			assert.Equal(t, len(tt.released), devices.Devices.Len(),
				"a shared claim's devices must appear exactly once")
			for _, id := range tt.released {
				assert.True(t, devices.Devices.Has(id))
			}
		})
	}
}

// allocatedClaimWithDevice builds an allocated claim holding one exclusive device.
func allocatedClaimWithDevice(namespace, name, driver, pool, device string) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{
						Request: "req", Driver: driver, Pool: pool, Device: device,
					}},
				},
			},
		},
	}
}

// draSnapshotTask builds a task on the node carrying the given DRA claim keys.
func draSnapshotTask(name, nodeName string, status api.TaskStatus, claimKeys ...string) *api.TaskInfo {
	pod := BuildPod("default", name, nodeName, v1.PodRunning, api.BuildResourceList("100m", "100Mi"), "pg", nil, nil)
	pod.UID = types.UID(name)
	task := api.NewTaskInfo(pod)
	task.Status = status
	task.DRAResourceClaimKeys = make(map[string]bool, len(claimKeys))
	for _, key := range claimKeys {
		task.DRAResourceClaimKeys[key] = true
	}
	return task
}

func TestGatherAllocatedState(t *testing.T) {
	state := &structured.AllocatedState{AllocatedDevices: sets.New[structured.DeviceID]()}

	tests := []struct {
		name          string
		gatherState   *structured.AllocatedState
		gatherErr     error
		gatherErrs    []error
		expectedCalls int
		expectErr     string
	}{
		{
			name:          "conflicting modification is retried until success",
			gatherState:   state,
			gatherErrs:    []error{conflictingModificationErr, conflictingModificationErr},
			expectedCalls: 3,
		},
		{
			name:          "persistent conflicts fail after the retry bound",
			gatherErr:     conflictingModificationErr,
			expectedCalls: gatherAllocatedStateMaxRetries,
			expectErr:     "failed to gather DRA allocated state",
		},
		{
			name:          "non-conflict error is returned without retry",
			gatherErr:     errors.New("connection refused"),
			expectedCalls: 1,
			expectErr:     "connection refused",
		},
		{
			name:          "nil state is an error",
			gatherState:   nil,
			expectedCalls: 1,
			expectErr:     "nil allocated state",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newFakeDRAManager(nil)
			manager.claims.gatherState = tt.gatherState
			manager.claims.gatherErr = tt.gatherErr
			manager.claims.gatherErrs = tt.gatherErrs

			got, err := gatherAllocatedState(manager)
			if tt.expectErr != "" {
				require.ErrorContains(t, err, tt.expectErr)
			} else {
				require.NoError(t, err)
				assert.Same(t, tt.gatherState, got)
			}
			assert.Equal(t, tt.expectedCalls, manager.claims.gatherCalls)
		})
	}
}

func TestGatherActiveClaims(t *testing.T) {
	pendingUID := types.UID("inflight-claim-uid")
	pendingAllocation := &resourceapi.AllocationResult{}

	allocated := allocatedClaimWithDevice("default", "allocated", "gpu.com", "pool-a", "device-0")
	inflight := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "inflight", UID: pendingUID},
	}
	waiting := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "waiting", UID: types.UID("waiting-uid")},
	}

	t.Run("list error is propagated", func(t *testing.T) {
		manager := newFakeDRAManager(nil)
		manager.claims.listErr = errors.New("informer broken")
		_, err := gatherActiveClaims(manager)
		assert.ErrorContains(t, err, "failed to list ResourceClaims")
	})

	t.Run("claims are classified by allocation state", func(t *testing.T) {
		manager := newFakeDRAManager(nil)
		manager.claims.list = []*resourceapi.ResourceClaim{allocated, inflight, waiting, nil}
		manager.claims.pending = map[types.UID]*resourceapi.AllocationResult{pendingUID: pendingAllocation}

		activeClaims, err := gatherActiveClaims(manager)
		require.NoError(t, err)

		// The already allocated claim is adopted as-is.
		require.Contains(t, activeClaims, "default/allocated")
		assert.Same(t, allocated, activeClaims["default/allocated"].ResourceClaim)
		assert.NotNil(t, activeClaims["default/allocated"].Refs)

		// The in-flight claim is adopted on a copy with the pending allocation filled in;
		// the informer-cached object must stay untouched.
		require.Contains(t, activeClaims, "default/inflight")
		assert.NotSame(t, inflight, activeClaims["default/inflight"].ResourceClaim)
		assert.Same(t, pendingAllocation, activeClaims["default/inflight"].ResourceClaim.Status.Allocation)
		assert.Nil(t, inflight.Status.Allocation)

		// A claim with neither an allocation nor a pending one is not active.
		assert.NotContains(t, activeClaims, "default/waiting")
	})
}

func TestBuildDRASnapshot(t *testing.T) {
	slice := buildResourceSlice("slice-a", "gpu.com", "pool-a", 1, ptr.To("node-a"), false,
		resourceapi.Device{Name: "device-0"}, resourceapi.Device{Name: "device-1"})

	manager := newFakeDRAManager(map[string]*resourceapi.ResourceClaim{
		"default/claim1": allocatedClaimWithDevice("default", "claim1", "gpu.com", "pool-a", "device-0"),
		"default/claim2": allocatedClaimWithDevice("default", "claim2", "gpu.com", "pool-a", "device-1"),
	})
	manager.slices.slices = []*resourceapi.ResourceSlice{slice}
	manager.claims.gatherState = &structured.AllocatedState{
		AllocatedDevices: sets.New(
			structured.MakeDeviceID("gpu.com", "pool-a", "device-0"),
			structured.MakeDeviceID("gpu.com", "pool-a", "device-1"),
		),
		AllocatedSharedDeviceIDs: sets.New[structured.SharedDeviceID](),
		AggregatedCapacity:       structured.NewConsumedCapacityCollection(),
	}

	node := api.NewNodeInfo(BuildNode("node-a",
		api.BuildResourceList("8", "8Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), nil))
	runningTask := draSnapshotTask("running", "node-a", api.Running, "default/claim1")
	releasingTask := draSnapshotTask("releasing", "node-a", api.Releasing, "default/claim2")
	require.NoError(t, node.AddTask(runningTask))
	require.NoError(t, node.AddTask(releasingTask))

	require.NoError(t, BuildDRASnapshot(manager, map[string]*api.NodeInfo{"node-a": node}))

	// ResourceSlices and allocated devices are mapped onto the node.
	require.Len(t, node.DraSlices, 1)
	assert.Equal(t, "slice-a", node.DraSlices[0].Name)
	assert.True(t, node.DraAllocated.Devices.Has(structured.MakeDeviceID("gpu.com", "pool-a", "device-0")))
	assert.True(t, node.DraAllocated.Devices.Has(structured.MakeDeviceID("gpu.com", "pool-a", "device-1")))

	// Both claims are recorded with their referencing tasks.
	require.Contains(t, node.DraActiveClaims, "default/claim1")
	assert.True(t, node.DraActiveClaims["default/claim1"].Refs[runningTask.UID])
	require.Contains(t, node.DraActiveClaims, "default/claim2")

	// The releasing task drops the claim's last reference, moving its devices into
	// DraReleasing; the running task's claim stays referenced and is not released.
	assert.Empty(t, node.DraActiveClaims["default/claim2"].Refs)
	assert.Contains(t, node.DraReleasing, "default/claim2")
	assert.NotContains(t, node.DraReleasing, "default/claim1")
}

func TestBuildDRASnapshotNilManager(t *testing.T) {
	assert.NoError(t, BuildDRASnapshot(nil, nil))
}

func TestSharedCELCache(t *testing.T) {
	assert.Same(t, sharedCELCache(), sharedCELCache())
}

// buildResourceSlice builds a ResourceSlice of the given driver/pool/generation.
// nodeName pins the whole slice to a node; perDeviceNodeSelection enables
// device-level node selection via Device.NodeName.
func buildResourceSlice(name, driver, pool string, generation int64, nodeName *string, perDeviceNodeSelection bool, devices ...resourceapi.Device) *resourceapi.ResourceSlice {
	return &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:                 driver,
			Pool:                   resourceapi.ResourcePool{Name: pool, Generation: generation},
			NodeName:               nodeName,
			PerDeviceNodeSelection: ptr.To(perDeviceNodeSelection),
			Devices:                devices,
		},
	}
}

func sliceNames(slices []*resourceapi.ResourceSlice) []string {
	names := make([]string, 0, len(slices))
	for _, slice := range slices {
		names = append(names, slice.Name)
	}
	return names
}

func TestNodeSlicesForNode(t *testing.T) {
	nodeA := ptr.To("node-a")
	tests := []struct {
		name     string
		slices   []*resourceapi.ResourceSlice
		node     string
		expected []string
	}{
		{
			name: "node bound pool is returned for its node only",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-a", "gpu.com", "pool-a", 1, nodeA, false),
				buildResourceSlice("slice-b", "gpu.com", "pool-b", 1, ptr.To("node-b"), false),
			},
			node:     "node-a",
			expected: []string{"slice-a"},
		},
		{
			name: "shared pool without node name is visible to every node",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-shared", "gpu.com", "pool-shared", 1, nil, false),
			},
			node:     "node-b",
			expected: []string{"slice-shared"},
		},
		{
			name: "all generations of a visible pool are returned whole",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-a-gen1", "gpu.com", "pool-a", 1, nodeA, false),
				buildResourceSlice("slice-a-gen2", "gpu.com", "pool-a", 2, nodeA, false),
			},
			node:     "node-a",
			expected: []string{"slice-a-gen1", "slice-a-gen2"},
		},
		{
			name: "node and shared pools are merged for the node",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-a", "gpu.com", "pool-a", 1, nodeA, false),
				buildResourceSlice("slice-shared", "gpu.com", "pool-shared", 1, nil, false),
				buildResourceSlice("slice-b", "gpu.com", "pool-b", 1, ptr.To("node-b"), false),
			},
			node:     "node-a",
			expected: []string{"slice-a", "slice-shared"},
		},
		{
			name:     "no slices yields no result",
			slices:   nil,
			node:     "node-a",
			expected: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &nodeSlices{slices: tt.slices}
			assert.ElementsMatch(t, tt.expected, sliceNames(s.forNode(tt.node)))
		})
	}
}

func TestNodeSlicesBuildLocalDevices(t *testing.T) {
	deviceOn := func(name, node string) resourceapi.Device {
		return resourceapi.Device{Name: name, NodeName: ptr.To(node)}
	}
	device := func(name string) resourceapi.Device {
		return resourceapi.Device{Name: name}
	}

	tests := []struct {
		name     string
		slices   []*resourceapi.ResourceSlice
		expected map[string][]structured.DeviceID
	}{
		{
			name: "slice level node name makes every device local to that node",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-a", "gpu.com", "pool-a", 1, ptr.To("node-a"), false, device("device-0"), device("device-1")),
			},
			expected: map[string][]structured.DeviceID{
				"node-a": {
					structured.MakeDeviceID("gpu.com", "pool-a", "device-0"),
					structured.MakeDeviceID("gpu.com", "pool-a", "device-1"),
				},
			},
		},
		{
			name: "per-device node selection uses the device node name",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-shared", "gpu.com", "pool-shared", 1, nil, true,
					deviceOn("device-0", "node-a"), deviceOn("device-1", "node-b")),
			},
			expected: map[string][]structured.DeviceID{
				"node-a": {structured.MakeDeviceID("gpu.com", "pool-shared", "device-0")},
				"node-b": {structured.MakeDeviceID("gpu.com", "pool-shared", "device-1")},
			},
		},
		{
			name: "devices without any node restriction are ignored",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-shared", "gpu.com", "pool-shared", 1, nil, true, device("device-0")),
			},
			expected: map[string][]structured.DeviceID{},
		},
		{
			name: "only the latest pool generation contributes devices",
			slices: []*resourceapi.ResourceSlice{
				buildResourceSlice("slice-a-gen1", "gpu.com", "pool-a", 1, ptr.To("node-a"), false, device("device-stale")),
				buildResourceSlice("slice-a-gen2", "gpu.com", "pool-a", 2, ptr.To("node-a"), false, device("device-fresh")),
			},
			expected: map[string][]structured.DeviceID{
				"node-a": {structured.MakeDeviceID("gpu.com", "pool-a", "device-fresh")},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &nodeSlices{slices: tt.slices}
			s.buildLocalDevices()
			assert.Equal(t, len(tt.expected), len(s.localDevicesByNode))
			for node, devices := range tt.expected {
				assert.ElementsMatch(t, devices, s.localDevicesByNode[node].UnsortedList(),
					"devices of node %s", node)
			}
		})
	}
}
