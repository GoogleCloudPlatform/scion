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

package durablequeue_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
)

type dqRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *dqRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *dqRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *dqRecoverLogCapture) Records(t *testing.T) []map[string]any {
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

func findDQRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type dqPanicSecretPayload struct {
	Token string
}

type dqPanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func dqPanicSentinelCases(secret string) []dqPanicSentinelCase {
	return []dqPanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: dqPanicSecretPayload{Token: secret}, wantPanicType: "durablequeue_test.dqPanicSecretPayload"},
	}
}

func TestRecoverRedaction_InvokeHandler(t *testing.T) {
	const secret = "ghp_SUPERSECRET_DQ_HANDLER_9876543210"
	const kind = "test.redact.handler"

	for _, tc := range dqPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := newMemQueueStore()
			cur := time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC)
			q := durablequeue.NewQueue(st, durablequeue.WithQueueClock(func() time.Time { return cur }))

			seq, err := q.Enqueue(ctx, nil, durablequeue.Item{
				Kind:      kind,
				DedupKey:  "handler-panic-" + tc.name,
				ProjectID: "proj-1",
				Payload:   []byte(`{"ok":true}`),
			})
			require.NoError(t, err)

			logs := &dqRecoverLogCapture{}
			logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			d, err := durablequeue.NewDrainer(durablequeue.DrainerConfig{
				Store:        st,
				Kind:         kind,
				MaxPermanent: 5,
				Now:          func() time.Time { return cur },
				Logger:       logger,
				Handler: func(_ context.Context, _ durablequeue.Item, _ durablequeue.Lease) durablequeue.Result {
					panic(tc.val)
				},
			})
			require.NoError(t, err)

			res, err := d.DrainOnce(ctx)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Permanent)

			// Persisted row LastError must remain static and never contain the sentinel.
			st.mu.Lock()
			row := st.rows[seq]
			st.mu.Unlock()
			require.NotNil(t, row)
			assert.Equal(t, "durablequeue: handler panic", row.LastError)
			assert.NotContains(t, row.LastError, secret)

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must not contain stack traces")
			assert.NotContains(t, allLogs, "runtime/debug.Stack", "captured logs must not contain stack traces")

			rec := findDQRecoverLogRecord(logs.Records(t), "durable queue handler panicked")
			require.NotNil(t, rec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, "ERROR", rec["level"])
			_, hasRawPanic := rec["panic"]
			assert.False(t, hasRawPanic, "log record must not contain raw panic key")
			assert.Equal(t, tc.wantPanicType, rec["panic_type"])
			assert.Equal(t, kind, rec["kind"])
			assert.Equal(t, float64(seq), rec["seq"])
		})
	}
}

func TestRecoverRedaction_InvokeOnDrop(t *testing.T) {
	const secret = "ghp_SUPERSECRET_DQ_ONDROP_9876543210"
	const kind = "test.redact.ondrop"

	for _, tc := range dqPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := newMemQueueStore()
			cur := time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC)
			q := durablequeue.NewQueue(st, durablequeue.WithQueueClock(func() time.Time { return cur }))

			_, err := q.Enqueue(ctx, nil, durablequeue.Item{
				Kind:      kind,
				DedupKey:  "ondrop-panic-" + tc.name,
				ProjectID: "proj-1",
				Payload:   []byte(`{"ok":true}`),
			})
			require.NoError(t, err)

			logs := &dqRecoverLogCapture{}
			logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			d, err := durablequeue.NewDrainer(durablequeue.DrainerConfig{
				Store:        st,
				Kind:         kind,
				MaxPermanent: 1,
				Now:          func() time.Time { return cur },
				Logger:       logger,
				OnDrop: func(_ context.Context, _ []durablequeue.Item, _ string) {
					panic(tc.val)
				},
				Handler: func(_ context.Context, _ durablequeue.Item, _ durablequeue.Lease) durablequeue.Result {
					return durablequeue.Result{
						Permanent: true,
						Err:       errors.New("permanent failure"),
					}
				},
			})
			require.NoError(t, err)

			assert.NotPanics(t, func() {
				res, dErr := d.DrainOnce(ctx)
				require.NoError(t, dErr)
				assert.Equal(t, 1, res.Permanent)
			})

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must not contain stack traces")
			assert.NotContains(t, allLogs, "runtime/debug.Stack", "captured logs must not contain stack traces")

			rec := findDQRecoverLogRecord(logs.Records(t), "durable queue OnDrop callback panicked")
			require.NotNil(t, rec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, "ERROR", rec["level"])
			_, hasRawPanic := rec["panic"]
			assert.False(t, hasRawPanic, "log record must not contain raw panic key")
			assert.Equal(t, tc.wantPanicType, rec["panic_type"])
			assert.Equal(t, kind, rec["kind"])
			assert.Equal(t, durablequeue.DropReasonPoison, rec["reason"])
			assert.Equal(t, float64(1), rec["count"])
		})
	}
}
