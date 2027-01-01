/*
Copyright 2026.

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

package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultQdrantImagePinnedAndCompatibleWithGoClient(t *testing.T) {
	got := defaultQdrantImage()
	want := qdrantImageRepo + ":" + defaultQdrantTag
	if got != want {
		t.Fatalf("defaultQdrantImage() = %q, want %q", got, want)
	}
	if defaultQdrantTag == "" || defaultQdrantTag == "latest" {
		t.Fatalf("defaultQdrantTag must be an explicit version tag, got %q", defaultQdrantTag)
	}

	// Verify minor-version compatibility with github.com/qdrant/go-client in go.mod.
	goModPath := filepath.Join("..", "..", "go.mod")
	data, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatalf("reading %s: %v", goModPath, err)
	}
	var clientVersion string
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "github.com/qdrant/go-client" {
			clientVersion = fields[1]
			break
		}
	}
	if clientVersion == "" {
		t.Fatalf("github.com/qdrant/go-client not found in %s", goModPath)
	}

	serverMinor := majorMinor(defaultQdrantTag)
	clientMinor := majorMinor(clientVersion)
	if serverMinor == "" || clientMinor == "" {
		t.Fatalf("failed to parse major.minor from server=%q client=%q", defaultQdrantTag, clientVersion)
	}
	if serverMinor != clientMinor {
		t.Errorf("pinned defaultQdrantTag %q (minor %s) does not match github.com/qdrant/go-client %q (minor %s)",
			defaultQdrantTag, serverMinor, clientVersion, clientMinor)
	}
}

func majorMinor(v string) string {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) < 2 {
		return ""
	}
	return parts[0] + "." + parts[1]
}
