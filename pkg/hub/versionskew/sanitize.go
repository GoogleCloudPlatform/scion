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

// Package versionskew provides Hub-side sanitization and validation helpers
// for agent startup provenance, startup warnings, and resolved image digests.
package versionskew

import (
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

const (
	// MaxVersionTokenBytes is the maximum length of a version or revision token
	// in AgentReportedRuntime.
	MaxVersionTokenBytes = 64

	// MaxReportedCapabilities is the maximum number of capability tokens
	// accepted in AgentReportedRuntime.Capabilities.
	MaxReportedCapabilities = 32

	// MaxStartupWarnings is the maximum number of startup warning entries
	// accepted on an agent status update.
	MaxStartupWarnings = 10

	// MaxStartupWarningBytes is the maximum length of a single startup warning.
	MaxStartupWarningBytes = 256
)

var (
	capabilityTokenRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	imageDigestRE     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// BoundedPrintable drops every byte outside printable ASCII (0x20..0x7e) from
// s and truncates the result to at most max bytes.
func BoundedPrintable(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	out := make([]byte, 0, min(len(s), max))
	for i := 0; i < len(s) && len(out) < max; i++ {
		if c := s[i]; c >= 0x20 && c <= 0x7e {
			out = append(out, c)
		}
	}
	return string(out)
}

// SanitizeReportedRuntime enforces the Hub boundary bounds on an
// AgentReportedRuntime reported by an agent:
//   - ImageVersion, ImageRevision, SciontoolVersion: trimmed BoundedPrintable(v, 64)
//   - Capabilities: at most 32 unique tokens matching ^[a-z0-9][a-z0-9_-]{0,47}$
//
// Returns nil if in is nil or if all fields are empty after sanitization.
func SanitizeReportedRuntime(in *api.AgentReportedRuntime) *api.AgentReportedRuntime {
	if in == nil {
		return nil
	}
	out := &api.AgentReportedRuntime{
		ImageVersion:     strings.TrimSpace(BoundedPrintable(in.ImageVersion, MaxVersionTokenBytes)),
		ImageRevision:    strings.TrimSpace(BoundedPrintable(in.ImageRevision, MaxVersionTokenBytes)),
		SciontoolVersion: strings.TrimSpace(BoundedPrintable(in.SciontoolVersion, MaxVersionTokenBytes)),
	}
	if len(in.Capabilities) > 0 {
		seen := make(map[string]struct{}, min(len(in.Capabilities), MaxReportedCapabilities))
		caps := make([]string, 0, min(len(in.Capabilities), MaxReportedCapabilities))
		for _, raw := range in.Capabilities {
			if len(caps) >= MaxReportedCapabilities {
				break
			}
			if !capabilityTokenRE.MatchString(raw) {
				continue
			}
			if _, dup := seen[raw]; dup {
				continue
			}
			seen[raw] = struct{}{}
			caps = append(caps, raw)
		}
		if len(caps) > 0 {
			out.Capabilities = caps
		}
	}
	if out.ImageVersion == "" && out.ImageRevision == "" && out.SciontoolVersion == "" && len(out.Capabilities) == 0 {
		return nil
	}
	return out
}

// SanitizeStartupWarnings enforces the Hub boundary bounds on agent startup
// warnings: at most 10 non-empty entries, each trimmed BoundedPrintable(w, 256).
// Returns nil when in is nil or no non-empty warnings remain after sanitization.
func SanitizeStartupWarnings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), MaxStartupWarnings))
	for _, raw := range in {
		if len(out) >= MaxStartupWarnings {
			break
		}
		clean := strings.TrimSpace(BoundedPrintable(raw, MaxStartupWarningBytes))
		if clean == "" {
			continue
		}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeImageDigest validates a broker-reported image digest against
// ^sha256:[0-9a-f]{64}$ and returns it, or "" if invalid.
func SanitizeImageDigest(raw string) string {
	raw = strings.TrimSpace(raw)
	if !imageDigestRE.MatchString(raw) {
		return ""
	}
	return raw
}
