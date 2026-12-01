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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteMessageDeliveryStatusText(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	deliveredAt := now.Add(2 * time.Second)
	verified := true
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	err := writeMessageDeliveryStatusText(cmd, &hubclient.MessageDeliveryStatus{
		ID:             "msg-123",
		ConversationID: "conv-456",
		RecipientID:    "agent-789",
		RecipientKind:  "agent",
		DeliveryStatus: store.DeliveryStatusDelivered,
		DispatchState:  store.MessageDispatchDelivered,
		Verified:       &verified,
		AcceptedAt:     now,
		DeliveredAt:    &deliveredAt,
		Outcome: &store.DeliveryOutcome{
			Outcome:  "delivered",
			Stage:    "confirm",
			Verified: &verified,
			Verify:   "hook:prompt-submit",
			Attempts: 1,
		},
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "ID")
	assert.Contains(t, out, "msg-123")
	assert.Contains(t, out, "DELIVERY STATUS")
	assert.Contains(t, out, "delivered")
	assert.Contains(t, out, "VERIFIED")
	assert.Contains(t, out, "true")
	assert.Contains(t, out, "hook:prompt-submit")
	assert.Contains(t, out, "DELIVERED AT")
}

func TestFormatVerifiedStatus(t *testing.T) {
	assert.Equal(t, "unverified (legacy)", formatVerifiedStatus(nil, store.DeliveryStatusDelivered))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusAccepted))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusUnconfirmed))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusFailed))
	assert.Equal(t, "-", formatVerifiedStatus(nil, ""))
	tr := true
	assert.Equal(t, "true", formatVerifiedStatus(&tr, store.DeliveryStatusDelivered))
	fa := false
	assert.Equal(t, "false", formatVerifiedStatus(&fa, store.DeliveryStatusUnconfirmed))
}
