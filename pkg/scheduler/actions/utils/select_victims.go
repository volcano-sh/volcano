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
	"k8s.io/klog/v2"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
)

// buildPlanFn simulates eviction + placement. It is a variable so tests can count simulations.
var buildPlanFn = BuildNominationPlanInDomain

// SelectMinimalVictimsAndPlan walks pre-sorted victim bundles and commits a nomination
// plan that evicts as few victims as it can while still placing job's pending tasks. It is
// the shared victim-selection path for the gangpreempt and gangreclaim actions.
//
// Bundles are consumed in order. Every bundle before the one that first satisfies the
// resource demand is resource-necessary — even the full sum up to it was still short — so
// it is taken whole. Only that boundary bundle is trimmed to the shortest safe-first prefix
// that places the job. Evicting more victims only frees resources, so placement is treated
// as monotone in the prefix length: the whole bundle is simulated first and, if it places
// the job, a binary search finds the shortest placing prefix in O(log n) simulations. If
// the whole bundle does not place the job, it is kept and selection widens to the next
// bundle, so the result is never worse than selecting whole bundles.
//
// The resource gate is domain-wide, so the selected prefix can include victims on nodes
// the job is not placed on. After a successful simulation, victims on nodes that receive
// none of the job's tasks are dropped (a WHOLE bundle is kept or dropped as a unit, since a
// partial eviction still breaks its gang, and selected SAFE victims stay evicted when their
// job's WHOLE bundle is retained) and the smaller set is simulated again; it is committed
// only if it still places the job, otherwise the original set is committed. The
// re-simulation is needed because a victim on another node can still matter, for example by
// freeing quota of the job's own queue.
//
// After a feasible plan is found, earlier selected bundles are reprieved in reverse
// selection order when placement stays feasible without them. This covers redundant
// bundles on the placed node itself, which off-node pruning cannot drop.
// Reprieve is bounded to maxReprieveAttempts extra simulations, never retries the last
// selected bundle (already proven necessary), and never reprieves a job's SAFE bundle
// while its WHOLE bundle remains evicted.
//
// The result is minimal within the bundle order, not a global minimum over all victim
// combinations.
//
// On success the plan is applied to stmt via RecoverOperations and (subJobHyperNodes, true)
// is returned; on failure the session/statement are left unchanged and (nil, false) is
// returned.
func SelectMinimalVictimsAndPlan(
	ssn *framework.Session,
	stmt *framework.Statement,
	queue *api.QueueInfo,
	job *api.JobInfo,
	jobDomainHyperNode *api.HyperNodeInfo,
	bundles []*Bundle,
	domainIdle *api.Resource,
	jobNeed *api.Resource,
	reason string,
	enablePredCache bool,
) (map[api.SubJobID]string, bool) {
	available := domainIdle.Clone()
	victims := make([]*api.TaskInfo, 0)
	selected := make([]selectedBundle, 0, len(bundles))

	addVictim := func(task *api.TaskInfo) {
		available.Add(task.Resreq)
		victims = append(victims, task)
	}

	for _, bundle := range bundles {
		// Would this whole bundle still leave us short? Then it is resource-necessary;
		// take it whole and move on without simulating.
		probe := available.Clone()
		probe.Add(bundle.LocalRes)
		if !jobNeed.LessEqual(probe, api.Zero) {
			for _, task := range bundle.Tasks {
				addVictim(task)
			}
			selected = append(selected, selectedBundle{bundle: bundle, tasks: bundle.Tasks})
			continue
		}

		// Boundary bundle: find the shortest safe-first prefix that both covers jobNeed and
		// actually places the job in a simulation.
		//
		// SAFE tasks are surplus above the gang minimum, so any prefix of them is a
		// valid victim set. A WHOLE bundle instead represents tearing down the victim
		// job's minimum and is all-or-nothing, so it is only ever attempted whole.
		//
		// Evicting more victims only frees resources, so placement gets easier as the prefix
		// grows. The whole bundle is simulated first: if even it does not place the job, the
		// selection widens to the next bundle right away. Otherwise a binary search finds the
		// shortest placing prefix with O(log n) simulations instead of one per task.
		shortest := len(bundle.Tasks)
		if bundle.Type != BundleWhole {
			covered := available.Clone()
			for i, task := range bundle.Tasks {
				covered.Add(task.Resreq)
				if jobNeed.LessEqual(covered, api.Zero) {
					shortest = i + 1
					break
				}
			}
		}
		simulatePrefix := func(n int) ([]*api.TaskInfo, *framework.Statement, map[api.SubJobID]string, bool) {
			attempt := append(append([]*api.TaskInfo(nil), victims...), bundle.Tasks[:n]...)
			plan, subJobHyperNodes, ok := buildPlanFn(ssn, queue, job, jobDomainHyperNode, attempt, reason, enablePredCache)
			return attempt, plan, subJobHyperNodes, ok
		}
		_, plan, subJobHyperNodes, ok := simulatePrefix(len(bundle.Tasks))
		if ok {
			lo, hi := shortest, len(bundle.Tasks)
			for lo < hi {
				mid := lo + (hi-lo)/2
				if _, p, h, placed := simulatePrefix(mid); placed {
					hi, plan, subJobHyperNodes = mid, p, h
				} else {
					lo = mid + 1
				}
			}
			groups := append(append([]selectedBundle(nil), selected...), selectedBundle{bundle: bundle, tasks: bundle.Tasks[:hi]})
			// Prune off-node victims first, in one simulation, so the bounded
			// reprieve attempts below are spent on same-node redundant bundles
			// instead of bundles pruning would have dropped anyway.
			var attempt []*api.TaskInfo
			attempt, plan, subJobHyperNodes = pruneVictimsOffPlacedNodes(ssn, queue, job, jobDomainHyperNode, groups, plan, subJobHyperNodes, reason, enablePredCache)
			groups = filterSelectedBundles(groups, attempt)
			_, plan, subJobHyperNodes = reprieveRedundantBundles(ssn, queue, job, jobDomainHyperNode, domainIdle, jobNeed, groups, plan, subJobHyperNodes, reason, enablePredCache)
			if err := stmt.RecoverOperations(plan); err == nil {
				return subJobHyperNodes, true
			}
		}
		// No prefix of this bundle places the job (predicate, topology or queue quota);
		// keep it whole and widen to the next bundle.
		for _, task := range bundle.Tasks {
			addVictim(task)
		}
		selected = append(selected, selectedBundle{bundle: bundle, tasks: bundle.Tasks})
	}
	return nil, false
}

// pruneVictimsOffPlacedNodes drops the victims on nodes that receive none of the job's tasks
// in plan and re-simulates. A WHOLE bundle is kept or dropped as a unit. Selected SAFE
// victims are also kept when their job's WHOLE bundle is retained, so pruning cannot spare
// a surplus task while evicting the tasks at the job's gang minimum. It returns the smaller
// plan if the job still places, otherwise the original plan.
func pruneVictimsOffPlacedNodes(
	ssn *framework.Session,
	queue *api.QueueInfo,
	job *api.JobInfo,
	jobDomainHyperNode *api.HyperNodeInfo,
	selected []selectedBundle,
	plan *framework.Statement,
	subJobHyperNodes map[api.SubJobID]string,
	reason string,
	enablePredCache bool,
) ([]*api.TaskInfo, *framework.Statement, map[api.SubJobID]string) {
	victims := flattenSelectedBundles(selected)
	placed := plan.PlacedNodes()
	keepWhole := map[*Bundle]bool{}
	retainedWholeJobs := map[api.JobID]bool{}
	for _, group := range selected {
		if group.bundle.Type != BundleWhole {
			continue
		}
		for _, task := range group.tasks {
			if _, on := placed[task.NodeName]; on {
				keepWhole[group.bundle] = true
				retainedWholeJobs[group.bundle.Job.UID] = true
				break
			}
		}
	}

	pruned := make([]*api.TaskInfo, 0, len(victims))
	for _, group := range selected {
		if group.bundle.Type == BundleWhole {
			if keepWhole[group.bundle] {
				pruned = append(pruned, group.tasks...)
			}
			continue
		}
		keepSafeWithWhole := retainedWholeJobs[group.bundle.Job.UID]
		for _, task := range group.tasks {
			if _, on := placed[task.NodeName]; on || keepSafeWithWhole {
				pruned = append(pruned, task)
			}
		}
	}
	if len(pruned) == 0 || len(pruned) == len(victims) {
		return victims, plan, subJobHyperNodes
	}

	prunedPlan, prunedHyperNodes, ok := buildPlanFn(ssn, queue, job, jobDomainHyperNode, pruned, reason, enablePredCache)
	if !ok {
		klog.V(4).Infof("Job <%s/%s>: dropping %d victims off the placed nodes no longer places the job, keeping %d victims",
			job.Namespace, job.Name, len(victims)-len(pruned), len(victims))
		return victims, plan, subJobHyperNodes
	}
	klog.V(4).Infof("Job <%s/%s>: dropped %d victims on nodes the job is not placed on, evicting %d",
		job.Namespace, job.Name, len(victims)-len(pruned), len(pruned))
	return pruned, prunedPlan, prunedHyperNodes
}

// filterSelectedBundles keeps only the tasks of each selected bundle that are
// still in victims, dropping bundles left empty, preserving selection order.
func filterSelectedBundles(selected []selectedBundle, victims []*api.TaskInfo) []selectedBundle {
	keep := make(map[api.TaskID]bool, len(victims))
	for _, v := range victims {
		keep[v.UID] = true
	}
	filtered := make([]selectedBundle, 0, len(selected))
	for _, group := range selected {
		tasks := make([]*api.TaskInfo, 0, len(group.tasks))
		for _, task := range group.tasks {
			if keep[task.UID] {
				tasks = append(tasks, task)
			}
		}
		if len(tasks) > 0 {
			filtered = append(filtered, selectedBundle{bundle: group.bundle, tasks: tasks})
		}
	}
	return filtered
}

// selectedBundle is a victim bundle (or the selected prefix of the boundary bundle)
// together with the tasks of it included in the current attempt. res is filled in by
// reprieveRedundantBundles with the selected tasks' aggregate resources.
type selectedBundle struct {
	bundle *Bundle
	tasks  []*api.TaskInfo
	res    *api.Resource
}

// maxReprieveAttempts bounds the extra simulations reprieve may run, so a long
// victim list cannot turn selection into one simulation per bundle without limit.
const maxReprieveAttempts = 8

// reprieveRedundantBundles drops earlier selected bundles that turned out to be
// unnecessary once later bundles made placement feasible, for example small bundles
// on the same node as a later bundle that is sufficient on its own. Bundles are
// tried in reverse selection order starting from the second last, since the last
// selected bundle was already proven necessary, and a removal is kept only when
// re-simulating placement without the bundle stays feasible.
func reprieveRedundantBundles(
	ssn *framework.Session,
	queue *api.QueueInfo,
	job *api.JobInfo,
	jobDomainHyperNode *api.HyperNodeInfo,
	domainIdle *api.Resource,
	jobNeed *api.Resource,
	selected []selectedBundle,
	plan *framework.Statement,
	subJobHyperNodes map[api.SubJobID]string,
	reason string,
	enablePredCache bool,
) ([]*api.TaskInfo, *framework.Statement, map[api.SubJobID]string) {
	current := append([]selectedBundle(nil), selected...)
	// Precompute each bundle's resources, the running total, and the number of
	// selected WHOLE bundles per job once. Skipped bundles do not count toward
	// the simulation cap, so rescanning or copying the selected list for each
	// one would make this preprocessing quadratic in the number of bundles.
	total := domainIdle.Clone()
	wholeBundlesByJob := map[api.JobID]int{}
	for i := range current {
		current[i].res = SumResreq(current[i].tasks)
		total.Add(current[i].res)
		if current[i].bundle.Type == BundleWhole {
			wholeBundlesByJob[current[i].bundle.Job.UID]++
		}
	}
	attempts := 0
	for i := len(current) - 2; i >= 0 && len(current) > 1 && attempts < maxReprieveAttempts; i-- {
		// Reprieving a job's SAFE bundle while its WHOLE bundle stays evicted could
		// leave the job below minAvailable, so keep such bundles together.
		if current[i].bundle.Type == BundleSafe && wholeBundlesByJob[current[i].bundle.Job.UID] > 0 {
			continue
		}
		available := total.Clone()
		available.SubWithoutAssert(current[i].res)
		if !jobNeed.LessEqual(available, api.Zero) {
			continue
		}
		// Only bundles that pass the pre-check reach a simulation, and those are
		// bounded by maxReprieveAttempts, so copying the candidate list here
		// keeps the total preprocessing linear.
		candidate := make([]selectedBundle, 0, len(current)-1)
		candidate = append(candidate, current[:i]...)
		candidate = append(candidate, current[i+1:]...)
		victims := flattenSelectedBundles(candidate)
		attempts++
		candidatePlan, candidateHyperNodes, ok := buildPlanFn(ssn, queue, job, jobDomainHyperNode, victims, reason, enablePredCache)
		if !ok {
			continue
		}
		klog.V(4).Infof("Job <%s/%s>: reprieving redundant victim bundle of job <%s/%s>, evicting %d victims",
			job.Namespace, job.Name, current[i].bundle.Job.Namespace, current[i].bundle.Job.Name, len(victims))
		total.SubWithoutAssert(current[i].res)
		if current[i].bundle.Type == BundleWhole {
			wholeBundlesByJob[current[i].bundle.Job.UID]--
		}
		current = candidate
		plan = candidatePlan
		subJobHyperNodes = candidateHyperNodes
	}
	return flattenSelectedBundles(current), plan, subJobHyperNodes
}

func flattenSelectedBundles(selected []selectedBundle) []*api.TaskInfo {
	nTasks := 0
	for _, group := range selected {
		nTasks += len(group.tasks)
	}
	victims := make([]*api.TaskInfo, 0, nTasks)
	for _, group := range selected {
		victims = append(victims, group.tasks...)
	}
	return victims
}
