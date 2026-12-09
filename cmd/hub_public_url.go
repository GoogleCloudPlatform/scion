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
	"net/url"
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
	pub := strings.TrimRight(strings.TrimSpace(me.HubPublicURL), "/")
	if !isHTTPOrigin(pub) {
		return fallback
	}
	return pub
}

// isHTTPOrigin reports whether raw is a non-empty http:// or https:// URL
// with a host.
func isHTTPOrigin(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
