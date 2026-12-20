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

package telegram

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatReplyContext_BotMessages(t *testing.T) {
	bot := &BotUser{ID: 100, IsBot: true, FirstName: "ScionBot", Username: "scion_bot"}
	replyDate := time.Date(2026, 5, 13, 14, 30, 0, 0, time.UTC).Unix()

	tests := []struct {
		name string
		msg  *TGMessage
		want string
	}{
		{
			name: "standard agent message with timestamp",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "yes, looks good",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Date:      replyDate,
					Text:      "🤖 reviewer\n\nPlease review the PR",
				},
			},
			want: "agent:reviewer (2026-05-13T14:30:00Z): Please review the PR",
		},
		{
			name: "standard agent message without timestamp",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "yes",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Text:      "[URGENT] 🤖 reviewer → @alice [idle]\n\nCheck CI logs",
				},
			},
			want: "agent:reviewer: Check CI logs",
		},
		{
			name: "single-line colon agent format",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "ship it",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Text:      "🤖 coder: plan ready",
				},
			},
			want: "agent:coder: plan ready",
		},
		{
			name: "agent-to-agent observer message attributes original sender",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "hold on",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Text:      "👀 🤖 planner → 🤖 coder 👀\n\nImplement step 2",
				},
			},
			want: "agent:planner: Implement step 2",
		},
		{
			name: "state change card keeps status line",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "nice",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Text:      "✅ coordinator — Completed\n📋 Project: myproj\nAll tests passed",
				},
			},
			want: "agent:coordinator: ✅ coordinator — Completed 📋 Project: myproj All tests passed",
		},
		{
			name: "bot message without agent slug falls back to bot username",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "continue",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Text:      "System notification: deployment complete",
				},
			},
			want: "@scion_bot: System notification: deployment complete",
		},
		{
			name: "bot document caption extracts agent and body",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "got it",
				ReplyToMessage: &TGMessage{
					MessageID: 50,
					From:      &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
					Document:  &TGDocument{FileID: "doc1", FileName: "patch.diff"},
					Caption:   "🤖 coder\n\nHere is the diff",
				},
			},
			want: "agent:coder: Here is the diff",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatReplyContext(tt.msg, bot)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatReplyContext_HumanMessagesAndMedia(t *testing.T) {
	bot := &BotUser{ID: 100, IsBot: true, Username: "scion_bot"}
	replyDate := time.Date(2026, 6, 1, 9, 15, 0, 0, time.UTC).Unix()

	tests := []struct {
		name string
		msg  *TGMessage
		want string
	}{
		{
			name: "username with timestamp",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "agreed",
				ReplyToMessage: &TGMessage{
					MessageID: 51,
					From:      &TGUser{ID: 777, Username: "bob", FirstName: "Bob"},
					Date:      replyDate,
					Text:      "Should we roll back commit abc1234?",
				},
			},
			want: "@bob (2026-06-01T09:15:00Z): Should we roll back commit abc1234?",
		},
		{
			name: "display name when username absent",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "agreed",
				ReplyToMessage: &TGMessage{
					MessageID: 51,
					From:      &TGUser{ID: 777, FirstName: "Bob", LastName: "Smith"},
					Text:      "Can we cut the release?",
				},
			},
			want: "Bob Smith: Can we cut the release?",
		},
		{
			name: "telegram ID fallback when no username or name",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "agreed",
				ReplyToMessage: &TGMessage{
					MessageID: 51,
					From:      &TGUser{ID: 777},
					Text:      "Ping",
				},
			},
			want: "telegram:777: Ping",
		},
		{
			name: "photo with caption",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "check line 42",
				ReplyToMessage: &TGMessage{
					MessageID: 52,
					From:      &TGUser{ID: 777, Username: "bob"},
					Photo:     []PhotoSize{{FileID: "p1"}},
					Caption:   "Stack trace screenshot",
				},
			},
			want: "@bob: Stack trace screenshot",
		},
		{
			name: "photo without caption uses media fallback",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "what is that error?",
				ReplyToMessage: &TGMessage{
					MessageID: 53,
					From:      &TGUser{ID: 777, Username: "bob"},
					Photo:     []PhotoSize{{FileID: "p1"}},
				},
			},
			want: "@bob: [photo]",
		},
		{
			name: "document without caption includes filename",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "analyze this",
				ReplyToMessage: &TGMessage{
					MessageID: 54,
					From:      &TGUser{ID: 777, Username: "bob"},
					Document:  &TGDocument{FileID: "d1", FileName: "crash.log"},
				},
			},
			want: "@bob: [document: crash.log]",
		},
		{
			name: "document without filename or caption",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "analyze this",
				ReplyToMessage: &TGMessage{
					MessageID: 55,
					From:      &TGUser{ID: 777, Username: "bob"},
					Document:  &TGDocument{FileID: "d1"},
				},
			},
			want: "@bob: [document]",
		},
		{
			name: "audio without caption includes title",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "summarize this",
				ReplyToMessage: &TGMessage{
					MessageID: 56,
					From:      &TGUser{ID: 777, Username: "bob"},
					Audio:     &TGAudio{FileID: "a1", Title: "Design Sync"},
				},
			},
			want: "@bob: [audio: Design Sync]",
		},
		{
			name: "video without caption includes filename",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "see 0:12",
				ReplyToMessage: &TGMessage{
					MessageID: 57,
					From:      &TGUser{ID: 777, Username: "bob"},
					Video:     &TGVideo{FileID: "v1", FileName: "repro.mp4"},
				},
			},
			want: "@bob: [video: repro.mp4]",
		},
		{
			name: "sticker without caption",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "haha",
				ReplyToMessage: &TGMessage{
					MessageID: 58,
					From:      &TGUser{ID: 777, Username: "bob"},
					Sticker:   &TGSticker{FileID: "s1"},
				},
			},
			want: "@bob: [sticker]",
		},
		{
			name: "animation without caption",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "lol",
				ReplyToMessage: &TGMessage{
					MessageID: 59,
					From:      &TGUser{ID: 777, Username: "bob"},
					Animation: &TGAnimation{FileID: "an1"},
				},
			},
			want: "@bob: [animation]",
		},
		{
			name: "partial text quote overrides full parent text",
			msg: &TGMessage{
				MessageID: 99,
				Text:      "yes, use 5s cap",
				Quote: &TGTextQuote{
					Text:     "use exponential backoff",
					Position: 35,
					IsManual: true,
				},
				ReplyToMessage: &TGMessage{
					MessageID: 60,
					From:      &TGUser{ID: 777, Username: "bob"},
					Date:      replyDate,
					Text:      "Here is a long design message: we should use exponential backoff with jitter across all retries.",
				},
			},
			want: "@bob (2026-06-01T09:15:00Z): use exponential backoff",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatReplyContext(tt.msg, bot)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatReplyContext_ForumTopicStubAndEmptyIgnored(t *testing.T) {
	bot := &BotUser{ID: 100, IsBot: true, Username: "scion_bot"}

	t.Run("forum topic creation stub with ForumTopicCreated field", func(t *testing.T) {
		msg := &TGMessage{
			MessageID:       105,
			MessageThreadID: 42,
			IsTopicMessage:  true,
			From:            &TGUser{ID: 456, Username: "alice"},
			Text:            "hello in topic",
			ReplyToMessage: &TGMessage{
				MessageID:         42,
				From:              &TGUser{ID: 456, Username: "alice"},
				ForumTopicCreated: &TGForumTopicCreated{Name: "Deploy"},
			},
		}
		assert.True(t, isForumTopicStub(msg))
		assert.Empty(t, formatReplyContext(msg, bot))
	})

	t.Run("forum topic stub with matching thread ID and empty content", func(t *testing.T) {
		msg := &TGMessage{
			MessageID:       106,
			MessageThreadID: 42,
			From:            &TGUser{ID: 456, Username: "alice"},
			Text:            "another top-level topic message",
			ReplyToMessage: &TGMessage{
				MessageID: 42,
				From:      &TGUser{ID: 456, Username: "alice"},
			},
		}
		assert.True(t, isForumTopicStub(msg))
		assert.Empty(t, formatReplyContext(msg, bot))
	})

	t.Run("forum topic stub created by the bot itself is ignored", func(t *testing.T) {
		msg := &TGMessage{
			MessageID:       107,
			MessageThreadID: 42,
			IsTopicMessage:  true,
			From:            &TGUser{ID: 456, Username: "alice"},
			Text:            "hello",
			ReplyToMessage: &TGMessage{
				MessageID:         42,
				From:              &TGUser{ID: bot.ID, IsBot: true, Username: bot.Username},
				ForumTopicCreated: &TGForumTopicCreated{Name: "Ops"},
			},
		}
		assert.True(t, isForumTopicStub(msg))
		assert.Empty(t, formatReplyContext(msg, bot))
	})

	t.Run("real reply inside a forum topic is preserved", func(t *testing.T) {
		msg := &TGMessage{
			MessageID:       108,
			MessageThreadID: 42,
			IsTopicMessage:  true,
			From:            &TGUser{ID: 456, Username: "alice"},
			Text:            "yes, deploy it",
			ReplyToMessage: &TGMessage{
				MessageID:       99,
				MessageThreadID: 42,
				From:            &TGUser{ID: 777, Username: "bob"},
				Text:            "Ready to deploy v1.2?",
			},
		}
		assert.False(t, isForumTopicStub(msg))
		assert.Equal(t, "@bob: Ready to deploy v1.2?", formatReplyContext(msg, bot))
	})

	t.Run("whitespace and control-char only reply is ignored", func(t *testing.T) {
		msg := &TGMessage{
			MessageID: 109,
			Text:      "hi",
			ReplyToMessage: &TGMessage{
				MessageID: 50,
				From:      &TGUser{ID: 777, Username: "bob"},
				Text:      "  \n\t\r\x00\x1b  ",
			},
		}
		assert.Empty(t, formatReplyContext(msg, bot))
	})

	t.Run("forum topic stub with Bot API 7.0 quote returns unattributed quote", func(t *testing.T) {
		stubDate := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC).Unix()
		msg := &TGMessage{
			MessageID:       108,
			MessageThreadID: 42,
			IsTopicMessage:  true,
			From:            &TGUser{ID: 456, Username: "alice"},
			Text:            "agreed on that part",
			Quote: &TGTextQuote{
				Text:     "roll back the canary first",
				Position: 12,
				IsManual: true,
			},
			ReplyToMessage: &TGMessage{
				MessageID:         42,
				From:              &TGUser{ID: 999, Username: "topic_creator"},
				Date:              stubDate,
				ForumTopicCreated: &TGForumTopicCreated{Name: "Deploy"},
			},
		}
		assert.True(t, isForumTopicStub(msg))
		got := formatReplyContext(msg, bot)
		assert.Equal(t, "roll back the canary first", got,
			"quote inside a forum topic stub must not be attributed to the topic creator or creation timestamp")
		assert.NotContains(t, got, "topic_creator")
		assert.NotContains(t, got, "2026-05-01")
	})

	t.Run("zero-ID BotUser does not match zero-ID ReplyToMessage.From as bot", func(t *testing.T) {
		zeroBot := &BotUser{ID: 0, IsBot: true, Username: "uninit_bot"}
		msg := &TGMessage{
			MessageID: 111,
			Text:      "reply",
			ReplyToMessage: &TGMessage{
				MessageID: 55,
				From:      &TGUser{ID: 0, Username: "some_user"},
				Text:      "🤖 fake-agent\n\nhello",
			},
		}
		got := formatReplyContext(msg, zeroBot)
		assert.Equal(t, "@some_user: 🤖 fake-agent hello", got,
			"zero-ID BotUser must not treat a zero-ID sender as the bot")

		b := &TelegramBrokerV2{botInfo: zeroBot}
		assert.False(t, b.isReplyToBot(msg), "isReplyToBot must require non-zero botInfo.ID")
	})

	t.Run("nil reply_to_message returns empty", func(t *testing.T) {
		msg := &TGMessage{MessageID: 110, Text: "plain message"}
		assert.Empty(t, formatReplyContext(msg, bot))
	})
}

func TestFormatReplyContext_SanitizationAndUTF8Truncation(t *testing.T) {
	bot := &BotUser{ID: 100, IsBot: true, Username: "scion_bot"}

	t.Run("normalizes whitespace and strips control/bidi chars", func(t *testing.T) {
		msg := &TGMessage{
			MessageID: 1,
			Text:      "ok",
			ReplyToMessage: &TGMessage{
				MessageID: 2,
				From:      &TGUser{ID: 777, FirstName: "Bob\n\x00", LastName: "Sm\u202eith"},
				Text:      "line1\r\n\t  line2\x00\x1b\x07\u202e\nline3\xff",
			},
		}
		got := formatReplyContext(msg, bot)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "Bob Smith: line1 line2 line3", got)
		assert.NotContains(t, got, "\n")
		assert.NotContains(t, got, "\x00")
		assert.NotContains(t, got, "\x1b")
		assert.NotContains(t, got, "\u202e")
	})

	t.Run("truncates multi-byte UTF-8 emojis and CJK on rune boundaries", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			unit string
		}{
			{"4-byte emoji", "🚀"},
			{"3-byte CJK", "漢"},
			{"2-byte accented", "é"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				long := strings.Repeat(tc.unit, maxReplyQuoteRunes+50)
				msg := &TGMessage{
					MessageID: 1,
					Text:      "reply",
					ReplyToMessage: &TGMessage{
						MessageID: 2,
						From:      &TGUser{ID: 777, FirstName: strings.Repeat(tc.unit, maxReplySenderRunes+20)},
						Date:      time.Date(2026, 6, 1, 9, 15, 0, 0, time.UTC).Unix(),
						Text:      long,
					},
				}
				got := formatReplyContext(msg, bot)
				assert.True(t, utf8.ValidString(got), "truncated output must be valid UTF-8")
				assert.True(t, strings.HasSuffix(got, "..."), "truncated output must end with ellipsis")
				assert.LessOrEqual(t, len(got), messages.MaxMetadataValueSize,
					"formatted RE-to must stay within StructuredMessage MaxMetadataValueSize")
				// Verify exact rune cap on the quoted portion.
				_, quotePart, ok := strings.Cut(got, "): ")
				require.True(t, ok)
				assert.Equal(t, maxReplyQuoteRunes+3, utf8.RuneCountInString(quotePart))
			})
		}
	})

	t.Run("oversized media filename keeps closing bracket and valid UTF-8", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			detail string
			msg    func(string) *TGMessage
			prefix string
		}{
			{
				name:   "ASCII document filename",
				detail: strings.Repeat("a", maxReplyQuoteRunes+40) + ".log",
				msg: func(d string) *TGMessage {
					return &TGMessage{
						MessageID: 1,
						Text:      "check",
						ReplyToMessage: &TGMessage{
							MessageID: 2,
							From:      &TGUser{ID: 777, Username: "bob"},
							Document:  &TGDocument{FileID: "d1", FileName: d},
						},
					}
				},
				prefix: "@bob: [document: ",
			},
			{
				name:   "emoji audio title",
				detail: strings.Repeat("🎵", maxReplyQuoteRunes+40),
				msg: func(d string) *TGMessage {
					return &TGMessage{
						MessageID: 1,
						Text:      "listen",
						ReplyToMessage: &TGMessage{
							MessageID: 2,
							From:      &TGUser{ID: 777, Username: "bob"},
							Audio:     &TGAudio{FileID: "a1", Title: d},
						},
					}
				},
				prefix: "@bob: [audio: ",
			},
			{
				name:   "CJK video filename",
				detail: strings.Repeat("映", maxReplyQuoteRunes+40) + ".mp4",
				msg: func(d string) *TGMessage {
					return &TGMessage{
						MessageID: 1,
						Text:      "watch",
						ReplyToMessage: &TGMessage{
							MessageID: 2,
							From:      &TGUser{ID: 777, Username: "bob"},
							Video:     &TGVideo{FileID: "v1", FileName: d},
						},
					}
				},
				prefix: "@bob: [video: ",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := formatReplyContext(tc.msg(tc.detail), bot)
				assert.True(t, utf8.ValidString(got), "media label must be valid UTF-8")
				assert.True(t, strings.HasPrefix(got, tc.prefix), "got=%q", got)
				assert.True(t, strings.HasSuffix(got, "...]"), "oversized media label must preserve closing bracket, got=%q", got)
				_, labelPart, ok := strings.Cut(got, ": ")
				require.True(t, ok)
				assert.LessOrEqual(t, utf8.RuneCountInString(labelPart), maxReplyQuoteRunes)
			})
		}
	})
}

func TestTGMessage_JSONUnmarshalForumTopicAndQuote(t *testing.T) {
	t.Run("forum topic phantom reply JSON", func(t *testing.T) {
		raw := `{
			"message_id": 105,
			"message_thread_id": 42,
			"is_topic_message": true,
			"from": {"id": 456, "username": "alice", "first_name": "Alice"},
			"chat": {"id": -100123456, "type": "supergroup"},
			"date": 1700000000,
			"text": "hello topic",
			"reply_to_message": {
				"message_id": 42,
				"from": {"id": 456, "username": "alice", "first_name": "Alice"},
				"chat": {"id": -100123456, "type": "supergroup"},
				"date": 1699999000,
				"forum_topic_created": {"name": "Deploy", "icon_color": 7322096}
			}
		}`
		var msg TGMessage
		require.NoError(t, json.Unmarshal([]byte(raw), &msg))
		assert.True(t, msg.IsTopicMessage)
		require.NotNil(t, msg.ReplyToMessage)
		require.NotNil(t, msg.ReplyToMessage.ForumTopicCreated)
		assert.Equal(t, "Deploy", msg.ReplyToMessage.ForumTopicCreated.Name)
		assert.True(t, isForumTopicStub(&msg))
		assert.Empty(t, formatReplyContext(&msg, nil))
	})

	t.Run("Bot API 7.0 quote reply JSON", func(t *testing.T) {
		raw := `{
			"message_id": 200,
			"from": {"id": 456, "username": "alice", "first_name": "Alice"},
			"chat": {"id": -100123456, "type": "supergroup"},
			"date": 1700000100,
			"text": "agreed",
			"quote": {"text": "use exponential backoff", "position": 10, "is_manual": true},
			"reply_to_message": {
				"message_id": 199,
				"from": {"id": 777, "username": "bob", "first_name": "Bob"},
				"chat": {"id": -100123456, "type": "supergroup"},
				"date": 1700000000,
				"text": "We should use exponential backoff for retries"
			}
		}`
		var msg TGMessage
		require.NoError(t, json.Unmarshal([]byte(raw), &msg))
		require.NotNil(t, msg.Quote)
		assert.Equal(t, "use exponential backoff", msg.Quote.Text)
		assert.Equal(t, "@bob (2023-11-14T22:13:20Z): use exponential backoff", formatReplyContext(&msg, nil))
	})
}

func TestV2_HandleGroupMessage_PreservesReplyContext(t *testing.T) {
	setupBroker := func(t *testing.T) (*TelegramBrokerV2, func() []dmDelivery) {
		t.Helper()
		tgSrv := newFakeTGServerV2(t)
		hub := newFakeHubClient()
		hub.agents["proj-1"] = []AgentInfo{{Slug: "coder"}, {Slug: "reviewer"}}
		b := newTestBrokerV2WithHub(t, tgSrv, hub)

		ctx := context.Background()
		require.NoError(t, b.store.SaveUserMapping(ctx, &TelegramUserMapping{
			TelegramUserID: "456",
			ScionEmail:     "alice@example.com",
			ScionUserID:    "user-uuid-alice",
			LinkedAt:       time.Now().UTC(),
		}))
		require.NoError(t, b.store.SaveGroupLink(ctx, &GroupLink{
			ChatID:       -200,
			ProjectID:    "proj-1",
			ProjectSlug:  "my-project",
			DefaultAgent: "coder",
			LinkedAt:     time.Now().UTC(),
			Active:       true,
		}))
		require.NoError(t, b.store.SaveProjectAgents(ctx, &ProjectAgents{
			User:        "user:alice@example.com",
			ProjectID:   "proj-1",
			Agents:      []AgentInfo{{Slug: "coder"}, {Slug: "reviewer"}},
			RefreshedAt: time.Now(),
		}))

		var mu sync.Mutex
		var delivered []dmDelivery
		b.InboundHandler = func(topic string, msg *messages.StructuredMessage) {
			mu.Lock()
			defer mu.Unlock()
			delivered = append(delivered, dmDelivery{topic: topic, msg: msg})
		}
		return b, func() []dmDelivery {
			mu.Lock()
			defer mu.Unlock()
			return append([]dmDelivery(nil), delivered...)
		}
	}

	t.Run("reply to bot message sets TypeReply, RE-to, and renders Hub envelope", func(t *testing.T) {
		b, delivered := setupBroker(t)
		replyDate := time.Date(2026, 5, 13, 14, 30, 0, 0, time.UTC).Unix()
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID: 99,
			From:      &TGUser{ID: 456, Username: "alice"},
			Chat:      TGChat{ID: -200, Type: "group"},
			Date:      time.Now().Unix(),
			Text:      "yes, looks good to me",
			ReplyToMessage: &TGMessage{
				MessageID: 50,
				From:      &TGUser{ID: b.botInfo.ID, IsBot: true, Username: b.botInfo.Username},
				Chat:      TGChat{ID: -200, Type: "group"},
				Date:      replyDate,
				Text:      "🤖 reviewer\n\nPlease review the PR",
			},
		})

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, "scion.project.proj-1.agent.reviewer.messages", got[0].topic)
		assert.Equal(t, "yes, looks good to me", got[0].msg.Msg)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "agent:reviewer (2026-05-13T14:30:00Z): Please review the PR", got[0].msg.Metadata["RE-to"])

		// Verify end-to-end Hub delivery rendering promotes RE-to to reply_context.
		rendered := messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
			MessageID: "hub-msg-1",
			Msg:       got[0].msg,
			IsReply:   got[0].msg.Type == messages.TypeReply,
			CreatedAt: time.Now().UTC(),
		})
		assert.Contains(t, rendered, `"type": "reply"`)
		assert.Contains(t, rendered, `"reply_context": "agent:reviewer (2026-05-13T14:30:00Z): Please review the PR"`)
		assert.NotContains(t, rendered, `"RE-to"`)
		assert.NotContains(t, rendered, `"reply_to"`)
	})

	t.Run("reply to bot caption routes to agent and preserves reply context", func(t *testing.T) {
		b, delivered := setupBroker(t)
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID: 100,
			From:      &TGUser{ID: 456, Username: "alice"},
			Chat:      TGChat{ID: -200, Type: "group"},
			Date:      time.Now().Unix(),
			Text:      "apply that patch",
			ReplyToMessage: &TGMessage{
				MessageID: 51,
				From:      &TGUser{ID: b.botInfo.ID, IsBot: true, Username: b.botInfo.Username},
				Chat:      TGChat{ID: -200, Type: "group"},
				Document:  &TGDocument{FileID: "d1", FileName: "fix.patch"},
				Caption:   "🤖 reviewer\n\nProposed patch attached",
			},
		})

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, "scion.project.proj-1.agent.reviewer.messages", got[0].topic)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "agent:reviewer: Proposed patch attached", got[0].msg.Metadata["RE-to"])
	})

	t.Run("reply to human user message routed to default agent preserves sender and quote", func(t *testing.T) {
		b, delivered := setupBroker(t)
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID: 101,
			From:      &TGUser{ID: 456, Username: "alice"},
			Chat:      TGChat{ID: -200, Type: "group"},
			Date:      time.Now().Unix(),
			Text:      "can you investigate this?",
			ReplyToMessage: &TGMessage{
				MessageID: 52,
				From:      &TGUser{ID: 777, Username: "bob", FirstName: "Bob"},
				Chat:      TGChat{ID: -200, Type: "group"},
				Text:      "Build failed on linux/arm64",
			},
		})

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, "scion.project.proj-1.agent.coder.messages", got[0].topic)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "@bob: Build failed on linux/arm64", got[0].msg.Metadata["RE-to"])
	})

	t.Run("forum topic creation phantom reply attaches NO reply context", func(t *testing.T) {
		b, delivered := setupBroker(t)
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID:       102,
			MessageThreadID: 42,
			IsTopicMessage:  true,
			From:            &TGUser{ID: 456, Username: "alice"},
			Chat:            TGChat{ID: -200, Type: "supergroup"},
			Date:            time.Now().Unix(),
			Text:            "start the build",
			ReplyToMessage: &TGMessage{
				MessageID:         42,
				From:              &TGUser{ID: b.botInfo.ID, IsBot: true, Username: b.botInfo.Username},
				Chat:              TGChat{ID: -200, Type: "supergroup"},
				ForumTopicCreated: &TGForumTopicCreated{Name: "Builds"},
			},
		})

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, messages.TypeInstruction, got[0].msg.Type)
		_, hasRETo := got[0].msg.Metadata["RE-to"]
		assert.False(t, hasRETo, "forum topic stub must not attach RE-to")
		assert.Equal(t, "42", got[0].msg.Metadata["telegram_thread_id"])
	})

	t.Run("real reply inside forum topic preserves reply context and thread ID", func(t *testing.T) {
		b, delivered := setupBroker(t)
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID:       103,
			MessageThreadID: 42,
			IsTopicMessage:  true,
			From:            &TGUser{ID: 456, Username: "alice"},
			Chat:            TGChat{ID: -200, Type: "supergroup"},
			Date:            time.Now().Unix(),
			Text:            "yes please",
			ReplyToMessage: &TGMessage{
				MessageID:       90,
				MessageThreadID: 42,
				From:            &TGUser{ID: 777, Username: "bob"},
				Chat:            TGChat{ID: -200, Type: "supergroup"},
				Text:            "Should we re-run the test matrix?",
			},
		})

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "@bob: Should we re-run the test matrix?", got[0].msg.Metadata["RE-to"])
		assert.Equal(t, "42", got[0].msg.Metadata["telegram_thread_id"])
	})

	t.Run("multi-agent group-set reply preserves RE-to on every target", func(t *testing.T) {
		b, delivered := setupBroker(t)
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID: 104,
			From:      &TGUser{ID: 456, Username: "alice"},
			Chat:      TGChat{ID: -200, Type: "group"},
			Date:      time.Now().Unix(),
			Text:      "@coder @reviewer please coordinate on this",
			ReplyToMessage: &TGMessage{
				MessageID: 60,
				From:      &TGUser{ID: 777, Username: "bob"},
				Text:      "API schema mismatch in v2",
			},
		})

		got := delivered()
		require.Len(t, got, 2)
		for _, d := range got {
			assert.Equal(t, messages.TypeGroupSet, d.msg.Type)
			assert.Equal(t, "@bob: API schema mismatch in v2", d.msg.Metadata["RE-to"])
		}
	})

	t.Run("body-mention reply preserves RE-to on both primary and mention", func(t *testing.T) {
		b, delivered := setupBroker(t)
		b.handleGroupMessage(b.gen, &TGMessage{
			MessageID: 105,
			From:      &TGUser{ID: 456, Username: "alice"},
			Chat:      TGChat{ID: -200, Type: "group"},
			Date:      time.Now().Unix(),
			Text:      "@coder fix this, cc @reviewer",
			ReplyToMessage: &TGMessage{
				MessageID: 61,
				From:      &TGUser{ID: 777, Username: "bob"},
				Text:      "Timeout in login flow",
			},
		})

		got := delivered()
		require.Len(t, got, 2)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "@bob: Timeout in login flow", got[0].msg.Metadata["RE-to"])
		assert.Equal(t, messages.TypeMention, got[1].msg.Type)
		assert.Equal(t, "@bob: Timeout in login flow", got[1].msg.Metadata["RE-to"])
	})
}

func TestV2_DirectMessage_PreservesReplyContext(t *testing.T) {
	t.Run("reply to bot message in DM sets TypeReply and RE-to", func(t *testing.T) {
		b, _, _, delivered := dmTestBroker(t)
		m := dmText("yes, go with Postgres")
		m.ReplyToMessage = &TGMessage{
			MessageID: 9,
			From:      &TGUser{ID: b.botInfo.ID, IsBot: true, Username: b.botInfo.Username},
			Chat:      TGChat{ID: 456, Type: "private"},
			Text:      "🤖 coder\n\nShould we use Postgres or SQLite?",
		}

		b.handleIncomingMessageV2(b.gen, m)

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, "scion.project.proj-1.agent.coder.messages", got[0].topic)
		assert.Equal(t, "yes, go with Postgres", got[0].msg.Msg)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "agent:coder: Should we use Postgres or SQLite?", got[0].msg.Metadata["RE-to"])
	})

	t.Run("reply to bot caption in DM routes to agent and preserves RE-to", func(t *testing.T) {
		b, _, _, delivered := dmTestBroker(t)
		m := dmText("looks good")
		m.ReplyToMessage = &TGMessage{
			MessageID: 9,
			From:      &TGUser{ID: b.botInfo.ID, IsBot: true, Username: b.botInfo.Username},
			Chat:      TGChat{ID: 456, Type: "private"},
			Document:  &TGDocument{FileID: "d1", FileName: "plan.md"},
			Caption:   "🤖 coder\n\nHere is the implementation plan",
		}

		b.handleIncomingMessageV2(b.gen, m)

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "agent:coder: Here is the implementation plan", got[0].msg.Metadata["RE-to"])
	})

	t.Run("reply to own message in DM with explicit @agent preserves RE-to", func(t *testing.T) {
		b, _, _, delivered := dmTestBroker(t)
		m := dmText("@coder actually skip step 2 from this")
		m.ReplyToMessage = &TGMessage{
			MessageID: 8,
			From:      &TGUser{ID: 456, Username: "alice"},
			Chat:      TGChat{ID: 456, Type: "private"},
			Text:      "1. Migrate DB 2. Clear cache 3. Restart",
		}

		b.handleIncomingMessageV2(b.gen, m)

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, "actually skip step 2 from this", got[0].msg.Msg)
		assert.Equal(t, messages.TypeReply, got[0].msg.Type)
		assert.Equal(t, "@alice: 1. Migrate DB 2. Clear cache 3. Restart", got[0].msg.Metadata["RE-to"])
	})

	t.Run("non-reply DM keeps TypeInstruction and omits RE-to", func(t *testing.T) {
		b, _, _, delivered := dmTestBroker(t)
		b.handleIncomingMessageV2(b.gen, dmText("@coder hello"))

		got := delivered()
		require.Len(t, got, 1)
		assert.Equal(t, messages.TypeInstruction, got[0].msg.Type)
		_, hasRETo := got[0].msg.Metadata["RE-to"]
		assert.False(t, hasRETo)
	})
}

func TestV1_HandleIncomingMessage_PreservesReplyContext(t *testing.T) {
	tgSrv := newFakeTelegramServer(t)
	b := New(slog.Default())
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"chat_routes":  `{"-500": "scion.project.proj-1.agent.coder.messages"}`,
	}))
	t.Cleanup(func() {
		assert.NoError(t, b.Close())
	})

	var delivered []*messages.StructuredMessage
	b.InboundHandler = func(_ string, msg *messages.StructuredMessage) {
		delivered = append(delivered, msg)
	}

	b.handleIncomingMessage(&TGMessage{
		MessageID: 10,
		From:      &TGUser{ID: 456, Username: "alice"},
		Chat:      TGChat{ID: -500, Type: "group"},
		Date:      time.Now().Unix(),
		Text:      "please check this",
		ReplyToMessage: &TGMessage{
			MessageID: 5,
			From:      &TGUser{ID: 777, Username: "bob"},
			Chat:      TGChat{ID: -500, Type: "group"},
			Text:      "Alert: disk full on node-2",
		},
	})

	require.Len(t, delivered, 1)
	assert.Equal(t, messages.TypeReply, delivered[0].Type)
	assert.Equal(t, "@bob: Alert: disk full on node-2", delivered[0].Metadata["RE-to"])
}
