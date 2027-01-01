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

package vgpu_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/actions/enqueue"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/api/devices"
	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/vgpu"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/deviceshare"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/overcommit"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const (
	testVGPUConfigMapName      = "volcano-vgpu-device-config"
	testVGPUConfigMapNamespace = "kube-system"
	testRenamedPercentageName  = "custom.example.com/vgpu-memory-percentage"
)

func buildVGPUNode(name string, gpuMemMB int64) *v1.Node {
	alloc := v1.ResourceList{
		v1.ResourceCPU:    resource.MustParse("8"),
		v1.ResourceMemory: resource.MustParse("32Gi"),
		v1.ResourcePods:   resource.MustParse("110"),
		v1.ResourceName(config.VolcanoVGPUNumber): resource.MustParse("10"),
		v1.ResourceName(config.VolcanoVGPUMemory): *resource.NewQuantity(gpuMemMB, resource.DecimalSI),
		v1.ResourceName(config.VolcanoVGPUCores):  resource.MustParse("100"),
	}
	node := util.BuildNode(name, alloc, map[string]string{})
	node.Annotations[config.VolcanoVGPURegister] = fmt.Sprintf("GPU-0000A,10,%d,NVIDIA,true,hami-core:", gpuMemMB)
	return node
}

func buildVGPUPodAndPG(namespace, podName, pgName string, limits v1.ResourceList) (*v1.Pod, *schedulingv1.PodGroup) {
	req := limits.DeepCopy()
	pod := util.BuildPod(namespace, podName, "", v1.PodPending, req, pgName, nil, nil)
	pod.Spec.Containers[0].Resources.Limits = limits.DeepCopy()
	pg := util.BuildPodGroupWithMinResources(pgName, namespace, "default", 1, nil, limits.DeepCopy(), schedulingv1.PodGroupPending)
	return pod, pg
}

func buildCustomPercentageConfigMap(percentageName string) *v1.ConfigMap {
	return &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testVGPUConfigMapName,
			Namespace: testVGPUConfigMapNamespace,
		},
		Data: map[string]string{
			"device-config.yaml": fmt.Sprintf(
				"nvidia:\n"+
					"  resourceCountName: %s\n"+
					"  resourceMemoryName: %s\n"+
					"  resourceMemoryPercentageName: %s\n"+
					"  resourceCoreName: %s\n",
				config.VolcanoVGPUNumber,
				config.VolcanoVGPUMemory,
				percentageName,
				config.VolcanoVGPUCores,
			),
		},
	}
}

func TestVGPUEnqueueAndAllocateWithMemoryPercentage(t *testing.T) {
	options.Default()

	trueValue := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:               overcommit.PluginName,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name:               gang.PluginName,
					EnabledJobReady:    &trueValue,
					EnabledJobStarving: &trueValue,
				},
				{
					Name:             deviceshare.PluginName,
					EnabledPredicate: &trueValue,
					Arguments: framework.Arguments{
						deviceshare.VGPUEnable:                 true,
						deviceshare.KnownGeometriesCMName:      testVGPUConfigMapName,
						deviceshare.KnownGeometriesCMNamespace: testVGPUConfigMapNamespace,
					},
				},
				{
					Name:             predicates.PluginName,
					EnabledPredicate: &trueValue,
				},
			},
		},
	}
	plugins := map[string]framework.PluginBuilder{
		overcommit.PluginName:  overcommit.New,
		gang.PluginName:        gang.New,
		deviceshare.PluginName: deviceshare.New,
		predicates.PluginName:  predicates.New,
	}

	tests := []struct {
		name               string
		deviceConfigCM     *v1.ConfigMap
		podResources       v1.ResourceList
		expectedIgnored    string
		expectedBinds      int
		expectedBindMap    map[string]string
		expectedStatus     scheduling.PodGroupPhase
		expectedAllocatedM string
	}{
		{
			name: "default config ignores percentage resource and schedules pod",
			podResources: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("1Gi"),
				v1.ResourceName(config.VolcanoVGPUNumber):           resource.MustParse("1"),
				v1.ResourceName(config.VolcanoVGPUMemoryPercentage): resource.MustParse("25"),
			},
			expectedIgnored:    config.VolcanoVGPUMemoryPercentage,
			expectedBinds:      1,
			expectedBindMap:    map[string]string{"default/pod-pct": "node-1"},
			expectedStatus:     scheduling.PodGroupInqueue,
			expectedAllocatedM: "GPU-0000A,NVIDIA,4096,0:",
		},
		{
			name:           "ConfigMap with renamed resourceMemoryPercentageName ignores renamed resource and schedules pod",
			deviceConfigCM: buildCustomPercentageConfigMap(testRenamedPercentageName),
			podResources: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("1Gi"),
				v1.ResourceName(config.VolcanoVGPUNumber):  resource.MustParse("1"),
				v1.ResourceName(testRenamedPercentageName): resource.MustParse("50"),
			},
			expectedIgnored:    testRenamedPercentageName,
			expectedBinds:      1,
			expectedBindMap:    map[string]string{"default/pod-pct": "node-1"},
			expectedStatus:     scheduling.PodGroupInqueue,
			expectedAllocatedM: "GPU-0000A,NVIDIA,8192,0:",
		},
		{
			name: "direct vgpu-memory request within capacity remains schedulable",
			podResources: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("1Gi"),
				v1.ResourceName(config.VolcanoVGPUNumber): resource.MustParse("1"),
				v1.ResourceName(config.VolcanoVGPUMemory): resource.MustParse("4096"),
			},
			expectedIgnored:    config.VolcanoVGPUMemoryPercentage,
			expectedBinds:      1,
			expectedBindMap:    map[string]string{"default/pod-pct": "node-1"},
			expectedStatus:     scheduling.PodGroupInqueue,
			expectedAllocatedM: "GPU-0000A,NVIDIA,4096,0:",
		},
		{
			name: "direct vgpu-memory request exceeding capacity is still rejected by overcommit",
			podResources: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("1"),
				v1.ResourceMemory: resource.MustParse("1Gi"),
				v1.ResourceName(config.VolcanoVGPUNumber): resource.MustParse("1"),
				v1.ResourceName(config.VolcanoVGPUMemory): resource.MustParse("32768"),
			},
			expectedIgnored: config.VolcanoVGPUMemoryPercentage,
			expectedBinds:   0,
			expectedBindMap: map[string]string{},
			expectedStatus:  scheduling.PodGroupPending,
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prevVGPUEnable := vgpu.VGPUEnable
			prevNodeLock := vgpu.NodeLockEnable
			prevPolicy := vgpu.SchedulePolicy
			prevIgnored := api.IgnoredDevicesList.List()

			t.Cleanup(func() {
				predicates.ResetVolumeBindingPluginForTest()
				devices.SetClient(nil)
				config.ResetDevicesConfigForTest()
				api.IgnoredDevicesList.Set(prevIgnored)
				vgpu.VGPUEnable = prevVGPUEnable
				vgpu.NodeLockEnable = prevNodeLock
				vgpu.SchedulePolicy = prevPolicy
			})

			config.ResetDevicesConfigForTest()
			api.IgnoredDevicesList.Set(nil)
			predicates.ResetVolumeBindingPluginForTest()

			if tc.deviceConfigCM != nil {
				devices.SetClient(fake.NewSimpleClientset(tc.deviceConfigCM))
			} else {
				devices.SetClient(fake.NewSimpleClientset())
			}

			// Pre-initialize vGPU flag and device config so cache ingestion
			// builds GPUDevices and populates IgnoredDevicesList before Pod/PG checks.
			vgpu.VGPUEnable = true
			config.InitDevicesConfig(testVGPUConfigMapName, testVGPUConfigMapNamespace)

			node := buildVGPUNode("node-1", 16384)
			pod, pg := buildVGPUPodAndPG("default", "pod-pct", "pg-pct", tc.podResources)
			queue := util.BuildQueue("default", 1, nil)

			expectedTaskStatus := api.Pending
			if tc.expectedBinds > 0 {
				expectedTaskStatus = api.Binding
			}
			testCase := uthelper.TestCommonStruct{
				Name:           tc.name,
				Plugins:        plugins,
				Nodes:          []*v1.Node{node},
				Pods:           []*v1.Pod{pod},
				PodGroups:      []*schedulingv1.PodGroup{pg},
				Queues:         []*schedulingv1.Queue{queue},
				ExpectBindsNum: tc.expectedBinds,
				ExpectBindMap:  tc.expectedBindMap,
				ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{
					"default/pg-pct": {expectedTaskStatus: 1},
				},
				ExpectStatus: map[api.JobID]scheduling.PodGroupPhase{
					"default/pg-pct": tc.expectedStatus,
				},
			}

			ssn := testCase.RegisterSession(tiers, nil)
			defer testCase.Close()

			require.Contains(t, ssn.Nodes, "node-1")
			devObj, ok := ssn.Nodes["node-1"].Others[vgpu.DeviceName].(api.Devices)
			require.True(t, ok, "node-1 should register hamivgpu device")
			assert.Contains(t, devObj.GetIgnoredDevices(), tc.expectedIgnored)
			assert.Contains(t, api.IgnoredDevicesList.List(), tc.expectedIgnored)

			job := ssn.Jobs["default/pg-pct"]
			require.NotNil(t, job)
			assert.NotContains(t, job.GetMinResources().ScalarResources, v1.ResourceName(tc.expectedIgnored))
			task := job.Tasks[api.TaskID(pod.UID)]
			require.NotNil(t, task)
			assert.NotContains(t, task.InitResreq.ScalarResources, v1.ResourceName(tc.expectedIgnored))

			testCase.Run([]framework.Action{enqueue.New(), allocate.New()})
			require.NoError(t, testCase.CheckAll(i))

			if tc.expectedAllocatedM != "" {
				assert.Equal(t, tc.expectedAllocatedM, task.PodAnnotations[vgpu.AssignedIDsAnnotations])
			}
		})
	}
}
