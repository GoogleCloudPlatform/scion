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

package accessconstraint

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type eventBusLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *eventBusLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *eventBusLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *eventBusLogCapture) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(c.String())
	if raw == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "invalid JSON log line: %s", line)
		out = append(out, rec)
	}
	return out
}

type eventBusPanicSecretPayload struct {
	Token string
}

func TestRecoverRedaction_InvalidationEventBusPublish(t *testing.T) {
	const secret = "scion_SECRET_EVENT_BUS_PUBLISH_9876543210"

	cases := []struct {
		name          string
		val           any
		wantPanicType string
	}{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: eventBusPanicSecretPayload{Token: secret}, wantPanicType: "accessconstraint.eventBusPanicSecretPayload"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &eventBusLogCapture{}
			logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			bus := NewInvalidationEventBus(logger)

			subID := bus.Subscribe("user:alice", []string{EventBoundaryUpdated}, func(InvalidationEvent) {
				panic(tc.val)
			}, true)

			var secondCalled bool
			bus.Subscribe("user:bob", []string{EventBoundaryUpdated}, func(InvalidationEvent) {
				secondCalled = true
			}, true)

			assert.NotPanics(t, func() {
				bus.Publish(InvalidationEvent{
					Type:      EventBoundaryUpdated,
					EntityID:  "boundary-1",
					Timestamp: time.Unix(1700000000, 0).UTC(),
				})
			})
			assert.True(t, secondCalled, "subsequent subscribers must still receive event after handler panic")

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must never contain raw stack trace")

			records := logs.Records(t)
			var panicRec map[string]any
			for i, rec := range records {
				_, hasPanic := rec["panic"]
				assert.False(t, hasPanic, "log record %d must not carry raw panic attribute", i)
				_, hasStack := rec["stack"]
				assert.False(t, hasStack, "log record %d must not carry stack attribute", i)
				if msg, _ := rec["msg"].(string); msg == "panic in event handler" {
					panicRec = rec
				}
			}

			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, subID, panicRec["subscription_id"])
			assert.Equal(t, EventBoundaryUpdated, panicRec["event_type"])
		})
	}
}
