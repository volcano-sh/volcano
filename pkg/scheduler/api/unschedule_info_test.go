/*
Copyright 2024 The Volcano Authors.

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
package api

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
)

const (
	affinityRulesNotMatch        = "node(s) didn't match pod affinity rules"
	existingAntiAffinityNotMatch = "node(s) didn't satisfy existing pods anti-affinity rules"
	nodeAffinity                 = "node(s) didn't match Pod's node affinity/selector"
)

// TestFitErrorsNodePluginInsufficientResourcesSurvivesFitErrors proves that a
// Status's structured InsufficientResources dimensions are preserved intact
// through SetNodeError/NewFitErrWithStatus and are recoverable per-node via
// NodePluginInsufficientResources, so resource-fit blocker collection never
// needs to parse the human-readable Reason string.
func TestFitErrorsNodePluginInsufficientResourcesSurvivesFitErrors(t *testing.T) {
	fitErrors := NewFitErrors()
	fitErrors.SetNodeError("node-a", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-a"},
		&Status{Code: Unschedulable, Plugin: "resource-fit", Reason: WrapInsufficientResourceReason([]string{"cpu", "memory"}), InsufficientResources: []string{"cpu", "memory"}}))
	fitErrors.SetNodeError("node-b", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-b"},
		&Status{Code: Unschedulable, Plugin: "resource-fit", Reason: NodePodNumberExceeded, InsufficientResources: []string{"pods"}}))
	fitErrors.SetNodeError("node-c", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-c"},
		&Status{Code: Unschedulable, Plugin: "node-affinity"}))

	got := fitErrors.NodePluginInsufficientResources("resource-fit")
	assert.ElementsMatch(t, []string{"cpu", "memory"}, got["node-a"])
	assert.ElementsMatch(t, []string{"pods"}, got["node-b"])
	assert.NotContains(t, got, "node-c", "node rejected by a different plugin must not appear")
}

// TestFitErrorsNodePluginInsufficientResourcesFailsOpenWithoutStructuredDetail
// proves that a node carrying an Unschedulable/UnschedulableAndUnresolvable
// status for the target plugin but no populated InsufficientResources is
// still reported (with a nil slice) rather than silently dropped, so callers
// can detect "rejected with no structured detail" and fail open instead of
// treating the node as if it had no resource-fit blocker at all.
func TestFitErrorsNodePluginInsufficientResourcesFailsOpenWithoutStructuredDetail(t *testing.T) {
	fitErrors := NewFitErrors()
	fitErrors.SetNodeError("node-a", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-a"},
		&Status{Code: Unschedulable, Plugin: "resource-fit"}))

	got := fitErrors.NodePluginInsufficientResources("resource-fit")
	dims, ok := got["node-a"]
	assert.True(t, ok, "node rejected by the plugin must be present in the result even with no structured dimensions")
	assert.Empty(t, dims)
}

func TestFitError(t *testing.T) {
	tests := []struct {
		task   *TaskInfo
		node   *NodeInfo
		status []*Status
		// the wanted reason from fitError
		reason []string
		// the wanted fitError
		wantErr *FitError
		// string of fitError
		errStr string
	}{
		{
			task:   &TaskInfo{Name: "pod1", Namespace: "ns1"},
			node:   &NodeInfo{Name: "node1"},
			reason: []string{affinityRulesNotMatch, nodeAffinity},
			wantErr: &FitError{
				NodeName: "node1", taskNamespace: "ns1", taskName: "pod1",
				Status: []*Status{{Reason: affinityRulesNotMatch, Code: Error}, {Reason: nodeAffinity, Code: Error}},
			},
			errStr: "task ns1/pod1 on node node1 fit failed: " + affinityRulesNotMatch + ", " + nodeAffinity,
		},
		{
			task:   &TaskInfo{Name: "pod2", Namespace: "ns2"},
			node:   &NodeInfo{Name: "node2"},
			status: []*Status{{Reason: nodeAffinity, Code: UnschedulableAndUnresolvable}, {Reason: existingAntiAffinityNotMatch, Code: Error}},
			reason: []string{nodeAffinity, existingAntiAffinityNotMatch},
			wantErr: &FitError{
				NodeName: "node2", taskNamespace: "ns2", taskName: "pod2",
				Status: []*Status{{Reason: nodeAffinity, Code: UnschedulableAndUnresolvable}, {Reason: existingAntiAffinityNotMatch, Code: Error}},
			},
			errStr: "task ns2/pod2 on node node2 fit failed: " + nodeAffinity + ", " + existingAntiAffinityNotMatch,
		},
	}

	var got *FitError
	for _, test := range tests {
		if len(test.status) != 0 {
			got = NewFitErrWithStatus(test.task, test.node, test.status...)
		} else if len(test.reason) != 0 {
			got = NewFitError(test.task, test.node, test.reason...)
		}

		assert.Equal(t, test.wantErr, got)
		assert.Equal(t, test.reason, got.Reasons())
		assert.Equal(t, test.errStr, got.Error())
	}
}

func TestFitErrors(t *testing.T) {
	tests := []struct {
		node      string
		fitStr    string
		hyperNode string
		err       error
		fiterr    *FitError
		want      string // expected error string
		// nodes that are not helpful for preempting, which has a code of UnschedulableAndUnresolvable
		filterNodes map[string]sets.Empty
	}{
		{
			want:        "0/0 nodes are unavailable", // base fit err string is empty, set as the default
			filterNodes: map[string]sets.Empty{},
		},
		{
			node:   "node1",
			fitStr: "fit failed",
			err:    errors.New(NodePodNumberExceeded),
			want:   "fit failed: 1 node(s) pod number exceeded.",
			// no node has UnschedulableAndUnresolvable
			filterNodes: map[string]sets.Empty{},
		},
		{
			node:   "node1",
			fitStr: "NodeResourceFitFailed",
			err:    errors.New(NodePodNumberExceeded),
			fiterr: &FitError{
				taskNamespace: "ns1", taskName: "task1", NodeName: "node2",
				Status: []*Status{{Reason: nodeAffinity, Code: UnschedulableAndUnresolvable}},
			},
			want: "NodeResourceFitFailed: 1 node(s) didn't match Pod's node affinity/selector, 1 node(s) pod number exceeded.",
			// only node2 has UnschedulableAndUnresolvable
			filterNodes: map[string]sets.Empty{"node2": {}},
		},
		{
			hyperNode: "hyperNode1",
			node:      "node1",
			err:       errors.New(NodePodNumberExceeded),
			want:      "In hyperNode hyperNode1: 0/1 nodes are unavailable: 1 node(s) pod number exceeded.",
			// no node has UnschedulableAndUnresolvable
			filterNodes: map[string]sets.Empty{},
		},
		{
			hyperNode: "hyperNode1",
			node:      "node1",
			fitStr:    "fit failed",
			err:       errors.New(NodePodNumberExceeded),
			want:      "In hyperNode hyperNode1: fit failed: 1 node(s) pod number exceeded.",
			// no node has UnschedulableAndUnresolvable
			filterNodes: map[string]sets.Empty{},
		},
	}
	for _, test := range tests {
		fitErrs := NewFitErrors()
		fitErrs.SetError(test.fitStr)
		fitErrs.SetHyperNode(test.hyperNode)
		if test.err != nil {
			fitErrs.SetNodeError(test.node, test.err)
		}
		if test.fiterr != nil {
			fitErrs.SetNodeError(test.fiterr.NodeName, test.fiterr)
		}
		got := fitErrs.Error()
		assert.Equal(t, test.want, got)
		assert.Equal(t, test.filterNodes, fitErrs.GetUnschedulableAndUnresolvableNodes())
	}
}

func TestIsDRAInsufficientDevicesStatus(t *testing.T) {
	tests := []struct {
		name     string
		status   *Status
		expected bool
	}{
		{
			name:     "nil status",
			status:   nil,
			expected: false,
		},
		{
			name: "upstream filter failure from the dynamicresources plugin",
			status: &Status{
				Code:   UnschedulableAndUnresolvable,
				Plugin: dynamicresources.Name,
				Reason: "cannot allocate all claims",
			},
			expected: true,
		},
		{
			name: "volcano DRA validator failure",
			status: &Status{
				Code:   UnschedulableAndUnresolvable,
				Plugin: dynamicresources.Name,
				Reason: "node n1: insufficient DRA devices for task ns/task1",
			},
			expected: true,
		},
		{
			name: "resolvable code is not a DRA failure",
			status: &Status{
				Code:   Unschedulable,
				Plugin: dynamicresources.Name,
				Reason: "cannot allocate all claims",
			},
			expected: false,
		},
		{
			name: "same reason from another plugin is not a DRA failure",
			status: &Status{
				Code:   UnschedulableAndUnresolvable,
				Plugin: "resource-fit",
				Reason: "cannot allocate all claims",
			},
			expected: false,
		},
		{
			name: "unrelated reason is not a DRA failure",
			status: &Status{
				Code:   UnschedulableAndUnresolvable,
				Plugin: dynamicresources.Name,
				Reason: nodeAffinity,
			},
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsDRAInsufficientDevicesStatus(tt.status))
		})
	}
}

func TestGetDRAFailedNodes(t *testing.T) {
	fitErrs := NewFitErrors()
	draStatus := &Status{
		Code:   UnschedulableAndUnresolvable,
		Plugin: dynamicresources.Name,
		Reason: "cannot allocate all claims",
	}
	// node-a is rejected for DRA devices after another unrelated failure: any single
	// DRA status must be enough to classify the node.
	fitErrs.SetNodeError("node-a", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-a"},
		&Status{Code: Unschedulable, Plugin: "resource-fit", Reason: NodePodNumberExceeded}, draStatus))
	// node-b is rejected for an unrelated reason only.
	fitErrs.SetNodeError("node-b", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-b"},
		&Status{Code: UnschedulableAndUnresolvable, Plugin: "node-affinity", Reason: nodeAffinity}))
	// node-c is rejected for DRA devices.
	fitErrs.SetNodeError("node-c", NewFitErrWithStatus(&TaskInfo{}, &NodeInfo{Name: "node-c"}, draStatus))

	assert.Equal(t, sets.New("node-a", "node-c"), fitErrs.GetDRAFailedNodes())
}
