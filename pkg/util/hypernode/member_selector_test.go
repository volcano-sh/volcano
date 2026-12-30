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

package hypernode

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
)

func TestGetMembers(t *testing.T) {
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", Labels: map[string]string{"role": "worker"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "worker-2", Labels: map[string]string{"role": "worker"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-1", Labels: map[string]string{"role": "control-plane"}}},
	}
	tests := []struct {
		name     string
		selector topologyv1alpha1.MemberSelector
		want     sets.Set[string]
	}{
		{name: "exact", selector: topologyv1alpha1.MemberSelector{ExactMatch: &topologyv1alpha1.ExactMatch{Name: "worker-1"}}, want: sets.New("worker-1")},
		{name: "regex", selector: topologyv1alpha1.MemberSelector{RegexMatch: &topologyv1alpha1.RegexMatch{Pattern: `^worker-`}}, want: sets.New("worker-1", "worker-2")},
		{name: "invalid regex", selector: topologyv1alpha1.MemberSelector{RegexMatch: &topologyv1alpha1.RegexMatch{Pattern: `[`}}, want: sets.New[string]()},
		{name: "label", selector: topologyv1alpha1.MemberSelector{LabelMatch: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}}}, want: sets.New("worker-1", "worker-2")},
		{name: "empty label", selector: topologyv1alpha1.MemberSelector{LabelMatch: &metav1.LabelSelector{}}, want: sets.New[string]()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := GetMembers(test.selector, nodes); !got.Equal(test.want) {
				t.Fatalf("GetMembers() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestResolveNodes(t *testing.T) {
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"rack": "a"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-2", Labels: map[string]string{"rack": "a"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-3", Labels: map[string]string{"rack": "b"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-4"}},
	}
	nodeMember := func(name string) topologyv1alpha1.MemberSpec {
		return topologyv1alpha1.MemberSpec{
			Type:     topologyv1alpha1.MemberTypeNode,
			Selector: topologyv1alpha1.MemberSelector{ExactMatch: &topologyv1alpha1.ExactMatch{Name: name}},
		}
	}
	hyperNodeMember := func(name string) topologyv1alpha1.MemberSpec {
		return topologyv1alpha1.MemberSpec{
			Type:     topologyv1alpha1.MemberTypeHyperNode,
			Selector: topologyv1alpha1.MemberSelector{ExactMatch: &topologyv1alpha1.ExactMatch{Name: name}},
		}
	}
	hyperNode := func(name string, members ...topologyv1alpha1.MemberSpec) *topologyv1alpha1.HyperNode {
		return &topologyv1alpha1.HyperNode{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       topologyv1alpha1.HyperNodeSpec{Members: members},
		}
	}

	tests := []struct {
		name       string
		hyperNodes []*topologyv1alpha1.HyperNode
		target     string
		want       sets.Set[string]
	}{
		{
			name:       "node members",
			hyperNodes: []*topologyv1alpha1.HyperNode{hyperNode("rack-a", nodeMember("node-1"), nodeMember("node-2"))},
			target:     "rack-a",
			want:       sets.New("node-1", "node-2"),
		},
		{
			name: "hypernode member resolves to its nodes",
			hyperNodes: []*topologyv1alpha1.HyperNode{
				hyperNode("rack-a", nodeMember("node-1"), nodeMember("node-2")),
				hyperNode("spine", hyperNodeMember("rack-a")),
			},
			target: "spine",
			want:   sets.New("node-1", "node-2"),
		},
		{
			name: "three tiers",
			hyperNodes: []*topologyv1alpha1.HyperNode{
				hyperNode("rack-a", nodeMember("node-1"), nodeMember("node-2")),
				hyperNode("pod", hyperNodeMember("rack-a")),
				hyperNode("spine", hyperNodeMember("pod")),
			},
			target: "spine",
			want:   sets.New("node-1", "node-2"),
		},
		{
			name: "overlapping hypernode members are counted once",
			hyperNodes: []*topologyv1alpha1.HyperNode{
				hyperNode("rack-a", nodeMember("node-1"), nodeMember("node-2")),
				hyperNode("rack-b", nodeMember("node-2"), nodeMember("node-3")),
				hyperNode("spine", hyperNodeMember("rack-a"), hyperNodeMember("rack-b")),
			},
			target: "spine",
			want:   sets.New("node-1", "node-2", "node-3"),
		},
		{
			name: "node and hypernode members",
			hyperNodes: []*topologyv1alpha1.HyperNode{
				hyperNode("rack-a", nodeMember("node-1")),
				hyperNode("spine", hyperNodeMember("rack-a"), nodeMember("node-4")),
			},
			target: "spine",
			want:   sets.New("node-1", "node-4"),
		},
		{
			name:       "missing hypernode member",
			hyperNodes: []*topologyv1alpha1.HyperNode{hyperNode("spine", hyperNodeMember("rack-x"))},
			target:     "spine",
			want:       sets.New[string](),
		},
		{
			name: "cycle skips only the cyclic member",
			hyperNodes: []*topologyv1alpha1.HyperNode{
				hyperNode("a", hyperNodeMember("b"), nodeMember("node-1")),
				hyperNode("b", hyperNodeMember("a"), nodeMember("node-2")),
			},
			target: "a",
			want:   sets.New("node-1", "node-2"),
		},
		{
			name:       "self reference",
			hyperNodes: []*topologyv1alpha1.HyperNode{hyperNode("a", hyperNodeMember("a"), nodeMember("node-1"))},
			target:     "a",
			want:       sets.New("node-1"),
		},
		{
			name: "hypernode members only support exact match",
			hyperNodes: []*topologyv1alpha1.HyperNode{
				hyperNode("spine",
					topologyv1alpha1.MemberSpec{
						Type:     topologyv1alpha1.MemberTypeHyperNode,
						Selector: topologyv1alpha1.MemberSelector{RegexMatch: &topologyv1alpha1.RegexMatch{Pattern: "^node-"}},
					},
					topologyv1alpha1.MemberSpec{
						Type:     topologyv1alpha1.MemberTypeHyperNode,
						Selector: topologyv1alpha1.MemberSelector{LabelMatch: &metav1.LabelSelector{MatchLabels: map[string]string{"rack": "a"}}},
					},
				),
			},
			target: "spine",
			want:   sets.New[string](),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hyperNodes := make(map[string]*topologyv1alpha1.HyperNode, len(test.hyperNodes))
			for _, hn := range test.hyperNodes {
				hyperNodes[hn.Name] = hn
			}
			getHyperNode := func(name string) (*topologyv1alpha1.HyperNode, error) {
				hn, ok := hyperNodes[name]
				if !ok {
					return nil, apierrors.NewNotFound(topologyv1alpha1.Resource("hypernodes"), name)
				}
				return hn, nil
			}

			if got := ResolveNodes(hyperNodes[test.target], getHyperNode, nodes); !got.Equal(test.want) {
				t.Fatalf("ResolveNodes() = %v, want %v", sets.List(got), sets.List(test.want))
			}
		})
	}
}
