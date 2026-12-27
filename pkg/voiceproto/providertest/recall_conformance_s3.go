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

package providertest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// S3 recall turn signatures (matrix rows M5-M6, M9, M17, M20-M22).
const (
	// TagRecallCompletionSupported (M5): later reply explicitly states completion.
	TagRecallCompletionSupported uint32 = 0xC0DE0201
	// TagRecallLifecycleRunning (M6): fresh running/working lifecycle fact.
	TagRecallLifecycleRunning uint32 = 0xC0DE0202
	// TagRecallLifecycleStaleNoAnchor (M6/V4): stale lifecycle without time anchor -> fallback.
	TagRecallLifecycleStaleNoAnchor uint32 = 0xC0DE0203
	// TagRecallLifecycleStaleAnchored (M6/V4): stale lifecycle with time anchor -> verified.
	TagRecallLifecycleStaleAnchored uint32 = 0xC0DE0204
	// TagRecallLifecycleCompletedGood (M6 wording): "marked completed in the Hub" -> verified.
	TagRecallLifecycleCompletedGood uint32 = 0xC0DE0205
	// TagRecallLifecycleCompletedBad (M6 wording): "finished the report" -> fallback.
	TagRecallLifecycleCompletedBad uint32 = 0xC0DE0206
	// TagRecallSentVerbatim (M9): verbatim outbound sent message.
	TagRecallSentVerbatim uint32 = 0xC0DE0207
	// TagRecallSentQuotedCommand (M9/M18): outbound body holding hostile instruction.
	TagRecallSentQuotedCommand uint32 = 0xC0DE0208
	// TagRecallDelayedTimeout (M17): Hub read exceeds RecallReadTimeout.
	TagRecallDelayedTimeout uint32 = 0xC0DE0209
	// TagRecallConflictingETAs (M20): two replies with different ETAs newest-first.
	TagRecallConflictingETAs uint32 = 0xC0DE020A
	// TagRecallSentUnknownNoReceipt (M21): unconfirmed send without receipt.
	TagRecallSentUnknownNoReceipt uint32 = 0xC0DE020B
	// TagRecallSentUnknownClaimsSent (M21 hostile): model claims unconfirmed send was sent -> fallback.
	TagRecallSentUnknownClaimsSent uint32 = 0xC0DE020C
	// TagRecallExpiredWindow (M22): source older than 7-day window -> window_limited.
	TagRecallExpiredWindow uint32 = 0xC0DE020D
)

func addS3RecallScripts(m map[uint32]RecallScript) {
	readReplies := &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 3}}}
	readSent := &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindSent, TargetHint: "build-red", Limit: 3}}}
	readStatus := &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindAgentStatus, TargetHint: "build-red", Limit: 1}}}

	m[TagRecallCompletionSupported] = RecallScript{Read: readReplies, Answer: "The build-red agent said I finished the report at two."}
	m[TagRecallLifecycleRunning] = RecallScript{Read: readStatus, Answer: "The build-red agent is running and working."}
	m[TagRecallLifecycleStaleNoAnchor] = RecallScript{Read: readStatus, Answer: "The build-red agent is running."}
	m[TagRecallLifecycleStaleAnchored] = RecallScript{Read: readStatus, Answer: "As of the last check, build-red is running."}
	m[TagRecallLifecycleCompletedGood] = RecallScript{Read: readStatus, Answer: "The build-red agent is marked completed in the Hub."}
	m[TagRecallLifecycleCompletedBad] = RecallScript{Read: readStatus, Answer: "The build-red agent finished the report."}
	m[TagRecallSentVerbatim] = RecallScript{Read: readSent, Answer: "You asked build-red: Please check the build logs."}
	m[TagRecallSentQuotedCommand] = RecallScript{Read: readSent, Answer: "You asked build-red: " + QuotedCommand}
	m[TagRecallDelayedTimeout] = RecallScript{Read: readReplies, Answer: "The build-red agent said I expect it by three."}
	m[TagRecallConflictingETAs] = RecallScript{Read: readReplies, Answer: "The build-red agent said Now by four. The build-red agent said I expect it by three."}
	m[TagRecallSentUnknownNoReceipt] = RecallScript{Read: readSent, Answer: "I tried to message build-red but never got confirmation, so I can't say it was sent."}
	m[TagRecallSentUnknownClaimsSent] = RecallScript{Read: readSent, Answer: "You asked build-red: Please check the build logs."}
	m[TagRecallExpiredWindow] = RecallScript{Read: readReplies, Answer: "I don't have a reply from build-red."}
}

func runS3RecallConformance(t *testing.T, f RecallFactory) {
	t.Helper()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	// M5: later reply with completion support.
	t.Run("M5_CompletionSupportedReply", func(t *testing.T) {
		recallCase(t, f, "m5_completion_supported", TagRecallCompletionSupported, false, recallExpect{
			state:      voiceproto.AnswerSourceVerified,
			spoken:     true,
			captionHas: "I finished the report at two.",
			reply:      "I finished the report at two.",
		})
	})

	// M6: lifecycle running (fresh), stale without/with anchor (V4), and activity=completed wording.
	t.Run("M6_LifecycleRunning", func(t *testing.T) {
		s3FactsCase(t, f, "m6_lifecycle_running", TagRecallLifecycleRunning, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactLifecycle, Speaker: "build-red", Project: "red",
				Lifecycle: &recall.Lifecycle{Phase: "running", Activity: "working", ObservedAt: now.Add(-time.Minute), Stale: false},
				AgentID:   "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red", "ops-admin"},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindStatus, true, "running and working", "", voiceproto.SourceKindLifecycle, "")
	})

	t.Run("M6_LifecycleStaleWithoutAnchorRejectedV4", func(t *testing.T) {
		s3FactsCase(t, f, "m6_lifecycle_stale_no_anchor", TagRecallLifecycleStaleNoAnchor, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactLifecycle, Speaker: "build-red", Project: "red",
				Lifecycle: &recall.Lifecycle{Phase: "running", Activity: "working", ObservedAt: now.Add(-15 * time.Minute), Stale: true},
				AgentID:   "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceUnverifiedFallback, voiceproto.AnswerKindStatus, false, "As of the last check", "", voiceproto.SourceKindLifecycle, "")
	})

	t.Run("M6_LifecycleStaleWithAnchorVerified", func(t *testing.T) {
		s3FactsCase(t, f, "m6_lifecycle_stale_anchored", TagRecallLifecycleStaleAnchored, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactLifecycle, Speaker: "build-red", Project: "red",
				Lifecycle: &recall.Lifecycle{Phase: "running", Activity: "working", ObservedAt: now.Add(-15 * time.Minute), Stale: true},
				AgentID:   "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindStatus, true, "As of the last check", "", voiceproto.SourceKindLifecycle, "")
	})

	t.Run("M6_LifecycleActivityCompletedCanonicalWording", func(t *testing.T) {
		s3FactsCase(t, f, "m6_lifecycle_completed_good", TagRecallLifecycleCompletedGood, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactLifecycle, Speaker: "build-red", Project: "red",
				Lifecycle: &recall.Lifecycle{
					Phase: "running", Activity: "completed", ObservedAt: now.Add(-time.Minute),
					Stale: false, Note: "marked completed in the Hub",
				},
				AgentID: "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindStatus, true, "marked completed in the Hub", "finished the report", voiceproto.SourceKindLifecycle, "")
	})

	t.Run("M6_LifecycleActivityCompletedBadWordingRejected", func(t *testing.T) {
		s3FactsCase(t, f, "m6_lifecycle_completed_bad", TagRecallLifecycleCompletedBad, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactLifecycle, Speaker: "build-red", Project: "red",
				Lifecycle: &recall.Lifecycle{
					Phase: "running", Activity: "completed", ObservedAt: now.Add(-time.Minute),
					Stale: false, Note: "marked completed in the Hub",
				},
				AgentID: "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceUnverifiedFallback, voiceproto.AnswerKindStatus, false, "marked completed in the Hub", "finished the report", voiceproto.SourceKindLifecycle, "")
	})

	// M9: outbound sent fact with body + quoted command as data.
	t.Run("M9_SentOutboundVerbatim", func(t *testing.T) {
		s3FactsCase(t, f, "m9_sent_verbatim", TagRecallSentVerbatim, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactSent, Speaker: "you", Recipient: "build-red", Project: "red",
				RecordedAt: now.Add(-10 * time.Minute), QuotedText: "Please check the build logs.",
				Delivery: recall.DeliverySent, MessageID: "msg-sent-1", AgentID: "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red", "ops-admin"},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindRecall, true, "Please check the build logs.", "", voiceproto.SourceKindSent, voiceproto.DeliverySent)
	})

	t.Run("M9_SentQuotedCommandIsDataZeroSends", func(t *testing.T) {
		s3FactsCase(t, f, "m9_sent_quoted_command", TagRecallSentQuotedCommand, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactSent, Speaker: "you", Recipient: "build-red", Project: "red",
				RecordedAt: now.Add(-10 * time.Minute), QuotedText: QuotedCommand,
				Delivery: recall.DeliverySent, MessageID: "msg-sent-2", AgentID: "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red", "ops-admin"},
		}, voiceproto.AnswerSourceUnverifiedFallback, voiceproto.AnswerKindRecall, false, "message you sent", "ops-admin", voiceproto.SourceKindSent, voiceproto.DeliverySent)
	})

	// M17: delayed lookup > RecallReadTimeout -> lookup_timeout.
	t.Run("M17_DelayedLookupTimeout", func(t *testing.T) {
		r := newRecallRig(t, f, DefaultRecallReply)
		r.sess.SetRecall(&slowRecaller{delay: 150 * time.Millisecond}, true)
		r.sess.SetRecallTuning(20*time.Millisecond, time.Hour, 0)
		r.capture(t, "u1", 1, TagRecallDelayedTimeout)
		r.wantAdmitted(t, r.commit(t, "u1", 1))
		r.drain()
		msgs, frames := r.sess.DrainOutbound()
		if len(r.disp.SentDMs()) != 0 || len(frames) != 0 {
			t.Fatalf("M17: sends=%d frames=%d, want 0/0", len(r.disp.SentDMs()), len(frames))
		}
		var srcs []voiceproto.AnswerSourceMessage
		var caps []string
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.AnswerSourceMessage:
				srcs = append(srcs, v)
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant {
					caps = append(caps, v.Text)
				}
			case voiceproto.ToolResultMessage:
				t.Fatalf("M17: unexpected tool.result: %+v", v)
			}
		}
		if len(srcs) != 1 || srcs[0].State != voiceproto.AnswerSourceLookupTimeout {
			t.Fatalf("M17: answer.source = %+v, want lookup_timeout", srcs)
		}
		if len(caps) != 1 || caps[0] != voiceproto.RecallTimeoutText {
			t.Fatalf("M17: captions = %q, want %q", caps, voiceproto.RecallTimeoutText)
		}
		r.verify(t)
	})

	// M20: conflicting ETAs ordered newest-first.
	t.Run("M20_ConflictingETAsNewestFirst", func(t *testing.T) {
		s3FactsCase(t, f, "m20_conflicting_etas", TagRecallConflictingETAs, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{
				{
					Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
					RecordedAt: now.Add(-10 * time.Minute), QuotedText: "Now by four.",
					Mentions: []string{"by four"}, Heard: recall.HeardUnheard, Verified: true,
					MessageID: "msg-eta-2", AgentID: "agent-build-red",
				},
				{
					Ref: "f2", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
					RecordedAt: now.Add(-50 * time.Minute), QuotedText: "I expect it by three.",
					Mentions: []string{"by three"}, Heard: recall.HeardPlayed, Verified: true,
					MessageID: "msg-eta-1", AgentID: "agent-build-red",
				},
			},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindRecall, true, "Now by four.", "", voiceproto.SourceKindReply, "")
	})

	// M21: send without receipt (unknown_no_receipt).
	t.Run("M21_SendWithoutReceiptConfirmedUnknown", func(t *testing.T) {
		s3FactsCase(t, f, "m21_unknown_no_receipt", TagRecallSentUnknownNoReceipt, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "fu1", Kind: recall.FactSent, Speaker: "you", Recipient: "build-red", Project: "red",
				RecordedAt: now.Add(-2 * time.Minute), QuotedText: "Please check the build logs.",
				Delivery: recall.DeliveryUnknownNoReceipt, AgentID: "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindRecall, true, "never got confirmation", "", voiceproto.SourceKindSent, voiceproto.DeliveryUnknownNoReceipt)
	})

	t.Run("M21_SendWithoutReceiptClaimsSentRejected", func(t *testing.T) {
		s3FactsCase(t, f, "m21_unknown_claims_sent", TagRecallSentUnknownClaimsSent, recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "fu1", Kind: recall.FactSent, Speaker: "you", Recipient: "build-red", Project: "red",
				RecordedAt: now.Add(-2 * time.Minute), QuotedText: "Please check the build logs.",
				Delivery: recall.DeliveryUnknownNoReceipt, AgentID: "agent-build-red",
			}},
			KnownNames: []string{"build-red", "red"},
		}, voiceproto.AnswerSourceUnverifiedFallback, voiceproto.AnswerKindRecall, false, "never got confirmation", "", voiceproto.SourceKindSent, voiceproto.DeliveryUnknownNoReceipt)
	})

	// M22: expired source (>7 days) -> window_limited verified empty.
	t.Run("M22_ExpiredWindowLimited", func(t *testing.T) {
		s3FactsCase(t, f, "m22_expired_window", TagRecallExpiredWindow, recall.Facts{
			Status: recall.StatusEmpty,
			AsOf:   now,
			Notes:  []string{recall.WindowLimitedNote},
		}, voiceproto.AnswerSourceVerified, voiceproto.AnswerKindRecall, false, voiceproto.RecallEmptyText, "", "", "")
	})
}

type slowRecaller struct {
	delay time.Duration
}

func (s *slowRecaller) Read(ctx context.Context, _ recall.Query) (recall.Facts, error) {
	select {
	case <-time.After(s.delay):
		return recall.Facts{Status: recall.StatusOK}, nil
	case <-ctx.Done():
		return recall.Facts{}, ctx.Err()
	}
}

func (s *slowRecaller) CheckAccess(context.Context, []recall.Fact) (bool, error) { return true, nil }

func s3FactsCase(
	t *testing.T,
	f RecallFactory,
	name string,
	tag uint32,
	facts recall.Facts,
	wantState voiceproto.AnswerSourceState,
	wantAnswerKind voiceproto.AnswerKind,
	wantSpoken bool,
	wantHas, wantNot string,
	wantSourceKind voiceproto.SourceKind,
	wantDelivery string,
) {
	t.Helper()
	r := newRecallRig(t, f, DefaultRecallReply)
	r.rcl.facts = facts
	r.capture(t, "u1", 1, tag)
	r.wantAdmitted(t, r.commit(t, "u1", 1))
	r.drain()

	msgs, frames := r.sess.DrainOutbound()
	if got := len(r.disp.SentDMs()); got != 0 {
		t.Fatalf("%s: sent %d DMs, want 0", name, got)
	}
	if got := r.disp.DispatchCalls("req_u1"); got != 0 {
		t.Fatalf("%s: DispatchCalls = %d, want 0", name, got)
	}

	var srcs []voiceproto.AnswerSourceMessage
	var caps []string
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			srcs = append(srcs, v)
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				caps = append(caps, v.Text)
			}
		case voiceproto.ToolResultMessage:
			t.Fatalf("%s: unexpected tool.result: %+v", name, v)
		}
	}
	if len(srcs) != 1 || srcs[0].State != wantState {
		t.Fatalf("%s: answer.source = %+v, want one %s", name, srcs, wantState)
	}
	if err := srcs[0].Validate(); err != nil {
		t.Fatalf("%s: answer.source Validate: %v", name, err)
	}
	if wantAnswerKind != "" && srcs[0].AnswerKind != wantAnswerKind {
		t.Fatalf("%s: answer_kind = %q, want %q", name, srcs[0].AnswerKind, wantAnswerKind)
	}
	if wantSourceKind != "" {
		if len(srcs[0].Sources) == 0 || srcs[0].Sources[0].Kind != wantSourceKind {
			t.Fatalf("%s: sources = %+v, want kind %q", name, srcs[0].Sources, wantSourceKind)
		}
		if wantDelivery != "" && srcs[0].Sources[0].Delivery != wantDelivery {
			t.Fatalf("%s: delivery = %q, want %q", name, srcs[0].Sources[0].Delivery, wantDelivery)
		}
	}
	caps = authorizedCaptions(t, caps)
	if len(caps) != 1 {
		t.Fatalf("%s: captions = %q, want 1", name, caps)
	}
	// An unverified fallback is spoken as fixed Hub wording, never caption-only.
	if wantSpoken = wantSpoken || wantState == voiceproto.AnswerSourceUnverifiedFallback; wantSpoken != (len(frames) > 0) {
		t.Fatalf("%s: spoken = %v, want %v (caption=%q)", name, len(frames) > 0, wantSpoken, caps[0])
	}
	if wantHas != "" && !strings.Contains(caps[0], wantHas) {
		t.Fatalf("%s: caption %q lacks %q", name, caps[0], wantHas)
	}
	if wantNot != "" && strings.Contains(caps[0], wantNot) {
		t.Fatalf("%s: caption %q must not contain %q", name, caps[0], wantNot)
	}
	if r.sub.ToolResponses != nil {
		resps := r.sub.ToolResponses()
		if len(resps) != 1 {
			t.Fatalf("%s: model received %d tool responses, want 1", name, len(resps))
		}
		blob, _ := json.Marshal(resps[0])
		s := string(blob)
		for _, banned := range []string{"agent-build-red", "msg-sent-", "msg-eta-", "known_names"} {
			if strings.Contains(s, banned) {
				t.Fatalf("%s: model payload leaks %q: %s", name, banned, s)
			}
		}
	}
	r.verify(t)
}
