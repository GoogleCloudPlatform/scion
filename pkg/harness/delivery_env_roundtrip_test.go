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

package harness

import (
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

func TestEmbeddedHarnesses_DeliverySpecEnvRoundTrip(t *testing.T) {
	names := []string{"claude", "gemini", "codex", "opencode", "antigravity", "generic", "shell"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			h := New(name)
			if h == nil {
				t.Fatalf("harness.New(%q) returned nil", name)
			}
			orig := h.DeliverySpec()
			encoded := state.FormatDeliverySpecEnv(orig)
			parsed, err := state.ParseDeliverySpecEnv(encoded)
			if err != nil {
				t.Fatalf("ParseDeliverySpecEnv(%q): %v", encoded, err)
			}

			// Normalize expected fields that ParseDeliverySpecEnv defaults
			// (Verify="" -> "none", VerifyTimeout=0 -> DefaultDeliveryVerifyTimeout).
			want := orig
			if want.Verify == "" {
				want.Verify = state.DeliveryVerifyNone
			}
			if want.VerifyTimeout == 0 {
				want.VerifyTimeout = state.DefaultDeliveryVerifyTimeout
			}
			if !reflect.DeepEqual(parsed, want) {
				t.Fatalf("round-trip mismatch for %s:\n got: %+v\nwant: %+v\nraw:  %s", name, parsed, want, encoded)
			}

			switch name {
			case "claude":
				if parsed.Verify != state.DeliveryVerifyHook {
					t.Fatalf("claude Verify = %q, want %q", parsed.Verify, state.DeliveryVerifyHook)
				}
				if !reflect.DeepEqual(parsed.VerifyEvents, []string{state.DeliveryVerifyEventPromptSubmit}) {
					t.Fatalf("claude VerifyEvents = %v, want [%s]", parsed.VerifyEvents, state.DeliveryVerifyEventPromptSubmit)
				}
				if parsed.VerifyTimeout != 10*time.Second {
					t.Fatalf("claude VerifyTimeout = %v, want 10s", parsed.VerifyTimeout)
				}
				if parsed.Retries != 1 {
					t.Fatalf("claude Retries = %d, want 1", parsed.Retries)
				}
			case "shell":
				if !parsed.Disabled {
					t.Fatal("shell Disabled = false, want true")
				}
			}
		})
	}
}
