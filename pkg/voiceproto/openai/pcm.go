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
	"encoding/binary"
	"fmt"
	"math"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const openaiSampleRateHz = 24000

// ToOpenAIPCM24k converts mono PCM16 audio in format to OpenAI Realtime's
// native 24 kHz mono PCM16 format.
//   - 24000 Hz: zero-copy pass-through (preserves exact bytes, including tags).
//   - 16000 Hz / 48000 Hz: deterministic PCM16 resampling to 24000 Hz.
//   - Empty, odd-byte, or invalid-format inputs fail closed.
func ToOpenAIPCM24k(pcm []byte, format voiceproto.AudioFormat) ([]byte, error) {
	if len(pcm) == 0 {
		return nil, fmt.Errorf("%w: empty input PCM16 audio", voiceproto.ErrInvalidProviderResponse)
	}
	if len(pcm)%2 != 0 {
		return nil, fmt.Errorf("%w: odd byte count %d for PCM16 input", voiceproto.ErrInvalidProviderResponse, len(pcm))
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid input audio format: %v", voiceproto.ErrInvalidConfig, err)
	}
	if format.SampleRateHz == openaiSampleRateHz {
		return pcm, nil
	}
	return resamplePCM16(pcm, format.SampleRateHz, openaiSampleRateHz)
}

// FromOpenAIPCM24k converts OpenAI Realtime's 24 kHz mono PCM16 output into
// the requested AudioFormat's sample rate.
//   - 24000 Hz: zero-copy pass-through.
//   - 16000 Hz / 48000 Hz: deterministic PCM16 resampling from 24000 Hz.
func FromOpenAIPCM24k(pcm24k []byte, format voiceproto.AudioFormat) ([]byte, error) {
	if len(pcm24k) == 0 {
		return nil, voiceproto.ErrSpeechUnavailable
	}
	if len(pcm24k)%2 != 0 {
		return nil, fmt.Errorf("%w: odd byte count %d for PCM16 output", voiceproto.ErrInvalidProviderResponse, len(pcm24k))
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid output audio format: %v", voiceproto.ErrInvalidConfig, err)
	}
	if format.SampleRateHz == openaiSampleRateHz {
		return pcm24k, nil
	}
	return resamplePCM16(pcm24k, openaiSampleRateHz, format.SampleRateHz)
}

// FrameOpenAIPCM converts 24 kHz OpenAI PCM16 output to format.SampleRateHz and
// slices it into exact format.BytesPerFrame() frames, zero-padding any final
// partial tail frame.
func FrameOpenAIPCM(pcm24k []byte, format voiceproto.AudioFormat) ([][]byte, error) {
	converted, err := FromOpenAIPCM24k(pcm24k, format)
	if err != nil {
		return nil, err
	}
	return voiceproto.FramePCM16(converted, format)
}

// resamplePCM16 performs deterministic linear-interpolation resampling of
// little-endian mono PCM16 between srcRate and dstRate.
func resamplePCM16(src []byte, srcRate, dstRate int) ([]byte, error) {
	if srcRate <= 0 || dstRate <= 0 {
		return nil, fmt.Errorf("%w: unsupported sample rate conversion %d -> %d", voiceproto.ErrInvalidConfig, srcRate, dstRate)
	}
	srcSamples := len(src) / 2
	if srcSamples == 0 {
		return nil, voiceproto.ErrSpeechUnavailable
	}
	// Exact integer output length: ceil(srcSamples * dstRate / srcRate) for
	// non-exact ratios, exact when divisible (e.g., 20ms frames at 16k/24k/48k).
	dstSamples := int((int64(srcSamples)*int64(dstRate) + int64(srcRate) - 1) / int64(srcRate))
	if dstSamples < 1 {
		dstSamples = 1
	}

	readSample := func(idx int) float64 {
		if idx < 0 {
			idx = 0
		}
		if idx >= srcSamples {
			idx = srcSamples - 1
		}
		return float64(int16(binary.LittleEndian.Uint16(src[idx*2:])))
	}

	out := make([]byte, dstSamples*2)
	ratio := float64(srcRate) / float64(dstRate)
	for i := range dstSamples {
		pos := float64(i) * ratio
		i0 := int(pos)
		frac := pos - float64(i0)
		s0 := readSample(i0)
		s1 := readSample(i0 + 1)
		val := math.Round(s0 + (s1-s0)*frac)
		if val > math.MaxInt16 {
			val = math.MaxInt16
		} else if val < math.MinInt16 {
			val = math.MinInt16
		}
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(val)))
	}
	return out, nil
}
