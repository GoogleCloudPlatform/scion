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
	"encoding/json"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type r5FixCountingProvider struct {
	framesPerCall int
	synthCalls    atomic.Int64

	mu       sync.Mutex
	holdOnce bool
	entered  chan struct{}
	release  chan struct{}
}

func newR5FixCountingProvider(framesPerCall int) *r5FixCountingProvider {
	if framesPerCall <= 0 {
		framesPerCall = 3
	}
	return &r5FixCountingProvider{framesPerCall: framesPerCall}
}

func (p *r5FixCountingProvider) armBarrier() (entered <-chan struct{}, release chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := make(chan struct{}, 1)
	r := make(chan struct{})
	p.holdOnce = true
	p.entered = e
	p.release = r
	return e, r
}

func (p *r5FixCountingProvider) PlanUtterance(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	return voiceproto.ProviderPlan{
		ToolCall: &voiceproto.ProviderToolCall{
			ProviderToolCallID: "call_" + req.RequestID,
			TargetHint:         "alpha",
			ProjectHint:        "proj-one",
			Body:               "status",
		},
	}, nil
}

func (p *r5FixCountingProvider) RespondToReceipt(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "Sent to alpha."}, nil
}

func (p *r5FixCountingProvider) SynthesizeSpeech(ctx context.Context, _ string, _ string, _ voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	p.synthCalls.Add(1)
	p.mu.Lock()
	hold := p.holdOnce
	if hold {
		p.holdOnce = false
	}
	entered := p.entered
	release := p.release
	p.mu.Unlock()

	if hold {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	n := p.framesPerCall
	frames := make([][]byte, n)
	for i := range frames {
		buf := make([]byte, 960)
		for j := range buf {
			buf[j] = byte((i + 1) & 0xff)
		}
		frames[i] = buf
	}
	return frames, nil
}

func (p *r5FixCountingProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

type r5FixHubDeps struct {
	*continuityTestDeps
	mu             sync.Mutex
	pendingReplies []ResolvedReply
	rendererOn     bool
	completedIDs   []string
	recappedIDs    []string
}

func newR5FixHubDeps(rendererOn bool, pending []ResolvedReply) *r5FixHubDeps {
	return &r5FixHubDeps{
		continuityTestDeps: newContinuityTestDeps(),
		pendingReplies:     pending,
		rendererOn:         rendererOn,
	}
}

func (d *r5FixHubDeps) ListPendingReplies(_ context.Context, _ AuthSnapshot) ([]ResolvedReply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ResolvedReply, len(d.pendingReplies))
	copy(out, d.pendingReplies)
	return out, nil
}

func (d *r5FixHubDeps) ReplyRendererEnabled() bool {
	return d.rendererOn
}

func (d *r5FixHubDeps) MarkReplyCompleted(_ context.Context, _ AuthSnapshot, replyID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.completedIDs = append(d.completedIDs, replyID)
	return nil
}

func (d *r5FixHubDeps) MarkRepliesRecapped(_ context.Context, _ AuthSnapshot, replyIDs []string, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.recappedIDs = append(d.recappedIDs, replyIDs...)
	return nil
}

func (d *r5FixHubDeps) creditCounts() (completed int, recapped int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.completedIDs), len(d.recappedIDs)
}

type r5FixWireTrace struct {
	PlaybackStarts   map[voiceproto.PlaybackKind]int
	PlaybackEnds     []voiceproto.PlaybackEndMessage
	BinaryFrames     map[voiceproto.PlaybackKind]int
	ReplyCards       []voiceproto.ReplyCardMessage
	TotalBinaryAudio int
}

func collectR5FixWire(conn *websocket.Conn, window time.Duration) r5FixWireTrace {
	trace := r5FixWireTrace{
		PlaybackStarts: make(map[voiceproto.PlaybackKind]int),
		BinaryFrames:   make(map[voiceproto.PlaybackKind]int),
	}
	deadline := time.Now().Add(window)
	var activeKind voiceproto.PlaybackKind
	for {
		if time.Until(deadline) <= 0 {
			return trace
		}
		_ = conn.SetReadDeadline(deadline)
		msgType, raw, err := conn.ReadMessage()
		if err != nil {
			return trace
		}
		switch msgType {
		case websocket.TextMessage:
			var env struct {
				Type voiceproto.MessageType `json:"type"`
			}
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env.Type {
			case voiceproto.TypePlaybackStart:
				var ps voiceproto.PlaybackStartMessage
				if json.Unmarshal(raw, &ps) == nil {
					trace.PlaybackStarts[ps.Kind]++
					activeKind = ps.Kind
				}
			case voiceproto.TypePlaybackEnd:
				var pe voiceproto.PlaybackEndMessage
				if json.Unmarshal(raw, &pe) == nil {
					trace.PlaybackEnds = append(trace.PlaybackEnds, pe)
				}
			case voiceproto.TypeReplyCard:
				var rc voiceproto.ReplyCardMessage
				if json.Unmarshal(raw, &rc) == nil {
					trace.ReplyCards = append(trace.ReplyCards, rc)
				}
			}
		case websocket.BinaryMessage:
			frame, decErr := voiceproto.DecodeAudioFrame(raw)
			if decErr == nil && frame.Kind == voiceproto.FrameKindPlayback {
				trace.TotalBinaryAudio++
				trace.BinaryFrames[activeKind]++
			}
		}
	}
}

// TestR5Fix_ConfiguredHubWS_AutomaticDelivery_Matrix proves R5 green across
// 5 independent gate configurations (eligible_control, muted_only,
// quiet_hours_only, quiet_hours_invalid_tz_fail_closed, announcements_off_only)
// × 3 configured Hub automatic delivery paths (proactive_update, catchup_recap,
// ordinary_reply) = 15 subtests, verifying zero provider calls, zero cues,
// zero playback.start, zero binary frames, and retained items without played
// credit for every denied case.
func TestR5Fix_ConfiguredHubWS_AutomaticDelivery_Matrix(t *testing.T) {
	type gateCase struct {
		name               string
		muted              bool
		allowAnnouncements bool
		quietHours         bool
		quietTZ            string
		wantSpeak          bool
	}

	gateCases := []gateCase{
		{
			name:               "eligible_control",
			muted:              false,
			allowAnnouncements: true,
			quietHours:         false,
			wantSpeak:          true,
		},
		{
			name:               "muted_only",
			muted:              true,
			allowAnnouncements: true,
			quietHours:         false,
			wantSpeak:          false,
		},
		{
			name:               "quiet_hours_only",
			muted:              false,
			allowAnnouncements: true,
			quietHours:         true,
			quietTZ:            "UTC",
			wantSpeak:          false,
		},
		{
			name:               "quiet_hours_invalid_tz_fail_closed",
			muted:              false,
			allowAnnouncements: true,
			quietHours:         true,
			quietTZ:            "Invalid/Nonexistent_Zone",
			wantSpeak:          false,
		},
		{
			name:               "announcements_off_only",
			muted:              false,
			allowAnnouncements: false,
			quietHours:         false,
			wantSpeak:          false,
		},
	}

	type deliveryPath string
	const (
		pathProactive    deliveryPath = "proactive_update"
		pathCatchupRecap deliveryPath = "catchup_recap"
		pathReply        deliveryPath = "ordinary_reply"
	)

	for _, gc := range gateCases {
		gc := gc
		t.Run(gc.name, func(t *testing.T) {
			for _, dp := range []deliveryPath{pathProactive, pathCatchupRecap, pathReply} {
				dp := dp
				t.Run(string(dp), func(t *testing.T) {
					ctx := context.Background()
					client := enttest.NewClient(t)
					ps := entadapter.NewVoiceProactiveStore(client)
					cs := entadapter.NewVoiceContinuityStore(client)

					userID := uuid.NewString()
					installID := "vi_r5_fix_" + gc.name + "_" + string(dp)
					deviceID := "vd_r5_fix_" + gc.name + "_" + string(dp)
					now := time.Now().UTC().Truncate(time.Microsecond)

					prefs := &store.VoiceProactivePreferences{
						OwnerUserID:       userID,
						Enabled:           true,
						DeliveryMode:      store.VoiceProactiveDeliverySpoken,
						ProjectScope:      store.VoiceProactiveProjectScopeAll,
						AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
						AllowedCategories: store.DefaultVoiceProactiveCategories(),
					}
					if gc.quietHours {
						startMin, endMin := 0, 23*60+59
						prefs.QuietHoursEnabled = true
						prefs.QuietTimezone = gc.quietTZ
						prefs.QuietStartMinute = &startMin
						prefs.QuietEndMinute = &endMin
					}
					_, err := ps.SavePreferences(ctx, prefs, 0)
					require.NoError(t, err)

					_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
						OwnerUserID:        userID,
						InstallationID:     installID,
						DeviceLabel:        "Synthetic Workstation",
						AllowAnnouncements: gc.allowAnnouncements,
						Muted:              gc.muted,
					}, 0)
					require.NoError(t, err)

					var pending []ResolvedReply
					switch dp {
					case pathProactive:
						_, err = ps.CreateUpdate(ctx, &store.VoiceProactiveUpdate{
							OwnerUserID:          userID,
							SourceKey:            "message:" + uuid.NewString(),
							SourceMessageID:      uuid.NewString(),
							SourceConversationID: uuid.NewString(),
							ProjectID:            uuid.NewString(),
							SenderAgentID:        uuid.NewString(),
							SenderAgentSlug:      "alpha",
							ProjectSlug:          "proj-one",
							Category:             store.VoiceProactiveCategoryBlocker,
							TopicState:           store.VoiceProactiveTopicOpen,
							Summary:              "Synthetic proactive notice for " + gc.name,
							DeliveryStatus:       store.VoiceProactiveStatusPending,
							AttemptState:         store.VoiceProactiveAttemptNone,
							CreatedAt:            now.Add(-5 * time.Second),
							ExpiresAt:            now.Add(24 * time.Hour),
						})
						require.NoError(t, err)
					case pathCatchupRecap:
						msg1ID := uuid.NewString()
						msg2ID := uuid.NewString()
						pending = []ResolvedReply{
							{
								ReplyID:       uuid.NewString(),
								SenderAgentID: uuid.NewString(),
								Incoming: voiceproto.IncomingReply{
									MessageID:          msg1ID,
									SourceKey:          "message:" + msg1ID,
									ReplyToMessageID:   uuid.NewString(),
									Sender:             "alpha",
									Project:            "proj-one",
									Summary:            "Build check passed.",
									FrameCount:         3,
									ParentVerified:     true,
									ParentLabel:        "build",
									SensitivityChecked: true,
									CreatedAt:          now.Add(-2 * time.Minute),
								},
							},
							{
								ReplyID:       uuid.NewString(),
								SenderAgentID: uuid.NewString(),
								Incoming: voiceproto.IncomingReply{
									MessageID:          msg2ID,
									SourceKey:          "message:" + msg2ID,
									ReplyToMessageID:   uuid.NewString(),
									Sender:             "beta",
									Project:            "proj-two",
									Summary:            "Lint report passed.",
									FrameCount:         3,
									ParentVerified:     true,
									ParentLabel:        "lint",
									SensitivityChecked: true,
									CreatedAt:          now.Add(-1 * time.Minute),
								},
							},
						}
					case pathReply:
						freshMsgID := uuid.NewString()
						pending = []ResolvedReply{
							{
								ReplyID:       uuid.NewString(),
								SenderAgentID: uuid.NewString(),
								Incoming: voiceproto.IncomingReply{
									MessageID:          freshMsgID,
									SourceKey:          "message:" + freshMsgID,
									ReplyToMessageID:   uuid.NewString(),
									Sender:             "alpha",
									Project:            "proj-one",
									Summary:            "Build check passed.",
									FrameCount:         3,
									ParentVerified:     true,
									ParentLabel:        "build",
									SensitivityChecked: true,
									CreatedAt:          now.Add(1 * time.Minute),
								},
							},
						}
					}

					provider := newR5FixCountingProvider(3)
					gen := &replyrender.FakeGenerator{
						Provider: "gemini",
						Model:    "synth-model",
						Response: "Alpha says the build check passed and beta says the lint report passed.",
					}
					renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000})

					deps := newR5FixHubDeps(true, pending)
					cfg := DefaultConfig()
					cfg.ContinuityStore = cs
					cfg.ProactiveStore = ps
					cfg.HubInstanceID = "hub-r5-fix"
					cfg.ReplyRenderer = renderer
					cfg.ProactiveUpdatesEnabled = func() bool { return true }
					cfg.ProactiveQuietGate = 20 * time.Millisecond
					cfg.ProactivePollInterval = 30 * time.Millisecond
					cfg.PlaybackLeaseTTL = 15 * time.Second
					cfg.RecheckInterval = 10 * time.Minute
					cfg.VerifyProactiveSourceAccess = func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
						return SourceAccessResult{
							Allowed:         true,
							SenderAgentSlug: u.SenderAgentSlug,
							ProjectSlug:     u.ProjectSlug,
						}, nil
					}
					cfg.SessionFactory = func(sessionID string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
						return voiceproto.NewSession(provider, voiceproto.NewSimDispatcher(nil), sessCfg)
					}

					ts := httptest.NewServer(NewHandler(deps, cfg))
					defer ts.Close()

					conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
					defer func() { _ = conn.Close() }()
					writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
						V:          voiceproto.ProtocolVersion,
						Type:       voiceproto.TypeSessionHello,
						ClientKind: voiceproto.ClientKindWeb,
						Audio:      voiceproto.DefaultAudioFormat(),
						Capabilities: []string{
							voiceproto.CapabilityContinuity,
							voiceproto.CapabilityProactive,
							voiceproto.CapabilityOfferStatusV1,
							voiceproto.CapabilityCatchupRecapV1,
						},
						DeviceID:       deviceID,
						InstallationID: installID,
						Visible:        true,
						AudioReady:     true,
						ClaimPlayback:  true,
					})
					ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
					require.NotNil(t, ready.PlaybackOwner)
					require.True(t, *ready.PlaybackOwner)

					trace := collectR5FixWire(conn, 350*time.Millisecond)
					calls := provider.synthCalls.Load()
					completedCnt, recappedCnt := deps.creditCounts()

					var targetKind voiceproto.PlaybackKind
					switch dp {
					case pathProactive:
						targetKind = voiceproto.PlaybackKindProactiveUpdate
					case pathCatchupRecap:
						targetKind = voiceproto.PlaybackKindCatchupRecap
					case pathReply:
						targetKind = voiceproto.PlaybackKindReply
					}

					t.Logf("[%s/%s] calls=%d starts=%d cues=%d frames=%d cue_frames=%d total_frames=%d cards=%d completed=%d recapped=%d",
						gc.name, dp, calls,
						trace.PlaybackStarts[targetKind],
						trace.PlaybackStarts[voiceproto.PlaybackKindCue],
						trace.BinaryFrames[targetKind],
						trace.BinaryFrames[voiceproto.PlaybackKindCue],
						trace.TotalBinaryAudio,
						len(trace.ReplyCards), completedCnt, recappedCnt)

					if gc.wantSpeak {
						require.GreaterOrEqual(t, calls, int64(1), "eligible_control %s must invoke provider", dp)
						require.Equal(t, 1, trace.PlaybackStarts[targetKind], "eligible_control %s must emit 1 playback.start", dp)
						require.Equal(t, 3, trace.BinaryFrames[targetKind], "eligible_control %s must emit 3 binary frames", dp)
					} else {
						require.Equal(t, int64(0), calls, "%s/%s must make 0 provider calls", gc.name, dp)
						require.Equal(t, 0, trace.PlaybackStarts[targetKind], "%s/%s must emit 0 playback.start", gc.name, dp)
						require.Equal(t, 0, trace.PlaybackStarts[voiceproto.PlaybackKindCue], "%s/%s must emit 0 cue playback.start", gc.name, dp)
						require.Equal(t, 0, trace.TotalBinaryAudio, "%s/%s must emit 0 binary audio frames", gc.name, dp)
						require.Equal(t, 0, completedCnt, "%s/%s must grant 0 completed credit", gc.name, dp)
						require.Equal(t, 0, recappedCnt, "%s/%s must grant 0 recapped credit", gc.name, dp)
						if dp == pathReply || dp == pathCatchupRecap {
							require.NotEmpty(t, trace.ReplyCards, "%s/%s must retain visible reply.card(s)", gc.name, dp)
							for _, rc := range trace.ReplyCards {
								require.Equal(t, voiceproto.CardPlaybackPending, rc.PlaybackState, "denied card must remain pending")
							}
						}
					}
				})
			}
		})
	}
}

// TestR5Fix_ConfiguredHubWS_PreOutputRecheck_And_MidFlightFence verifies:
//  1. Pre-output recheck: mutating mute/quiet_hours/announcements_off during
//     stalled synthesis stops output before any playback.start, cue, or binary
//     frame is emitted, retaining items with 0 played credit.
//  2. Mid-flight fence: mutating mute/quiet_hours/announcements_off mid-playback
//     (during active credit-paced automatic reply or catchup_recap) stops output
//     cleanly with playback.end(cancelled), drops remaining frames, grants 0
//     completed/recapped credit, and retains items.
func TestR5Fix_ConfiguredHubWS_PreOutputRecheck_And_MidFlightFence(t *testing.T) {
	type mutationKind string
	const (
		mutMute             mutationKind = "muted"
		mutQuietHours       mutationKind = "quiet_hours"
		mutAnnouncementsOff mutationKind = "announcements_off"
	)

	applyMutation := func(t *testing.T, ctx context.Context, ps *entadapter.VoiceProactiveStore, userID, installID string, mk mutationKind, wakeCh chan<- ProactiveWakeEvent) {
		t.Helper()
		switch mk {
		case mutMute:
			perm, err := ps.GetDevicePermission(ctx, userID, installID)
			require.NoError(t, err)
			perm.Muted = true
			_, err = ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)
			if wakeCh != nil {
				wakeCh <- ProactiveWakeEvent{Kind: "device_changed", InstallationID: installID}
			}
		case mutAnnouncementsOff:
			perm, err := ps.GetDevicePermission(ctx, userID, installID)
			require.NoError(t, err)
			perm.AllowAnnouncements = false
			_, err = ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)
			if wakeCh != nil {
				wakeCh <- ProactiveWakeEvent{Kind: "device_changed", InstallationID: installID}
			}
		case mutQuietHours:
			prefs, err := ps.GetPreferences(ctx, userID)
			require.NoError(t, err)
			startMin, endMin := 0, 23*60+59
			prefs.QuietHoursEnabled = true
			prefs.QuietTimezone = "UTC"
			prefs.QuietStartMinute = &startMin
			prefs.QuietEndMinute = &endMin
			_, err = ps.SavePreferences(ctx, prefs, prefs.Revision)
			require.NoError(t, err)
			if wakeCh != nil {
				wakeCh <- ProactiveWakeEvent{Kind: "prefs_changed"}
			}
		}
	}

	t.Run("pre_output_recheck_during_stalled_synthesis_blocks_all_output", func(t *testing.T) {
		for _, mk := range []mutationKind{mutMute, mutQuietHours, mutAnnouncementsOff} {
			mk := mk
			t.Run(string(mk), func(t *testing.T) {
				ctx := context.Background()
				client := enttest.NewClient(t)
				ps := entadapter.NewVoiceProactiveStore(client)
				cs := entadapter.NewVoiceContinuityStore(client)
				userID := uuid.NewString()
				installID := "vi_r5_preout_" + string(mk)
				now := time.Now().UTC().Truncate(time.Microsecond)

				_, err := ps.SavePreferences(ctx, &store.VoiceProactivePreferences{
					OwnerUserID: userID, Enabled: true, DeliveryMode: store.VoiceProactiveDeliverySpoken,
					ProjectScope: store.VoiceProactiveProjectScopeAll, AgentScope: store.VoiceProactiveAgentScopeAllInProjects,
					AllowedCategories: store.DefaultVoiceProactiveCategories(),
				}, 0)
				require.NoError(t, err)
				_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
					OwnerUserID: userID, InstallationID: installID, DeviceLabel: "Synth",
					AllowAnnouncements: true, Muted: false,
				}, 0)
				require.NoError(t, err)

				msgID := uuid.NewString()
				pending := []ResolvedReply{{
					ReplyID: uuid.NewString(), SenderAgentID: uuid.NewString(),
					Incoming: voiceproto.IncomingReply{
						MessageID: msgID, SourceKey: "message:" + msgID, ReplyToMessageID: uuid.NewString(),
						Sender: "alpha", Project: "proj-one", Summary: "Build check passed.",
						FrameCount: 3, ParentVerified: true, ParentLabel: "build", SensitivityChecked: true,
						CreatedAt: now.Add(1 * time.Minute),
					},
				}}

				provider := newR5FixCountingProvider(3)
				entered, release := provider.armBarrier()
				deps := newR5FixHubDeps(true, pending)
				cfg := DefaultConfig()
				cfg.ContinuityStore = cs
				cfg.ProactiveStore = ps
				cfg.HubInstanceID = "hub-r5-preout"
				cfg.ProactiveUpdatesEnabled = func() bool { return true }
				cfg.PlaybackLeaseTTL = 15 * time.Second
				cfg.RecheckInterval = 10 * time.Minute
				cfg.SessionFactory = func(_ string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
					return voiceproto.NewSession(provider, voiceproto.NewSimDispatcher(nil), sessCfg)
				}

				ts := httptest.NewServer(NewHandler(deps, cfg))
				defer ts.Close()

				conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
				defer func() { _ = conn.Close() }()
				writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
					ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
					Capabilities:   []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive},
					DeviceID:       "vd_r5_preout_" + string(mk),
					InstallationID: installID,
					Visible:        true, AudioReady: true, ClaimPlayback: true,
				})
				_ = readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

				// Wait until synthesis has started (cue or reply synth entered barrier).
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("synthesis never entered barrier")
				}

				// Mutate DB WITHOUT sending any wake event, then release barrier.
				applyMutation(t, ctx, ps, userID, installID, mk, nil)
				close(release)

				trace := collectR5FixWire(conn, 300*time.Millisecond)
				completedCnt, recappedCnt := deps.creditCounts()
				require.Equal(t, 0, trace.PlaybackStarts[voiceproto.PlaybackKindReply], "%s: pre-output recheck must emit 0 playback.start(reply)", mk)
				require.Equal(t, 0, trace.PlaybackStarts[voiceproto.PlaybackKindCue], "%s: pre-output recheck must emit 0 cue starts", mk)
				require.Equal(t, 0, trace.TotalBinaryAudio, "%s: pre-output recheck must emit 0 binary audio frames", mk)
				require.Equal(t, 0, completedCnt)
				require.Equal(t, 0, recappedCnt)
			})
		}
	})

	t.Run("mid_flight_fence_stops_active_automatic_playback_with_zero_full_credit", func(t *testing.T) {
		for _, mk := range []mutationKind{mutMute, mutQuietHours, mutAnnouncementsOff} {
			mk := mk
			t.Run(string(mk), func(t *testing.T) {
				ctx := context.Background()
				client := enttest.NewClient(t)
				ps := entadapter.NewVoiceProactiveStore(client)
				cs := entadapter.NewVoiceContinuityStore(client)
				userID := uuid.NewString()
				installID := "vi_r5_mid_" + string(mk)
				now := time.Now().UTC().Truncate(time.Microsecond)

				_, err := ps.SavePreferences(ctx, &store.VoiceProactivePreferences{
					OwnerUserID: userID, Enabled: true, DeliveryMode: store.VoiceProactiveDeliverySpoken,
					ProjectScope: store.VoiceProactiveProjectScopeAll, AgentScope: store.VoiceProactiveAgentScopeAllInProjects,
					AllowedCategories: store.DefaultVoiceProactiveCategories(),
				}, 0)
				require.NoError(t, err)
				_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
					OwnerUserID: userID, InstallationID: installID, DeviceLabel: "Synth",
					AllowAnnouncements: true, Muted: false,
				}, 0)
				require.NoError(t, err)

				// 20 frames with credit window 4 so playback stays mid-flight awaiting progress acks.
				msgID := uuid.NewString()
				pending := []ResolvedReply{{
					ReplyID: uuid.NewString(), SenderAgentID: uuid.NewString(),
					Incoming: voiceproto.IncomingReply{
						MessageID: msgID, SourceKey: "message:" + msgID, ReplyToMessageID: uuid.NewString(),
						Sender: "alpha", Project: "proj-one", Summary: "Build check passed.",
						FrameCount: 20, ParentVerified: true, ParentLabel: "build", SensitivityChecked: true,
						CreatedAt: now.Add(1 * time.Minute),
					},
				}}

				wakeCh := make(chan ProactiveWakeEvent, 8)
				provider := newR5FixCountingProvider(20)
				deps := newR5FixHubDeps(true, pending)
				cfg := DefaultConfig()
				cfg.ContinuityStore = cs
				cfg.ProactiveStore = ps
				cfg.HubInstanceID = "hub-r5-mid"
				cfg.ProactiveUpdatesEnabled = func() bool { return true }
				cfg.PlaybackLeaseTTL = 15 * time.Second
				cfg.PlaybackLeaseRenewInterval = 40 * time.Millisecond
				cfg.RecheckInterval = 10 * time.Minute
				cfg.SubscribeProactiveWakes = func(_ string) (<-chan ProactiveWakeEvent, func()) {
					return wakeCh, func() {}
				}
				cfg.SessionFactory = func(_ string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
					sessCfg.CreditWindowFrames = 4
					return voiceproto.NewSession(provider, voiceproto.NewSimDispatcher(nil), sessCfg)
				}

				ts := httptest.NewServer(NewHandler(deps, cfg))
				defer ts.Close()

				conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
				defer func() { _ = conn.Close() }()
				writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
					ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
					Capabilities:   []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive},
					DeviceID:       "vd_r5_mid_" + string(mk),
					InstallationID: installID,
					Visible:        true, AudioReady: true, ClaimPlayback: true,
					RequestedCreditWindow: 4,
				})
				ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

				// Read until playback.start(reply) arrives.
				var replyStart voiceproto.PlaybackStartMessage
				deadline := time.Now().Add(3 * time.Second)
				for replyStart.PlaybackID == "" && time.Now().Before(deadline) {
					_ = conn.SetReadDeadline(deadline)
					mt, raw, rerr := conn.ReadMessage()
					require.NoError(t, rerr)
					if mt != websocket.TextMessage {
						continue
					}
					var psMsg voiceproto.PlaybackStartMessage
					if json.Unmarshal(raw, &psMsg) == nil && psMsg.Type == voiceproto.TypePlaybackStart && psMsg.Kind == voiceproto.PlaybackKindReply {
						replyStart = psMsg
					}
				}
				require.NotEmpty(t, replyStart.PlaybackID, "expected active automatic reply playback.start")

				// Mid-flight change: apply mutation + wake while playback is active.
				applyMutation(t, ctx, ps, userID, installID, mk, wakeCh)

				// Observe playback.end(cancelled) and confirm zero full credit even if late completed ack is sent.
				trace := collectR5FixWire(conn, 300*time.Millisecond)
				sawCancelled := false
				for _, pe := range trace.PlaybackEnds {
					if pe.PlaybackID == replyStart.PlaybackID && pe.Reason == voiceproto.PlaybackEndCancelled {
						sawCancelled = true
					}
				}
				require.True(t, sawCancelled, "%s: expected playback.end(cancelled) on mid-flight fence", mk)

				// Even a late completed ack for the cancelled playback must not grant full credit.
				_ = conn.SetReadDeadline(time.Time{})
				writeLeaseWSControl(t, conn, voiceproto.PlaybackAckMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
					Epoch: ready.Epoch, PlaybackID: replyStart.PlaybackID,
					Generation: replyStart.Generation, Seq: 19, Status: voiceproto.PlaybackAckCompleted,
				})
				time.Sleep(80 * time.Millisecond)
				completedCnt, recappedCnt := deps.creditCounts()
				require.Equal(t, 0, completedCnt, "%s: mid-flight fenced reply must receive 0 completed credit", mk)
				require.Equal(t, 0, recappedCnt)
			})
		}
	})

	t.Run("mid_flight_fence_stops_active_catchup_recap_with_zero_recapped_credit", func(t *testing.T) {
		for _, mk := range []mutationKind{mutMute, mutQuietHours, mutAnnouncementsOff} {
			mk := mk
			t.Run(string(mk), func(t *testing.T) {
				ctx := context.Background()
				client := enttest.NewClient(t)
				ps := entadapter.NewVoiceProactiveStore(client)
				cs := entadapter.NewVoiceContinuityStore(client)
				userID := uuid.NewString()
				installID := "vi_r5_midrecap_" + string(mk)
				now := time.Now().UTC().Truncate(time.Microsecond)

				_, err := ps.SavePreferences(ctx, &store.VoiceProactivePreferences{
					OwnerUserID: userID, Enabled: true, DeliveryMode: store.VoiceProactiveDeliverySpoken,
					ProjectScope: store.VoiceProactiveProjectScopeAll, AgentScope: store.VoiceProactiveAgentScopeAllInProjects,
					AllowedCategories: store.DefaultVoiceProactiveCategories(),
				}, 0)
				require.NoError(t, err)
				_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
					OwnerUserID: userID, InstallationID: installID, DeviceLabel: "Synth",
					AllowAnnouncements: true, Muted: false,
				}, 0)
				require.NoError(t, err)

				msg1ID := uuid.NewString()
				msg2ID := uuid.NewString()
				pending := []ResolvedReply{
					{
						ReplyID: uuid.NewString(), SenderAgentID: uuid.NewString(),
						Incoming: voiceproto.IncomingReply{
							MessageID: msg1ID, SourceKey: "message:" + msg1ID, ReplyToMessageID: uuid.NewString(),
							Sender: "alpha", Project: "proj-one", Summary: "Build check passed.",
							FrameCount: 20, ParentVerified: true, ParentLabel: "build", SensitivityChecked: true,
							CreatedAt: now.Add(-2 * time.Minute),
						},
					},
					{
						ReplyID: uuid.NewString(), SenderAgentID: uuid.NewString(),
						Incoming: voiceproto.IncomingReply{
							MessageID: msg2ID, SourceKey: "message:" + msg2ID, ReplyToMessageID: uuid.NewString(),
							Sender: "beta", Project: "proj-two", Summary: "Lint report passed.",
							FrameCount: 20, ParentVerified: true, ParentLabel: "lint", SensitivityChecked: true,
							CreatedAt: now.Add(-1 * time.Minute),
						},
					},
				}

				wakeCh := make(chan ProactiveWakeEvent, 8)
				provider := newR5FixCountingProvider(20)
				gen := &replyrender.FakeGenerator{
					Provider: "gemini", Model: "synth-model",
					Response: "Alpha says the build check passed and beta says the lint report passed.",
				}
				renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000})
				deps := newR5FixHubDeps(true, pending)
				cfg := DefaultConfig()
				cfg.ContinuityStore = cs
				cfg.ProactiveStore = ps
				cfg.HubInstanceID = "hub-r5-midrecap"
				cfg.ReplyRenderer = renderer
				cfg.ProactiveUpdatesEnabled = func() bool { return true }
				cfg.PlaybackLeaseTTL = 15 * time.Second
				cfg.PlaybackLeaseRenewInterval = 40 * time.Millisecond
				cfg.RecheckInterval = 10 * time.Minute
				cfg.SubscribeProactiveWakes = func(_ string) (<-chan ProactiveWakeEvent, func()) {
					return wakeCh, func() {}
				}
				cfg.SessionFactory = func(_ string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
					sessCfg.CreditWindowFrames = 4
					return voiceproto.NewSession(provider, voiceproto.NewSimDispatcher(nil), sessCfg)
				}

				ts := httptest.NewServer(NewHandler(deps, cfg))
				defer ts.Close()

				conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
				defer func() { _ = conn.Close() }()
				writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
					ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
					Capabilities: []string{
						voiceproto.CapabilityContinuity,
						voiceproto.CapabilityProactive,
						voiceproto.CapabilityOfferStatusV1,
						voiceproto.CapabilityCatchupRecapV1,
					},
					DeviceID:       "vd_r5_midrecap_" + string(mk),
					InstallationID: installID,
					Visible:        true, AudioReady: true, ClaimPlayback: true,
					RequestedCreditWindow: 4,
				})
				ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

				var recapStart voiceproto.PlaybackStartMessage
				deadline := time.Now().Add(3 * time.Second)
				for recapStart.PlaybackID == "" && time.Now().Before(deadline) {
					_ = conn.SetReadDeadline(deadline)
					mt, raw, rerr := conn.ReadMessage()
					require.NoError(t, rerr)
					if mt != websocket.TextMessage {
						continue
					}
					var psMsg voiceproto.PlaybackStartMessage
					if json.Unmarshal(raw, &psMsg) == nil && psMsg.Type == voiceproto.TypePlaybackStart && psMsg.Kind == voiceproto.PlaybackKindCatchupRecap {
						recapStart = psMsg
					}
				}
				require.NotEmpty(t, recapStart.PlaybackID, "expected active catchup_recap playback.start")

				applyMutation(t, ctx, ps, userID, installID, mk, wakeCh)

				trace := collectR5FixWire(conn, 300*time.Millisecond)
				sawCancelled := false
				for _, pe := range trace.PlaybackEnds {
					if pe.PlaybackID == recapStart.PlaybackID && pe.Reason == voiceproto.PlaybackEndCancelled {
						sawCancelled = true
					}
				}
				require.True(t, sawCancelled, "%s: expected playback.end(cancelled) on mid-flight recap fence", mk)

				_ = conn.SetReadDeadline(time.Time{})
				writeLeaseWSControl(t, conn, voiceproto.PlaybackAckMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
					Epoch: ready.Epoch, PlaybackID: recapStart.PlaybackID,
					Generation: recapStart.Generation, Seq: 19, Status: voiceproto.PlaybackAckCompleted,
				})
				time.Sleep(80 * time.Millisecond)
				completedCnt, recappedCnt := deps.creditCounts()
				require.Equal(t, 0, completedCnt)
				require.Equal(t, 0, recappedCnt, "%s: mid-flight fenced catchup_recap must receive 0 recapped credit", mk)
			})
		}
	})
}

// TestR5Fix_ConfiguredHubWS_PreservesManualPlaybackAndForegroundDialogue proves
// that under all 3 denied automatic states (muted_only, quiet_hours_only,
// announcements_off_only), intentional manual card playback (card.action
// "selected") AND foreground user dialogue (committed utterance -> receipt)
// still synthesize and emit audio normally.
func TestR5Fix_ConfiguredHubWS_PreservesManualPlaybackAndForegroundDialogue(t *testing.T) {
	type deniedCase struct {
		name               string
		muted              bool
		allowAnnouncements bool
		quietHours         bool
	}

	cases := []deniedCase{
		{name: "muted_only", muted: true, allowAnnouncements: true, quietHours: false},
		{name: "quiet_hours_only", muted: false, allowAnnouncements: true, quietHours: true},
		{name: "announcements_off_only", muted: false, allowAnnouncements: false, quietHours: false},
	}

	for _, dc := range cases {
		dc := dc
		t.Run(dc.name, func(t *testing.T) {
			ctx := context.Background()
			client := enttest.NewClient(t)
			ps := entadapter.NewVoiceProactiveStore(client)
			cs := entadapter.NewVoiceContinuityStore(client)
			userID := uuid.NewString()
			installID := "vi_r5_ctrl_" + dc.name
			now := time.Now().UTC().Truncate(time.Microsecond)

			prefs := &store.VoiceProactivePreferences{
				OwnerUserID: userID, Enabled: true, DeliveryMode: store.VoiceProactiveDeliverySpoken,
				ProjectScope: store.VoiceProactiveProjectScopeAll, AgentScope: store.VoiceProactiveAgentScopeAllInProjects,
				AllowedCategories: store.DefaultVoiceProactiveCategories(),
			}
			if dc.quietHours {
				startMin, endMin := 0, 23*60+59
				prefs.QuietHoursEnabled = true
				prefs.QuietTimezone = "UTC"
				prefs.QuietStartMinute = &startMin
				prefs.QuietEndMinute = &endMin
			}
			_, err := ps.SavePreferences(ctx, prefs, 0)
			require.NoError(t, err)
			_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
				OwnerUserID: userID, InstallationID: installID, DeviceLabel: "Synth",
				AllowAnnouncements: dc.allowAnnouncements, Muted: dc.muted,
			}, 0)
			require.NoError(t, err)

			msgID := uuid.NewString()
			pending := []ResolvedReply{{
				ReplyID: uuid.NewString(), SenderAgentID: uuid.NewString(),
				Incoming: voiceproto.IncomingReply{
					MessageID: msgID, SourceKey: "message:" + msgID, ReplyToMessageID: uuid.NewString(),
					Sender: "alpha", Project: "proj-one", Summary: "Build check passed.",
					FrameCount: 3, ParentVerified: true, ParentLabel: "build", SensitivityChecked: true,
					CreatedAt: now.Add(1 * time.Minute),
				},
			}}

			provider := newR5FixCountingProvider(3)
			deps := newR5FixHubDeps(true, pending)
			cfg := DefaultConfig()
			cfg.ContinuityStore = cs
			cfg.ProactiveStore = ps
			cfg.HubInstanceID = "hub-r5-ctrl"
			cfg.ProactiveUpdatesEnabled = func() bool { return true }
			cfg.PlaybackLeaseTTL = 15 * time.Second
			cfg.RecheckInterval = 10 * time.Minute
			cfg.SessionFactory = func(_ string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
				return voiceproto.NewSession(provider, voiceproto.NewSimDispatcher(nil), sessCfg)
			}

			ts := httptest.NewServer(NewHandler(deps, cfg))
			defer ts.Close()

			conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
			defer func() { _ = conn.Close() }()
			writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				Capabilities: []string{
					voiceproto.CapabilityContinuity,
					voiceproto.CapabilityProactive,
					voiceproto.CapabilityPlayRetryV1,
				},
				DeviceID:       "vd_r5_ctrl_" + dc.name,
				InstallationID: installID,
				Visible:        true, AudioReady: true, ClaimPlayback: true,
			})
			ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

			// Wait briefly for initial catch-up card delivery: automatic playback MUST be blocked (0 calls).
			time.Sleep(150 * time.Millisecond)
			require.Equal(t, int64(0), provider.synthCalls.Load(), "%s: automatic reply must not synthesize", dc.name)

			// 1. Intentional manual card play (card.action "selected" with attempt_id).
			writeLeaseWSControl(t, conn, voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: ready.Epoch, MessageID: msgID, Action: voiceproto.CardActionSelected,
				AttemptID: "att_manual_r5_1",
			})

			// Read until manual playback.start(reply) + 3 binary frames arrive.
			manualStart := false
			manualFrames := 0
			var manualPB voiceproto.PlaybackStartMessage
			deadline := time.Now().Add(3 * time.Second)
			for (!manualStart || manualFrames < 3) && time.Now().Before(deadline) {
				_ = conn.SetReadDeadline(deadline)
				mt, raw, rerr := conn.ReadMessage()
				require.NoError(t, rerr)
				switch mt {
				case websocket.TextMessage:
					var psMsg voiceproto.PlaybackStartMessage
					if json.Unmarshal(raw, &psMsg) == nil && psMsg.Type == voiceproto.TypePlaybackStart && psMsg.Kind == voiceproto.PlaybackKindReply {
						manualStart = true
						manualPB = psMsg
					}
				case websocket.BinaryMessage:
					if manualStart {
						if f, derr := voiceproto.DecodeAudioFrame(raw); derr == nil && f.Kind == voiceproto.FrameKindPlayback {
							manualFrames++
						}
					}
				}
			}
			require.True(t, manualStart, "%s: intentional manual reply must emit playback.start(reply)", dc.name)
			require.Equal(t, "att_manual_r5_1", manualPB.AttemptID)
			require.Equal(t, 3, manualFrames, "%s: intentional manual reply must emit 3 binary frames", dc.name)

			// Complete manual playback so foreground dialogue can run cleanly.
			_ = conn.SetReadDeadline(time.Time{})
			writeLeaseWSControl(t, conn, voiceproto.PlaybackAckMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
				Epoch: ready.Epoch, PlaybackID: manualPB.PlaybackID,
				Generation: manualPB.Generation, Seq: 2, Status: voiceproto.PlaybackAckCompleted,
			})
			time.Sleep(50 * time.Millisecond)

			// 2. Foreground dialogue: user commits an utterance -> Hub emits foreground playback.
			uttID := "utt_fg_r5_" + dc.name
			writeLeaseWSControl(t, conn, voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
				Epoch: ready.Epoch, UtteranceID: uttID, StreamID: 1,
				Trigger: voiceproto.TriggerPTT,
				Audio:   voiceproto.DefaultAudioFormat(),
			})
			pcmFrame, encErr := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
				Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
				StreamID: 1, Epoch: ready.Epoch, Generation: 0, Sequence: 0,
				Payload: make([]byte, 960),
			})
			require.NoError(t, encErr)
			require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, pcmFrame))
			writeLeaseWSControl(t, conn, voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
				Epoch: ready.Epoch, UtteranceID: uttID, StreamID: 1,
				Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
			})

			fgStart := false
			fgFrames := 0
			deadline = time.Now().Add(3 * time.Second)
			for (!fgStart || fgFrames < 1) && time.Now().Before(deadline) {
				_ = conn.SetReadDeadline(deadline)
				mt, raw, rerr := conn.ReadMessage()
				require.NoError(t, rerr)
				switch mt {
				case websocket.TextMessage:
					var psMsg voiceproto.PlaybackStartMessage
					if json.Unmarshal(raw, &psMsg) == nil && psMsg.Type == voiceproto.TypePlaybackStart &&
						(psMsg.Kind == voiceproto.PlaybackKindReceipt || psMsg.Kind == voiceproto.PlaybackKindClarification) {
						fgStart = true
					}
				case websocket.BinaryMessage:
					if fgStart {
						if f, derr := voiceproto.DecodeAudioFrame(raw); derr == nil && f.Kind == voiceproto.FrameKindPlayback {
							fgFrames++
						}
					}
				}
			}
			require.True(t, fgStart, "%s: foreground dialogue must emit playback.start(receipt/clarification)", dc.name)
			require.GreaterOrEqual(t, fgFrames, 1, "%s: foreground dialogue must emit binary audio frames", dc.name)
		})
	}
}

type r5FixCountingProactiveStore struct {
	ProactiveStore
	getPrefsCalls atomic.Int64
	getPermCalls  atomic.Int64
}

func (s *r5FixCountingProactiveStore) GetPreferences(ctx context.Context, owner string) (*store.VoiceProactivePreferences, error) {
	s.getPrefsCalls.Add(1)
	return s.ProactiveStore.GetPreferences(ctx, owner)
}

func (s *r5FixCountingProactiveStore) GetDevicePermission(ctx context.Context, owner, inst string) (*store.VoiceDevicePermission, error) {
	s.getPermCalls.Add(1)
	return s.ProactiveStore.GetDevicePermission(ctx, owner, inst)
}

// TestR5Fix_FlushOutbound_CachesAutoPlaybackCheckPerFlush verifies that
// flushing a multi-frame automatic playback burst checks ProactiveStore at most
// once per flushOutbound invocation rather than once per binary audio frame.
func TestR5Fix_FlushOutbound_CachesAutoPlaybackCheckPerFlush(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	basePS := entadapter.NewVoiceProactiveStore(client)
	cs := entadapter.NewVoiceContinuityStore(client)
	countingPS := &r5FixCountingProactiveStore{ProactiveStore: basePS}

	userID := uuid.NewString()
	installID := "vi_r5_flush_cache"
	deviceID := "vd_r5_flush_cache"
	now := time.Now().UTC().Truncate(time.Microsecond)

	_, err := basePS.SavePreferences(ctx, &store.VoiceProactivePreferences{
		OwnerUserID:       userID,
		Enabled:           true,
		DeliveryMode:      store.VoiceProactiveDeliverySpoken,
		ProjectScope:      store.VoiceProactiveProjectScopeAll,
		AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
		AllowedCategories: store.DefaultVoiceProactiveCategories(),
	}, 0)
	require.NoError(t, err)
	_, err = basePS.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
		OwnerUserID:        userID,
		InstallationID:     installID,
		DeviceLabel:        "CacheTest",
		AllowAnnouncements: true,
		Muted:              false,
	}, 0)
	require.NoError(t, err)

	const burstFrames = 12
	freshMsgID := uuid.NewString()
	pending := []ResolvedReply{
		{
			ReplyID:       uuid.NewString(),
			SenderAgentID: uuid.NewString(),
			Incoming: voiceproto.IncomingReply{
				MessageID:          freshMsgID,
				SourceKey:          "message:" + freshMsgID,
				ReplyToMessageID:   uuid.NewString(),
				Sender:             "alpha",
				Project:            "proj-one",
				Summary:            "Build finished cleanly.",
				FrameCount:         burstFrames,
				ParentVerified:     true,
				ParentLabel:        "build",
				SensitivityChecked: true,
				CreatedAt:          now.Add(1 * time.Minute),
			},
		},
	}

	provider := newR5FixCountingProvider(burstFrames)
	gen := &replyrender.FakeGenerator{
		Provider: "gemini",
		Model:    "synth-model",
		Response: "Alpha says build finished cleanly.",
	}
	renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000})

	deps := newR5FixHubDeps(true, pending)
	cfg := DefaultConfig()
	cfg.ContinuityStore = cs
	cfg.ProactiveStore = countingPS
	cfg.HubInstanceID = "hub-r5-flush-cache"
	cfg.ReplyRenderer = renderer
	cfg.ProactiveUpdatesEnabled = func() bool { return false }
	cfg.PlaybackLeaseTTL = 15 * time.Second
	cfg.RecheckInterval = 10 * time.Minute
	cfg.SessionFactory = func(sessionID string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(provider, voiceproto.NewSimDispatcher(nil), sessCfg)
	}

	ts := httptest.NewServer(NewHandler(deps, cfg))
	defer ts.Close()

	conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
	defer func() { _ = conn.Close() }()

	writeLeaseWSControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
		Capabilities: []string{
			voiceproto.CapabilityContinuity,
			voiceproto.CapabilityOfferStatusV1,
			voiceproto.CapabilityCatchupRecapV1,
		},
		DeviceID:       deviceID,
		InstallationID: installID,
		Visible:        true,
		AudioReady:     true,
		ClaimPlayback:  true,
	})
	ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
	require.NotNil(t, ready.PlaybackOwner)
	require.True(t, *ready.PlaybackOwner)

	gotStart := false
	gotFrames := 0
	deadline := time.Now().Add(3 * time.Second)
	for (!gotStart || gotFrames < burstFrames) && time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, raw, rerr := conn.ReadMessage()
		require.NoError(t, rerr)
		switch mt {
		case websocket.TextMessage:
			var psMsg voiceproto.PlaybackStartMessage
			if json.Unmarshal(raw, &psMsg) == nil && psMsg.Type == voiceproto.TypePlaybackStart && psMsg.Kind == voiceproto.PlaybackKindReply {
				gotStart = true
			}
		case websocket.BinaryMessage:
			if gotStart {
				if f, derr := voiceproto.DecodeAudioFrame(raw); derr == nil && f.Kind == voiceproto.FrameKindPlayback {
					gotFrames++
				}
			}
		}
	}
	require.True(t, gotStart, "expected automatic playback.start(reply)")
	require.Equal(t, burstFrames, gotFrames, "expected all %d binary frames", burstFrames)

	// Without per-flushOutbound caching, PlaybackStart + 12 frames alone would
	// execute >=13 GetPreferences + >=13 GetDevicePermission calls. With caching,
	// total calls across initial catch-up + pre-synth + post-synth + single flush
	// must stay <= 6.
	prefsCalls := countingPS.getPrefsCalls.Load()
	permCalls := countingPS.getPermCalls.Load()
	require.LessOrEqual(t, prefsCalls, int64(6), "expected cached flushOutbound check (<=6 GetPreferences calls for %d frames), got %d", burstFrames, prefsCalls)
	require.LessOrEqual(t, permCalls, int64(6), "expected cached flushOutbound check (<=6 GetDevicePermission calls for %d frames), got %d", burstFrames, permCalls)
	require.GreaterOrEqual(t, prefsCalls, int64(1), "expected at least 1 GetPreferences call")
	require.GreaterOrEqual(t, permCalls, int64(1), "expected at least 1 GetDevicePermission call")
}
