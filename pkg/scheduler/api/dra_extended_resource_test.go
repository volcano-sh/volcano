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
	"k8s.io/utils/ptr"
)

const (
	testGPU         v1.ResourceName = "example.com/gpu"
	testImplicitGPU                 = v1.ResourceName(resourceapi.ResourceDeviceClassPrefix + "gpu.example.com")
)

func buildTestDeviceClass(name string, extendedResourceName *string) *resourceapi.DeviceClass {
	return &resourceapi.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       resourceapi.DeviceClassSpec{ExtendedResourceName: extendedResourceName},
	}
}

func TestNewDRAExtendedResources(t *testing.T) {
	tests := []struct {
		name    string
		classes []*resourceapi.DeviceClass
		want    []v1.ResourceName
	}{
		{
			name: "no DeviceClasses",
		},
		{
			name:    "DeviceClass with extendedResourceName maps both names",
			classes: []*resourceapi.DeviceClass{buildTestDeviceClass("gpu.example.com", ptr.To(string(testGPU)))},
			want:    []v1.ResourceName{testGPU, testImplicitGPU},
		},
		{
			name:    "DeviceClass without extendedResourceName maps only the implicit name",
			classes: []*resourceapi.DeviceClass{buildTestDeviceClass("gpu.example.com", nil), nil},
			want:    []v1.ResourceName{testImplicitGPU},
		},
		{
			name:    "empty extendedResourceName is ignored",
			classes: []*resourceapi.DeviceClass{buildTestDeviceClass("gpu.example.com", ptr.To(""))},
			want:    []v1.ResourceName{testImplicitGPU},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewDRAExtendedResources(tt.classes)
			assert.Len(t, got.ScalarResources, len(tt.want))
			for _, name := range tt.want {
				assert.Equal(t, float64(draExtendedResourcePlaceholder), got.ScalarResources[name], name)
			}
		})
	}
}

func TestAddDRAExtendedResources(t *testing.T) {
	draExtendedResources := NewDRAExtendedResources([]*resourceapi.DeviceClass{buildTestDeviceClass("gpu.example.com", ptr.To(string(testGPU)))})

	tests := []struct {
		name                 string
		node                 *v1.Node
		draExtendedResources *Resource
		want                 map[v1.ResourceName]float64
	}{
		{
			name:                 "DRA-only node gets the placeholder",
			node:                 buildNode("dra", nil, BuildResourceList("4", "8Gi")),
			draExtendedResources: draExtendedResources,
			want:                 map[v1.ResourceName]float64{testGPU: draExtendedResourcePlaceholder, testImplicitGPU: draExtendedResourcePlaceholder},
		},
		{
			name:                 "device plugin node keeps its real amount",
			node:                 buildNode("plugin", nil, BuildResourceList("4", "8Gi", ScalarResource{Name: string(testGPU), Value: "2"})),
			draExtendedResources: draExtendedResources,
			want:                 map[v1.ResourceName]float64{testGPU: 2000, testImplicitGPU: draExtendedResourcePlaceholder},
		},
		{
			name:                 "zero allocatable is treated as not advertised",
			node:                 buildNode("zero", nil, BuildResourceList("4", "8Gi", ScalarResource{Name: string(testGPU), Value: "0"})),
			draExtendedResources: draExtendedResources,
			want:                 map[v1.ResourceName]float64{testGPU: draExtendedResourcePlaceholder, testImplicitGPU: draExtendedResourcePlaceholder},
		},
		{
			name: "nil DRA extended resources add nothing",
			node: buildNode("dra", nil, BuildResourceList("4", "8Gi")),
			want: map[v1.ResourceName]float64{testGPU: 0, testImplicitGPU: 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allocatable := tt.node.Status.Allocatable.DeepCopy()
			r := NewResource(tt.node.Status.Allocatable)
			AddDRAExtendedResources(r, tt.node, tt.draExtendedResources)
			assert.Equal(t, float64(4000), r.MilliCPU)
			for name, want := range tt.want {
				assert.Equal(t, want, r.ScalarResources[name], name)
			}
			assert.Equal(t, allocatable, tt.node.Status.Allocatable, "node allocatable must not change")
		})
	}
}
