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
	"k8s.io/client-go/kubernetes/fake"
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

// TestResolveFirstAvailableDRA covers the quota resolution logic of resolveFirstAvailableDRA:
// a chargeable quota is returned only when DeviceClassName, Count and Capacity of all subrequests
// are identical; otherwise skip=true. When consumableCapacityEnabled is false, Capacity dimensions
// are ignored.
func TestResolveFirstAvailableDRA(t *testing.T) {
	capacity := func(dims map[string]string) *resourcev1.CapacityRequirements {
		if dims == nil {
			return nil
		}
		reqs := make(map[resourcev1.QualifiedName]resource.Quantity, len(dims))
		for dim, q := range dims {
			reqs[resourcev1.QualifiedName(dim)] = resource.MustParse(q)
		}
		return &resourcev1.CapacityRequirements{Requests: reqs}
	}
	expectedCapacity := func(dims map[string]string) map[string]resource.Quantity {
		if dims == nil {
			return nil
		}
		out := make(map[string]resource.Quantity, len(dims))
		for dim, q := range dims {
			out[dim] = resource.MustParse(q)
		}
		return out
	}

	tests := []struct {
		name                     string
		subRequests              []resourcev1.DeviceSubRequest
		consumableCapacityEnable bool
		expectedDeviceClass      string
		expectedCount            int64
		expectedCapacity         map[string]resource.Quantity
		expectedSkip             bool
	}{
		{
			name: "single subrequest (count=2)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "sub", DeviceClassName: "gpu.com", Count: 2},
			},
			expectedDeviceClass: "gpu.com",
			expectedCount:       2,
		},
		{
			name: "multiple subrequests with consistent class and count",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 2},
				{Name: "b", DeviceClassName: "gpu.com", Count: 2},
			},
			expectedDeviceClass: "gpu.com",
			expectedCount:       2,
		},
		{
			name: "zero count defaults to 1",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 0},
			},
			expectedDeviceClass: "gpu.com",
			expectedCount:       1,
		},
		{
			name: "multiple subrequests with consistent capacity (gate enabled)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "8Gi"})},
				{Name: "b", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "8Gi"})},
			},
			consumableCapacityEnable: true,
			expectedDeviceClass:      "gpu.com",
			expectedCount:            1,
			expectedCapacity:         expectedCapacity(map[string]string{"memory": "8Gi"}),
		},
		{
			name: "capacity quantities semantically equal (1 vs 1000m)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "1"})},
				{Name: "b", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "1000m"})},
			},
			consumableCapacityEnable: true,
			expectedDeviceClass:      "gpu.com",
			expectedCount:            1,
			expectedCapacity:         expectedCapacity(map[string]string{"memory": "1"}),
		},
		{
			name:         "empty list",
			subRequests:  []resourcev1.DeviceSubRequest{},
			expectedSkip: true,
		},
		{
			name: "base subrequest with AllocationMode=All",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", AllocationMode: resourcev1.DeviceAllocationModeAll},
			},
			expectedSkip: true,
		},
		{
			name: "later subrequest with AllocationMode=All",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1},
				{Name: "b", DeviceClassName: "gpu.com", AllocationMode: resourcev1.DeviceAllocationModeAll},
			},
			expectedSkip: true,
		},
		{
			name: "empty DeviceClassName",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "", Count: 1},
			},
			expectedSkip: true,
		},
		{
			name: "inconsistent DeviceClassName",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1},
				{Name: "b", DeviceClassName: "nic.com", Count: 1},
			},
			expectedSkip: true,
		},
		{
			// matches the common upstream e2e pattern preferred=2 / fallback=1; current policy is to skip tracking
			name: "inconsistent Count (preferred=2 fallback=1)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "preferred", DeviceClassName: "gpu.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 2},
				{Name: "fallback", DeviceClassName: "gpu.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1},
			},
			expectedSkip: true,
		},
		{
			name: "inconsistent capacity (gate enabled)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "8Gi"})},
				{Name: "b", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "16Gi"})},
			},
			consumableCapacityEnable: true,
			expectedSkip:             true,
		},
		{
			name: "inconsistent capacity dimension set (gate enabled)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "8Gi"})},
				{Name: "b", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "8Gi", "cores": "4"})},
			},
			consumableCapacityEnable: true,
			expectedSkip:             true,
		},
		{
			name: "capacity missing on one side (gate enabled)",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 1},
				{Name: "b", DeviceClassName: "gpu.com", Count: 1, Capacity: capacity(map[string]string{"memory": "8Gi"})},
			},
			consumableCapacityEnable: true,
			expectedSkip:             true,
		},
		{
			name: "inconsistent capacity ignored when gate disabled",
			subRequests: []resourcev1.DeviceSubRequest{
				{Name: "a", DeviceClassName: "gpu.com", Count: 2, Capacity: capacity(map[string]string{"memory": "8Gi"})},
				{Name: "b", DeviceClassName: "gpu.com", Count: 2, Capacity: capacity(map[string]string{"memory": "16Gi"})},
			},
			consumableCapacityEnable: false,
			expectedDeviceClass:      "gpu.com",
			expectedCount:            2,
		},
	}

	// assertCapacity compares via Quantity.Cmp to avoid false negatives from DeepEqual
	// on differences in internal representation
	assertCapacity := func(t *testing.T, expected, actual map[string]resource.Quantity) {
		t.Helper()
		if !assert.Equal(t, len(expected), len(actual), "capacity dimension count mismatch: want %v, got %v", expected, actual) {
			return
		}
		for dim, want := range expected {
			got, ok := actual[dim]
			if !assert.True(t, ok, "missing capacity dimension %q", dim) {
				continue
			}
			assert.Zero(t, want.Cmp(got), "capacity dimension %q quantity mismatch: want %s, got %s", dim, want.String(), got.String())
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deviceClass, count, gotCapacity, skip := resolveFirstAvailableDRA("default/claim", "req", tt.subRequests, tt.consumableCapacityEnable)
			assert.Equal(t, tt.expectedSkip, skip, "unexpected skip")
			assert.Equal(t, tt.expectedDeviceClass, deviceClass, "unexpected deviceClass")
			assert.Equal(t, tt.expectedCount, count, "unexpected count")
			assertCapacity(t, tt.expectedCapacity, gotCapacity)
		})
	}
}

func pointerString(s string) *string {
	return &s
}
