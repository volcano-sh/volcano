/*
Copyright 2022 The Volcano Authors.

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

package util

import (
	"math"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestGetPodQuotaUsage(t *testing.T) {
	resList := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1000m"),
		corev1.ResourceMemory: resource.MustParse("1000Mi"),
		"nvidia.com/gpu":      resource.MustParse("1"),
		"hugepages-test":      resource.MustParse("2000"),
	}

	container := corev1.Container{
		Resources: corev1.ResourceRequirements{
			Requests: resList,
			Limits:   resList,
		},
	}

	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{container, container},
		},
	}

	expected := map[string]int64{
		"count/pods":              1,
		"cpu":                     2,
		"memory":                  1024 * 1024 * 2000,
		"nvidia.com/gpu":          2,
		"hugepages-test":          4000,
		"limits.cpu":              2,
		"limits.memory":           1024 * 1024 * 2000,
		"requests.memory":         1024 * 1024 * 2000,
		"requests.nvidia.com/gpu": 2,
		"requests.hugepages-test": 4000,
		"pods":                    1,
		"requests.cpu":            2,
	}

	res := GetPodQuotaUsage(pod)
	for name, quantity := range expected {
		value, ok := res[corev1.ResourceName(name)]
		if !ok {
			t.Errorf("Resource %s should exists in pod resources", name)
		} else if quantity != value.Value() {
			t.Errorf("Resource %s 's value %d should equal to %d", name, quantity, value.Value())
		}
	}
}

func TestCalTaskRequests(t *testing.T) {
	resList := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("1Gi"),
	}

	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: resList,
						Limits:   resList,
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		replicas    int32
		wantEmpty   bool
		wantCPU     int64
		wantMemory  int64
		wantPodsNum int64
	}{
		{
			name:      "negative replicas",
			replicas:  -1,
			wantEmpty: true,
		},
		{
			name:      "zero replicas",
			replicas:  0,
			wantEmpty: true,
		},
		{
			name:        "one replica",
			replicas:    1,
			wantCPU:     500,
			wantMemory:  1 << 30,
			wantPodsNum: 1,
		},
		{
			name:        "odd replica count",
			replicas:    7,
			wantCPU:     3500,
			wantMemory:  7 << 30,
			wantPodsNum: 7,
		},
		{
			name:        "power of two replica count",
			replicas:    1024,
			wantCPU:     512000,
			wantMemory:  1024 << 30,
			wantPodsNum: 1024,
		},
		{
			// A replica count this large is accepted by the Job and PodGroup
			// APIs, so computing the requests must not take one addition per
			// replica.
			name:        "largest accepted replica count",
			replicas:    math.MaxInt32,
			wantCPU:     500 * int64(math.MaxInt32),
			wantMemory:  int64(math.MaxInt32) << 30,
			wantPodsNum: math.MaxInt32,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalTaskRequests(pod, tt.replicas)
			if tt.wantEmpty {
				if len(got) != 0 {
					t.Fatalf("CalTaskRequests(pod, %d) = %v, want no resources", tt.replicas, got)
				}
				return
			}

			cpu := got[corev1.ResourceCPU]
			if cpu.MilliValue() != tt.wantCPU {
				t.Errorf("cpu = %dm, want %dm", cpu.MilliValue(), tt.wantCPU)
			}
			memory := got[corev1.ResourceMemory]
			if memory.Value() != tt.wantMemory {
				t.Errorf("memory = %d, want %d", memory.Value(), tt.wantMemory)
			}
			pods := got[corev1.ResourcePods]
			if pods.Value() != tt.wantPodsNum {
				t.Errorf("pods = %d, want %d", pods.Value(), tt.wantPodsNum)
			}
		})
	}
}
