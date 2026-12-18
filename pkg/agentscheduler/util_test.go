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

package agentscheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedcache "volcano.sh/volcano/pkg/agentscheduler/cache"
	"volcano.sh/volcano/pkg/agentscheduler/framework"
)

const confWithSchedulingQueue = `
actions: "noop"
tiers:
- plugins:
  - name: predicates
schedulingQueue:
  podInitialBackoffSeconds: 2
  podMaxBackoffSeconds: 30
  podMaxInUnschedulablePodsDuration: 2m
`

func TestParseSchedulingQueueConfig(t *testing.T) {
	tests := []struct {
		name    string
		conf    string
		want    schedcache.SchedulingQueueConfig
		wantErr string
	}{
		{
			name: "schedulingQueue values are read",
			conf: confWithSchedulingQueue,
			want: schedcache.SchedulingQueueConfig{
				PodInitialBackoffSeconds:          2,
				PodMaxBackoffSeconds:              30,
				PodMaxInUnschedulablePodsDuration: 2 * time.Minute,
			},
		},
		{
			name: "conf without a schedulingQueue section uses the defaults",
			conf: DefaultSchedulerConf,
			want: schedcache.DefaultSchedulingQueueConfig(),
		},
		{
			name: "invalid schedulingQueue values are rejected",
			conf: `
schedulingQueue:
  podInitialBackoffSeconds: 5
  podMaxBackoffSeconds: 2
`,
			wantErr: "podMaxBackoffSeconds must be greater than or equal to podInitialBackoffSeconds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSchedulingQueueConfig(tt.conf)
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// The schedulingQueue section is parsed separately, so the existing parser
// must keep working when the section is present.
func TestUnmarshalSchedulerConfIgnoresSchedulingQueueSection(t *testing.T) {
	framework.RegisterAction(&noopAction{})

	actions, tiers, _, _, err := UnmarshalSchedulerConf(confWithSchedulingQueue)
	require.NoError(t, err)
	require.Len(t, actions, 1)
	assert.Equal(t, "noop", actions[0].Name())
	require.Len(t, tiers, 1)
	require.Len(t, tiers[0].Plugins, 1)
	assert.Equal(t, "predicates", tiers[0].Plugins[0].Name)
}
