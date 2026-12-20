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

package delegate

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type testUserIdent struct {
	id   string
	role string
}

func (u testUserIdent) ID() string          { return u.id }
func (u testUserIdent) Type() string        { return "user" }
func (u testUserIdent) Name() string        { return u.id }
func (u testUserIdent) Email() string       { return u.id + "@example.com" }
func (u testUserIdent) DisplayName() string { return u.id }
func (u testUserIdent) Role() string        { return u.role }
func (u testUserIdent) ClientType() string  { return "web" }

type testDelegateDeps struct {
	st            store.Store
	experimentOn  bool
	allowSend     bool
	authzFn       func(ctx context.Context, caller principal.Identity, target *store.Agent) (bool, string)
	dispatchFn    func(ctx context.Context, storeMsg *store.Message, target *store.Agent, msg *messages.StructuredMessage) error
	dispatchCount atomic.Int32
	auditCount    atomic.Int32
}

func (d *testDelegateDeps) Store() store.Store                                  { return d.st }
func (d *testDelegateDeps) ExperimentEnabled(_ string) bool                     { return d.experimentOn }
func (d *testDelegateDeps) CallerIdentity(_ context.Context) principal.Identity { return nil }
func (d *testDelegateDeps) RequireSessionCredential(_ http.ResponseWriter, _ context.Context) bool {
	return true
}
func (d *testDelegateDeps) AllowHumanSend(_ http.ResponseWriter, _ string) bool { return d.allowSend }
func (d *testDelegateDeps) AllowHumanSendCheck(_ string) bool                   { return d.allowSend }
func (d *testDelegateDeps) AuthorizeCallerToAgent(ctx context.Context, caller principal.Identity, target *store.Agent) (bool, string) {
	if d.authzFn != nil {
		return d.authzFn(ctx, caller, target)
	}
	return true, ""
}
func (d *testDelegateDeps) AuthorizeOwnerStandingForAgent(_ context.Context, _ *store.User, _ *store.Agent) (bool, string) {
	return true, ""
}
func (d *testDelegateDeps) DispatchToAgent(ctx context.Context, storeMsg *store.Message, target *store.Agent, msg *messages.StructuredMessage) error {
	d.dispatchCount.Add(1)
	if d.dispatchFn != nil {
		return d.dispatchFn(ctx, storeMsg, target, msg)
	}
	return nil
}
func (d *testDelegateDeps) RecordAudit(_ context.Context, _, _, _, _, _ string, _ map[string]any) {
	d.auditCount.Add(1)
}
func (d *testDelegateDeps) PublishReplyWake(_ string, _ ReplyWakeEvent) {}

func newTestDelegateStore(t *testing.T) store.Store {
	t.Helper()
	client := enttest.NewClient(t)
	return entadapter.NewCompositeStore(client)
}

func seedUserProjectAgent(t *testing.T, st store.Store, userID, projSlug, agentSlug string) (*store.User, *store.Project, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          userID,
		Email:       userID + "@example.com",
		DisplayName: "User " + userID[:8],
		Status:      store.UserStatusActive,
		Role:        "member",
	}
	require.NoError(t, st.CreateUser(ctx, u))

	p := &store.Project{
		ID:   uuid.NewString(),
		Name: projSlug,
		Slug: projSlug,
	}
	require.NoError(t, st.CreateProject(ctx, p))

	ag := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        agentSlug,
		Name:        agentSlug,
		ProjectID:   p.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	return u, p, ag
}

func TestSendMessage_PersistentIdempotencyConcurrencyAndRestartReconcile(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	_, _, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "build-alpha")
	_, _, agentB := seedUserProjectAgent(t, st, bobID, "proj-beta", "build-beta")

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	h := NewHandlers(deps)
	alice := testUserIdent{id: aliceID, role: "member"}
	bob := testUserIdent{id: bobID, role: "member"}

	// 1. Concurrent retries with the same (owner, requestID, target, body) ->
	//    exactly 1 winning creation and 1 dispatch.
	const workers = 6
	var wg sync.WaitGroup
	results := make([]*SendResult, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = h.SendMessage(ctx, SendInput{
				Caller:    alice,
				AgentID:   agentA.ID,
				Message:   "check build status",
				RequestID: "req-shared-1",
			})
		}(i)
	}
	wg.Wait()

	var firstMsgID string
	for i := range workers {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		if firstMsgID == "" {
			firstMsgID = results[i].MessageID
		}
		assert.Equal(t, firstMsgID, results[i].MessageID)
	}
	assert.Equal(t, int32(1), deps.dispatchCount.Load(), "only the winning creation may dispatch")

	// 2. Conflicting reuse of the same requestID with a different body or target -> rejected.
	_, err := h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   "different body",
		RequestID: "req-shared-1",
	})
	assert.ErrorIs(t, err, ErrRequestConflict)

	_, err = h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentB.ID,
		Message:   "check build status",
		RequestID: "req-shared-1",
	})
	assert.ErrorIs(t, err, ErrRequestConflict)

	// 3. Different owner using the same requestID succeeds independently (owner-scoped).
	bobRes, err := h.SendMessage(ctx, SendInput{
		Caller:    bob,
		AgentID:   agentB.ID,
		Message:   "bob message",
		RequestID: "req-shared-1",
	})
	require.NoError(t, err)
	assert.NotEqual(t, firstMsgID, bobRes.MessageID)
	assert.Equal(t, int32(2), deps.dispatchCount.Load())

	// 4. Fresh Handlers instance against the same DB (simulating restart) reconciles
	//    via both ReconcileSend and SendMessage retry with zero extra dispatches.
	freshDeps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	freshH := NewHandlers(freshDeps)

	rec, err := freshH.ReconcileSend(ctx, alice, "req-shared-1")
	require.NoError(t, err)
	assert.Equal(t, firstMsgID, rec.MessageID)
	assert.Equal(t, "sent", rec.Status)
	assert.True(t, rec.Reconciled)

	retryRes, err := freshH.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   "check build status",
		RequestID: "req-shared-1",
	})
	require.NoError(t, err)
	assert.Equal(t, firstMsgID, retryRes.MessageID)
	assert.True(t, retryRes.Reconciled)
	assert.Equal(t, int32(0), freshDeps.dispatchCount.Load(), "reconciled retry must never re-dispatch")
}

func TestResolveAuthorizedTarget_DeniedAmbiguousAndNoCrossProjectLeak(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, _, agRed := seedUserProjectAgent(t, st, aliceID, "red", "builder")
	_, pBlue, agBlue := seedUserProjectAgent(t, st, uuid.NewString(), "blue", "builder")
	_, _, agSecret := seedUserProjectAgent(t, st, uuid.NewString(), "secret-proj", "secret-agent")

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			return target.ID == agRed.ID || target.ID == agBlue.ID, "denied"
		},
	}
	h := NewHandlers(deps)
	alice := testUserIdent{id: aliceID, role: "member"}

	// Ambiguous without project hint.
	res, err := h.ResolveAuthorizedTarget(ctx, alice, "builder", "")
	require.NoError(t, err)
	assert.True(t, res.Ambiguous)
	assert.Len(t, res.Candidates, 2)

	// Disambiguated with project hint.
	res, err = h.ResolveAuthorizedTarget(ctx, alice, "builder", pBlue.Slug)
	require.NoError(t, err)
	require.NotNil(t, res.Target)
	assert.Equal(t, agBlue.ID, res.Target.Agent.ID)

	// Unauthorized target fails closed identically to non-existent target (no existence leak).
	deniedExisting, err := h.ResolveAuthorizedTarget(ctx, alice, agSecret.Slug, "secret-proj")
	require.NoError(t, err)
	deniedMissing, err := h.ResolveAuthorizedTarget(ctx, alice, "no-such-agent", "no-such-proj")
	require.NoError(t, err)
	assert.True(t, deniedExisting.Denied)
	assert.True(t, deniedMissing.Denied)
	assert.Equal(t, deniedExisting.Reason, deniedMissing.Reason)
}

func TestListAuthorizedAgents_PaginatesBeyondFirstPage(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, proj, oldestAuthorized := seedUserProjectAgent(t, st, aliceID, "proj-paged", "oldest-authorized")

	// Seed an unauthorized agent also older than the 200-row first page, plus
	// 210 newer agents so oldestAuthorized falls past the first page boundary.
	oldestUnauthorized := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "oldest-unauthorized",
		Name:        "oldest-unauthorized",
		ProjectID:   proj.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, st.CreateAgent(ctx, oldestUnauthorized))

	for i := range 210 {
		ag := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "filler-" + uuid.NewString()[:8],
			Name:        "filler",
			ProjectID:   proj.ID,
			MessageMode: store.MessageModeDirect,
		}
		if i%2 == 0 {
			ag.Slug = "filler-even-" + uuid.NewString()[:8]
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
	}

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
		authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
			return target.ID == oldestAuthorized.ID, "denied"
		},
	}
	h := NewHandlers(deps)
	alice := testUserIdent{id: aliceID, role: "member"}

	listed, err := h.ListAuthorizedAgents(ctx, alice)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, oldestAuthorized.ID, listed[0].Agent.ID)

	resolved, err := h.ResolveAuthorizedTarget(ctx, alice, oldestAuthorized.Slug, proj.Slug)
	require.NoError(t, err)
	require.NotNil(t, resolved.Target)
	assert.Equal(t, oldestAuthorized.ID, resolved.Target.Agent.ID)

	denied, err := h.ResolveAuthorizedTarget(ctx, alice, oldestUnauthorized.Slug, proj.Slug)
	require.NoError(t, err)
	assert.True(t, denied.Denied)
	assert.Nil(t, denied.Target)
}

func TestListAuthorizedAgents_ScanCapExceededFailsClosed(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, proj, ag1 := seedUserProjectAgent(t, st, aliceID, "proj-cap", "builder")
	for range 5 {
		ag := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "extra-" + uuid.NewString()[:8],
			Name:        "extra",
			ProjectID:   proj.ID,
			MessageMode: store.MessageModeDirect,
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
	}

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	h := NewHandlers(deps)
	h.agentPageSize = 2
	h.maxAgentScanRows = 4
	alice := testUserIdent{id: aliceID, role: "member"}

	listed, err := h.ListAuthorizedAgents(ctx, alice)
	assert.ErrorIs(t, err, ErrAuthorizedAgentScanTruncated)
	assert.Nil(t, listed)

	resolved, err := h.ResolveAuthorizedTarget(ctx, alice, ag1.Slug, proj.Slug)
	assert.ErrorIs(t, err, ErrAuthorizedAgentScanTruncated)
	assert.Nil(t, resolved)
	assert.Equal(t, int32(0), deps.dispatchCount.Load(), "truncated scan must fail closed with zero dispatch")
}
