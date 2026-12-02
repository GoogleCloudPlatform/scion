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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestProvisionCredentials_SCMMultiProvider_PerProviderKeys verifies that
// resolveProvisionCredentials delivers only the requesting provider's
// convention and default keys when scm.multi_provider is enabled, never
// delivers another provider's secrets, and leaves behavior byte-identical when
// scm.multi_provider is disabled.
func TestProvisionCredentials_SCMMultiProvider_PerProviderKeys(t *testing.T) {
	seedAllProviders := func(t *testing.T, m *ldFixture) {
		t.Helper()
		p := m.agent.ProjectID
		m.secret(t, "GH_ACME__TOOLS", "gh-repo", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "GH_ACME", "gh-owner", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "GITHUB_TOKEN", "gh-default", store.SecretTypeEnvironment, store.ScopeProject, p)

		m.secret(t, "GL_GRP__SUB__PROJ", "gl-proj", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "GL_GRP__SUB", "gl-sub", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "GL_GRP", "gl-grp", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "GITLAB_TOKEN", "gl-default", store.SecretTypeEnvironment, store.ScopeProject, p)

		m.secret(t, "ADO_ORG__PROJ__REPO", "ado-repo", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "ADO_ORG__PROJ", "ado-proj", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "ADO_ORG", "ado-org", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "AZURE_DEVOPS_EXT_PAT", "ado-default", store.SecretTypeEnvironment, store.ScopeProject, p)

		m.secret(t, "BB_WS__REPO", "bb-repo", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "BB_WS", "bb-ws", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "BITBUCKET_TOKEN", "bb-default", store.SecretTypeEnvironment, store.ScopeProject, p)

		m.secret(t, "OPENAI_API_KEY", "sk-proj-unrelated", store.SecretTypeEnvironment, store.ScopeProject, p)
	}

	for _, tc := range []struct {
		name          string
		multiProvider bool
		refs          []string
		want          map[string]string
	}{
		{
			name:          "gitlab_nested_keys_only",
			multiProvider: true,
			refs:          []string{"gl://grp/sub/proj//review"},
			want: map[string]string{
				"GL_GRP__SUB__PROJ": "gl-proj",
				"GL_GRP__SUB":       "gl-sub",
				"GL_GRP":            "gl-grp",
				"GITLAB_TOKEN":      "gl-default",
			},
		},
		{
			name:          "ado_keys_only",
			multiProvider: true,
			refs:          []string{"ado://org/proj/repo/review"},
			want: map[string]string{
				"ADO_ORG__PROJ__REPO":  "ado-repo",
				"ADO_ORG__PROJ":        "ado-proj",
				"ADO_ORG":              "ado-org",
				"AZURE_DEVOPS_EXT_PAT": "ado-default",
			},
		},
		{
			name:          "bitbucket_keys_only",
			multiProvider: true,
			refs:          []string{"bb://ws/repo/review"},
			want: map[string]string{
				"BB_WS__REPO":     "bb-repo",
				"BB_WS":           "bb-ws",
				"BITBUCKET_TOKEN": "bb-default",
			},
		},
		{
			name:          "experiment_off_ignores_non_github_keeps_github",
			multiProvider: false,
			refs:          []string{"gh://acme/tools/review", "gl://grp/sub/proj//review", "ado://org/proj/repo/review", "bb://ws/repo/review"},
			want: map[string]string{
				"GH_ACME__TOOLS": "gh-repo",
				"GH_ACME":        "gh-owner",
				"GITHUB_TOKEN":   "gh-default",
			},
		},
		{
			name:          "experiment_off_non_github_only_sends_nothing",
			multiProvider: false,
			refs:          []string{"gl://grp/sub/proj//review", "ado://org/proj/repo/review", "bb://ws/repo/review"},
			want:          nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rec, _ := newProvisionCredsFixture(t, "scm-prov-"+tc.name, ldOptions{})
			seedAllProviders(t, m)
			m.d.SetSCMMultiProviderEnabledProvider(func() bool { return tc.multiProvider })
			m.d.SetSkillRefLister(provisionSkillRefs(tc.refs...))

			got := m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart")
			assert.Equal(t, tc.want, got)
			assert.Zero(t, rec.gets, "must never read secret values by name")
			assert.Zero(t, rec.resolves, "must never call Resolve")
		})
	}
}

// TestProvisionCredentials_SCMMultiProvider_DeliveryControls verifies that
// multi-provider SCM skill credentials go through the exact same
// resolveProvisionCredentials controls as GH_*:
//   - authorization denial (Decide(secret.deliver) refused) fetches and sends nothing;
//   - project-scope only (user, hub, and broker secrets are never fetched or sent);
//   - secret-type filtering matches GH_* (internal/unknown excluded before FetchValues;
//     environment, file, and on_demand allowed for broker-side ProvisionCredentials only).
func TestProvisionCredentials_SCMMultiProvider_DeliveryControls(t *testing.T) {
	t.Run("authorization_denial_fetches_and_sends_nothing", func(t *testing.T) {
		m, rec, buf := newProvisionCredsFixture(t, "scm-authz-deny", ldOptions{
			edge: withBoundedCeiling("agent.read"),
		})
		m.d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
		m.d.SetSkillRefLister(provisionSkillRefs("gl://grp/proj/review", "ado://org/proj/repo/s", "bb://ws/repo/s"))
		p := m.agent.ProjectID
		m.secret(t, "GL_GRP", "gl-secret-val", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "ADO_ORG", "ado-secret-val", store.SecretTypeEnvironment, store.ScopeProject, p)
		m.secret(t, "BB_WS", "bb-secret-val", store.SecretTypeEnvironment, store.ScopeProject, p)

		assert.Nil(t, m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart"))
		assert.Empty(t, fetchedNames(rec), "unauthorized secrets must never be fetched")
		warn := findProvisionCredsRecord(buf.records(t), "WARN", "ProvisionCredentials not authorized for delivery to the agent; not sent")
		require.NotNil(t, warn, "log: %s", buf.String())
		assert.NotContains(t, buf.String(), "gl-secret-val")
		assert.NotContains(t, buf.String(), "ado-secret-val")
		assert.NotContains(t, buf.String(), "bb-secret-val")
	})

	t.Run("project_scope_only_user_hub_broker_never_delivered", func(t *testing.T) {
		m, rec, _ := newProvisionCredsFixture(t, "scm-scope-only", ldOptions{})
		m.d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
		m.d.SetSkillRefLister(provisionSkillRefs("gl://grp/proj/review", "ado://org/proj/repo/s", "bb://ws/repo/s"))

		m.secret(t, "GITLAB_TOKEN", "user-gl", store.SecretTypeEnvironment, store.ScopeUser, m.agent.OwnerID)
		m.secret(t, "GL_GRP", "user-gl-grp", store.SecretTypeEnvironment, store.ScopeUser, m.agent.OwnerID)
		m.secret(t, "AZURE_DEVOPS_EXT_PAT", "hub-ado", store.SecretTypeEnvironment, store.ScopeHub, m.hubID)
		m.secret(t, "BITBUCKET_TOKEN", "broker-bb", store.SecretTypeEnvironment, store.ScopeRuntimeBroker, m.broker.ID)

		assert.Nil(t, m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart"))
		assert.Empty(t, fetchedNames(rec), "non-project secrets must never be fetched")
	})

	t.Run("secret_type_rules_match_github_internal_excluded", func(t *testing.T) {
		m, rec, _ := newProvisionCredsFixture(t, "scm-type-rules", ldOptions{})
		m.d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
		m.d.SetSkillRefLister(provisionSkillRefs("gl://grp/proj/review"))
		p := m.agent.ProjectID
		m.secret(t, "GL_GRP", "gl-od-val", store.SecretTypeOnDemand, store.ScopeProject, p)
		m.secret(t, "GITLAB_TOKEN", "gl-internal-val", store.SecretTypeEnvironment, store.ScopeProject, p)

		orig := m.d.secretBackend
		m.d.SetSecretBackend(&rewriteTypeListSecretBackend{
			SecretBackend: orig,
			targetName:    "GITLAB_TOKEN",
			newType:       store.SecretTypeInternal,
		})

		got := m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart")
		assert.Equal(t, map[string]string{"GL_GRP": "gl-od-val"}, got)
		assert.Equal(t, []string{"GL_GRP"}, fetchedNames(rec), "internal secret must never be fetched")
	})
}

// TestProvisionCredentials_SCMMultiProvider_TokenParamHardening exercises
// ?token=NAME delivery rules through resolveProvisionCredentials:
//   - arbitrary project secrets (e.g. OPENAI_API_KEY) are never delivered and
//     their values are never logged;
//   - provider token-shaped values and matching provider-prefixed names
//     (GL_*, ADO_*, BB_*) are delivered;
//   - cross-provider names and cross-provider token values are refused.
func TestProvisionCredentials_SCMMultiProvider_TokenParamHardening(t *testing.T) {
	glPat := "glpat-" + strings.Repeat("aB3_", 5)
	bbAccess := "ATCTT" + "3xFfGN0" + strings.Repeat("Cd45", 4) + "=0123"
	ghPat := "ghp_" + strings.Repeat("eF6_", 9)
	openAIVal := "sk-proj-SENTINEL99mustNotLeak"
	adoPat := strings.Repeat("a2b3", 13)

	for _, tc := range []struct {
		name       string
		ref        string
		secretName string
		secretVal  string
		wantSent   bool
	}{
		{"openai_refused_on_gitlab", "gl://grp/proj/review?token=OPENAI_API_KEY", "OPENAI_API_KEY", openAIVal, false},
		{"openai_refused_on_ado", "ado://org/proj/repo/review?token=OPENAI_API_KEY", "OPENAI_API_KEY", openAIVal, false},
		{"openai_refused_on_bitbucket", "bb://ws/repo/review?token=OPENAI_API_KEY", "OPENAI_API_KEY", openAIVal, false},
		{"openai_refused_on_github", "gh://acme/tools/review?token=OPENAI_API_KEY", "OPENAI_API_KEY", openAIVal, false},

		{"gitlab_shaped_custom_name_allowed", "gl://grp/proj/review?token=CUSTOM_TOKEN", "CUSTOM_TOKEN", glPat, true},
		{"gitlab_prefix_name_allowed", "gl://grp/proj/review?token=GL_TEAM_PAT", "GL_TEAM_PAT", "opaque-gitlab-pat", true},
		{"ado_prefix_name_allowed", "ado://org/proj/repo/review?token=ADO_TEAM_PAT", "ADO_TEAM_PAT", adoPat, true},
		{"ado_unprefixed_name_refused", "ado://org/proj/repo/review?token=TEAM_PAT", "TEAM_PAT", adoPat, false},
		{"bitbucket_shaped_custom_name_allowed", "bb://ws/repo/review?token=CUSTOM_BB", "CUSTOM_BB", bbAccess, true},
		{"bitbucket_prefix_name_allowed", "bb://ws/repo/review?token=BB_TEAM_PAT", "BB_TEAM_PAT", "opaque-bb-pat", true},

		// Cross-provider non-delivery
		{"cross_provider_gl_name_on_bb_refused", "bb://ws/repo/review?token=GL_TEAM_PAT", "GL_TEAM_PAT", glPat, false},
		{"cross_provider_bb_name_on_gl_refused", "gl://grp/proj/review?token=BB_TEAM_PAT", "BB_TEAM_PAT", bbAccess, false},
		{"cross_provider_gl_name_on_ado_refused", "ado://org/proj/repo/review?token=GL_TEAM_PAT", "GL_TEAM_PAT", glPat, false},
		{"cross_provider_gh_token_on_gl_refused", "gl://grp/proj/review?token=MY_TOKEN", "MY_TOKEN", ghPat, false},
		{"cross_provider_gl_token_on_gh_refused", "gh://acme/tools/review?token=MY_TOKEN", "MY_TOKEN", glPat, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, buf := newProvisionCredsFixture(t, "scm-tok-"+tc.name, ldOptions{})
			m.d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
			m.d.SetSkillRefLister(provisionSkillRefs(tc.ref))
			m.secret(t, tc.secretName, tc.secretVal, store.SecretTypeEnvironment, store.ScopeProject, m.agent.ProjectID)

			got := m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart")
			if tc.wantSent {
				assert.Equal(t, map[string]string{tc.secretName: tc.secretVal}, got)
			} else {
				assert.Nil(t, got)
				assert.NotContains(t, buf.String(), tc.secretVal, "rejected secret value must never be logged")
				assert.Contains(t, buf.String(), tc.secretName, "rejected secret name should be logged at Warn")
			}
		})
	}

	t.Run("cross_provider_convention_overlap_warns_foreign_keeps_owner", func(t *testing.T) {
		m, _, buf := newProvisionCredsFixture(t, "scm-tok-cross-overlap", ldOptions{})
		m.d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
		m.d.SetSkillRefLister(provisionSkillRefs("gl://grp/p/a", "bb://ws/r/s?token=GL_GRP"))
		m.secret(t, "GL_GRP", "opaque-gitlab-group-val", store.SecretTypeEnvironment, store.ScopeProject, m.agent.ProjectID)

		got := m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart")
		// GL_GRP stays delivered for the bare gl:// ref's own resolution,
		// while the foreign ?token=GL_GRP reference is NOT exempt and logs a warning.
		assert.Equal(t, map[string]string{"GL_GRP": "opaque-gitlab-group-val"}, got)
		warn := findProvisionCredsRecord(buf.records(t), "WARN", "ProvisionCredentials ?token= use refused for foreign provider; delivered only for its own provider's convention ref")
		require.NotNil(t, warn, "log: %s", buf.String())
		assert.Equal(t, "GL_GRP", warn["secret"])
		assert.NotContains(t, buf.String(), "opaque-gitlab-group-val")
	})
}

// TestSCMSkillProvider_OldBrokerRefusalAllDispatchOps pins
// scmSkillProviderPrecheck across all dispatch operations (Create, Provision,
// Reprovision, CreateWithGather, FinalizeEnv, Start, Restart): an old broker
// lacking the required provider in Capabilities.SCMSkillProviders is refused
// with *RuntimeTargetRefusal (code skill_scheme_unsupported_by_broker, HTTP 412)
// before any broker call is made.
func TestSCMSkillProvider_OldBrokerRefusalAllDispatchOps(t *testing.T) {
	srv, s, project, mock := setupThinkingLevelDispatch(t)
	ctx := context.Background()

	// Configure broker with no SCMSkillProviders (old broker) initially.
	broker, err := s.GetRuntimeBroker(ctx, project.DefaultRuntimeBrokerID)
	require.NoError(t, err)
	broker.Capabilities = &store.BrokerCapabilities{
		Sync:              true,
		Reprovision:       true,
		SCMSkillProviders: nil,
	}
	require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))

	d := NewHTTPAgentDispatcherWithClient(s, mock, false, slog.Default())
	d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
	d.SetSkillRefLister(provisionSkillRefs("gl://acme/tools/review"))
	srv.SetDispatcher(d)

	agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "agent-scm-precheck-ops",
		Name:            "agent-scm-precheck-ops",
		ProjectID:       project.ID,
		RuntimeBrokerID: project.DefaultRuntimeBrokerID,
		AppliedConfig:   &store.AgentAppliedConfig{},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"DispatchAgentCreate", func() error {
			_, err := d.DispatchAgentCreate(ctx, agent)
			return err
		}},
		{"DispatchAgentProvision", func() error {
			return d.DispatchAgentProvision(ctx, agent)
		}},
		{"DispatchAgentReprovision", func() error {
			return d.DispatchAgentReprovision(ctx, agent, ReprovisionOptions{})
		}},
		{"DispatchAgentCreateWithGather", func() error {
			_, err := d.DispatchAgentCreateWithGather(ctx, agent)
			return err
		}},
		{"DispatchFinalizeEnv", func() error {
			_, err := d.DispatchFinalizeEnv(ctx, agent, nil)
			return err
		}},
		{"DispatchAgentStart", func() error {
			return d.DispatchAgentStart(ctx, agent, "", false)
		}},
		{"DispatchAgentRestart", func() error {
			return d.DispatchAgentRestart(ctx, agent)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock.lastCreateReq = nil
			err := tc.call()
			require.Error(t, err)
			var refusal *RuntimeTargetRefusal
			require.ErrorAs(t, err, &refusal, "expected *RuntimeTargetRefusal, got %T: %v", err, err)
			assert.Equal(t, api.LaunchCodeSkillSchemeUnsupportedByBroker, refusal.Code)
			assert.Equal(t, http.StatusPreconditionFailed, refusal.Status)
			assert.Contains(t, refusal.Message, "the runtime broker does not support the skill provider; upgrade the broker")
			assert.Contains(t, refusal.Message, "gitlab")
			assert.Nil(t, mock.lastCreateReq, "refused %s must not call broker", tc.name)
		})
	}

	t.Run("partial_capability_refuses_missing_provider_allows_supported", func(t *testing.T) {
		broker.Capabilities.SCMSkillProviders = []string{"gitlab"}
		require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))

		// GitLab ref is now supported by this broker.
		d.SetSkillRefLister(provisionSkillRefs("gl://acme/tools/review"))
		require.NoError(t, d.scmSkillProviderPrecheck(ctx, agent))

		// Bitbucket ref is still refused.
		d.SetSkillRefLister(provisionSkillRefs("bb://ws/repo/review"))
		err := d.scmSkillProviderPrecheck(ctx, agent)
		require.Error(t, err)
		var refusal *RuntimeTargetRefusal
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, api.LaunchCodeSkillSchemeUnsupportedByBroker, refusal.Code)
		assert.Contains(t, refusal.Message, "bitbucket")
	})

	t.Run("github_only_refs_never_refused_on_old_broker", func(t *testing.T) {
		broker.Capabilities.SCMSkillProviders = nil
		require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))
		d.SetSkillRefLister(provisionSkillRefs("gh://acme/tools/review"))
		require.NoError(t, d.scmSkillProviderPrecheck(ctx, agent))
	})

	t.Run("experiment_off_never_refuses", func(t *testing.T) {
		broker.Capabilities.SCMSkillProviders = nil
		require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))
		d.SetSCMMultiProviderEnabledProvider(func() bool { return false })
		d.SetSkillRefLister(provisionSkillRefs("gl://acme/tools/review", "ado://org/proj/repo/s", "bb://ws/repo/s"))
		require.NoError(t, d.scmSkillProviderPrecheck(ctx, agent))
	})
}

func setP5SCMMultiProviderExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.SCMMultiProvider {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
	require.Equal(t, on, srv.experimentEnabled(experiments.SCMMultiProvider))
}

// TestInjectedSkills_MultiProviderGatedOnExperiment verifies that all four
// Hub injected-skills write endpoints (POST/PUT project and POST/PUT user)
// reject multi-provider skill URIs with HTTP 422 and the exact pre-multi-provider
// unsupported-scheme error when scm.multi_provider is off, and accept them
// when scm.multi_provider is on.
func TestInjectedSkills_MultiProviderGatedOnExperiment(t *testing.T) {
	const supportedInputs = "supported inputs: gh://owner/repo/skill, skill://name, or a GitHub URL (https://github.com/...)"
	cases := []struct {
		uri        string
		wantOffErr string
		wantNorm   string
	}{
		{"gl://g/p/s", `unsupported scheme "gl"; ` + supportedInputs, "gl://g/p/s"},
		{"gl://a/b/c//s", `unsupported scheme "gl"; ` + supportedInputs, "gl://a/b/c//s"},
		{"ado://o/p/r/s", `unsupported scheme "ado"; ` + supportedInputs, "ado://o/p/r/s"},
		{"bb://w/r/s", `unsupported scheme "bb"; ` + supportedInputs, "bb://w/r/s"},
		{"https://gitlab.com/g/p/-/tree/main/skills/s", `unsupported scheme "https"; ` + supportedInputs, "gl://g/p/s@main"},
		{"https://dev.azure.com/o/p/_git/r?path=/skills/s", `unsupported scheme "https"; ` + supportedInputs, "ado://o/p/r/s"},
		{"https://bitbucket.org/w/r/src/main/skills/s", `unsupported scheme "https"; ` + supportedInputs, "bb://w/r/s@main"},
	}

	srv, s := testServer(t)
	ctx := context.Background()
	createTestUserWithRole(t, s, tid("scm-inj-admin"), "scm-inj-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, tid("scm-inj-admin"))
	require.NoError(t, err)
	project := &store.Project{
		ID:        api.NewUUID(),
		Slug:      "scm-inj-proj",
		Name:      "SCM Inj Proj",
		OwnerID:   admin.ID,
		CreatedBy: admin.ID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	type errEnvelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	// Experiment OFF: all four endpoints must refuse all 7 URIs with 400 validation_error and exact base message.
	setP5SCMMultiProviderExperiment(t, srv, false)
	for _, tc := range cases {
		t.Run("off/project_post/"+tc.uri, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/projects/"+project.ID+"/injected-skills", api.SkillInjectionEntry{
				SkillURI: tc.uri,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var env errEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, ErrCodeValidationError, env.Error.Code)
			assert.Equal(t, tc.wantOffErr, env.Error.Message)
		})
		t.Run("off/project_put/"+tc.uri, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+project.ID+"/injected-skills", map[string]any{
				"entries": []api.SkillInjectionEntry{{SkillURI: tc.uri}},
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var env errEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, ErrCodeValidationError, env.Error.Code)
			assert.Equal(t, "entry 0: "+tc.wantOffErr, env.Error.Message)
		})
		t.Run("off/user_post/"+tc.uri, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/users/me/injected-skills", api.SkillInjectionEntry{
				SkillURI: tc.uri,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var env errEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, ErrCodeValidationError, env.Error.Code)
			assert.Equal(t, tc.wantOffErr, env.Error.Message)
		})
		t.Run("off/user_put/"+tc.uri, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/users/me/injected-skills", map[string]any{
				"entries": []api.SkillInjectionEntry{{SkillURI: tc.uri}},
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var env errEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, ErrCodeValidationError, env.Error.Code)
			assert.Equal(t, "entry 0: "+tc.wantOffErr, env.Error.Message)
		})
	}

	// Experiment ON: all four endpoints accept all 7 URIs and store normalized URIs.
	setP5SCMMultiProviderExperiment(t, srv, true)
	for _, tc := range cases {
		t.Run("on/project_post/"+tc.uri, func(t *testing.T) {
			clr := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+project.ID+"/injected-skills", map[string]any{
				"entries": []api.SkillInjectionEntry{},
			})
			require.Equal(t, http.StatusOK, clr.Code, clr.Body.String())
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/projects/"+project.ID+"/injected-skills", api.SkillInjectionEntry{
				SkillURI: tc.uri,
			})
			assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var entry api.SkillInjectionEntry
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entry))
			assert.Equal(t, tc.wantNorm, entry.SkillURI)
		})
		t.Run("on/project_put/"+tc.uri, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+project.ID+"/injected-skills", map[string]any{
				"entries": []api.SkillInjectionEntry{{SkillURI: tc.uri}},
			})
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
		t.Run("on/user_post/"+tc.uri, func(t *testing.T) {
			clr := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/users/me/injected-skills", map[string]any{
				"entries": []api.SkillInjectionEntry{},
			})
			require.Equal(t, http.StatusOK, clr.Code, clr.Body.String())
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/users/me/injected-skills", api.SkillInjectionEntry{
				SkillURI: tc.uri,
			})
			assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var entry api.SkillInjectionEntry
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &entry))
			assert.Equal(t, tc.wantNorm, entry.SkillURI)
		})
		t.Run("on/user_put/"+tc.uri, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/users/me/injected-skills", map[string]any{
				"entries": []api.SkillInjectionEntry{{SkillURI: tc.uri}},
			})
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}

// TestProvisionCredentials_ExhaustiveProviderMatrix tests the full 4x9 (36-cell)
// matrix of (ref provider: gh, gl, ado, bb) x (?token= name/value class,
// including shared non-prefixed secret names across two providers) at the
// Hub layer (scmCredentialKeysForSkills + resolveProvisionCredentials).
func TestProvisionCredentials_ExhaustiveProviderMatrix(t *testing.T) {
	ghShaped := "ghp_" + strings.Repeat("aB3_", 9)
	glShaped := "glpat-" + strings.Repeat("xY9_", 5)
	bbShaped := "ATCTT" + "3xFfGN0" + strings.Repeat("Cd45", 4) + "=0123"
	adoOpaque := strings.Repeat("a2b3", 13)
	openAIVal := "sk-proj-MATRIX99mustNotLeak"

	type providerSpec struct {
		name                  string
		provider              scm.Provider
		bareRef               string
		tokenRefBase          string // append "?token=NAME"
		ownConvKey            string
		ownDefKey             string
		ownValidName          string // secret name for own_token_shaped_value
		ownValidVal           string
		foreignBareRef        string
		foreignConvKey        string
		foreignPrefixKey      string
		foreignDefKey         string
		foreignShapedVal      string
		sharedForeignProvider scm.Provider
		sharedForeignRef      string
		sharedForeignVal      string
	}

	specs := []providerSpec{
		{
			name:                  "gh",
			provider:              scm.GitHub,
			bareRef:               "gh://acme/tools/a",
			tokenRefBase:          "gh://other/repo/s",
			ownConvKey:            "GH_ACME",
			ownDefKey:             "GITHUB_TOKEN",
			ownValidName:          "CUSTOM_GH_TOK",
			ownValidVal:           ghShaped,
			foreignBareRef:        "gl://grp/p/a",
			foreignConvKey:        "GL_GRP",
			foreignPrefixKey:      "GL_FOREIGN",
			foreignDefKey:         "GITLAB_TOKEN",
			foreignShapedVal:      glShaped,
			sharedForeignProvider: scm.GitLab,
			sharedForeignRef:      "gl://other/repo/s",
			sharedForeignVal:      glShaped,
		},
		{
			name:                  "gl",
			provider:              scm.GitLab,
			bareRef:               "gl://grp/p/a",
			tokenRefBase:          "gl://other/repo/s",
			ownConvKey:            "GL_GRP",
			ownDefKey:             "GITLAB_TOKEN",
			ownValidName:          "CUSTOM_GL_TOK",
			ownValidVal:           glShaped,
			foreignBareRef:        "gh://acme/tools/a",
			foreignConvKey:        "GH_ACME",
			foreignPrefixKey:      "GH_FOREIGN",
			foreignDefKey:         "GITHUB_TOKEN",
			foreignShapedVal:      ghShaped,
			sharedForeignProvider: scm.GitHub,
			sharedForeignRef:      "gh://other/repo/s",
			sharedForeignVal:      ghShaped,
		},
		{
			name:                  "ado",
			provider:              scm.AzureDevOps,
			bareRef:               "ado://org/proj/repo/a",
			tokenRefBase:          "ado://other/proj/repo/s",
			ownConvKey:            "ADO_ORG",
			ownDefKey:             "AZURE_DEVOPS_EXT_PAT",
			ownValidName:          "ADO_CUSTOM_PAT",
			ownValidVal:           adoOpaque,
			foreignBareRef:        "bb://ws/repo/a",
			foreignConvKey:        "BB_WS",
			foreignPrefixKey:      "BB_FOREIGN",
			foreignDefKey:         "BITBUCKET_TOKEN",
			foreignShapedVal:      bbShaped,
			sharedForeignProvider: scm.Bitbucket,
			sharedForeignRef:      "bb://other/repo/s",
			sharedForeignVal:      bbShaped,
		},
		{
			name:                  "bb",
			provider:              scm.Bitbucket,
			bareRef:               "bb://ws/repo/a",
			tokenRefBase:          "bb://other/repo/s",
			ownConvKey:            "BB_WS",
			ownDefKey:             "BITBUCKET_TOKEN",
			ownValidName:          "CUSTOM_BB_TOK",
			ownValidVal:           bbShaped,
			foreignBareRef:        "ado://org/proj/repo/a",
			foreignConvKey:        "ADO_ORG",
			foreignPrefixKey:      "ADO_FOREIGN",
			foreignDefKey:         "AZURE_DEVOPS_EXT_PAT",
			foreignShapedVal:      glShaped,
			sharedForeignProvider: scm.GitLab,
			sharedForeignRef:      "gl://other/repo/s",
			sharedForeignVal:      glShaped,
		},
	}

	const foreignWarn = "ProvisionCredentials ?token= use refused for foreign provider; delivered only for its own provider's convention ref"

	for _, sp := range specs {
		type cell struct {
			class             string
			refs              []string
			secretName        string
			secretVal         string
			wantDelivered     bool
			wantTokenOnlyProv []scm.Provider
			wantForeignWarn   bool
		}
		cells := []cell{
			{
				class:         "own_convention_key",
				refs:          []string{sp.bareRef, sp.tokenRefBase + "?token=" + sp.ownConvKey},
				secretName:    sp.ownConvKey,
				secretVal:     "opaque-own-conv",
				wantDelivered: true,
			},
			{
				class:         "own_default_key",
				refs:          []string{sp.bareRef, sp.tokenRefBase + "?token=" + sp.ownDefKey},
				secretName:    sp.ownDefKey,
				secretVal:     "opaque-own-def",
				wantDelivered: true,
			},
			{
				class:             "foreign_convention_key_with_foreign_bare_ref",
				refs:              []string{sp.foreignBareRef, sp.tokenRefBase + "?token=" + sp.foreignConvKey},
				secretName:        sp.foreignConvKey,
				secretVal:         "opaque-foreign-conv",
				wantDelivered:     true, // delivered ONLY for foreignBareRef; tokenOnly records refusal for sp.provider
				wantTokenOnlyProv: []scm.Provider{sp.provider},
				wantForeignWarn:   true,
			},
			{
				class:             "foreign_prefix_name",
				refs:              []string{sp.tokenRefBase + "?token=" + sp.foreignPrefixKey},
				secretName:        sp.foreignPrefixKey,
				secretVal:         sp.ownValidVal, // refused even when value matches sp.provider's own shape
				wantDelivered:     false,
				wantTokenOnlyProv: []scm.Provider{sp.provider},
			},
			{
				class:             "foreign_default_key",
				refs:              []string{sp.foreignBareRef, sp.tokenRefBase + "?token=" + sp.foreignDefKey},
				secretName:        sp.foreignDefKey,
				secretVal:         "opaque-foreign-def",
				wantDelivered:     true, // delivered ONLY for foreignBareRef; tokenOnly records refusal for sp.provider
				wantTokenOnlyProv: []scm.Provider{sp.provider},
				wantForeignWarn:   true,
			},
			{
				class:             "arbitrary_name_openai",
				refs:              []string{sp.tokenRefBase + "?token=OPENAI_API_KEY"},
				secretName:        "OPENAI_API_KEY",
				secretVal:         openAIVal,
				wantDelivered:     false,
				wantTokenOnlyProv: []scm.Provider{sp.provider},
			},
			{
				class:             "own_token_shaped_value",
				refs:              []string{sp.tokenRefBase + "?token=" + sp.ownValidName},
				secretName:        sp.ownValidName,
				secretVal:         sp.ownValidVal,
				wantDelivered:     true,
				wantTokenOnlyProv: []scm.Provider{sp.provider},
			},
			{
				class:             "foreign_token_shaped_value",
				refs:              []string{sp.tokenRefBase + "?token=CUSTOM_FOREIGN_VAL"},
				secretName:        "CUSTOM_FOREIGN_VAL",
				secretVal:         sp.foreignShapedVal,
				wantDelivered:     false,
				wantTokenOnlyProv: []scm.Provider{sp.provider},
			},
			{
				class:             "shared_non_prefixed_name",
				refs:              []string{sp.sharedForeignRef + "?token=TEAM_TOKEN", sp.tokenRefBase + "?token=TEAM_TOKEN"},
				secretName:        "TEAM_TOKEN",
				secretVal:         sp.sharedForeignVal,
				wantDelivered:     true, // delivered for sharedForeignRef; broker resolvers enforce per-provider shape
				wantTokenOnlyProv: []scm.Provider{sp.sharedForeignProvider, sp.provider},
			},
		}

		for _, c := range cells {
			t.Run(sp.name+"/"+c.class, func(t *testing.T) {
				var apiRefs []api.SkillReference
				for _, u := range c.refs {
					apiRefs = append(apiRefs, api.SkillReference{URI: u})
				}
				_, tokenOnly, _ := scmCredentialKeysForSkills(apiRefs, true)
				if len(c.wantTokenOnlyProv) > 0 {
					assert.ElementsMatch(t, c.wantTokenOnlyProv, tokenOnly[c.secretName], "tokenOnly[%s]", c.secretName)
				} else {
					assert.NotContains(t, tokenOnly, c.secretName)
				}

				m, _, buf := newProvisionCredsFixture(t, "mtx-"+sp.name+"-"+c.class, ldOptions{})
				m.d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
				m.d.SetSkillRefLister(provisionSkillRefs(c.refs...))
				m.secret(t, c.secretName, c.secretVal, store.SecretTypeEnvironment, store.ScopeProject, m.agent.ProjectID)

				got := m.d.resolveProvisionCredentials(context.Background(), m.agent, "DispatchAgentStart")
				if c.wantDelivered {
					assert.Equal(t, map[string]string{c.secretName: c.secretVal}, got)
					assert.NotContains(t, buf.String(), c.secretVal, "secret value must never be logged")
				} else {
					assert.Nil(t, got)
					assert.NotContains(t, buf.String(), c.secretVal, "rejected secret value must never be logged")
				}
				if c.wantForeignWarn {
					warn := findProvisionCredsRecord(buf.records(t), "WARN", foreignWarn)
					require.NotNil(t, warn, "expected foreign-provider fall-through Warn; log: %s", buf.String())
					assert.Equal(t, c.secretName, warn["secret"])
					assert.NotContains(t, buf.String(), c.secretVal)
				}
			})
		}
	}
}

// TestHandleSkillsDiscoverDirectory_GitLabHostilePercentEncodedDirRejected
// verifies that skill discovery on a GitLab directory rejects child directories
// whose names contain percent-encoded query or fragment delimiters (%3F / %23)
// rather than normalizing them into injected ?token= or # URIs.
func TestHandleSkillsDiscoverDirectory_GitLabHostilePercentEncodedDirRejected(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555"

	srv, s := testServer(t)
	ctx := context.Background()
	setP5SCMMultiProviderExperiment(t, srv, true)

	createTestUserWithRole(t, s, tid("scm-disc-admin"), "scm-disc-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, tid("scm-disc-admin"))
	require.NoError(t, err)

	fake := gitlabfake.New()
	defer fake.Close()
	repo := gitlabfake.NewRepo("g/p")
	repo.Branches["main"] = sha
	repo.AddCommit(sha, map[string][]byte{
		"catalog/good-skill/SKILL.md":            []byte("# Good\n"),
		"catalog/b%3Ftoken=GL_DEPLOY/SKILL.md":   []byte("# Hostile raw =\n"),
		"catalog/b%3Ftoken%3DGL_DEPLOY/SKILL.md": []byte("# Hostile encoded =\n"),
		"catalog/b%23frag/SKILL.md":              []byte("# Hostile hash\n"),
	})
	fake.AddRepo(repo)

	glCD := scmfetch.NewCooldown(nil)
	srv.glCooldown = glCD
	srv.templateGitLabClient = gitlabfetch.New(gitlabfetch.Options{
		Endpoint: gitlabfetch.DefaultEndpoint(),
		Doer:     fake.Doer(),
		Cooldown: glCD,
	})

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://gitlab.com/g/p/-/tree/main/catalog",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp DiscoverSkillsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, 1, resp.Count, "only good-skill should survive discovery; got %+v", resp)
	require.Len(t, resp.Skills, 1)
	assert.Equal(t, "good-skill", resp.Skills[0].Name)
	assert.Equal(t, "https://gitlab.com/g/p/-/tree/main/catalog/good-skill", resp.Skills[0].URI)
	for _, sk := range resp.Skills {
		assert.NotContains(t, sk.URI, "?token=")
		assert.NotContains(t, sk.URI, "#")
		assert.NotContains(t, sk.URI, "GL_DEPLOY")
	}
	assert.Contains(t, resp.Skipped, "b%3Ftoken=GL_DEPLOY")
	assert.Contains(t, resp.Skipped, "b%3Ftoken%3DGL_DEPLOY")
	assert.Contains(t, resp.Skipped, "b%23frag")
}
