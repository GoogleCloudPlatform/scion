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
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationBulk_DryRunPreviewTableAndNoMutation(t *testing.T) {
	clitime.SetZone(time.UTC)
	t.Cleanup(func() { clitime.SetZone(nil) })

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
				{
					ConversationID: "conv-2",
					Kind:           "group",
					Key:            "t-last",
					DisplayName:    "general",
					LastActivityAt: cutoff.Add(-24 * time.Hour),
					Status:         "skipped",
					Reason:         strPtr("last_thread"),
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

	err = executeConversationBulk(context.Background(), cmd, client, false, "delete", conversationBulkFlags{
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
	assert.Contains(t, table, "STATUS")
	assert.Contains(t, table, "build-bot")
	assert.Contains(t, table, "2026-08-01")
	assert.Contains(t, table, "would_delete")
	assert.Contains(t, table, "skipped (last_thread)")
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

		err = executeConversationBulk(context.Background(), cmd, client, false, action, conversationBulkFlags{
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

func TestConversationBulk_TTYPromptCountsOnlyActionableAndPagedDedupe(t *testing.T) {
	cutoff := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	projID := uuid.NewString()
	var requests []hubclient.BulkLifecycleRequest
	execPage := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projID {
			_ = json.NewEncoder(w).Encode(hubclient.Project{ID: projID, Slug: "proj-1", Name: "Proj One"})
			return
		}
		var req hubclient.BulkLifecycleRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests = append(requests, req)

		if req.DryRun == nil || *req.DryRun {
			_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
				DryRun:         true,
				Action:         req.Action,
				InactiveBefore: cutoff,
				Items: []hubclient.BulkLifecycleItem{
					{ConversationID: "c1", Kind: "group", Key: "t1", DisplayName: "old-1", LastActivityAt: cutoff.Add(-48 * time.Hour), Status: "would_delete"},
					{ConversationID: "c3", Kind: "group", Key: "t3", DisplayName: "general", LastActivityAt: cutoff.Add(-12 * time.Hour), Status: "skipped", Reason: strPtr("last_thread")},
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
					// Persistent skip that will reappear on page 2.
					{ConversationID: "c3", Kind: "group", Key: "t3", DisplayName: "general", LastActivityAt: cutoff.Add(-12 * time.Hour), Status: "skipped", Reason: strPtr("last_thread")},
				},
				Truncated: true,
			})
			return
		}
		// Page 2 returns c3 again with 0 mutations and truncated still true.
		_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
			DryRun:         false,
			Action:         req.Action,
			InactiveBefore: cutoff,
			Items: []hubclient.BulkLifecycleItem{
				{ConversationID: "c3", Kind: "group", Key: "t3", DisplayName: "general", LastActivityAt: cutoff.Add(-12 * time.Hour), Status: "skipped", Reason: strPtr("last_thread")},
			},
			Truncated: true,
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

	// 1. Decline ("n") cancels after preview; prompt counts only the 1 would_delete item (not the skipped item).
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader("n\n"))

	err = executeConversationBulk(context.Background(), cmd, client, false, "delete", conversationBulkFlags{
		inactiveDays:    30,
		kind:            "group",
		project:         projID,
		excludeArchived: true,
		limit:           2,
	})
	require.NoError(t, err)
	assert.Contains(t, errOut.String(), "Delete 1+ conversations? [y/N]:")
	assert.Contains(t, errOut.String(), "Cancelled.")
	assert.Equal(t, 0, execPage)

	// 2. Confirm ("y") executes with preview's inactiveBefore, deduplicates c3 across pages,
	// and prints remainder notice when loop stops with truncated still true.
	requests = nil
	out.Reset()
	errOut.Reset()
	cmd.SetIn(strings.NewReader("y\n"))

	err = executeConversationBulk(context.Background(), cmd, client, false, "delete", conversationBulkFlags{
		inactiveDays:    30,
		kind:            "group",
		project:         projID,
		excludeArchived: true,
		limit:           2,
	})
	require.NoError(t, err)
	require.Len(t, requests, 3, "1 preview + 2 execute pages")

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
	assert.Contains(t, out.String(), "Skipped: 1 (last_thread: 1)", "c3 must be deduplicated, not counted twice")
	assert.Contains(t, out.String(), "More candidates remain")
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

	err = executeConversationBulk(context.Background(), cmd, client, false, "archive", conversationBulkFlags{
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

func TestConversationBulk_FlagValidationAndErrorDiscrimination(t *testing.T) {
	calls := 0
	missingProjID := uuid.NewString()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+missingProjID {
			// Pretend project resolution passed (e.g. UAT without project:read) so bulk route itself returns Project not found.
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"forbidden"}}`))
			return
		}
		var req hubclient.BulkLifecycleRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.WriteHeader(http.StatusNotFound)
		if req.ProjectID == missingProjID {
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Project not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Conversation not found"}}`))
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	// Huge inactiveDays rejected locally before calling hub.
	for _, days := range []int{0, 36501, 106752} {
		err = executeConversationBulk(context.Background(), cmd, client, false, "archive", conversationBulkFlags{
			inactiveDays: days,
			kind:         "direct",
			peerKind:     "agent",
			dryRun:       true,
			limit:        100,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "between 1 and 36500")
	}
	assert.Equal(t, 0, calls, "invalid inactiveDays must fail before calling hub")

	// Experiment off ("Conversation not found") -> helpful experiment message.
	err = executeConversationBulk(context.Background(), cmd, client, false, "archive", conversationBulkFlags{
		inactiveDays: 36500, // max valid boundary reaches hub
		kind:         "direct",
		peerKind:     "agent",
		dryRun:       true,
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "experiment hub.conversation_lifecycle")

	// Unknown project ("Project not found") -> project-not-found message, NOT experiment-off message.
	err = executeConversationBulk(context.Background(), cmd, client, false, "archive", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "group",
		project:      missingProjID,
		dryRun:       true,
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `project "`+missingProjID+`" not found`)
	assert.NotContains(t, err.Error(), "experiment hub.conversation_lifecycle")

	// Group without explicit --project fails locally (no silent fallback).
	err = executeConversationBulk(context.Background(), cmd, client, false, "delete", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "group",
		limit:        100,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires an explicit --project/-g")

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

func TestConversationBulk_YesStillPrintsPreviewTable(t *testing.T) {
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
				Items: []hubclient.BulkLifecycleItem{
					{
						ConversationID: "c1",
						Kind:           "direct",
						Key:            "dm:agent:a1:user:u1",
						Peer:           &hubclient.ConversationPeer{Kind: "agent", ID: "a1", Name: "preview-bot"},
						LastActivityAt: cutoff.Add(-24 * time.Hour),
						Status:         "would_archive",
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
			DryRun:         false,
			Action:         req.Action,
			InactiveBefore: cutoff,
			Items: []hubclient.BulkLifecycleItem{
				{
					ConversationID: "c1",
					Kind:           "direct",
					Key:            "dm:agent:a1:user:u1",
					Peer:           &hubclient.ConversationPeer{Kind: "agent", ID: "a1", Name: "preview-bot"},
					LastActivityAt: cutoff.Add(-24 * time.Hour),
					Status:         "archived",
				},
			},
		})
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFmt := outputFormat
	t.Cleanup(func() { outputFormat = origFmt })

	// 1. Text mode with --yes prints preview table AND summary without prompting.
	outputFormat = ""
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	err = executeConversationBulk(context.Background(), cmd, client, false, "archive", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "direct",
		peerKind:     "agent",
		yes:          true,
		limit:        100,
	})
	require.NoError(t, err)
	assert.Contains(t, out.String(), "KIND")
	assert.Contains(t, out.String(), "STATUS")
	assert.Contains(t, out.String(), "preview-bot")
	assert.Contains(t, out.String(), "would_archive")
	assert.Contains(t, out.String(), "Archived: 1")
	assert.NotContains(t, errOut.String(), "[y/N]")

	// 2. JSON mode with --yes keeps stdout pure JSON.
	outputFormat = "json"
	out.Reset()
	errOut.Reset()
	err = executeConversationBulk(context.Background(), cmd, client, false, "archive", conversationBulkFlags{
		inactiveDays: 30,
		kind:         "direct",
		peerKind:     "agent",
		yes:          true,
		limit:        100,
	})
	require.NoError(t, err)
	var decoded hubclient.BulkLifecycleResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.False(t, decoded.DryRun)
	require.Len(t, decoded.Items, 1)
	assert.Equal(t, "archived", decoded.Items[0].Status)
}

// TestConversationBulk_RootCmdWithScionUseContextAndProjectResolution runs
// through rootCmd.Execute() with a `scion use` context project configured
// outside any directory project and verifies:
//   - default direct bulk ignores the `scion use` context project;
//   - `--kind group` without `-g` is refused (does not use context project);
//   - `-g <slug>`, `-g <name>`, and `-g <uuid>` all resolve to the Hub project UUID;
//   - `<ref> -g X` still runs as a single-ref operation.
func TestConversationBulk_RootCmdWithScionUseContextAndProjectResolution(t *testing.T) {
	assert.Nil(t, conversationDeleteCmd.LocalFlags().Lookup("project"), "delete must inherit root --project/-g")
	assert.Nil(t, conversationArchiveCmd.LocalFlags().Lookup("project"), "archive must inherit root --project/-g")

	tmpHome := t.TempDir()
	workDir := t.TempDir() // outside any .scion project directory
	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_DEV_TOKEN", "test-dev-token")
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_PROJECT", "")
	t.Setenv("SCION_PROJECT_ID", "")
	t.Setenv("SCION_HUB_PROJECT_ID", "")
	t.Setenv("SCION_AGENT_NAME", "")

	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	contextProjID := uuid.NewString()
	targetProjID := uuid.NewString()
	singleConvID := uuid.NewString()
	cutoff := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)

	var lastBulkReq hubclient.BulkLifecycleRequest
	var bulkCalls int
	var singleArchiveCalls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+targetProjID:
			_ = json.NewEncoder(w).Encode(hubclient.Project{
				ID:   targetProjID,
				Slug: "alpha-proj",
				Name: "Alpha Project",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			q := r.URL.Query()
			if q.Get("slug") == "alpha-proj" || q.Get("name") == "Alpha Project" {
				_ = json.NewEncoder(w).Encode(hubclient.ListProjectsResponse{
					Projects: []hubclient.Project{{ID: targetProjID, Slug: "alpha-proj", Name: "Alpha Project"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(hubclient.ListProjectsResponse{Projects: []hubclient.Project{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/conversations/bulk":
			bulkCalls++
			lastBulkReq = hubclient.BulkLifecycleRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastBulkReq))
			_ = json.NewEncoder(w).Encode(hubclient.BulkLifecycleResponse{
				DryRun:         true,
				Action:         lastBulkReq.Action,
				InactiveBefore: cutoff,
				Items:          []hubclient.BulkLifecycleItem{},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/conversations/"+singleConvID+"/archive":
			singleArchiveCalls++
			now := time.Now().UTC().Truncate(time.Second)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversation": hubclient.ConversationDetail{
					Conversation: store.Conversation{
						ID:         singleConvID,
						Kind:       "direct",
						Surface:    "native",
						ArchivedAt: &now,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	// Seed a `scion use` CLI context pointing at srv.URL + contextProjID.
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		if err := c.AddHub("local", srv.URL); err != nil {
			return err
		}
		c.CurrentHub = "local"
		return c.SelectProject("local", config.KnownProject{
			ID:   contextProjID,
			Slug: "context-proj",
			Name: "Context Project",
		}, time.Now())
	}))

	// Save & restore global CLI flags touched by rootCmd.Execute().
	origProjectPath := projectPath
	origProjectSource := projectSource
	origHubEndpoint := hubEndpoint
	origHubSource := hubSource
	origOutputFormat := outputFormat
	origArchiveBulk := convArchiveBulk
	origArchiveYes := convArchiveYes
	origArchiveJSON := convArchiveJSON
	resetFlags := func() {
		projectPath = ""
		projectSource = ""
		hubEndpoint = ""
		hubSource = ""
		outputFormat = ""
		convArchiveBulk = conversationBulkFlags{kind: "direct", peerKind: "agent", limit: 100}
		convArchiveYes = false
		convArchiveJSON = false
		for _, name := range []string{"project", "hub", "format"} {
			if f := rootCmd.PersistentFlags().Lookup(name); f != nil {
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			}
		}
		for _, name := range []string{"inactive-days", "kind", "peer-kind", "dry-run", "limit", "yes", "json"} {
			if f := conversationArchiveCmd.Flags().Lookup(name); f != nil {
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			}
		}
	}
	t.Cleanup(func() {
		resetFlags()
		projectPath = origProjectPath
		projectSource = origProjectSource
		hubEndpoint = origHubEndpoint
		hubSource = origHubSource
		outputFormat = origOutputFormat
		convArchiveBulk = origArchiveBulk
		convArchiveYes = origArchiveYes
		convArchiveJSON = origArchiveJSON
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})

	runRoot := func(args ...string) (string, string, error) {
		resetFlags()
		var out, errOut bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetErr(&errOut)
		rootCmd.SetArgs(args)
		err := rootCmd.Execute()
		return out.String(), errOut.String(), err
	}

	// 1. Default direct bulk dry-run succeeds with `scion use` context active and sends projectId == "".
	bulkCalls = 0
	_, _, err = runRoot("conversation", "archive", "--inactive-days", "30", "--dry-run")
	require.NoError(t, err)
	assert.Equal(t, 1, bulkCalls)
	assert.Empty(t, lastBulkReq.ProjectID, "direct bulk must ignore scion use context project")

	// 2. `--kind group` without `-g` is refused even though `scion use` context project is set.
	bulkCalls = 0
	_, _, err = runRoot("conversation", "archive", "--inactive-days", "30", "--kind", "group", "--dry-run")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires an explicit --project/-g")
	assert.Equal(t, 0, bulkCalls)

	// 3. `-g <slug>`, `-g <name>`, and `-g <uuid>` all resolve to targetProjID.
	for _, ref := range []string{"alpha-proj", "Alpha Project", targetProjID} {
		bulkCalls = 0
		_, _, err = runRoot("conversation", "archive", "--inactive-days", "30", "--kind", "group", "-g", ref, "--dry-run")
		require.NoError(t, err, "ref=%q", ref)
		assert.Equal(t, 1, bulkCalls, "ref=%q", ref)
		assert.Equal(t, targetProjID, lastBulkReq.ProjectID, "ref=%q must resolve to UUID", ref)
	}

	// 4. Single-ref `<ref> -g alpha-proj` still runs as a single-ref operation.
	singleArchiveCalls = 0
	_, _, err = runRoot("conversation", "archive", "conv:"+singleConvID, "-g", "alpha-proj")
	require.NoError(t, err)
	assert.Equal(t, 1, singleArchiveCalls)
}
