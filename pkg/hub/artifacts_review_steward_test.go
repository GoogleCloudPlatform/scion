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
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Steward fallback for artifact review notices (ptone/scion#7135).

const (
	stewardReviewArtifactID = "7b3c4d5e-0000-4000-8000-000000000001"
	stewardReviewHostile    = "\x1b[31mRED\x1b[0m \u202egnp.exe\u202c line1\nline2\u2028line3\t<script>x</script> " +
		"scion://artifact/deadbeef-0000-4000-8000-000000000666"
)

type stewardReviewFixture struct {
	srv        *Server
	st         store.Store
	project    *store.Project
	otherProj  *store.Project
	steward    *store.User
	projOwner  *store.User
	reviewer   *store.User
	bystander  *store.User
	agent      *store.Agent
	agentTok   string
	all        <-chan Event
	dispatcher *recordingDispatcher
}

func newStewardReviewFixture(t *testing.T) *stewardReviewFixture {
	t.Helper()
	srv, st := testServer(t)
	ctx := context.Background()
	f := &stewardReviewFixture{
		srv:        srv,
		st:         st,
		dispatcher: &recordingDispatcher{},
	}
	srv.SetDispatcher(f.dispatcher)

	f.project = artifactProject(t, st, "steward-review-p1")
	f.otherProj = artifactProject(t, st, "steward-review-p2")

	createTestUserWithProjectRole(t, st, tid("st-steward"), "st-steward@test.com", f.project.ID, store.ProjectRoleMember)
	var err error
	f.steward, err = st.GetUser(ctx, tid("st-steward"))
	require.NoError(t, err)

	createTestUserWithProjectRole(t, st, tid("st-projowner"), "st-projowner@test.com", f.project.ID, store.ProjectRoleOwner)
	f.projOwner, err = st.GetUser(ctx, tid("st-projowner"))
	require.NoError(t, err)

	createTestUserWithProjectRole(t, st, tid("st-bystander"), "st-bystander@test.com", f.project.ID, store.ProjectRoleMember)
	f.bystander, err = st.GetUser(ctx, tid("st-bystander"))
	require.NoError(t, err)

	f.reviewer = &store.User{
		ID:          tid("st-reviewer"),
		Email:       "st-reviewer@test.com",
		DisplayName: "\u202eMallory\x1b[2J\nReviewer",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, f.reviewer))
	createTestUserWithProjectRole(t, st, f.reviewer.ID, f.reviewer.Email, f.project.ID, store.ProjectRoleMember)

	f.agent, f.agentTok = artifactAgent(t, srv, st, f.project.ID, "steward-owner-agent", AgentRoleBaseline)

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	all, unsub := pub.Subscribe(">")
	t.Cleanup(unsub)
	srv.events = pub
	f.all = all
	return f
}

func (f *stewardReviewFixture) notice(note string) artifacts.ReviewNotice {
	return artifacts.ReviewNotice{
		ArtifactID:       stewardReviewArtifactID,
		Seq:              3,
		ScopeKind:        artifacts.ScopeKindProject,
		ScopeRef:         f.project.ID,
		OwnerKind:        artifacts.PrincipalKindAgent,
		OwnerRef:         f.agent.ID,
		SponsorRef:       f.steward.ID,
		ReviewerKind:     artifacts.PrincipalKindUser,
		ReviewerRef:      f.reviewer.ID,
		Note:             note,
		SubmitAuthorized: true,
	}
}

func (f *stewardReviewFixture) notifications(t *testing.T, u *store.User) []store.Notification {
	t.Helper()
	list, err := f.st.GetNotifications(context.Background(), store.SubscriberTypeUser, u.ID, false)
	require.NoError(t, err)
	return list
}

func (f *stewardReviewFixture) published() []Event {
	var out []Event
	for {
		select {
		case e := <-f.all:
			if strings.HasPrefix(e.Subject, "notification.") || strings.HasSuffix(e.Subject, ".notification") {
				out = append(out, e)
			}
		default:
			return out
		}
	}
}

func (f *stewardReviewFixture) awaitNotificationEvents(t *testing.T, want int) []Event {
	t.Helper()
	var out []Event
	require.Eventually(t, func() bool {
		out = append(out, f.published()...)
		return len(out) >= want
	}, 5*time.Second, 5*time.Millisecond)
	require.Len(t, out, want)
	return out
}

type stewardRecordingChannel struct {
	mu   sync.Mutex
	msgs []*messages.StructuredMessage
}

func (c *stewardRecordingChannel) Name() string    { return "steward-recording" }
func (c *stewardRecordingChannel) Validate() error { return nil }
func (c *stewardRecordingChannel) Deliver(_ context.Context, msg *messages.StructuredMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, msg)
	return nil
}

func (c *stewardRecordingChannel) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.msgs)
}

// TestArtifactReviewSteward_DeletedAgentNotifiesSteward verifies that when an
// owning agent is soft-deleted or hard-deleted (purged), the review notice is
// routed to the artifact's recorded delegating user (steward) via the existing
// in-app review summary notification path, with no external channel delivery,
// no agent dispatch, and nil ReviewDeliveryInfo. A live owning agent still
// receives the agent system message and the steward is not notified.
func TestArtifactReviewSteward_DeletedAgentNotifiesSteward(t *testing.T) {
	t.Run("hard-deleted agent (ErrNotFound)", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		bus := &spyBrokerBus{}
		f.srv.SetMessageBrokerProxy(NewMessageBrokerProxy(bus, f.st, f.srv.events,
			func() AgentDispatcher { return f.dispatcher }, slog.Default()))
		ch := &stewardRecordingChannel{}
		reg := &ChannelRegistry{entries: []channelEntry{{channel: ch, config: ChannelConfig{Type: "steward-recording"}}}, log: slog.Default()}
		f.srv.SetChannelRegistry(reg)

		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))

		info := f.srv.notifyArtifactReviewWithDelivery(context.Background(), nil, f.notice(stewardReviewHostile))
		assert.Nil(t, info, "ReviewDeliveryInfo must be nil for deleted owning agent")

		got := f.notifications(t, f.steward)
		require.Len(t, got, 1, "steward must receive one review summary notification")
		n := got[0]
		assert.Equal(t, store.NotificationKindArtifactReviewSummary, n.Kind)
		assert.Equal(t, store.NotificationStatusArtifactReviewSubmitted, n.Status)
		assert.Equal(t, store.SubscriberTypeUser, n.SubscriberType)
		assert.Equal(t, f.steward.ID, n.SubscriberID)
		assert.Equal(t, store.NotificationResourceArtifact, n.ResourceType)
		assert.Equal(t, stewardReviewArtifactID, n.ResourceID)
		assert.Equal(t, f.project.ID, n.ProjectID)
		assert.Equal(t, uuid.Nil.String(), n.AgentID)
		assert.Contains(t, n.Message, "Mallory[2J Reviewer")
		assert.Contains(t, n.Message, "v3")
		assert.NotContains(t, n.Message, f.reviewer.Email)
		assert.NotContains(t, n.Message, f.reviewer.ID)
		assert.NotEmpty(t, n.Excerpt)
		assert.True(t, utf8.ValidString(n.Excerpt))
		assert.LessOrEqual(t, utf8.RuneCountInString(n.Excerpt), reviewExcerptMaxRunes)
		assert.NotContains(t, n.Excerpt, "\x1b")
		assert.NotContains(t, n.Excerpt, "\u202e")
		assert.NotContains(t, n.Excerpt, "\n")

		// Only the steward is notified — never other project members, project owners, or the reviewer.
		assert.Empty(t, f.notifications(t, f.projOwner), "project owner who is not the delegating user must not be notified")
		assert.Empty(t, f.notifications(t, f.bystander), "other project member must not be notified")
		assert.Empty(t, f.notifications(t, f.reviewer), "reviewer must not be notified")

		evts := f.awaitNotificationEvents(t, 1)
		assert.Equal(t, "user."+f.steward.ID+".notification", evts[0].Subject)
		assert.Empty(t, f.published(), "only the steward's per-user notification event may be published")
		assert.Empty(t, f.dispatcher.getCalls(), "nothing dispatched to deleted agent")
		assert.Empty(t, bus.getEvents(), "nothing published to message broker bus")
		assert.Zero(t, ch.count(), "nothing sent to external notification channels")
	})

	t.Run("soft-deleted agent (DeletedAt set)", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		markAgentSoftDeleted(t, f.st, f.agent.ID)

		info := f.srv.notifyArtifactReviewWithDelivery(context.Background(), nil, f.notice(""))
		assert.Nil(t, info)

		got := f.notifications(t, f.steward)
		require.Len(t, got, 1, "steward must be notified when owning agent is soft-deleted")
		assert.Empty(t, got[0].Excerpt)
		assert.Contains(t, got[0].Message, "v3")
		assert.Contains(t, got[0].Message, "Mallory[2J Reviewer")
		assert.Empty(t, f.dispatcher.getCalls())
	})

	t.Run("live agent does not notify steward", func(t *testing.T) {
		f := newStewardReviewFixture(t)

		info := f.srv.notifyArtifactReviewWithDelivery(context.Background(), nil, f.notice("Looks good."))
		assert.Nil(t, info)

		require.Eventually(t, func() bool { return len(f.dispatcher.getCalls()) == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Empty(t, f.notifications(t, f.steward), "steward must not be notified while owning agent is alive")
		assert.Empty(t, f.published())
	})

	t.Run("transient store error on GetAgent fails closed", func(t *testing.T) {
		srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetAgent: func(_ context.Context, _ string) (*store.Agent, error) {
					return nil, errors.New("db connection reset")
				},
			}
		})
		ctx := context.Background()
		p := artifactProject(t, st, "steward-err-p")
		createTestUserWithProjectRole(t, st, tid("st-err-steward"), "st-err-steward@test.com", p.ID, store.ProjectRoleMember)
		steward, err := st.GetUser(ctx, tid("st-err-steward"))
		require.NoError(t, err)
		reviewer := createTestUser(t, st, "st-err-rev", "st-err-rev@test.com")
		agent, _ := artifactAgent(t, srv, st, p.ID, "st-err-agent", AgentRoleBaseline)

		fault.Arm()
		info := srv.notifyArtifactReviewWithDelivery(ctx, nil, artifacts.ReviewNotice{
			ArtifactID: stewardReviewArtifactID, Seq: 2,
			ScopeKind: artifacts.ScopeKindProject, ScopeRef: p.ID,
			OwnerKind: artifacts.PrincipalKindAgent, OwnerRef: agent.ID,
			SponsorRef:   steward.ID,
			ReviewerKind: artifacts.PrincipalKindUser, ReviewerRef: reviewer.ID,
			Note: "transient", SubmitAuthorized: true,
		})
		assert.Nil(t, info)

		notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, steward.ID, false)
		require.NoError(t, err)
		assert.Empty(t, notifs, "transient GetAgent error must fail closed and not notify steward")
	})
}

// TestArtifactReviewSteward_SecurityGates verifies every authorization,
// visibility, and identity boundary on steward fallback notifications.
func TestArtifactReviewSteward_SecurityGates(t *testing.T) {
	t.Run("no sponsor recorded", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		n := f.notice("ok")
		n.SponsorRef = ""
		f.srv.notifyArtifactReview(context.Background(), n)
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.notifications(t, f.projOwner))
		assert.Empty(t, f.published())
	})

	t.Run("steward is reviewer (self-review)", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		n := f.notice("self review")
		n.ReviewerKind = artifacts.PrincipalKindUser
		n.ReviewerRef = f.steward.ID
		f.srv.notifyArtifactReview(context.Background(), n)
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("not authorized at submit", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		n := f.notice("unauth")
		n.SubmitAuthorized = false
		f.srv.notifyArtifactReview(context.Background(), n)
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("non-project scope (message scope)", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		n := f.notice("msg scope")
		n.ScopeKind = artifacts.ScopeKindMessage
		// Use a real existing project ID where the steward is admitted and holds
		// role-based artifact.read so only ScopeKind != ScopeKindProject rejects it.
		n.ScopeRef = f.project.ID
		f.srv.notifyArtifactReview(context.Background(), n)
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("non-canonical artifact id", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		for _, badID := range []string{strings.ToUpper(stewardReviewArtifactID), "../" + stewardReviewArtifactID, "not-a-uuid"} {
			n := f.notice("bad id")
			n.ArtifactID = badID
			f.srv.notifyArtifactReview(context.Background(), n)
		}
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("deleted steward user", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		require.NoError(t, f.st.DeleteUser(context.Background(), f.steward.ID))
		f.srv.notifyArtifactReview(context.Background(), f.notice("deleted steward"))
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("suspended steward user", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		setUserStatus(t, f.st, f.steward.ID, "suspended")
		f.srv.notifyArtifactReview(context.Background(), f.notice("suspended steward"))
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("steward lost project access", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		ctx := context.Background()
		require.NoError(t, f.st.DeleteAgent(ctx, f.agent.ID))
		bindings, err := f.st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.steward.ID)
		require.NoError(t, err)
		require.NotEmpty(t, bindings)
		for _, b := range bindings {
			if b.ScopeType == store.RoleScopeProject && b.ScopeID == f.project.ID {
				require.NoError(t, f.st.DeleteRoleBinding(ctx, b.ID))
			}
		}
		f.srv.notifyArtifactReview(ctx, f.notice("revoked access"))
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("deleted home project", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		ctx := context.Background()
		require.NoError(t, f.st.DeleteAgent(ctx, f.agent.ID))
		require.NoError(t, f.st.DeleteProject(ctx, f.project.ID))
		f.srv.notifyArtifactReview(ctx, f.notice("deleted project"))
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("artifact moved to project steward cannot access", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		ctx := context.Background()
		require.NoError(t, f.st.DeleteAgent(ctx, f.agent.ID))
		n := f.notice("moved")
		n.ScopeRef = f.otherProj.ID
		f.srv.notifyArtifactReview(ctx, n)
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("authzService nil fails closed", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		require.NoError(t, f.st.DeleteAgent(context.Background(), f.agent.ID))
		f.srv.authzService = nil
		assert.NotPanics(t, func() {
			f.srv.notifyArtifactReview(context.Background(), f.notice("no authz"))
		})
		assert.Empty(t, f.notifications(t, f.steward))
		assert.Empty(t, f.published())
	})

	t.Run("steward holds artifact.read via non-membership system role but fails recordedDelegator", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		ctx := context.Background()
		require.NoError(t, f.st.DeleteAgent(ctx, f.agent.ID))

		// Create a user with a system role granting only artifact.read (not
		// artifact.manage) and no project membership in f.project.ID: passes
		// sponsorReadsHomeThroughRole but fails recordedDelegator admission.
		sysReader := &store.User{
			ID:          tid("st-sys-art-reader"),
			Email:       "st-sys-art-reader@test.com",
			DisplayName: "Sys Reader",
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     time.Now(),
		}
		require.NoError(t, f.st.CreateUser(ctx, sysReader))
		roleDef := &store.RoleDefinition{
			ID:          tid("role-sys-art-read"),
			Name:        "custom-sys-artifact-reader",
			Description: "System-wide artifact reader without project admission",
			ScopeType:   store.RoleScopeSystem,
			Permissions: []string{artifacts.PermissionRead},
		}
		_, err := f.st.CreateRoleDefinition(ctx, roleDef)
		require.NoError(t, err)
		_, err = f.st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               tid("rb-sys-art-read"),
			RoleDefinitionID: roleDef.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      sysReader.ID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
		})
		require.NoError(t, err)

		// Confirm guard isolation: sponsorReadsHomeThroughRole passes while recordedDelegator fails.
		canRead, err := f.srv.sponsorReadsHomeThroughRole(ctx, sysReader.ID, f.project.ID)
		require.NoError(t, err)
		require.True(t, canRead, "precondition: sponsorReadsHomeThroughRole must allow system artifact.read role")
		require.False(t, f.srv.recordedDelegator(ctx, sysReader.ID, sysReader.ID, f.project.ID),
			"precondition: recordedDelegator must reject non-member lacking artifact.manage admission")

		n := f.notice("isolated recordedDelegator")
		n.SponsorRef = sysReader.ID
		f.srv.notifyArtifactReview(ctx, n)
		assert.Empty(t, f.notifications(t, sysReader))
		assert.Empty(t, f.published())
	})

	t.Run("steward passes recordedDelegator via viewer role but fails sponsorReadsHomeThroughRole", func(t *testing.T) {
		f := newStewardReviewFixture(t)
		ctx := context.Background()
		require.NoError(t, f.st.DeleteAgent(ctx, f.agent.ID))

		// ProjectRoleViewer is a project membership role (passes recordedDelegator)
		// that does not grant artifact.read (fails sponsorReadsHomeThroughRole).
		createTestUserWithProjectRole(t, f.st, tid("st-viewer"), "st-viewer@test.com", f.project.ID, store.ProjectRoleViewer)
		viewer, err := f.st.GetUser(ctx, tid("st-viewer"))
		require.NoError(t, err)

		// Confirm guard isolation: recordedDelegator passes while sponsorReadsHomeThroughRole fails.
		require.True(t, f.srv.recordedDelegator(ctx, viewer.ID, viewer.ID, f.project.ID),
			"precondition: recordedDelegator must admit project viewer membership")
		canRead, err := f.srv.sponsorReadsHomeThroughRole(ctx, viewer.ID, f.project.ID)
		require.NoError(t, err)
		require.False(t, canRead, "precondition: project viewer lacks artifact.read")

		n := f.notice("isolated sponsorReadsHomeThroughRole")
		n.SponsorRef = viewer.ID
		f.srv.notifyArtifactReview(ctx, n)
		assert.Empty(t, f.notifications(t, viewer))
		assert.Empty(t, f.published())
	})
}

// TestArtifactReviewSteward_ReviewerCannotDetectSteward submits reviews over
// the real HTTP routes on two artifacts owned by deleted agents: one with an
// eligible steward (notified) and one without (not notified). The HTTP
// responses to the reviewer must be indistinguishable (same status, nil
// ReviewDelivery, no wake offer).
func TestArtifactReviewSteward_ReviewerCannotDetectSteward(t *testing.T) {
	srv, st := testServer(t)
	enableArtifactsForTest(t, srv)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "steward-review.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)

	ctx := context.Background()
	p := artifactProject(t, st, "steward-route-p")
	createTestUserWithProjectRole(t, st, tid("sr-steward"), "sr-steward@test.com", p.ID, store.ProjectRoleMember)
	steward, err := st.GetUser(ctx, tid("sr-steward"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, st, tid("sr-reviewer"), "sr-reviewer@test.com", p.ID, store.ProjectRoleMember)
	reviewer, err := st.GetUser(ctx, tid("sr-reviewer"))
	require.NoError(t, err)

	agentWithSteward, tokA := artifactAgent(t, srv, st, p.ID, "agent-with-steward", AgentRoleBaseline)
	agentNoSteward, tokB := artifactAgent(t, srv, st, p.ID, "agent-no-steward", AgentRoleBaseline)

	const parent = "# Doc\n\nShip in Q3.\n"
	const reviewed = "# Doc\n\n{~~Ship~>Launch~~} in Q3.\n"
	manifest := func(kind, key, body, note string) []byte {
		sum := sha256.Sum256([]byte(body))
		b, err := json.Marshal(artifacts.CreateVersionRequest{
			Kind: kind, Key: key, Entry: "doc.md", Note: note,
			Files: []artifacts.ManifestFile{{Path: "doc.md", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}},
		})
		require.NoError(t, err)
		return b
	}
	publishV1 := func(tok, key string) string {
		rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifest("", key, parent, ""), tok)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var pend artifacts.PendingVersionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
		id := pend.Artifact.ID
		require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+id+"/versions/1/files/doc.md", []byte(parent), tok).Code)
		require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+id+"/versions/1/finalize", nil, tok).Code)
		return id
	}

	artWithSteward := publishV1(tokA, "doc-a")
	artNoSteward := publishV1(tokB, "doc-b")

	// Record sponsor_ref on artWithSteward (simulating creation with delegation per #6028),
	// leave artNoSteward with NULL sponsor_ref.
	_, err = db.Exec(`UPDATE artifact SET sponsor_ref = ? WHERE id = ?`, steward.ID, artWithSteward)
	require.NoError(t, err)
	for _, id := range []string{artWithSteward, artNoSteward} {
		_, err = db.Exec(`INSERT INTO artifact_grant (id, artifact_id, subject_kind, subject_ref, permission, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			"g-"+id, id, artifacts.SubjectPrincipal, artifacts.PrincipalRef(artifacts.PrincipalKindUser, reviewer.ID), artifacts.GrantReview,
			time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"))
		require.NoError(t, err)
	}

	// Delete both owning agents before review submission.
	markAgentSoftDeleted(t, st, agentWithSteward.ID)
	require.NoError(t, st.DeleteAgent(ctx, agentNoSteward.ID))

	submitReview := func(id string) (int, artifacts.ArtifactResponse) {
		rec := userArtifactRequest(t, srv, reviewer, http.MethodPost, "/api/v1/artifacts/"+id+"/versions",
			manifest(artifacts.VersionKindReview, "", reviewed, "Looks good overall."))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var p artifacts.PendingVersionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
		base := fmt.Sprintf("/api/v1/artifacts/%s/versions/%d", id, p.Version.Seq)
		require.Equal(t, http.StatusNoContent, userArtifactRequest(t, srv, reviewer, http.MethodPut, base+"/files/doc.md", []byte(reviewed)).Code)
		fin := userArtifactRequest(t, srv, reviewer, http.MethodPost, base+"/finalize", []byte(`{"base":1}`))
		var resp artifacts.ArtifactResponse
		require.NoError(t, json.Unmarshal(fin.Body.Bytes(), &resp))
		return fin.Code, resp
	}

	codeA, respA := submitReview(artWithSteward)
	codeB, respB := submitReview(artNoSteward)

	assert.Equal(t, http.StatusOK, codeA)
	assert.Equal(t, http.StatusOK, codeB)
	assert.Nil(t, respA.ReviewDelivery, "reviewer must not learn steward exists via ReviewDelivery")
	assert.Nil(t, respB.ReviewDelivery, "reviewer must not learn steward absence via ReviewDelivery")
	assert.Empty(t, respA.Warnings)
	assert.Empty(t, respB.Warnings)

	notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, steward.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "steward must receive exactly one notice for artWithSteward")
	assert.Equal(t, artWithSteward, notifs[0].ResourceID)
	assert.Equal(t, "Looks good overall.", notifs[0].Excerpt)
	assert.Empty(t, dispatcher.getCalls(), "neither deleted agent may receive a dispatch")
}

// TestArtifactReviewSteward_DeletionRaceBetweenSubmitAndDeliver fault-injects
// the race where the owning agent is live at notifyArtifactReviewWithDelivery
// and is deleted (purged or soft-deleted) before the async
// deliverArtifactReviewNotice runs.
func TestArtifactReviewSteward_DeletionRaceBetweenSubmitAndDeliver(t *testing.T) {
	for _, tc := range []struct {
		name        string
		secondErr   error
		softDelete  bool
		wantSteward bool
	}{
		{name: "purged between submit and async deliver", secondErr: store.ErrNotFound, wantSteward: true},
		{name: "soft-deleted between submit and async deliver", softDelete: true, wantSteward: true},
		{name: "transient error on second GetAgent fails closed", secondErr: errors.New("transient store error"), wantSteward: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var getAgentCalls atomic.Int32
			srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnGetAgent: func(ctx context.Context, id string) (*store.Agent, error) {
						call := getAgentCalls.Add(1)
						if call >= 2 {
							if tc.secondErr != nil {
								return nil, tc.secondErr
							}
							if tc.softDelete {
								a, err := inner.GetAgent(ctx, id)
								if err != nil {
									return nil, err
								}
								cp := *a
								cp.DeletedAt = time.Now().UTC()
								return &cp, nil
							}
						}
						return inner.GetAgent(ctx, id)
					},
				}
			})
			dispatcher := &recordingDispatcher{}
			srv.SetDispatcher(dispatcher)
			ctx := context.Background()
			p := artifactProject(t, st, "steward-race-p")
			createTestUserWithProjectRole(t, st, tid("sr-race-steward"), "sr-race-steward@test.com", p.ID, store.ProjectRoleMember)
			steward, err := st.GetUser(ctx, tid("sr-race-steward"))
			require.NoError(t, err)
			reviewer := createTestUser(t, st, "sr-race-rev", "sr-race-rev@test.com")
			agent, _ := artifactAgent(t, srv, st, p.ID, "sr-race-agent", AgentRoleBaseline)

			fault.Arm()
			info := srv.notifyArtifactReviewWithDelivery(ctx, nil, artifacts.ReviewNotice{
				ArtifactID: stewardReviewArtifactID, Seq: 2,
				ScopeKind: artifacts.ScopeKindProject, ScopeRef: p.ID,
				OwnerKind: artifacts.PrincipalKindAgent, OwnerRef: agent.ID,
				SponsorRef:   steward.ID,
				ReviewerKind: artifacts.PrincipalKindUser, ReviewerRef: reviewer.ID,
				Note: "race note", SubmitAuthorized: true,
			})
			assert.Nil(t, info)

			// Wait for the async goroutine to invoke the second GetAgent.
			require.Eventually(t, func() bool { return getAgentCalls.Load() >= 2 }, 5*time.Second, 5*time.Millisecond)
			if tc.wantSteward {
				require.Eventually(t, func() bool {
					notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, steward.ID, false)
					return err == nil && len(notifs) == 1
				}, 5*time.Second, 10*time.Millisecond, "steward must receive fallback notice on deletion race")
			} else {
				time.Sleep(100 * time.Millisecond)
				notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, steward.ID, false)
				require.NoError(t, err)
				assert.Empty(t, notifs, "transient error must not trigger steward fallback")
			}
			assert.Empty(t, dispatcher.getCalls(), "deleted/unavailable agent must never be dispatched to")
		})
	}
}

type stewardPostWakeDispatcher struct {
	*recordingDispatcher
	onStart func(ctx context.Context, agent *store.Agent)
}

func (d *stewardPostWakeDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, cont bool) error {
	if d.onStart != nil {
		d.onStart(ctx, agent)
	}
	return d.recordingDispatcher.DispatchAgentStart(ctx, agent, task, cont)
}

// TestArtifactReviewSteward_PostWakeDeletionRace verifies that when an owning
// agent is explicitly woken and then deleted in the narrow window between wake
// completion and synchronous deliverArtifactReviewNotice, the steward receives
// the fallback notification and notifyArtifactReviewWithDelivery returns nil
// (no spurious ReviewDeliveryWakeFailed).
func TestArtifactReviewSteward_PostWakeDeletionRace(t *testing.T) {
	var woken atomic.Bool
	var postWakeDeleted atomic.Bool
	srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetAgent: func(ctx context.Context, id string) (*store.Agent, error) {
				a, err := inner.GetAgent(ctx, id)
				if err != nil {
					return nil, err
				}
				// Once the explicit wake has transitioned the agent to Running
				// and released its wake start claim, simulate the agent being
				// purged right before deliverArtifactReviewNotice runs.
				if woken.Load() && a.Phase == string(state.PhaseRunning) && a.StartClaimKind == "" {
					postWakeDeleted.Store(true)
					return nil, store.ErrNotFound
				}
				return a, nil
			},
		}
	})

	ctx := context.Background()
	p := artifactProject(t, st, "steward-postwake-p")
	broker := &store.RuntimeBroker{
		ID:     tid("st-pw-broker"),
		Name:   "Steward Post-Wake Broker",
		Slug:   "st-pw-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  p.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	createTestUserWithProjectRole(t, st, tid("st-pw-steward"), "st-pw-steward@test.com", p.ID, store.ProjectRoleMember)
	steward, err := st.GetUser(ctx, tid("st-pw-steward"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, st, tid("st-pw-caller"), "st-pw-caller@test.com", p.ID, store.ProjectRoleOwner)
	caller, err := st.GetUser(ctx, tid("st-pw-caller"))
	require.NoError(t, err)

	agent, _ := artifactAgent(t, srv, st, p.ID, "st-pw-agent", AgentRoleBaseline)
	agent.RuntimeBrokerID = broker.ID
	require.NoError(t, st.UpdateAgent(ctx, agent))
	require.NoError(t, st.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))

	recDisp := &recordingDispatcher{}
	done := make(chan struct{})
	var readyWG sync.WaitGroup
	t.Cleanup(func() { close(done); readyWG.Wait() })
	srv.SetDispatcher(&stewardPostWakeDispatcher{
		recordingDispatcher: recDisp,
		onStart: func(_ context.Context, a *store.Agent) {
			woken.Store(true)
			readyWG.Add(1)
			go func() {
				defer readyWG.Done()
				for {
					select {
					case <-done:
						return
					case <-time.After(10 * time.Millisecond):
					}
					cur, gerr := st.GetAgent(context.Background(), a.ID)
					if gerr == nil && cur.Phase == string(state.PhaseStarting) {
						_ = st.UpdateAgentStatus(context.Background(), a.ID, store.AgentStatusUpdate{
							Phase:    string(state.PhaseRunning),
							Activity: "idle",
						})
						return
					}
				}
			}()
		},
	})

	fault.Arm()
	callerCtx := contextWithIdentity(ctx, NewAuthenticatedUser(caller.ID, caller.Email, caller.DisplayName, caller.Role, "web"))
	info := srv.notifyArtifactReviewWithDelivery(callerCtx, nil, artifacts.ReviewNotice{
		ArtifactID:       stewardReviewArtifactID,
		Seq:              4,
		ScopeKind:        artifacts.ScopeKindProject,
		ScopeRef:         p.ID,
		OwnerKind:        artifacts.PrincipalKindAgent,
		OwnerRef:         agent.ID,
		SponsorRef:       steward.ID,
		ReviewerKind:     artifacts.PrincipalKindUser,
		ReviewerRef:      caller.ID,
		Note:             "post-wake race note",
		SubmitAuthorized: true,
		Wake:             true,
	})

	assert.True(t, postWakeDeleted.Load(), "precondition: post-wake GetAgent fault must have fired")
	assert.Nil(t, info, "post-wake deletion routed to steward must not return ReviewDeliveryWakeFailed")

	notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, steward.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "steward must receive fallback notification on post-wake deletion race")
	assert.Equal(t, stewardReviewArtifactID, notifs[0].ResourceID)
	assert.Equal(t, "post-wake race note", notifs[0].Excerpt)
	assert.Empty(t, recDisp.getCalls(), "deleted agent must not receive a message dispatch")
}

type stewardFailingWakeDispatcher struct {
	*recordingDispatcher
	onStart func(ctx context.Context, agent *store.Agent) error
}

func (d *stewardFailingWakeDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, cont bool) error {
	if d.onStart != nil {
		return d.onStart(ctx, agent)
	}
	return d.recordingDispatcher.DispatchAgentStart(ctx, agent, task, cont)
}

// TestArtifactReviewSteward_WakeFailureWithCanceledRequestContext verifies that
// when an explicit wake fails because the owning agent was deleted and the
// caller's HTTP request context is canceled at that moment, the steward still
// receives the fallback review notification via a detached context.
func TestArtifactReviewSteward_WakeFailureWithCanceledRequestContext(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	p := artifactProject(t, st, "steward-wakefail-ctx-p")
	broker := &store.RuntimeBroker{
		ID:     tid("st-wfc-broker"),
		Name:   "Steward Wake-Fail Broker",
		Slug:   "st-wfc-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  p.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	createTestUserWithProjectRole(t, st, tid("st-wfc-steward"), "st-wfc-steward@test.com", p.ID, store.ProjectRoleMember)
	steward, err := st.GetUser(ctx, tid("st-wfc-steward"))
	require.NoError(t, err)
	createTestUserWithProjectRole(t, st, tid("st-wfc-caller"), "st-wfc-caller@test.com", p.ID, store.ProjectRoleOwner)
	caller, err := st.GetUser(ctx, tid("st-wfc-caller"))
	require.NoError(t, err)

	agent, _ := artifactAgent(t, srv, st, p.ID, "st-wfc-agent", AgentRoleBaseline)
	agent.RuntimeBrokerID = broker.ID
	require.NoError(t, st.UpdateAgent(ctx, agent))
	require.NoError(t, st.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))

	reqCtx, cancelReq := context.WithCancel(contextWithIdentity(ctx, NewAuthenticatedUser(caller.ID, caller.Email, caller.DisplayName, caller.Role, "web")))
	defer cancelReq()

	var wakeDispatched atomic.Bool
	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(&stewardFailingWakeDispatcher{
		recordingDispatcher: recDisp,
		onStart: func(_ context.Context, a *store.Agent) error {
			wakeDispatched.Store(true)
			if derr := st.DeleteAgent(context.Background(), a.ID); derr != nil {
				return fmt.Errorf("delete agent: %w", derr)
			}
			// Simulate client disconnect right as the explicit wake fails.
			cancelReq()
			return errors.New("agent deleted during wake")
		},
	})

	info := srv.notifyArtifactReviewWithDelivery(reqCtx, nil, artifacts.ReviewNotice{
		ArtifactID:       stewardReviewArtifactID,
		Seq:              5,
		ScopeKind:        artifacts.ScopeKindProject,
		ScopeRef:         p.ID,
		OwnerKind:        artifacts.PrincipalKindAgent,
		OwnerRef:         agent.ID,
		SponsorRef:       steward.ID,
		ReviewerKind:     artifacts.PrincipalKindUser,
		ReviewerRef:      caller.ID,
		Note:             "wake-failure canceled ctx note",
		SubmitAuthorized: true,
		Wake:             true,
	})

	require.True(t, wakeDispatched.Load(), "precondition: explicit wake dispatch must have run")
	require.ErrorIs(t, reqCtx.Err(), context.Canceled, "precondition: request context must be canceled")
	require.NotNil(t, info)
	assert.Equal(t, artifacts.ReviewDeliveryWakeFailed, info.Status)

	notifs, err := st.GetNotifications(ctx, store.SubscriberTypeUser, steward.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "steward must still receive fallback notification when request context is canceled on wake failure")
	assert.Equal(t, stewardReviewArtifactID, notifs[0].ResourceID)
	assert.Equal(t, "wake-failure canceled ctx note", notifs[0].Excerpt)
	assert.Contains(t, notifs[0].Message, "of an artifact you steward")
	assert.Empty(t, recDisp.getCalls(), "deleted agent must not receive a message dispatch")
}
