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

package hintprovider

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/utils/ptr"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
)

func TestCSINodeUpdateHint(t *testing.T) {
	driver := func(limit *int32) storagev1.CSINodeDriver {
		return storagev1.CSINodeDriver{Name: "test.csi", Allocatable: &storagev1.VolumeNodeResources{Count: limit}}
	}
	for _, tc := range []struct {
		name string
		old  []storagev1.CSINodeDriver
		new  []storagev1.CSINodeDriver
		wake bool
	}{
		{"increase", []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, []storagev1.CSINodeDriver{driver(ptr.To(int32(2)))}, true},
		{"remove count", []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, []storagev1.CSINodeDriver{driver(nil)}, true},
		{"remove allocatable", []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, []storagev1.CSINodeDriver{{Name: "test.csi"}}, true},
		{"new unlimited driver", nil, []storagev1.CSINodeDriver{driver(nil)}, true},
		{"new zero limit driver", nil, []storagev1.CSINodeDriver{driver(ptr.To(int32(0)))}, true},
		{"unchanged unlimited", []storagev1.CSINodeDriver{driver(nil)}, []storagev1.CSINodeDriver{{Name: "test.csi"}}, false},
		{"unchanged finite", []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, false},
		{"decrease", []storagev1.CSINodeDriver{driver(ptr.To(int32(2)))}, []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, false},
		{"unlimited to finite", []storagev1.CSINodeDriver{driver(nil)}, []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, false},
		{"remove driver", []storagev1.CSINodeDriver{driver(ptr.To(int32(1)))}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hint, err := csiNodeUpdateHint(nil, unschedulable.Rejection{}, &storagev1.CSINode{Spec: storagev1.CSINodeSpec{Drivers: tc.old}}, &storagev1.CSINode{Spec: storagev1.CSINodeSpec{Drivers: tc.new}})
			require.NoError(t, err)
			require.Equal(t, tc.wake, hint == unschedulable.HintWakeup)
		})
	}
	for _, obj := range []any{nil, (*storagev1.CSINode)(nil), &v1.Node{}} {
		hint, err := csiNodeUpdateHint(nil, unschedulable.Rejection{}, obj, &storagev1.CSINode{})
		require.Error(t, err)
		require.Equal(t, unschedulable.HintWakeup, hint)
	}
}

func TestCSIHintProviderPreservesOtherHints(t *testing.T) {
	skip := func(klog.Logger, *v1.Pod, any, any) (fwk.QueueingHint, error) { return fwk.QueueSkip, nil }
	p := &CSIHintProvider{KubeHintProvider: KubeHintProvider{Ext: fakeEnqueueExtensions{events: []fwk.ClusterEventWithHint{
		{Event: fwk.ClusterEvent{Resource: fwk.CSINode, ActionType: fwk.Update}, QueueingHintFn: skip},
		{Event: fwk.ClusterEvent{Resource: fwk.VolumeAttachment, ActionType: fwk.Delete}, QueueingHintFn: skip},
	}}}}
	events, err := p.EventsToRegister(t.Context())
	require.NoError(t, err)
	require.Len(t, events, 2)
	oldNode := &storagev1.CSINode{}
	newNode := &storagev1.CSINode{Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: "test.csi"}}}}
	hint, err := events[0].HintFn(nil, unschedulable.Rejection{}, oldNode, newNode)
	require.NoError(t, err)
	require.Equal(t, unschedulable.HintWakeup, hint)
	task := api.NewTaskInfo(&v1.Pod{})
	job := api.NewJobInfo("job", task)
	hint, err = events[1].HintFn(job, unschedulable.Rejection{Tasks: []api.TaskID{task.UID}}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, unschedulable.HintSkip, hint)
}
