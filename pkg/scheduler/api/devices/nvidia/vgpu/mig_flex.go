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
	"slices"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// MigPlacement is a run of memory slices on a GPU.
type MigPlacement struct {
	Start uint32 `json:"start"`
	Size  uint32 `json:"size"`
}

// MigProfile is a MIG profile the device plugin discovered on a GPU, with
// every placement the driver allows for it.
type MigProfile struct {
	Name       string         `json:"name"`
	MemoryMB   uint           `json:"memoryMB"`
	Placements []MigPlacement `json:"placements"`
}

// MigAllocation is one reserved placement on a GPU. PodUID is empty while the
// reservation is tentative, that is between TryAddPod and AddPod.
type MigAllocation struct {
	DeviceID  string
	Profile   string
	Placement MigPlacement
	Mem       uint
	Core      uint
	PodUID    string
}

// MIGFlexFactory reserves a profile and a placement on the GPU, rather than
// an instance of a predefined geometry.
type MIGFlexFactory struct {
	preference []string
}

func init() {
	RegisterFactory(vGPUControllerFlexibleMIG, MIGFlexFactory{})
}

func (f MIGFlexFactory) ForPod(pod *v1.Pod) SharingFactory {
	if pod == nil {
		return f
	}
	return MIGFlexFactory{preference: parseMigProfilePreference(pod.Annotations[MigProfilePreferenceAnnotation])}
}

func (f MIGFlexFactory) TryAddPod(gd *GPUDevice, mem uint, core uint) (bool, string) {
	profile, placement, ok := selectMigCandidate(gd.MigProfiles, occupiedMigPlacements(gd), migRequestMemory(gd, mem), f.preference)
	if !ok {
		return false, ""
	}
	return true, reserveMigPlacement(gd, profile, placement, core)
}

// TryAddPodMoving is the fallback for a card TryAddPod found no room on. The
// placements in held are tentative ones of the same pod, so they may still be
// moved: it places them and the new request together, and returns the device
// IDs that changed, old to new.
func (f MIGFlexFactory) TryAddPodMoving(gd *GPUDevice, mem uint, core uint, held []string) (bool, string, map[string]string) {
	var moving []int
	var requested []MigProfile
	var occupied []MigPlacement
	for i, alloc := range gd.MigAllocations {
		profile, known := findMigProfile(gd.MigProfiles, alloc.Profile)
		if known && alloc.PodUID == "" && slices.Contains(held, alloc.DeviceID) {
			moving = append(moving, i)
			requested = append(requested, profile)
		} else {
			occupied = append(occupied, alloc.Placement)
		}
	}
	if len(moving) == 0 {
		return false, "", nil
	}
	layout := newMigLayout(gd.MigProfiles)
	request := migRequestMemory(gd, mem)
	for _, candidate := range migProfileCandidates(gd.MigProfiles, f.preference) {
		if candidate.MemoryMB < request {
			continue
		}
		placements, ok := layout.place(occupied, append(slices.Clone(requested), candidate))
		if !ok {
			continue
		}
		moved := map[string]string{}
		for n, i := range moving {
			alloc := &gd.MigAllocations[i]
			if alloc.Placement == placements[n] {
				continue
			}
			id := encodeMigFlexID(gd.UUID, alloc.Profile, placements[n])
			moved[alloc.DeviceID] = id
			alloc.DeviceID, alloc.Placement = id, placements[n]
		}
		return true, reserveMigPlacement(gd, candidate, placements[len(moving)], core), moved
	}
	return false, "", nil
}

// migRequestMemory converts a request to the MB a profile must offer.
func migRequestMemory(gd *GPUDevice, mem uint) uint {
	// The memory registered for the card and the memory of its full-card
	// profile are reported separately and rarely match exactly.
	if gd.Memory > 0 && mem >= gd.Memory {
		if full, ok := fullCardMigProfile(gd.MigProfiles); ok {
			return full.MemoryMB
		}
	}
	return mem * gpuMemoryFactor()
}

func reserveMigPlacement(gd *GPUDevice, profile MigProfile, placement MigPlacement, core uint) string {
	id := encodeMigFlexID(gd.UUID, profile.Name, placement)
	charged := profile.MemoryMB / gpuMemoryFactor()
	gd.MigAllocations = append(gd.MigAllocations, MigAllocation{DeviceID: id, Profile: profile.Name, Placement: placement, Mem: charged, Core: core})
	gd.UsedNum++
	gd.UsedMem += charged
	gd.UsedCore += core
	klog.V(4).InfoS("Reserved MIG placement", "device", gd.UUID, "profile", profile.Name, "start", placement.Start, "size", placement.Size)
	return id
}

func (f MIGFlexFactory) RollbackTryAddPod(gd *GPUDevice, mem uint, core uint, devID string) {
	if i := findMigAllocation(gd, devID, ""); i >= 0 {
		removeMigAllocation(gd, i)
	}
}

func (f MIGFlexFactory) AddPod(gd *GPUDevice, mem uint, core uint, podUID string, devID string) error {
	if findMigAllocation(gd, devID, podUID) >= 0 {
		return nil
	}
	if i := findMigAllocation(gd, devID, ""); i >= 0 {
		gd.MigAllocations[i].PodUID = podUID
		if _, ok := gd.PodMap[podUID]; !ok {
			gd.PodMap[podUID] = &GPUUsage{UsedMem: gd.MigAllocations[i].Mem, UsedCore: gd.MigAllocations[i].Core}
		}
		return nil
	}

	profile, placement, err := decodeMigFlexID(devID)
	if err != nil {
		// The pod was placed before the node switched to flexible MIG, so
		// where its instance sits is unknown. Hold the whole card until it
		// leaves rather than place a new instance over it.
		klog.ErrorS(err, "Device ID carries no MIG placement, holding the whole GPU", "device", gd.UUID, "pod", podUID, "id", devID)
		placement = MigPlacement{Start: 0, Size: max(migSliceCount(gd.MigProfiles), 1)}
	} else if migPlacementConflicts(placement, occupiedMigPlacements(gd)) {
		klog.ErrorS(nil, "MIG placement overlaps another allocation", "device", gd.UUID, "pod", podUID, "id", devID)
	}
	gd.MigAllocations = append(gd.MigAllocations, MigAllocation{DeviceID: devID, Profile: profile, Placement: placement, Mem: mem, Core: core, PodUID: podUID})
	gd.UsedNum++
	gd.UsedMem += mem
	gd.UsedCore += core
	usage, ok := gd.PodMap[podUID]
	if !ok {
		usage = &GPUUsage{}
		gd.PodMap[podUID] = usage
	}
	usage.UsedMem += mem
	usage.UsedCore += core
	return nil
}

func (f MIGFlexFactory) SubPod(gd *GPUDevice, mem uint, core uint, podUID string, devID string) error {
	i := findMigAllocation(gd, devID, podUID)
	if i < 0 {
		i = findMigAllocation(gd, devID, "")
	}
	if i < 0 {
		return fmt.Errorf("MIG allocation %s of pod %s not found on GPU %s", devID, podUID, gd.UUID)
	}
	alloc := removeMigAllocation(gd, i)
	if usage, ok := gd.PodMap[podUID]; ok {
		usage.UsedMem -= min(usage.UsedMem, alloc.Mem)
		usage.UsedCore -= min(usage.UsedCore, alloc.Core)
		if usage.UsedMem == 0 && usage.UsedCore == 0 {
			delete(gd.PodMap, podUID)
		}
	}
	return nil
}

func findMigAllocation(gd *GPUDevice, devID, podUID string) int {
	for i, alloc := range gd.MigAllocations {
		if alloc.DeviceID == devID && alloc.PodUID == podUID {
			return i
		}
	}
	return -1
}

func removeMigAllocation(gd *GPUDevice, i int) MigAllocation {
	alloc := gd.MigAllocations[i]
	gd.MigAllocations = append(gd.MigAllocations[:i:i], gd.MigAllocations[i+1:]...)
	gd.UsedNum -= min(gd.UsedNum, 1)
	gd.UsedMem -= min(gd.UsedMem, alloc.Mem)
	gd.UsedCore -= min(gd.UsedCore, alloc.Core)
	return alloc
}

func occupiedMigPlacements(gd *GPUDevice) []MigPlacement {
	occupied := make([]MigPlacement, 0, len(gd.MigAllocations))
	for _, alloc := range gd.MigAllocations {
		occupied = append(occupied, alloc.Placement)
	}
	return occupied
}

// fullCardMigProfile returns the smallest profile that spans every slice.
func fullCardMigProfile(profiles []MigProfile) (MigProfile, bool) {
	sliceCount := migSliceCount(profiles)
	for _, profile := range migProfileCandidates(profiles, nil) {
		if sliceCount > 0 && migProfileFootprint(profile) >= sliceCount {
			return profile, true
		}
	}
	return MigProfile{}, false
}

func gpuMemoryFactor() uint {
	return max(getConfig().GPUMemoryFactor, 1)
}

// A flexible MIG device ID is "<GPU UUID>[<profile>@<start>+<size>]".
func encodeMigFlexID(uuid, profile string, placement MigPlacement) string {
	return fmt.Sprintf("%s[%s@%d+%d]", uuid, profile, placement.Start, placement.Size)
}

func decodeMigFlexID(id string) (string, MigPlacement, error) {
	open := strings.LastIndex(id, "[")
	if open < 0 || !strings.HasSuffix(id, "]") {
		return "", MigPlacement{}, fmt.Errorf("device ID %q has no placement suffix", id)
	}
	content := id[open+1 : len(id)-1]
	at := strings.LastIndex(content, "@")
	if at <= 0 {
		return "", MigPlacement{}, fmt.Errorf("device ID %q has no profile", id)
	}
	start, size, ok := strings.Cut(content[at+1:], "+")
	if !ok {
		return "", MigPlacement{}, fmt.Errorf("device ID %q has no placement size", id)
	}
	startSlice, err := strconv.ParseUint(start, 10, 32)
	if err != nil {
		return "", MigPlacement{}, fmt.Errorf("device ID %q has an invalid placement start: %v", id, err)
	}
	sliceCount, err := strconv.ParseUint(size, 10, 32)
	if err != nil || sliceCount == 0 {
		return "", MigPlacement{}, fmt.Errorf("device ID %q has an invalid placement size", id)
	}
	return content[:at], MigPlacement{Start: uint32(startSlice), Size: uint32(sliceCount)}, nil
}

// decodeNodeMigProfiles parses the node annotation that maps each GPU UUID to
// its profiles. Profiles the scheduler could not reserve are dropped.
func decodeNodeMigProfiles(str string) map[string][]MigProfile {
	reported := map[string][]MigProfile{}
	if err := json.Unmarshal([]byte(str), &reported); err != nil {
		klog.ErrorS(err, "Failed to decode MIG profiles", "annotation", NodeMigProfilesAnnotation)
		return nil
	}
	profiles := make(map[string][]MigProfile, len(reported))
	for uuid, list := range reported {
		for _, profile := range list {
			var placements []MigPlacement
			for _, p := range profile.Placements {
				if p.Size > 0 {
					placements = append(placements, p)
				}
			}
			if profile.Name == "" || strings.ContainsAny(profile.Name, ",:;[]@") || profile.MemoryMB == 0 || len(placements) == 0 {
				klog.Errorf("Ignoring invalid MIG profile %q of GPU %s", profile.Name, uuid)
				continue
			}
			profile.Placements = placements
			profiles[uuid] = append(profiles[uuid], profile)
		}
	}
	return profiles
}
