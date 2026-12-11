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

package devices

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	testCountName      = "volcano.sh/vgpu-number"
	testMemoryName     = "volcano.sh/vgpu-memory"
	testPercentageName = "volcano.sh/vgpu-memory-percentage"
	testCoreName       = "volcano.sh/vgpu-cores"
)

func TestExtractResourceRequest(t *testing.T) {
	tests := []struct {
		name   string
		limits v1.ResourceList
		want   ContainerDeviceRequest
	}{
		{
			name: "request within int32 range",
			limits: v1.ResourceList{
				testCountName:  resource.MustParse("2"),
				testMemoryName: resource.MustParse("4096"),
				testCoreName:   resource.MustParse("25"),
			},
			want: ContainerDeviceRequest{
				Nums:             2,
				Type:             "NVIDIA",
				Memreq:           4096,
				MemPercentagereq: 101,
				Coresreq:         25,
			},
		},
		{
			// "3Gi" is a valid extended resource quantity, but the unit of
			// vgpu-memory is MB, so the request is far beyond any device.
			name: "memory above int32 range saturates",
			limits: v1.ResourceList{
				testCountName:  resource.MustParse("1"),
				testMemoryName: resource.MustParse("3Gi"),
			},
			want: ContainerDeviceRequest{
				Nums:             1,
				Type:             "NVIDIA",
				Memreq:           math.MaxInt32,
				MemPercentagereq: 101,
			},
		},
		{
			name: "device count above int32 range saturates",
			limits: v1.ResourceList{
				testCountName:  resource.MustParse("4Gi"),
				testMemoryName: resource.MustParse("4096"),
			},
			want: ContainerDeviceRequest{
				Nums:             math.MaxInt32,
				Type:             "NVIDIA",
				Memreq:           4096,
				MemPercentagereq: 101,
			},
		},
		{
			name: "cores above int32 range saturates",
			limits: v1.ResourceList{
				testCountName:  resource.MustParse("1"),
				testMemoryName: resource.MustParse("4096"),
				testCoreName:   resource.MustParse("3Gi"),
			},
			want: ContainerDeviceRequest{
				Nums:             1,
				Type:             "NVIDIA",
				Memreq:           4096,
				MemPercentagereq: 101,
				Coresreq:         math.MaxInt32,
			},
		},
		{
			name: "memory percentage above int32 range saturates",
			limits: v1.ResourceList{
				testCountName:      resource.MustParse("1"),
				testPercentageName: resource.MustParse("3Gi"),
			},
			want: ContainerDeviceRequest{
				Nums:             1,
				Type:             "NVIDIA",
				MemPercentagereq: math.MaxInt32,
			},
		},
		{
			name: "memory above int64 range saturates",
			limits: v1.ResourceList{
				testCountName:  resource.MustParse("1"),
				testMemoryName: resource.MustParse("10E"),
			},
			want: ContainerDeviceRequest{
				Nums:             1,
				Type:             "NVIDIA",
				Memreq:           math.MaxInt32,
				MemPercentagereq: 101,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "gpu-pod", Namespace: "default"},
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:      "worker",
							Resources: v1.ResourceRequirements{Limits: tt.limits},
						},
					},
				},
			}

			got := ExtractResourceRequest(pod, "NVIDIA", testCountName, testMemoryName,
				testPercentageName, testCoreName)

			require.Len(t, got, 1)
			assert.Equal(t, tt.want, got[0])
		})
	}
}
