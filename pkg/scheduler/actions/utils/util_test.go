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

package utils

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	scheduling "volcano.sh/apis/pkg/apis/scheduling"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
)

const emptyGradientPluginName = "test-empty-gradient"

type emptyGradientPlugin struct{}

func (p *emptyGradientPlugin) Name() string { return emptyGradientPluginName }

func (p *emptyGradientPlugin) OnSessionOpen(ssn *framework.Session) {
	ssn.AddHyperNodeGradientForJobFn(p.Name(), func(*api.JobInfo, *api.HyperNodeInfo, api.SearchPurpose) api.HyperNodeGradientResult {
		return api.HyperNodeGradientResult{}
	})
}

func (p *emptyGradientPlugin) OnSessionClose(*framework.Session) {}

func TestGetCandidateDomains_EmptyGradient_HardTopologyNoFallback(t *testing.T) {
	framework.RegisterPluginBuilder(emptyGradientPluginName, func(framework.Arguments) framework.Plugin {
		return &emptyGradientPlugin{}
	})
	defer framework.CleanupPluginBuilders()

	schedulerCache := &cache.SchedulerCache{
		Nodes:             map[string]*api.NodeInfo{},
		Jobs:              map[api.JobID]*api.JobInfo{},
		Queues:            map[api.QueueID]*api.QueueInfo{},
		HyperNodesInfo:    api.NewHyperNodesInfo(nil),
		InUseNodesInShard: sets.Set[string]{},
	}
	ssn := framework.OpenSession(schedulerCache, []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:                     emptyGradientPluginName,
					EnabledHyperNodeGradient: boolPtr(true),
				},
			},
		},
	}, nil)
	defer framework.CloseSession(ssn)

	ssn.HyperNodes = map[string]*api.HyperNodeInfo{
		framework.ClusterTopHyperNode: {Name: framework.ClusterTopHyperNode},
	}

	highestTierAllowed := 1
	job := &api.JobInfo{
		NetworkTopology: &scheduling.NetworkTopologySpec{
			Mode:               scheduling.HardNetworkTopologyMode,
			HighestTierAllowed: &highestTierAllowed,
		},
	}

	domains := GetCandidateDomains(ssn, job, 8)
	assert.Empty(t, domains)
}

func TestGetCandidateDomains_EmptyGradient_HardPodGroupAntiAffinityNoFallback(t *testing.T) {
	framework.RegisterPluginBuilder(emptyGradientPluginName, func(framework.Arguments) framework.Plugin {
		return &emptyGradientPlugin{}
	})
	defer framework.CleanupPluginBuilders()

	schedulerCache := &cache.SchedulerCache{
		Nodes:             map[string]*api.NodeInfo{},
		Jobs:              map[api.JobID]*api.JobInfo{},
		Queues:            map[api.QueueID]*api.QueueInfo{},
		HyperNodesInfo:    api.NewHyperNodesInfo(nil),
		InUseNodesInShard: sets.Set[string]{},
	}
	ssn := framework.OpenSession(schedulerCache, []conf.Tier{{Plugins: []conf.PluginOption{{
		Name:                     emptyGradientPluginName,
		EnabledHyperNodeGradient: boolPtr(true),
	}}}}, nil)
	defer framework.CloseSession(ssn)

	ssn.HyperNodes = map[string]*api.HyperNodeInfo{
		framework.ClusterTopHyperNode: {Name: framework.ClusterTopHyperNode},
	}
	tier := int32(1)
	job := &api.JobInfo{PodGroup: &api.PodGroup{PodGroup: scheduling.PodGroup{
		Spec: scheduling.PodGroupSpec{TopologyAffinity: &scheduling.TopologyAffinitySpec{
			PodGroupAntiAffinity: &scheduling.PodGroupAntiAffinity{Required: []scheduling.PodGroupAffinityTerm{{
				PodGroupSelector: &metav1.LabelSelector{},
				TopologyTier:     &tier,
			}}},
		}},
	}}}

	domains := GetCandidateDomains(ssn, job, 8)
	assert.Empty(t, domains, "required PodGroup anti-affinity must not fall back to the cluster root")
}

func TestGetCandidateDomains_EmptyGradient_NonHardTopologyFallbackToRoot(t *testing.T) {
	framework.RegisterPluginBuilder(emptyGradientPluginName, func(framework.Arguments) framework.Plugin {
		return &emptyGradientPlugin{}
	})
	defer framework.CleanupPluginBuilders()

	schedulerCache := &cache.SchedulerCache{
		Nodes:             map[string]*api.NodeInfo{},
		Jobs:              map[api.JobID]*api.JobInfo{},
		Queues:            map[api.QueueID]*api.QueueInfo{},
		HyperNodesInfo:    api.NewHyperNodesInfo(nil),
		InUseNodesInShard: sets.Set[string]{},
	}
	ssn := framework.OpenSession(schedulerCache, []conf.Tier{
		{
			Plugins: []conf.PluginOption{
				{
					Name:                     emptyGradientPluginName,
					EnabledHyperNodeGradient: boolPtr(true),
				},
			},
		},
	}, nil)
	defer framework.CloseSession(ssn)

	ssn.HyperNodes = map[string]*api.HyperNodeInfo{
		framework.ClusterTopHyperNode: {Name: framework.ClusterTopHyperNode},
	}

	domains := GetCandidateDomains(ssn, &api.JobInfo{}, 8)
	assert.Equal(t, []string{framework.ClusterTopHyperNode}, domains)
}

func boolPtr(v bool) *bool { return &v }

// TestApplySubJobNominations_SetsNominationAndMarksJobDirty asserts the helper
// both pins each SubJob's NominatedHyperNode and marks the job dirty so the
// cache writeback path persists the pin into the next scheduling cycle.
func TestApplySubJobNominations_SetsNominationAndMarksJobDirty(t *testing.T) {
	jobID := api.JobID("ns/job")
	subA := api.SubJobID("sub-a")
	subB := api.SubJobID("sub-b")
	job := &api.JobInfo{
		UID: jobID,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			subA: {UID: subA, Job: jobID},
			subB: {UID: subB, Job: jobID},
		},
	}
	ssn := &framework.Session{DirtyJobs: sets.New[api.JobID]()}

	ApplySubJobNominations(ssn, job, map[api.SubJobID]string{
		subA: "hn-a",
		subB: "hn-b",
	})

	assert.False(t, job.SubJobs[subA].NominatedAt.IsZero())
	// Use a fixed timestamp to make any renewal observable without sleeping.
	first := time.Unix(10, 0)
	job.SubJobs[subA].NominatedAt = first
	snapshot := &api.SubJobInfo{}
	snapshot.CloneStatusFrom(job.SubJobs[subA])
	assert.Equal(t, first, snapshot.NominatedAt)
	ApplySubJobNominations(ssn, job, map[api.SubJobID]string{subA: "hn-a"})
	assert.Equal(t, first, job.SubJobs[subA].NominatedAt, "reuse must not renew the nomination")
	assert.Equal(t, "hn-a", job.SubJobs[subA].NominatedHyperNode)
	assert.Equal(t, "hn-b", job.SubJobs[subB].NominatedHyperNode)
	ApplySubJobNominations(ssn, job, map[api.SubJobID]string{subA: "hn-c"})
	assert.Equal(t, "hn-c", job.SubJobs[subA].NominatedHyperNode)
	assert.True(t, job.SubJobs[subA].NominatedAt.After(first))
	assert.True(t, ssn.DirtyJobs.Has(jobID),
		"job must be marked dirty so cache.updateJobInfo propagates NominatedHyperNode")
}

// TestApplySubJobNominations_EmptyHyperNodeSkipped ensures empty entries do
// not overwrite an existing pin or mark the job dirty by themselves.
func TestApplySubJobNominations_EmptyHyperNodeSkipped(t *testing.T) {
	jobID := api.JobID("ns/job")
	sub := api.SubJobID("sub-a")
	job := &api.JobInfo{
		UID: jobID,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			sub: {UID: sub, Job: jobID, NominatedHyperNode: "existing"},
		},
	}
	ssn := &framework.Session{DirtyJobs: sets.New[api.JobID]()}

	ApplySubJobNominations(ssn, job, map[api.SubJobID]string{sub: ""})

	assert.Equal(t, "existing", job.SubJobs[sub].NominatedHyperNode,
		"empty hyperNode entry must not overwrite an existing nomination")
	assert.False(t, ssn.DirtyJobs.Has(jobID),
		"no-op application must not mark the job dirty")
}

// TestApplySubJobNominations_NilSessionDoesNotPanic guards the helper from
// callers (e.g. legacy tests) that don't pass a session.
func TestApplySubJobNominations_NilSessionDoesNotPanic(t *testing.T) {
	jobID := api.JobID("ns/job")
	sub := api.SubJobID("sub-a")
	job := &api.JobInfo{
		UID: jobID,
		SubJobs: map[api.SubJobID]*api.SubJobInfo{
			sub: {UID: sub, Job: jobID},
		},
	}
	assert.NotPanics(t, func() {
		ApplySubJobNominations(nil, job, map[api.SubJobID]string{sub: "hn"})
	})
	assert.Equal(t, "hn", job.SubJobs[sub].NominatedHyperNode)
}
