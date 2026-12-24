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

package cliupdate

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

// ansiEscapeRE matches ANSI CSI, OSC, and 2-byte ESC sequences.
var ansiEscapeRE = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

// StripControlChars removes ANSI escape sequences and ASCII/C1 control
// characters from s so untrusted remote strings cannot forge terminal output
// or inject escape sequences into stderr.
func StripControlChars(s string) string {
	s = ansiEscapeRE.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// SanitizeVersionForDisplay returns v unchanged when it is a valid release tag
// (update.IsReleaseTag), or strips ANSI/control characters otherwise.
func SanitizeVersionForDisplay(v string) string {
	if update.IsReleaseTag(v) {
		return v
	}
	return StripControlChars(v)
}

// RedactURL strips userinfo, query strings (such as jwt=, sig=, token=),
// fragments, and terminal control characters from a URL before logging,
// printing, or returning errors.
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}
	if u, ok := urlredact.HostAndPath(raw); ok {
		return StripControlChars(u.String())
	}
	// Fallback for malformed or undelimited URLs: strip query/fragment and
	// delegate userinfo masking to urlredact.
	redacted := urlredact.RedactUserInfo(raw)
	if i := strings.IndexAny(redacted, "?#"); i >= 0 {
		redacted = redacted[:i]
	}
	return StripControlChars(redacted)
}

// urlInTextRE finds http(s) or other scheme:// URLs embedded in error text.
var urlInTextRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// RedactURLInText redacts userinfo, query strings, and fragments from every
// URL appearing in text (for example, net/http error strings that quote
// redirected signed download URLs containing jwt=, sig=, or token=).
func RedactURLInText(text string) string {
	if text == "" {
		return ""
	}
	// First apply shared userinfo redaction across the full text.
	text = urlredact.RedactUserInfoIn(text, urlredact.Mask)
	// Then strip query strings and fragments from every URL token.
	return urlInTextRE.ReplaceAllStringFunc(text, func(tok string) string {
		trimmed := strings.TrimRight(tok, ".,;:!?)]}>")
		suffix := tok[len(trimmed):]
		if u, err := url.Parse(trimmed); err == nil {
			u.User = nil
			u.RawQuery = ""
			u.ForceQuery = false
			u.Fragment = ""
			u.RawFragment = ""
			return u.String() + suffix
		}
		if i := strings.IndexAny(trimmed, "?#"); i >= 0 {
			trimmed = trimmed[:i]
		}
		return trimmed + suffix
	})
}
