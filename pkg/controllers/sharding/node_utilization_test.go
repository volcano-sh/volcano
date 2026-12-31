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

package sharding

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
)

func testNodeUtilizationCache(t testing.TB, pods ...*corev1.Pod) *ShardingController {
	t.Helper()
	factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
	nodeInformer := factory.Core().V1().Nodes()
	sc := &ShardingController{
		nodeLister:  nodeInformer.Lister(),
		podInformer: factory.Core().V1().Pods(),
	}
	sc.initNodeIndices()
	require.NoError(t, nodeInformer.Informer().GetIndexer().Add(CreateTestNode("worker", "64", false, nil)))
	for _, pod := range pods {
		require.NoError(t, sc.podInformer.Informer().GetIndexer().Add(pod))
	}
	return sc
}

func TestCalculateNodeUtilizationReadsCachedPods(t *testing.T) {
	running := CreateTestPod("default", "running", "worker", "500m", "128Mi")
	pending := CreateTestPod("default", "pending", "worker", "500m", "128Mi")
	pending.Status.Phase = corev1.PodPending
	succeeded := CreateTestPod("default", "succeeded", "worker", "4", "1Gi")
	succeeded.Status.Phase = corev1.PodSucceeded
	failed := CreateTestPod("default", "failed", "worker", "4", "1Gi")
	failed.Status.Phase = corev1.PodFailed
	mirror := CreateTestPod("default", "mirror", "worker", "4", "1Gi")
	mirror.Annotations = map[string]string{"kubernetes.io/config.mirror": "mirror"}
	other := CreateTestPod("default", "other", "other-worker", "4", "1Gi")
	pods := []*corev1.Pod{running, pending, succeeded, failed, mirror, other}
	snapshots := make([]*corev1.Pod, len(pods))
	for i, pod := range pods {
		snapshots[i] = pod.DeepCopy()
	}
	sc := testNodeUtilizationCache(t, pods...)

	metrics, err := sc.calculateNodeUtilization("worker")
	require.NoError(t, err)
	assert.Equal(t, 2, metrics.PodCount)
	assert.InDelta(t, 1.0/64, metrics.CPUUtilization, 0.000001)
	assert.InDelta(t, float64(256<<20)/float64(metrics.MemoryCapacity.Value()), metrics.MemoryUtilization, 0.000001)
	assert.Equal(t, snapshots, pods, "metrics calculation must leave shared informer objects untouched")
}

func BenchmarkCalculateNodeUtilization(b *testing.B) {
	pods := make([]*corev1.Pod, 110)
	for i := range pods {
		pod := CreateTestPod("default", fmt.Sprintf("pod-%d", i), "worker", "250m", "128Mi")
		pod.Labels = map[string]string{"app": "worker"}
		pod.Annotations = map[string]string{"example.org/workload": "bench"}
		sidecar := pod.Spec.Containers[0].DeepCopy()
		sidecar.Name = "sidecar"
		pod.Spec.Containers = append(pod.Spec.Containers, *sidecar)
		pods[i] = pod
	}
	sc := testNodeUtilizationCache(b, pods...)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := sc.calculateNodeUtilization("worker"); err != nil {
			b.Fatal(err)
		}
	}
}
