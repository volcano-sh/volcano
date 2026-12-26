/*
Copyright 2024 The Volcano Authors.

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

package deviceshare

import (
	"slices"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/api/devices"
	deviceconfig "volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/vgpu"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func resetDeviceShareState(t *testing.T) {
	t.Helper()

	origFlags := devices.GetDeviceFlags()
	origVGPUPolicy := vgpu.SchedulePolicy
	origRegistered := slices.Clone(api.RegisteredDevices)
	origIgnored := api.IgnoredDevicesList.List()

	devices.SetDeviceFlags(devices.DeviceFlags{})
	vgpu.SchedulePolicy = ""
	api.RegisteredDevices = nil
	api.IgnoredDevicesList.Set(nil)

	t.Cleanup(func() {
		devices.SetDeviceFlags(origFlags)
		vgpu.SchedulePolicy = origVGPUPolicy
		api.RegisteredDevices = origRegistered
		api.IgnoredDevicesList.Set(origIgnored)
	})
}

func TestArguments(t *testing.T) {
	resetDeviceShareState(t)
	framework.RegisterPluginBuilder(PluginName, New)
	defer framework.CleanupPluginBuilders()

	arguments := framework.Arguments{
		"deviceshare.VGPUEnable":     true,
		"deviceshare.SchedulePolicy": "binpack",
		"deviceshare.ScheduleWeight": 10,
	}

	builder, ok := framework.GetPluginBuilder(PluginName)

	if !ok {
		t.Fatalf("should have plugin named %s", PluginName)
	}

	plugin := builder(arguments)
	deviceshare, ok := plugin.(*deviceSharePlugin)

	if !ok {
		t.Fatalf("plugin should be %T, but not %T", deviceshare, plugin)
	}

	weight := deviceshare.scheduleWeight

	if weight != 10 {
		t.Errorf("weight should be 10, but not %v", weight)
	}

	if deviceshare.schedulePolicy != "binpack" {
		t.Errorf("policy should be binpack, but not %s", deviceshare.schedulePolicy)
	}
	if devices.GetDeviceFlags().VGPUEnable {
		t.Errorf("New should not set VGPUEnable before BeforeCacheStart")
	}
	if vgpu.SchedulePolicy != "" {
		t.Errorf("New should not mutate global vgpu.SchedulePolicy before OnSessionOpen, got %q", vgpu.SchedulePolicy)
	}
}

func addResource(resourceList v1.ResourceList, name v1.ResourceName, need string) {
	resourceList[name] = resource.MustParse(need)
}

func TestVgpuScore(t *testing.T) {
	gpuNode1 := vgpu.GPUDevices{
		Name:   "node1",
		Score:  float64(0),
		Device: make(map[int]*vgpu.GPUDevice),
	}
	gpuNode1.Device[0] = vgpu.NewGPUDevice(0, 30000)
	gpuNode1.Device[0].Health = true
	gpuNode1.Device[0].Type = "NVIDIA"
	gpuNode1.Device[0].Number = 10
	gpuNode1.Device[0].UsedNum = 1
	gpuNode1.Device[0].UsedMem = 3000
	var ok bool
	gpuNode1.Sharing, ok = vgpu.GetSharingHandler("hami-core")
	if !ok {
		t.Errorf("get shring handler failed")
	}

	gpunumber := v1.ResourceName("volcano.sh/vgpu-number")
	gpumemory := v1.ResourceName("volcano.sh/vgpu-memory")

	origFlags := devices.GetDeviceFlags()
	devices.SetDeviceFlags(devices.DeviceFlags{VGPUEnable: true})
	t.Cleanup(func() { devices.SetDeviceFlags(origFlags) })

	p1 := util.BuildPod("c1", "p3", "", v1.PodPending, api.BuildResourceList("2", "10Gi"), "pg1", make(map[string]string), make(map[string]string))
	addResource(p1.Spec.Containers[0].Resources.Requests, gpunumber, "1")
	addResource(p1.Spec.Containers[0].Resources.Requests, gpumemory, "1000")
	p1.Spec.Containers[0].Resources.Limits = make(v1.ResourceList)
	addResource(p1.Spec.Containers[0].Resources.Limits, gpunumber, "1")
	addResource(p1.Spec.Containers[0].Resources.Limits, gpumemory, "1000")

	canAccess, _, err := gpuNode1.FilterNode(p1, "binpack")
	if err != nil || canAccess != 0 {
		t.Errorf("binpack filter failed %s", err.Error())
	}

	score := gpuNode1.ScoreNode(p1, "binpack")
	if score-float64(4000*100)/float64(30000) > 0.05 {
		t.Errorf("score failed expected %f, get %f", float64(4000*100)/float64(30000), score)
	}

	gpuNode2 := vgpu.GPUDevices{
		Name:   "node2",
		Score:  float64(0),
		Device: make(map[int]*vgpu.GPUDevice),
	}
	gpuNode2.Device[0] = vgpu.NewGPUDevice(0, 30000)
	gpuNode2.Device[0].Health = true
	gpuNode2.Device[0].Type = "NVIDIA"
	gpuNode2.Device[0].Number = 10
	gpuNode2.Device[0].UsedNum = 0
	gpuNode2.Device[0].UsedMem = 0
	gpuNode2.Sharing, _ = vgpu.GetSharingHandler("hami-core")

	p2 := util.BuildPod("c2", "p4", "", v1.PodPending, api.BuildResourceList("2", "10Gi"), "pg1", make(map[string]string), make(map[string]string))
	addResource(p2.Spec.Containers[0].Resources.Requests, gpunumber, "1")
	addResource(p2.Spec.Containers[0].Resources.Requests, gpumemory, "1000")
	p2.Spec.Containers[0].Resources.Limits = make(v1.ResourceList)
	addResource(p2.Spec.Containers[0].Resources.Limits, gpunumber, "1")
	addResource(p2.Spec.Containers[0].Resources.Limits, gpumemory, "1000")

	canAccess, _, err = gpuNode2.FilterNode(p2, "spread")
	if err != nil || canAccess != 0 {
		t.Errorf("binpack filter failed %s", err.Error())
	}

	score = gpuNode2.ScoreNode(p1, "spread")
	if score-float64(100) > 0.05 {
		t.Errorf("score failed expected %f, get %f", float64(4000*100)/float64(30000), score)
	}
}

func Test_FilterNode(t *testing.T) {

	gpuNode1 := vgpu.GPUDevices{
		Name:   "node1",
		Device: make(map[int]*vgpu.GPUDevice),
	}
	gpuNode1.Device[0] = vgpu.NewGPUDevice(0, 30000)
	gpuNode1.Device[0].Health = true
	gpuNode1.Device[0].Type = "NVIDIA"
	gpuNode1.Device[0].Number = 10

	gpuNode1.Device[1] = vgpu.NewGPUDevice(0, 20000)
	gpuNode1.Device[1].Health = true
	gpuNode1.Device[1].Type = "NVIDIA"
	gpuNode1.Device[1].Number = 10

	gpuNode1.Device[2] = vgpu.NewGPUDevice(0, 30000)
	gpuNode1.Device[2].Health = true
	gpuNode1.Device[2].Type = "NVIDIA"
	gpuNode1.Device[2].Number = 10

	var ok bool
	gpuNode1.Sharing, ok = vgpu.GetSharingHandler("hami-core")
	if !ok {
		t.Errorf("get shring handler failed")
	}

	gpunumber := v1.ResourceName("volcano.sh/vgpu-number")
	gpuvcore := v1.ResourceName("volcano.sh/vgpu-cores")

	origFlags := devices.GetDeviceFlags()
	devices.SetDeviceFlags(devices.DeviceFlags{VGPUEnable: true})
	t.Cleanup(func() { devices.SetDeviceFlags(origFlags) })

	p1 := util.BuildPod("ns", "p1", "", v1.PodPending, api.BuildResourceList("2", "10Gi"), "pg1", make(map[string]string), make(map[string]string))
	addResource(p1.Spec.Containers[0].Resources.Requests, gpunumber, "3")
	addResource(p1.Spec.Containers[0].Resources.Requests, gpuvcore, "100")
	p1.Spec.Containers[0].Resources.Limits = make(v1.ResourceList)
	addResource(p1.Spec.Containers[0].Resources.Limits, gpunumber, "3")
	addResource(p1.Spec.Containers[0].Resources.Limits, gpuvcore, "100")

	tests := []struct {
		Name     string
		Devices  *vgpu.GPUDevices
		Pod      *v1.Pod
		HasError bool
	}{
		{
			Name:     "case0, should allocated 3 card with diff memory for pod",
			Devices:  &gpuNode1,
			Pod:      p1,
			HasError: false,
		},
	}

	for i, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			_, _, e := test.Devices.FilterNode(test.Pod, "binpack")
			if test.HasError {
				if e == nil {
					t.Errorf("case %d(%s) should have error", i, test.Name)
				}
			} else {
				if e != nil {
					t.Errorf("case %d(%s) should not have error, error=%v", i, test.Name, e)
				}
			}
		})
	}
}

func TestDeviceShareBeforeCacheStart(t *testing.T) {
	ascendNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ascend-node",
			Annotations: map[string]string{
				"hami.io/node-register-Ascend310P": `[{"id":"dev-0","devmem":21527,"devcore":8,"type":"Ascend310P"}]`,
			},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceName("huawei.com/Ascend310P"): resource.MustParse("1"),
			},
		},
	}
	nvidiaNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nvidia-node",
			Annotations: map[string]string{
				deviceconfig.VolcanoVGPURegister: "GPU-test-uuid,1,16384," + vgpu.NvidiaGPUDevice + ",true,hami-core:",
			},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceName(deviceconfig.VolcanoVGPUNumber): resource.MustParse("1"),
				v1.ResourceName(deviceconfig.VolcanoVGPUCores):  resource.MustParse("100"),
				v1.ResourceName(deviceconfig.VolcanoVGPUMemory): resource.MustParse("16384"),
			},
		},
	}

	tests := []struct {
		name           string
		args           framework.Arguments
		wantErr        bool
		wantRegistered []string
		checkNode      *v1.Node
		wantOtherKey   string
		wantPresent    bool
	}{
		{
			name: "conflicting gpu sharing and gpu number returns error",
			args: framework.Arguments{
				GPUSharingPredicate: true,
				GPUNumberPredicate:  true,
			},
			wantErr: true,
		},
		{
			name: "conflicting gpu sharing and vgpu returns error",
			args: framework.Arguments{
				GPUSharingPredicate: true,
				VGPUEnable:          true,
			},
			wantErr: true,
		},
		{
			name: "conflicting gpu number and vgpu returns error",
			args: framework.Arguments{
				GPUNumberPredicate: true,
				VGPUEnable:         true,
			},
			wantErr: true,
		},
		{
			name: "disabled ascend hami skips registration and NodeInfo population",
			args: framework.Arguments{
				AscendHAMiVNPUEnable: false,
			},
			checkNode:    ascendNode,
			wantOtherKey: "Ascend310P",
			wantPresent:  false,
		},
		{
			name: "enabled ascend hami registers device and populates NodeInfo",
			args: framework.Arguments{
				AscendHAMiVNPUEnable: true,
			},
			wantRegistered: []string{"Ascend310P"},
			checkNode:      ascendNode,
			wantOtherKey:   "Ascend310P",
			wantPresent:    true,
		},
		{
			name: "enabled nvidia vgpu registers device and populates NodeInfo",
			args: framework.Arguments{
				VGPUEnable: true,
			},
			wantRegistered: []string{vgpu.DeviceName},
			checkNode:      nvidiaNode,
			wantOtherKey:   vgpu.DeviceName,
			wantPresent:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetDeviceShareState(t)

			p := New(tt.args)
			initializer, ok := p.(framework.PluginInitializer)
			if !ok {
				t.Fatalf("expected plugin %T to implement framework.PluginInitializer", p)
			}

			err := initializer.BeforeCacheStart()
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected BeforeCacheStart error, got nil")
				}
				if len(api.RegisteredDevices) != 0 {
					t.Errorf("failed BeforeCacheStart must not register devices, got %v", api.RegisteredDevices)
				}
				if flags := devices.GetDeviceFlags(); flags != (devices.DeviceFlags{}) {
					t.Errorf("failed BeforeCacheStart must not enable global device flags, got %+v", flags)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected BeforeCacheStart error: %v", err)
			}

			for _, devName := range tt.wantRegistered {
				if !slices.Contains(api.RegisteredDevices, devName) {
					t.Errorf("expected registered device %q in %v", devName, api.RegisteredDevices)
				}
			}
			if len(tt.wantRegistered) == 0 && len(api.RegisteredDevices) != 0 {
				t.Errorf("expected no registered devices, got %v", api.RegisteredDevices)
			}

			if tt.checkNode != nil {
				ni := api.NewNodeInfo(tt.checkNode)
				_, exists := ni.Others[tt.wantOtherKey]
				if exists != tt.wantPresent {
					t.Errorf("NodeInfo.Others[%q] exists=%v, want %v", tt.wantOtherKey, exists, tt.wantPresent)
				}
			}
		})
	}
}

func TestOnSessionOpen_ReloadsDeviceShareArgs(t *testing.T) {
	resetDeviceShareState(t)
	framework.RegisterPluginBuilder(PluginName, New)
	defer framework.CleanupPluginBuilders()

	mockCache := &cache.SchedulerCache{
		Nodes:             map[string]*api.NodeInfo{},
		Jobs:              map[api.JobID]*api.JobInfo{},
		Queues:            map[api.QueueID]*api.QueueInfo{},
		HyperNodesInfo:    api.NewHyperNodesInfo(nil),
		InUseNodesInShard: sets.Set[string]{},
	}

	tests := []struct {
		name               string
		args               map[string]interface{}
		wantPolicy         string
		wantVGPU           bool
		wantHAMi           bool
		wantNodeLock       bool
		wantRegisteredDevs []string
	}{
		{
			name: "enables vgpu and binpack policy",
			args: map[string]interface{}{
				SchedulePolicyArgument: "binpack",
				VGPUEnable:             true,
				NodeLockEnable:         true,
			},
			wantPolicy:         "binpack",
			wantVGPU:           true,
			wantHAMi:           false,
			wantNodeLock:       true,
			wantRegisteredDevs: []string{vgpu.DeviceName},
		},
		{
			name: "reloads spread policy and switches device flags",
			args: map[string]interface{}{
				SchedulePolicyArgument: "spread",
				VGPUEnable:             false,
				AscendHAMiVNPUEnable:   true,
				NodeLockEnable:         false,
			},
			wantPolicy:         "spread",
			wantVGPU:           false,
			wantHAMi:           true,
			wantNodeLock:       false,
			wantRegisteredDevs: []string{vgpu.DeviceName, "Ascend310P"},
		},
		{
			name: "retains prior flags when reloaded arguments conflict",
			args: map[string]interface{}{
				SchedulePolicyArgument: "binpack",
				GPUSharingPredicate:    true,
				GPUNumberPredicate:     true,
			},
			wantPolicy:         "spread",
			wantVGPU:           false,
			wantHAMi:           true,
			wantNodeLock:       false,
			wantRegisteredDevs: []string{vgpu.DeviceName, "Ascend310P"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tiers := []conf.Tier{{
				Plugins: []conf.PluginOption{{
					Name:      PluginName,
					Arguments: tt.args,
				}},
			}}
			ssn := framework.OpenSession(mockCache, tiers, nil)
			framework.CloseSession(ssn)

			if vgpu.SchedulePolicy != tt.wantPolicy {
				t.Errorf("vgpu.SchedulePolicy = %q, want %q", vgpu.SchedulePolicy, tt.wantPolicy)
			}
			flags := devices.GetDeviceFlags()
			if flags.VGPUEnable != tt.wantVGPU {
				t.Errorf("VGPUEnable = %v, want %v", flags.VGPUEnable, tt.wantVGPU)
			}
			if flags.AscendHAMiVNPUEnable != tt.wantHAMi {
				t.Errorf("AscendHAMiVNPUEnable = %v, want %v", flags.AscendHAMiVNPUEnable, tt.wantHAMi)
			}
			if flags.NodeLockEnable != tt.wantNodeLock {
				t.Errorf("NodeLockEnable = %v, want %v", flags.NodeLockEnable, tt.wantNodeLock)
			}
			for _, devName := range tt.wantRegisteredDevs {
				if !slices.Contains(api.RegisteredDevices, devName) {
					t.Errorf("expected registered device %q in %v", devName, api.RegisteredDevices)
				}
			}
		})
	}
}
