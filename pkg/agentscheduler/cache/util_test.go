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

package cache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchedulingQueueConfigSetDefaultsAndValidate(t *testing.T) {
	tests := []struct {
		name    string
		input   SchedulingQueueConfig
		want    SchedulingQueueConfig
		wantErr string
	}{
		{
			name:  "unset fields get the kube-scheduler defaults",
			input: SchedulingQueueConfig{},
			want: SchedulingQueueConfig{
				PodInitialBackoffSeconds:          1,
				PodMaxBackoffSeconds:              10,
				PodMaxInUnschedulablePodsDuration: 5 * time.Minute,
			},
		},
		{
			name:    "negative initial backoff is rejected",
			input:   SchedulingQueueConfig{PodInitialBackoffSeconds: -1},
			wantErr: "podInitialBackoffSeconds must be greater than 0",
		},
		{
			name:    "max backoff lower than initial backoff is rejected",
			input:   SchedulingQueueConfig{PodInitialBackoffSeconds: 5, PodMaxBackoffSeconds: 2},
			wantErr: "podMaxBackoffSeconds must be greater than or equal to podInitialBackoffSeconds",
		},
		{
			name:    "negative max time in unschedulable pods is rejected",
			input:   SchedulingQueueConfig{PodMaxInUnschedulablePodsDuration: -time.Minute},
			wantErr: "podMaxInUnschedulablePodsDuration must be greater than 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.input
			c.SetDefaults()
			err := c.Validate()
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, c)
		})
	}
}
