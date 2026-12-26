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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

func TestEvictDuringBind(t *testing.T) {
	for _, tc := range []struct {
		name       string
		uid        types.UID
		conflict   bool
		wantDelete bool
	}{
		{"bind completed first", "original", true, true},
		{"same name different UID", "replacement", true, false},
		{"status already marked", "original", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "ns", UID: "original", ResourceVersion: "1"}}
			current := pod.DeepCopy()
			current.UID = tc.uid
			current.Spec.NodeName = "node"
			current.ResourceVersion = "2"
			if !tc.conflict {
				pod.Status.Conditions = []v1.PodCondition{
					{Type: v1.PodReady, Status: v1.ConditionFalse, Reason: "Evict", Message: "Pod is evicted, because of gangpreempt"},
					{Type: v1.DisruptionTarget, Status: v1.ConditionTrue, Reason: v1.PodReasonPreemptionByScheduler, Message: ": preempting to accommodate a higher priority pod"},
				}
				current = pod.DeepCopy()
			}
			client := fake.NewClientset(current)
			updates := 0
			client.PrependReactor("update", "pods", func(a kt.Action) (bool, runtime.Object, error) {
				updates++
				assert.Equal(t, "status", a.GetSubresource())
				got := a.(kt.UpdateAction).GetObject().(*v1.Pod)
				assert.Equal(t, pod.UID, got.UID)
				if tc.conflict && updates == 1 {
					return true, nil, apierrors.NewConflict(v1.Resource("pods"), pod.Name, nil)
				}
				assert.Equal(t, current.ResourceVersion, got.ResourceVersion)
				assert.Equal(t, current.Spec.NodeName, got.Spec.NodeName)
				assert.Len(t, got.Status.Conditions, 2)
				return false, nil, nil
			})
			evictor := &defaultEvictor{kubeclient: client, recorder: record.NewFakeRecorder(1)}
			require.NoError(t, evictor.Evict(pod, "gangpreempt"))
			pods := client.CoreV1().Pods(pod.Namespace)
			got, err := pods.Get(context.Background(), pod.Name, metav1.GetOptions{})
			if !tc.wantDelete {
				require.NoError(t, err)
				assert.Equal(t, current, got)
				assert.Equal(t, 1, updates)
				return
			}
			assert.True(t, apierrors.IsNotFound(err))
			if tc.conflict {
				assert.Equal(t, 2, updates)
			}
			for _, a := range client.Actions() {
				if del, ok := a.(kt.DeleteAction); ok {
					assert.Equal(t, &metav1.Preconditions{UID: &pod.UID}, del.GetDeleteOptions().Preconditions)
				}
			}
		})
	}
}
