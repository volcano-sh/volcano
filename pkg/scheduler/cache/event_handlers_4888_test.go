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

package cache

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/util"
)

// Simulate runtime events, not initial informer synchronization. An already
// bound default-scheduler pod can arrive before the informer sees its Node.
func TestSchedulerCache_PodBeforeNodeInformerMiss(t *testing.T) {
	sc := NewDefaultMockSchedulerCache("volcano")
	t.Cleanup(func() { ShutdownMockSchedulerCache(sc) })

	node := util.BuildNode("late-node", v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourcePods: resource.MustParse("100")}, nil)
	pod := util.BuildPod("default", "bound-pod", node.Name, v1.PodRunning, v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}, "", nil, nil)
	pod.Spec.SchedulerName = "default-scheduler"
	sc.AddPod(pod)

	placeholder := sc.Nodes[node.Name]
	require.NotNil(t, placeholder)
	require.Nil(t, placeholder.Node)
	require.Contains(t, placeholder.Tasks, api.PodKey(pod))
	require.NotContains(t, sc.Snapshot().Nodes, node.Name)

	// The CSI informer can enqueue a node sync independently of the Node
	// informer. At this point the Node lister has not seen the Node yet.
	sc.AddOrUpdateCSINode(&storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: node.Name}}, false)
	require.Equal(t, 1, sc.nodeQueue.Len())
	require.True(t, sc.processSyncNode())
	assert.NotContains(t, sc.Snapshot().Nodes, node.Name)

	// Node informer catches up, with no second Pod event.
	require.NoError(t, sc.nodeInformer.Informer().GetIndexer().Add(node))
	sc.AddNode(node, false)
	require.True(t, sc.processSyncNode())
	cached := sc.Snapshot().Nodes[node.Name]
	require.NotNil(t, cached)
	assert.Contains(t, cached.Tasks, api.PodKey(pod))
	assert.Equal(t, float64(2000), cached.Used.MilliCPU, "existing Pod CPU must not disappear")
	assert.Equal(t, float64(6000), cached.Idle.MilliCPU, "free CPU must not be overstated")
}

func TestSchedulerCache_RealNodeDeletionStillRemovesNode(t *testing.T) {
	sc := NewDefaultMockSchedulerCache("volcano")
	t.Cleanup(func() { ShutdownMockSchedulerCache(sc) })
	node := util.BuildNode("deleted-node", v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourcePods: resource.MustParse("100")}, nil)
	require.NoError(t, sc.nodeInformer.Informer().GetIndexer().Add(node))
	sc.AddNode(node, false)
	require.True(t, sc.processSyncNode())
	pod := util.BuildPod("default", "bound-pod", node.Name, v1.PodRunning, v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}, "", nil, nil)
	pod.Spec.SchedulerName = "default-scheduler"
	sc.AddPod(pod)
	require.Contains(t, sc.Snapshot().Nodes, node.Name)

	// A true Node deletion removes it even when a bound Pod is still cached.
	require.NoError(t, sc.nodeInformer.Informer().GetIndexer().Delete(node))
	sc.DeleteNode(node)
	require.True(t, sc.processSyncNode())
	assert.NotContains(t, sc.Nodes, node.Name)
	assert.NotContains(t, sc.Snapshot().Nodes, node.Name)
	assert.NotContains(t, sc.NodeList, node.Name)
}

func TestSchedulerCache_UninitializedNodePodDeletion(t *testing.T) {
	sc := NewDefaultMockSchedulerCache("volcano")
	t.Cleanup(func() { ShutdownMockSchedulerCache(sc) })
	pod := util.BuildPod("default", "departing-pod", "late-node", v1.PodRunning, v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}, "", nil, nil)
	pod.Spec.SchedulerName = "default-scheduler"
	sc.AddPod(pod)
	sc.AddOrUpdateCSINode(&storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: pod.Spec.NodeName}}, false)
	require.True(t, sc.processSyncNode())
	// When the remaining Pod itself disappears, do not retain an empty placeholder.
	sc.DeletePod(pod)
	assert.NotContains(t, sc.Nodes, pod.Spec.NodeName)
}
