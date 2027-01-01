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

package vqueues

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/cli/util"
)

func newPodGroup(name, queue string, phase v1beta1.PodGroupPhase) v1beta1.PodGroup {
	return v1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.PodGroupSpec{Queue: queue},
		Status:     v1beta1.PodGroupStatus{Phase: phase},
	}
}

// newQueueServer serves the queues and podgroups a vqueues call reads. The
// queue status has no counts, like the status the queue controller writes.
func newQueueServer(t *testing.T) *httptest.Server {
	t.Helper()
	queues := v1beta1.QueueList{Items: []v1beta1.Queue{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "team-a"},
			Spec:       v1beta1.QueueSpec{Weight: 1},
			Status:     v1beta1.QueueStatus{State: v1beta1.QueueStateOpen},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "team-b"},
			Spec:       v1beta1.QueueSpec{Weight: 2},
			Status:     v1beta1.QueueStatus{State: v1beta1.QueueStateOpen},
		},
	}}
	podGroups := v1beta1.PodGroupList{Items: []v1beta1.PodGroup{
		newPodGroup("pg-inqueue", "team-a", v1beta1.PodGroupInqueue),
		newPodGroup("pg-pending-1", "team-a", v1beta1.PodGroupPending),
		newPodGroup("pg-pending-2", "team-a", v1beta1.PodGroupPending),
		newPodGroup("pg-running", "team-a", v1beta1.PodGroupRunning),
		newPodGroup("pg-unknown", "team-a", v1beta1.PodGroupUnknown),
		newPodGroup("pg-b-running", "team-b", v1beta1.PodGroupRunning),
		// A PodGroup whose queue no longer exists is ignored.
		newPodGroup("pg-orphan", "deleted-queue", v1beta1.PodGroupRunning),
	}}

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch {
		case strings.HasSuffix(r.URL.Path, "/podgroups"):
			body = podGroups
		case strings.HasSuffix(r.URL.Path, "/queues"):
			body = queues
		case strings.HasSuffix(r.URL.Path, "/queues/team-a"):
			body = queues.Items[0]
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(body))
	}))
}

// captureStdout returns what fn writes to os.Stdout.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()

	fnErr := fn()
	require.NoError(t, w.Close())
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err)
	return buf.String(), fnErr
}

func TestGetQueueCountsPodGroups(t *testing.T) {
	server := newQueueServer(t)
	defer server.Close()

	header := "Name                     Weight  State   Inqueue Pending Running Unknown \n"
	teamA := "team-a                   1       Open    1       2       1       1       \n"
	teamB := "team-b                   2       Open    0       0       1       0       \n"

	tests := []struct {
		name      string
		queueName string
		want      string
	}{
		{
			name:      "one queue",
			queueName: "team-a",
			want:      header + teamA,
		},
		{
			name: "all queues",
			want: header + teamA + teamB,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getQueueFlags.CommonFlags = util.CommonFlags{Master: server.URL}
			getQueueFlags.Name = tt.queueName

			got, err := captureStdout(t, func() error { return GetQueue(context.TODO()) })
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
