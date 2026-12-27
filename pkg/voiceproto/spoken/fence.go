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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Config holds the playback and echo thresholds. The defaults are engineering
// starting points for offline tests only: they have NOT been measured on
// physical speakers or headsets and an unmeasured combination must stay
// unavailable for release (see the Hub documentation of these values).
type Config struct {
	// ClockTolerance bounds clock skew between emission and client
	// acknowledgement when checking elapsed time against sample duration.
	ClockTolerance time.Duration
	// AckDeadline is how long after the expected end of playback a completion
	// may still be accepted.
	AckDeadline time.Duration
	// EchoTail is the quiet period after verified completion before fresh
	// input can qualify.
	EchoTail time.Duration
	// WindowTTL bounds how long a confirmation window stays open.
	WindowTTL time.Duration
	// MaxFrames bounds tracked frames per playback generation.
	MaxFrames int
}

// DefaultConfig returns the documented default thresholds.
func DefaultConfig() Config {
	return Config{
		ClockTolerance: 250 * time.Millisecond,
		AckDeadline:    3 * time.Second,
		EchoTail:       700 * time.Millisecond,
		WindowTTL:      20 * time.Second,
		MaxFrames:      4096,
	}
}

// Fence errors. Every one leaves the fence closed for that generation.
var (
	ErrFenceStaleGeneration = errors.New("spoken: stale playback generation")
	ErrFenceOutOfOrder      = errors.New("spoken: out-of-order playback event")
	ErrFenceImpossible      = errors.New("spoken: impossible playback acknowledgement")
	ErrFencePremature       = errors.New("spoken: premature playback completion")
	ErrFenceLate            = errors.New("spoken: late playback completion")
	ErrFenceInterrupted     = errors.New("spoken: playback interrupted")
	ErrFenceIncomplete      = errors.New("spoken: playback not verified complete")
	ErrFenceOverlap         = errors.New("spoken: capture overlaps playback or echo tail")
	ErrWindowClosed         = errors.New("spoken: no open confirmation window")
	ErrWindowEvidence       = errors.New("spoken: confirmation evidence rejected")
)

type fenceState int

const (
	fenceIdle fenceState = iota
	fencePlaying
	fenceComplete
	fenceInvalid
)

type frame struct {
	dur time.Duration
}

// Fence tracks one session+device playback generation at a time on the Hub
// and gates the single-use confirmation window. Not safe for concurrent use:
// the owning Session serialises access under its own lock.
type Fence struct {
	cfg Config

	gen   uint64
	state fenceState
	why   error

	frames     []frame
	totalDur   time.Duration
	firstEmit  time.Time
	lastEmit   time.Time
	finalSeen  bool
	ackedUpTo  int
	completeAt time.Time

	win *window
}

type window struct {
	challenge   string
	device      string
	streamNS    string
	streamFloor uint32
	gen         uint64
	afterTurn   uint64
	opensAt     time.Time
	expires     time.Time
}

// NewFence returns a closed fence.
func NewFence(cfg Config) *Fence {
	d := DefaultConfig()
	if cfg.ClockTolerance <= 0 {
		cfg.ClockTolerance = d.ClockTolerance
	}
	if cfg.AckDeadline <= 0 {
		cfg.AckDeadline = d.AckDeadline
	}
	if cfg.EchoTail <= 0 {
		cfg.EchoTail = d.EchoTail
	}
	if cfg.WindowTTL <= 0 {
		cfg.WindowTTL = d.WindowTTL
	}
	if cfg.MaxFrames <= 0 {
		cfg.MaxFrames = d.MaxFrames
	}
	return &Fence{cfg: cfg}
}

// Begin closes the fence for a new playback generation before any output is
// emitted, invalidating any open window, and returns the generation.
func (f *Fence) Begin() uint64 {
	f.gen++
	f.state = fencePlaying
	f.why = nil
	f.frames = f.frames[:0]
	f.totalDur = 0
	f.firstEmit, f.lastEmit, f.completeAt = time.Time{}, time.Time{}, time.Time{}
	f.finalSeen = false
	f.ackedUpTo = 0
	f.win = nil
	return f.gen
}

// Generation returns the current playback generation.
func (f *Fence) Generation() uint64 { return f.gen }

func (f *Fence) invalidate(err error) error {
	f.state = fenceInvalid
	f.why = err
	f.win = nil
	return err
}

// Invalidate closes the fence for the current generation (barge-in,
// interruption, handoff, disconnect).
func (f *Fence) Invalidate() {
	if f.state == fencePlaying || f.state == fenceComplete {
		_ = f.invalidate(ErrFenceInterrupted)
	}
}

func (f *Fence) check(gen uint64) error {
	if gen != f.gen {
		// A stale event invalidates the current attempt: ordering is uncertain.
		if f.state == fencePlaying || f.state == fenceComplete {
			_ = f.invalidate(ErrFenceStaleGeneration)
		}
		return ErrFenceStaleGeneration
	}
	switch f.state {
	case fencePlaying:
		return nil
	case fenceInvalid:
		return f.why
	default:
		return ErrFenceOutOfOrder
	}
}

// Emit records one frame emitted to the client. seq starts at 1 and must be
// contiguous; dur is the decoded sample duration of the frame.
func (f *Fence) Emit(gen uint64, seq int, dur time.Duration, final bool, now time.Time) error {
	if err := f.check(gen); err != nil {
		return err
	}
	if f.finalSeen || seq != len(f.frames)+1 || dur <= 0 || len(f.frames) >= f.cfg.MaxFrames {
		return f.invalidate(ErrFenceOutOfOrder)
	}
	if len(f.frames) == 0 {
		f.firstEmit = now
	}
	f.frames = append(f.frames, frame{dur: dur})
	f.totalDur += dur
	f.lastEmit = now
	f.finalSeen = final
	return nil
}

func (f *Fence) durThrough(n int) time.Duration {
	var d time.Duration
	for i := 0; i < n; i++ {
		d += f.frames[i].dur
	}
	return d
}

// Ack records a cumulative acknowledgement that frames 1..through were played.
// It must cover only emitted frames, never move backwards, and cannot claim
// more audio than the Hub's monotonic clock allows since first emission.
func (f *Fence) Ack(gen uint64, through int, now time.Time) error {
	if err := f.check(gen); err != nil {
		return err
	}
	if through < f.ackedUpTo {
		return f.invalidate(ErrFenceOutOfOrder)
	}
	if through > len(f.frames) || through < 1 {
		return f.invalidate(ErrFenceImpossible)
	}
	if now.Sub(f.firstEmit)+f.cfg.ClockTolerance < f.durThrough(through) {
		return f.invalidate(ErrFencePremature)
	}
	f.ackedUpTo = through
	return nil
}

// Complete is the client's playback-complete event. It is only a request to
// verify: completion holds only when the final frame was emitted, every frame
// was acknowledged in order, the elapsed time matches the full sample duration
// within tolerance and the finite deadline has not passed.
func (f *Fence) Complete(gen uint64, now time.Time) error {
	if err := f.check(gen); err != nil {
		return err
	}
	if !f.finalSeen || f.ackedUpTo != len(f.frames) || len(f.frames) == 0 {
		return f.invalidate(ErrFenceIncomplete)
	}
	elapsed := now.Sub(f.firstEmit)
	if elapsed+f.cfg.ClockTolerance < f.totalDur {
		return f.invalidate(ErrFencePremature)
	}
	if elapsed > f.totalDur+f.cfg.ClockTolerance+f.cfg.AckDeadline {
		return f.invalidate(ErrFenceLate)
	}
	f.state = fenceComplete
	f.completeAt = now
	return nil
}

// EchoTail returns the configured quiet period after assistant audio.
func (f *Fence) EchoTail() time.Duration { return f.cfg.EchoTail }

// EchoEnd returns when the echo guard after a verified completion ends.
func (f *Fence) EchoEnd() (time.Time, bool) {
	if f.state != fenceComplete {
		return time.Time{}, false
	}
	return f.completeAt.Add(f.cfg.EchoTail), true
}

// Evidence is the independently verified capture evidence for one fresh
// confirmation turn. Capture times come from the authorized input stream, not
// from when transcription finished.
type Evidence struct {
	// Challenge is the window challenge that was open when the authorized
	// input stream started (empty when none was open).
	Challenge string
	Device    string
	// Stream is the namespace of the authorized input stream (session and
	// epoch) and StreamID is the stream's own number, both taken from the
	// admitted capture, never supplied by the consumer.
	Stream       string
	StreamID     uint32
	Turn         uint64
	Seq          uint64
	CaptureStart time.Time
	CaptureEnd   time.Time
}

// Window is an open, single-use confirmation window.
type Window struct {
	Challenge string
	Gen       uint64
	OpensAt   time.Time
	Expires   time.Time
}

// OpenWindow opens the single-use confirmation window for the authorized
// input stream namespace. It requires verified completion of the whole
// readback; it never starts or unmutes capture. afterTurn is the highest turn
// already used and streamFloor the highest input stream already seen, so
// earlier turns and replayed streams can never qualify.
func (f *Fence) OpenWindow(device, streamNS string, streamFloor uint32, afterTurn uint64, now time.Time) (Window, error) {
	if f.state != fenceComplete {
		return Window{}, ErrFenceIncomplete
	}
	if device == "" || streamNS == "" {
		return Window{}, ErrWindowEvidence
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Window{}, fmt.Errorf("spoken: challenge: %w", err)
	}
	echoEnd := f.completeAt.Add(f.cfg.EchoTail)
	w := &window{
		challenge: hex.EncodeToString(b[:]), device: device, streamNS: streamNS,
		streamFloor: streamFloor, gen: f.gen, afterTurn: afterTurn, opensAt: echoEnd, expires: now.Add(f.cfg.WindowTTL),
	}
	f.win = w
	return Window{Challenge: w.challenge, Gen: w.gen, OpensAt: w.opensAt, Expires: w.expires}, nil
}

// Consume validates fresh evidence against the open window exactly once. The
// window is closed whether or not the evidence qualifies, so reuse, duplicates
// and delayed or cross-device evidence can never be retried.
func (f *Fence) Consume(ev Evidence, now time.Time) error {
	w := f.win
	if w == nil || f.state != fenceComplete || w.gen != f.gen {
		return ErrWindowClosed
	}
	f.win = nil
	switch {
	case w.challenge == "" || ev.Challenge != w.challenge, ev.Device != w.device, ev.Stream != w.streamNS:
		return ErrWindowEvidence
	case ev.StreamID <= w.streamFloor:
		return ErrWindowEvidence
	case ev.Turn <= w.afterTurn, ev.Seq > 1:
		return ErrWindowEvidence
	case now.After(w.expires):
		return ErrWindowEvidence
	case ev.CaptureEnd.Before(ev.CaptureStart):
		return ErrWindowEvidence
	case ev.CaptureStart.Before(w.opensAt):
		return ErrFenceOverlap
	}
	return nil
}
