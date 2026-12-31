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

package jobp

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	flowv1alpha1 "volcano.sh/apis/pkg/apis/flow/v1alpha1"

	e2eutil "volcano.sh/volcano/test/e2e/util"
)

var _ = Describe("JobFlow E2E Test", func() {
	DescribeTable("starts without waiting for a retry when its JobTemplate", func(invalidAtFirst bool) {
		ctx := e2eutil.InitTestContext(e2eutil.Options{})
		defer e2eutil.CleanupTestContext(ctx)

		jobTemplates := ctx.Vcclient.FlowV1alpha1().JobTemplates(ctx.Namespace)
		jobTemplate := &flowv1alpha1.JobTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "step-a"},
			Spec: batchv1alpha1.JobSpec{
				SchedulerName: e2eutil.SchedulerName,
				MinAvailable:  1,
				Tasks: []batchv1alpha1.TaskSpec{{
					Name:     "main",
					Replicas: 1,
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							RestartPolicy: corev1.RestartPolicyNever,
							Containers: []corev1.Container{{
								Name:            "main",
								Image:           e2eutil.DefaultBusyBoxImage,
								ImagePullPolicy: corev1.PullIfNotPresent,
								Command:         []string{"sh", "-c", "sleep 1"},
							}},
						},
					},
				}},
			},
		}
		if invalidAtFirst {
			// The Job is rejected because minAvailable is greater than the replicas.
			jobTemplate.Spec.MinAvailable = 2
			_, err := jobTemplates.Create(context.TODO(), jobTemplate, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}

		_, err := ctx.Vcclient.FlowV1alpha1().JobFlows(ctx.Namespace).Create(context.TODO(), &flowv1alpha1.JobFlow{
			ObjectMeta: metav1.ObjectMeta{Name: "flow"},
			Spec: flowv1alpha1.JobFlowSpec{
				Flows:           []flowv1alpha1.Flow{{Name: "step-a"}},
				JobRetainPolicy: flowv1alpha1.Retain,
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		// The retries double from 5ms, so there is one after about 41s and the next one only
		// after about 82s. A job created in between can't come from a retry.
		// --max-requeue-num limits the number of retries, not their timing.
		time.Sleep(45 * time.Second)

		if invalidAtFirst {
			_, err = jobTemplates.Patch(context.TODO(), "step-a", types.MergePatchType, []byte(`{"spec":{"minAvailable":1}}`), metav1.PatchOptions{})
		} else {
			_, err = jobTemplates.Create(context.TODO(), jobTemplate, metav1.CreateOptions{})
		}
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() error {
			_, err := ctx.Vcclient.BatchV1alpha1().Jobs(ctx.Namespace).Get(context.TODO(), "flow-step-a", metav1.GetOptions{})
			return err
		}, 20*time.Second, time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			jobFlow, err := ctx.Vcclient.FlowV1alpha1().JobFlows(ctx.Namespace).Get(context.TODO(), "flow", metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(jobFlow.Status.State.Phase).To(Equal(flowv1alpha1.Succeed))
		}, e2eutil.TwoMinute, time.Second).Should(Succeed())
	},
		Entry("is created late", false),
		Entry("is invalid at first and fixed late", true),
	)
})
