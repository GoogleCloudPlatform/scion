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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type recoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *recoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *recoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *recoverLogCapture) Records(t *testing.T) []map[string]any {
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
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log line: %s: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func captureBrokerRecoverLogs(t *testing.T) *recoverLogCapture {
	t.Helper()
	cap := &recoverLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

type brokerPanicSecretPayload struct {
	Token string
}

func TestRecoverRedaction_RecoveryMiddleware(t *testing.T) {
	const secret = "ghp_SUPERSECRET_BROKER_MIDDLEWARE_9876543210"

	cases := []struct {
		name          string
		val           any
		wantPanicType string
	}{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: brokerPanicSecretPayload{Token: secret}, wantPanicType: "runtimebroker.brokerPanicSecretPayload"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureBrokerRecoverLogs(t)
			srv := &Server{}
			h := srv.recoveryMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				panic(tc.val)
			}))

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/test-panic?token=query-secret", nil)
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
			}
			if strings.Contains(rec.Body.String(), secret) {
				t.Errorf("HTTP 500 body leaked panic sentinel: %q", rec.Body.String())
			}

			allLogs := logs.String()
			if strings.Contains(allLogs, secret) {
				t.Errorf("captured logs leaked panic sentinel:\n%s", allLogs)
			}
			if strings.Contains(allLogs, "query-secret") {
				t.Errorf("captured logs leaked query string:\n%s", allLogs)
			}
			if strings.Contains(allLogs, "goroutine ") {
				t.Errorf("captured logs contained stack trace:\n%s", allLogs)
			}

			var panicRec map[string]any
			for _, r := range logs.Records(t) {
				if m, _ := r["msg"].(string); m == "Panic recovered" {
					panicRec = r
					break
				}
			}
			if panicRec == nil {
				t.Fatalf("expected 'Panic recovered' log record; got:\n%s", allLogs)
			}
			if got, _ := panicRec["panic_type"].(string); got != tc.wantPanicType {
				t.Errorf("panic_type = %q, want %q", got, tc.wantPanicType)
			}
			if got, _ := panicRec["path"].(string); got != "/api/v1/test-panic" {
				t.Errorf("path = %q, want %q", got, "/api/v1/test-panic")
			}
			if _, hasErr := panicRec["error"]; hasErr {
				t.Errorf("log record must not carry raw 'error' attribute: %#v", panicRec)
			}
			if _, hasPanic := panicRec["panic"]; hasPanic {
				t.Errorf("log record must not carry raw 'panic' attribute: %#v", panicRec)
			}
		})
	}
}
