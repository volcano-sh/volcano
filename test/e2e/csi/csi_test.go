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

package csi

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumerestrictions"
	"k8s.io/utils/ptr"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	e2eutil "volcano.sh/volcano/test/e2e/util"
)

const (
	// Installed by hack/install-csi-hostpath.sh with a limit of 1 volume per node.
	storageClass = "csi-hostpath-e2e"
	csiDriver    = "hostpath.e2e.volcano.sh"
	pluginPod    = "csi-hostpathplugin-0"

	lowPriority  = "csi-low-priority"
	highPriority = "csi-high-priority"

	// Reason reported by the NodeVolumeLimits predicate when a node has no attach slot left.
	maxVolumeCountExceeded = "exceed max volume count"
)

var _ = Describe("CSI volume scheduling", func() {
	var (
		ctx  *e2eutil.TestContext
		node string
	)

	BeforeEach(func() {
		pod, err := e2eutil.KubeClient.CoreV1().Pods("default").Get(context.TODO(), pluginPod, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "CSI hostpath driver is not installed")
		node = pod.Spec.NodeName
	})

	AfterEach(func() {
		e2eutil.CleanupTestContext(ctx)
	})

	It("schedules pods sharing one PVC on a node whose limit is one volume", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			PriorityClasses: map[string]int32{lowPriority: 10, highPriority: 100},
		})
		createPVC(ctx, "shared", corev1.ReadWriteOnce)

		var pods []*corev1.Pod
		for _, name := range []string{"shared-0", "shared-1", "shared-2"} {
			pods = append(pods, createPod(ctx, name, "shared", "", node, e2eutil.CPUResource("100m")))
		}
		for _, pod := range pods {
			Expect(e2eutil.WaitPodReady(ctx, pod)).To(Succeed(), "pod %s did not reach Running", pod.Name)
		}
	})

	It("keeps an RWOP contender unbound until the holder is deleted", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{})
		createPVC(ctx, "exclusive", corev1.ReadWriteOncePod)
		holder := createPod(ctx, "holder", "exclusive", "", node, e2eutil.CPUResource("100m"))
		Expect(e2eutil.WaitPodReady(ctx, holder)).To(Succeed())

		contender := createPod(ctx, "contender", "exclusive", "", node, e2eutil.CPUResource("100m"))
		Eventually(func() string { return scheduledMessage(ctx, contender.Name) }, e2eutil.OneMinute, time.Second).
			Should(ContainSubstring(volumerestrictions.ErrReasonReadWriteOncePodConflict))
		pods := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace)
		Consistently(func() string {
			current, err := pods.Get(context.TODO(), contender.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return current.Spec.NodeName
		}, 10*time.Second, time.Second).Should(BeEmpty())

		Expect(pods.Delete(context.TODO(), holder.Name, metav1.DeleteOptions{})).To(Succeed())
		Expect(e2eutil.WaitPodReady(ctx, contender)).To(Succeed())
		current, err := pods.Get(context.TODO(), contender.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(current.UID).To(Equal(contender.UID))
	})

	It("reclaims a CSI slot across queues", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues: []string{"csi-lender", "csi-borrower"},
			DeservedResource: map[string]corev1.ResourceList{
				"csi-lender":   e2eutil.CPUResource("200m"),
				"csi-borrower": e2eutil.CPUResource("100m"),
			},
			PriorityClasses: map[string]int32{lowPriority: 10, highPriority: 100},
		})
		restore := setCSINodeLimit(node, 2)
		defer restore()

		createPVC(ctx, "low-data-0", corev1.ReadWriteOnce)
		createPVC(ctx, "low-data-1", corev1.ReadWriteOnce)
		low0 := createPodWithQueue(ctx, "low-0", "low-data-0", lowPriority, node, e2eutil.CPUResource("100m"), "csi-lender")
		low1 := createPodWithQueue(ctx, "low-1", "low-data-1", lowPriority, node, e2eutil.CPUResource("100m"), "csi-lender")
		Expect(e2eutil.WaitPodReady(ctx, low0)).To(Succeed())
		Expect(e2eutil.WaitPodReady(ctx, low1)).To(Succeed())

		createPVC(ctx, "high-data", corev1.ReadWriteOnce)
		high := createPodWithQueue(ctx, "high", "high-data", highPriority, node, e2eutil.CPUResource("100m"), "csi-borrower")
		Expect(e2eutil.WaitPodReady(ctx, high)).To(Succeed(), "CSI queue reclaim did not make the target pod ready")
		Eventually(func() int {
			gone := 0
			for _, name := range []string{low0.Name, low1.Name} {
				if podPhase(ctx, name) == "" {
					gone++
				}
			}
			return gone
		}, time.Minute, time.Second).Should(Equal(1), "reclaim should evict one CSI holder")
	})

	It("keeps CSI-constrained victims eligible for DRF preemption", func() {
		drf := enableDRFPreemption()
		defer drf.UndoChanged()
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			PriorityClasses: map[string]int32{lowPriority: 10, highPriority: 100},
		})
		restore := setCSINodeLimit(node, 2)
		defer restore()

		_, err := ctx.Vcclient.SchedulingV1beta1().PodGroups(ctx.Namespace).Create(context.TODO(), &schedulingv1beta1.PodGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "drf-low-pg"},
			Spec: schedulingv1beta1.PodGroupSpec{
				MinMember:         1,
				Queue:             "default",
				PriorityClassName: lowPriority,
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		createPVC(ctx, "low-data-0", corev1.ReadWriteOnce)
		createPVC(ctx, "low-data-1", corev1.ReadWriteOnce)
		low0 := createPodWithAnnotations(ctx, "drf-low-0", "low-data-0", lowPriority, node, e2eutil.CPUResource("100m"), map[string]string{
			schedulingv1beta1.KubeGroupNameAnnotationKey: "drf-low-pg",
		})
		low1 := createPodWithAnnotations(ctx, "drf-low-1", "low-data-1", lowPriority, node, e2eutil.CPUResource("100m"), map[string]string{
			schedulingv1beta1.KubeGroupNameAnnotationKey: "drf-low-pg",
		})
		Expect(e2eutil.WaitPodReady(ctx, low0)).To(Succeed())
		Expect(e2eutil.WaitPodReady(ctx, low1)).To(Succeed())

		// Give drf-high more CPU than a single low pod so CPU-only DRF would reject
		// victims (ls > rs), while CSI accounting makes ls == rs (1/2) and permits eviction.
		createPVC(ctx, "high-data", corev1.ReadWriteOnce)
		high := createPod(ctx, "drf-high", "high-data", highPriority, node, e2eutil.CPUResource("300m"))
		Expect(e2eutil.WaitPodReady(ctx, high)).To(Succeed(), "DRF did not preempt the CSI-constrained victim")
		Eventually(func() int {
			gone := 0
			for _, name := range []string{low0.Name, low1.Name} {
				if podPhase(ctx, name) == "" {
					gone++
				}
			}
			return gone
		}, time.Minute, time.Second).Should(Equal(1), "DRF preemption should evict one CSI holder")
	})

	It("wakes a cached pod when the CSI limit is removed", func() {
		withoutPreempt := setActions(func(actions []string) []string {
			return remove(actions, "reclaim", "preempt")
		})
		defer withoutPreempt.UndoChanged()
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			PriorityClasses: map[string]int32{lowPriority: 10, highPriority: 100},
		})
		createPVC(ctx, "cached-low-data", corev1.ReadWriteOnce)
		low := createPod(ctx, "cached-low", "cached-low-data", lowPriority, node, e2eutil.CPUResource("100m"))
		Expect(e2eutil.WaitPodReady(ctx, low)).To(Succeed())

		createPVC(ctx, "cached-high-data", corev1.ReadWriteOnce)
		high := createPod(ctx, "cached-high", "cached-high-data", highPriority, node, e2eutil.CPUResource("100m"))
		Expect(e2eutil.WaitPodUnschedulable(ctx, ctx.Namespace, high.Name, time.Minute)).To(Succeed())

		restore := removeCSINodeLimit(node)
		defer restore()
		Expect(e2eutil.WaitPodReady(ctx, high)).To(Succeed(), "CSI limit update did not wake the cached pod")
	})

	DescribeTable("preempts a lower-priority pod only when preemption is enabled",
		func(preemptorReq corev1.ResourceList) {
			// Enqueue conflicts with preempt, so both phases run without it.
			withoutPreempt := setActions(func(actions []string) []string {
				return remove(actions, "enqueue", "preempt")
			})
			defer withoutPreempt.UndoChanged()

			ctx = e2eutil.InitTestContext(e2eutil.Options{
				PriorityClasses: map[string]int32{lowPriority: 10, highPriority: 100},
			})
			createPVC(ctx, "low-data", corev1.ReadWriteOnce)
			createPVC(ctx, "high-data", corev1.ReadWriteOnce)

			low := createPod(ctx, "low", "low-data", lowPriority, node, e2eutil.CPUResource("100m"))
			Expect(e2eutil.WaitPodReady(ctx, low)).To(Succeed())

			By("Without preemption, the high-priority pod stays Pending on the node's volume limit")
			high := createPod(ctx, "high", "high-data", highPriority, node, preemptorReq)
			Expect(e2eutil.WaitPodUnschedulable(ctx, ctx.Namespace, high.Name, e2eutil.OneMinute)).To(Succeed())
			Expect(scheduledMessage(ctx, high.Name)).To(ContainSubstring(maxVolumeCountExceeded))
			Consistently(func() corev1.PodPhase { return podPhase(ctx, low.Name) }, 10*time.Second, time.Second).
				Should(Equal(corev1.PodRunning), "the low-priority pod must not be evicted without preempt")

			By("With preemption, the high-priority pod evicts the low-priority one")
			Expect(withoutPreempt.UndoChanged()).To(Succeed())
			withPreempt := setActions(func(actions []string) []string {
				return remove(actions, "enqueue")
			})
			defer withPreempt.UndoChanged()

			Expect(e2eutil.WaitPodReady(ctx, high)).To(Succeed())
			Expect(e2eutil.WaitPodGone(ctx, low.Name, ctx.Namespace)).To(Succeed())
		},
		Entry("preemptor with a CPU request", e2eutil.CPUResource("100m")),
		// A pod whose only scheduling constraint is its PVC must still be able to preempt
		// a lower-priority pod that has CPU requests.
		Entry("preemptor with only a PVC", corev1.ResourceList{}),
	)
})

// setActions edits the scheduler's action list and returns the change so it can be undone.
func setActions(edit func([]string) []string) *e2eutil.ConfigMapCase {
	cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
	Expect(cmc.ChangeBy(func(data map[string]string) (bool, map[string]string) {
		return e2eutil.ModifySchedulerConfig(data, func(sc *e2eutil.SchedulerConfiguration) bool {
			actions := strings.Join(edit(strings.Split(sc.Actions, ", ")), ", ")
			if actions == sc.Actions {
				return false
			}
			sc.Actions = actions
			return true
		})
	})).To(Succeed())
	return cmc
}

// enableDRFPreemption removes enqueue (which conflicts with preempt) and places
// drf with enablePreemptable=true in tier 0 so Session.Preemptable intersects
// drf rather than short-circuiting after tier 0.
func enableDRFPreemption() *e2eutil.ConfigMapCase {
	cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
	Expect(cmc.ChangeBy(func(data map[string]string) (bool, map[string]string) {
		return e2eutil.ModifySchedulerConfig(data, func(sc *e2eutil.SchedulerConfiguration) bool {
			changed := false
			actions := strings.Join(remove(strings.Split(sc.Actions, ", "), "enqueue"), ", ")
			if actions != sc.Actions {
				sc.Actions = actions
				changed = true
			}
			enabled := true
			var drfOpt *e2eutil.PluginOption
			for i := range sc.Tiers {
				kept := sc.Tiers[i].Plugins[:0]
				for _, plugin := range sc.Tiers[i].Plugins {
					if plugin.Name == "drf" {
						p := plugin
						p.EnabledPreemptable = &enabled
						drfOpt = &p
						if i > 0 || plugin.EnabledPreemptable == nil || !*plugin.EnabledPreemptable {
							changed = true
						}
						if i == 0 {
							kept = append(kept, p)
						}
						continue
					}
					kept = append(kept, plugin)
				}
				sc.Tiers[i].Plugins = kept
			}
			if len(sc.Tiers) > 0 && !sc.Tiers[0].ContainsPlugin("drf") {
				if drfOpt == nil {
					drfOpt = &e2eutil.PluginOption{Name: "drf", EnabledPreemptable: &enabled}
				}
				sc.Tiers[0].Plugins = append(sc.Tiers[0].Plugins, *drfOpt)
				changed = true
			}
			return changed
		})
	})).To(Succeed())
	return cmc
}

func remove(actions []string, names ...string) []string {
	kept := make([]string, 0, len(actions))
	for _, a := range actions {
		drop := false
		for _, n := range names {
			drop = drop || strings.TrimSpace(a) == n
		}
		if !drop {
			kept = append(kept, a)
		}
	}
	return kept
}

func createPVC(ctx *e2eutil.TestContext, name string, mode corev1.PersistentVolumeAccessMode) {
	_, err := ctx.Kubeclient.CoreV1().PersistentVolumeClaims(ctx.Namespace).Create(context.TODO(), &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{mode},
			StorageClassName: ptr.To(storageClass),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create pvc %s", name)
}

// createPod creates a Volcano pod pinned to the driver's node that mounts claim. Volcano's
// podgroup controller creates its single-member PodGroup with the pod's priority class.
func createPod(ctx *e2eutil.TestContext, name, claim, priorityClass, node string, req corev1.ResourceList) *corev1.Pod {
	return createPodWithQueue(ctx, name, claim, priorityClass, node, req, "")
}

func createPodWithQueue(ctx *e2eutil.TestContext, name, claim, priorityClass, node string, req corev1.ResourceList, queue string) *corev1.Pod {
	annotations := map[string]string{}
	if queue != "" {
		annotations[schedulingv1beta1.QueueNameAnnotationKey] = queue
	}
	return createPodWithAnnotations(ctx, name, claim, priorityClass, node, req, annotations)
}

func createPodWithAnnotations(ctx *e2eutil.TestContext, name, claim, priorityClass, node string, req corev1.ResourceList, annotations map[string]string) *corev1.Pod {
	return e2eutil.CreatePod(ctx, e2eutil.PodSpec{
		Name:                          name,
		Req:                           req,
		SchedulerName:                 "volcano",
		PriorityClassName:             priorityClass,
		Annotations:                   annotations,
		NodeSelector:                  map[string]string{corev1.LabelHostname: node},
		TerminationGracePeriodSeconds: ptr.To(int64(0)),
		Volumes: []corev1.Volume{{
			Name: "data",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			},
		}},
	})
}

func setCSINodeLimit(node string, count int32) func() {
	csiNode, err := e2eutil.KubeClient.StorageV1().CSINodes().Get(context.TODO(), node, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	var originalAllocatable *storagev1.VolumeNodeResources
	updated := csiNode.DeepCopy()
	found := false
	for i := range updated.Spec.Drivers {
		if updated.Spec.Drivers[i].Name == csiDriver {
			if csiNode.Spec.Drivers[i].Allocatable != nil {
				originalAllocatable = csiNode.Spec.Drivers[i].Allocatable.DeepCopy()
			}
			updated.Spec.Drivers[i].Allocatable = &storagev1.VolumeNodeResources{Count: ptr.To(count)}
			found = true
		}
	}
	Expect(found).To(BeTrue(), "CSI hostpath driver is not registered on node %s", node)
	_, err = e2eutil.KubeClient.StorageV1().CSINodes().Update(context.TODO(), updated, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred())
	return func() {
		Eventually(func() error {
			current, getErr := e2eutil.KubeClient.StorageV1().CSINodes().Get(context.TODO(), node, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			for i := range current.Spec.Drivers {
				if current.Spec.Drivers[i].Name == csiDriver {
					if originalAllocatable == nil {
						current.Spec.Drivers[i].Allocatable = nil
					} else {
						current.Spec.Drivers[i].Allocatable = originalAllocatable.DeepCopy()
					}
				}
			}
			_, updateErr := e2eutil.KubeClient.StorageV1().CSINodes().Update(context.TODO(), current, metav1.UpdateOptions{})
			return updateErr
		}, 30*time.Second, time.Second).Should(Succeed())
	}
}

func removeCSINodeLimit(node string) func() {
	csiNode, err := e2eutil.KubeClient.StorageV1().CSINodes().Get(context.TODO(), node, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	updated := csiNode.DeepCopy()
	var originalAllocatable *storagev1.VolumeNodeResources
	found := false
	for i := range updated.Spec.Drivers {
		if updated.Spec.Drivers[i].Name == csiDriver {
			if updated.Spec.Drivers[i].Allocatable != nil {
				originalAllocatable = updated.Spec.Drivers[i].Allocatable.DeepCopy()
			}
			updated.Spec.Drivers[i].Allocatable = nil
			found = true
		}
	}
	Expect(found).To(BeTrue(), "CSI hostpath driver is not registered on node %s", node)
	_, err = e2eutil.KubeClient.StorageV1().CSINodes().Update(context.TODO(), updated, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred())
	return func() {
		Eventually(func() error {
			current, getErr := e2eutil.KubeClient.StorageV1().CSINodes().Get(context.TODO(), node, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			for i := range current.Spec.Drivers {
				if current.Spec.Drivers[i].Name == csiDriver {
					if originalAllocatable == nil {
						current.Spec.Drivers[i].Allocatable = nil
					} else {
						current.Spec.Drivers[i].Allocatable = originalAllocatable.DeepCopy()
					}
				}
			}
			_, updateErr := e2eutil.KubeClient.StorageV1().CSINodes().Update(context.TODO(), current, metav1.UpdateOptions{})
			return updateErr
		}, 30*time.Second, time.Second).Should(Succeed())
	}
}

func scheduledMessage(ctx *e2eutil.TestContext, name string) string {
	pod, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(context.TODO(), name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled {
			return cond.Message
		}
	}
	return ""
}

func podPhase(ctx *e2eutil.TestContext, name string) corev1.PodPhase {
	pod, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return pod.Status.Phase
}
