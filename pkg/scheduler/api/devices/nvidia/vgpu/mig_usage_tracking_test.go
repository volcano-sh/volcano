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

package vgpu

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"volcano.sh/volcano/pkg/scheduler/api/devices"
	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
)

const migTestProfileMemory uint = 10240

// setupMIGTest enables the vGPU feature and uses the default resource names
// and a memory factor of one, so profile memory equals recorded memory.
func setupMIGTest(t *testing.T) {
	t.Helper()
	config.InitDevicesConfig("", "")
	cfg := config.GetConfig()
	previousFactor := cfg.NvidiaConfig.GPUMemoryFactor
	previousEnable := VGPUEnable
	previousFlags := devices.GetDeviceFlags()
	cfg.NvidiaConfig.GPUMemoryFactor = 1
	VGPUEnable = true
	flags := previousFlags
	flags.VGPUEnable = true
	devices.SetDeviceFlags(flags)
	t.Cleanup(func() {
		cfg.NvidiaConfig.GPUMemoryFactor = previousFactor
		VGPUEnable = previousEnable
		devices.SetDeviceFlags(previousFlags)
	})
}

// newMIGTestDevices returns one GPU in MIG mode with instanceCount instances
// of the 1g.10gb profile, all free.
func newMIGTestDevices(instanceCount int) *GPUDevices {
	return &GPUDevices{
		Name:    "node-mig",
		Mode:    vGPUControllerMIG,
		Sharing: MIGFactory{},
		Device: map[int]*GPUDevice{
			0: {
				ID:     0,
				Node:   "node-mig",
				UUID:   "GPU-mig",
				Number: uint(instanceCount),
				Memory: migTestProfileMemory * uint(instanceCount),
				Type:   "NVIDIA",
				Health: true,
				PodMap: map[string]*GPUUsage{},
				MigTemplate: []config.Geometry{{
					Group: "group1",
					Instances: []config.MigTemplate{{
						Name:   "1g.10gb",
						Memory: migTestProfileMemory,
						Count:  instanceCount,
					}},
				}},
				MigUsage: config.MigInUse{Index: -1, UsageList: config.MIGS{}},
			},
		},
	}
}

// newMIGTestPod returns a pod with containers containers, each requesting one
// vGPU and memMB of vGPU memory.
func newMIGTestPod(name, uid string, containers int, memMB int64) *v1.Pod {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			UID:         types.UID(uid),
			Annotations: map[string]string{},
		},
	}
	for i := 0; i < containers; i++ {
		pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{
			Name: name,
			Resources: v1.ResourceRequirements{
				Limits: v1.ResourceList{
					v1.ResourceName(config.VolcanoVGPUNumber): resource.MustParse("1"),
					v1.ResourceName(config.VolcanoVGPUMemory): *resource.NewQuantity(memMB, resource.DecimalSI),
					v1.ResourceName(config.VolcanoVGPUCores):  resource.MustParse("25"),
				},
			},
		})
	}
	return pod
}

// allocateMIGTestPod runs the scheduler allocation path on the live GPUDevices
// and returns the MIG device ID assigned to each container.
func allocateMIGTestPod(t *testing.T, gs *GPUDevices, pod *v1.Pod) []string {
	t.Helper()
	reservation, err := gs.Allocate(nil, pod)
	require.NoError(t, err)
	require.NotNil(t, reservation)
	var ids []string
	for _, containerDevices := range DecodePodDevices(reservation.Annotations[AssignedIDsAnnotations]) {
		for _, device := range containerDevices {
			ids = append(ids, device.UUID)
		}
	}
	return ids
}

// usedMIGInstances counts the MIG instances recorded as in use on the device.
func usedMIGInstances(gd *GPUDevice) int {
	count := 0
	for _, usage := range gd.MigUsage.UsageList {
		count += len(usage.UsedIndex)
	}
	return count
}

func TestMIGAllocateAssignsDistinctInstances(t *testing.T) {
	tests := []struct {
		name        string
		pods        int
		containers  int
		instances   int
		wantDevices int
	}{
		{name: "two pods allocated in the same session", pods: 2, containers: 1, instances: 2, wantDevices: 2},
		{name: "two containers of one pod", pods: 1, containers: 2, instances: 2, wantDevices: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupMIGTest(t)
			gs := newMIGTestDevices(tt.instances)

			var ids []string
			for i := 0; i < tt.pods; i++ {
				pod := newMIGTestPod("pod", "uid-pod-"+string(rune('a'+i)), tt.containers, 1024)
				ids = append(ids, allocateMIGTestPod(t, gs, pod)...)
			}

			require.Len(t, ids, tt.wantDevices)
			seen := make(map[string]struct{}, len(ids))
			for _, id := range ids {
				_, duplicate := seen[id]
				assert.Falsef(t, duplicate, "MIG instance %q was assigned more than once", id)
				seen[id] = struct{}{}
			}
			assert.Equal(t, tt.wantDevices, usedMIGInstances(gs.Device[0]))
		})
	}
}

func TestMIGAllocateRollsBackTentativeUsage(t *testing.T) {
	setupMIGTest(t)
	// Two instances, but one pod with three containers: the third container
	// cannot fit and the whole allocation must be rolled back.
	gs := newMIGTestDevices(2)
	pod := newMIGTestPod("too-large", "uid-too-large", 3, 1024)

	_, err := gs.Allocate(nil, pod)
	require.Error(t, err)

	gd := gs.Device[0]
	assert.Zero(t, gd.UsedNum)
	assert.Zero(t, gd.UsedMem)
	assert.Zero(t, gd.UsedCore)
	assert.Zero(t, usedMIGInstances(gd))
}

func TestMIGFactoryAccountsEveryContainer(t *testing.T) {
	setupMIGTest(t)
	factory := MIGFactory{}
	gd := newMIGTestDevices(2).Device[0]
	const podUID = "uid-multi"

	require.NoError(t, factory.AddPod(gd, 1024, 25, podUID, "GPU-mig[group1-0]"))
	require.NoError(t, factory.AddPod(gd, 1024, 25, podUID, "GPU-mig[group1-1]"))

	assert.Equal(t, uint(2), gd.UsedNum)
	assert.Equal(t, 2*migTestProfileMemory, gd.UsedMem)
	assert.Equal(t, uint(50), gd.UsedCore)
	assert.Equal(t, 2, usedMIGInstances(gd))
	require.Contains(t, gd.PodMap, podUID)
	assert.Equal(t, 2*migTestProfileMemory, gd.PodMap[podUID].UsedMem)
	assert.Equal(t, uint(50), gd.PodMap[podUID].UsedCore)

	require.NoError(t, factory.SubPod(gd, 1024, 25, podUID, "GPU-mig[group1-0]"))
	assert.Equal(t, uint(1), gd.UsedNum)
	assert.Equal(t, migTestProfileMemory, gd.UsedMem)
	assert.Contains(t, gd.PodMap, podUID)

	require.NoError(t, factory.SubPod(gd, 1024, 25, podUID, "GPU-mig[group1-1]"))
	assert.Zero(t, gd.UsedNum)
	assert.Zero(t, gd.UsedMem)
	assert.Zero(t, gd.UsedCore)
	assert.Zero(t, usedMIGInstances(gd))
	assert.NotContains(t, gd.PodMap, podUID)
}

func TestMIGAddPodAfterAllocateDoesNotDoubleCount(t *testing.T) {
	setupMIGTest(t)
	gs := newMIGTestDevices(2)
	pod := newMIGTestPod("single", "uid-single", 2, 1024)

	reservation, err := gs.Allocate(nil, pod)
	require.NoError(t, err)

	gd := gs.Device[0]
	wantNum, wantMem, wantCore := gd.UsedNum, gd.UsedMem, gd.UsedCore
	require.Equal(t, uint(2), wantNum)
	require.Equal(t, 2*migTestProfileMemory, wantMem)
	require.Equal(t, 2, usedMIGInstances(gd))

	// The informer path adds the pod again once it carries the assigned IDs.
	for _, containerDevices := range DecodePodDevices(reservation.Annotations[AssignedIDsAnnotations]) {
		for _, device := range containerDevices {
			require.NoError(t, gs.Sharing.AddPod(gd, device.Usedmem, device.Usedcores, string(pod.UID), device.UUID))
		}
	}

	assert.Equal(t, wantNum, gd.UsedNum)
	assert.Equal(t, wantMem, gd.UsedMem)
	assert.Equal(t, wantCore, gd.UsedCore)
	assert.Equal(t, 2, usedMIGInstances(gd))
}
