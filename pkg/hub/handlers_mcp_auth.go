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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// mcpAuthStartGraceWindow bounds how long an unacknowledged start
// (BrokerEventSeq == 0 in starting/checking) treats broker ErrSessionLost as
// transient while StartMCPAuthAttempt is still in flight to the broker.
const mcpAuthStartGraceWindow = 15 * time.Second

func (s *Server) mcpAuthStartGrace() time.Duration {
	s.mu.RLock()
	override := s.mcpAuthStartGraceOverride
	s.mu.RUnlock()
	if override > 0 {
		return override
	}
	return mcpAuthStartGraceWindow
}

// SetMCPAuthBrokerClient overrides the broker client used by MCP client auth
// handlers (tests only). In production, the Server's brokerClient is used.
func (s *Server) SetMCPAuthBrokerClient(c mcpauth.BrokerClient) {
	s.mu.Lock()
	s.mcpAuthBrokerClient = c
	s.mu.Unlock()
}

func (s *Server) resolveMCPAuthBrokerClient() mcpauth.BrokerClient {
	s.mu.RLock()
	override := s.mcpAuthBrokerClient
	s.mu.RUnlock()
	if override != nil {
		return override
	}
	if s.dispatcher != nil {
		if httpDisp, ok := s.dispatcher.(*HTTPAgentDispatcher); ok && httpDisp.client != nil {
			if c, ok := httpDisp.client.(mcpauth.BrokerClient); ok {
				return c
			}
		}
	}
	return nil
}

// handleMCPAuthRoutes dispatches all public Hub endpoints under
// /api/v1/agents/{agent_id}/mcp-auth/... (ptone/scion#10066, design.md §3).
func (s *Server) handleMCPAuthRoutes(w http.ResponseWriter, r *http.Request, route AgentSubRoute) {
	s.requireExperiment(experiments.MCPClientAuth, func(w http.ResponseWriter, r *http.Request) {
		switch route.RouteID {
		case AgentRouteMCPAuthAttempts:
			switch r.Method {
			case http.MethodPost:
				s.handleMCPAuthCreateAttempt(w, r, route.AgentID)
			case http.MethodGet:
				s.handleMCPAuthListAttempts(w, r, route.AgentID)
			default:
				MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			}
		case AgentRouteMCPAuthAttemptItem:
			if r.Method != http.MethodGet {
				MethodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleMCPAuthGetAttempt(w, r, route.AgentID, route.Suffix.Param)
		case AgentRouteMCPAuthAttemptLink:
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleMCPAuthGetAuthorizationLink(w, r, route.AgentID, route.Suffix.Param)
		case AgentRouteMCPAuthAttemptCheck:
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleMCPAuthCheckAttempt(w, r, route.AgentID, route.Suffix.Param)
		case AgentRouteMCPAuthAttemptCancel:
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleMCPAuthCancelAttempt(w, r, route.AgentID, route.Suffix.Param)
		default:
			NotFound(w, "MCP auth endpoint")
		}
	})(w, r)
}

// mcpAuthHumanCaller verifies a current local human interactive session (no
// agent bearer tokens, no visitors, no UATs, no deleted/disabled users).
func (s *Server) mcpAuthHumanCaller(w http.ResponseWriter, r *http.Request) UserIdentity {
	ctx := r.Context()
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		writeError(w, http.StatusForbidden, ErrCodeUsersOnly, "MCP client auth is only available to human users", nil)
		return nil
	}
	user := GetUserIdentityFromContext(ctx)
	if isNilIdentity(user) {
		Unauthorized(w)
		return nil
	}
	if isVisitorIdentity(user) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "MCP client auth requires a local human user session", nil)
		return nil
	}
	if cls, _ := inboxCredentialOf(ctx); cls != inboxCredentialSession {
		writeSessionOnlyDenial(w, ErrCodeForbidden, "MCP client auth requires an interactive session", authzop.ReasonInteractiveState)
		return nil
	}
	// Re-check stored user status (deleted/disabled users lose access immediately).
	if s.store != nil {
		storedUser, err := s.store.GetUser(ctx, user.ID())
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				s.revokeActiveMCPAuthAttemptsForUser(ctx, user.ID())
				Unauthorized(w)
				return nil
			}
			writeErrorFromErr(w, err, "")
			return nil
		}
		if storedUser == nil || (storedUser.Status != "" && storedUser.Status != "active") {
			s.revokeActiveMCPAuthAttemptsForUser(ctx, user.ID())
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "user account is not active", nil)
			return nil
		}
	}
	return user
}

// rejectCrossSiteMCPAuthMutation enforces browser same-origin CSRF defense on
// POST mutations.
func rejectCrossSiteMCPAuthMutation(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.Header.Get("Origin") == "null" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "cross-site request rejected", nil)
		return true
	}
	return false
}

// authorizeMCPAuthAgent loads the target agent and enforces:
//   - agent exists and is not soft-deleted
//   - caller holds live agent.attach permission on the agent
//   - v1 creator isolation: agent.CreatedBy == caller.ID() (even other admins get nondisclosing 404)
func (s *Server) authorizeMCPAuthAgent(w http.ResponseWriter, ctx context.Context, user UserIdentity, agentID string) (*store.Agent, bool) {
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			if errors.Is(err, store.ErrNotFound) {
				s.invalidateActiveMCPAuthAttemptsForAgent(ctx, nil, agentID, "", mcpauth.ErrPlacementChanged)
			}
			NotFound(w, "Agent")
			return nil, false
		}
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		if agent != nil {
			s.invalidateActiveMCPAuthAttemptsForAgent(ctx, agent, agent.ID, "", mcpauth.ErrPlacementChanged)
		}
		NotFound(w, "Agent")
		return nil, false
	}
	// Strict v1 human-creator-only isolation (design.md §3).
	if agent.CreatedBy == "" || agent.CreatedBy != user.ID() {
		// If this caller previously owned an active attempt before creator changed,
		// terminate only this caller's active attempts without touching another owner's.
		s.invalidateActiveMCPAuthAttemptsForAgent(ctx, agent, agent.ID, user.ID(), mcpauth.ErrPermissionRevoked)
		NotFound(w, "Agent")
		return nil, false
	}
	if s.authzService != nil {
		decision := s.authzService.CheckAccess(ctx, user, agentResource(agent), ActionAttach)
		if !decision.Allowed {
			s.invalidateActiveMCPAuthAttemptsForAgent(ctx, agent, agent.ID, user.ID(), mcpauth.ErrPermissionRevoked)
			NotFound(w, "Agent")
			return nil, false
		}
	}
	return agent, true
}

type resolvedMCPServer struct {
	ServerName   string
	ServerURL    string
	ConfigSHA256 string
	CallbackPort int
}

func resolveMCPAuthServerConfig(agent *store.Agent, serverName string) (*resolvedMCPServer, *mcpauth.ErrorCode) {
	if serverName != mcpauth.ApprovedServerName {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec
	}
	if agent == nil || agent.AppliedConfig == nil || agent.AppliedConfig.InlineConfig == nil {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec
	}
	cfg, ok := agent.AppliedConfig.InlineConfig.MCPServers[serverName]
	if !ok {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec
	}
	transport, ok := mcpauth.NormalizeHTTPTransport(string(cfg.Transport))
	if !ok {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec
	}
	if _, _, scopeOK := mcpauth.NormalizeMCPAuthScope(string(cfg.Scope)); !scopeOK {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec
	}
	if strings.TrimSpace(cfg.URL) == "" {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec
	}
	// Reject static Authorization header on the approved OAuth probe server (design.md §2).
	for k := range cfg.Headers {
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			ec := mcpauth.ErrConfigurationMismatch
			return nil, &ec
		}
	}
	callbackPort := mcpauth.DefaultCallbackPort
	sha := mcpauth.ComputeConfigSHA256(mcpauth.ServerFingerprintInput{
		ServerName:   serverName,
		Transport:    transport,
		URL:          cfg.URL,
		CallbackPort: callbackPort,
	})
	return &resolvedMCPServer{
		ServerName:   serverName,
		ServerURL:    strings.TrimSpace(cfg.URL),
		ConfigSHA256: sha,
		CallbackPort: callbackPort,
	}, nil
}

func agentPlacementToken(agent *store.Agent) string {
	if agent.RunID != "" {
		return "run:" + agent.RunID
	}
	return "agent:" + agent.ID
}

func isProvisionalPlacementToken(containerID string) bool {
	return strings.HasPrefix(containerID, "run:") || strings.HasPrefix(containerID, "agent:")
}

func (s *Server) mcpAuthHubID() string {
	if s.config.HubID != "" {
		return s.config.HubID
	}
	return "local-hub"
}

func (s *Server) mcpAuthBrokerEndpoint(ctx context.Context, brokerID string) (string, error) {
	if brokerID == "" {
		return "", errors.New("agent has no runtime broker assigned")
	}
	broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		return "", err
	}
	return broker.Endpoint, nil
}

func (s *Server) buildMCPAuthBinding(agent *store.Agent, attempt *store.MCPAuthAttempt, serverURL string) mcpauth.BrokerBinding {
	containerID := attempt.ContainerID
	if isProvisionalPlacementToken(containerID) {
		containerID = ""
	}
	return mcpauth.BrokerBinding{
		HubID:                s.mcpAuthHubID(),
		ProjectID:            attempt.ProjectID,
		AgentID:              attempt.AgentID,
		AgentSlug:            agent.Slug,
		ContainerID:          containerID,
		AgentRunID:           agent.RunID,
		AgentGeneration:      agent.Generation,
		AttemptID:            attempt.ID,
		ProcessNonce:         attempt.ProcessNonce,
		ServerName:           attempt.ServerName,
		ExpectedServerURL:    serverURL,
		ExpectedCallbackPort: attempt.CallbackPort,
		ConfigSHA256:         attempt.ConfigSHA256,
		InitiatingUserID:     attempt.OwnerUserID,
	}
}

type createMCPAuthAttemptRequest struct {
	ServerName string       `json:"server_name"`
	RequestID  string       `json:"request_id"`
	Mode       mcpauth.Mode `json:"mode,omitempty"`
}

type expectedVersionRequest struct {
	ExpectedVersion int64 `json:"expected_version"`
}

func (s *Server) handleMCPAuthCreateAttempt(w http.ResponseWriter, r *http.Request, agentID string) {
	if rejectCrossSiteMCPAuthMutation(w, r) {
		return
	}
	user := s.mcpAuthHumanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeMCPAuthAgent(w, ctx, user, agentID)
	if !ok {
		return
	}

	var req createMCPAuthAttemptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}
	req.ServerName = strings.TrimSpace(req.ServerName)
	if req.ServerName == "" || len(req.ServerName) > mcpauth.MaxServerNameLen {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "server_name is required", nil)
		return
	}
	if _, err := uuid.Parse(req.RequestID); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "request_id must be a valid UUID", nil)
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = mcpauth.ModeLogin
	}
	if !mcpauth.ValidMode(mode) {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "mode must be login or check", nil)
		return
	}

	// Idempotency check BEFORE server/active-attempt validation so retries of
	// an identical request_id always return the original attempt (or 409 on param change).
	if existing, err := s.store.GetMCPAuthAttemptByRequestID(ctx, user.ID(), req.RequestID); err == nil && existing != nil {
		if existing.AgentID != agent.ID || existing.ServerName != req.ServerName || existing.Mode != mode {
			writeError(w, http.StatusConflict, ErrCodeConflict, "request_id already used with different parameters", nil)
			return
		}
		if !existing.State.IsTerminal() {
			existing = s.reconcileMCPAuthAttempt(ctx, agent, existing)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, existing.ToSanitized())
		return
	}

	// Validate runtime & server configuration.
	if agent.Runtime != "" && agent.Runtime != "docker" {
		writeError(w, http.StatusUnprocessableEntity, string(mcpauth.ErrUnsupportedRuntime), "MCP client auth requires the Docker runtime", nil)
		return
	}
	if agent.RuntimeBrokerID == "" {
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "agent has no assigned runtime broker", nil)
		return
	}
	resolvedSrv, cfgErr := resolveMCPAuthServerConfig(agent, req.ServerName)
	if cfgErr != nil {
		writeError(w, http.StatusUnprocessableEntity, string(*cfgErr), "MCP server configuration does not match approved auth-probe profile", nil)
		return
	}

	// Check for another live attempt on (agent_id, server_name) without
	// disclosing another user's attempt ID.
	activeRows, err := s.store.ListActiveMCPAuthAttempts(ctx, agent.ID, req.ServerName)
	if err != nil {
		writeErrorFromErr(w, err, "")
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
			(isProvisionalPlacementToken(a.ContainerID) && a.ContainerID != agentPlacementToken(agent)) {
			s.failSingleAttempt(ctx, a, mcpauth.ErrPlacementChanged, now)
			continue
		}
		if a.ConfigSHA256 != resolvedSrv.ConfigSHA256 {
			s.failSingleAttempt(ctx, a, mcpauth.ErrConfigurationMismatch, now)
			continue
		}
		a = s.reconcileMCPAuthAttempt(ctx, agent, a)
		if a.State.IsTerminal() {
			continue
		}
		writeError(w, http.StatusConflict, string(mcpauth.ErrBusy), "another MCP auth attempt is already active for this server", nil)
		return
	}

	initialState := mcpauth.StateStarting
	if mode == mcpauth.ModeCheck {
		initialState = mcpauth.StateChecking
	}
	attemptID := uuid.NewString()
	processNonce := uuid.NewString()
	expiresAt := now.Add(mcpauth.AttemptTTL)

	row, created, err := s.store.CreateMCPAuthAttempt(ctx, &store.MCPAuthAttempt{
		ID:              attemptID,
		ProjectID:       agent.ProjectID,
		AgentID:         agent.ID,
		OwnerUserID:     user.ID(),
		ServerName:      req.ServerName,
		Mode:            mode,
		BrokerID:        agent.RuntimeBrokerID,
		ContainerID:     agentPlacementToken(agent),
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
		writeErrorFromErr(w, err, "")
		return
	}
	if !created {
		if row.AgentID != agent.ID || row.ServerName != req.ServerName || row.Mode != mode {
			writeError(w, http.StatusConflict, ErrCodeConflict, "request_id already used with different parameters", nil)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, row.ToSanitized())
		return
	}

	// Dispatch to broker outside any DB transaction (design.md §4).
	brokerClient := s.resolveMCPAuthBrokerClient()
	if brokerClient == nil {
		s.failSingleAttempt(ctx, row, mcpauth.ErrUnsupportedRuntime, time.Now().UTC())
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "runtime broker client unavailable", nil)
		return
	}
	endpoint, err := s.mcpAuthBrokerEndpoint(ctx, row.BrokerID)
	if err != nil {
		s.failSingleAttempt(ctx, row, mcpauth.ErrSessionLost, time.Now().UTC())
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "runtime broker unavailable", nil)
		return
	}

	binding := s.buildMCPAuthBinding(agent, row, resolvedSrv.ServerURL)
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
			writeError(w, status, string(be.ErrorCode), be.Message, nil)
			return
		}
		failed := s.failSingleAttempt(ctx, row, mcpauth.ErrSessionLost, time.Now().UTC())
		s.bestEffortBrokerCancel(ctx, agent, failed)
		writeError(w, http.StatusServiceUnavailable, string(mcpauth.ErrSessionLost), "failed to start MCP auth attempt on runtime broker", nil)
		return
	}

	row = s.applyBrokerReceipt(ctx, row, receipt)
	if row != nil && row.State.IsTerminal() && (receipt == nil || !receipt.State.IsTerminal()) {
		cancelAttempt := *row
		if receipt != nil && receipt.ContainerID != "" {
			cancelAttempt.ContainerID = receipt.ContainerID
		}
		s.bestEffortBrokerCancel(ctx, agent, &cancelAttempt)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, row.ToSanitized())
}

func (s *Server) loadAuthorizedAttempt(w http.ResponseWriter, ctx context.Context, user UserIdentity, agent *store.Agent, attemptID string) (*store.MCPAuthAttempt, bool) {
	attempt, err := s.store.GetMCPAuthAttempt(ctx, attemptID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "MCP auth attempt")
			return nil, false
		}
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	// Nondisclosing 404 when attempt belongs to another agent or another user.
	if attempt == nil || attempt.AgentID != agent.ID || attempt.OwnerUserID != user.ID() {
		NotFound(w, "MCP auth attempt")
		return nil, false
	}
	return attempt, true
}

func (s *Server) handleMCPAuthListAttempts(w http.ResponseWriter, r *http.Request, agentID string) {
	user := s.mcpAuthHumanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeMCPAuthAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	serverName := strings.TrimSpace(r.URL.Query().Get("server_name"))
	if len(serverName) > mcpauth.MaxServerNameLen {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "server_name is too long", nil)
		return
	}
	rows, err := s.store.ListMCPAuthAttemptsForOwner(ctx, agent.ID, user.ID(), serverName, 20)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	attempts := make([]mcpauth.SanitizedAttempt, 0, len(rows))
	for _, a := range rows {
		if !a.State.IsTerminal() {
			a = s.reconcileMCPAuthAttempt(ctx, agent, a)
		}
		attempts = append(attempts, a.ToSanitized())
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"attempts": attempts,
	})
}

func (s *Server) handleMCPAuthGetAttempt(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	user := s.mcpAuthHumanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeMCPAuthAgent(w, ctx, user, agentID)
	if !ok {
		return
	}
	attempt, ok := s.loadAuthorizedAttempt(w, ctx, user, agent, attemptID)
	if !ok {
		return
	}
	if !attempt.State.IsTerminal() {
		attempt = s.reconcileMCPAuthAttempt(ctx, agent, attempt)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, attempt.ToSanitized())
}

func (s *Server) handleMCPAuthGetAuthorizationLink(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	if rejectCrossSiteMCPAuthMutation(w, r) {
		return
	}
	user := s.mcpAuthHumanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeMCPAuthAgent(w, ctx, user, agentID)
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
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
	}

	if !attempt.State.IsTerminal() {
		attempt = s.reconcileMCPAuthAttempt(ctx, agent, attempt)
	}
	if req.ExpectedVersion != 0 && req.ExpectedVersion != attempt.Version {
		writeError(w, http.StatusConflict, ErrCodeConflict, "attempt version conflict", nil)
		return
	}

	now := time.Now().UTC()
	if attempt.State == mcpauth.StateExpired || !attempt.ExpiresAt.After(now) {
		writeError(w, http.StatusGone, string(mcpauth.ErrExpired), "attempt has expired", nil)
		return
	}
	if attempt.State.IsTerminal() {
		if attempt.ErrorCode != nil && *attempt.ErrorCode == mcpauth.ErrSessionLost {
			writeError(w, http.StatusGone, string(mcpauth.ErrSessionLost), "attempt session lost", nil)
			return
		}
		writeError(w, http.StatusConflict, string(mcpauth.ErrBusy), "authorization link is no longer available", nil)
		return
	}
	if attempt.State != mcpauth.StateAwaitingAuthorization {
		writeError(w, http.StatusConflict, string(mcpauth.ErrBusy), "authorization link is not yet available", nil)
		return
	}

	brokerClient := s.resolveMCPAuthBrokerClient()
	if brokerClient == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "runtime broker client unavailable", nil)
		return
	}
	endpoint, err := s.mcpAuthBrokerEndpoint(ctx, attempt.BrokerID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "runtime broker unavailable", nil)
		return
	}
	resolvedSrv, cfgErr := resolveMCPAuthServerConfig(agent, attempt.ServerName)
	if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
		s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
		writeError(w, http.StatusGone, string(mcpauth.ErrConfigurationMismatch), "server configuration changed", nil)
		return
	}

	binding := s.buildMCPAuthBinding(agent, attempt, resolvedSrv.ServerURL)
	link, err := brokerClient.GetMCPAuthAuthorizationLink(ctx, attempt.BrokerID, endpoint, agent.Slug, attempt.ID, mcpauth.BrokerAuthLinkRequest{
		Binding: binding,
	})
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) {
			if be.ErrorCode == mcpauth.ErrSessionLost {
				s.failSingleAttempt(ctx, attempt, mcpauth.ErrSessionLost, now)
				writeError(w, http.StatusGone, string(mcpauth.ErrSessionLost), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrExpired {
				s.expireSingleAttempt(ctx, attempt, now)
				writeError(w, http.StatusGone, string(mcpauth.ErrExpired), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrPlacementChanged {
				s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
				writeError(w, http.StatusConflict, string(mcpauth.ErrPlacementChanged), be.Message, nil)
				return
			}
			status := be.StatusCode
			if status == 0 {
				status = http.StatusConflict
			}
			writeError(w, status, string(be.ErrorCode), be.Message, nil)
			return
		}
		writeError(w, http.StatusServiceUnavailable, string(mcpauth.ErrSessionLost), "unable to fetch authorization link from broker", nil)
		return
	}

	// Strictly private response headers (design.md §3).
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, link)
}

func (s *Server) handleMCPAuthCheckAttempt(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	if rejectCrossSiteMCPAuthMutation(w, r) {
		return
	}
	user := s.mcpAuthHumanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeMCPAuthAgent(w, ctx, user, agentID)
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
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
	}

	if !attempt.State.IsTerminal() {
		attempt = s.reconcileMCPAuthAttempt(ctx, agent, attempt)
	}
	now := time.Now().UTC()
	if attempt.State == mcpauth.StateExpired || !attempt.ExpiresAt.After(now) {
		_ = s.expireSingleAttempt(ctx, attempt, now)
		writeError(w, http.StatusGone, string(mcpauth.ErrExpired), "attempt has expired", nil)
		return
	}
	if attempt.State == mcpauth.StateChecking {
		// Duplicate check while already checking is idempotent (design.md §4 rule 5).
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusAccepted, attempt.ToSanitized())
		return
	}
	if !attempt.State.CanCheck() {
		writeError(w, http.StatusConflict, string(mcpauth.ErrBusy), "attempt is not in a checkable state", nil)
		return
	}
	if req.ExpectedVersion != 0 && req.ExpectedVersion != attempt.Version {
		writeError(w, http.StatusConflict, ErrCodeConflict, "attempt version conflict", nil)
		return
	}

	resolvedSrv, cfgErr := resolveMCPAuthServerConfig(agent, attempt.ServerName)
	if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
		s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
		writeError(w, http.StatusConflict, string(mcpauth.ErrConfigurationMismatch), "server configuration changed", nil)
		return
	}

	priorState := attempt.State
	var priorErrorCode *mcpauth.ErrorCode
	if attempt.ErrorCode != nil {
		ec := *attempt.ErrorCode
		priorErrorCode = &ec
	}

	updated, err := s.store.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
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
			writeError(w, http.StatusConflict, ErrCodeConflict, "attempt version conflict", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	brokerClient := s.resolveMCPAuthBrokerClient()
	if brokerClient == nil {
		s.rollbackMCPAuthCheck(ctx, updated, priorState, priorErrorCode)
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "runtime broker client unavailable", nil)
		return
	}
	endpoint, err := s.mcpAuthBrokerEndpoint(ctx, updated.BrokerID)
	if err != nil {
		s.rollbackMCPAuthCheck(ctx, updated, priorState, priorErrorCode)
		writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeBrokerUnavail, "runtime broker unavailable", nil)
		return
	}
	binding := s.buildMCPAuthBinding(agent, updated, resolvedSrv.ServerURL)
	receipt, err := brokerClient.CheckMCPAuthAttempt(ctx, updated.BrokerID, endpoint, agent.Slug, updated.ID, mcpauth.BrokerCheckRequest{
		Binding:  binding,
		Deadline: updated.ExpiresAt,
	})
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) {
			if be.ErrorCode == mcpauth.ErrSessionLost {
				s.failSingleAttempt(ctx, updated, mcpauth.ErrSessionLost, time.Now().UTC())
				writeError(w, http.StatusGone, string(mcpauth.ErrSessionLost), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrExpired {
				s.expireSingleAttempt(ctx, updated, time.Now().UTC())
				writeError(w, http.StatusGone, string(mcpauth.ErrExpired), be.Message, nil)
				return
			}
			if be.ErrorCode == mcpauth.ErrPlacementChanged {
				s.failSingleAttempt(ctx, updated, mcpauth.ErrPlacementChanged, time.Now().UTC())
				writeError(w, http.StatusConflict, string(mcpauth.ErrPlacementChanged), be.Message, nil)
				return
			}
			s.rollbackMCPAuthCheck(ctx, updated, priorState, priorErrorCode)
			status := be.StatusCode
			if status == 0 {
				status = http.StatusConflict
			}
			writeError(w, status, string(be.ErrorCode), be.Message, nil)
			return
		}
		// Non-terminal/transient broker error (503, timeout, network): CAS back to
		// priorState so the attempt does not wedge in checking until deadline.
		s.rollbackMCPAuthCheck(ctx, updated, priorState, priorErrorCode)
		writeError(w, http.StatusServiceUnavailable, string(mcpauth.ErrSessionLost), "failed to trigger health check on broker", nil)
		return
	}

	updated = s.applyBrokerReceipt(ctx, updated, receipt)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, updated.ToSanitized())
}

func (s *Server) handleMCPAuthCancelAttempt(w http.ResponseWriter, r *http.Request, agentID, attemptID string) {
	if rejectCrossSiteMCPAuthMutation(w, r) {
		return
	}
	user := s.mcpAuthHumanCaller(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	agent, ok := s.authorizeMCPAuthAgent(w, ctx, user, agentID)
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
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
			return
		}
	}

	// Already terminal (including ready): return current terminal state without rewriting (design.md §4 rule 3).
	if attempt.State.IsTerminal() {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, attempt.ToSanitized())
		return
	}
	if req.ExpectedVersion != 0 && req.ExpectedVersion != attempt.Version {
		writeError(w, http.StatusConflict, ErrCodeConflict, "attempt version conflict", nil)
		return
	}

	now := time.Now().UTC()
	cancelCode := mcpauth.ErrCancelled
	updated, err := s.store.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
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
			if latest, gerr := s.store.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil && latest.State.IsTerminal() {
				w.Header().Set("Cache-Control", "no-store")
				writeJSON(w, http.StatusOK, latest.ToSanitized())
				return
			}
			writeError(w, http.StatusConflict, ErrCodeConflict, "attempt version conflict", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Commit happened before process termination; now best-effort ask broker to kill process.
	s.bestEffortBrokerCancel(ctx, agent, updated)

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, updated.ToSanitized())
}

// reconcileMCPAuthAttempt checks placement/config/deadline invariants and polls
// the broker for newer sequence state, applying strict CAS updates.
func (s *Server) reconcileMCPAuthAttempt(ctx context.Context, agent *store.Agent, attempt *store.MCPAuthAttempt) *store.MCPAuthAttempt {
	if attempt == nil || attempt.State.IsTerminal() {
		return attempt
	}
	now := time.Now().UTC()

	// 1. Deadline check (sweep scheduling must never allow late readiness).
	if !attempt.ExpiresAt.After(now) {
		expired := s.expireSingleAttempt(ctx, attempt, now)
		s.bestEffortBrokerCancel(ctx, agent, expired)
		return expired
	}

	// 2. Placement & generation check.
	if agent.RuntimeBrokerID != attempt.BrokerID ||
		agent.Generation != attempt.AgentGeneration ||
		(isProvisionalPlacementToken(attempt.ContainerID) && agentPlacementToken(agent) != attempt.ContainerID) {
		failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
		s.bestEffortBrokerCancel(ctx, agent, failed)
		return failed
	}

	// 3. Configured server fingerprint check.
	resolvedSrv, cfgErr := resolveMCPAuthServerConfig(agent, attempt.ServerName)
	if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
		failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
		s.bestEffortBrokerCancel(ctx, agent, failed)
		return failed
	}

	// 4. Poll broker status.
	brokerClient := s.resolveMCPAuthBrokerClient()
	if brokerClient == nil {
		return attempt
	}
	endpoint, err := s.mcpAuthBrokerEndpoint(ctx, attempt.BrokerID)
	if err != nil {
		return attempt
	}
	binding := s.buildMCPAuthBinding(agent, attempt, resolvedSrv.ServerURL)
	receipt, err := brokerClient.GetMCPAuthAttempt(ctx, attempt.BrokerID, endpoint, agent.Slug, attempt.ID, binding)
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) {
			if be.ErrorCode == mcpauth.ErrSessionLost {
				if attempt.BrokerEventSeq == 0 &&
					(attempt.State == mcpauth.StateStarting || attempt.State == mcpauth.StateChecking) &&
					now.Sub(attempt.CreatedAt) < s.mcpAuthStartGrace() {
					return attempt
				}
				return s.failSingleAttempt(ctx, attempt, mcpauth.ErrSessionLost, now)
			}
			if be.ErrorCode == mcpauth.ErrPlacementChanged {
				return s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
			}
			if be.ErrorCode == mcpauth.ErrExpired {
				return s.expireSingleAttempt(ctx, attempt, now)
			}
		}
		return attempt
	}

	return s.applyBrokerReceipt(ctx, attempt, receipt)
}

func (s *Server) applyBrokerReceipt(ctx context.Context, attempt *store.MCPAuthAttempt, receipt *mcpauth.BrokerAttemptReceipt) *store.MCPAuthAttempt {
	if attempt == nil || receipt == nil || attempt.State.IsTerminal() {
		return attempt
	}
	if receipt.AttemptID != attempt.ID || receipt.ProcessNonce != attempt.ProcessNonce {
		return attempt
	}
	if receipt.EventSeq <= attempt.BrokerEventSeq {
		return attempt
	}
	now := time.Now().UTC()
	var newContainerID string
	if receipt.ContainerID != "" && receipt.ContainerID != attempt.ContainerID {
		if isProvisionalPlacementToken(attempt.ContainerID) {
			// Record the broker-resolved live Docker container ID on receipt.
			newContainerID = receipt.ContainerID
		} else {
			return s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
		}
	}
	// Never accept late readiness after deadline.
	if receipt.State == mcpauth.StateReady && !attempt.ExpiresAt.After(now) {
		return s.expireSingleAttempt(ctx, attempt, now)
	}
	if receipt.State != attempt.State && !mcpAuthReceiptTransitionAllowed(attempt.State, receipt.State) {
		return attempt
	}

	seq := receipt.EventSeq
	tr := store.MCPAuthAttemptTransition{
		ID:                    attempt.ID,
		ExpectedVersion:       attempt.Version,
		AllowedFrom:           []mcpauth.State{attempt.State},
		ToState:               receipt.State,
		ExpectedProcessNonce:  attempt.ProcessNonce,
		ExpectedContainerID:   attempt.ContainerID,
		ExpectedConfigSHA256:  attempt.ConfigSHA256,
		RequireSeqGreaterThan: true,
		NewBrokerEventSeq:     &seq,
		NewContainerID:        newContainerID,
		ErrorCode:             receipt.ErrorCode,
		VerifiedAt:            receipt.VerifiedAt,
		Now:                   now,
	}
	if receipt.CallbackPort > 0 && receipt.CallbackPort != attempt.CallbackPort {
		cp := receipt.CallbackPort
		tr.CallbackPort = &cp
	}
	if receipt.State == mcpauth.StateReady {
		tr.ClearError = true
		if tr.VerifiedAt == nil {
			t := now
			tr.VerifiedAt = &t
		}
	}

	updated, err := s.store.TransitionMCPAuthAttempt(ctx, tr)
	if err != nil {
		// Return canonical row on CAS conflict.
		if latest, gerr := s.store.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest
		}
		return attempt
	}
	return updated
}

func (s *Server) expireSingleAttempt(ctx context.Context, attempt *store.MCPAuthAttempt, now time.Time) *store.MCPAuthAttempt {
	ec := mcpauth.ErrExpired
	updated, err := s.store.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              attempt.ID,
		ExpectedVersion: attempt.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:         mcpauth.StateExpired,
		ErrorCode:       &ec,
		TerminalAt:      &now,
		Now:             now,
	})
	if err != nil {
		if latest, gerr := s.store.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest
		}
		return attempt
	}
	return updated
}

func (s *Server) cancelSingleAttempt(ctx context.Context, attempt *store.MCPAuthAttempt, now time.Time) (*store.MCPAuthAttempt, bool) {
	ec := mcpauth.ErrCancelled
	updated, err := s.store.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              attempt.ID,
		ExpectedVersion: attempt.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:         mcpauth.StateCancelled,
		ErrorCode:       &ec,
		TerminalAt:      &now,
		Now:             now,
	})
	if err != nil {
		if latest, gerr := s.store.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest, false
		}
		return attempt, false
	}
	return updated, true
}

func (s *Server) failSingleAttempt(ctx context.Context, attempt *store.MCPAuthAttempt, code mcpauth.ErrorCode, now time.Time) *store.MCPAuthAttempt {
	updated, err := s.store.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              attempt.ID,
		ExpectedVersion: attempt.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:         mcpauth.StateFailed,
		ErrorCode:       &code,
		TerminalAt:      &now,
		Now:             now,
	})
	if err != nil {
		if latest, gerr := s.store.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest
		}
		return attempt
	}
	return updated
}

func (s *Server) rollbackMCPAuthCheck(ctx context.Context, attempt *store.MCPAuthAttempt, priorState mcpauth.State, priorErrorCode *mcpauth.ErrorCode) {
	if attempt == nil {
		return
	}
	tr := store.MCPAuthAttemptTransition{
		ID:                   attempt.ID,
		ExpectedVersion:      attempt.Version,
		AllowedFrom:          []mcpauth.State{mcpauth.StateChecking},
		ToState:              priorState,
		ExpectedOwnerUserID:  attempt.OwnerUserID,
		ExpectedProcessNonce: attempt.ProcessNonce,
		ExpectedContainerID:  attempt.ContainerID,
		ExpectedConfigSHA256: attempt.ConfigSHA256,
		ErrorCode:            priorErrorCode,
		Now:                  time.Now().UTC(),
	}
	if priorErrorCode == nil {
		tr.ClearError = true
	}
	_, _ = s.store.TransitionMCPAuthAttempt(ctx, tr)
}

func (s *Server) bestEffortBrokerCancel(ctx context.Context, agent *store.Agent, attempt *store.MCPAuthAttempt) {
	if attempt == nil {
		return
	}
	brokerClient := s.resolveMCPAuthBrokerClient()
	if brokerClient == nil {
		return
	}
	endpoint, err := s.mcpAuthBrokerEndpoint(ctx, attempt.BrokerID)
	if err != nil {
		return
	}
	slug := ""
	runID := ""
	if agent != nil {
		slug = agent.Slug
		runID = agent.RunID
	} else if ag, aerr := s.store.GetAgent(ctx, attempt.AgentID); aerr == nil && ag != nil {
		slug = ag.Slug
		runID = ag.RunID
	}
	if slug == "" {
		return
	}
	containerID := attempt.ContainerID
	if isProvisionalPlacementToken(containerID) {
		containerID = ""
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = brokerClient.CancelMCPAuthAttempt(cancelCtx, attempt.BrokerID, endpoint, slug, attempt.ID, mcpauth.BrokerCancelRequest{
		Binding: mcpauth.BrokerBinding{
			HubID:            s.mcpAuthHubID(),
			ProjectID:        attempt.ProjectID,
			AgentID:          attempt.AgentID,
			AgentSlug:        slug,
			ContainerID:      containerID,
			AgentRunID:       runID,
			AgentGeneration:  attempt.AgentGeneration,
			AttemptID:        attempt.ID,
			ProcessNonce:     attempt.ProcessNonce,
			ServerName:       attempt.ServerName,
			ConfigSHA256:     attempt.ConfigSHA256,
			InitiatingUserID: attempt.OwnerUserID,
		},
	})
}

// mcpAuthReceiptTransitionAllowed permits standard state transitions plus
// post-authorization recovery transitions (e.g. Hub rolled back checking ->
// authorized after a lost TriggerCheck response while the broker completed the
// health check and reached ready or verification_failed). Login-only states
// (starting, awaiting_authorization) can never jump directly to ready.
func mcpAuthReceiptTransitionAllowed(from, to mcpauth.State) bool {
	if mcpauth.ValidTransition(from, to) {
		return true
	}
	if from == mcpauth.StateAuthorized || from == mcpauth.StateVerificationFailed {
		return to == mcpauth.StateReady || to == mcpauth.StateVerificationFailed
	}
	return false
}

func (s *Server) invalidateActiveMCPAuthAttemptsForAgent(ctx context.Context, agent *store.Agent, agentID, ownerUserID string, reason mcpauth.ErrorCode) {
	if s.store == nil || agentID == "" {
		return
	}
	activeRows, err := s.store.ListActiveMCPAuthAttempts(ctx, agentID, "")
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, a := range activeRows {
		if ownerUserID != "" && a.OwnerUserID != ownerUserID {
			continue
		}
		failed := s.failSingleAttempt(ctx, a, reason, now)
		s.bestEffortBrokerCancel(ctx, agent, failed)
	}
}

func (s *Server) revokeActiveMCPAuthAttemptsForUser(ctx context.Context, userID string) {
	if s.store == nil || userID == "" {
		return
	}
	activeRows, err := s.store.ListActiveMCPAuthAttempts(ctx, "", "")
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, a := range activeRows {
		if a.OwnerUserID != userID {
			continue
		}
		failed := s.failSingleAttempt(ctx, a, mcpauth.ErrPermissionRevoked, now)
		s.bestEffortBrokerCancel(ctx, nil, failed)
	}
}

func (s *Server) sweepInvalidatedMCPAuthAttempts(ctx context.Context) {
	if s.store == nil {
		return
	}
	activeRows, err := s.store.ListActiveMCPAuthAttempts(ctx, "", "")
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("MCP auth active sweep list failed", "error", err)
		}
		return
	}
	now := time.Now().UTC()
	for _, attempt := range activeRows {
		if attempt.State.IsTerminal() {
			continue
		}
		agent, aerr := s.store.GetAgent(ctx, attempt.AgentID)
		if aerr != nil {
			if errors.Is(aerr, store.ErrNotFound) {
				failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
				s.bestEffortBrokerCancel(ctx, nil, failed)
			}
			continue
		}
		if agent == nil || !agent.DeletedAt.IsZero() {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
		// Placement / generation check.
		if agent.RuntimeBrokerID != attempt.BrokerID ||
			agent.Generation != attempt.AgentGeneration ||
			(isProvisionalPlacementToken(attempt.ContainerID) && agentPlacementToken(agent) != attempt.ContainerID) {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
		// Server config fingerprint check.
		resolvedSrv, cfgErr := resolveMCPAuthServerConfig(agent, attempt.ServerName)
		if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
		// Creator ownership & live user status check.
		if agent.CreatedBy == "" || agent.CreatedBy != attempt.OwnerUserID {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPermissionRevoked, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
		storedUser, uerr := s.store.GetUser(ctx, attempt.OwnerUserID)
		if uerr != nil {
			if errors.Is(uerr, store.ErrNotFound) {
				failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPermissionRevoked, now)
				s.bestEffortBrokerCancel(ctx, agent, failed)
			}
			continue
		}
		if storedUser == nil || (storedUser.Status != "" && storedUser.Status != "active") {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPermissionRevoked, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
		// Live attach permission check.
		if s.authzService != nil {
			ownerIdent := NewAuthenticatedUser(storedUser.ID, storedUser.Email, storedUser.DisplayName, storedUser.Role, string(ClientTypeWeb))
			if decision := s.authzService.CheckAccess(ctx, ownerIdent, agentResource(agent), ActionAttach); !decision.Allowed {
				failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPermissionRevoked, now)
				s.bestEffortBrokerCancel(ctx, agent, failed)
				continue
			}
		}
	}
}

// runMCPAuthSweepLoop runs the 5s expiry sweeper and 24h terminal row purger
// (design.md §4 rules 4 & 8).
func (s *Server) runMCPAuthSweepLoop(ctx context.Context) {
	expiryTicker := time.NewTicker(mcpauth.ExpirySweepInterval)
	defer expiryTicker.Stop()

	purgeTicker := time.NewTicker(15 * time.Minute)
	defer purgeTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-expiryTicker.C:
			s.expireMCPAuthAttemptsOnce(ctx)
		case <-purgeTicker.C:
			cutoff := time.Now().UTC().Add(-mcpauth.DBTerminalRetention)
			if _, err := s.store.PurgeTerminalMCPAuthAttempts(ctx, cutoff, 200); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("MCP auth terminal purge failed", "error", err)
			}
		}
	}
}

func (s *Server) expireMCPAuthAttemptsOnce(ctx context.Context) {
	if s.store == nil {
		return
	}
	if !s.experimentEnabled(experiments.MCPClientAuth) {
		activeRows, err := s.store.ListActiveMCPAuthAttempts(ctx, "", "")
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				slog.Warn("MCP auth disable sweep list failed", "error", err)
			}
			return
		}
		now := time.Now().UTC()
		for _, attempt := range activeRows {
			if attempt.State.IsTerminal() {
				continue
			}
			if cancelled, ok := s.cancelSingleAttempt(ctx, attempt, now); ok {
				s.bestEffortBrokerCancel(ctx, nil, cancelled)
			}
		}
		return
	}
	now := time.Now().UTC()
	expired, err := s.store.ExpireMCPAuthAttempts(ctx, now, 100)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("MCP auth expiry sweep failed", "error", err)
		}
		return
	}
	for _, attempt := range expired {
		s.bestEffortBrokerCancel(ctx, nil, attempt)
	}
	s.sweepInvalidatedMCPAuthAttempts(ctx)
}
