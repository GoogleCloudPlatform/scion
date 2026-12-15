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

//go:build !no_sqlite

package entadapter

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Runs on SQLite by default and on Postgres when built with -tags integration
// and SCION_TEST_POSTGRES_URL set (enttest.NewClient).
func TestListUsers_NameSortCoalescesEmailAndIsCaseInsensitive(t *testing.T) {
	ctx := context.Background()
	cs := newFixtureTestStore(t)

	create := func(id, email, displayName, status string) string {
		t.Helper()
		u := &store.User{
			ID:          id,
			Email:       email,
			DisplayName: displayName,
			Role:        store.UserRoleMember,
			Status:      status,
		}
		require.NoError(t, cs.CreateUser(ctx, u))
		return u.ID
	}

	// Fixed UUIDs so tie-break order (id ASC) is deterministic and verifiable.
	idTieLow := "00000000-0000-4000-8000-000000000001"
	idTieHigh := "00000000-0000-4000-8000-000000000002"

	// Mixed case display names, empty/whitespace display names (falling back to
	// email), and a case-insensitive tie.
	aliceLower := create(idTieLow, "z-lower@example.com", "alice", store.UserStatusActive)
	aliceUpper := create(idTieHigh, "a-upper@example.com", "Alice", store.UserStatusActive)
	bobEmailOnly := create(uuid.NewString(), "bob@example.com", "", store.UserStatusInvited)
	charlieSpace := create(uuid.NewString(), "charlie@example.com", "   ", store.UserStatusActive)
	daveUpper := create(uuid.NewString(), "z-dave@example.com", "Dave", store.UserStatusActive)
	zebraLower := create(uuid.NewString(), "a-zebra@example.com", "zebra", store.UserStatusActive)

	wantAsc := []string{aliceLower, aliceUpper, bobEmailOnly, charlieSpace, daveUpper, zebraLower}
	// Under DESC, primary sort key reverses, while the deterministic id ASC
	// tie-breaker keeps idTieLow before idTieHigh.
	wantDesc := []string{zebraLower, daveUpper, charlieSpace, bobEmailOnly, aliceLower, aliceUpper}

	ids := func(dir string) []string {
		t.Helper()
		res, err := cs.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
			SortBy:  "name",
			SortDir: dir,
			Limit:   50,
		})
		require.NoError(t, err)
		out := make([]string, 0, len(res.Items))
		for _, u := range res.Items {
			out = append(out, u.ID)
		}
		return out
	}

	require.Equal(t, wantAsc, ids("asc"), "asc order should sort coalesced display_name/email case-insensitively")
	require.Equal(t, wantAsc, ids(""), "default name sort direction should be asc")
	require.Equal(t, wantDesc, ids("desc"), "desc order should reverse coalesced name key with deterministic id tie-break")

	// Verify offset pagination walks the exact same order without duplicates or gaps.
	for _, tc := range []struct {
		dir  string
		want []string
	}{
		{dir: "asc", want: wantAsc},
		{dir: "desc", want: wantDesc},
	} {
		var collected []string
		cursor := ""
		for {
			page, err := cs.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
				SortBy:  "name",
				SortDir: tc.dir,
				Limit:   2,
				Cursor:  cursor,
			})
			require.NoError(t, err)
			require.Equal(t, len(tc.want), page.TotalCount)
			for _, u := range page.Items {
				collected = append(collected, u.ID)
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		require.Equal(t, tc.want, collected, "paginated walk for dir=%s must match unpaginated order", tc.dir)
	}
}
