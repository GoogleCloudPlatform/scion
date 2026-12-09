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
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// TestRelocationUnlinkAndLinkToAnotherHub verifies P6.3a acceptance case 1:
// when a home with pending usage moves from hub-A to hub-B, pre-move events
// are parked under relocated/hub-A/ and counted, nothing with hub-A ever
// reaches hub-B (including during the 5-minute confirmation window), and new
// usage flows to hub-B under a fresh epoch and seq starting at 1.
func TestRelocationUnlinkAndLinkToAnotherHub(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	evReady := draftFor("agent-A", "rid1:a-ready", outboxTestTS)
	evReady.RunID = "run-A"
	mustAppend(t, o, evReady, AppendWritten)
	if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}
	evStaged := draftFor("agent-A", "rid1:a-staged", outboxTestTS.Add(time.Second))
	evStaged.RunID = "run-A"
	mustAppend(t, o, evStaged, AppendWritten)
	epochA := ledger(t, o).Epoch

	var mu sync.Mutex
	var hubBReqs []telemetrycontract.UsageIngestRequest
	hubBPost := func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range req.Events {
			if ev.HubID != "hub-B" {
				t.Errorf("hub-B received event with foreign hub_id %q (event %s)", ev.HubID, ev.EventID)
			}
		}
		hubBReqs = append(hubBReqs, req)
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}

	sinkB := NewHubUsageSink(o, HubUsageSinkConfig{
		Post:              hubBPost,
		RunID:             "run-B",
		HeartbeatInterval: time.Second,
	})
	dB := NewHubAnalyticsDrainer(o, sinkB, trustedHub("hub-B"))
	clock := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	dB.now = func() time.Time { return clock }

	// First tick: unconfirmed candidate. Nothing must reach hub-B yet.
	dB.RunOnce(context.Background())
	mu.Lock()
	if len(hubBReqs) != 0 {
		for _, r := range hubBReqs {
			if len(r.Events) > 0 {
				t.Fatalf("hub-B received %d events before relocation confirmation", len(r.Events))
			}
		}
	}
	mu.Unlock()

	// Confirm relocation after 5 minutes.
	clock = clock.Add(analyticsRelocationConfirm)
	dB.RunOnce(context.Background())

	l := ledger(t, o)
	if l.PinnedHubID != "hub-B" {
		t.Fatalf("PinnedHubID = %q, want hub-B", l.PinnedHubID)
	}
	if l.Epoch == epochA {
		t.Fatalf("Epoch did not rotate on relocation: still %q", l.Epoch)
	}
	if l.LastSeq != 0 {
		t.Fatalf("LastSeq = %d, want 0 after relocation", l.LastSeq)
	}
	if l.RelocatedUndelivered != 2 || l.RelocatedHubCount != 1 {
		t.Fatalf("parked counts = (undelivered=%d, hubs=%d), want (2, 1)", l.RelocatedUndelivered, l.RelocatedHubCount)
	}
	if l.HubMismatchTotal != 1 {
		t.Fatalf("HubMismatchTotal = %d, want 1", l.HubMismatchTotal)
	}

	// New usage on hub-B flows normally and reports relocated_undelivered in ingest requests.
	evNew := draftFor("agent-B", "rid1:b-new", outboxTestTS.Add(2*time.Second))
	evNew.RunID = "run-B"
	appended := mustAppend(t, o, evNew, AppendWritten)
	if appended.ProducerEpoch != l.Epoch || appended.ProducerSeq != 1 {
		t.Fatalf("new period event = (epoch=%q, seq=%d), want (%q, 1)", appended.ProducerEpoch, appended.ProducerSeq, l.Epoch)
	}
	clock = clock.Add(10 * time.Second)
	dB.RunOnce(context.Background())

	mu.Lock()
	defer mu.Unlock()
	var deliveredIDs []string
	var sawParkedCounter bool
	for _, r := range hubBReqs {
		if r.RelocatedUndelivered == 2 && r.RelocatedHubCount == 1 {
			sawParkedCounter = true
		}
		for _, ev := range r.Events {
			deliveredIDs = append(deliveredIDs, ev.EventID)
		}
	}
	if len(deliveredIDs) != 1 || deliveredIDs[0] != appended.EventID {
		t.Fatalf("hub-B delivered %v, want [%s]", deliveredIDs, appended.EventID)
	}
	if !sawParkedCounter {
		t.Fatalf("hub-B never saw relocated_undelivered=2, relocated_hub_count=1 in ingest/heartbeat requests")
	}
}

// TestRelocationRelinkSameHubUnchanged verifies P6.3a acceptance case 2:
// re-linking to the same hub preserves epoch, seq, and creates no parked dirs.
func TestRelocationRelinkSameHubUnchanged(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev1 := mustAppend(t, o, draftFor("agent-A", "rid1:e1", outboxTestTS), AppendWritten)
	epochBefore := ledger(t, o).Epoch

	c := &capture{}
	d := NewAnalyticsDrainer(o, c.send, trustedHub("hub-A"))
	d.RunOnce(context.Background())

	r := reopen(t, o)
	ev2 := mustAppend(t, r, draftFor("agent-A", "rid1:e2", outboxTestTS.Add(time.Second)), AppendWritten)
	c2 := &capture{}
	d2 := NewAnalyticsDrainer(r, c2.send, trustedHub("hub-A"))
	d2.RunOnce(context.Background())

	l := ledger(t, r)
	if l.PinnedHubID != "hub-A" || l.Epoch != epochBefore || l.LastSeq != 2 {
		t.Fatalf("same-hub relink mutated epoch/seq/pin: %+v", l)
	}
	if ev1.ProducerEpoch != ev2.ProducerEpoch || ev2.ProducerSeq != ev1.ProducerSeq+1 {
		t.Fatalf("seq did not continue monotonically: %d -> %d", ev1.ProducerSeq, ev2.ProducerSeq)
	}
	if l.HubMismatchTotal != 0 || l.RelocatedUndelivered != 0 || l.RelocatedHubCount != 0 {
		t.Fatalf("same-hub relink recorded relocation counters: %+v", l)
	}
}

// TestRelocationMovePendingThenRelinkOriginal verifies P6.3a acceptance case 3:
// move A->B with pending reports (both ready and staged), record new pending
// usage on B, then relink B->A: B's pending events park under relocated/hub-B/,
// and A's parked events deliver to hub-A exactly once with their original
// epoch, seq, hub_id, run_id, and event_id.
func TestRelocationMovePendingThenRelinkOriginal(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	evA1 := draftFor("agent-A", "rid1:a1", outboxTestTS)
	evA1.RunID = "run-A"
	evA1 = mustAppend(t, o, evA1, AppendWritten)
	if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}
	evA2 := draftFor("agent-A", "rid1:a2", outboxTestTS.Add(time.Second))
	evA2.RunID = "run-A"
	evA2 = mustAppend(t, o, evA2, AppendWritten)
	epochA := evA1.ProducerEpoch

	// Move A -> B.
	dB := NewHubAnalyticsDrainer(o, NewHubUsageSink(o, HubUsageSinkConfig{
		Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		},
		RunID: "run-B",
	}), trustedHub("hub-B"))
	runConfirmed(dB)

	// Append one pending event on hub-B (do not drain it).
	evB1 := draftFor("agent-B", "rid1:b1", outboxTestTS.Add(2*time.Second))
	evB1.RunID = "run-B"
	mustAppend(t, o, evB1, AppendWritten)

	// Move B -> A.
	var deliveredToA []telemetrycontract.UsageEvent
	hubAPost := func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
		for _, ev := range req.Events {
			if ev.HubID != "hub-A" {
				t.Errorf("hub-A received event for wrong hub %q", ev.HubID)
			}
			deliveredToA = append(deliveredToA, ev)
		}
		return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
	}
	oA := reopen(t, o)
	dA := NewHubAnalyticsDrainer(oA, NewHubUsageSink(oA, HubUsageSinkConfig{
		Post:  hubAPost,
		RunID: "run-A2",
	}), trustedHub("hub-A"))
	runConfirmed(dA)

	// Running again must not re-deliver the parked events.
	dA.RunOnce(context.Background())

	if len(deliveredToA) != 2 {
		t.Fatalf("delivered to hub-A = %d events, want 2: %+v", len(deliveredToA), deliveredToA)
	}
	gotByID := map[string]telemetrycontract.UsageEvent{}
	for _, ev := range deliveredToA {
		gotByID[ev.EventID] = ev
	}
	for _, want := range []*telemetrycontract.UsageEvent{evA1, evA2} {
		got, ok := gotByID[want.EventID]
		if !ok {
			t.Fatalf("missing parked event %s in hub-A delivery", want.EventID)
		}
		if got.HubID != "hub-A" || got.ProducerEpoch != epochA || got.ProducerSeq != want.ProducerSeq || got.RunID != "run-A" {
			t.Errorf("parked event %s altered: got (hub=%q epoch=%q seq=%d run=%q), want (hub-A, %q, %d, run-A)",
				want.EventID, got.HubID, got.ProducerEpoch, got.ProducerSeq, got.RunID, epochA, want.ProducerSeq)
		}
	}

	// relocated/hub-A/ is removed, while relocated/hub-B/ holds evB1.
	if _, err := os.Stat(filepath.Join(oA.Dir(), "relocated", "hub-A")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("relocated/hub-A still exists after drain: err=%v", err)
	}
	l := ledger(t, oA)
	if l.PinnedHubID != "hub-A" || l.RelocatedUndelivered != 1 || l.RelocatedHubCount != 1 {
		t.Fatalf("ledger after A->B->A = %+v (want pin=hub-A, undelivered=1 for hub-B, hubs=1)", l)
	}
}

// TestRelocationCrashSafetyMidPark verifies P6.3a acceptance case 4:
// a crash at every step of parking leaves a recoverable outbox with no lost
// or duplicated events and exact relocated_undelivered accounting.
func TestRelocationCrashSafetyMidPark(t *testing.T) {
	crashPoints := []string{"intent", "after_first_file", "after_move", "after_repin", "after_count"}
	for _, cp := range crashPoints {
		t.Run(cp, func(t *testing.T) {
			o := testOutbox(t)
			if _, err := o.PinHubID("hub-A"); err != nil {
				t.Fatal(err)
			}
			ev1 := mustAppend(t, o, draftFor("a", "rid1:c1", outboxTestTS), AppendWritten)
			if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
				t.Fatal(err)
			}
			ev2 := mustAppend(t, o, draftFor("a", "rid1:c2", outboxTestTS.Add(time.Second)), AppendWritten)
			epochA := ev1.ProducerEpoch

			o.relocateCrashAt = cp
			_, err := o.relocateToHub("hub-B")
			if !errors.Is(err, errSimulatedCrash) {
				t.Fatalf("relocateToHub(crashAt=%s) = %v, want errSimulatedCrash", cp, err)
			}

			// Simulate process restart: reopening recovers relocate_intent cleanly.
			recovered := reopen(t, o)
			l := ledger(t, recovered)
			if l.PinnedHubID != "hub-B" || l.Epoch == epochA || l.LastSeq != 0 {
				t.Fatalf("after recovery from %s: ledger = %+v", cp, l)
			}
			if l.RelocatedUndelivered != 2 || l.RelocatedHubCount != 1 {
				t.Fatalf("after recovery from %s: undelivered=%d hubs=%d, want 2, 1", cp, l.RelocatedUndelivered, l.RelocatedHubCount)
			}
			if l.HubMismatchTotal != 1 {
				t.Fatalf("after recovery from %s: HubMismatchTotal=%d, want 1", cp, l.HubMismatchTotal)
			}
			if _, err := os.Stat(filepath.Join(recovered.Dir(), relocateIntentName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("relocate_intent still present after recovery: %v", err)
			}

			// Relink back to hub-A and verify both events deliver exactly once.
			c := &capture{}
			dA := NewAnalyticsDrainer(recovered, c.send, trustedHub("hub-A"))
			runConfirmed(dA)
			dA.RunOnce(context.Background())

			if len(c.lines) != 2 {
				t.Fatalf("after recovery+relink from %s: delivered %d lines, want 2", cp, len(c.lines))
			}
			gotIDs := map[string]bool{}
			for _, line := range c.lines {
				ev := decodeUsage(t, line)
				if ev.HubID != "hub-A" {
					t.Errorf("delivered hub_id = %q, want hub-A", ev.HubID)
				}
				gotIDs[ev.EventID] = true
			}
			if !gotIDs[ev1.EventID] || !gotIDs[ev2.EventID] {
				t.Fatalf("missing event after recovery from %s: got %v, want %s & %s", cp, gotIDs, ev1.EventID, ev2.EventID)
			}
			if l2 := ledger(t, recovered); l2.RelocatedUndelivered != 0 || l2.RelocatedHubCount != 0 {
				t.Fatalf("after relink drain from %s: undelivered=%d hubs=%d, want 0, 0", cp, l2.RelocatedUndelivered, l2.RelocatedHubCount)
			}
		})
	}
}

// TestRelocationParkedDrainPreservesQuarantine verifies R1: a torn ready file
// inside either the base relocated/<hub>/ unit or a relocated/<hub>/period-N/
// unit is quarantined and moved byte-for-byte into the parent outbox rather
// than deleted by parked unit cleanup.
func TestRelocationParkedDrainPreservesQuarantine(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	// First period on hub-A: 1 valid ready line + 1 torn trailing fragment.
	ev1 := mustAppend(t, o, draftFor("a", "rid1:q1", outboxTestTS), AppendWritten)
	if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}
	ready1Path := filepath.Join(o.Dir(), readyName(1))
	f1, err := os.OpenFile(ready1Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f1.WriteString(`{"torn":1`); err != nil {
		_ = f1.Close()
		t.Fatal(err)
	}
	_ = f1.Close()
	wantQuarantine1, err := os.ReadFile(ready1Path)
	if err != nil {
		t.Fatal(err)
	}

	// Park into relocated/hub-A/ (base unit).
	if _, err := o.relocateToHub("hub-B"); err != nil {
		t.Fatal(err)
	}
	// Relocate back to hub-A without draining relocated/hub-A/, write another
	// torn ready file, and park again into relocated/hub-A/period-1/.
	if _, err := o.relocateToHub("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev2 := mustAppend(t, o, draftFor("a", "rid1:q2", outboxTestTS.Add(time.Second)), AppendWritten)
	if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}
	ready2Path := filepath.Join(o.Dir(), readyName(1))
	f2, err := os.OpenFile(ready2Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.WriteString(`{"torn":2`); err != nil {
		_ = f2.Close()
		t.Fatal(err)
	}
	_ = f2.Close()
	wantQuarantine2, err := os.ReadFile(ready2Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.relocateToHub("hub-B"); err != nil {
		t.Fatal(err)
	}

	// Confirm both base unit and period-1 exist before relink drain.
	if _, err := os.Stat(filepath.Join(o.Dir(), "relocated", "hub-A", "period-1")); err != nil {
		t.Fatalf("expected period-1 parked dir: %v", err)
	}

	// Relink to hub-A and drain both parked units.
	r := reopen(t, o)
	c := &capture{}
	dA := NewAnalyticsDrainer(r, c.send, trustedHub("hub-A"))
	runConfirmed(dA)

	if len(c.lines) != 2 {
		t.Fatalf("delivered %d valid lines, want 2", len(c.lines))
	}
	gotIDs := map[string]bool{}
	for _, line := range c.lines {
		gotIDs[decodeUsage(t, line).EventID] = true
	}
	if !gotIDs[ev1.EventID] || !gotIDs[ev2.EventID] {
		t.Fatalf("delivered IDs = %v, want %s and %s", gotIDs, ev1.EventID, ev2.EventID)
	}
	if s := r.Stats(); s.Quarantined != 2 {
		t.Fatalf("Quarantined = %d, want 2", s.Quarantined)
	}

	// Both quarantined ready files must be preserved byte-for-byte in the parent outbox.
	matches, err := filepath.Glob(filepath.Join(r.Dir(), "quarantine-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 2 {
		t.Fatalf("quarantine files in parent outbox = %v (count %d), want 2", matches, len(matches))
	}
	gotContents := map[string]bool{}
	for _, m := range matches {
		b, rerr := os.ReadFile(m)
		if rerr != nil {
			t.Fatal(rerr)
		}
		gotContents[string(b)] = true
	}
	if !gotContents[string(wantQuarantine1)] || !gotContents[string(wantQuarantine2)] {
		t.Fatalf("preserved quarantine bytes do not match original torn ready files byte-for-byte")
	}
	if l := ledger(t, r); l.QuarantineFiles != 2 || l.RelocatedUndelivered != 0 || l.RelocatedHubCount != 0 {
		t.Fatalf("ledger after quarantine drain = %+v (want QuarantineFiles=2, RelocatedUndelivered=0, RelocatedHubCount=0)", l)
	}
}

// TestRelocationDualRunHubOutboxRequiresConfirm verifies O1: when the primary
// (GCP) outbox pins immediately (e.g. fresh primary outbox) while the secondary
// Hub outbox is pinned to a different hub, the Hub outbox is NOT relocated on
// the first reading; it waits for the same 5-minute confirmation window.
func TestRelocationDualRunHubOutboxRequiresConfirm(t *testing.T) {
	gcpOutbox := testOutbox(t) // unpinned fresh primary
	hubOutbox := testOutbox(t)
	if _, err := hubOutbox.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev := draftFor("agent-A", "rid1:dual-a", outboxTestTS)
	ev.RunID = "run-A"
	mustAppend(t, hubOutbox, ev, AppendWritten)
	if _, err := hubOutbox.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}

	var hubSent []telemetrycontract.UsageEvent
	sink := NewHubUsageSink(hubOutbox, HubUsageSinkConfig{
		Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			hubSent = append(hubSent, req.Events...)
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		},
		RunID: "run-B",
	})
	d := NewDualAnalyticsDrainer(gcpOutbox, (&capture{}).send, sink, trustedHub("hub-B"))
	clock := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return clock }

	// First tick: primary pins to hub-B, but hubOutbox stays pinned to hub-A
	// and sends nothing to hub-B while awaiting 5-minute confirmation.
	d.RunOnce(context.Background())
	if l := ledger(t, hubOutbox); l.PinnedHubID != "hub-A" || l.RelocatedUndelivered != 0 {
		t.Fatalf("hubOutbox relocated too early: %+v", l)
	}
	if len(hubSent) != 0 {
		t.Fatalf("hubOutbox drained %d events before confirmation", len(hubSent))
	}

	// After 5-minute confirmation, hubOutbox parks hub-A's event and re-pins to hub-B.
	clock = clock.Add(analyticsRelocationConfirm)
	d.RunOnce(context.Background())
	if l := ledger(t, hubOutbox); l.PinnedHubID != "hub-B" || l.RelocatedUndelivered != 1 || l.RelocatedHubCount != 1 {
		t.Fatalf("hubOutbox after 5m confirm = %+v, want pin=hub-B undelivered=1 hubs=1", l)
	}
	if len(hubSent) != 0 {
		t.Fatalf("hub-A event must never reach hub-B: got %d", len(hubSent))
	}
}

// TestRelocationDualRunSecondaryReResolveBackoff pins the exponential backoff
// (1s .. 5m) and recovery reset when the secondary Hub outbox's confirmation
// re-resolve fails in dual-run mode.
func TestRelocationDualRunSecondaryReResolveBackoff(t *testing.T) {
	gcpOutbox := testOutbox(t) // unpinned fresh primary
	hubOutbox := testOutbox(t)
	if _, err := hubOutbox.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev := draftFor("agent-A", "rid1:dual-backoff", outboxTestTS)
	ev.RunID = "run-A"
	mustAppend(t, hubOutbox, ev, AppendWritten)
	if _, err := hubOutbox.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}

	var resolveCalls int
	var resolveErr error
	resolveHub := "hub-B"
	resolve := func(context.Context) (string, error) {
		resolveCalls++
		if resolveErr != nil {
			return "", resolveErr
		}
		return resolveHub, nil
	}

	sink := NewHubUsageSink(hubOutbox, HubUsageSinkConfig{
		Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		},
		RunID: "run-B",
	})
	d := NewDualAnalyticsDrainer(gcpOutbox, (&capture{}).send, sink, resolve)
	clock := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return clock }

	// Tick 1: primary pins to hub-B; secondary enters 5-minute confirmation.
	d.RunOnce(context.Background())
	if resolveCalls != 1 {
		t.Fatalf("initial resolveCalls = %d, want 1", resolveCalls)
	}
	if d.hubPinConfirmed {
		t.Fatal("hubPinConfirmed should be false while awaiting 5-minute confirmation")
	}

	// Advance past 5-minute confirmation window and inject resolve failures.
	// Expected backoff sequence: 1s, 2s, 4s, 8s, 16s, 32s, 64s, 128s, 256s, 300s (capped), 300s.
	clock = clock.Add(analyticsRelocationConfirm)
	resolveErr = errors.New("transient healthz timeout")

	wantBackoffs := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		64 * time.Second,
		128 * time.Second,
		256 * time.Second,
		5 * time.Minute, // capped at analyticsBackoffMax
		5 * time.Minute, // remains capped on subsequent failures
	}
	for i, wantBackoff := range wantBackoffs {
		before := resolveCalls
		d.RunOnce(context.Background())
		if resolveCalls != before+1 {
			t.Fatalf("failure %d: resolveCalls = %d, want %d", i+1, resolveCalls, before+1)
		}
		if d.hubResolveBackoff != wantBackoff {
			t.Fatalf("failure %d: hubResolveBackoff = %v, want %v", i+1, d.hubResolveBackoff, wantBackoff)
		}

		// Calling RunOnce 1ms before backoff elapses must NOT invoke resolve.
		clock = clock.Add(wantBackoff - time.Millisecond)
		d.RunOnce(context.Background())
		if resolveCalls != before+1 {
			t.Fatalf("failure %d (before backoff %v elapsed): resolveCalls = %d, want %d", i+1, wantBackoff, resolveCalls, before+1)
		}

		// Advance the final 1ms so the next iteration is due.
		clock = clock.Add(time.Millisecond)
	}

	// Clear the error: the next due tick succeeds, resets backoff, and relocates hubOutbox.
	resolveErr = nil
	before := resolveCalls
	d.RunOnce(context.Background())
	if resolveCalls != before+1 {
		t.Fatalf("recovery: resolveCalls = %d, want %d", resolveCalls, before+1)
	}
	if d.hubResolveBackoff != 0 {
		t.Fatalf("recovery: hubResolveBackoff = %v, want 0", d.hubResolveBackoff)
	}
	if !d.hubPinConfirmed {
		t.Fatal("recovery: hubPinConfirmed = false, want true")
	}
	if l := ledger(t, hubOutbox); l.PinnedHubID != "hub-B" || l.RelocatedUndelivered != 1 || l.RelocatedHubCount != 1 {
		t.Fatalf("hubOutbox after recovery = %+v, want pin=hub-B undelivered=1 hubs=1", l)
	}
}

// TestRelocationParkedErrorDoesNotBlockActiveDrain verifies O2: a local error
// confined to a parked directory does not prevent the active outbox from
// draining new-period usage events.
func TestRelocationParkedErrorDoesNotBlockActiveDrain(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, o, draftFor("a", "rid1:old-parked", outboxTestTS), AppendWritten)
	if _, err := o.relocateToHub("hub-B"); err != nil {
		t.Fatal(err)
	}
	if _, err := o.relocateToHub("hub-A"); err != nil {
		t.Fatal(err)
	}

	// Corrupt the parked cursor so draining relocated/hub-A/ returns a local error.
	parkCursor := filepath.Join(o.Dir(), "relocated", "hub-A", "cursor")
	if err := os.WriteFile(parkCursor, []byte("not-a-cursor"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Append a new active-period event on hub-A.
	activeEv := mustAppend(t, o, draftFor("a", "rid1:active-new", outboxTestTS.Add(time.Second)), AppendWritten)

	c := &capture{}
	d := NewAnalyticsDrainer(o, c.send, trustedHub("hub-A"))
	d.RunOnce(context.Background())

	if len(c.lines) != 1 || decodeUsage(t, c.lines[0]).EventID != activeEv.EventID {
		t.Fatalf("active outbox was blocked by parked drain error: sent=%v, want [%s]", c.lines, activeEv.EventID)
	}
}

// TestRelocationParkedDeadLetterMergeFailurePreservesLines verifies round-2 R1:
// when merging a parked unit's dead_letter.jsonl fails (held parent lock or
// unwritable parent dir), drainParkedForHub returns an error and preserves the
// parked dead_letter.jsonl bytes intact; once the failure clears, the file is
// atomically renamed into the parent outbox with exact in-memory and persisted
// dead_letters counts and no duplication on retry.
func TestRelocationParkedDeadLetterMergeFailurePreservesLines(t *testing.T) {
	t.Run("held parent lock preserves bytes and retries cleanly", func(t *testing.T) {
		o := testOutbox(t)
		o.lockWait = 50 * time.Millisecond
		if _, err := o.PinHubID("hub-A"); err != nil {
			t.Fatal(err)
		}
		mustAppend(t, o, draftFor("a", "rid1:perm-rej", outboxTestTS), AppendWritten)
		if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
			t.Fatal(err)
		}
		if _, err := o.relocateToHub("hub-B"); err != nil {
			t.Fatal(err)
		}
		if _, err := o.relocateToHub("hub-A"); err != nil {
			t.Fatal(err)
		}

		// Hold the parent outbox lock from another handle so mergeParkedDeadLetters fails.
		holder := reopen(t, o)
		unlock, err := holder.lock()
		if err != nil {
			t.Fatal(err)
		}

		permReject := func(context.Context, []byte) error {
			return PermanentSendError(errors.New("permanent 400"))
		}
		_, drainErr := o.drainParkedForHub(context.Background(), "hub-A", permReject)
		if drainErr == nil {
			unlock()
			t.Fatal("drainParkedForHub with held parent lock = nil, want error")
		}
		parkedDL := filepath.Join(o.Dir(), "relocated", "hub-A", "dead_letter.jsonl")
		keptBefore, rerr := os.ReadFile(parkedDL)
		if rerr != nil || len(keptBefore) == 0 {
			unlock()
			t.Fatalf("parked dead_letter.jsonl lost on lock failure: err=%v len=%d", rerr, len(keptBefore))
		}
		// In-memory counter incremented once when po.Drain dead-lettered the line.
		if got := o.MemoryStats().DeadLetters; got != 1 {
			unlock()
			t.Fatalf("MemoryStats().DeadLetters = %d, want 1", got)
		}

		// Release the parent lock and retry: atomic rename preserves bytes,
		// does not double-count in-memory DeadLetters, and updates persisted
		// DeadLettersTotal and RetainedBytes.
		unlock()
		if _, err := o.drainParkedForHub(context.Background(), "hub-A", permReject); err != nil {
			t.Fatalf("retry drainParkedForHub after lock release: %v", err)
		}
		if _, err := os.Stat(filepath.Join(o.Dir(), "relocated", "hub-A")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("relocated/hub-A still exists after clean merge: %v", err)
		}
		matches, err := filepath.Glob(filepath.Join(o.Dir(), "dead_letter-parked-*.jsonl"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("parent dead_letter-parked-*.jsonl = %v (err=%v), want 1 file", matches, err)
		}
		gotBytes, err := os.ReadFile(matches[0])
		if err != nil || string(gotBytes) != string(keptBefore) {
			t.Fatalf("merged dead-letter bytes mismatch: got %q, want %q", gotBytes, keptBefore)
		}
		// Re-running drain must be a no-op (no duplicate lines, no counter bump).
		if _, err := o.drainParkedForHub(context.Background(), "hub-A", permReject); err != nil {
			t.Fatalf("second retry drainParkedForHub: %v", err)
		}
		if got := o.MemoryStats().DeadLetters; got != 1 {
			t.Fatalf("MemoryStats().DeadLetters after merge = %d, want 1 (no double-count)", got)
		}
		l := ledger(t, o)
		if l.DeadLettersTotal != 1 {
			t.Fatalf("Ledger.DeadLettersTotal = %d, want 1", l.DeadLettersTotal)
		}
		if l.RetainedBytes < int64(len(keptBefore)) {
			t.Fatalf("Ledger.RetainedBytes = %d, want >= %d", l.RetainedBytes, len(keptBefore))
		}
	})

	t.Run("unwritable parent dir preserves parked dead_letter.jsonl", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0500 does not block rename as root")
		}
		o := testOutbox(t)
		if _, err := o.PinHubID("hub-A"); err != nil {
			t.Fatal(err)
		}
		parkDir := filepath.Join(o.Dir(), "relocated", "hub-A")
		if err := os.MkdirAll(parkDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parkDir, "hub_id"), []byte("hub-A"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantBytes := []byte("{\"dead\":\"line\"}\n")
		dlPath := filepath.Join(parkDir, "dead_letter.jsonl")
		if err := os.WriteFile(dlPath, wantBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(o.Dir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(o.Dir(), 0o700) })

		_, drainErr := o.drainParkedForHub(context.Background(), "hub-A", func(context.Context, []byte) error { return nil })
		if drainErr == nil {
			t.Fatal("drainParkedForHub with read-only parent dir = nil, want error")
		}
		gotBytes, rerr := os.ReadFile(dlPath)
		if rerr != nil || string(gotBytes) != string(wantBytes) {
			t.Fatalf("parked dead_letter.jsonl lost or altered: err=%v got=%q want=%q", rerr, gotBytes, wantBytes)
		}
	})
}

// TestRelocationParkedCountReadErrorSkipsCleanup verifies round-2 R1 (related):
// if staging.jsonl inside a parked unit fails to read during post-drain count,
// drainParkedForHub returns an error and does NOT delete staging.jsonl.
func TestRelocationParkedCountReadErrorSkipsCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0000 does not block reads as root")
	}
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	parkDir := filepath.Join(o.Dir(), "relocated", "hub-A")
	if err := os.MkdirAll(parkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parkDir, "hub_id"), []byte("hub-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	stagingPath := filepath.Join(parkDir, "staging.jsonl")
	if err := os.WriteFile(stagingPath, []byte("{\"event_id\":\"keep\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stagingPath, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stagingPath, 0o600) })

	// Use wrong verifiedHub? No: pass hub-A so finalize rotates? Actually
	// finalize rotates staging.jsonl via os.Rename (which succeeds even on mode
	// 0000), then finalizeFile tries to open finalizing-1.jsonl and fails,
	// leaving finalizing-1.jsonl unreadable. countPendingEventsInDir tries to
	// read finalizing-1.jsonl and returns an error, skipping cleanup!
	_, drainErr := o.drainParkedForHub(context.Background(), "hub-A", func(context.Context, []byte) error { return nil })
	if drainErr == nil {
		t.Fatal("drainParkedForHub with unreadable parked file = nil, want error")
	}
	entries, err := os.ReadDir(parkDir)
	if err != nil {
		t.Fatalf("parkDir removed despite read error: %v", err)
	}
	// Verify both that the unreadable data file survived AND that removable
	// bookkeeping (hub_id) was not deleted — otherwise a mutant that drops the
	// countErr guard in cleanupParkedUnit would still leave finalizing-* intact
	// via file classification while silently deleting hub_id.
	if _, err := os.Stat(filepath.Join(parkDir, "hub_id")); err != nil {
		t.Fatalf("removable bookkeeping hub_id was deleted despite countErr: %v", err)
	}
	foundData := false
	for _, e := range entries {
		if e.Name() == "staging.jsonl" || (len(e.Name()) > 11 && e.Name()[:11] == "finalizing-") {
			foundData = true
			_ = os.Chmod(filepath.Join(parkDir, e.Name()), 0o600)
		}
	}
	if !foundData {
		t.Fatalf("unreadable parked data file was deleted; entries=%v", entries)
	}

	// Direct cleanupParkedUnit check without po.finalize masking the returned error:
	// an unreadable ready-1.jsonl must cause cleanupParkedUnit itself to return
	// countErr and leave removable bookkeeping (hub_id) untouched.
	t.Run("direct_cleanupParkedUnit_propagates_countErr", func(t *testing.T) {
		o2 := testOutbox(t)
		if _, err := o2.PinHubID("hub-A"); err != nil {
			t.Fatal(err)
		}
		parkDir2 := filepath.Join(o2.Dir(), "relocated", "hub-A")
		if err := os.MkdirAll(parkDir2, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parkDir2, "hub_id"), []byte("hub-A"), 0o600); err != nil {
			t.Fatal(err)
		}
		readyPath := filepath.Join(parkDir2, "ready-1.jsonl")
		if err := os.WriteFile(readyPath, []byte("{\"event_id\":\"keep\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(readyPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(readyPath, 0o600) })

		unitParts := []string{relocatedDirName, "hub-A"}
		po := o2.newChildOutboxHandle(unitParts...)
		if err := o2.cleanupParkedUnit(po, unitParts, unitParts); err == nil {
			t.Fatal("cleanupParkedUnit with unreadable ready-1.jsonl = nil, want countErr")
		}
		if _, err := os.Stat(filepath.Join(parkDir2, "hub_id")); err != nil {
			t.Fatalf("removable bookkeeping hub_id was deleted despite countErr: %v", err)
		}
	})
}

// TestRelocationPeriodDirsSortedNumerically verifies round-2 O3: period-2 is
// drained before period-10 (numeric sort rather than lexical sort).
func TestRelocationPeriodDirsSortedNumerically(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}

	writePeriod := func(name, sourceID string) string {
		dir := filepath.Join(o.Dir(), "relocated", "hub-A", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "hub_id"), []byte("hub-A"), 0o600); err != nil {
			t.Fatal(err)
		}
		ev := draftFor("a", sourceID, outboxTestTS)
		ev.HubID = "hub-A"
		ev.ProducerEpoch = "ep-" + name
		ev.ProducerSeq = 1
		ev.SourceOccurrence = 1
		ev.EventID = "ev-" + name
		b, err := telemetrycontract.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ready-1.jsonl"), append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return ev.EventID
	}

	id2 := writePeriod("period-2", "rid1:p2")
	id10 := writePeriod("period-10", "rid1:p10")

	c := &capture{}
	if _, err := o.drainParkedForHub(context.Background(), "hub-A", c.send); err != nil {
		t.Fatalf("drainParkedForHub: %v", err)
	}
	if len(c.lines) != 2 {
		t.Fatalf("sent %d lines, want 2", len(c.lines))
	}
	got0 := decodeUsage(t, c.lines[0]).EventID
	got1 := decodeUsage(t, c.lines[1]).EventID
	if got0 != id2 || got1 != id10 {
		t.Fatalf("delivery order = [%s, %s], want [%s, %s]", got0, got1, id2, id10)
	}
}

// TestRelocationParkedUnitClassificationAndFailureInjection verifies the
// round-2 addendum: a table-driven test that builds a parked unit containing
// every outbox file kind, asserts nothing retained is lost or duplicated and
// all counters are exact after relink drain, and injects a failure at each
// mergeable file kind to confirm the unit stays intact until retry.
func TestRelocationParkedUnitClassificationAndFailureInjection(t *testing.T) {
	// Populate a parked unit with every file kind from the outbox layout.
	seedFullUnit := func(t *testing.T, o *AnalyticsOutbox, withKeptFiles bool) (parkDir string, readyEvID string) {
		t.Helper()
		parkDir = filepath.Join(o.Dir(), "relocated", "hub-A")
		if err := os.MkdirAll(filepath.Join(parkDir, "index"), 0o700); err != nil {
			t.Fatal(err)
		}
		ev := draftFor("a", "rid1:cls-ready", outboxTestTS)
		ev.HubID = "hub-A"
		ev.ProducerEpoch = "ep-parked"
		ev.ProducerSeq = 1
		ev.SourceOccurrence = 1
		ev.EventID = "ev-cls-ready"
		evBytes, err := telemetrycontract.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{
			"hub_id":             []byte("hub-A"),
			"epoch":              []byte("ep-parked"),
			"seq":                []byte("1"),
			"run_id":             []byte("run-old"),
			"cursor":             []byte("1 0"),
			"event_count":        []byte("1"),
			"staging.jsonl":      []byte(""),
			"ready-1.jsonl":      append(evBytes, '\n'),
			"dead_letter.jsonl":  []byte("{\"dead\":\"one\"}\n{\"dead\":\"two\"}\n"),
			"dead_letters":       []byte("2"),
			"quarantine-9.jsonl": []byte("{\"q\":\"kept\"}\n{\"torn\":"),
			"intent.corrupt-42":  []byte("{bad-intent"),
			"overflow":           []byte("3"),
			"oversize":           []byte("4"),
			"append_failed":      []byte("xx"),
			"sync_uncertain":     []byte("xxx"),
			"commit_deferred":    []byte("x"),
		}
		if withKeptFiles {
			files["relocation_history.jsonl"] = []byte("{\"operator\":\"test\"}\n")
			files["unknown_kept.txt"] = []byte("do-not-delete")
		}
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(parkDir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return parkDir, ev.EventID
	}

	t.Run("all file kinds happy path", func(t *testing.T) {
		o := testOutbox(t)
		if _, err := o.PinHubID("hub-A"); err != nil {
			t.Fatal(err)
		}
		parkDir, wantEvID := seedFullUnit(t, o, true)

		c := &capture{}
		if _, err := o.drainParkedForHub(context.Background(), "hub-A", c.send); err != nil {
			t.Fatalf("drainParkedForHub: %v", err)
		}
		if len(c.lines) != 1 || decodeUsage(t, c.lines[0]).EventID != wantEvID {
			t.Fatalf("delivered = %v, want [%s]", c.lines, wantEvID)
		}

		// Merged files exist byte-for-byte in parent outbox.
		dlMatches, _ := filepath.Glob(filepath.Join(o.Dir(), "dead_letter-parked-*.jsonl"))
		if len(dlMatches) != 1 {
			t.Fatalf("parent dead_letter-parked-*.jsonl = %v, want 1", dlMatches)
		}
		if b, err := os.ReadFile(dlMatches[0]); err != nil || string(b) != "{\"dead\":\"one\"}\n{\"dead\":\"two\"}\n" {
			t.Fatalf("merged dead_letter bytes = %q, err=%v", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(o.Dir(), "quarantine-9.jsonl")); err != nil || string(b) != "{\"q\":\"kept\"}\n{\"torn\":" {
			t.Fatalf("merged quarantine-9.jsonl = %q, err=%v", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(o.Dir(), "intent.corrupt-42")); err != nil || string(b) != "{bad-intent" {
			t.Fatalf("merged intent.corrupt-42 = %q, err=%v", b, err)
		}

		// Merged counters are exact.
		l := ledger(t, o)
		if l.DeadLettersTotal != 2 || l.OverflowTotal != 3 || l.OversizeTotal != 4 ||
			l.AppendFailedTotal != 2 || l.SyncUncertainTotal != 3 || l.CommitDeferredTotal != 1 ||
			l.QuarantineFiles != 1 {
			t.Fatalf("merged ledger counters = %+v", l)
		}

		// Kept files survived in parkDir; removable bookkeeping files were cleaned up.
		for _, kept := range []string{"relocation_history.jsonl", "unknown_kept.txt"} {
			if _, err := os.Stat(filepath.Join(parkDir, kept)); err != nil {
				t.Errorf("kept file %s was deleted: %v", kept, err)
			}
		}
		for _, removed := range []string{"hub_id", "epoch", "seq", "run_id", "cursor", "event_count", "staging.jsonl", "dead_letters", "index"} {
			if _, err := os.Stat(filepath.Join(parkDir, removed)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("removable entry %s still exists: err=%v", removed, err)
			}
		}

		// Second drain pass is idempotent: no counter double-count, no file duplication.
		if _, err := o.drainParkedForHub(context.Background(), "hub-A", c.send); err != nil {
			t.Fatalf("second drainParkedForHub: %v", err)
		}
		l2 := ledger(t, o)
		if l2.DeadLettersTotal != 2 || l2.OverflowTotal != 3 || l2.OversizeTotal != 4 ||
			l2.AppendFailedTotal != 2 || l2.SyncUncertainTotal != 3 || l2.CommitDeferredTotal != 1 {
			t.Fatalf("counters changed on second drain: %+v", l2)
		}
	})

	// Table-driven failure injection at every mergeable file kind: an injected
	// error must return non-nil, leave the failed file and bookkeeping intact,
	// and succeed cleanly on retry with exact counters and zero duplication.
	failTargets := []string{
		"dead_letter.jsonl",
		"quarantine-9.jsonl",
		"intent.corrupt-42",
		"overflow",
		"oversize",
		"append_failed",
		"sync_uncertain",
		"commit_deferred",
	}
	for _, target := range failTargets {
		t.Run("inject_fail_"+target, func(t *testing.T) {
			o := testOutbox(t)
			if _, err := o.PinHubID("hub-A"); err != nil {
				t.Fatal(err)
			}
			parkDir, _ := seedFullUnit(t, o, false)
			wantErr := errors.New("injected merge failure on " + target)
			o.parkedMergeHook = func(name string) error {
				if name == target {
					return wantErr
				}
				return nil
			}

			c := &capture{}
			_, err := o.drainParkedForHub(context.Background(), "hub-A", c.send)
			if !errors.Is(err, wantErr) {
				t.Fatalf("drainParkedForHub(fail=%s) = %v, want %v", target, err, wantErr)
			}
			// The failed file and unit bookkeeping must still exist.
			if _, serr := os.Stat(filepath.Join(parkDir, target)); serr != nil {
				t.Fatalf("failed file %s was lost: %v", target, serr)
			}
			if _, serr := os.Stat(filepath.Join(parkDir, "hub_id")); serr != nil {
				t.Fatalf("unit bookkeeping removed despite merge failure on %s: %v", target, serr)
			}

			// Clear fault and retry: unit drains and cleans up completely with exact counters.
			o.parkedMergeHook = nil
			if _, err := o.drainParkedForHub(context.Background(), "hub-A", c.send); err != nil {
				t.Fatalf("retry drainParkedForHub after %s: %v", target, err)
			}
			if _, serr := os.Stat(parkDir); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("parkDir still exists after clean retry from %s: %v", target, serr)
			}
			l := ledger(t, o)
			if l.DeadLettersTotal != 2 || l.OverflowTotal != 3 || l.OversizeTotal != 4 ||
				l.AppendFailedTotal != 2 || l.SyncUncertainTotal != 3 || l.CommitDeferredTotal != 1 ||
				l.QuarantineFiles != 1 {
				t.Fatalf("counters after retry from %s = %+v", target, l)
			}
		})
	}
}

// TestRelocationPartialRenameFailureDoesNotLoseParkedEvents verifies Pass-3 O1:
// when a non-crash rename error interrupts parking after ready-1.jsonl has been
// moved (leaving ready-2.jsonl, cursor, and relocate_intent on disk), a
// subsequent RunOnce must not let primary Drain advance the cursor past
// ready-1.jsonl or delete ready-2.jsonl; after the rename fault clears,
// recovery finishes parking both ready files and relink delivers both events.
func TestRelocationPartialRenameFailureDoesNotLoseParkedEvents(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev1 := mustAppend(t, o, draftFor("a", "rid1:r1", outboxTestTS), AppendWritten)
	if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}
	ev2 := mustAppend(t, o, draftFor("a", "rid1:r2", outboxTestTS.Add(time.Second)), AppendWritten)
	if _, err := o.finalize(context.Background(), "hub-A"); err != nil {
		t.Fatal(err)
	}
	// Ensure cursor exists at (1, 0) so it is included in the park file list.
	if err := o.writeCursor(1, 0); err != nil {
		t.Fatal(err)
	}

	// Inject a rename failure specifically on ready-2.jsonl (after ready-1.jsonl moves).
	failReady2 := true
	o.renameFile = func(oldpath, newpath string) error {
		if failReady2 && filepath.Base(oldpath) == readyName(2) {
			return errors.New("injected rename EIO on ready-2")
		}
		return os.Rename(oldpath, newpath)
	}

	cB := &capture{}
	dB := NewAnalyticsDrainer(o, cB.send, trustedHub("hub-B"))
	clock := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	dB.now = func() time.Time { return clock }

	// Tick 1: unconfirmed candidate (skip Drain check; focus on the confirmed tick).
	// Set retryAfter in the future only during tick 1 so ready-1 & ready-2 stay pending until confirmation.
	dB.retryAfter = clock.Add(analyticsRelocationConfirm)
	dB.RunOnce(context.Background())

	// Tick 2 (confirmed): relocateToHub fails mid-park after moving ready-1.jsonl.
	// In this SAME RunOnce, primary Drain runs while relocate_intent exists;
	// it MUST NOT drain ready-2 or advance the cursor past ready-1.
	clock = clock.Add(analyticsRelocationConfirm)
	dB.RunOnce(context.Background())

	if len(cB.lines) != 0 {
		t.Fatalf("primary Drain sent %d lines while relocate_intent was incomplete; want 0", len(cB.lines))
	}
	curFile, curOff, err := o.readCursor()
	if err != nil {
		t.Fatalf("readCursor: %v", err)
	}
	if curFile > 1 || (curFile == 1 && curOff > 0) {
		t.Fatalf("cursor advanced past parked ready-1 during half-executed relocate_intent: (%d, %d)", curFile, curOff)
	}

	// Clear the rename fault and run again: recovery completes parking cleanly.
	failReady2 = false
	clock = clock.Add(time.Minute)
	dB.RunOnce(context.Background())

	l := ledger(t, o)
	if l.PinnedHubID != "hub-B" || l.RelocatedUndelivered != 2 || l.RelocatedHubCount != 1 {
		t.Fatalf("after recovery: ledger = %+v, want pin=hub-B undelivered=2 hubs=1", l)
	}

	// Relink back to hub-A: BOTH events from ready-1 and ready-2 must deliver!
	cA := &capture{}
	dA := NewAnalyticsDrainer(reopen(t, o), cA.send, trustedHub("hub-A"))
	runConfirmed(dA)
	if len(cA.lines) != 2 {
		t.Fatalf("delivered %d lines on relink, want 2 (no parked event lost)", len(cA.lines))
	}
	gotIDs := map[string]bool{}
	for _, line := range cA.lines {
		gotIDs[decodeUsage(t, line).EventID] = true
	}
	if !gotIDs[ev1.EventID] || !gotIDs[ev2.EventID] {
		t.Fatalf("delivered IDs = %v, want %s and %s", gotIDs, ev1.EventID, ev2.EventID)
	}
}

// TestHubUsageSink_RelocatedGaugeOnlyOnCurrentEpoch verifies that
// relocated_undelivered and relocated_hub_count are sent only on current-epoch
// groups and heartbeats, never on old-epoch batches (such as relink drains),
// so old-epoch meter_health rows are not left with stale gauges.
func TestHubUsageSink_RelocatedGaugeOnlyOnCurrentEpoch(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	evOld := mustAppend(t, o, draftFor("agent-A", "rid1:old", outboxTestTS), AppendWritten)
	epochOld := evOld.ProducerEpoch

	// Relocate to hub-B so hub-A's event is parked (RelocatedUndelivered=1, RelocatedHubCount=1)
	// and the active outbox rotates to a new epoch.
	if _, err := o.relocateToHub("hub-B"); err != nil {
		t.Fatalf("relocateToHub: %v", err)
	}
	if err := o.EnsureRunEpoch("run-cur"); err != nil {
		t.Fatalf("EnsureRunEpoch: %v", err)
	}
	l := ledger(t, o)
	if l.Epoch == epochOld || l.RelocatedUndelivered != 1 || l.RelocatedHubCount != 1 {
		t.Fatalf("unexpected ledger after relocation: %+v", l)
	}

	evCurDraft := draftFor("agent-B", "rid1:cur", outboxTestTS.Add(time.Second))
	evCurDraft.RunID = "run-cur"
	evCur := mustAppend(t, o, evCurDraft, AppendWritten)
	if evCur.ProducerEpoch != l.Epoch {
		t.Fatalf("current event epoch = %q, want %q", evCur.ProducerEpoch, l.Epoch)
	}

	var reqs []telemetrycontract.UsageIngestRequest
	sink := NewHubUsageSink(o, HubUsageSinkConfig{
		RunID: "run-cur",
		Post: func(_ context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			reqs = append(reqs, req)
			return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
		},
	})

	oldLine, err := telemetrycontract.Marshal(evOld)
	if err != nil {
		t.Fatalf("marshal old event: %v", err)
	}
	curLine, err := telemetrycontract.Marshal(evCur)
	if err != nil {
		t.Fatalf("marshal cur event: %v", err)
	}

	if _, err := sink.SendBatch(context.Background(), [][]byte{oldLine, curLine}); err != nil {
		t.Fatalf("SendBatch: %v", err)
	}
	if err := sink.SendHeartbeat(context.Background(), ""); err != nil {
		t.Fatalf("SendHeartbeat: %v", err)
	}

	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3 (old-epoch batch, current-epoch batch, heartbeat)", len(reqs))
	}
	if reqs[0].ProducerEpoch != epochOld {
		t.Fatalf("req[0].ProducerEpoch = %q, want %q", reqs[0].ProducerEpoch, epochOld)
	}
	if reqs[0].RelocatedUndelivered != 0 || reqs[0].RelocatedHubCount != 0 {
		t.Errorf("old-epoch batch carried relocated gauge (%d, %d); want (0, 0)",
			reqs[0].RelocatedUndelivered, reqs[0].RelocatedHubCount)
	}
	if reqs[1].ProducerEpoch != l.Epoch {
		t.Fatalf("req[1].ProducerEpoch = %q, want %q", reqs[1].ProducerEpoch, l.Epoch)
	}
	if reqs[1].RelocatedUndelivered != 1 || reqs[1].RelocatedHubCount != 1 {
		t.Errorf("current-epoch batch relocated gauge = (%d, %d); want (1, 1)",
			reqs[1].RelocatedUndelivered, reqs[1].RelocatedHubCount)
	}
	if reqs[2].ProducerEpoch != l.Epoch || len(reqs[2].Events) != 0 {
		t.Fatalf("req[2] not current-epoch heartbeat: epoch=%q events=%d", reqs[2].ProducerEpoch, len(reqs[2].Events))
	}
	if reqs[2].RelocatedUndelivered != 1 || reqs[2].RelocatedHubCount != 1 {
		t.Errorf("heartbeat relocated gauge = (%d, %d); want (1, 1)",
			reqs[2].RelocatedUndelivered, reqs[2].RelocatedHubCount)
	}
}

// TestRelocationParkedUnitWithKeptFileDoesNotRefinalize verifies that a parked
// unit left holding a non-allow-listed file does not keep hasParkedForHub true
// or re-run finalize/drain on subsequent ticks, while a genuine finalize
// failure still leaves hasParkedForHub true and retries on the next tick.
func TestRelocationParkedUnitWithKeptFileDoesNotRefinalize(t *testing.T) {
	o := testOutbox(t)
	if _, err := o.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev1 := mustAppend(t, o, draftFor("agent-A", "rid1:kept-1", outboxTestTS), AppendWritten)
	if _, err := o.relocateToHub("hub-B"); err != nil {
		t.Fatalf("relocateToHub hub-B: %v", err)
	}

	// Place a non-allow-listed file in the parked unit (period-1 or parkRoot)
	// so cleanupParkedUnit cannot rmdir it after draining.
	parkRoot := filepath.Join(o.dir, relocatedDirName, "hub-A")
	period1 := filepath.Join(parkRoot, "period-1")
	if _, err := os.Stat(period1); err == nil {
		if err := os.WriteFile(filepath.Join(period1, "custom-kept.txt"), []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.WriteFile(filepath.Join(parkRoot, "custom-kept.txt"), []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Also add a period-2 with an unfinalized staging.jsonl to verify retry
	// when finalize fails, then succeeds.
	period2 := filepath.Join(parkRoot, "period-2")
	po2, err := OpenAnalyticsOutbox(period2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := po2.PinHubID("hub-A"); err != nil {
		t.Fatal(err)
	}
	ev2 := mustAppend(t, po2, draftFor("agent-A", "rid1:kept-2", outboxTestTS.Add(time.Second)), AppendWritten)

	// Make period-2 fail finalize before creating ready-*.jsonl via link hook.
	origLink := o.link
	failPeriod2 := true
	o.link = func(oldname, newname string) error {
		if failPeriod2 && filepath.Dir(newname) == period2 {
			return errors.New("injected finalize failure on period-2")
		}
		return origLink(oldname, newname)
	}

	if !o.hasParkedForHub("hub-A") {
		t.Fatal("hasParkedForHub(hub-A) = false before drain, want true")
	}

	c := &capture{}
	var drainedUnits []string
	drainFn := func(po *AnalyticsOutbox) (int, error) {
		drainedUnits = append(drainedUnits, po.dir)
		return po.Drain(context.Background(), c.send)
	}
	sent, drainErr := o.drainParkedUnits(context.Background(), "hub-A", drainFn)
	if drainErr == nil {
		t.Fatal("expected error from injected period-2 finalize failure")
	}
	if sent != 1 || len(c.lines) != 1 || decodeUsage(t, c.lines[0]).EventID != ev1.EventID {
		t.Fatalf("first drain sent=%d lines=%d, want 1 (%s)", sent, len(c.lines), ev1.EventID)
	}
	// period-2 still has pending files, so hasParkedForHub must remain true.
	if !o.hasParkedForHub("hub-A") {
		t.Fatal("hasParkedForHub(hub-A) = false after finalize failure, want true for retry")
	}

	// Clear the injected failure and track whether the already-drained unit
	// (holding only custom-kept.txt) is finalized/drained again.
	failPeriod2 = false
	keptUnit := parkRoot
	if _, err := os.Stat(period1); err == nil {
		keptUnit = period1
	}
	drainedUnits = nil

	sent, drainErr = o.drainParkedUnits(context.Background(), "hub-A", drainFn)
	if drainErr != nil {
		t.Fatalf("second drain failed: %v", drainErr)
	}
	if sent != 1 || len(c.lines) != 2 || decodeUsage(t, c.lines[1]).EventID != ev2.EventID {
		t.Fatalf("second drain sent=%d total=%d, want 1 more (%s)", sent, len(c.lines), ev2.EventID)
	}
	for _, u := range drainedUnits {
		if u == keptUnit {
			t.Errorf("already-drained parked unit %s was re-drained on retry tick (units=%v)", keptUnit, drainedUnits)
		}
	}

	// Now only custom-kept.txt remains: hasParkedForHub must be false and the
	// kept file must survive untouched.
	if o.hasParkedForHub("hub-A") {
		t.Errorf("hasParkedForHub(hub-A) = true when only non-allow-listed file remains; want false")
	}
	if _, err := os.Stat(filepath.Join(keptUnit, "custom-kept.txt")); err != nil {
		t.Errorf("custom-kept.txt missing: %v", err)
	}

	// Calling drainParkedUnits again must be a no-op.
	drainedUnits = nil
	sent, drainErr = o.drainParkedUnits(context.Background(), "hub-A", drainFn)
	if drainErr != nil || sent != 0 || len(drainedUnits) != 0 {
		t.Errorf("third drain: sent=%d err=%v drainedUnits=%v; want 0, nil, []", sent, drainErr, drainedUnits)
	}
}
