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

package telemetrycontract

import (
	"strings"
	"testing"
)

// TestValidators_DeterministicMultiKeyErrors verifies that L1 validators
// iterate JSON object keys in sorted order so multi-key validation errors and
// stripped-dimension counts never vary with Go map iteration order.
func TestValidators_DeterministicMultiKeyErrors(t *testing.T) {
	const iters = 50

	t.Run("ValidateUsageRecordLine", func(t *testing.T) {
		line := []byte(`{"type":"usage_record","hub_id":"h","project_id":"p","zz9":1,"zz2":2,"zz1":3,"zz5":4,"dedupe_key":"claude:k1","event_ts":"2026-11-26T09:59:00Z","status":"ok","calls":1,"token_status":"reported"}`)
		var firstErr string
		for i := 0; i < iters; i++ {
			_, stripped, err := ValidateUsageRecordLine(line, "claude")
			if err == nil {
				t.Fatal("expected error for disallowed fields")
			}
			if stripped != 0 {
				t.Fatalf("iter %d: stripped = %d, want 0 on error", i, stripped)
			}
			if i == 0 {
				firstErr = err.Error()
				if !strings.Contains(firstErr, `"zz1"`) {
					t.Fatalf("expected lexicographically first disallowed field zz1, got %q", firstErr)
				}
			} else if err.Error() != firstErr {
				t.Fatalf("iter %d: error = %q, want %q", i, err.Error(), firstErr)
			}
		}
	})

	t.Run("ValidateATIFStepLine envelope", func(t *testing.T) {
		line := []byte(`{"type":"atif_step","session_id":"s1","zz9":1,"zz2":2,"zz1":3,"zz5":4,"step":{"step_id":1,"source":"user","message":"hi"}}`)
		var firstErr string
		for i := 0; i < iters; i++ {
			_, _, err := ValidateATIFStepLine(line, 0)
			if err == nil {
				t.Fatal("expected error for disallowed envelope fields")
			}
			if i == 0 {
				firstErr = err.Error()
				if !strings.Contains(firstErr, `"zz1"`) {
					t.Fatalf("expected lexicographically first disallowed envelope field zz1, got %q", firstErr)
				}
			} else if err.Error() != firstErr {
				t.Fatalf("iter %d: error = %q, want %q", i, err.Error(), firstErr)
			}
		}
	})

	t.Run("ValidateATIFStepLine extra.scion", func(t *testing.T) {
		line := []byte(`{"type":"atif_step","session_id":"s1","step":{"step_id":1,"source":"user","message":"hi","extra":{"scion":{"zz9":1,"zz2":2,"zz1":3,"zz5":4}}}}`)
		var firstErr string
		for i := 0; i < iters; i++ {
			_, _, err := ValidateATIFStepLine(line, 0)
			if err == nil {
				t.Fatal("expected error for disallowed extra.scion keys")
			}
			if i == 0 {
				firstErr = err.Error()
				if !strings.Contains(firstErr, `"zz1"`) {
					t.Fatalf("expected lexicographically first disallowed key zz1, got %q", firstErr)
				}
			} else if err.Error() != firstErr {
				t.Fatalf("iter %d: error = %q, want %q", i, err.Error(), firstErr)
			}
		}
	})

	t.Run("ValidateSessionMetaLine agent", func(t *testing.T) {
		line := []byte(`{"type":"session_meta","session_id":"s1","native_relative_path":".claude/projects/-w/s1.jsonl","agent":{"name":"claude","zz9":1,"zz2":2,"zz1":3,"zz5":4}}`)
		var firstErr string
		for i := 0; i < iters; i++ {
			_, _, err := ValidateSessionMetaLine(line, "claude")
			if err == nil {
				t.Fatal("expected error for disallowed agent fields")
			}
			if i == 0 {
				firstErr = err.Error()
				if !strings.Contains(firstErr, `"zz1"`) {
					t.Fatalf("expected lexicographically first disallowed agent field zz1, got %q", firstErr)
				}
			} else if err.Error() != firstErr {
				t.Fatalf("iter %d: error = %q, want %q", i, err.Error(), firstErr)
			}
		}
	})
}
