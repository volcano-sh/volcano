# Stable Pod and PodGroup Scheduling Diagnostics

<!-- toc -->

- [Summary](#summary)
- [Motivation](#motivation)
  - [Problems](#problems)
  - [Impact](#impact)
  - [Goals](#goals)
- [Proposal](#proposal)
  - [Pod and PodGroup Reporting](#pod-and-podgroup-reporting)
  - [Architecture](#architecture)
- [Design Details](#design-details)
  - [1. New Fields in JobInfo](#1-new-fields-in-jobinfo)
  - [2. Recording Action Results](#2-recording-action-results)
  - [3. HyperNode Attempts](#3-hypernode-attempts)
  - [4. Publishing Conditions and Events](#4-publishing-conditions-and-events)
- [Risks and Mitigations](#risks-and-mitigations)
- [Test Plan](#test-plan)
- [Related Issues and References](#related-issues-and-references)

<!-- /toc -->

## Summary

Volcano currently uses temporary scheduling results to explain why a Pod is Pending. After an allocation or Pipeline is rolled back, a message such as `can possibly be assigned to <node>` can still reach the Pod's condition and Event. Trying another node, or skipping that Pod on the next gang attempt, changes the diagnostic even though the scheduling blocker has not changed. HyperNode simulation amplifies this churn by trying and discarding placements across multiple candidate domains.

These message and reason changes defeat the existing no-op checks, causing **repeated Pod status and Event API writes**. Successful status writes also generate Pod watch notifications and informer/cache processing. With many Pending Pods, this adds API-server and scheduler work without scheduling progress. Some Pods also inherit the entire PodGroup's failure, so members of the same group can give inconsistent explanations.

Each Pod reports its own failure or waits for its PodGroup. **The PodGroup condition and Event share one summary** of Pending membership and any HyperNode capacity or placement constraints. When the Pod condition changes, its Event includes the node counts from that attempt. Retrying the same failure with different trial nodes or a longer list of rejected domains leaves the published status stable.

## Motivation

A PodGroup may require several scheduling attempts before its gang requirements can be satisfied. During each attempt, Volcano can allocate or Pipeline some Pods, stop evaluating other members, and roll back temporary placements when the group cannot proceed. HyperNode scheduling repeats this process across candidate domains.

The current reporting path builds Pod and PodGroup messages from the intermediate results of these attempts. **The messages then change from one session to the next while the scheduling blocker stays the same.** Pod and PodGroup messages also carry each other's information.

The four problems below describe this. Problems 1 to 3 change a message while the blocker stays the same, and they are the ones that cost API writes. Problem 4 makes the messages hard to read.

### Problems

#### Problem 1: A rolled-back trial node appears in the Pod message

Reported in [#6196](https://github.com/volcano-sh/volcano/issues/6196). `Statement.Discard()` saves a task's trial placement in `LastTransaction` before undoing it. `TaskSchedulingReason()` prefers that snapshot, so a Pod that is Pending again still names the node it was tried on. The report shows two Pods before and after one more session, shortened here:

```text
candidate-a, before: Pod ns/candidate-a can possibly be assigned to worker2, once resource is released and minAvailable is satisfied; HyperNode: 0/2 hyperNodes available (...)
candidate-a, after:  Pod ns/candidate-a can possibly be assigned to worker, once resource is released and minAvailable is satisfied; HyperNode: 0/2 hyperNodes available (...)

candidate-b, before: Pod ns/candidate-b can possibly be assigned to worker, once resource is released and minAvailable is satisfied; HyperNode: 0/2 hyperNodes available (...)
candidate-b, after:  HyperNode: 0/2 hyperNodes available (...)
```

Neither Pod was bound or nominated, and no victim was evicted. Any rolled-back gang attempt takes this path. Three things make the trial node change while the cluster stays the same:

- **HyperNode trials:** HyperNode scheduling tries the Job or SubJob in every candidate HyperNode and discards each trial before it selects one. Every discard overwrites `LastTransaction`, so the Pod names the node of the trial that was discarded last.
- **Equal scores:** `SelectBestNodeAndScore()` and `SelectBestHyperNodeAndScore()` pick randomly among candidates with the same score. The trial node can differ in each session.
- **Gang early exit:** Members are tried in order. When a member finds no node and the gang can no longer be satisfied, the attempt stops and the remaining members are not tried. Which member fails first depends on the nodes that the earlier members were tried on. For example, C fits only node-1. When B is tried on node-2, C and the members after it get a trial node. When B is tried on node-1, C fails and the members after it are not tried. A member after C then has a trial node in one session and none in the next. Its message loses the prefix, and for a trial allocation its reason switches between `Schedulable` and `Unschedulable`.

#### Problem 2: Node totals and per-reason counts appear in the Pod message

Reported in [#6081](https://github.com/volcano-sh/volcano/issues/6081). A Pod that finds no node reports `FitErrors.Error()`, which counts the nodes behind each reason:

```text
0/400 nodes are unavailable: 123 Insufficient cpu, 277 Insufficient memory.
```

The counts describe the whole cluster. When the idle resources of one node change, or one unrelated Pod is scheduled, they change for every Pending Pod, although each Pod still fails for the same reasons. With HyperNode scheduling, the message also starts with `In hyperNode <name>:`, which names the candidate that was tried last.

#### Problem 3: The PodGroup condition, its Event and the Pods count the same gang differently

Reported in [#6200](https://github.com/volcano-sh/volcano/issues/6200). Three code paths summarize one failed gang, each with its own count. For a PodGroup of two Pods, the report shows:

```text
PodGroup condition: 1/2 tasks in gang unschedulable: pod group is not ready, 2 Pending, 2 minAvailable; Pending: 1 Schedulable, 1 Unschedulable
PodGroup Event:     2/2 tasks in gang unschedulable: pod group is not ready, 2 Pending, 2 minAvailable; Pending: 1 Schedulable, 1 Unschedulable
Pod condition:      pod group is not ready, 2 Pending, 2 minAvailable; Pending: 1 Schedulable, 1 Unschedulable
```

- **PodGroup condition:** `gang.OnSessionClose()` subtracts the tasks that `LastTransaction` shows as placed, so its count depends on rolled-back trials.
- **PodGroup Event:** `RecordJobStatusEvent()` counts all Pending tasks.
- **Pod condition:** A Pod without its own message falls back to `job.FitError()`, the summary of the whole Job.

The `Schedulable` and `Unschedulable` counts in that summary also come from `LastTransaction`. When Problem 1 moves one Pod between the two, the PodGroup message changes, and so does the message of every Pod that uses the fallback.

#### Problem 4: Pod and PodGroup messages carry each other's information

The [Scheduling Reason](scheduling-reason.md) design puts the summary of the whole group on the Pods that were not tried. The current messages mix the two objects in both directions:

- **Group information on a Pod:** A Pod without its own message reports the Job summary, as in Problem 3. A Pod with a trial node also carries the HyperNode summary of its Job, as in Problem 1: `...; HyperNode: 0/2 hyperNodes available (...)`.
- **Pod information on the PodGroup:** The Job summary appends the node counts of one member, in the form `Node: <task name>: <its fit error>`.

Members of one group can then report three kinds of explanation: their own fit error, a rolled-back trial node, or the summary of the whole group. A user cannot tell from a Pod whether that Pod is the blocker, and has to read the PodGroup and every Pod to find the member that failed.

### Impact

Problems 1 to 3 share one cause. The published message is built from trial placements and cluster-wide counts, so it changes while the blocker stays the same.

These changing conditions defeat the existing status comparison and trigger repeated Pod status and Event API writes. Each successful Pod status update produces watch notifications and further informer/cache processing. Across large gangs and repeated HyperNode simulations, this creates sustained API-server and scheduler overhead without scheduling progress. Frequent diagnostic changes also make it harder for users to identify the actual blocker and distinguish a meaningful scheduling change from another unsuccessful retry.

Problem 4 does not add writes by itself. It spreads each change further: a change in one member's trial result or in the group summary reaches the PodGroup and every Pod that repeats the summary.

### Goals

- Stop changes caused only by trial nodes, discarded placements or gang early exit from becoming Pod status updates.
- Keep each member's failure on its Pod, and keep the PodGroup message short for a gang of any size.
- Give conditions and Events consistent messages, with the details of a failure traceable in Events, while preserving genuine changes and nomination.

## Proposal

`Discard()` saves the temporary task context in `LastTransaction` before undoing a placement. The reporting path later uses that snapshot to describe a Pending Pod. Replace this input with the task's live state and a session-local record of why it is Pending. **Actions record the scheduling result. The publisher constructs the condition and Event message at session close.**

Add `PendingTaskDiagnostics` to `JobInfo`. It records a confirmed individual failure or that a member is waiting because its gang attempt failed. A retained Pipeline, retained allocation or successful binding handoff is read from the current task state. The publisher uses these inputs to select the explanation and compare it with the current Pod status.

Each HyperNode attempt keeps the member's fit errors separately from aggregate capacity and placement checks. The outer Job decision selects or combines these records after rollback. A Pod can then explain its own failed checks, while the PodGroup reports how many members are Pending and which constraints ruled out whole HyperNodes.

### Pod and PodGroup Reporting

A fails node affinity, B's placement is rolled back, and C is skipped at gang early exit. All three are Pending. The table shows the condition text used as the start of each Event.

| Object | Condition | Event | Message |
| --- | --- | --- | --- |
| Pod A | `PodScheduled=False`, reason `Unschedulable` | `Warning / FailedScheduling` | `No eligible node satisfies this Pod's node affinity.` |
| Pod B | `PodScheduled=False`, reason `Unschedulable` | `Warning / FailedScheduling` | `Waiting for PodGroup ns/job to satisfy gang requirements.` |
| Pod C | `PodScheduled=False`, reason `Unschedulable` | `Warning / FailedScheduling` | `Waiting for PodGroup ns/job to satisfy gang requirements.` |
| PodGroup ns/job | `Unschedulable=True`, reason `NotEnoughResources` | `Warning / Unschedulable` | `3/3 tasks in gang unschedulable.` |

**Only A has node checks to include in its Event.** When A's condition changes, the scheduler attaches the counts from that attempt.

```text
No eligible node satisfies this Pod's node affinity. Details: 0/400 nodes are unavailable: 400 node(s) didn't match Pod's node affinity/selector.
```

A retry that checks 401 nodes and finds the same constraint leaves A's condition and Event alone. If the new node lets A fit, the scheduler reports progress through the normal placement path. The PodGroup Event uses the exact text of its condition, even for a gang of hundreds of members.

[Scheduling Reason](scheduling-reason.md#message-reference) lists the message of every Pod and PodGroup state.

![PodGroup above its three member Pods, with Pod A blocking the gang and Pods B and C waiting for the group](images/stable-scheduling-diagnostics/diagnostic-ownership.svg)

### Architecture

Scheduling actions know which tasks were evaluated, which members were stopped by gang failure, and which results survived candidate selection. They write that information to `PendingTaskDiagnostics` after the relevant decision settles. Node checks continue to collect working errors in `NodesFitErrors`, and completed group checks supply the blockers in `GroupDiagnostic`.

At session close, the reporting code in `JobUpdater` and `SchedulerCache` acts as the publisher. It reads live task state first, then uses `PendingTaskDiagnostics` to explain tasks that are still Pending. It formats the selected failure or waiting message and builds the Kubernetes condition. PodGroup reporting combines the group summary with actual group state.

This separates candidate evaluation from API publication. A later action can replace a Pending diagnostic or move the task into a retained allocation, Pipeline or binding state. The publisher reports the resulting state, and its comparisons skip repeated Pod writes when condition and nomination are unchanged.

## Design Details

The four numbered parts match the sections below. Actions record results, and HyperNode scheduling selects or combines candidate diagnostics before writing the final result to `JobInfo`. At session close, the publisher reads those fields together with live state. Blue marks Pod reporting and orange marks PodGroup reporting.

![Action results and HyperNode diagnostics flow into JobInfo, then into the Pod and PodGroup publishers](images/stable-scheduling-diagnostics/reporting.svg)

### 1. New Fields in JobInfo

Add two session-local diagnostic fields in `api/job_info.go`. `PendingTaskDiagnostics` explains individual Pending Pods. `GroupDiagnostic` explains the PodGroup after a scheduling attempt reaches a group conclusion. It replaces the formatted `JobFitErrors` string with a result that the publisher can turn into a condition and Event message.

```go
// JobInfo fields used by scheduling diagnostics.
type JobInfo struct {
    NodesFitErrors         map[TaskID]*FitErrors
    PendingTaskDiagnostics map[TaskID]PendingTaskDiagnostic
    GroupDiagnostic        *GroupSchedulingDiagnostic
}
```

`NodesFitErrors` holds working errors from node checks. The two diagnostic fields hold results selected for publication. Candidate evaluation collects its data locally, and the action updates these fields when it establishes the result to report.

#### PendingTaskDiagnostics

A Pod can return to Pending because it failed its own checks or because another member prevented the gang from proceeding. The map records this distinction using the task UID as its key:

```go
type PendingTaskDiagnosticKind uint8

const (
    PendingTaskFailure PendingTaskDiagnosticKind = iota + 1
    PendingGangWaiting
)

type PendingTaskDiagnostic struct {
    Kind PendingTaskDiagnosticKind

    Reason  string
    Failure error // A partial check supplies only Pod Event details.
}
```

`PendingTaskFailure` carries the reason and a confirmed error. `PendingGangWaiting` selects the group-waiting message. If the scheduler could check only part of a Pod's permitted nodes, it can attach those fit errors to the waiting record for the Pod Event, as in Case 3.

**The map stores only Pending diagnostics.** The publisher combines these records with live task state. The following examples show what is recorded and what the Pod reports:

- **Pod A fails its own affinity checks.** The completed search finds no feasible node in A's permitted scope. Store the following record under A's task UID:

    ```go
    api.PendingTaskDiagnostic{
        Kind:    api.PendingTaskFailure,
        Reason:  api.PodReasonUnschedulable,
        Failure: fitErrors,
    }
    ```

    If A is still Pending at publication, the publisher formats the saved `FitErrors` and builds `PodScheduled=False` with reason `Unschedulable`. A's condition and `FailedScheduling` Event both explain its own affinity failure. The Event also carries the node counts as details.

- **Pods B and C wait for the gang.** B's temporary allocation is rolled back because A failed, and C's evaluation stops at gang early exit. Store the following record under each affected task's UID:

    ```go
    api.PendingTaskDiagnostic{Kind: api.PendingGangWaiting}
    ```

    This record uses only `Kind`. For each Pod still Pending at publication, the publisher builds `PodScheduled=False` with reason `Unschedulable` and message `Waiting for PodGroup ns/job to satisfy gang requirements.`. The corresponding `FailedScheduling` Event uses the same message.

- **Pod B later becomes Pipelined.** Preemption retains a Pipeline for B and removes B's Pending record:

    ```go
    delete(job.PendingTaskDiagnostics, podB.UID)
    ```

    At publication, B's live `TaskInfo.Status` is `Pipelined`. The publisher builds `PodScheduled=False` with reason `Unschedulable` and message `Waiting for resources to be released for this Pod.`. This replaces the earlier group-waiting explanation. Retained allocations likewise use live task state, and tasks handed to binding use the binding reporting path.

- **Pod A is skipped in the next session.** A remains Pending, but a valid unschedulable-cache decision skips its evaluation. The new session has no entry for A. The publisher preserves A's existing affinity-failure condition. With nomination also unchanged, this path makes no Pod status or Event request.

For an operational scheduler error, a `PendingTaskFailure` record carries `SchedulerError` and the explicit error instead of a fit error. Admission rejections carry the reason and explanation supplied by the rejecting path.

#### GroupDiagnostic

`GroupDiagnostic` stores the blockers established for the group. An optional result distinguishes an attempt that supplied a new conclusion from work that was skipped. The publisher combines this result with actual group membership and readiness.

```go
type GroupSchedulingDiagnostic struct {
    Blockers []SchedulingBlocker
}

type SchedulingBlocker struct {
    Reason          string
    ResourceName    v1.ResourceName
    HyperNodeName   string
    PlacementDomain string
}
```

A screening rejection records the checked HyperNode in `HyperNodeName`. For example, H1 may lack the minimum GPU capacity for the Job. A SubJob check records the child it screened, such as H1-a. `ResourceName` identifies the resource when known.

**An established placement can narrow the search.** If running members and the hard topology constraint limit the Job to H1, `PlacementDomain` is H1 even when the scheduler examines several children of H1. Only this established domain can appear in the group summary.

The field has three states. The examples after the table describe each one:

| `GroupDiagnostic` | Meaning | PodGroup explanation |
| --- | --- | --- |
| `nil` | No new group conclusion in this session | Keeps the published blockers, with the current count |
| Non-empty `Blockers` | The completed attempt established why the group cannot proceed | The count and the HyperNode-scope blockers |
| `&GroupSchedulingDiagnostic{}` | A completed evaluation found the previous blockers gone | Uses actual group state: readiness, or the count alone |

- **No new group conclusion:** The session starts with `GroupDiagnostic == nil`. If scheduling is skipped, it remains nil. For a group that is still unready, the publisher updates the count and retains the previous HyperNode summary. A legacy message containing a task histogram falls back to the count alone. A later action in the same session that skips work leaves any result already recorded by an earlier action in place.

- **The group cannot proceed.** H1 lacks GPU capacity and H2 rejects A on node affinity. The Job records H1's screening failure here and A's partial check under A's UID.

    ```go
    job.GroupDiagnostic = &api.GroupSchedulingDiagnostic{
        Blockers: []api.SchedulingBlocker{
            {Reason: "InsufficientResources", ResourceName: "nvidia.com/gpu", HyperNodeName: "H1"},
        },
    }
    ```

    Both the PodGroup condition and Event read `3/3 tasks in gang unschedulable: insufficient HyperNode nvidia.com/gpu capacity.`

- **The previous blockers are gone:** A completed evaluation establishes that those constraints are satisfied. The action replaces the previous result with an empty diagnostic:

    ```go
    job.GroupDiagnostic = &api.GroupSchedulingDiagnostic{}
    ```

    This supplies a new conclusion with no recorded blockers. The publisher uses actual group state to report readiness, or the count of Pending members alone. A single member making progress is insufficient to clear the whole group's blockers.

**The Job-level decision supplies the group diagnostic.** A SubJob selecting a HyperNode is an intermediate result. Section 3 explains which blockers are retained when the Job accepts a placement, rejects it and retries, or finishes without a usable placement.

#### Writers and readers

- **Initialization:** `NewJobInfo()` and the session snapshot's `Clone()` start with both `PendingTaskDiagnostics` and `GroupDiagnostic` nil. Allocate the task map on its first write. Create a group diagnostic when an action establishes a group conclusion.

- **Write:** Allocate and backfill record confirmed individual failures as `PendingTaskFailure`. When an action finishes candidate selection and determines that the gang cannot proceed, it records gang waiting for members whose temporary placements are rolled back or whose evaluation stops because of that gang failure. Members with a confirmed individual failure receive their own failure record. The completed group decision also supplies `GroupDiagnostic`.

    In the A/B/C example, all three Pods are Pending after rollback. A has a confirmed affinity failure, B's temporary allocation was rolled back, and C was stopped by gang early exit. The session contains the following records, where `affinityFailure` is A's retained fit error:

    ```go
    job.PendingTaskDiagnostics = map[api.TaskID]api.PendingTaskDiagnostic{
        podA.UID: {
            Kind:    api.PendingTaskFailure,
            Reason:  api.PodReasonUnschedulable,
            Failure: affinityFailure,
        },
        podB.UID: {Kind: api.PendingGangWaiting},
        podC.UID: {Kind: api.PendingGangWaiting},
    }
    job.GroupDiagnostic = &api.GroupSchedulingDiagnostic{}
    ```

    A's failure explains why the gang stopped. The group summary reads `3/3 tasks in gang unschedulable.` because the Job passed HyperNode screening.

- **Update:** A later confirmed Pending failure replaces the task's entry. Preempt, reclaim, `gangpreempt` and `gangreclaim` apply the same rule when they establish a new result. Retaining an allocation or Pipeline, or successfully handing a task to binding, removes its Pending entry. A later group conclusion replaces `GroupDiagnostic` as a whole. Skipped work leaves the recorded results as they stand.

- **Read:** At session close, `gang.OnSessionClose()` reads `GroupDiagnostic` and actual group state to prepare the PodGroup condition. `RecordJobStatusEvent()` reads live task state and `PendingTaskDiagnostics` to select each eligible Pod's condition. The scheduling actions have finished writing these records before publication begins.

- **Cleanup:** Both diagnostic fields belong to the session and are released with it. The next session starts with fresh fields. Publishers compare their selected conditions against the Pod and PodGroup status observed through the informer.

### 2. Recording Action Results

The scheduler needs to remember why a Pod is Pending after scheduling finishes. A Pod that failed its own checks and a Pod whose allocation was rolled back can both be Pending, but they need different explanations. **Record what happened while scheduling, then update the diagnostic fields after the Job's allocations are kept or rolled back.** These writes update scheduler memory. Conditions and Events are published at session close.

#### Allocate

During task allocation, keep three pieces of information: the failures found by the task checks, the UIDs of Pods temporarily allocated or Pipelined, and the UIDs of Pods left unexamined when gang failure stops the task loop. Record each temporary placement when it succeeds, before a later rollback clears the statement.

Use this information when allocation finishes:

- **The Job is ready:** Commit its allocations. Remove Pending diagnostic entries for Pods successfully allocated or handed to binding. Report an allocation error for the Pod that failed if part of the commit fails.
- **The Job is Pipelined:** Keep the Pipeline and remove the corresponding Pending entries. The publisher reads the current Pipelined state and reports waiting for resources.
- **The Job fails the gang requirements:** Roll back the temporary placements. Write each confirmed task failure to `PendingTaskDiagnostics`. Write gang waiting for the Pods whose placements were rolled back and the Pods stopped by gang early exit. Put the group blockers in `GroupDiagnostic`.

A task skipped by a scheduling gate, queue check or valid cache decision keeps its existing diagnostic. A failed check on one node is part of the node search. It becomes a task failure when that search finishes without a feasible node.

In `actions/allocate/allocate.go`, collect the errors and task UIDs in `allocateResourcesForTasks()` and return them alongside the statement. A failed allocation must return this information even when its statement has been discarded. Apply the records in `allocateResourcesForQueues()` after its JobReady, Pipeline or failure decision. The path that uses a nominated placement joins the same handling.

#### Backfill

Backfill checks a Pending task and allocates it directly. Add the failure record where `backfill.Execute()` already records pre-predicate errors and no-feasible-node errors. Remove the task's Pending record after successful allocation.

Allocation can also make the Job ready and send other members to binding. Clear each member's Pending record when its own binding handoff succeeds, beside the transition to `Binding` in `Session.dispatch()`. Report failures at the point where the failing member is known, because allocating one Pod can trigger binding handoff for another. Later asynchronous binding errors use the same explicit-error reporting path.

#### Preemption and reclaim

Preemption and reclaim can create a Pipeline while looking for Pods to evict, then undo it if the Job still cannot proceed. Collect the errors and temporarily Pipelined task UIDs during this work.

At the final commit/discard decision, remove Pending entries for Pipelines that are kept. If the gang fails and those Pipelines are rolled back, record the confirmed task failures and gang waiting as in allocate. Policy and queue skips leave the earlier records in place. Update `GroupDiagnostic` when the action has a new result for the group.

Add this handling at the commit/discard branches in `preempt.Execute()`, `reclaim.Execute()`, `gangpreempt.Execute()` and `gangreclaim.Execute()`. Between-Job operations use `JobPipelined` to decide whether to commit. Within-Job preemption uses whether the task was assigned.

### 3. HyperNode Attempts

HyperNode scheduling can try H1, undo its placements, and then try H2. It must keep the results of these tries separate. **An error found in H1 should not become the final Pod or PodGroup explanation if the Job can run in H2.**

#### Save results for each HyperNode

Save the following data while trying a HyperNode:

```go
type candidateDiagnostics struct {
    taskFailures          map[api.TaskID]api.PendingTaskDiagnostic
    trialPlacementTaskIDs []api.TaskID
    gangSkippedTaskIDs    []api.TaskID
    blockers              map[api.SchedulingBlocker]struct{}
    permittedNodes        map[api.TaskID]map[string][]*api.NodeInfo
}
```

- **`taskFailures`:** The errors found for individual tasks in this HyperNode. Each map value is a `PendingTaskDiagnostic` with `Kind` set to `PendingTaskFailure`.
- **`trialPlacementTaskIDs`:** Tasks temporarily allocated or Pipelined here. Append the UID when the operation succeeds, so it survives rollback.
- **`gangSkippedTaskIDs`:** Tasks left unexamined because gang failure stopped scheduling. Account for gate, queue and cache skips when collecting these IDs.
- **`blockers`** records HyperNodes rejected by capacity or placement checks. A child result keeps the checked HyperNode name when the Job collects it.
- **`permittedNodes`** tracks which nodes each member could use. It includes nodes skipped when a domain lacked capacity, so a partial search can be distinguished from a confirmed Pod failure.

For example, the Job tries HyperNode H1. Pod B receives a temporary allocation. Pod A then fails its node-affinity checks within H1, and gang early exit leaves Pod C unevaluated. Keep the following candidate record, where `podA.UID`, `podB.UID` and `podC.UID` are the member identifiers, and `affinityErrorsInH1` contains A's fit errors from H1:

```go
diagnostics := &candidateDiagnostics{
    taskFailures: map[api.TaskID]api.PendingTaskDiagnostic{
        podA.UID: {
            Kind:    api.PendingTaskFailure,
            Reason:  api.PodReasonUnschedulable,
            Failure: affinityErrorsInH1,
        },
    },
    trialPlacementTaskIDs: []api.TaskID{podB.UID},
    gangSkippedTaskIDs:    []api.TaskID{podC.UID},
    // ... permitted nodes for this candidate ...
}
```

A's fit errors apply to H1. If A fits in another candidate, the scheduler drops the failed trial. B's UID survives rollback, and C's UID records where gang evaluation stopped. Both receive the waiting message if the Job fails.

**Save each usable HyperNode's diagnostic record alongside its statement and worksheet backup.** Add a diagnostic backup keyed by the same HyperNode name. The diff below highlights the proposed diagnostic additions in `allocateForSubJob()`. Filtering, scoring and placement restoration are omitted:

```diff
 stmtBackup := make(map[string]*framework.Statement)
 subJobWorksheetsBackup := make(map[string]*SubJobWorksheet)
+// Save diagnostic data for each usable HyperNode.
+diagnosticsBackup := make(map[string]*candidateDiagnostics)

 for _, hyperNode := range hyperNodes {
     // ... prepare this HyperNode's task list ...
     subJobWorksheetCopy := subJobWorksheet.Clone()
-    stmt := alloc.allocateResourcesForTasks(
+    // Return diagnostic data together with the statement.
+    stmt, diagnostics := alloc.allocateResourcesForTasks(
         subJob, subJobWorksheetCopy.tasks, hyperNode.Name,
     )

     if stmt != nil && len(stmt.Operations()) > 0 {
         name := hyperNode.Name
         stmtBackup[name] = framework.SaveOperations(stmt)
         subJobWorksheetsBackup[name] = subJobWorksheetCopy
+        // Keep this HyperNode's diagnostics through trial rollback.
+        diagnosticsBackup[name] = diagnostics
         stmt.Discard()
     } else {
         // ... existing failed-candidate handling ...
+        // ... collect this failed candidate's diagnostics ...
     }
     // ... restore placement bookkeeping for the next candidate ...
 }
```

Each task-allocation call returns a fresh `candidateDiagnostics`. All three backups use the same key, so selecting H2 also selects H2's diagnostic record. The record remains available after `Discard()` undoes the trial operations. `allocateForJob()` saves its Job candidates in the same way, alongside its Job worksheet backups.

For a failed placement, keep the errors, member IDs and blockers needed to explain the failed search. Start a separate record for H2. Errors saved for H1 must keep their contents while H2 runs.

#### Select the Job result

**Each SubJob returns its statement and diagnostic result to `allocateForJob()`.** A selected placement returns its matching record. A completed failed search returns the combined failures and affected task IDs from its permitted candidates. Once the SubJob results for a Job candidate are available, `allocateForJob()` combines them into that candidate's diagnostic result and saves it with the Job statement.

The outer Job search then selects a saved placement or combines the completed failed Job candidates. `allocateResourcesForQueues()` applies that result to the two `JobInfo` fields after its commit, Pipeline or rollback decision.

![Each SubJob tracks candidate diagnostics, returns its result, and contributes to the Job candidate before the final JobInfo update](images/stable-scheduling-diagnostics/hypernode-attempts.svg)

**H1 and H2 are Job-level HyperNodes. H1-a and H1-b are child HyperNodes within H1, used for SubJob placement.** The example topology below makes the two levels explicit. Each case states which Job candidates are permitted.

![Example HyperNode hierarchy: H1 contains H1-a and H1-b, and H2 contains H2-a and H2-b](images/stable-scheduling-diagnostics/hypernode-hierarchy.svg)

Cases 1–3 use Job `ns/job`, which requires all three Pods A, B and C. Case 4 uses a smaller minimum. Each case starts with both diagnostic fields nil. `allocateResourcesForQueues()` writes the final records after deciding whether to commit, retain a Pipeline or roll back.

The table summarizes the final result of each case. The sections below walk through them one by one.

| Case | Search result | Pod A | Pod B | Pod C | `GroupDiagnostic` |
| --- | --- | --- | --- | --- | --- |
| 1.1 | H1 fails, H2 places A/B/C | `Binding` | `Binding` | `Binding` | Empty |
| 1.2 | Within H1, S2 fails in H1-a and selects H1-b | `Binding` | `Binding` | `Binding` | Empty |
| 1.3 | H1 fails in H1-a and H1-b, H2 places A/B/C | `Binding` | `Binding` | `Binding` | Empty |
| 2 | H1 and H2 both fail. A is checked across all its permitted nodes | `PendingTaskFailure` | `PendingGangWaiting` | `PendingGangWaiting` | Empty |
| 3 | H1 fails GPU-capacity screening. A is checked only within H2 | `PendingGangWaiting` with H2 fit errors | `PendingGangWaiting` | `PendingGangWaiting` | H1 GPU capacity |
| 4 | A fails across all its permitted nodes. B satisfies the Job minimum | `PendingTaskFailure` | `Binding` | — | Empty |

#### Case 1: All members reach binding

These three paths share the same final result, shown at the bottom of each diagram. Each assumes that all binding handoffs succeed.

##### Case 1.1: Select a usable Job HyperNode

If H1 places all three Pods, recover its operations and commit. If H1 fails after temporarily placing B, roll back B and try H2. When H2 places A/B/C, select H2 and commit. The selected statement and diagnostic record travel together.

![Select a successful Job HyperNode, commit A/B/C, and write the final JobInfo fields after binding handoff](images/stable-scheduling-diagnostics/case-1-1-select-job-hypernode.svg)

##### Case 1.2: Retry a SubJob within H1

S1 places B. S2 tries H1-a, where A fails affinity and C is skipped, then H1-b, where both A and C fit. S2 returns H1-b's statement and diagnostic record. Together with B's placement, H1 can run the whole Job.

![Within H1, S2 retries H1-a and selects H1-b, then the Job commits all three Pods](images/stable-scheduling-diagnostics/case-1-2-subjob-retry-succeeds.svg)

S2's selected record contains `trialPlacementTaskIDs=[A,C]`, with empty `taskFailures`, `gangSkippedTaskIDs` and `blockers`. H1-a's failure remains in the trial logs.

##### Case 1.3: Retry the whole Job in H2

In H1, S1 places B, but S2 fails in both H1-a and H1-b. A cannot satisfy affinity, and C is skipped. Roll back B and try the whole Job in H2. There, S1 places B and S2 selects H2-a for A/C. Recover H2's statement and matching diagnostics, then commit.

![The Job rolls back H1 after both child candidates fail, then selects H2 and commits all three Pods](images/stable-scheduling-diagnostics/case-1-3-job-retry-succeeds.svg)

H1's saved record retains A's local failures, B's trial-placement UID and C's skipped UID during the search. Selecting H2 supplies the final result. Case 2 shows what happens if H2 also fails.

##### Shared final result

**All three paths leave A/B/C in `Binding`, with no Pending-task diagnostic entries.** The selected candidate records are needed during the search. After successful handoff, live task state supplies the reporting input and the group receives an empty diagnostic:

```go
job.PendingTaskDiagnostics = nil
job.GroupDiagnostic = &api.GroupSchedulingDiagnostic{}
// Tasks[A/B/C].Status == Binding
```

The empty group result clears the previous blockers. PodGroup readiness comes from actual group state.

#### Case 2: A SubJob succeeds but the Job ultimately fails

**H1 and H2 are the Job's only permitted HyperNodes, and both fail in this case.** SubJob S1 contains B. SubJob S2 contains A and C. In H1, S1 finds a placement for B, but A fails affinity across its permitted nodes in both H1-a and H1-b. C is skipped after gang early exit. S2 fails, and the Job rolls back B before trying H2.

In H2, S1 again places B. A also fails affinity across its permitted nodes in H2-a and H2-b, and C is again skipped. S2 fails here as well, so the Job rolls back B. **Only after H2 also fails and the Job search is exhausted does the action write the final `JobInfo` records below.**

![Case 2: S1 places B in both H1 and H2, S2 fails A's affinity in all four child domains, and the exhausted Job search gives A its own failure and B/C gang waiting](images/stable-scheduling-diagnostics/case-2-subjob-rollback.svg)

Keep each candidate's B UID through rollback, A's fit errors and C's skipped UID. Combine A's retained per-node errors across H1-a, H1-b, H2-a and H2-b under A's UID. The completed checks establish A's affinity failure across all nodes it is allowed to use. The final records are:

```text
PendingTaskDiagnostics:
  A: {Kind: PendingTaskFailure, Reason: Unschedulable,
      Failure: affinity errors covering H1-a, H1-b, H2-a and H2-b}
  B: {Kind: PendingGangWaiting}
  C: {Kind: PendingGangWaiting}
GroupDiagnostic = &GroupSchedulingDiagnostic{}
```

A's condition names node affinity. A's Event includes the combined node counts for the four children. B and C wait for the group. Both the PodGroup condition and Event read `3/3 tasks in gang unschedulable.` The same messages apply if the scheduler checks H1 and H2 directly and covers the same nodes.

#### Case 3: A is checked only within H2

H1 fails the Job's minimum GPU-capacity check before any member is evaluated. In H2, B finds a placement, A fails affinity and C is skipped. H2 is rejected and B is rolled back. The Job has no remaining HyperNode to try.

![H1 lacks GPU capacity. A's Event records the partial affinity check in H2.](images/stable-scheduling-diagnostics/case-3-partial-member-checks.svg)

```text
PendingTaskDiagnostics:
  A: {Kind: PendingGangWaiting, Failure: affinity errors from H2}
  B: {Kind: PendingGangWaiting}
  C: {Kind: PendingGangWaiting}
GroupDiagnostic.Blockers:
  - Reason: InsufficientResources, ResourceName: nvidia.com/gpu, HyperNodeName: H1
```

**H1 was screened out before A could be checked there.** All three Pods wait for the group. If H2 contains two nodes, A's Event records the failed checks when its condition changes. B and C have no fit errors to append.

```text
PodGroup condition and Event
3/3 tasks in gang unschedulable: insufficient HyperNode nvidia.com/gpu capacity.

Pod A condition
Waiting for PodGroup ns/job to satisfy gang requirements.

Pod A Event
Waiting for PodGroup ns/job to satisfy gang requirements. Details: Partial node check. In hyperNode H2: 0/2 nodes are unavailable: 2 node(s) didn't match Pod's node affinity/selector.
```

Once H1 has capacity, A can be checked there. If A fails affinity across all permitted nodes, its condition changes to the individual failure shown in Case 2.

#### Case 4: B satisfies the Job minimum while A remains Pending

This case has two Pods. S1 contains B and S2 contains A. Both SubJobs have one member, and the policy requires only one ready SubJob (`minSubGroups=1`). The Job requires one Pod (`minAvailable=1`), and its per-task requirements allow B to satisfy that minimum. H1 is the only permitted Job HyperNode.

S2 is evaluated first. A fails affinity across all its permitted nodes, so S2 cannot be placed. S1 then places B. **B alone satisfies the configured Job minimum**, so the Job commits B while A remains Pending.

![Case 4: A fails affinity, but B satisfies the one-Pod and one-SubJob minimum. The Job commits B, retains A's own failure and reports group readiness](images/stable-scheduling-diagnostics/case-4-ready-job-pending-member.svg)

```text
PendingTaskDiagnostics:
  A: {Kind: PendingTaskFailure, Reason: Unschedulable,
      Failure: A's confirmed affinity error}
GroupDiagnostic = &GroupSchedulingDiagnostic{}
Tasks[A].Status = Pending
Tasks[B].Status = Binding
```

**A keeps its own failure even though the PodGroup is ready.** The publisher gives A its affinity-error condition and Event, reads B's binding state, and reports that the PodGroup satisfies its gang requirements. An empty `GroupDiagnostic` clears the group blocker explanation.

#### Build the PodGroup message

Record one `SchedulingBlocker` for each HyperNode screening failure. Use `InsufficientResources` with the resource name for capacity checks and `PlacementRejected` for eligibility checks. Merge the selected SubJob results and the failed Job screenings after the search completes.

**The prefix counts live Pending members out of all members.** A temporary placement that was rolled back still counts as Pending. A running member only contributes to the denominator. The publisher groups screening failures by reason and resource, sorts the resulting phrases and includes a placement domain only when all checks for that cause share it.

```text
3/3 tasks in gang unschedulable.
3/3 tasks in gang unschedulable: insufficient HyperNode nvidia.com/gpu capacity.
2/3 tasks in gang unschedulable: insufficient HyperNode nvidia.com/gpu capacity within HyperNode H1.
```

Adding another candidate with the same shortage leaves the summary unchanged. A gang with hundreds of different member failures still has a single count. The Pod Events carry each member's own evidence.

#### Retry scheduling

**Publish the completed Job result at session close.** Reversing candidate order or checking more nodes with the same failure produces the same sorted messages. Once the informer observes the write, retries with identical status produce no diagnostic writes or Events on this path.

Equal scores and early exit can expose a different blocking member. Its Pod condition can change. The PodGroup summary changes when membership, the Pending count or a group constraint changes. Trial nodes, scores and rollback operations remain available in debug logs.

Skipped work keeps the published blockers and updates the count. Selection or recovery errors use their explicit error and preserve the previous group diagnostic. A completed successful evaluation supplies an empty `GroupDiagnostic` and live task state, as in Case 1. A retained Pipeline instead supplies the resource-waiting condition described in section 4.

### 4. Publishing Conditions and Events

#### Current construction and publication

Today, `RecordJobStatusEvent()` asks `TaskSchedulingReason()` for each eligible Pod's reason and message. That helper reads `LastTransaction` when present, so a rolled-back placement can still produce `can possibly be assigned to <node>`. When the helper returns no message, `RecordJobStatusEvent()` substitutes `job.FitError()`, putting the whole group's explanation on that Pod.

`taskUnschedulable()` turns the selected reason and message into `PodScheduled=False`. It compares the condition with the Pod status, then records a `Warning / FailedScheduling` Event and writes status when an update is needed. **The comparison already exists. Changing trial-node messages makes it treat repeated unsuccessful attempts as new diagnostics.**

For PodGroups, `gang.OnSessionClose()` constructs the condition using gang requirements, counts that include `LastTransaction`, and `job.FitError()`. Later, `RecordJobStatusEvent()` independently constructs the warning Event message using the Pending-task count and `job.FitError()`. The condition and Event can therefore explain the same group using different counts.

#### Construct the Pod condition

Replace the transaction-derived reason and whole-job fallback with `job.TaskSchedulingCondition(task)` in `cache.RecordJobStatusEvent()`. **Read live state first, then the Pending record, and construct the condition after scheduling actions finish.**

| Task state | Pending record | Reason | Message |
| --- | --- | --- | --- |
| Retained Pipeline | — | `Unschedulable` | `Waiting for resources to be released for this Pod.` |
| Retained allocation | — | `Schedulable` | The PodGroup-waiting message, while the allocation waits for gang readiness |
| Pending | `PendingTaskFailure` | The record's reason | The record's formatted error |
| Pending | `PendingGangWaiting` | `Unschedulable` | The standard PodGroup-waiting message |
| Pending | None | — | No new condition. The observed explanation is preserved |

Each row with a reason builds `PodScheduled=False`. Scheduling-gated Pods retain their gate condition. Tasks already handed to binding use the binding reporting path.

The Pending branch shows how the proposed internal record becomes a Kubernetes condition. Live-state selection and gate handling precede this excerpt:

```go
// Inside TaskSchedulingCondition(), for a task still Pending.
diagnostic, found := job.PendingTaskDiagnostics[task.UID]
if !found {
    return nil
}

condition := &v1.PodCondition{
    Type:   v1.PodScheduled,
    Status: v1.ConditionFalse,
}
switch diagnostic.Kind {
case api.PendingTaskFailure:
    condition.Reason = diagnostic.Reason
    condition.Message = taskFailureMessage(diagnostic.Failure)
case api.PendingGangWaiting:
    condition.Reason = api.PodReasonUnschedulable
    condition.Message = fmt.Sprintf(
        "Waiting for PodGroup %s/%s to satisfy gang requirements.",
        job.Namespace, job.Name,
    )
default:
    return nil
}
return condition
```

For Case 2, A's retained affinity error becomes A's condition message, and B/C receive the group-waiting message. For Case 3, A/B/C receive that same waiting message, and the PodGroup reports the HyperNode blocker. If a later action retains a Pipeline for B, live-state selection gives B the resource-waiting condition instead.

`taskFailureMessage()` is the proposed formatter for a Pod's own failure. For `FitErrors`, it classifies each node failure with predicate names and resource dimensions, removes duplicates, sorts them and names the constraints that no node satisfies. An affinity failure produces `No eligible node satisfies this Pod's node affinity.`. Two categories produce `No eligible node satisfies this Pod's node affinity and nvidia.com/gpu request.`. An explicit scheduler or admission error uses its own text.

**The message has no node totals, per-reason counts, Node names or HyperNode names.** Adding a node that fails the same constraint leaves the condition unchanged. The node totals and per-reason counts accompany the Event as details.

Make `FitErrors.Error()` read-only by calculating its default prefix in a local variable instead of assigning to `f.err`. Logging the detailed error then leaves the retained failure data unchanged. This separation of failure recording and condition construction also appears in kube-scheduler's [`handleSchedulingFailure()`](https://github.com/kubernetes/kubernetes/blob/v1.34.0/pkg/scheduler/schedule_one.go#L1043-L1170). Volcano constructs these conditions at session close.

#### Publish the Pod condition and Event

Pass the selected condition and Pending record to `updateTaskSchedulingStatus()`. **Compare the condition before formatting node counts.** For a Pending Pod whose condition changed, the publisher uses the following path.

```go
if condition != nil && podConditionHaveUpdate(&task.Pod.Status, condition) {
    pod := task.Pod.DeepCopy()
    podutil.UpdatePodCondition(&pod.Status, condition)

    details := diagnostic.EventDetails()
    sc.Recorder.Eventf(pod, v1.EventTypeWarning,
        "FailedScheduling", "%s", schedulingEventMessage(condition.Message, details))
    _, err := sc.StatusUpdater.UpdatePodStatus(pod)
    // ... handle the write result ...
}
```

The Pod Event starts with the selected message. `EventDetails()` adds a histogram for a fit failure and labels partial checks explicitly. The complete Event is limited to 1024 bytes at a UTF-8 boundary. Changes to the histogram alone trigger no write. A nomination-only update repeats the selected or observed explanation.

Compare `Status`, `Reason` and `Message` using the existing timestamp rules. Leave `LastProbeTime` unset and preserve `LastTransitionTime` while condition status stays the same. In Case 3, choosing a different temporary Node for B produces the same waiting condition. Once the informer observes that condition, another identical attempt is skipped by the comparison.

The Event is recorded before the status write. A failed write or an informer snapshot that has not caught up can cause another Event on retry. The no-op guarantee applies after the successful status write is observed.

#### Construct the PodGroup condition

In `gang.OnSessionClose()`, replace the trial-derived counts and `FitError()` histogram with actual group readiness, the count of Pending members and `GroupDiagnostic`. Choose the group condition as follows:

| Group state | `GroupDiagnostic` | Condition and message |
| --- | --- | --- |
| Ready | Any | The `Scheduled` condition from current group state, with the stable message `PodGroup satisfies its gang requirements.`. The normal Event uses that message as well |
| Unready | New diagnostic with blockers | The count of Pending members and the HyperNode-scope blockers, formatted as described in section 3 |
| Unready | New diagnostic with an empty blocker list | The count of Pending members |
| Unready | No new diagnostic | The current count and the published blockers |

For Case 3, the proposed failure construction is:

```go
message := job.GroupSchedulingMessage()
condition := &scheduling.PodGroupCondition{
    Type:    scheduling.PodGroupUnschedulableType,
    Status:  v1.ConditionTrue,
    Reason:  v1beta1.NotEnoughResourcesReason,
    Message: message,
    // ... session transition metadata ...
}
if err := ssn.UpdatePodGroupCondition(job, condition); err != nil {
    // ... report the condition update error ...
}
```

`GroupSchedulingMessage()` is the proposed formatter for the count of Pending members and the sorted HyperNode-scope blockers. Here it produces `3/3 tasks in gang unschedulable: insufficient HyperNode nvidia.com/gpu capacity.`. Admission rejections use the explicit condition prepared by the rejecting plugin.

#### Publish the PodGroup condition and Event

After the plugin callbacks finish, `JobUpdater.UpdateAll()` compares the prepared group status and placement annotations with the original session snapshot. Its condition comparison ignores `LastTransitionTime` and `TransitionID`. `SchedulerCache.UpdateJobStatus()` writes the PodGroup when needed, then calls `RecordJobStatusEvent()` after a successful write or when the write is unnecessary. A required write that fails stops this dispatch.

**A successful PodGroup status update triggers the group Event.** For an unready group, pass the active `Unschedulable` condition's message directly to the recorder. For a ready group, use the `Scheduled` message. A placement annotation update alone skips the group Event.

```go
if updatePGStatus && pgUnschedulable {
    sc.recordPodGroupEvent(job.PodGroup, v1.EventTypeWarning,
        string(scheduling.PodGroupUnschedulableType), condition.Message)
}
```

Continue checking individual Pods on every dispatch. In Case 2, the blocking member could change from A to C while the PodGroup still reports three Pending members. A and C need fresh conditions even when the PodGroup status stays the same.

## Risks and Mitigations

### Different blockers across retries

Equal-score choices and gang early exit can expose different blocking members on successive attempts. Deduplication and sorting stabilize equivalent results. A completed attempt with different blockers can still change the diagnosis. A newly confirmed failure changes the affected Pod's condition. With the same Pending count and group constraints, the PodGroup message stays stable.

### Failure scope

A check in H2 only establishes what happened there. Preserve the fit error on the affected Pod's waiting record and label the Event snapshot as partial. A Pod that fit in another trial and was rolled back receives the waiting message alone.

For a constraint without a structured category, use `PredicateRejected`. The Event details retain the detailed error. Add plugin-specific categories where users need a more precise explanation.

### Event details

A Pod Event describes the attempt that changed its condition. If a Pod already has the waiting condition when a partial failure first appears, the new evidence is available in debug logs only. Later checks can produce different node counts while the condition stays stable. Events expire and the 1024-byte limit can truncate details. Debug logs provide the full candidate search for deeper investigation.

### Retained errors and memory

Later candidates can overwrite working fit errors. Keep saved diagnostics isolated from those writes and make formatting read-only. Check equivalent-role reuse and candidate recovery against the retained error contents.

Saving errors and task IDs also consumes memory. Measure retained heap, allocations and GC under large gangs and many HyperNode candidates alongside any reduction in API traffic.

## Test Plan

### Unit and Integration Tests

#### Diagnostic records

- Start each session with nil diagnostic fields and allocate the task map on its first write. Distinguish an absent group result from an empty blocker set.
- Cover own failure, gang waiting, absent records and Pod recreation with a new UID. Later failures replace the affected entry, retained progress clears it, and skipped evaluation preserves the current explanation.
- Check group readiness, skipped evaluation and explicit blocker clearing. A change to one member must preserve unrelated HyperNode constraints.

#### HyperNode selection

- Cover all Case 1 paths, complete member checks across the failed Job candidates in Case 2, partial member checks in Case 3, and the ready Job with a failed member in Case 4.
- Save each SubJob's record with its statement. Verify selected recovery, parent rollback and failed-search aggregation use the matching records and preserve trial-placement and gang-skipped task IDs.
- Stop selection or recovery with an operational error and verify the explicit failure is reported while the previous group explanation is preserved.
- Mutate a later candidate's working errors and verify that saved failures, including shared equivalent-role results, retain their original contents. Formatting must leave them unchanged.

#### Conditions and Events

- A live Pipeline replaces an earlier no-fit condition. A confirmed task failure uses its own error. Adding a node that fails the same constraint leaves that message unchanged. A skipped Pending task keeps its observed condition. Allocation and binding errors identify the member that failed.
- Reverse candidate order and add a HyperNode with the same capacity failure. Check that the group summary stays stable. Verify that a new resource shortage changes it.
- Verify that member blockers stay out of the PodGroup message, that its condition and Event report the same Pending count, and that a skipped attempt keeps the published blockers with the current count.
- Check that PodGroup condition and Event text match exactly. Verify that a partial check appears only in the affected Pod Event and that a change in node counts alone produces no new Event or status update. Cover UTF-8 truncation and nomination-only updates.
- Exercise failed status writes and delayed informer observations. Verify that unchanged group status still allows an individual Pod update.

### End-to-End Tests

#### Repeated attempts

Run repeated Allocate and Pipeline rollback on a real cluster, including the A/B/C example and nested HyperNode searches. Vary equal-score Node choices and candidate order while holding the final blockers constant. After informer convergence, verify stable Pod and PodGroup messages and count diagnostic writes.

In a separate run, let early exit expose a different blocking member. Verify that the member's Pod condition changes, that the PodGroup message stays the same, and that gang-waiting Pods retain their stable group reference.

#### Progress and skipped work

Exercise successful preemption and backfill, retained nomination, binding errors, gates, queue restrictions, cache skips and Pod recreation. Verify that progress and new failures replace the old explanation, while skipped work preserves it. Check autoscaling with discarded allocations and retained nominations.

### Performance Validation

Compare affected and patched builds on a real cluster using the same workloads, scheduler configuration and observation window. Allow informer convergence before measuring steady-state traffic.

- **API traffic:** Count Pod status requests by response code, successful status changes, Pod watch notifications and Event API requests separately. Measure PodGroup status writes and Event delivery independently.
- **Scheduler cost:** Record CPU, scheduling duration, allocated bytes, retained heap and GC. Include large Pending gangs, many saved candidates and repeated unchanged sessions. Attribute costs to diagnostic-map writes, retained errors and final formatting.
- **Reporting progress:** Change a resource or placement constraint and verify that the new result is published promptly while repeated unchanged attempts remain stable.

## Related Issues and References

The design builds on the public [Pod ownership discussion](https://github.com/volcano-sh/volcano/issues/6081#issuecomment-6577040419) and [HyperNode reporting proposal](https://github.com/volcano-sh/volcano/issues/6196#issuecomment-6599802637).

- [TaskSchedulingReason](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/api/job_info.go#L981-L1022) and [allocation candidate loops](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/actions/allocate/allocate.go#L455-L686).
- [Gang condition construction](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/plugins/gang/gang.go#L228-L278), [Pod writes](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/cache/cache.go#L1203-L1258) and [group/task publication](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/cache/cache.go#L1792-L1845).
- [Pod condition comparison](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/cache/cache.go#L337-L358) and [PodGroup change detection](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/framework/job_updater.go#L64-L104).
- [Equal-score Node and HyperNode selection](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/pkg/scheduler/util/scheduler_helper.go#L194-L228).
- Reported problems: [#6081](https://github.com/volcano-sh/volcano/issues/6081), [#6196](https://github.com/volcano-sh/volcano/issues/6196) and [#6200](https://github.com/volcano-sh/volcano/issues/6200).
- Earlier designs: [Scheduling Reason](scheduling-reason.md) and [Unschedulable Job Cache](https://github.com/volcano-sh/volcano/blob/8a05cdba9405e66a5f3bacf7234a98677f62c6ab/docs/design/unschedulable-job-cache.md).
