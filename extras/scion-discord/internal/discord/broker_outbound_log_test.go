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
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

type capturedLogRecord struct {
	Level slog.Level
	Msg   string
	Attrs map[string]string
}

type logCaptureHandler struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	inner   slog.Handler
	records []capturedLogRecord
}

func newLogCaptureHandler() *logCaptureHandler {
	h := &logCaptureHandler{}
	h.inner = slog.NewTextHandler(&h.buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return h
}

func (h *logCaptureHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *logCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.records = append(h.records, capturedLogRecord{
		Level: r.Level,
		Msg:   r.Message,
		Attrs: attrs,
	})
	return h.inner.Handle(ctx, r)
}

func (h *logCaptureHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h *logCaptureHandler) WithGroup(name string) slog.Handler       { return h }

func (h *logCaptureHandler) deliveredRecords() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []capturedLogRecord
	for _, rec := range h.records {
		if rec.Msg == "Delivered outbound Discord message" {
			out = append(out, rec)
		}
	}
	return out
}

func (h *logCaptureHandler) rawText() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

type failingRoundTripper struct{}

func (failingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(`{"message":"internal error"}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func TestPublish_OutboundRouteDebugLog(t *testing.T) {
	const secretBody = "TOP_SECRET_MESSAGE_BODY_12210"
	const botToken = "test-token"

	tests := []struct {
		name      string
		setup     func(t *testing.T, f *dmRouteFixture) (topic string, msg *messages.StructuredMessage)
		wantType  string
		wantRoute string
		wantChIDs []string
	}{
		{
			name: "thread route (Priority 0)",
			setup: func(t *testing.T, f *dmRouteFixture) (string, *messages.StructuredMessage) {
				msg := directMessage(t, dmTestEmail, dmTestUserID)
				msg.Msg = secretBody
				msg.Conversation = &messages.Conversation{
					Surface:     "discord",
					ExternalRef: "600000000000000001",
				}
				return dmTestTopic(), msg
			},
			wantType:  messages.TypeInstruction,
			wantRoute: "thread",
			wantChIDs: []string{"600000000000000001"},
		},
		{
			name: "metadata route (Priority 1)",
			setup: func(t *testing.T, f *dmRouteFixture) (string, *messages.StructuredMessage) {
				msg := &messages.StructuredMessage{
					Version:   messages.Version,
					Channel:   "discord",
					Sender:    "agent:" + dmTestAgentSlug,
					SenderID:  dmTestAgentID,
					Recipient: "user:" + dmTestEmail,
					Msg:       secretBody,
					Type:      messages.TypeInstruction,
					Metadata:  map[string]string{"discord_channel_id": "610000000000000001"},
				}
				return dmTestTopic(), msg
			},
			wantType:  messages.TypeInstruction,
			wantRoute: "metadata",
			wantChIDs: []string{"610000000000000001"},
		},
		{
			name: "per-user notification DM route (Priority 1b)",
			setup: func(t *testing.T, f *dmRouteFixture) (string, *messages.StructuredMessage) {
				msg := &messages.StructuredMessage{
					Version:     messages.Version,
					Channel:     "discord",
					Sender:      "agent:" + dmTestAgentSlug,
					SenderID:    dmTestAgentID,
					Recipient:   "user:" + dmTestEmail,
					RecipientID: dmTestUserID,
					Msg:         secretBody,
					Type:        messages.TypeStateChange,
				}
				return projectkeys.AgentTopic(dmTestProjectID, dmTestAgentSlug), msg
			},
			wantType:  messages.TypeStateChange,
			wantRoute: "notification_dm",
			wantChIDs: []string{"400000000000000001"},
		},
		{
			name: "conversation context route (Priority 2)",
			setup: func(t *testing.T, f *dmRouteFixture) (string, *messages.StructuredMessage) {
				const storedCh = "500000000000000001"
				require.NoError(t, f.store.SetConversationContext(context.Background(), &ConversationContext{
					DiscordUserID: dmTestDiscordID,
					ProjectID:     dmTestProjectID,
					AgentSlug:     dmTestAgentSlug,
					LastChannelID: storedCh,
					LastMessageAt: time.Now(),
				}))
				msg := directMessage(t, dmTestEmail, dmTestUserID)
				msg.Msg = secretBody
				return dmTestTopic(), msg
			},
			wantType:  messages.TypeInstruction,
			wantRoute: "conversation_context",
			wantChIDs: []string{"500000000000000001"},
		},
		{
			name: "direct DM fallback route (Priority 2b)",
			setup: func(t *testing.T, f *dmRouteFixture) (string, *messages.StructuredMessage) {
				msg := directMessage(t, dmTestEmail, dmTestUserID)
				msg.Msg = secretBody
				return dmTestTopic(), msg
			},
			wantType:  messages.TypeInstruction,
			wantRoute: "direct_dm",
			wantChIDs: []string{"400000000000000001"},
		},
		{
			name: "broadcast route to multiple linked channels (Priority 3)",
			setup: func(t *testing.T, f *dmRouteFixture) (string, *messages.StructuredMessage) {
				const secondCh = "200000000000000002"
				require.NoError(t, f.store.CreateChannelLink(context.Background(), &ChannelLink{
					ChannelID:   secondCh,
					GuildID:     testGuildID,
					ProjectID:   dmTestProjectID,
					ProjectSlug: dmTestProjectID,
					LinkedBy:    "test",
					LinkedAt:    time.Now(),
					Active:      true,
				}))
				msg := &messages.StructuredMessage{
					Version:   messages.Version,
					Channel:   "discord",
					Sender:    "agent:" + dmTestAgentSlug,
					SenderID:  dmTestAgentID,
					Recipient: "all",
					Msg:       secretBody,
					Type:      messages.TypeInstruction,
				}
				return projectkeys.AgentTopic(dmTestProjectID, dmTestAgentSlug), msg
			},
			wantType:  messages.TypeInstruction,
			wantRoute: "broadcast",
			wantChIDs: []string{dmTestLinkedCh, "200000000000000002"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newDMRouteFixture(t)
			cap := newLogCaptureHandler()
			f.broker.log = slog.New(cap)

			topic, msg := tc.setup(t, f)
			require.NoError(t, f.broker.Publish(context.Background(), topic, msg))

			recs := cap.deliveredRecords()
			require.Len(t, recs, len(tc.wantChIDs), "expected exactly one DEBUG delivery log per sent channel")

			var gotChIDs []string
			for _, rec := range recs {
				assert.Equal(t, slog.LevelDebug, rec.Level)
				assert.Equal(t, tc.wantType, rec.Attrs["type"])
				assert.Equal(t, tc.wantRoute, rec.Attrs["route"])
				gotChIDs = append(gotChIDs, rec.Attrs["channel_id"])
			}
			assert.ElementsMatch(t, tc.wantChIDs, gotChIDs)

			raw := cap.rawText()
			assert.NotContains(t, raw, secretBody, "log output must never include message content")
			assert.NotContains(t, raw, dmTestEmail, "log output must never include user email")
			assert.NotContains(t, raw, dmTestDiscordID, "log output must never include recipient Discord user ID")
			assert.NotContains(t, raw, dmTestUserID, "log output must never include recipient Scion user ID")
			assert.NotContains(t, raw, botToken, "log output must never include bot token")
		})
	}
}

func TestPublish_OutboundRouteDebugLog_NotEmittedOnSendFailure(t *testing.T) {
	f := newDMRouteFixture(t)
	cap := newLogCaptureHandler()
	f.broker.log = slog.New(cap)
	f.broker.session.Client = &http.Client{Transport: failingRoundTripper{}}

	msg := directMessage(t, dmTestEmail, dmTestUserID)
	msg.Msg = "TOP_SECRET_FAILED_BODY_12210"
	err := f.broker.Publish(context.Background(), dmTestTopic(), msg)
	require.Error(t, err)

	assert.Empty(t, cap.deliveredRecords(), "failed send must not emit a delivered DEBUG log")
	assert.NotContains(t, cap.rawText(), "TOP_SECRET_FAILED_BODY_12210")
}

func TestPublish_OutboundRouteDebugLog_NotEmittedWhenFiltered(t *testing.T) {
	f := newDMRouteFixture(t)
	cap := newLogCaptureHandler()
	f.broker.log = slog.New(cap)

	msg := &messages.StructuredMessage{
		Version:  messages.Version,
		Channel:  "discord",
		Sender:   "agent:" + dmTestAgentSlug,
		SenderID: dmTestAgentID,
		Msg:      "TOP_SECRET_FILTERED_BODY_12210",
		Type:     messages.TypeStateChange,
	}
	require.NoError(t, f.broker.Publish(context.Background(), projectkeys.AgentTopic(dmTestProjectID, dmTestAgentSlug), msg))

	assert.Empty(t, cap.deliveredRecords(), "filtered message must not emit a delivered DEBUG log")
	assert.Contains(t, cap.rawText(), "Filtering state change notification")
	assert.NotContains(t, cap.rawText(), "TOP_SECRET_FILTERED_BODY_12210")
}
