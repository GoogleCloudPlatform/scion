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

package scmfetch

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// Kind classifies an SCM fetch failure.
type Kind string

const (
	KindNotFound           Kind = "not_found"
	KindAuthRejected       Kind = "auth_rejected"
	KindForbidden          Kind = "forbidden"
	KindRateLimited        Kind = "rate_limited"
	KindTooLarge           Kind = "too_large"
	KindTimeout            Kind = "timeout"
	KindUnreachable        Kind = "unreachable"
	KindUnsupportedContent Kind = "unsupported_content"
	KindUpstream           Kind = "upstream"
	KindInvalidSource      Kind = "invalid_source"
)

// Error is a classified SCM fetch failure. Error() never includes a token,
// URL query string, or redirect URL.
type Error struct {
	Kind       Kind
	Provider   scm.Provider // optional; used to name the provider in Error()
	Status     int
	RetryAfter time.Duration
	Repo       string // repository slug when known (e.g. "owner/repo" or "grp/sub/proj")
	CredKind   CredKind
	Hint       string
	// RepoAccessible is true when a synthesized KindNotFound followed an HTTP 200
	// response from the repository (for example, disambiguateRef received an
	// empty matching-refs array or a non-truncated root tree lacked a subpath),
	// proving the credential can read the repo and only the requested ref or path
	// was missing.
	RepoAccessible bool
	// Transient is true for transient network/timeout errors eligible for retry.
	Transient bool
	// Err is the optional wrapped underlying error.
	Err error
}

func (e *Error) Error() string {
	provider := "SCM"
	if e.Provider != "" {
		provider = e.Provider.DisplayName()
	}
	var msg string
	switch e.Kind {
	case KindNotFound:
		if e.CredKind == CredAnonymous {
			msg = provider + " repository, ref, or path not found, or private and no credential is configured"
		} else {
			msg = provider + " repository, ref, or path not found, or the configured credential cannot read it"
		}
	case KindAuthRejected:
		msg = provider + " rejected the configured credential (invalid or expired)"
	case KindForbidden:
		msg = provider + " denied access to the repository"
	case KindRateLimited:
		if e.RetryAfter > 0 {
			msg = fmt.Sprintf("%s rate limit exceeded; retry after %s", provider, e.RetryAfter.Round(time.Second))
		} else {
			msg = provider + " rate limit exceeded"
		}
	case KindTooLarge:
		msg = provider + " source exceeds the size or file count limit"
	case KindTimeout:
		msg = "timed out fetching from " + provider
	case KindUnreachable:
		msg = "could not reach " + provider
	case KindUnsupportedContent:
		msg = provider + " source contains unsupported content"
	case KindInvalidSource:
		msg = "invalid " + provider + " source URL"
	case KindUpstream:
		if e.Status > 0 {
			msg = fmt.Sprintf("%s returned HTTP %d", provider, e.Status)
		} else {
			msg = provider + " returned an invalid or inconsistent response"
		}
	default:
		msg = provider + " fetch failed"
	}
	if e.Repo != "" {
		msg = e.Repo + ": " + msg
	}
	if e.Hint != "" {
		msg += " (" + e.Hint + ")"
	}
	return msg
}

func (e *Error) Unwrap() error {
	return e.Err
}

// StatusClassifier maps a non-2xx HTTP status, allowlisted response headers,
// and bounded body snippet into a typed *Error for a specific SCM provider.
type StatusClassifier func(status int, header http.Header, body []byte, repo string, cred Credential, now time.Time) *Error

// DefaultClassifyStatus maps standard HTTP statuses (404, 401, 403, 429, 5xx)
// into a typed *Error. Provider packages supply a StatusClassifier hook when
// they need provider-specific rules (such as GitHub SSO / secondary rate limits
// or Azure DevOps 203 sign-in pages).
func DefaultClassifyStatus(provider scm.Provider, status int, header http.Header, _ []byte, repo string, cred Credential, now time.Time) *Error {
	base := &Error{
		Provider: provider,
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
	case http.StatusForbidden:
		base.Kind = KindForbidden
		return base
	case http.StatusTooManyRequests:
		base.Kind = KindRateLimited
		base.RetryAfter = CooldownDuration(header, now)
		return base
	default:
		base.Kind = KindUpstream
		if status >= 500 && status <= 599 {
			if _, d, ok := ParseRetryAfterHeader(header, now); ok {
				base.RetryAfter = d
			}
		}
		return base
	}
}

// ClassifyRemoteFetchError maps a remotefetch error (or generic transport
// error) into a typed *Error. When err is a remotefetch.ReasonStatus error,
// classify is called if non-nil; otherwise DefaultClassifyStatus is used.
// It never copies raw URLs or tokens into the returned Error.
func ClassifyRemoteFetchError(err error, provider scm.Provider, repo string, cred Credential, now time.Time, classify StatusClassifier) *Error {
	if err == nil {
		return nil
	}
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	var fe *remotefetch.Error
	if errors.As(err, &fe) {
		switch fe.Reason {
		case remotefetch.ReasonStatus:
			if classify != nil {
				return classify(fe.Status, fe.Header, fe.Body, repo, cred, now)
			}
			return DefaultClassifyStatus(provider, fe.Status, fe.Header, fe.Body, repo, cred, now)
		case remotefetch.ReasonTooLarge:
			return &Error{Kind: KindTooLarge, Provider: provider, Repo: repo, CredKind: cred.Kind}
		case remotefetch.ReasonTimeout:
			return &Error{Kind: KindTimeout, Provider: provider, Repo: repo, CredKind: cred.Kind, Transient: true}
		case remotefetch.ReasonConnect:
			return &Error{Kind: KindUnreachable, Provider: provider, Repo: repo, CredKind: cred.Kind, Transient: true}
		case remotefetch.ReasonResolve,
			remotefetch.ReasonDeniedAddress,
			remotefetch.ReasonHostNotAllowed,
			remotefetch.ReasonRedirects,
			remotefetch.ReasonScheme,
			remotefetch.ReasonPort,
			remotefetch.ReasonHost,
			remotefetch.ReasonBadURL,
			remotefetch.ReasonUserinfo,
			remotefetch.ReasonAuthorization:
			return &Error{Kind: KindUnreachable, Provider: provider, Repo: repo, CredKind: cred.Kind}
		default:
			return &Error{Kind: KindUpstream, Provider: provider, Repo: repo, CredKind: cred.Kind}
		}
	}
	if strings.Contains(strings.ToLower(err.Error()), "deadline exceeded") {
		return &Error{Kind: KindTimeout, Provider: provider, Repo: repo, CredKind: cred.Kind}
	}
	return &Error{Kind: KindUnreachable, Provider: provider, Repo: repo, CredKind: cred.Kind}
}
