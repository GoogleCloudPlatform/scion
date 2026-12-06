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

package entadapter

import (
	"context"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AppSnapshotStore implements store.AppSnapshotStore using Ent.
type AppSnapshotStore struct {
	client *ent.Client
}

// NewAppSnapshotStore constructs a new AppSnapshotStore.
func NewAppSnapshotStore(client *ent.Client) *AppSnapshotStore {
	return &AppSnapshotStore{client: client}
}

func entAppSnapshotToStore(e *ent.AppSnapshot) *store.AppSnapshot {
	return &store.AppSnapshot{
		Digest:       e.ID,
		Name:         e.Name,
		Version:      e.Version,
		MountName:    e.MountName,
		TotalBytes:   e.TotalBytes,
		FileCount:    e.FileCount,
		HasBinaries:  e.HasBinaries,
		SourceURL:    e.SourceURL,
		SourceCommit: e.SourceCommit,
		CreatedAt:    e.CreatedAt,
	}
}

// EnsureAppSnapshot inserts snap if no row exists for snap.Digest; otherwise
// returns the existing row unchanged.
func (s *AppSnapshotStore) EnsureAppSnapshot(ctx context.Context, snap *store.AppSnapshot) (*store.AppSnapshot, error) {
	if snap == nil || snap.Digest == "" {
		return nil, fmt.Errorf("%w: snapshot digest is required", store.ErrInvalidInput)
	}
	existing, err := s.client.AppSnapshot.Get(ctx, snap.Digest)
	if err == nil {
		return entAppSnapshotToStore(existing), nil
	}
	if !ent.IsNotFound(err) {
		return nil, mapError(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	createdAt := snap.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	} else {
		createdAt = createdAt.UTC().Truncate(time.Microsecond)
	}

	row, err := s.client.AppSnapshot.Create().
		SetID(snap.Digest).
		SetName(snap.Name).
		SetVersion(snap.Version).
		SetMountName(snap.MountName).
		SetTotalBytes(snap.TotalBytes).
		SetFileCount(snap.FileCount).
		SetHasBinaries(snap.HasBinaries).
		SetSourceURL(snap.SourceURL).
		SetSourceCommit(snap.SourceCommit).
		SetCreatedAt(createdAt).
		Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			// Concurrent insert won; return the committed row.
			existing, getErr := s.client.AppSnapshot.Get(ctx, snap.Digest)
			if getErr == nil {
				return entAppSnapshotToStore(existing), nil
			}
		}
		return nil, mapError(err)
	}
	return entAppSnapshotToStore(row), nil
}

// GetAppSnapshot retrieves an application snapshot by digest.
func (s *AppSnapshotStore) GetAppSnapshot(ctx context.Context, digest string) (*store.AppSnapshot, error) {
	if digest == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.AppSnapshot.Get(ctx, digest)
	if err != nil {
		return nil, mapError(err)
	}
	return entAppSnapshotToStore(row), nil
}

// ListAppSnapshots returns all recorded application snapshot metadata rows.
func (s *AppSnapshotStore) ListAppSnapshots(ctx context.Context) ([]*store.AppSnapshot, error) {
	rows, err := s.client.AppSnapshot.Query().All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.AppSnapshot, 0, len(rows))
	for _, r := range rows {
		out = append(out, entAppSnapshotToStore(r))
	}
	return out, nil
}

// DeleteAppSnapshot deletes a snapshot metadata row by digest.
func (s *AppSnapshotStore) DeleteAppSnapshot(ctx context.Context, digest string) error {
	if digest == "" {
		return store.ErrNotFound
	}
	if err := s.client.AppSnapshot.DeleteOneID(digest).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}
