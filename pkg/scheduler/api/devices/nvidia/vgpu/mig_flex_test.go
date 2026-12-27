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
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"volcano.sh/volcano/pkg/scheduler/api/devices"
	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
)

const (
	flexGPUMemory = 40960
	req1g         = 4000
	req2g         = 9000
	req4g         = 19000
)

func migPlacements(size uint32, starts ...uint32) []MigPlacement {
	placements := make([]MigPlacement, 0, len(starts))
	for _, start := range starts {
		placements = append(placements, MigPlacement{Start: start, Size: size})
	}
	return placements
}

// a100Profiles is the placement table of an A100 40GB.
func a100Profiles() []MigProfile {
	return []MigProfile{
		{Name: "1g.5gb", MemoryMB: 4864, Placements: migPlacements(1, 0, 1, 2, 3, 4, 5, 6)},
		{Name: "2g.10gb", MemoryMB: 9856, Placements: migPlacements(2, 0, 2, 4)},
		{Name: "3g.20gb", MemoryMB: 19968, Placements: migPlacements(4, 0, 4)},
		{Name: "4g.20gb", MemoryMB: 19968, Placements: migPlacements(4, 0)},
		{Name: "7g.40gb", MemoryMB: 40192, Placements: migPlacements(8, 0)},
	}
}

func a100Profile(t *testing.T, name string) MigProfile {
	t.Helper()
	profile, ok := findMigProfile(a100Profiles(), name)
	if !ok {
		t.Fatalf("no profile %s", name)
	}
	return profile
}

func newFlexDevice(uuid string) *GPUDevice {
	return &GPUDevice{
		UUID:        uuid,
		Number:      10,
		Memory:      flexGPUMemory,
		Type:        "NVIDIA-A100",
		Health:      true,
		PodMap:      map[string]*GPUUsage{},
		MigProfiles: a100Profiles(),
	}
}

func flexNode(profiles string, uuids ...string) *v1.Node {
	register := ""
	for _, uuid := range uuids {
		register += fmt.Sprintf("%s,10,%d,NVIDIA-A100,true,mig:", uuid, flexGPUMemory)
	}
	annotations := map[string]string{config.VolcanoVGPURegister: register}
	if profiles != "" {
		annotations[NodeMigProfilesAnnotation] = profiles
	}
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1", Annotations: annotations},
		Status: v1.NodeStatus{Allocatable: v1.ResourceList{
			config.VolcanoVGPUNumber: resource.MustParse("10"),
			config.VolcanoVGPUCores:  resource.MustParse("100"),
			config.VolcanoVGPUMemory: resource.MustParse("40960"),
		}},
	}
}

func a100ProfilesAnnotation(t *testing.T, uuids ...string) string {
	t.Helper()
	reported := map[string][]MigProfile{}
	for _, uuid := range uuids {
		reported[uuid] = a100Profiles()
	}
	raw, err := json.Marshal(reported)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func newFlexDevices(t *testing.T, uuids ...string) *GPUDevices {
	t.Helper()
	gs := NewGPUDevices("node-1", flexNode(a100ProfilesAnnotation(t, uuids...), uuids...))
	if gs == nil {
		t.Fatal("node was not registered")
	}
	return gs
}

// flexPod has one container per memory request; a request of 0 asks for a whole GPU.
func flexPod(uid string, annotations map[string]string, memories ...int64) *v1.Pod {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: uid, Namespace: "default", UID: types.UID(uid), Annotations: annotations}}
	for _, memory := range memories {
		limits := v1.ResourceList{config.VolcanoVGPUNumber: resource.MustParse("1")}
		if memory > 0 {
			limits[config.VolcanoVGPUMemory] = *resource.NewQuantity(memory, resource.DecimalSI)
		}
		pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{Resources: v1.ResourceRequirements{Limits: limits}})
	}
	return pod
}

func enableVGPU(t *testing.T) {
	t.Helper()
	previous := devices.GetDeviceFlags()
	devices.SetDeviceFlags(devices.DeviceFlags{VGPUEnable: true})
	t.Cleanup(func() { devices.SetDeviceFlags(previous) })
}

func setMemoryFactor(t *testing.T, factor uint) {
	t.Helper()
	config.InitDevicesConfig("", "")
	previous := config.GetConfig().NvidiaConfig.GPUMemoryFactor
	config.GetConfig().NvidiaConfig.GPUMemoryFactor = factor
	t.Cleanup(func() { config.GetConfig().NvidiaConfig.GPUMemoryFactor = previous })
}

func flexIDs(pd []ContainerDevices) []string {
	var ids []string
	for _, ctr := range pd {
		for _, dev := range ctr {
			ids = append(ids, dev.UUID)
		}
	}
	return ids
}

func allocateFlex(t *testing.T, gs *GPUDevices, pod *v1.Pod) []string {
	t.Helper()
	reservation, err := gs.Allocate(nil, pod)
	if err != nil || reservation == nil {
		t.Fatalf("allocate %s: reservation=%v err=%v", pod.Name, reservation, err)
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	for key, value := range reservation.Annotations {
		pod.Annotations[key] = value
	}
	return flexIDs(DecodePodDevices(pod.Annotations[AssignedIDsAnnotations]))
}

func assertNoOverlap(t *testing.T, gd *GPUDevice) {
	t.Helper()
	for i, a := range gd.MigAllocations {
		for _, b := range gd.MigAllocations[i+1:] {
			if migPlacementsOverlap(a.Placement, b.Placement) {
				t.Fatalf("allocations %s and %s overlap", a.DeviceID, b.DeviceID)
			}
		}
	}
}

func assertUsage(t *testing.T, gd *GPUDevice, num, mem uint) {
	t.Helper()
	if gd.UsedNum != num || gd.UsedMem != mem || uint(len(gd.MigAllocations)) != num {
		t.Fatalf("usage: got num=%d mem=%d allocations=%d, want num=%d mem=%d", gd.UsedNum, gd.UsedMem, len(gd.MigAllocations), num, mem)
	}
}

func TestMigLayoutRank(t *testing.T) {
	layout := newMigLayout(a100Profiles())
	if layout.sliceCount != 8 || len(layout.regions) != 2 || layout.reserved != 1 {
		t.Fatalf("unexpected layout %+v", layout)
	}
	tests := []struct {
		name     string
		occupied []MigPlacement
		profile  string
		want     []uint32
	}{
		{name: "1g fills the first half from the edge", profile: "1g.5gb", want: []uint32{0, 1, 2, 3, 6, 5, 4}},
		{name: "3g goes to the reserved half", profile: "3g.20gb", want: []uint32{4, 0}},
		{name: "2g keeps a half empty", profile: "2g.10gb", want: []uint32{0, 2, 4}},
		{name: "1g joins the used half", occupied: migPlacements(1, 5), profile: "1g.5gb", want: []uint32{6, 4, 0, 1, 2, 3}},
		{name: "2g joins the used half", occupied: migPlacements(1, 0), profile: "2g.10gb", want: []uint32{2, 4}},
		{name: "occupied placements are not offered", occupied: migPlacements(4, 0), profile: "4g.20gb", want: nil},
		{name: "7g needs an empty card", occupied: migPlacements(1, 6), profile: "7g.40gb", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []uint32
			for _, p := range layout.rank(tt.occupied, a100Profile(t, tt.profile)) {
				got = append(got, p.Start)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got starts %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMigLayoutUnknownTable(t *testing.T) {
	straddling := []MigProfile{
		{Name: "a", MemoryMB: 10, Placements: migPlacements(2, 1, 0)},
		{Name: "b", MemoryMB: 20, Placements: migPlacements(4, 0)},
	}
	layout := newMigLayout(straddling)
	if len(layout.regions) != 1 {
		t.Fatalf("a placement across the midpoint must give one region, got %+v", layout.regions)
	}
	if got := layout.rank(nil, straddling[0]); got[0].Start != 0 || got[1].Start != 1 {
		t.Fatalf("one region must rank by start, got %+v", got)
	}

	if layout := newMigLayout(nil); layout.sliceCount != 0 || len(layout.rank(nil, MigProfile{})) != 0 {
		t.Fatalf("empty table must offer nothing, got %+v", layout)
	}
	single := []MigProfile{{Name: "whole", MemoryMB: 10, Placements: migPlacements(1, 0)}}
	if _, placement, ok := selectMigCandidate(single, nil, 10, nil); !ok || placement != (MigPlacement{Start: 0, Size: 1}) {
		t.Fatalf("one-slice card: got %+v ok=%v", placement, ok)
	}
}

func TestMigLayoutPlace(t *testing.T) {
	layout := newMigLayout(a100Profiles())
	profiles := func(names ...string) []MigProfile {
		var out []MigProfile
		for _, name := range names {
			out = append(out, a100Profile(t, name))
		}
		return out
	}
	tests := []struct {
		name      string
		occupied  []MigPlacement
		requested []string
		wantOK    bool
	}{
		{name: "1g and 4g share an empty card", requested: []string{"1g.5gb", "4g.20gb"}, wantOK: true},
		{name: "4g, 2g and 1g", requested: []string{"1g.5gb", "2g.10gb", "4g.20gb"}, wantOK: true},
		{name: "the last slice holds no 1g", requested: []string{"1g.5gb", "2g.10gb", "1g.5gb", "4g.20gb"}},
		{name: "seven 1g", requested: []string{"1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb"}, wantOK: true},
		{name: "eight 1g exceed the table", requested: []string{"1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb", "1g.5gb"}},
		{name: "3g and 4g", requested: []string{"3g.20gb", "4g.20gb"}, wantOK: true},
		{name: "two 4g have one placement", requested: []string{"4g.20gb", "4g.20gb"}},
		{name: "7g with anything else", requested: []string{"7g.40gb", "1g.5gb"}},
		{name: "4g blocked by a running instance", occupied: migPlacements(1, 0), requested: []string{"4g.20gb", "1g.5gb"}},
		{name: "two 3g around nothing", requested: []string{"3g.20gb", "3g.20gb"}, wantOK: true},
		{name: "two 2g beside a 3g", occupied: migPlacements(4, 4), requested: []string{"2g.10gb", "2g.10gb"}, wantOK: true},
		{name: "nothing requested", wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requested := profiles(tt.requested...)
			got, ok := layout.place(tt.occupied, requested)
			if ok != tt.wantOK {
				t.Fatalf("ok=%v, want %v (%+v)", ok, tt.wantOK, got)
			}
			if !ok {
				return
			}
			used := append([]MigPlacement{}, tt.occupied...)
			for i, placement := range got {
				if !containsPlacement(requested[i].Placements, placement) {
					t.Fatalf("%s got %+v, which its table does not allow", requested[i].Name, placement)
				}
				if migPlacementConflicts(placement, used) {
					t.Fatalf("%s at %+v overlaps %+v", requested[i].Name, placement, used)
				}
				used = append(used, placement)
			}
		})
	}
}

func containsPlacement(placements []MigPlacement, placement MigPlacement) bool {
	for _, p := range placements {
		if p == placement {
			return true
		}
	}
	return false
}

func TestMigProfileCandidates(t *testing.T) {
	names := func(profiles []MigProfile) string {
		var out []string
		for _, profile := range profiles {
			out = append(out, profile.Name)
		}
		return strings.Join(out, " ")
	}
	shuffled := []MigProfile{a100Profile(t, "7g.40gb"), a100Profile(t, "2g.10gb"), a100Profile(t, "3g.20gb"), a100Profile(t, "1g.5gb"), a100Profile(t, "4g.20gb")}
	tests := []struct {
		preference string
		want       string
	}{
		{"", "1g.5gb 2g.10gb 3g.20gb 4g.20gb 7g.40gb"},
		{"4g", "4g.20gb 1g.5gb 2g.10gb 3g.20gb 7g.40gb"},
		{" 4g.20gb , 2g ,4g", "4g.20gb 2g.10gb 1g.5gb 3g.20gb 7g.40gb"},
		{"9g, ,", "1g.5gb 2g.10gb 3g.20gb 4g.20gb 7g.40gb"},
	}
	for _, tt := range tests {
		if got := names(migProfileCandidates(shuffled, parseMigProfilePreference(tt.preference))); got != tt.want {
			t.Errorf("preference %q: got %q, want %q", tt.preference, got, tt.want)
		}
	}
	if shuffled[0].Name != "7g.40gb" {
		t.Error("the reported profile list was reordered")
	}
}

func TestMigFlexID(t *testing.T) {
	id := encodeMigFlexID("GPU-1", "1g.5gb+me", MigPlacement{Start: 6, Size: 1})
	if id != "GPU-1[1g.5gb+me@6+1]" {
		t.Fatalf("unexpected ID %s", id)
	}
	profile, placement, err := decodeMigFlexID(id)
	if err != nil || profile != "1g.5gb+me" || placement != (MigPlacement{Start: 6, Size: 1}) {
		t.Fatalf("got %s %+v %v", profile, placement, err)
	}
	if got := decodeContainerDevices(encodeContainerDevices(ContainerDevices{{UUID: id, Type: "NVIDIA", Usedmem: 4864}})); len(got) != 1 || got[0].UUID != id {
		t.Fatalf("ID did not survive the pod annotation: %+v", got)
	}
	for _, bad := range []string{"", "GPU-1", "GPU-1[0-1]", "GPU-1[@0+1]", "GPU-1[1g.5gb@0]", "GPU-1[1g.5gb@x+1]", "GPU-1[1g.5gb@0+0]", "GPU-1[1g.5gb@0+-1]", "GPU-1[1g.5gb@0+1", "GPU-1[1g.5gb@99999999999+1]"} {
		if _, _, err := decodeMigFlexID(bad); err == nil {
			t.Errorf("%q must not decode", bad)
		}
	}
}

func TestDecodeNodeMigProfiles(t *testing.T) {
	raw := `{
		"GPU-1": [
			{"name": "1g.5gb", "memoryMB": 4864, "placements": [{"start": 0, "size": 1}, {"start": 1, "size": 0}]},
			{"name": "", "memoryMB": 4864, "placements": [{"start": 0, "size": 1}]},
			{"name": "bad,name", "memoryMB": 4864, "placements": [{"start": 0, "size": 1}]},
			{"name": "bad[name", "memoryMB": 4864, "placements": [{"start": 0, "size": 1}]},
			{"name": "nomem", "memoryMB": 0, "placements": [{"start": 0, "size": 1}]},
			{"name": "noplace", "memoryMB": 4864, "placements": []},
			{"name": "zero", "memoryMB": 4864, "placements": [{"start": 0, "size": 0}]}
		],
		"GPU-2": []
	}`
	got := decodeNodeMigProfiles(raw)
	want := map[string][]MigProfile{"GPU-1": {{Name: "1g.5gb", MemoryMB: 4864, Placements: migPlacements(1, 0)}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, bad := range []string{"not json", `["GPU-1"]`, `{"GPU-1": {"name": "x"}}`} {
		if got := decodeNodeMigProfiles(bad); len(got) != 0 {
			t.Errorf("%q decoded to %+v", bad, got)
		}
	}
}

func TestMIGFlexFactoryTryAddPod(t *testing.T) {
	setMemoryFactor(t, 1)
	tests := []struct {
		name       string
		preference string
		requests   []uint
		want       []string
	}{
		{name: "smallest covering profile", requests: []uint{req1g, req2g, req4g}, want: []string{"1g.5gb@0+1", "2g.10gb@2+2", "3g.20gb@4+4"}},
		{name: "exact profile memory", requests: []uint{4864, 4865}, want: []string{"1g.5gb@0+1", "2g.10gb@2+2"}},
		{name: "card fills up", requests: []uint{req4g, req4g, req1g}, want: []string{"3g.20gb@4+4", "3g.20gb@0+4", ""}},
		{name: "4g is used when 3g cannot be", requests: []uint{req1g, req1g, req1g, req1g, req1g, req4g}, want: []string{"1g.5gb@0+1", "1g.5gb@1+1", "1g.5gb@2+1", "1g.5gb@3+1", "1g.5gb@6+1", ""}},
		{name: "whole card", requests: []uint{flexGPUMemory, req1g}, want: []string{"7g.40gb@0+8", ""}},
		{name: "whole card needs it empty", requests: []uint{req1g, flexGPUMemory}, want: []string{"1g.5gb@0+1", ""}},
		{name: "larger than any profile", requests: []uint{40193}, want: []string{""}},
		{name: "preferred profile", preference: "2g", requests: []uint{req1g}, want: []string{"2g.10gb@0+2"}},
		{name: "preferred 4g over 3g", preference: "4g.20gb", requests: []uint{req4g, req4g}, want: []string{"4g.20gb@0+4", "3g.20gb@4+4"}},
		{name: "preferred profile too small", preference: "1g", requests: []uint{req2g}, want: []string{"2g.10gb@0+2"}},
		{name: "preferred profile unknown", preference: "9g", requests: []uint{req1g}, want: []string{"1g.5gb@0+1"}},
		{name: "preferred profile exhausted", preference: "4g", requests: []uint{req1g, req1g}, want: []string{"4g.20gb@0+4", "1g.5gb@6+1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gd := newFlexDevice("GPU-1")
			handler := MIGFlexFactory{preference: parseMigProfilePreference(tt.preference)}
			for i, request := range tt.requests {
				fit, id := handler.TryAddPod(gd, request, 0)
				want := ""
				if tt.want[i] != "" {
					want = "GPU-1[" + tt.want[i] + "]"
				}
				if id != want || fit != (want != "") {
					t.Fatalf("request %d: got fit=%v id=%q, want %q", i, fit, id, want)
				}
			}
			assertNoOverlap(t, gd)
		})
	}
}

func TestMIGFlexFactoryNoProfiles(t *testing.T) {
	gd := newFlexDevice("GPU-1")
	gd.MigProfiles = nil
	if fit, id := (MIGFlexFactory{}).TryAddPod(gd, req1g, 0); fit || id != "" {
		t.Fatalf("a GPU without profiles must not fit, got %q", id)
	}
	if fit, id := (MIGFlexFactory{}).TryAddPod(gd, flexGPUMemory, 0); fit || id != "" {
		t.Fatalf("a GPU without profiles must not fit a whole-card request, got %q", id)
	}
	assertUsage(t, gd, 0, 0)
}

func TestMIGFlexFactoryMemoryFactor(t *testing.T) {
	setMemoryFactor(t, 10)
	gd := newFlexDevice("GPU-1")
	gd.Memory = 4096
	fit, id := (MIGFlexFactory{}).TryAddPod(gd, 900, 0)
	if !fit || id != "GPU-1[2g.10gb@0+2]" {
		t.Fatalf("got fit=%v id=%s", fit, id)
	}
	assertUsage(t, gd, 1, 985)
	if fit, id := (MIGFlexFactory{}).TryAddPod(gd, 4096, 0); fit {
		t.Fatalf("whole card must not fit beside an instance, got %s", id)
	}
	(MIGFlexFactory{}).RollbackTryAddPod(gd, 985, 0, id)
	assertUsage(t, gd, 0, 0)
	if fit, id := (MIGFlexFactory{}).TryAddPod(gd, 4096, 0); !fit || id != "GPU-1[7g.40gb@0+8]" {
		t.Fatalf("whole card: got fit=%v id=%s", fit, id)
	}
	assertUsage(t, gd, 1, 4019)
}

func TestMIGFlexFactoryLifecycle(t *testing.T) {
	setMemoryFactor(t, 1)
	handler := MIGFlexFactory{}
	gd := newFlexDevice("GPU-1")

	_, first := handler.TryAddPod(gd, req1g, 10)
	_, second := handler.TryAddPod(gd, req2g, 20)
	assertUsage(t, gd, 2, 4864+9856)

	handler.RollbackTryAddPod(gd, 0, 0, "GPU-1[1g.5gb@5+1]")
	assertUsage(t, gd, 2, 4864+9856)

	if err := handler.AddPod(gd, 4864, 10, "pod-a", first); err != nil {
		t.Fatal(err)
	}
	if err := handler.AddPod(gd, 4864, 10, "pod-a", first); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, gd, 2, 4864+9856)
	if usage := gd.PodMap["pod-a"]; usage == nil || usage.UsedMem != 4864 || usage.UsedCore != 10 {
		t.Fatalf("pod-a usage: %+v", usage)
	}

	handler.RollbackTryAddPod(gd, 4864, 10, first)
	assertUsage(t, gd, 2, 4864+9856)

	handler.RollbackTryAddPod(gd, 9856, 20, second)
	assertUsage(t, gd, 1, 4864)
	if gd.UsedCore != 10 {
		t.Fatalf("cores: got %d, want 10", gd.UsedCore)
	}

	if err := handler.SubPod(gd, 4864, 10, "pod-b", first); err == nil {
		t.Fatal("another pod must not release the placement")
	}
	if err := handler.SubPod(gd, 4864, 10, "pod-a", first); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, gd, 0, 0)
	if len(gd.PodMap) != 0 || gd.UsedCore != 0 {
		t.Fatalf("pod map %+v cores %d", gd.PodMap, gd.UsedCore)
	}
	if err := handler.SubPod(gd, 4864, 10, "pod-a", first); err == nil {
		t.Fatal("a second release must fail")
	}
	assertUsage(t, gd, 0, 0)

	if fit, id := handler.TryAddPod(gd, req1g, 0); !fit || id != first {
		t.Fatalf("the freed placement must be offered again, got %s", id)
	}
}

func TestMIGFlexFactoryAddPodFromAnnotation(t *testing.T) {
	setMemoryFactor(t, 1)
	handler := MIGFlexFactory{}
	gd := newFlexDevice("GPU-1")

	if err := handler.AddPod(gd, 19968, 0, "pod-a", "GPU-1[3g.20gb@4+4]"); err != nil {
		t.Fatal(err)
	}
	if err := handler.AddPod(gd, 4864, 0, "pod-a", "GPU-1[1g.5gb@0+1]"); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, gd, 2, 19968+4864)
	if usage := gd.PodMap["pod-a"]; usage.UsedMem != 19968+4864 {
		t.Fatalf("pod-a usage: %+v", usage)
	}
	if fit, id := handler.TryAddPod(gd, req4g, 0); fit {
		t.Fatalf("no 20GB placement is free, got %s", id)
	}
	if fit, id := handler.TryAddPod(gd, req2g, 0); !fit || id != "GPU-1[2g.10gb@2+2]" {
		t.Fatalf("got fit=%v id=%s", fit, id)
	}

	if err := handler.SubPod(gd, 19968, 0, "pod-a", "GPU-1[3g.20gb@4+4]"); err != nil {
		t.Fatal(err)
	}
	if usage := gd.PodMap["pod-a"]; usage == nil || usage.UsedMem != 4864 {
		t.Fatalf("pod-a must keep its other instance: %+v", usage)
	}
	if err := handler.SubPod(gd, 4864, 0, "pod-a", "GPU-1[1g.5gb@0+1]"); err != nil {
		t.Fatal(err)
	}
	if _, ok := gd.PodMap["pod-a"]; ok {
		t.Fatal("pod-a must leave the pod map with its last instance")
	}
}

func TestMIGFlexFactoryLegacyDeviceID(t *testing.T) {
	setMemoryFactor(t, 1)
	handler := MIGFlexFactory{}
	gd := newFlexDevice("GPU-1")

	if err := handler.AddPod(gd, 4864, 0, "old-pod", "GPU-1[0-1]"); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, gd, 1, 4864)
	if fit, id := handler.TryAddPod(gd, req1g, 0); fit {
		t.Fatalf("a pod with an unknown placement must hold the card, got %s", id)
	}
	if err := handler.SubPod(gd, 4864, 0, "old-pod", "GPU-1[0-1]"); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, gd, 0, 0)
	if fit, _ := handler.TryAddPod(gd, req1g, 0); !fit {
		t.Fatal("the card must be usable once the old pod is gone")
	}

	empty := newFlexDevice("GPU-2")
	empty.MigProfiles = nil
	if err := handler.AddPod(empty, 4864, 0, "old-pod", "GPU-2"); err != nil {
		t.Fatal(err)
	}
	if got := empty.MigAllocations[0].Placement; got.Size == 0 {
		t.Fatalf("placement of an unknown ID must cover something, got %+v", got)
	}
}

func TestFlexibleNodeRegistration(t *testing.T) {
	config.InitDevicesConfig("", "")

	gs := newFlexDevices(t, "GPU-1", "GPU-2")
	if _, ok := gs.Sharing.(MIGFlexFactory); !ok || gs.Mode != vGPUControllerMIG {
		t.Fatalf("got handler %T mode %s", gs.Sharing, gs.Mode)
	}
	for _, gd := range gs.Device {
		if len(gd.MigProfiles) != 5 || len(gd.MigTemplate) != 0 {
			t.Fatalf("%s: profiles=%d templates=%d", gd.UUID, len(gd.MigProfiles), len(gd.MigTemplate))
		}
	}

	previous := config.GetConfig().NvidiaConfig.MigGeometriesList
	config.GetConfig().NvidiaConfig.MigGeometriesList = []config.AllowedMigGeometries{{
		Models:     []string{"A100"},
		Geometries: []config.Geometry{{Group: "group1", Instances: []config.MigTemplate{{Name: "1g.5gb", Memory: 4864, Count: 7}}}},
	}}
	t.Cleanup(func() { config.GetConfig().NvidiaConfig.MigGeometriesList = previous })
	geometry := NewGPUDevices("node-1", flexNode("", "GPU-1"))
	if _, ok := geometry.Sharing.(MIGFactory); !ok || geometry.Mode != vGPUControllerMIG {
		t.Fatalf("a node without the annotation must keep geometries, got %T", geometry.Sharing)
	}
	if len(geometry.Device[0].MigProfiles) != 0 || len(geometry.Device[0].MigTemplate) != 1 {
		t.Fatalf("a geometry node must keep its templates: %+v", geometry.Device[0])
	}

	partial := NewGPUDevices("node-1", flexNode(a100ProfilesAnnotation(t, "GPU-2"), "GPU-1", "GPU-2"))
	enableVGPU(t)
	setMemoryFactor(t, 1)
	fit, got, _, err := checkNodeGPUSharingPredicateAndScore(flexPod("p", nil, req1g), partial, true, binpackPolicy)
	if !fit || err != nil || !strings.HasPrefix(flexIDs(got)[0], "GPU-2[") {
		t.Fatalf("only the GPU with profiles may be used: fit=%v ids=%v err=%v", fit, flexIDs(got), err)
	}

	broken := NewGPUDevices("node-1", flexNode("{broken", "GPU-1"))
	if _, ok := broken.Sharing.(MIGFlexFactory); !ok {
		t.Fatalf("got handler %T", broken.Sharing)
	}
	if fit, _, _, _ := checkNodeGPUSharingPredicateAndScore(flexPod("p", nil, req1g), broken, true, binpackPolicy); fit {
		t.Fatal("a node with an unreadable profile table must not be used")
	}

	hamiCore := flexNode(a100ProfilesAnnotation(t, "GPU-1"), "GPU-1")
	hamiCore.Annotations[config.VolcanoVGPURegister] = fmt.Sprintf("GPU-1,10,%d,NVIDIA-A100,true,hami-core:", flexGPUMemory)
	if gs := NewGPUDevices("node-1", hamiCore); gs.Mode != vGPUControllerHAMICore {
		t.Fatalf("the annotation must not change a hami-core node, got %s", gs.Mode)
	} else if _, ok := gs.Sharing.(HAMICoreFactory); !ok {
		t.Fatalf("got handler %T", gs.Sharing)
	}
}

func TestFlexibleFilterLeavesNodeUntouched(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")

	for range 3 {
		if code, _, err := gs.FilterNode(flexPod("p", nil, req1g, req4g), binpackPolicy); code != devices.Success || err != nil {
			t.Fatalf("filter: code=%d err=%v", code, err)
		}
	}
	assertUsage(t, gs.Device[0], 0, 0)

	if code, _, _ := gs.FilterNode(flexPod("p", nil, req4g, req4g, req1g), binpackPolicy); code == devices.Success {
		t.Fatal("three containers that exceed the card must not pass the filter")
	}
	assertUsage(t, gs.Device[0], 0, 0)
}

func TestFlexibleAllocateAndRelease(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")
	gd := gs.Device[0]

	podA := flexPod("pod-a", nil, req1g)
	podB := flexPod("pod-b", nil, req4g)
	if ids := allocateFlex(t, gs, podA); !reflect.DeepEqual(ids, []string{"GPU-1[1g.5gb@0+1]"}) {
		t.Fatalf("pod-a: %v", ids)
	}
	if ids := allocateFlex(t, gs, podB); !reflect.DeepEqual(ids, []string{"GPU-1[3g.20gb@4+4]"}) {
		t.Fatalf("pod-b: %v", ids)
	}
	if got := DecodePodDevices(podB.Annotations[AssignedIDsAnnotations])[0][0].Usedmem; got != 19968 {
		t.Fatalf("pod-b must be charged its profile, got %d", got)
	}
	if podA.Annotations[AssignedIDsToAllocateAnnotations] != podA.Annotations[AssignedIDsAnnotations] {
		t.Fatal("the device plugin must receive the same IDs")
	}
	assertUsage(t, gd, 2, 4864+19968)

	gs.AddResource(podA)
	gs.AddResource(podB)
	gs.AddResource(podA)
	assertUsage(t, gd, 2, 4864+19968)
	assertNoOverlap(t, gd)
	if gd.PodMap["pod-a"].UsedMem != 4864 || gd.PodMap["pod-b"].UsedMem != 19968 {
		t.Fatalf("pod map: a=%+v b=%+v", gd.PodMap["pod-a"], gd.PodMap["pod-b"])
	}

	rebuilt := newFlexDevices(t, "GPU-1")
	rebuilt.AddResource(podB)
	rebuilt.AddResource(podA)
	if !reflect.DeepEqual(occupiedSet(rebuilt.Device[0]), occupiedSet(gd)) {
		t.Fatalf("rebuilt state %v differs from %v", occupiedSet(rebuilt.Device[0]), occupiedSet(gd))
	}
	assertUsage(t, rebuilt.Device[0], 2, 4864+19968)

	if _, err := gs.Release(nil, podB); err != nil {
		t.Fatal(err)
	}
	assertUsage(t, gd, 1, 4864)
	if _, ok := gd.PodMap["pod-b"]; ok {
		t.Fatal("pod-b must leave the pod map")
	}
	gs.SubResource(podB)
	assertUsage(t, gd, 1, 4864)

	podC := flexPod("pod-c", nil, req4g)
	if ids := allocateFlex(t, gs, podC); !reflect.DeepEqual(ids, []string{"GPU-1[3g.20gb@4+4]"}) {
		t.Fatalf("pod-c must reuse the freed placement: %v", ids)
	}
}

func occupiedSet(gd *GPUDevice) map[string]string {
	set := map[string]string{}
	for _, alloc := range gd.MigAllocations {
		set[alloc.DeviceID] = alloc.PodUID
	}
	return set
}

func TestFlexibleMultiContainerBacktracks(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")
	gd := gs.Device[0]
	other := allocateFlex(t, gs, flexPod("other", nil, req1g))

	// Placed one by one the two 1g take slices 1 and 2 and the second 2g has
	// nowhere to go; it fits once the second 1g moves to slice 6.
	pod := flexPod("pod-a", nil, req1g, req1g, req2g, req2g)
	if fit, _, _, err := checkNodeGPUSharingPredicateAndScore(pod, gs, true, binpackPolicy); !fit || err != nil {
		t.Fatalf("filter: fit=%v err=%v", fit, err)
	}
	assertUsage(t, gd, 1, 4864)

	ids := allocateFlex(t, gs, pod)
	want := []string{"GPU-1[1g.5gb@1+1]", "GPU-1[1g.5gb@6+1]", "GPU-1[2g.10gb@2+2]", "GPU-1[2g.10gb@4+2]"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
	total := uint(3*4864 + 2*9856)
	assertUsage(t, gd, 5, total)
	assertNoOverlap(t, gd)
	ledger := map[string]string{other[0]: ""}
	for _, id := range want {
		ledger[id] = ""
	}
	if !reflect.DeepEqual(occupiedSet(gd), ledger) {
		t.Fatalf("ledger %v does not match the annotations %v", occupiedSet(gd), ledger)
	}

	gs.AddResource(pod)
	assertUsage(t, gd, 5, total)
	if usage := gd.PodMap["pod-a"]; usage.UsedMem != total-4864 {
		t.Fatalf("pod usage %+v", usage)
	}
	gs.SubResource(pod)
	assertUsage(t, gd, 1, 4864)
	if _, ok := gd.PodMap["pod-a"]; ok {
		t.Fatalf("pod map %+v", gd.PodMap)
	}
}

func TestFlexiblePreferenceAppliesToEveryContainer(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")
	ids := allocateFlex(t, gs, flexPod("pod-a", map[string]string{MigProfilePreferenceAnnotation: "2g"}, req1g, req1g, req4g))
	want := []string{"GPU-1[2g.10gb@0+2]", "GPU-1[2g.10gb@2+2]", "GPU-1[3g.20gb@4+4]"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
}

func TestFlexibleBacktrackingLeavesOtherPodsAlone(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")
	gd := gs.Device[0]

	first := allocateFlex(t, gs, flexPod("pod-a", nil, req1g))
	blocked := flexPod("pod-b", map[string]string{MigProfilePreferenceAnnotation: "4g"}, req1g, req4g)
	ids := allocateFlex(t, gs, blocked)
	want := []string{"GPU-1[1g.5gb@1+1]", "GPU-1[3g.20gb@4+4]"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
	if findMigAllocation(gd, first[0], "") < 0 {
		t.Fatalf("pod-a lost %s: %v", first[0], occupiedSet(gd))
	}
	assertNoOverlap(t, gd)
}

func TestFlexibleFailedFitRollsBack(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")
	gd := gs.Device[0]
	running := allocateFlex(t, gs, flexPod("pod-a", nil, req2g))

	for _, pod := range []*v1.Pod{
		flexPod("too-many", nil, req1g, req1g, req4g, req4g),
		flexPod("whole-card", nil, 0),
		flexPod("moved-then-failed", nil, req1g, req2g, req2g, req4g),
	} {
		if reservation, err := gs.Allocate(nil, pod); err == nil {
			t.Fatalf("%s must not fit, got %+v", pod.Name, reservation)
		}
		assertUsage(t, gd, 1, 9856)
		if !reflect.DeepEqual(occupiedSet(gd), map[string]string{running[0]: ""}) {
			t.Fatalf("%s left %v behind", pod.Name, occupiedSet(gd))
		}
	}
}

func TestFlexibleWholeCardAndSeveralGPUs(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1", "GPU-2")

	whole := allocateFlex(t, gs, flexPod("whole", nil, 0))
	if len(whole) != 1 || !strings.HasSuffix(whole[0], "[7g.40gb@0+8]") {
		t.Fatalf("got %v", whole)
	}
	second := allocateFlex(t, gs, flexPod("second", nil, 0))
	if len(second) != 1 || !strings.HasSuffix(second[0], "[7g.40gb@0+8]") || second[0] == whole[0] {
		t.Fatalf("got %v after %v", second, whole)
	}
	if _, err := gs.Allocate(nil, flexPod("third", nil, req1g)); err == nil {
		t.Fatal("both cards are taken")
	}

	gs = newFlexDevices(t, "GPU-1", "GPU-2")
	pod := flexPod("two-cards", nil, req1g)
	pod.Spec.Containers[0].Resources.Limits[config.VolcanoVGPUNumber] = resource.MustParse("2")
	ids := allocateFlex(t, gs, pod)
	if len(ids) != 2 || ids[0][:5] == ids[1][:5] {
		t.Fatalf("a container asking for two GPUs must get one instance on each, got %v", ids)
	}
	pod = flexPod("three-cards", nil, req1g)
	pod.Spec.Containers[0].Resources.Limits[config.VolcanoVGPUNumber] = resource.MustParse("3")
	if _, err := gs.Allocate(nil, pod); err == nil {
		t.Fatal("the node has two GPUs")
	}
	for _, gd := range gs.Device {
		assertUsage(t, gd, 1, 4864)
	}
}

func TestFlexiblePodConstraints(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)

	gs := newFlexDevices(t, "GPU-1")
	if ids := allocateFlex(t, gs, flexPod("mig", map[string]string{GPUModeAnnotation: vGPUControllerMIG}, req1g)); len(ids) != 1 {
		t.Fatalf("a pod asking for mig mode must fit, got %v", ids)
	}
	if _, err := gs.Allocate(nil, flexPod("core", map[string]string{GPUModeAnnotation: vGPUControllerHAMICore}, req1g)); err == nil {
		t.Fatal("a pod asking for hami-core must not land on a MIG node")
	}

	gs = newFlexDevices(t, "GPU-1", "GPU-2")
	ids := allocateFlex(t, gs, flexPod("pinned", map[string]string{VGPUUseUUIDAnnotation: "GPU-1"}, req1g, req2g))
	for _, id := range ids {
		if !strings.HasPrefix(id, "GPU-1[") {
			t.Fatalf("pinned pod left its GPU: %v", ids)
		}
	}

	gs = newFlexDevices(t, "GPU-1")
	gs.Device[0].Number = 2
	allocateFlex(t, gs, flexPod("a", nil, req1g))
	allocateFlex(t, gs, flexPod("b", nil, req1g))
	if _, err := gs.Allocate(nil, flexPod("c", nil, req1g)); err == nil {
		t.Fatal("the GPU advertises two instances only")
	}
}

func TestFlexibleDeepCopyIsIndependent(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := newFlexDevices(t, "GPU-1")
	allocateFlex(t, gs, flexPod("pod-a", nil, req1g))

	cp := gs.DeepCopy().(*GPUDevices)
	if _, ok := cp.Sharing.(MIGFlexFactory); !ok || len(cp.Device[0].MigProfiles) != 5 {
		t.Fatalf("copy lost the handler or the profiles: %T", cp.Sharing)
	}
	allocateFlex(t, cp, flexPod("pod-b", nil, req4g))
	assertUsage(t, cp.Device[0], 2, 4864+19968)
	assertUsage(t, gs.Device[0], 1, 4864)

	cp.SubResource(flexPod("pod-a", map[string]string{AssignedIDsAnnotations: "GPU-1[1g.5gb@0+1],NVIDIA,4864,0:"}, req1g))
	assertUsage(t, cp.Device[0], 1, 19968)
	assertUsage(t, gs.Device[0], 1, 4864)
	if gs.Device[0].MigAllocations[0].Placement != (MigPlacement{Start: 0, Size: 1}) {
		t.Fatalf("the original moved: %+v", gs.Device[0].MigAllocations)
	}
}

func TestGeometryMIGNodeUnchanged(t *testing.T) {
	enableVGPU(t)
	setMemoryFactor(t, 1)
	gs := &GPUDevices{
		Name:    "node-1",
		Mode:    vGPUControllerMIG,
		Sharing: MIGFactory{},
		Device: map[int]*GPUDevice{0: {
			UUID: "GPU-1", Number: 10, Memory: flexGPUMemory, Type: "NVIDIA-A100", Health: true,
			PodMap:   map[string]*GPUUsage{},
			MigUsage: config.MigInUse{Index: -1},
			MigTemplate: []config.Geometry{{Group: "group1", Instances: []config.MigTemplate{
				{Name: "1g.5gb", Memory: 4864, Count: 2},
			}}},
		}},
	}
	fit, got, _, err := checkNodeGPUSharingPredicateAndScore(flexPod("p", map[string]string{MigProfilePreferenceAnnotation: "4g"}, req1g), gs, false, binpackPolicy)
	if !fit || err != nil {
		t.Fatalf("fit=%v err=%v", fit, err)
	}
	if id := flexIDs(got)[0]; id != "GPU-1[group1-0]" {
		t.Fatalf("a geometry node must keep its ID format, got %s", id)
	}
	if got[0][0].Usedmem != req1g || len(gs.Device[0].MigAllocations) != 0 {
		t.Fatalf("geometry accounting changed: %+v %+v", got, gs.Device[0].MigAllocations)
	}

	if _, err := gs.Allocate(nil, flexPod("q", nil, req1g, req1g, req1g, req4g)); err == nil {
		t.Fatal("the request exceeds the geometry")
	}
	if gs.Device[0].UsedNum != 1 {
		t.Fatalf("failed fit left usage behind: %d", gs.Device[0].UsedNum)
	}
}

func TestNodeLockFailureRollsBack(t *testing.T) {
	previous := devices.GetDeviceFlags()
	devices.SetDeviceFlags(devices.DeviceFlags{VGPUEnable: true, NodeLockEnable: true})
	t.Cleanup(func() { devices.SetDeviceFlags(previous) })
	setMemoryFactor(t, 1)

	flexible := newFlexDevices(t, "GPU-1")
	if _, err := flexible.Allocate(fake.NewSimpleClientset(), flexPod("pod-a", nil, req1g, req2g)); err == nil {
		t.Fatal("the node does not exist, so it cannot be locked")
	}
	assertUsage(t, flexible.Device[0], 0, 0)

	shared := makeGPUDevices("node-1", 1, flexGPUMemory, 10)
	if _, err := shared.Allocate(fake.NewSimpleClientset(), flexPod("pod-a", nil, req1g)); err == nil {
		t.Fatal("the node does not exist, so it cannot be locked")
	}
	if gd := shared.Device[0]; gd.UsedNum != 0 || gd.UsedMem != 0 {
		t.Fatalf("hami-core usage left behind: num=%d mem=%d", gd.UsedNum, gd.UsedMem)
	}
}

func TestMIGFlexFactoryOverlappingAnnotations(t *testing.T) {
	setMemoryFactor(t, 1)
	handler := MIGFlexFactory{}
	gd := newFlexDevice("GPU-1")
	for uid, id := range map[string]string{"pod-a": "GPU-1[2g.10gb@0+2]", "pod-b": "GPU-1[1g.5gb@1+1]"} {
		if err := handler.AddPod(gd, 4864, 0, uid, id); err != nil {
			t.Fatal(err)
		}
	}
	if len(gd.MigAllocations) != 2 {
		t.Fatalf("both running pods must stay in the ledger: %+v", gd.MigAllocations)
	}
	if fit, id := handler.TryAddPod(gd, req1g, 0); !fit || id != "GPU-1[1g.5gb@2+1]" {
		t.Fatalf("got fit=%v id=%s", fit, id)
	}
	if err := handler.SubPod(gd, 4864, 0, "pod-a", "GPU-1[2g.10gb@0+2]"); err != nil {
		t.Fatal(err)
	}
	if fit, id := handler.TryAddPod(gd, req1g, 0); !fit || id != "GPU-1[1g.5gb@0+1]" {
		t.Fatalf("slice 1 is still held by pod-b: fit=%v id=%s", fit, id)
	}
}

func TestMIGFlexFactoryMovingNeedsHeldPlacements(t *testing.T) {
	setMemoryFactor(t, 1)
	gd := newFlexDevice("GPU-1")
	handler := MIGFlexFactory{}.ForPod(nil).(MIGFlexFactory)
	_, running := handler.TryAddPod(gd, req4g, 0)
	if err := handler.AddPod(gd, 19968, 0, "pod-a", running); err != nil {
		t.Fatal(err)
	}
	_, other := handler.TryAddPod(gd, req4g, 0)

	if fit, _, moved := handler.TryAddPodMoving(gd, req1g, 0, nil); fit || moved != nil {
		t.Fatal("nothing is held, so nothing can move")
	}
	if fit, _, _ := handler.TryAddPodMoving(gd, req1g, 0, []string{running}); fit {
		t.Fatal("a committed placement must not move")
	}
	if fit, _, _ := handler.TryAddPodMoving(gd, req1g, 0, []string{other}); fit {
		t.Fatal("the card is full wherever the held placement goes")
	}
	assertUsage(t, gd, 2, 2*19968)
}
