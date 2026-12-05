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

package config

import (
	"fmt"
	"strings"
)

// HubPublicIngressKey is the settings prefix of server.hub.public_ingress
// (ptone/scion#11037). Operator-only: read at startup from file or environment;
// the server-config API refuses writes in every mode and blanks it on GET.
const HubPublicIngressKey = "server.hub.public_ingress"

// HubPublicIngressURLKey is the settings key of server.hub.public_ingress.url.
const HubPublicIngressURLKey = "server.hub.public_ingress.url"

// HubPublicIngressDisabledCategoriesKey is the settings key of
// server.hub.public_ingress.disabled_categories.
const HubPublicIngressDisabledCategoriesKey = "server.hub.public_ingress.disabled_categories"

// Known public-ingress route categories that may be narrowed via
// server.hub.public_ingress.disabled_categories.
const (
	PublicIngressCategoryHealth   = "health"
	PublicIngressCategoryOIDC     = "oidc"
	PublicIngressCategoryWebhooks = "webhooks"
)

// PublicIngressConfig configures the Hub's public unauthenticated ingress
// origin on the shared :8080 listener (server.hub.public_ingress,
// ptone/scion#11037). Active only when the hub.public_ingress experiment is
// enabled and URL is set.
type PublicIngressConfig struct {
	// URL is server.hub.public_ingress.url: the external origin
	// (https://host[:port], or http for loopback only) served by the
	// public_ingress role of the host-role guard.
	URL string `json:"url,omitempty" yaml:"url,omitempty" koanf:"url"`
	// DisabledCategories optionally narrows the compiled public-ingress
	// allowlist by disabling one or more categories ("health", "oidc",
	// "webhooks"). It can only narrow, never widen.
	DisabledCategories []string `json:"disabledCategories,omitempty" yaml:"disabledCategories,omitempty" koanf:"disabledCategories"`
}

// ValidatePublicIngressURL validates server.hub.public_ingress.url using the
// exact same origin-only rules as ValidateContentURL (https://host[:port],
// http for loopback only, no path, query, fragment, userinfo, or IPv6 literal)
// and returns the normalized origin, or "" when raw is empty.
func ValidatePublicIngressURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	normalized, err := ValidateContentURL(raw)
	if err != nil {
		msg := strings.TrimPrefix(err.Error(), ContentURLKey+": ")
		return "", fmt.Errorf("%s: %s", HubPublicIngressURLKey, msg)
	}
	return normalized, nil
}

// ValidatePublicIngressDisabledCategories validates that every entry in cats
// is a known public-ingress route category ("health", "oidc", "webhooks").
func ValidatePublicIngressDisabledCategories(cats []string) error {
	for _, cat := range cats {
		switch cat {
		case PublicIngressCategoryHealth, PublicIngressCategoryOIDC, PublicIngressCategoryWebhooks:
		default:
			return fmt.Errorf("%s: unknown category %q (allowed: health, oidc, webhooks)", HubPublicIngressDisabledCategoriesKey, cat)
		}
	}
	return nil
}
