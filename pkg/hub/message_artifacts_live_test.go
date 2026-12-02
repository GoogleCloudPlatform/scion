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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Live chat events and artifact references (ptone/scion#3758): a chat event
// carries the message's recorded references as metadata.artifacts (ids and
// pinned versions only), and only on the chat subjects, whose audience is
// the audience of web chat history. Clients resolve the references through
// history under their own credential.

// receiveEvent returns the next event on ch, failing after a second.
func receiveEvent(t *testing.T, ch <-chan Event, subject string) Event {
	t.Helper()
	select {
	case evt := <-ch:
		return evt
	case <-time.After(time.Second):
		t.Fatalf("no event on %s", subject)
		return Event{}
	}
}

// assertChatRefs asserts that a chat event carries want as
// metadata.artifacts, or, when the reference write failed (failWrite), no
// metadata at all: the event names only what history returns.
func assertChatRefs(t *testing.T, data []byte, want string, failWrite bool) {
	t.Helper()
	if failWrite {
		assert.NotContains(t, string(data), `"metadata"`)
		return
	}
	assert.Equal(t, want, eventArtifacts(t, data))
}

// eventArtifacts decodes an event's metadata.artifacts; "" when absent.
func eventArtifacts(t *testing.T, data []byte) string {
	t.Helper()
	var payload UserMessageEvent
	require.NoError(t, json.Unmarshal(data, &payload))
	if payload.Metadata == nil {
		return ""
	}
	return payload.Metadata.Artifacts
}

// TestPublishUserMessage_ArtifactRefsOnChatSubjectsOnly pins the subject
// set in both directions: references are on project.<id>.chat.message,
// user.<id>.chat.dm and user.<id>.chat.message, and on no other subject a
// user message is published to (withChatArtifactRefs).
func TestPublishUserMessage_ArtifactRefsOnChatSubjectsOnly(t *testing.T) {
	id := "5f1c2d3e-0000-4000-8000-0000000000aa"
	refs := []artifacts.MessageRef{{ArtifactID: id, Seq: 2}}
	want := artifacts.EncodeMessageRefs(refs)
	userID := "11111111-0000-4000-8000-000000000001"
	agentID := "22222222-0000-4000-8000-000000000002"

	topicKey := "33333333-0000-4000-8000-000000000003"
	type publish func(pub *ChannelEventPublisher, refs []artifacts.MessageRef)
	topic := func(pub *ChannelEventPublisher, refs []artifacts.MessageRef) {
		pub.PublishUserMessage(context.Background(), &store.Message{
			ID: "m-topic", ProjectID: "p1", Sender: "agent:coder", SenderID: agentID,
			Recipient: "user:alice", RecipientID: userID, AgentID: agentID, Msg: "see this",
			Channel: "web", ConversationID: "conv-topic", CreatedAt: time.Now(),
		}, nil, refs)
	}
	dmKey := "dm:agent:" + agentID + ":user:" + userID
	dm := func(pub *ChannelEventPublisher, refs []artifacts.MessageRef) {
		pub.PublishUserMessage(context.Background(), &store.Message{
			ID: "m-dm", ProjectID: "p1", Sender: "agent:coder", SenderID: agentID,
			Recipient: "user:alice", RecipientID: userID, AgentID: agentID, Msg: "see this",
			Channel: "web", ConversationID: "conv-dm", CreatedAt: time.Now(),
		}, nil, refs)
	}
	member := func(pub *ChannelEventPublisher, refs []artifacts.MessageRef) {
		pub.PublishChatMemberMessage(context.Background(), &store.Message{
			ID: "m-member", ProjectID: "p1", Sender: "agent:coder", SenderID: agentID,
			Recipient: "user:alice", RecipientID: userID, AgentID: agentID, Msg: "see this",
			Channel: "web", ConversationID: "conv-topic", CreatedAt: time.Now(),
		}, nil, refs, []string{"u2"})
	}

	for _, tc := range []struct {
		name    string
		publish publish
		carry   []string // subjects that carry the references
		omit    []string // subjects that get the message without them
	}{
		{
			name:    "topic thread",
			publish: topic,
			carry:   []string{"project.p1.chat.message"},
			omit:    []string{"user." + userID + ".message", "project.p1.user.message", "agent." + agentID + ".message"},
		},
		{
			name:    "dm",
			publish: dm,
			carry:   []string{"user." + userID + ".chat.dm", "user." + agentID + ".chat.dm"},
			omit:    []string{"user." + userID + ".message", "project.p1.user.message", "agent." + agentID + ".message"},
		},
		{
			name:    "member fan-out",
			publish: member,
			carry:   []string{"user.u2.chat.message"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, withRefs := range []bool{true, false} {
				pub := NewChannelEventPublisher()
				pub.SetConversationResolver(func(_ context.Context, convID string) (string, string) {
					switch convID {
					case "conv-topic":
						return "group", topicKey
					case "conv-dm":
						return "direct", dmKey
					default:
						return "", ""
					}
				})
				chans := map[string]<-chan Event{}
				for _, subj := range append(append([]string{}, tc.carry...), tc.omit...) {
					ch, unsub := pub.Subscribe(subj)
					t.Cleanup(unsub)
					chans[subj] = ch
				}
				var r []artifacts.MessageRef
				if withRefs {
					r = refs
				}
				tc.publish(pub, r)
				for _, subj := range tc.carry {
					evt := receiveEvent(t, chans[subj], subj)
					if withRefs {
						assert.Equal(t, want, eventArtifacts(t, evt.Data), subj)
					} else {
						assert.NotContains(t, string(evt.Data), `"metadata"`, subj)
					}
				}
				for _, subj := range tc.omit {
					evt := receiveEvent(t, chans[subj], subj)
					assert.NotContains(t, string(evt.Data), `"metadata"`, subj)
					assert.NotContains(t, string(evt.Data), id, subj)
				}
				pub.Close()
			}
		})
	}
}

// TestLiveChatArtifacts_ChatV2SendMatchesHistory: a web chat send publishes
// the recorded references on the chat subject and nowhere else, as ids and
// versions only. Resolved through history (the client's refresh), the
// reader sees the chip; for a viewer who cannot read the artifact, the
// history view is byte for byte the view the event's references give
// without resolving anything, so the event adds nothing history does not
// already show them, and unreadable stays the same as missing.
func TestLiveChatArtifacts_ChatV2SendMatchesHistory(t *testing.T) {
	f := newArtifactSiteFixture(t)
	newChatV2WebChatStore(t, f.srv, f.s)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	key, err := messages.DMConversationKey("agent", f.target.ID, "user", f.owner.ID)
	require.NoError(t, err)
	dmCh, unsubDM := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
	t.Cleanup(unsubDM)
	agentCh, unsubAgent := pub.Subscribe("agent." + f.target.ID + ".message")
	t.Cleanup(unsubAgent)

	user := f.ownerIdentity()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conversations/"+key+"/messages", nil)
	req = req.WithContext(requestAuthCtx(req.Context(), user))
	rr := httptest.NewRecorder()
	clientMD := map[string]string{artifacts.MessageMetadataKey: refsValue(
		artifacts.MessageRef{ArtifactID: f.userOwned, Seq: 1}, artifacts.MessageRef{ArtifactID: f.unreadable})}
	msgID := writeChatSendOutcome(rr)(f.srv.sendAgentRouted(req.Context(), key, f.project.ID, user, "notes", f.owner.Email,
		[]*store.Agent{f.target}, nil, nil, nil, time.Now(), "", clientMD, chatSendOptions{}))
	require.NotEmpty(t, msgID, "%d: %s", rr.Code, rr.Body.String())

	// The chat subject carries exactly the recorded (admitted) references;
	// the agent subject carries none.
	recorded := f.recorded(t, msgID)
	require.Equal(t, []artifacts.MessageRef{{ArtifactID: f.userOwned, Seq: 1}}, recorded)
	dmEvt := receiveEvent(t, dmCh, "chat.dm")
	assert.Equal(t, artifacts.EncodeMessageRefs(recorded), eventArtifacts(t, dmEvt.Data))
	for _, leak := range []string{"Owner notes", "ownerRef", "ownerName", "title", "available"} {
		assert.NotContains(t, string(dmEvt.Data), leak)
	}
	agentEvt := receiveEvent(t, agentCh, "agent message")
	assert.NotContains(t, string(agentEvt.Data), f.userOwned)

	// The reader's refresh through history shows the chip.
	hreq := httptest.NewRequest(http.MethodGet, "/api/v1/chat/conversations/"+key+"/messages?limit=5", nil)
	hreq = hreq.WithContext(requestAuthCtx(hreq.Context(), user))
	hrr := httptest.NewRecorder()
	f.srv.handleConversationHistory(hrr, hreq, key)
	require.Equal(t, http.StatusOK, hrr.Code, hrr.Body.String())
	var h chatHistoryResponse
	require.NoError(t, json.Unmarshal(hrr.Body.Bytes(), &h))
	require.Len(t, h.MessageArtifacts[msgID], 1)
	assert.True(t, h.MessageArtifacts[msgID][0].Available)
	assert.Equal(t, "Owner notes", h.MessageArtifacts[msgID][0].Title)

	// A viewer who cannot read the artifact: history's view of the message
	// is byte for byte the unresolved view of the event's references.
	refs, dropped := artifacts.ParseMessageRefs(eventArtifacts(t, dmEvt.Data))
	require.Zero(t, dropped)
	unresolved := make([]chatArtifactRef, len(refs))
	for i, r := range refs {
		unresolved[i] = chatArtifactRef{RefView: artifacts.RefView{Ref: r.String(), ID: r.ArtifactID, Seq: r.Seq}}
	}
	stranger := requestAuthCtx(context.Background(),
		NewAuthenticatedUser(tid("live-stranger"), "stranger@test.example", "Stranger", "member", "web"))
	strangerViews, _ := f.srv.messageArtifactViews(stranger, []string{msgID})
	got, err := json.Marshal(strangerViews[msgID])
	require.NoError(t, err)
	wantJSON, err := json.Marshal(unresolved)
	require.NoError(t, err)
	assert.Equal(t, string(wantJSON), string(got))
}

// TestLiveChatArtifacts_BrokerDeliveryCarriesRecordedRefsOnly: the broker
// proxy's deliverToUser puts on the chat event exactly the references it
// records, which it does only behind ArtifactRefsAdmitted. A message
// carrying the key without the flag gets an event with no references.
func TestLiveChatArtifacts_BrokerDeliveryCarriesRecordedRefsOnly(t *testing.T) {
	f := newArtifactSiteFixture(t)
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	f.srv.SetEventPublisher(events)
	proxy := NewMessageBrokerProxy(nil, f.s, events, func() AgentDispatcher { return f.dispatcher }, slog.Default())
	proxy.recordArtifactRefs = f.srv.recordMessageArtifacts
	// The member fan-out hook gets the same references as the event.
	var fannedOut [][]artifacts.MessageRef
	proxy.memberFanout = func(_ context.Context, _ *store.Message, _ []AttachmentRef, refs []artifacts.MessageRef, _ ...ChatEventOption) {
		fannedOut = append(fannedOut, refs)
	}

	dmCh, unsub := events.Subscribe("user." + f.owner.ID + ".chat.dm")
	t.Cleanup(unsub)

	value := refsValue(artifacts.MessageRef{ArtifactID: f.agentOwned, Seq: 1})
	deliver := func(admitted bool) Event {
		t.Helper()
		proxy.deliverToUser(context.Background(), f.project.ID, "topic", &messages.StructuredMessage{
			Version: messages.Version, Timestamp: time.Now().UTC().Format(time.RFC3339),
			Type: messages.TypeInstruction, Sender: "agent:" + f.sender.Slug, SenderID: f.sender.ID,
			Recipient: "user:" + f.owner.Email, RecipientID: f.owner.ID, Msg: "hello",
			Channel:              "web",
			Metadata:             map[string]string{artifacts.MessageMetadataKey: value},
			ArtifactRefsAdmitted: admitted,
		})
		return receiveEvent(t, dmCh, "chat.dm")
	}

	forged := deliver(false)
	assert.NotContains(t, string(forged.Data), `"metadata"`)
	assert.NotContains(t, string(forged.Data), f.agentOwned)

	admitted := deliver(true)
	assert.Equal(t, value, eventArtifacts(t, admitted.Data))

	// A failed write records nothing, so nothing is published.
	proxy.recordArtifactRefs = func(context.Context, string, []artifacts.MessageRef) []artifacts.MessageRef { return nil }
	unrecorded := deliver(true)
	assert.NotContains(t, string(unrecorded.Data), `"metadata"`)

	require.Len(t, fannedOut, 3)
	assert.Empty(t, fannedOut[0], "no references to fan out without the admitted flag")
	assert.Equal(t, []artifacts.MessageRef{{ArtifactID: f.agentOwned, Seq: 1}}, fannedOut[1])
	assert.Empty(t, fannedOut[2], "no references to fan out when none were recorded")
}

// TestLiveChatArtifacts_MemberFanOutCarriesRefs: the background member
// fan-out paths hand the references through to user.<id>.chat.message,
// from a snapshot the caller cannot change afterwards.
func TestLiveChatArtifacts_MemberFanOutCarriesRefs(t *testing.T) {
	f := newMemberFanoutFixture(t)
	id := "5f1c2d3e-0000-4000-8000-0000000000aa"
	want := artifacts.EncodeMessageRefs([]artifacts.MessageRef{{ArtifactID: id, Seq: 2}})

	for name, run := range map[string]func(msg *store.Message, refs []artifacts.MessageRef){
		"fanOutThreadMessageToMembersAsync": func(msg *store.Message, refs []artifacts.MessageRef) {
			f.srv.fanOutThreadMessageToMembersAsync(context.Background(), msg, nil, refs)
		},
		"recordThreadMembersThenFanOutAsync": func(msg *store.Message, refs []artifacts.MessageRef) {
			f.srv.recordThreadMembersThenFanOutAsync(context.Background(), threadMembership{}, msg, nil, refs)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ch, unsub := f.ep.Subscribe("user." + f.carol.ID + ".chat.message")
			defer unsub()
			refs := []artifacts.MessageRef{{ArtifactID: id, Seq: 2}}
			run(f.threadMessage("see this"), refs)
			refs[0] = artifacts.MessageRef{ArtifactID: "changed-after-the-call"}
			evt := receiveEvent(t, ch, "chat.message")
			assert.Equal(t, want, eventArtifacts(t, evt.Data))
		})
	}
}

// TestLiveChatArtifacts_AgentOutboundToTopicThread: an agent's outbound
// message to a web topic thread carries exactly its admitted references on
// project.<id>.chat.message and on a member's user.<id>.chat.message (the
// background member fan-out), and none on agent.<id>.message; none at all
// when the reference write fails.
func TestLiveChatArtifacts_AgentOutboundToTopicThread(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("failWrite=%v", failWrite), func(t *testing.T) {
			srv, s, project, agent, human, topicID := def162Setup(t)
			st, _ := enableArtifactsForTest(t, srv)
			events := NewChannelEventPublisher()
			t.Cleanup(events.Close)
			srv.SetEventPublisher(events)

			own := seedMessageArtifact(t, st, project.ID, artifacts.PrincipalKindAgent, agent.ID, "Agent report")
			unreadable := seedMessageArtifact(t, st, tid("live-other-project"), artifacts.PrincipalKindUser, tid("live-stranger"), "Secret title")
			convID := def162GroupConv(t, s, project.ID, topicID)
			if failWrite {
				srv.SetArtifactStore(failingMessageRefsStore{st})
			}

			projectCh, unsubProject := events.Subscribe("project." + project.ID + ".chat.message")
			t.Cleanup(unsubProject)
			memberCh, unsubMember := events.Subscribe("user." + human.ID + ".chat.message")
			t.Cleanup(unsubMember)
			agentCh, unsubAgent := events.Subscribe("agent." + agent.ID + ".message")
			t.Cleanup(unsubAgent)

			// The @mention makes the human a thread member, so the fan-out reaches them.
			body, err := json.Marshal(OutboundMessageRequest{
				Msg:             "@UniqueHuman162 report attached",
				ConversationRef: "conv:" + convID,
				Metadata: map[string]string{artifacts.MessageMetadataKey: refsValue(
					artifacts.MessageRef{ArtifactID: own}, artifacts.MessageRef{ArtifactID: unreadable})},
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(requestAuthCtx(req.Context(), tokenBackedSender(t, s, agent)))
			rr := httptest.NewRecorder()
			srv.handleAgentOutboundMessage(rr, req, agent.ID)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			want := refsValue(artifacts.MessageRef{ArtifactID: own})
			projectEvt := receiveEvent(t, projectCh, "project chat")
			assertChatRefs(t, projectEvt.Data, want, failWrite)
			assert.NotContains(t, string(projectEvt.Data), unreadable)
			select {
			case evt := <-memberCh:
				assertChatRefs(t, evt.Data, want, failWrite)
			case <-time.After(def162MentionWaitTimeout):
				t.Fatal("the member did not receive the message on their user chat subject")
			}
			agentEvt := receiveEvent(t, agentCh, "agent message")
			assert.NotContains(t, string(agentEvt.Data), `"metadata"`)
			assert.NotContains(t, string(agentEvt.Data), own)
		})
	}
}

// TestLiveChatArtifacts_AgentDM: an agent-to-agent message (ExecuteAgentDM)
// in a web topic thread carries its admitted references on
// project.<id>.chat.message, and not on agent.<id>.message; none at all
// when the reference write fails. (handleAgentMessage refuses a dm: thread
// key from an agent sender, so ExecuteAgentDM reaches the chat subjects
// through a topic thread.)
func TestLiveChatArtifacts_AgentDM(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("failWrite=%v", failWrite), func(t *testing.T) {
			srv, s, project, sender, target, _, _, _ := paritySetup(t)
			st, _ := enableArtifactsForTest(t, srv)
			events := NewChannelEventPublisher()
			t.Cleanup(events.Close)
			srv.SetEventPublisher(events)

			own := seedMessageArtifact(t, st, project.ID, artifacts.PrincipalKindAgent, sender.ID, "Design doc")
			unreadable := seedMessageArtifact(t, st, tid("live-dm-other"), artifacts.PrincipalKindUser, tid("live-dm-stranger"), "Secret title")
			if failWrite {
				srv.SetArtifactStore(failingMessageRefsStore{st})
			}
			topicID := api.NewUUID()
			topicConvID := testEnsureConvForKey(t, s, project.ID, topicID)
			chatCh, unsubChat := events.Subscribe("project." + project.ID + ".chat.message")
			t.Cleanup(unsubChat)
			agentCh, unsubAgent := events.Subscribe("agent." + sender.ID + ".message")
			t.Cleanup(unsubAgent)

			ident := tokenBackedSender(t, s, sender)
			_, dmErr := srv.ExecuteAgentDM(requestAuthCtx(context.Background(), ident), &AgentDMInput{
				SenderAgent:    sender,
				SenderIdentity: ident,
				TargetAgent:    target,
				Msg:            "please review",
				Type:           messages.TypeInstruction,
				Metadata: map[string]string{artifacts.MessageMetadataKey: refsValue(
					artifacts.MessageRef{ArtifactID: own}, artifacts.MessageRef{ArtifactID: unreadable})},
				Channel:        "web",
				ThreadID:       topicID,
				ConversationID: topicConvID,
				ProjectID:      project.ID,
			})
			require.Nil(t, dmErr)

			chatEvt := receiveEvent(t, chatCh, "project chat")
			assertChatRefs(t, chatEvt.Data, refsValue(artifacts.MessageRef{ArtifactID: own}), failWrite)
			assert.NotContains(t, string(chatEvt.Data), unreadable)
			agentEvt := receiveEvent(t, agentCh, "agent message")
			assert.NotContains(t, string(agentEvt.Data), `"metadata"`)
		})
	}
}

// failingMessageRefsStore is an artifact store whose message reference
// writes fail.
type failingMessageRefsStore struct{ artifacts.Store }

func (failingMessageRefsStore) AddMessageRefs(context.Context, string, []artifacts.MessageRef) error {
	return errors.New("injected AddMessageRefs failure")
}

// TestLiveChatArtifacts_UnrecordedRefsAreNotPublished: when recording the
// references fails, the live event carries none, since history would
// return none. recordMessageArtifacts returns what it stored.
func TestLiveChatArtifacts_UnrecordedRefsAreNotPublished(t *testing.T) {
	f := newArtifactSiteFixture(t)
	newChatV2WebChatStore(t, f.srv, f.s)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	refs := []artifacts.MessageRef{{ArtifactID: f.userOwned}}
	assert.Equal(t, refs, f.srv.recordMessageArtifacts(context.Background(), "msg-ok", refs))
	assert.Nil(t, f.srv.recordMessageArtifacts(context.Background(), "", refs))
	f.srv.SetArtifactStore(failingMessageRefsStore{f.st})
	assert.Nil(t, f.srv.recordMessageArtifacts(context.Background(), "msg-fail", refs))

	key, err := messages.DMConversationKey("agent", f.target.ID, "user", f.owner.ID)
	require.NoError(t, err)
	dmCh, unsub := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
	t.Cleanup(unsub)
	user := f.ownerIdentity()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chat/conversations/"+key+"/messages", nil)
	req = req.WithContext(requestAuthCtx(req.Context(), user))
	rr := httptest.NewRecorder()
	clientMD := map[string]string{artifacts.MessageMetadataKey: refsValue(refs...)}
	msgID := writeChatSendOutcome(rr)(f.srv.sendAgentRouted(req.Context(), key, f.project.ID, user, "notes", f.owner.Email,
		[]*store.Agent{f.target}, nil, nil, nil, time.Now(), "", clientMD, chatSendOptions{}))
	require.NotEmpty(t, msgID, "%d: %s", rr.Code, rr.Body.String())

	evt := receiveEvent(t, dmCh, "chat.dm")
	assert.NotContains(t, string(evt.Data), `"metadata"`)
	assert.NotContains(t, string(evt.Data), f.userOwned)
}

// TestLiveChatArtifacts_UserToAgentMessage: a user's message to an agent
// through handleAgentMessage (the non-agent-sender branch) carries its
// admitted references on user.<id>.chat.dm; none when the reference write
// fails.
func TestLiveChatArtifacts_UserToAgentMessage(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("failWrite=%v", failWrite), func(t *testing.T) {
			f := newArtifactSiteFixture(t)
			pub := NewChannelEventPublisher()
			t.Cleanup(pub.Close)
			f.srv.SetEventPublisher(pub)

			dmCh, unsub := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
			t.Cleanup(unsub)
			if failWrite {
				f.srv.SetArtifactStore(failingMessageRefsStore{f.st})
			}

			sm := &messages.StructuredMessage{
				Version: messages.Version, Timestamp: time.Now().UTC().Format(time.RFC3339),
				Type: messages.TypeInstruction, Sender: "user:" + f.owner.Email, SenderID: f.owner.ID,
				Recipient: "agent:" + f.target.Slug, RecipientID: f.target.ID, Msg: "have a look",
				Metadata: map[string]string{artifacts.MessageMetadataKey: refsValue(
					artifacts.MessageRef{ArtifactID: f.userOwned}, artifacts.MessageRef{ArtifactID: f.unreadable})},
			}
			body, err := json.Marshal(MessageRequest{StructuredMessage: sm})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.project.ID+"/agents/"+f.target.ID+"/message", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(requestAuthCtx(req.Context(), f.ownerIdentity()))
			rr := httptest.NewRecorder()
			f.srv.handleAgentMessage(rr, req, f.target.ID)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			evt := receiveEvent(t, dmCh, "chat.dm")
			assertChatRefs(t, evt.Data, refsValue(artifacts.MessageRef{ArtifactID: f.userOwned}), failWrite)
		})
	}
}

// TestLiveChatArtifacts_ChatV2TopicSendFansOutRefs: a web chat send to a
// topic thread (sendAgentRouted's member fan-out) carries the recorded
// references on a member's user.<id>.chat.message.
func TestLiveChatArtifacts_ChatV2TopicSendFansOutRefs(t *testing.T) {
	f := newMemberFanoutFixture(t)
	ctx := context.Background()
	st, _ := enableArtifactsForTest(t, f.srv)
	f.srv.SetDispatcher(&brokerMockDispatcher{})
	agent := &store.Agent{ID: api.NewUUID(), ProjectID: f.proj.ID, Name: "Helper", Slug: "live-helper",
		Phase: "running", OwnerID: f.alice.ID, CreatedBy: f.alice.ID}
	require.NoError(t, f.s.CreateAgent(ctx, agent))
	topicID := api.NewUUID()
	require.NoError(t, f.wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: f.proj.ID, Name: "live refs", DefaultAgent: agent.Slug,
		CreatedBy: f.alice.ID, CreatedAt: time.Now().UTC(),
	}))
	own := seedMessageArtifact(t, st, f.proj.ID, artifacts.PrincipalKindUser, f.alice.ID, "Alice notes")

	nia := addProjectHuman(t, f.s, f.proj, "nia-live@test.com", "Nia")
	memberCh, unsub := f.ep.Subscribe("user." + nia.ID + ".chat.message")
	defer unsub()

	rec := doRequestAsUser(t, f.srv, f.alice, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages",
		map[string]any{
			"content":  "please look, @nia",
			"metadata": map[string]string{artifacts.MessageMetadataKey: refsValue(artifacts.MessageRef{ArtifactID: own})},
		})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	select {
	case evt := <-memberCh:
		var payload UserMessageEvent
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		recorded, err := st.ListMessageRefs(ctx, []string{payload.ID})
		require.NoError(t, err)
		require.Equal(t, []artifacts.MessageRef{{ArtifactID: own}}, recorded[payload.ID])
		assert.Equal(t, artifacts.EncodeMessageRefs(recorded[payload.ID]), eventArtifacts(t, evt.Data))
	case <-time.After(5 * time.Second):
		t.Fatal("the member did not receive the topic message on their user chat subject")
	}
}

// TestLiveChatArtifacts_HumanToHumanDM (ptone/scion#4905): a user-to-user DM
// admits, records, publishes and returns artifact references under the same
// per-reader and direct-recipient-warning rules as sendAgentRouted.
func TestLiveChatArtifacts_HumanToHumanDM(t *testing.T) {
	f := newArtifactSiteFixture(t)
	newChatV2WebChatStore(t, f.srv, f.s)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	ctx := context.Background()
	peerID := tid("h2h-dm-peer")
	createTestUserWithProjectRole(t, f.s, peerID, "peer@test.example", f.project.ID, store.ProjectRoleMember)
	outsider := hubMemberUser(t, f.s, tid("h2h-dm-outsider"))

	ownerUser := f.ownerIdentity()
	outsiderUser := NewAuthenticatedUser(outsider.ID, outsider.Email, outsider.DisplayName, "member", "web")

	sendDM := func(key, text string, md map[string]string) *chatMessageResponse {
		t.Helper()
		reqCtx := requestAuthCtx(ctx, ownerUser)
		resp, serr := f.srv.sendChatMessage(reqCtx, ownerUser, key, chatSendInput{
			Content:  text,
			Metadata: md,
		})
		require.Nil(t, serr, "sendChatMessage(%s) failed: %v", key, serr)
		require.NotNil(t, resp)
		return resp
	}

	t.Run("member peer gets admitted ref without recipient warning", func(t *testing.T) {
		key, err := messages.DMConversationKey("user", f.owner.ID, "user", peerID)
		require.NoError(t, err)
		ownerCh, unsubOwner := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
		t.Cleanup(unsubOwner)
		peerCh, unsubPeer := pub.Subscribe("user." + peerID + ".chat.dm")
		t.Cleanup(unsubPeer)

		resp := sendDM(key, "see these", map[string]string{
			artifacts.MessageMetadataKey: refsValue(
				artifacts.MessageRef{ArtifactID: f.userOwned, Seq: 1},
				artifacts.MessageRef{ArtifactID: f.unreadable},
			),
		})
		wantRefs := []artifacts.MessageRef{{ArtifactID: f.userOwned, Seq: 1}}
		assert.Equal(t, artifactRefsWarning(1, 0), resp.ArtifactWarning)
		require.Len(t, resp.Artifacts, 1)
		assert.True(t, resp.Artifacts[0].Available)
		assert.Equal(t, "Owner notes", resp.Artifacts[0].Title)
		assert.Equal(t, wantRefs, f.recorded(t, resp.ID))

		wantEncoded := artifacts.EncodeMessageRefs(wantRefs)
		for _, ch := range []struct {
			name string
			c    <-chan Event
		}{{"owner", ownerCh}, {"peer", peerCh}} {
			evt := receiveEvent(t, ch.c, ch.name)
			assert.Equal(t, wantEncoded, eventArtifacts(t, evt.Data), ch.name)
			assert.NotContains(t, string(evt.Data), "Secret title", ch.name)
			assert.NotContains(t, string(evt.Data), f.unreadable, ch.name)
		}

		// History returns the resolved chip for the sender.
		hreq := httptest.NewRequest(http.MethodGet, "/api/v1/chat/conversations/"+key+"/messages?limit=5", nil)
		hreq = hreq.WithContext(requestAuthCtx(hreq.Context(), ownerUser))
		hrr := httptest.NewRecorder()
		f.srv.handleConversationHistory(hrr, hreq, key)
		require.Equal(t, http.StatusOK, hrr.Code, hrr.Body.String())
		var h chatHistoryResponse
		require.NoError(t, json.Unmarshal(hrr.Body.Bytes(), &h))
		require.Len(t, h.MessageArtifacts[resp.ID], 1)
		assert.True(t, h.MessageArtifacts[resp.ID][0].Available)
		assert.Equal(t, "Owner notes", h.MessageArtifacts[resp.ID][0].Title)
	})

	t.Run("outsider peer triggers recipient warning and sees unavailable in history", func(t *testing.T) {
		key, err := messages.DMConversationKey("user", f.owner.ID, "user", outsider.ID)
		require.NoError(t, err)

		resp := sendDM(key, "cross-project ref", map[string]string{
			artifacts.MessageMetadataKey: refsValue(
				artifacts.MessageRef{ArtifactID: f.userOwned},
				artifacts.MessageRef{ArtifactID: f.unreadable},
			),
		})
		assert.Equal(t,
			artifactRefsWarning(1, 0)+"; "+fmt.Sprintf(artifactRefsRecipientWarning, 1, outsider.Email),
			resp.ArtifactWarning,
		)
		assert.Equal(t, []artifacts.MessageRef{{ArtifactID: f.userOwned}}, f.recorded(t, resp.ID))

		// Outsider's own history view sees the reference as unavailable with no title leak.
		hreq := httptest.NewRequest(http.MethodGet, "/api/v1/chat/conversations/"+key+"/messages?limit=5", nil)
		hreq = hreq.WithContext(requestAuthCtx(hreq.Context(), outsiderUser))
		hrr := httptest.NewRecorder()
		f.srv.handleConversationHistory(hrr, hreq, key)
		require.Equal(t, http.StatusOK, hrr.Code, hrr.Body.String())
		var h chatHistoryResponse
		require.NoError(t, json.Unmarshal(hrr.Body.Bytes(), &h))
		require.Len(t, h.MessageArtifacts[resp.ID], 1)
		assert.False(t, h.MessageArtifacts[resp.ID][0].Available)
		assert.Empty(t, h.MessageArtifacts[resp.ID][0].Title)
		assert.NotContains(t, hrr.Body.String(), "Owner notes")
	})

	t.Run("only unreadable refs drops all and emits no metadata", func(t *testing.T) {
		key, err := messages.DMConversationKey("user", f.owner.ID, "user", peerID)
		require.NoError(t, err)
		ownerCh, unsub := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
		t.Cleanup(unsub)

		resp := sendDM(key, "inaccessible only", map[string]string{
			artifacts.MessageMetadataKey: refsValue(artifacts.MessageRef{ArtifactID: f.unreadable}),
		})
		assert.Equal(t, artifactRefsWarning(1, 0), resp.ArtifactWarning)
		assert.Empty(t, resp.Artifacts)
		assert.Empty(t, f.recorded(t, resp.ID))

		evt := receiveEvent(t, ownerCh, "owner")
		assert.NotContains(t, string(evt.Data), `"metadata"`)
		assert.NotContains(t, string(evt.Data), f.unreadable)
	})

	t.Run("no artifact refs unchanged", func(t *testing.T) {
		key, err := messages.DMConversationKey("user", f.owner.ID, "user", peerID)
		require.NoError(t, err)
		ownerCh, unsub := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
		t.Cleanup(unsub)

		resp := sendDM(key, "plain hello", nil)
		assert.Empty(t, resp.ArtifactWarning)
		assert.Empty(t, resp.Artifacts)
		assert.Empty(t, f.recorded(t, resp.ID))

		evt := receiveEvent(t, ownerCh, "owner")
		assert.NotContains(t, string(evt.Data), `"metadata"`)
	})

	t.Run("record failure omits refs from live event and response", func(t *testing.T) {
		key, err := messages.DMConversationKey("user", f.owner.ID, "user", peerID)
		require.NoError(t, err)
		ownerCh, unsub := pub.Subscribe("user." + f.owner.ID + ".chat.dm")
		t.Cleanup(unsub)

		f.srv.SetArtifactStore(failingMessageRefsStore{f.st})
		t.Cleanup(func() { f.srv.SetArtifactStore(f.st) })

		resp := sendDM(key, "write fails", map[string]string{
			artifacts.MessageMetadataKey: refsValue(
				artifacts.MessageRef{ArtifactID: f.userOwned},
				artifacts.MessageRef{ArtifactID: f.unreadable},
			),
		})
		assert.Equal(t, artifactRefsWarning(1, 0), resp.ArtifactWarning)
		assert.Empty(t, resp.Artifacts)
		evt := receiveEvent(t, ownerCh, "owner")
		assert.NotContains(t, string(evt.Data), `"metadata"`)
		assert.NotContains(t, string(evt.Data), f.userOwned)
	})
}

// TestLiveChatArtifacts_HumanToHumanThread (ptone/scion#4905): a human-to-human
// topic thread (and an unreachable-default-agent topic thread) admits, records,
// publishes (including member fan-out) and returns artifact references without
// a direct-recipient warning.
func TestLiveChatArtifacts_HumanToHumanThread(t *testing.T) {
	f := newArtifactSiteFixture(t)
	wcs := newChatV2WebChatStore(t, f.srv, f.s)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)

	ctx := context.Background()
	peerID := tid("h2h-thread-peer")
	createTestUserWithProjectRole(t, f.s, peerID, "thread-peer@test.example", f.project.ID, store.ProjectRoleMember)
	ownerUser := f.ownerIdentity()

	t.Run("ordinary human thread", func(t *testing.T) {
		topicID := api.NewUUID()
		require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
			ID:        topicID,
			ProjectID: f.project.ID,
			Name:      "human-chat",
			CreatedBy: f.owner.ID,
			CreatedAt: time.Now().UTC(),
		}))
		projectCh, unsubProject := pub.Subscribe("project." + f.project.ID + ".chat.message")
		t.Cleanup(unsubProject)
		peerCh, unsubPeer := pub.Subscribe("user." + peerID + ".chat.message")
		t.Cleanup(unsubPeer)

		reqCtx := requestAuthCtx(ctx, ownerUser)
		resp, serr := f.srv.sendChatMessage(reqCtx, ownerUser, topicID, chatSendInput{
			Content: "hey @thread-peer@test.example check this",
			Metadata: map[string]string{
				artifacts.MessageMetadataKey: refsValue(
					artifacts.MessageRef{ArtifactID: f.userOwned, Seq: 1},
					artifacts.MessageRef{ArtifactID: f.unreadable},
				),
			},
		})
		require.Nil(t, serr)
		wantRefs := []artifacts.MessageRef{{ArtifactID: f.userOwned, Seq: 1}}
		assert.Equal(t, artifactRefsWarning(1, 0), resp.ArtifactWarning)
		require.Len(t, resp.Artifacts, 1)
		assert.True(t, resp.Artifacts[0].Available)
		assert.Equal(t, "Owner notes", resp.Artifacts[0].Title)
		assert.Equal(t, wantRefs, f.recorded(t, resp.ID))

		wantEncoded := artifacts.EncodeMessageRefs(wantRefs)
		projEvt := receiveEvent(t, projectCh, "project.chat.message")
		assert.Equal(t, wantEncoded, eventArtifacts(t, projEvt.Data))
		peerEvt := receiveEvent(t, peerCh, "peer.chat.message")
		assert.Equal(t, wantEncoded, eventArtifacts(t, peerEvt.Data))
	})

	t.Run("unreachable default agent override", func(t *testing.T) {
		topicID := api.NewUUID()
		require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
			ID:           topicID,
			ProjectID:    f.project.ID,
			Name:         "gone-agent-chat",
			DefaultAgent: "deleted-agent-slug",
			CreatedBy:    f.owner.ID,
			CreatedAt:    time.Now().UTC(),
		}))

		reqCtx := requestAuthCtx(ctx, ownerUser)
		resp, serr := f.srv.sendChatMessage(reqCtx, ownerUser, topicID, chatSendInput{
			Content: "are you there?",
			Metadata: map[string]string{
				artifacts.MessageMetadataKey: refsValue(
					artifacts.MessageRef{ArtifactID: f.userOwned},
					artifacts.MessageRef{ArtifactID: f.unreadable},
				),
			},
		})
		require.Nil(t, serr)
		assert.Equal(t, store.MessageDispatchFailed, resp.DispatchState)
		assert.Equal(t, artifactRefsWarning(1, 0), resp.ArtifactWarning)
		require.Len(t, resp.Artifacts, 1)
		assert.Equal(t, f.userOwned, resp.Artifacts[0].ID)
		assert.Equal(t, []artifacts.MessageRef{{ArtifactID: f.userOwned}}, f.recorded(t, resp.ID))
	})
}
