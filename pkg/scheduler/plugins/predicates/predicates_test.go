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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8sframework "k8s.io/kube-scheduler/framework"
	schedframework "k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/interpodaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeports"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeunschedulable"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodevolumelimits"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/podtopologyspread"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/tainttoleration"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumezone"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/actions/backfill"
	"volcano.sh/volcano/pkg/scheduler/actions/preempt"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	vbcap "volcano.sh/volcano/pkg/scheduler/capabilities/volumebinding"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/k8s"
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
	name  string
	calls *[]string
}

func (p *fakeReservePlugin) Name() string {
	return p.name
}

func (p *fakeReservePlugin) Reserve(_ context.Context, _ k8sframework.CycleState, _ *apiv1.Pod, _ string) *k8sframework.Status {
	*p.calls = append(*p.calls, "reserve-"+p.name)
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
			if test.evict {
				// Without Event.Restore (#6205) on release-1.15, unevict reruns reserve plugins
				// for an already-bound victim without PreFilter state. Clear reserve plugins so
				// this test isolates snapshot affinity index updates on evict and restore.
				plugin.ReservePlugins = nil
				plugin.ReserveOrder = nil
			}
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
		name                    string
		enableNodeAffinity      bool
		enableNodePorts         bool
		enableTaintToleration   bool
		enablePodAffinity       bool
		enableNodeVolumeLimits  bool
		enableVolumeZone        bool
		enablePodTopologySpread bool
		enableVolumeBinding     bool
		enableDRA               bool
		expectInFilter          []string
		expectInStableFilter    []string
		expectInPrefilter       []string
		expectInReserve         []string
		expectInPreBind         []string
		expectInScore           []string
		expectNotInFilter       []string
		expectNotInReserve      []string
		expectNotInPreBind      []string
		expectNotInScore        []string
	}{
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
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, nodeports.Name, tainttoleration.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumezone.Name, podtopologyspread.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeaffinity.Name, nodeports.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumezone.Name, podtopologyspread.Name},
			expectInReserve:         []string{},
			expectInPreBind:         []string{},
			expectInScore:           []string{},
			expectNotInFilter:       []string{vbcap.Name, dynamicresources.Name},
			expectNotInReserve:      []string{vbcap.Name, dynamicresources.Name},
			expectNotInPreBind:      []string{vbcap.Name, dynamicresources.Name},
			expectNotInScore:        []string{vbcap.Name},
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
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name, vbcap.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeaffinity.Name, vbcap.Name},
			expectInReserve:         []string{vbcap.Name},
			expectInPreBind:         []string{vbcap.Name},
			expectInScore:           []string{vbcap.Name},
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
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name, dynamicresources.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeaffinity.Name, dynamicresources.Name},
			expectInReserve:         []string{dynamicresources.Name},
			expectInPreBind:         []string{dynamicresources.Name},
			expectInScore:           []string{},
			expectNotInFilter:       []string{vbcap.Name},
			expectNotInReserve:      []string{vbcap.Name},
			expectNotInPreBind:      []string{vbcap.Name},
			expectNotInScore:        []string{dynamicresources.Name, vbcap.Name},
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
			expectInFilter:          []string{nodeunschedulable.Name, nodeaffinity.Name, nodeports.Name, tainttoleration.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumezone.Name, podtopologyspread.Name, vbcap.Name, dynamicresources.Name},
			expectInStableFilter:    []string{nodeunschedulable.Name, nodeaffinity.Name, tainttoleration.Name},
			expectInPrefilter:       []string{nodeaffinity.Name, nodeports.Name, interpodaffinity.Name, nodevolumelimits.CSIName, volumezone.Name, podtopologyspread.Name, vbcap.Name, dynamicresources.Name},
			expectInReserve:         []string{vbcap.Name, dynamicresources.Name},
			expectInPreBind:         []string{vbcap.Name, dynamicresources.Name},
			expectInScore:           []string{vbcap.Name},
			expectNotInScore:        []string{dynamicresources.Name},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset volume binding plugin for test isolation
			ResetVolumeBindingPluginForTest()

			pp := New(nil).(*PredicatesPlugin)
			pp.enabledPredicates.nodeAffinityEnable = tt.enableNodeAffinity
			pp.enabledPredicates.nodePortEnable = tt.enableNodePorts
			pp.enabledPredicates.taintTolerationEnable = tt.enableTaintToleration
			pp.enabledPredicates.podAffinityEnable = tt.enablePodAffinity
			pp.enabledPredicates.nodeVolumeLimitsEnable = tt.enableNodeVolumeLimits
			pp.enabledPredicates.volumeZoneEnable = tt.enableVolumeZone
			pp.enabledPredicates.podTopologySpreadEnable = tt.enablePodTopologySpread
			pp.enabledPredicates.volumeBindingEnable = tt.enableVolumeBinding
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

			// Verify PreFilterPlugins
			for _, pluginName := range tt.expectInPrefilter {
				if _, exists := pp.PreFilterPlugins[pluginName]; !exists {
					t.Errorf("expected %s in PreFilterPlugins, but not found", pluginName)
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
				if weight, exists := pp.ScoreWeights[vbcap.Name]; !exists || weight == 0 {
					t.Errorf("expected VolumeBinding to have non-zero weight in ScoreWeights")
				}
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
		vbcap.Name:            &fakeReservePlugin{name: vbcap.Name, calls: &calls},
		dynamicresources.Name: &fakeReservePlugin{name: dynamicresources.Name, calls: &calls},
	}
	pp.ReserveOrder = []string{vbcap.Name, dynamicresources.Name}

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
