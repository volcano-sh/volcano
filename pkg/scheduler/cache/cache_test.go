/*
Copyright 2017 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Enhanced test coverage for cache functionality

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

package cache

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	kcache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/utils/ptr"
	vcv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	vcclient "volcano.sh/apis/pkg/client/clientset/versioned"
	vcclientfake "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	"volcano.sh/volcano/pkg/features"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/util"
	schedulercache "volcano.sh/volcano/pkg/schedulercommon/cache"
)

// addDRAResource returns at once even at the maximum count and scales the capacity
// exactly, without relying on the caller to bound count.
func TestAddDRAResource_constantTimeForHugeCount(t *testing.T) {
	const dc = "gpu.example.com"
	m := make(map[string]*api.DRAResource)
	capacity := map[string]resource.Quantity{"memory": resource.MustParse("2Gi")}

	done := make(chan struct{})
	go func() {
		addDRAResource(m, dc, math.MaxInt64, capacity)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("addDRAResource did not return within 5s for count=MaxInt64")
	}

	// 2Gi * MaxInt64 = 19807040628566084396238503936, the exact scaled total.
	got := m[dc].Capacity["memory"]
	if want := resource.MustParse("19807040628566084396238503936"); got.Cmp(want) != 0 {
		t.Fatalf("capacity = %s for count=MaxInt64; want exact %s", got.AsDec().String(), want.AsDec().String())
	}
}

func buildNode(name string, alloc v1.ResourceList) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			UID:  types.UID(name),
			Name: name,
		},
		Status: v1.NodeStatus{
			Capacity:    alloc,
			Allocatable: alloc,
		},
	}
}

func buildPod(ns, n, nn string,
	p v1.PodPhase, req v1.ResourceList,
	owner []metav1.OwnerReference, labels map[string]string) *v1.Pod {

	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:             types.UID(fmt.Sprintf("%v-%v", ns, n)),
			Name:            n,
			Namespace:       ns,
			OwnerReferences: owner,
			Labels:          labels,
		},
		Status: v1.PodStatus{
			Phase: p,
		},
		Spec: v1.PodSpec{
			NodeName: nn,
			Containers: []v1.Container{
				{
					Resources: v1.ResourceRequirements{
						Requests: req,
					},
				},
			},
		},
	}
}

func buildOwnerReference(owner string) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		Controller: &controller,
		UID:        types.UID(owner),
	}
}

func TestGetOrCreateJob(t *testing.T) {
	owner1 := buildOwnerReference("j1")
	owner2 := buildOwnerReference("j2")

	pod1 := buildPod("c1", "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"),
		[]metav1.OwnerReference{owner1}, make(map[string]string))
	pi1 := api.NewTaskInfo(pod1)
	pi1.Job = "j1" // The job name is set by cache.

	pod2 := buildPod("c1", "p2", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"),
		[]metav1.OwnerReference{owner2}, make(map[string]string))
	pod2.Spec.SchedulerName = "volcano"
	pi2 := api.NewTaskInfo(pod2)

	pod3 := buildPod("c3", "p3", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"),
		[]metav1.OwnerReference{owner2}, make(map[string]string))
	pi3 := api.NewTaskInfo(pod3)

	cache := &SchedulerCache{
		Nodes:          make(map[string]*api.NodeInfo),
		Jobs:           make(map[api.JobID]*api.JobInfo),
		schedulerNames: []string{"volcano"},
	}

	tests := []struct {
		task   *api.TaskInfo
		gotJob bool // whether getOrCreateJob will return job for corresponding task
	}{
		{
			task:   pi1,
			gotJob: true,
		},
		{
			task:   pi2,
			gotJob: false,
		},
		{
			task:   pi3,
			gotJob: false,
		},
	}
	for i, test := range tests {
		result := cache.getOrCreateJob(test.task) != nil
		if result != test.gotJob {
			t.Errorf("case %d: \n expected %t, \n got %t \n",
				i, test.gotJob, result)
		}
	}
}

func TestSchedulerCache_Bind_NodeWithSufficientResources(t *testing.T) {
	owner := buildOwnerReference("j1")

	cache := &SchedulerCache{
		Jobs:            make(map[api.JobID]*api.JobInfo),
		Nodes:           make(map[string]*api.NodeInfo),
		Binder:          util.NewFakeBinder(0),
		BindFlowChannel: make(chan *BindContext, 5000),
	}

	pod := buildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1000m", "1G"),
		[]metav1.OwnerReference{owner}, make(map[string]string))
	cache.AddPod(pod)

	node := buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...))
	cache.AddOrUpdateNode(node)

	task := api.NewTaskInfo(pod)
	task.Job = "j1"
	if err := cache.addTask(task); err != nil {
		t.Errorf("failed to add task %v", err)
	}
	task.NodeName = "n1"
	bindContext := &BindContext{TaskInfo: task}
	err := cache.AddBindTask(bindContext)
	if err != nil {
		t.Errorf("failed to bind pod to node: %v", err)
	}
}

// A reservation in the bind context is recorded by AddBindTask before the bind is queued.
func TestAddBindTask_ReservesNumaResources(t *testing.T) {
	owner := buildOwnerReference("j1")

	sc := &SchedulerCache{
		Jobs:            make(map[api.JobID]*api.JobInfo),
		Nodes:           make(map[string]*api.NodeInfo),
		BindFlowChannel: make(chan *BindContext, 5000),
	}

	pod := buildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1000m", "1G"),
		[]metav1.OwnerReference{owner}, make(map[string]string))
	node := buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...))
	sc.AddOrUpdateNode(node)

	task := api.NewTaskInfo(pod)
	task.Job = "j1"
	require.NoError(t, sc.addTask(task))
	task.NodeName = "n1"

	bindContext := &BindContext{
		TaskInfo: task,
		Extensions: map[string]BindContextExtension{
			"numa-aware": fakeNumaReservation{resSets: resSets("0-1")},
		},
	}
	require.NoError(t, sc.AddBindTask(bindContext))

	podMeta := api.PodMeta{UID: pod.UID, Name: pod.Name, Namespace: pod.Namespace}
	resSets, ok := sc.Nodes["n1"].UnassignedNumaPods[podMeta]
	require.True(t, ok, "reservation should be written before the bind is queued")
	assert.True(t, resSets["cpu"].Equals(mustParseCPUSet("0-1")))
	assert.True(t, sc.nodesWithUnassignedNumaPods.Has("n1"), "node must be added to the cleanup index")
}

func TestDefaultBinderBindUsesTaskPodAnnotations(t *testing.T) {
	pod := buildPod("default", "worker-0", "", v1.PodPending, nil, nil, nil)
	pod.Annotations = map[string]string{"keep": "pod"}
	task := api.NewTaskInfo(pod)
	task.NodeName = "node-a"
	task.MergePodAnnotations(map[string]string{
		"keep":                  "task",
		"volcano.sh/vgpu-node":  "node-a",
		"volcano.sh/vgpu-ids":   "GPU-aaaa",
		"volcano.sh/bind-phase": "allocating",
	})

	kubeClient := kubefake.NewSimpleClientset(pod)
	binder := NewDefaultBinder(kubeClient, record.NewFakeRecorder(10))

	errMsg := binder.Bind(kubeClient, []*api.TaskInfo{task})
	if len(errMsg) > 0 {
		t.Fatalf("Bind returned errors: %v", errMsg)
	}

	var binding *v1.Binding
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() != "create" || action.GetSubresource() != "binding" {
			continue
		}
		createAction, ok := action.(kubetesting.CreateAction)
		if !ok {
			t.Fatalf("expected create binding action, got %T", action)
		}
		var okBinding bool
		binding, okBinding = createAction.GetObject().(*v1.Binding)
		if !okBinding {
			t.Fatalf("expected Binding object, got %T", createAction.GetObject())
		}
		break
	}
	if binding == nil {
		t.Fatalf("expected binder to create a Pod binding")
	}
	if binding.Target.Name != "node-a" {
		t.Fatalf("expected binding target node-a, got %q", binding.Target.Name)
	}
	if binding.Annotations["keep"] != "task" {
		t.Fatalf("expected binding annotations to overwrite existing annotations, got %q", binding.Annotations["keep"])
	}
	if binding.Annotations["volcano.sh/vgpu-node"] != "node-a" {
		t.Fatalf("expected vgpu annotation on binding, got %q", binding.Annotations["volcano.sh/vgpu-node"])
	}
	if binding.Annotations["volcano.sh/bind-phase"] != "allocating" {
		t.Fatalf("expected bind phase annotation on binding, got %q", binding.Annotations["volcano.sh/bind-phase"])
	}
}

func TestSchedulerCache_Bind_NodeWithInsufficientResources(t *testing.T) {
	owner := buildOwnerReference("j1")

	cache := &SchedulerCache{
		Jobs:            make(map[api.JobID]*api.JobInfo),
		Nodes:           make(map[string]*api.NodeInfo),
		Binder:          util.NewFakeBinder(0),
		BindFlowChannel: make(chan *BindContext, 5000),
	}

	pod := buildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("5000m", "50G"),
		[]metav1.OwnerReference{owner}, make(map[string]string))
	cache.AddPod(pod)

	node := buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...))
	cache.AddOrUpdateNode(node)

	task := api.NewTaskInfo(pod)
	task.Job = "j1"

	if err := cache.addTask(task); err != nil {
		t.Errorf("failed to add task %v", err)
	}

	task.NodeName = "n1"
	taskBeforeBind := task.Clone()
	nodeBeforeBind := cache.Nodes["n1"].Clone()

	bindContext := &BindContext{TaskInfo: task}
	err := cache.AddBindTask(bindContext)
	if err == nil {
		t.Errorf("expected bind to fail for node with insufficient resources")
	}

	_, taskAfterBind, err := cache.findJobAndTask(task)
	if err != nil {
		t.Errorf("expected to find task after failed bind")
	}
	if !equality.Semantic.DeepEqual(taskBeforeBind, taskAfterBind) {
		t.Errorf("expected task to remain the same after failed bind: \n %#v\n %#v", taskBeforeBind, taskAfterBind)
	}

	nodeAfterBind := cache.Nodes["n1"].Clone()
	if !reflect.DeepEqual(nodeBeforeBind, nodeAfterBind) {
		t.Errorf("expected node to remain the same after failed bind")
	}
}

func TestNodeOperation(t *testing.T) {
	// case 1
	node1 := buildNode("n1", api.BuildResourceList("2000m", "10G"))
	node2 := buildNode("n2", api.BuildResourceList("4000m", "16G"))
	node3 := buildNode("n3", api.BuildResourceList("3000m", "12G"))
	nodeInfo1 := api.NewNodeInfo(node1)
	nodeInfo2 := api.NewNodeInfo(node2)
	nodeInfo3 := api.NewNodeInfo(node3)
	tests := []struct {
		deletedNode *v1.Node
		nodes       []*v1.Node
		expected    *SchedulerCache
		delExpect   *SchedulerCache
	}{
		{
			deletedNode: node2,
			nodes:       []*v1.Node{node1, node2, node3},
			expected: &SchedulerCache{
				Nodes: map[string]*api.NodeInfo{
					"n1": nodeInfo1,
					"n2": nodeInfo2,
					"n3": nodeInfo3,
				},
				NodeList: []string{"n1", "n2", "n3"},
			},
			delExpect: &SchedulerCache{
				Nodes: map[string]*api.NodeInfo{
					"n1": nodeInfo1,
					"n3": nodeInfo3,
				},
				NodeList: []string{"n1", "n3"},
			},
		},
		{
			deletedNode: node1,
			nodes:       []*v1.Node{node1, node2, node3},
			expected: &SchedulerCache{
				Nodes: map[string]*api.NodeInfo{
					"n1": nodeInfo1,
					"n2": nodeInfo2,
					"n3": nodeInfo3,
				},
				NodeList: []string{"n1", "n2", "n3"},
			},
			delExpect: &SchedulerCache{
				Nodes: map[string]*api.NodeInfo{
					"n2": nodeInfo2,
					"n3": nodeInfo3,
				},
				NodeList: []string{"n2", "n3"},
			},
		},
		{
			deletedNode: node3,
			nodes:       []*v1.Node{node1, node2, node3},
			expected: &SchedulerCache{
				Nodes: map[string]*api.NodeInfo{
					"n1": nodeInfo1,
					"n2": nodeInfo2,
					"n3": nodeInfo3,
				},
				NodeList: []string{"n1", "n2", "n3"},
			},
			delExpect: &SchedulerCache{
				Nodes: map[string]*api.NodeInfo{
					"n1": nodeInfo1,
					"n2": nodeInfo2,
				},
				NodeList: []string{"n1", "n2"},
			},
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Nodes:    make(map[string]*api.NodeInfo),
			NodeList: []string{},
		}

		for _, n := range test.nodes {
			cache.AddOrUpdateNode(n)
		}

		if !reflect.DeepEqual(cache, test.expected) {
			t.Errorf("case %d: \n expected %v, \n got %v \n",
				i, test.expected, cache)
		}

		// delete node
		cache.RemoveNode(test.deletedNode.Name)
		if !reflect.DeepEqual(cache, test.delExpect) {
			t.Errorf("case %d: \n expected %v, \n got %v \n",
				i, test.delExpect, cache)
		}
	}
}

func TestBindTasks(t *testing.T) {
	owner := buildOwnerReference("j1")
	scheduler := "fake-scheduler"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sc := NewDefaultMockSchedulerCache(scheduler)
	sc.Run(ctx.Done())
	kubeCli := sc.kubeClient

	pod := buildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string))
	node := buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...))
	pod.Annotations = map[string]string{"scheduling.k8s.io/group-name": "j1"}
	pod.Spec.SchedulerName = scheduler

	// make sure pod exist when calling fake client binding
	kubeCli.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	// set node in cache directly
	kubeCli.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})

	// wait for pod synced
	time.Sleep(100 * time.Millisecond)
	task := api.NewTaskInfo(pod)
	task.NodeName = "n1"
	bindContext := &BindContext{TaskInfo: task}
	err := sc.AddBindTask(bindContext)
	if err != nil {
		t.Errorf("failed to bind pod to node: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	r := sc.Recorder.(*record.FakeRecorder)
	if len(r.Events) != 1 {
		t.Fatalf("successfully binding task should have 1 event")
	}
}

// TestRefreshDRAExtendedResources checks that, as DeviceClasses are created and deleted, nodes get the
// placeholder only for the extended resources that the DRA manager's DeviceClassResolver maps to a
// DeviceClass (KEP-5004), so that Volcano and the DRA plugin agree on them.
func TestRefreshDRAExtendedResources(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DynamicResourceAllocation, true)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DRAExtendedResource, true)

	const sharedGPU v1.ResourceName = "example.com/gpu"
	gpuClass := func(name string) *resourcev1.DeviceClass {
		return &resourcev1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       resourcev1.DeviceClassSpec{ExtendedResourceName: ptr.To(string(sharedGPU))},
		}
	}
	implicitName := func(className string) v1.ResourceName {
		return v1.ResourceName(resourcev1.ResourceDeviceClassPrefix + className)
	}

	tests := []struct {
		name           string
		classes        []*resourcev1.DeviceClass
		deleteClasses  []string
		expectMapped   []v1.ResourceName
		expectUnmapped []v1.ResourceName
	}{
		{
			name:         "DeviceClass maps its extendedResourceName and its implicit name",
			classes:      []*resourcev1.DeviceClass{gpuClass("gpu-a")},
			expectMapped: []v1.ResourceName{sharedGPU, implicitName("gpu-a")},
		},
		{
			name:           "deleting the only DeviceClass removes its names",
			classes:        []*resourcev1.DeviceClass{gpuClass("gpu-a")},
			deleteClasses:  []string{"gpu-a"},
			expectUnmapped: []v1.ResourceName{sharedGPU, implicitName("gpu-a")},
		},
		{
			// The resolver drops a shared extendedResourceName when any class that lists it is
			// deleted, although the remaining class still lists it. Volcano must follow the resolver,
			// otherwise the pod passes Volcano's checks and is bound without a ResourceClaim.
			name:           "deleting one of two DeviceClasses that share an extendedResourceName drops the shared name",
			classes:        []*resourcev1.DeviceClass{gpuClass("gpu-a"), gpuClass("gpu-b")},
			deleteClasses:  []string{"gpu-a"},
			expectUnmapped: []v1.ResourceName{sharedGPU, implicitName("gpu-a")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			sc := NewDefaultMockSchedulerCache("mock-scheduler")
			for _, class := range tt.classes {
				_, err := sc.kubeClient.ResourceV1().DeviceClasses().Create(ctx, class, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			sc.Run(ctx.Done())
			sc.WaitForCacheSync(ctx.Done())
			require.True(t, sc.WaitForDeviceClassHandlerSync(ctx.Done()))
			require.NoError(t, sc.AddOrUpdateNode(buildNode("n1", api.BuildResourceList("2", "4Gi"))))

			for _, name := range tt.deleteClasses {
				require.NoError(t, sc.kubeClient.ResourceV1().DeviceClasses().Delete(ctx, name, metav1.DeleteOptions{}))
			}

			// The DeviceClass event handler runs asynchronously after a delete.
			var allocatable *api.Resource
			err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
				sc.Mutex.Lock()
				defer sc.Mutex.Unlock()
				allocatable = sc.Nodes["n1"].Allocatable.Clone()
				for _, name := range tt.expectMapped {
					if allocatable.Get(name) == 0 {
						return false, nil
					}
				}
				for _, name := range tt.expectUnmapped {
					if allocatable.Get(name) != 0 {
						return false, nil
					}
				}
				return true, nil
			})
			require.NoError(t, err, "node allocatable %v, want mapped %v and unmapped %v", allocatable, tt.expectMapped, tt.expectUnmapped)
		})
	}
}

func TestExecutePreBinds(t *testing.T) {
	pod := buildPod("test-ns", "test-pod", "expect-node", v1.PodPending, nil, nil, nil)
	task := api.NewTaskInfo(pod)
	bindContext := &BindContext{
		TaskInfo: task,
	}
	successfulPreBinder := &mockPreBinder{
		preBindFn: func(ctx context.Context, bc *BindContext) error {
			return nil
		},
	}
	failedPreBinder := &mockPreBinder{
		preBindFn: func(ctx context.Context, bc *BindContext) error {
			return fmt.Errorf("prebind failed")
		},
	}

	tests := []struct {
		name               string
		preBinders         []PreBinder
		bindContexts       []*BindContext
		expectBindContexts []*BindContext
	}{
		{
			name:               "no pre-binders",
			preBinders:         []PreBinder{},
			bindContexts:       []*BindContext{bindContext},
			expectBindContexts: []*BindContext{bindContext},
		},
		{
			name:               "single successful pre-binder",
			preBinders:         []PreBinder{successfulPreBinder},
			bindContexts:       []*BindContext{bindContext},
			expectBindContexts: []*BindContext{bindContext},
		},
		{
			name:               "multiple pre-binders with one failure",
			preBinders:         []PreBinder{successfulPreBinder, failedPreBinder},
			bindContexts:       []*BindContext{bindContext},
			expectBindContexts: []*BindContext{},
		},
		{
			name:               "multiple successful pre-binders",
			preBinders:         []PreBinder{successfulPreBinder, successfulPreBinder},
			bindContexts:       []*BindContext{bindContext},
			expectBindContexts: []*BindContext{bindContext},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewCustomMockSchedulerCache("mock-scheduler", nil, nil, nil, nil, nil)

			for index, pb := range tt.preBinders {
				sc.RegisterBinder(fmt.Sprintf("prebinder-%d", index), pb)
			}

			preBinders := sc.binderRegistry.getRegisteredPreBinders()
			result := sc.executePreBinds(context.Background(), tt.bindContexts, preBinders)

			if !reflect.DeepEqual(result, tt.expectBindContexts) {
				t.Errorf("case %s: expected bind contexts %v, but got %v",
					tt.name, tt.expectBindContexts, result)
			}
		})
	}
}

func TestExecutePreBindRollsBackFailedPreBinder(t *testing.T) {
	bindContext := &BindContext{TaskInfo: api.NewTaskInfo(buildPod("test-ns", "test-pod", "node", v1.PodPending, nil, nil, nil))}

	for _, preBindErr := range []error{nil, fmt.Errorf("prebind failed")} {
		preBinder := &mockPreBinder{preBindFn: func(context.Context, *BindContext) error { return preBindErr }}
		sc := &SchedulerCache{}

		err := sc.executePreBind(context.Background(), bindContext, map[string]PreBinder{"prebinder": preBinder})

		assert.Equal(t, preBindErr, err)
		wantRollbacks := 0
		if preBindErr != nil {
			wantRollbacks = 1
		}
		assert.Equal(t, wantRollbacks, preBinder.rollbacks)
	}
}

type mockPreBinder struct {
	preBindFn func(context.Context, *BindContext) error
	rollbacks int
}

func (m *mockPreBinder) PreBind(ctx context.Context, bindCtx *BindContext) error {
	return m.preBindFn(ctx, bindCtx)
}

func (m *mockPreBinder) PreBindRollBack(ctx context.Context, bindCtx *BindContext) {
	m.rollbacks++
}

func TestNewDefaultAndRootQueue(t *testing.T) {
	rootQueue := "root"
	defaultQueue := "default"

	tests := []struct {
		name             string
		vcClient         vcclient.Interface
		concurrentNumber int
	}{
		{
			name:             "successfully create the both queues",
			vcClient:         vcclientfake.NewSimpleClientset(),
			concurrentNumber: 2,
		}, {
			name:             "successfully create the default queue, skip the root queue",
			vcClient:         vcclientfake.NewSimpleClientset(&vcv1beta1.Queue{ObjectMeta: metav1.ObjectMeta{Name: rootQueue}}),
			concurrentNumber: 2,
		}, {
			name:             "successfully create the root queue, skip the default queue",
			vcClient:         vcclientfake.NewSimpleClientset(&vcv1beta1.Queue{ObjectMeta: metav1.ObjectMeta{Name: defaultQueue}}),
			concurrentNumber: 2,
		}, {
			name: "skip the both queues",
			vcClient: vcclientfake.NewSimpleClientset(&vcv1beta1.Queue{ObjectMeta: metav1.ObjectMeta{Name: rootQueue}},
				&vcv1beta1.Queue{ObjectMeta: metav1.ObjectMeta{Name: defaultQueue}}),
			concurrentNumber: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wg sync.WaitGroup
			wg.Add(tt.concurrentNumber)
			for i := 0; i < tt.concurrentNumber; i++ {
				go func() {
					defer wg.Done()
					newDefaultAndRootQueue(tt.vcClient, defaultQueue)
				}()
			}
			wg.Wait()
			_, rootErr := tt.vcClient.SchedulingV1beta1().Queues().Get(context.TODO(), rootQueue, metav1.GetOptions{})
			assert.NoError(t, rootErr)
			_, defaultErr := tt.vcClient.SchedulingV1beta1().Queues().Get(context.TODO(), defaultQueue, metav1.GetOptions{})
			assert.NoError(t, defaultErr)
		})
	}
}

func TestNewDefaultAndRootQueueInitializesNamespaceQueueAuthorization(t *testing.T) {
	tests := []struct {
		name             string
		namespaceQueue   bool
		initialQueueSpec *vcv1beta1.QueueSpec
		wantAllowed      []string
	}{
		{
			name:           "new default queue with NamespaceQueue enabled",
			namespaceQueue: true,
			wantAllowed:    []string{"*"},
		},
		{
			name:           "new default queue with NamespaceQueue disabled",
			namespaceQueue: false,
		},
		{
			name:           "existing default queue with explicit allowedNamespaces is preserved",
			namespaceQueue: true,
			initialQueueSpec: &vcv1beta1.QueueSpec{
				AllowedNamespaces: []string{"team-a"},
			},
			wantAllowed: []string{"team-a"},
		},
		{
			name:           "existing default queue with explicit empty allowedNamespaces is preserved",
			namespaceQueue: true,
			initialQueueSpec: &vcv1beta1.QueueSpec{
				AllowedNamespaces: []string{},
			},
			wantAllowed: []string{},
		},
		{
			name:             "existing default queue without allowedNamespaces is upgraded",
			namespaceQueue:   true,
			initialQueueSpec: &vcv1beta1.QueueSpec{},
			wantAllowed:      []string{"*"},
		},
		{
			name:             "existing default queue is untouched with NamespaceQueue disabled",
			namespaceQueue:   false,
			initialQueueSpec: &vcv1beta1.QueueSpec{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NamespaceQueue, tt.namespaceQueue)

			var objects []runtime.Object
			if tt.initialQueueSpec != nil {
				objects = append(objects, &vcv1beta1.Queue{
					ObjectMeta: metav1.ObjectMeta{Name: "default"},
					Spec:       *tt.initialQueueSpec,
				})
			}
			client := vcclientfake.NewSimpleClientset(objects...)
			newDefaultAndRootQueue(client, "default")

			queue, err := client.SchedulingV1beta1().Queues().Get(context.TODO(), "default", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get default queue: %v", err)
			}
			assert.Equal(t, tt.wantAllowed, queue.Spec.AllowedNamespaces)
		})
	}
}

// mockHandlerRegistration is a mock implementation of cache.ResourceEventHandlerRegistration
type mockHandlerRegistration struct {
	synced bool
}

func (m *mockHandlerRegistration) HasSynced() bool {
	return m.synced
}

func (m *mockHandlerRegistration) HasSyncedChecker() kcache.DoneChecker {
	ch := make(chan struct{})
	if m.synced {
		close(ch)
	}
	return &mockHandlerDoneChecker{name: "mockHandlerRegistration", ch: ch}
}

type mockHandlerDoneChecker struct {
	name string
	ch   chan struct{}
}

func (m *mockHandlerDoneChecker) Name() string {
	return m.name
}

func (m *mockHandlerDoneChecker) Done() <-chan struct{} {
	return m.ch
}

// TestWaitForHandlerSync_AllHandlersSynced verifies that WaitForHandlerSync returns quickly
// when all registered handlers have already synced.
func TestWaitForHandlerSync_AllHandlersSynced(t *testing.T) {
	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"handler1": &mockHandlerRegistration{synced: true},
			"handler2": &mockHandlerRegistration{synced: true},
		},
		resourceSyncTimeout: 5 * time.Second,
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, time.Second, "WaitForHandlerSync should return quickly when all handlers are synced")
}

// TestWaitForHandlerSync_SomeHandlersNotSyncedTimeout verifies that WaitForHandlerSync returns
// after the resourceSyncTimeout expires when some handlers have not synced.
func TestWaitForHandlerSync_SomeHandlersNotSyncedTimeout(t *testing.T) {
	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"handler1": &mockHandlerRegistration{synced: true},
			"handler2": &mockHandlerRegistration{synced: false},
		},
		resourceSyncTimeout: 300 * time.Millisecond,
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.GreaterOrEqual(t, elapsed, 200*time.Millisecond, "WaitForHandlerSync should wait until timeout when some handlers are not synced")
	assert.Less(t, elapsed, 2*time.Second, "WaitForHandlerSync should not exceed much more than the resourceSyncTimeout")
}

// TestWaitForHandlerSync_StopChanClosedBeforeSync verifies that WaitForHandlerSync returns early
// when stopChan is closed before any handler has synced.
func TestWaitForHandlerSync_StopChanClosedBeforeSync(t *testing.T) {
	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"handler1": &mockHandlerRegistration{synced: false},
		},
		resourceSyncTimeout: 10 * time.Second,
	}

	stopCh := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(stopCh)
	}()

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 2*time.Second, "WaitForHandlerSync should return early when stopChan is closed")
}

// TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_Synced verifies that WaitForHandlerSync
// returns quickly when an InitialEventAsyncHandlerTracker has both upstream synced and no pending objects.
func TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_Synced(t *testing.T) {
	mockReg := &mockHandlerRegistration{synced: true}
	tracker := schedulercache.NewQueueHandlerTracker(mockReg)

	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"node": schedulercache.NewInitialEventHandlerRegistration(mockReg, tracker),
		},
		resourceSyncTimeout: 5 * time.Second,
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.True(t, tracker.HasSynced(), "InitialEventAsyncHandlerTracker should report HasSynced=true")
	assert.Less(t, elapsed, time.Second, "WaitForHandlerSync should return quickly when InitialEventAsyncHandlerTracker is synced")
}

// TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_UpstreamNotSynced verifies that
// WaitForHandlerSync times out when an InitialEventAsyncHandlerTracker's upstream has not synced.
func TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_UpstreamNotSynced(t *testing.T) {
	mockReg := &mockHandlerRegistration{synced: false}
	tracker := schedulercache.NewQueueHandlerTracker(mockReg)

	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"node": schedulercache.NewInitialEventHandlerRegistration(mockReg, tracker),
		},
		resourceSyncTimeout: 300 * time.Millisecond,
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.False(t, tracker.HasSynced(), "InitialEventAsyncHandlerTracker should report HasSynced=false when upstream not synced")
	assert.GreaterOrEqual(t, elapsed, 200*time.Millisecond, "WaitForHandlerSync should timeout when tracker upstream is not synced")
}

// TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_PendingObjects verifies that
// WaitForHandlerSync times out when an InitialEventAsyncHandlerTracker still has pending objects
// in its queue even though the upstream informer has synced.
func TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_PendingObjects(t *testing.T) {
	mockReg := &mockHandlerRegistration{synced: true}
	tracker := schedulercache.NewQueueHandlerTracker(mockReg)
	tracker.Add("node1")
	tracker.Add("node2")

	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"node": schedulercache.NewInitialEventHandlerRegistration(mockReg, tracker),
		},
		resourceSyncTimeout: 300 * time.Millisecond,
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.False(t, tracker.HasSynced(), "InitialEventAsyncHandlerTracker should report HasSynced=false when there are pending objects")
	assert.GreaterOrEqual(t, elapsed, 200*time.Millisecond, "WaitForHandlerSync should timeout when tracker has pending objects")
}

// TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_CompletesAfterDone verifies that
// WaitForHandlerSync returns successfully once all pending objects in an
// InitialEventAsyncHandlerTracker are marked Done.
func TestWaitForHandlerSync_InitialEventAsyncHandlerTracker_CompletesAfterDone(t *testing.T) {
	mockReg := &mockHandlerRegistration{synced: true}
	tracker := schedulercache.NewQueueHandlerTracker(mockReg)
	tracker.Add("node1")

	sc := &SchedulerCache{
		registeredHandlers: map[string]kcache.ResourceEventHandlerRegistration{
			"node": schedulercache.NewInitialEventHandlerRegistration(mockReg, tracker),
		},
		resourceSyncTimeout: 5 * time.Second,
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	// Simulate async handler completing processing of node1
	go func() {
		time.Sleep(150 * time.Millisecond)
		tracker.Done("node1")
	}()

	start := time.Now()
	sc.WaitForHandlerSync(stopCh)
	elapsed := time.Since(start)

	assert.True(t, tracker.HasSynced(), "InitialEventAsyncHandlerTracker should report HasSynced=true after all objects are Done")
	assert.Less(t, elapsed, 2*time.Second, "WaitForHandlerSync should return after all pending objects are processed")
	assert.GreaterOrEqual(t, elapsed, 100*time.Millisecond, "WaitForHandlerSync should wait until Done is called")
}

// fakeNumaReservation implements BindNumaReservation.
type fakeNumaReservation struct {
	resSets api.ResNumaSets
}

func (f fakeNumaReservation) ReservedNumaSets() api.ResNumaSets { return f.resSets }

func TestReserveBindResources(t *testing.T) {
	sc := newCacheWithNodes("n1")
	pod := buildPod("ns1", "p1", "n1", v1.PodPending, nil, nil, nil)
	task := api.NewTaskInfo(pod)
	node := sc.Nodes["n1"]
	podMeta := api.PodMeta{UID: pod.UID, Name: pod.Name, Namespace: pod.Namespace}

	tests := []struct {
		name       string
		task       *api.TaskInfo
		extensions map[string]BindContextExtension
		wantSets   api.ResNumaSets
	}{
		{
			name: "reservation extension is written",
			task: task,
			extensions: map[string]BindContextExtension{
				"numa-aware": fakeNumaReservation{resSets: resSets("0-1")},
			},
			wantSets: resSets("0-1"),
		},
		{
			name:       "no extension writes nothing",
			task:       task,
			extensions: map[string]BindContextExtension{},
		},
		{
			name:       "unrelated extension is ignored",
			task:       task,
			extensions: map[string]BindContextExtension{"other": struct{}{}},
		},
		{
			name: "empty reservation is ignored",
			task: task,
			extensions: map[string]BindContextExtension{
				"numa-aware": fakeNumaReservation{},
			},
		},
		{
			name: "task without pod is ignored",
			task: &api.TaskInfo{},
			extensions: map[string]BindContextExtension{
				"numa-aware": fakeNumaReservation{resSets: resSets("0-1")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node.UnassignedNumaPods = nil
			sc.reserveBindNumaResources(node, tt.task, &BindContext{
				TaskInfo:   tt.task,
				Extensions: tt.extensions,
			})

			if tt.wantSets == nil {
				assert.Empty(t, node.UnassignedNumaPods)
				return
			}
			got, ok := node.UnassignedNumaPods[podMeta]
			require.True(t, ok)
			assert.True(t, got["cpu"].Equals(tt.wantSets["cpu"]), "got %v, want %v", got["cpu"], tt.wantSets["cpu"])
		})
	}
}

func TestReserveBindResources_OverwritesExistingEntry(t *testing.T) {
	sc := newCacheWithNodes("n1")
	pod := buildPod("ns1", "p1", "n1", v1.PodPending, nil, nil, nil)
	task := api.NewTaskInfo(pod)
	node := sc.Nodes["n1"]
	podMeta := api.PodMeta{UID: pod.UID, Name: pod.Name, Namespace: pod.Namespace}

	ctx := &BindContext{
		TaskInfo: task,
		Extensions: map[string]BindContextExtension{
			"numa-aware": fakeNumaReservation{resSets: resSets("0-1")},
		},
	}
	sc.reserveBindNumaResources(node, task, ctx)

	ctx.Extensions["numa-aware"] = fakeNumaReservation{resSets: resSets("4-5")}
	sc.reserveBindNumaResources(node, task, ctx)

	require.Len(t, node.UnassignedNumaPods, 1)
	assert.True(t, node.UnassignedNumaPods[podMeta]["cpu"].Equals(mustParseCPUSet("4-5")))
}

func TestReserveBindResources_AccumulatesPodsOnSameNode(t *testing.T) {
	sc := newCacheWithNodes("n1")
	node := sc.Nodes["n1"]

	pods := []*v1.Pod{
		buildPod("ns1", "p1", "n1", v1.PodPending, nil, nil, nil),
		buildPod("ns1", "p2", "n1", v1.PodPending, nil, nil, nil),
	}
	for i, pod := range pods {
		task := api.NewTaskInfo(pod)
		ctx := &BindContext{
			TaskInfo: task,
			Extensions: map[string]BindContextExtension{
				"numa-aware": fakeNumaReservation{resSets: resSets(fmt.Sprintf("%d-%d", i*2, i*2+1))},
			},
		}
		sc.reserveBindNumaResources(node, task, ctx)
	}

	require.Len(t, node.UnassignedNumaPods, len(pods))
	for i, pod := range pods {
		podMeta := api.PodMeta{UID: pod.UID, Name: pod.Name, Namespace: pod.Namespace}
		got, ok := node.UnassignedNumaPods[podMeta]
		require.True(t, ok, "missing reservation for %s", pod.Name)
		assert.True(t, got["cpu"].Equals(mustParseCPUSet(fmt.Sprintf("%d-%d", i*2, i*2+1))))
	}
}

// TestUpdateJobInfo_PropagatesNominatedHyperNode locks in the cache writeback
// for gangpreempt/gangreclaim's NominatedHyperNode pin. Without this
// propagation the pin is wiped by the next Snapshot+CloneStatusFrom, defeating
// the per-subJob fast path in allocate.
func TestUpdateJobInfo_PropagatesNominatedHyperNode(t *testing.T) {
	jobID := api.JobID("ns/job")
	subID := api.SubJobID("sub-1")

	cached := &api.JobInfo{
		UID: jobID,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subID: {UID: subID, Job: jobID},
		},
	}
	sc := &SchedulerCache{
		Jobs: map[api.JobID]*api.JobInfo{jobID: cached},
	}

	// Session-side copy carries the gangpreempt/gangreclaim decision.
	sessionView := &api.JobInfo{
		UID:                          jobID,
		AllocatedHyperNode:           "hn-allocated",
		AllocatedHyperNodeGeneration: 7,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subID: {
				UID:                subID,
				Job:                jobID,
				AllocatedHyperNode: "hn-allocated",
				NominatedHyperNode: "hn-nominated",
			},
		},
	}

	sessionView.SubJobs[subID].NominatedAt = time.Now()
	sc.updateJobInfo(sessionView)

	assert.Equal(t, "hn-allocated", cached.AllocatedHyperNode)
	assert.Equal(t, uint64(7), cached.AllocatedHyperNodeGeneration)
	assert.Equal(t, "hn-allocated", cached.SubJobs[subID].AllocatedHyperNode)
	assert.Equal(t, "hn-nominated", cached.SubJobs[subID].NominatedHyperNode,
		"cache must persist NominatedHyperNode so the next cycle honors the gang-eviction pin")
	assert.Equal(t, sessionView.SubJobs[subID].NominatedAt, cached.SubJobs[subID].NominatedAt)
}

// TestUpdateJobInfo_PropagatesNominationClear ensures that when allocate
// clears NominatedHyperNode after consuming the pin, the empty value also
// makes it back into the cache so the next session does not retry the stale
// pin via the fast path.
func TestUpdateJobInfo_PropagatesNominationClear(t *testing.T) {
	jobID := api.JobID("ns/job")
	subID := api.SubJobID("sub-1")

	cached := &api.JobInfo{
		UID: jobID,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subID: {UID: subID, Job: jobID, NominatedHyperNode: "hn-nominated"},
		},
	}
	sc := &SchedulerCache{
		Jobs: map[api.JobID]*api.JobInfo{jobID: cached},
	}

	sessionView := &api.JobInfo{
		UID: jobID,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subID: {UID: subID, Job: jobID, NominatedHyperNode: ""},
		},
	}

	cached.SubJobs[subID].NominatedAt = time.Now()
	sc.updateJobInfo(sessionView)

	assert.Equal(t, "", cached.SubJobs[subID].NominatedHyperNode,
		"cache must mirror allocate's clear-on-commit so the next cycle does not retry the consumed nomination")
	assert.True(t, cached.SubJobs[subID].NominatedAt.IsZero())
}

// TestTaskUnschedulable_SyncsNominatedNodeNameToCache locks in that a
// successful UpdatePodStatus with a non-empty nominatedNodeName is reflected
// on the cache task's Pod pointer synchronously, without waiting on the pod
// informer round-trip. This pairs with updateJobInfo's synchronous writeback
// of NominatedHyperNode so the next session Snapshot sees a consistent
// (NominatedHyperNode, NominatedNodeName) pair and validateNomination does
// not spuriously invalidate the gangpreempt/gangreclaim pin.
func TestTaskUnschedulable_SyncsNominatedNodeNameToCache(t *testing.T) {
	owner := buildOwnerReference("j1")
	pod := buildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1G"),
		[]metav1.OwnerReference{owner}, make(map[string]string))
	task := api.NewTaskInfo(pod)

	job := api.NewJobInfo(task.Job, task)
	sc := &SchedulerCache{
		Jobs:          map[api.JobID]*api.JobInfo{task.Job: job},
		StatusUpdater: &util.FakeStatusUpdater{},
		Recorder:      record.NewFakeRecorder(32),
	}

	err := sc.taskUnschedulable(task, api.PodReasonUnschedulable, "pending", "n-nominated")
	assert.NoError(t, err)

	cachedTask, ok := sc.Jobs[task.Job].Tasks[task.UID]
	assert.True(t, ok, "cache must still track the task after taskUnschedulable")
	assert.Equal(t, "n-nominated", cachedTask.Pod.Status.NominatedNodeName,
		"cache task's NominatedNodeName must reflect the API-server write synchronously, without waiting on the pod informer")
	assert.Equal(t, "", pod.Status.NominatedNodeName,
		"the caller's original Pod pointer must be untouched (taskUnschedulable deep-copies before mutating)")
}

// TestTaskUnschedulable_DoesNotSyncWhenNominatedNodeNameEmpty guards that
// the cache sync only runs when we actually wrote a nominatedNodeName. The
// empty-nominated case is used for regular unschedulable reasons that must
// not clobber a previously written NominatedNodeName (per the existing
// updateNomiNode guard).
func TestTaskUnschedulable_DoesNotSyncWhenNominatedNodeNameEmpty(t *testing.T) {
	owner := buildOwnerReference("j1")
	pod := buildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1G"),
		[]metav1.OwnerReference{owner}, make(map[string]string))
	pod.Status.NominatedNodeName = "n-previous"
	task := api.NewTaskInfo(pod)

	job := api.NewJobInfo(task.Job, task)
	sc := &SchedulerCache{
		Jobs:          map[api.JobID]*api.JobInfo{task.Job: job},
		StatusUpdater: &util.FakeStatusUpdater{},
		Recorder:      record.NewFakeRecorder(32),
	}

	// Call taskUnschedulable with an empty nominatedNodeName - the sync
	// must NOT touch the cached pod pointer for this case.
	originalPod := sc.Jobs[task.Job].Tasks[task.UID].Pod
	err := sc.taskUnschedulable(task, api.PodReasonUnschedulable, "still pending", "")
	assert.NoError(t, err)
	assert.Same(t, originalPod, sc.Jobs[task.Job].Tasks[task.UID].Pod,
		"cache pod pointer must not be swapped when nominatedNodeName is empty")
	assert.Equal(t, "n-previous", sc.Jobs[task.Job].Tasks[task.UID].Pod.Status.NominatedNodeName,
		"previously written NominatedNodeName must remain intact")
	// Expiration explicitly supersedes the normal preserve-on-empty rule.
	sessionTask := task.Clone()
	sessionTask.Pod = pod.DeepCopy()
	sessionTask.Pod.Status.NominatedNodeName = ""
	sessionTask.ExpiredNominatedNode = pod.Status.NominatedNodeName
	err = sc.taskUnschedulable(sessionTask, api.PodReasonUnschedulable, "still pending", "")
	assert.NoError(t, err)
	assert.Empty(t, sc.Jobs[task.Job].Tasks[task.UID].Pod.Status.NominatedNodeName)
	assert.Equal(t, "n-previous", pod.Status.NominatedNodeName)
}

// addDRAResource accumulates a user-controlled device count. A pod with two
// same-deviceClass requests each near math.MaxInt64 (both individually valid:
// the apiserver only rejects count <= 0) must not wrap the aggregate Count to a
// negative value, which would later bypass the queue's DRA quota check.
func TestAddDRAResource_saturates(t *testing.T) {
	const dc = "gpu.example.com"
	const maxInt64 = math.MaxInt64

	m := make(map[string]*api.DRAResource)
	addDRAResource(m, dc, maxInt64, nil)
	addDRAResource(m, dc, maxInt64, nil)

	if got := m[dc].Count; got < 0 {
		t.Fatalf("addDRAResource wrapped to a negative aggregate Count (%d) for two MaxInt64 requests; want saturated non-negative", got)
	}
	if got := m[dc].Count; got != maxInt64 {
		t.Fatalf("addDRAResource Count = %d for two MaxInt64 requests; want saturated to MaxInt64 (%d)", got, maxInt64)
	}
}

func TestUpdateJobInfoPreservesNewerTaskPlacement(t *testing.T) {
	cached := api.NewJobInfo("job")
	cached.TaskPlacementGeneration = 4
	cached.AllocatedTaskPlacementGeneration = 3
	cached.AllocatedHyperNode = "cached"
	session := cached.Clone()
	cached.SubJobs["sub"] = &api.SubJobInfo{UID: "sub", Job: cached.UID, AllocatedHyperNode: "cached"}
	session.SubJobs["sub"] = &api.SubJobInfo{UID: "sub", Job: cached.UID}
	session.AllocatedHyperNode = "session"
	session.SubJobs["sub"].AllocatedHyperNode = "session"
	session.AllocatedTaskPlacementGeneration = 4
	session.AllocatedHyperNodeGeneration = 8
	session.AllocatedHyperNodeDirty = true
	sc := &SchedulerCache{Jobs: map[api.JobID]*api.JobInfo{cached.UID: cached}}

	// An informer event arrived after the Session snapshot.
	cached.TaskPlacementGeneration++
	sc.updateJobInfo(session)
	assert.Equal(t, "cached", cached.AllocatedHyperNode)
	assert.Equal(t, "cached", cached.SubJobs["sub"].AllocatedHyperNode)
	assert.Equal(t, uint64(3), cached.AllocatedTaskPlacementGeneration)
	assert.Equal(t, uint64(5), cached.TaskPlacementGeneration)
	assert.False(t, cached.AllocatedHyperNodeDirty)

	// A Session from the current task version can acknowledge reconciliation.
	session.TaskPlacementGeneration = 5
	session.AllocatedTaskPlacementGeneration = 5
	sc.updateJobInfo(session)
	assert.Equal(t, "session", cached.AllocatedHyperNode)
	assert.Equal(t, "session", cached.SubJobs["sub"].AllocatedHyperNode)
	assert.Equal(t, uint64(5), cached.AllocatedTaskPlacementGeneration)
	assert.Equal(t, uint64(8), cached.AllocatedHyperNodeGeneration)
	assert.True(t, cached.AllocatedHyperNodeDirty)
	assert.True(t, cached.Clone().AllocatedHyperNodeDirty)

	session.AllocatedHyperNodeDirty = false
	sc.updateJobInfo(session)
	assert.False(t, cached.AllocatedHyperNodeDirty)
}

func pendingNominationFixture() (*api.JobInfo, *SchedulerCache, *api.TaskInfo) {
	pod := buildPod("ns", "worker", "", v1.PodPending, api.BuildResourceList("1", "1G"), nil, nil)
	pod.Annotations = map[string]string{vcv1beta1.KubeGroupNameAnnotationKey: "pg"}
	task := api.NewTaskInfo(pod)
	job := api.NewJobInfo(task.Job, task)
	job.PodGroup = &api.PodGroup{}
	sc := &SchedulerCache{
		Jobs:     map[api.JobID]*api.JobInfo{task.Job: job},
		Recorder: record.NewFakeRecorder(4),
	}
	return job, sc, task
}

func TestNominationSurvivesPendingPodUpdate(t *testing.T) {
	job, sc, task := pendingNominationFixture()
	pod := task.Pod
	sj := job.SubJobs[job.TaskToSubJob[task.UID]]
	require.NotNil(t, sj)
	start := time.Unix(10, 0)
	sj.NominatedHyperNode, sj.NominatedAt = "hn", start
	updated := pod.DeepCopy()
	updated.Status.NominatedNodeName = "node-a"
	require.NoError(t, sc.updatePod(pod, updated))
	sj = job.SubJobs[job.TaskToSubJob[task.UID]]
	require.NotNil(t, sj)
	assert.Equal(t, "hn", sj.NominatedHyperNode)
	assert.Equal(t, start, sj.NominatedAt)

	moved := updated.DeepCopy()
	moved.Status.NominatedNodeName = "node-b"
	require.NoError(t, sc.updatePod(updated, moved))
	assert.Equal(t, start, sj.NominatedAt, "changing workers in the same domain must not renew the pin")

	job.UpdateTaskStatus(job.Tasks[task.UID], api.Pipelined)
	job.UpdateTaskStatus(job.Tasks[task.UID], api.Pending)
	assert.Equal(t, start, sj.NominatedAt)
	require.NoError(t, sc.deletePod(moved))
	assert.Empty(t, sj.NominatedHyperNode)
	assert.True(t, sj.NominatedAt.IsZero())
}

type conflictingNominationUpdater struct {
	util.FakeStatusUpdater
}

func (*conflictingNominationUpdater) UpdatePodStatus(pod *v1.Pod) (*v1.Pod, error) {
	return nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, pod.Name, fmt.Errorf("status changed"))
}

func TestExpiredNominationSurvivesStatusConflict(t *testing.T) {
	job, sc, task := pendingNominationFixture()
	pod := task.Pod
	pod.Status.NominatedNodeName = "node-a"
	sc.StatusUpdater = &conflictingNominationUpdater{}
	sessionTask := task.Clone()
	sessionTask.Pod = pod.DeepCopy()
	sessionTask.Pod.Status.NominatedNodeName = ""
	sessionTask.ExpiredNominatedNode = pod.Status.NominatedNodeName
	err := sc.taskUnschedulable(sessionTask, api.PodReasonUnschedulable, "waiting", "")
	require.True(t, apierrors.IsConflict(err))

	// A status-only informer update can interleave with the next snapshot.
	updated := pod.DeepCopy()
	updated.ResourceVersion = "2"
	require.NoError(t, sc.updatePod(pod, updated))
	next := job.Clone().Tasks[task.UID]
	require.NotNil(t, next)
	require.Equal(t, "node-a", next.ExpiredNominatedNode)
	assert.Empty(t, next.Pod.Status.NominatedNodeName)
	assert.Equal(t, "node-a", updated.Status.NominatedNodeName)

	sc.StatusUpdater = &util.FakeStatusUpdater{}
	require.NoError(t, sc.taskUnschedulable(next, api.PodReasonUnschedulable, "waiting", ""))
	assert.Empty(t, job.Tasks[task.UID].Pod.Status.NominatedNodeName)
	assert.Empty(t, job.Tasks[task.UID].ExpiredNominatedNode)
}

func TestNominationConflictDoesNotClearNewHint(t *testing.T) {
	job, sc, task := pendingNominationFixture()
	task.Pod.Status.NominatedNodeName = "node-a"
	task.ExpiredNominatedNode = "node-a"
	updated := task.Pod.DeepCopy()
	updated.Status.NominatedNodeName = "node-b"
	require.NoError(t, sc.updatePod(task.Pod, updated))
	sc.retryNominationClear(task)
	next := job.Tasks[task.UID].Clone()
	assert.Empty(t, next.ExpiredNominatedNode)
	assert.Equal(t, "node-b", next.Pod.Status.NominatedNodeName)
}
