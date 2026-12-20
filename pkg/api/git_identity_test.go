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

import "testing"

func TestNormalizeGitIdentityConfig(t *testing.T) {
	tests := []struct {
		name string
		in   *GitIdentityConfig
		want GitIdentityConfig
	}{
		{
			name: "nil_defaults",
			in:   nil,
			want: GitIdentityConfig{Mode: GitIdentityModeDefault},
		},
		{
			name: "empty_mode_defaults",
			in:   &GitIdentityConfig{},
			want: GitIdentityConfig{Mode: GitIdentityModeDefault},
		},
		{
			name: "legacy_bot_normalizes_to_default",
			in:   &GitIdentityConfig{Mode: "bot", Name: "stale", Email: "stale@example.com"},
			want: GitIdentityConfig{Mode: GitIdentityModeDefault},
		},
		{
			name: "custom_trims_name_and_email",
			in:   &GitIdentityConfig{Mode: GitIdentityModeCustom, Name: "  Bot Name  ", Email: " bot@example.com "},
			want: GitIdentityConfig{Mode: GitIdentityModeCustom, Name: "Bot Name", Email: "bot@example.com"},
		},
		{
			name: "delegator_clears_custom_fields",
			in:   &GitIdentityConfig{Mode: GitIdentityModeDelegator, Name: "leftover", Email: "leftover@example.com"},
			want: GitIdentityConfig{Mode: GitIdentityModeDelegator},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeGitIdentityConfig(tc.in)
			if *got != tc.want {
				t.Errorf("NormalizeGitIdentityConfig(%+v) = %+v, want %+v", tc.in, *got, tc.want)
			}
		})
	}
}

func TestValidateGitIdentityConfig(t *testing.T) {
	t.Run("valid_default_clears_name_and_email", func(t *testing.T) {
		cfg := &GitIdentityConfig{Mode: GitIdentityModeDefault, Name: "x", Email: "x@example.com"}
		if errs := ValidateGitIdentityConfig(cfg); len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if cfg.Name != "" || cfg.Email != "" {
			t.Errorf("expected name/email cleared, got %+v", cfg)
		}
	})

	t.Run("valid_delegator_clears_name_and_email", func(t *testing.T) {
		cfg := &GitIdentityConfig{Mode: GitIdentityModeDelegator, Name: "x", Email: "x@example.com"}
		if errs := ValidateGitIdentityConfig(cfg); len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if cfg.Name != "" || cfg.Email != "" {
			t.Errorf("expected name/email cleared, got %+v", cfg)
		}
	})

	t.Run("valid_custom_trims", func(t *testing.T) {
		cfg := &GitIdentityConfig{Mode: GitIdentityModeCustom, Name: " Release Bot ", Email: " release@example.com "}
		if errs := ValidateGitIdentityConfig(cfg); len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if cfg.Name != "Release Bot" || cfg.Email != "release@example.com" {
			t.Errorf("got %+v, want trimmed", cfg)
		}
	})

	t.Run("rejects_legacy_modes_on_write", func(t *testing.T) {
		for _, mode := range []string{"", "bot", "co-authored", "unknown"} {
			cfg := &GitIdentityConfig{Mode: mode}
			errs := ValidateGitIdentityConfig(cfg)
			if len(errs) != 1 || errs[0].Field != "mode" {
				t.Errorf("mode %q: got errs %v, want single mode error", mode, errs)
			}
		}
	})

	t.Run("custom_requires_name_and_email", func(t *testing.T) {
		cfg := &GitIdentityConfig{Mode: GitIdentityModeCustom, Name: "   ", Email: ""}
		errs := ValidateGitIdentityConfig(cfg)
		if len(errs) != 2 {
			t.Fatalf("got %d errs (%v), want 2", len(errs), errs)
		}
	})

	t.Run("custom_rejects_control_chars", func(t *testing.T) {
		cfg := &GitIdentityConfig{Mode: GitIdentityModeCustom, Name: "Bad\nName", Email: "bad\x00@example.com"}
		errs := ValidateGitIdentityConfig(cfg)
		if len(errs) != 2 {
			t.Fatalf("got %d errs (%v), want 2", len(errs), errs)
		}
	})
}
