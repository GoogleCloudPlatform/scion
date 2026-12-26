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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

const (
	hubCLIReleasesPrefix   = "/api/v1/cli-releases"
	hubManifestPath        = hubCLIReleasesPrefix + "/manifest"
	hubFallbackOverrideMsg = "no silent fallback to github; run 'scion update --source github' to update from GitHub explicitly"
)

// HubSource resolves and downloads CLI releases hosted by a Scion Hub
// (/api/v1/cli-releases/*). It refuses all HTTP redirects (http.ErrUseLastResponse),
// requires HTTPS (except loopback for local dev/test Hubs), validates that
// manifest URLs match exact /api/v1/cli-releases/<tag>/... paths on the Hub
// origin, and strictly fails closed without falling back to GitHub.
type HubSource struct {
	// BaseURL is the target Hub origin (e.g. "https://hub.example.com" or
	// "http://127.0.0.1:8080").
	BaseURL string

	// HTTPClient is an authenticated *http.Client (typically obtained from
	// hubclient.AuthenticatedHTTPClient). Its CheckRedirect is always
	// overridden to refuse all redirects.
	HTTPClient *http.Client
}

type hubManifestResponse struct {
	SchemaVersion int                         `json:"schema_version"`
	HubVersion    string                      `json:"hub_version"`
	Version       string                      `json:"version"`
	Channel       string                      `json:"channel"`
	PublishedAt   string                      `json:"published_at"`
	Origin        string                      `json:"origin"`
	ChecksumsURL  string                      `json:"checksums_url"`
	Assets        map[string]hubManifestAsset `json:"assets"`
}

type hubManifestAsset struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	URL      string `json:"url"`
}

type hubAPIErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Name implements UpdateSource.
func (h *HubSource) Name() string { return SourceHub }

// Resolve implements UpdateSource.
func (h *HubSource) Resolve(ctx context.Context, req ResolveRequest) (*ResolvedRelease, error) {
	base, err := h.validatedBaseURL()
	if err != nil {
		return nil, h.failClosed(err.Error())
	}

	goos := req.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := req.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	assetName, err := AssetNameFor(goos, goarch)
	if err != nil {
		return nil, h.failClosed(err.Error())
	}

	targetTag := strings.TrimSpace(req.Version)
	if targetTag == "" {
		targetTag = strings.TrimSpace(req.Pin)
	}
	if targetTag != "" && !update.IsReleaseTag(targetTag) {
		return nil, h.failClosed(fmt.Sprintf("invalid target release tag %q", StripControlChars(targetTag)))
	}

	manifestURL := strings.TrimRight(base.String(), "/") + hubManifestPath
	if targetTag != "" {
		manifestURL += "?tag=" + url.QueryEscape(targetTag)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, h.failClosed(fmt.Sprintf("create manifest request: %s", RedactURLInText(err.Error())))
	}
	httpReq.Header.Set("Accept", "application/json")

	resp, err := h.hardenedClient().Do(httpReq)
	if err != nil {
		return nil, h.failClosed(fmt.Sprintf("manifest request to %s failed: %s", RedactURL(manifestURL), RedactURLInText(err.Error())))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, h.failClosed(fmt.Sprintf("manifest request to %s received HTTP %s (redirects are refused for hub source)", RedactURL(manifestURL), resp.Status))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, h.failClosed(formatHubHTTPError(manifestURL, resp))
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, MaxChecksumsSize+1))
	if err != nil {
		return nil, h.failClosed(fmt.Sprintf("read manifest response: %s", RedactURLInText(err.Error())))
	}
	if int64(len(bodyBytes)) > MaxChecksumsSize {
		return nil, h.failClosed(fmt.Sprintf("manifest response exceeds %d byte limit", MaxChecksumsSize))
	}

	var manifest hubManifestResponse
	if err := json.Unmarshal(bodyBytes, &manifest); err != nil {
		return nil, h.failClosed(fmt.Sprintf("parse manifest JSON: %v", err))
	}
	if manifest.SchemaVersion != 1 {
		return nil, h.failClosed(fmt.Sprintf("unsupported manifest schema_version %d", manifest.SchemaVersion))
	}
	if !update.IsReleaseTag(manifest.Version) {
		return nil, h.failClosed(fmt.Sprintf("manifest returned invalid release tag %q", StripControlChars(manifest.Version)))
	}
	if targetTag != "" && manifest.Version != targetTag {
		return nil, h.failClosed(fmt.Sprintf("manifest returned tag %q, expected %q", StripControlChars(manifest.Version), targetTag))
	}

	targetKey := goos + "/" + goarch
	asset, ok := manifest.Assets[targetKey]
	if !ok {
		return nil, h.failClosed(fmt.Sprintf("Hub release %s has no asset for platform %s", manifest.Version, targetKey))
	}
	if asset.Filename != assetName {
		return nil, h.failClosed(fmt.Sprintf("Hub manifest asset filename %q does not match expected %q", StripControlChars(asset.Filename), assetName))
	}
	if asset.SHA256 != "" && !isHexSHA256(asset.SHA256) {
		return nil, h.failClosed(fmt.Sprintf("Hub manifest asset sha256 for %s is malformed", targetKey))
	}

	expectedChecksumsPath := fmt.Sprintf("%s/%s/SHA256SUMS", hubCLIReleasesPrefix, manifest.Version)
	checksumsURL, err := h.validateManifestURL(base, manifest.ChecksumsURL, expectedChecksumsPath)
	if err != nil {
		return nil, h.failClosed(fmt.Sprintf("invalid manifest checksums_url: %v", err))
	}

	expectedAssetPath := fmt.Sprintf("%s/%s/assets/%s/%s", hubCLIReleasesPrefix, manifest.Version, goos, goarch)
	assetURL, err := h.validateManifestURL(base, asset.URL, expectedAssetPath)
	if err != nil {
		return nil, h.failClosed(fmt.Sprintf("invalid manifest asset url for %s: %v", targetKey, err))
	}

	var publishedAt time.Time
	if manifest.PublishedAt != "" {
		if t, err := time.Parse(time.RFC3339, manifest.PublishedAt); err == nil {
			publishedAt = t
		}
	}

	channel := manifest.Channel
	if channel == "" {
		channel = update.DetectChannel(manifest.Version)
	}
	origin := manifest.Origin
	if origin == "" {
		origin = SourceHub
	}

	return &ResolvedRelease{
		Source:       SourceHub,
		Origin:       origin,
		Tag:          manifest.Version,
		Channel:      channel,
		PublishedAt:  publishedAt,
		AssetName:    assetName,
		AssetURL:     assetURL,
		ChecksumsURL: checksumsURL,
		ExpectedSHA:  strings.ToLower(asset.SHA256),
	}, nil
}

// OpenChecksums implements UpdateSource.
func (h *HubSource) OpenChecksums(ctx context.Context, rel *ResolvedRelease) (io.ReadCloser, error) {
	if rel == nil {
		return nil, h.failClosed("nil release")
	}
	base, err := h.validatedBaseURL()
	if err != nil {
		return nil, h.failClosed(err.Error())
	}
	if !update.IsReleaseTag(rel.Tag) {
		return nil, h.failClosed(fmt.Sprintf("invalid release tag %q", StripControlChars(rel.Tag)))
	}
	expectedPath := fmt.Sprintf("%s/%s/SHA256SUMS", hubCLIReleasesPrefix, rel.Tag)
	validatedURL, err := h.validateManifestURL(base, rel.ChecksumsURL, expectedPath)
	if err != nil {
		return nil, h.failClosed(fmt.Sprintf("invalid checksums URL: %v", err))
	}
	body, _, err := h.openURL(ctx, validatedURL, MaxChecksumsSize)
	return body, err
}

// OpenAsset implements UpdateSource.
func (h *HubSource) OpenAsset(ctx context.Context, rel *ResolvedRelease) (io.ReadCloser, int64, error) {
	if rel == nil {
		return nil, 0, h.failClosed("nil release")
	}
	base, err := h.validatedBaseURL()
	if err != nil {
		return nil, 0, h.failClosed(err.Error())
	}
	if !update.IsReleaseTag(rel.Tag) {
		return nil, 0, h.failClosed(fmt.Sprintf("invalid release tag %q", StripControlChars(rel.Tag)))
	}
	goos, goarch, ok := platformForAssetName(rel.AssetName)
	if !ok {
		return nil, 0, h.failClosed(fmt.Sprintf("unsupported asset filename %q", StripControlChars(rel.AssetName)))
	}
	expectedPath := fmt.Sprintf("%s/%s/assets/%s/%s", hubCLIReleasesPrefix, rel.Tag, goos, goarch)
	validatedURL, err := h.validateManifestURL(base, rel.AssetURL, expectedPath)
	if err != nil {
		return nil, 0, h.failClosed(fmt.Sprintf("invalid asset URL: %v", err))
	}
	return h.openURL(ctx, validatedURL, MaxArchiveSize)
}

func (h *HubSource) openURL(ctx context.Context, rawURL string, maxBytes int64) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, h.failClosed(fmt.Sprintf("create request for %s: %s", RedactURL(rawURL), RedactURLInText(err.Error())))
	}
	resp, err := h.hardenedClient().Do(req)
	if err != nil {
		return nil, 0, h.failClosed(fmt.Sprintf("download %s: %s", RedactURL(rawURL), RedactURLInText(err.Error())))
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, 0, h.failClosed(fmt.Sprintf("download %s received HTTP %s (redirects are refused for hub source)", RedactURL(rawURL), resp.Status))
	}
	if resp.StatusCode != http.StatusOK {
		errMsg := formatHubHTTPError(rawURL, resp)
		_ = resp.Body.Close()
		return nil, 0, h.failClosed(errMsg)
	}
	if resp.ContentLength > maxBytes {
		_ = resp.Body.Close()
		return nil, 0, h.failClosed(fmt.Sprintf("download %s exceeds size limit (%d > %d bytes)", RedactURL(rawURL), resp.ContentLength, maxBytes))
	}
	return resp.Body, resp.ContentLength, nil
}

// hardenedClient returns a shallow copy of h.HTTPClient with CheckRedirect
// overridden to http.ErrUseLastResponse, refusing ALL redirects.
func (h *HubSource) hardenedClient() *http.Client {
	c := &http.Client{Timeout: defaultHTTPTimeout}
	if h.HTTPClient != nil {
		*c = *h.HTTPClient
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c
}

func (h *HubSource) validatedBaseURL() (*url.URL, error) {
	raw := strings.TrimSpace(h.BaseURL)
	if raw == "" {
		return nil, fmt.Errorf("no Hub endpoint configured")
	}
	if err := config.ValidateCLIUpdateRemoteURL(raw, true); err != nil {
		return nil, fmt.Errorf("invalid Hub endpoint %s: %w", RedactURL(raw), err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse Hub endpoint: %w", err)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("hub endpoint must not contain query or fragment: %s", RedactURL(raw))
	}
	return u, nil
}

// validateManifestURL enforces that raw is either a root-relative path or an
// absolute URL on the exact Hub origin (scheme, host, effective port) whose
// path matches expectedPath (prefixed with any base path on base) with no
// traversal, backslashes, percent-encoding tricks, query, fragment, or userinfo.
func (h *HubSource) validateManifestURL(base *url.URL, raw, expectedPath string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("empty URL")
	}
	if strings.ContainsAny(raw, "\\?#@%\x00") || strings.Contains(raw, "..") {
		return "", fmt.Errorf("URL %s contains disallowed characters or traversal", RedactURL(raw))
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("malformed URL %s", RedactURL(raw))
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", fmt.Errorf("URL %s must not contain userinfo, query, or fragment", RedactURL(raw))
	}

	basePath := strings.TrimRight(base.Path, "/")
	fullExpectedPath := basePath + expectedPath

	if u.IsAbs() || u.Scheme != "" || u.Host != "" {
		if err := config.ValidateCLIUpdateRemoteURL(raw, true); err != nil {
			return "", fmt.Errorf("URL %s failed remote URL validation: %w", RedactURL(raw), err)
		}
		if !sameHubOrigin(base, u) {
			return "", fmt.Errorf("URL %s is off-origin (expected %s://%s)", RedactURL(raw), base.Scheme, base.Host)
		}
		if u.Path != fullExpectedPath {
			return "", fmt.Errorf("URL path %q does not match expected %q", StripControlChars(u.Path), fullExpectedPath)
		}
		resolved := *base
		resolved.Path = fullExpectedPath
		resolved.RawPath = ""
		resolved.RawQuery = ""
		resolved.Fragment = ""
		return resolved.String(), nil
	}

	// Relative path: must begin with "/" and match exact expected path.
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "", fmt.Errorf("relative URL %s must be an exact /api/v1/cli-releases/... path", RedactURL(raw))
	}
	if u.Path != expectedPath && u.Path != fullExpectedPath {
		return "", fmt.Errorf("URL path %q does not match expected %q", StripControlChars(u.Path), expectedPath)
	}
	resolved := *base
	resolved.Path = fullExpectedPath
	resolved.RawPath = ""
	resolved.RawQuery = ""
	resolved.Fragment = ""
	return resolved.String(), nil
}

func sameHubOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !equalFoldASCII(a.Scheme, b.Scheme) {
		return false
	}
	if !equalFoldASCII(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

// equalFoldASCII compares two ASCII strings case-insensitively without
// Unicode case-folding (e.g. U+017F / U+212A). Any non-ASCII byte returns false.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			return false
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func (h *HubSource) failClosed(reason string) error {
	return fmt.Errorf("update source: hub: %s (%s)", StripControlChars(reason), hubFallbackOverrideMsg)
}

func formatHubHTTPError(rawURL string, resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var env hubAPIErrorEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil && (env.Error.Code != "" || env.Error.Message != "") {
		code := StripControlChars(env.Error.Code)
		msg := StripControlChars(RedactURLInText(env.Error.Message))
		if code != "" && msg != "" {
			return fmt.Sprintf("HTTP %d (%s): %s", resp.StatusCode, code, msg)
		}
		if code != "" {
			return fmt.Sprintf("HTTP %d (%s)", resp.StatusCode, code)
		}
		return fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg)
	}
	return fmt.Sprintf("GET %s returned HTTP %s", RedactURL(rawURL), resp.Status)
}

func platformForAssetName(name string) (string, string, bool) {
	for k, v := range allowedTargets {
		if v == name {
			parts := strings.SplitN(k, "/", 2)
			if len(parts) == 2 {
				return parts[0], parts[1], true
			}
		}
	}
	return "", "", false
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}
