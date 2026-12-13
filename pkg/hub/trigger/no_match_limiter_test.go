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

package trigger

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoMatchLimiter_Allows60Per10MinPerSourceAndResetsAfterWindow(t *testing.T) {
	lim := newNoMatchLimiter(DefaultNoMatchSummaryLimitPerWindow, DefaultNoMatchSummaryWindow, DefaultNoMatchLimiterMaxEntries)
	base := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	for i := 0; i < 60; i++ {
		require.True(t, lim.Allow("proj-1", "webhook", "ep-1", base.Add(time.Duration(i)*time.Second)),
			"call %d within window must be allowed", i+1)
	}
	assert.False(t, lim.Allow("proj-1", "webhook", "ep-1", base.Add(9*time.Minute+59*time.Second)),
		"61st call within 10-minute window must be rejected (sampled)")

	// Once the 10-minute fixed window elapses, a fresh window opens.
	assert.True(t, lim.Allow("proj-1", "webhook", "ep-1", base.Add(10*time.Minute)),
		"call at window boundary must start a new window")
}

func TestNoMatchLimiter_IsolatesByProjectSourceKindAndSourceID(t *testing.T) {
	lim := newNoMatchLimiter(2, 10*time.Minute, 100)
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	require.True(t, lim.Allow("proj-1", "webhook", "ep-1", now))
	require.True(t, lim.Allow("proj-1", "webhook", "ep-1", now))
	assert.False(t, lim.Allow("proj-1", "webhook", "ep-1", now))

	// Different project, sourceKind, or sourceID each get their own bucket.
	assert.True(t, lim.Allow("proj-2", "webhook", "ep-1", now))
	assert.True(t, lim.Allow("proj-1", "github", "ep-1", now))
	assert.True(t, lim.Allow("proj-1", "webhook", "ep-2", now))
}

func TestNoMatchLimiter_SweepsExpiredAndFailsClosedAtCap(t *testing.T) {
	const capEntries = 4
	lim := newNoMatchLimiter(60, 10*time.Minute, capEntries)
	t0 := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	// Fill to cap with active entries.
	for i := 0; i < capEntries; i++ {
		require.True(t, lim.Allow("proj-1", "webhook", fmt.Sprintf("ep-%d", i), t0))
	}
	require.Len(t, lim.entries, capEntries)

	// New source while all entries are active must fail closed without growing map.
	assert.False(t, lim.Allow("proj-1", "webhook", "ep-new-blocked", t0.Add(time.Minute)))
	assert.Len(t, lim.entries, capEntries, "map must never grow past cap")

	// Existing active source can still increment within its own window.
	assert.True(t, lim.Allow("proj-1", "webhook", "ep-0", t0.Add(time.Minute)))

	// After window expires, sweep evicts expired entries and admits a new source.
	tAfter := t0.Add(10*time.Minute + time.Second)
	assert.True(t, lim.Allow("proj-1", "webhook", "ep-new-admitted", tAfter))
	assert.Len(t, lim.entries, 1, "expired entries should have been swept")
}
