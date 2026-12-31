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

package schedulingbase

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"

	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

var _ = Describe("Scheduler node selector cache", Serial, func() {
	It("blocks new placements while a node drains and schedules again when it matches", func(ctx context.Context) {
		nodes, err := e2eutil.KubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred(), "the e2e kubeconfig must point to a running Kubernetes cluster")
		var workers []v1.Node
		for _, node := range nodes.Items {
			if e2eutil.IsNodeReady(&node) && !node.Spec.Unschedulable && len(node.Spec.Taints) == 0 && node.Labels[v1.LabelHostname] != "" {
				workers = append(workers, node)
				if len(workers) == 2 {
					break
				}
			}
		}
		Expect(workers).NotTo(BeEmpty(), "need a ready, untainted node")

		test := e2eutil.InitTestContext(e2eutil.Options{})
		DeferCleanup(func(ctx context.Context) {
			Expect(test.Kubeclient.CoreV1().Namespaces().Delete(ctx, test.Namespace, metav1.DeleteOptions{})).To(Succeed())
			Expect(wait.PollUntilContextTimeout(ctx, time.Second, e2eutil.TwoMinute, true, e2eutil.NamespaceNotExist(test))).To(Succeed())
		})

		// Patch only this spec's unique label, leaving pre-existing labels untouched.
		key := "e2e.volcano.sh/selector-" + test.Namespace
		setRole := func(ctx context.Context, node string, value *string) {
			patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]*string{key: value}}})
			Expect(err).NotTo(HaveOccurred())
			_, err = test.Kubeclient.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, patch, metav1.PatchOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		for _, node := range workers {
			Expect(node.Labels).NotTo(HaveKey(key))
			setRole(ctx, node.Name, ptr.To("training"))
			DeferCleanup(setRole, node.Name, (*string)(nil))
		}

		scheduler := "selector-" + test.Namespace
		startSelectorScheduler(ctx, scheduler, key+":training")
		// With zero nodes, allocation stops before producing a fit error. Read
		// the latest snapshot from this spec's scheduler for both cluster sizes.
		nodeCount := regexp.MustCompile(`\bNodeNum=(\d+)\b`)
		expectSnapshot := func(count int) {
			Eventually(func() (string, error) {
				logs, err := e2eutil.KubeClient.CoreV1().Pods(e2eutil.VolcanoNamespace()).GetLogs(scheduler, &v1.PodLogOptions{
					TailLines: ptr.To(int64(100)),
				}).DoRaw(ctx)
				if err != nil {
					return "", err
				}
				matches := nodeCount.FindAllSubmatch(logs, -1)
				if len(matches) == 0 {
					return "", nil
				}
				return string(matches[len(matches)-1][1]), nil
			}, e2eutil.OneMinute, time.Second).Should(Equal(strconv.Itoa(count)), "scheduler snapshot node count")
		}
		createPod := func(name string, node v1.Node) *v1.Pod {
			_, err := test.Vcclient.SchedulingV1beta1().PodGroups(test.Namespace).Create(ctx, &scheduling.PodGroup{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: test.Namespace},
				Spec:       scheduling.PodGroupSpec{MinMember: 1, Queue: e2eutil.DefaultQueue},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			return e2eutil.CreatePod(test, e2eutil.PodSpec{
				Name: name, SchedulerName: scheduler,
				Image: e2eutil.DefaultBusyBoxImage, Command: []string{"sleep", "600"},
				Req: e2eutil.CPUResource("10m"), TerminationGracePeriodSeconds: ptr.To(int64(1)),
				Annotations: map[string]string{scheduling.KubeGroupNameAnnotationKey: name},
				// Pin by hostname, independent of the scheduler's changing selector.
				NodeSelector: map[string]string{v1.LabelHostname: node.Labels[v1.LabelHostname]},
			})
		}
		pods := test.Kubeclient.CoreV1().Pods(test.Namespace)
		getPod := func(name string) *v1.Pod {
			pod, err := pods.Get(ctx, name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return pod
		}

		target := workers[0]
		By("removing an idle node immediately and adding it back when it matches")
		expectSnapshot(len(workers))
		setRole(ctx, target.Name, ptr.To("serving"))
		expectSnapshot(len(workers) - 1)
		setRole(ctx, target.Name, ptr.To("training"))
		expectSnapshot(len(workers))

		By("placing a pod on a matching node")
		busy := createPod("busy", target)
		Expect(e2eutil.WaitPodReady(test, busy)).To(Succeed())
		Expect(getPod(busy.Name).Spec.NodeName).To(Equal(target.Name))

		By("excluding the busy node while retaining its running pod")
		setRole(ctx, target.Name, ptr.To("serving"))
		if len(workers) == 2 {
			other := createPod("other", workers[1])
			Expect(e2eutil.WaitPodReady(test, other)).To(Succeed())
			Expect(getPod(other.Name).Spec.NodeName).To(Equal(workers[1].Name))
		}
		blocked := createPod("blocked", target)
		rejection := func() string {
			pod := getPod(blocked.Name)
			Expect(pod.Spec.NodeName).To(BeEmpty())
			for _, condition := range pod.Status.Conditions {
				if condition.Type == v1.PodScheduled && condition.Status == v1.ConditionFalse && condition.Reason == v1.PodReasonUnschedulable {
					return condition.Message
				}
			}
			return ""
		}
		Eventually(rejection, e2eutil.OneMinute, time.Second).Should(ContainSubstring("node does not match the scheduler node selector"))
		current := getPod(busy.Name)
		Expect(current.UID).To(Equal(busy.UID))
		Expect(current.Status.Phase).To(Equal(v1.PodRunning))
		Expect(current.DeletionTimestamp).To(BeNil())

		By("observing the smaller scheduling snapshot after the last managed pod leaves")
		e2eutil.DeletePod(test, busy)
		Expect(e2eutil.WaitPodGone(test, busy.Name, test.Namespace)).To(Succeed())
		expectSnapshot(len(workers) - 1)
		Expect(getPod(blocked.Name).Spec.NodeName).To(BeEmpty())

		By("scheduling the same blocked pod after the node matches again")
		setRole(ctx, target.Name, ptr.To("training"))
		Expect(e2eutil.WaitPodReady(test, blocked)).To(Succeed())
		current = getPod(blocked.Name)
		Expect(current.UID).To(Equal(blocked.UID))
		Expect(current.Spec.NodeName).To(Equal(target.Name))
	})
})

// Run the installed scheduler image under a private name so the deployment and
// workloads handled by the cluster's normal scheduler keep their configuration.
func startSelectorScheduler(ctx context.Context, name, selector string) {
	ns := e2eutil.VolcanoNamespace()
	deployments, err := e2eutil.KubeClient.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{LabelSelector: "app=volcano-scheduler"})
	Expect(err).NotTo(HaveOccurred())
	Expect(deployments.Items).To(HaveLen(1))
	spec := deployments.Items[0].Spec.Template.Spec
	Expect(spec.Containers).To(HaveLen(1))
	args := []string{"--scheduler-name=" + name, "--node-selector=" + selector, "--leader-elect=false", "-v=3"}
	for _, arg := range spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--scheduler-conf=") {
			args = append(args, arg)
		}
	}
	spec.Containers[0].Args = args
	pods := e2eutil.KubeClient.CoreV1().Pods(ns)
	pod, err := pods.Create(ctx, &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func(ctx context.Context) {
		Expect(pods.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})).To(Succeed())
	})
}
