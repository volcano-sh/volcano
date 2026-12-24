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
	"cmp"
	"iter"
	"math"
	"slices"
	"sort"

	"k8s.io/klog/v2"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
)

type BundleType int

const (
	BundleSafe BundleType = iota
	BundleWhole
)

// VictimOrderPolicy controls whether gang-aware victim ordering prioritizes
// disruption cost or workload priority within a victim queue.
type VictimOrderPolicy string

const (
	// VictimOrderSafeFirst considers all safe bundles before any whole bundle.
	VictimOrderSafeFirst VictimOrderPolicy = "safe-first"
	// VictimOrderPriorityFirst exhausts lower-priority workloads before considering
	// higher-priority workloads, while still preferring safe over whole within a workload.
	VictimOrderPriorityFirst VictimOrderPolicy = "priority-first"
)

const VictimOrderPolicyKey = "victimOrderPolicy"

// VictimOrderFromArguments reads the shared gang preemption and reclaim policy.
func VictimOrderFromArguments(arguments framework.Arguments, action string) VictimOrderPolicy {
	value := string(VictimOrderSafeFirst)
	arguments.GetString(&value, VictimOrderPolicyKey)
	switch policy := VictimOrderPolicy(value); policy {
	case VictimOrderSafeFirst, VictimOrderPriorityFirst:
		return policy
	default:
		klog.Warningf("Invalid %s value %q for action %s, falling back to %q",
			VictimOrderPolicyKey, value, action, VictimOrderSafeFirst)
		return VictimOrderSafeFirst
	}
}

type Bundle struct {
	Type      BundleType
	Job       *api.JobInfo
	Tasks     []*api.TaskInfo
	LocalRes  *api.Resource
	GlobalRes *api.Resource
}

// CreateJobBundles splits local candidate tasks into safe/whole bundles at job level.
//
// A task is "safe" iff evicting it does not flip the job from gang-ready to
// not-ready. Gang readiness is the conjunction of three checks (mirroring the
// gang plugin):
//
//   - jobSurplus counts ready and pending BestEffort tasks above MinAvailable (IsReady)
//   - roleSurplus[r] = allocated(r)   - TaskMinAvailable[r]    (mirrors CheckTaskReady)
//   - groupSurplus[g] + subJobBroken                           (mirrors CheckSubJobReady)
//
// Sub-job tracking assumes the controller contract sj.MinAvailable == len(sj.Tasks),
// so a sub-job is either ready (all pods ready) or broken (at least one missing).
func CreateJobBundles(job *api.JobInfo, localTasks []*api.TaskInfo) []*Bundle {
	if job == nil || len(localTasks) == 0 {
		return nil
	}

	sort.Slice(localTasks, func(i, j int) bool {
		if localTasks[i].Priority != localTasks[j].Priority {
			return localTasks[i].Priority < localTasks[j].Priority
		}
		return localTasks[i].UID < localTasks[j].UID
	})

	jobSurplus := job.ReadyTaskNum() + job.PendingBestEffortTaskNum() - job.MinAvailable
	// Job is already not gang-ready; further eviction cannot make it more broken.
	if jobSurplus < 0 {
		return []*Bundle{{
			Type:      BundleSafe,
			Job:       job,
			Tasks:     localTasks,
			LocalRes:  SumResreq(localTasks),
			GlobalRes: api.EmptyResource(),
		}}
	}

	// Initialize role-based surplus (unit: tasks). roleSurplus[r] is the number
	// of extra tasks role r can lose before falling below TaskMinAvailable[r].
	// Mirrors CheckTaskReady's own bypass when MinAvailable < TaskMinAvailableTotal.
	enforceRoles := len(job.TaskMinAvailable) > 0 && job.MinAvailable >= job.TaskMinAvailableTotal
	roleSurplus := map[string]int32{}
	if enforceRoles {
		roleReady := map[string]int32{}
		for status, tasks := range job.TaskStatusIndex {
			switch {
			case api.AllocatedStatus(status) || status == api.Succeeded:
				for _, t := range tasks {
					roleReady[t.TaskRole]++
				}
			case status == api.Pending:
				for _, t := range tasks {
					if !t.HasSchedulingResourceRequests() {
						roleReady[t.TaskRole]++
					}
				}
			}
		}
		for role, min := range job.TaskMinAvailable {
			roleSurplus[role] = roleReady[role] - min
		}
	}

	// Initialize subJobGroup-based surplus (unit: sub-jobs). groupSurplus[g] is
	// the number of extra ready sub-jobs group g can lose before falling below
	// MinSubJobs[g]; subJobBroken tracks sub-jobs already missing a pod.
	enforceSubJobs := len(job.MinSubJobs) > 0
	// subJobBroken records sub-jobs that have already lost at least one pod and
	// so no longer count toward groupSurplus.
	subJobBroken := map[api.SubJobID]bool{}
	// groupSurplus is the per-group count of ready sub-jobs minus MinSubJobs[g].
	groupSurplus := map[api.SubJobGID]int32{}
	if enforceSubJobs {
		for _, sj := range job.SubJobs {
			if sj.IsReady() {
				groupSurplus[sj.GID]++
			} else {
				subJobBroken[sj.UID] = true
			}
		}
		for gid, minSJ := range job.MinSubJobs {
			groupSurplus[gid] -= minSJ
		}
	}

	safeTasks := make([]*api.TaskInfo, 0, len(localTasks))
	wholeTasks := make([]*api.TaskInfo, 0, len(localTasks))

	for _, task := range localTasks {
		surplus, hasRoleMin := roleSurplus[task.TaskRole]
		roleSafe := !hasRoleMin || surplus > 0

		var sj *api.SubJobInfo
		// subJobGroupSafe: after removing this task, is the number of ready
		// sub-jobs in the same group still at or above MinSubJobs[g]?
		subJobGroupSafe := true
		if enforceSubJobs {
			sj = job.SubJobs[job.TaskToSubJob[task.UID]]
			if sj == nil {
				// Orphan task: bookkeeping bug; route to whole defensively.
				subJobGroupSafe = false
			} else {
				// Safe if sj is already broken (no further gang cost) or the
				// group has a ready sub-job to spare.
				subJobGroupSafe = subJobBroken[sj.UID] || groupSurplus[sj.GID] > 0
			}
		}

		if jobSurplus > 0 && roleSafe && subJobGroupSafe {
			safeTasks = append(safeTasks, task)
			jobSurplus--
			if hasRoleMin {
				roleSurplus[task.TaskRole]--
			}
			if enforceSubJobs && sj != nil && !subJobBroken[sj.UID] {
				// First eviction breaks sj; costs the group one ready sub-job.
				subJobBroken[sj.UID] = true
				groupSurplus[sj.GID]--
			}
		} else {
			wholeTasks = append(wholeTasks, task)
		}
	}

	bundles := make([]*Bundle, 0, 2)
	if len(safeTasks) > 0 {
		bundles = append(bundles, &Bundle{
			Type:      BundleSafe,
			Job:       job,
			Tasks:     safeTasks,
			LocalRes:  SumResreq(safeTasks),
			GlobalRes: api.EmptyResource(),
		})
	}
	if len(wholeTasks) > 0 {
		bundles = append(bundles, &Bundle{
			Type:      BundleWhole,
			Job:       job,
			Tasks:     wholeTasks,
			LocalRes:  SumResreq(wholeTasks),
			GlobalRes: sumJobTasks(job),
		})
	}
	return bundles
}

func FlattenBundles(bundles []*Bundle) []*api.TaskInfo {
	out := make([]*api.TaskInfo, 0)
	for _, b := range bundles {
		out = append(out, b.Tasks...)
	}
	return out
}

func taskIDs(tasks []*api.TaskInfo) map[api.TaskID]struct{} {
	ids := make(map[api.TaskID]struct{}, len(tasks))
	for _, t := range tasks {
		ids[t.UID] = struct{}{}
	}
	return ids
}

func allApproved(tasks []*api.TaskInfo, vote map[api.TaskID]struct{}) bool {
	for _, t := range tasks {
		if _, ok := vote[t.UID]; !ok {
			return false
		}
	}
	return true
}

// FilterVictimBundles votes on all candidates to choose a tier, then retries
// as placement requests more bundles.
func FilterVictimBundles(bundles []*Bundle, allowWhole bool, filter func([]*api.TaskInfo) []*api.TaskInfo) iter.Seq[*Bundle] {
	if len(bundles) == 0 {
		return slices.Values(bundles)
	}
	candidates := FlattenBundles(bundles)
	initial := taskIDs(filter(candidates))
	if len(initial) == len(candidates) && allApproved(candidates, initial) {
		if !allowWhole {
			bundles = slices.DeleteFunc(bundles, func(b *Bundle) bool { return b.Type == BundleWhole })
		}
		return slices.Values(bundles)
	}
	approved := func(yield func(*Bundle) bool) {
		allowed := initial
		var prefix []*api.TaskInfo
		// An empty vote on the full list can still admit a smaller request.
		// Give the first bundle the same retry as subsequent bundles.
		retry := len(allowed) == 0 && len(bundles) > 1
		for _, b := range bundles {
			if !allowWhole && b.Type == BundleWhole {
				retry = true
				continue
			}
			if !allApproved(b.Tasks, allowed) {
				vote := allowed
				if retry {
					vote = taskIDs(filter(append(prefix, b.Tasks...)))
					if !allApproved(prefix, vote) {
						continue
					}
				}
				b = approvedBundle(b, vote)
				retry = true
				if b == nil {
					continue
				}
				// Keep the broader approval unless we actually spend new allowance.
				if !allApproved(b.Tasks, allowed) {
					allowed = vote
				}
			}
			if !yield(b) {
				return
			}
			prefix = append(prefix, b.Tasks...)
		}
	}
	// shortcut: finish voting first until Statement.Discard restores Bound victims to their original status.
	if slices.ContainsFunc(candidates, func(t *api.TaskInfo) bool { return t.Status == api.Bound }) {
		return slices.Values(slices.Collect(approved))
	}
	return approved
}

// Whole bundles are atomic. A Safe bundle can shrink to its approved members.
func approvedBundle(b *Bundle, allowed map[api.TaskID]struct{}) *Bundle {
	if len(b.Tasks) == 0 {
		return nil
	}
	if allApproved(b.Tasks, allowed) {
		return b
	}
	if b.Type == BundleWhole {
		return nil
	}
	var approved []*api.TaskInfo
	for _, t := range b.Tasks {
		if _, ok := allowed[t.UID]; ok {
			approved = append(approved, t)
		}
	}
	if len(approved) == 0 {
		return nil
	}
	trimmed := *b
	trimmed.Tasks = approved
	trimmed.LocalRes = SumResreq(approved)
	return &trimmed
}

// SortBundlesForPreempt applies the policy, reverse plugin job order and ROI.
// Pass only plugin decisions so creation time and IDs break ties after ROI.
func SortBundlesForPreempt(bundles []*Bundle, need *api.Resource, policy VictimOrderPolicy, jobOrder api.CompareFn) {
	sort.SliceStable(bundles, func(i, j int) bool {
		l, r := bundles[i], bundles[j]
		if order := compareBundles(l, r, need, policy, jobOrder); order != 0 {
			return order < 0
		}
		if l.Job != nil && r.Job != nil && !l.Job.CreationTimestamp.Equal(&r.Job.CreationTimestamp) {
			return r.Job.CreationTimestamp.Before(&l.Job.CreationTimestamp)
		}
		return stableBundleLess(l, r)
	})
}

func SortBundlesForReclaim(bundles []*Bundle, need *api.Resource, policy VictimOrderPolicy, lessQueueFn func(l, r *api.QueueInfo) bool, queues map[api.QueueID]*api.QueueInfo, jobOrder api.CompareFn) {
	sort.SliceStable(bundles, func(i, j int) bool {
		l, r := bundles[i], bundles[j]
		if cmp := compareVictimQueues(l, r, lessQueueFn, queues); cmp != 0 {
			return cmp < 0
		}
		if order := compareBundles(l, r, need, policy, jobOrder); order != 0 {
			return order < 0
		}
		return stableBundleLess(l, r)
	})
}

func compareBundles(l, r *Bundle, need *api.Resource, policy VictimOrderPolicy, jobOrder api.CompareFn) int {
	differentJobs := l.Job != nil && r.Job != nil && l.Job.UID != r.Job.UID
	if policy == VictimOrderPriorityFirst && differentJobs {
		if order := cmp.Compare(l.Job.Priority, r.Job.Priority); order != 0 {
			return order
		}
	}
	if l.Type != r.Type {
		return cmp.Compare(l.Type, r.Type)
	}
	// Reverse the scheduling order while preserving plugin ties for ROI.
	if jobOrder != nil && differentJobs {
		if order := jobOrder(r.Job, l.Job); order != 0 {
			return order
		}
	}
	return cmp.Compare(bundleROI(r, need), bundleROI(l, need))
}

func compareVictimQueues(l, r *Bundle, lessQueueFn func(l, r *api.QueueInfo) bool, queues map[api.QueueID]*api.QueueInfo) int {
	if l == nil || r == nil || l.Job == nil || r.Job == nil {
		return 0
	}
	lq := queues[l.Job.Queue]
	rq := queues[r.Job.Queue]
	if lq == nil || rq == nil || lq.UID == rq.UID {
		return 0
	}
	if lessQueueFn != nil {
		if cmp := compareLess(lessQueueFn(lq, rq), lessQueueFn(rq, lq)); cmp != 0 {
			return cmp
		}
	}
	return cmp.Compare(lq.UID, rq.UID)
}

func compareLess(lBeforeR, rBeforeL bool) int {
	if lBeforeR == rBeforeL {
		return 0
	}
	if lBeforeR {
		return -1
	}
	return 1
}

func bundleROI(b *Bundle, need *api.Resource) float64 {
	local := scoreAgainstNeed(b.LocalRes, need, true)
	global := scoreAgainstNeed(b.GlobalRes, need, false)
	if global == 0 {
		return math.Inf(1)
	}
	return local / global
}

func scoreAgainstNeed(res, need *api.Resource, capAtNeed bool) float64 {
	if res == nil || need == nil {
		return 0
	}
	score := 0.0
	for _, name := range need.ResourceNames() {
		n := need.Get(name)
		if n <= 0 {
			continue
		}
		v := res.Get(name)
		if capAtNeed && v > n {
			v = n
		}
		score += v / n
	}
	return score
}

func sumJobTasks(job *api.JobInfo) *api.Resource {
	r := api.EmptyResource()
	for _, t := range job.Tasks {
		r.Add(t.Resreq)
	}
	return r
}

func stableBundleLess(l, r *Bundle) bool {
	lJobUID := ""
	if l.Job != nil {
		lJobUID = string(l.Job.UID)
	}
	rJobUID := ""
	if r.Job != nil {
		rJobUID = string(r.Job.UID)
	}
	if lJobUID != rJobUID {
		return lJobUID < rJobUID
	}

	lFirstTaskUID := firstTaskUID(l)
	rFirstTaskUID := firstTaskUID(r)
	if lFirstTaskUID != rFirstTaskUID {
		return lFirstTaskUID < rFirstTaskUID
	}

	if len(l.Tasks) != len(r.Tasks) {
		return len(l.Tasks) < len(r.Tasks)
	}
	return false
}

func firstTaskUID(b *Bundle) api.TaskID {
	if b == nil || len(b.Tasks) == 0 {
		return ""
	}
	return b.Tasks[0].UID
}
