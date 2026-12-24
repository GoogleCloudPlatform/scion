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
	defaultManifestHost = "raw.githubusercontent.com"
	defaultDownloadBase = "https://github.com"
	defaultHTTPTimeout  = 2 * time.Minute
)

// GitHubSource resolves and downloads CLI releases from GitHub.
// Unpinned latest checks call pkg/version/update.FetchManifest with a hardened
// HTTP client (HTTPS-only, host pinned to raw.githubusercontent.com, redirects
// refused). Asset and SHA256SUMS downloads use deterministic release URLs with
// host-pinning (github.com -> *.githubusercontent.com, max 5 redirects) and
// sensitive header stripping on redirects.
type GitHubSource struct {
	// Repo is "owner/name"; defaults to DefaultGitHubRepo.
	Repo string
	// ManifestURL overrides the default raw.githubusercontent.com LATEST.json
	// URL (intended for tests).
	ManifestURL string
	// DownloadBaseURL overrides "https://github.com" (intended for tests).
	DownloadBaseURL string
	// HTTPClient provides the base transport/timeouts (its CheckRedirect is
	// always replaced with hardened policies).
	HTTPClient *http.Client
	// AllowLoopbackHTTP permits http://127.0.0.1 / http://localhost /
	// http://[::1] for local test servers only. Must remain false in production.
	AllowLoopbackHTTP bool
}

// Name implements UpdateSource.
func (g *GitHubSource) Name() string { return SourceGitHub }

func (g *GitHubSource) repo() string {
	if g.Repo == "" {
		return DefaultGitHubRepo
	}
	return g.Repo
}

func (g *GitHubSource) manifestURL() string {
	if g.ManifestURL != "" {
		return g.ManifestURL
	}
	return fmt.Sprintf("https://%s/%s/main/LATEST.json", defaultManifestHost, g.repo())
}

func (g *GitHubSource) downloadBase() string {
	if g.DownloadBaseURL != "" {
		return strings.TrimRight(g.DownloadBaseURL, "/")
	}
	return defaultDownloadBase
}

// Resolve implements UpdateSource.
func (g *GitHubSource) Resolve(ctx context.Context, req ResolveRequest) (*ResolvedRelease, error) {
	repo := g.repo()
	if err := config.ValidateCLIUpdateGitHubRepo(repo); err != nil {
		return nil, err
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
		return nil, err
	}

	targetTag := req.Version
	if targetTag == "" {
		targetTag = req.Pin
	}

	channel := req.Channel
	var publishedAt time.Time
	var releaseURL string

	if targetTag == "" {
		if channel == "" {
			channel = update.DetectChannel(req.CurrentVersion)
		}
		if channel == "" {
			channel = "stable"
		}
		mURL := g.manifestURL()
		if err := g.validateManifestURL(mURL); err != nil {
			return nil, err
		}
		manifestClient := g.hardenedManifestClient()
		manifest, err := update.FetchManifest(ctx,
			update.WithManifestURL(mURL),
			update.WithHTTPClient(manifestClient),
		)
		if err != nil {
			return nil, fmt.Errorf("github source: %s", RedactURLInText(err.Error()))
		}
		chInfo, ok := manifest.Channels[channel]
		if !ok || chInfo.Version == "" {
			return nil, fmt.Errorf("github source: channel %q has no published release in LATEST.json", channel)
		}
		targetTag = chInfo.Version
		if g.isValidReleaseURL(chInfo.URL) {
			releaseURL = chInfo.URL
		}
		if chInfo.Date != "" {
			if t, err := time.Parse(time.RFC3339, chInfo.Date); err == nil {
				publishedAt = t
			} else if t, err := time.Parse("2006-01-02", chInfo.Date); err == nil {
				publishedAt = t
			}
		}
	}

	if !update.IsReleaseTag(targetTag) {
		return nil, fmt.Errorf("github source: resolved version %q is not a valid release tag", StripControlChars(targetTag))
	}
	if channel == "" {
		channel = update.DetectChannel(targetTag)
	}

	base := g.downloadBase()
	checksumsURL := fmt.Sprintf("%s/%s/releases/download/%s/SHA256SUMS", base, repo, targetTag)
	assetURL := fmt.Sprintf("%s/%s/releases/download/%s/%s", base, repo, targetTag, assetName)
	if releaseURL == "" {
		releaseURL = fmt.Sprintf("%s/%s/releases/tag/%s", base, repo, targetTag)
	}

	if err := g.validateDownloadURL(checksumsURL, repo, targetTag, "SHA256SUMS"); err != nil {
		return nil, err
	}
	if err := g.validateDownloadURL(assetURL, repo, targetTag, assetName); err != nil {
		return nil, err
	}

	return &ResolvedRelease{
		Source:       SourceGitHub,
		Origin:       "github",
		Tag:          targetTag,
		Channel:      channel,
		PublishedAt:  publishedAt,
		AssetName:    assetName,
		AssetURL:     assetURL,
		ChecksumsURL: checksumsURL,
		ReleaseURL:   releaseURL,
	}, nil
}

// OpenChecksums implements UpdateSource.
func (g *GitHubSource) OpenChecksums(ctx context.Context, rel *ResolvedRelease) (io.ReadCloser, error) {
	if rel == nil {
		return nil, fmt.Errorf("github source: nil release")
	}
	if err := g.validateDownloadURL(rel.ChecksumsURL, g.repo(), rel.Tag, "SHA256SUMS"); err != nil {
		return nil, err
	}
	body, _, err := g.openURL(ctx, rel.ChecksumsURL, MaxChecksumsSize)
	return body, err
}

// OpenAsset implements UpdateSource.
func (g *GitHubSource) OpenAsset(ctx context.Context, rel *ResolvedRelease) (io.ReadCloser, int64, error) {
	if rel == nil {
		return nil, 0, fmt.Errorf("github source: nil release")
	}
	if err := g.validateDownloadURL(rel.AssetURL, g.repo(), rel.Tag, rel.AssetName); err != nil {
		return nil, 0, err
	}
	return g.openURL(ctx, rel.AssetURL, MaxArchiveSize)
}

func (g *GitHubSource) openURL(ctx context.Context, rawURL string, maxBytes int64) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("github source: create request for %s: %s", RedactURL(rawURL), RedactURLInText(err.Error()))
	}
	client := g.hardenedDownloadClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("github source: download %s: %s", RedactURL(rawURL), RedactURLInText(err.Error()))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, 0, fmt.Errorf("github source: download %s: HTTP %s", RedactURL(rawURL), resp.Status)
	}
	if resp.ContentLength > maxBytes {
		_ = resp.Body.Close()
		return nil, 0, fmt.Errorf("github source: download %s exceeds size limit (%d > %d bytes)", RedactURL(rawURL), resp.ContentLength, maxBytes)
	}
	return resp.Body, resp.ContentLength, nil
}

func (g *GitHubSource) isValidReleaseURL(raw string) bool {
	if raw == "" {
		return false
	}
	if err := config.ValidateCLIUpdateRemoteURL(raw, g.AllowLoopbackHTTP); err != nil {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "github.com" || (g.AllowLoopbackHTTP && isLoopbackHost(host))
}

func (g *GitHubSource) validateManifestURL(raw string) error {
	if err := config.ValidateCLIUpdateRemoteURL(raw, g.AllowLoopbackHTTP); err != nil {
		return fmt.Errorf("github source: invalid manifest URL %s: %w", RedactURL(raw), err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("github source: parse manifest URL: %w", err)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("github source: manifest URL must not contain query or fragment: %s", RedactURL(raw))
	}
	host := strings.ToLower(u.Hostname())
	if host == defaultManifestHost {
		return nil
	}
	if g.AllowLoopbackHTTP && isLoopbackHost(host) {
		return nil
	}
	return fmt.Errorf("github source: manifest URL host %q must be %s", host, defaultManifestHost)
}

func (g *GitHubSource) validateDownloadURL(raw, repo, tag, filename string) error {
	if err := config.ValidateCLIUpdateRemoteURL(raw, g.AllowLoopbackHTTP); err != nil {
		return fmt.Errorf("github source: invalid download URL %s: %w", RedactURL(raw), err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("github source: parse download URL: %w", err)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("github source: download URL must not contain query or fragment: %s", RedactURL(raw))
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && (!g.AllowLoopbackHTTP || !isLoopbackHost(host)) {
		return fmt.Errorf("github source: download URL host %q must be github.com", host)
	}
	expectedPath := fmt.Sprintf("/%s/releases/download/%s/%s", repo, tag, filename)
	if !strings.EqualFold(u.Path, expectedPath) {
		return fmt.Errorf("github source: download URL path %q does not match expected release asset path", u.Path)
	}
	return nil
}

// hardenedManifestClient returns an *http.Client that refuses all redirects
// (http.ErrUseLastResponse) so FetchManifest cannot be redirected off
// raw.githubusercontent.com or downgraded to http://.
func (g *GitHubSource) hardenedManifestClient() *http.Client {
	c := &http.Client{
		Timeout:   update.DefaultTimeout,
		Transport: http.DefaultClient.Transport,
	}
	if g.HTTPClient != nil {
		*c = *g.HTTPClient
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c
}

// hardenedDownloadClient returns an *http.Client enforcing:
//   - max 5 redirects (MaxReleaseRedirects)
//   - HTTPS only (or loopback HTTP when AllowLoopbackHTTP is true in tests)
//   - redirect target host pinned to github.com or *.githubusercontent.com
//     (or loopback when AllowLoopbackHTTP is true)
//   - stripping Authorization, Proxy-Authorization, Referer, Cookie, and
//     X-Scion-* headers on every redirect.
func (g *GitHubSource) hardenedDownloadClient() *http.Client {
	c := &http.Client{Timeout: defaultHTTPTimeout}
	if g.HTTPClient != nil {
		*c = *g.HTTPClient
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > MaxReleaseRedirects {
			return fmt.Errorf("too many redirects (more than %d)", MaxReleaseRedirects)
		}
		if req.URL.User != nil {
			return fmt.Errorf("refusing redirect with URL userinfo")
		}
		scheme := strings.ToLower(req.URL.Scheme)
		host := strings.ToLower(req.URL.Hostname())
		allowedHost := isAllowedGitHubRedirectHost(host) || (g.AllowLoopbackHTTP && isLoopbackHost(host))
		allowedScheme := scheme == "https" || (g.AllowLoopbackHTTP && scheme == "http" && isLoopbackHost(host))
		if !allowedScheme || !allowedHost {
			return fmt.Errorf("refusing redirect to %s (only https://*.githubusercontent.com is allowed)", RedactURL(req.URL.String()))
		}
		stripSensitiveRedirectHeaders(req.Header)
		return nil
	}
	return c
}

func isAllowedGitHubRedirectHost(host string) bool {
	host = strings.ToLower(host)
	return host == "github.com" || host == "githubusercontent.com" || strings.HasSuffix(host, ".githubusercontent.com")
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(host)
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func stripSensitiveRedirectHeaders(h http.Header) {
	if h == nil {
		return
	}
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("Referer")
	h.Del("Cookie")
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-scion-") {
			h.Del(k)
		}
	}
}
