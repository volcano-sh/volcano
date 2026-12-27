/*
Copyright 2025 Volcano Authors.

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

import v1 "k8s.io/api/core/v1"

type SharingFactory interface {
	// TryAddPod try to add pod, not add the pod to the device pod map
	TryAddPod(gd *GPUDevice, mem uint, core uint) (bool, string)
	// RollbackTryAddPod undoes the usage recorded by TryAddPod when the
	// pod's allocation fails before it is committed.
	RollbackTryAddPod(gd *GPUDevice, mem uint, core uint, devID string)
	// AddPod truely add pod, add it to the device pod map
	AddPod(gd *GPUDevice, mem uint, core uint, podUID string, devID string) error
	// SubPod substract the pod and remove it from the device pod map
	SubPod(gd *GPUDevice, mem uint, core uint, podUID string, devID string) error
}

var sharingRegistry = make(map[string]SharingFactory)

func RegisterFactory(mode string, factory SharingFactory) {
	sharingRegistry[mode] = factory
}

func GetSharingHandler(sharingMode string) (SharingFactory, bool) {
	s, ok := sharingRegistry[sharingMode]
	return s, ok
}

// podAwareSharing is implemented by handlers whose fit depends on the pod.
type podAwareSharing interface {
	ForPod(pod *v1.Pod) SharingFactory
}

func sharingForPod(sharing SharingFactory, pod *v1.Pod) SharingFactory {
	if aware, ok := sharing.(podAwareSharing); ok {
		return aware.ForPod(pod)
	}
	return sharing
}

// movingSharing is implemented by handlers that can move what a pod already
// holds on a device to make room for one more request of the same pod.
type movingSharing interface {
	TryAddPodMoving(gd *GPUDevice, mem uint, core uint, held []string) (bool, string, map[string]string)
}

func rollbackUsage(gd *GPUDevice, mem uint, core uint) {
	gd.UsedNum -= min(gd.UsedNum, 1)
	gd.UsedMem -= min(gd.UsedMem, mem)
	gd.UsedCore -= min(gd.UsedCore, core)
}
