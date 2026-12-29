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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifactpacks"
)

// ArtifactBuildPackSummary is one active build-pack entry returned by the
// consumer list endpoint.
type ArtifactBuildPackSummary struct {
	Scope     string `json:"scope"`
	ProjectID string `json:"projectId,omitempty"`
	ID        string `json:"id"`
	Version   string `json:"version"`
	Title     string `json:"title"`
	Kind      string `json:"kind"`
	Entry     string `json:"entry"`
	Digest    string `json:"digest"`
}

// ArtifactBuildPackListResponse is returned by GET /api/v1/projects/{projectId}/artifact-build-packs.
type ArtifactBuildPackListResponse struct {
	Packs      []ArtifactBuildPackSummary `json:"packs"`
	NextCursor string                     `json:"nextCursor,omitempty"`
}

// ListArtifactBuildPacksOptions filters and paginates ListBuildPacks.
type ListArtifactBuildPacksOptions struct {
	Scope  string
	Kind   string
	Cursor string
	Limit  int
}

// ListBuildPacks implements ArtifactService.
func (s *artifactService) ListBuildPacks(ctx context.Context, projectID string, opts *ListArtifactBuildPacksOptions) (*ArtifactBuildPackListResponse, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, fmt.Errorf("project ID is required")
	}
	q := url.Values{}
	if opts != nil {
		if opts.Scope != "" {
			q.Set("scope", opts.Scope)
		}
		if opts.Kind != "" {
			q.Set("kind", opts.Kind)
		}
		if opts.Cursor != "" {
			q.Set("cursor", opts.Cursor)
		}
		if opts.Limit > 0 {
			q.Set("limit", strconv.Itoa(opts.Limit))
		}
	}
	path := fmt.Sprintf("/api/v1/projects/%s/artifact-build-packs", url.PathEscape(projectID))
	resp, err := s.c.transport.GetWithQuery(ctx, path, q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactBuildPackListResponse](resp)
}

// DownloadBuildPackSource implements ArtifactService.
func (s *artifactService) DownloadBuildPackSource(ctx context.Context, projectID, scope, packID, version string) ([]byte, string, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, "", fmt.Errorf("project ID is required")
	}
	if scope != "hub" && scope != "project" {
		return nil, "", fmt.Errorf("scope must be \"hub\" or \"project\"")
	}
	if strings.TrimSpace(packID) == "" || strings.TrimSpace(version) == "" {
		return nil, "", fmt.Errorf("pack ID and version are required")
	}

	path := fmt.Sprintf("/api/v1/projects/%s/artifact-build-packs/%s/%s/%s/source",
		url.PathEscape(projectID),
		url.PathEscape(scope),
		url.PathEscape(packID),
		url.PathEscape(version),
	)
	resp, err := s.c.transport.Get(ctx, path, nil)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, "", apiclient.ParseErrorResponse(resp)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, artifactpacks.MaxCompressedBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read build-pack archive: %w", err)
	}
	if len(raw) > artifactpacks.MaxCompressedBytes {
		return nil, "", fmt.Errorf("%w: downloaded archive exceeds %d bytes", artifactpacks.ErrTooLarge, artifactpacks.MaxCompressedBytes)
	}
	digest := strings.ToLower(strings.Trim(strings.TrimSpace(resp.Header.Get("X-Scion-Pack-Digest")), `"`))
	if digest == "" {
		digest = strings.ToLower(strings.Trim(strings.TrimSpace(resp.Header.Get("ETag")), `"`))
	}
	return raw, digest, nil
}
