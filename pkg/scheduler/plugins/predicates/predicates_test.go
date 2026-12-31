/*
Copyright 2021 The Volcano Authors.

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

package predicates

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/version"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/component-helpers/nodedeclaredfeatures/features/restartallcontainers"
	k8sframework "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	schedframework "k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/interpodaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodedeclaredfeatures"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeports"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeunschedulable"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodevolumelimits"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/podtopologyspread"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/tainttoleration"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumebinding"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumerestrictions"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumezone"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	volcanofeatures "volcano.sh/volcano/pkg/features"
	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/actions/backfill"
	"volcano.sh/volcano/pkg/scheduler/actions/preempt"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/api/devices"
	"volcano.sh/volcano/pkg/scheduler/api/devices/ascend/mindcluster/ascend310p/vnpu"
	"volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/gpushare"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/vgpu"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/deviceshare/devices/ascend/310p/vnpu"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/k8s"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/nodescore"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type fakeFilterPlugin struct {
	name    string
	message string
}

func (p *fakeFilterPlugin) Name() string {
	return p.name
}

func (p *fakeFilterPlugin) Filter(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ k8sframework.NodeInfo) *k8sframework.Status {
	return k8sframework.NewStatus(k8sframework.Unschedulable, p.message)
}

type fakeTrackingFilterPlugin struct {
	name      string
	callCount int
}

func (p *fakeTrackingFilterPlugin) Name() string {
	return p.name
}

func (p *fakeTrackingFilterPlugin) Filter(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ k8sframework.NodeInfo) *k8sframework.Status {
	p.callCount++
	return k8sframework.NewStatus(k8sframework.Success)
}

type fakeReservePlugin struct {
	name   string
	calls  *[]string
	status *k8sframework.Status
}

type fakePreScorePlugin struct {
	name           string
	preScoreStatus *k8sframework.Status
	preScoreCalls  int
}

type fakeScoreOnlyPlugin struct {
	name  string
	score int64
}

func (p *fakePreScorePlugin) Name() string {
	return p.name
}

func (p *fakePreScorePlugin) PreScore(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ []k8sframework.NodeInfo) *k8sframework.Status {
	p.preScoreCalls++
	return p.preScoreStatus
}

func (p *fakePreScorePlugin) Score(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ k8sframework.NodeInfo) (int64, *k8sframework.Status) {
	return 50, k8sframework.NewStatus(k8sframework.Success)
}

func (p *fakePreScorePlugin) ScoreExtensions() k8sframework.ScoreExtensions {
	return nil
}

func (p *fakeScoreOnlyPlugin) Name() string {
	return p.name
}

func (p *fakeScoreOnlyPlugin) Score(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ k8sframework.NodeInfo) (int64, *k8sframework.Status) {
	return p.score, nil
}

func (p *fakeScoreOnlyPlugin) ScoreExtensions() k8sframework.ScoreExtensions {
	return nil
}

func (p *fakeReservePlugin) Name() string {
	return p.name
}

func (p *fakeReservePlugin) Reserve(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ string) *k8sframework.Status {
	*p.calls = append(*p.calls, "reserve-"+p.name)
	if p.status != nil {
		return p.status
	}
	return k8sframework.NewStatus(k8sframework.Success)
}

func (p *fakeReservePlugin) Unreserve(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ string) {
	*p.calls = append(*p.calls, "unreserve-"+p.name)
}

func getWorkerAffinity() *apiv1.Affinity {
	return &apiv1.Affinity{
		PodAntiAffinity: &apiv1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []apiv1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "role",
								Operator: "In",
								Values:   []string{"worker"},
							},
						},
					},
					TopologyKey: "kubernetes.io/hostname",
				},
			},
		},
	}
}

// TestTaskPodAnnotations verifies device allocation annotations flow through
// TaskInfo's scheduler-owned Pod annotation map.
func TestTaskPodAnnotations(t *testing.T) {
	task := &api.TaskInfo{}

	task.MergePodAnnotations(map[string]string{
		"volcano.sh/vgpu-node":    "node-a",
		"volcano.sh/vgpu-ids-new": "gpu-a",
	})
	got := task.PodAnnotations
	if got["volcano.sh/vgpu-node"] != "node-a" {
		t.Fatalf("expected vgpu-node=node-a, got %q", got["volcano.sh/vgpu-node"])
	}

	task.MergePodAnnotations(map[string]string{
		"volcano.sh/vgpu-node": "node-b",
	})
	got = task.PodAnnotations
	if got["volcano.sh/vgpu-node"] != "node-b" {
		t.Fatalf("expected vgpu-node overwritten to node-b, got %q", got["volcano.sh/vgpu-node"])
	}

	task.DeletePodAnnotations("volcano.sh/vgpu-node")
	got = task.PodAnnotations
	if _, ok := got["volcano.sh/vgpu-node"]; ok {
		t.Fatalf("expected vgpu-node removed")
	}
	if got["volcano.sh/vgpu-ids-new"] != "gpu-a" {
		t.Fatalf("expected unrelated bind annotation preserved")
	}
}

func TestEventHandler(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		PluginName:          New,
		gang.PluginName:     gang.New,
		priority.PluginName: priority.New,
	}

	// pending pods
	w1 := util.BuildPod("ns1", "worker-1", "", apiv1.PodPending, api.BuildResourceList("3", "3k"), "pg1", map[string]string{"role": "worker"}, map[string]string{"selector": "worker"})
	w2 := util.BuildPod("ns1", "worker-2", "", apiv1.PodPending, api.BuildResourceList("5", "5k"), "pg1", map[string]string{"role": "worker"}, map[string]string{})
	w3 := util.BuildPod("ns1", "worker-3", "", apiv1.PodPending, api.BuildResourceList("4", "4k"), "pg2", map[string]string{"role": "worker"}, map[string]string{})
	w1.Spec.Affinity = getWorkerAffinity()
	w2.Spec.Affinity = getWorkerAffinity()
	w3.Spec.Affinity = getWorkerAffinity()

	// nodes
	n1 := util.BuildNode("node1", api.BuildResourceList("14", "14k", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{"selector": "worker"})
	n2 := util.BuildNode("node2", api.BuildResourceList("3", "3k", []api.ScalarResource{{Name: "pods", Value: "10"}}...), map[string]string{})
	n1.Labels["kubernetes.io/hostname"] = "node1"
	n2.Labels["kubernetes.io/hostname"] = "node2"

	// priority
	p1 := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "p1"}, Value: 1}
	p2 := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "p2"}, Value: 2}
	// podgroup
	pg1 := util.BuildPodGroupWithPrio("pg1", "ns1", "q1", 2, nil, schedulingv1beta1.PodGroupInqueue, p2.Name)
	pg2 := util.BuildPodGroupWithPrio("pg2", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, p1.Name)

	// queue
	queue1 := util.BuildQueue("q1", 0, nil)

	// tests
	tests := []uthelper.TestCommonStruct{
		{
			Name:      "pod-deallocate",
			Plugins:   plugins,
			Pods:      []*apiv1.Pod{w1, w2, w3},
			Nodes:     []*apiv1.Node{n1, n2},
			PriClass:  []*schedulingv1.PriorityClass{p1, p2},
			PodGroups: []*schedulingv1beta1.PodGroup{pg1, pg2},
			Queues:    []*schedulingv1beta1.Queue{queue1},
			ExpectBindMap: map[string]string{ // podKey -> node
				"ns1/worker-3": "node1",
			},
			ExpectBindsNum: 1,
		},
	}

	for i, test := range tests {
		// allocate
		actions := []framework.Action{allocate.New()}
		trueValue := true
		tiers := []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{
						Name:             PluginName,
						EnabledPredicate: &trueValue,
					},
					{
						Name:                gang.PluginName,
						EnabledJobReady:     &trueValue,
						EnabledJobPipelined: &trueValue,
					},
					{
						Name:            priority.PluginName,
						EnabledJobOrder: &trueValue,
					},
				},
			},
		}
		t.Run(test.Name, func(t *testing.T) {
			test.RegisterSession(tiers, nil)
			defer test.Close()
			test.Run(actions)
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNodeNum(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		PluginName: New,
	}

	// pending pods
	w1 := util.BuildPod("ns1", "worker-1", "", apiv1.PodPending, nil, "pg1", map[string]string{"role": "worker"}, map[string]string{"selector": "worker"})
	w2 := util.BuildPod("ns1", "worker-2", "", apiv1.PodPending, nil, "pg1", map[string]string{"role": "worker"}, map[string]string{})
	w3 := util.BuildPod("ns1", "worker-3", "", apiv1.PodPending, nil, "pg2", map[string]string{"role": "worker"}, map[string]string{})

	// nodes
	n1 := util.BuildNode("node1", api.BuildResourceList("4", "4k", []api.ScalarResource{{Name: "pods", Value: "2"}}...), map[string]string{"selector": "worker"})

	// priority
	p1 := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "p1"}, Value: 1}
	p2 := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "p2"}, Value: 2}

	// podgroup
	pg1 := util.BuildPodGroupWithPrio("pg1", "ns1", "q1", 2, nil, schedulingv1beta1.PodGroupInqueue, p2.Name)
	pg2 := util.BuildPodGroupWithPrio("pg2", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, p1.Name)

	// queue
	queue1 := util.BuildQueue("q1", 0, nil)

	// tests
	tests := []uthelper.TestCommonStruct{
		{
			Name:      "pod-predicate",
			Plugins:   plugins,
			Pods:      []*apiv1.Pod{w1, w2, w3},
			Nodes:     []*apiv1.Node{n1},
			PriClass:  []*schedulingv1.PriorityClass{p1, p2},
			PodGroups: []*schedulingv1beta1.PodGroup{pg1, pg2},
			Queues:    []*schedulingv1beta1.Queue{queue1},
			ExpectBindMap: map[string]string{ // podKey -> node
				"ns1/worker-1": "node1",
				"ns1/worker-2": "node1",
			},
			ExpectBindsNum: 2,
		},
	}

	for i, test := range tests {
		// allocate
		actions := []framework.Action{allocate.New(), backfill.New()}
		trueValue := true
		tiers := []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{
						Name:             PluginName,
						EnabledPredicate: &trueValue,
					},
				},
			},
		}
		t.Run(test.Name, func(t *testing.T) {
			test.RegisterSession(tiers, nil)
			defer test.Close()
			test.Run(actions)
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPodAntiAffinity(t *testing.T) {
	plugins := map[string]framework.PluginBuilder{
		PluginName:          New,
		priority.PluginName: priority.New,
	}
	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)

	w1 := util.BuildPodWithPriority("ns1", "worker-1", "n1", apiv1.PodRunning, api.BuildResourceList("3", "3G"), "pg1", map[string]string{"role": "worker"}, map[string]string{}, &highPrio.Value)
	w2 := util.BuildPodWithPriority("ns1", "worker-2", "n1", apiv1.PodRunning, api.BuildResourceList("3", "3G"), "pg1", map[string]string{}, map[string]string{}, &lowPrio.Value)
	w3 := util.BuildPodWithPriority("ns1", "worker-3", "", apiv1.PodPending, api.BuildResourceList("3", "3G"), "pg2", map[string]string{"role": "worker"}, map[string]string{}, &highPrio.Value)
	w1.Spec.Affinity = getWorkerAffinity()
	w3.Spec.Affinity = getWorkerAffinity()

	// nodes
	n1 := util.BuildNode("n1", api.BuildResourceList("12", "12G", []api.ScalarResource{{Name: "pods", Value: "2"}}...), map[string]string{})
	n1.Labels["kubernetes.io/hostname"] = "node1"

	// podgroup
	pg1 := util.BuildPodGroupWithPrio("pg1", "ns1", "q1", 0, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name)
	pg2 := util.BuildPodGroupWithPrio("pg2", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name)

	// queue
	queue1 := util.BuildQueue("q1", 0, api.BuildResourceList("9", "9G"))

	// tests
	tests := []uthelper.TestCommonStruct{
		{
			Name:            "pod-anti-affinity",
			Plugins:         plugins,
			Pods:            []*apiv1.Pod{w1, w2, w3},
			Nodes:           []*apiv1.Node{n1},
			PriClass:        []*schedulingv1.PriorityClass{lowPrio, highPrio},
			PodGroups:       []*schedulingv1beta1.PodGroup{pg1, pg2},
			Queues:          []*schedulingv1beta1.Queue{queue1},
			ExpectPipeLined: map[string][]string{},
			ExpectEvicted:   []string{},
			ExpectEvictNum:  0,
		},
	}

	for i, test := range tests {
		// allocate
		actions := []framework.Action{allocate.New(), preempt.New()}
		trueValue := true
		tiers := []conf.Tier{
			{
				Plugins: []conf.PluginOption{
					{
						Name:             PluginName,
						EnabledPredicate: &trueValue,
					},
					{
						Name:               priority.PluginName,
						EnabledPreemptable: &trueValue,
						EnabledJobStarving: &trueValue,
					},
				},
			},
		}
		test.PriClass = []*schedulingv1.PriorityClass{highPrio, lowPrio}
		t.Run(test.Name, func(t *testing.T) {
			test.RegisterSession(tiers, []conf.Configuration{{Name: actions[1].Name(),
				Arguments: map[string]interface{}{preempt.EnableTopologyAwarePreemptionKey: true}}})
			defer test.Close()
			test.Run(actions)
			if err := test.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		matching bool
	}{
		{name: "existing pod required anti-affinity blocks gang", matching: true},
		{name: "nonmatching target allows gang"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			high := util.BuildPriorityClass("owner-priority", 100)
			low := util.BuildPriorityClass("target-priority", 10)
			request := api.BuildResourceList("1", "1Gi")
			owner := util.BuildPodWithPriority("ns", "owner", "", apiv1.PodPending, request, "pg", nil, nil, &high.Value)
			owner.Spec.Affinity = &apiv1.Affinity{PodAntiAffinity: &apiv1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []apiv1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "target"}},
					TopologyKey:   apiv1.LabelHostname,
				}},
			}}
			role := "other"
			if tc.matching {
				role = "target"
			}
			target := util.BuildPodWithPriority("ns", "target", "", apiv1.PodPending, request, "pg", map[string]string{"role": role}, nil, &low.Value)
			node := util.BuildNode("node", api.BuildResourceList("4", "4Gi", api.ScalarResource{Name: "pods", Value: "10"}), map[string]string{apiv1.LabelHostname: "node"})
			fixture := uthelper.TestCommonStruct{
				Plugins: map[string]framework.PluginBuilder{PluginName: New, gang.PluginName: gang.New, priority.PluginName: priority.New},
				Pods:    []*apiv1.Pod{owner, target}, Nodes: []*apiv1.Node{node},
				PriClass:  []*schedulingv1.PriorityClass{high, low},
				PodGroups: []*schedulingv1beta1.PodGroup{util.BuildPodGroup("pg", "ns", "q", 2, nil, schedulingv1beta1.PodGroupInqueue)},
				Queues:    []*schedulingv1beta1.Queue{util.BuildQueue("q", 1, nil)},
			}
			enabled := true
			tiers := []conf.Tier{{Plugins: []conf.PluginOption{
				{Name: PluginName, EnabledPredicate: &enabled},
				{Name: gang.PluginName, EnabledJobReady: &enabled, EnabledJobPipelined: &enabled},
				{Name: priority.PluginName, EnabledTaskOrder: &enabled},
			}}}
			ssn := fixture.RegisterSession(tiers, nil)
			defer fixture.Close()
			fixture.Run([]framework.Action{allocate.New()})
			if tc.matching {
				require.NoError(t, fixture.CheckAll(0))
				assert.True(t, ssn.Nodes[node.Name].Used.IsEmpty(), "discard must restore tentative resource use")
			} else {
				fixture.ExpectBindMap = map[string]string{"ns/owner": node.Name, "ns/target": node.Name}
				fixture.ExpectBindsNum = 2
				require.NoError(t, fixture.CheckAll(0))
			}
		})
	}
}

func TestInSessionRequiredAntiAffinityUpdates(t *testing.T) {
	tests := []struct {
		name     string
		pipeline bool
		evict    bool
	}{
		{name: "allocate and discard"},
		{name: "pipeline and discard", pipeline: true},
		{name: "evict and restore", evict: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := util.BuildNode("node-1", api.BuildResourceList("4", "4Gi", api.ScalarResource{Name: "pods", Value: "10"}), map[string]string{apiv1.LabelHostname: "node-1"})
			owner := util.BuildPod("ns", "owner", "", apiv1.PodPending, api.BuildResourceList("1", "1Mi"), "pg", nil, nil)
			owner.Spec.Affinity = &apiv1.Affinity{PodAntiAffinity: &apiv1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []apiv1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "target"}},
					TopologyKey:   apiv1.LabelHostname,
				}},
			}}
			if test.evict {
				owner.Spec.NodeName = node.Name
				owner.Status.Phase = apiv1.PodRunning
			}
			target := util.BuildPod("ns", "target", "", apiv1.PodPending, api.BuildResourceList("1", "1Mi"), "pg", map[string]string{"role": "target"}, nil)
			var plugin *PredicatesPlugin
			enabled := true
			env := uthelper.TestCommonStruct{
				Plugins: map[string]framework.PluginBuilder{PluginName: func(args framework.Arguments) framework.Plugin {
					plugin = New(args).(*PredicatesPlugin)
					return plugin
				}},
				Pods: []*apiv1.Pod{owner, target}, Nodes: []*apiv1.Node{node},
				PodGroups: []*schedulingv1beta1.PodGroup{util.BuildPodGroup("pg", "ns", "q", 2, nil, schedulingv1beta1.PodGroupInqueue)},
				Queues:    []*schedulingv1beta1.Queue{util.BuildQueue("q", 1, nil)},
			}
			ssn := env.RegisterSession([]conf.Tier{{Plugins: []conf.PluginOption{{Name: PluginName, EnabledPredicate: &enabled}}}}, nil)
			defer env.Close()
			job := ssn.Jobs["ns/pg"]
			ownerTask, targetTask := job.Tasks[api.TaskID(owner.UID)], job.Tasks[api.TaskID(target.UID)]
			if !assert.NotNil(t, ownerTask) || !assert.NotNil(t, targetTask) {
				return
			}
			check := func(rejected bool) {
				// Each check represents a new scheduling attempt against the updated snapshot.
				state := schedframework.NewCycleState()
				nodes, err := plugin.Handle.SnapshotSharedLister().NodeInfos().List()
				if !assert.NoError(t, err) || !assert.NoError(t, plugin.PrePredicate(targetTask, state, nodes)) {
					return
				}
				err = plugin.Predicate(targetTask, ssn.Nodes[node.Name], state)
				if rejected {
					assert.ErrorContains(t, err, "anti-affinity")
				} else {
					assert.NoError(t, err)
				}
				list, err := plugin.Handle.SnapshotSharedLister().NodeInfos().HavePodsWithRequiredAntiAffinityList()
				assert.NoError(t, err)
				if rejected {
					assert.Len(t, list, 1)
				} else {
					assert.Empty(t, list)
				}
			}
			check(test.evict)
			stmt := framework.NewStatement(ssn)
			switch {
			case test.evict:
				stmt.Evict(ownerTask, "test restore")
			case test.pipeline:
				if !assert.NoError(t, ssn.PrePredicateFn(ownerTask)) || !assert.NoError(t, stmt.Pipeline(ownerTask, node.Name, false)) {
					return
				}
			default:
				if !assert.NoError(t, ssn.PrePredicateFn(ownerTask)) || !assert.NoError(t, stmt.Allocate(ownerTask, ssn.Nodes[node.Name])) {
					return
				}
			}
			check(!test.evict)
			stmt.Discard()
			check(test.evict)
		})
	}
}

func TestReadWriteOncePodPreemption(t *testing.T) {
	const (
		namespace = "ns1"
		claimName = "data"
		nodeName  = "node1"
	)

	pvc := &apiv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: claimName},
		Spec: apiv1.PersistentVolumeClaimSpec{
			AccessModes: []apiv1.PersistentVolumeAccessMode{apiv1.ReadWriteOncePod},
		},
	}
	preempteePod := util.BuildPodWithPVC(namespace, "preemptee", nodeName, apiv1.PodRunning,
		api.BuildResourceList("1", "1G"), pvc, "pg1", nil, nil)
	preemptorPod := util.BuildPodWithPVC(namespace, "preemptor", "", apiv1.PodPending,
		api.BuildResourceList("1", "1G"), pvc, "pg2", nil, nil)

	test := uthelper.TestCommonStruct{
		Name:    "preempt pod using ReadWriteOncePod PVC",
		Plugins: map[string]framework.PluginBuilder{PluginName: New},
		Pods:    []*apiv1.Pod{preempteePod, preemptorPod},
		Nodes: []*apiv1.Node{
			util.BuildNode(nodeName, api.BuildResourceList("2", "2G", api.ScalarResource{Name: "pods", Value: "10"}), nil),
		},
		PodGroups: []*schedulingv1beta1.PodGroup{
			util.BuildPodGroup("pg1", namespace, "q1", 0, nil, schedulingv1beta1.PodGroupRunning),
			util.BuildPodGroup("pg2", namespace, "q1", 1, nil, schedulingv1beta1.PodGroupInqueue),
		},
		Queues: []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, api.BuildResourceList("2", "2G"))},
		PVCs:   []*apiv1.PersistentVolumeClaim{pvc},
	}

	enabled := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:               PluginName,
					EnabledPredicate:   &enabled,
					EnabledPreemptable: &enabled,
					Arguments: map[string]interface{}{
						NodeVolumeLimitsEnable: false,
						VolumeBindingEnable:    false,
						VolumeZoneEnable:       false,
					},
				},
			},
		},
	}

	ssn := test.RegisterSession(tiers, nil)
	defer test.Close()

	ctx := context.Background()
	preemptee := api.NewTaskInfo(preempteePod)
	preemptor := api.NewTaskInfo(preemptorPod)
	state := ssn.GetCycleState(preemptor.UID)
	nodeInfo := ssn.Nodes[nodeName]

	require.NoError(t, ssn.PrePredicateFn(preemptor))
	require.Error(t, ssn.SimulatePredicateFn(ctx, state, preemptor, nodeInfo), "expected RWOP conflict before removing preemptee")

	require.NoError(t, ssn.SimulateRemoveTaskFn(ctx, state, preemptor, preemptee, nodeInfo))
	nodeInfo.RemoveTask(preemptee)
	require.NoError(t, ssn.SimulatePredicateFn(ctx, state, preemptor, nodeInfo), "expected preemptor to fit after removing RWOP holder")

	require.NoError(t, ssn.SimulateAddTaskFn(ctx, state, preemptor, preemptee, nodeInfo))
	require.NoError(t, nodeInfo.AddTask(preemptee))
	assert.Error(t, ssn.SimulatePredicateFn(ctx, state, preemptor, nodeInfo), "expected RWOP conflict after adding preemptee back")
}

func TestSimulatePredicates(t *testing.T) {
	type constraintKind int
	const (
		constraintPodAntiAffinity constraintKind = iota
		constraintTopologySpread
		constraintHostPort
		constraintRWOP
	)

	tests := []struct {
		name       string
		constraint constraintKind
		protected  bool
		wantVictim bool
	}{
		{
			name:       "topology spread removes matching victim and reprieves unrelated pod",
			constraint: constraintTopologySpread,
			wantVictim: true,
		},
		{
			name:       "pod anti affinity removes matching victim and reprieves unrelated pod",
			constraint: constraintPodAntiAffinity,
			wantVictim: true,
		},
		{
			name:       "RWOP removes holder and reprieves unrelated pod",
			constraint: constraintRWOP,
			wantVictim: true,
		},
		{
			name:       "host port removes matching victim and reprieves unrelated pod",
			constraint: constraintHostPort,
			wantVictim: true,
		},
		{
			name:       "topology spread remains blocked by an equal priority job",
			constraint: constraintTopologySpread,
			protected:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			low := util.BuildPriorityClass("low", 10)
			medium := util.BuildPriorityClass("medium", 20)
			high := util.BuildPriorityClass("high", 100)
			labels := map[string]string{"role": "worker"}
			requests := api.BuildResourceList("1", "1G")

			unrelated := util.BuildPodWithPriority("ns1", "unrelated", "n1", apiv1.PodRunning, requests, "existing", nil, nil, &low.Value)
			victim := util.BuildPodWithPriority("ns1", "victim", "n1", apiv1.PodRunning, requests, "existing", labels, nil, &medium.Value)
			incoming := util.BuildPodWithPriority("ns1", "incoming", "", apiv1.PodPending, requests, "incoming", labels, nil, &high.Value)

			var pvcs []*apiv1.PersistentVolumeClaim
			switch tc.constraint {
			case constraintRWOP:
				pvcs = []*apiv1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "data"},
						Spec: apiv1.PersistentVolumeClaimSpec{
							AccessModes: []apiv1.PersistentVolumeAccessMode{apiv1.ReadWriteOncePod},
						},
					},
				}
				volumes := []apiv1.Volume{
					{
						Name: "data",
						VolumeSource: apiv1.VolumeSource{
							PersistentVolumeClaim: &apiv1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
						},
					},
				}
				victim.Spec.Volumes = volumes
				incoming.Spec.Volumes = volumes
			case constraintHostPort:
				ports := []apiv1.ContainerPort{{ContainerPort: 8080, HostPort: 8080, Protocol: apiv1.ProtocolTCP}}
				victim.Spec.Containers[0].Ports = ports
				incoming.Spec.Containers[0].Ports = ports
			case constraintTopologySpread:
				// One eligible domain with minDomains=2 makes the global minimum zero,
				// so the incoming pod fits only after the matching victim is removed.
				minDomains := int32(2)
				incoming.Spec.TopologySpreadConstraints = []apiv1.TopologySpreadConstraint{
					{
						MaxSkew:           1,
						MinDomains:        &minDomains,
						TopologyKey:       apiv1.LabelHostname,
						WhenUnsatisfiable: apiv1.DoNotSchedule,
						LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
					},
				}
			case constraintPodAntiAffinity:
				incoming.Spec.Affinity = getWorkerAffinity()
			}

			pods := []*apiv1.Pod{unrelated, victim, incoming}
			if tc.protected {
				pods = append(pods, util.BuildPodWithPriority("ns1", "protected", "n1", apiv1.PodRunning, requests, "protected", labels, nil, &high.Value))
			}

			test := uthelper.TestCommonStruct{
				Plugins: map[string]framework.PluginBuilder{
					PluginName:          New,
					priority.PluginName: priority.New,
				},
				Pods: pods,
				PVCs: pvcs,
				Nodes: []*apiv1.Node{
					util.BuildNode("n1", api.BuildResourceList("10", "10G", api.ScalarResource{Name: "pods", Value: "10"}), map[string]string{apiv1.LabelHostname: "n1"}),
				},
				PriClass: []*schedulingv1.PriorityClass{low, medium, high},
				PodGroups: []*schedulingv1beta1.PodGroup{
					util.BuildPodGroupWithPrio("existing", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, low.Name),
					util.BuildPodGroupWithPrio("incoming", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, high.Name),
					util.BuildPodGroupWithPrio("protected", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, high.Name),
				},
				Queues: []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			}
			if tc.wantVictim {
				test.ExpectEvicted = []string{"ns1/victim"}
				test.ExpectEvictNum = 1
				test.ExpectPipeLined = map[string][]string{"ns1/incoming": {"n1"}}
			}

			enabled := true
			tiers := []conf.Tier{
				{
					Plugins: []conf.PluginOption{
						{
							Name:               PluginName,
							EnabledPredicate:   &enabled,
							EnabledPreemptable: &enabled,
							Arguments: framework.Arguments{
								NodeVolumeLimitsEnable: false,
								VolumeBindingEnable:    false,
								VolumeZoneEnable:       false,
							},
						},
						{
							Name:               priority.PluginName,
							EnabledPreemptable: &enabled,
							EnabledJobStarving: &enabled,
							EnabledTaskOrder:   &enabled,
							EnabledJobOrder:    &enabled,
						},
					},
				},
			}
			configurations := []conf.Configuration{
				{
					Name:      "preempt",
					Arguments: framework.Arguments{preempt.EnableTopologyAwarePreemptionKey: true},
				},
			}

			test.RegisterSession(tiers, configurations)
			defer test.Close()
			test.Run([]framework.Action{preempt.New()})
			require.NoError(t, test.CheckAll(0))
		})
	}
}

func TestSimulateFilterDispatch(t *testing.T) {
	ResetVolumeBindingPluginForTest()
	defer ResetVolumeBindingPluginForTest()

	var pp *PredicatesPlugin
	fixture := uthelper.TestCommonStruct{
		Plugins: map[string]framework.PluginBuilder{
			PluginName: func(args framework.Arguments) framework.Plugin {
				pp = New(args).(*PredicatesPlugin)
				return pp
			},
		},
		Nodes: []*apiv1.Node{util.BuildNode("node", api.BuildResourceList("10", "10Gi"), nil)},
	}

	enabled := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{Name: PluginName, EnabledPredicate: &enabled},
			},
		},
	}
	ssn := fixture.RegisterSession(tiers, nil)
	defer fixture.Close()

	expectedOrder := []string{
		nodeports.Name,
		interpodaffinity.Name,
		nodevolumelimits.CSIName,
		volumerestrictions.Name,
		podtopologyspread.Name,
		dynamicresources.Name,
	}
	assert.Equal(t, expectedOrder, pp.SimulateFilterOrder)

	task := api.NewTaskInfo(util.BuildPod("default", "incoming", "", apiv1.PodPending, nil, "job", nil, nil))
	simulated := sets.New(pp.SimulateFilterOrder...)

	tests := []struct {
		name    string
		skipDRA bool
	}{
		{name: "DRA rejection is preserved"},
		{name: "PreFilter Skip is respected", skipDRA: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			trackers := make(map[string]*fakeTrackingFilterPlugin, len(pp.FilterOrder))
			for _, name := range pp.FilterOrder {
				tracker := &fakeTrackingFilterPlugin{name: name}
				trackers[name] = tracker
				pp.FilterPlugins[name] = tracker
			}
			pp.FilterPlugins[dynamicresources.Name] = &fakeFilterPlugin{
				name:    dynamicresources.Name,
				message: "claim unavailable",
			}

			state := schedframework.NewCycleState()
			if tc.skipDRA {
				state.SetSkipFilterPlugins(sets.New(dynamicresources.Name))
			}

			err := ssn.SimulatePredicateFn(context.Background(), state, task, ssn.Nodes["node"])
			if tc.skipDRA {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "claim unavailable")
			}

			for name, tracker := range trackers {
				if name == dynamicresources.Name {
					continue
				}
				wantCalls := 0
				if simulated.Has(name) {
					wantCalls = 1
				}
				assert.Equal(t, wantCalls, tracker.callCount, name)
			}
		})
	}
}

func TestSetUpDynamicResourcesArgs_Default(t *testing.T) {
	dra := defaultDynamicResourcesArgs()
	setUpDynamicResourcesArgs(dra, nil)

	assert.Equal(t, &metav1.Duration{Duration: defaultDRAFilterTimeout}, dra.FilterTimeout)
}

func TestSetUpDynamicResourcesArgs_OverideSeconds(t *testing.T) {
	tests := []struct {
		name        string
		rawArgs     framework.Arguments
		expectedDur time.Duration
	}{
		{
			name:        "override with seconds (int)",
			rawArgs:     framework.Arguments{draFilterTimeoutSecondsKey: 3},
			expectedDur: 3 * time.Second,
		},
		{
			name:        "ignore negative seconds",
			rawArgs:     framework.Arguments{draFilterTimeoutSecondsKey: -5},
			expectedDur: defaultDRAFilterTimeout,
		},
		{
			name:        "no key keeps default",
			rawArgs:     framework.Arguments{},
			expectedDur: defaultDRAFilterTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dra := defaultDynamicResourcesArgs()
			setUpDynamicResourcesArgs(dra, tt.rawArgs)
			assert.Equal(t, &metav1.Duration{Duration: tt.expectedDur}, dra.FilterTimeout)
		})
	}
}

func TestInitPlugin(t *testing.T) {
	tests := []struct {
		name                      string
		disableVolumeRestrictions bool
		enableNodeAffinity        bool
		enableNodePorts           bool
		enableTaintToleration     bool
		enablePodAffinity         bool
		enableNodeVolumeLimits    bool
		enableVolumeZone          bool
		enablePodTopologySpread   bool
		enableVolumeBinding       bool
		enableDRA                 bool
		enableNodeDeclaredFeat    bool
		expectInFilter            []string
		expectInStableFilter      []string
		expectInPrefilter         []string
		expectInPreScore          []string
		expectInReserve           []string
		expectInPreBind           []string
		expectInScore             []string
		expectNotInFilter         []string
		expectNotInStableFilter   []string
		expectNotInPrefilter      []string
		expectNotInPreScore       []string
		expectNotInReserve        []string
		expectNotInPreBind        []string
		expectNotInScore          []string
	}{
		{
			name:                      "volume restrictions disabled",
			disableVolumeRestrictions: true,
			expectNotInFilter:         []string{volumerestrictions.Name},
			expectNotInPrefilter:      []string{volumerestrictions.Name},
		},
		{
			name:                    "all default plugins enabled without volume binding and dra",
			enableNodeAffinity:      true,
			enableNodePorts:         true,
			enableTaintToleration:   true,
			enablePodAffinity:       true,
			enableNodeVolumeLimits:  true,
			enableVolumeZone:        true,
			enablePodTopologySpread: true,
			enableVolumeBinding:     false,
			enableDRA:               false,
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, nodeports.Name, tainttoleration.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumerestrictions.Name, volumezone.Name, podtopologyspread.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeaffinity.Name, nodeports.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumerestrictions.Name, volumezone.Name, podtopologyspread.Name},
			expectNotInPreScore:     []string{volumebinding.Name, dynamicresources.Name},
			expectInReserve:         []string{},
			expectInPreBind:         []string{},
			expectInScore:           []string{},
			expectNotInFilter:       []string{volumebinding.Name, dynamicresources.Name, nodedeclaredfeatures.Name},
			expectNotInStableFilter: []string{nodedeclaredfeatures.Name},
			expectNotInPrefilter:    []string{nodedeclaredfeatures.Name},
			expectNotInReserve:      []string{volumebinding.Name, dynamicresources.Name},
			expectNotInPreBind:      []string{volumebinding.Name, dynamicresources.Name},
			expectNotInScore:        []string{dynamicresources.Name, volumebinding.Name},
		},
		{
			name:                    "volume binding enabled",
			enableNodeAffinity:      true,
			enableNodePorts:         false,
			enableTaintToleration:   true,
			enablePodAffinity:       false,
			enableNodeVolumeLimits:  false,
			enableVolumeZone:        false,
			enablePodTopologySpread: false,
			enableVolumeBinding:     true,
			enableDRA:               false,
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name, volumerestrictions.Name, volumebinding.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{volumerestrictions.Name, volumebinding.Name},
			expectInPreScore:        []string{volumebinding.Name},
			expectNotInPreScore:     []string{dynamicresources.Name},
			expectInReserve:         []string{volumebinding.Name},
			expectInPreBind:         []string{volumebinding.Name},
			expectInScore:           []string{volumebinding.Name},
			expectNotInFilter:       []string{nodeports.Name, interpodaffinity.Name, dynamicresources.Name},
			expectNotInReserve:      []string{dynamicresources.Name},
			expectNotInPreBind:      []string{dynamicresources.Name},
		},
		{
			name:                    "dra enabled",
			enableNodeAffinity:      true,
			enableNodePorts:         false,
			enableTaintToleration:   true,
			enablePodAffinity:       false,
			enableNodeVolumeLimits:  false,
			enableVolumeZone:        false,
			enablePodTopologySpread: false,
			enableVolumeBinding:     false,
			enableDRA:               true,
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name, volumerestrictions.Name, dynamicresources.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeaffinity.Name, volumerestrictions.Name, dynamicresources.Name},
			expectNotInPreScore:     []string{volumebinding.Name, dynamicresources.Name},
			expectInReserve:         []string{dynamicresources.Name},
			expectInPreBind:         []string{dynamicresources.Name},
			expectInScore:           []string{dynamicresources.Name},
			expectNotInFilter:       []string{volumebinding.Name},
			expectNotInReserve:      []string{volumebinding.Name},
			expectNotInPreBind:      []string{volumebinding.Name},
			expectNotInScore:        []string{volumebinding.Name},
		},
		{
			name:                    "both volume binding and dra enabled",
			enableNodeAffinity:      true,
			enableNodePorts:         true,
			enableTaintToleration:   true,
			enablePodAffinity:       true,
			enableNodeVolumeLimits:  true,
			enableVolumeZone:        true,
			enablePodTopologySpread: true,
			enableVolumeBinding:     true,
			enableDRA:               true,
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, nodeports.Name, tainttoleration.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumerestrictions.Name, volumezone.Name, podtopologyspread.Name, volumebinding.Name, dynamicresources.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeports.Name, interpodaffinity.Name, volumerestrictions.Name, podtopologyspread.Name, volumebinding.Name, dynamicresources.Name},
			expectInPreScore:        []string{volumebinding.Name},
			expectNotInPreScore:     []string{dynamicresources.Name},
			expectInReserve:         []string{volumebinding.Name, dynamicresources.Name},
			expectInPreBind:         []string{volumebinding.Name, dynamicresources.Name},
			expectInScore:           []string{volumebinding.Name, dynamicresources.Name},
		},
		{
			name:                   "node declared features enabled",
			enableNodeAffinity:     true,
			enableTaintToleration:  true,
			enableNodeDeclaredFeat: true,
			expectInFilter:         []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name, nodedeclaredfeatures.Name},
			expectInStableFilter:   []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name, nodedeclaredfeatures.Name},
			expectInPrefilter:      []string{nodeaffinity.Name, nodedeclaredfeatures.Name},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset volume binding plugin for test isolation
			ResetVolumeBindingPluginForTest()
			featuregatetesting.SetFeatureGateEmulationVersionDuringTest(t, utilfeature.DefaultFeatureGate, version.MustParse("1.36"))
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NodeDeclaredFeatures, tt.enableNodeDeclaredFeat)

			arguments := framework.Arguments{
				NodeAffinityEnable:      tt.enableNodeAffinity,
				NodePortsEnable:         tt.enableNodePorts,
				TaintTolerationEnable:   tt.enableTaintToleration,
				PodAffinityEnable:       tt.enablePodAffinity,
				NodeVolumeLimitsEnable:  tt.enableNodeVolumeLimits,
				VolumeZoneEnable:        tt.enableVolumeZone,
				PodTopologySpreadEnable: tt.enablePodTopologySpread,
				VolumeBindingEnable:     tt.enableVolumeBinding,
			}
			if tt.disableVolumeRestrictions {
				arguments[VolumeRestrictionsEnable] = false
			}
			pp := New(arguments).(*PredicatesPlugin)
			pp.enabledPredicates.dynamicResourceAllocationEnable = tt.enableDRA

			nodeMap := map[string]k8sframework.NodeInfo{}
			client := k8sfake.NewSimpleClientset()
			informerFactory := informers.NewSharedInformerFactory(client, 0)
			pp.Handle = k8s.NewFramework(
				nodeMap,
				k8s.WithClientSet(client),
				k8s.WithInformerFactory(informerFactory),
			)

			pp.InitPlugin()

			// Verify FilterPlugins
			for _, pluginName := range tt.expectInFilter {
				if _, exists := pp.FilterPlugins[pluginName]; !exists {
					t.Errorf("expected %s in FilterPlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInFilter {
				if _, exists := pp.FilterPlugins[pluginName]; exists {
					t.Errorf("expected %s not in FilterPlugins, but found", pluginName)
				}
			}

			// Verify StableFilterPlugins
			for _, pluginName := range tt.expectInStableFilter {
				if _, exists := pp.StableFilterPlugins[pluginName]; !exists {
					t.Errorf("expected %s in StableFilterPlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInStableFilter {
				if _, exists := pp.StableFilterPlugins[pluginName]; exists {
					t.Errorf("expected %s not in StableFilterPlugins, but found", pluginName)
				}
			}

			// Verify PreFilterPlugins
			for _, pluginName := range tt.expectInPrefilter {
				if _, exists := pp.PreFilterPlugins[pluginName]; !exists {
					t.Errorf("expected %s in PreFilterPlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInPrefilter {
				if _, exists := pp.PreFilterPlugins[pluginName]; exists {
					t.Errorf("expected %s not in PreFilterPlugins, but found", pluginName)
				}
			}

			for _, pluginName := range tt.expectInPreScore {
				if _, exists := pp.PreScorePlugins[pluginName]; !exists {
					t.Errorf("expected %s in PreScorePlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInPreScore {
				if _, exists := pp.PreScorePlugins[pluginName]; exists {
					t.Errorf("expected %s not in PreScorePlugins, but found", pluginName)
				}
			}

			// Verify ReservePlugins
			for _, pluginName := range tt.expectInReserve {
				if _, exists := pp.ReservePlugins[pluginName]; !exists {
					t.Errorf("expected %s in ReservePlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInReserve {
				if _, exists := pp.ReservePlugins[pluginName]; exists {
					t.Errorf("expected %s not in ReservePlugins, but found", pluginName)
				}
			}

			// Verify PreBindPlugins
			for _, pluginName := range tt.expectInPreBind {
				if _, exists := pp.PreBindPlugins[pluginName]; !exists {
					t.Errorf("expected %s in PreBindPlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInPreBind {
				if _, exists := pp.PreBindPlugins[pluginName]; exists {
					t.Errorf("expected %s not in PreBindPlugins, but found", pluginName)
				}
			}

			// Verify ScorePlugins
			for _, pluginName := range tt.expectInScore {
				if _, exists := pp.ScorePlugins[pluginName]; !exists {
					t.Errorf("expected %s in ScorePlugins, but not found", pluginName)
				}
			}
			for _, pluginName := range tt.expectNotInScore {
				if _, exists := pp.ScorePlugins[pluginName]; exists {
					t.Errorf("expected %s not in ScorePlugins, but found", pluginName)
				}
			}

			// Verify VolumeBinding weight if enabled
			if tt.enableVolumeBinding {
				if weight, exists := pp.ScoreWeights[volumebinding.Name]; !exists || weight == 0 {
					t.Errorf("expected VolumeBinding to have non-zero weight in ScoreWeights")
				}
			}
			if tt.enableDRA {
				if weight, exists := pp.ScoreWeights[dynamicresources.Name]; !exists || weight != 1 {
					t.Errorf("expected DynamicResources to have weight 1 in ScoreWeights")
				}
			}
		})
	}
}

func TestBatchNodeOrderRunsPreScorePlugins(t *testing.T) {
	tests := []struct {
		name          string
		preScoreState *k8sframework.Status
		wantScore     bool
		wantError     bool
	}{
		{
			name:          "runs score after successful pre-score",
			preScoreState: k8sframework.NewStatus(k8sframework.Success),
			wantScore:     true,
		},
		{
			name:          "skips matching score when pre-score skips",
			preScoreState: k8sframework.NewStatus(k8sframework.Skip),
		},
		{
			name:          "returns pre-score error",
			preScoreState: k8sframework.NewStatus(k8sframework.Error, "pre-score failed"),
			wantError:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &fakePreScorePlugin{
				name:           "test-pre-score-plugin",
				preScoreStatus: tt.preScoreState,
			}
			pp := &PredicatesPlugin{
				PreScorePlugins: map[string]k8sframework.PreScorePlugin{plugin.Name(): plugin},
				PreScoreOrder:   []string{plugin.Name()},
				ScorePlugins:    map[string]nodescore.BaseScorePlugin{plugin.Name(): plugin},
				ScoreWeights:    map[string]int{plugin.Name(): 1},
				ScoreOrder:      []string{plugin.Name()},
			}
			nodeInfo := schedframework.NewNodeInfo()
			nodeInfo.SetNode(&apiv1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})

			scores, err := pp.BatchNodeOrder(
				&api.TaskInfo{Pod: &apiv1.Pod{}},
				[]k8sframework.NodeInfo{nodeInfo},
				schedframework.NewCycleState(),
			)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected pre-score error")
				}
				return
			}
			if err != nil {
				t.Fatalf("BatchNodeOrder returned an error: %v", err)
			}
			if plugin.preScoreCalls != 1 {
				t.Errorf("expected PreScore to be called once, got %d", plugin.preScoreCalls)
			}
			_, scored := scores["node-a"]
			if scored != tt.wantScore {
				t.Errorf("expected node score presence to be %t, got %t", tt.wantScore, scored)
			}
		})
	}
}

func TestBatchNodeOrderRunsScoreOnlyPlugins(t *testing.T) {
	tests := []struct {
		name         string
		scoreWeights map[string]int
		wantScore    float64
	}{
		{
			name:         "uses configured weight",
			scoreWeights: map[string]int{"score-only": 2},
			wantScore:    50,
		},
		{
			name:      "uses default weight",
			wantScore: 25,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &fakeScoreOnlyPlugin{name: "score-only", score: 25}
			pp := &PredicatesPlugin{
				ScorePlugins: map[string]nodescore.BaseScorePlugin{plugin.Name(): plugin},
				ScoreWeights: tt.scoreWeights,
				ScoreOrder:   []string{plugin.Name()},
			}
			nodeInfo := schedframework.NewNodeInfo()
			nodeInfo.SetNode(&apiv1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})

			scores, err := pp.BatchNodeOrder(
				&api.TaskInfo{Pod: &apiv1.Pod{}},
				[]k8sframework.NodeInfo{nodeInfo},
				schedframework.NewCycleState(),
			)
			if err != nil {
				t.Fatalf("BatchNodeOrder returned an error: %v", err)
			}
			if scores["node-a"] != tt.wantScore {
				t.Fatalf("expected node score %v, got %v", tt.wantScore, scores["node-a"])
			}
		})
	}
}

func TestHandleSkipPrePredicatePluginRetry(t *testing.T) {
	tests := []struct {
		name     string
		status   *k8sframework.Status
		wantSkip bool
	}{
		{name: "nil status re-enables the plugin"},
		{name: "explicit success re-enables the plugin", status: k8sframework.NewStatus(k8sframework.Success)},
		{name: "another skip keeps the plugin disabled", status: k8sframework.NewStatus(k8sframework.Skip), wantSkip: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const retryingPlugin, otherPlugin = "retrying-plugin", "other-plugin"
			task := api.NewTaskInfo(util.BuildPod("default", "pending", "", apiv1.PodPending, nil, "pg", nil, nil))
			state := schedframework.NewCycleState()

			for _, name := range []string{retryingPlugin, otherPlugin} {
				require.NoError(t, handleSkipPrePredicatePlugin(k8sframework.NewStatus(k8sframework.Skip), state, task, name))
				require.True(t, handleSkipPredicatePlugin(state, name))
			}

			require.NoError(t, handleSkipPrePredicatePlugin(tc.status, state, task, retryingPlugin))
			assert.Equal(t, tc.wantSkip, handleSkipPredicatePlugin(state, retryingPlugin))
			assert.True(t, handleSkipPredicatePlugin(state, otherPlugin), "retrying one plugin must preserve another plugin's Skip")
		})
	}
}

func TestPredicateVolumeRestrictions(t *testing.T) {
	tests := []struct {
		name         string
		mode         apiv1.PersistentVolumeAccessMode
		disabled     bool
		wantConflict bool
	}{
		{name: "RWOP rejects a second consumer after retry", mode: apiv1.ReadWriteOncePod, wantConflict: true},
		{name: "RWO allows same-node sharing", mode: apiv1.ReadWriteOnce},
		{name: "disabled restrictions allow a second consumer", mode: apiv1.ReadWriteOncePod, disabled: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const namespace, nodeName = "default", "node-1"

			pvc := &apiv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "data"},
				Spec: apiv1.PersistentVolumeClaimSpec{
					AccessModes: []apiv1.PersistentVolumeAccessMode{tc.mode},
				},
			}
			holder := util.BuildPodWithPVC(namespace, "holder", nodeName, apiv1.PodRunning, api.BuildResourceList("1", "1G"), pvc, "pg1", nil, nil)
			pending := util.BuildPodWithPVC(namespace, "pending", "", apiv1.PodPending, api.BuildResourceList("1", "1G"), pvc, "pg2", nil, nil)

			node := api.NewNodeInfo(util.BuildNode(nodeName, api.BuildResourceList("4", "4G", api.ScalarResource{Name: "pods", Value: "10"}), nil))
			nodeInfo := schedframework.NewNodeInfo()
			nodeInfo.SetNode(node.Node)

			client := k8sfake.NewSimpleClientset(pvc)
			factory := informers.NewSharedInformerFactory(client, 0)
			require.NoError(t, factory.Core().V1().PersistentVolumeClaims().Informer().GetStore().Add(pvc))

			pp := New(framework.Arguments{
				NodeAffinityEnable:       false,
				NodePortsEnable:          false,
				TaintTolerationEnable:    false,
				PodAffinityEnable:        false,
				NodeVolumeLimitsEnable:   false,
				VolumeZoneEnable:         false,
				PodTopologySpreadEnable:  false,
				VolumeBindingEnable:      false,
				VolumeRestrictionsEnable: !tc.disabled,
			}).(*PredicatesPlugin)
			pp.enabledPredicates.dynamicResourceAllocationEnable = false
			pp.Handle = k8s.NewFramework(
				map[string]k8sframework.NodeInfo{nodeName: nodeInfo},
				k8s.WithClientSet(client),
				k8s.WithInformerFactory(factory),
			)
			pp.InitPlugin()

			state := schedframework.NewCycleState()
			task := api.NewTaskInfo(pending)

			// An unused claim initially returns Skip; a retry after another pod uses
			// the claim must re-enable VolumeRestrictions on the same CycleState.
			require.NoError(t, pp.PrePredicate(task, state, []k8sframework.NodeInfo{nodeInfo}))
			require.NoError(t, pp.Predicate(task, node, state))

			nodeInfo.AddPod(holder)
			require.NoError(t, pp.PrePredicate(task, state, []k8sframework.NodeInfo{nodeInfo}))
			err := pp.Predicate(task, node, state)
			if tc.wantConflict {
				assert.ErrorContains(t, err, volumerestrictions.ErrReasonReadWriteOncePodConflict)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPredicateFailureReasonAggregationOrderStable(t *testing.T) {
	pp := New(nil).(*PredicatesPlugin)
	pp.enabledPredicates = predicateEnable{
		nodeAffinityEnable:    true,
		nodePortEnable:        true,
		taintTolerationEnable: true,
	}
	pp.StableFilterPlugins = map[string]k8sframework.FilterPlugin{
		nodeunschedulable.Name: &fakeFilterPlugin{name: nodeunschedulable.Name, message: "stable-nodeunschedulable"},
		nodeaffinity.Name:      &fakeFilterPlugin{name: nodeaffinity.Name, message: "stable-nodeaffinity"},
		tainttoleration.Name:   &fakeFilterPlugin{name: tainttoleration.Name, message: "stable-tainttoleration"},
	}
	pp.FilterPlugins = map[string]k8sframework.FilterPlugin{
		nodeunschedulable.Name: &fakeFilterPlugin{name: nodeunschedulable.Name, message: "stable-nodeunschedulable"},
		nodeaffinity.Name:      &fakeFilterPlugin{name: nodeaffinity.Name, message: "stable-nodeaffinity"},
		nodeports.Name:         &fakeFilterPlugin{name: nodeports.Name, message: "normal-nodeports"},
		tainttoleration.Name:   &fakeFilterPlugin{name: tainttoleration.Name, message: "stable-tainttoleration"},
	}
	// Predicate walks StableFilterOrder / FilterOrder (filled by InitPlugin in production). Mirror that order here.
	pp.StableFilterOrder = []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name}
	pp.FilterOrder = []string{nodeunschedulable.Name, nodeaffinity.Name, nodeports.Name, tainttoleration.Name}

	node := &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: apiv1.NodeStatus{
			Capacity: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("4"),
				apiv1.ResourceMemory: resource.MustParse("8Gi"),
				apiv1.ResourcePods:   resource.MustParse("100"),
			},
			Allocatable: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("4"),
				apiv1.ResourceMemory: resource.MustParse("8Gi"),
				apiv1.ResourcePods:   resource.MustParse("100"),
			},
		},
	}
	k8sNodeInfo := schedframework.NewNodeInfo()
	k8sNodeInfo.SetNode(node)
	pp.Handle = k8s.NewFramework(map[string]k8sframework.NodeInfo{"node-1": k8sNodeInfo})

	task := api.NewTaskInfo(util.BuildPod("ns", "p1", "", apiv1.PodPending, nil, "pg", nil, nil))
	volcanoNode := api.NewNodeInfo(node)

	expected := []string{
		"stable-nodeunschedulable",
		"stable-nodeaffinity",
		"stable-tainttoleration",
		"normal-nodeports",
	}
	for i := 0; i < 20; i++ {
		err := pp.Predicate(task, volcanoNode, schedframework.NewCycleState())
		if err == nil {
			t.Fatalf("expected predicate error, got nil")
		}
		fitErr, ok := err.(*api.FitError)
		if !ok {
			t.Fatalf("expected *api.FitError, got %T", err)
		}
		assert.Equal(t, expected, fitErr.Reasons())
	}
}

func TestPredicateByStablefilterSkipsPluginInSkipSet(t *testing.T) {
	pp := New(nil).(*PredicatesPlugin)
	pp.enabledPredicates = predicateEnable{
		nodeAffinityEnable: true,
	}

	skippedPlugin := &fakeTrackingFilterPlugin{name: nodeaffinity.Name}
	normalPlugin := &fakeTrackingFilterPlugin{name: tainttoleration.Name}

	pp.StableFilterPlugins = map[string]k8sframework.FilterPlugin{
		nodeaffinity.Name:    skippedPlugin,
		tainttoleration.Name: normalPlugin,
	}
	pp.StableFilterOrder = []string{nodeaffinity.Name, tainttoleration.Name}
	pp.FilterPlugins = map[string]k8sframework.FilterPlugin{}
	pp.FilterOrder = []string{}

	node := &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: apiv1.NodeStatus{
			Capacity: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("4"),
				apiv1.ResourceMemory: resource.MustParse("8Gi"),
				apiv1.ResourcePods:   resource.MustParse("100"),
			},
			Allocatable: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("4"),
				apiv1.ResourceMemory: resource.MustParse("8Gi"),
				apiv1.ResourcePods:   resource.MustParse("100"),
			},
		},
	}
	k8sNodeInfo := schedframework.NewNodeInfo()
	k8sNodeInfo.SetNode(node)
	pp.Handle = k8s.NewFramework(map[string]k8sframework.NodeInfo{"node-1": k8sNodeInfo})

	task := api.NewTaskInfo(util.BuildPod("ns", "p1", "", apiv1.PodPending, nil, "pg", nil, nil))
	volcanoNode := api.NewNodeInfo(node)

	// Populate the skip set to simulate nodeaffinity.PreFilter returning Skip.
	state := schedframework.NewCycleState()
	state.SetSkipFilterPlugins(sets.New[string](nodeaffinity.Name))

	err := pp.Predicate(task, volcanoNode, state)
	if err != nil {
		t.Fatalf("expected scheduling success, got: %v", err)
	}
	if skippedPlugin.callCount != 0 {
		t.Fatalf("expected skipped plugin Filter() to not be called, got %d", skippedPlugin.callCount)
	}
	if normalPlugin.callCount != 1 {
		t.Fatalf("expected non-skipped plugin Filter() to be called exactly once, got %d", normalPlugin.callCount)
	}
}

func TestReserveRollbackOrderStable(t *testing.T) {
	calls := make([]string, 0, 8)
	pp := New(nil).(*PredicatesPlugin)
	pp.enabledPredicates = predicateEnable{
		volumeBindingEnable:             true,
		dynamicResourceAllocationEnable: true,
	}
	pp.ReservePlugins = map[string]k8sframework.ReservePlugin{
		volumebinding.Name:    &fakeReservePlugin{name: volumebinding.Name, calls: &calls},
		dynamicresources.Name: &fakeReservePlugin{name: dynamicresources.Name, calls: &calls},
	}
	pp.ReserveOrder = []string{volumebinding.Name, dynamicresources.Name}

	pod := util.BuildPod("ns", "p1", "", apiv1.PodPending, nil, "pg", nil, nil)
	pod.Spec.NodeName = "node-1"
	pod.Spec.Volumes = []apiv1.Volume{
		{
			Name: "pvc-vol",
			VolumeSource: apiv1.VolumeSource{
				PersistentVolumeClaim: &apiv1.PersistentVolumeClaimVolumeSource{ClaimName: "claim-1"},
			},
		},
	}
	task := api.NewTaskInfo(pod)

	event := &framework.Event{Task: task}
	pp.runReservePlugins(&framework.Session{}, event)
	if event.Err != nil {
		t.Fatalf("unexpected reserve error: %v", event.Err)
	}

	bindCtx := &cache.BindContext{
		TaskInfo:   task,
		Extensions: map[string]cache.BindContextExtension{pp.Name(): &BindContextExtension{State: schedframework.NewCycleState()}},
	}
	pp.PreBindRollBack(context.Background(), bindCtx)

	assert.Equal(t, []string{
		"reserve-VolumeBinding",
		"reserve-DynamicResources",
		"unreserve-DynamicResources",
		"unreserve-VolumeBinding",
	}, calls)
}

func TestNodeDeclaredFeatures(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.NodeDeclaredFeatures, true)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, volcanofeatures.UnschedulableJobCache, true)

	plugins := map[string]framework.PluginBuilder{
		PluginName: New,
	}
	trueValue := true
	tiers := []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:             PluginName,
					EnabledPredicate: &trueValue,
				},
			},
		},
	}

	// The pod requires RestartAllContainersOnContainerExits because of its RestartAllContainers rule.
	pod := util.BuildPod("ns1", "p1", "", apiv1.PodPending, api.BuildResourceList("1", "1G"), "pg1", nil, nil)
	pod.Spec.Containers[0].RestartPolicyRules = []apiv1.ContainerRestartRule{{
		Action: apiv1.ContainerRestartRuleActionRestartAllContainers,
		ExitCodes: &apiv1.ContainerRestartRuleOnExitCodes{
			Operator: apiv1.ContainerRestartRuleOnExitCodesOpIn,
			Values:   []int32{42},
		},
	}}
	buildNode := func(name string, declaredFeatures ...string) *apiv1.Node {
		node := util.BuildNode(name, api.BuildResourceList("4", "4G", []api.ScalarResource{{Name: "pods", Value: "10"}}...), nil)
		node.Status.DeclaredFeatures = declaredFeatures
		return node
	}
	incompatibleNode := buildNode("node1")
	compatibleNode := buildNode("node2", restartallcontainers.RestartAllContainersOnContainerExits)

	tests := []struct {
		name          string
		nodes         []*apiv1.Node
		expectBindMap map[string]string
	}{
		{
			name:          "pod is bound to the node declaring the required feature",
			nodes:         []*apiv1.Node{incompatibleNode, compatibleNode},
			expectBindMap: map[string]string{"ns1/p1": "node2"},
		},
		{
			name:          "pod waits when no node declares the required feature",
			nodes:         []*apiv1.Node{incompatibleNode},
			expectBindMap: map[string]string{},
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobCache := unschedulable.NewJobCache(unschedulable.DefaultMaxSkipDuration)
			runCycle := func(nodes []*apiv1.Node, expectBindMap map[string]string) *api.JobInfo {
				test := uthelper.TestCommonStruct{
					Name:           tt.name,
					Plugins:        plugins,
					Pods:           []*apiv1.Pod{pod.DeepCopy()},
					Nodes:          nodes,
					PodGroups:      []*schedulingv1beta1.PodGroup{util.BuildPodGroup("pg1", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue)},
					Queues:         []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
					ExpectBindMap:  expectBindMap,
					ExpectBindsNum: len(expectBindMap),
				}
				ssn := test.RegisterSession(tiers, nil, framework.WithUnschedulableJobCache(jobCache))
				job := ssn.Jobs["ns1/pg1"]
				test.Run([]framework.Action{allocate.New()})
				checkErr := test.CheckAll(i)
				test.Close()
				if checkErr != nil {
					t.Fatal(checkErr)
				}
				return job
			}

			job := runCycle(tt.nodes, tt.expectBindMap)
			if len(tt.expectBindMap) > 0 {
				return
			}

			// An empty bind map doesn't say why the pod stayed pending, so check the recorded rejection.
			if rejections := jobCache.CachedRejections(job); assert.Len(t, rejections, 1) {
				assert.Equal(t, nodedeclaredfeatures.Name, rejections[0].Plugin)
			}

			// Once the node declares the feature, the cached job is woken up and binds in the next cycle.
			updatedNode := incompatibleNode.DeepCopy()
			updatedNode.Status.DeclaredFeatures = []string{restartallcontainers.RestartAllContainersOnContainerExits}
			jobCache.OnEvent(k8sframework.ClusterEvent{Resource: k8sframework.Node, ActionType: k8sframework.UpdateNodeDeclaredFeature}, incompatibleNode, updatedNode)
			runCycle([]*apiv1.Node{updatedNode}, map[string]string{"ns1/p1": "node1"})
		})
	}
}

func TestOnAllocateRestoresEvictedTask(t *testing.T) {
	node := &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: apiv1.NodeStatus{
			Capacity: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("4"),
				apiv1.ResourceMemory: resource.MustParse("8Gi"),
				apiv1.ResourcePods:   resource.MustParse("10"),
			},
			Allocatable: apiv1.ResourceList{
				apiv1.ResourceCPU:    resource.MustParse("4"),
				apiv1.ResourceMemory: resource.MustParse("8Gi"),
				apiv1.ResourcePods:   resource.MustParse("10"),
			},
		},
	}
	// The volume binding reserve plugin reads prefilter state that only exists
	// for tasks filtered in the current cycle, so a victim that is already
	// bound fails to reserve with "not found".
	reserveFailure := k8sframework.NewStatus(k8sframework.Error, "not found")

	tests := []struct {
		name         string
		restore      bool
		reserve      *k8sframework.Status
		wantReserves int
		wantErr      bool
		wantPods     int
	}{
		{
			name:         "a task allocated in this cycle reserves and joins the node info",
			reserve:      k8sframework.NewStatus(k8sframework.Success),
			wantReserves: 1,
			wantPods:     1,
		},
		{
			name:         "a failed reserve keeps the task out of the node info",
			reserve:      reserveFailure,
			wantReserves: 1,
			wantErr:      true,
			wantPods:     0,
		},
		{
			name:     "a restored victim skips reserve and rejoins the node info",
			restore:  true,
			reserve:  reserveFailure,
			wantPods: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := make([]string, 0, 1)
			pp := New(nil).(*PredicatesPlugin)
			pp.ReservePlugins = map[string]k8sframework.ReservePlugin{
				volumebinding.Name: &fakeReservePlugin{name: volumebinding.Name, calls: &calls, status: tt.reserve},
			}
			pp.ReserveOrder = []string{volumebinding.Name}

			nodeInfo := schedframework.NewNodeInfo()
			nodeInfo.SetNode(node)
			pp.Handle = k8s.NewFramework(map[string]k8sframework.NodeInfo{node.Name: nodeInfo})

			ssn := &framework.Session{
				Nodes: map[string]*api.NodeInfo{node.Name: api.NewNodeInfo(node)},
			}
			ssn.PodLister = framework.NewPodLister(ssn)

			pod := util.BuildPod("ns", "victim", node.Name, apiv1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg", nil, nil)
			event := &framework.Event{Task: api.NewTaskInfo(pod), Restore: tt.restore}

			pp.onAllocate(ssn, event)

			if tt.wantErr {
				assert.Error(t, event.Err)
			} else {
				assert.NoError(t, event.Err)
			}
			assert.Len(t, calls, tt.wantReserves)
			info, err := pp.Handle.SnapshotSharedLister().NodeInfos().Get(node.Name)
			assert.NoError(t, err)
			assert.Len(t, info.GetPods(), tt.wantPods)
		})
	}
}

func newGPUSharingPod(name, group, memory string) *apiv1.Pod {
	pod := util.BuildPod("ns1", name, "node1", apiv1.PodRunning, api.BuildResourceList("1", "1Gi"), group, nil, nil)
	pod.Spec.Containers[0].Resources.Limits = apiv1.ResourceList{
		gpushare.VolcanoGPUResource: resource.MustParse(memory),
	}
	pod.Annotations[gpushare.GPUIndex] = "1"
	pod.Annotations[gpushare.PredicateTime] = "1700000000"
	return pod
}

func newGPUSharingNode() *apiv1.Node {
	return util.BuildNode("node1", api.BuildResourceList("8", "8Gi", []api.ScalarResource{
		{Name: "pods", Value: "10"},
		{Name: gpushare.VolcanoGPUResource, Value: "16000"},
		{Name: gpushare.VolcanoGPUNumber, Value: "2"},
	}...), map[string]string{apiv1.LabelHostname: "node1"})
}

// TestDiscardRestoresEvictedTaskDeviceState drives eviction and rollback through a
// scheduler session, so the predicates handler runs in the order the scheduler uses.
// Statement.Evict removes the victim from the predicates node info, and Discard
// unevicts it, which updates the task on the node and then fires the allocate
// handler with Restore set. The victim must come back exactly once, with its
// resource accounting restored and still on the GPU its annotation names.
func TestDiscardRestoresEvictedTaskDeviceState(t *testing.T) {
	origFlags := devices.GetDeviceFlags()
	origRegistered := append([]string(nil), api.RegisteredDevices...)
	flags := origFlags
	flags.GPUSharingEnable = true
	devices.SetDeviceFlags(flags)
	t.Cleanup(func() {
		devices.SetDeviceFlags(origFlags)
		api.RegisteredDevices = origRegistered
	})
	api.RegisterDevice(gpushare.DeviceName)

	node := newGPUSharingNode()
	victim := newGPUSharingPod("victim", "pg1", "4000")

	var pp *PredicatesPlugin
	test := uthelper.TestCommonStruct{
		Name: "discard-restores-victim",
		Plugins: map[string]framework.PluginBuilder{
			PluginName: func(arguments framework.Arguments) framework.Plugin {
				pp = New(arguments).(*PredicatesPlugin)
				return pp
			},
		},
		Pods:  []*apiv1.Pod{victim},
		Nodes: []*apiv1.Node{node},
		PodGroups: []*schedulingv1beta1.PodGroup{
			util.BuildPodGroup("pg1", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning),
		},
		Queues: []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
	}
	enabled := true
	ssn := test.RegisterSession([]conf.Tier{{Plugins: []conf.PluginOption{{Name: PluginName, EnabledPredicate: &enabled}}}}, nil)
	defer test.Close()

	var task *api.TaskInfo
	for _, job := range ssn.Jobs {
		for _, running := range job.TaskStatusIndex[api.Running] {
			if running.Name == "victim" {
				task = running
			}
		}
	}
	if !assert.NotNil(t, task, "the running victim should be in the session") {
		return
	}

	predicatesPodCount := func() int {
		info, err := pp.Handle.SnapshotSharedLister().NodeInfos().Get(node.Name)
		assert.NoError(t, err)
		return len(info.GetPods())
	}
	assert.Equal(t, 1, predicatesPodCount(), "the session starts with the victim in the predicates node info")
	nodeInfo := ssn.Nodes[node.Name]
	gpus, ok := nodeInfo.Others[gpushare.DeviceName].(*gpushare.GPUDevices)
	require.True(t, ok)
	require.Contains(t, gpus.Device[1].PodMap, string(victim.UID))

	stmt := ssn.Statement()
	stmt.Evict(task, "test-reclaim")
	assert.Zero(t, predicatesPodCount(), "eviction removes the victim from the predicates node info")
	assert.NotContains(t, gpus.Device[1].PodMap, string(victim.UID))
	assert.Equal(t, "1", task.PodAnnotations[gpushare.GPUIndex], "eviction keeps scheduler-owned gpu-index annotation")
	assert.Equal(t, "1700000000", task.PodAnnotations[gpushare.PredicateTime], "eviction keeps scheduler-owned predicate-time annotation")

	stmt.Discard()
	assert.Equal(t, 1, predicatesPodCount(), "discard restores exactly one entry for the victim")

	assert.True(t, nodeInfo.Used.Equal(task.Resreq, api.Zero), "used = %s, want %s", nodeInfo.Used, task.Resreq)
	assert.True(t, nodeInfo.Releasing.IsEmpty(), "releasing = %s, want empty", nodeInfo.Releasing)

	holders := make([]int, 0, len(gpus.Device))
	for id, device := range gpus.Device {
		if _, found := device.PodMap[string(victim.UID)]; found {
			holders = append(holders, id)
		}
	}
	assert.Equal(t, []int{1}, holders, "a restored victim keeps the device its annotation names")
	assert.Equal(t, "1", task.Pod.Annotations[gpushare.GPUIndex], "a restored victim is not reassigned to another device")
	assert.Equal(t, "1", task.PodAnnotations[gpushare.GPUIndex], "a restored victim keeps scheduler-owned gpu-index annotation")
	assert.Equal(t, "1700000000", task.PodAnnotations[gpushare.PredicateTime], "a restored victim keeps scheduler-owned predicate-time annotation")
}

func TestSuccessfulEvictionPreservesSharedGPU(t *testing.T) {
	origFlags := devices.GetDeviceFlags()
	origRegistered := api.RegisteredDevices
	t.Cleanup(func() {
		devices.SetDeviceFlags(origFlags)
		api.RegisteredDevices = origRegistered
	})
	devices.SetDeviceFlags(devices.DeviceFlags{GPUSharingEnable: true})
	api.RegisteredDevices = []string{gpushare.DeviceName}

	for _, tc := range []struct {
		name   string
		direct bool
	}{
		{name: "commit statement"},
		{name: "direct eviction", direct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newGPUSharingNode()
			victim := newGPUSharingPod("victim", "pg1", "4000")
			victim.Spec.Affinity = getWorkerAffinity()
			survivor := newGPUSharingPod("survivor", "pg2", "2000")

			evictor := util.NewFakeEvictor(1)
			sc := cache.NewCustomMockSchedulerCache("test-scheduler", nil, evictor, &util.FakeStatusUpdater{}, nil, nil)
			t.Cleanup(func() { cache.ShutdownMockSchedulerCache(sc) })
			require.NoError(t, sc.AddOrUpdateNode(node))
			sc.AddQueueV1beta1(util.BuildQueue("q1", 1, nil))
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg1", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning))
			sc.AddPodGroupV1beta1(util.BuildPodGroup("pg2", "ns1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning))
			sc.AddPod(victim)
			sc.AddPod(survivor)

			pp := New(nil).(*PredicatesPlugin)
			framework.RegisterPluginBuilder(PluginName, func(framework.Arguments) framework.Plugin { return pp })
			t.Cleanup(framework.CleanupPluginBuilders)
			enabled := true
			tiers := []conf.Tier{{Plugins: []conf.PluginOption{{Name: PluginName, EnabledPredicate: &enabled}}}}
			ssn := framework.OpenSession(sc, tiers, nil)
			t.Cleanup(func() { framework.CloseSession(ssn) })
			victimJob, survivorJob := ssn.Jobs["ns1/pg1"], ssn.Jobs["ns1/pg2"]
			require.NotNil(t, victimJob)
			require.NotNil(t, survivorJob)
			task := victimJob.Tasks[api.TaskID(victim.UID)]
			other := survivorJob.Tasks[api.TaskID(survivor.UID)]
			require.NotNil(t, task)
			require.NotNil(t, other)
			require.Contains(t, pp.ReserveOrder, volumebinding.Name)
			var calls []string
			pp.ReservePlugins[volumebinding.Name] = &fakeReservePlugin{name: volumebinding.Name, calls: &calls}

			sessionNode := ssn.Nodes[node.Name]
			cacheNode := func() *api.NodeInfo { return sc.Snapshot().Nodes[node.Name] }
			victimAnnotations := maps.Clone(victim.Annotations)
			survivorAnnotations := maps.Clone(survivor.Annotations)
			survivorLimits := survivor.Spec.Containers[0].Resources.Limits.DeepCopy()
			checkGPU := func(n *api.NodeInfo, victimPresent bool) {
				t.Helper()
				require.NotNil(t, n)
				gpus, ok := n.Others[gpushare.DeviceName].(*gpushare.GPUDevices)
				require.True(t, ok)
				holders := gpus.Device[1].PodMap
				holder := holders[string(survivor.UID)]
				require.NotNil(t, holder)
				assert.Equal(t, survivorLimits, holder.Spec.Containers[0].Resources.Limits)
				assert.Equal(t, survivorAnnotations, holder.Annotations)
				assert.Empty(t, gpus.Device[0].PodMap)
				if victimPresent {
					assert.Len(t, holders, 2)
					assert.Contains(t, holders, string(victim.UID))
				} else {
					assert.Len(t, holders, 1)
					assert.NotContains(t, holders, string(victim.UID))
				}
			}
			checkGPU(sessionNode, true)
			checkGPU(cacheNode(), true)
			used := task.Resreq.Clone().Add(other.Resreq)
			idle := sessionNode.Idle.Clone()
			antiAffinity, err := ssn.KubeSnapshot.NodeInfos().HavePodsWithRequiredAntiAffinityList()
			require.NoError(t, err)
			require.Len(t, antiAffinity, 1)

			if tc.direct {
				require.NoError(t, ssn.Evict(task, "shuffle"))
			} else {
				stmt := ssn.Statement()
				stmt.Evict(task, "preempt")
				checkGPU(sessionNode, false)
				checkGPU(cacheNode(), true)
				assert.Empty(t, evictor.Evicts())
				stmt.Commit()
			}
			select {
			case key := <-evictor.Channel:
				assert.Equal(t, "ns1/victim", key)
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for eviction")
			}
			assert.Equal(t, []string{"ns1/victim"}, evictor.Evicts())
			assert.Equal(t, []string{"unreserve-" + volumebinding.Name}, calls)
			assert.Equal(t, victimAnnotations, task.PodAnnotations)
			assert.Equal(t, survivorAnnotations, other.PodAnnotations)

			// Releasing tasks retain their node resources until deletion, but their GPU share is free.
			for _, n := range []*api.NodeInfo{sessionNode, cacheNode()} {
				checkGPU(n, false)
				require.Contains(t, n.Tasks, api.PodKey(victim))
				require.Contains(t, n.Tasks, api.PodKey(survivor))
				assert.Equal(t, api.Releasing, n.Tasks[api.PodKey(victim)].Status)
				assert.Equal(t, api.Running, n.Tasks[api.PodKey(survivor)].Status)
				assert.True(t, n.Used.Equal(used, api.Zero))
				assert.True(t, n.Releasing.Equal(task.Resreq, api.Zero))
				assert.True(t, n.Idle.Equal(idle, api.Zero))
			}
			info, err := ssn.KubeSnapshot.NodeInfos().Get(node.Name)
			require.NoError(t, err)
			require.Len(t, info.GetPods(), 1)
			assert.Equal(t, survivor.UID, info.GetPods()[0].GetPod().UID)
			antiAffinity, err = ssn.KubeSnapshot.NodeInfos().HavePodsWithRequiredAntiAffinityList()
			require.NoError(t, err)
			assert.Empty(t, antiAffinity)

			// The fake evictor records the request. Deliver the subsequent informer deletion separately.
			sc.DeletePod(victim)
			after := cacheNode()
			checkGPU(after, false)
			assert.NotContains(t, after.Tasks, api.PodKey(victim))
			require.Contains(t, after.Tasks, api.PodKey(survivor))
			assert.Equal(t, api.Running, after.Tasks[api.PodKey(survivor)].Status)
			assert.True(t, after.Releasing.IsEmpty())
			assert.True(t, after.Used.Equal(other.Resreq, api.Zero))
			assert.True(t, after.Idle.Equal(idle.Add(task.Resreq), api.Zero))
		})
	}
}

func TestEvictAndCancelDeviceLifecycle(t *testing.T) {
	origFlags := devices.GetDeviceFlags()
	origRegistered := append([]string(nil), api.RegisteredDevices...)
	t.Cleanup(func() {
		devices.SetDeviceFlags(origFlags)
		api.RegisteredDevices = origRegistered
	})

	newSession := func(t *testing.T, node *apiv1.Node, pods []*apiv1.Pod, pgPhase schedulingv1beta1.PodGroupPhase) (*framework.Session, *uthelper.TestCommonStruct) {
		t.Helper()
		test := &uthelper.TestCommonStruct{
			Name: "device-lifecycle",
			Plugins: map[string]framework.PluginBuilder{
				PluginName: New,
			},
			Pods:  pods,
			Nodes: []*apiv1.Node{node},
			PodGroups: []*schedulingv1beta1.PodGroup{
				util.BuildPodGroup("pg1", "ns1", "q1", 1, nil, pgPhase),
			},
			Queues: []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
		}
		enabled := true
		ssn := test.RegisterSession([]conf.Tier{{Plugins: []conf.PluginOption{{Name: PluginName, EnabledPredicate: &enabled}}}}, nil)
		t.Cleanup(test.Close)
		return ssn, test
	}

	t.Run("vgpu cancelled eviction with allocating bind-phase preserves annotations and accounting", func(t *testing.T) {
		flags := devices.DeviceFlags{VGPUEnable: true}
		devices.SetDeviceFlags(flags)
		api.RegisteredDevices = []string{vgpu.DeviceName}

		node := util.BuildNode("node1", api.BuildResourceList("8", "8Gi", []api.ScalarResource{
			{Name: "pods", Value: "10"},
			{Name: config.VolcanoVGPUNumber, Value: "10"},
			{Name: config.VolcanoVGPUCores, Value: "100"},
			{Name: config.VolcanoVGPUMemory, Value: "8000"},
		}...), map[string]string{})
		node.Annotations = map[string]string{
			config.VolcanoVGPURegister: "GPU-aaaa,10,8000,NVIDIA,true,hami-core:",
		}
		victim := util.BuildPod("ns1", "victim", "node1", apiv1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", nil, nil)
		victim.Spec.Containers[0].Resources.Limits = apiv1.ResourceList{
			apiv1.ResourceName(config.VolcanoVGPUNumber): resource.MustParse("1"),
			apiv1.ResourceName(config.VolcanoVGPUMemory): resource.MustParse("2000"),
			apiv1.ResourceName(config.VolcanoVGPUCores):  resource.MustParse("25"),
		}
		victim.Annotations[vgpu.AssignedNodeAnnotations] = "node1"
		victim.Annotations[vgpu.AssignedIDsAnnotations] = "GPU-aaaa,NVIDIA,2000,25:;"
		victim.Annotations[vgpu.DeviceBindPhase] = "allocating"

		ssn, _ := newSession(t, node, []*apiv1.Pod{victim}, schedulingv1beta1.PodGroupRunning)
		var task *api.TaskInfo
		for _, job := range ssn.Jobs {
			for _, running := range job.TaskStatusIndex[api.Running] {
				task = running
			}
		}
		require.NotNil(t, task)

		vgpuDevs, ok := ssn.Nodes[node.Name].Others[vgpu.DeviceName].(*vgpu.GPUDevices)
		require.True(t, ok)
		dev := vgpuDevs.Device[0]
		require.Equal(t, uint(1), dev.UsedNum)
		require.Equal(t, uint(2000), dev.UsedMem)
		require.Equal(t, uint(25), dev.UsedCore)
		require.Contains(t, dev.PodMap, string(victim.UID))

		stmt := ssn.Statement()
		stmt.Evict(task, "test-evict")
		assert.Equal(t, uint(0), dev.UsedNum)
		assert.Zero(t, dev.UsedMem)
		assert.Zero(t, dev.UsedCore)
		assert.NotContains(t, dev.PodMap, string(victim.UID))
		assert.Equal(t, "node1", task.PodAnnotations[vgpu.AssignedNodeAnnotations])
		assert.Equal(t, "GPU-aaaa,NVIDIA,2000,25:;", task.PodAnnotations[vgpu.AssignedIDsAnnotations])
		assert.Equal(t, "allocating", task.PodAnnotations[vgpu.DeviceBindPhase])

		stmt.Discard()
		assert.Equal(t, uint(1), dev.UsedNum)
		assert.Equal(t, uint(2000), dev.UsedMem)
		assert.Equal(t, uint(25), dev.UsedCore)
		assert.Contains(t, dev.PodMap, string(victim.UID))
		assert.Equal(t, "node1", task.PodAnnotations[vgpu.AssignedNodeAnnotations])
		assert.Equal(t, "GPU-aaaa,NVIDIA,2000,25:;", task.PodAnnotations[vgpu.AssignedIDsAnnotations])
		assert.Equal(t, "allocating", task.PodAnnotations[vgpu.DeviceBindPhase])
	})

	t.Run("mindcluster vnpu cancelled eviction does not double-subtract chip resources", func(t *testing.T) {
		flags := devices.DeviceFlags{AscendMindClusterVNPUEnable: true}
		devices.SetDeviceFlags(flags)
		api.RegisteredDevices = []string{vnpu.DeviceName}

		node := util.BuildNode("node1", api.BuildResourceList("8", "8Gi", []api.ScalarResource{
			{Name: "pods", Value: "10"},
			{Name: vnpu.AscendNPUCore, Value: "8"},
		}...), map[string]string{
			vnpu.Accelerator: "huawei-" + vnpu.Ascend310P,
			vnpu.ServerType:  "Ascend310P-8",
		})
		victim := util.BuildPod("ns1", "victim", "node1", apiv1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg1", map[string]string{
			"ring-controller.atlas": "ascend-310P",
			vnpu.AscendVNPUDVPP:     vnpu.AscendDVPPEnabledOn,
		}, nil)
		victim.Spec.Containers[0].Resources.Requests[vnpu.AscendNPUCore] = resource.MustParse("4")
		victim.Spec.Containers[0].Resources.Limits = apiv1.ResourceList{
			vnpu.AscendNPUCore: resource.MustParse("4"),
		}
		const assignment = "0-" + vnpu.VNPUTempVir04C4cDVPP
		victim.Annotations[vnpu.AscendNPUCore] = assignment
		victim.Annotations[vnpu.PodPredicateTime] = "1700000000"

		ssn, _ := newSession(t, node, []*apiv1.Pod{victim}, schedulingv1beta1.PodGroupRunning)
		var task *api.TaskInfo
		for _, job := range ssn.Jobs {
			for _, running := range job.TaskStatusIndex[api.Running] {
				task = running
			}
		}
		require.NotNil(t, task)

		npuDevs, ok := ssn.Nodes[node.Name].Others[vnpu.DeviceName].(*vnpu.NPUDevices)
		require.True(t, ok)
		// Supply the chip inventory normally reported by the MindCluster device plugin.
		npuDevs.ChipKind = vnpu.Ascend310P
		npuDevs.ServerType = node.Labels[vnpu.ServerType]
		npuDevs.TotalChipNum = 1
		npuDevs.AiCorePerChip = 8
		npuDevs.TotalRes = vnpu.VResource{Aicore: 8, Aicpu: 7, DVPP: vnpu.AscendDVPPEnabledOff}
		chip := vnpu310p.NewVChip(npuDevs, 0, npuDevs.TotalRes)
		npuDevs.Chips[0] = chip
		npuDevs.AddResource(task.Pod)
		used := vnpu.VResource{Aicore: 4, Aicpu: 4, DVPP: vnpu.AscendDVPPEnabledOn}
		free := vnpu.VResource{Aicore: 4, Aicpu: 3, DVPP: vnpu.AscendDVPPEnabledOff}
		require.Equal(t, used, chip.UsedRes)
		require.Equal(t, free, chip.FreeRes)
		require.Equal(t, assignment, npuDevs.PodAllocation[victim.UID])
		require.Contains(t, npuDevs.ConCache[vnpu.VNPUTempVir04C4cDVPP], victim.UID)

		stmt := ssn.Statement()
		stmt.Evict(task, "test-evict")
		assert.Equal(t, vnpu.VResource{DVPP: vnpu.AscendDVPPEnabledOff}, chip.UsedRes)
		assert.Equal(t, vnpu.VResource{Aicore: 8, Aicpu: 7, DVPP: vnpu.AscendDVPPEnabledOn}, chip.FreeRes)
		assert.NotContains(t, npuDevs.PodAllocation, victim.UID)
		assert.NotContains(t, npuDevs.ConCache[vnpu.VNPUTempVir04C4cDVPP], victim.UID)
		assert.Equal(t, assignment, task.PodAnnotations[vnpu.AscendNPUCore])
		assert.Equal(t, "1700000000", task.PodAnnotations[vnpu.PodPredicateTime])

		stmt.Discard()
		assert.Equal(t, used, chip.UsedRes)
		assert.Equal(t, free, chip.FreeRes)
		assert.Equal(t, assignment, npuDevs.PodAllocation[victim.UID])
		assert.Contains(t, npuDevs.ConCache[vnpu.VNPUTempVir04C4cDVPP], victim.UID)
		assert.Equal(t, assignment, task.PodAnnotations[vnpu.AscendNPUCore])
		assert.Equal(t, "1700000000", task.PodAnnotations[vnpu.PodPredicateTime])
	})
}

// TestDRAReservePipelined pipelines two tasks to a node whose two devices are
// being released. Each device must be promised to one of them, so a third
// task must not fit on the node.
func TestDRAReservePipelined(t *testing.T) {
	const driver = "gpu.example.com"
	// podWithClaim builds a pod in namespace c1 which uses one ResourceClaim.
	// A pod with a node name is terminating there.
	podWithClaim := func(name, node, group, claim string) *apiv1.Pod {
		phase := apiv1.PodPending
		if node != "" {
			phase = apiv1.PodRunning
		}
		pod := util.BuildPodWithResourceClaim("c1", name, node, phase, api.BuildResourceList("1", "1G"), group, nil, nil,
			[]apiv1.ResourceClaim{{Name: "gpu", Request: "gpu"}},
			[]apiv1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}})
		if node != "" {
			pod.DeletionTimestamp = ptr.To(metav1.Now())
		}
		return pod
	}
	// claim builds a ResourceClaim for one device. With a device, the claim
	// got it and is reserved for the pod.
	claim := func(name, device, pod string) *resourcev1.ResourceClaim {
		c := util.BuildResourceClaim("c1", name,
			[]resourcev1.DeviceRequest{util.BuildDeviceRequest("gpu", driver, nil, nil, nil)}, nil, nil)
		c.UID = types.UID(name)
		if device != "" {
			c.Status.Allocation = &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
					{Request: "gpu", Driver: driver, Pool: "n1", Device: device},
				}},
			}
			// util.BuildPod derives the pod UID from namespace and name.
			c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{
				{Resource: "pods", Name: pod, UID: types.UID("c1-" + pod)},
			}
		}
		return c
	}
	trueValue := true
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{{
		Name:             PluginName,
		EnabledPredicate: &trueValue,
		Arguments:        framework.Arguments{DynamicResourceAllocationEnable: true},
	}}}}

	tests := []struct {
		name string
		// filterBothFirst filters both tasks before the first one is
		// pipelined, like the allocate action does for a job with nominated
		// nodes. The allocator picked the devices for the second task before
		// the first one got its devices then.
		filterBothFirst bool
	}{
		{
			name: "filter and pipeline one task after the other",
		},
		{
			name:            "filter both tasks before pipelining them",
			filterBothFirst: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := uthelper.TestCommonStruct{
				Name:    tt.name,
				Plugins: map[string]framework.PluginBuilder{PluginName: New},
				Nodes: []*apiv1.Node{
					util.BuildNode("n1", api.BuildResourceList("8", "8G", api.ScalarResource{Name: "pods", Value: "10"}), nil),
				},
				ResourceSlices: []*resourcev1.ResourceSlice{
					util.BuildResourceSlice("slice-n1", driver, "n1", resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: 1},
						[]resourcev1.Device{util.BuildDevice("gpu-1", nil, nil), util.BuildDevice("gpu-2", nil, nil)}),
				},
				DeviceClasses: []*resourcev1.DeviceClass{
					util.BuildDeviceClass(driver, []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == 'gpu.example.com'`}}}, nil),
				},
				ResourceClaims: []*resourcev1.ResourceClaim{
					claim("claim-leaving1", "gpu-1", "leaving1"),
					claim("claim-leaving2", "gpu-2", "leaving2"),
					claim("claim-p1", "", ""),
					claim("claim-p2", "", ""),
					claim("claim-p3", "", ""),
				},
				PodGroups: []*schedulingv1beta1.PodGroup{
					util.BuildPodGroup("pg-leaving", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning),
					util.BuildPodGroup("pg-pending", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue),
				},
				Pods: []*apiv1.Pod{
					podWithClaim("leaving1", "n1", "pg-leaving", "claim-leaving1"),
					podWithClaim("leaving2", "n1", "pg-leaving", "claim-leaving2"),
					podWithClaim("p1", "", "pg-pending", "claim-p1"),
					podWithClaim("p2", "", "pg-pending", "claim-p2"),
					podWithClaim("p3", "", "pg-pending", "claim-p3"),
				},
				Queues: []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			}
			ssn := test.RegisterSession(tiers, nil)
			defer test.Close()

			node := ssn.Nodes["n1"]
			require.NotNil(t, node)
			tasks := map[string]*api.TaskInfo{}
			for _, task := range ssn.Jobs["c1/pg-pending"].Tasks {
				tasks[task.Name] = task
			}
			require.Len(t, tasks, 3)
			filter := func(name string) error {
				require.NoError(t, ssn.PrePredicateFn(tasks[name]))
				return ssn.PredicateFn(tasks[name], node)
			}
			stmt := framework.NewStatement(ssn)
			defer stmt.Discard()

			require.NoError(t, filter("p1"))
			if tt.filterBothFirst {
				require.NoError(t, filter("p2"))
				require.NoError(t, stmt.Pipeline(tasks["p1"], "n1", false))
			} else {
				require.NoError(t, stmt.Pipeline(tasks["p1"], "n1", false))
				require.NoError(t, filter("p2"))
			}
			require.NoError(t, stmt.Pipeline(tasks["p2"], "n1", false))

			assert.Error(t, filter("p3"), "both devices are promised to pipelined tasks")
		})
	}
}
