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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	volumeutil "k8s.io/kubernetes/pkg/volume/util"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
)

func TestUnresolvedPVCTaskStaysOutOfSnapshotUntilResync(t *testing.T) {
	sc := NewDefaultMockSchedulerCache("volcano")
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-with-pvc",
			Namespace: "default",
			UID:       types.UID("pod-with-pvc-uid"),
			Annotations: map[string]string{
				schedulingv1.KubeGroupNameAnnotationKey: "pg-with-pvc",
			},
		},
		Spec: v1.PodSpec{
			SchedulerName: "volcano",
			Containers: []v1.Container{{
				Name: "main",
				Resources: v1.ResourceRequirements{
					Requests: api.BuildResourceList("100m", "100Mi"),
				},
			}},
			Volumes: []v1.Volume{{
				Name: "scratch",
				VolumeSource: v1.VolumeSource{
					PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: "claim"},
				},
			}},
		},
	}
	_, err := sc.kubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, sc.addPod(pod))

	sibling := pod.DeepCopy()
	sibling.Name = "complete-sibling"
	sibling.UID = types.UID("complete-sibling-uid")
	sibling.Spec.Volumes = nil
	require.NoError(t, sc.addPod(sibling))

	job := sc.Jobs[api.JobID("default/pg-with-pvc")]
	require.NotNil(t, job)
	job.Queue = "default"
	job.PodGroup = &api.PodGroup{PodGroup: scheduling.PodGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-with-pvc", Namespace: "default"},
		Spec:       scheduling.PodGroupSpec{Queue: "default"},
	}}
	sc.Queues["default"] = api.NewQueueInfo(&scheduling.Queue{ObjectMeta: metav1.ObjectMeta{Name: "default"}})

	assertTaskExcluded := func(stage string) {
		t.Helper()
		snapshot := sc.Snapshot()
		snapshotJob, found := snapshot.Jobs[job.UID]
		if assert.True(t, found, "%s: job should remain in snapshot", stage) {
			assert.NotContains(t, snapshotJob.Tasks, api.TaskID(pod.UID), "%s: unresolved task must not be schedulable", stage)
			assert.Contains(t, snapshotJob.Tasks, api.TaskID(sibling.UID), "%s: complete sibling must remain schedulable", stage)
		}
		assert.Contains(t, job.Tasks, api.TaskID(pod.UID), "%s: unresolved task must remain in cache for retry", stage)
	}
	assertTaskExcluded("PVC missing")

	storageClassName := "test-sc"
	require.NoError(t, sc.scInformer.Informer().GetIndexer().Add(&storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: storageClassName},
		Provisioner: "csi.example.com",
	}))
	require.NoError(t, sc.pvcInformer.Informer().GetIndexer().Add(&v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: pod.Namespace},
		Spec:       v1.PersistentVolumeClaimSpec{StorageClassName: &storageClassName},
	}))

	assertTaskExcluded("PVC visible before task resync")
	require.NoError(t, sc.syncTask(job.Tasks[api.TaskID(pod.UID)]))

	snapshotJob := sc.Snapshot().Jobs[job.UID]
	require.NotNil(t, snapshotJob)
	task := snapshotJob.Tasks[api.TaskID(pod.UID)]
	require.NotNil(t, task)
	attachResource := v1.ResourceName(volumeutil.GetCSIAttachLimitKey("csi.example.com"))
	assert.Equal(t, float64(1), task.Resreq.ScalarResources[attachResource])
}
