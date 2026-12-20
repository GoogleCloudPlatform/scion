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

// ChatTriggerSources represents the project-level chat trigger source switch
// returned by GET/PUT/DELETE /api/v1/projects/{projectId}/trigger-sources/chat.
// Group and Direct carry the stored flags unmasked; DirectActive reports
// whether direct coverage is active on the Hub (stored Direct && experiment enabled).
type ChatTriggerSources struct {
	Group        bool       `json:"group"`
	Direct       bool       `json:"direct"`
	DirectActive bool       `json:"directActive"`
	UpdatedBy    string     `json:"updatedBy,omitempty"`
	UpdatedAt    *time.Time `json:"updatedAt,omitempty"`
}

// PutChatTriggerSourcesRequest is the partial-update request body for
// PUT /api/v1/projects/{projectId}/trigger-sources/chat.
// Nil fields are omitted and left unchanged on the Hub; at least one field must be set.
type PutChatTriggerSourcesRequest struct {
	Group  *bool `json:"group,omitempty"`
	Direct *bool `json:"direct,omitempty"`
}

func (s *triggerService) chatSourcesPath() string {
	return fmt.Sprintf("/api/v1/projects/%s/trigger-sources/chat", url.PathEscape(s.projectID))
}

func (s *triggerService) GetChatSources(ctx context.Context) (*ChatTriggerSources, error) {
	resp, err := s.c.transport.Get(ctx, s.chatSourcesPath(), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ChatTriggerSources](resp)
}

func (s *triggerService) PutChatSources(ctx context.Context, req PutChatTriggerSourcesRequest) (*ChatTriggerSources, error) {
	resp, err := s.c.transport.Put(ctx, s.chatSourcesPath(), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ChatTriggerSources](resp)
}

func (s *triggerService) DeleteChatSources(ctx context.Context) (*ChatTriggerSources, error) {
	resp, err := s.c.transport.Delete(ctx, s.chatSourcesPath(), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ChatTriggerSources](resp)
}
