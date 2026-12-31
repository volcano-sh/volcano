/*
Copyright 2018 The Kubernetes Authors.
Copyright 2025 The Volcano Authors.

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

package cronjob

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	batchv1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	volcanoclient "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	jobhelpers "volcano.sh/volcano/pkg/controllers/job/helpers"
)

func TestCreateJobRefetchesConflictingJob(t *testing.T) {
	scheduledTime := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	cronJob := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "cj", Namespace: "team-a", UID: "cj-uid"},
	}

	existing := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            getJobName(cronJob, scheduledTime),
			Namespace:       cronJob.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cronJob, controllerKind)},
		},
	}

	vcClient := volcanoclient.NewSimpleClientset(existing)
	cc := newFakeController()
	cc.vcClient = vcClient
	cc.jobClient = &realJobClient{}

	got, err := cc.createJob(cronJob, scheduledTime)
	if err != nil {
		t.Fatalf("createJob returned %v, want the existing job", err)
	}
	if got.Namespace != cronJob.Namespace {
		t.Fatalf("refetched job namespace = %q, want %q", got.Namespace, cronJob.Namespace)
	}
}

func TestCreateJobNamesForSchedule(t *testing.T) {
	scheduledTime := time.Date(2026, 9, 7, 12, 0, 10, 0, time.UTC)

	for _, tc := range []struct {
		name          string
		schedule      string
		firstRun      time.Time
		secondRun     time.Time
		wantDifferent bool
	}{
		{name: "sub-minute runs", schedule: "@every 10s", firstRun: scheduledTime, secondRun: scheduledTime.Add(10 * time.Second), wantDifferent: true},
		{name: "minute cadence retains its name", schedule: "@every 1m", firstRun: scheduledTime, secondRun: scheduledTime.Add(time.Minute)},
		{name: "cron expression retains its name", schedule: "* * * * *", firstRun: scheduledTime.Truncate(time.Minute), secondRun: scheduledTime.Truncate(time.Minute).Add(time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cronJob := &batchv1.CronJob{
				ObjectMeta: metav1.ObjectMeta{Name: "cj", Namespace: "team-a", UID: "cj-uid"},
				Spec:       batchv1.CronJobSpec{Schedule: tc.schedule},
			}
			vcClient := volcanoclient.NewSimpleClientset()
			cc := newFakeController()
			cc.vcClient = vcClient
			cc.jobClient = &realJobClient{}

			first, err := cc.createJob(cronJob, tc.firstRun)
			require.NoError(t, err)
			require.NotNil(t, first)
			second, err := cc.createJob(cronJob, tc.secondRun)
			require.NoError(t, err)
			require.NotNil(t, second)
			retry, err := cc.createJob(cronJob, tc.secondRun)
			require.NoError(t, err)
			require.NotNil(t, retry)
			assert.Equal(t, second.Name, retry.Name, "retry must reuse the scheduled Job")

			if tc.wantDifferent {
				assert.NotEqual(t, first.Name, second.Name, "separate starts must create separate Jobs")
			} else {
				assert.Equal(t, fmt.Sprintf("%s-%d", cronJob.Name, tc.firstRun.Unix()/60), first.Name)
			}
			jobs, err := vcClient.BatchV1alpha1().Jobs(cronJob.Namespace).List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, jobs.Items, 2)
		})
	}
}

func TestCreateJobNameFitsPodName(t *testing.T) {
	scheduledTime := time.Date(2026, 9, 7, 12, 0, 10, 0, time.UTC)
	cronJob := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 50), Namespace: "team-a", UID: "cj-uid"},
		Spec:       batchv1.CronJobSpec{Schedule: "@every 10s"},
	}
	cc := newFakeController()
	cc.vcClient = volcanoclient.NewSimpleClientset()
	cc.jobClient = &realJobClient{}

	job, err := cc.createJob(cronJob, scheduledTime)
	require.NoError(t, err)
	require.NotNil(t, job)

	legacyPodName := jobhelpers.MakePodName(fmt.Sprintf("%s-%d", cronJob.Name, scheduledTime.Unix()/60), "x", 0)
	require.Len(t, legacyPodName, 63, "fixture must fit before the sub-minute naming change")
	podName := jobhelpers.MakePodName(job.Name, "x", 0)
	assert.LessOrEqual(t, len(podName), 63)
	assert.Empty(t, validation.IsQualifiedName(podName))
	assert.True(t, strings.HasPrefix(job.Name, cronJob.Name+"-s"))
}

func TestGetJobNameAfterScheduleChange(t *testing.T) {
	minute := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	cronJob := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "cj"}}

	cronJob.Spec.Schedule = "* * * * *"
	legacyName := getJobName(cronJob, minute)
	cronJob.Spec.Schedule = "@every 10s"
	subMinuteName := getJobName(cronJob, minute.Add(10*time.Second))
	cronJob.Spec.Schedule = "@every 5s"
	assert.Equal(t, subMinuteName, getJobName(cronJob, minute.Add(10*time.Second)))
	cronJob.Spec.Schedule = "* * * * *"
	assert.Equal(t, legacyName, getJobName(cronJob, minute))
	assert.NotEqual(t, legacyName, subMinuteName)
}
