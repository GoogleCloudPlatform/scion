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
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpauthattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var _ store.MCPAuthAttemptStore = (*MCPAuthAttemptStore)(nil)

// MCPAuthAttemptStore implements store.MCPAuthAttemptStore using Ent ORM
// with strict compare-and-swap (CAS) mutations.
type MCPAuthAttemptStore struct {
	client *ent.Client
}

// NewMCPAuthAttemptStore creates a new Ent-backed MCPAuthAttemptStore.
func NewMCPAuthAttemptStore(client *ent.Client) *MCPAuthAttemptStore {
	return &MCPAuthAttemptStore{client: client}
}

var (
	nonTerminalMCPAuthStates = []mcpauthattempt.State{
		mcpauthattempt.StateStarting,
		mcpauthattempt.StateAwaitingAuthorization,
		mcpauthattempt.StateAuthorized,
		mcpauthattempt.StateChecking,
		mcpauthattempt.StateVerificationFailed,
	}
	terminalMCPAuthStates = []mcpauthattempt.State{
		mcpauthattempt.StateReady,
		mcpauthattempt.StateCancelled,
		mcpauthattempt.StateExpired,
		mcpauthattempt.StateFailed,
	}
)

func entMCPAuthAttemptToStore(r *ent.MCPAuthAttempt) *store.MCPAuthAttempt {
	if r == nil {
		return nil
	}
	out := &store.MCPAuthAttempt{
		ID:              r.ID.String(),
		ProjectID:       r.ProjectID.String(),
		AgentID:         r.AgentID.String(),
		OwnerUserID:     r.OwnerUserID.String(),
		ServerName:      r.ServerName,
		Mode:            mcpauth.Mode(r.Mode),
		BrokerID:        r.BrokerID,
		ContainerID:     r.ContainerID,
		AgentGeneration: r.AgentGeneration,
		ConfigSHA256:    r.ConfigSha256,
		RequestID:       r.RequestID.String(),
		ProcessNonce:    r.ProcessNonce.String(),
		State:           mcpauth.State(r.State),
		Version:         r.Version,
		BrokerEventSeq:  r.BrokerEventSeq,
		CallbackPort:    r.CallbackPort,
		CreatedAt:       r.CreatedAt.UTC(),
		UpdatedAt:       r.UpdatedAt.UTC(),
		ExpiresAt:       r.ExpiresAt.UTC(),
	}
	if r.TerminalAt != nil {
		t := r.TerminalAt.UTC()
		out.TerminalAt = &t
	}
	if r.VerifiedAt != nil {
		t := r.VerifiedAt.UTC()
		out.VerifiedAt = &t
	}
	if r.ErrorCode != nil {
		ec := mcpauth.ErrorCode(*r.ErrorCode)
		out.ErrorCode = &ec
	}
	return out
}

// CreateMCPAuthAttempt inserts a new attempt in state starting (login) or
// checking (check). On a unique (owner_user_id, request_id) collision it
// returns (existingRow, false, nil).
func (s *MCPAuthAttemptStore) CreateMCPAuthAttempt(ctx context.Context, attempt *store.MCPAuthAttempt) (*store.MCPAuthAttempt, bool, error) {
	if attempt == nil {
		return nil, false, fmt.Errorf("%w: attempt is required", store.ErrInvalidInput)
	}
	mode := attempt.Mode
	if mode == "" {
		mode = mcpauth.ModeLogin
	}
	if !mcpauth.ValidMode(mode) {
		return nil, false, fmt.Errorf("%w: invalid mode %q", store.ErrInvalidInput, mode)
	}
	wantInitialState := mcpauth.StateStarting
	if mode == mcpauth.ModeCheck {
		wantInitialState = mcpauth.StateChecking
	}
	if attempt.State != "" && attempt.State != wantInitialState {
		return nil, false, fmt.Errorf("%w: initial state for mode %q must be %q", store.ErrInvalidInput, mode, wantInitialState)
	}

	var id uuid.UUID
	if attempt.ID != "" {
		parsed, err := parseUUID(attempt.ID)
		if err != nil {
			return nil, false, err
		}
		id = parsed
	} else {
		id = uuid.New()
	}

	projectID, err := parseUUID(attempt.ProjectID)
	if err != nil {
		return nil, false, err
	}
	agentID, err := parseUUID(attempt.AgentID)
	if err != nil {
		return nil, false, err
	}
	ownerID, err := parseUUID(attempt.OwnerUserID)
	if err != nil {
		return nil, false, err
	}
	requestID, err := parseUUID(attempt.RequestID)
	if err != nil {
		return nil, false, err
	}
	var processNonce uuid.UUID
	if attempt.ProcessNonce != "" {
		parsed, perr := parseUUID(attempt.ProcessNonce)
		if perr != nil {
			return nil, false, perr
		}
		processNonce = parsed
	} else {
		processNonce = uuid.New()
	}

	serverName := strings.TrimSpace(attempt.ServerName)
	if serverName == "" || len(serverName) > mcpauth.MaxServerNameLen {
		return nil, false, fmt.Errorf("%w: invalid server_name", store.ErrInvalidInput)
	}
	if strings.TrimSpace(attempt.BrokerID) == "" || strings.TrimSpace(attempt.ContainerID) == "" || strings.TrimSpace(attempt.ConfigSHA256) == "" {
		return nil, false, fmt.Errorf("%w: broker_id, container_id, and config_sha256 are required", store.ErrInvalidInput)
	}

	now := attempt.CreatedAt.UTC().Truncate(time.Microsecond)
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}
	expiresAt := attempt.ExpiresAt.UTC().Truncate(time.Microsecond)
	if expiresAt.IsZero() {
		expiresAt = now.Add(mcpauth.AttemptTTL)
	}
	if expiresAt.After(now.Add(mcpauth.AttemptTTL)) {
		expiresAt = now.Add(mcpauth.AttemptTTL)
	}

	row, err := s.client.MCPAuthAttempt.Create().
		SetID(id).
		SetProjectID(projectID).
		SetAgentID(agentID).
		SetOwnerUserID(ownerID).
		SetServerName(serverName).
		SetMode(mcpauthattempt.Mode(mode)).
		SetBrokerID(attempt.BrokerID).
		SetContainerID(attempt.ContainerID).
		SetAgentGeneration(attempt.AgentGeneration).
		SetConfigSha256(attempt.ConfigSHA256).
		SetRequestID(requestID).
		SetProcessNonce(processNonce).
		SetState(mcpauthattempt.State(wantInitialState)).
		SetVersion(1).
		SetBrokerEventSeq(0).
		SetCallbackPort(attempt.CallbackPort).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		SetExpiresAt(expiresAt).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			existing, gerr := s.GetMCPAuthAttemptByRequestID(ctx, ownerID.String(), requestID.String())
			if gerr == nil {
				return existing, false, nil
			}
		}
		return nil, false, mapError(err)
	}
	return entMCPAuthAttemptToStore(row), true, nil
}

// GetMCPAuthAttempt returns the attempt by ID, or store.ErrNotFound.
func (s *MCPAuthAttemptStore) GetMCPAuthAttempt(ctx context.Context, id string) (*store.MCPAuthAttempt, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	row, err := s.client.MCPAuthAttempt.Query().
		Where(mcpauthattempt.IDEQ(uid)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entMCPAuthAttemptToStore(row), nil
}

// GetMCPAuthAttemptByRequestID returns the attempt for (ownerUserID, requestID), or store.ErrNotFound.
func (s *MCPAuthAttemptStore) GetMCPAuthAttemptByRequestID(ctx context.Context, ownerUserID, requestID string) (*store.MCPAuthAttempt, error) {
	oid, err := parseGetID(ownerUserID)
	if err != nil {
		return nil, err
	}
	rid, err := parseGetID(requestID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.MCPAuthAttempt.Query().
		Where(
			mcpauthattempt.OwnerUserIDEQ(oid),
			mcpauthattempt.RequestIDEQ(rid),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entMCPAuthAttemptToStore(row), nil
}

// ListActiveMCPAuthAttempts returns nonterminal attempts for agentID (and optional serverName), newest first.
// When agentID is empty, returns up to 200 active attempts across all agents for background sweeps.
func (s *MCPAuthAttemptStore) ListActiveMCPAuthAttempts(ctx context.Context, agentID, serverName string) ([]*store.MCPAuthAttempt, error) {
	preds := []predicate.MCPAuthAttempt{
		mcpauthattempt.StateIn(nonTerminalMCPAuthStates...),
	}
	if agentID != "" {
		aid, err := parseGetID(agentID)
		if err != nil {
			if err == store.ErrNotFound {
				return nil, nil
			}
			return nil, err
		}
		preds = append(preds, mcpauthattempt.AgentIDEQ(aid))
	}
	if serverName != "" {
		preds = append(preds, mcpauthattempt.ServerNameEQ(serverName))
	}
	q := s.client.MCPAuthAttempt.Query().
		Where(preds...).
		Order(ent.Desc(mcpauthattempt.FieldCreatedAt))
	if agentID == "" {
		q = q.Limit(200)
	}
	rows, err := q.All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.MCPAuthAttempt, 0, len(rows))
	for _, r := range rows {
		out = append(out, entMCPAuthAttemptToStore(r))
	}
	return out, nil
}

// ListMCPAuthAttemptsForOwner returns up to limit attempts (active and terminal)
// owned by ownerUserID for agentID (and optional serverName), newest first.
func (s *MCPAuthAttemptStore) ListMCPAuthAttemptsForOwner(ctx context.Context, agentID, ownerUserID, serverName string, limit int) ([]*store.MCPAuthAttempt, error) {
	aid, err := parseGetID(agentID)
	if err != nil {
		if err == store.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	oid, err := parseGetID(ownerUserID)
	if err != nil {
		if err == store.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	preds := []predicate.MCPAuthAttempt{
		mcpauthattempt.AgentIDEQ(aid),
		mcpauthattempt.OwnerUserIDEQ(oid),
	}
	if serverName != "" {
		preds = append(preds, mcpauthattempt.ServerNameEQ(serverName))
	}
	rows, err := s.client.MCPAuthAttempt.Query().
		Where(preds...).
		Order(ent.Desc(mcpauthattempt.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.MCPAuthAttempt, 0, len(rows))
	for _, r := range rows {
		out = append(out, entMCPAuthAttemptToStore(r))
	}
	return out, nil
}

// TransitionMCPAuthAttempt executes a strict CAS update:
// UPDATE mcp_auth_attempts SET ..., version = version + 1
// WHERE id = ? AND version = ? AND state IN (...) [AND preconditions...]
func (s *MCPAuthAttemptStore) TransitionMCPAuthAttempt(ctx context.Context, in store.MCPAuthAttemptTransition) (*store.MCPAuthAttempt, error) {
	uid, err := parseGetID(in.ID)
	if err != nil {
		return nil, err
	}
	if in.ExpectedVersion <= 0 {
		return nil, fmt.Errorf("%w: expected_version must be positive", store.ErrInvalidInput)
	}
	if len(in.AllowedFrom) == 0 {
		return nil, fmt.Errorf("%w: allowed_from states are required", store.ErrInvalidInput)
	}
	if in.ToState == "" {
		return nil, fmt.Errorf("%w: to_state is required", store.ErrInvalidInput)
	}
	if in.RequireSeqGreaterThan && in.NewBrokerEventSeq == nil {
		return nil, fmt.Errorf("%w: new_broker_event_seq is required when require_seq_greater_than is set", store.ErrInvalidInput)
	}
	if in.ErrorCode != nil && !mcpauth.ValidErrorCode(*in.ErrorCode) {
		return nil, fmt.Errorf("%w: invalid error_code %q", store.ErrInvalidInput, *in.ErrorCode)
	}

	allowedStates := make([]mcpauthattempt.State, 0, len(in.AllowedFrom))
	for _, st := range in.AllowedFrom {
		allowedStates = append(allowedStates, mcpauthattempt.State(st))
	}

	preds := []predicate.MCPAuthAttempt{
		mcpauthattempt.IDEQ(uid),
		mcpauthattempt.VersionEQ(in.ExpectedVersion),
		mcpauthattempt.StateIn(allowedStates...),
	}
	if in.ExpectedOwnerUserID != "" {
		oid, perr := parseUUID(in.ExpectedOwnerUserID)
		if perr != nil {
			return nil, perr
		}
		preds = append(preds, mcpauthattempt.OwnerUserIDEQ(oid))
	}
	if in.ExpectedProcessNonce != "" {
		nid, perr := parseUUID(in.ExpectedProcessNonce)
		if perr != nil {
			return nil, perr
		}
		preds = append(preds, mcpauthattempt.ProcessNonceEQ(nid))
	}
	if in.ExpectedContainerID != "" {
		preds = append(preds, mcpauthattempt.ContainerIDEQ(in.ExpectedContainerID))
	}
	if in.ExpectedConfigSHA256 != "" {
		preds = append(preds, mcpauthattempt.ConfigSha256EQ(in.ExpectedConfigSHA256))
	}
	if in.RequireSeqGreaterThan {
		preds = append(preds, mcpauthattempt.BrokerEventSeqLT(*in.NewBrokerEventSeq))
	}

	now := in.Now.UTC().Truncate(time.Microsecond)
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}

	upd := s.client.MCPAuthAttempt.Update().
		Where(preds...).
		SetState(mcpauthattempt.State(in.ToState)).
		AddVersion(1).
		SetUpdatedAt(now)

	if in.NewBrokerEventSeq != nil {
		upd = upd.SetBrokerEventSeq(*in.NewBrokerEventSeq)
	}
	if in.NewContainerID != "" {
		upd = upd.SetContainerID(in.NewContainerID)
	}
	if in.CallbackPort != nil {
		upd = upd.SetCallbackPort(*in.CallbackPort)
	}
	if in.ClearError {
		upd = upd.ClearErrorCode()
	} else if in.ErrorCode != nil {
		upd = upd.SetErrorCode(mcpauthattempt.ErrorCode(*in.ErrorCode))
	}
	if in.VerifiedAt != nil {
		t := in.VerifiedAt.UTC().Truncate(time.Microsecond)
		upd = upd.SetVerifiedAt(t)
	}
	if in.TerminalAt != nil {
		t := in.TerminalAt.UTC().Truncate(time.Microsecond)
		upd = upd.SetTerminalAt(t)
	} else if in.ToState.IsTerminal() {
		upd = upd.SetTerminalAt(now)
	}

	affected, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		exists, eerr := s.client.MCPAuthAttempt.Query().Where(mcpauthattempt.IDEQ(uid)).Exist(ctx)
		if eerr != nil {
			return nil, mapError(eerr)
		}
		if !exists {
			return nil, store.ErrNotFound
		}
		return nil, store.ErrVersionConflict
	}

	return s.GetMCPAuthAttempt(ctx, uid.String())
}

// ExpireMCPAuthAttempts CASes up to limit nonterminal rows whose
// expires_at <= now to state=expired, error_code=expired, terminal_at=now.
func (s *MCPAuthAttemptStore) ExpireMCPAuthAttempts(ctx context.Context, now time.Time, limit int) ([]*store.MCPAuthAttempt, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 100
	}

	candidates, err := s.client.MCPAuthAttempt.Query().
		Where(
			mcpauthattempt.StateIn(nonTerminalMCPAuthStates...),
			mcpauthattempt.ExpiresAtLTE(now),
		).
		Order(ent.Asc(mcpauthattempt.FieldExpiresAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	expiredCode := mcpauth.ErrExpired
	expired := make([]*store.MCPAuthAttempt, 0, len(candidates))
	for _, c := range candidates {
		updated, terr := s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
			ID:              c.ID.String(),
			ExpectedVersion: c.Version,
			AllowedFrom: []mcpauth.State{
				mcpauth.StateStarting,
				mcpauth.StateAwaitingAuthorization,
				mcpauth.StateAuthorized,
				mcpauth.StateChecking,
				mcpauth.StateVerificationFailed,
			},
			ToState:    mcpauth.StateExpired,
			ErrorCode:  &expiredCode,
			TerminalAt: &now,
			Now:        now,
		})
		if terr != nil {
			// Concurrent writer already transitioned or expired this row.
			if terr == store.ErrVersionConflict || terr == store.ErrNotFound {
				continue
			}
			return expired, terr
		}
		expired = append(expired, updated)
	}
	return expired, nil
}

// PurgeTerminalMCPAuthAttempts deletes up to limit terminal rows older than
// olderThan. Never deletes nonterminal rows.
func (s *MCPAuthAttemptStore) PurgeTerminalMCPAuthAttempts(ctx context.Context, olderThan time.Time, limit int) (int, error) {
	olderThan = olderThan.UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 200
	}

	ids, err := s.client.MCPAuthAttempt.Query().
		Where(
			mcpauthattempt.StateIn(terminalMCPAuthStates...),
			mcpauthattempt.Or(
				mcpauthattempt.TerminalAtLTE(olderThan),
				mcpauthattempt.And(
					mcpauthattempt.TerminalAtIsNil(),
					mcpauthattempt.UpdatedAtLTE(olderThan),
				),
			),
		).
		Limit(limit).
		IDs(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	n, err := s.client.MCPAuthAttempt.Delete().
		Where(
			mcpauthattempt.IDIn(ids...),
			mcpauthattempt.StateIn(terminalMCPAuthStates...),
		).
		Exec(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}
