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

package job

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	busv1alpha1 "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/apis"
	"volcano.sh/volcano/pkg/controllers/job/state"
)

func TestResumeAbortedOrAbortingJobDeletesFailedPods(t *testing.T) {
	tests := []struct {
		name              string
		initialPhase      batchv1alpha1.JobPhase
		action            busv1alpha1.Action
		retryCount        int32
		maxRetry          int32
		wantPodDeleted    bool
		wantResultPhase   batchv1alpha1.JobPhase
		wantResultRetries int32
	}{
		{
			name:              "Aborted + ResumeJobAction deletes retained Failed pod when retries remain",
			initialPhase:      batchv1alpha1.Aborted,
			action:            busv1alpha1.ResumeJobAction,
			retryCount:        0,
			maxRetry:          3,
			wantPodDeleted:    true,
			wantResultPhase:   batchv1alpha1.Restarting,
			wantResultRetries: 1,
		},
		{
			name:              "Aborting + ResumeJobAction deletes retained Failed pod when retries remain",
			initialPhase:      batchv1alpha1.Aborting,
			action:            busv1alpha1.ResumeJobAction,
			retryCount:        0,
			maxRetry:          3,
			wantPodDeleted:    true,
			wantResultPhase:   batchv1alpha1.Restarting,
			wantResultRetries: 1,
		},
		{
			name:              "Aborted + ResumeJobAction retains Failed pod on last retry",
			initialPhase:      batchv1alpha1.Aborted,
			action:            busv1alpha1.ResumeJobAction,
			retryCount:        2,
			maxRetry:          3,
			wantPodDeleted:    false,
			wantResultPhase:   batchv1alpha1.Restarting,
			wantResultRetries: 3,
		},
		{
			name:              "Aborted + AbortJobAction still retains Failed pod",
			initialPhase:      batchv1alpha1.Aborted,
			action:            busv1alpha1.AbortJobAction,
			retryCount:        0,
			maxRetry:          3,
			wantPodDeleted:    false,
			wantResultPhase:   batchv1alpha1.Aborted,
			wantResultRetries: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace := "default"
			jobName := "job-resume"
			failedPodName := "job-resume-worker-1"

			job := &batchv1alpha1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:            jobName,
					Namespace:       namespace,
					UID:             "uid-job-resume",
					ResourceVersion: "1",
				},
				Spec: batchv1alpha1.JobSpec{
					MinAvailable: 2,
					MaxRetry:     tt.maxRetry,
					Tasks: []batchv1alpha1.TaskSpec{
						{
							Name:     "worker",
							Replicas: 2,
						},
					},
				},
				Status: batchv1alpha1.JobStatus{
					State:      batchv1alpha1.JobState{Phase: tt.initialPhase},
					RetryCount: tt.retryCount,
					Failed:     1,
				},
			}

			failedPod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      failedPodName,
					Namespace: namespace,
					UID:       "uid-failed-pod",
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(job, batchv1alpha1.SchemeGroupVersion.WithKind("Job")),
					},
					Annotations: map[string]string{
						batchv1alpha1.JobNameKey:  jobName,
						batchv1alpha1.TaskSpecKey: "worker",
						batchv1alpha1.JobVersion:  "0",
					},
				},
				Status: v1.PodStatus{
					Phase: v1.PodFailed,
				},
			}

			jobInfo := &apis.JobInfo{
				Namespace: namespace,
				Name:      jobName,
				Job:       job,
				Pods: map[string]map[string]*v1.Pod{
					"worker": {
						failedPodName: failedPod,
					},
				},
			}

			controller := newFakeController()
			_, err := controller.vcClient.BatchV1alpha1().Jobs(namespace).Create(context.TODO(), job, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = controller.kubeClient.CoreV1().Pods(namespace).Create(context.TODO(), failedPod, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, controller.cache.Add(job))
			require.NoError(t, controller.cache.AddPod(failedPod))

			jobState := state.NewState(jobInfo)
			require.NotNil(t, jobState)
			require.NoError(t, jobState.Execute(state.Action{Action: tt.action}))

			updatedJob, err := controller.vcClient.BatchV1alpha1().Jobs(namespace).Get(context.TODO(), jobName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantResultPhase, updatedJob.Status.State.Phase)
			assert.Equal(t, tt.wantResultRetries, updatedJob.Status.RetryCount)

			_, getErr := controller.kubeClient.CoreV1().Pods(namespace).Get(context.TODO(), failedPodName, metav1.GetOptions{})
			if tt.wantPodDeleted {
				assert.Error(t, getErr, "stale Failed pod should be deleted on ResumeJobAction")
			} else {
				assert.NoError(t, getErr, "Failed pod should be retained")
			}
		})
	}
}
