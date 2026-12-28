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
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSession_EmitProactiveAudioUnavailable_DisplayOnlyNoPlaybackID(t *testing.T) {
	ctx := context.Background()
	sess := NewSession(nil, nil, SessionConfig{
		SessionID: "vs_manual_audio_unavail",
		UserID:    "user-1",
	})

	// Disconnected session: no-op.
	sess.EmitProactiveAudioUnavailable(0)
	require.Empty(t, sess.DrainOutboundOrdered())

	// Connect session.
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)
	_, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityProactive},
		Visible:      true,
		AudioReady:   true,
	})
	require.NoError(t, err)
	_ = sess.DrainOutboundOrdered()

	notified := 0
	unreg := sess.SetOnOutboundReady(func() { notified++ })
	defer unreg()

	origEpoch := sess.Epoch()
	require.Greater(t, origEpoch, uint64(0))

	// Stale/wrong epoch is fenced: emits nothing and does not notify.
	sess.EmitProactiveAudioUnavailable(origEpoch + 1)
	require.Equal(t, 0, notified)
	require.Empty(t, sess.DrainOutboundOrdered())

	// Matching originating epoch emits display-only "Audio unavailable." once.
	sess.EmitProactiveAudioUnavailable(origEpoch)
	require.Equal(t, 1, notified)

	items := sess.DrainOutboundOrdered()
	var captions []CaptionUpdateMessage
	var audioFrames int
	var playStarts int
	for _, it := range items {
		if it.Frame != nil {
			audioFrames++
		}
		if c, ok := it.Message.(CaptionUpdateMessage); ok {
			captions = append(captions, c)
		}
		if _, ok := it.Message.(PlaybackStartMessage); ok {
			playStarts++
		}
	}
	require.Equal(t, 0, audioFrames, "display-only Audio unavailable must emit zero audio frames")
	require.Equal(t, 0, playStarts, "display-only Audio unavailable must emit zero playback.start frames")
	require.Len(t, captions, 1)
	require.Equal(t, AudioUnavailableText, captions[0].Text)
	require.True(t, captions[0].Final)
	require.Empty(t, captions[0].PlaybackID, "display-only status span must have no playback_id")
}
