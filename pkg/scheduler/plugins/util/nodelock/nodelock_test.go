/*
Copyright 2024 The Volcano Authors.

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

package nodelock

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestLockNode(t *testing.T) {
	var (
		nodeName = "test-node"
		lockName = "test-node-lock"
	)

	tests := []struct {
		name      string
		expectErr error
		node      *v1.Node
	}{
		{
			name:      "lock node success",
			expectErr: nil,
			node: buildNode(nodeName,
				map[string]string{lockName: time.Now().Add(-time.Minute * 20).Format(time.RFC3339)}),
		},
		{
			name:      "lock node failed",
			expectErr: fmt.Errorf("node %s has been locked within 5 minutes", nodeName),
			node: buildNode(nodeName,
				map[string]string{lockName: time.Now().Add(time.Minute * 20).Format(time.RFC3339)}),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset(tc.node)
			_ = UseClient(fakeClient)
			gotErr := LockNode(nodeName, lockName)
			if !reflect.DeepEqual(tc.expectErr, gotErr) {
				t.Errorf("LockNode error: (+got: %T/-want: %T)", gotErr, tc.expectErr)
			}
		})
	}
}

// buildNode builts node
func buildNode(name string, annotations map[string]string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
	}
}

func TestAcquireNodeLockUsesOneUpdate(t *testing.T) {
	const nodeName = "test-node"
	const lockName = "example.com/device-lock"
	expired := time.Now().Add(-20 * time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name        string
		annotations map[string]string
	}{
		{"no annotations", nil},
		{"expired lock", map[string]string{lockName: expired, "unrelated": "preserve"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(buildNode(nodeName, tc.annotations))
			_ = UseClient(client)
			if err := LockNode(nodeName, lockName); err != nil {
				t.Fatal(err)
			}
			actions := client.Actions()
			if len(actions) != 2 || actions[0].GetVerb() != "get" || actions[1].GetVerb() != "update" {
				t.Fatalf("expected one GET and one UPDATE, got %v", actions)
			}
			updated := actions[1].(clienttesting.UpdateAction).GetObject().(*v1.Node)
			if lock := updated.Annotations[lockName]; lock == "" || lock == expired {
				t.Errorf("expected a fresh lock timestamp, got %q", lock)
			}
			if updated.Annotations["unrelated"] != tc.annotations["unrelated"] {
				t.Errorf("unrelated annotation changed: %v", updated.Annotations)
			}
		})
	}
}

func TestAcquireNodeLockRechecksAfterConflict(t *testing.T) {
	const nodeName = "test-node"
	const lockName = "example.com/device-lock"
	otherLock := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name         string
		concurrent   map[string]string
		wantRejected bool
	}{
		{"another client acquired the lock", map[string]string{lockName: otherLock}, true},
		{"another client changed an unrelated annotation", map[string]string{"unrelated": "new"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := buildNode(nodeName, map[string]string{"initial": "value"})
			client := fake.NewSimpleClientset(node)
			_ = UseClient(client)
			conflict := true
			client.PrependReactor("update", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if !conflict {
					return false, nil, nil
				}
				conflict = false
				current := node.DeepCopy()
				for key, value := range tc.concurrent {
					current.Annotations[key] = value
				}
				if err := client.Tracker().Update(v1.SchemeGroupVersion.WithResource("nodes"), current, ""); err != nil {
					t.Fatal(err)
				}
				return true, nil, apierrors.NewConflict(v1.Resource("nodes"), nodeName, fmt.Errorf("node changed"))
			})
			err := LockNode(nodeName, lockName)
			if (err != nil) != tc.wantRejected {
				t.Errorf("LockNode returned %v, want rejection: %t", err, tc.wantRejected)
			}
			got, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range tc.concurrent {
				if got.Annotations[key] != value {
					t.Errorf("concurrent annotation %s = %q, want %q", key, got.Annotations[key], value)
				}
			}
			if got.Annotations[lockName] == "" {
				t.Error("no lock was set")
			}
		})
	}
}
