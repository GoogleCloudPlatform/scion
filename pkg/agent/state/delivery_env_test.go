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

package state

import (
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestDeliverySpecEnv_RoundTrip(t *testing.T) {
	cases := []struct {
		name string
		spec api.DeliverySpec
	}{
		{
			name: "claude verify hook",
			spec: api.DeliverySpec{
				SubmitKeys:       []string{"Enter"},
				ExtraSubmits:     2,
				ExtraSubmitDelay: 300 * time.Millisecond,
				Verify:           DeliveryVerifyHook,
				VerifyEvents:     []string{DeliveryVerifyEventPromptSubmit},
				VerifyTimeout:    10 * time.Second,
				Retries:          1,
			},
		},
		{
			name: "verify none with custom submits",
			spec: api.DeliverySpec{
				SubmitKeys:       []string{"Enter", "C-m"},
				ExtraSubmits:     1,
				ExtraSubmitDelay: 500 * time.Millisecond,
				Verify:           DeliveryVerifyNone,
				VerifyTimeout:    10 * time.Second,
				Retries:          0,
			},
		},
		{
			name: "disabled harness",
			spec: api.DeliverySpec{
				Disabled:      true,
				Verify:        DeliveryVerifyNone,
				VerifyTimeout: DefaultDeliveryVerifyTimeout,
			},
		},
		{
			name: "verify hook with model-start and max retries",
			spec: api.DeliverySpec{
				SubmitKeys:       []string{"Enter"},
				ExtraSubmits:     0,
				ExtraSubmitDelay: 0,
				Verify:           DeliveryVerifyHook,
				VerifyEvents:     []string{DeliveryVerifyEventPromptSubmit, DeliveryVerifyEventModelStart},
				VerifyTimeout:    MaxDeliveryVerifyTimeout,
				Retries:          MaxDeliveryRetries,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded := FormatDeliverySpecEnv(tc.spec)
			if encoded == "" {
				t.Fatal("FormatDeliverySpecEnv returned empty string")
			}
			got, err := ParseDeliverySpecEnv(encoded)
			if err != nil {
				t.Fatalf("ParseDeliverySpecEnv(%q): %v", encoded, err)
			}
			if !reflect.DeepEqual(got, tc.spec) {
				t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v\nraw:  %s", got, tc.spec, encoded)
			}
		})
	}
}

func TestParseDeliverySpecEnv_RejectsInvalid(t *testing.T) {
	bad := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"not json", "not-json"},
		{"unknown verify", `{"verify":"bogus"}`},
		{"negative timeout", `{"verify":"hook","verify_timeout_ms":-1}`},
		{"timeout above max", `{"verify":"hook","verify_timeout_ms":999999}`},
		{"negative retries", `{"verify":"hook","retries":-1}`},
		{"retries above max", `{"verify":"hook","retries":99}`},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseDeliverySpecEnv(tc.raw); err == nil {
				t.Fatalf("ParseDeliverySpecEnv(%q) succeeded, want error", tc.raw)
			}
		})
	}
}
