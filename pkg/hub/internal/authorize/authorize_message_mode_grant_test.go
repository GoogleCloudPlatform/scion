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

package authorize

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mmgStubDeps struct {
	AuthorizeServiceDeps
	st store.Store
}

func (d mmgStubDeps) Store() store.Store { return d.st }

type mmgStubStore struct {
	store.Store
	agents map[string]*store.Agent
}

func (m *mmgStubStore) GetAgent(_ context.Context, id string) (*store.Agent, error) {
	if ag, ok := m.agents[id]; ok {
		return ag, nil
	}
	return nil, store.ErrNotFound
}

type mmgStubAgentIdentity struct {
	id        string
	projectID string
	scopes    []principal.AgentTokenScope
}

var _ principal.AgentIdentity = mmgStubAgentIdentity{}

func (a mmgStubAgentIdentity) ID() string                          { return a.id }
func (a mmgStubAgentIdentity) Type() string                        { return "agent" }
func (a mmgStubAgentIdentity) ProjectID() string                   { return a.projectID }
func (a mmgStubAgentIdentity) Scopes() []principal.AgentTokenScope { return a.scopes }
func (a mmgStubAgentIdentity) Ancestry() []string                  { return nil }
func (a mmgStubAgentIdentity) OriginUserID() string                { return "" }
func (a mmgStubAgentIdentity) TokenID() string                     { return "" }
func (a mmgStubAgentIdentity) HasScope(s principal.AgentTokenScope) bool {
	for _, sc := range a.scopes {
		if sc == s {
			return true
		}
	}
	return false
}

type mmgStubIdentity struct {
	id  string
	typ string
}

func (s mmgStubIdentity) ID() string   { return s.id }
func (s mmgStubIdentity) Type() string { return s.typ }

func TestMessageModeRankOrdering(t *testing.T) {
	ordered := []string{
		store.MessageModeNone,
		store.MessageModeOwner,
		store.MessageModeDirect,
		store.MessageModeTree,
		store.MessageModeProject,
		store.MessageModeHub,
	}
	assert.Equal(t, ordered, store.MessageModes())
	for i := 0; i < len(ordered)-1; i++ {
		assert.Less(t, store.MessageModeRank(ordered[i]), store.MessageModeRank(ordered[i+1]),
			"expected %s < %s", ordered[i], ordered[i+1])
	}
	assert.Equal(t, -1, store.MessageModeRank(""))
	assert.Equal(t, -1, store.MessageModeRank("bogus"))
}

func TestIsModeIncrease(t *testing.T) {
	modes := store.MessageModes()
	for i, cur := range modes {
		for j, target := range modes {
			want := j > i
			assert.Equal(t, want, IsModeIncrease(cur, target),
				"IsModeIncrease(%q, %q)", cur, target)
		}
	}
	// Unknown/empty current or target fails closed (true).
	assert.True(t, IsModeIncrease("", store.MessageModeNone))
	assert.True(t, IsModeIncrease("unknown", store.MessageModeNone))
	assert.True(t, IsModeIncrease(store.MessageModeHub, "unknown"))
	assert.True(t, IsModeIncrease(store.MessageModeHub, ""))
}

func TestAuthorizeMessageModeGrant_MonotonicCeilingMatrix(t *testing.T) {
	const projectID = "proj-1"
	modes := store.MessageModes()
	agents := make(map[string]*store.Agent, len(modes))
	for _, m := range modes {
		id := "agent-" + m
		agents[id] = &store.Agent{
			ID:          id,
			ProjectID:   projectID,
			MessageMode: m,
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(agentrole.AgentRoleFull),
			},
		}
	}
	st := &mmgStubStore{agents: agents}
	svc := NewAuthorizeService(mmgStubDeps{st: st})

	ctx := context.Background()
	for i, callerMode := range modes {
		callerIdent := mmgStubAgentIdentity{
			id:        "agent-" + callerMode,
			projectID: projectID,
			scopes:    agentrole.ScopesForRole(agentrole.AgentRoleFull),
		}
		for j, targetMode := range modes {
			dec := svc.AuthorizeMessageModeGrant(ctx, callerIdent, projectID, targetMode)
			wantAllowed := j <= i
			assert.Equal(t, wantAllowed, dec.Allowed,
				"caller=%s target=%s reason=%s", callerMode, targetMode, dec.Reason)
		}
	}
}

func TestAuthorizeMessageModeGrant_FailClosedAndHumanRules(t *testing.T) {
	const projectID = "proj-1"
	st := &mmgStubStore{
		agents: map[string]*store.Agent{
			"agent-invalid-mode": {
				ID:          "agent-invalid-mode",
				ProjectID:   projectID,
				MessageMode: "",
				AppliedConfig: &store.AgentAppliedConfig{
					AgentRole: string(agentrole.AgentRoleFull),
				},
			},
			"agent-baseline-hub": {
				ID:          "agent-baseline-hub",
				ProjectID:   projectID,
				MessageMode: store.MessageModeHub,
				AppliedConfig: &store.AgentAppliedConfig{
					AgentRole: string(agentrole.AgentRoleBaseline),
				},
			},
			"agent-full-project": {
				ID:          "agent-full-project",
				ProjectID:   projectID,
				MessageMode: store.MessageModeProject,
				AppliedConfig: &store.AgentAppliedConfig{
					AgentRole: string(agentrole.AgentRoleFull),
				},
			},
		},
	}
	svc := NewAuthorizeService(mmgStubDeps{st: st})
	ctx := context.Background()

	// Nil and typed-nil actor denied for all modes.
	var typedNilUser *principal.AuthenticatedUser
	for _, m := range store.MessageModes() {
		dec := svc.AuthorizeMessageModeGrant(ctx, nil, projectID, m)
		assert.False(t, dec.Allowed, "nil actor must be denied for mode %s", m)
		dec = svc.AuthorizeMessageModeGrant(ctx, typedNilUser, projectID, m)
		assert.False(t, dec.Allowed, "typed-nil actor must be denied for mode %s", m)
	}

	// Invalid resolvedMode denied even for human caller.
	human := principal.NewAuthenticatedUser("u-1", "u@test.com", "User", store.UserRoleMember, "api")
	dec := svc.AuthorizeMessageModeGrant(ctx, human, projectID, "invalid")
	assert.False(t, dec.Allowed)

	// Human caller allowed for all valid modes.
	for _, m := range store.MessageModes() {
		dec := svc.AuthorizeMessageModeGrant(ctx, human, projectID, m)
		assert.True(t, dec.Allowed, "human caller should be allowed for %s: %s", m, dec.Reason)
	}

	// Project-scoped UAT allowed for non-hub modes, denied for hub.
	projUAT := principal.NewScopedUserIdentity(human, projectID, []string{"agent:set_message_mode"})
	for _, m := range store.MessageModes() {
		dec := svc.AuthorizeMessageModeGrant(ctx, projUAT, projectID, m)
		if m == store.MessageModeHub {
			assert.False(t, dec.Allowed, "project-scoped UAT must be denied hub mode")
		} else {
			assert.True(t, dec.Allowed, "project-scoped UAT should be allowed %s: %s", m, dec.Reason)
		}
	}

	// Hub-scoped UAT allowed for all modes including hub.
	hubUAT := principal.NewScopedUserIdentityWithBoundary(
		human,
		principal.TokenBoundary{Kind: principal.BoundaryKindHub},
		[]string{"agent:set_message_mode"},
		"",
		permissions.FrozenPermissionCeiling{},
	)
	dec = svc.AuthorizeMessageModeGrant(ctx, hubUAT, projectID, store.MessageModeHub)
	assert.True(t, dec.Allowed, "hub-scoped UAT should be allowed hub mode: %s", dec.Reason)

	// Agent with empty/invalid stored mode fails closed even for none.
	invalidIdent := mmgStubAgentIdentity{id: "agent-invalid-mode", projectID: projectID, scopes: agentrole.ScopesForRole(agentrole.AgentRoleFull)}
	dec = svc.AuthorizeMessageModeGrant(ctx, invalidIdent, projectID, store.MessageModeNone)
	assert.False(t, dec.Allowed)

	// Missing caller record fails closed even for none.
	missingIdent := mmgStubAgentIdentity{id: "agent-missing", projectID: projectID, scopes: agentrole.ScopesForRole(agentrole.AgentRoleFull)}
	dec = svc.AuthorizeMessageModeGrant(ctx, missingIdent, projectID, store.MessageModeNone)
	assert.False(t, dec.Allowed)

	// Cross-project caller denied even for same/lower mode.
	crossIdent := mmgStubAgentIdentity{id: "agent-full-project", projectID: "other-proj", scopes: agentrole.ScopesForRole(agentrole.AgentRoleFull)}
	dec = svc.AuthorizeMessageModeGrant(ctx, crossIdent, projectID, store.MessageModeOwner)
	assert.False(t, dec.Allowed)

	// Baseline/hub agent still denied granting hub mode.
	baseHubIdent := mmgStubAgentIdentity{id: "agent-baseline-hub", projectID: projectID, scopes: agentrole.ScopesForRole(agentrole.AgentRoleBaseline)}
	dec = svc.AuthorizeMessageModeGrant(ctx, baseHubIdent, projectID, store.MessageModeHub)
	assert.False(t, dec.Allowed)

	// Unknown identity type denied.
	dec = svc.AuthorizeMessageModeGrant(ctx, mmgStubIdentity{id: "b-1", typ: "broker"}, projectID, store.MessageModeProject)
	require.False(t, dec.Allowed)
}
