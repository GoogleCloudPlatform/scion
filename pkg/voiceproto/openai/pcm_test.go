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
	"fmt"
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
	if _, err := FrameOpenAIPCM(nil, validFmt); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Errorf("empty frame output: got %v, want ErrSpeechUnavailable", err)
	}
}

func pcm16FromInt16(samples []int16) []byte {
	buf := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(s))
	}
	return buf
}

func int16FromPCM16(raw []byte) []int16 {
	out := make([]int16, len(raw)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
	}
	return out
}

func TestPCMResampling_SignedExtremaClampingNoWraparound(t *testing.T) {
	type convCase struct {
		name    string
		rateHz  int
		to24k   bool
		samples int
	}
	cases := []convCase{
		{name: "16k_to_24k", rateHz: 16000, to24k: true, samples: 320},
		{name: "24k_to_24k", rateHz: 24000, to24k: true, samples: 480},
		{name: "48k_to_24k", rateHz: 48000, to24k: true, samples: 960},
		{name: "24k_to_16k", rateHz: 16000, to24k: false, samples: 480},
		{name: "24k_to_24k_out", rateHz: 24000, to24k: false, samples: 480},
		{name: "24k_to_48k", rateHz: 48000, to24k: false, samples: 480},
	}

	convert := func(t *testing.T, tc convCase, in []int16) []int16 {
		t.Helper()
		f := voiceproto.AudioFormat{
			Encoding:        voiceproto.AudioEncodingPCM16,
			SampleRateHz:    tc.rateHz,
			Channels:        1,
			FrameDurationMs: 20,
		}
		var (
			out []byte
			err error
		)
		if tc.to24k {
			out, err = ToOpenAIPCM24k(pcm16FromInt16(in), f)
		} else {
			out, err = FromOpenAIPCM24k(pcm16FromInt16(in), f)
		}
		if err != nil {
			t.Fatalf("convert(%s): %v", tc.name, err)
		}
		return int16FromPCM16(out)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Constant +32767 must remain +32767 with zero negative wraparound.
			pos := make([]int16, tc.samples)
			for i := range pos {
				pos[i] = math.MaxInt16
			}
			gotPos := convert(t, tc, pos)
			for i, s := range gotPos {
				if s != math.MaxInt16 {
					t.Fatalf("const +32767 sample[%d] = %d, want %d (wraparound/drift)", i, s, math.MaxInt16)
				}
			}

			// Constant -32768 must remain -32768 with zero positive wraparound.
			neg := make([]int16, tc.samples)
			for i := range neg {
				neg[i] = math.MinInt16
			}
			gotNeg := convert(t, tc, neg)
			for i, s := range gotNeg {
				if s != math.MinInt16 {
					t.Fatalf("const -32768 sample[%d] = %d, want %d (wraparound/drift)", i, s, math.MinInt16)
				}
			}

			// Full-scale ramp -32768 -> +32767 must stay monotonic and preserve extrema without wraparound.
			ramp := make([]int16, tc.samples)
			for i := range ramp {
				frac := float64(i) / float64(tc.samples-1)
				v := math.Round(float64(math.MinInt16) + frac*float64(math.MaxInt16-math.MinInt16))
				ramp[i] = int16(v)
			}
			gotRamp := convert(t, tc, ramp)
			if gotRamp[0] != math.MinInt16 {
				t.Fatalf("ramp leading edge = %d, want %d", gotRamp[0], math.MinInt16)
			}
			if gotRamp[len(gotRamp)-1] < math.MaxInt16-256 {
				t.Fatalf("ramp trailing edge = %d, want near %d", gotRamp[len(gotRamp)-1], math.MaxInt16)
			}
			for i := 1; i < len(gotRamp); i++ {
				if gotRamp[i] < gotRamp[i-1] {
					t.Fatalf("ramp non-monotonic at %d: %d < %d (wraparound)", i, gotRamp[i], gotRamp[i-1])
				}
			}
		})
	}
}

func TestPCMResampling_WindowedCuePeakAndEdges(t *testing.T) {
	for _, rate := range []int{16000, 24000, 48000} {
		t.Run(fmt.Sprintf("rate_%d", rate), func(t *testing.T) {
			f := voiceproto.AudioFormat{
				Encoding:        voiceproto.AudioEncodingPCM16,
				SampleRateHz:    rate,
				Channels:        1,
				FrameDurationMs: 20,
			}
			cue := voiceproto.GenerateWaitingCuePCM(f)
			to24k, err := ToOpenAIPCM24k(cue, f)
			if err != nil {
				t.Fatalf("ToOpenAIPCM24k(%d): %v", rate, err)
			}
			back, err := FromOpenAIPCM24k(to24k, f)
			if err != nil {
				t.Fatalf("FromOpenAIPCM24k(%d): %v", rate, err)
			}
			if len(back) != f.BytesPerFrame() {
				t.Fatalf("round-trip bytes = %d, want %d", len(back), f.BytesPerFrame())
			}

			samples := int16FromPCM16(back)
			if samples[0] != 0 {
				t.Fatalf("leading edge = %d, want 0", samples[0])
			}
			// Trailing edge stays 0 (or within fade tail for 48k -> 24k -> 48k down/up step).
			if math.Abs(float64(samples[len(samples)-1])) > 100 {
				t.Fatalf("trailing edge = %d, want near 0", samples[len(samples)-1])
			}
			var peak int
			var nonzeroInterior int
			fadeLen := len(samples) / 6
			for i, s := range samples {
				a := int(math.Abs(float64(s)))
				if a > peak {
					peak = a
				}
				if i >= fadeLen && i < len(samples)-fadeLen && s != 0 {
					nonzeroInterior++
				}
			}
			if peak == 0 || peak > 4000 {
				t.Fatalf("resampled peak = %d, want in (0, 4000]", peak)
			}
			if nonzeroInterior == 0 {
				t.Fatal("resampled interior has zero nonzero samples")
			}
		})
	}
}

func TestFrameOpenAIPCM_SupportedRatesPartialTailZeroPadded(t *testing.T) {
	for _, rate := range []int{16000, 24000, 48000} {
		t.Run(fmt.Sprintf("rate_%d", rate), func(t *testing.T) {
			f := voiceproto.AudioFormat{
				Encoding:        voiceproto.AudioEncodingPCM16,
				SampleRateHz:    rate,
				Channels:        1,
				FrameDurationMs: 20,
			}
			// 24kHz source = 1 full 20ms frame (480 samples) + 60 samples (2.5ms) partial tail.
			srcSamples := make([]int16, 480+60)
			for i := range srcSamples {
				srcSamples[i] = 16384
			}
			frames, err := FrameOpenAIPCM(pcm16FromInt16(srcSamples), f)
			if err != nil {
				t.Fatalf("FrameOpenAIPCM(%d): %v", rate, err)
			}
			if len(frames) != 2 {
				t.Fatalf("frames = %d, want 2", len(frames))
			}
			for idx, fr := range frames {
				if len(fr) != f.BytesPerFrame() {
					t.Fatalf("frame %d len = %d, want %d", idx, len(fr), f.BytesPerFrame())
				}
			}
			tail := int16FromPCM16(frames[1])
			wantTailSamples := (60 * rate) / 24000
			for i := 0; i < wantTailSamples; i++ {
				if tail[i] != 16384 {
					t.Fatalf("tail sample[%d] = %d, want 16384", i, tail[i])
				}
			}
			for i := wantTailSamples; i < len(tail); i++ {
				if tail[i] != 0 {
					t.Fatalf("tail padding sample[%d] = %d, want 0", i, tail[i])
				}
			}
		})
	}
}
