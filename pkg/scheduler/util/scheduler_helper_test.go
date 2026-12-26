/*
Copyright 2019 The Kubernetes Authors.
Copyright 2019-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Enhanced test coverage for scheduler helper functionality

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
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/sets"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/api"
)

func TestSelectBestNode(t *testing.T) {
	cases := []struct {
		NodeScores map[float64][]*api.NodeInfo
		// Expected node is one of ExpectedNodes
		ExpectedNodes []*api.NodeInfo
		ExpectedScore float64
	}{
		{
			NodeScores: map[float64][]*api.NodeInfo{
				1.0: {&api.NodeInfo{Name: "node1"}, &api.NodeInfo{Name: "node2"}},
				2.0: {&api.NodeInfo{Name: "node3"}, &api.NodeInfo{Name: "node4"}},
			},
			ExpectedNodes: []*api.NodeInfo{{Name: "node3"}, {Name: "node4"}},
			ExpectedScore: 2.0,
		},
		{
			NodeScores: map[float64][]*api.NodeInfo{
				1.0: {&api.NodeInfo{Name: "node1"}, &api.NodeInfo{Name: "node2"}},
				3.0: {&api.NodeInfo{Name: "node3"}},
				2.0: {&api.NodeInfo{Name: "node4"}, &api.NodeInfo{Name: "node5"}},
			},
			ExpectedNodes: []*api.NodeInfo{{Name: "node3"}},
			ExpectedScore: 3.0,
		},
		{
			NodeScores:    map[float64][]*api.NodeInfo{},
			ExpectedNodes: []*api.NodeInfo{nil},
		},
		{
			NodeScores: map[float64][]*api.NodeInfo{
				-5.0:  {&api.NodeInfo{Name: "node1"}, &api.NodeInfo{Name: "node2"}},
				-10.0: {&api.NodeInfo{Name: "node3"}},
				-8.0:  {&api.NodeInfo{Name: "node4"}, &api.NodeInfo{Name: "node5"}},
			},
			ExpectedNodes: []*api.NodeInfo{{Name: "node1"}, {Name: "node2"}},
			ExpectedScore: -5.0,
		},
	}

	oneOf := func(node *api.NodeInfo, nodes []*api.NodeInfo) bool {
		for _, v := range nodes {
			if equality.Semantic.DeepEqual(node, v) {
				return true
			}
		}
		return false
	}
	for i, test := range cases {
		result, score := SelectBestNodeAndScore(test.NodeScores)
		if !oneOf(result, test.ExpectedNodes) {
			t.Errorf("Failed test case #%d, expected: %#v, got %#v", i, test.ExpectedNodes, result)
		}
		if score != test.ExpectedScore {
			t.Errorf("Failed test case #%d, expected: %#v, got %#v", i, test.ExpectedScore, score)
		}
	}
}

func TestGetMinInt(t *testing.T) {
	cases := []struct {
		vals   []int
		result int
	}{
		{
			vals:   []int{1, 2, 3},
			result: 1,
		},
		{
			vals:   []int{10, 9, 8},
			result: 8,
		},
		{
			vals:   []int{10, 0, 8},
			result: 0,
		},
		{
			vals:   []int{},
			result: 0,
		},
		{
			vals:   []int{0, -1, 1},
			result: -1,
		},
	}
	for i, test := range cases {
		result := GetMinInt(test.vals...)
		if result != test.result {
			t.Errorf("Failed test case #%d, expected: %#v, got %#v", i, test.result, result)
		}
	}
}

func TestNumFeasibleNodesToFind(t *testing.T) {
	tests := []struct {
		name                     string
		percentageOfNodesToScore int32
		numAllNodes              int32
		wantNumNodes             int32
	}{
		{
			name:         "not set percentageOfNodesToScore and nodes number not more than 50",
			numAllNodes:  10,
			wantNumNodes: 10,
		},
		{
			name:                     "set percentageOfNodesToScore and nodes number not more than 50",
			percentageOfNodesToScore: 40,
			numAllNodes:              10,
			wantNumNodes:             10,
		},
		{
			name:         "not set percentageOfNodesToScore and nodes number more than 50",
			numAllNodes:  1000,
			wantNumNodes: 420,
		},
		{
			name:                     "set percentageOfNodesToScore and nodes number more than 50",
			percentageOfNodesToScore: 40,
			numAllNodes:              1000,
			wantNumNodes:             400,
		},
		{
			name:         "not set percentageOfNodesToScore and nodes number more than 50*125",
			numAllNodes:  6000,
			wantNumNodes: 300,
		},
		{
			name:                     "set percentageOfNodesToScore and nodes number more than 50*125",
			percentageOfNodesToScore: 40,
			numAllNodes:              6000,
			wantNumNodes:             2400,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options.ServerOpts = &options.ServerOption{
				MinPercentageOfNodesToFind: 5,
				MinNodesToFind:             100,
				PercentageOfNodesToFind:    tt.percentageOfNodesToScore,
			}
			if gotNumNodes := CalculateNumOfFeasibleNodesToFind(tt.numAllNodes); gotNumNodes != tt.wantNumNodes {
				t.Errorf("Scheduler.numFeasibleNodesToFind() = %v, want %v", gotNumNodes, tt.wantNumNodes)
			}
		})
	}
}

func TestSelectBestNodes(t *testing.T) {
	tests := []struct {
		name          string
		nodeScores    map[float64][]*api.NodeInfo
		count         int
		nodesInBinder map[string]int
		expected      []*api.NodeInfo
	}{
		{
			name:       "empty nodeScores returns empty",
			nodeScores: map[float64][]*api.NodeInfo{},
			count:      3,
			expected:   []*api.NodeInfo{},
		},
		{
			name: "count is zero returns empty",
			nodeScores: map[float64][]*api.NodeInfo{
				1.0: {{Name: "node1"}},
			},
			count:    0,
			expected: []*api.NodeInfo{},
		},
		{
			name: "no downgrade: nodeCount <= count, all nodes included in score order",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3"}},
				2.0: {{Name: "node2"}},
				1.0: {{Name: "node1"}},
			},
			count: 5,
			nodesInBinder: map[string]int{
				"node1": 1,
			},
			expected: []*api.NodeInfo{
				{Name: "node3"},
				{Name: "node2"},
				{Name: "node1"},
			},
		},
		{
			name: "no downgrade: nodeCount > count, binder empty, top N by score",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3"}},
				2.0: {{Name: "node2"}},
				1.0: {{Name: "node1"}},
			},
			count:         2,
			nodesInBinder: map[string]int{},
			expected: []*api.NodeInfo{
				{Name: "node3"},
				{Name: "node2"},
			},
		},
		{
			name: "downgrade: binder node skipped, lower-score non-binder selected instead",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3"}},
				2.0: {{Name: "node2_binder"}},
				1.0: {{Name: "node1"}},
			},
			count: 2,
			nodesInBinder: map[string]int{
				"node2_binder": 1,
			},
			expected: []*api.NodeInfo{
				{Name: "node3"},
				{Name: "node1"},
			},
		},
		{
			name: "downgrade: binder node at highest score skipped in favor of lower non-binder nodes",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3_binder"}},
				2.0: {{Name: "node2"}},
				1.0: {{Name: "node1"}},
			},
			count: 2,
			nodesInBinder: map[string]int{
				"node3_binder": 1,
			},
			expected: []*api.NodeInfo{
				{Name: "node2"},
				{Name: "node1"},
			},
		},
		{
			name: "downgrade: insufficient non-binder nodes, binder nodes as fallback at end",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3_binder"}},
				2.0: {{Name: "node2_binder"}},
				1.0: {{Name: "node1"}},
			},
			count: 2,
			nodesInBinder: map[string]int{
				"node3_binder": 1,
				"node2_binder": 1,
			},
			expected: []*api.NodeInfo{
				{Name: "node1"},
				{Name: "node3_binder"}, // node1 (score 1.0) + highest-score binder fallback (3.0)
			},
		},
		{
			name: "downgrade: all nodes in binder, no free nodes, all selected from binder in score order",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3"}},
				2.0: {{Name: "node2"}},
				1.0: {{Name: "node1"}},
			},
			count: 2,
			nodesInBinder: map[string]int{
				"node3": 1,
				"node2": 1,
				"node1": 1,
			},
			expected: []*api.NodeInfo{
				{Name: "node3"},
				{Name: "node2"},
			},
		},
		{
			name: "no downgrade: binder node with count=0 is treated as free",
			nodeScores: map[float64][]*api.NodeInfo{
				3.0: {{Name: "node3"}},
				2.0: {{Name: "node2_binder"}},
				1.0: {{Name: "node1"}},
			},
			count: 2,
			nodesInBinder: map[string]int{
				"node2_binder": 0,
			},
			expected: []*api.NodeInfo{
				{Name: "node3"},
				{Name: "node2_binder"},
			},
		},
		{
			name: "downgrade within same score tier: binder node skipped, free node at same score selected",
			nodeScores: map[float64][]*api.NodeInfo{
				2.0: {{Name: "node2_binder"}, {Name: "node2_free"}},
				1.0: {{Name: "node1"}},
			},
			count: 2,
			nodesInBinder: map[string]int{
				"node2_binder": 1,
			},
			expected: []*api.NodeInfo{
				{Name: "node2_free"},
				{Name: "node1"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := SelectBestNodes(tt.nodeScores, tt.count, tt.nodesInBinder)

			if len(result) != len(tt.expected) {
				t.Errorf("expected %d nodes, got %d", len(tt.expected), len(result))
				return
			}
			for i, node := range tt.expected {
				if result[i].Name != node.Name {
					t.Errorf("position %d: expected %s, got %s", i, node.Name, result[i].Name)
				}
			}
		})
	}
}

func TestGetHyperNodeList(t *testing.T) {
	testCases := []struct {
		name       string
		hyperNodes map[string]sets.Set[string]
		allNodes   map[string]*api.NodeInfo
		expected   map[string]sets.Set[string]
	}{
		{
			name: "Normal case",
			hyperNodes: map[string]sets.Set[string]{
				"hyperNode1": sets.New[string]("node1", "node2"),
				"hyperNode2": sets.New[string]("node3"),
			},
			allNodes: map[string]*api.NodeInfo{
				"node1": {Name: "node1"},
				"node2": {Name: "node2"},
				"node3": {Name: "node3"},
			},
			expected: map[string]sets.Set[string]{
				"hyperNode1": sets.New[string]("node1", "node2"),
				"hyperNode2": sets.New[string]("node3"),
			},
		},
		{
			name: "Missing nodes",
			hyperNodes: map[string]sets.Set[string]{
				"hyperNode1": sets.New[string]("node1", "node4"),
				"hyperNode2": sets.New[string]("node3"),
			},
			allNodes: map[string]*api.NodeInfo{
				"node1": {Name: "node1"},
				"node3": {Name: "node3"},
			},
			expected: map[string]sets.Set[string]{
				"hyperNode1": sets.New[string]("node1"),
				"hyperNode2": sets.New[string]("node3"),
			},
		},
		{
			name:       "Empty hyperNodes",
			hyperNodes: map[string]sets.Set[string]{},
			allNodes: map[string]*api.NodeInfo{
				"node1": {Name: "node1"},
				"node2": {Name: "node2"},
			},
			expected: map[string]sets.Set[string]{},
		},
		{
			name: "Empty allNodes",
			hyperNodes: map[string]sets.Set[string]{
				"hyperNode1": sets.New[string]("node1", "node2"),
			},
			allNodes: map[string]*api.NodeInfo{},
			expected: map[string]sets.Set[string]{
				"hyperNode1": {},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, nodesSet := GetRealNodesByHyperNode(tc.hyperNodes, tc.allNodes)
			assert.Equal(t, tc.expected, nodesSet)
		})
	}
}

func TestFindJobTaskNumOfHyperNode(t *testing.T) {
	testCases := []struct {
		name          string
		hyperNodeName string
		tasks         map[string]string
		hyperNodes    map[string][]*api.NodeInfo
		expectedRes   int
	}{
		{
			name:          "Normal case with matching tasks",
			hyperNodeName: "hyperNode1",
			tasks: map[string]string{
				"task1": "node1",
				"task2": "node2",
			},
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node3"},
				},
			},
			expectedRes: 1,
		},
		{
			name:          "No matching tasks case",
			hyperNodeName: "hyperNode1",
			tasks: map[string]string{
				"task1": "node4",
				"task2": "node5",
			},
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node3"},
				},
			},
			expectedRes: 0,
		},
		{
			name:          "Empty job tasks map case",
			hyperNodeName: "hyperNode1",
			tasks:         map[string]string{},
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node3"},
				},
			},
			expectedRes: 0,
		},
		{
			name:          "Empty nodes list for hyperNode case",
			hyperNodeName: "hyperNode2",
			tasks: map[string]string{
				"task1": "node1",
				"task2": "node2",
			},
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode2": {},
			},
			expectedRes: 0,
		},
		{
			name:          "Tasks with duplicate match in multiple hyperNodes",
			hyperNodeName: "hyperNode1",
			tasks: map[string]string{
				"task1": "node1",
			},
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
				},
				"hyperNode2": {
					{Name: "node1"},
				},
			},
			expectedRes: 1,
		},
	}

	job := &api.JobInfo{
		Name:     "test-job",
		PodGroup: &api.PodGroup{},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			job.Tasks = make(map[api.TaskID]*api.TaskInfo)
			for name, node := range tc.tasks {
				taskInfo := &api.TaskInfo{
					UID:  api.TaskID(name),
					Name: name,
					Job:  job.UID,
				}
				taskInfo.NodeName = node
				job.Tasks[taskInfo.UID] = taskInfo
			}
			result := FindJobTaskNumOfHyperNode(tc.hyperNodeName, job.Tasks, tc.hyperNodes)
			if result != tc.expectedRes {
				t.Errorf("Test case '%s' failed. Expected result: %d, but got: %d",
					tc.name, tc.expectedRes, result)
			}
		})
	}
}

func TestFindHyperNodeForNode(t *testing.T) {
	testCases := []struct {
		name                string
		nodeName            string
		hyperNodes          map[string][]*api.NodeInfo
		hyperNodesTiers     []int
		hyperNodesSetByTier map[int]sets.Set[string]
		expectedRes         string
	}{
		{
			name:     "Normal case with matching node",
			nodeName: "node1",
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node2"},
				},
				"hyperNode2": {
					{Name: "node3"},
					{Name: "node4"},
				},
			},
			hyperNodesTiers: []int{1, 2},
			hyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("hyperNode1", "hyperNode2"),
				2: sets.New[string]("hyperNode3", "hyperNode4"),
			},
			expectedRes: "hyperNode1",
		},
		{
			name:     "No matching node case",
			nodeName: "node5",
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node2"},
				},
				"hyperNode2": {
					{Name: "node3"},
					{Name: "node4"},
				},
			},
			hyperNodesTiers: []int{1, 2},
			hyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("hyperNode1", "hyperNode2"),
				2: sets.New[string]("hyperNode3", "hyperNode4"),
			},
			expectedRes: "",
		},
		{
			name:            "Empty hyperNodes map case",
			nodeName:        "node1",
			hyperNodes:      map[string][]*api.NodeInfo{},
			hyperNodesTiers: []int{1, 2},
			hyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("hyperNode1", "hyperNode2"),
				2: sets.New[string]("hyperNode3", "hyperNode4"),
			},
			expectedRes: "",
		},
		{
			name:     "Empty hyperNodesTiers case",
			nodeName: "node1",
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node2"},
				},
				"hyperNode2": {
					{Name: "node3"},
					{Name: "node4"},
				},
			},
			hyperNodesTiers: []int{},
			hyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("hyperNode1", "hyperNode2"),
				2: sets.New[string]("hyperNode3", "hyperNode4"),
			},
			expectedRes: "",
		},
		{
			name:     "hyperNodesSetByTier does not contain the tier",
			nodeName: "node1",
			hyperNodes: map[string][]*api.NodeInfo{
				"hyperNode1": {
					{Name: "node1"},
					{Name: "node2"},
				},
				"hyperNode2": {
					{Name: "node3"},
					{Name: "node4"},
				},
			},
			hyperNodesTiers: []int{3, 4},
			hyperNodesSetByTier: map[int]sets.Set[string]{
				1: sets.New[string]("hyperNode1", "hyperNode2"),
				2: sets.New[string]("hyperNode3", "hyperNode4"),
			},
			expectedRes: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := FindHyperNodeForNode(tc.nodeName, tc.hyperNodes, tc.hyperNodesTiers, tc.hyperNodesSetByTier)
			if result != tc.expectedRes {
				t.Errorf("Test case '%s' failed. Expected result: %s, but got: %s",
					tc.name, tc.expectedRes, result)
			}
		})
	}
}

func TestSelectBestHyperNodeAndScore(t *testing.T) {
	testCases := []struct {
		name            string
		hyperNodeScores map[float64][]string
		expectedNodes   []string
		expectedScore   float64
	}{
		{
			name:            "has no nodes",
			hyperNodeScores: map[float64][]string{},
			expectedNodes:   []string{},
			expectedScore:   0.0,
		},
		{
			name: "has only one node",
			hyperNodeScores: map[float64][]string{
				1.0: {"node1"},
			},
			expectedNodes: []string{"node1"},
			expectedScore: 1.0,
		},
		{
			name: "has multiple nodes with the same score",
			hyperNodeScores: map[float64][]string{
				1.0: {"node1", "node2"},
			},
			expectedNodes: []string{"node1", "node2"},
			expectedScore: 1.0,
		},
		{
			name: "has multiple nodes with varying scores",
			hyperNodeScores: map[float64][]string{
				1.0: {"node1"},
				2.0: {"node2"},
				3.0: {"node3"},
			},
			expectedNodes: []string{"node3"},
			expectedScore: 3.0,
		},
		{
			name: "has multiple nodes with different scores, but the highest score is shared among several nodes",
			hyperNodeScores: map[float64][]string{
				1.0: {"node1", "node2"},
				1.5: {"node3", "node4"},
				2.0: {"node5", "node6", "node7"},
			},
			expectedNodes: []string{"node5", "node6", "node7"},
			expectedScore: 2.0,
		},
	}
	oneOf := func(node string, nodes []string) bool {
		if len(nodes) == 0 && len(node) == 0 {
			return true
		}
		for _, v := range nodes {
			if node == v {
				return true
			}
		}
		return false
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, score := SelectBestHyperNodeAndScore(tc.hyperNodeScores)
			if !oneOf(result, tc.expectedNodes) {
				t.Errorf("Test case '%s' failed. Expected node: %#v, but got: %#v",
					tc.name, tc.expectedNodes, result)
			}
			if score != tc.expectedScore {
				t.Errorf("Test case '%s' failed. Expected node: %#v, but got: %#v",
					tc.name, tc.expectedScore, score)
			}
		})
	}
}

func TestFilterNodesByVictimResources(t *testing.T) {
	makeNode := func(name string, idleCPU float64, tasks ...*api.TaskInfo) *api.NodeInfo {
		n := &api.NodeInfo{
			Name:      name,
			Idle:      api.NewResource(api.BuildResourceList(fmt.Sprintf("%v", idleCPU), "0")),
			Releasing: api.EmptyResource(),
			Pipelined: api.EmptyResource(),
			Tasks:     map[api.TaskID]*api.TaskInfo{},
		}
		for _, task := range tasks {
			n.Tasks[task.UID] = task
		}
		return n
	}
	makeTask := func(uid string, cpu float64, preemptable bool) *api.TaskInfo {
		ti := &api.TaskInfo{
			UID:         api.TaskID(uid),
			Name:        uid,
			Resreq:      api.NewResource(api.BuildResourceList(fmt.Sprintf("%v", cpu), "0")),
			Preemptable: preemptable,
		}
		ti.Status = api.Running
		return ti
	}

	preemptor := &api.TaskInfo{
		UID:        "preemptor",
		Name:       "preemptor",
		InitResreq: api.NewResource(api.BuildResourceList("4", "0")),
	}
	filter := func(task *api.TaskInfo) bool { return task.Preemptable }

	nodeIdleFit := makeNode("idle-fit", 4)
	nodeFullNoVictim := makeNode("full-no-victim", 0, makeTask("t1", 4, false))
	nodeSmallVictim := makeNode("small-victim", 1, makeTask("t2", 2, true))
	nodeVictimFit := makeNode("victim-fit", 1, makeTask("t3", 3, true))
	nodeMultiVictimFit := makeNode("multi-victim-fit", 0, makeTask("t4", 2, true), makeTask("t5", 2, true))

	all := []*api.NodeInfo{nodeIdleFit, nodeFullNoVictim, nodeSmallVictim, nodeVictimFit, nodeMultiVictimFit}

	t.Run("filter keeps only nodes with enough idle or victim resources", func(t *testing.T) {
		got := FilterNodesByVictimResources(preemptor, all, filter)
		var names []string
		for _, n := range got {
			names = append(names, n.Name)
		}
		want := []string{"idle-fit", "victim-fit", "multi-victim-fit"}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("got %v, want %v", names, want)
		}
	})

	t.Run("nil filter treats all tasks as eligible", func(t *testing.T) {
		got := FilterNodesByVictimResources(preemptor, []*api.NodeInfo{nodeFullNoVictim}, nil)
		if len(got) != 1 || got[0].Name != "full-no-victim" {
			t.Fatalf("expected full-no-victim to be kept with nil filter, got %v", got)
		}
	})

	t.Run("nil guards", func(t *testing.T) {
		if got := FilterNodesByVictimResources(nil, all, filter); len(got) != 0 {
			t.Fatalf("expected nil/empty for nil preemptor, got %v", got)
		}
		if got := FilterNodesByVictimResources(&api.TaskInfo{}, all, filter); len(got) != 0 {
			t.Fatalf("expected nil/empty for nil InitResreq, got %v", got)
		}
		if got := FilterNodesByVictimResources(preemptor, nil, filter); len(got) != 0 {
			t.Fatalf("expected nil/empty for empty nodes, got %v", got)
		}
		nodeWithNilTask := makeNode("nil-task", 1, makeTask("t6", 3, true))
		nodeWithNilTask.Tasks["nil"] = nil
		got := FilterNodesByVictimResources(preemptor, []*api.NodeInfo{nil, nodeWithNilTask}, filter)
		if len(got) != 1 || got[0].Name != "nil-task" {
			t.Fatalf("expected nil-task to be kept safely, got %v", got)
		}
	})
}
