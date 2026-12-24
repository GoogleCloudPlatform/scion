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
			name: "valid text file and runtime",
			items: []ContextItem{
				{Name: "rules", Type: ContextTypeText, Text: "follow gofmt"},
				{Name: "guide", Type: ContextTypeFile, Path: "context/guide.md"},
				{Name: "script", Type: ContextTypeFile, Path: "context/run.sh", MountPath: ".scripts/run.sh", FileMode: uint32Ptr(0o755)},
				{Name: "meta", Type: ContextTypeRuntime},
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
			name: "duplicate name case-insensitive",
			items: []ContextItem{
				{Name: "rules", Type: ContextTypeText, Text: "a"},
				{Name: "rules", Type: ContextTypeText, Text: "b"},
			},
			wantErr: "duplicate name",
		},
		{
			name:    "text requires text field",
			items:   []ContextItem{{Name: "rules", Type: ContextTypeText}},
			wantErr: "requires text",
		},
		{
			name:    "text forbids path",
			items:   []ContextItem{{Name: "rules", Type: ContextTypeText, Text: "a", Path: "a.md"}},
			wantErr: "does not allow path",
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
			name:    "unsupported type rejected",
			items:   []ContextItem{{Name: "repo", Type: ContextType("git")}},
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
