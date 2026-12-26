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
	entenvvar "github.com/GoogleCloudPlatform/scion/pkg/ent/envvar"
	entharnessconfig "github.com/GoogleCloudPlatform/scion/pkg/ent/harnessconfig"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectappbinding"
	entpsh "github.com/GoogleCloudPlatform/scion/pkg/ent/projectprestarthook"
	entskill "github.com/GoogleCloudPlatform/scion/pkg/ent/skill"
	entskillinjection "github.com/GoogleCloudPlatform/scion/pkg/ent/skillinjection"
	enttemplate "github.com/GoogleCloudPlatform/scion/pkg/ent/template"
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

// UpdateProjectAppBindingCAS atomically updates the binding for
// binding.ProjectID if its stored revision matches expectedRevision, bumping
// revision by 1. Returns ErrNotFound if no binding exists, or
// ErrRevisionConflict if expectedRevision does not match.
func (s *ProjectAppBindingStore) UpdateProjectAppBindingCAS(ctx context.Context, binding *store.ProjectAppBinding, expectedRevision int64) (*store.ProjectAppBinding, error) {
	if binding == nil {
		return nil, fmt.Errorf("%w: binding is nil", store.ErrInvalidInput)
	}
	if expectedRevision <= 0 {
		return nil, fmt.Errorf("%w: expectedRevision must be > 0", store.ErrInvalidInput)
	}
	projectUID, err := parseUUID(binding.ProjectID)
	if err != nil {
		return nil, err
	}

	sourceKind := binding.SourceKind
	if sourceKind == "" {
		sourceKind = store.AppSourceKindSCM
	}
	applyState := binding.ApplyState
	if applyState == "" {
		applyState = store.AppApplyStateOK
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
	affected, err := s.client.ProjectAppBinding.Update().
		Where(
			projectappbinding.ProjectIDEQ(projectUID),
			projectappbinding.RevisionEQ(expectedRevision),
		).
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
		SetRevision(expectedRevision + 1).
		SetUpdatedAt(now).
		SetUpdatedBy(binding.UpdatedBy).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		// Distinguish missing row from revision mismatch.
		exists, existsErr := s.client.ProjectAppBinding.Query().
			Where(projectappbinding.ProjectIDEQ(projectUID)).
			Exist(ctx)
		if existsErr != nil {
			return nil, mapError(existsErr)
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrRevisionConflict
	}

	return s.GetProjectAppBinding(ctx, binding.ProjectID)
}

// SetProjectAppResourceProvenance marks the specified project-scoped rows as
// managed_by="app" (with optional app_slug) inside a single transaction.
// It fails closed if the project's binding is missing or not in apply_state
// "applying", if any item kind is outside the allowlist, or if any row update
// does not match exactly one project-scoped (and non-sensitive for env-var) row.
func (s *ProjectAppBindingStore) SetProjectAppResourceProvenance(ctx context.Context, projectID string, items []store.AppResourceProvenance) error {
	projectUID, err := parseGetID(projectID)
	if err != nil {
		return err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin provenance transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	binding, err := tx.ProjectAppBinding.Query().
		Where(projectappbinding.ProjectIDEQ(projectUID)).
		Only(ctx)
	if err != nil {
		return mapError(err)
	}
	if string(binding.ApplyState) != store.AppApplyStateApplying {
		return fmt.Errorf("%w: project app binding apply_state is %q, expected %q",
			store.ErrInvalidInput, binding.ApplyState, store.AppApplyStateApplying)
	}

	for _, item := range items {
		var (
			affected int
			updErr   error
		)
		switch item.Kind {
		case "template":
			uid, idErr := parseUUID(item.ID)
			if idErr != nil {
				return idErr
			}
			q := tx.Template.Update().
				Where(
					enttemplate.IDEQ(uid),
					enttemplate.ScopeEQ(store.TemplateScopeProject),
					enttemplate.ScopeIDEQ(projectID),
				).
				SetManagedBy(store.ManagedByApp)
			if item.AppSlug != "" {
				q = q.SetAppSlug(item.AppSlug)
			} else {
				q = q.ClearAppSlug()
			}
			if item.SourceURL != "" {
				q = q.SetSourceURL(item.SourceURL)
			}
			if item.SourceCommit != "" {
				q = q.SetSourceCommit(item.SourceCommit)
			}
			affected, updErr = q.Save(ctx)
		case "harness-config":
			uid, idErr := parseUUID(item.ID)
			if idErr != nil {
				return idErr
			}
			q := tx.HarnessConfig.Update().
				Where(
					entharnessconfig.IDEQ(uid),
					entharnessconfig.ScopeEQ(store.HarnessConfigScopeProject),
					entharnessconfig.ScopeIDEQ(projectID),
				).
				SetManagedBy(store.ManagedByApp)
			if item.AppSlug != "" {
				q = q.SetAppSlug(item.AppSlug)
			} else {
				q = q.ClearAppSlug()
			}
			affected, updErr = q.Save(ctx)
		case "skill":
			uid, idErr := parseUUID(item.ID)
			if idErr != nil {
				return idErr
			}
			q := tx.Skill.Update().
				Where(
					entskill.IDEQ(uid),
					entskill.ScopeEQ(store.SkillScopeProject),
					entskill.ScopeIDEQ(projectID),
				).
				SetManagedBy(store.ManagedByApp)
			if item.AppSlug != "" {
				q = q.SetAppSlug(item.AppSlug)
			} else {
				q = q.ClearAppSlug()
			}
			affected, updErr = q.Save(ctx)
		case "pre-start-hook":
			uid, idErr := parseUUID(item.ID)
			if idErr != nil {
				return idErr
			}
			q := tx.ProjectPreStartHook.Update().
				Where(
					entpsh.IDEQ(uid),
					entpsh.ScopeEQ(entpsh.ScopeProject),
					entpsh.ProjectIDEQ(projectID),
				).
				SetManagedBy(store.ManagedByApp)
			if item.AppSlug != "" {
				q = q.SetAppSlug(item.AppSlug)
			} else {
				q = q.ClearAppSlug()
			}
			affected, updErr = q.Save(ctx)
		case "env-var":
			if item.Key == "" {
				return fmt.Errorf("%w: env-var key is required", store.ErrInvalidInput)
			}
			affected, updErr = tx.EnvVar.Update().
				Where(
					entenvvar.ScopeEQ(store.ScopeProject),
					entenvvar.ScopeIDEQ(projectID),
					entenvvar.KeyEQ(item.Key),
					entenvvar.SensitiveEQ(false),
				).
				SetManagedBy(store.ManagedByApp).
				Save(ctx)
		default:
			return fmt.Errorf("%w: unknown app resource provenance kind %q", store.ErrInvalidInput, item.Kind)
		}
		if updErr != nil {
			return mapError(updErr)
		}
		if affected != 1 {
			return store.ErrNotFound
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit provenance transaction: %w", err)
	}
	committed = true
	return nil
}

// DetachProjectApp atomically clears managed_by and app_slug on all app-managed
// rows for projectID and deletes the binding row (enforcing CAS when
// expectedRevision > 0) in a single transaction.
func (s *ProjectAppBindingStore) DetachProjectApp(ctx context.Context, projectID string, expectedRevision int64) error {
	projectUID, err := parseGetID(projectID)
	if err != nil {
		return err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin detach transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	existing, err := tx.ProjectAppBinding.Query().
		Where(projectappbinding.ProjectIDEQ(projectUID)).
		Only(ctx)
	if err != nil {
		return mapError(err)
	}
	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return store.ErrRevisionConflict
	}

	delQ := tx.ProjectAppBinding.Delete().Where(projectappbinding.ProjectIDEQ(projectUID))
	if expectedRevision > 0 {
		delQ = delQ.Where(projectappbinding.RevisionEQ(expectedRevision))
	}
	n, err := delQ.Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrRevisionConflict
	}

	if err := tx.Template.Update().
		Where(
			enttemplate.ScopeEQ(store.TemplateScopeProject),
			enttemplate.ScopeIDEQ(projectID),
			enttemplate.ManagedByEQ(store.ManagedByApp),
		).
		ClearManagedBy().
		ClearAppSlug().
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := tx.HarnessConfig.Update().
		Where(
			entharnessconfig.ScopeEQ(store.HarnessConfigScopeProject),
			entharnessconfig.ScopeIDEQ(projectID),
			entharnessconfig.ManagedByEQ(store.ManagedByApp),
		).
		ClearManagedBy().
		ClearAppSlug().
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := tx.Skill.Update().
		Where(
			entskill.ScopeEQ(store.SkillScopeProject),
			entskill.ScopeIDEQ(projectID),
			entskill.ManagedByEQ(store.ManagedByApp),
		).
		ClearManagedBy().
		ClearAppSlug().
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := tx.SkillInjection.Update().
		Where(
			entskillinjection.ScopeEQ(entskillinjection.ScopeProject),
			entskillinjection.ScopeIDEQ(projectID),
			entskillinjection.ManagedByEQ(store.ManagedByApp),
		).
		ClearManagedBy().
		ClearAppSlug().
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := tx.ProjectPreStartHook.Update().
		Where(
			entpsh.ScopeEQ(entpsh.ScopeProject),
			entpsh.ProjectIDEQ(projectID),
			entpsh.ManagedByEQ(store.ManagedByApp),
		).
		ClearManagedBy().
		ClearAppSlug().
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := tx.EnvVar.Update().
		Where(
			entenvvar.ScopeEQ(store.ScopeProject),
			entenvvar.ScopeIDEQ(projectID),
			entenvvar.ManagedByEQ(store.ManagedByApp),
		).
		ClearManagedBy().
		ClearAppSlug().
		Exec(ctx); err != nil {
		return mapError(err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit detach transaction: %w", err)
	}
	committed = true
	return nil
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
