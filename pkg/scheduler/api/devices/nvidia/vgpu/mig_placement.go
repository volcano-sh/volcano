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
	"slices"
	"sort"
	"strings"
)

// The placement ranking below follows HAMi's Flexible MIG scheduler so that
// both schedulers lay out a card the same way.

const migSearchBudget = 4096

// migRegion is a half-open range [start, end) of memory slices.
type migRegion struct {
	start uint32
	end   uint32
}

func (r migRegion) size() uint32 {
	return r.end - r.start
}

func (r migRegion) contains(p MigPlacement) bool {
	return p.Size > 0 && p.Start >= r.start && p.Start+p.Size <= r.end
}

func (r migRegion) free(occupied []MigPlacement) bool {
	return !migPlacementConflicts(MigPlacement{Start: r.start, Size: r.size()}, occupied)
}

// migRegions splits the card into two halves. If a placement other than the
// full-card one straddles the midpoint, the table is not one this ranking
// understands, so the card is a single region and ranking is first-fit.
func migRegions(profiles []MigProfile, sliceCount uint32) []migRegion {
	whole := []migRegion{{start: 0, end: sliceCount}}
	if sliceCount < 2 {
		return whole
	}
	mid := (sliceCount + 1) / 2
	for _, profile := range profiles {
		for _, p := range profile.Placements {
			if p.Size == 0 || p.Size >= sliceCount {
				continue
			}
			if p.Start < mid && p.Start+p.Size > mid {
				return whole
			}
		}
	}
	return []migRegion{{start: 0, end: mid}, {start: mid, end: sliceCount}}
}

// migReservedRegion returns the region kept for placements that fill a whole
// region: the one fewer placements fit in, the later one on a tie.
func migReservedRegion(profiles []MigProfile, regions []migRegion) int {
	reserved, best := 0, -1
	for i, region := range regions {
		count := 0
		for _, profile := range profiles {
			for _, p := range profile.Placements {
				if region.contains(p) {
					count++
				}
			}
		}
		if best < 0 || count <= best {
			reserved, best = i, count
		}
	}
	return reserved
}

type migLayout struct {
	sliceCount uint32
	regions    []migRegion
	reserved   int
}

func newMigLayout(profiles []MigProfile) migLayout {
	sliceCount := migSliceCount(profiles)
	regions := migRegions(profiles, sliceCount)
	return migLayout{sliceCount: sliceCount, regions: regions, reserved: migReservedRegion(profiles, regions)}
}

// migPlacementScore ranks one candidate placement; fields are compared in order.
type migPlacementScore struct {
	emptyRegions int
	zoneMismatch int
	edgeDistance uint32
	start        uint32
}

func betterMigPlacement(a, b migPlacementScore) bool {
	if a.emptyRegions != b.emptyRegions {
		return a.emptyRegions > b.emptyRegions
	}
	if a.zoneMismatch != b.zoneMismatch {
		return a.zoneMismatch < b.zoneMismatch
	}
	if a.edgeDistance != b.edgeDistance {
		return a.edgeDistance > b.edgeDistance
	}
	return a.start < b.start
}

// score rates the card as it would look with candidate added.
func (l migLayout) score(occupied []MigPlacement, candidate MigPlacement) migPlacementScore {
	after := make([]MigPlacement, 0, len(occupied)+1)
	after = append(after, occupied...)
	after = append(after, candidate)
	score := migPlacementScore{start: candidate.Start}
	for i, region := range l.regions {
		if region.free(after) {
			score.emptyRegions++
		}
		if len(l.regions) < 2 || !region.contains(candidate) {
			continue
		}
		if (candidate.Size == region.size()) != (i == l.reserved) {
			score.zoneMismatch = 1
		}
		if i == 0 {
			score.edgeDistance = region.end - (candidate.Start + candidate.Size)
		} else {
			score.edgeDistance = candidate.Start - region.start
		}
	}
	return score
}

// rank returns the free placements of profile, best first. Equal scores keep
// the order of the reported placement table.
func (l migLayout) rank(occupied []MigPlacement, profile MigProfile) []MigPlacement {
	candidates := freeMigPlacements(profile, occupied)
	if len(candidates) < 2 {
		return candidates
	}
	scores := make([]migPlacementScore, len(candidates))
	for i, candidate := range candidates {
		scores[i] = l.score(occupied, candidate)
	}
	order := make([]int, len(candidates))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return betterMigPlacement(scores[order[i]], scores[order[j]])
	})
	ranked := make([]MigPlacement, len(candidates))
	for i, idx := range order {
		ranked[i] = candidates[idx]
	}
	return ranked
}

func (l migLayout) freeSliceCount(occupied []MigPlacement) uint32 {
	used := make([]bool, l.sliceCount)
	for _, p := range occupied {
		for slice := p.Start; slice < p.Start+p.Size && slice < l.sliceCount; slice++ {
			used[slice] = true
		}
	}
	free := uint32(0)
	for _, taken := range used {
		if !taken {
			free++
		}
	}
	return free
}

// fits rejects a request without searching when the footprints exceed the
// free slices, or one placement table is wanted more often than it has free
// placements.
func (l migLayout) fits(occupied []MigPlacement, requested []MigProfile) bool {
	needed := uint32(0)
	for _, profile := range requested {
		needed += migProfileFootprint(profile)
	}
	if needed > l.freeSliceCount(occupied) {
		return false
	}
	for _, profile := range requested {
		demand := 0
		for _, other := range requested {
			if slices.Equal(profile.Placements, other.Placements) {
				demand++
			}
		}
		if demand > len(freeMigPlacements(profile, occupied)) {
			return false
		}
	}
	return true
}

// nextMigRequest picks the unplaced request with the fewest free placements,
// then the larger footprint, then the name.
func nextMigRequest(occupied []MigPlacement, requested []MigProfile, placed []bool) int {
	best, bestFree, bestSize := -1, 0, uint32(0)
	for i, profile := range requested {
		if placed[i] {
			continue
		}
		free := len(freeMigPlacements(profile, occupied))
		size := migProfileFootprint(profile)
		if best == -1 || free < bestFree ||
			(free == bestFree && size > bestSize) ||
			(free == bestFree && size == bestSize && profile.Name < requested[best].Name) {
			best, bestFree, bestSize = i, free, size
		}
	}
	return best
}

// place finds a placement for every requested profile at once, backtracking
// when an earlier choice leaves no room for a later one. The result is
// aligned with requested. The search gives up after migSearchBudget
// candidates, far more than any supported placement table needs.
func (l migLayout) place(occupied []MigPlacement, requested []MigProfile) ([]MigPlacement, bool) {
	used := make([]MigPlacement, 0, len(occupied)+len(requested))
	used = append(used, occupied...)
	result := make([]MigPlacement, len(requested))
	placed := make([]bool, len(requested))
	budget := migSearchBudget
	var search func() bool
	search = func() bool {
		remaining := make([]MigProfile, 0, len(requested))
		for i, profile := range requested {
			if !placed[i] {
				remaining = append(remaining, profile)
			}
		}
		if len(remaining) == 0 {
			return true
		}
		if !l.fits(used, remaining) {
			return false
		}
		idx := nextMigRequest(used, requested, placed)
		placed[idx] = true
		for _, candidate := range l.rank(used, requested[idx]) {
			if budget == 0 {
				break
			}
			budget--
			used = append(used, candidate)
			result[idx] = candidate
			if search() {
				return true
			}
			used = used[:len(used)-1]
		}
		placed[idx] = false
		return false
	}
	if !search() {
		return nil, false
	}
	return result, true
}

func findMigProfile(profiles []MigProfile, name string) (MigProfile, bool) {
	for _, profile := range profiles {
		if profile.Name == name {
			return profile, true
		}
	}
	return MigProfile{}, false
}

func migPlacementsOverlap(a, b MigPlacement) bool {
	return a.Start < b.Start+b.Size && b.Start < a.Start+a.Size
}

func migPlacementConflicts(candidate MigPlacement, occupied []MigPlacement) bool {
	for _, existing := range occupied {
		if migPlacementsOverlap(candidate, existing) {
			return true
		}
	}
	return false
}

// migSliceCount is where the furthest reported placement ends.
func migSliceCount(profiles []MigProfile) uint32 {
	count := uint32(0)
	for _, profile := range profiles {
		for _, p := range profile.Placements {
			if p.Size > 0 && p.Start+p.Size > count {
				count = p.Start + p.Size
			}
		}
	}
	return count
}

func migProfileFootprint(profile MigProfile) uint32 {
	footprint := uint32(0)
	for _, p := range profile.Placements {
		footprint = max(footprint, p.Size)
	}
	return footprint
}

func freeMigPlacements(profile MigProfile, occupied []MigPlacement) []MigPlacement {
	free := make([]MigPlacement, 0, len(profile.Placements))
	for _, candidate := range profile.Placements {
		if candidate.Size > 0 && !migPlacementConflicts(candidate, occupied) {
			free = append(free, candidate)
		}
	}
	return free
}

func migProfileSliceKey(profile string) string {
	if idx := strings.Index(profile, "."); idx > 0 {
		return profile[:idx]
	}
	return profile
}

// parseMigProfilePreference splits the annotation value into trimmed,
// de-duplicated entries. An entry is a profile name ("4g.20gb") or its slice
// key ("4g").
func parseMigProfilePreference(raw string) []string {
	var preferred []string
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" || slices.Contains(preferred, entry) {
			continue
		}
		preferred = append(preferred, entry)
	}
	return preferred
}

// migProfileCandidates orders profiles smallest first, with preferred ones
// moved to the front in the order they were listed.
func migProfileCandidates(profiles []MigProfile, preferred []string) []MigProfile {
	ordered := slices.Clone(profiles)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].MemoryMB != ordered[j].MemoryMB {
			return ordered[i].MemoryMB < ordered[j].MemoryMB
		}
		return migProfileFootprint(ordered[i]) < migProfileFootprint(ordered[j])
	})
	if len(preferred) == 0 {
		return ordered
	}
	candidates := make([]MigProfile, 0, len(ordered))
	taken := make([]bool, len(ordered))
	for _, entry := range preferred {
		for i, profile := range ordered {
			if !taken[i] && (profile.Name == entry || migProfileSliceKey(profile.Name) == entry) {
				candidates = append(candidates, profile)
				taken[i] = true
			}
		}
	}
	for i, profile := range ordered {
		if !taken[i] {
			candidates = append(candidates, profile)
		}
	}
	return candidates
}

// selectMigCandidate picks the first candidate profile that covers memoryMB
// and still has a free placement, together with its best placement.
func selectMigCandidate(profiles []MigProfile, occupied []MigPlacement, memoryMB uint, preferred []string) (MigProfile, MigPlacement, bool) {
	layout := newMigLayout(profiles)
	for _, profile := range migProfileCandidates(profiles, preferred) {
		if profile.MemoryMB < memoryMB {
			continue
		}
		if ranked := layout.rank(occupied, profile); len(ranked) > 0 {
			return profile, ranked[0], true
		}
	}
	return MigProfile{}, MigPlacement{}, false
}
