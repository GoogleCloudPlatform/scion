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
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// Exact recall synthesis is served only from the audio cached for the read
// answer, with the provider's output transcript, once. A cache miss, a
// missing-audio marker (even with a CanonicalSynthesizer configured) and a
// replay are unavailable without canonical or isolated synthesis. The
// endpoint is unreachable, so any isolated synthesis attempt would surface as
// a dial error rather than ErrSpeechUnavailable.
func TestExactRecallSynthesisIsCacheOnly(t *testing.T) {
	var canonicalCalls atomic.Int32
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws://127.0.0.1:1/unused",
		CredentialLookup: StaticCredentialLookup("test-openai-key"),
		CanonicalSynthesizer: func(_ context.Context, _ string, format voiceproto.AudioFormat) ([][]byte, error) {
			canonicalCalls.Add(1)
			return [][]byte{makeDeterministicPCM(0xE8AC0001, format, 1)}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()
	ctx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurpose("exact_recall"))
	format := voiceproto.DefaultAudioFormat()
	const approved = "The build-red agent said Deploy finished at 3pm."

	t.Run("cache_hit_returns_provider_transcript_once", func(t *testing.T) {
		adapter.putCachedAudioWithTranscript("call_hit", makeDeterministicPCM(0xE8AC0002, format, 2), "provider transcript")
		frames, tr, err := adapter.SynthesizeSpeechWithTranscript(ctx, "call_hit", approved, format, 2)
		if err != nil || len(frames) == 0 || tr != "provider transcript" {
			t.Fatalf("take = (%d frames, %q, %v), want cached frames and provider transcript", len(frames), tr, err)
		}
		frames, tr, err = adapter.SynthesizeSpeechWithTranscript(ctx, "call_hit", approved, format, 2)
		if !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 || tr != "" {
			t.Fatalf("replay = (%d frames, %q, %v), want ErrSpeechUnavailable", len(frames), tr, err)
		}
	})
	t.Run("untagged_miss", func(t *testing.T) {
		frames, tr, err := adapter.SynthesizeSpeechWithTranscript(ctx, "call_unknown", approved, format, 2)
		if !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 || tr != "" {
			t.Fatalf("synthesize(miss) = (%d frames, %q, %v), want ErrSpeechUnavailable", len(frames), tr, err)
		}
	})
	t.Run("missing_audio_marker_skips_canonical", func(t *testing.T) {
		adapter.markMissingAudio("call_missing", voiceproto.ErrReceiptAudioMissing)
		frames, _, err := adapter.SynthesizeSpeechWithTranscript(ctx, "call_missing", approved, format, 2)
		if !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 {
			t.Fatalf("synthesize(missing) = (%d frames, %v), want ErrSpeechUnavailable", len(frames), err)
		}
	})
	if got := canonicalCalls.Load(); got != 0 {
		t.Fatalf("CanonicalSynthesizer calls = %d, want 0", got)
	}
}
