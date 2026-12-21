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
	"path"
	"path/filepath"
	"strings"
)

// ConventionalHarnessConfigLogoPaths lists the top-level package filenames
// recognised as a zero-config harness-config badge logo when config.yaml omits
// `logo:`, in deterministic priority order.
var ConventionalHarnessConfigLogoPaths = []string{
	"logo.svg",
	"logo.png",
	"logo.webp",
	"logo.jpg",
	"logo.jpeg",
	"logo.gif",
}

// rejectedLogoURISchemes lists URI prefixes rejected explicitly in
// ValidateHarnessConfigLogoPath before path checks so authors get a clear
// error explaining that remote URLs and URI schemes are not supported.
var rejectedLogoURISchemes = []string{
	"http:",
	"https:",
	"file:",
	"gs:",
	"s3:",
	"az:",
	"data:",
	"javascript:",
}

// harnessConfigLogoMIMEByExt maps allowlisted lowercase file extensions to
// their deterministic declared MIME types for NormalizeBrandAsset.
var harnessConfigLogoMIMEByExt = map[string]string{
	".svg":  "image/svg+xml",
	".png":  "image/png",
	".webp": "image/webp",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
}

// ValidateHarnessConfigLogoPath validates a harness-config badge logo path
// declared in config.yaml (or discovered via root convention) and returns its
// canonical package-relative slash path and deterministic declared MIME type.
//
// Remote URLs, URI schemes, absolute paths, path traversal, backslashes,
// whitespace/control characters, non-canonical paths, and unsupported
// extensions are rejected.
func ValidateHarnessConfigLogoPath(raw string) (canonicalPath, declaredMIME string, err error) {
	if raw == "" {
		return "", "", fmt.Errorf("harness-config logo path must not be empty")
	}

	// Reject remote URLs and URI schemes first with a clear message.
	lower := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(lower, "://") {
		return "", "", fmt.Errorf("harness-config logo must be a regular file inside the package; remote URLs are not supported")
	}
	for _, prefix := range rejectedLogoURISchemes {
		if strings.HasPrefix(lower, prefix) {
			return "", "", fmt.Errorf("harness-config logo must be a regular file inside the package; remote URLs and URI schemes are not supported")
		}
	}

	// Reject whitespace, control characters, NUL bytes, and backslashes.
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == 0 || c <= 0x20 || c == 0x7f {
			return "", "", fmt.Errorf("harness-config logo path %q must not contain whitespace or control characters", raw)
		}
		if c == '\\' {
			return "", "", fmt.Errorf("harness-config logo path %q must use forward slashes and not backslashes", raw)
		}
	}

	// Reject absolute paths, ".", "..", and non-canonical paths.
	if strings.HasPrefix(raw, "/") || path.IsAbs(raw) {
		return "", "", fmt.Errorf("harness-config logo path %q must be a package-relative path, not absolute", raw)
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || cleaned != raw {
		return "", "", fmt.Errorf("harness-config logo path %q must be a canonical package-relative path without traversal", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", fmt.Errorf("harness-config logo path %q must not contain path traversal or empty segments", raw)
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(raw)) {
		return "", "", fmt.Errorf("harness-config logo path %q must be local to the package directory", raw)
	}

	ext := strings.ToLower(path.Ext(raw))
	mime, ok := harnessConfigLogoMIMEByExt[ext]
	if !ok {
		return "", "", fmt.Errorf("harness-config logo path %q has unsupported extension %q (allowed: .svg, .png, .webp, .jpg, .jpeg, .gif)", raw, ext)
	}

	return raw, mime, nil
}
