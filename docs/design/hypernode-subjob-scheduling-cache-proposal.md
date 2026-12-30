# HyperNode Placement Caching for Homogeneous SubJobs

Related request: [Issue #6450](https://github.com/volcano-sh/volcano/issues/6450).

## Summary

Within a VCJob, the first homogeneous SubJob follows the original scheduling path and builds a domain-level index.
Subsequent SubJobs reuse gradients, domain scores, and successful trial observations, refresh changed domains, and try higher-scoring candidates first.
**A candidate is accepted only after every Pod in the current SubJob passes an actual placement trial in that domain.**

## Background and Motivation

### Workload

Large-model training can launch hundreds or thousands of groups with identical resource and topology requirements in one VCJob.
The scheduler represents these groups as SubJobs and repeatedly selects a HyperNode for each group.
Offline inference shards within one Job can exhibit the same pattern.

The following example uses the workload described in the issue.

| Item | Configuration |
| --- | --- |
| Cluster | 6000 nodes, each with 8 NPUs |
| Topology | 750 tier-1 domains → 94 tier-2 domains → 1 tier-3 root domain |
| Job | 1250 SubJobs × 4 Pods × 8 NPUs, requesting 40000 NPUs in total |
| Affinity scope | Job allows up to tier 3; SubJobs allow up to tier 2, with lower tiers tried first |

Each tier-1 domain contains 8 nodes. Of the tier-2 domains, 93 contain 8 tier-1 domains each, and the remaining domain contains 6.

### Repeated Candidate Enumeration

Before this optimization, `allocateForSubJob` repeats the following process for every SubJob.

```mermaid
flowchart LR
    S["SubJobs 1, 2 … S"] --> G["Build HyperNode gradients"]
    G --> R["Filter by aggregate resources"]
    R --> H["Trial each candidate domain"]
    H --> V["Score successful domains<br/>Select a placement"]
    H --> P
    subgraph Trial["Repeated within each domain"]
        P["Per Pod<br/>Queue / PrePredicate"] --> N["Candidate nodes<br/>Predicate / NodeOrder"]
        N --> T["Statement<br/>Temporary allocation and rollback"]
    end
```

If approximately 750 candidate domains reach placement trials for each group, 1250 groups require approximately **937500 domain trials**.
This is a conditional estimate; gradients and aggregate resource filtering determine the actual count.

### Each Trial Includes Pod-to-Node Matching

A complete domain trial must place the Pods of a SubJob sequentially on available nodes.
`Predicate` checks current resources and applicable constraints. `NodeOrder` runs when multiple nodes are feasible.
Each temporary allocation changes the resources available to subsequent Pods.

Repeated work therefore grows with **homogeneous SubJobs × candidate domains × cost per domain trial**.
The accepted placement must pass validation with the current Pods.

### Changes Usually Affect Few Domains

After placing a SubJob, changes are concentrated in domains containing the occupied nodes.
Resources and topology state in other domains often remain reusable, yet subsequent groups enumerate and trial them again.
**The optimization reduces these repeated trials, full-domain resource scans, and scoring operations.**

## Goals and Non-Goals

### Goals

| Goal | Acceptance focus |
| --- | --- |
| Reduce repeated domain evaluation across homogeneous SubJobs | Fewer complete domain trials, resource scans, and domain scoring operations |
| Preserve scheduling correctness | Actual trials with current Pods preserve resource accounting, hard topology constraints, Gang requirements, and Queue checks |
| Preserve selection order for built-in topology policies | Search in the original gradient order and descending domain score order; selection among equal-scoring domains may change |
| Bound cache overhead and support opt-out | Bounded lifetime and capacity, a configuration switch, and buffered metric updates |
| Measure practical benefits | Compare binding latency, scheduler CPU/memory, cache coverage, and fallbacks; distinguish operation counts from elapsed time |

### Non-Goals

| Area | Boundary |
| --- | --- |
| Sharing scope | Reuse across Jobs, candidate root domains, or Sessions requires a separate design |
| Node-level acceleration | Reusing Pod-to-Node bindings, replaying device reservations, and sharing static filters among Pods in a SubJob are deferred |
| Search policy | Bounded search and candidate visit budgets belong to a second phase |
| Scheduling APIs and other actions | Use existing APIs and integrate with `allocate` first; evaluate preemption and reclaim paths separately |
| Additional workload states | Partial Gangs and already-placed SubJobs are deferred; HyperNode membership follows the Session snapshot |

## Recommended Use Cases

**Benefits increase when a Job has many homogeneous SubJobs in one candidate root domain, many candidate domains, and few domains changed by each placement.**

| Recommendation | Workload | Expected benefit |
| --- | --- | --- |
| Primary use case | Large-model pretraining or fine-tuning launches hundreds or thousands of homogeneous SubJobs in one VCJob | Many subsequent groups reuse the first group's domain index, substantially reducing repeated trials |
| Recommended | Offline inference launches multiple homogeneous, multi-Pod shards within one Job | Shards repeat the same domain selection process as training groups |
| Conditional | Mixed 1/2/4/8-NPU groups form a few homogeneous classes, each with many groups | Each class can reuse its own index; fragmentation and failed revalidation can reduce gains |
| Limited benefit | Few SubJobs, or each group has different resource, node-selection, or topology requirements | Few groups can share the initial indexing cost |
| Limited benefit | Only one or two candidate domains, or each placement changes most domains | Few trials can be eliminated, and refresh costs become significant |
| Little or no benefit | One large Gang, a Job without SubGroups, or ordinary online inference using Deployments or independent Pods | Few or no opportunities for cross-SubJob reuse within one Job |
| Little or no benefit | Many small Jobs, or groups scheduled across different root domains and Sessions | Frequent cold starts limit reuse |

## Configuration and Usage

### Scheduler Configuration

The cache is **enabled by default** for `allocate` in schedulers containing this feature.
Administrators configure it through `configurations` in `volcano-scheduler.conf`.

```yaml
configurations:
  - name: allocate
    arguments:
      subjobPlacementCacheEnable: true
```

Set the argument to `false` to disable the cache for `allocate`.
The scheduler automatically creates classes and reuses results for SubJobs meeting the eligibility requirements below.

### Job Specification

Jobs use the existing VCJob topology and `partitionPolicy` fields.
The following fragment uses the grouping and topology settings from the example workload.
Pod resource requests are configured in the task template.

```yaml
spec:
  schedulerName: volcano
  minAvailable: 5000
  networkTopology:
    mode: hard
    highestTierAllowed: 3
  tasks:
    - name: worker
      replicas: 5000
      partitionPolicy:
        totalPartitions: 1250
        partitionSize: 4
        networkTopology:
          mode: hard
          highestTierAllowed: 2
```

This example sets the Job's startup threshold to 5000.
The complete-Gang eligibility requirement applies to each SubJob; the Job's `minAvailable` can be configured independently.
Groups declare matching Pod resource and scheduling requirements, and each group's minimum required task count equals its Pod count.
Cache eligibility requires actual HyperNodes and an explicit SubGroup policy.

## Eligibility and Constraints

### Workload Settings That Bypass the Cache

The Pod fields below correspond to `spec.tasks[].template.spec` in a VCJob.
Checks use the effective Pod after admission. **Pod-level relationship rules bypass only the SubJob containing that Pod.**

| Setting | Trigger | Bypass scope |
| --- | --- | --- |
| Pod `affinity.podAffinity` | Any required or preferred term | Current SubJob |
| Pod `affinity.podAntiAffinity` | Any required or preferred term | Current SubJob |
| Pod `topologySpreadConstraints` | Any explicit constraint, including `DoNotSchedule` and `ScheduleAnyway` | Current SubJob |
| Pod `schedulingGates` | Any Pod in the Job remains blocked by an effective scheduling gate | Current Job |
| Pod `resourceClaims` | The Job declares a ResourceClaim or has a parsed DRA/ResourceClaim request | Current Job |
| PodGroup annotations `volcano.sh/task-topology-affinity`, `volcano.sh/task-topology-anti-affinity`, `volcano.sh/task-topology-task-order` | Any nonempty annotation value | Current Job |
| Queue annotation `volcano.sh/nodegroup-resource-limits` | A nonempty annotation value on the Job's Queue | Current Job |
| Scheduler feature gate `UnschedulableJobCache=true` | Rejection tracking is enabled in the Session | Jobs in the current Session |

A bypassed SubJob follows the original path. A successful placement still marks affected domains dirty in the current root cache so other SubJobs of the Job can refresh them.

### Runtime State and Plugin Constraints

| Condition | Handling |
| --- | --- |
| The group is a partial Gang, has placed or nominated tasks, or contains non-Pending or BestEffort Pods | Use the original path for this SubJob |
| No effective topology search bound remains after Session conversion, or the group's pending task set is incomplete | Use the original path for this SubJob |
| The Job has skipped Tasks or missing Task/Pod information | Use the original path for this Job |
| The limit of 32 classes per root or 4096 domain entries per class is exceeded, or class initialization fails | Use the original path for the affected new class; existing valid classes remain usable |
| A custom plugin changes gradients/scores based on fields absent from the key, depends on untracked cross-domain state, or cannot roll back callbacks | Plugin integrators must validate and meet the cache contract; administrators should disable the cache during validation |

Class matching includes resources, NodeSelector, NodeAffinity, and tolerations.
PodGroup-level anti-affinity, Soft topology with an effective Session search bound, default soft topology-spread scoring,
Pipeline, and differing Pod labels remain eligible and are checked through the existing placement path.
Reverse affinity constraints from existing Pods are checked during actual trials with the current group.

## Expected Benefits and Theoretical Model

### Domain Trial Counts

The model covers **one candidate root domain, one homogeneous class, and one visited gradient**.

| Symbol | Meaning |
| --- | --- |
| `S` | Number of homogeneous SubJobs in the scheduling round |
| `H_i` | Candidate domains actually trialed for group `i` on the original path |
| `q_i` | Total domain trials for group `i` on the cache path, including revalidation, unknown domains, and fallback trials |
| `D_i` | Domain entries requiring refresh when group `i` queries the cache |
| `F` | Average cost of one domain trial |

```text
Original path:                  N_original = Σ H_i
Cache path:                     N_cache    = H_1 + Σ q_i, i = 2 … S
One successful trial per group: N_cache    = H_1 + S - 1
```

For `S=1250` and `H_1=750`, assume the first group builds a valid index and every subsequent group succeeds on its first trial.
The cache path then requires **750 + 1249 = 1999 trials**.

| Model | Original trials | Cached trials | Trial reduction | Count ratio |
| --- | ---: | ---: | ---: | ---: |
| Illustrative fixed count of 750 candidates per group | 937500 | 1999 | 99.79% | Approximately 469× |
| Initially idle full nodes; two groups fill each tier-1 domain, reducing candidates through resource filtering | 547500 | 1999 | 99.63% | Approximately 274× |

The second row assumes only resource constraints tracked through node capacity, sufficient Queue quota, and placements that fill one domain with every two groups.
Each group occupies 4 whole nodes, so a tier-1 domain holds 2 groups.
Thus `H_i = 750 - floor((i - 1) / 2)`, summing to 547500 for 1250 groups.
Both rows illustrate computation counts under explicit assumptions. Actual counts must be checked against metrics.

### Remaining Costs and Overall Latency

| Work | Cost after caching |
| --- | --- |
| Node matching within a domain | Each actual trial still performs per-Pod filtering, node selection, and temporary allocation |
| Indexing and scoring | The first group builds a score index in addition to its original-path work; subsequent groups refresh `Σ D_i` entries |
| Cache maintenance | Per-group key construction, class lookup, score-bucket maintenance, and reverse lookup for changed nodes |
| Existing scheduling and binding | Other scheduler paths, controllers, and API binding still process the workload |

If the average domain trial cost remains approximately stable, trial work decreases from
`Σ H_i × F` to `(H_1 + Σ q_i) × F`.
Overall gains depend on the original latency fraction `p` spent on this work and the added indexing, refresh, and lookup cost `e`, expressed as a fraction of original latency.

```text
Overall scheduler speedup ≈ 1 / ((1 - p) + p / r + e)
r = ratio of original to cached domain trial counts
```

For example, with `r≈274`, `p=90%`, and negligible additional maintenance cost, the overall speedup is approximately **9.7×**.
Profiling and A/B measurements under identical configurations must establish `p`, `e`, and the per-trial cost.
End-to-end binding latency also depends on overlap with Pod creation, API throughput, and controller processing.

### Conditions That Reduce Benefits

More high-scoring unknown domains, failed revalidation, and fallbacks increase `q_i`.
When cached candidates are exhausted, the current group uses the original path to complete selection and failure diagnostics, potentially traversing candidates twice.
Overlapping membership, many domains changed per group, and many homogeneous classes increase refresh and invalidation costs.
Changing the root domain or Session requires rebuilding indexes. Low eligibility rates also reduce practical gains.

## Design

### Index the First Group and Reuse Across Subsequent Groups

```mermaid
flowchart TD
    Q["Current SubJob"] --> A{"Eligible?"}
    A -- No --> O["Original scheduling path"]
    A -- Yes --> C{"Class index exists?"}
    C -- No --> B["First group follows original path<br/>Record gradients, scores, and successful trials"]
    B --> I["Store score buckets per gradient"]
    C -- Yes --> D["Refresh dirty domains<br/>Resource filtering and scoring"]
    D --> E["Original gradient order, descending score<br/>Prefer prior success among equal scores"]
    E --> F["Actual per-Pod trial of current group"]
    F -- Success --> K["Keep current Statement<br/>Apply existing Gang / Queue checks"]
    F -- Unknown-domain failure --> E
    F -- Prior-success failure --> U["Mark only this domain Unknown"]
    U --> O
    K --> M["Mark changed domains dirty<br/>Refresh for the next homogeneous group"]
```

When a valid class already exists, successful trials on the original fallback path can update its observations.
If a score bucket contains no prior successes, try unknown domains from a random starting position and return the first successful placement.
The built-in `network-topology-aware` (NTA) and `group-topology-affinity` (GTA) paths retain gradient priority and domain score order; selection among equal scores may change.

| Reusable domain-level results | Work performed on every actual trial |
| --- | --- |
| Gradient membership/order and aggregate resource filtering | `PrePredicate` and `Predicate` for the current Pods |
| Per-gradient score buckets and current base scores | `NodeOrder` when multiple nodes are feasible |
| Domain trial status, `Unknown` / `ReusableFit` | Queue `Allocatable`, device checks, and Statement allocation/rollback |

Score buckets provide direct access to previously successful candidates, avoiding full-domain scoring for each subsequent group.
A cache-path success retains the Statement from the current group's actual trial.
`ReusableFit` records a successful trial by a previous homogeneous group and prioritizes revalidation.
`Unknown` means no currently valid success observation exists; the domain remains eligible for an actual trial.

### Sharing Scope and Class Matching

Cache scope is **Session → Job → candidate root domain → homogeneous class**.
The candidate root domain bounds the outer Job search. Individual groups can select different HyperNodes within it.
The corresponding cache is released when switching root domains or ending the Session.

| Level | Class key fields |
| --- | --- |
| SubJob | Pod count, minimum required task count, and effective Session topology policy |
| Pods in trial order | `Resreq`, `InitResreq`, `NodeSelector`, normalized `NodeAffinity`, and `Tolerations` |

Differences in labels, names, and UIDs are handled by actual trials with the current Pods.
Extension plugins must ensure that fields absent from the key and untracked shared state do not change reused hard gradients or domain scores.

### Refresh Only Affected Domains

```mermaid
flowchart LR
    P["Any successful group placement<br/>Including bypassed groups and Pipeline"] --> N["Nodes changed by Statement"]
    N --> R["Reverse node membership index"]
    R --> D["All containing domains<br/>Including ancestors and overlaps"]
    D --> M["Mark affected classes dirty"]
    M --> U["Refresh before next lookup<br/>Resource filtering + base scores<br/>Prior success becomes Unknown"]
```

The same reverse index serves NTA Allocate/Deallocate callbacks, reducing full-domain scans during trials and rollback.
Resource scoring and plugin score accumulation use deterministic ordering so batch indexing and single-domain refresh produce comparable scores.

### Core Structures and Integration Points

| Component | Responsibility |
| --- | --- |
| `subJobPlacementContext` | Integrate with `allocate`; manage root cache lifetime and action-level metric buffers |
| `subJobPlacementCache` | Store the root domain name and `map[subJobPlacementKey]*subJobPlacementClassCache` |
| `subJobPlacementClassCache` | Store ordered gradients, dirty domains, and minimum resource requirements; track index validity and initialization failure |
| `subJobGradientCache` | Store `resourceFit`, `baseScore`, and `status` per domain; maintain score order using a B-tree and score buckets |
| `placementScoreBucket` | Separate prior successes from unknown domains at the same score; support random selection of a prior success and constant-time removal |
| `HyperNodeIndex.DomainsForNode` | Map changed nodes to all containing domains, including ancestors and overlapping domains |

NodeAffinity expressions, terms, and set values are normalized on copies. Tolerations are also sorted by semantics.
This avoids splitting classes solely because of list ordering. Pod order in the key follows actual trial order.

A complete Pending group has no placed tasks, so NTA's task-count tie-breaking contribution is zero and domain base scores can be recomputed independently.
Other HyperNode plugins must meet the same gradient, scoring, and invalidation contract.
Failed initialization leaves a failure marker, preventing repeated full-domain indexing attempts by subsequent homogeneous groups.

### Core Call Sequence

The diagram illustrates a first group that successfully builds an index and obtains a placement, using function and structure names from this branch.
These functions belong to the `allocate` action. Per-Pod matching invokes configured plugins through Session extension points such as
`PrePredicate`, `Predicate`, and `NodeOrder`.

`allocateForSubJobOriginal*` denotes both `allocateForSubJobOriginal` and `allocateForSubJobOriginalWithCache`.
This change extracts them from the existing domain-selection logic in `allocateForSubJob`.
The latter updates successful observations during fallback to the original path.

```mermaid
sequenceDiagram
    participant A as allocateForJob
    participant E as allocateForSubJob
    participant C as subJobPlacementClassCache
    participant O as allocateForSubJobOriginal*
    participant P as allocateResourcesForTasks
    participant S as framework.Statement

    A->>A: startPlacementRoot creates root cache
    Note over A,S: First homogeneous SubJob
    A->>E: Schedule first group; check eligibility and class key
    E->>O: allocateForSubJobOriginal
    O->>C: initializeClass calls initialize to index gradients and scores
    loop Candidate domains in the current gradient
        O->>P: Trial current Tasks in this domain
        Note over P,S: Per Pod: Allocatable / PrePredicateFn / PredicateNodes / NodeOrder
        P->>S: Allocate / Pipeline
        P-->>O: Trial result
        opt Complete group trial succeeds
            O->>S: SaveOperations, then DiscardWithError
            O->>C: markFit records successful trial
        end
    end
    O->>O: Score successful candidates and select a placement
    O->>S: RecoverOperations restores selected placement
    O-->>E: First group's Statement
    E->>E: Store valid class in cache.classes
    E-->>A: First group result
    A->>C: Mark all domains containing changed nodes dirty

    Note over A,S: Subsequent homogeneous SubJob
    A->>E: Schedule next group; check eligibility and class key
    E->>C: refresh resources and scores; prior successes become Unknown
    C-->>E: Refresh complete
    E->>E: placeSubJobFromCache follows gradient and score order
    Note over E,P: Prefer prior success at equal scores; continue after unknown-domain failure
    E->>P: Trial current Tasks in candidate domain
    P->>S: Allocate / Pipeline for current Pods
    P-->>E: Current trial result and cleanup status
    alt Complete group trial succeeds
        E-->>A: Retain current successful Statement
        A->>C: Mark domains containing changed nodes dirty
    else Prior-success trial fails and cleanup completes
        E->>C: markUnknown downgrades only the failed domain
        E->>E: Restore group-local diagnostics
        E->>O: allocateForSubJobOriginalWithCache
        Note over O,S: Reuse per-domain allocation, rollback, and recovery
        opt Original-path candidate succeeds and cleanup completes
            O->>C: markFitByName updates that domain's observation
        end
        O-->>E: Original-path result
        E-->>A: Return result
        opt Original path obtains a placement
            A->>C: Mark domains containing changed nodes dirty
        end
    end
    A->>A: finishRoot releases current root cache
```

`allocateResourcesForTasks` is the entry point for per-Task allocation within a domain.
It filters nodes through `PredicateNodes` and invokes NodeOrder scoring through `prioritizeNodes` / `PrioritizeNodes`.
After node selection, `allocateResourcesForTask` calls Statement Allocate or Pipeline.
These operations modify temporary Session state. Job-level selection and commit follow the existing workflow.
The next section covers dirty-domain refresh failures and trial cleanup errors.

## Correctness and Fallback

| Event | Handling |
| --- | --- |
| Actual trial fails in a previously successful domain | Roll back current operations, mark only the failed domain `Unknown`, and fall back to complete original selection at most once for the current group |
| A domain trial succeeds during initial class construction, unknown-domain validation, or original-path fallback carrying a valid class | Update the domain's success observation for subsequent homogeneous groups |
| Cached candidate search is exhausted | Use the original path for complete selection and failure diagnostics; successful candidates may update observations |
| Dirty-domain refresh fails | Use the original path for the current group; retain the old index and dirty set for a later refresh attempt |
| SubJob cleanup or operation replay reports an error | Log the error, continue with the next group, and retain other entries in the root cache |

Domains that fail the first group's trial remain `Unknown`.
If the index is valid and the original path returns normally, retain the class even when the first group finds no placement.
Later groups can reuse gradients and scores and retry actual placement.
When a root cache already exists, successful placements by bypassed groups or original-path fallback after refresh failure only mark affected domains dirty.
The existing scheduling path remains responsible for Gang checks, Queue admission, and final placement.

Refresh computes updates before committing them and replaces index entries only after all pending updates are valid.
Subsequent groups complete refresh before selecting from the index.
Group-local failure records are cleared before switching trial domains. Fallback restores placement fields and diagnostic state.
Statement handles temporary allocation, compensating release, and partial replay cleanup. A successful cache path retains the current trial operations.

Reverse affinity checks for newly trialed Pods use the upstream Snapshot synchronization merged in [PR #6448](https://github.com/volcano-sh/volcano/pull/6448).
Device-private state and extension callback reversibility require validation with commercial plugins.

## Observability and Validation

| Metric | Purpose |
| --- | --- |
| `volcano_subjob_placement_cache_decisions_total{result,reason}` | Inspect class creation, hits, bypasses, and fallbacks; identify configuration or state restrictions by reason |
| `volcano_subjob_placement_cache_domain_work_total{operation,path}` | Compare domain scoring and trials across original and cache paths; cached trial counts include both `domain_trial` and `winner_trial` |
| `volcano_subjob_placement_cache_duration_seconds{phase="allocate_session"}` | Measure the entire allocate action when the switch is enabled and the round reaches HyperNode/SubGroup cache eligibility checks |

Counters are buffered within the action and exported to Prometheus in a batch at action completion.
Metrics may therefore become visible only after the action ends.
Labels use bounded enumerations. Benchmark tooling measures end-to-end binding latency separately.

| Validation area | Current evidence or follow-up |
| --- | --- |
| Original-path semantics and resource accounting | Unit tests cover class keys, scores, overlapping-domain refresh, fallback, rollback, and reverse required anti-affinity after a bypassed SubJob |
| Small-scale functional regression | After rebasing onto the merged snapshot fix, race-enabled tests passed for 15 affected scheduler packages, including the previously pending reverse anti-affinity case. Earlier integration runs passed 4 cache E2E cases, 44 regular HyperNode cases, and 4 independent controller cases |
| Early 2100-node KWOK A/B | Submission-to-all-bound latency was 115.1 → 44.2 seconds and 134.7 → 48.4 seconds in two paired runs |
| Final submission and commercial deployment | Targeted validation remains for 6000 nodes, real NPUs, mixed-size requests with fragmentation, peak memory, and GC |

Versions and environment for the early A/B runs are documented in the [experiment report](https://github.com/wangyang0616/volcano/blob/d61e943da/docs/design/hypernode-subjob-placement-cache-2100-local-ab.md).
Further performance evaluation should record binding latency, domain trial/scoring counts, cache hits/fallbacks, CPU, and memory.
Functional comparisons should cover Hard/Soft topology, PodGroup anti-affinity, equal-score selection, overlapping domains, resource exhaustion,
fragmentation, failed-observation downgrade, and rollback.
Large-scale comparisons should use identical plugins, CPU limits, and logging settings.
Repeat timing runs without profiling, then collect CPU, heap, and GC profiles separately.
