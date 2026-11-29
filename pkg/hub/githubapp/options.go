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

package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// MaxRepoOptionValues caps the number of label or branch names returned
	// by ListLabels and ListBranches (M5 §3.1).
	MaxRepoOptionValues = 200

	optionsPageSize = 100

	// defaultOptionsRequestTimeout bounds outbound label/branch listing calls
	// when the caller has not already set a context deadline.
	defaultOptionsRequestTimeout = 10 * time.Second
)

// Error codes for repository options listing failures.
const (
	ErrCodeOptionsUnauthorized  = "options_unauthorized"
	ErrCodeOptionsForbidden     = "options_forbidden"
	ErrCodeOptionsNotFound      = "options_not_found"
	ErrCodeOptionsRateLimited   = "rate_limited"
	ErrCodeOptionsRequestFailed = "options_request_failed"
)

// OptionsAPIError classifies GitHub API errors during ListLabels/ListBranches.
// Message and Error() carry fixed, content-free text only — never upstream text.
type OptionsAPIError struct {
	ErrorCode  string
	StatusCode int
	Message    string
	Err        error
}

func (e *OptionsAPIError) Error() string {
	return fmt.Sprintf("github app options error (%s): %s", e.ErrorCode, e.Message)
}

func (e *OptionsAPIError) Unwrap() error {
	return e.Err
}

// ListLabels lists repository label names (`GET /repos/{owner}/{repo}/labels`),
// paginating with per_page=100 up to MaxRepoOptionValues (200) entries.
// Returns (values, truncated, err).
func (c *Client) ListLabels(ctx context.Context, installationToken, owner, repo string) ([]string, bool, error) {
	return c.listRepoNamedItems(ctx, installationToken, owner, repo, "labels")
}

// ListBranches lists repository branch names (`GET /repos/{owner}/{repo}/branches`),
// paginating with per_page=100 up to MaxRepoOptionValues (200) entries.
// Returns (values, truncated, err).
func (c *Client) ListBranches(ctx context.Context, installationToken, owner, repo string) ([]string, bool, error) {
	return c.listRepoNamedItems(ctx, installationToken, owner, repo, "branches")
}

func (c *Client) listRepoNamedItems(ctx context.Context, installationToken, owner, repo, resource string) ([]string, bool, error) {
	if strings.TrimSpace(installationToken) == "" {
		return nil, false, &OptionsAPIError{
			ErrorCode: ErrCodeOptionsRequestFailed,
			Message:   "installation token is required",
		}
	}
	if !isSafeGitHubPathSegment(owner) || !isSafeGitHubPathSegment(repo) {
		return nil, false, &OptionsAPIError{
			ErrorCode: ErrCodeOptionsRequestFailed,
			Message:   "invalid repository owner or name",
		}
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOptionsRequestTimeout)
		defer cancel()
	}

	values := make([]string, 0)
	seen := make(map[string]struct{})
	truncated := false
	page := 1

	for {
		perPage := optionsPageSize
		probeOnly := len(values) >= MaxRepoOptionValues
		if probeOnly {
			perPage = 1
		}

		endpoint := fmt.Sprintf("%s/repos/%s/%s/%s?per_page=%d&page=%d",
			c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), resource, perPage, page)

		items, linkHeader, err := c.fetchNamedItemsPage(ctx, installationToken, endpoint)
		if err != nil {
			return nil, false, err
		}

		if probeOnly {
			if len(items) > 0 {
				truncated = true
			}
			break
		}

		for _, item := range items {
			name := strings.TrimSpace(item.Name)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			if len(values) >= MaxRepoOptionValues {
				truncated = true
				break
			}
			seen[name] = struct{}{}
			values = append(values, name)
		}

		if truncated {
			break
		}
		if len(items) < perPage {
			break
		}
		if len(values) >= MaxRepoOptionValues {
			// When GitHub includes a Link header, rely on rel="next" to avoid
			// an extra round trip. When no Link header is present, probe the
			// next page with per_page=1 to distinguish exactly 200 items from >200.
			if linkHeader != "" {
				if hasLinkRelNext(linkHeader) {
					truncated = true
				}
				break
			}
		}
		page++
	}

	return values, truncated, nil
}

type githubNamedItem struct {
	Name string `json:"name"`
}

func (c *Client) fetchNamedItemsPage(ctx context.Context, installationToken, endpoint string) ([]githubNamedItem, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", &OptionsAPIError{
			ErrorCode: ErrCodeOptionsRequestFailed,
			Message:   "failed to build GitHub options request",
			Err:       err,
		}
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", &OptionsAPIError{
			ErrorCode: ErrCodeOptionsRequestFailed,
			Message:   "GitHub API request failed",
			Err:       err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	c.trackRateLimit(resp)

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, upstreamBodyReadLimit))
		return nil, "", classifyOptionsError(resp)
	}

	body, err := readBoundedBody(resp.Body, githubSuccessBodyReadLimit)
	if err != nil {
		msg := "failed to read GitHub options response"
		if errors.Is(err, errResponseBodyTooLarge) {
			msg = "GitHub options response body exceeded size limit"
		}
		return nil, "", &OptionsAPIError{
			ErrorCode:  ErrCodeOptionsRequestFailed,
			StatusCode: resp.StatusCode,
			Message:    msg,
			Err:        err,
		}
	}

	var items []githubNamedItem
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, "", &OptionsAPIError{
			ErrorCode: ErrCodeOptionsRequestFailed,
			Message:   "failed to parse GitHub options response",
			Err:       err,
		}
	}
	return items, resp.Header.Get("Link"), nil
}

func classifyOptionsError(resp *http.Response) *OptionsAPIError {
	status := resp.StatusCode
	switch status {
	case http.StatusUnauthorized:
		return &OptionsAPIError{
			ErrorCode:  ErrCodeOptionsUnauthorized,
			StatusCode: status,
			Message:    "GitHub rejected the installation token",
		}
	case http.StatusForbidden:
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
			return &OptionsAPIError{
				ErrorCode:  ErrCodeOptionsRateLimited,
				StatusCode: status,
				Message:    "GitHub API rate limit exceeded",
			}
		}
		return &OptionsAPIError{
			ErrorCode:  ErrCodeOptionsForbidden,
			StatusCode: status,
			Message:    "GitHub refused repository options access",
		}
	case http.StatusNotFound:
		return &OptionsAPIError{
			ErrorCode:  ErrCodeOptionsNotFound,
			StatusCode: status,
			Message:    "GitHub repository not found",
		}
	case http.StatusTooManyRequests:
		return &OptionsAPIError{
			ErrorCode:  ErrCodeOptionsRateLimited,
			StatusCode: status,
			Message:    "GitHub API rate limit exceeded",
		}
	default:
		return &OptionsAPIError{
			ErrorCode:  ErrCodeOptionsRequestFailed,
			StatusCode: status,
			Message:    fmt.Sprintf("GitHub API returned status %d", status),
		}
	}
}

func isSafeGitHubPathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\?#@ \t\r\n")
}

func hasLinkRelNext(linkHeader string) bool {
	for _, part := range strings.Split(linkHeader, ",") {
		for _, param := range strings.Split(part, ";") {
			if strings.TrimSpace(param) == `rel="next"` {
				return true
			}
		}
	}
	return false
}
