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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllowTriggerSimulate_MapBounded(t *testing.T) {
	const mapCap = 1000

	t.Run("hard_cap_rejects_new_entries_when_full_of_active_windows", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		for i := 0; i < mapCap; i++ {
			projectID := fmt.Sprintf("synthetic-project-%04d", i)
			require.True(t, deps.AllowTriggerSimulate(projectID), "entry %d must be allowed", i)
		}
		require.Len(t, srv.triggers.simulateLastAt, mapCap)

		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-overflow-1"),
			"new project must be rejected when map is at capacity with active entries")
		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-overflow-2"),
			"subsequent new project must also be rejected at capacity")
		assert.Len(t, srv.triggers.simulateLastAt, mapCap,
			"simulateLastAt map must not grow past cap")

		// Existing active project remains rate-limited.
		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-0000"))
	})

	t.Run("expired_entries_swept_when_at_cap", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		expired := time.Now().Add(-2 * time.Minute)
		srv.triggers.simulateLastAt = make(map[string]time.Time, mapCap)
		for i := 0; i < mapCap; i++ {
			srv.triggers.simulateLastAt[fmt.Sprintf("old-project-%04d", i)] = expired
		}

		assert.True(t, deps.AllowTriggerSimulate("fresh-project"),
			"expired entries must be swept to make room for new project")
		assert.Len(t, srv.triggers.simulateLastAt, 1)
	})

	t.Run("existing_expired_entry_allowed_at_cap", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		now := time.Now()
		srv.triggers.simulateLastAt = make(map[string]time.Time, mapCap)
		for i := 0; i < mapCap-1; i++ {
			srv.triggers.simulateLastAt[fmt.Sprintf("active-project-%04d", i)] = now
		}
		srv.triggers.simulateLastAt["existing-project"] = now.Add(-2 * time.Minute)

		assert.True(t, deps.AllowTriggerSimulate("existing-project"),
			"updating an existing expired entry does not grow the map and must succeed")
		assert.Len(t, srv.triggers.simulateLastAt, mapCap)
	})
}
