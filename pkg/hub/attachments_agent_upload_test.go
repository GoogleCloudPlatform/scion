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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Agent uploads of attachments stored as artifacts (ptone/scion#4596,
// design section 6.1).

// agentToken mints an agent token for a with the full agent role.
func (f *refFixture) agentToken(t *testing.T, a *store.Agent) string {
	t.Helper()
	token, err := f.srv.GenerateAgentToken(a.ID, a.ProjectID, a.Ancestry, AgentRoleFull, nil)
	require.NoError(t, err)
	return token
}

// agentRequest serves req through the hub's full handler with agent a's
// token.
func (f *refFixture) agentRequest(t *testing.T, a *store.Agent, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req.Header.Set("Authorization", "Bearer "+f.agentToken(t, a))
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

// agentUpload uploads one file as agent a through the full handler and
// returns the answer.
func (f *refFixture) agentUpload(t *testing.T, a *store.Agent, name, content string) *httptest.ResponseRecorder {
	t.Helper()
	return f.agentRequest(t, a, attachmentUploadRequest(t, f.projB.ID, name, content))
}

// directAttachmentRoute serves the upload collection route (routeGuard,
// chatAttachmentRoute and the handler) with ctx as the request context,
// as an internal caller would set it.
func (f *refFixture) directAttachmentRoute(t *testing.T, ctx context.Context, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h := f.srv.guarded(chatAttachmentsPath, f.srv.chatAttachmentRoute(f.srv.handleChatAttachments))
	h(rec, req.WithContext(ctx))
	return rec
}

// TestAgentUpload_CreatesAgentUploadScope: an agent's upload is stored in
// its own upload scope, owned by the agent; the project_id form value
// (here another project) is ignored.
func TestAgentUpload_CreatesAgentUploadScope(t *testing.T) {
	f := newRefFixture(t)
	st := enableAttachmentArtifacts(t, f)
	rec := f.agentUpload(t, f.aa, "report.txt", "agent bytes")
	id := uploadedAttachmentID(t, rec, "report.txt")
	a, err := st.GetAttachment(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, artifacts.ScopeKindUpload, a.ScopeKind)
	require.Equal(t, artifacts.PrincipalRef(artifacts.PrincipalKindAgent, f.aa.ID), a.ScopeRef)
	require.Equal(t, artifacts.PrincipalKindAgent, a.OwnerKind)
	require.Equal(t, f.aa.ID, a.OwnerRef)
	require.Nil(t, a.MessageProjectID, "an upload has no project until it is bound")
}

// TestAgentUpload_RefusedWhenAgentMaySendFalse (K1): an agent that may not
// send gets 403 and nothing is stored.
func TestAgentUpload_RefusedWhenAgentMaySendFalse(t *testing.T) {
	f := newRefFixture(t)
	st := enableAttachmentArtifacts(t, f)
	held := &store.Agent{ID: uuid.NewString(), ProjectID: f.projA.ID, Name: "held", Slug: "held",
		Phase: "running", OwnerID: f.ua.ID, CreatedBy: f.ua.ID}
	require.NoError(t, f.st.CreateAgent(context.Background(), held))
	holdAgentFor(t, f.st, held.ID, f.projA.ID, f.ua.ID)
	_, ok := f.srv.agentMaySend(storedAgentContext(held))
	require.False(t, ok)
	rec := f.directAttachmentRoute(t, storedAgentContext(held), attachmentUploadRequest(t, "", "x.txt", "x"))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	requireNoUploads(t, st, artifacts.PrincipalKindAgent, held.ID)
}

// requireNoUploads asserts that principal (kind, ref) has no upload.
func requireNoUploads(t *testing.T, st artifacts.Store, kind, ref string) {
	t.Helper()
	refs, err := st.ListLiveScopeRefs(context.Background(), artifacts.ScopeKindUpload, "", 1000)
	require.NoError(t, err)
	require.NotContains(t, refs, artifacts.PrincipalRef(kind, ref), "an upload was stored")
}

// TestAgentUpload_ExperimentOff_Distinct404: with the experiment off an
// agent upload answers 404 with code attachment_artifacts_unavailable.
func TestAgentUpload_ExperimentOff_Distinct404(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	setAttachmentExperiments(t, f.srv, false)
	rec := f.agentUpload(t, f.aa, "report.txt", "agent bytes")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), codeAttachmentArtifactsUnavailable)
}

// TestAgentUpload_DelegatedCredentialRefused: a delegated agent credential
// is refused on the upload route.
func TestAgentUpload_DelegatedCredentialRefused(t *testing.T) {
	f := newRefFixture(t)
	st := enableAttachmentArtifacts(t, f)
	id := adtTestIdentity(f.aa.ID, f.projA.ID)
	ctx := contextWithCredentialContext(contextWithIdentity(context.Background(), id), credentialContextForIdentity(id))
	rec := f.directAttachmentRoute(t, ctx, attachmentUploadRequest(t, "", "x.txt", "x"))
	require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	require.NotEqual(t, http.StatusCreated, rec.Code)
	_, ok := f.srv.agentMaySend(ctx)
	require.False(t, ok)
	requireNoUploads(t, st, artifacts.PrincipalKindAgent, f.aa.ID)
}

// TestAgentUpload_NotInStandingRefused (K10): with a valid token, an agent
// whose upward chain is held and an agent whose root user is no longer
// admitted get 403; a held agent (whose own token the hub refuses at
// authentication) is refused by agentMaySend too.
func TestAgentUpload_NotInStandingRefused(t *testing.T) {
	t.Run("upward chain held", func(t *testing.T) {
		f := newRefFixture(t)
		enableAttachmentArtifacts(t, f)
		child := &store.Agent{ID: uuid.NewString(), ProjectID: f.projA.ID, Name: "child", Slug: "child",
			Phase: "running", OwnerID: f.ua.ID, CreatedBy: f.aa.ID, Ancestry: []string{f.ua.ID, f.aa.ID}}
		require.NoError(t, f.st.CreateAgent(context.Background(), child))
		delegate(t, f.st, store.DelegationPrincipalAgent, f.aa.ID, child)
		require.Equal(t, http.StatusCreated, f.agentUpload(t, child, "ok.txt", "before").Code, "precondition: the child uploads")
		holdAgentFor(t, f.st, f.aa.ID, f.projA.ID, f.ua.ID)
		requireStandingReason(t, f.srv.agentStanding(context.Background(), child.ID), standingReasonChainHeld)
		rec := f.agentUpload(t, child, "after.txt", "after")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
	t.Run("root user not admitted", func(t *testing.T) {
		f := newRefFixture(t)
		enableAttachmentArtifacts(t, f)
		require.Equal(t, http.StatusCreated, f.agentUpload(t, f.aa, "ok.txt", "before").Code, "precondition: aa uploads")
		f.revokeProjectAccess(t, f.ua, f.projA)
		rec := f.agentUpload(t, f.aa, "after.txt", "after")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
	t.Run("held agent", func(t *testing.T) {
		f := newRefFixture(t)
		enableAttachmentArtifacts(t, f)
		holdAgentFor(t, f.st, f.aa.ID, f.projA.ID, f.ua.ID)
		rec := f.directAttachmentRoute(t, storedAgentContext(f.aa), attachmentUploadRequest(t, "", "x.txt", "x"))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
}

// TestAgentUpload_ReadableOnlyByUploader: the agent's own user and another
// user get the unknown-id answer for the agent's unbound upload.
func TestAgentUpload_ReadableOnlyByUploader(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	id := uploadedAttachmentID(t, f.agentUpload(t, f.aa, "report.txt", "agent bytes"), "report.txt")
	missing := f.download(t, f.ua, uuid.NewString())
	require.Equal(t, http.StatusNotFound, missing.status)
	requireSameAnswer(t, missing, f.download(t, f.ua, id))
	requireSameAnswer(t, missing, f.download(t, f.ub, id))
}

// TestAgentUpload_NoLegacyStoreNeeded: with no AttachmentStore configured,
// an agent upload still succeeds.
func TestAgentUpload_NoLegacyStoreNeeded(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	f.srv.SetAttachmentStore(nil)
	uploadedAttachmentID(t, f.agentUpload(t, f.aa, "report.txt", "agent bytes"), "report.txt")
}

// TestAgentByID_Refused (K16): an agent credential on the by-id route is
// refused by the route wrapper, for artifact and legacy ids alike.
func TestAgentByID_Refused(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	artifactID := uploadedAttachmentID(t, f.agentUpload(t, f.aa, "own.txt", "agent bytes"), "own.txt")
	legacy := f.attach(t, f.projA.ID, f.aa.ID, "legacy.txt")
	for _, id := range []string{artifactID, legacy} {
		rec := f.agentRequest(t, f.aa, httptest.NewRequest(http.MethodGet, "/api/v1/chat/attachments/"+id, nil))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "agent bytes")

		// The wrapper itself refuses: the handler behind it is never
		// reached for an agent on the by-id route.
		reached := false
		h := f.srv.chatAttachmentRoute(func(http.ResponseWriter, *http.Request) { reached = true })
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/attachments/"+id, nil)
		h(w, req.WithContext(storedAgentContext(f.aa)))
		require.False(t, reached, "chatAttachmentRoute hands an agent on the by-id route to its handler")
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	}
}

// probeResponse decodes the full capability probe answer.
func probeResponse(t *testing.T, rec *httptest.ResponseRecorder) attachmentUploadProbe {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got attachmentUploadProbe
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	return got
}

// probe asks the capability probe through the full handler.
func probeAnswer(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return probeResponse(t, rec).Uploads
}

// TestAttachmentProbe_AnswersPerCredential: sessions and agents that may
// send get "artifact" while the experiment is on; with it off, "legacy".
// The probe uploads nothing.
func TestAttachmentProbe_AnswersPerCredential(t *testing.T) {
	f := newRefFixture(t)
	st := enableAttachmentArtifacts(t, f)
	session := doRequestAsUser(t, f.srv, f.ua, http.MethodGet, chatAttachmentsPath, nil)
	require.Equal(t, "artifact", probeAnswer(t, session))
	require.Equal(t, "artifact", probeAnswer(t, f.agentRequest(t, f.aa, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil))))
	requireNoUploads(t, st, artifacts.PrincipalKindAgent, f.aa.ID)

	setAttachmentExperiments(t, f.srv, false)
	require.Equal(t, "legacy", probeAnswer(t, doRequestAsUser(t, f.srv, f.ua, http.MethodGet, chatAttachmentsPath, nil)))
	require.Equal(t, "legacy", probeAnswer(t, f.agentRequest(t, f.aa, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil))))
}

// delegate records an active delegation edge from (delegatorType,
// delegatorID) to agent a, as the hub records it when it creates a.
func delegate(t *testing.T, s store.Store, delegatorType, delegatorID string, a *store.Agent) {
	t.Helper()
	delegateWithCeiling(t, s, delegatorType, delegatorID, a, store.EffectCeiling{Kind: store.EffectCeilingPrincipal})
}

// delegateWithCeiling is delegate with the edge's effect ceiling given.
func delegateWithCeiling(t *testing.T, s store.Store, delegatorType, delegatorID string, a *store.Agent, ceiling store.EffectCeiling) {
	t.Helper()
	require.NoError(t, s.CreateDelegationEdge(context.Background(), &store.DelegationEdge{
		DelegatorType: delegatorType, DelegatorID: delegatorID,
		DelegateType: store.DelegationPrincipalAgent, DelegateID: a.ID,
		ScopeType: store.RoleScopeProject, ScopeID: a.ProjectID,
		Role: string(AgentRoleBaseline), Active: true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:   store.ProvenanceVersionV1,
			SourcePrincipalKind: delegatorType, SourcePrincipalID: delegatorID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: ceiling,
	}))
}

// TestAttachmentProbe_AnyTokenReads: the probe describes only the caller's
// own upload capability, so any user access token reads it, whatever its
// selectors or boundary. A token uploads to the artifact service
// (ptone/scion#4596, section 9), so it gets "artifact"; the upload and
// the send keep their token checks.
func TestAttachmentProbe_AnyTokenReads(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	for _, token := range []*ScopedUserIdentity{
		selfToken(t, f.ua.ID, hubBoundary(), "project:read"),
		selfToken(t, f.ua.ID, projectBoundary(f.projB.ID), "agent:read"),
	} {
		req := httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil)
		rec := httptest.NewRecorder()
		f.srv.chatAttachmentRoute(f.srv.handleChatAttachments)(rec, req.WithContext(contextWithIdentity(req.Context(), token)))
		require.Equal(t, "artifact", probeAnswer(t, rec))
	}
}

// TestAgentMaySend_NilRecordRefused: when the agent lookup answers
// (nil, nil), the agent may not send, the same answer as not found.
func TestAgentMaySend_NilRecordRefused(t *testing.T) {
	f := newRefFixture(t)
	// One standing memo for both calls: the control records the standing
	// answer, so the second call reaches agentMaySend's own lookup.
	ctx := withStandingMemo(storedAgentContext(f.aa))
	_, ok := f.srv.agentMaySend(ctx)
	require.True(t, ok, "control: the agent may send with the real store")
	f.faults.nilGetAgent = true
	f.fault.Arm()
	a, ok := f.srv.agentMaySend(ctx)
	require.False(t, ok)
	require.Nil(t, a)
}

// roleAgentToken creates a project A agent with the given role and a principal
// delegation edge from ua, and mints a token carrying exact ScopesForRole(role).
func (f *refFixture) roleAgentToken(t *testing.T, name string, role AgentRole) (*store.Agent, string) {
	t.Helper()
	ctx := context.Background()
	a := &store.Agent{ID: uuid.NewString(), ProjectID: f.projA.ID, Name: name, Slug: name,
		Phase: "running", OwnerID: f.ua.ID, CreatedBy: f.ua.ID, Ancestry: []string{f.ua.ID},
		AppliedConfig: &store.AgentAppliedConfig{AgentRole: string(role)}}
	require.NoError(t, f.st.CreateAgent(ctx, a))
	require.NoError(t, f.st.CreateDelegationEdge(ctx, &store.DelegationEdge{
		DelegatorType: store.DelegationPrincipalUser, DelegatorID: f.ua.ID,
		DelegateType: store.DelegationPrincipalAgent, DelegateID: a.ID,
		ScopeType: store.RoleScopeProject, ScopeID: a.ProjectID,
		Role: string(role), Active: true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    f.ua.ID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))
	token := f.srv.generateRecordedAgentToken(t, a.ID, a.ProjectID, ScopesForRole(role), a.Ancestry)
	return a, token
}

// ceilingAgentToken stores a baseline-role agent of project A rooted at
// user ua, delegated by ua under ceiling and given a run, and returns it
// with a token minted the way a dispatcher mints one (AuthorizeAgentToken),
// so the chain ceiling filters the token's scopes. Tokens minted with no
// ceiling always carry project:artifact:read, which hid ptone/scion#7362.
func (f *refFixture) ceilingAgentToken(t *testing.T, name string, ceiling store.EffectCeiling) (*store.Agent, string) {
	t.Helper()
	ctx := context.Background()
	a := &store.Agent{ID: uuid.NewString(), ProjectID: f.projA.ID, Name: name, Slug: name,
		Phase: "running", OwnerID: f.ua.ID, CreatedBy: f.ua.ID, Ancestry: []string{f.ua.ID},
		AppliedConfig: &store.AgentAppliedConfig{AgentRole: string(AgentRoleBaseline)}}
	require.NoError(t, f.st.CreateAgent(ctx, a))
	delegateWithCeiling(t, f.st, store.DelegationPrincipalUser, f.ua.ID, a, ceiling)
	_, err := f.st.SetAgentRunID(ctx, a.ID, uuid.NewString(), nil)
	require.NoError(t, err)
	stored, err := f.st.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	token, err := f.srv.issueAgentTokenForTest(ctx, stored)
	require.NoError(t, err)
	return stored, token
}

// agentTokenRequest serves req through the hub's full handler with the agent
// token token.
func (f *refFixture) agentTokenRequest(t *testing.T, token string, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

// agentTokenContext is the request context the auth middleware builds for
// the agent token token.
func (f *refFixture) agentTokenContext(t *testing.T, token string) context.Context {
	t.Helper()
	claims, err := f.srv.GetAgentTokenService().ValidateAgentToken(token)
	require.NoError(t, err)
	id := &agentIdentityWrapper{claims}
	ctx := contextWithCredentialContext(contextWithIdentity(context.Background(), id), credentialContextForIdentity(id))
	return withStandingMemo(ctx)
}

// boundedArtifactReadCeiling is preArtifactReadCeiling with artifact.read
// added: a bounded ceiling that admits project:artifact:read on the agent's
// minted token without artifact.create (so project:artifact:write is withheld).
func boundedArtifactReadCeiling() store.EffectCeiling {
	ids := append([]string(nil), preArtifactReadCeiling().PermissionIDs...)
	ids = append(ids, "artifact.read")
	return boundedCeiling(ids...)
}

// boundedArtifactWriteCeiling is boundedArtifactReadCeiling with
// artifact.create added: a bounded ceiling that admits both
// project:artifact:read and project:artifact:write on the agent's minted token.
func boundedArtifactWriteCeiling() store.EffectCeiling {
	ids := append([]string(nil), boundedArtifactReadCeiling().PermissionIDs...)
	ids = append(ids, "artifact.create")
	return boundedCeiling(ids...)
}

// TestAgentUpload_CeilingWithoutArtifactWrite_Unavailable (ptone/scion#7362,
// ptone/scion#7366, ptone/scion#7369): an agent in good standing whose token
// lacks project:artifact:read or project:artifact:write (unrecorded ceiling,
// bounded ceiling without artifact.read, bounded ceiling with only
// artifact.read, or readonly role) gets the designed 404
// attachment_artifacts_unavailable on upload, not a 500; nothing is stored,
// the probe answers "legacy", and a direct CreateAttachment call is refused.
func TestAgentUpload_CeilingWithoutArtifactWrite_Unavailable(t *testing.T) {
	for _, tc := range []struct {
		name         string
		slug         string
		useRoleMint  bool
		role         AgentRole
		ceiling      store.EffectCeiling
		wantHasRead  bool
		wantHasWrite bool
	}{
		{"unrecorded", "legacy-chain", false, AgentRoleBaseline, store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}, false, false},
		{"bounded without artifact read", "bounded-no-art", false, AgentRoleBaseline, preArtifactReadCeiling(), false, false},
		{"bounded with artifact read only", "bounded-art-read-only", false, AgentRoleBaseline, boundedArtifactReadCeiling(), true, false},
		{"readonly role", "readonly-role", true, AgentRoleReadOnly, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefFixture(t)
			st := enableAttachmentArtifacts(t, f)
			var (
				a     *store.Agent
				token string
			)
			if tc.useRoleMint {
				a, token = f.roleAgentToken(t, tc.slug, tc.role)
			} else {
				a, token = f.ceilingAgentToken(t, tc.slug, tc.ceiling)
			}
			ctx := f.agentTokenContext(t, token)
			agent, _ := GetIdentityFromContext(ctx).(*agentIdentityWrapper)
			require.NotNil(t, agent)
			require.Equal(t, tc.wantHasRead, agent.HasScope(ScopeProjectArtifactRead), "precondition: project:artifact:read")
			require.Equal(t, tc.wantHasWrite, agent.HasScope(ScopeProjectArtifactWrite), "precondition: project:artifact:write")
			_, ok := f.srv.agentMaySend(ctx)
			require.True(t, ok, "precondition: the agent may send")

			rec := f.agentTokenRequest(t, token, attachmentUploadRequest(t, "", "report.txt", "agent bytes"))
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), codeAttachmentArtifactsUnavailable)
			requireNoUploads(t, st, artifacts.PrincipalKindAgent, a.ID)

			probe := f.agentTokenRequest(t, token, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil))
			require.Equal(t, "legacy", probeAnswer(t, probe))

			// Even if the hub HTTP write gate is bypassed, the artifact store
			// itself refuses an agent lacking project:artifact:write.
			_, err := f.srv.attachmentService().CreateAttachment(ctx, "direct.txt", "text/plain", http.NoBody)
			require.Error(t, err)
			requireNoUploads(t, st, artifacts.PrincipalKindAgent, a.ID)
		})
	}
}

// TestAgentUpload_CeilingWithArtifactWrite_Uploads (ptone/scion#7362,
// ptone/scion#7366, ptone/scion#7369): a baseline-role agent whose token is
// minted under a chain ceiling that allows artifact.read and artifact.create
// (principal or bounded with both) carries project:artifact:write, uploads
// (201), and the upload is owned by the agent in its own upload scope.
func TestAgentUpload_CeilingWithArtifactWrite_Uploads(t *testing.T) {
	for _, tc := range []struct {
		name        string
		slug        string
		useRoleMint bool
		ceiling     store.EffectCeiling
	}{
		{"baseline role", "baseline-role", true, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}},
		{"principal baseline", "principal-chain", false, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}},
		{"bounded with artifact write", "bounded-art-write", false, boundedArtifactWriteCeiling()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefFixture(t)
			st := enableAttachmentArtifacts(t, f)
			var (
				a     *store.Agent
				token string
			)
			if tc.useRoleMint {
				a, token = f.roleAgentToken(t, tc.slug, AgentRoleBaseline)
			} else {
				a, token = f.ceilingAgentToken(t, tc.slug, tc.ceiling)
			}
			ctx := f.agentTokenContext(t, token)
			agent, _ := GetIdentityFromContext(ctx).(*agentIdentityWrapper)
			require.NotNil(t, agent)
			require.True(t, agent.HasScope(ScopeProjectArtifactWrite), "precondition: baseline agent carries project:artifact:write")

			probe := f.agentTokenRequest(t, token, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil))
			require.Equal(t, "artifact", probeAnswer(t, probe))

			id := uploadedAttachmentID(t, f.agentTokenRequest(t, token, attachmentUploadRequest(t, "", "report.txt", "agent bytes")), "report.txt")
			got, err := st.GetAttachment(context.Background(), id)
			require.NoError(t, err)
			require.Equal(t, artifacts.ScopeKindUpload, got.ScopeKind)
			require.Equal(t, artifacts.PrincipalRef(artifacts.PrincipalKindAgent, a.ID), got.ScopeRef)
			require.Equal(t, artifacts.PrincipalKindAgent, got.OwnerKind)
			require.Equal(t, a.ID, got.OwnerRef)
		})
	}
}

// TestAttachmentWriterKind_AgreesWithAgentCanCreateAttachment (ptone/scion#7362,
// ptone/scion#7366, ptone/scion#7369): for an agent token, the hub admits an
// upload exactly when the artifact service's shared agent-permission check
// admits attachment creation (Principal + Permits(PermissionCreate)), so an
// admitted upload cannot fail with "no authenticated caller", while read-only
// agents remain served by Principal for artifact reads.
func TestAttachmentWriterKind_AgreesWithAgentCanCreateAttachment(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)
	host := newArtifactHost(f.srv)
	for _, tc := range []struct {
		name        string
		useRoleMint bool
		role        AgentRole
		ceiling     store.EffectCeiling
		served      bool
		canCreate   bool
	}{
		{"unrecorded", false, AgentRoleBaseline, store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}, false, false},
		{"bounded-without-artifact-read", false, AgentRoleBaseline, preArtifactReadCeiling(), false, false},
		{"bounded-with-artifact-read-only", false, AgentRoleBaseline, boundedArtifactReadCeiling(), true, false},
		{"readonly-role", true, AgentRoleReadOnly, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, true, false},
		{"baseline-role", true, AgentRoleBaseline, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, true, true},
		{"bounded-with-artifact-write", false, AgentRoleBaseline, boundedArtifactWriteCeiling(), true, true},
		{"principal-baseline", false, AgentRoleBaseline, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var token string
			if tc.useRoleMint {
				_, token = f.roleAgentToken(t, "agree-"+tc.name, tc.role)
			} else {
				_, token = f.ceilingAgentToken(t, "agree-"+tc.name, tc.ceiling)
			}
			ctx := f.agentTokenContext(t, token)
			_, _, _, served := host.Principal(ctx)
			require.Equal(t, tc.served, served, "Principal")
			require.Equal(t, tc.canCreate, host.agentCanCreateAttachment(ctx), "agentCanCreateAttachment")
			want := ""
			if tc.canCreate {
				want = artifacts.PrincipalKindAgent
			}
			require.Equal(t, want, f.srv.attachmentWriterKind(ctx), "attachmentWriterKind")
		})
	}
}

// TestAttachmentProbe_MaxFileBytes verifies that GET /api/v1/chat/attachments
// reports max_file_bytes for the path chosen for each caller: artifacts.max_file_bytes
// for "artifact" and server.hub.uploads.max_attachment_size for "legacy", including
// when an admin lowers the artifact limit below the uploads limit, when the
// experiment is off, and that unauthenticated callers are refused.
func TestAttachmentProbe_MaxFileBytes(t *testing.T) {
	f := newRefFixture(t)
	enableAttachmentArtifacts(t, f)

	_, legacyToken := f.ceilingAgentToken(t, "probe-legacy", store.EffectCeiling{Kind: store.EffectCeilingUnrecorded})
	_, artifactToken := f.ceilingAgentToken(t, "probe-artifact", store.EffectCeiling{Kind: store.EffectCeilingPrincipal})

	t.Run("unauthenticated caller is refused", func(t *testing.T) {
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil))
		require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	})

	t.Run("experiment on default limits", func(t *testing.T) {
		gotUser := probeResponse(t, doRequestAsUser(t, f.srv, f.ua, http.MethodGet, chatAttachmentsPath, nil))
		require.Equal(t, "artifact", gotUser.Uploads)
		require.Equal(t, artifacts.DefaultMaxFileBytes, gotUser.MaxFileBytes)

		gotAgent := probeResponse(t, f.agentTokenRequest(t, artifactToken, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil)))
		require.Equal(t, "artifact", gotAgent.Uploads)
		require.Equal(t, artifacts.DefaultMaxFileBytes, gotAgent.MaxFileBytes)

		gotLegacy := probeResponse(t, f.agentTokenRequest(t, legacyToken, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil)))
		require.Equal(t, "legacy", gotLegacy.Uploads)
		require.Equal(t, config.DefaultUploadMaxAttachmentSize, gotLegacy.MaxFileBytes)
	})

	t.Run("artifact limit lowered below uploads limit", func(t *testing.T) {
		const (
			artifactLimit = int64(5 << 20)
			uploadsLimit  = int64(12 << 20)
		)
		f.srv.config.Uploads.MaxAttachmentSize = uploadsLimit
		f.srv.SetOperationalSettings(artifactsOps(t, `{"max_file_bytes": 5242880}`))

		gotArtifact := probeResponse(t, f.agentTokenRequest(t, artifactToken, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil)))
		require.Equal(t, "artifact", gotArtifact.Uploads)
		require.Equal(t, artifactLimit, gotArtifact.MaxFileBytes)

		gotLegacy := probeResponse(t, f.agentTokenRequest(t, legacyToken, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil)))
		require.Equal(t, "legacy", gotLegacy.Uploads)
		require.Equal(t, uploadsLimit, gotLegacy.MaxFileBytes)
	})

	t.Run("experiment off reports uploads limit for all callers", func(t *testing.T) {
		const uploadsLimit = int64(12 << 20)
		f.srv.config.Uploads.MaxAttachmentSize = uploadsLimit
		setAttachmentExperiments(t, f.srv, false)

		gotUser := probeResponse(t, doRequestAsUser(t, f.srv, f.ua, http.MethodGet, chatAttachmentsPath, nil))
		require.Equal(t, "legacy", gotUser.Uploads)
		require.Equal(t, uploadsLimit, gotUser.MaxFileBytes)

		gotAgent := probeResponse(t, f.agentTokenRequest(t, artifactToken, httptest.NewRequest(http.MethodGet, chatAttachmentsPath, nil)))
		require.Equal(t, "legacy", gotAgent.Uploads)
		require.Equal(t, uploadsLimit, gotAgent.MaxFileBytes)
	})
}
