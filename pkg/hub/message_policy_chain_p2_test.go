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
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
)

type mpChainP2Fixture struct {
	srv     *Server
	s       store.Store
	project *store.Project
	owner   *store.User
	alice   *store.User
	sender  *store.Agent
	peer    *store.Agent
	peer2   *store.Agent
	conv    *store.Conversation
}

func newMPChainP2Fixture(t *testing.T, policiesOn, _ bool) *mpChainP2Fixture {
	t.Helper()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, policiesOn)

	ctx := context.Background()
	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	project := &store.Project{
		ID:   tid("mp-chain-p2-proj"),
		Name: "mp-chain-p2-proj",
		Slug: "mp-chain-p2-proj",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	owner := &store.User{
		ID:          tid("mp-chain-p2-owner"),
		Email:       "owner-p2@example.com",
		DisplayName: "Owner P2",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)
	projectOpsGrant(t, s, owner.ID, project.ID, store.ProjectRoleOwner)

	alice := &store.User{
		ID:          tid("mp-chain-p2-alice"),
		Email:       "alice-p2@example.com",
		DisplayName: "Alice P2",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	ensureHubMembership(ctx, s, alice.ID)
	bindProjectMember(t, s, project.ID, alice.ID)

	sender := &store.Agent{
		ID:        tid("mp-chain-p2-sender"),
		Slug:      "sender-p2",
		Name:      "sender-p2",
		ProjectID: project.ID,
		OwnerID:   owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, sender))

	peer := &store.Agent{
		ID:        tid("mp-chain-p2-peer1"),
		Slug:      "peer-one",
		Name:      "peer-one",
		ProjectID: project.ID,
		OwnerID:   owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, peer))

	peer2 := &store.Agent{
		ID:        tid("mp-chain-p2-peer2"),
		Slug:      "peer-two",
		Name:      "peer-two",
		ProjectID: project.ID,
		OwnerID:   owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, peer2))

	conv := &store.Conversation{
		ID:          tid("mp-chain-p2-conv"),
		ProjectID:   &project.ID,
		Kind:        "group",
		Surface:     "native",
		DisplayName: "p2-team-chat",
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, conv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    sender.ID,
		Role:           "member",
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "user",
		PrincipalID:    alice.ID,
		Role:           "member",
	}))

	return &mpChainP2Fixture{
		srv:     srv,
		s:       s,
		project: project,
		owner:   owner,
		alice:   alice,
		sender:  sender,
		peer:    peer,
		peer2:   peer2,
		conv:    conv,
	}
}

func (f *mpChainP2Fixture) senderAgentIdent() AgentIdentity {
	return &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: f.sender.ID},
		ProjectID: f.project.ID,
		Ancestry:  f.sender.Ancestry,
	}}
}

func (f *mpChainP2Fixture) delegatedSenderIdent() *DelegatedAgentIdentity {
	return &DelegatedAgentIdentity{
		agentID:           f.sender.ID,
		agentProjectID:    f.project.ID,
		authorizingUserID: f.owner.ID,
	}
}

// normalizedDecisionRow strips non-deterministic / additive fields per SP1 §1.3
// ("compare every decision column except id, created_at, elapsed_ms, evaluation
// timing, and the new chain column").
// TestMessagePolicyChainsP2_AllPaths_SeededCELChain verifies seeded CEL-only
// chain policies on every newly adapted P2 path: E3a/b agent_dm, E3c delegated
// DM, copy unit (mention_delivery), and multi-unit shadow.
func TestMessagePolicyChainsP2_AllPaths_SeededCELChain(t *testing.T) {
	ctx := context.Background()

	newSeededChain := func(projectID, name, mode string, surfaces []string, guardExpr string) *store.MessagePolicy {
		return &store.MessagePolicy{
			ProjectID:     projectID,
			Name:          name,
			Enabled:       true,
			Mode:          mode,
			Scope:         store.MessagePolicyScope{Surfaces: surfaces},
			ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
			RejectReason:  messagepolicy.ChainLegacySentinelRejectReason(name),
			Chain: &store.MessagePolicyChain{
				Version: store.MessagePolicyChainVersion,
				Steps: []store.MessagePolicyStep{
					{
						ID:      "g1",
						Role:    store.MessagePolicyStepRoleGuard,
						Dialect: store.MessagePolicyStepDialectCEL,
						Expr:    guardExpr,
					},
					{
						ID:      "v1",
						Role:    store.MessagePolicyStepRoleViolation,
						Dialect: store.MessagePolicyStepDialectCEL,
						Expr:    `message.body.contains("SECRET")`,
						Reason:  "Chain step v1 blocked SECRET for {recipient}",
					},
				},
				RejectReason: "Chain default reject",
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		}
	}

	t.Run("E3a_E3b_agent_dm_guard_skip_and_violation_422", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		pol := newSeededChain(f.project.ID, "dm-chain", store.MessagePolicyModeEnforce, []string{store.MessagePolicySurfaceAgentDM}, `recipient.slug == "peer-one"`)
		require.NoError(t, f.s.CreateMessagePolicy(ctx, pol))

		// Guard false (recipient peer-two) -> skip_policy / pass, admitted.
		out, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:                 f.sender,
			senderIdent:            f.senderAgentIdent(),
			requireActorCrossCheck: true,
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentDM,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "agent",
				recipientID:   f.peer2.ID,
				recipientSlug: f.peer2.Slug,
				msgType:       "message",
				introBody:     "SECRET to peer-two",
				msgBody:       "SECRET to peer-two",
			},
		})
		require.Nil(t, rej)
		require.Len(t, out.admittedDecisions, 1)
		assert.Equal(t, store.MessagePolicyClassPass, out.admittedDecisions[0].Class)
		var prov messagepolicy.ChainDecisionProvenance
		require.NoError(t, json.Unmarshal(out.admittedDecisions[0].Chain, &prov))
		assert.Equal(t, messagepolicy.ChainSourceAuthored, prov.Source)
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, prov.Verdict)
		assert.Equal(t, 1, prov.Through)

		// Guard true (recipient peer-one) + violation true -> 422 with step reason (never sentinel).
		_, rej = f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:                 f.sender,
			senderIdent:            f.senderAgentIdent(),
			requireActorCrossCheck: true,
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentDM,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "agent",
				recipientID:   f.peer.ID,
				recipientSlug: f.peer.Slug,
				msgType:       "message",
				introBody:     "SECRET to peer-one",
				msgBody:       "SECRET to peer-one",
			},
		})
		require.NotNil(t, rej)
		assert.Equal(t, http.StatusUnprocessableEntity, rej.httpStatus)
		assert.Equal(t, "Chain step v1 blocked SECRET for peer-one", rej.message)
		assert.NotContains(t, rej.message, "requires a newer Hub")
	})

	t.Run("E3c_delegated_DM_guard_skip_and_violation_422", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		pol := newSeededChain(f.project.ID, "deleg-dm-chain", store.MessagePolicyModeEnforce, []string{store.MessagePolicySurfaceAgentDM}, `recipient.slug == "peer-one"`)
		require.NoError(t, f.s.CreateMessagePolicy(ctx, pol))

		// Guard false -> skip_policy.
		out, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:                 f.sender,
			senderIdent:            f.delegatedSenderIdent(),
			requireActorCrossCheck: true,
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentDM,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "agent",
				recipientID:   f.peer2.ID,
				recipientSlug: f.peer2.Slug,
				msgType:       "message",
				introBody:     "SECRET",
				msgBody:       "SECRET",
			},
		})
		require.Nil(t, rej)
		require.Len(t, out.admittedDecisions, 1)
		assert.Equal(t, store.MessagePolicyClassPass, out.admittedDecisions[0].Class)

		// Guard true + violation true -> 422.
		_, rej = f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:                 f.sender,
			senderIdent:            f.delegatedSenderIdent(),
			requireActorCrossCheck: true,
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentDM,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "agent",
				recipientID:   f.peer.ID,
				recipientSlug: f.peer.Slug,
				msgType:       "message",
				introBody:     "SECRET",
				msgBody:       "SECRET",
			},
		})
		require.NotNil(t, rej)
		assert.Equal(t, http.StatusUnprocessableEntity, rej.httpStatus)
		assert.Equal(t, "Chain step v1 blocked SECRET for peer-one", rej.message)
	})

	t.Run("copy_unit_mention_delivery_guard_skip_and_violation_422", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		pol := newSeededChain(f.project.ID, "copy-chain", store.MessagePolicyModeEnforce, []string{store.MessagePolicySurfaceMentionDelivery}, `recipient.slug == "peer-one"`)
		require.NoError(t, f.s.CreateMessagePolicy(ctx, pol))

		// Copy target peer-two -> guard false -> skip_policy / pass, admitted.
		out, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:      f.sender,
			senderIdent: f.senderAgentIdent(),
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentToConversation,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "conversation",
				recipientID:   f.conv.ID,
				recipientSlug: f.conv.DisplayName,
				msgType:       "message",
				introBody:     "SECRET @peer-two",
				msgBody:       "SECRET @peer-two",
				convKind:      "group",
				convID:        f.conv.ID,
			},
			copyTargets: []resolvedCopyTarget{{Agent: f.peer2}},
			copyBody:    "SECRET @peer-two",
		})
		require.Nil(t, rej)
		require.Len(t, out.admittedDecisions, 1)
		assert.Equal(t, store.MessagePolicySurfaceMentionDelivery, out.admittedDecisions[0].Surface)
		assert.Equal(t, store.MessagePolicyClassPass, out.admittedDecisions[0].Class)
		var prov messagepolicy.ChainDecisionProvenance
		require.NoError(t, json.Unmarshal(out.admittedDecisions[0].Chain, &prov))
		assert.Equal(t, messagepolicy.ChainSourceAuthored, prov.Source)
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, prov.Verdict)

		// Copy target peer-one -> guard true + violation true -> 422 with step reason.
		_, rej = f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:      f.sender,
			senderIdent: f.senderAgentIdent(),
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentToConversation,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "conversation",
				recipientID:   f.conv.ID,
				recipientSlug: f.conv.DisplayName,
				msgType:       "message",
				introBody:     "SECRET @peer-one",
				msgBody:       "SECRET @peer-one",
				convKind:      "group",
				convID:        f.conv.ID,
			},
			copyTargets: []resolvedCopyTarget{{Agent: f.peer}},
			copyBody:    "SECRET @peer-one",
		})
		require.NotNil(t, rej)
		assert.Equal(t, http.StatusUnprocessableEntity, rej.httpStatus)
		assert.Equal(t, "Chain step v1 blocked SECRET for peer-one", rej.message)
	})

	t.Run("multi_unit_shadow_guard_skip_and_violation_row", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		pol := newSeededChain(f.project.ID, "shadow-chain", store.MessagePolicyModeShadow, []string{store.MessagePolicySurfaceAgentDM, store.MessagePolicySurfaceMentionDelivery}, `recipient.slug == "peer-one"`)
		require.NoError(t, f.s.CreateMessagePolicy(ctx, pol))

		// Origin (peer-two -> guard false -> skip_policy) + copy (peer-one -> guard true + violation true -> shadow violation).
		out, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:      f.sender,
			senderIdent: f.senderAgentIdent(),
			originSnap: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentDM,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "agent",
				recipientID:   f.peer2.ID,
				recipientSlug: f.peer2.Slug,
				msgType:       "message",
				introBody:     "SECRET @peer-one",
				msgBody:       "SECRET @peer-one",
			},
			copyTargets: []resolvedCopyTarget{{Agent: f.peer}},
			copyBody:    "SECRET @peer-one",
		})
		require.Nil(t, rej)
		require.NotNil(t, out.shadowJob)

		f.srv.processMultiUnitShadowJob(ctx, *out.shadowJob)

		decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			PolicyID:  pol.ID,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Len(t, decs.Items, 2)

		bySurface := map[string]store.MessagePolicyDecision{}
		for _, d := range decs.Items {
			bySurface[d.Surface] = d
		}

		// Origin unit: guard false -> pass / skip_policy.
		originDec := bySurface[store.MessagePolicySurfaceAgentDM]
		assert.Equal(t, store.MessagePolicyActionShadow, originDec.Action)
		assert.Equal(t, store.MessagePolicyClassPass, originDec.Class)
		var prov messagepolicy.ChainDecisionProvenance
		require.NoError(t, json.Unmarshal(originDec.Chain, &prov))
		assert.Equal(t, messagepolicy.ChainSourceAuthored, prov.Source)
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, prov.Verdict)

		// Copy unit: guard true + violation true -> shadow violation.
		copyDec := bySurface[store.MessagePolicySurfaceMentionDelivery]
		assert.Equal(t, store.MessagePolicyActionShadow, copyDec.Action)
		assert.Equal(t, store.MessagePolicyClassViolation, copyDec.Class)
		assert.Equal(t, "Chain step v1 blocked SECRET for peer-one", copyDec.Reason)
		require.NoError(t, json.Unmarshal(copyDec.Chain, &prov))
		assert.Equal(t, messagepolicy.ChainSourceAuthored, prov.Source)
		assert.Equal(t, messagepolicy.ChainVerdictReject, prov.Verdict)
		assert.Equal(t, messagepolicy.HandlingRejectViolation, prov.ConsumerHandling)
	})
}

// TestShadow_ChainOwnRunsNoReuse verifies SP1 §2.5 / §5: shadow chain
// evaluation uses its own ChainRuns, its own BudgetTracker, and its own worker
// context, with zero enforce->shadow reuse.
func TestShadow_ChainOwnRunsNoReuse(t *testing.T) {
	ctx := context.Background()
	f := newMPChainP2Fixture(t, true, true)

	steps := []store.MessagePolicyStep{
		{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("AUDIT_ME")`},
	}
	enfPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "enforce-chain-own",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		Chain:         &store.MessagePolicyChain{Version: store.MessagePolicyChainVersion, Steps: steps},
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	shdPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "shadow-chain-own",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		Chain:         &store.MessagePolicyChain{Version: store.MessagePolicyChainVersion, Steps: steps},
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, enfPol))
	require.NoError(t, f.s.CreateMessagePolicy(ctx, shdPol))

	var trackerCount atomic.Int32
	var trackers []*ruleengine.BudgetTracker
	var trackersMu sync.Mutex
	f.srv.messagePolicyGate.newSendBudget = func() *ruleengine.BudgetTracker {
		trackerCount.Add(1)
		tr := messagepolicy.NewSendBudget()
		trackersMu.Lock()
		trackers = append(trackers, tr)
		trackersMu.Unlock()
		return tr
	}

	reqCtx, cancelReq := context.WithCancel(ctx)
	out, rej := f.srv.evaluateOriginMessagePolicies(reqCtx, originPolicyEvalInput{
		sender:      f.sender,
		senderIdent: f.senderAgentIdent(),
		originSnap: h2FactSnapshot{
			surface:       store.MessagePolicySurfaceAgentToUser,
			projectID:     f.project.ID,
			senderID:      f.sender.ID,
			senderSlug:    f.sender.Slug,
			recipientKind: "user",
			recipientID:   f.alice.ID,
			recipientSlug: "alice-p2",
			msgType:       "message",
			introBody:     "clean body",
			msgBody:       "clean body",
		},
	})
	require.Nil(t, rej)
	require.Len(t, out.admittedDecisions, 1)
	require.NotNil(t, out.shadowJob)
	assert.Equal(t, int32(1), trackerCount.Load(), "enforce pass creates tracker #1")

	// Cancel the request context BEFORE shadow runs to prove shadow uses its own
	// worker ctx (and creates tracker #2), never reusing enforce ctx/tracker/run.
	cancelReq()
	workerCtx := context.Background()
	f.srv.processMultiUnitShadowJob(workerCtx, *out.shadowJob)

	assert.Equal(t, int32(2), trackerCount.Load(), "shadow pass must create its own tracker #2")
	trackersMu.Lock()
	require.Len(t, trackers, 2)
	assert.NotSame(t, trackers[0], trackers[1], "enforce and shadow must not share a BudgetTracker")
	trackersMu.Unlock()

	decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
		PolicyID:  shdPol.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, decs.Items, 1)
	assert.Equal(t, store.MessagePolicyActionShadow, decs.Items[0].Action)
	assert.Equal(t, store.MessagePolicyClassPass, decs.Items[0].Class)
	var prov messagepolicy.ChainDecisionProvenance
	require.NoError(t, json.Unmarshal(decs.Items[0].Chain, &prov))
	assert.Equal(t, messagepolicy.ChainSourceAuthored, prov.Source)
	assert.Equal(t, messagepolicy.ChainVerdictAllow, prov.Verdict)
}

// TestMessagePolicyChainsP2_BoundaryAndFlagOff verifies:
// - seeded >MaxChainSteps (9 steps), v:2, and unknown-role chains -> failed/chain_unsupported via on_failed* with no run on every path;
// - F6: 3-judgment-step chains are now supported and fail closed as failed/dialect_disabled when hub.system_one is OFF.
func TestMessagePolicyChainsP2_BoundaryAndFlagOff(t *testing.T) {
	ctx := context.Background()

	t.Run("unsupported_shapes_on_every_path", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)

		unsupportedChains := []struct {
			name  string
			chain *store.MessagePolicyChain
		}{
			{
				name: "exceeds_max_steps",
				chain: &store.MessagePolicyChain{
					Version: store.MessagePolicyChainVersion,
					Steps: []store.MessagePolicyStep{
						// Includes a judgment/system_one step to pin that an unsupported shape
						// containing judgment steps still fails chain_unsupported (not dialect_disabled)
						// with no Phase A execution when hub.system_one is OFF.
						{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
						{ID: "s2", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s3", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s4", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s5", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s6", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s7", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s8", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
						{ID: "s9", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
					},
				},
			},
			{
				name: "version_2",
				chain: &store.MessagePolicyChain{
					Version: 2,
					Steps: []store.MessagePolicyStep{
						{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
					},
				},
			},
			{
				name: "unknown_role",
				chain: &store.MessagePolicyChain{
					Version: store.MessagePolicyChainVersion,
					Steps: []store.MessagePolicyStep{
						{ID: "x1", Role: "future_role", Dialect: store.MessagePolicyStepDialectCEL, Expr: "true"},
					},
				},
			},
		}

		surfaces := []struct {
			name    string
			surface string
			mode    string
			unitIdx int
		}{
			{"E1", store.MessagePolicySurfaceAgentToUser, store.MessagePolicyModeEnforce, 0},
			{"agent_dm", store.MessagePolicySurfaceAgentDM, store.MessagePolicyModeEnforce, 0},
			{"copy", store.MessagePolicySurfaceMentionDelivery, store.MessagePolicyModeEnforce, 1},
			{"shadow", store.MessagePolicySurfaceAgentToUser, store.MessagePolicyModeShadow, 0},
		}

		for _, uc := range unsupportedChains {
			for _, sf := range surfaces {
				t.Run(uc.name+"/"+sf.name, func(t *testing.T) {
					pol := store.MessagePolicy{
						ID:            tid("p2-unsup-" + uc.name + "-" + sf.name),
						ProjectID:     f.project.ID,
						Name:          "unsup-" + uc.name,
						Revision:      1,
						Enabled:       true,
						Mode:          sf.mode,
						Scope:         store.MessagePolicyScope{Surfaces: []string{sf.surface}},
						ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
						Chain:         uc.chain,
						OnFailed:      store.MessagePolicyOutcomeAdmit,
					}
					units := make([]policyEvalUnit, sf.unitIdx+1)
					units[sf.unitIdx] = policyEvalUnit{
						isOrigin: sf.unitIdx == 0,
						hasFacts: true,
						snap:     h2FactSnapshot{surface: sf.surface, projectID: f.project.ID, msgBody: "hello"},
						facts:    messagepolicy.Facts{Surface: sf.surface, Message: messagepolicy.MessageFacts{Body: "hello"}},
					}
					rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
						ctx,
						[]matchedPolicyUnits{{policy: pol, unitIdxs: []int{sf.unitIdx}}},
						units,
						f.project.ID,
						messagepolicy.NewSendBudget(),
						messagepolicy.DefaultSystemOneSendBudget,
						sf.mode,
					)
					require.Len(t, rows, 1)
					assert.Equal(t, messagepolicy.ClassFailed, rows[0].classification.Class)
					assert.Equal(t, messagepolicy.ReasonChainUnsupported, rows[0].classification.Reason)
					assert.Equal(t, messagepolicy.OutcomeAdmit, rows[0].outcome)
					require.NotNil(t, rows[0].classification.ChainProvenance)
					assert.Equal(t, 0, rows[0].classification.ChainProvenance.Through)
				})
			}
		}
	})

	// F6: 3-judgment-step chains are now supported (max-2 limit removed); with
	// hub.system_one OFF they fail closed as failed/dialect_disabled on every path
	// (E1, agent_dm, copy, shadow).
	t.Run("three_judgment_steps_s1_off_dialect_disabled", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		threeJChain := &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
				{ID: "j2", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
				{ID: "j3", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
			},
		}
		surfaces := []struct {
			name    string
			surface string
			mode    string
			unitIdx int
		}{
			{"E1", store.MessagePolicySurfaceAgentToUser, store.MessagePolicyModeEnforce, 0},
			{"agent_dm", store.MessagePolicySurfaceAgentDM, store.MessagePolicyModeEnforce, 0},
			{"copy", store.MessagePolicySurfaceMentionDelivery, store.MessagePolicyModeEnforce, 1},
			{"shadow", store.MessagePolicySurfaceAgentToUser, store.MessagePolicyModeShadow, 0},
		}
		for _, sf := range surfaces {
			t.Run(sf.name, func(t *testing.T) {
				pol := store.MessagePolicy{
					ID:            tid("p2-3j-s1off-" + sf.name),
					ProjectID:     f.project.ID,
					Name:          "f6-3j-s1off-" + sf.name,
					Revision:      1,
					Enabled:       true,
					Mode:          sf.mode,
					Scope:         store.MessagePolicyScope{Surfaces: []string{sf.surface}},
					ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
					Chain:         threeJChain,
					OnFailed:      store.MessagePolicyOutcomeAdmit,
				}
				units := make([]policyEvalUnit, sf.unitIdx+1)
				units[sf.unitIdx] = policyEvalUnit{
					isOrigin: sf.unitIdx == 0,
					hasFacts: true,
					snap:     h2FactSnapshot{surface: sf.surface, projectID: f.project.ID, msgBody: "hello"},
					facts:    messagepolicy.Facts{Surface: sf.surface, Message: messagepolicy.MessageFacts{Body: "hello"}},
				}
				rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
					ctx,
					[]matchedPolicyUnits{{policy: pol, unitIdxs: []int{sf.unitIdx}}},
					units,
					f.project.ID,
					messagepolicy.NewSendBudget(),
					messagepolicy.DefaultSystemOneSendBudget,
					sf.mode,
				)
				require.Len(t, rows, 1)
				assert.Equal(t, messagepolicy.ClassFailed, rows[0].classification.Class)
				assert.Equal(t, systemone.ReasonDialectDisabled, rows[0].classification.Reason)
				assert.Equal(t, messagepolicy.OutcomeAdmit, rows[0].outcome)
				require.NotNil(t, rows[0].classification.ChainProvenance)
				assert.Equal(t, messagepolicy.HandlingOutcomeFailed+systemone.ReasonDialectDisabled, rows[0].classification.ChainProvenance.ConsumerHandling)
			})
		}
	})

}

// TestShadowJobReachability_ASTGuard enforces EM ruling #3: proves that every
// production-constructed messagePolicyShadowJob in pkg/hub is built exclusively
// by buildMultiUnitShadowJob (which always populates shadowMatches) and that
// every production enqueueMessagePolicyShadow call receives a multi-unit job.
func TestShadowJobReachability_ASTGuard(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := readGuardScanDirs(".")
	require.NoError(t, err)

	var (
		shadowJobLitFuncs []string
		enqueueCallFuncs  []string
		buildMultiHasMat  bool
	)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", filepath.FromSlash(name)), nil, 0)
		require.NoError(t, err, "parse %s", name)

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if id, ok := node.Type.(*ast.Ident); ok && id.Name == "messagePolicyShadowJob" {
						shadowJobLitFuncs = append(shadowJobLitFuncs, fnName)
						if fnName == "buildMultiUnitShadowJob" {
							for _, elt := range node.Elts {
								if kv, ok := elt.(*ast.KeyValueExpr); ok {
									if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "shadowMatches" {
										buildMultiHasMat = true
									}
								}
							}
						}
					}
				case *ast.CallExpr:
					if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "enqueueMessagePolicyShadow" {
						enqueueCallFuncs = append(enqueueCallFuncs, fnName)
					}
				}
				return true
			})
		}
	}

	assert.Equal(t, []string{"buildMultiUnitShadowJob"}, shadowJobLitFuncs,
		"every production messagePolicyShadowJob must be constructed in buildMultiUnitShadowJob")
	assert.True(t, buildMultiHasMat, "buildMultiUnitShadowJob must populate shadowMatches")
	assert.ElementsMatch(t, []string{"recordAdmittedH2PolicyDecisions", "evaluateOriginMessagePolicies"}, enqueueCallFuncs,
		"production enqueueMessagePolicyShadow callers must only enqueue jobs built by buildMultiUnitShadowJob")
}
