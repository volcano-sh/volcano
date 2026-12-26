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

package hypernode

import (
	"context"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

const subJobCacheDecisionMetric = "volcano_subjob_placement_cache_decisions_total"

var _ = Describe("SubJob placement cache", Label("subjob-placement-cache"), func() {
	var testCtx *e2eutil.TestContext

	BeforeEach(func() {
		// This profile supplies the scalar NPU capacity used by these tests.
		if os.Getenv("HYPERNODE_E2E_PROFILE") != "subjob-cache" {
			Skip("requires the dedicated cache-enabled scheduler profile")
		}
		testCtx = e2eutil.InitTestContext(e2eutil.Options{NodesNumLimit: 8})
		setupSubJobCacheTopology(testCtx)
	})

	AfterEach(func() {
		if testCtx != nil {
			e2eutil.CleanupTestContext(testCtx)
			testCtx = nil
		}
	})

	It("reuses a placement class across controller-created partitions", func() {
		buildBefore := subJobCacheDecisionValue(testCtx, "build", "class")
		hitBefore := subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")

		job := e2eutil.CreateJob(testCtx, subJobCacheJobSpec("cache-fit", 8, 4, nil))
		Expect(e2eutil.WaitJobReady(testCtx, job)).To(Succeed())
		expectSubJobCacheTopology(testCtx, job, 4, 2)

		expectSubJobCacheDecisionIncrease(testCtx, "build", "class", buildBefore)
		expectSubJobCacheDecisionIncrease(testCtx, "hit", "winner_succeeded", hitBefore)
	})

	It("uses the original path for Pod anti-affinity", func() {
		bypassBefore := subJobCacheDecisionValue(testCtx, "bypass", "pod_anti_affinity")
		hitBefore := subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")
		affinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
				Weight: 1,
				PodAffinityTerm: corev1.PodAffinityTerm{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"cache-e2e": "worker"}},
					TopologyKey:   corev1.LabelHostname,
				},
			}},
		}}

		job := e2eutil.CreateJob(testCtx, subJobCacheJobSpec("cache-bypass", 4, 2, affinity))
		Expect(e2eutil.WaitJobReady(testCtx, job)).To(Succeed())
		expectSubJobCacheTopology(testCtx, job, 2, 2)
		expectSubJobCacheDecisionIncrease(testCtx, "bypass", "pod_anti_affinity", bypassBefore)
		Expect(subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")).To(Equal(hitBefore))
	})

	It("reuses a placement class with fragmented scalar NPU capacity", func() {
		for i := 0; i < 8; i++ {
			node, err := testCtx.Kubeclient.CoreV1().Nodes().Get(context.TODO(), fmt.Sprintf("kwok-node-%d", i), metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			capacity, present := node.Status.Allocatable[corev1.ResourceName("example.com/npu")]
			Expect(present).To(BeTrue(), "node %s must expose the scalar NPU resource", node.Name)
			Expect(capacity.Cmp(resource.MustParse("8"))).To(Equal(0))
			createSubJobCacheFragmentPod(testCtx, i)
		}
		buildBefore := subJobCacheDecisionValue(testCtx, "build", "class")
		hitBefore := subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")
		requests := corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi"),
			corev1.ResourceName("example.com/npu"): resource.MustParse("2"),
		}
		spec := subJobCacheJobSpecWithResources("cache-fragmented", 16, 4, 4, requests, nil)
		spec.Tasks[0].Limit = requests
		job := e2eutil.CreateJob(testCtx, spec)
		Expect(e2eutil.WaitJobReady(testCtx, job)).To(Succeed())
		pods := expectSubJobCacheTopology(testCtx, job, 4, 4)
		byNode := make(map[string]int)
		for _, pod := range pods {
			byNode[pod.Spec.NodeName]++
		}
		Expect(byNode).To(HaveLen(8), "the four preoccupied NPU cards leave room for two training Pods per node")
		for _, count := range byNode {
			Expect(count).To(Equal(2))
		}
		expectSubJobCacheDecisionIncrease(testCtx, "build", "class", buildBefore)
		expectSubJobCacheDecisionIncrease(testCtx, "hit", "winner_succeeded", hitBefore)
	})

	It("uses the original path for an explicit Pod topology spread constraint", func() {
		bypassBefore := subJobCacheDecisionValue(testCtx, "bypass", "topology_spread")
		hitBefore := subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")
		spec := subJobCacheJobSpec("cache-spread-bypass", 4, 2, nil)
		spec.Tasks[0].TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
			MaxSkew: 1, TopologyKey: corev1.LabelHostname,
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"cache-e2e": "worker"}},
		}}
		job := e2eutil.CreateJob(testCtx, spec)
		Expect(e2eutil.WaitJobReady(testCtx, job)).To(Succeed())
		expectSubJobCacheTopology(testCtx, job, 2, 2)
		expectSubJobCacheDecisionIncrease(testCtx, "bypass", "topology_spread", bypassBefore)
		Expect(subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")).To(Equal(hitBefore))
	})
})

func createSubJobCacheFragmentPod(testCtx *e2eutil.TestContext, nodeIndex int) {
	requests := corev1.ResourceList{
		corev1.ResourceCPU:                     resource.MustParse("1"),
		corev1.ResourceName("example.com/npu"): resource.MustParse("4"),
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cache-fragment-%d", nodeIndex), Namespace: testCtx.Namespace},
		Spec: corev1.PodSpec{
			NodeName: fmt.Sprintf("kwok-node-%d", nodeIndex),
			Containers: []corev1.Container{{
				Name: "hold", Image: e2eutil.DefaultBusyBoxImage, Command: []string{"sleep", "3600"},
				Resources: corev1.ResourceRequirements{Requests: requests, Limits: requests},
			}},
			Tolerations: []corev1.Toleration{{
				Key: "kwok.x-k8s.io/node", Operator: corev1.TolerationOpEqual,
				Value: "fake", Effect: corev1.TaintEffectNoSchedule,
			}},
		},
	}
	_, err := testCtx.Kubeclient.CoreV1().Pods(testCtx.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() corev1.PodPhase {
		current, err := testCtx.Kubeclient.CoreV1().Pods(testCtx.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		return current.Status.Phase
	}, 2*time.Minute, 500*time.Millisecond).Should(Equal(corev1.PodRunning))
}

func setupSubJobCacheTopology(testCtx *e2eutil.TestContext) {
	// Four two-node racks, two spines, and one root mirror the production
	// hierarchy while keeping the pull-request E2E suite small.
	type domain struct {
		name     string
		tier     int
		members  []string
		memberTy topologyv1alpha1.MemberType
	}
	domains := []domain{
		{name: "cache-rack-0", tier: 1, members: []string{"kwok-node-0", "kwok-node-1"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-rack-1", tier: 1, members: []string{"kwok-node-2", "kwok-node-3"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-rack-2", tier: 1, members: []string{"kwok-node-4", "kwok-node-5"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-rack-3", tier: 1, members: []string{"kwok-node-6", "kwok-node-7"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-spine-0", tier: 2, members: []string{"cache-rack-0", "cache-rack-1"}, memberTy: topologyv1alpha1.MemberTypeHyperNode},
		{name: "cache-spine-1", tier: 2, members: []string{"cache-rack-2", "cache-rack-3"}, memberTy: topologyv1alpha1.MemberTypeHyperNode},
		{name: "cache-root", tier: 3, members: []string{"cache-spine-0", "cache-spine-1"}, memberTy: topologyv1alpha1.MemberTypeHyperNode},
	}
	for _, d := range domains {
		members := make([]topologyv1alpha1.MemberSpec, 0, len(d.members))
		for _, name := range d.members {
			members = append(members, topologyv1alpha1.MemberSpec{
				Type: d.memberTy,
				Selector: topologyv1alpha1.MemberSelector{
					ExactMatch: &topologyv1alpha1.ExactMatch{Name: name},
				},
			})
		}
		Expect(e2eutil.SetupHyperNode(testCtx, &topologyv1alpha1.HyperNode{
			ObjectMeta: metav1.ObjectMeta{Name: d.name},
			Spec:       topologyv1alpha1.HyperNodeSpec{Tier: d.tier, Members: members},
		})).To(Succeed())
	}
}

func subJobCacheJobSpec(name string, replicas, partitions int32, affinity *corev1.Affinity) *e2eutil.JobSpec {
	return subJobCacheJobSpecWithResources(name, replicas, partitions, 2, corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("7"), corev1.ResourceMemory: resource.MustParse("1Gi"),
	}, affinity)
}

func subJobCacheJobSpecWithResources(name string, replicas, partitions, partitionSize int32, requests corev1.ResourceList, affinity *corev1.Affinity) *e2eutil.JobSpec {
	return &e2eutil.JobSpec{
		Name: name,
		Min:  replicas,
		NetworkTopology: &batchv1alpha1.NetworkTopologySpec{
			Mode:               batchv1alpha1.HardNetworkTopologyMode,
			HighestTierAllowed: ptr.To(3),
		},
		Tasks: []e2eutil.TaskSpec{{
			Name:     "worker",
			Img:      e2eutil.DefaultBusyBoxImage,
			Command:  "sleep 300",
			Rep:      replicas,
			Min:      replicas,
			Req:      requests,
			Labels:   map[string]string{"cache-e2e": "worker"},
			Affinity: affinity,
			Tolerations: []corev1.Toleration{{
				Key: "kwok.x-k8s.io/node", Operator: corev1.TolerationOpEqual,
				Value: "fake", Effect: corev1.TaintEffectNoSchedule,
			}},
			PartitionPolicy: &batchv1alpha1.PartitionPolicySpec{
				TotalPartitions: partitions,
				PartitionSize:   partitionSize,
				MinPartitions:   partitions,
				NetworkTopology: &batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				},
			},
		}},
	}
}

func expectSubJobCacheTopology(testCtx *e2eutil.TestContext, job *batchv1alpha1.Job, partitions, partitionSize int) []*corev1.Pod {
	pods := e2eutil.GetTasksOfJob(testCtx, job)
	Expect(pods).To(HaveLen(partitions * partitionSize))
	byPartition := make(map[string][]*corev1.Pod, partitions)
	for _, pod := range pods {
		Expect(pod.Spec.NodeName).NotTo(BeEmpty())
		partition := pod.Labels[batchv1alpha1.TaskPartitionID]
		Expect(partition).NotTo(BeEmpty())
		byPartition[partition] = append(byPartition[partition], pod)
	}
	Expect(byPartition).To(HaveLen(partitions))
	for partition, group := range byPartition {
		Expect(group).To(HaveLen(partitionSize), "partition %s", partition)
		firstSpine := subJobCacheSpineForNode(group[0].Spec.NodeName)
		Expect(firstSpine).NotTo(BeEmpty(), "partition %s", partition)
		for _, pod := range group[1:] {
			Expect(subJobCacheSpineForNode(pod.Spec.NodeName)).To(Equal(firstSpine), "partition %s", partition)
		}
	}
	return pods
}

func subJobCacheSpineForNode(node string) string {
	for i := 0; i < 8; i++ {
		if node == fmt.Sprintf("kwok-node-%d", i) {
			if i < 4 {
				return "cache-spine-0"
			}
			return "cache-spine-1"
		}
	}
	return ""
}

func subJobCacheDecisionValue(testCtx *e2eutil.TestContext, result, reason string) float64 {
	value, err := e2eutil.SchedulerCounterValue(context.TODO(), testCtx.Kubeclient,
		subJobCacheDecisionMetric, map[string]string{"result": result, "reason": reason})
	Expect(err).NotTo(HaveOccurred())
	return value
}

func expectSubJobCacheDecisionIncrease(testCtx *e2eutil.TestContext, result, reason string, baseline float64) {
	Expect(e2eutil.WaitSchedulerCounterIncrease(context.TODO(), testCtx.Kubeclient,
		subJobCacheDecisionMetric, map[string]string{"result": result, "reason": reason},
		baseline, 2*time.Minute)).To(Succeed())
}
