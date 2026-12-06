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
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/stretchr/testify/require"
)

func TestDispatchAgentEventHandler_UserAuthoredChildRoleSurvivesMigration(t *testing.T) {
	t.Parallel()
	srv, s, user, project := setupAgentRoleTest(t)
	linkScheduledDispatchBroker(t, s, project.ID)
	ctx := context.Background()

	err := fireScheduledActionForTest(ctx, srv, "dispatch_agent", withSessionRevision(store.ScheduledEvent{
		ID:        tid("scheduled-dispatch-user-role"),
		ProjectID: project.ID,
		EventType: "dispatch_agent",
		Payload:   `{"agentName":"scheduled-user-child","task":"scheduled work"}`,
		CreatedBy: user.ID,
		FireAt:    time.Now(),
	}, user.ID))
	require.NoError(t, err)

	child, err := s.GetAgentBySlug(ctx, project.ID, "scheduled-user-child")
	require.NoError(t, err)
	require.NotNil(t, child.AppliedConfig)
	require.Equal(t, user.ID, child.OwnerID)
	require.Equal(t, []string{user.ID}, child.Ancestry)
	require.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole)
	require.False(t, child.AppliedConfig.NoAuth)

	err = fireScheduledActionForTest(ctx, srv, "dispatch_agent", withSessionRevision(store.ScheduledEvent{
		ID:        tid("scheduled-dispatch-user-noauth"),
		ProjectID: project.ID,
		EventType: "dispatch_agent",
		Payload:   `{"agentName":"scheduled-user-noauth","task":"scheduled work","noAuth":true}`,
		CreatedBy: user.ID,
		FireAt:    time.Now(),
	}, user.ID))
	require.NoError(t, err)
	noAuthChild, err := s.GetAgentBySlug(ctx, project.ID, "scheduled-user-noauth")
	require.NoError(t, err)
	require.NotNil(t, noAuthChild.AppliedConfig)
	require.Equal(t, string(AgentRoleNone), noAuthChild.AppliedConfig.AgentRole)
	require.True(t, noAuthChild.AppliedConfig.NoAuth)

	dispatcher := NewHTTPAgentDispatcherWithClient(s, &mockRuntimeBrokerClient{}, false, slog.Default())
	dispatcher.SetSecretBackend(&mockSecretBackend{
		secrets: []secret.SecretWithValue{
			{SecretMeta: secret.SecretMeta{Name: "CLAUDE_AUTH", SecretType: "file", Target: "~/.claude/.credentials.json"}, Value: "secret-data"},
			{SecretMeta: secret.SecretMeta{Name: "API_KEY", SecretType: "environment", Target: "API_KEY"}, Value: "key-value"},
		},
	})
	reqDefault, err := dispatcher.buildCreateRequest(ctx, child, "TestScheduledDefault")
	require.NoError(t, err)
	require.False(t, reqDefault.NoAuth)
	require.NotEmpty(t, reqDefault.ResolvedSecrets)
	require.Equal(t, "key-value", reqDefault.ResolvedEnv["API_KEY"])

	reqNoAuth, err := dispatcher.buildCreateRequest(ctx, noAuthChild, "TestScheduledNoAuth")
	require.NoError(t, err)
	require.True(t, reqNoAuth.NoAuth)
	require.Empty(t, reqNoAuth.ResolvedSecrets)
	testutil.RequireEnvMapNotContainsKey(t, reqNoAuth.ResolvedEnv, "API_KEY")

	require.NoError(t, s.Migrate(ctx))

	child, err = s.GetAgent(ctx, child.ID)
	require.NoError(t, err)
	require.NotNil(t, child.AppliedConfig)
	require.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole)
	require.False(t, child.AppliedConfig.NoAuth)

	noAuthChild, err = s.GetAgent(ctx, noAuthChild.ID)
	require.NoError(t, err)
	require.NotNil(t, noAuthChild.AppliedConfig)
	require.Equal(t, string(AgentRoleNone), noAuthChild.AppliedConfig.AgentRole)
	require.True(t, noAuthChild.AppliedConfig.NoAuth)
}
