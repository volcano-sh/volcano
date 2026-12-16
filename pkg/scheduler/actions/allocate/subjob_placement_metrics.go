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

package allocate

import "volcano.sh/volcano/pkg/scheduler/metrics"

type placementDecisionMetric struct {
	result string
	reason string
}

type placementDomainWorkMetric struct {
	operation string
	path      string
}

// placementMetricBuffer keeps Prometheus label lookup and counter updates out
// of the per-SubJob search path. Allocate executes serially within a Session.
type placementMetricBuffer struct {
	decisions  map[placementDecisionMetric]int
	domainWork map[placementDomainWorkMetric]int
}

func newPlacementMetricBuffer() *placementMetricBuffer {
	return &placementMetricBuffer{
		decisions:  make(map[placementDecisionMetric]int),
		domainWork: make(map[placementDomainWorkMetric]int),
	}
}

func (buffer *placementMetricBuffer) recordDecision(result, reason string) {
	if buffer != nil {
		buffer.decisions[placementDecisionMetric{result: result, reason: reason}]++
	}
}

func (buffer *placementMetricBuffer) recordDomainWork(operation, path string, count int) {
	if buffer != nil && count > 0 {
		buffer.domainWork[placementDomainWorkMetric{operation: operation, path: path}] += count
	}
}

func (buffer *placementMetricBuffer) flush() {
	if buffer == nil {
		return
	}
	for key, count := range buffer.decisions {
		metrics.RecordSubJobPlacementCacheDecision(key.result, key.reason, count)
	}
	for key, count := range buffer.domainWork {
		metrics.RecordSubJobPlacementDomainWork(key.operation, key.path, count)
	}
}

func (alloc *Action) recordSubJobCacheDecision(result, reason string) {
	alloc.placement.metrics.recordDecision(result, reason)
}

func (alloc *Action) recordSubJobDomainWork(operation, path string, count int) {
	alloc.placement.metrics.recordDomainWork(operation, path, count)
}
