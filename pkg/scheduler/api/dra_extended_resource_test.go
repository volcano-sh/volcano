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

package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/deviceclass/extendedresourcecache"
	"k8s.io/klog/v2/ktesting"
	fwk "k8s.io/kube-scheduler/framework"
)

const testGPU v1.ResourceName = "example.com/gpu"

// newTestDRAResolver returns the DeviceClass resolver used by the DRA manager, populated with one
// DeviceClass per extended resource name in mapped.
func newTestDRAResolver(t *testing.T, mapped ...v1.ResourceName) fwk.DeviceClassResolver {
	logger, _ := ktesting.NewTestContext(t)
	resolver := extendedresourcecache.NewExtendedResourceCache(logger)
	for _, name := range mapped {
		resourceName := string(name)
		resolver.OnAdd(&resourceapi.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: "class-" + resourceName},
			Spec:       resourceapi.DeviceClassSpec{ExtendedResourceName: &resourceName},
		}, true)
	}
	return resolver
}

func TestIsDRADelegatedResource(t *testing.T) {
	draOnlyNode := buildNode("dra", nil, BuildResourceList("4", "8Gi"))
	devicePluginNode := buildNode("plugin", nil, BuildResourceList("4", "8Gi", ScalarResource{Name: string(testGPU), Value: "2"}))
	exhaustedPluginNode := buildNode("exhausted", nil, BuildResourceList("4", "8Gi", ScalarResource{Name: string(testGPU), Value: "0"}))

	tests := []struct {
		name     string
		resource v1.ResourceName
		node     *v1.Node
		mapped   []v1.ResourceName
		noResolv bool
		want     bool
	}{
		{name: "mapped resource on a DRA-only node is delegated", resource: testGPU, node: draOnlyNode, mapped: []v1.ResourceName{testGPU}, want: true},
		{name: "mapped resource with zero allocatable is delegated", resource: testGPU, node: exhaustedPluginNode, mapped: []v1.ResourceName{testGPU}, want: true},
		{name: "mapped resource without a node only checks the mapping", resource: testGPU, mapped: []v1.ResourceName{testGPU}, want: true},
		{name: "node serving the resource through a device plugin is not delegated", resource: testGPU, node: devicePluginNode, mapped: []v1.ResourceName{testGPU}},
		{name: "resource without a DeviceClass is not delegated", resource: testGPU, node: draOnlyNode},
		{name: "native resource is never delegated", resource: v1.ResourceCPU, node: draOnlyNode, mapped: []v1.ResourceName{v1.ResourceCPU}},
		{name: "nil resolver disables delegation", resource: testGPU, node: draOnlyNode, noResolv: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resolver fwk.DeviceClassResolver
			if !tt.noResolv {
				resolver = newTestDRAResolver(t, tt.mapped...)
			}
			assert.Equal(t, tt.want, IsDRADelegatedResource(tt.resource, tt.node, resolver))
		})
	}
}

func TestResourceWithoutDRADelegatedResources(t *testing.T) {
	draOnlyNode := buildNode("dra", nil, BuildResourceList("4", "8Gi"))
	devicePluginNode := buildNode("plugin", nil, BuildResourceList("4", "8Gi", ScalarResource{Name: string(testGPU), Value: "2"}))
	gpuRequest := BuildResourceList("1", "1Gi", ScalarResource{Name: string(testGPU), Value: "1"})

	tests := []struct {
		name     string
		node     *v1.Node
		mapped   []v1.ResourceName
		want     *Resource
		wantSame bool
	}{
		{
			name:   "delegated resource is removed",
			node:   draOnlyNode,
			mapped: []v1.ResourceName{testGPU},
			want:   NewResource(BuildResourceList("1", "1Gi")),
		},
		{
			name:     "resource served by a device plugin is kept",
			node:     devicePluginNode,
			mapped:   []v1.ResourceName{testGPU},
			want:     NewResource(gpuRequest),
			wantSame: true,
		},
		{
			name:     "resource without a DeviceClass is kept",
			node:     draOnlyNode,
			want:     NewResource(gpuRequest),
			wantSame: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := NewResource(gpuRequest)
			got := req.WithoutDRADelegatedResources(tt.node, newTestDRAResolver(t, tt.mapped...))

			assert.True(t, tt.want.Equal(got, Zero), "got %s, want %s", got, tt.want)
			assert.Equal(t, tt.wantSame, got == req, "a request with nothing delegated must be returned without a copy")
			assert.True(t, NewResource(gpuRequest).Equal(req, Zero), "the input request must not be mutated, got %s", req)
		})
	}
}

func TestResourceWithoutClusterDRADelegatedResources(t *testing.T) {
	gpuRequest := BuildResourceList("1", "1Gi", ScalarResource{Name: string(testGPU), Value: "1"})

	tests := []struct {
		name     string
		total    *Resource
		mapped   []v1.ResourceName
		want     *Resource
		wantSame bool
	}{
		{
			name:   "mapped resource missing from the cluster total is removed",
			total:  NewResource(BuildResourceList("4", "8Gi")),
			mapped: []v1.ResourceName{testGPU},
			want:   NewResource(BuildResourceList("1", "1Gi")),
		},
		{
			name:     "mapped resource served by a device plugin somewhere in the cluster is kept",
			total:    NewResource(BuildResourceList("4", "8Gi", ScalarResource{Name: string(testGPU), Value: "2"})),
			mapped:   []v1.ResourceName{testGPU},
			want:     NewResource(gpuRequest),
			wantSame: true,
		},
		{
			name:     "resource without a DeviceClass is kept",
			total:    NewResource(BuildResourceList("4", "8Gi")),
			want:     NewResource(gpuRequest),
			wantSame: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := NewResource(gpuRequest)
			got := req.WithoutClusterDRADelegatedResources(tt.total, newTestDRAResolver(t, tt.mapped...))

			assert.True(t, tt.want.Equal(got, Zero), "got %s, want %s", got, tt.want)
			assert.Equal(t, tt.wantSame, got == req, "a request with nothing left out must be returned without a copy")
			assert.True(t, NewResource(gpuRequest).Equal(req, Zero), "the input request must not be mutated, got %s", req)
		})
	}
}
