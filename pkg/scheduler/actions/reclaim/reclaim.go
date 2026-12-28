/*
Copyright 2018 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Added job validation and preemption policy support
- Enhanced victim selection with priority queue ordering
- Added PrePredicate validation and node filtering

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

package reclaim

import (
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/scheduler/util"
)

type Action struct {
	enablePredicateErrorCache bool
}

func New() *Action {
	return &Action{
		enablePredicateErrorCache: true,
	}
}

func (ra *Action) Name() string {
	return "reclaim"
}

func (ra *Action) Initialize() {}

func (ra *Action) parseArguments(ssn *framework.Session) {
	arguments := framework.GetArgOfActionFromConf(ssn.Configurations, ra.Name())
	arguments.GetBool(&ra.enablePredicateErrorCache, conf.EnablePredicateErrCacheKey)
}

func (ra *Action) Execute(ssn *framework.Session) {
	klog.V(5).Infof("Enter Reclaim ...")
	defer klog.V(5).Infof("Leaving Reclaim ...")

	ra.parseArguments(ssn)

	queues := util.NewPriorityQueue(ssn.QueueOrderFn)
	queueMap := map[api.QueueID]*api.QueueInfo{}

	preemptorsMap := map[api.QueueID]*util.PriorityQueue{}
	preemptorTasks := map[api.JobID]*util.PriorityQueue{}

	klog.V(3).Infof("There are <%d> Jobs and <%d> Queues in total for scheduling.",
		len(ssn.Jobs), len(ssn.Queues))

	for _, job := range ssn.Jobs {
		if job.IsPending() {
			continue
		}

		if vr := ssn.JobValid(job); vr != nil && !vr.Pass {
			klog.V(4).Infof("Job <%s/%s> Queue <%s> skip reclaim, reason: %v, message %v", job.Namespace, job.Name, job.Queue, vr.Reason, vr.Message)
			continue
		}

		if queue, found := ssn.Queues[job.Queue]; !found {
			klog.Errorf("Failed to find Queue <%s> for Job <%s/%s>", job.Queue, job.Namespace, job.Name)
			continue
		} else if _, existed := queueMap[queue.UID]; !existed {
			klog.V(4).Infof("Added Queue <%s> for Job <%s/%s>", queue.Name, job.Namespace, job.Name)
			queueMap[queue.UID] = queue
			queues.Push(queue)
		}

		if ssn.JobStarving(job) {
			if _, found := preemptorsMap[job.Queue]; !found {
				preemptorsMap[job.Queue] = util.NewPriorityQueue(ssn.JobOrderFn)
			}
			preemptorsMap[job.Queue].Push(job)
			preemptorTasks[job.UID] = util.NewPriorityQueue(ssn.TaskOrderFn)
			for _, task := range job.TaskStatusIndex[api.Pending] {
				if task.SchGated {
					continue
				}
				preemptorTasks[job.UID].Push(task)
			}
		}
	}

	for {
		if queues.Empty() {
			break
		}

		queue := queues.Pop().(*api.QueueInfo)
		if ssn.Overused(queue) {
			klog.V(3).Infof("Queue <%s> is overused, ignore it.", queue.Name)
			continue
		}

		for {
			// Pick the starving jobs in this queue.
			jobsQ, found := preemptorsMap[queue.UID]
			if !found || jobsQ.Empty() {
				klog.V(4).Infof("No preemptors in Queue <%s>, break.", queue.Name)
				break
			}
			job := jobsQ.Pop().(*api.JobInfo)
			stmt := framework.NewStatement(ssn)

			for {
				// If job is not request more resource, then stop reclaiming.
				if !ssn.JobStarving(job) {
					break
				}

				// Pick up all its candidate tasks.
				tasksQ, ok := preemptorTasks[job.UID]
				if !ok || tasksQ.Empty() {
					klog.V(3).Infof("No preemptor task in job <%s/%s>.",
						job.Namespace, job.Name)
					break
				}

				klog.V(3).Infof("Considering reclaim for %d tasks of job <%s/%s>.", tasksQ.Len(), job.Namespace, job.Name)

				task := tasksQ.Pop().(*api.TaskInfo)

				if task.Pod.Spec.PreemptionPolicy != nil && *task.Pod.Spec.PreemptionPolicy == v1.PreemptNever {
					klog.V(3).Infof("Task %s/%s cannot preempt (policy Never)", task.Namespace, task.Name)
					continue
				}

				if !ssn.Preemptive(queue, []*api.TaskInfo{task}) {
					klog.V(3).Infof("Queue <%s> cannot reclaim for task <%s>, skip", queue.Name, task.Name)
					continue
				}

				if err := ssn.PrePredicateFn(task); err != nil {
					klog.V(3).Infof("PrePredicate failed for task %s/%s: %v", task.Namespace, task.Name, err)
					continue
				}

				ra.reclaimForTask(ssn, stmt, task, job)
			}

			if ssn.JobPipelined(job) {
				hasEvictions := stmt.HasEvictions()
				stmt.Commit()
				if hasEvictions {
					metrics.RegisterEvictionTransaction(ra.Name())
				}
			} else {
				stmt.Discard()
			}

			if !jobsQ.Empty() {
				queues.Push(queue)
			}
		}
	}
}

func (ra *Action) reclaimForTask(ssn *framework.Session, stmt *framework.Statement, task *api.TaskInfo, job *api.JobInfo) {
	totalNodes := ssn.FilterOutUnschedulableAndUnresolvableNodesForTask(task)
	predicateHelper := util.NewPredicateHelper()
	predicateNodes, _ := predicateHelper.PredicateNodes(task, totalNodes, ssn.PredicateForPreemptAction, ra.enablePredicateErrorCache, ssn.NodesInShard)
	predicateNodesByShard := util.GetPredicatedNodeByShard(predicateNodes, ssn.NodesInShard)
	var predicateNodesByShardFlattened []*api.NodeInfo
	for _, nodes := range predicateNodesByShard {
		predicateNodesByShardFlattened = append(predicateNodesByShardFlattened, nodes...)
	}
	// The reclaimer queue is the same for every node, so cache the result per victim queue.
	reclaimableQueues := map[api.QueueID]bool{}
	for _, n := range predicateNodesByShardFlattened {
		klog.V(3).Infof("Considering Task <%s/%s> on Node <%s>.", task.Namespace, task.Name, n.Name)

		var reclaimees []*api.TaskInfo
		for _, taskOnNode := range n.Tasks {
			if taskOnNode.Status != api.Running || !taskOnNode.Preemptable {
				continue
			}

			if j, found := ssn.Jobs[taskOnNode.Job]; !found {
				continue
			} else if j.Queue != job.Queue {
				reclaimable, cached := reclaimableQueues[j.Queue]
				if !cached {
					reclaimable = ssn.QueueReclaimableBy(j.Queue, job.Queue)
					reclaimableQueues[j.Queue] = reclaimable
				}
				if !reclaimable {
					continue
				}
				reclaimees = append(reclaimees, taskOnNode.Clone())
			}
		}

		if len(reclaimees) == 0 {
			klog.V(4).Infof("No reclaimees on Node <%s>.", n.Name)
			continue
		}

		victims := ssn.Reclaimable(task, reclaimees)
		err := util.ValidateVictims(task, n, victims)
		if err != nil {
			// The first tier that returns victims wins, even if those victims hold nothing the node
			// is short of. Retry without them so that they don't hide the victims of later tiers.
			if helpful := helpfulReclaimees(task, n, reclaimees); len(helpful) > 0 && len(helpful) < len(reclaimees) {
				victims = ssn.Reclaimable(task, helpful)
				err = util.ValidateVictims(task, n, victims)
			}
		}
		if err != nil {
			klog.V(3).Infof("No validated victims on Node <%s>: %v", n.Name, err)
			continue
		}

		victimsQueue := ssn.BuildVictimsPriorityQueue(victims, task)
		resreq := task.InitResreq.Clone()
		reclaimed := api.EmptyResource()

		availableResources := n.FutureIdle()
		reclaimerFits := reclaimerFitsOnNode(ssn, task, n, resreq, availableResources)

		// Use a per-node statement so that evictions are isolated to this node.
		// Only merge into the caller's stmt if Pipeline succeeds; otherwise discard
		// so victims on nodes that end up unused are never committed to Kubernetes.
		nodeStmt := framework.NewStatement(ssn)
		evictionOccurred := false
		for !victimsQueue.Empty() {
			if reclaimerFits {
				break
			}
			reclaimee := victimsQueue.Pop().(*api.TaskInfo)
			klog.V(3).Infof("Try to reclaim Task <%s/%s> for Tasks <%s/%s>",
				reclaimee.Namespace, reclaimee.Name, task.Namespace, task.Name)
			nodeStmt.Evict(reclaimee, "reclaim")
			reclaimed.Add(reclaimee.Resreq)
			availableResources.Add(reclaimee.Resreq)
			evictionOccurred = true
			reclaimerFits = reclaimerFitsOnNode(ssn, task, n, resreq, availableResources)
		}

		klog.V(3).Infof("Reclaimed <%v> for task <%s/%s> requested <%v>, and Node <%s> availableResources <%v>.", reclaimed, task.Namespace, task.Name, task.InitResreq, n.Name, availableResources)

		if !reclaimerFits {
			nodeStmt.Discard()
			continue
		}

		if err := nodeStmt.Pipeline(task, n.Name, evictionOccurred); err != nil {
			klog.Errorf("Failed to pipeline Task <%s/%s> on Node <%s>",
				task.Namespace, task.Name, n.Name)
			nodeStmt.Discard()
			continue
		}
		stmt.Merge(nodeStmt)
		break
	}
}

// helpfulReclaimees returns the reclaimees that hold at least one resource the node is short of for the reclaimer.
func helpfulReclaimees(reclaimer *api.TaskInfo, node *api.NodeInfo, reclaimees []*api.TaskInfo) []*api.TaskInfo {
	futureIdle := node.FutureIdle()
	var short []v1.ResourceName
	for _, name := range reclaimer.InitResreq.ResourceNames() {
		if reclaimer.InitResreq.Get(name) > futureIdle.Get(name) {
			short = append(short, name)
		}
	}

	var helpful []*api.TaskInfo
	for _, reclaimee := range reclaimees {
		for _, name := range short {
			if reclaimee.Resreq.Get(name) > 0 {
				helpful = append(helpful, reclaimee)
				break
			}
		}
	}
	return helpful
}

// reclaimerFitsOnNode verifies available resources and plugin predicates after tentative evictions.
func reclaimerFitsOnNode(ssn *framework.Session, task *api.TaskInfo, node *api.NodeInfo, resreq, availableResources *api.Resource) bool {
	return resreq.LessEqual(availableResources, api.Zero) &&
		ssn.PredicateFn(task, node) == nil
}

func (ra *Action) UnInitialize() {
}
