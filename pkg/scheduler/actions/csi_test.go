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

package actions_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/utils/ptr"

	"volcano.sh/volcano/pkg/features"
	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/actions/gangpreempt"
	"volcano.sh/volcano/pkg/scheduler/actions/gangreclaim"
	"volcano.sh/volcano/pkg/scheduler/actions/preempt"
	"volcano.sh/volcano/pkg/scheduler/actions/reclaim"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	policyutil "volcano.sh/volcano/pkg/scheduler/plugins/util"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	"volcano.sh/volcano/pkg/scheduler/util"
)

// These tests exercise actions with the real predicates plugin and fake API
// informers. CPU is plentiful; only the CSI attach limit requires preemption.
func TestCSITopologyPreemption(t *testing.T) {
	for _, tc := range []struct {
		name     string
		holders  int
		attached bool
	}{
		{name: "distinct volume", holders: 1},
		{name: "all shared volume holders must be removed", holders: 2},
		{name: "VolumeAttachment still occupies the slot", holders: 1, attached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods := []*v1.Pod{csiPod("low", "a", true, "1"), csiPod("high", "b", false, "1")}
			if tc.holders == 2 {
				pods = append(pods, csiPod("low-2", "a", true, "1"))
			}
			f := newCSIFixture(t, csiSetup{count: ptr.To(int32(1)), pods: pods, action: "topology-preempt", va: tc.attached})
			f.run(preempt.New())
			if tc.attached {
				require.Equal(t, api.Pending, f.task("high").Status)
				require.Equal(t, api.Running, f.task("low").Status)
				return
			}
			require.Equal(t, api.Pipelined, f.task("high").Status)
			require.Equal(t, api.Releasing, f.task("low").Status)
			if tc.holders == 2 {
				require.Equal(t, api.Releasing, f.task("low-2").Status)
			}
		})
	}
}

func TestCSIGangEvictionFeasibility(t *testing.T) {
	for _, action := range []framework.Action{gangpreempt.New(), gangreclaim.New()} {
		for _, tc := range []struct {
			name   string
			shared bool
			limit  int32
			fit    bool
		}{
			{name: "distinct volumes exceed limit", limit: 1},
			{name: "shared volume fits", limit: 1, shared: true, fit: true},
			{name: "distinct volumes fit", limit: 2, fit: true},
		} {
			t.Run(action.Name()+"/"+tc.name, func(t *testing.T) {
				secondClaim := "c"
				if tc.shared {
					secondClaim = "b"
				}
				f := newCSIFixture(t, csiSetup{count: ptr.To(tc.limit), min: 2, action: action.Name(), pods: []*v1.Pod{
					csiPod("low", "a", true, "1"),
					csiPod("high-1", "b", false, "1"),
					csiPod("high-2", secondClaim, false, "1"),
				}})
				f.run(action)
				if tc.fit {
					require.Equal(t, api.Releasing, f.task("low").Status)
					require.Equal(t, api.Pipelined, f.task("high-1").Status)
					require.Equal(t, api.Pipelined, f.task("high-2").Status)
					return
				}
				require.Equal(t, api.Running, f.task("low").Status, "an impossible plan must not evict the victim")
				for _, name := range []string{"high-1", "high-2"} {
					task := f.task(name)
					require.Equal(t, api.Pending, task.Status)
					require.Empty(t, task.NodeName)
					require.False(t, task.EvictionOccurred)
					require.NoError(t, f.ssn.PrePredicateFn(task))
					require.Error(t, f.ssn.PredicateFn(task, f.ssn.Nodes["n1"]), "rollback must restore the victim's volume in the predicate snapshot")
				}
			})
		}
	}
}

func TestCSIPVCOnlyVictimNomination(t *testing.T) {
	f := newCSIFixture(t, csiSetup{count: ptr.To(int32(1)), action: "preempt", pods: []*v1.Pod{
		csiPod("low", "a", true, ""), csiPod("high", "b", false, "1"),
	}})
	f.run(preempt.New())
	target := f.task("high")
	require.Equal(t, api.Releasing, f.task("low").Status)
	require.Equal(t, api.Pipelined, target.Status)
	require.True(t, target.EvictionOccurred)
	_, _, nomination := f.ssn.Jobs[target.Job].TaskSchedulingReason(target.UID)
	require.Equal(t, "n1", nomination)
}

func TestCSIVictimPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action framework.Action
		drf    bool
		cpu    string
	}{
		{name: "proportion reclaim", action: reclaim.New(), cpu: "1"},
		{name: "DRF preemption", action: preempt.New(), drf: true, cpu: "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCSIFixture(t, csiSetup{count: ptr.To(int32(2)), action: tc.action.Name(), useDRF: tc.drf, pods: []*v1.Pod{
				csiPod("low-1", "a", true, "1"), csiPod("low-2", "b", true, "1"), csiPod("high", "c", false, tc.cpu),
			}})
			f.run(tc.action)
			require.Equal(t, api.Pipelined, f.task("high").Status, "CSI usage must still participate in victim eligibility")
			victims := 0
			for _, name := range []string{"low-1", "low-2"} {
				if f.task(name).Status == api.Releasing {
					victims++
				}
			}
			require.Equal(t, 1, victims)
			for _, job := range f.ssn.Jobs {
				for _, task := range job.Tasks {
					require.NotContains(t, task.Resreq.ScalarResources, v1.ResourceName("attachable-volumes-csi-"+csiTestDriver), "policy accounting must not reintroduce per-pod placement scalars")
				}
			}
			require.NotContains(t, f.ssn.Nodes["n1"].Allocatable.ScalarResources, v1.ResourceName("attachable-volumes-csi-"+csiTestDriver))
		})
	}
}

func TestCSISharedVolumeIsNotQueueOveruse(t *testing.T) {
	f := newCSIFixture(t, csiSetup{count: ptr.To(int32(2)), action: "reclaim", pods: []*v1.Pod{
		csiPod("low-1", "a", true, "1"), csiPod("low-2", "a", true, "1"), csiPod("high", "b", false, "1"),
	}})
	victims := f.ssn.Reclaimable(f.task("high"), []*api.TaskInfo{f.task("low-1"), f.task("low-2")})
	require.Empty(t, victims, "two holders of one volume must not make the queue exceed its one-slot share")
	f.run(allocate.New())
	require.Equal(t, api.Binding, f.task("high").Status)
	require.Equal(t, api.Running, f.task("low-1").Status)
	require.Equal(t, api.Running, f.task("low-2").Status)
}

func TestCSIPolicySnapshotDeduplicatesPodVolumes(t *testing.T) {
	pod := csiPod("low", "a", true, "1")
	duplicate := pod.Spec.Volumes[0].DeepCopy()
	duplicate.Name = "second-mount"
	pod.Spec.Volumes = append(pod.Spec.Volumes, *duplicate)
	f := newCSIFixture(t, csiSetup{count: ptr.To(int32(2)), pods: []*v1.Pod{pod}})
	p := policyutil.NewCSIPolicy(f.ssn)
	rn := v1.ResourceName("attachable-volumes-csi-" + csiTestDriver)
	require.Equal(t, float64(2), p.Total.Get(rn))
	require.Equal(t, float64(1), p.Demand(f.task("low")).Get(rn))
	require.Equal(t, float64(1), p.Add(f.task("low"), "q", "n1").Get(rn))
}

func TestCSIPolicyUsesVolumeHandles(t *testing.T) {
	f := newCSIFixture(t, csiSetup{count: ptr.To(int32(2)), pods: []*v1.Pod{
		csiPod("low-1", "a", true, "1"), csiPod("low-2", "b", true, "1"),
	}, configure: func(t *testing.T, sc *cache.SchedulerCache) {
		pv, err := sc.Client().CoreV1().PersistentVolumes().Get(t.Context(), "pv-b", metav1.GetOptions{})
		require.NoError(t, err)
		pv.Spec.CSI.VolumeHandle = "a"
		_, err = sc.Client().CoreV1().PersistentVolumes().Update(t.Context(), pv, metav1.UpdateOptions{})
		require.NoError(t, err)
	}})
	p := policyutil.NewCSIPolicy(f.ssn)
	rn := v1.ResourceName("attachable-volumes-csi-" + csiTestDriver)
	require.Equal(t, float64(1), p.Add(f.task("low-1"), "q", "n1").Get(rn))
	require.Zero(t, p.Add(f.task("low-2"), "q", "n1").Get(rn), "PVC names must not double-charge the same driver and handle")
}

func TestCSIGangPlacementAcrossNodes(t *testing.T) {
	for _, action := range []framework.Action{gangpreempt.New(), gangreclaim.New()} {
		t.Run(action.Name(), func(t *testing.T) {
			low2 := csiPod("low-2", "a", true, "1")
			low2.Spec.NodeName = "n2"
			f := newCSIFixture(t, csiSetup{count: ptr.To(int32(1)), min: 2, action: action.Name(), syncNodes: []string{"n2"}, pods: []*v1.Pod{
				csiPod("low-1", "a", true, "1"), low2,
				csiPod("high-1", "b", false, "1"), csiPod("high-2", "c", false, "1"),
			}, configure: func(t *testing.T, sc *cache.SchedulerCache) {
				node := util.BuildNode("n2", api.BuildResourceList("20", "20Gi", api.ScalarResource{Name: "pods", Value: "100"}), nil)
				_, err := sc.Client().CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
				require.NoError(t, err)
				_, err = sc.Client().StorageV1().CSINodes().Create(t.Context(), &storagev1.CSINode{
					ObjectMeta: metav1.ObjectMeta{Name: "n2"},
					Spec:       storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: csiTestDriver, NodeID: "n2", Allocatable: &storagev1.VolumeNodeResources{Count: ptr.To(int32(1))}}}},
				}, metav1.CreateOptions{})
				require.NoError(t, err)
			}})
			f.run(action)
			require.Equal(t, api.Pipelined, f.task("high-1").Status)
			require.Equal(t, api.Pipelined, f.task("high-2").Status)
			require.NotEqual(t, f.task("high-1").NodeName, f.task("high-2").NodeName, "each node has only one attach slot")
			require.Equal(t, api.Releasing, f.task("low-1").Status)
			require.Equal(t, api.Releasing, f.task("low-2").Status)
		})
	}
}

func TestCSIAllocationControls(t *testing.T) {
	for _, tc := range []struct {
		name     string
		claims   []string
		limit    *int32
		disabled bool
		placed   int
	}{
		{name: "shared volume", claims: []string{"a", "a", "a"}, limit: ptr.To(int32(1)), placed: 3},
		{name: "distinct volumes", claims: []string{"a", "b", "c"}, limit: ptr.To(int32(1)), placed: 1},
		{name: "mixed volumes", claims: []string{"a", "a", "b"}, limit: ptr.To(int32(2)), placed: 3},
		{name: "unlimited", claims: []string{"a", "b", "c"}, placed: 3},
		{name: "disabled limits", claims: []string{"a", "b", "c"}, limit: ptr.To(int32(1)), disabled: true, placed: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pods []*v1.Pod
			for i, name := range []string{"high-1", "high-2", "high-3"} {
				pods = append(pods, csiPod(name, tc.claims[i], false, "1"))
			}
			f := newCSIFixture(t, csiSetup{count: tc.limit, pods: pods, args: map[string]interface{}{predicates.NodeVolumeLimitsEnable: !tc.disabled}})
			f.run(allocate.New())
			require.Equal(t, tc.placed, f.countPlaced())
		})
	}
}

func TestCSILimitChangeWakesCachedJob(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.UnschedulableJobCache, true)
	for _, change := range []string{"increase", "remove count", "remove allocatable", "unchanged", "decrease"} {
		t.Run(change, func(t *testing.T) {
			jc := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
			f := newCSIFixture(t, csiSetup{count: ptr.To(int32(1)), jobCache: jc, pods: []*v1.Pod{
				csiPod("low", "a", true, "1"), csiPod("high", "b", false, "1"),
			}})
			f.run(allocate.New())
			job := f.ssn.Jobs[f.task("high").Job].Clone()
			framework.CloseSession(f.ssn)
			f.ssn = nil
			require.NotEmpty(t, jc.CachedRejections(job), "the job must have a cached CSI rejection before the update")
			inf := f.sc.SharedInformerFactory().Storage().V1().CSINodes()
			old, err := inf.Lister().Get("n1")
			require.NoError(t, err)
			updated := old.DeepCopy()
			switch change {
			case "increase":
				updated.Spec.Drivers[0].Allocatable.Count = ptr.To(int32(2))
			case "remove count":
				updated.Spec.Drivers[0].Allocatable.Count = nil
			case "remove allocatable":
				updated.Spec.Drivers[0].Allocatable = nil
			case "decrease":
				updated.Spec.Drivers[0].Allocatable.Count = ptr.To(int32(0))
			}
			require.NoError(t, inf.Informer().GetStore().Update(updated))
			// No pod recreation, driver restart or unrelated node event should
			// be necessary to invalidate this rejection.
			jc.OnEvent(fwk.ClusterEvent{Resource: fwk.CSINode, ActionType: fwk.Update}, old, updated)
			if change == "unchanged" || change == "decrease" {
				require.NotEmpty(t, jc.CachedRejections(job))
			} else {
				require.Empty(t, jc.CachedRejections(job))
			}
		})
	}
}
