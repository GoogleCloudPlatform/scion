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

package cmd

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerInstallationRoleBackfill_WritesMarkerAndSkipsOnNextBoot(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	proj := &store.Project{ID: uuid.NewString(), Name: "p-tr-bf", Slug: "p-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))
	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "tr-bf@test.com",
		DisplayName: "TR BF",
		Role:        "member",
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, user))

	srv, err := hub.New(hub.DefaultServerConfig(), s)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = srv.CloseAuditWriter(context.Background())
	})

	mkLegacyTrigger := func(name string) *store.Trigger {
		t.Helper()
		payloadBytes, mErr := json.Marshal(hub.DispatchAgentEventPayload{
			Template: "developer",
			Task:     "triage",
		})
		require.NoError(t, mErr)
		tr := &store.Trigger{
			ID:         uuid.NewString(),
			ProjectID:  proj.ID,
			Name:       name,
			SourceKind: store.TriggerSourceKindGitHub,
			MatchTypes: []string{"github.pull_request.opened"},
			Actions: []store.TriggerAction{
				{Type: store.TriggerActionDispatchAgent, Payload: string(payloadBytes)},
			},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   user.ID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    user.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   4,
			},
			AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}
		require.NoError(t, s.CreateTrigger(ctx, tr))
		return tr
	}

	first := mkLegacyTrigger("legacy-gh-1")

	buf, restore := captureSlog(t)
	defer restore()

	runTriggerInstallationRoleBackfill(ctx, s, srv)

	out := buf.String()
	assert.Contains(t, out, "Trigger installation agentRole backfill: pass completed")
	assert.NotContains(t, out, "failed to write completion marker")

	done, err := IsMigrationComplete(ctx, s, MigrationTriggerInstallationAgentRoleBackfill)
	require.NoError(t, err)
	assert.True(t, done, "completion marker should be written after pass completes")

	gotFirst, err := s.GetTrigger(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, gotFirst.Actions, 1)
	var p1 hub.DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(gotFirst.Actions[0].Payload), &p1))
	assert.Equal(t, string(hub.AgentRoleBaseline), p1.AgentRole)
	assert.Equal(t, hub.AgentRoleSourceInstallationDefault, p1.AgentRoleSource)
	assert.Equal(t, hub.DispatchAgentGitHubTokenInstallation, p1.GithubToken, "backfill must stamp normalized githubToken on legacy empty-token rows")
	assert.Equal(t, 4, gotFirst.AuthorizationRevision, "backfill must preserve AuthorizationRevision")

	// Add another legacy trigger after the marker is written: a second boot must skip due to marker.
	second := mkLegacyTrigger("legacy-gh-2")
	runTriggerInstallationRoleBackfill(ctx, s, srv)

	gotSecond, err := s.GetTrigger(ctx, second.ID)
	require.NoError(t, err)
	require.Len(t, gotSecond.Actions, 1)
	var p2 hub.DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(gotSecond.Actions[0].Payload), &p2))
	assert.Empty(t, p2.AgentRole, "marker must prevent rerun on subsequent boot")
}

func TestTriggerInstallationRoleBackfill_ErrorLeavesMarkerUnsetAndDoesNotCrash(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Passing nil srv triggers a non-fatal error inside BackfillInstallationTriggerAgentRoles.
	buf, restore := captureSlog(t)
	defer restore()

	assert.NotPanics(t, func() {
		runTriggerInstallationRoleBackfill(ctx, s, nil)
	})
	assert.Contains(t, buf.String(), "pass did not complete; will retry next boot")

	done, err := IsMigrationComplete(ctx, s, MigrationTriggerInstallationAgentRoleBackfill)
	require.NoError(t, err)
	assert.False(t, done, "failed pass must leave completion marker unset for retry on next boot")
}
