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

package hubclient

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
)

// AppSnapshotBlobDownload describes one deduplicated blob download entry in a
// paginated snapshot manifest response.
type AppSnapshotBlobDownload struct {
	SHA256      string `json:"sha256"`
	StoragePath string `json:"storagePath"`
	URL         string `json:"url,omitempty"`
}

// AppSnapshotManifestResponse is the response body for
// GET /api/v1/apps/snapshots/{digest}.
type AppSnapshotManifestResponse struct {
	Digest     string                    `json:"digest"`
	Manifest   *appsnapshot.Manifest     `json:"manifest"`
	Blobs      []AppSnapshotBlobDownload `json:"blobs"`
	Page       int                       `json:"page"`
	PageSize   int                       `json:"pageSize"`
	TotalBlobs int                       `json:"totalBlobs"`
	TotalPages int                       `json:"totalPages"`
	HasMore    bool                      `json:"hasMore"`
}

// AppSnapshotService fetches immutable Scion Application snapshot manifests
// and download URLs for Runtime Brokers.
type AppSnapshotService interface {
	GetManifest(ctx context.Context, digest string, page, pageSize int) (*AppSnapshotManifestResponse, error)
	HubOrigin() string
	AuthenticatedHTTPClient() *http.Client
}

// AppSnapshotProvider is optionally implemented by hubclient.Client
// implementations that support remote Scion Application snapshot hydration.
type AppSnapshotProvider interface {
	AppSnapshots() AppSnapshotService
}

// AppSnapshots returns the Scion Application snapshot hydration service.
func (c *client) AppSnapshots() AppSnapshotService {
	return &appSnapshotService{c: c}
}

type appSnapshotService struct {
	c *client
}

func (s *appSnapshotService) GetManifest(ctx context.Context, digest string, page, pageSize int) (*AppSnapshotManifestResponse, error) {
	query := url.Values{}
	if page > 0 {
		query.Set("page", strconv.Itoa(page))
	}
	if pageSize > 0 {
		query.Set("pageSize", strconv.Itoa(pageSize))
	}
	resp, err := s.c.getWithQuery(ctx, "/api/v1/apps/snapshots/"+url.PathEscape(digest), query, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[AppSnapshotManifestResponse](resp)
}

func (s *appSnapshotService) HubOrigin() string {
	return s.c.transport.BaseURL
}

func (s *appSnapshotService) AuthenticatedHTTPClient() *http.Client {
	return s.c.transport.AuthenticatedHTTPClient()
}
