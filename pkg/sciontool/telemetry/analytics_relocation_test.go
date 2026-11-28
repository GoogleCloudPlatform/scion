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
