package framework

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"volcano.sh/apis/pkg/apis/scheduling"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestSessionKubeSnapshot(t *testing.T) {
	schedulerCache := cache.NewDefaultMockSchedulerCache("test-scheduler")
	resources := api.BuildResourceList("4", "8Gi")
	require.NoError(t, schedulerCache.AddOrUpdateNode(util.BuildNode("n1", resources, nil)))

	ssn := OpenSession(schedulerCache, nil, nil)
	first := ssn.KubeSnapshot
	nodeInfo := ssn.NodeMap["n1"]
	CloseSession(ssn)

	require.NotNil(t, first, "OpenSession should initialize the snapshot even without plugins")
	got, err := first.Get("n1")
	require.NoError(t, err)
	assert.Same(t, nodeInfo, got)

	require.NoError(t, schedulerCache.AddOrUpdateNode(util.BuildNode("n2", resources, nil)))
	nextSession := OpenSession(schedulerCache, nil, nil)
	defer CloseSession(nextSession)
	nextSnapshot := nextSession.KubeSnapshot
	require.NotNil(t, nextSnapshot)
	assert.NotSame(t, first, nextSnapshot)
	_, err = nextSnapshot.Get("n2")
	assert.NoError(t, err)
	_, err = first.Get("n2")
	assert.Error(t, err)
}

func TestRefreshAllocatedHyperNodeOnTopologyGenerationChange(t *testing.T) {
	root := api.NewHyperNodeInfo(&topologyv1alpha1.HyperNode{
		ObjectMeta: metav1.ObjectMeta{Name: "root"},
		Spec:       topologyv1alpha1.HyperNodeSpec{Tier: 2},
	})
	root.Children = sets.New("domain-a", "domain-b")
	domainA := api.NewHyperNodeInfo(&topologyv1alpha1.HyperNode{
		ObjectMeta: metav1.ObjectMeta{Name: "domain-a"},
		Spec:       topologyv1alpha1.HyperNodeSpec{Tier: 1},
	}, api.ParentOpt("root"))
	domainB := api.NewHyperNodeInfo(&topologyv1alpha1.HyperNode{
		ObjectMeta: metav1.ObjectMeta{Name: "domain-b"},
		Spec:       topologyv1alpha1.HyperNodeSpec{Tier: 1},
	}, api.ParentOpt("root"))

	task := &api.TaskInfo{
		UID: api.TaskID("task-1"),
		Job: api.JobID("job-1"),
		TransactionContext: api.TransactionContext{
			Status:   api.Running,
			NodeName: "node-b",
		},
	}
	subJob := &api.SubJobInfo{
		UID:                api.SubJobID("subjob-1"),
		Job:                task.Job,
		AllocatedHyperNode: "domain-a",
		Tasks:              map[api.TaskID]*api.TaskInfo{task.UID: task},
		TaskStatusIndex: map[api.TaskStatus]api.TasksMap{
			api.Running: {task.UID: task},
		},
	}
	job := &api.JobInfo{
		UID:                          task.Job,
		AllocatedHyperNode:           "domain-a",
		AllocatedHyperNodeGeneration: 1,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subJob.UID: subJob,
		},
	}
	ssn := &Session{
		HyperNodes: api.HyperNodeInfoMap{
			root.Name:    root,
			domainA.Name: domainA,
			domainB.Name: domainB,
		},
		RealNodesSet: map[string]sets.Set[string]{
			"root":     sets.New("node-a", "node-b"),
			"domain-a": sets.New("node-a"),
			"domain-b": sets.New("node-b"),
		},
		HyperNodeGeneration: 2,
		DirtyJobs:           sets.New[api.JobID](),
	}

	ssn.refreshAllocatedHyperNode(job)
	assert.Equal(t, "domain-b", subJob.AllocatedHyperNode)
	assert.Equal(t, "domain-b", job.AllocatedHyperNode)
	assert.Equal(t, uint64(2), job.AllocatedHyperNodeGeneration)
	assert.True(t, ssn.DirtyJobs.Has(job.UID))

	// Once the generation has been acknowledged, the next session takes the
	// version-only fast path instead of scanning task placement.
	job.AllocatedHyperNode = "domain-a"
	subJob.AllocatedHyperNode = "domain-a"
	ssn.refreshAllocatedHyperNode(job)
	assert.Equal(t, "domain-a", subJob.AllocatedHyperNode)
	assert.Equal(t, "domain-a", job.AllocatedHyperNode)
}

func TestRefreshAllocatedHyperNodeRetriesIncompleteTopology(t *testing.T) {
	task := &api.TaskInfo{
		UID: api.TaskID("task-1"),
		Job: api.JobID("job-1"),
		TransactionContext: api.TransactionContext{
			Status:   api.Running,
			NodeName: "missing-node",
		},
	}
	subJob := &api.SubJobInfo{
		UID:                api.SubJobID("subjob-1"),
		Job:                task.Job,
		AllocatedHyperNode: "old-domain",
		Tasks:              map[api.TaskID]*api.TaskInfo{task.UID: task},
		TaskStatusIndex: map[api.TaskStatus]api.TasksMap{
			api.Running: {task.UID: task},
		},
	}
	job := &api.JobInfo{
		UID:                          task.Job,
		AllocatedHyperNode:           "old-domain",
		AllocatedHyperNodeGeneration: 1,
		AllocatedHyperNodeDirty:      true,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subJob.UID: subJob,
		},
	}
	ssn := &Session{
		HyperNodes: api.HyperNodeInfoMap{
			"old-domain": api.NewHyperNodeInfo(&topologyv1alpha1.HyperNode{
				ObjectMeta: metav1.ObjectMeta{Name: "old-domain"},
				Spec:       topologyv1alpha1.HyperNodeSpec{Tier: 1},
			}),
		},
		RealNodesSet:        map[string]sets.Set[string]{"old-domain": sets.New[string]()},
		HyperNodeGeneration: 2,
		DirtyJobs:           sets.New[api.JobID](),
	}

	ssn.refreshAllocatedHyperNode(job)
	assert.Equal(t, "old-domain", subJob.AllocatedHyperNode)
	assert.Equal(t, "old-domain", job.AllocatedHyperNode)
	assert.Equal(t, uint64(1), job.AllocatedHyperNodeGeneration)
	assert.True(t, job.AllocatedHyperNodeDirty, "incomplete reconciliation must retain the invalidation")
	assert.False(t, ssn.DirtyJobs.Has(job.UID))
}

func TestSession_adjustNetworkTopologySpec(t *testing.T) {
	tests := []struct {
		name         string
		jobs         map[api.JobID]*api.JobInfo
		nameMap      api.HyperNodeTierNameMap
		expectedJobs map[api.JobID]*api.JobInfo
	}{
		{
			name: "job with highestTierAllowed, no translation",
			jobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									HighestTierName:    "",
									HighestTierAllowed: ptr.To(2),
								},
								SubGroupPolicy: []scheduling.SubGroupPolicySpec{
									{
										NetworkTopology: &scheduling.NetworkTopologySpec{
											HighestTierName:    "",
											HighestTierAllowed: ptr.To(1),
										},
									},
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{
						"test-uid": {
							NetworkTopology: &scheduling.NetworkTopologySpec{
								HighestTierName:    "",
								HighestTierAllowed: ptr.To(1),
							},
						},
					},
				},
			},
			nameMap: api.HyperNodeTierNameMap{
				"volcano.sh/hypernode":    1,
				"volcano.sh/hypercluster": 2,
			},
			expectedJobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									HighestTierName:    "",
									HighestTierAllowed: ptr.To(2),
								},
								SubGroupPolicy: []scheduling.SubGroupPolicySpec{
									{
										NetworkTopology: &scheduling.NetworkTopologySpec{
											HighestTierName:    "",
											HighestTierAllowed: ptr.To(1),
										},
									},
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{
						"test-uid": {
							NetworkTopology: &scheduling.NetworkTopologySpec{
								HighestTierName:    "",
								HighestTierAllowed: ptr.To(1),
							},
						},
					},
				},
			},
		},
		{
			name: "job with highestTierName, need translation",
			jobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									HighestTierName:    "volcano.sh/hypercluster",
									HighestTierAllowed: nil,
								},
								SubGroupPolicy: []scheduling.SubGroupPolicySpec{
									{
										NetworkTopology: &scheduling.NetworkTopologySpec{
											HighestTierName:    "volcano.sh/hypernode",
											HighestTierAllowed: nil,
										},
									},
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{
						"test-uid": {
							NetworkTopology: &scheduling.NetworkTopologySpec{
								HighestTierName:    "volcano.sh/hypernode",
								HighestTierAllowed: nil,
							},
						},
					},
				},
			},
			nameMap: api.HyperNodeTierNameMap{
				"volcano.sh/hypernode":    1,
				"volcano.sh/hypercluster": 2,
			},
			expectedJobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									HighestTierName:    "",
									HighestTierAllowed: ptr.To(2),
								},
								SubGroupPolicy: []scheduling.SubGroupPolicySpec{
									{
										NetworkTopology: &scheduling.NetworkTopologySpec{
											HighestTierName:    "",
											HighestTierAllowed: ptr.To(1),
										},
									},
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{
						"test-uid": {
							NetworkTopology: &scheduling.NetworkTopologySpec{
								HighestTierName:    "",
								HighestTierAllowed: ptr.To(1),
							},
						},
					},
				},
			},
		},
		{
			name: "job with highestTierName, failed to translate",
			jobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									HighestTierName:    "volcano.sh/hypercluster-test",
									HighestTierAllowed: nil,
								},
								SubGroupPolicy: []scheduling.SubGroupPolicySpec{
									{
										NetworkTopology: &scheduling.NetworkTopologySpec{
											HighestTierName:    "volcano.sh/hypernode-test",
											HighestTierAllowed: nil,
										},
									},
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{
						"test-uid": {
							NetworkTopology: &scheduling.NetworkTopologySpec{
								HighestTierName:    "volcano.sh/hypernode",
								HighestTierAllowed: ptr.To(1),
							},
						},
					},
				},
			},
			nameMap: api.HyperNodeTierNameMap{
				"volcano.sh/hypernode":    1,
				"volcano.sh/hypercluster": 2,
			},
			expectedJobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									HighestTierName:    "volcano.sh/hypercluster-test",
									HighestTierAllowed: nil,
								},
								SubGroupPolicy: []scheduling.SubGroupPolicySpec{
									{
										NetworkTopology: &scheduling.NetworkTopologySpec{
											HighestTierName:    "volcano.sh/hypernode-test",
											HighestTierAllowed: nil,
										},
									},
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{
						"test-uid": {
							NetworkTopology: &scheduling.NetworkTopologySpec{
								HighestTierName:    "volcano.sh/hypernode",
								HighestTierAllowed: ptr.To(1),
							},
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, job := range test.jobs {
				if job.PodGroup != nil && job.NetworkTopology == nil {
					job.NetworkTopology = job.PodGroup.Spec.NetworkTopology.DeepCopy()
				}
			}
			for _, job := range test.expectedJobs {
				if job.PodGroup != nil && job.NetworkTopology == nil {
					job.NetworkTopology = job.PodGroup.Spec.NetworkTopology.DeepCopy()
				}
			}
			ssn := &Session{
				Jobs:                 test.jobs,
				HyperNodeTierNameMap: test.nameMap,
			}
			ssn.adjustNetworkTopologySpec()
			for jobID, expectedJob := range test.expectedJobs {
				gotJob := ssn.Jobs[jobID]
				assert.Equal(t, expectedJob.NetworkTopology.HighestTierName,
					gotJob.NetworkTopology.HighestTierName, "job highestTierName should be equal")
				assert.Equal(t, expectedJob.NetworkTopology.HighestTierAllowed,
					gotJob.NetworkTopology.HighestTierAllowed, "job highestTierAllowed should be equal")
				for subJobID := range expectedJob.SubJobs {
					assert.Equal(t, expectedJob.SubJobs[subJobID].NetworkTopology.HighestTierName,
						gotJob.SubJobs[subJobID].NetworkTopology.HighestTierName, "subJob highestTierName should be equal")
					assert.Equal(t, expectedJob.SubJobs[subJobID].NetworkTopology.HighestTierAllowed,
						gotJob.SubJobs[subJobID].NetworkTopology.HighestTierAllowed, "subJob highestTierAllowed should be equal")
				}
			}
		})
	}
}

func TestUnchangedPlacementSkipsIndexAndTaskScan(t *testing.T) {
	job := &api.JobInfo{UID: "job", TaskPlacementGeneration: 3, AllocatedTaskPlacementGeneration: 3,
		AllocatedHyperNodeGeneration: 2, AllocatedHyperNode: "existing"}
	ssn := &Session{HyperNodeGeneration: 2, DirtyJobs: sets.New[api.JobID]()}
	ssn.refreshAllocatedHyperNode(job)
	assert.Nil(t, ssn.hyperNodeIndex)
	assert.Empty(t, ssn.DirtyJobs)
	assert.Equal(t, "existing", job.AllocatedHyperNode)

	job.TaskPlacementGeneration++
	ssn.refreshAllocatedHyperNode(job)
	assert.Empty(t, job.AllocatedHyperNode, "a task deletion must clear stale placement even with unchanged topology")
	assert.Equal(t, job.TaskPlacementGeneration, job.AllocatedTaskPlacementGeneration)
	assert.True(t, ssn.DirtyJobs.Has(job.UID))
}

func TestRefreshDirtyPlacementWithUnchangedGenerations(t *testing.T) {
	job := api.NewJobInfo("job")
	job.AllocatedHyperNode = "stale-domain"
	job.AllocatedHyperNodeDirty = true
	job.SubJobs["sub"] = &api.SubJobInfo{UID: "sub", AllocatedHyperNode: "stale-domain"}
	ssn := &Session{DirtyJobs: sets.New[api.JobID]()}

	ssn.refreshAllocatedHyperNode(job)
	assert.Empty(t, job.AllocatedHyperNode)
	assert.Empty(t, job.SubJobs["sub"].AllocatedHyperNode)
	assert.False(t, job.AllocatedHyperNodeDirty)
	assert.True(t, ssn.DirtyJobs.Has(job.UID))
	assert.Nil(t, ssn.hyperNodeIndex, "clearing an unbound reservation needs no topology index")

	ssn.DirtyJobs.Delete(job.UID)
	ssn.refreshAllocatedHyperNode(job)
	assert.False(t, ssn.DirtyJobs.Has(job.UID), "reconciled placement should take the fast path")
}

func BenchmarkUnchangedHyperNodePlacement(b *testing.B) {
	ssn := &Session{HyperNodeGeneration: 1}
	job := &api.JobInfo{AllocatedHyperNodeGeneration: 1}
	for b.Loop() {
		ssn.refreshAllocatedHyperNode(job)
	}
	if ssn.hyperNodeIndex != nil {
		b.Fatal("unchanged placement unexpectedly built a topology index")
	}
}

func TestAdjustNetworkTopologySpec_DoesNotMutatePodGroupSpec(t *testing.T) {
	maxTier := 4
	topHn := &topologyv1alpha1.HyperNode{}
	topHn.Name = ClusterTopHyperNode
	topHn.Spec.Tier = maxTier

	job := api.NewJobInfo("test-job")
	pg := &api.PodGroup{
		PodGroup: scheduling.PodGroup{
			Spec: scheduling.PodGroupSpec{
				MinMember: 4,
				NetworkTopology: &scheduling.NetworkTopologySpec{
					Mode:            scheduling.SoftNetworkTopologyMode,
					HighestTierName: "volcano.sh/hypercluster",
				},
				SubGroupPolicy: []scheduling.SubGroupPolicySpec{
					{
						Name:         "worker",
						SubGroupSize: ptr.To(int32(4)),
						NetworkTopology: &scheduling.NetworkTopologySpec{
							Mode:            scheduling.SoftNetworkTopologyMode,
							HighestTierName: "volcano.sh/hypernode",
						},
					},
				},
			},
		},
	}
	job.SetPodGroup(pg)
	job.SubJobs["test-job/worker/0"] = api.NewSubJobInfo("test-job/worker", "test-job/worker/0", job.UID, &pg.Spec.SubGroupPolicy[0], []string{"0"})

	originalJobTopology := job.PodGroup.Spec.NetworkTopology.DeepCopy()
	originalSubGroupTopology := job.PodGroup.Spec.SubGroupPolicy[0].NetworkTopology.DeepCopy()

	ssn := &Session{
		Jobs: map[api.JobID]*api.JobInfo{
			job.UID: job,
		},
		HyperNodeTierNameMap: api.HyperNodeTierNameMap{
			"volcano.sh/hypernode":    1,
			"volcano.sh/hypercluster": 2,
		},
		HyperNodes: api.HyperNodeInfoMap{
			ClusterTopHyperNode: api.NewHyperNodeInfo(topHn),
		},
	}

	ssn.adjustNetworkTopologySpec()

	assert.Equal(t, originalJobTopology, job.PodGroup.Spec.NetworkTopology)
	assert.Equal(t, originalSubGroupTopology, job.PodGroup.Spec.SubGroupPolicy[0].NetworkTopology)
}

func TestConvertSoftToHardTopology(t *testing.T) {
	maxTier := 4

	tests := []struct {
		name                     string
		jobNetworkTopology       *scheduling.NetworkTopologySpec
		subGroupPolicies         []scheduling.SubGroupPolicySpec
		wantJobMode              scheduling.NetworkTopologyMode
		wantJobTier              *int
		wantSubGroupPolicyModes  []scheduling.NetworkTopologyMode
		wantSubGroupPolicyTiers  []*int
		wantContainsHardTopology bool
	}{
		{
			name: "job-level soft topology is converted to hard",
			jobNetworkTopology: &scheduling.NetworkTopologySpec{
				Mode: scheduling.SoftNetworkTopologyMode,
			},
			wantJobMode:              scheduling.HardNetworkTopologyMode,
			wantJobTier:              ptr.To(maxTier),
			wantContainsHardTopology: true,
		},
		{
			name: "job-level hard topology is unchanged",
			jobNetworkTopology: &scheduling.NetworkTopologySpec{
				Mode:               scheduling.HardNetworkTopologyMode,
				HighestTierAllowed: ptr.To(2),
			},
			wantJobMode:              scheduling.HardNetworkTopologyMode,
			wantJobTier:              ptr.To(2),
			wantContainsHardTopology: true,
		},
		{
			name:                     "nil job topology remains nil",
			jobNetworkTopology:       nil,
			wantContainsHardTopology: false,
		},
		{
			name: "subGroupPolicy-level soft topology is converted to hard",
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To(int32(4)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode: scheduling.SoftNetworkTopologyMode,
					},
				},
			},
			wantSubGroupPolicyModes:  []scheduling.NetworkTopologyMode{scheduling.HardNetworkTopologyMode},
			wantSubGroupPolicyTiers:  []*int{ptr.To(maxTier)},
			wantContainsHardTopology: true,
		},
		{
			name: "subGroupPolicy-level hard topology is unchanged",
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To(int32(4)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode:               scheduling.HardNetworkTopologyMode,
						HighestTierAllowed: ptr.To(2),
					},
				},
			},
			wantSubGroupPolicyModes:  []scheduling.NetworkTopologyMode{scheduling.HardNetworkTopologyMode},
			wantSubGroupPolicyTiers:  []*int{ptr.To(2)},
			wantContainsHardTopology: true,
		},
		{
			name: "mixed: job soft + subGroupPolicy soft both converted",
			jobNetworkTopology: &scheduling.NetworkTopologySpec{
				Mode: scheduling.SoftNetworkTopologyMode,
			},
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To(int32(4)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode: scheduling.SoftNetworkTopologyMode,
					},
				},
			},
			wantJobMode:              scheduling.HardNetworkTopologyMode,
			wantJobTier:              ptr.To(maxTier),
			wantSubGroupPolicyModes:  []scheduling.NetworkTopologyMode{scheduling.HardNetworkTopologyMode},
			wantSubGroupPolicyTiers:  []*int{ptr.To(maxTier)},
			wantContainsHardTopology: true,
		},
		{
			name: "mixed: job hard + subGroupPolicy soft (subgroup bounded by job tier)",
			jobNetworkTopology: &scheduling.NetworkTopologySpec{
				Mode:               scheduling.HardNetworkTopologyMode,
				HighestTierAllowed: ptr.To(2),
			},
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To(int32(4)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode: scheduling.SoftNetworkTopologyMode,
					},
				},
			},
			wantJobMode:              scheduling.HardNetworkTopologyMode,
			wantJobTier:              ptr.To(2),
			wantSubGroupPolicyModes:  []scheduling.NetworkTopologyMode{scheduling.HardNetworkTopologyMode},
			wantSubGroupPolicyTiers:  []*int{ptr.To(2)}, // bounded by job's HighestTierAllowed=2
			wantContainsHardTopology: true,
		},
		{
			name: "mixed: job hard tier=3 + multiple subGroupPolicies soft (all bounded by job tier)",
			jobNetworkTopology: &scheduling.NetworkTopologySpec{
				Mode:               scheduling.HardNetworkTopologyMode,
				HighestTierAllowed: ptr.To(3),
			},
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To(int32(4)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode: scheduling.SoftNetworkTopologyMode,
					},
				},
				{
					Name:         "ps",
					SubGroupSize: ptr.To(int32(2)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode: scheduling.SoftNetworkTopologyMode,
					},
				},
			},
			wantJobMode:              scheduling.HardNetworkTopologyMode,
			wantJobTier:              ptr.To(3),
			wantSubGroupPolicyModes:  []scheduling.NetworkTopologyMode{scheduling.HardNetworkTopologyMode, scheduling.HardNetworkTopologyMode},
			wantSubGroupPolicyTiers:  []*int{ptr.To(3), ptr.To(3)}, // both bounded by job's HighestTierAllowed=3
			wantContainsHardTopology: true,
		},
		{
			name: "multiple subGroupPolicies: some soft some hard",
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:         "worker",
					SubGroupSize: ptr.To(int32(4)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode: scheduling.SoftNetworkTopologyMode,
					},
				},
				{
					Name:         "ps",
					SubGroupSize: ptr.To(int32(2)),
					NetworkTopology: &scheduling.NetworkTopologySpec{
						Mode:               scheduling.HardNetworkTopologyMode,
						HighestTierAllowed: ptr.To(1),
					},
				},
			},
			wantSubGroupPolicyModes:  []scheduling.NetworkTopologyMode{scheduling.HardNetworkTopologyMode, scheduling.HardNetworkTopologyMode},
			wantSubGroupPolicyTiers:  []*int{ptr.To(maxTier), ptr.To(1)},
			wantContainsHardTopology: true,
		},
		{
			name: "subGroupPolicy with nil NetworkTopology is unchanged",
			subGroupPolicies: []scheduling.SubGroupPolicySpec{
				{
					Name:            "worker",
					SubGroupSize:    ptr.To(int32(4)),
					NetworkTopology: nil,
				},
			},
			wantContainsHardTopology: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build JobInfo with PodGroup
			job := api.NewJobInfo("test-job")
			pg := &api.PodGroup{
				PodGroup: scheduling.PodGroup{
					Spec: scheduling.PodGroupSpec{
						MinMember:       4,
						NetworkTopology: tt.jobNetworkTopology,
						SubGroupPolicy:  tt.subGroupPolicies,
					},
				},
			}
			job.SetPodGroup(pg)

			// Create SubJobs based on SubGroupPolicy
			for _, policy := range tt.subGroupPolicies {
				policyCopy := policy
				subJobID := api.SubJobID(fmt.Sprintf("test-job/%s/0", policy.Name))
				gid := api.SubJobGID(fmt.Sprintf("test-job/%s", policy.Name))
				job.SubJobs[subJobID] = api.NewSubJobInfo(gid, subJobID, "test-job", &policyCopy, []string{"0"})
			}
			// Create default SubJob if no SubGroupPolicy
			if len(tt.subGroupPolicies) == 0 {
				defaultSubJobID := job.DefaultSubJobID()
				defaultPolicy := &scheduling.SubGroupPolicySpec{
					SubGroupSize: ptr.To(int32(4)),
				}
				if tt.jobNetworkTopology != nil {
					defaultPolicy.NetworkTopology = tt.jobNetworkTopology.DeepCopy()
				}
				gid := api.SubJobGID(string(job.UID))
				job.SubJobs[defaultSubJobID] = api.NewSubJobInfo(gid, defaultSubJobID, job.UID, defaultPolicy, nil)
			}

			// Call the function under test
			convertSoftToHardTopology(job, maxTier)

			// Verify job-level NetworkTopology
			if tt.jobNetworkTopology != nil {
				assert.NotNil(t, job.NetworkTopology)
				assert.Equal(t, tt.wantJobMode, job.NetworkTopology.Mode,
					"job-level mode mismatch")
				if tt.wantJobTier != nil {
					assert.NotNil(t, job.NetworkTopology.HighestTierAllowed)
					assert.Equal(t, *tt.wantJobTier, *job.NetworkTopology.HighestTierAllowed,
						"job-level tier mismatch")
				}
			} else {
				assert.Nil(t, job.NetworkTopology,
					"job-level topology should remain nil")
			}

			// Verify SubJob-level NetworkTopology derived from SubGroupPolicy.
			for i, policy := range tt.subGroupPolicies {
				if i < len(tt.wantSubGroupPolicyModes) && policy.NetworkTopology != nil {
					subJobID := api.SubJobID(fmt.Sprintf("test-job/%s/0", policy.Name))
					subJob := job.SubJobs[subJobID]
					assert.NotNil(t, subJob)
					assert.Equal(t, tt.wantSubGroupPolicyModes[i], subJob.NetworkTopology.Mode,
						"SubJob derived from SubGroupPolicy[%d] mode mismatch", i)
					if tt.wantSubGroupPolicyTiers[i] != nil {
						assert.NotNil(t, subJob.NetworkTopology.HighestTierAllowed)
						assert.Equal(t, *tt.wantSubGroupPolicyTiers[i], *subJob.NetworkTopology.HighestTierAllowed,
							"SubJob derived from SubGroupPolicy[%d] tier mismatch", i)
					}
				}
			}

			// Verify ContainsHardTopology
			assert.Equal(t, tt.wantContainsHardTopology, job.ContainsHardTopology(),
				"ContainsHardTopology mismatch")

			// Verify SubJob-level topology conversion
			for _, subJob := range job.SubJobs {
				if subJob.WithNetworkTopology() {
					isHard, tier := subJob.IsHardTopologyMode()
					assert.True(t, isHard,
						"SubJob %s should be hard mode after conversion", subJob.UID)
					assert.True(t, tier > 0,
						"SubJob %s should have a valid tier", subJob.UID)
					assert.False(t, subJob.IsSoftTopologyMode(),
						"SubJob %s should not be soft mode after conversion", subJob.UID)
				}
			}
		})
	}
}

func TestConvertSoftToHardTopology_NilPodGroup(t *testing.T) {
	job := api.NewJobInfo("test-job")
	// PodGroup is nil, should not panic
	convertSoftToHardTopology(job, 4)
	assert.Nil(t, job.PodGroup, "PodGroup should remain nil")
}

func TestAdjustNetworkTopologySpec_SoftToHardConversion(t *testing.T) {
	// This test verifies that adjustNetworkTopologySpec performs both tier name translation
	// and soft→hard conversion in the same place.
	maxTier := 4 // ClusterTopHyperNode tier will be max(existing tiers) + 1 = 3 + 1 = 4

	topHn := &topologyv1alpha1.HyperNode{}
	topHn.Name = ClusterTopHyperNode
	topHn.Spec.Tier = maxTier

	tests := []struct {
		name        string
		jobs        map[api.JobID]*api.JobInfo
		nameMap     api.HyperNodeTierNameMap
		hyperNodes  api.HyperNodeInfoMap
		wantJobMode scheduling.NetworkTopologyMode
		wantJobTier *int
	}{
		{
			name: "soft topology with tierName: both translated and converted",
			jobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									Mode:            scheduling.SoftNetworkTopologyMode,
									HighestTierName: "volcano.sh/hypercluster",
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{},
				},
			},
			nameMap: api.HyperNodeTierNameMap{
				"volcano.sh/hypernode":    1,
				"volcano.sh/hypercluster": 2,
			},
			hyperNodes: api.HyperNodeInfoMap{
				ClusterTopHyperNode: api.NewHyperNodeInfo(topHn),
			},
			// tierName is translated first (HighestTierAllowed=2), then soft→hard uses that tier
			wantJobMode: scheduling.HardNetworkTopologyMode,
			wantJobTier: ptr.To(maxTier),
		},
		{
			name: "pure soft topology without tierName: converted with maxTier",
			jobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									Mode: scheduling.SoftNetworkTopologyMode,
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{},
				},
			},
			nameMap: api.HyperNodeTierNameMap{},
			hyperNodes: api.HyperNodeInfoMap{
				ClusterTopHyperNode: api.NewHyperNodeInfo(topHn),
			},
			wantJobMode: scheduling.HardNetworkTopologyMode,
			wantJobTier: ptr.To(maxTier),
		},
		{
			name: "hard topology with tierName: only translated, not re-converted",
			jobs: map[api.JobID]*api.JobInfo{
				"test-uid": {
					PodGroup: &api.PodGroup{
						PodGroup: scheduling.PodGroup{
							Spec: scheduling.PodGroupSpec{
								NetworkTopology: &scheduling.NetworkTopologySpec{
									Mode:            scheduling.HardNetworkTopologyMode,
									HighestTierName: "volcano.sh/hypernode",
								},
							},
						},
					},
					SubJobs: map[api.SubJobID]*api.SubJobInfo{},
				},
			},
			nameMap: api.HyperNodeTierNameMap{
				"volcano.sh/hypernode":    1,
				"volcano.sh/hypercluster": 2,
			},
			hyperNodes: api.HyperNodeInfoMap{
				ClusterTopHyperNode: api.NewHyperNodeInfo(topHn),
			},
			wantJobMode: scheduling.HardNetworkTopologyMode,
			wantJobTier: ptr.To(1), // translated from tierName, not overwritten by maxTier
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, job := range tt.jobs {
				if job.PodGroup != nil && job.NetworkTopology == nil {
					job.NetworkTopology = job.PodGroup.Spec.NetworkTopology.DeepCopy()
				}
			}
			ssn := &Session{
				Jobs:                 tt.jobs,
				HyperNodeTierNameMap: tt.nameMap,
				HyperNodes:           tt.hyperNodes,
			}
			ssn.adjustNetworkTopologySpec()

			gotJob := ssn.Jobs["test-uid"]
			assert.Equal(t, tt.wantJobMode, gotJob.NetworkTopology.Mode, "job mode mismatch")
			assert.Equal(t, tt.wantJobTier, gotJob.NetworkTopology.HighestTierAllowed, "job tier mismatch")
		})
	}
}

func TestJobStatus(t *testing.T) {
	mixedTaskCounts := map[api.TaskStatus]int{
		api.Pending: 1, api.Allocated: 2, api.Pipelined: 3, api.Binding: 4, api.Bound: 5,
		api.Running: 6, api.Releasing: 7, api.Succeeded: 8, api.Failed: 9, api.Unknown: 10,
	}
	tests := []struct {
		name        string
		taskCounts  map[api.TaskStatus]int
		nextStatus  api.TaskStatus
		removeTasks bool
		want        scheduling.PodGroupStatus
	}{
		{
			name:       "mixed task states are counted separately",
			taskCounts: mixedTaskCounts,
			want: scheduling.PodGroupStatus{
				Phase:   scheduling.PodGroupRunning,
				Pending: 1, Allocated: 2, Pipelined: 3, Binding: 4, Bound: 5,
				Running: 6, Releasing: 7, Succeeded: 8, Failed: 9, Unknown: 10,
			},
		},
		{
			name:       "pending tasks enter binding",
			taskCounts: map[api.TaskStatus]int{api.Pending: 2},
			nextStatus: api.Binding,
			want:       scheduling.PodGroupStatus{Phase: scheduling.PodGroupPending, Binding: 2},
		},
		{
			name:       "pipelined tasks are allocated",
			taskCounts: map[api.TaskStatus]int{api.Pipelined: 2},
			nextStatus: api.Allocated,
			want:       scheduling.PodGroupStatus{Phase: scheduling.PodGroupPending, Allocated: 2},
		},
		{
			name:       "bound tasks start running",
			taskCounts: map[api.TaskStatus]int{api.Bound: 2},
			nextStatus: api.Running,
			want:       scheduling.PodGroupStatus{Phase: scheduling.PodGroupRunning, Running: 2},
		},
		{
			name:       "running tasks are released",
			taskCounts: map[api.TaskStatus]int{api.Running: 2},
			nextStatus: api.Releasing,
			want:       scheduling.PodGroupStatus{Phase: scheduling.PodGroupRunning, Releasing: 2},
		},
		{
			name:        "removing all tasks clears every count",
			taskCounts:  mixedTaskCounts,
			removeTasks: true,
			want:        scheduling.PodGroupStatus{Phase: scheduling.PodGroupPending},
		},
		{
			name: "empty podgroup has zero counts",
			want: scheduling.PodGroupStatus{Phase: scheduling.PodGroupPending},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := api.NewJobInfo("test-job")
			job.PodGroup = &api.PodGroup{PodGroup: scheduling.PodGroup{
				Spec: scheduling.PodGroupSpec{MinMember: 1},
			}}
			var tasks []*api.TaskInfo
			for status, count := range tt.taskCounts {
				for i := 0; i < count; i++ {
					nodeName := "node-1"
					if status == api.Pending || status == api.Unknown {
						nodeName = ""
					}
					task := &api.TaskInfo{
						UID: api.TaskID(fmt.Sprintf("%s-%d", status, i)),
						TransactionContext: api.TransactionContext{
							Status: status, NodeName: nodeName,
						},
						Resreq: api.EmptyResource(),
					}
					job.AddTaskInfo(task)
					tasks = append(tasks, task)
				}
			}
			ssn := &Session{}
			job.PodGroup.Status = jobStatus(ssn, job)
			for _, task := range tasks {
				if tt.nextStatus != 0 {
					task.NodeName = "node-1"
					job.UpdateTaskStatus(task, tt.nextStatus)
				}
				if tt.removeTasks {
					job.DeleteTaskInfo(task)
				}
			}
			assert.Equal(t, tt.want, jobStatus(ssn, job))
		})
	}
}

func TestGetPodGroupPhase(t *testing.T) {
	newJob := func(minMember int32, currentPhase scheduling.PodGroupPhase, tasks ...*api.TaskInfo) *api.JobInfo {
		job := api.NewJobInfo("test-job", tasks...)
		job.PodGroup = &api.PodGroup{
			PodGroup: scheduling.PodGroup{
				Spec: scheduling.PodGroupSpec{
					MinMember: minMember,
				},
				Status: scheduling.PodGroupStatus{
					Phase: currentPhase,
				},
			},
		}
		return job
	}
	newTask := func(name string, status api.TaskStatus, nodeName string) *api.TaskInfo {
		return &api.TaskInfo{
			UID: api.TaskID(name),
			TransactionContext: api.TransactionContext{
				Status:   status,
				NodeName: nodeName,
			},
			Resreq: api.EmptyResource(),
		}
	}

	tests := []struct {
		name          string
		job           *api.JobInfo
		unschedulable bool
		expected      scheduling.PodGroupPhase
	}{
		{
			name: "single pod terminating keeps Running",
			job: newJob(1, scheduling.PodGroupRunning,
				newTask("task-1", api.Releasing, "node-1")),
			expected: scheduling.PodGroupRunning,
		},
		{
			name: "multi pod partial terminating keeps Running",
			job: newJob(2, scheduling.PodGroupRunning,
				newTask("task-1", api.Running, "node-1"),
				newTask("task-2", api.Releasing, "node-2")),
			expected: scheduling.PodGroupRunning,
		},
		{
			name: "all pods terminating keeps Running",
			job: newJob(2, scheduling.PodGroupRunning,
				newTask("task-1", api.Releasing, "node-1"),
				newTask("task-2", api.Releasing, "node-2")),
			expected: scheduling.PodGroupRunning,
		},
		{
			name: "never-scheduled pending pod deleted stays Pending",
			job: newJob(2, scheduling.PodGroupPending,
				newTask("task-1", api.Releasing, ""),
				newTask("task-2", api.Pending, "")),
			expected: scheduling.PodGroupPending,
		},
		{
			name: "all scheduled tasks completed",
			job: newJob(2, scheduling.PodGroupRunning,
				newTask("task-1", api.Succeeded, "node-1"),
				newTask("task-2", api.Succeeded, "node-2")),
			expected: scheduling.PodGroupCompleted,
		},
		{
			name:     "completed podgroup with no tasks left keeps Completed",
			job:      newJob(2, scheduling.PodGroupCompleted),
			expected: scheduling.PodGroupCompleted,
		},
		{
			name: "partially deleted completed podgroup keeps Completed",
			job: newJob(2, scheduling.PodGroupCompleted,
				newTask("task-1", api.Succeeded, "node-1")),
			expected: scheduling.PodGroupCompleted,
		},
		{
			name: "completed podgroup with failed remaining task keeps Completed",
			job: newJob(2, scheduling.PodGroupCompleted,
				newTask("task-1", api.Succeeded, "node-1"),
				newTask("task-2", api.Failed, "node-2")),
			expected: scheduling.PodGroupCompleted,
		},
		{
			name: "completed podgroup with remaining running task recomputes",
			job: newJob(2, scheduling.PodGroupCompleted,
				newTask("task-1", api.Succeeded, "node-1"),
				newTask("task-2", api.Running, "node-2")),
			expected: scheduling.PodGroupRunning,
		},
		{
			name: "completed podgroup with new pending task recomputes",
			job: newJob(2, scheduling.PodGroupCompleted,
				newTask("task-1", api.Succeeded, "node-1"),
				newTask("task-2", api.Pending, "")),
			expected: scheduling.PodGroupPending,
		},
		{
			name: "scheduled releasing tasks below minMember fall to Pending",
			job: newJob(2, scheduling.PodGroupRunning,
				newTask("task-1", api.Releasing, "node-1")),
			expected: scheduling.PodGroupPending,
		},
		{
			name: "running and unschedulable is Unknown",
			job: newJob(2, scheduling.PodGroupRunning,
				newTask("task-1", api.Running, "node-1"),
				newTask("task-2", api.Pending, "")),
			unschedulable: true,
			expected:      scheduling.PodGroupUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getPodGroupPhase(tc.job, tc.unschedulable)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestRefreshAllocatedHyperNodeAfterTaskChanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous string
		nodes    []string
		want     string
	}{
		{name: "pod removed", previous: "root", nodes: []string{"node-a"}, want: "a"},
		{name: "pod added", previous: "a", nodes: []string{"node-a", "node-b"}, want: "root"},
		{name: "all pods removed", previous: "root", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hyperNodes := api.HyperNodeInfoMap{}
			for name, tier := range map[string]int{"root": 2, "a": 1, "b": 1} {
				parent := "root"
				if name == "root" {
					parent = ""
				}
				hyperNodes[name] = api.NewHyperNodeInfo(&topologyv1alpha1.HyperNode{
					ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: topologyv1alpha1.HyperNodeSpec{Tier: tier},
				}, api.ParentOpt(parent))
			}
			subJob := &api.SubJobInfo{UID: "sub", Job: "job", AllocatedHyperNode: tc.previous,
				TaskStatusIndex: map[api.TaskStatus]api.TasksMap{api.Allocated: {}},
			}
			for _, node := range tc.nodes {
				task := &api.TaskInfo{UID: api.TaskID(node), TransactionContext: api.TransactionContext{Status: api.Allocated, NodeName: node}}
				subJob.TaskStatusIndex[api.Allocated][task.UID] = task
			}
			job := &api.JobInfo{UID: "job", AllocatedHyperNode: tc.previous, TaskPlacementGeneration: 1,
				SubJobs: map[api.SubJobID]*api.SubJobInfo{subJob.UID: subJob},
			}
			ssn := &Session{HyperNodes: hyperNodes, RealNodesSet: map[string]sets.Set[string]{
				"root": sets.New("node-a", "node-b"), "a": sets.New("node-a"), "b": sets.New("node-b"),
			}, DirtyJobs: sets.New[api.JobID]()}
			ssn.refreshAllocatedHyperNode(job)
			assert.Equal(t, tc.want, job.AllocatedHyperNode)
			assert.Equal(t, tc.want, subJob.AllocatedHyperNode)
			assert.Equal(t, job.TaskPlacementGeneration, job.AllocatedTaskPlacementGeneration)
			assert.True(t, ssn.DirtyJobs.Has(job.UID))
		})
	}
}

func TestEnablePodGroupPlacementOnlyTracksRegisteredJobs(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%t", ready), func(t *testing.T) {
			peer := api.NewJobInfo("peer")
			task := &api.TaskInfo{UID: "task", TransactionContext: api.TransactionContext{Status: api.Running, NodeName: "node"}}
			peer.TaskStatusIndex[api.Running] = api.TasksMap{task.UID: task}
			peer.TaskPlacementGeneration = 1
			unrelated := api.NewJobInfo("unrelated")
			ssn := &Session{
				Jobs: map[api.JobID]*api.JobInfo{peer.UID: peer, unrelated.UID: unrelated},
				HyperNodes: api.HyperNodeInfoMap{"rack": api.NewHyperNodeInfo(&topologyv1alpha1.HyperNode{
					ObjectMeta: metav1.ObjectMeta{Name: "rack"}, Spec: topologyv1alpha1.HyperNodeSpec{Tier: 1},
				})},
				RealNodesSet:              map[string]sets.Set[string]{"rack": sets.New("node")},
				HyperNodesReadyToSchedule: ready,
				HyperNodeGeneration:       1,
				DirtyJobs:                 sets.New[api.JobID](),
			}
			ssn.EnablePodGroupPlacement(nil)
			ssn.EnablePodGroupPlacement(peer)
			ssn.EnablePodGroupPlacement(peer)
			assert.Equal(t, ready, ssn.PodGroupPlacementEnabled(peer.UID))
			assert.False(t, ssn.PodGroupPlacementEnabled(unrelated.UID))
			assert.False(t, ssn.DirtyJobs.Has(unrelated.UID))
			if ready {
				assert.Equal(t, "rack", peer.AllocatedHyperNode)
				assert.Len(t, ssn.podGroupPlacementJobs, 1)
				assert.Equal(t, peer.TaskPlacementGeneration, peer.AllocatedTaskPlacementGeneration)
			} else {
				assert.Empty(t, peer.AllocatedHyperNode)
				assert.Nil(t, ssn.hyperNodeIndex)
			}
		})
	}
}

func TestQueueScope(t *testing.T) {
	queue := func(name, parent string) *api.QueueInfo {
		return api.NewQueueInfo(&scheduling.Queue{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       scheduling.QueueSpec{Parent: parent},
		})
	}
	tests := []struct {
		name   string
		queues map[api.QueueID]*api.QueueInfo
		want   []api.QueueID
	}{
		{
			name:   "returns Job queue",
			queues: map[api.QueueID]*api.QueueInfo{"child": queue("child", "")},
			want:   []api.QueueID{"child"},
		},
		{
			name: "includes ancestor queues",
			queues: map[api.QueueID]*api.QueueInfo{
				"child":  queue("child", "parent"),
				"parent": queue("parent", "root"),
				"root":   queue("root", ""),
			},
			want: []api.QueueID{"child", "parent", "root"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ssn := &Session{Queues: test.queues}
			assert.Equal(t, test.want, ssn.queueScope("child"))
		})
	}
}

func TestQueueReclaimableBy(t *testing.T) {
	notReclaimable := false
	newQueue := func(name, parent string, reclaimable bool) *api.QueueInfo {
		queue := &scheduling.Queue{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       scheduling.QueueSpec{Parent: parent},
		}
		if !reclaimable {
			queue.Spec.Reclaimable = &notReclaimable
		}
		return api.NewQueueInfo(queue)
	}
	newQueues := func(queues ...*api.QueueInfo) map[api.QueueID]*api.QueueInfo {
		m := make(map[api.QueueID]*api.QueueInfo, len(queues))
		for _, q := range queues {
			m[q.UID] = q
		}
		return m
	}

	// root (reclaimable: false, as the scheduler cache creates it)
	// ├── tenant-a (reclaimable: false)
	// │   ├── a1
	// │   └── team-a2
	// │       └── a2
	// └── tenant-b
	//     ├── b1
	//     └── b2 (reclaimable: false)
	//
	// flat has an empty parent, orphan points at a parent that is not in the
	// session, and c1 and c2 point at each other.
	tree := newQueues(
		newQueue("root", "", false),
		newQueue("tenant-a", "root", false),
		newQueue("a1", "tenant-a", true),
		newQueue("team-a2", "tenant-a", true),
		newQueue("a2", "team-a2", true),
		newQueue("tenant-b", "root", true),
		newQueue("b1", "tenant-b", true),
		newQueue("b2", "tenant-b", false),
		newQueue("flat", "", true),
		newQueue("orphan", "gone", true),
		newQueue("c1", "c2", true),
		newQueue("c2", "c1", true),
	)
	noRoot := newQueues(
		newQueue("q1", "", true),
		newQueue("q2", "", false),
	)

	tests := []struct {
		name      string
		queues    map[api.QueueID]*api.QueueInfo
		victim    api.QueueID
		reclaimer api.QueueID
		want      bool
	}{
		{
			name:      "blocks reclaim within the same queue",
			queues:    tree,
			victim:    "a1",
			reclaimer: "a1",
			want:      false,
		},
		{
			name:      "blocks reclaim from outside a non-reclaimable parent",
			queues:    tree,
			victim:    "a1",
			reclaimer: "b1",
			want:      false,
		},
		{
			name:      "blocks reclaim from a deeper queue under a non-reclaimable parent",
			queues:    tree,
			victim:    "a2",
			reclaimer: "b1",
			want:      false,
		},
		{
			name:      "allows reclaim inside a non-reclaimable parent",
			queues:    tree,
			victim:    "a1",
			reclaimer: "a2",
			want:      true,
		},
		{
			name:      "allows a shallower queue to reclaim from a deeper one inside a non-reclaimable parent",
			queues:    tree,
			victim:    "a2",
			reclaimer: "a1",
			want:      true,
		},
		{
			name:      "allows a protected subtree to reclaim from an unprotected one",
			queues:    tree,
			victim:    "b1",
			reclaimer: "a1",
			want:      true,
		},
		{
			name:      "blocks reclaim from a non-reclaimable leaf",
			queues:    tree,
			victim:    "b2",
			reclaimer: "b1",
			want:      false,
		},
		{
			name:      "blocks a queue with an empty parent from reclaiming inside a non-reclaimable parent",
			queues:    tree,
			victim:    "a1",
			reclaimer: "flat",
			want:      false,
		},
		{
			name:      "allows reclaim from a queue with an empty parent",
			queues:    tree,
			victim:    "flat",
			reclaimer: "a1",
			want:      true,
		},
		{
			name:      "allows a queue with an empty parent to reclaim outside a non-reclaimable parent",
			queues:    tree,
			victim:    "b1",
			reclaimer: "flat",
			want:      true,
		},
		{
			name:      "allows the root queue to reclaim outside a non-reclaimable parent",
			queues:    tree,
			victim:    "b1",
			reclaimer: "root",
			want:      true,
		},
		{
			name:      "blocks reclaim when the victim queue is not in the session",
			queues:    tree,
			victim:    "missing",
			reclaimer: "a1",
			want:      false,
		},
		{
			name:      "checks every victim ancestor when the reclaimer queue is not in the session",
			queues:    tree,
			victim:    "a1",
			reclaimer: "missing",
			want:      false,
		},
		{
			name:      "ignores a parent that is not in the session",
			queues:    tree,
			victim:    "orphan",
			reclaimer: "a1",
			want:      true,
		},
		{
			name:      "stops on a cycle",
			queues:    tree,
			victim:    "c1",
			reclaimer: "a1",
			want:      true,
		},
		{
			name:      "only checks the leaf when root is not in the session",
			queues:    noRoot,
			victim:    "q1",
			reclaimer: "q2",
			want:      true,
		},
		{
			name:      "still blocks a non-reclaimable leaf when root is not in the session",
			queues:    noRoot,
			victim:    "q2",
			reclaimer: "q1",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ssn := &Session{Queues: tt.queues}
			assert.Equal(t, tt.want, ssn.QueueReclaimableBy(tt.victim, tt.reclaimer))
		})
	}
}
