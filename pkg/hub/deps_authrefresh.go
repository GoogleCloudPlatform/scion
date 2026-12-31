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
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"gopkg.in/yaml.v3"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authrefresh"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func buildAuthRefreshDeps(s *Server) authrefresh.Deps {
	return authrefresh.Deps{
		ExperimentEnabled: func() bool {
			return s.experimentEnabled(experiments.AuthSecretRefreshWriteback)
		},
		SecretBackend: func() secret.SecretBackend {
			return s.secretBackend
		},
		CallerAgent: func(ctx context.Context) (authrefresh.CallerAgent, bool) {
			ident := GetAgentIdentityFromContext(ctx)
			if ident == nil {
				return authrefresh.CallerAgent{}, false
			}
			return authrefresh.CallerAgent{
				ID:           ident.ID(),
				ProjectID:    ident.ProjectID(),
				OriginUserID: ident.OriginUserID(),
			}, true
		},
		AgentStandingForbidden: func(ctx context.Context, w http.ResponseWriter, agentID string) bool {
			return s.agentStandingForbidden(ctx, w, agentID)
		},
		GetAgent: func(ctx context.Context, agentID string) (*store.Agent, error) {
			return s.store.GetAgent(ctx, agentID)
		},
		IsShellAgent: isShellAgent,
		ResolveHarnessAuthMeta: func(ctx context.Context, agent *store.Agent) *api.HarnessAuthMetadata {
			return resolveAgentHarnessAuthMeta(ctx, s, agent)
		},
		AuthorizeUserSecretRefresh: func(ctx context.Context, agent *store.Agent, meta secret.SecretMeta) bool {
			ident := GetAgentIdentityFromContext(ctx)
			if ident == nil || agent == nil {
				return false
			}
			// Direct user-owned agent: require matching OwnerID and non-progeny ancestry.
			if len(agent.Ancestry) <= 1 && len(ident.Ancestry()) <= 1 {
				return agent.OwnerID != "" && agent.OwnerID == meta.ScopeID
			}
			// Progeny agent: require allow_progeny, a passing chain verdict, and secret.use authorization.
			if !meta.AllowProgeny || s.authzService == nil {
				return false
			}
			chain := s.authzService.UserSecretChainVerdict(ctx, ident, nil)
			if !chain.Decision().Allowed {
				return false
			}
			decision := s.authzService.Decide(ctx, AuthzRequest{
				Principal:  principalContextForIdentity(ident),
				Credential: credentialContextForIdentity(ident),
				Resource:   userSecretResource(meta.ID, meta.ScopeID),
				Action:     ActionUse,
				Permission: secretUsePermission,
			}.WithUserSecretChain(NewPrecomputedUserSecretChain(ident, chain)))
			return decision.Allowed
		},
		RecordAudit: func(ctx context.Context, evt authrefresh.AuditEvent) {
			afterJSON, _ := json.Marshal(map[string]any{
				"agent_id":    evt.AgentID,
				"project_id":  evt.ProjectID,
				"scope":       evt.Scope,
				"key":         evt.Key,
				"old_version": evt.OldVersion,
				"new_version": evt.NewVersion,
			})
			rec := &store.MutationAuditRecord{
				MutationType: "secret.auth_refresh",
				TargetType:   "secret",
				TargetID:     evt.Key,
				AfterSummary: string(afterJSON),
				Timestamp:    time.Now().UTC(),
			}
			auditActorFromContext(ctx).ApplyActor(rec)
			if err := s.store.CreateMutationAudit(ctx, rec); err != nil {
				slog.Warn("failed to record mutation audit for secret.auth_refresh",
					"agent_id", evt.AgentID, "project_id", evt.ProjectID, "key", evt.Key, "error", err)
			}
		},
	}
}

func resolveAgentHarnessAuthMeta(ctx context.Context, s *Server, agent *store.Agent) *api.HarnessAuthMetadata {
	if agent == nil {
		return nil
	}
	if agent.AppliedConfig != nil {
		if agent.AppliedConfig.HarnessConfigID != "" {
			if hc, err := s.store.GetHarnessConfig(ctx, agent.AppliedConfig.HarnessConfigID); err == nil && hc != nil && hc.Config != nil && hc.Config.AuthMeta != nil {
				return hc.Config.AuthMeta
			}
		}
		if agent.AppliedConfig.HarnessConfig != "" {
			if hc, err := s.resolveHarnessConfigBySlug(ctx, agent.ProjectID, agent.AppliedConfig.HarnessConfig); err == nil && hc != nil && hc.Config != nil && hc.Config.AuthMeta != nil {
				return hc.Config.AuthMeta
			}
		}
	}
	harnessType := s.effectiveAgentHarnessTypeMemo(ctx, agent, newHarnessTypeMemo())
	if harnessType == "" {
		return nil
	}
	data, err := fs.ReadFile(harnessesEmbed.FS, harnessType+"/config.yaml")
	if err != nil {
		return nil
	}
	var entry config.HarnessConfigEntry
	if err := yaml.Unmarshal(data, &entry); err != nil {
		return nil
	}
	return entry.Auth
}

// authRefreshArea returns the server's Layer 2 auth-refresh handler.
func (s *Server) authRefreshArea() *authrefresh.Handler {
	if h := s.authRefreshHandler; h != nil {
		return h
	}
	return authrefresh.NewHandler(buildAuthRefreshDeps(s))
}
