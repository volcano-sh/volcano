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
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
)

// newTestNode returns a node with real allocatable CPU, so adding tasks to it reduces its idle.
func newTestNode(name string, milliCPU int64) *api.NodeInfo {
	capacity := v1.ResourceList{
		v1.ResourceCPU:  *resource.NewMilliQuantity(milliCPU, resource.DecimalSI),
		v1.ResourcePods: *resource.NewQuantity(110, resource.DecimalSI),
	}
	return api.NewNodeInfo(&v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     v1.NodeStatus{Capacity: capacity, Allocatable: capacity},
	})
}

// addVictims places running 1000m tasks of victimJobID on node.
func addVictims(t *testing.T, node *api.NodeInfo, victimJobID api.JobID, names ...string) []*api.TaskInfo {
	t.Helper()
	victims := make([]*api.TaskInfo, 0, len(names))
	for _, name := range names {
		v := makeTask(victimJobID, name)
		v.Status = api.Running
		v.NodeName = node.Name
		v.Preemptable = true
		assert.NoError(t, node.AddTask(v))
		victims = append(victims, v)
	}
	return victims
}

// fullNodeWithVictims builds a node packed by nVictims running tasks (1000m each) so its
// idle is zero, plus the victim JobInfo and the tasks (sorted by name for stable order).
func fullNodeWithVictims(t *testing.T, victimJobID api.JobID, nVictims int) (*api.NodeInfo, *api.JobInfo, []*api.TaskInfo) {
	t.Helper()
	node := newTestNode("n1", int64(1000*nVictims))
	names := make([]string, 0, nVictims)
	for i := 0; i < nVictims; i++ {
		names = append(names, "v"+string(rune('1'+i)))
	}
	victims := addVictims(t, node, victimJobID, names...)
	return node, api.NewJobInfo(victimJobID, victims...), victims
}

// makeTaskWithCPU returns a pending task requesting milliCPU.
func makeTaskWithCPU(jobID api.JobID, name string, milliCPU float64) *api.TaskInfo {
	task := makeTask(jobID, name)
	task.Resreq = (&api.Resource{MilliCPU: milliCPU}).Clone()
	task.InitResreq = task.Resreq.Clone()
	return task
}

// evictedNames returns the names of victims whose status the committed statement set to Releasing.
func evictedNames(victimJob *api.JobInfo) []string {
	names := []string{}
	for _, task := range victimJob.TaskStatusIndex[api.Releasing] {
		names = append(names, task.Name)
	}
	sort.Strings(names)
	return names
}

// TestSelectMinimalVictimsAndPlan_TrimsToMinimalPrefix is the regression test for
// volcano-sh/volcano#5984 / #5994: a preemptor/reclaimer that needs only one victim pod
// must not cause the whole SAFE bundle to be evicted.
func TestSelectMinimalVictimsAndPlan_TrimsToMinimalPrefix(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/needs-one")
	job := api.NewJobInfo(jobID, makeTask(jobID, "t1")) // one pending task, 1000m

	victimJobID := api.JobID("ns/victim")
	node, victimJob, victims := fullNodeWithVictims(t, victimJobID, 3) // 3-pod SAFE bundle

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: map[string]*api.NodeInfo{node.Name: node},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{node})

	bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{bundle},
		api.EmptyResource(), &api.Resource{MilliCPU: 1000}, "test", true)

	assert.True(t, ok, "expected a nomination plan to be committed")
	// 1 evict + 1 pipeline == 2 operations. The bug would evict all 3 victims (4 operations).
	assert.Equal(t, 2, len(stmt.Operations()), "only the single sufficient victim should be evicted")
}

// TestSelectMinimalVictimsAndPlan_ConsumesEntireSafeBundleWhenNeeded verifies the trim does
// not under-select: when the demand needs every SAFE task, all of them are evicted.
func TestSelectMinimalVictimsAndPlan_ConsumesEntireSafeBundleWhenNeeded(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/needs-three")
	job := api.NewJobInfo(jobID, makeTask(jobID, "t1"), makeTask(jobID, "t2"), makeTask(jobID, "t3"))

	victimJobID := api.JobID("ns/victim")
	node, victimJob, victims := fullNodeWithVictims(t, victimJobID, 3)

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: map[string]*api.NodeInfo{node.Name: node},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{node})

	bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{bundle},
		api.EmptyResource(), &api.Resource{MilliCPU: 3000}, "test", true)

	assert.True(t, ok)
	// 3 evict + 3 pipeline == 6 operations.
	assert.Equal(t, 6, len(stmt.Operations()), "all victims should be evicted when the demand requires them")
}

// TestSelectMinimalVictimsAndPlan_WholeBundleConsumedIntact verifies a WHOLE bundle (tasks
// at the gang minimum) is all-or-nothing: it is never trimmed to a partial prefix, since
// evicting only some of them would break the victim's gang without fully clearing the job.
func TestSelectMinimalVictimsAndPlan_WholeBundleConsumedIntact(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/needs-one")
	job := api.NewJobInfo(jobID, makeTask(jobID, "t1")) // one pending task, 1000m

	victimJobID := api.JobID("ns/victim")
	node, victimJob, victims := fullNodeWithVictims(t, victimJobID, 3)

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: map[string]*api.NodeInfo{node.Name: node},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{node})

	// A WHOLE bundle: even though 1000m (one task) covers the demand by resources, the
	// bundle must be consumed intact.
	bundle := &Bundle{Type: BundleWhole, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{bundle},
		api.EmptyResource(), &api.Resource{MilliCPU: 1000}, "test", true)

	assert.True(t, ok)
	// All 3 victims evicted (3 evict + 1 pipeline == 4). A partial-prefix bug would give 2.
	assert.Equal(t, 4, len(stmt.Operations()), "a WHOLE bundle must be consumed intact, not trimmed to a prefix")
}

// TestSelectMinimalVictimsAndPlan_SafeThenWholeConsumesWholeIntact covers a mixed run: a SAFE
// bundle that is insufficient on its own, followed by a WHOLE bundle. The SAFE bundle is taken
// whole and the WHOLE bundle, being all-or-nothing, is also consumed in full rather than
// trimmed to the single task that would nominally cover the remaining demand.
func TestSelectMinimalVictimsAndPlan_SafeThenWholeConsumesWholeIntact(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/needs-three")
	job := api.NewJobInfo(jobID, makeTask(jobID, "t1"), makeTask(jobID, "t2"), makeTask(jobID, "t3")) // 3000m demand

	victimJobID := api.JobID("ns/victim")
	node, victimJob, victims := fullNodeWithVictims(t, victimJobID, 5) // 5 x 1000m on the node

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: map[string]*api.NodeInfo{node.Name: node},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{node})

	safe := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims[:2], LocalRes: sumTasks(victims[:2]), GlobalRes: api.EmptyResource()}
	whole := &Bundle{Type: BundleWhole, Job: victimJob, Tasks: victims[2:], LocalRes: sumTasks(victims[2:]), GlobalRes: api.EmptyResource()}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{safe, whole},
		api.EmptyResource(), &api.Resource{MilliCPU: 3000}, "test", true)

	assert.True(t, ok)
	// SAFE (2 tasks = 2000m) alone < 3000m, so the WHOLE bundle is entered; consumed intact it
	// evicts all 3 of its tasks. Total 5 evict + 3 pipeline == 8. Trimming the WHOLE bundle to
	// one task would give 3 evict + 3 pipeline == 6.
	assert.Equal(t, 8, len(stmt.Operations()), "WHOLE bundle must be consumed intact even after a SAFE bundle")
}

// TestSelectMinimalVictimsAndPlan_InfeasibleReturnsFalse verifies no plan is committed when
// even the whole bundle cannot satisfy the demand.
func TestSelectMinimalVictimsAndPlan_InfeasibleReturnsFalse(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/needs-too-much")
	job := api.NewJobInfo(jobID, makeTask(jobID, "t1"))

	victimJobID := api.JobID("ns/victim")
	node, victimJob, victims := fullNodeWithVictims(t, victimJobID, 1)

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: map[string]*api.NodeInfo{node.Name: node},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{node})

	bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{bundle},
		api.EmptyResource(), &api.Resource{MilliCPU: 5000}, "test", true)

	assert.False(t, ok)
	assert.Equal(t, 0, len(stmt.Operations()))
}

// spreadVictimsCase builds one victim job whose 1000m tasks are spread over several nodes,
// returned in the order given, plus a pending job with one task of needMilliCPU.
func spreadVictimsCase(t *testing.T, needMilliCPU float64, nodeCPU map[string]int64, placement [][2]string) (*framework.Session, *api.JobInfo, *api.JobInfo, *api.HyperNodeInfo, []*api.TaskInfo) {
	t.Helper()
	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", needMilliCPU))

	victimJobID := api.JobID("ns/victim")
	nodes := map[string]*api.NodeInfo{}
	nodeList := []*api.NodeInfo{}
	for name, cpu := range nodeCPU {
		nodes[name] = newTestNode(name, cpu)
		nodeList = append(nodeList, nodes[name])
	}
	victims := []*api.TaskInfo{}
	for _, p := range placement {
		victims = append(victims, addVictims(t, nodes[p[1]], victimJobID, p[0])...)
	}
	victimJob := api.NewJobInfo(victimJobID, victims...)

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: nodes,
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, nodeList)
	return ssn, job, victimJob, hn, victims
}

// countSimulations wraps buildPlanFn to count calls; fail, if set, rejects matching victim sets.
func countSimulations(t *testing.T, fail func(victims []*api.TaskInfo) bool) *int {
	t.Helper()
	calls := 0
	orig := buildPlanFn
	buildPlanFn = func(ssn *framework.Session, queue *api.QueueInfo, job *api.JobInfo, hn *api.HyperNodeInfo, victims []*api.TaskInfo, reason string, enablePredCache bool) (*framework.Statement, map[api.SubJobID]string, bool) {
		calls++
		if fail != nil && fail(victims) {
			return nil, nil, false
		}
		return orig(ssn, queue, job, hn, victims, reason, enablePredCache)
	}
	t.Cleanup(func() { buildPlanFn = orig })
	return &calls
}

// TestSelectMinimalVictimsAndPlan_WidensThenDropsVictimsOffPlacedNode covers the multi-node case:
// the domain-wide resource gate is met before the job fits on any node, so the prefix widens
// until a node has room; victims on the other node are then dropped.
func TestSelectMinimalVictimsAndPlan_WidensThenDropsVictimsOffPlacedNode(t *testing.T) {
	ensureServerOptsForTest()
	// n1 and n2 have 2 CPU each; victims are ordered a(n1), b(n2), c(n1), d(n2). The 2000m
	// task needs a whole node: after a and b the total is 2000m but no node fits, after c n1 fits.
	ssn, job, victimJob, hn, victims := spreadVictimsCase(t, 2000,
		map[string]int64{"n1": 2000, "n2": 2000},
		[][2]string{{"a", "n1"}, {"b", "n2"}, {"c", "n1"}, {"d", "n2"}})
	bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{bundle},
		api.EmptyResource(), &api.Resource{MilliCPU: 2000}, "test", true)

	assert.True(t, ok)
	assert.Equal(t, []string{"a", "c"}, evictedNames(victimJob), "b on n2 does not help the job placed on n1")
}

// TestSelectMinimalVictimsAndPlan_KeepsOriginalWhenPrunedSetDoesNotPlace verifies the pruned
// set is committed only if it still places the job.
func TestSelectMinimalVictimsAndPlan_KeepsOriginalWhenPrunedSetDoesNotPlace(t *testing.T) {
	ensureServerOptsForTest()
	ssn, job, victimJob, hn, victims := spreadVictimsCase(t, 2000,
		map[string]int64{"n1": 2000, "n2": 2000},
		[][2]string{{"a", "n1"}, {"b", "n2"}, {"c", "n1"}, {"d", "n2"}})
	bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}
	// Pretend the pruned set [a c] does not place (e.g. a cross-node constraint).
	countSimulations(t, func(v []*api.TaskInfo) bool { return len(v) == 2 && v[0].Name == "a" && v[1].Name == "c" })

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, []*Bundle{bundle},
		api.EmptyResource(), &api.Resource{MilliCPU: 2000}, "test", true)

	assert.True(t, ok)
	assert.Equal(t, []string{"a", "b", "c"}, evictedNames(victimJob))
}

// TestSelectMinimalVictimsAndPlan_SearchesBoundaryBundleInLogSimulations verifies the boundary
// bundle is searched with a bounded number of simulations rather than one per task, while the
// selected victims stay the minimal placing prefix.
func TestSelectMinimalVictimsAndPlan_SearchesBoundaryBundleInLogSimulations(t *testing.T) {
	ensureServerOptsForTest()
	// 10 nodes with 4 CPU each hold 40 one-CPU victims placed round-robin, so node n0 holds
	// v00, v10, v20 and v30. Resources cover 4000m after 4 victims, but a whole node is first
	// free after v30.
	nodeCPU := map[string]int64{}
	var placement [][2]string
	for n := 0; n < 10; n++ {
		nodeCPU[fmt.Sprintf("n%d", n)] = 4000
	}
	for v := 0; v < 40; v++ {
		placement = append(placement, [2]string{fmt.Sprintf("v%02d", v), fmt.Sprintf("n%d", v%10)})
	}

	tests := []struct {
		name           string
		needMilliCPU   float64
		wantOK         bool
		wantEvicted    []string
		maxSimulations int
	}{
		{
			name:           "job fits once a whole node is free",
			needMilliCPU:   4000,
			wantOK:         true,
			wantEvicted:    []string{"v00", "v10", "v20", "v30"},
			maxSimulations: 9,
		},
		{
			name:           "job fits on no node",
			needMilliCPU:   5000,
			maxSimulations: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ssn, job, victimJob, hn, victims := spreadVictimsCase(t, tt.needMilliCPU, nodeCPU, placement)
			bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: victims, LocalRes: sumTasks(victims), GlobalRes: api.EmptyResource()}
			calls := countSimulations(t, nil)

			_, ok := SelectMinimalVictimsAndPlan(ssn, framework.NewStatement(ssn), nil, job, hn, []*Bundle{bundle},
				api.EmptyResource(), &api.Resource{MilliCPU: tt.needMilliCPU}, "test", true)

			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantEvicted, evictedNames(victimJob))
			}
			assert.LessOrEqual(t, *calls, tt.maxSimulations)
		})
	}
}

// TestSelectMinimalVictimsAndPlan_ReprievesSameNodeRedundantBundles covers the gap
// off-node pruning cannot reach: small bundles on the placed node itself are selected
// first, then a later WHOLE bundle on the same node is sufficient on its own, so the
// small bundles must be reprieved instead of evicted.
func TestSelectMinimalVictimsAndPlan_ReprievesSameNodeRedundantBundles(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 4000))

	node := newTestNode("n1", 12000)
	small1ID := api.JobID("ns/small-1")
	small2ID := api.JobID("ns/small-2")
	bigID := api.JobID("ns/big")
	fillerID := api.JobID("ns/filler")
	small1Tasks := addVictims(t, node, small1ID, "s1")
	small2Tasks := addVictims(t, node, small2ID, "s2")
	bigTasks := addVictims(t, node, bigID, "b1", "b2", "b3", "b4")
	filler := makeTaskWithCPU(fillerID, "f1", 6000)
	filler.Status = api.Running
	filler.NodeName = node.Name
	assert.NoError(t, node.AddTask(filler))

	small1Job := api.NewJobInfo(small1ID, small1Tasks...)
	small2Job := api.NewJobInfo(small2ID, small2Tasks...)
	bigJob := api.NewJobInfo(bigID, bigTasks...)
	fillerJob := api.NewJobInfo(fillerID, filler)

	ssn := &framework.Session{
		Jobs: map[api.JobID]*api.JobInfo{
			jobID: job, small1ID: small1Job, small2ID: small2Job, bigID: bigJob, fillerID: fillerJob,
		},
		Nodes: map[string]*api.NodeInfo{node.Name: node},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{node})

	bundles := []*Bundle{
		{Type: BundleSafe, Job: small1Job, Tasks: small1Tasks, LocalRes: sumTasks(small1Tasks), GlobalRes: api.EmptyResource()},
		{Type: BundleSafe, Job: small2Job, Tasks: small2Tasks, LocalRes: sumTasks(small2Tasks), GlobalRes: api.EmptyResource()},
		{Type: BundleWhole, Job: bigJob, Tasks: bigTasks, LocalRes: sumTasks(bigTasks), GlobalRes: api.EmptyResource()},
	}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, bundles,
		api.EmptyResource(), &api.Resource{MilliCPU: 4000}, "test", true)

	assert.True(t, ok)
	assert.Equal(t, []string{"b1", "b2", "b3", "b4"}, evictedNames(bigJob))
	assert.Empty(t, evictedNames(small1Job), "redundant same-node bundle should be reprieved")
	assert.Empty(t, evictedNames(small2Job), "redundant same-node bundle should be reprieved")
}

// TestSelectMinimalVictimsAndPlan_PrunesOffNodeBeforeReprieve is the regression
// test for the review case where reprieve ran before off-node pruning: a
// same-node redundant bundle selected first, then eight off-node bundles, then
// a sufficient large bundle. Reprieve-first spent all 8 attempts on the
// off-node bundles and still evicted the same-node bundle; pruning first drops
// the off-node bundles in one simulation and reprieve then drops the
// same-node bundle.
func TestSelectMinimalVictimsAndPlan_PrunesOffNodeBeforeReprieve(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 4000))

	jobs := map[api.JobID]*api.JobInfo{jobID: job}
	nodes := map[string]*api.NodeInfo{}
	nodeList := []*api.NodeInfo{}
	addNode := func(name string, milliCPU int64) *api.NodeInfo {
		n := newTestNode(name, milliCPU)
		nodes[name] = n
		nodeList = append(nodeList, n)
		return n
	}
	bundleFor := func(id api.JobID, tasks []*api.TaskInfo) *Bundle {
		j := api.NewJobInfo(id, tasks...)
		jobs[id] = j
		return &Bundle{Type: BundleWhole, Job: j, Tasks: tasks, LocalRes: sumTasks(tasks), GlobalRes: api.EmptyResource()}
	}

	bigNode := addNode("n-big", 8000)
	sameID := api.JobID("ns/same-node")
	sameTasks := addVictims(t, bigNode, sameID, "s1")
	bigID := api.JobID("ns/big")
	bigTasks := addVictims(t, bigNode, bigID, "b1", "b2", "b3", "b4")
	fillerID := api.JobID("ns/filler")
	filler := makeTaskWithCPU(fillerID, "f1", 3000)
	filler.Status = api.Running
	filler.NodeName = bigNode.Name
	assert.NoError(t, bigNode.AddTask(filler))
	jobs[fillerID] = api.NewJobInfo(fillerID, filler)

	bundles := []*Bundle{bundleFor(sameID, sameTasks)}
	offJobs := []*api.JobInfo{}
	for i := 0; i < 8; i++ {
		offNode := addNode(fmt.Sprintf("n-off-%d", i), 1000)
		offID := api.JobID(fmt.Sprintf("ns/off-%d", i))
		offTasks := addVictims(t, offNode, offID, fmt.Sprintf("o%d", i))
		b := bundleFor(offID, offTasks)
		offJobs = append(offJobs, b.Job)
		bundles = append(bundles, b)
	}
	bigBundle := bundleFor(bigID, bigTasks)
	bundles = append(bundles, bigBundle)
	sameJob := jobs[sameID]

	ssn := &framework.Session{Jobs: jobs, Nodes: nodes}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, nodeList)

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, bundles,
		api.EmptyResource(), &api.Resource{MilliCPU: 4000}, "test", true)

	assert.True(t, ok)
	assert.Equal(t, []string{"b1", "b2", "b3", "b4"}, evictedNames(bigBundle.Job))
	assert.Empty(t, evictedNames(sameJob), "same-node redundant bundle must be reprieved, not starved by off-node bundles")
	for _, offJob := range offJobs {
		assert.Empty(t, evictedNames(offJob), "off-node bundle must be pruned")
	}
}

// TestSelectMinimalVictimsAndPlan_PruneKeepsSafeVictimsWithRetainedWholeBundle
// covers a victim job at minAvailable=2 with its WHOLE bundle on the placed node
// and its SAFE bundle on another node. Pruning must not spare the SAFE victim
// while evicting the WHOLE bundle, because that would leave the job with one
// surviving task, below its minimum.
func TestSelectMinimalVictimsAndPlan_PruneKeepsSafeVictimsWithRetainedWholeBundle(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 2000))

	victimJobID := api.JobID("ns/victim")
	placedNode := newTestNode("n-placed", 2000)
	offNode := newTestNode("n-off", 1000)
	wholeTasks := addVictims(t, placedNode, victimJobID, "w1", "w2")
	safeTasks := addVictims(t, offNode, victimJobID, "s1")
	victimJob := api.NewJobInfo(victimJobID, append(append([]*api.TaskInfo(nil), wholeTasks...), safeTasks...)...)
	victimJob.MinAvailable = 2

	ssn := &framework.Session{
		Jobs:  map[api.JobID]*api.JobInfo{jobID: job, victimJobID: victimJob},
		Nodes: map[string]*api.NodeInfo{placedNode.Name: placedNode, offNode.Name: offNode},
	}
	hn := testDomainHyperNode(ssn, framework.ClusterTopHyperNode, []*api.NodeInfo{placedNode, offNode})
	bundles := []*Bundle{
		{Type: BundleSafe, Job: victimJob, Tasks: safeTasks, LocalRes: sumTasks(safeTasks), GlobalRes: api.EmptyResource()},
		{Type: BundleWhole, Job: victimJob, Tasks: wholeTasks, LocalRes: sumTasks(wholeTasks), GlobalRes: sumTasks(append(append([]*api.TaskInfo(nil), wholeTasks...), safeTasks...))},
	}

	stmt := framework.NewStatement(ssn)
	_, ok := SelectMinimalVictimsAndPlan(ssn, stmt, nil, job, hn, bundles,
		api.EmptyResource(), &api.Resource{MilliCPU: 2000}, "test", true)

	assert.True(t, ok)
	assert.Equal(t, []string{"s1", "w1", "w2"}, evictedNames(victimJob),
		"the off-node SAFE victim must stay evicted with its job's retained WHOLE bundle")
}

// TestReprieveRedundantBundles_AttemptCapAndPriorityOrder verifies reprieve
// runs at most maxReprieveAttempts simulations and tries bundles in reverse
// selection order, so later-selected (higher-priority) victims are reprieved
// before earlier-selected (lower-priority) ones.
func TestReprieveRedundantBundles_AttemptCapAndPriorityOrder(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 1000))

	const nBundles = 12
	selected := make([]selectedBundle, 0, nBundles)
	for i := 0; i < nBundles; i++ {
		victimID := api.JobID(fmt.Sprintf("ns/victim-%02d", i))
		task := makeTaskWithCPU(victimID, fmt.Sprintf("v%02d", i), 1000)
		victimJob := api.NewJobInfo(victimID, task)
		victimJob.Priority = int32(i) // selection order is ascending priority
		bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: []*api.TaskInfo{task}, LocalRes: sumTasks([]*api.TaskInfo{task}), GlobalRes: api.EmptyResource()}
		selected = append(selected, selectedBundle{bundle: bundle, tasks: bundle.Tasks})
	}

	orig := buildPlanFn
	var removedOrder []string
	previouslyPresent := map[string]bool{}
	for i := 0; i < nBundles; i++ {
		previouslyPresent[fmt.Sprintf("v%02d", i)] = true
	}
	buildPlanFn = func(ssn *framework.Session, queue *api.QueueInfo, j *api.JobInfo, hn *api.HyperNodeInfo, victims []*api.TaskInfo, reason string, enablePredCache bool) (*framework.Statement, map[api.SubJobID]string, bool) {
		present := map[string]bool{}
		for _, v := range victims {
			present[v.Name] = true
		}
		for name := range previouslyPresent {
			if !present[name] {
				removedOrder = append(removedOrder, name)
			}
		}
		previouslyPresent = present
		return &framework.Statement{}, nil, true
	}
	t.Cleanup(func() { buildPlanFn = orig })

	victims, _, _ := reprieveRedundantBundles(nil, nil, job, nil, api.EmptyResource(),
		&api.Resource{MilliCPU: 1000}, selected, &framework.Statement{}, nil, "test", true)

	assert.Len(t, removedOrder, maxReprieveAttempts, "reprieve must stop at the attempt cap")
	// Reverse selection order starting from the second last bundle: v10 down to v03.
	for i, name := range removedOrder {
		assert.Equal(t, fmt.Sprintf("v%02d", nBundles-2-i), name)
	}
	remaining := []string{}
	for _, v := range victims {
		remaining = append(remaining, v.Name)
	}
	assert.Equal(t, []string{"v00", "v01", "v02", "v11"}, remaining,
		"cap leaves the earliest bundles and the proven-necessary last bundle evicted")
}

// TestReprieveRedundantBundles_FailedSimulationsCountTowardAttemptCap verifies
// that unsuccessful simulations consume the same bounded attempt budget as
// successful reprieves and leave the selected victims unchanged.
func TestReprieveRedundantBundles_FailedSimulationsCountTowardAttemptCap(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 1000))

	const nBundles = 12
	selected := make([]selectedBundle, 0, nBundles)
	for i := 0; i < nBundles; i++ {
		victimID := api.JobID(fmt.Sprintf("ns/victim-%02d", i))
		task := makeTaskWithCPU(victimID, fmt.Sprintf("v%02d", i), 1000)
		victimJob := api.NewJobInfo(victimID, task)
		bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: []*api.TaskInfo{task}, LocalRes: sumTasks([]*api.TaskInfo{task}), GlobalRes: api.EmptyResource()}
		selected = append(selected, selectedBundle{bundle: bundle, tasks: bundle.Tasks})
	}

	orig := buildPlanFn
	simulations := 0
	buildPlanFn = func(ssn *framework.Session, queue *api.QueueInfo, j *api.JobInfo, hn *api.HyperNodeInfo, victims []*api.TaskInfo, reason string, enablePredCache bool) (*framework.Statement, map[api.SubJobID]string, bool) {
		simulations++
		return nil, nil, false
	}
	t.Cleanup(func() { buildPlanFn = orig })

	victims, _, _ := reprieveRedundantBundles(nil, nil, job, nil, api.EmptyResource(),
		&api.Resource{MilliCPU: 1000}, selected, &framework.Statement{}, nil, "test", true)

	assert.Equal(t, maxReprieveAttempts, simulations)
	assert.Len(t, victims, nBundles)
}

// TestReprieveRedundantBundles_SafeAfterWholeReprieved verifies the same-job
// WHOLE count is updated after a successful reprieve, so the job's SAFE bundle
// can be reprieved once its WHOLE bundle is no longer evicted.
func TestReprieveRedundantBundles_SafeAfterWholeReprieved(t *testing.T) {
	ensureServerOptsForTest()

	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 1000))

	victimJobID := api.JobID("ns/victim")
	safeTask := makeTaskWithCPU(victimJobID, "s1", 1000)
	wholeTask := makeTaskWithCPU(victimJobID, "w1", 1000)
	victimJob := api.NewJobInfo(victimJobID, safeTask, wholeTask)
	lastJobID := api.JobID("ns/last")
	lastTask := makeTaskWithCPU(lastJobID, "last", 1000)
	lastJob := api.NewJobInfo(lastJobID, lastTask)
	selected := []selectedBundle{
		{bundle: &Bundle{Type: BundleSafe, Job: victimJob, Tasks: []*api.TaskInfo{safeTask}}, tasks: []*api.TaskInfo{safeTask}},
		{bundle: &Bundle{Type: BundleWhole, Job: victimJob, Tasks: []*api.TaskInfo{wholeTask}}, tasks: []*api.TaskInfo{wholeTask}},
		{bundle: &Bundle{Type: BundleWhole, Job: lastJob, Tasks: []*api.TaskInfo{lastTask}}, tasks: []*api.TaskInfo{lastTask}},
	}

	orig := buildPlanFn
	buildPlanFn = func(ssn *framework.Session, queue *api.QueueInfo, j *api.JobInfo, hn *api.HyperNodeInfo, victims []*api.TaskInfo, reason string, enablePredCache bool) (*framework.Statement, map[api.SubJobID]string, bool) {
		return &framework.Statement{}, nil, true
	}
	t.Cleanup(func() { buildPlanFn = orig })

	victims, _, _ := reprieveRedundantBundles(nil, nil, job, nil, api.EmptyResource(),
		&api.Resource{MilliCPU: 1000}, selected, &framework.Statement{}, nil, "test", true)

	assert.Len(t, victims, 1)
	assert.Equal(t, "last", victims[0].Name)
}

// BenchmarkReprieveRedundantBundlesRequiredBundles measures the aggregate
// pre-check when every bundle is required, so no simulation runs. The running
// total, same-job WHOLE lookup, and candidate construction must keep this
// linear in the number of bundles.
func BenchmarkReprieveRedundantBundlesRequiredBundles(b *testing.B) {
	jobID := api.JobID("ns/preemptor")
	job := api.NewJobInfo(jobID, makeTaskWithCPU(jobID, "p1", 1000))
	for _, nBundles := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("bundles=%d", nBundles), func(b *testing.B) {
			selected := make([]selectedBundle, 0, nBundles)
			for i := 0; i < nBundles; i++ {
				victimID := api.JobID(fmt.Sprintf("ns/victim-%d", i))
				tasks := []*api.TaskInfo{makeTaskWithCPU(victimID, fmt.Sprintf("v%d-a", i), 1000), makeTaskWithCPU(victimID, fmt.Sprintf("v%d-b", i), 1000)}
				victimJob := api.NewJobInfo(victimID, tasks...)
				bundle := &Bundle{Type: BundleSafe, Job: victimJob, Tasks: tasks, LocalRes: sumTasks(tasks), GlobalRes: api.EmptyResource()}
				selected = append(selected, selectedBundle{bundle: bundle, tasks: tasks})
			}
			need := &api.Resource{MilliCPU: float64(2000 * nBundles)}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				reprieveRedundantBundles(nil, nil, job, nil, api.EmptyResource(), need, selected, &framework.Statement{}, nil, "bench", true)
			}
		})
	}
}
