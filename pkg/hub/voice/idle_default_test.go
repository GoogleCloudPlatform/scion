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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestConfigWithDefaults_IdleTimeout5mDefaultOverrideAndClamp(t *testing.T) {
	require.Equal(t, 5*time.Minute, DefaultConfig().IdleTimeout)
	require.Equal(t, 5*time.Minute, Config{}.withDefaults().IdleTimeout)
	require.Equal(t, 2*time.Minute, Config{IdleTimeout: 2 * time.Minute}.withDefaults().IdleTimeout)
	require.Equal(t, 60*time.Second, Config{IdleTimeout: 60 * time.Second}.withDefaults().IdleTimeout)
	require.Equal(t, 10*time.Minute, Config{IdleTimeout: time.Hour}.withDefaults().IdleTimeout)
}

// Real client condition: connected, foreground, audio-ready, mic off, empty
// outbox, so the client sends no activity.update heartbeat at all. Only pongs
// arrive (every 30s). Eligible arrivals at 16s and 65s must still be spoken,
// while 5m of true inactivity still expires the connection.
func TestProactiveScheduler_MicOffNoHeartbeatArrivalsWithFiveMinuteIdle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrival time.Duration
	}{{"16s", 16 * time.Second}, {"65s", 65 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, "gemini", false, "")
			h.sched.livenessWindow = time.Minute // production: Config.PongWait
			h.rec.Session.NoteTransportAlive()

			for elapsed := time.Duration(0); elapsed < tc.arrival; {
				step := 30 * time.Second
				if tc.arrival-elapsed < step {
					step = tc.arrival - elapsed
				}
				h.advance(step)
				elapsed += step
				if elapsed%(30*time.Second) == 0 {
					h.rec.Session.NoteTransportAlive() // pong
				}
				require.False(t, h.rec.Session.CheckIdleTimeout())
			}
			h.seedUpdate("Arrival with mic off", h.clock())
			h.advance(2 * time.Second)
			require.True(t, h.sched.EvaluateAndSpeak(ctx))
			items := h.rec.Session.DrainOutboundOrdered()
			starts, _, _, _ := countOutboundKinds(items)
			require.Equal(t, 1, starts)
			for _, it := range items {
				_, isInput := it.Message.(voiceproto.InputStartMessage)
				require.False(t, isInput, "no automatic mic activation")
			}
		})
	}
}

func TestPongsDoNotExtendIdleExpiry(t *testing.T) {
	h := newParityHarness(t, "gemini", false, "")
	for i := 0; i < 9; i++ {
		h.advance(30 * time.Second)
		h.rec.Session.NoteTransportAlive()
		require.False(t, h.rec.Session.CheckIdleTimeout())
	}
	h.advance(30 * time.Second) // 5m of true inactivity
	h.rec.Session.NoteTransportAlive()
	require.True(t, h.rec.Session.CheckIdleTimeout())
}

func TestProactiveScheduler_StalePongAndActivityRefuseAnnouncement(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	h.sched.livenessWindow = time.Minute
	h.rec.Session.NoteTransportAlive()
	h.advance(61 * time.Second) // no pong, no activity
	h.seedUpdate("Arrives after a stale lease", h.clock())
	require.False(t, h.rec.Session.CheckIdleTimeout(), "still inside the 5m connection window")
	require.False(t, h.sched.EvaluateAndSpeak(ctx), "stale liveness must not announce")

	h2 := newParityHarness(t, "gemini", false, "")
	h2.advance(16 * time.Second)
	h2.seedUpdate("No liveness path configured", h2.clock())
	require.False(t, h2.sched.EvaluateAndSpeak(ctx), "stale activity alone still refuses")
}
