/*
Copyright 2019 The Kubernetes Authors.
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

// Copied from https://github.com/kubernetes/kubernetes/blob/v1.18.3/pkg/scheduler/internal/cache/snapshot.go
// as internal package is not allowed to import
// Modifications by Volcano Authors:
// 1. Added Volcano's own NodeInfo (`api.NodeInfo`) to the snapshot.
// 2. Added methods to retrieve Volcano's NodeInfo.

package k8s

import (
	"fmt"
	"maps"
	"slices"

	v1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"volcano.sh/volcano/pkg/scheduler/api"
)

// Snapshot is a snapshot of cache NodeInfo and NodeTree order. The scheduler takes a
// snapshot at the beginning of each scheduling cycle and uses it for its operations in that cycle.
type Snapshot struct {
	fwkInfo
	volcanoInfo

	// generation is the snapshot generation, used to identify whether the snapshot is stale.
	generation int64

	// nodeNameToIndex maps node name to index in both nodeInfoList for O(1) lookup
	nodeNameToIndex map[string]int
	// affinityNodeIndex maps node name to index in havePodsWithAffinityNodeInfoList
	affinityNodeIndex map[string]int
	// antiAffinityNodeIndex maps node name to index in havePodsWithRequiredAntiAffinityNodeInfoList
	antiAffinityNodeIndex map[string]int
	NodesInBinder         map[string]int
}

// fwkInfo holds snapshot information from the kube-scheduler framework.
type fwkInfo struct {
	// nodeInfoMap a map of node name to a snapshot of its NodeInfo.
	nodeInfoMap map[string]fwk.NodeInfo
	// nodeInfoList is the list of nodes as ordered in the cache's nodeTree.
	nodeInfoList []fwk.NodeInfo
	// havePodsWithAffinityNodeInfoList is the list of nodes with at least one pod declaring affinity terms.
	havePodsWithAffinityNodeInfoList []fwk.NodeInfo
	// havePodsWithRequiredAntiAffinityNodeInfoList is the list of nodes with at least one pod declaring
	// required anti-affinity terms.
	havePodsWithRequiredAntiAffinityNodeInfoList []fwk.NodeInfo
}

// volcanoInfo holds snapshot information for Volcano.
type volcanoInfo struct {
	// volcanoNodeInfoMap a map of node name to a snapshot of its volcano NodeInfo.
	nodeInfoMap map[string]*api.NodeInfo
	// volcanoNodeInfoList is the list of volcano nodes
	nodeInfoList []*api.NodeInfo
}

var _ fwk.SharedLister = &Snapshot{}

// NewEmptySnapshot initializes a Snapshot struct and returns it.
func NewEmptySnapshot() *Snapshot {
	return &Snapshot{
		fwkInfo: fwkInfo{
			nodeInfoMap:                      make(map[string]fwk.NodeInfo),
			nodeInfoList:                     make([]fwk.NodeInfo, 0),
			havePodsWithAffinityNodeInfoList: make([]fwk.NodeInfo, 0),
			havePodsWithRequiredAntiAffinityNodeInfoList: make([]fwk.NodeInfo, 0),
		},
		volcanoInfo: volcanoInfo{
			nodeInfoMap:  make(map[string]*api.NodeInfo),
			nodeInfoList: make([]*api.NodeInfo, 0),
		},
		generation:            0,
		nodeNameToIndex:       make(map[string]int),
		affinityNodeIndex:     make(map[string]int),
		antiAffinityNodeIndex: make(map[string]int),
	}
}

// NewSnapshot initializes a Snapshot struct and returns it. It's only used in batch scheduler(session scheduling) now.
// For agent scheduler(fast path scheduling), it needs to use NewEmptySnapshot and update the snapshot from cache incrementally.
func NewSnapshot(nodeInfoMap map[string]fwk.NodeInfo) *Snapshot {
	s := NewEmptySnapshot()
	s.fwkInfo.nodeInfoMap = nodeInfoMap
	s.fwkInfo.nodeInfoList = make([]fwk.NodeInfo, 0, len(nodeInfoMap))
	s.fwkInfo.havePodsWithAffinityNodeInfoList = make([]fwk.NodeInfo, 0, len(nodeInfoMap))
	s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList = make([]fwk.NodeInfo, 0, len(nodeInfoMap))
	for name, node := range nodeInfoMap {
		s.fwkInfo.nodeInfoList = append(s.fwkInfo.nodeInfoList, node)
		if len(node.GetPodsWithAffinity()) > 0 {
			s.affinityNodeIndex[name] = len(s.fwkInfo.havePodsWithAffinityNodeInfoList)
			s.fwkInfo.havePodsWithAffinityNodeInfoList = append(s.fwkInfo.havePodsWithAffinityNodeInfoList, node)
		}
		if len(node.GetPodsWithRequiredAntiAffinity()) > 0 {
			s.antiAffinityNodeIndex[name] = len(s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList)
			s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList = append(s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList, node)
		}
	}

	return s
}

// UpdateNodeAffinityLists keeps the affinity node indexes in sync when a
// scheduling trial adds or removes a Pod from an existing framework NodeInfo.
func (s *Snapshot) UpdateNodeAffinityLists(nodeName string) {
	if _, found := s.fwkInfo.nodeInfoMap[nodeName]; !found {
		return
	}
	s.updateAffinityList(nodeName)
	s.updateRequiredAntiAffinity(nodeName)
}

func (s *Snapshot) AddOrUpdateNodes(nodes []*api.NodeInfo) {
	for _, node := range nodes {
		s.addOrUpdateNode(node)
	}
}

// addOrUpdateNode adds or updates node information in both fwkInfo and volcanoInfo.
func (s *Snapshot) addOrUpdateNode(nodeInfo *api.NodeInfo) {
	// Create Volcano NodeInfo
	volcanoNodeInfo := nodeInfo.Clone()
	nodeName := volcanoNodeInfo.Node.Name
	// Create k8s NodeInfo from vcNodeInfo
	fwkNodeInfo := framework.NewNodeInfo(volcanoNodeInfo.Pods()...)
	fwkNodeInfo.SetNode(volcanoNodeInfo.Node)

	idx, exists := s.nodeNameToIndex[nodeName]
	if exists {
		// Update existing node in both lists
		s.volcanoInfo.nodeInfoList[idx] = volcanoNodeInfo
		s.fwkInfo.nodeInfoList[idx] = fwkNodeInfo
	} else {
		// New node, add to both lists and update index
		idx = len(s.fwkInfo.nodeInfoList)
		s.nodeNameToIndex[nodeName] = idx
		s.fwkInfo.nodeInfoList = append(s.fwkInfo.nodeInfoList, fwkNodeInfo)
		s.volcanoInfo.nodeInfoList = append(s.volcanoInfo.nodeInfoList, volcanoNodeInfo)
	}
	// Update maps
	s.volcanoInfo.nodeInfoMap[nodeName] = volcanoNodeInfo
	s.fwkInfo.nodeInfoMap[nodeName] = fwkNodeInfo

	// Update havePodsWithAffinityNodeInfoList
	s.updateAffinityList(nodeName)
	// Update havePodsWithRequiredAntiAffinityNodeInfoList
	s.updateRequiredAntiAffinity(nodeName)
	klog.V(5).Infof("Updated node[%s] in snapshot, volcano node info: %v, k8s node info: %v", nodeInfo.Name, volcanoNodeInfo, fwkNodeInfo)
}

// DeleteNode removes node information from both fwkInfo and volcanoInfo.
func (s *Snapshot) DeleteNode(nodeName string) {
	idx, exists := s.nodeNameToIndex[nodeName]
	if !exists {
		return
	}
	lastIdx := len(s.fwkInfo.nodeInfoList) - 1

	if idx < lastIdx {
		// Swap the node to be deleted with the last node.
		lastNodeName := s.fwkInfo.nodeInfoList[lastIdx].Node().Name

		// Swap fwkInfo.nodeInfoList
		s.fwkInfo.nodeInfoList[idx] = s.fwkInfo.nodeInfoList[lastIdx]
		s.fwkInfo.nodeInfoList = s.fwkInfo.nodeInfoList[:lastIdx]

		// Swap volcanoInfo.nodeInfoList
		s.volcanoInfo.nodeInfoList[idx] = s.volcanoInfo.nodeInfoList[lastIdx]
		s.volcanoInfo.nodeInfoList = s.volcanoInfo.nodeInfoList[:lastIdx]

		s.nodeNameToIndex[lastNodeName] = idx
	} else {
		s.fwkInfo.nodeInfoList = s.fwkInfo.nodeInfoList[:lastIdx]
		s.volcanoInfo.nodeInfoList = s.volcanoInfo.nodeInfoList[:lastIdx]
	}

	delete(s.nodeNameToIndex, nodeName)
	delete(s.fwkInfo.nodeInfoMap, nodeName)
	delete(s.volcanoInfo.nodeInfoMap, nodeName)

	s.removeNodeFromAffinityList(nodeName)
	s.removeNodeFromAntiAffinityList(nodeName)
}

// removeFromAffinityList remove node from the affinity list.
func (s *Snapshot) removeNodeFromAffinityList(nodeName string) {
	utilSwapDelete(
		s.affinityNodeIndex,
		&s.fwkInfo.havePodsWithAffinityNodeInfoList,
		nodeName,
	)
}

// removeNodeFromAntiAffinityList remove node from the anti affinity list.
func (s *Snapshot) removeNodeFromAntiAffinityList(nodeName string) {
	utilSwapDelete(
		s.antiAffinityNodeIndex,
		&s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList,
		nodeName,
	)
}

// utilSwapDelete removes an element from list by indexMap with swap-delete semantics.
func utilSwapDelete(indexMap map[string]int, list *[]fwk.NodeInfo, nodeName string) {
	idx, exists := indexMap[nodeName]
	if !exists {
		return
	}

	lastIdx := len(*list) - 1
	if idx < lastIdx {
		lastNodeName := (*list)[lastIdx].Node().Name
		(*list)[idx] = (*list)[lastIdx]
		indexMap[lastNodeName] = idx
	}

	*list = (*list)[:lastIdx]
	delete(indexMap, nodeName)
}

// updateAffinityList updates an affinity list based on node changes
func (s *Snapshot) updateAffinityList(nodeName string) {
	hasAffinity := len(s.fwkInfo.nodeInfoMap[nodeName].GetPodsWithAffinity()) > 0
	idx, exists := s.affinityNodeIndex[nodeName]

	switch {
	case hasAffinity && !exists:
		idx = len(s.fwkInfo.havePodsWithAffinityNodeInfoList)
		s.fwkInfo.havePodsWithAffinityNodeInfoList =
			append(s.fwkInfo.havePodsWithAffinityNodeInfoList, s.fwkInfo.nodeInfoMap[nodeName])
		s.affinityNodeIndex[nodeName] = idx

	case hasAffinity && exists:
		s.fwkInfo.havePodsWithAffinityNodeInfoList[idx] = s.fwkInfo.nodeInfoMap[nodeName]

	case !hasAffinity && exists:
		s.removeNodeFromAffinityList(nodeName)
	}
}

// updateAffinityList updates an affinity list based on node changes
func (s *Snapshot) updateRequiredAntiAffinity(nodeName string) {
	hasRequiredAntiAffinity := len(s.fwkInfo.nodeInfoMap[nodeName].GetPodsWithRequiredAntiAffinity()) > 0
	idx, exists := s.antiAffinityNodeIndex[nodeName]

	switch {
	case hasRequiredAntiAffinity && !exists:
		idx = len(s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList)
		s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList =
			append(s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList, s.fwkInfo.nodeInfoMap[nodeName])
		s.antiAffinityNodeIndex[nodeName] = idx

	case hasRequiredAntiAffinity && exists:
		s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList[idx] = s.fwkInfo.nodeInfoMap[nodeName]

	case !hasRequiredAntiAffinity && exists:
		s.removeNodeFromAntiAffinityList(nodeName)
	}
}

// PodFilter reports whether a Pod should be included when listing Pods.
type PodFilter func(*v1.Pod) bool

// PodsLister lists Pods by label or with an additional filter.
type PodsLister interface {
	List(selector labels.Selector) ([]*v1.Pod, error)
	FilteredList(filter PodFilter, selector labels.Selector) ([]*v1.Pod, error)
}

// Pods returns the snapshot's Pod lister.
func (s *Snapshot) Pods() PodsLister {
	return podLister(s.fwkInfo.nodeInfoList)
}

// NodeInfos returns a NodeInfoLister.
func (s *Snapshot) NodeInfos() fwk.NodeInfoLister {
	return s
}

// StorageInfos returns a StorageInfoLister.
func (s *Snapshot) StorageInfos() fwk.StorageInfoLister {
	return s
}

// Volcano does not track kube-scheduler PodGroup state in this snapshot; return an empty state so
// in-tree plugins that consult PodGroupStates keep working.
type emptyPodGroupState struct{}

func (emptyPodGroupState) AllPods() sets.Set[types.UID]        { return sets.Set[types.UID]{} }
func (emptyPodGroupState) AllPodsCount() int                   { return 0 }
func (emptyPodGroupState) UnscheduledPods() map[string]*v1.Pod { return nil }
func (emptyPodGroupState) AssumedPods() sets.Set[types.UID]    { return sets.Set[types.UID]{} }
func (emptyPodGroupState) AssignedPods() sets.Set[types.UID]   { return sets.Set[types.UID]{} }
func (emptyPodGroupState) ScheduledPods() []*v1.Pod            { return nil }
func (emptyPodGroupState) ScheduledPodsCount() int             { return 0 }

type snapshotPodGroupStateLister struct{}

func (snapshotPodGroupStateLister) Get(string, string) (fwk.PodGroupState, error) {
	return emptyPodGroupState{}, nil
}

// PodGroupStates implements fwk.SharedLister (Kubernetes 1.36+).
func (s *Snapshot) PodGroupStates() fwk.PodGroupStateLister {
	return snapshotPodGroupStateLister{}
}

// Volcano does not track kube-scheduler PodGroups or CompositePodGroups in this snapshot.
type snapshotPodGroupLister struct{}

func (snapshotPodGroupLister) Get(namespace, name string) (*schedulingv1beta1.PodGroup, error) {
	return nil, fmt.Errorf("pod group %s/%s not found in snapshot", namespace, name)
}

type snapshotCompositePodGroupLister struct{}

func (snapshotCompositePodGroupLister) Get(namespace, name string) (*schedulingv1alpha3.CompositePodGroup, error) {
	return nil, fmt.Errorf("composite pod group %s/%s not found in snapshot", namespace, name)
}

type snapshotCompositePodGroupStateLister struct{}

func (snapshotCompositePodGroupStateLister) Get(namespace, name string) (fwk.CompositePodGroupState, error) {
	return nil, fmt.Errorf("composite pod group state %s/%s not found in snapshot", namespace, name)
}

// PodGroups implements fwk.SharedLister (Kubernetes 1.37+).
func (s *Snapshot) PodGroups() fwk.PodGroupLister {
	return snapshotPodGroupLister{}
}

// CompositePodGroups implements fwk.SharedLister (Kubernetes 1.37+).
func (s *Snapshot) CompositePodGroups() fwk.CompositePodGroupLister {
	return snapshotCompositePodGroupLister{}
}

// CompositePodGroupStates implements fwk.SharedLister (Kubernetes 1.37+).
func (s *Snapshot) CompositePodGroupStates() fwk.CompositePodGroupStateLister {
	return snapshotCompositePodGroupStateLister{}
}

// VolcanoNodeInfos returns a list of volcano NodeInfo.
func (s *Snapshot) GetK8sNodeInfo(nodeName string) (fwk.NodeInfo, error) {
	if v, ok := s.fwkInfo.nodeInfoMap[nodeName]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("nodeinfo not found for node name %q", nodeName)
}

// VolcanoNodeInfos returns a list of volcano NodeInfo.
func (s *Snapshot) VolcanoNodeInfos() []*api.NodeInfo {
	return s.volcanoInfo.nodeInfoList
}

// GetVolcanoNodeInfo returns the volcano NodeInfo of the given node name.
func (s *Snapshot) GetVolcanoNodeInfo(nodeName string) (*api.NodeInfo, error) {
	if v, ok := s.volcanoInfo.nodeInfoMap[nodeName]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("nodeinfo not found for node name %q", nodeName)
}

// GetFwkNodeInfoMap returns internal fwk nodeInfoMap
func (s *Snapshot) GetFwkNodeInfoMap() map[string]fwk.NodeInfo {
	return s.fwkInfo.nodeInfoMap
}

// GetVolcanoNodeInfoMap returns internal volcano nodeInfoMap
func (s *Snapshot) GetVolcanoNodeInfoMap() map[string]*api.NodeInfo {
	return s.volcanoInfo.nodeInfoMap
}

// GetFwkNodeInfoList returns internal fwk nodeInfoList
func (s *Snapshot) GetFwkNodeInfoList() []fwk.NodeInfo {
	return s.fwkInfo.nodeInfoList
}

// GetVolcanoNodeInfoList returns internal volcano nodeInfoList
func (s *Snapshot) GetVolcanoNodeInfoList() []*api.NodeInfo {
	return s.volcanoInfo.nodeInfoList
}

// ShallowClone returns a copy of the snapshot whose maps and lists can be changed without
// affecting s. The NodeInfo records themselves are shared, so they must be treated as read-only.
// NodesInBinder is not copied.
func (s *Snapshot) ShallowClone() *Snapshot {
	return &Snapshot{
		fwkInfo: fwkInfo{
			nodeInfoMap:                      maps.Clone(s.fwkInfo.nodeInfoMap),
			nodeInfoList:                     slices.Clone(s.fwkInfo.nodeInfoList),
			havePodsWithAffinityNodeInfoList: slices.Clone(s.fwkInfo.havePodsWithAffinityNodeInfoList),
			havePodsWithRequiredAntiAffinityNodeInfoList: slices.Clone(s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList),
		},
		volcanoInfo: volcanoInfo{
			nodeInfoMap:  maps.Clone(s.volcanoInfo.nodeInfoMap),
			nodeInfoList: slices.Clone(s.volcanoInfo.nodeInfoList),
		},
		generation:            s.generation,
		nodeNameToIndex:       maps.Clone(s.nodeNameToIndex),
		affinityNodeIndex:     maps.Clone(s.affinityNodeIndex),
		antiAffinityNodeIndex: maps.Clone(s.antiAffinityNodeIndex),
	}
}

// ShareFrom makes s read the node data of src without copying it, keeping s's own NodesInBinder.
// src must not be modified afterwards, and s must not be modified either, because they share
// the same maps and lists.
func (s *Snapshot) ShareFrom(src *Snapshot) {
	s.fwkInfo = src.fwkInfo
	s.volcanoInfo = src.volcanoInfo
	s.generation = src.generation
	s.nodeNameToIndex = src.nodeNameToIndex
	s.affinityNodeIndex = src.affinityNodeIndex
	s.antiAffinityNodeIndex = src.antiAffinityNodeIndex
}

func (s *Snapshot) CloneNodesInBinder(nodesInBinder map[string]int) {
	s.NodesInBinder = make(map[string]int, len(nodesInBinder))
	maps.Copy(s.NodesInBinder, nodesInBinder)
}

type podLister []fwk.NodeInfo

// List returns the list of pods in the snapshot.
func (p podLister) List(selector labels.Selector) ([]*v1.Pod, error) {
	alwaysTrue := func(*v1.Pod) bool { return true }
	return p.FilteredList(alwaysTrue, selector)
}

// FilteredList returns a filtered list of pods in the snapshot.
func (p podLister) FilteredList(filter PodFilter, selector labels.Selector) ([]*v1.Pod, error) {
	// podFilter is expected to return true for most or all of the pods. We
	// can avoid expensive array growth without wasting too much memory by
	// pre-allocating capacity.
	maxSize := 0
	for _, n := range p {
		maxSize += len(n.GetPods())
	}
	pods := make([]*v1.Pod, 0, maxSize)
	for _, n := range p {
		for _, pod := range n.GetPods() {
			if filter(pod.GetPod()) && selector.Matches(labels.Set(pod.GetPod().Labels)) {
				pods = append(pods, pod.GetPod())
			}
		}
	}
	return pods, nil
}

// List returns the list of nodes in the snapshot.
func (s *Snapshot) List() ([]fwk.NodeInfo, error) {
	return s.fwkInfo.nodeInfoList, nil
}

// HavePodsWithAffinityList returns the list of nodes with at least one pods with inter-pod affinity
func (s *Snapshot) HavePodsWithAffinityList() ([]fwk.NodeInfo, error) {
	return s.fwkInfo.havePodsWithAffinityNodeInfoList, nil
}

// HavePodsWithRequiredAntiAffinityList returns the list of NodeInfos of nodes with pods with required anti-affinity terms.
func (s *Snapshot) HavePodsWithRequiredAntiAffinityList() ([]fwk.NodeInfo, error) {
	return s.fwkInfo.havePodsWithRequiredAntiAffinityNodeInfoList, nil
}

// HavePodsWithRequiredNonHostScopedAntiAffinityList stays empty: Volcano never enables InterPodAffinityHostnameFastPath.
func (s *Snapshot) HavePodsWithRequiredNonHostScopedAntiAffinityList() ([]fwk.NodeInfo, error) {
	return nil, nil
}

// Get returns the NodeInfo of the given node name.
func (s *Snapshot) Get(nodeName string) (fwk.NodeInfo, error) {
	if v, ok := s.fwkInfo.nodeInfoMap[nodeName]; ok && v.Node() != nil {
		return v, nil
	}
	return nil, fmt.Errorf("nodeinfo not found for node name %q", nodeName)
}

func (s *Snapshot) IsPVCUsedByPods(key string) bool {
	for _, nodeInfo := range s.fwkInfo.nodeInfoList {
		if nodeInfo.GetPVCRefCounts()[key] > 0 {
			return true
		}
	}
	return false
}

func (s *Snapshot) GetGeneration() int64 {
	return s.generation
}

func (s *Snapshot) SetGeneration(currentGeneration int64) {
	s.generation = currentGeneration
}
