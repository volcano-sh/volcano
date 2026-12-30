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
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	grouptopologyaffinity "volcano.sh/volcano/pkg/scheduler/plugins/group-topology-affinity"
	networktopologyaware "volcano.sh/volcano/pkg/scheduler/plugins/network-topology-aware"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	tasktopology "volcano.sh/volcano/pkg/scheduler/plugins/task-topology"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type subJobCacheTestOptions struct {
	jobMode              schedulingv1beta1.NetworkTopologyMode
	subJobMode           schedulingv1beta1.NetworkTopologyMode
	cpuPerNode           string
	domainCount          int
	groupCount           int
	nodesPerDomain       int
	podsPerGroup         int
	npuPerPod            string
	prefillNPU           string
	overlapDomain        bool
	externalAntiAffinity bool
	enablePredicates     bool
	middleAntiAffinity   bool
	antiAffinity         string
}

func newSubJobCacheTestSession(t *testing.T) (*framework.Session, *api.JobInfo, *Action, *JobWorksheet) {
	return newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{})
}

func TestSubJobPlacementCacheConfigurationIsAllocateScoped(t *testing.T) {
	tests := []struct {
		name           string
		configurations []conf.Configuration
		wantEnabled    bool
	}{
		{name: "default enabled", wantEnabled: true},
		{
			name: "allocate explicitly enables cache",
			configurations: []conf.Configuration{{Name: "allocate", Arguments: map[string]interface{}{
				conf.EnableSubJobPlacementCacheKey: true,
			}}},
			wantEnabled: true,
		},
		{
			name: "allocate disables cache",
			configurations: []conf.Configuration{{Name: "allocate", Arguments: map[string]interface{}{
				conf.EnableSubJobPlacementCacheKey: false,
			}}},
		},
		{
			name: "gang action cannot disable allocate cache",
			configurations: []conf.Configuration{{Name: "gangpreempt", Arguments: map[string]interface{}{
				conf.EnableSubJobPlacementCacheKey: false,
			}}},
			wantEnabled: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			alloc := New()
			require.True(t, alloc.placement.enabled, "New must use the default before parsing")
			alloc.parseArguments(&framework.Session{Configurations: test.configurations})
			require.Equal(t, test.wantEnabled, alloc.placement.enabled)
		})
	}

	alloc := New()
	alloc.parseArguments(&framework.Session{Configurations: tests[2].configurations})
	require.False(t, alloc.placement.enabled)
	alloc.parseArguments(&framework.Session{})
	require.True(t, alloc.placement.enabled, "a reused Action must reset to the default")
}

func TestSubJobPlacementCacheMetricsAreLazyWithDefaultEnabled(t *testing.T) {
	ssn, job, alloc, _ := newSubJobCacheTestSession(t)
	alloc.parseArguments(ssn)
	alloc.placement.startSession()
	require.Nil(t, alloc.placement.metrics, "Sessions without HyperNode trials must not allocate cache metric maps")

	alloc.startPlacementRoot(job, ssn.HyperNodes[framework.ClusterTopHyperNode], alloc.placementCacheJobBypassReason(job))
	require.NotNil(t, alloc.placement.metrics)
	alloc.placement.finishSession()
	require.Nil(t, alloc.placement.metrics)
}

func TestSubJobPlacementCacheSkipsJobsWithoutReusableTopology(t *testing.T) {
	for _, test := range []struct {
		name            string
		removeSubGroups bool
		removeHyperNode bool
	}{
		{name: "no explicit SubGroup", removeSubGroups: true},
		{name: "no real HyperNode", removeHyperNode: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ssn, job, alloc, _ := newSubJobCacheTestSession(t)
			root := ssn.HyperNodes[framework.ClusterTopHyperNode]
			if test.removeSubGroups {
				job.PodGroup.Spec.SubGroupPolicy = nil
				require.False(t, job.ContainsSubJobPolicy())
			}
			if test.removeHyperNode {
				ssn.HyperNodes = map[string]*api.HyperNodeInfo{framework.ClusterTopHyperNode: root}
			}
			alloc.parseArguments(ssn)
			alloc.placement.startSession()
			alloc.startPlacementRoot(job, root, "")
			require.Nil(t, alloc.placement.cache)
			require.Nil(t, alloc.placement.metrics)
			alloc.placement.finishSession()
		})
	}
}

func TestAllocateForJobContinuesAfterSubJobFailure(t *testing.T) {
	tests := []struct {
		name         string
		cleanupFails bool
		minSubJobs   int32
	}{
		{name: "replay failure with remaining gang", minSubJobs: 1},
		{name: "replay failure with full gang", minSubJobs: 2},
		{name: "cleanup failure with remaining gang", cleanupFails: true, minSubJobs: 1},
		{name: "cleanup failure with full gang", cleanupFails: true, minSubJobs: 2},
	}
	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cacheEnabled), func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
						domainCount: 1, groupCount: 2, podsPerGroup: 1,
					})
					job.MinAvailable = test.minSubJobs
					for gid := range job.MinSubJobs {
						job.MinSubJobs[gid] = test.minSubJobs
					}
					worksheet.subJobs = util.NewPriorityQueue(func(left, right interface{}) bool {
						return left.(*api.SubJobInfo).UID < right.(*api.SubJobInfo).UID
					})
					for _, subJob := range job.SubJobs {
						worksheet.subJobs.Push(subJob)
					}
					alloc.placement.enabled = cacheEnabled
					failedAllocations, laterAllocations, cleanupFailures := 0, 0, 0
					ssn.AddEventHandler(&framework.EventHandler{
						AllocateFunc: func(event *framework.Event) {
							if event.Task.Pod.Labels["partition"] == "0" {
								failedAllocations++
								// Each root has one node. The second Allocate is its replay.
								if test.cleanupFails || failedAllocations%2 == 0 {
									event.Err = errors.New("device reserve failed")
								}
							} else {
								laterAllocations++
							}
						},
						DeallocateFunc: func(event *framework.Event) {
							if test.cleanupFails && event.Task.Pod.Labels["partition"] == "0" {
								event.Err = errors.New("device cleanup failed")
								cleanupFailures++
							}
						},
					})

					stmt := alloc.allocateForJob(job, worksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
					require.Positive(t, laterAllocations, "a failed SubJob must not stop the next SubJob")
					if test.cleanupFails {
						require.Positive(t, cleanupFailures)
					} else {
						require.GreaterOrEqual(t, failedAllocations, 2, "the first SubJob must reach replay")
					}
					if test.minSubJobs == 2 {
						require.Nil(t, stmt, "the failed SubJob is required by Gang")
						require.False(t, ssn.JobReady(job))
					} else {
						require.NotNil(t, stmt)
						require.True(t, ssn.JobReady(job))
						require.Len(t, stmt.Operations(), 1)
						require.NoError(t, stmt.DiscardWithError())
					}
					for _, node := range ssn.Nodes {
						require.Empty(t, node.Tasks)
						require.True(t, node.Idle.Equal(node.Allocatable, api.Zero))
					}
				})
			}
		})
	}
}

func TestSubJobPlacementCacheKeepsRootAfterSubJobError(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
		domainCount: 3, groupCount: 3,
	})
	job.MinAvailable = 4
	minResources := api.BuildResourceList("4", "4Mi")
	job.PodGroup.Spec.MinResources = &minResources
	for gid := range job.MinSubJobs {
		job.MinSubJobs[gid] = 2
	}
	worksheet.subJobs = util.NewPriorityQueue(func(left, right interface{}) bool {
		return left.(*api.SubJobInfo).UID < right.(*api.SubJobInfo).UID
	})
	for _, subJob := range job.SubJobs {
		worksheet.subJobs.Push(subJob)
	}
	alloc.placement.enabled = true
	alloc.placement.metrics = newPlacementMetricBuffer()
	var rootCache *subJobPlacementCache
	var class *subJobPlacementClassCache
	var failedDomain string
	laterGroupUsedCache := false
	ssn.AddEventHandler(&framework.EventHandler{
		AllocateFunc: func(event *framework.Event) {
			switch event.Task.Pod.Labels["partition"] {
			case "1":
				rootCache = alloc.placement.cache
				require.NotNil(t, rootCache)
				require.Len(t, rootCache.classes, 1)
				for _, candidate := range rootCache.classes {
					class = candidate
				}
				failedDomain = ssn.HyperNodeIndex().NodeToHyperNode[event.Task.NodeName]
				event.Err = errors.New("device reserve failed")
			case "2":
				if alloc.placement.cache != nil {
					require.Same(t, rootCache, alloc.placement.cache)
					require.Equal(t, placementUnknown, class.gradients[0].entries[failedDomain].status)
					laterGroupUsedCache = true
				}
			}
		},
		DeallocateFunc: func(event *framework.Event) {
			if event.Task.Pod.Labels["partition"] == "1" {
				event.Err = errors.New("device cleanup failed")
			}
		},
	})

	stmt := alloc.allocateForJob(job, worksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
	require.NotNil(t, stmt)
	require.Len(t, stmt.Operations(), 4)
	require.True(t, ssn.JobReady(job))
	require.True(t, laterGroupUsedCache)
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	for _, task := range job.Tasks {
		if task.Pod.Labels["partition"] == "1" {
			require.Equal(t, api.Pending, task.Status)
		}
	}
	require.NoError(t, stmt.DiscardWithError())
}

func TestAllocateForJobContinuesAfterRootDiscardFailure(t *testing.T) {
	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cacheEnabled), func(t *testing.T) {
			ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
				groupCount: 1, podsPerGroup: 1,
			})
			alloc.placement.enabled = cacheEnabled
			allocations := 0
			cleanupFailed := false
			ssn.AddEventHandler(&framework.EventHandler{
				AllocateFunc: func(_ *framework.Event) { allocations++ },
				DeallocateFunc: func(event *framework.Event) {
					// The first Allocate trials the SubJob, the second restores it
					// into the Job's first root. Fail that root's cleanup only.
					if allocations == 2 {
						event.Err = errors.New("root trial cleanup failed")
						cleanupFailed = true
					}
				},
			})

			stmt := alloc.allocateForJob(job, worksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
			require.True(t, cleanupFailed)
			require.Greater(t, allocations, 2, "root cleanup errors must not stop candidate evaluation")
			require.NotNil(t, stmt)
			require.True(t, ssn.JobReady(job))
			require.NoError(t, stmt.DiscardWithError())
		})
	}
}

func TestAllocateContinuesAfterJobFailure(t *testing.T) {
	sc, tiers := newPlacementAllocationCache(t, 2, 0)
	t.Cleanup(func() { cache.ShutdownMockSchedulerCache(sc) })
	sc.BindFlowChannel = make(chan *cache.BindContext, 2)

	failedPG := util.BuildPodGroup("a-failed", "ns", "q", 1, nil, schedulingv1beta1.PodGroupInqueue)
	failedPG.Spec.NetworkTopology = &schedulingv1beta1.NetworkTopologySpec{
		Mode: schedulingv1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(1),
	}
	sc.AddPodGroupV1beta1(failedPG)
	sc.AddPod(util.BuildPod("ns", "failed-task", "", corev1.PodPending,
		api.BuildResourceList("1", "1Mi"), "a-failed", nil, nil))
	sc.AddPodGroupV1beta1(util.BuildPodGroup("b-healthy", "ns", "q", 1, nil, schedulingv1beta1.PodGroupInqueue))
	sc.AddPod(util.BuildPod("ns", "healthy-task", "", corev1.PodPending,
		api.BuildResourceList("1", "1Mi"), "b-healthy", nil, nil))

	ready := &atomic.Bool{}
	ready.Store(true)
	sc.HyperNodesInfo = api.NewHyperNodesInfoWithCache(api.HyperNodeInfoMap{
		"domain-a": newPlacementTestHyperNode("domain-a", 1, ""),
		"domain-b": newPlacementTestHyperNode("domain-b", 1, ""),
	}, map[int]sets.Set[string]{1: sets.New("domain-a", "domain-b")}, map[string]sets.Set[string]{
		"domain-a": sets.New("node-0"), "domain-b": sets.New("node-1"),
	}, ready)
	framework.RegisterPluginBuilder(networktopologyaware.PluginName, networktopologyaware.New)
	tiers[0].Plugins = append(tiers[0].Plugins, conf.PluginOption{
		Name:                     networktopologyaware.PluginName,
		EnabledHyperNodeGradient: ptr.To(true), EnabledHyperNodeOrder: ptr.To(true),
	})
	ssn := framework.OpenSession(sc, tiers, nil)
	defer framework.CloseSession(ssn)
	failedJob := ssn.Jobs["ns/a-failed"]
	healthyJob := ssn.Jobs["ns/b-healthy"]
	require.NotNil(t, failedJob)
	require.NotNil(t, healthyJob)

	alloc := New()
	alloc.session = ssn
	alloc.recorder = NewRecorder()
	alloc.queueNodes = make(map[queueNodeCacheKey][]*api.NodeInfo)
	alloc.placement.startSession()
	defer alloc.placement.finishSession()
	actx := alloc.buildAllocateContext()
	jobs := util.NewPriorityQueue(func(left, right interface{}) bool {
		return left.(*api.JobInfo).UID < right.(*api.JobInfo).UID
	})
	jobs.Push(failedJob)
	jobs.Push(healthyJob)
	actx.jobsByQueueRegular[failedJob.Queue] = jobs
	ssn.AddEventHandler(&framework.EventHandler{AllocateFunc: func(event *framework.Event) {
		if event.Task.Job == failedJob.UID {
			event.Err = errors.New("injected allocation failure")
		}
	}})

	require.True(t, alloc.allocateResourcesForQueues(actx.queuesRegular, actx.jobsByQueueRegular, actx))
	for _, task := range failedJob.Tasks {
		require.Equal(t, api.Pending, task.Status)
	}
	for _, task := range healthyJob.Tasks {
		require.Equal(t, api.Binding, task.Status)
	}
}

func TestSubJobPlacementCacheAllowsAdditionalHyperNodeHooks(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins,
		conf.PluginOption{Name: "additional-hooks", EnabledHyperNodeGradient: ptr.To(true), EnabledHyperNodeOrder: ptr.To(true)},
	)
	ssn.AddHyperNodeGradientForSubJobFn("additional-hooks", func(_ *api.SubJobInfo, _ *api.HyperNodeInfo, _ api.SearchPurpose) api.HyperNodeGradientResult {
		return api.HyperNodeGradientResult{Unconstrained: true}
	})
	ssn.AddHyperNodeOrderFn("additional-hooks", func(_ *api.SubJobInfo, nodes map[string][]*api.NodeInfo) (map[string]float64, error) {
		scores := make(map[string]float64, len(nodes))
		for name := range nodes {
			scores[name] = 1
		}
		return scores, nil
	})
	alloc.placement.enabled = true
	alloc.placement.metrics = newPlacementMetricBuffer()
	stmt := alloc.allocateForJob(job, worksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
	require.NotNil(t, stmt)
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "admit", reason: "root"}])
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	require.NoError(t, stmt.DiscardWithError())
}

func TestSubJobPlacementCacheReusesPipelinedPlacement(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	for _, node := range ssn.RealNodesList[root.Name] {
		// Model resources due to be released by preemption in this Session.
		node.Idle = api.EmptyResource()
		node.Releasing = node.Allocatable.Clone()
	}
	require.Empty(t, alloc.placementCacheJobBypassReason(job))

	alloc.placement.enabled = true
	alloc.placement.metrics = newPlacementMetricBuffer()
	stmt := alloc.allocateForJob(job, worksheet, root)
	require.NotNil(t, stmt)
	require.Len(t, job.TaskStatusIndex[api.Pipelined], 4)
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	for _, node := range ssn.RealNodesList[root.Name] {
		require.Equal(t, float64(2000), node.Pipelined.MilliCPU, "pipeline double-booked or missed %s", node.Name)
		require.Equal(t, float64(0), node.FutureIdle().MilliCPU)
	}
	require.NoError(t, stmt.DiscardWithError())
	for _, node := range ssn.RealNodesList[root.Name] {
		require.True(t, node.Pipelined.IsEmpty(), "pipeline rollback left resources on %s", node.Name)
	}
}

func TestSubJobPlacementCacheWithFragmentedScalarResources(t *testing.T) {
	tests := []struct {
		name           string
		npuPerPod      string
		prefillNPU     string
		nodesPerDomain int
	}{
		{name: "one card with four occupied", npuPerPod: "1", prefillNPU: "4", nodesPerDomain: 2},
		{name: "two cards with four occupied", npuPerPod: "2", prefillNPU: "4", nodesPerDomain: 2},
		{name: "four cards", npuPerPod: "4", nodesPerDomain: 2},
		{name: "eight cards", npuPerPod: "8", nodesPerDomain: 4},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, cacheEnabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("cache=%t", cacheEnabled), func(t *testing.T) {
					ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
						cpuPerNode: "8", domainCount: 2, groupCount: 2,
						nodesPerDomain: test.nodesPerDomain, podsPerGroup: 4,
						npuPerPod: test.npuPerPod, prefillNPU: test.prefillNPU,
					})
					alloc.placement.enabled = cacheEnabled
					alloc.placement.metrics = newPlacementMetricBuffer()
					stmt := alloc.allocateForJob(job, worksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
					require.NotNil(t, stmt)
					require.Len(t, stmt.Operations(), 8)
					if cacheEnabled {
						require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
					}
					for _, node := range ssn.Nodes {
						require.GreaterOrEqual(t, node.Idle.ScalarResources[corev1.ResourceName("example.com/npu")], float64(0), node.Name)
					}
					require.NoError(t, stmt.DiscardWithError())
				})
			}
		})
	}
}

func TestPlacementKeyUsesPlacementInputs(t *testing.T) {
	tests := []struct {
		name     string
		change   func(*api.SubJobInfo)
		wantSame bool
	}{
		{name: "other pod and task differences", wantSame: true, change: func(subJob *api.SubJobInfo) {
			for _, task := range subJob.Tasks {
				task.Pod.Spec.Containers[0].Image = "different-image"
				task.Pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "different-claim"}}}}
				task.Pod.Annotations = map[string]string{"example.com/device-topology": "different"}
				task.TaskRole = "different-role"
				task.Priority++
				break
			}
		}},
		{name: "node selector", change: func(subJob *api.SubJobInfo) {
			for _, task := range subJob.Tasks {
				task.Pod.Spec.NodeSelector = map[string]string{"pool": "training"}
				break
			}
		}},
		{name: "node affinity", change: func(subJob *api.SubJobInfo) {
			for _, task := range subJob.Tasks {
				task.Pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"training"}}}}},
					},
				}}
				break
			}
		}},
		{name: "tolerations", change: func(subJob *api.SubJobInfo) {
			for _, task := range subJob.Tasks {
				task.Pod.Spec.Tolerations = []corev1.Toleration{{Key: "training", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
				break
			}
		}},
		{name: "running request", change: func(subJob *api.SubJobInfo) {
			for _, task := range subJob.Tasks {
				task.Resreq.MilliCPU++
				break
			}
		}},
		{name: "initial request", change: func(subJob *api.SubJobInfo) {
			for _, task := range subJob.Tasks {
				task.InitResreq.MilliCPU++
				break
			}
		}},
		{name: "effective topology", change: func(subJob *api.SubJobInfo) {
			subJob.NetworkTopology.HighestTierAllowed = ptr.To(*subJob.NetworkTopology.HighestTierAllowed + 1)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, job, alloc, worksheet := newSubJobCacheTestSession(t)
			ids := make([]api.SubJobID, 0, len(job.SubJobs))
			for id := range job.SubJobs {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			first, ok := alloc.placementKey(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]])
			require.True(t, ok)
			test.change(job.SubJobs[ids[1]])
			second, ok := alloc.placementKey(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]])
			require.True(t, ok)
			if test.wantSame {
				require.Equal(t, first, second)
			} else {
				require.NotEqual(t, first, second)
			}
		})
	}
}

func TestPlacementKeyIgnoresTolerationOrder(t *testing.T) {
	_, job, alloc, worksheet := newSubJobCacheTestSession(t)
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	firstTolerations := []corev1.Toleration{
		{Key: "pool", Operator: corev1.TolerationOpEqual, Value: "training", Effect: corev1.TaintEffectNoSchedule},
		{Key: "maintenance", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
	}
	for _, task := range job.SubJobs[ids[0]].Tasks {
		task.Pod.Spec.Tolerations = append([]corev1.Toleration(nil), firstTolerations...)
	}
	for _, task := range job.SubJobs[ids[1]].Tasks {
		task.Pod.Spec.Tolerations = []corev1.Toleration{firstTolerations[1], firstTolerations[0]}
	}
	first, ok := alloc.placementKey(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]])
	require.True(t, ok)
	second, ok := alloc.placementKey(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]])
	require.True(t, ok)
	require.Equal(t, first, second)
}

func TestPlacementKeyNormalizesNodeAffinityOrder(t *testing.T) {
	base := &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"training", "inference"}},
					{Key: "zone", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"west", "east"}},
				},
				MatchFields: []corev1.NodeSelectorRequirement{
					{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-1", "node-0"}},
					{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"node-9"}},
				},
			},
			{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "accelerator", Operator: corev1.NodeSelectorOpExists}}},
		}},
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
			{Weight: 10, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "rack", Operator: corev1.NodeSelectorOpIn, Values: []string{"b", "a"}},
				{Key: "arch", Operator: corev1.NodeSelectorOpExists},
			}}},
			{Weight: 5, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "disk", Operator: corev1.NodeSelectorOpIn, Values: []string{"nvme"}},
			}}},
		},
	}
	tests := []struct {
		name     string
		change   func(*corev1.NodeAffinity)
		wantSame bool
	}{
		{name: "required term order", wantSame: true, change: func(a *corev1.NodeAffinity) {
			terms := a.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			terms[0], terms[1] = terms[1], terms[0]
		}},
		{name: "match expression order", wantSame: true, change: func(a *corev1.NodeAffinity) {
			expressions := a.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions
			expressions[0], expressions[1] = expressions[1], expressions[0]
		}},
		{name: "match field order", wantSame: true, change: func(a *corev1.NodeAffinity) {
			fields := a.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields
			fields[0], fields[1] = fields[1], fields[0]
		}},
		{name: "set value order", wantSame: true, change: func(a *corev1.NodeAffinity) {
			values := a.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Values
			values[0], values[1] = values[1], values[0]
		}},
		{name: "preferred term order", wantSame: true, change: func(a *corev1.NodeAffinity) {
			terms := a.PreferredDuringSchedulingIgnoredDuringExecution
			terms[0], terms[1] = terms[1], terms[0]
		}},
		{name: "preferred expression order", wantSame: true, change: func(a *corev1.NodeAffinity) {
			expressions := a.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions
			expressions[0], expressions[1] = expressions[1], expressions[0]
		}},
		{name: "different required value", change: func(a *corev1.NodeAffinity) {
			a.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Values[0] = "different"
		}},
		{name: "different preferred weight", change: func(a *corev1.NodeAffinity) {
			a.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight++
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, job, alloc, worksheet := newSubJobCacheTestSession(t)
			ids := make([]api.SubJobID, 0, len(job.SubJobs))
			for id := range job.SubJobs {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			secondAffinity := base.DeepCopy()
			test.change(secondAffinity)
			secondBeforeKey := secondAffinity.DeepCopy()
			for _, task := range job.SubJobs[ids[0]].Tasks {
				task.Pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: base.DeepCopy()}
			}
			for _, task := range job.SubJobs[ids[1]].Tasks {
				task.Pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: secondAffinity.DeepCopy()}
			}
			first, ok := alloc.placementKey(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]])
			require.True(t, ok)
			second, ok := alloc.placementKey(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]])
			require.True(t, ok)
			if test.wantSame {
				require.Equal(t, first, second)
			} else {
				require.NotEqual(t, first, second)
			}
			for _, task := range job.SubJobs[ids[0]].Tasks {
				require.Equal(t, base, task.Pod.Spec.Affinity.NodeAffinity, "key generation must not reorder the Pod")
			}
			for _, task := range job.SubJobs[ids[1]].Tasks {
				require.Equal(t, secondBeforeKey, task.Pod.Spec.Affinity.NodeAffinity, "key generation must not reorder the Pod")
			}
		})
	}
}

func newSubJobCacheTestSessionWithOptions(t *testing.T, options subJobCacheTestOptions) (*framework.Session, *api.JobInfo, *Action, *JobWorksheet) {
	t.Helper()
	if options.jobMode == "" {
		options.jobMode = schedulingv1beta1.HardNetworkTopologyMode
	}
	if options.subJobMode == "" {
		options.subJobMode = schedulingv1beta1.HardNetworkTopologyMode
	}
	if options.cpuPerNode == "" {
		options.cpuPerNode = "2"
	}
	if options.domainCount == 0 {
		options.domainCount = 2
	}
	if options.groupCount == 0 {
		options.groupCount = 2
	}
	if options.nodesPerDomain == 0 {
		options.nodesPerDomain = 1
	}
	if options.podsPerGroup == 0 {
		options.podsPerGroup = 2
	}
	sc, tiers := newPlacementAllocationCache(t, options.domainCount, 0)
	t.Cleanup(func() { cache.ShutdownMockSchedulerCache(sc) })
	for i := 0; i < options.domainCount*options.nodesPerDomain; i++ {
		resources := []api.ScalarResource{{Name: "pods", Value: "20"}}
		if options.npuPerPod != "" {
			resources = append(resources, api.ScalarResource{Name: "example.com/npu", Value: "8"})
		}
		var labels map[string]string
		if options.externalAntiAffinity || options.enablePredicates {
			labels = map[string]string{corev1.LabelHostname: fmt.Sprintf("node-%d", i)}
		}
		node := util.BuildNode(fmt.Sprintf("node-%d", i), api.BuildResourceList(options.cpuPerNode, "4Gi", resources...), labels)
		require.NoError(t, sc.AddOrUpdateNode(node))
	}
	if options.prefillNPU != "" {
		sc.AddPodGroupV1beta1(util.BuildPodGroup("incumbent", "ns", "q", int32(options.domainCount*options.nodesPerDomain), nil, schedulingv1beta1.PodGroupRunning))
		for i := 0; i < options.domainCount*options.nodesPerDomain; i++ {
			sc.AddPod(util.BuildPod("ns", fmt.Sprintf("incumbent-%d", i), fmt.Sprintf("node-%d", i), corev1.PodRunning,
				api.BuildResourceList("1", "1Mi", api.ScalarResource{Name: "example.com/npu", Value: options.prefillNPU}), "incumbent", nil, nil))
		}
	}
	if options.externalAntiAffinity {
		sc.AddPodGroupV1beta1(util.BuildPodGroup("external", "ns", "q", 1, nil, schedulingv1beta1.PodGroupRunning))
		external := util.BuildPod("ns", "external", "node-0", corev1.PodRunning,
			api.BuildResourceList("0", "1Mi"), "external", nil, nil)
		external.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"partition": "1"}},
				TopologyKey:   corev1.LabelHostname,
			}},
		}}
		sc.AddPod(external)
	}
	if options.externalAntiAffinity || options.enablePredicates {
		framework.RegisterPluginBuilder(predicates.PluginName, predicates.New)
		tiers[0].Plugins = append(tiers[0].Plugins, conf.PluginOption{
			Name: predicates.PluginName, EnabledPredicate: ptr.To(true),
		})
	}
	pg := util.BuildPodGroup("peer", "ns", "q", int32(options.podsPerGroup*options.groupCount), nil, schedulingv1beta1.PodGroupInqueue)
	pg.Spec.NetworkTopology = &schedulingv1beta1.NetworkTopologySpec{
		Mode: options.jobMode, HighestTierAllowed: ptr.To(2),
	}
	pg.Spec.SubGroupPolicy = []schedulingv1beta1.SubGroupPolicySpec{{
		Name: "workers", MatchLabelKeys: []string{"partition"}, SubGroupSize: ptr.To(int32(options.podsPerGroup)),
		MinSubGroups: ptr.To(int32(options.groupCount)), NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{
			Mode: options.subJobMode, HighestTierAllowed: ptr.To(1),
		},
	}}
	if options.antiAffinity != "" {
		selected := util.BuildPodGroup("selected", "ns", "q", 1, nil, schedulingv1beta1.PodGroupRunning)
		selected.Labels = map[string]string{"app": "selected"}
		sc.AddPodGroupV1beta1(selected)
		sc.AddPod(util.BuildPod("ns", "selected", "node-0", corev1.PodRunning,
			api.BuildResourceList("1", "1Mi"), "selected", nil, nil))
		term := schedulingv1beta1.PodGroupAffinityTerm{
			TopologyTier:     ptr.To(int32(1)),
			PodGroupSelector: &metav1.LabelSelector{MatchLabels: selected.Labels},
			Weight:           100,
		}
		antiAffinity := &schedulingv1beta1.PodGroupAntiAffinity{}
		switch options.antiAffinity {
		case "required":
			antiAffinity.Required = []schedulingv1beta1.PodGroupAffinityTerm{term}
		case "preferred":
			antiAffinity.Preferred = []schedulingv1beta1.PodGroupAffinityTerm{term}
		default:
			t.Fatalf("unknown anti-affinity mode %q", options.antiAffinity)
		}
		pg.Spec.TopologyAffinity = &schedulingv1beta1.TopologyAffinitySpec{PodGroupAntiAffinity: antiAffinity}
		framework.RegisterPluginBuilder(grouptopologyaffinity.PluginName, grouptopologyaffinity.New)
		tiers[0].Plugins = append(tiers[0].Plugins, conf.PluginOption{
			Name:                     grouptopologyaffinity.PluginName,
			EnabledHyperNodeGradient: ptr.To(true), EnabledHyperNodeOrder: ptr.To(true),
		})
	}
	sc.AddPodGroupV1beta1(pg)
	for i := 0; i < options.podsPerGroup*options.groupCount; i++ {
		resources := []api.ScalarResource{}
		if options.npuPerPod != "" {
			resources = append(resources, api.ScalarResource{Name: "example.com/npu", Value: options.npuPerPod})
		}
		pod := util.BuildPod("ns", fmt.Sprintf("worker-%d", i), "", corev1.PodPending,
			api.BuildResourceList("1", "1Mi", resources...), "peer",
			map[string]string{"partition": fmt.Sprintf("%d", i/options.podsPerGroup), "volcano.sh/task-index": fmt.Sprintf("%d", i)}, nil)
		if options.middleAntiAffinity && i/options.podsPerGroup == 1 {
			pod.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"partition": "2"}},
					TopologyKey:   corev1.LabelHostname,
				}},
			}}
		}
		pod.Annotations["volcano.sh/task-index"] = fmt.Sprintf("%d", i)
		sc.AddPod(pod)
	}
	ready := &atomic.Bool{}
	ready.Store(true)
	hyperNodes := make(api.HyperNodeInfoMap)
	domainsAtTier := sets.New[string]()
	members := make(map[string]sets.Set[string])
	for i := 0; i < options.domainCount; i++ {
		name := fmt.Sprintf("domain-%c", 'a'+i)
		hyperNodes[name] = newPlacementTestHyperNode(name, 1, "")
		domainsAtTier.Insert(name)
		members[name] = sets.New[string]()
		for nodeIndex := i * options.nodesPerDomain; nodeIndex < (i+1)*options.nodesPerDomain; nodeIndex++ {
			members[name].Insert(fmt.Sprintf("node-%d", nodeIndex))
		}
	}
	if options.overlapDomain {
		hyperNodes["overlap"] = newPlacementTestHyperNode("overlap", 1, "")
		domainsAtTier.Insert("overlap")
		members["overlap"] = sets.New("node-0")
	}
	sc.HyperNodesInfo = api.NewHyperNodesInfoWithCache(hyperNodes,
		map[int]sets.Set[string]{1: domainsAtTier}, members, ready)
	framework.RegisterPluginBuilder(networktopologyaware.PluginName, networktopologyaware.New)
	tiers[0].Plugins = append(tiers[0].Plugins, conf.PluginOption{
		Name:                     networktopologyaware.PluginName,
		EnabledHyperNodeGradient: ptr.To(true), EnabledHyperNodeOrder: ptr.To(true),
	})
	ssn := framework.OpenSession(sc, tiers, nil)
	t.Cleanup(func() { framework.CloseSession(ssn) })
	job := ssn.Jobs["ns/peer"]
	require.NotNil(t, job)
	require.Len(t, job.SubJobs, options.groupCount)
	alloc := &Action{session: ssn, recorder: NewRecorder(), queueNodes: make(map[queueNodeCacheKey][]*api.NodeInfo)}
	worksheet := alloc.organizeJobWorksheet(job)
	require.Len(t, worksheet.subJobWorksheets, options.groupCount)
	return ssn, job, alloc, worksheet
}

func TestSubJobPlacementCacheReusesOtherGroupWithoutGradientSearch(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	require.NotNil(t, root)
	require.Empty(t, alloc.placementCacheJobBypassReason(job))
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	firstWorksheet, secondWorksheet := worksheet.subJobWorksheets[ids[0]], worksheet.subJobWorksheets[ids[1]]
	for _, task := range second.Tasks {
		task.Pod.Spec.Containers[0].Image = "different-image"
		break
	}
	firstKey, ok := alloc.placementKey(first, firstWorksheet)
	require.True(t, ok)
	secondKey, ok := alloc.placementKey(second, secondWorksheet)
	require.True(t, ok)
	require.Equal(t, firstKey, secondKey, "partition and task-index labels must not split a class")

	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	firstStmt, _, err := alloc.allocateForSubJob(first, firstWorksheet, root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	require.Len(t, placementCache.classes, 1)
	placementCache.markDirty(ssn, firstStmt)

	// A cache hit must use the recorded gradient, while still trying the current
	// Pod on its selected node. Replacing the callback exposes an accidental rebuild.
	ssn.AddHyperNodeGradientForSubJobFn(networktopologyaware.PluginName, func(_ *api.SubJobInfo, _ *api.HyperNodeInfo, _ api.SearchPurpose) api.HyperNodeGradientResult {
		t.Fatal("cache hit rebuilt the SubJob gradient")
		return api.HyperNodeGradientResult{}
	})
	secondStmt, _, err := alloc.allocateForSubJob(second, secondWorksheet, root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt)
	require.NotEqual(t, first.AllocatedHyperNode, second.AllocatedHyperNode)
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheStopsAfterFirstSuccessfulUnknown(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	alloc.placement.metrics = newPlacementMetricBuffer()
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	placementBefore := captureHyperNodePlacement(job, first)
	firstStmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)
	require.NoError(t, firstStmt.DiscardWithError())
	restoreHyperNodePlacement(job, first, placementBefore)

	// Make both equal-score domains Unknown. Both can fit this group; the
	// cache should keep the first successful Statement instead of trying both.
	for _, class := range placementCache.classes {
		for _, gradient := range class.gradients {
			for name, entry := range gradient.entries {
				if entry.status == placementReusableFit {
					gradient.removeScore(name, entry.baseScore)
					entry.status = placementUnknown
					gradient.insertScore(name, entry.baseScore)
				}
			}
		}
	}
	secondStmt, _, err := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt)
	require.Equal(t, 1, alloc.placement.metrics.domainWork[placementDomainWorkMetric{operation: "domain_trial", path: "cache"}])
	require.NoError(t, secondStmt.DiscardWithError())
}

func TestSubJobPlacementCacheReevaluatesNodeOrderOnHit(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
		cpuPerNode: "8", nodesPerDomain: 2,
	})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-nodeorder", EnabledNodeOrder: ptr.To(true),
	})
	var scoreCalls atomic.Int64
	ssn.AddNodeOrderFn("cache-test-nodeorder", func(_ *api.TaskInfo, node *api.NodeInfo) (float64, error) {
		scoreCalls.Add(1)
		return node.Idle.MilliCPU, nil
	})
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	alloc.placement.cache = newSubJobPlacementCache(root.Name)
	firstStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	alloc.placement.cache.markDirty(ssn, firstStmt)
	callsAfterFirst := scoreCalls.Load()

	secondStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt)
	require.Greater(t, scoreCalls.Load(), callsAfterFirst, "the current Pods must be scored on a cache hit")
	require.Len(t, secondStmt.Operations(), 2)
	placedNodes := sets.New[string]()
	for _, task := range job.SubJobs[ids[1]].Tasks {
		placedNodes.Insert(task.NodeName)
	}
	require.Len(t, placedNodes, 2, "the current idle-node scores should spread the two Pods")
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheMatchesOriginalScoreAndTopology(t *testing.T) {
	tests := []struct {
		name          string
		options       subJobCacheTestOptions
		reuseDirtyFit bool
	}{
		{name: "hard job and subgroup"},
		{name: "higher-score changed domain", options: subJobCacheTestOptions{cpuPerNode: "4"}, reuseDirtyFit: true},
		{name: "soft job", options: subJobCacheTestOptions{jobMode: schedulingv1beta1.SoftNetworkTopologyMode}},
		{name: "soft subgroup", options: subJobCacheTestOptions{subJobMode: schedulingv1beta1.SoftNetworkTopologyMode}},
		{name: "soft job and subgroup", options: subJobCacheTestOptions{jobMode: schedulingv1beta1.SoftNetworkTopologyMode, subJobMode: schedulingv1beta1.SoftNetworkTopologyMode}},
		{name: "required PodGroup anti-affinity", options: subJobCacheTestOptions{cpuPerNode: "4", antiAffinity: "required"}},
		{name: "preferred PodGroup anti-affinity", options: subJobCacheTestOptions{cpuPerNode: "4", antiAffinity: "preferred"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, test.options)
			root := ssn.HyperNodes[framework.ClusterTopHyperNode]
			require.Empty(t, alloc.placementCacheJobBypassReason(job))
			ids := make([]api.SubJobID, 0, len(job.SubJobs))
			for id := range job.SubJobs {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
			firstHard, _ := first.IsHardTopologyMode()
			secondHard, _ := second.IsHardTopologyMode()
			require.True(t, firstHard, "Session must convert Soft topology before cache admission")
			require.True(t, secondHard, "Session must convert Soft topology before cache admission")

			alloc.placement.metrics = newPlacementMetricBuffer()
			placementCache := newSubJobPlacementCache(root.Name)
			alloc.placement.cache = placementCache
			firstStmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
			require.NoError(t, err)
			require.NotNil(t, firstStmt)
			require.Len(t, placementCache.classes, 1)
			placementCache.markDirty(ssn, firstStmt)

			placementBefore := captureHyperNodePlacement(job, second)
			idleBefore := make(map[string]*api.Resource, len(ssn.Nodes))
			for name, node := range ssn.Nodes {
				idleBefore[name] = node.Idle.Clone()
			}
			cachedStmt, cachedScore, err := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]].Clone(), root, "")
			require.NoError(t, err)
			require.NotNil(t, cachedStmt)
			require.Len(t, cachedStmt.Operations(), 2)
			require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
			cachedDomain := second.AllocatedHyperNode
			require.NotEmpty(t, cachedDomain)
			if test.reuseDirtyFit {
				require.Equal(t, first.AllocatedHyperNode, cachedDomain,
					"a changed domain with a strictly higher score must be tried before an untouched historical fit")
			}
			require.NoError(t, cachedStmt.DiscardWithError())
			restoreHyperNodePlacement(job, second, placementBefore)
			for name, node := range ssn.Nodes {
				require.True(t, idleBefore[name].Equal(node.Idle, api.Zero), "cache trial left resource changes on %s", name)
			}

			originalStmt, originalScore, err := alloc.allocateForSubJobOriginal(second, worksheet.subJobWorksheets[ids[1]].Clone(), root, "")
			require.NoError(t, err)
			require.NotNil(t, originalStmt)
			require.Equal(t, originalScore, cachedScore, "cached score must match a complete original search")
			if test.options.antiAffinity != "" {
				require.Equal(t, second.AllocatedHyperNode, cachedDomain)
				require.Equal(t, "domain-b", cachedDomain, "PodGroup anti-affinity must avoid the occupied domain")
			}
			require.NoError(t, originalStmt.DiscardWithError())
			require.NoError(t, firstStmt.DiscardWithError())
		})
	}
}

func TestSubJobPlacementCacheBypassesExplicitSpreadSubJob(t *testing.T) {
	_, job, alloc, _ := newSubJobCacheTestSession(t)
	require.Empty(t, alloc.placementCacheJobBypassReason(job))
	for _, task := range job.Tasks {
		task.Pod.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
			MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.ScheduleAnyway,
		}}
		for _, subJob := range job.SubJobs {
			if _, found := subJob.Tasks[task.UID]; found {
				require.Equal(t, "topology_spread", placementCacheSubJobPolicyReason(subJob))
			}
		}
		break
	}
	require.Empty(t, alloc.placementCacheJobBypassReason(job))
}

func TestSubJobPlacementCacheBypassesOnlyPolicySubJob(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		change func(*corev1.Pod)
	}{
		{"pod affinity", "pod_affinity", func(pod *corev1.Pod) {
			pod.Spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 1, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: corev1.LabelHostname},
				}},
			}}
		}},
		{"pod anti-affinity", "pod_anti_affinity", func(pod *corev1.Pod) {
			pod.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 1, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: corev1.LabelHostname},
				}},
			}}
		}},
		{"topology spread", "topology_spread", func(pod *corev1.Pod) {
			pod.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
				MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.ScheduleAnyway,
			}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
				cpuPerNode: "4", domainCount: 3, groupCount: 3,
			})
			root := ssn.HyperNodes[framework.ClusterTopHyperNode]
			ids := make([]api.SubJobID, 0, len(job.SubJobs))
			for id := range job.SubJobs {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			for _, task := range job.SubJobs[ids[1]].Tasks {
				test.change(task.Pod)
				break
			}
			require.Empty(t, alloc.placementCacheJobBypassReason(job))
			require.Equal(t, test.reason, placementCacheSubJobPolicyReason(job.SubJobs[ids[1]]))
			require.Empty(t, placementCacheSubJobPolicyReason(job.SubJobs[ids[0]]))
			require.Empty(t, placementCacheSubJobPolicyReason(job.SubJobs[ids[2]]))

			alloc.placement.metrics = newPlacementMetricBuffer()
			alloc.placement.cache = newSubJobPlacementCache(root.Name)
			firstStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]], root, "")
			require.NoError(t, err)
			require.NotNil(t, firstStmt)
			require.Len(t, alloc.placement.cache.classes, 1)
			alloc.placement.cache.markDirty(ssn, firstStmt)

			bypassStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]], root, "")
			require.NoError(t, err)
			require.NotNil(t, bypassStmt)
			require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "bypass", reason: test.reason}])
			require.Empty(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
			require.Len(t, alloc.placement.cache.classes, 1, "the bypassed SubJob must not build a class")
			alloc.placement.cache.markDirty(ssn, bypassStmt)
			for _, class := range alloc.placement.cache.classes {
				require.NotEmpty(t, class.dirty, "the bypassed placement must invalidate touched domains")
			}

			lastStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[2]], worksheet.subJobWorksheets[ids[2]], root, "")
			require.NoError(t, err)
			require.NotNil(t, lastStmt)
			require.Len(t, alloc.placement.cache.classes, 1)
			require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
			require.NoError(t, lastStmt.DiscardWithError())
			require.NoError(t, bypassStmt.DiscardWithError())
			require.NoError(t, firstStmt.DiscardWithError())
		})
	}
}

func TestSubJobPlacementCacheRechecksReverseAntiAffinityAfterBypass(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
		cpuPerNode: "8", domainCount: 3, groupCount: 3, enablePredicates: true, middleAntiAffinity: true,
	})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	require.Empty(t, alloc.placementCacheJobBypassReason(job))
	alloc.placement.cache = newSubJobPlacementCache(root.Name)
	alloc.placement.metrics = newPlacementMetricBuffer()
	firstStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	alloc.placement.cache.markDirty(ssn, firstStmt)
	bypassStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, bypassStmt)
	require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "bypass", reason: "pod_anti_affinity"}])
	alloc.placement.cache.markDirty(ssn, bypassStmt)
	bypassNode := ""
	for _, task := range job.SubJobs[ids[1]].Tasks {
		bypassNode = task.NodeName
		break
	}
	require.NotEmpty(t, bypassNode)
	for _, task := range job.SubJobs[ids[2]].Tasks {
		require.NoError(t, ssn.PrePredicateFn(task))
		require.Error(t, ssn.PredicateForAllocateAction(task, ssn.Nodes[bypassNode]))
	}
	lastStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[2]], worksheet.subJobWorksheets[ids[2]], root, "")
	require.NoError(t, err)
	require.NotNil(t, lastStmt)
	for _, task := range job.SubJobs[ids[2]].Tasks {
		require.NotEqual(t, bypassNode, task.NodeName)
	}
	require.Len(t, alloc.placement.cache.classes, 1)
	require.NoError(t, lastStmt.DiscardWithError())
	require.NoError(t, bypassStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheJobBypassReasons(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		change func(*framework.Session, *api.JobInfo)
	}{
		{"resource claim", "resource_claim", func(_ *framework.Session, job *api.JobInfo) {
			for _, task := range job.Tasks {
				task.Pod.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "device"}}
				break
			}
		}},
		{"queue nodegroup limit", "queue_nodegroup_limit", func(ssn *framework.Session, job *api.JobInfo) {
			if ssn.Queues[job.Queue].Queue.Annotations == nil {
				ssn.Queues[job.Queue].Queue.Annotations = make(map[string]string)
			}
			ssn.Queues[job.Queue].Queue.Annotations[schedulingv1beta1.NodeGroupResourceLimitsAnnotationKey] = `{"group-a":{"cpu":"2"}}`
		}},
		{"task topology affinity", "task_topology_affinity", func(_ *framework.Session, job *api.JobInfo) {
			if job.PodGroup.Annotations == nil {
				job.PodGroup.Annotations = make(map[string]string)
			}
			job.PodGroup.Annotations[tasktopology.JobAffinityAnnotations] = "worker,worker"
		}},
		{"task topology anti-affinity", "task_topology_anti_affinity", func(_ *framework.Session, job *api.JobInfo) {
			job.PodGroup.Annotations[tasktopology.JobAntiAffinityAnnotations] = "worker,worker"
		}},
		{"task topology order", "task_topology_order", func(_ *framework.Session, job *api.JobInfo) {
			job.PodGroup.Annotations[tasktopology.TaskOrderAnnotations] = "worker,worker"
		}},
		{"scheduling gate", "scheduling_gate", func(_ *framework.Session, job *api.JobInfo) {
			for _, task := range job.Tasks {
				task.SchGated = true
				break
			}
		}},
		{"DRA request", "dra_request", func(_ *framework.Session, job *api.JobInfo) {
			for _, task := range job.Tasks {
				task.DRAResreq = map[string]*api.DRAResource{"example.com/device": {}}
				break
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ssn, job, alloc, _ := newSubJobCacheTestSession(t)
			require.Empty(t, alloc.placementCacheJobBypassReason(job))
			test.change(ssn, job)
			require.Equal(t, test.reason, alloc.placementCacheJobBypassReason(job))
		})
	}
}

func TestSubJobPlacementCacheJobBypassAcrossCandidateRoots(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
		domainCount: 3, nodesPerDomain: 2,
	})
	job.PodGroup.Annotations = map[string]string{tasktopology.TaskOrderAnnotations: "worker,worker"}
	alloc.placement.enabled = true
	alloc.placement.metrics = newPlacementMetricBuffer()

	stmt := alloc.allocateForJob(job, worksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
	require.NotNil(t, stmt)
	require.Equal(t, 3, alloc.placement.metrics.decisions[placementDecisionMetric{
		result: "bypass", reason: "task_topology_order",
	}], "each tier-one candidate root should retain the Job-wide bypass decision")
	require.Zero(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "build", reason: "class"}])
	require.NoError(t, stmt.DiscardWithError())
}

func TestSubJobPlacementCacheHonorsOtherPodsReverseAntiAffinity(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{
		cpuPerNode: "4", domainCount: 3, externalAntiAffinity: true,
	})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	require.Empty(t, alloc.placementCacheJobBypassReason(job), "another Job's anti-affinity must not disable this cache")
	require.NotEmpty(t, ssn.Nodes["node-0"].Tasks, "the external Pod must be present in the Session")
	for _, task := range job.Tasks {
		if task.Pod.Labels["partition"] == "1" {
			require.NoError(t, ssn.PrePredicateFn(task))
			require.Error(t, ssn.PredicateForAllocateAction(task, ssn.Nodes["node-0"]))
			break
		}
	}
	alloc.placement.enabled = true
	alloc.placement.metrics = newPlacementMetricBuffer()
	stmt := alloc.allocateForJob(job, worksheet, root)
	require.NotNil(t, stmt)
	require.Len(t, stmt.Operations(), 4)
	for _, task := range job.Tasks {
		if task.Pod.Labels["partition"] == "1" {
			require.NotEqual(t, "node-0", task.NodeName)
		}
	}
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	require.NoError(t, stmt.DiscardWithError())
}

func TestSubJobPlacementCacheDemotesFailedHistoricalFit(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	firstStmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)

	// The second group has different labels. A Pod-sensitive predicate rejects
	// the untouched historical-fit domain only for this group. The first
	// group's occupied domain cannot fit, so the retry must fail and fall back.
	rejectedNode := "node-0"
	if first.AllocatedHyperNode == "domain-a" {
		rejectedNode = "node-1"
	}
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-filter", EnabledPredicate: ptr.To(true),
	})
	ssn.AddPredicateFn("cache-test-filter", func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.Pod.Labels["partition"] == "1" && node.Name == rejectedNode {
			return fmt.Errorf("second group is rejected on %s", node.Name)
		}
		return nil
	})
	secondStmt, _, err := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.Nil(t, secondStmt)
	require.Same(t, placementCache, alloc.placement.cache)
	failedDomain := "domain-a"
	if rejectedNode == "node-1" {
		failedDomain = "domain-b"
	}
	for _, class := range placementCache.classes {
		require.Equal(t, placementUnknown, class.gradients[0].entries[failedDomain].status)
	}
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheFailedSecondPodRestoresFirst(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{cpuPerNode: "4"})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	alloc.placement.cache = newSubJobPlacementCache(root.Name)
	firstStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	alloc.placement.cache.markDirty(ssn, firstStmt)
	failedDomain := job.SubJobs[ids[0]].AllocatedHyperNode
	rejectedNode := "node-0"
	if failedDomain == "domain-b" {
		rejectedNode = "node-1"
	}
	idleBefore := ssn.Nodes[rejectedNode].Idle.Clone()
	preview := worksheet.subJobWorksheets[ids[1]].tasks.Clone()
	preview.Pop()
	secondTask := preview.Pop().(*api.TaskInfo)
	rejections := 0
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-filter", EnabledPredicate: ptr.To(true),
	})
	ssn.AddPredicateFn("cache-test-filter", func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.UID == secondTask.UID && node.Name == rejectedNode {
			rejections++
			return fmt.Errorf("second Pod cannot use %s", node.Name)
		}
		return nil
	})
	secondStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt, "the failed partial trial must not block another domain")
	require.Positive(t, rejections)
	require.Equal(t, 2, len(secondStmt.Operations()))
	require.NotEqual(t, failedDomain, job.SubJobs[ids[1]].AllocatedHyperNode)
	require.True(t, idleBefore.Equal(ssn.Nodes[rejectedNode].Idle, api.Zero), "failed trial left resources on %s", rejectedNode)
	require.Len(t, ssn.Nodes[rejectedNode].Tasks, 2, "failed trial left a partial Pod on %s", rejectedNode)
	for _, class := range alloc.placement.cache.classes {
		require.Equal(t, placementUnknown, class.gradients[0].entries[failedDomain].status)
	}
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheFallbackFindsPreviouslyUnknownDomain(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{domainCount: 3})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-filter", EnabledPredicate: ptr.To(true),
	})
	rejectedForSecond := ""
	ssn.AddPredicateFn("cache-test-filter", func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.Pod.Labels["partition"] == "0" && node.Name == "node-2" {
			return fmt.Errorf("first group cannot use %s", node.Name)
		}
		if task.Pod.Labels["partition"] == "1" && node.Name == rejectedForSecond {
			return fmt.Errorf("second group cannot use %s", node.Name)
		}
		return nil
	})
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	firstStmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	require.NotEqual(t, "domain-c", first.AllocatedHyperNode)
	placementCache.markDirty(ssn, firstStmt)
	if first.AllocatedHyperNode == "domain-a" {
		rejectedForSecond = "node-1"
	} else {
		rejectedForSecond = "node-0"
	}

	placementBefore := captureHyperNodePlacement(job, second)
	cachedStmt, cachedScore, err := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]].Clone(), root, "")
	require.NoError(t, err)
	require.NotNil(t, cachedStmt, "fallback should find the domain rejected only for the first group")
	require.Equal(t, "domain-c", second.AllocatedHyperNode)
	require.Same(t, placementCache, alloc.placement.cache)
	require.NoError(t, cachedStmt.DiscardWithError())
	restoreHyperNodePlacement(job, second, placementBefore)

	originalStmt, originalScore, err := alloc.allocateForSubJobOriginal(second, worksheet.subJobWorksheets[ids[1]].Clone(), root, "")
	require.NoError(t, err)
	require.NotNil(t, originalStmt)
	require.Equal(t, "domain-c", second.AllocatedHyperNode)
	require.Equal(t, originalScore, cachedScore)
	require.NoError(t, originalStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheReusesRootAfterHistoricalFitFails(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{domainCount: 3, groupCount: 3})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second, third := job.SubJobs[ids[0]], job.SubJobs[ids[1]], job.SubJobs[ids[2]]
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-filter", EnabledPredicate: ptr.To(true),
	})
	rejectedForSecond := ""
	ssn.AddPredicateFn("cache-test-filter", func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.Pod.Labels["partition"] == "0" && node.Name == "node-2" {
			return fmt.Errorf("first group cannot use %s", node.Name)
		}
		if task.Pod.Labels["partition"] == "1" && node.Name == rejectedForSecond {
			return fmt.Errorf("second group cannot use %s", node.Name)
		}
		return nil
	})
	alloc.placement.metrics = newPlacementMetricBuffer()
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	firstStmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)
	failedDomain := "domain-a"
	rejectedForSecond = "node-0"
	if first.AllocatedHyperNode == "domain-a" {
		failedDomain, rejectedForSecond = "domain-b", "node-1"
	}
	secondStmt, _, err := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt)
	require.Equal(t, "domain-c", second.AllocatedHyperNode)
	require.Same(t, placementCache, alloc.placement.cache)
	for _, class := range placementCache.classes {
		require.Equal(t, placementUnknown, class.gradients[0].entries[failedDomain].status)
	}
	placementCache.markDirty(ssn, secondStmt)

	thirdStmt, _, err := alloc.allocateForSubJob(third, worksheet.subJobWorksheets[ids[2]], root, "")
	require.NoError(t, err)
	require.NotNil(t, thirdStmt)
	require.Equal(t, failedDomain, third.AllocatedHyperNode)
	require.Same(t, placementCache, alloc.placement.cache)
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	for _, class := range placementCache.classes {
		require.Equal(t, placementReusableFit, class.gradients[0].entries[failedDomain].status)
	}
	require.NoError(t, thirdStmt.DiscardWithError())
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheClearsFitErrorsBetweenDomains(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{cpuPerNode: "4"})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	boostDomain, rejectedNode := "", ""
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins,
		conf.PluginOption{Name: "cache-test-order", EnabledHyperNodeOrder: ptr.To(true)},
		conf.PluginOption{Name: "cache-test-filter", EnabledPredicate: ptr.To(true)},
	)
	ssn.AddHyperNodeOrderFn("cache-test-order", func(_ *api.SubJobInfo, nodes map[string][]*api.NodeInfo) (map[string]float64, error) {
		scores := make(map[string]float64, len(nodes))
		for name := range nodes {
			if name == boostDomain {
				scores[name] = 100
			}
		}
		return scores, nil
	})
	ssn.AddPredicateFn("cache-test-filter", func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.Pod.Labels["partition"] == "1" && node.Name == rejectedNode {
			return fmt.Errorf("second group is rejected on %s", node.Name)
		}
		return nil
	})
	alloc.placement.metrics = newPlacementMetricBuffer()
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	firstStmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)
	boostDomain = first.AllocatedHyperNode
	rejectedNode = "node-0"
	otherDomain := "domain-b"
	if boostDomain == "domain-b" {
		rejectedNode, otherDomain = "node-1", "domain-a"
	}

	secondStmt, _, err := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt, "failed Unknown trial must not suppress a later historical-fit domain")
	require.Equal(t, otherDomain, second.AllocatedHyperNode)
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheRefreshErrorUsesOriginalPath(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{cpuPerNode: "4", groupCount: 3})
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-order", EnabledHyperNodeOrder: ptr.To(true),
	})
	failSingleDomainScore := false
	singleDomainScoreCalls := 0
	ssn.AddHyperNodeOrderFn("cache-test-order", func(_ *api.SubJobInfo, nodes map[string][]*api.NodeInfo) (map[string]float64, error) {
		if failSingleDomainScore && len(nodes) == 1 {
			singleDomainScoreCalls++
			if singleDomainScoreCalls == 2 {
				return nil, fmt.Errorf("single-domain refresh failed")
			}
		}
		scores := make(map[string]float64, len(nodes))
		for name := range nodes {
			scores[name] = 1
		}
		return scores, nil
	})
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	alloc.placement.metrics = newPlacementMetricBuffer()
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	firstStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[0]], worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err)
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)
	require.Len(t, placementCache.classes, 1)
	var class *subJobPlacementClassCache
	for _, candidate := range placementCache.classes {
		class = candidate
	}
	class.dirty.Insert("domain-a", "domain-b")
	before := make(map[*subJobGradientCache]map[string]hyperNodePlacementCacheEntry)
	for _, gradient := range class.gradients {
		before[gradient] = make(map[string]hyperNodePlacementCacheEntry)
		for name := range class.dirty {
			if entry := gradient.entries[name]; entry != nil {
				before[gradient][name] = *entry
			}
		}
	}
	dirtyCount := class.dirty.Len()

	failSingleDomainScore = true
	secondStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[1]], worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, secondStmt, "refresh error must fall back to the complete original search")
	require.Same(t, placementCache, alloc.placement.cache)
	require.Len(t, class.dirty, dirtyCount, "failed refresh must retain all dirty domains")
	for gradient, entries := range before {
		for name, old := range entries {
			require.Equal(t, old, *gradient.entries[name], "failed refresh must not partially update %s", name)
			if old.resourceFit {
				bucket := gradient.scoreBuckets[old.baseScore]
				require.NotNil(t, bucket)
				if old.status == placementReusableFit {
					require.Contains(t, bucket.fitIndex, name)
				} else {
					require.Contains(t, bucket.unknownIndex, name)
				}
			}
		}
	}
	require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "fallback", reason: "refresh_error"}])
	placementCache.markDirty(ssn, secondStmt)
	failSingleDomainScore = false
	thirdStmt, _, err := alloc.allocateForSubJob(job.SubJobs[ids[2]], worksheet.subJobWorksheets[ids[2]], root, "")
	require.NoError(t, err)
	require.NotNil(t, thirdStmt, "later SubJob should use the retained class after refresh recovers")
	require.Empty(t, class.dirty)
	require.Positive(t, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
	require.NoError(t, thirdStmt.DiscardWithError())
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheMarksEveryOverlappingDomainDirty(t *testing.T) {
	ssn, job, _, _ := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{overlapDomain: true})
	placementCache := newSubJobPlacementCache(framework.ClusterTopHyperNode)
	class := &subJobPlacementClassCache{dirty: sets.New[string](), valid: true}
	placementCache.classes["workers"] = class
	stmt := framework.NewStatement(ssn)
	var task *api.TaskInfo
	for _, candidate := range job.Tasks {
		task = candidate
		break
	}
	require.NotNil(t, task)
	require.NoError(t, stmt.Allocate(task, ssn.Nodes["node-0"]))
	placementCache.markDirty(ssn, stmt)
	require.True(t, class.dirty.Has("domain-a"))
	require.True(t, class.dirty.Has("overlap"))
	require.False(t, class.dirty.Has("domain-b"), "an untouched sibling must retain its observation")
	require.NoError(t, stmt.DiscardWithError())
}

func TestSubJobPlacementCacheDoesNotCrossRootOrJobTrial(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	otherRootCache := newSubJobPlacementCache("another-root")
	alloc.placement.cache = otherRootCache
	for id, subJob := range job.SubJobs {
		stmt, _, err := alloc.allocateForSubJob(subJob, worksheet.subJobWorksheets[id], root, "")
		require.NoError(t, err)
		require.NotNil(t, stmt)
		require.Empty(t, otherRootCache.classes, "a different root must not learn from this trial")
		require.NoError(t, stmt.DiscardWithError())
		break
	}

	// A completed Job trial must release its cache before the next trial.
	ssn2, job2, alloc2, worksheet2 := newSubJobCacheTestSession(t)
	alloc2.placement.enabled = true
	alloc2.placement.metrics = newPlacementMetricBuffer()
	stmt := alloc2.allocateForJob(job2, worksheet2, ssn2.HyperNodes[framework.ClusterTopHyperNode])
	require.NotNil(t, stmt)
	require.Nil(t, alloc2.placement.cache)
	require.NoError(t, stmt.DiscardWithError())
}

func TestSubJobPlacementCacheLimitsUseOriginalPath(t *testing.T) {
	t.Run("class limit", func(t *testing.T) {
		ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
		root := ssn.HyperNodes[framework.ClusterTopHyperNode]
		placementCache := newSubJobPlacementCache(root.Name)
		for i := 0; i < maxSubJobPlacementClasses; i++ {
			placementCache.classes[subJobPlacementKey(fmt.Sprintf("class-%d", i))] = &subJobPlacementClassCache{}
		}
		alloc.placement.cache = placementCache
		alloc.placement.metrics = newPlacementMetricBuffer()
		for id, subJob := range job.SubJobs {
			stmt, _, err := alloc.allocateForSubJob(subJob, worksheet.subJobWorksheets[id], root, "")
			require.NoError(t, err)
			require.NotNil(t, stmt)
			require.Len(t, placementCache.classes, maxSubJobPlacementClasses)
			require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "bypass", reason: "class_limit"}])
			require.NoError(t, stmt.DiscardWithError())
			break
		}
	})
	t.Run("domain limit", func(t *testing.T) {
		ssn, job, _, _ := newSubJobCacheTestSession(t)
		var subJob *api.SubJobInfo
		for _, candidate := range job.SubJobs {
			subJob = candidate
			break
		}
		require.NotNil(t, subJob)
		domains := make([]*api.HyperNodeInfo, maxSubJobPlacementDomains+1)
		for i := range domains {
			domains[i] = ssn.HyperNodes["domain-a"]
		}
		class := &subJobPlacementClassCache{}
		err := class.initialize(ssn, subJob, [][]*api.HyperNodeInfo{domains}, newPlacementMetricBuffer())
		require.ErrorContains(t, err, "domain limit exceeded")
		require.False(t, class.valid)
	})
}

func TestSubJobPlacementCacheDoesNotRebuildFailedClassInRoot(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins,
		conf.PluginOption{Name: "fail-first-class-score", EnabledHyperNodeOrder: ptr.To(true)})
	scoreCalls := 0
	ssn.AddHyperNodeOrderFn("fail-first-class-score", func(_ *api.SubJobInfo, nodes map[string][]*api.NodeInfo) (map[string]float64, error) {
		scoreCalls++
		if scoreCalls == 1 {
			return nil, errors.New("class scoring failed")
		}
		scores := make(map[string]float64, len(nodes))
		for name := range nodes {
			scores[name] = 1
		}
		return scores, nil
	})
	alloc.placement.enabled = true
	alloc.placement.metrics = newPlacementMetricBuffer()
	placementCache := newSubJobPlacementCache(root.Name)
	alloc.placement.cache = placementCache
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first := job.SubJobs[ids[0]]
	key, ok := alloc.placementKey(first, worksheet.subJobWorksheets[ids[0]])
	require.True(t, ok)
	stmt, _, err := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NoError(t, err, "the original path must remain available after class initialization fails")
	require.NotNil(t, stmt)
	require.NoError(t, stmt.DiscardWithError())
	require.True(t, placementCache.classes[key].initializationFailed)
	require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "fallback", reason: "class_initialization_failed"}])

	second := job.SubJobs[ids[1]]
	stmt, _, err = alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.NoError(t, err)
	require.NotNil(t, stmt)
	require.NoError(t, stmt.DiscardWithError())
	require.Equal(t, 3, scoreCalls, "the second SubJob should score only through the original path")
	require.Equal(t, 1, alloc.placement.metrics.decisions[placementDecisionMetric{result: "bypass", reason: "class_initialization_failed"}])
	require.Len(t, placementCache.classes, 1)
}

func TestSubJobPlacementCacheRetainsClassAfterNoFitTrial(t *testing.T) {
	for _, laterGroupsFit := range []bool{false, true} {
		t.Run(fmt.Sprintf("laterGroupsFit=%t", laterGroupsFit), func(t *testing.T) {
			ssn, job, alloc, worksheet := newSubJobCacheTestSessionWithOptions(t, subJobCacheTestOptions{groupCount: 3})
			root := ssn.HyperNodes[framework.ClusterTopHyperNode]
			const plugin = "no-fit-class-test"
			ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
				Name: plugin, EnabledPredicate: ptr.To(true), EnabledHyperNodeOrder: ptr.To(true),
			})
			ssn.AddPredicateFn(plugin, func(task *api.TaskInfo, _ *api.NodeInfo) error {
				if !laterGroupsFit || task.Pod.Labels["partition"] == "0" {
					return errors.New("no eligible node for this Pod")
				}
				return nil
			})
			scoreCalls := 0
			ssn.AddHyperNodeOrderFn(plugin, func(_ *api.SubJobInfo, _ map[string][]*api.NodeInfo) (map[string]float64, error) {
				scoreCalls++
				return nil, nil
			})
			ids := make([]api.SubJobID, 0, len(job.SubJobs))
			for id := range job.SubJobs {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			alloc.placement.metrics = newPlacementMetricBuffer()
			placementCache := newSubJobPlacementCache(root.Name)
			alloc.placement.cache = placementCache
			var class *subJobPlacementClassCache
			var statements []*framework.Statement
			defer func() {
				for i := len(statements) - 1; i >= 0; i-- {
					require.NoError(t, statements[i].DiscardWithError())
				}
			}()
			for i, id := range ids {
				subJob := job.SubJobs[id]
				key, eligible := alloc.placementKey(subJob, worksheet.subJobWorksheets[id])
				require.True(t, eligible)
				stmt, _, err := alloc.allocateForSubJob(subJob, worksheet.subJobWorksheets[id], root, "")
				require.NoError(t, err)
				require.Len(t, placementCache.classes, 1, "a no-fit trial must retain the initialized index")
				if i == 0 {
					require.Nil(t, stmt)
					class = placementCache.classes[key]
					require.NotNil(t, class)
					require.True(t, class.valid)
					for _, gradient := range class.gradients {
						for _, entry := range gradient.entries {
							require.Equal(t, placementUnknown, entry.status)
						}
					}
					continue
				}
				require.Same(t, class, placementCache.classes[key])
				if laterGroupsFit {
					require.NotNil(t, stmt, "a first-group failure must not exclude later peers")
					statements = append(statements, stmt)
					alloc.placement.markDirty(ssn, stmt)
				} else {
					require.Nil(t, stmt)
				}
			}
			require.Equal(t, 1, scoreCalls, "no-fit peers must not rebuild the full score index")
			require.Equal(t, 1, alloc.placement.metrics.domainWork[placementDomainWorkMetric{operation: "class_build", path: "cache"}])
			require.Equal(t, 2, alloc.placement.metrics.domainWork[placementDomainWorkMetric{operation: "class_lookup", path: "cache"}])
			if laterGroupsFit {
				require.Equal(t, 2, alloc.placement.metrics.decisions[placementDecisionMetric{result: "hit", reason: "winner_succeeded"}])
			}
		})
	}
}

func TestSubJobPlacementScoreBucketMovesAndRemovesHistoricalFit(t *testing.T) {
	gradient := newSubJobGradientCache()
	for _, name := range []string{"a", "b", "c"} {
		gradient.entries[name] = &hyperNodePlacementCacheEntry{resourceFit: true, baseScore: 10}
		gradient.insertScore(name, 10)
	}
	class := &subJobPlacementClassCache{valid: true, gradients: []*subJobGradientCache{gradient}}
	for _, name := range []string{"a", "b", "c"} {
		class.markFit(0, name)
	}
	require.ElementsMatch(t, []string{"a", "b", "c"}, gradient.scoreBuckets[10].fit)
	require.Empty(t, gradient.scoreBuckets[10].unknown)

	gradient.removeScore("b", 10)
	require.ElementsMatch(t, []string{"a", "c"}, gradient.scoreBuckets[10].fit)
	gradient.entries["b"].status = placementUnknown
	gradient.entries["b"].baseScore = 20
	gradient.insertScore("b", 20)
	require.Contains(t, gradient.scoreBuckets[20].unknown, "b")
	gradient.removeScore("a", 10)
	gradient.removeScore("c", 10)
	require.NotContains(t, gradient.scoreBuckets, float64(10))
	require.Equal(t, 1, gradient.scores.Len())
}

func TestPlacementScoreBucketRemoveUnknownKeepsIndex(t *testing.T) {
	bucket := newPlacementScoreBucket()
	for _, name := range []string{"a", "b", "c"} {
		bucket.addUnknown(name)
	}
	bucket.removeUnknown("b")
	require.ElementsMatch(t, []string{"a", "c"}, bucket.unknown)
	require.Equal(t, 1, bucket.unknownIndex["c"])
	bucket.removeUnknown("c")
	require.Equal(t, []string{"a"}, bucket.unknown)
	require.NotContains(t, bucket.unknownIndex, "b")
	require.NotContains(t, bucket.unknownIndex, "c")
}
