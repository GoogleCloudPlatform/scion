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

package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// recallDeps enables voice mode and recall independently so a test can turn
// either off.
type recallDeps struct {
	callerAwareDelegateDeps
	voiceOn  bool
	recallOn bool
}

func (d *recallDeps) ExperimentEnabled(name string) bool {
	if strings.HasSuffix(name, "voice_recall") {
		return d.recallOn
	}
	return d.voiceOn
}

type recallEnv struct {
	t        *testing.T
	st       store.Store
	h        *Handlers
	deps     *recallDeps
	alice    principal.Identity
	aliceID  string
	del      *store.PersonalDelegate
	projA    *store.Project
	designer *store.Agent
	denied   map[string]bool
}

func newRecallEnv(t *testing.T) *recallEnv {
	t.Helper()
	st := newTestDelegateStore(t)
	aliceID := uuid.NewString()
	_, projA, designer := seedUserProjectAgent(t, st, aliceID, "alpha", "designer")
	env := &recallEnv{t: t, st: st, aliceID: aliceID, projA: projA, designer: designer, denied: map[string]bool{}}
	env.alice = newTestUser(aliceID, "member")
	env.deps = &recallDeps{
		callerAwareDelegateDeps: callerAwareDelegateDeps{
			testDelegateDeps: testDelegateDeps{
				st: st, allowSend: true,
				authzFn: func(_ context.Context, _ principal.Identity, target *store.Agent) (bool, string) {
					return !env.denied[target.ID], "authz"
				},
			},
			caller: env.alice,
		},
		voiceOn: true, recallOn: true,
	}
	env.h = NewHandlers(env.deps)
	del, err := st.GetOrCreatePersonalDelegate(context.Background(), aliceID)
	require.NoError(t, err)
	env.del = del
	return env
}

func (e *recallEnv) agentIn(projSlug, slug string) (*store.Project, *store.Agent) {
	e.t.Helper()
	ctx := context.Background()
	p := &store.Project{ID: uuid.NewString(), Name: projSlug, Slug: projSlug}
	require.NoError(e.t, e.st.CreateProject(ctx, p))
	ag := &store.Agent{ID: uuid.NewString(), Slug: slug, Name: slug, ProjectID: p.ID, MessageMode: store.MessageModeDirect}
	require.NoError(e.t, e.st.CreateAgent(ctx, ag))
	return p, ag
}

// dispatch seeds an accepted outbound send to agent and returns its message id.
func (e *recallEnv) dispatch(conv string, agent *store.Agent, at time.Time) string {
	e.t.Helper()
	id := uuid.NewString()
	d := at
	require.NoError(e.t, e.st.CreateMessage(context.Background(), &store.Message{
		ID: id, ProjectID: agent.ProjectID, ConversationID: conv,
		Sender: PrincipalKind + ":" + e.del.ID, SenderID: e.del.ID,
		Recipient: "agent:" + agent.Slug, RecipientID: agent.ID,
		Msg: "OUTBOUND-BODY-NOT-FOR-REPLY-FACTS", Type: messages.TypeInstruction, AgentID: agent.ID,
		DispatchState: store.MessageDispatchDispatched, DispatchedAt: &d, CreatedAt: at,
	}))
	return id
}

type replySeed struct {
	conv, body, replyTo string
	agent               *store.Agent
	at                  time.Time
	msgProject          string // override message project (isolation tests)
	del                 *store.PersonalDelegate
	owner               string
}

func (e *recallEnv) reply(s replySeed) *store.DelegatePendingReply {
	e.t.Helper()
	ctx := context.Background()
	del, owner := s.del, s.owner
	if del == nil {
		del, owner = e.del, e.aliceID
	}
	proj := s.agent.ProjectID
	if s.msgProject != "" {
		proj = s.msgProject
	}
	msgID := uuid.NewString()
	require.NoError(e.t, e.st.CreateMessage(ctx, &store.Message{
		ID: msgID, ProjectID: proj, ConversationID: s.conv,
		Sender: "agent:" + s.agent.Slug, SenderID: s.agent.ID,
		Recipient: PrincipalKind + ":" + del.ID, RecipientID: del.ID,
		Msg: s.body, Type: messages.TypeInstruction, AgentID: s.agent.ID,
		DispatchState: store.MessageDispatchDispatched, ReplyToMessageID: s.replyTo, CreatedAt: s.at,
	}))
	rep := &store.DelegatePendingReply{
		DelegateID: del.ID, OwnerUserID: owner, ConversationID: s.conv, MessageID: msgID,
		SenderAgentID: s.agent.ID, SenderAgentSlug: s.agent.Slug, ProjectID: s.agent.ProjectID, CreatedAt: s.at,
	}
	require.NoError(e.t, e.st.EnqueueDelegateReply(ctx, rep, 200))
	return rep
}

func (e *recallEnv) read(reqs ...recall.FactRequest) (recall.Facts, error) {
	return e.h.ReadRecall(context.Background(), e.alice, recall.Query{Requests: reqs})
}

func replies(hint string) recall.FactRequest {
	return recall.FactRequest{Kind: recall.KindReplies, TargetHint: hint, Limit: recall.DefaultFactLimit}
}

func TestReadRecall_AllStatesWithHeardMentionsAndVerifiedLink(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	conv := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	parent := e.dispatch(conv, e.designer, now.Add(-3*time.Hour))
	completed := e.reply(replySeed{conv: conv, agent: e.designer, body: "I expect it by three", replyTo: parent, at: now.Add(-150 * time.Minute)})
	dismissed := e.reply(replySeed{conv: conv, agent: e.designer, body: "ping, still on it", at: now.Add(-120 * time.Minute)})
	e.reply(replySeed{conv: conv, agent: e.designer, body: "Now by four, sorry", at: now.Add(-60 * time.Minute)})
	require.NoError(t, e.st.AckDelegateReply(ctx, completed.ID, now, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, e.st.AckDelegateReply(ctx, dismissed.ID, now, store.DelegateReplyAckReasonDismissed))

	got, err := e.read(recall.FactRequest{Kind: recall.KindReplies, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 3)

	// Newest first, with heard state mapped from the durable row.
	assert.Equal(t, "Now by four, sorry", got.Facts[0].QuotedText)
	assert.Equal(t, recall.HeardUnheard, got.Facts[0].Heard)
	assert.Equal(t, recall.HeardDismissed, got.Facts[1].Heard)
	assert.Equal(t, recall.HeardPlayed, got.Facts[2].Heard)
	assert.Equal(t, []string{"by four"}, got.Facts[0].Mentions)
	assert.Equal(t, []string{"by three"}, got.Facts[2].Mentions)

	// Only the reply with an authorized, accepted parent is linked.
	assert.True(t, got.Facts[2].Verified)
	assert.False(t, got.Facts[0].Verified)

	for i, f := range got.Facts {
		assert.Equal(t, "designer", f.Speaker)
		assert.Equal(t, "alpha", f.Project)
		assert.Equal(t, e.designer.ID, f.AgentID)
		assert.NotEmpty(t, f.MessageID)
		assert.Equal(t, "f"+string(rune('1'+i)), f.Ref[:1]+string(rune('1'+i)))
		assert.NotContains(t, f.QuotedText, "OUTBOUND-BODY", "reply facts never carry outbound bodies")
	}
	assert.Contains(t, got.KnownNames, "designer")
	assert.WithinDuration(t, time.Now(), got.AsOf, 5*time.Second)
}

func TestReadRecall_ExpiredUnheardAndWindow(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	// Past the pending TTL but not yet swept: still reported, as expired unheard.
	e.reply(replySeed{conv: conv, agent: e.designer, body: "older update", at: now.Add(-store.DefaultDelegatePendingReplyTTL - time.Hour)})
	got, err := e.read(replies("designer"))
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)
	assert.Equal(t, recall.HeardExpiredUnheard, got.Facts[0].Heard)

	// Nothing at all: empty, with the retention-window note.
	_, quiet := e.agentIn("quiet-proj", "quiet")
	_ = quiet
	got, err = e.read(replies("quiet"))
	require.NoError(t, err)
	assert.Equal(t, recall.StatusEmpty, got.Status)
	assert.Empty(t, got.Facts)
	assert.Contains(t, got.Notes, recall.WindowLimitedNote)
}

func TestReadRecall_ReadsNeverWrite(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	rep := e.reply(replySeed{conv: conv, agent: e.designer, body: "by three", at: now.Add(-time.Hour)})
	before, err := e.st.GetDelegatePendingReply(ctx, rep.ID)
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		got, err := e.read(replies("designer"))
		require.NoError(t, err)
		require.Len(t, got.Facts, 1)
	}
	after, err := e.st.GetDelegatePendingReply(ctx, rep.ID)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a read must not present, ack, or otherwise touch the row")
	assert.Equal(t, int32(0), e.deps.dispatchCount.Load(), "a read must never dispatch")
	assert.Equal(t, int32(0), e.deps.auditCount.Load(), "a read writes no audit/state")
	pending, err := e.st.ListDelegatePendingReplies(ctx, e.del.ID, 10)
	require.NoError(t, err)
	assert.Len(t, pending, 1, "reply must still be pending")
}

func TestReadRecall_UnauthorizedDeletedForeignAndUnknownAreIndistinguishableFromEmpty(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	e.reply(replySeed{conv: conv, agent: e.designer, body: "secret by three", at: now.Add(-time.Hour)})

	// Deleted agent in the same project.
	deleted := &store.Agent{ID: uuid.NewString(), Slug: "ghost", Name: "ghost", ProjectID: e.projA.ID, MessageMode: store.MessageModeDirect}
	require.NoError(t, e.st.CreateAgent(ctx, deleted))
	e.reply(replySeed{conv: conv, agent: deleted, body: "ghost by five", at: now.Add(-50 * time.Minute)})
	require.NoError(t, e.st.DeleteAgent(ctx, deleted.ID))

	// Cross-user agent that this caller is not authorized for.
	_, foreign := e.agentIn("beta", "foreigner")
	e.denied[foreign.ID] = true
	e.reply(replySeed{conv: conv, agent: foreign, body: "foreign by six", at: now.Add(-40 * time.Minute)})

	// Revoke access to the designer after the fact.
	e.denied[e.designer.ID] = true

	baseline, err := e.read(replies("no-such-agent"))
	require.NoError(t, err)
	for _, hint := range []string{"designer", "ghost", "foreigner", "no-such-agent"} {
		got, err := e.read(replies(hint))
		require.NoError(t, err, hint)
		assert.Equal(t, recall.StatusEmpty, got.Status, hint)
		assert.Empty(t, got.Facts, hint)
		assert.Empty(t, got.Candidates, hint)
		assert.Equal(t, baseline.Notes, got.Notes, "%s must look like no records", hint)
		assert.NotContains(t, got.KnownNames, "foreigner", "unauthorized names must not be enumerated")
	}

	// Un-hinted read must not label revoked or deleted agents either.
	got, err := e.read(recall.FactRequest{Kind: recall.KindReplies, Limit: 3})
	require.NoError(t, err)
	assert.Empty(t, got.Facts)
	for _, c := range got.Candidates {
		assert.NotContains(t, []string{"designer", "ghost", "foreigner"}, c.Agent)
	}
}

func TestReadRecall_AmbiguousAndNeedsTargetReturnLabelsOnly(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	_, designerBeta := e.agentIn("beta", "designer")
	e.reply(replySeed{conv: conv, agent: e.designer, body: "alpha by three", at: now.Add(-2 * time.Hour)})
	e.reply(replySeed{conv: uuid.NewString(), agent: designerBeta, body: "beta by five", at: now.Add(-time.Hour)})

	got, err := e.read(replies("designer"))
	require.NoError(t, err)
	assert.Equal(t, recall.StatusAmbiguous, got.Status)
	assert.Empty(t, got.Facts, "ambiguity returns no content")
	assert.ElementsMatch(t, []recall.Candidate{{Agent: "designer", Project: "alpha"}, {Agent: "designer", Project: "beta"}}, got.Candidates)

	// A project hint disambiguates.
	got, err = e.read(recall.FactRequest{Kind: recall.KindReplies, TargetHint: "designer", ProjectHint: "beta", Limit: 3})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 1)
	assert.Equal(t, "beta by five", got.Facts[0].QuotedText)
	assert.Equal(t, "beta", got.Facts[0].Project)

	// No hint: needs_target with labels from recent history, never content.
	got, err = e.read(recall.FactRequest{Kind: recall.KindReplies, Limit: 3})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusNeedsTarget, got.Status)
	assert.Empty(t, got.Facts)
	assert.Len(t, got.Candidates, 2)
	assert.Equal(t, recall.Candidate{Agent: "designer", Project: "beta"}, got.Candidates[0], "most recent first")
}

func TestReadRecall_RowIsolation(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	otherProj, _ := e.agentIn("other", "x")

	e.reply(replySeed{conv: conv, agent: e.designer, body: "good one by three", at: now.Add(-time.Hour)})
	// Message belongs to another project than the sender agent.
	e.reply(replySeed{conv: conv, agent: e.designer, body: "cross project leak", at: now.Add(-50 * time.Minute), msgProject: otherProj.ID})

	// Another user's delegate row for the same agent.
	bobID := uuid.NewString()
	_, _, _ = seedUserProjectAgent(t, e.st, bobID, "bobproj", "bobagent")
	bobDel, err := e.st.GetOrCreatePersonalDelegate(context.Background(), bobID)
	require.NoError(t, err)
	e.reply(replySeed{conv: uuid.NewString(), agent: e.designer, body: "bob private reply", at: now.Add(-40 * time.Minute), del: bobDel, owner: bobID})

	// Row whose owner does not match its delegate.
	e.reply(replySeed{conv: conv, agent: e.designer, body: "wrong owner", at: now.Add(-30 * time.Minute), owner: uuid.NewString(), del: e.del})

	got, err := e.read(replies("designer"))
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)
	assert.Equal(t, "good one by three", got.Facts[0].QuotedText)
}

func TestReadRecall_BoundsAndSanitizes(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	long := strings.Repeat("é", 2000)
	e.reply(replySeed{conv: conv, agent: e.designer, body: "bad\x00control\u202echars " + long, at: now.Add(-10 * time.Minute)})
	for i := 0; i < 8; i++ {
		e.reply(replySeed{conv: conv, agent: e.designer, body: strings.Repeat("filler ", 100), at: now.Add(-time.Duration(20+i) * time.Minute)})
	}
	got, err := e.read(recall.FactRequest{Kind: recall.KindReplies, TargetHint: "designer", Limit: 5})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(got.Facts), 5)
	assert.True(t, got.Facts[0].Truncated)
	assert.LessOrEqual(t, len(got.Facts[0].QuotedText), recall.MaxQuotedTextBytes)
	assert.NotContains(t, got.Facts[0].QuotedText, "\x00")
	raw, err := json.Marshal(got.ModelPayload())
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), recall.MaxFactsBytes)
}

func TestReadRecall_GatesAndInputValidation(t *testing.T) {
	e := newRecallEnv(t)
	req := replies("designer")

	e.deps.recallOn = false
	_, err := e.read(req)
	assert.ErrorIs(t, err, ErrExperimentDisabled)
	e.deps.recallOn = true

	e.deps.voiceOn = false
	_, err = e.read(req)
	assert.ErrorIs(t, err, ErrExperimentDisabled)
	e.deps.voiceOn = true

	_, err = e.h.ReadRecall(context.Background(), nil, recall.Query{Requests: []recall.FactRequest{req}})
	assert.ErrorIs(t, err, ErrUnauthorized)

	_, err = e.read()
	assert.ErrorIs(t, err, ErrInvalidSendInput)
	_, err = e.read(req, req, req, req)
	assert.ErrorIs(t, err, ErrInvalidSendInput)
	_, err = e.read(recall.FactRequest{Kind: "unknown_kind", Limit: 3})
	assert.ErrorIs(t, err, ErrInvalidSendInput)
	_, err = e.read(recall.FactRequest{Kind: recall.KindReplies, TargetHint: "a;b", Limit: 3})
	assert.ErrorIs(t, err, ErrInvalidSendInput)

	// Suspended owner fails closed.
	u, gerr := e.st.GetUser(context.Background(), e.aliceID)
	require.NoError(t, gerr)
	u.Status = store.UserStatusSuspended
	require.NoError(t, e.st.UpdateUser(context.Background(), u))
	_, err = e.read(req)
	assert.ErrorIs(t, err, ErrForbidden)
}

// TestReadRecall_AuthorizationMatchesInteractions pins the recall read path and
// the HTTP interactions path to the same authorization outcome for allowed,
// revoked, deleted and foreign agents.
func TestReadRecall_AuthorizationMatchesInteractions(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()

	_, revoked := e.agentIn("p-revoked", "revoked")
	_, foreign := e.agentIn("p-foreign", "foreign")
	deleted := &store.Agent{ID: uuid.NewString(), Slug: "deleted", Name: "deleted", ProjectID: e.projA.ID, MessageMode: store.MessageModeDirect}
	require.NoError(t, e.st.CreateAgent(ctx, deleted))

	agents := map[string]*store.Agent{"designer": e.designer, "revoked": revoked, "foreign": foreign, "deleted": deleted}
	for slug, a := range agents {
		rep := e.reply(replySeed{conv: conv, agent: a, body: "body from " + slug, at: now.Add(-time.Hour)})
		require.NoError(t, e.st.AckDelegateReply(ctx, rep.ID, now, store.DelegateReplyAckReasonCompleted))
	}
	require.NoError(t, e.st.DeleteAgent(ctx, deleted.ID))
	e.denied[revoked.ID] = true
	e.denied[foreign.ID] = true

	rec := httptest.NewRecorder()
	e.h.HandleListInteractions(rec, httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var inter ListInteractionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &inter))
	httpVisible := map[string]bool{}
	for _, r := range inter.CompletedReplies {
		httpVisible[r.SenderAgentSlug] = true
	}

	for slug := range agents {
		got, err := e.read(replies(slug))
		require.NoError(t, err)
		recallVisible := len(got.Facts) > 0
		assert.Equal(t, httpVisible[slug], recallVisible, "agent %q: interactions=%v recall=%v", slug, httpVisible[slug], recallVisible)
	}
	assert.True(t, httpVisible["designer"])
	assert.False(t, httpVisible["revoked"] || httpVisible["foreign"] || httpVisible["deleted"])
}

// failingRecallStore fails the recall reads on demand.
type failingRecallStore struct {
	store.Store
	failList, failGetMessage bool
}

func (f *failingRecallStore) ListDelegateRepliesForRecall(ctx context.Context, d, s string, since time.Time, n int) ([]store.DelegatePendingReply, error) {
	if f.failList {
		return nil, assert.AnError
	}
	return f.Store.ListDelegateRepliesForRecall(ctx, d, s, since, n)
}

func (f *failingRecallStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	if f.failGetMessage {
		return nil, assert.AnError
	}
	return f.Store.GetMessage(ctx, id)
}

func TestReadRecall_StoreFailureIsAnErrorNotAnEmptyResult(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	e.reply(replySeed{conv: uuid.NewString(), agent: e.designer, body: "ready by three", at: now.Add(-time.Hour)})

	// Permitted case first: the same query returns the fact.
	got, err := e.read(replies("designer"))
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)

	fs := &failingRecallStore{Store: e.st}
	e.deps.st = fs

	fs.failList = true
	_, err = e.read(replies("designer"))
	require.Error(t, err, "list failure must not read as verified empty")
	_, err = e.read(recall.FactRequest{Kind: recall.KindReplies, Limit: 3})
	require.Error(t, err, "candidate list failure must not read as an empty needs_target")

	fs.failList, fs.failGetMessage = false, true
	_, err = e.read(replies("designer"))
	require.Error(t, err, "message read failure must not read as verified empty")

	fs.failGetMessage = false
	got, err = e.read(replies("designer"))
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)
}

func TestReadRecall_RowWithoutProjectOrConversationEvidenceIsHidden(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	e.reply(replySeed{conv: conv, agent: e.designer, body: "good one", at: now.Add(-time.Hour)})
	got, err := e.read(replies("designer"))
	require.NoError(t, err)
	require.Len(t, got.Facts, 1)

	// Message rows lacking evidence: empty project, empty conversation.
	for name, mutate := range map[string]func(*store.Message){
		"empty project":      func(m *store.Message) { m.ProjectID = "" },
		"empty conversation": func(m *store.Message) { m.ConversationID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			rep := e.reply(replySeed{conv: conv, agent: e.designer, body: "hidden " + name, at: now.Add(-30 * time.Minute)})
			// reply() persists a complete message; rewrite it through a store
			// wrapper that returns the degraded row.
			e.deps.st = &mutatingMessageStore{Store: e.st, id: rep.MessageID, mutate: mutate}
			defer func() { e.deps.st = e.st }()
			got, err := e.read(replies("designer"))
			require.NoError(t, err)
			for _, f := range got.Facts {
				assert.NotContains(t, f.QuotedText, "hidden "+name)
			}
		})
	}
}

type mutatingMessageStore struct {
	store.Store
	id     string
	mutate func(*store.Message)
}

func (m *mutatingMessageStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	msg, err := m.Store.GetMessage(ctx, id)
	if err == nil && id == m.id {
		c := *msg
		m.mutate(&c)
		return &c, nil
	}
	return msg, err
}

// The search window is seven days: a reply older than that is not returned and
// the empty result carries the window note.
func TestReadRecall_ReplyOlderThanWindowIsNotReturned(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	conv := uuid.NewString()
	e.reply(replySeed{conv: conv, agent: e.designer, body: "recent by three", at: now.Add(-6 * 24 * time.Hour)})
	got, err := e.read(replies("designer"))
	require.NoError(t, err)
	require.Len(t, got.Facts, 1, "control: a reply inside the window is returned")

	_, oldAgent := e.agentIn("archive", "oldtimer")
	e.reply(replySeed{conv: uuid.NewString(), agent: oldAgent, body: "old by three", at: now.Add(-8 * 24 * time.Hour)})
	got, err = e.read(replies("oldtimer"))
	require.NoError(t, err)
	assert.Empty(t, got.Facts)
	assert.Equal(t, recall.StatusEmpty, got.Status)
	assert.Contains(t, got.Notes, recall.WindowLimitedNote)
}

// A substring-only hint is never authoritative for sending, so recall must not
// read content for it either: it returns the candidate label for clarification.
func TestReadRecall_SubstringOnlyHintAsksForClarification(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	e.reply(replySeed{conv: uuid.NewString(), agent: e.designer, body: "by three", at: now.Add(-time.Hour)})

	got, err := e.read(replies("desig"))
	require.NoError(t, err)
	assert.Equal(t, recall.StatusAmbiguous, got.Status)
	assert.Empty(t, got.Facts)
	assert.Equal(t, []recall.Candidate{{Agent: "designer", Project: "alpha"}}, got.Candidates)
}

func TestReadRecall_Projects_ZeroAgentCountedExcludedBoundedAndVerifiedZero(t *testing.T) {
	e := newRecallEnv(t)
	ctx := context.Background()

	// e.projA already has 1 agent (designer). Add 2 more projects with agents
	// and 2 projects with ZERO agents (total 5 authorized projects), plus 2
	// unauthorized projects and 1 template project.
	projB, _ := e.agentIn("beta", "worker-b")
	projC, _ := e.agentIn("gamma", "worker-c")
	empty1 := &store.Project{ID: uuid.NewString(), Name: "Empty One", Slug: "empty-one"}
	require.NoError(t, e.st.CreateProject(ctx, empty1))
	empty2 := &store.Project{ID: uuid.NewString(), Name: "Empty Two", Slug: "empty-two"}
	require.NoError(t, e.st.CreateProject(ctx, empty2))
	unauth1 := &store.Project{ID: uuid.NewString(), Name: "Secret One", Slug: "secret-one"}
	require.NoError(t, e.st.CreateProject(ctx, unauth1))
	unauth2 := &store.Project{ID: uuid.NewString(), Name: "Secret Two", Slug: "secret-two"}
	require.NoError(t, e.st.CreateProject(ctx, unauth2))
	tmpl := &store.Project{
		ID:     uuid.NewString(),
		Name:   "Template Proj",
		Slug:   "template-proj",
		Labels: map[string]string{store.LabelTemplate: "true"},
	}
	require.NoError(t, e.st.CreateProject(ctx, tmpl))

	authorizedIDs := []string{e.projA.ID, projB.ID, projC.ID, empty1.ID, empty2.ID, tmpl.ID}
	e.deps.projectScopeFn = func(_ context.Context, _ principal.Identity) (ProjectListScope, error) {
		return ProjectListScope{AuthorizedIDs: authorizedIDs}, nil
	}

	got, err := e.read(recall.FactRequest{Kind: recall.KindProjects, Limit: recall.MaxProjectNames})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusOK, got.Status)
	require.NotNil(t, got.Projects)
	assert.Equal(t, 5, got.Projects.TotalCount, "must count all 5 non-template authorized projects including 2 zero-agent projects")
	assert.Len(t, got.Projects.Names, 5)
	assert.False(t, got.Projects.Truncated)
	assert.Contains(t, got.Projects.Names, "Empty One")
	assert.Contains(t, got.Projects.Names, "Empty Two")
	assert.NotContains(t, got.Projects.Names, "Secret One")
	assert.NotContains(t, got.Projects.Names, "Secret Two")
	assert.NotContains(t, got.Projects.Names, "Template Proj")
	assert.Empty(t, got.Facts, "project summary must not include agent reply facts")
	assert.Zero(t, e.deps.dispatchCount.Load(), "project summary read must never dispatch")

	// Bounded name cap: TotalCount stays 5 while Names is capped at 2 and Truncated is true.
	capped, err := e.read(recall.FactRequest{Kind: recall.KindProjects, Limit: 2})
	require.NoError(t, err)
	require.NotNil(t, capped.Projects)
	assert.Equal(t, 5, capped.Projects.TotalCount)
	assert.Len(t, capped.Projects.Names, 2)
	assert.True(t, capped.Projects.Truncated)

	// Verified zero for a user with no personal delegate row and None scope.
	noDelUserID := uuid.NewString()
	require.NoError(t, e.st.CreateUser(ctx, &store.User{
		ID: noDelUserID, Email: "nodel@example.com", DisplayName: "No Del",
		Status: store.UserStatusActive, Role: "member",
	}))
	e.deps.projectScopeFn = func(_ context.Context, _ principal.Identity) (ProjectListScope, error) {
		return ProjectListScope{None: true}, nil
	}
	zeroGot, err := e.h.ReadRecall(ctx, newTestUser(noDelUserID, "member"), recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindProjects, Limit: recall.MaxProjectNames}},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusOK, zeroGot.Status)
	require.NotNil(t, zeroGot.Projects)
	assert.Equal(t, 0, zeroGot.Projects.TotalCount)
	assert.Empty(t, zeroGot.Projects.Names)
	assert.False(t, zeroGot.Projects.Truncated)

	// Scope resolution failure fails closed with error (never verified zero).
	e.deps.projectScopeFn = func(_ context.Context, _ principal.Identity) (ProjectListScope, error) {
		return ProjectListScope{}, errors.New("authz store error")
	}
	_, err = e.read(recall.FactRequest{Kind: recall.KindProjects, Limit: recall.MaxProjectNames})
	require.Error(t, err)

	// Experiment off fails closed.
	e.deps.recallOn = false
	_, err = e.read(recall.FactRequest{Kind: recall.KindProjects, Limit: recall.MaxProjectNames})
	require.ErrorIs(t, err, ErrExperimentDisabled)
}

func TestReadRecall_PopulatesTargetFingerprint(t *testing.T) {
	e := newRecallEnv(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	e.reply(replySeed{
		conv:  uuid.NewString(),
		agent: e.designer,
		body:  "I expect it by three.",
		at:    now.Add(-5 * time.Minute),
	})

	got, err := e.read(recall.FactRequest{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3})
	require.NoError(t, err)
	require.Equal(t, recall.StatusOK, got.Status)
	require.Len(t, got.Facts, 1)

	wantFP := TargetFingerprint(AuthorizedAgent{
		Agent:       e.designer,
		ProjectSlug: e.projA.Slug,
		ProjectName: e.projA.Name,
	})
	assert.Equal(t, wantFP, got.Facts[0].TargetFingerprint)
	assert.Equal(t, e.designer.ID, got.Facts[0].AgentID)

	// Verify TargetFingerprint never reaches the model payload.
	raw, err := json.Marshal(got.ModelPayload())
	require.NoError(t, err)
	assert.NotContains(t, string(raw), wantFP)
}
