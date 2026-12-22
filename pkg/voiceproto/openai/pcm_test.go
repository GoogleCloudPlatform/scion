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

package openai

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

func TestToOpenAIPCM24k_PassThroughPreservesTag(t *testing.T) {
	fmt24k := voiceproto.DefaultAudioFormat()
	in := providertest.UtteranceAudio(providertest.TagTurn1, 4)

	out, err := ToOpenAIPCM24k(in, fmt24k)
	if err != nil {
		t.Fatalf("ToOpenAIPCM24k: %v", err)
	}
	if !bytes.Equal(out, in) {
		t.Fatal("24kHz pass-through altered PCM bytes")
	}
	tag, ok := providertest.TagOf(out)
	if !ok || tag != providertest.TagTurn1 {
		t.Fatalf("TagOf = (%#x, %v), want (%#x, true)", tag, ok, providertest.TagTurn1)
	}
}

func TestPCMResampling_16kAnd48k(t *testing.T) {
	makeSine := func(rateHz, durationMs int) []byte {
		samples := (rateHz * durationMs) / 1000
		buf := make([]byte, samples*2)
		for i := range samples {
			v := int16(12000 * math.Sin(2*math.Pi*440.0*float64(i)/float64(rateHz)))
			binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
		}
		return buf
	}

	for _, rate := range []int{16000, 48000} {
		t.Run("rate", func(t *testing.T) {
			f := voiceproto.AudioFormat{
				Encoding:        voiceproto.AudioEncodingPCM16,
				SampleRateHz:    rate,
				Channels:        1,
				FrameDurationMs: 20,
			}
			// 100ms = 5 frames.
			src := makeSine(rate, 100)
			pcm24k, err := ToOpenAIPCM24k(src, f)
			if err != nil {
				t.Fatalf("ToOpenAIPCM24k(%dHz): %v", rate, err)
			}
			want24kBytes := (24000 * 100 / 1000) * 2
			if len(pcm24k) != want24kBytes {
				t.Fatalf("24kHz byte len = %d, want %d", len(pcm24k), want24kBytes)
			}

			back, err := FromOpenAIPCM24k(pcm24k, f)
			if err != nil {
				t.Fatalf("FromOpenAIPCM24k(%dHz): %v", rate, err)
			}
			if len(back) != len(src) {
				t.Fatalf("round-trip byte len = %d, want %d", len(back), len(src))
			}

			frames, err := FrameOpenAIPCM(pcm24k, f)
			if err != nil {
				t.Fatalf("FrameOpenAIPCM(%dHz): %v", rate, err)
			}
			if len(frames) != 5 {
				t.Fatalf("frames = %d, want 5", len(frames))
			}
			for i, fr := range frames {
				if len(fr) != f.BytesPerFrame() {
					t.Errorf("frame %d len = %d, want %d", i, len(fr), f.BytesPerFrame())
				}
			}
		})
	}
}

func TestFrameOpenAIPCM_PartialTailZeroPadded(t *testing.T) {
	f := voiceproto.DefaultAudioFormat() // 960 bytes/frame
	raw := make([]byte, f.BytesPerFrame()+100)
	for i := range raw {
		raw[i] = 0x5A
	}

	frames, err := FrameOpenAIPCM(raw, f)
	if err != nil {
		t.Fatalf("FrameOpenAIPCM: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	if len(frames[1]) != f.BytesPerFrame() {
		t.Fatalf("tail frame len = %d, want %d", len(frames[1]), f.BytesPerFrame())
	}
	for i := 0; i < 100; i++ {
		if frames[1][i] != 0x5A {
			t.Fatalf("tail byte %d = %#x, want 0x5A", i, frames[1][i])
		}
	}
	for i := 100; i < len(frames[1]); i++ {
		if frames[1][i] != 0 {
			t.Fatalf("tail padding byte %d = %#x, want 0", i, frames[1][i])
		}
	}
}

func TestPCM_RejectsEmptyOddAndInvalidFormat(t *testing.T) {
	validFmt := voiceproto.DefaultAudioFormat()
	badFmt := voiceproto.AudioFormat{Encoding: "opus", SampleRateHz: 24000, Channels: 1, FrameDurationMs: 20}

	if _, err := ToOpenAIPCM24k(nil, validFmt); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Errorf("empty input: got %v, want ErrInvalidProviderResponse", err)
	}
	if _, err := ToOpenAIPCM24k([]byte{1, 2, 3}, validFmt); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Errorf("odd input: got %v, want ErrInvalidProviderResponse", err)
	}
	if _, err := ToOpenAIPCM24k([]byte{1, 2}, badFmt); !errors.Is(err, voiceproto.ErrInvalidConfig) {
		t.Errorf("bad input format: got %v, want ErrInvalidConfig", err)
	}
	if _, err := FromOpenAIPCM24k(nil, validFmt); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Errorf("empty output: got %v, want ErrSpeechUnavailable", err)
	}
	if _, err := FromOpenAIPCM24k([]byte{1, 2, 3}, validFmt); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Errorf("odd output: got %v, want ErrInvalidProviderResponse", err)
	}
	if _, err := FromOpenAIPCM24k([]byte{1, 2}, badFmt); !errors.Is(err, voiceproto.ErrInvalidConfig) {
		t.Errorf("bad output format: got %v, want ErrInvalidConfig", err)
	}
}
