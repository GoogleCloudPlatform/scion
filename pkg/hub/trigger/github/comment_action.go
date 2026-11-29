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

package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

const (
	// ActionKindComment is the canonical action kind for GitHub comment posts.
	ActionKindComment = "github.comment"

	// MaxCommentBodyBytes is GitHub's maximum comment body length in UTF-8 bytes.
	MaxCommentBodyBytes = 65536

	// CommentTargetEvent is the only supported target selector for github.comment.
	CommentTargetEvent = "event"

	// ReviewCommentEventPrefix identifies PR review comment events eligible for
	// replyInThread.
	ReviewCommentEventPrefix = "github.pull_request_review_comment."
)

// ErrInvalidCommentPayload is returned when a github.comment payload fails
// structural or content validation.
var ErrInvalidCommentPayload = errors.New("invalid github.comment payload")

// CommentActionPayload is the JSON payload for a github.comment action.
type CommentActionPayload struct {
	Body          string   `json:"body"`
	Target        string   `json:"target,omitempty"`
	ReplyInThread bool     `json:"replyInThread,omitempty"`
	UntrustedVars []string `json:"untrustedVars,omitempty"`
}

// CommentPostOptions configures a marker-idempotent GitHub comment post.
type CommentPostOptions struct {
	Owner           string
	Repo            string
	IssueNumber     int
	ReviewCommentID int64
	Body            string
	FireID          string
	Attempts        int
	Since           time.Time
}

// PostedComment summarizes a created or deduplicated GitHub comment.
type PostedComment struct {
	ID           int64
	HTMLURL      string
	Deduplicated bool
}

// CommentPoster posts marker-idempotent GitHub comments using a minted
// installation token. pkg/hub adapts githubapp.Client to satisfy this.
type CommentPoster interface {
	PostCommentIdempotent(ctx context.Context, installationToken string, opts CommentPostOptions) (PostedComment, error)
}

// CommentTarget identifies the repository, issue/PR number, and optional review
// comment thread targeted by a GitHub comment post.
type CommentTarget struct {
	Owner           string
	Repo            string
	RepoFullName    string
	Number          int
	ReviewCommentID int64
}

// CommentAction implements source.ProviderAction for github.comment.
//
// Per app-shaped-source-seams.md §2.1, Fire must only be invoked by the
// trigger dispatcher inside a leased fire row, with one named exception: the
// dispatcher's AfterRecord hook for the dispatch_agent ack comment only, after
// FinishTriggerFire. req.Payload carries the already-rendered comment body.
type CommentAction struct {
	Poster CommentPoster

	// ClassifyMintError maps provider-specific mint errors (for example write
	// grant or project permission refusals) into a terminal ActionFireResult.
	// When nil or returning handled=false, CommentAction fails closed with
	// status "failed" and error "github comment failed".
	ClassifyMintError func(ctx context.Context, req source.ActionFireRequest, err error) (source.ActionFireResult, bool)

	// ClassifyPostError maps provider-specific post errors (such as 403/422
	// refusal or 429 rate limit) into a terminal ActionFireResult and performs
	// any side effects such as updating project App status.
	ClassifyPostError func(ctx context.Context, req source.ActionFireRequest, target CommentTarget, err error) (source.ActionFireResult, bool)
}

// Kind returns "github.comment".
func (a *CommentAction) Kind() string {
	return ActionKindComment
}

// ValidateCommentBodyUTF8NoNUL verifies that body is valid UTF-8 without NUL bytes.
func ValidateCommentBodyUTF8NoNUL(body string) error {
	if !utf8.ValidString(body) {
		return errors.New("rendered comment body is not valid UTF-8")
	}
	if strings.IndexByte(body, 0) >= 0 {
		return errors.New("rendered comment body must not contain NUL bytes")
	}
	return nil
}

// ParseCommentPayload parses and validates the structural bounds of a
// github.comment JSON payload (excluding template-slot syntax, which the hub
// adapter validates).
func ParseCommentPayload(raw string) (CommentActionPayload, error) {
	var p CommentActionPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return CommentActionPayload{}, fmt.Errorf("%w: %v", ErrInvalidCommentPayload, err)
	}
	if p.Body == "" {
		return CommentActionPayload{}, fmt.Errorf("%w: body is required", ErrInvalidCommentPayload)
	}
	if len(p.Body) > MaxCommentBodyBytes {
		return CommentActionPayload{}, fmt.Errorf("%w: body exceeds %d-byte limit", ErrInvalidCommentPayload, MaxCommentBodyBytes)
	}
	if err := ValidateCommentBodyUTF8NoNUL(p.Body); err != nil {
		return CommentActionPayload{}, fmt.Errorf("%w: %v", ErrInvalidCommentPayload, err)
	}
	target := strings.TrimSpace(p.Target)
	if target == "" {
		target = CommentTargetEvent
	}
	if target != CommentTargetEvent {
		return CommentActionPayload{}, fmt.Errorf("%w: target must be %q", ErrInvalidCommentPayload, CommentTargetEvent)
	}
	p.Target = target
	return p, nil
}

// Validate checks payload structure and bounds and returns the normalized JSON.
func (a *CommentAction) Validate(_ context.Context, req source.ActionValidateRequest) (string, error) {
	p, err := ParseCommentPayload(req.Payload)
	if err != nil {
		return "", err
	}
	normalized, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("encode github.comment payload: %w", err)
	}
	return string(normalized), nil
}

// ExtractCommentTarget extracts the repository, issue/PR number, and optional
// review comment ID from normalized event attributes.
func ExtractCommentTarget(eventType string, attrs map[string]string, replyInThread bool) (CommentTarget, error) {
	if attrs == nil {
		return CommentTarget{}, errors.New("event has no attributes")
	}
	repoFullName := strings.TrimSpace(attrs["repo"])
	owner := strings.TrimSpace(attrs["repo_owner"])
	repo := strings.TrimSpace(attrs["repo_name"])
	if (owner == "" || repo == "") && repoFullName != "" {
		if parts := strings.SplitN(repoFullName, "/", 2); len(parts) == 2 {
			owner = strings.TrimSpace(parts[0])
			repo = strings.TrimSpace(parts[1])
		}
	}
	if owner == "" || repo == "" {
		return CommentTarget{}, errors.New("event missing repository owner/name")
	}
	if repoFullName == "" {
		repoFullName = owner + "/" + repo
	}
	numberStr := strings.TrimSpace(attrs["number"])
	number, err := strconv.Atoi(numberStr)
	if err != nil || number <= 0 {
		return CommentTarget{}, errors.New("event missing valid issue/PR number")
	}

	var reviewCommentID int64
	if replyInThread {
		if !strings.HasPrefix(eventType, ReviewCommentEventPrefix) {
			return CommentTarget{}, errors.New("replyInThread is only valid for pull_request_review_comment events")
		}
		cidStr := strings.TrimSpace(attrs["comment_id"])
		cid, cidErr := strconv.ParseInt(cidStr, 10, 64)
		if cidErr != nil || cid <= 0 {
			return CommentTarget{}, errors.New("review comment event missing valid comment_id")
		}
		reviewCommentID = cid
	}
	return CommentTarget{
		Owner:           owner,
		Repo:            repo,
		RepoFullName:    repoFullName,
		Number:          number,
		ReviewCommentID: reviewCommentID,
	}, nil
}

// Fire extracts the comment target from req.Event, mints a short-lived
// installation token with {issues: write, metadata: read} through req.Minter
// for req.Target, and posts req.Payload's rendered body with marker idempotency.
// Neither the comment body nor the minted token is ever logged.
func (a *CommentAction) Fire(ctx context.Context, req source.ActionFireRequest) (source.ActionFireResult, error) {
	if a == nil || a.Poster == nil {
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment failed",
		}, ErrNotConfigured
	}
	if req.Minter == nil {
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment failed",
		}, ErrNotConfigured
	}

	payload, err := ParseCommentPayload(req.Payload)
	if err != nil {
		return source.ActionFireResult{
			Status: "failed",
			Error:  ErrInvalidCommentPayload.Error(),
		}, nil
	}

	target, err := ExtractCommentTarget(req.Event.Type, req.Event.Attributes, payload.ReplyInThread)
	if err != nil {
		slog.WarnContext(ctx, "github.comment fire missing event target",
			"fire_id", req.FireID,
			"trigger_id", req.TriggerID,
			"project_id", req.ProjectID,
			"event_id", req.Event.ID,
			"error", err)
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment failed",
		}, nil
	}

	scope := source.CredentialScope{
		Permissions: map[string]string{
			"issues":   "write",
			"metadata": "read",
		},
	}
	cred, err := req.Minter.Mint(ctx, req.Target, scope)
	if err != nil {
		if a.ClassifyMintError != nil {
			if res, handled := a.ClassifyMintError(ctx, req, err); handled {
				return res, nil
			}
		}
		slog.WarnContext(ctx, "github.comment installation token mint failed",
			"project_id", req.ProjectID,
			"fire_id", req.FireID,
			"error", err)
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment failed",
		}, nil
	}

	attempts := req.Attempts
	if attempts <= 0 {
		attempts = 1
	}

	posted, err := a.Poster.PostCommentIdempotent(ctx, cred.Token, CommentPostOptions{
		Owner:           target.Owner,
		Repo:            target.Repo,
		IssueNumber:     target.Number,
		ReviewCommentID: target.ReviewCommentID,
		Body:            payload.Body,
		FireID:          req.FireID,
		Attempts:        attempts,
		Since:           req.Event.ReceivedAt,
	})
	if err != nil {
		if a.ClassifyPostError != nil {
			if res, handled := a.ClassifyPostError(ctx, req, target, err); handled {
				return res, nil
			}
		}
		slog.WarnContext(ctx, "github.comment post failed",
			"project_id", req.ProjectID,
			"fire_id", req.FireID,
			"repo", target.RepoFullName,
			"number", target.Number,
			"error", err)
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment failed",
		}, nil
	}

	return source.ActionFireResult{
		Status:       "fired",
		ResultRef:    strconv.FormatInt(posted.ID, 10),
		Deduplicated: posted.Deduplicated,
		Metadata: map[string]string{
			"repo":     target.RepoFullName,
			"number":   strconv.Itoa(target.Number),
			"html_url": posted.HTMLURL,
		},
	}, nil
}
