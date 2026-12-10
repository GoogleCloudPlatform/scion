// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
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
	"database/sql"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// setupMentionDotTest is setupSendTest with the webchat store sharing the
// ent store's database, as in production: the unread-mention query joins
// webchat_mention against the messages table.
func setupMentionDotTest(t *testing.T) (*Server, store.Store, WebChatStore, *store.Project, *sql.DB) {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()
	proj := &store.Project{ID: tid("mention-dot"), Name: "mention-dot", Slug: "mention-dot",
		Created: time.Now(), Updated: time.Now()}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	// The dev user is a member: chat tracks unread only in member projects.
	bindProjectMember(t, s, proj.ID, DevUserID)
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok || dbProvider.DB() == nil {
		t.Fatal("store does not expose DB()")
	}
	db := dbProvider.DB()
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init webchat store: %v", err)
	}
	srv.SetWebChatStore(wcs)
	return srv, s, wcs, proj, db
}

// mentionDotFixture seeds topics and messages for the thread list tests.
type mentionDotFixture struct {
	t    *testing.T
	s    store.Store
	wcs  WebChatStore
	proj *store.Project
	at   time.Time
}

func (f *mentionDotFixture) topic(name string) string {
	f.t.Helper()
	id := tid("md-" + name)
	if err := f.wcs.CreateTopic(context.Background(), WebChatTopic{ID: id, ProjectID: f.proj.ID,
		Name: name, CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		f.t.Fatalf("CreateTopic %s: %v", name, err)
	}
	return id
}

// message posts a message from another user into topicID, advances the
// topic watermark, and records it as mentioning each of mentioned.
func (f *mentionDotFixture) message(topicID, name string, mentioned ...string) string {
	f.t.Helper()
	f.at = f.at.Add(time.Second)
	return f.messageAt(topicID, tid("md-msg-"+name), f.at, mentioned...)
}

// messageAt is message with an explicit ID and creation time.
func (f *mentionDotFixture) messageAt(topicID, id string, at time.Time, mentioned ...string) string {
	f.t.Helper()
	ctx := context.Background()
	msg := &store.Message{ID: id, ProjectID: f.proj.ID, Sender: "user:other@test.com",
		SenderID: tid("md-other-user"), Recipient: "thread:" + topicID, RecipientID: topicID,
		Msg: id, Type: messages.TypeChat, Channel: "web", ConversationID: testEnsureConvForKey(f.t, f.s, f.proj.ID, topicID), CreatedAt: at}
	if err := f.s.CreateMessage(ctx, msg); err != nil {
		f.t.Fatalf("CreateMessage %s: %v", id, err)
	}
	if err := f.wcs.TouchTopicActivity(ctx, topicID, msg.ID); err != nil {
		f.t.Fatalf("TouchTopicActivity: %v", err)
	}
	if err := f.wcs.RecordMentions(ctx, topicID, msg.ID, mentioned); err != nil {
		f.t.Fatalf("RecordMentions: %v", err)
	}
	return msg.ID
}

func listThreadsByID(t *testing.T, srv *Server, projectID string) map[string]chatTopicEntry {
	t.Helper()
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+projectID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list threads: %d %s", rec.Code, rec.Body.String())
	}
	var resp chatTopicListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]chatTopicEntry, len(resp.Threads))
	for _, e := range resp.Threads {
		out[e.ID] = e
	}
	return out
}

func TestListThreads_HasUnreadMention(t *testing.T) {
	srv, s, wcs, proj, _ := setupMentionDotTest(t)
	ctx := context.Background()
	f := &mentionDotFixture{t: t, s: s, wcs: wcs, proj: proj, at: time.Now().UTC().Add(-time.Hour)}
	other := tid("md-someone-else")

	mentioned := f.topic("mentioned")
	f.message(mentioned, "mentioned-1", DevUserID)

	read := f.topic("read")
	readMsg := f.message(read, "read-1", DevUserID)
	if err := wcs.SetReadState(ctx, DevUserID, read, readMsg); err != nil {
		t.Fatal(err)
	}

	// The mention was read; a newer plain message is unread but not a mention.
	readThenNew := f.topic("read-then-new")
	rtn := f.message(readThenNew, "rtn-1", DevUserID)
	if err := wcs.SetReadState(ctx, DevUserID, readThenNew, rtn); err != nil {
		t.Fatal(err)
	}
	f.message(readThenNew, "rtn-2")

	// Read up to a plain message, then mentioned after the watermark.
	newMention := f.topic("new-mention")
	nm := f.message(newMention, "nm-1")
	if err := wcs.SetReadState(ctx, DevUserID, newMention, nm); err != nil {
		t.Fatal(err)
	}
	f.message(newMention, "nm-2", DevUserID)

	someoneElse := f.topic("someone-else")
	f.message(someoneElse, "se-1", other)
	// Another user's read state must not matter either way.
	if err := wcs.SetReadState(ctx, other, mentioned, ""); err != nil {
		t.Fatal(err)
	}

	plain := f.topic("plain")
	f.message(plain, "plain-1")

	muted := f.topic("muted")
	f.message(muted, "muted-1", DevUserID)
	if err := wcs.SetMuted(ctx, DevUserID, muted, true); err != nil {
		t.Fatal(err)
	}

	msgDeleted := f.topic("msg-deleted")
	f.message(msgDeleted, "md-1")
	gone := f.message(msgDeleted, "md-2", DevUserID)
	if err := wcs.SetMessageDeleted(ctx, gone, time.Now()); err != nil {
		t.Fatal(err)
	}

	// mark-unread on a single-message thread leaves an empty watermark.
	emptyWatermark := f.topic("empty-watermark")
	f.message(emptyWatermark, "ew-1", DevUserID)
	if err := wcs.SetReadState(ctx, DevUserID, emptyWatermark, ""); err != nil {
		t.Fatal(err)
	}

	// A watermark naming no stored message counts as no watermark.
	lostWatermark := f.topic("lost-watermark")
	f.message(lostWatermark, "lw-1", DevUserID)
	if err := wcs.SetReadState(ctx, DevUserID, lostWatermark, tid("md-no-such-message")); err != nil {
		t.Fatal(err)
	}

	deleted := f.topic("deleted")
	f.message(deleted, "deleted-1", DevUserID)
	if err := wcs.DeleteTopic(ctx, deleted); err != nil {
		t.Fatal(err)
	}

	got := listThreadsByID(t, srv, proj.ID)
	want := map[string]struct{ unread, mention bool }{
		mentioned:   {true, true},
		read:        {false, false},
		readThenNew: {true, false},
		newMention:  {true, true},
		someoneElse: {true, false},
		plain:       {true, false},
		muted:       {true, true}, // the rail hides it; the data is unchanged
		msgDeleted:  {true, false},

		emptyWatermark: {true, true},
		lostWatermark:  {true, true},
	}
	for id, w := range want {
		e, ok := got[id]
		if !ok {
			t.Fatalf("thread %s missing from list", id)
		}
		if e.HasUnread != w.unread || e.HasUnreadMention != w.mention {
			t.Errorf("thread %s: hasUnread=%v hasUnreadMention=%v; want %v %v",
				e.Name, e.HasUnread, e.HasUnreadMention, w.unread, w.mention)
		}
	}
	if _, ok := got[deleted]; ok {
		t.Errorf("deleted thread listed")
	}

	// Deleting a topic or message removes its mention rows.
	keys, err := wcs.UnreadMentionKeys(ctx, DevUserID, []string{deleted, msgDeleted, mentioned})
	if err != nil {
		t.Fatal(err)
	}
	if keys[deleted] || keys[msgDeleted] || !keys[mentioned] {
		t.Errorf("UnreadMentionKeys = %v; want only %s", keys, mentioned)
	}

	// Reading the thread clears the mention along with the unread dot.
	if err := wcs.SetReadState(ctx, DevUserID, newMention, tid("md-msg-nm-2")); err != nil {
		t.Fatal(err)
	}
	if e := listThreadsByID(t, srv, proj.ID)[newMention]; e.HasUnread || e.HasUnreadMention {
		t.Errorf("after read: hasUnread=%v hasUnreadMention=%v; want false false",
			e.HasUnread, e.HasUnreadMention)
	}
}

// UnreadMentionKeys only consults the keys it is given, so a mention in a
// thread outside the caller's listed set never surfaces.
func TestUnreadMentionKeys_RestrictedToGivenKeys(t *testing.T) {
	_, s, wcs, proj, _ := setupMentionDotTest(t)
	ctx := context.Background()
	f := &mentionDotFixture{t: t, s: s, wcs: wcs, proj: proj, at: time.Now().UTC().Add(-time.Hour)}
	listed := f.topic("listed")
	hidden := f.topic("hidden")
	f.message(listed, "l-1")
	f.message(hidden, "h-1", DevUserID)

	keys, err := wcs.UnreadMentionKeys(ctx, DevUserID, []string{listed})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Errorf("UnreadMentionKeys = %v; want none", keys)
	}
}

// A thread in a project the caller cannot read is never listed, so its
// mention records cannot reach the caller.
func TestListThreads_HasUnreadMention_InvisibleProject(t *testing.T) {
	srv, s, alice, bob, project := setupDemoPolicyTest(t)
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	if !ok {
		t.Fatal("store does not expose DB()")
	}
	wcs := NewWebChatStore(dbProvider.DB(), "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatal(err)
	}
	srv.SetWebChatStore(wcs)
	f := &mentionDotFixture{t: t, s: s, wcs: wcs, proj: project, at: time.Now().UTC().Add(-time.Hour)}
	topic := f.topic("private")
	f.message(topic, "p-1", bob.ID, alice.ID)

	rec := doRequestAsUser(t, srv, bob, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/threads", nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("non-member listed threads: %s", rec.Body.String())
	}

	// The member who can see it gets the dot for their own mention.
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member list: %d %s", rec.Code, rec.Body.String())
	}
	var resp chatTopicListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Threads) != 1 || !resp.Threads[0].HasUnreadMention {
		t.Fatalf("member threads = %+v; want one with hasUnreadMention", resp.Threads)
	}
}

// Sending a thread message records a mention row only for each resolved
// human project member, excluding the sender, unknown names and registered
// non-members, even when the mentioned user muted the thread.
func TestSendThreadMessage_RecordsHumanMentions(t *testing.T) {
	srv, s, wcs, proj, db := setupMentionDotTest(t)
	srv.SetDispatcher(&brokerMockDispatcher{})
	ctx := context.Background()
	alice := addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")
	bob := addHumanMember(t, s, proj.ID, "bob@test.com", "Bob")
	// A registered user who is not a project member gets no row.
	carol := &store.User{ID: tid("md-carol"), Email: "carol@test.com", DisplayName: "Carol",
		Role: "member", Status: "active", Created: time.Now()}
	if err := s.CreateUser(ctx, carol); err != nil {
		t.Fatal(err)
	}
	topicID := tid("md-send")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: topicID, ProjectID: proj.ID, Name: "send",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)
	if err := wcs.SetMuted(ctx, alice.ID, topicID, true); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]string{"content": "@alice-smith, @carol and @ghost please look"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}

	var users []string
	rows, err := db.QueryContext(ctx,
		`SELECT user_id FROM webchat_mention WHERE conversation_key = ?`, topicID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			t.Fatal(err)
		}
		users = append(users, u)
	}
	if len(users) != 1 || users[0] != alice.ID {
		t.Fatalf("mention rows = %v; want only %s", users, alice.ID)
	}
	for _, tc := range []struct {
		user string
		want bool
	}{{alice.ID, true}, {bob.ID, false}, {carol.ID, false}, {DevUserID, false}} {
		keys, err := wcs.UnreadMentionKeys(ctx, tc.user, []string{topicID})
		if err != nil {
			t.Fatal(err)
		}
		if keys[topicID] != tc.want {
			t.Errorf("user %s: unread mention = %v; want %v", tc.user, keys[topicID], tc.want)
		}
	}
}

func TestMentionedHumanIDs(t *testing.T) {
	members := []chatMemberEntry{
		{ID: "u1", Kind: "user", DisplayName: "Alice Smith", Email: "alice@test.com"},
		{ID: "u2", Kind: "user", DisplayName: "Bob", Email: "robert@test.com"},
	}
	got := mentionedHumanIDs(members, []string{"Alice-Smith", "robert", "alice", "ghost", "bob"}, "u2")
	if len(got) != 1 || got[0] != "u1" {
		t.Fatalf("mentionedHumanIDs = %v; want [u1]", got)
	}
}

// Messages with the same created time are ordered by ID, matching the
// read watermark's monotonic guard and ListMessages.
func TestUnreadMentionKeys_SameCreatedAtTieBreaksByID(t *testing.T) {
	srv, s, wcs, proj, _ := setupMentionDotTest(t)
	ctx := context.Background()
	f := &mentionDotFixture{t: t, s: s, wcs: wcs, proj: proj, at: time.Now().UTC().Add(-time.Hour)}
	lo, hi := tid("md-tie-a"), tid("md-tie-b")
	if lo > hi {
		lo, hi = hi, lo
	}
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)

	// Read up to lo; the mention on hi (same instant) is after it.
	after := f.topic("tie-after")
	f.messageAt(after, lo, at)
	f.messageAt(after, hi, at, DevUserID)
	if err := wcs.SetReadState(ctx, DevUserID, after, lo); err != nil {
		t.Fatal(err)
	}

	// Read up to hi; the mention on lo (same instant) is before it, and a
	// later plain message keeps the thread unread.
	before := f.topic("tie-before")
	lo2, hi2 := tid("md-tie2-a"), tid("md-tie2-b")
	if lo2 > hi2 {
		lo2, hi2 = hi2, lo2
	}
	f.messageAt(before, lo2, at, DevUserID)
	f.messageAt(before, hi2, at)
	f.messageAt(before, tid("md-tie2-later"), at.Add(time.Second))
	if err := wcs.SetReadState(ctx, DevUserID, before, hi2); err != nil {
		t.Fatal(err)
	}

	keys, err := wcs.UnreadMentionKeys(ctx, DevUserID, []string{after, before})
	if err != nil {
		t.Fatal(err)
	}
	if !keys[after] || keys[before] {
		t.Fatalf("UnreadMentionKeys = %v; want only %s", keys, after)
	}
	got := listThreadsByID(t, srv, proj.ID)
	if e := got[after]; !e.HasUnread || !e.HasUnreadMention {
		t.Errorf("tie-after: %+v; want unread mention", e)
	}
	if e := got[before]; !e.HasUnread || e.HasUnreadMention {
		t.Errorf("tie-before: %+v; want unread without mention", e)
	}
}

// A human thread message routed to the topic's default agent still
// records the human @mentions in it: "@agent do X, cc @alice" gives Alice
// the mention dot.
func TestSendAgentRouted_RecordsHumanMentions(t *testing.T) {
	srv, s, wcs, proj, db := setupMentionDotTest(t)
	d := &brokerMockDispatcher{}
	srv.SetDispatcher(d)
	ctx := context.Background()
	alice := addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")
	a := &store.Agent{ID: tid("md-default-agent"), ProjectID: proj.ID, Name: "Builder", Slug: "md-builder",
		Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID}
	if err := s.CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	topicID := tid("md-routed")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: topicID, ProjectID: proj.ID, Name: "routed",
		CreatedBy: "dev", CreatedAt: time.Now().UTC(), DefaultAgent: a.Slug}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]string{"content": "@md-builder do X, cc @alice-smith"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	if len(d.getMessages()) == 0 {
		t.Fatal("expected the message to be routed to the default agent")
	}

	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice list: %d %s", rec.Code, rec.Body.String())
	}
	var resp chatTopicListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range resp.Threads {
		if e.ID == topicID {
			found = true
			if !e.HasUnread || !e.HasUnreadMention {
				t.Errorf("alice thread = %+v; want unread mention", e)
			}
		}
	}
	if !found {
		t.Fatalf("thread %s not listed for alice: %+v", topicID, resp.Threads)
	}
	if keys, err := wcs.UnreadMentionKeys(ctx, DevUserID, []string{topicID}); err != nil || keys[topicID] {
		t.Errorf("sender recorded as mentioned: %v %v", keys, err)
	}
}

// An agent's thread message on the direct delivery path records the human
// @mentions in it before it is published.
func TestAgentThreadMessage_DirectPathRecordsHumanMentions(t *testing.T) {
	srv, s, wcs, proj, db := setupMentionDotTest(t)
	ctx := context.Background()
	alice := addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")
	a := &store.Agent{ID: tid("md-poster-agent"), ProjectID: proj.ID, Name: "Poster", Slug: "md-poster",
		Phase: "running"}
	if err := s.CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	topicID := tid("md-agent-thread")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: topicID, ProjectID: proj.ID, Name: "agent-thread",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	convID := def162GroupConv(t, s, proj.ID, topicID)

	rr := postOutboundConvRef(t, srv, proj.ID, a.ID, "done, @alice-smith and @ghost", "conv:"+convID)
	if rr.Code != http.StatusOK {
		t.Fatalf("outbound: %d %s", rr.Code, rr.Body.String())
	}

	rows, err := db.QueryContext(ctx,
		`SELECT user_id, conversation_key FROM webchat_mention WHERE user_id = ?`, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var u, k string
		if err := rows.Scan(&u, &k); err != nil {
			t.Fatal(err)
		}
		got = append(got, k)
	}
	if len(got) != 1 || got[0] != topicID {
		t.Fatalf("alice mention rows = %v; want [%s]", got, topicID)
	}
	var total int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_mention`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Errorf("mention rows = %d; want 1 (no row for @ghost)", total)
	}
	keys, err := wcs.UnreadMentionKeys(ctx, alice.ID, []string{topicID})
	if err != nil || !keys[topicID] {
		t.Errorf("alice unread mention = %v %v; want true", keys, err)
	}
}

// Wrapped mentions like (@user) and **@user** record mention dots on human
// sends (both human-to-human and agent-routed) and agent sends, while code
// spans and quoted lines do not, and wrapped (@agent) tokens do not alter
// agent @mention routing or fan-out.
func TestMentionDot_WrappedInPunctuationAndMarkdown(t *testing.T) {
	srv, s, wcs, proj, db := setupMentionDotTest(t)
	d := &brokerMockDispatcher{}
	srv.SetDispatcher(d)
	ctx := context.Background()
	alice := addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")
	bob := addHumanMember(t, s, proj.ID, "bob.jones@test.com", "Bob Jones")
	carol := addHumanMember(t, s, proj.ID, "carol@test.com", "Carol")
	a := &store.Agent{ID: tid("md-wrap-agent"), ProjectID: proj.ID, Name: "Poster", Slug: "md-wrap-poster",
		Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID}
	if err := s.CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	bystander := &store.Agent{ID: tid("md-wrap-bystander"), ProjectID: proj.ID, Name: "Bystander", Slug: "md-wrap-bystander",
		Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID}
	if err := s.CreateAgent(ctx, bystander); err != nil {
		t.Fatal(err)
	}

	humanTopic := tid("md-wrap-human")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: humanTopic, ProjectID: proj.ID, Name: "wrap-human",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, humanTopic, proj.ID)

	setServerExperimentDefault(t, srv, experiments.CodeSpanMentions, false)
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+humanTopic+"/messages",
		map[string]string{"content": "heads up (@alice-smith) and **@bob-jones**! (`@carol`) (**@md-wrap-bystander**)"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("human send: %d %s", rec.Code, rec.Body.String())
	}
	if len(d.getMessages()) != 0 {
		t.Fatalf("wrapped agent mention should not route to agent, got %d dispatches", len(d.getMessages()))
	}
	for _, tc := range []struct {
		user *store.User
		want bool
	}{{alice, true}, {bob, true}, {carol, false}} {
		keys, err := wcs.UnreadMentionKeys(ctx, tc.user.ID, []string{humanTopic})
		if err != nil || keys[humanTopic] != tc.want {
			t.Errorf("human send: user %s unread mention = %v %v; want %v", tc.user.Email, keys, err, tc.want)
		}
	}

	routedTopic := tid("md-wrap-routed")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: routedTopic, ProjectID: proj.ID, Name: "wrap-routed",
		CreatedBy: "dev", CreatedAt: time.Now().UTC(), DefaultAgent: a.Slug}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, routedTopic, proj.ID)

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+routedTopic+"/messages",
		map[string]string{"content": "please review, cc (@alice-smith) and **@bob-jones**, fyi (**@md-wrap-bystander**) and `(@carol)`"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("routed send: %d %s", rec.Code, rec.Body.String())
	}
	dispatched := d.getMessages()
	if len(dispatched) != 1 || dispatched[0].agentSlug != a.Slug {
		t.Fatalf("routed send dispatches = %+v; want only primary %s (no wrapped fan-out to %s)", dispatched, a.Slug, bystander.Slug)
	}
	for _, tc := range []struct {
		user *store.User
		want bool
	}{{alice, true}, {bob, true}, {carol, false}} {
		keys, err := wcs.UnreadMentionKeys(ctx, tc.user.ID, []string{routedTopic})
		if err != nil || keys[routedTopic] != tc.want {
			t.Errorf("routed send: user %s unread mention = %v %v; want %v", tc.user.Email, keys, err, tc.want)
		}
	}

	agentTopic := tid("md-wrap-agent-topic")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: agentTopic, ProjectID: proj.ID, Name: "wrap-agent",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	convID := def162GroupConv(t, s, proj.ID, agentTopic)

	body := "done (@alice-smith) and **@bob.jones@test.com**; see `(@carol)`\n> **@carol** earlier"
	rr := postOutboundConvRef(t, srv, proj.ID, a.ID, body, "conv:"+convID)
	if rr.Code != http.StatusOK {
		t.Fatalf("agent outbound: %d %s", rr.Code, rr.Body.String())
	}
	for _, tc := range []struct {
		user *store.User
		want bool
	}{{alice, true}, {bob, true}, {carol, false}} {
		keys, err := wcs.UnreadMentionKeys(ctx, tc.user.ID, []string{agentTopic})
		if err != nil || keys[agentTopic] != tc.want {
			t.Errorf("agent send: user %s unread mention = %v %v; want %v", tc.user.Email, keys, err, tc.want)
		}
	}
}

type mentionCheckEvents struct {
	EventPublisher
	onPublish func(ctx context.Context, msg *store.Message)
}

func (e mentionCheckEvents) PublishUserMessage(ctx context.Context, msg *store.Message, a []AttachmentRef, r []artifacts.MessageRef, opts ...ChatEventOption) {
	if e.onPublish != nil {
		e.onPublish(ctx, msg)
	}
	e.EventPublisher.PublishUserMessage(ctx, msg, a, r, opts...)
}

// An agent's ordinary thread message on the live broker path (StartMessageBroker)
// records human @mentions (both bare and wrapped) before publishing SSE.
func TestAgentThreadMessage_BrokerPathRecordsHumanMentions(t *testing.T) {
	srv, s, wcs, proj, _ := setupMentionDotTest(t)
	ctx := context.Background()
	alice := addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")
	bob := addHumanMember(t, s, proj.ID, "bob.jones@test.com", "Bob Jones")
	carol := addHumanMember(t, s, proj.ID, "carol@test.com", "Carol")
	topicID := tid("md-broker-thread")

	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	var publishedWithMentions atomic.Bool
	srv.SetEventPublisher(mentionCheckEvents{
		EventPublisher: events,
		onPublish: func(pubCtx context.Context, msg *store.Message) {
			if key, _ := srv.chatKeyForConversationID(pubCtx, msg.ConversationID); key != topicID {
				return
			}
			keys, err := wcs.UnreadMentionKeys(pubCtx, alice.ID, []string{topicID})
			if err == nil && keys[topicID] {
				publishedWithMentions.Store(true)
			}
		},
	})
	srv.StartMessageBroker(newSyncTestBus())
	t.Cleanup(func() {
		if bp := srv.GetMessageBrokerProxy(); bp != nil {
			bp.Stop()
		}
	})

	a := &store.Agent{ID: tid("md-broker-agent"), ProjectID: proj.ID, Name: "Poster", Slug: "md-broker-poster",
		Phase: "running"}
	if err := s.CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: topicID, ProjectID: proj.ID, Name: "broker-thread",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	convID := def162GroupConv(t, s, proj.ID, topicID)

	rr := postOutboundConvRef(t, srv, proj.ID, a.ID,
		"@alice-smith and (**@bob.jones@test.com**) please check; ignore `(@carol)`", "conv:"+convID)
	if rr.Code != http.StatusOK {
		t.Fatalf("outbound: %d %s", rr.Code, rr.Body.String())
	}
	if !publishedWithMentions.Load() {
		t.Fatal("mention rows were not yet recorded when PublishUserMessage fired")
	}
	for _, tc := range []struct {
		user *store.User
		want bool
	}{{alice, true}, {bob, true}, {carol, false}} {
		keys, err := wcs.UnreadMentionKeys(ctx, tc.user.ID, []string{topicID})
		if err != nil || keys[topicID] != tc.want {
			t.Fatalf("broker path: user %s unread mention = %v %v; want %v", tc.user.Email, keys, err, tc.want)
		}
	}
	// Verify the thread list endpoint surfaces hasUnreadMention=true for Alice and Bob.
	for _, u := range []*store.User{alice, bob} {
		rec := doRequestAsUser(t, srv, u, http.MethodGet, "/api/v1/chat/spaces/"+proj.ID+"/threads", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s list: %d %s", u.Email, rec.Code, rec.Body.String())
		}
		var resp chatTopicListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Threads) != 1 || !resp.Threads[0].HasUnread || !resp.Threads[0].HasUnreadMention {
			t.Fatalf("%s threads = %+v; want unread mention", u.Email, resp.Threads)
		}
	}
}

// memberListCountingStore counts ListProjectMembers calls.
type memberListCountingStore struct {
	store.Store
	calls atomic.Int32
}

func (c *memberListCountingStore) ListProjectMembers(ctx context.Context, projectID string) ([]*store.ProjectMembership, error) {
	c.calls.Add(1)
	return c.Store.ListProjectMembers(ctx, projectID)
}

// Recording human @mentions on a routed send reuses the member list the
// send already resolves for mention translation: neither an @agent-only
// send nor one that also cc's a person adds a member lookup. Only names
// that matched no agent are recorded.
func TestSendAgentRouted_MentionRecordingAddsNoMemberLookup(t *testing.T) {
	srv, s, wcs, proj, db := setupMentionDotTest(t)
	srv.SetDispatcher(&brokerMockDispatcher{})
	ctx := context.Background()
	alice := addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")
	for _, slug := range []string{"md-first", "md-second"} {
		if err := s.CreateAgent(ctx, &store.Agent{ID: tid("md-agent-" + slug), ProjectID: proj.ID,
			Name: slug, Slug: slug, Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID}); err != nil {
			t.Fatal(err)
		}
	}
	topicID := tid("md-agent-only")
	if err := wcs.CreateTopic(ctx, WebChatTopic{ID: topicID, ProjectID: proj.ID, Name: "agent-only",
		CreatedBy: "dev", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)
	counting := &memberListCountingStore{Store: s}
	srv.store = counting

	send := func(content string) {
		t.Helper()
		counting.calls.Store(0)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
			map[string]string{"content": content})
		if rec.Code != http.StatusCreated {
			t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
		}
		// The one pre-existing lookup for mention translation.
		if n := counting.calls.Load(); n != 1 {
			t.Errorf("%q: ListProjectMembers called %d times; want 1", content, n)
		}
	}
	mentionRows := func() []string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT user_id FROM webchat_mention`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err != nil {
				t.Fatal(err)
			}
			out = append(out, u)
		}
		return out
	}

	send("@md-first please ask @md-second")
	if got := mentionRows(); len(got) != 0 {
		t.Errorf("agent-only send recorded %v; want none", got)
	}

	// @nobody matches no agent and no member: a candidate, but no row.
	send("@md-first please ask @md-second, cc @alice-smith and @nobody")
	if got := mentionRows(); len(got) != 1 || got[0] != alice.ID {
		t.Errorf("mention rows = %v; want only [%s] (none for @nobody)", got, alice.ID)
	}
}

func TestUnresolvedMentionNames(t *testing.T) {
	got := unresolvedMentionNames([]messages.MentionResult{
		{Slug: "agent-a", Status: "delivered"},
		{Slug: "alice", Status: "not_found"},
		{Slug: "agent-capped", Status: "error"},
		{Slug: "bob", Status: "not_found"},
	})
	if len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("unresolvedMentionNames = %v; want [alice bob]", got)
	}
}

// RecordMentions writes the batch in one transaction: empty IDs are
// skipped, duplicates collapse on (message_id, user_id), and a repeat call
// is a no-op.
func TestRecordMentions_BatchSkipsEmptyAndDuplicates(t *testing.T) {
	_, _, wcs, _, db := setupMentionDotTest(t)
	ctx := context.Background()
	a, b := tid("md-batch-a"), tid("md-batch-b")
	for i := 0; i < 2; i++ {
		if err := wcs.RecordMentions(ctx, "batch-key", "batch-msg", []string{a, "", b, a}); err != nil {
			t.Fatalf("RecordMentions call %d: %v", i, err)
		}
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM webchat_mention WHERE message_id = 'batch-msg'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("mention rows = %d; want 2", n)
	}
}

// TestEmailMentionResolution_KnownUsersOnly verifies ptone/scion#8133 on the hub:
//   - @<email> matching a human member of the message's project is translated
//     to that member's @<display-slug> in stored/returned chat messages on
//     agent outbound, human chat send, and message edit paths.
//   - Non-member Hub users' @<email> tokens stay plain text (no hub-wide
//     GetUserByEmail oracle), as do unknown @<email>, plain user@example.com
//     in prose, inline/fenced code, and '>' blockquotes.
//   - Dispatched agent messages are byte-for-byte unchanged (including
//     outbound @<slug> -> @<email> behaviour on blockquotes, **wrapped**
//     mentions, and boundaries) and agent @mention routing is unchanged.
func TestEmailMentionResolution_KnownUsersOnly(t *testing.T) {
	srv, s, wcs, proj, db := setupMentionDotTest(t)
	d := &brokerMockDispatcher{}
	srv.SetDispatcher(d)
	ctx := context.Background()

	_ = addHumanMember(t, s, proj.ID, "alice.smith@test.com", "Alice Smith")

	// Known Scion user on the Hub who is NOT a member of proj — must NOT
	// resolve in proj's chat messages (no hub-wide user oracle).
	hubPeer := &store.User{
		ID:          tid("email-mention-hub-peer"),
		Email:       "hub.peer@test.com",
		DisplayName: "Hub Peer",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	if err := s.CreateUser(ctx, hubPeer); err != nil {
		t.Fatalf("CreateUser hubPeer: %v", err)
	}

	primary := &store.Agent{
		ID: tid("email-mention-primary"), ProjectID: proj.ID, Name: "Builder", Slug: "em-builder",
		Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID,
	}
	secondary := &store.Agent{
		ID: tid("email-mention-secondary"), ProjectID: proj.ID, Name: "Reviewer", Slug: "em-reviewer",
		Phase: "running", OwnerID: DevUserID, CreatedBy: DevUserID,
	}
	for _, ag := range []*store.Agent{primary, secondary} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}

	topicID := tid("email-mention-topic")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: proj.ID, Name: "email-mentions",
		CreatedBy: "dev", CreatedAt: time.Now().UTC(), DefaultAgent: primary.Slug,
	}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, topicID, proj.ID)
	convID := def162GroupConv(t, s, proj.ID, topicID)

	setServerExperimentDefault(t, srv, experiments.CodeSpanMentions, false)
	// 1. Human -> agent-routed chat send (with secondary @em-reviewer mention).
	humanBody := "@em-builder ask @em-reviewer, cc @alice.smith@test.com and @hub.peer@test.com; " +
		"leave @unknown@example.com, alice.smith@test.com, user@example.com, and `@alice.smith@test.com`:\n" +
		"```\n@alice.smith@test.com\n```"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]string{"content": humanBody})
	if rec.Code != http.StatusCreated {
		t.Fatalf("human send: %d %s", rec.Code, rec.Body.String())
	}
	var sendResp chatMessageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sendResp); err != nil {
		t.Fatal(err)
	}
	wantHumanDisplay := "@em-builder ask @em-reviewer, cc @alice-smith and @hub.peer@test.com; " +
		"leave @unknown@example.com, alice.smith@test.com, user@example.com, and `@alice.smith@test.com`:\n" +
		"```\n@alice.smith@test.com\n```"
	if sendResp.Content != wantHumanDisplay {
		t.Errorf("human send response content =\n%s\nwant:\n%s", sendResp.Content, wantHumanDisplay)
	}
	storedHuman, err := s.GetMessage(ctx, sendResp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedHuman.Msg != wantHumanDisplay {
		t.Errorf("stored human msg =\n%s\nwant:\n%s", storedHuman.Msg, wantHumanDisplay)
	}

	// Agent @mention routing must remain unchanged (dispatched to both primary
	// and secondary), and agents must still receive @<email> identifiers.
	dispatched := d.getMessages()
	if len(dispatched) != 2 {
		t.Fatalf("dispatched count = %d; want 2 (primary + @em-reviewer)", len(dispatched))
	}
	for _, dm := range dispatched {
		if dm.msg != humanBody {
			t.Errorf("agent %s received body =\n%s\nwant original @<email> body:\n%s", dm.agentSlug, dm.msg, humanBody)
		}
	}

	// 2. Message edit before any agent reply: member @<email> resolves,
	// non-member Hub user @<email> stays plain text.
	editedRaw := "Updated: cc **@alice.smith@test.com**, non-member @hub.peer@test.com, unknown @unknown@example.com, code `@alice.smith@test.com`."
	editRec := doRequest(t, srv, http.MethodPut, "/api/v1/chat/conversations/"+topicID+"/messages/"+sendResp.ID,
		map[string]string{"content": editedRaw})
	if editRec.Code != http.StatusOK {
		t.Fatalf("message edit: %d %s", editRec.Code, editRec.Body.String())
	}
	wantEdited := "Updated: cc **@alice-smith**, non-member @hub.peer@test.com, unknown @unknown@example.com, code `@alice.smith@test.com`."
	storedAfterEdit, err := s.GetMessage(ctx, sendResp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedAfterEdit.Msg != wantEdited {
		t.Errorf("edited msg =\n%s\nwant:\n%s", storedAfterEdit.Msg, wantEdited)
	}

	// 3. Pin outbound @<slug> -> @<email> dispatched text byte-for-byte for
	// blockquotes, **wrapped** mentions, and boundaries (R1).
	outboundProbe := "@em-builder check @em-reviewer:\n> @alice-smith said hi\nPing **@alice-smith**, x.@alice-smith, and café@alice-smith"
	wantDispatchedOutbound := "@em-builder check @em-reviewer:\n> @alice.smith@test.com said hi\nPing **@alice-smith**, x.@alice.smith@test.com, and café@alice.smith@test.com"
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]string{"content": outboundProbe})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("outbound probe send: %d %s", rec2.Code, rec2.Body.String())
	}
	allDispatched := d.getMessages()
	if len(allDispatched) != 4 {
		t.Fatalf("total dispatched count = %d; want 4", len(allDispatched))
	}
	for _, dm := range allDispatched[2:] {
		if dm.msg != wantDispatchedOutbound {
			t.Errorf("agent %s outbound probe received =\n%s\nwant:\n%s", dm.agentSlug, dm.msg, wantDispatchedOutbound)
		}
	}

	// 4. Agent outbound message to the conversation: project member @<email>
	// translates; non-member Hub user @<email> stays plain text.
	agentBody := "Done @alice.smith@test.com and **@alice.smith@test.com**; non-member @hub.peer@test.com, " +
		"unknown @unknown@example.com, prose user@example.com, code `@alice.smith@test.com`."
	rr := postOutboundConvRef(t, srv, proj.ID, primary.ID, agentBody, "conv:"+convID)
	if rr.Code != http.StatusOK {
		t.Fatalf("agent outbound: %d %s", rr.Code, rr.Body.String())
	}
	var outResp struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &outResp); err != nil {
		t.Fatal(err)
	}
	storedAgent, err := s.GetMessage(ctx, outResp.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	wantAgentDisplay := "Done @alice-smith and **@alice-smith**; non-member @hub.peer@test.com, " +
		"unknown @unknown@example.com, prose user@example.com, code `@alice.smith@test.com`."
	if storedAgent.Msg != wantAgentDisplay {
		t.Errorf("stored agent msg =\n%s\nwant:\n%s", storedAgent.Msg, wantAgentDisplay)
	}

	// 5. User-to-user DM (no project scope): Hub user emails stay plain text so
	// a DM sender learns nothing about Hub users from display translation.
	dmKey, err := messages.DMConversationKey("user", DevUserID, "user", hubPeer.ID)
	if err != nil {
		t.Fatalf("DMConversationKey: %v", err)
	}
	dmBody := "Hi @hub.peer@test.com and @alice.smith@test.com"
	dmRec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+dmKey+"/messages",
		map[string]string{"content": dmBody})
	if dmRec.Code != http.StatusCreated {
		t.Fatalf("user DM send: %d %s", dmRec.Code, dmRec.Body.String())
	}
	var dmResp chatMessageResponse
	if err := json.Unmarshal(dmRec.Body.Bytes(), &dmResp); err != nil {
		t.Fatal(err)
	}
	if dmResp.Content != dmBody {
		t.Errorf("user DM response content = %q; want unchanged %q", dmResp.Content, dmBody)
	}

	// 6. Project human-to-human topic send (no default agent, no agent mention):
	// project member @<email> translates to @<display-slug>; non-member Hub user
	// @<email>, unknown @<email>, plain prose email, and code stay unchanged.
	h2hTopicID := tid("email-mention-h2h-topic")
	if err := wcs.CreateTopic(ctx, WebChatTopic{
		ID: h2hTopicID, ProjectID: proj.ID, Name: "email-mentions-h2h",
		CreatedBy: "dev", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	setTopicConversationID(t, db, s, h2hTopicID, proj.ID)

	h2hBody := "Team update for @alice.smith@test.com and **@alice.smith@test.com**; " +
		"non-member @hub.peer@test.com, unknown @unknown@example.com, prose user@example.com, " +
		"code `@alice.smith@test.com`."
	h2hRec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+h2hTopicID+"/messages",
		map[string]string{"content": h2hBody})
	if h2hRec.Code != http.StatusCreated {
		t.Fatalf("project h2h send: %d %s", h2hRec.Code, h2hRec.Body.String())
	}
	var h2hResp chatMessageResponse
	if err := json.Unmarshal(h2hRec.Body.Bytes(), &h2hResp); err != nil {
		t.Fatal(err)
	}
	wantH2HDisplay := "Team update for @alice-smith and **@alice-smith**; " +
		"non-member @hub.peer@test.com, unknown @unknown@example.com, prose user@example.com, " +
		"code `@alice.smith@test.com`."
	if h2hResp.Content != wantH2HDisplay {
		t.Errorf("project h2h response content =\n%s\nwant:\n%s", h2hResp.Content, wantH2HDisplay)
	}
	storedH2H, err := s.GetMessage(ctx, h2hResp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedH2H.Msg != wantH2HDisplay {
		t.Errorf("stored project h2h msg =\n%s\nwant:\n%s", storedH2H.Msg, wantH2HDisplay)
	}
}
