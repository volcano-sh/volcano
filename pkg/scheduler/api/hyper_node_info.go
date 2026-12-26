/*
Copyright 2025 The Volcano Authors.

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
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	hypernodeutil "volcano.sh/volcano/pkg/util/hypernode"
)

// HyperNodesInfo stores and manages the hierarchical structure of HyperNodes.
type HyperNodesInfo struct {
	sync.Mutex

	// hyperNodes stores information about all HyperNodes.
	hyperNodes HyperNodeInfoMap
	// hyperNodesSetByTier stores HyperNode names grouped by their tier.
	hyperNodesSetByTier map[int]sets.Set[string]
	// realNodesSet stores the set of real nodes for each HyperNode, eg, s0 and s1 are members of s4,
	// s0->node0, node1, s1->node2, node3, s4->node0, node1, s1->node2, node3
	realNodesSet map[string]sets.Set[string]
	// nodeLister Lister to list Kubernetes nodes.
	nodeLister listerv1.NodeLister

	// ready indicates whether the HyperNodesInfo is ready (build process is complete).
	ready *atomic.Bool
	// generation is incremented after every successful effective topology change.
	// Consumers use it to refresh derived placement only when the HyperNode tree
	// or its resolved real-node membership has changed.
	generation atomic.Uint64
}

type HyperNodeInfoMap map[string]*HyperNodeInfo

type HyperNodeTierNameMap map[string]int

// NameForTier returns the tier name for a tier number, falling back to tier-N.
func (m HyperNodeTierNameMap) NameForTier(tier int, hyperNodes HyperNodeInfoMap) string {
	for name, mappedTier := range m {
		if mappedTier == tier {
			return name
		}
	}
	for _, hn := range hyperNodes {
		if hn.Tier() == tier && hn.TierName() != "" {
			return hn.TierName()
		}
	}
	return fmt.Sprintf("tier-%d", tier)
}

// FormatHyperNodeTierListing formats cluster HyperNode tier counts for logging.
func FormatHyperNodeTierListing(
	tiers []int,
	hyperNodesSetByTier map[int]sets.Set[string],
	tierNameMap HyperNodeTierNameMap,
	hyperNodes HyperNodeInfoMap,
) (total int, tierCount int, listing string) {
	sortedTiers := append([]int(nil), tiers...)
	sort.Sort(sort.Reverse(sort.IntSlice(sortedTiers)))
	parts := make([]string, 0, len(sortedTiers))
	for _, tier := range sortedTiers {
		names := hyperNodesSetByTier[tier]
		if names.Len() == 0 {
			continue
		}
		total += names.Len()
		tierCount++
		parts = append(parts, fmt.Sprintf("%s(tier=%d): %d", tierNameMap.NameForTier(tier, hyperNodes), tier, names.Len()))
	}
	return total, tierCount, strings.Join(parts, "; ")
}

// NewHyperNodesInfo initializes a new HyperNodesInfo instance.
func NewHyperNodesInfo(lister listerv1.NodeLister) *HyperNodesInfo {
	ready := new(atomic.Bool)
	ready.Store(true)
	return &HyperNodesInfo{
		hyperNodes:          make(map[string]*HyperNodeInfo),
		hyperNodesSetByTier: make(map[int]sets.Set[string]),
		realNodesSet:        make(map[string]sets.Set[string]),
		nodeLister:          lister,
		ready:               ready,
	}
}

// NewHyperNodesInfoWithCache initializes a new HyperNodesInfo instance with cache.
// This is just used for ut.
// TODO: abstract an interface to mock for ut.
func NewHyperNodesInfoWithCache(hyperNodesMap map[string]*HyperNodeInfo, hyperNodesSetByTier map[int]sets.Set[string], realNodesSet map[string]sets.Set[string], ready *atomic.Bool) *HyperNodesInfo {
	return &HyperNodesInfo{
		hyperNodes:          hyperNodesMap,
		hyperNodesSetByTier: hyperNodesSetByTier,
		realNodesSet:        realNodesSet,
		ready:               ready,
	}
}

// HyperNodeInfo stores information about a single HyperNode.
type HyperNodeInfo struct {
	Name      string
	HyperNode *topologyv1alpha1.HyperNode

	Parent   string
	Children sets.Set[string]

	tier       int
	tierName   string
	isDeleting bool
}

// HyperNodeInfoOption defines a function type for configuring HyperNodeInfo.
type HyperNodeInfoOption func(*HyperNodeInfo)

// TierOpt returns an option that sets the tier of the HyperNodeInfo.
func TierOpt(tier int) HyperNodeInfoOption {
	return func(hni *HyperNodeInfo) {
		hni.tier = tier
	}
}

// TierNameOpt returns an option that sets the tierName of the HyperNodeInfo.
func TierNameOpt(tierName string) HyperNodeInfoOption {
	return func(hni *HyperNodeInfo) {
		hni.tierName = tierName
	}
}

// ParentOpt returns an option that sets the parent of the HyperNodeInfo.
func ParentOpt(parent string) HyperNodeInfoOption {
	return func(hni *HyperNodeInfo) {
		hni.Parent = parent
	}
}

// IsDeletingOpt returns an option that sets the isDeleting flag of the HyperNodeInfo.
func IsDeletingOpt(isDeleting bool) HyperNodeInfoOption {
	return func(hni *HyperNodeInfo) {
		hni.isDeleting = isDeleting
	}
}

// NewHyperNodeInfo creates a new HyperNodeInfo instance.
func NewHyperNodeInfo(hn *topologyv1alpha1.HyperNode, opts ...HyperNodeInfoOption) *HyperNodeInfo {
	hni := &HyperNodeInfo{
		Name:      hn.Name,
		HyperNode: hn,
		tier:      hn.Spec.Tier,
		tierName:  hn.Spec.TierName,
		Children:  sets.New[string](),
	}

	// Apply all options
	for _, opt := range opts {
		opt(hni)
	}

	return hni
}

// String returns a string representation of the HyperNodeInfo.
func (hni *HyperNodeInfo) String() string {
	return strings.Join([]string{
		fmt.Sprintf("Name: %s", hni.Name),
		fmt.Sprintf(" Tier: %d", hni.tier),
		fmt.Sprintf(" TierName: %s", hni.tierName),
		fmt.Sprintf(" Parent: %s", hni.Parent)},
		",")
}

// Tier returns the tier of the hypernode
func (hni *HyperNodeInfo) Tier() int {
	return hni.tier
}

// TierName returns the configured tier name of the HyperNode.
func (hni *HyperNodeInfo) TierName() string {
	return hni.tierName
}

func (hni *HyperNodeInfo) DeepCopy() *HyperNodeInfo {
	if hni == nil {
		return nil
	}

	copiedHyperNodeInfo := &HyperNodeInfo{
		Name:       hni.Name,
		tier:       hni.tier,
		tierName:   hni.tierName,
		HyperNode:  hni.HyperNode.DeepCopy(),
		isDeleting: hni.isDeleting,
		Parent:     hni.Parent,
		Children:   hni.Children.Clone(),
	}

	return copiedHyperNodeInfo
}

// HyperNodes returns a deep copy of the map that store hypernode info.
// This ensures that the returned map is independent of the original, preventing unintended modifications.
func (hni *HyperNodesInfo) HyperNodes() HyperNodeInfoMap {
	copiedHyperNodes := make(map[string]*HyperNodeInfo, len(hni.hyperNodes))
	for hn, info := range hni.hyperNodes {
		copiedHyperNodes[hn] = info.DeepCopy()
	}

	return copiedHyperNodes
}

// HyperNodeTierNameMap returns the mapping of tierName and tier.
func (hni *HyperNodesInfo) HyperNodeTierNameMap() HyperNodeTierNameMap {
	hyperNodeTierNameMap := make(map[string]int, len(hni.hyperNodes))
	for _, info := range hni.hyperNodes {
		if info.tierName != "" {
			if existingTier, ok := hyperNodeTierNameMap[info.tierName]; ok && existingTier != info.tier {
				klog.Warningf("Conflicting tiers for tierName %s: existing %d, new %d. Using %d.", info.tierName, existingTier, info.tier, info.tier)
			}
			hyperNodeTierNameMap[info.tierName] = info.tier
		}
	}

	return hyperNodeTierNameMap
}

// HyperNode returns a hyperNode by name.
func (hni *HyperNodesInfo) HyperNode(name string) *topologyv1alpha1.HyperNode {
	hn := hni.hyperNodes[name]
	if hn == nil {
		return nil
	}
	return hn.HyperNode
}

// HyperNodesSetByTier returns a deep copy of the map that groups HyperNode names by their tier.
// This ensures that the returned map is independent of the original, preventing unintended modifications.
func (hni *HyperNodesInfo) HyperNodesSetByTier() map[int]sets.Set[string] {
	copiedHyperNodesSetByTier := make(map[int]sets.Set[string], len(hni.hyperNodesSetByTier))
	for tier, row := range hni.hyperNodesSetByTier {
		copiedHyperNodesSetByTier[tier] = row.Clone()
	}

	return copiedHyperNodesSetByTier
}

// RealNodesSet returns a deep copy of the map that stores the sets of real nodes for each HyperNode.
// This ensures that the returned map is independent of the original, preventing unintended modifications.
func (hni *HyperNodesInfo) RealNodesSet() map[string]sets.Set[string] {
	copiedRealNodesSet := make(map[string]sets.Set[string], len(hni.realNodesSet))
	for name, value := range hni.realNodesSet {
		copiedRealNodesSet[name] = value.Clone() // Clone the set to ensure a deep copy.
	}

	return copiedRealNodesSet
}

// Generation returns the current effective HyperNode topology generation.
func (hni *HyperNodesInfo) Generation() uint64 {
	return hni.generation.Load()
}

// DeleteHyperNode deletes a HyperNode from the cache and update hyperNode tree.
func (hni *HyperNodesInfo) DeleteHyperNode(name string) error {
	_, exists := hni.hyperNodes[name]
	hni.markHyperNodeIsDeleting(name)
	if err := hni.updateAncestors(name); err != nil {
		return err
	}
	hni.removeParent(name)

	// We can safely delete hyperNode after updated ancestors.
	hni.deleteHyperNode(name)
	if exists {
		hni.generation.Add(1)
	}
	return nil
}

func (hni *HyperNodesInfo) UpdateHyperNode(hn *topologyv1alpha1.HyperNode) error {
	name := hn.Name
	old, exists := hni.hyperNodes[name]

	specChanged := true
	membersChanged := true
	tierChanged := true
	if exists && old.HyperNode != nil {
		oldSpec := old.HyperNode.Spec
		tierChanged = oldSpec.Tier != hn.Spec.Tier
		membersChanged = !equality.Semantic.DeepEqual(oldSpec.Members, hn.Spec.Members)
		specChanged = membersChanged || tierChanged || oldSpec.TierName != hn.Spec.TierName
	}

	// A cached claimant may be retried after its previous owner releases a
	// member, even though the claimant's spec has not changed.
	ownershipChanged := false
	for _, member := range hn.Spec.Members {
		if member.Type == topologyv1alpha1.MemberTypeHyperNode && member.Selector.ExactMatch != nil {
			child := hni.hyperNodes[member.Selector.ExactMatch.Name]
			if !membersChanged && child != nil && child.Parent == "" {
				ownershipChanged = true
				break
			}
		}
	}

	// A deterministic parent choice is needed when informer delivery order
	// differs after a scheduler restart. Creation time is only a stable proxy:
	// it does not record when a HyperNode first claimed a member.
	preferredParentConflict := membersChanged && hni.hasPreferredParentConflict(hn)

	// Reject invalid relationships before changing the last usable topology.
	if membersChanged {
		if err := hni.validateHyperNodeMembers(hn); err != nil {
			return err
		}
	}

	// Fast-path: skip all rebuild work when the spec is unchanged AND the HyperNode
	// has only exact-match members with no released ownership to re-evaluate.
	//
	// Regex/label-match members resolve to a node set that depends on current cluster
	// state (i.e. which nodes exist), not just the spec. When a node is added or
	// deleted, UpdateHyperNode is called with the same unchanged spec to trigger a
	// re-evaluation of the selector. In that case we must NOT skip the rebuild even
	// though specChanged == false.
	if !specChanged && !ownershipChanged && exists && !hyperNodeHasRegexOrLabelMember(hn) {
		old.HyperNode = hn
		old.tier = hn.Spec.Tier
		old.tierName = hn.Spec.TierName
		return nil
	}

	// For selector-backed HyperNodes, an unchanged spec can still require a
	// rebuild after a Node add/delete/label update. Snapshot the resolved
	// membership of the affected ancestor chain so generation only advances
	// when that rebuild changes the effective topology.
	var previousResolvedNodes map[string]sets.Set[string]
	if !specChanged && exists && hyperNodeHasRegexOrLabelMember(hn) {
		previousResolvedNodes = make(map[string]sets.Set[string])
		for _, ancestor := range hni.hyperNodes.GetAncestors(name) {
			if nodes, found := hni.realNodesSet[ancestor]; found {
				previousResolvedNodes[ancestor] = nodes.Clone()
			}
		}
	}

	// Release any children removed from this node's member list and record them so
	// that we can immediately rebuild any other HyperNode that spec-claims one of
	// those newly-freed members (they may have previously failed to adopt the member
	// because it still had a parent pointer here).
	var freedMembers sets.Set[string]
	if membersChanged {
		freedMembers = hni.updateParent(hn)
	}

	if !exists || tierChanged {
		hni.updateHyperNodesSetByTier(hn)
	}

	if exists {
		old.HyperNode = hn
		old.tier = hn.Spec.Tier
		old.tierName = hn.Spec.TierName
	} else {
		hni.hyperNodes[name] = NewHyperNodeInfo(hn)
	}

	// Rebuild the ancestor chain whenever:
	// - members (spec) changed, OR
	// - this HyperNode uses regex/label selectors whose resolved node set may have
	//   changed because a cluster node was added or deleted.
	if membersChanged || ownershipChanged || hyperNodeHasRegexOrLabelMember(hn) {
		nodes, err := hni.nodeLister.List(labels.Everything())
		if err != nil {
			klog.ErrorS(err, "Failed to list nodes", "hyperNodeName", name)
			hni.setReady(false)
			return err
		}

		var rebuildErr error
		if preferredParentConflict || ownershipChanged {
			rebuildErr = hni.rebuildAllCache(nodes)
		} else {
			rebuildErr = hni.rebuildCache(name, nodes)
		}
		if rebuildErr != nil {
			hni.setReady(false)
			return rebuildErr
		}

		// For each child released above, find every other HyperNode whose spec
		// claims that child as an exact-match member and rebuild it now.  Those
		// nodes may have failed to adopt the child while it still had a parent
		// pointer here; releasing that pointer makes the adoption valid.
		for freed := range freedMembers {
			for _, claimer := range hni.hyperNodesThatClaimMember(freed, name) {
				if err := hni.rebuildCache(claimer, nodes); err != nil {
					hni.setReady(false)
					return err
				}
			}
		}

		hni.setReady(true)
	}
	effectiveTopologyChanged := specChanged || ownershipChanged
	if previousResolvedNodes != nil {
		for _, ancestor := range hni.hyperNodes.GetAncestors(name) {
			before, existedBefore := previousResolvedNodes[ancestor]
			after, existsAfter := hni.realNodesSet[ancestor]
			if existedBefore != existsAfter || !before.Equal(after) {
				effectiveTopologyChanged = true
				break
			}
		}
	}
	if effectiveTopologyChanged {
		hni.generation.Add(1)
	}
	return nil
}

// hasPreferredParentConflict reports whether hn should take a claimed child
// from its currently cached parent according to the stable parent ordering.
func (hni *HyperNodesInfo) hasPreferredParentConflict(hn *topologyv1alpha1.HyperNode) bool {
	for _, member := range hn.Spec.Members {
		if member.Type != topologyv1alpha1.MemberTypeHyperNode || member.Selector.ExactMatch == nil {
			continue
		}
		child := hni.hyperNodes[member.Selector.ExactMatch.Name]
		if child == nil || child.Parent == "" || child.Parent == hn.Name {
			continue
		}
		currentParent := hni.hyperNodes[child.Parent]
		if currentParent != nil && currentParent.HyperNode != nil && hyperNodeComesBefore(hn, currentParent.HyperNode) {
			return true
		}
	}
	return false
}

// hyperNodeComesBefore defines the deterministic winner for conflicting
// parent claims: older objects win, with name as a stable timestamp tie-break.
func hyperNodeComesBefore(a, b *topologyv1alpha1.HyperNode) bool {
	if a == nil || b == nil {
		return b != nil
	}
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// validateHyperNodeMembers checks the proposed child edges against the cached tree.
func (hni *HyperNodesInfo) validateHyperNodeMembers(hn *topologyv1alpha1.HyperNode) error {
	var ancestors sets.Set[string]
	for _, member := range hn.Spec.Members {
		if member.Type != topologyv1alpha1.MemberTypeHyperNode {
			continue
		}
		name := hni.exactMatchMember(member.Selector)
		if name == "" {
			continue
		}
		if ancestors == nil {
			ancestors = sets.New(hni.hyperNodes.GetAncestors(hn.Name)...)
		}
		if ancestors.Has(name) {
			return fmt.Errorf("cyclic dependency detected: HyperNode %s cannot have ancestor %s as a member", hn.Name, name)
		}
		if child := hni.hyperNodes[name]; child != nil && child.Parent != "" && child.Parent != hn.Name {
			currentParent := hni.hyperNodes[child.Parent]
			if currentParent == nil || currentParent.HyperNode == nil || !hyperNodeComesBefore(hn, currentParent.HyperNode) {
				return fmt.Errorf("HyperNode %s already has a parent %s, and cannot set another parent %s", name, child.Parent, hn.Name)
			}
		}
	}
	return nil
}

// hyperNodeHasRegexOrLabelMember reports whether any member of hn uses a regex or
// label selector. Such HyperNodes have a realNodesSet that depends on live cluster
// node state, not just the spec, so they require a rebuild on every node event.
func hyperNodeHasRegexOrLabelMember(hn *topologyv1alpha1.HyperNode) bool {
	for _, member := range hn.Spec.Members {
		if member.Selector.RegexMatch != nil || member.Selector.LabelMatch != nil {
			return true
		}
	}
	return false
}

func (hni *HyperNodesInfo) BuildHyperNodeCache(hn *HyperNodeInfo, processed sets.Set[string], ancestorsChain sets.Set[string], ancestors sets.Set[string], nodes []*corev1.Node) error {
	// Check for cyclic dependency.
	if ancestorsChain.Has(hn.Name) {
		return fmt.Errorf("cyclic dependency detected: HyperNode %s is already in the ancestor chain %v", hn.Name, sets.List(ancestorsChain))
	}
	// Pruning operation: skip if hyperNode already processed.
	if processed.Has(hn.Name) {
		return nil
	}
	// Only process current hyperNode's ancestor, other hyperNodes are no need to update.
	if !ancestors.Has(hn.Name) {
		return nil
	}

	ancestorsChain.Insert(hn.Name)
	defer ancestorsChain.Delete(hn.Name)

	if hni.hyperNodeIsDeleting(hn.Name) {
		klog.InfoS("HyperNode is being deleted", "name", hn.Name)
		return nil
	}

	for _, member := range hn.HyperNode.Spec.Members {
		switch member.Type {
		case topologyv1alpha1.MemberTypeNode:
			if _, ok := hni.realNodesSet[hn.Name]; !ok {
				hni.realNodesSet[hn.Name] = sets.New[string]()
			}
			members := hypernodeutil.GetMembers(member.Selector, nodes)
			klog.V(5).InfoS("Get members of hyperNode", "name", hn.Name, "members", members)
			hni.realNodesSet[hn.Name] = hni.realNodesSet[hn.Name].Union(members)

		case topologyv1alpha1.MemberTypeHyperNode:
			// HyperNode member does not support regex match.
			memberName := hni.exactMatchMember(member.Selector)
			if memberName == "" {
				continue
			}

			if err := hni.addChild(hn.Name, memberName); err != nil {
				child := hni.hyperNodes[memberName]
				if child != nil && child.Parent != "" && child.Parent != hn.Name {
					currentParent := hni.hyperNodes[child.Parent]
					if currentParent != nil && currentParent.HyperNode != nil && hyperNodeComesBefore(currentParent.HyperNode, hn.HyperNode) {
						// The cache rebuild visits preferred parents first. Ignore
						// later conflicting claims to keep ownership deterministic.
						klog.V(3).InfoS("Ignoring lower-priority HyperNode parent claim", "child", memberName, "parent", hn.Name, "err", err)
						continue
					}
				}
				return err
			}

			memberHn, ok := hni.hyperNodes[memberName]
			if !ok {
				klog.InfoS("HyperNode not exists in cache, maybe not created or not be watched", "name", memberName, "parent", hn.Name)
				continue
			}

			// Recursively build cache for the member HyperNode.
			if err := hni.BuildHyperNodeCache(memberHn, processed, ancestorsChain, ancestors, nodes); err != nil {
				return err
			}

			if _, ok := hni.realNodesSet[hn.Name]; !ok {
				hni.realNodesSet[hn.Name] = sets.New[string]()
			}
			hni.realNodesSet[hn.Name] = hni.realNodesSet[hn.Name].Union(hni.realNodesSet[memberName])

		default:
			klog.ErrorS(nil, "Unknown member type", "type", member.Type)
		}
	}

	processed.Insert(hn.Name)
	klog.V(3).InfoS("Successfully built RealNodesSet with members", "name", hn.Name, "nodeSets", hni.realNodesSet[hn.Name])
	return nil
}

// Ready returns whether the HyperNodesInfo is built complete with no err
// and all members are cached and then scheduler can start schedule based on hyperNodes view.
func (hni *HyperNodesInfo) Ready() bool {
	return hni.ready.Load()
}

// setReady sets the ready flag.
func (hni *HyperNodesInfo) setReady(ready bool) {
	hni.ready.Store(ready)
}

// updateParent clears the parent pointer of any HyperNode children that were
// removed from hn's member list, and returns the set of those freed children.
func (hni *HyperNodesInfo) updateParent(hn *topologyv1alpha1.HyperNode) sets.Set[string] {
	oldMembers := hni.HyperNodeChildren(hn.Name)
	newMembers := sets.New[string]()
	for _, member := range hn.Spec.Members {
		if member.Type == topologyv1alpha1.MemberTypeHyperNode && member.Selector.ExactMatch != nil {
			newMembers.Insert(member.Selector.ExactMatch.Name)
		}
	}

	removedMembers := oldMembers.Difference(newMembers)
	for member := range removedMembers {
		if child := hni.hyperNodes[member]; child != nil && child.Parent == hn.Name {
			hni.resetParent(member)
		} else {
			removedMembers.Delete(member)
		}
	}
	return removedMembers
}

// GetDescendants returns all descendants of a given HyperNode.
func (hni *HyperNodesInfo) GetDescendants(hyperNodeName string) sets.Set[string] {
	queue := []string{hyperNodeName}
	descendants := sets.New[string]()

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		descendants.Insert(current)
		if hn, ok := hni.hyperNodes[current]; ok {
			for _, member := range hn.HyperNode.Spec.Members {
				if member.Type == topologyv1alpha1.MemberTypeHyperNode && member.Selector.ExactMatch != nil {
					childName := member.Selector.ExactMatch.Name
					if !descendants.Has(childName) {
						queue = append(queue, childName)
					}
				}
			}
		}
	}
	return descendants
}

// HyperNodeChildren returns the direct HyperNode members of the accepted spec.
func (hni *HyperNodesInfo) HyperNodeChildren(hyperNodeName string) sets.Set[string] {
	children := sets.New[string]()
	hn, ok := hni.hyperNodes[hyperNodeName]
	if !ok {
		return children
	}

	for _, member := range hn.HyperNode.Spec.Members {
		if member.Type == topologyv1alpha1.MemberTypeHyperNode && member.Selector.ExactMatch != nil {
			childName := member.Selector.ExactMatch.Name
			children.Insert(childName)
		}
	}
	return children
}

// GetLeafNodes returns the leaf hyperNodes set for a given hyperNode.
func (hni *HyperNodesInfo) GetLeafNodes(hyperNodeName string) sets.Set[string] {
	leafNodes := sets.New[string]()
	ancestorsChain := sets.New[string]()
	hni.findLeafNodesWithCycleCheck(hyperNodeName, leafNodes, ancestorsChain)
	return leafNodes
}

func (hni *HyperNodesInfo) findLeafNodesWithCycleCheck(hyperNodeName string, leafNodes sets.Set[string], ancestorsChain sets.Set[string]) {
	if ancestorsChain.Has(hyperNodeName) {
		klog.ErrorS(nil, "Cycle detected in HyperNode hierarchy", "hyperNode", hyperNodeName)
		return
	}

	hn, ok := hni.hyperNodes[hyperNodeName]
	if !ok {
		return
	}

	ancestorsChain.Insert(hyperNodeName)
	defer ancestorsChain.Delete(hyperNodeName)

	isLeaf := true
	for _, member := range hn.HyperNode.Spec.Members {
		if member.Type == topologyv1alpha1.MemberTypeHyperNode {
			isLeaf = false
			hni.findLeafNodesWithCycleCheck(member.Selector.ExactMatch.Name, leafNodes, ancestorsChain)
		}
	}

	if isLeaf {
		leafNodes.Insert(hyperNodeName)
	}
}

// GetRegexOrLabelMatchLeafHyperNodes returns leaf hyperNodes whose member's selector is regex or label match.
func (hni *HyperNodesInfo) GetRegexOrLabelMatchLeafHyperNodes() sets.Set[string] {
	leaf := sets.New[string]()
	for name, hnInfo := range hni.hyperNodes {
		if hnInfo == nil || hnInfo.HyperNode == nil {
			continue
		}

		isLeaf := true
		hasMatch := false
		for _, member := range hnInfo.HyperNode.Spec.Members {
			if member.Type == topologyv1alpha1.MemberTypeHyperNode {
				isLeaf = false
				break
			}
			if member.Selector.RegexMatch != nil || member.Selector.LabelMatch != nil {
				hasMatch = true
			}
		}
		if isLeaf && hasMatch {
			leaf.Insert(name)
		}
	}
	return leaf
}

// addChild adds the HyperNode member to the parent and sets the parent of a HyperNode member.
func (hni *HyperNodesInfo) addChild(parent, member string) error {
	parentHn, ok := hni.hyperNodes[parent]
	if !ok {
		return fmt.Errorf("parent HyperNode %s not exists in cache", parent)
	}

	childHn, ok := hni.hyperNodes[member]
	if !ok {
		klog.InfoS("HyperNode not exists in cache, maybe not created or not be watched, will set parent first", "name", member, "parent", parent)
		childHn = NewHyperNodeInfo(&topologyv1alpha1.HyperNode{ObjectMeta: metav1.ObjectMeta{
			Name: member,
		}})
		hni.hyperNodes[member] = childHn
	}

	if childHn.Parent != "" && childHn.Parent != parent {
		return fmt.Errorf("HyperNode %s already has a parent %s, and cannot set another parent %s", member, childHn.Parent, parent)
	}

	childHn.Parent = parent
	parentHn.Children.Insert(member)

	return nil
}

// GetMembers retrieves the members of a HyperNode based on the selector.
//
// Deprecated: use hypernodeutil.GetMembers. This wrapper is kept for source
// compatibility with callers that imported the scheduler API helper.
func GetMembers(selector topologyv1alpha1.MemberSelector, nodes []*corev1.Node) sets.Set[string] {
	return hypernodeutil.GetMembers(selector, nodes)
}

// exactMatchMember retrieves the member name if the selector is an exact match.
func (hni *HyperNodesInfo) exactMatchMember(selector topologyv1alpha1.MemberSelector) string {
	if selector.ExactMatch != nil {
		return selector.ExactMatch.Name
	}
	return ""
}

// hyperNodesThatClaimMember returns the names of all HyperNodes (other than
// 'exclude') whose spec lists 'memberName' as an exact-match HyperNode member.
// These are nodes that may have been blocked from adopting 'memberName' while it
// still carried a parent pointer to another HyperNode.
func (hni *HyperNodesInfo) hyperNodesThatClaimMember(memberName, exclude string) []string {
	var claimers []string
	for name, hnInfo := range hni.hyperNodes {
		if name == exclude || hnInfo == nil || hnInfo.HyperNode == nil {
			continue
		}
		for _, member := range hnInfo.HyperNode.Spec.Members {
			if member.Type == topologyv1alpha1.MemberTypeHyperNode &&
				member.Selector.ExactMatch != nil &&
				member.Selector.ExactMatch.Name == memberName {
				claimers = append(claimers, name)
				break
			}
		}
	}
	return claimers
}

// updateAncestors rebuilds the cache for the ancestor chain of the given HyperNode.
func (hni *HyperNodesInfo) updateAncestors(name string) error {
	nodes, err := hni.nodeLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list nodes", "hyperNodeName", name)
		hni.setReady(false)
		return err
	}

	if err := hni.rebuildCache(name, nodes); err != nil {
		hni.setReady(false)
		return err
	}

	hni.setReady(true)
	return nil
}

// rebuildCache recomputes the realNodesSet and parent/child relationships for the
// full ancestor chain of 'name', using the provided node list.
// The ancestor set is computed once and reused across all BuildHyperNodeCache calls
// to avoid repeated allocations.
func (hni *HyperNodesInfo) rebuildCache(name string, nodes []*corev1.Node) error {
	ancestors := hni.hyperNodes.GetAncestors(name)
	ancestorSet := sets.New(ancestors...)

	// Clear all derived state for ancestors before recomputing from scratch.
	for _, ancestor := range ancestors {
		delete(hni.realNodesSet, ancestor)
		hni.resetParent(ancestor)
		hni.resetChildren(ancestor)
	}

	processed := sets.New[string]()
	ancestorsChain := sets.New[string]()
	for _, ancestor := range ancestors {
		hn, ok := hni.hyperNodes[ancestor]
		if !ok {
			continue
		}
		if err := hni.BuildHyperNodeCache(hn, processed, ancestorsChain, ancestorSet, nodes); err != nil {
			return err
		}
	}

	return nil
}

// rebuildAllCache reconstructs derived topology in deterministic parent order.
// It is used when a newly observed, higher-priority parent supersedes the
// currently cached parent.
func (hni *HyperNodesInfo) rebuildAllCache(nodes []*corev1.Node) error {
	for name := range hni.hyperNodes {
		delete(hni.realNodesSet, name)
		hni.resetParent(name)
		hni.resetChildren(name)
	}

	names := make([]string, 0, len(hni.hyperNodes))
	for name := range hni.hyperNodes {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		return hyperNodeComesBefore(hni.hyperNodes[names[i]].HyperNode, hni.hyperNodes[names[j]].HyperNode)
	})

	all := sets.New(names...)
	// Resolve every exact HyperNode membership claim before recursive cache
	// construction. A recursive walk can otherwise let a nested, lower-priority
	// parent claim a child before the globally preferred parent is visited.
	claims := make(map[string]string)
	for _, name := range names {
		hn := hni.hyperNodes[name].HyperNode
		if hn == nil {
			continue
		}
		for _, member := range hn.Spec.Members {
			if member.Type != topologyv1alpha1.MemberTypeHyperNode {
				continue
			}
			child := hni.exactMatchMember(member.Selector)
			if child == "" {
				continue
			}
			winner, exists := claims[child]
			if !exists || hyperNodeComesBefore(hn, hni.hyperNodes[winner].HyperNode) {
				claims[child] = name
			}
		}
	}
	for child, parent := range claims {
		if err := hni.addChild(parent, child); err != nil {
			return err
		}
	}

	processed := sets.New[string]()
	ancestorsChain := sets.New[string]()
	for _, name := range names {
		if err := hni.BuildHyperNodeCache(hni.hyperNodes[name], processed, ancestorsChain, all, nodes); err != nil {
			return err
		}
	}
	return nil
}

// removeFromTierSet removes a HyperNode from the tier set.
func (hni *HyperNodesInfo) removeFromTierSet(hyperNodeName string, tier int) {
	set, ok := hni.hyperNodesSetByTier[tier]
	if !ok {
		return
	}

	set.Delete(hyperNodeName)
	if set.Len() == 0 {
		delete(hni.hyperNodesSetByTier, tier)
	}
}

func (hni *HyperNodesInfo) updateHyperNodesSetByTier(hyperNode *topologyv1alpha1.HyperNode) {
	tier := hyperNode.Spec.Tier
	old, exists := hni.hyperNodes[hyperNode.Name]
	if exists {
		if old.tier != hyperNode.Spec.Tier {
			hni.removeFromTierSet(hyperNode.Name, old.tier)
		}
	}
	if _, ok := hni.hyperNodesSetByTier[tier]; !ok {
		hni.hyperNodesSetByTier[tier] = sets.New[string]()
	}
	hni.hyperNodesSetByTier[tier].Insert(hyperNode.Name)
}

// removeParent removes the parent of a HyperNode.
func (hni *HyperNodesInfo) removeParent(name string) {
	children := hni.HyperNodeChildren(name)
	for child := range children {
		if info := hni.hyperNodes[child]; info != nil && info.Parent == name {
			hni.resetParent(child)
		}
	}
}

func (hni *HyperNodesInfo) resetParent(name string) {
	if hn, ok := hni.hyperNodes[name]; ok {
		hn.Parent = ""
	}
}

func (hni *HyperNodesInfo) resetChildren(name string) {
	if hn, ok := hni.hyperNodes[name]; ok {
		hn.Children.Clear()
	}
}

func (hni *HyperNodesInfo) deleteHyperNode(name string) {
	hn, ok := hni.hyperNodes[name]
	if !ok {
		klog.ErrorS(nil, "HyperNode not exists in cache", "name", name)
		return
	}
	delete(hni.hyperNodes, name)
	hni.removeFromTierSet(name, hn.tier)
}

// markHyperNodeIsDeleting marks a HyperNode as being deleted.
func (hni *HyperNodesInfo) markHyperNodeIsDeleting(name string) {
	hn, ok := hni.hyperNodes[name]
	if !ok {
		klog.ErrorS(nil, "HyperNode not exists in cache", "name", name)
		return
	}
	hn.isDeleting = true
}

// hyperNodeIsDeleting checks if a HyperNode is being deleted.
func (hni *HyperNodesInfo) hyperNodeIsDeleting(name string) bool {
	hn, ok := hni.hyperNodes[name]
	if !ok {
		klog.ErrorS(nil, "HyperNode not exists in cache", "name", name)
		return false
	}
	return hn.isDeleting
}

// HyperNodesInfo returns the hyperNodes info with a human-readable string.
func (hni *HyperNodesInfo) HyperNodesInfo() map[string]string {
	actualHyperNodes := make(map[string]string)
	for name, hn := range hni.hyperNodes {
		actualHyperNodes[name] = hn.String()
	}
	return actualHyperNodes
}

// NodeRegexOrLabelMatchLeafHyperNode checks if a given node matches the MemberSelector of a HyperNode.
func (hni *HyperNodesInfo) NodeRegexOrLabelMatchLeafHyperNode(nodeName string, hyperNodeName string) (bool, error) {
	hn, ok := hni.hyperNodes[hyperNodeName]
	if !ok {
		return false, fmt.Errorf("HyperNode %s not found in cache", hyperNodeName)
	}

	for _, member := range hn.HyperNode.Spec.Members {
		if member.Type == topologyv1alpha1.MemberTypeNode {
			if hni.nodeMatchSelector(nodeName, member.Selector) {
				return true, nil
			}
		}
	}
	return false, nil
}

// nodeMatchSelector checks if a node matches a MemberSelector.
func (hni *HyperNodesInfo) nodeMatchSelector(nodeName string, selector topologyv1alpha1.MemberSelector) bool {
	if selector.RegexMatch == nil && selector.LabelMatch == nil {
		return false
	}

	if selector.RegexMatch != nil {
		reg, err := regexp.Compile(selector.RegexMatch.Pattern)
		if err != nil {
			klog.ErrorS(err, "Failed to compile regex pattern", "pattern", selector.RegexMatch.Pattern)
			return false
		}
		return reg.MatchString(nodeName)
	}
	if selector.LabelMatch != nil {
		if len(selector.LabelMatch.MatchLabels) == 0 && len(selector.LabelMatch.MatchExpressions) == 0 {
			return false
		}
		labelSelector, err := metav1.LabelSelectorAsSelector(selector.LabelMatch)
		if err != nil {
			klog.ErrorS(err, "Failed to convert labelMatch to labelSelector", "LabelMatch", selector.LabelMatch)
			return false
		}
		node, err := hni.nodeLister.Get(nodeName)

		if err != nil {
			klog.ErrorS(err, "Failed to get node", "nodeName", nodeName)
			return false
		}
		nodeLabels := labels.Set(node.Labels)
		if labelSelector.Matches(nodeLabels) {
			return true
		}
	}
	return false
}

// GetAncestors returns all ancestors of a given HyperNode.
func (hnim HyperNodeInfoMap) GetAncestors(name string) []string {
	ancestors := []string{name}
	queue := []string{name}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		parent := ""
		hn, ok := hnim[current]
		if ok && hn.Parent != "" {
			parent = hn.Parent
		} else {
			parent = hnim.getParent(current)
		}
		if parent != "" && !slices.Contains(ancestors, parent) {
			ancestors = append(ancestors, parent)
			queue = append(queue, parent)
		}
	}
	return ancestors
}

// GetAncestorHyperNode returns the ancestor HyperNode name at the given tier.
func (hnim HyperNodeInfoMap) GetAncestorHyperNode(hyperNodeName string, tier int) string {
	for _, ancestor := range hnim.GetAncestors(hyperNodeName) {
		if hn, ok := hnim[ancestor]; ok && hn.Tier() == tier {
			return ancestor
		}
	}
	return ""
}

// ResolveHyperNodesAtTier maps a placed HyperNode to topology domains at tier.
func (hnim HyperNodeInfoMap) ResolveHyperNodesAtTier(hyperNodeName string, tier int) []string {
	hn, ok := hnim[hyperNodeName]
	if !ok {
		return nil
	}
	if hn.Tier() > tier {
		return hnim.hyperNodesAtTierUnder(hyperNodeName, tier)
	}
	if ancestor := hnim.GetAncestorHyperNode(hyperNodeName, tier); ancestor != "" {
		return []string{ancestor}
	}
	return nil
}

func (hnim HyperNodeInfoMap) hyperNodesAtTierUnder(root string, tier int) []string {
	names := make([]string, 0)
	for name, hn := range hnim {
		if hn.Tier() != tier {
			continue
		}
		for _, ancestor := range hnim.GetAncestors(name) {
			if ancestor == root {
				names = append(names, name)
				break
			}
		}
	}
	sort.Strings(names)
	return names
}

// GetAncestorHyperNodeByTierName returns the ancestor at the configured tier name.
func (hnim HyperNodeInfoMap) GetAncestorHyperNodeByTierName(hyperNodeName, tierName string) string {
	for _, ancestor := range hnim.GetAncestors(hyperNodeName) {
		if hn, ok := hnim[ancestor]; ok && hn.TierName() == tierName {
			return ancestor
		}
	}
	return ""
}

// getParent returns hyperNode's parent, this is usually used when a new hyperNode is added
// but the BuildHyperNodeCache has not built the hyperNode's cache.
func (hnim HyperNodeInfoMap) getParent(name string) string {
	tier := -1
	if hn, ok := hnim[name]; ok {
		tier = hn.tier
	}
	for _, hn := range hnim {
		if hn.tier <= tier {
			continue
		}
		for _, member := range hn.HyperNode.Spec.Members {
			// hyperNode's parent must also be a hyperNode.
			if member.Type == topologyv1alpha1.MemberTypeNode || member.Selector.ExactMatch == nil {
				continue
			}
			memberName := member.Selector.ExactMatch.Name
			if memberName == name {
				// just find one is ok.
				return hn.Name
			}
		}
	}
	return ""
}

// GetLCAHyperNode returns the least common ancestor hypernode of the hypernode to be allocated and job's already allocated hypernode
func (hnim HyperNodeInfoMap) GetLCAHyperNode(hypernode, jobHyperNode string) string {
	if hypernode == "" {
		return jobHyperNode
	}
	if jobHyperNode == "" {
		return hypernode
	}

	hyperNodeAncestors := hnim.GetAncestors(hypernode)
	jobHyperNodeAncestors := hnim.GetAncestors(jobHyperNode)

	hyperNodeAncestorsMap := make(map[string]bool)
	for _, ancestor := range hyperNodeAncestors {
		hyperNodeAncestorsMap[ancestor] = true
	}

	for _, ancestor := range jobHyperNodeAncestors {
		if hyperNodeAncestorsMap[ancestor] {
			return ancestor
		}
	}
	return ""
}
