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
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/chatretentionrun"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ChatRetentionStore implements store.ChatRetentionStore. The selection and
// the purge are raw SQL over the *sql.DB the ent client uses, which is also
// the database of the web chat tables (webchat_*), so one *sql.Tx deletes a
// message and all of its dependent rows. The SQL is the same on SQLite and
// Postgres apart from the placeholder style: every statement is an IN list
// or an index range, and DELETE ... RETURNING and INSERT ... ON CONFLICT
// exist in both dialects.
//
// Timestamps are bound as UTC time.Time values, the form the ent columns
// store (on SQLite the driver writes time.Time.String() text; ent's UTC hook
// makes ent writes UTC too), so comparisons against messages.created and
// the cursor columns agree with ent's own.
type ChatRetentionStore struct {
	client *ent.Client
	db     *sql.DB
	pg     bool
	// afterPurgeConvDelete, when non-nil in tests, runs inside
	// PurgeDeletedConversation's transaction immediately after the
	// DELETE FROM conversations statement and before the remaining-messages
	// check so tests can verify the rollback path when a message becomes
	// visible after acquiring the conversation row lock.
	afterPurgeConvDelete func(ctx context.Context, tx *sql.Tx) error
}

// NewChatRetentionStore creates a ChatRetentionStore over client and its
// underlying database.
func NewChatRetentionStore(client *ent.Client) *ChatRetentionStore {
	return &ChatRetentionStore{
		client: client,
		db:     clientDB(client),
		pg:     client.Driver().Dialect() == dialect.Postgres,
	}
}

var _ store.ChatRetentionStore = (*ChatRetentionStore)(nil)

// failedScanQuery is the statement of one failed-message scan. The
// dispatch_state filter is a literal, not a bound parameter, so the query
// textually implies the WHERE of the partial failed index: SQLite, and a
// Postgres generic plan, use a partial index only when the query proves its
// predicate without parameter values. The recipient check is the former
// DELETE's (LIKE 'agent:%', with each dialect's case rules), computed per
// row so the rows read are reported whether or not they qualify.
func (s *ChatRetentionStore) failedScanQuery(cutoff time.Time, after store.ChatRetentionPosition, scanLimit int) (string, []any) {
	query := `SELECT id, created, project_id, conversation_id,
  CASE WHEN recipient LIKE 'agent:%' THEN 1 ELSE 0 END
  FROM messages WHERE dispatch_state = '` + store.MessageDispatchFailed + `' AND created < ?`
	args := []any{cutoff.UTC()}
	if !after.IsStart() {
		c := after.Created.UTC()
		query += ` AND created >= ? AND (created > ? OR id > ?)`
		args = append(args, c, c, after.ID)
	}
	query += ` ORDER BY created, id LIMIT ?`
	args = append(args, scanLimit)
	return s.rebind(query), args
}

// placeholders returns n bind placeholders starting at bind position
// start (1-based): "?, ?, ..." on SQLite and "$start, $start+1, ..." on
// Postgres.
func (s *ChatRetentionStore) placeholders(start, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		if s.pg {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(start + i))
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// rebind rewrites the ? placeholders of query to $1.. on Postgres. Queries
// passed here contain no ? other than placeholders.
func (s *ChatRetentionStore) rebind(query string) string {
	if !s.pg {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *ChatRetentionStore) requireDB() error {
	if s.db == nil {
		return errors.New("chat retention store: no SQL database")
	}
	return nil
}

// SelectChatRetentionCandidates implements store.ChatRetentionStore.
//
// The lower bound "created >= cursor" is spelled out (besides the
// (created, id) tiebreak) so SQLite's planner gets a two-sided range on the
// created index rather than walking it from the oldest row.
func (s *ChatRetentionStore) SelectChatRetentionCandidates(ctx context.Context, cutoff time.Time, after store.ChatRetentionPosition, limit int) ([]store.ChatRetentionCandidate, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	query := `SELECT id, created, project_id, conversation_id FROM messages WHERE created < ?`
	args := []any{cutoff.UTC()}
	if !after.IsStart() {
		c := after.Created.UTC()
		query += ` AND created >= ? AND (created > ? OR id > ?)`
		args = append(args, c, c, after.ID)
	}
	query += ` AND dispatch_state NOT IN ('pending', 'deferred') ORDER BY created, id LIMIT ?`
	args = append(args, limit)
	return s.selectCandidates(ctx, "candidates", query, args, limit)
}

// selectCandidates runs a candidate selection (id, created, project_id,
// conversation_id) and scans its rows. what names the selection in errors.
func (s *ChatRetentionStore) selectCandidates(ctx context.Context, what, query string, args []any, limit int) ([]store.ChatRetentionCandidate, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("chat retention: select %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]store.ChatRetentionCandidate, 0, limit)
	for rows.Next() {
		var c store.ChatRetentionCandidate
		var conv sql.NullString
		if err := rows.Scan(&c.ID, &c.Created, &c.ProjectID, &conv); err != nil {
			return nil, fmt.Errorf("chat retention: scan %s: %w", what, err)
		}
		c.Created = c.Created.UTC()
		c.ConversationID = conv.String
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chat retention: select %s: %w", what, err)
	}
	return out, nil
}

// chatRetentionDependent is one dependent table the purge clears, keyed by
// message_id, with the counter it adds to.
type chatRetentionDependent struct {
	table string
	count func(*store.ChatRetentionCounts) *int64
}

// chatRetentionDependents lists the dependent tables in the order the purge
// clears them (design §6.3); webchat_message_attachment is handled apart
// because its attachment IDs are captured.
var chatRetentionDependents = []chatRetentionDependent{
	{"webchat_message_star", func(c *store.ChatRetentionCounts) *int64 { return &c.Stars }},
	{"webchat_message_reaction", func(c *store.ChatRetentionCounts) *int64 { return &c.Reactions }},
	{"webchat_message_reaction_rev", func(c *store.ChatRetentionCounts) *int64 { return &c.ReactionRevs }},
	{"webchat_reaction_event", func(c *store.ChatRetentionCounts) *int64 { return &c.ReactionEvents }},
	{"webchat_message_recipient", func(c *store.ChatRetentionCounts) *int64 { return &c.MessageRecipients }},
	{"webchat_mention", func(c *store.ChatRetentionCounts) *int64 { return &c.Mentions }},
	{"webchat_message_ext", func(c *store.ChatRetentionCounts) *int64 { return &c.Ext }},
}

// PurgeChatMessages implements store.ChatRetentionStore.
func (s *ChatRetentionStore) PurgeChatMessages(ctx context.Context, ids []string, projectOf map[string]string, cursor store.ChatRetentionCursor) (store.ChatRetentionPurgeResult, error) {
	res := store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}
	if err := s.requireDB(); err != nil {
		return res, err
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return res, fmt.Errorf("chat retention: begin purge: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if len(ids) > 0 {
		if err := s.purgeTx(ctx, tx, ids, projectOf, countMain, &res); err != nil {
			return store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, err
		}
	}
	if cursor.Phase != "" {
		if err := s.upsertCursor(ctx, tx, cursor); err != nil {
			return store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, fmt.Errorf("chat retention: commit purge: %w", err)
	}
	return res, nil
}

// countMain and countFailed select the counter a purge adds its deleted
// messages to.
func countMain(c *store.ChatRetentionCounts) *int64   { return &c.Main }
func countFailed(c *store.ChatRetentionCounts) *int64 { return &c.Failed }

// SelectFailedMessages implements store.ChatRetentionStore. The statement
// (failedScanQuery) ranges over the partial (created, id) WHERE
// dispatch_state = 'failed' index (message_failed_created_id), so it reads
// failed rows only, in index order, and stops after scanLimit of them.
// Failed "user:" rows are read but not returned, and the position moves
// past them, so they are not rescanned on every step.
func (s *ChatRetentionStore) SelectFailedMessages(ctx context.Context, cutoff time.Time, after store.ChatRetentionPosition, scanLimit, limit int) (store.FailedMessageScan, error) {
	out := store.FailedMessageScan{Next: after}
	if err := s.requireDB(); err != nil {
		return out, err
	}
	if scanLimit <= 0 || limit <= 0 {
		return out, nil
	}
	query, args := s.failedScanQuery(cutoff, after, scanLimit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return out, fmt.Errorf("chat retention: select failed messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	scanned, truncated := 0, false
	for rows.Next() {
		var c store.ChatRetentionCandidate
		var conv sql.NullString
		var eligible int
		if err := rows.Scan(&c.ID, &c.Created, &c.ProjectID, &conv, &eligible); err != nil {
			return out, fmt.Errorf("chat retention: scan failed messages: %w", err)
		}
		c.Created = c.Created.UTC()
		c.ConversationID = conv.String
		scanned++
		out.Next = store.ChatRetentionPosition{Created: c.Created, ID: c.ID}
		if eligible == 1 {
			out.Candidates = append(out.Candidates, c)
			if len(out.Candidates) == limit {
				truncated = true
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("chat retention: select failed messages: %w", err)
	}
	out.Exhausted = !truncated && scanned < scanLimit
	return out, nil
}

// PurgeFailedMessages implements store.ChatRetentionStore.
func (s *ChatRetentionStore) PurgeFailedMessages(ctx context.Context, ids []string, projectOf map[string]string) (store.ChatRetentionPurgeResult, error) {
	res := store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}
	if len(ids) == 0 {
		return res, nil
	}
	if err := s.requireDB(); err != nil {
		return res, err
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return res, fmt.Errorf("chat retention: begin failed-message purge: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.purgeTx(ctx, tx, ids, projectOf, countFailed, &res); err != nil {
		return store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, err
	}
	if err := tx.Commit(); err != nil {
		return store.ChatRetentionPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, fmt.Errorf("chat retention: commit failed-message purge: %w", err)
	}
	return res, nil
}

// purgeTx runs the cascade of one chunk on tx. countMessage selects the
// counter the deleted messages add to.
func (s *ChatRetentionStore) purgeTx(ctx context.Context, tx *sql.Tx, ids []string, projectOf map[string]string, countMessage func(*store.ChatRetentionCounts) *int64, res *store.ChatRetentionPurgeResult) error {
	in := s.placeholders(1, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	add := func(messageID string, f func(*store.ChatRetentionCounts) *int64) {
		p := projectOf[messageID]
		c := res.ByProject[p]
		*f(&c)++
		res.ByProject[p] = c
	}

	for _, d := range chatRetentionDependents {
		if err := s.deleteReturning(ctx, tx, "DELETE FROM "+d.table+" WHERE message_id IN ("+in+") RETURNING message_id", args, func(rows *sql.Rows) error {
			var mid string
			if err := rows.Scan(&mid); err != nil {
				return err
			}
			add(mid, d.count)
			return nil
		}); err != nil {
			return fmt.Errorf("chat retention: purge %s: %w", d.table, err)
		}
	}

	// Attachment links: capture the attachment IDs so the ones left with
	// no link can be reported. Their metadata rows stay: the caller
	// deletes the bytes after the commit, then the row.
	var attachmentIDs []string
	seenAttachment := map[string]bool{}
	if err := s.deleteReturning(ctx, tx, "DELETE FROM webchat_message_attachment WHERE message_id IN ("+in+") RETURNING message_id, attachment_id", args, func(rows *sql.Rows) error {
		var mid, aid string
		if err := rows.Scan(&mid, &aid); err != nil {
			return err
		}
		add(mid, func(c *store.ChatRetentionCounts) *int64 { return &c.Attachments })
		if !seenAttachment[aid] {
			seenAttachment[aid] = true
			attachmentIDs = append(attachmentIDs, aid)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("chat retention: purge webchat_message_attachment: %w", err)
	}

	if err := s.deleteReturning(ctx, tx, "DELETE FROM message_addressees WHERE message_id IN ("+in+") RETURNING message_id", args, func(rows *sql.Rows) error {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			return err
		}
		add(mid, func(c *store.ChatRetentionCounts) *int64 { return &c.Addressees })
		return nil
	}); err != nil {
		return fmt.Errorf("chat retention: purge message_addressees: %w", err)
	}

	var deletedIDs []string
	if err := s.deleteReturning(ctx, tx, "DELETE FROM messages WHERE id IN ("+in+") RETURNING id", args, func(rows *sql.Rows) error {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			return err
		}
		deletedIDs = append(deletedIDs, mid)
		add(mid, countMessage)
		return nil
	}); err != nil {
		return fmt.Errorf("chat retention: purge messages: %w", err)
	}

	if err := s.promoteOrphanedFanoutCopies(ctx, tx, deletedIDs); err != nil {
		return err
	}

	if len(attachmentIDs) > 0 {
		aargs := make([]any, len(attachmentIDs))
		for i, id := range attachmentIDs {
			aargs[i] = id
		}
		q := "SELECT a.id, a.project_id, a.size FROM webchat_attachment a WHERE a.id IN (" + s.placeholders(1, len(attachmentIDs)) +
			") AND NOT EXISTS (SELECT 1 FROM webchat_message_attachment l WHERE l.attachment_id = a.id)"
		rows, err := tx.QueryContext(ctx, q, aargs...)
		if err != nil {
			return fmt.Errorf("chat retention: unlinked attachments: %w", err)
		}
		for rows.Next() {
			var aid, project string
			var size int64
			if err := rows.Scan(&aid, &project, &size); err != nil {
				_ = rows.Close()
				return fmt.Errorf("chat retention: scan unlinked attachment: %w", err)
			}
			res.UnlinkedAttachments = append(res.UnlinkedAttachments, store.ChatRetentionAttachment{ID: aid, ProjectID: project, Size: size})
			c := res.ByProject[project]
			c.UnlinkedAttachments++
			res.ByProject[project] = c
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("chat retention: unlinked attachments: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("chat retention: unlinked attachments: %w", err)
		}
	}
	return nil
}

// promoteOrphanedFanoutCopies keeps conversations from losing visibility of a
// message when its primary row is purged while one or more fanout_copy=true
// rows survive (ptone/scion#10862). For each deleted primary that still has
// surviving fan-out copies, the earliest surviving copy (preferring non-failed
// rows, then conversation_seq, created, id) is promoted to a visible primary
// (fanout_copy=false, fanout_primary_id=NULL) and any remaining siblings are
// reparented to the promoted copy so a later purge of the promoted row repeats
// the handoff cleanly.
func (s *ChatRetentionStore) promoteOrphanedFanoutCopies(ctx context.Context, tx *sql.Tx, deletedIDs []string) error {
	if len(deletedIDs) == 0 {
		return nil
	}
	in := s.placeholders(1, len(deletedIDs))
	args := make([]any, len(deletedIDs))
	for i, id := range deletedIDs {
		args[i] = id
	}
	q := `SELECT id, fanout_primary_id FROM messages
  WHERE fanout_primary_id IS NOT NULL
    AND fanout_primary_id IN (` + in + `)
    AND fanout_copy = true
  ORDER BY fanout_primary_id,
    CASE WHEN dispatch_state = '` + store.MessageDispatchFailed + `' THEN 1 ELSE 0 END,
    COALESCE(conversation_seq, 0), created, id`
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("chat retention: select orphaned fanout copies: %w", err)
	}
	var promoteIDs []string
	promotedByPrimary := map[string]string{}
	reparent := map[string][]string{}
	for rows.Next() {
		var id, primaryID string
		if err := rows.Scan(&id, &primaryID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("chat retention: scan orphaned fanout copy: %w", err)
		}
		if promoted, ok := promotedByPrimary[primaryID]; !ok {
			promotedByPrimary[primaryID] = id
			promoteIDs = append(promoteIDs, id)
		} else {
			reparent[promoted] = append(reparent[promoted], id)
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("chat retention: select orphaned fanout copies: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("chat retention: select orphaned fanout copies: %w", err)
	}
	if len(promoteIDs) == 0 {
		return nil
	}

	pArgs := make([]any, len(promoteIDs))
	for i, id := range promoteIDs {
		pArgs[i] = id
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET fanout_copy = false, fanout_primary_id = NULL WHERE id IN ("+s.placeholders(1, len(promoteIDs))+")", pArgs...); err != nil {
		return fmt.Errorf("chat retention: promote orphaned fanout copies: %w", err)
	}

	firstPlaceholder := "?"
	if s.pg {
		firstPlaceholder = "$1"
	}
	for _, promoted := range promoteIDs {
		siblings := reparent[promoted]
		if len(siblings) == 0 {
			continue
		}
		rArgs := make([]any, 0, len(siblings)+1)
		rArgs = append(rArgs, promoted)
		for _, sid := range siblings {
			rArgs = append(rArgs, sid)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE messages SET fanout_primary_id = "+firstPlaceholder+" WHERE id IN ("+s.placeholders(2, len(siblings))+")", rArgs...); err != nil {
			return fmt.Errorf("chat retention: reparent sibling fanout copies: %w", err)
		}
	}
	return nil
}

// deleteReturning runs a DELETE ... RETURNING on tx and passes each
// returned row to scan. The rows are drained and closed before it returns,
// so the next statement can use the transaction's connection.
func (s *ChatRetentionStore) deleteReturning(ctx context.Context, tx *sql.Tx, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err := scan(rows); err != nil {
			_ = rows.Close()
			return err
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return rows.Err()
}

// webchatTimeArg is the bind value of a timestamp compared with a web chat
// table's time column: on SQLite those columns are RFC 3339 text written
// by the web chat store (compared as strings; a sub-second difference may
// order wrongly, which a grace measured in days does not notice), on
// Postgres TIMESTAMPTZ.
func (s *ChatRetentionStore) webchatTimeArg(t time.Time) any {
	if s.pg {
		return t.UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// deletedOrderCol is the id term of the deleted-candidate queries. Their
// filter is served by a partial deleted_at index; on SQLite, which keeps
// no planner statistics by default, "ORDER BY id LIMIT" could instead make
// the planner walk the primary key and filter every row (a whole-table
// scan). The unary + (a no-op on the value) keeps the id terms from using
// an index, so only the partial index can serve the query and the few
// deleted rows are sorted. TestChatRetentionStore_DeletedCandidatePlans
// pins the plan.
func (s *ChatRetentionStore) deletedOrderCol() string {
	if s.pg {
		return "id"
	}
	return "+id"
}

// deletedCandidatesQuery is the deleted-candidate page query of table:
// cols of the rows soft-deleted before the first bind value, after the ID
// of the second when withAfter, in ID order, limited by the last bind.
func (s *ChatRetentionStore) deletedCandidatesQuery(cols, table string, withAfter bool) string {
	query := `SELECT ` + cols + ` FROM ` + table + ` WHERE deleted_at IS NOT NULL AND deleted_at < ?`
	if withAfter {
		query += ` AND ` + s.deletedOrderCol() + ` > ?`
	}
	return s.rebind(query + ` ORDER BY ` + s.deletedOrderCol() + ` LIMIT ?`)
}

// ListChatRetentionDeletedConversations implements store.ChatRetentionStore.
func (s *ChatRetentionStore) ListChatRetentionDeletedConversations(ctx context.Context, cutoff time.Time, after string, limit int) ([]string, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	args := []any{cutoff.UTC()}
	if after != "" {
		args = append(args, after)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, s.deletedCandidatesQuery("id", "conversations", after != ""), args...)
	if err != nil {
		return nil, fmt.Errorf("chat retention: list deleted conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("chat retention: scan deleted conversation: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chat retention: list deleted conversations: %w", err)
	}
	return out, nil
}

// ListChatRetentionDeletedTopics implements store.ChatRetentionStore.
func (s *ChatRetentionStore) ListChatRetentionDeletedTopics(ctx context.Context, cutoff time.Time, after string, limit int) ([]store.ChatRetentionDeletedTopic, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	args := []any{s.webchatTimeArg(cutoff)}
	if after != "" {
		args = append(args, after)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, s.deletedCandidatesQuery("id, conversation_id", "webchat_topic", after != ""), args...)
	if err != nil {
		return nil, fmt.Errorf("chat retention: list deleted topics: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []store.ChatRetentionDeletedTopic
	for rows.Next() {
		var t store.ChatRetentionDeletedTopic
		var conv sql.NullString
		if err := rows.Scan(&t.ID, &conv); err != nil {
			return nil, fmt.Errorf("chat retention: scan deleted topic: %w", err)
		}
		t.ConversationID = conv.String
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chat retention: list deleted topics: %w", err)
	}
	return out, nil
}

// SelectChatRetentionConversationMessages implements
// store.ChatRetentionStore.
func (s *ChatRetentionStore) SelectChatRetentionConversationMessages(ctx context.Context, conversationID string, limit int) ([]store.ChatRetentionCandidate, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	if limit <= 0 || conversationID == "" {
		return nil, nil
	}
	return s.selectMessagesWhere(ctx, `conversation_id = ?`, conversationID, limit)
}

// SelectChatRetentionConversationPage implements
// store.ChatRetentionStore. The conversation_id index narrows the rows to one
// conversation; the (created, id) order is sorted within it, so a page costs
// the conversation's rows after the position. Only the preview, which cannot
// delete as it goes, pages this way; the purge reads the first rows of what is
// left.
func (s *ChatRetentionStore) SelectChatRetentionConversationPage(ctx context.Context, conversationID string, after store.ChatRetentionPosition, limit int) ([]store.ChatRetentionCandidate, error) {
	if err := s.requireDB(); err != nil {
		return nil, err
	}
	if conversationID == "" {
		return nil, errors.New("chat retention: a conversation page needs a conversation id")
	}
	if limit <= 0 {
		return nil, nil
	}
	query := `SELECT id, created, project_id, conversation_id FROM messages WHERE conversation_id = ?`
	args := []any{conversationID}
	if !after.IsStart() {
		c := after.Created.UTC()
		query += ` AND created >= ? AND (created > ? OR id > ?)`
		args = append(args, c, c, after.ID)
	}
	query += ` AND dispatch_state NOT IN ('pending', 'deferred') ORDER BY created, id LIMIT ?`
	args = append(args, limit)
	return s.selectCandidates(ctx, "conversation page", query, args, limit)
}

// selectMessagesWhere returns up to limit messages matching where (one
// bind argument, arg) that are not pending or deferred.
func (s *ChatRetentionStore) selectMessagesWhere(ctx context.Context, where string, arg any, limit int) ([]store.ChatRetentionCandidate, error) {
	query := `SELECT id, created, project_id, conversation_id FROM messages WHERE ` + where +
		` AND dispatch_state NOT IN ('pending', 'deferred') LIMIT ?`
	rows, err := s.db.QueryContext(ctx, s.rebind(query), arg, limit)
	if err != nil {
		return nil, fmt.Errorf("chat retention: select conversation messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []store.ChatRetentionCandidate
	for rows.Next() {
		var c store.ChatRetentionCandidate
		var conv sql.NullString
		if err := rows.Scan(&c.ID, &c.Created, &c.ProjectID, &conv); err != nil {
			return nil, fmt.Errorf("chat retention: scan conversation message: %w", err)
		}
		c.Created = c.Created.UTC()
		c.ConversationID = conv.String
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chat retention: select conversation messages: %w", err)
	}
	return out, nil
}

// PurgeDeletedConversation implements store.ChatRetentionStore.
//
// Delete-then-check order: deleting the conversations row first acquires its
// row lock before checking messages. Under Postgres READ COMMITTED, any
// concurrent sender holding the conversation row lock (bumpConversationSeq)
// finishes and commits before DELETE proceeds, and the subsequent SELECT on
// messages takes a fresh snapshot that sees the committed message and aborts
// the transaction (rolling back the DELETE).
func (s *ChatRetentionStore) PurgeDeletedConversation(ctx context.Context, conversationID string, graceCutoff time.Time) (store.ChatRetentionConversationPurgeResult, error) {
	empty := func() store.ChatRetentionConversationPurgeResult {
		return store.ChatRetentionConversationPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}
	}
	res := empty()
	if conversationID == "" {
		return res, nil
	}
	if err := s.requireDB(); err != nil {
		return res, err
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return res, fmt.Errorf("chat retention: begin purge deleted conversation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Delete the soft-deleted conversation row first so we serialize against
	// any concurrent sender holding the conversation row lock.
	var convDeleted bool
	var convProject string
	if err := s.deleteReturning(ctx, tx,
		s.rebind(`DELETE FROM conversations WHERE id = ? AND deleted_at IS NOT NULL AND deleted_at < ? RETURNING COALESCE(CAST(project_id AS TEXT), '')`),
		[]any{conversationID, graceCutoff.UTC()},
		func(rows *sql.Rows) error {
			convDeleted = true
			return rows.Scan(&convProject)
		}); err != nil {
		return empty(), fmt.Errorf("chat retention: hard-delete conversation: %w", err)
	}
	if s.afterPurgeConvDelete != nil {
		if err := s.afterPurgeConvDelete(ctx, tx); err != nil {
			return empty(), err
		}
	}

	// Guard: if any message (including pending/deferred or one committed by a
	// concurrent sender just before DELETE acquired the row lock) references
	// this conversation, roll back the DELETE and leave everything intact.
	var hasMsg int
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT 1 FROM messages WHERE conversation_id = ? LIMIT 1`), conversationID).Scan(&hasMsg)
	if err == nil {
		return empty(), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty(), fmt.Errorf("chat retention: check remaining messages: %w", err)
	}

	if convDeleted {
		c := res.ByProject[convProject]
		c.Conversations++
		pRes, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM conversation_participants WHERE conversation_id = ?`), conversationID)
		if err != nil {
			return empty(), fmt.Errorf("chat retention: hard-delete conversation participants: %w", err)
		}
		if n, err := pRes.RowsAffected(); err == nil {
			c.Participants += n
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM thread_group_members WHERE conversation_id = ?`), conversationID); err != nil {
			return empty(), fmt.Errorf("chat retention: hard-delete thread group members: %w", err)
		}
		res.ByProject[convProject] = c
	}

	if err := s.deleteReturning(ctx, tx,
		s.rebind(`DELETE FROM webchat_topic WHERE conversation_id = ? AND deleted_at IS NOT NULL AND deleted_at < ? RETURNING project_id`),
		[]any{conversationID, s.webchatTimeArg(graceCutoff)},
		func(rows *sql.Rows) error {
			var projectID string
			if err := rows.Scan(&projectID); err != nil {
				return err
			}
			c := res.ByProject[projectID]
			c.Topics++
			res.ByProject[projectID] = c
			return nil
		}); err != nil {
		return empty(), fmt.Errorf("chat retention: hard-delete topic: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return empty(), fmt.Errorf("chat retention: commit purge deleted conversation: %w", err)
	}
	return res, nil
}

// PurgeDeletedTopic implements store.ChatRetentionStore.
func (s *ChatRetentionStore) PurgeDeletedTopic(ctx context.Context, topicID string, graceCutoff time.Time) (store.ChatRetentionConversationPurgeResult, error) {
	res := store.ChatRetentionConversationPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}
	if topicID == "" {
		return res, nil
	}
	if err := s.requireDB(); err != nil {
		return res, err
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return res, fmt.Errorf("chat retention: begin purge deleted topic: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.deleteReturning(ctx, tx,
		s.rebind(`DELETE FROM webchat_topic WHERE id = ? AND (conversation_id IS NULL OR conversation_id = '') AND deleted_at IS NOT NULL AND deleted_at < ? RETURNING project_id`),
		[]any{topicID, s.webchatTimeArg(graceCutoff)},
		func(rows *sql.Rows) error {
			var projectID string
			if err := rows.Scan(&projectID); err != nil {
				return err
			}
			c := res.ByProject[projectID]
			c.Topics++
			res.ByProject[projectID] = c
			return nil
		}); err != nil {
		return store.ChatRetentionConversationPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, fmt.Errorf("chat retention: hard-delete unlinked topic: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return store.ChatRetentionConversationPurgeResult{ByProject: map[string]store.ChatRetentionCounts{}}, fmt.Errorf("chat retention: commit purge deleted topic: %w", err)
	}
	return res, nil
}

// SoftDeleteOrphanedAgentDMs implements store.ChatRetentionStore.
func (s *ChatRetentionStore) SoftDeleteOrphanedAgentDMs(ctx context.Context, inactivityCutoff, deletedAt time.Time, limit int) (map[string]int64, error) {
	out := map[string]int64{}
	if limit <= 0 {
		return out, nil
	}
	if err := s.requireDB(); err != nil {
		return out, err
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return out, fmt.Errorf("chat retention: begin soft-delete orphaned agent DMs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `UPDATE conversations
SET deleted_at = ?
WHERE id IN (
  SELECT c.id FROM conversations c
  WHERE c.kind = 'direct'
    AND c.deleted_at IS NULL
    AND c.last_activity_at < ?
    AND EXISTS (
      SELECT 1 FROM conversation_participants cp
      WHERE cp.conversation_id = c.id
    )
    AND NOT EXISTS (
      SELECT 1 FROM conversation_participants cp
      WHERE cp.conversation_id = c.id
        AND cp.principal_kind <> 'agent'
    )
    AND NOT EXISTS (
      SELECT 1 FROM conversation_participants cp
      JOIN agents a ON CAST(a.id AS TEXT) = cp.principal_id
      WHERE cp.conversation_id = c.id
        AND cp.principal_kind = 'agent'
    )
  ORDER BY c.last_activity_at ASC, c.id ASC
  LIMIT ?
)
RETURNING COALESCE(CAST(project_id AS TEXT), '')`

	if err := s.deleteReturning(ctx, tx, s.rebind(q), []any{deletedAt.UTC(), inactivityCutoff.UTC(), limit}, func(rows *sql.Rows) error {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			return err
		}
		out[projectID]++
		return nil
	}); err != nil {
		return nil, fmt.Errorf("chat retention: soft-delete orphaned agent DMs: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("chat retention: commit soft-delete orphaned agent DMs: %w", err)
	}
	return out, nil
}

// ChatAttachmentLinked implements store.ChatRetentionStore.
func (s *ChatRetentionStore) ChatAttachmentLinked(ctx context.Context, id string) (bool, error) {
	if err := s.requireDB(); err != nil {
		return false, err
	}
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT 1 FROM webchat_message_attachment WHERE attachment_id = ? LIMIT 1`), id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chat retention: attachment link: %w", err)
	}
	return true, nil
}

// DeleteUnlinkedChatAttachment implements store.ChatRetentionStore.
func (s *ChatRetentionStore) DeleteUnlinkedChatAttachment(ctx context.Context, id string) (bool, error) {
	if err := s.requireDB(); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM webchat_attachment WHERE id = ?
  AND NOT EXISTS (SELECT 1 FROM webchat_message_attachment l WHERE l.attachment_id = ?)`), id, id)
	if err != nil {
		return false, fmt.Errorf("chat retention: delete attachment row: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("chat retention: delete attachment row: %w", err)
	}
	return n > 0, nil
}

// chatRetentionExecer is a *sql.DB or *sql.Tx.
type chatRetentionExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// upsertCursor writes cursor on ex. It is raw SQL (not ent) so it runs in
// the purge transaction: on SQLite the pool has one connection, which the
// transaction holds.
func (s *ChatRetentionStore) upsertCursor(ctx context.Context, ex chatRetentionExecer, c store.ChatRetentionCursor) error {
	if c.Phase == "" {
		return errors.New("chat retention: cursor has no phase")
	}
	nullTime := func(t *time.Time) any {
		if t == nil || t.IsZero() {
			return nil
		}
		return t.UTC()
	}
	var created any
	if !c.Position.Created.IsZero() {
		created = c.Position.Created.UTC()
	}
	updated := c.UpdatedAt
	if updated.IsZero() {
		updated = time.Now()
	}
	q := s.rebind(`INSERT INTO chat_retention_cursors (phase, cursor_created, cursor_id, reset_at, last_applied_cutoff, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (phase) DO UPDATE SET cursor_created = excluded.cursor_created, cursor_id = excluded.cursor_id,
  reset_at = excluded.reset_at, last_applied_cutoff = excluded.last_applied_cutoff, updated_at = excluded.updated_at`)
	if _, err := ex.ExecContext(ctx, q, c.Phase, created, c.Position.ID, nullTime(c.ResetAt), nullTime(c.LastAppliedCutoff), updated.UTC()); err != nil {
		return fmt.Errorf("chat retention: save cursor: %w", err)
	}
	return nil
}

// GetChatRetentionCursor implements store.ChatRetentionStore.
func (s *ChatRetentionStore) GetChatRetentionCursor(ctx context.Context, phase string) (store.ChatRetentionCursor, error) {
	row, err := s.client.ChatRetentionCursor.Get(ctx, phase)
	if ent.IsNotFound(err) {
		return store.ChatRetentionCursor{Phase: phase}, nil
	}
	if err != nil {
		return store.ChatRetentionCursor{}, fmt.Errorf("chat retention: get cursor: %w", err)
	}
	c := store.ChatRetentionCursor{
		Phase:     row.ID,
		UpdatedAt: row.UpdatedAt.UTC(),
	}
	if row.CursorCreated != nil {
		c.Position = store.ChatRetentionPosition{Created: row.CursorCreated.UTC(), ID: row.CursorID}
	}
	if row.ResetAt != nil {
		t := row.ResetAt.UTC()
		c.ResetAt = &t
	}
	if row.LastAppliedCutoff != nil {
		t := row.LastAppliedCutoff.UTC()
		c.LastAppliedCutoff = &t
	}
	return c, nil
}

// SaveChatRetentionCursor implements store.ChatRetentionStore.
func (s *ChatRetentionStore) SaveChatRetentionCursor(ctx context.Context, cursor store.ChatRetentionCursor) error {
	if err := s.requireDB(); err != nil {
		return err
	}
	return s.upsertCursor(ctx, s.db, cursor)
}

// LatestChatRetentionRun implements store.ChatRetentionStore.
func (s *ChatRetentionStore) LatestChatRetentionRun(ctx context.Context, trigger string, since time.Time) (*store.ChatRetentionRun, error) {
	row, err := s.client.ChatRetentionRun.Query().
		Where(
			chatretentionrun.TriggerEQ(chatretentionrun.Trigger(trigger)),
			chatretentionrun.DryRun(false),
			chatretentionrun.StartedAtGTE(since.UTC()),
		).
		Order(ent.Desc(chatretentionrun.FieldStartedAt)).
		First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("chat retention: latest run: %w", err)
	}
	return chatRetentionRunFromEnt(row)
}

// chatRetentionRunListMax caps ListChatRetentionRuns.
const chatRetentionRunListMax = 500

// ListChatRetentionRuns implements store.ChatRetentionStore.
func (s *ChatRetentionStore) ListChatRetentionRuns(ctx context.Context, filter store.ChatRetentionRunFilter) ([]store.ChatRetentionRun, error) {
	q := s.client.ChatRetentionRun.Query()
	if filter.Trigger != "" {
		q = q.Where(chatretentionrun.TriggerEQ(chatretentionrun.Trigger(filter.Trigger)))
	}
	if !filter.FinishedAfter.IsZero() {
		q = q.Where(chatretentionrun.FinishedAtGT(filter.FinishedAfter.UTC()))
	}
	limit := filter.Limit
	if limit <= 0 || limit > chatRetentionRunListMax {
		limit = chatRetentionRunListMax
	}
	rows, err := q.Order(ent.Desc(chatretentionrun.FieldStartedAt)).Limit(limit).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("chat retention: list runs: %w", err)
	}
	out := make([]store.ChatRetentionRun, 0, len(rows))
	for _, row := range rows {
		r, err := chatRetentionRunFromEnt(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, nil
}

func chatRetentionRunFromEnt(row *ent.ChatRetentionRun) (*store.ChatRetentionRun, error) {
	r := &store.ChatRetentionRun{
		ID:        row.ID.String(),
		Trigger:   string(row.Trigger),
		DryRun:    row.DryRun,
		StartedAt: row.StartedAt.UTC(),
		Status:    string(row.Status),
	}
	if row.FinishedAt != nil {
		t := row.FinishedAt.UTC()
		r.FinishedAt = &t
	}
	if row.Actor != nil {
		r.Actor = *row.Actor
	}
	if row.Error != nil {
		r.Error = *row.Error
	}
	if len(row.Policy) > 0 {
		if err := json.Unmarshal(row.Policy, &r.Policy); err != nil {
			return nil, fmt.Errorf("chat retention: run %s policy: %w", r.ID, err)
		}
	}
	if len(row.Counts) > 0 {
		if err := json.Unmarshal(row.Counts, &r.Counts); err != nil {
			return nil, fmt.Errorf("chat retention: run %s counts: %w", r.ID, err)
		}
	}
	return r, nil
}

// SaveChatRetentionRun implements store.ChatRetentionStore.
func (s *ChatRetentionStore) SaveChatRetentionRun(ctx context.Context, run *store.ChatRetentionRun) error {
	if run == nil {
		return errors.New("chat retention: nil run")
	}
	policy := run.Policy
	policy.MainCutoff = policy.MainCutoff.UTC()
	policyDoc, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("chat retention: encode run policy: %w", err)
	}
	counts := run.Counts
	if counts == nil {
		counts = map[string]store.ChatRetentionCounts{}
	}
	countsDoc, err := json.Marshal(counts)
	if err != nil {
		return fmt.Errorf("chat retention: encode run counts: %w", err)
	}
	var finished *time.Time
	if run.FinishedAt != nil {
		t := run.FinishedAt.UTC()
		finished = &t
	}
	status := run.Status
	if status == "" {
		status = store.ChatRetentionStatusRunning
	}

	if run.ID == "" {
		create := s.client.ChatRetentionRun.Create().
			SetTrigger(chatretentionrun.Trigger(run.Trigger)).
			SetDryRun(run.DryRun).
			SetStartedAt(run.StartedAt.UTC()).
			SetNillableFinishedAt(finished).
			SetStatus(chatretentionrun.Status(status)).
			SetPolicy(policyDoc).
			SetCounts(countsDoc)
		if run.Actor != "" {
			create.SetActor(run.Actor)
		}
		if run.Error != "" {
			create.SetError(run.Error)
		}
		row, err := create.Save(ctx)
		if err != nil {
			return fmt.Errorf("chat retention: create run: %w", err)
		}
		run.ID = row.ID.String()
		return nil
	}

	id, err := uuid.Parse(run.ID)
	if err != nil {
		return fmt.Errorf("chat retention: run id %q: %w", run.ID, err)
	}
	upd := s.client.ChatRetentionRun.UpdateOneID(id).
		SetNillableFinishedAt(finished).
		SetStatus(chatretentionrun.Status(status)).
		SetPolicy(policyDoc).
		SetCounts(countsDoc)
	if run.Error != "" {
		upd.SetError(run.Error)
	} else {
		upd.ClearError()
	}
	if err := upd.Exec(ctx); err != nil {
		return fmt.Errorf("chat retention: update run: %w", err)
	}
	return nil
}

// FailRunningChatRetentionRuns implements store.ChatRetentionStore.
func (s *ChatRetentionStore) FailRunningChatRetentionRuns(ctx context.Context, triggers []string, before time.Time, errMsg string, finishedAt time.Time) (int, error) {
	if len(triggers) == 0 {
		return 0, nil
	}
	ts := make([]chatretentionrun.Trigger, len(triggers))
	for i, t := range triggers {
		ts[i] = chatretentionrun.Trigger(t)
	}
	n, err := s.client.ChatRetentionRun.Update().
		Where(
			chatretentionrun.StatusEQ(chatretentionrun.StatusRunning),
			chatretentionrun.TriggerIn(ts...),
			chatretentionrun.StartedAtLT(before.UTC()),
		).
		SetStatus(chatretentionrun.StatusFailed).
		SetError(errMsg).
		SetFinishedAt(finishedAt.UTC()).
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("chat retention: fail interrupted runs: %w", err)
	}
	return n, nil
}

// PruneChatRetentionRuns implements store.ChatRetentionStore.
func (s *ChatRetentionStore) PruneChatRetentionRuns(ctx context.Context, before time.Time) (int, error) {
	n, err := s.client.ChatRetentionRun.Delete().
		Where(chatretentionrun.StartedAtLT(before.UTC())).
		Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("chat retention: prune runs: %w", err)
	}
	return n, nil
}
