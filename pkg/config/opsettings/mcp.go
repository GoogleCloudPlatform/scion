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

package opsettings

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// Supported MCP OAuth 2.1 scopes (mirrors pkg/hub/mcpoauth/scopes.go).
var mcpOAuthSupportedScopes = map[string]bool{
	"mcp:messaging:read":  true,
	"mcp:messaging":       true,
	"mcp:artifact:read":   true,
	"mcp:artifact:invoke": true,
}

func isMCPLoopbackHost(host string) bool {
	h := strings.ToLower(host)
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func validateMCPPublicURL(raw string) error {
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("public_url must not have leading or trailing whitespace")
	}
	if strings.Contains(raw, "#") {
		return fmt.Errorf("public_url must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid public_url: %w", err)
	}
	if u.Scheme == "" || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("public_url must include scheme and host")
	}
	if u.User != nil {
		return fmt.Errorf("public_url must not contain userinfo")
	}
	if u.RawQuery != "" || strings.Contains(raw, "?") {
		return fmt.Errorf("public_url must not contain a query string")
	}
	if u.Fragment != "" {
		return fmt.Errorf("public_url must not contain a fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		if scheme != "http" || !isMCPLoopbackHost(u.Hostname()) {
			return fmt.Errorf("public_url must use https (or http for loopback)")
		}
	}
	return nil
}

func validateMCPRedirectURI(raw string) error {
	if raw == "" {
		return fmt.Errorf("redirect_uri must not be empty")
	}
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("redirect_uri must not have leading or trailing whitespace")
	}
	if strings.Contains(raw, "#") {
		return fmt.Errorf("redirect_uri must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid redirect_uri: %w", err)
	}
	if u.Scheme == "" || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("redirect_uri must include scheme and host")
	}
	if u.User != nil {
		return fmt.Errorf("redirect_uri must not contain userinfo")
	}
	if u.Fragment != "" {
		return fmt.Errorf("redirect_uri must not contain a fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		if scheme != "http" || !isMCPLoopbackHost(u.Hostname()) {
			return fmt.Errorf("redirect_uri must use https (or http for RFC 8252 loopback)")
		}
	}
	return nil
}

// Validate checks semantic and cross-field constraints on MCPSettings:
//   - stream_wait (when non-empty): valid Go duration > 0 and <= config.MaxMCPStreamWait
//   - max_streams_per_principal (when non-nil): >= 0
//   - public_url (when non-empty): HTTPS or loopback HTTP without userinfo/query/fragment
//   - oauth.static_clients[]: non-empty unique client_id, non-empty valid redirect_uris,
//     and allowed_scopes restricted to supported MCP OAuth scopes.
func (s MCPSettings) Validate() []config.ValidationError {
	var errs []config.ValidationError

	if s.StreamWait != "" {
		d, err := time.ParseDuration(s.StreamWait)
		if err != nil {
			errs = append(errs, config.ValidationError{
				Path:    "stream_wait",
				Message: fmt.Sprintf("invalid duration %q: %v", s.StreamWait, err),
			})
		} else if d <= 0 {
			errs = append(errs, config.ValidationError{
				Path:    "stream_wait",
				Message: fmt.Sprintf("stream_wait must be positive, got %q", s.StreamWait),
			})
		} else if d > config.MaxMCPStreamWait {
			errs = append(errs, config.ValidationError{
				Path:    "stream_wait",
				Message: fmt.Sprintf("stream_wait must not exceed %s (Hub maximum), got %q", config.MaxMCPStreamWait, s.StreamWait),
			})
		}
	}

	if s.MaxStreamsPerPrincipal != nil && *s.MaxStreamsPerPrincipal < 0 {
		errs = append(errs, config.ValidationError{
			Path:    "max_streams_per_principal",
			Message: fmt.Sprintf("max_streams_per_principal must be non-negative, got %d", *s.MaxStreamsPerPrincipal),
		})
	}

	if s.PublicURL != "" {
		if err := validateMCPPublicURL(s.PublicURL); err != nil {
			errs = append(errs, config.ValidationError{
				Path:    "public_url",
				Message: err.Error(),
			})
		}
	}

	if s.OAuth != nil {
		seenIDs := make(map[string]bool, len(s.OAuth.StaticClients))
		for i, client := range s.OAuth.StaticClients {
			idPath := fmt.Sprintf("oauth.static_clients[%d].client_id", i)
			trimmedID := strings.TrimSpace(client.ClientID)
			if trimmedID == "" {
				errs = append(errs, config.ValidationError{
					Path:    idPath,
					Message: "client_id must not be empty",
				})
			} else if trimmedID != client.ClientID {
				errs = append(errs, config.ValidationError{
					Path:    idPath,
					Message: "client_id must not have leading or trailing whitespace",
				})
			} else if seenIDs[client.ClientID] {
				errs = append(errs, config.ValidationError{
					Path:    idPath,
					Message: fmt.Sprintf("duplicate client_id %q", client.ClientID),
				})
			} else {
				seenIDs[client.ClientID] = true
			}

			if len(client.RedirectURIs) == 0 {
				errs = append(errs, config.ValidationError{
					Path:    fmt.Sprintf("oauth.static_clients[%d].redirect_uris", i),
					Message: "at least one redirect_uri is required",
				})
			} else {
				for j, uri := range client.RedirectURIs {
					if err := validateMCPRedirectURI(uri); err != nil {
						errs = append(errs, config.ValidationError{
							Path:    fmt.Sprintf("oauth.static_clients[%d].redirect_uris[%d]", i, j),
							Message: err.Error(),
						})
					}
				}
			}

			hasArtifactRead := false
			hasArtifactInvoke := false
			for j, scope := range client.AllowedScopes {
				if !mcpOAuthSupportedScopes[scope] {
					errs = append(errs, config.ValidationError{
						Path:    fmt.Sprintf("oauth.static_clients[%d].allowed_scopes[%d]", i, j),
						Message: fmt.Sprintf("unsupported scope %q (allowed: mcp:messaging:read, mcp:messaging, mcp:artifact:read, mcp:artifact:invoke)", scope),
					})
				}
				if scope == "mcp:artifact:read" {
					hasArtifactRead = true
				}
				if scope == "mcp:artifact:invoke" {
					hasArtifactInvoke = true
				}
			}
			if hasArtifactInvoke && !hasArtifactRead {
				errs = append(errs, config.ValidationError{
					Path:    fmt.Sprintf("oauth.static_clients[%d].allowed_scopes", i),
					Message: `scope "mcp:artifact:invoke" requires "mcp:artifact:read"`,
				})
			}
		}
	}

	return errs
}
