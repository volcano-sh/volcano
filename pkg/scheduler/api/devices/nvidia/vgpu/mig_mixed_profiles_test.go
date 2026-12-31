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

package vgpu

import (
	"fmt"
	"testing"

	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
)

// mixedGeometry has one large and three small instances per GPU: an H200
// partitioned into one 4g.71gb and three 1g.18gb instances.
func mixedGeometry() config.Geometry {
	return config.Geometry{
		Group: "mixed",
		Instances: []config.MigTemplate{
			{Name: "4g.71gb", Memory: 71424, Count: 1},
			{Name: "1g.18gb", Memory: 16384, Count: 3},
		},
	}
}

const (
	reqSmall = 1600 * 10 // 1g workload at gpuMemoryFactor 10
	reqLarge = 6000 * 10 // 4g workload at gpuMemoryFactor 10
)

// A GPU with one profile in use must still offer the free instances of the
// other profiles: the usage list holds only the profiles in use, and a profile
// without an entry has all its instances free.
func TestPickFromGroup_MixedProfiles(t *testing.T) {
	tests := []struct {
		name         string
		usage        config.MIGS
		request      uint
		wantFit      bool
		wantPosition int
		wantMem      uint
	}{
		{
			name:    "4g in use, 1g requested: first 1g",
			usage:   config.MIGS{{Name: "4g.71gb", Memory: 71424, UsedIndex: []int{0}}},
			request: reqSmall, wantFit: true, wantPosition: 1, wantMem: 16384,
		},
		{
			name:    "all 1g in use, 4g requested: the 4g",
			usage:   config.MIGS{{Name: "1g.18gb", Memory: 16384, UsedIndex: []int{0, 1, 2}}},
			request: reqLarge, wantFit: true, wantPosition: 0, wantMem: 71424,
		},
		{
			name:    "one 1g in use, 4g requested: the 4g",
			usage:   config.MIGS{{Name: "1g.18gb", Memory: 16384, UsedIndex: []int{0}}},
			request: reqLarge, wantFit: true, wantPosition: 0, wantMem: 71424,
		},
		{
			name:    "one 1g in use, 1g requested: next free 1g",
			usage:   config.MIGS{{Name: "1g.18gb", Memory: 16384, UsedIndex: []int{0}}},
			request: reqSmall, wantFit: true, wantPosition: 2, wantMem: 16384,
		},
		{
			name:    "middle 1g freed: it is reused",
			usage:   config.MIGS{{Name: "4g.71gb", Memory: 71424, UsedIndex: []int{0}}, {Name: "1g.18gb", Memory: 16384, UsedIndex: []int{0, 2}}},
			request: reqSmall, wantFit: true, wantPosition: 2, wantMem: 16384,
		},
		{
			name:    "4g in use, 4g requested: no room, 1g is too small",
			usage:   config.MIGS{{Name: "4g.71gb", Memory: 71424, UsedIndex: []int{0}}},
			request: reqLarge, wantFit: false, wantPosition: -1,
		},
		{
			name:    "GPU full",
			usage:   config.MIGS{{Name: "4g.71gb", Memory: 71424, UsedIndex: []int{0}}, {Name: "1g.18gb", Memory: 16384, UsedIndex: []int{0, 1, 2}}},
			request: reqSmall, wantFit: false, wantPosition: -1,
		},
		{
			name:    "empty GPU, 1g requested: smallest fitting profile",
			request: reqSmall, wantFit: true, wantPosition: 1, wantMem: 16384,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fit, pos, mem := pickFromGroup(mixedGeometry(), tt.usage, tt.request)
			if fit != tt.wantFit || pos != tt.wantPosition || (tt.wantFit && mem != tt.wantMem) {
				t.Fatalf("pickFromGroup = (%v, %d, %d), want (%v, %d, %d)", fit, pos, mem, tt.wantFit, tt.wantPosition, tt.wantMem)
			}
		})
	}
}

// End to end through the MIG sharing handler with gpuMemoryFactor 10: a large
// workload on the 4g instance, then three small ones on the same GPU, each on
// its own 1g instance, and a fourth that no longer fits.
func TestMIGFactory_MixedProfilesOnOneGPU(t *testing.T) {
	config.InitDevicesConfig("", "")
	cfg := config.GetConfig()
	prev := cfg.NvidiaConfig.GPUMemoryFactor
	cfg.NvidiaConfig.GPUMemoryFactor = 10
	t.Cleanup(func() { cfg.NvidiaConfig.GPUMemoryFactor = prev })

	gd := &GPUDevice{
		UUID: "GPU-0", PodMap: map[string]*GPUUsage{},
		MigTemplate: []config.Geometry{mixedGeometry()},
		MigUsage:    config.MigInUse{Index: -1},
	}
	f := MIGFactory{}
	place := func(pod string, mem uint) (bool, string) {
		t.Helper()
		// The scheduler tries on a copy of the GPU and records the pod on bind;
		// the copy must not share the usage list with the live device.
		probe := (&GPUDevices{Device: map[int]*GPUDevice{0: gd}}).DeepCopy().(*GPUDevices)
		ok, dev := f.TryAddPod(probe.Device[0], mem, 0)
		if !ok {
			return false, ""
		}
		if err := f.AddPod(gd, mem, 0, pod, dev); err != nil {
			t.Fatalf("AddPod %s: %v", pod, err)
		}
		return true, dev
	}

	if ok, dev := place("large", 6000); !ok || dev != "GPU-0[mixed-0]" {
		t.Fatalf("large placement = %v %q, want the 4g", ok, dev)
	}
	seen := map[string]bool{}
	for i := 1; i <= 3; i++ {
		ok, dev := place(fmt.Sprintf("small-%d", i), 1600)
		if !ok {
			t.Fatalf("small workload %d did not fit beside the large one", i)
		}
		if seen[dev] {
			t.Fatalf("small workload %d got %s twice", i, dev)
		}
		seen[dev] = true
	}
	if ok, dev := place("small-4", 1600); ok {
		t.Fatalf("a fourth 1g workload fitted (%s) on a GPU with three 1g instances", dev)
	}
	if gd.UsedNum != 4 || gd.UsedMem != 7142+3*1638 {
		t.Fatalf("GPU usage num=%d mem=%d, want 4 / %d", gd.UsedNum, gd.UsedMem, 7142+3*1638)
	}
}
