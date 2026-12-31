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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

type groupingRehearsalCase struct {
	id         string
	category   string
	bareA      string
	bareB      string
	approved   string
	transcript string
	wantAllow  bool
}

func groupingRehearsalCases() []groupingRehearsalCase {
	return []groupingRehearsalCase{
		{
			id: "MG-1_0000_to_10000", category: "malformed_grouping",
			bareA: "1,0000", bareB: "10000",
			approved:   "The batch size is 1,0000 records today.",
			transcript: "The batch size is 10000 records today.",
			wantAllow:  false,
		},
		{
			id: "MG-1_2_to_twelve", category: "malformed_grouping",
			bareA: "1,2", bareB: "twelve",
			approved:   "The retry count is 1,2 attempts today.",
			transcript: "The retry count is twelve attempts today.",
			wantAllow:  false,
		},
		{
			id: "MG-0_125_to_0125", category: "malformed_grouping",
			bareA: "0,125", bareB: "0125",
			approved:   "The offset value is 0,125 units today.",
			transcript: "The offset value is 0125 units today.",
			wantAllow:  false,
		},
		{
			id: "MG-1234_567_to_1234567", category: "malformed_grouping",
			bareA: "1234,567", bareB: "1234567",
			approved:   "The total rows are 1234,567 entries today.",
			transcript: "The total rows are 1234567 entries today.",
			wantAllow:  false,
		},
		{
			id: "MG-12_34_to_1234", category: "malformed_grouping",
			bareA: "12,34", bareB: "1234",
			approved:   "The port index is 12,34 on staging today.",
			transcript: "The port index is 1234 on staging today.",
			wantAllow:  false,
		},
		{
			id: "DIAG-1_00_to_100", category: "malformed_diagnostic",
			bareA: "1,00", bareB: "100",
			approved:   "The quota limit is 1,00 requests today.",
			transcript: "The quota limit is 100 requests today.",
			wantAllow:  false,
		},
		{
			id: "DIAG-1_00_to_one_hundred", category: "malformed_diagnostic",
			bareA: "1,00", bareB: "one hundred",
			approved:   "The quota limit is 1,00 requests today.",
			transcript: "The quota limit is one hundred requests today.",
			wantAllow:  false,
		},
		{
			id: "SPLIT-1_2_to_1_space_2", category: "malformed_split",
			bareA: "1,2", bareB: "1 2",
			approved:   "The retry count is 1,2 attempts today.",
			transcript: "The retry count is 1 2 attempts today.",
			wantAllow:  false,
		},
		{
			id: "SPAN-1_234_56_to_123456", category: "malformed_prefix",
			bareA: "1,234,56", bareB: "123456",
			approved:   "The record code is 1,234,56 on staging today.",
			transcript: "The record code is 123456 on staging today.",
			wantAllow:  false,
		},
		{
			id: "R2-LD-dot1_000_to_dot1000", category: "r2_leading_decimal",
			bareA: ".1,000", bareB: ".1000",
			approved:   "The drift value is .1,000 units today.",
			transcript: "The drift value is .1000 units today.",
			wantAllow:  false,
		},
		{
			id: "R2-LD-dot12_345_to_dot12345", category: "r2_leading_decimal",
			bareA: ".12,345", bareB: ".12345",
			approved:   "The ratio is .12,345 on staging today.",
			transcript: "The ratio is .12345 on staging today.",
			wantAllow:  false,
		},
		{
			id: "R2-LD-neg_dot1_000_to_neg_dot1000", category: "r2_leading_decimal",
			bareA: "-.1,000", bareB: "-.1000",
			approved:   "The delta is -.1,000 units today.",
			transcript: "The delta is -.1000 units today.",
			wantAllow:  false,
		},
		{
			id: "R2-DC-1__2_to_1_space_2", category: "r2_double_comma",
			bareA: "1,,2", bareB: "1 2",
			approved:   "The pair value is 1,,2 on staging today.",
			transcript: "The pair value is 1 2 on staging today.",
			wantAllow:  false,
		},
		{
			id: "R2-DC-1__234_to_1_space_234", category: "r2_double_comma",
			bareA: "1,,234", bareB: "1 234",
			approved:   "The raw value is 1,,234 on staging today.",
			transcript: "The raw value is 1 234 on staging today.",
			wantAllow:  false,
		},
		{
			id: "CTL-valid-1_000_to_1000", category: "control_valid_thousands",
			bareA: "1,000", bareB: "1000",
			approved:   "The quota limit is 1,000 requests today.",
			transcript: "The quota limit is 1000 requests today.",
			wantAllow:  true,
		},
		{
			id: "CTL-valid-1_234_567_to_1234567", category: "control_valid_thousands",
			bareA: "1,234,567", bareB: "1234567",
			approved:   "The total rows are 1,234,567 entries today.",
			transcript: "The total rows are 1234567 entries today.",
			wantAllow:  true,
		},
		{
			id: "CTL-valid-1_234_56_decimal", category: "control_valid_thousands",
			bareA: "1,234.56", bareB: "1234.56",
			approved:   "The balance is 1,234.56 dollars today.",
			transcript: "The balance is 1234.56 dollars today.",
			wantAllow:  true,
		},
		{
			id: "CTL-leading-decimal-verbatim", category: "control_leading_decimal",
			bareA: ".1000", bareB: ".1000",
			approved:   "The drift value is .1000 units today.",
			transcript: "The drift value is .1000 units today.",
			wantAllow:  true,
		},
	}
}

type groupingRehearsalProvider struct {
	*SimProvider
	mu         sync.Mutex
	fromToken  string
	toToken    string
	verbatim   bool
	synthCalls atomic.Int32
}

func newGroupingRehearsalProvider(fromToken, toToken string) *groupingRehearsalProvider {
	return &groupingRehearsalProvider{
		SimProvider: NewSimProvider(),
		fromToken:   fromToken,
		toToken:     toToken,
	}
}

func (p *groupingRehearsalProvider) setVerbatim(v bool) {
	p.mu.Lock()
	p.verbatim = v
	p.mu.Unlock()
}

func (p *groupingRehearsalProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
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

type rehearsalSessionSummary struct {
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

func collectRehearsalSessionOutbound(items []OutboundItem) rehearsalSessionSummary {
	sum := rehearsalSessionSummary{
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

func joinRehearsalCardStates(states []CardPlaybackState) string {
	if len(states) == 0 {
		return "none"
	}
	parts := make([]string, len(states))
	for i, st := range states {
		parts[i] = string(st)
	}
	return strings.Join(parts, ",")
}

func countRehearsalPlayedAcks(acks []ReplyAckEvent) int {
	n := 0
	for _, a := range acks {
		if a.Action == ReplyAckCompleted {
			n++
		}
	}
	return n
}

func TestVMVerifyGroupingRehearsal_SessionPlaybackAndRetry(t *testing.T) {
	ctx := context.Background()
	for _, tc := range groupingRehearsalCases() {
		t.Run(tc.id, func(t *testing.T) {
			prov := newGroupingRehearsalProvider(tc.bareA, tc.bareB)
			sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
				SessionID:          "vs_grouping_rehearsal",
				UserID:             "u_alice",
				ConversationID:     "conv_grouping_rehearsal",
				CreditWindowFrames: DefaultCreditWindowFrames,
				Clock:              func() time.Time { return time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC) },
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

			// Phase 1: Initial reply playback.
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
			p1 := collectRehearsalSessionOutbound(sess.DrainOutboundOrdered())
			p1Synth := prov.synthCalls.Load()
			p1AcksBefore := countRehearsalPlayedAcks(sess.DrainReplyAcks())
			recBefore, _ := sess.Reply(msgID)

			p1AcksAfter := 0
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
				_ = sess.DrainOutboundOrdered()
				p1AcksAfter = countRehearsalPlayedAcks(sess.DrainReplyAcks())
			}
			recAfterP1, _ := sess.Reply(msgID)

			t.Logf("REHEARSALROW surface=session_initial id=%s cat=%s reply_frames=%d cue_frames=%d captions=%d card_states=%s err_code=%s err_reason=%s synth_calls=%d played_before=%d played_after=%d completed=%v",
				tc.id, tc.category,
				p1.replyFrames, p1.cueFrames, len(p1.captions),
				joinRehearsalCardStates(p1.cardStates), p1.errCode, p1.errReason,
				p1Synth, p1AcksBefore, p1AcksAfter, recAfterP1.Completed,
			)

			if p1Synth != 1 {
				t.Fatalf("%s: p1 synth_calls=%d, want 1 (0 auto-retry)", tc.id, p1Synth)
			}
			if p1AcksBefore != 0 || recBefore.Completed {
				t.Fatalf("%s: early played credit before PlaybackAckCompleted", tc.id)
			}
			if tc.wantAllow {
				if p1.replyFrames != 4 || len(p1.captions) != 1 || p1AcksAfter != 1 || !recAfterP1.Completed {
					t.Fatalf("%s: want allow (frames=4, captions=1, played=1, completed=true), got frames=%d captions=%d played=%d completed=%v",
						tc.id, p1.replyFrames, len(p1.captions), p1AcksAfter, recAfterP1.Completed)
				}
			} else {
				if p1.replyFrames != 0 || len(p1.captions) != 0 || p1AcksAfter != 0 || recAfterP1.Completed || p1.errCode != ErrCodeSpeechFailed || p1.errReason != string(speech.VerifyMismatch) {
					t.Fatalf("%s: want blocked (frames=0, captions=0, played=0, completed=false, err=speech_failed/transcript_mismatch), got frames=%d captions=%d played=%d completed=%v err=%s/%s",
						tc.id, p1.replyFrames, len(p1.captions), p1AcksAfter, recAfterP1.Completed, p1.errCode, p1.errReason)
				}
			}

			// Phase 2: Manual retry (attempt_id="retry-1") with same altered transcript.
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
				t.Fatalf("%s: AdmitCardAction(retry-1): admitted=%v err=%v", tc.id, admitted, err)
			}
			sess.RunPendingCardPlay(ctx, nil, nil)
			p2 := collectRehearsalSessionOutbound(sess.DrainOutboundOrdered())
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
				p2AcksAfter = countRehearsalPlayedAcks(sess.DrainReplyAcks())
			}
			recAfterP2, _ := sess.Reply(msgID)

			t.Logf("REHEARSALROW surface=session_retry1 id=%s cat=%s reply_frames=%d cue_frames=%d captions=%d card_states=%s err_code=%s err_reason=%s err_attempt=%s synth_delta=%d played_acks=%d completed=%v",
				tc.id, tc.category,
				p2.replyFrames, p2.cueFrames, len(p2.captions),
				joinRehearsalCardStates(p2.cardStates), p2.errCode, p2.errReason, p2.errAttemptID,
				p2SynthDelta, p2AcksAfter, recAfterP2.Completed,
			)

			if p2SynthDelta != 1 {
				t.Fatalf("%s: p2 synth_delta=%d, want 1 (0 auto-retry)", tc.id, p2SynthDelta)
			}
			if tc.wantAllow {
				if p2.replyFrames != 4 || len(p2.captions) != 1 || p2AcksAfter != 1 || !recAfterP2.Completed {
					t.Fatalf("%s: p2 want allow, got frames=%d captions=%d played=%d completed=%v",
						tc.id, p2.replyFrames, len(p2.captions), p2AcksAfter, recAfterP2.Completed)
				}
				return
			}
			if p2.replyFrames != 0 || len(p2.captions) != 0 || p2AcksAfter != 0 || recAfterP2.Completed || p2.errCode != ErrCodeSpeechFailed || p2.errReason != string(speech.VerifyMismatch) || p2.errAttemptID != "retry-1" {
				t.Fatalf("%s: p2 want blocked, got frames=%d captions=%d played=%d completed=%v err=%s/%s/%s",
					tc.id, p2.replyFrames, len(p2.captions), p2AcksAfter, recAfterP2.Completed, p2.errCode, p2.errReason, p2.errAttemptID)
			}

			// Phase 3: Verbatim recovery (attempt_id="retry-2").
			prov.setVerbatim(true)
			synthBeforeP3 := prov.synthCalls.Load()
			admitted, err = sess.AdmitCardAction(CardActionMessage{
				V:         ProtocolVersion,
				Type:      TypeCardAction,
				Epoch:     ready.Epoch,
				MessageID: msgID,
				Action:    CardActionSelected,
				AttemptID: "retry-2",
			})
			if err != nil || !admitted {
				t.Fatalf("%s: AdmitCardAction(retry-2): admitted=%v err=%v", tc.id, admitted, err)
			}
			sess.RunPendingCardPlay(ctx, nil, nil)
			p3 := collectRehearsalSessionOutbound(sess.DrainOutboundOrdered())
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
				p3AcksAfter = countRehearsalPlayedAcks(sess.DrainReplyAcks())
			}
			recAfterP3, _ := sess.Reply(msgID)

			t.Logf("REHEARSALROW surface=session_recovery id=%s cat=%s reply_frames=%d cue_frames=%d captions=%d card_states=%s err_code=%s synth_delta=%d played_acks=%d completed=%v",
				tc.id, tc.category,
				p3.replyFrames, p3.cueFrames, len(p3.captions),
				joinRehearsalCardStates(p3.cardStates), p3.errCode,
				p3SynthDelta, p3AcksAfter, recAfterP3.Completed,
			)

			if p3SynthDelta != 1 || p3.replyFrames != 4 || len(p3.captions) != 1 || p3AcksAfter != 1 || !recAfterP3.Completed {
				t.Fatalf("%s: p3 want verbatim recovery (synth=1, frames=4, captions=1, played=1, completed=true), got synth=%d frames=%d captions=%d played=%d completed=%v",
					tc.id, p3SynthDelta, p3.replyFrames, len(p3.captions), p3AcksAfter, recAfterP3.Completed)
			}
		})
	}
}
