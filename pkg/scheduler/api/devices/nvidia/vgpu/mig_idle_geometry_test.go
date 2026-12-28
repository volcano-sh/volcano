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
	"testing"

	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
)

func newTwoGroupMIGDevice(group1Count int) *GPUDevice {
	return &GPUDevice{
		UUID: "GPU-mig",
		MigTemplate: []config.Geometry{
			{
				Group: "group1",
				Instances: []config.MigTemplate{
					{Name: "1g.10gb", Memory: 10240, Count: group1Count},
				},
			},
			{
				Group: "group2",
				Instances: []config.MigTemplate{
					{Name: "3g.40gb", Memory: 40960, Count: 1},
				},
			},
		},
		MigUsage: config.MigInUse{Index: -1},
	}
}

func TestMIGUsageCanSwitchGeometryAfterAllInstancesAreReleased(t *testing.T) {
	gd := newTwoGroupMIGDevice(1)

	found, id, memory := findMatch(gd.UUID, 10240, gd.MigUsage, gd.MigTemplate)
	if !found || id != "GPU-mig[group1-0]" || memory != 10240 {
		t.Fatalf("first allocation = (%v, %q, %d), want (true, %q, %d)", found, id, memory, "GPU-mig[group1-0]", 10240)
	}
	if got := addMigUsed(gd, "group1", 0); got != 10240 {
		t.Fatalf("addMigUsed() = %d, want 10240", got)
	}
	if got := subMigUsed(gd, "group1", 0); got != 10240 {
		t.Fatalf("subMigUsed() = %d, want 10240", got)
	}
	if gd.MigUsage.Index != -1 {
		t.Fatalf("idle GPU keeps group index %d, want -1", gd.MigUsage.Index)
	}

	found, id, memory = findMatch(gd.UUID, 40960, gd.MigUsage, gd.MigTemplate)
	if !found || id != "GPU-mig[group2-0]" || memory != 40960 {
		t.Fatalf("allocation after release = (%v, %q, %d), want (true, %q, %d)", found, id, memory, "GPU-mig[group2-0]", 40960)
	}
}

func TestMIGUsageKeepsGeometryWhileAnInstanceRemains(t *testing.T) {
	gd := newTwoGroupMIGDevice(2)

	if got := addMigUsed(gd, "group1", 0); got != 10240 {
		t.Fatalf("add first instance = %d, want 10240", got)
	}
	if got := addMigUsed(gd, "group1", 1); got != 10240 {
		t.Fatalf("add second instance = %d, want 10240", got)
	}
	if got := subMigUsed(gd, "group1", 0); got != 10240 {
		t.Fatalf("release first instance = %d, want 10240", got)
	}
	if gd.MigUsage.Index != 0 {
		t.Fatalf("GPU with one instance still in use has group index %d, want 0", gd.MigUsage.Index)
	}

	if found, _, _ := findMatch(gd.UUID, 40960, gd.MigUsage, gd.MigTemplate); found {
		t.Fatal("GPU still in use by group1 should not switch to group2")
	}
	if got := subMigUsed(gd, "group1", 1); got != 10240 {
		t.Fatalf("release second instance = %d, want 10240", got)
	}
	if gd.MigUsage.Index != -1 {
		t.Fatalf("idle GPU keeps group index %d, want -1", gd.MigUsage.Index)
	}
	if found, id, memory := findMatch(gd.UUID, 40960, gd.MigUsage, gd.MigTemplate); !found || id != "GPU-mig[group2-0]" || memory != 40960 {
		t.Fatalf("allocation after last release = (%v, %q, %d), want (true, %q, %d)", found, id, memory, "GPU-mig[group2-0]", 40960)
	}
}

func TestMIGUsageIgnoresInvalidPosition(t *testing.T) {
	tests := []struct {
		name     string
		position int
	}{
		{name: "negative position", position: -1},
		{name: "position outside geometry", position: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gd := newTwoGroupMIGDevice(1)

			if got := addMigUsed(gd, "group1", tt.position); got != 0 {
				t.Fatalf("addMigUsed() = %d, want 0", got)
			}
			if gd.MigUsage.Index != -1 || len(gd.MigUsage.UsageList) != 0 {
				t.Fatalf("invalid add changed usage to index %d, list %v", gd.MigUsage.Index, gd.MigUsage.UsageList)
			}
			if got := subMigUsed(gd, "group1", tt.position); got != 0 {
				t.Fatalf("subMigUsed() = %d, want 0", got)
			}
			if gd.MigUsage.Index != -1 {
				t.Fatalf("invalid release changed group index to %d, want -1", gd.MigUsage.Index)
			}
		})
	}
}
