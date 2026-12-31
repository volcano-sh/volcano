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

package allocate

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"

	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/features"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/util"
)

// Drive informer events explicitly so each scheduling session sees the intended
// ordering of Pod updates, PodGroup policy changes and new capacity.
func TestAllocateAcrossPodGroupPolicyUpdates(t *testing.T) {
	const (
		workerCount = 4
		newRevision = "service-uid.expanded"
	)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.PodGroupPolicySync, true)
	framework.RegisterPluginBuilder(gang.PluginName, gang.New)
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{{
		Name: gang.PluginName, EnabledJobReady: ptr.To(true), EnabledJobPipelined: ptr.To(true),
		EnabledSubJobReady: ptr.To(true), EnabledSubJobPipelined: ptr.To(true),
	}}}}

	sc := cache.NewCustomMockSchedulerCache("volcano", nil, nil, &util.FakeStatusUpdater{}, nil, nil)
	t.Cleanup(func() { cache.ShutdownMockSchedulerCache(sc) })
	sc.BindFlowChannel = make(chan *cache.BindContext, workerCount)
	sc.AddQueueV1beta1(util.BuildQueue("q", 1, nil))
	pg := util.BuildPodGroup("service", "ns", "q", 1, nil, scheduling.PodGroupRunning)
	pg.UID, pg.ResourceVersion = "service-uid", "1"
	pg.Annotations = map[string]string{scheduling.PodGroupPolicyRevisionAnnotationKey: "service-uid.router"}
	sc.AddPodGroupV1beta1(pg)

	// The running router leaves room for only two workers.
	require.NoError(t, sc.AddOrUpdateNode(util.BuildNode("node-a", api.BuildResourceList("3", "4Gi", api.ScalarResource{Name: "pods", Value: "3"}), nil)))
	request := api.BuildResourceList("1", "1Mi")
	router := util.BuildPod("ns", "router", "node-a", v1.PodRunning, request, pg.Name, map[string]string{"role": "router"}, nil)
	sc.AddPod(router)
	workers := make([]*v1.Pod, workerCount)
	for i := range workers {
		name := fmt.Sprintf("worker-%d", i)
		pod := util.BuildPod("ns", name, "", v1.PodPending, request, pg.Name, map[string]string{"role": name}, nil)
		pod.Annotations[scheduling.PodGroupPolicyRequiredRevisionAnnotationKey] = newRevision
		pod.Spec.SchedulingGates = []v1.PodSchedulingGate{{Name: scheduling.PodGroupPolicySyncGateKey}}
		sc.AddPod(pod)
		workers[i] = pod
	}

	checkBinds := func(want int, stage string) {
		t.Helper()
		ssn := framework.OpenSession(sc, tiers, nil)
		defer framework.CloseSession(ssn)
		job := ssn.Jobs["ns/service"]
		require.NotNil(t, job)
		New().Execute(ssn)
		require.Len(t, sc.BindFlowChannel, want, stage)
		require.Contains(t, job.TaskStatusIndex[api.Running], api.TaskID(router.UID), stage)
		require.Len(t, job.TaskStatusIndex[api.Pending], workerCount-want, stage)
	}
	checkBinds(0, "workers arrive before the new policy")

	// A scheduler may observe gate removals before its PodGroup watch catches up.
	for _, pod := range workers {
		released := pod.DeepCopy()
		released.Spec.SchedulingGates = nil
		sc.UpdatePod(pod, released)
	}
	checkBinds(0, "ungated workers still require the new policy")

	expanded := pg.DeepCopy()
	expanded.ResourceVersion = "2"
	expanded.Annotations[scheduling.PodGroupPolicyRevisionAnnotationKey] = newRevision
	expanded.Spec.MinMember = workerCount + 1
	expanded.Spec.SubGroupPolicy = []scheduling.SubGroupPolicySpec{
		util.BuildSubGroupPolicyWithMinSubGroups("roles", []string{"role"}, "", 0, 1, expanded.Spec.MinMember),
	}
	sc.UpdatePodGroupV1beta1(pg, expanded)
	checkBinds(0, "the new gang cannot fit yet")

	require.NoError(t, sc.AddOrUpdateNode(util.BuildNode("node-b", api.BuildResourceList("2", "4Gi", api.ScalarResource{Name: "pods", Value: "2"}), nil)))
	checkBinds(workerCount, "all workers fit under the new policy")
}
