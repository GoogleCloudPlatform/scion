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

import "testing"

func TestVoiceDebugTranscriptExperimentDefaultsAndDualGate(t *testing.T) {
	reg := Default()
	exp, ok := reg.Lookup(VoiceDebugTranscript)
	if !ok {
		t.Fatalf("experiment %q not registered in Default()", VoiceDebugTranscript)
	}
	if exp.Default {
		t.Fatalf("experiment %q Default = true, want false (default-off)", VoiceDebugTranscript)
	}
	if !exp.HasLayer(LayerServer) {
		t.Fatalf("experiment %q missing LayerServer", VoiceDebugTranscript)
	}

	cases := []struct {
		name      string
		overrides map[string]bool
		malformed bool
		want      bool
	}{
		{
			name: "default_both_off",
			want: false,
		},
		{
			name:      "only_voice_mode_on",
			overrides: map[string]bool{VoiceMode: true},
			want:      false,
		},
		{
			name:      "only_debug_transcript_on_without_voice_mode",
			overrides: map[string]bool{VoiceDebugTranscript: true},
			want:      false,
		},
		{
			name:      "voice_mode_explicitly_off_debug_transcript_on",
			overrides: map[string]bool{VoiceMode: false, VoiceDebugTranscript: true},
			want:      false,
		},
		{
			name:      "both_on",
			overrides: map[string]bool{VoiceMode: true, VoiceDebugTranscript: true},
			want:      true,
		},
		{
			name:      "both_on_but_malformed_fails_closed",
			overrides: map[string]bool{VoiceMode: true, VoiceDebugTranscript: true},
			malformed: true,
			want:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reg.VoiceDebugTranscriptEnabled(tc.overrides, tc.malformed); got != tc.want {
				t.Fatalf("VoiceDebugTranscriptEnabled(%v, %v) = %v, want %v", tc.overrides, tc.malformed, got, tc.want)
			}
		})
	}

	var nilReg *Registry
	if nilReg.VoiceDebugTranscriptEnabled(map[string]bool{VoiceMode: true, VoiceDebugTranscript: true}, false) {
		t.Fatal("nil Registry must fail closed")
	}
}
