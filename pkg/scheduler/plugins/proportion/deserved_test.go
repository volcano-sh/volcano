/*
Copyright 2018-2025 The Volcano Authors.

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

package proportion

import (
	"math"
	"math/rand"
	"testing"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const (
	gpuResource = apiv1.ResourceName("nvidia.com/gpu")
	ki          = float64(1 << 10)
	gi          = float64(1 << 30)
	ti          = float64(1 << 40)
	// the cpu dimension is tracked in milli cores
	core = float64(1000)
)

func TestFillDimension(t *testing.T) {
	tests := []struct {
		name                string
		weights, floors, up []float64
		pool                float64
		want                []float64
	}{
		{
			name:    "no bound is active: plain weighted split",
			weights: []float64{1, 1, 1}, floors: []float64{0, 0, 0}, up: []float64{12, 12, 12},
			pool: 12, want: []float64{4, 4, 4},
		},
		{
			name:    "floor above the weighted share is kept and the rest is rebalanced",
			weights: []float64{1, 1, 1}, floors: []float64{8, 0, 0}, up: []float64{12, 12, 12},
			pool: 12, want: []float64{8, 2, 2},
		},
		{
			name:    "floor below the weighted share does not add a bonus",
			weights: []float64{1, 1, 1}, floors: []float64{5, 0, 0}, up: []float64{30, 30, 30},
			pool: 30, want: []float64{10, 10, 10},
		},
		{
			name:    "capped peers release their surplus to the guaranteed queue",
			weights: []float64{1, 1, 1}, floors: []float64{8, 0, 0}, up: []float64{12, 1, 1},
			pool: 12, want: []float64{10, 1, 1},
		},
		{
			name:    "floor is released once the water level rises above it",
			weights: []float64{1, 1, 1}, floors: []float64{5, 0, 0}, up: []float64{12, 1, 1},
			pool: 12, want: []float64{10, 1, 1},
		},
		{
			name:    "weights are respected above the floor",
			weights: []float64{1, 2}, floors: []float64{4, 0}, up: []float64{12, 12},
			pool: 12, want: []float64{4, 8},
		},
		{
			name:    "floors alone use the whole pool",
			weights: []float64{1, 1}, floors: []float64{6, 6}, up: []float64{8, 8},
			pool: 12, want: []float64{6, 6},
		},
		{
			name:    "demand below the pool leaves the rest unallocated",
			weights: []float64{1, 1}, floors: []float64{0, 0}, up: []float64{2, 3},
			pool: 12, want: []float64{2, 3},
		},
		{
			name:    "zero weight queue only keeps its floor",
			weights: []float64{0, 1}, floors: []float64{2, 0}, up: []float64{10, 10},
			pool: 8, want: []float64{2, 6},
		},
		{
			name:    "zero weight queue stays at zero floor even when caps fit in pool",
			weights: []float64{0, 1}, floors: []float64{0, 0}, up: []float64{5, 5},
			pool: 12, want: []float64{0, 5},
		},
		{
			name:    "zero weight queue stays at non-zero floor even when caps fit in pool",
			weights: []float64{0, 1}, floors: []float64{2, 0}, up: []float64{10, 10},
			pool: 20, want: []float64{2, 10},
		},
		{
			name:    "negative weight queue only keeps its floor",
			weights: []float64{-1, 1}, floors: []float64{2, 0}, up: []float64{10, 10},
			pool: 10, want: []float64{2, 8},
		},
		{
			name:    "large memory pool does not over-subscribe when floor slightly exceeds share",
			weights: []float64{1, 1}, floors: []float64{50*ti + 50*ki, 0}, up: []float64{100 * ti, 100 * ti},
			pool: 100 * ti, want: []float64{50*ti + 50*ki, 50*ti - 50*ki},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fillDimension(tt.weights, tt.floors, tt.up, tt.pool)
			for i := range tt.want {
				if math.Abs(got[i]-tt.want[i]) > 1e-6 {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestFillDimensionProperties checks the invariants of a weighted max-min fair
// allocation on random inputs, including zero-weight queues.
func TestFillDimensionProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(6048))
	for iteration := 0; iteration < 2000; iteration++ {
		n := 1 + rng.Intn(6)
		weights, floors, caps := make([]float64, n), make([]float64, n), make([]float64, n)
		floorSum := 0.0
		for i := 0; i < n; i++ {
			weights[i] = float64(rng.Intn(6))
			floors[i] = float64(rng.Intn(10))
			caps[i] = floors[i] + float64(rng.Intn(20))
			floorSum += floors[i]
		}
		pool := floorSum + float64(rng.Intn(60))

		got := fillDimension(weights, floors, caps, pool)

		sum, maxAlloc := 0.0, 0.0
		for i := 0; i < n; i++ {
			if weights[i] <= 0 {
				if math.Abs(got[i]-floors[i]) > 1e-6 {
					t.Fatalf("iteration %d: zero-weight queue %d got %v, want floor %v", iteration, i, got[i], floors[i])
				}
				maxAlloc += floors[i]
			} else {
				if got[i] < floors[i]-1e-6 || got[i] > caps[i]+1e-6 {
					t.Fatalf("iteration %d: x[%d]=%v outside [%v, %v]", iteration, i, got[i], floors[i], caps[i])
				}
				maxAlloc += caps[i]
			}
			sum += got[i]
		}
		if want := math.Min(pool, maxAlloc); math.Abs(sum-want) > 1e-6 {
			t.Fatalf("iteration %d: allocated %v, want %v (weights=%v floors=%v caps=%v pool=%v)", iteration, sum, want, weights, floors, caps, pool)
		}
		// Max-min fairness: a positive-weight queue above its floor never has a higher
		// normalized share than another positive-weight queue that could still take more.
		for i := 0; i < n; i++ {
			if weights[i] <= 0 {
				continue
			}
			for j := 0; j < n; j++ {
				if weights[j] <= 0 {
					continue
				}
				if got[i] > floors[i]+1e-6 && got[j] < caps[j]-1e-6 && got[i]/weights[i] > got[j]/weights[j]+1e-6 {
					t.Fatalf("iteration %d: queue %d (%v) is above its floor with a higher share than queue %d (%v)", iteration, i, got, j, got)
				}
			}
		}
	}
}

// cleanupQueueMetrics removes the queue metrics a test creates. They live in the
// process-wide registry and tests that sum them over all queues must not see them.
func cleanupQueueMetrics(t *testing.T, names ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, name := range names {
			metrics.DeleteQueueMetrics(name)
		}
	})
}

type dimValues map[apiv1.ResourceName]float64

type deservedQueue struct {
	name       string
	weight     int32
	guarantee  apiv1.ResourceList
	capability apiv1.ResourceList
	// request is the resource request of the only pod of the queue; nil means the queue has no job.
	request apiv1.ResourceList
	want    dimValues
}

func resList(name apiv1.ResourceName, qty string) apiv1.ResourceList {
	return apiv1.ResourceList{name: resource.MustParse(qty)}
}

func gpuScalar(n string) api.ScalarResource {
	return api.ScalarResource{Name: string(gpuResource), Value: n}
}

// deservedOf opens a session for the given cluster and queues and returns the
// deserved resource of every queue that has a job.
func deservedOf(t *testing.T, nodeResource apiv1.ResourceList, queues []deservedQueue) map[string]*api.Resource {
	t.Helper()
	fixture := uthelper.TestCommonStruct{
		Nodes: []*apiv1.Node{util.BuildNode("n1", nodeResource, nil)},
	}
	for _, q := range queues {
		cleanupQueueMetrics(t, q.name)
		queue := util.BuildQueue(q.name, q.weight, q.capability)
		queue.Spec.Guarantee.Resource = q.guarantee
		fixture.Queues = append(fixture.Queues, queue)
		if q.request == nil {
			continue
		}
		fixture.PodGroups = append(fixture.PodGroups, util.BuildPodGroup(q.name, "ns1", q.name, 1, nil, schedulingv1beta1.PodGroupInqueue))
		fixture.Pods = append(fixture.Pods, util.BuildPod("ns1", q.name, "", apiv1.PodPending, q.request, q.name, nil, nil))
	}
	ssn := fixture.RegisterSession(nil, nil)
	defer fixture.Close()

	// The result must not depend on Go's randomized map iteration order.
	var first map[string]*api.Resource
	for iteration := 0; iteration < 16; iteration++ {
		plugin := New(nil).(*proportionPlugin)
		plugin.OnSessionOpen(ssn)
		got := map[string]*api.Resource{}
		for _, q := range queues {
			if attr := plugin.queueOpts[api.QueueID(q.name)]; attr != nil {
				got[q.name] = attr.deserved.Clone()
			}
		}
		plugin.OnSessionClose(ssn)
		if first == nil {
			first = got
			continue
		}
		for name, res := range got {
			if !res.Equal(first[name], api.Zero) {
				t.Fatalf("queue %s deserved is not deterministic: %v vs %v", name, first[name], res)
			}
		}
	}
	return first
}

func TestDeservedWithGuarantee(t *testing.T) {
	cpu, mem := apiv1.ResourceCPU, apiv1.ResourceMemory
	cpuRes := func(v string) apiv1.ResourceList { return resList(cpu, v) }
	memRes := func(v string) apiv1.ResourceList { return resList(mem, v) }
	gpuRes := func(v string) apiv1.ResourceList { return resList(gpuResource, v) }
	full := api.BuildResourceList

	tests := []struct {
		name   string
		node   apiv1.ResourceList
		queues []deservedQueue
	}{
		{
			name: "cpu-only guarantee does not change how memory is shared",
			node: full("12", "30Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), request: full("12", "30Gi"), want: dimValues{cpu: 8 * core, mem: 10 * gi}},
				{name: "gq2", weight: 1, request: full("12", "30Gi"), want: dimValues{cpu: 2 * core, mem: 10 * gi}},
				{name: "gq3", weight: 1, request: full("12", "30Gi"), want: dimValues{cpu: 2 * core, mem: 10 * gi}},
			},
		},
		{
			name: "memory-only guarantee does not change how cpu is shared",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: memRes("8Gi"), request: full("12", "12Gi"), want: dimValues{cpu: 4 * core, mem: 8 * gi}},
				{name: "gq2", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 4 * core, mem: 2 * gi}},
				{name: "gq3", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 4 * core, mem: 2 * gi}},
			},
		},
		{
			name: "queue pinned at its guarantee still takes what capped peers leave unused",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), request: full("12", "12Gi"), want: dimValues{cpu: 10 * core}},
				{name: "gq2", weight: 1, request: full("1", "1Gi"), want: dimValues{cpu: 1 * core}},
				{name: "gq3", weight: 1, request: full("1", "1Gi"), want: dimValues{cpu: 1 * core}},
			},
		},
		{
			name: "guarantee is not pinned when peers are capped and the real share is higher",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("5"), request: full("12", "12Gi"), want: dimValues{cpu: 10 * core}},
				{name: "gq2", weight: 1, request: full("1", "1Gi")},
				{name: "gq3", weight: 1, request: full("1", "1Gi")},
			},
		},
		{
			name: "guaranteed queue takes the whole cluster when its peers have no demand",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), request: full("12", "12Gi"), want: dimValues{cpu: 12 * core}},
				{name: "gq2", weight: 1, request: full("0", "0"), want: dimValues{cpu: 0}},
			},
		},
		{
			name: "capability is reachable above the guarantee",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), capability: cpuRes("9"), request: full("12", "12Gi"), want: dimValues{cpu: 9 * core}},
				{name: "gq2", weight: 1, request: full("1", "1Gi")},
				{name: "gq3", weight: 1, request: full("1", "1Gi")},
			},
		},
		{
			name: "each dimension is evaluated on its own",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				// cpu guarantee is above the weighted share, memory guarantee is below it
				{name: "gq1", weight: 1, guarantee: full("8", "2Gi"), request: full("12", "12Gi"), want: dimValues{cpu: 8 * core, mem: 4 * gi}},
				{name: "gq2", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 2 * core, mem: 4 * gi}},
				{name: "gq3", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 2 * core, mem: 4 * gi}},
			},
		},
		{
			name: "already covered guarantee keeps the weight based share",
			node: full("30", "30Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("5"), request: full("30", "30Gi"), want: dimValues{cpu: 10 * core}},
				{name: "gq2", weight: 1, request: full("30", "30Gi"), want: dimValues{cpu: 10 * core}},
				{name: "gq3", weight: 1, request: full("30", "30Gi"), want: dimValues{cpu: 10 * core}},
			},
		},
		{
			name: "weights are respected on top of the guarantee",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("4"), request: full("12", "12Gi"), want: dimValues{cpu: 4 * core}},
				{name: "gq2", weight: 2, request: full("12", "12Gi"), want: dimValues{cpu: 8 * core}},
			},
		},
		{
			name: "guarantees above the cluster capacity are scaled down",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), request: full("12", "12Gi"), want: dimValues{cpu: 6 * core}},
				{name: "gq2", weight: 1, guarantee: cpuRes("8"), request: full("12", "12Gi"), want: dimValues{cpu: 6 * core}},
			},
		},
		{
			name: "guarantee of a queue without jobs stays reserved",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gidle", weight: 1, guarantee: cpuRes("8")},
				{name: "gq1", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 2 * core}},
				{name: "gq2", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 2 * core}},
			},
		},
		{
			name: "idle and active guarantees exceeding capacity are scaled proportionally",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gidle", weight: 1, guarantee: cpuRes("8")},
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), request: full("12", "12Gi"), want: dimValues{cpu: 6 * core}},
				{name: "gq2", weight: 1, request: full("12", "12Gi"), want: dimValues{cpu: 0}},
			},
		},
		{
			name: "guarantee is limited by the capability in the same way as the share",
			node: full("12", "12Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("8"), capability: cpuRes("4"), request: full("12", "12Gi"), want: dimValues{cpu: 4 * core}},
				{name: "gq2", weight: 1, request: full("12", "12Gi")},
			},
		},
		{
			name: "gpu-only guarantee keeps cpu and memory of the queue",
			node: full("32", "32Gi", gpuScalar("12")),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: gpuRes("8"), request: full("32", "32Gi", gpuScalar("12")), want: dimValues{cpu: 32 * core / 3, mem: 32 * gi / 3, gpuResource: 8 * core}},
				{name: "gq2", weight: 1, request: full("32", "32Gi", gpuScalar("12")), want: dimValues{cpu: 32 * core / 3, mem: 32 * gi / 3, gpuResource: 2 * core}},
				{name: "gq3", weight: 1, request: full("32", "32Gi", gpuScalar("12")), want: dimValues{cpu: 32 * core / 3, mem: 32 * gi / 3, gpuResource: 2 * core}},
			},
		},
		{
			name: "multiple guarantees: covered guarantee stays in the weighted pool",
			node: full("60", "60Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: full("24", "24Gi"), request: full("60", "60Gi"), want: dimValues{cpu: 24 * core}},
				{name: "gq2", weight: 1, guarantee: full("16", "16Gi"), request: full("60", "60Gi"), want: dimValues{cpu: 18 * core}},
				{name: "gq3", weight: 1, request: full("60", "60Gi"), want: dimValues{cpu: 18 * core}},
			},
		},
		{
			name: "multiple guarantees: reservation requires another pass",
			node: full("60", "60Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: full("30", "30Gi"), request: full("60", "60Gi"), want: dimValues{cpu: 30 * core}},
				{name: "gq2", weight: 1, guarantee: full("18", "18Gi"), request: full("60", "60Gi"), want: dimValues{cpu: 18 * core}},
				{name: "gq3", weight: 1, request: full("60", "60Gi"), want: dimValues{cpu: 12 * core}},
			},
		},
		{
			name: "scaled guarantees preserve exact rational fractions without 1-ULP underflow",
			node: full("30", "30Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: cpuRes("11"), request: full("30", "30Gi"), want: dimValues{cpu: 7500}},
				{name: "gq2", weight: 1, guarantee: cpuRes("33"), request: full("30", "30Gi"), want: dimValues{cpu: 22500}},
			},
		},
		{
			name: "guarantee on a resource the cluster does not have does not zero the queue",
			node: full("32", "32Gi"),
			queues: []deservedQueue{
				{name: "gq1", weight: 1, guarantee: gpuRes("4"), request: full("32", "32Gi"), want: dimValues{cpu: 16 * core, mem: 16 * gi}},
				{name: "gq2", weight: 1, request: full("32", "32Gi"), want: dimValues{cpu: 16 * core, mem: 16 * gi}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deserved := deservedOf(t, tt.node, tt.queues)
			for _, q := range tt.queues {
				for dim, want := range q.want {
					res, ok := deserved[q.name]
					if !ok {
						t.Fatalf("queue %s has no deserved resource", q.name)
					}
					if got := res.Get(dim); math.Abs(got-want) > 1e-6 {
						t.Fatalf("queue %s deserved %s = %v, want %v (deserved: %v)", q.name, dim, got, want, res)
					}
				}
			}
			// The deserved resources never over-subscribe the cluster in any dimension,
			// and absent scalar resources are not added to ScalarResources.
			totals := api.NewResource(tt.node)
			for _, dim := range totals.ResourceNames() {
				sum := 0.0
				for _, res := range deserved {
					sum += res.Get(dim)
				}
				if sum > totals.Get(dim)+1e-6 {
					t.Fatalf("deserved %s adds up to %v, more than the cluster capacity %v", dim, sum, totals.Get(dim))
				}
			}
			for qName, res := range deserved {
				for scalar := range res.ScalarResources {
					if _, offered := totals.ScalarResources[scalar]; !offered {
						t.Fatalf("queue %s deserved unexpectedly includes absent scalar resource %s", qName, scalar)
					}
				}
			}
		})
	}
}

func guaranteeTiers() []conf.Tier {
	enabled := true
	return []conf.Tier{{Plugins: []conf.PluginOption{{
		Name:               PluginName,
		EnabledQueueOrder:  &enabled,
		EnabledAllocatable: &enabled,
		EnabledReclaimable: &enabled,
		EnabledOverused:    &enabled,
	}}}}
}

func TestAllocateWithGuarantee(t *testing.T) {
	podsCap := api.ScalarResource{Name: "pods", Value: "20"}
	type allocQueue struct {
		name      string
		guarantee apiv1.ResourceList
		req       apiv1.ResourceList
		bound     bool
	}
	tests := []struct {
		name   string
		node   apiv1.ResourceList
		queues []allocQueue
	}{
		{
			name: "guarantee above weight share binds only the guaranteed queue",
			node: api.BuildResourceList("12", "12Gi", podsCap),
			queues: []allocQueue{
				{name: "gq1", guarantee: api.BuildResourceList("8", "8Gi"), req: api.BuildResourceList("8", "8Gi"), bound: true},
				{name: "gq2", req: api.BuildResourceList("4", "4Gi")},
				{name: "gq3", req: api.BuildResourceList("4", "4Gi")},
			},
		},
		{
			name: "already-satisfied guarantee preserves weighted share for all queues",
			node: api.BuildResourceList("30", "30Gi", podsCap),
			queues: []allocQueue{
				{name: "gq1", guarantee: api.BuildResourceList("5", "5Gi"), req: api.BuildResourceList("10", "10Gi"), bound: true},
				{name: "gq2", req: api.BuildResourceList("10", "10Gi"), bound: true},
				{name: "gq3", req: api.BuildResourceList("10", "10Gi"), bound: true},
			},
		},
		{
			name: "gpu-only guarantee still allows allocating pods that also request cpu and memory",
			node: api.BuildResourceList("32", "32Gi", podsCap, gpuScalar("12")),
			queues: []allocQueue{
				{name: "gq1", guarantee: resList(gpuResource, "8"), req: api.BuildResourceList("4", "4Gi", gpuScalar("4")), bound: true},
				{name: "gq2", req: api.BuildResourceList("4", "4Gi", gpuScalar("2")), bound: true},
				{name: "gq3", req: api.BuildResourceList("4", "4Gi", gpuScalar("2")), bound: true},
			},
		},
		{
			name: "exact-fit pod binds after proportional guarantee scaling without 1-ULP underflow",
			node: api.BuildResourceList("30", "30Gi", podsCap),
			queues: []allocQueue{
				{name: "gq1", guarantee: resList(apiv1.ResourceCPU, "11"), req: api.BuildResourceList("7500m", "1Gi"), bound: true},
				{name: "gq2", guarantee: resList(apiv1.ResourceCPU, "33"), req: api.BuildResourceList("22500m", "1Gi"), bound: true},
			},
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := uthelper.TestCommonStruct{
				Plugins:       map[string]framework.PluginBuilder{PluginName: New},
				Nodes:         []*apiv1.Node{util.BuildNode("n1", tt.node, nil)},
				ExpectBindMap: map[string]string{},
			}
			for _, q := range tt.queues {
				cleanupQueueMetrics(t, q.name)
				queue := util.BuildQueue(q.name, 1, nil)
				queue.Spec.Guarantee.Resource = q.guarantee
				fixture.Queues = append(fixture.Queues, queue)
				fixture.PodGroups = append(fixture.PodGroups, util.BuildPodGroup("pg-"+q.name, "ns1", q.name, 1, nil, schedulingv1beta1.PodGroupInqueue))
				fixture.Pods = append(fixture.Pods, util.BuildPod("ns1", "p-"+q.name, "", apiv1.PodPending, q.req, "pg-"+q.name, nil, nil))
				if q.bound {
					fixture.ExpectBindMap["ns1/p-"+q.name] = "n1"
				}
			}
			fixture.ExpectBindsNum = len(fixture.ExpectBindMap)

			fixture.RegisterSession(guaranteeTiers(), nil)
			defer fixture.Close()
			fixture.Run([]framework.Action{allocate.New()})
			if err := fixture.CheckAll(i); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Pods of a queue that runs within its guarantee must not be offered as victims
// to other queues.
func TestGuaranteedQueueWithinGuaranteeIsNotReclaimed(t *testing.T) {
	node := api.BuildResourceList("32", "32Gi", api.ScalarResource{Name: "pods", Value: "20"}, gpuScalar("4"))
	guaranteed := util.BuildQueue("gq1", 1, nil)
	guaranteed.Spec.Guarantee.Resource = resList(gpuResource, "3")
	cleanupQueueMetrics(t, "gq1", "gq2")

	fixture := uthelper.TestCommonStruct{
		Plugins: map[string]framework.PluginBuilder{PluginName: New},
		Nodes:   []*apiv1.Node{util.BuildNode("n1", node, nil)},
		Pods: []*apiv1.Pod{
			util.BuildPod("ns1", "p1", "n1", apiv1.PodRunning, api.BuildResourceList("2", "2Gi", gpuScalar("3")), "pg1", nil, nil),
			util.BuildPod("ns1", "p2", "", apiv1.PodPending, api.BuildResourceList("2", "2Gi", gpuScalar("1")), "pg2", nil, nil),
		},
		PodGroups: []*schedulingv1beta1.PodGroup{
			util.BuildPodGroup("pg1", "ns1", "gq1", 1, nil, schedulingv1beta1.PodGroupRunning),
			util.BuildPodGroup("pg2", "ns1", "gq2", 1, nil, schedulingv1beta1.PodGroupInqueue),
		},
		Queues: []*schedulingv1beta1.Queue{guaranteed, util.BuildQueue("gq2", 1, nil)},
	}

	ssn := fixture.RegisterSession(guaranteeTiers(), nil)
	defer fixture.Close()

	var runner, reclaimer *api.TaskInfo
	for _, job := range ssn.Jobs {
		for _, task := range job.Tasks {
			switch task.Name {
			case "p1":
				runner = task
			case "p2":
				reclaimer = task
			}
		}
	}
	if runner == nil || reclaimer == nil {
		t.Fatalf("tasks not found in session: runner=%v reclaimer=%v", runner, reclaimer)
	}
	if victims := ssn.Reclaimable(reclaimer, []*api.TaskInfo{runner}); len(victims) != 0 {
		t.Fatalf("queue running within its guarantee must not be reclaimed, got victims %v", victims)
	}
}
