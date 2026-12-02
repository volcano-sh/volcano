/*
Copyright 2026 The Volcano Authors.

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

package util

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"volcano.sh/volcano/pkg/scheduler/api"
)

func TestCSIPolicySharedHolders(t *testing.T) {
	rn := csiPolicyResource("test.csi.example.com")
	volume := policyVolume{resource: rn, identity: "handle/shared"}
	p := &CSIPolicy{
		Total: &api.Resource{ScalarResources: map[v1.ResourceName]float64{rn: 2}},
		volumes: map[api.TaskID][]policyVolume{
			"a": {volume}, "b": {volume}, "c": {volume}, "d": {volume},
		},
		holders: make(map[policyAttachment]int), placements: make(map[api.TaskID][]policyAttachment),
	}
	a, b, c, d := &api.TaskInfo{UID: "a"}, &api.TaskInfo{UID: "b"}, &api.TaskInfo{UID: "c"}, &api.TaskInfo{UID: "d"}
	require.Equal(t, float64(1), p.Add(a, "queue-1", "node-1").Get(rn))
	require.Zero(t, p.Add(b, "queue-1", "node-1").Get(rn), "a second holder does not consume another slot")
	require.Zero(t, p.Add(a, "queue-1", "node-1").Get(rn), "repeated events must not double-charge")
	require.Equal(t, float64(1), p.Add(c, "queue-1", "node-2").Get(rn), "the same handle occupies a slot on each node")
	require.Equal(t, float64(1), p.Add(d, "queue-2", "node-1").Get(rn), "groups keep independent shares")

	trial := p.Clone()
	require.Zero(t, trial.Remove(a).Get(rn))
	require.Equal(t, float64(1), trial.Remove(b).Get(rn))
	require.Zero(t, trial.Remove(b).Get(rn))
	require.Equal(t, float64(1), trial.Additional(a, "queue-1", "node-1").Get(rn))
	require.Zero(t, p.Additional(a, "queue-1", "node-1").Get(rn), "a discarded trial must leave live usage unchanged")
	require.Equal(t, float64(1), trial.Add(b, "queue-1", "node-1").Get(rn), "restoring a last holder restores its slot")
	require.Zero(t, trial.Add(a, "queue-1", "node-1").Get(rn))
	require.Equal(t, float64(1), trial.Remove(c).Get(rn))
	require.Equal(t, float64(1), trial.Remove(d).Get(rn))
	// Pending demand is an upper bound, independent of current placement.
	require.Equal(t, float64(1), p.Demand(a).Get(rn))
}
