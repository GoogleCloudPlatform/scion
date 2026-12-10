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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// The Cloud Logging sink exports these entries to BigQuery, which fixes a
// field's type from the first entry it sees and rejects later entries that
// use the same name with another type. "keys" is a list of setting names
// elsewhere and "interval"/"timeout" are numbers (time.Duration), so these
// startup lines must not reuse those names for a count or a duration string.

// captureJSONDefaultLog sends the default slog logger to a JSON handler
// for the rest of the test and returns a function yielding the decoded
// entries so far.
func captureJSONDefaultLog(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		var out []map[string]any
		dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
		for dec.More() {
			var m map[string]any
			if err := dec.Decode(&m); err != nil {
				t.Fatalf("decode log entry: %v", err)
			}
			out = append(out, m)
		}
		return out
	}
}

func findLogEntry(t *testing.T, entries []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if e["msg"] == msg {
			return e
		}
	}
	t.Fatalf("no log entry %q in %v", msg, entries)
	return nil
}

func TestLogFieldTypes_BrokerAuthMiddlewareKeyCount(t *testing.T) {
	for _, strict := range []bool{true, false} {
		msg := "Broker auth middleware enabled (permissive mode)"
		if strict {
			msg = "Broker auth middleware enabled (strict mode)"
		}
		t.Run(msg, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			entries := captureJSONDefaultLog(t)
			cfg := DefaultServerConfig()
			cfg.BrokerID = "broker-1"
			cfg.HeartbeatEnabled = false
			cfg.ControlChannelEnabled = false
			cfg.BrokerAuthEnabled = true
			cfg.BrokerAuthStrictMode = strict
			cfg.StateDir = t.TempDir()
			srv := New(cfg, &mockManager{}, &runtime.MockRuntime{NameFunc: func() string { return "docker" }}, config.RuntimeBuildRecord{})
			addLateComponentConn(t, srv, "hub-a")
			srv.buildAuthMiddleware()

			e := findLogEntry(t, entries(), msg)
			if got, ok := e["key_count"].(float64); !ok || got != 1 {
				t.Errorf("key_count = %#v, want JSON number 1", e["key_count"])
			}
			if _, ok := e["keys"]; ok {
				t.Errorf("entry still has \"keys\" (a list of names elsewhere): %v", e)
			}
		})
	}
}

func TestLogFieldTypes_CredentialWatcherCheckInterval(t *testing.T) {
	entries := captureJSONDefaultLog(t)
	srv := newDiscoveryTestServer(t, "docker")
	srv.multiCredStore = brokercredentials.NewMultiStore(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv.startCredentialWatcher(ctx)
	t.Cleanup(func() { close(srv.credWatcherStop) })

	e := findLogEntry(t, entries(), "Credential watcher started")
	if got, ok := e["check_interval"].(string); !ok || got != credentialWatchInterval.String() {
		t.Errorf("check_interval = %#v, want JSON string %q", e["check_interval"], credentialWatchInterval.String())
	}
	if _, ok := e["interval"]; ok {
		t.Errorf("entry still has \"interval\" (a number elsewhere): %v", e)
	}
}

func TestLogFieldTypes_AuxProfileCheckTimeout(t *testing.T) {
	entries := captureJSONDefaultLog(t)
	logAuxProfileCheckTimedOut("act", 5*time.Second)

	var e map[string]any
	for _, c := range entries() {
		if c["profile"] == "act" {
			e = c
		}
	}
	if e == nil {
		t.Fatalf("no timed-out entry for profile act in %v", entries())
	}
	if got, ok := e["check_timeout"].(string); !ok || got != "5s" {
		t.Errorf("check_timeout = %#v, want JSON string \"5s\"", e["check_timeout"])
	}
	if _, ok := e["timeout"]; ok {
		t.Errorf("entry still has \"timeout\" (a number elsewhere): %v", e)
	}
}
