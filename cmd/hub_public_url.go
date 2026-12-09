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

package cmd

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

// resolveHubPublicURL returns the Hub's user-facing public web URL for
// building browser links, falling back to fallbackEndpoint (the CLI's own Hub
// endpoint) when the Hub does not advertise one (older hubs, unset public URL,
// or an error fetching GET /api/v1/auth/me).
func resolveHubPublicURL(ctx context.Context, client hubclient.Client, fallbackEndpoint string) string {
	fallback := strings.TrimRight(strings.TrimSpace(fallbackEndpoint), "/")
	if client == nil || client.Auth() == nil {
		return fallback
	}
	me, err := client.Auth().Me(ctx)
	if err != nil || me == nil {
		return fallback
	}
	pub := strings.TrimSpace(me.HubPublicURL)
	if !isHTTPOrigin(pub) {
		return fallback
	}
	return strings.TrimSuffix(pub, "/")
}

// isHTTPOrigin reports whether raw is a bare ASCII http:// or https:// origin
// (scheme://host[:port] with an optional single trailing slash and no
// userinfo, path, query, fragment, or control/non-ASCII characters).
func isHTTPOrigin(raw string) bool {
	if raw == "" || strings.Contains(raw, "#") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x21 || raw[i] > 0x7e {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	host := u.Hostname()
	if host == "" || strings.Contains(host, "%") {
		return false
	}
	if net.ParseIP(host) == nil {
		for i := 0; i < len(host); i++ {
			if !isOriginHostnameByte(host[i]) {
				return false
			}
		}
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return false
		}
	}
	return true
}

func isOriginHostnameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
}
