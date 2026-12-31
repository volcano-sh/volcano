/*
Copyright 2021 The Volcano Authors.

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

package helpers

import (
	"testing"
	"testing/synctest"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/volcano/pkg/scheduler/api"
)

func TestCompareTask(t *testing.T) {
	createTime := time.Now()
	items := []struct {
		lv     *api.TaskInfo
		rv     *api.TaskInfo
		expect bool
	}{
		{
			generateTaskInfo("prod-worker-21", createTime, "pod-1"),
			generateTaskInfo("prod-worker-1", createTime, "pod-2"),
			false,
		},
		{
			generateTaskInfo("prod-worker-0", createTime, "pod-1"),
			generateTaskInfo("prod-worker-3", createTime, "pod-2"),
			true,
		},
		{
			generateTaskInfo("prod-worker", createTime, "pod-1"),
			generateTaskInfo("prod-worker-3", createTime.Add(time.Hour), "pod-2"),
			true,
		},
		{
			generateTaskInfo("prod-worker", createTime, "pod-1"),
			generateTaskInfo("prod-worker-3", createTime.Add(-time.Hour), "pod-2"),
			false,
		},
		{
			generateTaskInfo("prod-worker", createTime, "pod-1"),
			generateTaskInfo("prod-worker-3", createTime, "pod-2"),
			true,
		},
		{
			generateTaskInfo("prod-worker", createTime, "pod-2"),
			generateTaskInfo("prod-worker-3", createTime, "pod-1"),
			false,
		},
	}

	for i, item := range items {
		if value := CompareTask(item.lv, item.rv); value != item.expect {
			t.Errorf("case %d: expected: %v, got %v", i, item.expect, value)
		}
	}
}

func generateTaskInfo(name string, createTime time.Time, uid api.TaskID) *api.TaskInfo {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.Time{Time: createTime},
		},
	}
	return &api.TaskInfo{
		Name: name,
		UID:  uid,
		Pod:  pod,
	}
}

func TestGetTasklndexUnderJobFunc(t *testing.T) {
	namespace := "test"
	testCases := []struct {
		Name     string
		TaskName string
		Job      *batch.Job
		Expect   int
	}{
		{
			Name:     "GetTasklndexUnderJob1",
			TaskName: "task1",
			Job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "job1",
					Namespace: namespace,
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
						{
							Name:     "task2",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
					},
				},
			},
			Expect: 0,
		},
		{
			Name:     "GetTasklndexUnderJob2",
			TaskName: "task2",
			Job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "job1",
					Namespace: namespace,
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
						{
							Name:     "task2",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
					},
				},
			},
			Expect: 1,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.Name, func(t *testing.T) {
			index := GetTaskIndexUnderJob(testCase.TaskName, testCase.Job)
			if index != testCase.Expect {
				t.Errorf("GetTasklndexUnderJobFunc(%s) = %d, expect %d", testCase.TaskName, index, testCase.Expect)
			}
		})
	}
}

func TestGetPodsNameUnderTaskFunc(t *testing.T) {
	namespace := "test"
	testCases := []struct {
		Name     string
		TaskName string
		Job      *batch.Job
		Expect   []string
	}{
		{
			Name:     "GetTasklndexUnderJob1",
			TaskName: "task1",
			Job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "job1",
					Namespace: namespace,
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods1",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
						{
							Name:     "task2",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods2",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
					},
				},
			},
			Expect: []string{"job1-task1-0", "job1-task1-1"},
		},
		{
			Name:     "GetTasklndexUnderJob2",
			TaskName: "task2",
			Job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "job1",
					Namespace: namespace,
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods1",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
						{
							Name:     "task2",
							Replicas: 2,
							Template: v1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "pods2",
									Namespace: namespace,
								},
								Spec: v1.PodSpec{
									Containers: []v1.Container{
										{
											Name: "Containers",
										},
									},
								},
							},
						},
					},
				},
			},
			Expect: []string{"job1-task2-0", "job1-task2-1"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.Name, func(t *testing.T) {
			pods := GetPodsNameUnderTask(testCase.TaskName, testCase.Job)
			for _, pod := range pods {
				if !contains(testCase.Expect, pod) {
					t.Errorf("Test case failed: %s, expect: %v, got: %v", testCase.Name, testCase.Expect, pods)
				}
			}
		})
	}
}

func contains(s []string, e string) bool {
	for _, a := range s {
		if a == e {
			return true
		}
	}
	return false
}

func TestGetTaskIndexOfPod(t *testing.T) {
	testCases := []struct {
		name      string
		pod       *v1.Pod
		expected  int
		expectErr bool
	}{
		{
			name: "valid task index should return correct value",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Labels: map[string]string{
						"volcano.sh/task-index": "0",
					},
				},
			},
			expected:  0,
			expectErr: false,
		},
		{
			name: "missing task index label should return error",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-pod",
					Labels: map[string]string{},
				},
			},
			expected:  -1,
			expectErr: true,
		},
		{
			name: "invalid task index format should return error",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Labels: map[string]string{
						"volcano.sh/task-index": "invalid",
					},
				},
			},
			expected:  -1,
			expectErr: true,
		},
		{
			name: "negative task index should be valid",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Labels: map[string]string{
						"volcano.sh/task-index": "-1",
					},
				},
			},
			expected:  -1,
			expectErr: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			taskIndex, err := GetTaskIndexOfPod(tc.pod)

			if tc.expectErr {
				if err == nil {
					t.Errorf("expected error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if taskIndex != tc.expected {
					t.Errorf("expected task index %d, got %d", tc.expected, taskIndex)
				}
			}
		})
	}
}

// TestGetTaskReplicasUnderJob tests the GetTaskReplicasUnderJob function
func TestGetTaskReplicasUnderJob(t *testing.T) {
	testCases := []struct {
		name     string
		taskName string
		job      *batch.Job
		expected int32
	}{
		{
			name:     "should return correct replicas for existing task",
			taskName: "task1",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 3,
							Template: v1.PodTemplateSpec{},
						},
						{
							Name:     "task2",
							Replicas: 5,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 3,
		},
		{
			name:     "should return correct replicas for task with zero replicas",
			taskName: "task2",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 3,
							Template: v1.PodTemplateSpec{},
						},
						{
							Name:     "task2",
							Replicas: 0,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 0,
		},
		{
			name:     "should return zero for non-existent task",
			taskName: "non-existent-task",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 3,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 0,
		},
		{
			name:     "should return zero for empty task list",
			taskName: "any-task",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{},
				},
			},
			expected: 0,
		},
		{
			name:     "should return correct replicas for task with large replica count",
			taskName: "large-task",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "large-task",
							Replicas: 1000,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 1000,
		},
		{
			name:     "should return zero for case-sensitive task name mismatch",
			taskName: "TASK1",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task1",
							Replicas: 3,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 0,
		},
		{
			name:     "should return correct replicas for task with special characters in name",
			taskName: "task-with-dash",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "task-with-dash",
							Replicas: 7,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 7,
		},
		{
			name:     "should return correct replicas for task in multi-task job",
			taskName: "middle-task",
			job: &batch.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-job",
					Namespace: "default",
				},
				Spec: batch.JobSpec{
					Tasks: []batch.TaskSpec{
						{
							Name:     "first-task",
							Replicas: 2,
							Template: v1.PodTemplateSpec{},
						},
						{
							Name:     "middle-task",
							Replicas: 4,
							Template: v1.PodTemplateSpec{},
						},
						{
							Name:     "last-task",
							Replicas: 6,
							Template: v1.PodTemplateSpec{},
						},
					},
				},
			},
			expected: 4,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GetTaskReplicasUnderJob(tc.taskName, tc.job)

			if result != tc.expected {
				t.Errorf("expected replicas %d for task '%s', but got %d",
					tc.expected, tc.taskName, result)
			}
		})
	}
}

func TestIsOutOfSyncPod(t *testing.T) {
	testCases := []struct {
		name     string
		pod      *v1.Pod
		expected bool
	}{
		{
			name: "pod with out-of-sync annotation should return true",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						OutOfSyncKey: "true",
					},
				},
			},
			expected: true,
		},
		{
			name: "pod without out-of-sync annotation should return false",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						"other-key": "value",
					},
				},
			},
			expected: false,
		},
		{
			name: "pod with no annotations should return false",
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := IsOutOfSyncPod(tc.pod)

			if result != tc.expected {
				t.Errorf("expected IsOutOfSyncPod to return %v, got %v", tc.expected, result)
			}
		})
	}
}

func TestOutOfSyncJSONPatch(t *testing.T) {
	testCases := []struct {
		name     string
		expected string
	}{
		{
			name:     "should generate valid JSON patch for out-of-sync annotation",
			expected: `[{"op":"test","path":"/metadata/uid","value":"pod-uid"},{"op":"add","path":"/metadata/annotations/volcano.sh~1controller-out-of-sync","value":"true"}]`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := OutOfSyncJSONPatch("pod-uid")
			resultStr := string(result)

			if resultStr != tc.expected {
				t.Errorf("expected JSON patch %q, got %q", tc.expected, resultStr)
			}
		})
	}
}

func TestSplitTaskNames(t *testing.T) {
	testCases := []struct {
		name     string
		value    string
		expected []string
	}{
		{name: "single name", value: "worker", expected: []string{"worker"}},
		{name: "comma separated names keep order", value: "worker,worker-0,worker-1", expected: []string{"worker", "worker-0", "worker-1"}},
		{name: "empty value", value: "", expected: []string{}},
		{name: "only commas", value: ",,", expected: []string{}},
		{name: "trailing comma", value: "worker,", expected: []string{"worker"}},
		{name: "spaces are trimmed", value: " worker , worker-0 ", expected: []string{"worker", "worker-0"}},
	}

	for index, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := SplitTaskNames(tc.value)
			if len(actual) != len(tc.expected) {
				t.Fatalf("Case %d (%s): expected %v, but got %v", index, tc.name, tc.expected, actual)
			}
			for i := range actual {
				if actual[i] != tc.expected[i] {
					t.Errorf("Case %d (%s): expected %v, but got %v", index, tc.name, tc.expected, actual)
					break
				}
			}
		})
	}
}

func TestResolveWorkerNames(t *testing.T) {
	testCases := []struct {
		name     string
		worker   string
		workers  string
		expected []string
	}{
		{name: "neither set falls back to caller default", worker: "", workers: "", expected: nil},
		{name: "single worker name", worker: "worker", workers: "", expected: []string{"worker"}},
		{name: "workers list keeps order", worker: "", workers: "worker-1,worker-0,worker", expected: []string{"worker-1", "worker-0", "worker"}},
		{name: "workers takes precedence over worker", worker: "worker", workers: "worker-0,worker", expected: []string{"worker-0", "worker"}},
		{name: "duplicates keep first occurrence only", worker: "", workers: "a, a,b,a", expected: []string{"a", "b"}},
	}

	for index, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := ResolveWorkerNames(tc.worker, tc.workers)
			if len(actual) != len(tc.expected) {
				t.Fatalf("Case %d (%s): expected %v, but got %v", index, tc.name, tc.expected, actual)
			}
			for i := range actual {
				if actual[i] != tc.expected[i] {
					t.Errorf("Case %d (%s): expected %v, but got %v", index, tc.name, tc.expected, actual)
					break
				}
			}
		})
	}
}

func TestGenRandomStr(t *testing.T) {
	// The clock doesn't move inside the bubble, so both calls see the same time.
	synctest.Test(t, func(t *testing.T) {
		first, second := GenRandomStr(12), GenRandomStr(12)
		if len(first) != 12 || len(second) != 12 {
			t.Errorf("expected strings of length 12, but got %q and %q", first, second)
		}
		if first == second {
			t.Errorf("expected different strings at the same instant, but got %q twice", first)
		}
	})
}
