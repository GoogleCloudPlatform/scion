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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectgitsshkey"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ProjectGitSSHKeyStore implements store.ProjectGitSSHKeyStore using Ent ORM.
type ProjectGitSSHKeyStore struct {
	client *ent.Client
	inTx   bool
}

// NewProjectGitSSHKeyStore creates a new Ent-backed ProjectGitSSHKeyStore.
func NewProjectGitSSHKeyStore(client *ent.Client) *ProjectGitSSHKeyStore {
	return &ProjectGitSSHKeyStore{client: client}
}

var _ store.ProjectGitSSHKeyStore = (*ProjectGitSSHKeyStore)(nil)
var _ store.ProjectGitSSHKeyStore = (*CompositeStore)(nil)

func projectGitSSHKeyFromEnt(row *ent.ProjectGitSSHKey) *store.ProjectGitSSHKey {
	if row == nil {
		return nil
	}
	var rotatedAt *time.Time
	if row.RotatedAt != nil {
		t := row.RotatedAt.UTC()
		rotatedAt = &t
	}
	return &store.ProjectGitSSHKey{
		ID:               row.ID.String(),
		ProjectID:        row.ProjectID.String(),
		PublicKey:        row.PublicKey,
		Fingerprint:      row.Fingerprint,
		KeyType:          row.KeyType,
		Version:          row.Version,
		KeyVersion:       row.KeyVersion,
		CreatedBy:        row.CreatedBy,
		CreatedAt:        row.CreatedAt.UTC(),
		RotatedAt:        rotatedAt,
		KnownHosts:       row.KnownHosts,
		KnownHostsSource: row.KnownHostsSource,
	}
}

// GetProjectGitSSHKey returns the project's SSH key metadata row, or
// store.ErrNotFound when no row exists.
func (s *ProjectGitSSHKeyStore) GetProjectGitSSHKey(ctx context.Context, projectID string) (*store.ProjectGitSSHKey, error) {
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.ProjectGitSSHKey.Query().
		Where(projectgitsshkey.ProjectIDEQ(projUID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return projectGitSSHKeyFromEnt(row), nil
}

// CreateProjectGitSSHKey inserts a new metadata row with version=1.
func (s *ProjectGitSSHKeyStore) CreateProjectGitSSHKey(ctx context.Context, key *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error) {
	if key == nil {
		return nil, fmt.Errorf("%w: nil project git ssh key", store.ErrInvalidInput)
	}
	projUID, err := parseUUID(key.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid project ID %q", store.ErrInvalidInput, key.ProjectID)
	}
	if key.PublicKey == "" || key.Fingerprint == "" || key.KeyType == "" {
		return nil, fmt.Errorf("%w: public_key, fingerprint, and key_type are required", store.ErrInvalidInput)
	}
	now := key.CreatedAt
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	run := func(client *ent.Client) (*store.ProjectGitSSHKey, error) {
		if _, err := lockProjectRow(ctx, client, projUID); err != nil {
			return nil, err
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, projUID); err != nil {
			return nil, err
		}

		builder := client.ProjectGitSSHKey.Create().
			SetID(uuid.New()).
			SetProjectID(projUID).
			SetPublicKey(key.PublicKey).
			SetFingerprint(key.Fingerprint).
			SetKeyType(key.KeyType).
			SetVersion(1).
			SetKeyVersion(1).
			SetCreatedBy(key.CreatedBy).
			SetCreatedAt(now).
			SetKnownHosts(key.KnownHosts).
			SetKnownHostsSource(key.KnownHostsSource)
		if key.RotatedAt != nil {
			t := key.RotatedAt.UTC().Truncate(time.Microsecond)
			builder.SetRotatedAt(t)
		}

		row, err := builder.Save(ctx)
		if err != nil {
			if ent.IsConstraintError(err) {
				msg := strings.ToLower(err.Error())
				if strings.Contains(msg, "foreign key") || strings.Contains(msg, "sqlstate 23503") {
					return nil, store.ErrNotFound
				}
				return nil, store.ErrAlreadyExists
			}
			return nil, mapError(err)
		}
		return projectGitSSHKeyFromEnt(row), nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := run(tx.Client())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	return res, nil
}

// UpdateProjectGitSSHKeyCAS atomically updates public_key, fingerprint,
// key_type, rotated_at, and increments version where project_id=? AND
// version=expectedVersion.
func (s *ProjectGitSSHKeyStore) UpdateProjectGitSSHKeyCAS(ctx context.Context, projectID string, expectedVersion int, key *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error) {
	if key == nil {
		return nil, fmt.Errorf("%w: nil project git ssh key", store.ErrInvalidInput)
	}
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid project ID %q", store.ErrInvalidInput, projectID)
	}
	if expectedVersion < 1 {
		return nil, fmt.Errorf("%w: expected_version must be >= 1 for update", store.ErrInvalidInput)
	}
	if key.PublicKey == "" || key.Fingerprint == "" || key.KeyType == "" {
		return nil, fmt.Errorf("%w: public_key, fingerprint, and key_type are required", store.ErrInvalidInput)
	}
	rotatedAt := time.Now().UTC().Truncate(time.Microsecond)
	if key.RotatedAt != nil {
		rotatedAt = key.RotatedAt.UTC().Truncate(time.Microsecond)
	}

	run := func(client *ent.Client) (*store.ProjectGitSSHKey, error) {
		if _, err := lockProjectRow(ctx, client, projUID); err != nil {
			return nil, err
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, projUID); err != nil {
			return nil, err
		}

		n, err := client.ProjectGitSSHKey.Update().
			Where(
				projectgitsshkey.ProjectIDEQ(projUID),
				projectgitsshkey.VersionEQ(expectedVersion),
			).
			SetPublicKey(key.PublicKey).
			SetFingerprint(key.Fingerprint).
			SetKeyType(key.KeyType).
			SetRotatedAt(rotatedAt).
			SetVersion(expectedVersion + 1).
			AddKeyVersion(1).
			Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if n == 0 {
			return nil, store.ErrVersionConflict
		}
		row, err := client.ProjectGitSSHKey.Query().
			Where(projectgitsshkey.ProjectIDEQ(projUID)).
			Only(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		return projectGitSSHKeyFromEnt(row), nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := run(tx.Client())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	return res, nil
}

// UpdateProjectGitSSHKnownHostsCAS atomically updates known_hosts,
// known_hosts_source, and increments version where project_id=? AND
// version=expectedVersion.
func (s *ProjectGitSSHKeyStore) UpdateProjectGitSSHKnownHostsCAS(ctx context.Context, projectID string, expectedVersion int, knownHosts, source string) (*store.ProjectGitSSHKey, error) {
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid project ID %q", store.ErrInvalidInput, projectID)
	}
	if expectedVersion < 1 {
		return nil, fmt.Errorf("%w: expected_version must be >= 1 for known_hosts update", store.ErrInvalidInput)
	}

	run := func(client *ent.Client) (*store.ProjectGitSSHKey, error) {
		if _, err := lockProjectRow(ctx, client, projUID); err != nil {
			return nil, err
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, projUID); err != nil {
			return nil, err
		}

		n, err := client.ProjectGitSSHKey.Update().
			Where(
				projectgitsshkey.ProjectIDEQ(projUID),
				projectgitsshkey.VersionEQ(expectedVersion),
			).
			SetKnownHosts(knownHosts).
			SetKnownHostsSource(source).
			SetVersion(expectedVersion + 1).
			Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if n == 0 {
			return nil, store.ErrVersionConflict
		}
		row, err := client.ProjectGitSSHKey.Query().
			Where(projectgitsshkey.ProjectIDEQ(projUID)).
			Only(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		return projectGitSSHKeyFromEnt(row), nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := run(tx.Client())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	return res, nil
}

// DeleteProjectGitSSHKey removes the project's SSH key metadata row.
func (s *ProjectGitSSHKeyStore) DeleteProjectGitSSHKey(ctx context.Context, projectID string) error {
	projUID, err := parseUUID(projectID)
	if err != nil {
		return store.ErrNotFound
	}
	run := func(client *ent.Client) error {
		if _, err := lockProjectRow(ctx, client, projUID); err != nil {
			return err
		}
		if err := checkNoActiveWorkspaceMigration(ctx, client, projUID); err != nil {
			return err
		}
		n, err := client.ProjectGitSSHKey.Delete().
			Where(projectgitsshkey.ProjectIDEQ(projUID)).
			Exec(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return store.ErrNotFound
		}
		return nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx.Client()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return mapError(err)
	}
	return nil
}
