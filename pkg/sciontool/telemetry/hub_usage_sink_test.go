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

package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// httptestPostFunc builds a UsageIngestPostFunc posting JSON to srvURL with
// X-Scion-Agent-Token auth, matching pkg/sciontool/hub.Client.PostUsageEvents.
func httptestPostFunc(srvURL, agentID, token string) UsageIngestPostFunc {
	client := &http.Client{Timeout: 5 * time.Second}
	endpoint := srvURL + telemetrycontract.UsageIngestAgentPath(agentID)
	return func(ctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		if req.Events == nil {
			req.Events = []telemetrycontract.UsageEvent{}
		}
		body, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("X-Scion-Agent-Token", token)
		resp, err := client.Do(httpReq)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err := fmt.Errorf("hub HTTP %d: %s", resp.StatusCode, string(respBody))
			if resp.StatusCode == http.StatusNotFound {
				return nil, fmt.Errorf("%w: %v", ErrUsageIngestRevoked, err)
			}
			if resp.StatusCode == http.StatusRequestEntityTooLarge {
				return nil, fmt.Errorf("%w: %v", ErrPayloadTooLarge, err)
			}
			if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
				return nil, PermanentSendError(err)
			}
			return nil, err
		}
		var out telemetrycontract.UsageIngestResponse
		if len(bytes.TrimSpace(respBody)) > 0 {
			if err := json.Unmarshal(respBody, &out); err != nil {
				return nil, err
			}
		}
		return &out, nil
	}
}

func TestHubUsageSink_BatchLimitsEventsAndBytes(t *testing.T) {
	t.Run("max batch events and ACK removes outbox entries", func(t *testing.T) {
		var mu sync.Mutex
		var batchSizes []int
		var receivedIDs []string
		var receivedSeqs []int64
		var receivedEpochs []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("X-Scion-Agent-Token"); got != "tok-1" {
				t.Errorf("X-Scion-Agent-Token = %q, want tok-1", got)
			}
			var req telemetrycontract.UsageIngestRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			if len(req.Events) > 0 {
				batchSizes = append(batchSizes, len(req.Events))
				for _, ev := range req.Events {
					receivedIDs = append(receivedIDs, ev.EventID)
					receivedSeqs = append(receivedSeqs, ev.ProducerSeq)
					receivedEpochs = append(receivedEpochs, ev.ProducerEpoch)
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
				Accepted: len(req.Events),
			})
		}))
		defer srv.Close()

		o := testOutbox(t)
		var wantIDs []string
		for i := 1; i <= 5; i++ {
			ev := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, fmt.Sprintf("cmp1:%d", i), int64(i*10)), AppendWritten)
			wantIDs = append(wantIDs, ev.EventID)
		}

		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:          "run-1",
			HubID:          "hub-1",
			MaxBatchEvents: 2,
			MaxBatchBytes:  telemetrycontract.UsageIngestMaxBatchBytes,
		})
		d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

		sent := d.RunOnce(context.Background())
		if sent != 5 {
			t.Fatalf("sent = %d, want 5", sent)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(batchSizes) != 3 || batchSizes[0] != 2 || batchSizes[1] != 2 || batchSizes[2] != 1 {
			t.Errorf("batchSizes = %v, want [2 2 1]", batchSizes)
		}
		if len(receivedIDs) != 5 {
			t.Fatalf("received %d events, want 5", len(receivedIDs))
		}
		for i := range wantIDs {
			if receivedIDs[i] != wantIDs[i] {
				t.Errorf("event[%d] ID = %q, want %q", i, receivedIDs[i], wantIDs[i])
			}
			if receivedSeqs[i] != int64(i+1) {
				t.Errorf("event[%d] producer_seq = %d, want %d", i, receivedSeqs[i], i+1)
			}
			if receivedEpochs[i] == "" || receivedEpochs[i] != receivedEpochs[0] {
				t.Errorf("event[%d] producer_epoch = %q, want non-empty uniform epoch", i, receivedEpochs[i])
			}
		}

		// ACK must remove ready files and leave PendingBytes == 0.
		ledger, err := o.LedgerSnapshot()
		if err != nil {
			t.Fatalf("LedgerSnapshot: %v", err)
		}
		if ledger.PendingBytes != 0 {
			t.Errorf("PendingBytes = %d after ACK, want 0", ledger.PendingBytes)
		}
		ready, err := o.readyFiles()
		if err != nil {
			t.Fatalf("readyFiles: %v", err)
		}
		if len(ready) != 0 {
			t.Errorf("ready files remaining after ACK = %v, want empty", ready)
		}
	})

	t.Run("max batch bytes enforced on HTTP body", func(t *testing.T) {
		const maxBytes = 1400
		var mu sync.Mutex
		var bodySizes []int
		totalEvents := 0

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req telemetrycontract.UsageIngestRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			if len(req.Events) > 0 {
				bodySizes = append(bodySizes, len(raw))
				totalEvents += len(req.Events)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
				Accepted: len(req.Events),
			})
		}))
		defer srv.Close()

		o := testOutbox(t)
		for i := 1; i <= 4; i++ {
			mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, fmt.Sprintf("cmp1:bytes-%d", i), int64(i)), AppendWritten)
		}

		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:          "run-1",
			HubID:          "hub-1",
			MaxBatchEvents: 500,
			MaxBatchBytes:  maxBytes,
		})
		d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

		if sent := d.RunOnce(context.Background()); sent != 4 {
			t.Fatalf("sent = %d, want 4", sent)
		}

		mu.Lock()
		defer mu.Unlock()
		if totalEvents != 4 {
			t.Fatalf("totalEvents = %d, want 4", totalEvents)
		}
		if len(bodySizes) < 2 {
			t.Errorf("expected multiple batches under %d byte cap, got %d batch(es): %v", maxBytes, len(bodySizes), bodySizes)
		}
		for i, sz := range bodySizes {
			if sz > maxBytes {
				t.Errorf("batch[%d] body size = %d > maxBytes %d", i, sz, maxBytes)
			}
		}
	})
}

func TestHubUsageSink_LostACKIdempotentReplay(t *testing.T) {
	var attempts atomic.Int32
	var mu sync.Mutex
	var attemptEventIDs [][]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.Events) == 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{})
			return
		}
		ids := make([]string, len(req.Events))
		for i, ev := range req.Events {
			ids[i] = ev.EventID
		}
		mu.Lock()
		attemptEventIDs = append(attemptEventIDs, ids)
		mu.Unlock()

		// First attempt: simulate lost ACK (503 transient failure after Hub saw the events).
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("transient"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted:   0,
			Duplicates: len(req.Events),
		})
	}))
	defer srv.Close()

	o := testOutbox(t)
	ev1 := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:r1", 10), AppendWritten)
	ev2 := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:r2", 20), AppendWritten)

	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		Post:  httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID: "run-1",
	})
	d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))
	clock := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return clock }

	// First drain: lost ACK -> 0 sent, backoff engaged, outbox still pending.
	if sent := d.RunOnce(context.Background()); sent != 0 {
		t.Fatalf("first drain sent = %d, want 0", sent)
	}
	if d.Backoff() != analyticsBackoffMin {
		t.Errorf("backoff = %v, want %v", d.Backoff(), analyticsBackoffMin)
	}
	if o.Stats().PendingBytes == 0 {
		t.Fatal("PendingBytes must remain non-zero after lost ACK")
	}

	// Within backoff: no resend yet.
	d.RunOnce(context.Background())
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts during backoff = %d, want 1", got)
	}

	// Advance past backoff: resend yields identical event IDs and clears outbox.
	clock = clock.Add(2 * time.Second)
	if sent := d.RunOnce(context.Background()); sent != 2 {
		t.Fatalf("retry drain sent = %d, want 2", sent)
	}
	if d.Backoff() != 0 {
		t.Errorf("backoff after recovery = %v, want 0", d.Backoff())
	}
	if o.Stats().PendingBytes != 0 {
		t.Errorf("PendingBytes = %d after ACK, want 0", o.Stats().PendingBytes)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(attemptEventIDs) != 2 {
		t.Fatalf("attempts recorded = %d, want 2", len(attemptEventIDs))
	}
	for i, want := range []string{ev1.EventID, ev2.EventID} {
		if attemptEventIDs[0][i] != want || attemptEventIDs[1][i] != want {
			t.Errorf("event[%d] mismatch across replay: attempt1=%q attempt2=%q want=%q",
				i, attemptEventIDs[0][i], attemptEventIDs[1][i], want)
		}
	}
}

func TestHubUsageSink_KillRestartReplayFromWAL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")

	// Process 1: append 4 events, drain batch 1 (2 events) OK, fail batch 2 (simulating kill mid-drain).
	var batchNum atomic.Int32
	var mu sync.Mutex
	var deliveredIDs []string
	var deliveredEpochs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.Events) == 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{})
			return
		}
		if batchNum.Add(1) == 2 {
			// Simulate network failure / kill before ACK of batch 2.
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		mu.Lock()
		for _, ev := range req.Events {
			deliveredIDs = append(deliveredIDs, ev.EventID)
			deliveredEpochs = append(deliveredEpochs, ev.ProducerEpoch)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted: len(req.Events),
		})
	}))
	defer srv.Close()

	o1, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(1): %v", err)
	}
	var wantIDs []string
	for i := 1; i <= 4; i++ {
		ev := mustAppend(t, o1, draftUsage(telemetrycontract.SourceIdentityComposite, fmt.Sprintf("cmp1:wal-%d", i), int64(i)), AppendWritten)
		wantIDs = append(wantIDs, ev.EventID)
	}
	ledger1, err := o1.LedgerSnapshot()
	if err != nil {
		t.Fatalf("LedgerSnapshot(1): %v", err)
	}

	sink1 := NewHubUsageSink(o1, HubUsageSinkConfig{
		Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:          "run-1",
		MaxBatchEvents: 2,
	})
	d1 := NewHubAnalyticsDrainer(o1, sink1, trustedHub("hub-1"))
	if sent := d1.RunOnce(context.Background()); sent != 2 {
		t.Fatalf("process 1 sent = %d, want 2 (batch 1 ACKed, batch 2 failed)", sent)
	}
	// Process 1 "dies" without Stop.

	// Process 2: reopen same WAL directory and drain remaining events.
	o2, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(2): %v", err)
	}
	sink2 := NewHubUsageSink(o2, HubUsageSinkConfig{
		Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:          "run-1",
		MaxBatchEvents: 2,
	})
	d2 := NewHubAnalyticsDrainer(o2, sink2, trustedHub("hub-1"))
	if sent := d2.RunOnce(context.Background()); sent != 2 {
		t.Fatalf("process 2 replay sent = %d, want 2", sent)
	}
	if o2.Stats().PendingBytes != 0 {
		t.Errorf("PendingBytes after replay = %d, want 0", o2.Stats().PendingBytes)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(deliveredIDs) != 4 {
		t.Fatalf("delivered = %d, want 4", len(deliveredIDs))
	}
	for i := range wantIDs {
		if deliveredIDs[i] != wantIDs[i] {
			t.Errorf("delivered[%d] = %q, want %q", i, deliveredIDs[i], wantIDs[i])
		}
		if deliveredEpochs[i] != ledger1.Epoch {
			t.Errorf("delivered[%d] epoch = %q, want persisted %q", i, deliveredEpochs[i], ledger1.Epoch)
		}
	}
}

func TestHubUsageSink_RejectedEventsDeadLetteredNotRetried(t *testing.T) {
	var mu sync.Mutex
	var batchesReceived int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.Events) == 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{})
			return
		}
		mu.Lock()
		batchesReceived++
		mu.Unlock()
		// Reject index 1 permanently, accept indices 0 and 2.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted: 2,
			Rejected: []telemetrycontract.UsageIngestRejection{
				{
					Index:   1,
					EventID: req.Events[1].EventID,
					Code:    telemetrycontract.UsageRejectInvalidEvent,
					Reason:  "invalid field",
				},
			},
		})
	}))
	defer srv.Close()

	o := testOutbox(t)
	mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:ok-0", 1), AppendWritten)
	badEv := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:bad-1", 2), AppendWritten)
	mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:ok-2", 3), AppendWritten)

	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		Post:  httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID: "run-1",
	})
	d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

	if sent := d.RunOnce(context.Background()); sent != 2 {
		t.Fatalf("sent = %d, want 2 (1 rejected)", sent)
	}
	// Second RunOnce must NOT retry the rejected event.
	if sent := d.RunOnce(context.Background()); sent != 0 {
		t.Fatalf("second RunOnce sent = %d, want 0", sent)
	}

	mu.Lock()
	gotBatches := batchesReceived
	mu.Unlock()
	if gotBatches != 1 {
		t.Errorf("batchesReceived = %d, want 1 (rejected event must not loop)", gotBatches)
	}

	ledger, err := o.LedgerSnapshot()
	if err != nil {
		t.Fatalf("LedgerSnapshot: %v", err)
	}
	if ledger.DeadLettersTotal != 1 {
		t.Errorf("DeadLettersTotal = %d, want 1", ledger.DeadLettersTotal)
	}
	if ledger.PendingBytes != 0 {
		t.Errorf("PendingBytes = %d, want 0", ledger.PendingBytes)
	}
	deadData, err := os.ReadFile(filepath.Join(o.Dir(), "dead_letter.jsonl"))
	if err != nil {
		t.Fatalf("read dead_letter.jsonl: %v", err)
	}
	deadLines := nonEmptyLines(deadData)
	if len(deadLines) != 1 || decodeUsage(t, deadLines[0]).EventID != badEv.EventID {
		t.Errorf("dead_letter.jsonl = %v, want single line for %q", deadLines, badEv.EventID)
	}
}

func TestHubUsageSink_HeartbeatCadenceAndFields(t *testing.T) {
	var mu sync.Mutex
	var requests []telemetrycontract.UsageIngestRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted: len(req.Events),
		})
	}))
	defer srv.Close()

	o := testOutbox(t)
	ledger, err := o.LedgerSnapshot()
	if err != nil {
		t.Fatalf("LedgerSnapshot: %v", err)
	}
	signals := []string{"calls", "input", "output", "cache_read", "cache_write"}
	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		Post:              httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:             "run-hb",
		HeartbeatInterval: 60 * time.Second,
		SupportedSignals:  func() []string { return signals },
	})
	clock := time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC)
	sink.now = func() time.Time { return clock }

	d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))
	d.now = func() time.Time { return clock }

	// t=0: initial empty heartbeat sent immediately.
	d.RunOnce(context.Background())
	// t=30s: not due yet.
	clock = clock.Add(30 * time.Second)
	d.RunOnce(context.Background())
	// t=60s: second empty heartbeat due.
	clock = clock.Add(30 * time.Second)
	d.RunOnce(context.Background())

	// Append an event at t=70s -> non-empty batch advances producer_seq & last_source_activity_at.
	clock = clock.Add(10 * time.Second)
	mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:hb-1", 42), AppendWritten)
	d.RunOnce(context.Background())

	// t=100s (30s after batch): heartbeat timer was reset by batch -> no heartbeat yet.
	clock = clock.Add(30 * time.Second)
	d.RunOnce(context.Background())

	// t=130s (60s after batch): heartbeat due with updated producer_seq=1 and last_source_activity_at.
	clock = clock.Add(30 * time.Second)
	d.RunOnce(context.Background())

	mu.Lock()
	defer mu.Unlock()
	// Expect: [0] initial HB, [1] t=60s HB, [2] t=70s batch (1 event), [3] t=130s HB.
	if len(requests) != 4 {
		t.Fatalf("requests count = %d, want 4: %+v", len(requests), requests)
	}
	hb0 := requests[0]
	if len(hb0.Events) != 0 || hb0.ProducerEpoch != ledger.Epoch || hb0.ProducerSeq != 0 || hb0.RunID != "run-hb" {
		t.Errorf("initial HB = %+v", hb0)
	}
	if len(hb0.SupportedSignals) != len(signals) {
		t.Errorf("initial HB supported_signals = %v, want %v", hb0.SupportedSignals, signals)
	}
	hbLast := requests[3]
	if len(hbLast.Events) != 0 {
		t.Errorf("final HB events = %d, want 0", len(hbLast.Events))
	}
	if hbLast.ProducerEpoch != ledger.Epoch || hbLast.ProducerSeq != 1 {
		t.Errorf("final HB epoch/seq = %q/%d, want %q/1", hbLast.ProducerEpoch, hbLast.ProducerSeq, ledger.Epoch)
	}
	if hbLast.LastSourceActivityAt == "" {
		t.Error("final HB missing last_source_activity_at after event activity")
	}
	if len(hbLast.SupportedSignals) != len(signals) {
		t.Errorf("final HB supported_signals = %v, want %v", hbLast.SupportedSignals, signals)
	}
}

func TestHubUsageSink_ShutdownDrain(t *testing.T) {
	var failFirst atomic.Bool
	failFirst.Store(true)
	var mu sync.Mutex
	var delivered int
	var finalStates []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if failFirst.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		delivered += len(req.Events)
		if req.FinalState != "" {
			finalStates = append(finalStates, req.FinalState)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted: len(req.Events),
		})
	}))
	defer srv.Close()

	o := testOutbox(t)
	_, _ = o.PinHubID("hub-1")
	mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:shut-1", 5), AppendWritten)

	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		Post:          httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:         "run-shut",
		DrainInterval: time.Hour,
	})
	d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

	// Trigger backoff via failed RunOnce.
	d.RunOnce(context.Background())
	if d.Backoff() == 0 {
		t.Fatal("expected backoff after transient failure")
	}

	// Recover Hub and invoke Stop: must ignore backoff, drain immediately, and send final_state="final".
	failFirst.Store(false)
	d.Start(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.Stop(ctx)

	mu.Lock()
	defer mu.Unlock()
	if delivered != 1 {
		t.Errorf("shutdown drain delivered = %d, want 1", delivered)
	}
	if len(finalStates) != 1 || finalStates[0] != telemetrycontract.MeterFinalStateFinal {
		t.Errorf("finalStates = %v, want [%q]", finalStates, telemetrycontract.MeterFinalStateFinal)
	}
	if o.Stats().PendingBytes != 0 {
		t.Errorf("PendingBytes after shutdown drain = %d, want 0", o.Stats().PendingBytes)
	}
}

// O1: a failed final drain (Hub 5xx at shutdown) or remaining pending bytes at
// shutdown must send final_state="incomplete" rather than "final".
func TestHubUsageSink_ShutdownDrainIncomplete(t *testing.T) {
	t.Run("failed final drain (Hub 5xx) sends final_state=incomplete", func(t *testing.T) {
		var mu sync.Mutex
		var finalStates []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req telemetrycontract.UsageIngestRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// Fail event batches with 503 during shutdown drain, but accept the
			// final heartbeat so we can observe its final_state.
			if len(req.Events) > 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("hub overloaded"))
				return
			}
			mu.Lock()
			if req.FinalState != "" {
				finalStates = append(finalStates, req.FinalState)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{})
		}))
		defer srv.Close()

		o := testOutbox(t)
		mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:shut-inc-5xx", 1), AppendWritten)

		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:          httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:         "run-shut-5xx",
			DrainInterval: time.Hour,
		})
		d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d.Stop(ctx)

		mu.Lock()
		defer mu.Unlock()
		if len(finalStates) != 1 || finalStates[0] != telemetrycontract.MeterFinalStateIncomplete {
			t.Fatalf("finalStates = %v, want [%q]", finalStates, telemetrycontract.MeterFinalStateIncomplete)
		}
		if o.Stats().PendingBytes == 0 {
			t.Error("expected PendingBytes > 0 when final drain failed")
		}
	})

	t.Run("pending bytes remaining at shutdown sends final_state=incomplete", func(t *testing.T) {
		var mu sync.Mutex
		var finalStates []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req telemetrycontract.UsageIngestRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			if req.FinalState != "" {
				finalStates = append(finalStates, req.FinalState)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
		}))
		defer srv.Close()

		// With a nil hub resolver, provisional staging lines cannot be
		// finalized, so DrainBatch succeeds with 0 sent while PendingBytes > 0.
		o := testOutbox(t)
		mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:shut-inc-pending", 1), AppendWritten)

		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:          httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:         "run-shut-pending",
			DrainInterval: time.Hour,
		})
		d := NewHubAnalyticsDrainer(o, sink, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d.Stop(ctx)

		mu.Lock()
		defer mu.Unlock()
		if len(finalStates) != 1 || finalStates[0] != telemetrycontract.MeterFinalStateIncomplete {
			t.Fatalf("finalStates = %v, want [%q]", finalStates, telemetrycontract.MeterFinalStateIncomplete)
		}
		if o.Stats().PendingBytes == 0 {
			t.Error("expected PendingBytes > 0 for unfinalized staging line")
		}
	})
}

// O3: in Hub-only mode, a 404 capability revocation detaches the native
// producer so subsequent native records are no-ops and do not grow
// analytics-outbox-hub or trip overflow counters.
func TestPipeline_HubOnlyRevocation404DetachesNativeProducer(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_USAGE_SOURCE", "native")
	t.Setenv("SCION_LAUNCH_ID", "run-hubonly-revoke")

	var hubCalls atomic.Int32
	revoked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil && len(req.Events) == 0 {
			// Accept any startup heartbeat that races ahead of Record 1 so
			// revocation is triggered deterministically by the event-1 drain POST.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{})
			return
		}
		hubCalls.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("revoked"))
		select {
		case revoked <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	cfg := &Config{
		Enabled:      true,
		CloudEnabled: false, // Hub-only mode (no GCP exporter)
		GRPCPort:     0,
		HTTPPort:     0,
	}
	p := NewWithConfig(cfg)
	agentHome := t.TempDir()
	p.SetAnalyticsOutbox(agentHome, 0, 0)
	p.SetHubUsageSink(HubUsageSinkConfig{
		Post:              httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:             "run-hubonly-revoke",
		HubID:             "hub-1",
		DrainInterval:     20 * time.Millisecond,
		HeartbeatInterval: time.Hour,
	})

	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Pipeline.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Stop(stopCtx)
	}()

	makeObs := func(id string) UsageObservation {
		return UsageObservation{
			SourceKind:      "claude.api_request",
			Identity:        telemetrycontract.SourceIdentityComposite,
			SourceEventID:   id,
			Status:          telemetrycontract.StatusSuccess,
			Calls:           1,
			Input:           int64Ptr(10),
			InputDerivation: telemetrycontract.InputDerivationReported,
			TokenStatus:     telemetrycontract.TokenStatusPartial,
		}
	}

	// Record event 1 to trigger a drain POST, which receives HTTP 404.
	if out, err := p.analytics.native.Record(makeObs("cmp1:ho-rev-1")); err != nil || out != AppendWritten {
		t.Fatalf("Record 1 = (%v, %v), want (AppendWritten, nil)", out, err)
	}

	// Wait until the drainer processes the 404 and marks Hub revoked.
	deadline := time.Now().Add(3 * time.Second)
	for !p.analytics.drainer.HubRevoked() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for HubRevoked() == true after 404")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if IsHubOutboxActive(agentHome) {
		t.Error("expected Hub outbox active marker to be removed after 404 revocation")
	}

	ledgerBefore, memBefore, ok, err := p.HubAnalyticsLedger()
	if !ok || err != nil {
		t.Fatalf("HubAnalyticsLedger before = ok:%v err:%v", ok, err)
	}
	if !p.analytics.native.disabled.Load() {
		t.Fatal("expected native producer to be detached before HubRevoked() became visible")
	}

	// Subsequent native records must be no-ops: no new seqs, no appends, no overflow, no errors.
	for i := 2; i <= 50; i++ {
		if out, err := p.analytics.native.Record(makeObs(fmt.Sprintf("cmp1:ho-rev-%d", i))); err != nil || out != AppendDisabled {
			t.Fatalf("Record %d after revocation = (%v, %v), want (AppendDisabled, nil)", i, out, err)
		}
	}

	ledgerAfter, memAfter, ok, err := p.HubAnalyticsLedger()
	if !ok || err != nil {
		t.Fatalf("HubAnalyticsLedger after = ok:%v err:%v", ok, err)
	}
	if ledgerAfter.LastSeq != ledgerBefore.LastSeq {
		t.Errorf("Hub outbox LastSeq advanced after 404 revocation: %d -> %d (native producer was not detached)", ledgerBefore.LastSeq, ledgerAfter.LastSeq)
	}
	if memAfter.Appended != memBefore.Appended {
		t.Errorf("Hub outbox Appended advanced after 404 revocation: %d -> %d", memBefore.Appended, memAfter.Appended)
	}
	if memAfter.Overflow != 0 || ledgerAfter.OverflowTotal != 0 {
		t.Errorf("overflow = %d (persisted %d), want 0 after revocation", memAfter.Overflow, ledgerAfter.OverflowTotal)
	}
}

// testHubUsageIngestLedger models Hub (hub_id, event_id) deduplication
// (matching UsageLedgerStore.IngestUsageBatch's ON CONFLICT (hub_id, event_id)
// DO NOTHING contract) while recording raw wire deliveries and signaling when
// the shutdown final_state="final" drain completes.
type testHubUsageIngestLedger struct {
	mu            sync.Mutex
	requests      []telemetrycontract.UsageIngestRequest
	wireEvents    []telemetrycontract.UsageEvent
	dedupedByID   map[string]telemetrycontract.UsageEvent
	dedupedOrder  []string
	duplicates    int
	sawFinal      bool
	finalOnce     sync.Once
	finalReceived chan struct{}
}

func newTestHubUsageIngestLedger() *testHubUsageIngestLedger {
	return &testHubUsageIngestLedger{
		dedupedByID:   make(map[string]telemetrycontract.UsageEvent),
		finalReceived: make(chan struct{}),
	}
}

func (l *testHubUsageIngestLedger) ingest(req telemetrycontract.UsageIngestRequest) (accepted, duplicates int) {
	l.mu.Lock()
	l.requests = append(l.requests, req)
	for _, ev := range req.Events {
		l.wireEvents = append(l.wireEvents, ev)
		if _, exists := l.dedupedByID[ev.EventID]; exists {
			duplicates++
			l.duplicates++
			continue
		}
		l.dedupedByID[ev.EventID] = ev
		l.dedupedOrder = append(l.dedupedOrder, ev.EventID)
		accepted++
	}
	isFinal := req.FinalState == telemetrycontract.MeterFinalStateFinal
	if isFinal {
		l.sawFinal = true
	}
	l.mu.Unlock()
	if isFinal {
		l.finalOnce.Do(func() { close(l.finalReceived) })
	}
	return accepted, duplicates
}

func (l *testHubUsageIngestLedger) snapshot() (wire []telemetrycontract.UsageEvent, deduped []telemetrycontract.UsageEvent, duplicates int, sawFinal bool, reqs []telemetrycontract.UsageIngestRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	wire = append([]telemetrycontract.UsageEvent(nil), l.wireEvents...)
	deduped = make([]telemetrycontract.UsageEvent, 0, len(l.dedupedOrder))
	for _, id := range l.dedupedOrder {
		deduped = append(deduped, l.dedupedByID[id])
	}
	reqs = append([]telemetrycontract.UsageIngestRequest(nil), l.requests...)
	return wire, deduped, l.duplicates, l.sawFinal, reqs
}

func TestPipeline_HubSinkEnablesOutboxWithoutGCPExporter(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_USAGE_SOURCE", "native")

	ledger := newTestHubUsageIngestLedger()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		accepted, duplicates := ledger.ingest(req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted:   accepted,
			Duplicates: duplicates,
		})
	}))
	defer srv.Close()

	cfg := &Config{
		Enabled:      true,
		CloudEnabled: false, // No GCP exporter!
		GRPCPort:     0,
		HTTPPort:     0,
	}
	p := NewWithConfig(cfg)
	agentHome := t.TempDir()
	p.SetAnalyticsOutbox(agentHome, 0, 0)
	p.SetHubUsageSink(HubUsageSinkConfig{
		Post:              httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:             "run-nogcp",
		HubID:             "hub-1",
		DrainInterval:     50 * time.Millisecond,
		HeartbeatInterval: time.Hour,
	})

	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Pipeline.Start: %v", err)
	}
	hubOutbox := p.analytics.drainer.HubOutbox()
	if _, ok, reason := p.AnalyticsDiagnostics(); !ok || reason != "" {
		t.Fatalf("AnalyticsDiagnostics() = ok:%v reason:%q, want ok:true reason:\"\" without GCP exporter", ok, reason)
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".scion", "analytics-outbox")); !os.IsNotExist(err) {
		t.Errorf("Hub-only mode must not create legacy GCP outbox dir")
	}
	if _, err := os.Stat(HubAnalyticsOutboxDirFor(agentHome)); err != nil {
		t.Errorf("Hub-only mode must create Hub outbox dir %q: %v", HubAnalyticsOutboxDirFor(agentHome), err)
	}
	if !IsHubOutboxActive(agentHome) {
		t.Errorf("Hub-only mode must mark Hub outbox active on disk")
	}

	// Verify hook helper also enables when EnvUsageHubIngest=1 without GCP exporter.
	t.Setenv(EnvUsageHubIngest, "")
	if AnalyticsEnabledForHooks(cfg) {
		t.Error("AnalyticsEnabledForHooks should be false when SCION_USAGE_HUB_INGEST is unset and no GCP exporter")
	}
	t.Setenv(EnvUsageHubIngest, "1")
	if !AnalyticsEnabledForHooks(cfg) {
		t.Error("AnalyticsEnabledForHooks should be true when SCION_USAGE_HUB_INGEST=1 even without GCP exporter")
	}

	// Record an event via the pipeline's native analytics producer and stop to force shutdown drain.
	if _, err := p.analytics.native.Record(UsageObservation{
		SourceKind:      "claude.api_request",
		Identity:        telemetrycontract.SourceIdentityComposite,
		SourceEventID:   "cmp1:nogcp-1",
		Status:          telemetrycontract.StatusSuccess,
		Calls:           1,
		Input:           int64Ptr(100),
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     telemetrycontract.TokenStatusPartial,
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Pipeline.Stop: %v", err)
	}

	// Wait for the shutdown drain-complete signal and ensure all HTTP handlers
	// (including any canceled in-flight periodic POST) have finished before
	// inspecting the ledger.
	select {
	case <-ledger.finalReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown final_state=final drain signal")
	}
	srv.Close()

	wireEvents, dedupedEvents, _, sawFinal, gotRequests := ledger.snapshot()
	if len(wireEvents) < 1 {
		t.Fatalf("wireEvents drained to Hub = %d, want >= 1", len(wireEvents))
	}
	for i, ev := range wireEvents {
		if ev.EventID == "" {
			t.Errorf("wireEvents[%d].EventID is empty; idempotent shutdown replay requires a non-empty event_id", i)
		}
	}
	if len(dedupedEvents) != 1 {
		t.Fatalf("unique events drained to Hub = %d (from %d wire deliveries), want 1", len(dedupedEvents), len(wireEvents))
	}
	if dedupedEvents[0].SourceEventID != "cmp1:nogcp-1" || dedupedEvents[0].Input == nil || *dedupedEvents[0].Input != 100 {
		t.Errorf("unexpected deduped event: source_event_id=%q input=%v", dedupedEvents[0].SourceEventID, dedupedEvents[0].Input)
	}
	if !sawFinal {
		t.Errorf("expected shutdown final_state=%q in requests: %+v", telemetrycontract.MeterFinalStateFinal, gotRequests)
	}
	if hubOutbox.Stats().PendingBytes != 0 {
		t.Errorf("Hub outbox PendingBytes after shutdown drain = %d, want 0", hubOutbox.Stats().PendingBytes)
	}
}

func TestPipeline_HubSinkWithoutGCPExporter_DeduplicatesShutdownReplay(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_USAGE_SOURCE", "native")

	ledger := newTestHubUsageIngestLedger()
	firstEventArrived := make(chan struct{})
	var firstOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		accepted, duplicates := ledger.ingest(req)
		if len(req.Events) > 0 {
			firstOnce.Do(func() {
				close(firstEventArrived)
				// Hold the initial periodic POST until Pipeline.Stop cancels
				// the client request context, deterministically reproducing the
				// at-least-once shutdown replay with the same immutable event_id.
				<-r.Context().Done()
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{
			Accepted:   accepted,
			Duplicates: duplicates,
		})
	}))
	defer srv.Close()

	cfg := &Config{
		Enabled:      true,
		CloudEnabled: false,
		GRPCPort:     0,
		HTTPPort:     0,
	}
	p := NewWithConfig(cfg)
	agentHome := t.TempDir()
	p.SetAnalyticsOutbox(agentHome, 0, 0)
	p.SetHubUsageSink(HubUsageSinkConfig{
		Post:              httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID:             "run-nogcp-replay",
		HubID:             "hub-1",
		DrainInterval:     20 * time.Millisecond,
		HeartbeatInterval: time.Hour,
	})

	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Pipeline.Start: %v", err)
	}
	hubOutbox := p.analytics.drainer.HubOutbox()

	if _, err := p.analytics.native.Record(UsageObservation{
		SourceKind:      "claude.api_request",
		Identity:        telemetrycontract.SourceIdentityComposite,
		SourceEventID:   "cmp1:nogcp-replay-1",
		Status:          telemetrycontract.StatusSuccess,
		Calls:           1,
		Input:           int64Ptr(100),
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     telemetrycontract.TokenStatusPartial,
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	select {
	case <-firstEventArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial periodic usage event POST")
	}

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Pipeline.Stop: %v", err)
	}

	select {
	case <-ledger.finalReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown final_state=final drain signal")
	}
	srv.Close()

	wireEvents, dedupedEvents, duplicates, sawFinal, gotRequests := ledger.snapshot()
	if len(wireEvents) != 2 {
		t.Fatalf("wireEvents drained to Hub = %d, want 2 (canceled in-flight POST + final flush replay)", len(wireEvents))
	}
	if wireEvents[0].EventID == "" {
		t.Fatal("first wire delivery had empty EventID")
	}
	if wireEvents[0].EventID != wireEvents[1].EventID {
		t.Fatalf("replay EventID = %q, want %q (must reuse immutable event_id for Hub deduplication)", wireEvents[1].EventID, wireEvents[0].EventID)
	}
	if duplicates != 1 {
		t.Errorf("duplicates = %d, want 1", duplicates)
	}
	if len(dedupedEvents) != 1 {
		t.Fatalf("unique events drained to Hub = %d, want 1", len(dedupedEvents))
	}
	if dedupedEvents[0].SourceEventID != "cmp1:nogcp-replay-1" || dedupedEvents[0].Input == nil || *dedupedEvents[0].Input != 100 {
		t.Errorf("unexpected deduped event: source_event_id=%q input=%v", dedupedEvents[0].SourceEventID, dedupedEvents[0].Input)
	}
	if !sawFinal {
		t.Errorf("expected shutdown final_state=%q in requests: %+v", telemetrycontract.MeterFinalStateFinal, gotRequests)
	}
	if hubOutbox.Stats().PendingBytes != 0 {
		t.Errorf("Hub outbox PendingBytes after shutdown drain = %d, want 0", hubOutbox.Stats().PendingBytes)
	}
}

func TestHubUsageSink_PermanentHTTPErrorDeadLetters(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("malformed"))
	}))
	defer srv.Close()

	o := testOutbox(t)
	mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:perm-1", 1), AppendWritten)

	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		Post:  httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID: "run-perm",
	})
	d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

	d.RunOnce(context.Background())
	// Permanent 400 dead-letters the batch and does not retry it on subsequent ticks.
	if o.Stats().PendingBytes != 0 {
		t.Errorf("PendingBytes = %d, want 0 after permanent error dead-letter", o.Stats().PendingBytes)
	}
	ledger, err := o.LedgerSnapshot()
	if err != nil {
		t.Fatalf("LedgerSnapshot: %v", err)
	}
	if ledger.DeadLettersTotal != 1 {
		t.Errorf("DeadLettersTotal = %d, want 1", ledger.DeadLettersTotal)
	}
}

// R1 (scenario d): rotating producer epoch on run change ensures a new run on
// a persisted agent home starts its sequence at 1 (no [1..N] gap from the
// previous run's sequences).
func TestHubUsageSink_RunChangeRotatesEpochAndResetsSeq(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	o1, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(1): %v", err)
	}

	var runAEpoch string
	for i := 1; i <= 3; i++ {
		ev := draftUsage(telemetrycontract.SourceIdentityComposite, fmt.Sprintf("cmp1:runA-%d", i), int64(i))
		ev.RunID = "run-A"
		mustAppend(t, o1, ev, AppendWritten)
		if runAEpoch == "" {
			runAEpoch = ev.ProducerEpoch
		}
		if ev.ProducerSeq != int64(i) {
			t.Fatalf("run-A event %d seq = %d, want %d", i, ev.ProducerSeq, i)
		}
	}

	// Reopen persisted outbox under a new run (run-B).
	var mu sync.Mutex
	var reqs []telemetrycontract.UsageIngestRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
	}))
	defer srv.Close()

	o2, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(2): %v", err)
	}
	sink2 := NewHubUsageSink(o2, HubUsageSinkConfig{
		Post:  httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID: "run-B",
	})

	ledger2, err := o2.LedgerSnapshot()
	if err != nil {
		t.Fatalf("LedgerSnapshot(2): %v", err)
	}
	if ledger2.Epoch == runAEpoch {
		t.Fatalf("epoch did not rotate on run change: still %q", ledger2.Epoch)
	}
	if ledger2.LastSeq != 0 {
		t.Fatalf("seq did not reset on run change: got %d, want 0", ledger2.LastSeq)
	}

	for i := 1; i <= 2; i++ {
		ev := draftUsage(telemetrycontract.SourceIdentityComposite, fmt.Sprintf("cmp1:runB-%d", i), int64(i))
		ev.RunID = "run-B"
		mustAppend(t, o2, ev, AppendWritten)
		if ev.ProducerEpoch != ledger2.Epoch {
			t.Errorf("run-B event %d epoch = %q, want %q", i, ev.ProducerEpoch, ledger2.Epoch)
		}
		if ev.ProducerSeq != int64(i) {
			t.Errorf("run-B event %d seq = %d, want %d (must start at 1)", i, ev.ProducerSeq, i)
		}
	}

	d2 := NewHubAnalyticsDrainer(o2, sink2, trustedHub("hub-1"))
	if sent := d2.RunOnce(context.Background()); sent != 5 {
		t.Fatalf("sent = %d, want 5", sent)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawRunB bool
	for _, req := range reqs {
		if req.RunID == "run-B" && len(req.Events) > 0 {
			sawRunB = true
			if req.ProducerEpoch != ledger2.Epoch {
				t.Errorf("run-B request epoch = %q, want %q", req.ProducerEpoch, ledger2.Epoch)
			}
			if req.Events[0].ProducerSeq != 1 || req.Events[1].ProducerSeq != 2 {
				t.Errorf("run-B event seqs = [%d, %d], want [1, 2]", req.Events[0].ProducerSeq, req.Events[1].ProducerSeq)
			}
		}
	}
	if !sawRunB {
		t.Fatalf("did not see run-B batch in requests: %+v", reqs)
	}
}

// R2: events appended under run A carry run_id=run-A; when replayed from the
// WAL by a restarted process configured for run B, the Hub request carries
// run-A for those events and run-B for new events.
func TestHubUsageSink_CrossRunWALReplayPreservesOriginalRunID(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_HARNESS", "claude")

	dir := filepath.Join(t.TempDir(), "outbox")
	o1, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(1): %v", err)
	}

	// Process 1 runs under SCION_LAUNCH_ID=run-A and crashes before draining.
	t.Setenv("SCION_LAUNCH_ID", "run-A")
	ua1 := NewUsageAnalytics(o1, telemetrycontract.UsageSourceNative)
	for i := 1; i <= 2; i++ {
		if _, err := ua1.Record(UsageObservation{
			SourceKind:      "claude.api_request",
			Identity:        telemetrycontract.SourceIdentityComposite,
			SourceEventID:   fmt.Sprintf("cmp1:cross-A-%d", i),
			Status:          telemetrycontract.StatusSuccess,
			Calls:           1,
			Input:           int64Ptr(int64(i * 10)),
			InputDerivation: telemetrycontract.InputDerivationReported,
			TokenStatus:     telemetrycontract.TokenStatusPartial,
		}); err != nil {
			t.Fatalf("Record(run-A, %d): %v", i, err)
		}
	}

	var mu sync.Mutex
	var reqs []telemetrycontract.UsageIngestRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
	}))
	defer srv.Close()

	// Process 2 restarts under run-B, appends one run-B event, and drains.
	t.Setenv("SCION_LAUNCH_ID", "run-B")
	o2, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(2): %v", err)
	}
	sink2 := NewHubUsageSink(o2, HubUsageSinkConfig{
		Post:  httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID: "run-B",
	})
	ua2 := NewUsageAnalytics(o2, telemetrycontract.UsageSourceNative)
	if _, err := ua2.Record(UsageObservation{
		SourceKind:      "claude.api_request",
		Identity:        telemetrycontract.SourceIdentityComposite,
		SourceEventID:   "cmp1:cross-B-1",
		Status:          telemetrycontract.StatusSuccess,
		Calls:           1,
		Input:           int64Ptr(99),
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     telemetrycontract.TokenStatusPartial,
	}); err != nil {
		t.Fatalf("Record(run-B): %v", err)
	}

	d2 := NewHubAnalyticsDrainer(o2, sink2, trustedHub("hub-1"))
	if sent := d2.RunOnce(context.Background()); sent != 3 {
		t.Fatalf("sent = %d, want 3", sent)
	}

	mu.Lock()
	defer mu.Unlock()
	var runACount, runBCount int
	for _, req := range reqs {
		if len(req.Events) == 0 {
			continue
		}
		switch req.RunID {
		case "run-A":
			for _, ev := range req.Events {
				if ev.RunID != "run-A" {
					t.Errorf("run-A batch carried event with RunID=%q", ev.RunID)
				}
				runACount++
			}
		case "run-B":
			for _, ev := range req.Events {
				if ev.RunID != "run-B" {
					t.Errorf("run-B batch carried event with RunID=%q", ev.RunID)
				}
				runBCount++
			}
		default:
			t.Errorf("unexpected req.RunID = %q", req.RunID)
		}
	}
	if runACount != 2 || runBCount != 1 {
		t.Errorf("got runACount=%d runBCount=%d, want 2 and 1", runACount, runBCount)
	}
}

// O2: HTTP 413 Payload Too Large must bisect multi-event batches instead of
// dead-lettering good events; only a single event that exceeds the limit on
// its own may be dead-lettered. Re-encoded JSON expansion is also proactively
// bisected.
func TestHubUsageSink_413BisectsBatchAndOnlyDeadLettersSingleOversizeEvent(t *testing.T) {
	t.Run("reactive 413 bisects multi-event batch without dead-lettering", func(t *testing.T) {
		var mu sync.Mutex
		var deliveredIDs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req telemetrycontract.UsageIngestRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(req.Events) > 1 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte("batch too large"))
				return
			}
			mu.Lock()
			for _, ev := range req.Events {
				deliveredIDs = append(deliveredIDs, ev.EventID)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
		}))
		defer srv.Close()

		o := testOutbox(t)
		var wantIDs []string
		for i := 1; i <= 4; i++ {
			ev := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, fmt.Sprintf("cmp1:413-%d", i), int64(i)), AppendWritten)
			wantIDs = append(wantIDs, ev.EventID)
		}

		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:          "run-413",
			MaxBatchEvents: 500,
			MaxBatchBytes:  telemetrycontract.UsageIngestMaxBatchBytes,
		})
		d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

		if sent := d.RunOnce(context.Background()); sent != 4 {
			t.Fatalf("sent = %d, want 4", sent)
		}
		ledger, err := o.LedgerSnapshot()
		if err != nil {
			t.Fatalf("LedgerSnapshot: %v", err)
		}
		if ledger.DeadLettersTotal != 0 {
			t.Errorf("DeadLettersTotal = %d, want 0 (no good event may be dead-lettered on 413)", ledger.DeadLettersTotal)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deliveredIDs) != 4 {
			t.Fatalf("delivered = %d, want 4", len(deliveredIDs))
		}
		for i, want := range wantIDs {
			if deliveredIDs[i] != want {
				t.Errorf("delivered[%d] = %q, want %q", i, deliveredIDs[i], want)
			}
		}
	})

	t.Run("single oversize event dead-lettered while good siblings succeed", func(t *testing.T) {
		const serverLimit = 1200
		var mu sync.Mutex
		var deliveredIDs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(raw) > serverLimit {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte("too large"))
				return
			}
			var req telemetrycontract.UsageIngestRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			for _, ev := range req.Events {
				deliveredIDs = append(deliveredIDs, ev.EventID)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
		}))
		defer srv.Close()

		o := testOutbox(t)
		good0 := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:413-good-0", 1), AppendWritten)
		huge := draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:413-huge-1", 2)
		huge.SessionID = strings.Repeat("x", 1500) // exceeds serverLimit even on its own
		mustAppend(t, o, huge, AppendWritten)
		good2 := mustAppend(t, o, draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:413-good-2", 3), AppendWritten)

		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:          "run-413-single",
			MaxBatchEvents: 500,
			MaxBatchBytes:  telemetrycontract.UsageIngestMaxBatchBytes,
		})
		d := NewHubAnalyticsDrainer(o, sink, trustedHub("hub-1"))

		if sent := d.RunOnce(context.Background()); sent != 2 {
			t.Fatalf("sent = %d, want 2 good events", sent)
		}
		ledger, err := o.LedgerSnapshot()
		if err != nil {
			t.Fatalf("LedgerSnapshot: %v", err)
		}
		if ledger.DeadLettersTotal != 1 {
			t.Errorf("DeadLettersTotal = %d, want 1 (only the single oversize event)", ledger.DeadLettersTotal)
		}
		if ledger.PendingBytes != 0 {
			t.Errorf("PendingBytes = %d, want 0", ledger.PendingBytes)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deliveredIDs) != 2 || deliveredIDs[0] != good0.EventID || deliveredIDs[1] != good2.EventID {
			t.Errorf("deliveredIDs = %v, want [%q, %q]", deliveredIDs, good0.EventID, good2.EventID)
		}
	})

	t.Run("proactive re-encoded JSON expansion bisects before POST without triggering 413", func(t *testing.T) {
		const maxBytes = 2000
		var mu sync.Mutex
		var maxSeenBody int
		var delivered int
		var status413Count int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			if len(raw) > maxSeenBody {
				maxSeenBody = len(raw)
			}
			if len(raw) > maxBytes {
				status413Count++
				mu.Unlock()
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte("payload too large"))
				return
			}
			mu.Unlock()
			var req telemetrycontract.UsageIngestRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			delivered += len(req.Events)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
		}))
		defer srv.Close()

		o := testOutbox(t)
		sink := NewHubUsageSink(o, HubUsageSinkConfig{
			Post:           httptestPostFunc(srv.URL, "agent-1", "tok-1"),
			RunID:          "run-esc",
			MaxBatchEvents: 500,
			MaxBatchBytes:  maxBytes,
		})

		// Build two valid UsageEvent JSON lines whose raw unescaped bytes fit
		// comfortably within EffectiveMaxBatchBytes (so a single 2-event batch
		// enters SendBatch), but whose '<' characters expand 1->6 bytes
		// (\u003c) when encoding/json re-marshals UsageIngestRequest, pushing
		// the combined request body over maxBytes.
		unescapedLine := func(id string, seq int64) []byte {
			ev := draftUsage(telemetrycontract.SourceIdentityComposite, id, seq)
			ev.EventID = id
			ev.HubID = "hub-1"
			ev.RunID = "run-esc"
			ev.ProducerEpoch = "ep-1"
			ev.ProducerSeq = seq
			ev.SourceOccurrence = 1
			ev.SessionID = strings.Repeat("<", 100)
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(ev); err != nil {
				t.Fatalf("encode unescaped line: %v", err)
			}
			return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
		}
		line1 := unescapedLine("u1-proactive-1", 1)
		line2 := unescapedLine("u1-proactive-2", 2)
		if eff := sink.EffectiveMaxBatchBytes(); len(line1)+1+len(line2) > eff {
			t.Fatalf("test setup: combined raw lines (%d bytes) exceed EffectiveMaxBatchBytes (%d); want them packed into one batch", len(line1)+1+len(line2), eff)
		}

		outcome, err := sink.SendBatch(context.Background(), [][]byte{line1, line2})
		if err != nil {
			t.Fatalf("SendBatch: %v", err)
		}
		if len(outcome.RejectedIndices) != 0 {
			t.Errorf("RejectedIndices = %v, want empty", outcome.RejectedIndices)
		}
		mu.Lock()
		defer mu.Unlock()
		if delivered != 2 {
			t.Fatalf("delivered = %d, want 2", delivered)
		}
		if status413Count != 0 {
			t.Errorf("server received %d HTTP 413 oversize POST(s), want 0 (proactive re-encode split must prevent oversize POST)", status413Count)
		}
		if maxSeenBody > maxBytes {
			t.Errorf("max HTTP body size = %d > maxBytes %d (proactive re-encoded bisect failed)", maxSeenBody, maxBytes)
		}
	})
}

// O1: native and hook appenders must share one run identity source
// (SCION_LAUNCH_ID preferred over a disagreeing probe RunID) so alternating
// native and hook appends never oscillate producer_epoch and every event
// carries the container's own run_id.
func TestHubUsageSink_SingleRunIDSourceNoEpochOscillation(t *testing.T) {
	t.Setenv("SCION_AGENT_ID", "agent-1")
	t.Setenv("SCION_HARNESS", "claude")
	t.Setenv("SCION_LAUNCH_ID", "run-container")

	var mu sync.Mutex
	var delivered []telemetrycontract.UsageEvent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req telemetrycontract.UsageIngestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		delivered = append(delivered, req.Events...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "outbox")
	oNative, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(native): %v", err)
	}
	oHook, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox(hook): %v", err)
	}

	native := NewUsageAnalytics(oNative, telemetrycontract.UsageSourceNative)
	// Simulate a probe returning a different fallback RunID; SCION_LAUNCH_ID must win.
	native.setRunAndActivity("run-probe-different", nil)
	hook := NewUsageAnalytics(oHook, telemetrycontract.UsageSourceHooks)

	obs := func(id string) UsageObservation {
		return UsageObservation{
			SourceKind:      "claude.api_request",
			Identity:        telemetrycontract.SourceIdentityComposite,
			SourceEventID:   id,
			Status:          telemetrycontract.StatusSuccess,
			Calls:           1,
			Input:           int64Ptr(10),
			InputDerivation: telemetrycontract.InputDerivationReported,
			TokenStatus:     telemetrycontract.TokenStatusPartial,
		}
	}

	// Alternate native and hook appends.
	for i, pair := range []struct {
		p  *UsageAnalytics
		id string
	}{
		{native, "cmp1:alt-1"},
		{hook, "cmp1:alt-2"},
		{native, "cmp1:alt-3"},
		{hook, "cmp1:alt-4"},
	} {
		if _, err := pair.p.Record(obs(pair.id)); err != nil {
			t.Fatalf("Record[%d]: %v", i, err)
		}
	}

	sink := NewHubUsageSink(oNative, HubUsageSinkConfig{
		Post:  httptestPostFunc(srv.URL, "agent-1", "tok-1"),
		RunID: "run-container",
	})
	d := NewHubAnalyticsDrainer(oNative, sink, trustedHub("hub-1"))
	if sent := d.RunOnce(context.Background()); sent != 4 {
		t.Fatalf("sent = %d, want 4", sent)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 4 {
		t.Fatalf("delivered = %d, want 4", len(delivered))
	}
	epoch0 := delivered[0].ProducerEpoch
	for i, ev := range delivered {
		if ev.RunID != "run-container" {
			t.Errorf("event[%d] RunID = %q, want %q", i, ev.RunID, "run-container")
		}
		if ev.ProducerEpoch != epoch0 {
			t.Errorf("event[%d] ProducerEpoch = %q, want constant %q (epoch oscillated!)", i, ev.ProducerEpoch, epoch0)
		}
		if ev.ProducerSeq != int64(i+1) {
			t.Errorf("event[%d] ProducerSeq = %d, want %d", i, ev.ProducerSeq, i+1)
		}
	}
}

// O3: both Drain (legacy/GCP path) and DrainBatch must rename a truncated
// ready-N file to quarantine-N BEFORE advancing the cursor to (N+1, 0), so a
// crash between the two steps never leaves ready-N behind an advanced cursor
// where a later drain would delete it instead of keeping the quarantined bytes.
func TestDrainQuarantineOrder_RenamesBeforeCursor(t *testing.T) {
	runCase := func(t *testing.T, drainFn func(o *AnalyticsOutbox) error) {
		o := testOutbox(t)
		// Write a truncated ready-1.jsonl (no trailing newline).
		if err := os.WriteFile(filepath.Join(o.Dir(), "ready-1.jsonl"), []byte(`{"partial":true`), 0o600); err != nil {
			t.Fatalf("write truncated ready-1: %v", err)
		}
		// Seed a valid ready-2.jsonl so we can verify recovery after crash-between-steps.
		ev2 := draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:q-2", 2)
		ev2.EventID = "u1-q-2"
		ev2.HubID = "hub-1"
		ev2.ProducerEpoch = "ep-1"
		ev2.ProducerSeq = 2
		ev2.SourceOccurrence = 1
		line2, err := telemetrycontract.Marshal(ev2)
		if err != nil {
			t.Fatalf("marshal ev2: %v", err)
		}
		if err := os.WriteFile(filepath.Join(o.Dir(), "ready-2.jsonl"), append(line2, '\n'), 0o600); err != nil {
			t.Fatalf("write ready-2: %v", err)
		}

		// Force cursor write to fail by turning "cursor" into a directory
		// after readCursor (which succeeds when cursor does not exist yet —
		// wait: readCursor returns an error on a directory! So inject the
		// failure by making cursor a non-empty directory only inside openFile
		// right before EOF, so readCursor succeeds on entry and writeCursor
		// fails when Drain tries to advance the cursor).
		origOpen := o.openFile
		o.openFile = func(name string) (readyFile, error) {
			f, err := origOpen(name)
			if err == nil && filepath.Base(name) == "ready-1.jsonl" {
				// Block os.Rename(tmp, "cursor") in writeCursor by creating a directory at "cursor".
				if mkErr := os.Mkdir(filepath.Join(o.Dir(), "cursor"), 0o700); mkErr != nil {
					t.Fatalf("mkdir cursor blocker: %v", mkErr)
				}
			}
			return f, err
		}

		if err := drainFn(o); err == nil {
			t.Fatal("expected drain to fail when cursor write is blocked")
		}

		// Because quarantine rename happens BEFORE cursor write, quarantine-1.jsonl
		// must already exist on disk and ready-1.jsonl must be gone.
		if _, err := os.Stat(filepath.Join(o.Dir(), "quarantine-1.jsonl")); err != nil {
			t.Fatalf("expected quarantine-1.jsonl to exist before cursor write failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(o.Dir(), "ready-1.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("expected ready-1.jsonl to be renamed away, stat err = %v", err)
		}

		// Simulate recovery after the crash between rename and cursor write:
		// remove the cursor blocker and drain again; quarantine-1.jsonl stays
		// preserved and ready-2.jsonl delivers cleanly.
		o.openFile = origOpen
		if err := os.Remove(filepath.Join(o.Dir(), "cursor")); err != nil {
			t.Fatalf("remove cursor blocker: %v", err)
		}
		if err := drainFn(o); err != nil {
			t.Fatalf("recovery drain failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(o.Dir(), "quarantine-1.jsonl")); err != nil {
			t.Errorf("quarantine-1.jsonl must be preserved after recovery: %v", err)
		}
		if _, err := os.Stat(filepath.Join(o.Dir(), "ready-2.jsonl")); !os.IsNotExist(err) {
			t.Errorf("ready-2.jsonl should be delivered and removed after recovery, stat err = %v", err)
		}
	}

	t.Run("legacy Drain", func(t *testing.T) {
		runCase(t, func(o *AnalyticsOutbox) error {
			_, err := o.Drain(context.Background(), func(context.Context, []byte) error { return nil })
			return err
		})
	})

	t.Run("DrainBatch", func(t *testing.T) {
		runCase(t, func(o *AnalyticsOutbox) error {
			_, err := o.DrainBatch(context.Background(), 10, 64<<10, func(context.Context, [][]byte) (BatchSendOutcome, error) {
				return BatchSendOutcome{}, nil
			})
			return err
		})
	})
}

func TestHubUsageSink_BudgetNoticeDeduped(t *testing.T) {
	o, err := OpenAnalyticsOutbox(filepath.Join(t.TempDir(), "outbox"))
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	notice := &telemetrycontract.UsageBudgetNotice{
		State:       "warn",
		Limit:       "llm_tokens_per_project_day",
		ScopeKind:   "project",
		Consumed:    600,
		Max:         1000,
		WindowEnd:   "2026-11-28T00:00:00Z",
		TokenAction: "pause_new",
	}
	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		RunID: "run-bn-1",
		Post: func(context.Context, telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{
				Accepted:     0,
				BudgetNotice: notice,
			}, nil
		},
	})
	if err := sink.SendHeartbeat(context.Background(), ""); err != nil {
		t.Fatalf("SendHeartbeat(1): %v", err)
	}
	first := sink.lastBudgetNotice.Load()
	if first == nil || *first == "" {
		t.Fatalf("expected lastBudgetNotice to be recorded after first notice")
	}
	// Repeating the exact same notice keeps the same dedupe key.
	if err := sink.SendHeartbeat(context.Background(), ""); err != nil {
		t.Fatalf("SendHeartbeat(2): %v", err)
	}
	if got := sink.lastBudgetNotice.Load(); got != first {
		t.Fatalf("expected identical notice to reuse dedupe key pointer")
	}
	// Escalating to exhausted updates the dedupe key.
	notice = &telemetrycontract.UsageBudgetNotice{
		State:       "exhausted",
		Limit:       "llm_tokens_per_project_day",
		ScopeKind:   "project",
		Consumed:    1100,
		Max:         1000,
		WindowEnd:   "2026-11-28T00:00:00Z",
		TokenAction: "pause_new",
	}
	if err := sink.SendHeartbeat(context.Background(), ""); err != nil {
		t.Fatalf("SendHeartbeat(3): %v", err)
	}
	if got := sink.lastBudgetNotice.Load(); got == nil || *got == *first {
		t.Fatalf("expected escalated notice to update dedupe key")
	}
}

func TestFormatBudgetNoticeLogMessage_UnitAware(t *testing.T) {
	usdMsg := formatBudgetNoticeLogMessage(&telemetrycontract.UsageBudgetNotice{
		State:       "warn",
		Limit:       "llm_cost_usd_per_project_day",
		Unit:        "usd_micros",
		ScopeKind:   "project",
		Consumed:    8_000_000,
		Max:         10_000_000,
		WindowEnd:   "2026-11-28T00:00:00Z",
		TokenAction: "pause_new",
	})
	if !strings.Contains(usdMsg, "estimated cost budget") {
		t.Errorf("expected USD notice to mention estimated cost budget, got %q", usdMsg)
	}
	if !strings.Contains(usdMsg, "$8.00/$10.00 est.") {
		t.Errorf("expected USD notice to contain $8.00/$10.00 est., got %q", usdMsg)
	}
	if strings.Contains(usdMsg, "tokens") {
		t.Errorf("expected USD notice not to mention tokens, got %q", usdMsg)
	}

	// Empty Unit (older Hub) keeps token wording.
	legacyMsg := formatBudgetNoticeLogMessage(&telemetrycontract.UsageBudgetNotice{
		State:       "warn",
		Limit:       "llm_tokens_per_project_day",
		Unit:        "",
		ScopeKind:   "project",
		Consumed:    800,
		Max:         1000,
		WindowEnd:   "2026-11-28T00:00:00Z",
		TokenAction: "pause_new",
	})
	if !strings.Contains(legacyMsg, "token budget") || !strings.Contains(legacyMsg, "800/1000 tokens") {
		t.Errorf("expected empty-unit notice to keep token wording, got %q", legacyMsg)
	}
}
