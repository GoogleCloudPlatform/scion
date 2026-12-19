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
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// EnvGitSparsePaths is the container environment variable carrying the
	// JSON-encoded list of cone-mode sparse-checkout directory paths from the
	// runtime broker to sciontool init.
	EnvGitSparsePaths = "SCION_GIT_SPARSE_PATHS"

	// MaxSparsePaths caps the number of distinct sparse_paths entries.
	MaxSparsePaths = 256

	// MaxSparsePathLen caps the byte length of a single sparse_paths entry.
	MaxSparsePathLen = 1024
)

// ValidateSparsePath validates and normalizes a single cone-mode sparse-checkout
// directory path relative to the repository root. Trailing slashes are trimmed.
//
// Rejects empty/whitespace-only entries, leading/trailing whitespace, invalid
// UTF-8, ASCII control characters (including NUL, newline, tab, DEL), leading
// '-' (git flag injection), leading '/' (absolute paths), backslashes, glob
// metacharacters invalid in cone mode ('*', '?', '[', ']'), empty segments,
// '.' / '..' traversal segments, and '.git' segments.
func ValidateSparsePath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("sparse_paths entry must not be empty")
	}
	if len(raw) > MaxSparsePathLen {
		return "", fmt.Errorf("sparse_paths entry exceeds maximum length of %d bytes", MaxSparsePathLen)
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("sparse_paths entry must be valid UTF-8")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("sparse_paths entry %q contains control character", raw)
		}
	}
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("sparse_paths entry %q must not have leading or trailing whitespace", raw)
	}
	if strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("sparse_paths entry %q must not start with '-'", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("sparse_paths entry %q must be a relative path (no leading '/')", raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("sparse_paths entry %q must use forward slashes (no '\\')", raw)
	}
	if strings.ContainsAny(raw, "*?[]") {
		return "", fmt.Errorf("sparse_paths entry %q must not contain glob characters (*, ?, [, ])", raw)
	}

	normalized := strings.TrimRight(raw, "/")
	if normalized == "" {
		return "", fmt.Errorf("sparse_paths entry %q must not be empty", raw)
	}
	if normalized != strings.TrimSpace(normalized) {
		return "", fmt.Errorf("sparse_paths entry %q must not have leading or trailing whitespace", raw)
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "" {
			return "", fmt.Errorf("sparse_paths entry %q contains an empty path segment", raw)
		}
		if seg != strings.TrimSpace(seg) {
			return "", fmt.Errorf("sparse_paths entry %q contains segment with leading or trailing whitespace", raw)
		}
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("sparse_paths entry %q must not contain %q segment", raw, seg)
		}
		if strings.EqualFold(seg, ".git") {
			return "", fmt.Errorf("sparse_paths entry %q must not contain %q segment", raw, seg)
		}
	}
	return normalized, nil
}

// NormalizeSparsePaths validates, trims trailing slashes, and deduplicates
// paths while preserving order. Returns nil, nil when paths is empty.
func NormalizeSparsePaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		norm, err := ValidateSparsePath(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
		if len(out) > MaxSparsePaths {
			return nil, fmt.Errorf("sparse_paths exceeds maximum of %d entries", MaxSparsePaths)
		}
	}
	return out, nil
}

// ValidateSparsePaths reports whether every entry in paths is a valid cone-mode
// sparse-checkout directory path and within MaxSparsePaths.
func ValidateSparsePaths(paths []string) error {
	_, err := NormalizeSparsePaths(paths)
	return err
}

// EncodeSparsePathsEnv validates, normalizes, and JSON-encodes paths for
// EnvGitSparsePaths. Returns "", nil when paths is empty.
func EncodeSparsePathsEnv(paths []string) (string, error) {
	norm, err := NormalizeSparsePaths(paths)
	if err != nil {
		return "", err
	}
	if len(norm) == 0 {
		return "", nil
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "", fmt.Errorf("encode %s: %w", EnvGitSparsePaths, err)
	}
	return string(b), nil
}

// ParseSparsePathsEnv decodes and strictly validates EnvGitSparsePaths.
// Returns nil, nil when raw is empty or whitespace-only.
func ParseSparsePathsEnv(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal([]byte(raw), &paths); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", EnvGitSparsePaths, err)
	}
	return NormalizeSparsePaths(paths)
}
