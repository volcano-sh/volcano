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

package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/utils/ptr"
)

var (
	draTestDeviceA = structured.MakeDeviceID("gpu.com", "pool-a", "device-0")
	draTestDeviceB = structured.MakeDeviceID("gpu.com", "pool-a", "device-1")
)

// draTestCapacity returns a state carrying a single consumed-capacity entry.
func draTestCapacity(deviceID structured.DeviceID, dimension resourceapi.QualifiedName, quantity string) *DRADeviceInfo {
	state := NewDRADeviceState()
	state.AggregatedCapacity.Insert(structured.NewDeviceConsumedCapacity(deviceID,
		map[resourceapi.QualifiedName]resource.Quantity{dimension: resource.MustParse(quantity)}))
	return state
}

func draTestShareID(name string) *types.UID {
	uid := types.UID(name)
	return &uid
}

func draTestDeviceResult(deviceID structured.DeviceID) resourceapi.DeviceRequestAllocationResult {
	return resourceapi.DeviceRequestAllocationResult{
		Request: "req",
		Driver:  deviceID.Driver.String(),
		Pool:    deviceID.Pool.String(),
		Device:  deviceID.Device.String(),
	}
}

func TestDRADeviceInfoMerge(t *testing.T) {
	t.Run("nil receiver or nil other is a no-op", func(t *testing.T) {
		var nilState *DRADeviceInfo
		// Must not panic on either side being nil.
		nilState.Merge(NewDRADeviceState())
		state := NewDRADeviceState()
		state.Merge(nil)
		assert.Equal(t, NewDRADeviceState(), state)
	})

	t.Run("devices and shared devices form a union", func(t *testing.T) {
		state := NewDRADeviceState()
		state.Devices.Insert(draTestDeviceA)

		other := NewDRADeviceState()
		other.Devices.Insert(draTestDeviceB)
		other.SharedDevices.Insert(structured.MakeSharedDeviceID(draTestDeviceB, draTestShareID("share-1")))

		state.Merge(other)

		assert.True(t, state.Devices.HasAll(draTestDeviceA, draTestDeviceB))
		assert.Equal(t, 1, state.SharedDevices.Len())
	})

	t.Run("capacities of the same device are aggregated", func(t *testing.T) {
		state := draTestCapacity(draTestDeviceA, "gpu.com/memory", "1Gi")
		state.Merge(draTestCapacity(draTestDeviceA, "gpu.com/memory", "2Gi"))

		capacity := state.AggregatedCapacity[draTestDeviceA]["gpu.com/memory"]
		require.NotNil(t, capacity)
		assert.Equal(t, "3Gi", capacity.String())
	})
}

func TestDRADeviceInfoContains(t *testing.T) {
	tests := []struct {
		name     string
		state    func() *DRADeviceInfo
		other    func() *DRADeviceInfo
		expected bool
	}{
		{
			name:     "nil state does not contain",
			state:    func() *DRADeviceInfo { return nil },
			other:    NewDRADeviceState,
			expected: false,
		},
		{
			name:     "nil other is not contained",
			state:    NewDRADeviceState,
			other:    func() *DRADeviceInfo { return nil },
			expected: false,
		},
		{
			name: "contains all devices",
			state: func() *DRADeviceInfo {
				s := NewDRADeviceState()
				s.Devices.Insert(draTestDeviceA, draTestDeviceB)
				return s
			},
			other: func() *DRADeviceInfo {
				s := NewDRADeviceState()
				s.Devices.Insert(draTestDeviceA)
				return s
			},
			expected: true,
		},
		{
			name: "missing device is not contained",
			state: func() *DRADeviceInfo {
				s := NewDRADeviceState()
				s.Devices.Insert(draTestDeviceA)
				return s
			},
			other: func() *DRADeviceInfo {
				s := NewDRADeviceState()
				s.Devices.Insert(draTestDeviceB)
				return s
			},
			expected: false,
		},
		{
			name: "missing shared device is not contained",
			state: func() *DRADeviceInfo {
				s := NewDRADeviceState()
				s.SharedDevices.Insert(structured.MakeSharedDeviceID(draTestDeviceA, draTestShareID("share-1")))
				return s
			},
			other: func() *DRADeviceInfo {
				s := NewDRADeviceState()
				s.SharedDevices.Insert(structured.MakeSharedDeviceID(draTestDeviceA, draTestShareID("share-2")))
				return s
			},
			expected: false,
		},
		{
			name:     "larger capacity covers the smaller one",
			state:    func() *DRADeviceInfo { return draTestCapacity(draTestDeviceA, "gpu.com/memory", "2Gi") },
			other:    func() *DRADeviceInfo { return draTestCapacity(draTestDeviceA, "gpu.com/memory", "1Gi") },
			expected: true,
		},
		{
			name:     "smaller capacity does not cover the larger one",
			state:    func() *DRADeviceInfo { return draTestCapacity(draTestDeviceA, "gpu.com/memory", "1Gi") },
			other:    func() *DRADeviceInfo { return draTestCapacity(draTestDeviceA, "gpu.com/memory", "2Gi") },
			expected: false,
		},
		{
			name:     "missing capacity dimension is not contained",
			state:    func() *DRADeviceInfo { return draTestCapacity(draTestDeviceA, "gpu.com/memory", "1Gi") },
			other:    func() *DRADeviceInfo { return draTestCapacity(draTestDeviceA, "gpu.com/core", "1") },
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.state().Contains(tt.other()))
		})
	}
}

func TestDRADeviceInfoSubtract(t *testing.T) {
	t.Run("subtract removes devices and capacities", func(t *testing.T) {
		state := NewDRADeviceState()
		state.Devices.Insert(draTestDeviceA, draTestDeviceB)
		state.SharedDevices.Insert(structured.MakeSharedDeviceID(draTestDeviceA, draTestShareID("share-1")))
		state.Merge(draTestCapacity(draTestDeviceA, "gpu.com/memory", "2Gi"))

		other := NewDRADeviceState()
		other.Devices.Insert(draTestDeviceB)
		other.SharedDevices.Insert(structured.MakeSharedDeviceID(draTestDeviceA, draTestShareID("share-1")))
		other.Merge(draTestCapacity(draTestDeviceA, "gpu.com/memory", "2Gi"))

		state.Subtract(other)

		assert.True(t, state.Devices.Has(draTestDeviceA))
		assert.False(t, state.Devices.Has(draTestDeviceB))
		assert.Equal(t, 0, state.SharedDevices.Len())
		// Fully subtracted capacities are dropped from the collection.
		assert.NotContains(t, state.AggregatedCapacity, draTestDeviceA)
	})

	t.Run("subtract skips when the state does not fully contain the other", func(t *testing.T) {
		state := NewDRADeviceState()
		state.Devices.Insert(draTestDeviceA)

		other := NewDRADeviceState()
		other.Devices.Insert(draTestDeviceA, draTestDeviceB)

		state.Subtract(other)

		// Nothing may be deducted, preventing double subtraction side effects.
		assert.True(t, state.Devices.Has(draTestDeviceA))
	})
}

func TestDRADeviceInfoClone(t *testing.T) {
	t.Run("nil state clones to nil", func(t *testing.T) {
		var nilState *DRADeviceInfo
		assert.Nil(t, nilState.Clone())
	})

	t.Run("clone is a deep copy", func(t *testing.T) {
		state := NewDRADeviceState()
		state.Devices.Insert(draTestDeviceA)
		state.SharedDevices.Insert(structured.MakeSharedDeviceID(draTestDeviceA, draTestShareID("share-1")))
		state.Merge(draTestCapacity(draTestDeviceA, "gpu.com/memory", "1Gi"))

		cloned := state.Clone()
		assert.Equal(t, state, cloned)

		// Mutating the clone must not leak into the original.
		cloned.Devices.Insert(draTestDeviceB)
		assert.False(t, state.Devices.Has(draTestDeviceB))
		cloned.AggregatedCapacity[draTestDeviceA]["gpu.com/memory"].Add(resource.MustParse("1Gi"))
		assert.Equal(t, "1Gi", state.AggregatedCapacity[draTestDeviceA]["gpu.com/memory"].String())
	})
}

func TestDRADeviceStateFromAllocationResults(t *testing.T) {
	shareID := draTestShareID("share-1")

	tests := []struct {
		name                     string
		results                  []resourceapi.AllocationResult
		enableConsumableCapacity bool
		assertState              func(t *testing.T, state *DRADeviceInfo)
	}{
		{
			name: "exclusive device goes into Devices",
			results: []resourceapi.AllocationResult{{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{draTestDeviceResult(draTestDeviceA)},
				},
			}},
			assertState: func(t *testing.T, state *DRADeviceInfo) {
				assert.True(t, state.Devices.Has(draTestDeviceA))
				assert.Equal(t, 0, state.SharedDevices.Len())
			},
		},
		{
			name: "admin access device is skipped",
			results: []resourceapi.AllocationResult{{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{func() resourceapi.DeviceRequestAllocationResult {
						r := draTestDeviceResult(draTestDeviceA)
						r.AdminAccess = ptr.To(true)
						return r
					}()},
				},
			}},
			assertState: func(t *testing.T, state *DRADeviceInfo) {
				assert.Equal(t, NewDRADeviceState(), state)
			},
		},
		{
			name: "shared device records ShareID and consumed capacity",
			results: []resourceapi.AllocationResult{{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{func() resourceapi.DeviceRequestAllocationResult {
						r := draTestDeviceResult(draTestDeviceA)
						r.ShareID = shareID
						r.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{
							"gpu.com/memory": resource.MustParse("1Gi"),
						}
						return r
					}()},
				},
			}},
			enableConsumableCapacity: true,
			assertState: func(t *testing.T, state *DRADeviceInfo) {
				assert.Equal(t, 0, state.Devices.Len())
				assert.True(t, state.SharedDevices.Has(structured.MakeSharedDeviceID(draTestDeviceA, shareID)))
				capacity := state.AggregatedCapacity[draTestDeviceA]["gpu.com/memory"]
				require.NotNil(t, capacity)
				assert.Equal(t, "1Gi", capacity.String())
			},
		},
		{
			name: "shared device is exclusive when consumable capacity is disabled",
			results: []resourceapi.AllocationResult{{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{func() resourceapi.DeviceRequestAllocationResult {
						r := draTestDeviceResult(draTestDeviceA)
						r.ShareID = shareID
						return r
					}()},
				},
			}},
			enableConsumableCapacity: false,
			assertState: func(t *testing.T, state *DRADeviceInfo) {
				assert.True(t, state.Devices.Has(draTestDeviceA))
				assert.Equal(t, 0, state.SharedDevices.Len())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := DRADeviceStateFromAllocationResults(tt.results, tt.enableConsumableCapacity)
			tt.assertState(t, state)
		})
	}
}
