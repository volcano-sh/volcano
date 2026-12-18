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

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto" // auto-registry collectors in default registry
)

const (
	// VolcanoSubSystemName - subsystem name in prometheus used by volcano
	VolcanoSubSystemName = "volcano"

	// OnSessionOpen label
	OnSessionOpen = "OnSessionOpen"

	// OnSessionClose label
	OnSessionClose = "OnSessionClose"
)

var (
	VGPUDevicesSharedNumber = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: VolcanoSubSystemName,
			Name:      "vgpu_device_shared_number",
			Help:      "The number of vgpu tasks sharing this card",
		},
		[]string{"devID", "NodeName"},
	)
	VGPUDevicesAllocatedMemory = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: VolcanoSubSystemName,
			Name:      "vgpu_device_allocated_memory",
			Help:      "The number of vgpu memory allocated in this card",
		},
		[]string{"devID", "NodeName"},
	)
	VGPUDevicesAllocatedCores = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: VolcanoSubSystemName,
			Name:      "vgpu_device_allocated_cores",
			Help:      "The percentage of gpu compute cores allocated in this card",
		},
		[]string{"devID", "NodeName"},
	)
	VGPUDevicesMemoryTotal = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: VolcanoSubSystemName,
			Name:      "vgpu_device_memory_limit",
			Help:      "The number of total device memory in this card",
		},
		[]string{"devID", "NodeName"},
	)
	VGPUPodMemoryAllocated = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: VolcanoSubSystemName,
			Name:      "vgpu_device_memory_allocation_for_a_certain_pod",
			Help:      "The vgpu device memory allocated for a certain pod",
		},
		[]string{"devID", "NodeName", "podName"},
	)
	VGPUPodCoreAllocated = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: VolcanoSubSystemName,
			Name:      "vgpu_device_core_allocation_for_a_certain_pod",
			Help:      "The vgpu device core allocated for a certain pod",
		},
		[]string{"devID", "NodeName", "podName"},
	)

	// A snapshot rebuilds metrics one device at a time. Index the exported
	// label sets by UUID so a device reset only visits pods on that device.
	podMetricsMu       sync.Mutex
	podMetricsByDevice = make(map[string]map[podMetricLabels]struct{})
)

type podMetricLabels struct {
	nodeName string
	podName  string
}

func (gs *GPUDevices) GetStatus() string {
	return ""
}

func ResetDeviceMetrics(UUID string, nodeName string, memory float64) {
	VGPUDevicesMemoryTotal.WithLabelValues(UUID, nodeName).Set(memory)
	VGPUDevicesSharedNumber.WithLabelValues(UUID, nodeName).Set(0)
	VGPUDevicesAllocatedCores.WithLabelValues(UUID, nodeName).Set(0)
	VGPUDevicesAllocatedMemory.WithLabelValues(UUID, nodeName).Set(0)

	podMetricsMu.Lock()
	defer podMetricsMu.Unlock()
	for labels := range podMetricsByDevice[UUID] {
		deletePodSeries(UUID, labels)
	}
	delete(podMetricsByDevice, UUID)
}

func deletePodSeries(uuid string, labels podMetricLabels) {
	VGPUPodMemoryAllocated.DeleteLabelValues(uuid, labels.nodeName, labels.podName)
	VGPUPodCoreAllocated.DeleteLabelValues(uuid, labels.nodeName, labels.podName)
}

// Update both gauges and their index under the same lock so a concurrent reset
// cannot miss a series or leave an entry for a series that has been removed.
func updatePodMetrics(uuid, nodeName, podName string, usage *GPUUsage) {
	podMetricsMu.Lock()
	defer podMetricsMu.Unlock()
	labels := podMetricLabels{nodeName: nodeName, podName: podName}
	pods := podMetricsByDevice[uuid]
	if usage == nil {
		deletePodSeries(uuid, labels)
		delete(pods, labels)
		if len(pods) == 0 {
			delete(podMetricsByDevice, uuid)
		}
		return
	}
	if pods == nil {
		pods = make(map[podMetricLabels]struct{})
		podMetricsByDevice[uuid] = pods
	}
	pods[labels] = struct{}{}
	VGPUPodMemoryAllocated.WithLabelValues(uuid, nodeName, podName).Set(float64(usage.UsedMem))
	VGPUPodCoreAllocated.WithLabelValues(uuid, nodeName, podName).Set(float64(usage.UsedCore))
}

func (gs *GPUDevices) AddPodMetrics(index int, podUID, podName string) {
	UUID := gs.Device[index].UUID
	NodeName := gs.Device[index].Node
	usage := gs.Device[index].PodMap[podUID]
	if usage == nil {
		VGPUDevicesSharedNumber.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedNum))
		VGPUDevicesAllocatedCores.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedCore))
		VGPUDevicesAllocatedMemory.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedMem))
		return
	}
	updatePodMetrics(UUID, NodeName, podName, usage)
	VGPUDevicesSharedNumber.WithLabelValues(UUID, NodeName).Inc()
	VGPUDevicesAllocatedCores.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedCore))
	VGPUDevicesAllocatedMemory.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedMem))
}

func (gs *GPUDevices) SubPodMetrics(index int, podUID, podName string) {
	UUID := gs.Device[index].UUID
	NodeName := gs.Device[index].Node
	usage := gs.Device[index].PodMap[podUID]
	if usage == nil {
		updatePodMetrics(UUID, NodeName, podName, nil)
		VGPUDevicesSharedNumber.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedNum))
		VGPUDevicesAllocatedCores.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedCore))
		VGPUDevicesAllocatedMemory.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedMem))
		return
	}
	if usage.UsedMem == 0 {
		delete(gs.Device[index].PodMap, podUID)
		usage = nil
	}
	updatePodMetrics(UUID, NodeName, podName, usage)
	VGPUDevicesSharedNumber.WithLabelValues(UUID, NodeName).Dec()
	VGPUDevicesAllocatedCores.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedCore))
	VGPUDevicesAllocatedMemory.WithLabelValues(UUID, NodeName).Set(float64(gs.Device[index].UsedMem))
}
