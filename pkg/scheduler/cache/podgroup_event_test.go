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

package cache

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	scheduling "volcano.sh/apis/pkg/apis/scheduling"
	"volcano.sh/volcano/pkg/scheduler/api"
)

func newPodGroupEventTestJob(pgUID, name string, minAvailable int32) *api.JobInfo {
	job := api.NewJobInfo(api.JobID("default/" + name))
	job.PgUID = types.UID(pgUID)
	job.MinAvailable = minAvailable
	job.PodGroup = &api.PodGroup{
		PodGroup: scheduling.PodGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				UID:       types.UID(pgUID),
			},
			Status: scheduling.PodGroupStatus{Phase: scheduling.PodGroupInqueue},
		},
	}
	return job
}

func drainRecordedEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func TestRecordJobStatusEventDeduplicatesUnschedulableMessage(t *testing.T) {
	recorder := record.NewFakeRecorder(16)
	sc := &SchedulerCache{Recorder: recorder}
	job := newPodGroupEventTestJob("pg-1", "job-1", 1)

	sc.RecordJobStatusEvent(job, false)
	sc.RecordJobStatusEvent(job, false)
	sc.RecordJobStatusEvent(job, false)

	events := drainRecordedEvents(recorder)
	require.Len(t, events, 1)
	assert.Contains(t, events[0], string(scheduling.PodGroupUnschedulableType))

	otherJob := newPodGroupEventTestJob("pg-2", "job-2", 1)
	sc.RecordJobStatusEvent(otherJob, false)
	events = drainRecordedEvents(recorder)
	require.Len(t, events, 1, "a different PodGroup should get its own unschedulable event")
}

func TestRecordJobStatusEventReportsChangedUnschedulableMessage(t *testing.T) {
	recorder := record.NewFakeRecorder(16)
	sc := &SchedulerCache{Recorder: recorder}
	job := newPodGroupEventTestJob("pg-1", "job-1", 1)

	sc.RecordJobStatusEvent(job, false)
	job.MinAvailable = 2
	sc.RecordJobStatusEvent(job, false)

	events := drainRecordedEvents(recorder)
	require.Len(t, events, 2, "a changed fit message should be reported")
}

func TestRecordJobStatusEventReportsAfterScheduling(t *testing.T) {
	recorder := record.NewFakeRecorder(16)
	sc := &SchedulerCache{Recorder: recorder}
	job := newPodGroupEventTestJob("pg-1", "job-1", 1)

	sc.RecordJobStatusEvent(job, false)
	job.PodGroup.Status.Phase = scheduling.PodGroupRunning
	sc.RecordJobStatusEvent(job, true)
	job.PodGroup.Status.Phase = scheduling.PodGroupInqueue
	sc.RecordJobStatusEvent(job, false)

	events := drainRecordedEvents(recorder)
	require.Len(t, events, 3, "leaving the unschedulable phase should re-enable the event")
	assert.Contains(t, events[0], string(scheduling.PodGroupUnschedulableType))
	assert.Contains(t, events[1], string(scheduling.PodGroupScheduled))
	assert.Contains(t, events[2], string(scheduling.PodGroupUnschedulableType))
}
