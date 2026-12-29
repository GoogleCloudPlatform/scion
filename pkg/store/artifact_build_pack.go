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

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

const (
	// ArtifactBuildPackScopeHub is the canonical scope_key for Hub-wide packs.
	ArtifactBuildPackScopeHub = "hub"

	// ArtifactBuildPackScopeProjectPrefix prefixes canonical project UUIDs in scope_key.
	ArtifactBuildPackScopeProjectPrefix = "project/"

	// MaxArtifactBuildPackArchiveBytes is the maximum stored archive_bytes size (8 MiB).
	MaxArtifactBuildPackArchiveBytes = 8 << 20
)

var (
	// ErrArtifactBuildPackVersionConflict is returned when installing different
	// bytes at an existing active (scope_key, pack_id, version).
	ErrArtifactBuildPackVersionConflict = errors.New("artifact build pack version conflict")

	// ErrArtifactBuildPackVersionRetired is returned when attempting to install
	// at a (scope_key, pack_id, version) that was previously retired.
	ErrArtifactBuildPackVersionRetired = errors.New("artifact build pack version is retired")

	// ErrArtifactBuildPackPreconditionFailed is returned when If-Match digest
	// does not match the stored pack digest on retirement.
	ErrArtifactBuildPackPreconditionFailed = errors.New("artifact build pack digest precondition failed")
)

// ArtifactBuildPackScopeKey builds and validates the canonical scope_key for
// either Hub-wide (projectID == "") or project-private (canonical UUID) scope.
func ArtifactBuildPackScopeKey(projectID string) (string, error) {
	if projectID == "" {
		return ArtifactBuildPackScopeHub, nil
	}
	uid, err := uuid.Parse(projectID)
	if err != nil {
		return "", fmt.Errorf("invalid project UUID %q: %w", projectID, err)
	}
	return ArtifactBuildPackScopeProjectPrefix + uid.String(), nil
}

// ArtifactBuildPackVersion represents one persisted build-pack version.
// ArchiveBytes is populated ONLY by GetArtifactBuildPackDownload; all metadata
// and list queries explicitly omit the blob column.
type ArtifactBuildPackVersion struct {
	ID                  string
	ScopeKey            string
	Scope               string // "hub" or "project"
	ProjectID           string // empty for hub scope, canonical UUID for project scope
	PackID              string
	Version             string
	Title               string
	Kind                string
	Entry               string
	Digest              string
	CanonicalDescriptor string
	ArchiveBytes        []byte
	InstalledBy         string
	InstalledAt         time.Time
	RetiredAt           *time.Time
}

// ArtifactBuildPackStore defines persistence operations for Hub-wide and
// project-private HTML artifact build packs.
type ArtifactBuildPackStore interface {
	// ListArtifactBuildPacks lists metadata (without archive_bytes) for one scope.
	ListArtifactBuildPacks(ctx context.Context, scopeKey string, includeRetired bool) ([]*ArtifactBuildPackVersion, error)

	// ListActiveArtifactBuildPacksForProject lists active metadata (without
	// archive_bytes) across both Hub-wide and the given project's private catalog.
	ListActiveArtifactBuildPacksForProject(ctx context.Context, projectID string) ([]*ArtifactBuildPackVersion, error)

	// GetArtifactBuildPackMeta returns non-blob metadata for (scopeKey, packID, version).
	GetArtifactBuildPackMeta(ctx context.Context, scopeKey, packID, version string) (*ArtifactBuildPackVersion, error)

	// GetArtifactBuildPackDownload returns metadata and archive_bytes in one query.
	// When activeOnly is true, retired rows return ErrNotFound.
	GetArtifactBuildPackDownload(ctx context.Context, scopeKey, packID, version string, activeOnly bool) (*ArtifactBuildPackVersion, error)

	// InstallArtifactBuildPack atomically installs a build pack version.
	// Returns (true, row, nil) on insert, (false, existing, nil) on idempotent
	// same-digest match, ErrArtifactBuildPackVersionRetired if the key is retired,
	// or ErrArtifactBuildPackVersionConflict if an active row has a different digest.
	InstallArtifactBuildPack(ctx context.Context, pack *ArtifactBuildPackVersion) (created bool, result *ArtifactBuildPackVersion, err error)

	// RetireArtifactBuildPack idempotently retires an installed version matching
	// expectedDigest, returning ErrArtifactBuildPackPreconditionFailed on digest
	// mismatch or ErrNotFound if absent.
	RetireArtifactBuildPack(ctx context.Context, scopeKey, packID, version, expectedDigest string) (*ArtifactBuildPackVersion, error)
}
