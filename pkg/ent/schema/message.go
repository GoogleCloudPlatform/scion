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

package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// Message holds the schema definition for the Message entity, mapping the legacy
// SQLite `messages` table.
//
// sender_id/recipient_id/agent_id/group_id are kept as plain strings (they hold
// heterogeneous principal identifiers and defaulted to ” in SQLite), while
// project_id is a required UUID.
type Message struct {
	ent.Schema
}

// Fields of the Message.
func (Message) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}),
		field.String("sender").
			NotEmpty(),
		field.String("sender_id").
			Optional(),
		field.String("recipient").
			NotEmpty(),
		field.String("recipient_id").
			Optional(),
		// msg may be empty: an attachment-only chat message has no text.
		// Send handlers enforce their own body rules.
		field.String("msg"),
		field.String("type").
			Default("instruction"),
		field.Bool("urgent").
			Default(false),
		field.Bool("broadcasted").
			Default(false),
		field.Bool("read").
			Default(false),
		field.String("agent_id").
			Optional(),
		field.String("group_id").
			Optional(),
		// dispatch_state tracks cross-node delivery:
		// pending|dispatched|failed|deferred|no_recipient, plus
		// delivering|delivered|partial|awaiting_session for a delivery over
		// conduit (see the store.MessageDispatch* constants).
		// After Phase 4 (no-queuing delivery), every writer sets the state
		// explicitly. Only ExecuteAgentDM writes "pending", for the length of its
		// dispatch (or background auto-wake), then marks it dispatched or failed —
		// including when a dispatch deadline expires with an unknown outcome
		// (ptone/scion#5111). A row stays pending past the threshold only while
		// queued behind a slow auto-wake or after a fault (AC-3 MarkMessageDispatched
		// failure or an interrupted dispatch), and brokerMessageSweepHandler reports
		// and expires it. The schema default applies only to a writer that leaves
		// the state empty, which the store logs (ptone/scion#4827).
		field.String("dispatch_state").
			Default("pending"),
		field.String("dispatch_failure_reason").
			Optional().
			Nillable(),
		field.Time("dispatched_at").
			Optional().
			Nillable(),
		field.Time("delivered_at").
			Optional().
			Nillable(),
		// delivery_id, delivering_at and delivery_outcome bind the row to
		// one deliver-message flush over the agent's conduit session
		// (dispatch_state delivering, delivered or partial; design
		// .design/conduit/v2.22-deliver-message.md §2.6). delivery_outcome
		// is the stored answer JSON ({"outcome","stage"}), never text.
		field.String("delivery_id").
			Optional().
			Nillable().
			MaxLen(64),
		field.Time("delivering_at").
			Optional().
			Nillable(),
		field.String("delivery_outcome").
			Optional().
			Nillable().
			MaxLen(256),
		// hold_until, hold_launch_id, not_reached and not_reached_at track
		// hold-until-session re-drive for deliver-message (ptone/scion#7881,
		// .design/conduit/v2.22-deliver-message.md §2.5/§2.6). hold_until is
		// set once via COALESCE and never extended; hold_launch_id pins the
		// target agent's run_id at send time; not_reached/not_reached_at
		// record the hub's own proof that /deliver saw router.ErrNoSession.
		field.Time("hold_until").
			Optional().
			Nillable(),
		field.String("hold_launch_id").
			Optional().
			Nillable().
			MaxLen(128),
		// hold_kind distinguishes why an awaiting_session row is held
		// (ptone/scion#10319): NULL/empty is the original Conduit session
		// hold, "ready" holds a message until the agent's harness becomes
		// ready (AcceptsInput).
		field.String("hold_kind").
			Optional().
			Nillable().
			MaxLen(32),
		field.String("not_reached").
			Optional().
			Nillable().
			MaxLen(32),
		field.Time("not_reached_at").
			Optional().
			Nillable(),
		// chat_v2_origin marks rows created through the chat-v2 send path
		// (sendAgentRouted) so held-message redrive can distinguish them from
		// POST /agents/{id}/message rows without reading thread_id (ptone/scion#9633).
		field.Bool("chat_v2_origin").
			Default(false),
		// fanout_copy marks TypeMention fan-out copies that share a conversation
		// with their primary message so conversation listings can exclude
		// duplicates while keeping sole-copy mention rows visible (ptone/scion#8303).
		field.Bool("fanout_copy").
			Default(false),
		// fanout_primary_id links a fanout_copy=true row to its primary message
		// ID so retention purges can promote a surviving copy (and reparent any
		// remaining siblings) instead of leaving copies stranded and hidden when
		// the primary is purged (ptone/scion#10862). Nullable: non-copy rows and
		// pre-upgrade rows leave it NULL.
		field.UUID("fanout_primary_id", uuid.UUID{}).
			Optional().
			Nillable(),
		// channel identifies the integration that originated or targets
		// this message (e.g. "web", "discord", "telegram").
		field.String("channel").
			Optional().
			MaxLen(64),
		// conversation_id links this message to a Conversation record.
		// Populated by backfill (Phase 4) and dual-write (Phase 5).
		field.UUID("conversation_id", uuid.UUID{}).
			Optional().
			Nillable(),
		// conversation_seq is a commit-ordered, per-conversation monotonic
		// sequence allocated under the conversation row lock in CreateMessage
		// (ptone/scion#8136). Nullable for legacy/non-conversation rows;
		// backfilled on startup for existing conversation messages.
		field.Int64("conversation_seq").
			Optional().
			Nillable(),
		// sender_project_id / recipient_project_id carry server-derived
		// cross-project provenance (store.Message.SenderProjectID /
		// RecipientProjectID). Nullable: human senders and legacy rows have
		// no project-level provenance. Stamped at admission and never
		// updated afterwards.
		field.UUID("sender_project_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.UUID("recipient_project_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		// authorizing_user_id / delegation_grant_id attribute a message
		// sent with an agent delegated credential
		// (.design/agent-delegation.md §14.5): the grant issuer and the
		// grant. The sender columns name the actor agent. Nullable: every
		// other message has neither. Stamped at admission and never
		// updated afterwards.
		field.String("authorizing_user_id").
			Optional().
			Nillable().
			Immutable(),
		field.String("delegation_grant_id").
			Optional().
			Nillable().
			Immutable(),
		// scheduled_event_id records the server-derived ScheduledEvent ID for
		// a message persisted by the scheduler's messageEventHandler
		// (ptone/scion#7881). Nullable: every client, agent, chat, choice or
		// broker-inbound message leaves it NULL. Immutable and omitted from
		// JSON so client-supplied fields (channel, thread_id) can never select
		// scheduled-authority re-validation.
		field.String("scheduled_event_id").
			Optional().
			Nillable().
			Immutable().
			MaxLen(64),
		// trigger_fire_id records the server-derived TriggerFire ID for a
		// message persisted by a trigger-defined message fire
		// (ptone/scion#10417). Nullable: every non-trigger message leaves it
		// NULL. Immutable and omitted from JSON so client-supplied fields can
		// never select trigger-authority re-validation.
		field.String("trigger_fire_id").
			Optional().
			Nillable().
			Immutable().
			MaxLen(64),
		// delegate_request_key records the server-derived owner-scoped
		// idempotency key ("<owner_user_id>:<request_id>") for outbound
		// personal-delegate sends (ptone/scion#12237). Nullable: non-delegate
		// and legacy rows leave it NULL. Immutable and omitted from JSON.
		field.String("delegate_request_key").
			Optional().
			Nillable().
			Immutable().
			MaxLen(200),
		// on_behalf_of records the Hub-stamped visible address of the owning
		// user of a personal-delegate send (ptone/scion#12514), e.g.
		// "user:alex@example.com". Nullable: only new delegate sends set it,
		// every other and every legacy row leaves it NULL. Immutable.
		field.String("on_behalf_of").
			Optional().
			Nillable().
			Immutable().
			MaxLen(320),
		// reply_to_message_id records the authoritative parent message ID for
		// an explicit reply (e.g. an agent reply to an accepted outbound
		// personal-delegate DM; ptone/scion#12406). Nullable: standalone
		// replies and legacy rows leave it NULL. Immutable once stamped.
		field.UUID("reply_to_message_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		// source_conversation_id and source_message_id record a Hub-authorized
		// cross-conversation source reference for a Live message (ptone/scion#13359).
		// Distinct from same-conversation reply_to_message_id: both are set together
		// or both are NULL, never written to webchat_message_ext.reply_to_id, and
		// never copy transcript content. Immutable once stamped.
		field.UUID("source_conversation_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.UUID("source_message_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.Time("created").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the Message.
func (Message) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id"),
		index.Fields("recipient", "recipient_id"),
		index.Fields("created"),
		// Keyset tail index for MessageEventsStream analytics export
		// (WHERE (created > ? OR (created = ? AND id > ?)) AND created <= ?
		// ORDER BY created ASC, id ASC). Additive non-unique index; no
		// DowngradeFloor bump required.
		index.Fields("created", "id").
			StorageKey("message_export_created_id"),
		index.Fields("conversation_id"),
		// Per-conversation commit-ordered sequence for conversation watch
		// feeds (ptone/scion#8136). Non-unique so older binaries re-stamping
		// conversation_id after a downgrade cannot hit a unique violation
		// (preserving additive-only compatibility with no DowngradeFloor bump);
		// uniqueness is enforced by the transactional allocator and re-stampers.
		index.Fields("conversation_id", "conversation_seq"),
		// Native chat tail and history reads must not sort the entire DM on
		// every unread refresh. Both read-switch paths order by created, id.
		index.Fields("conversation_id", "channel", "created", "id"),
		// Partial index for non-mention conversation tail reads (ptone/scion#10548):
		// LatestMessagesByConversationIDs (native DM list) filters on
		// conversation_id, channel, and type <> 'mention' ordered by
		// (created DESC, id DESC) LIMIT 1. Keeping type <> 'mention' in the
		// partial index predicate (with trailing type so SQLite treats it as
		// a covering index) lets SQLite and Postgres answer the latest
		// non-mention message ID per conversation from a single backward
		// covering/index-only seek with no table scan. The WHERE must match
		// the query's literal ("type <> 'mention'").
		index.Fields("conversation_id", "channel", "created", "id", "type").
			StorageKey("message_non_mention_conv_channel_created_id").
			Annotations(entsql.IndexWhere("type <> 'mention'")),
		// Project-scoped pages (the conversation backfill, project message
		// listings) filter on project_id and order by created, id with a
		// (created, id) keyset cursor. Without this index every page reads
		// and sorts all of the project's messages.
		index.Fields("project_id", "created", "id"),
		// Participant reads (the agent DM inter-agent view, a user's message
		// listing) filter on recipient_id = X OR sender_id = X across all
		// projects. ListMessages reads each branch as its own query, and the
		// trailing created, id serves its ORDER BY ... LIMIT in index order,
		// so a page reads at most limit+1 rows per branch however busy the
		// participant is. The COUNT of the OR uses both indexes (a
		// multi-index OR on SQLite) instead of scanning the whole table.
		index.Fields("sender_id", "created", "id"),
		index.Fields("recipient_id", "created", "id"),
		// The inter-agent view's legacy lookup filters on project_id and
		// the sender text ("agent:<slug>") and orders by created, id.
		index.Fields("project_id", "sender", "created", "id"),
		// The stuck-pending sweep filters on dispatch_state = 'pending' AND
		// created < cutoff and orders by created, id. Pending rows are a
		// tiny fraction of the table, so a partial index keeps the sweep
		// proportional to the pending rows instead of every row older than
		// the cutoff. The WHERE must match the query's literal for the
		// planner to pick the index (store.MessageDispatchPending).
		index.Fields("created", "id").
			Annotations(entsql.IndexWhere("dispatch_state = 'pending'")),
		// The failed-message retention purge walks dispatch_state = 'failed'
		// AND created < cutoff in (created, id) keyset chunks. A separate
		// partial index rather than widening the pending one: SQLite only
		// uses a partial index whose WHERE terms appear in the query, so an
		// IN ('pending', 'failed') index would not serve the pending sweep,
		// and failed rows (kept for the retention window) would bloat the
		// pending sweep's range. The WHERE must match the purge's literal
		// (store.MessageDispatchFailed). The explicit name avoids colliding
		// with the pending index's default name (ptone/scion#6954).
		index.Fields("created", "id").
			StorageKey("message_failed_created_id").
			Annotations(entsql.IndexWhere("dispatch_state = 'failed'")),
		// The stale-delivery sweep finds rows left in delivering (a hub
		// restart mid-delivery) by delivering_at. Such rows are rare and
		// short-lived, so a partial index keeps the sweep tiny.
		index.Fields("delivering_at").
			StorageKey("message_delivering_at").
			Annotations(entsql.IndexWhere("dispatch_state = 'delivering'")),
		// Hold-until-session re-drive (ptone/scion#7881): claims and expiry
		// sweeps filter on dispatch_state = 'awaiting_session' and order by
		// created, id (or recipient_id, created, id). Held rows are transient,
		// so partial indexes keep claims and the 30 s sweep proportional to
		// held rows rather than the full table.
		index.Fields("created", "id").
			StorageKey("message_awaiting_session_created_id").
			Annotations(entsql.IndexWhere("dispatch_state = 'awaiting_session'")),
		index.Fields("recipient_id", "created", "id").
			StorageKey("message_awaiting_session_recipient_created_id").
			Annotations(entsql.IndexWhere("dispatch_state = 'awaiting_session'")),
		// The conversation consistency check reads the latest messages of a
		// DM pair, one query per direction, filtering on sender_id and
		// recipient_id and ordering by created, id. The single-column
		// participant indexes above match only one side of the pair, so
		// every row of that participant was read and sorted; with both
		// columns the lookup reads at most limit+1 rows in index order.
		// The index is partial on recipient_id IS NOT NULL so that only
		// queries with a recipient_id term can use it: a sender_id-only
		// read (the participant view's sender branch) cannot, and keeps
		// (sender_id, created, id), which serves its ORDER BY with no sort.
		// recipient_id = ? implies the WHERE, so the pair lookup still
		// uses it.
		index.Fields("sender_id", "recipient_id", "created", "id").
			Annotations(entsql.IndexWhere("recipient_id IS NOT NULL")),
		// Lookup fan-out copies of purged primaries in chat retention without
		// scanning the messages table (ptone/scion#10862). Partial on non-NULL
		// so only fan-out copies enter the index.
		index.Fields("fanout_primary_id").
			StorageKey("message_fanout_primary_id").
			Annotations(entsql.IndexWhere("fanout_primary_id IS NOT NULL")),
		// Enforce at-most-one message row per trigger fire (ptone/scion#10417).
		// Partial on non-NULL so non-trigger rows and older binaries writing
		// NULL never collide (additive-only, no DowngradeFloor bump).
		index.Fields("trigger_fire_id").
			StorageKey("message_trigger_fire_id_unique").
			Unique().
			Annotations(entsql.IndexWhere("trigger_fire_id IS NOT NULL")),
		// Enforce at-most-one message row per owner-scoped delegate send
		// request key (ptone/scion#12237). Partial on non-NULL so non-delegate
		// rows and older binaries writing NULL never collide (additive-only,
		// no DowngradeFloor bump).
		index.Fields("delegate_request_key").
			StorageKey("message_delegate_request_key_unique").
			Unique().
			Annotations(entsql.IndexWhere("delegate_request_key IS NOT NULL")),
	}
}

// Annotations of the Message.
func (Message) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "messages"},
	}
}
