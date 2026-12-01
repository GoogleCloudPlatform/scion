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

package adofetch_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

func TestParseWebURL_Valid(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name     string
		raw      string
		wantPath scm.RepoPath
		wantRef  string
		wantSub  string
	}{
		{
			name:     "basic dev.azure.com repo",
			raw:      "https://dev.azure.com/acme/proj/_git/repo",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
		},
		{
			name:     "explicit port 443 and .git suffix",
			raw:      "https://dev.azure.com:443/acme/proj/_git/repo.git",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
		},
		{
			name:     "default project equals repo",
			raw:      "https://dev.azure.com/acme/_git/myrepo",
			wantPath: scm.RepoPath{"acme", "myrepo", "myrepo"},
		},
		{
			name:     "branch version and path",
			raw:      "https://dev.azure.com/acme/proj/_git/repo?path=/templates/go&version=GBmain",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
			wantRef:  "refs/heads/main",
			wantSub:  "templates/go",
		},
		{
			name:     "slashed branch version",
			raw:      "https://dev.azure.com/acme/proj/_git/repo?path=/sub/dir&version=GBrelease/2026/v1",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
			wantRef:  "refs/heads/release/2026/v1",
			wantSub:  "sub/dir",
		},
		{
			name:     "tag version",
			raw:      "https://dev.azure.com/acme/proj/_git/repo?version=GTv1.2.3",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
			wantRef:  "refs/tags/v1.2.3",
		},
		{
			name:     "commit SHA version uppercased",
			raw:      "https://dev.azure.com/acme/proj/_git/repo?version=GC" + strings.ToUpper(sha) + "&path=/",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
			wantRef:  sha,
			wantSub:  "",
		},
		{
			name:     "legacy visualstudio.com canonicalized",
			raw:      "https://acme.visualstudio.com/proj/_git/repo?path=/tmpl&version=GBmain",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
			wantRef:  "refs/heads/main",
			wantSub:  "tmpl",
		},
		{
			name:     "legacy visualstudio.com DefaultCollection",
			raw:      "https://acme.visualstudio.com/DefaultCollection/proj/_git/repo?version=GTv2",
			wantPath: scm.RepoPath{"acme", "proj", "repo"},
			wantRef:  "refs/tags/v2",
		},
		{
			name:     "legacy visualstudio.com default project",
			raw:      "https://acme.visualstudio.com/_git/solo",
			wantPath: scm.RepoPath{"acme", "solo", "solo"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, err := adofetch.ParseWebURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseWebURL(%q): %v", tc.raw, err)
			}
			if src.Repo.Provider != scm.AzureDevOps {
				t.Errorf("Provider = %q, want %q", src.Repo.Provider, scm.AzureDevOps)
			}
			if src.Repo.Host != "dev.azure.com" {
				t.Errorf("Host = %q, want dev.azure.com", src.Repo.Host)
			}
			if !slices.Equal(src.Repo.Path, tc.wantPath) {
				t.Errorf("Path = %v, want %v", src.Repo.Path, tc.wantPath)
			}
			if src.Ref != tc.wantRef {
				t.Errorf("Ref = %q, want %q", src.Ref, tc.wantRef)
			}
			if src.Path != tc.wantSub {
				t.Errorf("SubPath = %q, want %q", src.Path, tc.wantSub)
			}
		})
	}
}

func TestParseWebURL_Invalid(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{"http scheme", "http://dev.azure.com/acme/proj/_git/repo"},
		{"userinfo present", "https://acme:secret-pat@dev.azure.com/acme/proj/_git/repo"},
		{"org userinfo present", "https://acme@dev.azure.com/acme/proj/_git/repo"},
		{"non-443 port", "https://dev.azure.com:8443/acme/proj/_git/repo"},
		{"wrong host", "https://github.com/acme/repo"},
		{"ssh visualstudio host", "https://vs-ssh.visualstudio.com/proj/_git/repo"},
		{"multi-label visualstudio host", "https://a.b.visualstudio.com/proj/_git/repo"},
		{"fragment present", "https://dev.azure.com/acme/proj/_git/repo#readme"},
		{"missing _git", "https://dev.azure.com/acme/proj/repo"},
		{"unknown query key", "https://dev.azure.com/acme/proj/_git/repo?foo=bar"},
		{"token query key", "https://dev.azure.com/acme/proj/_git/repo?token=secret-pat"},
		{"duplicate path key", "https://dev.azure.com/acme/proj/_git/repo?path=/a&path=/b"},
		{"semicolon in query", "https://dev.azure.com/acme/proj/_git/repo?path=/a;version=GBmain"},
		{"bad version prefix", "https://dev.azure.com/acme/proj/_git/repo?version=main"},
		{"empty version after GB", "https://dev.azure.com/acme/proj/_git/repo?version=GB"},
		{"short sha in GC", "https://dev.azure.com/acme/proj/_git/repo?version=GC1234567"},
		{"traversal in path", "https://dev.azure.com/acme/proj/_git/repo?path=/../etc"},
		{"backslash in path", `https://dev.azure.com/acme/proj/_git/repo?path=/a\b`},
		{"traversal in version", "https://dev.azure.com/acme/proj/_git/repo?version=GBa/../b"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := adofetch.ParseWebURL(tc.raw)
			if err == nil {
				t.Fatalf("ParseWebURL(%q) succeeded, want error", tc.raw)
			}
			var se *scmfetch.Error
			if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource {
				t.Fatalf("err = %T %v, want KindInvalidSource", err, err)
			}
			if strings.Contains(err.Error(), "secret-pat") || strings.Contains(err.Error(), tc.raw) {
				t.Errorf("error leaked raw URL or credential: %q", err.Error())
			}
		})
	}
}
