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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// ensureTestConversationForChatKey upserts a native Conversation whose
// decisionChatKeyFromConversation(kind, external_ref) equals chatKey, so
// store-level tests can populate Message.ConversationID instead of the retired
// Message.ThreadID field.
func ensureTestConversationForChatKey(t *testing.T, cs *CompositeStore, projectID, chatKey string) string {
	t.Helper()
	if chatKey == "" {
		return ""
	}
	ctx := context.Background()
	conv := &store.Conversation{
		Surface:    "native",
		DriftState: "active",
	}
	if strings.HasPrefix(chatKey, "dm:") {
		conv.Kind = "direct"
		conv.ExternalRef = chatKey
	} else {
		pid := projectID
		conv.Kind = "group"
		conv.ProjectID = &pid
		conv.ExternalRef = "thread:" + projectID + ":" + chatKey
	}
	got, err := cs.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)
	return got.ID
}
