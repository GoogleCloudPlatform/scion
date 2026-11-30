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

package gitlabfetch

import (
	"net/url"
	"os"
	"testing"
)

func TestCleanupNewRootEntries_NilSnapshotPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	if err := root.WriteFile("existing.txt", []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	cleanupNewRootEntries(root, nil)

	got, err := root.ReadFile("existing.txt")
	if err != nil {
		t.Fatalf("existing.txt was deleted when snapshot was nil: %v", err)
	}
	if string(got) != "keep me" {
		t.Fatalf("existing.txt content = %q, want %q", string(got), "keep me")
	}
}

func TestValidateNextTreeURL(t *testing.T) {
	expectedBase, err := url.Parse("https://gitlab.com/api/v4/projects/grp%2Fproj/repository/tree")
	if err != nil {
		t.Fatal(err)
	}

	valid := "https://gitlab.com/api/v4/projects/grp%2Fproj/repository/tree?pagination=keyset&page_token=abc"
	if got, err := validateNextTreeURL(valid, expectedBase); err != nil || got != valid {
		t.Fatalf("validateNextTreeURL(valid) = (%q, %v), want (%q, nil)", got, err, valid)
	}

	for _, bad := range []string{
		"https://other.gitlab.example/api/v4/projects/grp%2Fproj/repository/tree?page_token=abc",
		"http://gitlab.com/api/v4/projects/grp%2Fproj/repository/tree?page_token=abc",
		"https://gitlab.com/api/v4/projects/other%2Fproj/repository/tree?page_token=abc",
		"https://user:pass@gitlab.com/api/v4/projects/grp%2Fproj/repository/tree?page_token=abc",
	} {
		if _, err := validateNextTreeURL(bad, expectedBase); err == nil {
			t.Errorf("validateNextTreeURL(%q) = nil, want error", bad)
		}
	}
}
