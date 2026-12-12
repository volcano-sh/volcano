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

package jobtemplate

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	jobflowv1alpha1 "volcano.sh/apis/pkg/apis/flow/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/apis"
)

func TestAddJobTemplateFunc(t *testing.T) {
	namespace := "test"

	testCases := []struct {
		Name        string
		jobTemplate *jobflowv1alpha1.JobTemplate
		ExpectValue int
	}{
		{
			Name: "AddJobTemplate Success",
			jobTemplate: &jobflowv1alpha1.JobTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "jobtemplate1",
					Namespace: namespace,
				},
			},
			ExpectValue: 1,
		},
	}
	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()
			fakeController.addJobTemplate(testcase.jobTemplate)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}
}

func TestAddJob(t *testing.T) {
	namespace := "test"

	testCases := []struct {
		Name        string
		job         *batch.Job
		ExpectValue int
	}{
		{
			Name: "AddJob Success",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "job1",
					Namespace:   namespace,
					Labels:      map[string]string{CreatedByJobTemplate: "volcano.sh/createdByJobTemplate"},
					Annotations: map[string]string{CreatedByJobTemplate: "test.jobtemplate1"},
				},
			},
			ExpectValue: 1,
		},
	}
	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()
			fakeController.addJob(testcase.job)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}
}

func TestDeleteJob(t *testing.T) {
	namespace := "test"
	job := &batch.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "job1",
			Namespace: namespace,
			Labels:    map[string]string{CreatedByJobTemplate: GetTemplateString(namespace, "jobtemplate1")},
		},
	}
	expectReq := apis.FlowRequest{Namespace: namespace, JobTemplateName: "jobtemplate1"}

	testCases := []struct {
		Name      string
		obj       interface{}
		ExpectReq *apis.FlowRequest
	}{
		{
			Name:      "deleted job created by a JobTemplate",
			obj:       job,
			ExpectReq: &expectReq,
		},
		{
			Name:      "tombstone of a job created by a JobTemplate",
			obj:       cache.DeletedFinalStateUnknown{Key: namespace + "/job1", Obj: job},
			ExpectReq: &expectReq,
		},
		{
			Name: "deleted job not created by a JobTemplate",
			obj: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "job2", Namespace: namespace},
			},
		},
	}
	for i, testcase := range testCases {
		t.Run(testcase.Name, func(t *testing.T) {
			fakeController := newFakeController()
			fakeController.deleteJob(testcase.obj)
			if testcase.ExpectReq == nil {
				if queueLen := fakeController.queue.Len(); queueLen != 0 {
					t.Errorf("case %d (%s): expected an empty queue, got %d requests", i, testcase.Name, queueLen)
				}
				return
			}
			if queueLen := fakeController.queue.Len(); queueLen != 1 {
				t.Fatalf("case %d (%s): expected 1 request, got %d", i, testcase.Name, queueLen)
			}
			if req, _ := fakeController.queue.Get(); req != *testcase.ExpectReq {
				t.Errorf("case %d (%s): expected request %v, got %v", i, testcase.Name, *testcase.ExpectReq, req)
			}
		})
	}
}

func TestEnqueueJobTemplate(t *testing.T) {

	namespace := "test"

	req1 := apis.FlowRequest{
		Namespace:       namespace,
		JobTemplateName: "name1",

		Action: jobflowv1alpha1.SyncJobTemplateAction,
	}
	req2 := apis.FlowRequest{
		Namespace:       namespace,
		JobTemplateName: "name2",

		Action: jobflowv1alpha1.SyncJobTemplateAction,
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

			fakeController.enqueueJobTemplate(testcase.oldReq)
			fakeController.enqueueJobTemplate(testcase.newReq)
			queueLen := fakeController.queue.Len()
			if testcase.ExpectValue != queueLen {
				t.Errorf("case %d (%s): expected: %v, got %v ", i, testcase.Name, testcase.ExpectValue, queueLen)
			}
		})
	}

}
