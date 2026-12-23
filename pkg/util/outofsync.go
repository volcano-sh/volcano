/*
Copyright 2022 The Volcano Authors.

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

package util

import (
	"encoding/json"

	v1 "k8s.io/api/core/v1"
)

// ControllerOutOfSyncKey marks intentional controller synchronization, rather
// than a workload failure. The Job controller already recognizes this key.
const ControllerOutOfSyncKey = "volcano.sh/controller-out-of-sync"

// OutOfSyncPodPatch marks only the observed Pod instance. A resource-version
// guard prevents replacing annotations written concurrently by another actor.
func OutOfSyncPodPatch(pod *v1.Pod) []byte {
	ops := []map[string]interface{}{{"op": "test", "path": "/metadata/uid", "value": pod.UID}}
	if pod.ResourceVersion != "" {
		ops = append(ops, map[string]interface{}{"op": "test", "path": "/metadata/resourceVersion", "value": pod.ResourceVersion})
	}
	if pod.Annotations == nil {
		ops = append(ops, map[string]interface{}{"op": "add", "path": "/metadata/annotations", "value": map[string]string{ControllerOutOfSyncKey: "true"}})
	} else {
		ops = append(ops, map[string]interface{}{"op": "add", "path": "/metadata/annotations/volcano.sh~1controller-out-of-sync", "value": "true"})
	}
	data, _ := json.Marshal(ops)
	return data
}
