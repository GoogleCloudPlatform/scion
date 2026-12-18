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

package mcpclientauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const errCodeUsersOnly = "users_only"

type createAttemptRequest struct {
	ServerName string       `json:"server_name"`
	RequestID  string       `json:"request_id"`
	Mode       mcpauth.Mode `json:"mode,omitempty"`
}

type expectedVersionRequest struct {
	ExpectedVersion int64 `json:"expected_version"`
}

// HandleRoute dispatches all public Hub endpoints under
// /api/v1/agents/{agent_id}/mcp-auth/... after the Hub has verified the
// experiment gate and resolved the canonical route.
func (s *Service) HandleRoute(w http.ResponseWriter, r *http.Request, route Route) {
	switch route.Endpoint {
	case EndpointServers:
		if r.Method != http.MethodGet {
			apierr.MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleListServers(w, r, route.AgentID)
	case EndpointAttempts:
		switch r.Method {
		case http.MethodPost:
			s.handleCreateAttempt(w, r, route.AgentID)
		case http.MethodGet:
			s.handleListAttempts(w, r, route.AgentID)
		default:
			apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
		}
	case EndpointAttemptItem:
		if r.Method != http.MethodGet {
			apierr.MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleGetAttempt(w, r, route.AgentID, route.AttemptID)
	case EndpointAttemptLink:
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleGetAuthorizationLink(w, r, route.AgentID, route.AttemptID)
	case EndpointAttemptCheck:
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleCheckAttempt(w, r, route.AgentID, route.AttemptID)
	case EndpointAttemptCancel:
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleCancelAttempt(w, r, route.AgentID, route.AttemptID)
	default:
		apierr.NotFound(w, "MCP auth endpoint")
	}
}

// humanCaller verifies a current local human interactive session (no agent
// bearer tokens, no visitors, no UATs, no deleted/disabled users).
func (s *Service) humanCaller(w http.ResponseWriter, r *http.Request) principal.UserIdentity {
	ctx := r.Context()
	caller := s.deps.Caller(ctx)
	if caller.IsAgent {
		apierr.WriteError(w, http.StatusForbidden, errCodeUsersOnly, "MCP client auth is only available to human users", nil)
		return nil
	}
	if caller.User == nil {
		apierr.Unauthorized(w)
		return nil
	}
	if caller.IsVisitor {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "MCP client auth requires a local human user session", nil)
		return nil
	}
	if !caller.IsInteractiveSession {
		s.deps.WriteSessionOnlyDenial(w, apierr.ErrCodeForbidden, "MCP client auth requires an interactive session", authzop.ReasonInteractiveState)
		return nil
	}
	// Re-check stored user status (deleted/disabled users lose access immediately).
	if st := s.deps.Store(); st != nil {
		storedUser, err := st.GetUser(ctx, caller.User.ID())
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				s.revokeActiveAttemptsForUser(ctx, caller.User.ID())
				apierr.Unauthorized(w)
				return nil
			}
			apierr.WriteErrorFromErr(w, err, "")
			return nil
		}
		if storedUser == nil || (storedUser.Status != "" && storedUser.Status != "active") {
			s.revokeActiveAttemptsForUser(ctx, caller.User.ID())
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "user account is not active", nil)
			return nil
		}
	}
	return caller.User
}

// rejectCrossSiteMutation enforces browser same-origin CSRF defense on POST
// mutations.
func rejectCrossSiteMutation(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.Header.Get("Origin") == "null" {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "cross-site request rejected", nil)
		return true
	}
	return false
}

// authorizeAgent loads the target agent and enforces:
//   - agent exists and is not soft-deleted
//   - caller holds live agent.attach permission on the agent
//   - v1 creator isolation: agent.CreatedBy == caller.ID() (even other admins get nondisclosing 404)
func (s *Service) authorizeAgent(w http.ResponseWriter, ctx context.Context, user principal.UserIdentity, agentID string) (*store.Agent, bool) {
	agent, err := s.deps.Store().GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			if errors.Is(err, store.ErrNotFound) {
				s.invalidateActiveAttemptsForAgent(ctx, nil, agentID, "", mcpauth.ErrPlacementChanged)
			}
			apierr.NotFound(w, "Agent")
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		if agent != nil {
			s.invalidateActiveAttemptsForAgent(ctx, agent, agent.ID, "", mcpauth.ErrPlacementChanged)
		}
		apierr.NotFound(w, "Agent")
		return nil, false
	}
	// Strict v1 human-creator-only isolation (design.md §3).
	if agent.CreatedBy == "" || agent.CreatedBy != user.ID() {
		// If this caller previously owned an active attempt before creator changed,
		// terminate only this caller's active attempts without touching another owner's.
		s.invalidateActiveAttemptsForAgent(ctx, agent, agent.ID, user.ID(), mcpauth.ErrPermissionRevoked)
		apierr.NotFound(w, "Agent")
		return nil, false
	}
	if !s.deps.CanAttach(ctx, user, agent) {
		s.invalidateActiveAttemptsForAgent(ctx, agent, agent.ID, user.ID(), mcpauth.ErrPermissionRevoked)
		apierr.NotFound(w, "Agent")
		return nil, false
	}
	return agent, true
}

func (s *Service) loadAuthorizedAttempt(w http.ResponseWriter, ctx context.Context, user principal.UserIdentity, agent *store.Agent, attemptID string) (*store.MCPAuthAttempt, bool) {
	attempt, err := s.deps.Store().GetMCPAuthAttempt(ctx, attemptID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			apierr.NotFound(w, "MCP auth attempt")
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}
	// Nondisclosing 404 when attempt belongs to another agent or another user.
	if attempt == nil || attempt.AgentID != agent.ID || attempt.OwnerUserID != user.ID() {
		apierr.NotFound(w, "MCP auth attempt")
		return nil, false
	}
	return attempt, true
}

func (s *Service) handleListServers(w http.ResponseWriter, r *http.Request, agentID string) {
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}

	eff := s.effectiveMCPServers(ctx, agent)
	latestByServer := make(map[string]*store.MCPAuthAttempt)
	if st := s.deps.Store(); st != nil {
		rows, err := st.ListMCPAuthAttemptsForOwner(ctx, agent.ID, user.ID(), "", 50)
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		// Rows are ordered newest-first. Prefer an active non-terminal attempt
		// if one exists for a server; otherwise keep the newest attempt.
		for _, a := range rows {
			prev, exists := latestByServer[a.ServerName]
			if !exists {
				latestByServer[a.ServerName] = a
				continue
			}
			if prev.State.IsTerminal() && !a.State.IsTerminal() {
				latestByServer[a.ServerName] = a
			}
		}
	}

	names := make([]string, 0, len(eff))
	for name := range eff {
		names = append(names, name)
	}
	sort.Strings(names)

	servers := make([]mcpauth.SanitizedServer, 0, len(names))
	for _, name := range names {
		entry := eff[name]
		elig := evaluateServerEligibility(name, entry.cfg)
		scope := strings.TrimSpace(string(entry.cfg.Scope))
		if scope == "" {
			scope = mcpauth.CanonicalHubScope
		}
		transport := strings.TrimSpace(string(entry.cfg.Transport))
		if elig.eligible && elig.transport != "" {
			transport = elig.transport
		}
		srv := mcpauth.SanitizedServer{
			Name:             name,
			Transport:        transport,
			Scope:            scope,
			Source:           entry.source,
			Eligible:         elig.eligible,
			IneligibleReason: elig.reason,
			CallbackPort:     elig.callbackPort,
		}
		if isHTTPTransport(string(entry.cfg.Transport)) {
			srv.URL = sanitizeServerDisplayURL(entry.cfg.URL)
		}
		if latest, ok := latestByServer[name]; ok && latest != nil {
			san := latest.ToSanitized()
			srv.LatestAttempt = &san
		}
		servers = append(servers, srv)
	}

	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, mcpauth.ListServersResponse{
		Servers: servers,
	})
}

func (s *Service) handleCreateAttempt(w http.ResponseWriter, r *http.Request, agentID string) {
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}

	var req createAttemptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}
	req.ServerName = strings.TrimSpace(req.ServerName)
	if req.ServerName == "" || len(req.ServerName) > mcpauth.MaxServerNameLen {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "server_name is required", nil)
		return
	}
	if _, err := uuid.Parse(req.RequestID); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "request_id must be a valid UUID", nil)
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = mcpauth.ModeLogin
	}
	if !mcpauth.ValidMode(mode) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "mode must be login or check", nil)
		return
	}

	st := s.deps.Store()

	// Idempotency check BEFORE server/active-attempt validation so retries of
	// an identical request_id always return the original attempt (or 409 on param change).
	if existing, err := st.GetMCPAuthAttemptByRequestID(ctx, user.ID(), req.RequestID); err == nil && existing != nil {
		if existing.AgentID != agent.ID || existing.ServerName != req.ServerName || existing.Mode != mode {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "request_id already used with different parameters", nil)
			return
		}
		if !existing.State.IsTerminal() {
			existing = s.reconcileAttempt(ctx, agent, existing)
		}
		w.Header().Set("Cache-Control", "no-store")
		apierr.WriteJSON(w, http.StatusCreated, existing.ToSanitized())
		return
	}

	// Validate runtime & server configuration.
	if agent.Runtime != "" && agent.Runtime != "docker" {
		apierr.WriteError(w, http.StatusUnprocessableEntity, string(mcpauth.ErrUnsupportedRuntime), "MCP client auth requires the Docker runtime", nil)
		return
	}
	if agent.RuntimeBrokerID == "" {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "agent has no assigned runtime broker", nil)
		return
	}
	resolvedSrv, cfgErr, ineligibleReason := s.resolveServerConfigWithReason(ctx, agent, req.ServerName)
	if cfgErr != nil {
		msg := "MCP server configuration is not eligible for OAuth sign-in"
		if ineligibleReason != nil {
			msg = fmt.Sprintf("%s (%s)", msg, *ineligibleReason)
		}
		apierr.WriteError(w, http.StatusUnprocessableEntity, string(*cfgErr), msg, nil)
		return
	}

	// Check for another live attempt on (agent_id, server_name) without
	// disclosing another user's attempt ID.
	activeRows, err := st.ListActiveMCPAuthAttempts(ctx, agent.ID, req.ServerName)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, a := range activeRows {
		// Opportunistically expire/invalidate stale rows before rejecting.
		if !a.ExpiresAt.After(now) {
			s.expireSingleAttempt(ctx, a, now)
			continue
		}
		if a.BrokerID != agent.RuntimeBrokerID ||
			a.AgentGeneration != agent.Generation ||
			(IsProvisionalPlacementToken(a.ContainerID) && a.ContainerID != AgentPlacementToken(agent)) {
			s.failSingleAttempt(ctx, a, mcpauth.ErrPlacementChanged, now)
			continue
		}
		if a.ConfigSHA256 != resolvedSrv.ConfigSHA256 {
			s.failSingleAttempt(ctx, a, mcpauth.ErrConfigurationMismatch, now)
			continue
		}
		a = s.reconcileAttempt(ctx, agent, a)
		if a.State.IsTerminal() {
			continue
		}
		apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrBusy), "another MCP auth attempt is already active for this server", nil)
		return
	}

	initialState := mcpauth.StateStarting
	if mode == mcpauth.ModeCheck {
		initialState = mcpauth.StateChecking
	}
	attemptID := uuid.NewString()
	processNonce := uuid.NewString()
	expiresAt := now.Add(mcpauth.AttemptTTL)

	row, created, err := st.CreateMCPAuthAttempt(ctx, &store.MCPAuthAttempt{
		ID:              attemptID,
		ProjectID:       agent.ProjectID,
		AgentID:         agent.ID,
		OwnerUserID:     user.ID(),
		ServerName:      req.ServerName,
		Mode:            mode,
		BrokerID:        agent.RuntimeBrokerID,
		ContainerID:     AgentPlacementToken(agent),
		AgentGeneration: agent.Generation,
		ConfigSHA256:    resolvedSrv.ConfigSHA256,
		RequestID:       req.RequestID,
		ProcessNonce:    processNonce,
		State:           initialState,
		CallbackPort:    resolvedSrv.CallbackPort,
		CreatedAt:       now,
		ExpiresAt:       expiresAt,
	})
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if !created {
		if row.AgentID != agent.ID || row.ServerName != req.ServerName || row.Mode != mode {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "request_id already used with different parameters", nil)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		apierr.WriteJSON(w, http.StatusCreated, row.ToSanitized())
		return
	}

	// Dispatch to broker outside any DB transaction (design.md §4).
	brokerClient := s.deps.BrokerClient()
	if brokerClient == nil {
		s.failSingleAttempt(ctx, row, mcpauth.ErrUnsupportedRuntime, time.Now().UTC())
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "runtime broker client unavailable", nil)
		return
	}
	endpoint, err := s.brokerEndpoint(ctx, row.BrokerID)
	if err != nil {
		s.failSingleAttempt(ctx, row, mcpauth.ErrSessionLost, time.Now().UTC())
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "runtime broker unavailable", nil)
		return
	}

	binding := s.BuildBinding(agent, row, resolvedSrv.ServerURL)
	startReq := mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mode,
		Deadline: row.ExpiresAt,
	}
	receipt, err := brokerClient.StartMCPAuthAttempt(ctx, row.BrokerID, endpoint, agent.Slug, startReq)
	if err != nil {
		var be *mcpauth.BrokerError
		if !errors.As(err, &be) && ctx.Err() == nil {
			// Lost/transient start response (design.md §4): retry once with the
			// exact same attempt UUID/nonce so broker idempotency recovers a live
			// session without minting a second process.
			receipt, err = brokerClient.StartMCPAuthAttempt(ctx, row.BrokerID, endpoint, agent.Slug, startReq)
		}
	}
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) && mcpauth.ValidErrorCode(be.ErrorCode) {
			s.failSingleAttempt(ctx, row, be.ErrorCode, time.Now().UTC())
			status := be.StatusCode
			if status == 0 {
				status = http.StatusConflict
			}
			apierr.WriteError(w, status, string(be.ErrorCode), be.Message, nil)
			return
		}
		failed := s.failSingleAttempt(ctx, row, mcpauth.ErrSessionLost, time.Now().UTC())
		s.bestEffortBrokerCancel(ctx, agent, failed)
		apierr.WriteError(w, http.StatusServiceUnavailable, string(mcpauth.ErrSessionLost), "failed to start MCP auth attempt on runtime broker", nil)
		return
	}

	row = s.ApplyBrokerReceipt(ctx, row, receipt)
	if row != nil && row.State.IsTerminal() && (receipt == nil || !receipt.State.IsTerminal()) {
		cancelAttempt := *row
		if receipt != nil && receipt.ContainerID != "" {
			cancelAttempt.ContainerID = receipt.ContainerID
		}
		s.bestEffortBrokerCancel(ctx, agent, &cancelAttempt)
	}
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusCreated, row.ToSanitized())
}

func (s *Service) handleListAttempts(w http.ResponseWriter, r *http.Request, agentID string) {
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	serverName := strings.TrimSpace(r.URL.Query().Get("server_name"))
	if len(serverName) > mcpauth.MaxServerNameLen {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "server_name is too long", nil)
		return
	}
	rows, err := s.deps.Store().ListMCPAuthAttemptsForOwner(ctx, agent.ID, user.ID(), serverName, 20)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	attempts := make([]mcpauth.SanitizedAttempt, 0, len(rows))
	for _, a := range rows {
		if !a.State.IsTerminal() {
			a = s.reconcileAttempt(ctx, agent, a)
		}
		attempts = append(attempts, a.ToSanitized())
	}
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, map[string]any{
		"attempts": attempts,
	})
}

func (s *Service) handleGetAttempt(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	attempt, ok := s.loadAuthorizedAttempt(w, ctx, user, agent, attemptID)
	if !ok {
		return
	}
	if !attempt.State.IsTerminal() {
		attempt = s.reconcileAttempt(ctx, agent, attempt)
	}
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, attempt.ToSanitized())
}

func (s *Service) handleGetAuthorizationLink(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	attempt, ok := s.loadAuthorizedAttempt(w, ctx, user, agent, attemptID)
	if !ok {
		return
	}

	var req expectedVersionRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil && !errors.Is(err, http.ErrBodyNotAllowed) && err.Error() != "EOF" {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
	}

	if !attempt.State.IsTerminal() {
		attempt = s.reconcileAttempt(ctx, agent, attempt)
	}
	if req.ExpectedVersion != 0 && req.ExpectedVersion != attempt.Version {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "attempt version conflict", nil)
		return
	}

	now := time.Now().UTC()
	if attempt.State == mcpauth.StateExpired || !attempt.ExpiresAt.After(now) {
		apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrExpired), "attempt has expired", nil)
		return
	}
	if attempt.State.IsTerminal() {
		if attempt.ErrorCode != nil && *attempt.ErrorCode == mcpauth.ErrSessionLost {
			apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrSessionLost), "attempt session lost", nil)
			return
		}
		apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrBusy), "authorization link is no longer available", nil)
		return
	}
	if attempt.State != mcpauth.StateAwaitingAuthorization {
		apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrBusy), "authorization link is not yet available", nil)
		return
	}

	brokerClient := s.deps.BrokerClient()
	if brokerClient == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "runtime broker client unavailable", nil)
		return
	}
	endpoint, err := s.brokerEndpoint(ctx, attempt.BrokerID)
	if err != nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "runtime broker unavailable", nil)
		return
	}
	resolvedSrv, cfgErr := s.ResolveServerConfig(ctx, agent, attempt.ServerName)
	if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
		s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
		apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrConfigurationMismatch), "server configuration changed", nil)
		return
	}

	binding := s.BuildBinding(agent, attempt, resolvedSrv.ServerURL)
	link, err := brokerClient.GetMCPAuthAuthorizationLink(ctx, attempt.BrokerID, endpoint, agent.Slug, attempt.ID, mcpauth.BrokerAuthLinkRequest{
		Binding: binding,
	})
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) {
			if be.ErrorCode == mcpauth.ErrSessionLost {
				s.failSingleAttempt(ctx, attempt, mcpauth.ErrSessionLost, now)
				apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrSessionLost), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrExpired {
				s.expireSingleAttempt(ctx, attempt, now)
				apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrExpired), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrPlacementChanged {
				s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
				apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrPlacementChanged), be.Message, nil)
				return
			}
			status := be.StatusCode
			if status == 0 {
				status = http.StatusConflict
			}
			apierr.WriteError(w, status, string(be.ErrorCode), be.Message, nil)
			return
		}
		apierr.WriteError(w, http.StatusServiceUnavailable, string(mcpauth.ErrSessionLost), "unable to fetch authorization link from broker", nil)
		return
	}

	// Strictly private response headers (design.md §3).
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	apierr.WriteJSON(w, http.StatusOK, link)
}

func (s *Service) handleCheckAttempt(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	attempt, ok := s.loadAuthorizedAttempt(w, ctx, user, agent, attemptID)
	if !ok {
		return
	}

	var req expectedVersionRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil && err.Error() != "EOF" {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
	}

	if !attempt.State.IsTerminal() {
		attempt = s.reconcileAttempt(ctx, agent, attempt)
	}
	now := time.Now().UTC()
	if attempt.State == mcpauth.StateExpired || !attempt.ExpiresAt.After(now) {
		_ = s.expireSingleAttempt(ctx, attempt, now)
		apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrExpired), "attempt has expired", nil)
		return
	}
	if attempt.State == mcpauth.StateChecking {
		// Duplicate check while already checking is idempotent (design.md §4 rule 5).
		w.Header().Set("Cache-Control", "no-store")
		apierr.WriteJSON(w, http.StatusAccepted, attempt.ToSanitized())
		return
	}
	if !attempt.State.CanCheck() {
		apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrBusy), "attempt is not in a checkable state", nil)
		return
	}
	if req.ExpectedVersion != 0 && req.ExpectedVersion != attempt.Version {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "attempt version conflict", nil)
		return
	}

	resolvedSrv, cfgErr := s.ResolveServerConfig(ctx, agent, attempt.ServerName)
	if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
		s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
		apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrConfigurationMismatch), "server configuration changed", nil)
		return
	}

	priorState := attempt.State
	var priorErrorCode *mcpauth.ErrorCode
	if attempt.ErrorCode != nil {
		ec := *attempt.ErrorCode
		priorErrorCode = &ec
	}

	updated, err := s.deps.Store().TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                   attempt.ID,
		ExpectedVersion:      attempt.Version,
		AllowedFrom:          []mcpauth.State{mcpauth.StateAuthorized, mcpauth.StateVerificationFailed},
		ToState:              mcpauth.StateChecking,
		ExpectedOwnerUserID:  user.ID(),
		ExpectedProcessNonce: attempt.ProcessNonce,
		ExpectedContainerID:  attempt.ContainerID,
		ExpectedConfigSHA256: attempt.ConfigSHA256,
		ClearError:           true,
		Now:                  now,
	})
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "attempt version conflict", nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	brokerClient := s.deps.BrokerClient()
	if brokerClient == nil {
		s.rollbackCheck(ctx, updated, priorState, priorErrorCode)
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "runtime broker client unavailable", nil)
		return
	}
	endpoint, err := s.brokerEndpoint(ctx, updated.BrokerID)
	if err != nil {
		s.rollbackCheck(ctx, updated, priorState, priorErrorCode)
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeRuntimeBrokerUnavail, "runtime broker unavailable", nil)
		return
	}
	binding := s.BuildBinding(agent, updated, resolvedSrv.ServerURL)
	receipt, err := brokerClient.CheckMCPAuthAttempt(ctx, updated.BrokerID, endpoint, agent.Slug, updated.ID, mcpauth.BrokerCheckRequest{
		Binding:  binding,
		Deadline: updated.ExpiresAt,
	})
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) {
			if be.ErrorCode == mcpauth.ErrSessionLost {
				s.failSingleAttempt(ctx, updated, mcpauth.ErrSessionLost, time.Now().UTC())
				apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrSessionLost), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrExpired {
				s.expireSingleAttempt(ctx, updated, time.Now().UTC())
				apierr.WriteError(w, http.StatusGone, string(mcpauth.ErrExpired), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrPlacementChanged {
				s.failSingleAttempt(ctx, updated, mcpauth.ErrPlacementChanged, time.Now().UTC())
				apierr.WriteError(w, http.StatusConflict, string(mcpauth.ErrPlacementChanged), be.Message, nil)
				return
			}
			s.rollbackCheck(ctx, updated, priorState, priorErrorCode)
			status := be.StatusCode
			if status == 0 {
				status = http.StatusConflict
			}
			apierr.WriteError(w, status, string(be.ErrorCode), be.Message, nil)
			return
		}
		// Non-terminal/transient broker error (503, timeout, network): CAS back to
		// priorState so the attempt does not wedge in checking until deadline.
		s.rollbackCheck(ctx, updated, priorState, priorErrorCode)
		apierr.WriteError(w, http.StatusServiceUnavailable, string(mcpauth.ErrSessionLost), "failed to trigger health check on broker", nil)
		return
	}

	updated = s.ApplyBrokerReceipt(ctx, updated, receipt)
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusAccepted, updated.ToSanitized())
}

func (s *Service) handleCancelAttempt(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user := s.humanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	attempt, ok := s.loadAuthorizedAttempt(w, ctx, user, agent, attemptID)
	if !ok {
		return
	}

	var req expectedVersionRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*1024)).Decode(&req); err != nil && err.Error() != "EOF" {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
	}

	// Already terminal (including ready): return current terminal state without rewriting (design.md §4 rule 3).
	if attempt.State.IsTerminal() {
		w.Header().Set("Cache-Control", "no-store")
		apierr.WriteJSON(w, http.StatusOK, attempt.ToSanitized())
		return
	}
	if req.ExpectedVersion != 0 && req.ExpectedVersion != attempt.Version {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "attempt version conflict", nil)
		return
	}

	st := s.deps.Store()
	now := time.Now().UTC()
	cancelCode := mcpauth.ErrCancelled
	updated, err := st.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                  attempt.ID,
		ExpectedVersion:     attempt.Version,
		AllowedFrom:         []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:             mcpauth.StateCancelled,
		ExpectedOwnerUserID: user.ID(),
		ErrorCode:           &cancelCode,
		TerminalAt:          &now,
		Now:                 now,
	})
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			// Return canonical row if another writer just terminalized it (e.g., ready won the race).
			if latest, gerr := st.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil && latest.State.IsTerminal() {
				w.Header().Set("Cache-Control", "no-store")
				apierr.WriteJSON(w, http.StatusOK, latest.ToSanitized())
				return
			}
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "attempt version conflict", nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	// Commit happened before process termination; now best-effort ask broker to kill process.
	s.bestEffortBrokerCancel(ctx, agent, updated)

	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, updated.ToSanitized())
}
