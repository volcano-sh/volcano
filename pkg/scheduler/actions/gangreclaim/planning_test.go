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

package gangreclaim

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	actionutils "volcano.sh/volcano/pkg/scheduler/actions/utils"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/capacity"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/pdb"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestGangReclaimOrder_RejectedWholeLeavesAllowanceForSafe(t *testing.T) {
	options.Default()
	for _, policy := range []actionutils.VictimOrderPolicy{actionutils.VictimOrderSafeFirst, actionutils.VictimOrderPriorityFirst} {
		for _, allowWhole := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/whole-%t", policy, allowWhole), func(t *testing.T) {
				one := api.BuildResourceList("1", "0")
				fixture := &uthelper.TestCommonStruct{
					Plugins: map[string]framework.PluginBuilder{gang.PluginName: gang.New, capacity.PluginName: capacity.New, pdb.PluginName: pdb.New},
					Nodes:   []*v1.Node{util.BuildNode("n1", api.BuildResourceList("4", "0", api.ScalarResource{Name: "pods", Value: "20"}), nil)},
					Queues: []*v1beta1.Queue{
						util.BuildQueueWithResourcesQuantity("victim", api.BuildResourceList("3", "0"), nil),
						util.BuildQueueWithResourcesQuantity("target", one, nil),
					},
					PodGroups: []*v1beta1.PodGroup{
						util.BuildPodGroup("low", "ns", "victim", 2, nil, v1beta1.PodGroupRunning),
						util.BuildPodGroup("higher", "ns", "victim", 1, nil, v1beta1.PodGroupRunning),
						util.BuildPodGroup("target", "ns", "target", 1, nil, v1beta1.PodGroupInqueue),
					},
				}
				for _, group := range []string{"low", "higher"} {
					for i := 0; i < 2; i++ {
						fixture.Pods = append(fixture.Pods, util.BuildPod("ns", fmt.Sprintf("%s-%d", group, i), "n1", v1.PodRunning, one, group, nil, nil))
					}
				}
				fixture.Pods = append(fixture.Pods, util.BuildPod("ns", "target", "", v1.PodPending, one, "target", nil, nil))
				for _, pod := range fixture.Pods {
					pod.Labels = map[string]string{"protected": fmt.Sprint(pod.Name == "low-0" || pod.Name == "low-1")}
				}
				enabled := true
				ssn := fixture.RegisterSession([]conf.Tier{
					{Plugins: []conf.PluginOption{
						{Name: pdb.PluginName},
						{Name: capacity.PluginName, EnablePreemptive: &enabled, EnabledAllocatable: &enabled},
					}},
					{Plugins: []conf.PluginOption{{Name: gang.PluginName, EnabledJobReady: &enabled, EnabledJobPipelined: &enabled}}},
				}, nil)
				defer fixture.Close()
				target, low, higher := ssn.Jobs["ns/target"], ssn.Jobs["ns/low"], ssn.Jobs["ns/higher"]
				low.Priority, higher.Priority = 1, 2
				ssn.HyperNodes[framework.ClusterTopHyperNode] = &api.HyperNodeInfo{Name: framework.ClusterTopHyperNode}
				ssn.RealNodesList[framework.ClusterTopHyperNode] = []*api.NodeInfo{ssn.Nodes["n1"]}
				action := New()
				action.victimOrderPolicy, action.allowWholeBundle = policy, allowWhole

				// Capacity permits only one victim. PDB vetoes both low-priority
				// members, hiding the allowance spent by capacity in the intersection.
				var raw []*api.TaskInfo
				for _, job := range []*api.JobInfo{low, higher} {
					for _, task := range job.Tasks {
						raw = append(raw, task)
					}
				}
				ctx := &api.EvictionContext{Kind: api.EvictionKindGangReclaim, Job: target, HyperNode: framework.ClusterTopHyperNode}
				before := ssn.UnifiedEvictable(ctx, raw)
				require.Len(t, before, 1)
				require.Equal(t, low.UID, before[0].Job)
				require.NoError(t, ssn.InformerFactory().Policy().V1().PodDisruptionBudgets().Informer().GetStore().Add(&policyv1.PodDisruptionBudget{
					ObjectMeta: metav1.ObjectMeta{Name: "low", Namespace: "ns"},
					Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"protected": "true"}}},
				}))
				require.Len(t, ssn.UnifiedEvictable(ctx, raw), len(raw), "task-level filtering falls back to gang when PDB and capacity disagree")
				stmt := framework.NewStatement(ssn)
				defer stmt.Discard()
				// The victim queue can spare only one CPU: the low-priority
				// two-task Whole must not consume the higher workload's Safe allowance.
				require.NotEmpty(t, action.reclaimJobInDomains(ssn, stmt, ssn.Queues[target.Queue], target))
				assert.Len(t, low.TaskStatusIndex[api.Running], 2)
				assert.Empty(t, low.TaskStatusIndex[api.Releasing])
				assert.Len(t, higher.TaskStatusIndex[api.Releasing], 1)
				assert.True(t, ssn.JobReady(higher))
				assert.Len(t, target.TaskStatusIndex[api.Pipelined], 1)
			})
		}
	}
}

func TestGangReclaimRetryKeepsPDBTier(t *testing.T) {
	for _, tc := range []struct {
		name       string
		zMinimum   int32
		protectAll bool
		want       []api.JobID
	}{
		{"unprotected safe", 1, false, []api.JobID{"ns/z"}},
		{"unprotected whole disabled", 2, false, nil},
		{"PDB denies all candidates and capacity admits Safe bundles", 1, true, []api.JobID{"ns/x", "ns/y", "ns/z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options.Default()
			one := api.BuildResourceList("1", "0")
			fixture := &uthelper.TestCommonStruct{
				Plugins: map[string]framework.PluginBuilder{pdb.PluginName: pdb.New, capacity.PluginName: capacity.New},
				Nodes:   []*v1.Node{util.BuildNode("n1", api.BuildResourceList("6", "0", api.ScalarResource{Name: "pods", Value: "20"}), nil)},
				Queues: []*v1beta1.Queue{
					util.BuildQueueWithResourcesQuantity("victim", one, nil),
					util.BuildQueueWithResourcesQuantity("target", api.BuildResourceList("5", "0"), nil),
				},
			}
			for _, group := range []string{"x", "y", "z"} {
				minMember := int32(1)
				if group == "z" {
					minMember = tc.zMinimum
				}
				fixture.PodGroups = append(fixture.PodGroups, util.BuildPodGroup(group, "ns", "victim", minMember, nil, v1beta1.PodGroupRunning))
				for i := 0; i < 2; i++ {
					pod := util.BuildPod("ns", fmt.Sprintf("%s-%d", group, i), "n1", v1.PodRunning, one, group, nil, nil)
					pod.Labels = map[string]string{"protected": fmt.Sprint(tc.protectAll || group != "z")}
					fixture.Pods = append(fixture.Pods, pod)
				}
			}
			fixture.PodGroups = append(fixture.PodGroups, util.BuildPodGroup("target", "ns", "target", 1, nil, v1beta1.PodGroupInqueue))
			targetPod := util.BuildPod("ns", "target", "", v1.PodPending, one, "target", nil, nil)
			fixture.Pods = append(fixture.Pods, targetPod)
			ssn := fixture.RegisterSession([]conf.Tier{
				{Plugins: []conf.PluginOption{{Name: pdb.PluginName}}},
				{Plugins: []conf.PluginOption{{Name: capacity.PluginName}}},
			}, nil)
			defer fixture.Close()
			require.NoError(t, ssn.InformerFactory().Policy().V1().PodDisruptionBudgets().Informer().GetStore().Add(&policyv1.PodDisruptionBudget{
				ObjectMeta: metav1.ObjectMeta{Name: "protected", Namespace: "ns"},
				Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"protected": "true"}}},
			}))
			ssn.RealNodesList[framework.ClusterTopHyperNode] = []*api.NodeInfo{ssn.Nodes["n1"]}
			target := ssn.Jobs["ns/target"]
			pending := target.Tasks[api.TaskID(targetPod.UID)]
			require.NotNil(t, pending)
			action := New()
			// Present the protected bundles first so that dropping x triggers a retry of y.
			ssn.Jobs["ns/x"].Priority, ssn.Jobs["ns/y"].Priority, ssn.Jobs["ns/z"].Priority = 1, 2, 3
			action.victimOrderPolicy = actionutils.VictimOrderPriorityFirst
			action.allowWholeBundle = false
			bundles := action.selectDomainBundles(ssn, nil, target, []*api.TaskInfo{pending}, pending.Resreq, framework.ClusterTopHyperNode)
			var got []api.JobID
			for b := range bundles {
				got = append(got, b.Job.UID)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestVictimQueueOrderPrecedesBundlePolicy(t *testing.T) {
	options.Default()
	for _, tc := range []struct {
		name                  string
		priorityA             int32
		createdA              int64
		wholeQueue, safeQueue api.QueueID
	}{
		{"lower queue priority first", 1, 2, "b", "a"},
		{"newer queue first on plugin tie", 0, 2, "a", "b"},
		{"greater UID first on timestamp tie", 0, 1, "b", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := util.BuildQueue("a", 1, nil), util.BuildQueue("b", 1, nil)
			a.Spec.Priority = tc.priorityA
			a.CreationTimestamp = metav1.NewTime(time.Unix(tc.createdA, 0))
			b.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			fixture := &uthelper.TestCommonStruct{
				Plugins: map[string]framework.PluginBuilder{capacity.PluginName: capacity.New},
				Queues:  []*v1beta1.Queue{a, b, util.BuildQueue("target", 1, nil)},
			}
			enabled := true
			ssn := fixture.RegisterSession([]conf.Tier{{Plugins: []conf.PluginOption{{Name: capacity.PluginName, EnabledQueueOrder: &enabled}}}}, nil)
			defer fixture.Close()
			require.Contains(t, ssn.Queues, api.QueueID("target"))
			// Both policies would prefer the Safe bundle if queue order were ignored.
			whole := &actionutils.Bundle{Type: actionutils.BundleWhole, Job: &api.JobInfo{UID: "high", Queue: tc.wholeQueue, Priority: 50}}
			safe := &actionutils.Bundle{Type: actionutils.BundleSafe, Job: &api.JobInfo{UID: "low", Queue: tc.safeQueue, Priority: 10}}
			for _, policy := range []actionutils.VictimOrderPolicy{actionutils.VictimOrderSafeFirst, actionutils.VictimOrderPriorityFirst} {
				bundles := []*actionutils.Bundle{safe, whole}
				actionutils.SortBundlesForReclaim(bundles, api.EmptyResource(), policy, queueLessFn(ssn, "target"), ssn.Queues, ssn.JobOrderCompareFn)
				assert.Same(t, whole, bundles[0], string(policy))
			}
		})
	}
}

func BenchmarkFilterVictimBundlesPDB(b *testing.B) {
	options.Default()
	labels := map[string]string{"app": "workers"}
	var bundles []*actionutils.Bundle
	for i := 0; i < 1000; i++ {
		name := fmt.Sprintf("worker-%d", i)
		pod := util.BuildPod("ns", name, "node", v1.PodRunning, api.BuildResourceList("1", "0"), name, labels, nil)
		bundles = append(bundles, &actionutils.Bundle{Type: actionutils.BundleSafe, Tasks: []*api.TaskInfo{api.NewTaskInfo(pod)}})
	}
	for _, tc := range []struct {
		budget, need int
	}{
		{len(bundles), len(bundles)},
		{len(bundles) / 2, 1},
		{len(bundles) / 2, len(bundles)},
	} {
		b.Run(fmt.Sprintf("allowed=%d/need=%d", tc.budget, tc.need), func(b *testing.B) {
			fixture := &uthelper.TestCommonStruct{Plugins: map[string]framework.PluginBuilder{pdb.PluginName: pdb.New}}
			ssn := fixture.RegisterSession([]conf.Tier{{Plugins: []conf.PluginOption{{Name: pdb.PluginName}}}}, nil)
			defer fixture.Close()
			require.NoError(b, ssn.InformerFactory().Policy().V1().PodDisruptionBudgets().Informer().GetStore().Add(&policyv1.PodDisruptionBudget{
				ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: "ns"},
				Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
				Status:     policyv1.PodDisruptionBudgetStatus{DisruptionsAllowed: int32(tc.budget)},
			}))
			ctx := &api.EvictionContext{Kind: api.EvictionKindGangReclaim}
			scanned := 0
			b.ReportAllocs()
			for b.Loop() {
				filter := ssn.VictimBundleFilter(ctx)
				approved := actionutils.FilterVictimBundles(bundles, true, func(tasks []*api.TaskInfo) []*api.TaskInfo {
					scanned += len(tasks)
					return filter(tasks)
				})
				selected := 0
				for range approved {
					selected++
					if selected == tc.need {
						break
					}
				}
				if want := min(tc.need, tc.budget); selected != want {
					b.Fatalf("selected %d tasks, want %d", selected, want)
				}
			}
			b.ReportMetric(float64(scanned)/float64(b.N), "tasks/op")
		})
	}
}
