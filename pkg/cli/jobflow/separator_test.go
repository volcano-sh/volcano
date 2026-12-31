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

package jobflow

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	flowv1alpha1 "volcano.sh/apis/pkg/apis/flow/v1alpha1"
	"volcano.sh/volcano/pkg/cli/util"
)

func TestCreateAndDeleteJobFlowWithInlineYAMLSeparator(t *testing.T) {
	oldCreate := *createJobFlowFlags
	oldDelete := *deleteJobFlowFlags
	t.Cleanup(func() {
		*createJobFlowFlags = oldCreate
		*deleteJobFlowFlags = oldDelete
	})

	manifest := `apiVersion: flow.volcano.sh/v1alpha1
kind: JobFlow
metadata:
  name: with-separator
  annotations:
    example.com/note: "echo '--- step 1 ---'"
spec:
  jobRetainPolicy: delete
  flows:
  - name: a
`
	file := filepath.Join(t.TempDir(), "jobflow.yaml")
	if err := os.WriteFile(file, []byte(manifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	server := util.CreateTestServerWithStatus(&flowv1alpha1.JobFlow{
		ObjectMeta: metav1.ObjectMeta{Name: "with-separator", Namespace: "default"},
	}, http.StatusOK)
	defer server.Close()

	createJobFlowFlags.Master = server.URL
	createJobFlowFlags.FilePath = file
	r, oldStdout := redirectStdout()
	err := CreateJobFlow(context.TODO())
	gotOutput := captureOutput(r, oldStdout)
	if err != nil {
		t.Fatalf("CreateJobFlow() error = %v", err)
	}
	if want := "Created JobFlow: default/with-separator"; gotOutput != want {
		t.Errorf("CreateJobFlow() output = %q, want %q", gotOutput, want)
	}

	deleteJobFlowFlags.Master = server.URL
	deleteJobFlowFlags.FilePath = file
	r, oldStdout = redirectStdout()
	err = DeleteJobFlow(context.TODO())
	gotOutput = captureOutput(r, oldStdout)
	if err != nil {
		t.Fatalf("DeleteJobFlow() error = %v", err)
	}
	if want := "Deleted JobFlow: default/with-separator"; gotOutput != want {
		t.Errorf("DeleteJobFlow() output = %q, want %q", gotOutput, want)
	}
}
