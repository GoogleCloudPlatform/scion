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
	"fmt"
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

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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

func newMPChainP2Fixture(t *testing.T, policiesOn, chainsOn bool) *mpChainP2Fixture {
	t.Helper()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, policiesOn)
	setServerExperimentDefault(t, srv, experiments.MessagePolicyChains, chainsOn)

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
type normalizedDecisionRow struct {
	ProjectID      string
	PolicyID       string
	PolicyName     string
	PolicyRevision int64
	Mode           string
	Surface        string
	SenderKind     string
	SenderID       string
	RecipientKind  string
	RecipientID    string
	Class          string
	Action         string
	Reason         string
	CELErrorReason string
}

func normalizeDecision(d *store.MessagePolicyDecision) normalizedDecisionRow {
	return normalizedDecisionRow{
		ProjectID:      d.ProjectID,
		PolicyID:       d.PolicyID,
		PolicyName:     d.PolicyName,
		PolicyRevision: d.PolicyRevision,
		Mode:           d.Mode,
		Surface:        d.Surface,
		SenderKind:     d.SenderKind,
		SenderID:       d.SenderID,
		RecipientKind:  d.RecipientKind,
		RecipientID:    d.RecipientID,
		Class:          d.Class,
		Action:         d.Action,
		Reason:         d.Reason,
		CELErrorReason: d.CELErrorReason,
	}
}

// runLegacyBaselineRow computes the normalized decision row produced by today's
// evalOneMessagePolicyWithFacts path for differential comparison against P2.
func (f *mpChainP2Fixture) runLegacyBaselineRow(
	ctx context.Context,
	pol *store.MessagePolicy,
	snap h2FactSnapshot,
	u *policyEvalUnit,
	budget *ruleengine.BudgetTracker,
	mode string,
) (normalizedDecisionRow, string, string) {
	bodyTruncated := len(snap.msgBody) > messagepolicy.MaxBodyBytes
	var cls messagepolicy.Classification
	switch {
	case bodyTruncated:
		cls = messagepolicy.Classification{Class: messagepolicy.ClassFailed, Reason: messagepolicy.ReasonBodyTruncated}
	case u.factsUnavailable:
		cls = messagepolicy.Classification{Class: messagepolicy.ClassFailed, Reason: messagepolicy.ReasonFactsUnavailable}
	default:
		cls = f.srv.evalOneMessagePolicyWithFacts(ctx, pol, f.project.ID, u.facts, u.act, budget, messagepolicy.DefaultSystemOneSendBudget)
	}
	outcome := messagepolicy.ResolveOutcome(cls.Class, cls.Reason, pol.OnUncertain, pol.OnFailed, pol.OnFailedReasons)
	action := store.MessagePolicyActionAdmitted
	if mode == store.MessagePolicyModeShadow {
		action = store.MessagePolicyActionShadow
	} else if outcome == messagepolicy.OutcomeReject {
		action = store.MessagePolicyActionRejected
	}
	tplData := messagepolicy.TemplateData{
		Policy:    pol.Name,
		Recipient: snap.recipientSlug,
	}
	dec := buildMessagePolicyDecisionRecord(pol, snap, "", cls, action, outcome, tplData, 0)
	rejReason := renderClassificationRejectReason(pol, cls, tplData)
	rejRem := renderClassificationRejectRemediation(pol, cls, tplData)
	return normalizeDecision(dec), rejReason, rejRem
}

// TestLegacyParity_Matrix differentially compares today's evalOneMessagePolicyWithFacts
// path against the P2 chain path across SP1 §1.3 CEL-only cases (L1, L3, L4, L5,
// L6, L8, L12, L13, L16, L18, L19, L20) on E1/E2, E3a/b/c, copy units, and shadow.
func TestLegacyParity_Matrix(t *testing.T) {
	ctx := context.Background()

	t.Run("L1_L3_L4_L5_L6_L8_L19_differential_across_all_paths", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, false) // flag OFF proves SP1 §1.8 legacy-mapped is NOT flag-gated

		type pathSpec struct {
			name     string
			surface  string
			mode     string
			unitIdx  int
			recipKnd string
			recipID  string
			recipSlg string
		}
		paths := []pathSpec{
			{name: "E1_agent_to_user", surface: store.MessagePolicySurfaceAgentToUser, mode: store.MessagePolicyModeEnforce, unitIdx: 0, recipKnd: "user", recipID: f.alice.ID, recipSlg: "alice-p2"},
			{name: "E2_agent_to_conv", surface: store.MessagePolicySurfaceAgentToConversation, mode: store.MessagePolicyModeEnforce, unitIdx: 0, recipKnd: "conversation", recipID: f.conv.ID, recipSlg: f.conv.DisplayName},
			{name: "E3_agent_dm", surface: store.MessagePolicySurfaceAgentDM, mode: store.MessagePolicyModeEnforce, unitIdx: 0, recipKnd: "agent", recipID: f.peer.ID, recipSlg: f.peer.Slug},
			{name: "copy_mention_delivery", surface: store.MessagePolicySurfaceMentionDelivery, mode: store.MessagePolicyModeEnforce, unitIdx: 1, recipKnd: "agent", recipID: f.peer.ID, recipSlg: f.peer.Slug},
			{name: "shadow_agent_to_user", surface: store.MessagePolicySurfaceAgentToUser, mode: store.MessagePolicyModeShadow, unitIdx: 0, recipKnd: "user", recipID: f.alice.ID, recipSlg: "alice-p2"},
		}

		cases := []struct {
			name            string
			rule            string
			body            string
			factsUnavail    bool
			onFailed        string
			onFailedReasons map[string]string
			rejectReason    string
			rejectRem       string
			exhaustBudget   bool
			cancelCtx       bool
			expectChainProv bool
		}{
			{
				name:            "L1_L5_violation_with_templates",
				rule:            `message.body.contains("FORBIDDEN")`,
				body:            "contains FORBIDDEN text",
				onFailed:        store.MessagePolicyOutcomeReject,
				rejectReason:    "Blocked by {policy} for {recipient}",
				rejectRem:       "Remove secret before sending to {recipient}",
				expectChainProv: true,
			},
			{
				name:            "L1_pass",
				rule:            `message.body.contains("FORBIDDEN")`,
				body:            "clean message",
				onFailed:        store.MessagePolicyOutcomeReject,
				expectChainProv: true,
			},
			{
				name:            "L3_L19_missing_judgment_key_on_failed_reasons_admit",
				rule:            `judgment_flags["missing"] == true`,
				body:            "hello",
				onFailed:        store.MessagePolicyOutcomeReject,
				onFailedReasons: map[string]string{celengine.ReasonMissingInput: store.MessagePolicyOutcomeAdmit},
				expectChainProv: true,
			},
			{
				name:            "L19_empty_judgment_maps",
				rule:            `size(judgment_flags) == 0 && size(judgment_labels) == 0 && size(judgment_scores) == 0`,
				body:            "hello",
				onFailed:        store.MessagePolicyOutcomeReject,
				expectChainProv: true,
			},
			{
				name:            "L4_budget_exhausted",
				rule:            `true`,
				body:            "hello",
				onFailed:        store.MessagePolicyOutcomeAdmit,
				exhaustBudget:   true,
				expectChainProv: true,
			},
			{
				name:            "L4_canceled_ctx",
				rule:            `true`,
				body:            "hello",
				onFailed:        store.MessagePolicyOutcomeReject,
				cancelCtx:       true,
				expectChainProv: true,
			},
			{
				name:            "L6_facts_unavailable",
				rule:            `true`,
				body:            "hello",
				factsUnavail:    true,
				onFailed:        store.MessagePolicyOutcomeAdmit,
				expectChainProv: false,
			},
			{
				name:            "L8_body_truncated",
				rule:            `true`,
				body:            strings.Repeat("x", messagepolicy.MaxBodyBytes+1),
				onFailed:        store.MessagePolicyOutcomeReject,
				expectChainProv: false,
			},
		}

		for _, ps := range paths {
			for ci, tc := range cases {
				t.Run(ps.name+"/"+tc.name, func(t *testing.T) {
					pol := store.MessagePolicy{
						ID:                tid(fmt.Sprintf("p2-par-%s-%d", ps.name, ci)),
						ProjectID:         f.project.ID,
						Name:              fmt.Sprintf("par-%d", ci),
						Revision:          1,
						Enabled:           true,
						Mode:              ps.mode,
						Scope:             store.MessagePolicyScope{Surfaces: []string{ps.surface}},
						ViolationRule:     tc.rule,
						OnFailed:          tc.onFailed,
						OnFailedReasons:   tc.onFailedReasons,
						RejectReason:      tc.rejectReason,
						RejectRemediation: tc.rejectRem,
					}
					snap := h2FactSnapshot{
						surface:       ps.surface,
						projectID:     f.project.ID,
						senderID:      f.sender.ID,
						senderSlug:    f.sender.Slug,
						recipientKind: ps.recipKnd,
						recipientID:   ps.recipID,
						recipientSlug: ps.recipSlg,
						msgType:       "message",
						introBody:     tc.body,
						msgBody:       tc.body,
					}
					facts := messagepolicy.Facts{
						Surface: ps.surface,
						Sender:  messagepolicy.SenderFacts{Kind: "agent", ID: f.sender.ID, Slug: f.sender.Slug, ProjectID: f.project.ID},
						Recipient: messagepolicy.RecipientFacts{
							Kind: ps.recipKnd,
							ID:   ps.recipID,
							Slug: ps.recipSlg,
						},
						Message: messagepolicy.MessageFacts{Type: "message", Body: tc.body},
					}
					unit := policyEvalUnit{
						isOrigin:         ps.unitIdx == 0,
						snap:             snap,
						facts:            facts,
						act:              messagepolicy.NewActivation(facts),
						hasFacts:         !tc.factsUnavail,
						factsUnavailable: tc.factsUnavail,
					}
					units := make([]policyEvalUnit, ps.unitIdx+1)
					units[ps.unitIdx] = unit

					evalCtx := ctx
					if tc.cancelCtx {
						var cancel context.CancelFunc
						evalCtx, cancel = context.WithCancel(ctx)
						cancel()
					}
					mkBudget := func() *ruleengine.BudgetTracker {
						if tc.exhaustBudget {
							tr := ruleengine.NewBudgetTracker(time.Nanosecond)
							tr.Charge(time.Millisecond)
							return tr
						}
						return messagepolicy.NewSendBudget()
					}

					// Baseline (today's evalOneMessagePolicyWithFacts path).
					baseRow, baseRejReason, baseRejRem := f.runLegacyBaselineRow(evalCtx, &pol, snap, &unit, mkBudget(), ps.mode)

					// P2 chain path (evaluateMatchedPoliciesAcrossUnits).
					rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
						evalCtx,
						[]matchedPolicyUnits{{policy: pol, unitIdxs: []int{ps.unitIdx}}},
						units,
						f.project.ID,
						mkBudget(),
						messagepolicy.DefaultSystemOneSendBudget,
						ps.mode,
					)
					require.Len(t, rows, 1)
					r := rows[0]
					action := store.MessagePolicyActionAdmitted
					if ps.mode == store.MessagePolicyModeShadow {
						action = store.MessagePolicyActionShadow
					} else if r.outcome == messagepolicy.OutcomeReject {
						action = store.MessagePolicyActionRejected
					}
					tplData := messagepolicy.TemplateData{Policy: pol.Name, Recipient: snap.recipientSlug}
					gotDec := buildMessagePolicyDecisionRecord(&pol, snap, "", r.classification, action, r.outcome, tplData, r.elapsed)
					gotRow := normalizeDecision(gotDec)

					assert.Equal(t, baseRow, gotRow, "normalized decision row must match legacy baseline")
					assert.Equal(t, baseRejReason, renderClassificationRejectReason(&pol, r.classification, tplData))
					assert.Equal(t, baseRejRem, renderClassificationRejectRemediation(&pol, r.classification, tplData))

					if tc.expectChainProv {
						require.NotNil(t, r.classification.ChainProvenance)
						assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, r.classification.ChainProvenance.Source)
						require.NotEmpty(t, gotDec.Chain)
					}
				})
			}
		}
	})

	t.Run("L13_cap_rows_and_L18_name_order_422_byte_identical", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, false)

		// Create 11 enforce legacy CEL-only policies; "alpha-01" and "beta-02" both
		// reject -> L18 requires sender sees "alpha-01" (name ASC), and policy 11
		// produces a policy_cap_exceeded row (L13).
		for i := 1; i <= 11; i++ {
			name := fmt.Sprintf("pol-%02d", i)
			rule := `false`
			reason := ""
			rem := ""
			if i == 2 || i == 5 {
				rule = `message.body.contains("BLOCK")`
				reason = fmt.Sprintf("Blocked by {policy} for {recipient} (#%d)", i)
				rem = fmt.Sprintf("Fix #%d for {recipient}", i)
			}
			require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
				ProjectID:         f.project.ID,
				Name:              name,
				Enabled:           true,
				Mode:              store.MessagePolicyModeEnforce,
				Scope:             store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
				ViolationRule:     rule,
				OnFailed:          store.MessagePolicyOutcomeAdmit,
				RejectReason:      reason,
				RejectRemediation: rem,
			}))
		}

		_, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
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
				introBody:     "please BLOCK this",
				msgBody:       "please BLOCK this",
			},
		})
		require.NotNil(t, rej)
		assert.Equal(t, http.StatusUnprocessableEntity, rej.httpStatus)
		assert.Equal(t, string(MessageDenialPolicyRejected), rej.code)
		assert.Equal(t, "Blocked by pol-02 for peer-one (#2)", rej.message)
		wantDetails := map[string]interface{}{
			"policy":          "pol-02",
			"policy_revision": int64(1),
			"class":           messagepolicy.ClassViolation,
			"remediation":     "Fix #2 for peer-one",
		}
		wantJSON, err := json.Marshal(wantDetails)
		require.NoError(t, err)
		gotJSON, err := json.Marshal(rej.details)
		require.NoError(t, err)
		assert.Equal(t, string(wantJSON), string(gotJSON), "422 details must be byte-identical to legacy")

		decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
		}, store.ListOptions{Limit: 20})
		require.NoError(t, err)
		require.Len(t, decs.Items, 11, "10 active + 1 policy_cap_exceeded row (L13)")
		var capRows int
		for _, d := range decs.Items {
			if d.CELErrorReason == messagepolicy.ReasonPolicyCapExceeded {
				capRows++
				assert.Equal(t, "pol-11", d.PolicyName)
			}
		}
		assert.Equal(t, 1, capRows)
	})

	t.Run("L16_CEL_only_uses_request_ctx_not_soCtx", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		// Tiny soBudget causes soCtx to expire immediately; CEL-only policy must
		// still run under request ctx and NOT be canceled (A1 P9 / L16).
		f.srv.messagePolicyGate.newSystemOneBudget = func() time.Duration { return time.Nanosecond }

		pol := store.MessagePolicy{
			ID:            tid("p2-l16-cel"),
			ProjectID:     f.project.ID,
			Name:          "l16-cel-only",
			Revision:      1,
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			ViolationRule: `message.body.contains("TRIGGER")`,
			OnFailed:      store.MessagePolicyOutcomeAdmit,
		}
		snap := h2FactSnapshot{
			surface:       store.MessagePolicySurfaceAgentToUser,
			projectID:     f.project.ID,
			senderID:      f.sender.ID,
			senderSlug:    f.sender.Slug,
			recipientKind: "user",
			recipientID:   f.alice.ID,
			recipientSlug: "alice-p2",
			msgBody:       "TRIGGER",
			introBody:     "TRIGGER",
		}
		facts := messagepolicy.Facts{
			Surface: snap.surface,
			Message: messagepolicy.MessageFacts{Body: snap.msgBody},
		}
		// Sleep past soBudget before calling isn't needed: evaluateMatchedPoliciesAcrossUnits
		// creates soCtx with 1ns timeout at top; let's also add a dummy S1 policy
		// whose evalOverride waits 5ms so soCtx is guaranteed expired before CEL-only runs.
		s1Pol := store.MessagePolicy{
			ID:            tid("p2-l16-s1"),
			ProjectID:     f.project.ID,
			Name:          "a-s1-slow",
			Revision:      1,
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			ViolationRule: `false`,
			SystemOneRule: `{"version":1,"inputs":["message.body"],"questions":[]}`,
			OnFailed:      store.MessagePolicyOutcomeAdmit,
		}
		f.srv.messagePolicyGate.evalOverride = func(evalCtx context.Context, p *store.MessagePolicy, _ messagepolicy.Activation, _ *ruleengine.BudgetTracker) (messagepolicy.Classification, bool) {
			if p.ID == s1Pol.ID {
				time.Sleep(5 * time.Millisecond)
				return messagepolicy.Classification{Class: messagepolicy.ClassFailed, Reason: celengine.ReasonCanceled}, true
			}
			return messagepolicy.Classification{}, false
		}

		rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
			ctx,
			[]matchedPolicyUnits{
				{policy: s1Pol, unitIdxs: []int{0}},
				{policy: pol, unitIdxs: []int{0}},
			},
			[]policyEvalUnit{{isOrigin: true, snap: snap, facts: facts, act: messagepolicy.NewActivation(facts), hasFacts: true}},
			f.project.ID,
			messagepolicy.NewSendBudget(),
			time.Nanosecond,
			store.MessagePolicyModeEnforce,
		)
		require.Len(t, rows, 2)
		assert.Equal(t, messagepolicy.ClassViolation, rows[1].classification.Class, "CEL-only policy must run under request ctx, not expired soCtx (L16)")
		require.NotNil(t, rows[1].classification.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, rows[1].classification.ChainProvenance.Source)
	})

	t.Run("L20_S1_batches_precede_CEL_only_rows_pinned_with_budget_seam", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, false)

		var orderMu sync.Mutex
		var evalOrder []string

		// Name CEL-only policy "aaa-cel" (sorts BEFORE "zzz-s1") to prove that
		// S1 batch phase still runs before CEL-only rows even when CEL sorts first.
		celPol := store.MessagePolicy{
			ID:            tid("p2-l20-cel"),
			ProjectID:     f.project.ID,
			Name:          "aaa-cel",
			Revision:      1,
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			ViolationRule: `false`,
			OnFailed:      store.MessagePolicyOutcomeAdmit,
		}
		s1Pol := store.MessagePolicy{
			ID:            tid("p2-l20-s1"),
			ProjectID:     f.project.ID,
			Name:          "zzz-s1",
			Revision:      1,
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			ViolationRule: `false`,
			SystemOneRule: `{"version":1,"inputs":["message.body"],"questions":[]}`,
			OnFailed:      store.MessagePolicyOutcomeAdmit,
		}

		// Pin with newSendBudget seam: S1 exhausts the shared CEL tracker, so
		// the CEL-only policy that runs after S1 sees budget_exhausted (L20).
		f.srv.messagePolicyGate.newSendBudget = func() *ruleengine.BudgetTracker {
			return ruleengine.NewBudgetTracker(10 * time.Millisecond)
		}
		f.srv.messagePolicyGate.evalOverride = func(_ context.Context, p *store.MessagePolicy, _ messagepolicy.Activation, tracker *ruleengine.BudgetTracker) (messagepolicy.Classification, bool) {
			if p.ID == s1Pol.ID {
				orderMu.Lock()
				evalOrder = append(evalOrder, "s1")
				orderMu.Unlock()
				tracker.Charge(20 * time.Millisecond) // exhaust shared tracker
				return messagepolicy.Classification{Class: messagepolicy.ClassPass}, true
			}
			orderMu.Lock()
			evalOrder = append(evalOrder, "cel")
			orderMu.Unlock()
			return messagepolicy.Classification{}, false
		}

		snap := h2FactSnapshot{
			surface:       store.MessagePolicySurfaceAgentToUser,
			projectID:     f.project.ID,
			senderID:      f.sender.ID,
			senderSlug:    f.sender.Slug,
			recipientKind: "user",
			recipientID:   f.alice.ID,
			recipientSlug: "alice-p2",
			msgBody:       "hello",
			introBody:     "hello",
		}
		facts := messagepolicy.Facts{Surface: snap.surface, Message: messagepolicy.MessageFacts{Body: snap.msgBody}}
		budget := f.srv.messagePolicyGate.makeSendBudget()
		rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
			ctx,
			[]matchedPolicyUnits{
				{policy: celPol, unitIdxs: []int{0}},
				{policy: s1Pol, unitIdxs: []int{0}},
			},
			[]policyEvalUnit{{isOrigin: true, snap: snap, facts: facts, act: messagepolicy.NewActivation(facts), hasFacts: true}},
			f.project.ID,
			budget,
			messagepolicy.DefaultSystemOneSendBudget,
			store.MessagePolicyModeEnforce,
		)
		require.Len(t, rows, 2)
		assert.Equal(t, []string{"s1", "cel"}, evalOrder, "S1 batches must run before CEL-only rows (L20)")
		assert.Equal(t, messagepolicy.ClassFailed, rows[0].classification.Class)
		assert.Equal(t, messagepolicy.ReasonBudgetExhausted, rows[0].classification.Reason)
	})
}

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
// - seeded judgment-step, v:2, and unknown-role chains -> failed/chain_unsupported via on_failed* with no run on every path;
// - flag off -> failed/chain_disabled on every path while legacy CEL-only policies evaluate unchanged;
// - dormant single-unit shadow path forces chain rows to chain_unsupported/chain_disabled (never sentinel).
func TestMessagePolicyChainsP2_BoundaryAndFlagOff(t *testing.T) {
	ctx := context.Background()

	t.Run("unsupported_shapes_on_every_path", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)

		unsupportedChains := []struct {
			name  string
			chain *store.MessagePolicyChain
		}{
			{
				name: "judgment_step",
				chain: &store.MessagePolicyChain{
					Version: store.MessagePolicyChainVersion,
					Steps: []store.MessagePolicyStep{
						{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
						{ID: "j2", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
						{ID: "j3", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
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

	t.Run("flag_off_chain_disabled_while_legacy_CEL_only_evaluates_unchanged", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, false)

		chainPol := store.MessagePolicy{
			ID:            tid("p2-flagoff-chain"),
			ProjectID:     f.project.ID,
			Name:          "chain-off",
			Revision:      1,
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM, store.MessagePolicySurfaceMentionDelivery}},
			ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
			Chain: &store.MessagePolicyChain{
				Version: store.MessagePolicyChainVersion,
				Steps:   []store.MessagePolicyStep{{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "false"}},
			},
			OnFailed: store.MessagePolicyOutcomeAdmit,
		}
		legacyPol := store.MessagePolicy{
			ID:            tid("p2-flagoff-legacy"),
			ProjectID:     f.project.ID,
			Name:          "legacy-still-enforces",
			Revision:      1,
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM, store.MessagePolicySurfaceMentionDelivery}},
			ViolationRule: `message.body.contains("BAD")`,
			OnFailed:      store.MessagePolicyOutcomeReject,
		}

		for _, tc := range []struct {
			name    string
			surface string
			mode    string
			unitIdx int
		}{
			{"agent_dm", store.MessagePolicySurfaceAgentDM, store.MessagePolicyModeEnforce, 0},
			{"copy", store.MessagePolicySurfaceMentionDelivery, store.MessagePolicyModeEnforce, 1},
			{"shadow", store.MessagePolicySurfaceAgentDM, store.MessagePolicyModeShadow, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				units := make([]policyEvalUnit, tc.unitIdx+1)
				units[tc.unitIdx] = policyEvalUnit{
					isOrigin: tc.unitIdx == 0,
					hasFacts: true,
					snap:     h2FactSnapshot{surface: tc.surface, projectID: f.project.ID, msgBody: "BAD"},
					facts:    messagepolicy.Facts{Surface: tc.surface, Message: messagepolicy.MessageFacts{Body: "BAD"}},
				}
				rows := f.srv.evaluateMatchedPoliciesAcrossUnits(
					ctx,
					[]matchedPolicyUnits{
						{policy: chainPol, unitIdxs: []int{tc.unitIdx}},
						{policy: legacyPol, unitIdxs: []int{tc.unitIdx}},
					},
					units,
					f.project.ID,
					messagepolicy.NewSendBudget(),
					messagepolicy.DefaultSystemOneSendBudget,
					tc.mode,
				)
				require.Len(t, rows, 2)
				// Chain-native policy: failed/chain_disabled.
				assert.Equal(t, messagepolicy.ClassFailed, rows[0].classification.Class)
				assert.Equal(t, messagepolicy.ReasonChainDisabled, rows[0].classification.Reason)
				// Legacy CEL-only policy: NOT flag-gated, evaluates to ClassViolation with source=legacy_mapped.
				assert.Equal(t, messagepolicy.ClassViolation, rows[1].classification.Class)
				require.NotNil(t, rows[1].classification.ChainProvenance)
				assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, rows[1].classification.ChainProvenance.Source)
			})
		}
	})

	t.Run("dormant_single_unit_shadow_path_forces_chain_unsupported_never_sentinel", func(t *testing.T) {
		f := newMPChainP2Fixture(t, true, true)
		pol := &store.MessagePolicy{
			ProjectID:     f.project.ID,
			Name:          "dormant-shadow-chain",
			Enabled:       true,
			Mode:          store.MessagePolicyModeShadow,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
			Chain: &store.MessagePolicyChain{
				Version: store.MessagePolicyChainVersion,
				Steps:   []store.MessagePolicyStep{{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: "false"}},
			},
			OnFailed: store.MessagePolicyOutcomeAdmit,
		}
		require.NoError(t, f.s.CreateMessagePolicy(ctx, pol))

		// Invoke dormant single-unit path directly (empty shadowMatches).
		f.srv.processMessagePolicyShadowJob(ctx, messagePolicyShadowJob{
			policies: []store.MessagePolicy{*pol},
			snapshot: h2FactSnapshot{
				surface:       store.MessagePolicySurfaceAgentToUser,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "user",
				recipientID:   f.alice.ID,
				recipientSlug: "alice-p2",
				msgBody:       "hello",
				introBody:     "hello",
			},
			hasFacts: true,
		})

		decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			PolicyID:  pol.ID,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Len(t, decs.Items, 1)
		assert.Equal(t, store.MessagePolicyClassFailed, decs.Items[0].Class)
		assert.Equal(t, messagepolicy.ReasonChainUnsupported, decs.Items[0].CELErrorReason)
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
