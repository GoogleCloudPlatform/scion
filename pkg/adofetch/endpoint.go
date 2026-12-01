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

// Package adofetch implements scmfetch.Fetcher for Azure DevOps
// (dev.azure.com and legacy *.visualstudio.com web URLs canonicalized via
// pkg/scm).
//
// It is a leaf package that imports only pkg/scm, pkg/scmfetch,
// pkg/artifacts/remotefetch, and the standard library.
package adofetch

import (
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

const (
	defaultAPIBase = "https://dev.azure.com"
	defaultWebHost = "dev.azure.com"
	apiVersion     = "7.1"
)

// Endpoint identifies the Azure DevOps hosts a Client talks to. Zero fields
// fall back to public dev.azure.com defaults.
//
// Live Q1 verification against public Azure DevOps repositories confirmed that
// repository metadata, refs, commits, items listings, blob octet-stream
// downloads, and $format=zip downloads are served directly by dev.azure.com
// with HTTP 200 and no redirects. Legacy *.visualstudio.com web URLs are
// canonicalized to dev.azure.com during ParseWebURL.
type Endpoint struct {
	// APIBase is the scheme+host base for Azure DevOps Git REST API calls
	// (default: "https://dev.azure.com").
	APIBase string
	// WebHost is the canonical web hostname (default: "dev.azure.com").
	WebHost string
	// ExtraAllowedHosts optionally lists exact extra hostnames (no wildcards)
	// permitted on redirect hops, primarily for tests.
	ExtraAllowedHosts []string
}

// DefaultEndpoint returns the public dev.azure.com endpoint.
func DefaultEndpoint() Endpoint {
	return Endpoint{
		APIBase: defaultAPIBase,
		WebHost: defaultWebHost,
	}
}

func (e Endpoint) withDefaults() Endpoint {
	if e.APIBase == "" {
		e.APIBase = defaultAPIBase
	}
	e.APIBase = strings.TrimRight(e.APIBase, "/")
	if e.WebHost == "" {
		e.WebHost = defaultWebHost
	}
	return e
}

// AllowedHosts returns the deduplicated list of exact hostnames (no wildcards)
// this endpoint may contact. By default this is ["dev.azure.com"].
func (e Endpoint) AllowedHosts() []string {
	e = e.withDefaults()
	seen := make(map[string]struct{}, 2+len(e.ExtraAllowedHosts))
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
	return e.APIBase + "/" + url.PathEscape(repo.Path[0]) + "/" + url.PathEscape(repo.Path[1]) +
		"/_apis/git/repositories/" + url.PathEscape(repo.Path[2])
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
