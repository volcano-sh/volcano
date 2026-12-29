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

package schedulingaction

import (
	"context"
	"fmt"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	e2eutil "volcano.sh/volcano/test/e2e/util"
)

// crossquota e2e coverage notes:
//
//   - The CI kind cluster has no GPU hardware, so each case turns an
//     ordinary worker into a "GPU node" by patching node status with the
//     extended resource volcano.sh/fake-gpu. kubelet does not manage
//     extended resources, so the patch persists, and CPU-only test pods
//     run on the node exactly as on any other node.
//   - Every case configures the plugin's label selector and all test pods
//     carry the matching label. This keeps daemonset pods running on the
//     node (kube-proxy, kindnet, ...) out of crossquota's usage
//     accounting, making "exactly N pods run" assertions deterministic.
//   - crossQuotaWeight is set to 0 so the plugin registers no node-order
//     function; these cases verify predicate (quota enforcement) behavior
//     only. Scoring behavior is covered by unit tests.
//   - The full scheduler config is replaced with a raw YAML string (same
//     pattern as gangevict.go) because the nested label-selector argument
//     cannot be expressed through e2eutil's PluginOption.Arguments.
//   - Pipelined-task accounting is intentionally not covered here: it
//     needs a multi-step preemption choreography that is hard to make
//     deterministic in a real cluster and is covered by unit tests.

const (
	// fakeGPUResource is an extended resource patched into node status to
	// make an ordinary worker look like a GPU node to the crossquota
	// plugin. No pod ever requests it, so kubelet never rejects a pod.
	fakeGPUResource = "volcano.sh/fake-gpu"

	// crossquotaE2ELabel is matched by the label selector configured in
	// every case; only pods carrying it are quota-controlled.
	crossquotaE2ELabel = "crossquota-e2e"

	// shortTaskName is the explicit task name for every job below.
	//
	// It must stay short: the job controller names pods
	// <job-name>-<task-name>-<index>, and an unnamed task defaults to
	// <job-name>-task-<i>, so the job name ends up duplicated in the pod
	// name. With descriptive job names like "crossquota-annotation-override"
	// that default exceeds the 63-byte DNS label limit and the job
	// validating admission rejects the whole VCJob create.
	shortTaskName = "cq-task"
)

// crossquotaConfigTpl is the standard e2e scheduler config (same actions
// and plugins as installer/volcano-development.yaml) plus the crossquota
// plugin appended to the second tier. The %s slot receives per-case
// quota arguments, indented by six spaces to stay under `arguments:`.
const crossquotaConfigTpl = `actions: "enqueue, allocate, backfill"
tiers:
- plugins:
  - name: priority
  - name: gang
    enablePreemptable: false
  - name: conformance
- plugins:
  - name: overcommit
  - name: drf
    enablePreemptable: false
  - name: predicates
  - name: proportion
  - name: nodeorder
  - name: binpack
  - name: crossquota
    arguments:
      gpu-resource-names: "%s"
      quota-resources: "cpu"
      crossQuotaWeight: 0
      label-selector:
        matchLabels:
          %s: "true"
%s
`

// applyCrossquotaConfig returns a ChangeBy-compatible function that
// replaces the scheduler ConfigMap with the given YAML config, restoring
// the previous value on undo (same pattern as gangevict.go).
func applyCrossquotaConfig(config string) func(data map[string]string) (bool, map[string]string) {
	return func(data map[string]string) (bool, map[string]string) {
		const key = "volcano-scheduler-ci.conf"
		old := data[key]
		data[key] = config
		return true, map[string]string{key: old}
	}
}

// crossquotaTestConfig builds a full scheduler config with the crossquota
// plugin enabled for the fake GPU resource and the e2e label selector,
// plus extraArgs (e.g. quota.cpu) indented under the plugin arguments.
func crossquotaTestConfig(extraArgs string) string {
	return fmt.Sprintf(crossquotaConfigTpl, fakeGPUResource, crossquotaE2ELabel, extraArgs)
}

// pickWorkerNode returns a ready, schedulable worker node with at least 3
// allocatable CPUs (enough to run the quota-limited pods regardless of
// the small absolute quotas used by the cases). Control-plane nodes are
// skipped so volcano components running there are never affected.
func pickWorkerNode(ctx *e2eutil.TestContext) string {
	nodes, err := ctx.Kubeclient.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.Unschedulable || !e2eutil.IsNodeReady(node) {
			continue
		}
		if _, isControlPlane := node.Labels["node-role.kubernetes.io/control-plane"]; isControlPlane {
			continue
		}
		if _, isMaster := node.Labels["node-role.kubernetes.io/master"]; isMaster {
			continue
		}
		if cpu, found := node.Status.Allocatable[corev1.ResourceCPU]; found && cpu.MilliValue() >= 3000 {
			return node.Name
		}
	}

	ginkgo.Fail("no ready worker node with >= 3 allocatable CPUs found for crossquota e2e test")
	return ""
}

// addFakeGPUCapacity patches node status so the node is detected as a GPU
// node by the crossquota plugin, and verifies the patch persisted.
func addFakeGPUCapacity(ctx *e2eutil.TestContext, nodeName string) {
	patch := fmt.Sprintf(`{"status":{"capacity":{"%s":"1"},"allocatable":{"%s":"1"}}}`, fakeGPUResource, fakeGPUResource)
	_, err := ctx.Kubeclient.CoreV1().Nodes().Patch(context.TODO(), nodeName,
		k8stypes.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to patch node %s with fake GPU resource", nodeName)

	// Fail fast if kubelet reconciled the patch away: without the fake GPU
	// resource the plugin would not recognize the node and every case below
	// would silently degrade to a no-op that passes on a broken plugin only
	// because WaitTasksPending would also see no scheduled pods... except
	// the "should run" assertions, which would fail. Make the root cause
	// explicit instead.
	node, err := ctx.Kubeclient.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	quantity, found := node.Status.Allocatable[fakeGPUResource]
	gomega.Expect(found).To(gomega.BeTrue(),
		"fake GPU resource %s did not persist on node %s; the node cannot be detected as a GPU node", fakeGPUResource, nodeName)
	gomega.Expect(quantity.Cmp(resource.MustParse("0"))).To(gomega.BeNumerically(">", 0))
}

// removeFakeGPUCapacity removes the fake GPU resource from node status.
func removeFakeGPUCapacity(ctx *e2eutil.TestContext, nodeName string) {
	patch := fmt.Sprintf(`{"status":{"capacity":{"%s":null},"allocatable":{"%s":null}}}`, fakeGPUResource, fakeGPUResource)
	_, err := ctx.Kubeclient.CoreV1().Nodes().Patch(context.TODO(), nodeName,
		k8stypes.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to remove fake GPU resource from node %s", nodeName)
}

// addCrossquotaAnnotation sets a node annotation consumed by the
// crossquota plugin (e.g. quota override for a specific node).
func addCrossquotaAnnotation(ctx *e2eutil.TestContext, nodeName, key, value string) {
	patch := fmt.Sprintf(`{"metadata":{"annotations":{"%s":"%s"}}}`, key, value)
	_, err := ctx.Kubeclient.CoreV1().Nodes().Patch(context.TODO(), nodeName,
		k8stypes.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to annotate node %s with %s=%s", nodeName, key, value)
}

// removeCrossquotaAnnotation removes a crossquota annotation from a node.
func removeCrossquotaAnnotation(ctx *e2eutil.TestContext, nodeName, key string) {
	patch := fmt.Sprintf(`{"metadata":{"annotations":{"%s":null}}}`, key)
	_, err := ctx.Kubeclient.CoreV1().Nodes().Patch(context.TODO(), nodeName,
		k8stypes.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to remove annotation %s from node %s", key, nodeName)
}

// pinnedToNode returns a node affinity that restricts a task to nodeName,
// the same technique used by the predicates e2e tests. Pinning is what
// makes quota rejection observable: without it, pods rejected by the quota
// would simply schedule on one of the other three workers.
func pinnedToNode(nodeName string) *corev1.Affinity {
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchFields: []corev1.NodeSelectorRequirement{
							{
								Key:      e2eutil.NodeFieldSelectorKeyNodeName,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{nodeName},
							},
						},
					},
				},
			},
		},
	}
}

var _ = ginkgo.Describe("Crossquota Plugin E2E Test", func() {
	halfCPU := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
	quotaLabels := map[string]string{crossquotaE2ELabel: "true"}

	ginkgo.It("should cap CPU usage of non-GPU pods on GPU nodes by absolute quota", func() {
		ctx := e2eutil.InitTestContext(e2eutil.Options{})
		defer e2eutil.CleanupTestContext(ctx)

		nodeName := pickWorkerNode(ctx)
		addFakeGPUCapacity(ctx, nodeName)
		defer removeFakeGPUCapacity(ctx, nodeName)

		// quota.cpu "1" allows exactly two 500m pods.
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		err := cmc.ChangeBy(applyCrossquotaConfig(crossquotaTestConfig(`      quota.cpu: "1"`)))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = cmc.UndoChanged() }()

		job := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: "crossquota-absolute-quota",
			Tasks: []e2eutil.TaskSpec{
				{
					Name:     shortTaskName,
					Img:      e2eutil.DefaultNginxImage,
					Req:      halfCPU,
					Min:      2,
					Rep:      4,
					Labels:   quotaLabels,
					Affinity: pinnedToNode(nodeName),
				},
			},
		})

		err = e2eutil.WaitTasksReady(ctx, job, 2)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"exactly 2 tasks (2x500m) should run within the 1-core quota on node %s", nodeName)
		err = e2eutil.WaitTasksPending(ctx, job, 2)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"the remaining 2 tasks should stay pending, blocked by the quota on node %s", nodeName)
	})

	ginkgo.It("should completely ban CPU usage when quota percentage is 0", func() {
		ctx := e2eutil.InitTestContext(e2eutil.Options{})
		defer e2eutil.CleanupTestContext(ctx)

		nodeName := pickWorkerNode(ctx)
		addFakeGPUCapacity(ctx, nodeName)
		defer removeFakeGPUCapacity(ctx, nodeName)

		// A percentage of 0 means the resource is completely banned for
		// quota-controlled pods, regardless of the node's allocatable CPU.
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		err := cmc.ChangeBy(applyCrossquotaConfig(crossquotaTestConfig(`      quota-percentage.cpu: "0"`)))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = cmc.UndoChanged() }()

		job := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: "crossquota-zero-percentage",
			Tasks: []e2eutil.TaskSpec{
				{
					Name:     shortTaskName,
					Img:      e2eutil.DefaultNginxImage,
					Req:      halfCPU,
					Min:      1,
					Rep:      2,
					Labels:   quotaLabels,
					Affinity: pinnedToNode(nodeName),
				},
			},
		})

		// Both pods must stay pending: the quota is 0, so no quota-controlled
		// pod can run on the GPU node at all. With Rep=2, "2 pending" also
		// implies zero running.
		err = e2eutil.WaitTasksPending(ctx, job, 2)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"no task should run on node %s when quota-percentage.cpu is 0", nodeName)
	})

	ginkgo.It("should only enforce quota on pods matching the label selector", func() {
		ctx := e2eutil.InitTestContext(e2eutil.Options{})
		defer e2eutil.CleanupTestContext(ctx)

		nodeName := pickWorkerNode(ctx)
		addFakeGPUCapacity(ctx, nodeName)
		defer removeFakeGPUCapacity(ctx, nodeName)

		// quota.cpu "0" bans every pod matching the label selector; pods
		// without the label are exempt and must still run on the same node.
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		err := cmc.ChangeBy(applyCrossquotaConfig(crossquotaTestConfig(`      quota.cpu: "0"`)))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = cmc.UndoChanged() }()

		controlledJob := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: "crossquota-controlled",
			Tasks: []e2eutil.TaskSpec{
				{
					Name:     shortTaskName,
					Img:      e2eutil.DefaultNginxImage,
					Req:      halfCPU,
					Min:      1,
					Rep:      1,
					Labels:   quotaLabels,
					Affinity: pinnedToNode(nodeName),
				},
			},
		})

		exemptJob := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: "crossquota-exempt",
			Tasks: []e2eutil.TaskSpec{
				{
					Name:     shortTaskName,
					Img:      e2eutil.DefaultNginxImage,
					Req:      halfCPU,
					Min:      1,
					Rep:      1,
					Affinity: pinnedToNode(nodeName),
				},
			},
		})

		// The matching pod is blocked by the zero quota...
		err = e2eutil.WaitJobPending(ctx, controlledJob)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"pods matching the label selector should be blocked by the quota on node %s", nodeName)

		// ...while the non-matching pod on the same node runs freely. This is
		// the end-to-end proof that the selector exempts pods from the
		// predicate (scoring consistency is covered by unit tests).
		err = e2eutil.WaitJobReady(ctx, exemptJob)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"pods not matching the label selector should be exempt from the quota on node %s", nodeName)
	})

	ginkgo.It("should let node annotation override the plugin quota argument", func() {
		ctx := e2eutil.InitTestContext(e2eutil.Options{})
		defer e2eutil.CleanupTestContext(ctx)

		nodeName := pickWorkerNode(ctx)
		addFakeGPUCapacity(ctx, nodeName)
		defer removeFakeGPUCapacity(ctx, nodeName)

		// The plugin argument alone (8 cores) would let all 4 pods run; the
		// node annotation (1 core) must win and allow only 2 of them.
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		err := cmc.ChangeBy(applyCrossquotaConfig(crossquotaTestConfig(`      quota.cpu: "8"`)))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = cmc.UndoChanged() }()

		addCrossquotaAnnotation(ctx, nodeName, "volcano.sh/crossquota-cpu", "1")
		defer removeCrossquotaAnnotation(ctx, nodeName, "volcano.sh/crossquota-cpu")

		job := e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
			Name: "crossquota-annotation-override",
			Tasks: []e2eutil.TaskSpec{
				{
					Name:     shortTaskName,
					Img:      e2eutil.DefaultNginxImage,
					Req:      halfCPU,
					Min:      2,
					Rep:      4,
					Labels:   quotaLabels,
					Affinity: pinnedToNode(nodeName),
				},
			},
		})

		err = e2eutil.WaitTasksReady(ctx, job, 2)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"exactly 2 tasks should run under the annotation quota (1 core), not the plugin argument (8 cores)")
		err = e2eutil.WaitTasksPending(ctx, job, 2)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(),
			"the remaining 2 tasks should stay pending under the annotation quota on node %s", nodeName)
	})
})
