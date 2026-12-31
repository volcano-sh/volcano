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

package jobtemplate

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

func TestCreateAndDeleteJobTemplateWithInlineYAMLSeparator(t *testing.T) {
	oldCreate := *createJobTemplateFlags
	oldDelete := *deleteJobTemplateFlags
	t.Cleanup(func() {
		*createJobTemplateFlags = oldCreate
		*deleteJobTemplateFlags = oldDelete
	})

	manifest := `apiVersion: flow.volcano.sh/v1alpha1
kind: JobTemplate
metadata:
  name: with-separator
spec:
  minAvailable: 1
  tasks:
  - replicas: 1
    name: t
    template:
      spec:
        restartPolicy: Never
        containers:
        - name: c
          image: busybox
          command: ["sh", "-c", "echo '--- step 1 ---'; sleep 5"]
`
	file := filepath.Join(t.TempDir(), "jobtemplate.yaml")
	if err := os.WriteFile(file, []byte(manifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	server := util.CreateTestServerWithStatus(&flowv1alpha1.JobTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "with-separator", Namespace: "default"},
	}, http.StatusOK)
	defer server.Close()

	createJobTemplateFlags.Master = server.URL
	createJobTemplateFlags.FilePath = file
	r, oldStdout := util.RedirectStdout()
	err := CreateJobTemplate(context.TODO())
	gotOutput := util.CaptureOutput(r, oldStdout)
	if err != nil {
		t.Fatalf("CreateJobTemplate() error = %v", err)
	}
	if want := "Created JobTemplate: default/with-separator"; gotOutput != want {
		t.Errorf("CreateJobTemplate() output = %q, want %q", gotOutput, want)
	}

	deleteJobTemplateFlags.Master = server.URL
	deleteJobTemplateFlags.FilePath = file
	r, oldStdout = util.RedirectStdout()
	err = DeleteJobTemplate(context.TODO())
	gotOutput = util.CaptureOutput(r, oldStdout)
	if err != nil {
		t.Fatalf("DeleteJobTemplate() error = %v", err)
	}
	if want := "Deleted JobTemplate: default/with-separator"; gotOutput != want {
		t.Errorf("DeleteJobTemplate() output = %q, want %q", gotOutput, want)
	}
}
