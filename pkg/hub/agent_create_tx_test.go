// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installToggleCreateTxFault installs a createTxFaultStore wrapper on srv via
// installStoreFault and returns an atomic flag that enables (true) or disables
// (false) fault injection without reassigning srv.store mid-test.
func installToggleCreateTxFault(t *testing.T, srv *Server, cfg *createTxFaultStore) *atomic.Bool {
	t.Helper()
	var inject atomic.Bool
	installStoreFault(t, srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
		faulty := cfg.wrap(inner)
		return &hubstorefakes.HookStore{
			Store: inner,
			OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
				if inject.Load() {
					return faulty.WithTx(ctx, fn)
				}
				return inner.WithTx(ctx, fn)
			},
			OnCreateMutationAudit: func(ctx context.Context, r *store.MutationAuditRecord) error {
				if inject.Load() {
					return faulty.CreateMutationAudit(ctx, r)
				}
				return inner.CreateMutationAudit(ctx, r)
			},
			OnCreateNotificationSubscription: func(ctx context.Context, sub *store.NotificationSubscription) error {
				if inject.Load() {
					return faulty.CreateNotificationSubscription(ctx, sub)
				}
				return inner.CreateNotificationSubscription(ctx, sub)
			},
		}
	})
	return &inject
}

// An injected failure of the create's audit write rolls back the whole
// create: no agent row, no edge, no subscription.
func TestCreateAuditFailureRollsBack(t *testing.T) {
	f := newUATCreateFixture(t, "audit-rollback")
	real := f.store
	inject := installToggleCreateTxFault(t, f.srv, &createTxFaultStore{auditErrFor: mutationTypeAgentDelegation})
	inject.Store(true)

	rec := f.create(t, authUser(f.creator), CreateAgentRequest{Name: "audit-rollback", Notify: true})
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assertCreateWroteNothing(t, real, f.proj.ID, "audit-rollback", f.creator.ID)

	// Control: the same create without the fault writes the audit record
	// in the transaction, attributed to the creator.
	inject.Store(false)
	agent, _ := f.createdAgent(t, f.create(t, authUser(f.creator), CreateAgentRequest{Name: "audit-rollback"}), "audit-rollback")
	audits := agentAudits(t, real, mutationTypeAgentDelegation, agent.ID)
	require.Len(t, audits, 1)
	assert.Equal(t, "allow", audits[0].CanDelegateResult)
	assert.Equal(t, f.creator.ID, audits[0].ActorPrincipalID)
}

// An injected failure of the notification subscription write rolls back
// the whole create: no agent row, no edge, no audit record.
func TestCreateSubscriptionFailureRollsBack(t *testing.T) {
	f := newUATCreateFixture(t, "sub-rollback")
	real := f.store
	inject := installToggleCreateTxFault(t, f.srv, &createTxFaultStore{subErr: errors.New("injected subscription write fault")})
	inject.Store(true)

	rec := f.create(t, authUser(f.creator), CreateAgentRequest{Name: "sub-rollback", Notify: true})
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assertCreateWroteNothing(t, real, f.proj.ID, "sub-rollback", f.creator.ID)

	// Control: without the fault the subscription commits with the agent.
	inject.Store(false)
	agent, _ := f.createdAgent(t, f.create(t, authUser(f.creator), CreateAgentRequest{Name: "sub-rollback", Notify: true}), "sub-rollback")
	subs, err := real.GetNotificationSubscriptionsByProject(context.Background(), f.proj.ID)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	assert.Equal(t, agent.ID, subs[0].AgentID)
	assert.Equal(t, f.creator.ID, subs[0].SubscriberID)
	assert.Len(t, agentAudits(t, real, mutationTypeAgentDelegation, agent.ID), 1)
}

// A dispatch failure after the create committed calls the broker delete,
// deletes the agent, deactivates its edge with cause create_compensation
// and writes agent_create_dispatch_failed referencing the create's audit
// record. The child's minted token yields no further authority.
func TestDispatchFailureCompensates(t *testing.T) {
	f := newChainFixture(t, "chain-dispatch")
	parent, _ := f.sessionParent(t, "chain-dispatch-p")
	f.client.returnErr = errors.New("broker unavailable")
	f.client.deleteCalled = false

	rec := f.createAsParent(t, f.agentToken(t, parent.ID), CreateAgentRequest{Name: "chain-dispatch-c"})
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	assert.True(t, f.client.deleteCalled, "broker delete called for the dispatched create")
	_, err := f.store.GetAgentBySlug(context.Background(), f.proj.ID, "chain-dispatch-c")
	require.ErrorIs(t, err, store.ErrNotFound, "no agent row")
	assert.Empty(t, agentDelegatorEdges(t, f.store, parent.ID), "no active edge from the parent")

	require.NotNil(t, f.client.lastCreateReq)
	childID := f.client.lastCreateReq.ID
	require.NotEmpty(t, childID)
	sum := assertCompensated(t, f.store, childID)
	assert.Contains(t, sum.Error, "broker unavailable")
	assert.Equal(t, createStageDispatch, sum.Stage)

	// The token minted for the failed create gives nothing.
	childToken := f.client.lastCreateReq.AgentToken
	require.NotEmpty(t, childToken)
	f.client.returnErr = nil
	rec = f.createAsParent(t, childToken, CreateAgentRequest{Name: "chain-dispatch-gc"})
	assert.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	_, err = f.store.GetAgentBySlug(context.Background(), f.proj.ID, "chain-dispatch-gc")
	assert.ErrorIs(t, err, store.ErrNotFound, "no grandchild row")

	claims := f.mint().tokenClaims(t, childToken)
	refresh := httptest.NewRecorder()
	f.srv.handleAgentTokenRefresh(refresh, buildAgentRefreshRequest(childID, claims, ""), childID)
	assert.NotEqual(t, http.StatusOK, refresh.Code, refresh.Body.String())
	_, _, err = f.srv.authzService.SourceEffectCeiling(context.Background(), &agentIdentityWrapper{AgentTokenClaims: claims})
	assert.ErrorIs(t, err, authz.ErrProvenanceChain)
}

// A session create whose dispatch fails is compensated the same way, and
// the response keeps the dispatch failure's own status.
func TestSessionDispatchFailureCompensates(t *testing.T) {
	f := newUATCreateFixture(t, "sess-dispatch")
	client := f.withDispatcher(t)
	client.returnErr = errors.New("broker unavailable")

	rec := f.create(t, authUser(f.creator), CreateAgentRequest{Name: "sess-dispatch", Notify: true})
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.NotNil(t, client.lastCreateReq)
	sum := assertCompensated(t, f.store, client.lastCreateReq.ID)
	assert.Equal(t, createStageDispatch, sum.Stage)
	assert.Empty(t, activeEdgesFor(t, f.store, client.lastCreateReq.ID))
	subs, err := f.store.GetNotificationSubscriptionsByProject(context.Background(), f.proj.ID)
	require.NoError(t, err)
	assert.Empty(t, subs, "the compensation removes the notification subscription")
}

// assertCompensationFailureResponse asserts a 500 whose correlation ID is
// requestID and returns the single ERROR record logged for agentID, which
// carries the same correlation ID.
func assertCompensationFailureResponse(t *testing.T, rec *httptest.ResponseRecorder, logs []compensationFailureLog, requestID, agentID string) compensationFailureLog {
	t.Helper()
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	var body ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, ErrCodeInternalError, body.Error.Code)
	assert.Equal(t, requestID, body.Error.Details["correlation_id"], "the 500 body carries the request ID as its correlation ID")
	require.Len(t, logs, 1, "one ERROR record for the failed compensation")
	assert.Equal(t, agentID, logs[0].AgentID)
	assert.Equal(t, requestID, logs[0].CorrelationID, "the ERROR record carries the same correlation ID")
	require.NotEmpty(t, logs[0].OpID)
	return logs[0]
}

// When the compensation transaction and every fallback attempt fail on the
// edge deactivation, the response is a 500 carrying the request ID as its
// correlation ID, and the fallback row delete rolls back with the
// deactivation: the row is kept in phase error together with its active
// edge.
func TestDispatchCompensationFailureReportsCorrelationID(t *testing.T) {
	f := newUATCreateFixture(t, "comp-fail")
	client := f.withDispatcher(t)
	client.returnErr = errors.New("broker unavailable")
	real := f.store
	installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
		return (&createTxFaultStore{deactErr: errors.New("injected deactivation fault")}).wrap(inner)
	})

	rec, logs := f.createWithRequestID(t, "req-comp-fail", CreateAgentRequest{Name: "comp-fail"})
	require.NotNil(t, client.lastCreateReq)
	agentID := client.lastCreateReq.ID
	assertCompensationFailureResponse(t, rec, logs, "req-comp-fail", agentID)

	row, err := real.GetAgent(context.Background(), agentID)
	require.NoError(t, err, "the row is kept when the deactivation in its delete transaction fails")
	assert.True(t, row.DeletedAt.IsZero())
	assert.Equal(t, string(state.PhaseError), row.Phase)
	assert.Equal(t, createRowRemoveFailedMessage, row.Message)
	assert.Empty(t, agentAudits(t, real, mutationTypeAgentCreateDispatchFailed, agentID),
		"the failed compensation wrote no record")
	edges := activeEdgesFor(t, real, agentID)
	require.Len(t, edges, 1, "the kept row keeps its active edge")
	assert.Equal(t, agentID, edges[0].DelegateID)
}

// When the compensation transaction fails on its audit insert, the fallback
// removes the agent row and, in the same transaction, deactivates the edge
// with cause create_compensation under the op ID the ERROR record names.
func TestDispatchCompensationAuditFailureDeactivatesEdge(t *testing.T) {
	f := newUATCreateFixture(t, "comp-audit-fail")
	client := f.withDispatcher(t)
	client.returnErr = errors.New("broker unavailable")
	real := f.store
	installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
		return (&createTxFaultStore{auditErrFor: mutationTypeAgentCreateDispatchFailed}).wrap(inner)
	})

	rec, logs := f.createWithRequestID(t, "req-comp-audit-fail", CreateAgentRequest{Name: "comp-audit-fail"})
	require.NotNil(t, client.lastCreateReq)
	agentID := client.lastCreateReq.ID
	logged := assertCompensationFailureResponse(t, rec, logs, "req-comp-audit-fail", agentID)

	ctx := context.Background()
	_, err := real.GetAgent(ctx, agentID)
	assert.ErrorIs(t, err, store.ErrNotFound, "the fallback removes the agent row")
	assert.Empty(t, agentAudits(t, real, mutationTypeAgentCreateDispatchFailed, agentID))
	assert.Empty(t, activeEdgesFor(t, real, agentID), "the fallback deactivates the edge")
	n, err := real.ReactivateDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, agentID,
		store.EdgeDeactivationCreateCompensation, logged.OpID)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "one edge deactivated with cause create_compensation under the logged op ID")
}

// When the compensation transaction and the fallback row delete both fail,
// the agent row keeps its active edge: the fallback deactivates the edge
// only in the transaction that removes the row.
func TestDispatchCompensationDeleteFailureKeepsRowAndEdge(t *testing.T) {
	f := newUATCreateFixture(t, "comp-delete-fail")
	client := f.withDispatcher(t)
	client.returnErr = errors.New("broker unavailable")
	real := f.store
	installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
		return (&createTxFaultStore{
			auditErrFor:    mutationTypeAgentCreateDispatchFailed,
			outerDeleteErr: errors.New("injected agent delete fault"),
		}).wrap(inner)
	})

	rec, logs := f.createWithRequestID(t, "req-comp-delete-fail", CreateAgentRequest{Name: "comp-delete-fail"})
	require.NotNil(t, client.lastCreateReq)
	agentID := client.lastCreateReq.ID
	assertCompensationFailureResponse(t, rec, logs, "req-comp-delete-fail", agentID)

	row, err := real.GetAgent(context.Background(), agentID)
	require.NoError(t, err, "the row survives the failed delete")
	assert.True(t, row.DeletedAt.IsZero())
	assert.Len(t, activeEdgesFor(t, real, agentID), 1, "the surviving row keeps its active edge")
}

// A second compensation of the same create changes nothing and writes no
// second audit record. The row is gone, so the conditional row delete
// (createRowHeldCheck) reports it as owned by a delete
// (errCreateRowDeleteHeld) rather than succeeding.
func TestCompensateAgentCreateIsIdempotent(t *testing.T) {
	f := newUATCreateFixture(t, "comp-twice")
	f.srv.SetDispatcher(nil)
	agent, _ := f.createdAgent(t, f.create(t, authUser(f.creator), CreateAgentRequest{Name: "comp-twice"}), "comp-twice")
	created := agentAudits(t, f.store, mutationTypeAgentDelegation, agent.ID)
	require.Len(t, created, 1)

	ctx := context.Background()
	c := createCompensation{Agent: agent, OriginalAuditID: created[0].ID, Stage: createStageDispatch, Cause: errors.New("broker unavailable")}
	require.NoError(t, f.srv.compensateAgentCreate(ctx, c))
	require.ErrorIs(t, f.srv.compensateAgentCreate(ctx, c), errCreateRowDeleteHeld,
		"a second compensation finds the row gone and writes nothing")

	sum := assertCompensated(t, f.store, agent.ID)
	assert.Equal(t, createStageDispatch, sum.Stage)
	assert.Len(t, agentAudits(t, f.store, mutationTypeAgentCreateDispatchFailed, agent.ID), 1,
		"exactly one compensation record")
}

// truncateAuditText never splits a multi-byte character.
func TestTruncateAuditTextKeepsRuneBoundary(t *testing.T) {
	s := "abé世" // a, b, 2-byte é, 3-byte 世: 7 bytes
	require.Len(t, s, 7)
	for max, want := range map[int]string{
		1: "a",
		2: "ab",
		3: "ab",
		4: "abé",
		5: "abé",
		6: "abé",
		7: s,
		9: s,
	} {
		got := truncateAuditText(s, max)
		assert.Equal(t, want, got, "max %d", max)
		assert.True(t, utf8.ValidString(got), "max %d", max)
		assert.LessOrEqual(t, len(got), max, "max %d", max)
	}
}

// With no dispatcher the agent stays created, with its edge and its audit
// record.
func TestNoDispatcherLeavesCreatedAgent(t *testing.T) {
	f := newUATCreateFixture(t, "no-disp")
	f.srv.SetDispatcher(nil)

	agent, edge := f.createdAgent(t, f.create(t, authUser(f.creator), CreateAgentRequest{Name: "no-disp"}), "no-disp")
	assert.Equal(t, string(state.PhaseCreated), agent.Phase)
	assert.True(t, edge.Active)
	assert.Len(t, agentAudits(t, f.store, mutationTypeAgentDelegation, agent.ID), 1)
	assert.Empty(t, agentAudits(t, f.store, mutationTypeAgentCreateDispatchFailed, agent.ID))
}

// commitAgentCreate refuses an incomplete write before touching the store.
func TestCommitAgentCreateRejectsIncompleteWrite(t *testing.T) {
	f := newUATCreateFixture(t, "incomplete")
	ctx := context.Background()
	prov := store.AuthorityProvenance{ProvenanceVersion: 1}
	full := func() agentCreateWrite {
		return agentCreateWrite{
			Provenance: prov,
			Agent:      &store.Agent{Slug: "incomplete", Name: "incomplete", ProjectID: f.proj.ID},
			Slug:       "incomplete",
			Edge:       &store.DelegationEdge{},
			Audit:      &store.MutationAuditRecord{MutationType: mutationTypeAgentDelegation},
		}
	}
	for name, mutate := range map[string]func(*agentCreateWrite){
		"no agent":        func(w *agentCreateWrite) { w.Agent = nil },
		"no edge":         func(w *agentCreateWrite) { w.Edge = nil },
		"no audit":        func(w *agentCreateWrite) { w.Audit = nil },
		"zero provenance": func(w *agentCreateWrite) { w.Provenance = store.AuthorityProvenance{} },
	} {
		t.Run(name, func(t *testing.T) {
			w := full()
			mutate(&w)
			assert.ErrorIs(t, f.srv.commitAgentCreate(ctx, w), errAgentCreateWriteInvalid)
		})
	}
	_, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "incomplete")
	assert.ErrorIs(t, err, store.ErrNotFound)
}
