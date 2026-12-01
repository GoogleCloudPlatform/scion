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

package bitbucketfetch

import (
	"net/url"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// ParseWebURL parses and validates a Bitbucket Cloud web URL of the form:
//
//	https://bitbucket.org/<workspace>/<repo>[.git]
//	https://bitbucket.org/<workspace>/<repo>[.git]/src/<ref>[/<path>]
//
// It enforces strict HTTPS, no userinfo, port 443 only, no query string or
// fragment, host matching webHost (default "bitbucket.org"), fixed depth 2
// repository path, and strips a trailing ".git" from the repo segment. Error
// messages never echo the raw URL or any credentials.
func ParseWebURL(raw string) (scmfetch.Source, error) {
	return parseWebURLForHost(raw, defaultWebHost)
}

func parseWebURLForHost(raw, expectedHost string) (scmfetch.Source, error) {
	if expectedHost == "" {
		expectedHost = defaultWebHost
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}
	if u.User != nil {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "source URL must not include a username or password"}
	}
	if !strings.EqualFold(u.Hostname(), expectedHost) || (u.Port() != "" && u.Port() != "443") {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}

	trimmedPath := strings.Trim(u.Path, "/")
	if trimmedPath == "" {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}
	parts := strings.Split(trimmedPath, "/")
	for _, seg := range parts {
		if seg == "" {
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
		}
	}
	if len(parts) < 2 {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}

	ws := parts[0]
	repo := parts[1]
	if len(repo) > len(".git") && strings.HasSuffix(strings.ToLower(repo), ".git") {
		repo = repo[:len(repo)-len(".git")]
	}
	if !validRepoSegment(ws) || !validRepoSegment(repo) {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}

	src := scmfetch.Source{
		Repo: scm.Repo{
			Provider: scm.Bitbucket,
			Host:     strings.ToLower(expectedHost),
			Path:     scm.RepoPath{ws, repo},
		},
	}

	if len(parts) == 2 {
		return src, nil
	}

	if parts[2] != "src" || len(parts) < 4 {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
	}

	refSegs := parts[3:]
	for _, seg := range refSegs {
		if !validSourceSegment(seg) {
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "unsupported Bitbucket source URL"}
		}
	}

	if len(refSegs) == 1 {
		src.Ref = refSegs[0]
		return src, nil
	}
	src.Ref = refSegs[0]
	src.Path = strings.Join(refSegs[1:], "/")
	if !scmfetch.IsFullCommitSHA(refSegs[0]) {
		src.RefAmbiguous = slices.Clone(refSegs)
	}
	return src, nil
}

func validRepoSegment(seg string) bool {
	if !validSourceSegment(seg) {
		return false
	}
	if strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "-") || strings.HasSuffix(seg, ".") {
		return false
	}
	return true
}

func validSourceSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || len(seg) > 255 {
		return false
	}
	if strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00") {
		return false
	}
	return true
}
