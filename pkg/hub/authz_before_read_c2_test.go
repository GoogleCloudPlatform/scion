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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/msgaction"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type c2CountingReader struct {
	r         *bytes.Reader
	bytesRead atomic.Int64
}

func newC2CountingReader(b []byte) *c2CountingReader {
	return &c2CountingReader{r: bytes.NewReader(b)}
}

func (c *c2CountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytesRead.Add(int64(n))
	return n, err
}

func (c *c2CountingReader) Close() error { return nil }

func c2SessionToken(t *testing.T, srv *Server, u *store.User) string {
	t.Helper()
	tok, _, _, err := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
	require.NoError(t, err)
	return tok
}

func c2DoRaw(t *testing.T, srv *Server, method, path, bearer string, body *c2CountingReader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func c2EnableExperiments(t *testing.T, srv *Server, st store.Store, overrides map[string]bool) {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(map[string]any{"overrides": overrides})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", json.RawMessage(raw), "test", -1, "managed")
	require.NoError(t, err)
	ops := NewOperationalSettings(st, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func c2AssertPayloadTooLarge(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), rec.Body.String())
	assert.Equal(t, "payload_too_large", errResp.Error.Code)
}

func TestAuthzBeforeReadC2_Decisions(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	dbProvider, ok := st.(interface{ DB() *sql.DB })
	require.True(t, ok)
	wcs := NewWebChatStore(dbProvider.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	c2EnableExperiments(t, srv, st, map[string]bool{
		"web.decisions": true,
	})

	projA := &store.Project{ID: api.NewUUID(), Slug: "abr-c2-dec-a", Name: "Dec Proj A"}
	projB := &store.Project{ID: api.NewUUID(), Slug: "abr-c2-dec-b", Name: "Dec Proj B"}
	require.NoError(t, st.CreateProject(ctx, projA))
	require.NoError(t, st.CreateProject(ctx, projB))

	alice := &store.User{
		ID: api.NewUUID(), Email: "alice-dec@example.com", DisplayName: "Alice",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	outsider := &store.User{
		ID: api.NewUUID(), Email: "outsider-dec@example.com", DisplayName: "Outsider",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	require.NoError(t, st.CreateUser(ctx, outsider))
	grantProjectAccessOnly(t, st, alice.ID, projA.ID)
	grantProjectAccessOnly(t, st, alice.ID, projB.ID)
	grantProjectAccessOnly(t, st, outsider.ID, projB.ID)

	agent := &store.Agent{
		ID: api.NewUUID(), Slug: "dec-asker", Name: "dec-asker",
		ProjectID: projA.ID, Phase: string(state.PhaseRunning),
		OwnerID: alice.ID, Ancestry: []string{alice.ID},
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, st.CreateAgent(ctx, agent))

	dmKey, err := messages.DMConversationKey("user", alice.ID, "agent", agent.ID)
	require.NoError(t, err)
	decs, err := messages.NormalizeDecisions("decisions", []messages.DecisionInput{
		{ID: "d1", Question: "Proceed?", Choices: []messages.ChoiceInput{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}},
	})
	require.NoError(t, err)
	msg := &store.Message{
		ID: api.NewUUID(), ProjectID: projA.ID,
		Sender: "agent:" + agent.Slug, SenderID: agent.ID,
		Recipient: "user:" + alice.ID, ConversationID: testEnsureConvForKey(t, st, projA.ID, dmKey), Channel: "web",
		CreatedAt: time.Now().UTC().Add(-10 * time.Minute),
	}
	_, err = st.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: msg, Intro: "Please choose", AskerAgentID: agent.ID, AskerAgentName: agent.Slug, Decisions: decs,
	})
	require.NoError(t, err)
	byMsg, err := st.GetDecisionsByMessageIDs(ctx, []string{msg.ID})
	require.NoError(t, err)
	require.Len(t, byMsg[msg.ID], 1)
	rowID := byMsg[msg.ID][0].ID

	aliceTok := c2SessionToken(t, srv, alice)
	outsiderTok := c2SessionToken(t, srv, outsider)
	malformed := []byte("{not-json")

	t.Run("handleDecisionAnswer", func(t *testing.T) {
		path := "/api/v1/decisions/" + rowID + "/answer"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("outsider gets 404 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, outsiderTok, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("authorized participant decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})

	t.Run("handleDecisionSetAnswer", func(t *testing.T) {
		path := "/api/v1/decision-prompts/" + msg.ID + "/answers"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("outsider gets 404 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, outsiderTok, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("authorized participant decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})

	t.Run("handleDecisionPromptDismiss", func(t *testing.T) {
		path := "/api/v1/decision-prompts/" + msg.ID + "/dismiss"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("outsider gets 404 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, outsiderTok, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("UAT bound to other project gets 404 on DM prompt and reads 0 bytes", func(t *testing.T) {
			otherProjUAT := mintHubConfigToken(t, srv, alice.ID, TokenBoundary{Kind: BoundaryKindProject, ProjectID: projB.ID}, "inbox:write")
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, otherProjUAT, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("UAT bound to other project gets 404 via DM self-scope check when asker agent is gone and reads 0 bytes", func(t *testing.T) {
			// When the DM peer agent has been deleted, loadAuthorizedDecisionPrompt
			// succeeds (authorizeDecisionChatKey allows gone peer agents) so the
			// post-load DM UAT project-boundary check (newSelfScopeCheck) is the
			// gate that refuses the other-project UAT.
			goneAgent := &store.Agent{
				ID: api.NewUUID(), Slug: "dec-asker-gone", Name: "dec-asker-gone",
				ProjectID: projA.ID, Phase: string(state.PhaseRunning),
				OwnerID: alice.ID, Ancestry: []string{alice.ID},
				MessageMode: store.MessageModeProject,
			}
			require.NoError(t, st.CreateAgent(ctx, goneAgent))
			goneDMKey, err := messages.DMConversationKey("user", alice.ID, "agent", goneAgent.ID)
			require.NoError(t, err)
			goneMsg := &store.Message{
				ID: api.NewUUID(), ProjectID: projA.ID,
				Sender: "agent:" + goneAgent.Slug, SenderID: goneAgent.ID,
				Recipient: "user:" + alice.ID, ConversationID: testEnsureConvForKey(t, st, projA.ID, goneDMKey), Channel: "web",
				CreatedAt: time.Now().UTC().Add(-10 * time.Minute),
			}
			_, err = st.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
				Message: goneMsg, Intro: "Please choose", AskerAgentID: goneAgent.ID, AskerAgentName: goneAgent.Slug, Decisions: decs,
			})
			require.NoError(t, err)
			require.NoError(t, st.DeleteAgent(ctx, goneAgent.ID))

			gonePath := "/api/v1/decision-prompts/" + goneMsg.ID + "/dismiss"

			otherProjUAT := mintHubConfigToken(t, srv, alice.ID, TokenBoundary{Kind: BoundaryKindProject, ProjectID: projB.ID}, "inbox:write")
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, gonePath, otherProjUAT, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())

			// Control: a UAT bound to projA passes the DM self-scope check and reaches body decode.
			sameProjUAT := mintHubConfigToken(t, srv, alice.ID, TokenBoundary{Kind: BoundaryKindProject, ProjectID: projA.ID}, "inbox:write")
			ctrlBody := newC2CountingReader(malformed)
			ctrlRec := c2DoRaw(t, srv, http.MethodPost, gonePath, sameProjUAT, ctrlBody)
			assert.Equal(t, http.StatusBadRequest, ctrlRec.Code, ctrlRec.Body.String())
			assert.Positive(t, ctrlBody.bytesRead.Load())
		})

		t.Run("authorized participant decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})
}

func TestAuthzBeforeReadC2_CommandRequests(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	c2EnableExperiments(t, srv, st, map[string]bool{
		"hub.command_requests": true,
		"hub.exec_containers":  true,
	})

	proj := &store.Project{ID: api.NewUUID(), Slug: "abr-c2-cr", Name: "CR Proj"}
	require.NoError(t, st.CreateProject(ctx, proj))

	alice := &store.User{
		ID: api.NewUUID(), Email: "alice-cr@example.com", DisplayName: "Alice",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	bob := &store.User{
		ID: api.NewUUID(), Email: "bob-cr@example.com", DisplayName: "Bob",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	require.NoError(t, st.CreateUser(ctx, bob))
	grantProjectAccessOnly(t, st, alice.ID, proj.ID)
	grantProjectAccessOnly(t, st, bob.ID, proj.ID)

	agent := &store.Agent{
		ID: api.NewUUID(), Slug: "cr-asker-abr", Name: "cr-asker-abr",
		ProjectID: proj.ID, Phase: string(state.PhaseRunning),
		OwnerID: alice.ID, Ancestry: []string{alice.ID},
	}
	require.NoError(t, st.CreateAgent(ctx, agent))

	dmKey, err := messages.DMConversationKey("user", alice.ID, "agent", agent.ID)
	require.NoError(t, err)
	crSpec, verr := messages.NormalizeCommandRequest("command_request", &messages.CommandRequestInput{
		Key:    "run-echo",
		Script: "echo hello\n",
	})
	require.Nil(t, verr)
	promptMsg := &store.Message{
		ID: api.NewUUID(), ProjectID: proj.ID,
		Sender: "agent:" + agent.Slug, SenderID: agent.ID,
		Recipient: "user:" + alice.ID, ConversationID: testEnsureConvForKey(t, st, proj.ID, dmKey), Channel: "web",
		CreatedAt: time.Now().UTC(),
	}
	crRes, err := st.CreateCommandRequestPrompt(ctx, &store.CommandRequestPromptInput{
		Message:      promptMsg,
		Intro:        "Please run",
		ProjectName:  proj.Name,
		ApproverHint: alice.Email,
		AgentID:      agent.ID,
		AgentName:    agent.Slug,
		ApproverID:   alice.ID,
		Request:      crSpec,
		Now:          time.Now().UTC(),
		TTL:          24 * time.Hour,
	})
	require.NoError(t, err)
	crRow := crRes.Request

	aliceTok := c2SessionToken(t, srv, alice)
	bobTok := c2SessionToken(t, srv, bob)
	malformed := []byte("{not-json")

	t.Run("handleCommandRequestApprove", func(t *testing.T) {
		path := "/api/v1/command-requests/" + crRow.ID + "/approve"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("non-approver gets 403 not_approver and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, bobTok, body)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), msgaction.ConflictCmdNotApprover)
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("authorized approver decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})

	t.Run("handleCommandRequestDismiss", func(t *testing.T) {
		path := "/api/v1/command-requests/" + crRow.ID + "/dismiss"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("non-approver gets 403 not_approver and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, bobTok, body)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), msgaction.ConflictCmdNotApprover)
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("authorized approver decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})
}

func TestAuthzBeforeReadC2_FixtureCleanup(t *testing.T) {
	srv, st := newTestIdentityServer(t, true)
	ctx := context.Background()

	_, issuerTok := tiIssuer(t, srv, st, "cleanup-issuer")
	member := &store.User{
		ID: api.NewUUID(), Email: "cleanup-member@example.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, member))
	memberTok := c2SessionToken(t, srv, member)

	path := "/api/v1/test-identities/cleanup"
	nonEmpty := []byte(`{"ids":["abc"]}`)

	t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
		body := newC2CountingReader(nonEmpty)
		rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("caller without test_identity.issue gets 403 and reads 0 bytes", func(t *testing.T) {
		body := newC2CountingReader(nonEmpty)
		rec := c2DoRaw(t, srv, http.MethodPost, path, memberTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("workload credential without delegation state gets 403 and reads 0 bytes", func(t *testing.T) {
		// Direct invocation with a workload-delegation credential context and no
		// workloadDelegationState: rejected with 403 and 0 bytes read. Also pin
		// cleanupScopeFor's own fail-closed behavior for this context.
		issuerIdent := NewAuthenticatedUser(member.ID, member.Email, member.DisplayName, store.UserRoleAdmin, "api")
		reqCtx := contextWithIdentity(context.Background(), issuerIdent)
		reqCtx = contextWithCredentialContext(reqCtx, CredentialContext{
			Kind: CredentialKindWorkloadDelegation,
			ID:   api.NewUUID(),
		})
		_, ok := srv.cleanupScopeFor(reqCtx, issuerIdent)
		assert.False(t, ok, "cleanupScopeFor must fail closed without workload delegation state")

		body := newC2CountingReader(nonEmpty)
		req := httptest.NewRequest(http.MethodPost, path, body).WithContext(reqCtx)
		rec := httptest.NewRecorder()
		srv.handleTestIdentityCleanup(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("authorized issuer with non-empty body gets 400", func(t *testing.T) {
		body := newC2CountingReader(nonEmpty)
		rec := c2DoRaw(t, srv, http.MethodPost, path, issuerTok, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Positive(t, body.bytesRead.Load())
	})
}

func TestAuthzBeforeReadC2_TestIdentities(t *testing.T) {
	srv, st := newTestIdentityServer(t, true)
	srv.testIdentityWeb = newTestIdentityWebState(TestIdentityWebSessionKey{Key: bytes.Repeat([]byte{0x42}, testIdentityWebKeyLen)})

	issuerAID, issuerATok := tiIssuer(t, srv, st, "ti-issuer-a")
	_, issuerBTok := tiIssuer(t, srv, st, "ti-issuer-b")
	fixtureA := tiStoreFixture(t, st, issuerAID, time.Now().Add(time.Hour))

	malformed := []byte("{not-json")

	t.Run("handleIssueTestIdentityToken", func(t *testing.T) {
		path := "/api/v1/test-identities/" + fixtureA.ID + "/token"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("other issuer gets 404 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, issuerBTok, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("owning issuer decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, issuerATok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})

	t.Run("handleIssueTestIdentityWebCode", func(t *testing.T) {
		path := "/api/v1/test-identities/" + fixtureA.ID + "/web-login-code"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("other issuer gets 404 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, issuerBTok, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("owning issuer decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, issuerATok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})

		t.Run("admin-kind identity caller failing testAdminCredentialIssuer gets 403 and reads 0 bytes", func(t *testing.T) {
			// Enable admin web sessions so testIdentityWebKindAdmitted passes; issuerA
			// owns adminTarget (passes canManageTestIdentity) and issuerATok carries
			// test_identity:issue (passes testIdentityCallerAdmitting), but lacks
			// test_identity:issue_admin so testAdminCredentialIssuer refuses with 403.
			prevGate := srv.testAdminGate
			prevWeb := srv.testAdminWeb
			t.Cleanup(func() {
				srv.testAdminGate = prevGate
				srv.testAdminWeb = prevWeb
			})
			srv.testAdminGate = testAdminGate{hubAdmin: true}
			srv.testAdminWeb = testAdminWebState{on: true}

			issuanceID := api.NewUUID()
			exp := time.Now().Add(time.Hour)
			adminTarget := &store.User{
				ID:          api.NewUUID(),
				Email:       "test-admin-web-" + api.NewUUID()[:12] + "@scion-test-hub-admin.invalid",
				DisplayName: "Admin Web Code Target",
				Role:        store.UserRoleMember,
				Status:      store.UserStatusActive,
				Kind:        store.UserKindTestHubAdmin,
				ExpiresAt:   &exp,
				IssuedBy:    &issuerAID,
				IssuanceID:  &issuanceID,
				Created:     time.Now(),
			}
			rd, err := st.GetRoleDefinitionByName(context.Background(), store.SystemRoleHubAdmin, store.RoleScopeSystem)
			require.NoError(t, err)
			require.NotNil(t, rd)
			_, err = st.CreateTestAdminUser(context.Background(), adminTarget, rd.ID)
			require.NoError(t, err)

			adminPath := "/api/v1/test-identities/" + adminTarget.ID + "/web-login-code"

			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, adminPath, issuerATok, body)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())

			// Control: a UAT carrying test_identity:issue_admin passes testAdminCredentialIssuer
			// and reaches decodeTestIdentityBody (400 on malformed JSON).
			adminIssueTok := mintHubConfigToken(t, srv, issuerAID, hubBoundary(), "test_identity:issue_admin")
			ctrlBody := newC2CountingReader(malformed)
			ctrlRec := c2DoRaw(t, srv, http.MethodPost, adminPath, adminIssueTok, ctrlBody)
			assert.Equal(t, http.StatusBadRequest, ctrlRec.Code, ctrlRec.Body.String())
			assert.Positive(t, ctrlBody.bytesRead.Load())
		})
	})

	t.Run("handleIssueTestAdminTokenThroughDelegation", func(t *testing.T) {
		// Direct handler invocation with a synthetic admin-scope workload delegation state:
		// verifies unmanaged identity returns 404 with 0 bytes read, while a managed identity
		// reaches decodeTestIdentityBody (400 on malformed JSON).
		delegID := api.NewUUID()
		otherDelegID := api.NewUUID()
		issuanceID := api.NewUUID()
		exp := time.Now().Add(time.Hour)
		managedAdmin := &store.User{
			ID:                 api.NewUUID(),
			Email:              "test-admin-" + api.NewUUID()[:12] + "@scion-test-hub-admin.invalid",
			DisplayName:        "Managed Test Hub Admin",
			Role:               store.UserRoleMember,
			Status:             store.UserStatusActive,
			Kind:               store.UserKindTestHubAdmin,
			ExpiresAt:          &exp,
			IssuedBy:           &issuerAID,
			IssuanceID:         &issuanceID,
			IssuerDelegationID: &delegID,
			Created:            time.Now(),
		}
		rd, err := st.GetRoleDefinitionByName(context.Background(), store.SystemRoleHubAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		require.NotNil(t, rd)
		_, err = st.CreateTestAdminUser(context.Background(), managedAdmin, rd.ID)
		require.NoError(t, err)

		srv.testAdminGate = testAdminGate{hubAdmin: true}
		callerIdent := NewAuthenticatedUser(issuerAID, "ti-issuer-a@example.com", "Issuer A", store.UserRoleAdmin, "api")
		allowed := map[string]bool{permissionTestIdentityIssueAdmin: true}

		t.Run("unmanaged identity gets 404 and reads 0 bytes", func(t *testing.T) {
			wl := NewWorkloadDelegationState(&store.TestIdentityDelegation{
				ID:        otherDelegID,
				GrantorID: issuerAID,
				Scope:     testIdentityDelegationAdminScope,
			}, "", time.Time{}, "", false, nil)
			body := newC2CountingReader(malformed)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test-identities/"+managedAdmin.ID+"/token", body)
			req.SetPathValue("id", managedAdmin.ID)
			rec := httptest.NewRecorder()
			srv.handleIssueTestAdminTokenThroughDelegation(rec, req, callerIdent, wl, allowed)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("managed identity with non-live-admin grantor failing testAdminCredentialIssuer gets 403 and reads 0 bytes", func(t *testing.T) {
			// The delegation manages demotedAdmin and the tier is enabled, so the
			// request reaches testAdminCredentialIssuer, where canIssueTestAdmin
			// rejects the non-admin grantor with 403 before decodeTestIdentityBody.
			demotedGrantor := &store.User{
				ID:          api.NewUUID(),
				Email:       "demoted-grantor-" + api.NewUUID()[:8] + "@example.com",
				DisplayName: "Demoted Grantor",
				Role:        store.UserRoleMember,
				Status:      store.UserStatusActive,
			}
			require.NoError(t, st.CreateUser(context.Background(), demotedGrantor))

			demotedDelegID := api.NewUUID()
			demotedIssuanceID := api.NewUUID()
			demotedAdmin := &store.User{
				ID:                 api.NewUUID(),
				Email:              "test-admin-demoted-" + api.NewUUID()[:12] + "@scion-test-hub-admin.invalid",
				DisplayName:        "Managed Admin of Demoted Grantor",
				Role:               store.UserRoleMember,
				Status:             store.UserStatusActive,
				Kind:               store.UserKindTestHubAdmin,
				ExpiresAt:          &exp,
				IssuedBy:           &demotedGrantor.ID,
				IssuanceID:         &demotedIssuanceID,
				IssuerDelegationID: &demotedDelegID,
				Created:            time.Now(),
			}
			_, err := st.CreateTestAdminUser(context.Background(), demotedAdmin, rd.ID)
			require.NoError(t, err)

			demotedWL := NewWorkloadDelegationState(&store.TestIdentityDelegation{
				ID:        demotedDelegID,
				GrantorID: demotedGrantor.ID,
				Scope:     testIdentityDelegationAdminScope,
			}, "", time.Time{}, "", false, nil)
			demotedCaller := NewAuthenticatedUser(demotedGrantor.ID, demotedGrantor.Email, demotedGrantor.DisplayName, store.UserRoleMember, "api")

			body := newC2CountingReader(malformed)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test-identities/"+demotedAdmin.ID+"/token", body)
			req.SetPathValue("id", demotedAdmin.ID)
			reqCtx := contextWithCredentialContext(req.Context(), CredentialContext{
				Kind: CredentialKindWorkloadDelegation,
				ID:   demotedWL.Delegation().ID,
			})
			reqCtx = ContextWithWorkloadDelegationState(reqCtx, demotedWL)
			req = req.WithContext(reqCtx)
			rec := httptest.NewRecorder()
			srv.handleIssueTestAdminTokenThroughDelegation(rec, req, demotedCaller, demotedWL, allowed)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), testAdminReasonNotLiveAdmin)
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("managed identity decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			wl := NewWorkloadDelegationState(&store.TestIdentityDelegation{
				ID:        delegID,
				GrantorID: issuerAID,
				Scope:     testIdentityDelegationAdminScope,
			}, "", time.Time{}, "", false, nil)
			body := newC2CountingReader(malformed)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test-identities/"+managedAdmin.ID+"/token", body)
			req.SetPathValue("id", managedAdmin.ID)
			reqCtx := contextWithCredentialContext(req.Context(), CredentialContext{
				Kind: CredentialKindWorkloadDelegation,
				ID:   wl.Delegation().ID,
			})
			reqCtx = ContextWithWorkloadDelegationState(reqCtx, wl)
			req = req.WithContext(reqCtx)
			rec := httptest.NewRecorder()
			srv.handleIssueTestAdminTokenThroughDelegation(rec, req, callerIdent, wl, allowed)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})
	})
}

func TestAuthzBeforeReadC2_AgentDelegationAndStrictBound(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	c2EnableExperiments(t, srv, st, map[string]bool{
		"hub.agent_delegation": true,
	})

	proj := &store.Project{ID: api.NewUUID(), Slug: "abr-c2-ad", Name: "AD Proj"}
	require.NoError(t, st.CreateProject(ctx, proj))

	alice := &store.User{
		ID: api.NewUUID(), Email: "alice-ad@example.com", DisplayName: "Alice",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive,
	}
	carol := &store.User{
		ID: api.NewUUID(), Email: "carol-ad@example.com", DisplayName: "Carol",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	require.NoError(t, st.CreateUser(ctx, carol))
	grantProjectAccessOnly(t, st, alice.ID, proj.ID)
	grantProjectAccessOnly(t, st, carol.ID, proj.ID)

	agentA := &store.Agent{
		ID: api.NewUUID(), Slug: "ad-agent-a", Name: "ad-agent-a",
		ProjectID: proj.ID, Phase: string(state.PhaseRunning),
		OwnerID: alice.ID, Ancestry: []string{alice.ID},
	}
	agentB := &store.Agent{
		ID: api.NewUUID(), Slug: "ad-agent-b", Name: "ad-agent-b",
		ProjectID: proj.ID, Phase: string(state.PhaseRunning),
		OwnerID: alice.ID, Ancestry: []string{alice.ID},
	}
	require.NoError(t, st.CreateAgent(ctx, agentA))
	require.NoError(t, st.CreateAgent(ctx, agentB))

	aliceTok := c2SessionToken(t, srv, alice)
	carolTok := c2SessionToken(t, srv, carol)
	malformed := []byte("{not-json")
	oversized := []byte(`{"name":"` + strings.Repeat("a", int(apierr.DefaultMaxJSONBodyBytes)+1024) + `"}`)

	t.Run("handleCreateAgentDelegation", func(t *testing.T) {
		path := "/api/v1/agents/" + agentA.ID + "/delegations"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("non-controller gets 403 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, carolTok, body)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), errCodeIssuerNotController)
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("authorized controller decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})

		t.Run("oversized body returns 413 payload_too_large and stops at cap", func(t *testing.T) {
			body := newC2CountingReader(oversized)
			rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
			c2AssertPayloadTooLarge(t, rec)
			assert.LessOrEqual(t, body.bytesRead.Load(), apierr.DefaultMaxJSONBodyBytes+1)
		})

		t.Run("oversized body triggers Connection: close via MaxBytesReader ResponseWriter", func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req CreateAgentDelegationRequest
				err := readJSONStrict(w, r, &req)
				if apierr.IsMaxBytesError(err) {
					writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			req, err := http.NewRequest(http.MethodPost, ts.URL, bytes.NewReader(oversized))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			respBody, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, string(respBody))
			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(respBody, &errResp), string(respBody))
			assert.Equal(t, "payload_too_large", errResp.Error.Code)
			assert.True(t, resp.Close, "expected readJSONStrict MaxBytesReader overflow to trigger Connection: close")
		})
	})

	t.Run("handleExchangeAgentDelegation", func(t *testing.T) {
		grant := &store.AgentDelegationGrant{
			ID:                      api.NewUUID(),
			AgentID:                 agentA.ID,
			AgentProjectID:          agentA.ProjectID,
			AgentGeneration:         agentA.Generation,
			IssuerUserID:            alice.ID,
			Name:                    "abr-grant",
			BoundaryKind:            string(BoundaryKindHub),
			CeilingVersion:          int(permissions.CeilingVersionV1),
			CeilingPermissionIDs:    []string{"agent.read"},
			MaxCredentialTTLSeconds: 300,
			ExpiresAt:               time.Now().UTC().Add(time.Hour),
			IssuanceAuditID:         api.NewUUID(),
		}
		require.NoError(t, st.CreateAgentDelegationGrant(ctx, grant))

		tokenA, err := srv.issueAgentTokenForTest(ctx, agentA)
		require.NoError(t, err)
		tokenB, err := srv.issueAgentTokenForTest(ctx, agentB)
		require.NoError(t, err)

		pathA := "/api/v1/agents/" + agentA.ID + "/delegations/" + grant.ID + "/exchange"
		pathB := "/api/v1/agents/" + agentB.ID + "/delegations/" + grant.ID + "/exchange"

		t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, pathA, "", body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("other agent targeting grant gets 404 and reads 0 bytes", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, pathB, tokenB, body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), errCodeGrantNotFound)
			assert.Zero(t, body.bytesRead.Load())
		})

		t.Run("owning agent decodes body and gets 400 on malformed JSON", func(t *testing.T) {
			body := newC2CountingReader(malformed)
			rec := c2DoRaw(t, srv, http.MethodPost, pathA, tokenA, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Positive(t, body.bytesRead.Load())
		})

		t.Run("oversized body returns 413 payload_too_large and stops at cap", func(t *testing.T) {
			body := newC2CountingReader(oversized)
			rec := c2DoRaw(t, srv, http.MethodPost, pathA, tokenA, body)
			c2AssertPayloadTooLarge(t, rec)
			assert.LessOrEqual(t, body.bytesRead.Load(), apierr.DefaultMaxJSONBodyBytes+1)
		})
	})
}

func TestAuthzBeforeReadC2_AuthzExplainBound(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	alice := &store.User{
		ID: api.NewUUID(), Email: "alice-explain@example.com", DisplayName: "Alice",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	aliceTok := c2SessionToken(t, srv, alice)

	path := "/api/v1/authz/explain"
	oversized := []byte(`{"resource":{"type":"project","id":"` + strings.Repeat("a", int(apierr.DefaultMaxJSONBodyBytes)+1024) + `"},"action":"read"}`)

	t.Run("unauthenticated gets 401 and reads 0 bytes", func(t *testing.T) {
		body := newC2CountingReader(oversized)
		rec := c2DoRaw(t, srv, http.MethodPost, path, "", body)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("oversized body returns 413 payload_too_large and stops at cap", func(t *testing.T) {
		body := newC2CountingReader(oversized)
		rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
		c2AssertPayloadTooLarge(t, rec)
		assert.LessOrEqual(t, body.bytesRead.Load(), apierr.DefaultMaxJSONBodyBytes+1)
	})

	t.Run("valid small explain succeeds", func(t *testing.T) {
		body := newC2CountingReader([]byte(`{"resource":{"type":"project","id":"p1"},"action":"read"}`))
		rec := c2DoRaw(t, srv, http.MethodPost, path, aliceTok, body)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Positive(t, body.bytesRead.Load())
	})
}
