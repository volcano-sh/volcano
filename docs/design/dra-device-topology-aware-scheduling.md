# DRA Device Topology-Aware Scheduling

## Background

Volcano runs kube-scheduler's `dynamicresources` plugin inside the `predicates` plugin. It finds devices that **fit** a ResourceClaim (CEL selectors, counters, taints, constraints), reserves them, and writes the result to the claim at PreBind.

It doesn't look at **where** the devices sit. The upstream allocator walks the devices in order and stops at the first full solution, so it takes the first fit, not the best one. Volcano's HyperNode placement doesn't count DRA devices at all.

For AI workloads, placement matters at two levels:

| Level | Example | Why |
|---|---|---|
| Inside a Node | GPUs under one PCIe root, or on one NUMA node | Faster GPU-to-GPU and GPU-to-NIC traffic, less cross-socket traffic |
| Across Nodes | All Pods of a gang inside one rack or one NVLink fabric | Faster collective communication |

This design adds both, on top of DRA, without a new allocation path. It replaces the device plugin based design in #5965.

Source versions used for code references: k8s.io/kubernetes v1.37.2, k8s.io/dynamic-resource-allocation v0.37.2, k8s.io/kube-scheduler v0.37.2 (as in Volcano's go.mod).

## Gap Analysis

| Capability | `dynamicresources` | Binpack DRA (#6134) | Missing |
|---|---|---|---|
| Find, reserve and write devices to the claim | Yes | — | — |
| Track allocated and in-flight devices | Yes (`SharedDRAManager`) | Reads them | — |
| Hard "same domain" rule for one claim | Yes (`constraints.matchAttribute`), first fit | — | — |
| Node scoring | Only for prioritized lists (`firstAvailable`) | Device **count** per Node | **Domain fit inside a Node** |
| Choice among fitting device sets | First fit, no scoring | — | **Best-fit domain** |
| Gang placement that counts DRA devices | — | — | **HyperNode fit check and scoring** |

One more gap: Pods that request an extended resource served by DRA (for example `nvidia.com/gpu: 2`, KEP-5004) get a claim created by the scheduler with only a DeviceClass and a count, and no constraints (`extendeddynamicresources.go`). Those users get no topology at all today.

## Goals

- Score Nodes by how well a Pod's DRA requests fit topology domains.
- Steer the upstream allocator to the best-fit domain without changing its logic.
- Apply to every DRA Pod once enabled, with no per-workload API.
- Vendor-neutral: use only the Kubernetes standard device attributes, with no per-vendor code or configuration.
- Make HyperNode filtering and scoring count DRA devices, through plugin hooks rather than DRA code in `allocate.go`, and support a device "fabric" tier.
- Real Kind e2e tests with a DRA driver.

## Non-Goals

- A per-workload API field (see [Why No API Field](#why-no-api-field)).
- Device plugin support (see [Alternatives](#alternatives-considered)).
- A Volcano-owned device ledger, reservation or bind path.
- Changing ResourceClaims or DeviceClasses.
- Planning the devices of all Pods of a gang jointly. Each Pod gets its best domains; the gang is kept together by HyperNode.

## Design

### Why No API Field

The feature is turned on in the scheduler configuration and applies to every Pod with DRA requests, including Deployments, PyTorchJob and Ray Pods that never set Volcano Job fields.

| Reason | Detail |
|---|---|
| The claim already says what to place | A claim with `deviceClassName: gpu.nvidia.com, count: 4` tells the scheduler the DeviceClass and the count. Repeating the DeviceClass in a Job field adds no information. |
| Best fit must apply to every Pod | If a Node has `root-a` with 2 of 4 GPUs free and `root-b` with 4 free, a 1-GPU Pod that doesn't opt in can take a GPU from `root-b`, and a later 4-GPU Pod no longer fits under one root. Best fit only keeps whole domains free if every DRA Pod follows it. |
| The devices already carry their topology | The DRA driver publishes standard attributes on each device in the ResourceSlice. A driver that publishes none gets today's behavior. |

There is no per-workload opt-out. This is acceptable because the feature is only a preference: it never blocks a Pod, it is neutral when no topology attribute is published, and users who need a guarantee keep using `matchAttribute` (see [Hard Rules](#hard-rules)).

### Topology Domains

A domain is a set of devices on one Node that share the same value of a topology attribute. The design uses the two Kubernetes standard attributes, defined once for all drivers in `k8s.io/dynamic-resource-allocation/deviceattribute`, tightest first:

| Order | Attribute | Domain |
|---|---|---|
| 1 | `resource.kubernetes.io/pcieRoot` | Devices under the same PCIe root complex |
| 2 | `resource.kubernetes.io/numaNode` | Devices on the same NUMA node |

A PCIe root always sits inside one NUMA node, so the order is fixed.

- A device without the attribute is **not** in any domain at that level. It is never preferred and always goes after the domain devices, in its original order.
- `numaNode` can be an integer list when the alpha `DRAListTypeAttributes` gate is on. The first entry is the device's own NUMA node, and the design groups by that entry.
- Major GPU drivers publish `pcieRoot`, and most also publish `numaNode`. NVIDIA, AMD and Intel DRA drivers publish no NVLink, xGMI or XeLink attribute today. Vendor link-group attributes (for example AWS Neuron `devicegroupN_id`) can be added later as an optional setting.

### Ranking Domains

One pure function is shared by scoring and ordering. It works on one Node and one request:

`rankDomains(devices on the Node, unavailable devices, request) -> best domain, level, domains in order`

1. Read the Node's ResourceSlices and the allocated devices from `ssn.SharedDRAManager()`. `ListAllAllocatedDevices()` already includes assumed and pending claims.
2. Keep only **candidate** devices: those that pass the DeviceClass selectors and the request's own selectors, evaluated with the upstream CEL library (`k8s.io/dynamic-resource-allocation/cel`), and that are not unavailable. This keeps NICs (which also publish `pcieRoot`) or MIG devices from making a GPU domain look bigger.
3. Find the tightest level where some domain holds the whole request (`n` devices).
4. Put first the fitting domain with the fewest free candidates (best fit: a partly used domain beats an empty one). Break ties by attribute value.
5. List the other domains after it, also by fewest free candidates. Candidates without the attribute go last.

If no domain holds `n`, the request has no preference.

Example, with GPU 0 and GPU 6 in use:

```
numaNode 0:  root A [gpu0 USED, gpu1]   root B [gpu2, gpu3]
numaNode 1:  root C [gpu4, gpu5]        root D [gpu6 USED, gpu7]
```

| Request | Level | First choice |
|---|---|---|
| 1 GPU | pcieRoot | root A (tie with D, broken by attribute value; keeps B and C whole) |
| 2 GPUs | pcieRoot | root B (tie with C) |
| 3 GPUs | numaNode | numaNode 0 (tie with 1) |
| 4 GPUs | none | no preference |

Scope:

| Request | Handled |
|---|---|
| `exactly` with `allocationMode: ExactCount` | Yes, `n` = `count` |
| Extended resource served by DRA | Yes. Upstream builds one request per container (`container-<i>-request-<j>`, `extendeddynamicresources.go`), so each container is a separate request with its own `n`. |
| `firstAvailable`, `allocationMode: All` | Neutral |
| Devices with `consumesCounters` (partitionable GPUs) | Neutral. Counting free capacity needs the allocator's counter math; a follow-up. |
| Claims that are already allocated (for example shared claims) | Skipped, as in the allocator |

Neutral means the same score on every Node and the default device order, so the feature never makes a placement worse than today.

### Pods With Several Requests

Ranking runs **per request**, with each request's own count and candidates. The requests of one Pod are planned **in the order the allocator processes them**: claims in order, and requests in claim order. Each new request scans the devices from the start and skips devices already taken by earlier requests (`allocateOne` in the allocator).

For each ranked request, in that order:

1. Call `rankDomains` with the allocated devices **plus the devices planned for earlier requests** marked unavailable.
2. Plan the request on its best domain: the first `n` candidates of that domain.

Each request sees what the earlier ones took, so the second request also lands on its own best domain.

| Case | Result |
|---|---|
| GPU + NIC in one Pod (`gpus` count 2, `nic` count 1) | Each request is ranked on its own candidates. GPUs never count NICs, and NICs never count GPUs. |
| Two containers with `nvidia.com/gpu: 2` each, on the example Node | Two requests of 2, not one of 4. Request 1 goes to root B; request 2 then sees B as taken and goes to root C. Each container gets one whole root, the best possible on this Node. |

### Node Scoring

A small score plugin is registered inside `predicates` with the existing `addScorePlugin` helper, next to the DRA plugin's own scorer, and runs in predicates' `BatchNodeOrderFn` with the same weight handling as the other score plugins. It only scores Nodes that passed the predicates.

For one request with count `n`, whose best domain has `f` free candidates before placement (`n ≤ f`):

| Best domain at | Request score |
|---|---|
| `pcieRoot` | `50 + 50 × n / f` (50 to 100) |
| `numaNode` | `50 × n / f` (0 to 50) |
| No fitting domain | `0` |

- A tighter level always wins: any `pcieRoot` fit scores above any `numaNode` fit.
- At the same level, a fuller domain after placement wins: `n / f` is 1 when the request uses every free candidate in the domain.
- Pod score = count-weighted average of its ranked requests' scores, `Σ (nᵢ × scoreᵢ) / Σ nᵢ`, rounded to an integer between 0 and 100.
- A Pod with no ranked request scores 0 on every Node (neutral).
- The final score is multiplied by `dynamicresources.topologyWeight`.

Examples:

| Node | Domains | Pod | Score |
|---|---|---|---|
| C | `root-a` 2 free, `root-b` 2 free, both on NUMA node 0 | 4 GPUs | numaNode, 4/4 → 50 |
| D | `root-a` 4 free, `root-b` 0 free | 4 GPUs | pcieRoot, 4/4 → **100** |
| C | as above | 2 GPUs | pcieRoot, 2/2 → **100** |
| D | as above | 2 GPUs | pcieRoot, 2/4 → 75 (keeps D's root whole for a bigger Pod) |
| Example Node | from Ranking Domains | 1 GPU | pcieRoot, root A 1/1 → 100 |
| Example Node | from Ranking Domains | 3 GPUs | numaNode, 3/3 → 50 |
| Example Node | from Ranking Domains | 4 GPUs | no fit → 0 |
| Example Node | from Ranking Domains | 2 containers × 2 GPUs | B 2/2 → 100, C 2/2 → 100; Pod → 100 |

This complements binpack DRA (#6134), which scores device counts per Node: binpack sees Nodes C and D as equal, because both have 4 free GPUs.

### Device Ordering

The allocator is not changed. All three upstream allocator variants (stable, incubating, experimental) walk `slice.Spec.Devices` in order and take the first full solution.

The DRA plugin gets the slices in PreFilter by calling `ResourceSlices().ListWithDeviceTaintRules()` on its `SharedDRAManager` ([`dynamicresources.go#L820`](https://github.com/kubernetes/kubernetes/blob/v1.37.2/pkg/scheduler/framework/plugins/dynamicresources/dynamicresources.go#L820); interface in [`listers.go#L122-L130`](https://github.com/kubernetes/kubernetes/blob/v1.37.2/staging/src/k8s.io/kube-scheduler/framework/listers.go#L122-L130)), and builds the allocator from them. A thin wrapper around `SharedDRAManager` overrides only `ResourceSlices()`: its `ListWithDeviceTaintRules()` returns copies of the slices with the current Pod's candidates reordered by the plan above. All other methods pass through. CEL selectors, counters, taints and constraints are still checked upstream.

Where it is installed: predicates builds its framework handle with `k8s.WithSharedDRAManager(ssn.SharedDRAManager())` in `OnSessionOpen`. The DRA plugin is created once per informer factory and keeps the first handle's `SharedDRAManager`, so the wrapper is created once next to the plugin, and predicates gives it the current session at each session open.

Facts this relies on:

| Fact | Where |
|---|---|
| The DRA plugin lists slices once per Pod in PreFilter and builds the allocator there | `dynamicresources.go` (`PreFilter`, L820-L825) |
| The allocator handles claims and requests in order, and each request scans devices from the start | `allocator_incubating.go` (`allocateOne`) |
| Volcano runs PreFilter one task at a time | `predicates.go` (`PrePredicateFn`); actions call it in plain loops |
| The DRA plugin is created once per informer factory and keeps the first `SharedDRAManager` | `predicates.go`, `dynamicresources.go` (`New`) |
| Incubating is the default allocator in 1.37 and sorts pools by ID and slices by name | `structured/allocator.go`, `pools_incubating.go` |

Rules:

- **Stable, in-place reorder.** Inside a slice, only the current Pod's candidates move, and only among the positions candidates already hold. The planned devices come first, request by request, then the remaining candidates by domain rank, then candidates without the attribute in their original order. Every other device (for example a NIC in a GPU slice, when no NIC is requested) keeps its exact index, so the allocator's choice for other requests doesn't change.
- **Sort only inside a slice.** Slice and pool order belong to upstream. This is fully effective when a driver publishes a Node's devices in one slice, which is the default for the major GPU drivers.
- **Current Pod.** Predicates gives the current task to the wrapper right before the DRA PreFilter and clears it right after, so the order knows the requests. This is safe because PreFilter runs one task at a time. With no current task, the wrapper returns the slices unchanged.
- **Session cache only.** Domain grouping and candidate sets are cached for one session (see [Cost](#cost)); nothing is kept across sessions.
- **No mutation.** Each copy gets a new `Devices` list; informer objects are never changed.

### Hard Rules

A user who needs a guarantee adds a standard constraint to the claim:

```yaml
spec:
  devices:
    requests:
    - name: gpus
      exactly: {deviceClassName: gpu.nvidia.com, count: 4}
    constraints:
    - requests: ["gpus"]
      matchAttribute: resource.kubernetes.io/pcieRoot
```

The upstream allocator enforces it and backtracks to the first domain, in our order, that holds all devices, so the chosen domain is the best fit. No new Volcano code is needed. Limits: it covers one claim only, one attribute level only, and is not available for scheduler-created extended resource claims.

### Configuration

Off by default. Two keys on `predicates`, following the existing `dynamicresources.*` and `volumebinding.*` keys (for example `dynamicresources.filterTimeoutSeconds`, `volumebinding.weight`):

```yaml
- name: predicates
  arguments:
    predicate.DynamicResourceAllocationEnable: true
    dynamicresources.topologyAwareEnable: true # default: false
    dynamicresources.topologyWeight: 1         # default: 1
    dynamicresources.hyperNodeWeight: 1        # default: 1
```

`dynamicresources.topologyAwareEnable` turns on the Node score plugin, the device ordering, and the DRA HyperNode fit check and score. `dynamicresources.topologyWeight` is the weight of the Node score. `dynamicresources.hyperNodeWeight` is the weight of the HyperNode score (see [HyperNode](#hypernode)); like other HyperNode scores, it follows the plugin's `enabledHyperNodeOrder` switch, which is on by default.

### Cost

Rough estimate for 1,000 Nodes with 16 devices each and a gang of 300 Pods. It assumes about 1 µs per CEL selector check, which the benchmark in PR 1 must confirm.

| Approach | Work per Pod | Gang of 300 |
|---|---|---|
| No cache: check CEL on every device for scoring and again for ordering | 2 × 16,000 CEL checks, about 30 ms | about 10 s CPU |
| Session cache: group domains and find candidates once per session per (Node, DeviceClass, request selectors); per Pod only remove allocated and planned devices | about 16,000 set lookups and small sorts, about 1–2 ms | about 0.3–0.6 s CPU, plus about 16 ms once per request shape |

The design uses the session cache. Pods of one gang usually share the same claim template, so CEL runs once per Node per session for the whole gang. Scoring already only runs on Nodes that passed the predicates.

### Preemption

DRA preemption is proposed in #6118 (open). It keeps its own DRA snapshot per session and answers fit questions by running the upstream allocator with a "future" state: allocated devices, minus releasing ones, minus the candidate victims' devices, plus devices reserved by pipelined preemptors.

| Question | Answer |
|---|---|
| Does `rankDomains` count victims' devices as free? | Not today. It reads `ListAllAllocatedDevices()`, so victims' devices count as used. |
| Effect on preemption | The preempt action scores Nodes before evicting victims (`preempt.go`, `PrioritizeNodes`), so topology scoring is mostly neutral there. It never blocks preemption, because scoring doesn't filter. |
| When does best fit apply to a preemptor? | When it is really allocated, in a later cycle after the victims are gone. That is a normal allocate path, with scoring and ordering. |
| After #6118 merges | `rankDomains` takes the unavailable devices as an input, so predicates can pass #6118's snapshot state instead. Victims' devices then count as free during preemption, and pipelined reservations count as used. |

### HyperNode

How allocate picks a HyperNode for a gang today:

| Step | Code | What happens |
|---|---|---|
| 1. Gradients | `HyperNodeGradientForJobFn` / `HyperNodeGradientForSubJobFn` | Candidate HyperNodes, grouped by tier, smallest first |
| 2. Pre-filter | `FilterGradientsByMinResource` (`allocate.go`) | Drops HyperNodes whose summed `Idle` and `FutureIdle` can't hold `minResource` |
| 3. Dry run | `allocateResourcesForTasks`, then `Discard` | Places every task with all predicates, including the DRA Filter; keeps the HyperNode only if the (sub)job becomes ready |
| 4. Score | `HyperNodeOrderMapFn` (`AddHyperNodeOrderFn` hooks) | Scores the HyperNodes whose dry run worked and picks the best |

DRA devices are missing from steps 2 and 4. A HyperNode without enough free DRA devices is still rejected in step 3, so the placement is correct, but the gang is dry-run on it for nothing, and the fit error says `minResource` instead of naming DRA. Among HyperNodes that fit, DRA devices play no part in the choice.

#### Generic HyperNode Fit Check

`FilterGradientsByMinResource` takes only `minResource *api.Resource` (`PodGroup.spec.minResources`: CPU, memory and scalar resources). DRA requests don't fit that shape, and adding them there would put DRA code (`SharedDRAManager`, DeviceClasses, CEL) into `allocate.go`.

Instead, the check becomes a plugin hook, like the other session hooks:

```go
// HyperNodeFitFn reports whether a HyperNode can hold the (sub)job, and why not.
type HyperNodeFitFn func(subJob *api.SubJobInfo, hyperNode string) (fit bool, reason string)

ssn.AddHyperNodeFitFn(name, fn)
```

| Part | Where | What |
|---|---|---|
| Generic filter | `allocate.go` | Replaces `FilterGradientsByMinResource`: calls every registered fit function and drops a HyperNode if any says no. Keeps the per-tier stats; the reason names the plugin. |
| CPU / memory / scalar check | The current `minResource` logic, moved into a fit function | Same behavior as today |
| DRA check | `predicates` | **Need:** devices per DeviceClass from `task.DRAResreq`, summed like `JobInfo.GetMinDRAResources()` (already used by the capacity plugin), with a subJob variant. **Have:** free candidate devices of that DeviceClass on the HyperNode's Nodes, using the same candidate counting and session cache as `rankDomains`. |

#### DRA HyperNode Score

`network-topology-aware` already scores HyperNodes through `AddHyperNodeOrderFn`, with binpack on the tasks' `Resreq` (weighted CPU, memory and scalar resources). DRA devices are not in `Resreq`, so binpack never sees them.

`predicates` registers its own `AddHyperNodeOrderFn`:

- For each DeviceClass the subJob requests: `requested / free candidates` in that HyperNode (binpack: 1.0 is an exact fit).
- Average across DeviceClasses, scale to 0–100, and multiply by `dynamicresources.hyperNodeWeight`.
- Volcano sums HyperNode scores across plugins (`PrioritizeHyperNodes`), so it adds to the existing binpack score.

| HyperNode | CPU after placement | Free GPUs | Gang needs 16 GPUs | Score |
|---|---|---|---|---|
| rack-1 | 60% used | 16 | 16 / 16 | **100** |
| rack-2 | 60% used | 64 | 16 / 64 | 25 (keeps the big rack free for a big gang) |

Today both racks score the same.

#### Fabric Tier

A device fabric (for example a multi-Node NVLink domain) becomes a HyperNode tier built by the label discoverer from Node labels such as `nvidia.com/gpu.clique`, which the NVIDIA DRA driver sets. Jobs use the existing `networkTopology` to stay inside it. No custom fabric annotation is needed.

Open points: Pods that request an extended resource served by DRA (`nvidia.com/gpu: N`) are not in `task.DRAResreq`, which only reads `pod.spec.resourceClaims`; that is tracked in #6193 (#6368). The label discoverer configuration for the fabric tier is also open.

## Implementation Plan

| PR | Scope | Depends on |
|---|---|---|
| 1 | Intra-node topology in predicates: `rankDomains`, multi-request planning, score plugin, device-order wrapper, session cache, configuration keys, unit tests (including a guard test that fails if the allocator stops following device order) and a benchmark | — |
| 2 | Kind e2e with `drautils.NewDriver` and a user guide | 1 |
| 3 | HyperNode: generic fit hook (`AddHyperNodeFitFn`) replacing `FilterGradientsByMinResource`, the DRA fit check and the DRA HyperNode score in predicates, with unit tests and e2e | Can start after this design is agreed |
| 4 | Fabric tier from Node labels (label discoverer config and docs) | 3 |

PR 1 starts with a prototype test: fake ResourceSlices plus the real upstream allocator, with and without our order, to show the chosen devices change as expected.

#6365 will be closed once PR 1 is open; its API is no longer needed.

## Test Plan

**Unit tests:** `rankDomains` (levels, best fit, ties, devices without the attribute, multiple slices, only candidate devices counted, neutral cases), multi-request planning (GPU + NIC, several containers with extended resources), scoring (the formula and the examples above), the wrapper (copy only, non-candidate devices keep their index, request cleared after PreFilter), the session cache, and the allocator guard test.

**Benchmark:** 1,000 Nodes × 16 devices and a gang of 300 Pods, with and without the session cache.

**Kind e2e** (following `test/e2e/dra/dra_quota_test.go`). Fake devices carry topology attributes, and each case checks `ResourceClaim.status.allocation.devices.results`:

| Case | Expect |
|---|---|
| Node 1 has 2 of 4 GPUs used in `root-a`; Node 2 is empty; Pod asks for 2 | Node 1, both GPUs from `root-a` |
| One Node: `root-a` has 1 free, `root-b` has 3 free; Pod asks for 2 | Both from `root-b` |
| Claim with `matchAttribute`, best-fit domain exists | GPUs from the best-fit domain |
| A NIC shares `pcieRoot` with the GPUs | Only GPUs are counted; the NIC choice is the same as without the feature |
| Extended resource Pod with a DeviceClass mapping | Same behavior as a claim-based Pod |
| Two containers with `nvidia.com/gpu: 2` each | Each container's GPUs in one root |
| Feature disabled, or Pod without DRA claims | Same result as today |

**HyperNode unit tests:** the generic filter gives the same result as `FilterGradientsByMinResource` when only the `minResource` fit function is registered; the DRA fit check drops a HyperNode without enough free candidates and names DRA in the reason; the DRA score prefers the tighter HyperNode.

**HyperNode e2e:** a gang whose DRA devices don't fit the smallest HyperNode goes to a larger one, without a dry run on the smaller one; between two HyperNodes that both fit, the gang goes to the one with fewer free devices; a gang with `networkTopology` stays inside a tier built from a fabric label.

**Before/after evaluation:** run the same mix of DRA workloads (1-, 2- and 4-GPU Pods and a few gangs, arriving and finishing over time) with the feature off and on, on real GPU Nodes if available, otherwise on Kind with fake devices that carry `pcieRoot` and `numaNode`. Compare:

| Metric | Expect with the feature on |
|---|---|
| Pods whose GPUs are split across PCIe roots | Fewer |
| Whole free PCIe roots and HyperNodes left over time | More |
| Large Pods and gangs that wait for lack of a whole domain | Fewer |
| Scheduling latency per Pod and per gang | Close to today (within the [Cost](#cost) estimate) |

## Risks

| Risk | Mitigation |
|---|---|
| Device order is upstream behavior, not an API promise | Guard test; recheck on each Kubernetes bump |
| Drivers with one slice per GPU (NVIDIA DynamicMIG, HAMi split mode) can't be steered to the best GPU | Node scoring still works. Document the limit; raise an allocator preference hook with WG Device Management. |
| Partitionable devices list one GPU many times | Neutral in this design; counter-based counting is a follow-up |
| GPU + NIC pairing (GPUDirect) is where PCIe topology matters most, but each request is ranked on its own | Users can use `matchAttribute` across both requests today; pairing in scoring is a follow-up |
| Scoring and ordering add CPU work to every DRA Pod | Session cache, and a benchmark in PR 1 |
| Victims' devices count as used during preemption | Scoring never blocks preemption; use #6118's snapshot once it merges |
| The generic HyperNode fit hook changes `allocate.go`, which the network-topology-aware work also changes | The `minResource` fit function keeps today's behavior, with a unit test that compares both; coordinate with the owners of that code |

## Alternatives Considered

| Alternative | Why not |
|---|---|
| A per-workload `deviceTopology` field on Job and PodGroup (#6365) | Repeats what the claim says, and per-workload opt-in weakens best fit for everyone else (see [Why No API Field](#why-no-api-field)). |
| Device plugin with Node topology annotations (#5965, #6365) | Kubelet's `Allocate` doesn't carry Pod information, so scheduler-chosen device IDs aren't honored without vendor-specific coordination, and vendors report topology in incompatible formats. Deferred until a standard annotation format exists. |
| A separate `device-topology-aware` plugin | The device-order wrapper must sit where predicates creates the DRA plugin anyway, and predicates already runs weighted score plugins. One place and one switch is simpler. |
| Our own Filter for hard rules | Duplicates `matchAttribute`, which is standard and enforced upstream. |
| Per-driver attribute configuration | `pcieRoot` and `numaNode` are standard for all drivers, and their order is fixed by hardware. |
| Adding DRA counts directly to `FilterGradientsByMinResource` | Puts DRA code into `allocate.go` and hard-codes a second resource type; a plugin hook keeps each check in its plugin |
| Ranking a Pod's requests as one combined request | Two containers with 2 GPUs each would be ranked as 4, find no fitting domain on the example Node, and both end up split. |

## Open Questions

1. Is using only the standard `pcieRoot` and `numaNode` attributes enough for the first version?
2. Should GPU + NIC pairing be in scope for v1.17?
3. Is `networkTopology` enough for fabric placement?
4. Is a new `AddHyperNodeFitFn` session hook acceptable, or should the DRA fit check reuse an existing hook?

## References

- Issue #5751, roadmap #6166
- Binpack DRA #6134 (#5713), DRA preemption #6118, DRAExtendedResource #6193
- KEP-4381 (DRA structured parameters), KEP-4815 (partitionable devices), KEP-5004 (DRA extended resources), KEP-5732 (topology-aware workload scheduling)
