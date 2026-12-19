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

package voiceproto

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestBinaryAudioFrameRoundTrip(t *testing.T) {
	inputPayload := []byte{0x01, 0x02, 0x03, 0x04}
	inFrame := AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindInput,
		Flags:      FrameFlagEndOfStream,
		StreamID:   7,
		Epoch:      3,
		Generation: 0,
		Sequence:   42,
		Payload:    inputPayload,
	}

	raw, err := EncodeAudioFrame(inFrame)
	if err != nil {
		t.Fatalf("EncodeAudioFrame(input): %v", err)
	}
	if len(raw) != BinaryFrameHeaderSize+len(inputPayload) {
		t.Fatalf("encoded len = %d, want %d", len(raw), BinaryFrameHeaderSize+len(inputPayload))
	}

	decoded, err := DecodeAudioFrame(raw)
	if err != nil {
		t.Fatalf("DecodeAudioFrame(input): %v", err)
	}
	if decoded.Version != inFrame.Version ||
		decoded.Kind != inFrame.Kind ||
		decoded.Flags != inFrame.Flags ||
		decoded.StreamID != inFrame.StreamID ||
		decoded.Epoch != inFrame.Epoch ||
		decoded.Generation != inFrame.Generation ||
		decoded.Sequence != inFrame.Sequence ||
		!bytes.Equal(decoded.Payload, inFrame.Payload) {
		t.Fatalf("decoded input frame mismatch:\nwant: %+v\ngot:  %+v", inFrame, decoded)
	}

	// Mutating raw wire bytes must not alias decoded.Payload.
	raw[BinaryFrameHeaderSize] = 0xFF
	if decoded.Payload[0] != 0x01 {
		t.Fatalf("decoded payload aliased wire buffer")
	}

	pbFrame := AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		Flags:      FrameFlagCue | FrameFlagEndOfStream,
		StreamID:   101,
		Epoch:      5,
		Generation: 9,
		Sequence:   11,
		Payload:    make([]byte, 960),
	}
	pbRaw, err := EncodeAudioFrame(pbFrame)
	if err != nil {
		t.Fatalf("EncodeAudioFrame(playback): %v", err)
	}
	pbDecoded, err := DecodeAudioFrame(pbRaw)
	if err != nil {
		t.Fatalf("DecodeAudioFrame(playback): %v", err)
	}
	if pbDecoded.Generation != 9 || pbDecoded.Epoch != 5 || pbDecoded.StreamID != 101 || pbDecoded.Sequence != 11 {
		t.Fatalf("decoded playback correlation mismatch: %+v", pbDecoded)
	}
}

func TestBinaryAudioFrameValidationErrors(t *testing.T) {
	validPlayback := func() AudioFrame {
		return AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindPlayback,
			StreamID:   1,
			Epoch:      1,
			Generation: 1,
			Sequence:   0,
			Payload:    []byte{0x00, 0x01},
		}
	}

	t.Run("playback_zero_generation", func(t *testing.T) {
		f := validPlayback()
		f.Generation = 0
		if _, err := EncodeAudioFrame(f); err == nil || !strings.Contains(err.Error(), "generation") {
			t.Fatalf("want generation error, got %v", err)
		}
	})

	t.Run("input_nonzero_generation", func(t *testing.T) {
		f := AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindInput,
			StreamID:   1,
			Epoch:      1,
			Generation: 2,
			Sequence:   0,
		}
		if _, err := EncodeAudioFrame(f); err == nil || !strings.Contains(err.Error(), "generation 0") {
			t.Fatalf("want input generation error, got %v", err)
		}
	})

	t.Run("input_cue_flag_rejected", func(t *testing.T) {
		f := AudioFrame{
			Version:  ProtocolVersion,
			Kind:     FrameKindInput,
			Flags:    FrameFlagCue,
			StreamID: 1,
			Epoch:    1,
		}
		if _, err := EncodeAudioFrame(f); err == nil || !strings.Contains(err.Error(), "cue") {
			t.Fatalf("want cue error, got %v", err)
		}
	})

	t.Run("zero_epoch_rejected", func(t *testing.T) {
		f := validPlayback()
		f.Epoch = 0
		if _, err := EncodeAudioFrame(f); err == nil || !strings.Contains(err.Error(), "epoch") {
			t.Fatalf("want epoch error, got %v", err)
		}
	})

	t.Run("zero_stream_id_rejected", func(t *testing.T) {
		f := validPlayback()
		f.StreamID = 0
		if _, err := EncodeAudioFrame(f); err == nil || !strings.Contains(err.Error(), "stream_id") {
			t.Fatalf("want stream_id error, got %v", err)
		}
	})

	t.Run("oversized_payload_rejected", func(t *testing.T) {
		f := validPlayback()
		f.Payload = make([]byte, MaxAudioFramePayloadBytes+1)
		if _, err := EncodeAudioFrame(f); err == nil || !strings.Contains(err.Error(), "exceeds max") {
			t.Fatalf("want max payload error, got %v", err)
		}
	})

	t.Run("decode_short_buffer", func(t *testing.T) {
		if _, err := DecodeAudioFrame([]byte("VM\x01")); err == nil || !strings.Contains(err.Error(), "too short") {
			t.Fatalf("want short frame error, got %v", err)
		}
	})

	t.Run("decode_bad_magic", func(t *testing.T) {
		raw, _ := EncodeAudioFrame(validPlayback())
		raw[0] = 'X'
		if _, err := DecodeAudioFrame(raw); err == nil || !strings.Contains(err.Error(), "magic") {
			t.Fatalf("want magic error, got %v", err)
		}
	})

	t.Run("decode_reserved_bits", func(t *testing.T) {
		raw, _ := EncodeAudioFrame(validPlayback())
		raw[3] |= 0x10
		if _, err := DecodeAudioFrame(raw); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("want reserved bits error, got %v", err)
		}
	})

	t.Run("decode_length_mismatch", func(t *testing.T) {
		raw, _ := EncodeAudioFrame(validPlayback())
		binary.BigEndian.PutUint32(raw[32:36], 10)
		if _, err := DecodeAudioFrame(raw); err == nil || !strings.Contains(err.Error(), "length mismatch") {
			t.Fatalf("want length mismatch error, got %v", err)
		}
	})
}
