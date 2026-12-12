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

package framework

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"volcano.sh/volcano/pkg/agent/config/api"
)

type fakeProbe struct {
	name string
	runs atomic.Int32 // how many times Run() was called
}

func (p *fakeProbe) ProbeName() string {
	return p.name
}

func (p *fakeProbe) RefreshCfg(cfg *api.ColocationConfig) error {
	return nil
}

func (p *fakeProbe) Run(stop <-chan struct{}) {
	p.runs.Add(1)
}

type registration struct {
	queue string
	probe string
}

func TestEventQueueFactoryStart(t *testing.T) {
	tests := []struct {
		name          string
		registrations []registration
	}{
		{
			name: "probe in one queue",
			registrations: []registration{
				{queue: "queue-a", probe: "probe-1"},
			},
		},
		{
			name: "same probe in two queues",
			registrations: []registration{
				{queue: "queue-a", probe: "probe-1"},
				{queue: "queue-b", probe: "probe-1"},
			},
		},
		{
			name: "two different probes in two queues",
			registrations: []registration{
				{queue: "queue-a", probe: "probe-1"},
				{queue: "queue-b", probe: "probe-2"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				factory := &EventQueueFactory{
					Queues: map[string]*EventQueue{},
				}

				probes := map[string]*fakeProbe{}

				for _, reg := range tc.registrations {
					probe, exists := probes[reg.probe]
					if !exists {
						probe = &fakeProbe{name: reg.probe}
						probes[reg.probe] = probe
					}

					factory.RegistryEventProbe(reg.queue, probe)
				}

				ctx, cancel := context.WithCancel(context.Background())

				require.NoError(t, factory.Start(ctx))

				synctest.Wait()

				// Every distinct probe should be started exactly once.
				for name, probe := range probes {
					assert.Equal(
						t,
						int32(1),
						probe.runs.Load(),
						name+" should start exactly once",
					)
				}

				cancel()

				// Shut down queues so their workers can exit instead of remaining blocked.
				for _, q := range factory.Queues {
					q.Queue.ShutDown()
				}
			})
		})
	}
}
