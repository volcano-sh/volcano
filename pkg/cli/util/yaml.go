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
	"bufio"
	"bytes"
	"errors"
	"io"

	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

// DecodeYAMLDocuments splits a YAML stream into non-empty documents using the
// Kubernetes YAML reader, which only recognizes document separator lines.
// This keeps "---" inside comments or scalar values as part of the document.
func DecodeYAMLDocuments(data []byte) ([][]byte, error) {
	reader := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	documents := make([][]byte, 0)
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return documents, nil
		}
		if err != nil {
			return nil, err
		}
		doc = bytes.TrimSpace(doc)
		if len(doc) == 0 {
			continue
		}
		if bytes.HasPrefix(doc, []byte("---")) {
			rest := doc[3:]
			if len(rest) == 0 || rest[0] == '\n' || rest[0] == '\r' {
				doc = bytes.TrimSpace(rest)
				if len(doc) == 0 {
					continue
				}
			}
		}
		documents = append(documents, doc)
	}
}
