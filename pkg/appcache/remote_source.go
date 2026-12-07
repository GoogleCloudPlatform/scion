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

package appcache

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
)

// DefaultRemotePageSize is the number of blob signed URLs requested per page
// from GET /api/v1/apps/snapshots/{digest} (design §4.5).
const DefaultRemotePageSize = 500

// maxRemoteBlobPages caps pagination iterations in resolveBlobURL so a
// misbehaving server cannot spin the broker indefinitely.
const maxRemoteBlobPages = 10000

// RemoteBlobInfo describes one blob download entry returned by the Hub.
type RemoteBlobInfo struct {
	SHA256      string
	StoragePath string
	URL         string
}

// RemoteManifestPage is one page of GET /api/v1/apps/snapshots/{digest}.
type RemoteManifestPage struct {
	Digest     string
	Manifest   *appsnapshot.Manifest
	Blobs      []RemoteBlobInfo
	Page       int
	PageSize   int
	TotalBlobs int
	TotalPages int
	HasMore    bool
}

// ManifestPageFetcher fetches paginated snapshot manifests from the Hub.
type ManifestPageFetcher interface {
	GetSnapshotManifestPage(ctx context.Context, digest string, page, pageSize int) (*RemoteManifestPage, error)
}

// RemoteSource implements BlobSource for remote Runtime Brokers hydrating
// snapshots over HTTP using paginated signed URLs (or Hub local-storage proxy
// URLs) returned by GET /api/v1/apps/snapshots/{digest}.
type RemoteSource struct {
	Fetcher ManifestPageFetcher
	// PageSize defaults to DefaultRemotePageSize (500) when <= 0.
	PageSize int
	// HubOrigin (e.g. "https://hub.example.com") is used to decide whether a
	// blob download URL belongs to the Hub itself (local-storage proxy URL,
	// requiring AuthHTTPClient) vs an external signed URL (using PlainHTTPClient
	// so Hub credentials are never sent to external hosts).
	HubOrigin string
	// AuthHTTPClient is used for Hub-origin blob proxy URLs.
	AuthHTTPClient *http.Client
	// PlainHTTPClient is used for external signed URLs (defaults to http.DefaultClient).
	PlainHTTPClient *http.Client

	mu       sync.Mutex
	digest   string
	blobURLs map[string]string
	nextPage int
	hasMore  bool
}

// FetchManifest fetches page 1 of the snapshot manifest from the Hub, caches
// the first page of blob download URLs, and verifies the manifest digest.
func (s *RemoteSource) FetchManifest(ctx context.Context, digest string) (*appsnapshot.Manifest, error) {
	if s.Fetcher == nil {
		return nil, fmt.Errorf("remote snapshot fetcher is nil")
	}
	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = DefaultRemotePageSize
	}
	page, err := s.Fetcher.GetSnapshotManifestPage(ctx, digest, 1, pageSize)
	if err != nil {
		return nil, err
	}
	if page == nil || page.Manifest == nil {
		return nil, fmt.Errorf("hub returned empty manifest for snapshot %s", digest)
	}
	if err := page.Manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid remote snapshot manifest %s: %w", digest, err)
	}
	if got := page.Manifest.Digest(); got != digest {
		return nil, fmt.Errorf("remote snapshot manifest digest mismatch: got %s, want %s", got, digest)
	}

	s.mu.Lock()
	s.digest = digest
	s.blobURLs = make(map[string]string, len(page.Blobs))
	for _, b := range page.Blobs {
		if b.SHA256 != "" && b.URL != "" {
			s.blobURLs[b.SHA256] = b.URL
		}
	}
	s.nextPage = 2
	s.hasMore = page.HasMore
	s.mu.Unlock()

	return page.Manifest, nil
}

// OpenBlob resolves the download URL for sha256Hex (fetching additional pages
// of 500 URLs from the Hub as needed) and returns a streaming HTTP response body.
func (s *RemoteSource) OpenBlob(ctx context.Context, sha256Hex string) (io.ReadCloser, error) {
	if !appsnapshot.IsValidSHA256Hex(sha256Hex) {
		return nil, fmt.Errorf("invalid blob sha256 %q", sha256Hex)
	}
	blobURL, err := s.resolveBlobURL(ctx, sha256Hex)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(strings.TrimSpace(blobURL))
	if err != nil || parsed.Host == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return nil, fmt.Errorf("invalid blob download URL scheme or host for %s", sha256Hex)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build blob request %s: %w", sha256Hex, err)
	}

	client := s.httpClientForURL(blobURL)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download blob %s: %w", sha256Hex, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("download blob %s: unexpected HTTP status %d", sha256Hex, resp.StatusCode)
	}
	return resp.Body, nil
}

func (s *RemoteSource) resolveBlobURL(ctx context.Context, sha256Hex string) (string, error) {
	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = DefaultRemotePageSize
	}

	for {
		s.mu.Lock()
		if u, ok := s.blobURLs[sha256Hex]; ok {
			s.mu.Unlock()
			return u, nil
		}
		if !s.hasMore || s.digest == "" {
			s.mu.Unlock()
			return "", fmt.Errorf("no download URL returned by hub for blob %s", sha256Hex)
		}
		digest := s.digest
		pageNum := s.nextPage
		s.mu.Unlock()

		if pageNum > maxRemoteBlobPages {
			s.mu.Lock()
			s.hasMore = false
			s.mu.Unlock()
			return "", fmt.Errorf("snapshot %s pagination exceeded limit (%d pages)", digest, maxRemoteBlobPages)
		}

		page, err := s.Fetcher.GetSnapshotManifestPage(ctx, digest, pageNum, pageSize)
		if err != nil {
			return "", fmt.Errorf("fetch snapshot %s blob page %d: %w", digest, pageNum, err)
		}
		if page == nil {
			s.mu.Lock()
			s.hasMore = false
			s.mu.Unlock()
			return "", fmt.Errorf("hub returned nil page %d for snapshot %s", pageNum, digest)
		}

		s.mu.Lock()
		if s.blobURLs == nil {
			s.blobURLs = make(map[string]string, len(page.Blobs))
		}
		for _, b := range page.Blobs {
			if b.SHA256 != "" && b.URL != "" {
				s.blobURLs[b.SHA256] = b.URL
			}
		}
		s.nextPage = pageNum + 1
		if len(page.Blobs) == 0 || (page.TotalPages > 0 && pageNum >= page.TotalPages) {
			s.hasMore = false
		} else {
			s.hasMore = page.HasMore
		}
		s.mu.Unlock()
	}
}

func (s *RemoteSource) httpClientForURL(rawURL string) *http.Client {
	if s.AuthHTTPClient != nil && s.HubOrigin != "" && sameOrigin(s.HubOrigin, rawURL) {
		return s.AuthHTTPClient
	}
	if s.PlainHTTPClient != nil {
		return s.PlainHTTPClient
	}
	return http.DefaultClient
}

func sameOrigin(hubOrigin, targetURL string) bool {
	hs, hh, hp, ok := normalizedHTTPOrigin(hubOrigin)
	if !ok {
		return false
	}
	ts, th, tp, ok := normalizedHTTPOrigin(targetURL)
	if !ok {
		return false
	}
	return hs == ts && hh == th && hp == tp
}

func normalizedHTTPOrigin(raw string) (scheme, host, port string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", "", "", false
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", "", false
	}
	host = strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", "", false
	}
	port = u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme, host, port, true
}
