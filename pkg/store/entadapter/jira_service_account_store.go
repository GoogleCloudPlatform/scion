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
	"github.com/GoogleCloudPlatform/scion/pkg/ent/jiraprojectlink"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/jiraserviceaccount"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	_ store.JiraServiceAccountStore = (*JiraServiceAccountStore)(nil)
	_ store.JiraServiceAccountStore = (*CompositeStore)(nil)
)

// JiraServiceAccountStore implements store.JiraServiceAccountStore using Ent.
type JiraServiceAccountStore struct {
	client *ent.Client
	inTx   bool
}

// NewJiraServiceAccountStore creates a new Ent-backed JiraServiceAccountStore.
func NewJiraServiceAccountStore(client *ent.Client) *JiraServiceAccountStore {
	return &JiraServiceAccountStore{client: client}
}

func entJiraSAToStore(e *ent.JiraServiceAccount) *store.JiraServiceAccount {
	out := &store.JiraServiceAccount{
		ID:                e.ID.String(),
		Name:              e.Name,
		ClientID:          e.ClientID,
		AccountID:         e.AccountID,
		DisplayName:       e.DisplayName,
		MCPKeyPresent:     e.McpKeyPresent,
		MCPReadKeyPresent: e.McpReadKeyPresent,
		Status:            cloneJiraASAStatus(e.Status),
		CreatedBy:         e.CreatedBy,
		Created:           e.Created.UTC(),
		Updated:           e.Updated.UTC(),
	}
	if len(e.GrantedScopes) > 0 {
		out.GrantedScopes = append([]string(nil), e.GrantedScopes...)
	} else {
		out.GrantedScopes = []string{}
	}
	if e.McpKeySetAt != nil {
		t := e.McpKeySetAt.UTC()
		out.MCPKeySetAt = &t
	}
	if e.McpReadKeySetAt != nil {
		t := e.McpReadKeySetAt.UTC()
		out.MCPReadKeySetAt = &t
	}
	return out
}

func cloneJiraASAStatus(in store.JiraServiceAccountStatus) store.JiraServiceAccountStatus {
	out := in
	if in.CheckedAt != nil {
		t := in.CheckedAt.UTC()
		out.CheckedAt = &t
	}
	if in.MCPOK != nil {
		v := *in.MCPOK
		out.MCPOK = &v
	}
	if in.MCPReadOK != nil {
		v := *in.MCPReadOK
		out.MCPReadOK = &v
	}
	return out
}

func normalizeJiraASAStatus(in store.JiraServiceAccountStatus) store.JiraServiceAccountStatus {
	out := cloneJiraASAStatus(in)
	if out.State == "" {
		out.State = store.JiraASAStateUnverified
	}
	if out.CheckedAt != nil {
		t := out.CheckedAt.UTC().Truncate(time.Microsecond)
		out.CheckedAt = &t
	}
	return out
}

func normalizeOptionalTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC().Truncate(time.Microsecond)
	return &v
}

// classifyJiraSAConstraintError maps a unique-constraint error on
// jira_service_accounts to ErrJiraServiceAccountNameConflict or
// ErrJiraServiceAccountAccountIDConflict in a dialect-independent way.
func (s *JiraServiceAccountStore) classifyJiraSAConstraintError(
	ctx context.Context,
	client *ent.Client,
	excludeID *uuid.UUID,
	name, accountID string,
	origErr error,
) error {
	nameQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.NameEQ(name))
	if excludeID != nil {
		nameQ = nameQ.Where(jiraserviceaccount.IDNEQ(*excludeID))
	}
	if exists, qErr := nameQ.Exist(ctx); qErr == nil && exists {
		return store.ErrJiraServiceAccountNameConflict
	}

	acctQ := client.JiraServiceAccount.Query().Where(jiraserviceaccount.AccountIDEQ(accountID))
	if excludeID != nil {
		acctQ = acctQ.Where(jiraserviceaccount.IDNEQ(*excludeID))
	}
	if exists, qErr := acctQ.Exist(ctx); qErr == nil && exists {
		return store.ErrJiraServiceAccountAccountIDConflict
	}

	// Fallback: inspect error text (e.g. if a rolled-back Postgres tx cannot
	// run follow-up queries on the same connection).
	msg := strings.ToLower(origErr.Error())
	if strings.Contains(msg, "account_id") {
		return store.ErrJiraServiceAccountAccountIDConflict
	}
	if strings.Contains(msg, "name") {
		return store.ErrJiraServiceAccountNameConflict
	}
	return store.ErrAlreadyExists
}

// CreateJiraServiceAccount inserts a new pool Atlassian service account.
func (s *JiraServiceAccountStore) CreateJiraServiceAccount(ctx context.Context, sa *store.JiraServiceAccount) error {
	if sa == nil {
		return fmt.Errorf("%w: jira service account is required", store.ErrInvalidInput)
	}
	name := strings.TrimSpace(sa.Name)
	clientID := strings.TrimSpace(sa.ClientID)
	accountID := strings.TrimSpace(sa.AccountID)
	if name == "" || clientID == "" || accountID == "" {
		return fmt.Errorf("%w: name, client_id, and account_id are required", store.ErrInvalidInput)
	}

	var uid uuid.UUID
	if sa.ID != "" {
		parsed, err := uuid.Parse(sa.ID)
		if err != nil {
			return fmt.Errorf("%w: invalid jira service account id: %v", store.ErrInvalidInput, err)
		}
		uid = parsed
	} else {
		uid = uuid.New()
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	created := now
	if !sa.Created.IsZero() {
		created = sa.Created.UTC().Truncate(time.Microsecond)
	}
	updated := created
	if !sa.Updated.IsZero() {
		updated = sa.Updated.UTC().Truncate(time.Microsecond)
	}

	scopes := append([]string(nil), sa.GrantedScopes...)
	if scopes == nil {
		scopes = []string{}
	}
	status := normalizeJiraASAStatus(sa.Status)
	mcpKeySetAt := normalizeOptionalTime(sa.MCPKeySetAt)
	mcpReadKeySetAt := normalizeOptionalTime(sa.MCPReadKeySetAt)

	builder := s.client.JiraServiceAccount.Create().
		SetID(uid).
		SetName(name).
		SetClientID(clientID).
		SetAccountID(accountID).
		SetDisplayName(sa.DisplayName).
		SetGrantedScopes(scopes).
		SetMcpKeyPresent(sa.MCPKeyPresent).
		SetMcpReadKeyPresent(sa.MCPReadKeyPresent).
		SetNillableMcpKeySetAt(mcpKeySetAt).
		SetNillableMcpReadKeySetAt(mcpReadKeySetAt).
		SetStatus(status).
		SetCreatedBy(sa.CreatedBy).
		SetCreated(created).
		SetUpdated(updated)

	row, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return s.classifyJiraSAConstraintError(ctx, s.client, nil, name, accountID, err)
		}
		return fmt.Errorf("create jira service account: %w", err)
	}

	*sa = *entJiraSAToStore(row)
	return nil
}

// GetJiraServiceAccount retrieves a pool Atlassian service account by UUID.
func (s *JiraServiceAccountStore) GetJiraServiceAccount(ctx context.Context, id string) (*store.JiraServiceAccount, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.JiraServiceAccount.Get(ctx, uid)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get jira service account: %w", err)
	}
	return entJiraSAToStore(row), nil
}

// GetJiraServiceAccountByName retrieves a pool Atlassian service account by name.
func (s *JiraServiceAccountStore) GetJiraServiceAccountByName(ctx context.Context, name string) (*store.JiraServiceAccount, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.JiraServiceAccount.Query().
		Where(jiraserviceaccount.NameEQ(name)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get jira service account by name: %w", err)
	}
	return entJiraSAToStore(row), nil
}

// GetJiraServiceAccountByAccountID retrieves a pool Atlassian service account by Atlassian accountId.
func (s *JiraServiceAccountStore) GetJiraServiceAccountByAccountID(ctx context.Context, accountID string) (*store.JiraServiceAccount, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.JiraServiceAccount.Query().
		Where(jiraserviceaccount.AccountIDEQ(accountID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get jira service account by account_id: %w", err)
	}
	return entJiraSAToStore(row), nil
}

// ListJiraServiceAccounts returns all pool Atlassian service accounts ordered by name.
func (s *JiraServiceAccountStore) ListJiraServiceAccounts(ctx context.Context) ([]store.JiraServiceAccount, error) {
	rows, err := s.client.JiraServiceAccount.Query().
		Order(ent.Asc(jiraserviceaccount.FieldName)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jira service accounts: %w", err)
	}
	out := make([]store.JiraServiceAccount, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entJiraSAToStore(r))
	}
	return out, nil
}

// UpdateJiraServiceAccount updates admin-owned configuration fields of an
// existing ASA using optimistic concurrency on expectedUpdated. Status,
// display_name, granted_scopes, and account_id are intentionally not written
// here so config edits cannot bypass UpdateJiraServiceAccountStatus's monotonic
// checked_at guard.
func (s *JiraServiceAccountStore) UpdateJiraServiceAccount(
	ctx context.Context,
	sa *store.JiraServiceAccount,
	expectedUpdated time.Time,
) error {
	if sa == nil {
		return fmt.Errorf("%w: jira service account is required", store.ErrInvalidInput)
	}
	if expectedUpdated.IsZero() {
		return fmt.Errorf("%w: expectedUpdated is required", store.ErrInvalidInput)
	}
	uid, err := uuid.Parse(sa.ID)
	if err != nil {
		return store.ErrNotFound
	}
	name := strings.TrimSpace(sa.Name)
	clientID := strings.TrimSpace(sa.ClientID)
	if name == "" || clientID == "" {
		return fmt.Errorf("%w: name and client_id are required", store.ErrInvalidInput)
	}

	expected := expectedUpdated.UTC().Truncate(time.Microsecond)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !now.After(expected) {
		now = expected.Add(time.Microsecond)
	}

	mcpKeySetAt := normalizeOptionalTime(sa.MCPKeySetAt)
	mcpReadKeySetAt := normalizeOptionalTime(sa.MCPReadKeySetAt)

	upd := s.client.JiraServiceAccount.Update().
		Where(
			jiraserviceaccount.IDEQ(uid),
			jiraserviceaccount.UpdatedEQ(expected),
		).
		SetName(name).
		SetClientID(clientID).
		SetMcpKeyPresent(sa.MCPKeyPresent).
		SetMcpReadKeyPresent(sa.MCPReadKeyPresent).
		SetUpdated(now)

	if mcpKeySetAt != nil {
		upd.SetMcpKeySetAt(*mcpKeySetAt)
	} else {
		upd.ClearMcpKeySetAt()
	}
	if mcpReadKeySetAt != nil {
		upd.SetMcpReadKeySetAt(*mcpReadKeySetAt)
	} else {
		upd.ClearMcpReadKeySetAt()
	}

	n, err := upd.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return s.classifyJiraSAConstraintError(ctx, s.client, &uid, name, sa.AccountID, err)
		}
		return fmt.Errorf("update jira service account: %w", err)
	}
	if n == 0 {
		exists, existsErr := s.client.JiraServiceAccount.Query().
			Where(jiraserviceaccount.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return fmt.Errorf("check jira service account existence: %w", existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrVersionConflict
	}

	sa.Name = name
	sa.ClientID = clientID
	sa.MCPKeySetAt = mcpKeySetAt
	sa.MCPReadKeySetAt = mcpReadKeySetAt
	sa.Updated = now
	return nil
}

// UpdateJiraServiceAccountStatus applies a status-only update guarded by a
// monotonic checked_at check.
func (s *JiraServiceAccountStore) UpdateJiraServiceAccountStatus(
	ctx context.Context,
	id string,
	update store.JiraServiceAccountStatusUpdate,
) (bool, error) {
	if update.CheckedAt.IsZero() {
		return false, fmt.Errorf("%w: checked_at is required", store.ErrInvalidInput)
	}
	uid, err := uuid.Parse(id)
	if err != nil {
		return false, store.ErrNotFound
	}

	checkedAt := update.CheckedAt.UTC().Truncate(time.Microsecond)
	nextStatus := normalizeJiraASAStatus(update.Status)
	nextStatus.CheckedAt = &checkedAt

	run := func(client *ent.Client) (bool, error) {
		q := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(uid))
		if client.Driver().Dialect() == dialect.Postgres {
			q = q.ForUpdate()
		}
		row, err := q.Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return false, store.ErrNotFound
			}
			return false, fmt.Errorf("load jira service account for status update: %w", err)
		}

		if row.Status.CheckedAt != nil {
			storedChecked := row.Status.CheckedAt.UTC().Truncate(time.Microsecond)
			if !checkedAt.After(storedChecked) {
				return false, nil
			}
		}

		effectiveStatus := nextStatus
		if update.PreserveMCPStatus {
			if row.Status.MCPOK != nil {
				v := *row.Status.MCPOK
				effectiveStatus.MCPOK = &v
			} else {
				effectiveStatus.MCPOK = nil
			}
			if row.Status.MCPReadOK != nil {
				v := *row.Status.MCPReadOK
				effectiveStatus.MCPReadOK = &v
			} else {
				effectiveStatus.MCPReadOK = nil
			}
			effectiveStatus.MCPErrorCode = row.Status.MCPErrorCode
		}
		if update.PreserveState {
			effectiveStatus.State = row.Status.State
		}

		// Preserve row.Updated so background status updates (health sweep,
		// debounced minter auth_failed) do not trigger optimistic-concurrency
		// conflicts on concurrent admin config edits.
		upd := client.JiraServiceAccount.UpdateOneID(uid).
			SetStatus(effectiveStatus).
			SetUpdated(row.Updated.UTC().Truncate(time.Microsecond))
		if update.DisplayName != nil {
			upd.SetDisplayName(*update.DisplayName)
		}
		if update.GrantedScopes != nil {
			scopes := append([]string(nil), (*update.GrantedScopes)...)
			if scopes == nil {
				scopes = []string{}
			}
			upd.SetGrantedScopes(scopes)
		}
		if _, err := upd.Save(ctx); err != nil {
			if ent.IsNotFound(err) {
				return false, store.ErrNotFound
			}
			return false, fmt.Errorf("update jira service account status: %w", err)
		}
		return true, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, markTransient(fmt.Errorf("begin jira service account status tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	applied, err := run(tx.Client())
	if err != nil {
		return false, markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return false, markTransient(fmt.Errorf("commit jira service account status tx: %w", err))
	}
	return applied, nil
}

// DeleteJiraServiceAccount deletes a pool Atlassian service account by UUID.
// Locks the ASA row (FOR UPDATE on PostgreSQL; SQLite tx serialization),
// re-checks referencing jira_project_links inside the same transaction, and
// returns ErrJiraServiceAccountInUse if any link references it (never touching
// the row) or ErrNotFound if absent.
func (s *JiraServiceAccountStore) DeleteJiraServiceAccount(ctx context.Context, id string) error {
	uid, err := uuid.Parse(id)
	if err != nil {
		return store.ErrNotFound
	}

	run := func(client *ent.Client) error {
		q := client.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(uid))
		if client.Driver().Dialect() == dialect.Postgres {
			q = q.ForUpdate()
		}
		if _, err := q.Only(ctx); err != nil {
			if ent.IsNotFound(err) {
				return store.ErrNotFound
			}
			return fmt.Errorf("lock jira service account for delete: %w", err)
		}

		linkCount, err := client.JiraProjectLink.Query().
			Where(jiraprojectlink.ServiceAccountIDEQ(uid)).
			Count(ctx)
		if err != nil {
			return fmt.Errorf("count referencing jira project links: %w", err)
		}
		if linkCount > 0 {
			return store.ErrJiraServiceAccountInUse
		}

		if err := client.JiraServiceAccount.DeleteOneID(uid).Exec(ctx); err != nil {
			if ent.IsNotFound(err) {
				return store.ErrNotFound
			}
			return fmt.Errorf("delete jira service account: %w", err)
		}
		return nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return markTransient(fmt.Errorf("begin delete jira service account tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	if err := run(tx.Client()); err != nil {
		return markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return markTransient(fmt.Errorf("commit delete jira service account tx: %w", err))
	}
	return nil
}
