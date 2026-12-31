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

package cache

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
)

func TestDeletePodFromSchedulingQueueHandlesTombstone(t *testing.T) {
	sc, _ := mockForTest()
	defer sc.cancel()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pending-pod", UID: types.UID("pending-pod-uid")},
		Spec:       v1.PodSpec{SchedulerName: "mock-scheduler"},
	}
	sc.AddPodToSchedulingQueue(pod)
	if _, ok := sc.GetTaskInfo(schedulingapi.TaskID(pod.UID)); !ok {
		t.Fatal("expected task in taskCache after queue add")
	}

	tombstone := cache.DeletedFinalStateUnknown{Key: "default/pending-pod", Obj: pod}
	sc.DeletePodFromSchedulingQueue(tombstone)

	if _, ok := sc.GetTaskInfo(schedulingapi.TaskID(pod.UID)); ok {
		t.Fatal("task is still in taskCache after tombstone delete")
	}
}

func TestDeletePodFromCacheHandlesTombstone(t *testing.T) {
	sc, _ := mockForTest()
	defer sc.cancel()

	resources := v1.ResourceList{
		v1.ResourceCPU:    resource.MustParse("4"),
		v1.ResourceMemory: resource.MustParse("8Gi"),
		v1.ResourcePods:   resource.MustParse("10"),
	}
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: v1.NodeStatus{
			Capacity:    resources,
			Allocatable: resources,
		},
	}
	if err := sc.AddOrUpdateNode(node); err != nil {
		t.Fatalf("AddOrUpdateNode failed: %v", err)
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bound-pod", UID: types.UID("bound-pod-uid")},
		Spec:       v1.PodSpec{SchedulerName: "mock-scheduler", NodeName: "node-1"},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
	sc.AddPodToCache(pod)

	nodeTaskKey := schedulingapi.PodKey(pod)
	sc.Mutex.Lock()
	_, found := sc.Nodes["node-1"].info.Tasks[nodeTaskKey]
	sc.Mutex.Unlock()
	if !found {
		t.Fatal("expected task in node cache after pod add")
	}

	tombstone := cache.DeletedFinalStateUnknown{Key: "default/bound-pod", Obj: pod}
	sc.DeletePodFromCache(tombstone)

	sc.Mutex.Lock()
	_, found = sc.Nodes["node-1"].info.Tasks[nodeTaskKey]
	sc.Mutex.Unlock()
	if found {
		t.Fatal("task is still in node cache after tombstone delete")
	}
}
