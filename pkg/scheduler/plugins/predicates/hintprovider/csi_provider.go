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

package hintprovider

import (
	"context"
	"fmt"

	storagev1 "k8s.io/api/storage/v1"
	fwk "k8s.io/kube-scheduler/framework"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
)

// CSIHintProvider preserves upstream hints except for CSINode updates. The
// Kubernetes version used here treats a missing limit as zero rather than
// unlimited, so removing a limit does not wake rejected jobs.
// TODO: Remove this adapter when the dependency includes the correction in
// https://github.com/kubernetes/kubernetes/pull/144022.
type CSIHintProvider struct {
	KubeHintProvider
}

func (f *CSIHintProvider) EventsToRegister(ctx context.Context) ([]unschedulable.EventWithHint, error) {
	events, err := f.KubeHintProvider.EventsToRegister(ctx)
	if err != nil {
		return nil, err
	}
	for i := range events {
		if events[i].Event.Resource == fwk.CSINode && events[i].Event.ActionType&fwk.Update != 0 {
			events[i].HintFn = csiNodeUpdateHint
		}
	}
	return events, nil
}

func csiNodeUpdateHint(_ *api.JobInfo, _ unschedulable.Rejection, oldObj, newObj any) (unschedulable.HintResult, error) {
	oldNode, oldOK := oldObj.(*storagev1.CSINode)
	newNode, newOK := newObj.(*storagev1.CSINode)
	if !oldOK || !newOK || oldNode == nil || newNode == nil {
		return unschedulable.HintWakeup, fmt.Errorf("expected old and new CSINode objects, got %T and %T", oldObj, newObj)
	}
	oldLimits := make(map[string]*int32, len(oldNode.Spec.Drivers))
	for _, driver := range oldNode.Spec.Drivers {
		oldLimits[driver.Name] = volumeLimit(driver)
	}
	for _, driver := range newNode.Spec.Drivers {
		oldLimit, registered := oldLimits[driver.Name]
		newLimit := volumeLimit(driver)
		// A newly registered driver may resolve a missing-driver rejection,
		// including when it advertises no limit. nil means unlimited, not zero.
		if !registered || (oldLimit != nil && (newLimit == nil || *newLimit > *oldLimit)) {
			return unschedulable.HintWakeup, nil
		}
	}
	return unschedulable.HintSkip, nil
}

func volumeLimit(driver storagev1.CSINodeDriver) *int32 {
	if driver.Allocatable == nil {
		return nil
	}
	return driver.Allocatable.Count
}
