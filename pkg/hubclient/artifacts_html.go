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

package hubclient

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

// HTMLAllowedActions describes what HTML discussion actions the caller may perform.
type HTMLAllowedActions struct {
	CanComment bool `json:"canComment"`
	CanSubmit  bool `json:"canSubmit"`
	CanClose   bool `json:"canClose"`
}

// HTMLCommentDTO is one posted comment in an HTML discussion.
type HTMLCommentDTO struct {
	ID                string                  `json:"id"`
	ThreadID          string                  `json:"threadId"`
	Ordinal           int                     `json:"ordinal"`
	ReplyToID         string                  `json:"replyToId,omitempty"`
	StartedSeq        int                     `json:"startedSeq"`
	ViewedSeq         int                     `json:"viewedSeq"`
	AuthorKind        string                  `json:"authorKind"`
	AuthorRef         string                  `json:"authorRef"`
	AuthorDisplayName string                  `json:"authorDisplayName,omitempty"`
	Body              string                  `json:"body"`
	Mentions          []artifacts.HTMLMention `json:"mentions"`
	ComposedAt        time.Time               `json:"composedAt"`
	PostedAt          time.Time               `json:"postedAt"`
}

// HTMLThreadSummaryDTO is one thread summary in GET /html-discussion.
type HTMLThreadSummaryDTO struct {
	ID               string               `json:"id"`
	OriginalSeq      int                  `json:"originalSeq"`
	Anchor           artifacts.HTMLAnchor `json:"anchor"`
	FollowingTag     string               `json:"followingTag,omitempty"`
	FollowingFromSeq *int                 `json:"followingFromSeq,omitempty"`
	State            string               `json:"state"`
	Attachment       string               `json:"attachment"`
	DetachReason     string               `json:"detachReason,omitempty"`
	Rev              int                  `json:"rev"`
	LastActivityAt   time.Time            `json:"lastActivityAt"`
	ReplyCount       int                  `json:"replyCount"`
	Root             HTMLCommentDTO       `json:"root"`
}

// HTMLDiscussionResponse is the response of GET /api/v1/artifacts/{id}/html-discussion.
type HTMLDiscussionResponse struct {
	ArtifactID     string                       `json:"artifactId"`
	Revision       int64                        `json:"revision"`
	CurrentSeq     int                          `json:"currentSeq"`
	ViewedSeq      int                          `json:"viewedSeq"`
	AllowedActions HTMLAllowedActions           `json:"allowedActions"`
	Targets        []artifacts.HTMLReviewTarget `json:"targets"`
	Threads        []HTMLThreadSummaryDTO       `json:"threads"`
	NextCursor     string                       `json:"nextCursor,omitempty"`
}

// HTMLThreadDetailResponse is the response of GET /api/v1/artifacts/{id}/html-discussion/threads/{tid}.
type HTMLThreadDetailResponse struct {
	ArtifactID       string               `json:"artifactId"`
	Revision         int64                `json:"revision"`
	CurrentSeq       int                  `json:"currentSeq"`
	ViewedSeq        int                  `json:"viewedSeq"`
	ID               string               `json:"id"`
	OriginalSeq      int                  `json:"originalSeq"`
	Anchor           artifacts.HTMLAnchor `json:"anchor"`
	FollowingTag     string               `json:"followingTag,omitempty"`
	FollowingFromSeq *int                 `json:"followingFromSeq,omitempty"`
	LinkedByKind     string               `json:"linkedByKind,omitempty"`
	LinkedByRef      string               `json:"linkedByRef,omitempty"`
	State            string               `json:"state"`
	Attachment       string               `json:"attachment"`
	DetachReason     string               `json:"detachReason,omitempty"`
	Rev              int                  `json:"rev"`
	LastActivityAt   time.Time            `json:"lastActivityAt"`
	Comments         []HTMLCommentDTO     `json:"comments"`
	HasMore          bool                 `json:"hasMore"`
}

// HTMLCommentLookupDTO is one entry in GET /api/v1/artifacts/{id}/html-discussion/comments.
type HTMLCommentLookupDTO struct {
	CommentID         string                  `json:"commentId"`
	ThreadID          string                  `json:"threadId"`
	OriginalSeq       int                     `json:"originalSeq"`
	StartedSeq        int                     `json:"startedSeq"`
	ViewedSeq         int                     `json:"viewedSeq"`
	Ordinal           int                     `json:"ordinal"`
	State             string                  `json:"state"`
	File              string                  `json:"file"`
	Tag               string                  `json:"tag,omitempty"`
	Anchor            artifacts.HTMLAnchor    `json:"anchor"`
	AuthorKind        string                  `json:"authorKind"`
	AuthorRef         string                  `json:"authorRef"`
	AuthorDisplayName string                  `json:"authorDisplayName,omitempty"`
	ReplyToID         string                  `json:"replyToId,omitempty"`
	Body              string                  `json:"body"`
	Mentions          []artifacts.HTMLMention `json:"mentions"`
	ComposedAt        time.Time               `json:"composedAt"`
	PostedAt          time.Time               `json:"postedAt"`
}

// HTMLCommentsLookupResponse is the response of GET /api/v1/artifacts/{id}/html-discussion/comments.
type HTMLCommentsLookupResponse struct {
	ArtifactID string                 `json:"artifactId"`
	ViewedSeq  int                    `json:"viewedSeq"`
	Comments   []HTMLCommentLookupDTO `json:"comments"`
}

// HTMLDiscussionListOptions filters GET /api/v1/artifacts/{id}/html-discussion.
type HTMLDiscussionListOptions struct {
	State    string // "open", "closed", or "all"
	Location string // "all", "attached", or "detached"
	Mine     bool
}

// CreateHTMLPendingRequest is the body of POST /api/v1/artifacts/{id}/html-discussion/pending.
type CreateHTMLPendingRequest struct {
	OperationID string                  `json:"operationId"`
	ViewedSeq   int                     `json:"viewedSeq"`
	Anchor      *artifacts.HTMLAnchor   `json:"anchor,omitempty"`
	ThreadID    string                  `json:"threadId,omitempty"`
	ReplyToID   string                  `json:"replyToId,omitempty"`
	Body        string                  `json:"body"`
	Mentions    []artifacts.HTMLMention `json:"mentions,omitempty"`
}

// HTMLPendingItem is the response of POST/PUT /api/v1/artifacts/{id}/html-discussion/pending.
type HTMLPendingItem struct {
	ID            string                  `json:"id"`
	ArtifactID    string                  `json:"artifactId"`
	StartedSeq    int                     `json:"startedSeq"`
	InitialAnchor artifacts.HTMLAnchor    `json:"initialAnchor"`
	ViewedSeq     int                     `json:"viewedSeq"`
	Rev           int                     `json:"rev"`
	Anchor        *artifacts.HTMLAnchor   `json:"anchor,omitempty"`
	ThreadID      string                  `json:"threadId,omitempty"`
	ReplyToID     string                  `json:"replyToId,omitempty"`
	Body          string                  `json:"body"`
	Mentions      []artifacts.HTMLMention `json:"mentions"`
	CreatedAt     time.Time               `json:"createdAt"`
	UpdatedAt     time.Time               `json:"updatedAt"`
	ExpiresAt     time.Time               `json:"expiresAt"`
}

// SubmitHTMLDiscussionRequest is the body of POST /api/v1/artifacts/{id}/html-discussion/submit.
type SubmitHTMLDiscussionRequest struct {
	OperationID        string                         `json:"operationId"`
	ViewedSeq          int                            `json:"viewedSeq"`
	ExpectedCurrentSeq int                            `json:"expectedCurrentSeq"`
	Items              []artifacts.HTMLSubmitItemSpec `json:"items"`
}

// SubmitHTMLDiscussionResponse is the response of POST /api/v1/artifacts/{id}/html-discussion/submit.
type SubmitHTMLDiscussionResponse struct {
	CommentIDs []string `json:"commentIds"`
	ThreadIDs  []string `json:"threadIds"`
	Revision   int64    `json:"revision"`
	ViewedSeq  int      `json:"viewedSeq"`
	Delivery   string   `json:"delivery"`
	Replayed   bool     `json:"replayed,omitempty"`
}

// AssociateHTMLThreadTagRequest is the body of PUT /api/v1/artifacts/{id}/html-discussion/threads/{tid}/tag.
type AssociateHTMLThreadTagRequest struct {
	TargetSeq   int    `json:"targetSeq"`
	File        string `json:"file"`
	Tag         string `json:"tag"`
	ExpectedRev int    `json:"expectedRev"`
}

// AssociateHTMLThreadTagResponse is the response of PUT /api/v1/artifacts/{id}/html-discussion/threads/{tid}/tag.
type AssociateHTMLThreadTagResponse struct {
	ArtifactID       string               `json:"artifactId"`
	Revision         int64                `json:"revision"`
	CurrentSeq       int                  `json:"currentSeq"`
	ViewedSeq        int                  `json:"viewedSeq"`
	ID               string               `json:"id"`
	OriginalSeq      int                  `json:"originalSeq"`
	Anchor           artifacts.HTMLAnchor `json:"anchor"`
	FollowingTag     string               `json:"followingTag"`
	FollowingFromSeq int                  `json:"followingFromSeq"`
	LinkedByKind     string               `json:"linkedByKind,omitempty"`
	LinkedByRef      string               `json:"linkedByRef,omitempty"`
	State            string               `json:"state"`
	Attachment       string               `json:"attachment"`
	Rev              int                  `json:"rev"`
	LastActivityAt   time.Time            `json:"lastActivityAt"`
}

// GetHTMLDiscussion implements ArtifactService.
func (s *artifactService) GetHTMLDiscussion(ctx context.Context, id string, seq int) (*HTMLDiscussionResponse, error) {
	return s.GetHTMLDiscussionFiltered(ctx, id, seq, HTMLDiscussionListOptions{})
}

// GetHTMLDiscussionFiltered implements ArtifactService.
func (s *artifactService) GetHTMLDiscussionFiltered(ctx context.Context, id string, seq int, opts HTMLDiscussionListOptions) (*HTMLDiscussionResponse, error) {
	q := url.Values{}
	if seq > 0 {
		q.Set("version", strconv.Itoa(seq))
	}
	if opts.State != "" {
		q.Set("state", opts.State)
	}
	if opts.Location != "" {
		q.Set("location", opts.Location)
	}
	if opts.Mine {
		q.Set("mine", "1")
	}
	resp, err := s.c.transport.GetWithQuery(ctx, artifactPath(id)+"/html-discussion", q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HTMLDiscussionResponse](resp)
}

// CheckArtifactMentions implements ArtifactService: calls POST
// /api/v1/artifacts/{id}/mentions/check with typed principals.
func (s *artifactService) CheckArtifactMentions(ctx context.Context, id string, principals []artifacts.MentionPrincipalRef) (*artifacts.MentionsCheckResponse, error) {
	req := artifacts.MentionsCheckRequest{Principals: principals}
	resp, err := s.c.transport.Post(ctx, artifactPath(id)+"/mentions/check", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[artifacts.MentionsCheckResponse](resp)
}

// GetHTMLThread implements ArtifactService.
func (s *artifactService) GetHTMLThread(ctx context.Context, id, threadID string, seq int) (*HTMLThreadDetailResponse, error) {
	q := url.Values{}
	if seq > 0 {
		q.Set("version", strconv.Itoa(seq))
	}
	resp, err := s.c.transport.GetWithQuery(ctx, artifactPath(id)+"/html-discussion/threads/"+url.PathEscape(threadID), q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HTMLThreadDetailResponse](resp)
}

// GetHTMLCommentsByIDs implements ArtifactService.
func (s *artifactService) GetHTMLCommentsByIDs(ctx context.Context, id string, seq int, commentIDs []string) (*HTMLCommentsLookupResponse, error) {
	if len(commentIDs) == 0 {
		return nil, fmt.Errorf("at least one comment ID is required")
	}
	q := url.Values{}
	q.Set("ids", strings.Join(commentIDs, ","))
	if seq > 0 {
		q.Set("version", strconv.Itoa(seq))
	}
	resp, err := s.c.transport.GetWithQuery(ctx, artifactPath(id)+"/html-discussion/comments", q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HTMLCommentsLookupResponse](resp)
}

// CreateHTMLPending implements ArtifactService.
func (s *artifactService) CreateHTMLPending(ctx context.Context, id string, req *CreateHTMLPendingRequest) (*HTMLPendingItem, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/html-discussion/pending", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HTMLPendingItem](resp)
}

// SubmitHTMLDiscussion implements ArtifactService.
func (s *artifactService) SubmitHTMLDiscussion(ctx context.Context, id string, req *SubmitHTMLDiscussionRequest) (*SubmitHTMLDiscussionResponse, error) {
	resp, err := s.c.postNoRetry(ctx, artifactPath(id)+"/html-discussion/submit", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[SubmitHTMLDiscussionResponse](resp)
}

// AssociateHTMLThreadTag implements ArtifactService.
func (s *artifactService) AssociateHTMLThreadTag(ctx context.Context, id, threadID string, req *AssociateHTMLThreadTagRequest) (*AssociateHTMLThreadTagResponse, error) {
	resp, err := s.c.transport.Put(ctx, artifactPath(id)+"/html-discussion/threads/"+url.PathEscape(threadID)+"/tag", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[AssociateHTMLThreadTagResponse](resp)
}
