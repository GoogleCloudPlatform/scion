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

package adofetch

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// ClassifyStatus maps a non-2xx (or 203/HTML sign-in or 3xx sign-in redirect)
// Azure DevOps HTTP status, allowlisted response headers, and bounded body
// snippet into a typed *scmfetch.Error.
//
// Classification rules:
//   - 429: KindRateLimited with RetryAfter derived from Retry-After or
//     X-RateLimit-Reset / RateLimit-Reset.
//   - 5xx: KindUpstream (preserving Retry-After if present).
//   - 203 Non-Authoritative Information (Azure DevOps sign-in page):
//     KindAuthRejected.
//   - 3xx redirect to a sign-in page or any host other than dev.azure.com:
//     KindAuthRejected (never echoing Location); other 3xx: KindUnreachable.
//   - 404: KindNotFound (even when ADO returns an HTML 404 page for an
//     unknown organization).
//   - 401: KindAuthRejected.
//   - 403: KindRateLimited if X-RateLimit-Remaining is "0" or Retry-After is
//     set, else KindForbidden.
//   - HTML response on any other non-404 status (e.g. 200 sign-in page):
//     KindAuthRejected.
//   - other: KindUpstream.
func ClassifyStatus(status int, header http.Header, body []byte, repo string, cred scmfetch.Credential, now time.Time) *scmfetch.Error {
	base := &scmfetch.Error{
		Provider: scm.AzureDevOps,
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

	if status == http.StatusNonAuthoritativeInfo {
		base.Kind = scmfetch.KindAuthRejected
		return base
	}

	if status >= 300 && status <= 399 {
		if isAuthRedirect(header) {
			base.Kind = scmfetch.KindAuthRejected
			return base
		}
		base.Kind = scmfetch.KindUnreachable
		return base
	}

	if status == http.StatusNotFound {
		base.Kind = scmfetch.KindNotFound
		return base
	}

	if status == http.StatusUnauthorized {
		base.Kind = scmfetch.KindAuthRejected
		return base
	}

	if status == http.StatusForbidden {
		if isRateLimited(header) {
			base.Kind = scmfetch.KindRateLimited
			base.RetryAfter = scmfetch.CooldownDuration(header, now)
			return base
		}
		base.Kind = scmfetch.KindForbidden
		return base
	}

	if isHTMLResponse(header, body) {
		base.Kind = scmfetch.KindAuthRejected
		return base
	}

	base.Kind = scmfetch.KindUpstream
	return base
}

// ClassifyRemoteFetchError maps a remotefetch error (or generic transport
// error) into a typed *scmfetch.Error using Azure DevOps's status classifier.
//
// Deliberate deviation from design §9 ("non-allowlisted redirect fails as
// unreachable"): live verification confirmed that legitimate Azure DevOps
// API/blob/zip endpoints on dev.azure.com do not redirect, whereas
// unauthenticated or rejected requests receive a 302 redirect off
// dev.azure.com to the sign-in portal (*.vssps.visualstudio.com/_signin).
// Because the ADO doer refuses all redirects (DisableRedirects: true) and
// remotefetch does not surface the Location header, any remotefetch
// ReasonRedirects on ADO is classified as KindAuthRejected without echoing any
// Location URL. Error strings never contain tokens, query strings, or redirect
// URLs.
func ClassifyRemoteFetchError(err error, repo string, cred scmfetch.Credential, now time.Time) *scmfetch.Error {
	var fe *remotefetch.Error
	if errors.As(err, &fe) && fe.Reason == remotefetch.ReasonRedirects {
		ck := cred.Kind
		if cred.IsAnonymous() {
			ck = scmfetch.CredAnonymous
		}
		return &scmfetch.Error{
			Kind:     scmfetch.KindAuthRejected,
			Provider: scm.AzureDevOps,
			Repo:     repo,
			CredKind: ck,
			Hint:     cred.Hint,
		}
	}
	return scmfetch.ClassifyRemoteFetchError(err, scm.AzureDevOps, repo, cred, now, ClassifyStatus)
}

func isAuthRedirect(header http.Header) bool {
	if header == nil {
		return true
	}
	loc := strings.TrimSpace(header.Get("Location"))
	if loc == "" {
		return true
	}
	u, err := url.Parse(loc)
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasSuffix(host, ".vssps.visualstudio.com") && strings.HasPrefix(u.Path, "/_signin") {
		return true
	}
	if host != "" && host != defaultWebHost {
		return true
	}
	if strings.HasPrefix(strings.ToLower(u.Path), "/_signin") {
		return true
	}
	return false
}

func isRateLimited(header http.Header) bool {
	if header == nil {
		return false
	}
	for _, key := range []string{"X-RateLimit-Remaining", "RateLimit-Remaining"} {
		if strings.TrimSpace(header.Get(key)) == "0" {
			return true
		}
	}
	return strings.TrimSpace(header.Get("Retry-After")) != ""
}

func isHTMLResponse(header http.Header, body []byte) bool {
	if header != nil {
		ct := strings.ToLower(strings.TrimSpace(header.Get("Content-Type")))
		if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml+xml") {
			return true
		}
	}
	trimmed := bytes.TrimSpace(body)
	// Strip UTF-8 BOM if present (observed on Azure DevOps HTML responses).
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xef, 0xbb, 0xbf})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 {
		return false
	}
	prefixLen := len(trimmed)
	if prefixLen > 16 {
		prefixLen = 16
	}
	lower := strings.ToLower(string(trimmed[:prefixLen]))
	return strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html")
}
