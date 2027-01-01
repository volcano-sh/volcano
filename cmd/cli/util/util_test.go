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

package util

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/spf13/cobra"
)

func TestCheckErrorStreams(t *testing.T) {
	const modeEnv = "VOLCANO_CHECK_ERROR_TEST_MODE"
	mode := os.Getenv(modeEnv)
	if mode != "" {
		root := &cobra.Command{Use: "vcctl"}
		group := &cobra.Command{Use: "job"}
		child := &cobra.Command{Use: "list"}
		root.AddCommand(group)
		group.AddCommand(child)
		switch mode {
		case "default":
			CheckError(child, errors.New("list failed"))
		case "override":
			root.SetErr(os.Stdout)
			CheckError(child, errors.New("list failed"))
		case "nil":
			CheckError(child, nil)
			os.Exit(0)
		}
		os.Exit(3)
	}

	for _, tc := range []struct {
		name, stdout, stderr string
		failure              bool
	}{
		{"default", "", "Failed to list job: list failed\n", true},
		{"override", "Failed to list job: list failed\n", "", true},
		{"nil", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCheckErrorStreams$")
			cmd.Env = append(os.Environ(), modeEnv+"="+tc.name)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if (err != nil) != tc.failure {
				t.Fatalf("exit error = %v, want failure = %v", err, tc.failure)
			}
			if stdout.String() != tc.stdout || stderr.String() != tc.stderr {
				t.Fatalf("stdout = %q, stderr = %q; want %q, %q", stdout.String(), stderr.String(), tc.stdout, tc.stderr)
			}
		})
	}
}
