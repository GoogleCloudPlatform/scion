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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageGetArgsAndModeGates(t *testing.T) {
	require.NotNil(t, messageGetCmd.Args)
	assert.Error(t, messageGetCmd.Args(messageGetCmd, []string{}))
	assert.NoError(t, messageGetCmd.Args(messageGetCmd, []string{"msg-1"}))
	assert.Error(t, messageGetCmd.Args(messageGetCmd, []string{"msg-1", "extra"}))

	assert.False(t, agentAllowed["message.get"], "message.get is user-inbox only and must stay out of agentAllowed")
	assert.True(t, windowsAllowed["message.get"], "message.get is a pure Hub API call and must be allowed on Windows")
}

func TestMessageGet_WithAndWithoutAttachments(t *testing.T) {
	restoreAllSilenceUsage(t)
	origProjectPath := projectPath
	origOutputFormat := outputFormat
	origMessageGetJSON := outputJSONFlag
	defer func() {
		projectPath = origProjectPath
		outputFormat = origOutputFormat
		outputJSONFlag = origMessageGetJSON
	}()
	clearHubContextEnv(t)

	const (
		msgWithAttsID    = "msg-with-atts"
		msgWithoutAttsID = "msg-without-atts"
		att1ID           = "11111111-1111-1111-1111-111111111111"
		att2ID           = "22222222-2222-2222-2222-222222222222"
	)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	msgWithAtts := store.Message{
		ID:             msgWithAttsID,
		ProjectID:      "proj-1",
		ConversationID: "conv-1",
		AgentID:        "agent-1",
		Sender:         "agent:worker",
		SenderID:       "agent-1",
		Recipient:      "user:alice",
		RecipientID:    "user-1",
		Msg:            "see attached report",
		Type:           "instruction",
		CreatedAt:      now,
		Attachments: []store.MessageAttachment{
			{
				ID:          att1ID,
				Name:        "report.txt",
				Size:        2048,
				ContentType: "text/plain",
				SHA256:      "abcdef0123456789",
				Ref:         artifacts.FormatAttachmentRef(att1ID),
			},
			{
				ID:          att2ID,
				Name:        "notes.md",
				Size:        512,
				ContentType: "text/markdown",
				Source:      "legacy",
			},
		},
	}
	msgWithoutAtts := store.Message{
		ID:          msgWithoutAttsID,
		ProjectID:   "proj-1",
		AgentID:     "agent-1",
		Sender:      "agent:worker",
		SenderID:    "agent-1",
		Recipient:   "user:alice",
		RecipientID: "user-1",
		Msg:         "plain message",
		Type:        "instruction",
		CreatedAt:   now,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/"+msgWithAttsID:
			_ = json.NewEncoder(w).Encode(msgWithAtts)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/"+msgWithoutAttsID:
			_ = json.NewEncoder(w).Encode(msgWithoutAtts)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_PROJECT_ID", "proj-1")
	t.Setenv("SCION_AUTH_TOKEN", "test-user-token")

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectDir := filepath.Join(tmpHome, "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	projectPath = projectDir

	execGet := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		t.Cleanup(func() {
			resetCommandFlags(t, messageGetCmd)
			outputJSONFlag = false
			outputFormat = ""
		})
		outputJSONFlag = false
		outputFormat = ""
		var buf bytes.Buffer
		rootCmd.SetArgs(append([]string{"message", "get"}, args...))
		rootCmd.SetOut(&buf)
		rootCmd.SetErr(&buf)
		defer func() {
			rootCmd.SetArgs(nil)
			rootCmd.SetOut(nil)
			rootCmd.SetErr(nil)
		}()
		var execErr error
		stdout := captureStdout(t, func() {
			execErr = rootCmd.Execute()
		})
		return stdout + buf.String(), execErr
	}

	t.Run("human_output_with_attachments", func(t *testing.T) {
		out, err := execGet(t, msgWithAttsID)
		require.NoError(t, err)
		assert.Contains(t, out, msgWithAttsID)
		assert.Contains(t, out, "see attached report")
		assert.Contains(t, out, "Attachment: report.txt (2.0 KiB, text/plain) scion://attachment/"+att1ID)
		assert.Contains(t, out, "Attachment: notes.md (512 bytes, text/markdown)\n")
		assert.NotContains(t, out, "scion://attachment/"+att2ID, "legacy attachment must not render a scion://attachment/ ref")
	})

	t.Run("json_output_with_attachments", func(t *testing.T) {
		out, err := execGet(t, msgWithAttsID, "--json")
		require.NoError(t, err)

		var got store.Message
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, msgWithAttsID, got.ID)
		require.Len(t, got.Attachments, 2)
		assert.Equal(t, att1ID, got.Attachments[0].ID)
		assert.Equal(t, "report.txt", got.Attachments[0].Name)
		assert.Equal(t, int64(2048), got.Attachments[0].Size)
		assert.Equal(t, "text/plain", got.Attachments[0].ContentType)
		assert.Equal(t, "abcdef0123456789", got.Attachments[0].SHA256)
		assert.Equal(t, artifacts.FormatAttachmentRef(att1ID), got.Attachments[0].Ref)
		assert.Equal(t, att2ID, got.Attachments[1].ID)
		assert.Equal(t, "notes.md", got.Attachments[1].Name)
		assert.Equal(t, int64(512), got.Attachments[1].Size)
		assert.Equal(t, "text/markdown", got.Attachments[1].ContentType)
		assert.Empty(t, got.Attachments[1].SHA256)
		assert.Empty(t, got.Attachments[1].Ref)

		var raw struct {
			Attachments []map[string]any `json:"attachments"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &raw))
		require.Len(t, raw.Attachments, 2)
		_, hasLegacySHA := raw.Attachments[1]["sha256"]
		_, hasLegacyRef := raw.Attachments[1]["ref"]
		assert.False(t, hasLegacySHA, "legacy attachment should omit sha256 in JSON")
		assert.False(t, hasLegacyRef, "legacy attachment should omit ref in JSON")
	})

	t.Run("human_output_without_attachments", func(t *testing.T) {
		out, err := execGet(t, msgWithoutAttsID)
		require.NoError(t, err)
		assert.Contains(t, out, msgWithoutAttsID)
		assert.Contains(t, out, "plain message")
		assert.NotContains(t, out, "Attachment:")
	})

	t.Run("json_output_without_attachments", func(t *testing.T) {
		out, err := execGet(t, msgWithoutAttsID, "--json")
		require.NoError(t, err)

		var raw map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &raw))
		assert.Equal(t, msgWithoutAttsID, raw["id"])
		_, hasAttachments := raw["attachments"]
		assert.False(t, hasAttachments, "attachments key should be omitted when empty")
	})
}
