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

package rescheduling

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics/source"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func TestLowNodeUtilizationVictimsWithMissingMetrics(t *testing.T) {
	oldSession, oldPeriod, oldConfigs := Session, MetricsPeriod, RegisteredStrategyConfigs
	t.Cleanup(func() {
		Session, MetricsPeriod, RegisteredStrategyConfigs = oldSession, oldPeriod, oldConfigs
	})
	MetricsPeriod = source.NODE_METRICS_PERIOD
	RegisteredStrategyConfigs = map[string]interface{}{
		DefaultStrategy: map[string]interface{}{
			"thresholds":       map[interface{}]interface{}{"cpu": 20, "memory": 20},
			"targetThresholds": map[interface{}]interface{}{"cpu": 70, "memory": 70},
		},
	}
	for _, tc := range []struct {
		name        string
		cpu, memory map[string]float64
		wantVictims int
	}{
		{name: "before first sample"},
		{name: "missing CPU", memory: map[string]float64{MetricsPeriod: 10}},
		{name: "missing memory", cpu: map[string]float64{MetricsPeriod: 10}},
		{name: "busy target", cpu: map[string]float64{MetricsPeriod: 90}, memory: map[string]float64{MetricsPeriod: 10}},
		{name: "measured zero", cpu: map[string]float64{MetricsPeriod: 0}, memory: map[string]float64{MetricsPeriod: 0}, wantVictims: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capacity := api.BuildResourceList("10", "16Gi", api.ScalarResource{Name: "pods", Value: "20"})
			hot := api.NewNodeInfo(util.BuildNode("hot", capacity, nil))
			target := api.NewNodeInfo(util.BuildNode("target", capacity, nil))
			hot.ResourceUsage = &api.NodeUsage{MetricsTime: time.Now(), CPUUsageAvg: map[string]float64{MetricsPeriod: 90}, MEMUsageAvg: map[string]float64{MetricsPeriod: 10}}
			if tc.cpu != nil || tc.memory != nil {
				target.ResourceUsage = &api.NodeUsage{MetricsTime: time.Now(), CPUUsageAvg: tc.cpu, MEMUsageAvg: tc.memory}
			}
			Session = &framework.Session{Nodes: map[string]*api.NodeInfo{hot.Name: hot, target.Name: target}}
			pod := util.BuildPod("default", "worker", hot.Name, v1.PodRunning, api.BuildResourceList("2", "1Gi"), "pg", nil, nil)
			task := api.NewTaskInfo(pod)
			require.NoError(t, hot.AddTask(task))
			require.Len(t, victimsFnForLnu([]*api.TaskInfo{task}), tc.wantVictims)
		})
	}
}
