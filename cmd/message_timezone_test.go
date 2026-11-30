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
	"testing"
)

func TestCLIClientTimezone(t *testing.T) {
	t.Run("human CLI sends valid TZ", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "")
		t.Setenv("TZ", "America/Chicago")
		if got := cliClientTimezone(); got != "America/Chicago" {
			t.Errorf("cliClientTimezone() = %q, want %q", got, "America/Chicago")
		}
	})

	t.Run("agent container omits client timezone", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "dev-1")
		t.Setenv("TZ", "America/Chicago")
		if got := cliClientTimezone(); got != "" {
			t.Errorf("cliClientTimezone() = %q, want empty in agent context", got)
		}
	})

	t.Run("invalid TZ returns empty", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "")
		t.Setenv("TZ", "Not/A/Zone")
		if got := cliClientTimezone(); got != "" {
			t.Errorf("cliClientTimezone() = %q, want empty for invalid TZ", got)
		}
	})
}
