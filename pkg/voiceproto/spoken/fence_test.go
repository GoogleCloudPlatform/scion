// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package spoken

import (
	"errors"
	"testing"
	"time"
)

var t0 = time.Unix(10_000, 0)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

// playOne emits two 500ms frames starting at t0 (total 1s).
func playTwo(t *testing.T, f *Fence) uint64 {
	t.Helper()
	g := f.Begin()
	if err := f.Emit(g, 1, 500*time.Millisecond, false, at(0)); err != nil {
		t.Fatal(err)
	}
	if err := f.Emit(g, 2, 500*time.Millisecond, true, at(10)); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestFenceValidCompleteAndWindow(t *testing.T) {
	f := NewFence(Config{})
	g := playTwo(t, f)
	if err := f.Ack(g, 1, at(600)); err != nil {
		t.Fatal(err)
	}
	if err := f.Ack(g, 2, at(1100)); err != nil {
		t.Fatal(err)
	}
	if err := f.Complete(g, at(1100)); err != nil {
		t.Fatal(err)
	}
	end, ok := f.EchoEnd()
	if !ok || !end.Equal(at(1100).Add(700*time.Millisecond)) {
		t.Fatalf("echo end %v %v", end, ok)
	}
	w, err := f.OpenWindow("dev", "stream", 0, 4, at(1100))
	if err != nil {
		t.Fatal(err)
	}
	ev := Evidence{Challenge: w.Challenge, Device: "dev", Stream: "stream", StreamID: 1, Turn: 5, Seq: 1,
		CaptureStart: at(1900), CaptureEnd: at(2500)}
	if err := f.Consume(ev, at(3000)); err != nil {
		t.Fatalf("valid evidence: %v", err)
	}
	// Single use: a duplicate is refused.
	if err := f.Consume(ev, at(3000)); !errors.Is(err, ErrWindowClosed) {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestFenceRejects(t *testing.T) {
	type step func(f *Fence, g uint64) error
	cases := []struct {
		name string
		run  step
		want error
	}{
		{"bare completion without acks", func(f *Fence, g uint64) error { return f.Complete(g, at(1100)) }, ErrFenceIncomplete},
		{"ack beyond emitted", func(f *Fence, g uint64) error { return f.Ack(g, 3, at(1100)) }, ErrFenceImpossible},
		{"ack zero", func(f *Fence, g uint64) error { return f.Ack(g, 0, at(1100)) }, ErrFenceImpossible},
		{"premature ack (more audio than elapsed)", func(f *Fence, g uint64) error { return f.Ack(g, 2, at(300)) }, ErrFencePremature},
		{"out of order ack", func(f *Fence, g uint64) error {
			if err := f.Ack(g, 2, at(1100)); err != nil {
				return err
			}
			return f.Ack(g, 1, at(1200))
		}, ErrFenceOutOfOrder},
		{"early completion", func(f *Fence, g uint64) error {
			if err := f.Ack(g, 1, at(600)); err != nil {
				return err
			}
			if err := f.Ack(g, 2, at(700)); err != nil {
				return err
			}
			return f.Complete(g, at(700))
		}, ErrFencePremature},
		{"late completion", func(f *Fence, g uint64) error {
			if err := f.Ack(g, 2, at(1100)); err != nil {
				return err
			}
			return f.Complete(g, at(1000+250+3000+500))
		}, ErrFenceLate},
		{"stale generation", func(f *Fence, g uint64) error { return f.Ack(g-1, 1, at(600)) }, ErrFenceStaleGeneration},
		{"missing final ack of last frame", func(f *Fence, g uint64) error {
			if err := f.Ack(g, 1, at(600)); err != nil {
				return err
			}
			return f.Complete(g, at(1100))
		}, ErrFenceIncomplete},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewFence(Config{})
			g := playTwo(t, f)
			if err := tc.run(f, g); !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want %v", err, tc.want)
			}
			if _, ok := f.EchoEnd(); ok {
				t.Fatal("fence must stay closed")
			}
			if _, err := f.OpenWindow("d", "s", 0, 0, at(5000)); err == nil {
				t.Fatal("window must not open")
			}
		})
	}
}

func TestFenceBoundaryTolerance(t *testing.T) {
	// Exactly at the lower tolerance edge completes; 1ms earlier is premature.
	run := func(completeMs int) error {
		f := NewFence(Config{})
		g := playTwo(t, f)
		_ = f.Ack(g, 1, at(600))
		if err := f.Ack(g, 2, at(750)); err != nil {
			return err
		}
		return f.Complete(g, at(completeMs))
	}
	if err := run(750); err != nil {
		t.Fatalf("at lower edge: %v", err)
	}
	if err := run(749); !errors.Is(err, ErrFencePremature) {
		t.Fatalf("just before lower edge: %v", err)
	}
	// Upper deadline: 1000 + 250 + 3000.
	runLate := func(ms int) error {
		f := NewFence(Config{})
		g := playTwo(t, f)
		_ = f.Ack(g, 2, at(1100))
		return f.Complete(g, at(ms))
	}
	if err := runLate(4250); err != nil {
		t.Fatalf("at deadline: %v", err)
	}
	if err := runLate(4251); !errors.Is(err, ErrFenceLate) {
		t.Fatalf("past deadline: %v", err)
	}
}

func TestFenceGapsAndReorderedEmission(t *testing.T) {
	f := NewFence(Config{})
	g := f.Begin()
	_ = f.Emit(g, 1, time.Second, false, at(0))
	if err := f.Emit(g, 3, time.Second, true, at(1)); !errors.Is(err, ErrFenceOutOfOrder) {
		t.Fatalf("gap: %v", err)
	}
	if err := f.Complete(g, at(3000)); err == nil {
		t.Fatal("invalid fence must not complete")
	}
}

func TestFenceNewGenerationInvalidatesWindowAndInterruptCloses(t *testing.T) {
	f := NewFence(Config{})
	g := playTwo(t, f)
	_ = f.Ack(g, 2, at(1100))
	_ = f.Complete(g, at(1100))
	w, _ := f.OpenWindow("d", "s", 0, 0, at(1100))
	// A new playback generation closes the old window.
	f.Begin()
	ev := Evidence{Challenge: w.Challenge, Device: "d", Stream: "s", StreamID: 1, Turn: 1, Seq: 1, CaptureStart: at(5000), CaptureEnd: at(5100)}
	if err := f.Consume(ev, at(5200)); !errors.Is(err, ErrWindowClosed) {
		t.Fatalf("old window: %v", err)
	}
	// Barge-in after completion closes it too.
	f = NewFence(Config{})
	g = playTwo(t, f)
	_ = f.Ack(g, 2, at(1100))
	_ = f.Complete(g, at(1100))
	_, _ = f.OpenWindow("d", "s", 0, 0, at(1100))
	f.Invalidate()
	if _, ok := f.EchoEnd(); ok {
		t.Fatal("interrupted fence must be closed")
	}
}

func TestWindowEvidenceRejections(t *testing.T) {
	open := func() (*Fence, Window) {
		f := NewFence(Config{})
		g := playTwo(t, f)
		_ = f.Ack(g, 2, at(1100))
		_ = f.Complete(g, at(1100))
		w, err := f.OpenWindow("d", "s", 0, 2, at(1100))
		if err != nil {
			t.Fatal(err)
		}
		return f, w
	}
	good := func(w Window) Evidence {
		return Evidence{Challenge: w.Challenge, Device: "d", Stream: "s", StreamID: 1, Turn: 3, Seq: 1, CaptureStart: at(2000), CaptureEnd: at(2400)}
	}
	cases := map[string]struct {
		mut  func(e *Evidence)
		now  time.Time
		want error
	}{
		"wrong challenge":     {func(e *Evidence) { e.Challenge = "x" }, at(2500), ErrWindowEvidence},
		"cross device":        {func(e *Evidence) { e.Device = "other" }, at(2500), ErrWindowEvidence},
		"cross stream":        {func(e *Evidence) { e.Stream = "other" }, at(2500), ErrWindowEvidence},
		"earlier turn":        {func(e *Evidence) { e.Turn = 2 }, at(2500), ErrWindowEvidence},
		"bad sequence":        {func(e *Evidence) { e.Seq = 2 }, at(2500), ErrWindowEvidence},
		"no challenge":        {func(e *Evidence) { e.Challenge = "" }, at(2500), ErrWindowEvidence},
		"replayed stream id":  {func(e *Evidence) { e.StreamID = 0 }, at(2500), ErrWindowEvidence},
		"delayed past ttl":    {func(e *Evidence) {}, at(1100 + 21000), ErrWindowEvidence},
		"capture inside echo": {func(e *Evidence) { e.CaptureStart = at(1500) }, at(2500), ErrFenceOverlap},
		"capture began early": {func(e *Evidence) { e.CaptureStart = at(500) }, at(2500), ErrFenceOverlap},
		"end before start":    {func(e *Evidence) { e.CaptureEnd = at(1900) }, at(2500), ErrWindowEvidence},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, w := open()
			ev := good(w)
			tc.mut(&ev)
			if err := f.Consume(ev, tc.now); !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want %v", err, tc.want)
			}
			// A rejected attempt burns the window: a corrected retry fails.
			if err := f.Consume(good(w), at(2500)); !errors.Is(err, ErrWindowClosed) {
				t.Fatalf("retry after rejection: %v", err)
			}
		})
	}
}

func TestOpenWindowRequiresVerifiedPlayback(t *testing.T) {
	f := NewFence(Config{})
	if _, err := f.OpenWindow("d", "s", 0, 0, at(0)); !errors.Is(err, ErrFenceIncomplete) {
		t.Fatalf("idle: %v", err)
	}
	f.Begin()
	if _, err := f.OpenWindow("d", "s", 0, 0, at(0)); !errors.Is(err, ErrFenceIncomplete) {
		t.Fatalf("playing: %v", err)
	}
}
