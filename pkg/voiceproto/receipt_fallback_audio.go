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
	_ "embed"
)

// ReceiptFallbackSpokenText is the exact phrase spoken by the embedded
// fallback asset. It is also the caption shown while it plays, so the caption
// always matches the audio.
const ReceiptFallbackSpokenText = "Okay, I sent it"

// DeniedReceiptFallbackSpokenText is the exact phrase spoken and captioned
// when a denied receipt's non-canonical provider speech is suppressed.
const DeniedReceiptFallbackSpokenText = "I didn't send that."

// AmbiguousReceiptFallbackSpokenText is the exact phrase spoken and captioned
// when an ambiguous receipt's non-canonical provider speech is suppressed.
const AmbiguousReceiptFallbackSpokenText = "Which agent or project did you mean?"

// UnknownReceiptFallbackSpokenText is the exact phrase spoken and captioned
// when an unknown receipt's non-canonical provider speech is suppressed.
const UnknownReceiptFallbackSpokenText = "Delivery status is unconfirmed."

//go:embed assets/cant_verify_spoken_sends_24k.pcm
var unverifiedSpokenSendPCM []byte

//go:embed assets/couldnt_read_back_24k.pcm
var readbackUnavailablePCM []byte

// receiptFallbackAssetRateHz is the sample rate of the embedded assets.
const receiptFallbackAssetRateHz = 24000

// receiptFallbackPCM is mono PCM16 little-endian speech of
// ReceiptFallbackSpokenText at receiptFallbackAssetRateHz. See
// assets/README.md for how it was generated.
//
//go:embed assets/okay_i_sent_it_24k.pcm
var receiptFallbackPCM []byte

//go:embed assets/i_didnt_send_that_24k.pcm
var deniedReceiptFallbackPCM []byte

//go:embed assets/which_agent_or_project_did_you_mean_24k.pcm
var ambiguousReceiptFallbackPCM []byte

//go:embed assets/delivery_status_is_unconfirmed_24k.pcm
var unknownReceiptFallbackPCM []byte

// receiptFallbackFrames returns the embedded fallback speech cut into frames
// of the session's playback format, resampling (linear) when the negotiated
// rate differs from the asset's. The final frame is zero-padded. It returns
// nil when the format cannot carry the asset.
func receiptFallbackFrames(format AudioFormat) [][]byte {
	return pcmAssetFrames(receiptFallbackPCM, receiptFallbackAssetRateHz, format)
}

// nonAcceptedReceiptFallback returns the canonical spoken/caption line and
// framed PCM16 audio for a non-accepted receipt whose provider speech was
// suppressed by the receipt invariant.
func nonAcceptedReceiptFallback(outcome ToolOutcome, format AudioFormat) (string, [][]byte, bool) {
	switch outcome {
	case ToolOutcomeDenied:
		return DeniedReceiptFallbackSpokenText, pcmAssetFrames(deniedReceiptFallbackPCM, receiptFallbackAssetRateHz, format), true
	case ToolOutcomeAmbiguous:
		return AmbiguousReceiptFallbackSpokenText, pcmAssetFrames(ambiguousReceiptFallbackPCM, receiptFallbackAssetRateHz, format), true
	case ToolOutcomeUnknown:
		return UnknownReceiptFallbackSpokenText, pcmAssetFrames(unknownReceiptFallbackPCM, receiptFallbackAssetRateHz, format), true
	default:
		return "", nil, false
	}
}

// pcmAssetFrames cuts embedded mono PCM16 little-endian audio recorded at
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
