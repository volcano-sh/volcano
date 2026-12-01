/*
Copyright 2023 The Volcano Authors.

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

package vgpu

import (
	"bytes"
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
)

func TestGetGPUMemoryOfPod(t *testing.T) {
	testCases := []struct {
		name string
		pod  *v1.Pod
		want uint
	}{
		{
			name: "GPUs required only in Containers",
			pod: &v1.Pod{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Resources: v1.ResourceRequirements{
								Limits: v1.ResourceList{
									config.VolcanoVGPUNumber: resource.MustParse("1"),
									config.VolcanoVGPUMemory: resource.MustParse("3000"),
								},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits: v1.ResourceList{
									config.VolcanoVGPUNumber: resource.MustParse("3"),
									config.VolcanoVGPUMemory: resource.MustParse("5000"),
								},
							},
						},
					},
				},
			},
			want: 4,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := resourcereqs(tc.pod)
			if got[0].Nums != 1 || got[0].Memreq != 3000 || got[1].Nums != 3 || got[1].Memreq != 5000 {
				t.Errorf("unexpected result, got: %v", got)
			}
		})
	}
}

func TestAddResource(t *testing.T) {
	testCases := []struct {
		name        string
		annotations map[string]string
		pod         *v1.Pod
		devices     map[int]*GPUDevice
		sharing     SharingFactory
		wantAdded   bool
	}{
		{
			name: "Pod assigned to known GPU UUID",
			annotations: map[string]string{
				AssignedIDsAnnotations: "GPU-1234,NVIDIA,16384,0",
			},
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:  types.UID("pod-abc"),
					Name: "test-pod",
				},
			},
			devices: map[int]*GPUDevice{
				0: {
					UUID:   "GPU-1234",
					PodMap: map[string]*GPUUsage{},
				},
			},
			sharing:   sharingRegistry["hami-core"],
			wantAdded: true,
		},
		{
			name: "Pod assigned to unknown GPU UUID",
			annotations: map[string]string{
				AssignedIDsAnnotations: "GPU-5678,NVIDIA,16384,0",
			},
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:  types.UID("pod-def"),
					Name: "test-pod2",
				},
			},
			devices: map[int]*GPUDevice{
				0: {
					UUID:   "GPU-1234",
					PodMap: map[string]*GPUUsage{},
				},
			},
			sharing:   sharingRegistry["hami-core"],
			wantAdded: false,
		},
		{
			name:        "Pod without AssignedIDsAnnotations",
			annotations: map[string]string{},
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:  types.UID("pod-xyz"),
					Name: "test-pod3",
				},
			},
			devices: map[int]*GPUDevice{
				0: {
					UUID:   "GPU-1234",
					PodMap: map[string]*GPUUsage{},
				},
			},
			sharing:   sharingRegistry["hami-core"],
			wantAdded: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gs := &GPUDevices{
				Device:  tc.devices,
				Sharing: tc.sharing,
			}

			gs.addResource(tc.annotations, tc.pod)

			found := false
			for _, d := range gs.Device {
				if _, ok := d.PodMap[string(tc.pod.UID)]; ok {
					found = true
					break
				}
			}

			if found != tc.wantAdded {
				t.Errorf("expected pod added: %v, got: %v", tc.wantAdded, found)
			}
		})
	}
}

func TestResetDeviceMetricsOnlyClearsTargetGPU(t *testing.T) {
	devices := makeGPUDevices("pod-metrics-node", 2, 32768, 4)
	target, other := devices.Device[0], devices.Device[1]
	target.UUID, other.UUID = "GPU-metrics-reset", "GPU-metrics-keep"
	registry := prometheus.NewRegistry()
	registry.MustRegister(VGPUPodMemoryAllocated, VGPUPodCoreAllocated)
	addPod := func(card *GPUDevice, name string) {
		t.Helper()
		pod := makeVGPUPod(name, "default", name, 1024, false, "")
		pod.Annotations[AssignedIDsAnnotations] = card.UUID + ",NVIDIA,1024,25:"
		before := testutil.CollectAndCount(registry)
		devices.AddResource(pod)
		t.Cleanup(func() {
			devices.SubResource(pod)
			for _, gauge := range []*prometheus.GaugeVec{
				VGPUDevicesMemoryTotal, VGPUDevicesSharedNumber, VGPUDevicesAllocatedMemory, VGPUDevicesAllocatedCores,
			} {
				gauge.DeleteLabelValues(card.UUID, devices.Name)
			}
		})
		if got := testutil.CollectAndCount(registry) - before; got != 2 {
			t.Fatalf("pod %s added %d series, want one for memory and one for cores", name, got)
		}
	}

	addPod(other, "resident")
	withoutTarget, err := testutil.GatherAndFormat(registry, expfmt.TypeTextPlain,
		"volcano_vgpu_device_memory_allocation_for_a_certain_pod",
		"volcano_vgpu_device_core_allocation_for_a_certain_pod",
	)
	if err != nil {
		t.Fatal(err)
	}
	addPod(target, "worker")
	ResetDeviceMetrics(target.UUID, devices.Name, float64(target.Memory))
	if err := testutil.GatherAndCompare(registry, bytes.NewReader(withoutTarget)); err != nil {
		t.Fatal(err)
	}
}

func TestAddResourceSetsPodGroupKey(t *testing.T) {
	// When a pod with a PodGroup annotation is added, the GPUUsage should have PodGroupKey set.
	gs := &GPUDevices{
		Device: map[int]*GPUDevice{
			0: {
				UUID:   "GPU-1234",
				PodMap: map[string]*GPUUsage{},
			},
		},
		Sharing: sharingRegistry["hami-core"],
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("pod-with-group"),
			Namespace: "default",
			Annotations: map[string]string{
				AssignedIDsAnnotations:             "GPU-1234,NVIDIA,4096,0",
				v1beta1.KubeGroupNameAnnotationKey: "my-job-pg",
			},
		},
	}
	gs.addResource(pod.Annotations, pod)

	usage, ok := gs.Device[0].PodMap[string(pod.UID)]
	if !ok {
		t.Fatal("expected pod to be in PodMap")
	}
	if usage.PodGroupKey != "default/my-job-pg" {
		t.Errorf("expected PodGroupKey %q, got %q", "default/my-job-pg", usage.PodGroupKey)
	}
}

func podWithVGPUAnnotations(phase string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "default",
			Annotations: map[string]string{
				AssignedNodeAnnotations:          "node-a",
				AssignedIDsAnnotations:           "GPU-aaaa,NVIDIA,80,0:",
				AssignedIDsToAllocateAnnotations: "GPU-aaaa,NVIDIA,80,0:",
				AssignedTimeAnnotations:          "1700000000",
				BindTimeAnnotations:              "1700000000",
				DeviceBindPhase:                  phase,
				"keep-me":                        "yes",
			},
		},
	}
}

// TestReleaseReturnsSpeculativeAnnotationKeys verifies that Release only reports
// the speculative annotation keys that should be removed from TaskInfo.PodAnnotations.
func TestReleaseReturnsSpeculativeAnnotationKeys(t *testing.T) {
	pod := podWithVGPUAnnotations("allocating")
	client := fake.NewSimpleClientset(pod)
	gs := &GPUDevices{Name: "node-a"}

	reservation, err := gs.Release(client, pod)
	if err != nil {
		t.Fatalf("Release returned error: %v", err)
	}

	got, err := client.CoreV1().Pods("default").Get(context.Background(), "worker-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	for _, k := range []string{
		AssignedNodeAnnotations, AssignedIDsAnnotations,
		AssignedIDsToAllocateAnnotations, DeviceBindPhase,
	} {
		if _, ok := got.Annotations[k]; !ok {
			t.Errorf("apiserver annotation %s should not be removed during Release", k)
		}
		if reservation == nil || reservation.Annotations == nil {
			t.Fatalf("Release should return annotation keys removed from TaskInfo.PodAnnotations")
		}
		if _, ok := reservation.Annotations[k]; !ok {
			t.Errorf("reservation should request deletion of annotation %s", k)
		}
	}
	if got.Annotations["keep-me"] != "yes" {
		t.Errorf("non-device annotation must be preserved on apiserver")
	}
}

// A committed/running pod (device plugin set bind-phase=success) must NOT be stripped,
// even when deallocated (e.g. preemption), to avoid disrupting a running container.
func TestReleaseKeepsCommittedAnnotations(t *testing.T) {
	pod := podWithVGPUAnnotations("success")
	client := fake.NewSimpleClientset(pod)
	gs := &GPUDevices{Name: "node-a"}

	if _, err := gs.Release(client, pod); err != nil {
		t.Fatalf("Release returned error: %v", err)
	}
	if pod.Annotations[AssignedNodeAnnotations] != "node-a" {
		t.Errorf("committed pod's vgpu-node must be preserved in-memory")
	}
	got, _ := client.CoreV1().Pods("default").Get(context.Background(), "worker-0", metav1.GetOptions{})
	if got.Annotations[AssignedIDsAnnotations] == "" {
		t.Errorf("committed pod's vgpu-ids-new must be preserved on apiserver")
	}
}
