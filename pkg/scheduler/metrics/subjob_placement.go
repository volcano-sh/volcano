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

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	subJobPlacementCacheDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Subsystem: VolcanoSubSystemName,
		Name:      "subjob_placement_cache_decisions_total",
		Help:      "SubJob placement cache admission, reuse and fallback decisions.",
	}, []string{"result", "reason"})
	subJobPlacementDomainWork = promauto.NewCounterVec(prometheus.CounterOpts{
		Subsystem: VolcanoSubSystemName,
		Name:      "subjob_placement_cache_domain_work_total",
		Help:      "HyperNode work performed while placing SubJobs, split by operation and path.",
	}, []string{"operation", "path"})
	subJobPlacementDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Subsystem: VolcanoSubSystemName,
		Name:      "subjob_placement_cache_duration_seconds",
		Help:      "Allocate action duration with SubJob placement caching enabled.",
		Buckets:   prometheus.ExponentialBuckets(0.001, 2, 22),
	}, []string{"phase"})
)

// RecordSubJobPlacementCacheDecision flushes decisions collected during one allocate action.
func RecordSubJobPlacementCacheDecision(result, reason string, count int) {
	if count > 0 {
		subJobPlacementCacheDecisions.WithLabelValues(result, reason).Add(float64(count))
	}
}

// RecordSubJobPlacementDomainWork takes only code-defined, low-cardinality labels.
func RecordSubJobPlacementDomainWork(operation, path string, count int) {
	if count > 0 {
		subJobPlacementDomainWork.WithLabelValues(operation, path).Add(float64(count))
	}
}

func ObserveSubJobPlacementDuration(phase string, duration time.Duration) {
	subJobPlacementDuration.WithLabelValues(phase).Observe(duration.Seconds())
}
