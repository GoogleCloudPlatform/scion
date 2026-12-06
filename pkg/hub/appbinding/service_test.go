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

package appbinding

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestHasMountNameCollision(t *testing.T) {
	dirs := []api.SharedDir{{Name: "scratchpad"}, {Name: "data"}}
	if !HasMountNameCollision("scratchpad", dirs) {
		t.Fatal("expected collision with scratchpad")
	}
	if HasMountNameCollision("my-app", dirs) {
		t.Fatal("expected no collision with my-app")
	}
}

func TestExtractSourceRef(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://github.com/org/repo/tree/v1.2.0/sub", "v1.2.0"},
		{"https://github.com/org/repo?ref=main", "main"},
		{"https://github.com/org/repo", ""},
	}
	for _, tc := range cases {
		if got := ExtractSourceRef(tc.url); got != tc.want {
			t.Errorf("ExtractSourceRef(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}
