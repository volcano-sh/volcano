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
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestOutOfSyncPodPatch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		annotations    map[string]string
		replacement    bool
		changedVersion bool
	}{
		{name: "missing annotations"}, {name: "existing annotations", annotations: map[string]string{"keep": "yes"}},
		{name: "replacement UID", replacement: true}, {name: "concurrent update", changedVersion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "original", ResourceVersion: "1", Annotations: tc.annotations}}
			current := observed.DeepCopy()
			if tc.replacement {
				current.UID = "replacement"
			}
			if tc.changedVersion {
				current.ResourceVersion = "2"
			}
			patch, err := jsonpatch.DecodePatch(OutOfSyncPodPatch(observed))
			if err != nil {
				t.Fatal(err)
			}
			input, _ := json.Marshal(current)
			result, err := patch.Apply(input)
			if tc.replacement || tc.changedVersion {
				if err == nil {
					t.Fatal("stale patch unexpectedly succeeded")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var actual v1.Pod
			if err = json.Unmarshal(result, &actual); err != nil {
				t.Fatal(err)
			}
			if actual.Annotations[ControllerOutOfSyncKey] != "true" || actual.Annotations["keep"] != tc.annotations["keep"] {
				t.Fatal("wrong annotations", actual.Annotations)
			}
		})
	}
}
