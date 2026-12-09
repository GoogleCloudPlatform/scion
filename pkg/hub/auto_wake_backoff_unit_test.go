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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotifAutoWakeBackoff_ScheduleAndReset(t *testing.T) {
	srv := &Server{}
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	srv.autoWakes.now = func() time.Time { return now }

	assert.True(t, srv.canRetryNotifAutoWake("agent-1", now))

	wantDelays := []time.Duration{
		5 * time.Minute,
		10 * time.Minute,
		20 * time.Minute,
		40 * time.Minute,
		time.Hour,
		time.Hour,
	}
	for i, wantDelay := range wantDelays {
		failures, firstFailed, retryIn, shouldSurface := srv.recordNotifAutoWakeFailure("agent-1")
		assert.Equal(t, i+1, failures)
		assert.Equal(t, time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), firstFailed)
		assert.Equal(t, wantDelay, retryIn)
		assert.Equal(t, i+1 == notifAutoWakeFailureThreshold, shouldSurface)

		assert.False(t, srv.canRetryNotifAutoWake("agent-1", now.Add(wantDelay-time.Second)))
		assert.True(t, srv.canRetryNotifAutoWake("agent-1", now.Add(wantDelay)))
		now = now.Add(wantDelay)
	}

	// Reset clears backoff and allows immediate retry and fresh streak surfacing.
	srv.resetNotifAutoWakeBackoff("agent-1")
	assert.True(t, srv.canRetryNotifAutoWake("agent-1", now))
	failures, _, retryIn, shouldSurface := srv.recordNotifAutoWakeFailure("agent-1")
	assert.Equal(t, 1, failures)
	assert.Equal(t, 5*time.Minute, retryIn)
	assert.False(t, shouldSurface)

	// Pruning drops agents no longer in the parked list.
	srv.pruneNotifAutoWakeBackoff([]store.Agent{{ID: "other-agent"}})
	assert.True(t, srv.canRetryNotifAutoWake("agent-1", now))
}

func TestFormatRepeatedAutoWakeFailureMessage(t *testing.T) {
	agent := &store.Agent{ID: "a-1", Slug: "worker-alpha"}
	ts := time.Date(2026, 12, 9, 5, 10, 11, 500000000, time.UTC)

	msg := formatRepeatedAutoWakeFailureMessage(agent, 3, ts, sanitizeFailureReason("broker offline\x1b[31m\nretry"))
	require.Contains(t, msg, "worker-alpha")
	assert.Contains(t, msg, "3 consecutive auto-wake failures since 2026-12-09T05:10:11Z")
	assert.Contains(t, msg, "scion resume worker-alpha")
	assert.Contains(t, msg, "broker offline[31m retry")
	assert.NotContains(t, msg, "\x1b")
	assert.NotContains(t, msg, "\n")
}
