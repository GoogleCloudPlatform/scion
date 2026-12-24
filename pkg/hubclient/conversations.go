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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	// ErrCursorExpired is returned by ConversationService.Watch when the Hub
	// responds with 410 Gone (cursor_expired).
	ErrCursorExpired = errors.New("hubclient: cursor expired")
	// ErrInvalidCursor is returned by ConversationService.Watch when the Hub
	// responds with 400 Bad Request (invalid_cursor).
	ErrInvalidCursor = errors.New("hubclient: invalid cursor")
	// ErrWatchStreamUnsupported is returned by ConversationService.WatchStream
	// when the Hub responds with a non-SSE content type (e.g. application/json
	// because SSE mode is disabled), signaling callers to fall back to Watch.
	ErrWatchStreamUnsupported = errors.New("hubclient: watch SSE stream not supported")
)

// ConversationService provides operations on conversations.
type ConversationService interface {
	// List returns conversations the caller participates in.
	List(ctx context.Context, opts *ListConversationsOptions) (*ConversationListResult, error)

	// Get returns a single conversation with participants.
	Get(ctx context.Context, id string) (*ConversationDetail, error)

	// ListMessages returns messages in a conversation.
	ListMessages(ctx context.Context, conversationID string, opts *ConversationMessagesOptions) (*store.ListResult[store.Message], error)

	// GetMessage retrieves a single message from a conversation.
	GetMessage(ctx context.Context, conversationID, messageID string) (*store.Message, error)

	// DownloadAttachment downloads the bytes of an attachment bound to a
	// message in a conversation. Follows object-store redirects without
	// forwarding hub credentials, and retries once with ?stream=1 if the
	// object store cannot be reached.
	DownloadAttachment(ctx context.Context, conversationID, messageID, attachmentID string) (io.ReadCloser, error)

	// Create creates a new conversation.
	Create(ctx context.Context, req *CreateConversationRequest) (*ConversationDetail, error)

	// SetDefaultAgent sets the default agent for a conversation.
	SetDefaultAgent(ctx context.Context, conversationID, agentID string) error

	// AddParticipant adds a participant to a conversation.
	AddParticipant(ctx context.Context, conversationID string, req *AddParticipantRequest) (*store.ConversationParticipant, error)

	// Leave removes the caller from a conversation.
	Leave(ctx context.Context, conversationID string) error

	// Delete soft-deletes a conversation (DELETE /api/v1/conversations/{id}).
	Delete(ctx context.Context, conversationID string) error

	// Archive archives a conversation (POST /api/v1/conversations/{id}/archive).
	Archive(ctx context.Context, conversationID string) (*ConversationDetail, error)

	// Unarchive unarchives a conversation (POST /api/v1/conversations/{id}/unarchive).
	Unarchive(ctx context.Context, conversationID string) (*ConversationDetail, error)

	// Bulk previews (default dryRun=true) or executes bulk archive/delete of
	// inactive conversations (POST /api/v1/conversations/bulk).
	Bulk(ctx context.Context, req BulkLifecycleRequest) (*BulkLifecycleResponse, error)

	// Watch performs one long-poll request against GET /api/v1/conversations/{id}/watch.
	Watch(ctx context.Context, conversationID string, opts WatchOptions) (*WatchResult, error)

	// WatchStream opens an SSE stream against GET /api/v1/conversations/{id}/watch
	// with Accept: text/event-stream. Returns ErrWatchStreamUnsupported if the
	// Hub answers with a non-SSE content type.
	WatchStream(ctx context.Context, conversationID string, opts WatchOptions) (*WatchStream, error)

	// AddReaction adds a curated emoji reaction (glyph or shortcode) to a
	// message in a native conversation (PUT /api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}).
	AddReaction(ctx context.Context, conversationID, messageID, emoji string) (*ReactionChangeResponse, error)

	// RemoveReaction removes the caller's own emoji reaction from a message in
	// a native conversation (DELETE /api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}).
	RemoveReaction(ctx context.Context, conversationID, messageID, emoji string) (*ReactionChangeResponse, error)

	// ListReactions returns the full uncapped reaction breakdown (all actors
	// per emoji with reactedAt) for a message (GET /api/v1/conversations/{id}/messages/{messageId}/reactions).
	ListReactions(ctx context.Context, conversationID, messageID string) (*store.MessageReactions, error)
}

// conversationService is the implementation of ConversationService.
type conversationService struct {
	c *client
}

// ListConversationsOptions configures conversation listing.
type ListConversationsOptions struct {
	Kind    string
	Surface string
	// ProjectID narrows the list to conversations in exactly this project —
	// it drops every conversation whose ProjectID doesn't match, including
	// every DM (DMs have no ProjectID). This is the existing, unchanged
	// semantics for API callers.
	ProjectID string
	// IncludeProjectGroups is purely additive (design doc §3.2 addendum,
	// review round 1 finding #2): it unions in every group conversation in
	// this project that the caller can read, without narrowing the rest of
	// the list. Use this instead of ProjectID to add "all my project's
	// groups" without losing DMs or other projects' conversations.
	IncludeProjectGroups string
	// AgentID narrows the list to conversations that both the caller and
	// this agent actively participate in.
	AgentID string
	// Archived controls whether archived conversations are excluded ("exclude",
	// default), included ("include"), or exclusively returned ("only").
	Archived string
	Cursor   string
	Limit    int
}

// ConversationMessagesOptions configures message listing within a conversation.
type ConversationMessagesOptions struct {
	Limit  int
	Cursor string
	Before string // RFC3339 time filter
	After  string // RFC3339 time filter
}

// CreateConversationRequest is the request to create a new conversation.
type CreateConversationRequest struct {
	DisplayName string `json:"displayName"`
	ProjectID   string `json:"projectId,omitempty"`
	Kind        string `json:"kind,omitempty"`
	// ThreadGroupID files the new group conversation into this project
	// thread group (ptone/scion#4424). The group must be in the
	// conversation's project. An older hub with its thread groups
	// experiment off answers 400 when it is set.
	ThreadGroupID string `json:"threadGroupId,omitempty"`
	// Participants optionally lists initial participants to add when creating
	// the group conversation (ptone/scion#11236). Each entry is resolved and
	// validated by the hub before the conversation is created.
	Participants []AddParticipantRequest `json:"participants,omitempty"`
}

// ConversationDetail wraps a conversation with its participants.
type ConversationDetail struct {
	store.Conversation
	Participants []ConversationParticipantDetail `json:"participants,omitempty"`
	// DMPeer is the other party of a direct conversation, relative to the
	// caller. Set by the hub on both list and single-conversation GET responses.
	DMPeer *ConversationPeer `json:"dmPeer,omitempty"`
	// ThreadName is the linked webchat topic name of a native group
	// conversation without a display name. Set on both list and
	// single-conversation GET responses.
	ThreadName string `json:"threadName,omitempty"`
	// CreatedBy and CreatedByKind identify the creator of a native group
	// conversation's linked thread (user | agent | unknown). Omitted for DMs
	// and unlinked conversations.
	CreatedBy     string `json:"createdBy,omitempty"`
	CreatedByKind string `json:"createdByKind,omitempty"`
}

// ConversationParticipantDetail is a conversation participant as the hub
// returns it on the single-conversation GET.
type ConversationParticipantDetail struct {
	store.ConversationParticipant
	// MessageMode is the participant agent's message mode (none, owner,
	// direct, tree, project, hub). The hub sets it only for agents in the
	// conversation's project (for a conversation without a project, a DM or
	// legacy group, the calling agent's project); it is
	// empty for users and for agents outside that project (ptone/scion#4411).
	MessageMode string `json:"messageMode,omitempty"`
}

// ConversationPeer identifies the other principal of a direct conversation.
type ConversationPeer struct {
	Kind string `json:"kind"`           // user | agent
	ID   string `json:"id"`             // principal UUID
	Name string `json:"name,omitempty"` // empty if the hub could not resolve it
}

// AddParticipantRequest is the request to add a participant to a conversation.
type AddParticipantRequest struct {
	PrincipalKind string `json:"principalKind"`
	PrincipalID   string `json:"principalId"`
}

// ConversationListResult is the response from listing conversations.
type ConversationListResult struct {
	Conversations []ConversationDetail `json:"conversations"`
	Total         int                  `json:"total"`
	Truncated     bool                 `json:"truncated"`
	Cursor        string               `json:"cursor,omitempty"`
}

// BulkLifecycleRequest is the request body for POST /api/v1/conversations/bulk.
type BulkLifecycleRequest struct {
	Action          string     `json:"action"`
	InactiveDays    *int       `json:"inactiveDays,omitempty"`
	InactiveBefore  *time.Time `json:"inactiveBefore,omitempty"`
	Kinds           []string   `json:"kinds,omitempty"`
	PeerKind        string     `json:"peerKind,omitempty"`
	ProjectID       string     `json:"projectId,omitempty"`
	IncludeArchived *bool      `json:"includeArchived,omitempty"`
	DryRun          *bool      `json:"dryRun,omitempty"`
	Limit           *int       `json:"limit,omitempty"`
}

// BulkLifecycleResponse is the response from POST /api/v1/conversations/bulk.
type BulkLifecycleResponse struct {
	DryRun         bool                `json:"dryRun"`
	Action         string              `json:"action"`
	InactiveBefore time.Time           `json:"inactiveBefore"`
	Items          []BulkLifecycleItem `json:"items"`
	Truncated      bool                `json:"truncated"`
}

// BulkLifecycleItem describes a single candidate conversation in a bulk lifecycle response.
type BulkLifecycleItem struct {
	ConversationID string            `json:"conversationId"`
	Kind           string            `json:"kind"`
	Key            string            `json:"key"`
	Peer           *ConversationPeer `json:"peer"`
	ProjectID      *string           `json:"projectId"`
	DisplayName    string            `json:"displayName"`
	LastActivityAt time.Time         `json:"lastActivityAt"`
	ArchivedAt     *time.Time        `json:"archivedAt"`
	Status         string            `json:"status"`
	Reason         *string           `json:"reason"`
}

// WatchOptions configures a single long-poll call to ConversationService.Watch.
type WatchOptions struct {
	Cursor       string
	AfterMessage string
	Start        string
	Filter       string
	Limit        int
	Wait         time.Duration
	// Immediate sends wait=0 for a non-blocking poll so the server returns
	// immediately with any available events or the current head cursor.
	// Without Immediate, Wait == 0 omits the wait parameter and uses the
	// server default (30s).
	Immediate bool
}

// WatchEvent is a single event returned by GET /api/v1/conversations/{id}/watch.
type WatchEvent struct {
	EventID     string         `json:"eventId"`
	Type        string         `json:"type"`
	OccurredAt  time.Time      `json:"occurredAt"`
	Cursor      string         `json:"cursor"`
	ResourceURI string         `json:"resourceUri"`
	Data        *store.Message `json:"data"`
}

// WatchResult is the decoded response from ConversationService.Watch.
type WatchResult struct {
	Events       []WatchEvent  `json:"events"`
	NextCursor   string        `json:"nextCursor"`
	HasMore      bool          `json:"hasMore"`
	Truncated    bool          `json:"truncated"`
	TimedOut     bool          `json:"timedOut"`
	RetryAfter   time.Duration `json:"-"`
	RetryAfterMs int64         `json:"retryAfterMs"`
}

// List returns conversations the caller participates in.
func (s *conversationService) List(ctx context.Context, opts *ListConversationsOptions) (*ConversationListResult, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Kind != "" {
			query.Set("kind", opts.Kind)
		}
		if opts.Surface != "" {
			query.Set("surface", opts.Surface)
		}
		if opts.ProjectID != "" {
			query.Set("project_id", opts.ProjectID)
		}
		if opts.IncludeProjectGroups != "" {
			query.Set("include_project_groups", opts.IncludeProjectGroups)
		}
		if opts.AgentID != "" {
			query.Set("agent_id", opts.AgentID)
		}
		if opts.Archived != "" {
			query.Set("archived", opts.Archived)
		}
		if opts.Cursor != "" {
			query.Set("cursor", opts.Cursor)
		}
		if opts.Limit > 0 {
			query.Set("limit", strconv.Itoa(opts.Limit))
		}
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/conversations", query, nil)
	if err != nil {
		return nil, err
	}
	result, err := apiclient.DecodeResponse[ConversationListResult](resp)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return &ConversationListResult{Conversations: []ConversationDetail{}}, nil
	}
	if result.Conversations == nil {
		result.Conversations = []ConversationDetail{}
	}
	return result, nil
}

// Get returns a single conversation with participants.
func (s *conversationService) Get(ctx context.Context, id string) (*ConversationDetail, error) {
	resp, err := s.c.get(ctx, "/api/v1/conversations/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ConversationDetail](resp)
}

// ListMessages returns messages in a conversation.
func (s *conversationService) ListMessages(ctx context.Context, conversationID string, opts *ConversationMessagesOptions) (*store.ListResult[store.Message], error) {
	query := url.Values{}
	if opts != nil {
		if opts.Limit > 0 {
			query.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			query.Set("cursor", opts.Cursor)
		}
		if opts.Before != "" {
			query.Set("before", opts.Before)
		}
		if opts.After != "" {
			query.Set("after", opts.After)
		}
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/messages", query, nil)
	if err != nil {
		return nil, err
	}
	result, err := apiclient.DecodeResponse[store.ListResult[store.Message]](resp)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return &store.ListResult[store.Message]{Items: []store.Message{}}, nil
	}
	if result.Items == nil {
		result.Items = []store.Message{}
	}
	return result, nil
}

// GetMessage retrieves a single message from a conversation.
func (s *conversationService) GetMessage(ctx context.Context, conversationID, messageID string) (*store.Message, error) {
	resp, err := s.c.get(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/messages/"+url.PathEscape(messageID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[store.Message](resp)
}

// DownloadAttachment downloads the bytes of an attachment bound to a message
// in a conversation. The hub either streams the bytes or redirects to a
// short-lived signed object-store URL. The redirect is followed without hub
// credentials (https only unless the hub itself is plain http, no further
// redirects). If fetching the redirected object fails, DownloadAttachment
// retries once against the hub with ?stream=1.
func (s *conversationService) DownloadAttachment(ctx context.Context, conversationID, messageID, attachmentID string) (io.ReadCloser, error) {
	p := "/api/v1/conversations/" + url.PathEscape(conversationID) +
		"/messages/" + url.PathEscape(messageID) +
		"/attachments/" + url.PathEscape(attachmentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.c.transport.BaseURL+p, nil)
	if err != nil {
		return nil, fmt.Errorf("create attachment download request: %w", err)
	}
	resp, err := s.c.longTransport().DoNoRetry(ctx, req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		return resp.Body, nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		loc, lerr := resp.Location()
		_ = resp.Body.Close()
		if lerr != nil {
			return nil, fmt.Errorf("attachment redirect without a usable Location: %w", lerr)
		}
		rc, ferr := s.c.fetchObject(ctx, loc.String(), nil)
		if ferr == nil {
			return rc, nil
		}
		if errors.Is(ferr, errArtifactRedirect) || ctx.Err() != nil {
			return nil, ferr
		}
		// Fallback: retry once via the hub with ?stream=1 when the client
		// cannot reach the object store directly.
		streamReq, serr := http.NewRequestWithContext(ctx, http.MethodGet, s.c.transport.BaseURL+p+"?stream=1", nil)
		if serr != nil {
			return nil, fmt.Errorf("create attachment stream request: %w", serr)
		}
		streamResp, serr := s.c.longTransport().DoNoRetry(ctx, streamReq)
		if serr != nil {
			return nil, serr
		}
		if streamResp.StatusCode == http.StatusOK {
			return streamResp.Body, nil
		}
		if err := apiclient.CheckResponse(streamResp); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("attachment download: unexpected status %d", streamResp.StatusCode)
	default:
		if err := apiclient.CheckResponse(resp); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("attachment download: unexpected status %d", resp.StatusCode)
	}
}

// ReactionPushedEntry reports one agent push outcome for a reaction write.
type ReactionPushedEntry struct {
	Agent string `json:"agent"`
	State string `json:"state"`
}

// ReactionChangeResponse is the decoded response from AddReaction / RemoveReaction.
type ReactionChangeResponse struct {
	Changed          bool                   `json:"changed"`
	Reactions        store.MessageReactions `json:"reactions"`
	HistoryMessageID string                 `json:"historyMessageId,omitempty"`
	Pushed           []ReactionPushedEntry  `json:"pushed"`
}

// AddReaction adds a curated emoji reaction (glyph or shortcode) to a message.
func (s *conversationService) AddReaction(ctx context.Context, conversationID, messageID, emoji string) (*ReactionChangeResponse, error) {
	p := "/api/v1/conversations/" + url.PathEscape(conversationID) +
		"/messages/" + url.PathEscape(messageID) +
		"/reactions/" + url.PathEscape(emoji)
	resp, err := s.c.put(ctx, p, nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ReactionChangeResponse](resp)
}

// RemoveReaction removes the caller's own emoji reaction from a message.
func (s *conversationService) RemoveReaction(ctx context.Context, conversationID, messageID, emoji string) (*ReactionChangeResponse, error) {
	p := "/api/v1/conversations/" + url.PathEscape(conversationID) +
		"/messages/" + url.PathEscape(messageID) +
		"/reactions/" + url.PathEscape(emoji)
	resp, err := s.c.delete(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ReactionChangeResponse](resp)
}

// ListReactions returns the full uncapped reaction breakdown for a message.
func (s *conversationService) ListReactions(ctx context.Context, conversationID, messageID string) (*store.MessageReactions, error) {
	p := "/api/v1/conversations/" + url.PathEscape(conversationID) +
		"/messages/" + url.PathEscape(messageID) +
		"/reactions"
	resp, err := s.c.get(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	res, err := apiclient.DecodeRequired[store.MessageReactions](resp)
	if err != nil {
		return nil, err
	}
	if res.Items == nil {
		res.Items = []store.ReactionSummary{}
	}
	return res, nil
}

// Create creates a new conversation.
func (s *conversationService) Create(ctx context.Context, req *CreateConversationRequest) (*ConversationDetail, error) {
	resp, err := s.c.post(ctx, "/api/v1/conversations", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ConversationDetail](resp)
}

// SetDefaultAgent sets the default agent for a conversation.
func (s *conversationService) SetDefaultAgent(ctx context.Context, conversationID, agentID string) error {
	body := map[string]string{"agentId": agentID}
	resp, err := s.c.put(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/default-agent", body, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// AddParticipant adds a participant to a conversation.
func (s *conversationService) AddParticipant(ctx context.Context, conversationID string, req *AddParticipantRequest) (*store.ConversationParticipant, error) {
	resp, err := s.c.post(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/participants", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[store.ConversationParticipant](resp)
}

// Leave removes the caller from a conversation.
func (s *conversationService) Leave(ctx context.Context, conversationID string) error {
	resp, err := s.c.post(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/leave", nil, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// Delete soft-deletes a conversation.
func (s *conversationService) Delete(ctx context.Context, conversationID string) error {
	resp, err := s.c.delete(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

type archiveConversationResponse struct {
	Conversation *ConversationDetail `json:"conversation"`
}

// Archive archives a conversation.
func (s *conversationService) Archive(ctx context.Context, conversationID string) (*ConversationDetail, error) {
	resp, err := s.c.post(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/archive", nil, nil)
	if err != nil {
		return nil, err
	}
	envelope, err := apiclient.DecodeRequired[archiveConversationResponse](resp)
	if err != nil {
		return nil, err
	}
	return envelope.Conversation, nil
}

// Unarchive unarchives a conversation.
func (s *conversationService) Unarchive(ctx context.Context, conversationID string) (*ConversationDetail, error) {
	resp, err := s.c.post(ctx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/unarchive", nil, nil)
	if err != nil {
		return nil, err
	}
	envelope, err := apiclient.DecodeRequired[archiveConversationResponse](resp)
	if err != nil {
		return nil, err
	}
	return envelope.Conversation, nil
}

const (
	defaultWatchWaitFallback = 30 * time.Second
	watchClientTimeoutGrace  = 15 * time.Second
	bulkExecuteClientTimeout = 5 * time.Minute
)

// Bulk previews or executes bulk archive/delete of inactive conversations.
// Execute requests (dryRun=false) extend the per-request HTTP timeout to
// bulkExecuteClientTimeout so a full 500-item page does not hit the default
// client timeout.
func (s *conversationService) Bulk(ctx context.Context, req BulkLifecycleRequest) (*BulkLifecycleResponse, error) {
	reqCtx := ctx
	if req.DryRun != nil && !*req.DryRun {
		reqCtx = apiclient.WithRequestTimeout(ctx, bulkExecuteClientTimeout)
	}
	resp, err := s.c.post(reqCtx, "/api/v1/conversations/bulk", req, nil)
	if err != nil {
		return nil, err
	}
	result, err := apiclient.DecodeRequired[BulkLifecycleResponse](resp)
	if err != nil {
		return nil, err
	}
	if result.Items == nil {
		result.Items = []BulkLifecycleItem{}
	}
	return result, nil
}

// Watch performs one long-poll request against GET /api/v1/conversations/{id}/watch.
// It extends the per-request HTTP timeout via apiclient.WithRequestTimeout to
// opts.Wait + 15s (using 30s when opts.Wait is 0).
func (s *conversationService) Watch(ctx context.Context, conversationID string, opts WatchOptions) (*WatchResult, error) {
	query := url.Values{}
	if opts.Cursor != "" {
		query.Set("cursor", opts.Cursor)
	}
	if opts.AfterMessage != "" {
		query.Set("after_message", opts.AfterMessage)
	}
	if opts.Start != "" {
		query.Set("start", opts.Start)
	}
	if opts.Filter != "" {
		query.Set("filter", opts.Filter)
	}
	if opts.Limit > 0 {
		query.Set("limit", strconv.Itoa(opts.Limit))
	}
	effectiveWait := opts.Wait
	switch {
	case opts.Immediate:
		query.Set("wait", "0")
		effectiveWait = 0
	case opts.Wait > 0:
		query.Set("wait", opts.Wait.String())
	default:
		effectiveWait = defaultWatchWaitFallback
	}

	reqCtx := apiclient.WithRequestTimeout(ctx, effectiveWait+watchClientTimeoutGrace)
	resp, err := s.c.getWithQuery(reqCtx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/watch", query, nil)
	if err != nil {
		return nil, err
	}
	result, err := apiclient.DecodeRequired[WatchResult](resp)
	if err != nil {
		var apiErr *apiclient.APIError
		if errors.As(err, &apiErr) {
			if apiErr.StatusCode == http.StatusGone {
				return nil, fmt.Errorf("%w: %w", ErrCursorExpired, err)
			}
			if apiErr.StatusCode == http.StatusBadRequest && apiErr.Code == "invalid_cursor" {
				return nil, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
			}
		}
		return nil, err
	}
	if result.Events == nil {
		result.Events = []WatchEvent{}
	}
	result.RetryAfter = time.Duration(result.RetryAfterMs) * time.Millisecond
	return result, nil
}

const (
	watchStreamTimeout      = 15 * time.Minute
	watchStreamMaxFrameSize = 4 * 1024 * 1024
)

// WatchStreamEvent represents a single parsed SSE event from WatchStream.
type WatchStreamEvent struct {
	// Kind is one of "active", "message", "heartbeat", or "error".
	Kind      string
	Cursor    string
	Truncated bool
	Event     *WatchEvent
	ErrorMsg  string
}

// WatchStream reads Server-Sent Events from GET /api/v1/conversations/{id}/watch.
type WatchStream struct {
	resp    *http.Response
	scanner *bufio.Scanner
}

// Close closes the underlying HTTP response body.
func (ws *WatchStream) Close() error {
	if ws == nil || ws.resp == nil || ws.resp.Body == nil {
		return nil
	}
	return ws.resp.Body.Close()
}

// Next reads the next SSE event frame from the stream. Returns io.EOF when
// the server closes the stream cleanly.
func (ws *WatchStream) Next() (*WatchStreamEvent, error) {
	if ws == nil || ws.scanner == nil {
		return nil, io.EOF
	}
	var (
		eventType string
		eventID   string
		dataLines []string
	)
	for ws.scanner.Scan() {
		line := ws.scanner.Text()
		if line == "" {
			if eventType == "" && len(dataLines) == 0 {
				continue
			}
			return parseWatchSSEFrame(eventType, eventID, strings.Join(dataLines, "\n"))
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, _ := strings.Cut(line, ":")
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "event":
			eventType = val
		case "id":
			eventID = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	if err := ws.scanner.Err(); err != nil {
		return nil, err
	}
	if eventType != "" || len(dataLines) > 0 {
		return parseWatchSSEFrame(eventType, eventID, strings.Join(dataLines, "\n"))
	}
	return nil, io.EOF
}

func parseWatchSSEFrame(eventType, eventID, data string) (*WatchStreamEvent, error) {
	if eventType == "" {
		eventType = "message"
	}
	frame := &WatchStreamEvent{
		Kind:   eventType,
		Cursor: eventID,
	}
	switch eventType {
	case "active":
		var payload struct {
			Cursor    string `json:"cursor"`
			Truncated bool   `json:"truncated"`
		}
		if data != "" {
			if err := json.Unmarshal([]byte(data), &payload); err != nil {
				return nil, fmt.Errorf("hubclient: decode watch SSE active frame: %w", err)
			}
			if payload.Cursor != "" {
				frame.Cursor = payload.Cursor
			}
			frame.Truncated = payload.Truncated
		}
	case "heartbeat":
		var payload struct {
			Cursor string `json:"cursor"`
		}
		if data != "" {
			if err := json.Unmarshal([]byte(data), &payload); err != nil {
				return nil, fmt.Errorf("hubclient: decode watch SSE heartbeat frame: %w", err)
			}
			if payload.Cursor != "" {
				frame.Cursor = payload.Cursor
			}
		}
	case "message":
		var ev WatchEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, fmt.Errorf("hubclient: decode watch SSE message frame: %w", err)
		}
		if ev.Cursor != "" {
			frame.Cursor = ev.Cursor
		}
		frame.Event = &ev
	case "error":
		var payload struct {
			Message string `json:"message"`
		}
		if data != "" && json.Unmarshal([]byte(data), &payload) == nil && payload.Message != "" {
			frame.ErrorMsg = payload.Message
		} else {
			frame.ErrorMsg = data
		}
	}
	return frame, nil
}

// WatchStream opens an SSE stream against GET /api/v1/conversations/{id}/watch.
func (s *conversationService) WatchStream(ctx context.Context, conversationID string, opts WatchOptions) (*WatchStream, error) {
	query := url.Values{}
	if opts.Cursor != "" {
		query.Set("cursor", opts.Cursor)
	}
	if opts.AfterMessage != "" {
		query.Set("after_message", opts.AfterMessage)
	}
	if opts.Start != "" {
		query.Set("start", opts.Start)
	}
	if opts.Filter != "" {
		query.Set("filter", opts.Filter)
	}
	if opts.Limit > 0 {
		query.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.Wait > 0 {
		query.Set("wait", opts.Wait.String())
	}

	headers := make(http.Header)
	headers.Set("Accept", "text/event-stream")
	if opts.Cursor != "" {
		headers.Set("Last-Event-ID", opts.Cursor)
	}

	reqCtx := apiclient.WithRequestTimeout(ctx, watchStreamTimeout)
	resp, err := s.c.getWithQuery(reqCtx, "/api/v1/conversations/"+url.PathEscape(conversationID)+"/watch", query, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		err := apiclient.CheckResponse(resp)
		var apiErr *apiclient.APIError
		if errors.As(err, &apiErr) {
			if apiErr.StatusCode == http.StatusGone {
				return nil, fmt.Errorf("%w: %w", ErrCursorExpired, err)
			}
			if apiErr.StatusCode == http.StatusBadRequest && apiErr.Code == "invalid_cursor" {
				return nil, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
			}
		}
		return nil, err
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "text/event-stream") {
		_ = resp.Body.Close()
		return nil, ErrWatchStreamUnsupported
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), watchStreamMaxFrameSize)
	return &WatchStream{
		resp:    resp,
		scanner: scanner,
	}, nil
}
