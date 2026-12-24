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

package experiments

// VoiceDebugTranscriptEnabled reports whether both hub.voice_mode and
// hub.voice_debug_transcript are enabled in r under the given overrides.
// Either flag being off, a nil registry, or a malformed overrides document
// fails closed.
func (r *Registry) VoiceDebugTranscriptEnabled(overrides map[string]bool, malformed bool) bool {
	if r == nil {
		return false
	}
	return VoiceDebugTranscriptGateEnabled(
		r.Resolve(VoiceMode, overrides, malformed),
		r.Resolve(VoiceDebugTranscript, overrides, malformed),
	)
}

// VoiceDebugTranscriptGateEnabled reports whether the dual default-off
// Voice Debug Transcript gate is open (requires both hub.voice_mode and
// hub.voice_debug_transcript to be enabled).
func VoiceDebugTranscriptGateEnabled(voiceModeEnabled, voiceDebugTranscriptEnabled bool) bool {
	return voiceModeEnabled && voiceDebugTranscriptEnabled
}
