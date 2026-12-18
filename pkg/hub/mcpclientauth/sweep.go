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
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func (s *Service) sweepInvalidatedAttempts(ctx context.Context) {
	st := s.deps.Store()
	if st == nil {
		return
	}
	activeRows, err := st.ListActiveMCPAuthAttempts(ctx, "", "")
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
		agent, aerr := st.GetAgent(ctx, attempt.AgentID)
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
			(IsProvisionalPlacementToken(attempt.ContainerID) && AgentPlacementToken(agent) != attempt.ContainerID) {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPlacementChanged, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
		// Server config fingerprint check.
		resolvedSrv, cfgErr := s.ResolveServerConfig(ctx, agent, attempt.ServerName)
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
		storedUser, uerr := st.GetUser(ctx, attempt.OwnerUserID)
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
		ownerIdent := principal.NewAuthenticatedUser(storedUser.ID, storedUser.Email, storedUser.DisplayName, storedUser.Role, "web")
		if !s.deps.CanAttach(ctx, ownerIdent, agent) {
			failed := s.failSingleAttempt(ctx, attempt, mcpauth.ErrPermissionRevoked, now)
			s.bestEffortBrokerCancel(ctx, agent, failed)
			continue
		}
	}
}

// RunSweepLoop runs the 5s expiry sweeper and 24h terminal row purger
// (design.md §4 rules 4 & 8).
func (s *Service) RunSweepLoop(ctx context.Context) {
	expiryTicker := time.NewTicker(mcpauth.ExpirySweepInterval)
	defer expiryTicker.Stop()

	purgeTicker := time.NewTicker(15 * time.Minute)
	defer purgeTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-expiryTicker.C:
			s.ExpireAttemptsOnce(ctx)
		case <-purgeTicker.C:
			st := s.deps.Store()
			if st == nil {
				continue
			}
			cutoff := time.Now().UTC().Add(-mcpauth.DBTerminalRetention)
			if _, err := st.PurgeTerminalMCPAuthAttempts(ctx, cutoff, 200); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("MCP auth terminal purge failed", "error", err)
			}
		}
	}
}

// ExpireAttemptsOnce runs a single pass of the expiry and invalidation sweeper.
func (s *Service) ExpireAttemptsOnce(ctx context.Context) {
	st := s.deps.Store()
	if st == nil {
		return
	}
	if !s.deps.ExperimentEnabled(experiments.MCPClientAuth) {
		activeRows, err := st.ListActiveMCPAuthAttempts(ctx, "", "")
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
			if cancelled, ok := s.CancelSingleAttempt(ctx, attempt, now); ok {
				s.bestEffortBrokerCancel(ctx, nil, cancelled)
			}
		}
		return
	}
	now := time.Now().UTC()
	expired, err := st.ExpireMCPAuthAttempts(ctx, now, 100)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("MCP auth expiry sweep failed", "error", err)
		}
		return
	}
	for _, attempt := range expired {
		s.bestEffortBrokerCancel(ctx, nil, attempt)
	}
	s.sweepInvalidatedAttempts(ctx)
}
