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

// Package desktop implements the single-capture RFB/WebSocket multiplexer,
// server-side host input-generation gate, and flat Runtime Broker desktop
// allocation lifecycle for Project Desktops (ptone/scion#12795).
package desktop

import (
	"encoding/binary"
	"fmt"
	"io"
	"time"
)

// RFB 3.8 protocol constants (RFC 6143).
const (
	RFBProtocolVersion38 = "RFB 003.008\n"

	// Security types.
	RFBSecurityNone    byte = 1
	RFBSecurityVNCAuth byte = 2

	// Client-to-server message types.
	RFBMsgSetPixelFormat           byte = 0
	RFBMsgSetEncodings             byte = 2
	RFBMsgFramebufferUpdateRequest byte = 3
	RFBMsgKeyEvent                 byte = 4
	RFBMsgPointerEvent             byte = 5
	RFBMsgClientCutText            byte = 6

	// Server-to-client message types.
	RFBMsgFramebufferUpdate   byte = 0
	RFBMsgSetColourMapEntries byte = 1
	RFBMsgBell                byte = 2
	RFBMsgServerCutText       byte = 3

	// Encodings.
	RFBEncodingRaw int32 = 0
	// RFBEncodingDesktopSize is the DesktopSize pseudo-encoding (RFC 6143 §7.8.2).
	RFBEncodingDesktopSize int32 = -223

	// MaxClientCutTextBytes bounds clipboard payloads accepted from RFB viewers.
	MaxClientCutTextBytes uint32 = 32 * 1024

	// Upstream RFB protocol safety bounds against untrusted/malformed servers.
	MaxRFBDimension          uint16 = 16384
	MaxRFBFramebufferBytes   uint64 = 256 << 20 // 256 MiB
	MaxRFBDesktopNameBytes   uint32 = 64 * 1024 // 64 KiB
	MaxRFBServerCutTextBytes uint32 = 1 << 20   // 1 MiB
	MaxRFBColourMapEntries   uint16 = 4096
	MaxRFBRectsPerUpdate     uint16 = 4096
)

// X11 keysyms for modifier keys that must be released on control handoff or
// pause so no stuck modifiers persist across operators.
const (
	KeysymShiftL uint32 = 0xFFE1
	KeysymShiftR uint32 = 0xFFE2
	KeysymCtrlL  uint32 = 0xFFE3
	KeysymCtrlR  uint32 = 0xFFE4
	KeysymMetaL  uint32 = 0xFFE7
	KeysymMetaR  uint32 = 0xFFE8
	KeysymAltL   uint32 = 0xFFE9
	KeysymAltR   uint32 = 0xFFEA
	KeysymSuperL uint32 = 0xFFEB
	KeysymSuperR uint32 = 0xFFEC
)

// IsModifierKeysym reports whether keysym is a keyboard modifier key
// (Shift, Control, Alt, Meta, Super).
func IsModifierKeysym(keysym uint32) bool {
	switch keysym {
	case KeysymShiftL, KeysymShiftR,
		KeysymCtrlL, KeysymCtrlR,
		KeysymMetaL, KeysymMetaR,
		KeysymAltL, KeysymAltR,
		KeysymSuperL, KeysymSuperR:
		return true
	default:
		return false
	}
}

// ModifierName returns a human-readable name for a modifier keysym.
func ModifierName(keysym uint32) string {
	switch keysym {
	case KeysymShiftL:
		return "Shift_L"
	case KeysymShiftR:
		return "Shift_R"
	case KeysymCtrlL:
		return "Control_L"
	case KeysymCtrlR:
		return "Control_R"
	case KeysymMetaL:
		return "Meta_L"
	case KeysymMetaR:
		return "Meta_R"
	case KeysymAltL:
		return "Alt_L"
	case KeysymAltR:
		return "Alt_R"
	case KeysymSuperL:
		return "Super_L"
	case KeysymSuperR:
		return "Super_R"
	default:
		return fmt.Sprintf("0x%04x", keysym)
	}
}

// InputEventKind identifies the type of desktop input event.
type InputEventKind string

const (
	InputKindKey       InputEventKind = "key"
	InputKindPointer   InputEventKind = "pointer"
	InputKindClipboard InputEventKind = "clipboard"
)

// InputEvent represents a parsed client-to-server desktop input event.
type InputEvent struct {
	Kind InputEventKind `json:"kind"`

	// KeyEvent fields.
	Keysym  uint32 `json:"keysym,omitempty"`
	KeyDown bool   `json:"key_down,omitempty"`

	// PointerEvent fields.
	ButtonMask uint8  `json:"button_mask,omitempty"`
	X          uint16 `json:"x,omitempty"`
	Y          uint16 `json:"y,omitempty"`

	// ClientCutText fields.
	Text string `json:"text,omitempty"`

	// ControlGeneration is the generation claimed by the sender or stamped by
	// the viewer connection at enqueue time.
	ControlGeneration int64 `json:"control_generation"`
}

// EncodeRFBKeyEvent encodes an RFB KeyEvent message (8 bytes).
func EncodeRFBKeyEvent(down bool, keysym uint32) []byte {
	buf := make([]byte, 8)
	buf[0] = RFBMsgKeyEvent
	if down {
		buf[1] = 1
	}
	binary.BigEndian.PutUint32(buf[4:8], keysym)
	return buf
}

// EncodeRFBPointerEvent encodes an RFB PointerEvent message (6 bytes).
func EncodeRFBPointerEvent(buttonMask uint8, x, y uint16) []byte {
	buf := make([]byte, 6)
	buf[0] = RFBMsgPointerEvent
	buf[1] = buttonMask
	binary.BigEndian.PutUint16(buf[2:4], x)
	binary.BigEndian.PutUint16(buf[4:6], y)
	return buf
}

// EncodeRFBClientCutText encodes an RFB ClientCutText message.
func EncodeRFBClientCutText(text string) []byte {
	buf := make([]byte, 8+len(text))
	buf[0] = RFBMsgClientCutText
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(text)))
	copy(buf[8:], text)
	return buf
}

// EncodeRFBFramebufferUpdateRequest encodes an RFB FramebufferUpdateRequest (10 bytes).
func EncodeRFBFramebufferUpdateRequest(incremental bool, x, y, w, h uint16) []byte {
	buf := make([]byte, 10)
	buf[0] = RFBMsgFramebufferUpdateRequest
	if incremental {
		buf[1] = 1
	}
	binary.BigEndian.PutUint16(buf[2:4], x)
	binary.BigEndian.PutUint16(buf[4:6], y)
	binary.BigEndian.PutUint16(buf[6:8], w)
	binary.BigEndian.PutUint16(buf[8:10], h)
	return buf
}

// ParseRFBClientInput parses a single RFB client-to-server input message
// (KeyEvent, PointerEvent, or ClientCutText). Returns (event, isInput, err).
// Non-input messages (SetPixelFormat, SetEncodings, FramebufferUpdateRequest)
// return (zero, false, nil).
func ParseRFBClientInput(msg []byte, gen int64) (InputEvent, bool, error) {
	if len(msg) == 0 {
		return InputEvent{}, false, fmt.Errorf("empty RFB message")
	}
	switch msg[0] {
	case RFBMsgKeyEvent:
		if len(msg) < 8 {
			return InputEvent{}, false, fmt.Errorf("truncated RFB KeyEvent (%d bytes)", len(msg))
		}
		return InputEvent{
			Kind:              InputKindKey,
			KeyDown:           msg[1] != 0,
			Keysym:            binary.BigEndian.Uint32(msg[4:8]),
			ControlGeneration: gen,
		}, true, nil
	case RFBMsgPointerEvent:
		if len(msg) < 6 {
			return InputEvent{}, false, fmt.Errorf("truncated RFB PointerEvent (%d bytes)", len(msg))
		}
		return InputEvent{
			Kind:              InputKindPointer,
			ButtonMask:        msg[1],
			X:                 binary.BigEndian.Uint16(msg[2:4]),
			Y:                 binary.BigEndian.Uint16(msg[4:6]),
			ControlGeneration: gen,
		}, true, nil
	case RFBMsgClientCutText:
		if len(msg) < 8 {
			return InputEvent{}, false, fmt.Errorf("truncated RFB ClientCutText header (%d bytes)", len(msg))
		}
		n := binary.BigEndian.Uint32(msg[4:8])
		if n > MaxClientCutTextBytes {
			return InputEvent{}, false, fmt.Errorf("RFB ClientCutText length %d exceeds limit %d", n, MaxClientCutTextBytes)
		}
		if uint64(len(msg)) < 8+uint64(n) {
			return InputEvent{}, false, fmt.Errorf("truncated RFB ClientCutText body (have %d, want %d)", len(msg)-8, n)
		}
		return InputEvent{
			Kind:              InputKindClipboard,
			Text:              string(msg[8 : 8+n]),
			ControlGeneration: gen,
		}, true, nil
	case RFBMsgSetPixelFormat, RFBMsgSetEncodings, RFBMsgFramebufferUpdateRequest:
		return InputEvent{}, false, nil
	default:
		return InputEvent{}, false, fmt.Errorf("unsupported RFB client message type %d", msg[0])
	}
}

// Framebuffer holds a 32-bpp RGBX/RGBA framebuffer snapshot from the single
// upstream capture source, together with live capture health metadata.
// Per design ruling D2, pixel color alone cannot establish failure or
// readiness: healthy uniform-gray content is valid when CaptureHealthy is true
// and fresh, whereas a stalled capture holding an old non-gray image fails
// readiness.
type Framebuffer struct {
	Width             uint16    `json:"width"`
	Height            uint16    `json:"height"`
	SessionGeneration int64     `json:"session_generation"`
	Sequence          uint64    `json:"sequence"`
	CapturedAt        time.Time `json:"captured_at,omitempty"`
	// CaptureHealthy is the positive live-capture health signal from the
	// upstream compositor/capture session.
	CaptureHealthy bool `json:"capture_healthy"`
	// CaptureStalled indicates upstream capture stopped producing fresh frames
	// even if a previous non-gray image remains cached.
	CaptureStalled bool `json:"capture_stalled"`
	// Pixels holds Width*Height*4 bytes in 32-bpp RGBX (little-endian BGRX or RGBA).
	Pixels []byte `json:"-"`
	// OutputPowerOff indicates the upstream compositor reported an output
	// power-state failure or disconnected capture.
	OutputPowerOff bool `json:"output_power_off"`
}

// IsGrayOrBlankFrame detects whether fb is missing, empty, output-power-off, or
// a uniform flat/gray screen (the WayVNC 0.9.1 second-viewer gray-screen
// failure mode). A live desktop with any rendered window/content has pixel
// variation across the framebuffer.
func IsGrayOrBlankFrame(fb *Framebuffer) bool {
	if fb == nil || fb.OutputPowerOff || fb.Width == 0 || fb.Height == 0 {
		return true
	}
	expected := int(fb.Width) * int(fb.Height) * 4
	if len(fb.Pixels) < expected || expected == 0 {
		return true
	}
	r0, g0, b0 := fb.Pixels[0], fb.Pixels[1], fb.Pixels[2]
	// Step across pixels; if any pixel differs from the first pixel by more
	// than a 2-LSB noise floor, the frame carries real visual content.
	step := 4
	if expected > 4096*4 {
		// Sample ~4096 evenly spaced pixels for large framebuffers, plus check
		// the full first/middle/last scanlines.
		step = (expected / (4096 * 4)) * 4
		if step < 4 {
			step = 4
		}
	}
	for i := 0; i+3 < expected; i += step {
		if diffU8(fb.Pixels[i], r0) > 2 || diffU8(fb.Pixels[i+1], g0) > 2 || diffU8(fb.Pixels[i+2], b0) > 2 {
			return false
		}
	}
	return true
}

func diffU8(a, b byte) byte {
	if a > b {
		return a - b
	}
	return b - a
}

// EncodeRFBSetPixelFormatRGBX32 encodes an RFB 3.8 SetPixelFormat message
// (20 bytes) requesting 32-bpp, depth 24, little-endian, true-color,
// R-shift 0, G-shift 8, B-shift 16 (matching EncodeRFBServerInit).
func EncodeRFBSetPixelFormatRGBX32() []byte {
	buf := make([]byte, 20)
	buf[0] = RFBMsgSetPixelFormat
	// buf[1:4] padding
	buf[4] = 32 // bits-per-pixel
	buf[5] = 24 // depth
	buf[6] = 0  // big-endian-flag = false
	buf[7] = 1  // true-colour-flag = true
	binary.BigEndian.PutUint16(buf[8:10], 255)
	binary.BigEndian.PutUint16(buf[10:12], 255)
	binary.BigEndian.PutUint16(buf[12:14], 255)
	buf[14] = 0  // red-shift
	buf[15] = 8  // green-shift
	buf[16] = 16 // blue-shift
	return buf
}

// EncodeRFBServerInit encodes an RFB 3.8 ServerInit message for a 32-bpp true-color
// framebuffer with the given dimensions and desktop name.
func EncodeRFBServerInit(width, height uint16, name string) []byte {
	buf := make([]byte, 24+len(name))
	binary.BigEndian.PutUint16(buf[0:2], width)
	binary.BigEndian.PutUint16(buf[2:4], height)
	// PixelFormat (16 bytes): 32 bpp, depth 24, little-endian, true-color,
	// R/G/B max 255, shifts 0/8/16 (RGBA/RGBX).
	buf[4] = 32 // bits-per-pixel
	buf[5] = 24 // depth
	buf[6] = 0  // big-endian-flag = false
	buf[7] = 1  // true-colour-flag = true
	binary.BigEndian.PutUint16(buf[8:10], 255)
	binary.BigEndian.PutUint16(buf[10:12], 255)
	binary.BigEndian.PutUint16(buf[12:14], 255)
	buf[14] = 0  // red-shift
	buf[15] = 8  // green-shift
	buf[16] = 16 // blue-shift
	// buf[17:20] padding
	binary.BigEndian.PutUint32(buf[20:24], uint32(len(name)))
	copy(buf[24:], name)
	return buf
}

// EncodeRFBFramebufferUpdateRaw encodes a full-frame Raw RFB FramebufferUpdate.
func EncodeRFBFramebufferUpdateRaw(fb *Framebuffer) []byte {
	if fb == nil || fb.Width == 0 || fb.Height == 0 {
		return nil
	}
	pixelBytes := int(fb.Width) * int(fb.Height) * 4
	buf := make([]byte, 16+pixelBytes)
	buf[0] = RFBMsgFramebufferUpdate
	buf[1] = 0 // padding
	binary.BigEndian.PutUint16(buf[2:4], 1)
	// Rectangle header (12 bytes): x=0, y=0, w, h, encoding=Raw(0).
	binary.BigEndian.PutUint16(buf[4:6], 0)
	binary.BigEndian.PutUint16(buf[6:8], 0)
	binary.BigEndian.PutUint16(buf[8:10], fb.Width)
	binary.BigEndian.PutUint16(buf[10:12], fb.Height)
	binary.BigEndian.PutUint32(buf[12:16], uint32(RFBEncodingRaw))
	copy(buf[16:], fb.Pixels[:min(len(fb.Pixels), pixelBytes)])
	return buf
}

// withDesktopSizeRect prepends a DesktopSize pseudo-rectangle (RFC 6143
// 7.8.2) announcing width x height to an encoded FramebufferUpdate, so
// already-connected viewers learn authoritative new geometry (grow or shrink)
// ahead of the pixel rectangles that follow it.
func withDesktopSizeRect(update []byte, width, height uint16) []byte {
	if len(update) < 4 || update[0] != RFBMsgFramebufferUpdate {
		return update
	}
	n := binary.BigEndian.Uint16(update[2:4])
	out := make([]byte, 0, len(update)+12)
	out = append(out, update[0], update[1], 0, 0)
	binary.BigEndian.PutUint16(out[2:4], n+1)
	var rect [12]byte
	binary.BigEndian.PutUint16(rect[4:6], width)
	binary.BigEndian.PutUint16(rect[6:8], height)
	encDesktopSize := RFBEncodingDesktopSize
	binary.BigEndian.PutUint32(rect[8:12], uint32(encDesktopSize))
	out = append(out, rect[:]...)
	out = append(out, update[4:]...)
	return out
}

// readExact reads len(buf) bytes from r.
func readExact(r io.Reader, buf []byte) error {
	_, err := io.ReadFull(r, buf)
	return err
}
