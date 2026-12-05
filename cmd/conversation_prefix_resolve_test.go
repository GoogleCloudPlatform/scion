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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockPrefixConversation struct {
	detail  hubclient.ConversationDetail
	visible bool
}

// newPrefixMockHub serves GET /api/v1/conversations with visibility filtering,
// archived filtering, optional cursor pagination, and optional limit truncation.
func newPrefixMockHub(t *testing.T, items []mockPrefixConversation, pageSize int, useCursor bool) (*httptest.Server, *int, *[]string) {
	t.Helper()
	var reqCount int
	var gotArchivedParams []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/conversations" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}

		q := r.URL.Query()
		archivedParam := q.Get("archived")
		gotArchivedParams = append(gotArchivedParams, archivedParam)

		var visible []hubclient.ConversationDetail
		for _, item := range items {
			if !item.visible {
				continue
			}
			isArchived := item.detail.ArchivedAt != nil
			switch archivedParam {
			case "", "exclude":
				if isArchived {
					continue
				}
			case "only":
				if !isArchived {
					continue
				}
			case "include":
				// include both active and archived
			}
			visible = append(visible, item.detail)
		}

		total := len(visible)
		if useCursor && pageSize > 0 {
			offset := 0
			if c := q.Get("cursor"); c != "" {
				n, err := strconv.Atoi(strings.TrimPrefix(c, "page-"))
				require.NoError(t, err)
				offset = n
			}
			end := offset + pageSize
			nextCursor := ""
			if end < total {
				nextCursor = "page-" + strconv.Itoa(end)
			} else {
				end = total
			}
			page := visible[offset:end]
			_ = json.NewEncoder(w).Encode(hubclient.ConversationListResult{
				Conversations: page,
				Total:         total,
				Truncated:     nextCursor != "",
				Cursor:        nextCursor,
			})
			return
		}

		// Optional limit-truncation simulation without cursor.
		effLimit := 0
		if lStr := q.Get("limit"); lStr != "" {
			n, err := strconv.Atoi(lStr)
			require.NoError(t, err)
			effLimit = n
		} else if pageSize > 0 {
			effLimit = pageSize
		}

		truncated := false
		out := visible
		if effLimit > 0 && len(out) > effLimit {
			out = out[:effLimit]
			truncated = true
		}
		_ = json.NewEncoder(w).Encode(hubclient.ConversationListResult{
			Conversations: out,
			Total:         total,
			Truncated:     truncated,
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &reqCount, &gotArchivedParams
}

func TestResolveConversationRef_UniquePrefixResolves(t *testing.T) {
	const (
		targetID = "d337ef35-69ac-4782-8ec1-e0604abeb687"
		otherID  = "a1111111-2222-3333-4444-555555555555"
	)

	srv, reqCount, gotArchived := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: otherID, Kind: "group", DisplayName: "Other"}}},
		{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: targetID, Kind: "group", DisplayName: "Target"}}},
	}, 0, false)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	for _, ref := range []string{
		"conv:d337ef35",
		"d337ef35",
		"conv:D337EF35",
		"conv:d337ef35-69ac",
		"d337ef35-69ac-4782",
	} {
		t.Run(ref, func(t *testing.T) {
			var stderr bytes.Buffer
			orig := conversationResolveStderr
			conversationResolveStderr = &stderr
			t.Cleanup(func() { conversationResolveStderr = orig })

			got, err := resolveConversationRef(context.Background(), client, "proj-1", ref)
			require.NoError(t, err)
			assert.Equal(t, targetID, got)
			assert.Empty(t, stderr.String(), "active conversation should not emit archived notice")
		})
	}

	assert.Greater(t, *reqCount, 0)
	for _, p := range *gotArchived {
		assert.Equal(t, "include", p, "prefix resolution must request archived=include")
	}
}

func TestResolveConversationRef_AmbiguousPrefixListsCandidates(t *testing.T) {
	archivedAt := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	const (
		id1 = "d337ef35-1111-4000-8000-000000000001"
		id2 = "d337ef35-2222-4000-8000-000000000002"
		id3 = "d337ef35-3333-4000-8000-000000000003"
	)

	srv, _, _ := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: id2, Kind: "direct"},
			DMPeer:       &hubclient.ConversationPeer{Kind: "agent", ID: "ag-1", Name: "helper"},
		}},
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: id1, Kind: "group", DisplayName: "Design Chat"},
		}},
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: id3, Kind: "group", DisplayName: "Old Archive", ArchivedAt: &archivedAt},
		}},
	}, 0, false)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	_, err = resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "ambiguous: 3 matches")
	assert.Contains(t, msg, "conv:"+id1+` ("Design Chat")`)
	assert.Contains(t, msg, "conv:"+id2+` ("DM:helper")`)
	assert.Contains(t, msg, "conv:"+id3+` ("Old Archive", archived)`)
}

func TestResolveConversationRef_NoMatch(t *testing.T) {
	srv, _, _ := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: "11111111-2222-3333-4444-555555555555", Kind: "group", DisplayName: "Other"},
		}},
	}, 0, false)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	_, err = resolveConversationRef(context.Background(), client, "", "conv:deadbeef")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no conversation matching prefix")
}

func TestResolveConversationRef_TooShortAndNonHexRejectedWithoutHubCall(t *testing.T) {
	srv, reqCount, _ := newPrefixMockHub(t, nil, 0, false)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	cases := []struct {
		ref         string
		wantSubstrs []string
	}{
		{"conv:d337ef3", []string{"8 hex", "36-character UUID"}},
		{"d337ef3", []string{"8 hex", "36-character UUID"}},
		{"conv:d337", []string{"8 hex"}},
		{"d337", []string{"8 hex"}},
		{"conv:", []string{"36-character UUID"}},
		{"conv:zzzzzzzz", []string{"hex"}},
		{"conv:d337ef35...", []string{"hex"}},
		{"conv:1234-5678", []string{"hyphen"}},
		{"conv:d337ef3569ac", []string{"hyphen"}},
		{"not_a_valid_ref", []string{"conv:<uuid>"}},
	}

	for _, tc := range cases {
		t.Run(tc.ref, func(t *testing.T) {
			_, err := resolveConversationRef(context.Background(), client, "", tc.ref)
			require.Error(t, err)
			for _, sub := range tc.wantSubstrs {
				assert.Contains(t, err.Error(), sub)
			}
		})
	}
	assert.Equal(t, 0, *reqCount, "invalid/too-short prefixes must fail locally without calling the Hub")
}

func TestResolveConversationRef_FullUUIDUnchangedNoHubCall(t *testing.T) {
	const fullUUID = "69e36cbf-69ac-4782-8ec1-e0604abeb687"
	srv, reqCount, _ := newPrefixMockHub(t, nil, 0, false)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	gotBare, err := resolveConversationRef(context.Background(), client, "", fullUUID)
	require.NoError(t, err)
	assert.Equal(t, fullUUID, gotBare)

	gotPrefixed, err := resolveConversationRef(context.Background(), client, "", "conv:"+fullUUID)
	require.NoError(t, err)
	assert.Equal(t, fullUUID, gotPrefixed)

	assert.Equal(t, 0, *reqCount, "full UUIDs must resolve locally without calling the Hub")
}

func TestResolveConversationRef_ArchivedVisibleConversationExplained(t *testing.T) {
	archivedAt := time.Date(2026, 11, 15, 9, 30, 0, 0, time.UTC)
	const archivedID = "d337ef35-aaaa-4000-8000-000000000001"

	srv, _, _ := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:          archivedID,
				Kind:        "group",
				DisplayName: "Archived Discussion",
				ArchivedAt:  &archivedAt,
			},
		}},
	}, 0, false)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	var stderr bytes.Buffer
	orig := conversationResolveStderr
	conversationResolveStderr = &stderr
	t.Cleanup(func() { conversationResolveStderr = orig })

	got, err := resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
	require.NoError(t, err)
	assert.Equal(t, archivedID, got)
	assert.Contains(t, stderr.String(), archivedID)
	assert.Contains(t, stderr.String(), "archived")
	assert.Contains(t, stderr.String(), "--include-archived")
}

func TestResolveConversationRef_InvisibleConversationIndistinguishableFromNoMatch(t *testing.T) {
	archivedAt := time.Date(2026, 11, 15, 9, 30, 0, 0, time.UTC)
	const (
		secretID1 = "deadbeef-1111-4000-8000-000000000001"
		secretID2 = "deadbeef-2222-4000-8000-000000000002"
		visID1    = "deadbeef-3333-4000-8000-000000000003"
		visID2    = "deadbeef-4444-4000-8000-000000000004"
	)

	// 1. 0 conversations vs 2 invisible conversations must produce byte-for-byte identical errors.
	emptySrv, _, _ := newPrefixMockHub(t, nil, 0, false)
	emptyClient, err := hubclient.New(emptySrv.URL)
	require.NoError(t, err)

	hiddenSrv, _, _ := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: false, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: secretID1, Kind: "direct", DisplayName: "Top Secret DM"},
		}},
		{visible: false, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: secretID2, Kind: "group", DisplayName: "Hidden Archive", ArchivedAt: &archivedAt},
		}},
	}, 0, false)
	hiddenClient, err := hubclient.New(hiddenSrv.URL)
	require.NoError(t, err)

	var emptyStderr, hiddenStderr bytes.Buffer
	orig := conversationResolveStderr
	t.Cleanup(func() { conversationResolveStderr = orig })

	conversationResolveStderr = &emptyStderr
	_, emptyErr := resolveConversationRef(context.Background(), emptyClient, "", "conv:deadbeef")
	require.Error(t, emptyErr)

	conversationResolveStderr = &hiddenStderr
	_, hiddenErr := resolveConversationRef(context.Background(), hiddenClient, "", "conv:deadbeef")
	require.Error(t, hiddenErr)

	assert.Equal(t, emptyErr.Error(), hiddenErr.Error(), "invisible match must be byte-for-byte indistinguishable from no match")
	assert.Equal(t, emptyStderr.String(), hiddenStderr.String())
	assert.NotContains(t, hiddenErr.Error(), secretID1)
	assert.NotContains(t, hiddenErr.Error(), "Top Secret DM")
	assert.NotContains(t, hiddenErr.Error(), "Hidden Archive")

	// 2. 1 visible + 1 invisible -> resolves uniquely to the visible conversation (not ambiguous).
	oneVisSrv, _, _ := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: false, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: secretID1, Kind: "direct", DisplayName: "Top Secret DM"},
		}},
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: visID1, Kind: "group", DisplayName: "Visible One"},
		}},
	}, 0, false)
	oneVisClient, err := hubclient.New(oneVisSrv.URL)
	require.NoError(t, err)

	got, err := resolveConversationRef(context.Background(), oneVisClient, "", "conv:deadbeef")
	require.NoError(t, err)
	assert.Equal(t, visID1, got)

	// 3. 2 visible + 1 invisible -> ambiguous: 2 matches (NOT 3), and invisible candidate never appears.
	twoVisSrv, _, _ := newPrefixMockHub(t, []mockPrefixConversation{
		{visible: false, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: secretID1, Kind: "direct", DisplayName: "Top Secret DM"},
		}},
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: visID1, Kind: "group", DisplayName: "Visible One"},
		}},
		{visible: true, detail: hubclient.ConversationDetail{
			Conversation: store.Conversation{ID: visID2, Kind: "group", DisplayName: "Visible Two"},
		}},
	}, 0, false)
	twoVisClient, err := hubclient.New(twoVisSrv.URL)
	require.NoError(t, err)

	_, ambErr := resolveConversationRef(context.Background(), twoVisClient, "", "conv:deadbeef")
	require.Error(t, ambErr)
	assert.Contains(t, ambErr.Error(), "ambiguous: 2 matches")
	assert.Contains(t, ambErr.Error(), visID1)
	assert.Contains(t, ambErr.Error(), visID2)
	assert.NotContains(t, ambErr.Error(), secretID1)
	assert.NotContains(t, ambErr.Error(), "Top Secret DM")
}

func TestResolveConversationRef_PaginationAcrossPages(t *testing.T) {
	const (
		page1Other1 = "11111111-0000-4000-8000-000000000001"
		page1Other2 = "22222222-0000-4000-8000-000000000002"
		page2Match  = "d337ef35-0000-4000-8000-000000000003"
		page3Match  = "d337ef35-0000-4000-8000-000000000004"
	)

	t.Run("cursor_pagination_unique_on_page_2", func(t *testing.T) {
		srv, reqCount, _ := newPrefixMockHub(t, []mockPrefixConversation{
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page1Other1, Kind: "group"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page1Other2, Kind: "group"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page2Match, Kind: "group", DisplayName: "Page Two"}}},
		}, 2, true)
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, err := resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.NoError(t, err)
		assert.Equal(t, page2Match, got)
		assert.Equal(t, 2, *reqCount, "must fetch both pages via cursor")
	})

	t.Run("cursor_pagination_ambiguous_across_pages", func(t *testing.T) {
		srv, reqCount, _ := newPrefixMockHub(t, []mockPrefixConversation{
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page1Other1, Kind: "group"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page2Match, Kind: "group", DisplayName: "First"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page3Match, Kind: "group", DisplayName: "Second"}}},
		}, 1, true)
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		_, err = resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ambiguous: 2 matches")
		assert.Contains(t, err.Error(), page2Match)
		assert.Contains(t, err.Error(), page3Match)
		assert.Equal(t, 3, *reqCount)
	})

	t.Run("limit_truncation_fallback_without_cursor", func(t *testing.T) {
		srv, reqCount, _ := newPrefixMockHub(t, []mockPrefixConversation{
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page1Other1, Kind: "group"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page1Other2, Kind: "group"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: page2Match, Kind: "group", DisplayName: "Beyond Default Limit"}}},
		}, 2, false)
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, err := resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.NoError(t, err)
		assert.Equal(t, page2Match, got)
		assert.Equal(t, 2, *reqCount, "must re-fetch with limit=total when truncated without cursor")
	})
}

func TestResolveConversationRef_TruncatedScanFailsClosed(t *testing.T) {
	const (
		match1 = "d337ef35-0000-4000-8000-000000000001"
		match2 = "d337ef35-0000-4000-8000-000000000002"
	)

	makeNonMatching := func(n int) []mockPrefixConversation {
		out := make([]mockPrefixConversation, 0, n)
		for i := 0; i < n; i++ {
			id := "11111111-0000-4000-8000-" + strings.Repeat("0", 12-len(strconv.Itoa(i+1))) + strconv.Itoa(i+1)
			out = append(out, mockPrefixConversation{
				visible: true,
				detail:  hubclient.ConversationDetail{Conversation: store.Conversation{ID: id, Kind: "group"}},
			})
		}
		return out
	}

	t.Run("page_cap_zero_matches_stops_and_fails_closed", func(t *testing.T) {
		items := makeNonMatching(conversationPrefixScanMaxPages + 3)
		srv, reqCount, _ := newPrefixMockHub(t, items, 1, true)
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		_, err = resolveConversationRef(context.Background(), client, "", "conv:deadbeef")
		require.Error(t, err)
		assert.Equal(t, conversationPrefixScanMaxPages, *reqCount, "must stop at conversationPrefixScanMaxPages")
		assert.Contains(t, err.Error(), "not all conversations were scanned")
		assert.Contains(t, err.Error(), "full 36-character UUID")
		assert.NotContains(t, err.Error(), "no conversation matching prefix")
	})

	t.Run("page_cap_zero_matches_preserves_disclosure_rule", func(t *testing.T) {
		visibleOnly := makeNonMatching(conversationPrefixScanMaxPages + 2)
		withHidden := append([]mockPrefixConversation{
			{visible: false, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: "deadbeef-0000-4000-8000-000000000001", Kind: "direct", DisplayName: "Secret DM"}}},
		}, visibleOnly...)

		srv1, _, _ := newPrefixMockHub(t, visibleOnly, 1, true)
		c1, err := hubclient.New(srv1.URL)
		require.NoError(t, err)
		_, err1 := resolveConversationRef(context.Background(), c1, "", "conv:deadbeef")
		require.Error(t, err1)

		srv2, _, _ := newPrefixMockHub(t, withHidden, 1, true)
		c2, err := hubclient.New(srv2.URL)
		require.NoError(t, err)
		_, err2 := resolveConversationRef(context.Background(), c2, "", "conv:deadbeef")
		require.Error(t, err2)

		assert.Equal(t, err1.Error(), err2.Error(), "truncated 0-match error must be byte-for-byte identical with invisible conversations present")
		assert.NotContains(t, err2.Error(), "Secret DM")
	})

	t.Run("page_cap_single_match_fails_closed", func(t *testing.T) {
		items := append([]mockPrefixConversation{
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: match1, Kind: "group", DisplayName: "First Match"}}},
		}, makeNonMatching(conversationPrefixScanMaxPages+2)...)
		srv, reqCount, _ := newPrefixMockHub(t, items, 1, true)
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, err := resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.Error(t, err)
		assert.Empty(t, got)
		assert.Equal(t, conversationPrefixScanMaxPages, *reqCount)
		assert.Contains(t, err.Error(), "not all conversations were scanned")
		assert.Contains(t, err.Error(), "full 36-character UUID")
		assert.Contains(t, err.Error(), "conv:"+match1)
	})

	t.Run("repeated_cursor_single_match_fails_closed", func(t *testing.T) {
		var reqCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ConversationListResult{
				Conversations: []hubclient.ConversationDetail{
					{Conversation: store.Conversation{ID: match1, Kind: "group", DisplayName: "Looping Match"}},
				},
				Total:     10,
				Truncated: true,
				Cursor:    "stuck-cursor",
			})
		}))
		t.Cleanup(srv.Close)

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, err := resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.Error(t, err)
		assert.Empty(t, got)
		assert.Equal(t, 2, reqCount, "must stop on first repeated cursor")
		assert.Contains(t, err.Error(), "not all conversations were scanned")
		assert.Contains(t, err.Error(), "full 36-character UUID")
	})

	t.Run("server_limit_cap_truncation_single_match_fails_closed", func(t *testing.T) {
		var reqCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount++
			w.Header().Set("Content-Type", "application/json")
			// Server caps returned items to 2 even when limit=10 is requested.
			_ = json.NewEncoder(w).Encode(hubclient.ConversationListResult{
				Conversations: []hubclient.ConversationDetail{
					{Conversation: store.Conversation{ID: match1, Kind: "group", DisplayName: "Capped Match"}},
					{Conversation: store.Conversation{ID: "11111111-0000-4000-8000-000000000001", Kind: "group"}},
				},
				Total:     10,
				Truncated: true,
			})
		}))
		t.Cleanup(srv.Close)

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, err := resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.Error(t, err)
		assert.Empty(t, got)
		assert.Equal(t, 2, reqCount, "retries once with limit=total then stops as truncated")
		assert.Contains(t, err.Error(), "not all conversations were scanned")
		assert.Contains(t, err.Error(), "full 36-character UUID")
	})

	t.Run("truncated_scan_with_multiple_matches_reports_at_least_N", func(t *testing.T) {
		items := append([]mockPrefixConversation{
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: match1, Kind: "group", DisplayName: "One"}}},
			{visible: true, detail: hubclient.ConversationDetail{Conversation: store.Conversation{ID: match2, Kind: "group", DisplayName: "Two"}}},
		}, makeNonMatching(conversationPrefixScanMaxPages+2)...)
		srv, reqCount, _ := newPrefixMockHub(t, items, 1, true)
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		_, err = resolveConversationRef(context.Background(), client, "", "conv:d337ef35")
		require.Error(t, err)
		assert.Equal(t, conversationPrefixScanMaxPages, *reqCount)
		assert.Contains(t, err.Error(), "ambiguous: at least 2 matches")
		assert.Contains(t, err.Error(), "not all conversations were scanned")
		assert.Contains(t, err.Error(), match1)
		assert.Contains(t, err.Error(), match2)
	})

	t.Run("mutating_delete_never_acts_on_truncated_single_match", func(t *testing.T) {
		orig := saveConversationListTestState()
		defer orig.restore()
		origDeleteYes := convDeleteYes
		origDeleteJSON := convDeleteJSON
		defer func() {
			convDeleteYes = origDeleteYes
			convDeleteJSON = origDeleteJSON
		}()
		convDeleteYes = true
		convDeleteJSON = false

		deleteCalled := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete {
				deleteCalled = true
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = json.NewEncoder(w).Encode(hubclient.ConversationListResult{
				Conversations: []hubclient.ConversationDetail{
					{Conversation: store.Conversation{ID: match1, Kind: "group", DisplayName: "Do Not Delete"}},
				},
				Total:     10,
				Truncated: true,
			})
		}))
		defer srv.Close()

		isolateHubEnvForTest(t, srv.URL, "proj-9590")
		t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		projectPath = setupProjectWithoutHubEnabled(t, tmpHome)

		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := runConversationDelete(cmd, []string{"conv:d337ef35"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not all conversations were scanned")
		assert.False(t, deleteCalled, "delete must never act on a match from a truncated prefix scan")
	})
}

func TestConversationGetMessage_TruncatedMessageIDHint(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	const convID = "55555555-5555-5555-5555-555555555555"

	t.Run("missing_message_shows_truncated_id_hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "Message not found"},
			})
		}))
		defer srv.Close()

		isolateHubEnvForTest(t, srv.URL, "proj-9590")
		t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		projectPath = setupProjectWithoutHubEnabled(t, tmpHome)

		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := runConversationGetMessage(cmd, []string{convID, "a1b2c3d4"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "full 36-character message ID is required")
	})

	t.Run("missing_conversation_omits_truncated_message_id_hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "Conversation not found"},
			})
		}))
		defer srv.Close()

		isolateHubEnvForTest(t, srv.URL, "proj-9590")
		t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		projectPath = setupProjectWithoutHubEnabled(t, tmpHome)

		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := runConversationGetMessage(cmd, []string{convID, "a1b2c3d4"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "full 36-character message ID is required")
		assert.Contains(t, err.Error(), "Conversation not found")
	})
}

func TestConversationRead_ForbiddenExplainsNotParticipantAndUserEmail(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	const convID = "55555555-5555-5555-5555-555555555555"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": "forbidden", "message": "access denied"},
		})
	}))
	defer srv.Close()

	isolateHubEnvForTest(t, srv.URL, "proj-9590")
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupProjectWithoutHubEnabled(t, tmpHome)

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())

	err := runConversationGet(cmd, []string{convID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a participant")
	assert.Contains(t, err.Error(), "user:<email>")

	err = runConversationMessages(cmd, []string{convID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a participant")
	assert.Contains(t, err.Error(), "user:<email>")
}
