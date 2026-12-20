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

// Package voiceclient implements the pure-Go CLI client for Scion Voice Mode
// over the v1 pkg/voiceproto WebSocket protocol.
package voiceclient

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

var (
	// ErrAudioUnsupported indicates the current platform or build does not
	// have a supported native audio backend.
	ErrAudioUnsupported = fmt.Errorf("audio hardware unsupported: %w", errors.ErrUnsupported)

	// ErrAudioUnavailable indicates no usable audio capture or playback device
	// (or required OS audio utility / permission) is currently available.
	ErrAudioUnavailable = errors.New("audio device unavailable")
)

// CaptureStream reads raw PCM16 frames from an active microphone capture device.
// Implementations must be safe to Close concurrently with ReadFrame and must
// make Close idempotent so audio devices are always released deterministically.
type CaptureStream interface {
	ReadFrame(ctx context.Context) ([]byte, error)
	Close() error
}

// PlaybackStream writes raw PCM16 frames to an active audio output device.
// Drain signals end-of-stream and waits (bounded by ctx) for buffered audio
// to finish rendering before releasing the device. Flush immediately
// discards/silences any locally buffered audio for generation-fenced
// interruption. Close must be idempotent and immediately release the device.
type PlaybackStream interface {
	WriteFrame(ctx context.Context, pcm []byte) error
	Drain(ctx context.Context) error
	Flush() error
	Close() error
}

// AudioProvider opens capture and playback audio streams for a negotiated
// v1 voiceproto.AudioFormat. Tests inject a fake AudioProvider so unit and
// integration suites run cleanly in headless containers without real hardware.
type AudioProvider interface {
	OpenCapture(ctx context.Context, format voiceproto.AudioFormat) (CaptureStream, error)
	OpenPlayback(ctx context.Context, format voiceproto.AudioFormat) (PlaybackStream, error)
}

// DisabledAudioProvider is an AudioProvider that always reports
// ErrAudioUnavailable. It is useful for caption/card-only sessions or testing
// graceful degradation when no audio hardware is present.
type DisabledAudioProvider struct {
	Reason string
}

// OpenCapture always fails with ErrAudioUnavailable.
func (p DisabledAudioProvider) OpenCapture(_ context.Context, _ voiceproto.AudioFormat) (CaptureStream, error) {
	if p.Reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrAudioUnavailable, p.Reason)
	}
	return nil, ErrAudioUnavailable
}

// OpenPlayback always fails with ErrAudioUnavailable.
func (p DisabledAudioProvider) OpenPlayback(_ context.Context, _ voiceproto.AudioFormat) (PlaybackStream, error) {
	if p.Reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrAudioUnavailable, p.Reason)
	}
	return nil, ErrAudioUnavailable
}
