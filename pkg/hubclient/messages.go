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

// MessageChannel describes a registered broker channel.
type MessageChannel struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Observer bool   `json:"observer,omitempty"`
}

// MessageDeliveryStatus is the body-free delivery projection returned by
// GET /api/v1/messages/{id}/delivery (design §3.7, ptone/scion#10525).
// DeliveryStatus is one of: "accepted", "delivered", "unconfirmed", "failed",
// "deferred", or "not_applicable".
type MessageDeliveryStatus struct {
	ID             string                 `json:"id"`
	ConversationID string                 `json:"conversationId,omitempty"`
	RecipientID    string                 `json:"recipientId,omitempty"`
	RecipientKind  string                 `json:"recipientKind,omitempty"`
	DeliveryStatus string                 `json:"deliveryStatus"`
	DispatchState  string                 `json:"dispatchState"`
	Verified       *bool                  `json:"verified,omitempty"`
	AcceptedAt     time.Time              `json:"acceptedAt"`
	DispatchedAt   *time.Time             `json:"dispatchedAt,omitempty"`
	DeliveredAt    *time.Time             `json:"deliveredAt,omitempty"`
	Outcome        *store.DeliveryOutcome `json:"outcome,omitempty"`
	FailureReason  *string                `json:"failureReason"`
	Held           bool                   `json:"held"`
}

// MessageService provides operations on the user's message inbox.
type MessageService interface {
	// List returns messages for the authenticated user.
	List(ctx context.Context, opts *ListMessagesOptions) (*store.ListResult[store.Message], error)

	// Get returns a single message by ID.
	Get(ctx context.Context, id string) (*store.Message, error)

	// GetDelivery returns the body-free delivery status projection for a
	// message by bare ID (GET /api/v1/messages/{id}/delivery).
	GetDelivery(ctx context.Context, id string) (*MessageDeliveryStatus, error)

	// MarkRead marks a message as read.
	MarkRead(ctx context.Context, id string) error

	// MarkAllRead marks all messages as read.
	MarkAllRead(ctx context.Context) error

	// ListChannels returns the registered message broker channels.
	ListChannels(ctx context.Context) ([]MessageChannel, error)

	// Stream opens the best-effort SSE inbox stream at
	// GET /api/v1/users/me/messages/stream.
	Stream(ctx context.Context) (*UserMessageStream, error)
}

// messageService is the implementation of MessageService.
type messageService struct {
	c *client
}

// ListMessagesOptions configures message listing.
type ListMessagesOptions struct {
	OnlyUnread bool
	AgentID    string
	ProjectID  string
	Type       string
	Limit      int
	Cursor     string
}

// Message is a local alias for the store message type used in CLI responses.
type Message = store.Message

// MessageListResult is a local alias for list results.
type MessageListResult = store.ListResult[store.Message]

// List returns messages for the authenticated user.
func (s *messageService) List(ctx context.Context, opts *ListMessagesOptions) (*store.ListResult[store.Message], error) {
	query := url.Values{}
	if opts != nil {
		if opts.OnlyUnread {
			query.Set("unread", "true")
		}
		if opts.AgentID != "" {
			query.Set("agent", opts.AgentID)
		}
		if opts.ProjectID != "" {
			query.Set("project", opts.ProjectID)
		}
		if opts.Type != "" {
			query.Set("type", opts.Type)
		}
		if opts.Limit > 0 {
			query.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			query.Set("cursor", opts.Cursor)
		}
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/messages", query, nil)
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

// Get returns a single message by ID.
func (s *messageService) Get(ctx context.Context, id string) (*store.Message, error) {
	resp, err := s.c.get(ctx, "/api/v1/messages/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[store.Message](resp)
}

// GetDelivery returns the body-free delivery status projection for a message
// by bare ID (GET /api/v1/messages/{id}/delivery).
func (s *messageService) GetDelivery(ctx context.Context, id string) (*MessageDeliveryStatus, error) {
	resp, err := s.c.get(ctx, "/api/v1/messages/"+url.PathEscape(id)+"/delivery", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[MessageDeliveryStatus](resp)
}

// MarkRead marks a message as read.
func (s *messageService) MarkRead(ctx context.Context, id string) error {
	resp, err := s.c.post(ctx, "/api/v1/messages/"+url.PathEscape(id)+"/read", nil, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// MarkAllRead marks all messages as read.
func (s *messageService) MarkAllRead(ctx context.Context) error {
	resp, err := s.c.post(ctx, "/api/v1/messages/read-all", nil, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// ListChannels returns the registered message broker channels.
func (s *messageService) ListChannels(ctx context.Context) ([]MessageChannel, error) {
	resp, err := s.c.get(ctx, "/api/v1/message-channels", nil)
	if err != nil {
		return nil, err
	}
	type channelsResponse struct {
		Channels []MessageChannel `json:"channels"`
	}
	result, err := apiclient.DecodeRequired[channelsResponse](resp)
	if err != nil {
		return nil, fmt.Errorf("decoding message channels: %w", err)
	}
	return result.Channels, nil
}

// UserMessageStreamAttachment is an attachment reference carried on a
// UserMessageStreamEvent from GET /api/v1/users/me/messages/stream.
// JSON tags match Hub's AttachmentRef (id, name, mime, size).
type UserMessageStreamAttachment struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	ContentType string `json:"mime,omitempty"`
	Size        int64  `json:"size,omitempty"`
	URI         string `json:"uri,omitempty"`
}

// UserMessageStreamEvent is the JSON payload of a message frame on
// GET /api/v1/users/me/messages/stream.
type UserMessageStreamEvent struct {
	ID             string                        `json:"id"`
	ProjectID      string                        `json:"projectId"`
	Sender         string                        `json:"sender"`
	SenderID       string                        `json:"senderId"`
	Recipient      string                        `json:"recipient"`
	RecipientID    string                        `json:"recipientId"`
	Msg            string                        `json:"msg"`
	Type           string                        `json:"type"`
	AgentID        string                        `json:"agentId"`
	CreatedAt      time.Time                     `json:"createdAt"`
	Channel        string                        `json:"channel,omitempty"`
	ThreadID       string                        `json:"threadId,omitempty"`
	ConversationID string                        `json:"conversationId,omitempty"`
	Cursor         string                        `json:"cursor,omitempty"`
	Attachments    []UserMessageStreamAttachment `json:"attachments,omitempty"`
}

// UserMessageStreamFrame is a single parsed SSE frame from UserMessageStream.
type UserMessageStreamFrame struct {
	// Kind is one of "message", "heartbeat", "timeout", or "error".
	Kind     string
	Message  *UserMessageStreamEvent
	ErrorMsg string
}

// UserMessageStream reads Server-Sent Events from GET /api/v1/users/me/messages/stream.
type UserMessageStream struct {
	resp    *http.Response
	scanner *bufio.Scanner
}

// NewUserMessageStream wraps an SSE *http.Response as a UserMessageStream.
func NewUserMessageStream(resp *http.Response) *UserMessageStream {
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), watchStreamMaxFrameSize)
	return &UserMessageStream{resp: resp, scanner: sc}
}

// Close closes the underlying HTTP response body.
func (s *UserMessageStream) Close() error {
	if s == nil || s.resp == nil || s.resp.Body == nil {
		return nil
	}
	return s.resp.Body.Close()
}

// Next reads the next SSE frame from the stream. Returns io.EOF when the server
// closes the stream cleanly.
func (s *UserMessageStream) Next() (*UserMessageStreamFrame, error) {
	if s == nil || s.scanner == nil {
		return nil, io.EOF
	}
	var (
		eventType string
		dataLines []string
	)
	for s.scanner.Scan() {
		line := s.scanner.Text()
		if line == "" {
			if eventType == "" && len(dataLines) == 0 {
				continue
			}
			return parseUserMessageSSEFrame(eventType, strings.Join(dataLines, "\n"))
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, _ := strings.Cut(line, ":")
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "event":
			eventType = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	if err := s.scanner.Err(); err != nil {
		return nil, err
	}
	if eventType != "" || len(dataLines) > 0 {
		return parseUserMessageSSEFrame(eventType, strings.Join(dataLines, "\n"))
	}
	return nil, io.EOF
}

func parseUserMessageSSEFrame(eventType, data string) (*UserMessageStreamFrame, error) {
	if eventType == "" {
		eventType = "message"
	}
	frame := &UserMessageStreamFrame{Kind: eventType}
	switch eventType {
	case "message":
		var msg UserMessageStreamEvent
		if err := json.Unmarshal([]byte(data), &msg); err != nil {
			return nil, fmt.Errorf("hubclient: decode user messages SSE frame: %w", err)
		}
		frame.Message = &msg
	case "error", "timeout":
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

// Stream opens the best-effort SSE inbox stream at GET /api/v1/users/me/messages/stream.
func (s *messageService) Stream(ctx context.Context) (*UserMessageStream, error) {
	headers := make(http.Header)
	headers.Set("Accept", "text/event-stream")

	reqCtx := apiclient.WithRequestTimeout(ctx, watchStreamTimeout)
	resp, err := s.c.get(reqCtx, "/api/v1/users/me/messages/stream", headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiclient.CheckResponse(resp)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(ct), "text/event-stream") {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("hubclient: unexpected content-type %q from user messages stream", ct)
	}
	return NewUserMessageStream(resp), nil
}
