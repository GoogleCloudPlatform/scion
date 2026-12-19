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
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// BinaryFrameHeaderSize is the fixed wire size in bytes of a v1 binary audio frame header.
	//
	// Layout (big-endian):
	//   [0..1]   Magic ("VM": 0x56, 0x4D)
	//   [2]      Version (1)
	//   [3]      Kind (bits 0..1) | Flags (bits 2..3) | Reserved (bits 4..7, must be 0)
	//   [4..7]   StreamID (uint32)
	//   [8..15]  Epoch (uint64)
	//   [16..23] Generation (uint64; >= 1 for playback frames, 0 for input frames)
	//   [24..31] Sequence (uint64)
	//   [32..35] PayloadLen (uint32)
	//   [36..]   Payload ([]byte, exact PayloadLen bytes)
	BinaryFrameHeaderSize = 36

	// MaxAudioFramePayloadBytes bounds a single audio frame payload (64 KiB).
	MaxAudioFramePayloadBytes = 64 * 1024

	frameMagic0 byte = 'V'
	frameMagic1 byte = 'M'

	frameKindMask     byte = 0x03
	frameFlagMask     byte = 0x0C
	frameReservedMask byte = 0xF0
)

// FrameKind distinguishes client-to-hub input frames from hub-to-client playback frames.
type FrameKind uint8

const (
	FrameKindInput    FrameKind = 1
	FrameKindPlayback FrameKind = 2
)

// FrameFlags are optional per-frame metadata flags.
type FrameFlags uint8

const (
	// FrameFlagEndOfStream marks the final frame of an input or playback stream.
	FrameFlagEndOfStream FrameFlags = 0x04
	// FrameFlagCue marks a short non-verbal cue frame (e.g. arrival chime or waiting cue).
	FrameFlagCue FrameFlags = 0x08
)

// AudioFrame represents a v1 binary audio frame with its bound correlation header.
type AudioFrame struct {
	Version    uint8
	Kind       FrameKind
	Flags      FrameFlags
	StreamID   uint32
	Epoch      uint64
	Generation uint64
	Sequence   uint64
	Payload    []byte
}

// Validate checks all v1 binary frame invariants.
func (f AudioFrame) Validate() error {
	if f.Version != ProtocolVersion {
		return fmt.Errorf("unsupported binary frame version %d (want %d)", f.Version, ProtocolVersion)
	}
	switch f.Kind {
	case FrameKindInput:
		if f.Generation != 0 {
			return fmt.Errorf("input audio frame must have generation 0 (got %d)", f.Generation)
		}
		if f.Flags&FrameFlagCue != 0 {
			return errors.New("input audio frame cannot set cue flag")
		}
	case FrameKindPlayback:
		if f.Generation == 0 {
			return errors.New("playback audio frame requires generation >= 1")
		}
	default:
		return fmt.Errorf("invalid frame kind %d", f.Kind)
	}
	if byte(f.Flags)&^frameFlagMask != 0 {
		return fmt.Errorf("invalid frame flags 0x%02x", byte(f.Flags))
	}
	if f.StreamID == 0 {
		return errors.New("binary frame stream_id must be >= 1")
	}
	if f.Epoch == 0 {
		return errors.New("binary frame epoch must be >= 1")
	}
	if len(f.Payload) > MaxAudioFramePayloadBytes {
		return fmt.Errorf("binary frame payload length %d exceeds max %d", len(f.Payload), MaxAudioFramePayloadBytes)
	}
	return nil
}

// EncodeAudioFrame validates and serializes an AudioFrame into a binary WebSocket message.
func EncodeAudioFrame(f AudioFrame) ([]byte, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	buf := make([]byte, BinaryFrameHeaderSize+len(f.Payload))
	buf[0] = frameMagic0
	buf[1] = frameMagic1
	buf[2] = f.Version
	buf[3] = byte(f.Kind) | byte(f.Flags)
	binary.BigEndian.PutUint32(buf[4:8], f.StreamID)
	binary.BigEndian.PutUint64(buf[8:16], f.Epoch)
	binary.BigEndian.PutUint64(buf[16:24], f.Generation)
	binary.BigEndian.PutUint64(buf[24:32], f.Sequence)
	binary.BigEndian.PutUint32(buf[32:36], uint32(len(f.Payload)))
	copy(buf[BinaryFrameHeaderSize:], f.Payload)
	return buf, nil
}

// DecodeAudioFrame parses and validates a binary WebSocket message into an AudioFrame.
// The returned Payload is copied so mutating the input slice does not alias the frame.
func DecodeAudioFrame(data []byte) (AudioFrame, error) {
	if len(data) < BinaryFrameHeaderSize {
		return AudioFrame{}, fmt.Errorf("binary frame too short: %d bytes (need at least %d)", len(data), BinaryFrameHeaderSize)
	}
	if data[0] != frameMagic0 || data[1] != frameMagic1 {
		return AudioFrame{}, fmt.Errorf("invalid binary frame magic: 0x%02x 0x%02x", data[0], data[1])
	}
	if data[3]&frameReservedMask != 0 {
		return AudioFrame{}, fmt.Errorf("non-zero reserved header bits: 0x%02x", data[3])
	}
	payloadLen := binary.BigEndian.Uint32(data[32:36])
	if payloadLen > MaxAudioFramePayloadBytes {
		return AudioFrame{}, fmt.Errorf("binary frame declared payload length %d exceeds max %d", payloadLen, MaxAudioFramePayloadBytes)
	}
	if len(data) != BinaryFrameHeaderSize+int(payloadLen) {
		return AudioFrame{}, fmt.Errorf("binary frame length mismatch: got %d bytes, header declares %d payload bytes", len(data), payloadLen)
	}
	payload := make([]byte, payloadLen)
	copy(payload, data[BinaryFrameHeaderSize:])

	frame := AudioFrame{
		Version:    data[2],
		Kind:       FrameKind(data[3] & frameKindMask),
		Flags:      FrameFlags(data[3] & frameFlagMask),
		StreamID:   binary.BigEndian.Uint32(data[4:8]),
		Epoch:      binary.BigEndian.Uint64(data[8:16]),
		Generation: binary.BigEndian.Uint64(data[16:24]),
		Sequence:   binary.BigEndian.Uint64(data[24:32]),
		Payload:    payload,
	}
	if err := frame.Validate(); err != nil {
		return AudioFrame{}, err
	}
	return frame, nil
}
