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

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/jiraprojectbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/jiraprojectlink"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/jiraserviceaccount"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	_ store.JiraProjectLinkStore = (*JiraProjectLinkStore)(nil)
	_ store.JiraProjectLinkStore = (*CompositeStore)(nil)
)

// JiraProjectLinkStore implements store.JiraProjectLinkStore using Ent.
//
// Global PostgreSQL row-lock order (deadlock-free across all Jira store ops):
//  1. jira_service_accounts row (FOR UPDATE) — acquired first by
//     DeleteJiraServiceAccount, ForceDeleteJiraServiceAccount,
//     CreateJiraProjectLink, UpdateJiraProjectLinkWithStatus, and
//     MutateJiraProjectLink(Assign).
//  2. jira_project_links row(s) (FOR UPDATE ORDER BY project_id) — acquired
//     second by ForceDeleteJiraServiceAccount, MarkAllJiraProjectLinksSiteMismatch,
//     MutateJiraProjectLink, UpdateJiraProjectLinkStatus, and
//     CreateJiraProjectBinding.
//  3. jira_project_bindings rows — mutated only while holding the parent
//     jira_project_links row lock.
type JiraProjectLinkStore struct {
	client *ent.Client
	inTx   bool
}

// NewJiraProjectLinkStore creates a new Ent-backed JiraProjectLinkStore.
func NewJiraProjectLinkStore(client *ent.Client) *JiraProjectLinkStore {
	return &JiraProjectLinkStore{client: client}
}

func validJiraAccessLevel(level string) (jiraprojectlink.AccessLevel, error) {
	switch level {
	case store.JiraAccessLevelRead:
		return jiraprojectlink.AccessLevelRead, nil
	case store.JiraAccessLevelReadWrite:
		return jiraprojectlink.AccessLevelReadWrite, nil
	default:
		return "", fmt.Errorf("%w: unsupported jira access level %q", store.ErrInvalidInput, level)
	}
}

func cloneJiraLinkStatus(in store.JiraProjectLinkStatus) store.JiraProjectLinkStatus {
	out := store.JiraProjectLinkStatus{
		State: in.State,
	}
	if in.CheckedAt != nil {
		t := in.CheckedAt.UTC()
		out.CheckedAt = &t
	}
	if len(in.Bindings) > 0 {
		out.Bindings = make(map[string]string, len(in.Bindings))
		for k, v := range in.Bindings {
			out.Bindings[k] = v
		}
	}
	return out
}

func normalizeJiraLinkStatus(in store.JiraProjectLinkStatus) store.JiraProjectLinkStatus {
	out := cloneJiraLinkStatus(in)
	if out.State == "" {
		out.State = store.JiraLinkStateUnverified
	}
	if out.CheckedAt != nil {
		t := out.CheckedAt.UTC().Truncate(time.Microsecond)
		out.CheckedAt = &t
	}
	return out
}

func entJiraLinkToStore(e *ent.JiraProjectLink) *store.JiraProjectLink {
	return &store.JiraProjectLink{
		ProjectID:        e.ProjectID.String(),
		ServiceAccountID: e.ServiceAccountID.String(),
		AccessLevel:      string(e.AccessLevel),
		TriggersEnabled:  e.TriggersEnabled,
		Status:           cloneJiraLinkStatus(e.Status),
		CreatedBy:        e.CreatedBy,
		Created:          e.Created.UTC(),
		Updated:          e.Updated.UTC(),
	}
}

func entJiraBindingToStore(e *ent.JiraProjectBinding) *store.JiraProjectBinding {
	return &store.JiraProjectBinding{
		ID:             e.ID.String(),
		ProjectID:      e.ProjectID.String(),
		CloudID:        e.CloudID,
		JiraProjectID:  e.JiraProjectID,
		JiraProjectKey: e.JiraProjectKey,
		VerifiedAt:     e.VerifiedAt.UTC(),
		CreatedBy:      e.CreatedBy,
		Created:        e.Created.UTC(),
	}
}

// CreateJiraProjectLink inserts a new Jira project link for a Scion project.
// Locks the target ASA row inside the transaction (FOR UPDATE on PostgreSQL;
// SQLite tx serialization) so a link cannot attach to an ASA being concurrently
// deleted.
func (s *JiraProjectLinkStore) CreateJiraProjectLink(ctx context.Context, link *store.JiraProjectLink) error {
	if link == nil {
		return fmt.Errorf("%w: jira project link is required", store.ErrInvalidInput)
	}
	projUID, err := uuid.Parse(strings.TrimSpace(link.ProjectID))
	if err != nil {
		return fmt.Errorf("%w: invalid project_id: %v", store.ErrInvalidInput, err)
	}
	asaUID, err := uuid.Parse(strings.TrimSpace(link.ServiceAccountID))
	if err != nil {
		return fmt.Errorf("%w: invalid service_account_id: %v", store.ErrInvalidInput, err)
	}
	accessLevel, err := validJiraAccessLevel(strings.TrimSpace(link.AccessLevel))
	if err != nil {
		return err
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	created := now
	if !link.Created.IsZero() {
		created = link.Created.UTC().Truncate(time.Microsecond)
	}
	updated := created
	if !link.Updated.IsZero() {
		updated = link.Updated.UTC().Truncate(time.Microsecond)
	}
	status := normalizeJiraLinkStatus(link.Status)

	run := func(client *ent.Client) (*ent.JiraProjectLink, error) {
		asaQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(asaUID))
		if client.Driver().Dialect() == dialect.Postgres {
			asaQ = asaQ.ForUpdate()
		}
		if _, err := asaQ.Only(ctx); err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("lock jira service account for link create: %w", err)
		}

		return client.JiraProjectLink.Create().
			SetID(projUID).
			SetProjectID(projUID).
			SetServiceAccountID(asaUID).
			SetAccessLevel(accessLevel).
			SetTriggersEnabled(link.TriggersEnabled).
			SetStatus(status).
			SetCreatedBy(link.CreatedBy).
			SetCreated(created).
			SetUpdated(updated).
			Save(ctx)
	}

	var row *ent.JiraProjectLink
	if s.inTx {
		row, err = run(s.client)
	} else {
		tx, txErr := s.client.Tx(ctx)
		if txErr != nil {
			return markTransient(fmt.Errorf("begin create jira project link tx: %w", txErr))
		}
		row, err = run(tx.Client())
		if err != nil {
			_ = tx.Rollback()
		} else if cErr := tx.Commit(); cErr != nil {
			return markTransient(fmt.Errorf("commit create jira project link tx: %w", cErr))
		}
	}
	if err != nil {
		if ent.IsConstraintError(err) {
			return s.classifyJiraLinkCreateConstraintError(ctx, projUID, asaUID, err)
		}
		return markTransient(err)
	}

	*link = *entJiraLinkToStore(row)
	return nil
}

func (s *JiraProjectLinkStore) classifyJiraLinkCreateConstraintError(
	ctx context.Context,
	projUID, asaUID uuid.UUID,
	origErr error,
) error {
	if exists, qErr := s.client.JiraProjectLink.Query().Where(jiraprojectlink.ProjectIDEQ(projUID)).Exist(ctx); qErr == nil && exists {
		return store.ErrJiraProjectLinkExists
	}
	if exists, qErr := s.client.Project.Query().Where(project.IDEQ(projUID)).Exist(ctx); qErr == nil && !exists {
		return store.ErrNotFound
	}
	if exists, qErr := s.client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(asaUID)).Exist(ctx); qErr == nil && !exists {
		return store.ErrNotFound
	}
	msg := strings.ToLower(origErr.Error())
	if strings.Contains(msg, "foreign key") || strings.Contains(msg, "violates foreign key") {
		return store.ErrNotFound
	}
	return store.ErrJiraProjectLinkExists
}

// GetJiraProjectLink retrieves the Jira project link for projectID.
func (s *JiraProjectLinkStore) GetJiraProjectLink(ctx context.Context, projectID string) (*store.JiraProjectLink, error) {
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.JiraProjectLink.Query().
		Where(jiraprojectlink.ProjectIDEQ(projUID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get jira project link: %w", err)
	}
	return entJiraLinkToStore(row), nil
}

// ListJiraProjectLinks returns all Jira project links ordered by project_id ascending.
func (s *JiraProjectLinkStore) ListJiraProjectLinks(ctx context.Context) ([]store.JiraProjectLink, error) {
	rows, err := s.client.JiraProjectLink.Query().
		Order(ent.Asc(jiraprojectlink.FieldProjectID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jira project links: %w", err)
	}
	out := make([]store.JiraProjectLink, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraLinkToStore(r))
	}
	return out, nil
}

// ListJiraProjectLinksByASA returns all Jira project links assigned to serviceAccountID.
func (s *JiraProjectLinkStore) ListJiraProjectLinksByASA(ctx context.Context, serviceAccountID string) ([]store.JiraProjectLink, error) {
	asaUID, err := uuid.Parse(strings.TrimSpace(serviceAccountID))
	if err != nil {
		return []store.JiraProjectLink{}, nil
	}
	rows, err := s.client.JiraProjectLink.Query().
		Where(jiraprojectlink.ServiceAccountIDEQ(asaUID)).
		Order(ent.Asc(jiraprojectlink.FieldProjectID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jira project links by ASA: %w", err)
	}
	out := make([]store.JiraProjectLink, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraLinkToStore(r))
	}
	return out, nil
}

// CountJiraProjectLinksByASA returns the number of Jira project links referencing serviceAccountID.
func (s *JiraProjectLinkStore) CountJiraProjectLinksByASA(ctx context.Context, serviceAccountID string) (int, error) {
	asaUID, err := uuid.Parse(strings.TrimSpace(serviceAccountID))
	if err != nil {
		return 0, nil
	}
	n, err := s.client.JiraProjectLink.Query().
		Where(jiraprojectlink.ServiceAccountIDEQ(asaUID)).
		Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("count jira project links by ASA: %w", err)
	}
	return n, nil
}

// UpdateJiraProjectLink updates service_account_id and access_level with OCC on expectedUpdated.
func (s *JiraProjectLinkStore) UpdateJiraProjectLink(
	ctx context.Context,
	link *store.JiraProjectLink,
	expectedUpdated time.Time,
) error {
	return s.UpdateJiraProjectLinkWithStatus(ctx, link, expectedUpdated, nil)
}

// UpdateJiraProjectLinkWithStatus atomically updates service_account_id and
// access_level with OCC on expectedUpdated and optionally applies statusUpdate
// in the same transaction. Locks the target ASA row (FOR UPDATE on PostgreSQL)
// to serialize against concurrent ASA deletion.
func (s *JiraProjectLinkStore) UpdateJiraProjectLinkWithStatus(
	ctx context.Context,
	link *store.JiraProjectLink,
	expectedUpdated time.Time,
	statusUpdate *store.JiraProjectLinkStatusUpdate,
) error {
	if link == nil {
		return fmt.Errorf("%w: jira project link is required", store.ErrInvalidInput)
	}
	if expectedUpdated.IsZero() {
		return fmt.Errorf("%w: expectedUpdated is required", store.ErrInvalidInput)
	}
	projUID, err := uuid.Parse(strings.TrimSpace(link.ProjectID))
	if err != nil {
		return store.ErrNotFound
	}
	asaUID, err := uuid.Parse(strings.TrimSpace(link.ServiceAccountID))
	if err != nil {
		return fmt.Errorf("%w: invalid service_account_id: %v", store.ErrInvalidInput, err)
	}
	accessLevel, err := validJiraAccessLevel(strings.TrimSpace(link.AccessLevel))
	if err != nil {
		return err
	}

	expected := expectedUpdated.UTC().Truncate(time.Microsecond)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !now.After(expected) {
		now = expected.Add(time.Microsecond)
	}

	run := func(client *ent.Client) (*ent.JiraProjectLink, error) {
		// Lock target ASA row first so it cannot be deleted concurrently.
		asaQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(asaUID))
		if client.Driver().Dialect() == dialect.Postgres {
			asaQ = asaQ.ForUpdate()
		}
		if _, err := asaQ.Only(ctx); err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("lock jira service account for link update: %w", err)
		}

		linkQ := client.JiraProjectLink.Query().Where(jiraprojectlink.ProjectIDEQ(projUID))
		if client.Driver().Dialect() == dialect.Postgres {
			linkQ = linkQ.ForUpdate()
		}
		row, err := linkQ.Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("lock jira project link for update: %w", err)
		}
		if !row.Updated.UTC().Truncate(time.Microsecond).Equal(expected) {
			return nil, store.ErrVersionConflict
		}
		if statusUpdate != nil {
			if expectedASA := strings.TrimSpace(statusUpdate.ExpectedServiceAccountID); expectedASA != "" && row.ServiceAccountID.String() != expectedASA {
				return nil, store.ErrJiraLinkServiceAccountChanged
			}
		}

		upd := client.JiraProjectLink.UpdateOneID(row.ID).
			SetServiceAccountID(asaUID).
			SetAccessLevel(accessLevel).
			SetUpdated(now)

		if statusUpdate != nil {
			checkedAt := statusUpdate.CheckedAt.UTC().Truncate(time.Microsecond)
			if checkedAt.IsZero() {
				checkedAt = now
			}
			if row.Status.CheckedAt != nil {
				stored := row.Status.CheckedAt.UTC().Truncate(time.Microsecond)
				if !checkedAt.After(stored) {
					checkedAt = stored.Add(time.Microsecond)
				}
			}
			nextStatus := normalizeJiraLinkStatus(statusUpdate.Status)
			t := checkedAt
			nextStatus.CheckedAt = &t
			upd.SetStatus(nextStatus)
		}

		updatedRow, err := upd.Save(ctx)
		if err != nil {
			if ent.IsConstraintError(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("update jira project link: %w", err)
		}
		return updatedRow, nil
	}

	var updatedRow *ent.JiraProjectLink
	if s.inTx {
		updatedRow, err = run(s.client)
	} else {
		tx, txErr := s.client.Tx(ctx)
		if txErr != nil {
			return markTransient(fmt.Errorf("begin update jira project link tx: %w", txErr))
		}
		defer func() { _ = tx.Rollback() }()

		updatedRow, err = run(tx.Client())
		if err != nil {
			return markTransient(err)
		}
		if cErr := tx.Commit(); cErr != nil {
			return markTransient(fmt.Errorf("commit update jira project link tx: %w", cErr))
		}
	}
	if err != nil {
		return err
	}

	*link = *entJiraLinkToStore(updatedRow)
	return nil
}

// UpdateJiraProjectLinkStatus applies a status-only update guarded by a monotonic checked_at check.
func (s *JiraProjectLinkStore) UpdateJiraProjectLinkStatus(
	ctx context.Context,
	projectID string,
	update store.JiraProjectLinkStatusUpdate,
) (bool, error) {
	if update.CheckedAt.IsZero() {
		return false, fmt.Errorf("%w: checked_at is required", store.ErrInvalidInput)
	}
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return false, store.ErrNotFound
	}

	checkedAt := update.CheckedAt.UTC().Truncate(time.Microsecond)
	nextStatus := normalizeJiraLinkStatus(update.Status)
	nextStatus.CheckedAt = &checkedAt

	run := func(client *ent.Client) (bool, error) {
		q := client.JiraProjectLink.Query().Where(jiraprojectlink.ProjectIDEQ(projUID))
		if client.Driver().Dialect() == dialect.Postgres {
			q = q.ForUpdate()
		}
		row, err := q.Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return false, store.ErrNotFound
			}
			return false, fmt.Errorf("load jira project link for status update: %w", err)
		}

		if expectedASA := strings.TrimSpace(update.ExpectedServiceAccountID); expectedASA != "" {
			if row.ServiceAccountID.String() != expectedASA {
				return false, store.ErrJiraLinkServiceAccountChanged
			}
		}

		if row.Status.CheckedAt != nil {
			storedChecked := row.Status.CheckedAt.UTC().Truncate(time.Microsecond)
			if !checkedAt.After(storedChecked) {
				return false, nil
			}
		}

		// Preserve row.Updated so background/status writes do not cause OCC
		// conflicts with concurrent admin link edits.
		if _, err := client.JiraProjectLink.UpdateOneID(row.ID).
			SetStatus(nextStatus).
			SetUpdated(row.Updated.UTC().Truncate(time.Microsecond)).
			Save(ctx); err != nil {
			if ent.IsNotFound(err) {
				return false, store.ErrNotFound
			}
			return false, fmt.Errorf("update jira project link status: %w", err)
		}
		return true, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, markTransient(fmt.Errorf("begin jira project link status tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	applied, err := run(tx.Client())
	if err != nil {
		return false, markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return false, markTransient(fmt.Errorf("commit jira project link status tx: %w", err))
	}
	return applied, nil
}

// DeleteJiraProjectLink deletes a project's Jira link (and its bindings via cascade).
func (s *JiraProjectLinkStore) DeleteJiraProjectLink(ctx context.Context, projectID string) error {
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return store.ErrNotFound
	}
	n, err := s.client.JiraProjectLink.Delete().
		Where(jiraprojectlink.ProjectIDEQ(projUID)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete jira project link: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// MarkAllJiraProjectLinksSiteMismatch sets every link's status.state to
// site_mismatch in one transaction, preserving each row's Updated timestamp.
func (s *JiraProjectLinkStore) MarkAllJiraProjectLinksSiteMismatch(ctx context.Context, checkedAt time.Time) (int, error) {
	if checkedAt.IsZero() {
		checkedAt = time.Now()
	}
	baseChecked := checkedAt.UTC().Truncate(time.Microsecond)

	run := func(client *ent.Client) (int, error) {
		q := client.JiraProjectLink.Query().Order(ent.Asc(jiraprojectlink.FieldProjectID))
		if client.Driver().Dialect() == dialect.Postgres {
			q = q.ForUpdate()
		}
		rows, err := q.All(ctx)
		if err != nil {
			return 0, fmt.Errorf("list jira project links for site_mismatch: %w", err)
		}
		for _, row := range rows {
			nextChecked := baseChecked
			if row.Status.CheckedAt != nil {
				stored := row.Status.CheckedAt.UTC().Truncate(time.Microsecond)
				if !nextChecked.After(stored) {
					nextChecked = stored.Add(time.Microsecond)
				}
			}
			nextStatus := cloneJiraLinkStatus(row.Status)
			nextStatus.State = store.JiraLinkStateSiteMismatch
			t := nextChecked
			nextStatus.CheckedAt = &t

			if _, err := client.JiraProjectLink.UpdateOneID(row.ID).
				SetStatus(nextStatus).
				SetUpdated(row.Updated.UTC().Truncate(time.Microsecond)).
				Save(ctx); err != nil {
				return 0, fmt.Errorf("mark jira project link %s site_mismatch: %w", row.ProjectID, err)
			}
		}
		return len(rows), nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, markTransient(fmt.Errorf("begin site_mismatch tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	updated, err := run(tx.Client())
	if err != nil {
		return 0, markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, markTransient(fmt.Errorf("commit site_mismatch tx: %w", err))
	}
	return updated, nil
}

// ForceDeleteJiraServiceAccount atomically deletes all links (and their
// bindings via cascade) referencing serviceAccountID together with the ASA row.
func (s *JiraProjectLinkStore) ForceDeleteJiraServiceAccount(ctx context.Context, serviceAccountID string) ([]string, error) {
	asaUID, err := uuid.Parse(strings.TrimSpace(serviceAccountID))
	if err != nil {
		return nil, store.ErrNotFound
	}

	run := func(client *ent.Client) ([]string, error) {
		asaQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(asaUID))
		if client.Driver().Dialect() == dialect.Postgres {
			asaQ = asaQ.ForUpdate()
		}
		if _, err := asaQ.Only(ctx); err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("lock jira service account for force delete: %w", err)
		}

		linkQ := client.JiraProjectLink.Query().
			Where(jiraprojectlink.ServiceAccountIDEQ(asaUID)).
			Order(ent.Asc(jiraprojectlink.FieldProjectID))
		if client.Driver().Dialect() == dialect.Postgres {
			// Lock referencing links in strictly ascending project_id order
			// before deleting so ForceDeleteJiraServiceAccount matches
			// MarkAllJiraProjectLinksSiteMismatch's lock order (rev2-O1).
			linkQ = linkQ.ForUpdate()
		}
		links, err := linkQ.All(ctx)
		if err != nil {
			return nil, fmt.Errorf("list jira project links for force delete: %w", err)
		}

		deletedProjectIDs := make([]string, 0, len(links))
		for _, l := range links {
			deletedProjectIDs = append(deletedProjectIDs, l.ProjectID.String())
		}

		if len(links) > 0 {
			if _, err := client.JiraProjectLink.Delete().
				Where(jiraprojectlink.ServiceAccountIDEQ(asaUID)).
				Exec(ctx); err != nil {
				return nil, fmt.Errorf("delete referencing jira project links: %w", err)
			}
		}

		if err := client.JiraServiceAccount.DeleteOneID(asaUID).Exec(ctx); err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("delete jira service account: %w", err)
		}

		return deletedProjectIDs, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, markTransient(fmt.Errorf("begin force delete jira ASA tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	deletedProjectIDs, err := run(tx.Client())
	if err != nil {
		return nil, markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, markTransient(fmt.Errorf("commit force delete jira ASA tx: %w", err))
	}
	return deletedProjectIDs, nil
}

// CreateJiraProjectBinding inserts a verified binding, returning the existing
// row (created=false) on duplicate (project_id, jira_project_id). Locks the
// parent jira_project_links row in the same transaction (FOR UPDATE on
// PostgreSQL; SQLite tx serialization) and returns
// store.ErrJiraLinkServiceAccountChanged when ExpectedServiceAccountID is set
// and no longer matches the link's assigned service_account_id.
func (s *JiraProjectLinkStore) CreateJiraProjectBinding(
	ctx context.Context,
	binding *store.JiraProjectBinding,
) (*store.JiraProjectBinding, bool, error) {
	if binding == nil {
		return nil, false, fmt.Errorf("%w: jira project binding is required", store.ErrInvalidInput)
	}
	projUID, err := uuid.Parse(strings.TrimSpace(binding.ProjectID))
	if err != nil {
		return nil, false, fmt.Errorf("%w: invalid project_id: %v", store.ErrInvalidInput, err)
	}
	cloudID := strings.TrimSpace(binding.CloudID)
	jiraProjectID := strings.TrimSpace(binding.JiraProjectID)
	jiraProjectKey := strings.TrimSpace(binding.JiraProjectKey)
	if cloudID == "" || jiraProjectID == "" || jiraProjectKey == "" {
		return nil, false, fmt.Errorf("%w: cloud_id, jira_project_id, and jira_project_key are required", store.ErrInvalidInput)
	}
	expectedASA := strings.TrimSpace(binding.ExpectedServiceAccountID)

	var uid uuid.UUID
	if binding.ID != "" {
		parsed, err := uuid.Parse(binding.ID)
		if err != nil {
			return nil, false, fmt.Errorf("%w: invalid binding id: %v", store.ErrInvalidInput, err)
		}
		uid = parsed
	} else {
		uid = uuid.New()
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	created := now
	if !binding.Created.IsZero() {
		created = binding.Created.UTC().Truncate(time.Microsecond)
	}
	verifiedAt := now
	if !binding.VerifiedAt.IsZero() {
		verifiedAt = binding.VerifiedAt.UTC().Truncate(time.Microsecond)
	}

	run := func(client *ent.Client) (*store.JiraProjectBinding, bool, error) {
		linkQ := client.JiraProjectLink.Query().Where(jiraprojectlink.ProjectIDEQ(projUID))
		if client.Driver().Dialect() == dialect.Postgres {
			linkQ = linkQ.ForUpdate()
		}
		linkRow, err := linkQ.Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil, false, store.ErrNotFound
			}
			return nil, false, fmt.Errorf("lock jira project link for binding insert: %w", err)
		}
		if expectedASA != "" && linkRow.ServiceAccountID.String() != expectedASA {
			return nil, false, store.ErrJiraLinkServiceAccountChanged
		}

		existing, err := client.JiraProjectBinding.Query().
			Where(
				jiraprojectbinding.ProjectIDEQ(projUID),
				jiraprojectbinding.JiraProjectIDEQ(jiraProjectID),
			).
			Only(ctx)
		if err == nil {
			return entJiraBindingToStore(existing), false, nil
		}
		if !ent.IsNotFound(err) {
			return nil, false, fmt.Errorf("check existing jira project binding: %w", err)
		}

		row, err := client.JiraProjectBinding.Create().
			SetID(uid).
			SetProjectID(projUID).
			SetCloudID(cloudID).
			SetJiraProjectID(jiraProjectID).
			SetJiraProjectKey(jiraProjectKey).
			SetVerifiedAt(verifiedAt).
			SetCreatedBy(binding.CreatedBy).
			SetCreated(created).
			Save(ctx)
		if err != nil {
			return nil, false, err
		}
		return entJiraBindingToStore(row), true, nil
	}

	var (
		out        *store.JiraProjectBinding
		wasCreated bool
	)
	if s.inTx {
		out, wasCreated, err = run(s.client)
	} else {
		tx, txErr := s.client.Tx(ctx)
		if txErr != nil {
			return nil, false, markTransient(fmt.Errorf("begin create jira project binding tx: %w", txErr))
		}
		out, wasCreated, err = run(tx.Client())
		if err != nil {
			_ = tx.Rollback()
		} else if cErr := tx.Commit(); cErr != nil {
			return nil, false, markTransient(fmt.Errorf("commit create jira project binding tx: %w", cErr))
		}
	}
	if err != nil {
		if ent.IsConstraintError(err) {
			raced, qErr := s.client.JiraProjectBinding.Query().
				Where(
					jiraprojectbinding.ProjectIDEQ(projUID),
					jiraprojectbinding.JiraProjectIDEQ(jiraProjectID),
				).
				Only(ctx)
			if qErr == nil {
				return entJiraBindingToStore(raced), false, nil
			}
			return nil, false, store.ErrAlreadyExists
		}
		return nil, false, markTransient(err)
	}

	if wasCreated {
		*binding = *out
	}
	return out, wasCreated, nil
}

// GetJiraProjectBinding retrieves a binding by (projectID, jiraProjectID).
func (s *JiraProjectLinkStore) GetJiraProjectBinding(ctx context.Context, projectID, jiraProjectID string) (*store.JiraProjectBinding, error) {
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return nil, store.ErrNotFound
	}
	jiraProjectID = strings.TrimSpace(jiraProjectID)
	if jiraProjectID == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.JiraProjectBinding.Query().
		Where(
			jiraprojectbinding.ProjectIDEQ(projUID),
			jiraprojectbinding.JiraProjectIDEQ(jiraProjectID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get jira project binding: %w", err)
	}
	return entJiraBindingToStore(row), nil
}

// ListJiraProjectBindings returns all bindings for projectID.
func (s *JiraProjectLinkStore) ListJiraProjectBindings(ctx context.Context, projectID string) ([]store.JiraProjectBinding, error) {
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return []store.JiraProjectBinding{}, nil
	}
	rows, err := s.client.JiraProjectBinding.Query().
		Where(jiraprojectbinding.ProjectIDEQ(projUID)).
		Order(ent.Asc(jiraprojectbinding.FieldJiraProjectKey), ent.Asc(jiraprojectbinding.FieldJiraProjectID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jira project bindings: %w", err)
	}
	out := make([]store.JiraProjectBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraBindingToStore(r))
	}
	return out, nil
}

// ListAllJiraProjectBindings returns all bindings across all linked Scion projects.
func (s *JiraProjectLinkStore) ListAllJiraProjectBindings(ctx context.Context) ([]store.JiraProjectBinding, error) {
	rows, err := s.client.JiraProjectBinding.Query().
		Order(
			ent.Asc(jiraprojectbinding.FieldProjectID),
			ent.Asc(jiraprojectbinding.FieldJiraProjectKey),
			ent.Asc(jiraprojectbinding.FieldJiraProjectID),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list all jira project bindings: %w", err)
	}
	out := make([]store.JiraProjectBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraBindingToStore(r))
	}
	return out, nil
}

// DeleteJiraProjectBinding deletes the binding for (projectID, jiraProjectID).
func (s *JiraProjectLinkStore) DeleteJiraProjectBinding(ctx context.Context, projectID, jiraProjectID string) error {
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return store.ErrNotFound
	}
	jiraProjectID = strings.TrimSpace(jiraProjectID)
	if jiraProjectID == "" {
		return store.ErrNotFound
	}
	n, err := s.client.JiraProjectBinding.Delete().
		Where(
			jiraprojectbinding.ProjectIDEQ(projUID),
			jiraprojectbinding.JiraProjectIDEQ(jiraProjectID),
		).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete jira project binding: %w", err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// deriveStatusClearingBinding clears only clearedJiraProjectID from the locked
// link's status.bindings and re-derives State from the locked status. Never
// clears site_mismatch (only a verify/re-proof against the current site may).
func deriveStatusClearingBinding(locked store.JiraProjectLinkStatus, clearedJiraProjectID string) store.JiraProjectLinkStatus {
	var remainingErrors map[string]string
	for k, v := range locked.Bindings {
		if k == clearedJiraProjectID {
			continue
		}
		if remainingErrors == nil {
			remainingErrors = make(map[string]string)
		}
		remainingErrors[k] = v
	}
	if locked.State == store.JiraLinkStateSiteMismatch {
		return store.JiraProjectLinkStatus{
			State:    store.JiraLinkStateSiteMismatch,
			Bindings: remainingErrors,
		}
	}
	if len(remainingErrors) > 0 {
		return store.JiraProjectLinkStatus{
			State:    store.JiraLinkStateBindingLost,
			Bindings: remainingErrors,
		}
	}
	return store.JiraProjectLinkStatus{
		State: store.JiraLinkStateOK,
	}
}

func bindingSetMatches(rows []*ent.JiraProjectBinding, expected []string) bool {
	if len(rows) != len(expected) {
		// Compare deduplicated sets in case expected has duplicates.
		expSet := make(map[string]struct{}, len(expected))
		for _, id := range expected {
			expSet[id] = struct{}{}
		}
		if len(rows) != len(expSet) {
			return false
		}
		for _, r := range rows {
			if _, ok := expSet[r.JiraProjectID]; !ok {
				return false
			}
		}
		return true
	}
	expSet := make(map[string]struct{}, len(expected))
	for _, id := range expected {
		expSet[id] = struct{}{}
	}
	if len(expSet) != len(rows) {
		return false
	}
	for _, r := range rows {
		if _, ok := expSet[r.JiraProjectID]; !ok {
			return false
		}
	}
	return true
}

func nextUpdatedStrict(prev, now time.Time) time.Time {
	p := prev.UTC().Truncate(time.Microsecond)
	n := now.UTC().Truncate(time.Microsecond)
	if !n.After(p) {
		return p.Add(time.Microsecond)
	}
	return n
}

func nextCheckedAtStrict(prev *time.Time, requested time.Time) time.Time {
	c := requested.UTC().Truncate(time.Microsecond)
	if prev != nil {
		p := prev.UTC().Truncate(time.Microsecond)
		if !c.After(p) {
			return p.Add(time.Microsecond)
		}
	}
	return c
}

// MutateJiraProjectLink executes a bind, unbind, verify, or assign mutation
// atomically in one transaction holding the link row lock (FOR UPDATE on
// PostgreSQL; SQLite tx serialization).
func (s *JiraProjectLinkStore) MutateJiraProjectLink(
	ctx context.Context,
	projectID string,
	op store.JiraProjectLinkMutation,
) (*store.JiraProjectLinkMutationResult, error) {
	projUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return nil, store.ErrNotFound
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	checkedAt := op.CheckedAt.UTC().Truncate(time.Microsecond)
	if checkedAt.IsZero() {
		checkedAt = now
	}
	expectedASA := strings.TrimSpace(op.ExpectedServiceAccountID)

	// Validate kind-specific inputs before starting a transaction.
	var (
		assignASAUID uuid.UUID
		assignLevel  jiraprojectlink.AccessLevel
		bindCloudID  string
		bindJiraID   string
		bindJiraKey  string
		bindUID      uuid.UUID
		unbindJiraID string
	)
	switch op.Kind {
	case store.JiraLinkMutationBind:
		if op.Binding == nil {
			return nil, fmt.Errorf("%w: binding is required", store.ErrInvalidInput)
		}
		bindCloudID = strings.TrimSpace(op.Binding.CloudID)
		bindJiraID = strings.TrimSpace(op.Binding.JiraProjectID)
		bindJiraKey = strings.TrimSpace(op.Binding.JiraProjectKey)
		if bindCloudID == "" || bindJiraID == "" || bindJiraKey == "" {
			return nil, fmt.Errorf("%w: cloud_id, jira_project_id, and jira_project_key are required", store.ErrInvalidInput)
		}
		if op.Binding.ID != "" {
			parsed, pErr := uuid.Parse(op.Binding.ID)
			if pErr != nil {
				return nil, fmt.Errorf("%w: invalid binding id: %v", store.ErrInvalidInput, pErr)
			}
			bindUID = parsed
		} else {
			bindUID = uuid.New()
		}
	case store.JiraLinkMutationUnbind:
		unbindJiraID = strings.TrimSpace(op.JiraProjectID)
		if unbindJiraID == "" {
			return nil, store.ErrNotFound
		}
	case store.JiraLinkMutationVerify:
		if op.Status == nil {
			return nil, fmt.Errorf("%w: status is required for verify", store.ErrInvalidInput)
		}
		if op.CheckedAt.IsZero() {
			return nil, fmt.Errorf("%w: checked_at is required for verify", store.ErrInvalidInput)
		}
	case store.JiraLinkMutationAssign:
		if op.ExpectedUpdated.IsZero() {
			return nil, fmt.Errorf("%w: expectedUpdated is required for assign", store.ErrInvalidInput)
		}
		parsedASA, pErr := uuid.Parse(strings.TrimSpace(op.ServiceAccountID))
		if pErr != nil {
			return nil, fmt.Errorf("%w: invalid service_account_id: %v", store.ErrInvalidInput, pErr)
		}
		assignASAUID = parsedASA
		lvl, lErr := validJiraAccessLevel(strings.TrimSpace(op.AccessLevel))
		if lErr != nil {
			return nil, lErr
		}
		assignLevel = lvl
	default:
		return nil, fmt.Errorf("%w: unsupported jira link mutation kind %q", store.ErrInvalidInput, op.Kind)
	}

	run := func(client *ent.Client) (*store.JiraProjectLinkMutationResult, error) {
		// Global lock order step 1: for Assign, lock the target ASA row BEFORE
		// the link row so concurrent ASA deletion cannot race with reassignment.
		if op.Kind == store.JiraLinkMutationAssign {
			asaQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(assignASAUID))
			if client.Driver().Dialect() == dialect.Postgres {
				asaQ = asaQ.ForUpdate()
			}
			if _, err := asaQ.Only(ctx); err != nil {
				if ent.IsNotFound(err) {
					return nil, store.ErrNotFound
				}
				return nil, fmt.Errorf("lock jira service account for assign: %w", err)
			}
		}

		// Global lock order step 2: lock the jira_project_links row.
		linkQ := client.JiraProjectLink.Query().Where(jiraprojectlink.ProjectIDEQ(projUID))
		if client.Driver().Dialect() == dialect.Postgres {
			linkQ = linkQ.ForUpdate()
		}
		linkRow, err := linkQ.Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("lock jira project link: %w", err)
		}

		if expectedASA != "" && linkRow.ServiceAccountID.String() != expectedASA {
			return nil, store.ErrJiraLinkServiceAccountChanged
		}

		switch op.Kind {
		case store.JiraLinkMutationBind:
			var (
				bindingOut *store.JiraProjectBinding
				created    bool
			)
			existing, err := client.JiraProjectBinding.Query().
				Where(
					jiraprojectbinding.ProjectIDEQ(projUID),
					jiraprojectbinding.JiraProjectIDEQ(bindJiraID),
				).
				Only(ctx)
			if err == nil {
				bindingOut = entJiraBindingToStore(existing)
				created = false
			} else if !ent.IsNotFound(err) {
				return nil, fmt.Errorf("check existing jira project binding: %w", err)
			} else {
				bCreated := now
				if !op.Binding.Created.IsZero() {
					bCreated = op.Binding.Created.UTC().Truncate(time.Microsecond)
				}
				bVerified := now
				if !op.Binding.VerifiedAt.IsZero() {
					bVerified = op.Binding.VerifiedAt.UTC().Truncate(time.Microsecond)
				}
				bRow, bErr := client.JiraProjectBinding.Create().
					SetID(bindUID).
					SetProjectID(projUID).
					SetCloudID(bindCloudID).
					SetJiraProjectID(bindJiraID).
					SetJiraProjectKey(bindJiraKey).
					SetVerifiedAt(bVerified).
					SetCreatedBy(op.Binding.CreatedBy).
					SetCreated(bCreated).
					Save(ctx)
				if bErr != nil {
					return nil, fmt.Errorf("insert jira project binding: %w", bErr)
				}
				bindingOut = entJiraBindingToStore(bRow)
				created = true
			}

			nextStatus := deriveStatusClearingBinding(linkRow.Status, bindJiraID)
			nextChecked := nextCheckedAtStrict(linkRow.Status.CheckedAt, checkedAt)
			nextStatus.CheckedAt = &nextChecked
			nextUpd := nextUpdatedStrict(linkRow.Updated, now)

			updatedLink, err := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetStatus(nextStatus).
				SetUpdated(nextUpd).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("update jira project link after bind: %w", err)
			}
			return &store.JiraProjectLinkMutationResult{
				Link:    entJiraLinkToStore(updatedLink),
				Binding: bindingOut,
				Created: created,
			}, nil

		case store.JiraLinkMutationUnbind:
			n, err := client.JiraProjectBinding.Delete().
				Where(
					jiraprojectbinding.ProjectIDEQ(projUID),
					jiraprojectbinding.JiraProjectIDEQ(unbindJiraID),
				).
				Exec(ctx)
			if err != nil {
				return nil, fmt.Errorf("delete jira project binding: %w", err)
			}
			if n == 0 {
				return nil, store.ErrNotFound
			}

			nextStatus := deriveStatusClearingBinding(linkRow.Status, unbindJiraID)
			nextChecked := nextCheckedAtStrict(linkRow.Status.CheckedAt, checkedAt)
			nextStatus.CheckedAt = &nextChecked
			nextUpd := nextUpdatedStrict(linkRow.Updated, now)

			updatedLink, err := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetStatus(nextStatus).
				SetUpdated(nextUpd).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("update jira project link after unbind: %w", err)
			}
			return &store.JiraProjectLinkMutationResult{
				Link: entJiraLinkToStore(updatedLink),
			}, nil

		case store.JiraLinkMutationVerify:
			if op.CheckBindingSet {
				curBindings, bErr := client.JiraProjectBinding.Query().
					Where(jiraprojectbinding.ProjectIDEQ(projUID)).
					All(ctx)
				if bErr != nil {
					return nil, fmt.Errorf("list bindings under lock for verify: %w", bErr)
				}
				if !bindingSetMatches(curBindings, op.ExpectedBindingIDs) {
					return nil, store.ErrVersionConflict
				}
			}
			if linkRow.Status.CheckedAt != nil {
				stored := linkRow.Status.CheckedAt.UTC().Truncate(time.Microsecond)
				if !checkedAt.After(stored) {
					return nil, store.ErrVersionConflict
				}
			}
			nextStatus := normalizeJiraLinkStatus(*op.Status)
			t := checkedAt
			nextStatus.CheckedAt = &t

			// Preserve linkRow.Updated so verify does not cause spurious OCC
			// conflicts with unrelated admin metadata edits.
			updatedLink, err := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetStatus(nextStatus).
				SetUpdated(linkRow.Updated.UTC().Truncate(time.Microsecond)).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("update jira project link status for verify: %w", err)
			}
			return &store.JiraProjectLinkMutationResult{
				Link: entJiraLinkToStore(updatedLink),
			}, nil

		case store.JiraLinkMutationAssign:
			expectedUpd := op.ExpectedUpdated.UTC().Truncate(time.Microsecond)
			if !linkRow.Updated.UTC().Truncate(time.Microsecond).Equal(expectedUpd) {
				return nil, store.ErrVersionConflict
			}
			if op.CheckBindingSet {
				curBindings, bErr := client.JiraProjectBinding.Query().
					Where(jiraprojectbinding.ProjectIDEQ(projUID)).
					All(ctx)
				if bErr != nil {
					return nil, fmt.Errorf("list bindings under lock for assign: %w", bErr)
				}
				if !bindingSetMatches(curBindings, op.ExpectedBindingIDs) {
					return nil, store.ErrVersionConflict
				}
			}

			nextUpd := nextUpdatedStrict(linkRow.Updated, now)
			upd := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetServiceAccountID(assignASAUID).
				SetAccessLevel(assignLevel).
				SetUpdated(nextUpd)
			if op.Status != nil {
				nextStatus := normalizeJiraLinkStatus(*op.Status)
				nextChecked := nextCheckedAtStrict(linkRow.Status.CheckedAt, checkedAt)
				nextStatus.CheckedAt = &nextChecked
				upd.SetStatus(nextStatus)
			}
			updatedLink, err := upd.Save(ctx)
			if err != nil {
				if ent.IsConstraintError(err) {
					return nil, store.ErrNotFound
				}
				return nil, fmt.Errorf("update jira project link for assign: %w", err)
			}
			return &store.JiraProjectLinkMutationResult{
				Link: entJiraLinkToStore(updatedLink),
			}, nil
		}

		return nil, fmt.Errorf("%w: unsupported jira link mutation kind %q", store.ErrInvalidInput, op.Kind)
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, markTransient(fmt.Errorf("begin mutate jira project link tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	res, err := run(tx.Client())
	if err != nil {
		return nil, markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, markTransient(fmt.Errorf("commit mutate jira project link tx: %w", err))
	}
	return res, nil
}
