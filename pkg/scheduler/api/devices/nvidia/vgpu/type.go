/*
Copyright 2023 The Volcano Authors.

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

const (
	// DeviceName used to indicate this device
	DeviceName = "hamivgpu"

	GPUInUse                         = "nvidia.com/use-gputype"
	GPUNoUse                         = "nvidia.com/nouse-gputype"
	VGPUUseUUIDAnnotation            = "volcano.sh/vgpu-use-gpuuuid"
	VGPUNoUseUUIDAnnotation          = "volcano.sh/vgpu-nouse-gpuuuid"
	AssignedTimeAnnotations          = "volcano.sh/vgpu-time"
	AssignedIDsAnnotations           = "volcano.sh/vgpu-ids-new"
	AssignedIDsToAllocateAnnotations = "volcano.sh/devices-to-allocate"
	AssignedNodeAnnotations          = "volcano.sh/vgpu-node"
	BindTimeAnnotations              = "volcano.sh/bind-time"
	DeviceBindPhase                  = "volcano.sh/bind-phase"

	NvidiaGPUDevice = "NVIDIA"

	// PredicateTime is the key of predicate time
	PredicateTime = "volcano.sh/predicate-time"
	// GPUIndex is the key of gpu index
	GPUIndex = "volcano.sh/gpu-index"

	// UnhealthyGPUIDs list of unhealthy gpu ids
	UnhealthyGPUIDs = "volcano.sh/gpu-unhealthy-ids"

	// binpack means the lower device memory remained after this allocation, the better
	binpackPolicy = "binpack"
	// spread means better put this task into an idle GPU card than a shared GPU card
	spreadPolicy = "spread"
	// 101 means wo don't assign defaultMemPercentage value

	DefaultMemPercentage = 101
	binpackMultiplier    = 100
	spreadMultiplier     = 100

	GPUModeAnnotation             = "volcano.sh/vgpu-mode"
	VGPUPodGroupPolicyAnnotation  = "volcano.sh/vgpu-podgroup-policy"
	VGPUPodGroupPolicySpreadValue = "spread"
	vGPUControllerHAMICore        = "hami-core"
	vGPUControllerMIG             = "mig"
	vGPUControllerMPS             = "mps"
	// vGPUControllerFlexibleMIG names the handler of a "mig" node that reports its MIG profiles.
	vGPUControllerFlexibleMIG = "mig-flexible"

	// NodeMigProfilesAnnotation holds the MIG profiles and placements of each GPU, reported by the device plugin.
	NodeMigProfilesAnnotation = "volcano.sh/node-vgpu-mig-profiles"
	// MigProfilePreferenceAnnotation lists the MIG profiles a pod would rather get, most wanted first.
	MigProfilePreferenceAnnotation = "nvidia.com/mig-profile-preference"
)

var (
	VGPUEnable     bool
	NodeLockEnable bool
	SchedulePolicy string
)

type ContainerDevice struct {
	UUID string
	// device type, like NVIDIA, MLU
	Type      string
	Usedmem   uint
	Usedcores uint
}

type ContainerDevices []ContainerDevice
