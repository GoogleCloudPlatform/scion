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
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	jiraCredentialProvider = "jira"
	scionJiraEnvPrefix     = "SCION_JIRA_"
	jiraMCPServerName      = "scion-jira"

	envScionJiraEnabled     = "SCION_JIRA_ENABLED"
	envScionJiraSiteURL     = "SCION_JIRA_SITE_URL"
	envScionJiraCloudID     = "SCION_JIRA_CLOUD_ID"
	envScionJiraProjectKeys = "SCION_JIRA_PROJECT_KEYS"
	envScionJiraAccessLevel = "SCION_JIRA_ACCESS_LEVEL"
	envScionJiraAPIBase     = "SCION_JIRA_API_BASE"
	envScionJiraAccessToken = "SCION_JIRA_ACCESS_TOKEN"
	envScionJiraTokenExpiry = "SCION_JIRA_TOKEN_EXPIRY"
	envScionJiraMCPToken    = "SCION_JIRA_MCP_TOKEN"
)

func init() {
	RegisterCredentialInjector(jiraCredentialInjector{})
}

// JiraCredentialProvider supplies live Jira integration state, authoritative
// site configuration, token minting, and secret-free failure auditing to
// deliverJira during agent dispatch.
type JiraCredentialProvider interface {
	IsJiraIntegrationEnabled() bool
	AuthoritativeJiraSiteConfig(ctx context.Context) JiraServerConfig
	MintJiraTokenForASA(ctx context.Context, asaID, accessLevel string) (jiraapp.MintedToken, error)
	loadJiraASAMCPKey(ctx context.Context, asaID, field string) (string, error)
	AuditJiraDeliveryFailure(ctx context.Context, projectID, agentID, asaID, accessLevel, errorCode, operation string)
}

// SetJiraCredentialProvider configures the Jira credential provider used by
// deliverJira during agent dispatch.
func (d *HTTPAgentDispatcher) SetJiraCredentialProvider(p JiraCredentialProvider) {
	d.jiraCredentials = p
}

// IsJiraIntegrationEnabled implements JiraCredentialProvider.
func (s *Server) IsJiraIntegrationEnabled() bool {
	return s.experimentEnabled(experiments.JiraIntegration)
}

// AuthoritativeJiraSiteConfig implements JiraCredentialProvider.
func (s *Server) AuthoritativeJiraSiteConfig(ctx context.Context) JiraServerConfig {
	return withJiraDefaults(s.authoritativeJiraConfig(ctx))
}

// MintJiraTokenForASA implements JiraCredentialProvider.
func (s *Server) MintJiraTokenForASA(ctx context.Context, asaID, accessLevel string) (jiraapp.MintedToken, error) {
	return s.JiraMinter().MintForASA(ctx, asaID, accessLevel)
}

// AuditJiraDeliveryFailure implements JiraCredentialProvider. It emits a
// secret-free mutation audit record whenever Jira token minting fails during
// agent dispatch.
func (s *Server) AuditJiraDeliveryFailure(
	ctx context.Context,
	projectID, agentID, asaID, accessLevel, errorCode, operation string,
) {
	afterSummary, _ := json.Marshal(map[string]string{
		"project_id":   projectID,
		"agent_id":     agentID,
		"asa_id":       asaID,
		"access_level": accessLevel,
		"error_code":   errorCode,
		"operation":    operation,
	})
	rec := &store.MutationAuditRecord{
		MutationType: "jira.credential_delivery.failed",
		TargetType:   "agent",
		TargetID:     agentID,
		AfterSummary: string(afterSummary),
	}
	if auditActorFromContext(ctx).PrincipalKind == "" {
		rec.ActorPrincipalKind = "system"
		rec.ActorPrincipalID = "hub"
	}
	s.emitMutationAudit(ctx, rec)
}

// jiraCredentialInjector adapts deliverJira to the provider-keyed
// CredentialInjector registry (app-shaped-source-seams.md §3, jira-architecture.md §3.6.2).
type jiraCredentialInjector struct{}

func (jiraCredentialInjector) Provider() string {
	return jiraCredentialProvider
}

func (jiraCredentialInjector) Inject(
	ctx context.Context,
	d *HTTPAgentDispatcher,
	req *CredentialInjectionRequest,
) (source.CredentialInjectionResult, error) {
	if d == nil || req == nil {
		return source.CredentialInjectionResult{}, nil
	}
	return d.deliverJira(ctx, req)
}

// stripHubAuthoritativeJiraEnv removes all SCION_JIRA_* keys from resolvedEnv
// and envClassifications. SCION_JIRA_* names are hub-authoritative; user
// JIRA_* env and secrets are never touched.
func stripHubAuthoritativeJiraEnv(resolvedEnv map[string]string, envClassifications *map[string]api.EnvKind) {
	for k := range resolvedEnv {
		if strings.HasPrefix(k, scionJiraEnvPrefix) {
			delete(resolvedEnv, k)
		}
	}
	if envClassifications != nil && *envClassifications != nil {
		for k := range *envClassifications {
			if strings.HasPrefix(k, scionJiraEnvPrefix) {
				delete(*envClassifications, k)
			}
		}
	}
}

// deliverJira is the single auditable decision point for Jira Cloud credential
// delivery across create, provision, reprovision, start, and restart
// (jira-architecture.md §3.6.2, Phase C1).
//
// Contract:
//   - SCION_JIRA_* variables are hub-authoritative: pre-existing values are
//     stripped before evaluation so no stale or user-spoofed SCION_JIRA_*
//     survives no-op or mint-failure paths. User JIRA_* env/secrets are never
//     stripped.
//   - No-op cases: shell agents, jira_integration experiment off, site config
//     missing (empty site_url or cloud_id), project has no Jira link, link has
//     bindings and none is current/ok (cloud_id == cfg.CloudID, verified by the
//     current ASA, and error-free), or assigned ASA has state == auth_failed.
//   - Fail-open on mint error: records ASA status via jiraapp.Minter (debounced
//     auth_failed on 401/invalid_client; invalid_scope without failing the ASA),
//     emits a secret-free audit record, returns a redacted
//     *source.CredentialInjectionError, leaves zero SCION_JIRA_* keys, and lets
//     agent dispatch proceed without Jira.
//   - On success: stages and commits all SCION_JIRA_* keys atomically with
//     SCION_JIRA_ACCESS_TOKEN classified as api.EnvKindSecretInjected.
//   - When cfg.MCPEnabled is true and the ASA has the matching MCP API key
//     (mcp_read_api_key for read projects; mcp_api_key for read_write projects),
//     also sets SCION_JIRA_MCP_TOKEN (classified api.EnvKindSecretInjected) and
//     injects the reserved "scion-jira" MCP server into a deep-cloned
//     req.InlineConfig (unless the agent's InlineConfig already defines
//     "scion-jira"). Missing keys cleanly skip MCP injection; unexpected key
//     lookup errors fail open for MCP while preserving the minted OAuth token.
func (d *HTTPAgentDispatcher) deliverJira(
	ctx context.Context,
	req *CredentialInjectionRequest,
) (source.CredentialInjectionResult, error) {
	if d == nil || req == nil {
		return source.CredentialInjectionResult{}, nil
	}

	// Hub-authoritative SCION_JIRA_* keys are always cleared before evaluation
	// so no stale or user-supplied SCION_JIRA_* survives no-op or mint errors.
	stripHubAuthoritativeJiraEnv(req.ResolvedEnv, &req.EnvClassifications)

	// Execution containers (shell harness) never receive project Jira credentials.
	if isShellAgent(req.Agent) {
		return source.CredentialInjectionResult{}, nil
	}

	if d.jiraCredentials == nil || d.store == nil || req.Agent == nil || strings.TrimSpace(req.Agent.ProjectID) == "" {
		return source.CredentialInjectionResult{}, nil
	}

	if !d.jiraCredentials.IsJiraIntegrationEnabled() {
		return source.CredentialInjectionResult{}, nil
	}

	cfg := withJiraDefaults(d.jiraCredentials.AuthoritativeJiraSiteConfig(ctx))
	siteURL := strings.TrimSpace(cfg.SiteURL)
	cloudID := strings.TrimSpace(cfg.CloudID)
	if siteURL == "" || cloudID == "" {
		return source.CredentialInjectionResult{}, nil
	}

	projectID := req.Agent.ProjectID
	link, err := d.store.GetJiraProjectLink(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return source.CredentialInjectionResult{}, nil
		}
		return source.CredentialInjectionResult{}, &source.CredentialInjectionError{
			Code:   "jira_link_lookup_failed",
			Reason: "failed to load project Jira link",
			Err:    err,
		}
	}

	bindings, err := d.store.ListJiraProjectBindings(ctx, projectID)
	if err != nil {
		return source.CredentialInjectionResult{}, &source.CredentialInjectionError{
			Code:   "jira_bindings_lookup_failed",
			Reason: "failed to load project Jira bindings",
			Err:    err,
		}
	}

	okCount := 0
	okKeySet := make(map[string]struct{}, len(bindings))
	for _, b := range bindings {
		if jiraapp.DeriveBindingState(b, link.ServiceAccountID, cloudID) == jiraapp.DerivedBindingStateOK {
			okCount++
			if key := strings.TrimSpace(b.JiraProjectKey); key != "" {
				okKeySet[key] = struct{}{}
			}
		}
	}
	if len(bindings) > 0 && okCount == 0 {
		// Every binding is site-mismatched, requires re-proof, or failed proof.
		return source.CredentialInjectionResult{}, nil
	}
	okKeys := make([]string, 0, len(okKeySet))
	for k := range okKeySet {
		okKeys = append(okKeys, k)
	}
	sort.Strings(okKeys)

	asa, err := d.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return source.CredentialInjectionResult{}, nil
		}
		return source.CredentialInjectionResult{}, &source.CredentialInjectionError{
			Code:   "jira_asa_lookup_failed",
			Reason: "failed to load Atlassian service account",
			Err:    err,
		}
	}
	if asa.Status.State == store.JiraASAStateAuthFailed {
		return source.CredentialInjectionResult{}, nil
	}

	tok, mintErr := d.jiraCredentials.MintJiraTokenForASA(ctx, asa.ID, link.AccessLevel)
	if mintErr != nil {
		code := jiraapp.ErrorCodeOf(mintErr)
		if code == "" {
			code = "jira_mint_failed"
		}
		d.jiraCredentials.AuditJiraDeliveryFailure(ctx, projectID, req.Agent.ID, asa.ID, link.AccessLevel, code, req.Operation)
		return source.CredentialInjectionResult{}, &source.CredentialInjectionError{
			Code:   code,
			Reason: "failed to mint Jira access token",
			Err:    mintErr,
		}
	}
	if tok.AccessToken == "" {
		d.jiraCredentials.AuditJiraDeliveryFailure(ctx, projectID, req.Agent.ID, asa.ID, link.AccessLevel, jiraapp.ErrCodeUpstreamError, req.Operation)
		return source.CredentialInjectionResult{}, &source.CredentialInjectionError{
			Code:   jiraapp.ErrCodeUpstreamError,
			Reason: "Jira token minter returned empty access token",
		}
	}

	apiBase := strings.TrimRight(cfg.APIBaseURL, "/") + "/ex/jira/" + url.PathEscape(cloudID)

	// Stage all additions and commit atomically on success so no partial
	// SCION_JIRA_* set can ever be observed.
	stagedEnv := map[string]string{
		envScionJiraEnabled:     "true",
		envScionJiraSiteURL:     siteURL,
		envScionJiraCloudID:     cloudID,
		envScionJiraProjectKeys: strings.Join(okKeys, ","),
		envScionJiraAccessLevel: link.AccessLevel,
		envScionJiraAPIBase:     apiBase,
		envScionJiraAccessToken: tok.AccessToken,
		envScionJiraTokenExpiry: tok.ExpiresAt.UTC().Format(time.RFC3339),
	}
	stagedClasses := map[string]api.EnvKind{
		envScionJiraEnabled:     api.EnvKindPlain,
		envScionJiraSiteURL:     api.EnvKindPlain,
		envScionJiraCloudID:     api.EnvKindPlain,
		envScionJiraProjectKeys: api.EnvKindPlain,
		envScionJiraAccessLevel: api.EnvKindPlain,
		envScionJiraAPIBase:     api.EnvKindPlain,
		envScionJiraAccessToken: api.EnvKindSecretInjected,
		envScionJiraTokenExpiry: api.EnvKindPlain,
	}

	mcpTokenInjected := false
	mcpServerInjected := false
	if cfg.MCPEnabled {
		var mcpKeyField string
		switch link.AccessLevel {
		case store.JiraAccessLevelRead:
			mcpKeyField = JiraASASecretFieldMCPReadAPIKey
		case store.JiraAccessLevelReadWrite:
			mcpKeyField = JiraASASecretFieldMCPAPIKey
		}
		if mcpKeyField != "" {
			mcpKey, mcpErr := d.jiraCredentials.loadJiraASAMCPKey(ctx, asa.ID, mcpKeyField)
			switch {
			case mcpErr != nil && errors.Is(mcpErr, store.ErrNotFound):
				// Optional key absent: cleanly skip MCP injection while delivering OAuth env.
			case mcpErr != nil:
				errCode := "jira_mcp_key_lookup_failed"
				if errors.Is(mcpErr, errJiraASASecretTypeMismatch) {
					errCode = "jira_mcp_key_type_mismatch"
				}
				if d.log != nil {
					d.log.Warn(req.Operation+": failed to load Jira MCP API key; continuing without MCP injection",
						"project_id", projectID,
						"agent_id", req.Agent.ID,
						"asa_id", asa.ID,
						"access_level", link.AccessLevel,
						"error_code", errCode,
					)
				}
				d.jiraCredentials.AuditJiraDeliveryFailure(ctx, projectID, req.Agent.ID, asa.ID, link.AccessLevel, errCode, req.Operation)
			case strings.TrimSpace(mcpKey) != "":
				stagedEnv[envScionJiraMCPToken] = mcpKey
				stagedClasses[envScionJiraMCPToken] = api.EnvKindSecretInjected
				mcpTokenInjected = true

				inlineCfg := cloneInlineConfig(req.InlineConfig)
				if inlineCfg == nil {
					inlineCfg = &api.ScionConfig{}
				}
				if inlineCfg.MCPServers == nil {
					inlineCfg.MCPServers = make(map[string]api.MCPServerConfig, 1)
				}
				if _, taken := inlineCfg.MCPServers[jiraMCPServerName]; !taken {
					inlineCfg.MCPServers[jiraMCPServerName] = api.MCPServerConfig{
						Transport: api.MCPTransportStreamableHTTP,
						URL:       cfg.MCPURL,
						Headers: map[string]string{
							"Authorization": "Bearer ${" + envScionJiraMCPToken + "}",
						},
						Scope: api.MCPScopeGlobal,
					}
					mcpServerInjected = true
				}
				req.InlineConfig = inlineCfg
			}
		}
	}

	if req.ResolvedEnv != nil {
		for k, v := range stagedEnv {
			req.ResolvedEnv[k] = v
		}
		for k, kind := range stagedClasses {
			classifyEnv(&req.EnvClassifications, k, kind)
		}
	}

	if d.debug && d.log != nil {
		d.log.Debug(req.Operation+": injected Jira Cloud credentials",
			"project_id", projectID,
			"agent_id", req.Agent.ID,
			"asa_id", asa.ID,
			"access_level", link.AccessLevel,
			"expiry", stagedEnv[envScionJiraTokenExpiry],
			"mcp_token_injected", mcpTokenInjected,
			"mcp_server_injected", mcpServerInjected,
		)
	}

	return source.CredentialInjectionResult{}, nil
}
