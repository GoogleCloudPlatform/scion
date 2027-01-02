// Copyright 2027 Google LLC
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

package desktops

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The wire bytes below are written out from RFC 6143 rather than built with the
// production encoders, so the expectations are independent of them.

func watchInit(w, h uint16, name string) []byte {
	b := []byte("RFB 003.008\n")
	b = append(b, 1, 1)       // one security type: None
	b = append(b, 0, 0, 0, 0) // SecurityResult OK
	b = binary.BigEndian.AppendUint16(b, w)
	b = binary.BigEndian.AppendUint16(b, h)
	b = append(b, make([]byte, 16)...) // server's own pixel format
	b = binary.BigEndian.AppendUint32(b, uint32(len(name)))
	return append(b, name...)
}

type watchTestRect struct {
	x, y, w, h uint16
	enc        int32
	pix        []byte
}

func watchRaw(x, y, w, h uint16, seed byte) watchTestRect {
	return watchTestRect{x: x, y: y, w: w, h: h, pix: watchPattern(w, h, seed)}
}

func watchResize(w, h uint16) watchTestRect { return watchTestRect{w: w, h: h, enc: -223} }

// watchPattern returns distinct pixels for a seed; seed 0 is all black.
func watchPattern(w, h uint16, seed byte) []byte {
	p := make([]byte, int(w)*int(h)*4)
	if seed == 0 {
		return p
	}
	for i := range p {
		p[i] = seed + byte(i*7)
	}
	return p
}

func watchUpdate(rects ...watchTestRect) []byte {
	b := []byte{0, 0}
	b = binary.BigEndian.AppendUint16(b, uint16(len(rects)))
	for _, r := range rects {
		for _, v := range []uint16{r.x, r.y, r.w, r.h} {
			b = binary.BigEndian.AppendUint16(b, v)
		}
		b = binary.BigEndian.AppendUint32(b, uint32(r.enc))
		b = append(b, r.pix...)
	}
	return b
}

// watchSnapshotWire is the expected published message for a full surface.
func watchSnapshotWire(w, h uint16, pix []byte) []byte {
	return watchUpdate(watchTestRect{w: w, h: h, pix: pix})
}

func watchResizeWire(w, h uint16, pix []byte) []byte {
	return watchUpdate(watchResize(w, h), watchTestRect{w: w, h: h, pix: pix})
}

func watchRequest(incremental bool, w, h uint16) []byte {
	b := []byte{3, 0, 0, 0, 0, 0}
	if incremental {
		b[1] = 1
	}
	b = binary.BigEndian.AppendUint16(b, w)
	return binary.BigEndian.AppendUint16(b, h)
}

// watchScript serves scripted chunks, one per Read, and records writes.
type watchScript struct {
	chunks []io.Reader

	mu     sync.Mutex
	writes [][]byte
	closed bool
}

func newWatchScript(data []byte, cuts ...int) *watchScript {
	s := &watchScript{}
	prev := 0
	for _, c := range append(cuts, len(data)) {
		s.chunks = append(s.chunks, bytes.NewReader(data[prev:c]))
		prev = c
	}
	return s
}

func watchEvery(data []byte, n int) (cuts []int) {
	for i := n; i < len(data); i += n {
		cuts = append(cuts, i)
	}
	return cuts
}

func (s *watchScript) Read(p []byte) (int, error) {
	for len(s.chunks) > 0 {
		n, err := s.chunks[0].Read(p)
		if n > 0 {
			return n, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		s.chunks = s.chunks[1:]
	}
	return 0, io.EOF
}

func (s *watchScript) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, bytes.Clone(p))
	return len(p), nil
}

func (s *watchScript) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// requests returns the FramebufferUpdateRequests written.
func (s *watchScript) requests() (out [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.writes {
		if len(w) == 10 && w[0] == 3 {
			out = append(out, w)
		}
	}
	return out
}

type watchPublished struct {
	w, h   uint16
	seq    uint64
	update []byte
}

type watchSink struct {
	keep      bool // hold references instead of releasing them
	onPublish func(*WatchFrameRef)
	// beforeAdmit runs inside Publish before the generation check.
	beforeAdmit func(*WatchFrameRef)

	mu            sync.Mutex
	retired       uint64
	rejected      int
	frames        []watchPublished
	refs          []*WatchFrameRef
	invalidations int
}

func (s *watchSink) Publish(ref *WatchFrameRef) bool {
	if s.beforeAdmit != nil {
		s.beforeAdmit(ref)
	}
	s.mu.Lock()
	if ref.Generation() < s.retired {
		s.rejected++
		s.mu.Unlock()
		return false
	}
	s.frames = append(s.frames, watchPublished{ref.Width(), ref.Height(), ref.Sequence(), bytes.Clone(ref.Update())})
	if s.keep {
		s.refs = append(s.refs, ref)
	}
	s.mu.Unlock()
	if s.onPublish != nil {
		s.onPublish(ref)
	}
	if !s.keep {
		ref.Release()
	}
	return true
}

func (s *watchSink) Retire(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = max(s.retired, generation)
}

func (s *watchSink) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidations++
}

func (s *watchSink) published() []watchPublished {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]watchPublished(nil), s.frames...)
}

type watchHarness struct {
	framer       *WatchFramer
	sink         *watchSink
	desktop, hub *WatchByteLedger
	paced        int
}

func newWatchHarness(t *testing.T, stream io.ReadWriteCloser, desktopLimit, hubLimit uint64) *watchHarness {
	t.Helper()
	h := &watchHarness{
		sink:    &watchSink{},
		desktop: NewWatchByteLedger(desktopLimit),
		hub:     NewWatchByteLedger(hubLimit),
	}
	f, err := NewWatchFramer(WatchFramerConfig{
		Stream:        stream,
		Sink:          h.sink,
		DesktopBudget: h.desktop,
		HubBudget:     h.hub,
		Pace:          func(context.Context) error { h.paced++; return nil },
		StallTimeout:  30 * time.Second,
	})
	require.NoError(t, err)
	h.framer = f
	return h
}

func (h *watchHarness) requireEmptyLedgers(t *testing.T) {
	t.Helper()
	for _, r := range h.sink.refs {
		r.Release()
	}
	assert.Zero(t, h.desktop.Used(), "desktop ledger")
	assert.Zero(t, h.hub.Used(), "hub ledger")
}

const watchTestLimit = uint64(1) << 30

// runWatch frames a whole script and returns once the script is exhausted or
// the framer fails.
func runWatch(t *testing.T, data []byte, cuts ...int) (*watchHarness, *watchScript, error) {
	t.Helper()
	s := newWatchScript(data, cuts...)
	h := newWatchHarness(t, s, watchTestLimit, watchTestLimit)
	err := h.framer.Run(context.Background())
	require.Error(t, err)
	assert.True(t, s.closed, "stream must be closed")
	h.requireEmptyLedgers(t)
	return h, s, err
}

func watchConcat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func TestWatchFramerHandshakeAndCadence(t *testing.T) {
	data := watchConcat(watchInit(4, 2, "guest"),
		[]byte{2}, // Bell
		watchUpdate(watchRaw(0, 0, 4, 2, 1)),
		watchUpdate(watchRaw(1, 1, 1, 1, 9)),
	)
	h, s, err := runWatch(t, data)
	require.ErrorIs(t, err, io.EOF)

	assert.Equal(t, [][]byte{
		[]byte("RFB 003.008\n"),
		{1}, // security None
		{1}, // shared ClientInit
		{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 0, 8, 16, 0, 0, 0},
		{2, 0, 0, 2, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0x21},
		watchRequest(false, 4, 2),
		watchRequest(true, 4, 2),
		watchRequest(true, 4, 2),
	}, s.writes)
	assert.Equal(t, 2, h.paced, "every incremental request is paced")

	want := watchPattern(4, 2, 1)
	frames := h.sink.published()
	require.Len(t, frames, 2)
	assert.Equal(t, watchSnapshotWire(4, 2, want), frames[0].update)
	copy(want[(1*4+1)*4:], watchPattern(1, 1, 9))
	assert.Equal(t, watchSnapshotWire(4, 2, want), frames[1].update)
}

func TestWatchFramerArbitraryReadBoundaries(t *testing.T) {
	// A and B, then black pixels (runs of zero bytes that look like the start
	// of an update) before and after a resize.
	data := watchConcat(watchInit(8, 4, "x"),
		watchUpdate(watchRaw(0, 0, 8, 4, 1)),
		watchUpdate(watchRaw(0, 0, 8, 2, 100), watchRaw(0, 2, 8, 2, 150)),
		watchUpdate(watchRaw(0, 0, 8, 4, 0)),
		watchUpdate(watchResize(4, 4), watchRaw(0, 0, 4, 4, 0)),
		watchUpdate(watchRaw(0, 0, 4, 4, 33)),
	)
	b := watchConcat(watchPattern(8, 2, 100), watchPattern(8, 2, 150))
	want := [][]byte{
		watchSnapshotWire(8, 4, watchPattern(8, 4, 1)),
		watchSnapshotWire(8, 4, b),
		watchSnapshotWire(8, 4, watchPattern(8, 4, 0)),
		watchSnapshotWire(4, 4, watchPattern(4, 4, 0)),
		watchSnapshotWire(4, 4, watchPattern(4, 4, 33)),
	}
	check := func(t *testing.T, cuts []int) {
		t.Helper()
		h, _, err := runWatch(t, data, cuts...)
		require.ErrorIs(t, err, io.EOF)
		frames := h.sink.published()
		require.Len(t, frames, len(want), "cuts %v", cuts)
		for i, f := range frames {
			require.Equal(t, uint64(i+1), f.seq, "cuts %v", cuts)
			require.Equal(t, want[i], f.update, "frame %d cuts %v", i, cuts)
		}
	}
	t.Run("coalesced", func(t *testing.T) { check(t, nil) })
	t.Run("one byte", func(t *testing.T) { check(t, watchEvery(data, 1)) })
	t.Run("every two-chunk split", func(t *testing.T) {
		for cut := 1; cut < len(data); cut++ {
			check(t, []int{cut})
		}
	})
}

func TestWatchFramer32KiBChunks(t *testing.T) {
	data := watchConcat(watchInit(128, 128, ""),
		watchUpdate(watchRaw(0, 0, 128, 128, 1)),
		watchUpdate(watchRaw(0, 0, 128, 128, 2)),
	)
	h, _, err := runWatch(t, data, watchEvery(data, 32<<10)...)
	require.ErrorIs(t, err, io.EOF)
	frames := h.sink.published()
	require.Len(t, frames, 2)
	assert.Equal(t, watchSnapshotWire(128, 128, watchPattern(128, 128, 1)), frames[0].update)
	assert.Equal(t, watchSnapshotWire(128, 128, watchPattern(128, 128, 2)), frames[1].update)
}

func TestWatchFramerOverlapHoleIsWithheld(t *testing.T) {
	// Two copies of the left half add up to the full area but leave the right
	// half unwritten.
	hole := func(w, h uint16) []byte {
		return watchUpdate(watchRaw(0, 0, w/2, h, 5), watchRaw(0, 0, w/2, h, 6))
	}
	data := watchConcat(watchInit(10, 3, ""),
		hole(10, 3),
		watchUpdate(watchRaw(0, 0, 10, 3, 7)),
		watchUpdate(watchResize(12, 2)),
		hole(12, 2),
		watchUpdate(watchRaw(0, 0, 12, 2, 8)),
	)
	h, s, err := runWatch(t, data)
	require.ErrorIs(t, err, io.EOF)

	frames := h.sink.published()
	require.Len(t, frames, 2)
	assert.Equal(t, watchSnapshotWire(10, 3, watchPattern(10, 3, 7)), frames[0].update)
	assert.Equal(t, watchSnapshotWire(12, 2, watchPattern(12, 2, 8)), frames[1].update)
	assert.Equal(t, [][]byte{
		watchRequest(false, 10, 3), // initial
		watchRequest(false, 10, 3), // hole
		watchRequest(true, 10, 3),  // complete
		watchRequest(false, 12, 2), // resize
		watchRequest(false, 12, 2), // hole
		watchRequest(true, 12, 2),  // complete
	}, s.requests())
}

func TestWatchFramerBaselineAccumulatesAndIgnoresEmptyUpdates(t *testing.T) {
	data := watchConcat(watchInit(10, 2, ""),
		watchUpdate(),                        // nothing painted
		watchUpdate(watchRaw(0, 0, 7, 2, 1)), // unaligned bit ranges
		watchUpdate(watchRaw(3, 0, 6, 2, 2)), // overlapping
		watchUpdate(watchRaw(9, 0, 1, 1, 3)), // one pixel still missing
		watchUpdate(watchRaw(9, 1, 1, 1, 4)), // complete
		watchUpdate(),                        // still nothing painted
	)
	h, _, err := runWatch(t, data)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, h.sink.published(), 1)
}

func TestWatchFramerResizeSharedVariantAndAccounting(t *testing.T) {
	data := watchConcat(watchInit(8, 8, ""),
		watchUpdate(watchRaw(0, 0, 8, 8, 1)),
		watchUpdate(watchResize(4, 2), watchRaw(0, 0, 4, 2, 2)), // shrink
		watchUpdate(watchResize(16, 4), watchRaw(0, 0, 16, 4, 3)),
	)
	s := newWatchScript(data)
	h := newWatchHarness(t, s, watchTestLimit, watchTestLimit)
	h.sink.keep = true
	require.ErrorIs(t, h.framer.Run(context.Background()), io.EOF)

	const f0, f1, f2 = 16 + 8*8*4, 16 + 4*2*4, 16 + 16*4*4
	// The working surface is gone; every held snapshot is still charged.
	require.EqualValues(t, f0+f1+f2, h.desktop.Used())
	require.EqualValues(t, f0+f1+f2, h.hub.Used())
	require.Len(t, h.sink.refs, 3)

	big := h.sink.refs[2]
	other, ok := big.Retain()
	require.True(t, ok)
	v1, ok := big.ResizeUpdate()
	require.True(t, ok)
	v2, ok := other.ResizeUpdate()
	require.True(t, ok)
	assert.Equal(t, watchResizeWire(16, 4, watchPattern(16, 4, 3)), v1)
	assert.Same(t, &v1[0], &v2[0], "one shared resize variant")
	assert.Same(t, &big.Update()[0], &other.Update()[0], "one shared update")
	assert.Equal(t, watchSnapshotWire(16, 4, watchPattern(16, 4, 3)), big.Update())
	require.EqualValues(t, f0+f1+f2+f2+12, h.desktop.Used())

	big.Release()
	big.Release() // idempotent: must not consume other's reference
	assert.Nil(t, big.Update())
	_, ok = big.ResizeUpdate()
	assert.False(t, ok)
	_, ok = big.Retain()
	assert.False(t, ok)
	require.EqualValues(t, f0+f1+f2+f2+12, h.desktop.Used())
	assert.NotNil(t, other.Update())
	other.Release()
	require.EqualValues(t, f0+f1, h.desktop.Used())

	assert.Equal(t, watchSnapshotWire(4, 2, watchPattern(4, 2, 2)), h.sink.refs[1].Update())
	assert.Equal(t, 3, h.sink.invalidations, "two resizes and end of stream")
	h.requireEmptyLedgers(t)
}

func TestWatchFramerConcurrentRelease(t *testing.T) {
	ledger := NewWatchByteLedger(watchTestLimit)
	ref, ok := newWatchSnapshot(watchBudgets{ledger, NewWatchByteLedger(watchTestLimit)}, 2, 2, 1, 0, make([]byte, 16))
	require.True(t, ok)
	var wg sync.WaitGroup
	for range 16 {
		r, ok := ref.Retain()
		require.True(t, ok)
		wg.Add(2)
		for range 2 {
			go func() {
				defer wg.Done()
				r.ResizeUpdate()
				r.Release()
			}()
		}
	}
	ref.Release()
	wg.Wait()
	assert.Zero(t, ledger.Used())
}

func TestWatchFramerBudget(t *testing.T) {
	// 8x8: surface 256 + coverage 8, snapshot 272, resize variant 284.
	const work, snap = uint64(264), uint64(272)
	data := watchConcat(watchInit(8, 8, ""),
		watchUpdate(watchRaw(0, 0, 8, 8, 1)),
		watchUpdate(watchRaw(0, 0, 8, 8, 2)),
		watchUpdate(watchRaw(0, 0, 8, 8, 3)),
	)

	t.Run("surface declined by either ledger rolls back", func(t *testing.T) {
		for _, limits := range [][2]uint64{{work - 1, watchTestLimit}, {watchTestLimit, work - 1}, {0, 0}} {
			s := newWatchScript(data)
			h := newWatchHarness(t, s, limits[0], limits[1])
			require.ErrorIs(t, h.framer.Run(context.Background()), ErrWatchBudget)
			assert.Empty(t, h.sink.published())
			assert.Empty(t, s.requests())
			h.requireEmptyLedgers(t)
		}
	})

	t.Run("resized surface declined", func(t *testing.T) {
		s := newWatchScript(watchConcat(watchInit(8, 8, ""), watchUpdate(watchResize(16, 16))))
		h := newWatchHarness(t, s, work, work)
		require.ErrorIs(t, h.framer.Run(context.Background()), ErrWatchBudget)
		h.requireEmptyLedgers(t)
	})

	t.Run("snapshot declined while one is pinned, then recovers", func(t *testing.T) {
		s := newWatchScript(data)
		h := newWatchHarness(t, s, watchTestLimit, work+snap)
		h.sink.keep = true
		var held *WatchFrameRef
		h.sink.onPublish = func(r *WatchFrameRef) {
			_, ok := r.ResizeUpdate()
			assert.False(t, ok, "variant over the cap")
			assert.Equal(t, work+snap, h.hub.Used())
			assert.Equal(t, work+snap, h.desktop.Used(), "declined hub charge rolled back")
			held = r
		}
		paced := 0
		h.framer.cfg.Pace = func(context.Context) error {
			paced++
			if paced == 2 { // after the declined update B
				held.Release()
			}
			return nil
		}
		require.ErrorIs(t, h.framer.Run(context.Background()), io.EOF)

		frames := h.sink.published()
		require.Len(t, frames, 2)
		assert.Equal(t, watchSnapshotWire(8, 8, watchPattern(8, 8, 3)), frames[1].update)
		assert.EqualValues(t, 2, frames[1].seq)
		assert.Equal(t, [][]byte{
			watchRequest(false, 8, 8),
			watchRequest(true, 8, 8),
			watchRequest(false, 8, 8), // declined: full resync
			watchRequest(true, 8, 8),
		}, s.requests())
		h.requireEmptyLedgers(t)
	})

	t.Run("over-release panics", func(t *testing.T) {
		assert.Panics(t, func() { NewWatchByteLedger(10).Release(1) })
	})
}

func TestWatchFramerFailsClosed(t *testing.T) {
	const w, h = 8, 4
	start := watchInit(w, h, "")
	full := watchUpdate(watchRaw(0, 0, w, h, 1))
	patch := func(b []byte, off int, v ...byte) []byte {
		out := bytes.Clone(b)
		copy(out[off:], v)
		return out
	}
	tooMany := patch(full, 2, 0x10, 0x01) // 4097 rectangles
	tests := map[string]struct {
		data []byte
		want error
	}{
		"version":          {patch(start, 0, []byte("RFB 003.007\n")...), ErrWatchProtocol},
		"security type":    {patch(start, 13, 2), ErrWatchProtocol},
		"no security":      {patch(start, 12, 0), ErrWatchProtocol},
		"security result":  {patch(start, 17, 1), ErrWatchProtocol},
		"zero width":       {watchInit(0, 4, ""), ErrWatchProtocol},
		"width over bound": {watchInit(16385, 1, ""), ErrWatchProtocol},
		"surface over cap": {watchInit(16384, 16384, ""), ErrWatchProtocol},
		"name over cap":    {patch(start, len(start)-4, 0, 1, 0, 1), ErrWatchProtocol},
		"truncated name":   {patch(start, len(start)-4, 0, 0, 0, 9), io.EOF},
		"rect count":       {watchConcat(start, tooMany), ErrWatchProtocol},
		"out of bounds": {watchConcat(start, watchUpdate(watchTestRect{x: 1, w: w, h: h})),
			ErrWatchProtocol},
		"empty rect": {watchConcat(start, watchUpdate(watchTestRect{w: 0, h: h})), ErrWatchProtocol},
		"encoding": {watchConcat(start, watchUpdate(watchTestRect{w: w, h: h, enc: 1})),
			ErrWatchProtocol},
		"resize over bound": {watchConcat(start, watchUpdate(watchResize(16385, 1))), ErrWatchProtocol},
		"repeated resize": {watchConcat(start, watchUpdate(watchResize(4, 4), watchResize(8, 8))),
			ErrWatchProtocol},
		"complete then bad rect": {watchConcat(start,
			watchUpdate(watchRaw(0, 0, w, h, 1), watchTestRect{w: w, h: h, enc: 7})), ErrWatchProtocol},
		"colour map":   {watchConcat(start, []byte{1, 0, 0, 0, 0, 0}), ErrWatchProtocol},
		"unknown type": {watchConcat(start, []byte{9}), ErrWatchProtocol},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h, _, err := runWatch(t, tc.data)
			if !errors.Is(tc.want, io.EOF) {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.Error(t, err)
			}
			assert.Empty(t, h.sink.published())
		})
	}

	t.Run("truncation at every offset", func(t *testing.T) {
		data := watchConcat(start, full)
		for n := range len(data) {
			h, _, err := runWatch(t, data[:n])
			require.Error(t, err)
			require.Empty(t, h.sink.published(), "truncated at %d", n)
		}
	})
}

func TestWatchFramerAggregateBytesBound(t *testing.T) {
	// 4096x4096 is 64 MiB, so the fifth full rectangle passes 256 MiB. Its
	// pixels are never sent: the header alone must be refused.
	const side = 4096
	update := []byte{0, 0, 0, 5}
	header := watchUpdate(watchTestRect{w: side, h: side})[4:]
	s := &watchScript{chunks: []io.Reader{bytes.NewReader(watchInit(side, side, "")), bytes.NewReader(update)}}
	for range 4 {
		s.chunks = append(s.chunks, bytes.NewReader(header),
			io.LimitReader(watchZeros{}, side*side*4))
	}
	s.chunks = append(s.chunks, bytes.NewReader(header))
	h := newWatchHarness(t, s, watchTestLimit, watchTestLimit)
	require.ErrorIs(t, h.framer.Run(context.Background()), ErrWatchProtocol)
	assert.Empty(t, h.sink.published())
	h.requireEmptyLedgers(t)
}

type watchZeros struct{}

func (watchZeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestWatchFramerServerCutTextIsNeverReadOrLogged(t *testing.T) {
	const secret = "clipboard-secret-4f1c"
	var logs bytes.Buffer
	oldLogger, oldOutput := slog.Default(), log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(&logs)
	t.Cleanup(func() { slog.SetDefault(oldLogger); log.SetOutput(oldOutput) })

	cut := []byte{3, 0, 0, 0}
	cut = binary.BigEndian.AppendUint32(cut, uint32(len(secret)))
	cut = append(cut, secret...)
	data := watchConcat(watchInit(2, 2, ""), cut, watchUpdate(watchRaw(0, 0, 2, 2, 1)))
	h, s, err := runWatch(t, data)
	require.ErrorIs(t, err, ErrWatchSourceUnqualified)
	assert.Empty(t, h.sink.published())
	assert.NotContains(t, err.Error(), secret)
	assert.NotContains(t, logs.String(), secret)
	assert.Len(t, s.requests(), 1, "nothing requested after the clipboard message")
}

// watchPipe is the guest end of a framer running over net.Pipe.
type watchPipe struct {
	t      *testing.T
	conn   net.Conn
	h      *watchHarness
	frames chan []byte
	done   chan error
}

func startWatchPipe(t *testing.T, ctx context.Context, stall time.Duration) *watchPipe {
	t.Helper()
	hubEnd, guestEnd := net.Pipe()
	p := &watchPipe{t: t, conn: guestEnd, frames: make(chan []byte, 4), done: make(chan error, 1)}
	p.h = newWatchHarness(t, hubEnd, watchTestLimit, watchTestLimit)
	p.h.framer.cfg.StallTimeout = stall
	p.h.sink.onPublish = func(r *WatchFrameRef) { p.frames <- bytes.Clone(r.Update()) }
	require.NoError(t, guestEnd.SetDeadline(time.Now().Add(20*time.Second)))
	t.Cleanup(func() { _ = guestEnd.Close() })
	go func() { p.done <- p.h.framer.Run(ctx) }()
	return p
}

func (p *watchPipe) expect(n int) []byte {
	p.t.Helper()
	b := make([]byte, n)
	_, err := io.ReadFull(p.conn, b)
	require.NoError(p.t, err)
	return b
}

func (p *watchPipe) send(b []byte) {
	p.t.Helper()
	_, err := p.conn.Write(b)
	require.NoError(p.t, err)
}

func (p *watchPipe) handshake(w, h uint16) {
	p.t.Helper()
	init := watchInit(w, h, "")
	p.send(init[:12])
	p.expect(12)
	p.send(init[12:14])
	p.expect(1)
	p.send(init[14:18])
	p.expect(1)
	p.send(init[18:])
	p.expect(20)
	p.expect(12)
	assert.Equal(p.t, watchRequest(false, w, h), p.expect(10))
}

func TestWatchFramerInvalidateOnIdleDesktop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := startWatchPipe(t, ctx, 30*time.Second)
	p.handshake(4, 4)
	p.send(watchUpdate(watchRaw(0, 0, 4, 4, 1)))
	<-p.frames
	assert.Equal(t, watchRequest(true, 4, 4), p.expect(10))

	// The guest has nothing to answer the incremental request with.
	invalidated := make(chan struct{})
	go func() { p.h.framer.Invalidate(); close(invalidated) }()
	assert.Equal(t, watchRequest(false, 4, 4), p.expect(10))
	<-invalidated

	// A partial update after invalidation does not restore the baseline.
	p.send(watchUpdate(watchRaw(0, 0, 1, 1, 2)))
	assert.Equal(t, watchRequest(false, 4, 4), p.expect(10))
	assert.Empty(t, p.frames)
	p.send(watchUpdate(watchRaw(0, 0, 4, 4, 3)))
	assert.Equal(t, watchSnapshotWire(4, 4, watchPattern(4, 4, 3)), <-p.frames)
	assert.Equal(t, watchRequest(true, 4, 4), p.expect(10))

	cancel()
	require.ErrorIs(t, <-p.done, context.Canceled)
	p.h.requireEmptyLedgers(t)
	invalidations := p.h.sink.invalidations
	require.ErrorIs(t, p.h.framer.Run(context.Background()), ErrWatchAlreadyRun)
	assert.Equal(t, invalidations, p.h.sink.invalidations, "a refused run must not touch the sink")
}

func TestWatchFramerStall(t *testing.T) {
	stalls := map[string]func(p *watchPipe){
		"handshake": func(p *watchPipe) { p.send([]byte("RFB")) },
		"mid-update": func(p *watchPipe) {
			p.handshake(4, 4)
			p.send(watchUpdate(watchRaw(0, 0, 4, 4, 1))[:20])
		},
		"handshake write": func(p *watchPipe) { p.send([]byte("RFB 003.008\n")) }, // never read the reply
		"update request write": func(p *watchPipe) {
			p.handshake(4, 4)
			p.send(watchUpdate(watchRaw(0, 0, 4, 4, 1)))
			<-p.frames // the next request is never read
		},
		"invalidate write": func(p *watchPipe) {
			p.handshake(4, 4)
			p.send(watchUpdate(watchRaw(0, 0, 4, 4, 1)))
			<-p.frames
			p.expect(10)
			go p.h.framer.Invalidate() // its request is never read
		},
	}
	for name, stall := range stalls {
		t.Run(name, func(t *testing.T) {
			p := startWatchPipe(t, context.Background(), 200*time.Millisecond)
			stall(p)
			select {
			case err := <-p.done:
				require.ErrorIs(t, err, ErrWatchStalled)
			case <-time.After(10 * time.Second):
				t.Fatal("stalled stream not closed")
			}
			assert.Empty(t, p.frames)
			p.h.requireEmptyLedgers(t)
		})
	}
}

// watchTestBudget is a ledger that checks each Release matches an outstanding
// reservation, and can pause one Reserve of a given size.
type watchTestBudget struct {
	ledger *WatchByteLedger

	mu          sync.Mutex
	outstanding map[uint64]int
	released    map[uint64]int
	unmatched   []uint64
	pauseSize   uint64
	entered     chan struct{}
	resume      chan struct{}
}

func newWatchTestBudget() *watchTestBudget {
	return &watchTestBudget{
		ledger:      NewWatchByteLedger(watchTestLimit),
		outstanding: map[uint64]int{},
		released:    map[uint64]int{},
		entered:     make(chan struct{}),
		resume:      make(chan struct{}),
	}
}

func (b *watchTestBudget) Reserve(n uint64) bool {
	b.mu.Lock()
	pause := n == b.pauseSize
	if pause {
		b.pauseSize = 0
	}
	b.mu.Unlock()
	if pause {
		close(b.entered)
		<-b.resume
	}
	if !b.ledger.Reserve(n) {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.outstanding[n]++
	return true
}

func (b *watchTestBudget) Release(n uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.outstanding[n] == 0 {
		b.unmatched = append(b.unmatched, n)
		return
	}
	b.outstanding[n]--
	b.released[n]++
	b.ledger.Release(n)
}

func (b *watchTestBudget) releases(n uint64) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.released[n]
}

func TestWatchFramerReleasesEachReservationSeparately(t *testing.T) {
	budget := newWatchTestBudget()
	ref, ok := newWatchSnapshot(watchBudgets{budget, NewWatchByteLedger(watchTestLimit)}, 2, 2, 1, 0, make([]byte, 16))
	require.True(t, ok)
	_, ok = ref.ResizeUpdate()
	require.True(t, ok)
	ref.Release()
	assert.Empty(t, budget.unmatched)
	assert.Equal(t, 1, budget.releases(32))
	assert.Equal(t, 1, budget.releases(44))
	assert.Zero(t, budget.ledger.Used())
}

// TestWatchFramerInvalidateRacingPublication holds a complete post-handshake
// snapshot at each step on its way to the sink, invalidates, and lets it go.
func TestWatchFramerInvalidateRacingPublication(t *testing.T) {
	// 4x4: surface 64 + coverage 2, snapshot 80.
	const work, snap = uint64(66), uint64(80)
	for _, stage := range []string{"during reservation", "at sink admission"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := startWatchPipe(t, ctx, 30*time.Second)
			budget := newWatchTestBudget()
			// Run is blocked on the guest's version, so these are not yet read.
			p.h.framer.budgets.desktop = budget
			entered, resume := budget.entered, budget.resume
			p.handshake(4, 4)
			p.send(watchUpdate(watchRaw(0, 0, 4, 4, 1)))
			<-p.frames
			assert.Equal(t, watchRequest(true, 4, 4), p.expect(10))

			if stage == "during reservation" {
				budget.mu.Lock()
				budget.pauseSize = snap
				budget.mu.Unlock()
			} else {
				var once sync.Once
				p.h.sink.beforeAdmit = func(*WatchFrameRef) {
					once.Do(func() { close(entered); <-resume })
				}
			}
			p.send(watchUpdate(watchRaw(0, 0, 4, 4, 2)))
			<-entered

			invalidated := make(chan struct{})
			go func() { p.h.framer.Invalidate(); close(invalidated) }()
			assert.Equal(t, watchRequest(false, 4, 4), p.expect(10))
			<-invalidated // returns while the snapshot is still held
			close(resume)

			// The stale snapshot is dropped and a full surface requested.
			assert.Equal(t, watchRequest(false, 4, 4), p.expect(10))
			assert.Empty(t, p.frames, "stale snapshot admitted")
			assert.Equal(t, 2, budget.releases(snap), "first and stale snapshot, once each")
			assert.Equal(t, work, budget.ledger.Used())
			assert.Equal(t, work, p.h.hub.Used())

			p.send(watchUpdate(watchRaw(0, 0, 4, 4, 3)))
			assert.Equal(t, watchSnapshotWire(4, 4, watchPattern(4, 4, 3)), <-p.frames)
			assert.Equal(t, watchRequest(true, 4, 4), p.expect(10))

			cancel()
			require.ErrorIs(t, <-p.done, context.Canceled)
			frames := p.h.sink.published()
			require.Len(t, frames, 2)
			assert.EqualValues(t, 2, frames[1].seq)
			wantRejected := 0 // the framer's own re-check catches it first
			if stage == "at sink admission" {
				wantRejected = 1
			}
			assert.Equal(t, wantRejected, p.h.sink.rejected)
			assert.Empty(t, budget.unmatched)
			assert.Zero(t, budget.ledger.Used())
			p.h.requireEmptyLedgers(t)
		})
	}
}

func TestWatchFramerInvalidateBetweenRectangles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := startWatchPipe(t, ctx, 30*time.Second)
	p.handshake(4, 4)
	p.send(watchUpdate(watchRaw(0, 0, 4, 4, 1)))
	<-p.frames
	p.expect(10)

	update := watchUpdate(watchRaw(0, 0, 4, 4, 2), watchRaw(0, 0, 1, 1, 3))
	second := 4 + 12 + 4*4*4
	p.send(update[:second])
	// Accepted only once the framer has used up the first chunk, so it is now
	// inside this update.
	p.send(update[second : second+1])
	invalidated := make(chan struct{})
	go func() { p.h.framer.Invalidate(); close(invalidated) }()
	assert.Equal(t, watchRequest(false, 4, 4), p.expect(10))
	<-invalidated
	p.send(update[second+1:])

	assert.Equal(t, watchRequest(false, 4, 4), p.expect(10))
	assert.Empty(t, p.frames)
	cancel()
	require.ErrorIs(t, <-p.done, context.Canceled)
	assert.Len(t, p.h.sink.published(), 1)
	p.h.requireEmptyLedgers(t)
}

// watchHookReader runs hook once, just before its first Read.
type watchHookReader struct {
	r    io.Reader
	once sync.Once
	hook func()
}

func (h *watchHookReader) Read(p []byte) (int, error) {
	h.once.Do(h.hook)
	return h.r.Read(p)
}

func TestWatchFramerUnqualifiedSourceIsNotOverwritten(t *testing.T) {
	for _, name := range []string{"cancelled", "stalled"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cut := &watchHookReader{r: bytes.NewReader([]byte{3})}
			s := &watchScript{chunks: []io.Reader{bytes.NewReader(watchInit(2, 2, "")), cut}}
			h := newWatchHarness(t, s, watchTestLimit, watchTestLimit)
			cut.hook = cancel
			if name == "stalled" {
				cut.hook = func() { h.framer.stalled.Store(true) }
			}
			require.ErrorIs(t, h.framer.Run(ctx), ErrWatchSourceUnqualified)
			h.requireEmptyLedgers(t)
		})
	}
}

func TestWatchFramerConfig(t *testing.T) {
	_, err := NewWatchFramer(WatchFramerConfig{})
	assert.Error(t, err)
}
