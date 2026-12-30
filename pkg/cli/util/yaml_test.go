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

package util

import (
	"strings"
	"testing"
)

func TestDecodeYAMLDocumentsKeepsInlineSeparators(t *testing.T) {
	input := `apiVersion: flow.volcano.sh/v1alpha1
kind: JobTemplate
metadata:
  name: with-separator
spec:
  tasks:
  - name: t
    template:
      spec:
        restartPolicy: Never
        containers:
        - name: c
          image: busybox
          command: ["sh", "-c", "echo '--- step 1 ---'; sleep 5"]
`
	docs, err := DecodeYAMLDocuments([]byte(input))
	if err != nil {
		t.Fatalf("DecodeYAMLDocuments() error = %v", err)
	}
	if len(docs) != 1 {
		t.Fatalf("DecodeYAMLDocuments() returned %d documents, want 1", len(docs))
	}
	if got := string(docs[0]); got != strings.TrimSpace(input) {
		t.Errorf("DecodeYAMLDocuments() changed the document:\n%s", got)
	}
}

func TestDecodeYAMLDocumentsSeparatesOnlyMarkerLines(t *testing.T) {
	input := `---
# a comment containing --- must not split the document
apiVersion: flow.volcano.sh/v1alpha1
kind: JobTemplate
metadata:
  name: first
spec:
  command: "echo '--- still the first document ---'"
---
---
apiVersion: flow.volcano.sh/v1alpha1
kind: JobTemplate
metadata:
  name: second
spec:
  command: |
    echo '--- still the second document ---'
---
`
	docs, err := DecodeYAMLDocuments([]byte(input))
	if err != nil {
		t.Fatalf("DecodeYAMLDocuments() error = %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("DecodeYAMLDocuments() returned %d documents, want 2", len(docs))
	}
	if !strings.Contains(string(docs[0]), "name: first") || !strings.Contains(string(docs[0]), "still the first document") {
		t.Errorf("first document was split or truncated:\n%s", docs[0])
	}
	if !strings.Contains(string(docs[1]), "name: second") || !strings.Contains(string(docs[1]), "still the second document") {
		t.Errorf("second document was split or truncated:\n%s", docs[1])
	}
}

func TestDecodeYAMLDocumentsEmptyInput(t *testing.T) {
	docs, err := DecodeYAMLDocuments([]byte("---\n\n---\n"))
	if err != nil {
		t.Fatalf("DecodeYAMLDocuments() error = %v", err)
	}
	if len(docs) != 0 {
		t.Fatalf("DecodeYAMLDocuments() returned %d documents for an empty stream, want 0", len(docs))
	}
}
