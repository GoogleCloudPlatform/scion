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
	"errors"
	"fmt"
	"net/http"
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
