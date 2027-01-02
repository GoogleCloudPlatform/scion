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
	"encoding/binary"
	"math/bits"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
)

const (
	// watchUpdateHeaderBytes is the FramebufferUpdate message header (4) plus
	// one Raw rectangle header (12).
	watchUpdateHeaderBytes = 16
	// watchRectHeaderBytes is one RFB rectangle header.
	watchRectHeaderBytes = 12
)

// watchSnapshot is one complete framebuffer, encoded once and shared by every
// holder. Its bytes are never modified after publication.
type watchSnapshot struct {
	budgets       watchBudgets
	width, height uint16
	sequence      uint64
	generation    uint64

	mu     sync.Mutex
	refs   int
	update []byte // Raw FramebufferUpdate, 16 + width*height*4 bytes
	resize []byte // update with a leading DesktopSize rect; built on demand
}

// WatchFrameRef is one holder's reference to a shared immutable snapshot. Each
// reference has one owner, which must call Release exactly when it no longer
// reads the returned bytes (for a writer: after the write has returned).
type WatchFrameRef struct {
	s        *watchSnapshot
	released bool // guarded by s.mu
}

// Width returns the framebuffer width in pixels.
func (r *WatchFrameRef) Width() uint16 { return r.s.width }

// Height returns the framebuffer height in pixels.
func (r *WatchFrameRef) Height() uint16 { return r.s.height }

// Sequence numbers the published snapshots of one framer, starting at 1.
func (r *WatchFrameRef) Sequence() uint64 { return r.s.sequence }

// Generation is the framer's invalidation generation the pixels belong to. A
// sink that has been told to retire a newer generation must not use them to
// start a viewer.
func (r *WatchFrameRef) Generation() uint64 { return r.s.generation }

// Update returns the complete Raw FramebufferUpdate message. The bytes are
// shared and read-only. It returns nil once this reference is released.
func (r *WatchFrameRef) Update() []byte {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if r.released {
		return nil
	}
	return r.s.update
}

// ResizeUpdate returns the same update preceded by a DesktopSize rectangle,
// for a viewer that has not yet been told this geometry. The variant is built
// once per snapshot, charged separately and shared. It returns false if this
// reference is released or the budget declines the variant.
func (r *WatchFrameRef) ResizeUpdate() ([]byte, bool) {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.released {
		return nil, false
	}
	if s.resize == nil {
		n := len(s.update) + watchRectHeaderBytes
		if !s.budgets.reserve(uint64(n)) {
			return nil, false
		}
		s.resize = encodeWatchResize(make([]byte, n), s.update, s.width, s.height)
	}
	return s.resize, true
}

// Retain returns a new, independently released reference to the same
// snapshot, or false if this reference is already released.
func (r *WatchFrameRef) Retain() (*WatchFrameRef, bool) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if r.released {
		return nil, false
	}
	r.s.refs++
	return &WatchFrameRef{s: r.s}, true
}

// Release drops this reference. It is idempotent. The last release returns the
// snapshot's bytes to the budgets.
func (r *WatchFrameRef) Release() {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	s.refs--
	if s.refs > 0 {
		return
	}
	// One release per reservation, as WatchByteBudget requires.
	updateBytes, resizeBytes := len(s.update), len(s.resize)
	s.update, s.resize = nil, nil
	s.budgets.release(uint64(updateBytes))
	if resizeBytes > 0 {
		s.budgets.release(uint64(resizeBytes))
	}
}

// newWatchSnapshot encodes pixels into a snapshot holding one reference. It
// returns false, having allocated nothing, if the budgets decline it.
func newWatchSnapshot(budgets watchBudgets, width, height uint16, sequence, generation uint64, pixels []byte) (*WatchFrameRef, bool) {
	if !budgets.reserve(uint64(watchUpdateHeaderBytes + len(pixels))) {
		return nil, false
	}
	s := &watchSnapshot{
		budgets:    budgets,
		width:      width,
		height:     height,
		sequence:   sequence,
		generation: generation,
		refs:       1,
		update: desktop.EncodeRFBFramebufferUpdateRaw(&desktop.Framebuffer{
			Width: width, Height: height, Pixels: pixels,
		}),
	}
	return &WatchFrameRef{s: s}, true
}

// encodeWatchResize writes update, with a DesktopSize rectangle inserted
// first, into out (len(update)+12 bytes).
func encodeWatchResize(out, update []byte, width, height uint16) []byte {
	copy(out, update[:4])
	binary.BigEndian.PutUint16(out[2:4], binary.BigEndian.Uint16(update[2:4])+1)
	rect := out[4 : 4+watchRectHeaderBytes]
	binary.BigEndian.PutUint16(rect[4:6], width)
	binary.BigEndian.PutUint16(rect[6:8], height)
	encoding := desktop.RFBEncodingDesktopSize
	binary.BigEndian.PutUint32(rect[8:12], uint32(encoding))
	copy(out[4+watchRectHeaderBytes:], update[4:])
	return out
}

// watchCoverage records which pixels of the current geometry have been written
// since the baseline was last invalidated, one bit per pixel, so that
// overlapping or repeated rectangles are counted once.
type watchCoverage struct {
	width   int
	pixels  int
	missing int
	bits    []byte
}

// watchCoverageBytes is the bitmap size for a width x height surface.
func watchCoverageBytes(width, height int) int { return (width*height + 7) / 8 }

func newWatchCoverage(width, height int) watchCoverage {
	return watchCoverage{
		width:   width,
		pixels:  width * height,
		missing: width * height,
		bits:    make([]byte, watchCoverageBytes(width, height)),
	}
}

func (c *watchCoverage) reset() {
	clear(c.bits)
	c.missing = c.pixels
}

func (c *watchCoverage) complete() bool { return c.missing == 0 }

// mark records an in-bounds rectangle as written.
func (c *watchCoverage) mark(x, y, w, h int) {
	for row := y; row < y+h && c.missing > 0; row++ {
		start := row*c.width + x
		for i, end := start, start+w; i < end; {
			shift := i % 8
			n := min(8-shift, end-i)
			mask := byte((1<<n)-1) << shift
			c.missing -= bits.OnesCount8(mask &^ c.bits[i/8])
			c.bits[i/8] |= mask
			i += n
		}
	}
}
