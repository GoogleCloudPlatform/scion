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

package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
)

func newTestAppRefHandler(t *testing.T, ft *fakeTmux, nowFn func() time.Time, runID string) *Handler {
	t.Helper()
	dir := t.TempDir()
	return New(Options{
		KickTokenRefresh: func() {},
		Deliver: &DeliverOptions{
			Runner:              ft,
			Now:                 nowFn,
			Sleep:               func(_ context.Context, _ time.Duration) bool { return true },
			ReadyPollInterval:   time.Millisecond,
			ConfirmPollInterval: time.Millisecond,
			Getenv: func(k string) string {
				switch k {
				case "SCION_HARNESS_READY":
					return "delay:0"
				case "SCION_RUN_ID":
					return runID
				default:
					return ""
				}
			},
			InitRunPath:       filepath.Join(dir, "init-run"),
			ReadyMarkerPath:   filepath.Join(dir, "ready"),
			ReadyTimedOutPath: filepath.Join(dir, "ready-timedout"),
			PromptEventsPath:  filepath.Join(dir, "prompt-events"),
			LockPath:          filepath.Join(dir, "deliver.lock"),
			AgentInfoPath:     filepath.Join(dir, "agent-info.json"),
			IsBusy:            func() bool { return false },
		},
	})
}

func postAppRef(h http.Handler, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Prefix+agentcontrol.RouteDeliverAppReference, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDeliverAppReference_AdvertisedAndInjectsFixedInstruction(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ft := &fakeTmux{sessionCreated: "1700000000", paneOut: "> "}
	h := newTestAppRefHandler(t, ft, func() time.Time { return now }, "run-1")

	if !slices.Contains(h.Routes(), agentcontrol.RouteDeliverAppReference) {
		t.Fatalf("Routes() = %v, want %q advertised", h.Routes(), agentcontrol.RouteDeliverAppReference)
	}

	artID := "11111111-1111-4111-8111-111111111111"
	reqID := "22222222-2222-4222-8222-222222222222"
	payload, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-1",
		ArtifactID:     artID,
		RequestID:      reqID,
		DeliveryID:     "del-1",
		NotAfterUnixMS: now.Add(time.Minute).UnixMilli(),
	})

	rec := postAppRef(h, payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200", rec.Code, rec.Body.String())
	}
	resp, err := agentcontrol.DecodeAppReferenceResponse(rec.Body.Bytes())
	if err != nil || resp.Outcome != agentcontrol.AppOutcomeAccepted {
		t.Fatalf("resp = (%+v, %v), want accepted", resp, err)
	}

	ft.mu.Lock()
	stdinCopies := append([]string(nil), ft.stdin...)
	ft.mu.Unlock()
	if len(stdinCopies) != 1 {
		t.Fatalf("expected 1 load-buffer call, got %d", len(stdinCopies))
	}
	wantText, _ := agentcontrol.RenderAppReferenceInstruction(artID, reqID)
	if stdinCopies[0] != wantText {
		t.Fatalf("injected text = %q, want %q", stdinCopies[0], wantText)
	}

	// Identical replay returns cached 200 accepted without a second paste.
	rec2 := postAppRef(h, payload)
	if rec2.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", rec2.Code)
	}
	ft.mu.Lock()
	stdinCount := len(ft.stdin)
	ft.mu.Unlock()
	if stdinCount != 1 {
		t.Fatalf("replay must not re-inject, got %d load-buffer calls", stdinCount)
	}

	// Same (route, broker_id, delivery_id) with different request_id is rejected 409 invalid.
	conflictPayload, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-1",
		ArtifactID:     artID,
		RequestID:      "33333333-3333-4333-8333-333333333333",
		DeliveryID:     "del-1",
		NotAfterUnixMS: now.Add(time.Minute).UnixMilli(),
	})
	rec3 := postAppRef(h, conflictPayload)
	if rec3.Code != http.StatusConflict {
		t.Fatalf("conflicting replay status = %d, want 409", rec3.Code)
	}
	resp3, _ := agentcontrol.DecodeAppReferenceResponse(rec3.Body.Bytes())
	if resp3.Outcome != agentcontrol.AppOutcomeInvalid {
		t.Fatalf("conflicting replay outcome = %q, want invalid", resp3.Outcome)
	}
	ft.mu.Lock()
	if len(ft.stdin) != 1 {
		t.Fatalf("conflicting replay must not inject, got %d calls", len(ft.stdin))
	}
	ft.mu.Unlock()
}

func TestDeliverAppReference_RunReplacementAndDeadlineAndBusy(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ft := &fakeTmux{sessionCreated: "1700000000", paneOut: "> "}
	h := newTestAppRefHandler(t, ft, func() time.Time { return now }, "run-current")

	// Stale run_id rejected with 409 invalid and zero injection.
	staleBody, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-old",
		ArtifactID:     "11111111-1111-4111-8111-111111111111",
		RequestID:      "22222222-2222-4222-8222-222222222222",
		DeliveryID:     "del-stale",
		NotAfterUnixMS: now.Add(time.Minute).UnixMilli(),
	})
	rec := postAppRef(h, staleBody)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale run status = %d, want 409", rec.Code)
	}

	// Expired not_after_unix_ms rejected before paste with 408 deferred.
	expiredBody, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-current",
		ArtifactID:     "11111111-1111-4111-8111-111111111111",
		RequestID:      "22222222-2222-4222-8222-222222222222",
		DeliveryID:     "del-exp",
		NotAfterUnixMS: now.Add(-time.Second).UnixMilli(),
	})
	recExp := postAppRef(h, expiredBody)
	if recExp.Code != http.StatusRequestTimeout {
		t.Fatalf("expired status = %d, want 408", recExp.Code)
	}

	// Oversized (>4 KiB) rejected with 413 invalid.
	recBig := postAppRef(h, []byte(strings.Repeat(" ", agentcontrol.MaxAppReferenceRequestBytes+10)))
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", recBig.Code)
	}

	// Concurrent delivery returns 409 busy without double-pasting.
	block := make(chan struct{})
	entered := make(chan struct{})
	ftBusy := &fakeTmux{sessionCreated: "1700000000", paneOut: "> ", block: block, entered: entered}
	hBusy := newTestAppRefHandler(t, ftBusy, func() time.Time { return now }, "run-current")

	body1, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-current",
		ArtifactID:     "11111111-1111-4111-8111-111111111111",
		RequestID:      "22222222-2222-4222-8222-222222222222",
		DeliveryID:     "del-a",
		NotAfterUnixMS: now.Add(time.Minute).UnixMilli(),
	})
	body2, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-current",
		ArtifactID:     "11111111-1111-4111-8111-111111111111",
		RequestID:      "33333333-3333-4333-8333-333333333333",
		DeliveryID:     "del-b",
		NotAfterUnixMS: now.Add(time.Minute).UnixMilli(),
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = postAppRef(hBusy, body1)
	}()
	<-entered

	recBusy := postAppRef(hBusy, body2)
	close(block)
	wg.Wait()

	if recBusy.Code != http.StatusConflict {
		t.Fatalf("concurrent busy status = %d, want 409", recBusy.Code)
	}
	respBusy, _ := agentcontrol.DecodeAppReferenceResponse(recBusy.Body.Bytes())
	if respBusy.Outcome != agentcontrol.AppOutcomeBusy {
		t.Fatalf("concurrent busy outcome = %q, want busy", respBusy.Outcome)
	}
}

func TestDeliverAppReference_PartialDeliveryIsAmbiguous(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	// paste-buffer succeeds, then send-keys fails -> post-paste partial => ambiguous.
	ft := &fakeTmux{
		sessionCreated: "1700000000",
		paneOut:        "> ",
		fail:           map[string]error{"send-keys": errors.New("tmux send-keys failed")},
	}
	h := newTestAppRefHandler(t, ft, func() time.Time { return now }, "run-1")

	body, _ := json.Marshal(agentcontrol.DeliverAppReferenceRequest{
		V:              1,
		BrokerID:       "broker-1",
		RunID:          "run-1",
		ArtifactID:     "11111111-1111-4111-8111-111111111111",
		RequestID:      "22222222-2222-4222-8222-222222222222",
		DeliveryID:     "del-partial",
		NotAfterUnixMS: now.Add(time.Minute).UnixMilli(),
	})
	rec := postAppRef(h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial status = %d, want 200", rec.Code)
	}
	resp, err := agentcontrol.DecodeAppReferenceResponse(rec.Body.Bytes())
	if err != nil || resp.Outcome != agentcontrol.AppOutcomeAmbiguous {
		t.Fatalf("partial outcome = (%+v, %v), want ambiguous", resp, err)
	}
}
