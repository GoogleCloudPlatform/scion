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
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
)

// Hub-side framer for the guest Watch capture stream (ptone/scion#13143).
//
// The Hub is the only RFB client of one guest capture source. The framer
// delimits every message by its validated protocol lengths, never by where
// transport reads end, and publishes only complete framebuffers. It logs
// nothing and its errors carry no guest strings or payloads (numeric message
// types, encodings and geometry do appear). Nothing routes to it yet.
//
// Invalidation and caches: every snapshot carries the generation it was
// painted in. WatchFramer.Invalidate advances the generation and tells the
// sink to retire older ones before it returns, so the sink, which admits
// snapshots and retires generations under one lock of its own, can never keep
// or hand out a pre-invalidation snapshot afterwards. This is a source
// resync, not viewer revocation: which viewers may watch is not decided here.

var (
	// ErrWatchProtocol reports guest bytes outside the pinned RFB profile.
	ErrWatchProtocol = errors.New("desktop watch: capture source violated the RFB profile")
	// ErrWatchSourceUnqualified reports that the capture source sent its
	// clipboard, which a qualified Watch source never does.
	ErrWatchSourceUnqualified = errors.New("desktop watch: capture source sent clipboard data")
	// ErrWatchStalled reports a handshake, message or write that did not
	// finish within the configured stall timeout.
	ErrWatchStalled = errors.New("desktop watch: capture stream stalled")
	// ErrWatchAlreadyRun reports a second call to Run.
	ErrWatchAlreadyRun = errors.New("desktop watch: framer already run")
)

// WatchFrameSink receives the framer's output. No method may block on network
// I/O, and the framer holds no lock while calling any of them.
type WatchFrameSink interface {
	// Publish offers one complete snapshot, from the Run goroutine. The sink
	// must refuse it, returning false and keeping no reference, if
	// ref.Generation() is older than one already retired; that check and the
	// admission must be atomic with Retire. On true the sink owns ref and must
	// Release it; on false the framer releases it.
	Publish(ref *WatchFrameRef) bool
	// Retire makes every snapshot of a generation older than generation
	// unusable for new viewers, including cached ones. It is called from the
	// goroutine that calls WatchFramer.Invalidate, possibly concurrently and
	// out of order, so the sink keeps the highest value seen.
	Retire(generation uint64)
	// Invalidate reports, from the Run goroutine, that no earlier snapshot
	// describes the source any more (resize or end of stream), so none should
	// start a new viewer.
	Invalidate()
}

// WatchFramerConfig configures a WatchFramer. Every field is required.
type WatchFramerConfig struct {
	// Stream is the guest capture byte stream. The framer owns it and closes
	// it; Close must unblock a pending Read or Write.
	Stream io.ReadWriteCloser
	Sink   WatchFrameSink
	// DesktopBudget and HubBudget are charged together for every frame
	// allocation.
	DesktopBudget WatchByteBudget
	HubBudget     WatchByteBudget
	// Pace blocks until the next update may be requested.
	Pace func(ctx context.Context) error
	// StallTimeout bounds the handshake, each server message after its first
	// byte, and each write. Waiting for the next message is not bounded.
	StallTimeout time.Duration
}

// WatchFramer runs the RFB 3.8 / RGBX32 conversation for one stream.
type WatchFramer struct {
	cfg     WatchFramerConfig
	budgets watchBudgets

	started  atomic.Bool
	stalled  atomic.Bool
	geometry atomic.Uint32 // width<<16 | height; 0 before ServerInit
	epoch    atomic.Uint64 // generation, advanced by Invalidate
	writeMu  sync.Mutex

	// Owned by the Run goroutine.
	br       *bufio.Reader
	width    int
	height   int
	surface  []byte // working RGBX32 surface
	coverage watchCoverage
	charged  uint64 // bytes reserved for surface and coverage
	seq      uint64
	seen     uint64 // epoch the coverage belongs to
	declined bool   // last complete snapshot was refused by the budgets
}

// NewWatchFramer validates cfg.
func NewWatchFramer(cfg WatchFramerConfig) (*WatchFramer, error) {
	if cfg.Stream == nil || cfg.Sink == nil || cfg.DesktopBudget == nil ||
		cfg.HubBudget == nil || cfg.Pace == nil || cfg.StallTimeout <= 0 {
		return nil, errors.New("desktop watch: incomplete framer configuration")
	}
	return &WatchFramer{
		cfg:     cfg,
		budgets: watchBudgets{desktop: cfg.DesktopBudget, hub: cfg.HubBudget},
	}, nil
}

// Run performs the handshake and frames updates until the stream fails, the
// source misbehaves or ctx ends. It always returns a non-nil error, closes the
// stream, releases the working surface and invalidates the sink.
// ErrWatchSourceUnqualified is reported even if the stream also stalled or ctx
// ended. A second call returns ErrWatchAlreadyRun and does nothing.
func (f *WatchFramer) Run(ctx context.Context) (err error) {
	if !f.started.CompareAndSwap(false, true) {
		return ErrWatchAlreadyRun
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = f.cfg.Stream.Close() })
	defer func() {
		stopCancel()
		_ = f.cfg.Stream.Close()
		f.freeSurface()
		f.cfg.Sink.Invalidate()
		switch {
		case errors.Is(err, ErrWatchSourceUnqualified):
			// A disqualified source must stay visible to the caller.
		case ctx.Err() != nil:
			err = ctx.Err()
		case f.stalled.Load():
			err = ErrWatchStalled
		}
	}()

	f.br = bufio.NewReader(f.cfg.Stream)
	if err := f.handshake(); err != nil {
		return err
	}
	for {
		msgType, err := f.br.ReadByte()
		if err != nil {
			return fmt.Errorf("desktop watch: read capture stream: %w", err)
		}
		switch msgType {
		case desktop.RFBMsgBell:
			continue
		case desktop.RFBMsgServerCutText:
			// Fail on the type byte: the clipboard is never read.
			return ErrWatchSourceUnqualified
		case desktop.RFBMsgFramebufferUpdate:
		default:
			return fmt.Errorf("%w: server message type %d", ErrWatchProtocol, msgType)
		}
		if err := f.update(); err != nil {
			return err
		}
		if err := f.cfg.Pace(ctx); err != nil {
			return fmt.Errorf("desktop watch: pace update request: %w", err)
		}
		if err := f.requestNext(); err != nil {
			return err
		}
	}
}

// Invalidate discards the baseline: it advances the generation and retires
// older ones on the sink, so that once it returns no earlier snapshot can be
// admitted, and nothing more is published until a new full-coverage surface
// has arrived. It asks the source for one at once, since an outstanding
// incremental request may never be answered on an idle desktop. It is safe for
// concurrent use and may block on the write. The caller must not hold a lock
// that the sink's Retire takes.
func (f *WatchFramer) Invalidate() {
	f.cfg.Sink.Retire(f.epoch.Add(1))
	g := f.geometry.Load()
	if g == 0 {
		return // the initial request is already non-incremental
	}
	req := desktop.EncodeRFBFramebufferUpdateRequest(false, 0, 0, uint16(g>>16), uint16(g))
	if err := f.send(req); err != nil {
		_ = f.cfg.Stream.Close() // Run reports the broken stream
	}
}

// guard closes the stream if stop is not called within the stall timeout.
func (f *WatchFramer) guard() (stop func()) {
	t := time.AfterFunc(f.cfg.StallTimeout, func() {
		f.stalled.Store(true)
		_ = f.cfg.Stream.Close()
	})
	return func() { t.Stop() }
}

func (f *WatchFramer) send(msg []byte) error {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	defer f.guard()()
	if _, err := f.cfg.Stream.Write(msg); err != nil {
		return fmt.Errorf("desktop watch: write capture stream: %w", err)
	}
	return nil
}

func (f *WatchFramer) read(p []byte) error {
	if _, err := io.ReadFull(f.br, p); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("desktop watch: truncated capture message: %w", err)
	}
	return nil
}

func (f *WatchFramer) handshake() error {
	defer f.guard()()

	var version [12]byte
	if err := f.read(version[:]); err != nil {
		return err
	}
	if string(version[:]) != desktop.RFBProtocolVersion38 {
		return fmt.Errorf("%w: protocol version is not 3.8", ErrWatchProtocol)
	}
	if err := f.send([]byte(desktop.RFBProtocolVersion38)); err != nil {
		return err
	}

	var count [1]byte
	if err := f.read(count[:]); err != nil {
		return err
	}
	var types [255]byte
	if err := f.read(types[:count[0]]); err != nil {
		return err
	}
	if !slices.Contains(types[:count[0]], desktop.RFBSecurityNone) {
		return fmt.Errorf("%w: security type None not offered", ErrWatchProtocol)
	}
	if err := f.send([]byte{desktop.RFBSecurityNone}); err != nil {
		return err
	}
	var result [4]byte
	if err := f.read(result[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(result[:]) != 0 {
		return fmt.Errorf("%w: security handshake failed", ErrWatchProtocol)
	}
	if err := f.send([]byte{1}); err != nil { // ClientInit, shared
		return err
	}

	var init [24]byte
	if err := f.read(init[:]); err != nil {
		return err
	}
	width := int(binary.BigEndian.Uint16(init[0:2]))
	height := int(binary.BigEndian.Uint16(init[2:4]))
	if err := checkWatchGeometry(width, height); err != nil {
		return err
	}
	nameLen := binary.BigEndian.Uint32(init[20:24])
	if nameLen > desktop.MaxRFBDesktopNameBytes {
		return fmt.Errorf("%w: desktop name length %d", ErrWatchProtocol, nameLen)
	}
	if _, err := io.CopyN(io.Discard, f.br, int64(nameLen)); err != nil {
		return fmt.Errorf("desktop watch: truncated desktop name: %w", err)
	}

	if err := f.send(desktop.EncodeRFBSetPixelFormatRGBX32()); err != nil {
		return err
	}
	encodings := [12]byte{0: desktop.RFBMsgSetEncodings, 3: 2}
	raw, desktopSize := desktop.RFBEncodingRaw, desktop.RFBEncodingDesktopSize
	binary.BigEndian.PutUint32(encodings[4:8], uint32(raw))
	binary.BigEndian.PutUint32(encodings[8:12], uint32(desktopSize))
	if err := f.send(encodings[:]); err != nil {
		return err
	}
	if err := f.allocateSurface(width, height); err != nil {
		return err
	}
	return f.send(desktop.EncodeRFBFramebufferUpdateRequest(false, 0, 0, uint16(width), uint16(height)))
}

// update reads the rest of one FramebufferUpdate and publishes a snapshot if
// it left a complete baseline.
func (f *WatchFramer) update() error {
	defer f.guard()()
	if epoch := f.epoch.Load(); epoch != f.seen {
		f.seen = epoch
		f.coverage.reset()
	}

	var header [3]byte // padding, rectangle count
	if err := f.read(header[:]); err != nil {
		return err
	}
	rects := binary.BigEndian.Uint16(header[1:3])
	if rects > desktop.MaxRFBRectsPerUpdate {
		return fmt.Errorf("%w: %d rectangles in one update", ErrWatchProtocol, rects)
	}
	var (
		total   uint64 // Raw bytes in this update
		painted bool
		resized bool
	)
	for range rects {
		var rect [watchRectHeaderBytes]byte
		if err := f.read(rect[:]); err != nil {
			return err
		}
		x := int(binary.BigEndian.Uint16(rect[0:2]))
		y := int(binary.BigEndian.Uint16(rect[2:4]))
		w := int(binary.BigEndian.Uint16(rect[4:6]))
		h := int(binary.BigEndian.Uint16(rect[6:8]))
		switch encoding := int32(binary.BigEndian.Uint32(rect[8:12])); encoding {
		case desktop.RFBEncodingDesktopSize:
			// One per update bounds the reallocation work an update can ask
			// for.
			if resized {
				return fmt.Errorf("%w: repeated DesktopSize in one update", ErrWatchProtocol)
			}
			resized = true
			if err := checkWatchGeometry(w, h); err != nil {
				return err
			}
			f.cfg.Sink.Invalidate()
			if err := f.allocateSurface(w, h); err != nil {
				return err
			}
			painted = false
		case desktop.RFBEncodingRaw:
			if w == 0 || h == 0 || x+w > f.width || y+h > f.height {
				return fmt.Errorf("%w: rectangle (%d,%d %dx%d) outside %dx%d",
					ErrWatchProtocol, x, y, w, h, f.width, f.height)
			}
			total += uint64(w) * uint64(h) * 4
			if total > desktop.MaxRFBFramebufferBytes {
				return fmt.Errorf("%w: update exceeds %d bytes", ErrWatchProtocol, desktop.MaxRFBFramebufferBytes)
			}
			for row := y; row < y+h; row++ {
				off := (row*f.width + x) * 4
				if err := f.read(f.surface[off : off+w*4]); err != nil {
					return err
				}
			}
			f.coverage.mark(x, y, w, h)
			painted = true
		default:
			return fmt.Errorf("%w: encoding %d", ErrWatchProtocol, encoding)
		}
	}
	if !painted || !f.coverage.complete() || f.epoch.Load() != f.seen {
		return nil
	}
	ref, ok := newWatchSnapshot(f.budgets, uint16(f.width), uint16(f.height), f.seq+1, f.seen, f.surface)
	f.declined = !ok
	if !ok {
		// Older snapshots are still pinned. Drop this one, keep the stream,
		// and ask for the whole surface again.
		return nil
	}
	// Invalidate may have run while the snapshot was reserved and encoded.
	// The sink's generation check closes the window after this one.
	if f.epoch.Load() != f.seen || !f.cfg.Sink.Publish(ref) {
		ref.Release()
		return nil
	}
	f.seq++
	return nil
}

// requestNext asks for changes only while the baseline is valid, and for the
// whole surface otherwise.
func (f *WatchFramer) requestNext() error {
	incremental := f.coverage.complete() && !f.declined && f.epoch.Load() == f.seen
	return f.send(desktop.EncodeRFBFramebufferUpdateRequest(
		incremental, 0, 0, uint16(f.width), uint16(f.height)))
}

// allocateSurface replaces the working surface and coverage map, releasing the
// old pair before reserving the new one.
func (f *WatchFramer) allocateSurface(width, height int) error {
	f.freeSurface()
	surfaceBytes := width * height * 4
	n := uint64(surfaceBytes + watchCoverageBytes(width, height))
	if !f.budgets.reserve(n) {
		return fmt.Errorf("%w: %dx%d working surface", ErrWatchBudget, width, height)
	}
	f.charged = n
	f.width, f.height = width, height
	f.surface = make([]byte, surfaceBytes)
	f.coverage = newWatchCoverage(width, height)
	f.declined = false
	f.geometry.Store(uint32(width)<<16 | uint32(height))
	return nil
}

func (f *WatchFramer) freeSurface() {
	f.surface, f.coverage = nil, watchCoverage{}
	if f.charged > 0 {
		f.budgets.release(f.charged)
		f.charged = 0
	}
}

// checkWatchGeometry bounds an announced framebuffer size before anything is
// allocated for it.
func checkWatchGeometry(width, height int) error {
	limit := int(desktop.MaxRFBDimension)
	if width <= 0 || height <= 0 || width > limit || height > limit ||
		uint64(width)*uint64(height)*4 > desktop.MaxRFBFramebufferBytes {
		return fmt.Errorf("%w: framebuffer size %dx%d", ErrWatchProtocol, width, height)
	}
	return nil
}
