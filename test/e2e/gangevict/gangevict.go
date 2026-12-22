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

package gangevict

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"

	e2eutil "volcano.sh/volcano/test/e2e/util"
)

// Differences from legacy preempt/reclaim e2e tests:
//
//   - Both gangpreempt and gangreclaim tests use the capacity plugin
//     (not proportion) with DeservedResource set on every test queue so
//     that capacity's PreemptiveFn can approve preemption attempts.
//   - The enqueue action is removed; allocate's fallback auto-transitions
//     PodGroups to Inqueue.
//   - Legacy preempt and reclaim are replaced with gangpreempt and
//     gangreclaim respectively -- no mixed legacy/gang actions.
//   - The capacity plugin is placed in tier 1 alongside priority, gang,
//     and conformance so that its UnifiedEvictableFn participates in the
//     same intersection (tier-walking stops at the first tier that
//     produces a non-nil result).
//   - Negative tests use a 60s poll timeout instead of the default
//     5-minute WaitTasksReady timeout, since preemption/reclaim decisions
//     happen within a few scheduler cycles.

// gangEvictConfig is a complete scheduler configuration shared by both
// gangpreempt and gangreclaim test suites. It uses only gang-aware
// actions (gangpreempt, gangreclaim) with the capacity plugin (flat, no
// hierarchy) in tier 1.
const gangEvictConfig = `actions: "allocate, backfill, gangreclaim, gangpreempt"
tiers:
- plugins:
  - name: priority
  - name: gang
    enablePreemptable: false
  - name: conformance
  - name: sla
  - name: capacity
    enableHierarchy: false
- plugins:
  - name: overcommit
  - name: drf
    enablePreemptable: false
  - name: predicates
    arguments:
      predicate.DynamicResourceAllocationEnable: true
  - name: nodeorder
  - name: binpack
  - name: network-topology-aware
`

const gangEvictPriorityFirstConfig = gangEvictConfig + `configurations:
- name: gangpreempt
  arguments:
    victimOrderPolicy: priority-first
- name: gangreclaim
  arguments:
    victimOrderPolicy: priority-first
`

// applySchedulerConfig returns a ChangeBy-compatible function that
// replaces the scheduler ConfigMap with the given YAML config.
func applySchedulerConfig(config string) func(map[string]string) (bool, map[string]string) {
	return func(data map[string]string) (bool, map[string]string) {
		const key = "volcano-scheduler-ci.conf"
		old := data[key]
		data[key] = config
		return true, map[string]string{key: old}
	}
}

func createGangJob(ctx *e2eutil.TestContext, name, queue, pri string, req v1.ResourceList, rep, minAvail int32, preemptable bool) *batchv1alpha1.Job {
	labels := map[string]string{}
	if preemptable {
		labels[schedulingv1beta1.PodPreemptable] = "true"
	}
	spec := &e2eutil.JobSpec{
		Name:  name,
		Queue: queue,
		Pri:   pri,
		Min:   minAvail,
		Tasks: []e2eutil.TaskSpec{
			{
				Img:    e2eutil.DefaultNginxImage,
				Req:    req,
				Min:    rep,
				Rep:    rep,
				Labels: labels,
			},
		},
	}
	return e2eutil.CreateJob(ctx, spec)
}

// verifyZeroVictimReuse exercises the same resource-reuse scenario within a
// queue (preempt) or across queues (reclaim). Hold victims in Terminating so
// both requesters must wait for releasing resources rather than fresh Idle.
func verifyZeroVictimReuse(ctx *e2eutil.TestContext, prefix, victimQueue, targetQueue, victimPriority, targetPriority string) {
	var victims []*batchv1alpha1.Job
	originalPods := make(map[string][]v1.Pod)
	originalUIDs := sets.New[string]()
	for _, suffix := range []string{"a", "b"} {
		victim := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: prefix + "-victim-" + suffix, Queue: victimQueue, Pri: victimPriority, Min: 2,
			Tasks: []e2eutil.TaskSpec{{
				Img: e2eutil.DefaultNginxImage, Req: e2eutil.CPU1Mem1, Min: 2, Rep: 2,
				Labels: map[string]string{schedulingv1beta1.PodPreemptable: "true"},
				// Ignore SIGTERM to keep a real releasing-resource window until
				// kubelet enforces the grace period; a grace period alone does not
				// stop nginx from exiting immediately on SIGTERM.
				Command:               "trap '' TERM; while true; do sleep 1; done",
				DefaultGracefulPeriod: ptr.To(int64(60)),
			}},
		})
		Expect(e2eutil.WaitTasksReady(ctx, victim, 2)).To(Succeed())
		pods, err := ctx.Kubeclient.CoreV1().Pods(victim.Namespace).List(context.TODO(), metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		for _, pod := range pods.Items {
			if metav1.IsControlledBy(&pod, victim) {
				Expect(pod.DeletionTimestamp).To(BeNil())
				Expect(pod.Status.Phase).To(Equal(v1.PodRunning))
				originalPods[victim.Name] = append(originalPods[victim.Name], pod)
				originalUIDs.Insert(string(pod.UID))
			}
		}
		Expect(originalPods[victim.Name]).To(HaveLen(2))
		victims = append(victims, victim)
	}

	By("Submitting two smaller requesters concurrently while the cluster is full")
	requesters := make([]*batchv1alpha1.Job, 2)
	var submitted sync.WaitGroup
	for i := range requesters {
		submitted.Add(1)
		go func(i int) {
			defer submitted.Done()
			defer GinkgoRecover()
			requesters[i] = createGangJob(ctx, fmt.Sprintf("%s-requester-%d", prefix, i), targetQueue, targetPriority, e2eutil.CPU1Mem1, 1, 1, false)
		}(i)
	}
	submitted.Wait()
	for _, job := range requesters {
		Expect(job).NotTo(BeNil())
	}

	By("Waiting for both requesters to receive node nominations before victims exit")
	Eventually(func() (bool, error) {
		for _, job := range requesters {
			pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
			if err != nil {
				return false, err
			}
			nominated := false
			for _, pod := range pods.Items {
				if metav1.IsControlledBy(&pod, job) && pod.Status.NominatedNodeName != "" {
					nominated = true
				}
			}
			if !nominated {
				return false, nil
			}
		}
		return true, nil
	}, 45*time.Second, 200*time.Millisecond).Should(BeTrue())
	for _, job := range requesters {
		Expect(e2eutil.WaitTasksReady(ctx, job, 1)).To(Succeed())
	}

	By("Checking eviction events against original Pod UIDs so replacements cannot hide extra evictions")
	var evicted sets.Set[string]
	Eventually(func() (int, error) {
		events, err := ctx.Kubeclient.CoreV1().Events(ctx.Namespace).List(context.TODO(), metav1.ListOptions{})
		if err != nil {
			return 0, err
		}
		evicted = sets.New[string]()
		for _, event := range events.Items {
			uid := string(event.InvolvedObject.UID)
			if event.Reason == "Evict" && originalUIDs.Has(uid) {
				evicted.Insert(uid)
			}
		}
		return evicted.Len(), nil
	}, 30*time.Second, time.Second).Should(Equal(2))
	var survivor *batchv1alpha1.Job
	for _, job := range victims {
		count := 0
		for _, pod := range originalPods[job.Name] {
			if evicted.Has(string(pod.UID)) {
				count++
			}
		}
		Expect(count).To(Or(Equal(0), Equal(2)), "evictions must belong to one whole gang")
		if count == 0 {
			Expect(survivor).To(BeNil(), "exactly one gang must survive untouched")
			survivor = job
		}
	}
	Expect(survivor).NotTo(BeNil())
	Consistently(func(g Gomega) {
		for _, original := range originalPods[survivor.Name] {
			pod, err := ctx.Kubeclient.CoreV1().Pods(original.Namespace).Get(context.TODO(), original.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.UID).To(Equal(original.UID))
			g.Expect(pod.DeletionTimestamp).To(BeNil())
			g.Expect(pod.Status.Phase).To(Equal(v1.PodRunning))
		}
	}, 10*time.Second, time.Second).Should(Succeed())
}

// roleSpec describes one role of a multi-role gang job. minAvailable is the
// per-role min that propagates through to PodGroup.Spec.MinTaskMember[name],
// which in turn becomes JobInfo.TaskMinAvailable[name] in the scheduler.
type roleSpec struct {
	name         string
	replicas     int32
	minAvailable int32
	// priorityClass optionally sets the role's pod priority, which orders the
	// role's tasks within the victim job (lower priority is evicted first).
	priorityClass string
}

// createMultiRoleGangJob creates a gang job with multiple roles. The
// job-level MinAvailable is set to jobMinAvail (caller-chosen), and each
// role gets its own TaskSpec.MinAvailable so that TaskMinAvailable[role]
// can be lower than the role's replica count -- the only way to exercise
// the role surplus gate (which requires jobMinAvail >= sum(role mins) AND
// some role to have replicas > minAvailable).
func createMultiRoleGangJob(ctx *e2eutil.TestContext, name, queue, pri string, req v1.ResourceList, roles []roleSpec, jobMinAvail int32, preemptable bool) *batchv1alpha1.Job {
	labels := map[string]string{}
	if preemptable {
		labels[schedulingv1beta1.PodPreemptable] = "true"
	}
	tasks := make([]e2eutil.TaskSpec, 0, len(roles))
	for _, r := range roles {
		tasks = append(tasks, e2eutil.TaskSpec{
			Name:         r.name,
			Img:          e2eutil.DefaultNginxImage,
			Req:          req,
			Min:          r.replicas,
			Rep:          r.replicas,
			MinAvailable: ptr.To(r.minAvailable),
			Labels:       labels,
			Taskpriority: r.priorityClass,
		})
	}
	spec := &e2eutil.JobSpec{
		Name:  name,
		Queue: queue,
		Pri:   pri,
		Min:   jobMinAvail,
		Tasks: tasks,
	}
	return e2eutil.CreateJob(ctx, spec)
}

// createSubGroupTopologyGangJob creates a single-task-spec gang job whose pods
// are partitioned into sub-groups via PartitionPolicy and attached to a
// NetworkTopology so the scheduler routes the job through the hard-topology
// allocate path. The PodGroup ends up with
// SubGroupPolicy{SubGroupSize: partitionSize, MinSubGroups: minPartitions},
// which becomes MinSubJobs[gid]=minPartitions plus one SubJobInfo per
// partition with SubJobInfo.MinAvailable=partitionSize on the scheduler side.
// The CRD requires totalPartitions*partitionSize == replicas.
//
// The hard-topology attachment is a workaround for a known scheduler bug:
// without NetworkTopology, allocate.go falls into the "no-hard-topology"
// branch which requires a default (unpartitioned) sub-job, but every pod
// in a PartitionPolicy'd job carries a partition-id label and goes into a
// partitioned sub-job -- the default bucket is empty and allocate logs
// "Can not find default subJob or tasks for job" and never allocates.
// Hard tier 2 spans the whole cluster in the test topology (see
// setupTopoHyperNodes), so it imposes no real spatial constraint.
func createSubGroupTopologyGangJob(ctx *e2eutil.TestContext, name, queue, pri string, req v1.ResourceList, jobMinAvail, totalPartitions, partitionSize, minPartitions int32, preemptable bool, topo *batchv1alpha1.NetworkTopologySpec) *batchv1alpha1.Job {
	labels := map[string]string{}
	if preemptable {
		labels[schedulingv1beta1.PodPreemptable] = "true"
	}
	rep := totalPartitions * partitionSize
	spec := &e2eutil.JobSpec{
		Name:            name,
		Queue:           queue,
		Pri:             pri,
		Min:             jobMinAvail,
		NetworkTopology: topo,
		Tasks: []e2eutil.TaskSpec{
			{
				Img:         e2eutil.DefaultNginxImage,
				Req:         req,
				Min:         rep,
				Rep:         rep,
				Labels:      labels,
				Tolerations: kwokTolerations,
				PartitionPolicy: &batchv1alpha1.PartitionPolicySpec{
					TotalPartitions: totalPartitions,
					PartitionSize:   partitionSize,
					MinPartitions:   minPartitions,
				},
			},
		},
	}
	return e2eutil.CreateJob(ctx, spec)
}

// countReadyTasksByRole returns running/succeeded pod counts grouped by
// the volcano task-spec label (set by the job controller to TaskSpec.Name).
// Used to assert per-role survival after preempt/reclaim, which is the
// observable signal that the role surplus gate respected role minimums.
func countReadyTasksByRole(ctx *e2eutil.TestContext, job *batchv1alpha1.Job) map[string]int {
	pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	counts := map[string]int{}
	for _, pod := range pods.Items {
		if !metav1.IsControlledBy(&pod, job) {
			continue
		}
		if pod.Status.Phase != v1.PodRunning && pod.Status.Phase != v1.PodSucceeded {
			continue
		}
		role := pod.Labels[batchv1alpha1.TaskSpecKey]
		counts[role]++
	}
	return counts
}

// nodesOfRunningPods returns the set of nodes hosting the job's
// Running/Succeeded pods. Used to verify pod-to-node placement after a
// gangpreempt/gangreclaim eviction, which is the observable signal that
// the pipelined preemptor was bound to its NominatedHyperNode pin rather
// than rescheduled through the regular gradient search.
func nodesOfRunningPods(ctx *e2eutil.TestContext, job *batchv1alpha1.Job) sets.Set[string] {
	pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	out := sets.New[string]()
	for _, pod := range pods.Items {
		if !metav1.IsControlledBy(&pod, job) {
			continue
		}
		if pod.Status.Phase != v1.PodRunning && pod.Status.Phase != v1.PodSucceeded {
			continue
		}
		if pod.Spec.NodeName == "" {
			continue
		}
		out.Insert(pod.Spec.NodeName)
	}
	return out
}

// setQueuePriority overrides .spec.priority of an existing queue. The
// capacity plugin's QueueOrderFn uses .spec.priority before any other
// signal (negative result means higher priority), so a queue set to N>0
// sorts before a queue left at the default 0 -- regardless of the
// underused/overused tie-breakers that would otherwise kick in.
func setQueuePriority(ctx *e2eutil.TestContext, queueName string, priority int32) {
	retryErr := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		queue, err := ctx.Vcclient.SchedulingV1beta1().Queues().Get(context.TODO(), queueName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		queue.Spec.Priority = priority
		_, err = ctx.Vcclient.SchedulingV1beta1().Queues().Update(context.TODO(), queue, metav1.UpdateOptions{})
		return err
	})
	Expect(retryErr).NotTo(HaveOccurred(), "failed to set priority on queue %s", queueName)
}

// deservedCPU builds a ResourceList with just CPU (in cores) plus matching memory.
func deservedCPU(cpuCores int64) v1.ResourceList {
	return v1.ResourceList{
		v1.ResourceCPU:    *resource.NewQuantity(cpuCores, resource.DecimalSI),
		v1.ResourceMemory: *resource.NewQuantity(cpuCores*1024*1024*1024, resource.BinarySI),
	}
}

// shortPollTimeout is used for assertions where we expect a condition
// NOT to be met. Preemption/reclaim decisions happen within a few
// scheduler cycles (~10-20s), so 60s gives comfortable margin while
// keeping tests fast.
const shortPollTimeout = 60 * time.Second

// waitTasksNotReady waits for the given duration and asserts that the job
// does NOT reach the requested number of ready tasks.
func waitTasksNotReady(ctx *e2eutil.TestContext, job *batchv1alpha1.Job, taskNum int, reason string) {
	err := wait.Poll(100*time.Millisecond, shortPollTimeout, func() (bool, error) {
		pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		ready := 0
		for _, pod := range pods.Items {
			if !metav1.IsControlledBy(&pod, job) {
				continue
			}
			if pod.Status.Phase == v1.PodRunning || pod.Status.Phase == v1.PodSucceeded {
				ready++
			}
		}
		return ready >= taskNum, nil
	})
	Expect(err).To(HaveOccurred(), fmt.Sprintf("%s: job %q should not have reached %d ready tasks", reason, job.Name, taskNum))
}

// ── topology helpers ───────────────────────────────────────────────────

var kwokTolerations = []v1.Toleration{
	{
		Key:      "kwok.x-k8s.io/node",
		Operator: v1.TolerationOpEqual,
		Value:    "fake",
		Effect:   v1.TaintEffectNoSchedule,
	},
}

// tier1Domains maps each tier-1 HyperNode suffix to its leaf KWOK nodes.
var tier1Domains = map[string][]string{
	"s0": {"kwok-node-0", "kwok-node-1"},
	"s1": {"kwok-node-2", "kwok-node-3"},
}

// setupTopoHyperNodes creates a 2-tier HyperNode tree over kwok-node-0..3.
//
//	         {prefix}-s2 (tier 2)
//	        /                   \
//	  {prefix}-s0 (tier 1)   {prefix}-s1 (tier 1)
//	    /        \              /        \
//	kwok-node-0  -1        kwok-node-2  -3
func setupTopoHyperNodes(ctx *e2eutil.TestContext, prefix string) {
	hyperNodes := []struct {
		name    string
		members []string
		tier    int
	}{
		{prefix + "-s0", []string{"kwok-node-0", "kwok-node-1"}, 1},
		{prefix + "-s1", []string{"kwok-node-2", "kwok-node-3"}, 1},
		{prefix + "-s2", []string{prefix + "-s0", prefix + "-s1"}, 2},
	}

	for _, hn := range hyperNodes {
		memberType := topologyv1alpha1.MemberTypeHyperNode
		if hn.tier == 1 {
			memberType = topologyv1alpha1.MemberTypeNode
		}
		spec := &topologyv1alpha1.HyperNode{
			ObjectMeta: metav1.ObjectMeta{Name: hn.name},
			Spec: topologyv1alpha1.HyperNodeSpec{
				Tier: hn.tier,
				Members: []topologyv1alpha1.MemberSpec{
					{
						Type: memberType,
						Selector: topologyv1alpha1.MemberSelector{
							ExactMatch: &topologyv1alpha1.ExactMatch{Name: hn.members[0]},
						},
					},
					{
						Type: memberType,
						Selector: topologyv1alpha1.MemberSelector{
							ExactMatch: &topologyv1alpha1.ExactMatch{Name: hn.members[1]},
						},
					},
				},
			},
		}
		err := e2eutil.SetupHyperNode(ctx, spec)
		Expect(err).NotTo(HaveOccurred())
	}

	By("Waiting for HyperNodes to be ready")
	for _, hn := range hyperNodes {
		name := hn.name
		Eventually(func() error {
			_, err := ctx.Vcclient.TopologyV1alpha1().HyperNodes().Get(context.TODO(), name, metav1.GetOptions{})
			return err
		}, 30*time.Second, time.Second).Should(BeNil())
	}
}

func createTopologyGangJob(ctx *e2eutil.TestContext, name, queue, pri string, req v1.ResourceList, rep, minAvail int32, preemptable bool, topo *batchv1alpha1.NetworkTopologySpec) *batchv1alpha1.Job {
	labels := map[string]string{}
	if preemptable {
		labels[schedulingv1beta1.PodPreemptable] = "true"
	}
	spec := &e2eutil.JobSpec{
		Name:            name,
		Queue:           queue,
		Pri:             pri,
		Min:             minAvail,
		NetworkTopology: topo,
		Tasks: []e2eutil.TaskSpec{
			{
				Img:         e2eutil.DefaultNginxImage,
				Req:         req,
				Min:         rep,
				Rep:         rep,
				Labels:      labels,
				Tolerations: kwokTolerations,
			},
		},
	}
	return e2eutil.CreateJob(ctx, spec)
}

// verifyPodsInSameTier1Domain asserts that every pod of the job is
// scheduled to nodes within a single tier-1 HyperNode domain
// (kwok-node-{0,1} or kwok-node-{2,3}).
func verifyPodsInSameTier1Domain(ctx *e2eutil.TestContext, job *batchv1alpha1.Job) {
	pods := e2eutil.GetTasksOfJob(ctx, job)
	Expect(len(pods)).To(BeNumerically(">", 0), "expected at least one pod for job %s", job.Name)

	for _, domainNodes := range tier1Domains {
		nodeSet := map[string]bool{}
		for _, n := range domainNodes {
			nodeSet[n] = true
		}
		allInDomain := true
		for _, pod := range pods {
			if !nodeSet[pod.Spec.NodeName] {
				allInDomain = false
				break
			}
		}
		if allInDomain {
			return
		}
	}

	nodeNames := make([]string, 0, len(pods))
	for _, pod := range pods {
		nodeNames = append(nodeNames, pod.Spec.NodeName)
	}
	Fail(fmt.Sprintf("pods of job %s are spread across tier-1 domains: %v", job.Name, nodeNames))
}

// ── gangpreempt ────────────────────────────────────────────────────────

var _ = Describe("GangPreempt E2E Test", func() {
	const (
		gpHighPri    = "gp-high-pri"
		gpMedPri     = "gp-med-pri"
		gpLowPri     = "gp-low-pri"
		gpHighPriVal = int32(100)
		gpMedPriVal  = int32(50)
		gpLowPriVal  = int32(10)
		gpQueue      = "gp-q"
	)

	var ctx *e2eutil.TestContext
	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		cmc.ChangeBy(applySchedulerConfig(gangEvictConfig))
	})

	AfterEach(func() {
		if ctx != nil {
			e2eutil.CleanupTestContext(ctx)
		}
		cmc.UndoChanged()
	})

	// GP-1: Safe-bundle preemption -- surplus tasks evicted, victim gang survives.
	It("GP-1: safe-bundle preemption evicts surplus tasks, victim gang survives", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Creating low-priority gang with surplus (4 tasks, minAvail=2)")
		victim := createGangJob(ctx, "victim-gp1", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 4, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Creating high-priority preemptor gang (2 tasks, minAvail=2)")
		preemptor := createGangJob(ctx, "preemptor-gp1", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting preemptor gang to run")
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting victim gang to keep minAvail=2 tasks running (gang not broken)")
		err = e2eutil.WaitTasksReady(ctx, victim, 2)
		Expect(err).NotTo(HaveOccurred())
	})

	// GP-2: Multiple victim gangs -- safe bundles harvested across gangs before any gang is broken.
	It("GP-2: safe bundles harvested across multiple gangs, zero gangs broken", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Creating two low-priority gangs each with 1 surplus (2 tasks, minAvail=1)")
		victimA := createGangJob(ctx, "victim-a-gp2", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 1, true)
		err := e2eutil.WaitTasksReady(ctx, victimA, 2)
		Expect(err).NotTo(HaveOccurred())

		victimB := createGangJob(ctx, "victim-b-gp2", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 1, true)
		err = e2eutil.WaitTasksReady(ctx, victimB, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Creating high-priority preemptor (2 tasks, minAvail=2)")
		preemptor := createGangJob(ctx, "preemptor-gp2", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting preemptor to run")
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting both victim gangs to retain minAvail=1 (zero gangs broken)")
		err = e2eutil.WaitTasksReady(ctx, victimA, 1)
		Expect(err).NotTo(HaveOccurred())
		err = e2eutil.WaitTasksReady(ctx, victimB, 1)
		Expect(err).NotTo(HaveOccurred())
	})

	// GP-3: Whole-bundle eviction -- gang broken only when safe bundles are insufficient.
	It("GP-3: whole-bundle eviction breaks exactly one gang when no surplus exists", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Creating two tight low-priority gangs (2 tasks each, minAvail=2, no surplus)")
		victimA := createGangJob(ctx, "victim-a-gp3", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victimA, 2)
		Expect(err).NotTo(HaveOccurred())

		victimB := createGangJob(ctx, "victim-b-gp3", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err = e2eutil.WaitTasksReady(ctx, victimB, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Creating high-priority preemptor (2 tasks, minAvail=2)")
		preemptor := createGangJob(ctx, "preemptor-gp3", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting preemptor to run")
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting exactly one victim gang to be fully broken, the other untouched")
		// One gang should have 0 ready tasks (broken), the other should still have 2.
		time.Sleep(10 * time.Second)
		aReady := countReadyTasks(ctx, victimA)
		bReady := countReadyTasks(ctx, victimB)
		Expect((aReady == 0 && bReady == 2) || (aReady == 2 && bReady == 0)).To(BeTrue(),
			"expected exactly one gang broken: victimA=%d, victimB=%d", aReady, bReady)
	})

	It("GP-9: zero-victim placement reuses a whole gang's remaining releasing capacity", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues: []string{gpQueue}, NodesNumLimit: 4, NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{gpQueue: deservedCPU(4)},
			PriorityClasses:  map[string]int32{gpHighPri: gpHighPriVal, gpLowPri: gpLowPriVal},
		})
		verifyZeroVictimReuse(ctx, "gp-zero", gpQueue, gpQueue, gpLowPri, gpHighPri)
	})

	// GP-4: Whole-bundle preemption breaks both gangs when needed for large preemptor.
	It("GP-4: whole-bundle eviction breaks both gangs for large preemptor", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Creating two tight low-priority gangs")
		victimA := createGangJob(ctx, "victim-a-gp4", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victimA, 2)
		Expect(err).NotTo(HaveOccurred())

		victimB := createGangJob(ctx, "victim-b-gp4", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err = e2eutil.WaitTasksReady(ctx, victimB, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Creating high-priority preemptor that needs all 4 slots")
		preemptor := createGangJob(ctx, "preemptor-gp4", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 4, 4, false)

		By("Expecting preemptor to run with all 4 tasks")
		err = e2eutil.WaitTasksReady(ctx, preemptor, 4)
		Expect(err).NotTo(HaveOccurred())
	})

	// GP-5: Basic gang preemption succeeds when lower-priority gang is running.
	It("GP-5: basic gang preemption of a lower-priority gang", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Creating low-priority gang filling the cluster (4 tasks, minAvail=4)")
		victim := createGangJob(ctx, "victim-gp5", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 4, 4, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Creating high-priority preemptor (2 tasks, minAvail=2)")
		preemptor := createGangJob(ctx, "preemptor-gp5", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting preemptor to run")
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())
	})

	// GP-6: Gang preemption does not occur across queues.
	It("GP-6: gang preemption does not cross queue boundaries", func() {
		q1 := "gp6-q1"
		q2 := "gp6-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(2),
				q2: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Making q2 non-reclaimable so gangreclaim cannot interfere")
		e2eutil.SetQueueReclaimable(ctx, []string{q2}, false)

		By("Filling q2 with a low-priority gang")
		victim := createGangJob(ctx, "victim-gp6", q2, gpLowPri, e2eutil.CPU1Mem1, 4, 4, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Creating high-priority preemptor in q1")
		preemptor := createGangJob(ctx, "preemptor-gp6", q1, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting preemptor to NOT run (no same-queue victims)")
		waitTasksNotReady(ctx, preemptor, 2, "gangpreempt is same-queue only")

		By("Expecting victim gang in q2 to remain untouched")
		err = e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())
	})

	// GP-7: Gang preemption respects priority -- equal priority is not preempted.
	It("GP-7: equal-priority gang is not preempted", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpMedPri: gpMedPriVal,
			},
		})

		By("Filling cluster with medium-priority gang")
		victim := createGangJob(ctx, "victim-gp7", gpQueue, gpMedPri, e2eutil.CPU1Mem1, 4, 4, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Creating another medium-priority gang")
		preemptor := createGangJob(ctx, "preemptor-gp7", gpQueue, gpMedPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting preemptor to NOT run (equal priority)")
		waitTasksNotReady(ctx, preemptor, 2, "equal priority should not be preempted")

		By("Expecting victim to remain running")
		err = e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())
	})

	// GP-8: Priority plugin filters victims -- medium preemptor cannot evict high-priority gang.
	It("GP-8: medium-priority preemptor cannot evict high-priority victims", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri: gpHighPriVal,
				gpMedPri:  gpMedPriVal,
				gpLowPri:  gpLowPriVal,
			},
		})

		By("Creating high-priority gang A (2 tasks)")
		gangA := createGangJob(ctx, "gang-a-gp8", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, true)
		err := e2eutil.WaitTasksReady(ctx, gangA, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Creating low-priority gang B (2 tasks)")
		gangB := createGangJob(ctx, "gang-b-gp8", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err = e2eutil.WaitTasksReady(ctx, gangB, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Creating medium-priority preemptor C that needs 4 slots (more than gang B can provide)")
		preemptorC := createGangJob(ctx, "preemptor-c-gp8", gpQueue, gpMedPri, e2eutil.CPU1Mem1, 4, 4, false)

		By("Expecting preemptor C to NOT run (can only evict B=2 tasks, needs 4)")
		waitTasksNotReady(ctx, preemptorC, 4, "medium preemptor needing 4 slots should fail when only 2 low-priority slots are available")

		By("Expecting high-priority gang A to remain untouched")
		err = e2eutil.WaitTasksReady(ctx, gangA, 2)
		Expect(err).NotTo(HaveOccurred())
	})

	Context("with per-role minimums", func() {
		// GP-R1: role-tight ps (min=1) must survive; surplus worker is evicted.
		It("GP-R1: per-role surplus gate keeps role-tight tasks safe", func() {
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues:             []string{gpQueue},
				NodesNumLimit:      4,
				NodesResourceLimit: e2eutil.CPU1Mem1,
				DeservedResource: map[string]v1.ResourceList{
					gpQueue: deservedCPU(4),
				},
				PriorityClasses: map[string]int32{
					gpHighPri: gpHighPriVal,
					gpLowPri:  gpLowPriVal,
				},
			})

			By("Creating low-pri victim with ps (1 rep, min=1) + worker (3 reps, min=2), jobMin=3")
			victim := createMultiRoleGangJob(ctx, "victim-gpr1", gpQueue, gpLowPri, e2eutil.CPU1Mem1,
				[]roleSpec{
					{name: "ps", replicas: 1, minAvailable: 1},
					{name: "worker", replicas: 3, minAvailable: 2},
				}, 3, true)
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Creating high-pri preemptor (1 task, 1 CPU)")
			preemptor := createGangJob(ctx, "preemptor-gpr1", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 1, 1, false)

			By("Expecting preemptor to run")
			err = e2eutil.WaitTasksReady(ctx, preemptor, 1)
			Expect(err).NotTo(HaveOccurred())

			By("Expecting victim to retain >= 3 tasks (gang preserved at jobMin=3)")
			err = e2eutil.WaitTasksReady(ctx, victim, 3)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying ps survived (role min=1) and worker count respected role min=2")
			counts := countReadyTasksByRole(ctx, victim)
			Expect(counts["ps"]).To(Equal(1), "ps task should not have been evicted (role min=1)")
			Expect(counts["worker"]).To(BeNumerically(">=", 2), "worker count should respect role min=2")
		})
	})

	Context("with sub-group policy", func() {
		// GP-S1: 2 evictions are confined to a single sub-group (group slack=1);
		// the other sub-group stays ready so MinPartitions=1 holds.
		It("GP-S1: sub-group group-slack caps safe, gang preserved", func() {
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{gpQueue},
				DeservedResource: map[string]v1.ResourceList{
					gpQueue: deservedCPU(4),
				},
				PriorityClasses: map[string]int32{
					gpHighPri: gpHighPriVal,
					gpLowPri:  gpLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "gps1")

			By("Creating low-pri victim (2 sub-groups x size 2 = 4 tasks, MinPartitions=1, jobMin=2, hard tier 2)")
			victim := createSubGroupTopologyGangJob(ctx, "victim-gps1", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 2, 2, 2, 1, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Creating high-pri preemptor (2 tasks, hard tier 2)")
			preemptor := createTopologyGangJob(ctx, "preemptor-gps1", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})

			By("Expecting preemptor to run")
			err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Expecting victim to retain >= 2 tasks (1 sub-group intact, MinPartitions=1 satisfied)")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// ── gangpreempt + network topology ─────────────────────────────────

	Context("with network topology constraints", func() {
		// GP-T1: Hard tier-1 preemption succeeds -- preemptor lands within one tier-1 domain.
		It("GP-T1: hard tier-1 preemption places preemptor within one domain", func() {
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{gpQueue},
				DeservedResource: map[string]v1.ResourceList{
					gpQueue: deservedCPU(4),
				},
				PriorityClasses: map[string]int32{
					gpHighPri: gpHighPriVal,
					gpLowPri:  gpLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "gpt1")

			By("Creating low-priority victim gang (4 tasks, minAvail=2, hard tier 2)")
			victim := createTopologyGangJob(ctx, "victim-gpt1", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 4, 2, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Creating high-priority preemptor gang (2 tasks, minAvail=2, hard tier 1)")
			preemptor := createTopologyGangJob(ctx, "preemptor-gpt1", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(1),
				})

			By("Expecting preemptor to run")
			err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying preemptor pods are within one tier-1 HyperNode")
			verifyPodsInSameTier1Domain(ctx, preemptor)

			By("Expecting victim gang to retain minAvail=2 tasks")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())
		})

		// GP-T2: Hard tier-1 preemption blocked -- preemptor tasks are too large
		// to bin-pack into a 2-node tier-1 domain (2 nodes x 8 CPU = 16 CPU,
		// but 3 tasks x 5 CPU: node0=5 (3 free), node1=5 (3 free), task3
		// needs 5 but max available is 3).
		It("GP-T2: hard tier-1 preemption blocked when domain is too small", func() {
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{gpQueue},
				DeservedResource: map[string]v1.ResourceList{
					gpQueue: deservedCPU(16),
				},
				PriorityClasses: map[string]int32{
					gpHighPri: gpHighPriVal,
					gpLowPri:  gpLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "gpt2")

			By("Creating low-priority victim gang (4 tasks x 1CPU, minAvail=4, hard tier 2)")
			victim := createTopologyGangJob(ctx, "victim-gpt2", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 4, 4, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Creating high-priority preemptor (3 tasks x 5CPU, hard tier 1 -- can't bin-pack into 2x8CPU nodes)")
			preemptor := createTopologyGangJob(ctx, "preemptor-gpt2", gpQueue, gpHighPri, e2eutil.CPU5Mem5, 3, 3, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(1),
				})

			By("Expecting preemptor to NOT run")
			waitTasksNotReady(ctx, preemptor, 3, "3x5CPU can't bin-pack into tier-1 domain of 2x8CPU nodes")

			By("Expecting victim to remain running")
			err = e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())
		})

		// GP-T3: Hard tier-2 preemption succeeds at wider domain.
		It("GP-T3: hard tier-2 preemption succeeds at wider domain", func() {
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{gpQueue},
				DeservedResource: map[string]v1.ResourceList{
					gpQueue: deservedCPU(4),
				},
				PriorityClasses: map[string]int32{
					gpHighPri: gpHighPriVal,
					gpLowPri:  gpLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "gpt3")

			By("Creating low-priority victim gang (4 tasks, minAvail=2, hard tier 2)")
			victim := createTopologyGangJob(ctx, "victim-gpt3", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 4, 2, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Creating high-priority preemptor (3 tasks, minAvail=3, hard tier 2)")
			preemptor := createTopologyGangJob(ctx, "preemptor-gpt3", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 3, 3, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})

			By("Expecting preemptor to run (tier-2 domain spans all 4 nodes)")
			err = e2eutil.WaitTasksReady(ctx, preemptor, 3)
			Expect(err).NotTo(HaveOccurred())
		})

		// GP-T4: Hard tier-2 constraint but tier-1 domain suffices --
		// the gradient tries lower tiers first, so the preemptor lands
		// within a single tier-1 domain even though tier 2 is allowed.
		It("GP-T4: hard tier-2 constraint places preemptor in tier-1 domain when sufficient", func() {
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{gpQueue},
				DeservedResource: map[string]v1.ResourceList{
					gpQueue: deservedCPU(4),
				},
				PriorityClasses: map[string]int32{
					gpHighPri: gpHighPriVal,
					gpLowPri:  gpLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "gpt4")

			By("Creating low-priority victim gang (4 tasks, minAvail=2, hard tier 2)")
			victim := createTopologyGangJob(ctx, "victim-gpt4", gpQueue, gpLowPri, e2eutil.CPU1Mem1, 4, 2, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Creating high-priority preemptor (2 tasks, minAvail=2, hard tier 2 -- fits in tier-1)")
			preemptor := createTopologyGangJob(ctx, "preemptor-gpt4", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})

			By("Expecting preemptor to run")
			err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying preemptor pods are within one tier-1 HyperNode (gradient prefers lower tier)")
			verifyPodsInSameTier1Domain(ctx, preemptor)

			By("Expecting victim gang to retain minAvail=2 tasks")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())
		})
	})

})

// ── gangpreempt victim ordering ───────────────────────────────────────

var _ = Describe("GangPreempt ROI Ordering E2E Test", func() {
	var ctx *e2eutil.TestContext
	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		ctx = nil
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
	})
	AfterEach(func() {
		if ctx != nil {
			e2eutil.CleanupTestContext(ctx)
		}
		Expect(cmc.UndoChanged()).To(Succeed())
	})

	DescribeTable("plugin order precedes ROI, which breaks plugin ties",
		func(drfJobOrder bool) {
			config := strings.Replace(gangEvictConfig, "  - name: drf\n",
				fmt.Sprintf("  - name: drf\n    enableJobOrder: %t\n", drfJobOrder), 1)
			Expect(cmc.ChangeBy(applySchedulerConfig(config))).To(Succeed())
			const queue, lowPriority, highPriority = "roi-q", "roi-low", "roi-high"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{queue}, NodesNumLimit: 4, NodesResourceLimit: e2eutil.CPU1Mem1,
				DeservedResource: map[string]v1.ResourceList{queue: deservedCPU(4)},
				PriorityClasses:  map[string]int32{lowPriority: 10, highPriority: 100},
			})

			By("Creating the higher-ROI victim first, with no safe surplus")
			small := createGangJob(ctx, "victim-small-roi", queue, lowPriority, e2eutil.CPU1Mem1, 1, 1, true)
			Expect(e2eutil.WaitTasksReady(ctx, small, 1)).To(Succeed())
			// Kubernetes creation timestamps have second precision. Separate
			// creation so the old timestamp fallback unambiguously prefers large.
			time.Sleep(time.Second)
			large := createGangJob(ctx, "victim-large-roi", queue, lowPriority, e2eutil.CPU1Mem1, 3, 3, true)
			Expect(e2eutil.WaitTasksReady(ctx, large, 3)).To(Succeed())

			pods, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).List(context.TODO(), metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			var smallPod *v1.Pod
			var largePods []v1.Pod
			for _, pod := range pods.Items {
				if metav1.IsControlledBy(&pod, small) {
					smallPod = pod.DeepCopy()
				}
				if metav1.IsControlledBy(&pod, large) {
					largePods = append(largePods, pod)
				}
			}
			Expect(smallPod).NotTo(BeNil())
			Expect(largePods).To(HaveLen(3))
			smallGroup, err := ctx.Vcclient.SchedulingV1beta1().PodGroups(ctx.Namespace).Get(context.TODO(), smallPod.Annotations[schedulingv1beta1.KubeGroupNameAnnotationKey], metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			largeGroup, err := ctx.Vcclient.SchedulingV1beta1().PodGroups(ctx.Namespace).Get(context.TODO(), largePods[0].Annotations[schedulingv1beta1.KubeGroupNameAnnotationKey], metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(smallGroup.CreationTimestamp.Before(&largeGroup.CreationTimestamp)).To(BeTrue())

			By("Requesting one CPU: WHOLE ROI is 1 for small and 1/3 for large")
			// Both victims have equal priority and no safe bundle. With DRF
			// disabled, plugins tie and ROI prefers small despite its older creation
			// time. When enabled, reversed DRF prefers large before ROI is evaluated.
			preemptor := createGangJob(ctx, "preemptor-roi", queue, highPriority, e2eutil.CPU1Mem1, 1, 1, false)
			Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).To(Succeed())

			evictedPods := []v1.Pod{*smallPod}
			survivingPods := largePods
			if drfJobOrder {
				evictedPods, survivingPods = largePods, []v1.Pod{*smallPod}
			}
			By("Verifying every expected original victim Pod was evicted")
			Eventually(func() (bool, error) {
				events, err := ctx.Kubeclient.CoreV1().Events(ctx.Namespace).List(context.TODO(), metav1.ListOptions{})
				if err != nil {
					return false, err
				}
				for _, original := range evictedPods {
					found := false
					for _, event := range events.Items {
						if event.Reason == "Evict" && event.InvolvedObject.UID == original.UID {
							found = true
							break
						}
					}
					if !found {
						return false, nil
					}
				}
				return true, nil
			}, 30*time.Second, time.Second).Should(BeTrue())
			Eventually(func() (bool, error) {
				for _, original := range evictedPods {
					pod, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(context.TODO(), original.Name, metav1.GetOptions{})
					if apierrors.IsNotFound(err) {
						continue
					}
					if err != nil {
						return false, err
					}
					if pod.UID == original.UID {
						return false, nil
					}
				}
				return true, nil
			}, 30*time.Second, time.Second).Should(BeTrue())

			By("Ensuring all unselected original Pods survive without replacement")
			Consistently(func(g Gomega) {
				for _, original := range survivingPods {
					pod, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Get(context.TODO(), original.Name, metav1.GetOptions{})
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(pod.UID).To(Equal(original.UID))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
					g.Expect(pod.Status.Phase).To(Equal(v1.PodRunning))
				}
				// Replacement victim Pods may reuse spare capacity; the checks
				// above verify eviction against the original Pod UIDs instead.
				g.Expect(countReadyTasks(ctx, preemptor)).To(Equal(1))
			}, 10*time.Second, time.Second).Should(Succeed())
		},
		Entry("ROI overrides creation-time fallback with DRF job ordering disabled", false),
		Entry("DRF victim ordering precedes ROI with DRF job ordering enabled", true),
	)
})

// ── gangpreempt with PDB ───────────────────────────────────────────────

// gangEvictPDBConfig is gangEvictConfig with the pdb plugin enabled in tier 1,
// so its UnifiedEvictableFn takes part in gangpreempt victim selection.
var gangEvictPDBConfig = strings.Replace(gangEvictConfig,
	"  - name: capacity\n    enableHierarchy: false\n",
	"  - name: capacity\n    enableHierarchy: false\n  - name: pdb\n", 1)

// createRolePDB creates a PDB that protects every pod of one role of a job.
func createRolePDB(ctx *e2eutil.TestContext, name string, job *batchv1alpha1.Job, role string, minAvailable int32) {
	_, err := ctx.Kubeclient.PolicyV1().PodDisruptionBudgets(job.Namespace).Create(context.TODO(), &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt32(minAvailable)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
				batchv1alpha1.JobNameKey:  job.Name,
				batchv1alpha1.TaskSpecKey: role,
			}},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())

	// The disruption controller publishes the budget asynchronously.
	Eventually(func() int32 {
		pdb, err := ctx.Kubeclient.PolicyV1().PodDisruptionBudgets(job.Namespace).Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil || pdb.Status.ObservedGeneration == 0 {
			return -1
		}
		return pdb.Status.DisruptionsAllowed
	}, 2*time.Minute, time.Second).Should(BeZero())
}

// runningPodUIDs returns the job's running Pod UIDs, optionally limited to a role.
func runningPodUIDs(ctx *e2eutil.TestContext, job *batchv1alpha1.Job, role string) sets.Set[string] {
	pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	uids := sets.New[string]()
	for _, pod := range pods.Items {
		if !metav1.IsControlledBy(&pod, job) || (role != "" && pod.Labels[batchv1alpha1.TaskSpecKey] != role) {
			continue
		}
		if pod.Status.Phase == v1.PodRunning && pod.DeletionTimestamp == nil {
			uids.Insert(string(pod.UID))
		}
	}
	return uids
}

var _ = Describe("GangPreempt PDB E2E Test", func() {
	const (
		gpHighPri         = "gp-pdb-high-pri"
		gpLowPri          = "gp-pdb-low-pri"
		gpProtectedPri    = "gp-pdb-protected-pri"
		gpHighPriVal      = int32(100)
		gpLowPriVal       = int32(10)
		gpProtectedPriVal = int32(5)
		gpQueue           = "gp-pdb-q"
	)

	var ctx *e2eutil.TestContext
	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		cmc.ChangeBy(applySchedulerConfig(gangEvictPDBConfig))
	})

	AfterEach(func() {
		if ctx != nil {
			e2eutil.CleanupTestContext(ctx)
		}
		cmc.UndoChanged()
	})

	// GP-PDB-1: the victim gang (minAvail=1) has one PDB-protected task and three free
	// tasks, so it can lose three tasks without breaking. The protected task has the
	// lowest pod priority, so it is always the first eviction candidate. The cluster is
	// full, so the preemptor needs two victims: without the PDB filter the protected task
	// is evicted, and with it two free tasks are evicted instead.
	It("GP-PDB-1: PDB-protected members of a victim gang are not evicted", func() {
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{gpQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				gpQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				gpHighPri:      gpHighPriVal,
				gpLowPri:       gpLowPriVal,
				gpProtectedPri: gpProtectedPriVal,
			},
		})

		By("Creating low-priority gang with 1 protected and 3 free tasks (minAvail=1)")
		victim := createMultiRoleGangJob(ctx, "victim-gp-pdb", gpQueue, gpLowPri, e2eutil.CPU1Mem1,
			[]roleSpec{
				{name: "protected", replicas: 1, minAvailable: 0, priorityClass: gpProtectedPri},
				{name: "free", replicas: 3, minAvailable: 0, priorityClass: gpLowPri},
			}, 1, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Protecting the protected task with a PDB")
		createRolePDB(ctx, "victim-gp-pdb-protected", victim, "protected", 1)
		protected := runningPodUIDs(ctx, victim, "protected")
		free := runningPodUIDs(ctx, victim, "free")
		Expect(protected.Len()).To(Equal(1))
		Expect(free.Len()).To(Equal(3))

		By("Creating high-priority preemptor gang (2 tasks, minAvail=2) on the full cluster")
		preemptor := createGangJob(ctx, "preemptor-gp-pdb", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting the protected task to keep running without being evicted")
		Consistently(func() sets.Set[string] {
			return runningPodUIDs(ctx, victim, "protected")
		}, 30*time.Second, 2*time.Second).Should(Equal(protected),
			"the protected task must keep the same pod (an evicted pod is recreated with a new UID)")

		By("Expecting the preemptor's room to come from free tasks")
		Expect(runningPodUIDs(ctx, victim, "free").Intersection(free).Len()).To(BeNumerically("<=", 1),
			"at least two free tasks must be evicted to make room for the preemptor")
	})
})

// ── gangreclaim ────────────────────────────────────────────────────────

var _ = Describe("GangReclaim E2E Test", func() {
	const (
		grLowPri    = "gr-low-pri"
		grLowPriVal = int32(10)
	)

	var ctx *e2eutil.TestContext
	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		cmc.ChangeBy(applySchedulerConfig(gangEvictConfig))
	})

	AfterEach(func() {
		if ctx != nil {
			e2eutil.CleanupTestContext(ctx)
		}
		cmc.UndoChanged()
	})

	// GR-1: Safe-bundle reclaim -- surplus tasks reclaimed, victim gang survives.
	It("GR-1: safe-bundle reclaim evicts surplus, victim gang survives", func() {
		q1 := "gr1-q1"
		q2 := "gr1-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(2),
				q2: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})

		By("Filling cluster with q2 gang (4 tasks, minAvail=2, 2 surplus), overusing q2 deserved")
		victim := createGangJob(ctx, "victim-gr1", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Submitting gang to q1 (2 tasks, minAvail=2)")
		reclaimer := createGangJob(ctx, "reclaimer-gr1", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting reclaimer to run")
		err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting victim gang to retain minAvail=2 (gang not broken)")
		err = e2eutil.WaitTasksReady(ctx, victim, 2)
		Expect(err).NotTo(HaveOccurred())
	})

	// GR-2: Whole-bundle reclaim -- gang broken only when surplus is insufficient.
	It("GR-2: whole-bundle reclaim breaks exactly one gang when no surplus exists", func() {
		q1 := "gr2-q1"
		q2 := "gr2-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(2),
				q2: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})

		By("Creating two tight gangs in q2 (no surplus), overusing q2 deserved")
		victimA := createGangJob(ctx, "victim-a-gr2", q2, grLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victimA, 2)
		Expect(err).NotTo(HaveOccurred())

		victimB := createGangJob(ctx, "victim-b-gr2", q2, grLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err = e2eutil.WaitTasksReady(ctx, victimB, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Submitting gang to q1 (2 tasks, minAvail=2)")
		reclaimer := createGangJob(ctx, "reclaimer-gr2", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting reclaimer to run")
		err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting exactly one victim gang broken, the other untouched")
		time.Sleep(10 * time.Second)
		aReady := countReadyTasks(ctx, victimA)
		bReady := countReadyTasks(ctx, victimB)
		Expect((aReady == 0 && bReady == 2) || (aReady == 2 && bReady == 0)).To(BeTrue(),
			"expected exactly one gang broken: victimA=%d, victimB=%d", aReady, bReady)
	})

	It("GR-8: zero-victim placement reuses a reclaimed gang's remaining releasing capacity", func() {
		const trainQueue, inferQueue = "gr-zero-train", "gr-zero-infer"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues: []string{trainQueue, inferQueue}, NodesNumLimit: 4, NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{trainQueue: deservedCPU(2), inferQueue: deservedCPU(2)},
			PriorityClasses:  map[string]int32{grLowPri: grLowPriVal},
		})
		// Equal priorities isolate cross-queue reclaim from priority-based preemption.
		verifyZeroVictimReuse(ctx, "gr-zero", trainQueue, inferQueue, grLowPri, grLowPri)
	})

	// GR-3: Basic gang reclaim from overusing queue.
	It("GR-3: basic gang reclaim from overusing queue", func() {
		q1 := "gr3-q1"
		q2 := "gr3-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(2),
				q2: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})

		By("Filling cluster with q2 gang overusing its deserved")
		victim := createGangJob(ctx, "victim-gr3", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Submitting gang to q1")
		reclaimer := createGangJob(ctx, "reclaimer-gr3", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting reclaimer to run")
		err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
		Expect(err).NotTo(HaveOccurred())
	})

	// GR-4: Gang reclaim does not reclaim from queues within deserved.
	It("GR-4: no reclaim from queues within their deserved", func() {
		q1 := "gr4-q1"
		q2 := "gr4-q2"
		q3 := "gr4-q3"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2, q3},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(2),
				q2: deservedCPU(2),
				q3: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})

		By("Creating jobs within deserved in q2 and q3")
		job2 := createGangJob(ctx, "job-gr4-q2", q2, grLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err := e2eutil.WaitTasksReady(ctx, job2, 2)
		Expect(err).NotTo(HaveOccurred())

		job3 := createGangJob(ctx, "job-gr4-q3", q3, grLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err = e2eutil.WaitTasksReady(ctx, job3, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Submitting gang to q1")
		reclaimer := createGangJob(ctx, "reclaimer-gr4", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting reclaimer to NOT run (no overusing queues)")
		waitTasksNotReady(ctx, reclaimer, 2, "reclaimer should not run when all queues are within deserved")

		By("Expecting existing jobs to remain untouched")
		err = e2eutil.WaitTasksReady(ctx, job2, 2)
		Expect(err).NotTo(HaveOccurred())
		err = e2eutil.WaitTasksReady(ctx, job3, 2)
		Expect(err).NotTo(HaveOccurred())
	})

	// GR-5: Gang reclaim respects queue reclaimable flag.
	It("GR-5: reclaim blocked when victim queue is not reclaimable", func() {
		q1 := "gr5-q1"
		q2 := "gr5-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(2),
				q2: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})

		By("Filling cluster with q2 gang (overusing)")
		victim := createGangJob(ctx, "victim-gr5", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Setting q2 as non-reclaimable")
		e2eutil.SetQueueReclaimable(ctx, []string{q2}, false)
		defer e2eutil.SetQueueReclaimable(ctx, []string{q2}, true)

		By("Submitting gang to q1")
		reclaimer := createGangJob(ctx, "reclaimer-gr5", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting reclaimer to NOT run (q2 is non-reclaimable)")
		waitTasksNotReady(ctx, reclaimer, 2, "reclaimer should not run when victim queue is non-reclaimable")

		By("Expecting victim to remain untouched")
		err = e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())
	})

	// GR-6: Gang reclaim respects guarantee -- does not reclaim below guarantee.
	It("GR-6: reclaim stops at guarantee boundary", func() {
		q1 := "gr6-q1"
		q2 := "gr6-q2"

		// q2 has guarantee=2CPU, deserved=2CPU, but is using 4CPU.
		// Only 2 tasks (above guarantee) can be reclaimed.
		// q1 needs 4CPU -- not enough reclaimable, so reclaim fails.
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})
		e2eutil.CreateQueueWithQueueSpec(ctx, &e2eutil.QueueSpec{
			Name:              q2,
			Weight:            1,
			GuaranteeResource: deservedCPU(2),
			DeservedResource:  deservedCPU(2),
		})
		ctx.Queues = append(ctx.Queues, q2)

		By("Filling cluster with q2 gang (4 tasks, minAvail=2), overusing but guaranteed 2CPU")
		victim := createGangJob(ctx, "victim-gr6", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Submitting large gang to q1 (4 tasks, minAvail=4)")
		reclaimer := createGangJob(ctx, "reclaimer-gr6", q1, grLowPri, e2eutil.CPU1Mem1, 4, 4, false)

		By("Expecting reclaimer to NOT run (only 2 reclaimable above guarantee, needs 4)")
		waitTasksNotReady(ctx, reclaimer, 4, "only 2 tasks above guarantee are reclaimable")
	})

	// GR-7: Overused queue is skipped as reclaimer.
	It("GR-7: overused queue is skipped as reclaimer", func() {
		q1 := "gr7-q1"
		q2 := "gr7-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{q1, q2},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				q1: deservedCPU(1),
				q2: deservedCPU(3),
			},
			PriorityClasses: map[string]int32{
				grLowPri: grLowPriVal,
			},
		})

		By("q1 uses 2CPU (overusing its 1CPU deserved)")
		job1 := createGangJob(ctx, "job-gr7-q1", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err := e2eutil.WaitTasksReady(ctx, job1, 2)
		Expect(err).NotTo(HaveOccurred())

		By("q2 uses 2CPU (within its 3CPU deserved)")
		job2 := createGangJob(ctx, "job-gr7-q2", q2, grLowPri, e2eutil.CPU1Mem1, 2, 2, true)
		err = e2eutil.WaitTasksReady(ctx, job2, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Submitting another gang to q1 (already overused)")
		reclaimer := createGangJob(ctx, "reclaimer-gr7", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

		By("Expecting reclaimer to NOT run (q1 is overused, skipped as reclaimer)")
		waitTasksNotReady(ctx, reclaimer, 2, "overused queue should be skipped as reclaimer")
	})

	Context("with per-role minimums", func() {
		// GR-R1: reclaim-side mirror of GP-R1 -- role-tight ps survives, surplus worker is reclaimed.
		It("GR-R1: per-role surplus gate keeps role-tight tasks safe", func() {
			q1 := "grr1-q1"
			q2 := "grr1-q2"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues:             []string{q1, q2},
				NodesNumLimit:      4,
				NodesResourceLimit: e2eutil.CPU1Mem1,
				DeservedResource: map[string]v1.ResourceList{
					q1: deservedCPU(1),
					q2: deservedCPU(3),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})

			By("Filling q2 (overusing) with multi-role victim (ps min=1, worker min=2, jobMin=3)")
			victim := createMultiRoleGangJob(ctx, "victim-grr1", q2, grLowPri, e2eutil.CPU1Mem1,
				[]roleSpec{
					{name: "ps", replicas: 1, minAvailable: 1},
					{name: "worker", replicas: 3, minAvailable: 2},
				}, 3, true)
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Submitting 1-task reclaimer to q1")
			reclaimer := createGangJob(ctx, "reclaimer-grr1", q1, grLowPri, e2eutil.CPU1Mem1, 1, 1, false)

			By("Expecting reclaimer to run")
			err = e2eutil.WaitTasksReady(ctx, reclaimer, 1)
			Expect(err).NotTo(HaveOccurred())

			By("Expecting victim to retain >= 3 tasks (gang preserved at jobMin=3)")
			err = e2eutil.WaitTasksReady(ctx, victim, 3)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying ps survived (role min=1) and worker count respected role min=2")
			counts := countReadyTasksByRole(ctx, victim)
			Expect(counts["ps"]).To(Equal(1), "ps task should not have been reclaimed (role min=1)")
			Expect(counts["worker"]).To(BeNumerically(">=", 2), "worker count should respect role min=2")
		})
	})

	Context("with sub-group policy", func() {
		// GR-S1: reclaim-side mirror of GP-S1 -- the 2-task reclaimer drains one sub-group,
		// the other sub-group stays ready so MinPartitions=1 holds.
		It("GR-S1: sub-group group-slack caps safe, gang preserved", func() {
			q1 := "grs1-q1"
			q2 := "grs1-q2"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{q1, q2},
				DeservedResource: map[string]v1.ResourceList{
					q1: deservedCPU(2),
					q2: deservedCPU(2),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "grs1")

			By("Filling q2 (overusing) with sub-group victim (2 sub-groups x size 2, MinPartitions=1, jobMin=2, hard tier 2)")
			victim := createSubGroupTopologyGangJob(ctx, "victim-grs1", q2, grLowPri, e2eutil.CPU1Mem1, 2, 2, 2, 1, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Submitting 2-task reclaimer to q1 (hard tier 2)")
			reclaimer := createTopologyGangJob(ctx, "reclaimer-grs1", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})

			By("Expecting reclaimer to run")
			err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Expecting victim to retain >= 2 tasks (1 sub-group intact, MinPartitions=1 satisfied)")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// ── gangreclaim + network topology ─────────────────────────────────

	Context("with network topology constraints", func() {
		// GR-T1: Hard tier-1 reclaim succeeds -- reclaimer lands within one tier-1 domain.
		It("GR-T1: hard tier-1 reclaim places reclaimer within one domain", func() {
			q1 := "grt1-q1"
			q2 := "grt1-q2"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{q1, q2},
				DeservedResource: map[string]v1.ResourceList{
					q1: deservedCPU(2),
					q2: deservedCPU(2),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "grt1")

			By("Filling cluster with q2 gang (4 tasks, minAvail=2, hard tier 2, overusing)")
			victim := createTopologyGangJob(ctx, "victim-grt1", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Submitting reclaimer to q1 (2 tasks, minAvail=2, hard tier 1)")
			reclaimer := createTopologyGangJob(ctx, "reclaimer-grt1", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(1),
				})

			By("Expecting reclaimer to run")
			err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying reclaimer pods are within one tier-1 HyperNode")
			verifyPodsInSameTier1Domain(ctx, reclaimer)

			By("Expecting victim gang to retain minAvail=2 tasks")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())
		})

		// GR-T2: Hard tier-1 reclaim blocked -- reclaimer tasks are too large
		// to bin-pack into a 2-node tier-1 domain (2 nodes x 8 CPU = 16 CPU,
		// but 3 tasks x 5 CPU can't fit).
		It("GR-T2: hard tier-1 reclaim blocked when domain is too small", func() {
			q1 := "grt2-q1"
			q2 := "grt2-q2"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{q1, q2},
				DeservedResource: map[string]v1.ResourceList{
					q1: deservedCPU(16),
					q2: deservedCPU(16),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "grt2")

			By("Filling cluster with q2 gang (4 tasks x 1CPU, minAvail=4, hard tier 2, overusing)")
			victim := createTopologyGangJob(ctx, "victim-grt2", q2, grLowPri, e2eutil.CPU1Mem1, 4, 4, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Submitting reclaimer to q1 (3 tasks x 5CPU, hard tier 1 -- can't bin-pack into 2x8CPU nodes)")
			reclaimer := createTopologyGangJob(ctx, "reclaimer-grt2", q1, grLowPri, e2eutil.CPU5Mem5, 3, 3, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(1),
				})

			By("Expecting reclaimer to NOT run")
			waitTasksNotReady(ctx, reclaimer, 3, "3x5CPU can't bin-pack into tier-1 domain of 2x8CPU nodes")

			By("Expecting victim to remain running")
			err = e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())
		})

		// GR-T3: Hard tier-2 reclaim succeeds at wider domain (mirrors GP-T3).
		It("GR-T3: hard tier-2 reclaim succeeds at wider domain", func() {
			q1 := "grt3-q1"
			q2 := "grt3-q2"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{q1, q2},
				DeservedResource: map[string]v1.ResourceList{
					q1: deservedCPU(2),
					q2: deservedCPU(2),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "grt3")

			By("Filling cluster with q2 gang (4 tasks, minAvail=2, hard tier 2, overusing)")
			victim := createTopologyGangJob(ctx, "victim-grt3", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Submitting reclaimer to q1 (3 tasks, minAvail=3, hard tier 2)")
			reclaimer := createTopologyGangJob(ctx, "reclaimer-grt3", q1, grLowPri, e2eutil.CPU1Mem1, 3, 3, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})

			By("Expecting reclaimer to run (tier-2 domain spans all 4 nodes)")
			err = e2eutil.WaitTasksReady(ctx, reclaimer, 3)
			Expect(err).NotTo(HaveOccurred())
		})

		// GR-T4: Hard tier-2 constraint but tier-1 domain suffices --
		// the gradient tries lower tiers first, so the reclaimer lands
		// within a single tier-1 domain even though tier 2 is allowed.
		It("GR-T4: hard tier-2 constraint places reclaimer in tier-1 domain when sufficient", func() {
			q1 := "grt4-q1"
			q2 := "grt4-q2"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues: []string{q1, q2},
				DeservedResource: map[string]v1.ResourceList{
					q1: deservedCPU(2),
					q2: deservedCPU(2),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})
			setupTopoHyperNodes(ctx, "grt4")

			By("Filling cluster with q2 gang (4 tasks, minAvail=2, hard tier 2, overusing)")
			victim := createTopologyGangJob(ctx, "victim-grt4", q2, grLowPri, e2eutil.CPU1Mem1, 4, 2, true,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Submitting reclaimer to q1 (2 tasks, minAvail=2, hard tier 2 -- fits in tier-1)")
			reclaimer := createTopologyGangJob(ctx, "reclaimer-grt4", q1, grLowPri, e2eutil.CPU1Mem1, 2, 2, false,
				&batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				})

			By("Expecting reclaimer to run")
			err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying reclaimer pods are within one tier-1 HyperNode (gradient prefers lower tier)")
			verifyPodsInSameTier1Domain(ctx, reclaimer)

			By("Expecting victim gang to retain minAvail=2 tasks")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// ── gangreclaim + NominatedHyperNode pin ───────────────────────────

	// GR-N1 exercises the gangreclaim -> NominatedHyperNode -> allocate
	// handoff across two queues with different .spec.priority.
	//
	// Setup (4-CPU tight cluster):
	//   - qVic .spec.priority=100, deserved=2 -- hosts the running victim
	//     gang plus a pending "racer" gang; sorts first by QueueOrderFn.
	//   - qRec .spec.priority=0,   deserved=2 -- hosts the pending reclaimer.
	//
	// Cycle 1: allocate cannot place either pending gang (cluster full);
	// gangreclaim evicts 2 surplus tasks from the victim and pipelines the
	// reclaimer with a NominatedHyperNode + per-task NominatedNodeName.
	//
	// Cycle 2: the pipelined reclaimer in qRec must win the vacated nodes,
	// even though qVic's racer sorts higher by QueueOrderFn.
	Context("with NominatedHyperNode pin across queues", func() {
		It("GR-N1: pipelined reclaimer wins freed capacity over a same-cycle racer in a higher-priority victim queue", func() {
			qVic := "grn1-qvic"
			qRec := "grn1-qrec"
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues:             []string{qVic, qRec},
				NodesNumLimit:      4,
				NodesResourceLimit: e2eutil.CPU1Mem1,
				DeservedResource: map[string]v1.ResourceList{
					qVic: deservedCPU(2),
					qRec: deservedCPU(2),
				},
				PriorityClasses: map[string]int32{
					grLowPri: grLowPriVal,
				},
			})

			By("Setting victim queue to high .spec.priority so QueueOrderFn pops it first")
			setQueuePriority(ctx, qVic, 100)
			setQueuePriority(ctx, qRec, 0)

			By("Filling cluster with victim gang in the high-priority queue (4 tasks, minAvail=2, overusing deserved=2)")
			victim := createGangJob(ctx, "victim-grn1", qVic, grLowPri, e2eutil.CPU1Mem1, 4, 2, true)
			err := e2eutil.WaitTasksReady(ctx, victim, 4)
			Expect(err).NotTo(HaveOccurred())

			By("Snapshotting the 4 nodes hosting the victim's pods")
			victimNodesBefore := nodesOfRunningPods(ctx, victim)
			Expect(victimNodesBefore.Len()).To(Equal(4), "victim should occupy all 4 nodes")

			By("Submitting a racer gang in the same high-priority queue (pending, will compete for freed capacity)")
			racer := createGangJob(ctx, "racer-grn1", qVic, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

			// Give the scheduler a few sessions to observe the racer as pending
			// in qVic before the reclaimer arrives. This rules out timing flakes
			// where gangreclaim could fire before the racer is even visible.
			time.Sleep(5 * time.Second)

			By("Submitting the reclaimer to the low-priority queue (triggers gangreclaim of qVic's surplus)")
			reclaimer := createGangJob(ctx, "reclaimer-grn1", qRec, grLowPri, e2eutil.CPU1Mem1, 2, 2, false)

			By("Expecting the reclaimer to run -- its NominatedHyperNode pin must beat qVic's higher QueueOrderFn priority")
			err = e2eutil.WaitTasksReady(ctx, reclaimer, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Expecting the victim to retain minAvail=2 (safe-bundle reclaim, gang not broken)")
			err = e2eutil.WaitTasksReady(ctx, victim, 2)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the reclaimer binds to the exact 2 nodes vacated by gangreclaim")
			victimNodesAfter := nodesOfRunningPods(ctx, victim)
			Expect(victimNodesAfter.Len()).To(Equal(2), "victim should retain exactly 2 running tasks")

			freedNodes := victimNodesBefore.Difference(victimNodesAfter)
			Expect(freedNodes.Len()).To(Equal(2),
				"gangreclaim should vacate exactly 2 nodes; before=%v, after=%v",
				sets.List(victimNodesBefore), sets.List(victimNodesAfter))

			reclaimerNodes := nodesOfRunningPods(ctx, reclaimer)
			Expect(reclaimerNodes.Equal(freedNodes)).To(BeTrue(),
				"reclaimer pods must bind to the nodes vacated by gangreclaim: reclaimer=%v, vacated=%v",
				sets.List(reclaimerNodes), sets.List(freedNodes))

			By("Expecting the racer in the higher-priority queue to NOT run (its capacity went to the pinned reclaimer)")
			waitTasksNotReady(ctx, racer, 2, "high-priority-queue racer must not steal nodes pinned to the gangreclaim-pipelined reclaimer in the lower-priority queue")
		})
	})
})

var _ = Describe("Gang-aware priority-first victim ordering E2E Test", func() {
	const (
		priorityFirstHigh    = "victim-order-high"
		priorityFirstMedium  = "victim-order-medium"
		priorityFirstLow     = "victim-order-low"
		priorityFirstHighVal = int32(100)
		priorityFirstMedVal  = int32(50)
		priorityFirstLowVal  = int32(10)
	)

	var ctx *e2eutil.TestContext
	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		Expect(cmc.ChangeBy(applySchedulerConfig(gangEvictPriorityFirstConfig))).To(Succeed())
	})

	AfterEach(func() {
		if ctx != nil {
			e2eutil.CleanupTestContext(ctx)
		}
		Expect(cmc.UndoChanged()).To(Succeed())
	})

	It("GP-P1: preemption exhausts the lower-priority workload before touching the next workload", func() {
		queue := "gp-priority-first-q"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{queue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				queue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				priorityFirstHigh:   priorityFirstHighVal,
				priorityFirstMedium: priorityFirstMedVal,
				priorityFirstLow:    priorityFirstLowVal,
			},
		})

		By("Filling the cluster with low- and medium-priority workloads that each have one safe task")
		lowVictim := createGangJob(ctx, "low-victim-gpp1", queue, priorityFirstLow, e2eutil.CPU1Mem1, 2, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, lowVictim, 2)).To(Succeed())
		mediumVictim := createGangJob(ctx, "medium-victim-gpp1", queue, priorityFirstMedium, e2eutil.CPU1Mem1, 2, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, mediumVictim, 2)).To(Succeed())
		original := runningPodUIDs(ctx, mediumVictim, "")
		Expect(original).To(HaveLen(2))

		By("Submitting a high-priority gang that needs two slots")
		preemptor := createGangJob(ctx, "preemptor-gpp1", queue, priorityFirstHigh, e2eutil.CPU1Mem1, 2, 2, false)
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 2)).To(Succeed())

		By("Expecting the low-priority workload's safe and whole bundles to be used before the medium-priority workload")
		Eventually(func() int { return countReadyTasks(ctx, lowVictim) }, time.Minute, time.Second).Should(BeZero())
		Expect(runningPodUIDs(ctx, mediumVictim, "")).To(Equal(original))
	})

	It("GR-P1: reclamation exhausts the lower-priority workload within the victim queue first", func() {
		reclaimerQueue := "gr-priority-first-reclaimer-q"
		victimQueue := "gr-priority-first-victim-q"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{reclaimerQueue, victimQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				reclaimerQueue: deservedCPU(2),
				victimQueue:    deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				priorityFirstHigh:   priorityFirstHighVal,
				priorityFirstMedium: priorityFirstMedVal,
				priorityFirstLow:    priorityFirstLowVal,
			},
		})

		By("Overusing the victim queue with low- and medium-priority workloads that each have one safe task")
		lowVictim := createGangJob(ctx, "low-victim-grp1", victimQueue, priorityFirstLow, e2eutil.CPU1Mem1, 2, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, lowVictim, 2)).To(Succeed())
		mediumVictim := createGangJob(ctx, "medium-victim-grp1", victimQueue, priorityFirstMedium, e2eutil.CPU1Mem1, 2, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, mediumVictim, 2)).To(Succeed())
		original := runningPodUIDs(ctx, mediumVictim, "")
		Expect(original).To(HaveLen(2))

		By("Submitting a gang to the underused queue that needs two slots")
		reclaimer := createGangJob(ctx, "reclaimer-grp1", reclaimerQueue, priorityFirstHigh, e2eutil.CPU1Mem1, 2, 2, false)
		Expect(e2eutil.WaitTasksReady(ctx, reclaimer, 2)).To(Succeed())

		By("Expecting reclamation to use the low-priority workload's safe and whole bundles first")
		Eventually(func() int { return countReadyTasks(ctx, lowVictim) }, time.Minute, time.Second).Should(BeZero())
		Expect(runningPodUIDs(ctx, mediumVictim, "")).To(Equal(original))
	})

	It("GR-P2: victim queue priority remains outside the queue-local bundle policy", func() {
		reclaimerQueue := "gr-queue-order-reclaimer-q"
		lowPriorityVictimQueue := "gr-queue-order-low-q"
		highPriorityVictimQueue := "gr-queue-order-high-q"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{reclaimerQueue, lowPriorityVictimQueue, highPriorityVictimQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: e2eutil.CPU2Mem2,
			DeservedResource: map[string]v1.ResourceList{
				reclaimerQueue:          deservedCPU(2),
				highPriorityVictimQueue: deservedCPU(4),
			},
			PriorityClasses: map[string]int32{
				priorityFirstHigh:   priorityFirstHighVal,
				priorityFirstMedium: priorityFirstMedVal,
				priorityFirstLow:    priorityFirstLowVal,
			},
		})

		By("Making the reclaimer queue highest priority and protecting one victim queue over the other")
		setQueuePriority(ctx, reclaimerQueue, 200)
		setQueuePriority(ctx, highPriorityVictimQueue, 100)
		setQueuePriority(ctx, lowPriorityVictimQueue, 10)

		By("Creating a medium-priority Whole bundle in the lower-priority queue")
		lowQueueVictim := createGangJob(ctx, "low-queue-victim-grp2", lowPriorityVictimQueue, priorityFirstMedium, e2eutil.CPU1Mem1, 2, 2, true)
		Expect(e2eutil.WaitTasksReady(ctx, lowQueueVictim, 2)).To(Succeed())

		By("Creating a low-priority Safe bundle in the higher-priority queue")
		highQueueVictim := createGangJob(ctx, "high-queue-victim-grp2", highPriorityVictimQueue, priorityFirstLow, e2eutil.CPU1Mem1, 6, 4, true)
		Expect(e2eutil.WaitTasksReady(ctx, highQueueVictim, 6)).To(Succeed())
		original := runningPodUIDs(ctx, highQueueVictim, "")
		Expect(original).To(HaveLen(6))

		By("Submitting a two-task gang to the underused reclaimer queue")
		reclaimer := createGangJob(ctx, "reclaimer-grp2", reclaimerQueue, priorityFirstHigh, e2eutil.CPU1Mem1, 2, 2, false)
		Expect(e2eutil.WaitTasksReady(ctx, reclaimer, 2)).To(Succeed())

		By("Expecting the lower-priority victim queue's Whole bundle to precede the higher-priority queue's Safe bundle")
		Eventually(func() int { return countReadyTasks(ctx, lowQueueVictim) }, time.Minute, time.Second).Should(BeZero())
		Expect(runningPodUIDs(ctx, highQueueVictim, "")).To(Equal(original))
	})
})

// countReadyTasks returns the number of Running/Succeeded pods for a job.
func countReadyTasks(ctx *e2eutil.TestContext, job *batchv1alpha1.Job) int {
	pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	count := 0
	for _, pod := range pods.Items {
		if !metav1.IsControlledBy(&pod, job) {
			continue
		}
		if pod.Status.Phase == v1.PodRunning || pod.Status.Phase == v1.PodSucceeded {
			count++
		}
	}
	return count
}
