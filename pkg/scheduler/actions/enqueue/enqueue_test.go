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

package enqueue

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	nodeshardv1alpha1 "volcano.sh/apis/pkg/apis/shard/v1alpha1"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/drf"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/plugins/sla"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestEnqueue(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		drf.PluginName:        drf.New,
		gang.PluginName:       gang.New,
		sla.PluginName:        sla.New,
		proportion.PluginName: proportion.New,
	}
	options.Default()
	tests := []uthelper.TestCommonStruct{
		{
			Name: "when podgroup status is inqueue",
			PodGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "c1", 2, nil, schedulingv1.PodGroupInqueue),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "p2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
			},
			Queues: []*schedulingv1.Queue{
				util.BuildQueue("c1", 1, api.BuildResourceList("4", "4G")),
				util.BuildQueue("c2", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectStatus: map[api.JobID]scheduling.PodGroupPhase{
				"c1/pg1": scheduling.PodGroupInqueue,
			},
		},
		{
			Name: "when podgroup status is pending",
			PodGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "c1", 1, nil, schedulingv1.PodGroupPending),
				util.BuildPodGroup("pg2", "c1", "c2", 1, nil, schedulingv1.PodGroupPending),
			},
			Pods: []*v1.Pod{
				// pending pod with owner1, under ns:c1/q:c1
				util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("3", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				// pending pod with owner2, under ns:c1/q:c2
				util.BuildPod("c1", "p2", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", make(map[string]string), make(map[string]string)),
			},
			Queues: []*schedulingv1.Queue{
				util.BuildQueue("c1", 1, api.BuildResourceList("4", "4G")),
				util.BuildQueue("c2", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectStatus: map[api.JobID]scheduling.PodGroupPhase{
				"c1/pg1": scheduling.PodGroupInqueue,
				"c1/pg2": scheduling.PodGroupInqueue,
			},
		},
		{
			Name: "when podgroup status is running",
			PodGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "c1", 2, nil, schedulingv1.PodGroupRunning),
			},
			Pods: []*v1.Pod{
				util.BuildPod("c1", "p1", "", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
				util.BuildPod("c1", "p2", "", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", make(map[string]string), make(map[string]string)),
			},
			Queues: []*schedulingv1.Queue{
				util.BuildQueue("c1", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectStatus: map[api.JobID]scheduling.PodGroupPhase{
				"c1/pg1": scheduling.PodGroupRunning,
			},
		},
		{
			Name: "pggroup cannot enqueue because the specified queue is c1, but there is only c2",
			PodGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg1", "c1", "c1", 0, nil, schedulingv1.PodGroupPending),
			},
			Queues: []*schedulingv1.Queue{
				util.BuildQueue("c2", 1, api.BuildResourceList("4", "4G")),
			},
			ExpectStatus: map[api.JobID]scheduling.PodGroupPhase{},
		},
		{
			Name: "pggroup cannot enqueue because queue resources are less than podgroup MinResources",
			PodGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroupWithMinResources("pg1", "c1", "c1", 1,
					nil, api.BuildResourceList("8", "8G"), schedulingv1.PodGroupPending),
			},
			Queues: []*schedulingv1.Queue{
				util.BuildQueue("c1", 1, api.BuildResourceList("1", "1G")),
			},
			ExpectStatus: map[api.JobID]scheduling.PodGroupPhase{
				"c1/pg1": scheduling.PodGroupPending,
			},
		},
	}

	trueValue := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:               drf.PluginName,
					EnabledJobOrder:    &trueValue,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name:               proportion.PluginName,
					EnabledQueueOrder:  &trueValue,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name: sla.PluginName,
					Arguments: map[string]interface{}{
						"sla-waiting-time": "3m",
					},
					EnabledJobOrder:    &trueValue,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name:            gang.PluginName,
					EnabledJobOrder: &trueValue,
				},
			},
		},
	}
	for i, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			test.Plugins = plugins
			test.RegisterSession(tiers, nil)
			defer test.Close()
			action := New()
			test.Run([]framework.Action{action})
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type recordedPGUpdate struct {
	name            string
	phase           scheduling.PodGroupPhase
	resourceVersion string
	condCount       int
}

type asyncTestStatusUpdater struct {
	mu      sync.Mutex
	calls   []recordedPGUpdate
	started chan struct{}
	release chan struct{}
	done    chan struct{}
	failFn  func(callIndex int) error
	rvSeq   int
}

func (u *asyncTestStatusUpdater) UpdatePodStatus(pod *v1.Pod) (*v1.Pod, error) {
	return pod, nil
}

func (u *asyncTestStatusUpdater) UpdatePodGroup(pg *api.PodGroup) (*api.PodGroup, error) {
	if u.started != nil {
		select {
		case u.started <- struct{}{}:
		default:
		}
	}
	if u.release != nil {
		<-u.release
	}

	u.mu.Lock()
	callIdx := len(u.calls)
	u.calls = append(u.calls, recordedPGUpdate{
		name:            pg.Name,
		phase:           pg.Status.Phase,
		resourceVersion: pg.ResourceVersion,
		condCount:       len(pg.Status.Conditions),
	})
	var err error
	if u.failFn != nil {
		err = u.failFn(callIdx)
	}
	var updated *api.PodGroup
	if err == nil {
		u.rvSeq++
		updated = pg.Clone()
		updated.ResourceVersion = fmt.Sprintf("rv-%d", u.rvSeq)
	}
	u.mu.Unlock()

	if u.done != nil {
		u.done <- struct{}{}
	}
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (u *asyncTestStatusUpdater) UpdateQueueStatus(_ *api.QueueInfo) error {
	return nil
}

func (u *asyncTestStatusUpdater) UpdateNodeShardStatus(ns *nodeshardv1alpha1.NodeShard) (*nodeshardv1alpha1.NodeShard, error) {
	return ns, nil
}

func (u *asyncTestStatusUpdater) getCalls() []recordedPGUpdate {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]recordedPGUpdate, len(u.calls))
	copy(out, u.calls)
	return out
}

func setupEnqueueFlushSession(t *testing.T, updater cache.StatusUpdater, podGroups []*schedulingv1.PodGroup, pods []*v1.Pod) (*framework.Session, func()) {
	t.Helper()
	options.Default()
	framework.RegisterPluginBuilder(drf.PluginName, drf.New)
	framework.RegisterPluginBuilder(gang.PluginName, gang.New)
	framework.RegisterPluginBuilder(sla.PluginName, sla.New)
	framework.RegisterPluginBuilder(proportion.PluginName, proportion.New)

	trueValue := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:               drf.PluginName,
					EnabledJobOrder:    &trueValue,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name:               proportion.PluginName,
					EnabledQueueOrder:  &trueValue,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name: sla.PluginName,
					Arguments: map[string]interface{}{
						"sla-waiting-time": "3m",
					},
					EnabledJobOrder:    &trueValue,
					EnabledJobEnqueued: &trueValue,
				},
				{
					Name:            gang.PluginName,
					EnabledJobOrder: &trueValue,
				},
			},
		},
	}

	stop := make(chan struct{})
	schedulerCache := cache.NewCustomMockSchedulerCache("utmock-scheduler", util.NewFakeBinder(0), util.NewFakeEvictor(0), updater, nil, nil)
	schedulerCache.Run(stop)
	schedulerCache.WaitForCacheSync(stop)

	for _, pod := range pods {
		schedulerCache.AddPod(pod)
	}
	for _, pg := range podGroups {
		schedulerCache.AddPodGroupV1beta1(pg)
	}
	schedulerCache.AddQueueV1beta1(util.BuildQueue("c1", 1, api.BuildResourceList("8", "8G")))

	ssn := framework.OpenSession(schedulerCache, tiers, nil)
	cleanup := func() {
		close(stop)
		framework.CleanupPluginBuilders()
	}
	return ssn, cleanup
}

func TestEnqueueAsyncFlush(t *testing.T) {
	// Pending PodGroups with no Pods yet (controllers wait for Inqueue before creating Pods).
	pg1 := util.BuildPodGroup("pg1", "c1", "c1", 1, nil, schedulingv1.PodGroupPending)
	pg2 := util.BuildPodGroup("pg2", "c1", "c1", 1, nil, schedulingv1.PodGroupPending)
	pg1.ResourceVersion = "rv-init-1"
	pg2.ResourceVersion = "rv-init-2"

	updater := &asyncTestStatusUpdater{
		started: make(chan struct{}, 2),
		release: make(chan struct{}),
		done:    make(chan struct{}, 4),
	}
	ssn, cleanup := setupEnqueueFlushSession(t, updater, []*schedulingv1.PodGroup{pg1, pg2}, nil)
	defer cleanup()

	action := New()
	action.Initialize()

	// Execute must return immediately without waiting for the blocked StatusUpdater.
	execDone := make(chan struct{})
	go func() {
		action.Execute(ssn)
		close(execDone)
	}()

	select {
	case <-execDone:
	case <-time.After(2 * time.Second):
		close(updater.release)
		t.Fatal("enqueue.Execute blocked waiting for StatusUpdater.UpdatePodGroup; expected async flush")
	}

	// Unblock StatusUpdater and verify both PodGroups are flushed BEFORE CloseSession.
	close(updater.release)
	for i := 0; i < 2; i++ {
		select {
		case <-updater.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for async flush %d/2 before CloseSession", i+1)
		}
	}

	callsBeforeClose := updater.getCalls()
	if len(callsBeforeClose) != 2 {
		t.Fatalf("expected 2 UpdatePodGroup calls before CloseSession, got %d", len(callsBeforeClose))
	}
	for _, c := range callsBeforeClose {
		if c.phase != scheduling.PodGroupInqueue {
			t.Errorf("expected flushed phase %q for %s, got %q", scheduling.PodGroupInqueue, c.name, c.phase)
		}
	}

	// CloseSession should reconcile PodGroupOldState and skip redundant UpdatePodGroup calls.
	framework.CloseSession(ssn)
	callsAfterClose := updater.getCalls()
	if len(callsAfterClose) != 2 {
		t.Errorf("expected no redundant UpdatePodGroup calls in CloseSession, got %d total calls", len(callsAfterClose))
	}
}

func TestEnqueueAsyncFlushWithSubsequentTransition(t *testing.T) {
	pg1 := util.BuildPodGroup("pg1", "c1", "c1", 1, nil, schedulingv1.PodGroupPending)
	pg1.ResourceVersion = "rv-0"
	pods := []*v1.Pod{
		util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", map[string]string{}, map[string]string{}),
	}

	updater := &asyncTestStatusUpdater{
		done: make(chan struct{}, 4),
	}
	ssn, cleanup := setupEnqueueFlushSession(t, updater, []*schedulingv1.PodGroup{pg1}, pods)
	defer cleanup()

	action := New()
	action.Initialize()
	action.Execute(ssn)

	select {
	case <-updater.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async flush")
	}

	// Simulate a subsequent action in the same session adding an Unschedulable condition.
	job := ssn.Jobs["c1/pg1"]
	if err := ssn.UpdatePodGroupCondition(job, &scheduling.PodGroupCondition{
		Type:         scheduling.PodGroupUnschedulableType,
		Status:       v1.ConditionTrue,
		Reason:       "NotEnoughResources",
		Message:      "insufficient resources",
		TransitionID: string(ssn.UID),
	}); err != nil {
		t.Fatalf("UpdatePodGroupCondition failed: %v", err)
	}

	framework.CloseSession(ssn)

	calls := updater.getCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 UpdatePodGroup calls (async Inqueue + CloseSession condition update), got %d", len(calls))
	}
	if calls[0].resourceVersion != "rv-0" || calls[0].phase != scheduling.PodGroupInqueue || calls[0].condCount != 0 {
		t.Errorf("unexpected first (async) call: %+v", calls[0])
	}
	if calls[1].resourceVersion != "rv-1" || calls[1].condCount != 1 {
		t.Errorf("expected CloseSession update to use refreshed ResourceVersion rv-1 and include condition, got %+v", calls[1])
	}
}

func TestEnqueueAsyncFlushFailureRetriesInCloseSession(t *testing.T) {
	pg1 := util.BuildPodGroup("pg1", "c1", "c1", 1, nil, schedulingv1.PodGroupPending)
	pg1.ResourceVersion = "rv-0"
	pods := []*v1.Pod{
		util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg1", map[string]string{}, map[string]string{}),
	}

	updater := &asyncTestStatusUpdater{
		done: make(chan struct{}, 4),
		failFn: func(callIndex int) error {
			if callIndex == 0 {
				return errors.New("transient apiserver error")
			}
			return nil
		},
	}
	ssn, cleanup := setupEnqueueFlushSession(t, updater, []*schedulingv1.PodGroup{pg1}, pods)
	defer cleanup()

	action := New()
	action.Initialize()
	action.Execute(ssn)

	select {
	case <-updater.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed async flush")
	}

	// CloseSession must retry because the async flush failed.
	framework.CloseSession(ssn)

	calls := updater.getCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 UpdatePodGroup calls (failed async + CloseSession retry), got %d", len(calls))
	}
	if calls[1].phase != scheduling.PodGroupInqueue || calls[1].resourceVersion != "rv-0" {
		t.Errorf("expected CloseSession retry with Inqueue and rv-0, got %+v", calls[1])
	}
}
