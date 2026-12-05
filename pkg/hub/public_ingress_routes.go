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

package hub

import (
	"net/http"
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// publicIngressRoute declares one route admitted by the public_ingress role
// of the Hub's shared host-role guard (ptone/scion#11037).
type publicIngressRoute struct {
	// Name labels the route in logs and tests.
	Name string
	// Category groups routes for optional operator narrowing via
	// server.hub.public_ingress.disabled_categories ("health", "oidc", "webhooks").
	Category string
	// RouteID must match a RouteMetadata.RouteID entry in routeMetadataTable
	// with classification RoutePublic or RouteWebhook (verified in CI by
	// TestPublicIngressRoutes_MetadataAlignment).
	RouteID string
	// Methods lists the exact HTTP methods admitted for this route.
	Methods []string
	// Match checks exact canonical path matching against both r.URL.Path and
	// r.URL.EscapedPath() (no path.Clean, no prefix wildcards).
	Match func(*http.Request) bool
	// AllowWebhookScionHeaders is true only for routes whose handler verifies
	// X-Scion-{Signature,Delivery,Event,Subject} webhook headers (currently
	// POST /api/v1/hooks/{id}).
	AllowWebhookScionHeaders bool
}

// exactCanonicalPath matches r only when both r.URL.Path and r.URL.EscapedPath()
// equal target verbatim. Non-canonical paths such as "//healthz" or
// "/%2ewell-known/jwks.json" never match and fail closed with 404.
func exactCanonicalPath(target string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.URL.Path == target && r.URL.EscapedPath() == target
	}
}

// publicIngressRoutes is the closed, opt-in allowlist of routes served on
// server.hub.public_ingress.url. Adding a new RoutePublic or RouteWebhook
// entry to routeMetadataTable does NOT automatically expose it here.
var publicIngressRoutes = []publicIngressRoute{
	{
		Name:     "health.liveness",
		Category: config.PublicIngressCategoryHealth,
		RouteID:  "health.liveness",
		Methods:  []string{http.MethodGet, http.MethodHead},
		Match:    exactCanonicalPath("/healthz"),
	},
	{
		Name:     "health.readiness",
		Category: config.PublicIngressCategoryHealth,
		RouteID:  "health.readiness",
		Methods:  []string{http.MethodGet, http.MethodHead},
		Match:    exactCanonicalPath("/readyz"),
	},
	{
		Name:     "oidc.discovery",
		Category: config.PublicIngressCategoryOIDC,
		RouteID:  "oidc.discovery",
		Methods:  []string{http.MethodGet},
		Match:    exactCanonicalPath("/.well-known/openid-configuration"),
	},
	{
		Name:     "oidc.jwks",
		Category: config.PublicIngressCategoryOIDC,
		RouteID:  "oidc.jwks",
		Methods:  []string{http.MethodGet},
		Match:    exactCanonicalPath("/.well-known/jwks.json"),
	},
	{
		Name:                     "webhooks.trigger_ingress",
		Category:                 config.PublicIngressCategoryWebhooks,
		RouteID:                  "hooks.receive",
		Methods:                  []string{http.MethodPost},
		Match:                    isWebhookIngressRequest,
		AllowWebhookScionHeaders: true,
	},
	{
		Name:     "webhooks.github",
		Category: config.PublicIngressCategoryWebhooks,
		RouteID:  "webhooks.github",
		Methods:  []string{http.MethodPost},
		Match:    exactCanonicalPath("/api/v1/webhooks/github"),
	},
	{
		Name:     "webhooks.jira",
		Category: config.PublicIngressCategoryWebhooks,
		RouteID:  "webhooks.jira",
		Methods:  []string{http.MethodPost},
		Match:    exactCanonicalPath("/api/v1/webhooks/jira"),
	},
}

// matchPublicIngressRoute evaluates r against publicIngressRoutes, excluding
// any category listed in disabledCategories.
func matchPublicIngressRoute(r *http.Request, disabledCategories map[string]bool) (publicIngressRoute, bool) {
	for _, rt := range publicIngressRoutes {
		if disabledCategories[rt.Category] {
			continue
		}
		if !slices.Contains(rt.Methods, r.Method) {
			continue
		}
		if rt.Match != nil && rt.Match(r) {
			return rt, true
		}
	}
	return publicIngressRoute{}, false
}
