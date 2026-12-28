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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler/util/assumecache"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
)

func TestBuildTaskDRAResreq(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DynamicResourceAllocation, true)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DRAConsumableCapacity, true)

	tests := []struct {
		name           string
		pod            *v1.Pod
		claims         []*resourcev1.ResourceClaim
		expectedResreq map[string]*schedulingapi.DRAResource
		expectErr      bool
	}{
		{
			name: "No ResourceClaims",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
				Spec:       v1.PodSpec{},
			},
			claims:         nil,
			expectedResreq: nil,
		},
		{
			name: "Single ResourceClaim with one request",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod2", Namespace: "default"},
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "claim1", ResourceClaimName: pointerString("claim1-obj")},
					},
				},
			},
			claims: []*resourcev1.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "claim1-obj", Namespace: "default"},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "req1",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "gpu.com",
										Count:           1,
									},
								},
							},
						},
					},
				},
			},
			expectedResreq: map[string]*schedulingapi.DRAResource{
				"gpu.com": {Count: 1},
			},
		},
		{
			name: "Multiple ResourceClaims aggregating same device class",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod3", Namespace: "default"},
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "claim1", ResourceClaimName: pointerString("claim1-obj")},
						{Name: "claim2", ResourceClaimName: pointerString("claim2-obj")},
					},
				},
			},
			claims: []*resourcev1.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "claim1-obj", Namespace: "default"},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "req1",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "gpu.com",
										Count:           2,
									},
								},
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "claim2-obj", Namespace: "default"},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "req1",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "gpu.com",
										Count:           3,
									},
								},
							},
						},
					},
				},
			},
			expectedResreq: map[string]*schedulingapi.DRAResource{
				"gpu.com": {Count: 5},
			},
		},
		{
			name: "Count multiplies consumable capacity",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-capacity", Namespace: "default"},
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "claim1", ResourceClaimName: pointerString("claim-capacity")},
					},
				},
			},
			claims: []*resourcev1.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "claim-capacity", Namespace: "default"},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "req1",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "gpu.com",
										Count:           2,
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												"memory": resource.MustParse("8Gi"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResreq: map[string]*schedulingapi.DRAResource{
				"gpu.com": {
					Count: 2,
					Capacity: map[string]resource.Quantity{
						"memory": resource.MustParse("16Gi"),
					},
				},
			},
		},
		{
			name: "Mixed device classes",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod4", Namespace: "default"},
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "claim1", ResourceClaimName: pointerString("claim1-obj")},
					},
				},
			},
			claims: []*resourcev1.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "claim1-obj", Namespace: "default"},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "req1",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "gpu.com",
										Count:           1,
									},
								},
								{
									Name: "req2",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "nic.com",
										Count:           2,
									},
								},
							},
						},
					},
				},
			},
			expectedResreq: map[string]*schedulingapi.DRAResource{
				"gpu.com": {Count: 1},
				"nic.com": {Count: 2},
			},
		},
		{
			name: "Missing ResourceClaim returns error",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-missing", Namespace: "default"},
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "claim1", ResourceClaimName: pointerString("missing-claim")},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "Unresolved ResourceClaimTemplate returns pending error",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-template", Namespace: "default"},
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "claim1", ResourceClaimTemplateName: pointerString("claim-template")},
					},
				},
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset()
			informerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			claimInformer := informerFactory.Resource().V1().ResourceClaims()

			sc := &SchedulerCache{
				resourceClaimCache: assumecache.NewAssumeCache(klog.Background(), claimInformer.Informer(), "ResourceClaim", "", nil),
			}

			// Add claims to fake client
			if tt.claims != nil {
				for _, claim := range tt.claims {
					_, err := fakeClient.ResourceV1().ResourceClaims(claim.Namespace).Create(context.Background(), claim, metav1.CreateOptions{})
					assert.NoError(t, err)
					// Manually add to store to skip wait for informer sync
					// However, assumecache relies on informer store.
					// We can just start informer and wait.
				}
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			informerFactory.Start(ctx.Done())
			informerFactory.WaitForCacheSync(ctx.Done())

			// Wait for resourceClaimCache to populate
			err := wait.Poll(100*time.Millisecond, 2*time.Second, func() (bool, error) {
				for _, claim := range tt.claims {
					_, err := sc.resourceClaimCache.Get(claim.Namespace + "/" + claim.Name)
					if err != nil {
						return false, nil
					}
				}
				return true, nil
			})
			assert.NoError(t, err, "failed to wait for resource claim cache sync")

			resreq, claimResreq, claimKeys, err := sc.buildTaskDRAInfo(tt.pod)
			if tt.expectErr {
				assert.Error(t, err)
				assert.Nil(t, resreq)
				assert.Nil(t, claimResreq)
				assert.Nil(t, claimKeys)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedResreq, resreq)
			if tt.expectedResreq == nil {
				assert.Nil(t, claimResreq)
				assert.Nil(t, claimKeys)
			}
		})
	}
}

func TestAddPodWithUnresolvedResourceClaimTemplateCachesTaskForResync(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DynamicResourceAllocation, true)

	sc := newMockSchedulerCache("volcano")
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-template",
			Namespace: "default",
			UID:       types.UID("pod-template-uid"),
			Annotations: map[string]string{
				schedulingv1beta1.KubeGroupNameAnnotationKey: "pg-template",
			},
		},
		Spec: v1.PodSpec{
			SchedulerName: "volcano",
			ResourceClaims: []v1.PodResourceClaim{
				{Name: "claim1", ResourceClaimTemplateName: pointerString("claim-template")},
			},
		},
	}

	err := sc.addPod(pod)
	assert.NoError(t, err)

	job, found := sc.Jobs[schedulingapi.JobID("default/pg-template")]
	assert.True(t, found)
	if assert.NotNil(t, job) {
		_, found = job.Tasks[schedulingapi.TaskID("pod-template-uid")]
		assert.True(t, found)
	}
	assert.Equal(t, 1, sc.errTasks.Len())
}

func pointerString(s string) *string {
	return &s
}

const (
	directPodUID = "pod-direct-uid"
	// directPodKey is the pendingPodAdds key (namespace/name/uid) of directClaimPod(directPodUID).
	directPodKey   = "default/pod-direct/" + directPodUID
	directClaimKey = "default/claim-direct"
)

func directClaimPod(uid string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-direct",
			Namespace: "default",
			UID:       types.UID(uid),
			Annotations: map[string]string{
				schedulingv1beta1.KubeGroupNameAnnotationKey: "pg-direct",
			},
		},
		Spec: v1.PodSpec{
			SchedulerName: "volcano",
			ResourceClaims: []v1.PodResourceClaim{
				{Name: "claim1", ResourceClaimName: pointerString("claim-direct")},
			},
		},
	}
}

func directClaim() *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-direct", Namespace: "default"},
		Spec: resourcev1.ResourceClaimSpec{
			Devices: resourcev1.DeviceClaim{
				Requests: []resourcev1.DeviceRequest{
					{
						Name:    "req1",
						Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: "gpu.com", Count: 1},
					},
				},
			},
		},
	}
}

// startPendingPodAddCache returns a mock cache whose informers and pending Pod
// worker are running, so objects created through its fake client reach the
// cache through the normal event handlers.
func startPendingPodAddCache(t *testing.T) *SchedulerCache {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DynamicResourceAllocation, true)
	sc := NewDefaultMockSchedulerCache("volcano")
	stop := make(chan struct{})
	sc.informerFactory.Start(stop)
	sc.informerFactory.WaitForCacheSync(stop)
	go wait.Until(sc.processPendingPodAdd, 0, stop)
	t.Cleanup(func() {
		close(stop)
		ShutdownMockSchedulerCache(sc)
	})
	return sc
}

// waitForDirectClaimCached waits until directClaim() is in the scheduler's
// ResourceClaim cache.
func waitForDirectClaimCached(t *testing.T, sc *SchedulerCache) {
	t.Helper()
	assert.Eventually(t, func() bool {
		_, err := sc.resourceClaimCache.Get(directClaimKey)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
}

func cachedDirectClaimTask(sc *SchedulerCache) *schedulingapi.TaskInfo {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()
	if job := sc.Jobs[schedulingapi.JobID("default/pg-direct")]; job != nil {
		if task := job.Tasks[schedulingapi.TaskID(directPodUID)]; task != nil {
			return task.Clone()
		}
	}
	return nil
}

func TestAddPodWithMissingDirectResourceClaimRetriesUntilClaimIsCached(t *testing.T) {
	sc := startPendingPodAddCache(t)
	ctx := context.Background()

	// The Pod reaches the cache before the ResourceClaim it names. It must
	// stay out of the cache, without DRA requests, and its add is retried.
	_, err := sc.kubeClient.CoreV1().Pods("default").Create(ctx, directClaimPod(directPodUID), metav1.CreateOptions{})
	assert.NoError(t, err)
	assert.Eventually(t, func() bool { return sc.pendingPodAdds.NumRequeues(directPodKey) > 0 }, 5*time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool { return cachedDirectClaimTask(sc) != nil }, 300*time.Millisecond, 10*time.Millisecond)

	// Once the claim is cached, the retry adds the Pod with its DRA requests.
	_, err = sc.kubeClient.ResourceV1().ResourceClaims("default").Create(ctx, directClaim(), metav1.CreateOptions{})
	assert.NoError(t, err)
	assert.Eventually(t, func() bool { return cachedDirectClaimTask(sc) != nil }, 10*time.Second, 10*time.Millisecond)
	task := cachedDirectClaimTask(sc)
	if assert.NotNil(t, task) {
		assert.Equal(t, map[string]*schedulingapi.DRAResource{"gpu.com": {Count: 1}}, task.DRAResreq)
		assert.Equal(t, []string{directClaimKey}, task.ResourceClaimKeys)
	}
	assert.Eventually(t, func() bool { return sc.pendingPodAdds.NumRequeues(directPodKey) == 0 }, 5*time.Second, 10*time.Millisecond)
}

func TestPendingPodAddStopsWhenPodIsDeleted(t *testing.T) {
	sc := startPendingPodAddCache(t)
	ctx := context.Background()

	_, err := sc.kubeClient.CoreV1().Pods("default").Create(ctx, directClaimPod(directPodUID), metav1.CreateOptions{})
	assert.NoError(t, err)
	assert.Eventually(t, func() bool { return sc.pendingPodAdds.NumRequeues(directPodKey) > 0 }, 5*time.Second, 10*time.Millisecond)

	assert.NoError(t, sc.kubeClient.CoreV1().Pods("default").Delete(ctx, "pod-direct", metav1.DeleteOptions{}))
	_, err = sc.kubeClient.ResourceV1().ResourceClaims("default").Create(ctx, directClaim(), metav1.CreateOptions{})
	assert.NoError(t, err)

	assert.Eventually(t, func() bool { return sc.pendingPodAdds.NumRequeues(directPodKey) == 0 }, 10*time.Second, 10*time.Millisecond)
	assert.Nil(t, cachedDirectClaimTask(sc))
}

func directClaimTaskCount(sc *SchedulerCache) int {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()
	if job := sc.Jobs[schedulingapi.JobID("default/pg-direct")]; job != nil {
		return len(job.Tasks)
	}
	return 0
}

func TestAddPendingPod(t *testing.T) {
	otherSchedulerPod := directClaimPod(directPodUID)
	otherSchedulerPod.Spec.SchedulerName = "other-scheduler"

	tests := []struct {
		name         string
		claimCreated bool
		pod          *v1.Pod
		key          string
		wantDone     bool
		wantTasks    int
	}{
		{
			name:         "pod no longer exists",
			claimCreated: true,
			key:          directPodKey,
			wantDone:     true,
			wantTasks:    0,
		},
		{
			name:         "pod replaced by one with a new UID",
			claimCreated: true,
			pod:          directClaimPod(directPodUID),
			key:          "default/pod-direct/old-uid",
			wantDone:     true,
			wantTasks:    1,
		},
		{
			name:         "pod already cached",
			claimCreated: true,
			pod:          directClaimPod(directPodUID),
			key:          directPodKey,
			wantDone:     true,
			wantTasks:    1,
		},
		{
			// The lister holds every Pod, including ones the informer's
			// handlers filter out.
			name:         "pod handled by another scheduler",
			claimCreated: true,
			pod:          otherSchedulerPod,
			key:          directPodKey,
			wantDone:     true,
			wantTasks:    0,
		},
		{
			name:      "claim still not cached",
			pod:       directClaimPod(directPodUID),
			key:       directPodKey,
			wantDone:  false,
			wantTasks: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := startPendingPodAddCache(t)
			ctx := context.Background()

			if tt.claimCreated {
				_, err := sc.kubeClient.ResourceV1().ResourceClaims("default").Create(ctx, directClaim(), metav1.CreateOptions{})
				assert.NoError(t, err)
				waitForDirectClaimCached(t, sc)
			}
			if tt.pod != nil {
				_, err := sc.kubeClient.CoreV1().Pods("default").Create(ctx, tt.pod, metav1.CreateOptions{})
				assert.NoError(t, err)
				assert.Eventually(t, func() bool {
					_, err := sc.podInformer.Lister().Pods("default").Get(tt.pod.Name)
					return err == nil
				}, 5*time.Second, 10*time.Millisecond)
			}
			assert.Eventually(t, func() bool { return directClaimTaskCount(sc) == tt.wantTasks }, 5*time.Second, 10*time.Millisecond)

			assert.Equal(t, tt.wantDone, sc.addPendingPod(tt.key))
			assert.Equal(t, tt.wantTasks, directClaimTaskCount(sc))
		})
	}
}

// pausingPodInformer returns a lister that blocks right after each Pod read,
// so a test can delete the Pod between the retry's read and its add.
type pausingPodInformer struct {
	coreinformers.PodInformer
	read, resume chan struct{}
}

func (i pausingPodInformer) Lister() corelisters.PodLister {
	return pausingPodLister{i.PodInformer.Lister(), i.read, i.resume}
}

type pausingPodLister struct {
	corelisters.PodLister
	read, resume chan struct{}
}

func (l pausingPodLister) Pods(namespace string) corelisters.PodNamespaceLister {
	return pausingPodNamespaceLister{l.PodLister.Pods(namespace), l.read, l.resume}
}

type pausingPodNamespaceLister struct {
	corelisters.PodNamespaceLister
	read, resume chan struct{}
}

func (l pausingPodNamespaceLister) Get(name string) (*v1.Pod, error) {
	pod, err := l.PodNamespaceLister.Get(name)
	close(l.read)
	<-l.resume
	return pod, err
}

func TestPendingPodAddDoesNotAddPodDeletedDuringRetry(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.DynamicResourceAllocation, true)
	sc := NewDefaultMockSchedulerCache("volcano")
	t.Cleanup(func() { ShutdownMockSchedulerCache(sc) })
	stop := make(chan struct{})
	defer close(stop)
	sc.informerFactory.Start(stop)
	sc.informerFactory.WaitForCacheSync(stop)

	// The Pod is in the informer index, its claim is not cached yet, so its
	// add is deferred.
	pod := directClaimPod(directPodUID)
	indexer := sc.podInformer.Informer().GetIndexer()
	assert.NoError(t, indexer.Add(pod))
	sc.AddPod(pod)
	assert.Positive(t, sc.pendingPodAdds.NumRequeues(directPodKey))
	assert.Nil(t, cachedDirectClaimTask(sc))

	_, err := sc.kubeClient.ResourceV1().ResourceClaims("default").Create(context.Background(), directClaim(), metav1.CreateOptions{})
	assert.NoError(t, err)
	waitForDirectClaimCached(t, sc)

	// The retry reads the Pod, then the Pod is deleted (index first, then the
	// delete handler, as the informer does) before the retry goes on.
	read, resume := make(chan struct{}), make(chan struct{})
	sc.podInformer = pausingPodInformer{sc.podInformer, read, resume}
	retried := make(chan struct{})
	go func() {
		defer close(retried)
		sc.addPendingPod(directPodKey)
	}()
	<-read
	assert.NoError(t, indexer.Delete(pod))
	deleted := make(chan struct{})
	go func() {
		defer close(deleted)
		sc.DeletePod(pod)
	}()
	select {
	case <-deleted: // the delete handler did not wait for the retry
	case <-time.After(200 * time.Millisecond): // it waits for the cache lock
	}
	close(resume)
	<-retried
	<-deleted

	assert.Nil(t, cachedDirectClaimTask(sc), "the retry added a deleted Pod")
}
