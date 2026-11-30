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

package gitlabfetch

import (
	"bytes"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// ClassifyStatus maps a non-2xx GitLab HTTP status, allowlisted response
// headers, and bounded body snippet into a typed *scmfetch.Error.
//
// Classification rules:
//   - 404 JSON: KindNotFound (same as GitHub; GitLab returns 404 for both
//     missing repos and private repos without access).
//   - 401: KindAuthRejected.
//   - 403: KindRateLimited if rate-limit headers indicate exhaustion, else
//     KindForbidden.
//   - 429: KindRateLimited with RetryAfter derived from Retry-After or
//     RateLimit-Reset / X-RateLimit-Reset.
//   - 203 or HTML response on a non-5xx, non-429 status (e.g. sign-in page):
//     KindAuthRejected.
//   - 5xx / other: KindUpstream (preserving Retry-After on 5xx).
func ClassifyStatus(status int, header http.Header, body []byte, repo string, cred scmfetch.Credential, now time.Time) *scmfetch.Error {
	base := &scmfetch.Error{
		Provider: scm.GitLab,
		Status:   status,
		Repo:     repo,
		CredKind: cred.Kind,
		Hint:     cred.Hint,
	}
	if cred.IsAnonymous() {
		base.CredKind = scmfetch.CredAnonymous
	}

	if status == http.StatusTooManyRequests {
		base.Kind = scmfetch.KindRateLimited
		base.RetryAfter = scmfetch.CooldownDuration(header, now)
		return base
	}

	if status >= 500 && status <= 599 {
		base.Kind = scmfetch.KindUpstream
		if _, d, ok := scmfetch.ParseRetryAfterHeader(header, now); ok {
			base.RetryAfter = d
		}
		return base
	}

	if status == http.StatusNonAuthoritativeInfo || isHTMLResponse(header, body) {
		base.Kind = scmfetch.KindAuthRejected
		return base
	}

	switch status {
	case http.StatusNotFound:
		base.Kind = scmfetch.KindNotFound
		return base
	case http.StatusUnauthorized:
		base.Kind = scmfetch.KindAuthRejected
		return base
	case http.StatusForbidden:
		if isRateLimited(header) {
			base.Kind = scmfetch.KindRateLimited
			base.RetryAfter = scmfetch.CooldownDuration(header, now)
			return base
		}
		base.Kind = scmfetch.KindForbidden
		return base
	default:
		base.Kind = scmfetch.KindUpstream
		return base
	}
}

// ClassifyRemoteFetchError maps a remotefetch error (or generic transport
// error) into a typed *scmfetch.Error using GitLab's status classifier.
// Error strings never contain tokens, query strings, or redirect URLs.
func ClassifyRemoteFetchError(err error, repo string, cred scmfetch.Credential, now time.Time) *scmfetch.Error {
	return scmfetch.ClassifyRemoteFetchError(err, scm.GitLab, repo, cred, now, ClassifyStatus)
}

func isRateLimited(header http.Header) bool {
	if header == nil {
		return false
	}
	for _, key := range []string{"RateLimit-Remaining", "X-RateLimit-Remaining"} {
		if strings.TrimSpace(header.Get(key)) == "0" {
			return true
		}
	}
	return false
}

func isHTMLResponse(header http.Header, body []byte) bool {
	if header != nil {
		ct := strings.ToLower(strings.TrimSpace(header.Get("Content-Type")))
		if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml+xml") {
			return true
		}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	// Check prefix case-insensitively without allocating a full copy of body.
	prefixLen := len(trimmed)
	if prefixLen > 16 {
		prefixLen = 16
	}
	lower := strings.ToLower(string(trimmed[:prefixLen]))
	return strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html")
}
