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

package voice

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestProactiveCatchupRecapGate_SuppressesBeforeRenderClaimCaptionFramesAndNoDowngrade(t *testing.T) {
	ctx := context.Background()

	t.Run("nil_session_fails_closed", func(t *testing.T) {
		var rendered, claimed, captioned, framed, downgraded int
		dec, err := RunProactiveCatchupRecapIfNegotiated(nil, func() error {
			rendered++
			claimed++
			captioned++
			framed++
			return nil
		})
		require.NoError(t, err)
		require.False(t, dec.Allowed)
		require.True(t, dec.Suppressed)
		require.True(t, dec.SuppressDowngrade)
		if !dec.SuppressDowngrade && !dec.Allowed {
			downgraded++
		}
		require.Zero(t, rendered)
		require.Zero(t, claimed)
		require.Zero(t, captioned)
		require.Zero(t, framed)
		require.Zero(t, downgraded)
	})

	cases := []struct {
		name             string
		extSubprotocol   bool
		proactiveAllowed bool
		helloCaps        []string
		disconnectAfter  bool
		reconnectCaps    []string // if non-nil, perform reconnect hello with these caps
		wantAllowed      bool
	}{
		{
			name:             "old_client_without_token",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{voiceproto.CapabilityProactive},
			wantAllowed:      false,
		},
		{
			name:             "token_without_v1ext",
			extSubprotocol:   false,
			proactiveAllowed: true,
			helloCaps:        []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
			wantAllowed:      false,
		},
		{
			name:             "token_without_proactive",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{"proactive_catchup_recap_v1"},
			wantAllowed:      false,
		},
		{
			name:             "disconnected_after_grant",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
			disconnectAfter:  true,
			wantAllowed:      false,
		},
		{
			name:             "grant_lost_on_reconnect",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
			disconnectAfter:  true,
			reconnectCaps:    []string{voiceproto.CapabilityProactive},
			wantAllowed:      false,
		},
		{
			name:             "new_client_all_prerequisites",
			extSubprotocol:   true,
			proactiveAllowed: true,
			helloCaps:        []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
			wantAllowed:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := voiceproto.NewSession(voiceproto.NewSimProvider(), voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
				SessionID: "vs_gate_" + tc.name,
			})
			sess.SetExtSubprotocol(tc.extSubprotocol)
			sess.SetProactiveAllowed(tc.proactiveAllowed)
			ready, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Audio:        voiceproto.DefaultAudioFormat(),
				Capabilities: tc.helloCaps,
				Visible:      true,
				AudioReady:   true,
			})
			require.NoError(t, err)
			// Drain session.ready so we can assert zero post-gate outbound frames on suppression.
			_, _ = sess.DrainOutbound()

			if tc.disconnectAfter {
				sess.Disconnect()
			}
			if tc.reconnectCaps != nil {
				_, err = sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
					V:            voiceproto.ProtocolVersion,
					Type:         voiceproto.TypeSessionHello,
					SessionID:    ready.SessionID,
					ClientKind:   voiceproto.ClientKindWeb,
					Audio:        voiceproto.DefaultAudioFormat(),
					Capabilities: tc.reconnectCaps,
					Visible:      true,
					AudioReady:   true,
				})
				require.NoError(t, err)
				_, _ = sess.DrainOutbound()
			}

			var rendered, claimed, captioned, framed int
			var digestDowngrade, singleReadDowngrade int

			dec, runErr := RunProactiveCatchupRecapIfNegotiated(sess, func() error {
				rendered++
				claimed++
				captioned++
				framed++
				return nil
			})
			require.NoError(t, runErr)

			if tc.wantAllowed {
				require.True(t, dec.Allowed)
				require.False(t, dec.Suppressed)
				require.False(t, dec.SuppressDowngrade)
				require.Equal(t, 1, rendered)
				require.Equal(t, 1, claimed)
				require.Equal(t, 1, captioned)
				require.Equal(t, 1, framed)
				return
			}

			// Fail-closed suppression: zero render, claim, caption, or frames,
			// and SuppressDowngrade=true blocks any downgrade to digest or single read.
			require.False(t, dec.Allowed)
			require.True(t, dec.Suppressed)
			require.True(t, dec.SuppressDowngrade)
			if !dec.SuppressDowngrade {
				digestDowngrade++
				singleReadDowngrade++
			}
			require.Zero(t, rendered, "suppressed batch must not render")
			require.Zero(t, claimed, "suppressed batch must not claim")
			require.Zero(t, captioned, "suppressed batch must not emit captions")
			require.Zero(t, framed, "suppressed batch must not emit frames")
			require.Zero(t, digestDowngrade, "suppressed batch must not downgrade to digest")
			require.Zero(t, singleReadDowngrade, "suppressed batch must not downgrade to individual read")
			msgs, frames := sess.DrainOutbound()
			require.Empty(t, msgs, "suppressed batch must emit zero outbound control messages")
			require.Empty(t, frames, "suppressed batch must emit zero outbound audio frames")
		})
	}
}

func TestProactiveCatchupRecapGate_PropagatesCallbackErrorWhenAllowed(t *testing.T) {
	sess := voiceproto.NewSession(voiceproto.NewSimProvider(), voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
		SessionID: "vs_gate_err",
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)
	_, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
		Visible:      true,
		AudioReady:   true,
	})
	require.NoError(t, err)

	sentinel := errors.New("recap render failed")
	dec, runErr := RunProactiveCatchupRecapIfNegotiated(sess, func() error {
		return sentinel
	})
	require.True(t, dec.Allowed)
	require.False(t, dec.Suppressed)
	require.False(t, dec.SuppressDowngrade)
	require.ErrorIs(t, runErr, sentinel)
}
