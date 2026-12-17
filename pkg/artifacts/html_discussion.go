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
			writeError(w, http.StatusBadRequest, "unsupported_feature", "thread state changes are not supported in Phase 1")
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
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

	case len(tail) >= 1 && tail[0] == "presence":
		writeError(w, http.StatusBadRequest, "unsupported_feature", "presence is not supported in Phase 1")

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
	ID            string        `json:"id"`
	ArtifactID    string        `json:"artifactId"`
	StartedSeq    int           `json:"startedSeq"`
	InitialAnchor HTMLAnchor    `json:"initialAnchor"`
	ViewedSeq     int           `json:"viewedSeq"`
	Rev           int           `json:"rev"`
	Anchor        *HTMLAnchor   `json:"anchor,omitempty"`
	ThreadID      string        `json:"threadId,omitempty"`
	ReplyToID     string        `json:"replyToId,omitempty"`
	Body          string        `json:"body"`
	Mentions      []HTMLMention `json:"mentions"`
	CreatedAt     time.Time     `json:"createdAt"`
	UpdatedAt     time.Time     `json:"updatedAt"`
	ExpiresAt     time.Time     `json:"expiresAt"`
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

	names := s.resolveHTMLAuthorNames(ctx, matched)
	dtos := make([]htmlThreadSummaryDTO, 0, len(matched))
	for _, ts := range matched {
		att, detachReason := htmlThreadAttachment(ts.Thread, v.Seq, idx)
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
			CanClose:   false, // Phase 3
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
			Mentions:          it.Comment.Mentions,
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
	items, err := b.store.ListHTMLPending(ctx, a.ID, kind, ref, seqFilter)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list html pending failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not list pending comments")
		return
	}
	dtos := make([]htmlPendingDTO, 0, len(items))
	for _, it := range items {
		dtos = append(dtos, toHTMLPendingDTO(it))
	}
	writeJSON(w, http.StatusOK, htmlPendingListResponse{
		ArtifactID: a.ID,
		CurrentSeq: a.CurrentSeq,
		Items:      dtos,
	})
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
	if len(req.Mentions) > 0 {
		writeError(w, http.StatusBadRequest, "unsupported_feature", "structured mentions are not yet supported")
		return
	}
	if !validHTMLCommentBody(req.Body) {
		writeError(w, http.StatusBadRequest, "invalid_body", "body must be valid UTF-8 without NULs, nonempty, and at most 4000 characters")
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
		clean, errCode, errMsg := validateHTMLAnchor(*req.Anchor, files, idx)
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

	digest := hashHTMLPendingCreate(v.Seq, itemAnchor, req.ThreadID, req.ReplyToID, req.Body)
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
		Mentions:      []HTMLMention{},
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
	if len(req.Mentions) > 0 {
		writeError(w, http.StatusBadRequest, "unsupported_feature", "structured mentions are not yet supported")
		return
	}
	if !validHTMLCommentBody(req.Body) {
		writeError(w, http.StatusBadRequest, "invalid_body", "body must be valid UTF-8 without NULs, nonempty, and at most 4000 characters")
		return
	}

	updated, err := b.store.UpdateHTMLPending(ctx, a.ID, itemID, kind, ref, req.ExpectedRev, req.Body, []HTMLMention{}, s.now())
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
	if len(req.Items) == 0 || len(req.Items) > 50 {
		writeError(w, http.StatusBadRequest, "invalid_items", "items must contain between 1 and 50 entries")
		return
	}
	for _, it := range req.Items {
		if !canonicalID(it.ID) || it.ExpectedRev <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_items", "every item must have a valid id and positive expectedRev")
			return
		}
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
	if len(req.Items) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_items", "items must be nonempty")
		return
	}
	if len(req.Items) > 1 {
		writeError(w, http.StatusBadRequest, "unsupported_feature", "multi-item submission is not yet supported in Phase 1")
		return
	}
	for _, it := range req.Items {
		if !canonicalID(it.ID) || it.ExpectedRev <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_items", "every item must have a valid id and positive expectedRev")
			return
		}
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
	res, err := b.store.SubmitHTMLDiscussion(ctx, HTMLSubmitInput{
		ArtifactID:         a.ID,
		ActorKind:          kind,
		ActorRef:           ref,
		OperationID:        req.OperationID,
		RequestDigest:      digest,
		ViewedSeq:          req.ViewedSeq,
		ExpectedCurrentSeq: req.ExpectedCurrentSeq,
		Items:              req.Items,
		Now:                s.now(),
	})
	if err != nil {
		writeHTMLDiscussionStoreErr(w, r, err)
		return
	}

	if !res.Replayed {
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

func validateHTMLAnchor(a HTMLAnchor, files []File, idx *ValidatedHTMLIndex) (HTMLAnchor, string, string) {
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
	cleanExcerpt := plaintext.Clean(a.Excerpt, maxHTMLAnchorExcerptRunes)
	cleanLabel := plaintext.Clean(a.Label, MaxHTMLReviewLabelRunes)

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
	for _, c := range comments {
		k := PrincipalRef(c.AuthorKind, c.AuthorRef)
		if seen[k] {
			continue
		}
		seen[k] = true
		refs = append(refs, k)
	}
	names := namer.PrincipalDisplayNames(ctx, refs)
	if names == nil {
		return map[string]string{}
	}
	return names
}

func toHTMLCommentDTO(c HTMLComment, names map[string]string) htmlCommentDTO {
	mentions := c.Mentions
	if mentions == nil {
		mentions = []HTMLMention{}
	}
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
		Mentions:          mentions,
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

func hashHTMLPendingCreate(viewedSeq int, anchor *HTMLAnchor, threadID, replyToID, body string) string {
	payload, _ := json.Marshal(struct {
		ViewedSeq int         `json:"v"`
		Anchor    *HTMLAnchor `json:"a,omitempty"`
		ThreadID  string      `json:"t,omitempty"`
		ReplyToID string      `json:"r,omitempty"`
		Body      string      `json:"b"`
	}{viewedSeq, anchor, threadID, replyToID, body})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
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
	var staleErr *HTMLStalePublicationError
	var conflictErr *HTMLPendingConflictError
	var threadConflictErr *HTMLThreadConflictError
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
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
	case errors.Is(err, ErrHTMLThreadClosed):
		writeError(w, http.StatusConflict, "thread_closed", "cannot modify a closed thread")
	case errors.Is(err, ErrHTMLInvalidReplyTo):
		writeError(w, http.StatusBadRequest, "invalid_reply_to", "replyToId does not belong to the target thread")
	case errors.Is(err, ErrHTMLTooManyPending):
		writeError(w, http.StatusConflict, "too_many_pending", "maximum pending HTML comments per principal reached")
	default:
		slog.ErrorContext(r.Context(), "artifacts: html discussion store error", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "HTML discussion operation failed")
	}
}
