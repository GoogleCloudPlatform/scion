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
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DefaultStartGraceWindow bounds how long an unacknowledged start
// (BrokerEventSeq == 0 in starting/checking) treats broker ErrSessionLost as
// transient while StartMCPAuthAttempt is still in flight to the broker.
const DefaultStartGraceWindow = 15 * time.Second

func (s *Service) startGrace() time.Duration {
	if override := s.deps.StartGraceOverride(); override > 0 {
		return override
	}
	return DefaultStartGraceWindow
}

// ResolvedServer holds the validated MCP server configuration and fingerprint
// for an eligible OAuth MCP server.
type ResolvedServer struct {
	ServerName   string
	ServerURL    string
	ConfigSHA256 string
	CallbackPort int
}

type effectiveServer struct {
	cfg    api.MCPServerConfig
	source mcpauth.ServerSource
}

type serverEligibility struct {
	eligible     bool
	reason       *mcpauth.IneligibleReason
	transport    string
	trimmedURL   string
	callbackPort int
	configSHA256 string
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func isHTTPTransport(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case mcpauth.CanonicalHubTransport, mcpauth.NativeClaudeHTTPTransport, string(api.MCPTransportSSE):
		return true
	default:
		return false
	}
}

// sanitizeServerDisplayURL strips userinfo, query parameters, and fragments
// from an HTTP MCP server URL before exposing it in discovery responses.
func sanitizeServerDisplayURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

func evaluateServerEligibility(name string, cfg api.MCPServerConfig) serverEligibility {
	if cfg.Disabled {
		return serverEligibility{}
	}
	if !mcpauth.ValidateServerName(name) {
		r := mcpauth.IneligibleInvalidName
		return serverEligibility{reason: &r}
	}
	transport, ok := mcpauth.NormalizeHTTPTransport(string(cfg.Transport))
	if !ok {
		r := mcpauth.IneligibleUnsupportedTransport
		return serverEligibility{reason: &r}
	}
	if _, _, scopeOK := mcpauth.NormalizeMCPAuthScope(string(cfg.Scope)); !scopeOK {
		r := mcpauth.IneligibleUnsupportedScope
		return serverEligibility{reason: &r}
	}
	trimmedURL := strings.TrimSpace(cfg.URL)
	if trimmedURL == "" {
		r := mcpauth.IneligibleMissingURL
		return serverEligibility{reason: &r}
	}
	u, err := url.Parse(trimmedURL)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil {
		r := mcpauth.IneligibleInvalidURL
		return serverEligibility{reason: &r}
	}
	switch u.Scheme {
	case "https":
		// Allowed for any non-empty host.
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			r := mcpauth.IneligibleInvalidURL
			return serverEligibility{reason: &r}
		}
	default:
		r := mcpauth.IneligibleInvalidURL
		return serverEligibility{reason: &r}
	}
	// Reject static Authorization header on OAuth MCP servers.
	for k := range cfg.Headers {
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			r := mcpauth.IneligibleStaticAuthorizationHeader
			return serverEligibility{reason: &r}
		}
	}
	// Ephemeral/dynamic callback port (0); broker populates the live port on
	// awaiting_authorization.
	callbackPort := 0
	sha := mcpauth.ComputeConfigSHA256(mcpauth.ServerFingerprintInput{
		ServerName:   name,
		Transport:    transport,
		URL:          trimmedURL,
		CallbackPort: callbackPort,
	})
	return serverEligibility{
		eligible:     true,
		transport:    transport,
		trimmedURL:   trimmedURL,
		callbackPort: callbackPort,
		configSHA256: sha,
	}
}

// effectiveMCPServers merges template-defined and inline MCP servers for agent,
// with inline entries overriding same-named template entries (matching broker
// provisioning), and filters out entries marked Disabled.
func (s *Service) effectiveMCPServers(ctx context.Context, agent *store.Agent) map[string]effectiveServer {
	out := make(map[string]effectiveServer)
	if agent == nil || agent.AppliedConfig == nil {
		return out
	}
	if agent.AppliedConfig.TemplateID != "" && s.deps != nil {
		for name, cfg := range s.deps.TemplateMCPServers(ctx, agent.AppliedConfig.TemplateID) {
			out[name] = effectiveServer{
				cfg:    cfg,
				source: mcpauth.ServerSourceTemplate,
			}
		}
	}
	if agent.AppliedConfig.InlineConfig != nil {
		for name, cfg := range agent.AppliedConfig.InlineConfig.MCPServers {
			out[name] = effectiveServer{
				cfg:    cfg,
				source: mcpauth.ServerSourceInline,
			}
		}
	}
	for name, entry := range out {
		if entry.cfg.Disabled {
			delete(out, name)
		}
	}
	return out
}

// ResolveServerConfig validates that agent's effective MCP configuration
// (template merged with inline overrides, excluding disabled entries) contains
// serverName with an eligible streamable-HTTP transport, supported scope, valid
// URL, and no static Authorization header.
func (s *Service) ResolveServerConfig(ctx context.Context, agent *store.Agent, serverName string) (*ResolvedServer, *mcpauth.ErrorCode) {
	resolved, ec, _ := s.resolveServerConfigWithReason(ctx, agent, serverName)
	return resolved, ec
}

func (s *Service) resolveServerConfigWithReason(ctx context.Context, agent *store.Agent, serverName string) (*ResolvedServer, *mcpauth.ErrorCode, *mcpauth.IneligibleReason) {
	if !mcpauth.ValidateServerName(serverName) {
		ec := mcpauth.ErrConfigurationMismatch
		r := mcpauth.IneligibleInvalidName
		return nil, &ec, &r
	}
	servers := s.effectiveMCPServers(ctx, agent)
	entry, ok := servers[serverName]
	if !ok {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec, nil
	}
	elig := evaluateServerEligibility(serverName, entry.cfg)
	if !elig.eligible {
		ec := mcpauth.ErrConfigurationMismatch
		return nil, &ec, elig.reason
	}
	return &ResolvedServer{
		ServerName:   serverName,
		ServerURL:    elig.trimmedURL,
		ConfigSHA256: elig.configSHA256,
		CallbackPort: elig.callbackPort,
	}, nil, nil
}

// AgentPlacementToken returns the provisional placement token recorded in
// attempt.ContainerID until the broker returns the live Docker container ID.
func AgentPlacementToken(agent *store.Agent) string {
	if agent.RunID != "" {
		return "run:" + agent.RunID
	}
	return "agent:" + agent.ID
}

// IsProvisionalPlacementToken reports whether containerID is a provisional
// Hub-synthesized placement token rather than a live container ID.
func IsProvisionalPlacementToken(containerID string) bool {
	return strings.HasPrefix(containerID, "run:") || strings.HasPrefix(containerID, "agent:")
}

func (s *Service) hubID() string {
	if id := s.deps.HubID(); id != "" {
		return id
	}
	return "local-hub"
}

func (s *Service) brokerEndpoint(ctx context.Context, brokerID string) (string, error) {
	if brokerID == "" {
		return "", errors.New("agent has no runtime broker assigned")
	}
	broker, err := s.deps.Store().GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		return "", err
	}
	return broker.Endpoint, nil
}

// BuildBinding constructs the broker binding payload for an attempt, blanking
// provisional placement tokens so the broker resolves the live container ID.
func (s *Service) BuildBinding(agent *store.Agent, attempt *store.MCPAuthAttempt, serverURL string) mcpauth.BrokerBinding {
	containerID := attempt.ContainerID
	if IsProvisionalPlacementToken(containerID) {
		containerID = ""
	}
	return mcpauth.BrokerBinding{
		HubID:                s.hubID(),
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

// reconcileAttempt checks placement/config/deadline invariants and polls the
// broker for newer sequence state, applying strict CAS updates.
func (s *Service) reconcileAttempt(ctx context.Context, agent *store.Agent, attempt *store.MCPAuthAttempt) *store.MCPAuthAttempt {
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
		(IsProvisionalPlacementToken(attempt.ContainerID) && AgentPlacementToken(agent) != attempt.ContainerID) {
		failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
		s.bestEffortBrokerCancel(ctx, agent, failed)
		return failed
	}

	// 3. Configured server fingerprint check.
	resolvedSrv, cfgErr := s.ResolveServerConfig(ctx, agent, attempt.ServerName)
	if cfgErr != nil || resolvedSrv.ConfigSHA256 != attempt.ConfigSHA256 {
		failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrConfigurationMismatch, now)
		s.bestEffortBrokerCancel(ctx, agent, failed)
		return failed
	}

	// 4. Poll broker status.
	brokerClient := s.deps.BrokerClient()
	if brokerClient == nil {
		return attempt
	}
	endpoint, err := s.brokerEndpoint(ctx, attempt.BrokerID)
	if err != nil {
		return attempt
	}
	binding := s.BuildBinding(agent, attempt, resolvedSrv.ServerURL)
	receipt, err := brokerClient.GetMCPAuthAttempt(ctx, attempt.BrokerID, endpoint, agent.Slug, attempt.ID, binding)
	if err != nil {
		var be *mcpauth.BrokerError
		if errors.As(err, &be) {
			if be.ErrorCode == mcpauth.ErrSessionLost {
				if attempt.BrokerEventSeq == 0 &&
					(attempt.State == mcpauth.StateStarting || attempt.State == mcpauth.StateChecking) &&
					now.Sub(attempt.CreatedAt) < s.startGrace() {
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

	return s.ApplyBrokerReceipt(ctx, attempt, receipt)
}

// ApplyBrokerReceipt applies a broker receipt to an attempt via strict CAS.
func (s *Service) ApplyBrokerReceipt(ctx context.Context, attempt *store.MCPAuthAttempt, receipt *mcpauth.BrokerAttemptReceipt) *store.MCPAuthAttempt {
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
		if IsProvisionalPlacementToken(attempt.ContainerID) {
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
	if receipt.State != attempt.State && !receiptTransitionAllowed(attempt.State, receipt.State) {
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
	if receipt.CallbackPort >= 1 && receipt.CallbackPort <= 65535 && receipt.CallbackPort != attempt.CallbackPort {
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

	st := s.deps.Store()
	updated, err := st.TransitionMCPAuthAttempt(ctx, tr)
	if err != nil {
		// Return canonical row on CAS conflict.
		if latest, gerr := st.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest
		}
		return attempt
	}
	return updated
}

func (s *Service) expireSingleAttempt(ctx context.Context, attempt *store.MCPAuthAttempt, now time.Time) *store.MCPAuthAttempt {
	st := s.deps.Store()
	ec := mcpauth.ErrExpired
	updated, err := st.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              attempt.ID,
		ExpectedVersion: attempt.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:         mcpauth.StateExpired,
		ErrorCode:       &ec,
		TerminalAt:      &now,
		Now:             now,
	})
	if err != nil {
		if latest, gerr := st.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest
		}
		return attempt
	}
	return updated
}

// CancelSingleAttempt transitions an active attempt to cancelled via CAS.
func (s *Service) CancelSingleAttempt(ctx context.Context, attempt *store.MCPAuthAttempt, now time.Time) (*store.MCPAuthAttempt, bool) {
	st := s.deps.Store()
	ec := mcpauth.ErrCancelled
	updated, err := st.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              attempt.ID,
		ExpectedVersion: attempt.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:         mcpauth.StateCancelled,
		ErrorCode:       &ec,
		TerminalAt:      &now,
		Now:             now,
	})
	if err != nil {
		if latest, gerr := st.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest, false
		}
		return attempt, false
	}
	return updated, true
}

func (s *Service) failSingleAttempt(ctx context.Context, attempt *store.MCPAuthAttempt, code mcpauth.ErrorCode, now time.Time) *store.MCPAuthAttempt {
	st := s.deps.Store()
	updated, err := st.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              attempt.ID,
		ExpectedVersion: attempt.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking, mcpauth.StateVerificationFailed},
		ToState:         mcpauth.StateFailed,
		ErrorCode:       &code,
		TerminalAt:      &now,
		Now:             now,
	})
	if err != nil {
		if latest, gerr := st.GetMCPAuthAttempt(ctx, attempt.ID); gerr == nil && latest != nil {
			return latest
		}
		return attempt
	}
	return updated
}

func (s *Service) rollbackCheck(ctx context.Context, attempt *store.MCPAuthAttempt, priorState mcpauth.State, priorErrorCode *mcpauth.ErrorCode) {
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
	_, _ = s.deps.Store().TransitionMCPAuthAttempt(ctx, tr)
}

func (s *Service) bestEffortBrokerCancel(ctx context.Context, agent *store.Agent, attempt *store.MCPAuthAttempt) {
	if attempt == nil {
		return
	}
	brokerClient := s.deps.BrokerClient()
	if brokerClient == nil {
		return
	}
	endpoint, err := s.brokerEndpoint(ctx, attempt.BrokerID)
	if err != nil {
		return
	}
	slug := ""
	runID := ""
	if agent != nil {
		slug = agent.Slug
		runID = agent.RunID
	} else if ag, aerr := s.deps.Store().GetAgent(ctx, attempt.AgentID); aerr == nil && ag != nil {
		slug = ag.Slug
		runID = ag.RunID
	}
	if slug == "" {
		return
	}
	containerID := attempt.ContainerID
	if IsProvisionalPlacementToken(containerID) {
		containerID = ""
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = brokerClient.CancelMCPAuthAttempt(cancelCtx, attempt.BrokerID, endpoint, slug, attempt.ID, mcpauth.BrokerCancelRequest{
		Binding: mcpauth.BrokerBinding{
			HubID:            s.hubID(),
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

// receiptTransitionAllowed permits standard state transitions plus
// post-authorization recovery transitions (e.g. Hub rolled back checking ->
// authorized after a lost TriggerCheck response while the broker completed the
// health check and reached ready or verification_failed). Login-only states
// (starting, awaiting_authorization) can never jump directly to ready.
func receiptTransitionAllowed(from, to mcpauth.State) bool {
	if mcpauth.ValidTransition(from, to) {
		return true
	}
	if from == mcpauth.StateAuthorized || from == mcpauth.StateVerificationFailed {
		return to == mcpauth.StateReady || to == mcpauth.StateVerificationFailed
	}
	return false
}

func (s *Service) invalidateActiveAttemptsForAgent(ctx context.Context, agent *store.Agent, agentID, ownerUserID string, reason mcpauth.ErrorCode) {
	st := s.deps.Store()
	if st == nil || agentID == "" {
		return
	}
	activeRows, err := st.ListActiveMCPAuthAttempts(ctx, agentID, "")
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

func (s *Service) revokeActiveAttemptsForUser(ctx context.Context, userID string) {
	st := s.deps.Store()
	if st == nil || userID == "" {
		return
	}
	activeRows, err := st.ListActiveMCPAuthAttempts(ctx, "", "")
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
