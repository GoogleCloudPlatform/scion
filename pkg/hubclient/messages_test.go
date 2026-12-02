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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageService_Get_Attachments(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-with-att":
			_ = json.NewEncoder(w).Encode(store.Message{
				ID:          "msg-with-att",
				ProjectID:   "proj-1",
				Sender:      "agent:worker",
				SenderID:    "agent-1",
				Recipient:   "user:alice",
				RecipientID: "user-1",
				Msg:         "see attachment",
				Type:        "instruction",
				CreatedAt:   now,
				Attachments: []store.MessageAttachment{
					{
						ID:          "att-1",
						Name:        "report.pdf",
						Size:        4096,
						ContentType: "application/pdf",
						SHA256:      "deadbeef",
						Ref:         "scion://attachment/att-1",
						PublishedAs: []string{"scion://artifact/art-1"},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-no-att":
			_ = json.NewEncoder(w).Encode(store.Message{
				ID:          "msg-no-att",
				ProjectID:   "proj-1",
				Sender:      "agent:worker",
				SenderID:    "agent-1",
				Recipient:   "user:alice",
				RecipientID: "user-1",
				Msg:         "no attachment",
				Type:        "instruction",
				CreatedAt:   now,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	got, err := c.Messages().Get(context.Background(), "msg-with-att")
	require.NoError(t, err)
	assert.Equal(t, "msg-with-att", got.ID)
	require.Len(t, got.Attachments, 1)
	assert.Equal(t, store.MessageAttachment{
		ID:          "att-1",
		Name:        "report.pdf",
		Size:        4096,
		ContentType: "application/pdf",
		SHA256:      "deadbeef",
		Ref:         "scion://attachment/att-1",
		PublishedAs: []string{"scion://artifact/art-1"},
	}, got.Attachments[0])

	plain, err := c.Messages().Get(context.Background(), "msg-no-att")
	require.NoError(t, err)
	assert.Equal(t, "msg-no-att", plain.ID)
	assert.Empty(t, plain.Attachments)
}
