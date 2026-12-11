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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/stretchr/testify/assert"
)

func TestTriggerEventTooOld_Table(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name           string
		trOverride     int
		refOverride    int
		nilEvent       bool
		zeroReceivedAt bool
		receivedAge    time.Duration
		occurredAge    time.Duration
		wantMaxAge     time.Duration
		wantTooOld     bool
	}{
		{
			name:       "nil_event_not_too_old",
			nilEvent:   true,
			wantMaxAge: firepayload.ScheduledExecMaxWindow,
			wantTooOld: false,
		},
		{
			name:           "zero_received_at_not_too_old",
			zeroReceivedAt: true,
			occurredAge:    5 * time.Hour,
			wantMaxAge:     firepayload.ScheduledExecMaxWindow,
			wantTooOld:     false,
		},
		{
			name:        "default_under_bound",
			receivedAge: firepayload.ScheduledExecMaxWindow - time.Second,
			wantMaxAge:  firepayload.ScheduledExecMaxWindow,
			wantTooOld:  false,
		},
		{
			name:        "default_exact_bound",
			receivedAge: firepayload.ScheduledExecMaxWindow,
			wantMaxAge:  firepayload.ScheduledExecMaxWindow,
			wantTooOld:  false,
		},
		{
			name:        "default_over_bound",
			receivedAge: firepayload.ScheduledExecMaxWindow + time.Second,
			wantMaxAge:  firepayload.ScheduledExecMaxWindow,
			wantTooOld:  true,
		},
		{
			name:        "override_widen_allows_old_event",
			trOverride:  3600,
			receivedAge: 30 * time.Minute,
			wantMaxAge:  time.Hour,
			wantTooOld:  false,
		},
		{
			name:        "override_widen_exceeded",
			trOverride:  3600,
			receivedAge: time.Hour + time.Second,
			wantMaxAge:  time.Hour,
			wantTooOld:  true,
		},
		{
			name:        "override_narrow_exact_bound",
			trOverride:  60,
			receivedAge: 60 * time.Second,
			wantMaxAge:  60 * time.Second,
			wantTooOld:  false,
		},
		{
			name:        "override_narrow_exceeded",
			trOverride:  60,
			receivedAge: 61 * time.Second,
			wantMaxAge:  60 * time.Second,
			wantTooOld:  true,
		},
		{
			name:        "ref_override_used_when_tr_nil",
			refOverride: 1800,
			receivedAge: 20 * time.Minute,
			wantMaxAge:  30 * time.Minute,
			wantTooOld:  false,
		},
		{
			name:        "cap_clamped_to_24h_even_if_stored_row_exceeds",
			trOverride:  999999,
			receivedAge: 24*time.Hour + time.Second,
			wantMaxAge:  24 * time.Hour,
			wantTooOld:  true,
		},
		{
			name:        "floor_clamped_to_60s_when_positive_below_min",
			trOverride:  10,
			receivedAge: 30 * time.Second,
			wantMaxAge:  60 * time.Second,
			wantTooOld:  false,
		},
		{
			name:        "occurred_at_ignored_fresh_received_at",
			receivedAge: 2 * time.Minute,
			occurredAge: 5 * time.Hour,
			wantMaxAge:  firepayload.ScheduledExecMaxWindow,
			wantTooOld:  false,
		},
		{
			name:        "occurred_at_ignored_stale_received_at",
			receivedAge: 15 * time.Minute,
			occurredAge: 1 * time.Second,
			wantMaxAge:  firepayload.ScheduledExecMaxWindow,
			wantTooOld:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ev *hubfire.FireEvent
			if !tc.nilEvent {
				ev = &hubfire.FireEvent{}
				if !tc.zeroReceivedAt {
					ev.ReceivedAt = now.Add(-tc.receivedAge)
				}
				if tc.occurredAge != 0 {
					ev.OccurredAt = now.Add(-tc.occurredAge)
				}
				if tc.refOverride != 0 {
					ev.Trigger = &hubfire.FireTriggerRef{MaxEventAgeSeconds: tc.refOverride}
				}
			}
			gotMax, gotTooOld := triggerEventTooOld(tc.trOverride, ev, now)
			assert.Equal(t, tc.wantMaxAge, gotMax)
			assert.Equal(t, tc.wantTooOld, gotTooOld)
		})
	}
}

func TestIsFirstFireAdmission(t *testing.T) {
	t.Parallel()

	one := 1
	two := 2
	assert.True(t, isFirstFireAdmission(hubfire.FireRequest{}))
	assert.True(t, isFirstFireAdmission(hubfire.FireRequest{Attempts: 1}))
	assert.False(t, isFirstFireAdmission(hubfire.FireRequest{Attempts: 2}))
	assert.True(t, isFirstFireAdmission(hubfire.FireRequest{Attempts: 2, FireAttempts: &one}))
	assert.False(t, isFirstFireAdmission(hubfire.FireRequest{Attempts: 1, FireAttempts: &two}))
}

func TestEventTooOldSkipReasonNormalization(t *testing.T) {
	t.Parallel()

	formatted := trigger.FormatEventTooOldError(900, 600)
	assert.Equal(t, `event_too_old: {"age_seconds":900,"max_age_seconds":600}`, formatted)
	assert.True(t, trigger.IsEventTooOldReason(formatted))
	assert.True(t, trigger.IsEventTooOldReason(trigger.ErrFireEventTooOld))
	assert.False(t, trigger.IsEventTooOldReason("rate limit"))
	assert.Equal(t, trigger.FireSkipReasonEventTooOld, trigger.NormalizeFireSkipReason(formatted))
	assert.Equal(t, trigger.FireSkipReasonEventTooOld, trigger.NormalizeFireSkipReason(trigger.ErrFireEventTooOld))
	assert.Contains(t, trigger.FireSkipReasons(), trigger.FireSkipReasonEventTooOld)
}
