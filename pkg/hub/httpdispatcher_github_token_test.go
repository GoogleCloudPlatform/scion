// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingGitHubAppMinter struct {
	projectID string
	called    bool
	// allowSource makes AuthorizeGitHubTokenSourceProject authorize every
	// token-source project. It is false by default, so a label is refused
	// (fail closed) unless a test opts in.
	allowSource bool
}

func (m *recordingGitHubAppMinter) MintGitHubAppTokenForProject(_ context.Context, project *store.Project) (string, string, error) {
	m.called = true
	m.projectID = project.ID
	return "github-app-token", "2026-09-14T09:00:00Z", nil
}

// AuthorizeGitHubTokenSourceProject refuses every source unless allowSource
// is set; the real gate is covered by
// TestGitHubTokenSourceLabel_RequiresAuthorization.
func (m *recordingGitHubAppMinter) AuthorizeGitHubTokenSourceProject(context.Context, *store.Agent, *store.Project) error {
	if m.allowSource {
		return nil
	}
	return errors.New("token source project not authorized")
}

func (m *recordingGitHubAppMinter) IsGitHubAppConfigured() bool {
	return true
}

func TestInjectLifecycleGitHubToken(t *testing.T) {
	ctx := t.Context()
	st := createTestStore(t)
	installID := int64(12345)
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installID,
		AccountLogin:   "test-org",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))

	sourceProject := &store.Project{
		ID:                   tid("github-token-source"),
		Name:                 "token-source",
		Slug:                 "token-source",
		GitHubInstallationID: &installID,
	}
	require.NoError(t, st.CreateProject(ctx, sourceProject))
	targetProject := &store.Project{
		ID:   tid("github-token-target"),
		Name: "token-target",
		Slug: "token-target",
	}
	require.NoError(t, st.CreateProject(ctx, targetProject))

	minter := &recordingGitHubAppMinter{}
	dispatcher := NewHTTPAgentDispatcherWithClient(st, &mockRuntimeBrokerClient{}, false, slog.Default())
	dispatcher.SetGitHubAppMinter(minter)

	// A label naming another project's installation selects nothing: the
	// agent's own project has none, so no token is minted.
	labelled := &store.Agent{
		ProjectID: targetProject.ID,
		Labels: map[string]string{
			"scion.dev/github-token-source-project": sourceProject.ID,
		},
	}
	labelledEnv := make(map[string]string)
	var labelledClassifications map[string]api.EnvKind
	_, _, own := dispatcher.deliverGitHubToken(ctx, labelled, labelledEnv, &labelledClassifications, nil, nil, "DispatchAgentStart")
	assert.False(t, minter.called, "no token may be minted for a project named by a label")
	assert.Empty(t, own, "no own App token is returned")
	for _, key := range []string{"GITHUB_TOKEN", "SCION_GITHUB_APP_ENABLED", "SCION_GITHUB_TOKEN_EXPIRY", "SCION_GITHUB_TOKEN_PATH"} {
		_, has := labelledEnv[key]
		assert.False(t, has, "%s must not be set", key)
	}

	// The agent's own project with an installation mints.
	agent := &store.Agent{ProjectID: sourceProject.ID}
	resolvedEnv := make(map[string]string)
	var classifications map[string]api.EnvKind

	dispatcher.deliverGitHubToken(ctx, agent, resolvedEnv, &classifications, nil, nil, "DispatchAgentStart")

	assert.True(t, minter.called)
	assert.Equal(t, sourceProject.ID, minter.projectID)
	assert.Equal(t, "github-app-token", resolvedEnv["GITHUB_TOKEN"])
	assert.Equal(t, "true", resolvedEnv["SCION_GITHUB_APP_ENABLED"])
	assert.Equal(t, "2026-09-14T09:00:00Z", resolvedEnv["SCION_GITHUB_TOKEN_EXPIRY"])
	assert.Equal(t, "/tmp/.github-token", resolvedEnv["SCION_GITHUB_TOKEN_PATH"])
	assert.Equal(t, api.EnvKindSecretInjected, classifications["GITHUB_TOKEN"])
	assert.Equal(t, api.EnvKindPlain, classifications["SCION_GITHUB_APP_ENABLED"])
	assert.Equal(t, api.EnvKindPlain, classifications["SCION_GITHUB_TOKEN_EXPIRY"])
	assert.Equal(t, api.EnvKindPlain, classifications["SCION_GITHUB_TOKEN_PATH"])
}

func TestInjectLifecycleGitHubTokenPreservesUserToken(t *testing.T) {
	ctx := t.Context()
	st := createTestStore(t)
	installID := int64(12345)
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installID,
		AccountLogin:   "test-org",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	project := &store.Project{
		ID:                   tid("github-user-token"),
		Name:                 "user-token",
		Slug:                 "user-token",
		GitHubInstallationID: &installID,
	}
	require.NoError(t, st.CreateProject(ctx, project))

	minter := &recordingGitHubAppMinter{}
	dispatcher := NewHTTPAgentDispatcherWithClient(st, &mockRuntimeBrokerClient{}, false, slog.Default())
	dispatcher.SetGitHubAppMinter(minter)
	resolvedEnv := map[string]string{"GITHUB_TOKEN": "user-token"}
	var classifications map[string]api.EnvKind

	dispatcher.deliverGitHubToken(ctx, &store.Agent{ProjectID: project.ID}, resolvedEnv, &classifications, nil, nil, "DispatchAgentRestart")

	assert.False(t, minter.called)
	assert.Equal(t, "user-token", resolvedEnv["GITHUB_TOKEN"])
	assert.Equal(t, "true", resolvedEnv["SCION_USER_GITHUB_TOKEN"])
	assert.Equal(t, "true", resolvedEnv["SCION_GITHUB_APP_ENABLED"])
	assert.Equal(t, api.EnvKindPlain, classifications["SCION_USER_GITHUB_TOKEN"])
	assert.Equal(t, api.EnvKindPlain, classifications["SCION_GITHUB_APP_ENABLED"])
}

func TestGitHubInstallationIDFromInjection(t *testing.T) {
	ctx := t.Context()
	st := createTestStore(t)
	installID := int64(54321)
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installID,
		AccountLogin:   "test-org",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	project := &store.Project{
		ID:                   tid("github-inst-id-proj"),
		Name:                 "inst-id-proj",
		Slug:                 "inst-id-proj",
		GitHubInstallationID: &installID,
	}
	require.NoError(t, st.CreateProject(ctx, project))

	minter := &recordingGitHubAppMinter{}
	dispatcher := NewHTTPAgentDispatcherWithClient(st, &mockRuntimeBrokerClient{}, false, slog.Default())
	dispatcher.SetGitHubAppMinter(minter)

	// App token minted -> installation ID is surfaced via TokenScope.
	injReq := CredentialInjectionRequest{
		Agent:       &store.Agent{ProjectID: project.ID},
		Operation:   "buildCreateRequest",
		ResolvedEnv: make(map[string]string),
	}
	res := dispatcher.runCredentialInjectors(ctx, &injReq)
	assert.Equal(t, installID, githubInstallationIDFromInjection(res))

	// User PAT takes precedence -> installation ID is 0 (cooldown must not be
	// keyed to the installation when GITHUB_TOKEN is a user PAT).
	patReq := CredentialInjectionRequest{
		Agent:       &store.Agent{ProjectID: project.ID},
		Operation:   "buildCreateRequest",
		ResolvedEnv: map[string]string{"GITHUB_TOKEN": "ghp_user_pat"},
	}
	patRes := dispatcher.runCredentialInjectors(ctx, &patReq)
	assert.Equal(t, int64(0), githubInstallationIDFromInjection(patRes))
}

func TestApplyStartExtras_GitHubInstallationID(t *testing.T) {
	withID := make(map[string]interface{})
	applyStartExtras(withID, StartExtras{GitHubInstallationID: 98765})
	assert.Equal(t, int64(98765), withID["githubInstallationId"])

	withoutID := make(map[string]interface{})
	applyStartExtras(withoutID, StartExtras{})
	_, present := withoutID["githubInstallationId"]
	assert.False(t, present, "zero GitHubInstallationID must be omitted from wire payload")
}

type failingGitHubAppMinter struct {
	err error
}

func (m *failingGitHubAppMinter) MintGitHubAppTokenForProject(_ context.Context, _ *store.Project) (string, string, error) {
	return "", "", m.err
}

func (m *failingGitHubAppMinter) AuthorizeGitHubTokenSourceProject(context.Context, *store.Agent, *store.Project) error {
	return nil
}

func (m *failingGitHubAppMinter) IsGitHubAppConfigured() bool {
	return true
}

func TestDeliverGitHubToken_MintFailureAlwaysWarnsAndAddsDispatchWarning(t *testing.T) {
	ctx, warnCollector := withDispatchWarnings(t.Context())
	st := createTestStore(t)
	installID := int64(77777)
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installID,
		AccountLogin:   "warn-org",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	project := &store.Project{
		ID:                   tid("github-mint-fail"),
		Name:                 "mint-fail",
		Slug:                 "mint-fail",
		GitHubInstallationID: &installID,
	}
	require.NoError(t, st.CreateProject(ctx, project))

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	// debug=false and installationOnly=false: must still log Warn and record dispatch warning.
	dispatcher := NewHTTPAgentDispatcherWithClient(st, &mockRuntimeBrokerClient{}, false, logger)
	dispatcher.SetGitHubAppMinter(&failingGitHubAppMinter{err: errors.New("installation suspended")})

	resolvedEnv := map[string]string{}
	envCls := map[string]api.EnvKind{}
	_, _, ownToken := dispatcher.deliverGitHubToken(ctx, &store.Agent{ProjectID: project.ID}, "DispatchAgentStart", resolvedEnv, envCls, nil, nil, false)
	assert.Empty(t, ownToken)
	assert.Empty(t, resolvedEnv["GITHUB_TOKEN"])
	assert.Contains(t, logBuf.String(), "level=WARN")
	assert.Contains(t, logBuf.String(), "GitHub App token minting failed")
	assert.Contains(t, warnCollector.Warnings(), "GitHub App token minting failed for project; git push and gh CLI may lack credentials")
}
