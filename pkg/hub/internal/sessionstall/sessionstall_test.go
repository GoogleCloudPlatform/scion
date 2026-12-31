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

package sessionstall

import (
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSessionStalled(t *testing.T) {
	assert.False(t, IsSessionStalled(nil))
	assert.False(t, IsSessionStalled(&store.Agent{Activity: string(state.ActivityInitializing)}))
	assert.False(t, IsSessionStalled(&store.Agent{Activity: string(state.ActivityStalled), StalledFromActivity: string(state.ActivityWorking)}))
	assert.True(t, IsSessionStalled(&store.Agent{Activity: string(state.ActivityStalled), StalledFromActivity: string(state.ActivityInitializing)}))
}

func TestConfirmsSession(t *testing.T) {
	cases := []struct {
		name string
		su   store.AgentStatusUpdate
		want bool
	}{
		{name: "session started", su: store.AgentStatusUpdate{Activity: string(state.ActivityWorking), Message: "Session started"}, want: true},
		{name: "harness ready idle", su: store.AgentStatusUpdate{Activity: string(state.ActivityIdle), Message: "Harness ready"}, want: true},
		{name: "harness ready working", su: store.AgentStatusUpdate{Activity: string(state.ActivityWorking), Message: "Harness ready"}, want: true},
		{name: "thinking turn hook", su: store.AgentStatusUpdate{Activity: string(state.ActivityThinking)}, want: true},
		{name: "executing tool hook", su: store.AgentStatusUpdate{Activity: string(state.ActivityExecuting), Message: "Using Read"}, want: true},
		{name: "working non-pre-hook", su: store.AgentStatusUpdate{Activity: string(state.ActivityWorking), Message: "Ready"}, want: true},
		{name: "pre-hook harness started", su: store.AgentStatusUpdate{Activity: string(state.ActivityWorking), Message: "Harness started"}, want: false},
		{name: "pre-hook assuming ready", su: store.AgentStatusUpdate{Activity: string(state.ActivityWorking), Message: "Harness readiness not confirmed by deadline; assuming ready"}, want: false},
		{name: "agent started initializing", su: store.AgentStatusUpdate{Activity: string(state.ActivityInitializing), Message: "Agent started"}, want: false},
		{name: "readiness failed never confirms", su: store.AgentStatusUpdate{Activity: string(state.ActivityInitializing), Message: "Harness ready", ReadinessFailed: true}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ConfirmsSession(tc.su))
		})
	}
}

func TestApplyStatusUpdate(t *testing.T) {
	t.Run("experiment on transitions initializing to stalled", func(t *testing.T) {
		ag := &store.Agent{Phase: string(state.PhaseRunning), Activity: string(state.ActivityInitializing)}
		su := store.AgentStatusUpdate{
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityInitializing),
			ReadinessFailed: true,
			ReadinessReason: ReasonSessionStartTimeout,
			Message:         "\x1b[31mPlease log in\x1b[0m\x00\nPress Enter",
		}
		stalled, ignored := ApplyStatusUpdate(ag, &su, true)
		assert.True(t, stalled)
		assert.False(t, ignored)
		assert.Equal(t, string(state.PhaseRunning), su.Phase)
		assert.Equal(t, string(state.ActivityStalled), su.Activity)
		assert.Equal(t, string(state.ActivityInitializing), su.StalledFromActivity)
		require.NotNil(t, su.StallReason)
		assert.Equal(t, ReasonSessionStartTimeout, *su.StallReason)
		assert.Equal(t, "Please log in Press Enter", su.Message)
		assert.False(t, su.ReadinessFailed)
		assert.Empty(t, su.ReadinessReason)
	})

	t.Run("experiment off ignores readiness failed and blanks status fields", func(t *testing.T) {
		ag := &store.Agent{Phase: string(state.PhaseRunning), Activity: string(state.ActivityInitializing)}
		su := store.AgentStatusUpdate{
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityInitializing),
			ReadinessFailed: true,
			ReadinessReason: ReasonSessionStartTimeout,
			Message:         "\x1b[31mraw unsanitized pane\x1b[0m",
		}
		stalled, ignored := ApplyStatusUpdate(ag, &su, false)
		assert.False(t, stalled)
		assert.True(t, ignored)
		assert.Empty(t, su.Phase)
		assert.Empty(t, su.Activity)
		assert.Empty(t, su.Message)
		assert.Nil(t, su.StallReason)
		assert.False(t, su.ReadinessFailed)
		assert.Empty(t, su.ReadinessReason)
	})

	t.Run("experiment off leaves confirmed working agent untouched on readiness failed", func(t *testing.T) {
		now := time.Now().UTC()
		ag := &store.Agent{
			Phase:              string(state.PhaseRunning),
			Activity:           string(state.ActivityWorking),
			SessionConfirmedAt: &now,
			Message:            "Session started",
		}
		su := store.AgentStatusUpdate{
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityInitializing),
			ReadinessFailed: true,
			ReadinessReason: ReasonSessionStartTimeout,
			Message:         "raw pane tail",
		}
		stalled, ignored := ApplyStatusUpdate(ag, &su, false)
		assert.False(t, stalled)
		assert.True(t, ignored)
		assert.Empty(t, su.Phase)
		assert.Empty(t, su.Activity)
		assert.Empty(t, su.Message)
		assert.False(t, su.ClearSessionConfirmed)
	})

	t.Run("late arrival race ignored when session already confirmed", func(t *testing.T) {
		now := time.Now().UTC()
		ag := &store.Agent{
			Phase:              string(state.PhaseRunning),
			Activity:           string(state.ActivityWorking),
			SessionConfirmedAt: &now,
		}
		su := store.AgentStatusUpdate{
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityInitializing),
			ReadinessFailed: true,
			ReadinessReason: ReasonSessionStartTimeout,
			Message:         "late timeout",
		}
		stalled, ignored := ApplyStatusUpdate(ag, &su, true)
		assert.False(t, stalled)
		assert.True(t, ignored)
		assert.Empty(t, su.Phase)
		assert.Empty(t, su.Activity)
		assert.Empty(t, su.Message)
	})

	t.Run("non-initializing stored activity ignored even when session_confirmed_at is nil", func(t *testing.T) {
		ag := &store.Agent{
			Phase:              string(state.PhaseRunning),
			Activity:           string(state.ActivityWorking),
			SessionConfirmedAt: nil,
		}
		su := store.AgentStatusUpdate{
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityInitializing),
			ReadinessFailed: true,
			ReadinessReason: ReasonSessionStartTimeout,
			Message:         "stale timeout",
		}
		stalled, ignored := ApplyStatusUpdate(ag, &su, true)
		assert.False(t, stalled)
		assert.True(t, ignored)
		assert.Empty(t, su.Phase)
		assert.Empty(t, su.Activity)
		assert.Empty(t, su.Message)
		assert.Nil(t, su.StallReason)
	})

	t.Run("late harness ready confirms session", func(t *testing.T) {
		ag := &store.Agent{
			Phase:               string(state.PhaseRunning),
			Activity:            string(state.ActivityStalled),
			StalledFromActivity: string(state.ActivityInitializing),
		}
		su := store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityIdle),
			Message:  "Harness ready",
		}
		stalled, ignored := ApplyStatusUpdate(ag, &su, true)
		assert.False(t, stalled)
		assert.False(t, ignored)
		assert.True(t, su.ConfirmSession)
		assert.False(t, su.ClearSessionConfirmed)
	})

	t.Run("starting from stopped clears session confirmation; starting from suspended preserves it", func(t *testing.T) {
		suStopped := store.AgentStatusUpdate{Phase: string(state.PhaseStarting)}
		ApplyStatusUpdate(&store.Agent{Phase: string(state.PhaseStopped)}, &suStopped, true)
		assert.True(t, suStopped.ClearSessionConfirmed)

		suSuspended := store.AgentStatusUpdate{Phase: string(state.PhaseStarting)}
		ApplyStatusUpdate(&store.Agent{Phase: string(state.PhaseSuspended)}, &suSuspended, true)
		assert.False(t, suSuspended.ClearSessionConfirmed)
	})
}

func TestPreserveHeartbeatMessage(t *testing.T) {
	stalledInit := &store.Agent{
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		Message:             "session_start_timeout: Please log in",
	}
	su := &store.AgentStatusUpdate{Message: "Agent started"}
	PreserveHeartbeatMessage(stalledInit, su, state.PhaseRunning)
	assert.Empty(t, su.Message)

	// Terminal broker phase still allows message update.
	suStopped := &store.AgentStatusUpdate{Message: "Container exited"}
	PreserveHeartbeatMessage(stalledInit, suStopped, state.PhaseStopped)
	assert.Equal(t, "Container exited", suStopped.Message)
}

func TestSanitizeDetail(t *testing.T) {
	assert.Equal(t, DefaultTimeoutMessage, SanitizeDetail(""))
	assert.Equal(t, DefaultTimeoutMessage, SanitizeDetail("\x1b[32m\x00\x07\n\t \x1b[0m"))
	long := strings.Repeat("a", maxDetailBytes+50)
	got := SanitizeDetail(long)
	assert.LessOrEqual(t, len(got), maxDetailBytes)
}

func TestIsScheduleEventCreator(t *testing.T) {
	evtUser := &store.ScheduledEvent{
		ID:        "evt-1",
		ProjectID: "proj-1",
		CreatedBy: "user-1",
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   "user-1",
		},
	}
	assert.True(t, IsScheduleEventCreator(evtUser, "user", "user-1"))
	assert.True(t, IsScheduleEventCreator(evtUser, "dev", "user-1"))
	assert.False(t, IsScheduleEventCreator(evtUser, "agent", "user-1"), "principal kind mismatch must fail")
	assert.False(t, IsScheduleEventCreator(evtUser, "user", "user-2"), "non-creator must fail")
	assert.False(t, IsScheduleEventCreator(evtUser, "broker", "user-1"), "broker caller must fail")
	assert.False(t, IsScheduleEventCreator(nil, "user", "user-1"))
	assert.False(t, IsScheduleEventCreator(evtUser, "user", ""))

	evtAgent := &store.ScheduledEvent{
		ID:        "evt-2",
		ProjectID: "proj-1",
		CreatedBy: "agent-1",
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "agent",
			InitiatorPrincipalID:   "agent-1",
		},
	}
	assert.True(t, IsScheduleEventCreator(evtAgent, "agent", "agent-1"))
	assert.False(t, IsScheduleEventCreator(evtAgent, "user", "agent-1"))

	evtMismatch := &store.ScheduledEvent{
		ID:        "evt-3",
		ProjectID: "proj-1",
		CreatedBy: "user-1",
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   "user-other",
		},
	}
	assert.False(t, IsScheduleEventCreator(evtMismatch, "user", "user-1"))
}

func TestDeliveryFailCooldown(t *testing.T) {
	var cd DeliveryFailCooldown
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	assert.True(t, cd.Allow("sched-1", "agent-1", base, time.Hour))
	assert.False(t, cd.Allow("sched-1", "agent-1", base.Add(30*time.Minute), time.Hour), "within 1h cooldown must suppress")
	assert.True(t, cd.Allow("sched-1", "agent-2", base.Add(30*time.Minute), time.Hour), "different target must be allowed")
	assert.True(t, cd.Allow("sched-2", "agent-1", base.Add(30*time.Minute), time.Hour), "different schedule must be allowed")
	assert.True(t, cd.Allow("sched-1", "agent-1", base.Add(time.Hour), time.Hour), "at 1h expiry must be allowed again")
}

func TestIsSessionStartTimeout(t *testing.T) {
	reason := ReasonSessionStartTimeout
	other := "other_reason"
	assert.False(t, IsSessionStartTimeout(nil))
	assert.False(t, IsSessionStartTimeout(&store.Agent{
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
	}))
	assert.False(t, IsSessionStartTimeout(&store.Agent{
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &other,
	}))
	assert.False(t, IsSessionStartTimeout(&store.Agent{
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityWorking),
		StallReason:         &reason,
	}))
	assert.True(t, IsSessionStartTimeout(&store.Agent{
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
	}))
}

func TestStallNotifyCooldown(t *testing.T) {
	var cd StallNotifyCooldown
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	assert.False(t, cd.IsActive("agent-1", ReasonSessionStartTimeout, base), "unrecorded key must not be active")
	cd.Record("agent-1", ReasonSessionStartTimeout, base, time.Hour)
	assert.True(t, cd.IsActive("agent-1", ReasonSessionStartTimeout, base.Add(30*time.Minute)), "within 1h must be active")
	assert.False(t, cd.IsActive("agent-2", ReasonSessionStartTimeout, base.Add(30*time.Minute)), "different agent must not be active")
	assert.False(t, cd.IsActive("agent-1", "other", base.Add(30*time.Minute)), "different reason must not be active")
	assert.False(t, cd.IsActive("agent-1", ReasonSessionStartTimeout, base.Add(time.Hour)), "at 1h expiry must no longer be active")
}

func TestSanitizeNotificationPaneTail(t *testing.T) {
	assert.Empty(t, SanitizeNotificationPaneTail(""))
	assert.Empty(t, SanitizeNotificationPaneTail(DefaultTimeoutMessage))
	assert.Empty(t, SanitizeNotificationPaneTail(state.StalledNoHookActivityHint))
	assert.Empty(t, SanitizeNotificationPaneTail("Harness started"))
	assert.Empty(t, SanitizeNotificationPaneTail("session_start_timeout:   "))

	// Strips ANSI/OSC, NUL, bidi/zero-width Cf, collapses whitespace, neutralizes
	// @mentions and backticks/quotes, and strips leading session_start_timeout:.
	raw := "session_start_timeout: \x1b[31mLogin\x1b[0m\x1b]0;title\x07\x00\u202e\u200b @admin user@example.com ```sh\n\"break\"\n```"
	got := SanitizeNotificationPaneTail(raw)
	assert.Equal(t, "Login (at)admin user(at)example.com '''sh 'break' '''", got)
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "@")
	assert.NotContains(t, got, "`")
	assert.NotContains(t, got, `"`)
	assert.NotContains(t, got, "\n")

	// Caps length cleanly on a valid UTF-8 boundary with "...".
	long := strings.Repeat("é", maxNotificationPaneTailBytes)
	capped := SanitizeNotificationPaneTail(long)
	assert.LessOrEqual(t, len(capped), maxNotificationPaneTailBytes)
	assert.True(t, strings.HasSuffix(capped, "..."))
}

func TestFormatStalledNotification(t *testing.T) {
	reason := ReasonSessionStartTimeout
	ag := &store.Agent{
		Slug:                "stuck-codex",
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
		AppliedConfig:       &store.AgentAppliedConfig{HarnessConfig: "codex"},
		Message:             "session_start_timeout: Sign in with @openai `device-code`",
	}
	got := FormatStalledNotification(ag, state.ReadyDeadline)
	assert.Equal(t,
		"stuck-codex has STALLED (harness codex did not reach SessionStart within 90s; check auth or startup prompt). Inspect with `scion look stuck-codex`. [Last pane lines (untrusted): \"Sign in with (at)openai 'device-code'\"]",
		got,
	)

	// Default timeout message omits the pane-tail bracket.
	agNoTail := &store.Agent{
		Slug:          "stuck-claude",
		HarnessConfig: "claude",
		Message:       DefaultTimeoutMessage,
	}
	assert.Equal(t,
		"stuck-claude has STALLED (harness claude did not reach SessionStart within 90s; check auth or startup prompt). Inspect with `scion look stuck-claude`.",
		FormatStalledNotification(agNoTail, 0),
	)

	// Unknown harness fallback.
	agUnknown := &store.Agent{Slug: "stuck-unknown"}
	assert.Contains(t, FormatStalledNotification(agUnknown, state.ReadyDeadline), "harness unknown did not reach SessionStart within 90s")
}
