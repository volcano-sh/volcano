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

package framework_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	schedulingv1k8s "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestBuildVictimsPriorityQueueJobTieBreaksWithTaskOrder(t *testing.T) {
	trueValue := true
	plugins := map[string]framework.PluginBuilder{priority.PluginName: priority.New}
	highPri, lowPri := int32(100), int32(1)
	queueQ1 := util.BuildQueue("q1", 1, nil)
	nodeN1 := util.BuildNode("n1", api.BuildResourceList("10", "10Gi", []api.ScalarResource{{Name: "pods", Value: "20"}}...), nil)
	pgHigh := util.BuildPodGroup("pg-high", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning)
	pgLow := util.BuildPodGroup("pg-low", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning)
	pgHigh.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
	pgLow.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	pgPreemptor := util.BuildPodGroup("pg-preemptor", "ns1", "q1", 1, nil, schedulingv1.PodGroupPending)
	pHigh := util.BuildPodWithPriority("ns1", "p-high", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg-high", nil, nil, &highPri)
	pLow := util.BuildPodWithPriority("ns1", "p-low", "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), "pg-low", nil, nil, &lowPri)
	pPreemptor := util.BuildPodWithPriority("ns1", "p-preemptor", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "pg-preemptor", nil, nil, &highPri)

	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{{
			Name:             priority.PluginName,
			EnabledJobOrder:  &trueValue,
			EnabledTaskOrder: &trueValue,
		}},
	}}

	findTask := func(ssn *framework.Session, podName string) *api.TaskInfo {
		for _, job := range ssn.Jobs {
			for _, task := range job.Tasks {
				if task.Name == podName {
					return task
				}
			}
		}
		return nil
	}

	baseTestStruct := func() uthelper.TestCommonStruct {
		return uthelper.TestCommonStruct{
			Plugins: plugins,
			Queues:  []*schedulingv1.Queue{queueQ1.DeepCopy()},
			Nodes:   []*v1.Node{nodeN1.DeepCopy()},
			PodGroups: []*schedulingv1.PodGroup{
				pgHigh.DeepCopy(),
				pgLow.DeepCopy(),
			},
			Pods: []*v1.Pod{
				pHigh.DeepCopy(),
				pLow.DeepCopy(),
			},
		}
	}

	t.Run("preemptor job found", func(t *testing.T) {
		tc := baseTestStruct()
		tc.PodGroups = append(tc.PodGroups, pgPreemptor.DeepCopy())
		tc.Pods = append(tc.Pods, pPreemptor.DeepCopy())
		ssn := tc.RegisterSession(tiers, nil)
		defer tc.Close()

		high := findTask(ssn, "p-high")
		low := findTask(ssn, "p-low")
		preemptor := findTask(ssn, "p-preemptor")
		assert.NotNil(t, high)
		assert.NotNil(t, low)
		assert.NotNil(t, preemptor)
		highJob := ssn.Jobs[high.Job]
		lowJob := ssn.Jobs[low.Job]
		assert.Equal(t, 0, ssn.JobOrderCompareFn(highJob, lowJob))

		victims := []*api.TaskInfo{high, low}
		pq := ssn.BuildVictimsPriorityQueue(victims, preemptor)
		first := pq.Pop().(*api.TaskInfo)
		assert.Equal(t, "p-low", first.Name)
	})

	t.Run("preemptor job missing", func(t *testing.T) {
		tc := baseTestStruct()
		ssn := tc.RegisterSession(tiers, nil)
		defer tc.Close()

		high := findTask(ssn, "p-high")
		low := findTask(ssn, "p-low")
		assert.NotNil(t, high)
		assert.NotNil(t, low)
		highJob := ssn.Jobs[high.Job]
		lowJob := ssn.Jobs[low.Job]
		assert.Equal(t, 0, ssn.JobOrderCompareFn(highJob, lowJob))

		victims := []*api.TaskInfo{high, low}
		pq := ssn.BuildVictimsPriorityQueue(victims, &api.TaskInfo{Job: api.JobID("missing")})
		first := pq.Pop().(*api.TaskInfo)
		assert.Equal(t, "p-low", first.Name)
	})
}

func TestBuildVictimsPriorityQueueJobExecutionTime(t *testing.T) {
	trueValue := true
	plugins := map[string]framework.PluginBuilder{priority.PluginName: priority.New}
	tiers := []conf.Tier{{
		Plugins: []conf.PluginOption{{
			Name:             priority.PluginName,
			EnabledJobOrder:  &trueValue,
			EnabledTaskOrder: &trueValue,
		}},
	}}

	queueQ1 := util.BuildQueue("q1", 1, nil)
	nodeN1 := util.BuildNode("n1", api.BuildResourceList("20", "20Gi", []api.ScalarResource{{Name: "pods", Value: "20"}}...), nil)
	highPriVal, lowPriVal := int32(100), int32(10)
	pcHigh := &schedulingv1k8s.PriorityClass{
		ObjectMeta: metav1.ObjectMeta{Name: "pc-high"},
		Value:      highPriVal,
	}
	pcLow := &schedulingv1k8s.PriorityClass{
		ObjectMeta: metav1.ObjectMeta{Name: "pc-low"},
		Value:      lowPriVal,
	}

	pgPreemptor := util.BuildPodGroup("pg-preemptor", "ns1", "q1", 1, nil, schedulingv1.PodGroupPending)
	pPreemptor := util.BuildPod("ns1", "p-preemptor-worker-0", "", v1.PodPending, api.BuildResourceList("1", "1Gi"), "pg-preemptor", nil, nil)

	newRunningPod := func(name, pgName string, createdSec int64, startSec *int64, podPri *int32) *v1.Pod {
		var p *v1.Pod
		if podPri != nil {
			p = util.BuildPodWithPriority("ns1", name, "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), pgName, nil, nil, podPri)
		} else {
			p = util.BuildPod("ns1", name, "n1", v1.PodRunning, api.BuildResourceList("1", "1Gi"), pgName, nil, nil)
		}
		p.CreationTimestamp = metav1.NewTime(time.Unix(createdSec, 0))
		if startSec != nil {
			st := metav1.NewTime(time.Unix(*startSec, 0))
			p.Status.StartTime = &st
		}
		return p
	}

	secPtr := func(s int64) *int64 { return &s }

	tests := []struct {
		name            string
		podGroups       []*schedulingv1.PodGroup
		pods            []*v1.Pod
		victimPodNames  []string
		wantFirstVictim string
	}{
		{
			name: "shorter running job evicted before longer running multi-task job",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg-long", "ns1", "q1", 2, nil, schedulingv1.PodGroupRunning),
				util.BuildPodGroup("pg-short", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
			},
			pods: []*v1.Pod{
				newRunningPod("job-long-worker-0", "pg-long", 100, secPtr(100), nil),
				newRunningPod("job-long-worker-1", "pg-long", 100, secPtr(100), nil),
				newRunningPod("job-short-worker-0", "pg-short", 200, secPtr(200), nil),
			},
			victimPodNames:  []string{"job-long-worker-0", "job-long-worker-1", "job-short-worker-0"},
			wantFirstVictim: "job-short-worker-0",
		},
		{
			name: "shorter running job evicted even when pod was created earlier",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg-delayed", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
				util.BuildPodGroup("pg-early-run", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
			},
			pods: []*v1.Pod{
				newRunningPod("job-delayed-worker-0", "pg-delayed", 50, secPtr(300), nil),
				newRunningPod("job-early-run-worker-0", "pg-early-run", 100, secPtr(100), nil),
			},
			victimPodNames:  []string{"job-delayed-worker-0", "job-early-run-worker-0"},
			wantFirstVictim: "job-delayed-worker-0",
		},
		{
			name: "earliest running pod determines multi-task job start time",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg-multi", "ns1", "q1", 2, nil, schedulingv1.PodGroupRunning),
				util.BuildPodGroup("pg-mid", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
			},
			pods: []*v1.Pod{
				newRunningPod("job-multi-worker-0", "pg-multi", 100, secPtr(100), nil),
				newRunningPod("job-multi-worker-1", "pg-multi", 400, secPtr(400), nil),
				newRunningPod("job-mid-worker-0", "pg-mid", 250, secPtr(250), nil),
			},
			victimPodNames:  []string{"job-multi-worker-1", "job-mid-worker-0"},
			wantFirstVictim: "job-mid-worker-0",
		},
		{
			name: "unstarted job evicted before already running job",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg-running", "ns1", "q1", 2, nil, schedulingv1.PodGroupRunning),
				util.BuildPodGroup("pg-unstarted", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
			},
			pods: []*v1.Pod{
				newRunningPod("job-running-worker-1", "pg-running", 100, secPtr(100), nil),
				newRunningPod("job-unstarted-worker-0", "pg-unstarted", 50, nil, nil),
			},
			victimPodNames:  []string{"job-running-worker-1", "job-unstarted-worker-0"},
			wantFirstVictim: "job-unstarted-worker-0",
		},
		{
			name: "job priority takes precedence over running duration",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroupWithPrio("pg-long-low", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning, "pc-low"),
				util.BuildPodGroupWithPrio("pg-short-high", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning, "pc-high"),
			},
			pods: []*v1.Pod{
				newRunningPod("job-long-low-worker-0", "pg-long-low", 100, secPtr(100), nil),
				newRunningPod("job-short-high-worker-0", "pg-short-high", 300, secPtr(300), nil),
			},
			victimPodNames:  []string{"job-long-low-worker-0", "job-short-high-worker-0"},
			wantFirstVictim: "job-long-low-worker-0",
		},
		{
			name: "pod priority takes precedence when job priority ties",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg-long-lowpod", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
				util.BuildPodGroup("pg-short-highpod", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
			},
			pods: []*v1.Pod{
				newRunningPod("job-long-lowpod-worker-0", "pg-long-lowpod", 100, secPtr(100), &lowPriVal),
				newRunningPod("job-short-highpod-worker-0", "pg-short-highpod", 300, secPtr(300), &highPriVal),
			},
			victimPodNames:  []string{"job-long-lowpod-worker-0", "job-short-highpod-worker-0"},
			wantFirstVictim: "job-long-lowpod-worker-0",
		},
		{
			name: "equal running start times fall back to task order",
			podGroups: []*schedulingv1.PodGroup{
				util.BuildPodGroup("pg-a", "ns1", "q1", 2, nil, schedulingv1.PodGroupRunning),
				util.BuildPodGroup("pg-b", "ns1", "q1", 1, nil, schedulingv1.PodGroupRunning),
			},
			pods: []*v1.Pod{
				newRunningPod("job-a-worker-1", "pg-a", 100, secPtr(100), nil),
				newRunningPod("job-b-worker-0", "pg-b", 100, secPtr(100), nil),
			},
			victimPodNames:  []string{"job-a-worker-1", "job-b-worker-0"},
			wantFirstVictim: "job-a-worker-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := uthelper.TestCommonStruct{
				Plugins:   plugins,
				Queues:    []*schedulingv1.Queue{queueQ1.DeepCopy()},
				Nodes:     []*v1.Node{nodeN1.DeepCopy()},
				PriClass:  []*schedulingv1k8s.PriorityClass{pcHigh.DeepCopy(), pcLow.DeepCopy()},
				PodGroups: append(tt.podGroups, pgPreemptor.DeepCopy()),
				Pods:      append(tt.pods, pPreemptor.DeepCopy()),
			}
			ssn := tc.RegisterSession(tiers, nil)
			defer tc.Close()

			tasksByName := make(map[string]*api.TaskInfo)
			for _, job := range ssn.Jobs {
				for _, task := range job.Tasks {
					tasksByName[task.Name] = task
				}
			}

			preemptor := tasksByName["p-preemptor-worker-0"]
			require.NotNil(t, preemptor)

			victims := make([]*api.TaskInfo, 0, len(tt.victimPodNames))
			for _, name := range tt.victimPodNames {
				victim := tasksByName[name]
				require.NotNil(t, victim, "missing victim task %s", name)
				victims = append(victims, victim)
			}

			pq := ssn.BuildVictimsPriorityQueue(victims, preemptor)
			first := pq.Pop().(*api.TaskInfo)
			assert.Equal(t, tt.wantFirstVictim, first.Name)
		})
	}
}
