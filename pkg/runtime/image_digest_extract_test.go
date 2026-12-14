// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtime

import (
	"strings"
	"testing"
)

func TestExtractSHA256Digest(t *testing.T) {
	hex64 := strings.Repeat("0123456789abcdef", 4)
	want := "sha256:" + hex64

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"canonical", want, want},
		{"bare hex (podman)", hex64, want},
		{"repo@digest", "us-docker.pkg.dev/proj/repo/scion-claude@" + want, want},
		{"k8s docker-pullable", "docker-pullable://us-docker.pkg.dev/proj/repo/scion-claude@" + want, want},
		{"trimmed whitespace", "  " + want + "\n", want},
		{"empty", "", ""},
		{"tag only", "us-docker.pkg.dev/proj/repo/scion-claude:latest", ""},
		{"short hex", "sha256:1234", ""},
		{"65-char hex", "sha256:" + hex64 + "a", ""},
		{"embedded 65-char hex", "docker-pullable://us-docker.pkg.dev/proj/repo/scion-claude@sha256:" + hex64 + "0", ""},
		{"trailing letter", "sha256:" + hex64 + "z", ""},
		{"uppercase hex", "sha256:" + strings.Repeat("A", 64), ""},
		{"omni-image sentinel", "omni-image", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractSHA256Digest(tc.raw); got != tc.want {
				t.Errorf("ExtractSHA256Digest(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
