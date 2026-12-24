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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationArchiveAndUnarchive_NoPromptAndJSON(t *testing.T) {
	convID := uuid.NewString()
	archivedAt := time.Now().UTC().Truncate(time.Second)
	var actions []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/conversations/"+convID+"/archive":
			actions = append(actions, "archive")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversation": hubclient.ConversationDetail{
					Conversation: store.Conversation{
						ID:         convID,
						Kind:       "direct",
						Surface:    "native",
						ArchivedAt: &archivedAt,
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/conversations/"+convID+"/unarchive":
			actions = append(actions, "unarchive")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversation": hubclient.ConversationDetail{
					Conversation: store.Conversation{
						ID:      convID,
						Kind:    "direct",
						Surface: "native",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Conversation not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	// Plain text archive (no prompt, deduplicates refs).
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	require.NoError(t, executeConversationArchive(context.Background(), cmd, client, "", []string{convID, "conv:" + convID}, true))
	assert.Equal(t, []string{"archive"}, actions)
	assert.Contains(t, out.String(), "Archived conversation "+convID)

	// JSON unarchive.
	origFmt := outputFormat
	outputFormat = "json"
	t.Cleanup(func() { outputFormat = origFmt })

	out.Reset()
	require.NoError(t, executeConversationArchive(context.Background(), cmd, client, "", []string{"conv:" + convID}, false))
	assert.Equal(t, []string{"archive", "unarchive"}, actions)

	var res conversationUnarchiveJSONResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &res))
	require.Len(t, res.Unarchived, 1)
	assert.Equal(t, convID, res.Unarchived[0].ID)
	assert.Nil(t, res.Unarchived[0].ArchivedAt)
}

func TestConversationArchive_ExperimentOffMessage(t *testing.T) {
	convID := uuid.NewString()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Conversation not found"}}`))
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	err = executeConversationArchive(context.Background(), cmd, client, "", []string{convID}, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "experiment hub.conversation_lifecycle")
}

func TestConversationList_ArchivedFlagsMutuallyExclusive(t *testing.T) {
	origOnly, origInc := convArchivedOnly, convIncludeArchived
	t.Cleanup(func() {
		convArchivedOnly = origOnly
		convIncludeArchived = origInc
	})

	convArchivedOnly = true
	convIncludeArchived = true

	cmd := &cobra.Command{}
	err := runConversationList(cmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestConversationArchive_Gates(t *testing.T) {
	assert.True(t, agentAllowed["conversation.archive"], "conversation.archive must be allowed in agent mode")
	assert.True(t, agentAllowed["conversation.unarchive"], "conversation.unarchive must be allowed in agent mode")
	assert.True(t, windowsAllowed["conversation.archive"], "conversation.archive must be allowed on Windows")
	assert.True(t, windowsAllowed["conversation.unarchive"], "conversation.unarchive must be allowed on Windows")
}
