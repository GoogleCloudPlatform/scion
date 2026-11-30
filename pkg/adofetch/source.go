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

package adofetch

import (
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// ParseWebURL parses and validates an Azure DevOps web URL of the form:
//
//	https://dev.azure.com/{org}/{project}/_git/{repo}[?path=/<subpath>&version=GB<branch>|GT<tag>|GC<sha>]
//	https://dev.azure.com/{org}/_git/{repo}[?path=/<subpath>&version=...]
//	https://{org}.visualstudio.com/{project}/_git/{repo}[?path=/<subpath>&version=...]
//	https://{org}.visualstudio.com/DefaultCollection/{project}/_git/{repo}[?...]
//	https://{org}.visualstudio.com/_git/{repo}[?...]
//
// It enforces strict HTTPS, no userinfo, port 443 only, no fragment, and
// accepts only the query keys "path" and "version" (with GB/GT/GC prefixes).
// Legacy *.visualstudio.com URLs are canonicalized to dev.azure.com via
// pkg/scm. Error messages never echo the raw URL or any credentials.
func ParseWebURL(raw string) (scmfetch.Source, error) {
	return parseWebURLForHost(raw, defaultWebHost)
}

func parseWebURLForHost(raw, expectedHost string) (scmfetch.Source, error) {
	if expectedHost == "" {
		expectedHost = defaultWebHost
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
	}
	if u.User != nil {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "source URL must not include a username or password"}
	}
	if u.Port() != "" && u.Port() != "443" {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
	}
	if u.Fragment != "" {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
	}

	host := strings.ToLower(u.Hostname())
	var table *scm.HostTable
	if strings.EqualFold(expectedHost, defaultWebHost) {
		table = scm.DefaultHostTable()
		entry, ok := table.LookupWebHost(host)
		if !ok || entry.Provider != scm.AzureDevOps {
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
		}
	} else {
		if !strings.EqualFold(host, expectedHost) {
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
		}
		table = scm.NewHostTable(scm.HostEntry{
			Provider: scm.AzureDevOps,
			WebHost:  strings.ToLower(expectedHost),
		})
	}

	// Canonicalize host and repository path through pkg/scm.ParseRemote using
	// only scheme, host, and path (query is validated separately below).
	baseURL := "https://" + host + u.EscapedPath()
	repo, err := scm.ParseRemote(baseURL, table)
	if err != nil || repo.Provider != scm.AzureDevOps || len(repo.Path) != 3 {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
	}
	for _, seg := range repo.Path {
		if !validRepoSegment(seg) {
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
		}
	}

	src := scmfetch.Source{
		Repo: repo,
	}

	if u.RawQuery == "" {
		return src, nil
	}
	if strings.Contains(u.RawQuery, ";") {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
	}

	for key, vals := range q {
		if len(vals) != 1 {
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
		}
		val := vals[0]
		switch key {
		case "path":
			trimmed := strings.Trim(val, "/")
			if trimmed != "" {
				if !scmfetch.ValidRelativePath(trimmed) {
					return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
				}
				src.Path = trimmed
			}
		case "version":
			ref, ok := parseADOVersionParam(val)
			if !ok {
				return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
			}
			src.Ref = ref
		default:
			return scmfetch.Source{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "unsupported Azure DevOps source URL"}
		}
	}

	return src, nil
}

// parseADOVersionParam parses ADO's web URL version descriptor:
//   - GB<branch> -> "refs/heads/<branch>" (explicit branch ref, may contain '/')
//   - GT<tag>    -> "refs/tags/<tag>"     (explicit tag ref, may contain '/')
//   - GC<sha>    -> "<40-hex sha>"        (full 40-hex commit SHA)
//
// Preserving the "refs/heads/" or "refs/tags/" prefix in Source.Ref ensures
// ResolveRef resolves the exact ref type requested by the URL even when a
// branch and a tag share the same name.
func parseADOVersionParam(v string) (string, bool) {
	if len(v) < 3 {
		return "", false
	}
	prefix := v[:2]
	rest := v[2:]
	switch prefix {
	case "GB":
		if !validRefName(rest) {
			return "", false
		}
		return "refs/heads/" + rest, true
	case "GT":
		if !validRefName(rest) {
			return "", false
		}
		return "refs/tags/" + rest, true
	case "GC":
		sha := strings.ToLower(rest)
		if !scmfetch.IsFullCommitSHA(sha) {
			return "", false
		}
		return sha, true
	default:
		return "", false
	}
}

func validRefName(ref string) bool {
	if ref == "" || len(ref) > 255 {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	if strings.Contains(ref, "..") || strings.ContainsAny(ref, "\\\x00 \t\r\n") {
		return false
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func validRepoSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || len(seg) > 255 {
		return false
	}
	if strings.Contains(seg, "..") || strings.ContainsAny(seg, "\\\x00") {
		return false
	}
	return true
}
