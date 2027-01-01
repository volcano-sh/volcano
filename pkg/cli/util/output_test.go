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

package util_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	flowv1alpha1 "volcano.sh/apis/pkg/apis/flow/v1alpha1"
	"volcano.sh/volcano/pkg/cli/jobtemplate"
	"volcano.sh/volcano/pkg/cli/pod"
	"volcano.sh/volcano/pkg/cli/vjobs"
)

// failOnWrite models an output destination rejecting a particular write.
type failOnWrite struct {
	writer io.Writer
	failAt int
	writes int
}

func (w *failOnWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, errors.New("output unavailable")
	}
	return w.writer.Write(p)
}

func TestPrinterDiagnostics(t *testing.T) {
	const printerEnv = "VOLCANO_PRINTER_TEST"
	const failAtEnv = "VOLCANO_PRINTER_FAIL_AT"
	if printer := os.Getenv(printerEnv); printer != "" {
		failAt, err := strconv.Atoi(os.Getenv(failAtEnv))
		if err != nil {
			t.Fatal(err)
		}
		writer := &failOnWrite{writer: os.Stdout, failAt: failAt}
		meta := metav1.ObjectMeta{Name: "canary", Namespace: "default"}
		switch printer {
		case "job":
			vjobs.PrintJobs(&batchv1alpha1.JobList{Items: []batchv1alpha1.Job{{ObjectMeta: meta}}}, writer)
		case "pod":
			pod.PrintPods(&corev1.PodList{Items: []corev1.Pod{{ObjectMeta: meta}}}, writer, false)
		case "jobtemplate":
			jobtemplate.PrintJobTemplates(&flowv1alpha1.JobTemplateList{Items: []flowv1alpha1.JobTemplate{{ObjectMeta: meta}}}, writer)
		default:
			t.Fatalf("unknown printer %q", printer)
		}
		os.Exit(0)
	}

	for _, tc := range []struct {
		name, diagnostic         string
		continuesOnHeaderFailure bool
	}{
		{"job", "Failed to print list command result: output unavailable.\n", true},
		{"pod", "Failed to print Pod information: output unavailable.\n", false},
		{"jobtemplate", "Failed to print JobTemplate command result: output unavailable.\n", true},
	} {
		for _, failAt := range []int{0, 1, 2} {
			t.Run(tc.name+"/"+strconv.Itoa(failAt), func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestPrinterDiagnostics$")
				cmd.Env = append(os.Environ(), printerEnv+"="+tc.name, failAtEnv+"="+strconv.Itoa(failAt))
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("printer process: %v, stderr: %s", err, &stderr)
				}
				wantDiagnostic := ""
				if failAt != 0 {
					wantDiagnostic = tc.diagnostic
				}
				if stderr.String() != wantDiagnostic || strings.Contains(stdout.String(), "Failed to print") {
					t.Errorf("stdout = %q, stderr = %q; want diagnostic only on stderr = %q", stdout.String(), stderr.String(), wantDiagnostic)
				}
				wantHeader := failAt != 1
				wantRow := failAt == 0 || failAt == 1 && tc.continuesOnHeaderFailure
				if strings.Contains(strings.ToLower(stdout.String()), "name") != wantHeader ||
					strings.Contains(stdout.String(), "canary") != wantRow {
					t.Errorf("stdout = %q; want header = %v and row = %v", stdout.String(), wantHeader, wantRow)
				}
			})
		}
	}
}

func TestGetEventsConfigErrorStream(t *testing.T) {
	const helperEnv = "VOLCANO_GET_EVENTS_CONFIG_ERROR_TEST"
	config := &rest.Config{Host: "http://["}
	if os.Getenv(helperEnv) == "1" {
		if events := vjobs.GetEvents(context.Background(), config, &batchv1alpha1.Job{}); events != nil {
			t.Fatalf("events = %v, want nil", events)
		}
		os.Exit(0)
	}

	_, configErr := kubernetes.NewForConfig(config)
	if configErr == nil {
		t.Fatal("expected an invalid host configuration error")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGetEventsConfigErrorStream$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("GetEvents process: %v, stderr: %s", err, &stderr)
	}
	if stdout.Len() != 0 || stderr.String() != configErr.Error()+"\n" {
		t.Fatalf("stdout = %q, stderr = %q; want the config error only on stderr = %q", stdout.String(), stderr.String(), configErr.Error()+"\n")
	}
}
