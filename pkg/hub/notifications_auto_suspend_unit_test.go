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
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
)

func TestFormatNotificationThreshold(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, ""},
		{0, ""},
		{30 * time.Second, "30s"},
		{5 * time.Minute, "5m"},
		{15 * time.Minute, "15m"},
		{2*time.Minute + 30*time.Second, "2m30s"},
		{time.Hour, "1h"},
		{time.Hour + 30*time.Minute, "1h30m"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, formatNotificationThreshold(tt.d), tt.d.String())
	}
}

func TestFormatSuspendedNotificationMessage(t *testing.T) {
	longMsg := strings.Repeat("a", maxAutoSuspendMessageRunes+25)
	wantTruncated := strings.Repeat("a", maxAutoSuspendMessageRunes-3) + "..."

	tests := []struct {
		name        string
		agent       *store.Agent
		reason      state.SuspendReason
		threshold   time.Duration
		autoWakes   bool
		preActivity string
		want        string
	}{
		{
			name:      "idle auto-suspend with threshold and auto-wake on",
			reason:    state.SuspendReasonIdle,
			threshold: 15 * time.Minute,
			autoWakes: true,
			want:      "bot was automatically SUSPENDED (idle for 15m; any message wakes it)",
		},
		{
			name:      "idle auto-suspend with threshold and auto-wake off",
			reason:    state.SuspendReasonIdle,
			threshold: 15 * time.Minute,
			autoWakes: false,
			want:      "bot was automatically SUSPENDED (idle for 15m; resume with 'scion resume bot')",
		},
		{
			name:      "stalled auto-suspend with threshold and auto-wake on",
			reason:    state.SuspendReasonStalled,
			threshold: 5 * time.Minute,
			autoWakes: true,
			want:      "bot was automatically SUSPENDED (stalled for 5m; any message wakes it)",
		},
		{
			name:      "stalled auto-suspend with threshold and auto-wake off",
			reason:    state.SuspendReasonStalled,
			threshold: 5 * time.Minute,
			autoWakes: false,
			want:      "bot was automatically SUSPENDED (stalled for 5m; resume with 'scion resume bot')",
		},
		{
			name:      "idle auto-suspend without threshold and auto-wake on",
			reason:    state.SuspendReasonIdle,
			threshold: 0,
			autoWakes: true,
			want:      "bot was automatically SUSPENDED (idle; any message wakes it)",
		},
		{
			name:      "stalled auto-suspend without threshold and auto-wake off",
			reason:    state.SuspendReasonStalled,
			threshold: 0,
			autoWakes: false,
			want:      "bot was automatically SUSPENDED (stalled; resume with 'scion resume bot')",
		},
		{
			name:        "idle auto-suspend after quota_exhausted with message",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityQuotaExhausted), Message: "429 RESOURCE_EXHAUSTED: model quota exceeded"},
			reason:      state.SuspendReasonIdle,
			threshold:   15 * time.Minute,
			autoWakes:   true,
			preActivity: string(state.ActivityQuotaExhausted),
			want:        "bot was automatically SUSPENDED (idle for 15m after quota_exhausted; any message wakes it): 429 RESOURCE_EXHAUSTED: model quota exceeded",
		},
		{
			name:        "idle auto-suspend after quota_exhausted without threshold or message",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityQuotaExhausted)},
			reason:      state.SuspendReasonIdle,
			threshold:   0,
			autoWakes:   true,
			preActivity: string(state.ActivityQuotaExhausted),
			want:        "bot was automatically SUSPENDED (idle after quota_exhausted; any message wakes it)",
		},
		{
			name:        "idle auto-suspend after harness_error with multiline message collapsed",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityHarnessError), Message: "provider error\n\tconnection reset by peer"},
			reason:      state.SuspendReasonIdle,
			threshold:   15 * time.Minute,
			autoWakes:   false,
			preActivity: string(state.ActivityHarnessError),
			want:        "bot was automatically SUSPENDED (idle for 15m after harness_error; resume with 'scion resume bot'): provider error connection reset by peer",
		},
		{
			name:        "idle auto-suspend after harness_error truncates long message",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityHarnessError), Message: longMsg},
			reason:      state.SuspendReasonIdle,
			threshold:   15 * time.Minute,
			autoWakes:   true,
			preActivity: string(state.ActivityHarnessError),
			want:        "bot was automatically SUSPENDED (idle for 15m after harness_error; any message wakes it): " + wantTruncated,
		},
		{
			name:        "stalled auto-suspend after blocked includes message",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityBlocked), Message: "Waiting for CI shard 3"},
			reason:      state.SuspendReasonStalled,
			threshold:   5 * time.Minute,
			autoWakes:   true,
			preActivity: string(state.ActivityBlocked),
			want:        "bot was automatically SUSPENDED (stalled for 5m after blocked; any message wakes it): Waiting for CI shard 3",
		},
		{
			name:        "stalled auto-suspend unwraps StalledFromActivity blocked",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityStalled), StalledFromActivity: string(state.ActivityBlocked), Message: "Waiting on subagent"},
			reason:      state.SuspendReasonStalled,
			threshold:   5 * time.Minute,
			autoWakes:   true,
			preActivity: string(state.ActivityStalled),
			want:        "bot was automatically SUSPENDED (stalled for 5m after blocked; any message wakes it): Waiting on subagent",
		},
		{
			name:        "plain idle omits redundant activity and stale message",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityIdle), Message: "Harness started"},
			reason:      state.SuspendReasonIdle,
			threshold:   15 * time.Minute,
			autoWakes:   true,
			preActivity: string(state.ActivityIdle),
			want:        "bot was automatically SUSPENDED (idle for 15m; any message wakes it)",
		},
		{
			name:        "idle after completed names completed without stale message",
			agent:       &store.Agent{Slug: "bot", Activity: string(state.ActivityCompleted), Message: "Harness started"},
			reason:      state.SuspendReasonIdle,
			threshold:   15 * time.Minute,
			autoWakes:   true,
			preActivity: string(state.ActivityCompleted),
			want:        "bot was automatically SUSPENDED (idle for 15m after completed; any message wakes it)",
		},
		{
			name:      "empty activity omits stale message",
			agent:     &store.Agent{Slug: "bot", Message: "Harness started"},
			reason:    state.SuspendReasonIdle,
			threshold: 15 * time.Minute,
			autoWakes: true,
			want:      "bot was automatically SUSPENDED (idle for 15m; any message wakes it)",
		},
		{
			name:      "manual suspend keeps existing notice",
			reason:    state.SuspendReasonUser,
			threshold: 15 * time.Minute,
			autoWakes: true,
			want:      "bot has reached status: SUSPENDED",
		},
		{
			name:      "empty reason keeps existing notice",
			reason:    "",
			threshold: 15 * time.Minute,
			autoWakes: false,
			want:      "bot has reached status: SUSPENDED",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := tt.agent
			if agent == nil {
				agent = &store.Agent{Slug: "bot"}
			}
			assert.Equal(t, tt.want, formatSuspendedNotificationMessage(agent, tt.reason, tt.threshold, tt.autoWakes, tt.preActivity))
		})
	}
}

func TestNotificationDispatcher_FormatEventMessage_AutoSuspend(t *testing.T) {
	thresholdFn := func(reason state.SuspendReason) time.Duration {
		switch reason {
		case state.SuspendReasonIdle:
			return 20 * time.Minute
		case state.SuspendReasonStalled:
			return 7 * time.Minute
		default:
			return 99 * time.Minute
		}
	}
	ndAutoWakeOn := &NotificationDispatcher{
		idleSuspendGateFn:      func() bool { return true },
		autoSuspendThresholdFn: thresholdFn,
	}
	ndAutoWakeOff := &NotificationDispatcher{
		idleSuspendGateFn:      func() bool { return false },
		autoSuspendThresholdFn: thresholdFn,
	}

	t.Run("event suspend reason takes precedence over stale agent row", func(t *testing.T) {
		evt := AgentStatusEvent{
			Phase:         string(state.PhaseSuspended),
			Activity:      string(state.ActivityIdle),
			SuspendReason: string(state.SuspendReasonIdle),
		}
		agent := &store.Agent{Slug: "worker", SuspendReason: string(state.SuspendReasonUser)}
		assert.Equal(t, "worker was automatically SUSPENDED (idle for 20m; any message wakes it)", ndAutoWakeOn.formatEventMessage(evt, agent))
	})

	t.Run("falls back to agent suspend reason when event reason empty", func(t *testing.T) {
		evt := AgentStatusEvent{
			Phase: string(state.PhaseSuspended),
		}
		agent := &store.Agent{Slug: "worker", SuspendReason: string(state.SuspendReasonStalled)}
		assert.Equal(t, "worker was automatically SUSPENDED (stalled for 7m; any message wakes it)", ndAutoWakeOn.formatEventMessage(evt, agent))
	})

	t.Run("stalled auto-suspend with idleSuspendGateFn false names explicit resume", func(t *testing.T) {
		evt := AgentStatusEvent{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonStalled),
		}
		agent := &store.Agent{Slug: "worker", SuspendReason: string(state.SuspendReasonStalled)}
		assert.Equal(t, "worker was automatically SUSPENDED (stalled for 7m; resume with 'scion resume worker')", ndAutoWakeOff.formatEventMessage(evt, agent))
	})

	t.Run("manual suspend uses existing notice and ignores threshold", func(t *testing.T) {
		evt := AgentStatusEvent{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonUser),
		}
		agent := &store.Agent{Slug: "worker", SuspendReason: string(state.SuspendReasonUser)}
		assert.Equal(t, "worker has reached status: SUSPENDED", ndAutoWakeOn.formatEventMessage(evt, agent))
	})

	t.Run("nil getters omit threshold and default auto-wake off", func(t *testing.T) {
		plain := &NotificationDispatcher{}
		evt := AgentStatusEvent{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonIdle),
		}
		agent := &store.Agent{Slug: "worker", SuspendReason: string(state.SuspendReasonIdle)}
		assert.Equal(t, "worker was automatically SUSPENDED (idle; resume with 'scion resume worker')", plain.formatEventMessage(evt, agent))
	})

	t.Run("event pre-suspend activity and agent message included for quota_exhausted", func(t *testing.T) {
		evt := AgentStatusEvent{
			Phase:         string(state.PhaseSuspended),
			Activity:      string(state.ActivityQuotaExhausted),
			SuspendReason: string(state.SuspendReasonIdle),
		}
		agent := &store.Agent{
			Slug:          "worker",
			SuspendReason: string(state.SuspendReasonIdle),
			Message:       "429 RESOURCE_EXHAUSTED",
		}
		assert.Equal(t,
			"worker was automatically SUSPENDED (idle for 20m after quota_exhausted; any message wakes it): 429 RESOURCE_EXHAUSTED",
			ndAutoWakeOn.formatEventMessage(evt, agent),
		)
	})

	t.Run("falls back to agent activity when event activity is empty", func(t *testing.T) {
		evt := AgentStatusEvent{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonIdle),
		}
		agent := &store.Agent{
			Slug:          "worker",
			Activity:      string(state.ActivityHarnessError),
			SuspendReason: string(state.SuspendReasonIdle),
			Message:       "upstream 502",
		}
		assert.Equal(t,
			"worker was automatically SUSPENDED (idle for 20m after harness_error; any message wakes it): upstream 502",
			ndAutoWakeOn.formatEventMessage(evt, agent),
		)
	})
}

func TestFormatResumedNotificationMessage(t *testing.T) {
	agent := &store.Agent{Slug: "worker", Message: "Harness started"}
	tests := []struct {
		name  string
		cause WakeResumeCause
		want  string
	}{
		{
			name:  "message ID and sender",
			cause: WakeResumeCause{MessageID: "msg-42", Sender: "agent:lead"},
			want:  "worker RESUMED to handle message msg-42 from agent:lead",
		},
		{
			name:  "message ID only",
			cause: WakeResumeCause{MessageID: "msg-42"},
			want:  "worker RESUMED to handle message msg-42",
		},
		{
			name:  "kind and sender",
			cause: WakeResumeCause{Kind: "a scheduled message", Sender: "user:alice@example.com"},
			want:  "worker RESUMED to handle a scheduled message from user:alice@example.com",
		},
		{
			name:  "kind only",
			cause: WakeResumeCause{Kind: "a parked notification"},
			want:  "worker RESUMED to handle a parked notification",
		},
		{
			name:  "sender only",
			cause: WakeResumeCause{Sender: "agent:coordinator"},
			want:  "worker RESUMED to handle a message from agent:coordinator",
		},
		{
			name:  "empty cause falls back cleanly without Harness started",
			cause: WakeResumeCause{},
			want:  "worker RESUMED to handle a message",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatResumedNotificationMessage(agent, tt.cause)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, "Harness started")
		})
	}
	assert.Equal(t, "worker RESUMED to handle a message", formatNotificationMessage(agent, NotificationStatusResumed))
}

func TestWakeResumeCauseFromContext(t *testing.T) {
	assert.Equal(t, WakeResumeCause{}, wakeResumeCauseFromContext(context.Background()))

	ctxWithCause := withWakeResumeCause(context.Background(), WakeResumeCause{Sender: "agent:lead"})
	assert.Equal(t, WakeResumeCause{Sender: "agent:lead"}, wakeResumeCauseFromContext(ctxWithCause))

	ctxWithMsgID := withDispatchMessageID(context.Background(), "msg-99")
	assert.Equal(t, WakeResumeCause{MessageID: "msg-99"}, wakeResumeCauseFromContext(ctxWithMsgID))

	ctxCombined := withWakeResumeCause(ctxWithMsgID, WakeResumeCause{Sender: "agent:lead"})
	assert.Equal(t, WakeResumeCause{MessageID: "msg-99", Sender: "agent:lead"}, wakeResumeCauseFromContext(ctxCombined))
}
