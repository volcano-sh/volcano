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

package api

import "testing"

func TestPreemptableStatusAllocated(t *testing.T) {
	for _, tc := range []struct {
		status TaskStatus
		want   bool
	}{
		{Pending, false}, {Allocated, true}, {Binding, false}, {Bound, true}, {Running, true}, {Releasing, false}, {Pipelined, false}, {Succeeded, false}, {Failed, false},
	} {
		if got := PreemptableStatus(tc.status); got != tc.want {
			t.Errorf("status %v: got %v, want %v", tc.status, got, tc.want)
		}
	}
}
