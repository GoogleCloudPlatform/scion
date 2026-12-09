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
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const oracleRuleProposalsExperimentName = "hub.rule_proposals"

type ruleProposalTestFixture struct {
	srv            *Server
	store          store.Store
	projectID      string
	owner          *store.User
	admin          *store.User
	adminBindingID string
	viewer         *store.User
	ownerAuth      UserIdentity
	adminAuth      UserIdentity
	viewerAuth     UserIdentity
	agentA         *store.Agent
	agentB         *store.Agent
	agentNone      *store.Agent
	agentAAuth     AgentIdentity
	agentBAuth     AgentIdentity
	agentNoneJWT   AgentIdentity
}

func setupRuleProposalTestFixture(t *testing.T) *ruleProposalTestFixture {
	t.Helper()
	srv, s := testServer(t)
	return setupRuleProposalTestFixtureOnServer(t, srv, s)
}

func setupRuleProposalTestFixtureOnServer(t *testing.T, srv *Server, s store.Store) *ruleProposalTestFixture {
	t.Helper()
	srv.SetHubID("test-hub-rp")
	srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
	srv.config.HubEndpoint = "https://hub-public.example.com"

	// Enable hub.triggers on srv.
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg

	ctx := context.Background()
	now := time.Now().UTC()

	mkUser := func(tag string) (*store.User, UserIdentity) {
		u := &store.User{
			ID:          tid("rp-" + tag),
			Email:       tag + "@rp.example.com",
			DisplayName: "RP " + tag,
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, s.CreateUser(ctx, u))
		return u, NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "session")
	}

	owner, ownerAuth := mkUser("owner")
	admin, adminAuth := mkUser("admin")
	viewer, viewerAuth := mkUser("viewer")

	proj := &store.Project{
		ID:      tid("rp-proj-1"),
		Name:    "RP Test Project",
		Slug:    "rp-test-project",
		OwnerID: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	bindRole := func(userID, roleName string) string {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		b, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        owner.ID,
			CreatedAt:        now,
		})
		require.NoError(t, err)
		return b.ID
	}
	bindRole(owner.ID, store.ProjectRoleOwner)
	adminBindingID := bindRole(admin.ID, store.ProjectRoleAdmin)
	bindRole(viewer.ID, store.ProjectRoleViewer)

	mkAgent := func(slug string, role AgentRole, scopes ...AgentTokenScope) (*store.Agent, AgentIdentity) {
		ag := &store.Agent{
			ID:        tid("rp-agent-" + slug),
			Slug:      slug,
			Name:      slug,
			ProjectID: proj.ID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: owner.ID,
			OwnerID:   owner.ID,
			Ancestry:  []string{owner.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(role),
			},
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		require.NoError(t, s.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            api.NewUUID(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   owner.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          string(role),
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			Active:        true,
			CreatedAt:     now,
		}))
		jwtID := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: ag.ID},
			ProjectID: proj.ID,
			Scopes:    scopes,
		}}
		return ag, jwtID
	}

	agentA, agentAAuth := mkAgent("agent-a", AgentRoleBaseline, ScopesForRole(AgentRoleBaseline)...)
	agentB, agentBAuth := mkAgent("agent-b", AgentRoleBaseline, ScopesForRole(AgentRoleBaseline)...)
	agentNone, agentNoneJWT := mkAgent("agent-ro", AgentRoleReadOnly, ScopesForRole(AgentRoleReadOnly)...)

	return &ruleProposalTestFixture{
		srv:            srv,
		store:          s,
		projectID:      proj.ID,
		owner:          owner,
		admin:          admin,
		adminBindingID: adminBindingID,
		viewer:         viewer,
		ownerAuth:      ownerAuth,
		adminAuth:      adminAuth,
		viewerAuth:     viewerAuth,
		agentA:         agentA,
		agentB:         agentB,
		agentNone:      agentNone,
		agentAAuth:     agentAAuth,
		agentBAuth:     agentBAuth,
		agentNoneJWT:   agentNoneJWT,
	}
}

func rpAuthoredRequest(t *testing.T, identity Identity, method, path string, body any) *http.Request {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := contextWithIdentity(req.Context(), identity)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(identity))
	return req.WithContext(ctx)
}

// enableRuleProposalsExperimentByName enables hub.rule_proposals on srv if
// registered, failing the test if the experiment is not yet registered.
func enableRuleProposalsExperimentByName(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	var active []experiments.Experiment
	found := false
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == oracleRuleProposalsExperimentName {
			e.Default = enabled
			found = true
		}
		active = append(active, e)
	}
	require.True(t, found, "experiment %q must be registered in experiments.Registry", oracleRuleProposalsExperimentName)
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func oracleProposalRequest(t *testing.T, srv *Server, auth Identity, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	req := rpAuthoredRequest(t, auth, method, path, body)
	rec := httptest.NewRecorder()
	srv.handleProjectRoutes(rec, req)
	return rec
}

func oracleCreateWebhookEndpoint(t *testing.T, f *ruleProposalTestFixture, owner Identity, name string) string {
	t.Helper()
	rec := oracleProposalRequest(t, f.srv, owner, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/webhook-endpoints",
		CreateWebhookEndpointRequest{
			Name:               name,
			AuthMode:           store.WebhookAuthModeHubToken,
			AllowProjectAgents: true,
		})
	require.Equal(t, http.StatusCreated, rec.Code, "create webhook endpoint %s failed: %s", name, rec.Body.String())
	var resp struct {
		ID       string `json:"id"`
		Endpoint struct {
			ID string `json:"id"`
		} `json:"endpoint"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	id := resp.ID
	if id == "" {
		id = resp.Endpoint.ID
	}
	require.NotEmpty(t, id, "webhook endpoint response: %s", rec.Body.String())
	return id
}

type oracleProposalSubmitResp struct {
	Proposed    bool   `json:"proposed"`
	DecisionRef string `json:"decisionRef"`
	Proposal    struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		Verb          string `json:"verb"`
		ContentDigest string `json:"contentDigest"`
		BaseRevision  *int64 `json:"baseRevision"`
	} `json:"proposal"`
}

// TestRuleProposalOracle_ClassifierKeepDirectProperty is oracle (iv):
// property test over action sets, match dialects, notify sinks, and caller
// delegation status verifying the fail-closed server-side keep_direct
// classifier. Any non-self target, unresolvable target, non-message action,
// System One element, or delegated credential MUST produce a proposal (202)
// rather than a direct trigger (201).
func TestRuleProposalOracle_ClassifierKeepDirectProperty(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableRuleProposalsExperimentByName(t, f.srv, true)
	ctx := context.Background()

	// Create a webhook endpoint owned by agentA so agentA can author triggers on it.
	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "oracle-ep")

	// Valid minimal System One JSON envelope for match rule testing.
	s1Spec := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"test-inst"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`

	type actionKind int
	const (
		actSelfByID actionKind = iota
		actSelfByName
		actOtherAgent
		actUnresolvable
		actDispatchAgent
	)

	type matchKind int
	const (
		matchEmpty matchKind = iota
		matchCELOnly
		matchSystemOneOnly
		matchMixedCELS1
		matchMixedS1CEL
	)

	type notifyKind int
	const (
		notifyNone notifyKind = iota
		notifySelf
		notifyOther
		notifyUnresolvable
	)

	buildAction := func(k actionKind) TriggerActionSpec {
		switch k {
		case actSelfByID:
			return TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi self"}
		case actSelfByName:
			return TriggerActionSpec{Type: store.TriggerActionMessage, AgentName: f.agentA.Slug, Message: "hi self by slug"}
		case actOtherAgent:
			return TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi other"}
		case actUnresolvable:
			return TriggerActionSpec{Type: store.TriggerActionMessage, AgentName: "nonexistent-agent-xyz", Message: "hi ghost"}
		case actDispatchAgent:
			return TriggerActionSpec{Type: store.TriggerActionDispatchAgent, AgentName: "worker", Template: "default", Task: "run"}
		default:
			panic("unexpected actionKind")
		}
	}

	buildMatch := func(k matchKind) *TriggerMatchSpec {
		switch k {
		case matchEmpty:
			return &TriggerMatchSpec{Types: []string{"webhook.received"}}
		case matchCELOnly:
			return &TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				},
			}
		case matchSystemOneOnly:
			return &TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: s1Spec},
				},
			}
		case matchMixedCELS1:
			return &TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
					{Dialect: "system_one", Expr: s1Spec},
				},
			}
		case matchMixedS1CEL:
			return &TriggerMatchSpec{
				Types: []string{"webhook.received"},
				Rules: []TriggerMatchRuleSpec{
					{Dialect: "system_one", Expr: s1Spec},
					{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				},
			}
		default:
			panic("unexpected matchKind")
		}
	}

	buildNotify := func(k notifyKind) *TriggerNotifySpec {
		switch k {
		case notifyNone:
			return nil
		case notifySelf:
			return &TriggerNotifySpec{AgentID: f.agentA.ID}
		case notifyOther:
			return &TriggerNotifySpec{AgentID: f.agentB.ID}
		case notifyUnresolvable:
			return &TriggerNotifySpec{AgentName: "ghost-notify-target"}
		default:
			panic("unexpected notifyKind")
		}
	}

	rng := rand.New(rand.NewPCG(9948, 2))
	// Run deterministic property cases covering all critical combinations + random draws.
	type testCase struct {
		name           string
		matchK         matchKind
		actionsK       []actionKind
		notifyK        notifyKind
		expectedDirect bool
	}

	cases := []testCase{
		{"cel_self_by_id", matchCELOnly, []actionKind{actSelfByID}, notifyNone, true},
		{"empty_match_self_by_name", matchEmpty, []actionKind{actSelfByName}, notifyNone, true},
		{"cel_two_self_actions", matchCELOnly, []actionKind{actSelfByID, actSelfByName}, notifySelf, true},
		{"cel_other_agent", matchCELOnly, []actionKind{actOtherAgent}, notifyNone, false},
		{"cel_unresolvable_target", matchCELOnly, []actionKind{actUnresolvable}, notifyNone, false},
		{"cel_self_plus_other", matchCELOnly, []actionKind{actSelfByID, actOtherAgent}, notifyNone, false},
		{"cel_self_plus_unresolvable", matchCELOnly, []actionKind{actSelfByID, actUnresolvable}, notifyNone, false},
		{"cel_dispatch_agent", matchCELOnly, []actionKind{actDispatchAgent}, notifyNone, false},
		{"system_one_self", matchSystemOneOnly, []actionKind{actSelfByID}, notifyNone, false},
		{"mixed_cel_s1_self", matchMixedCELS1, []actionKind{actSelfByID}, notifyNone, false},
		{"mixed_s1_cel_self", matchMixedS1CEL, []actionKind{actSelfByID}, notifyNone, false},
		{"cel_self_notify_other", matchCELOnly, []actionKind{actSelfByID}, notifyOther, false},
		{"cel_self_notify_unresolvable", matchCELOnly, []actionKind{actSelfByID}, notifyUnresolvable, false},
	}

	// Add 20 seeded random cases to exercise multi-action / multi-dialect combinations.
	for i := 0; i < 20; i++ {
		mk := matchKind(rng.IntN(5))
		nk := notifyKind(rng.IntN(4))
		nActs := 1 + rng.IntN(3)
		aks := make([]actionKind, nActs)
		allSelf := true
		for j := 0; j < nActs; j++ {
			ak := actionKind(rng.IntN(5))
			aks[j] = ak
			if ak != actSelfByID && ak != actSelfByName {
				allSelf = false
			}
		}
		celOnly := mk == matchEmpty || mk == matchCELOnly
		notifyOK := nk == notifyNone || nk == notifySelf
		cases = append(cases, testCase{
			name:           fmt.Sprintf("rand_%d", i),
			matchK:         mk,
			actionsK:       aks,
			notifyK:        nk,
			expectedDirect: celOnly && allSelf && notifyOK,
		})
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Clear pending proposals before each subtest so the pending cap doesn't interfere.
			existing, err := f.store.ListRuleProposals(ctx, store.RuleProposalFilter{
				ProjectID: f.projectID,
				Status:    store.RuleProposalStatusPending,
			}, store.ListOptions{Limit: 100})
			require.NoError(t, err)
			for _, p := range existing.Items {
				_, _, err := f.store.TransitionRuleProposalStatus(ctx, p.ID, store.RuleProposalStatusPending, store.RuleProposalStatusWithdrawn, store.RuleProposalTransition{})
				require.NoError(t, err)
			}

			specs := make([]TriggerActionSpec, len(tc.actionsK))
			for j, ak := range tc.actionsK {
				specs[j] = buildAction(ak)
			}
			body := CreateTriggerRequest{
				Name:    fmt.Sprintf("oracle-cls-%d-%s", i, tc.name),
				Source:  TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
				Match:   buildMatch(tc.matchK),
				Actions: &specs,
				Notify:  buildNotify(tc.notifyK),
			}

			rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
				"/api/v1/projects/"+f.projectID+"/triggers", body)

			if tc.expectedDirect {
				require.Equal(t, http.StatusCreated, rec.Code, "expected direct 201 for %s, got %d: %s", tc.name, rec.Code, rec.Body.String())
			} else {
				require.Equal(t, http.StatusAccepted, rec.Code, "expected proposal 202 for %s, got %d: %s", tc.name, rec.Code, rec.Body.String())
				var resp oracleProposalSubmitResp
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.True(t, resp.Proposed)
				assert.Equal(t, store.RuleProposalStatusPending, resp.Proposal.Status)
				assert.NotEmpty(t, resp.Proposal.ID)
				assert.NotEmpty(t, resp.Proposal.ContentDigest)
				// Verify no trigger with this name was created.
				_, gerr := f.store.GetTriggerByName(ctx, f.projectID, body.Name)
				assert.ErrorIs(t, gerr, store.ErrNotFound, "proposal must not create live trigger")
			}
		})
	}

	// O-4: non-CEL subject.dialect must NOT satisfy keep_direct (even when
	// match rules are CEL and all actions are message-to-self).
	t.Run("subject_dialect_non_cel_not_keep_direct", func(t *testing.T) {
		selfAction := []TriggerActionSpec{{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "self"}}
		assert.True(t, f.srv.classifyTriggerKeepDirect(ctx, f.projectID, f.agentAAuth, nil, "", selfAction, nil),
			"empty subject dialect defaults to cel and stays keep_direct")
		assert.True(t, f.srv.classifyTriggerKeepDirect(ctx, f.projectID, f.agentAAuth, nil, "cel", selfAction, nil),
			"explicit cel subject dialect stays keep_direct")
		assert.False(t, f.srv.classifyTriggerKeepDirect(ctx, f.projectID, f.agentAAuth, nil, "system_one", selfAction, nil),
			"non-cel subject dialect must NOT satisfy keep_direct")
		assert.False(t, f.srv.classifyTriggerKeepDirect(ctx, f.projectID, f.agentAAuth, nil, "future_io_dialect", selfAction, nil),
			"unknown subject dialect must fail closed")
	})
}

// TestRuleProposalOracle_ConcurrentApprovalsSingleWinner is oracle (ii):
// N concurrent approvals of one pending proposal ⇒ exactly 1 succeeds (200)
// and creates 1 trigger attributed to the approver; all other N-1 return 409.
// Must pass under -race.
func TestRuleProposalOracle_ConcurrentApprovalsSingleWinner(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableRuleProposalsExperimentByName(t, f.srv, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "oracle-conc-ep")

	// Agent A submits a trigger targeting Agent B ⇒ proposal (202).
	submitBody := CreateTriggerRequest{
		Name:   "oracle-concurrent-trigger",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hello B"},
	}
	subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers", submitBody)
	require.Equal(t, http.StatusAccepted, subRec.Code, "submit failed: %s", subRec.Body.String())

	var subResp oracleProposalSubmitResp
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
	require.NotEmpty(t, subResp.Proposal.ID)
	require.NotEmpty(t, subResp.Proposal.ContentDigest)

	const racers = 8
	start := make(chan struct{})
	codes := make([]int, racers)
	bodies := make([]string, racers)
	var wg sync.WaitGroup
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
				map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
			codes[i] = rec.Code
			bodies[i] = rec.Body.String()
		}()
	}
	close(start)
	wg.Wait()

	okCount := 0
	conflictCount := 0
	for i, c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Errorf("racer %d got unexpected status %d: %s", i, c, bodies[i])
		}
	}
	assert.Equal(t, 1, okCount, "exactly one concurrent approver must succeed")
	assert.Equal(t, racers-1, conflictCount, "all losing concurrent approvers must receive 409")

	// Verify exactly 1 trigger exists and is attributed to owner.
	tr, err := f.store.GetTriggerByName(ctx, f.projectID, submitBody.Name)
	require.NoError(t, err)
	assert.Equal(t, f.owner.ID, tr.CreatedBy)
	assert.Equal(t, store.DelegationPrincipalUser, tr.InitiatorPrincipalKind)
	assert.Equal(t, f.owner.ID, tr.InitiatorPrincipalID)

	// Verify proposal is approved.
	prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusApproved, prop.Status)
}

// TestRuleProposalOracle_DigestAndBaseProjectionBinding is oracle (iii):
// Any content digest mismatch OR any change to any projected field of the
// target trigger (including name, description, status/pause/resume, source,
// match, subject, actions, notify, maxFiresPerMinute, or target deletion)
// between proposal creation and approval MUST fail with 409 proposal_stale,
// transition the proposal to stale, and never apply the proposal.
func TestRuleProposalOracle_DigestAndBaseProjectionBinding(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableRuleProposalsExperimentByName(t, f.srv, true)
	ctx := context.Background()

	ep1ID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "oracle-bind-ep1")
	ep2ID := oracleCreateWebhookEndpoint(t, f, f.ownerAuth, "oracle-bind-ep2")

	// Helper to create a fresh baseline trigger held by agentA (keep_direct
	// message-to-self, so agentA has read access per R2 and can propose PATCHes).
	createBaseline := func(t *testing.T, name string) *store.Trigger {
		t.Helper()
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:        name,
				Description: "baseline desc",
				Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep1ID},
				Match: &TriggerMatchSpec{
					Types: []string{"webhook.received"},
					Rules: []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type == "webhook.received"`}},
				},
				Action:            TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "initial"},
				MaxFiresPerMinute: 10,
			})
		require.Equal(t, http.StatusCreated, rec.Code, "baseline create failed: %s", rec.Body.String())
		tr, err := f.store.GetTriggerByName(ctx, f.projectID, name)
		require.NoError(t, err)
		return tr
	}

	// Sub-oracle A: digest mismatch on create proposal.
	t.Run("digest_mismatch_on_create", func(t *testing.T) {
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:   "oracle-digest-mismatch",
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep1ID},
				Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hello"},
			})
		require.Equal(t, http.StatusAccepted, subRec.Code, "submit failed: %s", subRec.Body.String())
		var subResp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

		badDigest := "sha256:" + strings.Repeat("0", 64)
		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": badDigest})
		require.Equal(t, http.StatusConflict, appRec.Code, "expected 409 stale, got %d: %s", appRec.Code, appRec.Body.String())

		prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusStale, prop.Status)

		_, gerr := f.store.GetTriggerByName(ctx, f.projectID, "oracle-digest-mismatch")
		assert.ErrorIs(t, gerr, store.ErrNotFound, "stale create proposal must not apply")
	})

	// Sub-oracle B: drift on EVERY projected field between proposal and approval.
	mutations := []struct {
		name   string
		mutate func(t *testing.T, tr *store.Trigger)
	}{
		{
			name: "description_only_no_rev_bump",
			mutate: func(t *testing.T, tr *store.Trigger) {
				d := "mutated desc"
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{Description: &d})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "name_only_no_rev_bump",
			mutate: func(t *testing.T, tr *store.Trigger) {
				n := tr.Name + "-renamed"
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{Name: &n})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "pause_no_rev_bump",
			mutate: func(t *testing.T, tr *store.Trigger) {
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "source_changed",
			mutate: func(t *testing.T, tr *store.Trigger) {
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep2ID}})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "match_rules_changed",
			mutate: func(t *testing.T, tr *store.Trigger) {
				rules := []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type != ""`}}
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Rules: &rules}})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "action_changed",
			mutate: func(t *testing.T, tr *store.Trigger) {
				act := TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "mutated msg"}
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{Action: &act})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "max_fires_changed",
			mutate: func(t *testing.T, tr *store.Trigger) {
				v := 25
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{MaxFiresPerMinute: &v})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "notify_changed",
			mutate: func(t *testing.T, tr *store.Trigger) {
				u := false
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
					UpdateTriggerRequest{Notify: &TriggerNotifyPatchSpec{UserNotice: &u}})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name: "target_deleted",
			mutate: func(t *testing.T, tr *store.Trigger) {
				rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodDelete,
					"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
				require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			},
		},
	}

	for i, m := range mutations {
		t.Run("drift_"+m.name, func(t *testing.T) {
			tr := createBaseline(t, fmt.Sprintf("oracle-drift-%d-%s", i, m.name))

			// Agent A proposes an update to the trigger.
			newDesc := "proposed desc by agent"
			subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
				UpdateTriggerRequest{Description: &newDesc})
			require.Equal(t, http.StatusAccepted, subRec.Code, "patch proposal failed: %s", subRec.Body.String())
			var subResp oracleProposalSubmitResp
			require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

			// Mutate the target trigger between proposal and approval.
			m.mutate(t, tr)

			// Snapshot target right before approval (if not deleted).
			beforeApprove, beforeErr := f.store.GetTrigger(ctx, tr.ID)

			// Attempt to approve — MUST fail with 409 proposal_stale.
			appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
				map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
			require.Equal(t, http.StatusConflict, appRec.Code,
				"drift (%s) must return 409 stale, got %d: %s", m.name, appRec.Code, appRec.Body.String())

			prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
			require.NoError(t, err)
			assert.Equal(t, store.RuleProposalStatusStale, prop.Status, "proposal must transition to stale on drift (%s)", m.name)

			// Target must not have been modified by the rejected approval.
			afterApprove, afterErr := f.store.GetTrigger(ctx, tr.ID)
			if beforeErr != nil {
				assert.ErrorIs(t, afterErr, store.ErrNotFound)
			} else {
				require.NoError(t, afterErr)
				assert.Equal(t, beforeApprove.Description, afterApprove.Description)
				assert.Equal(t, beforeApprove.Name, afterApprove.Name)
				assert.Equal(t, beforeApprove.Status, afterApprove.Status)
				assert.Equal(t, beforeApprove.AuthorizationRevision, afterApprove.AuthorizationRevision)
			}
		})
	}

	// Sub-oracle C (R6): in-tx drift between pre-tx check and commit inside
	// ruleProposalApproveBeforeTxHook (kills M8: removing in-tx revision &
	// projection digest re-check).
	t.Run("in_tx_drift_name_only_update", func(t *testing.T) {
		tr := createBaseline(t, "oracle-intx-name")
		newDesc := "should not apply after in-tx name drift"
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
			UpdateTriggerRequest{Description: &newDesc})
		require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
		var subResp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

		f.srv.ruleProposalApproveBeforeTxHook = func(hctx context.Context) {
			renamed := "oracle-intx-name-drifted"
			rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
				UpdateTriggerRequest{Name: &renamed})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}
		defer func() { f.srv.ruleProposalApproveBeforeTxHook = nil }()

		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
		require.Equal(t, http.StatusConflict, appRec.Code, "in-tx name drift must return 409 stale: %s", appRec.Body.String())

		prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusStale, prop.Status)

		after, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, "oracle-intx-name-drifted", after.Name)
		assert.Equal(t, "baseline desc", after.Description, "drifted proposal must not overwrite description")
	})

	t.Run("in_tx_drift_status_pause_update", func(t *testing.T) {
		tr := createBaseline(t, "oracle-intx-pause")
		newDesc := "should not apply after in-tx pause drift"
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
			UpdateTriggerRequest{Description: &newDesc})
		require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
		var subResp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

		f.srv.ruleProposalApproveBeforeTxHook = func(hctx context.Context) {
			rec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}
		defer func() { f.srv.ruleProposalApproveBeforeTxHook = nil }()

		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
		require.Equal(t, http.StatusConflict, appRec.Code, "in-tx pause drift must return 409 stale: %s", appRec.Body.String())

		after, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, after.Status)
		assert.Equal(t, "baseline desc", after.Description)
	})

	t.Run("in_tx_drift_on_delete_and_enable_verbs", func(t *testing.T) {
		// Create a non-keep_direct trigger held by agentA (flag off briefly) so
		// agentA can propose DELETE and PAUSE against it.
		enableRuleProposalsExperimentByName(t, f.srv, false)
		rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers",
			CreateTriggerRequest{
				Name:        "oracle-intx-del-en",
				Description: "before-drift",
				Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep1ID},
				Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
				Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
			})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		enableRuleProposalsExperimentByName(t, f.srv, true)
		tr, err := f.store.GetTriggerByName(ctx, f.projectID, "oracle-intx-del-en")
		require.NoError(t, err)

		// Delete proposal + in-tx description drift -> 409 stale, trigger still exists.
		delSub := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
		require.Equal(t, http.StatusAccepted, delSub.Code, delSub.Body.String())
		var delResp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(delSub.Body.Bytes(), &delResp))

		f.srv.ruleProposalApproveBeforeTxHook = func(hctx context.Context) {
			d := "drifted-before-delete"
			r := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
				UpdateTriggerRequest{Description: &d})
			require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		}
		delApp := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, delResp.Proposal.ID),
			map[string]any{"contentDigest": delResp.Proposal.ContentDigest})
		f.srv.ruleProposalApproveBeforeTxHook = nil
		require.Equal(t, http.StatusConflict, delApp.Code, "in-tx drift during delete approval must return 409 stale: %s", delApp.Body.String())
		stillThere, gerr := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, gerr, "trigger must NOT be deleted after in-tx drift")
		assert.Equal(t, "drifted-before-delete", stillThere.Description)

		// Enable (pause) proposal + in-tx name drift -> 409 stale, trigger stays active.
		pauseSub := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
		require.Equal(t, http.StatusAccepted, pauseSub.Code, pauseSub.Body.String())
		var pauseResp oracleProposalSubmitResp
		require.NoError(t, json.Unmarshal(pauseSub.Body.Bytes(), &pauseResp))

		f.srv.ruleProposalApproveBeforeTxHook = func(hctx context.Context) {
			n := "oracle-intx-del-en-renamed"
			r := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
				UpdateTriggerRequest{Name: &n})
			require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		}
		pauseApp := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, pauseResp.Proposal.ID),
			map[string]any{"contentDigest": pauseResp.Proposal.ContentDigest})
		f.srv.ruleProposalApproveBeforeTxHook = nil
		require.Equal(t, http.StatusConflict, pauseApp.Code, "in-tx drift during pause approval must return 409 stale: %s", pauseApp.Body.String())
		stillActive, gerr := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, gerr)
		assert.Equal(t, store.TriggerStatusActive, stillActive.Status, "trigger must stay active after in-tx drift")
	})
}
