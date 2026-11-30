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
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type mpChainWFixture struct {
	srv        *Server
	s          store.Store
	project    *store.Project
	owner      *store.User
	alice      *store.User
	sender     *store.Agent
	peer       *store.Agent
	peer2      *store.Agent
	conv       *store.Conversation
	dispatcher *recordingDispatcher
}

func newMPChainWFixture(t *testing.T, policiesOn, chainsOn bool) *mpChainWFixture {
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
		ID:   tid("mp-chain-w-proj"),
		Name: "mp-chain-w-proj",
		Slug: "mp-chain-w-proj",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	owner := &store.User{
		ID:          tid("mp-chain-w-owner"),
		Email:       "owner-w@example.com",
		DisplayName: "Owner W",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)
	projectOpsGrant(t, s, owner.ID, project.ID, store.ProjectRoleOwner)

	alice := &store.User{
		ID:          tid("mp-chain-w-alice"),
		Email:       "alice-w@example.com",
		DisplayName: "Alice W",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	ensureHubMembership(ctx, s, alice.ID)
	bindProjectMember(t, s, project.ID, alice.ID)

	brokerID := tid("mp-chain-w-broker")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "mp-chain-w-broker",
		Slug:   "mp-chain-w-broker",
		Status: store.BrokerStatusOnline,
	}))

	mkAgent := func(slug string) *store.Agent {
		a := &store.Agent{
			ID:              tid("mp-chain-w-" + slug),
			Slug:            slug,
			Name:            slug,
			ProjectID:       project.ID,
			OwnerID:         owner.ID,
			CreatedBy:       owner.ID,
			RuntimeBrokerID: brokerID,
			MessageMode:     store.MessageModeProject,
			Ancestry:        []string{owner.ID},
			Phase:           "running",
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		return a
	}

	sender := mkAgent("sender-w")
	peer := mkAgent("peer-w")
	peer2 := mkAgent("peer2-w")

	conv := &store.Conversation{
		ID:          tid("mp-chain-w-conv"),
		ProjectID:   &project.ID,
		Kind:        "group",
		Surface:     "native",
		DisplayName: "team-chat-w",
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
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    peer.ID,
		Role:           "member",
	}))

	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)

	return &mpChainWFixture{
		srv:        srv,
		s:          s,
		project:    project,
		owner:      owner,
		alice:      alice,
		sender:     sender,
		peer:       peer,
		peer2:      peer2,
		conv:       conv,
		dispatcher: dispatcher,
	}
}

func (f *mpChainWFixture) ownerReq(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		switch v := body.(type) {
		case string:
			raw = []byte(v)
		case []byte:
			raw = v
		default:
			raw, err = json.Marshal(body)
			require.NoError(t, err)
		}
	}
	ident := NewAuthenticatedUser(f.owner.ID, f.owner.Email, f.owner.DisplayName, f.owner.Role, string(ClientTypeAPI))
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "mp-chain-w-sess"})
	req := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rr, req)
	return rr
}

func (f *mpChainWFixture) senderAgentIdent() AgentIdentity {
	return &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: f.sender.ID},
		ProjectID: f.project.ID,
		Ancestry:  f.sender.Ancestry,
	}}
}

func (f *mpChainWFixture) sendOutbound(t *testing.T, req OutboundMessageRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/projects/"+f.project.ID+"/agents/"+f.sender.ID+"/outbound-message",
		bytes.NewReader(raw))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq = httpReq.WithContext(contextWithIdentity(httpReq.Context(), f.senderAgentIdent()))
	rr := httptest.NewRecorder()
	f.srv.handleAgentOutboundMessage(rr, httpReq, f.sender.ID)
	return rr
}

func (f *mpChainWFixture) sendE3bHTTP(t *testing.T, target *store.Agent, msg string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"message": msg})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+target.ID+"/message", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), f.senderAgentIdent()))
	rr := httptest.NewRecorder()
	f.srv.handleAgentMessage(rr, req, target.ID)
	return rr
}

func (f *mpChainWFixture) waitForDecisions(t *testing.T, filter store.MessagePolicyDecisionFilter, minCount int) []store.MessagePolicyDecision {
	t.Helper()
	var items []store.MessagePolicyDecision
	require.Eventually(t, func() bool {
		res, err := f.s.ListMessagePolicyDecisions(context.Background(), filter, store.ListOptions{Limit: 50})
		if err != nil {
			return false
		}
		items = res.Items
		return len(items) >= minCount
	}, 2*time.Second, 10*time.Millisecond, "expected at least %d decision row(s)", minCount)
	return items
}

// TestMessagePolicyChainsW_AuthoringMatrix verifies the full W authoring matrix:
// all 4 covered surfaces x {enforce, shadow} x {create, PATCH scope/mode, convert, /test},
// plus 400 rejections for uncovered surfaces, judgment steps, and scope.direction.
func TestMessagePolicyChainsW_AuthoringMatrix(t *testing.T) {
	f := newMPChainWFixture(t, true, true)
	ctx := context.Background()
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	celSteps := []store.MessagePolicyStep{
		{
			ID:      "has_body",
			Role:    store.MessagePolicyStepRoleGuard,
			Dialect: store.MessagePolicyStepDialectCEL,
			Expr:    `message.body.size() > 0`,
		},
		{
			ID:          "no_secret",
			Role:        store.MessagePolicyStepRoleViolation,
			Dialect:     store.MessagePolicyStepDialectCEL,
			Expr:        `message.body.contains("SECRET")`,
			Reason:      "Step blocked secret.",
			Remediation: "Remove secret.",
		},
	}

	coveredSurfaces := messagepolicy.Coverage().EnforcedSurfaces
	require.Equal(t, []string{
		store.MessagePolicySurfaceAgentToUser,
		store.MessagePolicySurfaceAgentToConversation,
		store.MessagePolicySurfaceAgentDM,
		store.MessagePolicySurfaceMentionDelivery,
	}, coveredSurfaces)

	modes := []string{store.MessagePolicyModeEnforce, store.MessagePolicyModeShadow}

	// 1. Positive matrix: 4 surfaces x {enforce, shadow} x {create, PATCH scope/mode, convert, /test}.
	idx := 0
	for _, surface := range coveredSurfaces {
		for _, mode := range modes {
			idx++
			t.Run(fmt.Sprintf("positive/%s/%s", surface, mode), func(t *testing.T) {
				// (a) Create
				createName := fmt.Sprintf("w-create-%d", idx)
				rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
					Name:     createName,
					Mode:     mode,
					Scope:    store.MessagePolicyScope{Surfaces: []string{surface}},
					Steps:    celSteps,
					OnFailed: store.MessagePolicyOutcomeReject,
				})
				require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
				var created MessagePolicyResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
				assert.Equal(t, mode, created.Mode)
				assert.Equal(t, []string{surface}, created.Scope.Surfaces)
				assert.Equal(t, store.MessagePolicyChainSourceAuthored, created.ChainSource)

				// (b) PATCH scope and mode change (toggle mode and swap surface, then restore).
				otherMode := store.MessagePolicyModeShadow
				if mode == store.MessagePolicyModeShadow {
					otherMode = store.MessagePolicyModeEnforce
				}
				otherSurface := store.MessagePolicySurfaceAgentDM
				if surface == store.MessagePolicySurfaceAgentDM {
					otherSurface = store.MessagePolicySurfaceMentionDelivery
				}
				patchedScope := store.MessagePolicyScope{Surfaces: []string{otherSurface}}
				rr = f.ownerReq(t, http.MethodPatch, base+"/"+created.ID, PatchMessagePolicyRequest{
					Mode:  &otherMode,
					Scope: &patchedScope,
				})
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				var patched MessagePolicyResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &patched))
				assert.Equal(t, otherMode, patched.Mode)
				assert.Equal(t, []string{otherSurface}, patched.Scope.Surfaces)
				assert.Equal(t, int64(2), patched.Revision)

				// Clean up created policy so we stay well under the 50-policy project cap.
				rr = f.ownerReq(t, http.MethodDelete, base+"/"+created.ID, nil)
				require.Equal(t, http.StatusNoContent, rr.Code)

				// (c) Convert legacy -> chain on this surface & mode.
				legacy := &store.MessagePolicy{
					ProjectID:     f.project.ID,
					Name:          fmt.Sprintf("w-convert-%d", idx),
					Enabled:       true,
					Mode:          mode,
					Scope:         store.MessagePolicyScope{Surfaces: []string{surface}},
					ViolationRule: `message.body.contains("OLD")`,
					OnFailed:      store.MessagePolicyOutcomeReject,
				}
				require.NoError(t, f.s.CreateMessagePolicy(ctx, legacy))
				rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
					Steps: &celSteps,
				})
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				var converted MessagePolicyResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &converted))
				assert.Equal(t, store.MessagePolicyChainSourceAuthored, converted.ChainSource)
				assert.Equal(t, mode, converted.Mode)
				assert.Equal(t, []string{surface}, converted.Scope.Surfaces)

				// (d) /test on both stored converted chain and inline chain.
				rr = f.ownerReq(t, http.MethodPost, base+"/"+legacy.ID+"/test", TestMessagePolicyRequest{
					Sample: &MessagePolicyTestSample{Surface: surface, Body: "has SECRET"},
				})
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				var storedTest TestMessagePolicyResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &storedTest))
				assert.Equal(t, store.MessagePolicyClassViolation, storedTest.Class)
				assert.Equal(t, mode, storedTest.Mode)
				assert.Equal(t, surface, storedTest.Surface)
				if mode == store.MessagePolicyModeShadow {
					assert.Equal(t, store.MessagePolicyActionShadow, storedTest.Action)
				} else {
					assert.Equal(t, store.MessagePolicyActionRejected, storedTest.Action)
				}

				rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
					Mode:     mode,
					Scope:    &store.MessagePolicyScope{Surfaces: []string{surface}},
					Steps:    celSteps,
					OnFailed: store.MessagePolicyOutcomeReject,
					Sample:   &MessagePolicyTestSample{Surface: surface, Body: "has SECRET"},
				})
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				var inlineTest TestMessagePolicyResponse
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &inlineTest))
				assert.Equal(t, store.MessagePolicyClassViolation, inlineTest.Class)
				assert.Equal(t, mode, inlineTest.Mode)

				rr = f.ownerReq(t, http.MethodDelete, base+"/"+legacy.ID, nil)
				require.Equal(t, http.StatusNoContent, rr.Code)
			})
		}
	}

	// 2. Converting a legacy System One policy with System One-only on_failed_reasons
	// fails until those reasons are cleared in the same PATCH, then succeeds.
	t.Run("convert_legacy_system_one_requires_clearing_s1_on_failed_reasons", func(t *testing.T) {
		legacyS1 := &store.MessagePolicy{
			ProjectID:       f.project.ID,
			Name:            "w-legacy-s1-reasons",
			Enabled:         true,
			Mode:            store.MessagePolicyModeShadow,
			Scope:           store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			ViolationRule:   `false`,
			SystemOneRule:   `{"version":1,"inputs":["message.body"],"questions":[]}`,
			OnUncertain:     store.MessagePolicyOutcomeReject,
			OnFailed:        store.MessagePolicyOutcomeReject,
			OnFailedReasons: map[string]string{"dialect_disabled": store.MessagePolicyOutcomeAdmit},
		}
		require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyS1))

		rr := f.ownerReq(t, http.MethodPatch, base+"/"+legacyS1.ID, PatchMessagePolicyRequest{
			Steps: &celSteps,
		})
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), ErrCodeValidationError)

		emptyReasons := map[string]string{}
		rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyS1.ID, PatchMessagePolicyRequest{
			Steps:           &celSteps,
			OnFailedReasons: &emptyReasons,
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		rr = f.ownerReq(t, http.MethodDelete, base+"/"+legacyS1.ID, nil)
		require.Equal(t, http.StatusNoContent, rr.Code)
	})

	// Seed one chain policy and one legacy policy for negative PATCH / convert checks.
	rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:     "w-neg-target",
		Mode:     store.MessagePolicyModeEnforce,
		Scope:    store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:    celSteps,
		OnFailed: store.MessagePolicyOutcomeReject,
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var negTarget MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &negTarget))

	legacyNeg := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "w-neg-legacy",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyNeg))

	// 3. Uncovered surfaces -> 400 surface_not_covered across create, PATCH, convert, /test.
	for _, uncovered := range []string{
		store.MessagePolicySurfaceGroupPost,
		store.MessagePolicySurfaceGroupSet,
		store.MessagePolicySurfaceMentionFanout,
	} {
		t.Run("uncovered/"+uncovered, func(t *testing.T) {
			uncovScope := store.MessagePolicyScope{Surfaces: []string{uncovered}}

			rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
				Name:     "w-uncov-" + strings.ReplaceAll(uncovered, "_", "-"),
				Mode:     store.MessagePolicyModeEnforce,
				Scope:    uncovScope,
				Steps:    celSteps,
				OnFailed: store.MessagePolicyOutcomeReject,
			})
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeSurfaceNotCovered)

			rr = f.ownerReq(t, http.MethodPatch, base+"/"+negTarget.ID, PatchMessagePolicyRequest{
				Scope: &uncovScope,
			})
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeSurfaceNotCovered)

			rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyNeg.ID, PatchMessagePolicyRequest{
				Scope: &uncovScope,
				Steps: &celSteps,
			})
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeSurfaceNotCovered)

			rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
				Mode:     store.MessagePolicyModeEnforce,
				Scope:    &uncovScope,
				Steps:    celSteps,
				OnFailed: store.MessagePolicyOutcomeReject,
				Sample:   &MessagePolicyTestSample{Surface: uncovered, Body: "hi"},
			})
			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeSurfaceNotCovered)
		})
	}

	// 4. Judgment step -> 400 unsupported_dialect when System One is disabled across create, PATCH, convert, /test.
	t.Run("judgment_unsupported_dialect_when_system_one_off", func(t *testing.T) {
		jSteps := []store.MessagePolicyStep{
			{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{"version":1}`)},
			celSteps[1],
		}

		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:     "w-jdg-create",
			Mode:     store.MessagePolicyModeEnforce,
			Scope:    store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			Steps:    jSteps,
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeUnsupportedDialect)

		rr = f.ownerReq(t, http.MethodPatch, base+"/"+negTarget.ID, PatchMessagePolicyRequest{Steps: &jSteps})
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeUnsupportedDialect)

		rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyNeg.ID, PatchMessagePolicyRequest{Steps: &jSteps})
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeUnsupportedDialect)

		rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
			Mode:     store.MessagePolicyModeShadow,
			Scope:    &store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceMentionDelivery}},
			Steps:    jSteps,
			OnFailed: store.MessagePolicyOutcomeReject,
			Sample:   &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceMentionDelivery, Body: "hi"},
		})
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeUnsupportedDialect)
	})

	// 5. scope.direction -> 400 not_yet_supported (field scope.direction) across
	// create (chain & legacy), PATCH, convert, and /test (both top-level and nested
	// policy.scope.direction).
	t.Run("scope_direction_rejected_400", func(t *testing.T) {
		assertDirectionRejected := func(t *testing.T, rr *httptest.ResponseRecorder) {
			t.Helper()
			assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeNotYetSupported)
			assert.Contains(t, rr.Body.String(), "scope.direction")
		}

		createChainBody := `{"name":"w-dir-create","mode":"enforce","scope":{"direction":"outbound","surfaces":["agent_to_user"]},"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"true"}],"on_failed":"reject"}`
		assertDirectionRejected(t, f.ownerReq(t, http.MethodPost, base, createChainBody))

		createLegacyBody := `{"name":"w-dir-legacy","mode":"enforce","scope":{"direction":"outbound","surfaces":["agent_to_user"]},"violation_rule":"true","on_failed":"reject"}`
		assertDirectionRejected(t, f.ownerReq(t, http.MethodPost, base, createLegacyBody))

		patchBody := `{"scope":{"direction":"outbound","surfaces":["agent_to_user"]}}`
		assertDirectionRejected(t, f.ownerReq(t, http.MethodPatch, base+"/"+negTarget.ID, patchBody))

		convertBody := `{"scope":{"direction":"outbound","surfaces":["agent_to_user"]},"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"true"}]}`
		assertDirectionRejected(t, f.ownerReq(t, http.MethodPatch, base+"/"+legacyNeg.ID, convertBody))

		testTopBody := `{"mode":"enforce","scope":{"direction":"outbound","surfaces":["agent_to_user"]},"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"true"}],"on_failed":"reject","sample":{"surface":"agent_to_user","body":"hi"}}`
		assertDirectionRejected(t, f.ownerReq(t, http.MethodPost, base+"/test", testTopBody))

		testNestedBody := `{"policy":{"mode":"enforce","scope":{"direction":"outbound","surfaces":["agent_to_user"]},"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"true"}],"on_failed":"reject"},"sample":{"surface":"agent_to_user","body":"hi"}}`
		assertDirectionRejected(t, f.ownerReq(t, http.MethodPost, base+"/test", testNestedBody))
	})

	// 6. Other unknown JSON fields remain tolerated (no regression for existing clients/legacy policies).
	t.Run("other_unknown_fields_still_tolerated", func(t *testing.T) {
		createUnknown := `{"name":"w-unknown-ok","mode":"shadow","scope":{"surfaces":["agent_to_user"],"extra_scope_hint":"ignored"},"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"false"}],"on_failed":"reject","extra_top_field":true}`
		rr := f.ownerReq(t, http.MethodPost, base, createUnknown)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var created MessagePolicyResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))

		patchUnknown := `{"description":"updated","extra_patch_field":123}`
		rr = f.ownerReq(t, http.MethodPatch, base+"/"+created.ID, patchUnknown)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		testUnknown := `{"mode":"shadow","scope":{"surfaces":["agent_to_user"],"extra_scope_hint":"ignored"},"steps":[{"id":"v1","role":"violation","dialect":"cel","expr":"false"}],"on_failed":"reject","extra_test_field":"ok","sample":{"surface":"agent_to_user","body":"hi"}}`
		rr = f.ownerReq(t, http.MethodPost, base+"/test", testUnknown)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		rr = f.ownerReq(t, http.MethodDelete, base+"/"+created.ID, nil)
		require.Equal(t, http.StatusNoContent, rr.Code)
	})
}

// TestMessagePolicyChainsW_PersistedRuntimeCoverage authors a chain policy
// THROUGH THE HTTP API for every newly authorable surface/mode combination and
// verifies end-to-end evaluation, outcome, and decision-row chain provenance:
//   - agent_dm enforce
//   - agent_dm shadow
//   - mention_delivery enforce
//   - mention_delivery shadow
//   - agent_to_user shadow
//   - agent_to_conversation shadow
func TestMessagePolicyChainsW_PersistedRuntimeCoverage(t *testing.T) {
	ctx := context.Background()

	assertChainRow := func(t *testing.T, dec store.MessagePolicyDecision, wantSurface, wantClass, wantAction, wantVerdict, wantStepID string) {
		t.Helper()
		assert.Equal(t, wantSurface, dec.Surface)
		assert.Equal(t, wantClass, dec.Class)
		assert.Equal(t, wantAction, dec.Action)
		require.NotEmpty(t, dec.Chain, "decision row must carry chain provenance")
		var prov messagepolicy.ChainDecisionProvenance
		require.NoError(t, json.Unmarshal(dec.Chain, &prov))
		assert.Equal(t, messagepolicy.ChainSourceAuthored, prov.Source)
		assert.Equal(t, wantVerdict, prov.Verdict)
		if wantStepID != "" {
			require.NotNil(t, prov.Deciding)
			assert.Equal(t, wantStepID, prov.Deciding.ID)
		}
	}

	t.Run("agent_dm_enforce", func(t *testing.T) {
		f := newMPChainWFixture(t, true, true)
		base := "/api/v1/projects/" + f.project.ID + "/message-policies"
		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:  "w-dm-enforce",
			Mode:  store.MessagePolicyModeEnforce,
			Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			Steps: []store.MessagePolicyStep{
				{ID: "g_peer", Role: store.MessagePolicyStepRoleGuard, Dialect: store.MessagePolicyStepDialectCEL, Expr: `recipient.slug == "peer-w"`},
				{ID: "v_sec", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("SECRET")`, Reason: "DM secret blocked."},
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		// Guard false (peer2-w) -> admitted with skip_policy provenance.
		_, dmErr := f.srv.ExecuteAgentDM(ctx, &AgentDMInput{
			SenderAgent:    f.sender,
			SenderIdentity: f.senderAgentIdent(),
			TargetAgent:    f.peer2,
			Msg:            "SECRET to peer2",
			Type:           messages.TypeInstruction,
			ProjectID:      f.project.ID,
		})
		require.Nil(t, dmErr)

		// Guard true (peer-w) + violation -> rejected 422.
		_, dmErr = f.srv.ExecuteAgentDM(ctx, &AgentDMInput{
			SenderAgent:    f.sender,
			SenderIdentity: f.senderAgentIdent(),
			TargetAgent:    f.peer,
			Msg:            "SECRET to peer",
			Type:           messages.TypeInstruction,
			ProjectID:      f.project.ID,
		})
		require.NotNil(t, dmErr)
		assert.Equal(t, http.StatusUnprocessableEntity, dmErr.HTTPStatus)

		decs := f.waitForDecisions(t, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			Surface:   store.MessagePolicySurfaceAgentDM,
		}, 2)
		var sawAdmit, sawReject bool
		for _, d := range decs {
			if d.Action == store.MessagePolicyActionAdmitted {
				sawAdmit = true
				assertChainRow(t, d, store.MessagePolicySurfaceAgentDM, store.MessagePolicyClassPass, store.MessagePolicyActionAdmitted, messagepolicy.ChainVerdictSkipPolicy, "g_peer")
			}
			if d.Action == store.MessagePolicyActionRejected {
				sawReject = true
				assertChainRow(t, d, store.MessagePolicySurfaceAgentDM, store.MessagePolicyClassViolation, store.MessagePolicyActionRejected, messagepolicy.ChainVerdictReject, "v_sec")
			}
		}
		assert.True(t, sawAdmit && sawReject, "expected both admitted skip_policy and rejected violation rows")
	})

	t.Run("agent_dm_shadow", func(t *testing.T) {
		f := newMPChainWFixture(t, true, true)
		base := "/api/v1/projects/" + f.project.ID + "/message-policies"
		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:  "w-dm-shadow",
			Mode:  store.MessagePolicyModeShadow,
			Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			Steps: []store.MessagePolicyStep{
				{ID: "v_sh", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("SHADOW_DM")`},
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		// Shadow policy admits the DM and records a shadow decision row.
		_, dmErr := f.srv.ExecuteAgentDM(ctx, &AgentDMInput{
			SenderAgent:    f.sender,
			SenderIdentity: f.senderAgentIdent(),
			TargetAgent:    f.peer,
			Msg:            "contains SHADOW_DM",
			Type:           messages.TypeInstruction,
			ProjectID:      f.project.ID,
		})
		require.Nil(t, dmErr)

		decs := f.waitForDecisions(t, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			Surface:   store.MessagePolicySurfaceAgentDM,
			Action:    store.MessagePolicyActionShadow,
		}, 1)
		assertChainRow(t, decs[0], store.MessagePolicySurfaceAgentDM, store.MessagePolicyClassViolation, store.MessagePolicyActionShadow, messagepolicy.ChainVerdictReject, "v_sh")
	})

	t.Run("mention_delivery_enforce", func(t *testing.T) {
		f := newMPChainWFixture(t, true, true)
		base := "/api/v1/projects/" + f.project.ID + "/message-policies"
		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:  "w-mention-enforce",
			Mode:  store.MessagePolicyModeEnforce,
			Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceMentionDelivery}},
			Steps: []store.MessagePolicyStep{
				{ID: "g_m", Role: store.MessagePolicyStepRoleGuard, Dialect: store.MessagePolicyStepDialectCEL, Expr: `recipient.slug == "peer-w"`},
				{ID: "v_m", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("BLOCK_COPY")`, Reason: "Copy blocked."},
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		// Clean send mentioning @peer-w -> admitted.
		rr = f.sendOutbound(t, OutboundMessageRequest{
			ConversationRef: "conv:" + f.conv.ID,
			Msg:             "hello @peer-w clean",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		// Violating send mentioning @peer-w -> whole send rejected 422.
		rr = f.sendOutbound(t, OutboundMessageRequest{
			ConversationRef: "conv:" + f.conv.ID,
			Msg:             "hello @peer-w BLOCK_COPY",
		})
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

		decs := f.waitForDecisions(t, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			Surface:   store.MessagePolicySurfaceMentionDelivery,
		}, 2)
		var sawAdmit, sawReject bool
		for _, d := range decs {
			if d.Action == store.MessagePolicyActionAdmitted {
				sawAdmit = true
				assertChainRow(t, d, store.MessagePolicySurfaceMentionDelivery, store.MessagePolicyClassPass, store.MessagePolicyActionAdmitted, messagepolicy.ChainVerdictAllow, "")
			}
			if d.Action == store.MessagePolicyActionRejected {
				sawReject = true
				assertChainRow(t, d, store.MessagePolicySurfaceMentionDelivery, store.MessagePolicyClassViolation, store.MessagePolicyActionRejected, messagepolicy.ChainVerdictReject, "v_m")
			}
		}
		assert.True(t, sawAdmit && sawReject, "expected both admitted and rejected mention_delivery rows")
	})

	t.Run("mention_delivery_shadow", func(t *testing.T) {
		f := newMPChainWFixture(t, true, true)
		base := "/api/v1/projects/" + f.project.ID + "/message-policies"
		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:  "w-mention-shadow",
			Mode:  store.MessagePolicyModeShadow,
			Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceMentionDelivery}},
			Steps: []store.MessagePolicyStep{
				{ID: "v_ms", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("SHADOW_COPY")`},
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		rr = f.sendOutbound(t, OutboundMessageRequest{
			ConversationRef: "conv:" + f.conv.ID,
			Msg:             "hey @peer-w SHADOW_COPY",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		decs := f.waitForDecisions(t, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			Surface:   store.MessagePolicySurfaceMentionDelivery,
			Action:    store.MessagePolicyActionShadow,
		}, 1)
		assertChainRow(t, decs[0], store.MessagePolicySurfaceMentionDelivery, store.MessagePolicyClassViolation, store.MessagePolicyActionShadow, messagepolicy.ChainVerdictReject, "v_ms")
	})

	t.Run("agent_to_user_shadow", func(t *testing.T) {
		f := newMPChainWFixture(t, true, true)
		base := "/api/v1/projects/" + f.project.ID + "/message-policies"
		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:  "w-user-shadow",
			Mode:  store.MessagePolicyModeShadow,
			Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			Steps: []store.MessagePolicyStep{
				{ID: "v_us", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("SHADOW_USER")`},
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		rr = f.sendOutbound(t, OutboundMessageRequest{
			Recipient: "user:" + f.alice.ID,
			Msg:       "contains SHADOW_USER",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		decs := f.waitForDecisions(t, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			Surface:   store.MessagePolicySurfaceAgentToUser,
			Action:    store.MessagePolicyActionShadow,
		}, 1)
		assertChainRow(t, decs[0], store.MessagePolicySurfaceAgentToUser, store.MessagePolicyClassViolation, store.MessagePolicyActionShadow, messagepolicy.ChainVerdictReject, "v_us")
	})

	t.Run("agent_to_conversation_shadow", func(t *testing.T) {
		f := newMPChainWFixture(t, true, true)
		base := "/api/v1/projects/" + f.project.ID + "/message-policies"
		rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
			Name:  "w-conv-shadow",
			Mode:  store.MessagePolicyModeShadow,
			Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToConversation}},
			Steps: []store.MessagePolicyStep{
				{ID: "v_cs", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("SHADOW_CONV")`},
			},
			OnFailed: store.MessagePolicyOutcomeReject,
		})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		rr = f.sendOutbound(t, OutboundMessageRequest{
			ConversationRef: "conv:" + f.conv.ID,
			Msg:             "contains SHADOW_CONV",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		decs := f.waitForDecisions(t, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
			Surface:   store.MessagePolicySurfaceAgentToConversation,
			Action:    store.MessagePolicyActionShadow,
		}, 1)
		assertChainRow(t, decs[0], store.MessagePolicySurfaceAgentToConversation, store.MessagePolicyClassViolation, store.MessagePolicyActionShadow, messagepolicy.ChainVerdictReject, "v_cs")
	})
}

// TestMessagePolicyChainsW_RealE3AgentDM422StepRoleDetails exercises the real
// E3b HTTP agent DM path (POST /api/v1/agents/{id}/message -> ExecuteAgentDM)
// with an API-authored agent_dm chain policy and asserts the 422 response
// carries step, role, policy, and remediation details (P3 review FYI).
func TestMessagePolicyChainsW_RealE3AgentDM422StepRoleDetails(t *testing.T) {
	f := newMPChainWFixture(t, true, true)
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:  "w-e3-dm-422",
		Mode:  store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
		Steps: []store.MessagePolicyStep{
			{
				ID:      "only_peer",
				Role:    store.MessagePolicyStepRoleGuard,
				Dialect: store.MessagePolicyStepDialectCEL,
				Expr:    `recipient.slug == "peer-w"`,
			},
			{
				ID:          "block_dm_secret",
				Role:        store.MessagePolicyStepRoleViolation,
				Dialect:     store.MessagePolicyStepDialectCEL,
				Expr:        `message.body.contains("DM_SECRET")`,
				Reason:      "DM step rejected secret for {recipient}.",
				Remediation: "Redact secret before DM.",
			},
		},
		OnFailed:     store.MessagePolicyOutcomeReject,
		RejectReason: "Chain-level DM fallback.",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	// Real E3b HTTP request -> 422 message_policy_rejected with step and role details.
	rr = f.sendE3bHTTP(t, f.peer, "leaking DM_SECRET")
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	var body struct {
		Error struct {
			Code    string                 `json:"code"`
			Message string                 `json:"message"`
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, string(MessageDenialPolicyRejected), body.Error.Code)
	assert.Equal(t, "DM step rejected secret for peer-w.", body.Error.Message)
	assert.Equal(t, "w-e3-dm-422", body.Error.Details["policy"])
	assert.Equal(t, "block_dm_secret", body.Error.Details["step"])
	assert.Equal(t, store.MessagePolicyStepRoleViolation, body.Error.Details["role"])
	assert.Equal(t, "Redact secret before DM.", body.Error.Details["remediation"])
	assert.Empty(t, f.dispatcher.getCalls(), "rejected E3 DM must never dispatch")
}

// TestMessagePolicyChainsW_TestEndpointChainRejectReasonFallback verifies the
// /test chain-level reject_reason / reject_remediation fallback (P2 delta
// Optional-D2): when the deciding violation step omits Reason/Remediation,
// /test renders the chain-level RejectReason/RejectRemediation, and when both
// are empty, falls back to DefaultRejectReason.
func TestMessagePolicyChainsW_TestEndpointChainRejectReasonFallback(t *testing.T) {
	f := newMPChainWFixture(t, true, true)
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	stepWithoutReason := []store.MessagePolicyStep{
		{
			ID:      "v_no_reason",
			Role:    store.MessagePolicyStepRoleViolation,
			Dialect: store.MessagePolicyStepDialectCEL,
			Expr:    `message.body.contains("HIT")`,
		},
	}

	// 1. Inline /test falls back to chain-level reject_reason & reject_remediation.
	rr := f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Name:              "w-fallback-inline",
		Mode:              store.MessagePolicyModeEnforce,
		Scope:             &store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
		Steps:             stepWithoutReason,
		OnFailed:          store.MessagePolicyOutcomeReject,
		RejectReason:      "Chain-level fallback for {policy}.",
		RejectRemediation: "Chain-level remediation.",
		Sample:            &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentDM, Body: "HIT"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var inlineResp TestMessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &inlineResp))
	assert.Equal(t, store.MessagePolicyClassViolation, inlineResp.Class)
	assert.Equal(t, "Chain-level fallback for w-fallback-inline.", inlineResp.Reason)
	assert.Equal(t, "Chain-level remediation.", inlineResp.Remediation)
	require.NotNil(t, inlineResp.DecidingStep)
	assert.Equal(t, "v_no_reason", inlineResp.DecidingStep.ID)

	// 2. Stored chain policy /test falls back to stored chain-level reject_reason
	// (never the legacy downgrade sentinel).
	rr = f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:              "w-fallback-stored",
		Mode:              store.MessagePolicyModeShadow,
		Scope:             store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceMentionDelivery}},
		Steps:             stepWithoutReason,
		OnFailed:          store.MessagePolicyOutcomeReject,
		RejectReason:      "Stored chain fallback for {policy}.",
		RejectRemediation: "Stored chain remediation.",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var storedPol MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &storedPol))

	rr = f.ownerReq(t, http.MethodPost, base+"/"+storedPol.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceMentionDelivery, Body: "HIT"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var storedResp TestMessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &storedResp))
	assert.Equal(t, store.MessagePolicyClassViolation, storedResp.Class)
	assert.Equal(t, store.MessagePolicyActionShadow, storedResp.Action)
	assert.Equal(t, "Stored chain fallback for w-fallback-stored.", storedResp.Reason)
	assert.Equal(t, "Stored chain remediation.", storedResp.Remediation)
	assert.NotContains(t, storedResp.Reason, "requires a newer Hub")

	// 3. When both step and chain reasons are empty, /test falls back to DefaultRejectReason.
	rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Name:     "w-fallback-default",
		Mode:     store.MessagePolicyModeEnforce,
		Scope:    &store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:    stepWithoutReason,
		OnFailed: store.MessagePolicyOutcomeReject,
		Sample:   &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "HIT"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var defaultResp TestMessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &defaultResp))
	assert.Equal(t, messagepolicy.DefaultRejectReason("w-fallback-default"), defaultResp.Reason)
}
