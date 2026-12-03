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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func openRCRFFileStore(t *testing.T, dbPath string) (*entadapter.CompositeStore, *sql.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", dbPath)
	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	cs := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = cs.Close() })
	require.NoError(t, cs.Migrate(context.Background()))

	rawDB, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	return cs, rawDB
}

func snapshotRCRFRawRows(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	require.NoError(t, err)

	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		parts := make([]string, len(cols))
		for i, c := range cols {
			if vals[i].Valid {
				parts[i] = c + "=" + vals[i].String
			} else {
				parts[i] = c + "=<NULL>"
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	require.NoError(t, rows.Err())
	return out
}

func rcrfChainPolicy(projectID, name, mode, expr, onFailed string, onFailedReasons map[string]string) *store.MessagePolicy {
	return &store.MessagePolicy{
		ProjectID:       projectID,
		Name:            name,
		Enabled:         true,
		Mode:            mode,
		Scope:           store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		OnFailed:        onFailed,
		OnFailedReasons: onFailedReasons,
		Chain: &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{
					ID:      "v1",
					Role:    store.MessagePolicyStepRoleViolation,
					Dialect: store.MessagePolicyStepDialectCEL,
					Expr:    expr,
				},
			},
			RejectReason: "Blocked by " + name,
		},
	}
}

func rcrfSeedMessagingActors(t *testing.T, s store.Store) (*store.Project, *store.User, *store.User, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	reconcileBuiltInRoles(ctx, s)
	proj := &store.Project{ID: uuid.NewString(), Name: "rcrf-proj", Slug: "rcrf-proj-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))

	owner := &store.User{
		ID: uuid.NewString(), Email: "rcrf-owner@example.com", DisplayName: "RCRF Owner",
		Role: store.UserRoleMember, Status: "active", Created: time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)
	createTestUserWithProjectRole(t, s, owner.ID, owner.Email, proj.ID, store.ProjectRoleOwner)

	alice := &store.User{
		ID: uuid.NewString(), Email: "rcrf-alice@example.com", DisplayName: "RCRF Alice",
		Role: store.UserRoleMember, Status: "active", Created: time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	ensureHubMembership(ctx, s, alice.ID)
	bindProjectMember(t, s, proj.ID, alice.ID)

	sender := &store.Agent{
		ID: uuid.NewString(), Slug: "rcrf-sender", Name: "rcrf-sender",
		ProjectID: proj.ID, OwnerID: owner.ID, CreatedBy: owner.ID, Phase: "running",
	}
	require.NoError(t, s.CreateAgent(ctx, sender))
	seedRecordedDelegationEdge(t, s, "user", owner.ID, "agent", sender.ID, store.RoleScopeProject, proj.ID, string(AgentRoleBaseline))
	return proj, owner, alice, sender
}

func rcrfSendOutbound(t *testing.T, srv *Server, sender *store.Agent, recipientUserID, body string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(OutboundMessageRequest{
		Recipient: "user:" + recipientUserID,
		Msg:       body,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+sender.ID+"/outbound-message", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	ident := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: sender.ID},
		ProjectID: sender.ProjectID,
		Scopes:    []AgentTokenScope{ScopeAgentNotify},
	}}
	req = req.WithContext(contextWithIdentity(req.Context(), ident))
	rr := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(rr, req, sender.ID)
	return rr
}

// TestRCRF_StartupDeletionMigration_AndByteIdentity verifies Hub startup
// activation auditing on a post-R-D chain-only DB:
//   - all retained chain rows survive byte-identically;
//   - persisted experiments hub_settings row is untouched (byte-identical);
//   - D-3 activation audits are written once + marker committed;
//   - second Hub startup is a clean no-op (zero new audits).
func TestRCRF_StartupDeletionMigration_AndByteIdentity(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rcrf-startup.db")
	cs, rawDB := openRCRFFileStore(t, dbPath)

	// Persist hub.message_policies=true, hub.message_policy_chains=false.
	expDoc := json.RawMessage(`{"overrides":{"hub.message_policies":true,"hub.message_policy_chains":false}}`)
	_, err := cs.UpsertHubSetting(ctx, "experiments", expDoc, "admin@example.com", -1, "managed")
	require.NoError(t, err)

	proj, _, _, _ := rcrfSeedMessagingActors(t, cs)

	polChain := rcrfChainPolicy(proj.ID, "a-chain-ordinary", store.MessagePolicyModeEnforce, `message.body.contains("BLOCK")`, store.MessagePolicyOutcomeReject, nil)
	require.NoError(t, cs.CreateMessagePolicy(ctx, polChain))

	polRecreated := rcrfChainPolicy(proj.ID, "c-recreated", store.MessagePolicyModeShadow, `message.body.contains("WARN")`, store.MessagePolicyOutcomeAdmit, nil)
	require.NoError(t, cs.CreateMessagePolicy(ctx, polRecreated))

	const policySQL = `SELECT id, project_id, name, description, enabled, mode, scope, system_one_refs, chain, on_uncertain, on_failed, on_failed_reasons, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name ASC`
	const expSQL = `SELECT id, section, value, revision, updated_by, origin, create_time, update_time FROM hub_settings WHERE section = 'experiments'`

	beforeChains := snapshotRCRFRawRows(t, rawDB, policySQL)
	beforeExp := snapshotRCRFRawRows(t, rawDB, expSQL)
	require.Len(t, beforeChains, 2)
	require.Len(t, beforeExp, 1)

	// Start Hub #1 -> runs runMessagePolicyStartupCleanup before gate init/routes.
	srv1, err := New(testServerConfig(), cs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv1.Shutdown(context.Background()) })
	assert.False(t, srv1.messagePolicyStartupFailed())

	afterChains := snapshotRCRFRawRows(t, rawDB, policySQL)
	afterExp := snapshotRCRFRawRows(t, rawDB, expSQL)
	assert.Equal(t, beforeChains, afterChains, "retained chain rows must be byte-identical")
	assert.Equal(t, beforeExp, afterExp, "persisted experiments row must be byte-identical")

	// 2 content-free flag_fold_activated audits (one per retained chain row).
	_, actTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, actTotal)

	// Start Hub #2 on the same DB -> clean no-op (zero new audits).
	srv2, err := New(testServerConfig(), cs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv2.Shutdown(context.Background()) })
	assert.False(t, srv2.messagePolicyStartupFailed())

	_, actTotal2, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, actTotal2)
}

// TestRCRF_DowngradeWriteRegressions_AndMixedVersionChainUnsupported verifies
// L2: the defensive runtime guard when an in-memory store.MessagePolicy has
// Chain == nil (which cannot be stored post-R-D due to chain NOT NULL) still
// flows through evaluateOriginMessagePolicies without being skipped, increments
// legacyRowsUnsupportedCount, and resolves pre-run as failed/chain_unsupported
// through on_failed (reject under on_failed=reject, admit under on_failed=admit).
func TestRCRF_DowngradeWriteRegressions_AndMixedVersionChainUnsupported(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rcrf-nil-chain-guard.db")
	cs, _ := openRCRFFileStore(t, dbPath)
	proj, _, alice, sender := rcrfSeedMessagingActors(t, cs)

	srv1, err := New(testServerConfig(), cs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv1.Shutdown(context.Background()) })
	waitUserScopedDataSweep(t, srv1)

	var activePolicies []store.MessagePolicy
	_, fault := installStoreFault(t, srv1, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListMessagePolicies: func(_ context.Context, _ store.MessagePolicyFilter, _ store.ListOptions) (*store.ListResult[store.MessagePolicy], error) {
				items := make([]store.MessagePolicy, len(activePolicies))
				copy(items, activePolicies)
				return &store.ListResult[store.MessagePolicy]{
					Items:      items,
					TotalCount: len(items),
				}, nil
			},
		}
	})
	fault.Arm()
	setServerExperimentDefault(t, srv1, experiments.MessagePolicies, true)
	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv1.SetWebChatStore(wcs)

	// 1. In-memory pol.Chain == nil with on_failed=reject -> 422 rejected (never skipped),
	//    legacyRowsUnsupportedCount increments to 1, decision recorded as failed/chain_unsupported.
	nilReject := store.MessagePolicy{
		ID:        uuid.NewString(),
		ProjectID: proj.ID,
		Name:      "inmem-nil-chain-reject",
		Enabled:   true,
		Mode:      store.MessagePolicyModeEnforce,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		OnFailed:  store.MessagePolicyOutcomeReject,
		Revision:  1,
	}
	activePolicies = []store.MessagePolicy{nilReject}

	rr1 := rcrfSendOutbound(t, srv1, sender, alice.ID, "hello nil-chain reject")
	require.Equal(t, http.StatusUnprocessableEntity, rr1.Code, rr1.Body.String())
	assert.Equal(t, int64(1), srv1.messagePolicyGate.legacyRowsUnsupportedCount.Load())

	decList1, err := cs.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: proj.ID,
		PolicyID:  nilReject.ID,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, decList1.Items, 1)
	assert.Equal(t, messagepolicy.ClassFailed, decList1.Items[0].Class)
	assert.Equal(t, messagepolicy.ReasonChainUnsupported, decList1.Items[0].CELErrorReason)
	assert.Equal(t, store.MessagePolicyActionRejected, decList1.Items[0].Action)

	// 2. In-memory pol.Chain == nil with on_failed=admit -> 200 admitted (never skipped),
	//    legacyRowsUnsupportedCount increments to 2, decision recorded as failed/chain_unsupported.
	nilAdmit := store.MessagePolicy{
		ID:        uuid.NewString(),
		ProjectID: proj.ID,
		Name:      "inmem-nil-chain-admit",
		Enabled:   true,
		Mode:      store.MessagePolicyModeEnforce,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		OnFailed:  store.MessagePolicyOutcomeAdmit,
		Revision:  1,
	}
	activePolicies = []store.MessagePolicy{nilAdmit}

	rr2 := rcrfSendOutbound(t, srv1, sender, alice.ID, "hello nil-chain admit")
	require.Equal(t, http.StatusOK, rr2.Code, rr2.Body.String())
	assert.Equal(t, int64(2), srv1.messagePolicyGate.legacyRowsUnsupportedCount.Load())

	decList2, err := cs.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: proj.ID,
		PolicyID:  nilAdmit.ID,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, decList2.Items, 1)
	assert.Equal(t, messagepolicy.ClassFailed, decList2.Items[0].Class)
	assert.Equal(t, messagepolicy.ReasonChainUnsupported, decList2.Items[0].CELErrorReason)
	assert.Equal(t, store.MessagePolicyActionAdmitted, decList2.Items[0].Action)
}

// stopMessagePolicyStartupRetryForTest cancels and joins the background
// startup-cleanup retry goroutine in tests so tests can restart it with a
// shortened backoff without calling Server.Shutdown. Production shutdown stops
// the retry loop inside Server.stopMessagePolicyGate.
func stopMessagePolicyStartupRetryForTest(srv *Server) {
	rt := &srv.messagePolicyGate
	rt.mu.Lock()
	cancel := rt.startupRetryCancel
	rt.startupRetryCancel = nil
	rt.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	rt.startupRetryWG.Wait()
}

// TestRCRF_StartupFailure_FailClosedDispatch_AndBackgroundRetry verifies all 4
// required fail-closed & retry invariants from arch-policy-chain e6a3a153 for
// an activation-audit fault (legacy deletion moved into entc.AutoMigrate in R-D):
//  1. Hub STARTS (New returns nil), health reports degraded, error counter > 0;
//  2. policies ON + fault -> 503 message_policy_gate_unavailable & zero deliveries;
//  3. policies OFF + fault -> 200 delivered while health still reports degraded;
//  4. policies turned ON while failing -> 503 message_policy_gate_unavailable;
//  5. retry succeeds -> startupFailed clears, /readyz 200, dispatch resumes.
func TestRCRF_StartupFailure_FailClosedDispatch_AndBackgroundRetry(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rcrf-failclosed-activation-audit.db")
	cs, _ := openRCRFFileStore(t, dbPath)
	proj, _, alice, sender := rcrfSeedMessagingActors(t, cs)

	require.NoError(t, cs.CreateMessagePolicy(ctx, rcrfChainPolicy(
		proj.ID, "chain-row-activation-audit", store.MessagePolicyModeEnforce,
		`message.body.contains("BLOCKME")`, store.MessagePolicyOutcomeReject, nil,
	)))

	var failOn atomic.Bool
	failOn.Store(true)
	cs.SetBeforeActivationAuditCommitHookForTest(func(context.Context) error {
		if failOn.Load() {
			return errors.New("injected activation_audit_fault")
		}
		return nil
	})

	// Start Hub: MUST NOT return an error even though startup cleanup fails.
	srv, err := New(testServerConfig(), cs)
	require.NoError(t, err, "Hub must start even when message-policy startup cleanup fails")
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	// Speed up retry loop for deterministic testing: stop default 5s loop and restart with 25ms backoff.
	stopMessagePolicyStartupRetryForTest(srv)
	srv.messagePolicyGate.startupRetryInitial = 25 * time.Millisecond
	srv.messagePolicyGate.startupRetryMax = 50 * time.Millisecond
	srv.startMessagePolicyStartupRetryLoop()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	assert.True(t, srv.messagePolicyStartupFailed())
	assert.GreaterOrEqual(t, srv.messagePolicyGate.startupCleanupErrCount.Load(), int64(1))
	health := srv.GetHealthInfo(ctx)
	assert.Contains(t, health.Checks[messagePolicyStartupCheckKey], "degraded")

	type dmRowSnap struct {
		ConversationKey string
		ParticipantID   string
		PeerID          string
		LastMessageID   string
	}
	snapshotDMRows := func() []dmRowSnap {
		rows, qErr := db.Query(`SELECT conversation_key, participant_id, peer_id, COALESCE(last_message_id, '') FROM webchat_dm ORDER BY participant_id, conversation_key`)
		require.NoError(t, qErr)
		defer func() { _ = rows.Close() }()
		var out []dmRowSnap
		for rows.Next() {
			var r dmRowSnap
			require.NoError(t, rows.Scan(&r.ConversationKey, &r.ParticipantID, &r.PeerID, &r.LastMessageID))
			out = append(out, r)
		}
		require.NoError(t, rows.Err())
		return out
	}
	snapshotThreadCount := func() int {
		var n int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_thread`).Scan(&n))
		return n
	}
	listInboxMsgs := func() []store.Message {
		msgs, lErr := cs.ListMessages(ctx, store.MessageFilter{SenderID: sender.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, lErr)
		return msgs.Items
	}

	// (a) Baseline snapshot before any send: 0 inbox messages, 0 webchat_dm rows, 0 webchat_thread rows.
	baselineMsgs := listInboxMsgs()
	baselineDMs := snapshotDMRows()
	baselineThreads := snapshotThreadCount()
	require.Empty(t, baselineMsgs, "baseline must have 0 inbox messages")
	require.Empty(t, baselineDMs, "baseline must have 0 webchat_dm rows")
	require.Equal(t, 0, baselineThreads, "baseline must have 0 webchat_thread rows")

	// (1) Policies ON + fault -> 503 message_policy_gate_unavailable, zero deliveries,
	//     while /readyz stays HTTP 200 with non-failing degraded detail (R1 / arch e6a3a153 #1).
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, true)
	rr1 := rcrfSendOutbound(t, srv, sender, alice.ID, "blocked by startup fault")
	require.Equal(t, http.StatusServiceUnavailable, rr1.Code, rr1.Body.String())
	assert.Contains(t, rr1.Body.String(), messagePolicyGateUnavailableCode)
	// (b) Post-503 snapshot equals baseline (direct zero-persistence proof).
	assert.Equal(t, baselineMsgs, listInboxMsgs(), "503 fail-closed must persist zero messages to inbox")
	assert.Equal(t, baselineDMs, snapshotDMRows(), "503 fail-closed must persist zero webchat_dm rows")
	assert.Equal(t, baselineThreads, snapshotThreadCount(), "503 fail-closed must persist zero webchat_thread rows")

	readyRR := httptest.NewRecorder()
	srv.handleReadyz(readyRR, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, readyRR.Code, "/readyz must stay 200 while gated dispatch 503s")
	var readyBody map[string]any
	require.NoError(t, json.Unmarshal(readyRR.Body.Bytes(), &readyBody))
	assert.Equal(t, "ready", readyBody["status"])
	assert.Contains(t, readyBody["degraded"], messagePolicyGateUnavailableCode)

	// (2) Policies OFF + fault -> delivered (200), health still reports degraded.
	// ensureDMRegistered (pkg/hub/webchat/webchannel.go:243-270) upserts two
	// webchat_dm rows per DM conversation — one per participant (sender + alice)
	// sharing a single conversation_key.
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, false)
	rr2 := rcrfSendOutbound(t, srv, sender, alice.ID, "delivered while policies off")
	require.Equal(t, http.StatusOK, rr2.Code, rr2.Body.String())
	// (c) Post-policies-OFF snapshot: attribute inbox message + both participant rows.
	msgsAfterOff := listInboxMsgs()
	require.Len(t, msgsAfterOff, 1, "policies OFF must deliver exactly 1 message to inbox")
	assert.Equal(t, "delivered while policies off", msgsAfterOff[0].Msg, "persisted inbox message must be the policies-OFF send, not the refused 503 send")
	dmAfterOff := snapshotDMRows()
	require.Len(t, dmAfterOff, 2, "policies OFF must create two webchat_dm participant rows (one per side)")
	assert.Equal(t, dmAfterOff[0].ConversationKey, dmAfterOff[1].ConversationKey, "both webchat_dm participant rows must share one conversation_key")
	assert.NotEmpty(t, dmAfterOff[0].ConversationKey)
	assert.ElementsMatch(t, [][2]string{
		{sender.ID, alice.ID},
		{alice.ID, sender.ID},
	}, [][2]string{
		{dmAfterOff[0].ParticipantID, dmAfterOff[0].PeerID},
		{dmAfterOff[1].ParticipantID, dmAfterOff[1].PeerID},
	}, "webchat_dm rows must correspond to {(sender, alice), (alice, sender)}")
	// O-a: both participant webchat_dm rows point to the delivered inbox message ID.
	assert.Equal(t, msgsAfterOff[0].ID, dmAfterOff[0].LastMessageID, "webchat_dm[0].last_message_id must equal delivered message ID")
	assert.Equal(t, msgsAfterOff[0].ID, dmAfterOff[1].LastMessageID, "webchat_dm[1].last_message_id must equal delivered message ID")
	assert.Equal(t, baselineThreads, snapshotThreadCount(), "DM send must not touch webchat_thread")
	healthOff := srv.GetHealthInfo(ctx)
	assert.Contains(t, healthOff.Checks[messagePolicyStartupCheckKey], "degraded")

	// (3) Policies turned ON while failing -> 503 immediately, zero new deliveries.
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, true)
	rr3 := rcrfSendOutbound(t, srv, sender, alice.ID, "blocked when re-enabled")
	require.Equal(t, http.StatusServiceUnavailable, rr3.Code, rr3.Body.String())
	assert.Contains(t, rr3.Body.String(), messagePolicyGateUnavailableCode)
	// Post-re-enable 503 snapshot: exact same inbox message ID and exact same webchat_dm row set.
	msgsAfterReenable := listInboxMsgs()
	require.Len(t, msgsAfterReenable, 1, "re-enabled 503 fail-closed must persist zero additional messages")
	assert.Equal(t, msgsAfterOff[0].ID, msgsAfterReenable[0].ID, "inbox message ID must be unchanged after re-enabled 503")
	assert.Equal(t, dmAfterOff, snapshotDMRows(), "webchat_dm row set must be unchanged after re-enabled 503")
	assert.Equal(t, baselineThreads, snapshotThreadCount(), "webchat_thread must be unchanged after re-enabled 503")

	// (4) Clear fault -> background retry succeeds, clears startupFailed, dispatch resumes.
	failOn.Store(false)
	require.Eventually(t, func() bool {
		return !srv.messagePolicyStartupFailed()
	}, 3*time.Second, 15*time.Millisecond, "background retry must clear startupFailed")

	healthOK := srv.GetHealthInfo(ctx)
	assert.NotContains(t, healthOK.Checks, messagePolicyStartupCheckKey)

	readyOK := httptest.NewRecorder()
	srv.handleReadyz(readyOK, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, readyOK.Code)
	var readyOKBody map[string]any
	require.NoError(t, json.Unmarshal(readyOK.Body.Bytes(), &readyOKBody))
	assert.Equal(t, "ready", readyOKBody["status"])
	assert.NotContains(t, readyOKBody, "degraded")

	// Clean message admitted (200), violating message rejected (422) by the active chain policy.
	rrOK := rcrfSendOutbound(t, srv, sender, alice.ID, "clean message after recovery")
	require.Equal(t, http.StatusOK, rrOK.Code, rrOK.Body.String())
	rrRej := rcrfSendOutbound(t, srv, sender, alice.ID, "contains BLOCKME after recovery")
	require.Equal(t, http.StatusUnprocessableEntity, rrRej.Code, rrRej.Body.String())
}

// TestRCRF_StartupCleanupTimeout_HubStartsAndRetries verifies O2 + T-nit:
// when startup activation audit blocks past srv.messagePolicyGate.startupCleanupTimeout
// (instance-scoped, no package-level mutable state), runMessagePolicyStartupCleanup
// still returns promptly, records startupFailed + error counter, fails gated
// dispatch closed with 503 (zero deliveries), keeps /readyz 200 with degraded
// detail, and arms the background retry loop which recovers once unblocked.
func TestRCRF_StartupCleanupTimeout_HubStartsAndRetries(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rcrf-startup-timeout.db")
	cs, _ := openRCRFFileStore(t, dbPath)
	proj, _, alice, sender := rcrfSeedMessagingActors(t, cs)

	require.NoError(t, cs.CreateMessagePolicy(ctx, rcrfChainPolicy(
		proj.ID, "timeout-chain-row", store.MessagePolicyModeEnforce,
		`false`, store.MessagePolicyOutcomeReject, nil,
	)))

	srv, err := New(testServerConfig(), cs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	// Reset the flag-fold marker so runMessagePolicyStartupCleanup exercises the
	// activation-audit transaction under the instance-scoped timeout.
	require.NoError(t, cs.DeleteHubSetting(ctx, store.HubSettingsMessagePolicyFlagFoldSection))
	srv.messagePolicyGate.startupCleanupTimeout = 100 * time.Millisecond

	var blockOn atomic.Bool
	blockOn.Store(true)
	cs.SetBeforeActivationAuditCommitHookForTest(func(hookCtx context.Context) error {
		if blockOn.Load() {
			<-hookCtx.Done()
			return hookCtx.Err()
		}
		return nil
	})

	start := time.Now()
	srv.runMessagePolicyStartupCleanup(ctx)
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 3*time.Second, "runMessagePolicyStartupCleanup must not hang past startupCleanupTimeout")

	// Speed up background retry loop for deterministic recovery.
	stopMessagePolicyStartupRetryForTest(srv)
	srv.messagePolicyGate.startupRetryInitial = 25 * time.Millisecond
	srv.messagePolicyGate.startupRetryMax = 50 * time.Millisecond
	srv.startMessagePolicyStartupRetryLoop()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, true)

	assert.True(t, srv.messagePolicyStartupFailed())
	assert.GreaterOrEqual(t, srv.messagePolicyGate.startupCleanupErrCount.Load(), int64(1))

	// Gated dispatch fails closed with 503 and zero persisted messages; /readyz stays 200.
	rr := rcrfSendOutbound(t, srv, sender, alice.ID, "blocked while timed out")
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), messagePolicyGateUnavailableCode)

	msgs, err := cs.ListMessages(ctx, store.MessageFilter{SenderID: sender.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, msgs.Items, "503 after timeout must persist zero messages")

	readyRR := httptest.NewRecorder()
	srv.handleReadyz(readyRR, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, readyRR.Code)

	// Unblock hook -> retry succeeds, clears startupFailed, and dispatch resumes.
	blockOn.Store(false)
	require.Eventually(t, func() bool {
		return !srv.messagePolicyStartupFailed()
	}, 3*time.Second, 15*time.Millisecond, "background retry must recover after timeout unblocks")

	rrOK := rcrfSendOutbound(t, srv, sender, alice.ID, "delivered after timeout recovery")
	require.Equal(t, http.StatusOK, rrOK.Code, rrOK.Body.String())
}

// TestRCRF_StartupRetryStopsOnShutdown verifies that Server.Shutdown stops the
// background startup-cleanup retry goroutine via stopMessagePolicyGate and no
// further cleanup attempts occur after Shutdown returns.
func TestRCRF_StartupRetryStopsOnShutdown(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rcrf-retry-shutdown.db")
	cs, _ := openRCRFFileStore(t, dbPath)
	proj, _, _, _ := rcrfSeedMessagingActors(t, cs)

	require.NoError(t, cs.CreateMessagePolicy(ctx, rcrfChainPolicy(
		proj.ID, "shutdown-chain-row", store.MessagePolicyModeEnforce,
		`true`, store.MessagePolicyOutcomeReject, nil,
	)))

	var attempts atomic.Int64
	cs.SetBeforeActivationAuditCommitHookForTest(func(context.Context) error {
		attempts.Add(1)
		return errors.New("persistent cleanup fault")
	})

	srv, err := New(testServerConfig(), cs)
	require.NoError(t, err)

	// Tighten backoff so retries fire rapidly before Shutdown.
	stopMessagePolicyStartupRetryForTest(srv)
	srv.messagePolicyGate.startupRetryInitial = 15 * time.Millisecond
	srv.messagePolicyGate.startupRetryMax = 20 * time.Millisecond
	srv.startMessagePolicyStartupRetryLoop()

	require.Eventually(t, func() bool {
		return attempts.Load() >= 2
	}, 2*time.Second, 10*time.Millisecond, "retry loop must be actively attempting before Shutdown")

	require.NoError(t, srv.Shutdown(ctx))
	afterShutdown := attempts.Load()

	// Wait longer than several retry intervals and verify zero attempts occur after Shutdown.
	time.Sleep(120 * time.Millisecond)
	assert.Equal(t, afterShutdown, attempts.Load(), "background retry loop must not run after Server.Shutdown")
}

// TestRCRF_ChainDisabledRetired_RefusedOnWrites_HistoricalDecisionRenders
// verifies D3:
//   - POST with on_failed_reasons["chain_disabled"] -> 400 validation_error;
//   - PATCH adding chain_disabled -> 400 validation_error (no longer tolerated post-R-D);
//   - A pre-R-D historical message_policy_decisions row with
//     cel_error_reason="chain_disabled" still renders cleanly on GET .../decisions.
func TestRCRF_ChainDisabledRetired_RefusedOnWrites_HistoricalDecisionRenders(t *testing.T) {
	f := newMPHFixture(t, true)
	ctx := context.Background()
	base := f.basePath()

	// 1. POST with chain_disabled -> 400 validation_error.
	badCreate := mphValidCreateBody("new-with-retired-key")
	badCreate.OnFailedReasons = map[string]string{
		messagepolicy.ReasonChainDisabled: store.MessagePolicyOutcomeReject,
	}
	rec := mphSessionDo(t, f.srv, f.owner, http.MethodPost, base, badCreate)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeValidationError)
	assert.Contains(t, rec.Body.String(), "on_failed_reasons")

	// 2. PATCH adding chain_disabled on an existing chain policy -> 400 validation_error.
	stored := rcrfChainPolicy(f.project, "active-chain-policy", store.MessagePolicyModeEnforce, `message.body.contains("FORBIDDEN")`, store.MessagePolicyOutcomeAdmit, nil)
	require.NoError(t, f.s.CreateMessagePolicy(ctx, stored))

	badReasons := map[string]string{
		messagepolicy.ReasonChainDisabled: store.MessagePolicyOutcomeReject,
	}
	patchRec := mphSessionDo(t, f.srv, f.owner, http.MethodPatch, base+"/"+stored.ID, PatchMessagePolicyRequest{
		OnFailedReasons: &badReasons,
	})
	require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
	assert.Contains(t, patchRec.Body.String(), ErrCodeValidationError)
	assert.Contains(t, patchRec.Body.String(), "on_failed_reasons")

	// 3. Pre-R-D historical decision row with cel_error_reason="chain_disabled" renders cleanly on GET .../decisions.
	histDec := &store.MessagePolicyDecision{
		ProjectID:      f.project,
		PolicyID:       stored.ID,
		PolicyName:     stored.Name,
		PolicyRevision: 1,
		Mode:           store.MessagePolicyModeEnforce,
		Surface:        store.MessagePolicySurfaceAgentToUser,
		Class:          messagepolicy.ClassFailed,
		Action:         store.MessagePolicyActionRejected,
		CELErrorReason: messagepolicy.ReasonChainDisabled,
	}
	require.NoError(t, f.s.CreateMessagePolicyDecision(ctx, histDec))

	decRec := mphSessionDo(t, f.srv, f.owner, http.MethodGet, base+"/"+stored.ID+"/decisions", nil)
	require.Equal(t, http.StatusOK, decRec.Code, decRec.Body.String())
	var decResp ListMessagePolicyDecisionsResponse
	require.NoError(t, json.Unmarshal(decRec.Body.Bytes(), &decResp))
	require.Len(t, decResp.Decisions, 1)
	assert.Equal(t, messagepolicy.ReasonChainDisabled, decResp.Decisions[0].CELErrorReason)
	assert.Equal(t, messagepolicy.ClassFailed, decResp.Decisions[0].Class)
}

// TestRCRF_SupportedDowngradeHarness verifies post-R-D startup idempotence:
//   - persisted experiments hub_settings row is preserved byte-identically;
//   - retained chain rows survive byte-identically across restarts;
//   - D-3 activation audits are emitted once (total stays 2 across restarts).
func TestRCRF_SupportedDowngradeHarness(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rcrf-restart-idempotence.db")
	cs, rawDB := openRCRFFileStore(t, dbPath)

	expDoc := json.RawMessage(`{"overrides":{"hub.message_policies":true,"hub.message_policy_chains":false}}`)
	_, err := cs.UpsertHubSetting(ctx, "experiments", expDoc, "admin@example.com", -1, "managed")
	require.NoError(t, err)

	proj, _, _, _ := rcrfSeedMessagingActors(t, cs)

	polA := rcrfChainPolicy(proj.ID, "a-chain", store.MessagePolicyModeEnforce, `true`, store.MessagePolicyOutcomeReject, nil)
	polB := rcrfChainPolicy(proj.ID, "b-chain", store.MessagePolicyModeEnforce, `message.body.contains("BAD")`, store.MessagePolicyOutcomeReject, nil)
	require.NoError(t, cs.CreateMessagePolicy(ctx, polA))
	require.NoError(t, cs.CreateMessagePolicy(ctx, polB))

	const expSQL = `SELECT id, section, value, revision, updated_by, origin, create_time, update_time FROM hub_settings WHERE section = 'experiments'`
	const chainRowsSQL = `SELECT id, project_id, name, description, enabled, mode, scope, system_one_refs, on_uncertain, on_failed, on_failed_reasons, chain, revision, created_by, updated_by, created_at, updated_at FROM message_policies ORDER BY name`
	beforeExp := snapshotRCRFRawRows(t, rawDB, expSQL)
	beforeChainRows := snapshotRCRFRawRows(t, rawDB, chainRowsSQL)
	require.Len(t, beforeChainRows, 2)

	srvUp1, err := New(testServerConfig(), cs)
	require.NoError(t, err)
	require.NoError(t, srvUp1.Shutdown(ctx))

	assert.Equal(t, beforeExp, snapshotRCRFRawRows(t, rawDB, expSQL))
	assert.Equal(t, beforeChainRows, snapshotRCRFRawRows(t, rawDB, chainRowsSQL))

	// Restart -> marker persists, ZERO new activation audits emitted (total stays 2).
	srvUp2, err := New(testServerConfig(), cs)
	require.NoError(t, err)
	require.NoError(t, srvUp2.Shutdown(ctx))

	_, actTotal, err := cs.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: store.MutationTypeMessagePolicyFlagFoldActivated,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, actTotal, "restart must not emit duplicate activation audits")
}

// TestRCRF_LegacyRuntimeRemoved_ASTGuard verifies:
//  1. None of the deleted legacy runtime symbols exist or are called in non-test
//     files under pkg/messagepolicy and pkg/hub;
//  2. hub.New calls runMessagePolicyStartupCleanup before initMessagePolicyGate
//     and registerRoutes.
func TestRCRF_LegacyRuntimeRemoved_ASTGuard(t *testing.T) {
	forbidden := map[string]bool{
		"EvaluateViolation":                true,
		"EvaluatePolicy":                   true,
		"EvaluatePolicyTest":               true,
		"EvaluateLegacyCELChain":           true,
		"PlanSystemOneGroups":              true,
		"RunGroup":                         true,
		"RunGroupPlan":                     true,
		"MapLegacyToSteps":                 true,
		"NewCELEngine":                     true,
		"ViolationEnvironmentRef":          true,
		"IsRecipientIndependent":           true,
		"IsRecipientIndependentCached":     true,
		"evalPlannedSystemOnePolicies":     true,
		"evalOneMessagePolicyWithFacts":    true,
		"evalLegacyCELPolicyWithFacts":     true,
		"ChainLegacySentinelViolationRule": true,
		"ChainLegacySentinelRejectReason":  true,
		"DeleteLegacyMessagePolicies":      true,
		"IsRetiredFailureReason":           true,
	}

	inspectGoFile := func(fset *token.FileSet, path string) {
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, path)
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if forbidden[x.Name.Name] {
					t.Errorf("forbidden legacy runtime declaration %s in %s", x.Name.Name, path)
				}
			case *ast.SelectorExpr:
				if forbidden[x.Sel.Name] {
					t.Errorf("forbidden legacy runtime call %s in %s", x.Sel.Name, path)
				}
			}
			return true
		})
	}

	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs: pkg/hub and every area moved out of it.
	hubFiles, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	require.NotEmpty(t, hubFiles)
	hubFset := token.NewFileSet()
	for _, path := range hubFiles {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		inspectGoFile(hubFset, path)
	}

	mpDir := filepath.Join("..", "messagepolicy")
	// scan-coverage:exempt scans sibling package pkg/messagepolicy, not pkg/hub sources
	mpEntries, err := os.ReadDir(mpDir)
	require.NoError(t, err)
	mpFset := token.NewFileSet()
	for _, entry := range mpEntries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		inspectGoFile(mpFset, filepath.Join(mpDir, name))
	}

	// Verify startup ordering in pkg/hub/server.go: runMessagePolicyStartupCleanup
	// appears strictly before initMessagePolicyGate and registerRoutes inside New().
	fset := token.NewFileSet()
	srvFile, err := parser.ParseFile(fset, "server.go", nil, 0)
	require.NoError(t, err)
	var newFn *ast.FuncDecl
	for _, decl := range srvFile.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "New" {
			newFn = fd
			break
		}
	}
	require.NotNil(t, newFn, "hub.New must exist in server.go")

	var cleanupPos, gatePos, routesPos token.Pos
	ast.Inspect(newFn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "runMessagePolicyStartupCleanup":
			if cleanupPos == token.NoPos {
				cleanupPos = sel.Pos()
			}
		case "initMessagePolicyGate":
			if gatePos == token.NoPos {
				gatePos = sel.Pos()
			}
		case "registerRoutes":
			if routesPos == token.NoPos {
				routesPos = sel.Pos()
			}
		}
		return true
	})
	require.True(t, cleanupPos.IsValid(), "hub.New must call runMessagePolicyStartupCleanup")
	require.True(t, gatePos.IsValid(), "hub.New must call initMessagePolicyGate")
	require.True(t, routesPos.IsValid(), "hub.New must call registerRoutes")
	assert.Less(t, cleanupPos, gatePos, "runMessagePolicyStartupCleanup must run before initMessagePolicyGate")
	assert.Less(t, cleanupPos, routesPos, "runMessagePolicyStartupCleanup must run before registerRoutes")
}
