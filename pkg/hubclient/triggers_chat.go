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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ChatTriggerBinding represents a conversation bound as a chat trigger source.
type ChatTriggerBinding struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"projectId"`
	ConversationID string    `json:"conversationId"`
	BoundBy        string    `json:"boundBy"`
	CreatedAt      time.Time `json:"createdAt"`
}

// CreateChatTriggerBindingRequest is the request body for POST .../trigger-sources/chat/bindings.
type CreateChatTriggerBindingRequest struct {
	ConversationID string `json:"conversationId"`
}

// ListChatTriggerBindingsResponse is the response body for GET .../trigger-sources/chat/bindings.
type ListChatTriggerBindingsResponse struct {
	Bindings []ChatTriggerBinding `json:"bindings"`
}

func (s *triggerService) chatBindingsBasePath() string {
	return fmt.Sprintf("/api/v1/projects/%s/trigger-sources/chat/bindings", url.PathEscape(s.projectID))
}

func (s *triggerService) CreateChatBinding(ctx context.Context, conversationID string) (*ChatTriggerBinding, error) {
	resp, err := s.c.transport.Post(ctx, s.chatBindingsBasePath(), CreateChatTriggerBindingRequest{
		ConversationID: conversationID,
	}, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ChatTriggerBinding](resp)
}

func (s *triggerService) ListChatBindings(ctx context.Context) (*ListChatTriggerBindingsResponse, error) {
	resp, err := s.c.transport.Get(ctx, s.chatBindingsBasePath(), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListChatTriggerBindingsResponse](resp)
}

func (s *triggerService) DeleteChatBinding(ctx context.Context, idOrConversationID string) error {
	resp, err := s.c.transport.Delete(ctx, s.chatBindingsBasePath()+"/"+url.PathEscape(idOrConversationID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}
