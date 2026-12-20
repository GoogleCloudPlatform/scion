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

package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

// HTML discussion thread states.
const (
	HTMLThreadStateOpen   = "open"
	HTMLThreadStateClosed = "closed"
)

// HTML discussion notice delivery states.
const (
	HTMLNoticeStatePending    = "pending"
	HTMLNoticeStateClaimed    = "claimed"
	HTMLNoticeStateDelivered  = "delivered"
	HTMLNoticeStateSuppressed = "suppressed"
	HTMLNoticeStateFailed     = "failed"
)

// HTML discussion retention and quota defaults.
const (
	HTMLPendingTTL                  = 30 * 24 * time.Hour
	HTMLOperationReceiptTTL         = 24 * time.Hour
	HTMLNoticeTTL                   = 24 * time.Hour
	MaxHTMLPendingPerActor          = 200
	MaxHTMLSubmitItems              = 50
	MaxHTMLCommentBodyRunes         = 4000
	MaxHTMLCommentsByIDs            = 50
	DefaultHTMLThreadLimit          = 50
	MaxHTMLThreadLimit              = 100
	MaxHTMLAnchorElementPathDepth   = 64
	MaxHTMLAnchorQuoteRunes         = 1024
	MaxHTMLAnchorContextRunes       = 32
	HTMLPresenceTTL                 = 45 * time.Second
	MaxHTMLPresenceTabsPerPrincipal = 8
	MaxHTMLMentionRecipients        = 10
)

// HTML discussion store errors.
var (
	ErrHTMLPendingConflict     = errors.New("artifacts: html pending item conflict")
	ErrHTMLPendingExpired      = errors.New("artifacts: html pending item expired")
	ErrHTMLOperationConflict   = errors.New("artifacts: html operation digest conflict")
	ErrHTMLStalePublication    = errors.New("artifacts: html discussion stale publication")
	ErrHTMLThreadClosed        = errors.New("artifacts: html discussion thread closed")
	ErrHTMLForbidden           = errors.New("artifacts: html discussion action forbidden")
	ErrHTMLTooManyPending      = errors.New("artifacts: too many pending html comments")
	ErrHTMLInvalidReplyTo      = errors.New("artifacts: reply target not in thread")
	ErrHTMLTagConflict         = errors.New("artifacts: html thread already has a conflicting tag")
	ErrHTMLTagIneligible       = errors.New("artifacts: html thread anchor cannot be upgraded to a tag")
	ErrHTMLThreadConflict      = errors.New("artifacts: html thread revision conflict")
	ErrHTMLTooManyPresenceTabs = errors.New("artifacts: too many live presence tabs")
	ErrHTMLInvalidMentions     = errors.New("artifacts: invalid or ineligible html mentions")
)

// HTMLThreadConflictError reports a thread revision mismatch on mutation.
type HTMLThreadConflictError struct {
	ThreadID  string
	StoredRev int
}

func (e *HTMLThreadConflictError) Error() string {
	return fmt.Sprintf("%s: thread %s stored rev %d", ErrHTMLThreadConflict, e.ThreadID, e.StoredRev)
}

func (e *HTMLThreadConflictError) Unwrap() error { return ErrHTMLThreadConflict }

// HTMLStalePublicationError is returned when expectedCurrentSeq does not match
// the artifact's current_seq at submit time.
type HTMLStalePublicationError struct {
	CurrentSeq int
}

func (e *HTMLStalePublicationError) Error() string {
	return fmt.Sprintf("%s: current seq is %d", ErrHTMLStalePublication, e.CurrentSeq)
}

func (e *HTMLStalePublicationError) Unwrap() error { return ErrHTMLStalePublication }

// HTMLPendingConflictError reports which pending item conflicted on revision or
// ownership/state.
type HTMLPendingConflictError struct {
	ItemID    string
	StoredRev int
}

func (e *HTMLPendingConflictError) Error() string {
	return fmt.Sprintf("%s: item %s stored rev %d", ErrHTMLPendingConflict, e.ItemID, e.StoredRev)
}

func (e *HTMLPendingConflictError) Unwrap() error { return ErrHTMLPendingConflict }

// HTMLAnchorPoint is an optional normalized relative point [0, 1] within an
// untagged element anchor.
type HTMLAnchorPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// HTMLSubmitConflict describes one per-item conflict discovered during
// SubmitHTMLDiscussion so the caller can revise or remove affected items
// without losing pending work.
type HTMLSubmitConflict struct {
	ItemID     string `json:"itemId"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	StoredRev  int    `json:"storedRev,omitempty"`
	CurrentSeq int    `json:"currentSeq,omitempty"`
	ThreadID   string `json:"threadId,omitempty"`
}

// HTMLSubmitConflictError carries all per-item conflicts discovered during an
// atomic SubmitHTMLDiscussion rollback while unwrapping to the primary sentinel
// error.
type HTMLSubmitConflictError struct {
	Code       string
	Message    string
	CurrentSeq int
	ItemID     string
	StoredRev  int
	Conflicts  []HTMLSubmitConflict
	Cause      error
}

func (e *HTMLSubmitConflictError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return fmt.Sprintf("artifacts: html submit conflict (%s): %s", e.Code, e.Message)
}

func (e *HTMLSubmitConflictError) Unwrap() error { return e.Cause }

// HTMLAnchor is the immutable anchor stored on a thread or pending root item.
type HTMLAnchor struct {
	Kind         string           `json:"kind"`
	File         string           `json:"file"`
	Tag          string           `json:"tag,omitempty"`
	Label        string           `json:"label,omitempty"`
	Excerpt      string           `json:"excerpt,omitempty"`
	ElementPath  []int            `json:"elementPath,omitempty"`
	Point        *HTMLAnchorPoint `json:"point,omitempty"`
	Quote        string           `json:"quote,omitempty"`
	Prefix       string           `json:"prefix,omitempty"`
	Suffix       string           `json:"suffix,omitempty"`
	StartOffset  *int             `json:"startOffset,omitempty"`
	EndOffset    *int             `json:"endOffset,omitempty"`
	QuoteConsent bool             `json:"quoteConsent,omitempty"`
}

// AssociateHTMLThreadTagInput is passed to Store.AssociateHTMLThreadTag for the
// one-time upgrade of an untagged element thread to a verified static tag.
type AssociateHTMLThreadTagInput struct {
	ArtifactID  string
	ThreadID    string
	TargetSeq   int
	Tag         string
	ExpectedRev int
	ActorKind   string
	ActorRef    string
	Now         time.Time
}

// HTMLMention is a typed principal mention span in a comment body.
// DisplayName is populated on reads from PrincipalNamer and never trusted from
// client write input.
type HTMLMention struct {
	Kind        string `json:"kind"`
	Ref         string `json:"ref"`
	Start       int    `json:"start"`
	End         int    `json:"end"`
	DisplayName string `json:"displayName,omitempty"`
}

// HTMLThread is a row of artifact_html_thread.
type HTMLThread struct {
	ID               string
	ArtifactID       string
	OriginalSeq      int
	Anchor           HTMLAnchor
	FollowingTag     string
	FollowingFromSeq *int
	LinkedByKind     string
	LinkedByRef      string
	State            string
	Rev              int
	LastActivityAt   time.Time
	ClosedByKind     string
	ClosedByRef      string
	ClosedAt         *time.Time
	CreatedAt        time.Time
}

// HTMLThreadSummary pairs a thread with its root comment and reply count.
type HTMLThreadSummary struct {
	Thread     HTMLThread
	Root       HTMLComment
	ReplyCount int
}

// HTMLComment is a row of artifact_html_comment.
type HTMLComment struct {
	ID         string
	ArtifactID string
	ThreadID   string
	AuthorKind string
	AuthorRef  string
	StartedSeq int
	ViewedSeq  int
	Ordinal    int
	ReplyToID  string
	Body       string
	Mentions   []HTMLMention
	ComposedAt time.Time
	PostedAt   time.Time
}

// HTMLCommentWithThread pairs a comment with its owning thread metadata for
// direct retrieval via GET /comments?ids=...
type HTMLCommentWithThread struct {
	Comment HTMLComment
	Thread  HTMLThread
}

// HTMLPendingItem is a row of artifact_html_pending.
type HTMLPendingItem struct {
	ID            string
	ArtifactID    string
	AuthorKind    string
	AuthorRef     string
	StartedSeq    int
	InitialAnchor HTMLAnchor
	ViewedSeq     int
	Rev           int
	Anchor        *HTMLAnchor
	ThreadID      string
	ReplyToID     string
	Body          string
	Mentions      []HTMLMention
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// HTMLPendingDiscardSpec identifies one pending item and expected revision for
// atomic discard.
type HTMLPendingDiscardSpec struct {
	ID          string `json:"id"`
	ExpectedRev int    `json:"expectedRev"`
}

// HTMLSubmitItemSpec identifies one pending item to consume in an atomic submit.
type HTMLSubmitItemSpec struct {
	ID                string `json:"id"`
	ExpectedRev       int    `json:"expectedRev"`
	CheckedAgainstSeq *int   `json:"checkedAgainstSeq,omitempty"`
}

// HTMLSubmitInput is passed to Store.SubmitHTMLDiscussion.
type HTMLSubmitInput struct {
	ArtifactID         string
	ActorKind          string
	ActorRef           string
	OperationID        string
	RequestDigest      string
	ViewedSeq          int
	ExpectedCurrentSeq int
	Items              []HTMLSubmitItemSpec
	Now                time.Time
	// ValidateActorInTx, when non-nil, revalidates the caller's review-write
	// authority purely in memory against the locked artifact row and live
	// grants inside the transaction. Implementations MUST NOT invoke DB-backed
	// policy checks inside tx (SQLite MaxOpenConns=1).
	ValidateActorInTx func(txArt *Artifact, txGrants []Grant, now time.Time) (canComment, canPublish bool)
	// ValidateMentionsInTx, when non-nil and submitted items contain non-self
	// mentions, is invoked under lockLiveArtifact with the artifact's current
	// scope/owner and tx-locked grants so database-backed access conditions are
	// revalidated without holding locks across external calls.
	ValidateMentionsInTx func(ctx context.Context, artifact *Artifact, grants []Grant, mentions []MentionPrincipalRef) error
}

// SetHTMLThreadStateInput is passed to Store.SetHTMLThreadState.
type SetHTMLThreadStateInput struct {
	ArtifactID  string
	ThreadID    string
	State       string
	ExpectedRev int
	ActorKind   string
	ActorRef    string
	CanComment  bool
	CanPublish  bool
	Now         time.Time
	// ValidateActorInTx, when non-nil, revalidates the caller's review-write
	// and publish authority purely in memory against the locked artifact row
	// and live grants inside the transaction. Implementations MUST NOT invoke
	// DB-backed policy checks inside tx (SQLite MaxOpenConns=1).
	ValidateActorInTx func(txArt *Artifact, txGrants []Grant, now time.Time) (canComment, canPublish bool)
}

// SetHTMLThreadStateResult is returned by Store.SetHTMLThreadState.
type SetHTMLThreadStateResult struct {
	Thread       HTMLThread
	Revision     int64
	Changed      bool
	CanComment   bool
	CanPublish   bool
	IsRootAuthor bool
}

// HTMLSubmitResult is returned by Store.SubmitHTMLDiscussion (and stored in
// artifact_html_operation for idempotent replay).
type HTMLSubmitResult struct {
	CommentIDs []string `json:"commentIds"`
	ThreadIDs  []string `json:"threadIds"`
	Revision   int64    `json:"revision"`
	ViewedSeq  int      `json:"viewedSeq"`
	Replayed   bool     `json:"-"`
	// NoticeQueued is true when a new owner notice row was inserted on this
	// commit (false on replay or self-submission).
	NoticeQueued bool `json:"-"`
	// FulfilledRequestID is set when this submission atomically fulfilled the
	// actor's open review request on the current publication.
	FulfilledRequestID string `json:"-"`
}

// HTMLThreadCursor is the keyset pagination cursor for ListHTMLThreads.
type HTMLThreadCursor struct {
	LastActivityAt time.Time `json:"t"`
	ID             string    `json:"id"`
}

// HTMLThreadQuery filters ListHTMLThreads.
type HTMLThreadQuery struct {
	ArtifactID     string
	State          string // "open", "closed", or "all"
	MaxOriginalSeq int    // when > 0, restricts to threads with original_seq <= MaxOriginalSeq
	MineKind       string
	MineRef        string
	After          *HTMLThreadCursor
	Limit          int
}

// HTMLPresenceRow is a row of artifact_html_presence.
type HTMLPresenceRow struct {
	ArtifactID    string
	PrincipalKind string
	PrincipalRef  string
	TabID         string
	ViewedSeq     int
	ExpiresAt     time.Time
}

// HTMLNotice is a row of artifact_html_notice.
type HTMLNotice struct {
	DeliveryID    string
	OperationID   string
	ArtifactID    string
	ActorKind     string
	ActorRef      string
	RecipientKind string
	RecipientRef  string
	CommentIDs    []string
	ViewedSeq     int
	State         string
	AttemptCount  int
	NextAttemptAt time.Time
	LeaseToken    string
	LeaseExpires  *time.Time
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

// migrationHTMLDiscussion adds the additive HTML artifact discussion tables
// (ptone/scion#11659, Phase 1 ptone/scion#11944). Purely additive: no
// DowngradeFloor bump.
const migrationHTMLDiscussion = "0019_html_discussion"

const sqliteHTMLDiscussion = `
CREATE TABLE IF NOT EXISTS artifact_html_thread (
    id                 TEXT PRIMARY KEY,
    artifact_id        TEXT NOT NULL REFERENCES artifact (id),
    original_seq       INTEGER NOT NULL,
    anchor_json        TEXT NOT NULL,
    following_tag      TEXT,
    following_from_seq INTEGER,
    linked_by_kind     TEXT,
    linked_by_ref      TEXT,
    state              TEXT NOT NULL,
    rev                INTEGER NOT NULL,
    last_activity_at   TEXT NOT NULL,
    closed_by_kind     TEXT,
    closed_by_ref      TEXT,
    closed_at          TEXT,
    created_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_thread_list
    ON artifact_html_thread (artifact_id, state, last_activity_at, id);
CREATE INDEX IF NOT EXISTS idx_artifact_html_thread_tag
    ON artifact_html_thread (artifact_id, following_tag);

CREATE TABLE IF NOT EXISTS artifact_html_comment (
    id          TEXT PRIMARY KEY,
    artifact_id TEXT NOT NULL REFERENCES artifact (id),
    thread_id   TEXT NOT NULL REFERENCES artifact_html_thread (id),
    author_kind TEXT NOT NULL,
    author_ref  TEXT NOT NULL,
    started_seq INTEGER NOT NULL,
    viewed_seq  INTEGER NOT NULL,
    ordinal     INTEGER NOT NULL,
    reply_to_id TEXT,
    body        TEXT NOT NULL,
    composed_at TEXT NOT NULL,
    posted_at   TEXT NOT NULL,
    UNIQUE (thread_id, ordinal)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_comment_artifact
    ON artifact_html_comment (artifact_id, posted_at, id);

CREATE TABLE IF NOT EXISTS artifact_html_mention (
    comment_id   TEXT NOT NULL REFERENCES artifact_html_comment (id),
    artifact_id  TEXT NOT NULL REFERENCES artifact (id),
    target_kind  TEXT NOT NULL,
    target_ref   TEXT NOT NULL,
    start_offset INTEGER NOT NULL,
    end_offset   INTEGER NOT NULL,
    PRIMARY KEY (comment_id, start_offset)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_mention_artifact
    ON artifact_html_mention (artifact_id);

CREATE TABLE IF NOT EXISTS artifact_html_pending (
    id                  TEXT PRIMARY KEY,
    artifact_id         TEXT NOT NULL REFERENCES artifact (id),
    author_kind         TEXT NOT NULL,
    author_ref          TEXT NOT NULL,
    started_seq         INTEGER NOT NULL,
    initial_anchor_json TEXT NOT NULL,
    viewed_seq          INTEGER NOT NULL,
    rev                 INTEGER NOT NULL,
    anchor_json         TEXT,
    thread_id           TEXT,
    reply_to_id         TEXT,
    body                TEXT NOT NULL,
    mentions_json       TEXT NOT NULL,
    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_pending_author
    ON artifact_html_pending (artifact_id, author_kind, author_ref, viewed_seq);
CREATE INDEX IF NOT EXISTS idx_artifact_html_pending_principal
    ON artifact_html_pending (author_kind, author_ref, updated_at);
CREATE INDEX IF NOT EXISTS idx_artifact_html_pending_reap
    ON artifact_html_pending (updated_at);

CREATE TABLE IF NOT EXISTS artifact_html_presence (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    principal_kind TEXT NOT NULL,
    principal_ref  TEXT NOT NULL,
    tab_id         TEXT NOT NULL,
    viewed_seq     INTEGER NOT NULL,
    expires_at     TEXT NOT NULL,
    PRIMARY KEY (artifact_id, principal_kind, principal_ref, tab_id)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_presence_expiry
    ON artifact_html_presence (expires_at);

CREATE TABLE IF NOT EXISTS artifact_html_change (
    artifact_id TEXT PRIMARY KEY REFERENCES artifact (id),
    revision    INTEGER NOT NULL,
    updated_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS artifact_html_operation (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    actor_kind     TEXT NOT NULL,
    actor_ref      TEXT NOT NULL,
    operation_id   TEXT NOT NULL,
    request_digest TEXT NOT NULL,
    result_json    TEXT NOT NULL,
    expires_at     TEXT NOT NULL,
    PRIMARY KEY (artifact_id, actor_kind, actor_ref, operation_id)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_operation_expiry
    ON artifact_html_operation (expires_at);

CREATE TABLE IF NOT EXISTS artifact_html_notice (
    delivery_id      TEXT PRIMARY KEY,
    operation_id     TEXT NOT NULL,
    artifact_id      TEXT NOT NULL REFERENCES artifact (id),
    actor_kind       TEXT NOT NULL,
    actor_ref        TEXT NOT NULL,
    recipient_kind   TEXT NOT NULL,
    recipient_ref    TEXT NOT NULL,
    comment_ids_json TEXT NOT NULL,
    viewed_seq       INTEGER NOT NULL,
    state            TEXT NOT NULL,
    attempt_count    INTEGER NOT NULL,
    next_attempt_at  TEXT NOT NULL,
    lease_token      TEXT,
    lease_expires_at TEXT,
    created_at       TEXT NOT NULL,
    expires_at       TEXT NOT NULL,
    UNIQUE (operation_id, artifact_id, actor_kind, actor_ref, recipient_kind, recipient_ref)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_notice_due
    ON artifact_html_notice (state, next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_artifact_html_notice_artifact
    ON artifact_html_notice (artifact_id);
`

const postgresHTMLDiscussion = `
CREATE TABLE IF NOT EXISTS artifact_html_thread (
    id                 TEXT PRIMARY KEY,
    artifact_id        TEXT NOT NULL REFERENCES artifact (id),
    original_seq       INTEGER NOT NULL,
    anchor_json        TEXT NOT NULL,
    following_tag      TEXT,
    following_from_seq INTEGER,
    linked_by_kind     TEXT,
    linked_by_ref      TEXT,
    state              TEXT NOT NULL,
    rev                INTEGER NOT NULL,
    last_activity_at   TIMESTAMPTZ NOT NULL,
    closed_by_kind     TEXT,
    closed_by_ref      TEXT,
    closed_at          TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_thread_list
    ON artifact_html_thread (artifact_id, state, last_activity_at, id);
CREATE INDEX IF NOT EXISTS idx_artifact_html_thread_tag
    ON artifact_html_thread (artifact_id, following_tag);

CREATE TABLE IF NOT EXISTS artifact_html_comment (
    id          TEXT PRIMARY KEY,
    artifact_id TEXT NOT NULL REFERENCES artifact (id),
    thread_id   TEXT NOT NULL REFERENCES artifact_html_thread (id),
    author_kind TEXT NOT NULL,
    author_ref  TEXT NOT NULL,
    started_seq INTEGER NOT NULL,
    viewed_seq  INTEGER NOT NULL,
    ordinal     INTEGER NOT NULL,
    reply_to_id TEXT,
    body        TEXT NOT NULL,
    composed_at TIMESTAMPTZ NOT NULL,
    posted_at   TIMESTAMPTZ NOT NULL,
    UNIQUE (thread_id, ordinal)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_comment_artifact
    ON artifact_html_comment (artifact_id, posted_at, id);

CREATE TABLE IF NOT EXISTS artifact_html_mention (
    comment_id   TEXT NOT NULL REFERENCES artifact_html_comment (id),
    artifact_id  TEXT NOT NULL REFERENCES artifact (id),
    target_kind  TEXT NOT NULL,
    target_ref   TEXT NOT NULL,
    start_offset INTEGER NOT NULL,
    end_offset   INTEGER NOT NULL,
    PRIMARY KEY (comment_id, start_offset)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_mention_artifact
    ON artifact_html_mention (artifact_id);

CREATE TABLE IF NOT EXISTS artifact_html_pending (
    id                  TEXT PRIMARY KEY,
    artifact_id         TEXT NOT NULL REFERENCES artifact (id),
    author_kind         TEXT NOT NULL,
    author_ref          TEXT NOT NULL,
    started_seq         INTEGER NOT NULL,
    initial_anchor_json TEXT NOT NULL,
    viewed_seq          INTEGER NOT NULL,
    rev                 INTEGER NOT NULL,
    anchor_json         TEXT,
    thread_id           TEXT,
    reply_to_id         TEXT,
    body                TEXT NOT NULL,
    mentions_json       TEXT NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_pending_author
    ON artifact_html_pending (artifact_id, author_kind, author_ref, viewed_seq);
CREATE INDEX IF NOT EXISTS idx_artifact_html_pending_principal
    ON artifact_html_pending (author_kind, author_ref, updated_at);
CREATE INDEX IF NOT EXISTS idx_artifact_html_pending_reap
    ON artifact_html_pending (updated_at);

CREATE TABLE IF NOT EXISTS artifact_html_presence (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    principal_kind TEXT NOT NULL,
    principal_ref  TEXT NOT NULL,
    tab_id         TEXT NOT NULL,
    viewed_seq     INTEGER NOT NULL,
    expires_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (artifact_id, principal_kind, principal_ref, tab_id)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_presence_expiry
    ON artifact_html_presence (expires_at);

CREATE TABLE IF NOT EXISTS artifact_html_change (
    artifact_id TEXT PRIMARY KEY REFERENCES artifact (id),
    revision    BIGINT NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS artifact_html_operation (
    artifact_id    TEXT NOT NULL REFERENCES artifact (id),
    actor_kind     TEXT NOT NULL,
    actor_ref      TEXT NOT NULL,
    operation_id   TEXT NOT NULL,
    request_digest TEXT NOT NULL,
    result_json    TEXT NOT NULL,
    expires_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (artifact_id, actor_kind, actor_ref, operation_id)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_operation_expiry
    ON artifact_html_operation (expires_at);

CREATE TABLE IF NOT EXISTS artifact_html_notice (
    delivery_id      TEXT PRIMARY KEY,
    operation_id     TEXT NOT NULL,
    artifact_id      TEXT NOT NULL REFERENCES artifact (id),
    actor_kind       TEXT NOT NULL,
    actor_ref        TEXT NOT NULL,
    recipient_kind   TEXT NOT NULL,
    recipient_ref    TEXT NOT NULL,
    comment_ids_json TEXT NOT NULL,
    viewed_seq       INTEGER NOT NULL,
    state            TEXT NOT NULL,
    attempt_count    INTEGER NOT NULL,
    next_attempt_at  TIMESTAMPTZ NOT NULL,
    lease_token      TEXT,
    lease_expires_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL,
    expires_at       TIMESTAMPTZ NOT NULL,
    UNIQUE (operation_id, artifact_id, actor_kind, actor_ref, recipient_kind, recipient_ref)
);
CREATE INDEX IF NOT EXISTS idx_artifact_html_notice_due
    ON artifact_html_notice (state, next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_artifact_html_notice_artifact
    ON artifact_html_notice (artifact_id);
`

// htmlPendingLockClass serializes per-principal pending quota checks on
// Postgres via pg_advisory_xact_lock (distinct from reviewDraftLockClass).
const htmlPendingLockClass int32 = 0x61726870 // "arhp"

// CreateHTMLPending implements Store.
func (s *sqlStore) CreateHTMLPending(ctx context.Context, item HTMLPendingItem, operationID, requestDigest string, now time.Time, maxPerActor int) (HTMLPendingItem, bool, error) {
	if item.ArtifactID == "" || item.AuthorKind == "" || item.AuthorRef == "" || operationID == "" {
		return HTMLPendingItem{}, false, errors.New("artifacts: CreateHTMLPending requires artifact, author, and operationID")
	}
	if maxPerActor <= 0 {
		maxPerActor = MaxHTMLPendingPerActor
	}
	at := now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: begin html pending create: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, item.ArtifactID); err != nil {
		return HTMLPendingItem{}, false, err
	}

	// Check operation replay receipt first.
	var storedDigest, resultJSON string
	var opExpires dbTime
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT request_digest, result_json, expires_at
		FROM artifact_html_operation
		WHERE artifact_id = ? AND actor_kind = ? AND actor_ref = ? AND operation_id = ?`),
		item.ArtifactID, item.AuthorKind, item.AuthorRef, operationID).Scan(&storedDigest, &resultJSON, &opExpires)
	if err == nil {
		if storedDigest != requestDigest {
			return HTMLPendingItem{}, false, ErrHTMLOperationConflict
		}
		var receipt struct {
			ID string `json:"id"`
		}
		if uerr := json.Unmarshal([]byte(resultJSON), &receipt); uerr != nil || receipt.ID == "" {
			return HTMLPendingItem{}, false, fmt.Errorf("artifacts: decode html pending receipt: %w", uerr)
		}
		existing, gerr := s.getHTMLPendingTx(ctx, tx, item.ArtifactID, receipt.ID, item.AuthorKind, item.AuthorRef)
		if gerr != nil {
			if errors.Is(gerr, ErrNotFound) {
				// Already consumed or discarded after initial create; return
				// minimal receipt identity so caller sees idempotent result.
				return HTMLPendingItem{
					ID:         receipt.ID,
					ArtifactID: item.ArtifactID,
					AuthorKind: item.AuthorKind,
					AuthorRef:  item.AuthorRef,
				}, true, nil
			}
			return HTMLPendingItem{}, false, gerr
		}
		return existing, true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: lookup html pending receipt: %w", err)
	}

	// If reply, verify thread exists on this artifact and is visible at viewedSeq
	// (and replyTo belongs to it). Closed threads accept private reply drafts;
	// posting the reply via SubmitHTMLDiscussion atomically reopens the thread.
	if item.ThreadID != "" {
		var origSeq int
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT original_seq FROM artifact_html_thread
			WHERE id = ? AND artifact_id = ?`), item.ThreadID, item.ArtifactID).Scan(&origSeq)
		if errors.Is(err, sql.ErrNoRows) {
			return HTMLPendingItem{}, false, ErrNotFound
		}
		if err != nil {
			return HTMLPendingItem{}, false, fmt.Errorf("artifacts: check html thread: %w", err)
		}
		if item.ViewedSeq < origSeq {
			return HTMLPendingItem{}, false, ErrNotFound
		}
		if item.ReplyToID != "" {
			var found int
			if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_html_comment
				WHERE id = ? AND thread_id = ? AND artifact_id = ?`),
				item.ReplyToID, item.ThreadID, item.ArtifactID).Scan(&found); err != nil {
				return HTMLPendingItem{}, false, fmt.Errorf("artifacts: check html reply target: %w", err)
			}
			if found == 0 {
				return HTMLPendingItem{}, false, ErrHTMLInvalidReplyTo
			}
		}
	}

	// Serialize per-principal quota check after artifact lock.
	if s.dialect == dialectPostgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`,
			htmlPendingLockClass, PrincipalRef(item.AuthorKind, item.AuthorRef)); err != nil {
			return HTMLPendingItem{}, false, fmt.Errorf("artifacts: lock html pending quota: %w", err)
		}
	}
	var count int
	expiredCutoff := at.Add(-HTMLPendingTTL)
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_html_pending
		WHERE author_kind = ? AND author_ref = ? AND updated_at > ?`),
		item.AuthorKind, item.AuthorRef, s.timeArg(expiredCutoff)).Scan(&count); err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: count html pending: %w", err)
	}
	if count >= maxPerActor {
		return HTMLPendingItem{}, false, ErrHTMLTooManyPending
	}

	id := uuid.NewString()
	initAnchorBytes, err := json.Marshal(item.InitialAnchor)
	if err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: marshal initial anchor: %w", err)
	}
	var anchorVal any
	if item.Anchor != nil {
		ab, err := json.Marshal(item.Anchor)
		if err != nil {
			return HTMLPendingItem{}, false, fmt.Errorf("artifacts: marshal anchor: %w", err)
		}
		anchorVal = string(ab)
	}
	var threadVal, replyToVal any
	if item.ThreadID != "" {
		threadVal = item.ThreadID
	}
	if item.ReplyToID != "" {
		replyToVal = item.ReplyToID
	}
	mentions := item.Mentions
	if mentions == nil {
		mentions = []HTMLMention{}
	}
	mentionsBytes, err := json.Marshal(mentions)
	if err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: marshal mentions: %w", err)
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_pending
		(id, artifact_id, author_kind, author_ref, started_seq, initial_anchor_json,
		 viewed_seq, rev, anchor_json, thread_id, reply_to_id, body, mentions_json,
		 created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`),
		id, item.ArtifactID, item.AuthorKind, item.AuthorRef, item.StartedSeq, string(initAnchorBytes),
		item.ViewedSeq, anchorVal, threadVal, replyToVal, item.Body, string(mentionsBytes),
		s.timeArg(at), s.timeArg(at)); err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: insert html pending: %w", err)
	}

	receiptBytes, err := json.Marshal(map[string]string{"id": id})
	if err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: marshal pending receipt: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_operation
		(artifact_id, actor_kind, actor_ref, operation_id, request_digest, result_json, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`),
		item.ArtifactID, item.AuthorKind, item.AuthorRef, operationID, requestDigest,
		string(receiptBytes), s.timeArg(at.Add(HTMLOperationReceiptTTL))); err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: insert html pending receipt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return HTMLPendingItem{}, false, fmt.Errorf("artifacts: commit html pending create: %w", err)
	}
	out := item
	out.ID = id
	out.Rev = 1
	out.Mentions = mentions
	out.CreatedAt = at
	out.UpdatedAt = at
	return out, false, nil
}

// GetHTMLPending implements Store.
func (s *sqlStore) GetHTMLPending(ctx context.Context, artifactID, itemID, authorKind, authorRef string, now time.Time) (HTMLPendingItem, error) {
	q := `SELECT id, artifact_id, author_kind, author_ref,
		started_seq, initial_anchor_json, viewed_seq, rev, anchor_json, thread_id, reply_to_id,
		body, mentions_json, created_at, updated_at
		FROM artifact_html_pending
		WHERE id = ? AND artifact_id = ? AND author_kind = ? AND author_ref = ?`
	args := []any{itemID, artifactID, authorKind, authorRef}
	if !now.IsZero() {
		q += ` AND updated_at > ?`
		args = append(args, s.timeArg(now.UTC().Truncate(time.Microsecond).Add(-HTMLPendingTTL)))
	}
	row := s.db.QueryRowContext(ctx, s.rebind(q), args...)
	return scanHTMLPendingRow(row)
}

// UpdateHTMLPending implements Store.
func (s *sqlStore) UpdateHTMLPending(ctx context.Context, artifactID, itemID, authorKind, authorRef string, expectedRev int, body string, mentions []HTMLMention, viewedSeq *int, anchor *HTMLAnchor, now time.Time) (HTMLPendingItem, error) {
	if expectedRev <= 0 {
		return HTMLPendingItem{}, &HTMLPendingConflictError{ItemID: itemID, StoredRev: 0}
	}
	at := now.UTC().Truncate(time.Microsecond)
	expiredCutoff := at.Add(-HTMLPendingTTL)
	if mentions == nil {
		mentions = []HTMLMention{}
	}
	mentionsBytes, err := json.Marshal(mentions)
	if err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: marshal mentions: %w", err)
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: begin html pending update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return HTMLPendingItem{}, err
	}

	existing, err := s.getHTMLPendingTx(ctx, tx, artifactID, itemID, authorKind, authorRef)
	if err != nil {
		return HTMLPendingItem{}, err
	}
	if !existing.UpdatedAt.After(expiredCutoff) {
		return HTMLPendingItem{}, ErrHTMLPendingExpired
	}
	if existing.Rev != expectedRev {
		return HTMLPendingItem{}, &HTMLPendingConflictError{ItemID: itemID, StoredRev: existing.Rev}
	}

	nextViewedSeq := existing.ViewedSeq
	if viewedSeq != nil {
		nextViewedSeq = *viewedSeq
		if existing.ThreadID != "" {
			var origSeq int
			err := tx.QueryRowContext(ctx, s.rebind(`SELECT original_seq FROM artifact_html_thread
				WHERE id = ? AND artifact_id = ?`), existing.ThreadID, artifactID).Scan(&origSeq)
			if errors.Is(err, sql.ErrNoRows) {
				return HTMLPendingItem{}, ErrNotFound
			}
			if err != nil {
				return HTMLPendingItem{}, fmt.Errorf("artifacts: check html thread on pending update: %w", err)
			}
			if nextViewedSeq < origSeq {
				return HTMLPendingItem{}, &HTMLPendingConflictError{ItemID: itemID, StoredRev: existing.Rev}
			}
		}
	}

	var anchorVal any
	if existing.ThreadID == "" {
		nextAnchor := existing.Anchor
		if anchor != nil {
			nextAnchor = anchor
		}
		if nextAnchor != nil {
			ab, err := json.Marshal(nextAnchor)
			if err != nil {
				return HTMLPendingItem{}, fmt.Errorf("artifacts: marshal anchor: %w", err)
			}
			anchorVal = string(ab)
		}
	}

	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_html_pending
		SET body = ?, mentions_json = ?, viewed_seq = ?, anchor_json = COALESCE(?, anchor_json), rev = rev + 1, updated_at = ?
		WHERE id = ? AND artifact_id = ? AND author_kind = ? AND author_ref = ? AND rev = ?`),
		body, string(mentionsBytes), nextViewedSeq, anchorVal, s.timeArg(at),
		itemID, artifactID, authorKind, authorRef, expectedRev)
	if err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: update html pending: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: update html pending: %w", err)
	}
	if n != 1 {
		return HTMLPendingItem{}, &HTMLPendingConflictError{ItemID: itemID, StoredRev: existing.Rev}
	}

	updated, err := s.getHTMLPendingTx(ctx, tx, artifactID, itemID, authorKind, authorRef)
	if err != nil {
		return HTMLPendingItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: commit html pending update: %w", err)
	}
	return updated, nil
}

// DeleteHTMLPending implements Store.
func (s *sqlStore) DeleteHTMLPending(ctx context.Context, artifactID, itemID, authorKind, authorRef string, expectedRev int) error {
	return s.DiscardHTMLPending(ctx, artifactID, authorKind, authorRef, []HTMLPendingDiscardSpec{{ID: itemID, ExpectedRev: expectedRev}})
}

// DiscardHTMLPending implements Store.
func (s *sqlStore) DiscardHTMLPending(ctx context.Context, artifactID, authorKind, authorRef string, items []HTMLPendingDiscardSpec) error {
	if len(items) == 0 {
		return nil
	}
	// Sort by ID for deterministic lock order.
	sorted := make([]HTMLPendingDiscardSpec, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("artifacts: begin html pending discard: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, artifactID); err != nil {
		return err
	}

	for _, spec := range sorted {
		res, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_html_pending
			WHERE id = ? AND artifact_id = ? AND author_kind = ? AND author_ref = ? AND rev = ?`),
			spec.ID, artifactID, authorKind, authorRef, spec.ExpectedRev)
		if err != nil {
			return fmt.Errorf("artifacts: delete html pending: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("artifacts: delete html pending: %w", err)
		}
		if n != 1 {
			var storedRev int
			err := tx.QueryRowContext(ctx, s.rebind(`SELECT rev FROM artifact_html_pending
				WHERE id = ? AND artifact_id = ? AND author_kind = ? AND author_ref = ?`),
				spec.ID, artifactID, authorKind, authorRef).Scan(&storedRev)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("artifacts: check html pending discard conflict: %w", err)
			}
			return &HTMLPendingConflictError{ItemID: spec.ID, StoredRev: storedRev}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("artifacts: commit html pending discard: %w", err)
	}
	return nil
}

// ListHTMLPending implements Store.
func (s *sqlStore) ListHTMLPending(ctx context.Context, artifactID, authorKind, authorRef string, viewedSeq *int, now time.Time) ([]HTMLPendingItem, error) {
	q := `SELECT id, artifact_id, author_kind, author_ref, started_seq, initial_anchor_json,
		viewed_seq, rev, anchor_json, thread_id, reply_to_id, body, mentions_json, created_at, updated_at
		FROM artifact_html_pending
		WHERE artifact_id = ? AND author_kind = ? AND author_ref = ?`
	args := []any{artifactID, authorKind, authorRef}
	if !now.IsZero() {
		q += ` AND updated_at > ?`
		args = append(args, s.timeArg(now.UTC().Truncate(time.Microsecond).Add(-HTMLPendingTTL)))
	}
	if viewedSeq != nil {
		q += ` AND viewed_seq = ?`
		args = append(args, *viewedSeq)
	}
	q += ` ORDER BY created_at ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list html pending: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []HTMLPendingItem{}
	for rows.Next() {
		item, err := scanHTMLPendingRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list html pending: %w", err)
	}
	return out, nil
}

// GetHTMLSubmitReceipt implements Store: looks up an existing submit operation
// receipt for (artifactID, actorKind, actorRef, operationID). Returns
// (result, true, nil) when found with a matching requestDigest,
// (zero, false, ErrHTMLOperationConflict) when found with a different digest,
// or (zero, false, nil) when no receipt exists.
func (s *sqlStore) GetHTMLSubmitReceipt(ctx context.Context, artifactID, actorKind, actorRef, operationID, requestDigest string) (HTMLSubmitResult, bool, error) {
	if artifactID == "" || actorKind == "" || actorRef == "" || operationID == "" {
		return HTMLSubmitResult{}, false, nil
	}
	var storedDigest, resultJSON string
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT request_digest, result_json
		FROM artifact_html_operation
		WHERE artifact_id = ? AND actor_kind = ? AND actor_ref = ? AND operation_id = ?`),
		artifactID, actorKind, actorRef, operationID).Scan(&storedDigest, &resultJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return HTMLSubmitResult{}, false, nil
	}
	if err != nil {
		return HTMLSubmitResult{}, false, fmt.Errorf("artifacts: lookup html submit receipt: %w", err)
	}
	if storedDigest != requestDigest {
		return HTMLSubmitResult{}, false, ErrHTMLOperationConflict
	}
	var prior HTMLSubmitResult
	if uerr := json.Unmarshal([]byte(resultJSON), &prior); uerr != nil {
		return HTMLSubmitResult{}, false, fmt.Errorf("artifacts: decode html submit receipt: %w", uerr)
	}
	prior.Replayed = true
	return prior, true, nil
}

// SubmitHTMLDiscussion implements Store: atomically posts the listed pending
// items, increments artifact_html_change, queues an owner notice when the owner
// is distinct from the actor, and records an idempotent operation receipt.
func (s *sqlStore) SubmitHTMLDiscussion(ctx context.Context, in HTMLSubmitInput) (HTMLSubmitResult, error) {
	if in.ArtifactID == "" || in.ActorKind == "" || in.ActorRef == "" || in.OperationID == "" || len(in.Items) == 0 {
		return HTMLSubmitResult{}, errors.New("artifacts: SubmitHTMLDiscussion missing required fields")
	}
	at := in.Now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return HTMLSubmitResult{}, fmt.Errorf("artifacts: begin html submit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Artifact-first lock (matches FinalizeVersionWithEffects).
	if err := s.lockLiveArtifact(ctx, tx, in.ArtifactID); err != nil {
		return HTMLSubmitResult{}, err
	}

	// 2. Check operation receipt for idempotent replay or digest conflict.
	var storedDigest, resultJSON string
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT request_digest, result_json
		FROM artifact_html_operation
		WHERE artifact_id = ? AND actor_kind = ? AND actor_ref = ? AND operation_id = ?`),
		in.ArtifactID, in.ActorKind, in.ActorRef, in.OperationID).Scan(&storedDigest, &resultJSON)
	if err == nil {
		if storedDigest != in.RequestDigest {
			return HTMLSubmitResult{}, ErrHTMLOperationConflict
		}
		var prior HTMLSubmitResult
		if uerr := json.Unmarshal([]byte(resultJSON), &prior); uerr != nil {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: decode html submit receipt: %w", uerr)
		}
		prior.Replayed = true
		return prior, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return HTMLSubmitResult{}, fmt.Errorf("artifacts: lookup html submit receipt: %w", err)
	}

	// 3. Verify caller authority, current publication sequence, and read owner + scope.
	var currentSeq sql.NullInt64
	var ownerKind, ownerRef, scopeKind, scopeRef string
	var expiresAt dbTime
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT current_seq, owner_kind, owner_ref, scope_kind, scope_ref, expires_at
		FROM artifact WHERE id = ?`), in.ArtifactID).Scan(&currentSeq, &ownerKind, &ownerRef, &scopeKind, &scopeRef, &expiresAt); err != nil {
		return HTMLSubmitResult{}, fmt.Errorf("artifacts: read artifact for html submit: %w", err)
	}
	cur := 0
	if currentSeq.Valid {
		cur = int(currentSeq.Int64)
	}
	txArt := &Artifact{
		ID:         in.ArtifactID,
		ScopeKind:  scopeKind,
		ScopeRef:   scopeRef,
		OwnerKind:  ownerKind,
		OwnerRef:   ownerRef,
		CurrentSeq: cur,
		ExpiresAt:  expiresAt.ptr(),
	}
	var txGrants []Grant
	txGrantsLoaded := false
	if in.ValidateActorInTx != nil {
		txGrants, err = s.listGrantsTx(ctx, tx, in.ArtifactID)
		if err != nil {
			return HTMLSubmitResult{}, err
		}
		txGrantsLoaded = true
		canComment, _ := in.ValidateActorInTx(txArt, txGrants, at)
		if !canComment {
			return HTMLSubmitResult{}, ErrHTMLForbidden
		}
	}
	if cur != in.ExpectedCurrentSeq {
		return HTMLSubmitResult{}, &HTMLStalePublicationError{CurrentSeq: cur}
	}

	// 4. Load pending items in sorted ID order to avoid lock inversion.
	// Collect per-item conflicts so callers can revise or remove affected
	// items without losing the rest of their pending work.
	sortedSpecs := make([]HTMLSubmitItemSpec, len(in.Items))
	copy(sortedSpecs, in.Items)
	sort.Slice(sortedSpecs, func(i, j int) bool { return sortedSpecs[i].ID < sortedSpecs[j].ID })

	expiredCutoff := at.Add(-HTMLPendingTTL)
	byID := make(map[string]HTMLPendingItem, len(sortedSpecs))
	replyThreadIDs := make([]string, 0)
	seenThread := make(map[string]bool)
	conflicts := make([]HTMLSubmitConflict, 0)
	combinedBodyBytes := 0
	seenMention := make(map[string]bool)
	distinctMentions := make([]MentionPrincipalRef, 0)
	for _, spec := range sortedSpecs {
		item, err := s.getHTMLPendingTx(ctx, tx, in.ArtifactID, spec.ID, in.ActorKind, in.ActorRef)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				conflicts = append(conflicts, HTMLSubmitConflict{
					ItemID:    spec.ID,
					Code:      "pending_conflict",
					Message:   "pending item no longer exists or belongs to another session",
					StoredRev: 0,
				})
				continue
			}
			return HTMLSubmitResult{}, err
		}
		if !item.UpdatedAt.After(expiredCutoff) {
			conflicts = append(conflicts, HTMLSubmitConflict{
				ItemID:    spec.ID,
				Code:      "pending_expired",
				Message:   "pending item expired after 30 days of inactivity",
				StoredRev: item.Rev,
			})
			continue
		}
		if item.Rev != spec.ExpectedRev {
			conflicts = append(conflicts, HTMLSubmitConflict{
				ItemID:    spec.ID,
				Code:      "pending_conflict",
				Message:   "pending item was modified in another tab",
				StoredRev: item.Rev,
			})
			continue
		}
		if item.ViewedSeq != in.ViewedSeq {
			conflicts = append(conflicts, HTMLSubmitConflict{
				ItemID:    spec.ID,
				Code:      "viewed_seq_mismatch",
				Message:   fmt.Sprintf("pending item targets v%d, not v%d", item.ViewedSeq, in.ViewedSeq),
				StoredRev: item.Rev,
			})
			continue
		}
		// Guard earlier work: if startedSeq or viewedSeq differs from currentSeq,
		// require checkedAgainstSeq == currentSeq.
		if item.StartedSeq != cur || item.ViewedSeq != cur {
			if spec.CheckedAgainstSeq == nil || *spec.CheckedAgainstSeq != cur {
				conflicts = append(conflicts, HTMLSubmitConflict{
					ItemID:     spec.ID,
					Code:       "stale_publication",
					Message:    fmt.Sprintf("item was started or viewed before v%d and must be checked against v%d", cur, cur),
					CurrentSeq: cur,
				})
				continue
			}
		}
		combinedBodyBytes += len(item.Body)
		for _, m := range item.Mentions {
			if m.Kind == in.ActorKind && m.Ref == in.ActorRef {
				continue
			}
			key := PrincipalRef(m.Kind, m.Ref)
			if !seenMention[key] {
				seenMention[key] = true
				distinctMentions = append(distinctMentions, MentionPrincipalRef{Kind: m.Kind, Ref: m.Ref})
			}
		}
		byID[spec.ID] = item
		if item.ThreadID != "" && !seenThread[item.ThreadID] {
			seenThread[item.ThreadID] = true
			replyThreadIDs = append(replyThreadIDs, item.ThreadID)
		}
	}
	if combinedBodyBytes > maxHTMLDiscussionRequestBytes {
		return HTMLSubmitResult{}, errors.New("artifacts: combined html submission exceeds size limit")
	}
	if len(distinctMentions) > MaxHTMLMentionRecipients {
		return HTMLSubmitResult{}, ErrHTMLInvalidMentions
	}
	if len(distinctMentions) > 0 && in.ValidateMentionsInTx != nil {
		if !txGrantsLoaded {
			txGrants, err = s.listGrantsTx(ctx, tx, in.ArtifactID)
			if err != nil {
				return HTMLSubmitResult{}, err
			}
		}
		if err := in.ValidateMentionsInTx(ctx, txArt, txGrants, distinctMentions); err != nil {
			return HTMLSubmitResult{}, err
		}
	}

	// 5. Lock existing threads in sorted ID order and verify existence.
	// Closed threads are allowed for replies and reopened atomically in step 6.
	sort.Strings(replyThreadIDs)
	threadMissing := make(map[string]bool)
	for _, tid := range replyThreadIDs {
		var tState string
		q := `SELECT state FROM artifact_html_thread WHERE id = ? AND artifact_id = ?`
		if s.dialect == dialectPostgres {
			q += ` FOR UPDATE`
		}
		err := tx.QueryRowContext(ctx, s.rebind(q), tid, in.ArtifactID).Scan(&tState)
		if errors.Is(err, sql.ErrNoRows) {
			threadMissing[tid] = true
			continue
		}
		if err != nil {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: lock html thread: %w", err)
		}
	}
	for _, spec := range sortedSpecs {
		item, ok := byID[spec.ID]
		if !ok || item.ThreadID == "" {
			continue
		}
		if threadMissing[item.ThreadID] {
			conflicts = append(conflicts, HTMLSubmitConflict{
				ItemID:   item.ID,
				Code:     "thread_not_found",
				Message:  "target thread no longer exists",
				ThreadID: item.ThreadID,
			})
			continue
		}
	}

	if len(conflicts) > 0 {
		first := conflicts[0]
		errOut := &HTMLSubmitConflictError{
			Code:       first.Code,
			Message:    first.Message,
			CurrentSeq: first.CurrentSeq,
			ItemID:     first.ItemID,
			StoredRev:  first.StoredRev,
			Conflicts:  conflicts,
		}
		switch first.Code {
		case "stale_publication":
			errOut.Cause = &HTMLStalePublicationError{CurrentSeq: cur}
		case "thread_closed":
			errOut.Cause = ErrHTMLThreadClosed
		case "pending_expired":
			errOut.Cause = ErrHTMLPendingExpired
		case "thread_not_found":
			errOut.Cause = ErrNotFound
		default:
			errOut.Cause = &HTMLPendingConflictError{ItemID: first.ItemID, StoredRev: first.StoredRev}
		}
		return HTMLSubmitResult{}, errOut
	}

	// 6. Post items in caller's submitted order.
	commentIDs := make([]string, 0, len(in.Items))
	threadIDs := make([]string, 0, len(in.Items))
	for _, spec := range in.Items {
		item := byID[spec.ID]
		var threadID string
		var ordinal int
		if item.ThreadID == "" {
			// New root thread.
			if item.Anchor == nil {
				return HTMLSubmitResult{}, errors.New("artifacts: pending root item missing anchor")
			}
			threadID = uuid.NewString()
			ordinal = 1
			anchorBytes, err := json.Marshal(item.Anchor)
			if err != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: marshal thread anchor: %w", err)
			}
			var followTag, followFrom any
			if item.Anchor.Tag != "" {
				followTag = item.Anchor.Tag
				followFrom = item.ViewedSeq
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_thread
				(id, artifact_id, original_seq, anchor_json, following_tag, following_from_seq,
				 linked_by_kind, linked_by_ref, state, rev, last_activity_at,
				 closed_by_kind, closed_by_ref, closed_at, created_at)
				VALUES (?, ?, ?, ?, ?, ?, NULL, NULL, ?, 1, ?, NULL, NULL, NULL, ?)`),
				threadID, in.ArtifactID, item.ViewedSeq, string(anchorBytes), followTag, followFrom,
				HTMLThreadStateOpen, s.timeArg(at), s.timeArg(at)); err != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: insert html thread: %w", err)
			}
		} else {
			// Reply to existing open thread.
			threadID = item.ThreadID
			if item.ReplyToID != "" {
				var found int
				if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_html_comment
					WHERE id = ? AND thread_id = ? AND artifact_id = ?`),
					item.ReplyToID, threadID, in.ArtifactID).Scan(&found); err != nil {
					return HTMLSubmitResult{}, fmt.Errorf("artifacts: verify reply target: %w", err)
				}
				if found == 0 {
					return HTMLSubmitResult{}, ErrHTMLInvalidReplyTo
				}
			}
			var maxOrd sql.NullInt64
			if err := tx.QueryRowContext(ctx, s.rebind(`SELECT MAX(ordinal) FROM artifact_html_comment
				WHERE thread_id = ?`), threadID).Scan(&maxOrd); err != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: read max ordinal: %w", err)
			}
			ordinal = int(maxOrd.Int64) + 1
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_html_thread
				SET state = ?, closed_by_kind = NULL, closed_by_ref = NULL, closed_at = NULL,
				    rev = rev + 1, last_activity_at = ?
				WHERE id = ? AND artifact_id = ?`),
				HTMLThreadStateOpen, s.timeArg(at), threadID, in.ArtifactID); err != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: bump html thread: %w", err)
			}
		}

		var replyToVal any
		if item.ReplyToID != "" {
			replyToVal = item.ReplyToID
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_comment
			(id, artifact_id, thread_id, author_kind, author_ref, started_seq, viewed_seq,
			 ordinal, reply_to_id, body, composed_at, posted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
			item.ID, in.ArtifactID, threadID, item.AuthorKind, item.AuthorRef,
			item.StartedSeq, item.ViewedSeq, ordinal, replyToVal, item.Body,
			s.timeArg(item.CreatedAt), s.timeArg(at)); err != nil {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: insert html comment: %w", err)
		}

		for _, m := range item.Mentions {
			if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_mention
				(comment_id, artifact_id, target_kind, target_ref, start_offset, end_offset)
				VALUES (?, ?, ?, ?, ?, ?)`),
				item.ID, in.ArtifactID, m.Kind, m.Ref, m.Start, m.End); err != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: insert html mention: %w", err)
			}
		}

		// Consume pending item.
		delRes, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_html_pending
			WHERE id = ? AND artifact_id = ? AND author_kind = ? AND author_ref = ? AND rev = ?`),
			item.ID, in.ArtifactID, in.ActorKind, in.ActorRef, item.Rev)
		if err != nil {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: consume html pending: %w", err)
		}
		if n, _ := delRes.RowsAffected(); n != 1 {
			return HTMLSubmitResult{}, &HTMLPendingConflictError{ItemID: item.ID, StoredRev: item.Rev}
		}

		commentIDs = append(commentIDs, item.ID)
		threadIDs = append(threadIDs, threadID)
	}

	// 7. Increment monotonic discussion revision counter.
	newRev, err := s.bumpHTMLChangeRevisionTx(ctx, tx, in.ArtifactID, at)
	if err != nil {
		return HTMLSubmitResult{}, err
	}

	// 8. Atomically fulfill the actor's open review request when posting on
	// the current publication at or after requested_seq (design §5). Historical
	// posting (viewedSeq < currentSeq) never fulfills a newer request.
	var fulfilledRequestID string
	if in.ViewedSeq == cur {
		var openReqID string
		var requestedSeq int
		qerr := tx.QueryRowContext(ctx, s.rebind(`SELECT id, requested_seq FROM artifact_review_request
			WHERE artifact_id = ? AND reviewer_kind = ? AND reviewer_ref = ? AND state = ?`),
			in.ArtifactID, in.ActorKind, in.ActorRef, ReviewRequestStateOpen).Scan(&openReqID, &requestedSeq)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: query open review request on html submit: %w", qerr)
		}
		if qerr == nil && openReqID != "" && in.ViewedSeq >= requestedSeq {
			fres, ferr := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_review_request
				SET state = ?, resolved_seq = ?, resolved_by_kind = ?, resolved_by_ref = ?,
				    resolved_at = ?, updated_at = ?
				WHERE id = ? AND state = ?`),
				ReviewRequestStateFulfilled, in.ViewedSeq, in.ActorKind, in.ActorRef,
				s.timeArg(at), s.timeArg(at), openReqID, ReviewRequestStateOpen)
			if ferr != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: fulfil review request on html submit: %w", ferr)
			}
			if fn, ferr := fres.RowsAffected(); ferr != nil {
				return HTMLSubmitResult{}, fmt.Errorf("artifacts: fulfil review request on html submit: %w", ferr)
			} else if fn == 1 {
				fulfilledRequestID = openReqID
				revActor := &Actor{Kind: in.ActorKind, Ref: in.ActorRef, Authority: AuthorityReviewer}
				detail := map[string]any{
					"requestId":    openReqID,
					"reviewerKind": in.ActorKind,
					"reviewerRef":  in.ActorRef,
					"resolvedSeq":  in.ViewedSeq,
				}
				if err := s.insertEvent(ctx, tx, in.ArtifactID, EventReviewRequestFulfilled, revActor, at, detail); err != nil {
					return HTMLSubmitResult{}, err
				}
			}
		}
	}

	// 9. Queue per-recipient notices: union of artifact owner (all posted
	// comments) and explicitly mentioned users/agents (only the comments that
	// mention them), excluding the submitter, deduplicated by principal.
	type recipientPlan struct {
		kind       string
		ref        string
		commentIDs []string
		seenCID    map[string]bool
	}
	plans := make(map[string]*recipientPlan)
	if ownerKind != "" && ownerRef != "" && (ownerKind != in.ActorKind || ownerRef != in.ActorRef) {
		okKey := PrincipalRef(ownerKind, ownerRef)
		allIDs := make([]string, len(commentIDs))
		copy(allIDs, commentIDs)
		seen := make(map[string]bool, len(allIDs))
		for _, cid := range allIDs {
			seen[cid] = true
		}
		plans[okKey] = &recipientPlan{
			kind:       ownerKind,
			ref:        ownerRef,
			commentIDs: allIDs,
			seenCID:    seen,
		}
	}
	for _, spec := range in.Items {
		item := byID[spec.ID]
		for _, m := range item.Mentions {
			if m.Kind == "" || m.Ref == "" {
				continue
			}
			if m.Kind == in.ActorKind && m.Ref == in.ActorRef {
				continue
			}
			key := PrincipalRef(m.Kind, m.Ref)
			plan := plans[key]
			if plan == nil {
				plan = &recipientPlan{
					kind:    m.Kind,
					ref:     m.Ref,
					seenCID: make(map[string]bool),
				}
				plans[key] = plan
			}
			if !plan.seenCID[item.ID] {
				plan.seenCID[item.ID] = true
				plan.commentIDs = append(plan.commentIDs, item.ID)
			}
		}
	}

	planKeys := make([]string, 0, len(plans))
	for k := range plans {
		planKeys = append(planKeys, k)
	}
	sort.Strings(planKeys)

	noticeQueued := false
	for _, key := range planKeys {
		plan := plans[key]
		cidsJSON, err := json.Marshal(plan.commentIDs)
		if err != nil {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: marshal notice comment ids: %w", err)
		}
		deliveryID := uuid.NewString()
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_notice
			(delivery_id, operation_id, artifact_id, actor_kind, actor_ref,
			 recipient_kind, recipient_ref, comment_ids_json, viewed_seq,
			 state, attempt_count, next_attempt_at, lease_token, lease_expires_at,
			 created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, NULL, NULL, ?, ?)`),
			deliveryID, in.OperationID, in.ArtifactID, in.ActorKind, in.ActorRef,
			plan.kind, plan.ref, string(cidsJSON), in.ViewedSeq,
			HTMLNoticeStatePending, s.timeArg(at), s.timeArg(at), s.timeArg(at.Add(HTMLNoticeTTL))); err != nil {
			return HTMLSubmitResult{}, fmt.Errorf("artifacts: queue html notice: %w", err)
		}
		noticeQueued = true
	}

	// 10. Persist operation receipt (24h TTL).
	result := HTMLSubmitResult{
		CommentIDs:         commentIDs,
		ThreadIDs:          threadIDs,
		Revision:           newRev,
		ViewedSeq:          in.ViewedSeq,
		NoticeQueued:       noticeQueued,
		FulfilledRequestID: fulfilledRequestID,
	}
	resBytes, err := json.Marshal(result)
	if err != nil {
		return HTMLSubmitResult{}, fmt.Errorf("artifacts: marshal submit receipt: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_operation
		(artifact_id, actor_kind, actor_ref, operation_id, request_digest, result_json, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`),
		in.ArtifactID, in.ActorKind, in.ActorRef, in.OperationID, in.RequestDigest,
		string(resBytes), s.timeArg(at.Add(HTMLOperationReceiptTTL))); err != nil {
		return HTMLSubmitResult{}, fmt.Errorf("artifacts: insert submit receipt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return HTMLSubmitResult{}, fmt.Errorf("artifacts: commit html submit: %w", err)
	}
	return result, nil
}

// SetHTMLThreadState implements Store: closes or reopens an HTML discussion
// thread after revalidating caller authority under lockLiveArtifact, checking
// target-state permission before expectedRev/same-state branches, and bumping
// thread rev and discussion revision without emitting a notice.
func (s *sqlStore) SetHTMLThreadState(ctx context.Context, in SetHTMLThreadStateInput) (SetHTMLThreadStateResult, error) {
	if in.State != HTMLThreadStateOpen && in.State != HTMLThreadStateClosed {
		return SetHTMLThreadStateResult{}, errors.New("artifacts: invalid html thread state")
	}
	if in.ExpectedRev <= 0 {
		return SetHTMLThreadStateResult{}, &HTMLThreadConflictError{ThreadID: in.ThreadID, StoredRev: 0}
	}
	at := in.Now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: begin html thread state change: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, in.ArtifactID); err != nil {
		return SetHTMLThreadStateResult{}, err
	}

	canComment := in.CanComment
	canPublish := in.CanPublish
	if in.ValidateActorInTx != nil {
		var currentSeq sql.NullInt64
		var ownerKind, ownerRef, scopeKind, scopeRef string
		var expiresAt dbTime
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT current_seq, owner_kind, owner_ref, scope_kind, scope_ref, expires_at
			FROM artifact WHERE id = ?`), in.ArtifactID).Scan(&currentSeq, &ownerKind, &ownerRef, &scopeKind, &scopeRef, &expiresAt); err != nil {
			return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: read artifact for html thread state: %w", err)
		}
		cur := 0
		if currentSeq.Valid {
			cur = int(currentSeq.Int64)
		}
		txArt := &Artifact{
			ID:         in.ArtifactID,
			ScopeKind:  scopeKind,
			ScopeRef:   scopeRef,
			OwnerKind:  ownerKind,
			OwnerRef:   ownerRef,
			CurrentSeq: cur,
			ExpiresAt:  expiresAt.ptr(),
		}
		txGrants, err := s.listGrantsTx(ctx, tx, in.ArtifactID)
		if err != nil {
			return SetHTMLThreadStateResult{}, err
		}
		canComment, canPublish = in.ValidateActorInTx(txArt, txGrants, at)
	}
	if !canComment {
		return SetHTMLThreadStateResult{}, ErrHTMLForbidden
	}

	var t HTMLThread
	var anchorJSON string
	var followTag, linkedKind, linkedRef, closedKind, closedRef sql.NullString
	var followFrom sql.NullInt64
	var lastAct, closedAt, createdAt dbTime
	q := `SELECT id, artifact_id, original_seq, anchor_json,
		following_tag, following_from_seq, linked_by_kind, linked_by_ref,
		state, rev, last_activity_at, closed_by_kind, closed_by_ref, closed_at, created_at
		FROM artifact_html_thread
		WHERE id = ? AND artifact_id = ?`
	if s.dialect == dialectPostgres {
		q += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, s.rebind(q), in.ThreadID, in.ArtifactID).Scan(
		&t.ID, &t.ArtifactID, &t.OriginalSeq, &anchorJSON,
		&followTag, &followFrom, &linkedKind, &linkedRef,
		&t.State, &t.Rev, &lastAct, &closedKind, &closedRef, &closedAt, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return SetHTMLThreadStateResult{}, ErrNotFound
	}
	if err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: load html thread for state change: %w", err)
	}
	if err := json.Unmarshal([]byte(anchorJSON), &t.Anchor); err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: unmarshal thread anchor: %w", err)
	}
	t.FollowingTag = followTag.String
	if followFrom.Valid {
		v := int(followFrom.Int64)
		t.FollowingFromSeq = &v
	}
	t.LinkedByKind = linkedKind.String
	t.LinkedByRef = linkedRef.String
	t.LastActivityAt = lastAct.Time
	t.ClosedByKind = closedKind.String
	t.ClosedByRef = closedRef.String
	if closedAt.Valid {
		ct := closedAt.Time
		t.ClosedAt = &ct
	}
	t.CreatedAt = createdAt.Time

	var rootKind, rootRef string
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT author_kind, author_ref FROM artifact_html_comment
		WHERE thread_id = ? AND artifact_id = ? AND ordinal = 1`),
		in.ThreadID, in.ArtifactID).Scan(&rootKind, &rootRef); err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: load html thread root author: %w", err)
	}
	isRootAuthor := rootKind == in.ActorKind && rootRef == in.ActorRef

	// Anti-oracle ordering: verify target-state authority BEFORE expectedRev
	// and BEFORE the same-state no-op branch so unauthorized callers cannot
	// probe storedRev or receive 200 OK on an already-open thread.
	if in.State == HTMLThreadStateOpen && !canPublish && !isRootAuthor {
		return SetHTMLThreadStateResult{}, ErrHTMLForbidden
	}
	if t.Rev != in.ExpectedRev {
		return SetHTMLThreadStateResult{}, &HTMLThreadConflictError{ThreadID: in.ThreadID, StoredRev: t.Rev}
	}

	if t.State == in.State {
		var discRev sql.NullInt64
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT revision FROM artifact_html_change WHERE artifact_id = ?`),
			in.ArtifactID).Scan(&discRev); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: read html change revision: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: commit noop html thread state: %w", err)
		}
		return SetHTMLThreadStateResult{
			Thread:       t,
			Revision:     discRev.Int64,
			Changed:      false,
			CanComment:   canComment,
			CanPublish:   canPublish,
			IsRootAuthor: isRootAuthor,
		}, nil
	}

	var nextClosedKind, nextClosedRef, nextClosedAt any
	if in.State == HTMLThreadStateClosed {
		nextClosedKind = in.ActorKind
		nextClosedRef = in.ActorRef
		nextClosedAt = s.timeArg(at)
		t.ClosedByKind = in.ActorKind
		t.ClosedByRef = in.ActorRef
		ct := at
		t.ClosedAt = &ct
	} else {
		t.ClosedByKind = ""
		t.ClosedByRef = ""
		t.ClosedAt = nil
	}

	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_html_thread
		SET state = ?, rev = rev + 1, closed_by_kind = ?, closed_by_ref = ?, closed_at = ?
		WHERE id = ? AND artifact_id = ? AND rev = ?`),
		in.State, nextClosedKind, nextClosedRef, nextClosedAt,
		in.ThreadID, in.ArtifactID, in.ExpectedRev)
	if err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: update html thread state: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: update html thread state: %w", err)
	} else if n != 1 {
		return SetHTMLThreadStateResult{}, &HTMLThreadConflictError{ThreadID: in.ThreadID, StoredRev: t.Rev}
	}
	t.State = in.State
	t.Rev++

	newRev, err := s.bumpHTMLChangeRevisionTx(ctx, tx, in.ArtifactID, at)
	if err != nil {
		return SetHTMLThreadStateResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SetHTMLThreadStateResult{}, fmt.Errorf("artifacts: commit html thread state: %w", err)
	}
	return SetHTMLThreadStateResult{
		Thread:       t,
		Revision:     newRev,
		Changed:      true,
		CanComment:   canComment,
		CanPublish:   canPublish,
		IsRootAuthor: isRootAuthor,
	}, nil
}

func (s *sqlStore) bumpHTMLChangeRevisionTx(ctx context.Context, tx *sql.Tx, artifactID string, at time.Time) (int64, error) {
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_change (artifact_id, revision, updated_at)
		VALUES (?, 1, ?)
		ON CONFLICT (artifact_id) DO UPDATE SET revision = artifact_html_change.revision + 1, updated_at = excluded.updated_at`),
		artifactID, s.timeArg(at)); err != nil {
		return 0, fmt.Errorf("artifacts: bump html change revision: %w", err)
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT revision FROM artifact_html_change WHERE artifact_id = ?`),
		artifactID).Scan(&rev); err != nil {
		return 0, fmt.Errorf("artifacts: read html change revision: %w", err)
	}
	return rev, nil
}

// GetHTMLDiscussionRevision implements Store.
func (s *sqlStore) GetHTMLDiscussionRevision(ctx context.Context, artifactID string) (int64, int, error) {
	var cur sql.NullInt64
	var rev sql.NullInt64
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT a.current_seq, c.revision
		FROM artifact a
		LEFT JOIN artifact_html_change c ON c.artifact_id = a.id
		WHERE a.id = ? AND a.deleted_at IS NULL`), artifactID).Scan(&cur, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, ErrNotFound
	}
	if err != nil {
		return 0, 0, fmt.Errorf("artifacts: get html discussion revision: %w", err)
	}
	return rev.Int64, int(cur.Int64), nil
}

// ListHTMLThreads implements Store.
func (s *sqlStore) ListHTMLThreads(ctx context.Context, q HTMLThreadQuery) ([]HTMLThreadSummary, *HTMLThreadCursor, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultHTMLThreadLimit
	}
	if limit > MaxHTMLThreadLimit {
		limit = MaxHTMLThreadLimit
	}

	var sb strings.Builder
	args := []any{q.ArtifactID}
	sb.WriteString(`SELECT t.id, t.artifact_id, t.original_seq, t.anchor_json, t.following_tag, t.following_from_seq,
		t.linked_by_kind, t.linked_by_ref, t.state, t.rev, t.last_activity_at,
		t.closed_by_kind, t.closed_by_ref, t.closed_at, t.created_at,
		c.id, c.author_kind, c.author_ref, c.started_seq, c.viewed_seq, c.ordinal, c.reply_to_id, c.body, c.composed_at, c.posted_at,
		(SELECT COUNT(*) FROM artifact_html_comment r WHERE r.thread_id = t.id AND r.ordinal > 1) AS reply_count
		FROM artifact_html_thread t
		JOIN artifact_html_comment c ON c.thread_id = t.id AND c.ordinal = 1
		WHERE t.artifact_id = ?`)
	if q.State != "" && q.State != "all" {
		sb.WriteString(` AND t.state = ?`)
		args = append(args, q.State)
	}
	if q.MaxOriginalSeq > 0 {
		sb.WriteString(` AND t.original_seq <= ?`)
		args = append(args, q.MaxOriginalSeq)
	}
	if q.MineKind != "" && q.MineRef != "" {
		sb.WriteString(` AND EXISTS (SELECT 1 FROM artifact_html_comment mc WHERE mc.thread_id = t.id AND mc.author_kind = ? AND mc.author_ref = ?)`)
		args = append(args, q.MineKind, q.MineRef)
	}
	if q.After != nil {
		sb.WriteString(` AND (t.last_activity_at < ? OR (t.last_activity_at = ? AND t.id < ?))`)
		tArg := s.timeArg(q.After.LastActivityAt)
		args = append(args, tArg, tArg, q.After.ID)
	}
	sb.WriteString(` ORDER BY t.last_activity_at DESC, t.id DESC LIMIT ?`)
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, s.rebind(sb.String()), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("artifacts: list html threads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []HTMLThreadSummary{}
	for rows.Next() {
		var ts HTMLThreadSummary
		var anchorJSON string
		var followTag, linkedKind, linkedRef, closedKind, closedRef, replyTo sql.NullString
		var followFrom sql.NullInt64
		var lastAct, closedAt, createdAt, compAt, postAt dbTime
		if err := rows.Scan(
			&ts.Thread.ID, &ts.Thread.ArtifactID, &ts.Thread.OriginalSeq, &anchorJSON,
			&followTag, &followFrom, &linkedKind, &linkedRef,
			&ts.Thread.State, &ts.Thread.Rev, &lastAct,
			&closedKind, &closedRef, &closedAt, &createdAt,
			&ts.Root.ID, &ts.Root.AuthorKind, &ts.Root.AuthorRef,
			&ts.Root.StartedSeq, &ts.Root.ViewedSeq, &ts.Root.Ordinal,
			&replyTo, &ts.Root.Body, &compAt, &postAt,
			&ts.ReplyCount,
		); err != nil {
			return nil, nil, fmt.Errorf("artifacts: scan html thread summary: %w", err)
		}
		if err := json.Unmarshal([]byte(anchorJSON), &ts.Thread.Anchor); err != nil {
			return nil, nil, fmt.Errorf("artifacts: unmarshal thread anchor: %w", err)
		}
		ts.Thread.FollowingTag = followTag.String
		if followFrom.Valid {
			v := int(followFrom.Int64)
			ts.Thread.FollowingFromSeq = &v
		}
		ts.Thread.LinkedByKind = linkedKind.String
		ts.Thread.LinkedByRef = linkedRef.String
		ts.Thread.LastActivityAt = lastAct.Time
		ts.Thread.ClosedByKind = closedKind.String
		ts.Thread.ClosedByRef = closedRef.String
		if closedAt.Valid {
			ct := closedAt.Time
			ts.Thread.ClosedAt = &ct
		}
		ts.Thread.CreatedAt = createdAt.Time
		ts.Root.ArtifactID = ts.Thread.ArtifactID
		ts.Root.ThreadID = ts.Thread.ID
		ts.Root.ReplyToID = replyTo.String
		ts.Root.ComposedAt = compAt.Time
		ts.Root.PostedAt = postAt.Time
		ts.Root.Mentions = []HTMLMention{}
		out = append(out, ts)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("artifacts: list html threads: %w", err)
	}

	var next *HTMLThreadCursor
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = &HTMLThreadCursor{
			LastActivityAt: last.Thread.LastActivityAt,
			ID:             last.Thread.ID,
		}
	}
	if len(out) > 0 {
		rootIDs := make([]string, len(out))
		for i := range out {
			rootIDs[i] = out[i].Root.ID
		}
		mentionsByCID, err := s.loadHTMLCommentMentions(ctx, q.ArtifactID, rootIDs)
		if err != nil {
			return nil, nil, err
		}
		for i := range out {
			if ms, ok := mentionsByCID[out[i].Root.ID]; ok {
				out[i].Root.Mentions = ms
			}
		}
	}
	return out, next, nil
}

// GetHTMLThread implements Store.
func (s *sqlStore) GetHTMLThread(ctx context.Context, artifactID, threadID string, afterOrdinal, limit int) (HTMLThread, []HTMLComment, bool, error) {
	if limit <= 0 {
		limit = DefaultHTMLThreadLimit
	}
	if limit > MaxHTMLThreadLimit {
		limit = MaxHTMLThreadLimit
	}

	var t HTMLThread
	var anchorJSON string
	var followTag, linkedKind, linkedRef, closedKind, closedRef sql.NullString
	var followFrom sql.NullInt64
	var lastAct, closedAt, createdAt dbTime
	err := s.db.QueryRowContext(ctx, s.rebind(`SELECT id, artifact_id, original_seq, anchor_json,
		following_tag, following_from_seq, linked_by_kind, linked_by_ref,
		state, rev, last_activity_at, closed_by_kind, closed_by_ref, closed_at, created_at
		FROM artifact_html_thread
		WHERE id = ? AND artifact_id = ?`), threadID, artifactID).Scan(
		&t.ID, &t.ArtifactID, &t.OriginalSeq, &anchorJSON,
		&followTag, &followFrom, &linkedKind, &linkedRef,
		&t.State, &t.Rev, &lastAct, &closedKind, &closedRef, &closedAt, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return HTMLThread{}, nil, false, ErrNotFound
	}
	if err != nil {
		return HTMLThread{}, nil, false, fmt.Errorf("artifacts: get html thread: %w", err)
	}
	if err := json.Unmarshal([]byte(anchorJSON), &t.Anchor); err != nil {
		return HTMLThread{}, nil, false, fmt.Errorf("artifacts: unmarshal thread anchor: %w", err)
	}
	t.FollowingTag = followTag.String
	if followFrom.Valid {
		v := int(followFrom.Int64)
		t.FollowingFromSeq = &v
	}
	t.LinkedByKind = linkedKind.String
	t.LinkedByRef = linkedRef.String
	t.LastActivityAt = lastAct.Time
	t.ClosedByKind = closedKind.String
	t.ClosedByRef = closedRef.String
	if closedAt.Valid {
		ct := closedAt.Time
		t.ClosedAt = &ct
	}
	t.CreatedAt = createdAt.Time

	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT id, artifact_id, thread_id, author_kind, author_ref,
		started_seq, viewed_seq, ordinal, reply_to_id, body, composed_at, posted_at
		FROM artifact_html_comment
		WHERE artifact_id = ? AND thread_id = ? AND ordinal > ?
		ORDER BY ordinal ASC LIMIT ?`),
		artifactID, threadID, afterOrdinal, limit+1)
	if err != nil {
		return HTMLThread{}, nil, false, fmt.Errorf("artifacts: list html thread comments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	comments := []HTMLComment{}
	for rows.Next() {
		var c HTMLComment
		var replyTo sql.NullString
		var compAt, postAt dbTime
		if err := rows.Scan(
			&c.ID, &c.ArtifactID, &c.ThreadID, &c.AuthorKind, &c.AuthorRef,
			&c.StartedSeq, &c.ViewedSeq, &c.Ordinal, &replyTo, &c.Body, &compAt, &postAt,
		); err != nil {
			return HTMLThread{}, nil, false, fmt.Errorf("artifacts: scan html comment: %w", err)
		}
		c.ReplyToID = replyTo.String
		c.ComposedAt = compAt.Time
		c.PostedAt = postAt.Time
		c.Mentions = []HTMLMention{}
		comments = append(comments, c)
	}
	if err := rows.Err(); err != nil {
		return HTMLThread{}, nil, false, fmt.Errorf("artifacts: list html thread comments: %w", err)
	}
	hasMore := false
	if len(comments) > limit {
		hasMore = true
		comments = comments[:limit]
	}
	if len(comments) > 0 {
		cids := make([]string, len(comments))
		for i := range comments {
			cids[i] = comments[i].ID
		}
		mentionsByCID, err := s.loadHTMLCommentMentions(ctx, artifactID, cids)
		if err != nil {
			return HTMLThread{}, nil, false, err
		}
		for i := range comments {
			if ms, ok := mentionsByCID[comments[i].ID]; ok {
				comments[i].Mentions = ms
			}
		}
	}
	return t, comments, hasMore, nil
}

// GetHTMLThreadStates implements Store: batch-fetches the state ("open" or
// "closed") for the given deduplicated thread IDs belonging to artifactID.
func (s *sqlStore) GetHTMLThreadStates(ctx context.Context, artifactID string, threadIDs []string) (map[string]string, error) {
	out := make(map[string]string)
	if artifactID == "" || len(threadIDs) == 0 {
		return out, nil
	}
	unique := make([]string, 0, len(threadIDs))
	seen := make(map[string]bool, len(threadIDs))
	for _, tid := range threadIDs {
		if tid == "" || seen[tid] {
			continue
		}
		seen[tid] = true
		unique = append(unique, tid)
	}
	if len(unique) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(unique))
	args := make([]any, 0, len(unique)+1)
	args = append(args, artifactID)
	for i, tid := range unique {
		placeholders[i] = "?"
		args = append(args, tid)
	}
	q := `SELECT id, state FROM artifact_html_thread WHERE artifact_id = ? AND id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.db.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("artifacts: batch get html thread states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tid, state string
		if err := rows.Scan(&tid, &state); err != nil {
			return nil, fmt.Errorf("artifacts: scan html thread state: %w", err)
		}
		out[tid] = state
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: iterate html thread states: %w", err)
	}
	return out, nil
}

// AssociateHTMLThreadTag implements Store: performs the one-time upgrade of an
// untagged element thread to a verified static data-review-id tag on the
// current ready HTML publication. Returns (thread, discussionRev, mutated, err).
// A repeat of the identical binding succeeds without a write (mutated == false).
func (s *sqlStore) AssociateHTMLThreadTag(ctx context.Context, in AssociateHTMLThreadTagInput) (HTMLThread, int64, bool, error) {
	if in.ArtifactID == "" || in.ThreadID == "" || in.Tag == "" || in.TargetSeq <= 0 || in.ExpectedRev <= 0 || in.ActorKind == "" || in.ActorRef == "" {
		return HTMLThread{}, 0, false, errors.New("artifacts: AssociateHTMLThreadTag missing required fields")
	}
	at := in.Now.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: begin html tag association: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Artifact-first lock.
	if err := s.lockLiveArtifact(ctx, tx, in.ArtifactID); err != nil {
		return HTMLThread{}, 0, false, err
	}

	// 2. Verify targetSeq is still the current publication sequence.
	var currentSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT current_seq FROM artifact WHERE id = ?`), in.ArtifactID).Scan(&currentSeq); err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: read artifact seq for tag association: %w", err)
	}
	cur := 0
	if currentSeq.Valid {
		cur = int(currentSeq.Int64)
	}
	if cur != in.TargetSeq {
		return HTMLThread{}, 0, false, &HTMLStalePublicationError{CurrentSeq: cur}
	}

	// 3. Lock thread row.
	q := `SELECT id, artifact_id, original_seq, anchor_json,
		following_tag, following_from_seq, linked_by_kind, linked_by_ref,
		state, rev, last_activity_at, closed_by_kind, closed_by_ref, closed_at, created_at
		FROM artifact_html_thread
		WHERE id = ? AND artifact_id = ?`
	if s.dialect == dialectPostgres {
		q += ` FOR UPDATE`
	}
	var t HTMLThread
	var anchorJSON string
	var followTag, linkedKind, linkedRef, closedKind, closedRef sql.NullString
	var followFrom sql.NullInt64
	var lastAct, closedAt, createdAt dbTime
	err = tx.QueryRowContext(ctx, s.rebind(q), in.ThreadID, in.ArtifactID).Scan(
		&t.ID, &t.ArtifactID, &t.OriginalSeq, &anchorJSON,
		&followTag, &followFrom, &linkedKind, &linkedRef,
		&t.State, &t.Rev, &lastAct, &closedKind, &closedRef, &closedAt, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return HTMLThread{}, 0, false, ErrNotFound
	}
	if err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: lock html thread for tag association: %w", err)
	}
	if err := json.Unmarshal([]byte(anchorJSON), &t.Anchor); err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: unmarshal thread anchor: %w", err)
	}
	t.FollowingTag = followTag.String
	if followFrom.Valid {
		v := int(followFrom.Int64)
		t.FollowingFromSeq = &v
	}
	t.LinkedByKind = linkedKind.String
	t.LinkedByRef = linkedRef.String
	t.LastActivityAt = lastAct.Time
	t.ClosedByKind = closedKind.String
	t.ClosedByRef = closedRef.String
	if closedAt.Valid {
		ct := closedAt.Time
		t.ClosedAt = &ct
	}
	t.CreatedAt = createdAt.Time

	// 4. Repeat of identical binding succeeds without a write.
	if t.FollowingTag != "" {
		if t.FollowingTag == in.Tag && t.FollowingFromSeq != nil && *t.FollowingFromSeq == in.TargetSeq {
			var rev sql.NullInt64
			if err := tx.QueryRowContext(ctx, s.rebind(`SELECT revision FROM artifact_html_change WHERE artifact_id = ?`), in.ArtifactID).Scan(&rev); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return HTMLThread{}, 0, false, fmt.Errorf("artifacts: read html change revision: %w", err)
			}
			return t, rev.Int64, false, nil
		}
		return HTMLThread{}, 0, false, ErrHTMLTagConflict
	}

	// 5. SEC-7: Reject a new tag association on a closed thread under the thread lock.
	if t.State != HTMLThreadStateOpen {
		return HTMLThread{}, 0, false, ErrHTMLThreadClosed
	}

	// 6. Only untagged element threads (non-empty element path, no prior tag) are eligible.
	if t.Anchor.Kind != "element" || t.Anchor.Tag != "" || len(t.Anchor.ElementPath) == 0 {
		return HTMLThread{}, 0, false, ErrHTMLTagIneligible
	}

	// 7. Target publication must be strictly newer than thread origin.
	if in.TargetSeq <= t.OriginalSeq {
		return HTMLThread{}, 0, false, &HTMLStalePublicationError{CurrentSeq: cur}
	}

	// 8. Check expected revision.
	if t.Rev != in.ExpectedRev {
		return HTMLThread{}, 0, false, &HTMLThreadConflictError{ThreadID: t.ID, StoredRev: t.Rev}
	}

	// 9. Atomically fill following_tag, following_from_seq, linked_by and bump rev.
	// Never change state, last_activity_at, anchor_json, or emit a notice.
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_html_thread
		SET following_tag = ?, following_from_seq = ?, linked_by_kind = ?, linked_by_ref = ?, rev = rev + 1
		WHERE id = ? AND artifact_id = ? AND rev = ? AND following_tag IS NULL AND state = ?`),
		in.Tag, in.TargetSeq, in.ActorKind, in.ActorRef,
		t.ID, in.ArtifactID, in.ExpectedRev, HTMLThreadStateOpen)
	if err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: associate html thread tag: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: associate html thread tag: %w", err)
	}
	if n != 1 {
		return HTMLThread{}, 0, false, &HTMLThreadConflictError{ThreadID: t.ID, StoredRev: t.Rev}
	}

	// 10. Bump discussion revision.
	newRev, err := s.bumpHTMLChangeRevisionTx(ctx, tx, in.ArtifactID, at)
	if err != nil {
		return HTMLThread{}, 0, false, err
	}

	if err := tx.Commit(); err != nil {
		return HTMLThread{}, 0, false, fmt.Errorf("artifacts: commit html tag association: %w", err)
	}

	seqCopy := in.TargetSeq
	t.FollowingTag = in.Tag
	t.FollowingFromSeq = &seqCopy
	t.LinkedByKind = in.ActorKind
	t.LinkedByRef = in.ActorRef
	t.Rev++
	return t, newRev, true, nil
}

// GetHTMLCommentsByIDs implements Store: fetches up to 50 comments belonging
// strictly to artifactID and returns them in request order.
func (s *sqlStore) GetHTMLCommentsByIDs(ctx context.Context, artifactID string, ids []string) ([]HTMLCommentWithThread, error) {
	if len(ids) == 0 {
		return []HTMLCommentWithThread{}, nil
	}
	if len(ids) > MaxHTMLCommentsByIDs {
		ids = ids[:MaxHTMLCommentsByIDs]
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, artifactID)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	q := `SELECT c.id, c.artifact_id, c.thread_id, c.author_kind, c.author_ref,
		c.started_seq, c.viewed_seq, c.ordinal, c.reply_to_id, c.body, c.composed_at, c.posted_at,
		t.original_seq, t.anchor_json, t.following_tag, t.following_from_seq, t.state, t.rev, t.last_activity_at, t.created_at
		FROM artifact_html_comment c
		JOIN artifact_html_thread t ON t.id = c.thread_id AND t.artifact_id = c.artifact_id
		WHERE c.artifact_id = ? AND c.id IN (` + strings.Join(placeholders, ",") + `)`

	rows, err := s.db.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("artifacts: get html comments by ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byID := make(map[string]HTMLCommentWithThread, len(ids))
	for rows.Next() {
		var item HTMLCommentWithThread
		var replyTo, followTag sql.NullString
		var followFrom sql.NullInt64
		var anchorJSON string
		var compAt, postAt, lastAct, createdAt dbTime
		if err := rows.Scan(
			&item.Comment.ID, &item.Comment.ArtifactID, &item.Comment.ThreadID,
			&item.Comment.AuthorKind, &item.Comment.AuthorRef,
			&item.Comment.StartedSeq, &item.Comment.ViewedSeq, &item.Comment.Ordinal,
			&replyTo, &item.Comment.Body, &compAt, &postAt,
			&item.Thread.OriginalSeq, &anchorJSON, &followTag, &followFrom,
			&item.Thread.State, &item.Thread.Rev, &lastAct, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("artifacts: scan html comment by id: %w", err)
		}
		if err := json.Unmarshal([]byte(anchorJSON), &item.Thread.Anchor); err != nil {
			return nil, fmt.Errorf("artifacts: unmarshal thread anchor: %w", err)
		}
		item.Comment.ReplyToID = replyTo.String
		item.Comment.ComposedAt = compAt.Time
		item.Comment.PostedAt = postAt.Time
		item.Comment.Mentions = []HTMLMention{}
		item.Thread.ID = item.Comment.ThreadID
		item.Thread.ArtifactID = item.Comment.ArtifactID
		item.Thread.FollowingTag = followTag.String
		if followFrom.Valid {
			v := int(followFrom.Int64)
			item.Thread.FollowingFromSeq = &v
		}
		item.Thread.LastActivityAt = lastAct.Time
		item.Thread.CreatedAt = createdAt.Time
		byID[item.Comment.ID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: get html comments by ids: %w", err)
	}

	out := make([]HTMLCommentWithThread, 0, len(byID))
	foundIDs := make([]string, 0, len(byID))
	for _, id := range ids {
		if item, ok := byID[id]; ok {
			out = append(out, item)
			foundIDs = append(foundIDs, item.Comment.ID)
		}
	}
	if len(foundIDs) > 0 {
		mentionsByCID, err := s.loadHTMLCommentMentions(ctx, artifactID, foundIDs)
		if err != nil {
			return nil, err
		}
		for i := range out {
			if ms, ok := mentionsByCID[out[i].Comment.ID]; ok {
				out[i].Comment.Mentions = ms
			}
		}
	}
	return out, nil
}

// ClaimDueHTMLNotices implements Store: atomically claims up to limit due
// pending or lease-expired notices with a fresh lease token.
func (s *sqlStore) ClaimDueHTMLNotices(ctx context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]HTMLNotice, error) {
	if limit <= 0 {
		limit = 20
	}
	at := now.UTC().Truncate(time.Microsecond)
	leaseToken := uuid.NewString()
	leaseUntil := at.Add(leaseDuration)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("artifacts: begin claim html notices: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Write-first UPDATE avoids SQLite BEGIN DEFERRED lock-upgrade hazards.
	// On PostgreSQL, FOR UPDATE SKIP LOCKED prevents concurrent Hub replicas
	// from claiming or delivering the same due notice simultaneously.
	subselect := `SELECT delivery_id FROM artifact_html_notice
			WHERE expires_at > ?
			  AND ((state = ? AND next_attempt_at <= ?) OR (state = ? AND lease_expires_at <= ?))
			ORDER BY next_attempt_at ASC, delivery_id ASC
			LIMIT ?`
	if s.dialect == dialectPostgres {
		subselect += ` FOR UPDATE SKIP LOCKED`
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_html_notice
		SET state = ?, attempt_count = attempt_count + 1, lease_token = ?, lease_expires_at = ?
		WHERE delivery_id IN (`+subselect+`)`),
		HTMLNoticeStateClaimed, leaseToken, s.timeArg(leaseUntil),
		s.timeArg(at),
		HTMLNoticeStatePending, s.timeArg(at),
		HTMLNoticeStateClaimed, s.timeArg(at),
		limit); err != nil {
		return nil, fmt.Errorf("artifacts: claim html notices: %w", err)
	}

	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT delivery_id, operation_id, artifact_id,
		actor_kind, actor_ref, recipient_kind, recipient_ref, comment_ids_json, viewed_seq,
		state, attempt_count, next_attempt_at, lease_token, lease_expires_at, created_at, expires_at
		FROM artifact_html_notice
		WHERE lease_token = ?
		ORDER BY created_at ASC, delivery_id ASC`), leaseToken)
	if err != nil {
		return nil, fmt.Errorf("artifacts: read claimed html notices: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []HTMLNotice{}
	for rows.Next() {
		var n HTMLNotice
		var cidsJSON string
		var lt sql.NullString
		var nextAt, leaseExp, createdAt, expAt dbTime
		if err := rows.Scan(
			&n.DeliveryID, &n.OperationID, &n.ArtifactID,
			&n.ActorKind, &n.ActorRef, &n.RecipientKind, &n.RecipientRef,
			&cidsJSON, &n.ViewedSeq,
			&n.State, &n.AttemptCount, &nextAt, &lt, &leaseExp, &createdAt, &expAt,
		); err != nil {
			return nil, fmt.Errorf("artifacts: scan html notice: %w", err)
		}
		if err := json.Unmarshal([]byte(cidsJSON), &n.CommentIDs); err != nil {
			return nil, fmt.Errorf("artifacts: unmarshal notice comment ids: %w", err)
		}
		n.NextAttemptAt = nextAt.Time
		n.LeaseToken = lt.String
		if leaseExp.Valid {
			t := leaseExp.Time
			n.LeaseExpires = &t
		}
		n.CreatedAt = createdAt.Time
		n.ExpiresAt = expAt.Time
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: read claimed html notices: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("artifacts: commit claim html notices: %w", err)
	}
	return out, nil
}

// CompleteHTMLNotice implements Store: transitions a claimed notice to finalState
// (delivered, suppressed, or failed) only if its lease token still matches.
func (s *sqlStore) CompleteHTMLNotice(ctx context.Context, deliveryID, leaseToken, finalState string, nextAttempt *time.Time) error {
	res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE artifact_html_notice
		SET state = ?, next_attempt_at = COALESCE(?, next_attempt_at), lease_token = NULL, lease_expires_at = NULL
		WHERE delivery_id = ? AND state = ? AND lease_token = ?`),
		finalState, s.nullTimeArg(nextAttempt), deliveryID, HTMLNoticeStateClaimed, leaseToken)
	if err != nil {
		return fmt.Errorf("artifacts: complete html notice: %w", err)
	}
	if _, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("artifacts: complete html notice: %w", err)
	}
	return nil
}

// UpsertHTMLPresence implements Store: extends the caller's existing presence
// lease for (artifactID, principalKind, principalRef, tabID) or inserts a new
// lease up to maxTabs live tabs per principal per artifact.
func (s *sqlStore) UpsertHTMLPresence(ctx context.Context, row HTMLPresenceRow, now time.Time, maxTabs int) error {
	if row.ArtifactID == "" || row.PrincipalKind == "" || row.PrincipalRef == "" || row.TabID == "" {
		return errors.New("artifacts: UpsertHTMLPresence requires artifact, principal, and tabID")
	}
	if maxTabs <= 0 {
		maxTabs = MaxHTMLPresenceTabsPerPrincipal
	}
	at := now.UTC().Truncate(time.Microsecond)
	exp := row.ExpiresAt.UTC().Truncate(time.Microsecond)

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("artifacts: begin html presence upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.lockLiveArtifact(ctx, tx, row.ArtifactID); err != nil {
		return err
	}

	// Conditional update extends only the caller's own tab lease.
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE artifact_html_presence
		SET viewed_seq = ?, expires_at = ?
		WHERE artifact_id = ? AND principal_kind = ? AND principal_ref = ? AND tab_id = ?`),
		row.ViewedSeq, s.timeArg(exp),
		row.ArtifactID, row.PrincipalKind, row.PrincipalRef, row.TabID)
	if err != nil {
		return fmt.Errorf("artifacts: update html presence: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("artifacts: update html presence: %w", err)
	} else if n == 1 {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("artifacts: commit html presence update: %w", err)
		}
		return nil
	}

	// New tab: prune expired leases for this principal on this artifact first.
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM artifact_html_presence
		WHERE artifact_id = ? AND principal_kind = ? AND principal_ref = ? AND expires_at <= ?`),
		row.ArtifactID, row.PrincipalKind, row.PrincipalRef, s.timeArg(at)); err != nil {
		return fmt.Errorf("artifacts: prune expired html presence: %w", err)
	}

	var liveCount int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM artifact_html_presence
		WHERE artifact_id = ? AND principal_kind = ? AND principal_ref = ? AND expires_at > ?`),
		row.ArtifactID, row.PrincipalKind, row.PrincipalRef, s.timeArg(at)).Scan(&liveCount); err != nil {
		return fmt.Errorf("artifacts: count html presence: %w", err)
	}
	if liveCount >= maxTabs {
		return ErrHTMLTooManyPresenceTabs
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO artifact_html_presence
		(artifact_id, principal_kind, principal_ref, tab_id, viewed_seq, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`),
		row.ArtifactID, row.PrincipalKind, row.PrincipalRef, row.TabID, row.ViewedSeq, s.timeArg(exp)); err != nil {
		return fmt.Errorf("artifacts: insert html presence: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("artifacts: commit html presence insert: %w", err)
	}
	return nil
}

// DeleteHTMLPresence implements Store: removes only the caller's own presence
// lease for (artifactID, principalKind, principalRef, tabID).
func (s *sqlStore) DeleteHTMLPresence(ctx context.Context, artifactID, principalKind, principalRef, tabID string) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM artifact_html_presence
		WHERE artifact_id = ? AND principal_kind = ? AND principal_ref = ? AND tab_id = ?`),
		artifactID, principalKind, principalRef, tabID)
	if err != nil {
		return fmt.Errorf("artifacts: delete html presence: %w", err)
	}
	return nil
}

// ListHTMLPresence implements Store: returns unexpired presence rows for artifactID.
func (s *sqlStore) ListHTMLPresence(ctx context.Context, artifactID string, now time.Time) ([]HTMLPresenceRow, error) {
	at := now.UTC().Truncate(time.Microsecond)
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT artifact_id, principal_kind, principal_ref, tab_id, viewed_seq, expires_at
		FROM artifact_html_presence
		WHERE artifact_id = ? AND expires_at > ?
		ORDER BY principal_kind ASC, principal_ref ASC, viewed_seq ASC, tab_id ASC`),
		artifactID, s.timeArg(at))
	if err != nil {
		return nil, fmt.Errorf("artifacts: list html presence: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []HTMLPresenceRow{}
	for rows.Next() {
		var r HTMLPresenceRow
		var exp dbTime
		if err := rows.Scan(&r.ArtifactID, &r.PrincipalKind, &r.PrincipalRef, &r.TabID, &r.ViewedSeq, &exp); err != nil {
			return nil, fmt.Errorf("artifacts: scan html presence: %w", err)
		}
		r.ExpiresAt = exp.Time
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list html presence: %w", err)
	}
	return out, nil
}

// ReapExpiredHTMLDiscussion implements Store: removes expired pending items
// (30d), expired operation receipts (24h), expired presence leases, and expired
// notices (24h).
func (s *sqlStore) ReapExpiredHTMLDiscussion(ctx context.Context, now time.Time) (int, error) {
	at := now.UTC().Truncate(time.Microsecond)
	pendingCutoff := at.Add(-HTMLPendingTTL)
	total := 0

	queries := []struct {
		q   string
		arg any
	}{
		{`DELETE FROM artifact_html_pending WHERE updated_at <= ?`, s.timeArg(pendingCutoff)},
		{`DELETE FROM artifact_html_operation WHERE expires_at <= ?`, s.timeArg(at)},
		{`DELETE FROM artifact_html_presence WHERE expires_at <= ?`, s.timeArg(at)},
		{`DELETE FROM artifact_html_notice WHERE expires_at <= ?`, s.timeArg(at)},
	}
	for _, step := range queries {
		res, err := s.db.ExecContext(ctx, s.rebind(step.q), step.arg)
		if err != nil {
			return total, fmt.Errorf("artifacts: reap html discussion: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			total += int(n)
		}
	}
	return total, nil
}

func (s *sqlStore) getHTMLPendingTx(ctx context.Context, tx *sql.Tx, artifactID, itemID, authorKind, authorRef string) (HTMLPendingItem, error) {
	row := tx.QueryRowContext(ctx, s.rebind(`SELECT id, artifact_id, author_kind, author_ref,
		started_seq, initial_anchor_json, viewed_seq, rev, anchor_json, thread_id, reply_to_id,
		body, mentions_json, created_at, updated_at
		FROM artifact_html_pending
		WHERE id = ? AND artifact_id = ? AND author_kind = ? AND author_ref = ?`),
		itemID, artifactID, authorKind, authorRef)
	return scanHTMLPendingRow(row)
}

func (s *sqlStore) listGrantsTx(ctx context.Context, tx *sql.Tx, artifactID string) ([]Grant, error) {
	rows, err := tx.QueryContext(ctx, s.rebind("SELECT "+grantColumns+", (encrypted_token IS NOT NULL) FROM artifact_grant WHERE artifact_id = ? ORDER BY created_at, id"), artifactID)
	if err != nil {
		return nil, fmt.Errorf("artifacts: list grants in tx: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Grant{}
	for rows.Next() {
		var (
			g                Grant
			expires, created dbTime
			by               sql.NullString
		)
		if err := rows.Scan(&g.ID, &g.ArtifactID, &g.SubjectKind, &g.SubjectRef, &g.Permission,
			&expires, &by, &created, &g.HasEncryptedToken); err != nil {
			return nil, fmt.Errorf("artifacts: scan grant in tx: %w", err)
		}
		g.ExpiresAt = expires.ptr()
		g.CreatedByRef = by.String
		g.CreatedAt = created.Time
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: list grants in tx: %w", err)
	}
	return out, nil
}

func (s *sqlStore) loadHTMLCommentMentions(ctx context.Context, artifactID string, commentIDs []string) (map[string][]HTMLMention, error) {
	out := make(map[string][]HTMLMention, len(commentIDs))
	if len(commentIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(commentIDs))
	args := make([]any, 0, len(commentIDs)+1)
	args = append(args, artifactID)
	for i, cid := range commentIDs {
		placeholders[i] = "?"
		args = append(args, cid)
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT comment_id, target_kind, target_ref, start_offset, end_offset
		FROM artifact_html_mention
		WHERE artifact_id = ? AND comment_id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY comment_id ASC, start_offset ASC`), args...)
	if err != nil {
		return nil, fmt.Errorf("artifacts: load html comment mentions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid string
		var m HTMLMention
		if err := rows.Scan(&cid, &m.Kind, &m.Ref, &m.Start, &m.End); err != nil {
			return nil, fmt.Errorf("artifacts: scan html comment mention: %w", err)
		}
		out[cid] = append(out[cid], m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artifacts: load html comment mentions: %w", err)
	}
	return out, nil
}

func scanHTMLPendingRow(rs rowScanner) (HTMLPendingItem, error) {
	var item HTMLPendingItem
	var initAnchorJSON, mentionsJSON string
	var anchorJSON, threadID, replyToID sql.NullString
	var createdAt, updatedAt dbTime
	err := rs.Scan(
		&item.ID, &item.ArtifactID, &item.AuthorKind, &item.AuthorRef,
		&item.StartedSeq, &initAnchorJSON, &item.ViewedSeq, &item.Rev,
		&anchorJSON, &threadID, &replyToID, &item.Body, &mentionsJSON,
		&createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return HTMLPendingItem{}, ErrNotFound
	}
	if err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: scan html pending: %w", err)
	}
	if err := json.Unmarshal([]byte(initAnchorJSON), &item.InitialAnchor); err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: unmarshal initial anchor: %w", err)
	}
	if anchorJSON.Valid && anchorJSON.String != "" {
		var a HTMLAnchor
		if err := json.Unmarshal([]byte(anchorJSON.String), &a); err != nil {
			return HTMLPendingItem{}, fmt.Errorf("artifacts: unmarshal pending anchor: %w", err)
		}
		item.Anchor = &a
	}
	item.ThreadID = threadID.String
	item.ReplyToID = replyToID.String
	if err := json.Unmarshal([]byte(mentionsJSON), &item.Mentions); err != nil {
		return HTMLPendingItem{}, fmt.Errorf("artifacts: unmarshal pending mentions: %w", err)
	}
	if item.Mentions == nil {
		item.Mentions = []HTMLMention{}
	}
	item.CreatedAt = createdAt.Time
	item.UpdatedAt = updatedAt.Time
	return item, nil
}
