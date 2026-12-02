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

package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type bootRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *bootRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *bootRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *bootRecoverLogCapture) Records(t *testing.T) []map[string]any {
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

func captureBootRecoverLogs(t *testing.T) *bootRecoverLogCapture {
	t.Helper()
	cap := &bootRecoverLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findBootRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type bootPanicSecretPayload struct {
	Token string
}

type bootPanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func bootPanicSentinelCases(secret string) []bootPanicSentinelCase {
	return []bootPanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: bootPanicSecretPayload{Token: secret}, wantPanicType: "cmd.bootPanicSecretPayload"},
	}
}

type panicHubSettingStore struct {
	store.Store
	val any
}

func (s *panicHubSettingStore) GetHubSetting(context.Context, string) (*store.HubSetting, error) {
	panic(s.val)
}

type panicRepairDB struct {
	val any
}

func (p panicRepairDB) DB() *sql.DB {
	panic(p.val)
}

func (p panicRepairDB) Dialect() string {
	return "sqlite"
}

func TestRecoverRedaction_RunMigrationSafe(t *testing.T) {
	const secret = "ghp_SUPERSECRET_MIGRATION_SAFE_9876543210"
	const label = "Test migration"
	const wantMsg = label + ": recovered from panic; migration did not complete, will retry next boot"

	for _, tc := range bootPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureBootRecoverLogs(t)

			assert.NotPanics(t, func() {
				runMigrationSafe(context.Background(), nil, label, func(context.Context, store.Store) {
					panic(tc.val)
				})
			})

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must not contain stack traces")
			assert.NotContains(t, allLogs, "runtime/debug.Stack", "captured logs must not contain stack traces")

			rec := findBootRecoverLogRecord(logs.Records(t), wantMsg)
			require.NotNil(t, rec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, "ERROR", rec["level"])
			_, hasRawPanic := rec["panic"]
			assert.False(t, hasRawPanic, "log record must not contain raw panic key")
			assert.Equal(t, tc.wantPanicType, rec["panic_type"])
		})
	}
}

func TestRecoverRedaction_TriggerInstallationRoleBackfill(t *testing.T) {
	const secret = "ghp_SUPERSECRET_TRIGGER_BACKFILL_9876543210"
	const wantMsg = "Trigger installation agentRole backfill: recovered from panic; will retry next boot"

	for _, tc := range bootPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureBootRecoverLogs(t)

			assert.NotPanics(t, func() {
				runTriggerInstallationRoleBackfill(context.Background(), &panicHubSettingStore{val: tc.val}, nil)
			})

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must not contain stack traces")
			assert.NotContains(t, allLogs, "runtime/debug.Stack", "captured logs must not contain stack traces")

			rec := findBootRecoverLogRecord(logs.Records(t), wantMsg)
			require.NotNil(t, rec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, "ERROR", rec["level"])
			_, hasRawPanic := rec["panic"]
			assert.False(t, hasRawPanic, "log record must not contain raw panic key")
			assert.Equal(t, tc.wantPanicType, rec["panic_type"])
		})
	}
}

func TestRecoverRedaction_RepairUnreadableTimestamps(t *testing.T) {
	const secret = "ghp_SUPERSECRET_UTC_REPAIR_9876543210"
	const wantMsg = "UTC timestamp repair: recovered from panic; repair did not complete, will retry next boot"

	for _, tc := range bootPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureBootRecoverLogs(t)

			var res utcTimestampRepairResult
			assert.NotPanics(t, func() {
				res = repairUnreadableTimestamps(context.Background(), panicRepairDB{val: tc.val})
			})
			assert.False(t, res.Completed)
			assert.True(t, res.ProbeFailed)

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must not contain stack traces")
			assert.NotContains(t, allLogs, "runtime/debug.Stack", "captured logs must not contain stack traces")

			rec := findBootRecoverLogRecord(logs.Records(t), wantMsg)
			require.NotNil(t, rec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, "ERROR", rec["level"])
			_, hasRawPanic := rec["panic"]
			assert.False(t, hasRawPanic, "log record must not contain raw panic key")
			assert.Equal(t, tc.wantPanicType, rec["panic_type"])
		})
	}
}
