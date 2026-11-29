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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationBulk_DryRunPreviewTableAndNoMutation(t *testing.T) {
	cutoff := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	archivedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	var requests []hubclient.BulkLifecycleRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/conversations/bulk", r.URL.Path)
		var req hubclient.BulkLifecycleRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests = append(requests, req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
			DryRun:         true,
			Action:         req.Action,
			InactiveBefore: cutoff,
			Items: []hubclient.BulkLifecycleItem{
				{
					ConversationID: "conv-1",
					Kind:           "direct",
					Key:            "dm:agent:a1:user:u1",
					Peer:           &hubclient.ConversationPeer{Kind: "agent", ID: "a1", Name: "build-bot"},
					LastActivityAt: cutoff.Add(-48 * time.Hour),
					ArchivedAt:     &archivedAt,
					Status:         "would_delete",
				},
			},
			Truncated: false,
		})
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = origFmt })

	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	err = executeConversationBulk(context.Background(), cmd, client, "", "delete", conversationBulkFlags{
		inactiveDays: 90,
		kind:         "direct",
		peerKind:     "agent",
		dryRun:       true,
		limit:        100,
	})
	require.NoError(t, err)
	require.Len(t, requests, 1, "dry-run must issue only the preview request")
	require.NotNil(t, requests[0].DryRun)
	assert.True(t, *requests[0].DryRun)
	require.NotNil(t, requests[0].IncludeArchived)
	assert.True(t, *requests[0].IncludeArchived, "delete bulk defaults to includeArchived=true")

	table := out.String()
	assert.Contains(t, table, "KIND")
	assert.Contains(t, table, "PEER/THREAD")
	assert.Contains(t, table, "LAST ACTIVITY")
	assert.Contains(t, table, "ARCHIVED")
	assert.Contains(t, table, "build-bot")
	assert.Contains(t, table, "2026-08-01")
}

func TestConversationBulk_NonTTYRequiresYesForArchiveAndDelete(t *testing.T) {
	cutoff := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	execCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hubclient.BulkLifecycleRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.DryRun != nil && !*req.DryRun {
			execCalls++
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
			DryRun:         true,
			Action:         req.Action,
			InactiveBefore: cutoff,
			Items: []hubclient.BulkLifecycleItem{
				{
					ConversationID: "conv-1",
					Kind:           "direct",
					Key:            "dm:agent:a1:user:u1",
					Peer:           &hubclient.ConversationPeer{Kind: "agent", ID: "a1", Name: "bot"},
					LastActivityAt: cutoff.Add(-24 * time.Hour),
					Status:         "would_archive",
				},
			},
		})
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origTTY := conversationDeleteIsTerminal
	conversationDeleteIsTerminal = func() bool { return false }
	t.Cleanup(func() { conversationDeleteIsTerminal = origTTY })

	for _, action := range []string{"archive", "delete"} {
		cmd := &cobra.Command{}
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)

		err = executeConversationBulk(context.Background(), cmd, client, "", action, conversationBulkFlags{
			inactiveDays: 30,
			kind:         "direct",
			peerKind:     "agent",
			limit:        100,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--yes")
	}
	assert.Equal(t, 0, execCalls, "non-TTY without --yes must never execute")
}

func TestConversationBulk_TTYPromptAndPagedExecuteLoop(t *testing.T) {
	cutoff := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	var requests []hubclient.BulkLifecycleRequest
	execPage := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hubclient.BulkLifecycleRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests = append(requests, req)
		w.Header().Set("Content-Type", "application/json")

		if req.DryRun == nil || *req.DryRun {
			_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
				DryRun:         true,
				Action:         req.Action,
				InactiveBefore: cutoff,
				Items: []hubclient.BulkLifecycleItem{
					{ConversationID: "c1", Kind: "group", Key: "t1", DisplayName: "old-1", LastActivityAt: cutoff.Add(-48 * time.Hour), Status: "would_delete"},
					{ConversationID: "c2", Kind: "group", Key: "t2", DisplayName: "old-2", LastActivityAt: cutoff.Add(-24 * time.Hour), Status: "would_delete"},
				},
				Truncated: true,
			})
			return
		}

		execPage++
		if execPage == 1 {
			_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
				DryRun:         false,
				Action:         req.Action,
				InactiveBefore: cutoff,
				Items: []hubclient.BulkLifecycleItem{
					{ConversationID: "c1", Kind: "group", Key: "t1", DisplayName: "old-1", LastActivityAt: cutoff.Add(-48 * time.Hour), Status: "deleted"},
					{ConversationID: "c2", Kind: "group", Key: "t2", DisplayName: "old-2", LastActivityAt: cutoff.Add(-24 * time.Hour), Status: "skipped", Reason: strPtr("became_active")},
				},
				Truncated: true,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
			DryRun:         false,
			Action:         req.Action,
			InactiveBefore: cutoff,
			Items: []hubclient.BulkLifecycleItem{
				{ConversationID: "c3", Kind: "group", Key: "t3", DisplayName: "general", LastActivityAt: cutoff.Add(-12 * time.Hour), Status: "skipped", Reason: strPtr("last_thread")},
			},
			Truncated: false,
		})
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origTTY := conversationDeleteIsTerminal
	conversationDeleteIsTerminal = func() bool { return true }
	t.Cleanup(func() { conversationDeleteIsTerminal = origTTY })

	origFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = origFmt })

	// 1. Decline ("n") cancels after preview.
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader("n\n"))

	err = executeConversationBulk(context.Background(), cmd, client, "proj-1", "delete", conversationBulkFlags{
		inactiveDays:    30,
		kind:            "group",
		excludeArchived: true,
		limit:           2,
	})
	require.NoError(t, err)
	assert.Contains(t, errOut.String(), "Delete 2+ conversations? [y/N]:")
	assert.Contains(t, errOut.String(), "Cancelled.")
	assert.Equal(t, 0, execPage)

	// 2. Confirm ("y") executes with preview's inactiveBefore and pages until truncated=false.
	requests = nil
	out.Reset()
	errOut.Reset()
	cmd.SetIn(strings.NewReader("y\n"))

	err = executeConversationBulk(context.Background(), cmd, client, "proj-1", "delete", conversationBulkFlags{
		inactiveDays:    30,
		kind:            "group",
		excludeArchived: true,
		limit:           2,
	})
	require.NoError(t, err)
	require.Len(t, requests, 3, "1 preview + 2 execute pages")

	// Execute requests must echo preview's inactiveBefore and omit inactiveDays.
	for _, r := range requests[1:] {
		require.NotNil(t, r.DryRun)
		assert.False(t, *r.DryRun)
		assert.Nil(t, r.InactiveDays)
		require.NotNil(t, r.InactiveBefore)
		assert.True(t, r.InactiveBefore.Equal(cutoff))
		require.NotNil(t, r.IncludeArchived)
		assert.False(t, *r.IncludeArchived, "--exclude-archived must set includeArchived=false")
	}

	assert.Contains(t, out.String(), "Deleted: 1")
	assert.Contains(t, out.String(), "Skipped: 2 (became_active: 1, last_thread: 1)")
}

func TestConversationBulk_NonSkippedFailureExitsNonZero(t *testing.T) {
	cutoff := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hubclient.BulkLifecycleRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if req.DryRun == nil || *req.DryRun {
			_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
				DryRun:         true,
				Action:         req.Action,
				InactiveBefore: cutoff,
				Items:          []hubclient.BulkLifecycleItem{{ConversationID: "c1", Kind: "direct", Key: "k1", Status: "would_archive"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
			DryRun:         false,
			Action:         req.Action,
			InactiveBefore: cutoff,
			Items: []hubclient.BulkLifecycleItem{
				{ConversationID: "c1", Kind: "direct", Key: "k1", Status: "error", Reason: strPtr("internal_error")},
			},
		})
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFmt := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = origFmt })

	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	err = executeConversationBulk(context.Background(), cmd, client, "", "archive", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "direct",
		peerKind:     "agent",
		yes:          true,
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed for 1 conversation(s)")
	assert.Contains(t, out.String(), "Failed: 1")
}

func TestConversationBulk_FlagValidationAndExperimentOff(t *testing.T) {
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

	// Experiment off (404) -> helpful message.
	err = executeConversationBulk(context.Background(), cmd, client, "", "archive", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "direct",
		peerKind:     "agent",
		dryRun:       true,
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "experiment hub.conversation_lifecycle")

	// Group without project fails locally before hitting hub.
	err = executeConversationBulk(context.Background(), cmd, client, "", "delete", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "group",
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--project is required")

	// Direct with --project fails locally.
	err = executeConversationBulk(context.Background(), cmd, client, "", "delete", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "direct",
		project:      "proj-1",
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--project is only valid")

	// Mutual exclusivity of positional refs and bulk flags on Cobra commands.
	require.NoError(t, conversationDeleteCmd.Flags().Set("inactive-days", "30"))
	t.Cleanup(func() {
		_ = conversationDeleteCmd.Flags().Set("inactive-days", "0")
		conversationDeleteCmd.Flags().Lookup("inactive-days").Changed = false
	})
	err = runConversationDelete(conversationDeleteCmd, []string{"conv:00000000-0000-0000-0000-000000000001"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot combine positional")
}
