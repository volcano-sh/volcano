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

Source versions used for code references: k8s.io/kubernetes v1.37.1, k8s.io/dynamic-resource-allocation v0.37.1, k8s.io/kube-scheduler v0.37.1 (as in Volcano's go.mod).

## Gap Analysis

| Capability | `dynamicresources` | Binpack DRA (#6134) | Missing |
|---|---|---|---|
| Find, reserve and write devices to the claim | Yes | — | — |
| Track allocated and in-flight devices | Yes (`SharedDRAManager`) | Reads them | — |
| Hard "same domain" rule for one claim | Yes (`constraints.matchAttribute`), first fit | — | — |
| Node scoring | Only for prioritized lists (`firstAvailable`) | Device **count** per Node | **Domain fit inside a Node** |
| Choice among fitting device sets | First fit, no scoring | — | **Best-fit domain** |
| Gang placement that counts DRA devices | — | — | **HyperNode checks** |

One more gap: Pods that request an extended resource served by DRA (for example `nvidia.com/gpu: 2`, KEP-5004) get a claim created by the scheduler with only a DeviceClass and a count, and no constraints (`extendeddynamicresources.go`). Those users get no topology at all today.

## Goals

- Score Nodes by how well a DRA request fits one topology domain.
- Steer the upstream allocator to the best-fit domain without changing its logic.
- Vendor-neutral: use only the Kubernetes standard device attributes, with no per-vendor code or configuration.
- Make HyperNode placement count DRA devices, and support a device "fabric" tier.
- Real Kind e2e tests with a DRA driver.

## Non-Goals

- Device plugin support (see [Alternatives](#alternatives-considered)).
- A Volcano-owned device cache, ledger, reservation or bind path.
- Changing ResourceClaims or DeviceClasses.
- Planning the devices of all Pods of a gang jointly. Each Pod gets its best domain; the gang is kept together by HyperNode.

## Design

### API

The `deviceTopology` field on Job, Job partitions, PodGroup and PodGroup subgroups (from #6365) stays, reshaped for DRA:

```yaml
deviceTopology:
  requirements:
  - resource:
      deviceClassName: gpu.nvidia.com
```

| Field | Meaning |
|---|---|
| `resource.deviceClassName` | **New.** The DeviceClass whose devices should be placed with topology in mind. |
| `resource.extendedResourceName` | Kept. Resolved to a DeviceClass through `DeviceClass.spec.extendedResourceName`. |
| `mode` | Removed. A requirement is a preference. For a hard rule, use `matchAttribute` in the claim. |
| `fabric` | Removed. Cross-Node placement uses HyperNode and `networkTopology`. |

Webhook: exactly one of `deviceClassName` and `extendedResourceName` is set, with no duplicates.

### Topology Domains

A domain is a set of devices on one Node that share the same value of a topology attribute. The design uses the two Kubernetes standard attributes, defined once for all drivers in `k8s.io/dynamic-resource-allocation/deviceattribute`, tightest first:

| Order | Attribute | Domain |
|---|---|---|
| 1 | `resource.kubernetes.io/pcieRoot` | Devices under the same PCIe root complex |
| 2 | `resource.kubernetes.io/numaNode` | Devices on the same NUMA node |

A PCIe root always sits inside one NUMA node, so the order is fixed.

- A device without the attribute is its own domain.
- `numaNode` can be an integer list when the alpha `DRAListTypeAttributes` gate is on. The first entry is the device's own NUMA node, and the design groups by that entry.
- Major GPU drivers publish `pcieRoot`, and most also publish `numaNode`. NVIDIA, AMD and Intel DRA drivers publish no NVLink, xGMI or XeLink attribute today. Vendor link-group attributes (for example AWS Neuron `devicegroupN_id`) can be added later as an optional setting.

### Ranking Domains

One pure function is shared by scoring and ordering:

`rankDomains(devices on the Node, allocated devices, request) -> domains in order`

1. Read the Node's ResourceSlices and the allocated devices from `ssn.SharedDRAManager()`. `ListAllAllocatedDevices()` already includes assumed and pending claims.
2. Keep only **candidate** devices: those that pass the DeviceClass selectors and the request's own selectors, evaluated with the upstream CEL library (`k8s.io/dynamic-resource-allocation/cel`), and that are free. This keeps NICs (which also publish `pcieRoot`) or MIG devices from making a GPU domain look bigger.
3. Find the tightest level where some domain holds the whole request (`n` devices).
4. Put first the fitting domain with the fewest free candidates (best fit: a partly used domain beats an empty one). Break ties by attribute value.
5. List the other domains after it. Devices without the attribute go last.

If no domain holds `n`, there is no preference.

Example, with GPU 0 and GPU 6 in use:

```
numaNode 0:  root A [gpu0 USED, gpu1]   root B [gpu2, gpu3]
numaNode 1:  root C [gpu4, gpu5]        root D [gpu6 USED, gpu7]
```

| Request | Level | First choice |
|---|---|---|
| 1 GPU | pcieRoot | root A or D (uses the leftover, keeps B and C whole) |
| 2 GPUs | pcieRoot | root B or C |
| 3 GPUs | numaNode | numaNode 0 or 1 |
| 4 GPUs | none | no preference |

Scope:

| Request | Handled |
|---|---|
| `exactly` with `allocationMode: ExactCount` | Yes, `n` = `count` |
| Extended resource served by DRA | Yes, `n` comes from the container's resources |
| `firstAvailable`, `allocationMode: All` | Neutral |
| Devices with `consumesCounters` (partitionable GPUs) | Neutral. Counting free capacity needs the allocator's counter math; a follow-up. |

Neutral means the same score on every Node and the default device order, so the feature never makes a placement worse than today.

### Node Scoring

A small score plugin is registered inside `predicates` with the existing `addScorePlugin` helper, next to the DRA plugin's own scorer, and runs in predicates' `BatchNodeOrderFn` with the same weight handling as the other score plugins.

A Node scores higher when its best domain is at a tighter level, and then when that domain is fuller after placement.

This complements binpack DRA (#6134), which scores device counts per Node:

| Node | root-a | root-b | Request: 4 GPUs | Request: 2 GPUs |
|---|---|---|---|---|
| C | 2 free | 2 free | Binpack: equal. This: lower (split) | This: higher (fills root-a exactly) |
| D | 4 free | 0 free | Binpack: equal. This: **higher** (one root) | This: lower (keeps D's root whole) |

### Device Ordering

The allocator is not changed. All three upstream allocator variants (stable, incubating, experimental) walk `slice.Spec.Devices` in order and take the first full solution. A thin wrapper around `SharedDRAManager`, installed where predicates creates the DRA plugin, returns copies of the ResourceSlices with `Spec.Devices` sorted by `rankDomains`. CEL selectors, counters, taints and constraints are still checked upstream.

Facts this relies on:

| Fact | Where |
|---|---|
| The DRA plugin lists slices once per Pod in PreFilter and builds the allocator there | `dynamicresources.go` (`PreFilter`) |
| Volcano runs PreFilter one task at a time | `predicates.go` (`PrePredicateFn`); actions call it in plain loops |
| The DRA plugin is created once per informer factory and keeps the first `SharedDRAManager` | `predicates.go`, `dynamicresources.go` (`New`) |
| Incubating is the default allocator in 1.37 and sorts pools by ID and slices by name | `structured/allocator.go`, `pools_incubating.go` |

Rules:

- **Sort only inside a slice.** Slice and pool order belong to upstream. This is fully effective when a driver publishes a Node's devices in one slice, which is the default for the major GPU drivers.
- **Current request.** Predicates gives the current task to the wrapper right before the DRA PreFilter and clears it right after, so the order knows the request size. This is safe because PreFilter runs one task at a time.
- **No caching.** The wrapper reads fresh data on every call.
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

Off by default. One switch on `predicates` controls both the score plugin and the device ordering (key names are a proposal):

```yaml
- name: predicates
  arguments:
    predicate.DynamicResourceAllocationEnable: true
    predicate.DRATopologyEnable: true
```

### HyperNode

- Today the HyperNode gradient filter and network-topology-aware checks compare `minResource` only (`FilterGradientsByMinResource` in `allocate.go`, `network_topology_aware.go`). DRA claims are not counted, so a gang can be sent to a HyperNode without enough DRA devices.
- Add DRA device counts per HyperNode, from the same `SharedDRAManager` data, to those checks.
- A device fabric (for example a multi-Node NVLink domain) becomes a HyperNode tier built by the label discoverer from Node labels such as `nvidia.com/gpu.clique`, which the NVIDIA DRA driver sets. Jobs use the existing `networkTopology` to stay inside it. No custom fabric annotation is needed.

Open points: summing a gang's DRA requests from claims and templates (extended resource claims exist only at PreBind, so their count comes from the Pod spec), and the label discoverer configuration for the fabric tier.

## Implementation Plan

| PR | Scope | Depends on |
|---|---|---|
| 1 | API and webhook: `deviceClassName`, remove `mode` and `fabric`, validation, generated code | — |
| 2 | Intra-node topology in predicates: `rankDomains`, score plugin, device-order wrapper, switch, unit tests (including a guard test that fails if the allocator stops following device order) | 1 for the API; the core can start in parallel |
| 3 | Kind e2e with `drautils.NewDriver` and a user guide | 2 |
| 4 | HyperNode: count DRA devices in the gradient and network-topology-aware checks, with e2e | Can start after this design is agreed |
| 5 | Fabric tier from Node labels (label discoverer config and docs) | 4 |

PR 2 starts with a prototype test: fake ResourceSlices plus the real upstream allocator, with and without our order, to show the chosen devices change as expected.

#6365 will be closed once PR 1 is open.

## Test Plan

**Unit tests:** `rankDomains` (levels, best fit, ties, missing attributes, multiple slices, only candidate devices counted, neutral cases), scoring, the wrapper (copy only, request cleared after PreFilter), and the allocator guard test.

**Kind e2e** (following `test/e2e/dra/dra_quota_test.go`). Fake devices carry topology attributes, and each case checks `ResourceClaim.status.allocation.devices.results`:

| Case | Expect |
|---|---|
| Node 1 has 2 of 4 GPUs used in `root-a`; Node 2 is empty; Pod asks for 2 | Node 1, both GPUs from `root-a` |
| One Node: `root-a` has 1 free, `root-b` has 3 free; Pod asks for 2 | Both from `root-b` |
| Claim with `matchAttribute`, best-fit domain exists | GPUs from the best-fit domain |
| A NIC shares `pcieRoot` with the GPUs | Only GPUs are counted |
| Extended resource Pod with a DeviceClass mapping | Same behavior as a claim-based Pod |
| Feature disabled, or Pod without DRA claims | Same result as today |

**HyperNode e2e:** a gang whose DRA devices don't fit the smallest HyperNode goes to a larger one; a gang with `networkTopology` stays inside a tier built from a fabric label.

## Risks

| Risk | Mitigation |
|---|---|
| Device order is upstream behavior, not an API promise | Guard test; recheck on each Kubernetes bump |
| Drivers with one slice per GPU (NVIDIA DynamicMIG, HAMi split mode) can't be steered to the best GPU | Node scoring still works. Document the limit; raise an allocator preference hook with WG Device Management. |
| Partitionable devices list one GPU many times | Neutral in this design; counter-based counting is a follow-up |
| GPU + NIC pairing (GPUDirect) is where PCIe topology matters most, but each request is ranked on its own | Users can use `matchAttribute` across both requests today; pairing in scoring is a follow-up |

## Alternatives Considered

| Alternative | Why not |
|---|---|
| Device plugin with Node topology annotations (#5965, #6365) | Kubelet's `Allocate` doesn't carry Pod information, so scheduler-chosen device IDs aren't honored without vendor-specific coordination, and vendors report topology in incompatible formats. Deferred until a standard annotation format exists. |
| A separate `device-topology-aware` plugin | The device-order wrapper must sit where predicates creates the DRA plugin anyway, and predicates already runs weighted score plugins. One place and one switch is simpler. |
| Our own Filter for hard rules | Duplicates `matchAttribute`, which is standard and enforced upstream. |
| Per-driver attribute configuration | `pcieRoot` and `numaNode` are standard for all drivers, and their order is fixed by hardware. |

## Open Questions

1. Is "soft by default, hard through `matchAttribute`" acceptable?
2. Is using only the standard `pcieRoot` and `numaNode` attributes enough for the first version?
3. Inside `predicates` or a separate plugin?
4. Should GPU + NIC pairing be in scope for v1.17?
5. Is `networkTopology` enough for fabric placement?

## References

- Issue #5751, roadmap #6166
- Binpack DRA #6134 (#5713), DRA preemption #6118, #6291, DRAExtendedResource #6193
- KEP-4381 (DRA structured parameters), KEP-4815 (partitionable devices), KEP-5004 (DRA extended resources), KEP-5732 (topology-aware workload scheduling)
