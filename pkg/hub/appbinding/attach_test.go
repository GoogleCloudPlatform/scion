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
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestResolveAttachSource(t *testing.T) {
	tests := []struct {
		name         string
		sourceURL    string
		sourceKind   string
		ref          string
		subPath      string
		wantKind     string
		wantURL      string
		wantStored   string
		wantRef      string
		wantErrField string
	}{
		{
			name:       "base scm url",
			sourceURL:  "https://github.com/org/repo",
			wantKind:   store.AppSourceKindSCM,
			wantURL:    "https://github.com/org/repo",
			wantStored: "https://github.com/org/repo",
		},
		{
			name:       "base scm url with ref and subPath",
			sourceURL:  "https://github.com/org/repo.git",
			ref:        "v1.2.3",
			subPath:    "apps/hello",
			wantKind:   store.AppSourceKindSCM,
			wantURL:    "https://github.com/org/repo/tree/v1.2.3/apps/hello",
			wantStored: "https://github.com/org/repo/tree/v1.2.3/apps/hello",
			wantRef:    "v1.2.3",
		},
		{
			name:       "base scm url with slash ref",
			sourceURL:  "https://github.com/org/repo",
			ref:        "release/v2",
			wantKind:   store.AppSourceKindSCM,
			wantURL:    "https://github.com/org/repo/tree/release/v2",
			wantStored: "https://github.com/org/repo/tree/release/v2",
			wantRef:    "release/v2",
		},
		{
			name:       "embedded tree url without overrides",
			sourceURL:  "https://github.com/org/repo/tree/main/apps/foo",
			wantKind:   store.AppSourceKindSCM,
			wantURL:    "https://github.com/org/repo/tree/main/apps/foo",
			wantStored: "https://github.com/org/repo/tree/main/apps/foo",
			wantRef:    "main",
		},
		{
			name:         "embedded tree url rejects conflicting ref",
			sourceURL:    "https://github.com/org/repo/tree/main/apps/foo",
			ref:          "v2",
			wantErrField: "sourceUrl",
		},
		{
			name:         "embedded tree url rejects conflicting subPath",
			sourceURL:    "https://github.com/org/repo/tree/main/apps/foo",
			subPath:      "apps/bar",
			wantErrField: "sourceUrl",
		},
		{
			name:         "rejects userinfo credentials",
			sourceURL:    "https://user:pass@github.com/org/repo",
			wantErrField: "sourceUrl",
		},
		{
			name:         "rejects unexpected query parameter",
			sourceURL:    "https://github.com/org/repo?private_token=secret",
			wantErrField: "sourceUrl",
		},
		{
			name:         "rejects fragment",
			sourceURL:    "https://github.com/org/repo#readme",
			wantErrField: "sourceUrl",
		},
		{
			name:         "rejects control chars in url",
			sourceURL:    "https://github.com/org/repo\n",
			wantErrField: "sourceUrl",
		},
		{
			name:         "rejects unknown sourceKind",
			sourceURL:    "https://github.com/org/repo",
			sourceKind:   "upload",
			wantErrField: "sourceKind",
		},
		{
			name:         "rejects dotdot in ref",
			sourceURL:    "https://github.com/org/repo",
			ref:          "../secret",
			wantErrField: "ref",
		},
		{
			name:         "rejects dotdot in subPath",
			sourceURL:    "https://github.com/org/repo",
			subPath:      "apps/../etc",
			wantErrField: "subPath",
		},
		{
			name:       "auto-detects local absolute path",
			sourceURL:  "/tmp/my-app",
			wantKind:   store.AppSourceKindLocal,
			wantURL:    "/tmp/my-app",
			wantStored: "/tmp/my-app",
		},
		{
			name:       "auto-detects file uri",
			sourceURL:  "file:///tmp/my-app",
			wantKind:   store.AppSourceKindLocal,
			wantURL:    "file:///tmp/my-app",
			wantStored: "file:///tmp/my-app",
		},
		{
			name:         "local rejects ref",
			sourceURL:    "/tmp/my-app",
			ref:          "main",
			wantErrField: "ref",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveAttachSource(tc.sourceURL, tc.sourceKind, tc.ref, tc.subPath)
			if tc.wantErrField != "" {
				if err == nil {
					t.Fatalf("expected validation error on %q, got %+v", tc.wantErrField, got)
				}
				var ve *AttachValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("expected *AttachValidationError, got %T: %v", err, err)
				}
				if ve.Field != tc.wantErrField {
					t.Fatalf("error field = %q, want %q (msg: %s)", ve.Field, tc.wantErrField, ve.Message)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Kind != tc.wantKind || got.EffectiveURL != tc.wantURL || got.StoredURL != tc.wantStored || got.Ref != tc.wantRef {
				t.Fatalf("got %+v, want kind=%q url=%q stored=%q ref=%q", got, tc.wantKind, tc.wantURL, tc.wantStored, tc.wantRef)
			}
		})
	}
}
