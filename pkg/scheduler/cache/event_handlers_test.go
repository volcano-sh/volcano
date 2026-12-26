/*
Copyright 2019 The Volcano Authors.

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
	"log"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	kcache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	fwk "k8s.io/kube-scheduler/framework"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/utils/cpuset"
	"k8s.io/utils/ptr"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	"volcano.sh/volcano/pkg/scheduler/api"
	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type testHintProvider struct {
	event  fwk.ClusterEvent
	hintFn unschedulable.JobHintFn
}

func (p testHintProvider) EventsToRegister(context.Context) ([]unschedulable.EventWithHint, error) {
	return []unschedulable.EventWithHint{{Event: p.event, HintFn: p.hintFn}}, nil
}

func TestRegisterHintEventHandler(t *testing.T) {
	tests := []struct {
		name             string
		jobCache         *unschedulable.JobCache
		wantRegistration bool
	}{
		{name: "cache disabled", wantRegistration: false},
		{name: "cache enabled", jobCache: unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration), wantRegistration: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			schedulerCache := &SchedulerCache{unschedulableJobCache: test.jobCache}
			informer := kcache.NewSharedIndexInformer(&kcache.ListWatch{}, &v1.PersistentVolume{}, 0, kcache.Indexers{})
			handlers := make(map[string]kcache.ResourceEventHandlerRegistration)

			schedulerCache.registerHintEventHandler(handlers, "pv", informer, fwk.PersistentVolume)

			_, registered := handlers["pv"]
			if registered != test.wantRegistration {
				t.Fatalf("hint handler registered = %v, want %v", registered, test.wantRegistration)
			}
		})
	}
}

func TestSchedulerCache_addEventHandler(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DynamicResourceAllocation, true)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DRADeviceTaints, true)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DRADeviceTaintRules, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		driver = "driver.example.com"
		plugin = "plugin"
	)
	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "slice"},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   driver,
			Pool:     resourceapi.ResourcePool{Name: "pool", ResourceSliceCount: 1},
			AllNodes: ptr.To(true),
			Devices:  []resourceapi.Device{{Name: "device"}},
		},
	}
	rule := &resourceapi.DeviceTaintRule{
		ObjectMeta: metav1.ObjectMeta{Name: "rule"},
		Spec: resourceapi.DeviceTaintRuleSpec{
			DeviceSelector: &resourceapi.DeviceTaintSelector{Driver: ptr.To(driver)},
			Taint:          resourceapi.DeviceTaint{Key: "example.com/taint", Effect: resourceapi.DeviceTaintEffectNoSchedule},
		},
	}
	jobCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
	jobCache.AddHintProvider(plugin, testHintProvider{event: fwk.ClusterEvent{Resource: fwk.ResourceSlice, ActionType: fwk.Update}})
	sc := newMockSchedulerCache("volcano")
	t.Cleanup(func() { ShutdownMockSchedulerCache(sc) })
	WithUnschedulableJobCache(jobCache)(sc)
	_, err := sc.kubeClient.ResourceV1().ResourceSlices().Create(ctx, slice, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = sc.kubeClient.ResourceV1().DeviceTaintRules().Create(ctx, rule, metav1.CreateOptions{})
	require.NoError(t, err)

	sc.addEventHandler()
	sc.informerFactory.Start(ctx.Done())
	require.True(t, kcache.WaitForCacheSync(ctx.Done(), sc.registeredHandlers["resourceSlice"].HasSynced))

	job := api.NewJobInfo("test/job")
	jobCache.Record(job, []unschedulable.Rejection{{Plugin: plugin, Source: unschedulable.RejectionPredicate}})
	require.NotEmpty(t, jobCache.CachedRejections(job))

	require.NoError(t, sc.kubeClient.ResourceV1().DeviceTaintRules().Delete(ctx, rule.Name, metav1.DeleteOptions{}))

	assert.Eventually(t, func() bool {
		return len(jobCache.CachedRejections(job)) == 0
	}, wait.ForeverTestTimeout, 10*time.Millisecond)
}

func TestSchedulerCache_updateTask(t *testing.T) {
	namespace := "test"
	owner := buildOwnerReference("j1")

	tests := []struct {
		Name        string
		OldPod      *v1.Pod
		NewPod      *v1.Pod
		Nodes       []*v1.Node
		JobInfo     *api.JobInfo
		OldTaskInfo *api.TaskInfo
		NewTaskInfo *api.TaskInfo
		Expected    error
	}{
		{
			Name:   "Success Case",
			OldPod: buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			NewPod: buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "2G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			OldTaskInfo: &api.TaskInfo{},
			NewTaskInfo: &api.TaskInfo{},
			Expected:    nil,
		},
		{
			Name:   "Error Case",
			OldPod: buildPod(namespace, "p1", "n1", v1.PodSucceeded, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			NewPod: buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "2G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			OldTaskInfo: &api.TaskInfo{},
			NewTaskInfo: &api.TaskInfo{},
			Expected:    fmt.Errorf("failed to find task <%s/%s> on host <%s>", namespace, "p1", "n1"),
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:  make(map[api.JobID]*api.JobInfo),
			Nodes: make(map[string]*api.NodeInfo),
		}

		for _, n := range test.Nodes {
			cache.AddOrUpdateNode(n)
		}

		cache.AddPod(test.OldPod)
		test.OldTaskInfo = api.NewTaskInfo(test.OldPod)
		test.NewTaskInfo = api.NewTaskInfo(test.NewPod)

		new := cache.updateTask(test.OldTaskInfo, test.NewTaskInfo)

		if test.Expected != nil && new != nil && !strings.Contains(new.Error(), test.Expected.Error()) {
			t.Errorf("Expected Error to be %v but got %v in case %d", test.Expected, new, i)
		}
	}
}

func TestSchedulerCache_UpdatePod(t *testing.T) {
	namespace := "test"
	owner := buildOwnerReference("j1")

	tests := []struct {
		Name     string
		OldPod   *v1.Pod
		NewPod   *v1.Pod
		Nodes    []*v1.Node
		JobInfo  *api.JobInfo
		Expected error
	}{
		{
			Name:   "Success Case",
			OldPod: buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			NewPod: buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "2G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			Expected: nil,
		},
		{
			Name:   "Error Case",
			OldPod: buildPod(namespace, "p1", "n1", v1.PodSucceeded, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			NewPod: buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "2G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			Expected: fmt.Errorf("failed to find task <%s/%s> on host <%s>", namespace, "p1", "n1"),
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:  make(map[api.JobID]*api.JobInfo),
			Nodes: make(map[string]*api.NodeInfo),
		}

		for _, n := range test.Nodes {
			cache.AddOrUpdateNode(n)
		}

		cache.AddPod(test.OldPod)

		new := cache.updatePod(test.OldPod, test.NewPod)

		if test.Expected != nil && new != nil && !strings.Contains(new.Error(), test.Expected.Error()) {
			t.Errorf("Expected Error to be %v but got %v in case %d", test.Expected, new, i)
		}
	}
}

func TestSchedulerCache_AddPodGroupV1beta1(t *testing.T) {
	namespace := "test"
	owner := buildOwnerReference("j1")

	tests := []struct {
		Name     string
		Pod      *v1.Pod
		Nodes    []*v1.Node
		PodGroup interface{}
		Expected *api.PodGroup
	}{
		{
			Name: "Success Case",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			PodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			Expected: &api.PodGroup{
				PodGroup: scheduling.PodGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "j1",
						Namespace: namespace,
					},
				},
			},
		},
		{
			Name: "Error Case: 1 - Wrong Type",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			PodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
		{
			Name: "Error Case: 2 - PodGroup Without Identity",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			PodGroup: &schedulingv1.PodGroup{
				Status: schedulingv1.PodGroupStatus{
					Running: int32(1),
				},
			},
			Expected: nil,
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:  make(map[api.JobID]*api.JobInfo),
			Nodes: make(map[string]*api.NodeInfo),
		}

		for _, n := range test.Nodes {
			cache.AddOrUpdateNode(n)
		}
		test.Pod.Annotations = map[string]string{
			"scheduling.k8s.io/group-name": "j1",
		}
		cache.AddPod(test.Pod)

		cache.AddPodGroupV1beta1(test.PodGroup)
		jobID := api.JobID("test/j1")

		job := cache.Jobs[jobID]
		pg := job.PodGroup

		if test.Expected != nil && (pg.Namespace != test.Expected.Namespace || pg.Name != test.Expected.Name) {
			t.Errorf("Expected pg to be: %v but got :%v in case %d", test.Expected, pg, i)
		}
	}
}

func TestSchedulerCache_UpdatePodGroupV1beta1(t *testing.T) {
	namespace := "test"
	owner := buildOwnerReference("j1")

	tests := []struct {
		Name        string
		Pod         *v1.Pod
		Nodes       []*v1.Node
		OldPodGroup interface{}
		NewPodGroup interface{}
		Expected    *api.PodGroup
	}{
		{
			Name: "Success Case",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			OldPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			NewPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1-updated",
					Namespace: namespace,
				},
			},
			Expected: &api.PodGroup{
				PodGroup: scheduling.PodGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "j1-updated",
						Namespace: namespace,
					},
				},
			},
		},
		{
			Name: "Error Case: 1 - Wrong Type(OldPodGroup)",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			OldPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			NewPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1-updated",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
		{
			Name: "Error Case: 2 - PodGroup Without Identity",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			NewPodGroup: &schedulingv1.PodGroup{
				Status: schedulingv1.PodGroupStatus{
					Running: int32(1),
				},
			},
			OldPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1-updated",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
		{
			Name: "Error Case: 3 - Wrong Type(NewPodGroup)",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			OldPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			NewPodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1-updated",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:  make(map[api.JobID]*api.JobInfo),
			Nodes: make(map[string]*api.NodeInfo),
		}

		for _, n := range test.Nodes {
			cache.AddOrUpdateNode(n)
		}
		test.Pod.Annotations = map[string]string{
			"scheduling.k8s.io/group-name": "j1",
		}
		cache.AddPod(test.Pod)

		cache.UpdatePodGroupV1beta1(test.OldPodGroup, test.NewPodGroup)
		jobID := api.JobID("test/j1")

		job := cache.Jobs[jobID]
		pg := job.PodGroup

		if test.Expected != nil && pg != nil && (pg.Namespace != test.Expected.Namespace || pg.Name != test.Expected.Name) {
			t.Errorf("Expected pg to be: %v but got :%v in case %d", test.Expected, pg, i)
		}
	}
}

func TestUpdatePodGroupUnschedulableCache(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*schedulingv1.PodGroup)
		wantCached bool
	}{
		{
			name: "status-only update preserves cached rejection",
			mutate: func(pg *schedulingv1.PodGroup) {
				pg.Status.Phase = schedulingv1.PodGroupInqueue
			},
			wantCached: true,
		},
		{
			name: "scheduler annotation update preserves cached rejection",
			mutate: func(pg *schedulingv1.PodGroup) {
				pg.Annotations[api.JobAllocatedHyperNode] = "hypernode-1"
			},
			wantCached: true,
		},
		{
			name: "spec update invalidates cached rejection",
			mutate: func(pg *schedulingv1.PodGroup) {
				pg.Spec.MinMember = 2
			},
		},
		{
			name: "scheduling annotation update invalidates cached rejection",
			mutate: func(pg *schedulingv1.PodGroup) {
				pg.Annotations["volcano.sh/task-topology-affinity"] = "rack-a"
			},
		},
		{
			name: "scheduling label update invalidates cached rejection",
			mutate: func(pg *schedulingv1.PodGroup) {
				pg.Labels[schedulingv1.PodPreemptable] = "true"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const (
				namespace = "test"
				name      = "job"
				plugin    = "plugin"
			)
			jobID := api.JobID(namespace + "/" + name)
			job := api.NewJobInfo(jobID)
			jobs := map[api.JobID]*api.JobInfo{jobID: job}
			unschedulableCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
			unschedulableCache.AddHintProvider(plugin, testHintProvider{event: fwk.ClusterEvent{Resource: fwk.Node, ActionType: fwk.Add}})
			rejections := []unschedulable.Rejection{{Plugin: plugin, Source: unschedulable.RejectionPredicate}}
			unschedulableCache.Record(job, rejections)

			cache := &SchedulerCache{
				Jobs:                  jobs,
				unschedulableJobCache: unschedulableCache,
			}
			oldPodGroup := &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:            name,
					Namespace:       namespace,
					ResourceVersion: "1",
					Annotations:     map[string]string{},
					Labels:          map[string]string{},
				},
				Spec: schedulingv1.PodGroupSpec{MinMember: 1},
			}
			newPodGroup := oldPodGroup.DeepCopy()
			newPodGroup.ResourceVersion = "2"
			test.mutate(newPodGroup)

			cache.UpdatePodGroupV1beta1(oldPodGroup, newPodGroup)

			gotCached := len(unschedulableCache.CachedRejections(job)) > 0
			if gotCached != test.wantCached {
				t.Fatalf("cached rejection exists = %v, want %v", gotCached, test.wantCached)
			}
		})
	}
}

func TestPodSchedulingInputChangeInvalidatesUnschedulableCache(t *testing.T) {
	const (
		namespace = "test"
		groupName = "job"
		plugin    = "plugin"
	)
	jobID := api.JobID(namespace + "/" + groupName)

	newPod := func(name string) *v1.Pod {
		pod := buildPod(namespace, name, "", v1.PodPending, api.BuildResourceList("1", "1Gi"), nil, nil)
		pod.Annotations = map[string]string{schedulingv1.KubeGroupNameAnnotationKey: groupName}
		return pod
	}
	newCache := func(t *testing.T, pods ...*v1.Pod) (*SchedulerCache, *unschedulable.JobCache) {
		t.Helper()
		unschedulableCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
		unschedulableCache.AddHintProvider(plugin, testHintProvider{event: fwk.ClusterEvent{Resource: fwk.Node, ActionType: fwk.Add}})
		schedulerCache := &SchedulerCache{
			Jobs:                  make(map[api.JobID]*api.JobInfo),
			Nodes:                 make(map[string]*api.NodeInfo),
			unschedulableJobCache: unschedulableCache,
		}
		for _, pod := range pods {
			schedulerCache.AddPod(pod)
		}
		job := schedulerCache.Jobs[jobID]
		if job == nil {
			t.Fatalf("job %s was not created", jobID)
		}
		// AddPod invalidates the Job. Begin a scheduler session after those
		// initial mutations so Record models CloseSession.
		unschedulableCache.BeginSession()
		unschedulableCache.Record(job.Clone(), []unschedulable.Rejection{{
			Plugin: plugin,
			Source: unschedulable.RejectionPredicate,
		}})
		return schedulerCache, unschedulableCache
	}
	isCached := func(cache *SchedulerCache, unschedulableCache *unschedulable.JobCache) bool {
		return len(unschedulableCache.CachedRejections(cache.Jobs[jobID])) > 0
	}

	t.Run("pod add", func(t *testing.T) {
		cache, unschedulableCache := newCache(t, newPod("old"))

		cache.AddPod(newPod("new"))

		if isCached(cache, unschedulableCache) {
			t.Fatal("cached rejection survived adding a task to the same job")
		}
	})

	t.Run("pod delete", func(t *testing.T) {
		deleted := newPod("deleted")
		cache, unschedulableCache := newCache(t, deleted, newPod("kept"))

		cache.DeletePod(deleted)

		if isCached(cache, unschedulableCache) {
			t.Fatal("cached rejection survived deleting a task from the same job")
		}
	})

	t.Run("scheduling property update", func(t *testing.T) {
		oldPod := newPod("pod")
		cache, unschedulableCache := newCache(t, oldPod, newPod("kept"))
		updatedPod := oldPod.DeepCopy()
		updatedPod.Labels = map[string]string{"placement": "new"}

		cache.UpdatePod(oldPod, updatedPod)

		if isCached(cache, unschedulableCache) {
			t.Fatal("cached rejection survived a scheduling-property update to the same job")
		}
	})

	t.Run("terminal transition", func(t *testing.T) {
		oldPod := newPod("pod")
		cache, unschedulableCache := newCache(t, oldPod, newPod("kept"))
		terminalPod := oldPod.DeepCopy()
		terminalPod.Status.Phase = v1.PodSucceeded

		cache.UpdatePod(oldPod, terminalPod)

		if isCached(cache, unschedulableCache) {
			t.Fatal("cached rejection survived a task becoming terminal")
		}
	})

	t.Run("status-only update", func(t *testing.T) {
		oldPod := newPod("pod")
		cache, unschedulableCache := newCache(t, oldPod, newPod("kept"))
		updatedPod := oldPod.DeepCopy()
		updatedPod.Status.PodIP = "10.0.0.1"

		cache.UpdatePod(oldPod, updatedPod)

		if !isCached(cache, unschedulableCache) {
			t.Fatal("status-only update invalidated cached rejection")
		}
	})
}

func TestPodBindingDispatchesAssignedPodAdd(t *testing.T) {
	const plugin = "pod-add-plugin"
	job := api.NewJobInfo("dependent-job")
	jobCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
	jobCache.AddHintProvider(plugin, testHintProvider{
		event: fwk.ClusterEvent{Resource: fwk.Pod, ActionType: fwk.Add},
	})
	jobCache.Record(job, []unschedulable.Rejection{{
		Plugin: plugin,
		Source: unschedulable.RejectionPredicate,
	}})

	schedulerCache := &SchedulerCache{unschedulableJobCache: jobCache}
	oldPod := buildPod("test", "anchor", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), nil, nil)
	newPod := oldPod.DeepCopy()
	newPod.Spec.NodeName = "node-a"

	schedulerCache.handleUnschedulableJobCachePodUpdate(oldPod, newPod)

	if got := jobCache.CachedRejections(job); len(got) != 0 {
		t.Fatalf("cached rejection survived assigned Pod add: %v", got)
	}
}

func TestQueueDeleteDispatchesInternalQueue(t *testing.T) {
	const plugin = "queue-delete-plugin"
	job := api.NewJobInfo("job")
	jobCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
	jobCache.AddHintProvider(plugin, testHintProvider{
		event: fwk.ClusterEvent{Resource: unschedulable.QueueEvent, ActionType: fwk.Delete},
		hintFn: func(_ *api.JobInfo, _ unschedulable.Rejection, oldObj, _ any) (unschedulable.HintResult, error) {
			if _, ok := oldObj.(*scheduling.Queue); ok {
				return unschedulable.HintWakeup, nil
			}
			return unschedulable.HintSkip, nil
		},
	})
	jobCache.Record(job, []unschedulable.Rejection{{
		Plugin: plugin,
		Source: unschedulable.RejectionEnqueue,
	}})

	queue := &schedulingv1.Queue{ObjectMeta: metav1.ObjectMeta{Name: "queue"}}
	schedulerCache := &SchedulerCache{
		Queues:                map[api.QueueID]*api.QueueInfo{"queue": api.NewQueueInfo(&scheduling.Queue{ObjectMeta: queue.ObjectMeta})},
		unschedulableJobCache: jobCache,
	}

	schedulerCache.DeleteQueueV1beta1(queue)

	if got := jobCache.CachedRejections(job); len(got) != 0 {
		t.Fatalf("cached rejection survived Queue delete with internal payload: %v", got)
	}
}

func TestPodJobAssignmentChangeInvalidatesUnschedulableCache(t *testing.T) {
	const (
		namespace = "test"
		plugin    = "plugin"
	)

	tests := []struct {
		name       string
		oldGroup   string
		newGroup   string
		wantCached map[string]bool
	}{
		{
			name:       "pod joins job",
			newGroup:   "job-b",
			wantCached: map[string]bool{"job-b": false},
		},
		{
			name:       "pod leaves job",
			oldGroup:   "job-a",
			wantCached: map[string]bool{"job-a": false},
		},
		{
			name:       "pod moves between jobs",
			oldGroup:   "job-a",
			newGroup:   "job-b",
			wantCached: map[string]bool{"job-a": false, "job-b": false},
		},
		{
			name:       "pod remains in job",
			oldGroup:   "job-a",
			newGroup:   "job-a",
			wantCached: map[string]bool{"job-a": true},
		},
	}

	newPod := func(name, group string) *v1.Pod {
		pod := buildPod(namespace, name, "", v1.PodPending, api.BuildResourceList("1", "1Gi"), nil, nil)
		if group != "" {
			pod.Annotations = map[string]string{schedulingv1.KubeGroupNameAnnotationKey: group}
		}
		return pod
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			jobCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
			jobCache.AddHintProvider(plugin, testHintProvider{event: fwk.ClusterEvent{Resource: fwk.Node, ActionType: fwk.Add}})
			schedulerCache := &SchedulerCache{
				Jobs:                  make(map[api.JobID]*api.JobInfo),
				Nodes:                 make(map[string]*api.NodeInfo),
				unschedulableJobCache: jobCache,
			}

			oldPod := newPod("updated", test.oldGroup)
			schedulerCache.AddPod(oldPod)
			for group := range test.wantCached {
				schedulerCache.AddPod(newPod("kept-"+group, group))
			}

			jobCache.BeginSession()
			for group := range test.wantCached {
				jobID := api.JobID(namespace + "/" + group)
				jobCache.Record(schedulerCache.Jobs[jobID].Clone(), []unschedulable.Rejection{{
					Plugin: plugin,
					Source: unschedulable.RejectionPredicate,
				}})
			}

			updatedPod := oldPod.DeepCopy()
			if test.newGroup == "" {
				delete(updatedPod.Annotations, schedulingv1.KubeGroupNameAnnotationKey)
			} else {
				if updatedPod.Annotations == nil {
					updatedPod.Annotations = make(map[string]string)
				}
				updatedPod.Annotations[schedulingv1.KubeGroupNameAnnotationKey] = test.newGroup
			}
			schedulerCache.UpdatePod(oldPod, updatedPod)

			for group, wantCached := range test.wantCached {
				jobID := api.JobID(namespace + "/" + group)
				gotCached := len(jobCache.CachedRejections(schedulerCache.Jobs[jobID])) > 0
				if gotCached != wantCached {
					t.Errorf("Job %s cached rejection exists = %v, want %v", jobID, gotCached, wantCached)
				}
			}
		})
	}
}

func TestSchedulerCache_DeletePodGroupV1beta1(t *testing.T) {
	namespace := "test"
	owner := buildOwnerReference("j1")

	tests := []struct {
		Name     string
		Pod      *v1.Pod
		Nodes    []*v1.Node
		PodGroup interface{}
		Expected *api.PodGroup
	}{
		{
			Name: "Success Case",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			PodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
		{
			Name: "Error Case: 1 - Wrong Type",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			PodGroup: &schedulingv1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j1",
					Namespace: namespace,
				},
			},
			Expected: &api.PodGroup{
				PodGroup: scheduling.PodGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "j1",
						Namespace: namespace,
					},
				},
			},
		},
		{
			Name: "Error Case: 2 - PodGroup Without Identity",
			Pod:  buildPod(namespace, "p1", "n1", v1.PodRunning, api.BuildResourceList("1000m", "1G"), []metav1.OwnerReference{owner}, make(map[string]string)),
			Nodes: []*v1.Node{
				buildNode("n1", api.BuildResourceList("2000m", "10G", []api.ScalarResource{{Name: "pods", Value: "10"}}...)),
			},
			PodGroup: &schedulingv1.PodGroup{
				Status: schedulingv1.PodGroupStatus{
					Running: int32(1),
				},
			},
			Expected: &api.PodGroup{
				PodGroup: scheduling.PodGroup{
					Status: scheduling.PodGroupStatus{
						Running: int32(1),
					},
				},
			},
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:  make(map[api.JobID]*api.JobInfo),
			Nodes: make(map[string]*api.NodeInfo),
		}

		cache.DeletedJobs = workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())

		for _, n := range test.Nodes {
			cache.AddOrUpdateNode(n)
		}
		test.Pod.Annotations = map[string]string{
			"scheduling.k8s.io/group-name": "j1",
		}
		cache.AddPod(test.Pod)

		cache.AddPodGroupV1beta1(test.PodGroup)

		cache.DeletePodGroupV1beta1(test.PodGroup)
		jobID := api.JobID("test/j1")

		job := cache.Jobs[jobID]

		if test.Expected == nil && job.PodGroup != nil {
			t.Errorf("Expected job  to be: %v but got :%v in case %d", test.Expected, job, i)
		}
	}
}

func TestSchedulerCache_AddQueueV1beta1(t *testing.T) {
	namespace := "test"

	tests := []struct {
		Name     string
		Queue    interface{}
		Expected *scheduling.Queue
	}{
		{
			Name: "Success Case",
			Queue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			Expected: &scheduling.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
		},
		{
			Name: "Error Case: 1 - Wrong Type",
			Queue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:   make(map[api.JobID]*api.JobInfo),
			Nodes:  make(map[string]*api.NodeInfo),
			Queues: make(map[api.QueueID]*api.QueueInfo)}

		cache.AddQueueV1beta1(test.Queue)

		queue := cache.Queues["q1"]

		if test.Expected != nil && queue != nil && queue.Queue != nil && (queue.Queue.Namespace != test.Expected.Namespace || queue.Queue.Name != test.Expected.Name) {
			t.Errorf("Expected: %v but got: %v in case %d", test.Expected, queue.Queue, i)
		}
	}
}

func TestSchedulerCache_UpdateQueueV1beta1(t *testing.T) {
	namespace := "test"

	tests := []struct {
		Name     string
		OldQueue interface{}
		NewQueue interface{}
		Expected *scheduling.Queue
	}{
		{
			Name: "Success Case",
			OldQueue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			NewQueue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1-updated",
					Namespace: namespace,
				},
			},
			Expected: &scheduling.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1-updated",
					Namespace: namespace,
				},
			},
		},
		{
			Name: "Error Case: 1 - Wrong Type(OldQueue)",
			OldQueue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			NewQueue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1-updated",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
		{
			Name: "Error Case: 2 - Wrong Type(NewQueue)",
			OldQueue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			NewQueue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1-updated",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:   make(map[api.JobID]*api.JobInfo),
			Nodes:  make(map[string]*api.NodeInfo),
			Queues: make(map[api.QueueID]*api.QueueInfo),
		}

		cache.UpdateQueueV1beta1(test.OldQueue, test.NewQueue)

		queue := cache.Queues["q1-updated"]

		if test.Expected != nil && queue != nil && queue.Queue != nil && (queue.Queue.Namespace != test.Expected.Namespace || queue.Queue.Name != test.Expected.Name) {
			t.Errorf("Expected: %v but got: %v in case %d", test.Expected, queue.Queue, i)
		}
	}
}

func TestSchedulerCache_DeleteQueueV1beta1(t *testing.T) {
	namespace := "test"

	tests := []struct {
		Name     string
		Queue    interface{}
		Expected *scheduling.Queue
	}{
		{
			Name: "Success Case",
			Queue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			Expected: &scheduling.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
		},
		{
			Name: "Error Case: 1 - Wrong Type",
			Queue: &schedulingv1.Queue{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "q1",
					Namespace: namespace,
				},
			},
			Expected: nil,
		},
	}

	for i, test := range tests {
		cache := &SchedulerCache{
			Jobs:   make(map[api.JobID]*api.JobInfo),
			Nodes:  make(map[string]*api.NodeInfo),
			Queues: make(map[api.QueueID]*api.QueueInfo),
		}

		cache.AddQueueV1beta1(test.Queue)
		cache.DeleteQueueV1beta1(test.Queue)

		queue := cache.Queues["q1"]

		if test.Expected == nil && queue != nil {
			t.Errorf("Expected: %v but got: %v in case %d", test.Expected, queue, i)
		}

		if test.Expected != nil && queue != nil && queue.Queue != nil && (queue.Queue.Namespace != test.Expected.Namespace || queue.Queue.Name != test.Expected.Name) {
			t.Errorf("Expected: %v but got: %v in case %d", test.Expected, queue.Queue, i)
		}
	}
}

func TestSchedulerCache_NamespaceQueueIdentityIsNamespaced(t *testing.T) {
	sc := &SchedulerCache{Queues: make(map[api.QueueID]*api.QueueInfo)}
	clusterQueue := &schedulingv1.Queue{ObjectMeta: metav1.ObjectMeta{Name: "shared"}}
	first := &schedulingv1.NamespaceQueue{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "shared"},
		Spec:       schedulingv1.NamespaceQueueSpec{Parent: "cluster/default"},
	}
	second := &schedulingv1.NamespaceQueue{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "shared"},
		Spec:       schedulingv1.NamespaceQueueSpec{Parent: "cluster/default"},
	}

	sc.AddQueueV1beta1(clusterQueue)
	sc.AddNamespaceQueueV1beta1(first)
	sc.AddNamespaceQueueV1beta1(second)

	if len(sc.Queues) != 3 {
		t.Fatalf("queue count = %d, want 3", len(sc.Queues))
	}
	if sc.Queues[api.QueueID("shared")] == nil {
		t.Fatal("cluster Queue identity was not preserved")
	}
	if sc.Queues[api.NamespaceQueueID("team-a", "shared")] == nil ||
		sc.Queues[api.NamespaceQueueID("team-b", "shared")] == nil {
		t.Fatal("same-name NamespaceQueues were not stored under independent IDs")
	}

	sc.DeleteNamespaceQueueV1beta1(first)
	if sc.Queues[api.NamespaceQueueID("team-a", "shared")] != nil {
		t.Fatal("deleted NamespaceQueue remained in cache")
	}
	if sc.Queues[api.NamespaceQueueID("team-b", "shared")] == nil {
		t.Fatal("deleting one NamespaceQueue removed another namespace's queue")
	}
	if sc.Queues[api.QueueID("shared")] == nil {
		t.Fatal("deleting a NamespaceQueue removed the cluster Queue")
	}
}

func TestSchedulerCache_SyncNode(t *testing.T) {
	n1 := util.BuildNode("n1", nil, map[string]string{"label-key": "label-value"})
	expectedNodeInfo := schedulingapi.NewNodeInfo(n1)
	expectedNodeInfo.State.Phase = schedulingapi.Ready

	tests := []struct {
		name          string
		cache         SchedulerCache
		nodes         []*v1.Node
		nodeName      string
		nodeSelector  map[string]sets.Empty
		expectedNodes map[string]*schedulingapi.NodeInfo
		wantErr       bool
	}{
		{
			name:          "Node not exists",
			nodeName:      "n1",
			expectedNodes: map[string]*schedulingapi.NodeInfo{},
			wantErr:       true,
		},
		{
			name: "Node added to cache",
			nodes: []*v1.Node{
				util.BuildNode("n1", nil, map[string]string{"label-key": "label-value"}),
				util.BuildNode("n2", nil, map[string]string{"label-key": "label-value"})},
			nodeName: "n1",
			nodeSelector: map[string]sets.Empty{
				"label-key:label-value": {},
			},
			expectedNodes: map[string]*schedulingapi.NodeInfo{"n1": expectedNodeInfo},
			wantErr:       false,
		},
		{
			name: "Node not added to cache",
			nodes: []*v1.Node{
				util.BuildNode("n1", nil, map[string]string{}),
				util.BuildNode("n2", nil, map[string]string{})},
			nodeName: "n1",
			nodeSelector: map[string]sets.Empty{
				"label-key:label-value": {},
			},
			expectedNodes: map[string]*schedulingapi.NodeInfo{},
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			for _, node := range tt.nodes {
				sc.nodeInformer.Informer().GetIndexer().Add(node)
			}
			sc.nodeSelectorLabels = tt.nodeSelector

			if err := sc.SyncNode(tt.nodeName); (err != nil) != tt.wantErr {
				t.Errorf("SyncNode() error = %v, wantErr %v", err, tt.wantErr)
			}

			actualNodes := make(map[string]*schedulingapi.NodeInfo)
			for n, i := range sc.Nodes {
				actualNodes[n] = i
			}
			assert.Equal(t, tt.expectedNodes, actualNodes)
		})
	}
}

func TestSchedulerCache_AddHyperNode(t *testing.T) {
	exactSelector := "exact"
	s5 := schedulingapi.BuildHyperNode("s5", 2, []schedulingapi.MemberConfig{
		{"s2", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s3", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s4 := schedulingapi.BuildHyperNode("s4", 2, []schedulingapi.MemberConfig{
		{"s0", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s1", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s3 := schedulingapi.BuildHyperNode("s3", 1, []schedulingapi.MemberConfig{
		{"node-6", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-7", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s1 := schedulingapi.BuildHyperNode("s1", 1, []schedulingapi.MemberConfig{
		{"node-2", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-3", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s2 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s0 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	initialHyperNodes0 := []*topologyv1alpha1.HyperNode{s5, s0, s4, s3, s1, s2}

	regexSelector := "regex"
	s00 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s10 := schedulingapi.BuildHyperNode("s1", 1, []schedulingapi.MemberConfig{
		{"node-[2-3]", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
	})
	s20 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"^prefix", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
	})
	initialHyperNodes1 := []*topologyv1alpha1.HyperNode{s5, s00, s4, s3, s10, s20}
	s6 := schedulingapi.BuildHyperNode("s6", 3, []schedulingapi.MemberConfig{
		{"s4", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s5", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	tests := []struct {
		name                        string
		nodes                       []*v1.Node
		initialHyperNodes           []*topologyv1alpha1.HyperNode
		hypeNodesToAdd              []*topologyv1alpha1.HyperNode
		expectedHyperNodesSetByTier map[int]sets.Set[string]
		expectedRealNodesSet        map[string]sets.Set[string]
		expectedParentMap           map[string]string
		expectedHyperNodesInfo      map[string]string
		ready                       bool
	}{
		{
			name:              "Add hyperNodes with exact match",
			initialHyperNodes: initialHyperNodes0,
			hypeNodesToAdd:    []*topologyv1alpha1.HyperNode{s6},
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
				"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
		{
			name: "Add hyperNodes with regex match",
			nodes: []*v1.Node{
				util.BuildNode("node-0", nil, nil),
				util.BuildNode("node-1", nil, nil),
				util.BuildNode("node-2", nil, nil),
				util.BuildNode("node-3", nil, nil),
				util.BuildNode("prefix-0", nil, nil),
				util.BuildNode("prefix-1", nil, nil),
			},
			initialHyperNodes: initialHyperNodes1,
			hypeNodesToAdd:    []*topologyv1alpha1.HyperNode{s6},
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("prefix-0", "prefix-1"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-6", "node-7", "prefix-0", "prefix-1"),
				"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-6", "node-7", "prefix-0", "prefix-1"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
		{
			name:              "Add hyperNodes with two trees",
			initialHyperNodes: initialHyperNodes0,
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: ",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: ",
			},
			ready: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			// Add some initialNodes to match regex selector.
			for _, node := range tt.nodes {
				sc.nodeInformer.Informer().GetIndexer().Add(node)
			}
			for _, hyperNode := range tt.initialHyperNodes {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}
			for _, hyperNode := range tt.hypeNodesToAdd {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}
			assert.Equal(t, tt.expectedHyperNodesSetByTier, sc.HyperNodesInfo.HyperNodesSetByTier())
			assert.Equal(t, tt.expectedRealNodesSet, sc.HyperNodesInfo.RealNodesSet())
			actualHyperNodes := sc.HyperNodesInfo.HyperNodesInfo()
			assert.Equal(t, tt.expectedHyperNodesInfo, actualHyperNodes)
			assert.Equal(t, tt.ready, sc.HyperNodesInfo.Ready())
		})
	}
}

func TestSchedulerCache_Delete_Then_AddBack(t *testing.T) {
	exactSelector := "exact"

	s5 := schedulingapi.BuildHyperNode("s5", 2, []schedulingapi.MemberConfig{
		{"s2", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s3", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s4 := schedulingapi.BuildHyperNode("s4", 2, []schedulingapi.MemberConfig{
		{"s0", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s1", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s3 := schedulingapi.BuildHyperNode("s3", 1, []schedulingapi.MemberConfig{
		{"node-6", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-7", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s1 := schedulingapi.BuildHyperNode("s1", 1, []schedulingapi.MemberConfig{
		{"node-2", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-3", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s2 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s0 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s6 := schedulingapi.BuildHyperNode("s6", 3, []schedulingapi.MemberConfig{
		{"s4", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s5", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	initialHyperNodes := []*topologyv1alpha1.HyperNode{s6, s5, s0, s4, s3, s1, s2}

	tests := []struct {
		name                        string
		nodes                       []*v1.Node
		initialHyperNodes           []*topologyv1alpha1.HyperNode
		hypeNodesToDelete           []*topologyv1alpha1.HyperNode
		expectedHyperNodesSetByTier map[int]sets.Set[string]
		expectedRealNodesSet        map[string]sets.Set[string]
		expectedParentMap           map[string]string
		expectedHyperNodesInfo      map[string]string
		ready                       bool
	}{
		{
			name:              "Delete hyperNode and then add it back",
			initialHyperNodes: initialHyperNodes,
			hypeNodesToDelete: []*topologyv1alpha1.HyperNode{s0},
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
				"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-7"),
			},
			expectedParentMap: map[string]string{
				"s0": "s4",
				"s1": "s4",
				"s2": "s5",
				"s3": "s5",
				"s4": "s6",
				"s5": "s6",
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			// Add some nodes to match regex selector.
			for _, node := range tt.nodes {
				assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Add(node))
			}
			for _, hyperNode := range tt.initialHyperNodes {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}
			for _, hyperNode := range tt.hypeNodesToDelete {
				assert.NoError(t, sc.deleteHyperNode(hyperNode.Name))
			}
			log.Println("begin add...")
			// add it back.
			for _, hyperNode := range tt.hypeNodesToDelete {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}
			assert.Equal(t, tt.expectedHyperNodesSetByTier, sc.HyperNodesInfo.HyperNodesSetByTier())
			assert.Equal(t, tt.expectedRealNodesSet, sc.HyperNodesInfo.RealNodesSet())
			actualHyperNodes := sc.HyperNodesInfo.HyperNodesInfo()
			assert.Equal(t, tt.expectedHyperNodesInfo, actualHyperNodes)
			assert.Equal(t, tt.ready, sc.HyperNodesInfo.Ready())
		})
	}
}

func TestSchedulerCache_UpdateHyperNode(t *testing.T) {
	exactSelector := "exact"
	regexSelector := "regex"

	s0 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s1 := schedulingapi.BuildHyperNode("s1", 1, []schedulingapi.MemberConfig{
		{"node-2", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-3", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s2 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s3 := schedulingapi.BuildHyperNode("s3", 1, []schedulingapi.MemberConfig{
		{"node-6", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-7", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s4 := schedulingapi.BuildHyperNode("s4", 2, []schedulingapi.MemberConfig{
		{"s0", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s1", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})

	s5 := schedulingapi.BuildHyperNode("s5", 2, []schedulingapi.MemberConfig{
		{"s2", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s3", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s6 := schedulingapi.BuildHyperNode("s6", 3,
		[]schedulingapi.MemberConfig{
			{"s4", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
			{"s5", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		})
	initialHyperNodes := []*topologyv1alpha1.HyperNode{s0, s1, s2, s3, s4, s5, s6}

	tests := []struct {
		name                        string
		nodes                       []*v1.Node
		initialHyperNodes           []*topologyv1alpha1.HyperNode
		hyperNodesToUpdated         []*topologyv1alpha1.HyperNode
		expectedHyperNodesSetByTier []map[int]sets.Set[string]
		expectedRealNodesSet        []map[string]sets.Set[string]
		expectedHyperNodesInfo      []map[string]string
		ready                       bool
	}{
		{
			name:              "Update non-leaf hyperNode's members",
			initialHyperNodes: initialHyperNodes,
			hyperNodesToUpdated: []*topologyv1alpha1.HyperNode{
				// first remove s2 from s5.
				schedulingapi.BuildHyperNode("s5", 2, []schedulingapi.MemberConfig{
					{"s3", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
				}),
				// second add s2 to s4.
				schedulingapi.BuildHyperNode("s4", 2, []schedulingapi.MemberConfig{
					{"s0", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
					{"s1", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
					{"s2", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
				}),
			},
			expectedHyperNodesSetByTier: []map[int]sets.Set[string]{
				{
					1: sets.New[string]("s0", "s1", "s2", "s3"),
					2: sets.New[string]("s4", "s5"),
					3: sets.New[string]("s6"),
				},
				{
					1: sets.New[string]("s0", "s1", "s2", "s3"),
					2: sets.New[string]("s4", "s5"),
					3: sets.New[string]("s6"),
				},
			},
			expectedRealNodesSet: []map[string]sets.Set[string]{
				{
					"s0": sets.New[string]("node-0", "node-1"),
					"s1": sets.New[string]("node-2", "node-3"),
					"s2": sets.New[string]("node-4", "node-5"),
					"s3": sets.New[string]("node-6", "node-7"),
					"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
					"s5": sets.New[string]("node-6", "node-7"),
					"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-6", "node-7"),
				},
				{
					"s0": sets.New[string]("node-0", "node-1"),
					"s1": sets.New[string]("node-2", "node-3"),
					"s2": sets.New[string]("node-4", "node-5"),
					"s3": sets.New[string]("node-6", "node-7"),
					"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5"),
					"s5": sets.New[string]("node-6", "node-7"),
					"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-7"),
				},
			},
			expectedHyperNodesInfo: []map[string]string{
				{
					"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
					"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
					"s2": "Name: s2, Tier: 1, TierName: , Parent: ",
					"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
					"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
					"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
					"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
				},
				{
					"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
					"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
					"s2": "Name: s2, Tier: 1, TierName: , Parent: s4",
					"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
					"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
					"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
					"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
				},
			},
			ready: true,
		},
		{
			name:              "Remove hyperNode s3's members node-6 and node-7.",
			initialHyperNodes: initialHyperNodes,
			hyperNodesToUpdated: []*topologyv1alpha1.HyperNode{
				schedulingapi.BuildHyperNode("s3", 1, []schedulingapi.MemberConfig{}),
			},
			expectedHyperNodesSetByTier: []map[int]sets.Set[string]{
				{
					1: sets.New[string]("s0", "s1", "s2", "s3"),
					2: sets.New[string]("s4", "s5"),
					3: sets.New[string]("s6"),
				},
			},
			expectedRealNodesSet: []map[string]sets.Set[string]{
				{
					"s0": sets.New[string]("node-0", "node-1"),
					"s1": sets.New[string]("node-2", "node-3"),
					"s2": sets.New[string]("node-4", "node-5"),

					"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
					"s5": sets.New[string]("node-4", "node-5"),
					"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5"),
				},
			},
			expectedHyperNodesInfo: []map[string]string{
				{
					"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
					"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
					"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
					"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
					"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
					"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
					"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
				},
			},
			ready: true,
		},
		{
			name: "Update hyperNode s2's members to regex match",
			nodes: []*v1.Node{
				util.BuildNode("4-suffix", nil, nil),
				util.BuildNode("5-suffix", nil, nil),
			},
			initialHyperNodes: initialHyperNodes,
			hyperNodesToUpdated: []*topologyv1alpha1.HyperNode{
				schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
					{"-suffix", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
				}),
			},
			expectedHyperNodesSetByTier: []map[int]sets.Set[string]{
				{
					1: sets.New[string]("s0", "s1", "s2", "s3"),
					2: sets.New[string]("s4", "s5"),
					3: sets.New[string]("s6"),
				},
			},
			expectedRealNodesSet: []map[string]sets.Set[string]{
				{
					"s0": sets.New[string]("node-0", "node-1"),
					"s1": sets.New[string]("node-2", "node-3"),
					"s2": sets.New[string]("4-suffix", "5-suffix"),
					"s3": sets.New[string]("node-6", "node-7"),
					"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
					"s5": sets.New[string]("4-suffix", "5-suffix", "node-6", "node-7"),
					"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "4-suffix", "5-suffix", "node-6", "node-7"),
				},
			},
			expectedHyperNodesInfo: []map[string]string{
				{
					"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
					"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
					"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
					"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
					"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
					"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
					"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
				},
			},
			ready: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			// Add some initialNodes to match regex selector.
			for _, node := range tt.nodes {
				sc.nodeInformer.Informer().GetIndexer().Add(node)
			}
			for _, hyperNode := range tt.initialHyperNodes {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}

			log.Println("begin update...")
			// compare the result by index as we have updated multi hyperNodes.
			for i, hyperNode := range tt.hyperNodesToUpdated {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
				assert.Equal(t, tt.expectedHyperNodesSetByTier[i], sc.HyperNodesInfo.HyperNodesSetByTier())
				assert.Equal(t, tt.expectedRealNodesSet[i], sc.HyperNodesInfo.RealNodesSet(), "RealNodesSet mismatch, index %d", i)
				actualHyperNodes := sc.HyperNodesInfo.HyperNodesInfo()
				assert.Equal(t, tt.expectedHyperNodesInfo[i], actualHyperNodes)
				assert.Equal(t, tt.ready, sc.HyperNodesInfo.Ready())
			}
		})
	}
}

func TestSchedulerCache_DeleteHyperNode(t *testing.T) {
	selector := "exact"
	s0 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, selector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, selector, nil},
	})
	s1 := schedulingapi.BuildHyperNode("s1", 1, []schedulingapi.MemberConfig{
		{"node-2", topologyv1alpha1.MemberTypeNode, selector, nil},
		{"node-3", topologyv1alpha1.MemberTypeNode, selector, nil},
	})
	s2 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, selector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, selector, nil},
	})
	s3 := schedulingapi.BuildHyperNode("s3", 1, []schedulingapi.MemberConfig{
		{"node-6", topologyv1alpha1.MemberTypeNode, selector, nil},
		{"node-7", topologyv1alpha1.MemberTypeNode, selector, nil},
	})
	s4 := schedulingapi.BuildHyperNode("s4", 2, []schedulingapi.MemberConfig{
		{"s0", topologyv1alpha1.MemberTypeHyperNode, selector, nil},
		{"s1", topologyv1alpha1.MemberTypeHyperNode, selector, nil},
	})
	s5 := schedulingapi.BuildHyperNode("s5", 2, []schedulingapi.MemberConfig{
		{"s2", topologyv1alpha1.MemberTypeHyperNode, selector, nil},
		{"s3", topologyv1alpha1.MemberTypeHyperNode, selector, nil},
	})
	s6 := schedulingapi.BuildHyperNode("s6", 3, []schedulingapi.MemberConfig{
		{"s4", topologyv1alpha1.MemberTypeHyperNode, selector, nil},
		{"s5", topologyv1alpha1.MemberTypeHyperNode, selector, nil},
	})
	initialHyperNodes := []*topologyv1alpha1.HyperNode{s0, s1, s2, s3, s4, s5, s6}

	tests := []struct {
		name                        string
		initialHyperNodes           []*topologyv1alpha1.HyperNode
		hyperNodesToDelete          *topologyv1alpha1.HyperNode
		expectedHyperNodesSetByTier map[int]sets.Set[string]
		expectedRealNodesSet        map[string]sets.Set[string]
		expectedHyperNodesInfo      map[string]string
		ready                       bool
	}{
		{
			name:               "Delete non-leaf hyperNode s4",
			initialHyperNodes:  initialHyperNodes,
			hyperNodesToDelete: s4,
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
				"s6": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: ",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: ",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
		{
			name:               "Delete leaf hyperNode s0",
			initialHyperNodes:  initialHyperNodes,
			hyperNodesToDelete: s0,
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
				"s6": sets.New[string]("node-2", "node-3", "node-4", "node-5", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
		{
			name:               "Delete root hyperNode s6",
			initialHyperNodes:  initialHyperNodes,
			hyperNodesToDelete: s6,
			expectedHyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: ",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: ",
			},
			ready: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			for _, hyperNode := range tt.initialHyperNodes {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}

			log.Println("begin delete...")
			assert.NoError(t, sc.deleteHyperNode(tt.hyperNodesToDelete.Name))
			assert.Equal(t, tt.expectedHyperNodesSetByTier, sc.HyperNodesInfo.HyperNodesSetByTier())
			assert.Equal(t, tt.expectedRealNodesSet, sc.HyperNodesInfo.RealNodesSet(), "RealNodesSet mismatch")
			actualHyperNodes := sc.HyperNodesInfo.HyperNodesInfo()
			assert.Equal(t, tt.expectedHyperNodesInfo, actualHyperNodes)
			assert.Equal(t, tt.ready, sc.HyperNodesInfo.Ready())
		})
	}
}

func TestSchedulerCache_RequeuesHyperNodeClaimWhenParentReleasesChild(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "update"
		if deleting {
			name = "delete"
		}
		t.Run(name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			t.Cleanup(sc.hyperNodesQueue.ShutDown)
			store := sc.hyperNodeInformer.Informer().GetIndexer()
			rack := schedulingapi.BuildHyperNode("rack", 1, []schedulingapi.MemberConfig{
				{Name: "worker", Type: topologyv1alpha1.MemberTypeNode, Selector: "exact"},
			})
			members := []schedulingapi.MemberConfig{
				{Name: rack.Name, Type: topologyv1alpha1.MemberTypeHyperNode, Selector: "exact"},
			}
			oldParent := schedulingapi.BuildHyperNode("old-spine", 2, members)
			newParent := schedulingapi.BuildHyperNode("new-spine", 2, members)
			oldParent.CreationTimestamp = metav1.NewTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
			newParent.CreationTimestamp = metav1.NewTime(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
			for _, hn := range []*topologyv1alpha1.HyperNode{rack, oldParent, newParent} {
				require.NoError(t, store.Add(hn))
			}
			require.NoError(t, sc.SyncHyperNode("hyperNode/"+rack.Name))
			require.NoError(t, sc.SyncHyperNode("hyperNode/"+oldParent.Name))
			require.ErrorContains(t, sc.SyncHyperNode("hyperNode/"+newParent.Name), "already has a parent")
			assert.True(t, sc.HyperNodesInfo.Ready())
			assert.Nil(t, sc.HyperNodesInfo.HyperNode(newParent.Name))
			assert.Equal(t, oldParent.Name, sc.HyperNodesInfo.HyperNodes()[rack.Name].Parent)

			if deleting {
				require.NoError(t, store.Delete(oldParent))
			} else {
				released := schedulingapi.BuildHyperNode(oldParent.Name, 2, []schedulingapi.MemberConfig{
					{Name: "other-rack", Type: topologyv1alpha1.MemberTypeHyperNode, Selector: "exact"},
				})
				require.NoError(t, store.Update(released))
			}
			require.NoError(t, sc.SyncHyperNode("hyperNode/"+oldParent.Name))
			require.Equal(t, 1, sc.hyperNodesQueue.Len())
			item, shutdown := sc.hyperNodesQueue.Get()
			require.False(t, shutdown)
			defer sc.hyperNodesQueue.Done(item)
			assert.Equal(t, "hyperNode/"+newParent.Name, item.Object)

			require.NoError(t, sc.SyncHyperNode(item.Object))
			assert.True(t, sc.HyperNodesInfo.Ready())
			assert.Equal(t, newParent.Name, sc.HyperNodesInfo.HyperNodes()[rack.Name].Parent)
			assert.Equal(t, sets.New("worker"), sc.HyperNodesInfo.RealNodesSet()[newParent.Name])
		})
	}
}

func TestSchedulerCache_SyncHyperNode(t *testing.T) {
	exactSelector := "exact"
	regexSelector := "regex"
	s6 := schedulingapi.BuildHyperNode("s6", 3, []schedulingapi.MemberConfig{
		{"s4", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s5", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s5 := schedulingapi.BuildHyperNode("s5", 2, []schedulingapi.MemberConfig{
		{"s2", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s3", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s4 := schedulingapi.BuildHyperNode("s4", 2, []schedulingapi.MemberConfig{
		{"s0", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
		{"s1", topologyv1alpha1.MemberTypeHyperNode, exactSelector, nil},
	})
	s3 := schedulingapi.BuildHyperNode("s3", 1, []schedulingapi.MemberConfig{
		{"node-6", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-7", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s2 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s20 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-9", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
	})
	s21 := schedulingapi.BuildHyperNode("s2", 1, []schedulingapi.MemberConfig{
		{"node-4", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-5", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
	})
	s1 := schedulingapi.BuildHyperNode("s1", 1, []schedulingapi.MemberConfig{
		{"node-2", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-3", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s0 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
	})
	s00 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-0", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"node-1", topologyv1alpha1.MemberTypeNode, exactSelector, nil},
		{"^prefix", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
	})
	s01 := schedulingapi.BuildHyperNode("s0", 1, []schedulingapi.MemberConfig{
		{"node-[01]", topologyv1alpha1.MemberTypeNode, regexSelector, nil},
	})
	initialHyperNodes0 := []*topologyv1alpha1.HyperNode{s5, s0, s4, s3, s1, s2, s6}
	initialHyperNodes1 := []*topologyv1alpha1.HyperNode{s5, s00, s4, s3, s1, s20, s6}
	initialHyperNodes2 := []*topologyv1alpha1.HyperNode{s5, s01, s4, s3, s1, s21, s6}
	tests := []struct {
		name                         string
		initialNodes                 []*v1.Node
		nodeToAdd                    []*v1.Node
		nodeToDelete                 []*v1.Node
		initialHyperNodes            []*topologyv1alpha1.HyperNode
		expectedHyperNodesListByTier map[int]sets.Set[string]
		expectedRealNodesSet         map[string]sets.Set[string]
		expectedHyperNodesInfo       map[string]string
		ready                        bool
	}{
		{
			name: "leaf HyperNode member with exact selector, no need to update",
			initialNodes: []*v1.Node{
				buildNode("node-0", nil),
				buildNode("node-1", nil),
				buildNode("node-2", nil),
				buildNode("node-3", nil),
				buildNode("node-4", nil),
				buildNode("node-5", nil),
				buildNode("node-6", nil),
				buildNode("node-7", nil),
			},
			initialHyperNodes: initialHyperNodes0,
			nodeToAdd:         []*v1.Node{buildNode("node-8", nil)},
			expectedHyperNodesListByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7"),
				"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
		{
			name: "update hyperNode when new node added and matched",
			initialNodes: []*v1.Node{
				buildNode("node-0", nil),
				buildNode("node-1", nil),
				buildNode("node-2", nil),
				buildNode("node-3", nil),
				buildNode("node-4", nil),
				buildNode("node-5", nil),
				buildNode("node-6", nil),
				buildNode("node-7", nil),
			},
			initialHyperNodes: initialHyperNodes1,
			nodeToAdd: []*v1.Node{
				buildNode("prefix-node-8", nil),
				buildNode("node-9", nil),
			},
			expectedHyperNodesListByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-0", "node-1", "prefix-node-8"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4", "node-5", "node-9"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-0", "node-1", "node-2", "node-3", "prefix-node-8"),
				"s5": sets.New[string]("node-4", "node-5", "node-6", "node-7", "node-9"),
				"s6": sets.New[string]("node-0", "node-1", "node-2", "node-3", "node-4", "node-5", "node-6", "node-7", "prefix-node-8", "node-9"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
		{
			name: "update hyperNode when new node deleted",
			initialNodes: []*v1.Node{
				buildNode("node-0", nil),
				buildNode("node-1", nil),
				buildNode("node-2", nil),
				buildNode("node-3", nil),
				buildNode("node-4", nil),
				buildNode("node-5", nil),
				buildNode("node-6", nil),
				buildNode("node-7", nil),
			},
			initialHyperNodes: initialHyperNodes2,
			nodeToDelete: []*v1.Node{
				buildNode("node-0", nil),
				buildNode("node-5", nil),
			},
			expectedHyperNodesListByTier: map[int]sets.Set[string]{
				1: sets.New[string]("s0", "s1", "s2", "s3"),
				2: sets.New[string]("s4", "s5"),
				3: sets.New[string]("s6"),
			},
			expectedRealNodesSet: map[string]sets.Set[string]{
				"s0": sets.New[string]("node-1"),
				"s1": sets.New[string]("node-2", "node-3"),
				"s2": sets.New[string]("node-4"),
				"s3": sets.New[string]("node-6", "node-7"),
				"s4": sets.New[string]("node-1", "node-2", "node-3"),
				"s5": sets.New[string]("node-4", "node-6", "node-7"),
				"s6": sets.New[string]("node-1", "node-2", "node-3", "node-4", "node-6", "node-7"),
			},
			expectedHyperNodesInfo: map[string]string{
				"s0": "Name: s0, Tier: 1, TierName: , Parent: s4",
				"s1": "Name: s1, Tier: 1, TierName: , Parent: s4",
				"s2": "Name: s2, Tier: 1, TierName: , Parent: s5",
				"s3": "Name: s3, Tier: 1, TierName: , Parent: s5",
				"s4": "Name: s4, Tier: 2, TierName: , Parent: s6",
				"s5": "Name: s5, Tier: 2, TierName: , Parent: s6",
				"s6": "Name: s6, Tier: 3, TierName: , Parent: ",
			},
			ready: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			// Add some initialNodes to match regex selector.
			for _, node := range tt.initialNodes {
				assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Add(node))
			}
			for _, hyperNode := range tt.initialHyperNodes {
				assert.NoError(t, sc.updateHyperNode(hyperNode))
			}

			for _, node := range tt.nodeToAdd {
				assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Add(node))
				name := "node/" + node.Name
				assert.NoError(t, sc.SyncHyperNode(name))
			}
			for _, node := range tt.nodeToDelete {
				assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Delete(node))
				name := "node/" + node.Name
				assert.NoError(t, sc.SyncHyperNode(name))
			}

			assert.Equal(t, tt.expectedHyperNodesListByTier, sc.HyperNodesInfo.HyperNodesSetByTier())
			assert.Equal(t, tt.expectedRealNodesSet, sc.HyperNodesInfo.RealNodesSet())
			actualHyperNodes := sc.HyperNodesInfo.HyperNodesInfo()
			assert.Equal(t, tt.expectedHyperNodesInfo, actualHyperNodes)
			assert.Equal(t, tt.ready, sc.HyperNodesInfo.Ready())
		})
	}
}

func TestSchedulerCache_SyncHyperNode_LabelMembershipMoveAndDelete(t *testing.T) {
	sc := NewDefaultMockSchedulerCache("volcano")
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-0",
		Labels: map[string]string{"rack": "a"},
	}}
	assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Add(node))

	rackA := schedulingapi.BuildHyperNode("rack-a", 1, []schedulingapi.MemberConfig{{
		Type:     topologyv1alpha1.MemberTypeNode,
		Selector: "label",
		LabelSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"rack": "a"},
		},
	}})
	rackB := schedulingapi.BuildHyperNode("rack-b", 1, []schedulingapi.MemberConfig{{
		Type:     topologyv1alpha1.MemberTypeNode,
		Selector: "label",
		LabelSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"rack": "b"},
		},
	}})
	root := schedulingapi.BuildHyperNode("root", 2, []schedulingapi.MemberConfig{
		{Name: "rack-a", Type: topologyv1alpha1.MemberTypeHyperNode, Selector: "exact"},
		{Name: "rack-b", Type: topologyv1alpha1.MemberTypeHyperNode, Selector: "exact"},
	})
	for _, hyperNode := range []*topologyv1alpha1.HyperNode{rackA, rackB, root} {
		assert.NoError(t, sc.updateHyperNode(hyperNode))
	}
	assert.Equal(t, sets.New("node-0"), sc.HyperNodesInfo.RealNodesSet()["rack-a"])
	assert.Empty(t, sc.HyperNodesInfo.RealNodesSet()["rack-b"])

	// Move the Node from rack-a to rack-b. Sync receives only the current Node
	// name, so it must use cached membership to rebuild the old rack as well as
	// the selector match to rebuild the new rack.
	moved := node.DeepCopy()
	moved.Labels = map[string]string{"rack": "b"}
	assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Update(moved))
	generationBeforeMove := sc.HyperNodesInfo.Generation()
	assert.NoError(t, sc.SyncHyperNode("node/"+moved.Name))
	afterMove := sc.HyperNodesInfo.RealNodesSet()
	assert.Empty(t, afterMove["rack-a"])
	assert.Equal(t, sets.New("node-0"), afterMove["rack-b"])
	assert.Greater(t, sc.HyperNodesInfo.Generation(), generationBeforeMove)

	// Once the Node has been deleted, label matching cannot query it from the
	// lister. Historical membership must still cause rack-b to be rebuilt.
	assert.NoError(t, sc.nodeInformer.Informer().GetIndexer().Delete(moved))
	generationBeforeDelete := sc.HyperNodesInfo.Generation()
	assert.NoError(t, sc.SyncHyperNode("node/"+moved.Name))
	afterDelete := sc.HyperNodesInfo.RealNodesSet()
	assert.Empty(t, afterDelete["rack-a"])
	assert.Empty(t, afterDelete["rack-b"])
	assert.Empty(t, afterDelete["root"])
	assert.Greater(t, sc.HyperNodesInfo.Generation(), generationBeforeDelete)
}

// --- helpers shared with cache_test.go numa tests ---

func newCacheWithNodes(names ...string) *SchedulerCache {
	sc := &SchedulerCache{
		Nodes: make(map[string]*schedulingapi.NodeInfo),
		Jobs:  make(map[schedulingapi.JobID]*schedulingapi.JobInfo),
	}
	for _, n := range names {
		sc.Nodes[n] = schedulingapi.NewNodeInfo(buildNode(n, nil))
	}
	return sc
}

func resSets(cpuSet string) schedulingapi.ResNumaSets {
	return schedulingapi.ResNumaSets{"cpu": mustParseCPUSet(cpuSet)}
}

func mustParseCPUSet(s string) cpuset.CPUSet {
	c, err := cpuset.Parse(s)
	if err != nil {
		panic(err)
	}
	return c
}

// podMetaFrom returns the PodMeta matching buildPod's UID convention so we look
// up the same key that clearUnassignedNumaTask derives from the pod.
func podMetaFrom(pod *v1.Pod) schedulingapi.PodMeta {
	return schedulingapi.PodMeta{UID: pod.UID, Name: pod.Name, Namespace: pod.Namespace}
}

// seedUnassignedNumaPods installs entries the way reserveBindNumaResources does,
// including the node index that cleanup paths iterate.
func seedUnassignedNumaPods(sc *SchedulerCache, nodeName string, entries map[schedulingapi.PodMeta]schedulingapi.ResNumaSets) {
	sc.Nodes[nodeName].UnassignedNumaPods = entries
	if len(entries) == 0 {
		return
	}
	if sc.nodesWithUnassignedNumaPods == nil {
		sc.nodesWithUnassignedNumaPods = sets.New[string]()
	}
	sc.nodesWithUnassignedNumaPods.Insert(nodeName)
}

func TestClearUnassignedNumaTask_RemovesEntry(t *testing.T) {
	sc := newCacheWithNodes("n1")
	node := sc.Nodes["n1"]

	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(pod): resSets("0-1"),
	})
	task := schedulingapi.NewTaskInfo(pod)

	sc.clearUnassignedNumaTask(task)

	if len(node.UnassignedNumaPods) != 0 {
		t.Errorf("expected entry to be cleared, got %v", node.UnassignedNumaPods)
	}
}

// Cleanup must work when TaskInfo.NodeName is empty (pipelined tasks, bind-failure resyncs).
func TestClearUnassignedNumaTask_RemovesEntryWithoutNodeName(t *testing.T) {
	sc := newCacheWithNodes("n1")
	node := sc.Nodes["n1"]

	pod := buildPod("ns1", "p1", "", v1.PodRunning, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(pod): resSets("0-1"),
	})
	task := schedulingapi.NewTaskInfo(pod)

	sc.clearUnassignedNumaTask(task)

	if len(node.UnassignedNumaPods) != 0 {
		t.Errorf("expected entry to be cleared even without a node name, got %v", node.UnassignedNumaPods)
	}
}

func TestClearUnassignedNumaTask_NoOpWhenEntryMissing(t *testing.T) {
	sc := newCacheWithNodes("n1")
	node := sc.Nodes["n1"]
	otherPod := buildPod("ns1", "pother", "n1", v1.PodRunning, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(otherPod): resSets("0-1"),
	})

	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)
	task := schedulingapi.NewTaskInfo(pod)

	sc.clearUnassignedNumaTask(task)

	if len(node.UnassignedNumaPods) != 1 {
		t.Errorf("expected unrelated entry to remain, got %v", node.UnassignedNumaPods)
	}
}

func TestClearUnassignedNumaTask_NoOpWhenNodeMissing(t *testing.T) {
	sc := newCacheWithNodes()
	pod := buildPod("ns1", "p1", "ghost", v1.PodRunning, nil, nil, nil)
	task := schedulingapi.NewTaskInfo(pod)

	// Must not panic.
	sc.clearUnassignedNumaTask(task)
}

func TestClearUnassignedNumaPod_RemovesEntryWithoutJob(t *testing.T) {
	sc := newCacheWithNodes("n1")
	node := sc.Nodes["n1"]

	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(pod): resSets("0-1"),
	})
	// No job registered in sc.Jobs: cleanup must work purely from the pod UID.
	sc.clearUnassignedNumaPod(pod)

	if len(node.UnassignedNumaPods) != 0 {
		t.Errorf("expected entry cleared without a cached job, got %v", node.UnassignedNumaPods)
	}
}

func TestClearUnassignedNumaPod_RemovesEntryFromEveryNode(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")

	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)
	podMeta := podMetaFrom(pod)
	for _, name := range []string{"n1", "n2"} {
		seedUnassignedNumaPods(sc, name, map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
			podMeta: resSets("0-1"),
		})
	}

	sc.clearUnassignedNumaPod(pod)

	for _, name := range []string{"n1", "n2"} {
		if len(sc.Nodes[name].UnassignedNumaPods) != 0 {
			t.Errorf("entry on %s should be cleared, got %v", name, sc.Nodes[name].UnassignedNumaPods)
		}
	}
	assert.Empty(t, sc.nodesWithUnassignedNumaPods, "nodes without entries must leave the index")
}

func TestClearUnassignedNumaPod_DropsStaleIndexEntries(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")
	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(pod): resSets("0-1"),
	})
	// Simulate entries cleared outside the cache (RefreshNumaSchedulerInfoByCrd) and a removed node.
	sc.nodesWithUnassignedNumaPods.Insert("n2", "ghost")

	sc.clearUnassignedNumaPod(pod)

	assert.Empty(t, sc.Nodes["n1"].UnassignedNumaPods)
	assert.Empty(t, sc.nodesWithUnassignedNumaPods, "stale and emptied nodes must be dropped from the index")
}

func TestClearUnassignedNumaPod_KeepsIndexForNodesWithOtherEntries(t *testing.T) {
	sc := newCacheWithNodes("n1")
	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)
	otherPod := buildPod("ns1", "p2", "n1", v1.PodRunning, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(pod):      resSets("0-1"),
		podMetaFrom(otherPod): resSets("2-3"),
	})

	sc.clearUnassignedNumaPod(pod)

	assert.Len(t, sc.Nodes["n1"].UnassignedNumaPods, 1)
	assert.True(t, sc.nodesWithUnassignedNumaPods.Has("n1"))
}

func TestReconcileUnassignedNumaPod_DropsStaleIndexOnPodNode(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")
	sc.nodesWithUnassignedNumaPods = sets.New("n1", "n2")
	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)

	sc.reconcileUnassignedNumaPod(pod)

	assert.Empty(t, sc.nodesWithUnassignedNumaPods, "empty nodes must leave the index even on the pod's node")
}

func TestReconcileUnassignedNumaPod(t *testing.T) {
	tests := []struct {
		name        string
		podNode     string
		wantKeptN1  bool
		wantKeptN2  bool
		wantOtherOn bool
	}{
		{
			name:        "unbound pod keeps entries until the snapshot prune",
			podNode:     "",
			wantKeptN1:  true,
			wantKeptN2:  true,
			wantOtherOn: true,
		},
		{
			name:        "pod bound to the entry node keeps only that node",
			podNode:     "n1",
			wantKeptN1:  true,
			wantOtherOn: true,
		},
		{
			name:        "pod bound to another node releases all entries",
			podNode:     "n3",
			wantOtherOn: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := newCacheWithNodes("n1", "n2")
			pod := buildPod("ns1", "p1", tt.podNode, v1.PodRunning, nil, nil, nil)
			podMeta := podMetaFrom(pod)
			otherPod := buildPod("ns1", "other", "n1", v1.PodRunning, nil, nil, nil)
			otherMeta := podMetaFrom(otherPod)

			seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
				podMeta:   resSets("0-1"),
				otherMeta: resSets("2-3"),
			})
			seedUnassignedNumaPods(sc, "n2", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
				podMeta: resSets("4-5"),
			})

			sc.reconcileUnassignedNumaPod(pod)

			_, keptN1 := sc.Nodes["n1"].UnassignedNumaPods[podMeta]
			_, keptN2 := sc.Nodes["n2"].UnassignedNumaPods[podMeta]
			_, keptOther := sc.Nodes["n1"].UnassignedNumaPods[otherMeta]
			assert.Equal(t, tt.wantKeptN1, keptN1, "n1 entry for reconciled pod")
			assert.Equal(t, tt.wantKeptN2, keptN2, "n2 entry for reconciled pod")
			assert.Equal(t, tt.wantOtherOn, keptOther, "unrelated entry must be preserved")
			assert.Equal(t, tt.wantKeptN1 || tt.wantOtherOn, sc.nodesWithUnassignedNumaPods.Has("n1"))
			assert.Equal(t, tt.wantKeptN2, sc.nodesWithUnassignedNumaPods.Has("n2"))
		})
	}
}

func TestPruneUnassignedNumaPods(t *testing.T) {
	tests := []struct {
		name     string
		status   schedulingapi.TaskStatus
		taskNode string
		inCache  bool
		wantKept bool
	}{
		{
			name:     "in-flight binding task keeps its entry",
			status:   schedulingapi.Binding,
			taskNode: "n1",
			inCache:  true,
			wantKept: true,
		},
		{
			name:     "releasing task keeps its entry",
			status:   schedulingapi.Releasing,
			taskNode: "n1",
			inCache:  true,
			wantKept: true,
		},
		{
			name:     "unknown task on the entry node keeps its entry",
			status:   schedulingapi.Unknown,
			taskNode: "n1",
			inCache:  true,
			wantKept: true,
		},
		{
			name:     "task bound to another node is pruned",
			status:   schedulingapi.Binding,
			taskNode: "n2",
			inCache:  true,
			wantKept: false,
		},
		{
			name:     "unbound unknown task is pruned",
			status:   schedulingapi.Unknown,
			taskNode: "",
			inCache:  true,
			wantKept: false,
		},
		{
			name:     "pending task is pruned",
			status:   schedulingapi.Pending,
			taskNode: "n1",
			inCache:  true,
			wantKept: false,
		},
		{
			name:     "pipelined task is pruned",
			status:   schedulingapi.Pipelined,
			taskNode: "n1",
			inCache:  true,
			wantKept: false,
		},
		{
			name:     "succeeded task is pruned",
			status:   schedulingapi.Succeeded,
			taskNode: "n1",
			inCache:  true,
			wantKept: false,
		},
		{
			name:     "failed task is pruned",
			status:   schedulingapi.Failed,
			taskNode: "n1",
			inCache:  true,
			wantKept: false,
		},
		{
			name:     "task missing from cache is pruned",
			inCache:  false,
			wantKept: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := newCacheWithNodes("n1")
			pod := buildPod("ns1", "p1", tt.taskNode, v1.PodPending, nil, nil, nil)
			podMeta := podMetaFrom(pod)
			seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
				podMeta: resSets("0-1"),
			})

			if tt.inCache {
				task := schedulingapi.NewTaskInfo(pod)
				task.Status = tt.status
				job := &schedulingapi.JobInfo{
					UID:   "ns1/job1",
					Tasks: map[schedulingapi.TaskID]*schedulingapi.TaskInfo{task.UID: task},
				}
				sc.Jobs[job.UID] = job
				if tt.taskNode == "n1" {
					sc.Nodes["n1"].Tasks[schedulingapi.PodKey(pod)] = task
				}
			}

			sc.pruneUnassignedNumaPods()

			_, kept := sc.Nodes["n1"].UnassignedNumaPods[podMeta]
			assert.Equal(t, tt.wantKept, kept)
			assert.Equal(t, tt.wantKept, sc.nodesWithUnassignedNumaPods.Has("n1"))
		})
	}
}

func TestPruneUnassignedNumaPods_LeavesNodesWithoutEntriesUntouched(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")
	pod := buildPod("ns1", "p1", "n1", v1.PodPending, nil, nil, nil)
	podMeta := podMetaFrom(pod)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMeta: resSets("0-1"),
	})

	sc.pruneUnassignedNumaPods()

	_, kept := sc.Nodes["n1"].UnassignedNumaPods[podMeta]
	assert.False(t, kept, "entry without a cached task must be pruned")
	assert.Nil(t, sc.Nodes["n2"].UnassignedNumaPods)
}

func TestPruneUnassignedNumaPods_PrunesEntryForRecreatedPod(t *testing.T) {
	sc := newCacheWithNodes("n1")
	pod := buildPod("ns1", "p1", "n1", v1.PodPending, nil, nil, nil)
	podMeta := podMetaFrom(pod)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMeta: resSets("0-1"),
	})

	// A recreated pod with the same namespace/name but a new UID must not keep the old entry.
	recreated := schedulingapi.NewTaskInfo(pod)
	recreated.UID = "new-uid"
	recreated.Status = schedulingapi.Binding
	sc.Nodes["n1"].Tasks[schedulingapi.PodKey(pod)] = recreated

	sc.pruneUnassignedNumaPods()

	_, kept := sc.Nodes["n1"].UnassignedNumaPods[podMeta]
	assert.False(t, kept, "entry for the old UID must be pruned")
}

func TestPruneUnassignedNumaPods_DropsStaleIndexEntries(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")
	sc.nodesWithUnassignedNumaPods = sets.New("n1", "n2", "ghost")

	sc.pruneUnassignedNumaPods()

	assert.Empty(t, sc.nodesWithUnassignedNumaPods)
}

func TestPruneUnassignedNumaPods_KeepsIndexWhenSomeEntriesRemain(t *testing.T) {
	sc := newCacheWithNodes("n1")
	keptPod := buildPod("ns1", "kept", "n1", v1.PodPending, nil, nil, nil)
	prunedPod := buildPod("ns1", "pruned", "n1", v1.PodPending, nil, nil, nil)
	seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
		podMetaFrom(keptPod):   resSets("0-1"),
		podMetaFrom(prunedPod): resSets("2-3"),
	})
	keptTask := schedulingapi.NewTaskInfo(keptPod)
	keptTask.Status = schedulingapi.Binding
	sc.Nodes["n1"].Tasks[schedulingapi.PodKey(keptPod)] = keptTask

	sc.pruneUnassignedNumaPods()

	_, kept := sc.Nodes["n1"].UnassignedNumaPods[podMetaFrom(keptPod)]
	_, pruned := sc.Nodes["n1"].UnassignedNumaPods[podMetaFrom(prunedPod)]
	assert.True(t, kept, "entry with a binding task on the node must remain")
	assert.False(t, pruned, "entry without a cached task must be pruned")
	assert.True(t, sc.nodesWithUnassignedNumaPods.Has("n1"), "node with remaining entries must stay in the index")
}

func TestPruneUnassignedNumaPods_NoOpWithoutReservations(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")
	pod := buildPod("ns1", "p1", "n1", v1.PodPending, nil, nil, nil)
	task := schedulingapi.NewTaskInfo(pod)
	task.Status = schedulingapi.Binding
	sc.Nodes["n1"].Tasks[schedulingapi.PodKey(pod)] = task

	sc.pruneUnassignedNumaPods()

	assert.Empty(t, sc.nodesWithUnassignedNumaPods)
	assert.Nil(t, sc.Nodes["n1"].UnassignedNumaPods)
	assert.Nil(t, sc.Nodes["n2"].UnassignedNumaPods)
}

func TestClearUnassignedNumaPod_NoOpWithoutReservations(t *testing.T) {
	sc := newCacheWithNodes("n1", "n2")
	pod := buildPod("ns1", "p1", "n1", v1.PodRunning, nil, nil, nil)

	sc.clearUnassignedNumaPod(pod)

	assert.Nil(t, sc.nodesWithUnassignedNumaPods)
	assert.Nil(t, sc.Nodes["n1"].UnassignedNumaPods)
	assert.Nil(t, sc.Nodes["n2"].UnassignedNumaPods)
}

// A bind-failure resync releases the entry unless the pod is actually on that node; stale
// resyncs may observe the pod bound elsewhere.
func TestSyncTask_ReconcilesUnassignedNumaPods(t *testing.T) {
	tests := []struct {
		name                  string
		podExists             bool
		podNode               string
		wantKept              bool
		wantKeptAfterSnapshot bool
	}{
		{
			name:      "pod absent from apiserver releases the reservation",
			podExists: false,
		},
		{
			name:                  "unbound pod keeps the reservation until the snapshot prune",
			podExists:             true,
			wantKept:              true,
			wantKeptAfterSnapshot: false,
		},
		{
			name:                  "pod bound to the reserved node keeps it",
			podExists:             true,
			podNode:               "n1",
			wantKept:              true,
			wantKeptAfterSnapshot: true,
		},
		{
			name:      "pod bound to another node releases the reservation",
			podExists: true,
			podNode:   "n2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := newMockSchedulerCache("volcano")
			t.Cleanup(func() { ShutdownMockSchedulerCache(sc) })

			node := buildNode("n1", api.BuildResourceList("2000m", "10G",
				[]api.ScalarResource{{Name: "pods", Value: "10"}}...))
			sc.AddOrUpdateNode(node)

			pod := buildPod("c1", "p1", tt.podNode, v1.PodPending,
				api.BuildResourceList("1000m", "1G"), nil, map[string]string{})
			pod.Annotations = map[string]string{schedulingv1.KubeGroupNameAnnotationKey: "j1"}
			task := api.NewTaskInfo(pod)
			require.NoError(t, sc.addTask(task))

			podMeta := podMetaFrom(pod)
			seedUnassignedNumaPods(sc, "n1", map[schedulingapi.PodMeta]schedulingapi.ResNumaSets{
				podMeta: resSets("0-1"),
			})

			if tt.podExists {
				_, err := sc.kubeClient.CoreV1().Pods(pod.Namespace).Create(
					context.TODO(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
			}

			require.NoError(t, sc.syncTask(task))

			_, kept := sc.Nodes["n1"].UnassignedNumaPods[podMeta]
			assert.Equal(t, tt.wantKept, kept)

			if tt.wantKept {
				sc.HyperNodesInfo = api.NewHyperNodesInfo(nil)
				sc.Snapshot()
				_, kept = sc.Nodes["n1"].UnassignedNumaPods[podMeta]
				assert.Equal(t, tt.wantKeptAfterSnapshot, kept)
			}
		})
	}
}

// TestAddPodWithUnresolvedPVCIsCachedWithoutResync verifies that a Pod ADD
// that races ahead of its referenced PVC arriving in the scheduler PVC
// informer is not dropped. CSI attach limits are now enforced solely by the
// NodeVolumeLimits predicate (at scheduling time), so NewTaskInfo no longer
// resolves PVCs and cannot fail on a missing one: addPod builds the TaskInfo
// and caches it normally, and no resync is required.
func TestAddPodWithUnresolvedPVCIsCachedWithoutResync(t *testing.T) {
	sc := newMockSchedulerCache("volcano")

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-with-pvc",
			Namespace: "default",
			UID:       types.UID("pod-with-pvc-uid"),
			Annotations: map[string]string{
				schedulingv1.KubeGroupNameAnnotationKey: "pg-with-pvc",
			},
		},
		Spec: v1.PodSpec{
			SchedulerName: "volcano",
			Volumes: []v1.Volume{
				{
					Name: "scratch",
					VolumeSource: v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName: "not-yet-in-informer",
						},
					},
				},
			},
		},
	}

	// The PVC informer is empty, but NewTaskInfo no longer looks up PVCs,
	// so addPod must succeed and cache the task.
	err := sc.addPod(pod)
	assert.NoError(t, err, "addPod must not fail when the PVC is not yet in the informer; it caches the task normally")

	// The task must exist in the cache as a proper TaskInfo carrying the
	// pod reference, so it can be scheduled once the PVC informer syncs.
	job, found := sc.Jobs[schedulingapi.JobID("default/pg-with-pvc")]
	assert.True(t, found, "job must be present in the cache")
	if !assert.NotNil(t, job) {
		return
	}
	task, found := job.Tasks[schedulingapi.TaskID("pod-with-pvc-uid")]
	assert.True(t, found, "task must be added to the cache")
	if assert.NotNil(t, task) {
		assert.NotNil(t, task.Pod, "cached task must carry its pod reference")
		assert.Equal(t, "pod-with-pvc", task.Name)
		assert.Equal(t, "default", task.Namespace)
	}

	// No resync is needed: the task was cached successfully without any
	// PVC-resolution error, and the NodeVolumeLimits predicate enforces CSI
	// attach limits at scheduling time once the PVC informer catches up.
	assert.Equal(t, 0, sc.errTasks.Len(), "task must not be enqueued for resync")
}

func TestPodEventsInvalidatePlacementWithoutRecomputing(t *testing.T) {
	sc := newMockSchedulerCache("volcano")
	sc.Nodes["n1"] = schedulingapi.NewNodeInfo(buildNode("n1", schedulingapi.BuildResourceList("8", "8Gi")))
	pod := buildPod("ns", "p1", "n1", v1.PodRunning, schedulingapi.BuildResourceList("1", "1Gi"), nil, nil)
	pod.Annotations = map[string]string{schedulingv1.KubeGroupNameAnnotationKey: "pg"}
	pod.Spec.SchedulerName = "volcano"
	if err := sc.addPod(pod); err != nil {
		t.Fatal(err)
	}
	job := sc.Jobs[schedulingapi.NewTaskInfo(pod).Job]
	job.SetPodGroup(&schedulingapi.PodGroup{PodGroup: scheduling.PodGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: "ns"},
		Spec:       scheduling.PodGroupSpec{MinMember: 1},
	}})
	job.AllocatedHyperNode = "persisted"
	generation := job.TaskPlacementGeneration
	statusOnly := pod.DeepCopy()
	statusOnly.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
	if err := sc.updatePod(pod, statusOnly); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, generation, job.TaskPlacementGeneration, "status-only updates must not trigger topology reconciliation")
	assert.Equal(t, "persisted", job.AllocatedHyperNode, "Pod events must not recompute placement under the cache lock")

	finished := statusOnly.DeepCopy()
	finished.Status.Phase = v1.PodSucceeded
	if err := sc.updatePod(statusOnly, finished); err != nil {
		t.Fatal(err)
	}
	assert.Greater(t, job.TaskPlacementGeneration, generation)
	assert.Equal(t, "persisted", job.AllocatedHyperNode, "Session reconciliation owns clearing stale placement")
}

func TestSchedulerCache_CompetingHyperNodeRelease(t *testing.T) {
	tests := []struct {
		name          string
		releaseWinner bool
		deleting      bool
	}{
		{name: "delete winner", releaseWinner: true, deleting: true},
		{name: "update winner", releaseWinner: true},
		{name: "delete loser", deleting: true},
		{name: "update loser"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewDefaultMockSchedulerCache("volcano")
			t.Cleanup(sc.hyperNodesQueue.ShutDown)
			store := sc.hyperNodeInformer.Informer().GetIndexer()
			processNext := func(want string) {
				t.Helper()
				require.Positive(t, sc.hyperNodesQueue.Len())
				item, shutdown := sc.hyperNodesQueue.Get()
				require.False(t, shutdown)
				defer sc.hyperNodesQueue.Done(item)
				require.Equal(t, "hyperNode/"+want, item.Object)
				require.NoError(t, sc.SyncHyperNode(item.Object))
			}
			rack := schedulingapi.BuildHyperNode("rack", 1, []schedulingapi.MemberConfig{
				{Name: "node-a", Type: topologyv1alpha1.MemberTypeNode, Selector: "exact"},
			})
			members := []schedulingapi.MemberConfig{
				{Name: rack.Name, Type: topologyv1alpha1.MemberTypeHyperNode, Selector: "exact"},
			}
			winner := schedulingapi.BuildHyperNode("spine-a", 2, members)
			loser := schedulingapi.BuildHyperNode("spine-z", 2, members)
			winner.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			loser.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			for _, hn := range []*topologyv1alpha1.HyperNode{rack, loser, winner} {
				require.NoError(t, store.Add(hn))
				sc.AddHyperNode(hn, false)
				processNext(hn.Name)
			}
			checkOwner := func(owner string) {
				t.Helper()
				assert.Equal(t, owner, sc.HyperNodesInfo.HyperNodes()[rack.Name].Parent)
				assert.Equal(t, sets.New("rack"), sc.HyperNodesInfo.HyperNodes()[owner].Children)
				assert.Equal(t, sets.New("node-a"), sc.HyperNodesInfo.RealNodesSet()[owner])
				assert.Equal(t, sets.New("node-a"), sc.HyperNodesInfo.RealNodesSet()[rack.Name])
				assert.True(t, sc.HyperNodesInfo.Ready())
			}
			checkOwner(winner.Name)
			assert.Empty(t, sc.HyperNodesInfo.HyperNodes()[loser.Name].Children)
			assert.Empty(t, sc.HyperNodesInfo.RealNodesSet()[loser.Name])
			departing, remaining := loser, winner
			if tt.releaseWinner {
				departing, remaining = winner, loser
			}
			if tt.deleting {
				require.NoError(t, store.Delete(departing))
				sc.DeleteHyperNode(departing)
			} else {
				updated := departing.DeepCopy()
				updated.Spec.Members = nil
				require.NoError(t, store.Update(updated))
				sc.UpdateHyperNode(departing, updated)
			}
			processNext(departing.Name)
			if !tt.releaseWinner {
				checkOwner(remaining.Name)
			}
			// Consume the claim requeued from the informer with its unchanged spec.
			processNext(remaining.Name)
			checkOwner(remaining.Name)
			if tt.deleting {
				assert.Nil(t, sc.HyperNodesInfo.HyperNode(departing.Name))
			} else {
				assert.Empty(t, sc.HyperNodesInfo.HyperNodes()[departing.Name].Children)
				assert.Empty(t, sc.HyperNodesInfo.RealNodesSet()[departing.Name])
			}
			assert.Zero(t, sc.hyperNodesQueue.Len())
		})
	}
}
