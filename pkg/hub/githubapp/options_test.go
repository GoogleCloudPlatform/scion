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

package githubapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPaginatedItemsServer(t *testing.T, wantPath string, allItems []string, includeLinkHeader bool, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "Bearer inst-tok", r.Header.Get("Authorization"))
		assert.Equal(t, wantPath, r.URL.Path)

		perPage, err := strconv.Atoi(r.URL.Query().Get("per_page"))
		require.NoError(t, err)
		require.Positive(t, perPage)
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		require.NoError(t, err)
		require.Positive(t, page)

		start := (page - 1) * perPage
		end := start + perPage
		if start > len(allItems) {
			start = len(allItems)
		}
		if end > len(allItems) {
			end = len(allItems)
		}

		items := make([]map[string]string, 0, end-start)
		for _, name := range allItems[start:end] {
			items = append(items, map[string]string{"name": name})
		}
		if includeLinkHeader && end < len(allItems) {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?per_page=%d&page=%d>; rel="next"`, r.Host, wantPath, perPage, page+1))
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
}

func TestClient_ListLabels_PaginationAndCap(t *testing.T) {
	all := make([]string, 250)
	for i := range all {
		all[i] = fmt.Sprintf("label-%03d", i)
	}
	var requests atomic.Int32
	srv := newPaginatedItemsServer(t, "/repos/acme/api/labels", all, true, &requests)
	defer srv.Close()

	client := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	vals, truncated, err := client.ListLabels(context.Background(), "inst-tok", "acme", "api")
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Len(t, vals, MaxRepoOptionValues)
	assert.Equal(t, "label-000", vals[0])
	assert.Equal(t, "label-199", vals[199])
	assert.Equal(t, int32(2), requests.Load(), "should stop at 2 pages when Link rel=next is present")
}

func TestClient_ListBranches_ExactCapWithoutLinkHeader(t *testing.T) {
	all := make([]string, MaxRepoOptionValues)
	for i := range all {
		all[i] = fmt.Sprintf("branch-%03d", i)
	}
	var requests atomic.Int32
	srv := newPaginatedItemsServer(t, "/repos/acme/api/branches", all, false, &requests)
	defer srv.Close()

	client := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	vals, truncated, err := client.ListBranches(context.Background(), "inst-tok", "acme", "api")
	require.NoError(t, err)
	assert.False(t, truncated, "exactly 200 items without Link header must not report truncated")
	assert.Len(t, vals, MaxRepoOptionValues)
	assert.Equal(t, "branch-000", vals[0])
	assert.Equal(t, "branch-199", vals[199])
	assert.Equal(t, int32(3), requests.Load(), "probes page 3 when no Link header is present")
}

func TestClient_ListBranches_OneOverCapWithoutLinkHeader(t *testing.T) {
	all := make([]string, MaxRepoOptionValues+1)
	for i := range all {
		all[i] = fmt.Sprintf("branch-%03d", i)
	}
	var requests atomic.Int32
	srv := newPaginatedItemsServer(t, "/repos/acme/api/branches", all, false, &requests)
	defer srv.Close()

	client := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	vals, truncated, err := client.ListBranches(context.Background(), "inst-tok", "acme", "api")
	require.NoError(t, err)
	assert.True(t, truncated, "201 items without Link header must report truncated")
	assert.Len(t, vals, MaxRepoOptionValues)
	assert.Equal(t, "branch-000", vals[0])
	assert.Equal(t, "branch-199", vals[199])
	assert.Equal(t, int32(3), requests.Load())
}

func TestClient_ListLabels_EndlessRepeatingPagesBoundedToMaxRequests(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/acme/api/labels?per_page=100&page=99>; rel="next"`, r.Host))
		items := make([]map[string]string, 100)
		for i := range items {
			items[i] = map[string]string{"name": "same"}
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
	defer srv.Close()

	client := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	vals, truncated, err := client.ListLabels(context.Background(), "inst-tok", "acme", "api")
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Equal(t, []string{"same"}, vals)
	assert.LessOrEqual(t, requests.Load(), int32(maxOptionsRequests), "endless repeating pages must be bounded to 3 requests")
}

func TestClient_ListLabels_ErrorOmitsUpstreamText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"SECRET_UPSTREAM_DETAILS_SHOULD_NOT_LEAK"}`))
	}))
	defer srv.Close()

	client := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	vals, truncated, err := client.ListLabels(context.Background(), "inst-tok", "acme", "api")
	require.Error(t, err)
	assert.Nil(t, vals)
	assert.False(t, truncated)
	assert.NotContains(t, err.Error(), "SECRET_UPSTREAM_DETAILS_SHOULD_NOT_LEAK")

	var apiErr *OptionsAPIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, ErrCodeOptionsForbidden, apiErr.ErrorCode)
}

func TestClient_ListBranches_OversizedBodyRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// Write more than githubSuccessBodyReadLimit bytes.
		chunk := strings.Repeat("a", 1<<20)
		for i := 0; i < 9; i++ {
			_, _ = w.Write([]byte(chunk))
		}
	}))
	defer srv.Close()

	client := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	_, _, err := client.ListBranches(context.Background(), "inst-tok", "acme", "api")
	require.Error(t, err)
	assert.ErrorIs(t, err, errResponseBodyTooLarge)
}
