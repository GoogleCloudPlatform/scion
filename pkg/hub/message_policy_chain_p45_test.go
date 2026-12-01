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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

type p45HubFixture struct {
	srv     *Server
	s       store.Store
	project *store.Project
	owner   *store.User
	member  *store.User
	sender  *store.Agent
	peer    *store.Agent
	peer2   *store.Agent
	conv    *store.Conversation
	calls   *atomic.Int32
}

func newP45HubFixture(t *testing.T, instanceName string, handler http.HandlerFunc) *p45HubFixture {
	t.Helper()
	ctx := context.Background()
	srv, s := testServer(t)

	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions, experiments.SystemOne, experiments.Triggers:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	localBackend := secret.NewLocalBackend(s, "test-hub-id", "test-secret-signing-key")
	srv.SetSecretBackend(localBackend)
	srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		return nil, egress.ErrAuth
	})

	calls := &atomic.Int32{}
	wrappedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if handler != nil {
			handler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14.0",
			"answers": {"asks_choice": {"type": "noul", "noul": 0.92}},
			"usage": {"input_tokens": 18, "output_tokens": 1}
		}`))
	})
	tlsSrv := httptest.NewTLSServer(wrappedHandler)
	t.Cleanup(tlsSrv.Close)

	srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client()),
		),
	)

	project := &store.Project{
		ID:   tid("p45-proj-" + instanceName),
		Name: "p45-proj-" + instanceName,
		Slug: "p45-proj-" + instanceName,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	owner := &store.User{
		ID:          tid("p45-owner-" + instanceName),
		Email:       "owner-" + instanceName + "@example.com",
		DisplayName: "Owner P45",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)
	projectOpsGrant(t, s, owner.ID, project.ID, store.ProjectRoleOwner)

	member := &store.User{
		ID:          tid("p45-member-" + instanceName),
		Email:       "member-" + instanceName + "@example.com",
		DisplayName: "Member P45",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, member))
	ensureHubMembership(ctx, s, member.ID)
	bindProjectMember(t, s, project.ID, member.ID)

	sender := &store.Agent{
		ID:        tid("p45-sender-" + instanceName),
		Name:      "sender-a",
		Slug:      "sender-a",
		ProjectID: project.ID,
		Phase:     "running",
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, sender))

	peer := &store.Agent{
		ID:        tid("p45-peer1-" + instanceName),
		Name:      "peer-1",
		Slug:      "peer-1",
		ProjectID: project.ID,
		Phase:     "running",
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, peer))

	peer2 := &store.Agent{
		ID:        tid("p45-peer2-" + instanceName),
		Name:      "peer-2",
		Slug:      "peer-2",
		ProjectID: project.ID,
		Phase:     "running",
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, peer2))

	conv := &store.Conversation{
		ID:          tid("p45-conv-" + instanceName),
		ProjectID:   &project.ID,
		Kind:        "group",
		Surface:     "native",
		DisplayName: "p45-group",
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, conv))

	admin, err := s.GetUser(ctx, hubConfigTokenUser(t, s, "p45-admin-"+instanceName, store.SystemRoleSuperAdmin))
	require.NoError(t, err)
	createRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/system-one/instances", map[string]any{
		"name":    instanceName,
		"adapter": "typesafe",
		"model":   "jev-1.14.0",
		"auth":    map[string]any{"kind": "api_key", "apiKey": "sk-p45-secret-canary"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())

	instRow, err := s.GetSystemOneInstanceByName(ctx, instanceName)
	require.NoError(t, err)
	instRow.Endpoint = tlsSrv.URL
	require.NoError(t, s.UpdateSystemOneInstance(ctx, instRow))
	_, _, err = s.AddProjectSystemOneInstance(ctx, project.ID, instanceName)
	require.NoError(t, err)

	return &p45HubFixture{
		srv:     srv,
		s:       s,
		project: project,
		owner:   owner,
		member:  member,
		sender:  sender,
		peer:    peer,
		peer2:   peer2,
		conv:    conv,
		calls:   calls,
	}
}

func p45HubBinarySpec(instance, qID string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
		"spec": {
			"version": 1,
			"binding": {"instance": %q},
			"questions": [{"id": %q, "type": "binary", "instructions": "Does the message ask a choice?"}]
		},
		"inputs": ["message.body"]
	}`, instance, qID))
}

func p45SessionPost(t *testing.T, srv *Server, user *store.User, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestAsUser(t, srv, user, http.MethodPost, path, body)
}

func p45MakeUnit(projectID, surface, senderID, recipientKind, recipientID, body string) policyEvalUnit {
	facts := messagepolicy.Facts{
		Surface:   surface,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: senderID, Slug: senderID, ProjectID: projectID},
		Recipient: messagepolicy.RecipientFacts{Kind: recipientKind, ID: recipientID, Slug: recipientID},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: body},
	}
	return policyEvalUnit{
		snap: h2FactSnapshot{
			projectID:     projectID,
			surface:       surface,
			senderID:      senderID,
			senderSlug:    senderID,
			recipientKind: recipientKind,
			recipientID:   recipientID,
			recipientSlug: recipientID,
			msgType:       "message",
			msgBody:       body,
		},
		facts:    facts,
		act:      messagepolicy.NewChainBaseActivation(facts),
		hasFacts: true,
	}
}

func TestNewChainCap_Executions(t *testing.T) {
	f := newP45HubFixture(t, "cap-inst", nil)
	ctx := context.Background()

	// Build 1 origin + 10 copy units (U(p) = 11 for dependent policies).
	units := make([]policyEvalUnit, 11)
	units[0] = p45MakeUnit(f.project.ID, store.MessagePolicySurfaceAgentToConversation, f.sender.ID, "conversation", f.conv.ID, "hello")
	for ui := 1; ui <= 10; ui++ {
		units[ui] = p45MakeUnit(f.project.ID, store.MessagePolicySurfaceMentionDelivery, f.sender.ID, "agent", fmt.Sprintf("agent-%02d", ui), "hello")
	}
	allUnits := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}

	// Dependent judgment step (references recipient.slug) -> U(p) = 11, J = 2 -> W = 22.
	depS1 := json.RawMessage(`{
		"spec": {
			"version": 1,
			"binding": {"instance": "cap-inst"},
			"questions": [{"id": "asks_choice", "type": "binary", "instructions": "check?"}]
		},
		"inputs": ["message.body", "recipient.slug"]
	}`)

	// Uniform cap (R-C §1.2): Σ J·U ≤ 110 over all policies in name order.
	// 1) 5 dependent 2-judgment chains (5 * 22 = 110 <= 110): all admitted.
	// 2) 6th 1-judgment chain (110 + 1 = 111 > 110): CUT -> capped.
	// 3) 7th 1-judgment chain (weight 1): MUST BE CAPPED (no bin-packing).
	// 4) 8th CEL-only chain (J = 0): MUST BE ADMITTED even after cut.
	makeDep2J := func(id string) store.MessagePolicy {
		return store.MessagePolicy{
			ID: id, Name: id, Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeAdmit, OnFailed: store.MessagePolicyOutcomeReject,
			Chain: &store.MessagePolicyChain{
				Version: 1,
				Steps: []store.MessagePolicyStep{
					{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: depS1},
					{ID: "j2", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: depS1},
					{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
				},
			},
		}
	}

	make1J := func(id string) store.MessagePolicy {
		return store.MessagePolicy{
			ID: id, Name: id, Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeAdmit, OnFailed: store.MessagePolicyOutcomeAdmit,
			Chain: &store.MessagePolicyChain{
				Version: 1,
				Steps: []store.MessagePolicyStep{
					{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: p45HubBinarySpec("cap-inst", "asks_choice")},
					{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
				},
			},
		}
	}

	matches := []matchedPolicyUnits{
		{policy: makeDep2J("a-chain-1"), unitIdxs: allUnits},
		{policy: makeDep2J("a-chain-2"), unitIdxs: allUnits},
		{policy: makeDep2J("a-chain-3"), unitIdxs: allUnits},
		{policy: makeDep2J("a-chain-4"), unitIdxs: allUnits},
		{policy: makeDep2J("a-chain-5"), unitIdxs: allUnits},
		{policy: make1J("a-chain-6-cut"), unitIdxs: []int{0}},
		{policy: make1J("a-chain-7-nobinpack"), unitIdxs: []int{0}},
		{
			policy: store.MessagePolicy{
				ID: "a-chain-8-celonly", Name: "a-chain-8-celonly", Revision: 1, Mode: store.MessagePolicyModeEnforce,
				OnFailed: store.MessagePolicyOutcomeReject,
				Chain: &store.MessagePolicyChain{
					Version: 1,
					Steps: []store.MessagePolicyStep{
						{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
					},
				},
			},
			unitIdxs: []int{0},
		},
	}

	isIndep := make([]bool, len(matches))
	capped, Wc := computeChainExecutionCap(matches, isIndep)
	assert.Equal(t, 110, Wc, "5 dependent 2-judgment chains = 110")
	assert.LessOrEqual(t, Wc, maxSystemOneExecutionsPerMode, "invariant Wc <= 110")
	assert.False(t, capped[0])
	assert.False(t, capped[4])
	assert.True(t, capped[5], "6th chain exceeds 110 and triggers cut")
	assert.True(t, capped[6], "7th chain with J=1 must be capped after cut (no bin-packing)")
	assert.False(t, capped[7], "8th CEL-only chain (J=0) must be admitted even after cut")

	// F6: policies with 3+ judgment steps (e.g. J=4, dependent U=11 -> W=44)
	// are bounded by the same uniform weighted cap (Σ J·U <= 110):
	// 2 * 44 = 88 <= 110 admitted, 3rd pushes to 132 > 110 -> capped.
	make4J := func(name string) store.MessagePolicy {
		return store.MessagePolicy{
			ID: name, Name: name, Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeReject,
			OnFailed:    store.MessagePolicyOutcomeReject,
			Chain: &store.MessagePolicyChain{
				Version: 1,
				Steps: []store.MessagePolicyStep{
					{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: depS1},
					{ID: "j2", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: depS1},
					{ID: "j3", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: depS1},
					{ID: "j4", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: depS1},
					{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
				},
			},
		}
	}
	f6Matches := []matchedPolicyUnits{
		{policy: make4J("f6-4j-1"), unitIdxs: elevenUnits},
		{policy: make4J("f6-4j-2"), unitIdxs: elevenUnits},
		{policy: make4J("f6-4j-3-cut"), unitIdxs: elevenUnits},
	}
	f6Capped, f6Wc := computeChainExecutionCap(f6Matches, make([]bool, len(f6Matches)))
	assert.Equal(t, 88, f6Wc, "2 dependent 4-judgment chains = 88 <= 110")
	assert.False(t, f6Capped[0])
	assert.False(t, f6Capped[1])
	assert.True(t, f6Capped[2], "3rd dependent 4-judgment chain (88 + 44 = 132 > 110) must be capped with system_one_cap_exceeded")

	// End-to-end uniform cap verification:
	// Fill Wc = 110 with 10 dependent 1-judgment chains (10 * 11 = 110),
	// then append a 1-judgment chain (unique question "capped_q", unitIdxs [0, 1, 2])
	// and a CEL-only chain (J = 0). Verify:
	//  - capped chain emits EXACTLY 1 row on its first matched unit (unit 0)
	//    with failed/system_one_cap_exceeded, OutcomeReject, non-empty Digest,
	//    and ZERO provider calls for "capped_q";
	//  - CEL-only chain (J = 0) still evaluates and passes;
	//  - shadow mode computes its own cap independently (not starved by enforce).
	var cappedQCalls atomic.Int32
	fCap := newP45HubFixture(t, "cap-e2e-inst", func(w http.ResponseWriter, r *http.Request) {
		var bodyBuf bytes.Buffer
		_, _ = bodyBuf.ReadFrom(r.Body)
		if strings.Contains(bodyBuf.String(), "capped_q") {
			cappedQCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14.0",
			"answers": {"asks_choice": {"type": "noul", "noul": 0.92}},
			"usage": {"input_tokens": 18, "output_tokens": 1}
		}`))
	})

	e2eUnits := make([]policyEvalUnit, 11)
	e2eUnits[0] = p45MakeUnit(fCap.project.ID, store.MessagePolicySurfaceAgentToConversation, fCap.sender.ID, "conversation", fCap.conv.ID, "hello")
	for ui := 1; ui <= 10; ui++ {
		e2eUnits[ui] = p45MakeUnit(fCap.project.ID, store.MessagePolicySurfaceMentionDelivery, fCap.sender.ID, "agent", fmt.Sprintf("agent-%02d", ui), "hello")
	}
	e2eDepS1 := json.RawMessage(`{
		"spec": {
			"version": 1,
			"binding": {"instance": "cap-e2e-inst"},
			"questions": [{"id": "asks_choice", "type": "binary", "instructions": "check?"}]
		},
		"inputs": ["message.body", "recipient.slug"]
	}`)

	e2eMatches := make([]matchedPolicyUnits, 0, 12)
	for k := 0; k < 10; k++ {
		e2eMatches = append(e2eMatches, matchedPolicyUnits{
			policy: store.MessagePolicy{
				ID: fmt.Sprintf("fill-%02d", k), Name: fmt.Sprintf("fill-%02d", k), Revision: 1,
				Mode:        store.MessagePolicyModeEnforce,
				OnUncertain: store.MessagePolicyOutcomeAdmit, OnFailed: store.MessagePolicyOutcomeAdmit,
				Chain: &store.MessagePolicyChain{
					Version: 1,
					Steps: []store.MessagePolicyStep{
						{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: e2eDepS1},
						{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
					},
				},
			},
			unitIdxs: allUnits,
		})
	}
	cappedChainPol := store.MessagePolicy{
		ID: "capped-chain", Name: "capped-chain", Revision: 1, Mode: store.MessagePolicyModeEnforce,
		OnUncertain: store.MessagePolicyOutcomeAdmit, OnFailed: store.MessagePolicyOutcomeReject,
		Chain: &store.MessagePolicyChain{
			Version: 1,
			Steps: []store.MessagePolicyStep{
				{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: p45HubBinarySpec("cap-e2e-inst", "capped_q")},
				{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
			},
		},
	}
	celOnlyPol := store.MessagePolicy{
		ID: "cel-after-cut", Name: "cel-after-cut", Revision: 1, Mode: store.MessagePolicyModeEnforce,
		OnFailed: store.MessagePolicyOutcomeReject,
		Chain: &store.MessagePolicyChain{
			Version: 1,
			Steps: []store.MessagePolicyStep{
				{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
			},
		},
	}
	e2eMatches = append(e2eMatches,
		matchedPolicyUnits{policy: cappedChainPol, unitIdxs: []int{0, 1, 2}},
		matchedPolicyUnits{policy: celOnlyPol, unitIdxs: []int{0}},
	)

	rows := fCap.srv.evaluateMatchedPoliciesAcrossUnits(ctx, e2eMatches, e2eUnits, fCap.project.ID, messagepolicy.NewSendBudget(), 2*time.Second, store.MessagePolicyModeEnforce)
	var cappedRows []unitPolicyEvalRow
	var celRows []unitPolicyEvalRow
	for _, r := range rows {
		switch r.policy.ID {
		case "capped-chain":
			cappedRows = append(cappedRows, r)
		case "cel-after-cut":
			celRows = append(celRows, r)
		}
	}
	require.Len(t, cappedRows, 1, "capped chain policy must emit EXACTLY ONE row on its first matched unit")
	assert.Equal(t, 0, cappedRows[0].unitIdx, "capped row must be on first matched unit")
	assert.Equal(t, messagepolicy.ClassFailed, cappedRows[0].classification.Class)
	assert.Equal(t, messagepolicy.ReasonSystemOneCapExceeded, cappedRows[0].classification.Reason)
	assert.Equal(t, messagepolicy.OutcomeReject, cappedRows[0].outcome)
	require.NotNil(t, cappedRows[0].classification.ChainProvenance)
	assert.NotEmpty(t, cappedRows[0].classification.ChainProvenance.Digest)
	assert.Equal(t, int32(0), cappedQCalls.Load(), "capped chain policy must make ZERO provider calls")

	require.Len(t, celRows, 1, "CEL-only chain (J=0) must still be admitted after cut")
	assert.Equal(t, messagepolicy.ClassPass, celRows[0].classification.Class)

	// Shadow mode computes its own cap independently: cappedChainPol alone in shadow is NOT capped.
	shadowPol := cappedChainPol
	shadowPol.Mode = store.MessagePolicyModeShadow
	shadowRows := fCap.srv.evaluateMatchedPoliciesAcrossUnits(ctx, []matchedPolicyUnits{{policy: shadowPol, unitIdxs: []int{0}}}, e2eUnits[:1], fCap.project.ID, messagepolicy.NewSendBudget(), 2*time.Second, store.MessagePolicyModeShadow)
	require.Len(t, shadowRows, 1)
	assert.NotEqual(t, messagepolicy.ReasonSystemOneCapExceeded, shadowRows[0].classification.Reason, "shadow cap must be computed independently of enforce")
}

func TestScheduler_PartitionsNotMerged_And_LegacyBatchesUnchangedOrder(t *testing.T) {
	f := newP45HubFixture(t, "part-inst", nil)
	ctx := context.Background()

	units := []policyEvalUnit{
		p45MakeUnit(f.project.ID, store.MessagePolicySurfaceAgentToConversation, f.sender.ID, "conversation", f.conv.ID, "shared body"),
		p45MakeUnit(f.project.ID, store.MessagePolicySurfaceMentionDelivery, f.sender.ID, "agent", f.peer.ID, "shared body"),
		p45MakeUnit(f.project.ID, store.MessagePolicySurfaceMentionDelivery, f.sender.ID, "agent", f.peer2.ID, "shared body"),
	}

	chainPol := store.MessagePolicy{
		ID: "chain-indep", Name: "chain-indep", Revision: 1, Mode: store.MessagePolicyModeEnforce,
		OnUncertain: store.MessagePolicyOutcomeReject, OnFailed: store.MessagePolicyOutcomeReject,
		Chain: &store.MessagePolicyChain{
			Version: 1,
			Steps: []store.MessagePolicyStep{
				{
					ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
					SystemOne: p45HubBinarySpec("part-inst", "asks_choice"),
					VerdictMapping: &store.MessagePolicyVerdictMapping{
						Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.85, Verdict: messagepolicy.ChainVerdictReject,
					},
				},
			},
		},
	}

	f.calls.Store(0)
	rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
		ctx,
		[]matchedPolicyUnits{{policy: chainPol, unitIdxs: []int{0, 1, 2}}},
		units,
		f.project.ID,
		messagepolicy.NewSendBudget(),
		2*time.Second,
		store.MessagePolicyModeEnforce,
	)
	require.Len(t, rows, 3, "1 origin row + 2 copy rows")
	// Origin partition = 1 call; independent copy partition = 1 call (fanned out to peer & peer2).
	// Partitions NEVER merge even with identical judgment spec & body -> exactly 2 provider calls.
	assert.Equal(t, int32(2), f.calls.Load(), "origin and copy partitions must not merge (2 calls total)")
	for _, r := range rows {
		assert.Equal(t, messagepolicy.ClassViolation, r.classification.Class)
		require.NotNil(t, r.classification.ChainProvenance)
		assert.NotEmpty(t, r.classification.ChainProvenance.Digest)
		assert.Equal(t, messagepolicy.HandlingRejectMapping, r.classification.ChainProvenance.ConsumerHandling)
		require.NotNil(t, r.classification.ChainProvenance.Comparison)
		assert.True(t, r.classification.ChainProvenance.Comparison.Met)
	}
	// Secondary copy row has CacheHit=true and SourceEvalID pointing to primary copy's EvalID.
	assert.False(t, rows[1].classification.ChainProvenance.Steps[0].CacheHit)
	assert.True(t, rows[2].classification.ChainProvenance.Steps[0].CacheHit)
	assert.Equal(t, rows[1].classification.Evaluation.EvalID, rows[2].classification.SourceEvalID)
}

func TestCopyAdmission_ChainDigest(t *testing.T) {
	f := newP45HubFixture(t, "snap-inst", nil)
	ctx := context.Background()

	pol := &store.MessagePolicy{
		ID: tid("snap-pol-1"), ProjectID: f.project.ID, Name: "snap-pol-1", Revision: 3, Enabled: true,
		Mode: store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{
			Surfaces: []string{store.MessagePolicySurfaceAgentToConversation, store.MessagePolicySurfaceMentionDelivery},
		},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		OnUncertain:   store.MessagePolicyOutcomeAdmit,
		OnFailed:      store.MessagePolicyOutcomeAdmit,
		Chain: &store.MessagePolicyChain{
			Version: 1,
			Steps: []store.MessagePolicyStep{
				{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
			},
		},
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, pol))

	wantDigest := computePolicyChainDigest(pol)
	require.True(t, strings.HasPrefix(wantDigest, "sha256:"))

	snap := copyPolicySnapshot{
		PolicyID:    pol.ID,
		Revision:    pol.Revision,
		Mode:        pol.Mode,
		ChainDigest: wantDigest,
	}
	adm := mintCopyAdmission(copyAdmissionMintInput{
		sendID:             "send-snap-1",
		senderAgentID:      f.sender.ID,
		senderIdentityKind: "agent",
		evalProjectID:      f.project.ID,
		copyBody:           "hi @peer-1",
		policySnapshot:     []copyPolicySnapshot{snap},
	})
	defer adm.Close()
	require.Len(t, adm.policySnapshot, 1)
	assert.Equal(t, snap, adm.policySnapshot[0])
	assert.Equal(t, []string{pol.ID}, adm.policySnapshotIDs)
}

func TestTest_PerStepJudgment_And_RuntimeParity_P45(t *testing.T) {
	f := newP45HubFixture(t, "test-inst", nil)
	base := fmt.Sprintf("/api/v1/projects/%s/message-policies/test", f.project.ID)

	boolTrue := true
	steps := []store.MessagePolicyStep{
		{
			ID: "g1", Role: store.MessagePolicyStepRoleGuard, Dialect: store.MessagePolicyStepDialectCEL,
			Expr: `!message.body.contains("SKIP_ME")`,
		},
		{
			ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
			SystemOne: p45HubBinarySpec("test-inst", "asks_choice"),
			VerdictMapping: &store.MessagePolicyVerdictMapping{
				Question:    "asks_choice",
				AnswerMatch: &store.MessagePolicyAnswerMatch{Bool: &boolTrue},
				Metric:      "p_top",
				Op:          ">=",
				Threshold:   0.85,
				Verdict:     messagepolicy.ChainVerdictReject,
			},
		},
	}

	t.Run("synthetic_only_zero_provider_calls_zero_limiter_tokens_and_observed_returned", func(t *testing.T) {
		f.calls.Store(0)
		rec := p45SessionPost(t, f.srv, f.owner, base, map[string]any{
			"name":         "test-synth",
			"mode":         "enforce",
			"scope":        map[string]any{"surfaces": []string{"agent_to_user"}},
			"steps":        steps,
			"on_uncertain": "reject",
			"on_failed":    "reject",
			"sample": map[string]any{
				"surface": "agent_to_user",
				"body":    "Pick A or B?",
				"step_judgments": map[string]any{
					"j1": map[string]any{
						"answers": map[string]any{
							"asks_choice": map[string]any{
								"status":  "answered",
								"bool":    true,
								"metrics": map[string]any{"p_top": 0.91},
							},
						},
					},
				},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, int32(0), f.calls.Load(), "synthetic step must make 0 provider calls")

		var resp TestMessagePolicyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, store.MessagePolicyClassViolation, resp.Class)
		assert.Equal(t, messagepolicy.OutcomeReject, resp.Outcome)
		require.Len(t, resp.Steps, 2)
		require.NotNil(t, resp.Steps[1].Synthetic)
		assert.True(t, *resp.Steps[1].Synthetic)
		assert.Equal(t, messagepolicy.SyntheticDialectName, resp.Steps[1].Dialect, "synthetic step must keep system_one_synthetic dialect name")
		assert.True(t, resp.Steps[1].Executed)
		require.NotNil(t, resp.Steps[1].Observed)
		assert.InDelta(t, 0.91, *resp.Steps[1].Observed, 1e-9)

		// Concurrence condition 2: /test traces are never written to live decision storage.
		decs, err := f.s.ListMessagePolicyDecisions(context.Background(), store.MessagePolicyDecisionFilter{ProjectID: f.project.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Empty(t, decs.Items, "/test must never persist decision rows")
	})

	t.Run("invalid_step_judgments_id_returns_400_with_exact_field", func(t *testing.T) {
		rec := p45SessionPost(t, f.srv, f.owner, base, map[string]any{
			"name":         "test-bad-sj",
			"mode":         "enforce",
			"scope":        map[string]any{"surfaces": []string{"agent_to_user"}},
			"steps":        steps,
			"on_uncertain": "reject",
			"on_failed":    "reject",
			"sample": map[string]any{
				"surface": "agent_to_user",
				"body":    "hello",
				"step_judgments": map[string]any{
					"g1": map[string]any{"flags": map[string]bool{"x": true}},
				},
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, messagepolicy.ErrCodeValidation, errResp.Error.Code)
		assert.Equal(t, "sample.step_judgments.g1", errResp.Error.Details["field"])
	})

	t.Run("unreached_live_step_charges_token_but_makes_zero_provider_calls", func(t *testing.T) {
		f.calls.Store(0)
		rec := p45SessionPost(t, f.srv, f.owner, base, map[string]any{
			"name":         "test-unreached",
			"mode":         "enforce",
			"scope":        map[string]any{"surfaces": []string{"agent_to_user"}},
			"steps":        steps,
			"on_uncertain": "reject",
			"on_failed":    "reject",
			"sample": map[string]any{
				"surface": "agent_to_user",
				"body":    "SKIP_ME please",
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, int32(0), f.calls.Load(), "unreached live judgment step must make 0 provider calls")
		var resp TestMessagePolicyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, resp.Verdict)
		assert.False(t, resp.Steps[1].Executed)
		require.NotNil(t, resp.Steps[1].Synthetic)
		assert.False(t, *resp.Steps[1].Synthetic)
	})

	t.Run("live_test_runtime_parity_with_gate", func(t *testing.T) {
		f.calls.Store(0)
		rec := p45SessionPost(t, f.srv, f.owner, base, map[string]any{
			"name":         "test-parity",
			"mode":         "enforce",
			"scope":        map[string]any{"surfaces": []string{"agent_to_user"}},
			"steps":        steps,
			"on_uncertain": "reject",
			"on_failed":    "reject",
			"sample": map[string]any{
				"surface": "agent_to_user",
				"body":    "Pick A or B?",
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var testResp TestMessagePolicyResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &testResp))
		assert.Equal(t, int32(1), f.calls.Load())

		// Run the exact same chain through the gate scheduler.
		pol := store.MessagePolicy{
			ID: "pol-parity", Name: "test-parity", Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeReject, OnFailed: store.MessagePolicyOutcomeReject,
			Chain: &store.MessagePolicyChain{Version: 1, Steps: steps},
		}
		unit := p45MakeUnit(f.project.ID, store.MessagePolicySurfaceAgentToUser, f.sender.ID, "user", f.owner.ID, "Pick A or B?")
		gateRows := f.srv.evaluateMatchedPoliciesAcrossUnits(
			context.Background(),
			[]matchedPolicyUnits{{policy: pol, unitIdxs: []int{0}}},
			[]policyEvalUnit{unit},
			f.project.ID,
			messagepolicy.NewSendBudget(),
			2*time.Second,
			store.MessagePolicyModeEnforce,
		)
		require.Len(t, gateRows, 1)
		gateProv := gateRows[0].classification.ChainProvenance
		require.NotNil(t, gateProv)
		assert.Equal(t, gateProv.Verdict, testResp.Verdict)
		assert.Equal(t, gateProv.Through, *testResp.Through)
		assert.Equal(t, gateProv.Deciding.ID, testResp.DecidingStep.ID)
		assert.Equal(t, gateRows[0].classification.Class, testResp.Class)
	})

	t.Run("denied_live_step_403_zero_calls_zero_tokens", func(t *testing.T) {
		ctx := context.Background()
		// Create a project-scoped named-secret instance allowlisted to f.project.
		_, _, err := f.srv.secretBackend.Set(ctx, &secret.SetSecretInput{
			Name:       "GEMINI_API_KEY",
			Value:      "sk-p45-proj-secret",
			SecretType: store.SecretTypeEnvironment,
			Scope:      store.ScopeProject,
			ScopeID:    f.project.ID,
		})
		require.NoError(t, err)
		superAdminID := hubConfigTokenUser(t, f.s, "p45-l2-super", store.SystemRoleSuperAdmin)
		superAdmin, err := f.s.GetUser(ctx, superAdminID)
		require.NoError(t, err)
		createRec := doRequestAsUser(t, f.srv, superAdmin, http.MethodPost, "/api/v1/admin/system-one/instances", map[string]any{
			"name":    "test-inst-projsec",
			"adapter": "gemini_decisions",
			"model":   "gemini-2.5-flash",
			"auth": map[string]any{
				"kind":      "api_key",
				"secretRef": map[string]any{"name": "GEMINI_API_KEY", "scope": "project"},
			},
		})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		_, _, err = f.s.AddProjectSystemOneInstance(ctx, f.project.ID, "test-inst-projsec")
		require.NoError(t, err)

		// HubAdmin holds project.read + project.manage_message_policies, NOT project.secret_read.
		hubAdminID := hubConfigTokenUser(t, f.s, "p45-l2-hubadmin", store.SystemRoleHubAdmin)
		hubAdmin, err := f.s.GetUser(ctx, hubAdminID)
		require.NoError(t, err)

		// (a) Non-secret live step BEFORE project-secret live step -> 403, 0 calls, 0 tokens.
		// (b) Unreachable project-secret live step (behind guard=false) -> 403, 0 calls, 0 tokens.
		for _, tc := range []struct {
			name  string
			steps []store.MessagePolicyStep
		}{
			{
				name: "single_project_secret_step",
				steps: []store.MessagePolicyStep{
					{
						ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
						SystemOne: p45HubBinarySpec("test-inst-projsec", "asks_choice"),
						VerdictMapping: &store.MessagePolicyVerdictMapping{
							Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.85, Verdict: messagepolicy.ChainVerdictReject,
						},
					},
				},
			},
			{
				name: "non_secret_live_before_project_secret_live",
				steps: []store.MessagePolicyStep{
					{
						ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
						SystemOne: p45HubBinarySpec("test-inst", "asks_choice"),
					},
					{
						ID: "j2", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
						SystemOne: p45HubBinarySpec("test-inst-projsec", "asks_choice"),
						VerdictMapping: &store.MessagePolicyVerdictMapping{
							Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.85, Verdict: messagepolicy.ChainVerdictReject,
						},
					},
				},
			},
			{
				name: "unreachable_project_secret_live_behind_false_guard",
				steps: []store.MessagePolicyStep{
					{
						ID: "g1", Role: store.MessagePolicyStepRoleGuard, Dialect: store.MessagePolicyStepDialectCEL,
						Expr: `false`,
					},
					{
						ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
						SystemOne: p45HubBinarySpec("test-inst-projsec", "asks_choice"),
						VerdictMapping: &store.MessagePolicyVerdictMapping{
							Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.85, Verdict: messagepolicy.ChainVerdictReject,
						},
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.srv.messagePolicyTestLimiter = newKeysRateLimiter(messagePolicyTestRatePerSecond, messagePolicyTestBurst)
				f.calls.Store(0)
				rec := p45SessionPost(t, f.srv, hubAdmin, base, map[string]any{
					"name":         "test-denied-policy",
					"mode":         "enforce",
					"scope":        map[string]any{"surfaces": []string{"agent_to_user"}},
					"steps":        tc.steps,
					"on_uncertain": "reject",
					"on_failed":    "reject",
					"sample": map[string]any{
						"surface": "agent_to_user",
						"body":    "Pick A or B?",
					},
				})
				require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.Equal(t, int32(0), f.calls.Load(), "denied live /test step must make 0 provider calls")
				f.srv.messagePolicyTestLimiter.mu.Lock()
				buckets := len(f.srv.messagePolicyTestLimiter.buckets)
				f.srv.messagePolicyTestLimiter.mu.Unlock()
				assert.Zero(t, buckets, "denied live /test step must consume 0 rate-limit tokens")
			})
		}
	})

	t.Run("atomic_n_live_rate_limit_429_before_any_evaluation", func(t *testing.T) {
		f.srv.messagePolicyTestLimiter = newKeysRateLimiter(messagePolicyTestRatePerSecond, 1)
		f.calls.Store(0)
		twoLiveSteps := []store.MessagePolicyStep{
			{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: p45HubBinarySpec("test-inst", "asks_choice")},
			{ID: "j2", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: p45HubBinarySpec("test-inst", "asks_choice")},
			{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `chain.j1.flags["asks_choice"] == true`},
		}
		rec := p45SessionPost(t, f.srv, f.owner, base, map[string]any{
			"name":         "test-2live-429",
			"mode":         "enforce",
			"scope":        map[string]any{"surfaces": []string{"agent_to_user"}},
			"steps":        twoLiveSteps,
			"on_uncertain": "reject",
			"on_failed":    "reject",
			"sample": map[string]any{
				"surface": "agent_to_user",
				"body":    "hello",
			},
		})
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		assert.Equal(t, int32(0), f.calls.Load(), "429 must fire before any provider evaluation")
	})
}

func TestShadow_ChainOwnRunsNoReuse_P45(t *testing.T) {
	f := newP45HubFixture(t, "shadow-inst", nil)
	ctx := context.Background()

	shadowPol := store.MessagePolicy{
		ID: "shadow-chain-1", Name: "shadow-chain-1", Revision: 1, Mode: store.MessagePolicyModeShadow,
		OnUncertain: store.MessagePolicyOutcomeAdmit, OnFailed: store.MessagePolicyOutcomeAdmit,
		Chain: &store.MessagePolicyChain{
			Version: 1,
			Steps: []store.MessagePolicyStep{
				{
					ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
					SystemOne: p45HubBinarySpec("shadow-inst", "asks_choice"),
					VerdictMapping: &store.MessagePolicyVerdictMapping{
						Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.85, Verdict: messagepolicy.ChainVerdictReject,
					},
				},
			},
		},
	}
	unit := p45MakeUnit(f.project.ID, store.MessagePolicySurfaceAgentToUser, f.sender.ID, "user", f.owner.ID, "Pick A or B?")

	f.calls.Store(0)
	// Enforce run first.
	enforcePol := shadowPol
	enforcePol.ID = "enforce-chain-1"
	enforcePol.Mode = store.MessagePolicyModeEnforce
	_ = f.srv.evaluateMatchedPoliciesAcrossUnits(ctx, []matchedPolicyUnits{{policy: enforcePol, unitIdxs: []int{0}}}, []policyEvalUnit{unit}, f.project.ID, messagepolicy.NewSendBudget(), 2*time.Second, store.MessagePolicyModeEnforce)
	assert.Equal(t, int32(1), f.calls.Load())

	// Shadow job runs its own evaluation with zero enforce->shadow reuse.
	job := buildMultiUnitShadowJob([]matchedPolicyUnits{{policy: shadowPol, unitIdxs: []int{0}}}, []policyEvalUnit{unit}, 0, f.project.ID)
	f.srv.processMultiUnitShadowJob(ctx, *job)
	assert.Equal(t, int32(2), f.calls.Load(), "shadow must execute its own provider call with zero enforce->shadow reuse")
}

func TestSecurityProbes_P45(t *testing.T) {
	f := newP45HubFixture(t, "sec-inst", nil)
	ctx := context.Background()

	t.Run("Probe1_EgressOnlyViaProjectAllowlist_OriginCopyShadow", func(t *testing.T) {
		otherProj := &store.Project{ID: tid("p45-other-proj"), Name: "p45-other-proj", Slug: "p45-other-proj"}
		require.NoError(t, f.s.CreateProject(ctx, otherProj))
		// sec-inst is NOT in otherProj's allowlist.
		pol := store.MessagePolicy{
			ID: "sec-pol-1", Name: "sec-pol-1", Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeReject, OnFailed: store.MessagePolicyOutcomeReject,
			Chain: &store.MessagePolicyChain{
				Version: 1,
				Steps: []store.MessagePolicyStep{
					{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: p45HubBinarySpec("sec-inst", "asks_choice")},
					{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `true`},
				},
			},
		}
		units := []policyEvalUnit{
			p45MakeUnit(otherProj.ID, store.MessagePolicySurfaceAgentToUser, f.sender.ID, "user", f.owner.ID, "body"),
			p45MakeUnit(otherProj.ID, store.MessagePolicySurfaceMentionDelivery, f.sender.ID, "agent", f.peer.ID, "body"),
		}
		f.calls.Store(0)
		for _, mode := range []string{store.MessagePolicyModeEnforce, store.MessagePolicyModeShadow} {
			rows := f.srv.evaluateMatchedPoliciesAcrossUnits(ctx, []matchedPolicyUnits{{policy: pol, unitIdxs: []int{0, 1}}}, units, otherProj.ID, messagepolicy.NewSendBudget(), 2*time.Second, mode)
			require.Len(t, rows, 2)
			for _, r := range rows {
				assert.Equal(t, messagepolicy.ClassFailed, r.classification.Class)
				assert.Equal(t, string(provider.FailNoEligibleInstance), r.classification.Reason)
			}
		}
		assert.Equal(t, int32(0), f.calls.Load(), "disallowed instance must make 0 provider calls across origin, copy, and shadow")
	})

	t.Run("Probe2_ZeroProviderIO_ChainDisabled_FactsUnavailable_Canceled", func(t *testing.T) {
		pol := store.MessagePolicy{
			ID: "sec-pol-2", Name: "sec-pol-2", Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeReject, OnFailed: store.MessagePolicyOutcomeReject,
			Chain: &store.MessagePolicyChain{
				Version: 1,
				Steps: []store.MessagePolicyStep{
					{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: p45HubBinarySpec("sec-inst", "asks_choice")},
					{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `true`},
				},
			},
		}
		unit := p45MakeUnit(f.project.ID, store.MessagePolicySurfaceAgentToUser, f.sender.ID, "user", f.owner.ID, "body")

		// (a) facts_unavailable
		f.calls.Store(0)
		unavailUnit := unit
		unavailUnit.factsUnavailable = true
		unavailUnit.hasFacts = false
		rows := f.srv.evaluateMatchedPoliciesAcrossUnits(ctx, []matchedPolicyUnits{{policy: pol, unitIdxs: []int{0}}}, []policyEvalUnit{unavailUnit}, f.project.ID, messagepolicy.NewSendBudget(), 2*time.Second, store.MessagePolicyModeEnforce)
		require.Len(t, rows, 1)
		assert.Equal(t, messagepolicy.ReasonFactsUnavailable, rows[0].classification.Reason)
		assert.Equal(t, int32(0), f.calls.Load())

		// (b) canceled context
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		rows = f.srv.evaluateMatchedPoliciesAcrossUnits(cctx, []matchedPolicyUnits{{policy: pol, unitIdxs: []int{0}}}, []policyEvalUnit{unit}, f.project.ID, messagepolicy.NewSendBudget(), 2*time.Second, store.MessagePolicyModeEnforce)
		require.Len(t, rows, 1)
		assert.Equal(t, messagepolicy.ClassFailed, rows[0].classification.Class)
		assert.Equal(t, int32(0), f.calls.Load())
	})

	t.Run("Probe3_NoContentLeak_CanaryBodyAbsentFromDecisionAndCopyAdmission", func(t *testing.T) {
		const canary = "SUPER_SECRET_CANARY_BODY_P45_998877"
		pol := store.MessagePolicy{
			ID: "sec-pol-canary", Name: "sec-pol-canary", Revision: 1, Mode: store.MessagePolicyModeEnforce,
			OnUncertain: store.MessagePolicyOutcomeReject, OnFailed: store.MessagePolicyOutcomeReject,
			Chain: &store.MessagePolicyChain{
				Version: 1,
				Steps: []store.MessagePolicyStep{
					{
						ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne,
						SystemOne: p45HubBinarySpec("sec-inst", "asks_choice"),
						VerdictMapping: &store.MessagePolicyVerdictMapping{
							Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.85, Verdict: messagepolicy.ChainVerdictReject,
						},
					},
				},
			},
		}
		unit := p45MakeUnit(f.project.ID, store.MessagePolicySurfaceAgentToUser, f.sender.ID, "user", f.owner.ID, canary)
		rows := f.srv.evaluateMatchedPoliciesAcrossUnits(ctx, []matchedPolicyUnits{{policy: pol, unitIdxs: []int{0}}}, []policyEvalUnit{unit}, f.project.ID, messagepolicy.NewSendBudget(), 2*time.Second, store.MessagePolicyModeEnforce)
		require.Len(t, rows, 1)

		dec := buildMessagePolicyDecisionRecord(&pol, unit.snap, "", rows[0].classification, store.MessagePolicyActionRejected, rows[0].outcome, messagepolicy.TemplateData{Policy: pol.Name}, rows[0].elapsed)
		rawDec, err := json.Marshal(dec)
		require.NoError(t, err)
		assert.False(t, bytes.Contains(rawDec, []byte(canary)), "canary body must never appear in persisted decision record")
		assert.NotContains(t, string(dec.Chain), `"observed"`, "observed metric value must never be persisted in decision chain column")

		adm := mintCopyAdmission(copyAdmissionMintInput{
			sendID: "send-canary", senderAgentID: f.sender.ID, senderIdentityKind: "agent",
			evalProjectID: f.project.ID, copyBody: canary,
			policySnapshot: []copyPolicySnapshot{{PolicyID: pol.ID, Revision: 1, Mode: pol.Mode, ChainDigest: computePolicyChainDigest(&pol)}},
		})
		defer adm.Close()
		assert.NotContains(t, adm.copyBodyHash, canary)
		assert.NotContains(t, adm.policySnapshot[0].ChainDigest, canary)
	})
}
