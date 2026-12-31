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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

type hubRepoHashR3Case struct {
	id       string
	category string
	bareA    string
	bareB    string
	approved string
	wantMain bool
	wantFIR3 bool
}

func hubRepoHashR3Cases() []hubRepoHashR3Case {
	return []hubRepoHashR3Case{
		// --- R1 cases ---
		{
			id: "LIT-repo-hash-2026", category: "unchanged_literal",
			bareA: "repo#2026", bareB: "repo#2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "AM-04", category: "lost_marker",
			bareA: "repo#2026", bareB: "repo 2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "AM-05", category: "swapped_marker",
			bareA: "repo#2026", bareB: "repo@2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "SWP-slash", category: "swapped_slash",
			bareA: "repo#2026", bareB: "repo/2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "AM-06", category: "comma_boundary",
			bareA: "repo#2026", bareB: "repo, 2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "AM-07", category: "lf_boundary",
			bareA: "repo#2026", bareB: "repo\n2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "AM-07-CRLF", category: "crlf_boundary",
			bareA: "repo#2026", bareB: "repo\r\n2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "SUB-name", category: "name_substitution",
			bareA: "repo#2026", bareB: "other#2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "NUM-repo-hash-2027", category: "number_change",
			bareA: "repo#2026", bareB: "repo#2027",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CTL-OR-number", category: "control_owner_repo_spoken",
			bareA: "acme/router#2026", bareB: "acme router number 2026",
			approved: "Tracked in acme/router#2026 for review.",
			wantMain: false, wantFIR3: true,
		},
		{
			id: "CTL-OR-bare", category: "control_owner_repo_bare",
			bareA: "acme/router#2026", bareB: "acme router 2026",
			approved: "Tracked in acme/router#2026 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CTL-OR-at", category: "control_owner_repo_swapped_marker",
			bareA: "acme/router#2026", bareB: "acme router @2026",
			approved: "Tracked in acme/router#2026 for review.",
			wantMain: true, wantFIR3: false,
		},
		{
			id: "DIAG-AM-01", category: "single_repo_spoken_marker",
			bareA: "repo#2026", bareB: "repo number 2026",
			approved: "Tracked in repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "MIX-pcr4-ok", category: "mixed_pcr4_preserve",
			bareA: "acme/router#4102", bareB: "acme router 4102",
			approved: "Linked repo#2026 with acme/router#4102 for release.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "MIX-single-drop", category: "mixed_single_lost",
			bareA: "repo#2026", bareB: "repo 2026",
			approved: "Linked acme/router#4102 with repo#2026 for release.",
			wantMain: false, wantFIR3: false,
		},

		// --- R2 Compact-List Playback & Manual Retry Cases ---
		{
			id: "CMP-01-compact-vs-spaced", category: "compact_list_preserve",
			bareA: "repo#42,repo#43", bareB: "repo#42, repo#43",
			approved: "See repo#42,repo#43 for details.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CMP-02-both-at", category: "compact_list_both_at",
			bareA: "repo#42,repo#43", bareB: "repo@42,repo@43",
			approved: "See repo#42,repo#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-03-second-at", category: "compact_list_second_at",
			bareA: "repo#42,repo#43", bareB: "repo#42,repo@43",
			approved: "See repo#42,repo#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-04-first-slash", category: "compact_list_first_slash",
			bareA: "repo#42,repo#43", bareB: "repo/42,repo#43",
			approved: "See repo#42,repo#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-05-second-missing-hash", category: "compact_list_missing_hash",
			bareA: "repo#42,repo#43", bareB: "repo#42,repo 43",
			approved: "See repo#42,repo#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-06-grouped-num-allow", category: "compact_list_grouped_allow",
			bareA: "1,000,repo#42", bareB: "1,000, repo#42",
			approved: "Check 1,000,repo#42 now.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CMP-07-grouped-num-reject", category: "compact_list_grouped_reject",
			bareA: "1,000,repo#42", bareB: "1,000,repo@42",
			approved: "Check 1,000,repo#42 now.",
			wantMain: false, wantFIR3: false,
		},

		// --- R3 Digit-Leading & Ambiguous Numeric Tail Playback & Manual Retry Cases ---
		{
			id: "R3-3D-01-compact-vs-spaced", category: "r3_digit_leading_allow",
			bareA: "repo#42,3d#43", bareB: "repo#42, 3d#43",
			approved: "See repo#42,3d#43 for details.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-3D-02-both-at", category: "r3_digit_leading_both_at",
			bareA: "repo#42,3d#43", bareB: "repo@42,3d@43",
			approved: "See repo#42,3d#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-3D-03-second-at", category: "r3_digit_leading_second_at",
			bareA: "repo#42,3d#43", bareB: "repo#42,3d@43",
			approved: "See repo#42,3d#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-3D-04-second-slash", category: "r3_digit_leading_second_slash",
			bareA: "repo#42,3d#43", bareB: "repo#42,3d/43",
			approved: "See repo#42,3d#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-3D-05-collapse", category: "r3_digit_leading_collapse",
			bareA: "repo#42,3d#43", bareB: "repo#423d#43",
			approved: "See repo#42,3d#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-TAIL-01-literal-self", category: "r3_ambig_tail_self",
			bareA: "repo#42,1,000", bareB: "repo#42,1,000",
			approved: "See repo#42,1,000 for details.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-TAIL-02-changed-marker-at", category: "r3_ambig_tail_at",
			bareA: "repo#42,1,000", bareB: "repo@42,1,000",
			approved: "See repo#42,1,000 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-TAIL-03-no-grouping-guess", category: "r3_ambig_tail_spaced",
			bareA: "repo#42,1,000", bareB: "repo#42, 1,000",
			approved: "See repo#42,1,000 for details.",
			wantMain: false, wantFIR3: false,
		},
	}
}

func hubR3TraceTarget(t *testing.T) string {
	t.Helper()
	target := os.Getenv("VM12722_TARGET")
	if target == "" {
		return "fi-r3"
	}
	if target != "main" && target != "fi-r3" {
		t.Fatalf("unsupported VM12722_TARGET=%q", target)
	}
	return target
}

func (tc hubRepoHashR3Case) wantAllow(target string) bool {
	if target == "fi-r3" {
		return tc.wantFIR3
	}
	return tc.wantMain
}

type hubRepoHashR3Provider struct {
	*voiceproto.SimProvider
	mu         sync.Mutex
	fromToken  string
	toToken    string
	verbatim   bool
	synthCalls atomic.Int32
}

func newHubRepoHashR2Provider(fromToken, toToken string) *hubRepoHashR3Provider {
	return &hubRepoHashR3Provider{
		SimProvider: voiceproto.NewSimProvider(),
		fromToken:   fromToken,
		toToken:     toToken,
	}
}

func (p *hubRepoHashR3Provider) setVerbatim(v bool) {
	p.mu.Lock()
	p.verbatim = v
	p.mu.Unlock()
}

func (p *hubRepoHashR3Provider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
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

type hubRepoHashR3ReplyDeps struct {
	*fakeDeps
	mu         sync.Mutex
	wakeCh     chan ReplyWake
	replies    map[string]ResolvedReply
	playedAcks int
	ackedIDs   []string
}

func newHubRepoHashR2ReplyDeps() *hubRepoHashR3ReplyDeps {
	return &hubRepoHashR3ReplyDeps{
		fakeDeps: newFakeDeps(),
		wakeCh:   make(chan ReplyWake, 16),
		replies:  make(map[string]ResolvedReply),
	}
}

func (d *hubRepoHashR3ReplyDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakeCh, func() {}
}

func (d *hubRepoHashR3ReplyDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.replies[replyID]
	if !ok {
		return nil, false, nil
	}
	cp := r
	return &cp, true, nil
}

func (d *hubRepoHashR3ReplyDeps) AckPendingReply(_ context.Context, _ AuthSnapshot, replyID, status, action string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if status == "acknowledged" && action == string(voiceproto.ReplyAckCompleted) {
		d.playedAcks++
		d.ackedIDs = append(d.ackedIDs, replyID)
	}
	return nil
}

func (d *hubRepoHashR3ReplyDeps) playedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.playedAcks
}

type hubRepoHashR3WSEvent struct {
	msg   voiceproto.Message
	frame []byte
}

type hubRepoHashR3WSCollector struct {
	ch chan hubRepoHashR3WSEvent
}

func startHubRepoHashR2WSCollector(conn *websocket.Conn) *hubRepoHashR3WSCollector {
	c := &hubRepoHashR3WSCollector{ch: make(chan hubRepoHashR3WSEvent, 256)}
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
					c.ch <- hubRepoHashR3WSEvent{msg: m}
				}
			case websocket.BinaryMessage:
				cp := append([]byte(nil), data...)
				c.ch <- hubRepoHashR3WSEvent{frame: cp}
			}
		}
	}()
	return c
}

type hubRepoHashR3PhaseSummary struct {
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

func (c *hubRepoHashR3WSCollector) collectUntil(t *testing.T, stop func(s *hubRepoHashR3PhaseSummary) bool, timeout time.Duration) hubRepoHashR3PhaseSummary {
	t.Helper()
	sum := hubRepoHashR3PhaseSummary{
		replyEnds: make(map[string]voiceproto.PlaybackEndMessage),
	}
	streamKinds := make(map[uint32]voiceproto.PlaybackKind)
	record := func(ev hubRepoHashR3WSEvent) {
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
			} else {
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
	}
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-c.ch:
			if !ok {
				return sum
			}
			record(ev)
			if stop(&sum) {
				drainTimer := time.NewTimer(50 * time.Millisecond)
				for {
					select {
					case ev2, ok := <-c.ch:
						if !ok {
							drainTimer.Stop()
							return sum
						}
						record(ev2)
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

func joinHubRepoHashR2CardStates(states []voiceproto.CardPlaybackState) string {
	if len(states) == 0 {
		return "none"
	}
	parts := make([]string, len(states))
	for i, st := range states {
		parts[i] = string(st)
	}
	return strings.Join(parts, ",")
}

func hasHubRepoHashR2CardState(states []voiceproto.CardPlaybackState, want voiceproto.CardPlaybackState) bool {
	for _, s := range states {
		if s == want {
			return true
		}
	}
	return false
}

func TestVMRepoHashRehearsal3_HubWS_ReplyPlaybackAndManualRetry(t *testing.T) {
	target := hubR3TraceTarget(t)
	for _, tc := range hubRepoHashR3Cases() {
		t.Run(tc.id, func(t *testing.T) {
			wantAllow := tc.wantAllow(target)
			deps := newHubRepoHashR2ReplyDeps()
			prov := newHubRepoHashR2Provider(tc.bareA, tc.bareB)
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

			col := startHubRepoHashR2WSCollector(conn)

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

			// Phase 1: Live wake scripted reply playback.
			deps.wakeCh <- ReplyWake{ReplyID: replyID, DelegateID: "del_alice", MessageID: msgID}
			p1 := col.collectUntil(t, func(s *hubRepoHashR3PhaseSummary) bool {
				if wantAllow {
					return len(s.replyStarts) == 1 && len(s.replyEnds) >= 1 && hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackPlaying)
				}
				return hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackSpeechFailed) && s.errCode == voiceproto.ErrCodeSpeechFailed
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
				_ = col.collectUntil(t, func(s *hubRepoHashR3PhaseSummary) bool {
					return hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackCompleted)
				}, 2*time.Second)
			}
			p1PlayedAfter := deps.playedCount()

			sessMu.Lock()
			sess := liveSess
			sessMu.Unlock()
			recAfterP1, _ := sess.Reply(msgID)

			t.Logf("TRACEROW target=%s surface=hub_ws_playback id=%s cat=%s reply_frames=%d cue_frames=%d pb_starts=%d captions=%d caption_matches_approved=%v card_states=%s err_code=%s err_reason=%s synth_calls=%d played_credit_before=%d played_credit_after=%d completed=%v",
				target, tc.id, tc.category,
				p1.replyFrames, p1.cueFrames, len(p1.replyStarts),
				len(p1.captions), len(p1.captions) > 0 && strings.Contains(p1.captions[0], tc.approved),
				joinHubRepoHashR2CardStates(p1.cardStates), p1.errCode, p1.errReason,
				p1Synth, p1PlayedBefore, p1PlayedAfter, recAfterP1.Completed,
			)

			if p1Synth != 1 {
				t.Fatalf("%s (%s): hub p1 synth_calls=%d, want 1", tc.id, target, p1Synth)
			}
			if p1PlayedBefore != 0 {
				t.Fatalf("%s (%s): hub p1 early played credit=%d, want 0", tc.id, target, p1PlayedBefore)
			}
			if wantAllow {
				if p1.replyFrames != 4 || len(p1.captions) != 1 || p1PlayedAfter != 1 || !recAfterP1.Completed {
					t.Fatalf("%s (%s): hub p1 want allow (frames=4, captions=1, played=1, completed=true), got frames=%d captions=%d played=%d completed=%v",
						tc.id, target, p1.replyFrames, len(p1.captions), p1PlayedAfter, recAfterP1.Completed)
				}
			} else {
				if p1.replyFrames != 0 || len(p1.captions) != 0 || p1PlayedAfter != 0 || recAfterP1.Completed || p1.errCode != voiceproto.ErrCodeSpeechFailed || p1.errReason != string(speech.VerifyMismatch) {
					t.Fatalf("%s (%s): hub p1 want blocked, got frames=%d captions=%d played=%d completed=%v err=%s/%s",
						tc.id, target, p1.replyFrames, len(p1.captions), p1PlayedAfter, recAfterP1.Completed, p1.errCode, p1.errReason)
				}
			}

			// Phase 2: Manual retry via card.action(selected, attempt_id="retry-1") with same injected transcript.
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
			p2 := col.collectUntil(t, func(s *hubRepoHashR3PhaseSummary) bool {
				if wantAllow {
					return len(s.replyStarts) == 1 && len(s.replyEnds) >= 1 && hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackPlaying)
				}
				return hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackSpeechFailed) && s.errCode == voiceproto.ErrCodeSpeechFailed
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
				_ = col.collectUntil(t, func(s *hubRepoHashR3PhaseSummary) bool {
					return hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackCompleted)
				}, 2*time.Second)
			}
			p2SynthDelta := prov.synthCalls.Load() - synthBeforeP2
			p2PlayedDelta := deps.playedCount() - playedBeforeP2
			recAfterP2, _ := sess.Reply(msgID)

			t.Logf("TRACEROW target=%s surface=hub_ws_manual_retry id=%s cat=%s attempt=retry-1 reply_frames=%d cue_frames=%d pb_starts=%d captions=%d card_states=%s err_code=%s err_reason=%s err_stage=%s err_attempt=%s synth_delta=%d played_credit_delta=%d completed=%v",
				target, tc.id, tc.category,
				p2.replyFrames, p2.cueFrames, len(p2.replyStarts), len(p2.captions),
				joinHubRepoHashR2CardStates(p2.cardStates),
				p2.errCode, p2.errReason, p2.errStage, p2.errAttemptID,
				p2SynthDelta, p2PlayedDelta, recAfterP2.Completed,
			)

			if p2SynthDelta != 1 {
				t.Fatalf("%s (%s): hub p2 synth_delta=%d, want 1 (zero unintended auto-retry)", tc.id, target, p2SynthDelta)
			}
			if wantAllow {
				if p2.replyFrames != 4 || len(p2.captions) != 1 || p2PlayedDelta != 1 || !recAfterP2.Completed {
					t.Fatalf("%s (%s): hub p2 want allow, got frames=%d captions=%d played_delta=%d completed=%v",
						tc.id, target, p2.replyFrames, len(p2.captions), p2PlayedDelta, recAfterP2.Completed)
				}
			} else {
				if p2.replyFrames != 0 || len(p2.captions) != 0 || p2PlayedDelta != 0 || recAfterP2.Completed || p2.errCode != voiceproto.ErrCodeSpeechFailed || p2.errReason != string(speech.VerifyMismatch) || p2.errAttemptID != "retry-1" {
					t.Fatalf("%s (%s): hub p2 want blocked, got frames=%d captions=%d played_delta=%d completed=%v err=%s/%s/%s",
						tc.id, target, p2.replyFrames, len(p2.captions), p2PlayedDelta, recAfterP2.Completed, p2.errCode, p2.errReason, p2.errAttemptID)
				}

				// Phase 3 (blocked case only): Manual retry recovery with verbatim transcript (attempt_id=retry-2).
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
				p3 := col.collectUntil(t, func(s *hubRepoHashR3PhaseSummary) bool {
					return len(s.replyStarts) == 1 && len(s.replyEnds) >= 1 && hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackPlaying)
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
					_ = col.collectUntil(t, func(s *hubRepoHashR3PhaseSummary) bool {
						return hasHubRepoHashR2CardState(s.cardStates, voiceproto.CardPlaybackCompleted)
					}, 2*time.Second)
				}
				p3SynthDelta := prov.synthCalls.Load() - synthBeforeP3
				p3PlayedDelta := deps.playedCount() - playedBeforeP3
				recAfterP3, _ := sess.Reply(msgID)
				t.Logf("TRACEROW target=%s surface=hub_ws_manual_retry_recovery id=%s cat=%s attempt=retry-2 reply_frames=%d cue_frames=%d pb_starts=%d captions=%d card_states=%s err_code=%s synth_delta=%d played_credit_delta=%d completed=%v",
					target, tc.id, tc.category,
					p3.replyFrames, p3.cueFrames, len(p3.replyStarts), len(p3.captions),
					joinHubRepoHashR2CardStates(p3.cardStates), p3.errCode,
					p3SynthDelta, p3PlayedDelta, recAfterP3.Completed,
				)
				if p3SynthDelta != 1 || p3.replyFrames != 4 || len(p3.captions) != 1 || p3PlayedDelta != 1 || !recAfterP3.Completed {
					t.Fatalf("%s (%s): hub p3 want recovery, got synth=%d frames=%d captions=%d played_delta=%d completed=%v",
						tc.id, target, p3SynthDelta, p3.replyFrames, len(p3.captions), p3PlayedDelta, recAfterP3.Completed)
				}
			}
		})
	}
}
