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
	"errors"
	"net/http"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Tests in this file stay in package hub because they exercise *Server wiring
// and pkg/hub-owned helpers (canUserReadMessage, canReadGroupConversation,
// webChatStore soft-delete lookup, and New()'s gcsLinkRateLimiter/gcsLinkSem
// construction) rather than pkg/hub/gcp.Service. All other GCS link tests live
// in pkg/hub/gcp/.

func TestGCSLink_Deny_MessageSoftDeleted(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "soft-del", "gs://bkt/o.txt")
	require.NoError(t, f.srv.webChatStore.SetMessageDeleted(context.Background(), msg.ID, time.Now()))

	rec := doRequestAsUser(t, f.srv, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"), nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonMessageNotReadable, events[0].Reason)
}

// gcsFailingWebChatStore wraps a WebChatStore, injecting a store fault from
// GetMessageExt, distinct from its ordinary "no row" (nil, nil) return — so
// a test can prove canUserReadMessage fails closed on a genuine error
// instead of treating it the same as "not soft-deleted."
type gcsFailingWebChatStore struct {
	WebChatStore
	err error
}

func (w *gcsFailingWebChatStore) GetMessageExt(context.Context, string) (*WebChatMessageExt, error) {
	return nil, w.err
}

// TestGCSLink_Deny_MessageExtLookupFails isolates canUserReadMessage's
// GetMessageExt error check specifically: every other guard passes cleanly
// (same fixture TestGCSLink_Deny_MessageSoftDeleted's positive path uses,
// just without ever soft-deleting the message), so only a genuine store
// fault from the soft-delete lookup denies the fetch.
func TestGCSLink_Deny_MessageExtLookupFails(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "extlookupfail", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))
	f.srv.webChatStore = &gcsFailingWebChatStore{WebChatStore: f.srv.webChatStore, err: errors.New("gcs test: simulated GetMessageExt store fault")}

	rec := doRequestAsUser(t, f.srv, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"), nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonMessageNotReadable, events[0].Reason)
}

// TestGCSLink_Deny_ConversationLookupStoreFault drives canUserReadMessage's
// GetConversation check with a genuine store fault, as opposed to
// TestGCSLink_Deny_ConversationLookupFails's ordinary "not found": both must
// deny with the uniform 404, no GCS or mint calls, and the
// message_not_readable audit reason.
func TestGCSLink_Deny_ConversationLookupStoreFault(t *testing.T) {
	srv, s := attachmentTestServer(t)
	var targetConvID string
	_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnGetConversation: func(ctx context.Context, id string) (*store.Conversation, error) {
				if id == targetConvID {
					return nil, errors.New("gcs test: simulated GetConversation store fault")
				}
				return inner.GetConversation(ctx, id)
			},
		}
	})
	f := gcsFixtureFor(t, srv, s)
	viewer, msg := gcsHappyPathFixture(t, f, "convlookupfail", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))
	targetConvID = msg.ConversationID
	fault.Arm()

	rec := doRequestAsUser(t, f.srv, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"), nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonMessageNotReadable, events[0].Reason)
}

// TestGCSLink_Deny_GroupConversationLookupFails checks that a genuine store
// fault inside the group-read check denies with the uniform 404, end to end
// through the real gcs endpoint, not just at canReadGroupConversation's own
// unit level (see TestGCSLink_CanReadGroupConversation for that).
func TestGCSLink_Deny_GroupConversationLookupFails(t *testing.T) {
	srv, s := attachmentTestServer(t)
	_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnGetProject: func(context.Context, string) (*store.Project, error) {
				return nil, errors.New("gcs test: simulated GetProject store fault")
			},
		}
	})
	f := gcsFixtureFor(t, srv, s)
	viewer, msg := gcsHappyPathFixture(t, f, "groupconvfail", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))
	fault.Arm()

	rec := doRequestAsUser(t, f.srv, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"), nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonMessageNotReadable, events[0].Reason)
}

// TestGCSLink_LimiterProductionWiring pins the literal production limits —
// 60 requests per minute per user (1/s refill, burst 60) and 16 concurrent
// fetches — wired by New() on *Server.
func TestGCSLink_LimiterProductionWiring(t *testing.T) {
	f := newGCSFixture(t)
	require.Equal(t, 1.0, f.srv.gcsLinkRateLimiter.Rate())
	require.Equal(t, 60, f.srv.gcsLinkRateLimiter.Burst())
	require.Equal(t, 16, cap(f.srv.gcsLinkSem))
}

// gcsTestIdentity is a minimal Identity for direct (non-HTTP) unit tests of
// canReadGroupConversation (and referenced by
// identity_attestation_equivalence_sqlite_test.go).
type gcsTestIdentity struct {
	id, kind string
}

func (i gcsTestIdentity) ID() string   { return i.id }
func (i gcsTestIdentity) Type() string { return i.kind }

// TestGCSLink_CanReadGroupConversation directly unit-tests the extracted helper,
// including the GetProject error-vs-not-found distinction that no caller
// today observably depends on (canUserReadMessage collapses both to a
// single false), but which the function's own contract still commits to.
func TestGCSLink_CanReadGroupConversation(t *testing.T) {
	ctx := context.Background()

	t.Run("nil identity denies", func(t *testing.T) {
		srv, s := testServer(t)
		conv := &store.Conversation{ID: tid("crg-nilident"), Kind: "group", Surface: "native", DriftState: "active", LastActivityAt: time.Now(), CreatedAt: time.Now()}
		require.NoError(t, s.CreateConversation(ctx, conv))
		allowed, err := srv.canReadGroupConversation(ctx, nil, conv)
		require.NoError(t, err)
		require.False(t, allowed)
	})

	t.Run("projectless legacy group: participant allowed, non-participant denied", func(t *testing.T) {
		srv, s := testServer(t)
		conv := &store.Conversation{ID: tid("crg-legacy"), Kind: "group", Surface: "native", DriftState: "active", LastActivityAt: time.Now(), CreatedAt: time.Now()}
		require.NoError(t, s.CreateConversation(ctx, conv))
		member := gcsTestUser(t, s, "crg-legacy-member")
		outsider := gcsTestUser(t, s, "crg-legacy-outsider")
		require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
			ID: tid("crg-legacy-part"), ConversationID: conv.ID, PrincipalKind: "user", PrincipalID: member.ID,
			Role: "member", JoinedAt: time.Now(),
		}))

		allowed, err := srv.canReadGroupConversation(ctx, gcsTestIdentity{id: member.ID, kind: "user"}, conv)
		require.NoError(t, err)
		require.True(t, allowed)

		allowed, err = srv.canReadGroupConversation(ctx, gcsTestIdentity{id: outsider.ID, kind: "user"}, conv)
		require.NoError(t, err)
		require.False(t, allowed)
	})

	t.Run("project-scoped group: an agent from a different project is denied even with a role binding on this one", func(t *testing.T) {
		srv, s := testServer(t)
		fixture := &gcsFixture{srv: srv, store: s}
		project := gcsTestProject(t, fixture, "crg-agentproject")
		homeProject := gcsTestProject(t, fixture, "crg-agent-home-project")
		conv := &store.Conversation{
			ID: tid("crg-agentconv"), ProjectID: &project.ID, Kind: "group", Surface: "native",
			DriftState: "active", LastActivityAt: time.Now(), CreatedAt: time.Now(),
		}
		require.NoError(t, s.CreateConversation(ctx, conv))
		foreignAgentRecord := gcsTestAgent(t, s, homeProject, "crg-foreign-agent", nil)
		grantAgentProjectAccess(t, s, foreignAgentRecord.ID, project.ID)

		foreignAgent := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: foreignAgentRecord.ID},
			ProjectID: homeProject.ID,
			Scopes:    []AgentTokenScope{ScopeProjectRead},
		}}
		allowed, err := srv.canReadGroupConversation(ctx, foreignAgent, conv)
		require.NoError(t, err)
		require.False(t, allowed)
	})

	t.Run("project-scoped group: GetProject not-found denies with no error", func(t *testing.T) {
		srv, s := testServer(t)
		missingProjectID := tid("crg-missing-project")
		conv := &store.Conversation{
			ID: tid("crg-noproject"), ProjectID: &missingProjectID, Kind: "group", Surface: "native",
			DriftState: "active", LastActivityAt: time.Now(), CreatedAt: time.Now(),
		}
		require.NoError(t, s.CreateConversation(ctx, conv))

		allowed, err := srv.canReadGroupConversation(ctx, gcsTestIdentity{id: tid("crg-someone"), kind: "user"}, conv)
		require.NoError(t, err)
		require.False(t, allowed)
	})

	t.Run("project-scoped group: a genuine store fault propagates as an error, not a silent deny", func(t *testing.T) {
		boom := errors.New("boom: database is on fire")
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnGetProject: func(context.Context, string) (*store.Project, error) {
					return nil, boom
				},
			}
		})
		project := gcsTestProject(t, &gcsFixture{srv: srv, store: s}, "crg-faultproject")
		conv := &store.Conversation{
			ID: tid("crg-fault"), ProjectID: &project.ID, Kind: "group", Surface: "native",
			DriftState: "active", LastActivityAt: time.Now(), CreatedAt: time.Now(),
		}
		require.NoError(t, s.CreateConversation(ctx, conv))

		fault.Arm()
		allowed, err := srv.canReadGroupConversation(ctx, gcsTestIdentity{id: tid("crg-someone-2"), kind: "user"}, conv)
		require.ErrorIs(t, err, boom)
		require.False(t, allowed)
	})
}
