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
	"volcano.sh/volcano/pkg/scheduler/api/devices/ascend/hami"
	"volcano.sh/volcano/pkg/scheduler/api/devices/ascend/mindcluster/ascend310p/vnpu"
	deviceconfig "volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/gpushare"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/vgpu"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func resetDeviceShareState(t *testing.T) {
	t.Helper()

	origGPUSharing := gpushare.GpuSharingEnable
	origGPUNumber := gpushare.GpuNumberEnable
	origGPUShareNodeLock := gpushare.NodeLockEnable
	origVGPU := vgpu.VGPUEnable
	origVGPUNodeLock := vgpu.NodeLockEnable
	origVGPUPolicy := vgpu.SchedulePolicy
	origMindCluster := vnpu.AscendMindClusterVNPUEnable
	origHAMi := hami.AscendHAMiVNPUEnable
	origHAMiNodeLock := hami.NodeLockEnable
	origRegistered := slices.Clone(api.RegisteredDevices)
	origIgnored := api.IgnoredDevicesList.List()

	gpushare.GpuSharingEnable = false
	gpushare.GpuNumberEnable = false
	gpushare.NodeLockEnable = false
	vgpu.VGPUEnable = false
	vgpu.NodeLockEnable = false
	vgpu.SchedulePolicy = ""
	vnpu.AscendMindClusterVNPUEnable = false
	hami.AscendHAMiVNPUEnable = false
	hami.NodeLockEnable = false
	api.RegisteredDevices = nil
	api.IgnoredDevicesList.Set(nil)

	t.Cleanup(func() {
		gpushare.GpuSharingEnable = origGPUSharing
		gpushare.GpuNumberEnable = origGPUNumber
		gpushare.NodeLockEnable = origGPUShareNodeLock
		vgpu.VGPUEnable = origVGPU
		vgpu.NodeLockEnable = origVGPUNodeLock
		vgpu.SchedulePolicy = origVGPUPolicy
		vnpu.AscendMindClusterVNPUEnable = origMindCluster
		hami.AscendHAMiVNPUEnable = origHAMi
		hami.NodeLockEnable = origHAMiNodeLock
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
	if vgpu.VGPUEnable {
		t.Errorf("New should not set vgpu.VGPUEnable before Init")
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

	vgpu.VGPUEnable = true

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
	gpuNode1.Device[0].Type = "NVIDIA"
	gpuNode1.Device[0].Number = 10

	gpuNode1.Device[1] = vgpu.NewGPUDevice(0, 20000)
	gpuNode1.Device[1].Type = "NVIDIA"
	gpuNode1.Device[1].Number = 10

	gpuNode1.Device[2] = vgpu.NewGPUDevice(0, 30000)
	gpuNode1.Device[2].Type = "NVIDIA"
	gpuNode1.Device[2].Number = 10

	var ok bool
	gpuNode1.Sharing, ok = vgpu.GetSharingHandler("hami-core")
	if !ok {
		t.Errorf("get shring handler failed")
	}

	gpunumber := v1.ResourceName("volcano.sh/vgpu-number")
	gpuvcore := v1.ResourceName("volcano.sh/vgpu-cores")

	vgpu.VGPUEnable = true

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

func TestDeviceShareInit(t *testing.T) {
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

			err := initializer.Init()
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected Init error, got nil")
				}
				if len(api.RegisteredDevices) != 0 {
					t.Errorf("failed Init must not register devices, got %v", api.RegisteredDevices)
				}
				if gpushare.GpuSharingEnable || gpushare.GpuNumberEnable || gpushare.NodeLockEnable ||
					vgpu.VGPUEnable || vgpu.NodeLockEnable || vnpu.AscendMindClusterVNPUEnable ||
					hami.AscendHAMiVNPUEnable || hami.NodeLockEnable {
					t.Errorf("failed Init must not enable global device flags, got gpuSharing=%v gpuNumber=%v gpuShareNodeLock=%v vgpu=%v vgpuNodeLock=%v mindCluster=%v hami=%v hamiNodeLock=%v",
						gpushare.GpuSharingEnable, gpushare.GpuNumberEnable, gpushare.NodeLockEnable,
						vgpu.VGPUEnable, vgpu.NodeLockEnable, vnpu.AscendMindClusterVNPUEnable,
						hami.AscendHAMiVNPUEnable, hami.NodeLockEnable)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected Init error: %v", err)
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

func TestOnSessionOpen_AscendMissingDeviceFailClosed(t *testing.T) {
	resetDeviceShareState(t)
	framework.RegisterPluginBuilder(PluginName, New)
	defer framework.CleanupPluginBuilders()

	p := New(framework.Arguments{AscendHAMiVNPUEnable: true})
	if err := p.(framework.PluginInitializer).Init(); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	ascendPod := util.BuildPod("default", "ascend-pod", "", v1.PodPending, v1.ResourceList{
		"huawei.com/Ascend310P": resource.MustParse("1"),
	}, "pg1", nil, nil)
	cpuPod := util.BuildPod("default", "cpu-pod", "", v1.PodPending, v1.ResourceList{
		v1.ResourceCPU: resource.MustParse("1"),
	}, "pg2", nil, nil)

	nodeMissingAscend := api.NewNodeInfo(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cpu-node"}})
	delete(nodeMissingAscend.Others, "Ascend310P")

	nodeEmptyAscend := api.NewNodeInfo(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "empty-ascend-node"}})
	nodeEmptyAscend.Others["Ascend310P"] = &hami.AscendDevices{
		Type:    "Ascend310P",
		Devices: map[string]*hami.AscendDevice{},
	}

	enablePredicate := true
	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{{
			Name:             PluginName,
			EnabledPredicate: &enablePredicate,
			Arguments:        map[string]interface{}{AscendHAMiVNPUEnable: true},
		}},
	}}
	mockCache := &cache.SchedulerCache{
		Nodes: map[string]*api.NodeInfo{
			nodeMissingAscend.Name: nodeMissingAscend,
			nodeEmptyAscend.Name:   nodeEmptyAscend,
		},
		Jobs:              map[api.JobID]*api.JobInfo{},
		Queues:            map[api.QueueID]*api.QueueInfo{},
		HyperNodesInfo:    api.NewHyperNodesInfo(nil),
		InUseNodesInShard: sets.Set[string]{},
	}
	ssn := framework.OpenSession(mockCache, tiers, nil)
	defer framework.CloseSession(ssn)

	tests := []struct {
		name    string
		pod     *v1.Pod
		node    *api.NodeInfo
		wantErr bool
	}{
		{
			name:    "ascend request fails closed when node lacks AscendDevices",
			pod:     ascendPod,
			node:    nodeMissingAscend,
			wantErr: true,
		},
		{
			name:    "ascend request fails closed when node has zero Ascend devices",
			pod:     ascendPod,
			node:    nodeEmptyAscend,
			wantErr: true,
		},
		{
			name:    "cpu pod fits on node lacking AscendDevices",
			pod:     cpuPod,
			node:    nodeMissingAscend,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ssn.PredicateFn(api.NewTaskInfo(tt.pod), tt.node)
			if tt.wantErr && err == nil {
				t.Errorf("expected predicate error for %s, got nil", tt.name)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("expected predicate success for %s, got %v", tt.name, err)
			}
		})
	}
}

func TestOnSessionOpen_SchedulePolicy(t *testing.T) {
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

	for _, policy := range []string{"binpack", "spread"} {
		tiers := []conf.Tier{{
			Plugins: []conf.PluginOption{{
				Name: PluginName,
				Arguments: map[string]interface{}{
					SchedulePolicyArgument: policy,
				},
			}},
		}}
		ssn := framework.OpenSession(mockCache, tiers, nil)
		framework.CloseSession(ssn)
		if vgpu.SchedulePolicy != policy {
			t.Errorf("vgpu.SchedulePolicy = %q, want %q", vgpu.SchedulePolicy, policy)
		}
	}
}
