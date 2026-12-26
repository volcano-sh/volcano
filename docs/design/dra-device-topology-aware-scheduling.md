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
| Gang placement that counts DRA devices | — | — | **HyperNode filtering and scoring** |

One more gap: Pods that request an extended resource served by DRA (for example `nvidia.com/gpu: 2`, KEP-5004) get a claim created by the scheduler with only a DeviceClass and a count, and no constraints (`extendeddynamicresources.go`). Those users get no topology at all today.

## Goals

- Score Nodes by how well a Pod's DRA requests fit topology domains.
- Steer the upstream allocator to the best-fit domain without changing its logic.
- Apply to every DRA Pod once enabled, with no per-workload API.
- Work for any DRA driver: the Kubernetes standard attributes by default, and an ordered attribute list per driver in the scheduler configuration, with no per-vendor code.
- Make HyperNode filtering and scoring count DRA devices through the existing plugin hooks, with no change to `allocate.go`, and support a device "fabric" tier.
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
| The devices already carry their topology | The DRA driver publishes topology attributes on each device in the ResourceSlice. A driver that publishes none gets today's behavior. |

There is no per-workload opt-out. This is acceptable because the feature is only a preference: it never blocks a Pod, it is neutral when no topology attribute is published, and users who need a guarantee keep using `matchAttribute` (see [Hard Rules](#hard-rules)).

### Topology Domains

A domain is a set of devices on one Node that share the same value of a topology attribute. Each driver has an ordered list of topology attributes, tightest first. The order is the priority for both ranking and scoring: try the first attribute, and fall back to the next only if none of its domains can hold the whole request.

The default list, for every driver that is not configured, uses the two Kubernetes standard attributes defined in `k8s.io/dynamic-resource-allocation/deviceattribute`:

| Order | Attribute | Domain |
|---|---|---|
| 1 | `resource.kubernetes.io/pcieRoot` | Devices under the same PCIe root complex |
| 2 | `resource.kubernetes.io/numaNode` | Devices on the same NUMA node |

A PCIe root always sits inside one NUMA node, so the default order is fixed.

Major GPU drivers (NVIDIA, AMD, Intel) publish `pcieRoot`, and most also publish `numaNode`. Other accelerators, such as Ascend NPUs and TPUs, don't publish a topology attribute in their ResourceSlices yet; when they do, it may be a vendor attribute (for example an HCCS group) rather than a PCIe root or a NUMA node. An admin adds it in the scheduler configuration, with no Volcano code change (`hccsGroup` is only an illustration):

```yaml
dynamicresources.topologyAttributes:
  gpu.nvidia.com:
  - resource.kubernetes.io/pcieRoot
  - resource.kubernetes.io/numaNode
  npu.huawei.com:
  - npu.huawei.com/hccsGroup
```

Rules:

- The key is the driver name. Attribute names are fully qualified. In a ResourceSlice, a driver may write an attribute of its own domain without the prefix (`hccsGroup` for `npu.huawei.com/hccsGroup`); both forms match, as in CEL.
- A device without the attribute is **not** in any domain at that level. It is never preferred and always goes after the domain devices, in its original order.
- An integer or string list value (alpha `DRAListTypeAttributes` gate) uses its first entry, which for `numaNode` is the device's own NUMA node.
- Domain values compare as numbers when both are integers (NUMA node 2 before 10), otherwise as strings.
- An invalid entry (empty list, unqualified name) is logged at startup, and that driver uses the default list.
- If one request's candidates come from drivers with different lists, the request is neutral.

### Intra-Node Flow

Two points up front:

- **The upstream Filter is the only one that decides.** Our candidate check is a prediction, made in PreFilter, used only to choose the device order. CEL selectors, counters, taints and constraints are still checked by upstream.
- **Ordering steers the result but does not guarantee it.** If upstream rejects a planned device, it takes the next device in our order, and the Pod still schedules, possibly outside the best domain.

The flow for one Pod:

```mermaid
sequenceDiagram
    participant A as allocate action
    participant P as predicates plugin
    participant W as device-order wrapper (new)
    participant D as upstream DRA plugin
    participant S as topology score (new)

    A->>P: PrePredicateFn(task)
    P->>W: set current task
    P->>D: PreFilter
    D->>W: ListWithDeviceTaintRules()
    Note over W: predict candidates, rank domains,<br/>plan devices for each request
    W-->>D: slice copies, planned devices first
    Note over D: build the allocator
    P->>W: clear current task

    A->>P: PredicateFn(task, node), for each node
    P->>D: Filter
    Note over D: allocator walks devices in order,<br/>takes the first full solution, caches it

    A->>P: BatchNodeOrderFn(task, nodes)
    P->>S: Score nodes that passed Filter

    A->>P: Allocate event
    P->>D: Reserve, uses the cached Filter result
    A->>P: Bind
    P->>D: PreBind, writes the claim status
```

#### Step 1: PreFilter, Plan and Reorder

**Where it hooks in.** The DRA plugin gets the slices in PreFilter by calling `ResourceSlices().ListWithDeviceTaintRules()` on its `SharedDRAManager` ([`dynamicresources.go#L820`](https://github.com/kubernetes/kubernetes/blob/v1.37.2/pkg/scheduler/framework/plugins/dynamicresources/dynamicresources.go#L820); interface in [`listers.go#L122-L130`](https://github.com/kubernetes/kubernetes/blob/v1.37.2/staging/src/k8s.io/kube-scheduler/framework/listers.go#L122-L130)), and builds the allocator from them. A thin wrapper around `SharedDRAManager` overrides only `ResourceSlices()`; all other methods pass through. Predicates builds its framework handle with `k8s.WithSharedDRAManager(ssn.SharedDRAManager())` in `OnSessionOpen`. The DRA plugin is created once per informer factory and keeps the first handle's `SharedDRAManager`, so the wrapper is created once next to the plugin, and predicates gives it the current session at each session open.

Predicates gives the current task to the wrapper right before the DRA PreFilter and clears it right after. With no current task, the wrapper returns the slices unchanged.

**1a. Candidates.** For each ranked request and each Node, the candidates are the devices that pass the DeviceClass selectors and the request's own selectors, evaluated with the upstream CEL library (`k8s.io/dynamic-resource-allocation/cel`), and whose taints the request tolerates. This keeps NICs (which also publish `pcieRoot`) or MIG devices from making a GPU domain look bigger. Devices that are allocated, assumed or pending (`ListAllAllocatedDevices()`, which already includes assumed and pending claims) or planned for an earlier request of the same Pod are unavailable.

Scope:

| Request | Handled |
|---|---|
| `exactly` with `allocationMode: ExactCount` | Yes, `n` = `count` |
| Extended resource served by DRA | Yes. Upstream builds one request per container (`container-<i>-request-<j>`, `extendeddynamicresources.go`), so each container is a separate request with its own `n`. |
| `firstAvailable`, `allocationMode: All`, `adminAccess` | Neutral |
| Devices with `consumesCounters` (partitionable GPUs), shareable devices, devices with binding conditions | Neutral. Counting their free capacity needs the allocator's own logic; a follow-up. |
| Claims that are already allocated (for example shared claims) | Skipped, as in the allocator |
| Network-attached slices (`allNodes`, `nodeSelector`) | Never ranked or reordered; their devices have no Node-local topology |

Neutral means the same score on every Node and the default device order, so the feature never makes a placement worse than today.

**1b. Ranking domains.** One pure function, used by both ordering and scoring, works on one Node and one request:

`rankDomains(candidates, unavailable devices, n, attribute list) -> best domain, level, devices in order`

1. Find the tightest level where some domain holds `n` free candidates.
2. Put first the fitting domain with the fewest free candidates (best fit: a partly used domain beats an empty one). Break ties by attribute value.
3. List the other domains after it, also by fewest free candidates. Candidates without the attribute go last, in their original order.

If no domain holds `n`, the request has no preference.

Example with the default list, GPU 0 and GPU 6 in use:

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

**1c. Several requests in one Pod.** Ranking runs **per request**, with each request's own count and candidates. The requests of one Pod are planned **in the order the allocator processes them**: claims in order, and requests in claim order. Each new request scans the devices from the start and skips devices already taken by earlier requests (`allocateOne` in the allocator). For each ranked request, in that order:

1. Call `rankDomains` with the unavailable devices **plus the devices planned for earlier requests**.
2. Plan the request on its best domain: the first `n` candidates of that domain.

| Case | Result |
|---|---|
| GPU + NIC in one Pod (`gpus` count 2, `nic` count 1) | Each request is ranked on its own candidates. GPUs never count NICs, and NICs never count GPUs. |
| Two containers with `nvidia.com/gpu: 2` each, on the example Node | Two requests of 2, not one of 4. Request 1 goes to root B; request 2 then sees B as taken and goes to root C. Each container gets one whole root, the best possible on this Node. |

**1d. Reorder the slices.** The wrapper's `ListWithDeviceTaintRules()` returns the slices with the current Pod's candidates reordered by the plan:

- **Stable, in-place reorder.** Inside a slice, only the current Pod's candidates move, and only among the positions candidates already hold. The planned devices come first, request by request, then the remaining candidates by domain rank, then candidates without the attribute in their original order. Every other device (for example a NIC in a GPU slice, when no NIC is requested) keeps its exact index, so the allocator's choice for other requests doesn't change.
- **Sort only inside a slice.** Slice and pool order belong to upstream. This is fully effective when a driver publishes a Node's devices in one slice, which is the default for the major GPU drivers.
- **No mutation.** A reordered slice is a copy with a new `Devices` list; informer objects are never changed. A slice whose order doesn't change is returned as is.

Facts this relies on:

| Fact | Where |
|---|---|
| The DRA plugin lists slices once per Pod in PreFilter and builds the allocator there | `dynamicresources.go` (`PreFilter`, L820-L825) |
| All three allocator variants (stable, incubating, experimental) walk `slice.Spec.Devices` in order and take the first full solution | `structured/internal/*/allocator_*.go` (`allocateOne`) |
| The allocator handles claims and requests in order, and each request scans devices from the start | `allocator_incubating.go` (`allocateOne`) |
| Volcano runs PreFilter one task at a time | `predicates.go` (`PrePredicateFn`); actions call it in plain loops |
| The DRA plugin is created once per informer factory and keeps the first `SharedDRAManager` | `predicates.go`, `dynamicresources.go` (`New`) |
| Incubating sorts pools by ID and slices by name | `pools_incubating.go` |

#### Step 2: Filter, Upstream Picks the Devices

Nothing is added here. For each Node, the upstream allocator walks the devices in our order, checks all selectors, counters, taints and constraints, and takes the first full solution. Reserve and PreBind use that result unchanged.

#### Step 3: Score, Rank the Nodes

A small score plugin is registered inside `predicates` with the existing `addScorePlugin` helper, next to the DRA plugin's own scorer, and runs in predicates' `BatchNodeOrderFn` with the same weight handling as the other score plugins. It only scores Nodes that passed Filter, and reads the ranking already computed in step 1.

For one request with count `n`, whose best domain has `f` free candidates before placement (`n ≤ f`), each level of the driver's list gets an equal band of the 0–100 range, tighter levels higher. With the default list:

| Best domain at | Request score |
|---|---|
| `pcieRoot` | `50 + 50 × n / f` (50 to 100) |
| `numaNode` | `50 × n / f` (0 to 50) |
| No fitting domain | `0` |

A list with one attribute scores `100 × n / f`.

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
| Example Node | from step 1b | 1 GPU | pcieRoot, root A 1/1 → 100 |
| Example Node | from step 1b | 3 GPUs | numaNode, 3/3 → 50 |
| Example Node | from step 1b | 4 GPUs | no fit → 0 |
| Example Node | from step 1b | 2 containers × 2 GPUs | B 2/2 → 100, C 2/2 → 100; Pod → 100 |

This complements binpack DRA (#6134), which scores device counts per Node: binpack sees Nodes C and D as equal, because both have 4 free GPUs.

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

Off by default. Keys on `predicates`, following the existing `dynamicresources.*` and `volumebinding.*` keys (for example `dynamicresources.filterTimeoutSeconds`, `volumebinding.weight`). DRA itself must be enabled (the `DynamicResourceAllocation` feature gate, on by default).

```yaml
- name: predicates
  arguments:
    dynamicresources.topologyAwareEnable: true # default: false
    dynamicresources.topologyWeight: 1         # default: 1
    dynamicresources.hyperNodeWeight: 1        # default: 1
    dynamicresources.topologyAttributes:       # default: pcieRoot, numaNode for every driver
      npu.huawei.com:
      - npu.huawei.com/hccsGroup
```

| Key | Effect |
|---|---|
| `dynamicresources.topologyAwareEnable` | Turns on the Node score, the device ordering, and the DRA HyperNode filter and score |
| `dynamicresources.topologyWeight` | Weight of the Node score |
| `dynamicresources.hyperNodeWeight` | Weight of the HyperNode score (see [HyperNode](#hypernode)) |
| `dynamicresources.topologyAttributes` | Ordered topology attributes per driver (see [Topology Domains](#topology-domains)) |

The HyperNode filter and score follow the plugin's existing `enabledHyperNodeGradient` and `enabledHyperNodeOrder` switches, which are on by default.

### Cost

PreFilter runs before any Node is filtered, so the reorder covers **every Node, for every Pod**, while upstream only does per-device work in Filter, on the Nodes it evaluates:

- **Without HyperNode:** in a 10,000-Node cluster, each Pod would reorder 10,000 Nodes, even if only some of them are evaluated.
- **With HyperNode:** the dry run repeats PreFilter for each task on each candidate HyperNode.

The reorder stays in PreFilter because it is a single interception point that is easy to remove if upstream adds device scoring later. The cost is kept small with a layered cache, where each layer is built from the one above it and is kept as long as its inputs don't change:

| Layer | Content | Depends on | Lifetime |
|---|---|---|---|
| 1. Candidates | Devices of a request shape on a Node that pass the CEL selectors, with their domain values | ResourceSlices, DeviceClass, request selectors, the driver's attribute list | **Across sessions.** The key includes the `resourceVersion` of the Node's slices and of the DeviceClass, so it can't go stale. |
| 2. Domains | Free candidates per domain, per level | Layer 1, the Node's allocated devices, and device taints against the request's tolerations | **Across sessions.** The key adds a fingerprint of the Node's allocated devices and device taints, so only Nodes whose allocation or taints changed are rebuilt. |
| 3. Order | The Pod's plan and the reordered slice copies | Layer 2 of the Node and the Pod's requests (shapes and counts, in order) | **One session**, shared by every Pod with the same requests |

- A request shape is the DeviceClass, the selectors and the tolerations. Requests of the same shape share layers 1 and 2, whatever their device count.
- Taints are checked in layer 2, not layer 1, because a DeviceTaintRule changes the taints in the listed slices without changing the slice's `resourceVersion`.
- **Which Nodes changed.** Between sessions, the fingerprint of each Node's allocated devices and device taints is compared. Inside a session, predicates' existing `AllocateFunc` and `DeallocateFunc` event handlers mark the Node dirty, so layer 2 and layer 3 are rebuilt only for that Node. This also covers the HyperNode dry run: `Discard` sends deallocate events, so only the Nodes the dry run touched are rebuilt.
- **No copy when nothing moves.** If a Node's original order already puts the planned devices first, its slices are returned as is.
- **Shared copies.** A slice copy is read-only (the allocator never changes its input), so the Pods of a gang with the same requests reuse the same copy until that Node changes.
- Entries not used in a session are dropped at the end of it, so the cache never grows past the current cluster.

Rough cost for 1,000 Nodes with 16 devices each and a gang of 300 Pods from one claim template, assuming about 1 µs per CEL check (the benchmark must confirm):

| Work | When it runs | Cost |
|---|---|---|
| CEL (layer 1) | Once per Node per slice or DeviceClass change | About 16 ms once, then nothing |
| Domains (layer 2) | Only Nodes whose allocation changed | About one Node per placed Pod |
| Plan and copies (layer 3) | Once per Node state and Pod requests | Shared by the gang; rebuilt only on the Node that changed |
| Assembling the slice list | Every Pod | One cache lookup per Node, well under 1 ms |

Without the cache, every Pod would run about 16,000 CEL checks for ordering and again for scoring: about 30 ms per Pod and 10 s of CPU for the gang.

### Preemption

DRA preemption is proposed in #6118 (open). It keeps its own DRA snapshot per session and answers fit questions by running the upstream allocator with a "future" state: allocated devices, minus releasing ones, minus the candidate victims' devices, plus devices reserved by pipelined preemptors.

| Question | Answer |
|---|---|
| Does `rankDomains` count victims' devices as free? | Not today. It reads `ListAllAllocatedDevices()`, so victims' devices count as used. |
| Effect on preemption | The preempt action scores Nodes before evicting victims (`preempt.go`, `PrioritizeNodes`), so topology scoring is mostly neutral there. It never blocks preemption, because scoring doesn't filter. |
| When does best fit apply to a preemptor? | When it is really allocated, in a later cycle after the victims are gone. That is a normal allocate path, with scoring and ordering. |
| After #6118 merges | `rankDomains` takes the unavailable devices as an input, so predicates can pass #6118's snapshot state instead. Victims' devices then count as free during preemption, and pipelined reservations count as used. |

### HyperNode

How allocate picks a HyperNode, at the Job level (`allocateForJob`) and again for each SubJob (`allocateForSubJob`):

| Step | Code | What happens |
|---|---|---|
| 1. Gradients | `HyperNodeGradientForJobFn` / `HyperNodeGradientForSubJobFn` | Candidate HyperNodes, grouped by tier, smallest first. The results of all plugins are intersected (`session_plugins.go`, `resolveHyperNodeGradients`). |
| 2. Pre-filter | `FilterGradientsByMinResource` (`allocate.go`) | Drops HyperNodes whose summed `Idle` and `FutureIdle` can't hold `minResource` |
| 3. Dry run | `allocateResourcesForTasks`, then `Discard` | Places every task with all predicates, including the DRA Filter; keeps the HyperNode only if the (sub)job becomes ready |
| 4. Score | `HyperNodeOrderMapFn` (`AddHyperNodeOrderFn` hooks) | Scores the HyperNodes whose dry run worked and picks the best |

DRA devices are missing from steps 1, 2 and 4. A HyperNode without enough free DRA devices is still rejected in step 3, so the placement is correct, but the gang is dry-run on it for nothing, and the fit error doesn't name DRA. Among HyperNodes that fit, DRA devices play no part in the choice.

#### DRA HyperNode Filter

`predicates` registers the existing gradient hooks, `AddHyperNodeGradientForJobFn` and `AddHyperNodeGradientForSubJobFn`, as `group-topology-affinity` already does for its hard rules. No new hook is added and `allocate.go` doesn't change.

| Case | Returns |
|---|---|
| The Job or SubJob has no DRA requests, or the feature is off | `Unconstrained`: no effect on the search |
| Otherwise | Only the HyperNodes under the search root with enough free candidates for every DeviceClass the Job or SubJob requests |

- **Need:** devices per DeviceClass from `task.DRAResreq`, summed like `JobInfo.GetMinDRAResources()` (already used by the capacity plugin), with a SubJob variant.
- **Have:** free candidate devices of that DeviceClass on the HyperNode's Nodes, from layers 1 and 2 of the [Cost](#cost) cache.
- The session intersects this list with the other plugins' lists, at both the Job and the SubJob level. A HyperNode dropped here is never dry-run, and the existing gradient stats name `predicates` as the plugin that excluded it.

#### DRA HyperNode Score

`network-topology-aware` already scores HyperNodes through `AddHyperNodeOrderFn`, with binpack on the tasks' `Resreq` (weighted CPU, memory and scalar resources). DRA devices are not in `Resreq`, so binpack never sees them.

`predicates` registers its own `AddHyperNodeOrderFn`:

- For each DeviceClass the SubJob requests: `requested / free candidates` in that HyperNode (binpack: 1.0 is an exact fit).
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
| 1 | Intra-node topology in predicates, as one PR with one commit per part: `rankDomains` and the allocator guard test; candidates and the layered cache; per-driver attribute lists; multi-request planning; the score plugin and configuration keys; the device-order wrapper; the benchmark; Kind e2e and a user guide | — |
| 2 | HyperNode: the DRA HyperNode filter on the existing gradient hooks and the DRA HyperNode score in predicates, with unit tests and e2e | Can start after this design is agreed |
| 3 | Fabric tier from Node labels (label discoverer config and docs) | 2 |

The first commit of PR 1 is a prototype test: fake ResourceSlices plus the real upstream allocator, with and without our order, to show the chosen devices change as expected.

#6365 will be closed once PR 1 is open; its API is no longer needed.

## Test Plan

**Unit tests:** `rankDomains` (levels, best fit, ties, devices without the attribute, multiple slices, only candidate devices counted, neutral cases), per-driver attribute lists (default list, configured list, short attribute names, invalid entries), multi-request planning (GPU + NIC, several containers with extended resources), scoring (the formula and the examples above), the wrapper (copy only, non-candidate devices keep their index, unchanged slices returned as is, request cleared after PreFilter), the cache layers (rebuilt on a new slice or DeviceClass version, rebuilt only for Nodes whose allocation changed, dirty marking on allocate and deallocate events), and the allocator guard test on all three allocator variants.

**Benchmark:** 1,000 and 10,000 Nodes × 16 devices and a gang of 300 Pods, with and without the cache, and with a HyperNode dry run.

**Kind e2e** (following `test/e2e/dra/dra_quota_test.go`). Fake devices carry topology attributes, and each case checks `ResourceClaim.status.allocation.devices.results`:

| Design point | Case | Expect |
|---|---|---|
| Best fit across Nodes | Node 1 has 2 of 4 GPUs used in `root-a`; Node 2 is empty; Pod asks for 2 | Node 1, both GPUs from `root-a` |
| Best fit inside a Node | One Node: `root-a` has 1 free, `root-b` has 3 free; Pod asks for 2 | Both from `root-b` |
| Fall back to the `numaNode` level (step 1b) | One Node. NUMA 0, listed first in the slice: `root-a` 2 free, `root-b` 2 free. NUMA 1: `root-c` 1 free, `root-d` 2 free. Pod asks for 3 | All 3 GPUs from NUMA 1 |
| A tighter level always wins (step 3) | Node C and Node D from the scoring examples. Pod asks for 4 | Node D, all 4 GPUs from `root-a` |
| No fitting domain means no preference (step 1b) | The example Node from step 1b, with gpu0 and gpu6 in use. Pod asks for 4 | The Pod runs, with the same devices as with the feature off |
| A device without the attribute goes last (Topology Domains) | One Node, all free. The slice lists gpu0 with no topology attribute, then gpu1 and gpu2 under `root-a`. Pod asks for 2 | gpu1 and gpu2 |
| `firstAvailable` is neutral (step 1a) | `root-a` 1 free, `root-b` 3 free. The claim asks for 2 GPUs through `firstAvailable` | Same devices as with the feature off |
| Each request is ranked on its own candidates (step 1c) | One Node. `root-a`, listed first: 1 free GPU and 1 NIC. `root-b`: 2 free GPUs. Pod asks for 2 GPUs and 1 NIC in two requests | Both GPUs from `root-b`, the NIC from `root-a` |
| Pending claims count as used (step 1a) | One Node, all free. Slice order: gpu-a0, gpu-b0, gpu-a1, gpu-b1. A Job with 2 Pods, 2 GPUs each | Each Pod's two GPUs are under one root |
| Hard rule picks the best-fit domain (Hard Rules) | Claim with `matchAttribute`, best-fit domain exists | GPUs from the best-fit domain |
| Extended resource Pod (step 1a) | Extended resource Pod with a DeviceClass mapping | Same behavior as a claim-based Pod |
| Several containers (step 1c) | Two containers with `nvidia.com/gpu: 2` each | Each container's GPUs in one root |
| Configured attribute list (Topology Domains) | A driver configured with one vendor attribute; devices in two groups, one partly used. Pod asks for a count that fits both | Devices from the partly used group |
| Feature off | Feature disabled, or Pod without DRA claims | Same result as today |

Except for the neutral and "feature off" rows, each layout gives a different result with the feature off, so a case can't pass by luck.

**HyperNode unit tests:** the DRA gradient function returns `Unconstrained` for a Job without DRA requests, drops a HyperNode without enough free candidates at both the Job and the SubJob level, and the session stats name `predicates`; the DRA score prefers the tighter HyperNode.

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
| Device order is upstream behavior, not an API promise | Guard test on all three allocator variants; recheck on each Kubernetes bump |
| Ordering steers but does not guarantee the result | Stated up front; the Pod still schedules with upstream's choice, and `matchAttribute` gives a guarantee |
| Drivers with one slice per GPU (NVIDIA DynamicMIG, HAMi split mode) can't be steered to the best GPU | Node scoring still works. Document the limit; raise an allocator preference hook with WG Device Management. |
| Partitionable devices list one GPU many times | Neutral in this design; counter-based counting is a follow-up |
| GPU + NIC pairing (GPUDirect) is where PCIe topology matters most, but each request is ranked on its own | Users can use `matchAttribute` across both requests today; pairing in scoring is a follow-up |
| PreFilter reorders every Node for every Pod, and the HyperNode dry run repeats it | Layered cache, rebuild only changed Nodes, shared copies; benchmark at 10,000 Nodes |
| A wrong attribute list for a driver gives no preference for that driver | Invalid entries are logged and fall back to the default list; a valid but unused attribute is neutral, never worse than today |
| Victims' devices count as used during preemption | Scoring never blocks preemption; use #6118's snapshot once it merges |

## Alternatives Considered

| Alternative | Why not |
|---|---|
| A per-workload `deviceTopology` field on Job and PodGroup (#6365) | Repeats what the claim says, and per-workload opt-in weakens best fit for everyone else (see [Why No API Field](#why-no-api-field)). |
| Device plugin with Node topology annotations (#5965, #6365) | Kubelet's `Allocate` doesn't carry Pod information, so scheduler-chosen device IDs aren't honored without vendor-specific coordination, and vendors report topology in incompatible formats. Deferred until a standard annotation format exists. |
| A separate `device-topology-aware` plugin | The device-order wrapper must sit where predicates creates the DRA plugin anyway, and predicates already runs weighted score plugins. One place and one switch is simpler. |
| Our own Filter for hard rules | Duplicates `matchAttribute`, which is standard and enforced upstream. |
| A fixed attribute list for all drivers | Accelerators whose topology is a vendor attribute (for example an HCCS group) could not be supported without a Volcano code change. |
| Reordering in Filter, only on evaluated Nodes | The DRA plugin builds the allocator once in PreFilter from the slice list and keeps it in its private state; Filter can't change the order without an upstream change. |
| Adding DRA counts directly to `FilterGradientsByMinResource` | Puts DRA code into `allocate.go` and hard-codes a second resource type |
| A new `AddHyperNodeFitFn` hook | The existing gradient hooks already intersect the candidates of several plugins at the Job and SubJob level and are used as a hard filter by `group-topology-affinity`; a new hook would duplicate them and change `allocate.go`. |
| Ranking a Pod's requests as one combined request | Two containers with 2 GPUs each would be ranked as 4, find no fitting domain on the example Node, and both end up split. |

## Open Questions

1. Should GPU + NIC pairing be in scope for v1.17?
2. Is `networkTopology` enough for fabric placement?

## References

- Issue #5751, roadmap #6166
- Binpack DRA #6134 (#5713), DRA preemption #6118, DRAExtendedResource #6193
- KEP-4381 (DRA structured parameters), KEP-4815 (partitionable devices), KEP-5004 (DRA extended resources), KEP-5732 (topology-aware workload scheduling)
