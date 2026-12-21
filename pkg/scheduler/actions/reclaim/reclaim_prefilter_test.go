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

package reclaim

import (
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type spyReclaimPredicatePlugin struct {
	mu      sync.Mutex
	visited map[string]int
}

func (p *spyReclaimPredicatePlugin) Name() string { return "spy-reclaim-predicate" }

func (p *spyReclaimPredicatePlugin) OnSessionOpen(ssn *framework.Session) {
	ssn.AddPredicateFn(p.Name(), func(task *api.TaskInfo, node *api.NodeInfo) error {
		p.mu.Lock()
		p.visited[node.Name]++
		p.mu.Unlock()
		return nil
	})
}

func (p *spyReclaimPredicatePlugin) OnSessionClose(*framework.Session) {}

func TestReclaimVictimPreFilterSkipsFullNonVictimNodes(t *testing.T) {
	trueValue := true
	spy := &spyReclaimPredicatePlugin{visited: map[string]int{}}

	n1 := util.BuildNode("n1", api.BuildResourceList("4", "8Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string))
	n2 := util.BuildNode("n2", api.BuildResourceList("4", "8Gi", []api.ScalarResource{{Name: "pods", Value: "10"}}...), make(map[string]string))

	lockedPod := util.BuildPod("c1", "locked-pod", "n1", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-locked",
		map[string]string{schedulingv1beta1.PodPreemptable: "false"}, make(map[string]string))
	victimPod := util.BuildPod("c1", "victim-pod", "n2", v1.PodRunning, api.BuildResourceList("4", "4Gi"), "pg-victim",
		map[string]string{schedulingv1beta1.PodPreemptable: "true"}, make(map[string]string))
	reclaimerPod := util.BuildPod("c1", "reclaimer-pod", "", v1.PodPending, api.BuildResourceList("4", "4Gi"), "pg-reclaimer",
		make(map[string]string), make(map[string]string))

	pgLocked := util.BuildPodGroup("pg-locked", "c1", "q2", 1, nil, schedulingv1beta1.PodGroupRunning)
	pgVictim := util.BuildPodGroup("pg-victim", "c1", "q2", 1, nil, schedulingv1beta1.PodGroupRunning)
	pgReclaimer := util.BuildPodGroup("pg-reclaimer", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue)

	test := uthelper.TestCommonStruct{
		Name: "reclaim prefilter skips full node without victim",
		Plugins: map[string]framework.PluginBuilder{
			conformance.PluginName: conformance.New,
			gang.PluginName:        gang.New,
			proportion.PluginName:  proportion.New,
			spy.Name():             func(framework.Arguments) framework.Plugin { return spy },
		},
		PodGroups: []*schedulingv1beta1.PodGroup{pgLocked, pgVictim, pgReclaimer},
		Pods:      []*v1.Pod{lockedPod, victimPod, reclaimerPod},
		Nodes:     []*v1.Node{n1, n2},
		Queues: []*schedulingv1beta1.Queue{
			util.BuildQueue("q1", 1, nil),
			util.BuildQueue("q2", 1, nil),
		},
	}

	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{Name: conformance.PluginName, EnabledReclaimable: &trueValue},
				{Name: gang.PluginName, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
				{Name: proportion.PluginName, EnabledQueueOrder: &trueValue, EnabledReclaimable: &trueValue, EnabledOverused: &trueValue, EnabledAllocatable: &trueValue},
				{Name: spy.Name(), EnabledPredicate: &trueValue},
			},
		},
	}

	ssn := test.RegisterSession(tiers, nil)
	defer test.Close()
	test.Run([]framework.Action{New()})

	if spy.visited["n1"] != 0 {
		t.Fatalf("expected full node n1 without reclaimable victim to be skipped before predicate, got %d visits", spy.visited["n1"])
	}
	if spy.visited["n2"] == 0 {
		t.Fatalf("expected node n2 with reclaimable victim to be evaluated by predicate")
	}
	if got := len(ssn.Jobs[api.JobID("c1/pg-reclaimer")].TaskStatusIndex[api.Pipelined]); got != 1 {
		t.Fatalf("expected 1 pipelined task for pg-reclaimer, got %d", got)
	}
}
