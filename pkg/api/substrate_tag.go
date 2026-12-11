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

const maxSubstrateDNSLabelLength = 63

// isValidSubstrateDNSLabel reports whether s is a valid lowercase DNS-1123
// label (1..63 characters, lowercase alphanumeric with interior hyphens).
// Substrate atespace names and tag names both use this grammar.
func isValidSubstrateDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > maxSubstrateDNSLabelLength {
		return false
	}
	return isValidSlug(s)
}

// ValidateSubstrateTagName validates a bare Substrate tag name (without an
// atespace prefix), as accepted by CreateTag and DeleteTag.
func ValidateSubstrateTagName(name string) error {
	if !isValidSubstrateDNSLabel(name) {
		return fmt.Errorf("invalid substrate tag name %q: must be 1-%d lowercase alphanumeric characters or hyphens, starting and ending with an alphanumeric character", name, maxSubstrateDNSLabelLength)
	}
	return nil
}

// ValidateSubstrateTagRef validates a Substrate source_tag reference.
// Accepted forms:
//   - "<tag>" (resolved in the project's own atespace)
//   - "<atespace>/<tag>" (cross-atespace reference to a published tag)
//
// An empty string is invalid; callers that treat empty as "unset" should check
// for empty before calling.
func ValidateSubstrateTagRef(raw string) error {
	_, _, err := ParseSubstrateTagRef(raw, "default")
	return err
}

// ParseSubstrateTagRef parses a Substrate source_tag reference into its target
// atespace and tag name. A bare "<tag>" resolves to defaultAtespace;
// "<atespace>/<tag>" resolves to the named atespace.
func ParseSubstrateTagRef(raw, defaultAtespace string) (atespace, name string, err error) {
	if raw == "" {
		return "", "", fmt.Errorf("substrate source_tag must not be empty")
	}
	if strings.TrimSpace(raw) != raw {
		return "", "", fmt.Errorf("invalid substrate source_tag %q: leading or trailing whitespace is not allowed", raw)
	}
	slashIdx := strings.IndexByte(raw, '/')
	if slashIdx < 0 {
		if err := ValidateSubstrateTagName(raw); err != nil {
			return "", "", fmt.Errorf("invalid substrate source_tag %q: %w", raw, err)
		}
		if defaultAtespace == "" {
			return "", "", fmt.Errorf("substrate source_tag %q requires a default atespace", raw)
		}
		return defaultAtespace, raw, nil
	}

	atespace = raw[:slashIdx]
	name = raw[slashIdx+1:]
	if strings.ContainsRune(name, '/') {
		return "", "", fmt.Errorf("invalid substrate source_tag %q: must be <tag> or <atespace>/<tag>", raw)
	}
	if !isValidSubstrateDNSLabel(atespace) {
		return "", "", fmt.Errorf("invalid substrate source_tag %q: invalid atespace %q (must be a lowercase DNS-1123 label)", raw, atespace)
	}
	if err := ValidateSubstrateTagName(name); err != nil {
		return "", "", fmt.Errorf("invalid substrate source_tag %q: %w", raw, err)
	}
	return atespace, name, nil
}
