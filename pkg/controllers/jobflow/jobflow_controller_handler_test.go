/*
Copyright 2022 The Volcano Authors.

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

package jobflow

import (
	"context"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	jobflowv1alpha1 "volcano.sh/apis/pkg/apis/flow/v1alpha1"
	"volcano.sh/apis/pkg/client/clientset/versioned/scheme"
	"volcano.sh/volcano/pkg/controllers/apis"
)

func TestAddJobFlowFunc(t *testing.T) {
	namespace := "test"

	testCases := []struct {
		Name        string
		jobFlow     *jobflowv1alpha1.JobFlow
		ExpectValue int
	}{
		{
			Name: "AddJobFlow Success",
			jobFlow: &jobflowv1alpha1.JobFlow{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "jobflow1",
					Namespace: namespace,
				},
			},
			ExpectValue: 1,
		},
	}
	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()
			fakeController.addJobFlow(testcase.jobFlow)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}
}

func TestUpdateJobFlowFunc(t *testing.T) {
	namespace := "test"

	testCases := []struct {
		Name        string
		newJobFlow  *jobflowv1alpha1.JobFlow
		oldJobFlow  *jobflowv1alpha1.JobFlow
		ExpectValue int
	}{
		{
			Name: "UpdateJobFlow Success",
			newJobFlow: &jobflowv1alpha1.JobFlow{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "jobflow1",
					Namespace: namespace,
				},
				Spec: jobflowv1alpha1.JobFlowSpec{
					Flows:           nil,
					JobRetainPolicy: jobflowv1alpha1.Delete,
				},
				Status: jobflowv1alpha1.JobFlowStatus{
					State: jobflowv1alpha1.State{
						Phase: jobflowv1alpha1.Succeed,
					},
				},
			},
			oldJobFlow: &jobflowv1alpha1.JobFlow{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "jobflow1",
					Namespace:       namespace,
					ResourceVersion: "1223",
				},
				Spec: jobflowv1alpha1.JobFlowSpec{
					Flows:           nil,
					JobRetainPolicy: jobflowv1alpha1.Delete,
				},
				Status: jobflowv1alpha1.JobFlowStatus{
					State: jobflowv1alpha1.State{
						Phase: jobflowv1alpha1.Succeed,
					},
				},
			},
			ExpectValue: 1,
		},
	}
	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()
			fakeController.updateJobFlow(testcase.oldJobFlow, testcase.newJobFlow)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}
}

func TestUpdateJobFunc(t *testing.T) {
	namespace := "test"

	testCases := []struct {
		Name        string
		newJob      *batch.Job
		oldJob      *batch.Job
		ExpectValue int
	}{
		{
			Name: "UpdateJob Success",
			newJob: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "job1",
					Namespace: namespace,
				},
			},
			oldJob: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "job1",
					Namespace:       namespace,
					ResourceVersion: "1223",
					OwnerReferences: []metav1.OwnerReference{},
				},
			},
			ExpectValue: 1,
		},
	}
	jobFlow := &jobflowv1alpha1.JobFlow{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "jobflow1",
			Namespace: namespace,
		},
		Spec:   jobflowv1alpha1.JobFlowSpec{},
		Status: jobflowv1alpha1.JobFlowStatus{},
	}
	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()

			if err := controllerutil.SetControllerReference(jobFlow, testcase.oldJob, scheme.Scheme); err != nil {
				t.Errorf("SetControllerReference error : %s", err.Error())
			}
			if err := controllerutil.SetControllerReference(jobFlow, testcase.newJob, scheme.Scheme); err != nil {
				t.Errorf("SetControllerReference error : %s", err.Error())
			}
			fakeController.updateJob(testcase.oldJob, testcase.newJob)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}
}

func TestEnqueueJobFlow(t *testing.T) {

	namespace := "test"

	req1 := apis.FlowRequest{
		Namespace:   namespace,
		JobFlowName: "name1",

		Action: jobflowv1alpha1.SyncJobFlowAction,
		Event:  jobflowv1alpha1.OutOfSyncEvent,
	}
	req2 := apis.FlowRequest{
		Namespace:   namespace,
		JobFlowName: "name2",

		Action: jobflowv1alpha1.SyncJobFlowAction,
		Event:  jobflowv1alpha1.OutOfSyncEvent,
	}

	testCases := []struct {
		Name        string
		newReq      apis.FlowRequest
		oldReq      apis.FlowRequest
		ExpectValue int
	}{
		{
			Name:        "de-duplicate",
			newReq:      req1,
			oldReq:      req1,
			ExpectValue: 1,
		},
		{
			Name:        "no-deduplicate",
			newReq:      req1,
			oldReq:      req2,
			ExpectValue: 2,
		},
	}

	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()

			fakeController.enqueueJobFlow(testcase.oldReq)
			fakeController.enqueueJobFlow(testcase.newReq)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}

}

func TestJobTemplateHandlers(t *testing.T) {
	const add, update, updateStatus = "add", "update", "update status"
	testCases := []struct {
		Name        string
		event       string
		namespace   string
		phase       jobflowv1alpha1.Phase
		flowNames   []string
		ExpectValue int
	}{
		{Name: "new JobFlow", event: add, namespace: "test", flowNames: []string{"step-a"}, ExpectValue: 1},
		{Name: "running JobFlow, later step", event: add, namespace: "test", phase: jobflowv1alpha1.Running, flowNames: []string{"step-b", "step-a"}, ExpectValue: 1},
		{Name: "succeeded JobFlow", event: add, namespace: "test", phase: jobflowv1alpha1.Succeed, flowNames: []string{"step-a"}, ExpectValue: 0},
		{Name: "other JobTemplate", event: add, namespace: "test", flowNames: []string{"step-b"}, ExpectValue: 0},
		{Name: "other namespace", event: add, namespace: "other", flowNames: []string{"step-a"}, ExpectValue: 0},
		{Name: "spec update", event: update, namespace: "test", flowNames: []string{"step-a"}, ExpectValue: 1},
		{Name: "status update", event: updateStatus, namespace: "test", flowNames: []string{"step-a"}, ExpectValue: 0},
	}
	for _, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			jobFlow := &jobflowv1alpha1.JobFlow{
				ObjectMeta: metav1.ObjectMeta{Namespace: testcase.namespace, Name: "flow"},
				Status:     jobflowv1alpha1.JobFlowStatus{State: jobflowv1alpha1.State{Phase: testcase.phase}},
			}
			for _, name := range testcase.flowNames {
				jobFlow.Spec.Flows = append(jobFlow.Spec.Flows, jobflowv1alpha1.Flow{Name: name})
			}
			fakeController := newFakeController()
			if err := fakeController.jobFlowInformer.Informer().GetIndexer().Add(jobFlow); err != nil {
				t.Fatalf("add jobFlow: %v", err)
			}

			jobTemplate := &jobflowv1alpha1.JobTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "step-a", Generation: 1}}
			updated := jobTemplate.DeepCopy()
			switch testcase.event {
			case add:
				fakeController.addJobTemplate(jobTemplate)
			case update:
				updated.Generation = 2
				fakeController.updateJobTemplate(jobTemplate, updated)
			case updateStatus:
				updated.Status.JobDependsOnList = []string{"flow-step-a"}
				fakeController.updateJobTemplate(jobTemplate, updated)
			}
			if queueLen := fakeController.queue.Len(); queueLen != testcase.ExpectValue {
				t.Errorf("expected: %v, got %v", testcase.ExpectValue, queueLen)
			}
		})
	}
}

func TestAddJobTemplateResetsRetries(t *testing.T) {
	fakeController := newFakeController()
	jobFlow := &jobflowv1alpha1.JobFlow{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "flow"},
		Spec:       jobflowv1alpha1.JobFlowSpec{Flows: []jobflowv1alpha1.Flow{{Name: "step-a"}, {Name: "step-b"}}},
	}
	if err := fakeController.jobFlowInformer.Informer().GetIndexer().Add(jobFlow); err != nil {
		t.Fatalf("add jobFlow: %v", err)
	}

	// Take the request from the queue, so that it is the one the controller really uses.
	fakeController.addJobFlow(jobFlow)
	req, _ := fakeController.queue.Get()
	fakeController.queue.AddRateLimited(req)
	if retries := fakeController.queue.NumRequeues(req); retries != 1 {
		t.Fatalf("expected 1 retry before the jobTemplate is added, got %d", retries)
	}

	fakeController.addJobTemplate(&jobflowv1alpha1.JobTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "step-a"}})
	if retries := fakeController.queue.NumRequeues(req); retries != 0 {
		t.Errorf("expected the retries to start over, got %d", retries)
	}
}

// A JobFlow whose retries ran out must still start once its JobTemplate is created.
func TestJobTemplateCreatedAfterRetries(t *testing.T) {
	fakeController := newFakeController()
	fakeController.maxRequeueNum = 1
	stopCh := make(chan struct{})
	defer close(stopCh)
	go fakeController.Run(stopCh)

	ctx := context.Background()
	jobFlow := &jobflowv1alpha1.JobFlow{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "flow"},
		Spec:       jobflowv1alpha1.JobFlowSpec{Flows: []jobflowv1alpha1.Flow{{Name: "step-a"}}},
	}
	if _, err := fakeController.vcClient.FlowV1alpha1().JobFlows("test").Create(ctx, jobFlow, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create jobFlow: %v", err)
	}
	// The controller records a Warning event when it drops the JobFlow.
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		events, err := fakeController.kubeClient.CoreV1().Events("test").List(ctx, metav1.ListOptions{})
		return err == nil && slices.ContainsFunc(events.Items, func(event corev1.Event) bool {
			return event.Reason == string(jobflowv1alpha1.SyncJobFlowAction)
		}), err
	}); err != nil {
		t.Fatalf("jobFlow was not dropped: %v", err)
	}

	jobTemplate := &jobflowv1alpha1.JobTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "step-a"}}
	if _, err := fakeController.vcClient.FlowV1alpha1().JobTemplates("test").Create(ctx, jobTemplate, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create jobTemplate: %v", err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		jobs, err := fakeController.vcClient.BatchV1alpha1().Jobs("test").List(ctx, metav1.ListOptions{})
		return err == nil && len(jobs.Items) == 1, err
	}); err != nil {
		t.Fatalf("job was not created after the jobTemplate: %v", err)
	}
}
