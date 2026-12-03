/*
Copyright 2025 The Volcano Authors.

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

package extender

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
)

func TestMaxBodySizeLimit2(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		response := strings.Repeat("a", maxBodySize+1)
		w.Write([]byte(`{"padding":"` + response + `"}`))
	}))
	defer server.Close()

	plugin := &extenderPlugin{
		client: http.Client{},
		config: &extenderConfig{
			urlPrefix: server.URL,
		},
	}

	var result map[string]interface{}
	err := plugin.send("test", &PredicateRequest{Task: &api.TaskInfo{}, Node: &api.NodeInfo{}}, &result)

	if err == nil {
		t.Error("Expected error due to request body size limit, but got nil")
	} else if !strings.Contains(err.Error(), "http: request body too large") {
		t.Errorf("Expected 'http: request body too large' error, got: %v", err)
	}
}

func TestIsInterested(t *testing.T) {
	tests := []struct {
		name             string
		managedResources []string
		pod              *corev1.Pod
		expected         bool
	}{
		{
			name:             "empty managed resources - should return true",
			managedResources: []string{},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"cpu": resource.MustParse("100m"),
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "container has managed resource in requests",
			managedResources: []string{"nvidia.com/gpu"},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"cpu":            resource.MustParse("100m"),
									"nvidia.com/gpu": resource.MustParse("1"),
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "container has managed resource in limits",
			managedResources: []string{"nvidia.com/gpu"},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu": resource.MustParse("1"),
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "init container has managed resource",
			managedResources: []string{"nvidia.com/gpu"},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"cpu": resource.MustParse("100m"),
								},
							},
						},
					},
					InitContainers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"nvidia.com/gpu": resource.MustParse("1"),
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "no managed resources in containers",
			managedResources: []string{"nvidia.com/gpu"},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"cpu":    resource.MustParse("100m"),
									"memory": resource.MustParse("128Mi"),
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name:             "multiple managed resources - one match",
			managedResources: []string{"nvidia.com/gpu", "amd.com/gpu"},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"cpu":         resource.MustParse("100m"),
									"amd.com/gpu": resource.MustParse("1"),
								},
							},
						},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &extenderPlugin{
				config: &extenderConfig{
					managedResources: sets.New[string](tt.managedResources...),
				},
			}

			task := &api.TaskInfo{
				Pod: tt.pod,
			}

			result := plugin.IsInterested(task)
			if result != tt.expected {
				t.Errorf("IsInterested() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestHasManagedResources(t *testing.T) {
	tests := []struct {
		name             string
		managedResources []string
		containers       []corev1.Container
		expected         bool
	}{
		{
			name:             "no containers",
			managedResources: []string{"nvidia.com/gpu"},
			containers:       []corev1.Container{},
			expected:         false,
		},
		{
			name:             "container with managed resource in requests",
			managedResources: []string{"nvidia.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "container with managed resource in limits",
			managedResources: []string{"nvidia.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "container with managed resource in both requests and limits",
			managedResources: []string{"nvidia.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
						Limits: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "multiple containers - one has managed resource",
			managedResources: []string{"nvidia.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"cpu": resource.MustParse("100m"),
						},
					},
				},
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
			expected: true,
		},
		{
			name:             "container with no managed resources",
			managedResources: []string{"nvidia.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("100m"),
							"memory": resource.MustParse("128Mi"),
						},
					},
				},
			},
			expected: false,
		},
		{
			name:             "empty resource requirements",
			managedResources: []string{"nvidia.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{},
				},
			},
			expected: false,
		},
		{
			name:             "multiple managed resources - partial match",
			managedResources: []string{"nvidia.com/gpu", "amd.com/gpu"},
			containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
							"intel.com/gpu":  resource.MustParse("1"), // not managed
						},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &extenderPlugin{
				config: &extenderConfig{
					managedResources: sets.New[string](tt.managedResources...),
				},
			}

			result := plugin.hasManagedResources(tt.containers)
			if result != tt.expected {
				t.Errorf("hasManagedResources() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestHasResourcesInList(t *testing.T) {
	tests := []struct {
		name             string
		managedResources []string
		resources        corev1.ResourceList
		expected         bool
	}{
		{
			name:             "empty resource list",
			managedResources: []string{"nvidia.com/gpu"},
			resources:        corev1.ResourceList{},
			expected:         false,
		},
		{
			name:             "nil resource list",
			managedResources: []string{"nvidia.com/gpu"},
			resources:        nil,
			expected:         false,
		},
		{
			name:             "resource list contains managed resource",
			managedResources: []string{"nvidia.com/gpu"},
			resources: corev1.ResourceList{
				"cpu":            resource.MustParse("100m"),
				"nvidia.com/gpu": resource.MustParse("1"),
			},
			expected: true,
		},
		{
			name:             "resource list contains no managed resources",
			managedResources: []string{"nvidia.com/gpu"},
			resources: corev1.ResourceList{
				"cpu":    resource.MustParse("100m"),
				"memory": resource.MustParse("128Mi"),
			},
			expected: false,
		},
		{
			name:             "resource list contains multiple managed resources",
			managedResources: []string{"nvidia.com/gpu", "amd.com/gpu"},
			resources: corev1.ResourceList{
				"cpu":            resource.MustParse("100m"),
				"nvidia.com/gpu": resource.MustParse("1"),
				"amd.com/gpu":    resource.MustParse("1"),
			},
			expected: true,
		},
		{
			name:             "resource list contains one of multiple managed resources",
			managedResources: []string{"nvidia.com/gpu", "amd.com/gpu"},
			resources: corev1.ResourceList{
				"cpu":         resource.MustParse("100m"),
				"amd.com/gpu": resource.MustParse("1"),
			},
			expected: true,
		},
		{
			name:             "empty managed resources - should return false",
			managedResources: []string{},
			resources: corev1.ResourceList{
				"cpu":            resource.MustParse("100m"),
				"nvidia.com/gpu": resource.MustParse("1"),
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &extenderPlugin{
				config: &extenderConfig{
					managedResources: sets.New[string](tt.managedResources...),
				},
			}

			result := plugin.hasResourcesInList(tt.resources)
			if result != tt.expected {
				t.Errorf("hasResourcesInList() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestBatchPredicateConfigParsing(t *testing.T) {
	cfg := parseExtenderConfig(framework.Arguments{
		"extender.urlPrefix":          "http://127.0.0.1",
		"extender.batchPredicateVerb": "batchPredicate",
	})
	if cfg.batchPredicateVerb != "batchPredicate" {
		t.Errorf("expected batchPredicateVerb to be parsed, got %q", cfg.batchPredicateVerb)
	}

	cfg = parseExtenderConfig(framework.Arguments{})
	if cfg.batchPredicateVerb != "" {
		t.Errorf("expected empty batchPredicateVerb when not configured, got %q", cfg.batchPredicateVerb)
	}
}

func TestBatchPredicate(t *testing.T) {
	task := &api.TaskInfo{Namespace: "ns", Name: "task"}
	nodes := []*api.NodeInfo{{Name: "node1"}, {Name: "node2"}, {Name: "node3"}}
	managedGPU := sets.New[string]("nvidia.com/gpu")

	newPlugin := func(server *httptest.Server, ignorable bool, managed sets.Set[string]) *extenderPlugin {
		return &extenderPlugin{
			client: http.Client{},
			config: &extenderConfig{
				urlPrefix:          server.URL,
				batchPredicateVerb: "batchPredicate",
				ignorable:          ignorable,
				managedResources:   managed,
			},
		}
	}

	t.Run("survivors are recorded and dropped nodes get the default rejection status", func(t *testing.T) {
		var gotNodes int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := &BatchPredicateRequest{}
			if err := json.NewDecoder(r.Body).Decode(req); err != nil {
				t.Errorf("failed to decode request: %v", err)
			}
			gotNodes = len(req.Nodes)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"nodeNames":["node2","node3"],"nodeStatus":{}}`)
		}))
		defer server.Close()

		survivors, statusByNode, err := newPlugin(server, false, nil).batchPredicate(task, nodes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotNodes != len(nodes) {
			t.Errorf("expected extender to receive %d nodes, got %d", len(nodes), gotNodes)
		}
		if len(survivors) != 2 || survivors[0].Name != "node2" || survivors[1].Name != "node3" {
			t.Fatalf("unexpected survivors: %v", survivors)
		}
		statuses := statusByNode["node1"]
		if len(statuses) != 1 {
			t.Fatalf("expected one status for node1, got %v", statuses)
		}
		if statuses[0].Plugin != PluginName || statuses[0].Code != api.Error {
			t.Errorf("unexpected status: %+v", statuses[0])
		}
	})

	t.Run("nodeStatus entries keep reason and get plugin stamped", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"nodeNames":["node2"],"nodeStatus":{"node1":[{"Code":3,"Reason":"insufficient pooled vgpu","Plugin":""}]}}`)
		}))
		defer server.Close()

		survivors, statusByNode, err := newPlugin(server, false, nil).batchPredicate(task, nodes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(survivors) != 1 || survivors[0].Name != "node2" {
			t.Fatalf("unexpected survivors: %v", survivors)
		}
		statuses := statusByNode["node1"]
		if len(statuses) != 1 || statuses[0].Plugin != PluginName || statuses[0].Reason != "insufficient pooled vgpu" {
			t.Fatalf("unexpected status for node1: %+v", statuses)
		}
	})

	t.Run("dropped nodes without status get a default rejection record", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"nodeNames":["nodeX","node2"],"nodeStatus":{}}`)
		}))
		defer server.Close()

		survivors, statusByNode, err := newPlugin(server, false, nil).batchPredicate(task, nodes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(survivors) != 1 || survivors[0].Name != "node2" {
			t.Fatalf("unknown node name must be dropped, got %v", survivors)
		}
		for _, nodeName := range []string{"node1", "node3"} {
			statuses := statusByNode[nodeName]
			if len(statuses) != 1 || statuses[0].Plugin != PluginName {
				t.Fatalf("expected default rejection status for %s, got %+v", nodeName, statuses)
			}
		}
	})

	t.Run("http failure is fatal when not ignorable", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		survivors, _, err := newPlugin(server, false, nil).batchPredicate(task, nodes)
		if err == nil {
			t.Fatal("expected error for non-ignorable extender failure")
		}
		if survivors != nil {
			t.Fatalf("survivors must be nil on whole-batch failure, got %v", survivors)
		}
	})

	t.Run("http failure passes all nodes when ignorable", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		survivors, statusByNode, err := newPlugin(server, true, nil).batchPredicate(task, nodes)
		if err != nil {
			t.Fatalf("ignorable extender failure must not surface an error: %v", err)
		}
		if len(survivors) != len(nodes) || statusByNode != nil {
			t.Fatalf("ignorable extender failure must pass all nodes, got %v / %v", survivors, statusByNode)
		}
	})

	t.Run("uninterested tasks bypass the extender", func(t *testing.T) {
		handlerInvoked := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlerInvoked = true
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"nodeNames":[],"nodeStatus":{}}`)
		}))
		defer server.Close()

		// The task requests no managed resource, so the extender must not be called.
		uninterestedTask := &api.TaskInfo{Namespace: "ns", Name: "task", Pod: &corev1.Pod{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{"cpu": resource.MustParse("1")},
						},
					},
				},
			},
		}}

		survivors, statusByNode, err := newPlugin(server, false, managedGPU).batchPredicate(uninterestedTask, nodes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if handlerInvoked {
			t.Error("extender must not be called for uninterested tasks")
		}
		if len(survivors) != len(nodes) || statusByNode != nil {
			t.Fatalf("uninterested tasks must pass all nodes, got %v / %v", survivors, statusByNode)
		}
	})
}
