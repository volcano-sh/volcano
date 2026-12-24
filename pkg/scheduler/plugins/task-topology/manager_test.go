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

package tasktopology

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"

	"volcano.sh/volcano/pkg/scheduler/api"
)

func topologyTask(name, role, node string) *api.TaskInfo {
	uid := types.UID(name)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid, Annotations: map[string]string{batch.TaskSpecKey: role}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{
			Name: "main", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
		}}},
	}
	task := api.NewTaskInfo(pod)
	task.Job = "job"
	return task
}

func TestConstructBucket(t *testing.T) {
	tests := []struct {
		name                                         string
		topology                                     TaskTopology
		firstRole, secondRole, firstNode, secondNode string
		sameBucket, secondInBucket                   bool
	}{
		{name: "self affinity groups replicas", topology: TaskTopology{Affinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "worker", sameBucket: true, secondInBucket: true},
		{name: "self anti affinity separates replicas", topology: TaskTopology{AntiAffinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "worker", secondInBucket: true},
		{name: "inter affinity groups roles", topology: TaskTopology{Affinity: [][]string{{"worker", "server"}}}, firstRole: "worker", secondRole: "server", sameBucket: true, secondInBucket: true},
		{name: "inter anti affinity separates roles", topology: TaskTopology{AntiAffinity: [][]string{{"worker", "server"}}}, firstRole: "worker", secondRole: "server", secondInBucket: true},
		{name: "unconfigured role is outside buckets", topology: TaskTopology{Affinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "other"},
		{name: "existing placements on different nodes stay separate", topology: TaskTopology{Affinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "worker", firstNode: "node-a", secondNode: "node-b", secondInBucket: true},
		{name: "existing placements on same node share a bucket", topology: TaskTopology{AntiAffinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "worker", firstNode: "node-a", secondNode: "node-a", sameBucket: true, secondInBucket: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := topologyTask("first", tt.firstRole, tt.firstNode)
			second := topologyTask("second", tt.secondRole, tt.secondNode)
			manager := NewJobManager("job")
			manager.ApplyTaskTopology(&tt.topology)
			manager.ConstructBucket(map[api.TaskID]*api.TaskInfo{"first": first, "second": second})
			firstBucket := manager.GetBucket(first)
			secondBucket := manager.GetBucket(second)
			require.NotNil(t, firstBucket)
			if !tt.secondInBucket {
				assert.Nil(t, secondBucket)
				return
			}
			require.NotNil(t, secondBucket)
			assert.Equal(t, tt.sameBucket, firstBucket == secondBucket)
		})
	}
}

func TestTaskOrderFn(t *testing.T) {
	tests := []struct {
		name                  string
		topology              TaskTopology
		firstRole, secondRole string
		want                  int
	}{
		{name: "bucketed task precedes unrelated role", topology: TaskTopology{Affinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "other", want: -1},
		{name: "unrelated role follows bucketed task", topology: TaskTopology{Affinity: [][]string{{"worker"}}}, firstRole: "other", secondRole: "worker", want: 1},
		{name: "explicit order wins within affinity bucket", topology: TaskTopology{Affinity: [][]string{{"worker", "server"}}, TaskOrder: []string{"server", "worker"}}, firstRole: "server", secondRole: "worker", want: -1},
		{name: "replicas in same bucket have equal order", topology: TaskTopology{Affinity: [][]string{{"worker"}}}, firstRole: "worker", secondRole: "worker", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := topologyTask("first", tt.firstRole, "")
			second := topologyTask("second", tt.secondRole, "")
			manager := NewJobManager("job")
			manager.ApplyTaskTopology(&tt.topology)
			manager.ConstructBucket(map[api.TaskID]*api.TaskInfo{"first": first, "second": second})
			plugin := New(nil).(*taskTopologyPlugin)
			plugin.managers["job"] = manager
			assert.Equal(t, tt.want, plugin.TaskOrderFn(first, second))
			assert.Equal(t, -tt.want, plugin.TaskOrderFn(second, first))
		})
	}
}
