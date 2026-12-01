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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// NormalizeSCIMDefaultRole validates and normalizes a SCIM default_role value.
// Only "member" and "viewer" are permitted — "admin" is explicitly disallowed
// so IdP provisioning can never escalate a newly provisioned user to admin.
// An empty string represents an unset field (resolving to SCIMDefaultRole).
func NormalizeSCIMDefaultRole(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "member", "viewer":
		return lower, nil
	case "admin":
		return "", fmt.Errorf("default_role must not be \"admin\"; allowed values are \"member\" or \"viewer\"")
	default:
		return "", fmt.Errorf("default_role must be \"member\" or \"viewer\"")
	}
}

// NormalizeSCIMDeleteMode validates and normalizes a SCIM delete_mode value.
// Only "safe_delete" and "deactivate" are permitted. An empty string represents
// an unset field (resolving to SCIMDefaultDeleteMode).
func NormalizeSCIMDeleteMode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case SCIMDeleteModeSafeDelete, SCIMDeleteModeDeactivate:
		return lower, nil
	default:
		return "", fmt.Errorf("delete_mode must be %q or %q", SCIMDeleteModeSafeDelete, SCIMDeleteModeDeactivate)
	}
}

// Validate checks canonical enum values and numeric bounds on SCIMSettings.
// Empty strings and nil integer pointers are permitted so omitted fields fall
// back to compiled defaults. Non-empty strings must already be in canonical
// normalized form so generic settings writers cannot store unnormalized values.
func (s SCIMSettings) Validate() []config.ValidationError {
	var errs []config.ValidationError
	if norm, err := NormalizeSCIMDefaultRole(s.DefaultRole); err != nil {
		errs = append(errs, config.ValidationError{Path: "default_role", Message: err.Error()})
	} else if s.DefaultRole != "" && norm != s.DefaultRole {
		errs = append(errs, config.ValidationError{
			Path:    "default_role",
			Message: fmt.Sprintf("default_role must be canonical (want %q)", norm),
		})
	}
	if s.MaxTokens != nil {
		if *s.MaxTokens < SCIMMinMaxTokens || *s.MaxTokens > SCIMMaxMaxTokens {
			errs = append(errs, config.ValidationError{
				Path:    "max_tokens",
				Message: fmt.Sprintf("max_tokens must be between %d and %d", SCIMMinMaxTokens, SCIMMaxMaxTokens),
			})
		}
	}
	if s.TokenMaxExpiryDays != nil {
		if *s.TokenMaxExpiryDays < SCIMMinTokenMaxExpiryDays || *s.TokenMaxExpiryDays > SCIMMaxTokenMaxExpiryDays {
			errs = append(errs, config.ValidationError{
				Path:    "token_max_expiry_days",
				Message: fmt.Sprintf("token_max_expiry_days must be between %d and %d", SCIMMinTokenMaxExpiryDays, SCIMMaxTokenMaxExpiryDays),
			})
		}
	}
	if s.RateLimitPerMinute != nil {
		if *s.RateLimitPerMinute < SCIMMinRateLimitPerMinute || *s.RateLimitPerMinute > SCIMMaxRateLimitPerMinute {
			errs = append(errs, config.ValidationError{
				Path:    "rate_limit_per_minute",
				Message: fmt.Sprintf("rate_limit_per_minute must be between %d and %d", SCIMMinRateLimitPerMinute, SCIMMaxRateLimitPerMinute),
			})
		}
	}
	if norm, err := NormalizeSCIMDeleteMode(s.DeleteMode); err != nil {
		errs = append(errs, config.ValidationError{Path: "delete_mode", Message: err.Error()})
	} else if s.DeleteMode != "" && norm != s.DeleteMode {
		errs = append(errs, config.ValidationError{
			Path:    "delete_mode",
			Message: fmt.Sprintf("delete_mode must be canonical (want %q)", norm),
		})
	}
	return errs
}
