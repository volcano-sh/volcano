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

package preempt

import (
	"errors"
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type spyPredicatePlugin struct {
	mu      sync.Mutex
	visited map[string]int
	tasks   map[string]int
	failErr error
}

func (p *spyPredicatePlugin) Name() string { return "spy-predicate" }

func (p *spyPredicatePlugin) OnSessionOpen(ssn *framework.Session) {
	ssn.AddPredicateFn(p.Name(), func(task *api.TaskInfo, node *api.NodeInfo) error {
		p.mu.Lock()
		p.visited[node.Name]++
		p.tasks[task.Name]++
		p.mu.Unlock()
		return p.failErr
	})
}

func (p *spyPredicatePlugin) OnSessionClose(*framework.Session) {}

func TestPreemptVictimPreFilterSkipsFullNonVictimNodes(t *testing.T) {
	trueValue := true
	spy := &spyPredicatePlugin{visited: map[string]int{}, tasks: map[string]int{}}

	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)

	n1 := util.BuildNode("n1", api.BuildResourceList("4", "8Gi"), make(map[string]string))
	n2 := util.BuildNode("n2", api.BuildResourceList("4", "8Gi"), make(map[string]string))

	lockedPod := util.BuildPod("c1", "locked-pod", "n1", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-locked",
		map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string))
	victimPod := util.BuildPod("c1", "victim-pod", "n2", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-victim",
		map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string))
	preemptorPod := util.BuildPod("c1", "preemptor-pod", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-high",
		make(map[string]string), make(map[string]string))

	pgLocked := util.BuildPodGroup("pg-locked", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning)
	pgVictim := util.BuildPodGroup("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning)
	pgHigh := util.BuildPodGroupWithPrio("pg-high", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, "high-priority")

	test := uthelper.TestCommonStruct{
		Name: "prefilter skips full node without victim",
		Plugins: map[string]framework.PluginBuilder{
			conformance.PluginName: conformance.New,
			gang.PluginName:        gang.New,
			proportion.PluginName:  proportion.New,
			priority.PluginName:    priority.New,
			spy.Name():             func(framework.Arguments) framework.Plugin { return spy },
		},
		PriClass:  []*schedulingv1.PriorityClass{highPrio, lowPrio},
		PodGroups: []*schedulingv1beta1.PodGroup{pgLocked, pgVictim, pgHigh},
		Pods:      []*v1.Pod{lockedPod, victimPod, preemptorPod},
		Nodes:     []*v1.Node{n1, n2},
		Queues:    []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
	}

	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{Name: conformance.PluginName, EnabledPreemptable: &trueValue},
				{Name: gang.PluginName, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
				{Name: priority.PluginName, EnabledTaskOrder: &trueValue, EnabledJobOrder: &trueValue},
				{Name: proportion.PluginName, EnabledQueueOrder: &trueValue, EnabledReclaimable: &trueValue, EnabledOverused: &trueValue, EnabledAllocatable: &trueValue},
				{Name: spy.Name(), EnabledPredicate: &trueValue},
			},
		},
	}

	ssn := test.RegisterSession(tiers, nil)
	defer test.Close()
	test.Run([]framework.Action{New()})

	if spy.visited["n1"] != 0 {
		t.Fatalf("expected full node n1 without victim to be skipped before predicate, got %d visits", spy.visited["n1"])
	}
	if spy.visited["n2"] == 0 {
		t.Fatalf("expected node n2 with victim to be evaluated by predicate")
	}
	if got := len(ssn.Jobs[api.JobID("c1/pg-high")].TaskStatusIndex[api.Pipelined]); got != 1 {
		t.Fatalf("expected 1 pipelined task for pg-high, got %d", got)
	}
}

func TestPreemptGangEarlyBreakStopsUnreachableTasks(t *testing.T) {
	trueValue := true
	spy := &spyPredicatePlugin{
		visited: map[string]int{},
		tasks:   map[string]int{},
		failErr: errors.New("hard predicate failure"),
	}

	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)

	n1 := util.BuildNode("n1", api.BuildResourceList("4", "8Gi"), make(map[string]string))
	victimPod := util.BuildPod("c1", "victim-pod", "n1", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-victim",
		map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string))

	p1 := util.BuildPod("c1", "p1", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-gang", make(map[string]string), make(map[string]string))
	p2 := util.BuildPod("c1", "p2", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-gang", make(map[string]string), make(map[string]string))
	p3 := util.BuildPod("c1", "p3", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-gang", make(map[string]string), make(map[string]string))

	pgVictim := util.BuildPodGroup("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning)
	pgGang := util.BuildPodGroupWithPrio("pg-gang", "c1", "q1", 3, nil, schedulingv1beta1.PodGroupInqueue, "high-priority")

	test := uthelper.TestCommonStruct{
		Name: "gang early break stops remaining tasks",
		Plugins: map[string]framework.PluginBuilder{
			conformance.PluginName: conformance.New,
			gang.PluginName:        gang.New,
			proportion.PluginName:  proportion.New,
			priority.PluginName:    priority.New,
			spy.Name():             func(framework.Arguments) framework.Plugin { return spy },
		},
		PriClass:  []*schedulingv1.PriorityClass{highPrio, lowPrio},
		PodGroups: []*schedulingv1beta1.PodGroup{pgVictim, pgGang},
		Pods:      []*v1.Pod{victimPod, p1, p2, p3},
		Nodes:     []*v1.Node{n1},
		Queues:    []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
	}

	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{Name: conformance.PluginName, EnabledPreemptable: &trueValue},
				{Name: gang.PluginName, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
				{Name: priority.PluginName, EnabledTaskOrder: &trueValue, EnabledJobOrder: &trueValue},
				{Name: proportion.PluginName, EnabledQueueOrder: &trueValue, EnabledReclaimable: &trueValue, EnabledOverused: &trueValue, EnabledAllocatable: &trueValue},
				{Name: spy.Name(), EnabledPredicate: &trueValue},
			},
		},
	}

	test.RegisterSession(tiers, nil)
	defer test.Close()
	test.Run([]framework.Action{New()})

	// With MinAvailable=3 and 3 pending tasks, failing the first task leaves
	// maxPossible=2 < 3, so the remaining 2 tasks must not be evaluated.
	if len(spy.tasks) != 1 {
		t.Fatalf("expected early break after 1 failed task, but %d tasks were evaluated: %v", len(spy.tasks), spy.tasks)
	}
}
