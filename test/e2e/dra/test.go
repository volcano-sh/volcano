/*
Copyright 2022 The Kubernetes Authors.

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
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/features"
	drautils "k8s.io/kubernetes/test/e2e/dra/utils"
	"k8s.io/utils/ptr"

	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	admissionapi "k8s.io/pod-security-admission/api"

	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

// The e2e test cases in this file are copied from kubernetes test/e2e/dra/dra.go, only contains scheduling-related e2e testing.
var _ = ginkgo.Describe("DRA E2E Test", func() {
	f := framework.NewDefaultFramework("dra")

	// The driver containers have to run with sufficient privileges to
	// modify /var/lib/kubelet/plugins.
	f.NamespacePodSecurityLevel = admissionapi.LevelPrivileged

	// claimTests tries out several different combinations of pods with
	// claims, both inline and external.
	claimTests := func(b *builder, driver *drautils.Driver) {
		ginkgo.It("supports simple pod referencing inline resource claim", func(ctx context.Context) {
			pod, template := b.podInline()
			b.create(ctx, pod, template)
			b.testPod(ctx, f, pod)
		})

		ginkgo.It("supports inline claim referenced by multiple containers", func(ctx context.Context) {
			pod, template := b.podInlineMultiple()
			b.create(ctx, pod, template)
			b.testPod(ctx, f, pod)
		})

		ginkgo.It("supports simple pod referencing external resource claim", func(ctx context.Context) {
			pod := b.podExternal()
			claim := b.externalClaim()
			b.create(ctx, claim, pod)
			b.testPod(ctx, f, pod)
		})

		ginkgo.It("supports external claim referenced by multiple pods", func(ctx context.Context) {
			pod1 := b.podExternal()
			pod2 := b.podExternal()
			pod3 := b.podExternal()
			claim := b.externalClaim()
			b.create(ctx, claim, pod1, pod2, pod3)

			for _, pod := range []*v1.Pod{pod1, pod2, pod3} {
				b.testPod(ctx, f, pod)
			}
		})

		ginkgo.It("supports external claim referenced by multiple containers of multiple pods", func(ctx context.Context) {
			pod1 := b.podExternalMultiple()
			pod2 := b.podExternalMultiple()
			pod3 := b.podExternalMultiple()
			claim := b.externalClaim()
			b.create(ctx, claim, pod1, pod2, pod3)

			for _, pod := range []*v1.Pod{pod1, pod2, pod3} {
				b.testPod(ctx, f, pod)
			}
		})

		ginkgo.It("supports init containers", func(ctx context.Context) {
			pod, template := b.podInline()
			pod.Spec.InitContainers = []v1.Container{pod.Spec.Containers[0]}
			pod.Spec.InitContainers[0].Name += "-init"
			// This must succeed for the pod to start.
			pod.Spec.InitContainers[0].Command = []string{"sh", "-c", "env | grep user_a=b"}
			b.create(ctx, pod, template)

			b.testPod(ctx, f, pod)
		})

		ginkgo.It("removes reservation from claim when pod is done", func(ctx context.Context) {
			pod := b.podExternal()
			claim := b.externalClaim()
			pod.Spec.Containers[0].Command = []string{"true"}
			b.create(ctx, claim, pod)

			ginkgo.By("waiting for pod to finish")
			framework.ExpectNoError(e2epod.WaitForPodNoLongerRunningInNamespace(ctx, f.ClientSet, pod.Name, pod.Namespace), "wait for pod to finish")
			ginkgo.By("waiting for claim to be unreserved")
			gomega.Eventually(ctx, func(ctx context.Context) (*resourceapi.ResourceClaim, error) {
				return f.ClientSet.ResourceV1().ResourceClaims(pod.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
			}).WithTimeout(f.Timeouts.PodDelete).Should(gomega.HaveField("Status.ReservedFor", gomega.BeEmpty()), "reservation should have been removed")
		})

		ginkgo.It("deletes generated claims when pod is done", func(ctx context.Context) {
			pod, template := b.podInline()
			pod.Spec.Containers[0].Command = []string{"true"}
			b.create(ctx, template, pod)

			ginkgo.By("waiting for pod to finish")
			framework.ExpectNoError(e2epod.WaitForPodNoLongerRunningInNamespace(ctx, f.ClientSet, pod.Name, pod.Namespace), "wait for pod to finish")
			ginkgo.By("waiting for claim to be deleted")
			gomega.Eventually(ctx, func(ctx context.Context) ([]resourceapi.ResourceClaim, error) {
				claims, err := f.ClientSet.ResourceV1().ResourceClaims(pod.Namespace).List(ctx, metav1.ListOptions{})
				if err != nil {
					return nil, err
				}
				return claims.Items, nil
			}).WithTimeout(f.Timeouts.PodDelete).Should(gomega.BeEmpty(), "claim should have been deleted")
		})

		ginkgo.It("does not delete generated claims when pod is restarting", func(ctx context.Context) {
			pod, template := b.podInline()
			pod.Spec.Containers[0].Command = []string{"sh", "-c", "sleep 1; exit 1"}
			pod.Spec.RestartPolicy = v1.RestartPolicyAlways
			b.create(ctx, template, pod)

			ginkgo.By("waiting for pod to restart twice")
			gomega.Eventually(ctx, func(ctx context.Context) (*v1.Pod, error) {
				return f.ClientSet.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
			}).WithTimeout(f.Timeouts.PodStartSlow).Should(gomega.HaveField("Status.ContainerStatuses", gomega.ContainElements(gomega.HaveField("RestartCount", gomega.BeNumerically(">=", 2)))))
		})

		ginkgo.It("must deallocate after use", func(ctx context.Context) {
			pod := b.podExternal()
			claim := b.externalClaim()
			b.create(ctx, claim, pod)

			gomega.Eventually(ctx, func(ctx context.Context) (*resourceapi.ResourceClaim, error) {
				return b.f.ClientSet.ResourceV1().ResourceClaims(b.f.Namespace.Name).Get(ctx, claim.Name, metav1.GetOptions{})
			}).WithTimeout(f.Timeouts.PodDelete).ShouldNot(gomega.HaveField("Status.Allocation", (*resourceapi.AllocationResult)(nil)))

			b.testPod(ctx, f, pod)

			ginkgo.By(fmt.Sprintf("deleting pod %s", klog.KObj(pod)))
			framework.ExpectNoError(b.f.ClientSet.CoreV1().Pods(b.f.Namespace.Name).Delete(ctx, pod.Name, metav1.DeleteOptions{}))

			ginkgo.By("waiting for claim to get deallocated")
			gomega.Eventually(ctx, func(ctx context.Context) (*resourceapi.ResourceClaim, error) {
				return b.f.ClientSet.ResourceV1().ResourceClaims(b.f.Namespace.Name).Get(ctx, claim.Name, metav1.GetOptions{})
			}).WithTimeout(f.Timeouts.PodDelete).Should(gomega.HaveField("Status.Allocation", (*resourceapi.AllocationResult)(nil)))
		})

		f.It("must be possible for the driver to update the ResourceClaim.Status.Devices once allocated", f.WithFeatureGate(features.DRAResourceClaimDeviceStatus), func(ctx context.Context) {
			pod := b.podExternal()
			claim := b.externalClaim()
			b.create(ctx, claim, pod)

			b.testPod(ctx, f, pod)

			allocatedResourceClaim, err := b.f.ClientSet.ResourceV1().ResourceClaims(b.f.Namespace.Name).Get(ctx, claim.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(allocatedResourceClaim).ToNot(gomega.BeNil())
			gomega.Expect(allocatedResourceClaim.Status.Allocation).ToNot(gomega.BeNil())
			gomega.Expect(allocatedResourceClaim.Status.Allocation.Devices.Results).To(gomega.HaveLen(1))

			scheduledPod, err := b.f.ClientSet.CoreV1().Pods(b.f.Namespace.Name).Get(ctx, pod.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(scheduledPod).ToNot(gomega.BeNil())

			gomega.Expect(allocatedResourceClaim.Status.Allocation).ToNot(gomega.BeNil())
			gomega.Expect(allocatedResourceClaim.Status.Allocation.Devices.Results).To(gomega.HaveLen(1))

			ginkgo.By("Setting the device status a first time")
			allocatedResourceClaim.Status.Devices = append(allocatedResourceClaim.Status.Devices,
				resourceapi.AllocatedDeviceStatus{
					Driver:     allocatedResourceClaim.Status.Allocation.Devices.Results[0].Driver,
					Pool:       allocatedResourceClaim.Status.Allocation.Devices.Results[0].Pool,
					Device:     allocatedResourceClaim.Status.Allocation.Devices.Results[0].Device,
					Conditions: []metav1.Condition{{Type: "a", Status: "True", Message: "c", Reason: "d", LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second))}},
					Data:       &runtime.RawExtension{Raw: []byte(`{"foo":"bar"}`)},
					NetworkData: &resourceapi.NetworkDeviceData{
						InterfaceName:   "inf1",
						IPs:             []string{"10.9.8.0/24", "2001:db8::/64"},
						HardwareAddress: "bc:1c:b6:3e:b8:25",
					},
				})
			// Updates the ResourceClaim from the driver on the same node as the pod.
			plugin, ok := driver.Nodes[scheduledPod.Spec.NodeName]
			if !ok {
				framework.Failf("pod got scheduled to node %s without a plugin", scheduledPod.Spec.NodeName)
			}
			updatedResourceClaim, err := plugin.UpdateStatus(ctx, allocatedResourceClaim)
			framework.ExpectNoError(err)
			gomega.Expect(updatedResourceClaim).ToNot(gomega.BeNil())
			gomega.Expect(updatedResourceClaim.Status.Devices).To(gomega.Equal(allocatedResourceClaim.Status.Devices))

			ginkgo.By("Updating the device status")
			updatedResourceClaim.Status.Devices[0] = resourceapi.AllocatedDeviceStatus{
				Driver:     allocatedResourceClaim.Status.Allocation.Devices.Results[0].Driver,
				Pool:       allocatedResourceClaim.Status.Allocation.Devices.Results[0].Pool,
				Device:     allocatedResourceClaim.Status.Allocation.Devices.Results[0].Device,
				Conditions: []metav1.Condition{{Type: "e", Status: "True", Message: "g", Reason: "h", LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second))}},
				Data:       &runtime.RawExtension{Raw: []byte(`{"bar":"foo"}`)},
				NetworkData: &resourceapi.NetworkDeviceData{
					InterfaceName:   "inf2",
					IPs:             []string{"10.9.8.1/24", "2001:db8::1/64"},
					HardwareAddress: "bc:1c:b6:3e:b8:26",
				},
			}

			updatedResourceClaim2, err := plugin.UpdateStatus(ctx, updatedResourceClaim)
			framework.ExpectNoError(err)
			gomega.Expect(updatedResourceClaim2).ToNot(gomega.BeNil())
			gomega.Expect(updatedResourceClaim2.Status.Devices).To(gomega.Equal(updatedResourceClaim.Status.Devices))

			getResourceClaim, err := b.f.ClientSet.ResourceV1().ResourceClaims(b.f.Namespace.Name).Get(ctx, claim.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(getResourceClaim).ToNot(gomega.BeNil())
			gomega.Expect(getResourceClaim.Status.Devices).To(gomega.Equal(updatedResourceClaim.Status.Devices))
		})
	}

	// Two Pods each request one device through separate claims, with no CPU/memory requests or limits.
	// With minMember=2, one available device must leave both unbound; two must let both run.
	// Each test uses its own driver instance.
	ginkgo.Context("gang scheduling with DRA-only Pods", ginkgo.Serial, func() {
		const gangSize = 2
		for _, scenario := range []struct {
			name        string
			deviceCount int
			wantRunning bool
		}{
			{
				name:        "one device cannot satisfy minMember=2",
				deviceCount: 1,
				wantRunning: false,
			},
			{
				name:        "two devices satisfy minMember=2",
				deviceCount: 2,
				wantRunning: true,
			},
		} {
			ginkgo.Context(scenario.name, func() {
				nodes := drautils.NewNodes(f, 1, 1)
				driver := drautils.NewDriver(f, nodes, drautils.DriverResources(scenario.deviceCount))
				b := newBuilder(f, driver)

				ginkgo.DescribeTable("schedules the gang according to available devices", func(ctx context.Context, useTemplate bool) {
					namespace := f.Namespace.Name
					podsClient := f.ClientSet.CoreV1().Pods(namespace)
					claimsClient := f.ClientSet.ResourceV1().ResourceClaims(namespace)
					groupsClient := e2eutil.VcClient.SchedulingV1beta1().PodGroups(namespace)

					group := &schedulingv1.PodGroup{
						ObjectMeta: metav1.ObjectMeta{Name: "dra-only-gang", Namespace: namespace},
						Spec:       schedulingv1.PodGroupSpec{MinMember: gangSize, Queue: "default"},
					}
					_, err := groupsClient.Create(ctx, group, metav1.CreateOptions{})
					framework.ExpectNoError(err)

					var pods []*v1.Pod
					for range gangSize {
						var pod *v1.Pod
						if useTemplate {
							var template *resourceapi.ResourceClaimTemplate
							pod, template = b.podInline()
							b.create(ctx, template)
						} else {
							claim := b.externalClaim()
							pod = b.podExternal()
							pod.Spec.ResourceClaims[0].ResourceClaimName = ptr.To(claim.Name)
							b.create(ctx, claim)
						}
						pod.Annotations = map[string]string{schedulingv1.KubeGroupNameAnnotationKey: group.Name}
						b.create(ctx, pod)
						pods = append(pods, pod)
					}

					// Wait for template-created claims before checking scheduling results.
					// Direct claims already exist; use the same lookup to verify both forms.
					claimNames := sets.New[string]()
					for _, pod := range pods {
						var claimName string
						gomega.Eventually(ctx, func(ctx context.Context) (bool, error) {
							current, err := podsClient.Get(ctx, pod.Name, metav1.GetOptions{})
							if err != nil {
								return false, err
							}
							for _, container := range current.Spec.Containers {
								gomega.Expect(container.Resources.Requests).To(gomega.BeEmpty())
								gomega.Expect(container.Resources.Limits).To(gomega.BeEmpty())
							}
							if useTemplate {
								for _, status := range current.Status.ResourceClaimStatuses {
									if status.Name == current.Spec.ResourceClaims[0].Name && status.ResourceClaimName != nil {
										claimName = *status.ResourceClaimName
									}
								}
							} else {
								claimName = *current.Spec.ResourceClaims[0].ResourceClaimName
							}
							if claimName == "" {
								return false, nil
							}
							_, err = claimsClient.Get(ctx, claimName, metav1.GetOptions{})
							return err == nil, err
						}).WithTimeout(f.Timeouts.PodStart).Should(gomega.BeTrue())
						claimNames.Insert(claimName)
					}
					gomega.Expect(claimNames.Len()).To(gomega.Equal(gangSize), "gang members must use separate claims")

					if !scenario.wantRunning {
						// One device could run one member, but minMember=2 must keep both unbound.
						// This catches DRA-only Pods skipping allocate and binding through backfill.
						ginkgo.By("checking that an undersized device pool cannot partially bind the gang")
						// Confirm a scheduling attempt first, so unbound Pods alone cannot make the test pass.
						gomega.Eventually(ctx, func(ctx context.Context) ([]schedulingv1.PodGroupCondition, error) {
							current, err := groupsClient.Get(ctx, group.Name, metav1.GetOptions{})
							if err != nil {
								return nil, err
							}
							return current.Status.Conditions, nil
						}).WithTimeout(f.Timeouts.PodStart).Should(gomega.ContainElement(gomega.And(
							gomega.HaveField("Type", schedulingv1.PodGroupUnschedulableType),
							gomega.HaveField("Status", v1.ConditionTrue),
						)))
						gomega.Consistently(ctx, func(ctx context.Context) ([]string, error) {
							var boundPods []string
							for _, pod := range pods {
								current, err := podsClient.Get(ctx, pod.Name, metav1.GetOptions{})
								if err != nil {
									return nil, err
								}
								if current.Spec.NodeName != "" {
									boundPods = append(boundPods, current.Name)
								}
							}
							return boundPods, nil
						}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(gomega.BeEmpty())
						return
					}

					// With two devices available from the start, both members must run on distinct devices.
					ginkgo.By("waiting for both gang members to run on distinct devices")
					for _, pod := range pods {
						framework.ExpectNoError(e2epod.WaitForPodRunningInNamespace(ctx, f.ClientSet, pod))
					}
					devices := sets.New[string]()
					for claimName := range claimNames {
						claim, err := claimsClient.Get(ctx, claimName, metav1.GetOptions{})
						framework.ExpectNoError(err)
						gomega.Expect(claim.Status.Allocation).NotTo(gomega.BeNil())
						gomega.Expect(claim.Status.Allocation.Devices.Results).To(gomega.HaveLen(1))
						result := claim.Status.Allocation.Devices.Results[0]
						devices.Insert(result.Driver + "/" + result.Pool + "/" + result.Device)
					}
					gomega.Expect(devices.Len()).To(gomega.Equal(gangSize), "each member must get a distinct device")
				},
					ginkgo.Entry("with ResourceClaim", false),
					ginkgo.Entry("with ResourceClaimTemplate", true),
				)
			})
		}
	})

	singleNodeTests := func() {
		nodes := drautils.NewNodes(f, 1, 1)
		maxAllocations := 1
		numPods := 10
		driver := drautils.NewDriver(f, nodes, drautils.DriverResources(maxAllocations)) // All tests get their own driver instance.
		b := newBuilder(f, driver)
		// We have to set the parameters *before* creating the class.
		b.classParameters = `{"x":"y"}`
		expectedEnv := []string{"admin_x", "y"}
		_, expected := b.parametersEnv()
		expectedEnv = append(expectedEnv, expected...)

		ginkgo.It("supports claim and class parameters", func(ctx context.Context) {
			pod, template := b.podInline()
			b.create(ctx, pod, template)
			b.testPod(ctx, f, pod, expectedEnv...)
		})

		ginkgo.It("supports reusing resources", func(ctx context.Context) {
			var objects []klog.KMetadata
			pods := make([]*v1.Pod, numPods)
			for i := 0; i < numPods; i++ {
				pod, template := b.podInline()
				pods[i] = pod
				objects = append(objects, pod, template)
			}

			b.create(ctx, objects...)

			// We don't know the order. All that matters is that all of them get scheduled eventually.
			var wg sync.WaitGroup
			wg.Add(numPods)
			for i := 0; i < numPods; i++ {
				pod := pods[i]
				go func() {
					defer ginkgo.GinkgoRecover()
					defer wg.Done()
					b.testPod(ctx, f, pod, expectedEnv...)
					err := f.ClientSet.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
					framework.ExpectNoError(err, "delete pod")
					framework.ExpectNoError(e2epod.WaitForPodNotFoundInNamespace(ctx, f.ClientSet, pod.Name, pod.Namespace, time.Duration(numPods)*f.Timeouts.PodStartSlow))
				}()
			}
			wg.Wait()
		})

		ginkgo.It("supports sharing a claim concurrently", func(ctx context.Context) {
			var objects []klog.KMetadata
			objects = append(objects, b.externalClaim())
			pods := make([]*v1.Pod, numPods)
			for i := 0; i < numPods; i++ {
				pod := b.podExternal()
				pods[i] = pod
				objects = append(objects, pod)
			}

			b.create(ctx, objects...)

			// We don't know the order. All that matters is that all of them get scheduled eventually.
			f.Timeouts.PodStartSlow *= time.Duration(numPods)
			var wg sync.WaitGroup
			wg.Add(numPods)
			for i := 0; i < numPods; i++ {
				pod := pods[i]
				go func() {
					defer ginkgo.GinkgoRecover()
					defer wg.Done()
					b.testPod(ctx, f, pod, expectedEnv...)
				}()
			}
			wg.Wait()
		})

		ginkgo.It("retries pod scheduling after creating device class", func(ctx context.Context) {
			var objects []klog.KMetadata
			pod, template := b.podInline()
			deviceClassName := template.Spec.Spec.Devices.Requests[0].Exactly.DeviceClassName
			class, err := f.ClientSet.ResourceV1().DeviceClasses().Get(ctx, deviceClassName, metav1.GetOptions{})
			framework.ExpectNoError(err)
			deviceClassName += "-b"
			template.Spec.Spec.Devices.Requests[0].Exactly.DeviceClassName = deviceClassName
			objects = append(objects, template, pod)
			b.create(ctx, objects...)

			framework.ExpectNoError(e2epod.WaitForPodNameUnschedulableInNamespace(ctx, f.ClientSet, pod.Name, pod.Namespace))

			class.UID = ""
			class.ResourceVersion = ""
			class.Name = deviceClassName
			b.create(ctx, class)

			b.testPod(ctx, f, pod, expectedEnv...)
		})

		ginkgo.It("retries pod scheduling after updating device class", func(ctx context.Context) {
			var objects []klog.KMetadata
			pod, template := b.podInline()

			// First modify the class so that it matches no nodes (for classic DRA) and no devices (structured parameters).
			deviceClassName := template.Spec.Spec.Devices.Requests[0].Exactly.DeviceClassName
			class, err := f.ClientSet.ResourceV1().DeviceClasses().Get(ctx, deviceClassName, metav1.GetOptions{})
			framework.ExpectNoError(err)
			originalClass := class.DeepCopy()
			class.Spec.Selectors = []resourceapi.DeviceSelector{{
				CEL: &resourceapi.CELDeviceSelector{
					Expression: "false",
				},
			}}
			class, err = f.ClientSet.ResourceV1().DeviceClasses().Update(ctx, class, metav1.UpdateOptions{})
			framework.ExpectNoError(err)

			// Now create the pod.
			objects = append(objects, template, pod)
			b.create(ctx, objects...)

			framework.ExpectNoError(e2epod.WaitForPodNameUnschedulableInNamespace(ctx, f.ClientSet, pod.Name, pod.Namespace))

			// Unblock the pod.
			class.Spec.Selectors = originalClass.Spec.Selectors
			_, err = f.ClientSet.ResourceV1().DeviceClasses().Update(ctx, class, metav1.UpdateOptions{})
			framework.ExpectNoError(err)

			b.testPod(ctx, f, pod, expectedEnv...)
		})

		ginkgo.It("runs a pod without a generated resource claim", func(ctx context.Context) {
			pod, _ /* template */ := b.podInline()
			created := b.create(ctx, pod)
			pod = created[0].(*v1.Pod)

			// Normally, this pod would be stuck because the
			// ResourceClaim cannot be created without the
			// template. We allow it to run by communicating
			// through the status that the ResourceClaim is not
			// needed.
			pod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
				{Name: pod.Spec.ResourceClaims[0].Name, ResourceClaimName: nil},
			}
			_, err := f.ClientSet.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
			framework.ExpectNoError(err)
			framework.ExpectNoError(e2epod.WaitForPodRunningInNamespace(ctx, f.ClientSet, pod))
		})

		claimTests(b, driver)
	}

	// The following tests only make sense when there is more than one node.
	// They get skipped when there's only one node.
	multiNodeTests := func() {
		nodes := drautils.NewNodes(f, 3, 8)

		ginkgo.Context("with node-local resources", func() {
			driver := drautils.NewDriver(f, nodes, drautils.DriverResources(1))
			b := newBuilder(f, driver)

			ginkgo.It("uses all resources", func(ctx context.Context) {
				var objs []klog.KMetadata
				var pods []*v1.Pod
				for i := 0; i < len(nodes.NodeNames); i++ {
					pod, template := b.podInline()
					pods = append(pods, pod)
					objs = append(objs, pod, template)
				}
				b.create(ctx, objs...)

				for _, pod := range pods {
					err := e2epod.WaitForPodRunningInNamespace(ctx, f.ClientSet, pod)
					framework.ExpectNoError(err, "start pod")
				}

				// The pods all should run on different
				// nodes because the maximum number of
				// claims per node was limited to 1 for
				// this test.
				//
				// We cannot know for sure why the pods
				// ran on two different nodes (could
				// also be a coincidence) but if they
				// don't cover all nodes, then we have
				// a problem.
				used := make(map[string]*v1.Pod)
				for _, pod := range pods {
					pod, err := f.ClientSet.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
					framework.ExpectNoError(err, "get pod")
					nodeName := pod.Spec.NodeName
					if other, ok := used[nodeName]; ok {
						framework.Failf("Pod %s got started on the same node %s as pod %s although claim allocation should have been limited to one claim per node.", pod.Name, nodeName, other.Name)
					}
					used[nodeName] = pod
				}
			})
		})
	}

	prioritizedListScoreTests := func() {
		nodes := drautils.NewNodes(f, 2, 8)
		driver := drautils.NewDriver(f, nodes, drautils.DriverResources(
			-1,
			map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"device-1": {},
				"device-2": {},
			},
			map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"device-1": {},
			},
		))
		b := newBuilder(f, driver)

		ginkgo.It("prefers nodes that satisfy higher-priority device subrequests", func(ctx context.Context) {
			claim := b.externalClaim()
			claim.Spec.Devices.Requests = []resourceapi.DeviceRequest{{
				Name: "my-request",
				FirstAvailable: []resourceapi.DeviceSubRequest{
					{
						Name:            "preferred",
						DeviceClassName: b.className(),
						AllocationMode:  resourceapi.DeviceAllocationModeExactCount,
						Count:           2,
					},
					{
						Name:            "fallback",
						DeviceClassName: b.className(),
						AllocationMode:  resourceapi.DeviceAllocationModeExactCount,
						Count:           1,
					},
				},
			}}
			pod := b.podExternal()
			b.create(ctx, claim, pod)
			b.testPod(ctx, f, pod)

			scheduledPod, err := f.ClientSet.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(scheduledPod.Spec.NodeName).To(gomega.Equal(nodes.NodeNames[0]))

			allocatedClaim, err := f.ClientSet.ResourceV1().ResourceClaims(pod.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(allocatedClaim.Status.Allocation).ToNot(gomega.BeNil())
			gomega.Expect(allocatedClaim.Status.Allocation.Devices.Results).To(gomega.HaveLen(2))
			for _, result := range allocatedClaim.Status.Allocation.Devices.Results {
				gomega.Expect(result.Request).To(gomega.Equal("my-request/preferred"))
			}
		})
	}

	// KEP-5004: a pod requests an extended resource that no node advertises but a
	// DeviceClass maps to DRA devices. The scheduler must create the special claim
	// in PreBind and record it in pod.status.extendedResourceClaimStatus.
	extendedResourceTests := func() {
		nodes := drautils.NewNodes(f, 1, 1)
		driver := drautils.NewDriver(f, nodes, drautils.DriverResources(1))
		b := newBuilder(f, driver)

		// waitForExtendedResourceClaim waits for the pod to run and returns the
		// claim that the scheduler created for its extended resource request.
		waitForExtendedResourceClaim := func(ctx context.Context, pod *v1.Pod) *resourceapi.ResourceClaim {
			ginkgo.GinkgoHelper()
			framework.ExpectNoError(e2epod.WaitForPodRunningInNamespace(ctx, f.ClientSet, pod), "start pod")
			current, err := f.ClientSet.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(current.Spec.ResourceClaims).To(gomega.BeEmpty())
			gomega.Expect(current.Status.ExtendedResourceClaimStatus).NotTo(gomega.BeNil(), "extendedResourceClaimStatus must be set")
			claimName := current.Status.ExtendedResourceClaimStatus.ResourceClaimName
			gomega.Expect(claimName).NotTo(gomega.BeEmpty())

			claim, err := f.ClientSet.ResourceV1().ResourceClaims(pod.Namespace).Get(ctx, claimName, metav1.GetOptions{})
			framework.ExpectNoError(err)
			gomega.Expect(claim.Status.Allocation).NotTo(gomega.BeNil(), "claim must be allocated")
			gomega.Expect(claim.Status.Allocation.Devices.Results).To(gomega.HaveLen(1), "claim must have one allocated device")
			gomega.Expect(claim.Status.Allocation.Devices.Results[0].Driver).To(gomega.Equal(driver.Name), "device must come from the DRA driver")
			gomega.Expect(nodes.NodeNames).To(gomega.ContainElement(current.Spec.NodeName), "pod must run on the DRA node")
			gomega.Expect(claim.Status.ReservedFor).To(gomega.ContainElement(gomega.HaveField("UID", current.UID)), "claim must be reserved for the pod")
			return claim
		}

		ginkgo.It("runs a pod that requests only a DRA-backed extended resource and deletes its claim afterwards", func(ctx context.Context) {
			pod := b.podExtendedResource(b.extendedResourceName(), 1)
			b.create(ctx, b.extendedResourceClass(), pod)
			claim := waitForExtendedResourceClaim(ctx, pod)

			ginkgo.By(fmt.Sprintf("deleting pod %s", klog.KObj(pod)))
			framework.ExpectNoError(f.ClientSet.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}))
			ginkgo.By("waiting for the extended resource claim to be deleted")
			gomega.Eventually(ctx, func(ctx context.Context) error {
				_, err := f.ClientSet.ResourceV1().ResourceClaims(pod.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
				return err
			}).WithTimeout(f.Timeouts.PodDelete).Should(gomega.MatchError(apierrors.IsNotFound, "IsNotFound"))
		})

		ginkgo.It("retries pod scheduling after creating the device class that maps the extended resource", func(ctx context.Context) {
			pod := b.podExtendedResource(b.extendedResourceName(), 1)
			b.create(ctx, pod)
			framework.ExpectNoError(e2epod.WaitForPodNameUnschedulableInNamespace(ctx, f.ClientSet, pod.Name, pod.Namespace))

			b.create(ctx, b.extendedResourceClass())
			waitForExtendedResourceClaim(ctx, pod)
		})

		ginkgo.It("does not schedule more extended resource pods than there are devices", func(ctx context.Context) {
			first := b.podExtendedResource(b.extendedResourceName(), 1)
			second := b.podExtendedResource(b.extendedResourceName(), 1)
			b.create(ctx, b.extendedResourceClass(), first)
			waitForExtendedResourceClaim(ctx, first)

			b.create(ctx, second)
			framework.ExpectNoError(e2epod.WaitForPodNameUnschedulableInNamespace(ctx, f.ClientSet, second.Name, second.Namespace))

			ginkgo.By("freeing the device")
			framework.ExpectNoError(f.ClientSet.CoreV1().Pods(first.Namespace).Delete(ctx, first.Name, metav1.DeleteOptions{}))
			waitForExtendedResourceClaim(ctx, second)
		})
	}

	ginkgo.Context("with DRA extended resources", func() {
		extendedResourceTests()
	})

	ginkgo.Context("on single node", func() {
		singleNodeTests()
	})

	ginkgo.Context("on multiple nodes", func() {
		multiNodeTests()
	})

	ginkgo.Context("with prioritized device requests", func() {
		prioritizedListScoreTests()
	})
})
