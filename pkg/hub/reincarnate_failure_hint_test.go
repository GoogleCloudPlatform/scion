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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReincarnationFailureMessage(t *testing.T) {
	t.Run("config restored in place includes recovery hint", func(t *testing.T) {
		got := reincarnationFailureMessage("start failed: image not found", true, false)
		assert.Equal(t,
			"reincarnation failed: start failed: image not found; previous generation's configuration and container were restored; run 'scion resume --force' to resume on the previous generation, or retry the reincarnation once the cause is fixed",
			got,
		)
		assert.NotContains(t, got, "broker assignment")
	})

	t.Run("config and broker restored names broker assignment", func(t *testing.T) {
		got := reincarnationFailureMessage("target provision failed", true, true)
		assert.Equal(t,
			"reincarnation failed: target provision failed; previous generation's configuration, container, and broker assignment were restored; run 'scion resume --force' to resume on the previous generation, or retry the reincarnation once the cause is fixed",
			got,
		)
	})

	t.Run("no config restore keeps plain message", func(t *testing.T) {
		got := reincarnationFailureMessage("worker panic", false, false)
		assert.Equal(t, "reincarnation failed: worker panic", got)
		assert.NotContains(t, got, "scion resume --force")
		assert.NotContains(t, got, "restored")
	})

	t.Run("no config restore with brokerRestored still keeps plain message", func(t *testing.T) {
		got := reincarnationFailureMessage("start outcome ambiguous", false, true)
		assert.Equal(t, "reincarnation failed: start outcome ambiguous", got)
		assert.NotContains(t, got, "scion resume --force")
		assert.NotContains(t, got, "restored")
	})
}
