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

package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

// userSubscriptionNotification builds a StructuredMessage matching what
// pkg/hub/notifications.go (publishToBroker) sends for a user-targeted
// subscription notification: no Conversation, empty Channel, Recipient
// "user:<subscriberID>", RecipientID "<subscriberID>".
func userSubscriptionNotification(msgType, status, recipient, recipientID, body string) *messages.StructuredMessage {
	msg := messages.NewNotification("agent:"+dmTestAgentSlug, recipient, body, msgType)
	msg.SenderID = dmTestAgentID
	msg.RecipientID = recipientID
	msg.Status = status
	return msg
}

func TestPublish_UserNotification_RoutesToDMNeverChannel(t *testing.T) {
	cases := []struct {
		name      string
		msgType   string
		status    string
		recipient string
	}{
		{
			name:      "input-needed_by_user_uuid",
			msgType:   messages.TypeInputNeeded,
			status:    "WAITING_FOR_INPUT",
			recipient: "user:" + dmTestUserID,
		},
		{
			name:      "input-needed_by_email",
			msgType:   messages.TypeInputNeeded,
			status:    "WAITING_FOR_INPUT",
			recipient: "user:" + dmTestEmail,
		},
		{
			name:      "state-change_by_user_uuid",
			msgType:   messages.TypeStateChange,
			status:    "COMPLETED",
			recipient: "user:" + dmTestUserID,
		},
		{
			name:      "state-change_by_email",
			msgType:   messages.TypeStateChange,
			status:    "IDLE",
			recipient: "user:" + dmTestEmail,
		},
	}

	for _, tc := range cases {
		for _, showStateChanges := range []bool{false, true} {
			for _, withSharedContext := range []bool{false, true} {
				name := fmt.Sprintf("%s/show_state=%v/shared_ctx=%v", tc.name, showStateChanges, withSharedContext)
				t.Run(name, func(t *testing.T) {
					ctx := context.Background()
					f := newDMRouteFixture(t)

					require.NoError(t, f.store.UpdateChannelLink(ctx, &ChannelLink{
						ChannelID:        dmTestLinkedCh,
						GuildID:          testGuildID,
						ProjectID:        dmTestProjectID,
						ProjectSlug:      dmTestProjectID,
						LinkedBy:         "test",
						LinkedAt:         time.Now(),
						Active:           true,
						ShowStateChanges: showStateChanges,
					}))

					if withSharedContext {
						require.NoError(t, f.store.SetConversationContext(ctx, &ConversationContext{
							DiscordUserID: dmTestDiscordID,
							ProjectID:     dmTestProjectID,
							AgentSlug:     dmTestAgentSlug,
							LastChannelID: dmTestLinkedCh,
							LastMessageAt: time.Now(),
						}))
					}

					msg := userSubscriptionNotification(
						tc.msgType,
						tc.status,
						tc.recipient,
						dmTestUserID,
						fmt.Sprintf("notification %s %d", tc.status, time.Now().UnixNano()),
					)
					require.NoError(t, f.broker.Publish(ctx, dmTestTopic(), msg))

					assert.Equal(t, []string{dmTestDiscordID}, f.dmCreateCalls(),
						"per-user notification must open the recipient's Discord DM channel")
					assert.Equal(t, []string{f.createID}, sentChannelIDs(f.transport),
						"per-user notification must land in the DM channel and never in a shared project channel")
				})
			}
		}
	}
}

func TestPublish_UserNotification_UnmappedUserGetsNoChannelPost(t *testing.T) {
	const unmappedUserID = "33333333-3333-4333-8333-333333333333"

	for _, msgType := range []string{messages.TypeInputNeeded, messages.TypeStateChange} {
		for _, channel := range []string{"", "discord"} {
			t.Run(fmt.Sprintf("type=%s/channel=%q", msgType, channel), func(t *testing.T) {
				ctx := context.Background()
				f := newDMRouteFixture(t)

				require.NoError(t, f.store.UpdateChannelLink(ctx, &ChannelLink{
					ChannelID:        dmTestLinkedCh,
					GuildID:          testGuildID,
					ProjectID:        dmTestProjectID,
					ProjectSlug:      dmTestProjectID,
					LinkedBy:         "test",
					LinkedAt:         time.Now(),
					Active:           true,
					ShowStateChanges: true,
				}))

				status := "COMPLETED"
				if msgType == messages.TypeInputNeeded {
					status = "WAITING_FOR_INPUT"
				}
				msg := userSubscriptionNotification(
					msgType,
					status,
					"user:"+unmappedUserID,
					unmappedUserID,
					fmt.Sprintf("unmapped %s %d", status, time.Now().UnixNano()),
				)
				msg.Channel = channel

				err := f.broker.Publish(ctx, dmTestTopic(), msg)
				if channel == "" {
					require.NoError(t, err, "untargeted fan-out notification for a non-Discord user should drop cleanly")
				} else {
					require.Error(t, err, "discord-targeted notification for an unmapped user should report an error")
					assert.Contains(t, err.Error(), "no linked Discord account")
				}
				assert.Empty(t, sentChannelIDs(f.transport),
					"unmapped user notification must never fall back to a project channel")
				assert.Empty(t, f.dmCreateCalls())
			})
		}
	}
}

func TestPublish_UserNotification_OpenDMChannelFails_NeverFallsBackToChannel(t *testing.T) {
	ctx := context.Background()
	f := newDMRouteFixture(t)
	f.createErr = errors.New("cannot send messages to this user")

	require.NoError(t, f.store.UpdateChannelLink(ctx, &ChannelLink{
		ChannelID:        dmTestLinkedCh,
		GuildID:          testGuildID,
		ProjectID:        dmTestProjectID,
		ProjectSlug:      dmTestProjectID,
		LinkedBy:         "test",
		LinkedAt:         time.Now(),
		Active:           true,
		ShowStateChanges: true,
	}))

	msg := userSubscriptionNotification(
		messages.TypeInputNeeded,
		"WAITING_FOR_INPUT",
		"user:"+dmTestUserID,
		dmTestUserID,
		"Please approve the plan",
	)
	err := f.broker.Publish(ctx, dmTestTopic(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "opening Discord DM channel")
	assert.Equal(t, []string{dmTestDiscordID}, f.dmCreateCalls())
	assert.Empty(t, sentChannelIDs(f.transport), "DM open failure must never fall back to a project channel")
}

func TestPublish_ChannelWideStateCard_ObeysShowStateChangesToggle(t *testing.T) {
	for _, showStateChanges := range []bool{false, true} {
		t.Run(fmt.Sprintf("show_state_changes=%v", showStateChanges), func(t *testing.T) {
			ctx := context.Background()
			f := newDMRouteFixture(t)

			require.NoError(t, f.store.UpdateChannelLink(ctx, &ChannelLink{
				ChannelID:        dmTestLinkedCh,
				GuildID:          testGuildID,
				ProjectID:        dmTestProjectID,
				ProjectSlug:      dmTestProjectID,
				LinkedBy:         "test",
				LinkedAt:         time.Now(),
				Active:           true,
				ShowStateChanges: showStateChanges,
			}))

			msg := &messages.StructuredMessage{
				Version: messages.Version,
				Sender:  "agent:" + dmTestAgentSlug,
				Status:  "IDLE",
				Msg:     fmt.Sprintf("channel-wide idle %d", time.Now().UnixNano()),
				Type:    messages.TypeStateChange,
			}

			topic := projectkeys.AgentTopic(dmTestProjectID, dmTestAgentSlug)
			require.NoError(t, f.broker.Publish(ctx, topic, msg))

			if showStateChanges {
				assert.Equal(t, []string{dmTestLinkedCh}, sentChannelIDs(f.transport),
					"channel-wide state card should post when ShowStateChanges is enabled")
			} else {
				assert.Empty(t, sentChannelIDs(f.transport),
					"channel-wide state card must be suppressed when ShowStateChanges is disabled")
			}
			assert.Empty(t, f.dmCreateCalls(), "channel-wide state card must not open a user DM")
		})
	}
}

func TestPublish_UserNotification_InputNeeded_ReplyFromDM(t *testing.T) {
	ctx := context.Background()
	const dmChannelID = "400000000000000099"

	session, err := discordgo.New("Bot test-token")
	require.NoError(t, err)
	rt := &askUserTransport{}
	session.Client = &http.Client{Transport: rt}
	session.MaxRestRetries = 0
	session.ShouldRetryOnRateLimit = false
	_ = session.State.GuildAdd(&discordgo.Guild{ID: testGuildID})
	_ = session.State.ChannelAdd(&discordgo.Channel{ID: dmTestLinkedCh, GuildID: testGuildID, Type: discordgo.ChannelTypeGuildText})
	_ = session.State.ChannelAdd(&discordgo.Channel{ID: dmChannelID, Type: discordgo.ChannelTypeDM})

	b := testBroker(session)
	b.log = discardLogger()
	b.store = newTestBrokerStore(t)
	b.hubClient = &askUserHubClient{
		projects: []ProjectOption{{ID: dmTestProjectID, Slug: dmTestProjectID}},
	}
	b.createDMChannel = func(discordUserID string) (string, error) {
		assert.Equal(t, dmTestDiscordID, discordUserID)
		return dmChannelID, nil
	}

	require.NoError(t, b.store.CreateChannelLink(ctx, &ChannelLink{
		ChannelID:        dmTestLinkedCh,
		GuildID:          testGuildID,
		ProjectID:        dmTestProjectID,
		ProjectSlug:      dmTestProjectID,
		LinkedBy:         "test",
		LinkedAt:         time.Now(),
		Active:           true,
		ShowStateChanges: false,
	}))
	require.NoError(t, b.store.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   dmTestDiscordID,
		DiscordUsername: "alice",
		ScionUserID:     dmTestUserID,
		ScionEmail:      dmTestEmail,
		LinkedAt:        time.Now(),
	}))

	var mu sync.Mutex
	var delivered []deliveredAnswer
	deliver := func(topic string, msg *messages.StructuredMessage) *hubError {
		mu.Lock()
		defer mu.Unlock()
		delivered = append(delivered, deliveredAnswer{topic: topic, msg: msg})
		return nil
	}

	// Publish a per-user waiting-for-input notification (no Conversation, empty Channel).
	notif := userSubscriptionNotification(
		messages.TypeInputNeeded,
		"WAITING_FOR_INPUT",
		"user:"+dmTestUserID,
		dmTestUserID,
		"Which branch should I deploy?",
	)
	require.NoError(t, b.Publish(ctx, dmTestTopic(), notif))

	assert.Equal(t, 0, rt.channelPosts(dmTestLinkedCh),
		"waiting-for-input notification must not be posted to the linked project channel")
	assert.Equal(t, 1, rt.channelPosts(dmChannelID),
		"waiting-for-input notification must be posted to the user's DM channel")

	ids := rt.postedCustomIDs(t, dmChannelID)
	require.Len(t, ids, 2, "DM card should have Reply and Dismiss buttons")
	require.True(t, strings.HasPrefix(ids[0], "ask:reply:"), "unexpected custom_id %q", ids[0])
	requestID := strings.TrimPrefix(ids[0], "ask:reply:")

	pending, err := b.store.GetPendingAskUser(ctx, requestID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, dmChannelID, pending.ChannelID)
	assert.Equal(t, dmTestAgentSlug, pending.AgentSlug)
	assert.Equal(t, dmTestProjectID, pending.ProjectID)

	// In a Discord DM, Interaction.Member is nil and Interaction.User carries the sender.
	// Clicking the Reply button opens the ask-user modal.
	h := NewCallbackHandler(b.store, b.session, b.hubClient, deliver, discardLogger())
	replyClick := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-reply-1",
		Token:     "tok-reply-1",
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: dmChannelID,
		User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
		Data:      discordgo.MessageComponentInteractionData{CustomID: ids[0]},
	}}
	h.Dispatch(b.session, replyClick, ids[0], nil)

	modalSubmit := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-modal-1",
		AppID:     "app-1",
		Token:     "tok-modal-1",
		Type:      discordgo.InteractionModalSubmit,
		ChannelID: dmChannelID,
		User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
		Data: discordgo.ModalSubmitInteractionData{
			CustomID: "ask:modal:" + requestID,
			Components: []discordgo.MessageComponent{
				&discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					&discordgo.TextInput{CustomID: "response", Value: "release/2.0"},
				}},
			},
		},
	}}
	HandleModalSubmit(b.session, modalSubmit, b.store, b.hubClient, deliver, discardLogger())

	require.Len(t, delivered, 1, "replying from the DM should deliver the answer to the agent")
	got := delivered[0]
	assert.Equal(t, projectkeys.AgentTopic(dmTestProjectID, dmTestAgentSlug), got.topic)
	assert.Equal(t, "user:"+dmTestEmail, got.msg.Sender)
	assert.Equal(t, "agent:"+dmTestAgentSlug, got.msg.Recipient)
	assert.Equal(t, "release/2.0", got.msg.Msg)
	assert.Equal(t, dmChannelID, got.msg.Metadata["discord_channel_id"])
	assert.Equal(t, requestID, got.msg.Metadata["ask_request_id"])

	pending, err = b.store.GetPendingAskUser(ctx, requestID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.True(t, pending.Responded, "pending ask-user should be marked responded after DM reply")
}

// failingUserMappingStore wraps a Store and returns a fixed error from
// user-mapping lookups to simulate transient database failures.
type failingUserMappingStore struct {
	Store
	err error
}

func (s *failingUserMappingStore) GetUserMappingByEmail(_ context.Context, _ string) (*DiscordUserMapping, error) {
	return nil, s.err
}

func (s *failingUserMappingStore) GetUserMappingByScionUserID(_ context.Context, _ string) (*DiscordUserMapping, error) {
	return nil, s.err
}

func TestPublish_UserNotification_DMReply_DirectConversationAndFollowUp(t *testing.T) {
	for _, replyVia := range []string{"modal", "choice"} {
		t.Run(replyVia, func(t *testing.T) {
			ctx := context.Background()
			const dmChannelID = "400000000000000099"

			var capturedMu sync.Mutex
			var captured []inboundPayload
			hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/broker/inbound" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				body, _ := io.ReadAll(r.Body)
				var p inboundPayload
				if err := json.Unmarshal(body, &p); err == nil {
					capturedMu.Lock()
					captured = append(captured, p)
					capturedMu.Unlock()
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer hubSrv.Close()

			session, err := discordgo.New("Bot test-token")
			require.NoError(t, err)
			rt := &askUserTransport{}
			session.Client = &http.Client{Transport: rt}
			session.MaxRestRetries = 0
			session.ShouldRetryOnRateLimit = false
			_ = session.State.GuildAdd(&discordgo.Guild{ID: testGuildID})
			_ = session.State.ChannelAdd(&discordgo.Channel{ID: dmTestLinkedCh, GuildID: testGuildID, Type: discordgo.ChannelTypeGuildText})
			_ = session.State.ChannelAdd(&discordgo.Channel{ID: dmChannelID, Type: discordgo.ChannelTypeDM})

			b := testBroker(session)
			b.log = discardLogger()
			b.store = newTestBrokerStore(t)
			b.hubURL = hubSrv.URL
			b.hubInboundConversation = true
			b.httpClient = hubSrv.Client()
			b.hubClient = &askUserHubClient{
				projects: []ProjectOption{{ID: dmTestProjectID, Slug: dmTestProjectID}},
			}
			b.createDMChannel = func(discordUserID string) (string, error) {
				assert.Equal(t, dmTestDiscordID, discordUserID)
				return dmChannelID, nil
			}

			require.NoError(t, b.store.CreateChannelLink(ctx, &ChannelLink{
				ChannelID:        dmTestLinkedCh,
				GuildID:          testGuildID,
				ProjectID:        dmTestProjectID,
				ProjectSlug:      dmTestProjectID,
				LinkedBy:         "test",
				LinkedAt:         time.Now(),
				Active:           true,
				ShowStateChanges: false,
			}))
			require.NoError(t, b.store.CreateUserMapping(ctx, &DiscordUserMapping{
				DiscordUserID:   dmTestDiscordID,
				DiscordUsername: "alice",
				ScionUserID:     dmTestUserID,
				ScionEmail:      dmTestEmail,
				LinkedAt:        time.Now(),
			}))
			// Prior guild-channel conversation context for the same user and agent.
			require.NoError(t, b.store.SetConversationContext(ctx, &ConversationContext{
				DiscordUserID: dmTestDiscordID,
				ProjectID:     dmTestProjectID,
				AgentSlug:     dmTestAgentSlug,
				LastChannelID: dmTestLinkedCh,
				LastMessageAt: time.Now().Add(-time.Minute),
			}))

			notif := userSubscriptionNotification(
				messages.TypeInputNeeded,
				"WAITING_FOR_INPUT",
				"user:"+dmTestUserID,
				dmTestUserID,
				"Proceed with deploy?",
			)
			if replyVia == "choice" {
				notif.Metadata = map[string]string{"choices": `["yes","no"]`}
			}
			require.NoError(t, b.Publish(ctx, dmTestTopic(), notif))

			ids := rt.postedCustomIDs(t, dmChannelID)
			require.Len(t, ids, 2)

			if replyVia == "choice" {
				h := NewCallbackHandler(b.store, b.session, b.hubClient, b.deliverInbound, discardLogger())
				click := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
					ID:        "int-choice-1",
					AppID:     "app-1",
					Token:     "tok-choice-1",
					Type:      discordgo.InteractionMessageComponent,
					ChannelID: dmChannelID,
					User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
					Data:      discordgo.MessageComponentInteractionData{CustomID: ids[0]},
				}}
				h.Dispatch(b.session, click, ids[0], nil)
			} else {
				requestID := strings.TrimPrefix(ids[0], "ask:reply:")
				modalSubmit := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
					ID:        "int-modal-dm",
					AppID:     "app-1",
					Token:     "tok-modal-dm",
					Type:      discordgo.InteractionModalSubmit,
					ChannelID: dmChannelID,
					User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
					Data: discordgo.ModalSubmitInteractionData{
						CustomID: "ask:modal:" + requestID,
						Components: []discordgo.MessageComponent{
							&discordgo.ActionsRow{Components: []discordgo.MessageComponent{
								&discordgo.TextInput{CustomID: "response", Value: "yes, proceed"},
							}},
						},
					},
				}}
				HandleModalSubmit(b.session, modalSubmit, b.store, b.hubClient, b.deliverInbound, discardLogger())
			}

			capturedMu.Lock()
			require.Len(t, captured, 1, "DM reply must be delivered to /api/v1/broker/inbound")
			got := captured[0]
			capturedMu.Unlock()

			assert.Equal(t, "discord", got.Surface)
			assert.Empty(t, got.ExternalRef, "DM reply must omit external_ref for 1:1 direct conversation addressing")
			assert.Empty(t, got.LegacyRef, "DM reply must omit legacy_ref for 1:1 direct conversation addressing")

			// Follow-up direct message from the agent must land in the DM channel,
			// not the prior guild channel stored in ConversationContext.
			followUp := directMessage(t, dmTestEmail, dmTestUserID)
			require.NoError(t, b.Publish(ctx, dmTestTopic(), followUp))

			assert.Equal(t, 0, rt.channelPosts(dmTestLinkedCh),
				"follow-up direct reply must not land in the shared guild channel")
			assert.Equal(t, 2, rt.channelPosts(dmChannelID),
				"follow-up direct reply must land in the user's DM channel")
		})
	}
}

func TestAskUser_ChannelAndDMRecipientBinding(t *testing.T) {
	ctx := context.Background()
	const dmChannelID = "400000000000000088"
	const otherChannelID = "777777777777777777"
	const otherDiscordID = "888888888888888888"

	session, err := discordgo.New("Bot test-token")
	require.NoError(t, err)
	rt := &askUserTransport{}
	session.Client = &http.Client{Transport: rt}
	session.MaxRestRetries = 0
	session.ShouldRetryOnRateLimit = false
	_ = session.State.ChannelAdd(&discordgo.Channel{ID: dmChannelID, Type: discordgo.ChannelTypeDM})

	b := testBroker(session)
	b.log = discardLogger()
	b.store = newTestBrokerStore(t)
	b.hubClient = &askUserHubClient{
		projects: []ProjectOption{{ID: dmTestProjectID, Slug: dmTestProjectID}},
	}
	b.createDMChannel = func(discordUserID string) (string, error) {
		return dmChannelID, nil
	}

	require.NoError(t, b.store.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   dmTestDiscordID,
		DiscordUsername: "alice",
		ScionUserID:     dmTestUserID,
		ScionEmail:      dmTestEmail,
		LinkedAt:        time.Now(),
	}))
	require.NoError(t, b.store.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   otherDiscordID,
		DiscordUsername: "bob",
		ScionUserID:     "33333333-3333-4333-8333-333333333333",
		ScionEmail:      "bob@example.com",
		LinkedAt:        time.Now(),
	}))

	var mu sync.Mutex
	var delivered []deliveredAnswer
	deliver := func(topic string, msg *messages.StructuredMessage) *hubError {
		mu.Lock()
		defer mu.Unlock()
		delivered = append(delivered, deliveredAnswer{topic: topic, msg: msg})
		return nil
	}

	// Publish a free-text input-needed notification to Alice's DM.
	notif := userSubscriptionNotification(
		messages.TypeInputNeeded,
		"WAITING_FOR_INPUT",
		"user:"+dmTestUserID,
		dmTestUserID,
		"Which target?",
	)
	require.NoError(t, b.Publish(ctx, dmTestTopic(), notif))
	ids := rt.postedCustomIDs(t, dmChannelID)
	require.Len(t, ids, 2)
	requestID := strings.TrimPrefix(ids[0], "ask:reply:")

	h := NewCallbackHandler(b.store, b.session, b.hubClient, deliver, discardLogger())

	// Wrong channel (even by Alice) must be rejected for modal submit and dismiss.
	HandleModalSubmit(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-bad-ch",
		AppID:     "app-1",
		Token:     "tok-bad-ch",
		Type:      discordgo.InteractionModalSubmit,
		ChannelID: otherChannelID,
		User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
		Data: discordgo.ModalSubmitInteractionData{
			CustomID: "ask:modal:" + requestID,
			Components: []discordgo.MessageComponent{
				&discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					&discordgo.TextInput{CustomID: "response", Value: "wrong channel"},
				}},
			},
		},
	}}, b.store, b.hubClient, deliver, discardLogger())
	assert.Empty(t, delivered, "modal submit from another channel must be rejected")

	h.Dispatch(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-bad-ch-dismiss",
		AppID:     "app-1",
		Token:     "tok-bad-ch-dismiss",
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: otherChannelID,
		User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
		Data:      discordgo.MessageComponentInteractionData{CustomID: ids[1]},
	}}, ids[1], nil)
	pending, err := b.store.GetPendingAskUser(ctx, requestID)
	require.NoError(t, err)
	assert.False(t, pending.Responded, "dismiss from another channel must not mark request responded")

	// Wrong user (Bob, even with matching ChannelID) must be rejected for modal submit, reply, and dismiss.
	HandleModalSubmit(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-bad-user",
		AppID:     "app-1",
		Token:     "tok-bad-user",
		Type:      discordgo.InteractionModalSubmit,
		ChannelID: dmChannelID,
		User:      &discordgo.User{ID: otherDiscordID, Username: "bob"},
		Data: discordgo.ModalSubmitInteractionData{
			CustomID: "ask:modal:" + requestID,
			Components: []discordgo.MessageComponent{
				&discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					&discordgo.TextInput{CustomID: "response", Value: "from bob"},
				}},
			},
		},
	}}, b.store, b.hubClient, deliver, discardLogger())
	assert.Empty(t, delivered, "DM modal submit from another user must be rejected")

	h.Dispatch(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-bad-user-dismiss",
		AppID:     "app-1",
		Token:     "tok-bad-user-dismiss",
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: dmChannelID,
		User:      &discordgo.User{ID: otherDiscordID, Username: "bob"},
		Data:      discordgo.MessageComponentInteractionData{CustomID: ids[1]},
	}}, ids[1], nil)
	pending, err = b.store.GetPendingAskUser(ctx, requestID)
	require.NoError(t, err)
	assert.False(t, pending.Responded, "DM dismiss from another user must not mark request responded")

	// Publish a choice-based input-needed notification to Alice's DM and verify
	// wrong channel and wrong user are rejected on handleAskOption too.
	choiceNotif := userSubscriptionNotification(
		messages.TypeInputNeeded,
		"WAITING_FOR_INPUT",
		"user:"+dmTestUserID,
		dmTestUserID,
		"Pick one?",
	)
	choiceNotif.Metadata = map[string]string{"choices": `["alpha","beta"]`}
	require.NoError(t, b.Publish(ctx, dmTestTopic(), choiceNotif))
	allIDs := rt.postedCustomIDs(t, dmChannelID)
	require.Len(t, allIDs, 4)
	choiceCustomID := allIDs[2]

	h.Dispatch(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-opt-bad-user",
		AppID:     "app-1",
		Token:     "tok-opt-bad-user",
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: dmChannelID,
		User:      &discordgo.User{ID: otherDiscordID, Username: "bob"},
		Data:      discordgo.MessageComponentInteractionData{CustomID: choiceCustomID},
	}}, choiceCustomID, nil)
	assert.Empty(t, delivered, "DM choice click from another user must be rejected")

	h.Dispatch(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-opt-bad-ch",
		AppID:     "app-1",
		Token:     "tok-opt-bad-ch",
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: otherChannelID,
		User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
		Data:      discordgo.MessageComponentInteractionData{CustomID: choiceCustomID},
	}}, choiceCustomID, nil)
	assert.Empty(t, delivered, "DM choice click from another channel must be rejected")

	// Intended recipient in the originating DM channel succeeds.
	h.Dispatch(b.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:        "int-opt-ok",
		AppID:     "app-1",
		Token:     "tok-opt-ok",
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: dmChannelID,
		User:      &discordgo.User{ID: dmTestDiscordID, Username: "alice"},
		Data:      discordgo.MessageComponentInteractionData{CustomID: choiceCustomID},
	}}, choiceCustomID, nil)
	require.Len(t, delivered, 1, "DM choice click from the intended recipient in the originating DM must succeed")
	assert.Equal(t, "alpha", delivered[0].msg.Msg)
}

func TestPublish_UserNotification_StoreErrorPropagated(t *testing.T) {
	ctx := context.Background()
	f := newDMRouteFixture(t)
	f.broker.store = &failingUserMappingStore{
		Store: f.store,
		err:   errors.New("sqlite busy"),
	}

	msg := userSubscriptionNotification(
		messages.TypeInputNeeded,
		"WAITING_FOR_INPUT",
		"user:"+dmTestUserID,
		dmTestUserID,
		"Store failure test",
	)
	err := f.broker.Publish(ctx, dmTestTopic(), msg)
	require.Error(t, err, "transient store lookup error must not be silently dropped as an unlinked user")
	assert.Contains(t, err.Error(), "sqlite busy")
	assert.Empty(t, sentChannelIDs(f.transport), "store error must never fall back to any channel")
	assert.Empty(t, f.dmCreateCalls())
}

func TestLookupRecipientMapping_PrefersScionUserIDOverEmail(t *testing.T) {
	ctx := context.Background()
	f := newDMRouteFixture(t)
	const otherDiscordID = "999999999999999999"
	require.NoError(t, f.store.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   otherDiscordID,
		DiscordUsername: "bob",
		ScionUserID:     "33333333-3333-4333-8333-333333333333",
		ScionEmail:      "bob@example.com",
		LinkedAt:        time.Now(),
	}))

	// Recipient carries Bob's email string, while authoritative RecipientID is Alice's UUID.
	msg := userSubscriptionNotification(
		messages.TypeInputNeeded,
		"WAITING_FOR_INPUT",
		"user:bob@example.com",
		dmTestUserID,
		"Authoritative user ID lookup test",
	)
	require.NoError(t, f.broker.Publish(ctx, dmTestTopic(), msg))

	assert.Equal(t, []string{dmTestDiscordID}, f.dmCreateCalls(),
		"lookupRecipientMapping must resolve by authoritative ScionUserID before email")
	assert.Equal(t, []string{f.createID}, sentChannelIDs(f.transport))
}
