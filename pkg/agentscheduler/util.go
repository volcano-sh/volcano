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

package agentscheduler

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v2"

	schedcache "volcano.sh/volcano/pkg/agentscheduler/cache"
	"volcano.sh/volcano/pkg/agentscheduler/framework"
	"volcano.sh/volcano/pkg/agentscheduler/plugins"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/util"
)

var DefaultSchedulerConf = `
actions: "allocate"
tiers:
- plugins:
  - name: predicates
  - name: nodeorder
`

type agentSchedulerConf struct {
	SchedulingQueue schedcache.SchedulingQueueConfig `yaml:"schedulingQueue"`
}

func parseSchedulingQueueConfig(confStr string) (schedcache.SchedulingQueueConfig, error) {
	c := &agentSchedulerConf{}
	if err := yaml.Unmarshal([]byte(confStr), c); err != nil {
		return schedcache.SchedulingQueueConfig{}, err
	}
	c.SchedulingQueue.SetDefaults()
	if err := c.SchedulingQueue.Validate(); err != nil {
		return schedcache.SchedulingQueueConfig{}, err
	}
	return c.SchedulingQueue, nil
}

func readSchedulingQueueConfig(path string) (schedcache.SchedulingQueueConfig, error) {
	if path == "" {
		return parseSchedulingQueueConfig("")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return schedcache.SchedulingQueueConfig{}, err
	}
	return parseSchedulingQueueConfig(string(data))
}

func UnmarshalSchedulerConf(confStr string) ([]framework.Action, []conf.Tier, []conf.Configuration, map[string]string, error) {
	var actions []framework.Action

	schedulerConf := &conf.SchedulerConfiguration{}

	if err := yaml.Unmarshal([]byte(confStr), schedulerConf); err != nil {
		return nil, nil, nil, nil, err
	}
	// Set default settings for each plugin if not set
	for i, tier := range schedulerConf.Tiers {
		for j := range tier.Plugins {
			plugins.ApplyPluginConfDefaults(&schedulerConf.Tiers[i].Plugins[j])
		}
	}

	actionNames := strings.Split(schedulerConf.Actions, ",")
	for _, actionName := range actionNames {
		if action, found := framework.GetAction(strings.TrimSpace(actionName)); found {
			actions = append(actions, action)
		} else {
			return nil, nil, nil, nil, fmt.Errorf("failed to find Action %s", actionName)
		}
	}

	return actions, schedulerConf.Tiers, schedulerConf.Configurations, schedulerConf.MetricsConfiguration, nil
}

func runSchedulerSocket() {
	fs := flag.CommandLine
	startKlogLevel := fs.Lookup("v").Value.String()
	socketDir := os.Getenv(util.SocketDirEnvName)
	if socketDir == "" {
		socketDir = util.DefaultSocketDir
	}
	util.ListenAndServeKlogLogLevel("klog", startKlogLevel, socketDir)
}
