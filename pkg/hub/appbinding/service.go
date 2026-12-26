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

// Package appbinding implements the Hub-side Scion Applications service:
// building immutable snapshots in Hub blob storage, persisting snapshot and
// project binding records, checking mount-name collisions, and serving
// paginated snapshot manifests to Runtime Brokers (ptone/scion#11027).
package appbinding

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// DefaultBlobPageSize is the default number of blob entries returned per
	// page by GET /api/v1/apps/snapshots/{digest}.
	DefaultBlobPageSize = 500

	// MaxBlobPageSize caps the pageSize query parameter.
	MaxBlobPageSize = 500

	// DefaultSignedURLTTL is the lifetime of blob download signed URLs.
	DefaultSignedURLTTL = 15 * time.Minute
)

// Store is the narrow store slice required by the appbinding service.
type Store interface {
	store.AppSnapshotStore
	store.ProjectAppBindingStore
}

// Service owns snapshot building, binding persistence, and broker snapshot manifest serving.
type Service struct {
	store       Store
	storage     storage.Storage
	hubID       string
	sharedRoot  string
	subPathRoot string
}

// NewService constructs a new appbinding Service.
func NewService(st Store, stor storage.Storage, hubID string) *Service {
	return &Service{
		store:   st,
		storage: stor,
		hubID:   hubID,
	}
}

// WithSharedRoot configures the Hub's M2 shared-backend mount root and
// subPathRoot so PersistSnapshot also materializes snapshots to
// <sharedRoot>/[<subPathRoot>/]apps/sha256-<hex>/ (design §4.5).
func (s *Service) WithSharedRoot(sharedRoot, subPathRoot string) *Service {
	s.sharedRoot = sharedRoot
	s.subPathRoot = subPathRoot
	return s
}

// PlanSnapshot computes the snapshot manifest, digest and summary for a
// verified source bundle without writing to storage or the database. Call
// PersistSnapshot on the result once the import is authorized to apply.
func (s *Service) PlanSnapshot(bundle *projectbundle.Bundle, idx projectbundle.Index) (*appsnapshot.BuildResult, error) {
	return appsnapshot.Build(bundle, idx)
}

// PlanSnapshotWithResolvedTemplates computes the snapshot manifest, digest and
// summary for a verified source bundle, recording provenance for any external
// templates[].uri entries materialized into the bundle.
func (s *Service) PlanSnapshotWithResolvedTemplates(
	bundle *projectbundle.Bundle,
	idx projectbundle.Index,
	resolved []appsnapshot.ResolvedTemplate,
) (*appsnapshot.BuildResult, error) {
	return appsnapshot.BuildWithResolvedTemplates(bundle, idx, resolved)
}

// PersistSnapshot uploads the blobs and manifest of a planned snapshot and
// records its metadata row in app_snapshots.
func (s *Service) PersistSnapshot(
	ctx context.Context,
	bundle *projectbundle.Bundle,
	res *appsnapshot.BuildResult,
	sanitizedSourceURL string,
	sourceCommit string,
) error {
	if s.storage == nil {
		return fmt.Errorf("blob storage is not configured")
	}
	if err := res.Store(ctx, s.storage, s.hubID, bundle); err != nil {
		return err
	}
	_, err := s.store.EnsureAppSnapshot(ctx, &store.AppSnapshot{
		Digest:       res.Digest,
		Name:         res.Manifest.Name,
		Version:      res.Manifest.Version,
		MountName:    res.Manifest.MountName,
		TotalBytes:   res.TotalBytes,
		FileCount:    res.FileCount,
		HasBinaries:  res.HasBinaries,
		SourceURL:    sanitizedSourceURL,
		SourceCommit: sourceCommit,
	})
	if err != nil {
		return fmt.Errorf("record app snapshot metadata: %w", err)
	}
	if s.sharedRoot != "" {
		if _, err := MaterializeToSharedRoot(ctx, s.sharedRoot, s.subPathRoot, res.Manifest, s.storage, s.hubID); err != nil {
			return fmt.Errorf("materialize M2 app snapshot: %w", err)
		}
	}
	return nil
}

// HasMountNameCollision reports whether mountName collides with any declared
// shared directory name.
func HasMountNameCollision(mountName string, sharedDirs []api.SharedDir) bool {
	if mountName == "" {
		return false
	}
	for _, sd := range sharedDirs {
		if sd.Name == mountName {
			return true
		}
	}
	return false
}

// BindProject inserts a new project app binding row.
func (s *Service) BindProject(ctx context.Context, binding *store.ProjectAppBinding) (*store.ProjectAppBinding, error) {
	return s.store.CreateProjectAppBinding(ctx, binding)
}

// GetBinding retrieves the app binding for projectID.
func (s *Service) GetBinding(ctx context.Context, projectID string) (*store.ProjectAppBinding, error) {
	return s.store.GetProjectAppBinding(ctx, projectID)
}

// BlobDownloadInfo describes one deduplicated blob in a snapshot manifest page.
type BlobDownloadInfo struct {
	SHA256      string `json:"sha256"`
	StoragePath string `json:"storagePath"`
	URL         string `json:"url,omitempty"`
}

// SnapshotManifestResponse is the response body for GET /api/v1/apps/snapshots/{digest}.
type SnapshotManifestResponse struct {
	Digest     string                `json:"digest"`
	Manifest   *appsnapshot.Manifest `json:"manifest"`
	Blobs      []BlobDownloadInfo    `json:"blobs"`
	Page       int                   `json:"page"`
	PageSize   int                   `json:"pageSize"`
	TotalBlobs int                   `json:"totalBlobs"`
	TotalPages int                   `json:"totalPages"`
	HasMore    bool                  `json:"hasMore"`
}

// GetSnapshotManifest loads a verified snapshot manifest from Hub storage and
// returns a page of deduplicated blob download entries (signed URLs when
// supported by the storage backend, plus hub-relative storage paths for
// co-located brokers).
func (s *Service) GetSnapshotManifest(ctx context.Context, digest string, page, pageSize int) (*SnapshotManifestResponse, error) {
	if err := appsnapshot.ValidateDigest(digest); err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	if s.storage == nil {
		return nil, fmt.Errorf("blob storage is not configured")
	}
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 || pageSize > MaxBlobPageSize {
		pageSize = DefaultBlobPageSize
	}

	// Ensure the snapshot exists in the metadata table so unrecorded objects are not served.
	if _, err := s.store.GetAppSnapshot(ctx, digest); err != nil {
		return nil, err
	}

	manifest, err := appsnapshot.LoadManifest(ctx, s.storage, s.hubID, digest)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}

	// Deduplicate blob hashes in deterministic sorted order.
	seen := make(map[string]bool, len(manifest.Entries))
	hashes := make([]string, 0, len(manifest.Entries))
	for _, e := range manifest.Entries {
		if !seen[e.SHA256] {
			seen[e.SHA256] = true
			hashes = append(hashes, e.SHA256)
		}
	}
	sort.Strings(hashes)

	totalBlobs := len(hashes)
	totalPages := 1
	if totalBlobs > 0 {
		totalPages = (totalBlobs + pageSize - 1) / pageSize
	}

	start := (page - 1) * pageSize
	if start > totalBlobs {
		start = totalBlobs
	}
	end := start + pageSize
	if end > totalBlobs {
		end = totalBlobs
	}

	blobs := make([]BlobDownloadInfo, 0, end-start)
	for _, h := range hashes[start:end] {
		storagePath := appsnapshot.BlobStoragePath(s.hubID, h)
		info := BlobDownloadInfo{
			SHA256:      h,
			StoragePath: storagePath,
		}
		if signed, err := s.storage.GenerateSignedURL(ctx, storagePath, storage.SignedURLOptions{
			Method:  "GET",
			Expires: DefaultSignedURLTTL,
		}); err == nil && signed != nil {
			info.URL = signed.URL
		}
		blobs = append(blobs, info)
	}

	return &SnapshotManifestResponse{
		Digest:     digest,
		Manifest:   manifest,
		Blobs:      blobs,
		Page:       page,
		PageSize:   pageSize,
		TotalBlobs: totalBlobs,
		TotalPages: totalPages,
		HasMore:    page < totalPages,
	}, nil
}

// ExtractSourceRef extracts a best-effort ref (branch/tag/SHA) from a remote
// SCM source URL (e.g. ".../tree/<ref>/..." or "?ref=<ref>").
func ExtractSourceRef(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	if q := strings.TrimSpace(u.Query().Get("ref")); q != "" {
		return q
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "tree" || parts[i] == "blob" {
			return parts[i+1]
		}
	}
	return ""
}
