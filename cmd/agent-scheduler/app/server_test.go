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

package app

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"volcano.sh/volcano/cmd/agent-scheduler/app/options"
)

func TestStartMetricsServer(t *testing.T) {
	// startMetricsServer listens on the address it is given, so find a free port first.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	opt := options.NewServerOption()
	opt.ListenAddress = address
	// The server has no shutdown and runs until the test binary exits.
	go startMetricsServer(opt)
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			return false
		}
		return conn.Close() == nil
	}, 10*time.Second, 50*time.Millisecond, "metrics server is not listening on %s", address)

	tests := []struct {
		name         string
		path         string
		wantStatus   int
		wantContains []string
	}{
		{
			name:       "metrics path serves the agent scheduler histograms",
			path:       "/metrics",
			wantStatus: http.StatusOK,
			wantContains: []string{
				"volcano_worker_scheduling_cycle_duration_milliseconds",
				"volcano_update_snapshot_duration_milliseconds",
			},
		},
		{
			name:       "other paths are not served",
			path:       "/debug/pprof/",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.Get("http://" + address + tt.path)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.wantStatus, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			for _, want := range tt.wantContains {
				assert.Contains(t, string(body), want)
			}
		})
	}
}
