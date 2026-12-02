/*
Copyright 2019 The Volcano Authors.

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

package job

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/volcano/pkg/cli/util"
)

func TestRunJobNamespace(t *testing.T) {
	var gotPath string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		val, err := json.Marshal(&v1alpha1.Job{})
		if err != nil {
			t.Errorf("failed to marshal response: %v", err)
			return
		}
		_, _ = w.Write(val)
	})

	server := httptest.NewServer(handler)
	defer server.Close()

	const withNamespace = `apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: demo
  namespace: team-a
`
	const withoutNamespace = `apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: demo
`

	testCases := []struct {
		name          string
		flagNamespace string
		fileContent   string
		wantNamespace string
	}{
		{
			name:          "file namespace is honored",
			flagNamespace: "default",
			fileContent:   withNamespace,
			wantNamespace: "team-a",
		},
		{
			name:          "flag namespace is the fallback when the file omits it",
			flagNamespace: "team-b",
			fileContent:   withoutNamespace,
			wantNamespace: "team-b",
		},
		{
			name:          "flag namespace is used without a file",
			flagNamespace: "team-c",
			wantNamespace: "team-c",
		},
	}

	for _, testcase := range testCases {
		t.Run(testcase.name, func(t *testing.T) {
			fileName := ""
			if testcase.fileContent != "" {
				fileName = filepath.Join(t.TempDir(), "job.yaml")
				if err := os.WriteFile(fileName, []byte(testcase.fileContent), 0o600); err != nil {
					t.Fatalf("failed to write job file: %v", err)
				}
			}

			launchJobFlags = &runFlags{
				CommonFlags: util.CommonFlags{
					Master: server.URL,
				},
				Name:      "demo",
				Namespace: testcase.flagNamespace,
				Requests:  "cpu=1000m,memory=100Mi",
				Limits:    "cpu=1000m,memory=100Mi",
				FileName:  fileName,
			}

			gotPath = ""
			if err := RunJob(context.TODO()); err != nil {
				t.Fatalf("RunJob() error = %v", err)
			}

			wantPath := fmt.Sprintf("/apis/batch.volcano.sh/v1alpha1/namespaces/%s/jobs", testcase.wantNamespace)
			if gotPath != wantPath {
				t.Errorf("request path = %q, want %q", gotPath, wantPath)
			}
		})
	}
}

func TestInitRunFlags(t *testing.T) {
	var cmd cobra.Command
	InitRunFlags(&cmd)

	if cmd.Flag("namespace") == nil {
		t.Errorf("Could not find the flag namespace")
	}
	if cmd.Flag("scheduler") == nil {
		t.Errorf("Could not find the flag scheduler")
	}
	if cmd.Flag("image") == nil {
		t.Errorf("Could not find the flag image")
	}
	if cmd.Flag("replicas") == nil {
		t.Errorf("Could not find the flag replicas")
	}
	if cmd.Flag("min") == nil {
		t.Errorf("Could not find the flag min")
	}
	if cmd.Flag("requests") == nil {
		t.Errorf("Could not find the flag requests")
	}
	if cmd.Flag("limits") == nil {
		t.Errorf("Could not find the flag limits")
	}

}
