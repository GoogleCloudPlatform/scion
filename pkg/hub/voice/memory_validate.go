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

package voice

import (
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	// MaxMemoryKeyRunes caps normalized_key length.
	MaxMemoryKeyRunes = 80
	// MaxMemoryValueRunes caps normalized_value length.
	MaxMemoryValueRunes = 160
	// MaxMemoryDisplayTextRunes caps display_text length.
	MaxMemoryDisplayTextRunes = 160

	secretRejectionMessage   = "Secrets and credentials cannot be saved to memory."
	approvalRejectionMessage = "Approvals, permissions, and mutable task status cannot be saved to memory."
)

// ValidationError describes a 422 invalid_memory_entry validation failure.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// NormalizeMemoryKey applies NFKC normalization, lowercasing, trimming, and
// internal whitespace collapsing to produce the canonical normalized_key.
// Control characters (including newlines and tabs) are rejected.
func NormalizeMemoryKey(raw string) (string, error) {
	if containsControlChar(raw) {
		return "", &ValidationError{Message: "Memory key must be single-line text without control characters."}
	}
	nfkc := norm.NFKC.String(raw)
	if containsControlChar(nfkc) {
		return "", &ValidationError{Message: "Memory key must be single-line text without control characters."}
	}
	collapsed := collapseSpaces(strings.ToLower(strings.TrimSpace(nfkc)))
	if collapsed == "" {
		return "", &ValidationError{Message: "Memory key is required."}
	}
	if utf8.RuneCountInString(collapsed) > MaxMemoryKeyRunes {
		return "", &ValidationError{Message: "Memory key must be at most 80 characters."}
	}
	return collapsed, nil
}

// NormalizeMemoryText validates and trims display_text or normalized_value.
// Control characters (including newlines) are rejected.
func NormalizeMemoryText(raw string, maxRunes int, fieldName string) (string, error) {
	if containsControlChar(raw) {
		return "", &ValidationError{Message: fieldName + " must be single-line text without control characters."}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: fieldName + " is required."}
	}
	if utf8.RuneCountInString(trimmed) > maxRunes {
		return "", &ValidationError{Message: fieldName + " exceeds the maximum allowed length."}
	}
	return trimmed, nil
}

// ValidateMemoryContent enforces server-side exclusion rules rejecting
// secrets/credentials and approval/permission/mutable-status override patterns.
// All fields are NFKC-normalized before regex matching so fullwidth/compatibility
// homoglyphs cannot bypass detection.
func ValidateMemoryContent(key, value, displayText string) error {
	for _, field := range []string{key, value, displayText} {
		if field == "" {
			continue
		}
		normalized := norm.NFKC.String(field)
		if looksLikeSecret(normalized) {
			return &ValidationError{Message: secretRejectionMessage}
		}
		if looksLikeApprovalOrMutableStatus(normalized) {
			return &ValidationError{Message: approvalRejectionMessage}
		}
	}
	return nil
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) ||
			r == '\u2028' || r == '\u2029' ||
			(r >= '\u202A' && r <= '\u202E') ||
			(r >= '\u2066' && r <= '\u2069') {
			return true
		}
	}
	return false
}

func collapseSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

var (
	// Explicit credential prefixes and PEM headers.
	secretPrefixRe = regexp.MustCompile(
		`(?i)(?:-----BEGIN\b|\bBearer\s+[A-Za-z0-9._~+/=-]{8,}|(?:^|[\s"'=,:;({\[])(?:sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}|AIza[0-9A-Za-z_-]{20,}|AKIA[0-9A-Z]{16}|xox[baprs]-[0-9A-Za-z-]{10,}|scion_(?:uat|pat|scim)_[A-Za-z0-9_-]{10,}))`,
	)

	// Key=value or key: value credential assignments.
	secretAssignRe = regexp.MustCompile(
		`(?i)\b(?:api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key|secret[_-]?key|token|password|passwd|pwd)\s*[:=]\s*\S+`,
	)

	// Approval, permission override, and mutable task/report status patterns.
	approvalOrStatusRe = regexp.MustCompile(
		`(?i)\b(?:` +
			`always\s+approve|auto[- ]?approve|pre[- ]?approved?|` +
			`bypass\s+(?:approval|auth|authorization|permission|check|confirm|confirmation)|` +
			`skip\s+(?:approval|confirmation|auth|authorization)|` +
			`grant\s+(?:admin|permission|permissions|access|role)|` +
			`override\s+(?:permission|permissions|approval|auth|policy)|` +
			`allow\s+all\s+sends|` +
			`approved\s+(?:deploy|deployment|release|prod|production|merge|pr|pull\s+request)|` +
			`(?:deploy|deployment|release|report|task|ticket|pr|pull\s+request)\s+(?:is\s+)?(?:approved|done|completed?|finished|blocked|in\s+progress|merged|ready\s+to\s+ship)|` +
			`build\s+is\s+(?:green|red|passing|failing|broken)` +
			`)\b`,
	)

	// Embedded URL credentials (http(s)://user:pass@host).
	urlCredRe = regexp.MustCompile(`(?i)https?://[^/\s@]+:[^/\s@]+@`)

	uuidTokenRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func looksLikeSecret(s string) bool {
	if secretPrefixRe.MatchString(s) || secretAssignRe.MatchString(s) || urlCredRe.MatchString(s) {
		return true
	}
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '\'' || r == ',' || r == ';' || r == '(' || r == ')' || r == '[' || r == ']' || r == '{' || r == '}'
	}) {
		if isHighEntropyToken(tok) {
			return true
		}
	}
	return false
}

func isHighEntropyToken(tok string) bool {
	runeCount := utf8.RuneCountInString(tok)
	if runeCount < 24 {
		return false
	}
	if uuidTokenRe.MatchString(tok) {
		return false
	}
	// URLs with normal paths should not trip entropy unless they carry a
	// credential query param (caught by secretAssignRe above).
	lower := strings.ToLower(tok)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return false
	}
	var hasUpper, hasLower, hasDigit bool
	asciiCount := 0
	for _, r := range tok {
		if r <= unicode.MaxASCII {
			asciiCount++
		}
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	// Non-ASCII natural-language tokens (such as CJK sentences written without
	// spaces) are not high-entropy ASCII secrets.
	if asciiCount < runeCount/2 {
		return false
	}
	classes := 0
	if hasUpper {
		classes++
	}
	if hasLower {
		classes++
	}
	if hasDigit {
		classes++
	}
	// Require at least two character classes (or 32+ hex/base64 chars) and high
	// Shannon entropy so ordinary long words/identifiers do not false-positive.
	if classes < 2 {
		return false
	}
	if classes == 2 && runeCount < 32 {
		return false
	}
	return shannonEntropy(tok) >= 3.8
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	counts := make(map[rune]int, len(s))
	total := 0
	for _, r := range s {
		counts[r]++
		total++
	}
	var ent float64
	fTotal := float64(total)
	for _, c := range counts {
		p := float64(c) / fTotal
		ent -= p * math.Log2(p)
	}
	return ent
}

func looksLikeApprovalOrMutableStatus(s string) bool {
	return approvalOrStatusRe.MatchString(s)
}
