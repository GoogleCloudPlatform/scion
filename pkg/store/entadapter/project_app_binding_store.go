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
	"encoding/json"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectappbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ProjectAppBindingStore implements store.ProjectAppBindingStore using Ent.
type ProjectAppBindingStore struct {
	client *ent.Client
}

// NewProjectAppBindingStore constructs a new ProjectAppBindingStore.
func NewProjectAppBindingStore(client *ent.Client) *ProjectAppBindingStore {
	return &ProjectAppBindingStore{client: client}
}

func entProjectAppBindingToStore(e *ent.ProjectAppBinding) *store.ProjectAppBinding {
	b := &store.ProjectAppBinding{
		ID:             e.ID.String(),
		ProjectID:      e.ProjectID.String(),
		SourceKind:     string(e.SourceKind),
		SourceURL:      e.SourceURL,
		Ref:            e.Ref,
		Commit:         e.Commit,
		Digest:         e.Digest,
		Name:           e.Name,
		Version:        e.Version,
		MountName:      e.MountName,
		PathOnPATH:     e.PathOnPath,
		DefaultsDigest: e.DefaultsDigest,
		ApplyState:     string(e.ApplyState),
		Revision:       e.Revision,
		CreatedAt:      e.CreatedAt,
		UpdatedAt:      e.UpdatedAt,
		UpdatedBy:      e.UpdatedBy,
	}
	if e.History != "" && e.History != "[]" {
		_ = json.Unmarshal([]byte(e.History), &b.History)
	}
	return b
}

// CreateProjectAppBinding inserts a new application binding for binding.ProjectID.
func (s *ProjectAppBindingStore) CreateProjectAppBinding(ctx context.Context, binding *store.ProjectAppBinding) (*store.ProjectAppBinding, error) {
	if binding == nil {
		return nil, fmt.Errorf("%w: binding is nil", store.ErrInvalidInput)
	}
	projectUID, err := parseUUID(binding.ProjectID)
	if err != nil {
		return nil, err
	}
	var id uuid.UUID
	if binding.ID != "" {
		id, err = parseUUID(binding.ID)
		if err != nil {
			return nil, err
		}
	} else {
		id = uuid.New()
	}

	sourceKind := binding.SourceKind
	if sourceKind == "" {
		sourceKind = store.AppSourceKindSCM
	}
	applyState := binding.ApplyState
	if applyState == "" {
		applyState = store.AppApplyStateOK
	}
	revision := binding.Revision
	if revision <= 0 {
		revision = 1
	}

	historyJSON := "[]"
	if len(binding.History) > 0 {
		data, err := json.Marshal(binding.History)
		if err != nil {
			return nil, fmt.Errorf("marshal binding history: %w", err)
		}
		historyJSON = string(data)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	row, err := s.client.ProjectAppBinding.Create().
		SetID(id).
		SetProjectID(projectUID).
		SetSourceKind(projectappbinding.SourceKind(sourceKind)).
		SetSourceURL(binding.SourceURL).
		SetRef(binding.Ref).
		SetCommit(binding.Commit).
		SetDigest(binding.Digest).
		SetName(binding.Name).
		SetVersion(binding.Version).
		SetMountName(binding.MountName).
		SetPathOnPath(binding.PathOnPATH).
		SetDefaultsDigest(binding.DefaultsDigest).
		SetApplyState(projectappbinding.ApplyState(applyState)).
		SetHistory(historyJSON).
		SetRevision(revision).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		SetUpdatedBy(binding.UpdatedBy).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entProjectAppBindingToStore(row), nil
}

// GetProjectAppBinding retrieves the binding for projectID, or ErrNotFound.
func (s *ProjectAppBindingStore) GetProjectAppBinding(ctx context.Context, projectID string) (*store.ProjectAppBinding, error) {
	projectUID, err := parseGetID(projectID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ProjectAppBinding.Query().
		Where(projectappbinding.ProjectIDEQ(projectUID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entProjectAppBindingToStore(row), nil
}

// ListProjectAppBindings returns all project application bindings.
func (s *ProjectAppBindingStore) ListProjectAppBindings(ctx context.Context) ([]*store.ProjectAppBinding, error) {
	rows, err := s.client.ProjectAppBinding.Query().All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.ProjectAppBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, entProjectAppBindingToStore(r))
	}
	return out, nil
}

// DeleteProjectAppBinding deletes the binding for projectID (idempotent on ErrNotFound).
func (s *ProjectAppBindingStore) DeleteProjectAppBinding(ctx context.Context, projectID string) error {
	projectUID, err := parseGetID(projectID)
	if err != nil {
		if err == store.ErrNotFound {
			return nil
		}
		return err
	}
	_, err = s.client.ProjectAppBinding.Delete().
		Where(projectappbinding.ProjectIDEQ(projectUID)).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}
