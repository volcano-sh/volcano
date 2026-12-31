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

package queue

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeclient "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	busv1alpha1 "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	vcclient "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	informerfactory "volcano.sh/apis/pkg/client/informers/externalversions"
	"volcano.sh/volcano/pkg/controllers/apis"
	"volcano.sh/volcano/pkg/controllers/framework"
)

type recreatedQueueFixture struct {
	c     *queuecontroller
	queue *schedulingv1beta1.Queue
}

func newRecreatedQueueFixture(t *testing.T) *recreatedQueueFixture {
	t.Helper()
	c := newFakeController()
	root := &schedulingv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{Name: "root"},
		Status:     schedulingv1beta1.QueueStatus{State: schedulingv1beta1.QueueStateOpen},
	}
	require.NoError(t, c.queueInformer.Informer().GetStore().Add(root))
	f := &recreatedQueueFixture{
		c: c,
		queue: &schedulingv1beta1.Queue{
			ObjectMeta: metav1.ObjectMeta{Name: "q"},
			Spec:       schedulingv1beta1.QueueSpec{Parent: "root", Weight: 1},
			Status:     schedulingv1beta1.QueueStatus{State: schedulingv1beta1.QueueStateOpen},
		},
	}
	f.createQueue(t)
	return f
}

func (f *recreatedQueueFixture) createQueue(t *testing.T) {
	t.Helper()
	q := f.queue.DeepCopy()
	require.NoError(t, f.c.queueInformer.Informer().GetStore().Add(q))
	_, err := f.c.vcClient.SchedulingV1beta1().Queues().Create(context.Background(), q, metav1.CreateOptions{})
	require.NoError(t, err)
	f.c.addQueue(q)
}

func (f *recreatedQueueFixture) recreateQueue(t *testing.T, tombstone bool) {
	t.Helper()
	q := f.queue
	require.NoError(t, f.c.queueInformer.Informer().GetStore().Delete(q))
	require.NoError(t, f.c.vcClient.SchedulingV1beta1().Queues().Delete(context.Background(), q.Name, metav1.DeleteOptions{}))
	if tombstone {
		f.c.deleteQueue(cache.DeletedFinalStateUnknown{Key: q.Name, Obj: q})
	} else {
		f.c.deleteQueue(q)
	}
}

func testQueuePodGroup(namespace, name, queue string, phase schedulingv1beta1.PodGroupPhase) *schedulingv1beta1.PodGroup {
	return &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       schedulingv1beta1.PodGroupSpec{Queue: queue},
		Status:     schedulingv1beta1.PodGroupStatus{Phase: phase},
	}
}

func (f *recreatedQueueFixture) addPodGroup(t *testing.T, pg *schedulingv1beta1.PodGroup) {
	t.Helper()
	require.NoError(t, f.c.pgInformer.Informer().GetStore().Add(pg))
	f.c.addPodGroup(pg)
}

func (f *recreatedQueueFixture) deletePodGroup(t *testing.T, pg *schedulingv1beta1.PodGroup) {
	t.Helper()
	require.NoError(t, f.c.pgInformer.Informer().GetStore().Delete(pg))
	f.c.deletePodGroup(pg)
}

func (f *recreatedQueueFixture) run(t *testing.T, action busv1alpha1.Action) schedulingv1beta1.QueueState {
	t.Helper()
	require.NoError(t, f.c.handleQueue(&apis.Request{
		QueueName: f.queue.Name,
		Event:     busv1alpha1.OutOfSyncEvent,
		Action:    action,
	}))
	// Copy the resulting status into the informer, as the queue watch would.
	q, err := f.c.vcClient.SchedulingV1beta1().Queues().Get(context.Background(), f.queue.Name, metav1.GetOptions{})
	require.NoError(t, err)
	cached := q.DeepCopy()
	require.NoError(t, f.c.queueInformer.Informer().GetStore().Update(cached))
	return q.Status.State
}

func (f *recreatedQueueFixture) cachedPodGroups() []string {
	f.c.pgMutex.RLock()
	defer f.c.pgMutex.RUnlock()
	var keys []string
	for key := range f.c.podGroups[f.queue.Name] {
		keys = append(keys, key)
	}
	return keys
}

func TestRecreatedQueuePodGroups(t *testing.T) {
	running := schedulingv1beta1.PodGroupRunning
	pg1 := testQueuePodGroup("ns1", "pg", "q", running)
	pg2 := testQueuePodGroup("ns2", "pg", "q", schedulingv1beta1.PodGroupPending)
	pg3 := testQueuePodGroup("ns1", "new", "q", running)
	other := testQueuePodGroup("ns1", "other", "another-queue", running)
	namespaced := testQueuePodGroup("ns1", "namespaced", "namespace/q", running)

	tests := []struct {
		name        string
		initial     []*schedulingv1beta1.PodGroup
		recreate    bool
		tombstone   bool
		remove      []*schedulingv1beta1.PodGroup
		addBetween  []*schedulingv1beta1.PodGroup
		firstAction busv1alpha1.Action
		wantState   schedulingv1beta1.QueueState
		wantCache   []string
	}{
		{
			name:        "close queue that was not recreated",
			initial:     []*schedulingv1beta1.PodGroup{pg1},
			firstAction: busv1alpha1.CloseQueueAction,
			wantState:   schedulingv1beta1.QueueStateClosing,
			wantCache:   []string{"ns1/pg"},
		},
		{
			name:        "close recreated queue with surviving PodGroups",
			initial:     []*schedulingv1beta1.PodGroup{pg1, pg2, other, namespaced},
			recreate:    true,
			firstAction: busv1alpha1.CloseQueueAction,
			wantState:   schedulingv1beta1.QueueStateClosing,
			wantCache:   []string{"ns1/pg", "ns2/pg"},
		},
		{
			name:        "sync recreated queue after tombstone deletion",
			initial:     []*schedulingv1beta1.PodGroup{pg1, other},
			recreate:    true,
			tombstone:   true,
			firstAction: busv1alpha1.SyncQueueAction,
			wantState:   schedulingv1beta1.QueueStateOpen,
			wantCache:   []string{"ns1/pg"},
		},
		{
			name:        "close recreated empty queue",
			initial:     []*schedulingv1beta1.PodGroup{other, namespaced},
			recreate:    true,
			firstAction: busv1alpha1.CloseQueueAction,
			wantState:   schedulingv1beta1.QueueStateClosed,
		},
		{
			name:        "PodGroups deleted while queue did not exist",
			initial:     []*schedulingv1beta1.PodGroup{pg1, pg2},
			recreate:    true,
			remove:      []*schedulingv1beta1.PodGroup{pg1, pg2},
			firstAction: busv1alpha1.CloseQueueAction,
			wantState:   schedulingv1beta1.QueueStateClosed,
		},
		{
			name:        "PodGroup added while queue did not exist",
			initial:     []*schedulingv1beta1.PodGroup{pg1, pg2},
			recreate:    true,
			remove:      []*schedulingv1beta1.PodGroup{pg2},
			addBetween:  []*schedulingv1beta1.PodGroup{pg3},
			firstAction: busv1alpha1.SyncQueueAction,
			wantState:   schedulingv1beta1.QueueStateOpen,
			wantCache:   []string{"ns1/new", "ns1/pg"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRecreatedQueueFixture(t)
			for _, pg := range tt.initial {
				f.addPodGroup(t, pg)
			}
			if tt.recreate {
				f.recreateQueue(t, tt.tombstone)
			}
			for _, pg := range tt.remove {
				f.deletePodGroup(t, pg)
			}
			for _, pg := range tt.addBetween {
				f.addPodGroup(t, pg)
			}
			if tt.recreate {
				f.createQueue(t)
			}

			assert.Equal(t, tt.wantState, f.run(t, tt.firstAction))
			assert.ElementsMatch(t, tt.wantCache, f.cachedPodGroups())
		})
	}
}

func TestRecreatedQueueClosesAfterSurvivingPodGroupsFinish(t *testing.T) {
	f := newRecreatedQueueFixture(t)
	pg1 := testQueuePodGroup("ns1", "pg", "q", schedulingv1beta1.PodGroupRunning)
	pg2 := testQueuePodGroup("ns2", "pg", "q", schedulingv1beta1.PodGroupRunning)
	f.addPodGroup(t, pg1)
	f.addPodGroup(t, pg2)

	// Repeat the deletion to verify recovery on every recreation.
	for i := 0; i < 2; i++ {
		f.recreateQueue(t, false)
		f.createQueue(t)
		require.Equal(t, schedulingv1beta1.QueueStateOpen, f.run(t, busv1alpha1.SyncQueueAction))
		require.ElementsMatch(t, []string{"ns1/pg", "ns2/pg"}, f.cachedPodGroups())
	}

	require.Equal(t, schedulingv1beta1.QueueStateClosing, f.run(t, busv1alpha1.CloseQueueAction))
	f.deletePodGroup(t, pg1)
	assert.Equal(t, schedulingv1beta1.QueueStateClosing, f.run(t, busv1alpha1.SyncQueueAction))

	moved := pg2.DeepCopy()
	moved.Spec.Queue = "another-queue"
	require.NoError(t, f.c.pgInformer.Informer().GetStore().Update(moved))
	f.c.updatePodGroup(pg2, moved)
	assert.Equal(t, schedulingv1beta1.QueueStateClosed, f.run(t, busv1alpha1.SyncQueueAction))
	assert.Empty(t, f.cachedPodGroups())
}

func TestRecreatedClosedQueueReturnsToClosing(t *testing.T) {
	f := newRecreatedQueueFixture(t)
	pg := testQueuePodGroup("ns1", "pg", "q", schedulingv1beta1.PodGroupRunning)
	f.addPodGroup(t, pg)
	f.recreateQueue(t, false)

	// A queue cannot be created as Closing, but a recreated queue may be Closed.
	f.queue.Status.State = schedulingv1beta1.QueueStateClosed
	f.createQueue(t)

	assert.Equal(t, schedulingv1beta1.QueueStateClosing, f.run(t, busv1alpha1.SyncQueueAction))
}

func TestQueueSyncWithConcurrentPodGroupEvents(t *testing.T) {
	f := newRecreatedQueueFixture(t)
	pg := testQueuePodGroup("ns1", "pg", "q", schedulingv1beta1.PodGroupRunning)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Exercise overlapping informer writes and reconciliation under the race detector.
		for i := 0; i < 100; i++ {
			if err := f.c.pgInformer.Informer().GetStore().Add(pg); err != nil {
				t.Errorf("add PodGroup: %v", err)
				return
			}
			f.c.addPodGroup(pg)
			if i < 99 {
				if err := f.c.pgInformer.Informer().GetStore().Delete(pg); err != nil {
					t.Errorf("delete PodGroup: %v", err)
					return
				}
				f.c.deletePodGroup(pg)
			}
		}
	}()
	for i := 0; i < 100; i++ {
		require.NoError(t, f.c.syncQueue(f.queue.DeepCopy(), nil))
	}
	wg.Wait()

	require.NoError(t, f.c.syncQueue(f.queue.DeepCopy(), nil))
	assert.ElementsMatch(t, []string{"ns1/pg"}, f.cachedPodGroups())
	assert.Equal(t, schedulingv1beta1.QueueStateClosing, f.run(t, busv1alpha1.CloseQueueAction))
}

func TestQueueControllerInitializeReportsIndexConflict(t *testing.T) {
	client := vcclient.NewSimpleClientset()
	factory := informerfactory.NewSharedInformerFactory(client, 0)
	informer := factory.Scheduling().V1beta1().PodGroups().Informer()
	require.NoError(t, informer.AddIndexers(cache.Indexers{
		podGroupQueueIndex: func(obj interface{}) ([]string, error) { return nil, nil },
	}))

	c := &queuecontroller{}
	err := c.Initialize(&framework.ControllerOption{
		VolcanoClient:           client,
		KubeClient:              kubeclient.NewSimpleClientset(),
		VCSharedInformerFactory: factory,
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to add PodGroup queue index")
}
