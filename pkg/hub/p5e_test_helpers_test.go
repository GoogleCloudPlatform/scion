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

package hub

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// testSetLegacyMessageThreadID writes a pre-P5e legacy messages.thread_id value
// directly via SQL so upgrade/backfill tests can seed pre-P5e rows after
// store.Message.ThreadID was removed.
func testSetLegacyMessageThreadID(t testing.TB, s store.Store, msgID, threadID string) {
	t.Helper()
	dbProvider, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "store does not expose DB() *sql.DB")
	_, err := dbProvider.DB().Exec(`UPDATE messages SET thread_id = ? WHERE id = ?`, threadID, msgID)
	require.NoError(t, err)
}

// testConvIDForKey looks up the native ConversationID for a topic UUID or dm:
// key. Returns "" if no matching conversation exists.
func testConvIDForKey(t testing.TB, s store.Store, projectID, key string) string {
	t.Helper()
	if key == "" {
		return ""
	}
	ctx := context.Background()
	if strings.HasPrefix(key, "dm:") {
		if conv, err := s.GetConversationByExternalRef(ctx, "native", key); err == nil && conv != nil {
			return conv.ID
		}
		return ""
	}
	if projectID != "" {
		if conv, err := s.GetConversationByExternalRef(ctx, "native", "thread:"+projectID+":"+key); err == nil && conv != nil {
			return conv.ID
		}
	}
	return ""
}

// testEnsureConvForKey upserts a native Conversation for a topic UUID or dm:
// key and returns its ConversationID.
func testEnsureConvForKey(t testing.TB, s store.Store, projectID, key string) string {
	t.Helper()
	if key == "" {
		return ""
	}
	ctx := context.Background()
	conv := &store.Conversation{
		Surface:    "native",
		DriftState: "active",
	}
	if strings.HasPrefix(key, "dm:") {
		conv.Kind = "direct"
		conv.ExternalRef = key
	} else {
		pid := projectID
		conv.Kind = "group"
		conv.ProjectID = &pid
		conv.ExternalRef = "thread:" + projectID + ":" + key
	}
	got, err := s.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)
	return got.ID
}
