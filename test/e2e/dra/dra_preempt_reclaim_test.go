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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	drautils "k8s.io/kubernetes/test/e2e/dra/utils"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

const (
	queue1 = "queue1"
	queue2 = "queue2"

	preemptHighPriority        = "high-priority"
	preemptMiddlePriority      = "middle-priority"
	preemptLowPriority         = "low-priority"
	preemptHighPriorityValue   = 100
	preemptMiddlePriorityValue = 50
	preemptLowPriorityValue    = 10
)

var _ = Describe("DRA Preempt And Reclaim E2E Test", Serial, func() {
	f := k8sframework.NewDefaultFramework("dra-preempt-reclaim")
	f.NamespacePodSecurityLevel = admissionapi.LevelPrivileged
	// One node with deviceCount devices, which act like CPU slots in schedulingaction/preempt.go.
	nodes := drautils.NewNodes(f, 1, 1)
	driver := drautils.NewDriver(f, nodes, drautils.ToDriverResources(
		nil,
		buildQuotaDriverDevices()...,
	))

	var cmc *e2eutil.ConfigMapCase

	BeforeEach(func() {
		// Enable DRA predicates for the whole suite.
		cmc = e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		err := cmc.ChangeBy(func(data map[string]string) (bool, map[string]string) {
			modifier := func(sc *e2eutil.SchedulerConfiguration) bool {
				changed := false
				for i := range sc.Tiers {
					for j := range sc.Tiers[i].Plugins {
						if sc.Tiers[i].Plugins[j].Name == "predicates" {
							if sc.Tiers[i].Plugins[j].Arguments == nil {
								sc.Tiers[i].Plugins[j].Arguments = map[string]string{}
							}
							if sc.Tiers[i].Plugins[j].Arguments["predicate.DynamicResourceAllocationEnable"] != "true" {
								sc.Tiers[i].Plugins[j].Arguments["predicate.DynamicResourceAllocationEnable"] = "true"
								changed = true
							}
						}
					}
				}
				return changed
			}
			return e2eutil.ModifySchedulerConfig(data, modifier)
		})
		Expect(err).NotTo(HaveOccurred())
		ensureQuotaDeviceClass(driver.Name)
	})

	AfterEach(func() {
		if cmc != nil {
			Expect(cmc.UndoChanged()).NotTo(HaveOccurred())
		}
	})

	It("schedule high priority job without preemption when resource is enough", func() {
		ctx := newDRAPreemptContext(queue1)
		defer e2eutil.CleanupTestContext(ctx)

		preempteeJob := createTemplateClaimJob(ctx, "preemptee-0", queue1, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, preempteeJob, 1)).NotTo(HaveOccurred())

		preemptorJob := createTemplateClaimJob(ctx, "preemptor-0", queue1, preemptHighPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, preempteeJob, 1)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, preemptorJob, 1)).NotTo(HaveOccurred())
	})

	It("schedule high priority job with preemption when idle resource is NOT enough but preemptee resource is enough", func() {
		// Remove enqueue: it conflicts with preempt.
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		modifier := func(sc *e2eutil.SchedulerConfiguration) bool {
			newActions := strings.TrimPrefix(sc.Actions, "enqueue, ")
			if newActions == sc.Actions {
				return false
			}
			sc.Actions = newActions
			return true
		}
		cmc.ChangeBy(func(data map[string]string) (changed bool, changedBefore map[string]string) {
			return e2eutil.ModifySchedulerConfig(data, modifier)
		})
		defer cmc.UndoChanged()
		// Wait for the scheduler to reload the refreshed ConfigMap.
		time.Sleep(10 * time.Second)

		ctx := newDRAPreemptContext(queue1)
		defer e2eutil.CleanupTestContext(ctx)

		rep := int32(deviceCount)

		preempteeJob := createTemplateClaimJob(ctx, "preemptee-1", queue1, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
			capacityRequests: map[string]string{
				"cores": "200",
			},
		}, rep*2, 1)
		Expect(e2eutil.WaitTasksReady(ctx, preempteeJob, int(rep*2))).NotTo(HaveOccurred())

		preemptorJob := createTemplateClaimJob(ctx, "preemptor-1", queue1, preemptHighPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
			capacityRequests: map[string]string{
				"cores": "200",
			},
		}, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, preempteeJob, 7)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, preemptorJob, 1)).NotTo(HaveOccurred())
	})

	It("preemption only works in the same queue", func() {
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		modifier := func(sc *e2eutil.SchedulerConfiguration) bool {
			actions := strings.Split(sc.Actions, ",")
			newActions := make([]string, 0)
			// Remove reclaim.
			for _, action := range actions {
				action = strings.TrimSpace(action)
				if action != "reclaim" {
					newActions = append(newActions, action)
				}
			}
			if len(newActions) == len(actions) {
				return false
			}
			sc.Actions = strings.Join(newActions, ",")
			return true
		}
		cmc.ChangeBy(func(data map[string]string) (changed bool, changedBefore map[string]string) {
			return e2eutil.ModifySchedulerConfig(data, modifier)
		})
		defer cmc.UndoChanged()
		// Wait for the scheduler to reload the refreshed ConfigMap.
		time.Sleep(10 * time.Second)

		ctx := newDRAPreemptContext(queue1, queue2)
		defer e2eutil.CleanupTestContext(ctx)

		rep := int32(deviceCount)

		queue1Job := createTemplateClaimJob(ctx, "j1-q1", queue1, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep/2, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job, int(rep)/2)).NotTo(HaveOccurred())

		queue2Job := createTemplateClaimJob(ctx, "j2-q2", queue2, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep/2, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue2Job, int(rep)/2)).NotTo(HaveOccurred())

		queue1Job3 := createTemplateClaimJob(ctx, "j3-q1", queue1, preemptHighPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep, rep/2)
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job3, int(rep)/2)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, queue2Job, int(rep)/2)).NotTo(HaveOccurred())
	})

	It("reclaim only works across queues", func() {
		cmc := e2eutil.NewConfigMapCase("volcano-system", "integration-scheduler-configmap")
		modifier := func(sc *e2eutil.SchedulerConfiguration) bool {
			actions := strings.Split(sc.Actions, ",")
			newActions := make([]string, 0, len(actions))
			// Remove preempt.
			for _, action := range actions {
				action = strings.TrimSpace(action)
				if action != "preempt" {
					newActions = append(newActions, action)
				}
			}
			if len(newActions) == len(actions) {
				return false
			}
			sc.Actions = strings.Join(newActions, ", ")
			return true
		}
		cmc.ChangeBy(func(data map[string]string) (changed bool, changedBefore map[string]string) {
			return e2eutil.ModifySchedulerConfig(data, modifier)
		})
		defer cmc.UndoChanged()
		time.Sleep(10 * time.Second)

		ctx := newDRAPreemptContext(queue1, queue2)
		defer e2eutil.CleanupTestContext(ctx)

		rep := int32(deviceCount)

		queue1Job := createTemplateClaimJob(ctx, "j1-q1", queue1, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep/2, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job, int(rep)/2)).NotTo(HaveOccurred())

		queue2Job := createTemplateClaimJob(ctx, "j2-q2", queue2, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep/2, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue2Job, int(rep)/2)).NotTo(HaveOccurred())

		queue1Job3 := createTemplateClaimJob(ctx, "j3-q1", queue1, preemptHighPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job3, 1)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, queue2Job, 1)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job, int(rep/2))).NotTo(HaveOccurred())
	})

	It("preemption doesn't work when total resource of idle resource and preemptee is NOT enough", func() {
		ctx := newDRAPreemptContext(queue1, queue2)
		defer e2eutil.CleanupTestContext(ctx)

		rep := int32(deviceCount)

		queue1Job := createTemplateClaimJob(ctx, "j1-q1", queue1, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job, 1)).NotTo(HaveOccurred())

		queue2Job := createTemplateClaimJob(ctx, "j2-q2", queue2, preemptLowPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep/2, 1)
		Expect(e2eutil.WaitTasksReady(ctx, queue2Job, int(rep)/2)).NotTo(HaveOccurred())

		queue1Job3 := createTemplateClaimJob(ctx, "j3-q1", queue1, preemptHighPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, rep, rep)
		// Idle devices plus both preemptees cannot satisfy the preemptor, so it
		// times out and nobody gets evicted.
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job3, int(rep))).To(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, queue1Job, 1)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, queue2Job, int(rep)/2)).NotTo(HaveOccurred())
	})

	It("preemption doesn't work when the victim pod shares a ResourceClaim with a non-preemptable referrer", func() {
		ctx := newDRAPreemptContext(queue1)
		defer e2eutil.CleanupTestContext(ctx)

		shared := createResourceClaim(ctx, "preempt-shared-claim", draClaimSpec{
			deviceClass: testDeviceClass,
			count:       4,
		})
		podClaim := v1.PodResourceClaim{
			Name:              "dra-claim",
			ResourceClaimName: &shared.Name,
		}

		lowPriorityJob := createJobWithPodClaim(ctx, "shared-1", queue1, preemptLowPriority, podClaim, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, lowPriorityJob, 1)).NotTo(HaveOccurred())

		holder := createJobWithPodClaim(ctx, "shared-2", queue1, preemptHighPriority, podClaim, 1, 1)
		Expect(e2eutil.WaitTasksReady(ctx, holder, 1)).NotTo(HaveOccurred())

		preemptor := createTemplateClaimJob(ctx, "shared-preemptor", queue1, preemptHighPriority, draClaimSpec{
			deviceClass: testDeviceClass,
			count:       1,
		}, 1, 1)

		Expect(e2eutil.WaitTasksReady(ctx, preemptor, 1)).To(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, lowPriorityJob, 1)).NotTo(HaveOccurred())
		Expect(e2eutil.WaitTasksReady(ctx, holder, 1)).NotTo(HaveOccurred())
	})
})

const (
	// deviceCount is the number of devices the driver publishes on its single node,
	// mirroring e2eutil.ClusterSize in schedulingaction/preempt.go (one device per task).
	deviceCount = 4
)

// createTemplateClaimJob creates a single-task Job for preemption tests. Each replica
// exclusively occupies one device via a ResourceClaimTemplate. replicas is both the
// replica count and the task-level minimum; minAvailable is the Job-level minimum.
func createTemplateClaimJob(
	ctx *e2eutil.TestContext,
	name, queue, priority string,
	claimSpec draClaimSpec,
	replicas, minAvailable int32,
) *batchv1alpha1.Job {
	templateName := name + "-claim-template"
	createResourceClaimTemplate(ctx, templateName, claimSpec)
	return createJobWithPodClaim(ctx, name, queue, priority, v1.PodResourceClaim{
		Name:                      "dra-claim",
		ResourceClaimTemplateName: &templateName,
	}, replicas, minAvailable)
}

// createJobWithPodClaim creates a single-task Job referencing the given PodResourceClaim,
// used when several Jobs share one ResourceClaim.
func createJobWithPodClaim(
	ctx *e2eutil.TestContext,
	name, queue, priority string,
	podClaim v1.PodResourceClaim,
	replicas, minAvailable int32,
) *batchv1alpha1.Job {
	return e2eutil.CreateJob(ctx, &e2eutil.JobSpec{
		Name:  name,
		Queue: queue,
		Pri:   priority,
		Min:   minAvailable,
		Tasks: []e2eutil.TaskSpec{{
			Img:            e2eutil.DefaultNginxImage,
			Req:            e2eutil.CPU100Mem128,
			Min:            replicas,
			Rep:            replicas,
			ResourceClaims: []v1.PodResourceClaim{podClaim},
		}},
	})
}

// newDRAPreemptContext initializes a test context with the given queues and the three
// priority classes used by schedulingaction/preempt.go.
func newDRAPreemptContext(queues ...string) *e2eutil.TestContext {
	return e2eutil.InitTestContext(e2eutil.Options{
		Queues: queues,
		PriorityClasses: map[string]int32{
			preemptHighPriority:   preemptHighPriorityValue,
			preemptMiddlePriority: preemptMiddlePriorityValue,
			preemptLowPriority:    preemptLowPriorityValue,
		},
	})
}
