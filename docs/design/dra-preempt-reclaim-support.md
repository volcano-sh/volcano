# Preemption and Reclamation Support for DRA ResourceClaim

## Background

Volcano already integrates Kubernetes Dynamic Resource Allocation (DRA) in two ways:

- Device fitting: the upstream `dynamicresources` plugin is registered as Filter / PreFilter / Reserve / PreBind / Score extension points inside the predicates plugin, so a pod referencing a `ResourceClaim` is only placed on a node whose devices can satisfy the claim's device requests.
- Queue quota: DRA requests are accounted into the capacity plugin through the `deviceclass/<DeviceClass>` key family (see [DeviceClass Quota Support in Capacity Plugin](./capacity-dra-support.md)).

Both paths, however, only cover the *allocate* direction. When a high-priority task needs a DRA device that is already held by a lower-priority job, the preemption and reclamation actions could not help: they evaluate victims only against CPU/memory numbers and node predicates, and every node that failed the DRA filter had already been filtered out before the preemptor was considered. As a result, a DRA device could stay occupied forever by a low-priority workload even when the cluster policy clearly allows taking it back.

This design adds preemption (within a queue) and reclamation (across queues) support for DRA devices, so that a task referencing one or more `ResourceClaims` can evict/reclaim victims holding the devices it needs.

## Design Goals

1. Reuse the upstream `structured.Allocator` as the single arbiter of "can these device requests fit this node", instead of reimplementing DRA allocation logic.
2. Guarantee intra-session consistency: all DRA judgments inside one scheduling session are based on one accounting snapshot, and session-local mutations (evict / pipeline) update the snapshot incrementally.
3. Simulate victim release before committing evictions, matching the CPU/memory victim-validation semantics that preemption and reclamation already use.
4. Handle shared `ResourceClaim`s correctly: a claim is only considered released when *every* referencing task on the node is a victim.
5. Reserve the preemptor's devices during the victim's graceful-termination window, so no other task can steal them.

## Non-Goals

- Gang preemption (`gang-preempt` / `gang-reclaim` actions) is not covered; a gang-level DRA design needs its own consistency rules and is left for future work.
- Changing the upstream `dynamicresources` plugin's Filter/Reserve/PreBind behavior itself; Volcano only orchestrates around it.
- Solving physical fragmentation across nodes: the same claim cannot be "half released"; a claim whose allocation spans several nodes is never treated as releasable on one node (see [Claim Locality](#claim-locality)).

## Core Idea: Snapshot-Based DRA Accounting

The fundamental problem with using informer-cache state directly for DRA preemption is that it is stale and non-simulatable: a pod evicted two statements ago may still hold its devices in the informer cache, and there is no way to ask the upstream plugin "what would this node look like if these victims were gone".

Volcano therefore maintains its own DRA accounting snapshot per node and rebuilds it at well-defined points:

- **At session open** (`openSession` in `pkg/scheduler/framework/session.go`): `util.BuildDRASnapshot` is called once before any action runs.
- **After a successful DRA Reserve** (`runReservePlugins` in `pkg/scheduler/plugins/predicates/predicates.go`): when the upstream `dynamicresources` plugin reserves devices for a task that is actually placed (Allocate/Pipeline event), the snapshot is rebuilt so the rest of the session sees the new allocation.

Between rebuilds, all session-local DRA mutations are applied *incrementally* to the snapshot:

| Session operation | Snapshot effect |
|---|---|
| `Statement.Evict` (victim selected) | task removed from the claim's ref set; when the last ref goes away, the claim's devices move into `node.DraReleasing` |
| `Statement.unevict` (eviction rolled back) | reverse of the above |
| `Statement.Pipeline` (preemptor parked on the node) | the preemptor's pre-allocated device set is merged into `node.DraPipelined` |
| `AddTask` / `RemoveTask` of a Pipelined task | `node.DraPipelined` updated accordingly |

So the invariant holds: **every DRA decision inside a session is answered from the snapshot (plus incremental deltas), never from a live informer query**. Live informer state is only consulted at snapshot-rebuild points.

## Data Model

### Device State: `DRADeviceInfo`

`pkg/scheduler/api/dra_device_info.go` introduces a device-set abstraction used for all four node-level fields:

```go
type DRADeviceInfo struct {
    Devices            sets.Set[structured.DeviceID]             // exclusively held devices
    SharedDevices      sets.Set[structured.SharedDeviceID]       // shared devices, keyed by (device, ShareID)
    AggregatedCapacity structured.ConsumedCapacityCollection     // consumed capacity per device
}
```

It supports `Merge` (union), `Subtract` (difference, guarded by `Contains` to prevent double deduction), and `Clone`. Devices with `AdminAccess` are skipped when building a state from allocation results, because admin-access allocations do not block normal allocations and releasing them frees nothing for the preemptor.

When the `DRAConsumableCapacity` feature gate is on, a device result carrying a `ShareID` is accounted as a shared device with consumed capacity instead of an exclusive device.

### Node-Level Fields

`api.NodeInfo` gains five DRA fields, all owned by the snapshot:

| Field | Meaning |
|---|---|
| `DraAllocated` | devices allocated on this node, computed from the cluster-wide `GatherAllocatedState` restricted to the node's ResourceSlices |
| `DraReleasing` | per-claim device sets currently in the pending-release window (keyed by `namespace/name`) |
| `DraPipelined` | devices pre-allocated by Pipelined tasks, aligned with the existing `Pipelined` resource accounting |
| `DraActiveClaims` | active claims (allocation present, including in-flight ones) mapped to this node, each with the set of referencing task UIDs |
| `DraSlices` | ResourceSlices of the pools relevant to this node, used by the allocator |

`NodeInfo.Clone` deep-copies all of them, which is what makes victim simulation on a cloned node safe.

### Task-Level Fields

`api.TaskInfo` gains:

- `DRAResourceClaimKeys map[string]bool` — **all** ResourceClaims the pod references. This is distinct from the existing `ResourceClaimKeys`, which only lists claims whose requests participate in DRA quota tracking. Device-level preemption must consider every claim, including claims without device requests that would be invisible to quota.
- `DRAPreAllocatedDevices *DRADeviceInfo` — the device set the DRA validator succeeded with; it becomes the task's reservation record when the task is pipelined.

## Snapshot Build

`util.BuildDRASnapshot` (`pkg/scheduler/util/dra_helper.go`) performs four steps per rebuild:

1. **Gather allocated state.** `mgr.ResourceClaims().GatherAllocatedState()` returns the cluster-wide allocated devices. Conflicting concurrent modification errors are retried with a bounded backoff (`gatherAllocatedStateMaxRetries`, 20 ms interval).
2. **Map slices to nodes.** All ResourceSlices are listed and indexed per node: a node gets the whole pools that have a slice with `spec.nodeName` on it, plus all shared pools (slices without `spec.nodeName`). Pools are passed whole because the allocator validates pool completeness and generation across slices.
3. **Gather active claims and build ref sets.** Every claim with `status.Allocation != nil` is collected; claims whose allocation is still in flight are filled in from `GetPendingAllocation` on a deep copy (never mutating the informer-cached object). For each node, `ComputeActiveClaimRefs` attaches a claim to the node and records which non-Pending tasks on that node reference it.
4. **Compute `DraReleasing`.** Tasks in `Releasing` status drop their UID from the claim's ref set; when the ref set becomes empty, the claim's devices are recorded in `DraReleasing`.

A claim is only attached to a node when `canReleaseOnNode` holds (see [Claim Locality](#claim-locality)); claims spanning nodes or devices selected only via node selector / `allNodes` are not attached and therefore can never be preemption targets.

### Claim Locality

A claim is considered releasable on a node only if **all** of its non-admin allocated devices are local to that node — i.e. they appear in the node's slice-level `spec.nodeName` devices or per-device `nodeName` under `PerDeviceNodeSelection` in the latest pool generation. Devices made available via a node selector or `allNodes` are not local by this definition. Rejecting the whole claim (rather than releasing a subset) guarantees that evicting a victim never frees devices on *other* nodes that the victim does not actually monopolize.

## DRA Fit Checks

Two check functions wrap the same core (`checkFit`), differing only in the allocated state they present to the allocator:

```go
func DraIdleCheck(task, node, draManager) (*DRADeviceInfo, error)      // node.DraAllocated as-is
func FutureDRAIdleCheck(task, node, draManager, victims) (*DRADeviceInfo, error)
```

`FutureDRAIdleCheck` derives the effective state as:

```
base = node.DraAllocated.Clone()
base -= every entry in node.DraReleasing          // devices already being released
base -= getVictimReleasedDevices(node, victims)   // devices the candidate victims would release
base += node.DraPipelined                          // devices reserved by pipelined tasks
```

`checkFit` then:

1. Resolves each of the task's claims. A claim that is already allocated (`status.Allocation != nil`) only needs its `NodeSelector` to match the node (`claimAvailableOnNode`); a claim allocated to a different node fails the check immediately.
2. For the remaining claims, runs a dry-run `structured.Allocator.Allocate` with the node's ResourceSlices and the computed allocated state, reusing the process-wide shared CEL cache.
3. On success, converts the allocation results back into a `DRADeviceInfo` — the pre-allocated device set.

`getVictimReleasedDevices` implements the shared-claim rule: victims' claims are deduplicated by claim key, and a claim's devices count as released **only when every task referencing it on the node is in the victim set**. If one non-victim task still references the shared claim, releasing the victims frees nothing.

## Integration per Scheduling Phase

### Allocate Action

- `predicate` (`allocate.go`): for tasks with DRA claims, `FutureDRAIdleCheck` runs after the regular predicates. On failure the node is marked `UnschedulableAndUnresolvable` with plugin `dynamicresources` and reason `insufficient DRA devices`. FutureIdle (not Idle) semantics is used deliberately: nodes whose devices are in the releasing window must not be excluded, because the releasing is expected to complete.
- `allocateResourcesForTask`:
  - Bind branch: `DraIdleCheck` must pass in addition to `InitResreq <= node.Idle`.
  - Pipeline branch: `FutureDRAIdleCheck` (no victims) must pass in addition to `InitResreq <= node.FutureIdle()`; the resulting device set is stored in `task.DRAPreAllocatedDevices`.

The failure statuses produced here are recorded in the session's `FitErrors`, which is what enables the next step.

### Bridging Allocate → Preempt/Reclaim

`Session.FilterOutUnschedulableAndUnresolvableNodesForTask` normally removes all `UnschedulableAndUnresolvable` nodes from the preempt/reclaim candidate set. For tasks with DRA claims, nodes that were excluded *only* because of insufficient DRA devices (`FitErrors.GetDRAFailedNodes`, matched via `IsDRAInsufficientDevicesStatus`) are removed from the skip set — their shortage is exactly what preemption is supposed to fix. Status recognition covers both the upstream filter message (`cannot allocate all claims`) and Volcano's own validator message (`insufficient DRA devices`).

Correspondingly, the predicates plugin lets DRA-insufficient-device statuses pass through instead of failing the task, so the same predicate call remains usable in the preempt phase (`PredicateForPreemptAction`).

Once kube-scheduler ships its DRA preemption support, the DRA Filter will return `Unschedulable` when preemption might help, and this logic can be removed. See: [DRA Preemption Alpha](https://github.com/kubernetes/kubernetes/pull/143456)

### Preempt Action

- `preemptorFitsOnNode` adds `draFutureIdleSatisfied` to the existing checks (allocatable, `FutureIdle`, predicate). On success it records `preemptor.DRAPreAllocatedDevices`.
- `util.ValidateVictims` now takes the `SharedDRAManager` and, for DRA preemptors, runs `FutureDRAIdleCheck` with the full victim list — the DRA counterpart of the CPU/memory simulation that already happens above it. This check is read-only (victims are passed explicitly instead of being read from `DraReleasing`), so it is safe before any eviction is committed and safe for parallel dry-runs.
- `SelectVictimsOnNode` simulates eviction on a cloned node: `removeTask` calls `nodeInfo.AddDraReleasing(rti)` and the restore path calls `nodeInfo.RemoveDraReleasing(ati)`, so the incremental-eviction loop ("evict lowest-priority task until the preemptor fits") works for devices the same way it works for CPU/memory. The DRA future-idle check gates both the early-exit path and the final fits check.
- `normalPreempt` uses a per-node temporary statement: evictions are only merged into the caller's statement when the preemptor successfully pipelines. The final `Pipeline` reserves the preemptor's devices via `DRAPreAllocatedDevices`.
- `topologyAwarePreempt` re-runs `draFutureIdleSatisfied` after the victim evictions have been committed to the temporary statement (at that point they are already visible in `DraReleasing`), then pipelines.

### Reclaim Action

- `reclaimerFitsOnNode` adds `draReclaimFutureIdleSatisfied`, symmetric to the preempt path.
- `ValidateVictims` is shared with preemption, so reclamation gets the same victim-release simulation for free.

### Statement / Reservation Semantics

- `Statement.Evict` → `node.AddDraReleasing(reclaimee)`; `Statement.unevict` → `node.RemoveDraReleasing(reclaimee)`. `AddDraReleasing` is conservative: if the claim is unknown or already unreferenced, nothing is accounted; the devices only enter `DraReleasing` when the evicted task was the last referrer.
- When the preemptor is pipelined, `NodeInfo.AddTask` merges `task.DRAPreAllocatedDevices` into `node.DraPipelined` (also on `setNode` after rollback). This is the reservation: during the victim's graceful-termination window, any other task trying to allocate those devices will fail the DRA check, because `DraPipelined` is added back into the effective allocated state.
- For pipelined tasks, the predicates plugin skips the upstream DRA Reserve plugin entirely: the actual claim allocation happens in a later scheduling cycle after the victims have fully terminated, and re-reserving against informer state at this moment would fail ("not found") or steal a stale allocation. Device allocation is re-evaluated then, on a rebuilt snapshot.

### Rebuild Trigger Details

`runReservePlugins` fires from the Allocate event (a task actually placed on a node). For a non-pipelined task the DRA Reserve succeeds and the snapshot is rebuilt immediately, so subsequent tasks in the same session see the devices as taken. For a pipelined task the reserve is skipped and no rebuild happens — correct, because the pipelined task's devices are accounted through `DraPipelined`, not through the informer-backed snapshot.

## Consistency and Failure Handling

- **Snapshot rebuild failure is non-fatal.** Both rebuild points log the error and keep the previous snapshot; a stale snapshot only risks a missed opportunity, never a double allocation by itself (the final bind still goes through the upstream PreBind path).
- **No double deduction.** `DRADeviceInfo.Subtract` refuses to subtract a state that is not fully contained (`Contains`) and skips with a log instead, protecting against e.g. subtracting the same victim's devices twice.
- **Informer objects are never mutated.** In-flight allocations are filled in on deep copies; `DraActiveClaims` holds deep copies after `NodeInfo.Clone`.
- **Over-reservation is bounded.** If a pipelined preemptor never gets bound (victim never terminates), its devices stay in `DraPipelined` only until the session ends or the task leaves Pipelined status; the next session's snapshot starts from informer state again.

## E2E Coverage

`test/e2e/dra/dra_preempt_test.go` covers, on a single node with a single device:

1. Preemption of a low-priority job holding the only device; the evicted victim stays pending (no overselling).
2. A shared claim stays allocated while a non-victim referrer remains.
3. A shared claim is released once every referrer is a victim.
4. Reclamation of a device for a queue taking back its deserved share.
5. The preemptor's pre-allocated device is preserved during the victim's graceful exit.
6. A pending job is rescheduled onto the node after the device is finally released.

## Scope Limitations and Future Work

- Gang preemption / gang reclamation for DRA jobs is not supported: evicting part of a gang whose shared claim keeps other members alive needs gang-aware release rules.
- A claim whose devices are selected via node selector / `allNodes` (not node-local) is never a preemption target.

## Why This Design

- **One allocator.** The fit question is always answered by the upstream `structured.Allocator`; Volcano only controls which allocated state it sees. Device-selection semantics (constraints, taints, consumable capacity, partitionable devices) therefore stay automatically aligned with upstream.
- **Snapshot + deltas instead of live queries.** Informer state cannot express "after these victims are evicted" and can be several events behind within a session; a snapshot taken at well-defined commit points plus incremental evict/pipeline deltas provides both simulation capability and intra-session consistency.
- **Claim-level, ref-counted release.** Shared claims and multi-referrer accounting are handled once, in `DraActiveClaims`/`getVictimReleasedDevices`, and every caller (preempt, reclaim, validate, simulate) shares the same rule.

## References

- [DeviceClass Quota Support in Capacity Plugin](./capacity-dra-support.md)
- [Kubernetes DRA Documentation](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/)
- [DRA User Guide: Enable DRA](../user-guide/how_to_enable_dra.md)
- [DeviceClass Quota User Guide](../user-guide/how_to_use_dra_quota.md)
