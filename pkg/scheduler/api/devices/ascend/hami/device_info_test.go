/*
Copyright 2025 The Volcano Authors.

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

package hami

import (
	"context"
	"fmt"
	"testing"
	"time"

	"volcano.sh/volcano/pkg/scheduler/api/devices"
	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/third_party/hami/util"

	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v2"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

var config_yaml = `
vnpus:
- chipName: 910A
  commonWord: Ascend910A
  resourceName: huawei.com/Ascend910A
  resourceMemoryName: huawei.com/Ascend910A-memory
  memoryAllocatable: 32768
  memoryCapacity: 32768
  aiCore: 30
  templates:
    - name: vir02
      memory: 2184
      aiCore: 2
    - name: vir04
      memory: 4369
      aiCore: 4
    - name: vir08
      memory: 8738
      aiCore: 8
    - name: vir16
      memory: 17476
      aiCore: 16
- chipName: 910B2
  commonWord: Ascend910B2
  resourceName: huawei.com/Ascend910B2
  resourceMemoryName: huawei.com/Ascend910B2-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 24
  aiCPU: 6
  templates:
    - name: vir03_1c_8g
      memory: 8192
      aiCore: 3
      aiCPU: 1
    - name: vir06_1c_16g
      memory: 16384
      aiCore: 6
      aiCPU: 1
    - name: vir12_3c_32g
      memory: 32768
      aiCore: 12
      aiCPU: 3
- chipName: 910B3
  commonWord: Ascend910B3
  resourceName: huawei.com/Ascend910B3
  resourceMemoryName: huawei.com/Ascend910B3-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 20
  aiCPU: 7
  templates:
    - name: vir05_1c_16g
      memory: 16384
      aiCore: 5
      aiCPU: 1
    - name: vir10_3c_32g
      memory: 32768
      aiCore: 10
      aiCPU: 3
- chipName: 910B4-1
  commonWord: Ascend910B4-1
  resourceName: huawei.com/Ascend910B4-1
  resourceMemoryName: huawei.com/Ascend910B4-1-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 20
  aiCPU: 7
  templates:
    - name: vir05_1c_8g
      memory: 8192
      aiCore: 5
      aiCPU: 1
    - name: vir10_3c_16g
      memory: 16384
      aiCore: 10
      aiCPU: 3
- chipName: 910B4
  commonWord: Ascend910B4
  resourceName: huawei.com/Ascend910B4
  resourceMemoryName: huawei.com/Ascend910B4-memory
  memoryAllocatable: 32768
  memoryCapacity: 32768
  aiCore: 20
  aiCPU: 7
  templates:
    - name: vir05_1c_8g
      memory: 8192
      aiCore: 5
      aiCPU: 1
    - name: vir10_3c_16g
      memory: 16384
      aiCore: 10
      aiCPU: 3
- chipName: 310P3
  commonWord: Ascend310P
  resourceName: huawei.com/Ascend310P
  resourceMemoryName: huawei.com/Ascend310P-memory
  memoryAllocatable: 21527
  memoryCapacity: 24576
  aiCore: 8
  aiCPU: 7
  templates:
    - name: vir01
      memory: 3072
      aiCore: 1
      aiCPU: 1
    - name: vir02
      memory: 6144
      aiCore: 2
      aiCPU: 2
    - name: vir04
      memory: 12288
      aiCore: 4
      aiCPU: 4
nvidia:
  resourceCountName: volcano.sh/vgpu-number
  resourceMemoryName: volcano.sh/vgpu-memory
  resourceMemoryPercentageName: volcano.sh/vgpu-memory-percentage
  resourceCoreName: volcano.sh/vgpu-cores
  overwriteEnv: false
  defaultMemory: 0
  defaultCores: 0
  defaultGPUNum: 1
  deviceSplitCount: 10
  deviceMemoryScaling: 1
  deviceCoreScaling: 1
  gpuMemoryFactor: 1
  knownMigGeometries:
  - models: [ "A30" ]
    allowedGeometries:
      - group: group1
        geometries: 
        - name: 1g.6gb
          memory: 6144
          count: 4
      - group: group2
        geometries: 
        - name: 2g.12gb
          memory: 12288
          count: 2
      - group: group3
        geometries: 
        - name: 4g.24gb
          memory: 24576
          count: 1
`

func yamlStringToConfig(yamlStr string) (*config.Config, error) {
	var config config.Config
	err := yaml.Unmarshal([]byte(yamlStr), &config)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal YAML: %v", err)
	}
	return &config, nil
}

func Test_trimMemory(t *testing.T) {
	conf, err := yamlStringToConfig(config_yaml)
	assert.Nil(t, err)
	dev := AscendDevice{
		config: conf.VNPUConfigs()[len(conf.VNPUConfigs())-1],
	}
	tests := []struct {
		name     string
		inputMem int64
		wantMem  int64
	}{
		{"test1", 0, 3072},
		{"test2", 1, 3072},
		{"test3", 100, 3072},
		{"test4", 3071, 3072},
		{"test5", 3072, 3072},
		{"test6", 3073, 6144},
		{"test7", 6143, 6144},
		{"test8", 6144, 6144},
		{"test9", 6144, 6144},
		{"test10", 6145, 12288},
		{"test11", 12288, 12288},
		{"test12", 12289, 21527},
		{"test13", 21527, 21527},
		{"test14", 21528, 21527},
		{"test15", 24576, 21527},
		{"test16", 24577, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := dev.trimMemory(tt.inputMem)
			assert.Equal(t, tt.wantMem, got)
		})
	}
}

func Test_fit(t *testing.T) {
	conf, err := yamlStringToConfig(config_yaml)
	assert.Nil(t, err)
	ascend310PConfig := conf.VNPUConfigs()[len(conf.VNPUConfigs())-1]
	deviceInfo := &devices.DeviceInfo{
		ID:      "68496E64-20E05477-92C31323-6E78030A-BD003019",
		Index:   0,
		Count:   7,
		Devcore: 8,
		Devmem:  21527,
	}
	tests := []struct {
		name       string
		req        *devices.ContainerDeviceRequest
		dev        *AscendDevice
		isHAMiCore bool
		result     bool
	}{
		{
			name: "test1",
			req: &devices.ContainerDeviceRequest{
				Nums:   1,
				Type:   "Ascend310P",
				Memreq: 1024,
			},
			dev: &AscendDevice{
				config:     ascend310PConfig,
				DeviceInfo: deviceInfo,
				DeviceUsage: &devices.DeviceUsage{
					Used:    1,
					Usedmem: 3072,
				},
			},
			isHAMiCore: false,
			result:     true,
		},
		{
			name: "test2",
			req: &devices.ContainerDeviceRequest{
				Nums:   1,
				Type:   "Ascend310P",
				Memreq: 21527,
			},
			dev: &AscendDevice{
				config:     ascend310PConfig,
				DeviceInfo: deviceInfo,
				DeviceUsage: &devices.DeviceUsage{
					Used:    1,
					Usedmem: 3072,
				},
			},
			isHAMiCore: false,
			result:     false,
		},
		{
			name: "test3",
			req: &devices.ContainerDeviceRequest{
				Nums:   1,
				Type:   "Ascend310P",
				Memreq: 6144,
			},
			dev: &AscendDevice{
				config:     ascend310PConfig,
				DeviceInfo: deviceInfo,
				DeviceUsage: &devices.DeviceUsage{
					Used:    1,
					Usedmem: 12288,
				},
			},
			isHAMiCore: false,
			result:     true,
		},
		{
			name: "test4",
			req: &devices.ContainerDeviceRequest{
				Nums:   1,
				Type:   "Ascend310P",
				Memreq: 24576,
			},
			dev: &AscendDevice{
				config:     ascend310PConfig,
				DeviceInfo: deviceInfo,
				DeviceUsage: &devices.DeviceUsage{
					Used:    0,
					Usedmem: 0,
				},
			},
			isHAMiCore: false,
			result:     false,
		},
		{
			name: "test5_core",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   6144,
				Coresreq: 4,
			},
			dev: &AscendDevice{
				config:     ascend310PConfig,
				DeviceInfo: deviceInfo,
				DeviceUsage: &devices.DeviceUsage{
					Used:      1,
					Usedmem:   12288,
					Usedcores: 6,
				},
			},
			isHAMiCore: false,
			result:     false,
		},
		{
			name: "hami_core_mode_should_fail_when_node_not_support_hami_vnpu_core",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 20,
			},
			dev: &AscendDevice{
				config:       ascend310PConfig,
				DeviceInfo:   deviceInfo,
				DeviceUsage:  &devices.DeviceUsage{},
				hamiVnpuCore: false,
			},
			isHAMiCore: true,
			result:     false,
		},
		{
			name: "hami_core_mode_should_fail_when_core_is_insufficient",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 20,
			},
			dev: &AscendDevice{
				config:     ascend310PConfig,
				DeviceInfo: deviceInfo,
				DeviceUsage: &devices.DeviceUsage{
					Usedcores: 90,
				},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     false,
		},
		{
			name: "hami_core_mode_should_pass_when_node_support_hami_vnpu_core",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 20,
			},
			dev: &AscendDevice{
				config:       ascend310PConfig,
				DeviceInfo:   deviceInfo,
				DeviceUsage:  &devices.DeviceUsage{},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     true,
		},
		{
			name: "hami_core_oversell_admits_second_40_when_budget_150",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 40,
			},
			dev: &AscendDevice{
				config: ascend310PConfig,
				DeviceInfo: &devices.DeviceInfo{
					ID:      deviceInfo.ID,
					Index:   0,
					Count:   8,
					Devcore: 150,
					Devmem:  21527,
				},
				DeviceUsage: &devices.DeviceUsage{
					Used:      1,
					Usedmem:   1024,
					Usedcores: 40,
				},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     true,
		},
		{
			name: "hami_core_oversell_rejects_third_40_when_budget_150",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 40,
			},
			dev: &AscendDevice{
				config: ascend310PConfig,
				DeviceInfo: &devices.DeviceInfo{
					ID:      deviceInfo.ID,
					Index:   0,
					Count:   8,
					Devcore: 150,
					Devmem:  21527,
				},
				DeviceUsage: &devices.DeviceUsage{
					Used:      2,
					Usedmem:   2048,
					Usedcores: 120,
				},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     false,
		},
		{
			name: "hami_core_full_core_stays_exclusive_on_oversold_card",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 100,
			},
			dev: &AscendDevice{
				config: ascend310PConfig,
				DeviceInfo: &devices.DeviceInfo{
					ID:      deviceInfo.ID,
					Index:   0,
					Count:   8,
					Devcore: 150,
					Devmem:  21527,
				},
				DeviceUsage: &devices.DeviceUsage{
					Used:      1,
					Usedmem:   1024,
					Usedcores: 40,
				},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     false,
		},
		{
			name: "hami_core_rejects_share_after_exclusive_occupant_on_oversold_card",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 40,
			},
			dev: &AscendDevice{
				config: ascend310PConfig,
				DeviceInfo: &devices.DeviceInfo{
					ID:      deviceInfo.ID,
					Index:   0,
					Count:   8,
					Devcore: 150,
					Devmem:  21527,
				},
				DeviceUsage: &devices.DeviceUsage{
					Used:      1,
					Usedmem:   4096,
					Usedcores: 100,
				},
				PodMap: map[string]*devices.DeviceUsage{
					"pod-a": {Used: 1, Usedmem: 4096, Usedcores: 100},
				},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     false,
		},
		{
			name: "hami_core_two_shared_50_still_fit_under_oversell",
			req: &devices.ContainerDeviceRequest{
				Nums:     1,
				Type:     "Ascend310P",
				Memreq:   1024,
				Coresreq: 40,
			},
			dev: &AscendDevice{
				config: ascend310PConfig,
				DeviceInfo: &devices.DeviceInfo{
					ID:      deviceInfo.ID,
					Index:   0,
					Count:   8,
					Devcore: 150,
					Devmem:  21527,
				},
				DeviceUsage: &devices.DeviceUsage{
					Used:      2,
					Usedmem:   2048,
					Usedcores: 100,
				},
				PodMap: map[string]*devices.DeviceUsage{
					"pod-a": {Used: 1, Usedmem: 1024, Usedcores: 50},
					"pod-b": {Used: 1, Usedmem: 1024, Usedcores: 50},
				},
				hamiVnpuCore: true,
			},
			isHAMiCore: true,
			result:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := fit(tt.req, tt.dev, tt.isHAMiCore)
			assert.Equal(t, tt.result, ret)
		})
	}
}

func TestHamiCorePercentBudget(t *testing.T) {
	cases := []struct {
		in, want int32
	}{
		{0, 100},
		{8, 100},
		{30, 100},
		{100, 100},
		{150, 150},
		{200, 200},
	}
	for _, tc := range cases {
		if got := hamiCorePercentBudget(tc.in); got != tc.want {
			t.Fatalf("hamiCorePercentBudget(%d)=%d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestAscendDevicesFilterNodeErrorClassification(t *testing.T) {
	newPod := func(deviceCount, deviceMemory string) *v1.Pod {
		return &v1.Pod{
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name: "worker",
					Resources: v1.ResourceRequirements{
						Limits: v1.ResourceList{
							"huawei.com/Ascend910A":        resource.MustParse(deviceCount),
							"huawei.com/Ascend910A-memory": resource.MustParse(deviceMemory),
						},
					},
				}},
			},
		}
	}

	tests := []struct {
		name    string
		devices map[string]*AscendDevice
		pod     *v1.Pod
		status  int
	}{
		{
			name: "insufficient device capacity is retryable",
			devices: map[string]*AscendDevice{
				"device-1": func() *AscendDevice {
					device := createTestAscendAllocateDevice("device-1")
					device.DeviceUsage.Used = 1
					device.DeviceUsage.Usedmem = 32768
					return device
				}(),
			},
			pod:    newPod("1", "32768"),
			status: devices.Unschedulable,
		},
		{
			name:    "missing device inventory is an error",
			devices: map[string]*AscendDevice{},
			pod:     newPod("1", "32768"),
			status:  devices.Error,
		},
		{
			name: "invalid multi-device partial memory request is an error",
			devices: map[string]*AscendDevice{
				"device-1": func() *AscendDevice {
					device := createTestAscendAllocateDevice("device-1")
					device.config.Templates = []config.Template{{Name: "vir01", Memory: 4096, AICore: 1}}
					return device
				}(),
			},
			pod:    newPod("2", "4096"),
			status: devices.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ascendDevices := createTestAscendDevices("node-a", "Ascend910A", test.devices)
			status, _, err := ascendDevices.FilterNode(test.pod, binpackPolicy)

			assert.Error(t, err)
			assert.Equal(t, test.status, status)
		})
	}
}

func TestAscendDevice_GetNodeDevices_HAMiVnpuCore(t *testing.T) {
	deviceRegisterAnno := fmt.Sprintf("%s/node-register-%s", util.HAMiAnnotationsPrefix, "Ascend910A")
	testNodeDevicesJSON := `[{"id":"dev-1","index":0,"count":1,"devmem":32768,"devcore":30}]`
	oversellNodeDevicesJSON := `[{"id":"dev-1","index":0,"count":1,"devmem":32768,"devcore":150}]`
	dev := &AscendDevice{
		nodeRegisterAnno: deviceRegisterAnno,
	}
	var conf config.VNPUsConfig

	tests := []struct {
		name           string
		annotations    map[string]string
		expectSupport  bool
		expectDevcore  int32
	}{
		{
			name: "node_support_hami_vnpu_core",
			annotations: map[string]string{
				deviceRegisterAnno:         testNodeDevicesJSON,
				VNPUNodeSelectorAnnotation: "true",
			},
			expectSupport: true,
			expectDevcore: hamiCorePercentBase, // physical AICore 30 → percentage budget 100
		},
		{
			name: "node_support_hami_vnpu_core_keeps_oversell_budget",
			annotations: map[string]string{
				deviceRegisterAnno:         oversellNodeDevicesJSON,
				VNPUNodeSelectorAnnotation: "true",
			},
			expectSupport: true,
			expectDevcore: 150,
		},
		{
			name: "node_not_support_hami_vnpu_core",
			annotations: map[string]string{
				deviceRegisterAnno:         testNodeDevicesJSON,
				VNPUNodeSelectorAnnotation: "false",
			},
			expectSupport: false,
			expectDevcore: 30,
		},
		{
			name: "node_without_hami_vnpu_core_annotation",
			annotations: map[string]string{
				deviceRegisterAnno: testNodeDevicesJSON,
			},
			expectSupport: false,
			expectDevcore: 30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := v1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-node",
					Annotations: tt.annotations,
				},
			}

			nodeDevices, nodeSupportHamiCore, err := dev.getNodeDevices(&node, conf)
			assert.NoError(t, err)
			assert.Len(t, nodeDevices, 1)
			assert.Equal(t, tt.expectSupport, nodeSupportHamiCore)
			assert.Equal(t, tt.expectDevcore, nodeDevices[0].Devcore)
		})
	}
}

func Test_verifyReq(t *testing.T) {
	conf, err := yamlStringToConfig(config_yaml)
	assert.Nil(t, err)
	dev := AscendDevice{
		config: conf.VNPUConfigs()[len(conf.VNPUConfigs())-1],
	}
	tests := []struct {
		name string
		req  devices.ContainerDeviceRequest
		pass bool
	}{
		{
			"single_device_with_partial_memory_should_pass",
			devices.ContainerDeviceRequest{
				Nums:             1,
				Type:             "Ascend910B2C",
				Memreq:           1024,
				MemPercentagereq: 100,
				Coresreq:         0,
			},
			true,
		},
		{
			"multiple_devices_with_partial_memory_should_fail",
			devices.ContainerDeviceRequest{
				Nums:             2,
				Type:             "Ascend910B2C",
				Memreq:           1024,
				MemPercentagereq: 100,
				Coresreq:         0,
			},
			false,
		},
		{
			"multiple_devices_with_full_memory_should_pass",
			devices.ContainerDeviceRequest{
				Nums:             2,
				Type:             "Ascend910B2C",
				Memreq:           21527,
				MemPercentagereq: 100,
				Coresreq:         0,
			},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyReq(tt.req, &dev)
			if tt.pass {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestAscendDevices_AddResource(t *testing.T) {
	tests := []struct {
		name          string
		ascendDevices *AscendDevices
		pod           *v1.Pod
		expectedUsage map[string]*devices.DeviceUsage // device ID -> expected DeviceUsage
	}{
		{
			name: "Successfully add single device resource",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "device-1,Ascend910,16000,50",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      1,
					Usedmem:   16000,
					Usedcores: 50,
				},
			},
		},
		{
			name: "Successfully add multiple device resources",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
				"device-2": createTestAscendDevice("device-2", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "device-1,Ascend910,8000,25:device-2,Ascend910,8000,25",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      1,
					Usedmem:   8000,
					Usedcores: 25,
				},
				"device-2": {
					Used:      1,
					Usedmem:   8000,
					Usedcores: 25,
				},
			},
		},
		{
			name: "Add resource to existing device usage - accumulate",
			ascendDevices: func() *AscendDevices {
				ads := createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
					"device-1": createTestAscendDevice("device-1", 100, 32000, 1, 8000, 25, map[string]*devices.DeviceUsage{
						"existing-pod": {Used: 1, Usedmem: 8000, Usedcores: 25},
					}),
				})
				return ads
			}(),
			pod: createTestPod("new-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "device-1,Ascend910,8000,25",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      2,     // Should increase from 1 to 2
					Usedmem:   16000, // Should increase from 8000 to 16000
					Usedcores: 50,    // Should increase from 25 to 50
				},
			},
		},
		{
			name: "Add same pod multiple times - should not duplicate",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "device-1,Ascend910,16000,50",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      1,
					Usedmem:   16000,
					Usedcores: 50,
				},
			},
		},
		{
			name: "Pod has invalid annotation format",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "invalid format",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      0,
					Usedmem:   0,
					Usedcores: 0,
				},
			},
		},
		{
			name: "Pod missing required annotation",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      0,
					Usedmem:   0,
					Usedcores: 0,
				},
			},
		},
		{
			name: "Device not found in devices map",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "non-existent-device,Ascend910,16000,50",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      0,
					Usedmem:   0,
					Usedcores: 0,
				},
			},
		},
		{
			name: "Multiple containers with different devices",
			ascendDevices: createTestAscendDevices("node1", "Ascend910", map[string]*AscendDevice{
				"device-1": createTestAscendDevice("device-1", 100, 32000, 0, 0, 0, nil),
				"device-2": createTestAscendDevice("device-2", 100, 32000, 0, 0, 0, nil),
				"device-3": createTestAscendDevice("device-3", 100, 32000, 0, 0, 0, nil),
			}),
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: "device-1,Ascend910,4000,10:device-2,Ascend910,4000,10",
			}),
			expectedUsage: map[string]*devices.DeviceUsage{
				"device-1": {
					Used:      1,
					Usedmem:   4000,
					Usedcores: 10,
				},
				"device-2": {
					Used:      1,
					Usedmem:   4000,
					Usedcores: 10,
				},
				"device-3": {
					Used:      0,
					Usedmem:   0,
					Usedcores: 0,
				},
			},
		},
		{
			name:          "Nil AscendDevices receiver",
			ascendDevices: nil,
			pod: createTestPod("test-pod", "ns1", map[string]string{
				devices.SupportDevices["Ascend910"]: `[{"UUID":"device-1","Type":"Ascend910","Usedmem":16000,"Usedcores":50}]`,
			}),
			expectedUsage: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Handle nil receiver case separately
			if tt.ascendDevices == nil {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("AddResource panicked with nil receiver: %v", r)
					}
				}()
				tt.ascendDevices.AddResource(tt.pod)
				return
			}

			// For test case where adding same pod twice
			if tt.name == "Add same pod multiple times - should not duplicate" {
				// First addition
				tt.ascendDevices.AddResource(tt.pod)
				// Second addition (should not duplicate)
				tt.ascendDevices.AddResource(tt.pod)
			} else {
				tt.ascendDevices.AddResource(tt.pod)
			}

			// Verify resource usage for each device
			for deviceID, expected := range tt.expectedUsage {
				dev, exists := tt.ascendDevices.Devices[deviceID]
				if !exists && expected.Used > 0 {
					t.Errorf("Device %s not found in AscendDevices", deviceID)
					continue
				}
				if dev != nil {
					if dev.DeviceUsage.Used != expected.Used {
						t.Errorf("Device %s: Expected Used=%d, got %d", deviceID, expected.Used, dev.DeviceUsage.Used)
					}
					if dev.DeviceUsage.Usedmem != expected.Usedmem {
						t.Errorf("Device %s: Expected Usedmem=%d, got %d", deviceID, expected.Usedmem, dev.DeviceUsage.Usedmem)
					}
					if dev.DeviceUsage.Usedcores != expected.Usedcores {
						t.Errorf("Device %s: Expected Usedcores=%d, got %d", deviceID, expected.Usedcores, dev.DeviceUsage.Usedcores)
					}
				}
			}
		})
	}
}

func TestAllocateAddsNodeLockAscendWhenEnabled(t *testing.T) {
	prev := devices.GetDeviceFlags()
	next := prev
	next.NodeLockEnable = true
	devices.SetDeviceFlags(next)
	defer devices.SetDeviceFlags(prev)
	cleanupKeys := setupReleaseTestKeys()
	defer cleanupKeys()

	nodeName := "test-node-lock-enabled"
	pod := createTestPod("allocate-node-lock", "default", map[string]string{})
	client := fake.NewSimpleClientset(&v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        nodeName,
			Annotations: map[string]string{},
		},
	}, pod.DeepCopy())

	ads := &AscendDevices{
		NodeName: nodeName,
		Type:     "Ascend910A",
		Devices: map[string]*AscendDevice{
			"device-1": createTestAscendAllocateDevice("device-1"),
		},
	}
	_, err := ads.Allocate(client, pod)
	assert.NoError(t, err)

	gotNode, getErr := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	assert.NoError(t, getErr)

	lockValue, ok := gotNode.Annotations[NodeLockAscend]
	assert.True(t, ok, "expected node annotation %q to be set", NodeLockAscend)
	assert.NotEmpty(t, lockValue)
	_, parseErr := time.Parse(time.RFC3339, lockValue)
	assert.NoError(t, parseErr, "lock annotation should be an RFC3339 timestamp")
}

func createTestAscendDevices(nodeName, deviceType string, devices map[string]*AscendDevice) *AscendDevices {
	return &AscendDevices{
		NodeName: nodeName,
		Type:     deviceType,
		Devices:  devices,
		Policy:   binpackPolicy,
	}
}

func createTestAscendDevice(id string, totalCores, totalMem int32, used, usedmem, usedcores int32, existingPods map[string]*devices.DeviceUsage) *AscendDevice {
	device := &AscendDevice{
		DeviceInfo: &devices.DeviceInfo{
			ID:      id,
			Devcore: totalCores,
			Devmem:  totalMem,
			Count:   1,
		},
		DeviceUsage: &devices.DeviceUsage{
			Used:      used,
			Usedmem:   usedmem,
			Usedcores: usedcores,
		},
		PodMap: make(map[string]*devices.DeviceUsage),
		config: config.VNPUConfig{
			CommonWord:         "Ascend910",
			ResourceName:       "huawei.com/Ascend910",
			ResourceMemoryName: "huawei.com/Ascend910Memory",
			MemoryCapacity:     32000,
			MemoryAllocatable:  32000,
		},
	}

	// Add existing pods to PodMap
	for podUID, usage := range existingPods {
		device.PodMap[podUID] = &devices.DeviceUsage{
			Used:      usage.Used,
			Usedmem:   usage.Usedmem,
			Usedcores: usage.Usedcores,
		}
	}

	return device
}

func createTestAscendAllocateDevice(id string) *AscendDevice {
	return &AscendDevice{
		DeviceInfo: &devices.DeviceInfo{
			ID:      id,
			Devcore: 30,
			Devmem:  32768,
			Count:   1,
		},
		DeviceUsage: &devices.DeviceUsage{
			Used:      0,
			Usedmem:   0,
			Usedcores: 0,
		},
		PodMap: make(map[string]*devices.DeviceUsage),
		config: config.VNPUConfig{
			CommonWord:         "Ascend910A",
			ResourceName:       "huawei.com/Ascend910A",
			ResourceMemoryName: "huawei.com/Ascend910A-memory",
			MemoryCapacity:     32768,
			MemoryAllocatable:  32768,
		},
	}
}

func createTestPod(name, namespace string, annotations map[string]string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			UID:         getTestUID(name),
			Annotations: annotations,
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name: "test-container",
				},
			},
		},
	}
}

func getTestUID(podName string) types.UID {
	return types.UID(podName + "-uid-1234")
}

const (
	testInRequestKey = "hami.io/Ascend910A-devices-to-allocate"
	testSupportKey   = "hami.io/Ascend910A-devices-allocated"
	testHuaweiKey    = "huawei.com/Ascend910A"
)

// setupReleaseTestKeys populates the global device key maps needed by Release and
// returns a cleanup function to restore them.  This avoids leaking state across
// tests via init().
func setupReleaseTestKeys() func() {
	prevInReq, prevSup := devices.InRequestDevices["Ascend910A"], devices.SupportDevices["Ascend910A"]
	devices.InRequestDevices["Ascend910A"] = testInRequestKey
	devices.SupportDevices["Ascend910A"] = testSupportKey
	return func() {
		if prevInReq == "" {
			delete(devices.InRequestDevices, "Ascend910A")
		} else {
			devices.InRequestDevices["Ascend910A"] = prevInReq
		}
		if prevSup == "" {
			delete(devices.SupportDevices, "Ascend910A")
		} else {
			devices.SupportDevices["Ascend910A"] = prevSup
		}
	}
}

func hamiPodWithAnnotations(phase string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "default",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations: "node-a",
				util.AssignedTimeAnnotations: "1700000000",
				util.DeviceBindPhase:         phase,
				util.BindTimeAnnotations:     "1700000000",
				"predicate-time":             "1700000000",
				testInRequestKey:             "GPU-aaaa,Ascend910A,4096,0",
				testSupportKey:               "GPU-aaaa,Ascend910A,4096,0",
				testHuaweiKey:                `[{"UUID":"GPU-aaaa","Temp":"vir04"}]`,
				"keep-me":                    "yes",
			},
		},
	}
}

func TestHAMiReleaseReturnsSpeculativeAnnotationKeys(t *testing.T) {
	cleanup := setupReleaseTestKeys()
	defer cleanup()

	pod := hamiPodWithAnnotations("allocating")
	client := fake.NewSimpleClientset(pod)
	ads := &AscendDevices{NodeName: "node-a"}

	reservation, err := ads.Release(client, pod)
	if err != nil {
		t.Fatalf("Release returned error: %v", err)
	}

	for _, k := range []string{
		util.AssignedNodeAnnotations,
		util.DeviceBindPhase,
		"predicate-time",
		testInRequestKey,
		testSupportKey,
		testHuaweiKey,
	} {
		if _, ok := pod.Annotations[k]; !ok {
			t.Errorf("in-memory annotation %s should not be removed during Release", k)
		}
		if reservation == nil || reservation.Annotations == nil {
			t.Fatalf("Release should return annotation keys removed from TaskInfo.PodAnnotations")
		}
		if _, ok := reservation.Annotations[k]; !ok {
			t.Errorf("reservation should request deletion of annotation %s", k)
		}
	}
	if pod.Annotations["keep-me"] != "yes" {
		t.Errorf("non-device annotation must be preserved in-memory")
	}

	got, err := client.CoreV1().Pods("default").Get(context.Background(), "worker-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if _, ok := got.Annotations[util.AssignedNodeAnnotations]; !ok {
		t.Errorf("apiserver annotation %s should not be removed during Release", util.AssignedNodeAnnotations)
	}
	if got.Annotations["keep-me"] != "yes" {
		t.Errorf("non-device annotation must be preserved on apiserver")
	}
}

func TestHAMiReleaseKeepsCommittedAnnotations(t *testing.T) {
	cleanup := setupReleaseTestKeys()
	defer cleanup()

	pod := hamiPodWithAnnotations("success")
	client := fake.NewSimpleClientset(pod)
	ads := &AscendDevices{NodeName: "node-a"}

	if _, err := ads.Release(client, pod); err != nil {
		t.Fatalf("Release returned error: %v", err)
	}
	if pod.Annotations[util.AssignedNodeAnnotations] != "node-a" {
		t.Errorf("committed pod's vgpu-node must be preserved")
	}
	if pod.Annotations[util.DeviceBindPhase] != "success" {
		t.Errorf("committed pod's bind-phase must be preserved")
	}
}

func TestCalScore(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		usage  *devices.DeviceUsage
		info   *devices.DeviceInfo
		want   float64
	}{
		{
			name:   "spread rewards idle device",
			policy: spreadPolicy,
			usage:  &devices.DeviceUsage{Used: 0},
			info:   &devices.DeviceInfo{Devmem: 32768},
			want:   spreadMultiplier,
		},
		{
			name:   "devmem is zero",
			policy: spreadPolicy,
			usage:  &devices.DeviceUsage{Used: 0},
			info:   &devices.DeviceInfo{Devmem: 0},
			want:   0,
		},
		{
			name:   "binpack devmem is zero",
			policy: binpackPolicy,
			usage:  &devices.DeviceUsage{Used: 0},
			info:   &devices.DeviceInfo{Devmem: 0},
			want:   0,
		},
		{
			name:   "spread does not reward shared device",
			policy: spreadPolicy,
			usage:  &devices.DeviceUsage{Used: 1},
			info:   &devices.DeviceInfo{Devmem: 32768},
			want:   0,
		},
		{
			name:   "binpack rewards full device most",
			policy: binpackPolicy,
			usage:  &devices.DeviceUsage{Usedmem: 32768},
			info:   &devices.DeviceInfo{Devmem: 32768},
			want:   binpackMultiplier,
		},
		{
			name:   "binpack does not reward idle device",
			policy: binpackPolicy,
			usage:  &devices.DeviceUsage{Usedmem: 0},
			info:   &devices.DeviceInfo{Devmem: 32768},
			want:   0,
		},
		{
			name:   "binpack scales with memory usage",
			policy: binpackPolicy,
			usage:  &devices.DeviceUsage{Usedmem: 16384},
			info:   &devices.DeviceInfo{Devmem: 32768},
			want:   50,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalScore(tt.policy, tt.usage, tt.info)
			if got != tt.want {
				t.Fatalf("CalScore(%s) = %v, want %v", tt.policy, got, tt.want)
			}
		})
	}
}
