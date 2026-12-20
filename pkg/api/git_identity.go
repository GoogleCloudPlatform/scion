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

package api

import (
	"fmt"
	"strings"
)

const (
	// GitIdentityModeDefault uses the neutral fallback identity
	// ("Scion Agent <agent@scion.dev>") unless overridden by existing
	// .gitconfig or GIT_AUTHOR_* / GIT_COMMITTER_* env vars.
	GitIdentityModeDefault = "default"
	// GitIdentityModeCustom attributes commits to the configured Name and Email
	// for both author and committer.
	GitIdentityModeCustom = "custom"
	// GitIdentityModeDelegator attributes commit author to the delegating human
	// (root human Ancestry[0] for sub-agents) and committer to Scion Agent.
	GitIdentityModeDelegator = "delegator"

	// DefaultGitUserName is the neutral fallback git user.name.
	DefaultGitUserName = "Scion Agent"
	// DefaultGitUserEmail is the neutral fallback git user.email.
	DefaultGitUserEmail = "agent@scion.dev"
)

// GitIdentityConfig configures how agent git commits are attributed.
type GitIdentityConfig struct {
	// Mode selects the attribution strategy: "default", "custom", or "delegator".
	Mode string `json:"mode" yaml:"mode"`
	// Name is the git author/committer name (used when mode is "custom").
	Name string `json:"name,omitempty" yaml:"name,omitempty"`
	// Email is the git author/committer email (used when mode is "custom").
	Email string `json:"email,omitempty" yaml:"email,omitempty"`
}

// Clone returns a shallow copy of cfg, or nil if cfg is nil.
func (c *GitIdentityConfig) Clone() *GitIdentityConfig {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

// NormalizeGitIdentityMode maps empty or legacy "bot" mode values to "default".
func NormalizeGitIdentityMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case "", "bot":
		return GitIdentityModeDefault
	default:
		return strings.TrimSpace(mode)
	}
}

// NormalizeGitIdentityConfig returns a normalized copy of cfg for read/runtime
// consumers. Nil, empty, or legacy "bot" values normalize to mode "default".
func NormalizeGitIdentityConfig(cfg *GitIdentityConfig) *GitIdentityConfig {
	if cfg == nil {
		return &GitIdentityConfig{Mode: GitIdentityModeDefault}
	}
	out := &GitIdentityConfig{
		Mode: NormalizeGitIdentityMode(cfg.Mode),
	}
	if out.Mode == GitIdentityModeCustom {
		out.Name = strings.TrimSpace(cfg.Name)
		out.Email = strings.TrimSpace(cfg.Email)
	}
	return out
}

// GitIdentityValidationError describes a field-level validation failure on
// GitIdentityConfig.
type GitIdentityValidationError struct {
	Field   string
	Message string
}

func (e GitIdentityValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidateGitIdentityConfig validates cfg for write/create operations.
// It returns a slice of field-level errors (empty when valid) and normalizes
// whitespace on custom Name/Email (and clears Name/Email for non-custom modes).
func ValidateGitIdentityConfig(cfg *GitIdentityConfig) []GitIdentityValidationError {
	if cfg == nil {
		return nil
	}
	switch cfg.Mode {
	case GitIdentityModeDefault, GitIdentityModeDelegator:
		cfg.Name = ""
		cfg.Email = ""
		return nil
	case GitIdentityModeCustom:
		var errs []GitIdentityValidationError
		cfg.Name = strings.TrimSpace(cfg.Name)
		cfg.Email = strings.TrimSpace(cfg.Email)
		if cfg.Name == "" {
			errs = append(errs, GitIdentityValidationError{
				Field:   "name",
				Message: "name and email are required when mode is 'custom'",
			})
		} else if hasControlChar(cfg.Name) {
			errs = append(errs, GitIdentityValidationError{
				Field:   "name",
				Message: "name must not contain control characters or newlines",
			})
		}
		if cfg.Email == "" {
			errs = append(errs, GitIdentityValidationError{
				Field:   "email",
				Message: "name and email are required when mode is 'custom'",
			})
		} else if hasControlChar(cfg.Email) {
			errs = append(errs, GitIdentityValidationError{
				Field:   "email",
				Message: "email must not contain control characters or newlines",
			})
		}
		return errs
	default:
		return []GitIdentityValidationError{{
			Field:   "mode",
			Message: "mode must be 'default', 'custom', or 'delegator'",
		}}
	}
}
