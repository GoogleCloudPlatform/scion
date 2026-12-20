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

package store

import (
	"context"
	"time"
)

// ChatRetentionPhaseMain is the cursor phase of the main retention window:
// the oldest-first walk of messages over the created index.
const ChatRetentionPhaseMain = "main"

// ChatRetentionPhaseFailed is the cursor phase of the failed-message purge
// (messaging.failed_message_retention_days): its walk over the created
// index. It never carries a last applied cutoff.
const ChatRetentionPhaseFailed = "failed"

// Chat retention run triggers and statuses (chat_retention_runs).
const (
	ChatRetentionTriggerSweep   = "sweep"
	ChatRetentionTriggerManual  = "manual"
	ChatRetentionTriggerPreview = "preview"

	ChatRetentionStatusRunning = "running"
	ChatRetentionStatusOK      = "ok"
	ChatRetentionStatusPartial = "partial"
	ChatRetentionStatusFailed  = "failed"
)

// ChatRetentionDeletedTopic is a soft-deleted web chat topic whose
// messages the deleted-conversation phase purges via ConversationID.
type ChatRetentionDeletedTopic struct {
	ID             string
	ConversationID string
}

// ChatRetentionAttachment is an attachment a purge left with no message
// link: its metadata row and its bytes may now be deleted.
type ChatRetentionAttachment struct {
	ID        string
	ProjectID string
	// Size is the recorded size of the attachment's bytes.
	Size int64
}

// ChatRetentionCandidate is one message the main-window walk returned.
type ChatRetentionCandidate struct {
	ID             string
	Created        time.Time
	ProjectID      string
	ConversationID string // "" when the message has no conversation
}

// ChatRetentionPosition is a position in the (created, id) walk. The zero
// value is the start of the walk.
type ChatRetentionPosition struct {
	Created time.Time
	ID      string
}

// IsStart reports whether p is the start of the walk.
func (p ChatRetentionPosition) IsStart() bool { return p.Created.IsZero() && p.ID == "" }

// ChatRetentionCursor is the persisted resume point of one phase.
type ChatRetentionCursor struct {
	Phase string
	// Position is the last message the walk returned; zero = the start.
	Position ChatRetentionPosition
	// ResetAt is when the position was last reset to the start; nil when
	// it never was.
	ResetAt *time.Time
	// LastAppliedCutoff is the cutoff of the last tick whose walk reached
	// it (returned a short chunk); nil when none did yet.
	LastAppliedCutoff *time.Time
	UpdatedAt         time.Time
}

// ChatRetentionCounts are the rows one purge deleted, attributed to one
// project. It never carries a message ID or content.
type ChatRetentionCounts struct {
	// Main counts messages deleted by the main window.
	Main int64 `json:"main,omitempty"`
	// DeletedConv counts messages deleted because their conversation or
	// topic was deleted more than the grace period ago.
	DeletedConv int64 `json:"deleted_conv,omitempty"`
	// Failed counts failed agent messages deleted by the failed-message
	// purge (messaging.failed_message_retention_days).
	Failed int64 `json:"failed,omitempty"`
	// Addressees, Mentions, Stars, Reactions, ReactionRevs, ReactionEvents,
	// MessageRecipients, Ext and Attachments count the dependent rows deleted
	// with those messages: message_addressees, webchat_mention,
	// webchat_message_star, webchat_message_reaction,
	// webchat_message_reaction_rev, webchat_reaction_event,
	// webchat_message_recipient, webchat_message_ext and
	// webchat_message_attachment (links).
	Addressees        int64 `json:"addressees,omitempty"`
	Mentions          int64 `json:"mentions,omitempty"`
	Stars             int64 `json:"stars,omitempty"`
	Reactions         int64 `json:"reactions,omitempty"`
	ReactionRevs      int64 `json:"reaction_revs,omitempty"`
	ReactionEvents    int64 `json:"reaction_events,omitempty"`
	MessageRecipients int64 `json:"message_recipients,omitempty"`
	Ext               int64 `json:"ext,omitempty"`
	Attachments       int64 `json:"attachments,omitempty"`
	// UnlinkedAttachments counts attachments left with no message link
	// by the purge.
	UnlinkedAttachments int64 `json:"unlinked_attachments,omitempty"`
	// AttachmentRows counts the webchat_attachment rows of unlinked
	// attachments deleted after their bytes were deleted, and
	// AttachmentBytes the recorded size of those bytes. An attachment
	// whose byte delete failed keeps its row for the attachment GC and
	// counts in neither.
	AttachmentRows  int64 `json:"attachment_rows,omitempty"`
	AttachmentBytes int64 `json:"attachment_bytes,omitempty"`
	// Conversations counts drained soft-deleted conversations rows
	// hard-deleted past the grace period.
	Conversations int64 `json:"conversations,omitempty"`
	// Participants counts conversation_participants rows hard-deleted with
	// their drained soft-deleted conversation.
	Participants int64 `json:"participants,omitempty"`
	// Topics counts drained soft-deleted webchat_topic rows hard-deleted
	// past the grace period.
	Topics int64 `json:"topics,omitempty"`
	// OrphanedDMsSoftDeleted counts inactive direct conversations whose
	// agent participants were all purged and that the inactivity sweep
	// soft-deleted.
	OrphanedDMsSoftDeleted int64 `json:"orphaned_dms_soft_deleted,omitempty"`
}

// Add adds o to c.
func (c *ChatRetentionCounts) Add(o ChatRetentionCounts) {
	c.Main += o.Main
	c.DeletedConv += o.DeletedConv
	c.Failed += o.Failed
	c.Addressees += o.Addressees
	c.Mentions += o.Mentions
	c.Stars += o.Stars
	c.Reactions += o.Reactions
	c.ReactionRevs += o.ReactionRevs
	c.ReactionEvents += o.ReactionEvents
	c.MessageRecipients += o.MessageRecipients
	c.Ext += o.Ext
	c.Attachments += o.Attachments
	c.UnlinkedAttachments += o.UnlinkedAttachments
	c.AttachmentRows += o.AttachmentRows
	c.AttachmentBytes += o.AttachmentBytes
	c.Conversations += o.Conversations
	c.Participants += o.Participants
	c.Topics += o.Topics
	c.OrphanedDMsSoftDeleted += o.OrphanedDMsSoftDeleted
}

// ChatRetentionConversationPurgeResult is the outcome of hard-deleting a
// drained soft-deleted conversation or unlinked topic.
type ChatRetentionConversationPurgeResult struct {
	// ByProject holds the deleted conversation/participant/topic counts per
	// project ID ("" when project_id is NULL).
	ByProject map[string]ChatRetentionCounts
}

// ChatRetentionPurgeResult is the outcome of one purge transaction.
type ChatRetentionPurgeResult struct {
	// ByProject holds the deleted rows per project ID.
	ByProject map[string]ChatRetentionCounts
	// UnlinkedAttachments are the attachments the purge left with no
	// message link. Their metadata rows are kept: the caller deletes the
	// bytes first and then the row (DeleteUnlinkedChatAttachment), so a
	// failed byte delete leaves the row for the attachment GC.
	UnlinkedAttachments []ChatRetentionAttachment
}

// Total sums r over every project.
func (r ChatRetentionPurgeResult) Total() ChatRetentionCounts {
	var t ChatRetentionCounts
	for _, c := range r.ByProject {
		t.Add(c)
	}
	return t
}

// FailedMessageScan is the outcome of one capped failed-message scan.
type FailedMessageScan struct {
	// Candidates are the failed agent messages found, oldest first.
	Candidates []ChatRetentionCandidate
	// Next is where the next scan resumes: the last candidate when the
	// limit cut the scan short, else the last row scanned. It equals the
	// position scanned from when the scan found no row.
	Next ChatRetentionPosition
	// Exhausted is true when no row below the cutoff remains after Next.
	Exhausted bool
}

// ChatRetentionPolicy is the policy a run applied, recorded on its row.
type ChatRetentionPolicy struct {
	MessagesRetentionDays int       `json:"messages_retention_days"`
	MainCutoff            time.Time `json:"main_cutoff"`
	// DeletedConversationGraceDays and GraceCutoff are the grace of the
	// deleted-conversation phase and the deletion time before which its
	// messages are purged.
	DeletedConversationGraceDays int       `json:"deleted_conversation_grace_days"`
	GraceCutoff                  time.Time `json:"grace_cutoff"`
}

// ChatRetentionRun is one chat_retention_runs row: the audit record of a
// retention run, with the policy and per-project counts and never a
// message ID or content.
type ChatRetentionRun struct {
	ID         string
	Trigger    string
	DryRun     bool
	StartedAt  time.Time
	FinishedAt *time.Time
	Status     string
	Actor      string
	Policy     ChatRetentionPolicy
	Counts     map[string]ChatRetentionCounts
	Error      string
}

// ChatRetentionRunFilter selects chat_retention_runs rows. Zero fields do
// not filter.
type ChatRetentionRunFilter struct {
	// Trigger keeps the runs of one trigger.
	Trigger string
	// FinishedAfter keeps the runs that finished after it (an unfinished
	// run never matches).
	FinishedAfter time.Time
	// Limit caps the rows returned; at most 500.
	Limit int
}

// ChatRetentionStore is the persistence of chat message retention (design
// chat message retention §6). The selection and the purge are raw SQL over
// the database the ent client and the web chat tables share, so one
// transaction deletes a message and every dependent row.
type ChatRetentionStore interface {
	// SelectChatRetentionCandidates returns up to limit messages created
	// before cutoff and after the position after, oldest first in
	// (created, id) order, skipping pending and deferred messages. It is
	// served by the created index; it never counts or scans the table.
	SelectChatRetentionCandidates(ctx context.Context, cutoff time.Time, after ChatRetentionPosition, limit int) ([]ChatRetentionCandidate, error)

	// PurgeChatMessages deletes the given messages with their
	// message_addressees, webchat_mention, webchat_message_ext,
	// webchat_message_attachment and webchat_message_star rows, and
	// stores cursor (none when cursor.Phase is ""), in one transaction.
	// projectOf maps each ID to its project for the counts; deleted
	// messages count under Main. Deletes are idempotent: an ID that is
	// already gone counts nothing.
	PurgeChatMessages(ctx context.Context, ids []string, projectOf map[string]string, cursor ChatRetentionCursor) (ChatRetentionPurgeResult, error)

	// ListChatRetentionDeletedConversations returns up to limit IDs of
	// conversations soft-deleted before cutoff, in ID order, after the ID
	// after ("" = from the start). Served by the partial deleted_at index.
	ListChatRetentionDeletedConversations(ctx context.Context, cutoff time.Time, after string, limit int) ([]string, error)

	// ListChatRetentionDeletedTopics returns up to limit web chat topics
	// soft-deleted before cutoff, in ID order, after the ID after ("" =
	// from the start). Served by the partial deleted_at index.
	ListChatRetentionDeletedTopics(ctx context.Context, cutoff time.Time, after string, limit int) ([]ChatRetentionDeletedTopic, error)

	// SelectChatRetentionConversationMessages returns up to limit
	// messages of one deleted conversation, skipping pending and deferred
	// messages (conversation_id = conversationID). Served by the
	// conversation_id index.
	SelectChatRetentionConversationMessages(ctx context.Context, conversationID string, limit int) ([]ChatRetentionCandidate, error)

	// SelectChatRetentionConversationPage returns up to limit messages of
	// one deleted conversation after the position after, in (created, id)
	// order, skipping pending and deferred messages, for a walk that
	// deletes nothing (the preview).
	SelectChatRetentionConversationPage(ctx context.Context, conversationID string, after ChatRetentionPosition, limit int) ([]ChatRetentionCandidate, error)

	// PurgeDeletedConversation hard-deletes a drained soft-deleted
	// conversation (deleted_at < graceCutoff) along with its
	// conversation_participants, thread_group_members, and any linked
	// soft-deleted webchat_topic (deleted_at < graceCutoff) in one
	// transaction. It is a no-op if any message (including pending or
	// deferred) still references conversationID.
	PurgeDeletedConversation(ctx context.Context, conversationID string, graceCutoff time.Time) (ChatRetentionConversationPurgeResult, error)

	// PurgeDeletedTopic hard-deletes an unlinked (NULL or empty
	// conversation_id) soft-deleted webchat_topic whose deleted_at is
	// before graceCutoff.
	PurgeDeletedTopic(ctx context.Context, topicID string, graceCutoff time.Time) (ChatRetentionConversationPurgeResult, error)

	// SoftDeleteOrphanedAgentDMs soft-deletes up to limit live direct
	// conversations (kind = 'direct', deleted_at IS NULL) whose
	// last_activity_at is before inactivityCutoff, that have at least one
	// participant, have only agent participants (principal_kind = 'agent'),
	// and none of whose agent participants still exist in agents. It stamps
	// deleted_at = deletedAt and returns per-project counts ("" when
	// project_id is NULL).
	SoftDeleteOrphanedAgentDMs(ctx context.Context, inactivityCutoff, deletedAt time.Time, limit int) (map[string]int64, error)

	// ChatAttachmentLinked reports whether any message links attachment
	// id.
	ChatAttachmentLinked(ctx context.Context, id string) (bool, error)

	// DeleteUnlinkedChatAttachment deletes the webchat_attachment row of
	// id unless a message links it again, and reports whether it deleted
	// it.
	DeleteUnlinkedChatAttachment(ctx context.Context, id string) (bool, error)

	// SelectFailedMessages scans at most scanLimit messages in
	// dispatch_state "failed" created before cutoff and after the position
	// after, oldest first in (created, id) order over the partial failed
	// index, and returns those of them with an agent recipient ("agent:"
	// prefix), up to limit. The scan cap bounds the work of one statement
	// however many failed "user:" rows sit in the range. A "user:"
	// recipient row is never returned: it reaches "failed" only by the
	// stuck-pending expiry, and is real chat history.
	SelectFailedMessages(ctx context.Context, cutoff time.Time, after ChatRetentionPosition, scanLimit, limit int) (FailedMessageScan, error)

	// PurgeFailedMessages deletes the given messages with the same
	// dependent rows as PurgeChatMessages, in one transaction, and counts
	// the messages under Failed instead of Main. It writes no cursor.
	PurgeFailedMessages(ctx context.Context, ids []string, projectOf map[string]string) (ChatRetentionPurgeResult, error)

	// GetChatRetentionCursor returns the cursor of phase, or a zero cursor
	// for phase (Position at the start) when none is stored.
	GetChatRetentionCursor(ctx context.Context, phase string) (ChatRetentionCursor, error)

	// SaveChatRetentionCursor stores cursor (upsert by phase), including
	// LastAppliedCutoff.
	SaveChatRetentionCursor(ctx context.Context, cursor ChatRetentionCursor) error

	// LatestChatRetentionRun returns the most recent run with the given
	// trigger started at or after since, or nil when there is none.
	LatestChatRetentionRun(ctx context.Context, trigger string, since time.Time) (*ChatRetentionRun, error)

	// ListChatRetentionRuns returns the runs that match filter, newest
	// first by started_at, dry runs included.
	ListChatRetentionRuns(ctx context.Context, filter ChatRetentionRunFilter) ([]ChatRetentionRun, error)

	// FailRunningChatRetentionRuns marks the runs of the given triggers that
	// are still "running" and started before before as "failed" with errMsg
	// and finished at finishedAt, and returns how many it changed. The hub
	// calls it at start for preview and manual runs a restart interrupted.
	FailRunningChatRetentionRuns(ctx context.Context, triggers []string, before time.Time, errMsg string, finishedAt time.Time) (int, error)

	// SaveChatRetentionRun inserts run when its ID is empty (setting it)
	// and otherwise updates its finished_at, status, policy, counts and
	// error.
	SaveChatRetentionRun(ctx context.Context, run *ChatRetentionRun) error

	// PruneChatRetentionRuns deletes runs started before before and
	// returns how many it deleted.
	PruneChatRetentionRuns(ctx context.Context, before time.Time) (int, error)
}
