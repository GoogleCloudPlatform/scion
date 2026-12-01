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

// Package bitbucketfetch implements scmfetch.Fetcher for bitbucket.org /
// api.bitbucket.org (Bitbucket Cloud).
//
// It is a leaf package that imports only pkg/scm, pkg/scmfetch,
// pkg/artifacts/remotefetch, pkg/util/rootopen, and the standard library.
package bitbucketfetch

import (
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

const (
	defaultAPIBase = "https://api.bitbucket.org"
	defaultWebBase = "https://bitbucket.org"
	defaultWebHost = "bitbucket.org"
)

// Endpoint identifies the Bitbucket Cloud hosts a Client talks to. Zero fields
// fall back to public Bitbucket Cloud defaults (api.bitbucket.org + bitbucket.org).
type Endpoint struct {
	// APIBase is the scheme+host base for Bitbucket Cloud REST API 2.0 calls
	// (default: "https://api.bitbucket.org").
	APIBase string
	// WebBase is the scheme+host base for archive downloads
	// (/get/{sha}.tar.gz, default: "https://bitbucket.org").
	WebBase string
	// WebHost is the canonical web hostname (default: "bitbucket.org").
	WebHost string
	// ExtraAllowedHosts optionally lists exact extra hostnames (no wildcards)
	// permitted on redirect hops, primarily for tests.
	ExtraAllowedHosts []string
}

// DefaultEndpoint returns the public Bitbucket Cloud endpoint.
func DefaultEndpoint() Endpoint {
	return Endpoint{
		APIBase: defaultAPIBase,
		WebBase: defaultWebBase,
		WebHost: defaultWebHost,
	}
}

func (e Endpoint) withDefaults() Endpoint {
	if e.APIBase == "" {
		e.APIBase = defaultAPIBase
	}
	e.APIBase = strings.TrimRight(e.APIBase, "/")
	if e.WebBase == "" {
		e.WebBase = defaultWebBase
	}
	e.WebBase = strings.TrimRight(e.WebBase, "/")
	if e.WebHost == "" {
		e.WebHost = defaultWebHost
	}
	return e
}

// AllowedHosts returns the deduplicated list of exact hostnames (no wildcards)
// this endpoint may contact. By default this is ["api.bitbucket.org", "bitbucket.org"].
// Live verification against public Bitbucket Cloud repositories confirmed that
// both raw file downloads (api.bitbucket.org) and git tarball archives
// (bitbucket.org/{ws}/{repo}/get/{sha}.tar.gz) are served directly without
// redirecting to S3.
func (e Endpoint) AllowedHosts() []string {
	e = e.withDefaults()
	seen := make(map[string]struct{}, 3+len(e.ExtraAllowedHosts))
	var out []string
	add := func(raw string) {
		h := extractHostname(raw)
		if h == "" || strings.Contains(h, "*") {
			return
		}
		h = strings.ToLower(h)
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	add(e.APIBase)
	add(e.WebBase)
	add(e.WebHost)
	for _, extra := range e.ExtraAllowedHosts {
		add(extra)
	}
	return out
}

// APIHost returns the lowercased hostname of APIBase.
func (e Endpoint) APIHost() string {
	e = e.withDefaults()
	return strings.ToLower(extractHostname(e.APIBase))
}

func (e Endpoint) repoAPIURL(repo scm.Repo) string {
	e = e.withDefaults()
	return e.APIBase + "/2.0/repositories/" + url.PathEscape(repo.Path[0]) + "/" + url.PathEscape(repo.Path[1])
}

func (e Endpoint) archiveURL(repo scm.Repo, commitSHA string) string {
	e = e.withDefaults()
	return e.WebBase + "/" + url.PathEscape(repo.Path[0]) + "/" + url.PathEscape(repo.Path[1]) + "/get/" + url.PathEscape(commitSHA) + ".tar.gz"
}

func extractHostname(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
