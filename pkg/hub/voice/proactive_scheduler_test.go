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

//go:build !no_sqlite

package voice

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
)

type paritySynthMock struct {
	mu            sync.Mutex
	prompts       []string
	toolsDeclared []int
	calls         int
	failSynth     bool
	badTranscript string
	provider      voiceproto.Provider
	closeFn       func()
}

func (m *paritySynthMock) snapshot() (calls int, prompts []string, tools []int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := make([]string, len(m.prompts))
	copy(p, m.prompts)
	tl := make([]int, len(m.toolsDeclared))
	copy(tl, m.toolsDeclared)
	return m.calls, p, tl
}

func newGeminiParityMock(t *testing.T, failSynth bool, badTranscript string) *paritySynthMock {
	t.Helper()
	m := &paritySynthMock{failSynth: failSynth, badTranscript: badTranscript}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup map[string]any
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		toolCount := 0
		if sMap, ok := setup["setup"].(map[string]any); ok {
			if tools, ok := sMap["tools"].([]any); ok {
				toolCount = len(tools)
			}
		}
		m.mu.Lock()
		m.toolsDeclared = append(m.toolsDeclared, toolCount)
		m.calls++
		fail := m.failSynth
		badTr := m.badTranscript
		m.mu.Unlock()

		if fail {
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "synth_error"))
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		var turn struct {
			ClientContent struct {
				Turns []struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"turns"`
			} `json:"clientContent"`
		}
		if err := conn.ReadJSON(&turn); err != nil || len(turn.ClientContent.Turns) == 0 || len(turn.ClientContent.Turns[0].Parts) == 0 {
			return
		}
		text := turn.ClientContent.Turns[0].Parts[0].Text
		m.mu.Lock()
		m.prompts = append(m.prompts, text)
		m.mu.Unlock()

		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		tr := text
		if badTr != "" {
			tr = badTr
		}
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []map[string]any{
						{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
					},
				},
				"outputTranscription": map[string]any{"text": tr},
			},
		})
		_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
		_, _, _ = conn.ReadMessage()
	}))
	adapter, err := gemini.NewAdapter(gemini.Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: gemini.StaticCredentialLookup("test-gemini-key"),
		TurnTimeout:      5 * time.Second,
	})
	require.NoError(t, err)
	m.provider = adapter
	m.closeFn = func() {
		_ = adapter.Close()
		srv.Close()
	}
	t.Cleanup(m.closeFn)
	return m
}

func newOpenAIParityMock(t *testing.T, failSynth bool, badTranscript string) *paritySynthMock {
	t.Helper()
	m := &paritySynthMock{failSynth: failSynth, badTranscript: badTranscript}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		_ = conn.WriteJSON(map[string]any{
			"type": "session.created",
			"session": map[string]any{
				"id": "sess_oai_parity",
			},
		})

		var upd map[string]any
		if err := conn.ReadJSON(&upd); err != nil {
			return
		}
		toolCount := 0
		if sMap, ok := upd["session"].(map[string]any); ok {
			if tools, ok := sMap["tools"].([]any); ok {
				toolCount = len(tools)
			}
		}
		m.mu.Lock()
		m.toolsDeclared = append(m.toolsDeclared, toolCount)
		m.calls++
		fail := m.failSynth
		badTr := m.badTranscript
		m.mu.Unlock()

		if fail {
			_ = conn.WriteJSON(map[string]any{
				"type":  "error",
				"error": map[string]any{"message": "synth_error"},
			})
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type":    "session.updated",
			"session": map[string]any{"id": "sess_oai_parity"},
		})

		var item struct {
			Type string `json:"type"`
			Item struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
		}
		if err := conn.ReadJSON(&item); err != nil || len(item.Item.Content) == 0 {
			return
		}
		text := item.Item.Content[0].Text
		m.mu.Lock()
		m.prompts = append(m.prompts, text)
		m.mu.Unlock()

		var respCreate map[string]any
		if err := conn.ReadJSON(&respCreate); err != nil {
			return
		}

		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		tr := text
		if badTr != "" {
			tr = badTr
		}
		_ = conn.WriteJSON(map[string]any{
			"type":  "response.output_audio.delta",
			"delta": base64.StdEncoding.EncodeToString(pcm),
		})
		_ = conn.WriteJSON(map[string]any{
			"type":       "response.output_audio_transcript.done",
			"transcript": tr,
		})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.done",
			"response": map[string]any{
				"status": "completed",
			},
		})
		_, _, _ = conn.ReadMessage()
	}))
	adapter, err := openai.NewAdapter(openai.Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: openai.StaticCredentialLookup("test-openai-key"),
		TurnTimeout:      5 * time.Second,
	})
	require.NoError(t, err)
	m.provider = adapter
	m.closeFn = func() {
		_ = adapter.Close()
		srv.Close()
	}
	t.Cleanup(m.closeFn)
	return m
}

type parityHarness struct {
	t              *testing.T
	providerName   string
	mock           *paritySynthMock
	client         *ent.Client
	ps             *entadapter.VoiceProactiveStore
	cs             *entadapter.VoiceContinuityStore
	ownerID        string
	projectID      string
	agentID        string
	installationID string
	deviceID       string
	now            time.Time
	mu             sync.Mutex
	expEnabled     bool
	accessResult   SourceAccessResult
	onVerifyAccess func(callNum int, u *store.VoiceProactiveUpdate)
	verifyCalls    int
	leaseCtrl      *playbackLeaseController
	rec            *SessionRecord
	sched          *ProactiveScheduler
}

func (h *parityHarness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *parityHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func newParityHarness(t *testing.T, providerName string, failSynth bool, badTranscript string) *parityHarness {
	t.Helper()
	return newParityHarnessCaps(t, providerName, failSynth, badTranscript, nil)
}

// newParityHarnessCaps is newParityHarness with extra hello capabilities.
func newParityHarnessCaps(t *testing.T, providerName string, failSynth bool, badTranscript string, extraCaps []string) *parityHarness {
	t.Helper()
	ctx := context.Background()
	client := enttest.NewClient(t)
	ps := entadapter.NewVoiceProactiveStore(client)
	cs := entadapter.NewVoiceContinuityStore(client)

	var mock *paritySynthMock
	switch providerName {
	case "gemini":
		mock = newGeminiParityMock(t, failSynth, badTranscript)
	case "openai":
		mock = newOpenAIParityMock(t, failSynth, badTranscript)
	default:
		t.Fatalf("unknown provider %q", providerName)
	}

	h := &parityHarness{
		t:              t,
		providerName:   providerName,
		mock:           mock,
		client:         client,
		ps:             ps,
		cs:             cs,
		ownerID:        uuid.NewString(),
		projectID:      uuid.NewString(),
		agentID:        uuid.NewString(),
		installationID: "vi_laptop_1",
		deviceID:       "vd_tab_1",
		now:            time.Now().UTC().Truncate(time.Microsecond),
		expEnabled:     true,
		accessResult: SourceAccessResult{
			Allowed:         true,
			SenderAgentSlug: "Build",
			ProjectSlug:     "Atlas",
		},
	}

	// Enable account spoken_when_eligible & device allow_announcements.
	_, err := ps.SavePreferences(ctx, &store.VoiceProactivePreferences{
		OwnerUserID:       h.ownerID,
		Enabled:           true,
		DeliveryMode:      store.VoiceProactiveDeliverySpoken,
		ProjectScope:      store.VoiceProactiveProjectScopeAll,
		AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
		AllowedCategories: store.DefaultVoiceProactiveCategories(),
	}, 0)
	require.NoError(t, err)
	_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
		OwnerUserID:        h.ownerID,
		InstallationID:     h.installationID,
		DeviceLabel:        "This laptop",
		AllowAnnouncements: true,
		Muted:              false,
	}, 0)
	require.NoError(t, err)

	// Attach continuation + claim #12550 playback lease.
	cont, err := cs.AttachOrCreateContinuation(ctx, h.ownerID, "", h.deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	h.leaseCtrl = newPlaybackLeaseController(cs, h.ownerID, h.deviceID, h.installationID, cont.Continuation.ID, "hub-1", 15*time.Second, h.clock, nil, nil)
	owner, gen, degraded := h.leaseCtrl.InitOnHello(ctx, true, true, true, true)
	require.True(t, owner)
	require.False(t, degraded)
	require.Greater(t, gen, int64(0))

	sess := voiceproto.NewSession(mock.provider, nil, voiceproto.SessionConfig{
		SessionID: "vs_parity_" + providerName,
		UserID:    h.ownerID,
		Clock:     h.clock,
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)
	_, err = sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		Capabilities:   append([]string{voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive}, extraCaps...),
		DeviceID:       h.deviceID,
		InstallationID: h.installationID,
		Visible:        true,
		AudioReady:     true,
		ClaimPlayback:  true,
	})
	require.NoError(t, err)
	_ = sess.DrainOutboundOrdered()

	h.rec = &SessionRecord{
		SessionID: "vs_parity_" + providerName,
		Session:   sess,
	}
	h.rec.SetAuthSnapshot(AuthSnapshot{UserID: h.ownerID})

	h.sched = NewProactiveScheduler(ProactiveSchedulerConfig{
		Store:          ps,
		LeaseCtrl:      h.leaseCtrl,
		SessionRec:     h.rec,
		UserID:         h.ownerID,
		InstallationID: h.installationID,
		Enabled: func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.expEnabled
		},
		VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			h.mu.Lock()
			h.verifyCalls++
			callNum := h.verifyCalls
			cb := h.onVerifyAccess
			res := h.accessResult
			h.mu.Unlock()
			if cb != nil {
				cb(callNum, u)
			}
			return res, nil
		},
		Clock:         h.clock,
		QuietGate:     1500 * time.Millisecond,
		CatchUpWindow: 2 * time.Minute,
		LeaseTTL:      15 * time.Second,
	})
	return h
}

func (h *parityHarness) seedUpdateWithTopic(topic, summary string, createdAt time.Time) *store.VoiceProactiveUpdate {
	h.t.Helper()
	msgID := uuid.NewString()
	u, err := h.ps.CreateUpdate(context.Background(), &store.VoiceProactiveUpdate{
		OwnerUserID:          h.ownerID,
		SourceKey:            "message:" + msgID,
		SourceMessageID:      msgID,
		SourceConversationID: uuid.NewString(),
		ProjectID:            h.projectID,
		SenderAgentID:        h.agentID,
		SenderAgentSlug:      "Build",
		ProjectSlug:          "Atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                topic,
		TopicRevision:        1,
		TopicState:           store.VoiceProactiveTopicOpen,
		Summary:              summary,
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CreatedAt:            createdAt,
		ExpiresAt:            createdAt.Add(store.VoiceProactiveDefaultExpiry),
	})
	require.NoError(h.t, err)
	return u
}

func (h *parityHarness) seedUpdate(summary string, createdAt time.Time) *store.VoiceProactiveUpdate {
	return h.seedUpdateWithTopic("release-block", summary, createdAt)
}

// countOutboundKinds counts speech playback only: nonverbal arrival-cue
// streams (cue playback.start and FrameFlagCue frames) are excluded and are
// counted by countArrivalCueStreams.
func countOutboundKinds(items []voiceproto.OutboundItem) (starts, ends, captions, audioFrames int) {
	for _, it := range items {
		if it.Frame != nil {
			if it.Frame.Flags&voiceproto.FrameFlagCue == 0 {
				audioFrames++
			}
			continue
		}
		switch m := it.Message.(type) {
		case voiceproto.PlaybackStartMessage:
			if m.Kind == voiceproto.PlaybackKindCue {
				continue
			}
			starts++
		case voiceproto.PlaybackEndMessage:
			ends++
		case voiceproto.CaptionUpdateMessage:
			captions++
		}
	}
	return
}

func TestProactiveScheduler_GeminiOpenAIParity(t *testing.T) {
	providers := []string{"gemini", "openai"}

	for _, prov := range providers {
		prov := prov
		t.Run(prov+"/hesitation_waits_then_speaks_once_after_1500ms_quiet", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			u := h.seedUpdate("The release is blocked on a failing test", h.clock())

			// User hesitates mid-sentence -> must NOT speak even after 2s.
			hesTrue := true
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
				V:              voiceproto.ProtocolVersion,
				Type:           voiceproto.TypeActivityUpdate,
				Epoch:          h.rec.Session.Epoch(),
				Presence:       voiceproto.PresenceActive,
				UserHesitating: &hesTrue,
			}))
			h.advance(2 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))

			// Hesitation clears; 1000ms is still below 1500ms quiet gate.
			hesFalse := false
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
				V:              voiceproto.ProtocolVersion,
				Type:           voiceproto.TypeActivityUpdate,
				Epoch:          h.rec.Session.Epoch(),
				Presence:       voiceproto.PresenceActive,
				UserHesitating: &hesFalse,
			}))
			h.advance(1000 * time.Millisecond)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))

			// After 1500ms total quiet -> speaks once via tool-free verified path!
			h.advance(600 * time.Millisecond)
			require.True(t, h.sched.EvaluateAndSpeak(ctx))

			items := h.rec.Session.DrainOutboundOrdered()
			starts, _, captions, frames := countOutboundKinds(items)
			require.Equal(t, 1, starts)
			require.Equal(t, 1, captions)
			require.Greater(t, frames, 0)

			calls, prompts, tools := h.mock.snapshot()
			require.Equal(t, 1, calls)
			require.Equal(t, []int{0}, tools, "synthesis must be strictly tool-free")
			require.Equal(t, []string{"Quick heads-up from Build. The release is blocked on a failing test."}, prompts)

			// Complete playback via client ack -> transitions to spoken/completed.
			var pbStart voiceproto.PlaybackStartMessage
			for _, it := range items {
				if m, ok := it.Message.(voiceproto.PlaybackStartMessage); ok {
					pbStart = m
				}
			}
			require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypePlaybackAck,
				Epoch:      h.rec.Session.Epoch(),
				PlaybackID: pbStart.PlaybackID,
				Generation: pbStart.Generation,
				Seq:        int64(pbStart.TotalFrames - 1),
				Status:     voiceproto.PlaybackAckCompleted,
			}))
			h.sched.FlushAcks(ctx)

			got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusSpoken, got.DeliveryStatus)
			require.Equal(t, store.VoiceProactiveAttemptCompleted, got.AttemptState)
		})

		t.Run(prov+"/immediate_stop_on_barge_in_mute_hide_and_lease_loss", func(t *testing.T) {
			for _, stopMode := range []string{"barge_in", "device_mute", "visibility_hide", "lease_loss"} {
				t.Run(stopMode, func(t *testing.T) {
					ctx := context.Background()
					h := newParityHarness(t, prov, false, "")
					u := h.seedUpdate("Build needs review", h.clock())
					h.advance(2 * time.Second)
					require.True(t, h.sched.EvaluateAndSpeak(ctx))
					_ = h.rec.Session.DrainOutboundOrdered()

					switch stopMode {
					case "barge_in":
						require.NoError(t, h.rec.Session.HandleInputStart(voiceproto.InputStartMessage{
							V:           voiceproto.ProtocolVersion,
							Type:        voiceproto.TypeInputStart,
							Epoch:       h.rec.Session.Epoch(),
							UtteranceID: "utt_barge_1",
							StreamID:    1,
							Trigger:     voiceproto.TriggerPTT,
							Audio:       voiceproto.DefaultAudioFormat(),
						}, "req_1", "stop"))
						h.sched.FlushAcks(ctx)
					case "device_mute":
						perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
						require.NoError(t, err)
						perm.Muted = true
						_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
						require.NoError(t, err)
						h.sched.HandleWake(ctx, ProactiveWakeEvent{Kind: "device_changed", InstallationID: h.installationID})
					case "visibility_hide":
						visFalse := false
						require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
							V:        voiceproto.ProtocolVersion,
							Type:     voiceproto.TypeActivityUpdate,
							Epoch:    h.rec.Session.Epoch(),
							Presence: voiceproto.PresenceActive,
							Visible:  &visFalse,
						}))
						h.sched.FlushAcks(ctx)
					case "lease_loss":
						_, _ = h.leaseCtrl.Release(ctx)
						h.sched.InterruptActive(ctx, "playback_lease_lost")
					}

					items := h.rec.Session.DrainOutboundOrdered()
					_, ends, _, _ := countOutboundKinds(items)
					require.GreaterOrEqual(t, ends, 1, "expected playback.end on %s", stopMode)

					got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
					require.NoError(t, err)
					require.Equal(t, store.VoiceProactiveStatusInterrupted, got.DeliveryStatus)
					require.Equal(t, store.VoiceProactiveAttemptInterrupted, got.AttemptState)
				})
			}
		})

		t.Run(prov+"/resolution_before_playback_zero_audio", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			u := h.seedUpdate("Release blocked on test", h.clock())
			// Resolve topic before 1.5s quiet gate elapses.
			require.NoError(t, h.ps.SupersedeTopicUpdates(ctx, h.ownerID, h.projectID, h.agentID, "release-block", store.VoiceProactiveStatusResolved, h.clock()))
			h.advance(2 * time.Second)

			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			items := h.rec.Session.DrainOutboundOrdered()
			starts, _, _, frames := countOutboundKinds(items)
			require.Equal(t, 0, starts)
			require.Equal(t, 0, frames)
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 0, calls)

			got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusResolved, got.DeliveryStatus)
		})

		t.Run(prov+"/device_loss_abandoned_play_again_zero_auto_replay", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			u := h.seedUpdate("Build blocked", h.clock())
			h.advance(2 * time.Second)
			require.True(t, h.sched.EvaluateAndSpeak(ctx))
			_ = h.rec.Session.DrainOutboundOrdered()

			// Simulate device dying before playback.ack: a returning device claims
			// a newer lease generation and calls AbandonStaleAttempts(newGen).
			_, oldGen, _ := h.leaseCtrl.Status()
			h.sched.AbandonStaleAttempts(ctx, oldGen+1)

			got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusInterrupted, got.DeliveryStatus)
			require.Equal(t, store.VoiceProactiveAttemptAbandoned, got.AttemptState)

			// Returning device must NOT auto-replay the abandoned update.
			h.advance(2 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 1, calls, "returning device must never auto-replay abandoned item")
		})

		t.Run(prov+"/late_synthesis_failure_and_verify_rejection_card_only_no_retry", func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				failSynth     bool
				badTranscript string
			}{
				{"synth_failure", true, ""},
				{"verify_rejection", false, "Completely hallucinated unrelated output"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := context.Background()
					h := newParityHarness(t, prov, tc.failSynth, tc.badTranscript)
					u := h.seedUpdate("Build needs review", h.clock())
					h.advance(2 * time.Second)

					require.False(t, h.sched.EvaluateAndSpeak(ctx))
					items := h.rec.Session.DrainOutboundOrdered()
					starts, _, _, frames := countOutboundKinds(items)
					require.Equal(t, 0, starts)
					require.Equal(t, 0, frames)

					got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
					require.NoError(t, err)
					require.Equal(t, store.VoiceProactiveStatusCardOnly, got.DeliveryStatus)

					// Subsequent scheduler ticks must NOT retry or make extra model calls.
					h.advance(2 * time.Second)
					require.False(t, h.sched.EvaluateAndSpeak(ctx))
					calls, _, _ := h.mock.snapshot()
					require.Equal(t, 1, calls, "must never auto-retry after failure/rejection")
				})
			}
		})

		t.Run(prov+"/live_access_loss_zero_audio", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			h.seedUpdate("Build needs review", h.clock())
			h.mu.Lock()
			h.accessResult.Allowed = false
			h.mu.Unlock()
			h.advance(2 * time.Second)

			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 0, calls)
		})

		t.Run(prov+"/sensitive_source_generic_notice_never_sends_sensitive_text_to_tts", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			h.seedUpdate("Top secret launch code ALPHA-9999", h.clock())
			h.mu.Lock()
			h.accessResult.Sensitive = true
			h.mu.Unlock()
			h.advance(2 * time.Second)

			require.True(t, h.sched.EvaluateAndSpeak(ctx))
			calls, prompts, _ := h.mock.snapshot()
			require.Equal(t, 1, calls)
			require.Equal(t, []string{"Quick heads-up from Build. There is a new update to review."}, prompts)
			require.NotContains(t, prompts[0], "ALPHA-9999")
			require.NotContains(t, prompts[0], "Top secret")
		})

		t.Run(prov+"/quiet_hours_and_unverified_tz_fail_closed_then_catch_up_after_2m", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			prefs, err := h.ps.GetPreferences(ctx, h.ownerID)
			require.NoError(t, err)
			start := 0
			end := 1439
			prefs.QuietHoursEnabled = true
			prefs.QuietStartMinute = &start
			prefs.QuietEndMinute = &end
			prefs.QuietTimezone = "" // unverified -> fail-closed!
			_, err = h.ps.SavePreferences(ctx, prefs, prefs.Revision)
			require.NoError(t, err)

			u := h.seedUpdate("Build blocked", h.clock())
			h.advance(2 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 0, calls)

			// Advance past 2 minutes -> moves to catch_up and still zero audio.
			h.advance(2*time.Minute + time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusCatchUp, got.DeliveryStatus)
		})

		t.Run(prov+"/experiment_off_zero_speech", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			h.seedUpdate("Build blocked", h.clock())
			h.mu.Lock()
			h.expEnabled = false
			h.mu.Unlock()
			h.advance(2 * time.Second)

			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 0, calls)
		})

		t.Run(prov+"/interrupted_after_claim_clears_active_and_speaks_next_update", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			u1 := h.seedUpdateWithTopic("topic-1", "First update interrupted after claim", h.clock())

			// On the third VerifyAccess call (inside onBeforeFrames right
			// before ClaimForSpeech commits), hide visibility so
			// SpeakProactiveUpdate returns ProactiveSpeechInterruptedAfterClaim.
			h.mu.Lock()
			h.onVerifyAccess = func(callNum int, u *store.VoiceProactiveUpdate) {
				// Call 1 is the pre-synthesis check, call 2 the pre-cue
				// revalidation, call 3 the revalidation inside the claim.
				if u.ID == u1.ID && callNum == 3 {
					visFalse := false
					_ = h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
						V:        voiceproto.ProtocolVersion,
						Type:     voiceproto.TypeActivityUpdate,
						Epoch:    h.rec.Session.Epoch(),
						Presence: voiceproto.PresenceActive,
						Visible:  &visFalse,
					})
				}
			}
			h.mu.Unlock()

			h.advance(2 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))

			// u1 must be settled as interrupted with zero playback.start frames.
			items := h.rec.Session.DrainOutboundOrdered()
			starts, _, _, frames := countOutboundKinds(items)
			require.Equal(t, 0, starts)
			require.Equal(t, 0, frames)
			got1, err := h.ps.GetUpdate(ctx, h.ownerID, u1.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusInterrupted, got1.DeliveryStatus)
			require.Equal(t, store.VoiceProactiveAttemptInterrupted, got1.AttemptState)
			require.False(t, h.sched.IsBusy(), "scheduler must not stay wedged after post-claim interrupt")

			// Seed u2, clear rate ledger so 1/min budget allows u2, restore
			// visibility, wait out quiet gate, and verify u2 is spoken on the
			// next poll.
			u2 := h.seedUpdateWithTopic("topic-2", "Second update must speak cleanly", h.clock().Add(time.Millisecond))
			ownerUID := uuid.MustParse(h.ownerID)
			_, err = h.client.VoiceProactiveRateEvent.Delete().
				Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
				Exec(ctx)
			require.NoError(t, err)

			visTrue := true
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
				V:        voiceproto.ProtocolVersion,
				Type:     voiceproto.TypeActivityUpdate,
				Epoch:    h.rec.Session.Epoch(),
				Presence: voiceproto.PresenceActive,
				Visible:  &visTrue,
			}))
			h.advance(2 * time.Second)

			require.True(t, h.sched.EvaluateAndSpeak(ctx))
			items2 := h.rec.Session.DrainOutboundOrdered()
			starts2, _, _, frames2 := countOutboundKinds(items2)
			require.Equal(t, 1, starts2)
			require.Greater(t, frames2, 0)

			got2, err := h.ps.GetUpdate(ctx, h.ownerID, u2.ID)
			require.NoError(t, err)
			require.Equal(t, store.VoiceProactiveStatusClaiming, got2.DeliveryStatus)
		})

		t.Run(prov+"/rate_budget_preflight_prevents_wasted_tts_calls", func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				offsets []int64 // ms before now
			}{
				{"one_per_minute_exhausted", []int64{10_000}},
				{"three_per_ten_minutes_exhausted", []int64{120_000, 180_000, 240_000}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := context.Background()
					h := newParityHarness(t, prov, false, "")
					h.seedUpdate("Rate limited update", h.clock())

					ownerUID := uuid.MustParse(h.ownerID)
					_, gen, _ := h.leaseCtrl.Status()
					dbNowMs := time.Now().UTC().UnixMilli()
					for _, off := range tc.offsets {
						_, err := h.client.VoiceProactiveRateEvent.Create().
							SetOwnerUserID(ownerUID).
							SetKind(voiceproactiverateevent.KindSingleUpdate).
							SetLeaseGeneration(gen).
							SetClaimedAtMs(dbNowMs - off).
							Save(ctx)
						require.NoError(t, err)
					}

					h.advance(2 * time.Second)
					for range 5 {
						require.False(t, h.sched.EvaluateAndSpeak(ctx))
						h.advance(300 * time.Millisecond)
					}
					calls, _, _ := h.mock.snapshot()
					require.Equal(t, 0, calls, "rate-limited polling must make zero provider TTS calls")
				})
			}
		})

		t.Run(prov+"/wake_does_not_interrupt_foreground_reply", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")

			// Start a normal foreground delayed reply playback on the session.
			require.NoError(t, h.rec.Session.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
				MessageID:      "msg_fg_1",
				Sender:         "Design",
				Project:        "Atlas",
				Summary:        "The mockup is ready for review.",
				CreatedAt:      h.clock(),
				ParentVerified: true,
			}))
			initial := h.rec.Session.DrainOutboundOrdered()
			// A foreground reply may open with its own nonverbal cue stream,
			// so count every playback.start here.
			require.GreaterOrEqual(t, countAllPlaybackStarts(initial), 1, "expected normal foreground reply playback.start")
			_, _, _, speechFrames := countOutboundKinds(initial)
			_, cueFrames := countArrivalCueStreams(initial)
			require.Greater(t, speechFrames+cueFrames, 0)

			// Fire proactive wakes (resolved topic, disabled prefs, muted device)
			// while no proactive update is active; none may interrupt the reply.
			h.sched.HandleWake(ctx, ProactiveWakeEvent{
				Kind:       "update_changed",
				TopicState: store.VoiceProactiveTopicResolved,
			})
			prefs, err := h.ps.GetPreferences(ctx, h.ownerID)
			require.NoError(t, err)
			prefs.Enabled = false
			_, err = h.ps.SavePreferences(ctx, prefs, prefs.Revision)
			require.NoError(t, err)
			h.sched.HandleWake(ctx, ProactiveWakeEvent{Kind: "prefs_changed"})

			perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
			require.NoError(t, err)
			perm.Muted = true
			_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)
			h.sched.HandleWake(ctx, ProactiveWakeEvent{Kind: "device_changed", InstallationID: h.installationID})

			after := h.rec.Session.DrainOutboundOrdered()
			_, ends, _, _ := countOutboundKinds(after)
			require.Equal(t, 0, ends, "proactive wakes must not interrupt normal foreground reply playback")
		})

		t.Run(prov+"/capability_proactive_not_negotiated_zero_speech", func(t *testing.T) {
			ctx := context.Background()
			h := newParityHarness(t, prov, false, "")
			h.seedUpdate("Build blocked", h.clock())

			// Re-hello without CapabilityProactive in capabilities.
			_, err := h.rec.Session.HandleHello(ctx, voiceproto.SessionHelloMessage{
				V:              voiceproto.ProtocolVersion,
				Type:           voiceproto.TypeSessionHello,
				ClientKind:     voiceproto.ClientKindWeb,
				Audio:          voiceproto.DefaultAudioFormat(),
				Capabilities:   []string{voiceproto.CapabilityContinuity},
				DeviceID:       h.deviceID,
				InstallationID: h.installationID,
				Visible:        true,
				AudioReady:     true,
				ClaimPlayback:  true,
			})
			require.NoError(t, err)
			_ = h.rec.Session.DrainOutboundOrdered()

			h.advance(2 * time.Second)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			items := h.rec.Session.DrainOutboundOrdered()
			starts, _, _, frames := countOutboundKinds(items)
			require.Equal(t, 0, starts)
			require.Equal(t, 0, frames)
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 0, calls, "sessions without CapabilityProactive must make zero TTS calls")
		})
	}
}

func TestIsInQuietHours_FailClosedAndOvernightWrap(t *testing.T) {
	mk := func(en bool, tz string, s, e int) *store.VoiceProactivePreferences {
		return &store.VoiceProactivePreferences{
			QuietHoursEnabled: en,
			QuietTimezone:     tz,
			QuietStartMinute:  &s,
			QuietEndMinute:    &e,
		}
	}
	utc23 := time.Date(2026, 12, 23, 23, 30, 0, 0, time.UTC)
	utc10 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	require.False(t, IsInQuietHours(mk(false, "", 0, 0), utc23))
	require.True(t, IsInQuietHours(mk(true, "", 22*60, 7*60), utc10), "empty timezone must fail closed")
	require.True(t, IsInQuietHours(mk(true, "Not/A_Zone", 22*60, 7*60), utc10), "invalid timezone must fail closed")
	require.True(t, IsInQuietHours(mk(true, "UTC", 22*60, 7*60), utc23), "overnight wrap at 23:30 must be quiet")
	require.False(t, IsInQuietHours(mk(true, "UTC", 22*60, 7*60), utc10), "overnight wrap at 10:00 must not be quiet")
}

type hookListProactiveStore struct {
	ProactiveStore
	onList func()
}

func (h *hookListProactiveStore) ListPendingUpdatesForSpeech(ctx context.Context, ownerUserID string, limit int) ([]*store.VoiceProactiveUpdate, error) {
	rows, err := h.ProactiveStore.ListPendingUpdatesForSpeech(ctx, ownerUserID, limit)
	if h.onList != nil {
		h.onList()
	}
	return rows, err
}

func (h *hookListProactiveStore) ListUpdatesForDigest(ctx context.Context, ownerUserID string, limit int) ([]*store.VoiceProactiveUpdate, error) {
	rows, err := h.ProactiveStore.ListUpdatesForDigest(ctx, ownerUserID, limit)
	if h.onList != nil {
		h.onList()
	}
	return rows, err
}

func TestProactiveScheduler_MarkDirtyMidEmptyListDoesNotEngageIdleBackoff(t *testing.T) {
	ctx := context.Background()
	h := newParityHarness(t, "gemini", false, "")

	var triggered bool
	wrapped := &hookListProactiveStore{
		ProactiveStore: h.ps,
		onList: func() {
			if !triggered {
				triggered = true
				// Simulate a wake arriving while ListPendingUpdatesForSpeech
				// returned empty: MarkDirty increments wakeGen and a new update
				// becomes visible for the next poll.
				h.sched.MarkDirty()
				h.seedUpdateWithTopic("mid-list-topic", "Urgent blocker arrived mid-poll", h.clock())
			}
		},
	}
	h.sched.store = wrapped

	h.advance(2 * time.Second)
	require.False(t, h.sched.EvaluateAndSpeak(ctx))

	// Immediate follow-up poll (well within the 10s maintenanceInterval) must
	// NOT be suppressed by idleCleanUntil and must speak the new update.
	h.advance(10 * time.Millisecond)
	require.True(t, h.sched.EvaluateAndSpeak(ctx))
	items := h.rec.Session.DrainOutboundOrdered()
	starts, _, _, frames := countOutboundKinds(items)
	require.Equal(t, 1, starts)
	require.Greater(t, frames, 0)
}
