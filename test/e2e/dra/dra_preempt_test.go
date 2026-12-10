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

package dra

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	drautils "k8s.io/kubernetes/test/e2e/dra/utils"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	schedulerapi "volcano.sh/volcano/pkg/scheduler/api"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

const (
	// preemptDeviceClass is the DeviceClass bound to this suite's driver instance
	// via a CEL selector, isolated from the DRA quota suite's class.
	preemptDeviceClass = "gpu.preempt.example.com"

	preemptQueueName     = "dra-preempt-main"
	preemptOtherQueue    = "dra-preempt-other"
	draHighPriority      = "dra-high-priority"
	draLowPriority       = "dra-low-priority"
	draHighPriorityValue = 100
	draLowPriorityValue  = 10
)

// draPreemptJobSpec describes a single-task job referencing DRA claims.
type draPreemptJobSpec struct {
	name         string
	queue        string
	priority     string
	cpu          string
	replicas     int32
	podClaims    []v1.PodResourceClaim
	graceSeconds *int64
	// nodeName, when set, pins the pod to that node via required node affinity.
	nodeName string
}

var _ = Describe("DRA Preempt E2E Test", Serial, func() {
	f := k8sframework.NewDefaultFramework("dra-preempt")
	f.NamespacePodSecurityLevel = admissionapi.LevelPrivileged
	// One node with exactly one device: device scarcity is the only bottleneck in
	// every scenario below, so all CPU requests stay well within node capacity.
	nodes := drautils.NewNodes(f, 1, 1)
	driver := drautils.NewDriver(f, nodes, drautils.DriverResources(1))

	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		// Remove the enqueue action so under-resourced jobs reach the
		// preempt/reclaim actions instead of staying inqueue, following the
		// convention of schedulingaction/preempt.go.
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		err := cmc.ChangeBy(func(data map[string]string) (bool, map[string]string) {
			modifier := func(sc *e2eutil.SchedulerConfiguration) bool {
				newActions := strings.TrimPrefix(sc.Actions, "enqueue, ")
				if newActions == sc.Actions {
					return false
				}
				sc.Actions = newActions
				return true
			}
			return e2eutil.ModifySchedulerConfig(data, modifier)
		})
		Expect(err).NotTo(HaveOccurred())
		ensurePreemptDeviceClass(driver.Name)
	})

	AfterEach(func() {
		if cmc != nil {
			Expect(cmc.UndoChanged()).NotTo(HaveOccurred())
		}
	})

	It("preempts the low-priority job holding the only DRA device", func() {
		node := nodes.NodeNames[0]
		ctx := newDRAPreemptContext(1, "")
		defer e2eutil.CleanupTestContext(ctx)

		createPreemptClaim(ctx, "s1-victim-claim")
		victim := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s1-victim",
			queue:     preemptQueueName,
			priority:  draLowPriority,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s1-victim-claim")},
		})
		Expect(e2eutil.WaitTasksReady(ctx, victim, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s1-victim-claim")

		createPreemptClaim(ctx, "s1-preemptor-claim")
		preemptor := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s1-preemptor",
			queue:     preemptQueueName,
			priority:  draHighPriority,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s1-preemptor-claim")},
		})

		By("waiting for the preemptor to take over the device")
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s1-preemptor-claim")

		By("checking the evicted victim stays pending: the device is not oversold")
		Expect(e2eutil.WaitJobPending(ctx, victim)).NotTo(HaveOccurred())
	})

	It("keeps a shared claim allocated while a non-victim referrer holds it", func() {
		node := nodes.NodeNames[0]
		ctx := newDRAPreemptContext(1, "")
		defer e2eutil.CleanupTestContext(ctx)

		// The victim (same queue, lower priority) and the holder (a different
		// queue out of preempt's reach) share one claim.
		shared := createPreemptClaim(ctx, "s2-shared-claim")
		podClaim := claimReference("dra-claim", shared.Name)

		victim := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s2-victim",
			queue:     preemptQueueName,
			priority:  draLowPriority,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{podClaim},
		})
		Expect(e2eutil.WaitTasksReady(ctx, victim, 1)).NotTo(HaveOccurred())

		holder := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s2-holder",
			queue:     preemptOtherQueue,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{podClaim},
		})
		Expect(e2eutil.WaitTasksReady(ctx, holder, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, shared.Name)

		createPreemptClaim(ctx, "s2-preemptor-claim")
		preemptor := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s2-preemptor",
			queue:     preemptQueueName,
			priority:  draHighPriority,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s2-preemptor-claim")},
		})

		By("checking the preemptor cannot win: evicting the victim releases nothing")
		// The decisive assertion: the device stays allocated to the shared claim,
		// so the preemptor never schedules. If the reclaim logic wrongly released
		// the claim, the preemptor would go Ready and this wait would time out.
		Expect(e2eutil.WaitJobPending(ctx, preemptor)).NotTo(HaveOccurred())
		// Sanity check: both referrers keep running while the claim is intact.
		Expect(e2eutil.WaitTasksReady(ctx, victim, 1)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, holder, 1)).NotTo(HaveOccurred())
	})

	It("releases a shared claim once every referrer is chosen as victim", func() {
		node := nodes.NodeNames[0]
		ctx := newDRAPreemptContext(1, "")
		defer e2eutil.CleanupTestContext(ctx)

		// A gang job whose two tasks share one claim: both referrers are
		// low-priority tasks in the preemptor's queue. Both gang members must
		// land on the device node, otherwise the shared claim (allocated on one
		// node) could not run the other member.
		shared := createPreemptClaim(ctx, "s2b-shared-claim")
		podClaim := claimReference("dra-claim", shared.Name)
		gang := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name:  "s2b-gang",
			Queue: preemptQueueName,
			Pri:   draLowPriority,
			Min:   2,
			Tasks: []e2eutil.TaskSpec{{
				Img:    e2eutil.DefaultNginxImage,
				Req:    e2eutil.CPU1Mem1,
				Min:    2,
				Rep:    2,
				Labels: map[string]string{schedulingv1beta1.PodPreemptable: "true"},
				ResourceClaims: []v1.PodResourceClaim{
					podClaim,
				},
				Affinity: pinToNodeAffinity(node),
			}},
		})
		Expect(e2eutil.WaitTasksReady(ctx, gang, 2)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, shared.Name)

		createPreemptClaim(ctx, "s2b-preemptor-claim")
		preemptor := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s2b-preemptor",
			queue:     preemptQueueName,
			priority:  draHighPriority,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s2b-preemptor-claim")},
		})

		By("waiting for the preemptor to run after both referrers are evicted")
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s2b-preemptor-claim")

		By("checking the gang members stay pending on the exhausted device")
		Expect(e2eutil.WaitJobPending(ctx, gang)).NotTo(HaveOccurred())
	})

	It("reclaims the DRA device for a queue taking over its deserved share", func() {
		node := nodes.NodeNames[0]
		ctx := newDRAPreemptContext(2, node)
		defer e2eutil.CleanupTestContext(ctx)

		// The placeholder keeps the DRA device node as the only node with 2 CPU
		// free and occupies all other nodes, while the node affinity keeps the
		// jobs from scattering anywhere else. q1's job fills all CPU (one task
		// holding the DRA device, one plain task), so the incoming
		// higher-priority job in q2 must reclaim exactly the device-holding
		// victim — a plain-CPU victim leaves the device allocated and must be
		// rejected by the reclaim action's DRA check.
		createPreemptClaim(ctx, "s3-reclaimed-claim")
		reclaimed := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name:  "s3-reclaimed",
			Queue: preemptQueueName,
			Pri:   draLowPriority,
			Min:   1,
			Tasks: []e2eutil.TaskSpec{
				{
					Img:    e2eutil.DefaultNginxImage,
					Req:    e2eutil.CPU1Mem1,
					Min:    1,
					Rep:    1,
					Labels: map[string]string{schedulingv1beta1.PodPreemptable: "true"},
					ResourceClaims: []v1.PodResourceClaim{
						claimReference("dra-claim", "s3-reclaimed-claim"),
					},
					Affinity: pinToNodeAffinity(node),
				},
				{
					Img:      e2eutil.DefaultNginxImage,
					Req:      e2eutil.CPU1Mem1,
					Min:      1,
					Rep:      1,
					Labels:   map[string]string{schedulingv1beta1.PodPreemptable: "true"},
					Affinity: pinToNodeAffinity(node),
				},
			},
		})
		Expect(e2eutil.WaitTasksReady(ctx, reclaimed, 2)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s3-reclaimed-claim")

		createPreemptClaim(ctx, "s3-reclaiming-claim")
		reclaiming := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s3-reclaiming",
			queue:     preemptOtherQueue,
			priority:  draHighPriority,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s3-reclaiming-claim")},
		})

		By("waiting for the reclaiming job to take the device")
		Expect(e2eutil.WaitTasksReady(ctx, reclaiming, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s3-reclaiming-claim")
	})

	It("reserves the preemptor's pre-allocated device during the victim's graceful exit", func() {
		node := nodes.NodeNames[0]
		ctx := newDRAPreemptContext(2, node)
		defer e2eutil.CleanupTestContext(ctx)

		// The placeholder keeps the DRA device node as the only node with 2 CPU
		// free and occupies all other nodes; node affinity keeps the jobs there.
		// The victim fills all CPU, so the preemptor must wait in the pipeline
		// state (not bind) while the victim terminates gracefully — exactly the
		// window where the preemptor's pre-allocated device must be reserved for
		// it.
		graceSeconds := int64(30)
		createPreemptClaim(ctx, "s4-victim-claim")
		victim := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:         "s4-victim",
			queue:        preemptQueueName,
			priority:     draLowPriority,
			cpu:          "1500m",
			replicas:     1,
			graceSeconds: &graceSeconds,
			nodeName:     node,
			podClaims:    []v1.PodResourceClaim{claimReference("dra-claim", "s4-victim-claim")},
		})
		Expect(e2eutil.WaitTasksReady(ctx, victim, 1)).NotTo(HaveOccurred())

		createPreemptClaim(ctx, "s4-preemptor-claim")
		preemptor := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s4-preemptor",
			queue:     preemptQueueName,
			priority:  draHighPriority,
			cpu:       "1500m",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s4-preemptor-claim")},
		})

		By("waiting for the victim to enter its graceful exit window")
		gracefulVictimEnteredWindow(ctx, victim)

		By("submitting a third job competing for the same device inside the window")
		createPreemptClaim(ctx, "s4-bystander-claim")
		bystander := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s4-bystander",
			queue:     preemptOtherQueue,
			priority:  draLowPriority,
			cpu:       "100m",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s4-bystander-claim")},
		})

		By("checking the bystander cannot steal the device reserved by the preemptor")
		Expect(e2eutil.WaitJobPending(ctx, bystander)).NotTo(HaveOccurred())

		By("checking the preemptor eventually binds the reserved device")
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s4-preemptor-claim")
	})

	It("reschedules a pending job onto the node once the DRA device is released", func() {
		node := nodes.NodeNames[0]
		ctx := newDRAPreemptContext(1, "")
		defer e2eutil.CleanupTestContext(ctx)

		createPreemptClaim(ctx, "s5-owner-claim")
		owner := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s5-owner",
			queue:     preemptQueueName,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s5-owner-claim")},
		})
		Expect(e2eutil.WaitTasksReady(ctx, owner, 1)).NotTo(HaveOccurred())

		createPreemptClaim(ctx, "s5-waiter-claim")
		waiter := createDRAPreemptJob(ctx, draPreemptJobSpec{
			name:      "s5-waiter",
			queue:     preemptQueueName,
			cpu:       "1",
			replicas:  1,
			nodeName:  node,
			podClaims: []v1.PodResourceClaim{claimReference("dra-claim", "s5-waiter-claim")},
		})
		By("waiting for the waiter to be reported unschedulable on the occupied node")
		waitJobUnschedulable(ctx, waiter)

		By("releasing the device and waiting for the waiter to schedule")
		e2eutil.DeleteJob(ctx, owner)
		Expect(e2eutil.WaitJobCleanedUp(ctx, owner)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, waiter, 1)).NotTo(HaveOccurred())
		waitClaimAllocated(ctx, "s5-waiter-claim")
	})
})

// newDRAPreemptContext builds the test context: two queues (one for preemptable
// jobs and preemptors, one for holders out of preempt's reach) and the two
// priority classes. pinNode, when non-empty, occupies that node (the DRA device
// node) leaving only cpu resources free, so S3/S4 can exercise reclaim and
// pipeline on a resource-scarce node.
func newDRAPreemptContext(cpu int64, pinNode string) *e2eutil.TestContext {
	ctx := e2eutil.InitTestContext(e2eutil.Options{
		Queues: []string{preemptQueueName, preemptOtherQueue},
		PriorityClasses: map[string]int32{
			draHighPriority: draHighPriorityValue,
			draLowPriority:  draLowPriorityValue,
		},
	})
	if pinNode != "" {
		reserve := e2eutil.CPU1Mem1
		if cpu == 2 {
			reserve = e2eutil.CPU2Mem2
		}
		occupyNodeLeaving(ctx, pinNode, reserve)
	}
	return ctx
}

// occupyNodeLeaving starts a placeholder pod on nodeName, pinning it via
// spec.nodeName so it bypasses the scheduler, that consumes all of the node's
// free resources except reserve. It waits until the pod runs so the scheduler's
// node accounting reflects the occupation before the caller creates jobs.
func occupyNodeLeaving(ctx *e2eutil.TestContext, nodeName string, reserve v1.ResourceList) {
	node, err := ctx.Kubeclient.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to get node %s", nodeName)

	used := schedulerapi.EmptyResource()
	pods, err := ctx.Kubeclient.CoreV1().Pods(metav1.NamespaceAll).List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to list pods")

	for _, pod := range pods.Items {
		if pod.Spec.NodeName != nodeName || pod.DeletionTimestamp != nil {
			continue
		}
		if pod.Status.Phase == v1.PodSucceeded || pod.Status.Phase == v1.PodFailed {
			continue
		}
		for _, c := range pod.Spec.Containers {
			used.Add(schedulerapi.NewResource(c.Resources.Requests))
		}
	}

	free := schedulerapi.NewResource(node.Status.Allocatable)
	free.Sub(used)
	padCPU := free.MilliCPU - float64(reserve.Cpu().MilliValue())
	padMemory := free.Memory - float64(reserve.Memory().Value())
	Expect(padCPU > 0 && padMemory > 0).To(BeTrue(),
		"node %s has no free resources to leave %v (free cpu=%vm, memory=%v)",
		nodeName, reserve, free.MilliCPU, free.Memory)

	requests := v1.ResourceList{
		v1.ResourceCPU:    *resource.NewMilliQuantity(int64(padCPU), resource.BinarySI),
		v1.ResourceMemory: *resource.NewQuantity(int64(padMemory), resource.BinarySI),
	}
	padPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dra-preempt-pad",
			Namespace: ctx.Namespace,
		},
		Spec: v1.PodSpec{
			NodeName: nodeName,
			Containers: []v1.Container{{
				Name:  "pad",
				Image: e2eutil.DefaultNginxImage,
				Resources: v1.ResourceRequirements{
					Requests: requests,
					Limits:   requests,
				},
			}},
		},
	}
	_, err = ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Create(context.TODO(), padPod, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create placeholder pod on node %s", nodeName)

	err = wait.PollUntilContextTimeout(context.TODO(), 100*time.Millisecond, e2eutil.TwoMinute, true,
		func(pollCtx context.Context) (bool, error) {
			pod, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(pollCtx, padPod.Name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			return pod.Status.Phase == v1.PodRunning, nil
		})
	Expect(err).NotTo(HaveOccurred(), "placeholder pod on node %s did not become running", nodeName)
}

// pinToNodeAffinity restricts the pod to the given node. Tests rely on the DRA
// driver publishing devices on exactly one node, so jobs must never be placed
// elsewhere (the device claims would be unschedulable there).
func pinToNodeAffinity(nodeName string) *v1.Affinity {
	return &v1.Affinity{
		NodeAffinity: &v1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
				NodeSelectorTerms: []v1.NodeSelectorTerm{{
					MatchExpressions: []v1.NodeSelectorRequirement{{
						Key:      "kubernetes.io/hostname",
						Operator: v1.NodeSelectorOpIn,
						Values:   []string{nodeName},
					}},
				}},
			},
		},
	}
}

func claimReference(podClaimName, claimName string) v1.PodResourceClaim {
	return v1.PodResourceClaim{
		Name:              podClaimName,
		ResourceClaimName: &claimName,
	}
}

// createPreemptClaim creates an exclusive-device claim against this suite's
// DeviceClass, reusing the quota suite's claim builder.
func createPreemptClaim(ctx *e2eutil.TestContext, name string) *resourcev1.ResourceClaim {
	return createResourceClaim(ctx, name, draClaimSpec{
		deviceClass: preemptDeviceClass,
		count:       1,
	})
}

// createDRAPreemptJob creates a single-task-type job whose every replica mounts
// the same pod claims.
func createDRAPreemptJob(ctx *e2eutil.TestContext, spec draPreemptJobSpec) *batchv1alpha1.Job {
	queue := spec.queue
	if queue == "" {
		queue = preemptQueueName
	}
	if spec.replicas <= 0 {
		spec.replicas = 1
	}
	task := e2eutil.TaskSpec{
		Img:    e2eutil.DefaultNginxImage,
		Req:    v1.ResourceList{v1.ResourceCPU: resource.MustParse(spec.cpu), v1.ResourceMemory: resource.MustParse("1Gi")},
		Min:    spec.replicas,
		Rep:    spec.replicas,
		Labels: map[string]string{schedulingv1beta1.PodPreemptable: "true"},
	}
	if spec.nodeName != "" {
		task.Affinity = pinToNodeAffinity(spec.nodeName)
	}
	if len(spec.podClaims) > 0 {
		task.ResourceClaims = spec.podClaims
	}
	if spec.graceSeconds != nil {
		task.DefaultGracefulPeriod = spec.graceSeconds
	}
	return e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
		Name:  spec.name,
		Queue: queue,
		Pri:   spec.priority,
		Min:   spec.replicas,
		Tasks: []e2eutil.TaskSpec{task},
	})
}

// waitClaimAllocated polls until the claim's allocation is persisted by the
// scheduler's PreBind, i.e. the device is concretely bound to this claim.
func waitClaimAllocated(ctx *e2eutil.TestContext, claimName string) {
	err := e2eutil.WaitQueueStatus(func() (bool, error) {
		claim, err := ctx.Kubeclient.ResourceV1().ResourceClaims(ctx.Namespace).Get(context.TODO(), claimName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return claim.Status.Allocation != nil, nil
	})
	Expect(err).NotTo(HaveOccurred(), "claim %s was not allocated", claimName)
}

// waitJobUnschedulable waits until the job's PodGroup reports the
// Unschedulable condition, proving the scheduler attempted and failed to place
// the job (the DRA-failed node got marked UnschedulableAndUnresolvable).
func waitJobUnschedulable(ctx *e2eutil.TestContext, job *batchv1alpha1.Job) {
	var lastPhase schedulingv1beta1.PodGroupPhase
	var lastConditions []schedulingv1beta1.PodGroupCondition
	err := e2eutil.WaitQueueStatus(func() (bool, error) {
		pg, err := ctx.Vcclient.SchedulingV1beta1().PodGroups(ctx.Namespace).Get(context.TODO(), job.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			// The volcano job controller creates the PodGroup asynchronously; treat
			// it as "not ready yet" instead of aborting the poll.
			return false, nil
		}
		if err != nil {
			return false, err
		}
		lastPhase, lastConditions = pg.Status.Phase, pg.Status.Conditions
		for _, cond := range pg.Status.Conditions {
			if cond.Type == schedulingv1beta1.PodGroupUnschedulableType && cond.Status == v1.ConditionTrue {
				return true, nil
			}
		}
		return false, nil
	})
	Expect(err).NotTo(HaveOccurred(), "job %s did not report PodGroup Unschedulable (phase=%s, conditions=%+v)",
		job.Name, lastPhase, lastConditions)
}

// gracefulVictimEnteredWindow waits until the victim job's pod is terminating:
// from here on its graceful period is the window in which the preemptor sits
// pipelined with pre-allocated devices.
func gracefulVictimEnteredWindow(ctx *e2eutil.TestContext, victim *batchv1alpha1.Job) {
	err := e2eutil.WaitQueueStatus(func() (bool, error) {
		pods, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).List(context.TODO(), metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s", batchv1alpha1.JobNameKey, victim.Name),
		})
		if err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil {
				return true, nil
			}
		}
		return false, nil
	})
	Expect(err).NotTo(HaveOccurred(), "victim pod of job %s never entered the graceful exit window", victim.Name)
}

// ensurePreemptDeviceClass creates the DeviceClass selecting this suite's
// driver, mirroring ensureQuotaDeviceClass.
func ensurePreemptDeviceClass(driverName string) {
	class := &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: preemptDeviceClass,
		},
		Spec: resourcev1.DeviceClassSpec{
			Selectors: []resourcev1.DeviceSelector{{
				CEL: &resourcev1.CELDeviceSelector{
					Expression: fmt.Sprintf(`device.driver == %q`, driverName),
				},
			}},
		},
	}

	_, err := e2eutil.KubeClient.ResourceV1().DeviceClasses().Create(context.TODO(), class, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred(), "failed to create DeviceClass %s", preemptDeviceClass)
	}

	DeferCleanup(func() {
		err := e2eutil.KubeClient.ResourceV1().DeviceClasses().Delete(context.TODO(), preemptDeviceClass, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred(), "failed to delete DeviceClass %s", preemptDeviceClass)
		}
	})
}
