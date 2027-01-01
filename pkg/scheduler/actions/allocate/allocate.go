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

package allocate

import (
	"fmt"
	"math"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"

	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/features"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	pluginutil "volcano.sh/volcano/pkg/scheduler/plugins/util"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/resourcefit"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	"volcano.sh/volcano/pkg/scheduler/util"
	commonutil "volcano.sh/volcano/pkg/util"
)

type allocateContext struct {
	queuesNominated      *util.PriorityQueue                 // queue of *api.QueueInfo for jobs with NominatedHyperNode
	queuesRegular        *util.PriorityQueue                 // queue of *api.QueueInfo for jobs without NominatedHyperNode
	jobsByQueueNominated map[api.QueueID]*util.PriorityQueue // queue of *api.JobInfo for jobs with NominatedHyperNode
	jobsByQueueRegular   map[api.QueueID]*util.PriorityQueue // queue of *api.JobInfo for jobs without NominatedHyperNode
	jobWorksheet         map[api.JobID]*JobWorksheet
	tasksNoHardTopology  map[api.JobID]*util.PriorityQueue // queue of *api.TaskInfo, job without any hard network topology policy use this queue
}

func hasNominatedHyperNode(job *api.JobInfo) bool {
	if job == nil {
		return false
	}
	for _, subJob := range job.SubJobs {
		if subJob != nil && subJob.NominatedHyperNode != "" {
			return true
		}
	}
	return false
}

type JobWorksheet struct {
	subJobs          *util.PriorityQueue // queue of *api.SubJobInfo
	subJobWorksheets map[api.SubJobID]*SubJobWorksheet
}

func (w *JobWorksheet) ShallowCopyFrom(another *JobWorksheet) {
	if another == nil {
		return
	}
	w.subJobs = another.subJobs
	w.subJobWorksheets = another.subJobWorksheets
}

func (w *JobWorksheet) Empty() bool {
	return w.subJobs == nil || w.subJobs.Empty()
}

func (w *JobWorksheet) Clone() *JobWorksheet {
	subJobWorksheets := make(map[api.SubJobID]*SubJobWorksheet)
	for subJobID, tasks := range w.subJobWorksheets {
		subJobWorksheets[subJobID] = tasks.Clone()
	}
	return &JobWorksheet{
		subJobs:          w.subJobs.Clone(),
		subJobWorksheets: subJobWorksheets,
	}
}

type SubJobWorksheet struct {
	tasks *util.PriorityQueue // queue of *api.TaskInfo
}

func (w *SubJobWorksheet) ShallowCopyFrom(another *SubJobWorksheet) {
	if another == nil {
		return
	}
	w.tasks = another.tasks
}

func (w *SubJobWorksheet) Empty() bool {
	return w.tasks == nil || w.tasks.Empty()
}

func (w *SubJobWorksheet) Clone() *SubJobWorksheet {
	return &SubJobWorksheet{
		tasks: w.tasks.Clone(),
	}
}

type queueNodeCacheKey struct {
	queueID   api.QueueID
	hyperNode string
}

const defaultNominationTTLSeconds = 600

type Action struct {
	nominationTTL time.Duration
	session       *framework.Session
	queueNodes    map[queueNodeCacheKey][]*api.NodeInfo
	// configured flag for error cache
	enablePredicateErrorCache bool

	recorder *Recorder
}

func New() *Action {
	return &Action{
		enablePredicateErrorCache: true, // default to enable it
	}
}

func (alloc *Action) Name() string {
	return "allocate"
}

func (alloc *Action) Initialize() {}

func (alloc *Action) parseArguments(ssn *framework.Session) {
	arguments := framework.GetArgOfActionFromConf(ssn.Configurations, alloc.Name())
	arguments.GetBool(&alloc.enablePredicateErrorCache, conf.EnablePredicateErrCacheKey)
	seconds := defaultNominationTTLSeconds
	arguments.GetInt(&seconds, "nominationTTLSeconds")
	if seconds < 0 || int64(seconds) > math.MaxInt64/int64(time.Second) {
		klog.Warningf("Invalid nominationTTLSeconds %d, using default %d", seconds, defaultNominationTTLSeconds)
		seconds = defaultNominationTTLSeconds
	}
	alloc.nominationTTL = time.Duration(seconds) * time.Second
}

func (alloc *Action) Execute(ssn *framework.Session) {
	klog.V(5).Infof("Enter Allocate ...")
	defer klog.V(5).Infof("Leaving Allocate ...")

	alloc.parseArguments(ssn)

	// the allocation for pod may have many stages
	// 1. pick a queue named Q (using ssn.QueueOrderFn)
	// 2. pick a job named J from Q (using ssn.JobOrderFn)
	// 3. pick a task T from J (using ssn.TaskOrderFn)
	// 4. use predicateFn to filter out node that T can not be allocated on.
	// 5. use ssn.NodeOrderFn to judge the best node and assign it to T

	alloc.session = ssn
	alloc.queueNodes = make(map[queueNodeCacheKey][]*api.NodeInfo)
	defer func() { alloc.queueNodes = nil }()
	logHyperNodeTiers(ssn)
	alloc.recorder = NewRecorder()
	actx := alloc.buildAllocateContext()
	klog.V(3).Infof("Try to allocate resource: %d Queues with nominated jobs, %d Queues with regular jobs",
		actx.queuesNominated.Len(), actx.queuesRegular.Len())

	alloc.allocateResources(actx)
}

// expireNominations invalidates only pending gang placement hints. Never
// undo committed evictions or change the resource accounting of pipelined tasks.
func (alloc *Action) expireNominations(job *api.JobInfo, now time.Time) bool {
	if alloc.nominationTTL == 0 {
		return false
	}
	expired := false
	for _, sj := range job.SubJobs {
		if sj == nil || sj.NominatedHyperNode == "" || sj.NominatedAt.IsZero() {
			continue
		}
		if now.Sub(sj.NominatedAt) < alloc.nominationTTL {
			continue
		}
		klog.V(3).InfoS("Gang nomination expired", "job", job.UID, "subJob", sj.UID, "hyperNode", sj.NominatedHyperNode)
		sj.ClearNomination()
		// The placement assumption changed independently of cluster events.
		job.Skip.Allocate = false
		for _, task := range sj.TaskStatusIndex[api.Pending] {
			delete(job.Skip.Tasks, task.UID)
			clearTaskNomination(task)
		}
		expired = true
	}
	return expired
}

func (alloc *Action) buildAllocateContext() *allocateContext {
	ssn := alloc.session

	actx := &allocateContext{
		queuesNominated:      util.NewPriorityQueue(ssn.QueueOrderFn), // queues sort queues by QueueOrderFn.
		queuesRegular:        util.NewPriorityQueue(ssn.QueueOrderFn),
		jobsByQueueNominated: make(map[api.QueueID]*util.PriorityQueue),
		jobsByQueueRegular:   make(map[api.QueueID]*util.PriorityQueue),
		jobWorksheet:         make(map[api.JobID]*JobWorksheet),
		tasksNoHardTopology:  make(map[api.JobID]*util.PriorityQueue),
	}

	now := time.Now()
	for _, job := range ssn.Jobs {
		// Expire before classifying jobs, so stale pins lose queue priority too.
		if alloc.expireNominations(job, now) {
			ssn.MarkJobDirty(job.UID)
		}
		// If not config enqueue action, change Pending pg into Inqueue state to avoid blocking job scheduling.
		if job.IsPending() {
			if conf.EnabledActionMap["enqueue"] {
				klog.V(4).Infof("Job <%s/%s> Queue <%s> skip allocate, reason: job status is pending.",
					job.Namespace, job.Name, job.Queue)
				continue
			} else {
				klog.V(4).Infof("Job <%s/%s> Queue <%s> status update from pending to inqueue, reason: no enqueue action is configured.",
					job.Namespace, job.Name, job.Queue)
				job.PodGroup.Status.Phase = scheduling.PodGroupInqueue
			}
		}

		if vr := ssn.JobValid(job); vr != nil && !vr.Pass {
			klog.V(4).Infof("Job <%s/%s> Queue <%s> skip allocate, reason: %v, message %v", job.Namespace, job.Name, job.Queue, vr.Reason, vr.Message)
			continue
		}

		if job.Skip.Allocate {
			metrics.RegisterUnschedulableJobCacheSkip(job.Namespace, job.Name, alloc.Name())
			klog.V(4).Infof("Job <%s/%s> Queue <%s> skip allocate, reason: suppressed by unschedulable-job cache",
				job.Namespace, job.Name, job.Queue)
			continue
		}
		if len(job.Skip.Tasks) > 0 {
			metrics.RegisterUnschedulableJobCacheSkip(job.Namespace, job.Name, alloc.Name())
		}

		if _, found := ssn.Queues[job.Queue]; !found {
			klog.Warningf("Skip adding Job <%s/%s> because its queue %s is not found",
				job.Namespace, job.Name, job.Queue)
			continue
		}

		if !ssn.HyperNodesReadyToSchedule && job.RequiresHyperNodeTopology() {
			klog.V(4).Infof("Job <%s/%s> Queue <%s> skip allocate, reason: hyperNodes are not ready for scheduling",
				job.Namespace, job.Name, job.Queue)
			continue
		}

		worksheet := alloc.organizeJobWorksheet(job)
		if worksheet.Empty() {
			continue
		}

		// jobs with NominatedHyperNode go into the nominated phase; everything else into the regular phase.
		queues, jobsByQueue := actx.queuesRegular, actx.jobsByQueueRegular
		phase := "regular"
		if hasNominatedHyperNode(job) {
			queues, jobsByQueue = actx.queuesNominated, actx.jobsByQueueNominated
			phase = "nominated"
			// allocateFromNomination either redeems the pin and clears it post-commit
			// or invalidates it on a validate/predicate miss; both paths must reach
			// SchedulerCache, otherwise the stale NominatedHyperNode is retried next
			// cycle.
			ssn.MarkJobDirty(job.UID)
		}
		if _, found := jobsByQueue[job.Queue]; !found {
			jobsByQueue[job.Queue] = util.NewPriorityQueue(ssn.JobOrderFn)
			queues.Push(ssn.Queues[job.Queue])
		}

		klog.V(4).Infof("Added Job <%s/%s> into Queue <%s> in %s phase", job.Namespace, job.Name, job.Queue, phase)
		jobsByQueue[job.Queue].Push(job)
		actx.jobWorksheet[job.UID] = worksheet

		// Jobs that do not need HyperNode-level allocation use actx.tasksNoHardTopology.
		if !job.RequiresHyperNodeAllocate() {
			if subJobWorksheet, exist := worksheet.subJobWorksheets[job.DefaultSubJobID()]; exist {
				actx.tasksNoHardTopology[job.UID] = subJobWorksheet.tasks
			}
		}
	}

	return actx
}

func (alloc *Action) organizeJobWorksheet(job *api.JobInfo) *JobWorksheet {
	ssn := alloc.session

	subJobs := make([]*api.SubJobInfo, 0, len(job.SubJobs))
	subJobCountMap := map[api.SubJobGID]int32{}
	for _, subJob := range job.SubJobs {
		if ssn.SubJobReady(job, subJob) {
			// Record the number of subJobs that have been satisfied in subGroupPolicy
			subJobCountMap[subJob.GID]++
		} else {
			// Filter out subJobs that are already ready.
			subJobs = append(subJobs, subJob)
		}
	}
	slices.SortFunc(subJobs, func(l, r *api.SubJobInfo) int {
		if !ssn.SubJobOrderFn(l, r) {
			return 1
		}
		return -1
	})
	// Find the smallest set of subJobs that meets the requirements for job execution.
	requireSubJobs := sets.Set[api.SubJobID]{}
	for _, subJob := range subJobs {
		if subJobCountMap[subJob.GID] < job.MinSubJobs[subJob.GID] {
			requireSubJobs.Insert(subJob.UID)
			subJobCountMap[subJob.GID]++
		}
	}
	jWorksheet := &JobWorksheet{
		subJobs: util.NewPriorityQueue(func(l, r interface{}) bool {
			lv := l.(*api.SubJobInfo)
			rv := r.(*api.SubJobInfo)

			lreq := requireSubJobs.Has(lv.UID)
			rreq := requireSubJobs.Has(rv.UID)
			if lreq != rreq {
				return lreq
			}
			return ssn.SubJobOrderFn(l, r)
		}),
		subJobWorksheets: make(map[api.SubJobID]*SubJobWorksheet),
	}

	for subJobID, subJob := range job.SubJobs {
		sjWorksheet := &SubJobWorksheet{
			tasks: util.NewPriorityQueue(ssn.TaskOrderFn),
		}

		for _, task := range subJob.TaskStatusIndex[api.Pending] {
			// Skip tasks the unschedulable-job cache has flagged as still failing.
			if job.Skip.SkipTask(task.UID) {
				klog.V(4).Infof("Task <%v/%v> skipped: suppressed by unschedulable-job cache.",
					task.Namespace, task.Name)
				continue
			}

			// Skip tasks with external (non-Volcano) scheduling gates
			// Allow Volcano-managed gates (they'll be handled by capacity plugin)
			if task.SchGated && !api.HasOnlyVolcanoSchedulingGate(task.Pod) {
				klog.V(4).Infof("Task <%v/%v> has external scheduling gate, skip it.",
					task.Namespace, task.Name)
				continue
			}

			// Leave tasks without scheduling requests to backfill.
			// DRA-only tasks still need device allocation and gang checks here.
			if !task.HasSchedulingResourceRequests() {
				klog.V(4).Infof("Task <%v/%v> has no scheduling requests, skip it.",
					task.Namespace, task.Name)
				continue
			}
			sjWorksheet.tasks.Push(task)
		}

		if !sjWorksheet.Empty() {
			jWorksheet.subJobs.Push(subJob)
			jWorksheet.subJobWorksheets[subJobID] = sjWorksheet
		}
	}

	return jWorksheet
}

func (alloc *Action) allocateResources(actx *allocateContext) {
	var nominatedCommitted bool
	if !actx.queuesNominated.Empty() {
		klog.V(3).InfoS("Allocating jobs with NominatedHyperNode",
			"queues", actx.queuesNominated.Len())
		nominatedCommitted = alloc.allocateResourcesForQueues(actx.queuesNominated, actx.jobsByQueueNominated, actx)
	}
	if !actx.queuesRegular.Empty() {
		klog.V(3).InfoS("Allocating jobs without NominatedHyperNode",
			"queues", actx.queuesRegular.Len())
		// Commits from the nominated phase may have changed queues' share/allocated state
		// re-heapify to force the regular phase to honor the current QueueOrderFn.
		if nominatedCommitted {
			actx.queuesRegular.Reheapify()
		}
		alloc.allocateResourcesForQueues(actx.queuesRegular, actx.jobsByQueueRegular, actx)
	}
}

// allocateResourcesForQueues allocates resources for jobs in the given queues and jobsByQueue.
// Called once for jobs with NominatedHyperNode and again for everything else.
// Returns true if at least one statement was committed.
func (alloc *Action) allocateResourcesForQueues(queues *util.PriorityQueue, jobsByQueue map[api.QueueID]*util.PriorityQueue, actx *allocateContext) bool {
	ssn := alloc.session
	var committed bool

	for {
		if queues.Empty() {
			break
		}

		queue := queues.Pop().(*api.QueueInfo)

		if ssn.Overused(queue) {
			klog.V(3).Infof("Queue <%s> is overused, ignore it.", queue.Name)
			continue
		}

		jobs, found := jobsByQueue[queue.UID]
		if !found || jobs.Empty() {
			klog.V(4).Infof("Can not find jobs for queue %s.", queue.Name)
			continue
		}

		job := jobs.Pop().(*api.JobInfo)
		// Currently, both hard-mode network topology scheduling and subjob level scheduling use allocateForJob.
		// TODO: In the future, we may need to unify the logic of network topology-aware scheduling and normal scheduling.
		if job.RequiresHyperNodeAllocate() {
			jobWorksheet := actx.jobWorksheet[job.UID]

			klog.V(3).InfoS("Try to allocate resource for job contains hard topology or subjob policy", "queue", queue.Name, "job", job.UID,
				"allocatedHyperNode", job.AllocatedHyperNode, "subJobNum", jobWorksheet.subJobs.Len())
			stmt := alloc.allocateForJob(job, jobWorksheet, ssn.HyperNodes[framework.ClusterTopHyperNode])
			if stmt != nil && ssn.JobReady(job) { // do not commit stmt when job is pipelined
				stmt.Commit()
				committed = true
				ssn.MarkJobDirty(job.UID)
				alloc.recorder.UpdateDecisionToJob(job, ssn.HyperNodes)

				// There are still left tasks that need to be allocated when min available < replicas, put the job back
				if !jobWorksheet.Empty() {
					jobs.Push(job)
				}
			}
		} else {
			subJob, sjExist := job.SubJobs[job.DefaultSubJobID()]
			tasks, tasksExist := actx.tasksNoHardTopology[job.UID]
			if sjExist && tasksExist {
				klog.V(3).InfoS("Try to allocate resource", "queue", queue.Name, "job", job.UID,
					"nominatedHyperNode", subJob.NominatedHyperNode, "taskNum", tasks.Len())

				// Honor gangpreempt/gangreclaim's pin via the nomination fast path; fall back on miss.
				var stmt *framework.Statement
				if subJob.NominatedHyperNode != "" {
					sjWorksheet := actx.jobWorksheet[job.UID].subJobWorksheets[job.DefaultSubJobID()]
					if s, _, ok := alloc.allocateFromNomination(subJob, sjWorksheet, ssn.HyperNodes[framework.ClusterTopHyperNode]); ok {
						stmt = s
					}
				}
				if stmt == nil {
					stmt = alloc.allocateResourcesForTasks(subJob, tasks, framework.ClusterTopHyperNode)
				}

				if stmt != nil && ssn.JobReady(job) { // do not commit stmt when job is pipelined
					stmt.Commit()
					committed = true

					// Mirror recorder.UpdateDecisionToJob: clear the redeemed nomination.
					if subJob.NominatedHyperNode != "" {
						klog.V(3).InfoS("clear nominated hyperNode for committed subJob",
							"subJob", subJob.UID, "old", subJob.NominatedHyperNode)
						subJob.ClearNomination()
					}

					// There are still left tasks that need to be allocated when min available < replicas, put the job back
					if tasks.Len() > 0 {
						jobs.Push(job)
					}
				}
			} else {
				klog.ErrorS(nil, "Can not find default subJob or tasks for job", "job", job.UID,
					"subJobExist", sjExist, "tasksExist", tasksExist)
			}
		}

		// Put back the queue to priority queue after job's resource allocating finished,
		// To ensure that the priority of the queue is calculated based on the latest resource allocation situation.
		queues.Push(queue)
	}

	return committed
}

func (alloc *Action) allocateForJob(job *api.JobInfo, jobWorksheet *JobWorksheet, hyperNodeToAllocate *api.HyperNodeInfo) *framework.Statement {
	ssn := alloc.session

	if jobWorksheet == nil || jobWorksheet.Empty() {
		klog.V(4).InfoS("Empty job worksheet", "job", job.UID)
		return nil
	}

	alloc.recorder.SnapshotSubJobStatus(job, jobWorksheet)

	var failedCandidateRejections []unschedulable.Rejection
	hyperNodeGradients, gradientStats := ssn.HyperNodeGradientForJobFn(job, hyperNodeToAllocate, api.PurposeAllocate)
	minResource := remainingMinResourcesForJob(job)
	hyperNodeGradients, resourceStats := FilterGradientsByMinResource(
		ssn, hyperNodeGradients, minResource, job.AllocatedHyperNode,
	)
	job.SetHyperNodeFitErrors(gradientStats, resourceStats, minResource,
		ssn.HyperNodesSetByTier, ssn.HyperNodeTierNameMap, ssn.HyperNodes)
	jobHyperNodeFitErrorBaseline := job.JobFitErrors
	if len(hyperNodeGradients) == 0 {
		klog.V(3).InfoS("No hyperNode gradient for job", "job", job.UID, "fitError", job.JobFitErrors)
		return nil
	}
	klog.V(4).InfoS("HyperNode screening for job", "job", job.UID, "screeningSummary", job.JobFitErrors)
	for gradient, hyperNodes := range hyperNodeGradients {
		stmtBackup := make(map[string]*framework.Statement)   // backup the statement after the job is allocated to a hyperNode
		jobWorksheetsBackup := make(map[string]*JobWorksheet) // backup the job worksheet after the job is allocated to a hyperNode
		subJobsAllocationScores := make(map[string]float64)   // save the subJobs allocation score of the job allocated to a hyperNode
		var candidateRejectionsByHyperNode map[string][]unschedulable.Rejection

		for _, hyperNode := range hyperNodes {
			var stmtList []*framework.Statement
			var subJobsAllocationScore float64
			var jobWorksheetCopy *JobWorksheet

			candidateRejections := ssn.CollectJobRejections(job.UID, func() {
				// Clone jobWorksheet and rest job's fit err to make sure it's a clean cache when everytime filter a hyperNode and do not affect each other between hyperNodes.
				job.JobFitErrors = jobHyperNodeFitErrorBaseline
				job.ResetFitErr()
				jobWorksheetCopy = jobWorksheet.Clone()
				klog.V(3).InfoS("Try to allocate resource for job in hyperNode", "job", job.UID, "hyperNode", hyperNode.Name)

				for !jobWorksheetCopy.subJobs.Empty() {
					subJob := jobWorksheetCopy.subJobs.Pop().(*api.SubJobInfo)
					subJobWorksheet := jobWorksheetCopy.subJobWorksheets[subJob.UID]

					stmt, allocationScore := alloc.allocateForSubJob(subJob, subJobWorksheet, hyperNode, jobHyperNodeFitErrorBaseline)

					if stmt != nil && len(stmt.Operations()) > 0 {
						stmtList = append(stmtList, stmt)
						subJobsAllocationScore += allocationScore
						// push back when subJob is ready and remain pending task
						if !subJobWorksheet.Empty() {
							jobWorksheetCopy.subJobs.Push(subJob)
						}

						if ssn.JobReady(job) {
							break
						}
					}
				}
				// reset the subJobs to initial status
				alloc.recorder.RecoverSubJobStatus(job)
			})
			if len(candidateRejections) > 0 {
				if candidateRejectionsByHyperNode == nil {
					candidateRejectionsByHyperNode = make(map[string][]unschedulable.Rejection)
				}
				candidateRejectionsByHyperNode[hyperNode.Name] = candidateRejections
			}

			mergedStmt := framework.SaveOperations(stmtList...)
			if len(mergedStmt.Operations()) == 0 {
				failedCandidateRejections = append(failedCandidateRejections, candidateRejections...)
				continue // skip recording this empty solution
			}
			if ssn.JobReady(job) || ssn.JobPipelined(job) {
				stmtBackup[hyperNode.Name] = mergedStmt                          // backup successful solution
				jobWorksheetsBackup[hyperNode.Name] = jobWorksheetCopy           // backup remains subJobs
				subJobsAllocationScores[hyperNode.Name] = subJobsAllocationScore // save the subJobs allocation score of the job
			} else {
				failedCandidateRejections = append(failedCandidateRejections, candidateRejections...)
			}

			// dry run in every hyperNode
			for _, stmt := range stmtList {
				stmt.Discard()
			}
		}

		if len(subJobsAllocationScores) == 0 {
			klog.V(5).InfoS("Find solution for job fail", "job", job.UID, "gradient", gradient)
			continue // try next gradient
		}

		bestHyperNode, err := alloc.selectBestHyperNodeForJob(subJobsAllocationScores, job)
		if err != nil {
			klog.ErrorS(err, "Cannot find best hyper node for job", "job", job.UID, "gradient", gradient)
			return nil
		}

		// recover the stmt
		bestStmt := stmtBackup[bestHyperNode]
		finalStmt := framework.NewStatement(ssn)
		if err = finalStmt.RecoverOperations(bestStmt); err != nil {
			klog.ErrorS(err, "Failed to recover operations", "job", job.UID, "hyperNode", bestHyperNode)
			return nil
		}

		// inherit the remains worksheet after allocate to the best hyperNode
		jobWorksheet.ShallowCopyFrom(jobWorksheetsBackup[bestHyperNode])
		if len(candidateRejectionsByHyperNode) > 0 {
			hardMode, highestAllowedTier := job.IsHardTopologyMode()
			recordAllowedCandidateRejections(ssn, job.UID, bestHyperNode, hardMode, highestAllowedTier, candidateRejectionsByHyperNode)
		}

		alloc.recorder.SaveJobDecision(job.UID, bestHyperNode)
		klog.V(3).InfoS("Allocate job to hyperNode success", "job", job.UID, "hyperNode", bestHyperNode)

		return finalStmt
	}

	recordJobRejections(ssn, job.UID, failedCandidateRejections)
	klog.V(5).InfoS("Cannot find any solution for job", "job", job.UID)
	return nil
}

func (alloc *Action) allocateForSubJob(
	subJob *api.SubJobInfo,
	subJobWorksheet *SubJobWorksheet,
	hyperNodeForJob *api.HyperNodeInfo,
	jobHyperNodeFitErrorBaseline string,
) (*framework.Statement, float64) {
	ssn := alloc.session
	job := ssn.Jobs[subJob.Job]

	if subJobWorksheet == nil || subJobWorksheet.Empty() {
		klog.V(4).InfoS("Empty subJob worksheet", "job", subJob.Job, "subJob", subJob.UID)
		return nil, 0
	}

	klog.V(3).InfoS("Try to allocate resource for subJob", "job", subJob.Job, "subJob", subJob.UID,
		"allocatedHyperNode", subJob.AllocatedHyperNode, "nominatedHyperNode", subJob.NominatedHyperNode,
		"taskNum", subJobWorksheet.tasks.Len())

	if subJob.NominatedHyperNode != "" {
		if stmt, score, ok := alloc.allocateFromNomination(subJob, subJobWorksheet, hyperNodeForJob); ok {
			return stmt, score
		}
	}

	var failedCandidateRejections []unschedulable.Rejection
	hyperNodeGradients, gradientStats := ssn.HyperNodeGradientForSubJobFn(subJob, hyperNodeForJob, api.PurposeAllocate)
	minResource := subJob.GetMinResources()
	hyperNodeGradients, resourceStats := FilterGradientsByMinResource(
		ssn, hyperNodeGradients, minResource, subJob.AllocatedHyperNode,
	)
	if len(hyperNodeGradients) == 0 {
		job.MergeSubJobHyperNodeFitErrors(jobHyperNodeFitErrorBaseline, subJob.UID, gradientStats, resourceStats,
			minResource, ssn.HyperNodesSetByTier, ssn.HyperNodeTierNameMap, ssn.HyperNodes)
		klog.V(3).InfoS("No hyperNode gradient for subJob", "job", subJob.Job, "subJob", subJob.UID,
			"fitError", job.JobFitErrors)
		return nil, 0
	}
	for gradient, hyperNodes := range hyperNodeGradients {
		stmtBackup := make(map[string]*framework.Statement)         // backup the statement after the subJob is allocated to a hyperNode
		subJobWorksheetsBackup := make(map[string]*SubJobWorksheet) // backup the subJob worksheet after the subJob is allocated to a hyperNode
		var candidateRejectionsByHyperNode map[string][]unschedulable.Rejection

		for _, hyperNode := range hyperNodes {
			var stmt *framework.Statement
			var subJobWorksheetCopy *SubJobWorksheet
			placementBeforeTry := captureHyperNodePlacement(job, subJob)
			candidateRejections := ssn.CollectJobRejections(job.UID, func() {
				// Clone subJobWorksheet and rest subJob's fit err to make sure it's a clean cache when everytime filter a hyperNode and do not affect each other between hyperNodes.
				job.ResetSubJobFitErr(subJob.UID)
				subJobWorksheetCopy = subJobWorksheet.Clone()

				klog.V(3).InfoS("Try to allocate resource for tasks in subJob", "job", subJob.Job,
					"subJob", subJob.UID, "taskNum", subJobWorksheetCopy.tasks.Len(), "hyperNode", hyperNode.Name)
				stmt = alloc.allocateResourcesForTasks(subJob, subJobWorksheetCopy.tasks, hyperNode.Name)
			})
			if len(candidateRejections) > 0 {
				if candidateRejectionsByHyperNode == nil {
					candidateRejectionsByHyperNode = make(map[string][]unschedulable.Rejection)
				}
				candidateRejectionsByHyperNode[hyperNode.Name] = candidateRejections
			}

			if stmt != nil && len(stmt.Operations()) > 0 {
				stmtBackup[hyperNode.Name] = framework.SaveOperations(stmt)  // backup successful solution
				subJobWorksheetsBackup[hyperNode.Name] = subJobWorksheetCopy // backup remains tasks
				stmt.Discard()                                               // dry run in every hyperNode
			} else {
				failedCandidateRejections = append(failedCandidateRejections, candidateRejections...)
			}
			restoreHyperNodePlacement(job, subJob, placementBeforeTry)
		}

		if len(stmtBackup) == 0 {
			klog.V(5).InfoS("Find solution for subJob fail", "subJob", subJob.UID, "gradient", gradient)
			continue // try next gradient
		}

		// select the best solution
		bestHyperNode, bestScore, err := alloc.selectBestHyperNodeForSubJob(stmtBackup, subJob)
		if err != nil {
			klog.ErrorS(err, "Cannot find best hyper node for subJob", "subJob", subJob.UID, "gradient", gradient)
			return nil, 0
		}

		// recover the stmt and update subJob's allocatedHyperNode field
		bestStmt := stmtBackup[bestHyperNode]
		finalStmt := framework.NewStatement(ssn)
		if err = finalStmt.RecoverOperations(bestStmt); err != nil {
			klog.ErrorS(err, "Failed to recover operations", "subJob", subJob.UID, "hyperNode", bestHyperNode)
			return nil, 0
		}
		newAllocatedHyperNode := ssn.HyperNodes.GetLCAHyperNode(subJob.AllocatedHyperNode, bestHyperNode)
		subJob.AllocatedHyperNode = newAllocatedHyperNode
		updateJobAllocatedHyperNodeFromSubJob(ssn, job, subJob, newAllocatedHyperNode)

		// inherit the remains worksheet after allocate to the best hyperNode
		subJobWorksheet.ShallowCopyFrom(subJobWorksheetsBackup[bestHyperNode])
		if len(candidateRejectionsByHyperNode) > 0 {
			hardMode, highestAllowedTier := subJob.IsHardTopologyMode()
			recordAllowedCandidateRejections(ssn, job.UID, bestHyperNode, hardMode, highestAllowedTier, candidateRejectionsByHyperNode)
		}

		alloc.recorder.SaveSubJobDecision(subJob.Job, hyperNodeForJob.Name, subJob.UID, newAllocatedHyperNode)
		klog.V(3).InfoS("Allocate subJob to hyperNode success", "subJob", subJob.UID,
			"hyperNode", bestHyperNode, "score", bestScore, "newAllocatedHyperNode", newAllocatedHyperNode)

		return finalStmt, bestScore
	}

	recordJobRejections(ssn, job.UID, failedCandidateRejections)
	klog.V(5).InfoS("Cannot find any solution for subJob", "subJob", subJob.UID)
	return nil, 0
}

// recordJobRejections adds collected trial rejections to the Session aggregate.
func recordJobRejections(ssn *framework.Session, jobID api.JobID, rejections []unschedulable.Rejection) {
	for _, rejection := range rejections {
		ssn.AddRejectionWithKeys(jobID, rejection.Plugin, rejection.Source, rejection.HintKeys, rejection.Tasks...)
	}
}

// recordAllowedCandidateRejections records rejections from candidates that
// remain reachable after the selected HyperNode constrains future searches.
func recordAllowedCandidateRejections(
	ssn *framework.Session,
	jobID api.JobID,
	bestHyperNode string,
	hardTopology bool,
	highestAllowedTier int,
	rejectionsByHyperNode map[string][]unschedulable.Rejection,
) {
	for candidate, rejections := range rejectionsByHyperNode {
		if candidate != bestHyperNode {
			if !hardTopology {
				continue
			}
			commonAncestor := ssn.HyperNodes.GetLCAHyperNode(bestHyperNode, candidate)
			ancestor, found := ssn.HyperNodes[commonAncestor]
			if !found || ancestor.Tier() > highestAllowedTier {
				continue
			}
		}
		recordJobRejections(ssn, jobID, rejections)
	}
}

// selectBestHyperNodeForJob return the best hyperNode for the job,
// it will score and select the best hyperNode among all available hyperNodes.
func (alloc *Action) selectBestHyperNodeForJob(subJobsAllocationScores map[string]float64, job *api.JobInfo) (string, error) {
	highestScore := math.Inf(-1)
	bestHyperNode := ""
	for hyperNode, score := range subJobsAllocationScores {
		if score > highestScore {
			highestScore = score
			bestHyperNode = hyperNode
		}
	}

	if bestHyperNode == "" {
		return "", fmt.Errorf("no solution found for job %s", job.UID)
	}

	return bestHyperNode, nil
}

// selectBestHyperNodeForSubJob return the best hyperNode for the subJob,
// it will score and select the best hyperNode among all available hyperNodes.
func (alloc *Action) selectBestHyperNodeForSubJob(stmts map[string]*framework.Statement, subJob *api.SubJobInfo) (string, float64, error) {
	if len(stmts) <= 0 {
		return "", 0, fmt.Errorf("no solution found for subJob %s", subJob.UID)
	}

	ssn := alloc.session
	candidateHyperNodeGroups := make(map[string][]*api.NodeInfo)
	for hyperNode := range stmts {
		candidateHyperNodeGroups[hyperNode] = ssn.RealNodesList[hyperNode]
	}

	hyperNodeScores, err := util.PrioritizeHyperNodes(candidateHyperNodeGroups, subJob, ssn.HyperNodeOrderMapFn)
	if err != nil {
		return "", 0, fmt.Errorf("prioritize hyperNodes for subJob %s fail: %w", subJob.UID, err)
	}

	bestHyperNode, bestScore := util.SelectBestHyperNodeAndScore(hyperNodeScores)
	if bestHyperNode == "" {
		return "", 0, fmt.Errorf("cannot find best hyperNode for subJob %s", subJob.UID)
	}
	return bestHyperNode, bestScore, nil
}

// nominationPlanEntry pairs a pending task with its NominatedHyperNode leaf node.
type nominationPlanEntry struct {
	task *api.TaskInfo
	node *api.NodeInfo
}

// allocateFromNomination is the quick path to allocate a subJob's pending
// tasks based on NominatedHyperNode + per-task NominatedNodeName, skipping
// the gradient search. On any validation miss it clears the nomination so
// the caller falls back to the regular allocate path.
func (alloc *Action) allocateFromNomination(subJob *api.SubJobInfo, subJobWorksheet *SubJobWorksheet, hyperNodeForJob *api.HyperNodeInfo) (stmt *framework.Statement, score float64, ok bool) {
	ssn := alloc.session
	job := ssn.Jobs[subJob.Job]
	queue := ssn.Queues[job.Queue]
	pinned := subJob.NominatedHyperNode

	defer func() {
		if !ok {
			invalidateSubJobNomination(subJob, subJobWorksheet)
		}
	}()

	if !alloc.nominationSatisfiesHyperNodeConstraints(job, subJob, hyperNodeForJob, pinned) {
		klog.V(3).InfoS("NominatedHyperNode no longer satisfies required topology constraints, falling back to normal allocation process",
			"job", job.UID, "subJob", subJob.UID, "nominatedHyperNode", pinned)
		return nil, 0, false
	}

	leafNodes, exist := ssn.RealNodesList[pinned]
	if !exist || len(leafNodes) == 0 {
		klog.V(3).InfoS("NominatedHyperNode no longer in topology, falling back to normal allocation process",
			"subJob", subJob.UID, "nominatedHyperNode", pinned)
		return nil, 0, false
	}
	leafNodeNames := sets.New[string]()
	for _, n := range leafNodes {
		if n != nil {
			leafNodeNames.Insert(n.Name)
		}
	}

	plan, validated := alloc.validateNomination(subJob, subJobWorksheet, queue, leafNodeNames)
	if !validated {
		return nil, 0, false
	}

	stmt = framework.NewStatement(ssn)
	for _, p := range plan {
		if shouldTrackHyperNodePlacement(ssn, subJob) {
			p.task.JobAllocatedHyperNode = pinned
		}
		if err := alloc.allocateResourcesForTask(stmt, p.task, p.node, job); err != nil {
			klog.ErrorS(err, "Allocate from nomination fail, falling back to normal allocation process",
				"subJob", subJob.UID, "task", p.task.UID, "node", p.node.Name)
			stmt.Discard()
			return nil, 0, false
		}
	}

	// Validation ran on a clone of tasks; drain the real worksheet so
	// allocateForSubJob's caller observes Empty() and does not re-enqueue
	// this subJob into the gradient search.
	for !subJobWorksheet.tasks.Empty() {
		subJobWorksheet.tasks.Pop()
	}
	newAllocatedHyperNode := ssn.HyperNodes.GetLCAHyperNode(subJob.AllocatedHyperNode, pinned)
	subJob.AllocatedHyperNode = newAllocatedHyperNode
	updateJobAllocatedHyperNodeFromSubJob(ssn, job, subJob, newAllocatedHyperNode)
	alloc.recorder.SaveSubJobDecision(subJob.Job, hyperNodeForJob.Name, subJob.UID, newAllocatedHyperNode)
	klog.V(3).InfoS("Allocate subJob from nomination success", "subJob", subJob.UID,
		"nominatedHyperNode", pinned, "newAllocatedHyperNode", newAllocatedHyperNode)
	return stmt, 0, true
}

func (alloc *Action) nominationSatisfiesHyperNodeConstraints(
	job *api.JobInfo,
	subJob *api.SubJobInfo,
	root *api.HyperNodeInfo,
	pinned string,
) bool {
	ssn := alloc.session
	subJobHardTopology, _ := subJob.IsHardTopologyMode()
	jobHasRequiredTopology := job.ContainsHardTopology() || job.ContainsHardPodGroupAntiAffinity()
	if !jobHasRequiredTopology && !subJobHardTopology {
		return true
	}
	if jobHasRequiredTopology && !ssn.HyperNodeContainsNomination(job, nil, root, pinned) {
		return false
	}
	if !subJobHardTopology && !job.ContainsHardPodGroupAntiAffinity() {
		return true
	}
	return ssn.HyperNodeContainsNomination(job, subJob, root, pinned)
}

// validateNomination checks each pending task's NominatedNodeName against the
// pinned hyperNode's leaf set plus PrePredicate/Predicate. On any miss the
// caller invalidates the nomination.
//
// TODO: the per-task check sequence overlaps with allocateResourcesForTasks's
// pre-bind path; consider unifying once we are ready to touch the regular
// allocate path.
func (alloc *Action) validateNomination(subJob *api.SubJobInfo, subJobWorksheet *SubJobWorksheet, queue *api.QueueInfo, leafNodeNames sets.Set[string]) ([]nominationPlanEntry, bool) {
	ssn := alloc.session
	pinned := subJob.NominatedHyperNode
	ph := util.NewPredicateHelper()
	plan := make([]nominationPlanEntry, 0, subJobWorksheet.tasks.Len())
	preview := subJobWorksheet.tasks.Clone()
	for !preview.Empty() {
		task := preview.Pop().(*api.TaskInfo)
		if !ssn.Allocatable(queue, task) {
			klog.V(3).InfoS("Task with nominated node is not allocatable, falling back to normal allocation process",
				"queue", queue.Name, "subJob", subJob.UID, "task", task.UID)
			return nil, false
		}
		nominated := task.Pod.Status.NominatedNodeName
		if nominated == "" {
			klog.V(3).InfoS("Task missing NominatedNodeName under NominatedHyperNode, falling back to normal allocation process",
				"subJob", subJob.UID, "task", task.UID, "nominatedHyperNode", pinned)
			return nil, false
		}
		if !leafNodeNames.Has(nominated) {
			klog.V(3).InfoS("Task NominatedNodeName outside NominatedHyperNode leaf set, falling back to normal allocation process",
				"subJob", subJob.UID, "task", task.UID, "nominated", nominated, "nominatedHyperNode", pinned)
			return nil, false
		}
		nodeInfo, ok := ssn.Nodes[nominated]
		if !ok || nodeInfo == nil {
			klog.V(3).InfoS("NominatedNodeName not found in session nodes, falling back to normal allocation process",
				"subJob", subJob.UID, "task", task.UID, "nominated", nominated)
			return nil, false
		}
		if err := ssn.PrePredicateFn(task); err != nil {
			klog.V(3).InfoS("PrePredicate failed against nominated node, falling back to normal allocation process",
				"subJob", subJob.UID, "task", task.UID, "node", nominated, "err", err)
			return nil, false
		}
		predicateNodes, _ := ph.PredicateNodes(task, []*api.NodeInfo{nodeInfo}, alloc.predicate, alloc.enablePredicateErrorCache, ssn.NodesInShard)
		if len(predicateNodes) == 0 {
			klog.V(3).InfoS("Predicate failed against nominated node, falling back to normal allocation process",
				"subJob", subJob.UID, "task", task.UID, "node", nominated)
			return nil, false
		}
		plan = append(plan, nominationPlanEntry{task: task, node: nodeInfo})
	}
	return plan, true
}

func clearTaskNomination(task *api.TaskInfo) {
	if task.Pod == nil || task.Pod.Status.NominatedNodeName == "" {
		return
	}
	// Remember the old hint so the cache can write back an explicit clear.
	task.ExpiredNominatedNode = task.Pod.Status.NominatedNodeName
	// TaskInfo.Clone shares the informer's Pod with the scheduler cache.
	task.Pod = task.Pod.DeepCopy()
	task.Pod.Status.NominatedNodeName = ""
}

func invalidateSubJobNomination(subJob *api.SubJobInfo, subJobWorksheet *SubJobWorksheet) {
	subJob.ClearNomination()
	if subJobWorksheet == nil {
		return
	}
	preview := subJobWorksheet.tasks.Clone()
	for !preview.Empty() {
		clearTaskNomination(preview.Pop().(*api.TaskInfo))
	}
}

func (alloc *Action) allocateResourcesForTasks(subJob *api.SubJobInfo, tasks *util.PriorityQueue, hyperNode string) *framework.Statement {
	ssn := alloc.session

	job := ssn.Jobs[subJob.Job]
	queue := ssn.Queues[job.Queue]
	nodes, exist := ssn.RealNodesList[hyperNode]
	if !exist || len(nodes) == 0 {
		klog.V(4).InfoS("There is no node in hyperNode", "job", job.UID, "hyperNode", hyperNode)
		return nil
	}

	// Keep the sampling target based on the original scope, before queue filtering.
	numNodesToFind := util.CalculateNumOfFeasibleNodesToFind(int32(len(nodes)))

	// Cache static queue constraints separately for each HyperNode scope.
	// All dynamic predicates still run for each task.
	cacheKey := queueNodeCacheKey{queueID: queue.UID, hyperNode: hyperNode}
	if cached, found := alloc.queueNodes[cacheKey]; found {
		nodes = cached
	} else {
		nodes = ssn.QueueNodeFilterFn(queue, nodes)
		alloc.queueNodes[cacheKey] = nodes
	}

	nodeNameSet := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if n != nil {
			nodeNameSet[n.Name] = struct{}{}
		}
	}

	stmt := framework.NewStatement(ssn)
	ph := util.NewPredicateHelperWithFeasibleNodeTarget(numNodesToFind)

	allocatedHyperNode := subJob.AllocatedHyperNode
	trackHyperNodePlacement := shouldTrackHyperNodePlacement(ssn, subJob)
	placementAtStart := captureHyperNodePlacement(job, subJob)

	for !tasks.Empty() {
		task := tasks.Pop().(*api.TaskInfo)
		if !ssn.Allocatable(queue, task) {
			klog.V(3).Infof("Queue <%s> is overused when considering task <%s>, ignore it.", queue.Name, task.Name)
			continue
		}

		// If task passed allocation check and has the QueueAllocationGate, initiate async gate removal.
		// Gate will be removed by the background worker (best effort).
		if utilfeature.DefaultFeatureGate.Enabled(features.SchedulingGatesQueueAdmission) &&
			task.SchGated && api.HasQueueAllocationGateAnnotation(task.Pod) {
			klog.V(3).Infof("Task %s/%s has the QueueAllocationGate, queue async gate removal", task.Namespace, task.Name)
			ssn.SchGateManager().Enqueue(task)
		}

		// Skip gated tasks. If someone added the Volcano gate without the opt-in annotation,
		// warn them since the gate will never be removed automatically.
		if task.SchGated {
			if api.HasOnlyVolcanoSchedulingGate(task.Pod) && !api.HasQueueAllocationGateAnnotation(task.Pod) {
				klog.Warningf("Task %s/%s has Volcano scheduling gate but missing the opt-in annotation %q; gate will not be removed automatically",
					task.Namespace, task.Name, schedulingv1beta1.QueueAllocationGateKey)
			}
			continue
		}

		// check if the task with its spec has already predicates failed
		if job.TaskHasFitErrors(subJob.UID, task) {
			msg := fmt.Sprintf("Task %s with role spec %s has already predicated failed, skip", task.Name, task.TaskRole)
			klog.V(5).Info(msg)
			fitErrors := api.NewFitErrors()
			fitErrors.SetError(msg)
			job.NodesFitErrors[task.UID] = fitErrors
			continue
		}

		klog.V(3).Infof("There are <%d> nodes for Job <%v/%v>", len(nodes), job.Namespace, job.Name)

		if err := ssn.PrePredicateFn(task); err != nil {
			klog.V(3).Infof("PrePredicate for task %s/%s failed for: %v", task.Namespace, task.Name, err)
			fitErrors := api.NewFitErrors()
			for _, ni := range nodes {
				fitErrors.SetNodeError(ni.Name, err)
			}
			job.NodesFitErrors[task.UID] = fitErrors
			if job.NeedContinueAllocating(subJob.UID) {
				continue
			}
			break
		}

		var predicateNodes []*api.NodeInfo
		var fitErrors *api.FitErrors

		// "NominatedNodeName" can potentially be set in a previous scheduling cycle as a result of preemption.
		// This node is likely the only candidate that will fit the pod, and hence we try it first before iterating over all nodes.
		// Only honor it when the nominated node belongs to this iteration's leaf set (defense in depth against cross-domain leaks).
		if nominated := task.Pod.Status.NominatedNodeName; len(nominated) > 0 {
			if _, inLeafSet := nodeNameSet[nominated]; inLeafSet {
				if nominatedNodeInfo, ok := ssn.Nodes[nominated]; ok && task.InitResreq.LessEqual(nominatedNodeInfo.FutureIdle(), api.Zero) {
					predicateNodes, fitErrors = ph.PredicateNodes(task, []*api.NodeInfo{nominatedNodeInfo}, alloc.predicate, alloc.enablePredicateErrorCache, ssn.NodesInShard)
				}
			}
		}

		// If the nominated node is not found or the nominated node is not suitable for the task, we need to find a suitable node for the task from all nodes.
		if len(predicateNodes) == 0 {
			predicateNodes, fitErrors = ph.PredicateNodes(task, nodes, alloc.predicate, alloc.enablePredicateErrorCache, ssn.NodesInShard)
		}

		if len(predicateNodes) == 0 {
			// TODO: Need to add PostFilter extension point implementation here. For example, the DRA plugin includes the PostFilter extension point,
			// but the DRA's PostFilter only occurs in extreme error conditions: Suppose a pod uses two claims. In the first scheduling attempt,
			// a node is picked and PreBind manages to update the first claim so that it is allocated and reserved for the pod.
			// But then updating the second claim fails (e.g., apiserver down) and the scheduler has to retry. During the next pod scheduling attempt,
			// the original node is no longer usable for other reasons. Other nodes are not usable either because of the allocated claim.
			// The DRA scheduler plugin detects that and then when scheduling fails (= no node passed filtering), it recovers by de-allocating the allocated claim in PostFilter.
			if fitErrors != nil && hyperNode != framework.ClusterTopHyperNode {
				fitErrors.SetHyperNode(hyperNode)
			}
			job.NodesFitErrors[task.UID] = fitErrors
			// Record every predicate plugin that rejected the task on the checked nodes
			if fitErrors != nil && ssn.RejectionTrackingEnabled() {
				for plugin := range fitErrors.UnschedulablePlugins() {
					if plugin == resourcefit.ProviderName {
						if keys, complete := resourcefit.RejectionKeys(task, fitErrors, ssn.Nodes); complete {
							ssn.AddRejectionWithKeys(job.UID, plugin, unschedulable.RejectionPredicate, keys, task.UID)
							continue
						}
					}
					ssn.AddRejection(job.UID, plugin, unschedulable.RejectionPredicate, task.UID)
				}
			}
			// Assume that all left tasks are allocatable, but can not meet gang-scheduling min member,
			// so we should break from continuously allocating.
			// otherwise, should continue to find other allocatable task
			if job.NeedContinueAllocating(subJob.UID) {
				continue
			}
			break
		}

		if trackHyperNodePlacement {
			task.JobAllocatedHyperNode = allocatedHyperNode
		}

		bestNode, _ := alloc.prioritizeNodes(ssn, task, predicateNodes)
		if bestNode == nil {
			continue
		}

		if err := alloc.allocateResourcesForTask(stmt, task, bestNode, job); err != nil {
			klog.ErrorS(err, "Allocate resources for task fail", "task", task.Name)
			continue
		}

		if trackHyperNodePlacement {
			allocatedHyperNode = getNewAllocatedHyperNode(ssn, bestNode.Name, allocatedHyperNode)
			subJob.AllocatedHyperNode = allocatedHyperNode
			updateJobAllocatedHyperNodeFromSubJob(ssn, job, subJob, allocatedHyperNode)
		}

		if ssn.SubJobReady(job, subJob) {
			break
		}
	}

	if ssn.SubJobReady(job, subJob) {
		klog.V(3).InfoS("SubJob ready, return statement", "job", job.UID, "subJob", subJob.UID)
		if subJob.IsSoftTopologyMode() {
			subJob.AllocatedHyperNode = allocatedHyperNode
		}
		return stmt
	} else if ssn.SubJobPipelined(job, subJob) {
		klog.V(3).InfoS("SubJob pipelined, return statement", "job", job.UID, "subJob", subJob.UID)
		return stmt
	}

	stmt.Discard()
	if trackHyperNodePlacement {
		restoreHyperNodePlacement(job, subJob, placementAtStart)
	}
	return nil
}

// getNewAllocatedHyperNode Obtain the newly allocated hyperNode for the job in soft topology mode
func getNewAllocatedHyperNode(ssn *framework.Session, bestNode string, jobAllocatedHyperNode string) string {
	hyperNode := ssn.HyperNodeIndex().NodeToHyperNode[bestNode]
	if hyperNode != "" {
		if jobAllocatedHyperNode == "" {
			return hyperNode
		}
		return ssn.HyperNodeIndex().LowestCommonAncestor(hyperNode, jobAllocatedHyperNode)
	}
	return jobAllocatedHyperNode
}

type hyperNodePlacement struct {
	jobAllocatedHyperNode    string
	subJobAllocatedHyperNode string
	allocatedHyperNodeDirty  bool
}

func captureHyperNodePlacement(job *api.JobInfo, subJob *api.SubJobInfo) hyperNodePlacement {
	return hyperNodePlacement{
		jobAllocatedHyperNode:    job.AllocatedHyperNode,
		subJobAllocatedHyperNode: subJob.AllocatedHyperNode,
		allocatedHyperNodeDirty:  job.AllocatedHyperNodeDirty,
	}
}

func restoreHyperNodePlacement(job *api.JobInfo, subJob *api.SubJobInfo, placement hyperNodePlacement) {
	job.AllocatedHyperNode = placement.jobAllocatedHyperNode
	subJob.AllocatedHyperNode = placement.subJobAllocatedHyperNode
	job.AllocatedHyperNodeDirty = placement.allocatedHyperNodeDirty
}

func shouldTrackHyperNodePlacement(ssn *framework.Session, subJob *api.SubJobInfo) bool {
	return subJob.WithNetworkTopology() || ssn.PodGroupPlacementEnabled(subJob.Job)
}

func updateJobAllocatedHyperNodeFromSubJob(
	ssn *framework.Session,
	job *api.JobInfo,
	subJob *api.SubJobInfo,
	subJobAllocatedHyperNode string,
) {
	if !shouldTrackHyperNodePlacement(ssn, subJob) || subJobAllocatedHyperNode == "" {
		return
	}
	// Session reservations may never reach the cache (Pipeline or failed bind).
	// Invalidate even when only a SubJob changes and the Job LCA stays the same.
	job.AllocatedHyperNodeDirty = true
	ssn.MarkJobDirty(job.UID)
	jobAllocatedHyperNode := subJobAllocatedHyperNode
	if job.AllocatedHyperNode != "" {
		jobAllocatedHyperNode = ssn.HyperNodeIndex().LowestCommonAncestor(job.AllocatedHyperNode, subJobAllocatedHyperNode)
	}
	if job.AllocatedHyperNode == jobAllocatedHyperNode {
		return
	}
	job.AllocatedHyperNode = jobAllocatedHyperNode
}

// prioritizeNodes selects the highest score node.
func (alloc *Action) prioritizeNodes(ssn *framework.Session, task *api.TaskInfo, predicateNodes []*api.NodeInfo) (*api.NodeInfo, float64) {
	// Candidate nodes are divided into two gradients:
	// - the first gradient node: a list of free nodes that satisfy the task resource request;
	// - The second gradient node: the node list whose sum of node idle resources and future idle meets the task resource request;
	// Score the first gradient node first. If the first gradient node meets the requirements, ignore the second gradient node list,
	// otherwise, score the second gradient node and select the appropriate node.
	shardingMode := options.ServerOpts.ShardingMode
	var candidateNodes [][]*api.NodeInfo
	var idleCandidateNodes []*api.NodeInfo
	var futureIdleCandidateNodes []*api.NodeInfo
	var idleCandidateNodesInOtherShards []*api.NodeInfo
	var futureIdleCandidateNodesInOtherShards []*api.NodeInfo
	// A node marked DRAFutureIdle belongs to the second gradient even if its CPU is idle:
	// the DRA devices of the task are still held by releasing pods there.
	cycleState := ssn.GetCycleState(task.UID)
	for _, n := range predicateNodes {
		if task.InitResreq.LessEqual(n.Idle, api.Zero) && !pluginutil.IsDRAFutureIdle(cycleState, n.Name) {
			if shardingMode == commonutil.SoftShardingMode && !ssn.NodesInShard.Has(n.Name) {
				idleCandidateNodesInOtherShards = append(idleCandidateNodesInOtherShards, n)
			} else {
				idleCandidateNodes = append(idleCandidateNodes, n)
			}
		} else if task.InitResreq.LessEqual(n.FutureIdle(), api.Zero) {
			if shardingMode == commonutil.SoftShardingMode && !ssn.NodesInShard.Has(n.Name) {
				futureIdleCandidateNodesInOtherShards = append(futureIdleCandidateNodesInOtherShards, n)
			} else {
				futureIdleCandidateNodes = append(futureIdleCandidateNodes, n)
			}
		} else {
			klog.V(5).Infof("Predicate filtered node %v, idle: %v and future idle: %v do not meet the requirements of task: %v",
				n.Name, n.Idle, n.FutureIdle(), task.Name)
		}
	}

	// To allocate to nodes with enough resource and nodes within shard of this scheduler first, allocation of Pod follow below order:
	// 1. Node with IDLE resource in shard for this scheduler
	// 2. Node with IDLE resource in shard for other scheduler  (empty if sharding mode is not soft)
	// 3. Node with Future IDLE resource in shard for this scheduler
	// 4. Node with Future IDLE resource in shard for other scheduler (empty if sharding mode is not soft)
	candidateNodes = append(candidateNodes, idleCandidateNodes)
	candidateNodes = append(candidateNodes, idleCandidateNodesInOtherShards)
	candidateNodes = append(candidateNodes, futureIdleCandidateNodes)
	candidateNodes = append(candidateNodes, futureIdleCandidateNodesInOtherShards)

	var bestNode *api.NodeInfo
	var higestScore float64
	for index, nodes := range candidateNodes {
		if klog.V(5).Enabled() {
			for _, node := range nodes {
				klog.V(5).Infof("node %v, idle: %v, future idle: %v", node.Name, node.Idle, node.FutureIdle())
			}
		}
		switch {
		case len(nodes) == 0:
			klog.V(5).Infof("Task: %v, no matching node is found in the candidateNodes（index: %d） list.", task.Name, index)
		case len(nodes) == 1: // If only one node after predicate, just use it.
			bestNode = nodes[0]
		case len(nodes) > 1: // If more than one node after predicate, using "the best" one
			nodeScores := util.PrioritizeNodes(task, nodes, ssn.BatchNodeOrderFn, ssn.NodeOrderMapFn, ssn.NodeOrderReduceFn)

			bestNode = ssn.BestNodeFn(task, nodeScores)
			if bestNode == nil {
				bestNode, higestScore = util.SelectBestNodeAndScore(nodeScores)
			}
		}

		// If a proper node is found in idleCandidateNodes, skip futureIdleCandidateNodes and directly return the node information.
		if bestNode != nil {
			break
		}
	}
	return bestNode, higestScore
}

func (alloc *Action) allocateResourcesForTask(stmt *framework.Statement, task *api.TaskInfo, node *api.NodeInfo, job *api.JobInfo) (err error) {
	// Allocate idle resource to the task. Bind only if its DRA devices are free now: on a
	// DRAFutureIdle node they are still held by releasing pods, so the task is pipelined.
	if task.InitResreq.LessEqual(node.Idle, api.Zero) && !pluginutil.IsDRAFutureIdle(alloc.session.GetCycleState(task.UID), node.Name) {
		klog.V(3).Infof("Binding Task <%v/%v> to node <%v>", task.Namespace, task.Name, node.Name)
		if err = stmt.Allocate(task, node); err != nil {
			klog.Errorf("Failed to bind Task %v on %v in Session %v, err: %v",
				task.UID, node.Name, alloc.session.UID, err)
		} else {
			metrics.UpdateE2eSchedulingDurationByJob(job.Name, string(job.Queue), job.Namespace, metrics.Duration(job.CreationTimestamp.Time))
			metrics.UpdateE2eSchedulingLastTimeByJob(job.Name, string(job.Queue), job.Namespace, time.Now())
		}
		return
	}

	klog.V(3).Infof("Predicates failed in allocate for task <%s/%s> on node <%s> with limited resources",
		task.Namespace, task.Name, node.Name)

	// Allocate releasing resource to the task if any.
	if task.InitResreq.LessEqual(node.FutureIdle(), api.Zero) {
		klog.V(3).Infof("Pipelining Task <%v/%v> to node <%v> for <%v> on <%v>",
			task.Namespace, task.Name, node.Name, task.InitResreq, node.Releasing)
		if err = stmt.Pipeline(task, node.Name, false); err != nil {
			klog.Errorf("Failed to pipeline Task %v on %v in Session %v for %v.",
				task.UID, node.Name, alloc.session.UID, err)
		} else {
			metrics.UpdateE2eSchedulingDurationByJob(job.Name, string(job.Queue), job.Namespace, metrics.Duration(job.CreationTimestamp.Time))
			metrics.UpdateE2eSchedulingLastTimeByJob(job.Name, string(job.Queue), job.Namespace, time.Now())
		}
	}
	return
}

func (alloc *Action) predicate(task *api.TaskInfo, node *api.NodeInfo) error {
	// Check for Resource Predicate
	var statusSets api.StatusSets
	if ok, resources := task.InitResreq.LessEqualWithResourcesName(node.FutureIdle(), api.Zero); !ok {
		statusSets = append(statusSets, &api.Status{
			Code:                  api.Unschedulable,
			Reason:                api.WrapInsufficientResourceReason(resources),
			Plugin:                resourcefit.ProviderName,
			InsufficientResources: resources,
		})
		return api.NewFitErrWithStatus(task, node, statusSets...)
	}
	return alloc.session.PredicateForAllocateAction(task, node)
}

func logHyperNodeTiers(ssn *framework.Session) {
	if !klog.V(4).Enabled() || len(ssn.HyperNodesSetByTier) == 0 {
		return
	}
	total, tierCount, listing := api.FormatHyperNodeTierListing(
		ssn.HyperNodesTiers, ssn.HyperNodesSetByTier, ssn.HyperNodeTierNameMap, ssn.HyperNodes,
	)
	klog.V(4).Infof("HyperNode tiers in session %v: tierCount=%d total=%d; %s", ssn.UID, tierCount, total, listing)
}

// FilterGradientsByMinResource removes HyperNodes whose aggregate idle or future-idle
// resources cannot satisfy minResource. Existing placement skips this filter so a
// running gang remains confined to its established topology domain.
func FilterGradientsByMinResource(
	ssn *framework.Session,
	gradients [][]*api.HyperNodeInfo,
	minResource *api.Resource,
	allocatedHyperNode string,
) ([][]*api.HyperNodeInfo, *api.HyperNodeMinResourceFilterStats) {
	if allocatedHyperNode != "" || minResource == nil || len(gradients) == 0 {
		return gradients, nil
	}

	stats := &api.HyperNodeMinResourceFilterStats{
		FinalByTier:      make(map[int]int),
		ExcludedByTier:   make(map[int]int),
		ExcludedByReason: make(map[string]string),
	}
	filtered := make([][]*api.HyperNodeInfo, 0, len(gradients))
	for _, layer := range gradients {
		survivors := make([]*api.HyperNodeInfo, 0, len(layer))
		for _, hyperNode := range layer {
			if hyperNodeSatisfiesMinResource(ssn, hyperNode.Name, minResource) {
				stats.FinalByTier[hyperNode.Tier()]++
				survivors = append(survivors, hyperNode)
				continue
			}
			stats.ExcludedByTier[hyperNode.Tier()]++
			stats.ExcludedByReason[hyperNode.Name] = fmt.Sprintf("minResource (%s)", minResource.String())
		}
		if len(survivors) > 0 {
			filtered = append(filtered, survivors)
		}
	}
	if len(filtered) == 0 {
		return nil, stats
	}
	return filtered, stats
}

// remainingMinResourcesForJob returns the effective minimum resources needed to
// satisfy MinAvailable when filtering HyperNode gradients. For a fresh job with
// no ready/waiting tasks, it preserves PodGroup.Spec.MinResources. Once tasks
// have Succeeded (or are otherwise ready/waiting) while AllocatedHyperNode is
// empty, it returns a conservative lower bound for only the remaining tasks
// needed to reach MinAvailable.
func remainingMinResourcesForJob(job *api.JobInfo) *api.Resource {
	if job == nil {
		return nil
	}
	if job.ReadyTaskNum() == 0 && job.WaitingTaskNum() == 0 {
		return job.GetMinResources()
	}
	needed := int(job.MinAvailable - job.ReadyTaskNum() - job.WaitingTaskNum() - job.PendingBestEffortTaskNum())
	result := api.EmptyResource()
	if needed <= 0 {
		return result
	}
	requests := make([]*api.Resource, 0, len(job.TaskStatusIndex[api.Pending]))
	names := sets.New[v1.ResourceName](v1.ResourceCPU, v1.ResourceMemory)
	for _, task := range job.TaskStatusIndex[api.Pending] {
		if !task.HasSchedulingResourceRequests() {
			continue
		}
		requests = append(requests, task.InitResreq)
		for name := range task.InitResreq.ScalarResources {
			names.Insert(name)
		}
	}
	needed = min(needed, len(requests))
	if needed <= 0 {
		return result
	}
	values := make([]float64, len(requests))
	for name := range names {
		for i, request := range requests {
			values[i] = request.Get(name)
		}
		slices.Sort(values)
		var total float64
		for _, value := range values[:needed] {
			total += value
		}
		switch name {
		case v1.ResourceCPU:
			result.MilliCPU = total
		case v1.ResourceMemory:
			result.Memory = total
		default:
			result.SetScalar(name, total)
		}
	}
	return result
}

func hyperNodeSatisfiesMinResource(ssn *framework.Session, hyperNodeName string, minResource *api.Resource) bool {
	nodes, ok := ssn.RealNodesSet[hyperNodeName]
	if !ok || nodes.Len() == 0 {
		return true
	}
	idle := api.EmptyResource()
	futureIdle := api.EmptyResource()
	for nodeName := range nodes {
		node, found := ssn.Nodes[nodeName]
		if !found {
			continue
		}
		idle.Add(node.Idle)
		futureIdle.Add(node.FutureIdle())
	}
	return minResource.LessEqual(idle, api.Zero) || minResource.LessEqual(futureIdle, api.Zero)
}

func (alloc *Action) UnInitialize() {}
