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
	"strings"
	"time"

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
// for an approved auth-probe server.
type ResolvedServer struct {
	ServerName   string
	ServerURL    string
	ConfigSHA256 string
	CallbackPort int
}

// ResolveServerConfig validates that agent's applied configuration contains
// the approved auth-probe MCP server with an eligible HTTP transport, scope,
// non-empty URL, and no static Authorization header.
func ResolveServerConfig(agent *store.Agent, serverName string) (*ResolvedServer, *mcpauth.ErrorCode) {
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
	return &ResolvedServer{
		ServerName:   serverName,
		ServerURL:    strings.TrimSpace(cfg.URL),
		ConfigSHA256: sha,
		CallbackPort: callbackPort,
	}, nil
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
	resolvedSrv, cfgErr := ResolveServerConfig(agent, attempt.ServerName)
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
