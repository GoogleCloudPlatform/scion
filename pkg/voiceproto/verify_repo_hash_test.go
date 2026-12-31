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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

type repoHashR3TraceCase struct {
	id           string
	category     string
	bareA        string
	bareB        string
	approved     string
	transcript   string
	wantMain     bool
	wantFIR3     bool
	checkExact   bool
	wantExactFwd speech.VerifyReason
	wantExactRev speech.VerifyReason
}

func repoHashR3TraceCases() []repoHashR3TraceCase {
	return []repoHashR3TraceCase{
		// --- R1 cases ---
		{
			id: "LIT-repo-hash-2026", category: "unchanged_literal",
			bareA: "repo#2026", bareB: "repo#2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo#2026 for review.",
			wantMain: true, wantFIR3: true,
			checkExact: true, wantExactFwd: speech.VerifyOK, wantExactRev: speech.VerifyOK,
		},
		{
			id: "AM-04", category: "lost_marker",
			bareA: "repo#2026", bareB: "repo 2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo 2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "AM-05", category: "swapped_marker",
			bareA: "repo#2026", bareB: "repo@2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo@2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "SWP-slash", category: "swapped_slash",
			bareA: "repo#2026", bareB: "repo/2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo/2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "AM-06", category: "comma_boundary",
			bareA: "repo#2026", bareB: "repo, 2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo, 2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "AM-07", category: "lf_boundary",
			bareA: "repo#2026", bareB: "repo\n2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo\n2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "AM-07-CRLF", category: "crlf_boundary",
			bareA: "repo#2026", bareB: "repo\r\n2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo\r\n2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "SUB-name", category: "name_substitution",
			bareA: "repo#2026", bareB: "other#2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in other#2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "NUM-repo-hash-2027", category: "number_change",
			bareA: "repo#2026", bareB: "repo#2027",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo#2027 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "CTL-OR-number", category: "control_owner_repo_spoken",
			bareA: "acme/router#2026", bareB: "acme router number 2026",
			approved: "Tracked in acme/router#2026 for review.", transcript: "Tracked in acme router number 2026 for review.",
			wantMain: false, wantFIR3: true,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "CTL-OR-bare", category: "control_owner_repo_bare",
			bareA: "acme/router#2026", bareB: "acme router 2026",
			approved: "Tracked in acme/router#2026 for review.", transcript: "Tracked in acme router 2026 for review.",
			wantMain: true, wantFIR3: true,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "CTL-OR-at", category: "control_owner_repo_swapped_marker",
			bareA: "acme/router#2026", bareB: "acme router @2026",
			approved: "Tracked in acme/router#2026 for review.", transcript: "Tracked in acme router @2026 for review.",
			wantMain: true, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "DIAG-AM-01", category: "single_repo_spoken_marker",
			bareA: "repo#2026", bareB: "repo number 2026",
			approved: "Tracked in repo#2026 for review.", transcript: "Tracked in repo number 2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyMismatch, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "MIX-pcr4-ok", category: "mixed_pcr4_preserve",
			bareA: "acme/router#4102", bareB: "acme router 4102",
			approved: "Linked repo#2026 with acme/router#4102 for release.", transcript: "Linked repo#2026 with acme router 4102 for release.",
			wantMain: true, wantFIR3: true,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},
		{
			id: "MIX-single-drop", category: "mixed_single_lost",
			bareA: "repo#2026", bareB: "repo 2026",
			approved: "Linked acme/router#4102 with repo#2026 for release.", transcript: "Linked acme/router#4102 with repo 2026 for release.",
			wantMain: false, wantFIR3: false,
			checkExact: true, wantExactFwd: speech.VerifyPartial, wantExactRev: speech.VerifyMismatch,
		},

		// --- R2 Compact-List Playback & Manual Retry Cases ---
		{
			id: "CMP-01-compact-vs-spaced", category: "compact_list_preserve",
			bareA: "repo#42,repo#43", bareB: "repo#42, repo#43",
			approved: "See repo#42,repo#43 for details.", transcript: "See repo#42, repo#43 for details.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CMP-02-both-at", category: "compact_list_both_at",
			bareA: "repo#42,repo#43", bareB: "repo@42,repo@43",
			approved: "See repo#42,repo#43 for details.", transcript: "See repo@42,repo@43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-03-second-at", category: "compact_list_second_at",
			bareA: "repo#42,repo#43", bareB: "repo#42,repo@43",
			approved: "See repo#42,repo#43 for details.", transcript: "See repo#42,repo@43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-04-first-slash", category: "compact_list_first_slash",
			bareA: "repo#42,repo#43", bareB: "repo/42,repo#43",
			approved: "See repo#42,repo#43 for details.", transcript: "See repo/42,repo#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-05-second-missing-hash", category: "compact_list_missing_hash",
			bareA: "repo#42,repo#43", bareB: "repo#42,repo 43",
			approved: "See repo#42,repo#43 for details.", transcript: "See repo#42,repo 43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CMP-06-grouped-num-allow", category: "compact_list_grouped_allow",
			bareA: "1,000,repo#42", bareB: "1,000, repo#42",
			approved: "Check 1,000,repo#42 now.", transcript: "Check 1,000, repo#42 now.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CMP-07-grouped-num-reject", category: "compact_list_grouped_reject",
			bareA: "1,000,repo#42", bareB: "1,000,repo@42",
			approved: "Check 1,000,repo#42 now.", transcript: "Check 1,000,repo@42 now.",
			wantMain: false, wantFIR3: false,
		},

		// --- R3 Digit-Leading & Ambiguous Numeric Tail Playback & Manual Retry Cases ---
		{
			id: "R3-3D-01-compact-vs-spaced", category: "r3_digit_leading_allow",
			bareA: "repo#42,3d#43", bareB: "repo#42, 3d#43",
			approved: "See repo#42,3d#43 for details.", transcript: "See repo#42, 3d#43 for details.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-3D-02-both-at", category: "r3_digit_leading_both_at",
			bareA: "repo#42,3d#43", bareB: "repo@42,3d@43",
			approved: "See repo#42,3d#43 for details.", transcript: "See repo@42,3d@43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-3D-03-second-at", category: "r3_digit_leading_second_at",
			bareA: "repo#42,3d#43", bareB: "repo#42,3d@43",
			approved: "See repo#42,3d#43 for details.", transcript: "See repo#42,3d@43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-3D-04-second-slash", category: "r3_digit_leading_second_slash",
			bareA: "repo#42,3d#43", bareB: "repo#42,3d/43",
			approved: "See repo#42,3d#43 for details.", transcript: "See repo#42,3d/43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-3D-05-collapse", category: "r3_digit_leading_collapse",
			bareA: "repo#42,3d#43", bareB: "repo#423d#43",
			approved: "See repo#42,3d#43 for details.", transcript: "See repo#423d#43 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-TAIL-01-literal-self", category: "r3_ambig_tail_self",
			bareA: "repo#42,1,000", bareB: "repo#42,1,000",
			approved: "See repo#42,1,000 for details.", transcript: "See repo#42,1,000 for details.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-TAIL-02-changed-marker-at", category: "r3_ambig_tail_at",
			bareA: "repo#42,1,000", bareB: "repo@42,1,000",
			approved: "See repo#42,1,000 for details.", transcript: "See repo@42,1,000 for details.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-TAIL-03-no-grouping-guess", category: "r3_ambig_tail_spaced",
			bareA: "repo#42,1,000", bareB: "repo#42, 1,000",
			approved: "See repo#42,1,000 for details.", transcript: "See repo#42, 1,000 for details.",
			wantMain: false, wantFIR3: false,
		},
	}
}

func r3TraceTarget(t *testing.T) string {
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

func (tc repoHashR3TraceCase) wantAllow(target string) bool {
	if target == "fi-r3" {
		return tc.wantFIR3
	}
	return tc.wantMain
}

func r2FormatReason(r speech.VerifyReason) string {
	if r == speech.VerifyOK {
		return "ok"
	}
	return string(r)
}

func r2VerdictWord(r speech.VerifyReason) string {
	if r == speech.VerifyOK {
		return "allow"
	}
	return "block"
}

func TestVMRepoHashRehearsal3_DirectVerify(t *testing.T) {
	target := r3TraceTarget(t)
	for _, tc := range repoHashR3TraceCases() {
		t.Run(tc.id, func(t *testing.T) {
			wantAllow := tc.wantAllow(target)

			bareFwd := speech.VerifyTranscript(tc.bareA, tc.bareB)
			bareRev := speech.VerifyTranscript(tc.bareB, tc.bareA)
			sentFwd := speech.VerifyTranscript(tc.approved, tc.transcript)
			sentRev := speech.VerifyTranscript(tc.transcript, tc.approved)

			t.Logf("TRACEROW target=%s surface=direct_verify id=%s cat=%s bare_fwd=%s(%s) bare_rev=%s(%s) sent_fwd=%s(%s) sent_rev=%s(%s)",
				target, tc.id, tc.category,
				r2VerdictWord(bareFwd), r2FormatReason(bareFwd),
				r2VerdictWord(bareRev), r2FormatReason(bareRev),
				r2VerdictWord(sentFwd), r2FormatReason(sentFwd),
				r2VerdictWord(sentRev), r2FormatReason(sentRev),
			)

			if (sentFwd == speech.VerifyOK) != wantAllow {
				t.Fatalf("%s (%s): sent_fwd=%q, wantAllow=%v", tc.id, target, sentFwd, wantAllow)
			}
			if (sentRev == speech.VerifyOK) != wantAllow {
				t.Fatalf("%s (%s): sent_rev=%q, wantAllow=%v", tc.id, target, sentRev, wantAllow)
			}
			if (bareFwd == speech.VerifyOK) != wantAllow {
				t.Fatalf("%s (%s): bare_fwd=%q, wantAllow=%v", tc.id, target, bareFwd, wantAllow)
			}
			if (bareRev == speech.VerifyOK) != wantAllow {
				t.Fatalf("%s (%s): bare_rev=%q, wantAllow=%v", tc.id, target, bareRev, wantAllow)
			}
			if tc.checkExact {
				exSentFwd := speech.VerifyExactTranscript(tc.approved, tc.transcript)
				exSentRev := speech.VerifyExactTranscript(tc.transcript, tc.approved)
				if exSentFwd != tc.wantExactFwd {
					t.Fatalf("%s (%s): exact_sent_fwd=%q, want=%q", tc.id, target, exSentFwd, tc.wantExactFwd)
				}
				if exSentRev != tc.wantExactRev {
					t.Fatalf("%s (%s): exact_sent_rev=%q, want=%q", tc.id, target, exSentRev, tc.wantExactRev)
				}
			}
		})
	}
}

type repoHashR3ScriptedProvider struct {
	*SimProvider
	mu         sync.Mutex
	fromToken  string
	toToken    string
	verbatim   bool
	synthCalls atomic.Int32
}

func newRepoHashR2ScriptedProvider(fromToken, toToken string) *repoHashR3ScriptedProvider {
	return &repoHashR3ScriptedProvider{
		SimProvider: NewSimProvider(),
		fromToken:   fromToken,
		toToken:     toToken,
	}
}

func (p *repoHashR3ScriptedProvider) setVerbatim(v bool) {
	p.mu.Lock()
	p.verbatim = v
	p.mu.Unlock()
}

func (p *repoHashR3ScriptedProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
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

type repoHashR3SessionSummary struct {
	replyFrames   int
	cueFrames     int
	otherFrames   int
	replyPBStarts []PlaybackStartMessage
	replyPBEnds   map[string]PlaybackEndMessage
	captions      []string
	cardStates    []CardPlaybackState
	errCode       ErrorCode
	errReason     string
	errStage      ErrorStage
	errAttemptID  string
}

func collectRepoHashR2SessionOutbound(items []OutboundItem) repoHashR3SessionSummary {
	sum := repoHashR3SessionSummary{
		replyPBEnds: make(map[string]PlaybackEndMessage),
	}
	streamKinds := make(map[uint32]PlaybackKind)
	for _, it := range items {
		if it.Message != nil {
			switch m := it.Message.(type) {
			case PlaybackStartMessage:
				streamKinds[m.StreamID] = m.Kind
				if m.Kind == PlaybackKindReply {
					sum.replyPBStarts = append(sum.replyPBStarts, m)
				}
			case PlaybackEndMessage:
				sum.replyPBEnds[m.PlaybackID] = m
			case CaptionUpdateMessage:
				if m.Speaker == CaptionSpeakerAssistant && m.Text != "" {
					sum.captions = append(sum.captions, m.Text)
				}
			case ReplyCardMessage:
				sum.cardStates = append(sum.cardStates, m.PlaybackState)
			case SessionErrorMessage:
				sum.errCode = m.Code
				sum.errReason = m.SpeechFailedReason
				sum.errStage = m.Stage
				sum.errAttemptID = m.AttemptID
			}
			continue
		}
		if it.Frame != nil {
			switch streamKinds[it.Frame.StreamID] {
			case PlaybackKindReply:
				sum.replyFrames++
			case PlaybackKindCue:
				sum.cueFrames++
			default:
				sum.otherFrames++
			}
		}
	}
	return sum
}

func joinRepoHashR2CardStates(states []CardPlaybackState) string {
	if len(states) == 0 {
		return "none"
	}
	parts := make([]string, len(states))
	for i, st := range states {
		parts[i] = string(st)
	}
	return strings.Join(parts, ",")
}

func countRepoHashR2PlayedAcks(acks []ReplyAckEvent) int {
	n := 0
	for _, a := range acks {
		if a.Action == ReplyAckCompleted {
			n++
		}
	}
	return n
}

func TestVMRepoHashRehearsal3_SessionReplyPlaybackAndManualRetry(t *testing.T) {
	target := r3TraceTarget(t)
	ctx := context.Background()
	for _, tc := range repoHashR3TraceCases() {
		t.Run(tc.id, func(t *testing.T) {
			wantAllow := tc.wantAllow(target)
			prov := newRepoHashR2ScriptedProvider(tc.bareA, tc.bareB)
			sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
				SessionID:          "vs_repo_hash_r2_trace",
				UserID:             "u_alice",
				ConversationID:     "conv_repo_hash_r2_trace",
				CreditWindowFrames: DefaultCreditWindowFrames,
				Clock:              func() time.Time { return time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC) },
			})
			ready, err := sess.HandleHello(ctx, SessionHelloMessage{
				V:            ProtocolVersion,
				Type:         TypeSessionHello,
				ClientKind:   ClientKindWeb,
				Audio:        DefaultAudioFormat(),
				Capabilities: []string{CapabilityPlayRetryV1, CapabilityDiagnosticsV1, CapabilityReplyStateV1},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			_ = sess.DrainOutboundOrdered()

			// Phase 1: Scripted initial reply playback via DeliverDelayedReply.
			msgID := "m_" + tc.id
			if err := sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID:  msgID,
				Sender:     "build-red",
				Project:    "red",
				Summary:    tc.approved,
				FrameCount: 4,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			p1 := collectRepoHashR2SessionOutbound(sess.DrainOutboundOrdered())
			p1Synth := prov.synthCalls.Load()
			p1AcksBefore := countRepoHashR2PlayedAcks(sess.DrainReplyAcks())
			recBefore, _ := sess.Reply(msgID)

			p1AcksAfter := 0
			p1CardAfter := CardPlaybackState("")
			if len(p1.replyPBStarts) == 1 {
				pb := p1.replyPBStarts[0]
				end := p1.replyPBEnds[pb.PlaybackID]
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V:          ProtocolVersion,
					Type:       TypePlaybackAck,
					Epoch:      ready.Epoch,
					Generation: pb.Generation,
					PlaybackID: pb.PlaybackID,
					Seq:        end.LastSentSeq,
					Status:     PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("HandlePlaybackAck(p1): %v", err)
				}
				ackOut := collectRepoHashR2SessionOutbound(sess.DrainOutboundOrdered())
				if len(ackOut.cardStates) > 0 {
					p1CardAfter = ackOut.cardStates[len(ackOut.cardStates)-1]
				}
				p1AcksAfter = countRepoHashR2PlayedAcks(sess.DrainReplyAcks())
			}
			recAfterP1, _ := sess.Reply(msgID)

			t.Logf("TRACEROW target=%s surface=session_playback id=%s cat=%s reply_frames=%d cue_frames=%d pb_starts=%d captions=%d caption_matches_approved=%v card_states=%s card_after_ack=%s err_code=%s err_reason=%s synth_calls=%d played_acks_before=%d played_acks_after=%d completed=%v",
				target, tc.id, tc.category,
				p1.replyFrames, p1.cueFrames, len(p1.replyPBStarts),
				len(p1.captions), len(p1.captions) > 0 && strings.Contains(p1.captions[0], tc.approved),
				joinRepoHashR2CardStates(p1.cardStates), p1CardAfter,
				p1.errCode, p1.errReason,
				p1Synth, p1AcksBefore, p1AcksAfter, recAfterP1.Completed,
			)

			if p1Synth != 1 {
				t.Fatalf("%s (%s): p1 synth_calls=%d, want 1 (zero unintended auto-retry)", tc.id, target, p1Synth)
			}
			if p1AcksBefore != 0 || recBefore.Completed {
				t.Fatalf("%s (%s): early played credit before PlaybackAckCompleted: acks=%d completed=%v", tc.id, target, p1AcksBefore, recBefore.Completed)
			}
			if wantAllow {
				if p1.replyFrames != 4 || len(p1.replyPBStarts) != 1 || len(p1.captions) != 1 || p1AcksAfter != 1 || !recAfterP1.Completed {
					t.Fatalf("%s (%s): expected allow playback (frames=4, starts=1, captions=1, acks=1, completed=true), got frames=%d starts=%d captions=%d acks=%d completed=%v",
						tc.id, target, p1.replyFrames, len(p1.replyPBStarts), len(p1.captions), p1AcksAfter, recAfterP1.Completed)
				}
			} else {
				if p1.replyFrames != 0 || len(p1.replyPBStarts) != 0 || len(p1.captions) != 0 || p1AcksAfter != 0 || recAfterP1.Completed || p1.errCode != ErrCodeSpeechFailed || p1.errReason != string(speech.VerifyMismatch) {
					t.Fatalf("%s (%s): expected blocked playback, got frames=%d starts=%d captions=%d acks=%d completed=%v err=%s/%s",
						tc.id, target, p1.replyFrames, len(p1.replyPBStarts), len(p1.captions), p1AcksAfter, recAfterP1.Completed, p1.errCode, p1.errReason)
				}
			}

			// Phase 2: Manual retry with the same injected transcript (attempt_id=retry-1).
			synthBeforeP2 := prov.synthCalls.Load()
			admitted, err := sess.AdmitCardAction(CardActionMessage{
				V:         ProtocolVersion,
				Type:      TypeCardAction,
				Epoch:     ready.Epoch,
				MessageID: msgID,
				Action:    CardActionSelected,
				AttemptID: "retry-1",
			})
			if err != nil || !admitted {
				t.Fatalf("%s (%s): AdmitCardAction(retry-1): admitted=%v err=%v", tc.id, target, admitted, err)
			}
			sess.RunPendingCardPlay(ctx, nil, nil)
			p2 := collectRepoHashR2SessionOutbound(sess.DrainOutboundOrdered())
			p2SynthDelta := prov.synthCalls.Load() - synthBeforeP2
			p2AcksAfter := 0
			if len(p2.replyPBStarts) == 1 {
				pb := p2.replyPBStarts[0]
				end := p2.replyPBEnds[pb.PlaybackID]
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V:          ProtocolVersion,
					Type:       TypePlaybackAck,
					Epoch:      ready.Epoch,
					Generation: pb.Generation,
					PlaybackID: pb.PlaybackID,
					Seq:        end.LastSentSeq,
					Status:     PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("HandlePlaybackAck(p2): %v", err)
				}
				_ = sess.DrainOutboundOrdered()
				p2AcksAfter = countRepoHashR2PlayedAcks(sess.DrainReplyAcks())
			}
			recAfterP2, _ := sess.Reply(msgID)

			t.Logf("TRACEROW target=%s surface=session_manual_retry id=%s cat=%s attempt=retry-1 reply_frames=%d cue_frames=%d pb_starts=%d captions=%d card_states=%s err_code=%s err_reason=%s err_stage=%s err_attempt=%s synth_delta=%d played_acks=%d completed=%v",
				target, tc.id, tc.category,
				p2.replyFrames, p2.cueFrames, len(p2.replyPBStarts), len(p2.captions),
				joinRepoHashR2CardStates(p2.cardStates),
				p2.errCode, p2.errReason, p2.errStage, p2.errAttemptID,
				p2SynthDelta, p2AcksAfter, recAfterP2.Completed,
			)

			if p2SynthDelta != 1 {
				t.Fatalf("%s (%s): p2 synth_delta=%d, want 1 (zero unintended auto-retry)", tc.id, target, p2SynthDelta)
			}
			if wantAllow {
				if p2.replyFrames != 4 || len(p2.replyPBStarts) != 1 || len(p2.captions) != 1 || p2AcksAfter != 1 || !recAfterP2.Completed {
					t.Fatalf("%s (%s): expected allow manual retry, got frames=%d starts=%d captions=%d acks=%d completed=%v",
						tc.id, target, p2.replyFrames, len(p2.replyPBStarts), len(p2.captions), p2AcksAfter, recAfterP2.Completed)
				}
			} else {
				if p2.replyFrames != 0 || len(p2.replyPBStarts) != 0 || len(p2.captions) != 0 || p2AcksAfter != 0 || recAfterP2.Completed || p2.errCode != ErrCodeSpeechFailed || p2.errReason != string(speech.VerifyMismatch) || p2.errAttemptID != "retry-1" {
					t.Fatalf("%s (%s): expected blocked manual retry, got frames=%d starts=%d captions=%d acks=%d completed=%v err=%s/%s/%s",
						tc.id, target, p2.replyFrames, len(p2.replyPBStarts), len(p2.captions), p2AcksAfter, recAfterP2.Completed, p2.errCode, p2.errReason, p2.errAttemptID)
				}

				// Phase 3 (blocked case only): Manual retry recovery with verbatim transcript (attempt_id=retry-2).
				prov.setVerbatim(true)
				synthBeforeP3 := prov.synthCalls.Load()
				admitted, err := sess.AdmitCardAction(CardActionMessage{
					V:         ProtocolVersion,
					Type:      TypeCardAction,
					Epoch:     ready.Epoch,
					MessageID: msgID,
					Action:    CardActionSelected,
					AttemptID: "retry-2",
				})
				if err != nil || !admitted {
					t.Fatalf("%s (%s): AdmitCardAction(retry-2): admitted=%v err=%v", tc.id, target, admitted, err)
				}
				sess.RunPendingCardPlay(ctx, nil, nil)
				p3 := collectRepoHashR2SessionOutbound(sess.DrainOutboundOrdered())
				p3SynthDelta := prov.synthCalls.Load() - synthBeforeP3
				p3AcksAfter := 0
				if len(p3.replyPBStarts) == 1 {
					pb := p3.replyPBStarts[0]
					end := p3.replyPBEnds[pb.PlaybackID]
					if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V:          ProtocolVersion,
						Type:       TypePlaybackAck,
						Epoch:      ready.Epoch,
						Generation: pb.Generation,
						PlaybackID: pb.PlaybackID,
						Seq:        end.LastSentSeq,
						Status:     PlaybackAckCompleted,
					}); err != nil {
						t.Fatalf("HandlePlaybackAck(p3): %v", err)
					}
					_ = sess.DrainOutboundOrdered()
					p3AcksAfter = countRepoHashR2PlayedAcks(sess.DrainReplyAcks())
				}
				recAfterP3, _ := sess.Reply(msgID)
				t.Logf("TRACEROW target=%s surface=session_manual_retry_recovery id=%s cat=%s attempt=retry-2 reply_frames=%d cue_frames=%d pb_starts=%d captions=%d card_states=%s err_code=%s synth_delta=%d played_acks=%d completed=%v",
					target, tc.id, tc.category,
					p3.replyFrames, p3.cueFrames, len(p3.replyPBStarts), len(p3.captions),
					joinRepoHashR2CardStates(p3.cardStates), p3.errCode, p3SynthDelta, p3AcksAfter, recAfterP3.Completed,
				)
				if p3SynthDelta != 1 || p3.replyFrames != 4 || len(p3.captions) != 1 || p3AcksAfter != 1 || !recAfterP3.Completed {
					t.Fatalf("%s (%s): expected recovery on retry-2, got synth=%d frames=%d captions=%d acks=%d completed=%v",
						tc.id, target, p3SynthDelta, p3.replyFrames, len(p3.captions), p3AcksAfter, recAfterP3.Completed)
				}
			}
		})
	}
}
