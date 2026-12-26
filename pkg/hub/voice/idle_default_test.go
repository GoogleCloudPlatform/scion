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

// The 5m connection idle window must not loosen proactive freshness: client
// activity older than the lease TTL still refuses announcements.
func TestProactiveScheduler_StaleActivityStillRefusesWithinIdleWindow(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")
	h.advance(DefaultPlaybackLeaseTTL + time.Second)
	h.seedUpdate("Arrives after a stale lease", h.clock())
	require.False(t, h.rec.Session.CheckIdleTimeout(), "still inside the 5m connection window")
	require.False(t, h.sched.EvaluateAndSpeak(ctx), "stale activity must not announce")

	// A fresh client heartbeat restores eligibility.
	require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: h.rec.Session.Epoch(), Presence: voiceproto.PresenceActive,
	}))
	h.advance(2 * time.Second)
	require.True(t, h.sched.EvaluateAndSpeak(ctx))
}
