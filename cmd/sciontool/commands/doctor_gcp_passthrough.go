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

package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	// defaultGCPPassthroughMetadataBaseURL is the link-local GCE/GKE metadata
	// server IP. Using the IP directly avoids DNS and never uses HTTP proxies.
	defaultGCPPassthroughMetadataBaseURL = "http://169.254.169.254"

	// Only identity-fact paths are queried; token and identity-token endpoints
	// are never requested so no credentials or key material are ever handled.
	gcpPassthroughEmailPath     = "/computeMetadata/v1/instance/service-accounts/default/email"
	gcpPassthroughProjectIDPath = "/computeMetadata/v1/project/project-id"

	gcpPassthroughFlavorHeader     = "Metadata-Flavor"
	gcpPassthroughFlavorGoogle     = "Google"
	gcpPassthroughWIPoolSuffix     = ".svc.id.goog"
	gcpPassthroughProbeTimeout     = 2 * time.Second
	gcpPassthroughDialTimeout      = 1 * time.Second
	gcpPassthroughMaxResponseBytes = 4096
	gcpPassthroughMaxValueLen      = 256
)

// Test-only overrides for probePassthroughGCPIdentity (never set from env).
var (
	gcpPassthroughMetadataBaseURL string
	gcpPassthroughMetadataClient  *http.Client
	gcpPassthroughMetadataTimeout time.Duration
)

type gcpPassthroughMetaStatus int

const (
	gcpPassthroughStatusOK gcpPassthroughMetaStatus = iota
	gcpPassthroughStatusNotFound
	gcpPassthroughStatusUnavailable
	gcpPassthroughStatusTimeout
	gcpPassthroughStatusHTTPError
	gcpPassthroughStatusMalformed
	gcpPassthroughStatusOversized
	gcpPassthroughStatusUnrecognised
)

type gcpPassthroughFetchResult struct {
	value      string
	status     gcpPassthroughMetaStatus
	httpStatus int
}

// newGCPPassthroughMetadataClient returns a bounded HTTP client for the GCE/GKE
// metadata server: no environment proxy, no redirect following, bounded dial
// and request timeouts.
func newGCPPassthroughMetadataClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = gcpPassthroughProbeTimeout
	}
	dialTimeout := min(gcpPassthroughDialTimeout, timeout)
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       (&net.Dialer{Timeout: dialTimeout}).DialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// probePassthroughGCPIdentity queries the link-local GCE/GKE metadata server
// from inside the agent container in passthrough mode (including GKE Workload
// Identity assign pods, where SCION_METADATA_MODE is "passthrough") and prints
// this agent pod's effective GCP identity. It is strictly read-only, never
// requests tokens, rejects hostile/malformed values, and fails soft when not
// running on GCP.
func probePassthroughGCPIdentity(out io.Writer) {
	timeout := gcpPassthroughMetadataTimeout
	if timeout <= 0 {
		timeout = gcpPassthroughProbeTimeout
	}
	client := gcpPassthroughMetadataClient
	if client == nil {
		client = newGCPPassthroughMetadataClient(timeout)
	}
	baseURL := strings.TrimRight(gcpPassthroughMetadataBaseURL, "/")
	if baseURL == "" {
		baseURL = defaultGCPPassthroughMetadataBaseURL
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	emailRes := fetchGCPPassthroughMetadataValue(ctx, client, baseURL, gcpPassthroughEmailPath, isValidGCPPassthroughIdentity, gcpPassthroughStatusUnrecognised)
	switch emailRes.status {
	case gcpPassthroughStatusUnavailable:
		_, _ = fmt.Fprintln(out, "[INFO] GCP metadata server not reachable from this pod (not running on GCP or metadata unavailable)")
		return
	case gcpPassthroughStatusTimeout:
		_, _ = fmt.Fprintf(out, "[WARN] GCP metadata server timed out from this pod after %s\n", timeout)
		return
	case gcpPassthroughStatusHTTPError:
		_, _ = fmt.Fprintf(out, "[WARN] GCP metadata server returned HTTP %d to this pod\n", emailRes.httpStatus)
		return
	}

	projRes := fetchGCPPassthroughMetadataValue(ctx, client, baseURL, gcpPassthroughProjectIDPath, isValidGCPPassthroughProjectID, gcpPassthroughStatusMalformed)
	switch projRes.status {
	case gcpPassthroughStatusTimeout:
		_, _ = fmt.Fprintf(out, "[WARN] GCP metadata server timed out from this pod after %s\n", timeout)
		return
	case gcpPassthroughStatusHTTPError:
		_, _ = fmt.Fprintf(out, "[WARN] GCP metadata server returned HTTP %d to this pod\n", projRes.httpStatus)
		return
	}

	if emailRes.status == gcpPassthroughStatusOversized || projRes.status == gcpPassthroughStatusOversized {
		_, _ = fmt.Fprintln(out, "[WARN] GCP metadata server returned an oversized response to this pod")
		return
	}
	if emailRes.status == gcpPassthroughStatusMalformed || projRes.status == gcpPassthroughStatusMalformed {
		_, _ = fmt.Fprintln(out, "[WARN] GCP metadata server returned a malformed response to this pod")
		return
	}

	switch emailRes.status {
	case gcpPassthroughStatusOK:
		var identityPart string
		if isGCPPassthroughWIPoolPrincipal(emailRes.value) {
			identityPart = fmt.Sprintf("Workload Identity Federation principal of its KSA (pool=%s, no GSA impersonation)", emailRes.value)
		} else {
			identityPart = fmt.Sprintf("service account=%s", emailRes.value)
		}
		if projRes.status == gcpPassthroughStatusOK {
			_, _ = fmt.Fprintf(out, "[INFO] Agent pod effective GCP identity: %s, project=%s\n", identityPart, projRes.value)
		} else {
			_, _ = fmt.Fprintf(out, "[INFO] Agent pod effective GCP identity: %s\n", identityPart)
		}
	case gcpPassthroughStatusUnrecognised:
		if projRes.status == gcpPassthroughStatusOK {
			_, _ = fmt.Fprintf(out, "[INFO] Agent pod effective GCP identity: unrecognised identity format (project=%s)\n", projRes.value)
		} else {
			_, _ = fmt.Fprintln(out, "[INFO] Agent pod effective GCP identity: unrecognised identity format")
		}
	case gcpPassthroughStatusNotFound:
		if projRes.status == gcpPassthroughStatusOK {
			_, _ = fmt.Fprintf(out, "[INFO] Agent pod effective GCP identity: no default GCP service account on metadata server (project=%s)\n", projRes.value)
		} else {
			_, _ = fmt.Fprintln(out, "[INFO] Agent pod effective GCP identity: no default GCP service account on metadata server")
		}
	default:
		_, _ = fmt.Fprintln(out, "[INFO] GCP metadata server not reachable from this pod (not running on GCP or metadata unavailable)")
	}
}

func fetchGCPPassthroughMetadataValue(ctx context.Context, client *http.Client, baseURL, path string, validate func(string) bool, invalidStatus gcpPassthroughMetaStatus) gcpPassthroughFetchResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusUnavailable}
	}
	req.Header.Set(gcpPassthroughFlavorHeader, gcpPassthroughFlavorGoogle)

	resp, err := client.Do(req)
	if err != nil {
		if isPassthroughTimeoutErr(ctx, err) {
			return gcpPassthroughFetchResult{status: gcpPassthroughStatusTimeout}
		}
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusUnavailable}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, gcpPassthroughMaxResponseBytes))
		_ = resp.Body.Close()
	}()

	if resp.Header.Get(gcpPassthroughFlavorHeader) != gcpPassthroughFlavorGoogle {
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusUnavailable}
	}

	switch resp.StatusCode {
	case http.StatusNotFound:
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusNotFound}
	case http.StatusOK:
		// continue
	default:
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusHTTPError, httpStatus: resp.StatusCode}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, gcpPassthroughMaxResponseBytes+1))
	if err != nil {
		if isPassthroughTimeoutErr(ctx, err) {
			return gcpPassthroughFetchResult{status: gcpPassthroughStatusTimeout}
		}
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusUnavailable}
	}
	if len(body) > gcpPassthroughMaxResponseBytes {
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusOversized}
	}

	trimmed := strings.TrimRight(string(body), "\r\n")
	if strings.ContainsAny(trimmed, "\r\n") || util.StripControlChars(trimmed) != trimmed {
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusMalformed}
	}
	cleaned := strings.TrimSpace(trimmed)
	if cleaned == "" {
		return gcpPassthroughFetchResult{status: gcpPassthroughStatusMalformed}
	}
	if !validate(cleaned) {
		return gcpPassthroughFetchResult{status: invalidStatus}
	}
	return gcpPassthroughFetchResult{value: cleaned, status: gcpPassthroughStatusOK}
}

func isPassthroughTimeoutErr(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isValidGCPPassthroughIdentity(s string) bool {
	return isValidGCPPassthroughSAEmail(s) || isGCPPassthroughWIPoolPrincipal(s)
}

func isGCPPassthroughWIPoolPrincipal(s string) bool {
	if s == "" || len(s) > gcpPassthroughMaxValueLen {
		return false
	}
	prefix, ok := strings.CutSuffix(s, gcpPassthroughWIPoolSuffix)
	if !ok || prefix == "" {
		return false
	}
	if prefix[0] < 'a' || prefix[0] > 'z' {
		return false
	}
	last := prefix[len(prefix)-1]
	isLastLower := last >= 'a' && last <= 'z'
	isLastDigit := last >= '0' && last <= '9'
	if !isLastLower && !isLastDigit {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '-' || c == '.'
		if !isLower && !isDigit && !isAllowedPunct {
			return false
		}
		if c == '.' && i > 0 && prefix[i-1] == '.' {
			return false
		}
	}
	return true
}

func isValidGCPPassthroughSAEmail(s string) bool {
	if s == "" || len(s) > gcpPassthroughMaxValueLen {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") {
		return false
	}
	if domain[0] == '.' || domain[len(domain)-1] == '.' || domain[0] == '-' || domain[len(domain)-1] == '-' {
		return false
	}
	for i := 0; i < len(local); i++ {
		c := local[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '.' || c == '_' || c == '-'
		if !isAlpha && !isDigit && !isAllowedPunct {
			return false
		}
	}
	for i := 0; i < len(domain); i++ {
		c := domain[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '.' || c == '-'
		if !isAlpha && !isDigit && !isAllowedPunct {
			return false
		}
	}
	return true
}

func isValidGCPPassthroughProjectID(s string) bool {
	if s == "" || len(s) > gcpPassthroughMaxValueLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '-' || c == ':' || c == '.'
		if !isLower && !isDigit && !isAllowedPunct {
			return false
		}
	}
	return true
}
