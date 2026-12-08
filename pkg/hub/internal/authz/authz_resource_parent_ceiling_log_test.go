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

package authz

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type parentCeilingLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type parentCeilingLogCapture struct {
	mu      sync.Mutex
	records []parentCeilingLogRecord
}

func (c *parentCeilingLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *parentCeilingLogCapture) Handle(_ context.Context, r slog.Record) error {
	rec := parentCeilingLogRecord{level: r.Level, msg: r.Message, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		return true
	})
	c.mu.Lock()
	c.records = append(c.records, rec)
	c.mu.Unlock()
	return nil
}

func (c *parentCeilingLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *parentCeilingLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *parentCeilingLogCapture) recordsAt(level slog.Level) []parentCeilingLogRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []parentCeilingLogRecord
	for _, r := range c.records {
		if r.level == level {
			out = append(out, r)
		}
	}
	return out
}

type parentCeilingTestAgent struct {
	id        string
	projectID string
}

func (a parentCeilingTestAgent) ID() string                              { return a.id }
func (a parentCeilingTestAgent) Type() string                            { return "agent" }
func (a parentCeilingTestAgent) ProjectID() string                       { return a.projectID }
func (a parentCeilingTestAgent) Scopes() []principal.AgentTokenScope     { return nil }
func (a parentCeilingTestAgent) HasScope(principal.AgentTokenScope) bool { return false }
func (a parentCeilingTestAgent) Ancestry() []string                      { return nil }
func (a parentCeilingTestAgent) OriginUserID() string                    { return "" }
func (a parentCeilingTestAgent) TokenID() string                         { return "" }

type parentCeilingTestIdentities struct {
	withStoreStubIdentities
}

func (parentCeilingTestIdentities) StoredAgent(ag *store.Agent) principal.AgentIdentity {
	if ag == nil {
		return nil
	}
	return parentCeilingTestAgent{id: ag.ID, projectID: ag.ProjectID}
}

func TestDecideStoredAgentServiceAccountUse_StoreFaultLogging(t *testing.T) {
	agent := &store.Agent{ID: "agent-1", ProjectID: "proj-1"}
	sa := &store.GCPServiceAccount{ID: "sa-1", Scope: "project", ScopeID: "proj-1"}

	newService := func(st store.Store, cap *parentCeilingLogCapture) *AuthzService {
		seams := noOpTestSeams()
		seams.Identities = parentCeilingTestIdentities{}
		return NewAuthzServiceWithSeams(st, slog.New(cap), seams, AuthzWiring{})
	}

	t.Run("cancelled principal resolution logs no WARN and counts stopped check", func(t *testing.T) {
		cap := &parentCeilingLogCapture{}
		st := &hubstorefakes.HookStore{
			OnGetEffectiveGroupsForAgent: func(ctx context.Context, _ string) ([]string, error) {
				return nil, ctx.Err()
			},
		}
		svc := newService(st, cap)

		reqCtx, cancel := context.WithCancel(context.Background())
		ctx, note := WithAuthzStoppedNote(reqCtx)
		require.NotNil(t, note)
		cancel()

		dec := svc.DecideStoredAgentServiceAccountUse(ctx, agent, sa)
		assert.False(t, dec.Allowed)
		assert.Equal(t, DenyCauseResolutionError, dec.DenyCause)
		assert.Equal(t, "principal resolution error (fail-closed)", dec.Reason)

		assert.Empty(t, cap.recordsAt(slog.LevelWarn), "cancelled parent-ceiling check must not log WARN")
		assert.Equal(t, 1, note.Count())
		assert.Equal(t, "stored_agent_use_principals", note.FirstSite())
		assert.Equal(t, "canceled", note.Class())

		debugs := cap.recordsAt(slog.LevelDebug)
		require.Len(t, debugs, 1)
		assert.Equal(t, "authorization check stopped after the request context ended", debugs[0].msg)
		assert.Equal(t, "stored_agent_use_principals", debugs[0].attrs["site"])
		assert.Equal(t, agent.ID, debugs[0].attrs["principal_id"])
	})

	t.Run("cancelled access-constraint load logs no WARN and counts stopped check", func(t *testing.T) {
		cap := &parentCeilingLogCapture{}
		reqCtx, cancel := context.WithCancel(context.Background())
		ctx, note := WithAuthzStoppedNote(reqCtx)
		require.NotNil(t, note)

		st := &hubstorefakes.HookStore{
			OnGetEffectiveGroupsForAgent: func(context.Context, string) ([]string, error) {
				return nil, nil
			},
			OnListAccessConstraints: func(ctx context.Context, _, _ int) ([]*store.AccessConstraint, error) {
				// Simulate the request context cancelling after principal
				// resolution succeeds and while loading access constraints.
				cancel()
				return nil, ctx.Err()
			},
		}
		svc := newService(st, cap)

		dec := svc.DecideStoredAgentServiceAccountUse(ctx, agent, sa)
		assert.False(t, dec.Allowed)
		assert.Equal(t, DenyCauseResolutionError, dec.DenyCause)
		assert.Equal(t, ReasonStoredAgentConstraintLoadError, dec.Reason)

		assert.Empty(t, cap.recordsAt(slog.LevelWarn), "cancelled parent-ceiling check must not log WARN")
		assert.Equal(t, 1, note.Count())
		assert.Equal(t, "stored_agent_use_access_constraints", note.FirstSite())
		assert.Equal(t, "canceled", note.Class())

		debugs := cap.recordsAt(slog.LevelDebug)
		require.Len(t, debugs, 1)
		assert.Equal(t, "authorization check stopped after the request context ended", debugs[0].msg)
		assert.Equal(t, "stored_agent_use_access_constraints", debugs[0].attrs["site"])
	})

	t.Run("live store fault on principal resolution still logs WARN and fails closed", func(t *testing.T) {
		cap := &parentCeilingLogCapture{}
		storeErr := errors.New("db unavailable")
		st := &hubstorefakes.HookStore{
			OnGetEffectiveGroupsForAgent: func(context.Context, string) ([]string, error) {
				return nil, storeErr
			},
		}
		svc := newService(st, cap)

		ctx, note := WithAuthzStoppedNote(context.Background())
		require.NotNil(t, note)

		dec := svc.DecideStoredAgentServiceAccountUse(ctx, agent, sa)
		assert.False(t, dec.Allowed)
		assert.Equal(t, DenyCauseResolutionError, dec.DenyCause)
		assert.Equal(t, "principal resolution error (fail-closed)", dec.Reason)

		assert.Equal(t, 0, note.Count())
		warns := cap.recordsAt(slog.LevelWarn)
		require.Len(t, warns, 1)
		assert.Equal(t, "stored-agent use: failed to resolve authorization principals (fail-closed)", warns[0].msg)
		assert.Equal(t, agent.ID, warns[0].attrs["principal_id"])
		assert.Contains(t, warns[0].attrs["error"], storeErr.Error())
	})

	t.Run("live store fault on access-constraint load still logs WARN and fails closed", func(t *testing.T) {
		cap := &parentCeilingLogCapture{}
		storeErr := errors.New("db unavailable")
		st := &hubstorefakes.HookStore{
			OnGetEffectiveGroupsForAgent: func(context.Context, string) ([]string, error) {
				return nil, nil
			},
			OnListAccessConstraints: func(context.Context, int, int) ([]*store.AccessConstraint, error) {
				return nil, storeErr
			},
		}
		svc := newService(st, cap)

		ctx, note := WithAuthzStoppedNote(context.Background())
		require.NotNil(t, note)

		dec := svc.DecideStoredAgentServiceAccountUse(ctx, agent, sa)
		assert.False(t, dec.Allowed)
		assert.Equal(t, DenyCauseResolutionError, dec.DenyCause)
		assert.Equal(t, ReasonStoredAgentConstraintLoadError, dec.Reason)

		assert.Equal(t, 0, note.Count())
		warns := cap.recordsAt(slog.LevelWarn)
		require.Len(t, warns, 1)
		assert.Equal(t, "stored-agent use: failed to load access constraints (fail-closed)", warns[0].msg)
		assert.Contains(t, warns[0].attrs["error"], storeErr.Error())
	})
}
