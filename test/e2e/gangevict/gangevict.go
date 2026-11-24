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
	"sort"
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
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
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
	// node optionally pins the role's pods to one node.
	node string
}

// nodeAffinity requires the pod to run on node, or returns nil if node is empty.
func nodeAffinity(node string) *v1.Affinity {
	if node == "" {
		return nil
	}
	return &v1.Affinity{NodeAffinity: &v1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
			NodeSelectorTerms: []v1.NodeSelectorTerm{{
				MatchExpressions: []v1.NodeSelectorRequirement{{
					Key:      v1.LabelHostname,
					Operator: v1.NodeSelectorOpIn,
					Values:   []string{node},
				}},
			}},
		},
	}}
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
			Affinity:     nodeAffinity(r.node),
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

var _ = Describe("GangPreempt nomination TTL", func() {
	It("reconsiders an idle node while the original victim is still terminating", func() {
		const queue, high, low = "ttl-q", "ttl-high", "ttl-low"
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		const ttlSeconds = 20
		config := gangEvictConfig + fmt.Sprintf(`configurations:
- name: allocate
  arguments:
    nominationTTLSeconds: %d
`, ttlSeconds)
		Expect(cmc.ChangeBy(applySchedulerConfig(config))).To(Succeed())
		DeferCleanup(cmc.UndoChanged)
		ctx := e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{queue},
			NodesNumLimit:      2,
			NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{
				queue: deservedCPU(2),
			},
			PriorityClasses: map[string]int32{
				high: 100,
				low:  10,
			},
		})
		DeferCleanup(e2eutil.CleanupTestContext, ctx)

		By("Filling both nodes, leaving just one preemptable worker")
		blocker := createGangJob(ctx, "ttl-blocker", queue, high, e2eutil.CPU1Mem1, 1, 1, false)
		Expect(e2eutil.WaitTasksReady(ctx, blocker, 1)).To(Succeed())
		victim := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: "ttl-victim", Queue: queue, Pri: low, Min: 1,
			Tasks: []e2eutil.TaskSpec{{
				Img: e2eutil.DefaultNginxImage, Req: e2eutil.CPU1Mem1, Min: 1, Rep: 1,
				Labels: map[string]string{schedulingv1beta1.PodPreemptable: "true"},
				// Ignore SIGTERM to keep a real releasing-resource window until
				// kubelet enforces the grace period; a grace period alone does not
				// stop nginx from exiting immediately on SIGTERM.
				Command:               "trap '' TERM; while true; do sleep 1; done",
				DefaultGracefulPeriod: ptr.To(int64(90)),
			}},
		})
		Expect(e2eutil.WaitTasksReady(ctx, victim, 1)).To(Succeed())
		original := e2eutil.GetTasksOfJob(ctx, victim)
		Expect(original).To(HaveLen(1))
		pods := ctx.Kubeclient.CoreV1().Pods(victim.Namespace)
		// Do not keep the suite waiting for the full grace period during cleanup.
		DeferCleanup(func() {
			err := pods.Delete(context.TODO(), original[0].Name, metav1.DeleteOptions{
				GracePeriodSeconds: ptr.To(int64(0)), Preconditions: &metav1.Preconditions{UID: &original[0].UID},
			})
			if !apierrors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		})
		blockerPods := e2eutil.GetTasksOfJob(ctx, blocker)
		Expect(blockerPods).To(HaveLen(1))
		spareNode := blockerPods[0].Spec.NodeName
		Expect(spareNode).NotTo(Equal(original[0].Spec.NodeName))
		// The scheduler cannot have nominated the requester before it was submitted.
		earliestExpiry := time.Now().Add(ttlSeconds * time.Second)
		requester := createGangJob(ctx, "ttl-requester", queue, high, e2eutil.CPU1Mem1, 1, 1, false)
		nomination := func(g Gomega) {
			workers := e2eutil.GetTasksOfJob(ctx, requester)
			g.Expect(workers).To(HaveLen(1))
			g.Expect(workers[0].Status.NominatedNodeName).To(Equal(original[0].Spec.NodeName))
			g.Expect(workers[0].Spec.NodeName).To(BeEmpty())
		}
		Eventually(nomination, 45*time.Second, 200*time.Millisecond).Should(Succeed())
		By("Freeing the other node while the nomination is still valid")
		e2eutil.DeleteJob(ctx, blocker)
		Eventually(func() bool {
			_, err := pods.Get(context.TODO(), blockerPods[0].Name, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, 15*time.Second, 200*time.Millisecond).Should(BeTrue())
		// Leave one polling interval of slack at the expiry boundary.
		hold := time.Until(earliestExpiry) - 500*time.Millisecond
		Expect(hold).To(BeNumerically(">", 2*time.Second), "spare node became free too late to verify the pin")
		Consistently(nomination, hold, 500*time.Millisecond).Should(Succeed())

		By("After expiry the requester can bind elsewhere before the victim exits")
		Eventually(func(g Gomega) {
			workers := e2eutil.GetTasksOfJob(ctx, requester)
			g.Expect(workers).To(HaveLen(1))
			g.Expect(workers[0].Spec.NodeName).To(Equal(spareNode))
			g.Expect(workers[0].Status.Phase).To(Equal(v1.PodRunning))
		}, 50*time.Second, time.Second).Should(Succeed())
		terminating, err := pods.Get(context.TODO(), original[0].Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(terminating.UID).To(Equal(original[0].UID))
		Expect(terminating.DeletionTimestamp).NotTo(BeNil())
	})
})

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

	It("evicts newly allocated workers before running workers in the same job", func() {
		// Stage both jobs before re-enabling allocate. With FIFO job order,
		// allocate fills the two spare slots with the older job's new workers
		// and gangpreempt must immediately take them back for the newer job.
		const queue, low, high = "bind-q", "bind-low", "bind-high"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues: []string{queue}, NodesNumLimit: 4, NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{queue: deservedCPU(4)},
			PriorityClasses:  map[string]int32{low: 10, high: 100},
		})
		victim := createGangJob(ctx, "bind-victim", queue, low, e2eutil.CPU1Mem1, 2, 2, true)
		Expect(e2eutil.WaitTasksReady(ctx, victim, 2)).To(Succeed())
		pause := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		idleConfig := strings.Replace(gangEvictConfig, "allocate, backfill, gangreclaim, gangpreempt", "enqueue", 1)
		Expect(pause.ChangeBy(applySchedulerConfig(idleConfig))).To(Succeed())
		defer func() { Expect(pause.UndoChanged()).To(Succeed()) }()
		victim.Spec.Tasks[0].Replicas = 4
		Expect(e2eutil.UpdateJob(ctx, victim)).To(Succeed())
		Expect(e2eutil.WaitTasksPending(ctx, victim, 2)).To(Succeed())
		pods := ctx.Kubeclient.CoreV1().Pods(victim.Namespace)
		before, err := pods.List(context.TODO(), metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		pending := sets.New[string]()
		running := runningPodUIDsByRole(ctx, victim, victim.Spec.Tasks[0].Name)
		for _, pod := range before.Items {
			if metav1.IsControlledBy(&pod, victim) && pod.Spec.NodeName == "" {
				pending.Insert(string(pod.UID))
			}
		}
		Expect(pending.Len()).To(Equal(2))
		Expect(running.Len()).To(Equal(2))
		requester := createGangJob(ctx, "bind-requester", queue, high, e2eutil.CPU1Mem1, 2, 2, false)
		Expect(e2eutil.WaitTasksPending(ctx, requester, 2)).To(Succeed())

		By("Resuming allocation with both jobs queued")
		config := gangEvictConfig
		for _, plugin := range []string{"priority", "gang", "drf"} {
			entry := "  - name: " + plugin + "\n"
			config = strings.Replace(config, entry, entry+"    enableJobOrder: false\n", 1)
		}
		resume := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		Expect(resume.ChangeBy(applySchedulerConfig(config))).To(Succeed())
		Expect(e2eutil.WaitTasksReady(ctx, requester, 2)).To(Succeed())
		Eventually(func(g Gomega) {
			events, err := ctx.Kubeclient.CoreV1().Events(victim.Namespace).List(context.TODO(), metav1.ListOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			evicted := sets.New[string]()
			for _, event := range events.Items {
				if event.Reason == "Evict" {
					evicted.Insert(string(event.InvolvedObject.UID))
				}
			}
			g.Expect(evicted.Intersection(pending)).To(Equal(pending))
			g.Expect(evicted.Intersection(running)).To(BeEmpty())
			after, err := pods.List(context.TODO(), metav1.ListOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			for _, pod := range after.Items {
				g.Expect(pending.Has(string(pod.UID))).To(BeFalse())
			}
			g.Expect(runningPodUIDsByRole(ctx, victim, victim.Spec.Tasks[0].Name)).To(Equal(running))
		}, time.Minute, time.Second).Should(Succeed())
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

// runningPodUIDsByRole returns the UIDs of the job's running pods in one role.
func runningPodUIDsByRole(ctx *e2eutil.TestContext, job *batchv1alpha1.Job, role string) sets.Set[string] {
	pods, err := ctx.Kubeclient.CoreV1().Pods(job.Namespace).List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	uids := sets.New[string]()
	for _, pod := range pods.Items {
		if !metav1.IsControlledBy(&pod, job) || pod.Labels[batchv1alpha1.TaskSpecKey] != role {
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
		protected := runningPodUIDsByRole(ctx, victim, "protected")
		free := runningPodUIDsByRole(ctx, victim, "free")
		Expect(protected.Len()).To(Equal(1))
		Expect(free.Len()).To(Equal(3))

		By("Creating high-priority preemptor gang (2 tasks, minAvail=2) on the full cluster")
		preemptor := createGangJob(ctx, "preemptor-gp-pdb", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting the protected task to keep running without being evicted")
		Consistently(func() sets.Set[string] {
			return runningPodUIDsByRole(ctx, victim, "protected")
		}, 30*time.Second, 2*time.Second).Should(Equal(protected),
			"the protected task must keep the same pod (an evicted pod is recreated with a new UID)")

		By("Expecting the preemptor's room to come from free tasks")
		Expect(runningPodUIDsByRole(ctx, victim, "free").Intersection(free).Len()).To(BeNumerically("<=", 1),
			"at least two free tasks must be evicted to make room for the preemptor")
	})

	// GP-PDB-2: the victim gang (minAvail=2) can lose two tasks without breaking. Its four
	// single-task roles are ordered by pod priority: protected-a, free-a, protected-b,
	// free-b. The safe bundle (the two tasks the gang can lose) is built before the PDB
	// filter runs, so it is [protected-a, free-a] and the whole bundle is [protected-b,
	// free-b]. If the filter only shrinks the safe bundle and drops the whole bundle
	// (it contains a protected task), only free-a is offered and the preemptor cannot run
	// on the full cluster. Both free tasks must be offered as safe victims.
	It("GP-PDB-2: safe eviction slots held by PDB-protected tasks go to free tasks", func() {
		const gpMidPri, gpMidPriVal = "gp-pdb-mid-pri", int32(8)
		const gpFreeAPri, gpFreeAPriVal = "gp-pdb-free-a-pri", int32(7)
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
				gpFreeAPri:     gpFreeAPriVal,
				gpMidPri:       gpMidPriVal,
			},
		})

		By("Creating low-priority gang with protected and free tasks interleaved by priority (minAvail=2)")
		victim := createMultiRoleGangJob(ctx, "victim-gp-pdb2", gpQueue, gpLowPri, e2eutil.CPU1Mem1,
			[]roleSpec{
				{name: "protected-a", replicas: 1, minAvailable: 0, priorityClass: gpProtectedPri},
				{name: "free-a", replicas: 1, minAvailable: 0, priorityClass: gpFreeAPri},
				{name: "protected-b", replicas: 1, minAvailable: 0, priorityClass: gpMidPri},
				{name: "free-b", replicas: 1, minAvailable: 0, priorityClass: gpLowPri},
			}, 2, true)
		err := e2eutil.WaitTasksReady(ctx, victim, 4)
		Expect(err).NotTo(HaveOccurred())

		By("Protecting both protected tasks with PDBs")
		createRolePDB(ctx, "victim-gp-pdb2-protected-a", victim, "protected-a", 1)
		createRolePDB(ctx, "victim-gp-pdb2-protected-b", victim, "protected-b", 1)
		protected := runningPodUIDsByRole(ctx, victim, "protected-a").Union(runningPodUIDsByRole(ctx, victim, "protected-b"))
		free := runningPodUIDsByRole(ctx, victim, "free-a").Union(runningPodUIDsByRole(ctx, victim, "free-b"))
		Expect(protected.Len()).To(Equal(2))
		Expect(free.Len()).To(Equal(2))

		By("Creating high-priority preemptor gang (2 tasks, minAvail=2) on the full cluster")
		preemptor := createGangJob(ctx, "preemptor-gp-pdb2", gpQueue, gpHighPri, e2eutil.CPU1Mem1, 2, 2, false)
		err = e2eutil.WaitTasksReady(ctx, preemptor, 2)
		Expect(err).NotTo(HaveOccurred())

		By("Expecting both free tasks to be evicted")
		runningFree := runningPodUIDsByRole(ctx, victim, "free-a").Union(runningPodUIDsByRole(ctx, victim, "free-b"))
		Expect(runningFree.Intersection(free).Len()).To(BeZero(),
			"both free tasks must be evicted to make room for the preemptor")

		By("Expecting the protected tasks to keep running without being evicted")
		Consistently(func() sets.Set[string] {
			return runningPodUIDsByRole(ctx, victim, "protected-a").Union(runningPodUIDsByRole(ctx, victim, "protected-b"))
		}, 30*time.Second, 2*time.Second).Should(Equal(protected),
			"protected tasks must keep the same pods (an evicted pod is recreated with a new UID)")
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

// ── minimal victim selection ────────────────────────────────────────────

// schedulableWorkers returns the names of the first n untainted nodes, sorted by name.
func schedulableWorkers(ctx *e2eutil.TestContext, n int) []string {
	nodes, err := ctx.Kubeclient.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	names := []string{}
	for _, node := range nodes.Items {
		if len(node.Spec.Taints) == 0 && !node.Spec.Unschedulable {
			names = append(names, node.Name)
		}
	}
	sort.Strings(names)
	Expect(len(names)).To(BeNumerically(">=", n), "need at least %d untainted nodes", n)
	return names[:n]
}

// evictedRoles returns the roles of victim whose original pod (by UID) is no longer running.
func evictedRoles(ctx *e2eutil.TestContext, victim *batchv1alpha1.Job, before map[string]sets.Set[string]) []string {
	roles := []string{}
	for role, uids := range before {
		if runningPodUIDsByRole(ctx, victim, role).Intersection(uids).Len() < uids.Len() {
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	return roles
}

var _ = Describe("GangEvict Minimal Victims E2E Test", func() {
	const (
		mvHighPri    = "mv-high-pri"
		mvHighPriVal = int32(100)
		mvLowPri     = "mv-low-pri"
		mvLowPriVal  = int32(10)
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

	// priorityClasses returns the preemptor and victim job classes plus mv-p1..mv-pN, the
	// per-role classes that order the victims (mv-p1 lowest).
	priorityClasses := func(n int) map[string]int32 {
		classes := map[string]int32{mvHighPri: mvHighPriVal, mvLowPri: mvLowPriVal}
		for i := 1; i <= n; i++ {
			classes[fmt.Sprintf("mv-p%d", i)] = int32(i)
		}
		return classes
	}

	// victimRoles builds one single-pod role per entry of nodes, named r1, r2, ... and ordered
	// by pod priority in that order, so r1 is the first eviction candidate.
	victimRoles := func(nodes []string) []roleSpec {
		roles := []roleSpec{}
		for i, node := range nodes {
			roles = append(roles, roleSpec{name: fmt.Sprintf("r%d", i+1), replicas: 1, minAvailable: 0, priorityClass: fmt.Sprintf("mv-p%d", i+1), node: node})
		}
		return roles
	}

	snapshot := func(victim *batchv1alpha1.Job, roles []roleSpec) map[string]sets.Set[string] {
		before := map[string]sets.Set[string]{}
		for _, r := range roles {
			before[r.name] = runningPodUIDsByRole(ctx, victim, r.name)
			Expect(before[r.name].Len()).To(Equal(1), "role %s should be running", r.name)
		}
		return before
	}

	// MV-1: 4 nodes with 2 CPU free each, filled by 8 one-CPU victims of one gang (minAvail=1)
	// ordered r1..r8 and placed round-robin, so r1 and r5 share the first node. A 2-CPU
	// preemptor fits on a node only once both its victims are evicted. The fewest victims are
	// r1 and r5: victims are added in order until the preemptor fits (r1..r5), then those on
	// nodes the preemptor does not use are dropped. Master evicts the whole safe bundle (r1..r7).
	It("MV-1: gangpreempt evicts only the victims on the node the preemptor uses", func() {
		const queue = "mv1-q"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{queue},
			NodesNumLimit:      4,
			NodesResourceLimit: v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
			DeservedResource:   map[string]v1.ResourceList{queue: deservedCPU(8)},
			PriorityClasses:    priorityClasses(8),
		})
		w := schedulableWorkers(ctx, 4)
		roles := victimRoles([]string{w[0], w[1], w[2], w[3], w[0], w[1], w[2], w[3]})

		victim := createMultiRoleGangJob(ctx, "victim-mv1", queue, mvLowPri, e2eutil.CPU1Mem1, roles, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, victim, 8)).To(Succeed())
		before := snapshot(victim, roles)

		preemptor := createGangJob(ctx, "preemptor-mv1", queue, mvHighPri,
			v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")}, 1, 1, false)
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).To(Succeed())

		Consistently(func() []string { return evictedRoles(ctx, victim, before) }, 20*time.Second, 2*time.Second).
			Should(Equal([]string{"r1", "r5"}))
	})

	// MV-2: one node with 2 CPU free, filled by 4 half-CPU victims of one gang (minAvail=1), so
	// the safe bundle is r1..r3. A preemptor needing n half-CPUs must evict exactly r1..rn, not
	// the whole safe bundle. Sizes stay within 2 CPU per node so the placeholders can be set up
	// on CI runners, whose kind nodes have less than 4 CPU free.
	DescribeTable("MV-2: gangpreempt evicts only as many victims as the preemptor needs on a single node",
		func(n int) {
			queue := fmt.Sprintf("mv2-%d-q", n)
			ctx = e2eutil.InitTestContext(e2eutil.Options{
				Queues:             []string{queue},
				NodesNumLimit:      1,
				NodesResourceLimit: v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
				DeservedResource:   map[string]v1.ResourceList{queue: deservedCPU(2)},
				PriorityClasses:    priorityClasses(4),
			})
			roles := victimRoles([]string{"", "", "", ""})

			halfCPU := v1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("512Mi")}
			victim := createMultiRoleGangJob(ctx, "victim-mv2", queue, mvLowPri, halfCPU, roles, 1, true)
			Expect(e2eutil.WaitTasksReady(ctx, victim, 4)).To(Succeed())
			Expect(nodesOfRunningPods(ctx, victim).Len()).To(Equal(1),
				"all victims must share the single node left free by the placeholders")
			before := snapshot(victim, roles)

			cpu := resource.NewMilliQuantity(int64(500*n), resource.DecimalSI)
			mem := resource.NewQuantity(int64(512*n)<<20, resource.BinarySI)
			preemptor := createGangJob(ctx, "preemptor-mv2", queue, mvHighPri, v1.ResourceList{"cpu": *cpu, "memory": *mem}, 1, 1, false)
			Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).To(Succeed())

			expected := []string{}
			for i := 1; i <= n; i++ {
				expected = append(expected, fmt.Sprintf("r%d", i))
			}
			Consistently(func() []string { return evictedRoles(ctx, victim, before) }, 20*time.Second, 2*time.Second).
				Should(Equal(expected))
		},
		Entry("preemptor needs 0.5 CPU", 1),
		Entry("preemptor needs 1 CPU", 2),
		Entry("preemptor needs 1.5 CPU", 3),
	)

	// MV-3: same layout as MV-1, but the victims run in another queue above its deserved share
	// and are reclaimed by gangreclaim. r1 and r5 are enough; master evicts all 6 reclaimable
	// victims.
	It("MV-3: gangreclaim evicts only the victims on the node the reclaimer uses", func() {
		const reclaimerQueue, victimQueue = "mv3-q1", "mv3-q2"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{reclaimerQueue, victimQueue},
			NodesNumLimit:      4,
			NodesResourceLimit: v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
			// The victim queue may only be reclaimed down to its deserved 2 CPU, so 6 victims
			// (r1..r6) are reclaimable, including r1 and r5 on the first node.
			DeservedResource: map[string]v1.ResourceList{
				reclaimerQueue: deservedCPU(6),
				victimQueue:    deservedCPU(2),
			},
			PriorityClasses: priorityClasses(8),
		})
		w := schedulableWorkers(ctx, 4)
		roles := victimRoles([]string{w[0], w[1], w[2], w[3], w[0], w[1], w[2], w[3]})

		victim := createMultiRoleGangJob(ctx, "victim-mv3", victimQueue, mvLowPri, e2eutil.CPU1Mem1, roles, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, victim, 8)).To(Succeed())
		before := snapshot(victim, roles)

		reclaimer := createGangJob(ctx, "reclaimer-mv3", reclaimerQueue, mvLowPri,
			v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")}, 1, 1, false)
		Expect(e2eutil.WaitTasksReady(ctx, reclaimer, 1)).To(Succeed())

		Consistently(func() []string { return evictedRoles(ctx, victim, before) }, 20*time.Second, 2*time.Second).
			Should(Equal([]string{"r1", "r5"}))
	})

	// MV-4: the queue is at its 5-CPU capability. 3 nodes with 2 CPU free each hold 5 one-CPU
	// victims: r1 on the first node (which keeps 1 CPU free), r2 and r4 on the second, r3 and r5
	// on the third. The 2-CPU preemptor fits on the first node once r1 is evicted, but the queue
	// also needs 2 CPU freed, so a victim on another node is needed too. r1 and r2 are enough;
	// dropping r2 because it is not on the first node would leave the queue over its capability,
	// which the re-simulation after pruning catches. Master evicts the whole safe bundle (r1..r4).
	It("MV-4: gangpreempt keeps an off-node victim that frees queue quota", func() {
		const queue = "mv4-q"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{queue},
			NodesNumLimit:      3,
			NodesResourceLimit: v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
			DeservedResource:   map[string]v1.ResourceList{queue: deservedCPU(5)},
			CapabilityResource: map[string]v1.ResourceList{queue: deservedCPU(5)},
			PriorityClasses:    priorityClasses(5),
		})
		w := schedulableWorkers(ctx, 3)
		roles := victimRoles([]string{w[0], w[1], w[2], w[1], w[2]})

		victim := createMultiRoleGangJob(ctx, "victim-mv4", queue, mvLowPri, e2eutil.CPU1Mem1, roles, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, victim, 5)).To(Succeed())
		before := snapshot(victim, roles)

		preemptor := createGangJob(ctx, "preemptor-mv4", queue, mvHighPri,
			v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")}, 1, 1, false)
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).To(Succeed())

		Consistently(func() []string { return evictedRoles(ctx, victim, before) }, 20*time.Second, 2*time.Second).
			Should(Equal([]string{"r1", "r2"}))
	})

	// MV-5: the queue is at its 2-CPU capability. Of 3 nodes with 2 CPU free each, the first is
	// left empty and the other two hold one 1-CPU victim each. The 2-CPU preemptor fits on the
	// empty node without evicting anything there, but the queue needs 2 CPU freed, so both
	// victims must be evicted even though the preemptor runs on neither of their nodes.
	It("MV-5: gangpreempt evicts victims on other nodes only to free queue quota", func() {
		const queue = "mv5-q"
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues:             []string{queue},
			NodesNumLimit:      3,
			NodesResourceLimit: v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
			DeservedResource:   map[string]v1.ResourceList{queue: deservedCPU(2)},
			CapabilityResource: map[string]v1.ResourceList{queue: deservedCPU(2)},
			PriorityClasses:    priorityClasses(2),
		})
		w := schedulableWorkers(ctx, 3)
		roles := victimRoles([]string{w[1], w[2]})

		victim := createMultiRoleGangJob(ctx, "victim-mv5", queue, mvLowPri, e2eutil.CPU1Mem1, roles, 1, true)
		Expect(e2eutil.WaitTasksReady(ctx, victim, 2)).To(Succeed())
		before := snapshot(victim, roles)

		preemptor := createGangJob(ctx, "preemptor-mv5", queue, mvHighPri,
			v1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")}, 1, 1, false)
		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).To(Succeed())

		Consistently(func() []string { return evictedRoles(ctx, victim, before) }, 20*time.Second, 2*time.Second).
			Should(Equal([]string{"r1", "r2"}))
	})
})

var _ = Describe("Scheduler preemption retry budget E2E Test", func() {
	var ctx *e2eutil.TestContext
	var cmc *e2eutil.ConfigMapCase
	BeforeEach(func() {
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		Expect(cmc.ChangeBy(applySchedulerConfig(gangEvictConfig))).To(Succeed())
		ctx = e2eutil.InitTestContext(e2eutil.Options{
			Queues: []string{"retry-q"}, NodesNumLimit: 4, NodesResourceLimit: e2eutil.CPU1Mem1,
			DeservedResource: map[string]v1.ResourceList{"retry-q": deservedCPU(4)},
			PriorityClasses:  map[string]int32{"retry-low": 10, "retry-high": 100},
		})
	})
	AfterEach(func() {
		if ctx != nil {
			e2eutil.CleanupTestContext(ctx)
		}
		if cmc != nil {
			Expect(cmc.UndoChanged()).To(Succeed())
		}
	})
	It("scheduler preemptions preserve retries while an external deletion still restarts the Job", func() {
		victim := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name:     "retry-victim",
			Queue:    "retry-q",
			Pri:      "retry-low",
			Min:      2,
			MaxRetry: 3,
			Policies: []batchv1alpha1.LifecyclePolicy{{Event: bus.PodEvictedEvent, Action: bus.RestartJobAction}},
			Tasks: []e2eutil.TaskSpec{{
				Img:    e2eutil.DefaultNginxImage,
				Req:    e2eutil.CPU1Mem1,
				Min:    2,
				Rep:    4,
				Labels: map[string]string{schedulingv1beta1.PodPreemptable: "true"},
			}},
		})
		role := victim.Spec.Tasks[0].Name
		Expect(e2eutil.WaitTasksReady(ctx, victim, 4)).To(Succeed())
		for wave := int32(0); wave <= victim.Spec.MaxRetry; wave++ {
			By(fmt.Sprintf("Preempting two of four workers in round %d", wave+1))
			original := runningPodUIDsByRole(ctx, victim, role)
			Expect(original.Len()).To(Equal(4))
			requester := createGangJob(ctx, fmt.Sprintf("retry-high-%d", wave), "retry-q", "retry-high", e2eutil.CPU1Mem1, 2, 2, false)
			Expect(e2eutil.WaitTasksReady(ctx, requester, 2)).To(Succeed())
			Eventually(func(g Gomega) {
				events, err := ctx.Kubeclient.CoreV1().Events(ctx.Namespace).List(context.TODO(), metav1.ListOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				evicted := sets.New[string]()
				for _, event := range events.Items {
					if event.Reason == "Evict" && original.Has(string(event.InvolvedObject.UID)) {
						evicted.Insert(string(event.InvolvedObject.UID))
					}
				}
				g.Expect(evicted.Len()).To(Equal(2))
			}, 30*time.Second, time.Second).Should(Succeed())
			e2eutil.DeleteJob(ctx, requester)
			By("Checking RestartJob also replaced the two workers that were not preempted")
			Eventually(func(g Gomega) {
				workers := runningPodUIDsByRole(ctx, victim, role)
				g.Expect(workers.Len()).To(Equal(4))
				g.Expect(workers.Intersection(original)).To(BeEmpty())
			}, 2*time.Minute, time.Second).Should(Succeed())
			Consistently(func(g Gomega) {
				current, err := ctx.Vcclient.BatchV1alpha1().Jobs(ctx.Namespace).Get(context.TODO(), victim.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(current.Status.RetryCount).To(Equal(int32(0)))
				g.Expect(current.Status.State.Phase).NotTo(Equal(batchv1alpha1.Failed))
			}, 3*time.Second, time.Second).Should(Succeed())
		}
		By("An external deletion still consumes one retry")
		pods, err := ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).List(context.TODO(), metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		for _, pod := range pods.Items {
			if metav1.IsControlledBy(&pod, victim) && pod.DeletionTimestamp == nil && pod.Status.Phase == v1.PodRunning {
				Expect(ctx.Kubeclient.CoreV1().Pods(ctx.Namespace).Delete(context.TODO(), pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})).To(Succeed())
				break
			}
		}
		Eventually(func() (int32, error) {
			current, err := ctx.Vcclient.BatchV1alpha1().Jobs(ctx.Namespace).Get(context.TODO(), victim.Name, metav1.GetOptions{})
			if err != nil {
				return -1, err
			}
			return current.Status.RetryCount, nil
		}, 60*time.Second, time.Second).Should(Equal(int32(1)))
	})
})
