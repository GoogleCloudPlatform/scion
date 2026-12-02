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

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/unitdrift"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type maintRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *maintRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *maintRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *maintRecoverLogCapture) Records(t *testing.T) []map[string]any {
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

type maintPanicSecretPayload struct {
	Token string
}

func TestRecoverRedaction_RebuildServerPersistUnitStatus(t *testing.T) {
	const secret = "scion_SECRET_PERSIST_UNIT_STATUS_9876543210"

	cases := []struct {
		name          string
		val           any
		wantPanicType string
	}{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: maintPanicSecretPayload{Token: secret}, wantPanicType: "maintenance.maintPanicSecretPayload"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &maintRecoverLogCapture{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			st := &hubstorefakes.HookStore{
				OnUpsertHubSetting: func(context.Context, string, json.RawMessage, string, int64, string) (*store.HubSetting, error) {
					panic(tc.val)
				},
			}
			exec := &RebuildServerExecutor{store: st}
			var runLog bytes.Buffer

			assert.NotPanics(t, func() {
				exec.persistUnitStatus(context.Background(), &runLog, unitdrift.Report{
					Status: unitdrift.Match,
					Commit: "abc1234",
				}, "main", "scion-hub.service")
			})

			assert.Equal(t, "Warning: could not record the systemd unit status: internal error\n\n", runLog.String())
			assert.NotContains(t, runLog.String(), secret, "run log must never contain panic value")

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
				if msg, _ := rec["msg"].(string); msg == "Recording the systemd unit status panicked" {
					panicRec = rec
				}
			}

			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, "hub.maintenance.rebuild-server", panicRec["subsystem"])
		})
	}
}
