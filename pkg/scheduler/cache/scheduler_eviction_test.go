/*
Copyright 2017 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Enhanced test coverage for cache functionality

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
	"fmt"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fake "k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"testing"
	"volcano.sh/volcano/pkg/util"
)

func TestSchedulerEvictionMarker(t *testing.T) {
	for _, tc := range []struct {
		name            string
		annotations     map[string]string
		failPatch       bool
		repeatCondition bool
	}{
		{name: "no annotations"}, {name: "preserve annotations", annotations: map[string]string{"keep": "value"}},
		{name: "patch failure still deletes", failPatch: true}, {name: "existing conditions still delete", repeatCondition: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "ns", UID: types.UID("original"), Annotations: tc.annotations}}
			client := fake.NewClientset(pod)
			evictor := &defaultEvictor{kubeclient: client, recorder: record.NewFakeRecorder(10)}
			if tc.failPatch {
				client.PrependReactor("patch", "pods", func(kt.Action) (bool, runtime.Object, error) { return true, nil, fmt.Errorf("injected patch failure") })
			}
			marked := false
			client.PrependReactor("delete", "pods", func(action kt.Action) (bool, runtime.Object, error) {
				current, err := client.Tracker().Get(v1.SchemeGroupVersion.WithResource("pods"), "ns", "victim")
				if err != nil {
					return true, nil, err
				}
				actual := current.(*v1.Pod)
				marked = actual.Annotations[util.ControllerOutOfSyncKey] == "true"
				if actual.Annotations["keep"] != tc.annotations["keep"] {
					t.Error("existing annotation lost")
				}
				opts := action.(kt.DeleteAction).GetDeleteOptions()
				if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != pod.UID {
					t.Error("delete lacks UID guard")
				}
				return false, nil, nil
			})
			if tc.repeatCondition {
				// Derive the exact existing eviction conditions through a first call.
				client.PrependReactor("delete", "pods", func(kt.Action) (bool, runtime.Object, error) { return true, nil, nil })
				if err := evictor.Evict(pod, "gangpreempt"); err != nil {
					t.Fatal(err)
				}
				pod, _ = client.CoreV1().Pods("ns").Get(context.Background(), "victim", metav1.GetOptions{})
				client.ReactionChain = client.ReactionChain[1:]
			}
			if err := evictor.Evict(pod, "gangpreempt"); err != nil {
				t.Fatal(err)
			}
			if marked == tc.failPatch {
				t.Errorf("marked=%v with failPatch=%v", marked, tc.failPatch)
			}
			if _, err := client.CoreV1().Pods("ns").Get(context.Background(), "victim", metav1.GetOptions{}); err == nil {
				t.Error("victim not deleted")
			}
		})
	}
}
