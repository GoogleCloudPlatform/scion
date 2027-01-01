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

package entadapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// MessagePublisher is the hook through which newly created messages are
// announced to other hub replicas. On Postgres this is implemented with
// LISTEN/NOTIFY (a pg_notify on a "user_message" channel) so that subscribers
// receive new messages without polling; the SQLite backend leaves it nil.
//
// It is intentionally an interface rather than a hard dependency so the message
// store stays decoupled from the notification transport, and so the publish
// call can be a no-op until the Postgres LISTEN/NOTIFY listener (Wave B) is
// wired in.
type MessagePublisher interface {
	// PublishUserMessage announces that msg was persisted. Implementations must
	// be best-effort: a publish failure must not fail the originating write.
	PublishUserMessage(ctx context.Context, msg *store.Message) error
}

// MessageStore implements store.MessageStore using the Ent ORM.
type MessageStore struct {
	client *ent.Client
	inTx   bool
	// publisher, when non-nil, is notified after each successful CreateMessage.
	// See MessagePublisher.
	publisher MessagePublisher
	// pendingPublish, when non-nil (inside CompositeStore.WithTx), collects
	// newly created messages so CompositeStore.WithTx invokes publisher only
	// after tx.Commit() succeeds (ptone/scion#8136).
	pendingPublish *[]*store.Message
	// pendingLogger receives the entered-pending line for a row that took the
	// schema default dispatch_state (ptone/scion#4827). Nil means
	// slog.Default(). Tests set it to capture the line.
	pendingLogger *slog.Logger
}

// NewMessageStore creates a new Ent-backed MessageStore.
func NewMessageStore(client *ent.Client) *MessageStore {
	return &MessageStore{client: client}
}

// WithPublisher returns a copy of the store that announces newly created
// messages via the given publisher. Used to wire in the Postgres LISTEN/NOTIFY
// transport without changing the store's construction site.
func (s *MessageStore) WithPublisher(p MessagePublisher) *MessageStore {
	clone := *s
	clone.publisher = p
	return &clone
}

func entMessageToStore(e *ent.Message) *store.Message {
	var conversationID string
	if e.ConversationID != nil {
		conversationID = e.ConversationID.String()
	}
	var fanoutPrimaryID string
	if e.FanoutPrimaryID != nil {
		fanoutPrimaryID = e.FanoutPrimaryID.String()
	}
	var replyToMessageID string
	if e.ReplyToMessageID != nil {
		replyToMessageID = e.ReplyToMessageID.String()
	}
	var sourceConversationID string
	if e.SourceConversationID != nil {
		sourceConversationID = e.SourceConversationID.String()
	}
	var sourceMessageID string
	if e.SourceMessageID != nil {
		sourceMessageID = e.SourceMessageID.String()
	}
	senderProjectID := uuidPtrToStringPtr(e.SenderProjectID)
	recipientProjectID := uuidPtrToStringPtr(e.RecipientProjectID)

	var conversationSeq int64
	if e.ConversationSeq != nil {
		conversationSeq = *e.ConversationSeq
	}

	return &store.Message{
		ID:                    e.ID.String(),
		ProjectID:             e.ProjectID.String(),
		Sender:                e.Sender,
		SenderID:              e.SenderID,
		Recipient:             e.Recipient,
		RecipientID:           e.RecipientID,
		Msg:                   e.Msg,
		Type:                  e.Type,
		Urgent:                e.Urgent,
		Broadcasted:           e.Broadcasted,
		Read:                  e.Read,
		AgentID:               e.AgentID,
		GroupID:               e.GroupID,
		Channel:               e.Channel,
		ConversationID:        conversationID,
		ConversationSeq:       conversationSeq,
		CreatedAt:             e.Created,
		SenderProjectID:       senderProjectID,
		RecipientProjectID:    recipientProjectID,
		AuthorizingUserID:     derefString(e.AuthorizingUserID),
		DelegationGrantID:     derefString(e.DelegationGrantID),
		DispatchState:         e.DispatchState,
		DispatchedAt:          timePtrUTC(e.DispatchedAt),
		DeliveredAt:           timePtrUTC(e.DeliveredAt),
		DeliveringAt:          timePtrUTC(e.DeliveringAt),
		DeliveryOutcome:       parseDeliveryOutcome(e.DeliveryOutcome),
		DeliveryStatus:        store.DeriveMessageDeliveryStatus(e.Type, e.DispatchState),
		DispatchFailureReason: e.DispatchFailureReason,
		HoldUntil:             timePtrUTC(e.HoldUntil),
		HoldLaunchID:          derefString(e.HoldLaunchID),
		HoldKind:              derefString(e.HoldKind),
		NotReached:            derefString(e.NotReached),
		NotReachedAt:          timePtrUTC(e.NotReachedAt),
		ScheduledEventID:      derefString(e.ScheduledEventID),
		TriggerFireID:         derefString(e.TriggerFireID),
		DelegateRequestKey:    derefString(e.DelegateRequestKey),
		OnBehalfOf:            derefString(e.OnBehalfOf),
		ChatV2Origin:          e.ChatV2Origin,
		FanoutCopy:            e.FanoutCopy,
		FanoutPrimaryID:       fanoutPrimaryID,
		ReplyToMessageID:      replyToMessageID,
		SourceConversationID:  sourceConversationID,
		SourceMessageID:       sourceMessageID,
	}
}

// timePtrUTC normalizes a nullable timestamp to UTC so callers observe
// consistent time.UTC values across SQLite and PostgreSQL (pgx scans
// timestamptz columns in time.Local).
func timePtrUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func parseDeliveryOutcome(raw *string) *store.DeliveryOutcome {
	if raw == nil || *raw == "" {
		return nil
	}
	var out store.DeliveryOutcome
	if err := json.Unmarshal([]byte(*raw), &out); err != nil {
		return nil
	}
	return &out
}

// uuidPtrToStringPtr converts a nullable UUID column to the nullable string
// form used by store models.
func uuidPtrToStringPtr(u *uuid.UUID) *string {
	if u == nil {
		return nil
	}
	v := u.String()
	return &v
}

// CreateMessage persists a new message and announces it via the publisher.
// Msg may be empty: an attachment-only chat message has no text. Send
// handlers decide whether a body is required.
func (s *MessageStore) CreateMessage(ctx context.Context, msg *store.Message) error {
	if msg.ID == "" || msg.ProjectID == "" {
		return store.ErrInvalidInput
	}
	uid, err := parseUUID(msg.ID)
	if err != nil {
		return err
	}
	pid, err := parseUUID(msg.ProjectID)
	if err != nil {
		return err
	}

	var (
		hasConvID bool
		convUUID  uuid.UUID
	)
	if msg.ConversationID != "" {
		cid, err := parseUUID(msg.ConversationID)
		if err != nil {
			return err
		}
		hasConvID = true
		convUUID = cid
	}
	var (
		hasSenderProj bool
		senderProjID  uuid.UUID
	)
	// Cross-project provenance (ptone/scion#2282). An absent or empty stamp
	// persists as NULL; a malformed one is rejected like any other bad ID.
	if msg.SenderProjectID != nil && *msg.SenderProjectID != "" {
		spid, err := parseUUID(*msg.SenderProjectID)
		if err != nil {
			return err
		}
		hasSenderProj = true
		senderProjID = spid
	}
	var (
		hasRecipientProj bool
		recipientProjID  uuid.UUID
	)
	if msg.RecipientProjectID != nil && *msg.RecipientProjectID != "" {
		rpid, err := parseUUID(*msg.RecipientProjectID)
		if err != nil {
			return err
		}
		hasRecipientProj = true
		recipientProjID = rpid
	}
	var (
		hasFanoutPrimary bool
		fanoutPrimaryID  uuid.UUID
	)
	if msg.FanoutPrimaryID != "" {
		fpid, err := parseUUID(msg.FanoutPrimaryID)
		if err != nil {
			return err
		}
		hasFanoutPrimary = true
		fanoutPrimaryID = fpid
	}
	var (
		hasReplyTo   bool
		replyToMsgID uuid.UUID
	)
	if msg.ReplyToMessageID != "" {
		rtid, err := parseUUID(msg.ReplyToMessageID)
		if err != nil {
			return err
		}
		hasReplyTo = true
		replyToMsgID = rtid
	}
	if (msg.SourceConversationID == "") != (msg.SourceMessageID == "") {
		return store.ErrInvalidInput
	}
	var (
		hasSourceRef bool
		sourceConvID uuid.UUID
		sourceMsgID  uuid.UUID
	)
	if msg.SourceConversationID != "" {
		scid, err := parseUUID(msg.SourceConversationID)
		if err != nil {
			return err
		}
		smid, err := parseUUID(msg.SourceMessageID)
		if err != nil {
			return err
		}
		hasSourceRef = true
		sourceConvID = scid
		sourceMsgID = smid
	}

	// An empty DispatchState takes the schema default ("pending"); that row is
	// logged below once it is persisted.
	defaulted := msg.DispatchState == ""

	// Resolve the message timestamp up front so the inserted row and
	// conversations.last_activity_at share the exact same UTC instant.
	activityAt := msg.CreatedAt.UTC()
	if msg.CreatedAt.IsZero() {
		activityAt = time.Now().UTC()
	}

	buildCreate := func(mc *ent.MessageClient, seq int64, hasSeq bool) *ent.MessageCreate {
		create := mc.Create().
			SetID(uid).
			SetProjectID(pid).
			SetSender(msg.Sender).
			SetSenderID(msg.SenderID).
			SetRecipient(msg.Recipient).
			SetRecipientID(msg.RecipientID).
			SetMsg(msg.Msg).
			SetType(msg.Type).
			SetUrgent(msg.Urgent).
			SetBroadcasted(msg.Broadcasted).
			SetRead(msg.Read).
			SetAgentID(msg.AgentID).
			SetGroupID(msg.GroupID).
			SetChatV2Origin(msg.ChatV2Origin).
			SetFanoutCopy(msg.FanoutCopy)

		if msg.Channel != "" {
			create.SetChannel(msg.Channel)
		}
		if hasConvID {
			create.SetConversationID(convUUID)
		}
		if hasSeq {
			create.SetConversationSeq(seq)
		}
		if hasSenderProj {
			create.SetSenderProjectID(senderProjID)
		}
		if hasRecipientProj {
			create.SetRecipientProjectID(recipientProjID)
		}
		if hasFanoutPrimary {
			create.SetFanoutPrimaryID(fanoutPrimaryID)
		}
		if hasReplyTo {
			create.SetReplyToMessageID(replyToMsgID)
		}
		if hasSourceRef {
			create.SetSourceConversationID(sourceConvID)
			create.SetSourceMessageID(sourceMsgID)
		}
		// Delegated-send attribution (.design/agent-delegation.md §14.5). An
		// empty value persists as NULL.
		if msg.AuthorizingUserID != "" {
			create.SetAuthorizingUserID(msg.AuthorizingUserID)
		}
		if msg.DelegationGrantID != "" {
			create.SetDelegationGrantID(msg.DelegationGrantID)
		}
		if msg.Type == "" {
			create.SetType("instruction")
		}
		if msg.DispatchState != "" {
			create.SetDispatchState(msg.DispatchState)
		}
		if msg.DispatchedAt != nil {
			create.SetDispatchedAt(*msg.DispatchedAt)
		}
		// A row may be born failed (e.g. a group member that is not
		// deliverable), so its reason must persist with the same write.
		if msg.DispatchFailureReason != nil {
			create.SetDispatchFailureReason(*msg.DispatchFailureReason)
		}
		if msg.HoldUntil != nil {
			create.SetHoldUntil(*msg.HoldUntil)
		}
		if msg.HoldLaunchID != "" {
			create.SetHoldLaunchID(msg.HoldLaunchID)
		}
		if msg.HoldKind != "" {
			create.SetHoldKind(msg.HoldKind)
		}
		if msg.NotReached != "" {
			create.SetNotReached(msg.NotReached)
		}
		if msg.NotReachedAt != nil {
			create.SetNotReachedAt(*msg.NotReachedAt)
		}
		if msg.ScheduledEventID != "" {
			create.SetScheduledEventID(msg.ScheduledEventID)
		}
		if msg.TriggerFireID != "" {
			create.SetTriggerFireID(msg.TriggerFireID)
		}
		if msg.OnBehalfOf != "" {
			create.SetOnBehalfOf(msg.OnBehalfOf)
		}
		if msg.DelegateRequestKey != "" {
			create.SetDelegateRequestKey(msg.DelegateRequestKey)
		}
		if !msg.CreatedAt.IsZero() {
			create.SetCreated(msg.CreatedAt)
		} else {
			create.SetCreated(activityAt)
		}
		return create
	}

	bumpActivityAt := activityAt
	if msg.SkipConversationActivity {
		bumpActivityAt = time.Time{}
	}

	var created *ent.Message
	if hasConvID && !s.inTx {
		// Allocate conversation_seq and insert the message in one transaction
		// so the conversation row lock is held until commit and seq order
		// equals commit order (ptone/scion#8136 §3.2).
		tx, txErr := s.client.Tx(ctx)
		if txErr != nil {
			return markTransient(fmt.Errorf("begin create message tx: %w", txErr))
		}
		defer func() { _ = tx.Rollback() }()

		seq, hasSeq, bumpErr := bumpConversationSeq(ctx, tx.Client().Driver(), convUUID, bumpActivityAt)
		if bumpErr != nil {
			return markTransient(mapError(bumpErr))
		}
		created, err = buildCreate(tx.Message, seq, hasSeq).Save(ctx)
		if err != nil {
			return markTransient(mapError(err))
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return markTransient(fmt.Errorf("commit create message tx: %w", commitErr))
		}
	} else {
		var (
			seq    int64
			hasSeq bool
		)
		if hasConvID {
			var bumpErr error
			seq, hasSeq, bumpErr = bumpConversationSeq(ctx, s.client.Driver(), convUUID, bumpActivityAt)
			if bumpErr != nil {
				return markTransient(mapError(bumpErr))
			}
		}
		created, err = buildCreate(s.client.Message, seq, hasSeq).Save(ctx)
		if err != nil {
			return mapError(err)
		}
	}

	msg.CreatedAt = created.Created
	msg.Type = created.Type
	msg.DispatchState = created.DispatchState
	if created.ConversationSeq != nil {
		msg.ConversationSeq = *created.ConversationSeq
	}
	if defaulted && created.DispatchState == store.MessageDispatchPending {
		s.logDefaultedPending(msg)
	}

	// Design-in: announce the new message after commit for LISTEN/NOTIFY /
	// feed wakeup subscribers. Best-effort — a publish failure must not fail
	// the write that succeeded. Inside WithTx, defer publication until the
	// enclosing transaction commits so wakeups never arrive before visibility.
	if s.inTx {
		if s.pendingPublish != nil {
			cp := *msg
			*s.pendingPublish = append(*s.pendingPublish, &cp)
		}
	} else if s.publisher != nil {
		_ = s.publisher.PublishUserMessage(ctx, msg)
	}
	return nil
}

// GetMessageByDelegateRequestKey looks up an outbound delegate message by its
// owner-scoped idempotency key ("<owner_user_id>:<request_id>").
func (s *MessageStore) GetMessageByDelegateRequestKey(ctx context.Context, delegateRequestKey string) (*store.Message, error) {
	if delegateRequestKey == "" {
		return nil, store.ErrInvalidInput
	}
	e, err := s.client.Message.Query().
		Where(message.DelegateRequestKeyEQ(delegateRequestKey)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entMessageToStore(e), nil
}

// lastMissingConvWarnUnix rate-limits missing-conversation warnings from
// bumpConversationSeq to at most once per minute across the process.
var lastMissingConvWarnUnix atomic.Int64

// bumpConversationSeq atomically increments conversations.last_message_seq for
// cid, advances conversations.last_activity_at when activityAt is non-zero and
// newer than the stored value, and returns the new sequence number. When no
// conversation row exists for cid (for example synthetic messages in tests that
// do not seed a conversation), it logs a rate-limited warning and returns
// (0, false, nil) so CreateMessage leaves conversation_seq NULL.
func bumpConversationSeq(ctx context.Context, drv dialect.Driver, cid uuid.UUID, activityAt time.Time) (int64, bool, error) {
	var (
		query string
		args  []any
	)
	isPostgres := drv.Dialect() == dialect.Postgres
	if activityAt.IsZero() {
		ph := "?"
		if isPostgres {
			ph = "$1"
		}
		query = "UPDATE " + conversation.Table +
			" SET " + conversation.FieldLastMessageSeq + " = " + conversation.FieldLastMessageSeq + " + 1" +
			" WHERE " + conversation.FieldID + " = " + ph +
			" RETURNING " + conversation.FieldLastMessageSeq
		args = []any{cid}
	} else if isPostgres {
		query = "UPDATE " + conversation.Table +
			" SET " + conversation.FieldLastMessageSeq + " = " + conversation.FieldLastMessageSeq + " + 1, " +
			conversation.FieldLastActivityAt + " = CASE WHEN " + conversation.FieldLastActivityAt + " < $1 THEN $1 ELSE " + conversation.FieldLastActivityAt + " END, " +
			conversation.FieldArchivedAt + " = NULL" +
			" WHERE " + conversation.FieldID + " = $2" +
			" RETURNING " + conversation.FieldLastMessageSeq
		args = []any{timeArg(dialect.Postgres, activityAt.UTC()), cid}
	} else {
		// Strip any legacy SQLite monotonic-clock suffix (" m=...") before
		// comparing against canonical UTC text (see timeColumnExpr).
		col := conversation.FieldLastActivityAt
		normCol := "(CASE WHEN instr(" + col + ", ' m=') > 0 THEN substr(" + col + ", 1, instr(" + col + ", ' m=') - 1) ELSE " + col + " END)"
		query = "UPDATE " + conversation.Table +
			" SET " + conversation.FieldLastMessageSeq + " = " + conversation.FieldLastMessageSeq + " + 1, " +
			col + " = CASE WHEN " + normCol + " < ? THEN ? ELSE " + col + " END, " +
			conversation.FieldArchivedAt + " = NULL" +
			" WHERE " + conversation.FieldID + " = ?" +
			" RETURNING " + conversation.FieldLastMessageSeq
		tsArg := timeArg(drv.Dialect(), activityAt)
		args = []any{tsArg, tsArg, cid}
	}
	var rows entsql.Rows
	if err := drv.Query(ctx, query, args, &rows); err != nil {
		return 0, false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, false, err
		}
		now := time.Now().Unix()
		prev := lastMissingConvWarnUnix.Load()
		if now-prev >= 60 && lastMissingConvWarnUnix.CompareAndSwap(prev, now) {
			slog.WarnContext(ctx, "bumpConversationSeq: conversation row not found; leaving conversation_seq NULL",
				"conversation_id", cid.String())
		}
		return 0, false, nil
	}
	var seq int64
	if err := rows.Scan(&seq); err != nil {
		return 0, false, err
	}
	return seq, true, nil
}

// GetMessage returns a single message by ID.
func (s *MessageStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.Message.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entMessageToStore(e), nil
}

// GetMessagesByIDs retrieves messages by a list of IDs.
// Returns only messages that exist; missing IDs are silently skipped.
func (s *MessageStore) GetMessagesByIDs(ctx context.Context, ids []string) (map[string]*store.Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	uuids := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := parseUUID(id)
		if err != nil {
			continue // skip invalid UUIDs
		}
		uuids = append(uuids, uid)
	}

	if len(uuids) == 0 {
		return nil, nil
	}

	msgs, err := s.client.Message.Query().
		Where(message.IDIn(uuids...)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make(map[string]*store.Message, len(msgs))
	for _, m := range msgs {
		sm := entMessageToStore(m)
		result[sm.ID] = sm
	}

	return result, nil
}

// encodeCursor produces a self-contained, opaque pagination cursor that embeds
// both the created timestamp and the message ID. Format: base64(RFC3339Nano + "," + uuid).
// This avoids a DB round-trip on decode and makes pagination resilient to message deletion.
func encodeCursor(created time.Time, id string) string {
	raw := created.UTC().Format(time.RFC3339Nano) + "," + id
	return base64.URLEncoding.EncodeToString([]byte(raw))
}

// decodeCursor is the inverse of encodeCursor. It returns the created timestamp and UUID
// embedded in the cursor, or an error if the cursor is malformed.
func decodeCursor(cursor string) (time.Time, uuid.UUID, error) {
	// Every failure wraps store.ErrInvalidCursor (and so store.ErrInvalidInput):
	// a malformed cursor is caller error, which the hub maps to HTTP 400
	// invalid_cursor rather than 500.
	raw, err := base64.URLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: base64 decode: %w", store.ErrInvalidCursor, err)
	}
	parts := strings.SplitN(string(raw), ",", 2)
	if len(parts) != 2 {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: expected 'timestamp,id' format", store.ErrInvalidCursor)
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: parse timestamp: %w", store.ErrInvalidCursor, err)
	}
	id, err := uuid.Parse(parts[1])
	if err != nil {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: parse id: %w", store.ErrInvalidCursor, err)
	}
	return ts, id, nil
}

// encodeListCursor extends the ordinary keyset cursor with an optional binding.
// A binding is supplied by endpoint callers that must reject cursors reused
// across different resources or filters.
func encodeListCursor(created time.Time, id, binding string) string {
	raw := created.UTC().Format(time.RFC3339Nano) + "," + id
	if binding != "" {
		raw += "," + binding
	}
	return base64.URLEncoding.EncodeToString([]byte(raw))
}

func decodeListCursor(cursor, binding string) (time.Time, uuid.UUID, error) {
	// Every failure wraps store.ErrInvalidCursor (and so store.ErrInvalidInput):
	// a malformed or mismatched cursor is caller error, which the hub maps to
	// HTTP 400 invalid_cursor rather than 500.
	raw, err := base64.URLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: base64 decode: %w", store.ErrInvalidCursor, err)
	}
	parts := strings.SplitN(string(raw), ",", 3)
	if len(parts) < 2 || (binding == "" && len(parts) != 2) || (binding != "" && (len(parts) != 3 || parts[2] != binding)) {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: cursor does not match this list", store.ErrInvalidCursor)
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: parse timestamp: %w", store.ErrInvalidCursor, err)
	}
	id, err := uuid.Parse(parts[1])
	if err != nil {
		return time.Time{}, uuid.UUID{}, fmt.Errorf("%w: parse id: %w", store.ErrInvalidCursor, err)
	}
	return ts, id, nil
}

// messageCreatedAfter returns the predicate "created is strictly after t".
//
// On SQLite created holds Go's default time text, and a row written before
// the UTC store boundary existed may still carry a monotonic-clock suffix
// (" m=+0.0336"), while t (bound by timeArg) never does. A raw text
// comparison then puts a suffixed row at exactly t after t, so the chat
// "around" read (After = the anchor's read-back CreatedAt) returned the
// anchor and its same-instant neighbours as newer (ptone/scion#2553). The
// predicate is therefore
//
//	created > t AND timeColumnExpr(created) > t
//
// The raw term keeps the range seek on the (…, created, id) indexes, and it
// is implied by the normalized term (the normalized text is a prefix of the
// stored text), so it never excludes a row the normalized term keeps. The
// normalized term drops the same-instant suffixed rows. Both assume UTC text,
// which the store boundary writes and the utc-timestamp-normalize maintenance
// operation establishes for legacy rows.
//
// Before needs no such treatment: a suffixed row at exactly t already sorts
// after t's text, so the raw created < t excludes it.
//
// On Postgres created is timestamptz and this is a plain comparison.
func messageCreatedAfter(t time.Time) predicate.Message {
	return func(s *entsql.Selector) {
		if s.Dialect() == dialect.Postgres {
			message.CreatedGT(t)(s)
			return
		}
		arg := timeArg(s.Dialect(), t)
		raw := s.C(message.FieldCreated)
		norm := timeColumnExpr(s, message.FieldCreated)
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString(raw).WriteString(" > ").Arg(arg).
				WriteString(" AND ").WriteString(norm).WriteString(" > ").Arg(arg)
		}))
	}
}

// ListMessages returns messages matching the given filter, ordered by
// created_at descending unless opts.SortDir is "asc".
func (s *MessageStore) ListMessages(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
	query := s.client.Message.Query()

	if filter.ProjectID != "" {
		pid, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		query.Where(message.ProjectIDEQ(pid))
	}
	if filter.AgentID != "" {
		query.Where(message.AgentIDEQ(filter.AgentID))
	}
	if filter.RecipientID != "" {
		query.Where(message.RecipientIDEQ(filter.RecipientID))
	}
	if filter.SenderID != "" {
		query.Where(message.SenderIDEQ(filter.SenderID))
	}
	// ParticipantID is recipient_id = X OR sender_id = X. The COUNT uses the
	// OR directly (it needs no sort), but the page reads each branch as its
	// own query; see participantPage.
	var participantBranches []predicate.Message
	if filter.ParticipantID != "" {
		participantBranches = []predicate.Message{
			message.RecipientIDEQ(filter.ParticipantID),
			message.SenderIDEQ(filter.ParticipantID),
		}
	}
	if filter.Sender != "" {
		query.Where(message.SenderEQ(filter.Sender))
	}
	if filter.OnlyUnread {
		query.Where(message.ReadEQ(false))
	}
	if filter.Type != "" {
		query.Where(message.TypeEQ(filter.Type))
	}
	if len(filter.ExcludeTypes) > 0 {
		query.Where(message.TypeNotIn(filter.ExcludeTypes...))
	}
	if filter.ExcludeFanoutCopies {
		query.Where(message.FanoutCopyEQ(false))
	}
	if filter.Channel != "" {
		query.Where(message.ChannelEQ(filter.Channel))
	}
	if filter.ConversationID != "" {
		cid, err := parseUUID(filter.ConversationID)
		if err != nil {
			return nil, fmt.Errorf("invalid conversation_id filter: %w", err)
		}
		query.Where(message.ConversationIDEQ(cid))
	}
	if !filter.Before.IsZero() {
		query.Where(message.CreatedLT(filter.Before))
	}
	if !filter.After.IsZero() {
		query.Where(messageCreatedAfter(filter.After))
	}

	// totalCount represents the total number of messages matching the base
	// filter (before cursor pagination is applied). Clone and count before
	// adding the cursor predicate so the count stays stable across pages.
	var totalCount int
	if !opts.SkipTotalCount {
		var err error
		countQuery := query.Clone()
		if participantBranches != nil {
			countQuery.Where(message.Or(participantBranches...))
		}
		totalCount, err = countQuery.Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	ascending := strings.EqualFold(opts.SortDir, "asc")

	// Apply cursor-based keyset pagination as a row-value comparison
	// (created, id) > (?, ?) or (created, id) < (?, ?). Both SQLite (3.15+)
	// and Postgres support row-value comparisons and use them to seek the
	// composite (..., created, id) index directly, avoiding the walk-and-filter
	// and post-ANALYZE MULTI-INDEX OR + TEMP B-TREE sort that the expanded
	// OR form triggers on SQLite (ptone/scion#6590).
	// The cursor is a self-contained base64-encoded string carrying (created, id).
	// This avoids a DB round-trip and makes pagination resilient to message deletion.
	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeCursor(opts.Cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		op := " < "
		if ascending {
			op = " > "
		}
		query.Where(func(sel *entsql.Selector) {
			createdCol := sel.C(message.FieldCreated)
			idCol := sel.C(message.FieldID)
			createdArg := timeArg(sel.Dialect(), cursorCreated)
			sel.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteByte('(').WriteString(createdCol).WriteString(", ").WriteString(idCol).WriteByte(')').
					WriteString(op).
					WriteByte('(').Arg(createdArg).WriteString(", ").Arg(cursorID).WriteByte(')')
			}))
		})
	}

	// The keyset cursor and the ORDER BY use the raw created column so the
	// (conversation_id, channel, created, id), (thread_id, channel,
	// created, id) and (project_id, created, id) indexes serve both the seek
	// and the order, with no sort.
	// On SQLite a legacy row whose stored text still carries a
	// monotonic-clock suffix can therefore order after a suffix-free row at
	// the same instant, and a page boundary at such a tie can repeat or skip
	// it. That ordering is left to the utc-timestamp-normalize maintenance
	// operation, which rewrites legacy rows to canonical text, rather than
	// paid for with a sort on every page (ptone/scion#2553).
	limit := clampLimit(opts.Limit)
	createdOrder := entsql.OrderDesc()
	idOrder := entsql.OrderDesc()
	if ascending {
		createdOrder = entsql.OrderAsc()
		idOrder = entsql.OrderAsc()
	}
	page := func(q *ent.MessageQuery) ([]*ent.Message, error) {
		return q.
			Order(message.ByCreated(createdOrder)).
			Order(message.ByID(idOrder)).
			Limit(limit + 1).
			All(ctx)
	}
	var entities []*ent.Message
	var err error
	if participantBranches == nil {
		entities, err = page(query)
	} else {
		entities, err = participantPage(query, participantBranches, page, ascending, limit+1)
	}
	if err != nil {
		return nil, err
	}

	msgs := make([]store.Message, 0, len(entities))
	for _, e := range entities {
		msgs = append(msgs, *entMessageToStore(e))
	}

	result := &store.ListResult[store.Message]{TotalCount: totalCount}
	if len(msgs) > limit {
		result.Items = msgs[:limit]
		last := msgs[limit-1]
		result.NextCursor = encodeCursor(last.CreatedAt, last.ID)
	} else {
		result.Items = msgs
	}
	return result, nil
}

// participantPage returns the first n rows, in (created, id) order, of base
// filtered by any of branches. Each branch is read as its own query, served
// by its (column, created, id) index in index order, so each one stops after
// n rows. With the OR in a single query, SQLite plans a multi-index OR plus
// a temp B-tree sort, which fetches and sorts every row the participant has
// and is slow for busy agents (ptone/scion#6572). The branches are merged
// here and rows that match more than one branch are kept once.
//
// The merge compares created as time and id as UUID bytes. That is the
// order the database uses, except for the legacy SQLite rows described in
// ListMessages, whose stored created text sorts differently.
func participantPage(
	base *ent.MessageQuery,
	branches []predicate.Message,
	page func(*ent.MessageQuery) ([]*ent.Message, error),
	ascending bool,
	n int,
) ([]*ent.Message, error) {
	seen := make(map[uuid.UUID]bool)
	var merged []*ent.Message
	for _, branch := range branches {
		rows, err := page(base.Clone().Where(branch))
		if err != nil {
			return nil, err
		}
		for _, e := range rows {
			if !seen[e.ID] {
				seen[e.ID] = true
				merged = append(merged, e)
			}
		}
	}
	slices.SortFunc(merged, func(a, b *ent.Message) int {
		c := a.Created.Compare(b.Created)
		if c == 0 {
			c = bytes.Compare(a.ID[:], b.ID[:])
		}
		if !ascending {
			c = -c
		}
		return c
	})
	if len(merged) > n {
		merged = merged[:n]
	}
	return merged, nil
}

// MarkMessageRead marks a message as read.
func (s *MessageStore) MarkMessageRead(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	n, err := s.client.Message.Update().
		Where(message.IDEQ(uid)).
		SetRead(true).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// MarkAllMessagesRead marks all messages for a recipient as read.
func (s *MessageStore) MarkAllMessagesRead(ctx context.Context, recipientID string) error {
	_, err := s.client.Message.Update().
		Where(message.RecipientIDEQ(recipientID)).
		SetRead(true).
		Save(ctx)
	return err
}

// SetMessageConversationID updates the conversation_id on an existing message
// and re-allocates conversation_seq in the target conversation within a single
// transaction so conversation_seq stays monotonic without duplicate sequences
// and commit-order guarantees hold (ptone/scion#8136).
// Returns ErrNotFound if the message doesn't exist.
func (s *MessageStore) SetMessageConversationID(ctx context.Context, messageID, conversationID string) error {
	mid, err := parseUUID(messageID)
	if err != nil {
		return err
	}
	cid, err := parseUUID(conversationID)
	if err != nil {
		return err
	}

	apply := func(mc *ent.MessageClient, drv dialect.Driver) error {
		existing, getErr := mc.Query().
			Where(message.IDEQ(mid)).
			Select(message.FieldID, message.FieldConversationID, message.FieldConversationSeq).
			Only(ctx)
		if getErr != nil {
			return mapError(getErr)
		}
		// Already in the target conversation with an allocated sequence: no-op.
		if existing.ConversationID != nil && *existing.ConversationID == cid && existing.ConversationSeq != nil {
			return nil
		}

		seq, hasSeq, bumpErr := bumpConversationSeq(ctx, drv, cid, time.Time{})
		if bumpErr != nil {
			return markTransient(mapError(bumpErr))
		}

		upd := mc.UpdateOneID(mid).SetConversationID(cid)
		if hasSeq {
			upd.SetConversationSeq(seq)
		} else {
			upd.ClearConversationSeq()
		}
		if _, saveErr := upd.Save(ctx); saveErr != nil {
			return markTransient(mapError(saveErr))
		}
		return nil
	}

	if s.inTx {
		return apply(s.client.Message, s.client.Driver())
	}

	tx, txErr := s.client.Tx(ctx)
	if txErr != nil {
		return markTransient(fmt.Errorf("begin set message conversation tx: %w", txErr))
	}
	defer func() { _ = tx.Rollback() }()

	if err := apply(tx.Message, tx.Client().Driver()); err != nil {
		return err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return markTransient(fmt.Errorf("commit set message conversation tx: %w", commitErr))
	}
	return nil
}

// CountUnbackfilledMessages returns the number of messages with a NULL
// conversation_id. When projectID is non-empty the count is scoped to that
// project; otherwise it counts across all projects.
func (s *MessageStore) CountUnbackfilledMessages(ctx context.Context, projectID string) (int, error) {
	query := s.client.Message.Query().Where(message.ConversationIDIsNil())
	if projectID != "" {
		pid, err := parseUUID(projectID)
		if err != nil {
			return 0, err
		}
		query.Where(message.ProjectIDEQ(pid))
	}
	count, err := query.Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return count, nil
}

// CountUnreachableUnbackfilledMessages returns the number of messages with
// a NULL conversation_id whose project_id does not reference an existing
// project row. These are permanently unattributable by the per-project
// backfill because ListProjects never returns their project (DEF-111).
//
// The predicate here — "unbackfilled AND project_id NOT IN (SELECT id FROM
// projects)" — is the inverse of what the backfill can reach.
//
// DEPENDENCY: this count is correct only because ListProjects (with an
// empty ProjectFilter) applies no unconditional filter — no soft-delete,
// no archived exclusion — so it returns every row in the projects table,
// and NOT EXISTS is its exact complement. If ListProjects ever adds an
// unconditional filter, this counter would undercount the unreachable
// population (some messages whose projects are filtered out of ListProjects
// would be classified as reachable when the backfill cannot reach them),
// relocating the alarm-fatigue bug rather than fixing it.
//
// GATE (M7, DEF-112): TestReachableCountConsistency_DEF112 enforces this
// invariant. TestUnreachableCounterTableNames guards the raw SQL identifiers
// against Ent schema renames.
func (s *MessageStore) CountUnreachableUnbackfilledMessages(ctx context.Context) (int, error) {
	count, err := s.client.Message.Query().
		Where(
			message.ConversationIDIsNil(),
			func(sel *entsql.Selector) {
				sel.Where(entsql.P(func(b *entsql.Builder) {
					b.WriteString("NOT EXISTS (SELECT 1 FROM projects WHERE projects.id = ").
						WriteString(sel.C(message.FieldProjectID)).
						WriteString(")")
				}))
			},
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return count, nil
}

// logDefaultedPending writes the entered-pending line for a row whose writer
// left DispatchState empty, so the schema default "pending" applied
// (ptone/scion#4827). Only identifiers and routing fields are logged: never
// the body, metadata or attachments.
func (s *MessageStore) logDefaultedPending(msg *store.Message) {
	log := s.pendingLogger
	if log == nil {
		log = slog.Default()
	}
	log.Warn(store.MessageEnteredPendingLogMsg,
		"message_id", msg.ID,
		"sender", msg.Sender,
		"recipient", msg.Recipient,
		"type", messages.LogType(msg.Type),
		"creation_path", store.MessagePendingPathStoreDefault,
	)
}
