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

package store

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestDeriveDeliveryStatus(t *testing.T) {
	cases := []struct {
		state, want string
	}{
		{MessageDispatchPending, DeliveryStatusAccepted},
		{MessageDispatchDispatched, DeliveryStatusAccepted},
		{MessageDispatchDelivering, DeliveryStatusAccepted},
		{MessageDispatchAwaitingSession, DeliveryStatusAccepted},
		{MessageDispatchDelivered, DeliveryStatusDelivered},
		{MessageDispatchPartial, DeliveryStatusUnconfirmed},
		{MessageDispatchFailed, DeliveryStatusFailed},
		{MessageDispatchNoRecipient, DeliveryStatusFailed},
		{MessageDispatchDeferred, DeliveryStatusDeferred},
		{MessageDispatchNotApplicable, DeliveryStatusNotApplicable},
		{"", ""},
		{"unknown_state", ""},
	}
	for _, c := range cases {
		if got := DeriveDeliveryStatus(c.state); got != c.want {
			t.Errorf("DeriveDeliveryStatus(%q) = %q, want %q", c.state, got, c.want)
		}
	}
}

func TestDeriveMessageDeliveryStatus(t *testing.T) {
	cases := []struct {
		msgType, state, want string
	}{
		{messages.TypeReaction, MessageDispatchNoRecipient, ""},
		{messages.TypeChat, MessageDispatchNoRecipient, DeliveryStatusFailed},
		{messages.TypeReaction, MessageDispatchFailed, DeliveryStatusFailed},
		{messages.TypeReactionNotice, MessageDispatchDelivered, DeliveryStatusDelivered},
		{messages.TypeInstruction, MessageDispatchDeferred, DeliveryStatusDeferred},
		{messages.TypeDecisionResponse, MessageDispatchNotApplicable, DeliveryStatusNotApplicable},
	}
	for _, c := range cases {
		if got := DeriveMessageDeliveryStatus(c.msgType, c.state); got != c.want {
			t.Errorf("DeriveMessageDeliveryStatus(%q, %q) = %q, want %q", c.msgType, c.state, got, c.want)
		}
	}
}
