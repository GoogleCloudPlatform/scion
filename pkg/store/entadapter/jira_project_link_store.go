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
	"slices"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubsetting"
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
//     CreateJiraProjectLink, and MutateJiraProjectLink(Assign).
//  2. jira_project_links row(s) (FOR UPDATE ORDER BY project_id) — acquired
//     second by ForceDeleteJiraServiceAccount and MutateJiraProjectLink.
//  3. jira_project_bindings rows — mutated only while holding the parent
//     jira_project_links row lock.
//
// MutateJiraProjectLink is the single write path for all link assignment,
// binding, and proof-status mutations (including Phase A4's health sweep).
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
	out := &store.JiraProjectBinding{
		ID:             e.ID.String(),
		ProjectID:      e.ProjectID.String(),
		CloudID:        e.CloudID,
		JiraProjectID:  e.JiraProjectID,
		JiraProjectKey: e.JiraProjectKey,
		VerifiedAt:     e.VerifiedAt.UTC(),
		CreatedBy:      e.CreatedBy,
		Created:        e.Created.UTC(),
	}
	if e.VerifiedServiceAccountID != nil {
		out.VerifiedServiceAccountID = e.VerifiedServiceAccountID.String()
	}
	if e.LastErrorCode != nil {
		out.LastErrorCode = *e.LastErrorCode
	}
	if e.CheckedAt != nil {
		t := e.CheckedAt.UTC()
		out.CheckedAt = &t
	}
	return out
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
		asaRow, err := asaQ.Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil, store.ErrNotFound
			}
			return nil, fmt.Errorf("lock jira service account for link create: %w", err)
		}
		if reqScope := strings.TrimSpace(link.RequiredScope); reqScope != "" && !slices.Contains(asaRow.GrantedScopes, reqScope) {
			return nil, store.ErrJiraAccessLevelNotAllowed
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
			// before deleting to preserve the global PostgreSQL lock order.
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

// ListJiraProjectBindingsForJiraProject returns all bindings matching
// (cloudID, jiraProjectID) using the (cloud_id, jira_project_id) index,
// ordered by project_id ascending.
func (s *JiraProjectLinkStore) ListJiraProjectBindingsForJiraProject(ctx context.Context, cloudID, jiraProjectID string) ([]store.JiraProjectBinding, error) {
	cloudID = strings.TrimSpace(cloudID)
	jiraProjectID = strings.TrimSpace(jiraProjectID)
	if cloudID == "" || jiraProjectID == "" {
		return []store.JiraProjectBinding{}, nil
	}
	rows, err := s.client.JiraProjectBinding.Query().
		Where(
			jiraprojectbinding.CloudIDEQ(cloudID),
			jiraprojectbinding.JiraProjectIDEQ(jiraProjectID),
		).
		Order(ent.Asc(jiraprojectbinding.FieldProjectID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jira project bindings for jira project: %w", err)
	}
	out := make([]store.JiraProjectBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraBindingToStore(r))
	}
	return out, nil
}

// ListJiraProjectBindingsByCloud returns all bindings for cloudID, ordered by
// project_id, jira_project_key, jira_project_id ascending.
func (s *JiraProjectLinkStore) ListJiraProjectBindingsByCloud(ctx context.Context, cloudID string) ([]store.JiraProjectBinding, error) {
	cloudID = strings.TrimSpace(cloudID)
	if cloudID == "" {
		return []store.JiraProjectBinding{}, nil
	}
	rows, err := s.client.JiraProjectBinding.Query().
		Where(jiraprojectbinding.CloudIDEQ(cloudID)).
		Order(
			ent.Asc(jiraprojectbinding.FieldProjectID),
			ent.Asc(jiraprojectbinding.FieldJiraProjectKey),
			ent.Asc(jiraprojectbinding.FieldJiraProjectID),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jira project bindings by cloud: %w", err)
	}
	out := make([]store.JiraProjectBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraBindingToStore(r))
	}
	return out, nil
}

func bindingSetMatches(rows []*ent.JiraProjectBinding, expected []string) bool {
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

// applyBindingProofsLocked updates only the binding rows in curBindings whose
// (jira_project_id, cloud_id) matches each proof result, guarded by each row's
// monotonic checked_at. Old-cloud rows and rows not in proofs are untouched.
// When enforceMonotonic is true (Verify / health sweep), any targeted row whose
// stored checked_at >= checkedAt returns store.ErrVersionConflict.
func applyBindingProofsLocked(
	ctx context.Context,
	client *ent.Client,
	curBindings []*ent.JiraProjectBinding,
	proofASAUID uuid.UUID,
	checkedAt time.Time,
	proofs []store.JiraBindingProofResult,
	enforceMonotonic bool,
) error {
	if len(proofs) == 0 {
		return nil
	}
	byJiraID := make(map[string]*ent.JiraProjectBinding, len(curBindings))
	for _, b := range curBindings {
		byJiraID[b.JiraProjectID] = b
	}
	for _, pr := range proofs {
		row, ok := byJiraID[strings.TrimSpace(pr.JiraProjectID)]
		if !ok {
			continue
		}
		if row.CloudID != strings.TrimSpace(pr.CloudID) {
			// Never touch an old-cloud row or a row re-bound to another cloud.
			continue
		}
		rowChecked := checkedAt
		if row.CheckedAt != nil {
			stored := row.CheckedAt.UTC().Truncate(time.Microsecond)
			if !rowChecked.After(stored) {
				if enforceMonotonic {
					return store.ErrVersionConflict
				}
				// On Assign, a proof that started before a newer per-row check
				// must never overwrite that newer error/proof (rev4-R3).
				continue
			}
		}
		upd := client.JiraProjectBinding.UpdateOneID(row.ID).
			SetCheckedAt(rowChecked)
		if pr.Succeeded {
			upd.SetVerifiedServiceAccountID(proofASAUID).
				SetVerifiedAt(rowChecked).
				ClearLastErrorCode()
			if k := strings.TrimSpace(pr.JiraProjectKey); k != "" {
				upd.SetJiraProjectKey(k)
			}
		} else {
			upd.SetLastErrorCode(strings.TrimSpace(pr.LastErrorCode))
		}
		if _, err := upd.Save(ctx); err != nil {
			return fmt.Errorf("update jira project binding proof %s: %w", row.JiraProjectID, err)
		}
	}
	return nil
}

// checkPersistedJiraCloudID compares expectedCloudID against the persisted
// "jira" operational settings row inside the active transaction. When no
// "jira" row exists in hub_settings (YAML mode), this check is a no-op.
func checkPersistedJiraCloudID(ctx context.Context, client *ent.Client, expectedCloudID string) error {
	expected := strings.ToLower(strings.TrimSpace(expectedCloudID))
	if expected == "" {
		return nil
	}
	row, err := client.HubSetting.Query().
		Where(hubsetting.SectionEQ("jira")).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read persisted jira settings for bind check: %w", err)
	}
	var doc struct {
		CloudID string `json:"cloud_id"`
	}
	if err := json.Unmarshal(row.Value, &doc); err != nil {
		return fmt.Errorf("parse persisted jira settings for bind check: %w", err)
	}
	persisted := strings.ToLower(strings.TrimSpace(doc.CloudID))
	if persisted != expected {
		return store.ErrJiraSiteChanged
	}
	return nil
}

func nextUpdatedStrict(prev, now time.Time) time.Time {
	p := prev.UTC().Truncate(time.Microsecond)
	n := now.UTC().Truncate(time.Microsecond)
	if !n.After(p) {
		return p.Add(time.Microsecond)
	}
	return n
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
	case store.JiraLinkMutationSetTriggersEnabled:
		// No extra input validation beyond projectID and lock.
	default:
		return nil, fmt.Errorf("%w: unsupported jira link mutation kind %q", store.ErrInvalidInput, op.Kind)
	}

	run := func(client *ent.Client) (*store.JiraProjectLinkMutationResult, error) {
		// Global lock order step 1: for Assign, lock the target ASA row BEFORE
		// the link row so concurrent ASA deletion or scope updates cannot race
		// with reassignment (rev5-O4).
		if op.Kind == store.JiraLinkMutationAssign {
			asaQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(assignASAUID))
			if client.Driver().Dialect() == dialect.Postgres {
				asaQ = asaQ.ForUpdate()
			}
			asaRow, err := asaQ.Only(ctx)
			if err != nil {
				if ent.IsNotFound(err) {
					return nil, store.ErrNotFound
				}
				return nil, fmt.Errorf("lock jira service account for assign: %w", err)
			}
			if reqScope := strings.TrimSpace(op.RequiredScope); reqScope != "" && !slices.Contains(asaRow.GrantedScopes, reqScope) {
				return nil, store.ErrJiraAccessLevelNotAllowed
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
			if err := checkPersistedJiraCloudID(ctx, client, op.ExpectedCloudID); err != nil {
				return nil, err
			}

			// Require an explicit proving ASA (never default to linkRow.ServiceAccountID)
			// so a caller that omits both VerifiedServiceAccountID and
			// ExpectedServiceAccountID fails closed (rev4-fv / rev3-fv optional a).
			rawASA := strings.TrimSpace(op.Binding.VerifiedServiceAccountID)
			if rawASA == "" {
				rawASA = expectedASA
			}
			if rawASA == "" {
				return nil, fmt.Errorf("%w: binding verified_service_account_id or expected_service_account_id is required", store.ErrInvalidInput)
			}
			bindASAUID, pErr := uuid.Parse(rawASA)
			if pErr != nil {
				return nil, fmt.Errorf("%w: invalid verified_service_account_id: %v", store.ErrInvalidInput, pErr)
			}

			bVerified := now
			if !op.Binding.VerifiedAt.IsZero() {
				bVerified = op.Binding.VerifiedAt.UTC().Truncate(time.Microsecond)
			}

			var (
				bindingOut *store.JiraProjectBinding
				created    bool
				updated    bool
			)
			existing, err := client.JiraProjectBinding.Query().
				Where(
					jiraprojectbinding.ProjectIDEQ(projUID),
					jiraprojectbinding.JiraProjectIDEQ(bindJiraID),
				).
				Only(ctx)
			if err == nil {
				// Design §3.3 (rev5-O2 option b): Jira numeric project IDs are
				// unique only within one site (new sites commonly start at 10000).
				// Re-proving an old-cloud row in place is allowed ONLY when the
				// Jira project key matches; a different key on a different cloud
				// is a different Jira project and must fail with 409 without
				// overwriting the old-site binding.
				if existing.CloudID != bindCloudID && !strings.EqualFold(existing.JiraProjectKey, bindJiraKey) {
					return nil, &store.JiraPreviousSiteBindingConflictError{
						ExistingKey:     existing.JiraProjectKey,
						ExistingCloudID: existing.CloudID,
						JiraProjectID:   existing.JiraProjectID,
						RequestedKey:    bindJiraKey,
					}
				}
				needsUpdate := existing.CloudID != bindCloudID ||
					existing.VerifiedServiceAccountID == nil ||
					*existing.VerifiedServiceAccountID != bindASAUID ||
					(existing.LastErrorCode != nil && *existing.LastErrorCode != "")
				if needsUpdate {
					// Do not clear a newer error or overwrite a newer check
					// recorded after this bind proof started (rev4-R3).
					if existing.CheckedAt != nil {
						stored := existing.CheckedAt.UTC().Truncate(time.Microsecond)
						if !checkedAt.After(stored) {
							return nil, store.ErrVersionConflict
						}
					}
					// Re-proof on the current site/ASA updates the row in place
					// (design §3.3, rev3-R2, NEW-1).
					uRow, uErr := client.JiraProjectBinding.UpdateOneID(existing.ID).
						SetCloudID(bindCloudID).
						SetJiraProjectKey(bindJiraKey).
						SetVerifiedAt(bVerified).
						SetVerifiedServiceAccountID(bindASAUID).
						ClearLastErrorCode().
						SetCheckedAt(checkedAt).
						Save(ctx)
					if uErr != nil {
						return nil, fmt.Errorf("update jira project binding on re-proof: %w", uErr)
					}
					bindingOut = entJiraBindingToStore(uRow)
					updated = true
				} else {
					bindingOut = entJiraBindingToStore(existing)
				}
			} else if !ent.IsNotFound(err) {
				return nil, fmt.Errorf("check existing jira project binding: %w", err)
			} else {
				bCreated := now
				if !op.Binding.Created.IsZero() {
					bCreated = op.Binding.Created.UTC().Truncate(time.Microsecond)
				}
				bRow, bErr := client.JiraProjectBinding.Create().
					SetID(bindUID).
					SetProjectID(projUID).
					SetCloudID(bindCloudID).
					SetJiraProjectID(bindJiraID).
					SetJiraProjectKey(bindJiraKey).
					SetVerifiedAt(bVerified).
					SetVerifiedServiceAccountID(bindASAUID).
					SetCheckedAt(checkedAt).
					SetCreatedBy(op.Binding.CreatedBy).
					SetCreated(bCreated).
					Save(ctx)
				if bErr != nil {
					return nil, fmt.Errorf("insert jira project binding: %w", bErr)
				}
				bindingOut = entJiraBindingToStore(bRow)
				created = true
			}

			linkOut := linkRow
			if created || updated {
				nextUpd := nextUpdatedStrict(linkRow.Updated, now)
				updatedLink, uErr := client.JiraProjectLink.UpdateOneID(linkRow.ID).
					SetUpdated(nextUpd).
					Save(ctx)
				if uErr != nil {
					return nil, fmt.Errorf("update jira project link after bind: %w", uErr)
				}
				linkOut = updatedLink
			}
			return &store.JiraProjectLinkMutationResult{
				Link:    entJiraLinkToStore(linkOut),
				Binding: bindingOut,
				Created: created,
				Updated: updated,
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

			nextUpd := nextUpdatedStrict(linkRow.Updated, now)
			updatedLink, err := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetUpdated(nextUpd).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("update jira project link after unbind: %w", err)
			}
			return &store.JiraProjectLinkMutationResult{
				Link: entJiraLinkToStore(updatedLink),
			}, nil

		case store.JiraLinkMutationVerify:
			curBindings, bErr := client.JiraProjectBinding.Query().
				Where(jiraprojectbinding.ProjectIDEQ(projUID)).
				All(ctx)
			if bErr != nil {
				return nil, fmt.Errorf("list bindings under lock for verify: %w", bErr)
			}
			if op.CheckBindingSet && !bindingSetMatches(curBindings, op.ExpectedBindingIDs) {
				return nil, store.ErrVersionConflict
			}

			if len(op.BindingProofs) > 0 {
				// Require an explicit proving ASA whenever BindingProofs is
				// non-empty (never default to linkRow.ServiceAccountID) so
				// Phase A4's health sweep fails closed if it omits the proving
				// ASA (rev4-fv / rev3-fv optional a).
				rawASA := strings.TrimSpace(op.ProofServiceAccountID)
				if rawASA == "" {
					rawASA = expectedASA
				}
				if rawASA == "" {
					return nil, fmt.Errorf("%w: proof_service_account_id or expected_service_account_id is required when binding_proofs is non-empty", store.ErrInvalidInput)
				}
				proofASAUID, pErr := uuid.Parse(rawASA)
				if pErr != nil {
					return nil, fmt.Errorf("%w: invalid proof_service_account_id: %v", store.ErrInvalidInput, pErr)
				}
				if err := applyBindingProofsLocked(ctx, client, curBindings, proofASAUID, checkedAt, op.BindingProofs, true); err != nil {
					return nil, err
				}
			}
			return &store.JiraProjectLinkMutationResult{
				Link: entJiraLinkToStore(linkRow),
			}, nil

		case store.JiraLinkMutationAssign:
			expectedUpd := op.ExpectedUpdated.UTC().Truncate(time.Microsecond)
			if !linkRow.Updated.UTC().Truncate(time.Microsecond).Equal(expectedUpd) {
				return nil, store.ErrVersionConflict
			}
			var curBindings []*ent.JiraProjectBinding
			if op.CheckBindingSet || len(op.BindingProofs) > 0 {
				var bErr error
				curBindings, bErr = client.JiraProjectBinding.Query().
					Where(jiraprojectbinding.ProjectIDEQ(projUID)).
					All(ctx)
				if bErr != nil {
					return nil, fmt.Errorf("list bindings under lock for assign: %w", bErr)
				}
				if op.CheckBindingSet && !bindingSetMatches(curBindings, op.ExpectedBindingIDs) {
					return nil, store.ErrVersionConflict
				}
			}

			nextUpd := nextUpdatedStrict(linkRow.Updated, now)
			updatedLink, err := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetServiceAccountID(assignASAUID).
				SetAccessLevel(assignLevel).
				SetUpdated(nextUpd).
				Save(ctx)
			if err != nil {
				if ent.IsConstraintError(err) {
					return nil, store.ErrNotFound
				}
				return nil, fmt.Errorf("update jira project link for assign: %w", err)
			}

			if len(op.BindingProofs) > 0 {
				if err := applyBindingProofsLocked(ctx, client, curBindings, assignASAUID, checkedAt, op.BindingProofs, false); err != nil {
					return nil, err
				}
			}
			return &store.JiraProjectLinkMutationResult{
				Link: entJiraLinkToStore(updatedLink),
			}, nil

		case store.JiraLinkMutationSetTriggersEnabled:
			prevTriggersEnabled := linkRow.TriggersEnabled
			nextUpd := nextUpdatedStrict(linkRow.Updated, now)
			updatedLink, err := client.JiraProjectLink.UpdateOneID(linkRow.ID).
				SetTriggersEnabled(op.TriggersEnabled).
				SetUpdated(nextUpd).
				Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("update jira project link triggers_enabled: %w", err)
			}
			return &store.JiraProjectLinkMutationResult{
				Link:                    entJiraLinkToStore(updatedLink),
				PreviousTriggersEnabled: prevTriggersEnabled,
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
