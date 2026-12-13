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
	const mapCap = maxTriggerSimulateRateEntries

	t.Run("hard_cap_rejects_new_entries_when_full_of_active_windows", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		// Each distinct project inserts 2 entries (principal slot + project ceiling).
		for i := 0; i < mapCap/2; i++ {
			projectID := fmt.Sprintf("synthetic-project-%04d", i)
			require.True(t, deps.AllowTriggerSimulate(projectID, "user-1"), "entry %d must be allowed", i)
		}
		require.Len(t, srv.triggers.simulateLastAt, mapCap)

		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-overflow-1", "user-1"),
			"new project must be rejected when map is at capacity with active entries")
		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-overflow-2", "user-1"),
			"subsequent new project must also be rejected at capacity")
		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-0000", "user-2"),
			"new principal in existing project must also be rejected at capacity")
		assert.Len(t, srv.triggers.simulateLastAt, mapCap,
			"simulateLastAt map must not grow past cap")

		// Existing active (project, principal) remains rate-limited.
		assert.False(t, deps.AllowTriggerSimulate("synthetic-project-0000", "user-1"))
	})

	t.Run("hard_cap_enforced_when_two_entries_needed_at_cap_minus_one", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		now := time.Now()
		srv.triggers.simulateLastAt = make(map[string]triggerSimulateRateEntry, mapCap-1)
		for i := 0; i < mapCap-1; i++ {
			srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+fmt.Sprintf("active-project-%04d\x00user-1", i)] = triggerSimulateRateEntry{windowStart: now}
		}
		require.Len(t, srv.triggers.simulateLastAt, mapCap-1)

		// A brand-new project needs 2 entries (slot + ceiling) -> 999 + 2 > 1000 -> fail closed.
		assert.False(t, deps.AllowTriggerSimulate("brand-new-project", "user-1"),
			"must fail closed rather than exceeding cap by 1")
		assert.Len(t, srv.triggers.simulateLastAt, mapCap-1)
	})

	t.Run("expired_entries_swept_when_at_cap", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		expired := time.Now().Add(-2 * time.Minute)
		srv.triggers.simulateLastAt = make(map[string]triggerSimulateRateEntry, mapCap)
		for i := 0; i < mapCap/2; i++ {
			p := fmt.Sprintf("old-project-%04d", i)
			srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+p+"\x00user-1"] = triggerSimulateRateEntry{windowStart: expired}
			srv.triggers.simulateLastAt[triggerSimulateProjectCeilingPrefix+p] = triggerSimulateRateEntry{windowStart: expired, count: 1}
		}

		assert.True(t, deps.AllowTriggerSimulate("fresh-project", "user-1"),
			"expired composite and ceiling entries must be swept to make room for new project")
		assert.Len(t, srv.triggers.simulateLastAt, 2)
	})

	t.Run("existing_expired_entry_allowed_at_cap", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		now := time.Now()
		expired := now.Add(-2 * time.Minute)
		srv.triggers.simulateLastAt = make(map[string]triggerSimulateRateEntry, mapCap)
		for i := 0; i < mapCap-2; i++ {
			srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+fmt.Sprintf("active-project-%04d\x00user-1", i)] = triggerSimulateRateEntry{windowStart: now}
		}
		srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+"existing-project\x00user-1"] = triggerSimulateRateEntry{windowStart: expired}
		srv.triggers.simulateLastAt[triggerSimulateProjectCeilingPrefix+"existing-project"] = triggerSimulateRateEntry{windowStart: expired, count: 10}

		assert.True(t, deps.AllowTriggerSimulate("existing-project", "user-1"),
			"updating existing expired slot and ceiling entries does not grow the map and must succeed")
		assert.Len(t, srv.triggers.simulateLastAt, mapCap)
	})

	t.Run("mixed_key_kinds_share_cap_and_sweep", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		now := time.Now()
		expired := now.Add(-2 * time.Minute)
		srv.triggers.simulateLastAt = make(map[string]triggerSimulateRateEntry, mapCap)
		// Mix active principal keys, active project-only (empty principal) keys,
		// active ceiling keys, and a few expired entries of each kind.
		for i := 0; i < 330; i++ {
			srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+fmt.Sprintf("proj-%04d\x00user-a", i)] = triggerSimulateRateEntry{windowStart: now}
		}
		for i := 0; i < 330; i++ {
			srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+fmt.Sprintf("anon-proj-%04d", i)] = triggerSimulateRateEntry{windowStart: now}
		}
		for i := 0; i < 336; i++ {
			srv.triggers.simulateLastAt[triggerSimulateProjectCeilingPrefix+fmt.Sprintf("proj-%04d", i)] = triggerSimulateRateEntry{windowStart: now, count: 1}
		}
		// 4 expired entries across all three key kinds.
		srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+"stale-proj\x00user-x"] = triggerSimulateRateEntry{windowStart: expired}
		srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+"stale-anon-proj"] = triggerSimulateRateEntry{windowStart: expired}
		srv.triggers.simulateLastAt[triggerSimulateProjectCeilingPrefix+"stale-proj"] = triggerSimulateRateEntry{windowStart: expired, count: 3}
		srv.triggers.simulateLastAt[triggerSimulateProjectCeilingPrefix+"stale-anon-proj"] = triggerSimulateRateEntry{windowStart: expired, count: 1}
		require.Len(t, srv.triggers.simulateLastAt, mapCap)

		// Sweeping the 4 expired entries frees room for 2 new entries (slot + ceiling).
		assert.True(t, deps.AllowTriggerSimulate("new-proj-1", "user-1"))
		assert.Len(t, srv.triggers.simulateLastAt, mapCap-2)

		// Another new project takes the remaining 2 slots.
		assert.True(t, deps.AllowTriggerSimulate("new-proj-2", ""))
		assert.Len(t, srv.triggers.simulateLastAt, mapCap)

		// Now all 1000 entries are active -> fail closed.
		assert.False(t, deps.AllowTriggerSimulate("new-proj-3", "user-1"))
		assert.Len(t, srv.triggers.simulateLastAt, mapCap)
	})
}

func TestAllowTriggerSimulate_PrincipalIsolationEmptyFallbackAndCeiling(t *testing.T) {
	t.Run("per_principal_isolation_and_cross_project", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		assert.True(t, deps.AllowTriggerSimulate("proj-a", "user-1"))
		assert.False(t, deps.AllowTriggerSimulate("proj-a", "user-1"), "same principal in same project is limited")
		assert.True(t, deps.AllowTriggerSimulate("proj-a", "user-2"), "second principal in same project is allowed")
		assert.True(t, deps.AllowTriggerSimulate("proj-b", "user-1"), "same principal in second project is allowed")
		assert.False(t, deps.AllowTriggerSimulate("proj-b", "user-1"), "same principal repeated in second project is limited")
	})

	t.Run("empty_principal_falls_back_to_project_only_key", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		assert.True(t, deps.AllowTriggerSimulate("proj-a", ""))
		assert.False(t, deps.AllowTriggerSimulate("proj-a", ""), "second empty-principal call in same project must be limited")
		// Authenticated principal in same project is not blocked by the empty-principal slot.
		assert.True(t, deps.AllowTriggerSimulate("proj-a", "user-1"))
		// Verify exact prefixed project-only key is stored.
		_, hasProjectOnly := srv.triggers.simulateLastAt[triggerSimulateSlotPrefix+"proj-a"]
		assert.True(t, hasProjectOnly, "empty principal must use prefixed project-only key")
	})

	t.Run("per_project_ceiling_10_per_window_11th_rejected", func(t *testing.T) {
		srv := &Server{}
		deps := triggerDeps{s: srv}
		deps.SetTriggerSimulateRateWindow(time.Minute)

		for i := 1; i <= maxTriggerSimulatePerProjectPerWin; i++ {
			principal := fmt.Sprintf("user-%02d", i)
			require.True(t, deps.AllowTriggerSimulate("proj-busy", principal),
				"distinct principal %d within ceiling must be allowed", i)
			// Rejected repeat by the same principal must NOT consume ceiling budget.
			assert.False(t, deps.AllowTriggerSimulate("proj-busy", principal))
		}

		// 11th distinct principal in the same project within the same window -> rejected by ceiling.
		assert.False(t, deps.AllowTriggerSimulate("proj-busy", "user-11"),
			"11th request in same project window must be rejected by per-project ceiling")

		// Another project is unaffected by proj-busy's ceiling.
		assert.True(t, deps.AllowTriggerSimulate("proj-other", "user-11"),
			"per-project ceiling must not affect other projects")

		// Expire the fixed window -> requests are allowed again.
		ceilingKey := triggerSimulateProjectCeilingPrefix + "proj-busy"
		e := srv.triggers.simulateLastAt[ceilingKey]
		e.windowStart = time.Now().Add(-2 * time.Minute)
		srv.triggers.simulateLastAt[ceilingKey] = e

		assert.True(t, deps.AllowTriggerSimulate("proj-busy", "user-11"),
			"after fixed window expires, new requests must be allowed")
		assert.Equal(t, 1, srv.triggers.simulateLastAt[ceilingKey].count)
	})

	t.Run("slot_and_ceiling_namespaces_disjoint_for_nul_bearing_inputs", func(t *testing.T) {
		const targetProject = "proj-target"
		ceilingKey := triggerSimulateProjectCeilingPrefix + targetProject

		// Crafted NUL-bearing projectID/principalID pairs that would collide with
		// a ceiling key if slot keys lacked a disjoint leading prefix.
		craftedInputs := []struct {
			name        string
			projectID   string
			principalID string
		}{
			{
				name:        "project_matches_ceiling_prefix_char_principal_is_target",
				projectID:   "c",
				principalID: targetProject,
			},
			{
				name:        "empty_principal_project_equals_ceiling_key",
				projectID:   ceilingKey,
				principalID: "",
			},
			{
				name:        "legacy_ceiling_prefix_with_principal_target",
				projectID:   "\x00project-ceiling",
				principalID: targetProject,
			},
			{
				name:        "legacy_ceiling_prefix_with_empty_principal",
				projectID:   "\x00project-ceiling\x00" + targetProject,
				principalID: "",
			},
		}

		for _, tc := range craftedInputs {
			t.Run(tc.name, func(t *testing.T) {
				srv := &Server{}
				deps := triggerDeps{s: srv}
				deps.SetTriggerSimulateRateWindow(time.Minute)

				for i := 1; i <= maxTriggerSimulatePerProjectPerWin; i++ {
					require.True(t, deps.AllowTriggerSimulate(targetProject, fmt.Sprintf("user-%02d", i)))
				}
				require.Equal(t, maxTriggerSimulatePerProjectPerWin, srv.triggers.simulateLastAt[ceilingKey].count)
				require.False(t, deps.AllowTriggerSimulate(targetProject, "user-11"),
					"target project must be at its per-project ceiling")

				assert.True(t, deps.AllowTriggerSimulate(tc.projectID, tc.principalID),
					"crafted input must use its own slot and not read target project ceiling")
				assert.Equal(t, maxTriggerSimulatePerProjectPerWin, srv.triggers.simulateLastAt[ceilingKey].count,
					"crafted input must not overwrite target project ceiling entry")
				assert.False(t, deps.AllowTriggerSimulate(targetProject, "user-11"),
					"target project ceiling must remain enforced after crafted input")
			})
		}
	})
}
