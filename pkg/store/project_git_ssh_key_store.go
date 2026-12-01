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
	"time"
)

// ProjectGitSSHKeySecretName is the reserved project-scope internal secret key
// holding the JSON envelope `{"v":<version>,"key":"<OpenSSH PEM>"}` for a
// project's dedicated Git SSH key (ptone/scion#1421, design §3.9.1).
const ProjectGitSSHKeySecretName = "SCION_GIT_SSH_KEY"

// Known-hosts source values stored in ProjectGitSSHKey.KnownHostsSource.
const (
	SSHKnownHostsSourceBundled = "bundled"
	SSHKnownHostsSourcePinned  = "pinned"
	SSHKnownHostsSourceScanned = "scanned"
)

// ProjectGitSSHKey holds the public metadata and optional pinned known_hosts
// lines for a project's dedicated Git SSH key. Private key bytes are never
// stored in this struct or its database table.
type ProjectGitSSHKey struct {
	ID               string     `json:"id,omitempty"`
	ProjectID        string     `json:"projectId"`
	PublicKey        string     `json:"publicKey"`
	Fingerprint      string     `json:"fingerprint"`
	KeyType          string     `json:"keyType"`
	Version          int        `json:"version"`
	KeyVersion       int        `json:"keyVersion"`
	CreatedBy        string     `json:"createdBy,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	RotatedAt        *time.Time `json:"rotatedAt,omitempty"`
	KnownHosts       string     `json:"knownHosts,omitempty"`
	KnownHostsSource string     `json:"knownHostsSource,omitempty"`
}

// ProjectGitSSHKeyStore defines persistence for per-project Git SSH key
// metadata and pinned known_hosts entries. At most one row exists per project;
// rows are deleted with the project via ON DELETE CASCADE.
type ProjectGitSSHKeyStore interface {
	// GetProjectGitSSHKey returns the project's SSH key metadata row, or
	// ErrNotFound when no key is configured.
	GetProjectGitSSHKey(ctx context.Context, projectID string) (*ProjectGitSSHKey, error)

	// CreateProjectGitSSHKey inserts a new metadata row with version=1.
	// Returns ErrAlreadyExists if a row already exists for projectID,
	// ErrNotFound if the project does not exist, or ErrInvalidInput if required
	// fields are missing.
	CreateProjectGitSSHKey(ctx context.Context, key *ProjectGitSSHKey) (*ProjectGitSSHKey, error)

	// UpdateProjectGitSSHKeyCAS atomically updates public_key, fingerprint,
	// key_type, rotated_at, and increments both version and key_version where
	// project_id=? AND version=expectedVersion. Returns ErrVersionConflict when
	// 0 rows matched (either missing row or concurrent modification), or ErrInvalidInput.
	UpdateProjectGitSSHKeyCAS(ctx context.Context, projectID string, expectedVersion int, key *ProjectGitSSHKey) (*ProjectGitSSHKey, error)

	// UpdateProjectGitSSHKnownHostsCAS atomically updates known_hosts,
	// known_hosts_source, and increments version where project_id=? AND
	// version=expectedVersion. Returns ErrVersionConflict when 0 rows matched
	// (either missing row or concurrent modification).
	UpdateProjectGitSSHKnownHostsCAS(ctx context.Context, projectID string, expectedVersion int, knownHosts, source string) (*ProjectGitSSHKey, error)

	// DeleteProjectGitSSHKey deletes the project's SSH key metadata row.
	// Returns ErrNotFound if no row existed.
	DeleteProjectGitSSHKey(ctx context.Context, projectID string) error
}
