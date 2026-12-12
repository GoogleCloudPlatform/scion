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

// Package templateoverrides implements parsing, strict validation,
// normalization, pruning, and canonical annotation serialization for
// project-level per-template overrides (scion.dev/template-overrides).
package templateoverrides

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

const (
	// MaxEntries is the maximum number of template override entries allowed
	// per project.
	MaxEntries = 100
	// MaxSlugLen is the maximum length of a template slug key.
	MaxSlugLen = 128
	// MaxHarnessConfigLen is the maximum length of a harnessConfig value.
	MaxHarnessConfigLen = 128
	// MaxModelLen is the maximum length of a model value.
	MaxModelLen = 256
	// MinThinkingLevel is the minimum valid thinkingLevel value.
	MinThinkingLevel = 1
	// MaxThinkingLevel is the maximum valid thinkingLevel value.
	MaxThinkingLevel = 100
)

var (
	slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

	allowedOverrideFields = map[string]bool{
		"harnessConfig": true,
		"model":         true,
		"thinkingLevel": true,
	}
)

// NormalizeSlug trims and lowercases a template slug for map lookup and storage.
func NormalizeSlug(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsReservedShellHarnessConfig reports whether hc names the reserved "shell"
// harness config (case-insensitively).
func IsReservedShellHarnessConfig(hc string) bool {
	return strings.EqualFold(strings.TrimSpace(hc), config.ShellHarnessConfigName)
}

// IsEmpty reports whether all override fields are unset.
func IsEmpty(ov hubclient.ProjectTemplateOverride) bool {
	return ov.HarnessConfig == "" && ov.Model == "" && ov.ThinkingLevel == nil
}

// Equal reports whether two override maps are semantically equal, treating
// nil and empty maps as equal.
func Equal(a, b map[string]hubclient.ProjectTemplateOverride) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !overrideEqual(va, vb) {
			return false
		}
	}
	return true
}

func overrideEqual(a, b hubclient.ProjectTemplateOverride) bool {
	if a.HarnessConfig != b.HarnessConfig || a.Model != b.Model {
		return false
	}
	if a.ThinkingLevel == nil && b.ThinkingLevel == nil {
		return true
	}
	if a.ThinkingLevel == nil || b.ThinkingLevel == nil {
		return false
	}
	return *a.ThinkingLevel == *b.ThinkingLevel
}

// DecodeStrictJSON strictly parses and validates a JSON templateOverrides
// object from a PUT body or bundle import.
//
// Enforces:
//   - JSON object shape (null returns nil, nil; {} returns empty non-nil map, nil)
//   - At most MaxEntries entries
//   - Valid template slug keys matching ^[a-z0-9][a-z0-9._-]{0,127}$
//   - Rejection of case-folding slug collisions within the same payload
//   - Exact allow-list of fields inside each entry (harnessConfig, model, thinkingLevel)
//   - Rejection of reserved "shell" harness config and invalid harness-config names
//   - Rejection of model values with control chars, leading '-', or ASCII whitespace
//   - ThinkingLevel in 1..100 when non-nil
//   - Pruning of entries where all three fields are empty/nil
func DecodeStrictJSON(raw json.RawMessage) (map[string]hubclient.ProjectTemplateOverride, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return nil, fmt.Errorf("templateOverrides must be a JSON object: %w", err)
	}
	if len(rawMap) > MaxEntries {
		return nil, fmt.Errorf("templateOverrides: at most %d entries are allowed (got %d)", MaxEntries, len(rawMap))
	}

	out := make(map[string]hubclient.ProjectTemplateOverride, len(rawMap))
	seenRawKey := make(map[string]string, len(rawMap))

	for _, rawKey := range slices.Sorted(maps.Keys(rawMap)) {
		slug := NormalizeSlug(rawKey)
		if !slugPattern.MatchString(slug) {
			return nil, fmt.Errorf("templateOverrides: invalid template slug %q (must match ^[a-z0-9][a-z0-9._-]{0,127}$)", rawKey)
		}
		if prev, dup := seenRawKey[slug]; dup {
			return nil, fmt.Errorf("templateOverrides: duplicate template slug %q (keys %q and %q collide after case folding)", slug, prev, rawKey)
		}
		seenRawKey[slug] = rawKey

		ov, err := decodeStrictEntry(slug, rawMap[rawKey])
		if err != nil {
			return nil, err
		}
		if IsEmpty(ov) {
			continue
		}
		out[slug] = ov
	}

	return out, nil
}

func decodeStrictEntry(slug string, raw json.RawMessage) (hubclient.ProjectTemplateOverride, error) {
	var zero hubclient.ProjectTemplateOverride
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return zero, fmt.Errorf("templateOverrides[%s]: entry must be a JSON object, not null", slug)
	}

	// Verify exact field allow-list before typed decoding so case variants
	// (e.g. "Model" or "harness_config") and disallowed fields ("env", "image")
	// are rejected deterministically.
	var fieldMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fieldMap); err != nil {
		return zero, fmt.Errorf("templateOverrides[%s]: entry must be a JSON object: %w", slug, err)
	}
	for _, fk := range slices.Sorted(maps.Keys(fieldMap)) {
		if !allowedOverrideFields[fk] {
			return zero, fmt.Errorf("templateOverrides[%s]: unknown or disallowed field %q (allowed: harnessConfig, model, thinkingLevel)", slug, fk)
		}
	}

	var ov hubclient.ProjectTemplateOverride
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ov); err != nil {
		return zero, fmt.Errorf("templateOverrides[%s]: %w", slug, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return zero, fmt.Errorf("templateOverrides[%s]: unexpected trailing JSON data", slug)
	}

	return validateAndNormalizeEntry(slug, ov)
}

func validateAndNormalizeEntry(slug string, ov hubclient.ProjectTemplateOverride) (hubclient.ProjectTemplateOverride, error) {
	ov.HarnessConfig = strings.TrimSpace(ov.HarnessConfig)
	if ov.HarnessConfig != "" {
		if len(ov.HarnessConfig) > MaxHarnessConfigLen {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].harnessConfig: exceeds maximum length of %d characters", slug, MaxHarnessConfigLen)
		}
		if hasControlChars(ov.HarnessConfig) {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].harnessConfig: control characters are not allowed", slug)
		}
		if IsReservedShellHarnessConfig(ov.HarnessConfig) {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].harnessConfig: %q is reserved and cannot be used in templateOverrides", slug, config.ShellHarnessConfigName)
		}
		if !api.IsSingleNameComponent(ov.HarnessConfig) {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].harnessConfig: must be a single valid harness-config name", slug)
		}
	}

	ov.Model = strings.TrimSpace(ov.Model)
	if ov.Model != "" {
		if len(ov.Model) > MaxModelLen {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].model: exceeds maximum length of %d characters", slug, MaxModelLen)
		}
		if hasControlChars(ov.Model) {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].model: control characters are not allowed", slug)
		}
		if strings.HasPrefix(ov.Model, "-") {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].model: must not start with '-'", slug)
		}
		if strings.ContainsAny(ov.Model, " \t\r\n") {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].model: must not contain whitespace", slug)
		}
	}

	if ov.ThinkingLevel != nil {
		n := *ov.ThinkingLevel
		if n < MinThinkingLevel || n > MaxThinkingLevel {
			return hubclient.ProjectTemplateOverride{}, fmt.Errorf("templateOverrides[%s].thinkingLevel: invalid value %d (must be between %d and %d)", slug, n, MinThinkingLevel, MaxThinkingLevel)
		}
		val := n
		ov.ThinkingLevel = &val
	}

	return ov, nil
}

// DecodeAny parses and validates a loosely-typed templateOverrides value
// (e.g., map[string]any from a YAML/JSON bundle manifest).
func DecodeAny(raw any) (map[string]hubclient.ProjectTemplateOverride, error) {
	if raw == nil {
		return nil, nil
	}
	switch raw.(type) {
	case map[string]any, map[string]hubclient.ProjectTemplateOverride:
	default:
		return nil, fmt.Errorf("templateOverrides must be an object")
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("templateOverrides: failed to encode value: %w", err)
	}
	return DecodeStrictJSON(b)
}

// ParseAnnotation parses the stored scion.dev/template-overrides annotation JSON.
// Returns nil, nil when raw is empty or yields no non-empty entries.
// Returns an error if raw is malformed JSON so callers can log a WARN and fail closed.
func ParseAnnotation(raw string) (map[string]hubclient.ProjectTemplateOverride, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var parsed map[string]hubclient.ProjectTemplateOverride
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, err
	}
	if len(parsed) == 0 {
		return nil, nil
	}
	out := make(map[string]hubclient.ProjectTemplateOverride, len(parsed))
	for _, k := range slices.Sorted(maps.Keys(parsed)) {
		slug := NormalizeSlug(k)
		if slug == "" {
			continue
		}
		ov := parsed[k]
		ov.HarnessConfig = strings.TrimSpace(ov.HarnessConfig)
		ov.Model = strings.TrimSpace(ov.Model)
		if ov.ThinkingLevel != nil {
			n := *ov.ThinkingLevel
			if n < MinThinkingLevel || n > MaxThinkingLevel {
				ov.ThinkingLevel = nil
			} else {
				val := n
				ov.ThinkingLevel = &val
			}
		}
		if IsEmpty(ov) {
			continue
		}
		out[slug] = ov
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// MarshalAnnotation serializes m into canonical compact JSON for storage in
// project.Annotations["scion.dev/template-overrides"]. Returns "", nil when m
// has no non-empty entries (signaling that the annotation key should be deleted).
func MarshalAnnotation(m map[string]hubclient.ProjectTemplateOverride) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	clean := make(map[string]hubclient.ProjectTemplateOverride, len(m))
	for k, ov := range m {
		slug := NormalizeSlug(k)
		if slug == "" || IsEmpty(ov) {
			continue
		}
		clean[slug] = ov
	}
	if len(clean) == 0 {
		return "", nil
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Lookup returns the override for slug from a raw annotation value, or nil if
// absent. Returns an error only if the stored annotation JSON is corrupt.
func Lookup(rawAnnotation, slug string) (*hubclient.ProjectTemplateOverride, error) {
	normSlug := NormalizeSlug(slug)
	if normSlug == "" || strings.TrimSpace(rawAnnotation) == "" {
		return nil, nil
	}
	m, err := ParseAnnotation(rawAnnotation)
	if err != nil {
		return nil, err
	}
	ov, ok := m[normSlug]
	if !ok {
		return nil, nil
	}
	cp := ov
	if ov.ThinkingLevel != nil {
		n := *ov.ThinkingLevel
		cp.ThinkingLevel = &n
	}
	return &cp, nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
