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

package agentcontrol

import (
	"errors"
	"testing"
)

func TestDeliverRequest_InterruptOnlyValidation(t *testing.T) {
	validReq := func() *DeliverRequest {
		return &DeliverRequest{
			V:                 DeliverVersion,
			DeliveryID:        "int-1",
			BrokerID:          "broker-1",
			Op:                OpInterruptOnly,
			InterruptKeys:     []string{"Escape", "C-c"},
			DeadlineMS:        5000,
			NotAfterUnixMS:    1700000000000,
			CancelStatusRelay: true,
		}
	}

	if err := validReq().Validate(); err != nil {
		t.Fatalf("valid OpInterruptOnly request failed Validate: %v", err)
	}
	if err := validReq().ValidateFromBroker(); err != nil {
		t.Fatalf("valid OpInterruptOnly request failed ValidateFromBroker: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*DeliverRequest)
		field  string
	}{
		{
			name:   "rejects message_ids",
			mutate: func(r *DeliverRequest) { r.MessageIDs = []string{"msg-1"} },
			field:  FieldMessageIDs,
		},
		{
			name:   "rejects text",
			mutate: func(r *DeliverRequest) { s := "hi"; r.Text = &s },
			field:  FieldText,
		},
		{
			name:   "rejects submit_keys",
			mutate: func(r *DeliverRequest) { r.SubmitKeys = []string{"Enter"} },
			field:  FieldSubmitKeys,
		},
		{
			name:   "rejects empty interrupt_keys",
			mutate: func(r *DeliverRequest) { r.InterruptKeys = nil },
			field:  FieldInterruptKeys,
		},
		{
			name:   "rejects disallowed interrupt key",
			mutate: func(r *DeliverRequest) { r.InterruptKeys = []string{"rm -rf /"} },
			field:  FieldInterruptKeys,
		},
		{
			name:   "rejects extra_submits",
			mutate: func(r *DeliverRequest) { r.ExtraSubmits = &ExtraSubmits{Count: 1, DelayMS: 100} },
			field:  FieldExtraSubmits,
		},
		{
			name:   "rejects ready",
			mutate: func(r *DeliverRequest) { r.Ready = &ReadySpec{Strategy: "delay", SettleMS: 100} },
			field:  FieldReady,
		},
		{
			name: "rejects cancel_status_relay on paste op",
			mutate: func(r *DeliverRequest) {
				r.Op = OpPaste
				r.MessageIDs = []string{"msg-1"}
				s := "hello"
				r.Text = &s
				r.InterruptKeys = nil
				r.SubmitKeys = []string{"Enter"}
				r.CancelStatusRelay = true
			},
			field: FieldCancelStatusRelay,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validReq()
			tc.mutate(r)
			err := r.Validate()
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("got err %v, want *FieldError(%s)", err, tc.field)
			}
			if fe.Field != tc.field {
				t.Fatalf("FieldError.Field = %q, want %q", fe.Field, tc.field)
			}
		})
	}
}
