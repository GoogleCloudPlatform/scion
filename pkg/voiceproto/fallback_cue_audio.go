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

// speechUnavailableCueRateHz is the sample rate of the embedded cue asset.
const speechUnavailableCueRateHz = 24000

// speechUnavailableCuePCM is the soft, non-verbal "blown bottle" cue (about
// 1.36 s, with a full decay) as mono PCM16 little-endian at
// speechUnavailableCueRateHz. It is played when delayed speech cannot be
// produced. See assets/README.md for how it was generated.
//
//go:embed assets/bottle_decay_24k.pcm
var speechUnavailableCuePCM []byte

// speechUnavailableCueFrames returns the embedded cue cut into frames of the
// session's playback format. It returns nil when the format cannot carry it.
func speechUnavailableCueFrames(format AudioFormat) [][]byte {
	return pcmAssetFrames(speechUnavailableCuePCM, speechUnavailableCueRateHz, format)
}
