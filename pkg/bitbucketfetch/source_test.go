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

package bitbucketfetch_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

func TestParseWebURL(t *testing.T) {
	const sha = "53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158"

	valid := []struct {
		name      string
		raw       string
		wantPath  scm.RepoPath
		wantRef   string
		wantSub   string
		wantAmbig []string
	}{
		{
			name:     "repo root",
			raw:      "https://bitbucket.org/myws/myrepo",
			wantPath: scm.RepoPath{"myws", "myrepo"},
		},
		{
			name:     "repo root with trailing slash and port 443",
			raw:      "https://BITBUCKET.ORG:443/myws/myrepo/",
			wantPath: scm.RepoPath{"myws", "myrepo"},
		},
		{
			name:     "repo root with .git suffix",
			raw:      "https://bitbucket.org/myws/myrepo.git",
			wantPath: scm.RepoPath{"myws", "myrepo"},
		},
		{
			name:     "src with ref only",
			raw:      "https://bitbucket.org/myws/myrepo/src/main",
			wantPath: scm.RepoPath{"myws", "myrepo"},
			wantRef:  "main",
		},
		{
			name:      "src with ref and subpath sets RefAmbiguous",
			raw:       "https://bitbucket.org/myws/myrepo/src/main/templates/foo",
			wantPath:  scm.RepoPath{"myws", "myrepo"},
			wantRef:   "main",
			wantSub:   "templates/foo",
			wantAmbig: []string{"main", "templates", "foo"},
		},
		{
			name:      "src with slashed branch sets RefAmbiguous",
			raw:       "https://bitbucket.org/myws/myrepo/src/release/v1/templates/foo",
			wantPath:  scm.RepoPath{"myws", "myrepo"},
			wantRef:   "release",
			wantSub:   "v1/templates/foo",
			wantAmbig: []string{"release", "v1", "templates", "foo"},
		},
		{
			name:     "src with 40-hex SHA and subpath is unambiguous",
			raw:      "https://bitbucket.org/myws/myrepo/src/" + sha + "/templates/foo",
			wantPath: scm.RepoPath{"myws", "myrepo"},
			wantRef:  sha,
			wantSub:  "templates/foo",
		},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := bitbucketfetch.ParseWebURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseWebURL(%q) error = %v", tc.raw, err)
			}
			if got.Repo.Provider != scm.Bitbucket {
				t.Errorf("Provider = %q, want %q", got.Repo.Provider, scm.Bitbucket)
			}
			if got.Repo.Host != "bitbucket.org" {
				t.Errorf("Host = %q, want bitbucket.org", got.Repo.Host)
			}
			if !slices.Equal(got.Repo.Path, tc.wantPath) {
				t.Errorf("Repo.Path = %v, want %v", got.Repo.Path, tc.wantPath)
			}
			if got.Ref != tc.wantRef {
				t.Errorf("Ref = %q, want %q", got.Ref, tc.wantRef)
			}
			if got.Path != tc.wantSub {
				t.Errorf("Path = %q, want %q", got.Path, tc.wantSub)
			}
			if !slices.Equal(got.RefAmbiguous, tc.wantAmbig) {
				t.Errorf("RefAmbiguous = %v, want %v", got.RefAmbiguous, tc.wantAmbig)
			}
		})
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"http scheme", "http://bitbucket.org/myws/myrepo"},
		{"userinfo", "https://user:secret-tok@bitbucket.org/myws/myrepo"},
		{"non-443 port", "https://bitbucket.org:8443/myws/myrepo"},
		{"wrong host", "https://github.com/myws/myrepo"},
		{"api host", "https://api.bitbucket.org/2.0/repositories/myws/myrepo"},
		{"query string", "https://bitbucket.org/myws/myrepo/src/main?at=main"},
		{"fragment", "https://bitbucket.org/myws/myrepo/src/main#L1"},
		{"workspace only", "https://bitbucket.org/myws"},
		{"empty path", "https://bitbucket.org/"},
		{"double slash", "https://bitbucket.org/myws//myrepo"},
		{"src without ref", "https://bitbucket.org/myws/myrepo/src"},
		{"archive get URL", "https://bitbucket.org/myws/myrepo/get/main.tar.gz"},
		{"commits URL", "https://bitbucket.org/myws/myrepo/commits/main"},
		{"dotdot in path", "https://bitbucket.org/myws/myrepo/src/main/../secret"},
		{"leading dot workspace", "https://bitbucket.org/.ws/myrepo"},
		{"leading dash repo", "https://bitbucket.org/myws/-repo"},
	}

	for _, tc := range invalid {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := bitbucketfetch.ParseWebURL(tc.raw)
			if err == nil {
				t.Fatalf("ParseWebURL(%q) = nil, want error", tc.raw)
			}
			var se *scmfetch.Error
			if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource {
				t.Errorf("error = %v, want KindInvalidSource", err)
			}
			if strings.Contains(err.Error(), "secret-tok") {
				t.Errorf("error leaked credential: %q", err.Error())
			}
		})
	}
}
