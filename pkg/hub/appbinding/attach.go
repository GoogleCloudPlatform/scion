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

package appbinding

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AttachValidationError represents a 422 validation error on an attach request.
type AttachValidationError struct {
	Field   string
	Message string
}

func (e *AttachValidationError) Error() string {
	return e.Message
}

// ResolvedAttachSource is the validated, composed source specification for
// POST /api/v1/projects/{id}/app/attach.
type ResolvedAttachSource struct {
	Kind         string // store.AppSourceKindSCM or store.AppSourceKindLocal
	EffectiveURL string // composed URL (or raw local path for local)
	StoredURL    string // credential-, query-, and fragment-free URL to persist
	Ref          string // effective ref (for SCM)
}

// ValidateAttachRef validates a git ref (branch, tag, or commit SHA) for
// attach requests, rejecting path traversal, control characters, whitespace,
// query/fragment injection, percent-encoding, and malformed segments.
func ValidateAttachRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("ref must not be empty")
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return fmt.Errorf("ref must not start or end with '/'")
	}
	if strings.Contains(ref, "..") {
		return fmt.Errorf("ref must not contain '..'")
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return fmt.Errorf("ref must not contain control characters")
		}
		if unicode.IsSpace(r) {
			return fmt.Errorf("ref must not contain whitespace")
		}
		switch r {
		case '?', '#', '\\', '%', ':', '@':
			return fmt.Errorf("ref contains forbidden character %q", r)
		}
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("ref contains invalid path segment %q", seg)
		}
	}
	return nil
}

// ValidateAttachSubPath validates an optional repository sub-path for attach.
func ValidateAttachSubPath(subPath string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(subPath), "/")
	if trimmed == "" {
		return "", nil
	}
	if strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("subPath must not contain '..'")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", fmt.Errorf("subPath must not contain control characters")
		}
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("subPath must not contain whitespace")
		}
		switch r {
		case '?', '#', '\\', '%', ':', '@':
			return "", fmt.Errorf("subPath contains forbidden character %q", r)
		}
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("subPath contains invalid path segment %q", seg)
		}
	}
	return trimmed, nil
}

// ResolveAttachSource validates sourceURL, sourceKind, ref, and subPath and
// composes the effective fetch URL and clean stored URL.
func ResolveAttachSource(sourceURL, sourceKind, ref, subPath string) (ResolvedAttachSource, error) {
	if hasControlChars(sourceURL) {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "sourceUrl must not contain control characters",
		}
	}
	rawURL := strings.TrimSpace(sourceURL)
	if rawURL == "" {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "sourceUrl is required",
		}
	}

	kind := strings.TrimSpace(sourceKind)
	if kind != "" && kind != store.AppSourceKindSCM && kind != store.AppSourceKindLocal {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceKind",
			Message: "sourceKind must be \"scm\" or \"local\"",
		}
	}

	cleanRef := strings.TrimSpace(ref)
	if ref != "" {
		if err := ValidateAttachRef(ref); err != nil {
			return ResolvedAttachSource{}, &AttachValidationError{
				Field:   "ref",
				Message: err.Error(),
			}
		}
	}

	cleanSub := ""
	if strings.TrimSpace(subPath) != "" {
		var err error
		cleanSub, err = ValidateAttachSubPath(subPath)
		if err != nil {
			return ResolvedAttachSource{}, &AttachValidationError{
				Field:   "subPath",
				Message: err.Error(),
			}
		}
	}

	isLocal := kind == store.AppSourceKindLocal || (kind == "" && IsLocalSourceRef(rawURL))
	if isLocal {
		if cleanRef != "" {
			return ResolvedAttachSource{}, &AttachValidationError{
				Field:   "ref",
				Message: "ref is not supported for local application sources",
			}
		}
		if cleanSub != "" {
			return ResolvedAttachSource{}, &AttachValidationError{
				Field:   "subPath",
				Message: "subPath is not supported for local application sources",
			}
		}
		return ResolvedAttachSource{
			Kind:         store.AppSourceKindLocal,
			EffectiveURL: rawURL,
			StoredURL:    rawURL,
		}, nil
	}

	orig, err := url.Parse(rawURL)
	if err != nil || orig.Scheme == "" || orig.Host == "" {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "sourceUrl must be a valid remote URL",
		}
	}
	if orig.User != nil {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "sourceUrl must not contain userinfo credentials",
		}
	}
	if orig.Fragment != "" {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "sourceUrl must not contain a URL fragment",
		}
	}
	queryRef := ""
	if orig.RawQuery != "" {
		q := orig.Query()
		for k := range q {
			if k != "ref" {
				return ResolvedAttachSource{}, &AttachValidationError{
					Field:   "sourceUrl",
					Message: fmt.Sprintf("sourceUrl must not contain unexpected query parameter %q", k),
				}
			}
		}
		queryRef = strings.TrimSpace(q.Get("ref"))
		if queryRef != "" {
			if err := ValidateAttachRef(queryRef); err != nil {
				return ResolvedAttachSource{}, &AttachValidationError{
					Field:   "sourceUrl",
					Message: "invalid ref query parameter: " + err.Error(),
				}
			}
			if cleanRef != "" && cleanRef != queryRef {
				return ResolvedAttachSource{}, &AttachValidationError{
					Field:   "ref",
					Message: "sourceUrl already specifies a ref query parameter; omit ref or pass the base repository URL",
				}
			}
		}
	}

	parts := strings.Split(strings.Trim(orig.Path, "/"), "/")
	hasTreeOrBlob := false
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "tree" || parts[i] == "blob" {
			hasTreeOrBlob = true
			break
		}
	}

	if hasTreeOrBlob {
		if cleanRef != "" || cleanSub != "" {
			return ResolvedAttachSource{}, &AttachValidationError{
				Field:   "sourceUrl",
				Message: "sourceUrl already embeds a ref/sub-path; omit ref and subPath or pass the base repository URL",
			}
		}
		effectiveRef := ExtractSourceRef(orig.String())
		stored := cleanStoredURL(orig)
		return ResolvedAttachSource{
			Kind:         store.AppSourceKindSCM,
			EffectiveURL: stored,
			StoredURL:    stored,
			Ref:          effectiveRef,
		}, nil
	}

	composed := *orig
	composed.RawQuery = ""
	composed.Fragment = ""
	composed.User = nil

	effectiveRef := cleanRef
	if effectiveRef == "" {
		effectiveRef = queryRef
	}

	if effectiveRef != "" || cleanSub != "" {
		basePath := strings.TrimSuffix(strings.TrimRight(composed.Path, "/"), ".git")
		targetRef := effectiveRef
		if targetRef == "" {
			targetRef = "main"
		}
		composed.Path = basePath + "/tree/" + targetRef
		if cleanSub != "" {
			composed.Path += "/" + cleanSub
		}
	}

	finalStr := composed.String()
	parsed, err := url.Parse(finalStr)
	if err != nil {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "failed to parse composed sourceUrl",
		}
	}
	if parsed.Scheme != orig.Scheme || parsed.Host != orig.Host || parsed.User != nil || parsed.Fragment != "" {
		return ResolvedAttachSource{}, &AttachValidationError{
			Field:   "sourceUrl",
			Message: "composed sourceUrl altered scheme, host, userinfo, or fragment",
		}
	}

	return ResolvedAttachSource{
		Kind:         store.AppSourceKindSCM,
		EffectiveURL: finalStr,
		StoredURL:    cleanStoredURL(parsed),
		Ref:          effectiveRef,
	}, nil
}

func cleanStoredURL(u *url.URL) string {
	cp := *u
	cp.User = nil
	cp.RawQuery = ""
	cp.Fragment = ""
	return cp.String()
}
