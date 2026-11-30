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

package githubfetch

import (
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// Kind classifies a GitHub fetch failure.
type Kind = scmfetch.Kind

const (
	KindNotFound           = scmfetch.KindNotFound
	KindAuthRejected       = scmfetch.KindAuthRejected
	KindForbidden          = scmfetch.KindForbidden
	KindRateLimited        = scmfetch.KindRateLimited
	KindTooLarge           = scmfetch.KindTooLarge
	KindTimeout            = scmfetch.KindTimeout
	KindUnreachable        = scmfetch.KindUnreachable
	KindUnsupportedContent = scmfetch.KindUnsupportedContent
	KindUpstream           = scmfetch.KindUpstream
	KindInvalidSource      = scmfetch.KindInvalidSource
)

// Error is a classified GitHub fetch failure. Error() never includes a token,
// URL query string, or redirect URL.
type Error = scmfetch.Error

// ClassifyStatus maps a non-2xx GitHub HTTP status and its allowlisted headers
// and body snippet into a typed *Error.
func ClassifyStatus(status int, header http.Header, body []byte, repo string, cred Credential, now time.Time) *Error {
	base := &Error{
		Provider: scm.GitHub,
		Status:   status,
		Repo:     repo,
		CredKind: cred.Kind,
		Hint:     cred.Hint,
	}
	if cred.IsAnonymous() {
		base.CredKind = CredAnonymous
	}

	switch status {
	case http.StatusNotFound:
		base.Kind = KindNotFound
		return base
	case http.StatusUnauthorized:
		base.Kind = KindAuthRejected
		return base
	case http.StatusTooManyRequests:
		base.Kind = KindRateLimited
		base.RetryAfter = CooldownDuration(header, now)
		return base
	case http.StatusForbidden:
		if IsRateLimitStatus(status, header, body) {
			base.Kind = KindRateLimited
			base.RetryAfter = CooldownDuration(header, now)
			return base
		}
		base.Kind = KindForbidden
		if header != nil && header.Get("X-GitHub-SSO") != "" {
			if base.Hint != "" {
				base.Hint += "; SAML SSO authorization required for this credential"
			} else {
				base.Hint = "SAML SSO authorization required for this credential"
			}
		}
		return base
	case http.StatusUnprocessableEntity:
		if isUnknownRef422(body) {
			base.Kind = KindNotFound
			return base
		}
		base.Kind = KindUpstream
		return base
	default:
		base.Kind = KindUpstream
		if status >= 500 && status <= 599 {
			if _, d, ok := scmfetch.ParseRetryAfterHeader(header, now); ok {
				base.RetryAfter = d
			}
		}
		return base
	}
}

// isUnknownRef422 reports whether a GitHub HTTP 422 response body indicates an
// unknown ref or commit SHA (for example GET /repos/{owner}/{repo}/commits/{ref}
// for a deleted branch, which GitHub rejects with
// {"message":"No commit found for SHA: ..."}).
func isUnknownRef422(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), "no commit found for sha")
}

// ClassifyRemoteFetchError maps a remotefetch error (or generic transport
// error) into a typed *Error. It never copies raw URLs or tokens into the
// returned Error.
func ClassifyRemoteFetchError(err error, repo string, cred Credential, now time.Time) *Error {
	return scmfetch.ClassifyRemoteFetchError(err, scm.GitHub, repo, cred, now, ClassifyStatus)
}
