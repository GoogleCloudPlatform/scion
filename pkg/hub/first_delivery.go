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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// isFirstDeliveryForAgent reports whether delivering currentMessageID to
// agent is the first message ever delivered to that agent record, based on
// existing agent/message store state.
//
// It returns false if:
//   - agent is nil or has an empty ID,
//   - agent.LastDeliveryAt is already set (a prior delivery was recorded),
//   - the store is nil or returns an error (fail-open to normal delivery), or
//   - the earliest persisted message addressed to agent.ID is a different
//     message (ID != currentMessageID).
//
// Querying the earliest message (SortDir: "asc", Limit: 1, SkipTotalCount:
// true) uses the (recipient_id, created, id) index directly and handles:
//   - normal sends where CreateMessage runs before RenderDeliveryText,
//   - dispatch-first paths where RenderDeliveryText runs before CreateMessage,
//   - held-message redrive where multiple rows were persisted before delivery,
//   - unpersisted notices with currentMessageID == "".
func isFirstDeliveryForAgent(ctx context.Context, s store.MessageStore, agent *store.Agent, currentMessageID string) bool {
	if agent == nil || agent.ID == "" || agent.LastDeliveryAt != nil || s == nil {
		return false
	}
	res, err := s.ListMessages(ctx, store.MessageFilter{
		RecipientID: agent.ID,
	}, store.ListOptions{
		Limit:          1,
		SortDir:        "asc",
		SkipTotalCount: true,
	})
	if err != nil || res == nil {
		return false
	}
	if len(res.Items) == 0 {
		return true
	}
	return currentMessageID != "" && res.Items[0].ID == currentMessageID
}
