/*
Copyright 2018 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Rewritten tests using TestCommonStruct framework with comprehensive preemption scenarios
- Added TestTopologyAwarePreempt for topology-aware preemption testing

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
	"flag"
	"testing"

	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/capacity"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func init() {
	options.Default()
	klog.InitFlags(nil)
	flag.Set("v", "4")
}

const deviceFitAfterEvictionPluginName = "device-fit-after-eviction"

const normalPreemptBenchmarkPredicatePluginName = "normal-preempt-benchmark-predicate"

type deviceFitAfterEvictionPlugin struct{}

func (p *deviceFitAfterEvictionPlugin) Name() string {
	return deviceFitAfterEvictionPluginName
}

func (p *deviceFitAfterEvictionPlugin) OnSessionOpen(ssn *framework.Session) {
	ssn.AddPredicateFn(p.Name(), func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.Name != "preemptor" {
			return nil
		}

		for _, nodeTask := range node.Tasks {
			if nodeTask.Name == "preemptee" && nodeTask.Status != api.Releasing {
				return api.NewFitErrWithStatus(task, node, &api.Status{
					Code:   api.Unschedulable,
					Reason: "hidden device capacity is occupied",
				})
			}
		}

		return nil
	})
}

func (p *deviceFitAfterEvictionPlugin) OnSessionClose(ssn *framework.Session) {}

type normalPreemptBenchmarkPredicatePlugin struct{}

func (p *normalPreemptBenchmarkPredicatePlugin) Name() string {
	return normalPreemptBenchmarkPredicatePluginName
}

func (p *normalPreemptBenchmarkPredicatePlugin) OnSessionOpen(ssn *framework.Session) {
	ssn.AddPredicateFn(p.Name(), func(task *api.TaskInfo, node *api.NodeInfo) error {
		return nil
	})
}

func (p *normalPreemptBenchmarkPredicatePlugin) OnSessionClose(ssn *framework.Session) {}

func TestPreempt(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		conformance.PluginName: conformance.New,
		gang.PluginName:        gang.New,
		priority.PluginName:    priority.New,
		proportion.PluginName:  proportion.New,
		predicates.PluginName:  predicates.New,
	}
	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)

	// The node's only Pod slot is occupied, so even a preemptor without CPU requests needs eviction.
	// Its claim is already allocated: these cases test victim eligibility, not device reallocation.
	draNode := util.BuildNode("n1", api.BuildResourceList("2", "4Gi", api.ScalarResource{Name: "pods", Value: "1"}), nil)
	draClass := util.BuildDeviceClass("gpu.example.com", []resourcev1.DeviceSelector{{
		CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == 'gpu.example.com'`},
	}}, nil)
	draSlice := util.BuildResourceSlice("slice1", "gpu.example.com", "n1", resourcev1.ResourcePool{
		Name:               "n1",
		Generation:         1,
		ResourceSliceCount: 1,
	}, []resourcev1.Device{util.BuildDevice("gpu-1", nil, nil)})
	allocatedClaim := util.BuildResourceClaim("c1", "claim1", []resourcev1.DeviceRequest{
		util.BuildDeviceRequest("gpu", "gpu.example.com", nil, nil, nil),
	}, nil, nil)
	allocatedClaim.UID = types.UID("claim1")
	allocatedClaim.Status.Allocation = &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{
				Request: "gpu",
				Driver:  "gpu.example.com",
				Pool:    "n1",
				Device:  "gpu-1",
			}},
		},
	}
	draOnlyPod := util.BuildPodWithResourceClaim("c1", "p1", "", v1.PodPending, nil, "pg1", nil, nil,
		[]v1.ResourceClaim{{Name: "gpu"}}, []v1.PodResourceClaim{{
			Name:              "gpu",
			ResourceClaimName: ptr.To("claim1"),
		}})
	draOnlyPod.Spec.Priority = ptr.To(highPrio.Value)
	cpuAndDRAPod := util.BuildPodWithResourceClaim("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "0"), "pg1", nil, nil,
		[]v1.ResourceClaim{{Name: "gpu"}}, []v1.PodResourceClaim{{
			Name:              "gpu",
			ResourceClaimName: ptr.To("claim1"),
		}})
	cpuAndDRAPod.Spec.Priority = ptr.To(highPrio.Value)
	// A PVC counts against the node's CSI attach limit, so a pod without other requests still competes.
	pvcOnlyPod := util.BuildPodWithPriority("c1", "p1", "", v1.PodPending, v1.ResourceList{}, "pg1", nil, nil, ptr.To(highPrio.Value))
	pvcOnlyPod.Spec.Volumes = []v1.Volume{{Name: "data", VolumeSource: v1.VolumeSource{
		PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
	}}}

	tests := []uthelper.TestCommonStruct{
		{
			Name: "do not preempt if there are enough idle resources",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "q1", 3, map[string]int32{"": 3}, schedulingv1beta1.PodGroupInqueue),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
			},
			// If there are enough idle resources on the node, then there is no need to preempt anything.
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("10", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
		},
		{
			Name: "do not preempt if job is pipelined",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue),
				util.BuildPodGroup("pg2", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue),
			},
			// Both pg1 and pg2 jobs are pipelined, because enough pods are already running.
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptee3", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptor2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			// All resources on the node will be in use.
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("3", "3G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
		},
		{
			Name: "preempt one task of different job to fit both jobs on one node",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptor2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "2G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			Name: "preempt enough tasks to fit large task of different job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{"": 3}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			// There are 3 cpus and 3G of memory idle and 3 tasks running each consuming 1 cpu and 1G of memory.
			// Big task requiring 5 cpus and 5G of memory should preempt 2 of 3 running tasks to fit into the node.
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee3", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("5", "5G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("6", "6G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvicted:  []string{"c1/preemptee2", "c1/preemptee1"},
			ExpectEvictNum: 2,
		},
		{
			// case about #3161
			Name: "preempt low priority job in same queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("3", "3G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3161
			Name: "preempt low priority job in same queue: allocatable and has enough resource, don't preempt",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("3", "3G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvictNum: 0,
		},
		{
			// case about issue #2232
			Name: "preempt low priority job in same queue but not pod with preemptable=false or higher priority",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithPriority("c1", "preemptee3", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string), &highPrio.Value),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("3", "3G")),
			},
			ExpectEvicted:  []string{"c1/preemptee2"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3335
			Name: "unBestEffort high-priority pod preempt BestEffort low-priority pod in same queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, v1.ResourceList{}, "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "1"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3335
			Name: "BestEffort high-priority pod preempt BestEffort low-priority pod in same queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, v1.ResourceList{}, "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, v1.ResourceList{}, "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "1"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3642
			Name: "can not preempt resources when task preemption policy is never",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, nil, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithPreemptionPolicy("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string), v1.PreemptNever),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("1", "1Gi", []api.ScalarResource{{Name: "pods", Value: "1"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
			ExpectEvicted:  []string{}, // no victims should be reclaimed
		},
		{
			Name: "continue preempt flow when nominated node is already schedulable",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning),
				util.BuildPodGroup("pg2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithNominatedNodeName("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", "n1", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("4", "4G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectPipeLined: map[string][]string{
				"c1/pg2": {"n1"},
			},
			ExpectEvictNum: 0,
			ExpectEvicted:  []string{},
		},
		{
			Name: "preempt when nominated node no longer exists",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupRunning, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("2", "2G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithNominatedNodeName("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("2", "2G"), "pg2", "deleted-node", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "2G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// Verify that evictions are rolled back when the preemptor cannot be
			// allocated due to queue capacity limits. The node has plenty of idle
			// resources (10 CPU), and victims are preemptable, so evictions will be
			// attempted inside a temporary nodeStmt. However the preemptor requests
			// 4 CPU while the queue capacity is only 3 CPU, so the Allocatable
			// check fails after all victims have been evicted. The temporary
			// statement is discarded and none of the evictions are committed.
			Name: "rollback evictions when preemptor exceeds queue capacity after evicting victims",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("4", "4G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("10", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("3", "3G")),
			},
			ExpectEvictNum: 0,
		},
		{
			// Verify that when preemption succeeds on n2 after failing on n1, only n2's
			// victims are committed — n1's evictions must be discarded by nodeStmt.Discard().
			//
			// n1 victim (1 CPU): after eviction queue.Allocated drops from 5 to 4 CPU;
			// 4 + 3 (preemptor) = 7 > 6 (cap) → Allocatable fails → nodeStmt discarded.
			// n2 victim (4 CPU): after eviction queue.Allocated drops from 5 to 1 CPU;
			// 1 + 3 = 4 ≤ 6 → Allocatable passes → pipeline succeeds → nodeStmt merged.
			//
			// Without the per-node nodeStmt isolation, n1's victim would be committed
			// alongside n2's because the single shared statement would not be rolled back.
			Name: "only commit evictions on the node where preemption succeeds",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
				util.BuildPodGroupWithPrio("pg3", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
			},
			Pods: []*v1.Pod{
				// n1 victim: small — freeing 1 CPU is not enough to satisfy Allocatable
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				// n2 victim: large — freeing 4 CPU brings queue.Allocated within cap
				util.BuildPod("c1", "preemptee2", "n2", v1.PodRunning, api.BuildResourceList("4", "4G"), "pg3", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			// Cluster: 7 CPU total. Queue cap: 6 CPU → deserved = 6 CPU.
			// n1 has 2 CPU idle so ValidateVictims passes (2 idle + 1 victim = 3 ≥ 3).
			// n2 has 0 CPU idle; ValidateVictims passes via victim alone (4 ≥ 3).
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("3", "3G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
				util.BuildNode("n2", api.BuildResourceList("4", "4G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvictNum: 1,
			ExpectEvicted:  []string{"c1/preemptee2"},
		},
		{
			// Regression test for the preemptorTasks overwrite issue in multi-queue preemption.
			//
			// Instead of:
			//    intraJobPreemptors := util.NewPriorityQueue(ssn.TaskOrderFn)
			// We have used:
			//    preemptorTasks[job.UID] = util.NewPriorityQueue(ssn.TaskOrderFn)
			// in the "Preemption between Task within Job" loop, which caused preemptorTasks to be overwritten/drained across queues.
			// This test verifies that the preemptorTasks for pg3 (high-priority preemptor in q2) is not overwritten/drained when processing q1, so that pg3 can successfully preempt pg2.
			//
			// Scenario:
			// - q1 has a running non-starving job (pg1) and no preemptor.
			// - q2 has a low-priority running victim (pg2) and a high-priority starving
			//   preemptor job (pg3).
			// - underRequest is shared across queues.
			//
			// Buggy behavior:
			// - While processing q1, the intra-job pass overwrites/drains
			//   preemptorTasks[pg3], so q2 later sees no preemptor and skips eviction.
			//
			// Why this was flaky:
			// - Queue iteration order came from a Go map, so the run usually passed when
			//   q2 was visited first, but failed when q1 was visited first.
			Name: "multi-queue: preemptorTasks must not be overwritten by intra-job preemption of another queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue),
				util.BuildPodGroupWithPrio("pg2", "c1", "q2", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg3", "c1", "q2", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "q1-runner1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "q2-preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg2", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "q2-preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg3", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "2G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
				util.BuildQueue("q2", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectEvicted:  []string{"c1/q2-preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			Name: "PVC-only preemptor can evict an ordinary-request pod in another job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("victims", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, "low-priority"),
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "victims", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, nil, ptr.To(lowPrio.Value)),
				pvcOnlyPod.DeepCopy(),
			},
			Nodes:                []*v1.Node{draNode.DeepCopy()},
			Queues:               []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			SCs:                  []*storagev1.StorageClass{util.BuildStorageClass("sc", "csi.example.com", storagev1.VolumeBindingWaitForFirstConsumer)},
			PVs:                  []*v1.PersistentVolume{util.BuildPV("pv1", "sc", v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")})},
			PVCs:                 []*v1.PersistentVolumeClaim{util.BuildPVC("c1", "data", v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")}, "sc")},
			ExpectEvictNum:       1,
			ExpectEvicted:        []string{"c1/victim"},
			ExpectPipeLined:      map[string][]string{"c1/pg1": {"n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg1": {api.Pipelined: 1}},
		},
		{
			Name: "DRA-only preemptor can evict an ordinary-request pod in another job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("victims", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, "low-priority"),
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "victims", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, nil, ptr.To(lowPrio.Value)),
				draOnlyPod.DeepCopy(),
			},
			Nodes:                []*v1.Node{draNode.DeepCopy()},
			Queues:               []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			DeviceClasses:        []*resourcev1.DeviceClass{draClass.DeepCopy()},
			ResourceSlices:       []*resourcev1.ResourceSlice{draSlice.DeepCopy()},
			ResourceClaims:       []*resourcev1.ResourceClaim{allocatedClaim.DeepCopy()},
			ExpectEvictNum:       1,
			ExpectEvicted:        []string{"c1/victim"},
			ExpectPipeLined:      map[string][]string{"c1/pg1": {"n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg1": {api.Pipelined: 1}},
		},
		{
			Name: "DRA-only preemptor can evict an ordinary-request pod in the same job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 2, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, nil, ptr.To(lowPrio.Value)),
				draOnlyPod.DeepCopy(),
			},
			Nodes:                []*v1.Node{draNode.DeepCopy()},
			Queues:               []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			DeviceClasses:        []*resourcev1.DeviceClass{draClass.DeepCopy()},
			ResourceSlices:       []*resourcev1.ResourceSlice{draSlice.DeepCopy()},
			ResourceClaims:       []*resourcev1.ResourceClaim{allocatedClaim.DeepCopy()},
			ExpectEvictNum:       1,
			ExpectEvicted:        []string{"c1/victim"},
			ExpectPipeLined:      map[string][]string{"c1/pg1": {"n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg1": {api.Pipelined: 1}},
		},
		{
			Name: "preemptor with CPU and DRA can evict an ordinary-request pod in another job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("victims", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, "low-priority"),
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "victims", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, nil, ptr.To(lowPrio.Value)),
				cpuAndDRAPod.DeepCopy(),
			},
			Nodes:                []*v1.Node{draNode.DeepCopy()},
			Queues:               []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			DeviceClasses:        []*resourcev1.DeviceClass{draClass.DeepCopy()},
			ResourceSlices:       []*resourcev1.ResourceSlice{draSlice.DeepCopy()},
			ResourceClaims:       []*resourcev1.ResourceClaim{allocatedClaim.DeepCopy()},
			ExpectEvictNum:       1,
			ExpectEvicted:        []string{"c1/victim"},
			ExpectPipeLined:      map[string][]string{"c1/pg1": {"n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg1": {api.Pipelined: 1}},
		},
		{
			Name: "preemptor with CPU and DRA can evict an ordinary-request pod in the same job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 2, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPodWithPriority("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, nil, ptr.To(lowPrio.Value)),
				cpuAndDRAPod.DeepCopy(),
			},
			Nodes:                []*v1.Node{draNode.DeepCopy()},
			Queues:               []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			DeviceClasses:        []*resourcev1.DeviceClass{draClass.DeepCopy()},
			ResourceSlices:       []*resourcev1.ResourceSlice{draSlice.DeepCopy()},
			ResourceClaims:       []*resourcev1.ResourceClaim{allocatedClaim.DeepCopy()},
			ExpectEvictNum:       1,
			ExpectEvicted:        []string{"c1/victim"},
			ExpectPipeLined:      map[string][]string{"c1/pg1": {"n1"}},
			ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg1": {api.Pipelined: 1}},
		},
	}

	trueValue := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:               conformance.PluginName,
					EnabledPreemptable: &trueValue,
				},
				{
					Name:                gang.PluginName,
					EnabledPreemptable:  &trueValue,
					EnabledJobPipelined: &trueValue,
					EnabledJobStarving:  &trueValue,
				},
				{
					Name:                priority.PluginName,
					EnabledTaskOrder:    &trueValue,
					EnabledJobOrder:     &trueValue,
					EnabledPreemptable:  &trueValue,
					EnabledJobPipelined: &trueValue,
					EnabledJobStarving:  &trueValue,
				},
				{
					Name:               proportion.PluginName,
					EnabledOverused:    &trueValue,
					EnabledAllocatable: &trueValue,
					EnabledQueueOrder:  &trueValue,
				},
			},
		}}

	// Enable predicates for the DRA and PVC cases; other cases keep their existing plugin setup.
	draTiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{
			Name:                gang.PluginName,
			EnabledJobReady:     &trueValue,
			EnabledJobPipelined: &trueValue,
			EnabledJobStarving:  &trueValue,
		},
		{
			Name:               priority.PluginName,
			EnabledPreemptable: &trueValue,
			EnabledTaskOrder:   &trueValue,
		},
		{
			Name:             predicates.PluginName,
			EnabledPredicate: &trueValue,
			Arguments:        framework.Arguments{predicates.DynamicResourceAllocationEnable: true},
		},
	}}}

	actions := []framework.Action{New()}
	for i, test := range tests {
		test.Plugins = plugins
		test.PriClass = []*schedulingv1.PriorityClass{highPrio, lowPrio}
		t.Run(test.Name, func(t *testing.T) {
			caseTiers := tiers
			if len(test.ResourceClaims) > 0 || len(test.PVCs) > 0 {
				caseTiers = draTiers
			}
			if len(test.PVCs) > 0 {
				// VolumeBinding is a process-wide singleton; rebuild it on this case's PVC informers.
				predicates.ResetVolumeBindingPluginForTest()
			}
			test.RegisterSession(caseTiers, []conf.Configuration{{Name: actions[0].Name(),
				Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: false}}})
			defer test.Close()
			test.Run(actions)
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNormalPreemptRechecksPredicateAfterEviction(t *testing.T) {
	test, tiers := newNormalPreemptDeviceFitFixture()
	test.RegisterSession(tiers, []conf.Configuration{{
		Name:      New().Name(),
		Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: false},
	}})
	defer test.Close()
	test.Run([]framework.Action{New()})
	if err := test.CheckAll(0); err != nil {
		t.Fatal(err)
	}
}

func newNormalPreemptDeviceFitFixture() (uthelper.TestCommonStruct, []conf.Tier) {
	plugins := map[string]framework.PluginBuilder{
		conformance.PluginName: conformance.New,
		gang.PluginName:        gang.New,
		priority.PluginName:    priority.New,
		proportion.PluginName:  proportion.New,
		deviceFitAfterEvictionPluginName: func(framework.Arguments) framework.Plugin {
			return &deviceFitAfterEvictionPlugin{}
		},
	}
	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)
	trueValue := true
	falseValue := false
	test := uthelper.TestCommonStruct{
		Name:    "normal preemption evicts a victim when hidden device capacity remains unavailable",
		Plugins: plugins,
		PodGroups: []*schedulingv1beta1.PodGroup{
			util.BuildPodGroupWithPrio("pg-low", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
			util.BuildPodGroupWithPrio("pg-high", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
		},
		Pods: []*v1.Pod{
			util.BuildPod("c1", "preemptee", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg-low", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
			util.BuildPod("c1", "preemptor", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg-high", make(map[string]string), make(map[string]string)),
		},
		Nodes: []*v1.Node{
			util.BuildNode("n1", api.BuildResourceList("2", "2G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
		},
		Queues: []*schedulingv1beta1.Queue{
			util.BuildQueue("q1", 1, nil),
		},
		PriClass:       []*schedulingv1.PriorityClass{highPrio, lowPrio},
		ExpectEvicted:  []string{"c1/preemptee"},
		ExpectEvictNum: 1,
	}
	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{
			{Name: conformance.PluginName, EnabledPreemptable: &trueValue},
			{Name: gang.PluginName, EnabledPreemptable: &falseValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
			{Name: priority.PluginName, EnabledTaskOrder: &trueValue, EnabledJobOrder: &trueValue, EnabledPreemptable: &trueValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
			{Name: proportion.PluginName, EnabledOverused: &trueValue, EnabledAllocatable: &trueValue, EnabledQueueOrder: &trueValue},
			{Name: deviceFitAfterEvictionPluginName, EnabledPredicate: &trueValue},
		},
	}}

	return test, tiers
}

func newNormalPreemptBenchmarkFixture() (uthelper.TestCommonStruct, []conf.Tier) {
	test, tiers := newNormalPreemptDeviceFitFixture()
	test.Name = "normal preemption benchmark with one required victim"
	test.Nodes = []*v1.Node{
		util.BuildNode("n1", api.BuildResourceList("1", "1G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
	}
	test.Plugins[normalPreemptBenchmarkPredicatePluginName] = func(framework.Arguments) framework.Plugin {
		return &normalPreemptBenchmarkPredicatePlugin{}
	}

	benchmarkPlugins := make([]conf.PluginOption, 0, len(tiers[0].Plugins))
	for _, plugin := range tiers[0].Plugins {
		if plugin.Name != deviceFitAfterEvictionPluginName {
			benchmarkPlugins = append(benchmarkPlugins, plugin)
		}
	}
	trueValue := true
	benchmarkPlugins = append(benchmarkPlugins, conf.PluginOption{
		Name:             normalPreemptBenchmarkPredicatePluginName,
		EnabledPredicate: &trueValue,
	})
	tiers[0].Plugins = benchmarkPlugins

	return test, tiers
}

// BenchmarkNormalPreemptPredicateRecheck measures the direct normalPreempt
// call when both revisions must evict one victim.
func BenchmarkNormalPreemptPredicateRecheck(b *testing.B) {
	previousVerbosity := flag.Lookup("v").Value.String()
	if err := flag.Set("v", "0"); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		_ = flag.Set("v", previousVerbosity)
	})

	test, tiers := newNormalPreemptBenchmarkFixture()
	ssn := test.RegisterSession(tiers, []conf.Configuration{{
		Name:      New().Name(),
		Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: false},
	}})
	defer test.Close()

	preemptor := benchmarkPreemptor(ssn)
	if preemptor == nil {
		b.Fatal("benchmark preemptor was not found")
	}
	node := ssn.Nodes["n1"]

	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		stmt := framework.NewStatement(ssn)

		assigned, err := New().normalPreempt(ssn, stmt, preemptor, func(task *api.TaskInfo) bool {
			return api.PreemptableStatus(task.Status) && task.Preemptable && task.Job != preemptor.Job
		}, []*api.NodeInfo{node})

		if err != nil {
			b.Fatal(err)
		}
		if !assigned {
			b.Fatal("normal preemption did not assign the preemptor")
		}
		stmt.Discard()
	}
}

func benchmarkPreemptor(ssn *framework.Session) *api.TaskInfo {
	for _, jobInfo := range ssn.Jobs {
		for _, task := range jobInfo.TaskStatusIndex[api.Pending] {
			if task.Name == "preemptor" {
				return task
			}
		}
	}

	return nil
}

// TestNominatedNodeEligibleToPreempt verifies that a schedulable nominated node
// no longer short-circuits eligibility: the task proceeds when no victim is
// terminating, but predicate success still does not bypass the terminating-victim
// guard. The guard is evaluated after PrePredicateFn, mirroring the action.
func TestNominatedNodeEligibleToPreempt(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		conformance.PluginName: conformance.New,
		gang.PluginName:        gang.New,
		priority.PluginName:    priority.New,
		proportion.PluginName:  proportion.New,
		predicates.PluginName:  predicates.New,
	}
	trueValue := true
	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{
			{Name: conformance.PluginName, EnabledPreemptable: &trueValue},
			{Name: gang.PluginName, EnabledPreemptable: &trueValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
			{Name: priority.PluginName, EnabledTaskOrder: &trueValue, EnabledJobOrder: &trueValue, EnabledPreemptable: &trueValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
			{Name: proportion.PluginName, EnabledOverused: &trueValue, EnabledAllocatable: &trueValue, EnabledQueueOrder: &trueValue, EnabledPredicate: &trueValue},
			{Name: predicates.PluginName, EnabledPreemptable: &trueValue, EnabledPredicate: &trueValue},
		},
	}}

	lowPrio, highPrio := int32(10), int32(100000)
	newVictim := func(terminating bool) *v1.Pod {
		victim := util.BuildPod("c1", "victim", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string))
		victim.Spec.Priority = &lowPrio
		if terminating {
			now := metav1.Now()
			victim.DeletionTimestamp = &now
			victim.Status.Conditions = append(victim.Status.Conditions, v1.PodCondition{
				Type:   v1.DisruptionTarget,
				Status: v1.ConditionTrue,
				Reason: v1.PodReasonPreemptionByScheduler,
			})
		}
		return victim
	}
	newPreemptor := func() *v1.Pod {
		preemptor := util.BuildPodWithNominatedNodeName("c1", "preemptor", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", "n1", make(map[string]string), make(map[string]string))
		preemptor.Spec.Priority = &highPrio
		return preemptor
	}

	cases := []struct {
		name        string
		terminating bool
		wantErr     bool
	}{
		{name: "schedulable nominated node without terminating victim is eligible", terminating: false, wantErr: false},
		{name: "schedulable nominated node with terminating victim is ineligible", terminating: true, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			test := uthelper.TestCommonStruct{
				Name:    tc.name,
				Plugins: plugins,
				PodGroups: []*schedulingv1beta1.PodGroup{
					util.BuildPodGroup("pg1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning),
					util.BuildPodGroup("pg2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue),
				},
				Pods: []*v1.Pod{
					newVictim(tc.terminating),
					newPreemptor(),
				},
				Nodes: []*v1.Node{
					util.BuildNode("n1", api.BuildResourceList("4", "4G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
				},
				Queues: []*schedulingv1beta1.Queue{
					util.BuildQueue("q1", 1, nil),
				},
			}

			ssn := test.RegisterSession(tiers, []conf.Configuration{{Name: New().Name(),
				Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: false}}})
			defer test.Close()

			preemptor := benchmarkPreemptor(ssn)
			if preemptor == nil {
				t.Fatal("preemptor task not found in session")
			}

			pmpt := New()
			pmpt.ssn = ssn

			// Mirror the action: PrePredicateFn initializes pre-predicate state before
			// the nominated-node eligibility check runs.
			if err := ssn.PrePredicateFn(preemptor); err != nil {
				t.Fatalf("PrePredicateFn failed: %v", err)
			}

			err := pmpt.nominatedNodeEligibleToPreempt(preemptor)
			if tc.wantErr && err == nil {
				t.Errorf("expected ineligible (error), got nil")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("expected eligible (nil), got error: %v", err)
			}
		})
	}
}

func TestTopologyAwarePreempt(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		capacity.PluginName:    capacity.New,
		conformance.PluginName: conformance.New,
		gang.PluginName:        gang.New,
		priority.PluginName:    priority.New,
		proportion.PluginName:  proportion.New,
		predicates.PluginName:  predicates.New,
	}
	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)

	gpus := func(n string, others ...api.ScalarResource) v1.ResourceList {
		return api.BuildResourceList("1", "1G", append(others, api.ScalarResource{Name: "nvidia.com/gpu", Value: n})...)
	}
	failedGPUNode := util.BuildNode("n1", gpus("8", api.ScalarResource{Name: "pods", Value: "10"}), nil)
	failedGPUNode.Status.Allocatable = gpus("7", api.ScalarResource{Name: "pods", Value: "10"})
	failedGPUPod := util.BuildPod("c1", "preemptee", "n1", v1.PodRunning, gpus("4"), "pg1", nil, nil)
	failedGPUPod.Status.ContainerStatuses = []v1.ContainerStatus{{AllocatedResourcesStatus: []v1.ResourceStatus{
		{Name: "nvidia.com/gpu", Resources: []v1.ResourceHealth{{Health: v1.ResourceHealthStatusUnhealthy}}},
	}}}

	tests := []uthelper.TestCommonStruct{
		{
			Name: "do not preempt if a failed device keeps the node too small",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, nil, schedulingv1beta1.PodGroupRunning, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				failedGPUPod,
				util.BuildPod("c1", "preemptor", "", v1.PodPending, gpus("8"), "pg2", nil, nil),
			},
			Nodes: []*v1.Node{failedGPUNode},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
		},
		{
			Name: "do not preempt if there are enough idle resources",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "q1", 3, map[string]int32{"": 3}, schedulingv1beta1.PodGroupInqueue),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
			},
			// If there are enough idle resources on the node, then there is no need to preempt anything.
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("10", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
		},
		{
			Name: "do not preempt if job is pipelined",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue),
				util.BuildPodGroup("pg2", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue),
			},
			// Both pg1 and pg2 jobs are pipelined, because enough pods are already running.
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptee3", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptor2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			// All resources on the node will be in use.
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("3", "3G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
		},
		{
			Name: "preempt one task of different job to fit both jobs on one node",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 2}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "preemptor2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "2G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			Name: "preempt enough tasks to fit large task of different job",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{"": 3}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			// There are 3 cpus and 3G of memory idle and 3 tasks running each consuming 1 cpu and 1G of memory.
			// Big task requiring 5 cpus and 5G of memory should preempt 2 of 3 running tasks to fit into the node.
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee3", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("5", "5G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("6", "6G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvicted:  []string{"c1/preemptee2", "c1/preemptee1"},
			ExpectEvictNum: 2,
		},
		{
			// case about #3161
			Name: "preempt low priority job in same queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("3", "3G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3161
			Name: "preempt low priority job in same queue: allocatable and has enough resource, don't preempt",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("3", "3G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvictNum: 0,
		},
		{
			// case about issue #2232
			Name: "preempt low priority job in same queue but not pod with preemptable=false or higher priority",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 1, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithPriority("c1", "preemptee3", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string), &highPrio.Value),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("3", "3G")),
			},
			ExpectEvicted:  []string{"c1/preemptee2"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3335
			Name: "unBestEffort high-priority pod preempt BestEffort low-priority pod in same queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, v1.ResourceList{}, "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("3", "3G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "1"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3335
			Name: "BestEffort high-priority pod preempt BestEffort low-priority pod in same queue",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, v1.ResourceList{}, "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptor1", "", v1.PodPending, v1.ResourceList{}, "pg2", make(map[string]string), make(map[string]string)),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "1"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("6", "6G")),
			},
			ExpectEvicted:  []string{"c1/preemptee1"},
			ExpectEvictNum: 1,
		},
		{
			// case about #3642
			Name: "can not preempt resources when task preemption policy is never",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, nil, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithPreemptionPolicy("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string), v1.PreemptNever),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("1", "1Gi", []api.ScalarResource{{Name: "pods", Value: "1"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, nil),
			},
			ExpectEvictNum: 0,
			ExpectEvicted:  []string{}, // no victims should be reclaimed
		},
		{
			Name: "preempt low-priority pod when high-priority pod has PodAntiAffinity conflict",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 0, map[string]int32{}, schedulingv1beta1.PodGroupInqueue, "low-priority"),
				util.BuildPodGroupWithPrio("pg3", "c1", "q1", 1, map[string]int32{"": 1}, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg2", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				buildPodWithPodAntiAffinity("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true", "test": "test"}, make(map[string]string), "kubernetes.io/hostname"),

				buildPodWithPodAntiAffinity("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg3", map[string]string{"test": "test"}, make(map[string]string), "kubernetes.io/hostname"),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "2Gi", []api.ScalarResource{{Name: "pods", Value: "2"}}...), map[string]string{"kubernetes.io/hostname": "n1"}),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueue("q1", 1, api.BuildResourceList("2", "2G")),
			},
			ExpectEvictNum: 1,
			ExpectEvicted:  []string{"c1/preemptee2"},
		},
		{
			Name: "preemption with priority queues",
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroupWithPrio("pg3", "c1", "q2", 1, nil, schedulingv1beta1.PodGroupRunning, "high-priority"),
				util.BuildPodGroupWithPrio("pg1", "c1", "q1", 0, nil, schedulingv1beta1.PodGroupRunning, "low-priority"),
				util.BuildPodGroupWithPrio("pg2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority"),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "preemptee2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg3", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPod("c1", "preemptee1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string)),
				util.BuildPodWithPreemptionPolicy("c1", "preemptor1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string), v1.PreemptLowerPriority),
			},
			Nodes: []*v1.Node{
				util.BuildNode("n1", api.BuildResourceList("2", "2Gi", []api.ScalarResource{{Name: "pods", Value: "2"}}...), make(map[string]string)),
			},
			Queues: []*schedulingv1beta1.Queue{
				util.BuildQueueWithPriorityAndResourcesQuantity("q1", 1, api.BuildResourceList("1", "1G"), api.BuildResourceList("1", "1G")),
				util.BuildQueueWithPriorityAndResourcesQuantity("q2", 10, api.BuildResourceList("1", "1G"), api.BuildResourceList("1", "1G")),
			},
			ExpectEvictNum: 1,
			ExpectEvicted:  []string{"c1/preemptee1"},
		},
	}

	trueValue := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:               conformance.PluginName,
					EnabledPreemptable: &trueValue,
				},
				{
					Name:                gang.PluginName,
					EnabledPreemptable:  &trueValue,
					EnabledJobPipelined: &trueValue,
					EnabledJobStarving:  &trueValue,
				},
				{
					Name:                priority.PluginName,
					EnabledTaskOrder:    &trueValue,
					EnabledJobOrder:     &trueValue,
					EnabledPreemptable:  &trueValue,
					EnabledJobPipelined: &trueValue,
					EnabledJobStarving:  &trueValue,
				},
				{
					Name:               proportion.PluginName,
					EnabledOverused:    &trueValue,
					EnabledAllocatable: &trueValue,
					EnabledQueueOrder:  &trueValue,
					EnabledPredicate:   &trueValue,
				},
				{
					Name:               predicates.PluginName,
					EnabledPreemptable: &trueValue,
					EnabledPredicate:   &trueValue,
				},
				{
					Name:              capacity.PluginName,
					EnabledQueueOrder: &trueValue,
				},
			},
		}}

	actions := []framework.Action{New()}
	for i, test := range tests {
		test.Plugins = plugins
		test.PriClass = []*schedulingv1.PriorityClass{highPrio, lowPrio}
		t.Run(test.Name, func(t *testing.T) {
			test.RegisterSession(tiers, []conf.Configuration{{Name: actions[0].Name(),
				Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: true}}})
			defer test.Close()
			test.Run(actions)
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func buildPodWithPodAntiAffinity(name, namespace, node string, phase v1.PodPhase, req v1.ResourceList, groupName string, labels map[string]string, selector map[string]string, topologyKey string) *v1.Pod {
	pod := util.BuildPod(name, namespace, node, phase, req, groupName, labels, selector)

	pod.Spec.Affinity = &v1.Affinity{
		PodAntiAffinity: &v1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []v1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: labels,
					},
					TopologyKey: topologyKey,
				},
			},
		},
	}

	return pod
}

const claimDriver = "gpu.example.com"

// podWithClaim builds a pod in namespace c1 which uses one ResourceClaim.
// A pod with a node name is running there.
func podWithClaim(name, node, group, claim string, priority int32) *v1.Pod {
	phase := v1.PodPending
	if node != "" {
		phase = v1.PodRunning
	}
	pod := util.BuildPodWithResourceClaim("c1", name, node, phase, api.BuildResourceList("1", "1G"), group, nil, nil,
		[]v1.ResourceClaim{{Name: "gpu", Request: "gpu"}},
		[]v1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}})
	pod.Spec.Priority = ptr.To(priority)
	return pod
}

// unallocatedClaim builds a ResourceClaim which still needs one device.
func unallocatedClaim(name string) *resourcev1.ResourceClaim {
	claim := util.BuildResourceClaim("c1", name,
		[]resourcev1.DeviceRequest{util.BuildDeviceRequest("gpu", claimDriver, nil, nil, nil)}, nil, nil)
	claim.UID = types.UID(name)
	return claim
}

// claimOnDevice builds a ResourceClaim which got device on node and is
// reserved for the named pods of namespace c1.
func claimOnDevice(name, node, device string, pods ...string) *resourcev1.ResourceClaim {
	claim := unallocatedClaim(name)
	claim.Status.Allocation = &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
			{Request: "gpu", Driver: claimDriver, Pool: node, Device: device},
		}},
		NodeSelector: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{MatchFields: []v1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{node}},
		}}}},
	}
	for _, pod := range pods {
		// util.BuildPod derives the pod UID from namespace and name.
		claim.Status.ReservedFor = append(claim.Status.ReservedFor,
			resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: pod, UID: types.UID("c1-" + pod)})
	}
	return claim
}

// nodeDevices publishes the devices of a node in a pool named after the node.
func nodeDevices(node string, names ...string) *resourcev1.ResourceSlice {
	devices := make([]resourcev1.Device, 0, len(names))
	for _, name := range names {
		devices = append(devices, util.BuildDevice(name, nil, nil))
	}
	return util.BuildResourceSlice("slice-"+node, claimDriver, node,
		resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}, devices)
}

// sharedDeviceCapacityName is the capacity which claims consume on a shared
// device.
const sharedDeviceCapacityName resourcev1.QualifiedName = "memory"

// sharedNodeDevices publishes a device of a node which several claims can
// share by consuming its capacity.
func sharedNodeDevices(node, name, capacity string) *resourcev1.ResourceSlice {
	device := util.BuildDevice(name, nil, map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
		sharedDeviceCapacityName: {Value: resource.MustParse(capacity)},
	})
	device.AllowMultipleAllocations = ptr.To(true)
	return util.BuildResourceSlice("slice-"+node, claimDriver, node,
		resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}, []resourcev1.Device{device})
}

// unallocatedClaimWithCapacity builds a ResourceClaim which still needs a
// device with the given amount of the shared capacity.
func unallocatedClaimWithCapacity(name, capacity string) *resourcev1.ResourceClaim {
	request := util.BuildDeviceRequest("gpu", claimDriver, nil, nil, nil)
	request.Exactly.Capacity = &resourcev1.CapacityRequirements{
		Requests: map[resourcev1.QualifiedName]resource.Quantity{sharedDeviceCapacityName: resource.MustParse(capacity)},
	}
	claim := util.BuildResourceClaim("c1", name, []resourcev1.DeviceRequest{request}, nil, nil)
	claim.UID = types.UID(name)
	return claim
}

// claimOnSharedDevice builds a ResourceClaim which got a share of device on
// node and is reserved for the named pods of namespace c1.
func claimOnSharedDevice(name, node, device, capacity, share string, pods ...string) *resourcev1.ResourceClaim {
	claim := unallocatedClaimWithCapacity(name, capacity)
	claim.Status.Allocation = &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
			{
				Request: "gpu",
				Driver:  claimDriver,
				Pool:    node,
				Device:  device,
				ShareID: ptr.To(types.UID(share)),
				ConsumedCapacity: map[resourcev1.QualifiedName]resource.Quantity{
					sharedDeviceCapacityName: resource.MustParse(capacity),
				},
			},
		}},
		NodeSelector: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{MatchFields: []v1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{node}},
		}}}},
	}
	for _, pod := range pods {
		// util.BuildPod derives the pod UID from namespace and name.
		claim.Status.ReservedFor = append(claim.Status.ReservedFor,
			resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: pod, UID: types.UID("c1-" + pod)})
	}
	return claim
}

// TestPreemptDRADevices runs allocate and preempt in one session, the way a
// scheduling cycle does, for pods which need a DRA device.
func TestPreemptDRADevices(t *testing.T) {
	// Shared devices with consumable capacity need both the DRA plugin and
	// the claim tracker to see the feature.
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DRAConsumableCapacity, true)

	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)
	lowestPrio := util.BuildPriorityClass("lowest-priority", 1)
	node := func() []*v1.Node {
		return []*v1.Node{util.BuildNode("n1", api.BuildResourceList("8", "8G", api.ScalarResource{Name: "pods", Value: "10"}), nil)}
	}

	type testCase struct {
		uthelper.TestCommonStruct
		// topologyAwareOnly marks a case which only holds with the preemption
		// dry run. Without it preempt evicts victims in priority order until
		// the preemptor fits and cannot spare a victim it did not need.
		topologyAwareOnly bool
	}
	// Every run needs its own objects, the scheduler cache keeps them.
	buildCases := func() []testCase {
		return []testCase{
			{
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "evict the pod which holds the only device",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("victim", "n1", "pg-victim", "claim-victim", lowPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-victim", "n1", "gpu-1", "victim"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:  1,
					ExpectEvicted:   []string{"c1/victim"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor": {"n1"}},
				},
			},
			{
				// The first preemptor is promised the device of its victim, so
				// the second one has to evict the other device holder.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "two preemptors evict one device holder each",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1", "gpu-2")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("victim1", "n1", "pg-victim", "claim-victim1", lowPrio.Value),
						podWithClaim("victim2", "n1", "pg-victim", "claim-victim2", lowPrio.Value),
						podWithClaim("preemptor1", "", "pg-preemptor1", "claim-preemptor1", highPrio.Value),
						podWithClaim("preemptor2", "", "pg-preemptor2", "claim-preemptor2", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-victim1", "n1", "gpu-1", "victim1"),
						claimOnDevice("claim-victim2", "n1", "gpu-2", "victim2"),
						unallocatedClaim("claim-preemptor1"),
						unallocatedClaim("claim-preemptor2"),
					},
					ExpectEvictNum:  2,
					ExpectEvicted:   []string{"c1/victim1", "c1/victim2"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor1": {"n1"}, "c1/pg-preemptor2": {"n1"}},
				},
			},
			{
				// Evicting one user of a shared claim frees nothing while the
				// other user, which cannot be preempted, stays.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "do not evict a pod whose claim is shared with a pod that stays",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-low", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-high", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("low-user", "n1", "pg-low", "claim-shared", lowPrio.Value),
						podWithClaim("high-user", "n1", "pg-high", "claim-shared", highPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-shared", "n1", "gpu-1", "low-user", "high-user"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:       0,
					ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg-preemptor": {api.Pending: 1}},
				},
			},
			{
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "do not evict a device holder of the same priority",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-holder", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("holder", "n1", "pg-holder", "claim-holder", highPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-holder", "n1", "gpu-1", "holder"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:       0,
					ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg-preemptor": {api.Pending: 1}},
				},
			},
			{
				// The gang job is tried first, takes the free device for its
				// first pod and is rolled back because it needs two. The free
				// device must then go to the next job without any eviction.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "bind to the free device after another job was rolled back",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1", "gpu-2")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-a-gang", "c1", "q1", 2, nil, schedulingv1beta1.PodGroupInqueue, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-b-single", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-running", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("running", "n1", "pg-running", "claim-running", lowPrio.Value),
						podWithClaim("gang1", "", "pg-a-gang", "claim-gang1", lowPrio.Value),
						podWithClaim("gang2", "", "pg-a-gang", "claim-gang2", lowPrio.Value),
						podWithClaim("single", "", "pg-b-single", "claim-single", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-running", "n1", "gpu-2", "running"),
						unallocatedClaim("claim-gang1"),
						unallocatedClaim("claim-gang2"),
						unallocatedClaim("claim-single"),
					},
					ExpectBindsNum:       1,
					ExpectBindMap:        map[string]string{"c1/single": "n1"},
					ExpectEvictNum:       0,
					ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg-a-gang": {api.Pending: 2}},
				},
			},
			{
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "spare a lower-priority pod which holds no device",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-bystander", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowestPrio.Name),
						util.BuildPodGroupWithPrio("pg-holder", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						util.BuildPodWithPriority("c1", "bystander", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg-bystander", nil, nil, ptr.To(lowestPrio.Value)),
						podWithClaim("holder", "n1", "pg-holder", "claim-holder", lowPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-holder", "n1", "gpu-1", "holder"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:  1,
					ExpectEvicted:   []string{"c1/holder"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor": {"n1"}},
				},
				topologyAwareOnly: true,
			},
			{
				// The preemptor needs the whole capacity of the shared device.
				// Its claim fits only once the share of the victim is released,
				// then the preemptor gets a share of its own.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "preempt a share of a shared device",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{sharedNodeDevices("n1", "gpu-1", "8Gi")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("victim", "n1", "pg-victim", "claim-victim", lowPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnSharedDevice("claim-victim", "n1", "gpu-1", "4Gi", "share-victim", "victim"),
						unallocatedClaimWithCapacity("claim-preemptor", "8Gi"),
					},
					ExpectEvictNum:  1,
					ExpectEvicted:   []string{"c1/victim"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor": {"n1"}},
				},
			},
		}
	}

	trueValue := true
	// Without a job order plugin jobs are tried by name, which the rolled-back
	// gang case relies on.
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: gang.PluginName, EnabledJobReady: &trueValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
		{Name: priority.PluginName, EnabledPreemptable: &trueValue, EnabledTaskOrder: &trueValue},
		{Name: predicates.PluginName, EnabledPredicate: &trueValue, EnabledPreemptable: &trueValue,
			Arguments: framework.Arguments{predicates.DynamicResourceAllocationEnable: true}},
	}}}

	for _, topologyAware := range []bool{false, true} {
		mode := "normal preemption"
		if topologyAware {
			mode = "topology-aware preemption"
		}
		for i, test := range buildCases() {
			if test.topologyAwareOnly && !topologyAware {
				continue
			}
			t.Run(mode+"/"+test.Name, func(t *testing.T) {
				test.Plugins = map[string]framework.PluginBuilder{
					gang.PluginName: gang.New, priority.PluginName: priority.New, predicates.PluginName: predicates.New,
				}
				test.PriClass = []*schedulingv1.PriorityClass{highPrio, lowPrio, lowestPrio}
				test.Queues = []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)}
				test.DeviceClasses = []*resourcev1.DeviceClass{util.BuildDeviceClass(claimDriver,
					[]resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == 'gpu.example.com'`}}}, nil)}

				test.RegisterSession(tiers, []conf.Configuration{{Name: New().Name(),
					Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: topologyAware}}})
				defer test.Close()
				test.Run([]framework.Action{allocate.New(), New()})
				if err := test.CheckAll(i); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
