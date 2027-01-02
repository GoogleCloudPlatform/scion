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

package analyticsexport

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func strPtr(s string) *string { return &s }

func TestMessageEventsStream_InitialCursorForwardOnlyAndIdempotentAdvance(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	projID := uuid.New()
	t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

	// Seed a historical message BEFORE first enablement.
	histID := uuid.New()
	_, err := client.Message.Create().
		SetID(histID).
		SetProjectID(projID).
		SetSender("user:alice@example.com").
		SetSenderID(uuid.NewString()).
		SetRecipient("agent:worker-1").
		SetRecipientID(uuid.NewString()).
		SetMsg("historical message before enablement").
		SetType("instruction").
		SetCreated(t0.Add(-1 * time.Hour)).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed historical message: %v", err)
	}

	now := t0
	stream := NewMessageEventsStream(cs, "f457dad9e8e4",
		WithMessageProducerBuild("deadbeef"),
		WithMessageClock(func(context.Context) (time.Time, error) { return now, nil }),
	)

	cfg := DefaultConfig()
	cfg.LagWindow = 2 * time.Minute

	// First tick: initializes cursor to DBNow() (t0) and exports 0 rows.
	batch, err := stream.NextBatch(ctx, now, cfg)
	if err != nil {
		t.Fatalf("first NextBatch: %v", err)
	}
	if len(batch.Rows) != 0 {
		t.Fatalf("first NextBatch returned %d rows, want 0 (forward-only start)", len(batch.Rows))
	}
	cur, err := stream.MessageExportCursor(ctx)
	if err != nil || cur == nil || !cur.CreatedAt.Equal(t0) || cur.ID != "" {
		t.Fatalf("initial cursor = (%+v, %v), want CreatedAt=%v ID=''", cur, err, t0)
	}

	// Insert two post-enablement messages across UTC midnight and verify ordering.
	m1ID := uuid.New()
	m1TS := time.Date(2027, 1, 2, 23, 59, 59, 0, time.UTC)
	m2ID := uuid.New()
	m2TS := time.Date(2027, 1, 3, 0, 0, 1, 0, time.UTC)

	for _, item := range []struct {
		id  uuid.UUID
		ts  time.Time
		msg string
	}{
		{m1ID, m1TS, "héllo 🚀"}, // 11 UTF-8 bytes
		{m2ID, m2TS, ""},        // 0 UTF-8 bytes
	} {
		_, err = client.Message.Create().
			SetID(item.id).
			SetProjectID(projID).
			SetSender("user:alice@example.com").
			SetSenderID(uuid.NewString()).
			SetRecipient("agent:worker-1").
			SetRecipientID(uuid.NewString()).
			SetMsg(item.msg).
			SetType("instruction").
			SetCreated(item.ts).
			Save(ctx)
		if err != nil {
			t.Fatalf("seed message %s: %v", item.id, err)
		}
	}

	// Tick at m2TS + 5m (past 2m lag window).
	tickNow := m2TS.Add(5 * time.Minute)
	batch, err = stream.NextBatch(ctx, tickNow, cfg)
	if err != nil {
		t.Fatalf("second NextBatch: %v", err)
	}
	if len(batch.Rows) != 2 {
		t.Fatalf("second NextBatch returned %d rows, want 2", len(batch.Rows))
	}

	var rec1, rec2 telemetrycontract.MessageExportRecordV1
	if err := json.Unmarshal(batch.Rows[0], &rec1); err != nil {
		t.Fatalf("unmarshal rec1: %v", err)
	}
	if err := json.Unmarshal(batch.Rows[1], &rec2); err != nil {
		t.Fatalf("unmarshal rec2: %v", err)
	}
	if rec1.MessageID != m1ID.String() || rec1.MsgBytes != 11 {
		t.Errorf("rec1 = (id=%s, bytes=%d), want (%s, 11)", rec1.MessageID, rec1.MsgBytes, m1ID)
	}
	if rec2.MessageID != m2ID.String() || rec2.MsgBytes != 0 {
		t.Errorf("rec2 = (id=%s, bytes=%d), want (%s, 0)", rec2.MessageID, rec2.MsgBytes, m2ID)
	}

	// Ack advances cursor idempotently.
	if err := batch.Ack(ctx, WriteResult{ObjectPath: "obj/1", WrittenAt: tickNow}); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	curAfter, err := stream.MessageExportCursor(ctx)
	if err != nil || curAfter == nil || !curAfter.CreatedAt.Equal(m2TS) || curAfter.ID != m2ID.String() {
		t.Fatalf("cursor after ack = (%+v, %v), want (%v, %s)", curAfter, err, m2TS, m2ID)
	}

	// Subsequent tick yields 0 rows (idempotent cursor advancement).
	batch2, err := stream.NextBatch(ctx, tickNow.Add(time.Minute), cfg)
	if err != nil {
		t.Fatalf("third NextBatch: %v", err)
	}
	if len(batch2.Rows) != 0 {
		t.Fatalf("third NextBatch returned %d rows, want 0", len(batch2.Rows))
	}

	// Delayed commit / explicit CreatedAt 2 minutes behind cursor: captured by
	// the 5-minute overlap lookback without moving the high-water cursor backward.
	lateID := uuid.New()
	lateTS := m2TS.Add(-2 * time.Minute)
	if _, err := client.Message.Create().
		SetID(lateID).
		SetProjectID(projID).
		SetSender("agent:worker-1").
		SetSenderID("rid1_0123456789abcdef0123456789abcdef"). // rid1_ rejected on principal ID -> redacted!
		SetRecipient("user:bob@example.com").
		SetMsg("late committed message").
		SetType("instruction").
		SetCreated(lateTS).
		Save(ctx); err != nil {
		t.Fatalf("seed late message: %v", err)
	}

	batchLate, err := stream.NextBatch(ctx, tickNow.Add(2*time.Minute), cfg)
	if err != nil {
		t.Fatalf("late NextBatch: %v", err)
	}
	if len(batchLate.Rows) != 1 {
		t.Fatalf("late NextBatch returned %d rows, want 1", len(batchLate.Rows))
	}
	var recLate telemetrycontract.MessageExportRecordV1
	if err := json.Unmarshal(batchLate.Rows[0], &recLate); err != nil {
		t.Fatalf("unmarshal recLate: %v", err)
	}
	if recLate.MessageID != lateID.String() {
		t.Errorf("recLate.MessageID = %s, want %s", recLate.MessageID, lateID)
	}
	if !recLate.IDRedacted || recLate.SenderID != nil {
		t.Errorf("rid1_ on principal sender_id must be redacted: IDRedacted=%v SenderID=%v", recLate.IDRedacted, recLate.SenderID)
	}
	if err := batchLate.Ack(ctx, WriteResult{ObjectPath: "obj/2", WrittenAt: tickNow.Add(2 * time.Minute)}); err != nil {
		t.Fatalf("Ack late: %v", err)
	}
	curAfterLate, err := stream.MessageExportCursor(ctx)
	if err != nil || curAfterLate == nil || !curAfterLate.CreatedAt.Equal(m2TS) || curAfterLate.ID != m2ID.String() {
		t.Fatalf("cursor moved backward after late commit: got (%+v, %v), want (%v, %s)", curAfterLate, err, m2TS, m2ID)
	}

	// Next tick after late ack yields 0 rows again.
	batchAfterLate, err := stream.NextBatch(ctx, tickNow.Add(3*time.Minute), cfg)
	if err != nil {
		t.Fatalf("post-late NextBatch: %v", err)
	}
	if len(batchAfterLate.Rows) != 0 {
		t.Fatalf("post-late NextBatch returned %d rows, want 0", len(batchAfterLate.Rows))
	}
}

func TestMessageEventsStream_SyntheticEdgeCasesAndPrivacyCanary(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	// Create webchat_message_ext table to test legacy reply_to_id fallback.
	drv := client.Driver()
	var sqlRes sql.Result
	if err := drv.Exec(ctx, `CREATE TABLE IF NOT EXISTS webchat_message_ext (message_id TEXT PRIMARY KEY, reply_to_id TEXT)`, []any{}, &sqlRes); err != nil {
		t.Fatalf("create webchat_message_ext: %v", err)
	}

	projID := uuid.New()
	convID := uuid.New()
	primaryID := uuid.New()
	directReplyID := uuid.New()
	legacyReplyID := uuid.New()
	srcConvID := uuid.New()
	srcMsgID := uuid.New()
	senderProjID := uuid.New()
	recipProjID := uuid.New()
	agentUUID := uuid.New()

	baseTS := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

	// Pre-seed cursor before baseTS so all synthetic rows are exported.
	if err := cs.SaveMessageAnalyticsExportState(ctx, &store.MessageAnalyticsExportState{
		Cursor: &store.MessageExportCursor{CreatedAt: baseTS.Add(-time.Minute)},
	}); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}

	// 1. Deleted/missing recipient + no conversation + legacy email in sender_id/recipient_id + delegated + canary secrets.
	canaryEmail := "canary-secret@corp.example"
	canaryPrompt := "CANARY_SECRET_PROMPT_TEXT_999"
	canaryOnBehalf := "user:delegate-owner@secret.example"
	m1ID := uuid.New()
	_, err := client.Message.Create().
		SetID(m1ID).
		SetProjectID(projID).
		SetSender("user:" + canaryEmail).
		SetSenderID(canaryEmail). // legacy email -> must be redacted!
		SetRecipient("agent:deleted-worker").
		SetRecipientID("AliceSmith"). // human name -> must be redacted!
		SetMsg(canaryPrompt).
		SetType("instruction").
		SetChannel("web").
		SetUrgent(true).
		SetBroadcasted(true).
		SetChatV2Origin(true).
		SetOnBehalfOf(canaryOnBehalf).
		SetScheduledEventID("sched-1").
		SetTriggerFireID("trig-1").
		SetCreated(baseTS).
		Save(ctx)
	if err != nil {
		t.Fatalf("create m1: %v", err)
	}

	// 2. Mention fanout_copy with fanout_primary_id + direct reply_to_message_id + cross-conv source + cross-project provenance.
	m2ID := uuid.New()
	_, err = client.Message.Create().
		SetID(m2ID).
		SetProjectID(projID).
		SetConversationID(convID).
		SetConversationSeq(42).
		SetSender("agent:worker-a").
		SetSenderID(agentUUID.String()).
		SetRecipient("agent:worker-b").
		SetRecipientID(uuid.NewString()).
		SetAgentID(agentUUID.String()).
		SetMsg("mention copy").
		SetType("mention").
		SetFanoutCopy(true).
		SetFanoutPrimaryID(primaryID).
		SetReplyToMessageID(directReplyID).
		SetSourceConversationID(srcConvID).
		SetSourceMessageID(srcMsgID).
		SetSenderProjectID(senderProjID).
		SetRecipientProjectID(recipProjID).
		SetCreated(baseTS.Add(1 * time.Second)).
		Save(ctx)
	if err != nil {
		t.Fatalf("create m2: %v", err)
	}

	// 3. Legacy webchat_message_ext.reply_to_id fallback + participant bookkeeping.
	m3ID := uuid.New()
	_, err = client.Message.Create().
		SetID(m3ID).
		SetProjectID(projID).
		SetSender("system").
		SetRecipient("participant:p-1").
		SetMsg("bookkeeping row").
		SetType("instruction").
		SetCreated(baseTS.Add(2 * time.Second)).
		Save(ctx)
	if err != nil {
		t.Fatalf("create m3: %v", err)
	}
	insertExtSQL := `INSERT INTO webchat_message_ext (message_id, reply_to_id) VALUES (?, ?)`
	if drv.Dialect() == dialect.Postgres {
		insertExtSQL = `INSERT INTO webchat_message_ext (message_id, reply_to_id) VALUES ($1, $2)`
	}
	if err := drv.Exec(ctx, insertExtSQL, []any{m3ID.String(), legacyReplyID.String()}, &sqlRes); err != nil {
		t.Fatalf("insert webchat_message_ext: %v", err)
	}

	var logBuf syncLogBuf
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	stream := NewMessageEventsStream(cs, "f457dad9e8e4",
		WithMessageProducerBuild("b4d37f06"),
		WithMessageLogger(logger),
	)

	cfg := DefaultConfig()
	cfg.LagWindow = 2 * time.Minute
	batch, err := stream.NextBatch(ctx, baseTS.Add(5*time.Minute), cfg)
	if err != nil {
		t.Fatalf("NextBatch: %v", err)
	}
	if len(batch.Rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(batch.Rows))
	}

	// Privacy canary check across all emitted NDJSON lines and logs.
	allNDJSON := string(bytes.Join(batch.Rows, []byte("\n")))
	for _, sentinel := range []string{canaryEmail, "AliceSmith", canaryPrompt, canaryOnBehalf, "deleted-worker"} {
		if strings.Contains(allNDJSON, sentinel) {
			t.Errorf("NDJSON leaked sentinel %q: %s", sentinel, allNDJSON)
		}
		if strings.Contains(logBuf.String(), sentinel) {
			t.Errorf("logs leaked sentinel %q: %s", sentinel, logBuf.String())
		}
	}

	var r1, r2, r3 telemetrycontract.MessageExportRecordV1
	if err := json.Unmarshal(batch.Rows[0], &r1); err != nil {
		t.Fatalf("unmarshal r1: %v", err)
	}
	if err := json.Unmarshal(batch.Rows[1], &r2); err != nil {
		t.Fatalf("unmarshal r2: %v", err)
	}
	if err := json.Unmarshal(batch.Rows[2], &r3); err != nil {
		t.Fatalf("unmarshal r3: %v", err)
	}

	// Verify m1: redacted legacy email & name, no conversation, flags set.
	if !r1.IDRedacted || r1.SenderID != nil || r1.RecipientID != nil {
		t.Errorf("r1 redaction: IDRedacted=%v SenderID=%v RecipientID=%v, want true/nil/nil", r1.IDRedacted, r1.SenderID, r1.RecipientID)
	}
	if r1.ConversationID != nil {
		t.Errorf("r1 ConversationID = %v, want nil", r1.ConversationID)
	}
	if !r1.IsScheduled || !r1.IsTriggered || !r1.IsDelegated || !r1.Urgent || !r1.Broadcasted || !r1.ChatV2Origin {
		t.Errorf("r1 flags mismatch: %+v", r1)
	}
	if r1.MsgBytes != int64(len(canaryPrompt)) {
		t.Errorf("r1 MsgBytes = %d, want %d", r1.MsgBytes, len(canaryPrompt))
	}

	// Verify m2: fanout_copy, fanout_primary_id, direct reply_to_message_id, cross-conv, cross-project.
	if !r2.FanoutCopy || r2.FanoutPrimaryID == nil || *r2.FanoutPrimaryID != primaryID.String() {
		t.Errorf("r2 fanout mismatch: %+v", r2)
	}
	if r2.ReplyToMessageID == nil || *r2.ReplyToMessageID != directReplyID.String() {
		t.Errorf("r2 ReplyToMessageID = %v, want %s", r2.ReplyToMessageID, directReplyID)
	}
	if r2.SourceConversationID == nil || *r2.SourceConversationID != srcConvID.String() {
		t.Errorf("r2 SourceConversationID = %v, want %s", r2.SourceConversationID, srcConvID)
	}
	if r2.SourceMessageID == nil || *r2.SourceMessageID != srcMsgID.String() {
		t.Errorf("r2 SourceMessageID = %v, want %s", r2.SourceMessageID, srcMsgID)
	}
	if r2.SenderProjectID == nil || *r2.SenderProjectID != senderProjID.String() {
		t.Errorf("r2 SenderProjectID = %v, want %s", r2.SenderProjectID, senderProjID)
	}
	if r2.RecipientProjectID == nil || *r2.RecipientProjectID != recipProjID.String() {
		t.Errorf("r2 RecipientProjectID = %v, want %s", r2.RecipientProjectID, recipProjID)
	}
	if r2.ConversationSeq == nil || *r2.ConversationSeq != 42 {
		t.Errorf("r2 ConversationSeq = %v, want 42", r2.ConversationSeq)
	}

	// Verify m3: webchat_message_ext.reply_to_id fallback + is_bookkeeping=true.
	if r3.ReplyToMessageID == nil || *r3.ReplyToMessageID != legacyReplyID.String() {
		t.Errorf("r3 ReplyToMessageID = %v, want %s", r3.ReplyToMessageID, legacyReplyID)
	}
	if !r3.IsBookkeeping || r3.RecipientKind != "participant" || r3.SenderKind != "system" {
		t.Errorf("r3 bookkeeping/kinds mismatch: %+v", r3)
	}
	_ = strPtr
}

func TestMessageEventsStream_WindowLargerThanBatchSizeAndLateCommitBeyondPage1(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "long_lived_stream"
		if restart {
			name = "fresh_stream_per_tick"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			client := enttest.NewClient(t)
			cs := entadapter.NewCompositeStore(client)

			projID := uuid.New()
			t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

			// Seed a pre-enable message 1 minute before t0 (inside 5m of t0);
			// strict forward-only first enablement must NEVER export it.
			preID := uuid.New()
			if _, err := client.Message.Create().
				SetID(preID).
				SetProjectID(projID).
				SetSender("user:pre@example.com").
				SetRecipient("agent:a1").
				SetMsg("pre-enable").
				SetCreated(t0.Add(-1 * time.Minute)).
				Save(ctx); err != nil {
				t.Fatalf("seed pre-enable message: %v", err)
			}

			clk := WithMessageClock(func(context.Context) (time.Time, error) { return t0, nil })
			s := NewMessageEventsStream(cs, "f457dad9e8e4", clk)
			cfg := DefaultConfig()
			cfg.BatchSize = 3
			cfg.LagWindow = 2 * time.Minute

			// Initialize cursor at t0.
			if b, err := s.NextBatch(ctx, t0, cfg); err != nil || len(b.Rows) != 0 {
				t.Fatalf("initial NextBatch = (%d rows, %v), want (0, nil)", len(b.Rows), err)
			}

			// Insert 10 messages 1 second apart (all inside one 5m window, > BatchSize=3).
			wantIDs := make(map[string]bool, 10)
			for i := 0; i < 10; i++ {
				id := uuid.New()
				wantIDs[id.String()] = true
				if _, err := client.Message.Create().
					SetID(id).
					SetProjectID(projID).
					SetSender("user:a@example.com").
					SetRecipient("agent:b").
					SetMsg("burst").
					SetCreated(t0.Add(time.Duration(i+1) * time.Second)).
					Save(ctx); err != nil {
					t.Fatalf("seed burst msg %d: %v", i, err)
				}
			}

			exportedIDs := make(map[string]int)
			for tick := 0; tick < 6; tick++ {
				if restart {
					s = NewMessageEventsStream(cs, "f457dad9e8e4", clk)
				}
				now := t0.Add(time.Duration(tick+5) * time.Minute)
				b, err := s.NextBatch(ctx, now, cfg)
				if err != nil {
					t.Fatalf("tick %d NextBatch: %v", tick, err)
				}
				for _, raw := range b.Rows {
					var rec telemetrycontract.MessageExportRecordV1
					if err := json.Unmarshal(raw, &rec); err != nil {
						t.Fatalf("unmarshal: %v", err)
					}
					if rec.MessageID == preID.String() {
						t.Fatalf("exported pre-enable message %s on tick %d", preID, tick)
					}
					exportedIDs[rec.MessageID]++
				}
				if b.Ack != nil {
					if err := b.Ack(ctx, WriteResult{ObjectPath: "obj", WrittenAt: now}); err != nil {
						t.Fatalf("tick %d Ack: %v", tick, err)
					}
				}
			}

			if len(exportedIDs) != 10 {
				t.Fatalf("exported %d distinct rows, want 10", len(exportedIDs))
			}
			for id := range wantIDs {
				if exportedIDs[id] == 0 {
					t.Errorf("missing expected message %s", id)
				}
			}
			cur, err := s.MessageExportCursor(ctx)
			if err != nil || cur == nil || !cur.CreatedAt.Equal(t0.Add(10*time.Second)) {
				t.Fatalf("cursor = (%+v, %v), want CreatedAt=%v", cur, err, t0.Add(10*time.Second))
			}

			// For long-lived stream, insert a late-committed row between row 4 and row 5
			// (beyond page 1 of BatchSize=3 inside the 5m overlap window) and verify capture.
			if !restart {
				lateID := uuid.New()
				if _, err := client.Message.Create().
					SetID(lateID).
					SetProjectID(projID).
					SetSender("user:late@example.com").
					SetRecipient("agent:b").
					SetMsg("late beyond page 1").
					SetCreated(t0.Add(4500 * time.Millisecond)).
					Save(ctx); err != nil {
					t.Fatalf("seed late msg: %v", err)
				}
				b, err := s.NextBatch(ctx, t0.Add(12*time.Minute), cfg)
				if err != nil {
					t.Fatalf("late NextBatch: %v", err)
				}
				if len(b.Rows) != 1 {
					t.Fatalf("late NextBatch returned %d rows, want 1", len(b.Rows))
				}
				var rec telemetrycontract.MessageExportRecordV1
				if err := json.Unmarshal(b.Rows[0], &rec); err != nil {
					t.Fatalf("unmarshal late: %v", err)
				}
				if rec.MessageID != lateID.String() {
					t.Fatalf("late rec ID = %s, want %s", rec.MessageID, lateID)
				}
			}
		})
	}
}

func TestMessageEventsStream_LateCommitOlderThanLookbackWindowLoggedAndCounted(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	projID := uuid.New()
	t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

	var logBuf syncLogBuf
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := NewMessageEventsStream(cs, "f457dad9e8e4",
		WithMessageClock(func(context.Context) (time.Time, error) { return t0, nil }),
		WithMessageLogger(logger),
	)
	cfg := DefaultConfig()
	cfg.LagWindow = 2 * time.Minute

	// Initialize at t0.
	_, _ = s.NextBatch(ctx, t0, cfg)

	// Export one message in bucket [10:00, 10:05).
	if _, err := client.Message.Create().
		SetID(uuid.New()).
		SetProjectID(projID).
		SetSender("user:a@example.com").
		SetRecipient("agent:b").
		SetMsg("in-bucket").
		SetCreated(t0.Add(1 * time.Minute)).
		Save(ctx); err != nil {
		t.Fatalf("seed msg1: %v", err)
	}
	b, err := s.NextBatch(ctx, t0.Add(4*time.Minute), cfg)
	if err != nil || len(b.Rows) != 1 {
		t.Fatalf("first export = (%d, %v), want (1, nil)", len(b.Rows), err)
	}
	if err := b.Ack(ctx, WriteResult{ObjectPath: "obj/1", WrittenAt: t0.Add(4 * time.Minute)}); err != nil {
		t.Fatalf("ack1: %v", err)
	}

	// Now inject a late-committed message backdated into [10:00, 10:05) after
	// time has moved past 10:15 (well older than the 5m overlap lookback).
	if _, err := client.Message.Create().
		SetID(uuid.New()).
		SetProjectID(projID).
		SetSender("user:late@example.com").
		SetRecipient("agent:b").
		SetMsg("late beyond lookback").
		SetCreated(t0.Add(2 * time.Minute)).
		Save(ctx); err != nil {
		t.Fatalf("seed late msg: %v", err)
	}

	// Run a tick at 10:20; reconciliation must detect, count, and WARN on the late commit.
	if _, err := s.NextBatch(ctx, t0.Add(20*time.Minute), cfg); err != nil {
		t.Fatalf("reconcile NextBatch: %v", err)
	}
	if got := s.LateCommitsTotal(); got != 1 {
		t.Fatalf("LateCommitsTotal() = %d, want 1", got)
	}
	if !strings.Contains(logBuf.String(), "detected late-committed messages older than lookback window") {
		t.Errorf("expected structured WARN log for late commit, got: %s", logBuf.String())
	}
}
