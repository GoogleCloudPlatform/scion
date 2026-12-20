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

package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestWakeRetryBackoff(t *testing.T) {
	assert.Equal(t, 30*time.Second, WakeRetryBackoff(0))
	assert.Equal(t, 30*time.Second, WakeRetryBackoff(1))
	assert.Equal(t, 60*time.Second, WakeRetryBackoff(2))
	assert.Equal(t, 120*time.Second, WakeRetryBackoff(3))
	assert.Equal(t, 240*time.Second, WakeRetryBackoff(4))
	assert.Equal(t, 5*time.Minute, WakeRetryBackoff(5))
	assert.Equal(t, 5*time.Minute, WakeRetryBackoff(10))
}

func TestWakeCapacityError_Format(t *testing.T) {
	err := &WakeCapacityError{
		AgentSlug:       "worker-1",
		RuntimeBrokerID: "broker-a",
		Count:           4,
		Limit:           4,
		Code:            "quota_exceeded",
		Message:         "broker limit reached",
	}
	assert.Equal(t, "failed to wake agent worker-1: quota_exceeded: broker limit reached", err.Error())
	assert.True(t, strings.HasPrefix(err.Error(), "failed to wake agent "))
}

func TestFormatWakeFailureMessage_TemplatesAndNoBodyLeak(t *testing.T) {
	secretPayload := `{"agentId":"a1","message":"DO_NOT_LEAK_THIS_SECRET_BODY","wake":true}`

	t.Run("recurring capacity exhausted", func(t *testing.T) {
		evt := store.ScheduledEvent{
			ID:         "11111111-2222-3333-4444-555555555555",
			ScheduleID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			Payload:    secretPayload,
			RetryCount: 7,
		}
		sched := &store.Schedule{ID: evt.ScheduleID, Name: "daily-standup"}
		msg := FormatWakeFailureMessage(evt, sched, "worker-1", store.ScheduledEventFailureReasonBrokerCapacity)
		assert.Equal(t, `Schedule "daily-standup" could not wake agent "worker-1" after 7 retries (broker at max_agents_per_broker capacity).`, msg)
		assert.NotContains(t, msg, "DO_NOT_LEAK_THIS_SECRET_BODY")
	})

	t.Run("recurring superseded", func(t *testing.T) {
		evt := store.ScheduledEvent{
			ID:         "11111111-2222-3333-4444-555555555555",
			ScheduleID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			Payload:    secretPayload,
			RetryCount: 2,
		}
		sched := &store.Schedule{ID: evt.ScheduleID, Name: "every-5m"}
		msg := FormatWakeFailureMessage(evt, sched, "worker-2", store.ScheduledEventFailureReasonSuperseded)
		assert.Equal(t, `Schedule "every-5m" could not wake agent "worker-2" (superseded by the next run while waiting for broker capacity).`, msg)
		assert.NotContains(t, msg, "DO_NOT_LEAK_THIS_SECRET_BODY")
	})

	t.Run("one-shot named", func(t *testing.T) {
		evt := store.ScheduledEvent{
			ID:         "12345678-2222-3333-4444-555555555555",
			Name:       "deploy-ping",
			Payload:    secretPayload,
			RetryCount: 6,
		}
		msg := FormatWakeFailureMessage(evt, nil, "worker-3", store.ScheduledEventFailureReasonBrokerCapacity)
		assert.Equal(t, `Scheduled event "deploy-ping" could not wake agent "worker-3" after 6 retries (broker at max_agents_per_broker capacity).`, msg)
		assert.NotContains(t, msg, "DO_NOT_LEAK_THIS_SECRET_BODY")
	})

	t.Run("one-shot unnamed falls back to short ID", func(t *testing.T) {
		evt := store.ScheduledEvent{
			ID:         "12345678-2222-3333-4444-555555555555",
			Payload:    secretPayload,
			RetryCount: 5,
		}
		msg := FormatWakeFailureMessage(evt, nil, "worker-4", store.ScheduledEventFailureReasonBrokerCapacity)
		assert.Equal(t, `Scheduled event "12345678" could not wake agent "worker-4" after 5 retries (broker at max_agents_per_broker capacity).`, msg)
		assert.NotContains(t, msg, "DO_NOT_LEAK_THIS_SECRET_BODY")
	})
}
