/*
Copyright 2019 The Volcano Authors.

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

package job

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/apis/pkg/apis/batch/v1alpha1"
	busv1alpha1 "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	schedulingapi "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/controllers/apis"
	"volcano.sh/volcano/pkg/controllers/job/state"
)

func TestAbortedState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "AbortedState-ResumeAction case",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Aborted,
						},
					},
				},
			},
			Action:      busv1alpha1.ResumeJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "AbortedState-AnyOtherAction case",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Aborted,
						},
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testJobUID(testcase.JobInfo.Job)
			absState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = absState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}
			if testcase.Action == busv1alpha1.ResumeJobAction {
				jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
				if err != nil {
					t.Error("Error while retrieving value from Cache")
				}

				if jobInfo.Job.Status.State.Phase != v1alpha1.Restarting {
					t.Error("Expected Phase to be equal to restarting phase")
				}
			}
		})
	}
}

func TestAbortingState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "AbortedState-ResumeAction case",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Aborting,
						},
					},
				},
			},
			Action:      busv1alpha1.ResumeJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "AbortedState-AnyOtherAction case with pods count equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Aborting,
						},
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "AbortedState-AnyOtherAction case with Pods count not equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Pending: 1,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Aborting,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodPending, nil),
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testJobUID(testcase.JobInfo.Job)
			absState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = absState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}
			if testcase.Action == busv1alpha1.ResumeJobAction {
				jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
				if err != nil {
					t.Error("Error while retrieving value from Cache")
				}

				if jobInfo.Job.Status.RetryCount == 0 {
					t.Error("Retry Count should not be zero")
				}
			}

			if testcase.Action != busv1alpha1.ResumeJobAction {
				jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
				if err != nil {
					t.Error("Error while retrieving value from Cache")
				}

				if testcase.JobInfo.Job.Status.Pending == 0 && testcase.JobInfo.Job.Status.Running == 0 && testcase.JobInfo.Job.Status.Terminating == 0 {
					if jobInfo.Job.Status.State.Phase != v1alpha1.Aborted {
						t.Error("Phase Should be aborted")
					}
				} else {
					if jobInfo.Job.Status.State.Phase != v1alpha1.Aborting {
						t.Error("Phase Should be aborted")
					}
				}
			}
		})
	}
}

func TestCompletingState_Execute(t *testing.T) {

	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "CompletingState- With pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Running: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Completing,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.ResumeJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "CompletingState- With pod count equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Completing,
						},
					},
				},
			},
			Action:      busv1alpha1.ResumeJobAction,
			ExpectedVal: nil,
		},
	}

	for i, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = testState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if testcase.JobInfo.Job.Status.Running == 0 && testcase.JobInfo.Job.Status.Pending == 0 && testcase.JobInfo.Job.Status.Terminating == 0 {
				if jobInfo.Job.Status.State.Phase != v1alpha1.Completed {
					fmt.Println(jobInfo.Job.Status.State.Phase)
					t.Errorf("Expected Phase to be Completed State in test case: %d", i)
				}
			} else {
				if jobInfo.Job.Status.State.Phase != v1alpha1.Completing {
					t.Errorf("Expected Phase to be completing state in test case: %d", i)
				}
			}
		})
	}
}

func TestFinishedState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "FinishedState Test Case",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Completed,
						},
					},
				},
			},
			Action:      busv1alpha1.ResumeJobAction,
			ExpectedVal: nil,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = testState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}
		})
	}
}

func TestPendingState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "PendingState- RestartJobAction case With terminating pod count equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- RestartJobAction case With terminating pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- AbortJobAction case With terminating pod count equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
			},
			Action:      busv1alpha1.AbortJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- AbortJobAction case With terminating pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.AbortJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- TerminateJobAction case With terminating pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.TerminateJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- CompleteJobAction case With terminating pod count equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
			},
			Action:      busv1alpha1.CompleteJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- CompleteJobAction case With terminating pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.CompleteJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- EnqueueAction case With Min Available equal to running pods",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MinAvailable: 3,
					},
					Status: v1alpha1.JobStatus{
						Running: 3,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
						"pod3": buildPod(namespace, "pod3", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.EnqueueAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- EnqueueAction case With Min Available not equal to running pods",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MinAvailable: 3,
					},
					Status: v1alpha1.JobStatus{
						Running: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.EnqueueAction,
			ExpectedVal: nil,
		},
		{
			Name: "PendingState- Default case With Min Available equal to running pods",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MinAvailable: 3,
					},
					Status: v1alpha1.JobStatus{
						Running: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Pending,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.SyncJobAction,
			ExpectedVal: nil,
		},
	}

	for i, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			patches := gomonkey.ApplyMethod(reflect.TypeOf(fakecontroller), "GetQueueInfo", func(_ *jobcontroller, _ string) (*schedulingapi.Queue, error) {
				return &schedulingapi.Queue{}, nil
			})

			defer patches.Reset()

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = testState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if testcase.Action == busv1alpha1.RestartJobAction {
				// always jump to restarting firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Restarting {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Restarting, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.AbortJobAction {
				// always jump to aborting firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Aborting {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Aborting, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.TerminateJobAction {
				// always jump to completing firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Terminating {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Terminating, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.CompleteJobAction {
				// always jump to completing firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Completing {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Completing, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.EnqueueAction {
				if jobInfo.Job.Spec.MinAvailable <= jobInfo.Job.Status.Running+jobInfo.Job.Status.Succeeded+jobInfo.Job.Status.Failed {
					if jobInfo.Job.Status.State.Phase != v1alpha1.Running {
						t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Running, jobInfo.Job.Status.State.Phase, i)
					}
				}
			} else {
				if jobInfo.Job.Status.State.Phase != v1alpha1.Pending {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Pending, jobInfo.Job.Status.State.Phase, i)
				}
			}
		})
	}
}

func TestRestartingState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "RestartingState- RetryCount is equal to or greater than MaxRetry",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MaxRetry: 3,
					},
					Status: v1alpha1.JobStatus{
						RetryCount: 3,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Restarting,
						},
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RestartingState- RetryCount is less than MaxRetry",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MaxRetry: 3,
						Tasks: []v1alpha1.TaskSpec{
							{
								Name:     "task1",
								Replicas: 1,
							},
							{
								Name:     "task2",
								Replicas: 1,
							},
						},
					},
					Status: v1alpha1.JobStatus{
						RetryCount:   1,
						MinAvailable: 1,
						Terminating:  0,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Restarting,
						},
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
	}

	for i, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = testState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if testcase.JobInfo.Job.Spec.MaxRetry <= testcase.JobInfo.Job.Status.RetryCount {
				if jobInfo.Job.Status.State.Phase != v1alpha1.Failed {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Failed, jobInfo.Job.Status.State.Phase, i)
				}
			} else {
				if jobInfo.Job.Status.State.Phase != v1alpha1.Pending {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Pending, jobInfo.Job.Status.State.Phase, i)
				}
			}
		})
	}
}

func TestRunningState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "RunningState- RestartJobAction case and Terminating Pods not equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- RestartJobAction case and Terminating Pods equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 0,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
			},
			Action:      busv1alpha1.RestartJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- AbortAction case and Terminating Pods equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 0,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
			},
			Action:      busv1alpha1.AbortJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- AbortAction case and Terminating Pods not equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.AbortJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- TerminateJobAction case and Terminating Pods equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 0,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
			},
			Action:      busv1alpha1.TerminateJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- TerminateJobAction case and Terminating Pods not equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.TerminateJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- CompleteJobAction case and Terminating Pods equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 0,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
			},
			Action:      busv1alpha1.CompleteJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- CompleteJobAction case and Terminating Pods not equal to 0",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{},
					Status: v1alpha1.JobStatus{
						Terminating: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.CompleteJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- Default case and Total is equal to failed+succeeded",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						Tasks: []v1alpha1.TaskSpec{
							{
								Name:     "task1",
								Replicas: 2,
								Template: v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name: "task1",
									},
								},
							},
						},
					},
					Status: v1alpha1.JobStatus{
						Succeeded: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"job1-task1-0": buildPod(namespace, "pod1", v1.PodSucceeded, nil),
						"job1-task1-1": buildPod(namespace, "pod2", v1.PodSucceeded, nil),
					},
				},
			},
			Action:      busv1alpha1.SyncJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- Default case and Total is not equal to failed+succeeded",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						Tasks: []v1alpha1.TaskSpec{
							{
								Name:     "task1",
								Replicas: 2,
								Template: v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name: "task1",
									},
								},
							},
						},
					},
					Status: v1alpha1.JobStatus{
						Succeeded: 1,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"job1-task1-0": buildPod(namespace, "pod1", v1.PodSucceeded, nil),
					},
				},
			},
			Action:      busv1alpha1.SyncJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- Default case and running back to pending When pending equal to total",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MinAvailable: 3,
						Tasks: []v1alpha1.TaskSpec{
							{
								Name:     "task1",
								Replicas: 5,
								Template: v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name: "task1",
									},
								},
							},
						},
					},
					Status: v1alpha1.JobStatus{
						Pending: 5,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"job1-task1-0": buildPod(namespace, "pod1", v1.PodPending, nil),
						"job1-task1-1": buildPod(namespace, "pod2", v1.PodPending, nil),
						"job1-task1-2": buildPod(namespace, "pod3", v1.PodPending, nil),
						"job1-task1-3": buildPod(namespace, "pod4", v1.PodPending, nil),
						"job1-task1-4": buildPod(namespace, "pod5", v1.PodPending, nil),
					},
				},
			},
			Action:      busv1alpha1.SyncJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- Default case and running back to pending When pods status pending>(total-minAvailable)",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MinAvailable: 3,
						Tasks: []v1alpha1.TaskSpec{
							{
								Name:     "task1",
								Replicas: 5,
								Template: v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name: "task1",
									},
								},
							},
						},
					},
					Status: v1alpha1.JobStatus{
						Pending: 3,
						Running: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"job1-task1-0": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"job1-task1-1": buildPod(namespace, "pod2", v1.PodRunning, nil),
						"job1-task1-2": buildPod(namespace, "pod3", v1.PodPending, nil),
						"job1-task1-3": buildPod(namespace, "pod4", v1.PodPending, nil),
						"job1-task1-4": buildPod(namespace, "pod5", v1.PodPending, nil),
					},
				},
			},
			Action:      busv1alpha1.SyncJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "RunningState- Default case and keep running When pods status pending<=(total-minAvailable)",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Spec: v1alpha1.JobSpec{
						MinAvailable: 3,
						Tasks: []v1alpha1.TaskSpec{
							{
								Name:     "task1",
								Replicas: 5,
								Template: v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Name: "task1",
									},
								},
							},
						},
					},
					Status: v1alpha1.JobStatus{
						Pending:   2,
						Running:   1,
						Succeeded: 1,
						Failed:    1,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Running,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"job1-task1-0": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"job1-task1-1": buildPod(namespace, "pod2", v1.PodSucceeded, nil),
						"job1-task1-2": buildPod(namespace, "pod3", v1.PodFailed, nil),
						"job1-task1-3": buildPod(namespace, "pod4", v1.PodPending, nil),
						"job1-task1-4": buildPod(namespace, "pod5", v1.PodPending, nil),
					},
				},
			},
			Action:      busv1alpha1.SyncJobAction,
			ExpectedVal: nil,
		},
	}

	for i, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			patches := gomonkey.ApplyMethod(reflect.TypeOf(fakecontroller), "GetQueueInfo", func(_ *jobcontroller, _ string) (*schedulingapi.Queue, error) {
				return &schedulingapi.Queue{}, nil
			})

			defer patches.Reset()

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = testState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if testcase.Action == busv1alpha1.RestartJobAction {
				// always jump to restarting firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Restarting {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Restarting, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.AbortJobAction {
				// always jump to aborting firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Aborting {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Aborting, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.TerminateJobAction {
				// always jump to terminating firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Terminating {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Terminating, jobInfo.Job.Status.State.Phase, i)
				}
			} else if testcase.Action == busv1alpha1.CompleteJobAction {
				// always jump to completing firstly
				if jobInfo.Job.Status.State.Phase != v1alpha1.Completing {
					t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Completing, jobInfo.Job.Status.State.Phase, i)
				}
			} else {
				total := state.TotalTasks(testcase.JobInfo.Job)
				if total == testcase.JobInfo.Job.Status.Succeeded+testcase.JobInfo.Job.Status.Failed {
					if jobInfo.Job.Status.State.Phase != v1alpha1.Completed {
						t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Completed, jobInfo.Job.Status.State.Phase, i)
					}
				} else if testcase.JobInfo.Job.Status.Pending > total-testcase.JobInfo.Job.Spec.MinAvailable {
					if jobInfo.Job.Status.State.Phase != v1alpha1.Pending {
						t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Pending, jobInfo.Job.Status.State.Phase, i)
					}
				} else {
					if jobInfo.Job.Status.State.Phase != v1alpha1.Running {
						t.Errorf("Expected Job phase to %s, but got %s in case %d", v1alpha1.Running, jobInfo.Job.Status.State.Phase, i)
					}
				}
			}
		})
	}
}

func TestTerminatingState_Execute(t *testing.T) {
	namespace := "test"

	testcases := []struct {
		Name        string
		JobInfo     *apis.JobInfo
		Action      busv1alpha1.Action
		ExpectedVal error
	}{
		{
			Name: "TerminatingState- With pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						Running: 2,
						State: v1alpha1.JobState{
							Phase: v1alpha1.Terminating,
						},
					},
				},
				Pods: map[string]map[string]*v1.Pod{
					"task1": {
						"pod1": buildPod(namespace, "pod1", v1.PodRunning, nil),
						"pod2": buildPod(namespace, "pod2", v1.PodRunning, nil),
					},
				},
			},
			Action:      busv1alpha1.TerminateJobAction,
			ExpectedVal: nil,
		},
		{
			Name: "TerminatingState- With pod count not equal to zero",
			JobInfo: &apis.JobInfo{
				Namespace: namespace,
				Name:      "jobinfo1",
				Job: &v1alpha1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "Job1",
						Namespace:       namespace,
						ResourceVersion: "100",
					},
					Status: v1alpha1.JobStatus{
						State: v1alpha1.JobState{
							Phase: v1alpha1.Terminating,
						},
					},
				},
			},
			Action:      busv1alpha1.TerminateJobAction,
			ExpectedVal: nil,
		},
	}

	for i, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testJobUID(testcase.JobInfo.Job), metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			err = fakecontroller.cache.Add(testcase.JobInfo.Job)
			if err != nil {
				t.Error("Error while adding Job in cache")
			}

			err = testState.Execute(state.Action{Action: testcase.Action})
			if err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if testcase.JobInfo.Job.Status.Running == 0 && testcase.JobInfo.Job.Status.Pending == 0 && testcase.JobInfo.Job.Status.Terminating == 0 {

				if jobInfo.Job.Status.State.Phase != v1alpha1.Terminated {
					fmt.Println(jobInfo.Job.Status.State.Phase)
					t.Errorf("Expected Phase to be Terminated State in test case: %d", i)
				}
			} else {
				if jobInfo.Job.Status.State.Phase != v1alpha1.Terminating {
					t.Errorf("Expected Phase to be Terminating state in test case: %d", i)
				}
			}
		})
	}
}

// TestRunningStateScheduleRestart covers the terminal decision point of the
// running state: when the decision would fail the job but a failed pod still
// has an eligible restart policy, the restart intent is recorded on the job
// status and its execution scheduled, instead of failing the job.
func TestRunningStateScheduleRestart(t *testing.T) {
	namespace := "test"

	newJobInfo := func(policies []v1alpha1.LifecyclePolicy, retryCount, maxRetry int32,
		pendingRestart *v1alpha1.PendingRestart) *apis.JobInfo {
		return &apis.JobInfo{
			Namespace: namespace,
			Name:      "jobinfo1",
			Job: &v1alpha1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "Job1",
					Namespace:       namespace,
					ResourceVersion: "100",
				},
				Spec: v1alpha1.JobSpec{
					MaxRetry:     maxRetry,
					MinAvailable: 2,
					Policies:     policies,
					Tasks: []v1alpha1.TaskSpec{
						{Name: "task1", Replicas: 1},
						{Name: "task2", Replicas: 1},
					},
				},
				Status: v1alpha1.JobStatus{
					RetryCount:     retryCount,
					PendingRestart: pendingRestart,
					Succeeded:      1,
					Failed:         1,
					State: v1alpha1.JobState{
						Phase: v1alpha1.Running,
					},
				},
			},
			Pods: map[string]map[string]*v1.Pod{
				"task1": {"Job1-task1-0": buildPod(namespace, "Job1-task1-0", v1.PodFailed, nil)},
				"task2": {"Job1-task2-0": buildPod(namespace, "Job1-task2-0", v1.PodSucceeded, nil)},
			},
		}
	}

	restartPolicy := []v1alpha1.LifecyclePolicy{
		{Events: []busv1alpha1.Event{busv1alpha1.PodFailedEvent}, Action: busv1alpha1.RestartJobAction},
	}

	testcases := []struct {
		Name               string
		JobInfo            *apis.JobInfo
		InjectHooks        bool
		ExpectedPhase      v1alpha1.JobPhase
		ExpectedPending    *v1alpha1.PendingRestart
		ExpectedScheduled  int
		ExpectedRetryCount int32
	}{
		{
			Name:               "eligible restart keeps the job running and records the intent",
			JobInfo:            newJobInfo(restartPolicy, 0, 3, nil),
			InjectHooks:        true,
			ExpectedPhase:      v1alpha1.Running,
			ExpectedPending:    &v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 0},
			ExpectedScheduled:  1,
			ExpectedRetryCount: 0,
		},
		{
			Name: "intent already recorded for this round schedules nothing new",
			JobInfo: newJobInfo(restartPolicy, 0, 3,
				&v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 0}),
			InjectHooks:        true,
			ExpectedPhase:      v1alpha1.Running,
			ExpectedPending:    &v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 0},
			ExpectedScheduled:  0,
			ExpectedRetryCount: 0,
		},
		{
			Name: "intent from a superseded round is replaced by a fresh one",
			JobInfo: newJobInfo(restartPolicy, 0, 3,
				&v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 4}),
			InjectHooks:        true,
			ExpectedPhase:      v1alpha1.Running,
			ExpectedPending:    &v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 0},
			ExpectedScheduled:  1,
			ExpectedRetryCount: 0,
		},
		{
			Name:               "no restart policy fails the job as before",
			JobInfo:            newJobInfo(nil, 0, 3, nil),
			InjectHooks:        true,
			ExpectedPhase:      v1alpha1.Failed,
			ExpectedPending:    nil,
			ExpectedScheduled:  0,
			ExpectedRetryCount: 0,
		},
		{
			Name:               "exhausted retry budget fails the job as before",
			JobInfo:            newJobInfo(restartPolicy, 3, 3, nil),
			InjectHooks:        true,
			ExpectedPhase:      v1alpha1.Failed,
			ExpectedPending:    nil,
			ExpectedScheduled:  0,
			ExpectedRetryCount: 3,
		},
		{
			Name:               "without injected hooks the job fails as before",
			JobInfo:            newJobInfo(restartPolicy, 0, 3, nil),
			InjectHooks:        false,
			ExpectedPhase:      v1alpha1.Failed,
			ExpectedPending:    nil,
			ExpectedScheduled:  0,
			ExpectedRetryCount: 0,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testJobUID(testcase.JobInfo.Job)
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob
			state.SyncJob = fakecontroller.syncJob

			scheduled := 0
			if testcase.InjectHooks {
				state.FindEligibleRestart = fakecontroller.eligibleRestart
				state.ScheduleRestart = func(_ *apis.JobInfo, _ state.Action, _ time.Duration) {
					scheduled++
				}
			} else {
				state.FindEligibleRestart = nil
				state.ScheduleRestart = nil
			}
			defer func() {
				state.FindEligibleRestart = nil
				state.ScheduleRestart = nil
			}()

			patches := gomonkey.ApplyMethod(reflect.TypeOf(fakecontroller), "GetQueueInfo", func(_ *jobcontroller, _ string) (*schedulingapi.Queue, error) {
				return &schedulingapi.Queue{}, nil
			})
			defer patches.Reset()

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testcase.JobInfo.Job, metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			if err := fakecontroller.cache.Add(testcase.JobInfo.Job); err != nil {
				t.Error("Error while adding Job in cache")
			}

			if err := testState.Execute(state.Action{Action: busv1alpha1.SyncJobAction}); err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if jobInfo.Job.Status.State.Phase != testcase.ExpectedPhase {
				t.Errorf("Expected Job phase to be %s, but got %s", testcase.ExpectedPhase, jobInfo.Job.Status.State.Phase)
			}
			if scheduled != testcase.ExpectedScheduled {
				t.Errorf("Expected %d scheduled restarts, but got %d", testcase.ExpectedScheduled, scheduled)
			}
			if jobInfo.Job.Status.RetryCount != testcase.ExpectedRetryCount {
				t.Errorf("Expected RetryCount to be %d, but got %d", testcase.ExpectedRetryCount, jobInfo.Job.Status.RetryCount)
			}
			if !reflect.DeepEqual(jobInfo.Job.Status.PendingRestart, testcase.ExpectedPending) {
				t.Errorf("Expected PendingRestart %+v, but got %+v", testcase.ExpectedPending, jobInfo.Job.Status.PendingRestart)
			}
		})
	}
}

// TestRestartFromPendingRestart covers the conversion of a recorded restart
// intent back to an executable action.
func TestRestartFromPendingRestart(t *testing.T) {
	namespace := "test"

	newJob := func(pr *v1alpha1.PendingRestart, version int32) *apis.JobInfo {
		return &apis.JobInfo{
			Namespace: namespace,
			Name:      "jobinfo1",
			Job: &v1alpha1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "Job1", Namespace: namespace},
				Status: v1alpha1.JobStatus{
					Version:        version,
					PendingRestart: pr,
				},
			},
		}
	}

	testcases := []struct {
		Name            string
		JobInfo         *apis.JobInfo
		ExpectFound     bool
		ExpectAction    busv1alpha1.Action
		ExpectTarget    state.Target
		ExpectPreempted bool
	}{
		{
			Name:        "no intent reports none",
			JobInfo:     newJob(nil, 0),
			ExpectFound: false,
		},
		{
			Name: "stale intent from a superseded round reports none",
			JobInfo: newJob(&v1alpha1.PendingRestart{
				Action: busv1alpha1.RestartJobAction, JobVersion: 3,
			}, 4),
			ExpectFound: false,
		},
		{
			Name: "non-restart intent reports none",
			JobInfo: newJob(&v1alpha1.PendingRestart{
				Action: busv1alpha1.AbortJobAction, JobVersion: 4,
			}, 4),
			ExpectFound: false,
		},
		{
			Name: "recorded job-wide intent converts to the action",
			JobInfo: newJob(&v1alpha1.PendingRestart{
				Action:     busv1alpha1.RestartJobAction,
				Preempted:  true,
				JobVersion: 4,
			}, 4),
			ExpectFound:     true,
			ExpectAction:    busv1alpha1.RestartJobAction,
			ExpectPreempted: true,
		},
		{
			Name: "recorded scoped intent converts with its target",
			JobInfo: newJob(&v1alpha1.PendingRestart{
				Action: busv1alpha1.RestartPodAction,
				Target: v1alpha1.RestartTarget{
					TaskName: "task1",
					PodName:  "job1-task1-0",
					PodUID:   "pod-uid",
					Type:     string(state.TargetTypePod),
				},
				JobVersion: 4,
			}, 4),
			ExpectFound:  true,
			ExpectAction: busv1alpha1.RestartPodAction,
			ExpectTarget: state.Target{
				TaskName: "task1",
				PodName:  "job1-task1-0",
				PodUID:   "pod-uid",
				Type:     state.TargetTypePod,
			},
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			action, found := state.RestartFromPendingRestart(testcase.JobInfo)
			if found != testcase.ExpectFound {
				t.Errorf("Expected found=%v, but got %v", testcase.ExpectFound, found)
			}
			if !found {
				return
			}
			if action.Action != testcase.ExpectAction {
				t.Errorf("Expected action %v, but got %v", testcase.ExpectAction, action.Action)
			}
			if action.Target != testcase.ExpectTarget {
				t.Errorf("Expected target %+v, but got %+v", testcase.ExpectTarget, action.Target)
			}
			if action.Preempted != testcase.ExpectPreempted {
				t.Errorf("Expected preempted=%v, but got %v", testcase.ExpectPreempted, action.Preempted)
			}
		})
	}
}

// TestFinishedStateRecovery covers stranded restart requests reaching a
// failed job: only restart actions recover it, bounded by the retry budget,
// and consuming the restart clears any recorded intent.
func TestFinishedStateRecovery(t *testing.T) {
	namespace := "test"

	newJobInfo := func(phase v1alpha1.JobPhase, retryCount, maxRetry int32,
		pendingRestart *v1alpha1.PendingRestart) *apis.JobInfo {
		return &apis.JobInfo{
			Namespace: namespace,
			Name:      "jobinfo1",
			Job: &v1alpha1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "Job1",
					Namespace:       namespace,
					ResourceVersion: "100",
				},
				Spec: v1alpha1.JobSpec{MaxRetry: maxRetry},
				Status: v1alpha1.JobStatus{
					RetryCount:     retryCount,
					PendingRestart: pendingRestart,
					State:          v1alpha1.JobState{Phase: phase},
				},
			},
			Pods: map[string]map[string]*v1.Pod{
				"task1": {"Job1-task1-0": buildPod(namespace, "Job1-task1-0", v1.PodFailed, nil)},
			},
		}
	}

	testcases := []struct {
		Name               string
		JobInfo            *apis.JobInfo
		Action             state.Action
		ExpectedPhase      v1alpha1.JobPhase
		ExpectedRetryCount int32
	}{
		{
			Name: "failed job with stranded restart request and retries left recovers",
			JobInfo: newJobInfo(v1alpha1.Failed, 0, 3,
				&v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 0}),
			Action:             state.Action{Action: busv1alpha1.RestartJobAction},
			ExpectedPhase:      v1alpha1.Restarting,
			ExpectedRetryCount: 1,
		},
		{
			Name: "failed job with exhausted retry budget is not restarted",
			JobInfo: newJobInfo(v1alpha1.Failed, 3, 3,
				&v1alpha1.PendingRestart{Action: busv1alpha1.RestartJobAction, JobVersion: 0}),
			Action:             state.Action{Action: busv1alpha1.RestartJobAction},
			ExpectedPhase:      v1alpha1.Failed,
			ExpectedRetryCount: 3,
		},
		{
			Name:               "completed job is never restarted",
			JobInfo:            newJobInfo(v1alpha1.Completed, 0, 3, nil),
			Action:             state.Action{Action: busv1alpha1.RestartJobAction},
			ExpectedPhase:      v1alpha1.Completed,
			ExpectedRetryCount: 0,
		},
		{
			Name:               "failed job keeps the original behavior for non-restart actions",
			JobInfo:            newJobInfo(v1alpha1.Failed, 0, 3, nil),
			Action:             state.Action{Action: busv1alpha1.SyncJobAction},
			ExpectedPhase:      v1alpha1.Failed,
			ExpectedRetryCount: 0,
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.Name, func(t *testing.T) {
			testJobUID(testcase.JobInfo.Job)
			testState := state.NewState(testcase.JobInfo)

			fakecontroller := newFakeController()
			state.KillJob = fakecontroller.killJob

			_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), testcase.JobInfo.Job, metav1.CreateOptions{})
			if err != nil {
				t.Error("Error while creating Job")
			}

			if err := fakecontroller.cache.Add(testcase.JobInfo.Job); err != nil {
				t.Error("Error while adding Job in cache")
			}

			if err := testState.Execute(testcase.Action); err != nil {
				t.Errorf("Expected Error not to occur but got: %s", err)
			}

			jobInfo, err := fakecontroller.cache.Get(testcase.JobInfo.Job.UID)
			if err != nil {
				t.Error("Error while retrieving value from Cache")
			}

			if jobInfo.Job.Status.State.Phase != testcase.ExpectedPhase {
				t.Errorf("Expected Job phase to be %s, but got %s", testcase.ExpectedPhase, jobInfo.Job.Status.State.Phase)
			}
			if jobInfo.Job.Status.RetryCount != testcase.ExpectedRetryCount {
				t.Errorf("Expected RetryCount to be %d, but got %d", testcase.ExpectedRetryCount, jobInfo.Job.Status.RetryCount)
			}
			if jobInfo.Job.Status.PendingRestart != nil {
				t.Errorf("Expected the restart intent to be consumed, but got %+v", jobInfo.Job.Status.PendingRestart)
			}
		})
	}
}

// TestRecordedRestartReplay drives the request path end to end: a job whose
// restart intent was recorded but whose compensating request was dropped by
// a controller restart recovers on the next sync request, which replays the
// recorded intent instead of performing a plain sync.
func TestRecordedRestartReplay(t *testing.T) {
	namespace := "test"

	jobInfo := &apis.JobInfo{
		Namespace: namespace,
		Name:      "jobinfo1",
		Job: &v1alpha1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "Job1",
				Namespace:       namespace,
				ResourceVersion: "100",
			},
			Spec: v1alpha1.JobSpec{MaxRetry: 3},
			Status: v1alpha1.JobStatus{
				RetryCount: 0,
				// The intent was recorded at the terminal decision point
				// and its request was dropped by the controller restart.
				PendingRestart: &v1alpha1.PendingRestart{
					Action:     busv1alpha1.RestartJobAction,
					JobVersion: 0,
				},
				State: v1alpha1.JobState{Phase: v1alpha1.Running},
			},
		},
		Pods: map[string]map[string]*v1.Pod{
			"task1": {"Job1-task1-0": buildPod(namespace, "Job1-task1-0", v1.PodFailed, nil)},
		},
	}
	testJobUID(jobInfo.Job)

	fakecontroller := newFakeController()
	state.KillJob = fakecontroller.killJob
	state.SyncJob = fakecontroller.syncJob
	state.FindEligibleRestart = fakecontroller.eligibleRestart
	state.ScheduleRestart = func(_ *apis.JobInfo, _ state.Action, _ time.Duration) {}
	defer func() {
		state.FindEligibleRestart = nil
		state.ScheduleRestart = nil
	}()

	_, err := fakecontroller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), jobInfo.Job, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("Error while creating Job")
	}

	if err := fakecontroller.cache.Add(jobInfo.Job); err != nil {
		t.Fatal("Error while adding Job in cache")
	}

	// The informer relist after the controller restart replists the job and
	// enqueues an out-of-sync request.
	req := apis.Request{
		Namespace: jobInfo.Job.Namespace,
		JobName:   jobInfo.Job.Name,
		JobUid:    jobInfo.Job.UID,
		Event:     busv1alpha1.OutOfSyncEvent,
	}
	fakecontroller.enqueueJobRequest(req)

	workerIndex := -1
	for i, queue := range fakecontroller.queueList {
		if queue.Len() > 0 {
			workerIndex = i
			break
		}
	}
	if workerIndex < 0 {
		t.Fatal("Expected the request to be enqueued")
	}

	if !fakecontroller.processNextReq(uint32(workerIndex)) {
		t.Fatal("Expected the request to be processed")
	}

	replayed, err := fakecontroller.cache.Get(jobInfo.Job.UID)
	if err != nil {
		t.Fatal("Error while retrieving value from Cache")
	}
	if replayed.Job.Status.State.Phase != v1alpha1.Restarting {
		t.Errorf("Expected the replayed restart to enter %s, but got %s",
			v1alpha1.Restarting, replayed.Job.Status.State.Phase)
	}
	if replayed.Job.Status.RetryCount != 1 {
		t.Errorf("Expected the replayed restart to consume one retry, but got %d", replayed.Job.Status.RetryCount)
	}
	if replayed.Job.Status.PendingRestart != nil {
		t.Errorf("Expected the replayed restart to consume the intent, but got %+v", replayed.Job.Status.PendingRestart)
	}
	if replayed.Job.Status.Version != 1 {
		t.Errorf("Expected the replayed restart to bump the job version to 1, but got %d", replayed.Job.Status.Version)
	}
}
