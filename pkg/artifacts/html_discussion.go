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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/util/plaintext"
)

const (
	htmlDiscussionSegment = "html-discussion"

	// maxHTMLDiscussionRequestBytes caps the JSON body of HTML discussion write
	// requests (1 MiB per design §4).
	maxHTMLDiscussionRequestBytes = 1 << 20

	// maxHTMLAnchorExcerptRunes caps plain text excerpts stored in anchors.
	maxHTMLAnchorExcerptRunes = 512
)

// HTMLDiscussionCommitEvent is emitted to the host after a successful
// SubmitHTMLDiscussion transaction commits.
type HTMLDiscussionCommitEvent struct {
	ArtifactID   string
	Revision     int64
	ViewedSeq    int
	CurrentSeq   int
	CommentIDs   []string
	ThreadIDs    []string
	NoticeQueued bool
}

// HTMLChangesStreamRequest carries the validated parameters for
// GET /api/v1/artifacts/{id}/html-discussion/changes?after=R.
type HTMLChangesStreamRequest struct {
	Artifact      *Artifact
	PrincipalKey  string
	AfterRevision int64
	InitialRev    int64
	InitialSeq    int
	Reauthorize   func(context.Context) (bool, error)
	ReadRevision  func(context.Context) (int64, int, error)
}

// SetHTMLDiscussionCommitHook installs a host callback invoked after a
// non-replayed HTML discussion commit (used to signal local SSE watchers and
// trigger owner notice delivery).
func (s *Service) SetHTMLDiscussionCommitHook(fn func(context.Context, HTMLDiscussionCommitEvent)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.htmlDiscussionCommitHook = fn
}

// SetHTMLChangesHandler installs the host SSE stream handler for
// GET /api/v1/artifacts/{id}/html-discussion/changes.
func (s *Service) SetHTMLChangesHandler(fn func(http.ResponseWriter, *http.Request, HTMLChangesStreamRequest)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.htmlChangesHandler = fn
}

// handleHTMLDiscussion dispatches /api/v1/artifacts/{id}/html-discussion[...].
func (s *Service) handleHTMLDiscussion(w http.ResponseWriter, r *http.Request, id string, tail []string) {
	ctx := r.Context()
	if !s.featureEnabled(ctx, FeatureHTMLReviews) {
		writeError(w, http.StatusNotFound, "experiment_disabled", "HTML artifact reviews are not enabled")
		return
	}

	switch {
	case len(tail) == 0:
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleGetHTMLDiscussion(w, r, id)

	case len(tail) == 2 && tail[0] == "threads":
		switch {
		case isRead(r.Method):
			s.handleGetHTMLThread(w, r, id, tail[1])
		case r.Method == http.MethodPatch:
			s.handlePatchHTMLThread(w, r, id, tail[1])
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPatch)
		}

	case len(tail) == 3 && tail[0] == "threads" && tail[2] == "tag":
		if r.Method != http.MethodPut {
			writeMethodNotAllowed(w, http.MethodPut)
			return
		}
		s.handleAssociateHTMLThreadTag(w, r, id, tail[1])

	case len(tail) == 1 && tail[0] == "comments":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleGetHTMLCommentsByIDs(w, r, id)

	case len(tail) == 1 && tail[0] == "pending":
		switch {
		case isRead(r.Method):
			s.handleListHTMLPending(w, r, id)
		case r.Method == http.MethodPost:
			s.handleCreateHTMLPending(w, r, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}

	case len(tail) == 2 && tail[0] == "pending" && tail[1] == "discard":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleDiscardHTMLPending(w, r, id)

	case len(tail) == 2 && tail[0] == "pending":
		switch r.Method {
		case http.MethodPut:
			s.handleUpdateHTMLPending(w, r, id, tail[1])
		case http.MethodDelete:
			s.handleDeleteHTMLPending(w, r, id, tail[1])
		default:
			writeMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
		}

	case len(tail) == 1 && tail[0] == "submit":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleSubmitHTMLDiscussion(w, r, id)

	case len(tail) == 1 && tail[0] == "changes":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleHTMLChanges(w, r, id)

	case len(tail) == 1 && tail[0] == "presence":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleGetHTMLPresence(w, r, id)

	case len(tail) == 2 && tail[0] == "presence":
		switch r.Method {
		case http.MethodPut:
			s.handlePutHTMLPresence(w, r, id, tail[1])
		case http.MethodDelete:
			s.handleDeleteHTMLPresence(w, r, id, tail[1])
		default:
			writeMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
		}

	default:
		writeNotFound(w)
	}
}

// --- API response DTOs ---

type htmlAllowedActionsDTO struct {
	CanComment bool `json:"canComment"`
	CanSubmit  bool `json:"canSubmit"`
	CanClose   bool `json:"canClose"`
}

type htmlCommentDTO struct {
	ID                string        `json:"id"`
	ThreadID          string        `json:"threadId"`
	Ordinal           int           `json:"ordinal"`
	ReplyToID         string        `json:"replyToId,omitempty"`
	StartedSeq        int           `json:"startedSeq"`
	ViewedSeq         int           `json:"viewedSeq"`
	AuthorKind        string        `json:"authorKind"`
	AuthorRef         string        `json:"authorRef"`
	AuthorDisplayName string        `json:"authorDisplayName,omitempty"`
	Body              string        `json:"body"`
	Mentions          []HTMLMention `json:"mentions"`
	ComposedAt        time.Time     `json:"composedAt"`
	PostedAt          time.Time     `json:"postedAt"`
}

type htmlThreadSummaryDTO struct {
	ID               string         `json:"id"`
	OriginalSeq      int            `json:"originalSeq"`
	Anchor           HTMLAnchor     `json:"anchor"`
	FollowingTag     string         `json:"followingTag,omitempty"`
	FollowingFromSeq *int           `json:"followingFromSeq,omitempty"`
	State            string         `json:"state"`
	Attachment       string         `json:"attachment"`
	DetachReason     string         `json:"detachReason,omitempty"`
	Rev              int            `json:"rev"`
	LastActivityAt   time.Time      `json:"lastActivityAt"`
	ClosedByKind     string         `json:"closedByKind,omitempty"`
	ClosedByRef      string         `json:"closedByRef,omitempty"`
	ClosedAt         *time.Time     `json:"closedAt,omitempty"`
	CanClose         bool           `json:"canClose"`
	ReplyCount       int            `json:"replyCount"`
	Root             htmlCommentDTO `json:"root"`
}

type htmlDiscussionResponse struct {
	ArtifactID     string                 `json:"artifactId"`
	Revision       int64                  `json:"revision"`
	CurrentSeq     int                    `json:"currentSeq"`
	ViewedSeq      int                    `json:"viewedSeq"`
	AllowedActions htmlAllowedActionsDTO  `json:"allowedActions"`
	Targets        []HTMLReviewTarget     `json:"targets"`
	Threads        []htmlThreadSummaryDTO `json:"threads"`
	NextCursor     string                 `json:"nextCursor,omitempty"`
}

type htmlThreadDetailResponse struct {
	ArtifactID       string           `json:"artifactId"`
	Revision         int64            `json:"revision"`
	CurrentSeq       int              `json:"currentSeq"`
	ViewedSeq        int              `json:"viewedSeq"`
	ID               string           `json:"id"`
	OriginalSeq      int              `json:"originalSeq"`
	Anchor           HTMLAnchor       `json:"anchor"`
	FollowingTag     string           `json:"followingTag,omitempty"`
	FollowingFromSeq *int             `json:"followingFromSeq,omitempty"`
	LinkedByKind     string           `json:"linkedByKind,omitempty"`
	LinkedByRef      string           `json:"linkedByRef,omitempty"`
	State            string           `json:"state"`
	Attachment       string           `json:"attachment"`
	DetachReason     string           `json:"detachReason,omitempty"`
	Rev              int              `json:"rev"`
	LastActivityAt   time.Time        `json:"lastActivityAt"`
	ClosedByKind     string           `json:"closedByKind,omitempty"`
	ClosedByRef      string           `json:"closedByRef,omitempty"`
	ClosedAt         *time.Time       `json:"closedAt,omitempty"`
	CanClose         bool             `json:"canClose"`
	Comments         []htmlCommentDTO `json:"comments"`
	HasMore          bool             `json:"hasMore"`
}

type htmlAssociateThreadTagResponse struct {
	ArtifactID       string     `json:"artifactId"`
	Revision         int64      `json:"revision"`
	CurrentSeq       int        `json:"currentSeq"`
	ViewedSeq        int        `json:"viewedSeq"`
	ID               string     `json:"id"`
	OriginalSeq      int        `json:"originalSeq"`
	Anchor           HTMLAnchor `json:"anchor"`
	FollowingTag     string     `json:"followingTag"`
	FollowingFromSeq int        `json:"followingFromSeq"`
	LinkedByKind     string     `json:"linkedByKind,omitempty"`
	LinkedByRef      string     `json:"linkedByRef,omitempty"`
	State            string     `json:"state"`
	Attachment       string     `json:"attachment"`
	Rev              int        `json:"rev"`
	LastActivityAt   time.Time  `json:"lastActivityAt"`
}

type htmlCommentLookupDTO struct {
	CommentID         string        `json:"commentId"`
	ThreadID          string        `json:"threadId"`
	OriginalSeq       int           `json:"originalSeq"`
	StartedSeq        int           `json:"startedSeq"`
	ViewedSeq         int           `json:"viewedSeq"`
	Ordinal           int           `json:"ordinal"`
	State             string        `json:"state"`
	File              string        `json:"file"`
	Tag               string        `json:"tag,omitempty"`
	Anchor            HTMLAnchor    `json:"anchor"`
	AuthorKind        string        `json:"authorKind"`
	AuthorRef         string        `json:"authorRef"`
	AuthorDisplayName string        `json:"authorDisplayName,omitempty"`
	ReplyToID         string        `json:"replyToId,omitempty"`
	Body              string        `json:"body"`
	Mentions          []HTMLMention `json:"mentions"`
	ComposedAt        time.Time     `json:"composedAt"`
	PostedAt          time.Time     `json:"postedAt"`
}

type htmlCommentsLookupResponse struct {
	ArtifactID string                 `json:"artifactId"`
	ViewedSeq  int                    `json:"viewedSeq"`
	Comments   []htmlCommentLookupDTO `json:"comments"`
}

type htmlPendingDTO struct {
	ID                 string        `json:"id"`
	ArtifactID         string        `json:"artifactId"`
	StartedSeq         int           `json:"startedSeq"`
	InitialAnchor      HTMLAnchor    `json:"initialAnchor"`
	ViewedSeq          int           `json:"viewedSeq"`
	Rev                int           `json:"rev"`
	Anchor             *HTMLAnchor   `json:"anchor,omitempty"`
	ThreadID           string        `json:"threadId,omitempty"`
	ReplyToID          string        `json:"replyToId,omitempty"`
	Body               string        `json:"body"`
	Mentions           []HTMLMention `json:"mentions"`
	MatchStatus        string        `json:"matchStatus,omitempty"`
	CurrentTargetLabel string        `json:"currentTargetLabel,omitempty"`
	CurrentTargetFile  string        `json:"currentTargetFile,omitempty"`
	CreatedAt          time.Time     `json:"createdAt"`
	UpdatedAt          time.Time     `json:"updatedAt"`
	ExpiresAt          time.Time     `json:"expiresAt"`
}

type htmlPendingListResponse struct {
	ArtifactID string           `json:"artifactId"`
	CurrentSeq int              `json:"currentSeq"`
	Items      []htmlPendingDTO `json:"items"`
}

type htmlSubmitResponse struct {
	CommentIDs []string `json:"commentIds"`
	ThreadIDs  []string `json:"threadIds"`
	Revision   int64    `json:"revision"`
	ViewedSeq  int      `json:"viewedSeq"`
	Delivery   string   `json:"delivery"`
	Replayed   bool     `json:"replayed,omitempty"`
}

type htmlPresenceParticipantDTO struct {
	DisplayName string `json:"displayName"`
	Versions    []int  `json:"versions"`
}

type htmlPresenceResponse struct {
	ArtifactID   string                       `json:"artifactId"`
	Participants []htmlPresenceParticipantDTO `json:"participants"`
}

type htmlPresencePutResponse struct {
	ViewedSeq  int       `json:"viewedSeq"`
	ExpiresAt  time.Time `json:"expiresAt"`
	TTLSeconds int       `json:"ttlSeconds"`
}

// --- Handlers ---

func (s *Service) resolveReadyHTMLVersion(w http.ResponseWriter, r *http.Request, b backend, a *Artifact, rawSeq string) (*Version, []File, bool) {
	seq := a.CurrentSeq
	if rawSeq != "" {
		parsed, ok := parseSeq(rawSeq)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_version", "version must be a positive integer")
			return nil, nil, false
		}
		seq = parsed
	}
	if seq <= 0 {
		writeError(w, http.StatusConflict, "no_ready_version", "artifact has no ready publication")
		return nil, nil, false
	}
	v, err := b.store.GetVersion(r.Context(), a.ID, seq)
	if errors.Is(err, ErrNotFound) {
		writeNotFound(w)
		return nil, nil, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "artifacts: get version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read version")
		return nil, nil, false
	}
	if v.State != VersionStateReady || v.Kind != VersionKindPublish {
		writeError(w, http.StatusConflict, "invalid_version", "version is not a ready HTML publication")
		return nil, nil, false
	}
	files, err := b.store.ListFiles(r.Context(), v.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "artifacts: list files failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read version files")
		return nil, nil, false
	}
	var isHTML bool
	for _, f := range files {
		if f.Path == v.EntryPath && f.MediaType == "text/html" {
			isHTML = true
			break
		}
	}
	if !isHTML {
		writeError(w, http.StatusConflict, "not_html_artifact", "target version is not an HTML publication")
		return nil, nil, false
	}
	return v, files, true
}

func (s *Service) readableHTMLArtifact(w http.ResponseWriter, r *http.Request, id string) (backend, *Artifact, bool) {
	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return b, nil, false
	}
	if a.ScopeKind != ScopeKindProject || a.ScopeRef == "" {
		writeNotFound(w)
		return b, nil, false
	}
	return b, a, true
}

func (s *Service) writableHTMLArtifact(w http.ResponseWriter, r *http.Request, id string) (backend, *Artifact, writeAccess, bool) {
	b, a, access, ok := s.writableArtifact(w, r, id)
	if !ok {
		return b, nil, accessNone, false
	}
	if a.ScopeKind != ScopeKindProject || a.ScopeRef == "" {
		writeNotFound(w)
		return b, nil, accessNone, false
	}
	return b, a, access, true
}

func (s *Service) handleGetHTMLDiscussion(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	v, files, ok := s.resolveReadyHTMLVersion(w, r, b, a, r.URL.Query().Get("version"))
	if !ok {
		return
	}
	idx, err := s.loadValidatedHTMLIndex(ctx, b, v.ID, files)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: validate html review index failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load HTML target index")
		return
	}

	state := r.URL.Query().Get("state")
	if state == "" {
		state = HTMLThreadStateOpen
	}
	if state != HTMLThreadStateOpen && state != HTMLThreadStateClosed && state != "all" {
		writeError(w, http.StatusBadRequest, "invalid_state", "state must be open, closed, or all")
		return
	}
	location := r.URL.Query().Get("location")
	if location == "" {
		location = "all"
	}
	if location != "all" && location != "attached" && location != "detached" {
		writeError(w, http.StatusBadRequest, "invalid_location", "location must be all, attached, or detached")
		return
	}

	limit := DefaultHTMLThreadLimit
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		if n > MaxHTMLThreadLimit {
			n = MaxHTMLThreadLimit
		}
		limit = n
	}

	var after *HTMLThreadCursor
	if rawCursor := r.URL.Query().Get("cursor"); rawCursor != "" {
		c, err := decodeHTMLThreadCursor(rawCursor)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "invalid cursor")
			return
		}
		after = c
	}

	var mineKind, mineRef string
	if r.URL.Query().Get("mine") == "1" || r.URL.Query().Get("mine") == "true" {
		mineKind, mineRef, _, _ = s.host.Principal(ctx)
	}

	rev, currentSeq, err := b.store.GetHTMLDiscussionRevision(ctx, a.ID)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: read html discussion revision failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read discussion")
		return
	}

	const maxIterations = 10
	var matched []HTMLThreadSummary
	var next *HTMLThreadCursor
	cursor := after
	for iter := 0; iter < maxIterations && len(matched) < limit; iter++ {
		batch, batchNext, err := b.store.ListHTMLThreads(ctx, HTMLThreadQuery{
			ArtifactID:     a.ID,
			State:          state,
			MaxOriginalSeq: v.Seq,
			MineKind:       mineKind,
			MineRef:        mineRef,
			After:          cursor,
			Limit:          limit,
		})
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: list html threads failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not list discussion threads")
			return
		}
		if location == "all" {
			matched = batch
			next = batchNext
			break
		}
		var hasMoreAfterPage bool
		for _, ts := range batch {
			att, _ := htmlThreadAttachment(ts.Thread, v.Seq, idx)
			if location == "attached" && att != "attached" {
				continue
			}
			if location == "detached" && att != "detached" {
				continue
			}
			if len(matched) < limit {
				matched = append(matched, ts)
			} else {
				hasMoreAfterPage = true
				break
			}
		}
		if hasMoreAfterPage {
			last := matched[len(matched)-1]
			next = &HTMLThreadCursor{LastActivityAt: last.Thread.LastActivityAt, ID: last.Thread.ID}
			break
		}
		if batchNext == nil {
			next = nil
			break
		}
		if len(matched) >= limit {
			last := matched[len(matched)-1]
			next = &HTMLThreadCursor{LastActivityAt: last.Thread.LastActivityAt, ID: last.Thread.ID}
			break
		}
		if iter == maxIterations-1 {
			next = batchNext
			break
		}
		cursor = batchNext
	}

	access, err := s.canWriteErr(ctx, b, a)
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return
	}
	canComment := access.allowsKind(VersionKindReview)
	canPublish := access.canPublish()
	callerKind, callerRef, _, _ := s.host.Principal(ctx)

	names := s.resolveHTMLAuthorNames(ctx, matched)
	dtos := make([]htmlThreadSummaryDTO, 0, len(matched))
	for _, ts := range matched {
		att, detachReason := htmlThreadAttachment(ts.Thread, v.Seq, idx)
		isRootAuthor := ts.Root.AuthorKind == callerKind && ts.Root.AuthorRef == callerRef
		canCloseThread := htmlThreadCanClose(ts.Thread.State, canComment, canPublish, isRootAuthor)
		dtos = append(dtos, htmlThreadSummaryDTO{
			ID:               ts.Thread.ID,
			OriginalSeq:      ts.Thread.OriginalSeq,
			Anchor:           ts.Thread.Anchor,
			FollowingTag:     ts.Thread.FollowingTag,
			FollowingFromSeq: ts.Thread.FollowingFromSeq,
			State:            ts.Thread.State,
			Attachment:       att,
			DetachReason:     detachReason,
			Rev:              ts.Thread.Rev,
			LastActivityAt:   ts.Thread.LastActivityAt,
			ClosedByKind:     ts.Thread.ClosedByKind,
			ClosedByRef:      ts.Thread.ClosedByRef,
			ClosedAt:         ts.Thread.ClosedAt,
			CanClose:         canCloseThread,
			ReplyCount:       ts.ReplyCount,
			Root:             toHTMLCommentDTO(ts.Root, names),
		})
	}

	resp := htmlDiscussionResponse{
		ArtifactID: a.ID,
		Revision:   rev,
		CurrentSeq: currentSeq,
		ViewedSeq:  v.Seq,
		AllowedActions: htmlAllowedActionsDTO{
			CanComment: canComment,
			CanSubmit:  canComment,
			CanClose:   canComment,
		},
		Targets: idx.Targets,
		Threads: dtos,
	}
	if next != nil {
		resp.NextCursor = encodeHTMLThreadCursor(*next)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleGetHTMLThread(w http.ResponseWriter, r *http.Request, id, threadID string) {
	ctx := r.Context()
	if !canonicalID(threadID) {
		writeNotFound(w)
		return
	}
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	v, files, ok := s.resolveReadyHTMLVersion(w, r, b, a, r.URL.Query().Get("version"))
	if !ok {
		return
	}
	idx, err := s.loadValidatedHTMLIndex(ctx, b, v.ID, files)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: validate html review index failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load HTML target index")
		return
	}

	afterOrdinal := 0
	if rawAfter := r.URL.Query().Get("afterOrdinal"); rawAfter != "" {
		n, err := strconv.Atoi(rawAfter)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "afterOrdinal must be a non-negative integer")
			return
		}
		afterOrdinal = n
	}
	limit := DefaultHTMLThreadLimit
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		if n > MaxHTMLThreadLimit {
			n = MaxHTMLThreadLimit
		}
		limit = n
	}

	rev, currentSeq, err := b.store.GetHTMLDiscussionRevision(ctx, a.ID)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: read html discussion revision failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read discussion")
		return
	}
	t, comments, hasMore, err := b.store.GetHTMLThread(ctx, a.ID, threadID, afterOrdinal, limit)
	if errors.Is(err, ErrNotFound) {
		writeNotFound(w)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: get html thread failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read thread")
		return
	}
	if t.OriginalSeq > v.Seq {
		writeNotFound(w)
		return
	}

	access, err := s.canWriteErr(ctx, b, a)
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return
	}
	canComment := access.allowsKind(VersionKindReview)
	canPublish := access.canPublish()
	isRootAuthor := false
	if canComment && t.State != HTMLThreadStateOpen && !canPublish {
		callerKind, callerRef, _, _ := s.host.Principal(ctx)
		if len(comments) > 0 && comments[0].Ordinal == 1 {
			isRootAuthor = comments[0].AuthorKind == callerKind && comments[0].AuthorRef == callerRef
		} else if afterOrdinal > 0 {
			_, rootComments, _, rerr := b.store.GetHTMLThread(ctx, a.ID, threadID, 0, 1)
			if rerr == nil && len(rootComments) > 0 && rootComments[0].Ordinal == 1 {
				isRootAuthor = rootComments[0].AuthorKind == callerKind && rootComments[0].AuthorRef == callerRef
			}
		}
	}
	canCloseThread := htmlThreadCanClose(t.State, canComment, canPublish, isRootAuthor)

	names := s.resolveHTMLCommentAuthorNames(ctx, comments)
	commentDTOs := make([]htmlCommentDTO, 0, len(comments))
	for _, c := range comments {
		commentDTOs = append(commentDTOs, toHTMLCommentDTO(c, names))
	}
	att, detachReason := htmlThreadAttachment(t, v.Seq, idx)
	writeJSON(w, http.StatusOK, htmlThreadDetailResponse{
		ArtifactID:       a.ID,
		Revision:         rev,
		CurrentSeq:       currentSeq,
		ViewedSeq:        v.Seq,
		ID:               t.ID,
		OriginalSeq:      t.OriginalSeq,
		Anchor:           t.Anchor,
		FollowingTag:     t.FollowingTag,
		FollowingFromSeq: t.FollowingFromSeq,
		LinkedByKind:     t.LinkedByKind,
		LinkedByRef:      t.LinkedByRef,
		State:            t.State,
		Attachment:       att,
		DetachReason:     detachReason,
		Rev:              t.Rev,
		LastActivityAt:   t.LastActivityAt,
		ClosedByKind:     t.ClosedByKind,
		ClosedByRef:      t.ClosedByRef,
		ClosedAt:         t.ClosedAt,
		CanClose:         canCloseThread,
		Comments:         commentDTOs,
		HasMore:          hasMore,
	})
}

type associateHTMLThreadTagRequest struct {
	TargetSeq   int    `json:"targetSeq"`
	File        string `json:"file"`
	Tag         string `json:"tag"`
	ExpectedRev int    `json:"expectedRev"`
}

func (s *Service) handleAssociateHTMLThreadTag(w http.ResponseWriter, r *http.Request, id, threadID string) {
	ctx := r.Context()
	if !canonicalID(threadID) {
		writeNotFound(w)
		return
	}
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.canPublish() {
		writeError(w, http.StatusForbidden, "forbidden", "publish access is required to associate a durable tag")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if kind != PrincipalKindAgent {
		writeError(w, http.StatusForbidden, "forbidden", "only the publishing agent can associate a durable tag")
		return
	}
	if !s.chargePrincipal(w, LimitHTMLDiscussionPending, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxHTMLDiscussionRequestBytes)
	if !ok {
		return
	}
	var req associateHTMLThreadTagRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	if req.TargetSeq <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_version", "targetSeq must be a positive integer")
		return
	}
	if !ValidHTMLReviewTag(req.Tag) {
		writeError(w, http.StatusBadRequest, "invalid_tag", "tag must match [A-Za-z][A-Za-z0-9_-]{0,63}")
		return
	}
	if req.File == "" {
		writeError(w, http.StatusBadRequest, "invalid_file", "file is required")
		return
	}
	if req.ExpectedRev <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_rev", "expectedRev must be a positive integer")
		return
	}

	if req.TargetSeq != a.CurrentSeq {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":      "stale_publication",
			"message":    "targetSeq must match the current ready HTML publication",
			"currentSeq": a.CurrentSeq,
		})
		return
	}

	v, files, ok := s.resolveReadyHTMLVersion(w, r, b, a, strconv.Itoa(req.TargetSeq))
	if !ok {
		return
	}
	if v.CreatedByKind != kind || v.CreatedByRef != ref {
		writeError(w, http.StatusForbidden, "forbidden", "only the agent that published the target version can associate a durable tag")
		return
	}

	// Verify registered index metadata before entering the transaction.
	idx, err := s.loadValidatedHTMLIndex(ctx, b, v.ID, files)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: validate html review index failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not validate HTML target index")
		return
	}
	target, found := idx.ByTag[req.Tag]
	if !found || target.Dynamic || target.File != req.File {
		writeError(w, http.StatusBadRequest, "unknown_target", "tag must match a unique static target in scion-review.json on the declared file")
		return
	}

	t, newRev, mutated, err := b.store.AssociateHTMLThreadTag(ctx, AssociateHTMLThreadTagInput{
		ArtifactID:  a.ID,
		ThreadID:    threadID,
		TargetSeq:   v.Seq,
		Tag:         target.Tag,
		ExpectedRev: req.ExpectedRev,
		ActorKind:   kind,
		ActorRef:    ref,
		Now:         s.now(),
	})
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}

	if mutated {
		s.mu.RLock()
		hook := s.htmlDiscussionCommitHook
		s.mu.RUnlock()
		if hook != nil {
			hook(ctx, HTMLDiscussionCommitEvent{
				ArtifactID:   a.ID,
				Revision:     newRev,
				ViewedSeq:    v.Seq,
				CurrentSeq:   v.Seq,
				ThreadIDs:    []string{t.ID},
				NoticeQueued: false,
			})
		}
	}

	fromSeq := v.Seq
	if t.FollowingFromSeq != nil {
		fromSeq = *t.FollowingFromSeq
	}
	att, _ := htmlThreadAttachment(t, v.Seq, idx)
	writeJSON(w, http.StatusOK, htmlAssociateThreadTagResponse{
		ArtifactID:       a.ID,
		Revision:         newRev,
		CurrentSeq:       v.Seq,
		ViewedSeq:        v.Seq,
		ID:               t.ID,
		OriginalSeq:      t.OriginalSeq,
		Anchor:           t.Anchor,
		FollowingTag:     t.FollowingTag,
		FollowingFromSeq: fromSeq,
		LinkedByKind:     t.LinkedByKind,
		LinkedByRef:      t.LinkedByRef,
		State:            t.State,
		Attachment:       att,
		Rev:              t.Rev,
		LastActivityAt:   t.LastActivityAt,
	})
}

type patchHTMLThreadRequest struct {
	ExpectedRev int    `json:"expectedRev"`
	State       string `json:"state"`
}

type patchHTMLThreadResponse struct {
	ArtifactID       string     `json:"artifactId"`
	Revision         int64      `json:"revision"`
	ID               string     `json:"id"`
	OriginalSeq      int        `json:"originalSeq"`
	Anchor           HTMLAnchor `json:"anchor"`
	FollowingTag     string     `json:"followingTag,omitempty"`
	FollowingFromSeq *int       `json:"followingFromSeq,omitempty"`
	State            string     `json:"state"`
	Rev              int        `json:"rev"`
	LastActivityAt   time.Time  `json:"lastActivityAt"`
	ClosedByKind     string     `json:"closedByKind,omitempty"`
	ClosedByRef      string     `json:"closedByRef,omitempty"`
	ClosedAt         *time.Time `json:"closedAt,omitempty"`
	CanClose         bool       `json:"canClose"`
}

func (s *Service) handlePatchHTMLThread(w http.ResponseWriter, r *http.Request, id, threadID string) {
	ctx := r.Context()
	if !canonicalID(threadID) {
		writeNotFound(w)
		return
	}
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to change thread state")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionPending, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxHTMLDiscussionRequestBytes)
	if !ok {
		return
	}
	var req patchHTMLThreadRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	if req.ExpectedRev <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_rev", "expectedRev must be a positive integer")
		return
	}
	if req.State != HTMLThreadStateOpen && req.State != HTMLThreadStateClosed {
		writeError(w, http.StatusBadRequest, "invalid_state", "state must be open or closed")
		return
	}

	validateActorInTx, ok := s.prepareHTMLActorWriteValidator(w, r, b, a, kind, ref)
	if !ok {
		return
	}

	res, err := b.store.SetHTMLThreadState(ctx, SetHTMLThreadStateInput{
		ArtifactID:        a.ID,
		ThreadID:          threadID,
		State:             req.State,
		ExpectedRev:       req.ExpectedRev,
		ActorKind:         kind,
		ActorRef:          ref,
		CanComment:        access.allowsKind(VersionKindReview),
		CanPublish:        access.canPublish(),
		Now:               s.now(),
		ValidateActorInTx: validateActorInTx,
	})
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}
	t := res.Thread
	if res.Changed {
		s.mu.RLock()
		hook := s.htmlDiscussionCommitHook
		s.mu.RUnlock()
		if hook != nil {
			hook(ctx, HTMLDiscussionCommitEvent{
				ArtifactID:   a.ID,
				Revision:     res.Revision,
				ViewedSeq:    a.CurrentSeq,
				CurrentSeq:   a.CurrentSeq,
				ThreadIDs:    []string{t.ID},
				NoticeQueued: false,
			})
		}
	}

	writeJSON(w, http.StatusOK, patchHTMLThreadResponse{
		ArtifactID:       a.ID,
		Revision:         res.Revision,
		ID:               t.ID,
		OriginalSeq:      t.OriginalSeq,
		Anchor:           t.Anchor,
		FollowingTag:     t.FollowingTag,
		FollowingFromSeq: t.FollowingFromSeq,
		State:            t.State,
		Rev:              t.Rev,
		LastActivityAt:   t.LastActivityAt,
		ClosedByKind:     t.ClosedByKind,
		ClosedByRef:      t.ClosedByRef,
		ClosedAt:         t.ClosedAt,
		CanClose:         htmlThreadCanClose(t.State, res.CanComment, res.CanPublish, res.IsRootAuthor),
	})
}

func (s *Service) handleGetHTMLCommentsByIDs(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	v, _, ok := s.resolveReadyHTMLVersion(w, r, b, a, r.URL.Query().Get("version"))
	if !ok {
		return
	}
	rawIDs := strings.TrimSpace(r.URL.Query().Get("ids"))
	if rawIDs == "" {
		writeError(w, http.StatusBadRequest, "invalid_ids", "ids query parameter is required")
		return
	}
	parts := strings.Split(rawIDs, ",")
	if len(parts) > MaxHTMLCommentsByIDs {
		writeError(w, http.StatusBadRequest, "too_many_ids", "at most 50 comment IDs may be requested")
		return
	}
	ids := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if !canonicalID(p) {
			writeError(w, http.StatusBadRequest, "invalid_ids", "every comment ID must be a valid UUID")
			return
		}
		ids = append(ids, p)
	}

	items, err := b.store.GetHTMLCommentsByIDs(ctx, a.ID, ids)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: get html comments by ids failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read comments")
		return
	}

	comments := make([]HTMLComment, 0, len(items))
	for _, it := range items {
		comments = append(comments, it.Comment)
	}
	names := s.resolveHTMLCommentAuthorNames(ctx, comments)

	dtos := make([]htmlCommentLookupDTO, 0, len(items))
	for _, it := range items {
		tag := it.Thread.FollowingTag
		if tag == "" {
			tag = it.Thread.Anchor.Tag
		}
		dtos = append(dtos, htmlCommentLookupDTO{
			CommentID:         it.Comment.ID,
			ThreadID:          it.Comment.ThreadID,
			OriginalSeq:       it.Thread.OriginalSeq,
			StartedSeq:        it.Comment.StartedSeq,
			ViewedSeq:         it.Comment.ViewedSeq,
			Ordinal:           it.Comment.Ordinal,
			State:             it.Thread.State,
			File:              it.Thread.Anchor.File,
			Tag:               tag,
			Anchor:            it.Thread.Anchor,
			AuthorKind:        it.Comment.AuthorKind,
			AuthorRef:         it.Comment.AuthorRef,
			AuthorDisplayName: names[PrincipalRef(it.Comment.AuthorKind, it.Comment.AuthorRef)],
			ReplyToID:         it.Comment.ReplyToID,
			Body:              it.Comment.Body,
			Mentions:          enrichHTMLMentions(it.Comment.Mentions, names),
			ComposedAt:        it.Comment.ComposedAt,
			PostedAt:          it.Comment.PostedAt,
		})
	}
	writeJSON(w, http.StatusOK, htmlCommentsLookupResponse{
		ArtifactID: a.ID,
		ViewedSeq:  v.Seq,
		Comments:   dtos,
	})
}

func (s *Service) handleListHTMLPending(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	var seqFilter *int
	if rawSeq := r.URL.Query().Get("version"); rawSeq != "" {
		seq, ok := parseSeq(rawSeq)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_version", "version must be a positive integer")
			return
		}
		seqFilter = &seq
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	items, err := b.store.ListHTMLPending(ctx, a.ID, kind, ref, seqFilter, s.now())
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list html pending failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not list pending comments")
		return
	}

	var currentIdx *ValidatedHTMLIndex
	if len(items) > 0 && a.CurrentSeq > 0 {
		if cv, cfiles, cerr := s.loadReadyHTMLVersionSilent(ctx, b, a.ID, a.CurrentSeq); cerr == nil && cv != nil {
			if idx, ierr := s.loadValidatedHTMLIndex(ctx, b, cv.ID, cfiles); ierr == nil {
				currentIdx = idx
			}
		}
	}

	// Batch-fetch thread states for reply pending items to avoid N+1 queries.
	var replyThreadIDs []string
	seenReplyThread := make(map[string]bool)
	for _, it := range items {
		if it.ThreadID != "" && !seenReplyThread[it.ThreadID] {
			seenReplyThread[it.ThreadID] = true
			replyThreadIDs = append(replyThreadIDs, it.ThreadID)
		}
	}
	var threadStates map[string]string
	if len(replyThreadIDs) > 0 {
		if ts, terr := b.store.GetHTMLThreadStates(ctx, a.ID, replyThreadIDs); terr == nil {
			threadStates = ts
		}
	}

	dtos := make([]htmlPendingDTO, 0, len(items))
	for _, it := range items {
		dto := toHTMLPendingDTO(it)
		if it.ThreadID != "" {
			if st, ok := threadStates[it.ThreadID]; ok {
				if st == HTMLThreadStateClosed {
					dto.MatchStatus = "thread_closed"
				} else {
					dto.MatchStatus = "matched"
				}
			} else {
				dto.MatchStatus = "detached"
			}
		} else if currentIdx != nil {
			tag := it.InitialAnchor.Tag
			if it.Anchor != nil && it.Anchor.Tag != "" {
				tag = it.Anchor.Tag
			}
			if tag != "" {
				if target, ok := currentIdx.ByTag[tag]; ok {
					dto.MatchStatus = "matched"
					dto.CurrentTargetLabel = plaintext.Clean(target.Label, MaxHTMLReviewLabelRunes)
					dto.CurrentTargetFile = target.File
				} else {
					dto.MatchStatus = "detached"
				}
			} else {
				dto.MatchStatus = "detached"
			}
		}
		dtos = append(dtos, dto)
	}
	writeJSON(w, http.StatusOK, htmlPendingListResponse{
		ArtifactID: a.ID,
		CurrentSeq: a.CurrentSeq,
		Items:      dtos,
	})
}

func (s *Service) loadReadyHTMLVersionSilent(ctx context.Context, b backend, artifactID string, seq int) (*Version, []File, error) {
	v, err := b.store.GetVersion(ctx, artifactID, seq)
	if err != nil {
		return nil, nil, err
	}
	if v.State != VersionStateReady || v.Kind != VersionKindPublish {
		return nil, nil, ErrNotFound
	}
	files, err := b.store.ListFiles(ctx, v.ID)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		if f.Path == v.EntryPath && f.MediaType == "text/html" {
			return v, files, nil
		}
	}
	return nil, nil, ErrNotFound
}

type createHTMLPendingRequest struct {
	OperationID string        `json:"operationId"`
	ViewedSeq   int           `json:"viewedSeq"`
	Anchor      *HTMLAnchor   `json:"anchor,omitempty"`
	ThreadID    string        `json:"threadId,omitempty"`
	ReplyToID   string        `json:"replyToId,omitempty"`
	Body        string        `json:"body"`
	Mentions    []HTMLMention `json:"mentions,omitempty"`
}

func (s *Service) handleCreateHTMLPending(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionPending, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxHTMLDiscussionRequestBytes)
	if !ok {
		return
	}
	var req createHTMLPendingRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	if !validUUIDString(req.OperationID) {
		writeError(w, http.StatusBadRequest, "invalid_operation_id", "operationId must be a valid UUID")
		return
	}
	if !validHTMLCommentBody(req.Body) {
		writeError(w, http.StatusBadRequest, "invalid_body", "body must be valid UTF-8 without NULs, nonempty, and at most 4000 characters")
		return
	}
	cleanMentions, err := validateHTMLMentions(req.Body, req.Mentions)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_mentions", err.Error())
		return
	}
	isRoot := req.Anchor != nil
	isReply := req.ThreadID != ""
	if isRoot == isReply {
		writeError(w, http.StatusBadRequest, "invalid_target", "provide either anchor (new thread) or threadId (reply), not both")
		return
	}

	seqStr := ""
	if req.ViewedSeq > 0 {
		seqStr = strconv.Itoa(req.ViewedSeq)
	}
	v, files, ok := s.resolveReadyHTMLVersion(w, r, b, a, seqStr)
	if !ok {
		return
	}

	var initAnchor HTMLAnchor
	var itemAnchor *HTMLAnchor
	if isRoot {
		idx, err := s.loadValidatedHTMLIndex(ctx, b, v.ID, files)
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: validate html review index failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not validate target")
			return
		}
		isAppVersion := false
		if _, aerr := b.store.GetAppVersion(ctx, a.ID, v.Seq); aerr == nil {
			isAppVersion = true
		} else if !errors.Is(aerr, ErrNotFound) {
			slog.ErrorContext(ctx, "artifacts: check app version status failed", "error", aerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not verify app version status")
			return
		}
		clean, errCode, errMsg := validateHTMLAnchor(*req.Anchor, files, idx, isAppVersion)
		if errCode != "" {
			writeError(w, http.StatusBadRequest, errCode, errMsg)
			return
		}
		initAnchor = clean
		itemAnchor = &clean
	} else {
		if !canonicalID(req.ThreadID) {
			writeError(w, http.StatusBadRequest, "invalid_thread_id", "threadId must be a valid UUID")
			return
		}
		if req.ReplyToID != "" && !canonicalID(req.ReplyToID) {
			writeError(w, http.StatusBadRequest, "invalid_reply_to", "replyToId must be a valid UUID")
			return
		}
		initAnchor = HTMLAnchor{Kind: "reply", File: v.EntryPath}
	}

	digest := hashHTMLPendingCreate(v.Seq, itemAnchor, req.ThreadID, req.ReplyToID, req.Body, cleanMentions)
	created, replayed, err := b.store.CreateHTMLPending(ctx, HTMLPendingItem{
		ArtifactID:    a.ID,
		AuthorKind:    kind,
		AuthorRef:     ref,
		StartedSeq:    v.Seq,
		InitialAnchor: initAnchor,
		ViewedSeq:     v.Seq,
		Anchor:        itemAnchor,
		ThreadID:      req.ThreadID,
		ReplyToID:     req.ReplyToID,
		Body:          req.Body,
		Mentions:      cleanMentions,
	}, req.OperationID, digest, s.now(), MaxHTMLPendingPerActor)
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, toHTMLPendingDTO(created))
}

type updateHTMLPendingRequest struct {
	ExpectedRev int           `json:"expectedRev"`
	Body        string        `json:"body"`
	ViewedSeq   *int          `json:"viewedSeq,omitempty"`
	Excerpt     *string       `json:"excerpt,omitempty"`
	Mentions    []HTMLMention `json:"mentions,omitempty"`
}

func (s *Service) handleUpdateHTMLPending(w http.ResponseWriter, r *http.Request, id, itemID string) {
	ctx := r.Context()
	if !canonicalID(itemID) {
		writeNotFound(w)
		return
	}
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionPending, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxHTMLDiscussionRequestBytes)
	if !ok {
		return
	}
	var req updateHTMLPendingRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	if req.ExpectedRev <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_rev", "expectedRev must be a positive integer")
		return
	}
	if !validHTMLCommentBody(req.Body) {
		writeError(w, http.StatusBadRequest, "invalid_body", "body must be valid UTF-8 without NULs, nonempty, and at most 4000 characters")
		return
	}
	cleanMentions, err := validateHTMLMentions(req.Body, req.Mentions)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_mentions", err.Error())
		return
	}

	var nextAnchor *HTMLAnchor
	if req.ViewedSeq != nil {
		if *req.ViewedSeq <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_version", "viewedSeq must be a positive integer")
			return
		}
		existing, err := b.store.GetHTMLPending(ctx, a.ID, itemID, kind, ref, s.now())
		if err != nil {
			writeHTMLDiscussionStoreErr(w, r, err)
			return
		}
		if *req.ViewedSeq < existing.StartedSeq {
			writeError(w, http.StatusBadRequest, "invalid_version", "viewedSeq cannot be earlier than startedSeq")
			return
		}
		v, files, ok := s.resolveReadyHTMLVersion(w, r, b, a, strconv.Itoa(*req.ViewedSeq))
		if !ok {
			return
		}
		if existing.ThreadID == "" {
			// Advancing viewedSeq on a root item requires a verified matching
			// anchor tag in the target version while preserving initialAnchor.
			tag := existing.InitialAnchor.Tag
			if existing.Anchor != nil && existing.Anchor.Tag != "" {
				tag = existing.Anchor.Tag
			}
			if !ValidHTMLReviewTag(tag) {
				writeError(w, http.StatusConflict, "anchor_mismatch", "pending item has no durable tag matching this version")
				return
			}
			idx, err := s.loadValidatedHTMLIndex(ctx, b, v.ID, files)
			if err != nil {
				slog.ErrorContext(ctx, "artifacts: validate html review index failed", "error", err)
				writeError(w, http.StatusInternalServerError, "internal", "could not validate target")
				return
			}
			target, ok := idx.ByTag[tag]
			if !ok {
				writeError(w, http.StatusConflict, "anchor_mismatch", "target element tag does not exist in the requested version")
				return
			}
			isAppVersion := false
			if _, aerr := b.store.GetAppVersion(ctx, a.ID, v.Seq); aerr == nil {
				isAppVersion = true
			} else if !errors.Is(aerr, ErrNotFound) {
				slog.ErrorContext(ctx, "artifacts: check app version status failed", "error", aerr)
				writeError(w, http.StatusInternalServerError, "internal", "could not verify app version status")
				return
			}
			excerpt := existing.InitialAnchor.Excerpt
			if existing.Anchor != nil {
				excerpt = existing.Anchor.Excerpt
			}
			if isAppVersion {
				if req.Excerpt != nil && strings.TrimSpace(*req.Excerpt) != "" {
					writeError(w, http.StatusBadRequest, "invalid_anchor", "live excerpts are not allowed on app versions")
					return
				}
				excerpt = ""
			} else if req.Excerpt != nil {
				if !utf8.ValidString(*req.Excerpt) || strings.ContainsRune(*req.Excerpt, 0) || utf8.RuneCountInString(*req.Excerpt) > maxHTMLAnchorExcerptRunes {
					writeError(w, http.StatusBadRequest, "invalid_anchor", "anchor excerpt is invalid or too long")
					return
				}
				excerpt = plaintext.Clean(*req.Excerpt, maxHTMLAnchorExcerptRunes)
			}
			clean := existing.InitialAnchor
			if existing.Anchor != nil {
				clean = *existing.Anchor
			}
			if clean.Kind == "" {
				clean.Kind = "element"
			}
			clean.File = target.File
			clean.Tag = target.Tag
			clean.Label = plaintext.Clean(target.Label, MaxHTMLReviewLabelRunes)
			clean.Excerpt = excerpt
			nextAnchor = &clean
		}
	}

	updated, err := b.store.UpdateHTMLPending(ctx, a.ID, itemID, kind, ref, req.ExpectedRev, req.Body, cleanMentions, req.ViewedSeq, nextAnchor, s.now())
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toHTMLPendingDTO(updated))
}

func (s *Service) handleDeleteHTMLPending(w http.ResponseWriter, r *http.Request, id, itemID string) {
	ctx := r.Context()
	if !canonicalID(itemID) {
		writeNotFound(w)
		return
	}
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionPending, kind, ref) {
		return
	}

	expectedRev := 0
	if rawRev := r.URL.Query().Get("expectedRev"); rawRev != "" {
		n, err := strconv.Atoi(rawRev)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_rev", "expectedRev must be a positive integer")
			return
		}
		expectedRev = n
	} else {
		raw, ok := readBoundedJSONBody(w, r, 4096)
		if !ok {
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			var body struct {
				ExpectedRev int `json:"expectedRev"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
				return
			}
			expectedRev = body.ExpectedRev
		}
	}
	if expectedRev <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_rev", "expectedRev is required")
		return
	}
	if err := b.store.DeleteHTMLPending(ctx, a.ID, itemID, kind, ref, expectedRev); err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleDiscardHTMLPending(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionPending, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxHTMLDiscussionRequestBytes)
	if !ok {
		return
	}
	var req struct {
		Items []HTMLPendingDiscardSpec `json:"items"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	if len(req.Items) == 0 || len(req.Items) > MaxHTMLSubmitItems {
		writeError(w, http.StatusBadRequest, "invalid_items", "items must contain between 1 and 50 entries")
		return
	}
	seenDiscard := make(map[string]bool, len(req.Items))
	for _, it := range req.Items {
		if !canonicalID(it.ID) || it.ExpectedRev <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_items", "every item must have a valid id and positive expectedRev")
			return
		}
		if seenDiscard[it.ID] {
			writeError(w, http.StatusBadRequest, "invalid_items", "duplicate item id in discard request")
			return
		}
		seenDiscard[it.ID] = true
	}
	if err := b.store.DiscardHTMLPending(ctx, a.ID, kind, ref, req.Items); err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type submitHTMLDiscussionRequest struct {
	OperationID        string               `json:"operationId"`
	ViewedSeq          int                  `json:"viewedSeq"`
	ExpectedCurrentSeq int                  `json:"expectedCurrentSeq"`
	Items              []HTMLSubmitItemSpec `json:"items"`
}

func (s *Service) handleSubmitHTMLDiscussion(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, access, ok := s.writableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionSubmit, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxHTMLDiscussionRequestBytes)
	if !ok {
		return
	}
	var req submitHTMLDiscussionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	if !validUUIDString(req.OperationID) {
		writeError(w, http.StatusBadRequest, "invalid_operation_id", "operationId must be a valid UUID")
		return
	}
	if len(req.Items) == 0 || len(req.Items) > MaxHTMLSubmitItems {
		writeError(w, http.StatusBadRequest, "invalid_items", "items must contain between 1 and 50 entries")
		return
	}
	seenSubmit := make(map[string]bool, len(req.Items))
	for _, it := range req.Items {
		if !canonicalID(it.ID) || it.ExpectedRev <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_items", "every item must have a valid id and positive expectedRev")
			return
		}
		if seenSubmit[it.ID] {
			writeError(w, http.StatusBadRequest, "invalid_items", "duplicate item id in submit request")
			return
		}
		seenSubmit[it.ID] = true
	}
	if req.ViewedSeq <= 0 || req.ExpectedCurrentSeq <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_version", "viewedSeq and expectedCurrentSeq must be positive")
		return
	}
	// Verify viewedSeq is a ready HTML publication.
	if _, _, ok := s.resolveReadyHTMLVersion(w, r, b, a, strconv.Itoa(req.ViewedSeq)); !ok {
		return
	}

	digest := hashHTMLSubmit(req)

	// Check for an existing idempotency receipt before mention pre-checks so a
	// lost-response retry replays cleanly even if a mentioned principal later
	// lost read access or became inactive.
	if prior, found, rerr := b.store.GetHTMLSubmitReceipt(ctx, a.ID, kind, ref, req.OperationID, digest); rerr != nil {
		writeHTMLDiscussionStoreErr(w, r, rerr)
		return
	} else if found {
		delivery := "none"
		if prior.NoticeQueued {
			delivery = "queued"
		}
		writeJSON(w, http.StatusOK, htmlSubmitResponse{
			CommentIDs: prior.CommentIDs,
			ThreadIDs:  prior.ThreadIDs,
			Revision:   prior.Revision,
			ViewedSeq:  prior.ViewedSeq,
			Delivery:   delivery,
			Replayed:   true,
		})
		return
	}

	// Pre-transaction actor write/review validation: freeze all DB-backed
	// policy and credential checks before entering SubmitHTMLDiscussion's
	// transaction so grants are revalidated under lockLiveArtifact with zero
	// Host calls inside tx.
	validateActorInTx, ok := s.prepareHTMLActorWriteValidator(w, r, b, a, kind, ref)
	if !ok {
		return
	}

	// Pre-transaction mention validation: collect distinct non-self mentions
	// across the requested pending items, verify eligibility via
	// artifactmentions.Check (CallerCanGrant: false) and resolve
	// RecipientSubjects before entering the transaction so DB-backed grants
	// can be revalidated under the submit lock with no external calls.
	validateInTx, ok := s.prepareHTMLSubmitMentions(w, r, b, a, kind, ref, req.Items)
	if !ok {
		return
	}

	res, err := b.store.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
		ArtifactID:           a.ID,
		ActorKind:            kind,
		ActorRef:             ref,
		OperationID:          req.OperationID,
		RequestDigest:        digest,
		ViewedSeq:            req.ViewedSeq,
		ExpectedCurrentSeq:   req.ExpectedCurrentSeq,
		Items:                req.Items,
		Now:                  s.now(),
		ValidateActorInTx:    validateActorInTx,
		ValidateMentionsInTx: validateInTx,
	})
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}

	if !res.Replayed {
		if res.FulfilledRequestID != "" && kind == PrincipalKindUser && ref != "" {
			if notifier, ok := s.host.(ReviewRequestNotifier); ok {
				notifier.RequestClosed(ctx, a.ID, ref)
			}
			s.notifyInboxChanged(ctx, ref)
		}
		s.mu.RLock()
		hook := s.htmlDiscussionCommitHook
		s.mu.RUnlock()
		if hook != nil {
			hook(ctx, HTMLDiscussionCommitEvent{
				ArtifactID:   a.ID,
				Revision:     res.Revision,
				ViewedSeq:    res.ViewedSeq,
				CurrentSeq:   req.ExpectedCurrentSeq,
				CommentIDs:   res.CommentIDs,
				ThreadIDs:    res.ThreadIDs,
				NoticeQueued: res.NoticeQueued,
			})
		}
	}

	delivery := "none"
	if res.NoticeQueued {
		delivery = "queued"
	}
	writeJSON(w, http.StatusOK, htmlSubmitResponse{
		CommentIDs: res.CommentIDs,
		ThreadIDs:  res.ThreadIDs,
		Revision:   res.Revision,
		ViewedSeq:  res.ViewedSeq,
		Delivery:   delivery,
		Replayed:   res.Replayed,
	})
}

func (s *Service) handleHTMLChanges(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	var afterRev int64
	if rawAfter := r.URL.Query().Get("after"); rawAfter != "" {
		n, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid_after", "after must be a non-negative integer")
			return
		}
		afterRev = n
	}

	rev, currentSeq, err := b.store.GetHTMLDiscussionRevision(ctx, a.ID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeNotFound(w)
			return
		}
		slog.ErrorContext(ctx, "artifacts: read html revision for changes stream failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not open changes stream")
		return
	}

	s.mu.RLock()
	handler := s.htmlChangesHandler
	s.mu.RUnlock()
	if handler == nil {
		writeError(w, http.StatusServiceUnavailable, "streaming_unavailable", "live HTML discussion stream is not configured")
		return
	}

	reauth := func(rctx context.Context) (bool, error) {
		if !s.featureEnabled(rctx, FeatureHTMLReviews) {
			return false, nil
		}
		curBackend, ok := s.backend()
		if !ok {
			return false, nil
		}
		curArt, err := curBackend.store.GetArtifact(rctx, a.ID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return s.canReadErr(rctx, curBackend, curArt)
	}
	readRev := func(rctx context.Context) (int64, int, error) {
		curBackend, ok := s.backend()
		if !ok {
			return 0, 0, ErrNotFound
		}
		return curBackend.store.GetHTMLDiscussionRevision(rctx, a.ID)
	}

	pKind, pRef, _, _ := s.host.Principal(ctx)
	handler(w, r, HTMLChangesStreamRequest{
		Artifact:      a,
		PrincipalKey:  PrincipalRef(pKind, pRef),
		AfterRevision: afterRev,
		InitialRev:    rev,
		InitialSeq:    currentSeq,
		Reauthorize:   reauth,
		ReadRevision:  readRev,
	})
}

func (s *Service) isInteractiveSession(ctx context.Context) bool {
	checker, ok := s.host.(InteractiveSessionChecker)
	return ok && checker.IsInteractiveSession(ctx)
}

func (s *Service) handlePutHTMLPresence(w http.ResponseWriter, r *http.Request, id, tabID string) {
	ctx := r.Context()
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if kind != PrincipalKindUser || !s.isInteractiveSession(ctx) {
		writeError(w, http.StatusForbidden, "browser_session_required", "HTML review presence requires an interactive browser session")
		return
	}
	if !sessionIDPattern.MatchString(tabID) {
		writeError(w, http.StatusBadRequest, "invalid_tab_id", "tabID must match ^[A-Za-z0-9_-]{22,64}$")
		return
	}
	if !s.chargePrincipal(w, LimitHTMLDiscussionPresence, kind, ref) {
		return
	}

	raw, ok := readBoundedJSONBody(w, r, maxReviewBeatBytes)
	if !ok {
		return
	}
	var req struct {
		ViewedSeq int `json:"viewedSeq"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object with viewedSeq")
		return
	}
	if req.ViewedSeq <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_version", "viewedSeq must be a positive integer")
		return
	}
	v, _, ok := s.resolveReadyHTMLVersion(w, r, b, a, strconv.Itoa(req.ViewedSeq))
	if !ok {
		return
	}

	now := s.now()
	exp := now.Add(HTMLPresenceTTL).UTC().Truncate(time.Microsecond)
	err := b.store.UpsertHTMLPresence(ctx, HTMLPresenceRow{
		ArtifactID:    a.ID,
		PrincipalKind: kind,
		PrincipalRef:  ref,
		TabID:         tabID,
		ViewedSeq:     v.Seq,
		ExpiresAt:     exp,
	}, now, MaxHTMLPresenceTabsPerPrincipal)
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, htmlPresencePutResponse{
		ViewedSeq:  v.Seq,
		ExpiresAt:  exp,
		TTLSeconds: int(HTMLPresenceTTL / time.Second),
	})
}

func (s *Service) handleDeleteHTMLPresence(w http.ResponseWriter, r *http.Request, id, tabID string) {
	ctx := r.Context()
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if kind != PrincipalKindUser || !s.isInteractiveSession(ctx) {
		writeError(w, http.StatusForbidden, "browser_session_required", "HTML review presence requires an interactive browser session")
		return
	}
	if !sessionIDPattern.MatchString(tabID) {
		writeError(w, http.StatusBadRequest, "invalid_tab_id", "tabID must match ^[A-Za-z0-9_-]{22,64}$")
		return
	}
	if !s.chargePrincipal(w, LimitHTMLDiscussionPresence, kind, ref) {
		return
	}
	if err := b.store.DeleteHTMLPresence(ctx, a.ID, kind, ref, tabID); err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleGetHTMLPresence(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	b, a, ok := s.readableHTMLArtifact(w, r, id)
	if !ok {
		return
	}
	callerKind, callerRef, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitHTMLDiscussionPresenceRead, callerKind, callerRef) {
		return
	}
	now := s.now()
	rows, err := b.store.ListHTMLPresence(ctx, a.ID, now)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list html presence failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read presence")
		return
	}

	type groupedPresence struct {
		kind     string
		ref      string
		versions map[int]bool
	}
	byPrincipal := make(map[string]*groupedPresence)
	order := make([]string, 0)
	for _, row := range rows {
		if row.PrincipalKind == "" || row.PrincipalRef == "" {
			continue
		}
		key := PrincipalRef(row.PrincipalKind, row.PrincipalRef)
		g := byPrincipal[key]
		if g == nil {
			g = &groupedPresence{
				kind:     row.PrincipalKind,
				ref:      row.PrincipalRef,
				versions: make(map[int]bool),
			}
			byPrincipal[key] = g
			order = append(order, key)
		}
		if row.ViewedSeq > 0 {
			g.versions[row.ViewedSeq] = true
		}
	}

	// Filter out participants who no longer hold read access (fail closed).
	auth, hasAuth := s.host.(RecipientAuthority)
	var (
		grantsLoaded bool
		grants       []Grant
		grantsErr    error
	)
	loadGrants := func() ([]Grant, error) {
		if !grantsLoaded {
			grants, grantsErr = b.store.ListGrants(ctx, a.ID)
			grantsLoaded = true
		}
		return grants, grantsErr
	}

	authorizedRefs := make([]string, 0, len(order))
	if hasAuth {
		for _, key := range order {
			g := byPrincipal[key]
			subject, rerr := auth.ResolveRecipient(ctx, g.kind, g.ref)
			if rerr != nil {
				slog.WarnContext(ctx, "artifacts: resolving presence participant failed", "error", rerr)
				continue
			}
			if subject == nil {
				continue
			}
			canRead, cerr := principalCanRead(ctx, subject, a, g.kind, g.ref, now, loadGrants)
			if cerr != nil {
				slog.WarnContext(ctx, "artifacts: checking presence participant read access failed", "error", cerr)
				continue
			}
			if !canRead {
				continue
			}
			authorizedRefs = append(authorizedRefs, key)
		}
	}

	// Resolve authorized display names; omit any principal whose display name
	// is unavailable (never expose raw IDs or email addresses).
	var names map[string]string
	if namer, ok := s.host.(PrincipalNamer); ok && len(authorizedRefs) > 0 {
		names = namer.PrincipalDisplayNames(ctx, authorizedRefs)
	}

	participants := make([]htmlPresenceParticipantDTO, 0, len(authorizedRefs))
	for _, key := range authorizedRefs {
		dn := strings.TrimSpace(names[key])
		if dn == "" {
			continue
		}
		g := byPrincipal[key]
		vers := make([]int, 0, len(g.versions))
		for seq := range g.versions {
			vers = append(vers, seq)
		}
		sort.Ints(vers)
		participants = append(participants, htmlPresenceParticipantDTO{
			DisplayName: dn,
			Versions:    vers,
		})
	}
	sort.Slice(participants, func(i, j int) bool {
		li := strings.ToLower(participants[i].DisplayName)
		lj := strings.ToLower(participants[j].DisplayName)
		if li != lj {
			return li < lj
		}
		return participants[i].DisplayName < participants[j].DisplayName
	})

	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, htmlPresenceResponse{
		ArtifactID:   a.ID,
		Participants: participants,
	})
}

// --- Helpers ---

func htmlThreadAttachment(t HTMLThread, viewedSeq int, idx *ValidatedHTMLIndex) (string, string) {
	if t.FollowingTag != "" && (t.FollowingFromSeq == nil || viewedSeq >= *t.FollowingFromSeq) {
		if idx != nil {
			if _, ok := idx.ByTag[t.FollowingTag]; ok {
				return "attached", ""
			}
			if idx.DuplicateTags[t.FollowingTag] {
				return "detached", "duplicate_tag"
			}
		}
		return "detached", "missing_tag"
	}
	if t.OriginalSeq == viewedSeq {
		return "attached", ""
	}
	return "detached", "local_anchor"
}

func validateHTMLAnchor(a HTMLAnchor, files []File, idx *ValidatedHTMLIndex, isAppVersion bool) (HTMLAnchor, string, string) {
	htmlFiles := make(map[string]bool, len(files))
	for _, f := range files {
		if f.MediaType == "text/html" {
			htmlFiles[f.Path] = true
		}
	}
	if !htmlFiles[a.File] {
		return HTMLAnchor{}, "unknown_target", "anchor file does not match an HTML file in this version"
	}
	if !utf8.ValidString(a.Excerpt) || strings.ContainsRune(a.Excerpt, 0) || utf8.RuneCountInString(a.Excerpt) > maxHTMLAnchorExcerptRunes {
		return HTMLAnchor{}, "invalid_anchor", "anchor excerpt is invalid or too long"
	}
	if !utf8.ValidString(a.Label) || strings.ContainsRune(a.Label, 0) || utf8.RuneCountInString(a.Label) > MaxHTMLReviewLabelRunes {
		return HTMLAnchor{}, "invalid_anchor", "anchor label is invalid or too long"
	}
	if isAppVersion && strings.TrimSpace(a.Excerpt) != "" {
		return HTMLAnchor{}, "invalid_anchor", "live excerpts are not allowed on app versions"
	}
	cleanExcerpt := plaintext.Clean(a.Excerpt, maxHTMLAnchorExcerptRunes)
	cleanLabel := plaintext.Clean(a.Label, MaxHTMLReviewLabelRunes)
	if isAppVersion {
		cleanExcerpt = ""
		cleanLabel = ""
	}

	validateElementPath := func(path []int) (bool, []int) {
		if len(path) > MaxHTMLAnchorElementPathDepth {
			return false, nil
		}
		if len(path) == 0 {
			return true, nil
		}
		cp := make([]int, len(path))
		for i, idxVal := range path {
			if idxVal < 0 || idxVal > 100000 {
				return false, nil
			}
			cp[i] = idxVal
		}
		return true, cp
	}

	switch a.Kind {
	case "element":
		if a.Tag != "" {
			if !ValidHTMLReviewTag(a.Tag) {
				return HTMLAnchor{}, "invalid_anchor", "anchor tag is invalid"
			}
			target, ok := idx.ByTag[a.Tag]
			if !ok || target.File != a.File {
				return HTMLAnchor{}, "unknown_target", "anchor tag and file do not match a validated target in this version"
			}
			return HTMLAnchor{
				Kind:    "element",
				File:    target.File,
				Tag:     target.Tag,
				Label:   plaintext.Clean(target.Label, MaxHTMLReviewLabelRunes),
				Excerpt: cleanExcerpt,
			}, "", ""
		}
		// Untagged element (bounded child-index path <= 64, optional relative point, or page root).
		okPath, cleanPath := validateElementPath(a.ElementPath)
		if !okPath {
			return HTMLAnchor{}, "invalid_anchor", "elementPath must have at most 64 non-negative child indices"
		}
		var cleanPoint *HTMLAnchorPoint
		if a.Point != nil {
			if math.IsNaN(a.Point.X) || math.IsInf(a.Point.X, 0) || math.IsNaN(a.Point.Y) || math.IsInf(a.Point.Y, 0) ||
				a.Point.X < 0 || a.Point.X > 1 || a.Point.Y < 0 || a.Point.Y > 1 {
				return HTMLAnchor{}, "invalid_anchor", "point coordinates must be finite values in [0, 1]"
			}
			cleanPoint = &HTMLAnchorPoint{X: a.Point.X, Y: a.Point.Y}
		}
		return HTMLAnchor{
			Kind:        "element",
			File:        a.File,
			Label:       cleanLabel,
			Excerpt:     cleanExcerpt,
			ElementPath: cleanPath,
			Point:       cleanPoint,
		}, "", ""

	case "text":
		if isAppVersion && !a.QuoteConsent {
			return HTMLAnchor{}, "quote_consent_required", "text quote anchors on app versions require explicit quoteConsent"
		}
		okPath, cleanPath := validateElementPath(a.ElementPath)
		if !okPath {
			return HTMLAnchor{}, "invalid_anchor", "elementPath must have at most 64 non-negative child indices"
		}
		// SEC-7: Preserve exact quote, prefix, suffix and scalar offsets verbatim
		// for deterministic matching while validating UTF-8, NULs, and scalar bounds.
		if !utf8.ValidString(a.Quote) || strings.ContainsRune(a.Quote, 0) {
			return HTMLAnchor{}, "invalid_anchor", "quote must be valid UTF-8 without NULs"
		}
		quoteRunes := utf8.RuneCountInString(a.Quote)
		if quoteRunes == 0 || strings.TrimSpace(a.Quote) == "" || quoteRunes > MaxHTMLAnchorQuoteRunes {
			return HTMLAnchor{}, "invalid_anchor", "quote must be nonempty and at most 1024 Unicode scalars"
		}
		if !utf8.ValidString(a.Prefix) || strings.ContainsRune(a.Prefix, 0) || utf8.RuneCountInString(a.Prefix) > MaxHTMLAnchorContextRunes {
			return HTMLAnchor{}, "invalid_anchor", "prefix must be valid UTF-8 without NULs and at most 32 Unicode scalars"
		}
		if !utf8.ValidString(a.Suffix) || strings.ContainsRune(a.Suffix, 0) || utf8.RuneCountInString(a.Suffix) > MaxHTMLAnchorContextRunes {
			return HTMLAnchor{}, "invalid_anchor", "suffix must be valid UTF-8 without NULs and at most 32 Unicode scalars"
		}
		if a.StartOffset == nil || a.EndOffset == nil {
			return HTMLAnchor{}, "invalid_anchor", "startOffset and endOffset are required for text anchors"
		}
		startOff := *a.StartOffset
		endOff := *a.EndOffset
		if startOff < 0 || endOff <= startOff || (endOff-startOff) != quoteRunes {
			return HTMLAnchor{}, "invalid_anchor", "startOffset and endOffset must be valid half-open Unicode scalar offsets matching quote length"
		}
		var cleanTag string
		if a.Tag != "" {
			if !ValidHTMLReviewTag(a.Tag) {
				return HTMLAnchor{}, "invalid_anchor", "anchor tag is invalid"
			}
			target, ok := idx.ByTag[a.Tag]
			if !ok || target.File != a.File {
				return HTMLAnchor{}, "unknown_target", "anchor tag and file do not match a validated target in this version"
			}
			cleanTag = target.Tag
			cleanLabel = plaintext.Clean(target.Label, MaxHTMLReviewLabelRunes)
		}
		sCopy, eCopy := startOff, endOff
		return HTMLAnchor{
			Kind:        "text",
			File:        a.File,
			Tag:         cleanTag,
			Label:       cleanLabel,
			Excerpt:     cleanExcerpt,
			ElementPath: cleanPath,
			Quote:       a.Quote,
			Prefix:      a.Prefix,
			Suffix:      a.Suffix,
			StartOffset: &sCopy,
			EndOffset:   &eCopy,
		}, "", ""

	case "page":
		if a.Tag != "" {
			return HTMLAnchor{}, "invalid_anchor", "page anchor cannot specify a tag"
		}
		return HTMLAnchor{
			Kind:    "page",
			File:    a.File,
			Label:   cleanLabel,
			Excerpt: cleanExcerpt,
		}, "", ""

	default:
		return HTMLAnchor{}, "unsupported_anchor", "anchor kind must be element, text, or page"
	}
}

func (s *Service) resolveHTMLAuthorNames(ctx context.Context, summaries []HTMLThreadSummary) map[string]string {
	comments := make([]HTMLComment, 0, len(summaries))
	for _, ts := range summaries {
		comments = append(comments, ts.Root)
	}
	return s.resolveHTMLCommentAuthorNames(ctx, comments)
}

func (s *Service) resolveHTMLCommentAuthorNames(ctx context.Context, comments []HTMLComment) map[string]string {
	namer, ok := s.host.(PrincipalNamer)
	if !ok || len(comments) == 0 {
		return map[string]string{}
	}
	seen := make(map[string]bool, len(comments))
	refs := make([]string, 0, len(comments))
	addRef := func(kind, ref string) {
		if kind == "" || ref == "" {
			return
		}
		k := PrincipalRef(kind, ref)
		if seen[k] {
			return
		}
		seen[k] = true
		refs = append(refs, k)
	}
	for _, c := range comments {
		addRef(c.AuthorKind, c.AuthorRef)
		for _, m := range c.Mentions {
			addRef(m.Kind, m.Ref)
		}
	}
	if len(refs) == 0 {
		return map[string]string{}
	}
	names := namer.PrincipalDisplayNames(ctx, refs)
	if names == nil {
		return map[string]string{}
	}
	return names
}

func enrichHTMLMentions(mentions []HTMLMention, names map[string]string) []HTMLMention {
	if len(mentions) == 0 {
		return []HTMLMention{}
	}
	out := make([]HTMLMention, len(mentions))
	for i, m := range mentions {
		m.DisplayName = names[PrincipalRef(m.Kind, m.Ref)]
		out[i] = m
	}
	return out
}

func toHTMLCommentDTO(c HTMLComment, names map[string]string) htmlCommentDTO {
	return htmlCommentDTO{
		ID:                c.ID,
		ThreadID:          c.ThreadID,
		Ordinal:           c.Ordinal,
		ReplyToID:         c.ReplyToID,
		StartedSeq:        c.StartedSeq,
		ViewedSeq:         c.ViewedSeq,
		AuthorKind:        c.AuthorKind,
		AuthorRef:         c.AuthorRef,
		AuthorDisplayName: names[PrincipalRef(c.AuthorKind, c.AuthorRef)],
		Body:              c.Body,
		Mentions:          enrichHTMLMentions(c.Mentions, names),
		ComposedAt:        c.ComposedAt,
		PostedAt:          c.PostedAt,
	}
}

func toHTMLPendingDTO(it HTMLPendingItem) htmlPendingDTO {
	mentions := it.Mentions
	if mentions == nil {
		mentions = []HTMLMention{}
	}
	return htmlPendingDTO{
		ID:            it.ID,
		ArtifactID:    it.ArtifactID,
		StartedSeq:    it.StartedSeq,
		InitialAnchor: it.InitialAnchor,
		ViewedSeq:     it.ViewedSeq,
		Rev:           it.Rev,
		Anchor:        it.Anchor,
		ThreadID:      it.ThreadID,
		ReplyToID:     it.ReplyToID,
		Body:          it.Body,
		Mentions:      mentions,
		CreatedAt:     it.CreatedAt,
		UpdatedAt:     it.UpdatedAt,
		ExpiresAt:     it.UpdatedAt.Add(HTMLPendingTTL),
	}
}

func validUUIDString(s string) bool {
	if s == "" {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}

func validHTMLCommentBody(body string) bool {
	if !utf8.ValidString(body) || strings.ContainsRune(body, 0) {
		return false
	}
	if strings.TrimSpace(body) == "" {
		return false
	}
	return utf8.RuneCountInString(body) <= MaxHTMLCommentBodyRunes
}

func readBoundedJSONBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is required")
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "could not read request body")
		return nil, false
	}
	if int64(len(data)) > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size")
		return nil, false
	}
	return data, true
}

func hashHTMLPendingCreate(viewedSeq int, anchor *HTMLAnchor, threadID, replyToID, body string, mentions []HTMLMention) string {
	payload, _ := json.Marshal(struct {
		ViewedSeq int           `json:"v"`
		Anchor    *HTMLAnchor   `json:"a,omitempty"`
		ThreadID  string        `json:"t,omitempty"`
		ReplyToID string        `json:"r,omitempty"`
		Body      string        `json:"b"`
		Mentions  []HTMLMention `json:"m,omitempty"`
	}{viewedSeq, anchor, threadID, replyToID, body, mentions})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// validateHTMLMentions enforces SEC-4 mention span invariants on pending
// comment writes: valid UTF-8 scalar boundaries, non-overlapping half-open
// [start, end) ranges with a leading '@' prefix, valid typed (kind, ref), and
// at most MaxHTMLMentionRecipients (10) distinct principals. Any client-supplied
// DisplayName is stripped.
func validateHTMLMentions(body string, mentions []HTMLMention) ([]HTMLMention, error) {
	if len(mentions) == 0 {
		return []HTMLMention{}, nil
	}
	if !utf8.ValidString(body) {
		return nil, errors.New("body must be valid UTF-8")
	}
	runes := []rune(body)
	normalized := make([]HTMLMention, len(mentions))
	distinct := make(map[string]bool, len(mentions))
	for i, m := range mentions {
		tk := strings.TrimSpace(m.Kind)
		tr := strings.TrimSpace(m.Ref)
		if (tk != PrincipalKindUser && tk != PrincipalKindAgent) || !validSubjectID(tr) {
			return nil, errors.New(`each mention requires kind ("user" or "agent") and a valid ref`)
		}
		if m.Start < 0 || m.End <= m.Start || m.End > len(runes) {
			return nil, errors.New("mention offsets are out of range")
		}
		if m.End-m.Start < 2 || runes[m.Start] != '@' {
			return nil, errors.New("each mention span must start with '@' and span at least two characters")
		}
		normalized[i] = HTMLMention{
			Kind:  tk,
			Ref:   tr,
			Start: m.Start,
			End:   m.End,
		}
		distinct[PrincipalRef(tk, tr)] = true
	}
	if len(distinct) > MaxHTMLMentionRecipients {
		return nil, errors.New("at most 10 distinct mentioned recipients are allowed")
	}
	sort.Slice(normalized, func(i, j int) bool {
		if normalized[i].Start != normalized[j].Start {
			return normalized[i].Start < normalized[j].Start
		}
		return normalized[i].End < normalized[j].End
	})
	for i := 1; i < len(normalized); i++ {
		if normalized[i].Start < normalized[i-1].End {
			return nil, errors.New("mention spans must not overlap")
		}
	}
	return normalized, nil
}

func (s *Service) prepareHTMLSubmitMentions(
	w http.ResponseWriter,
	r *http.Request,
	b backend,
	a *Artifact,
	callerKind, callerRef string,
	specs []HTMLSubmitItemSpec,
) (func(context.Context, *Artifact, []Grant, []MentionPrincipalRef) error, bool) {
	ctx := r.Context()
	pending, err := b.store.ListHTMLPending(ctx, a.ID, callerKind, callerRef, nil, s.now())
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list pending for submit mention check failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not validate mentions")
		return nil, false
	}
	byID := make(map[string]HTMLPendingItem, len(pending))
	for _, it := range pending {
		byID[it.ID] = it
	}

	seen := make(map[string]bool)
	principals := make([]MentionPrincipalRef, 0)
	for _, spec := range specs {
		it, ok := byID[spec.ID]
		if !ok {
			continue
		}
		for _, m := range it.Mentions {
			if m.Kind == callerKind && m.Ref == callerRef {
				continue
			}
			key := PrincipalRef(m.Kind, m.Ref)
			if seen[key] {
				continue
			}
			seen[key] = true
			principals = append(principals, MentionPrincipalRef{Kind: m.Kind, Ref: m.Ref})
		}
	}
	if len(principals) == 0 {
		return nil, true
	}
	if len(principals) > MaxHTMLMentionRecipients {
		writeError(w, http.StatusBadRequest, "too_many_mentions", "at most 10 distinct mentioned recipients are allowed per submit")
		return nil, false
	}

	s.mu.RLock()
	checker := s.mentionsChecker
	s.mu.RUnlock()

	if checker != nil {
		checkResp := checker(ctx, MentionsCheckInput{
			Artifact:       a,
			CallerKind:     callerKind,
			CallerRef:      callerRef,
			CallerCanGrant: false,
			Principals:     principals,
		})
		if checkResp.Truncated || len(checkResp.Unresolved) > 0 {
			writeError(w, http.StatusBadRequest, "invalid_mentions", "one or more mentioned principals could not be resolved")
			return nil, false
		}
		byKey := make(map[string]MentionsCheckRecipient, len(checkResp.Recipients))
		for _, rec := range checkResp.Recipients {
			byKey[PrincipalRef(rec.Kind, rec.Ref)] = rec
		}
		for _, p := range principals {
			rec, ok := byKey[PrincipalRef(p.Kind, p.Ref)]
			if !ok || !rec.CanRead || rec.Status != "will_notify" {
				writeError(w, http.StatusBadRequest, "invalid_mentions", "all mentioned principals must have read access to this artifact")
				return nil, false
			}
			if rec.AccountStatus != "" && rec.AccountStatus != "active" {
				writeError(w, http.StatusBadRequest, "invalid_mentions", "mentioned recipients must be active")
				return nil, false
			}
		}
	}

	// Pre-resolve RecipientSubjects and evaluate ALL DB-backed policy and
	// credential checks BEFORE entering SubmitHTMLDiscussion's transaction.
	// Calling RecipientSubject.Permits / Authorize inside tx would acquire a
	// second connection from the Hub DB pool and self-deadlock single-connection
	// SQLite Hubs (MaxOpenConns=1).
	auth, hasAuth := s.host.(RecipientAuthority)
	if !hasAuth && checker == nil {
		writeError(w, http.StatusBadRequest, "invalid_mentions", "mention verification is unavailable")
		return nil, false
	}
	facts := make(map[string]precomputedRecipientRead, len(principals))
	if hasAuth {
		preGrants, gerr := b.store.ListGrants(ctx, a.ID)
		if gerr != nil {
			slog.WarnContext(ctx, "artifacts: list grants for submit mention precheck failed", "error", gerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not verify mentioned recipients")
			return nil, false
		}
		var grantScopes []string
		seenScope := make(map[string]bool)
		for _, g := range preGrants {
			if g.SubjectKind == SubjectScope && g.SubjectRef != "" && g.SubjectRef != a.ScopeRef && !seenScope[g.SubjectRef] {
				seenScope[g.SubjectRef] = true
				grantScopes = append(grantScopes, g.SubjectRef)
			}
		}

		for _, p := range principals {
			subj, rerr := auth.ResolveRecipient(ctx, p.Kind, p.Ref)
			if rerr != nil {
				slog.WarnContext(ctx, "artifacts: resolve mention recipient failed", "error", rerr)
				writeError(w, http.StatusInternalServerError, "internal", "could not verify mentioned recipients")
				return nil, false
			}
			if subj == nil {
				writeError(w, http.StatusBadRequest, "invalid_mentions", "one or more mentioned principals could not be resolved")
				return nil, false
			}
			permitsHome, perr := subj.Permits(ctx, a.ScopeRef, PermissionRead)
			if perr != nil {
				slog.WarnContext(ctx, "artifacts: recipient permits check failed", "error", perr)
				writeError(w, http.StatusInternalServerError, "internal", "could not verify mentioned recipients")
				return nil, false
			}
			authzHome, aerr := subj.Authorize(ctx, a.ScopeRef, PermissionRead)
			if aerr != nil {
				slog.WarnContext(ctx, "artifacts: recipient authorize check failed", "error", aerr)
				writeError(w, http.StatusInternalServerError, "internal", "could not verify mentioned recipients")
				return nil, false
			}
			scopeAuth := make(map[string]bool, len(grantScopes))
			for _, scRef := range grantScopes {
				okScope, serr := subj.Authorize(ctx, scRef, PermissionRead)
				if serr != nil {
					slog.WarnContext(ctx, "artifacts: recipient scope grant authorize check failed", "error", serr)
					writeError(w, http.StatusInternalServerError, "internal", "could not verify mentioned recipients")
					return nil, false
				}
				scopeAuth[scRef] = okScope
			}
			facts[PrincipalRef(p.Kind, p.Ref)] = precomputedRecipientRead{
				kind:            p.Kind,
				ref:             p.Ref,
				artifactID:      a.ID,
				scopeKind:       a.ScopeKind,
				scopeRef:        a.ScopeRef,
				permitsHomeRead: permitsHome,
				authzHomeRead:   authzHome,
				authzGrantScope: scopeAuth,
			}
		}
	}

	now := s.now()
	validateInTx := func(_ context.Context, txArt *Artifact, txGrants []Grant, txMentions []MentionPrincipalRef) error {
		if !hasAuth {
			return nil
		}
		for _, p := range txMentions {
			fact, ok := facts[PrincipalRef(p.Kind, p.Ref)]
			if !ok {
				return ErrHTMLInvalidMentions
			}
			if !canReadFromPrecomputed(fact, txArt, txGrants, now) {
				return ErrHTMLInvalidMentions
			}
		}
		return nil
	}
	return validateInTx, true
}

// htmlThreadCanClose reports whether the caller may toggle a thread's state
// via PATCH /threads/{id}. Open threads may be closed by any current
// commenter; closed threads may only be manually reopened by the root author
// or a publisher with write authority (ptone/scion#12164).
func htmlThreadCanClose(state string, canComment, canPublish, isRootAuthor bool) bool {
	if !canComment {
		return false
	}
	if state == HTMLThreadStateOpen {
		return true
	}
	return canPublish || isRootAuthor
}

// precomputedActorWrite freezes all DB-backed policy and credential checks
// for the authenticated caller before entering SetHTMLThreadState or
// SubmitHTMLDiscussion's database transaction. Binding the facts to
// (artifactID, scopeKind, scopeRef, kind, ref) lets the store re-evaluate
// live txArt and txGrants under lockLiveArtifact purely in memory with zero
// Host calls inside tx, preventing single-connection SQLite pool deadlocks.
type precomputedActorWrite struct {
	kind                  string
	ref                   string
	artifactID            string
	scopeKind             string
	scopeRef              string
	permitsHomeCreate     bool
	permitsHomeRead       bool
	authzHomeRead         bool
	authzGrantScopeCreate map[string]bool
	authzGrantScopeRead   map[string]bool
}

func (s *Service) prepareHTMLActorWriteValidator(
	w http.ResponseWriter, r *http.Request, b backend, a *Artifact,
	actorKind, actorRef string,
) (func(txArt *Artifact, txGrants []Grant, now time.Time) (canComment, canPublish bool), bool) {
	ctx := r.Context()
	if a == nil || a.ScopeKind != ScopeKindProject {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to modify this artifact discussion")
		return nil, false
	}
	preGrants, err := b.store.ListGrants(ctx, a.ID)
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return nil, false
	}
	permitsHomeCreate := s.host.Permits(ctx, a.ScopeRef, PermissionCreate)
	permitsHomeRead := s.host.Permits(ctx, a.ScopeRef, PermissionRead)
	authzHomeRead := s.host.Authorize(ctx, a.ScopeRef, PermissionRead)

	authzScopeCreate := make(map[string]bool)
	authzScopeRead := make(map[string]bool)
	for _, g := range preGrants {
		if g.SubjectKind != SubjectScope || g.SubjectRef == "" {
			continue
		}
		if _, seen := authzScopeCreate[g.SubjectRef]; !seen {
			authzScopeCreate[g.SubjectRef] = s.host.Authorize(ctx, g.SubjectRef, PermissionCreate)
		}
		if g.SubjectRef != a.ScopeRef {
			if _, seen := authzScopeRead[g.SubjectRef]; !seen {
				authzScopeRead[g.SubjectRef] = s.host.Authorize(ctx, g.SubjectRef, PermissionRead)
			}
		}
	}

	fact := precomputedActorWrite{
		kind:                  actorKind,
		ref:                   actorRef,
		artifactID:            a.ID,
		scopeKind:             a.ScopeKind,
		scopeRef:              a.ScopeRef,
		permitsHomeCreate:     permitsHomeCreate,
		permitsHomeRead:       permitsHomeRead,
		authzHomeRead:         authzHomeRead,
		authzGrantScopeCreate: authzScopeCreate,
		authzGrantScopeRead:   authzScopeRead,
	}
	return func(txArt *Artifact, txGrants []Grant, now time.Time) (bool, bool) {
		access := writeAccessFromPrecomputed(fact, txArt, txGrants, now)
		return access.allowsKind(VersionKindReview), access.canPublish()
	}, true
}

func writeAccessFromPrecomputed(fact precomputedActorWrite, txArt *Artifact, txGrants []Grant, now time.Time) writeAccess {
	if txArt == nil {
		return accessNone
	}
	if txArt.ID != fact.artifactID || txArt.ScopeKind != ScopeKindProject || txArt.ScopeKind != fact.scopeKind || txArt.ScopeRef != fact.scopeRef {
		return accessNone
	}
	if txArt.ExpiresAt != nil && !now.Before(*txArt.ExpiresAt) {
		return accessNone
	}
	if !fact.permitsHomeCreate {
		return accessNone
	}
	if fact.kind == txArt.OwnerKind && fact.ref == txArt.OwnerRef {
		return accessOwner
	}
	if grantAllowsPrecomputed(fact, txArt, txGrants, now, grantsForWrite, fact.authzGrantScopeCreate, false) {
		return accessWriteGrant
	}
	if grantAllowsPrecomputed(fact, txArt, txGrants, now, grantsForReview, fact.authzGrantScopeCreate, false) &&
		canReadActorFromPrecomputed(fact, txArt, txGrants, now) {
		return accessReviewGrant
	}
	return accessNone
}

func canReadActorFromPrecomputed(fact precomputedActorWrite, txArt *Artifact, txGrants []Grant, now time.Time) bool {
	if !fact.permitsHomeRead {
		return false
	}
	if fact.kind == txArt.OwnerKind && fact.ref == txArt.OwnerRef {
		return true
	}
	if txArt.CurrentSeq == 0 {
		return false
	}
	if fact.authzHomeRead {
		return true
	}
	return grantAllowsPrecomputed(fact, txArt, txGrants, now, grantsForRead, fact.authzGrantScopeRead, true)
}

func grantAllowsPrecomputed(
	fact precomputedActorWrite, txArt *Artifact, txGrants []Grant, now time.Time,
	perms []string, scopeAuth map[string]bool, excludeHome bool,
) bool {
	principalKey := PrincipalRef(fact.kind, fact.ref)
	for _, g := range txGrants {
		if g.ExpiresAt != nil && !now.Before(*g.ExpiresAt) {
			continue
		}
		if !slices.Contains(perms, g.Permission) {
			continue
		}
		switch g.SubjectKind {
		case SubjectPrincipal:
			if g.SubjectRef != principalKey {
				continue
			}
			if isRoleGated(g) && !fact.authzHomeRead {
				continue
			}
			return true
		case SubjectScope:
			if g.SubjectRef == "" || (excludeHome && g.SubjectRef == txArt.ScopeRef) {
				continue
			}
			if scopeAuth[g.SubjectRef] {
				return true
			}
		}
	}
	return false
}

// precomputedRecipientRead freezes all DB-backed policy and credential checks
// for one typed recipient before SubmitHTMLDiscussion opens its database
// transaction. Binding the facts to (artifactID, scopeKind, scopeRef) lets
// validateInTx re-evaluate live txArt and txGrants under lockLiveArtifact
// purely in memory, preventing single-connection SQLite pool self-deadlocks.
type precomputedRecipientRead struct {
	kind            string
	ref             string
	artifactID      string
	scopeKind       string
	scopeRef        string
	permitsHomeRead bool
	authzHomeRead   bool
	authzGrantScope map[string]bool
}

func canReadFromPrecomputed(fact precomputedRecipientRead, txArt *Artifact, txGrants []Grant, now time.Time) bool {
	if txArt == nil {
		return false
	}
	if txArt.ID != fact.artifactID || txArt.ScopeKind != fact.scopeKind || txArt.ScopeRef != fact.scopeRef {
		return false
	}
	if txArt.ExpiresAt != nil && !now.Before(*txArt.ExpiresAt) {
		return false
	}
	if IsAttachmentScope(txArt.ScopeKind) {
		return false
	}
	// 1. Credential.
	if !fact.permitsHomeRead {
		return false
	}
	// 2. Owner or home-scope policy.
	if fact.kind == txArt.OwnerKind && fact.ref == txArt.OwnerRef {
		return true
	}
	if txArt.CurrentSeq == 0 {
		return false
	}
	if fact.authzHomeRead {
		return true
	}
	// 3. Live artifact grants loaded inside the submit transaction under
	// lockLiveArtifact (catches revoked or expired grants fail-closed).
	principalKey := PrincipalRef(fact.kind, fact.ref)
	for _, g := range txGrants {
		if g.ExpiresAt != nil && !now.Before(*g.ExpiresAt) {
			continue
		}
		if !slices.Contains(grantsForRead, g.Permission) {
			continue
		}
		switch g.SubjectKind {
		case SubjectPrincipal:
			if g.SubjectRef != principalKey {
				continue
			}
			if isRoleGated(g) && !fact.authzHomeRead {
				continue
			}
			return true
		case SubjectScope:
			if g.SubjectRef == "" || g.SubjectRef == txArt.ScopeRef {
				continue
			}
			if fact.authzGrantScope[g.SubjectRef] {
				return true
			}
		}
	}
	return false
}

func hashHTMLSubmit(req submitHTMLDiscussionRequest) string {
	payload, _ := json.Marshal(struct {
		ViewedSeq          int                  `json:"v"`
		ExpectedCurrentSeq int                  `json:"c"`
		Items              []HTMLSubmitItemSpec `json:"i"`
	}{req.ViewedSeq, req.ExpectedCurrentSeq, req.Items})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func encodeHTMLThreadCursor(c HTMLThreadCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeHTMLThreadCursor(raw string) (*HTMLThreadCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	var c HTMLThreadCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.ID == "" || c.LastActivityAt.IsZero() {
		return nil, errors.New("incomplete cursor")
	}
	return &c, nil
}

func writeHTMLDiscussionStoreErr(w http.ResponseWriter, r *http.Request, err error) {
	var submitConflictErr *HTMLSubmitConflictError
	var staleErr *HTMLStalePublicationError
	var conflictErr *HTMLPendingConflictError
	var threadConflictErr *HTMLThreadConflictError
	switch {
	case errors.As(err, &submitConflictErr):
		payload := map[string]any{
			"error":     submitConflictErr.Code,
			"message":   submitConflictErr.Message,
			"conflicts": submitConflictErr.Conflicts,
		}
		if submitConflictErr.CurrentSeq > 0 {
			payload["currentSeq"] = submitConflictErr.CurrentSeq
		}
		if submitConflictErr.ItemID != "" {
			payload["itemId"] = submitConflictErr.ItemID
			payload["storedRev"] = submitConflictErr.StoredRev
		}
		writeJSON(w, http.StatusConflict, payload)
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
	case errors.Is(err, ErrHTMLForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to perform this discussion action")
	case errors.Is(err, ErrHTMLOperationConflict):
		writeError(w, http.StatusConflict, "operation_conflict", "operationId was already used with a different request")
	case errors.As(err, &staleErr):
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":      "stale_publication",
			"message":    "a newer publication exists; refresh before submitting",
			"currentSeq": staleErr.CurrentSeq,
		})
	case errors.As(err, &conflictErr):
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":     "pending_conflict",
			"message":   "pending comment changed concurrently; refresh and retry",
			"itemId":    conflictErr.ItemID,
			"storedRev": conflictErr.StoredRev,
		})
	case errors.As(err, &threadConflictErr):
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":     "thread_conflict",
			"message":   "thread revision changed concurrently; refresh and retry",
			"threadId":  threadConflictErr.ThreadID,
			"storedRev": threadConflictErr.StoredRev,
		})
	case errors.Is(err, ErrHTMLTagConflict):
		writeError(w, http.StatusConflict, "tag_conflict", "thread is already associated with a different tag or version")
	case errors.Is(err, ErrHTMLTagIneligible):
		writeError(w, http.StatusConflict, "tag_ineligible", "only untagged element threads can be associated with a durable tag")
	case errors.Is(err, ErrHTMLPendingExpired):
		writeError(w, http.StatusConflict, "pending_expired", "pending comment expired after 30 days of inactivity")
	case errors.Is(err, ErrHTMLThreadClosed):
		writeError(w, http.StatusConflict, "thread_closed", "cannot modify a closed thread")
	case errors.Is(err, ErrHTMLInvalidReplyTo):
		writeError(w, http.StatusBadRequest, "invalid_reply_to", "replyToId does not belong to the target thread")
	case errors.Is(err, ErrHTMLTooManyPending):
		writeError(w, http.StatusConflict, "too_many_pending", "maximum pending HTML comments per principal reached")
	case errors.Is(err, ErrHTMLTooManyPresenceTabs):
		writeError(w, http.StatusConflict, "too_many_presence_tabs", "maximum live presence tabs per principal reached")
	case errors.Is(err, ErrHTMLInvalidMentions):
		writeError(w, http.StatusBadRequest, "invalid_mentions", "one or more mentioned principals are unresolved or lack read access")
	default:
		slog.ErrorContext(r.Context(), "artifacts: html discussion store error", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "HTML discussion operation failed")
	}
}
