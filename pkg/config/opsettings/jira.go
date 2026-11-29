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

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/google/uuid"
)

// NormalizeJiraSiteURL validates and normalizes a Jira Cloud site URL:
// HTTPS only, host must match a single-label *.atlassian.net subdomain,
// no userinfo or explicit port, and path/query/fragment/trailing slash
// stripped. An empty string is valid and represents an unconfigured site.
func NormalizeJiraSiteURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid site_url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("site_url must use https")
	}
	if u.User != nil {
		return "", fmt.Errorf("site_url must not contain userinfo")
	}
	if u.Port() != "" {
		return "", fmt.Errorf("site_url must not specify an explicit port")
	}
	host := strings.ToLower(u.Hostname())
	if !isAllowedAtlassianSiteHost(host) {
		return "", fmt.Errorf("site_url host must match *.atlassian.net")
	}
	return "https://" + host, nil
}

func isAllowedAtlassianSiteHost(host string) bool {
	const suffix = ".atlassian.net"
	if !strings.HasSuffix(host, suffix) {
		return false
	}
	sub := strings.TrimSuffix(host, suffix)
	if sub == "" || strings.Contains(sub, ".") {
		return false
	}
	if sub[0] == '-' || sub[len(sub)-1] == '-' {
		return false
	}
	for i := 0; i < len(sub); i++ {
		c := sub[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// NormalizeJiraHTTPSURL validates and normalizes an HTTPS URL field in the
// jira section (mcp_url, api_base_url, auth_url). An empty string is valid.
func NormalizeJiraHTTPSURL(field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%s must use https", field)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not contain userinfo", field)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("%s must include a host", field)
	}
	u.Scheme = "https"
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// NormalizeJiraCloudID validates and normalizes an Atlassian Cloud UUID.
// An empty string is valid.
func NormalizeJiraCloudID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("cloud_id must be a valid UUID")
	}
	return parsed.String(), nil
}

// Validate checks the cross-field URL and UUID invariants on JiraSettings.
// Empty values are permitted so an unconfigured site remains valid.
// Non-empty values must already be in canonical normalized form so generic
// settings writers cannot store unnormalized URLs or UUIDs.
func (j JiraSettings) Validate() []config.ValidationError {
	var errs []config.ValidationError
	if norm, err := NormalizeJiraSiteURL(j.SiteURL); err != nil {
		errs = append(errs, config.ValidationError{Path: "site_url", Message: err.Error()})
	} else if j.SiteURL != "" && norm != j.SiteURL {
		errs = append(errs, config.ValidationError{Path: "site_url", Message: fmt.Sprintf("site_url must be canonical (want %q)", norm)})
	}
	if norm, err := NormalizeJiraCloudID(j.CloudID); err != nil {
		errs = append(errs, config.ValidationError{Path: "cloud_id", Message: err.Error()})
	} else if j.CloudID != "" && norm != j.CloudID {
		errs = append(errs, config.ValidationError{Path: "cloud_id", Message: fmt.Sprintf("cloud_id must be canonical lowercase UUID (want %q)", norm)})
	}
	if norm, err := NormalizeJiraHTTPSURL("mcp_url", j.MCPURL); err != nil {
		errs = append(errs, config.ValidationError{Path: "mcp_url", Message: err.Error()})
	} else if j.MCPURL != "" && norm != j.MCPURL {
		errs = append(errs, config.ValidationError{Path: "mcp_url", Message: fmt.Sprintf("mcp_url must be canonical (want %q)", norm)})
	}
	if norm, err := NormalizeJiraHTTPSURL("api_base_url", j.APIBaseURL); err != nil {
		errs = append(errs, config.ValidationError{Path: "api_base_url", Message: err.Error()})
	} else if j.APIBaseURL != "" && norm != j.APIBaseURL {
		errs = append(errs, config.ValidationError{Path: "api_base_url", Message: fmt.Sprintf("api_base_url must be canonical (want %q)", norm)})
	}
	if norm, err := NormalizeJiraHTTPSURL("auth_url", j.AuthURL); err != nil {
		errs = append(errs, config.ValidationError{Path: "auth_url", Message: err.Error()})
	} else if j.AuthURL != "" && norm != j.AuthURL {
		errs = append(errs, config.ValidationError{Path: "auth_url", Message: fmt.Sprintf("auth_url must be canonical (want %q)", norm)})
	}
	return errs
}
