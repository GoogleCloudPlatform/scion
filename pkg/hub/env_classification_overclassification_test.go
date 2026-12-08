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
	"errors"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type overClsGitHubAppMinter struct{}

func (m *overClsGitHubAppMinter) MintGitHubAppTokenForProject(_ context.Context, _ *store.Project) (string, string, error) {
	return "github-app-token", "2026-09-14T09:00:00Z", nil
}

func (m *overClsGitHubAppMinter) AuthorizeGitHubTokenSourceProject(context.Context, *store.Agent, *store.Project) error {
	return errors.New("token source project not authorized")
}

func (m *overClsGitHubAppMinter) IsGitHubAppConfigured() bool {
	return true
}

// =============================================================================
// Over-classification delivery guard tests (ptone/scion#1352, P3b prerequisite)
//
// Why these tests exist (do NOT delete as redundant):
// In P3b, variables classified EnvKindSecretInjected (or any non-plain kind)
// are stripped from the plain --env delivery path so secret material does not
// appear in container argv. Because no secret channel delivers plain
// operational variables such as SCION_MODEL, SCION_HUB_NAME, or
// SCION_GITHUB_APP_ENABLED, over-classifying a plain variable as
// EnvKindSecretInjected silently drops it from the container environment.
//
// Existing completeness tests (e.g. TestBuildCreateRequestClassifiesEveryResolvedEnvKey)
// only verify that every key has *some* classification — mutating SCION_MODEL
// from EnvKindPlain to EnvKindSecretInjected leaves them green. These tests
// project each hub dispatch path's (env, classifications) output through the
// plain-env delivery channel and assert that required plain variables actually
// arrive in the delivered container env, failing for the delivery reason
// (variable absent/dropped) if over-classified.
// =============================================================================

// deliverPlainEnvForHub models the P3b plain --env delivery channel over a
// hub dispatch's (env, classifications) pair: when classifications is nil
// (version skew), all keys pass through; when non-nil, only keys classified
// api.EnvKindPlain are delivered via --env, while EnvKindSecretInjected,
// EnvKindSecretFetchable, EnvKindSecretBootstrap, and unclassified keys are
// stripped from plain env delivery.
func deliverPlainEnvForHub(env map[string]string, classifications map[string]api.EnvKind) map[string]string {
	delivered := make(map[string]string, len(env))
	if classifications == nil {
		for k, v := range env {
			delivered[k] = v
		}
		return delivered
	}
	for k, v := range env {
		if kind, ok := api.ClassifyEnvKey(classifications, k); ok && kind == api.EnvKindPlain {
			delivered[k] = v
		}
	}
	return delivered
}

// TestHubDispatchPaths_PlainEnvDeliveryRejectsOverClassification verifies that
// all hub dispatch paths — create/provision (buildCreateRequest), start/restart
// (buildStartEnv), and GitHub token delivery (deliverGitHubToken) — deliver
// known-plain, known-required variables (including SCION_MODEL) via the plain
// --env channel while stripping EnvKindSecretInjected credentials.
//
// Mutating SCION_MODEL (in buildCreateRequestFor or buildStartEnv) or plain
// GitHub metadata vars (in deliverGitHubToken) from EnvKindPlain to
// EnvKindSecretInjected causes the variable to be absent from delivered,
// failing this test for the delivery reason.
func TestHubDispatchPaths_PlainEnvDeliveryRejectsOverClassification(t *testing.T) {
	ctx := t.Context()
	st := createTestStore(t)

	installID := int64(77777)
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installID,
		AccountLogin:   "test-org",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))

	project := &store.Project{
		ID:                   tid("overcls-project"),
		Name:                 "overcls-project",
		Slug:                 "overcls-project",
		GitHubInstallationID: &installID,
	}
	require.NoError(t, st.CreateProject(ctx, project))

	broker := &store.RuntimeBroker{
		ID:       tid("overcls-broker"),
		Name:     "overcls-broker",
		Slug:     "overcls-broker",
		Endpoint: "http://localhost:9800",
		Status:   store.BrokerStatusOnline,
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	agent := &store.Agent{
		ID:              tid("overcls-agent"),
		Name:            "overcls-agent",
		Slug:            "overcls-agent",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			Model:         "claude-4",
		},
	}

	minter := &overClsGitHubAppMinter{}
	dispatcher := NewHTTPAgentDispatcherWithClient(st, &mockRuntimeBrokerClient{}, false, slog.Default())
	dispatcher.SetHubName("test-hub")
	dispatcher.SetGitHubAppMinter(minter)

	t.Run("create_dispatch_delivers_SCION_MODEL_and_strips_secret_injected_token", func(t *testing.T) {
		req, err := dispatcher.buildCreateRequest(ctx, agent, "TestOverClassificationCreate")
		require.NoError(t, err)

		delivered := deliverPlainEnvForHub(req.ResolvedEnv, req.EnvClassifications)

		gotModel, ok := delivered["SCION_MODEL"]
		assert.True(t, ok, "SCION_MODEL absent from delivered plain env (kind=%q) — over-classification strips it from --env without a secret channel to deliver it",
			req.EnvClassifications["SCION_MODEL"])
		assert.Equal(t, "claude-4", gotModel)

		gotHubName, ok := delivered["SCION_HUB_NAME"]
		assert.True(t, ok, "SCION_HUB_NAME absent from delivered plain env (kind=%q)", req.EnvClassifications["SCION_HUB_NAME"])
		assert.Equal(t, "test-hub", gotHubName)

		for _, key := range []string{"SCION_GITHUB_APP_ENABLED", "SCION_GITHUB_TOKEN_EXPIRY", "SCION_GITHUB_TOKEN_PATH"} {
			_, present := delivered[key]
			assert.True(t, present, "%s absent from delivered plain env (kind=%q) — over-classification drops plain GitHub App metadata",
				key, req.EnvClassifications[key])
		}

		// Confirm the plain-env delivery channel actually strips EnvKindSecretInjected.
		_, tokenInPlain := delivered["GITHUB_TOKEN"]
		assert.False(t, tokenInPlain, "EnvKindSecretInjected GITHUB_TOKEN must be stripped from plain --env delivery")
	})

	t.Run("start_and_restart_dispatch_deliver_SCION_MODEL_and_strip_secret_injected_token", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			caller string
			site   mintSite
		}{
			{"start", "DispatchAgentStart", mintSiteStart},
			{"restart", "DispatchAgentRestart", mintSiteRestart},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, err := dispatcher.buildStartEnv(ctx, agent, tc.caller, tc.site)
				require.NoError(t, err)

				delivered := deliverPlainEnvForHub(res.env, res.classifications)

				gotModel, ok := delivered["SCION_MODEL"]
				assert.True(t, ok, "SCION_MODEL absent from delivered plain env on %s (kind=%q) — over-classification strips it from --env without a secret channel",
					tc.name, res.classifications["SCION_MODEL"])
				assert.Equal(t, "claude-4", gotModel)

				for _, key := range []string{
					"SCION_AGENT_ID",
					"SCION_PROJECT_ID",
					"SCION_AGENT_SLUG",
					"SCION_HUB_NAME",
					"SCION_GITHUB_APP_ENABLED",
					"SCION_GITHUB_TOKEN_EXPIRY",
					"SCION_GITHUB_TOKEN_PATH",
				} {
					_, present := delivered[key]
					assert.True(t, present, "%s absent from delivered plain env on %s (kind=%q)",
						key, tc.name, res.classifications[key])
				}

				_, tokenInPlain := delivered["GITHUB_TOKEN"]
				assert.False(t, tokenInPlain, "EnvKindSecretInjected GITHUB_TOKEN must be stripped from plain --env delivery on %s", tc.name)
			})
		}
	})

	t.Run("deliverGitHubToken_app_and_user_pat_paths_deliver_plain_metadata_without_dropping_SCION_MODEL", func(t *testing.T) {
		// App-minted path: GITHUB_TOKEN is secret-injected (stripped), while
		// SCION_MODEL and SCION_GITHUB_* metadata remain in plain delivered env.
		appEnv := map[string]string{"SCION_MODEL": "claude-4"}
		appCls := map[string]api.EnvKind{"SCION_MODEL": api.EnvKindPlain}
		dispatcher.deliverGitHubToken(ctx, agent, appEnv, &appCls, nil, nil, "TestDeliverGitHubTokenApp")

		deliveredApp := deliverPlainEnvForHub(appEnv, appCls)
		assert.Equal(t, "claude-4", deliveredApp["SCION_MODEL"], "SCION_MODEL must survive deliverGitHubToken in plain delivered env")
		assert.Equal(t, "true", deliveredApp["SCION_GITHUB_APP_ENABLED"], "SCION_GITHUB_APP_ENABLED must be delivered via plain env")
		assert.Equal(t, "2026-09-14T09:00:00Z", deliveredApp["SCION_GITHUB_TOKEN_EXPIRY"], "SCION_GITHUB_TOKEN_EXPIRY must be delivered via plain env")
		assert.Equal(t, "/tmp/.github-token", deliveredApp["SCION_GITHUB_TOKEN_PATH"], "SCION_GITHUB_TOKEN_PATH must be delivered via plain env")
		_, appTokInPlain := deliveredApp["GITHUB_TOKEN"]
		assert.False(t, appTokInPlain, "minted GITHUB_TOKEN (EnvKindSecretInjected) must be stripped from plain env delivery")

		// User-PAT precedence path: SCION_USER_GITHUB_TOKEN and
		// SCION_GITHUB_APP_ENABLED must be delivered via plain env while
		// user GITHUB_TOKEN (secret-fetchable) is stripped from plain env.
		patEnv := map[string]string{
			"SCION_MODEL":  "claude-4",
			"GITHUB_TOKEN": "FAKE-USER-PAT-not-a-real-credential",
		}
		patCls := map[string]api.EnvKind{
			"SCION_MODEL":  api.EnvKindPlain,
			"GITHUB_TOKEN": api.EnvKindSecretFetchable,
		}
		dispatcher.deliverGitHubToken(ctx, agent, patEnv, &patCls, nil, nil, "TestDeliverGitHubTokenUserPAT")

		deliveredPAT := deliverPlainEnvForHub(patEnv, patCls)
		assert.Equal(t, "claude-4", deliveredPAT["SCION_MODEL"], "SCION_MODEL must survive user-PAT path in plain delivered env")
		assert.Equal(t, "true", deliveredPAT["SCION_USER_GITHUB_TOKEN"], "SCION_USER_GITHUB_TOKEN must be delivered via plain env")
		assert.Equal(t, "true", deliveredPAT["SCION_GITHUB_APP_ENABLED"], "SCION_GITHUB_APP_ENABLED must be delivered via plain env")
		_, patTokInPlain := deliveredPAT["GITHUB_TOKEN"]
		assert.False(t, patTokInPlain, "user GITHUB_TOKEN (EnvKindSecretFetchable) must be stripped from plain env delivery")
	})
}
