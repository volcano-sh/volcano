/*
Copyright 2027 The Volcano Authors.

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

package preempt

import (
	"slices"
	"strconv"
	"testing"

	v1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/api/devices"
	deviceconfig "volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/vgpu"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/deviceshare"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func resetVGPUState(t *testing.T) {
	t.Helper()
	origFlags := devices.GetDeviceFlags()
	origPolicy := vgpu.SchedulePolicy
	origRegistered := slices.Clone(api.RegisteredDevices)
	origIgnored := api.IgnoredDevicesList.List()
	t.Cleanup(func() {
		devices.SetDeviceFlags(origFlags)
		vgpu.SchedulePolicy = origPolicy
		api.RegisteredDevices = origRegistered
		api.IgnoredDevicesList.Set(origIgnored)
	})
	// Node devices are built when the cache adds the node, before the plugin opens.
	devices.SetDeviceFlags(devices.DeviceFlags{VGPUEnable: true})
}

// vgpuPod builds a pod that asks for one vGPU with memMiB of device memory.
// When gpuUUID is set, the pod is running on that GPU.
func vgpuPod(name, group, nodeName, gpuUUID string, memMiB int64, preemptable bool) *v1.Pod {
	phase := v1.PodPending
	if nodeName != "" {
		phase = v1.PodRunning
	}
	labels := map[string]string{}
	if preemptable {
		labels[schedulingv1beta1.PodPreemptable] = "true"
	}
	pod := util.BuildPod("c1", name, nodeName, phase, api.BuildResourceList("1", "1G"), group, labels, map[string]string{})
	gpu := v1.ResourceList{
		v1.ResourceName(deviceconfig.VolcanoVGPUNumber): resource.MustParse("1"),
		v1.ResourceName(deviceconfig.VolcanoVGPUMemory): *resource.NewQuantity(memMiB, resource.DecimalSI),
		v1.ResourceName(deviceconfig.VolcanoVGPUCores):  resource.MustParse("10"),
	}
	c := &pod.Spec.Containers[0]
	c.Resources.Limits = v1.ResourceList{}
	for k, v := range gpu {
		c.Resources.Requests[k] = v
		c.Resources.Limits[k] = v
	}
	if gpuUUID != "" {
		pod.Annotations[vgpu.AssignedIDsAnnotations] = gpuUUID + ",NVIDIA," + strconv.FormatInt(memMiB, 10) + ",10:"
	}
	return pod
}

// TestPreemptFragmentedVGPUEvictsOnlyNeededVictims: node n1 has two 24000 MiB GPUs.
//
//	GPU-0: a (6000, lowest priority, preemptable) + c (16000, not preemptable)
//	GPU-1: b (16000, preemptable)
//
// The preemptor needs 12000 MiB on one GPU. The node total has 10000 free, so
// evicting a is enough for the node total, but it leaves 8000 free on each GPU.
// Only evicting b frees a GPU that fits the preemptor.
func TestPreemptFragmentedVGPUEvictsOnlyNeededVictims(t *testing.T) {
	low := util.BuildPriorityClass("low-priority", 10)
	mid := util.BuildPriorityClass("mid-priority", 20)
	high := util.BuildPriorityClass("high-priority", 100000)

	node := util.BuildNode("n1", api.BuildResourceList("16", "64G", []api.ScalarResource{
		{Name: "pods", Value: "20"},
		{Name: deviceconfig.VolcanoVGPUNumber, Value: "20"},
		{Name: deviceconfig.VolcanoVGPUCores, Value: "200"},
		{Name: deviceconfig.VolcanoVGPUMemory, Value: "48000"},
	}...), map[string]string{})
	node.Annotations = map[string]string{
		deviceconfig.VolcanoVGPURegister: "GPU-0,10,24000,NVIDIA,true,hami-core:GPU-1,10,24000,NVIDIA,true,hami-core:",
	}

	base := uthelper.TestCommonStruct{
		Plugins: map[string]framework.PluginBuilder{
			conformance.PluginName: conformance.New,
			gang.PluginName:        gang.New,
			priority.PluginName:    priority.New,
			proportion.PluginName:  proportion.New,
			predicates.PluginName:  predicates.New,
			deviceshare.PluginName: deviceshare.New,
		},
		PodGroups: []*schedulingv1beta1.PodGroup{
			util.BuildPodGroupWithPrio("pg-a", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupRunning, "low-priority"),
			util.BuildPodGroupWithPrio("pg-b", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupRunning, "mid-priority"),
			util.BuildPodGroupWithPrio("pg-c", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupRunning, "high-priority"),
			util.BuildPodGroupWithPrio("pg-p", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
		},
		Nodes:    []*v1.Node{node},
		Queues:   []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
		PriClass: []*schedulingv1.PriorityClass{low, mid, high},
	}

	trueValue, falseValue := true, false
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: conformance.PluginName, EnabledPreemptable: &trueValue},
		{Name: gang.PluginName, EnabledPreemptable: &falseValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
		{Name: priority.PluginName, EnabledTaskOrder: &trueValue, EnabledJobOrder: &trueValue, EnabledPreemptable: &trueValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
		{Name: proportion.PluginName, EnabledOverused: &trueValue, EnabledAllocatable: &trueValue, EnabledQueueOrder: &trueValue, EnabledPredicate: &trueValue},
		{Name: predicates.PluginName, EnabledPreemptable: &trueValue, EnabledPredicate: &trueValue},
		{Name: deviceshare.PluginName, EnabledPredicate: &trueValue, Arguments: framework.Arguments{deviceshare.VGPUEnable: true}},
	}}}

	cases := []struct {
		name          string
		topologyAware bool
		expectEvicted []string
	}{
		// The normal path evicts a first because it has the lowest priority, then
		// b. After the preemptor fits, a is reprieved because it does not help.
		{name: "normal preemption", topologyAware: false, expectEvicted: []string{"c1/b"}},
		{name: "topology-aware preemption", topologyAware: true, expectEvicted: []string{"c1/b"}},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetVGPUState(t)
			test := base
			test.Name = tc.name
			test.Pods = []*v1.Pod{
				vgpuPod("a", "pg-a", "n1", "GPU-0", 6000, true),
				vgpuPod("c", "pg-c", "n1", "GPU-0", 16000, false),
				vgpuPod("b", "pg-b", "n1", "GPU-1", 16000, true),
				vgpuPod("preemptor", "pg-p", "", "", 12000, false),
			}
			test.ExpectEvicted = tc.expectEvicted
			test.ExpectEvictNum = len(tc.expectEvicted)
			test.RegisterSession(tiers, []conf.Configuration{{Name: New().Name(),
				Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: tc.topologyAware}}})
			defer test.Close()
			test.Run([]framework.Action{New()})
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}
