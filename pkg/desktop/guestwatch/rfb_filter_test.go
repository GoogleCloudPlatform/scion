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
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"reflect"
	"testing"
)

// Wire encodings are written out here from the RFB specification (RFC 6143
// §7.5 and the community extension registry) rather than taken from any
// production encoder, so the filter is checked against the protocol.

func handshake() []byte {
	return append([]byte("RFB 003.008\n"), 1 /* security None */, 1 /* shared */)
}

func setPixelFormat() []byte {
	b := make([]byte, 20)
	b[0] = 0
	b[4], b[5], b[6], b[7] = 32, 24, 0, 1 // bpp, depth, big-endian, true-colour
	return b
}

func setEncodings(encs ...int32) []byte {
	b := []byte{2, 0, 0, 0}
	binary.BigEndian.PutUint16(b[2:], uint16(len(encs)))
	for _, e := range encs {
		b = binary.BigEndian.AppendUint32(b, uint32(e))
	}
	return b
}

func fbUpdateRequest(incremental bool) []byte {
	b := []byte{3, 0, 0, 0, 0, 0, 0, 64, 0, 48}
	if incremental {
		b[1] = 1
	}
	return b
}

func keyEvent(down bool, keysym uint32) []byte {
	b := []byte{4, 0, 0, 0}
	if down {
		b[1] = 1
	}
	return binary.BigEndian.AppendUint32(b, keysym)
}

func pointerEvent(mask byte, x, y uint16) []byte {
	b := []byte{5, mask}
	b = binary.BigEndian.AppendUint16(b, x)
	return binary.BigEndian.AppendUint16(b, y)
}

func clientCutText(text string) []byte {
	b := []byte{6, 0, 0, 0}
	b = binary.BigEndian.AppendUint32(b, uint32(len(text)))
	return append(b, text...)
}

// extendedCutText is the extended clipboard form: a negative length.
func extendedCutText(payload []byte) []byte {
	b := []byte{6, 0, 0, 0}
	b = binary.BigEndian.AppendUint32(b, uint32(-int32(len(payload))))
	return append(b, payload...)
}

func setDesktopSize(w, h uint16, screens int) []byte {
	b := []byte{251, 0}
	b = binary.BigEndian.AppendUint16(b, w)
	b = binary.BigEndian.AppendUint16(b, h)
	b = append(b, byte(screens), 0)
	for range screens {
		b = append(b, make([]byte, 16)...)
	}
	return b
}

func xvp(op byte) []byte { return []byte{250, 0, 1, op} }

func enableContinuousUpdates() []byte { return []byte{150, 1, 0, 0, 0, 0, 0, 64, 0, 48} }

func clientFence(payload []byte) []byte {
	b := []byte{248, 0, 0, 0, 0, 0, 0, 1, byte(len(payload))}
	return append(b, payload...)
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// script is a full viewer conversation: legitimate display traffic with
// every denied message interleaved, and display traffic after each denial.
func script() (in, want []byte, wantDenials []DenialKind) {
	in = cat(
		handshake(),
		setPixelFormat(),
		setEncodings(16, 0, -223, -308, -309, -312, -313, int32(-1063131698), -258, 7, -239),
		fbUpdateRequest(false),
		keyEvent(true, 0x61), keyEvent(false, 0x61),
		fbUpdateRequest(true),
		pointerEvent(1, 10, 10), pointerEvent(0, 10, 10),
		clientCutText("rm -rf ~"),
		fbUpdateRequest(true),
		extendedCutText(bytes.Repeat([]byte{0xAB}, 300)),
		setDesktopSize(3840, 2160, 2),
		xvp(2), // xvp shutdown
		enableContinuousUpdates(),
		clientFence([]byte("ping")),
		fbUpdateRequest(true),
	)
	want = cat(
		handshake(),
		setPixelFormat(),
		setEncodings(16, 0, -223, 7, -239),
		fbUpdateRequest(false),
		fbUpdateRequest(true),
		fbUpdateRequest(true),
		fbUpdateRequest(true),
	)
	wantDenials = []DenialKind{
		DenyEncoding, DenyEncoding, DenyEncoding, DenyEncoding, DenyEncoding, DenyEncoding,
		DenyKeyboard, DenyKeyboard, DenyPointer, DenyPointer, DenyClipboardWrite, DenyClipboardWrite,
		DenyResize, DenyLifecycle, DenyExtension, DenyExtension,
	}
	return in, want, wantDenials
}

func feedChunks(t *testing.T, chunks [][]byte) ([]byte, []DenialKind) {
	t.Helper()
	var denials []DenialKind
	f := &ClientFilter{OnDeny: func(d Denial) { denials = append(denials, d.Kind) }}
	var out []byte
	for _, c := range chunks {
		fwd, err := f.Feed(c)
		if err != nil {
			t.Fatalf("Feed: %v", err)
		}
		out = append(out, fwd...)
	}
	return out, denials
}

func TestClientFilterCoalesced(t *testing.T) {
	in, want, wantDenials := script()
	out, denials := feedChunks(t, [][]byte{in})
	if !bytes.Equal(out, want) {
		t.Fatalf("forwarded\n %x\nwant\n %x", out, want)
	}
	if !reflect.DeepEqual(denials, wantDenials) {
		t.Fatalf("denials %v, want %v", denials, wantDenials)
	}
}

// Every split of the conversation forwards exactly the same bytes.
func TestClientFilterFragmented(t *testing.T) {
	in, want, wantDenials := script()
	var oneByte [][]byte
	for i := range in {
		oneByte = append(oneByte, in[i:i+1])
	}
	out, denials := feedChunks(t, oneByte)
	if !bytes.Equal(out, want) || !reflect.DeepEqual(denials, wantDenials) {
		t.Fatalf("byte-at-a-time: forwarded %x denials %v", out, denials)
	}
	r := rand.New(rand.NewPCG(13142, 1))
	for range 200 {
		var chunks [][]byte
		for rest := in; len(rest) > 0; {
			n := 1 + r.IntN(min(len(rest), 40))
			chunks = append(chunks, rest[:n])
			rest = rest[n:]
		}
		out, denials := feedChunks(t, chunks)
		if !bytes.Equal(out, want) || !reflect.DeepEqual(denials, wantDenials) {
			t.Fatalf("random split %d chunks: forwarded %x denials %v", len(chunks), out, denials)
		}
	}
}

// A partial input message is never forwarded, even when it follows a
// complete display request in the same read.
func TestClientFilterPartialInputNeverForwarded(t *testing.T) {
	f := &ClientFilter{}
	if _, err := f.Feed(handshake()); err != nil {
		t.Fatal(err)
	}
	ke := keyEvent(true, 0xff0d)
	out, err := f.Feed(cat(fbUpdateRequest(true), ke[:5]))
	if err != nil || !bytes.Equal(out, fbUpdateRequest(true)) {
		t.Fatalf("forwarded %x, %v", out, err)
	}
	out, err = f.Feed(ke[5:])
	if err != nil || len(out) != 0 {
		t.Fatalf("rest of the key event forwarded %x, %v", out, err)
	}
}

// A long clipboard write is skipped without buffering and the stream keeps
// working afterwards.
func TestClientFilterLargeClipboardSkipped(t *testing.T) {
	f := &ClientFilter{}
	if _, err := f.Feed(handshake()); err != nil {
		t.Fatal(err)
	}
	big := clientCutText(string(bytes.Repeat([]byte("x"), 1<<20)))
	for rest := big; len(rest) > 0; {
		n := min(len(rest), 4093)
		out, err := f.Feed(rest[:n])
		if err != nil || len(out) != 0 {
			t.Fatalf("clipboard bytes forwarded %d, %v", len(out), err)
		}
		if len(f.buf) > 64 {
			t.Fatalf("filter buffered %d bytes of a dropped payload", len(f.buf))
		}
		rest = rest[n:]
	}
	out, err := f.Feed(fbUpdateRequest(true))
	if err != nil || !bytes.Equal(out, fbUpdateRequest(true)) {
		t.Fatalf("after clipboard: forwarded %x, %v", out, err)
	}
}

func TestClientFilterNonSharedInitIsShared(t *testing.T) {
	f := &ClientFilter{}
	out, err := f.Feed(append([]byte("RFB 003.008\n"), 1, 0))
	if err != nil || !bytes.Equal(out, handshake()) {
		t.Fatalf("forwarded %x, %v", out, err)
	}
}

// Anything the filter cannot parse ends the stream, forwarding nothing of
// the offending message; whole messages before it may still be forwarded.
func TestClientFilterFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []byte
		want []byte
	}{
		{"unknown version", []byte("RFB 004.000\n"), nil},
		{"vnc auth", append([]byte("RFB 003.008\n"), 2), []byte("RFB 003.008\n")},
		{"unknown message type", cat(handshake(), fbUpdateRequest(true), []byte{127, 1, 2, 3}), cat(handshake(), fbUpdateRequest(true))},
		{"qemu extension", cat(handshake(), []byte{255, 0, 0, 1, 0, 0, 0, 0x1c, 0, 0, 0, 0x1e}), handshake()},
		{"oversized SetEncodings", cat(handshake(), []byte{2, 0, 0xff, 0xff}), handshake()},
		{"oversized fence", cat(handshake(), []byte{248, 0, 0, 0, 0, 0, 0, 0, 200}), handshake()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &ClientFilter{}
			out, err := f.Feed(tc.in)
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("err = %v, want ErrProtocol", err)
			}
			if !bytes.Equal(out, tc.want) {
				t.Fatalf("forwarded %x, want %x", out, tc.want)
			}
			if out, err := f.Feed(fbUpdateRequest(true)); err == nil || len(out) != 0 {
				t.Fatalf("a refused stream kept forwarding: %x, %v", out, err)
			}
		})
	}
}
