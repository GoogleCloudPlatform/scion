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

package guestwatch

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The watch-only RFB boundary (ptone/scion#13142). Pinning the guest-local
// capture socket does not by itself prevent input: RFB is bidirectional and
// any viewer byte reaches the capture server. ClientFilter parses every
// viewer-to-guest byte and forwards only what a watcher needs: the
// version and security handshake, a shared ClientInit, SetPixelFormat,
// SetEncodings restricted to display encodings, and FramebufferUpdateRequest.
// Keyboard, pointer, clipboard writes, remote resize, lifecycle (xvp) and
// known extensions are dropped whole and reported; an unknown message type,
// whose length cannot be known, ends the stream. A message is forwarded
// only once it is complete, so input split across reads or packed with
// display requests never reaches the capture server in part.
//
// Only the viewer-to-guest direction is filtered. Guest-to-viewer bytes are
// forwarded unchanged, including ServerCutText (the capture server sending
// its clipboard to the viewer): the guest does not parse or strip them
// in-stream. Watch therefore requires a qualified capture source that
// guarantees no clipboard egress before capture wiring is enabled.

// DenialKind classifies a viewer message the guest refused.
type DenialKind string

// Denial kinds.
const (
	DenyKeyboard       DenialKind = "keyboard"
	DenyPointer        DenialKind = "pointer"
	DenyClipboardWrite DenialKind = "clipboard_write"
	DenyResize         DenialKind = "remote_resize"
	DenyLifecycle      DenialKind = "lifecycle"
	DenyExtension      DenialKind = "unsupported_extension"
	DenyEncoding       DenialKind = "unsupported_encoding"
)

// Denial is one refused viewer message (or stripped encoding).
type Denial struct {
	Kind DenialKind
	// MessageType is the RFB client message type.
	MessageType byte
	// Encoding is the stripped encoding (DenyEncoding only).
	Encoding int32
}

// ErrProtocol ends a watch stream whose viewer bytes cannot be parsed as a
// supported watch-only RFB conversation. Nothing of the offending message
// was forwarded.
var ErrProtocol = errors.New("guestwatch: viewer RFB not allowed on a watch stream")

// RFB client message types.
const (
	msgSetPixelFormat           = 0
	msgSetEncodings             = 2
	msgFramebufferUpdateRequest = 3
	msgKeyEvent                 = 4
	msgPointerEvent             = 5
	msgClientCutText            = 6
	msgEnableContinuousUpdates  = 150
	msgClientFence              = 248
	msgXVP                      = 250
	msgSetDesktopSize           = 251
)

// RFB security type None: the only one a watch stream negotiates. The
// capture source is guest-loopback only and the grant is the authority.
const securityNone = 1

// maxEncodings bounds a SetEncodings message the filter will buffer.
const maxEncodings = 64

// maxFencePayload is the RFB Fence payload limit.
const maxFencePayload = 64

// allowedEncoding reports whether enc is a display encoding a watcher may
// request. Pseudo-encodings that announce a client capability for input,
// clipboard, resize, lifecycle or flow-control extensions are not listed,
// so the capture server never believes the viewer can use them.
func allowedEncoding(enc int32) bool {
	switch {
	case enc == 0, // Raw
		enc == 1,    // CopyRect
		enc == 2,    // RRE
		enc == 5,    // Hextile
		enc == 6,    // Zlib
		enc == 7,    // Tight
		enc == 15,   // TRLE
		enc == 16,   // ZRLE
		enc == -223, // DesktopSize (server-initiated size change)
		enc == -224, // LastRect
		enc == -239: // Cursor shape
		return true
	case enc >= -32 && enc <= -23: // JPEG quality level
		return true
	case enc >= -256 && enc <= -247: // compression level
		return true
	}
	return false
}

type filterState int

const (
	stateVersion filterState = iota
	stateSecurity
	stateClientInit
	stateMessages
	stateFailed
)

// ClientFilter is the viewer-to-guest half of a watch stream. It is not
// safe for concurrent use; one stream owns it.
type ClientFilter struct {
	// OnDeny, if set, is called for every refused message or stripped
	// encoding, in order.
	OnDeny func(Denial)

	state filterState
	buf   []byte
	// skip is the remaining payload of a denied message that is dropped as
	// it arrives without being buffered.
	skip uint64
}

func (f *ClientFilter) deny(d Denial) {
	if f.OnDeny != nil {
		f.OnDeny(d)
	}
}

func (f *ClientFilter) fail(format string, args ...any) error {
	f.state = stateFailed
	f.buf = nil
	return fmt.Errorf("%w: "+format, append([]any{ErrProtocol}, args...)...)
}

// Feed consumes viewer bytes p and returns the bytes to forward to the
// capture server. On error the stream must end; the returned bytes (whole
// messages that preceded the offending one) may still be forwarded.
func (f *ClientFilter) Feed(p []byte) ([]byte, error) {
	if f.state == stateFailed {
		return nil, fmt.Errorf("%w: stream already refused", ErrProtocol)
	}
	var out []byte
	for len(p) > 0 {
		if f.skip > 0 {
			n := min(uint64(len(p)), f.skip)
			f.skip -= n
			p = p[n:]
			continue
		}
		f.buf = append(f.buf, p...)
		p = nil
		fwd, err := f.drain()
		out = append(out, fwd...)
		if err != nil {
			return out, err
		}
		// A denied message with a long payload left part of it in buf:
		// drop what is already buffered and skip the rest as it arrives.
		if f.skip > 0 && len(f.buf) > 0 {
			n := min(uint64(len(f.buf)), f.skip)
			f.skip -= n
			rest := f.buf[n:]
			f.buf = nil
			p = rest
		}
	}
	return out, nil
}

// drain processes every complete unit in buf.
func (f *ClientFilter) drain() ([]byte, error) {
	var out []byte
	for f.skip == 0 {
		fwd, n, err := f.next()
		if err != nil {
			return out, err
		}
		if n == 0 {
			return out, nil // incomplete
		}
		out = append(out, fwd...)
		f.buf = f.buf[n:]
	}
	return out, nil
}

// next parses one unit from the head of buf. It returns the bytes to
// forward and how many bytes of buf it consumed; n == 0 means more bytes are
// needed. For a denied message with a payload it consumes the header and
// sets skip for the payload.
func (f *ClientFilter) next() (fwd []byte, n int, err error) {
	b := f.buf
	switch f.state {
	case stateVersion:
		if len(b) < 12 {
			return nil, 0, nil
		}
		switch string(b[:12]) {
		case "RFB 003.008\n", "RFB 003.007\n":
		default:
			return nil, 0, f.fail("unsupported protocol version %q", b[:12])
		}
		f.state = stateSecurity
		return b[:12], 12, nil
	case stateSecurity:
		if len(b) < 1 {
			return nil, 0, nil
		}
		if b[0] != securityNone {
			return nil, 0, f.fail("security type %d", b[0])
		}
		f.state = stateClientInit
		return b[:1], 1, nil
	case stateClientInit:
		if len(b) < 1 {
			return nil, 0, nil
		}
		// A non-shared ClientInit would disconnect every other viewer: the
		// guest always asks for a shared session.
		f.state = stateMessages
		return []byte{1}, 1, nil
	case stateMessages:
		if len(b) < 1 {
			return nil, 0, nil
		}
		return f.message(b)
	}
	return nil, 0, f.fail("stream already refused")
}

// need returns whether b holds at least n bytes.
func need(b []byte, n int) bool { return len(b) >= n }

func (f *ClientFilter) message(b []byte) ([]byte, int, error) {
	t := b[0]
	switch t {
	case msgSetPixelFormat:
		if !need(b, 20) {
			return nil, 0, nil
		}
		return b[:20], 20, nil
	case msgFramebufferUpdateRequest:
		if !need(b, 10) {
			return nil, 0, nil
		}
		return b[:10], 10, nil
	case msgSetEncodings:
		if !need(b, 4) {
			return nil, 0, nil
		}
		count := int(binary.BigEndian.Uint16(b[2:4]))
		if count > maxEncodings {
			return nil, 0, f.fail("SetEncodings with %d encodings", count)
		}
		total := 4 + 4*count
		if !need(b, total) {
			return nil, 0, nil
		}
		return f.encodings(b[:total], count), total, nil
	case msgKeyEvent:
		return f.drop(b, 8, 0, Denial{Kind: DenyKeyboard, MessageType: t})
	case msgPointerEvent:
		return f.drop(b, 6, 0, Denial{Kind: DenyPointer, MessageType: t})
	case msgXVP:
		return f.drop(b, 4, 0, Denial{Kind: DenyLifecycle, MessageType: t})
	case msgEnableContinuousUpdates:
		return f.drop(b, 10, 0, Denial{Kind: DenyExtension, MessageType: t})
	case msgClientCutText:
		if !need(b, 8) {
			return nil, 0, nil
		}
		// A negative length is the extended clipboard form; either way the
		// payload is dropped unread.
		l := int32(binary.BigEndian.Uint32(b[4:8]))
		payload := uint64(uint32(l))
		if l < 0 {
			payload = uint64(-int64(l))
		}
		return f.drop(b, 8, payload, Denial{Kind: DenyClipboardWrite, MessageType: t})
	case msgSetDesktopSize:
		if !need(b, 8) {
			return nil, 0, nil
		}
		return f.drop(b, 8, 16*uint64(b[6]), Denial{Kind: DenyResize, MessageType: t})
	case msgClientFence:
		if !need(b, 9) {
			return nil, 0, nil
		}
		l := uint64(b[8])
		if l > maxFencePayload {
			return nil, 0, f.fail("fence payload %d", l)
		}
		return f.drop(b, 9, l, Denial{Kind: DenyExtension, MessageType: t})
	}
	// Any other type is an extension whose length the guest cannot know:
	// refuse it and end the stream rather than guess.
	f.deny(Denial{Kind: DenyExtension, MessageType: t})
	return nil, 0, f.fail("unsupported client message type %d", t)
}

// drop refuses a message of header bytes followed by payload bytes. The
// header must be complete before anything is decided; the payload is
// skipped as it arrives.
func (f *ClientFilter) drop(b []byte, header int, payload uint64, d Denial) ([]byte, int, error) {
	if !need(b, header) {
		return nil, 0, nil
	}
	f.deny(d)
	f.skip = payload
	return nil, header, nil
}

// encodings rewrites a complete SetEncodings message keeping only the
// allowed display encodings, in the viewer's order.
func (f *ClientFilter) encodings(msg []byte, count int) []byte {
	out := make([]byte, 4, len(msg))
	copy(out, msg[:2])
	kept := 0
	for i := range count {
		raw := msg[4+4*i : 8+4*i]
		enc := int32(binary.BigEndian.Uint32(raw))
		if !allowedEncoding(enc) {
			f.deny(Denial{Kind: DenyEncoding, MessageType: msgSetEncodings, Encoding: enc})
			continue
		}
		out = append(out, raw...)
		kept++
	}
	binary.BigEndian.PutUint16(out[2:4], uint16(kept))
	return out
}
