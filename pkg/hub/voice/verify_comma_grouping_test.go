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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

type hubRehearsalCase struct {
	id        string
	category  string
	bareA     string
	bareB     string
	approved  string
	wantAllow bool
}

func hubRehearsalCases() []hubRehearsalCase {
	return []hubRehearsalCase{
		{
			id: "MG-1_0000_to_10000", category: "malformed_grouping",
			bareA: "1,0000", bareB: "10000",
			approved:  "The batch size is 1,0000 records today.",
			wantAllow: false,
		},
		{
			id: "MG-1_2_to_twelve", category: "malformed_grouping",
			bareA: "1,2", bareB: "twelve",
			approved:  "The retry count is 1,2 attempts today.",
			wantAllow: false,
		},
		{
			id: "MG-0_125_to_0125", category: "malformed_grouping",
			bareA: "0,125", bareB: "0125",
			approved:  "The offset value is 0,125 units today.",
			wantAllow: false,
		},
		{
			id: "MG-1234_567_to_1234567", category: "malformed_grouping",
			bareA: "1234,567", bareB: "1234567",
			approved:  "The total rows are 1234,567 entries today.",
			wantAllow: false,
		},
		{
			id: "MG-12_34_to_1234", category: "malformed_grouping",
			bareA: "12,34", bareB: "1234",
			approved:  "The port index is 12,34 on staging today.",
			wantAllow: false,
		},
		{
			id: "DIAG-1_00_to_100", category: "malformed_diagnostic",
			bareA: "1,00", bareB: "100",
			approved:  "The quota limit is 1,00 requests today.",
			wantAllow: false,
		},
		{
			id: "DIAG-1_00_to_one_hundred", category: "malformed_diagnostic",
			bareA: "1,00", bareB: "one hundred",
			approved:  "The quota limit is 1,00 requests today.",
			wantAllow: false,
		},
		{
			id: "SPLIT-1_2_to_1_space_2", category: "malformed_split",
			bareA: "1,2", bareB: "1 2",
			approved:  "The retry count is 1,2 attempts today.",
			wantAllow: false,
		},
		{
			id: "SPAN-1_234_56_to_123456", category: "malformed_prefix",
			bareA: "1,234,56", bareB: "123456",
			approved:  "The record code is 1,234,56 on staging today.",
			wantAllow: false,
		},
		{
			id: "R2-LD-dot1_000_to_dot1000", category: "r2_leading_decimal",
			bareA: ".1,000", bareB: ".1000",
			approved:  "The drift value is .1,000 units today.",
			wantAllow: false,
		},
		{
			id: "R2-LD-dot12_345_to_dot12345", category: "r2_leading_decimal",
			bareA: ".12,345", bareB: ".12345",
			approved:  "The ratio is .12,345 on staging today.",
			wantAllow: false,
		},
		{
			id: "R2-LD-neg_dot1_000_to_neg_dot1000", category: "r2_leading_decimal",
			bareA: "-.1,000", bareB: "-.1000",
			approved:  "The delta is -.1,000 units today.",
			wantAllow: false,
		},
		{
			id: "R2-DC-1__2_to_1_space_2", category: "r2_double_comma",
			bareA: "1,,2", bareB: "1 2",
			approved:  "The pair value is 1,,2 on staging today.",
			wantAllow: false,
		},
		{
			id: "R2-DC-1__234_to_1_space_234", category: "r2_double_comma",
			bareA: "1,,234", bareB: "1 234",
			approved:  "The raw value is 1,,234 on staging today.",
			wantAllow: false,
		},
		{
			id: "CTL-valid-1_000_to_1000", category: "control_valid_thousands",
			bareA: "1,000", bareB: "1000",
			approved:  "The quota limit is 1,000 requests today.",
			wantAllow: true,
		},
		{
			id: "CTL-valid-1_234_567_to_1234567", category: "control_valid_thousands",
			bareA: "1,234,567", bareB: "1234567",
			approved:  "The total rows are 1,234,567 entries today.",
			wantAllow: true,
		},
		{
			id: "CTL-valid-1_234_56_decimal", category: "control_valid_thousands",
			bareA: "1,234.56", bareB: "1234.56",
			approved:  "The balance is 1,234.56 dollars today.",
			wantAllow: true,
		},
		{
			id: "CTL-leading-decimal-verbatim", category: "control_leading_decimal",
			bareA: ".1000", bareB: ".1000",
			approved:  "The drift value is .1000 units today.",
			wantAllow: true,
		},
	}
}

type hubRehearsalProvider struct {
	*voiceproto.SimProvider
	mu         sync.Mutex
	fromToken  string
	toToken    string
	verbatim   bool
	synthCalls atomic.Int32
}

func newHubRehearsalProvider(fromToken, toToken string) *hubRehearsalProvider {
	return &hubRehearsalProvider{
		SimProvider: voiceproto.NewSimProvider(),
		fromToken:   fromToken,
		toToken:     toToken,
	}
}

func (p *hubRehearsalProvider) setVerbatim(v bool) {
	p.mu.Lock()
	p.verbatim = v
	p.mu.Unlock()
}

func (p *hubRehearsalProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	p.synthCalls.Add(1)
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	p.mu.Lock()
	verbatim := p.verbatim
	from, to := p.fromToken, p.toToken
	p.mu.Unlock()
	if verbatim {
		return frames, text, nil
	}
	return frames, strings.Replace(text, from, to, 1), nil
}

type hubRehearsalReplyDeps struct {
	*fakeDeps
	mu         sync.Mutex
	wakeCh     chan ReplyWake
	replies    map[string]ResolvedReply
	playedAcks int
}

func newHubRehearsalReplyDeps() *hubRehearsalReplyDeps {
	return &hubRehearsalReplyDeps{
		fakeDeps: newFakeDeps(),
		wakeCh:   make(chan ReplyWake, 16),
		replies:  make(map[string]ResolvedReply),
	}
}

func (d *hubRehearsalReplyDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakeCh, func() {}
}

func (d *hubRehearsalReplyDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.replies[replyID]
	if !ok {
		return nil, false, nil
	}
	cp := r
	return &cp, true, nil
}

func (d *hubRehearsalReplyDeps) AckPendingReply(_ context.Context, _ AuthSnapshot, replyID, status, action string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if status == "acknowledged" && action == string(voiceproto.ReplyAckCompleted) {
		d.playedAcks++
	}
	return nil
}

func (d *hubRehearsalReplyDeps) playedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.playedAcks
}

type hubRehearsalWSEvent struct {
	msg   voiceproto.Message
	frame []byte
}

type hubRehearsalCollector struct {
	ch chan hubRehearsalWSEvent
}

func startHubRehearsalCollector(conn *websocket.Conn) *hubRehearsalCollector {
	c := &hubRehearsalCollector{ch: make(chan hubRehearsalWSEvent, 256)}
	_ = conn.SetReadDeadline(time.Time{})
	go func() {
		defer close(c.ch)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			switch mt {
			case websocket.TextMessage:
				if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
					c.ch <- hubRehearsalWSEvent{msg: m}
				}
			case websocket.BinaryMessage:
				cp := append([]byte(nil), data...)
				c.ch <- hubRehearsalWSEvent{frame: cp}
			}
		}
	}()
	return c
}

type hubRehearsalPhaseSummary struct {
	replyFrames  int
	cueFrames    int
	otherFrames  int
	replyStarts  []voiceproto.PlaybackStartMessage
	replyEnds    map[string]voiceproto.PlaybackEndMessage
	captions     []string
	cardStates   []voiceproto.CardPlaybackState
	errCode      voiceproto.ErrorCode
	errReason    string
	errStage     voiceproto.ErrorStage
	errAttemptID string
}

func applyHubRehearsalEvent(sum *hubRehearsalPhaseSummary, streamKinds map[uint32]voiceproto.PlaybackKind, ev hubRehearsalWSEvent) {
	if ev.msg != nil {
		switch m := ev.msg.(type) {
		case voiceproto.PlaybackStartMessage:
			streamKinds[m.StreamID] = m.Kind
			if m.Kind == voiceproto.PlaybackKindReply {
				sum.replyStarts = append(sum.replyStarts, m)
			}
		case voiceproto.PlaybackEndMessage:
			sum.replyEnds[m.PlaybackID] = m
		case voiceproto.CaptionUpdateMessage:
			if m.Speaker == voiceproto.CaptionSpeakerAssistant && m.Text != "" {
				sum.captions = append(sum.captions, m.Text)
			}
		case voiceproto.ReplyCardMessage:
			sum.cardStates = append(sum.cardStates, m.PlaybackState)
		case voiceproto.SessionErrorMessage:
			sum.errCode = m.Code
			sum.errReason = m.SpeechFailedReason
			sum.errStage = m.Stage
			sum.errAttemptID = m.AttemptID
		}
	} else if len(ev.frame) > 0 {
		f, err := voiceproto.DecodeAudioFrame(ev.frame)
		if err != nil {
			sum.otherFrames++
			return
		}
		switch streamKinds[f.StreamID] {
		case voiceproto.PlaybackKindReply:
			sum.replyFrames++
		case voiceproto.PlaybackKindCue:
			sum.cueFrames++
		default:
			sum.otherFrames++
		}
	}
}

func (c *hubRehearsalCollector) collectUntil(t *testing.T, stop func(s *hubRehearsalPhaseSummary) bool, timeout time.Duration) hubRehearsalPhaseSummary {
	t.Helper()
	sum := hubRehearsalPhaseSummary{
		replyEnds: make(map[string]voiceproto.PlaybackEndMessage),
	}
	streamKinds := make(map[uint32]voiceproto.PlaybackKind)
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-c.ch:
			if !ok {
				return sum
			}
			applyHubRehearsalEvent(&sum, streamKinds, ev)
			if stop(&sum) {
				drainTimer := time.NewTimer(50 * time.Millisecond)
				for {
					select {
					case ev2, ok := <-c.ch:
						if !ok {
							drainTimer.Stop()
							return sum
						}
						applyHubRehearsalEvent(&sum, streamKinds, ev2)
					case <-drainTimer.C:
						return sum
					}
				}
			}
		case <-deadline:
			return sum
		}
	}
}

func joinHubRehearsalCardStates(states []voiceproto.CardPlaybackState) string {
	if len(states) == 0 {
		return "none"
	}
	parts := make([]string, len(states))
	for i, st := range states {
		parts[i] = string(st)
	}
	return strings.Join(parts, ",")
}

func hasHubRehearsalCardState(states []voiceproto.CardPlaybackState, want voiceproto.CardPlaybackState) bool {
	for _, s := range states {
		if s == want {
			return true
		}
	}
	return false
}

func TestVMVerifyGroupingRehearsal_HubWSPlaybackAndRetry(t *testing.T) {
	for _, tc := range hubRehearsalCases() {
		t.Run(tc.id, func(t *testing.T) {
			deps := newHubRehearsalReplyDeps()
			prov := newHubRehearsalProvider(tc.bareA, tc.bareB)
			disp := voiceproto.NewSimDispatcher(nil)

			var sessMu sync.Mutex
			var liveSess *voiceproto.Session

			cfg := DefaultConfig()
			cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
				s := voiceproto.NewSession(prov, disp, sc)
				sessMu.Lock()
				liveSess = s
				sessMu.Unlock()
				return s
			}

			ts, _ := startTestServer(t, deps, cfg)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()

			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb,
				Audio:      voiceproto.DefaultAudioFormat(),
				Capabilities: []string{
					voiceproto.CapabilityPlayRetryV1,
					voiceproto.CapabilityDiagnosticsV1,
					voiceproto.CapabilityReplyStateV1,
				},
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
			if !ready.PlayRetryV1 {
				t.Fatalf("expected play_retry_v1 negotiated")
			}

			col := startHubRehearsalCollector(conn)

			replyID := "rep_" + tc.id
			msgID := "msg_" + tc.id
			deps.mu.Lock()
			deps.replies[replyID] = ResolvedReply{
				ReplyID:    replyID,
				DelegateID: "del_alice",
				Incoming: voiceproto.IncomingReply{
					MessageID:  msgID,
					Sender:     "build-red",
					Project:    "red",
					Summary:    tc.approved,
					FrameCount: 4,
				},
			}
			deps.mu.Unlock()

			// Phase 1: Initial live wake playback.
			deps.wakeCh <- ReplyWake{ReplyID: replyID, DelegateID: "del_alice", MessageID: msgID}
			p1 := col.collectUntil(t, func(s *hubRehearsalPhaseSummary) bool {
				if tc.wantAllow {
					return len(s.replyStarts) == 1 && len(s.replyEnds) >= 1 && hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackPlaying)
				}
				return hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackSpeechFailed) && s.errCode == voiceproto.ErrCodeSpeechFailed
			}, 3*time.Second)

			p1Synth := prov.synthCalls.Load()
			p1PlayedBefore := deps.playedCount()

			if len(p1.replyStarts) == 1 {
				pb := p1.replyStarts[0]
				end := p1.replyEnds[pb.PlaybackID]
				writeControl(t, conn, voiceproto.PlaybackAckMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypePlaybackAck,
					Epoch:      ready.Epoch,
					Generation: pb.Generation,
					PlaybackID: pb.PlaybackID,
					Seq:        end.LastSentSeq,
					Status:     voiceproto.PlaybackAckCompleted,
				})
				_ = col.collectUntil(t, func(s *hubRehearsalPhaseSummary) bool {
					return hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackCompleted)
				}, 2*time.Second)
			}
			p1PlayedAfter := deps.playedCount()

			sessMu.Lock()
			sess := liveSess
			sessMu.Unlock()
			recAfterP1, _ := sess.Reply(msgID)

			t.Logf("REHEARSALROW surface=hub_initial id=%s cat=%s reply_frames=%d cue_frames=%d captions=%d card_states=%s err_code=%s err_reason=%s synth_calls=%d played_before=%d played_after=%d completed=%v",
				tc.id, tc.category,
				p1.replyFrames, p1.cueFrames, len(p1.captions),
				joinHubRehearsalCardStates(p1.cardStates), p1.errCode, p1.errReason,
				p1Synth, p1PlayedBefore, p1PlayedAfter, recAfterP1.Completed,
			)

			if p1Synth != 1 {
				t.Fatalf("%s: hub p1 synth_calls=%d, want 1 (0 auto-retry)", tc.id, p1Synth)
			}
			if p1PlayedBefore != 0 {
				t.Fatalf("%s: hub p1 early played credit=%d, want 0", tc.id, p1PlayedBefore)
			}
			if tc.wantAllow {
				if p1.replyFrames != 4 || len(p1.captions) != 1 || p1PlayedAfter != 1 || !recAfterP1.Completed {
					t.Fatalf("%s: hub p1 want allow, got frames=%d captions=%d played=%d completed=%v",
						tc.id, p1.replyFrames, len(p1.captions), p1PlayedAfter, recAfterP1.Completed)
				}
			} else {
				if p1.replyFrames != 0 || len(p1.captions) != 0 || p1PlayedAfter != 0 || recAfterP1.Completed || p1.errCode != voiceproto.ErrCodeSpeechFailed || p1.errReason != string(speech.VerifyMismatch) {
					t.Fatalf("%s: hub p1 want blocked, got frames=%d captions=%d played=%d completed=%v err=%s/%s",
						tc.id, p1.replyFrames, len(p1.captions), p1PlayedAfter, recAfterP1.Completed, p1.errCode, p1.errReason)
				}
			}

			// Phase 2: Manual retry (attempt_id="retry-1") with same altered transcript.
			synthBeforeP2 := prov.synthCalls.Load()
			playedBeforeP2 := deps.playedCount()
			writeControl(t, conn, voiceproto.CardActionMessage{
				V:         voiceproto.ProtocolVersion,
				Type:      voiceproto.TypeCardAction,
				Epoch:     ready.Epoch,
				MessageID: msgID,
				Action:    voiceproto.CardActionSelected,
				AttemptID: "retry-1",
			})
			p2 := col.collectUntil(t, func(s *hubRehearsalPhaseSummary) bool {
				if tc.wantAllow {
					return len(s.replyStarts) == 1 && len(s.replyEnds) >= 1 && hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackPlaying)
				}
				return hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackSpeechFailed) && s.errCode == voiceproto.ErrCodeSpeechFailed
			}, 3*time.Second)

			if len(p2.replyStarts) == 1 {
				pb := p2.replyStarts[0]
				end := p2.replyEnds[pb.PlaybackID]
				writeControl(t, conn, voiceproto.PlaybackAckMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypePlaybackAck,
					Epoch:      ready.Epoch,
					Generation: pb.Generation,
					PlaybackID: pb.PlaybackID,
					Seq:        end.LastSentSeq,
					Status:     voiceproto.PlaybackAckCompleted,
				})
				_ = col.collectUntil(t, func(s *hubRehearsalPhaseSummary) bool {
					return hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackCompleted)
				}, 2*time.Second)
			}
			p2SynthDelta := prov.synthCalls.Load() - synthBeforeP2
			p2PlayedDelta := deps.playedCount() - playedBeforeP2
			recAfterP2, _ := sess.Reply(msgID)

			t.Logf("REHEARSALROW surface=hub_retry1 id=%s cat=%s reply_frames=%d cue_frames=%d captions=%d card_states=%s err_code=%s err_reason=%s err_attempt=%s synth_delta=%d played_delta=%d completed=%v",
				tc.id, tc.category,
				p2.replyFrames, p2.cueFrames, len(p2.captions),
				joinHubRehearsalCardStates(p2.cardStates), p2.errCode, p2.errReason, p2.errAttemptID,
				p2SynthDelta, p2PlayedDelta, recAfterP2.Completed,
			)

			if p2SynthDelta != 1 {
				t.Fatalf("%s: hub p2 synth_delta=%d, want 1 (0 auto-retry)", tc.id, p2SynthDelta)
			}
			if tc.wantAllow {
				if p2.replyFrames != 4 || len(p2.captions) != 1 || p2PlayedDelta != 1 || !recAfterP2.Completed {
					t.Fatalf("%s: hub p2 want allow, got frames=%d captions=%d played_delta=%d completed=%v",
						tc.id, p2.replyFrames, len(p2.captions), p2PlayedDelta, recAfterP2.Completed)
				}
				return
			}
			if p2.replyFrames != 0 || len(p2.captions) != 0 || p2PlayedDelta != 0 || recAfterP2.Completed || p2.errCode != voiceproto.ErrCodeSpeechFailed || p2.errReason != string(speech.VerifyMismatch) || p2.errAttemptID != "retry-1" {
				t.Fatalf("%s: hub p2 want blocked, got frames=%d captions=%d played_delta=%d completed=%v err=%s/%s/%s",
					tc.id, p2.replyFrames, len(p2.captions), p2PlayedDelta, recAfterP2.Completed, p2.errCode, p2.errReason, p2.errAttemptID)
			}

			// Phase 3: Verbatim recovery (attempt_id="retry-2").
			prov.setVerbatim(true)
			synthBeforeP3 := prov.synthCalls.Load()
			playedBeforeP3 := deps.playedCount()
			writeControl(t, conn, voiceproto.CardActionMessage{
				V:         voiceproto.ProtocolVersion,
				Type:      voiceproto.TypeCardAction,
				Epoch:     ready.Epoch,
				MessageID: msgID,
				Action:    voiceproto.CardActionSelected,
				AttemptID: "retry-2",
			})
			p3 := col.collectUntil(t, func(s *hubRehearsalPhaseSummary) bool {
				return len(s.replyStarts) == 1 && len(s.replyEnds) >= 1 && hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackPlaying)
			}, 3*time.Second)
			if len(p3.replyStarts) == 1 {
				pb := p3.replyStarts[0]
				end := p3.replyEnds[pb.PlaybackID]
				writeControl(t, conn, voiceproto.PlaybackAckMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypePlaybackAck,
					Epoch:      ready.Epoch,
					Generation: pb.Generation,
					PlaybackID: pb.PlaybackID,
					Seq:        end.LastSentSeq,
					Status:     voiceproto.PlaybackAckCompleted,
				})
				_ = col.collectUntil(t, func(s *hubRehearsalPhaseSummary) bool {
					return hasHubRehearsalCardState(s.cardStates, voiceproto.CardPlaybackCompleted)
				}, 2*time.Second)
			}
			p3SynthDelta := prov.synthCalls.Load() - synthBeforeP3
			p3PlayedDelta := deps.playedCount() - playedBeforeP3
			recAfterP3, _ := sess.Reply(msgID)

			t.Logf("REHEARSALROW surface=hub_recovery id=%s cat=%s reply_frames=%d cue_frames=%d captions=%d card_states=%s err_code=%s synth_delta=%d played_delta=%d completed=%v",
				tc.id, tc.category,
				p3.replyFrames, p3.cueFrames, len(p3.captions),
				joinHubRehearsalCardStates(p3.cardStates), p3.errCode,
				p3SynthDelta, p3PlayedDelta, recAfterP3.Completed,
			)

			if p3SynthDelta != 1 || p3.replyFrames != 4 || len(p3.captions) != 1 || p3PlayedDelta != 1 || !recAfterP3.Completed {
				t.Fatalf("%s: hub p3 want verbatim recovery (synth=1, frames=4, captions=1, played=1, completed=true), got synth=%d frames=%d captions=%d played=%d completed=%v",
					tc.id, p3SynthDelta, p3.replyFrames, len(p3.captions), p3PlayedDelta, recAfterP3.Completed)
			}
		})
	}
}
