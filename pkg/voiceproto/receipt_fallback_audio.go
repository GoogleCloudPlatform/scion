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

// DeniedReceiptFallbackSpokenText is the exact canonical caption shown when a
// denied receipt's non-canonical provider speech is suppressed or cannot be
// synthesized. It is never synthesized from a bundled asset.
const DeniedReceiptFallbackSpokenText = "I didn't send that."

// AmbiguousReceiptFallbackSpokenText is the canonical caption for an ambiguous
// receipt whose provider speech is suppressed or cannot be synthesized.
const AmbiguousReceiptFallbackSpokenText = "Which agent or project did you mean?"

// UnknownReceiptFallbackSpokenText is the canonical caption for an unknown
// receipt whose provider speech is suppressed or cannot be synthesized.
const UnknownReceiptFallbackSpokenText = "Delivery status is unconfirmed."

// nonAcceptedReceiptFallback returns the canonical caption for a non-accepted
// receipt whose provider speech was suppressed by the receipt invariant or
// could not be synthesized. It is display-only: no speech is bundled.
func nonAcceptedReceiptFallback(outcome ToolOutcome) (string, bool) {
	switch outcome {
	case ToolOutcomeDenied:
		return DeniedReceiptFallbackSpokenText, true
	case ToolOutcomeAmbiguous:
		return AmbiguousReceiptFallbackSpokenText, true
	case ToolOutcomeUnknown:
		return UnknownReceiptFallbackSpokenText, true
	default:
		return "", false
	}
}

// pcmAssetFrames cuts embedded nonverbal-cue mono PCM16 little-endian audio recorded at
// assetRateHz into frames of the session's playback format, resampling
// (linear) when the rates differ. The final frame is zero-padded. It returns
// nil when the format cannot carry the asset.
func pcmAssetFrames(pcm []byte, assetRateHz int, format AudioFormat) [][]byte {
	if format.Encoding != AudioEncodingPCM16 || format.Channels != 1 || format.SampleRateHz <= 0 {
		return nil
	}
	perFrame := format.SamplesPerFrame()
	if perFrame <= 0 {
		return nil
	}
	src := make([]int16, len(pcm)/2)
	for i := range src {
		src[i] = int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8)
	}
	samples := src
	if format.SampleRateHz != assetRateHz {
		n := len(src) * format.SampleRateHz / assetRateHz
		samples = make([]int16, n)
		for i := range samples {
			pos := float64(i) * float64(assetRateHz) / float64(format.SampleRateHz)
			j := int(pos)
			frac := pos - float64(j)
			a := float64(src[j])
			b := a
			if j+1 < len(src) {
				b = float64(src[j+1])
			}
			samples[i] = int16(a + (b-a)*frac)
		}
	}
	var frames [][]byte
	for off := 0; off < len(samples); off += perFrame {
		buf := make([]byte, perFrame*2)
		end := min(off+perFrame, len(samples))
		for i, v := range samples[off:end] {
			buf[2*i] = byte(uint16(v))
			buf[2*i+1] = byte(uint16(v) >> 8)
		}
		frames = append(frames, buf)
	}
	return frames
}
