# Gang-Aware Eviction Design

[@vzhou-p](https://github.com/vzhou-p); Mar 18, 2026

## Summary

The design introduces a HyperNode-first search pipeline, a bundle-based victim model, and an adapter that reuses existing task-oriented eviction plugins without breaking current plugin contracts.

## Motivation

The current scheduling actions are strong in isolation but inconsistent together. `allocate` is topology-aware through HyperNodes, while `preempt` and `reclaim` still decide victims mostly task by task. As a result, a scheduler cycle can evict one task from many different gangs, creating wide disruption without guaranteeing that the target gang can be placed afterward.

There is also a topology gap. For jobs with network-topology constraints, current eviction paths can still pick victims across nodes without first committing to a coherent HyperNode. This makes eviction expensive and unpredictable for gang-style jobs that need coordinated placement.

The proposal therefore treats the question in two parts. First, where should the scheduler search for allocation and eviction? Second, who should it evict? The answer to the first question comes from HyperNode gradients, and the answer to the second comes from gang-aware bundles.

## Goals and Non-Goals

The primary goal is to make eviction decisions topology-aware and gang-aware at the same time, while preserving existing plugin compatibility and keeping scheduler latency bounded. The design should let `allocate`, `preempt`, and `reclaim` share the same HyperNode constraint model, even if their optimization targets remain different.

A second goal is incremental adoption. Existing clusters should continue to run legacy behavior unless the new path is enabled explicitly by configuration.

This design does not attempt a full rewrite of all plugins into job-level interfaces. It also does not aim to fully merge and unify the legacy `preempt` and `reclaim` actions with the new design.

## Design Overview

The execution model is a two-stage pipeline.

In Stage 1, the scheduler asks topology plugins for ordered HyperNode gradients and uses them to reduce the search space. Each HyperNode is one search unit, and all allocation or eviction decisions for a job are evaluated within a single HyperNode at a time. Each HyperNode maps to concrete nodes through `ssn.RealNodesList`.

In Stage 2, the scheduler runs action-specific logic inside those HyperNodes. For allocation, the scheduler iterates HyperNode gradients in preferred order. Within each gradient, it evaluates all HyperNodes and picks the best HyperNode in that gradient; if no feasible allocation is found, it continues to the next gradient. For eviction (`preempt` and `reclaim`), it tries HyperNodes in order and stops when one HyperNode yields a valid victim set plus a feasible post-eviction placement.

This preserves existing behavior where possible, but turns topology from a late check into an upfront constraint.

```mermaid
graph TD
    Start[Start Scheduler Cycle] --> G{Get HyperNode Gradients}
    G --> A[PurposeAllocate]
    G --> E[PurposeEvict]
    A --> AG[Try gradients in order]
    AG --> AH[Score all HyperNodes in current gradient]
    AH --> AC{Any feasible placement?}
    AC -- Yes --> AS[Commit best HyperNode in gradient]
    AC -- No --> AG
    E --> EL[Try HyperNodes in order]
    EL --> ES[Select victim bundles in HyperNode]
    ES --> EP{Post-eviction simulation succeeds?}
    EP -- Yes --> EC[Evict and nominate]
    EP -- No --> EL
```

## API and Framework Change

To let the same topology API serve both allocation and eviction, the gradient callbacks are extended with an explicit search purpose:

```go
// pkg/scheduler/api/types.go
type SearchPurpose int

const (
	PurposeAllocate SearchPurpose = iota
	PurposeEvict
)

type HyperNodeGradientForJobFn func(job *JobInfo, hyperNode *HyperNodeInfo, purpose SearchPurpose) [][]*HyperNodeInfo

type HyperNodeGradientForSubJobFn func(subJob *SubJobInfo, hyperNode *HyperNodeInfo, purpose SearchPurpose) [][]*HyperNodeInfo
```

With this contract, plugins can return broader gradients for `PurposeAllocate` and a bounded Top-K set for `PurposeEvict`. The first enabled plugin that registers the function still defines the gradient result, and plugins in lower tiers that also register the function will be ignored.

For both `HyperNodeGradientForJobFn` and `HyperNodeGradientForSubJobFn`, the return type `[][]*HyperNodeInfo` has a two-level ordering contract. The outer slice is an ordered list of gradients, and each inner slice contains HyperNodes at the same preference level.

For `PurposeAllocate`, gradients are formed by HyperNode tier and sorted in ascending tier order. This means tighter topology scopes are tried first, while broader scopes are used as fallback. Inside a gradient, allocation evaluates all HyperNodes and selects the best one by scoring rather than by list position.

For `PurposeEvict`, ordering should favor feasibility and latency. Gradients are still tier-based, but traversed in descending tier order so broader HyperNodes are considered earlier for victim search when needed. HyperNodes within each gradient should also be sorted by feasibility score, for example by available resources in the target HyperNode.

## Dedicated Actions: gangPreempt and gangReclaim

Instead of extending the current actions, this design introduces two dedicated actions: `gangPreempt` and `gangReclaim`. The existing `preempt` and `reclaim` actions remain unchanged, while gang-aware behavior is isolated in the new actions for cleaner rollout and lower regression risk.

```yaml
actions: "allocate, backfill, gangreclaim, gangpreempt"
configurations:
  - name: gangpreempt
    arguments:
      victimOrderPolicy: priority-first
  - name: gangreclaim
    arguments:
      victimOrderPolicy: priority-first
tiers:
  - plugins:
      - name: priority
      - name: gang
      - name: conformance
      - name: pdb
      - name: capacity
      - name: predicates
      - name: nodeorder
      - name: binpack
```

With this model, gang-aware execution does not share control flow with task-centric legacy loops in the same cycle. Users opt in by selecting `gangPreempt` and `gangReclaim` in the action chain. The new actions must not be configured together with legacy `preempt` and `reclaim` in the same scheduler action list.

## HyperNode-Scoped Eviction Flow

For each pending gang, the action fetches ordered HyperNodes with `PurposeEvict`. It first tries to place the gang using idle and releasing resources across the candidate domains, one domain at a time. Only if all domains fail does it look for new victims in the same domain order.

Inside each HyperNode, victim selection is based on the HyperNode-wide footprint of candidate jobs. Candidate tasks are grouped into bundles per job:

A bundle is the smallest eviction selection unit in this action: once selected, its tasks are evicted together as one decision, and its disruption cost is evaluated at bundle scope rather than task scope.

- A safe bundle contains surplus tasks, or tasks from gangs already below their effective availability target.
- A whole bundle contains core tasks whose eviction implies breaking the gang.

Note that a task in a candidate job is either in its safe bundle or its whole bundle. This split gives the action an explicit disruption model. Safe bundles are low-cost opportunities. Their relative order depends on the configured policy within the victim queue.

The scheduler ranks bundles once per HyperNode. The first plugin call evaluates the full ordered candidate list, including Whole bundles when their eviction is disabled. A full-list approval keeps the plan in that tier. The planner then omits disabled Whole bundles, drops partially approved Whole bundles and shrinks Safe bundles to their approved members.

After a drop or reduction, the planner can reclaim unused allowance by testing the retained prefix together with the next bundle that lacks full approval. It reuses a single vote while that vote covers both the prefix and the next bundle. Placement consumes each selected Safe bundle as a unit, even if the target needs only one of its tasks.

After the initial vote, the action requests approved bundles one at a time. Successful placement stops further filter retries. If the domain contains a `Bound` candidate, the planner finishes filtering before simulation because rolling back an eviction restores the task as `Running`.

The action tracks cumulative resources to be released. When `(HyperNode currently available resources + cumulative released resources)` is enough to cover the preemptor job's total resource request, the action runs placement simulation with the current victim set.

If simulation succeeds, the action determines placement nodes for the preemptor tasks in that HyperNode, then executes eviction and nomination in one transaction and returns success. If simulation fails, the action keeps selecting the next bundle and retries. If all bundles are exhausted without a successful simulation, the current HyperNode is considered invalid for eviction and the action moves to the next HyperNode.

For faster iteration in the first rollout, victim selection can run in Job-level mode, where each candidate job is treated as a single whole bundle and the same sorting, plugin filtering, simulation, and nomination flow is reused without the safe/whole split step. This reduces implementation complexity and rollout risk while keeping behavior deterministic. A per-job configuration can also be provided to opt out of bundle splitting so the selected job is always treated as one whole bundle. A later phase can enable full bundle splitting by default to improve disruption efficiency once the core path is stable.

```mermaid
flowchart TB
    S([Start pending preemptor]) --> H[Get HyperNodes with PurposeEvict]
    H --> L{Next HyperNode}
    L --> B[Build and rank bundles]
    B --> F[Cumulative plugin filtering]
    F --> R[Keep approved bundles in order]
    R --> P{Select bundles + simulate placement}
    P -- Success --> C[Evict + nominate transaction]
    C --> OK([Return success])
    P -- Fail --> L
    L --> X([Return fail])
```

## Why Nomination Matters

Gang-aware eviction must reserve outcome, not just free capacity. If the action evicts victims but does not pipeline target tasks onto the intended nodes, later cycles can consume those nodes with unrelated tasks and leave the gang still blocked.

The design therefore treats nomination (`.status.nominatedNodeName`) as part of correctness. Eviction and nomination are committed together so the next allocation cycle can honor the intended placement and preserve HyperNode coherence.

## Scoring and Ordering Strategy

Plugin filtering initially evaluates the full candidate list. If every voting plugin in a tier nominates at least one candidate, that tier decides the plan, even when their initial intersection is empty. In that case the planner can recover allowance within the tier. An explicit empty vote permits fallback on the full candidate list. If no tier nominates, only the first participating tier may retry. A vote can be reused until a retry accepts a previously unapproved Pod. Safe bundles can shrink to the members plugins approve together. The planner does not search for alternative subsets within one Safe bundle.

The `victimOrderPolicy` action argument controls the ordering of workloads and bundle types. It accepts two values:

- `safe-first` is the default. Within a victim queue it considers all safe bundles before whole bundles.
- `priority-first` prefers lower-priority workloads before higher-priority workloads. This allows a lower-priority workload's whole bundle to be used before a higher-priority workload's safe bundle. Within the same priority level, safe bundles remain ahead of whole bundles to avoid unnecessary gang disruption.

The argument is configured independently on `gangpreempt` and `gangreclaim`. An invalid value emits a warning and falls back to `safe-first`.

For `gangreclaim`, victim queue ordering is always the outermost key. When victim queue plugins tie, `VictimQueueOrderFn` reverses the configured queue order. If queue order plugins also tie, newer queues come first, then queues with larger UIDs. For `gangpreempt`, candidates come from the requesting queue. Filtering can shrink a Safe bundle without changing its rank.

Both actions resolve policy ties by reversing the enabled plugins' job order using `JobOrderCompareFn`. For example, when DRF job ordering is enabled, unequal shares take precedence over ROI. Disabling `drf.enableJobOrder` affects all job ordering paths.

When plugins tie, both actions prefer higher ROI, the ratio of useful local resources to global disruption cost. For equal ROI, `gangpreempt` prefers newer jobs. Both actions break remaining ties by ascending job UID and then task ID.

```python
# Pseudo code: SelectGangVictimsInHyperNode
def select_gang_victims_in_hypernode(preemptor, hypernode, candidates, ssn):
    bundles = []

    # Phase 1: build raw bundles for each candidate job.
    for job in candidates:
        local_tasks = tasks_in_hypernode(job, hypernode)
        if not local_tasks:
            continue
        safe_bundle, whole_bundle = split_safe_and_whole(job, local_tasks)
        if safe_bundle:
            bundles.append(safe_bundle)
        if whole_bundle:
            bundles.append(whole_bundle)

    bundles = sort_bundles(bundles, preemptor, victim_order_policy)
    valid = filter_victim_bundles(bundles, allow_whole_bundle, unified_evictable)

    # Try placement in the original bundle order.
    chosen = []
    released = zero_resource()
    for b in valid:
        chosen.append(b)
        released = add_resource(released, b.local_resource())
        if enough(add_resource(current_free(hypernode), released), preemptor.total_request()):
            if simulate_place(preemptor, hypernode, chosen):
                return chosen, True

    return None, False
```

## `gangPreempt` vs `gangReclaim` Behavior

The two new actions share the same core mechanism but use different comparator orders for bundle sorting.

`gangPreempt` chooses victims in the relevant queue context. With `safe-first`, disruption class precedes the configured job order. With `priority-first`, workload priority precedes disruption class.

`gangReclaim` is fairness-driven. It recovers resources from overused queues for under-served queues, with `VictimQueueOrderFn` and reclaimability checks taking precedence. The configured victim policy and workload ordering are applied only after the victim queue has been selected.

This separation keeps existing scheduling semantics clear while letting both actions benefit from the same HyperNode and bundle mechanics.

## Implementation Plan

Phase 1 implements the core gang-aware eviction path end to end.

- Update `HyperNodeGradientForJobFn` and `HyperNodeGradientForSubJobFn` to include `SearchPurpose`, then update framework/session wiring and call sites so purpose is propagated consistently.
- Update `network-topology-aware` to honor purpose-specific ordering: keep allocation-oriented behavior for `PurposeAllocate`, and use eviction-oriented ordering for `PurposeEvict`.
- Add dedicated `gangPreempt` and `gangReclaim` actions, and wire them into action configuration and execution.
- Extract reusable placement logic from `allocate` so post-eviction simulation in gang-aware actions uses the same placement semantics.
- Add bundle utilities for splitting, sorting, flattening for plugin calls, shrinking/rebuilding after plugin filtering, and final selection bookkeeping, and update `gang` plugin `PreemptableFn` and `ReclaimableFn` so whole-bundle eviction can intentionally break a gang when required.

## Future Work

Future work focuses on optimization and flexibility after the core path is stable. The initial rollout can keep Job-level victim selection (one job as one whole bundle) by default or via per-job opt-out from bundle splitting, then move to full safe/whole splitting as the default for better disruption efficiency. The scoring model can be extended with penalties for destroying large amounts of unrequested resources. Bundle comparator precedence can also be extracted into a plugin callback so users can configure whether efficiency is applied before or after priority/fairness keys.
