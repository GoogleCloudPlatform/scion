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

package api

import (
	"strings"
	"testing"
)

func uint32Ptr(v uint32) *uint32 { return &v }

func TestValidateContexts(t *testing.T) {
	tests := []struct {
		name    string
		items   []ContextItem
		wantErr string
	}{
		{
			name:  "empty is valid",
			items: nil,
		},
		{
			name: "valid text file runtime git url and disabled",
			items: []ContextItem{
				{Name: "rules", Type: ContextTypeText, Text: "follow gofmt"},
				{Name: "guide", Type: ContextTypeFile, Path: "context/guide.md"},
				{Name: "script", Type: ContextTypeFile, Path: "context/run.sh", MountPath: ".scripts/run.sh", FileMode: uint32Ptr(0o755)},
				{Name: "meta", Type: ContextTypeRuntime},
				{Name: "lib", Type: ContextTypeGit, MountPath: "repos/lib", Git: &ContextGit{Repository: "https://github.com/org/lib.git", Ref: "main", Depth: 1, Subpath: "docs"}},
				{Name: "ssh-lib", Type: ContextTypeGit, MountPath: "repos/ssh", Git: &ContextGit{Repository: "git@github.com:org/repo.git"}},
				{Name: "spec", Type: ContextTypeURL, MountPath: "specs/api.yaml", URL: &ContextURL{Source: "https://example.com/openapi.yaml", Timeout: "15s"}},
				{Name: "suppressed", Disabled: true},
			},
		},
		{
			name:    "missing name",
			items:   []ContextItem{{Type: ContextTypeText, Text: "hi"}},
			wantErr: "missing required field: name",
		},
		{
			name:    "invalid name",
			items:   []ContextItem{{Name: "Bad Name!", Type: ContextTypeText, Text: "hi"}},
			wantErr: "invalid name",
		},
		{
			name: "duplicate name",
			items: []ContextItem{
				{Name: "rules", Type: ContextTypeText, Text: "a"},
				{Name: "rules", Type: ContextTypeText, Text: "b"},
			},
			wantErr: "duplicate name",
		},
		{
			name: "duplicate active mount_path rejected",
			items: []ContextItem{
				{Name: "first", Type: ContextTypeText, Text: "a", MountPath: "shared.md"},
				{Name: "second", Type: ContextTypeText, Text: "b", MountPath: "./shared.md"},
			},
			wantErr: "overlaps mount_path",
		},
		{
			name: "overlapping active mount_path rejected",
			items: []ContextItem{
				{Name: "first", Type: ContextTypeText, Text: "a", MountPath: "ctx"},
				{Name: "second", Type: ContextTypeText, Text: "b", MountPath: "ctx/nested.md"},
			},
			wantErr: "overlaps mount_path",
		},
		{
			name: "disabled item ignored for duplicate mount_path",
			items: []ContextItem{
				{Name: "first", Type: ContextTypeText, Text: "a", MountPath: "shared.md", Disabled: true},
				{Name: "second", Type: ContextTypeText, Text: "b", MountPath: "shared.md"},
			},
		},
		{
			name:    "text requires text field",
			items:   []ContextItem{{Name: "rules", Type: ContextTypeText}},
			wantErr: "requires text",
		},
		{
			name:    "text forbids extra source fields",
			items:   []ContextItem{{Name: "rules", Type: ContextTypeText, Text: "a", Path: "a.md"}},
			wantErr: "only allows text",
		},
		{
			name:    "text rejects oversized body",
			items:   []ContextItem{{Name: "big", Type: ContextTypeText, Text: strings.Repeat("a", MaxContextItemBytes+1)}},
			wantErr: "exceeds max size",
		},
		{
			name:    "file rejects traversal path",
			items:   []ContextItem{{Name: "escape", Type: ContextTypeFile, Path: "../secret"}},
			wantErr: "escapes its root directory",
		},
		{
			name:    "file rejects embedded traversal path",
			items:   []ContextItem{{Name: "escape", Type: ContextTypeFile, Path: "a/../../secret"}},
			wantErr: "escapes its root directory",
		},
		{
			name:    "file rejects absolute path",
			items:   []ContextItem{{Name: "abs", Type: ContextTypeFile, Path: "/etc/passwd"}},
			wantErr: "must be relative",
		},
		{
			name:    "file rejects backslash path",
			items:   []ContextItem{{Name: "win", Type: ContextTypeFile, Path: `context\a.md`}},
			wantErr: "forward slashes",
		},
		{
			name:    "file rejects drive letter",
			items:   []ContextItem{{Name: "drv", Type: ContextTypeFile, Path: "C:foo/bar"}},
			wantErr: "must be relative",
		},
		{
			name:    "mount_path rejects traversal",
			items:   []ContextItem{{Name: "m", Type: ContextTypeText, Text: "hi", MountPath: "a/../../b"}},
			wantErr: "escapes its root directory",
		},
		{
			name:    "runtime forbids mount_path",
			items:   []ContextItem{{Name: "rt", Type: ContextTypeRuntime, MountPath: "meta.md"}},
			wantErr: "does not allow mount_path",
		},
		{
			name:    "file_mode requires mount_path",
			items:   []ContextItem{{Name: "m", Type: ContextTypeText, Text: "hi", FileMode: uint32Ptr(0o644)}},
			wantErr: "file_mode requires mount_path",
		},
		{
			name:    "file_mode rejects setuid bit",
			items:   []ContextItem{{Name: "m", Type: ContextTypeText, Text: "hi", MountPath: "x.sh", FileMode: uint32Ptr(0o4755)}},
			wantErr: "special bits not allowed",
		},
		{
			name:    "git requires mount_path",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, Git: &ContextGit{Repository: "https://github.com/org/repo.git"}}},
			wantErr: "requires mount_path",
		},
		{
			name:    "git rejects file scheme",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "file:///tmp/repo"}}},
			wantErr: "not allowed",
		},
		{
			name:    "git rejects option injection",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "--upload-pack=evil"}}},
			wantErr: "must not start with '-'",
		},
		{
			name:    "git rejects ssh host option injection",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "ssh://-oProxyCommand=evil/repo.git"}}},
			wantErr: "host must not start with '-'",
		},
		{
			name:    "git rejects scp host option injection",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "git@-evil:org/repo.git"}}},
			wantErr: "host must not start with '-'",
		},
		{
			name:    "git rejects url host option injection",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "https://-evil/org/repo.git"}}},
			wantErr: "host must not start with '-'",
		},
		{
			name:    "git rejects embedded credentials",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "https://user:pass@github.com/org/repo.git"}}},
			wantErr: "must not embed credentials",
		},
		{
			name:    "git rejects ssh password",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "ssh://user:pass@github.com/org/repo.git"}}},
			wantErr: "must not embed credentials",
		},
		{
			name:    "git rejects excessive depth",
			items:   []ContextItem{{Name: "repo", Type: ContextTypeGit, MountPath: "repos/r", Git: &ContextGit{Repository: "https://github.com/org/repo.git", Depth: MaxContextGitDepth + 1}}},
			wantErr: "git.depth must be between",
		},
		{
			name:    "url rejects http scheme",
			items:   []ContextItem{{Name: "u", Type: ContextTypeURL, URL: &ContextURL{Source: "http://example.com/a.md"}}},
			wantErr: "must use https scheme",
		},
		{
			name:    "url rejects embedded credentials",
			items:   []ContextItem{{Name: "u", Type: ContextTypeURL, URL: &ContextURL{Source: "https://user:pass@example.com/a.md"}}},
			wantErr: "must not embed credentials",
		},
		{
			name:    "url rejects excessive timeout",
			items:   []ContextItem{{Name: "u", Type: ContextTypeURL, URL: &ContextURL{Source: "https://example.com/a.md", Timeout: "10m"}}},
			wantErr: "url.timeout must be",
		},
		{
			name:    "unsupported type rejected",
			items:   []ContextItem{{Name: "cm", Type: ContextType("configmap")}},
			wantErr: "unsupported type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateContexts(tc.items)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestDedupeContextItems_LastWins(t *testing.T) {
	items := []ContextItem{
		{Name: "alpha", Type: ContextTypeText, Text: "v1"},
		{Name: "beta", Type: ContextTypeText, Text: "keep"},
		{Name: "ALPHA", Type: ContextTypeText, Text: "v2"},
	}
	got := DedupeContextItems(items)
	if len(got) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(got), got)
	}
	if got[0].Name != "beta" || got[0].Text != "keep" {
		t.Fatalf("unexpected got[0]: %+v", got[0])
	}
	if got[1].Name != "ALPHA" || got[1].Text != "v2" {
		t.Fatalf("unexpected got[1]: %+v", got[1])
	}
}
