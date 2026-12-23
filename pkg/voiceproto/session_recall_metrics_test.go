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
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestSession_RecallFallbackCounters_CategoriesAndContentFree(t *testing.T) {
	const (
		sentinelBody      = "CONFIDENTIAL-TEAL-RIDDLE-BODY-998877"
		sentinelMessageID = "99999999-9999-4999-8999-999999999999"
		sentinelAgentID   = "88888888-8888-4888-8888-888888888888"
		sentinelUserText  = "tell me what the designer said about teal"
	)

	now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)

	runCase := func(t *testing.T, name string, utterance string, rec *fakeRecaller, spokenText string, respErr error, readsPerMin int, turns int, wantReason recall.FallbackReason) {
		t.Helper()
		if utterance == "" {
			utterance = sentinelUserText
		}
		t.Run(name, func(t *testing.T) {
			sim := NewSimProvider()
			sim.RegisterReadRoute(utterance, ReadScript{
				Args: recall.ReadArgs{
					Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}},
				},
				Answer: func(recall.Facts) (SpokenResponse, error) {
					if respErr != nil {
						return SpokenResponse{}, respErr
					}
					return SpokenResponse{Text: spokenText, FrameCount: 2}, nil
				},
			})
			disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
			sess := NewSession(sim, disp, SessionConfig{
				SessionID:       "vs_metrics_" + name,
				FeedCorrelation: true,
				Clock:           func() time.Time { return now },
			})
			sess.SetRecall(rec, true)
			var observed []recall.FallbackReason
			sess.SetRecallFallbackObserver(func(r recall.FallbackReason) {
				observed = append(observed, r)
			})
			if readsPerMin > 0 {
				sess.SetRecallTuning(200*time.Millisecond, time.Hour, readsPerMin)
			} else {
				sess.SetRecallTuning(40*time.Millisecond, time.Hour, 10)
			}

			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			sess.DrainOutbound()

			for i := 0; i < turns; i++ {
				utt := "utt_m_" + string(rune('a'+i))
				if err := sess.HandleInputStart(InputStartMessage{
					V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: utt,
					StreamID: uint32(i + 1), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
				}, "req_"+utt, utterance); err != nil {
					t.Fatalf("HandleInputStart(%d): %v", i, err)
				}
				if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
					V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: utt,
					StreamID: uint32(i + 1), Disposition: InputDispositionCommit, Reason: InputEndRelease,
				}); err != nil {
					var se *ProviderStageError
					if !errors.As(err, &se) || !se.Handled {
						t.Fatalf("HandleInputEnd(%d): %v", i, err)
					}
				}
				sess.DrainOutbound()
			}

			snap := sess.RecallFallbackCounters()
			if snap[wantReason] < 1 {
				t.Fatalf("expected counter %q >= 1, got snapshot %+v (observed=%+v)", wantReason, snap, observed)
			}

			// Structural content-free assertion: every key must be a valid
			// fixed enum and serialized output must never contain message
			// content, IDs, or user text.
			raw, err := json.Marshal(snap)
			if err != nil {
				t.Fatalf("marshal snapshot: %v", err)
			}
			encoded := string(raw)
			for k := range snap {
				if !k.Valid() {
					t.Fatalf("non-enum key %q in RecallFallbackCounters()", k)
				}
			}
			for _, forbidden := range []string{sentinelBody, sentinelMessageID, sentinelAgentID, sentinelUserText, "designer", "alpha"} {
				if strings.Contains(encoded, forbidden) {
					t.Fatalf("RecallFallbackCounters leaked %q in %s", forbidden, encoded)
				}
			}
		})
	}

	replyFact := func(verified bool) recall.Fact {
		return recall.Fact{
			Ref:        "f1",
			Kind:       recall.FactReply,
			Speaker:    "designer",
			Project:    "alpha",
			RecordedAt: now.Add(-10 * time.Minute),
			QuotedText: sentinelBody,
			Heard:      recall.HeardPlayed,
			Verified:   verified,
			MessageID:  sentinelMessageID,
			AgentID:    sentinelAgentID,
		}
	}

	const summaryUtterance = "summarize what the designer said in a nutshell"

	runCase(t, "original_unavailable", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusEmpty, AsOf: now},
		allow: true,
	}, "ignored", nil, 0, 1, recall.FallbackOriginalUnavailable)

	runCase(t, "window_limited", summaryUtterance, &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusEmpty, Notes: []string{recall.WindowLimitedNote}, AsOf: now},
		allow: true,
	}, "ignored", nil, 0, 1, recall.FallbackWindowLimited)

	runCase(t, "ambiguous", "", &fakeRecaller{
		facts: recall.Facts{
			Status: recall.StatusAmbiguous,
			Candidates: []recall.Candidate{
				{Agent: "designer", Project: "alpha"},
				{Agent: "designer", Project: "beta"},
			},
			AsOf: now,
		},
		allow: true,
	}, "ignored", nil, 0, 1, recall.FallbackAmbiguous)

	runCase(t, "needs_target", summaryUtterance, &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusNeedsTarget, AsOf: now},
		allow: true,
	}, "ignored", nil, 0, 1, recall.FallbackNeedsTarget)

	runCase(t, "summary_verification_failed", summaryUtterance, &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(true)}, AsOf: now},
		allow: true,
	}, "The designer finished the whole report already!", nil, 0, 1, recall.FallbackSummaryVerificationFailed)

	runCase(t, "grounding_failed", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(true)}, AsOf: now},
		allow: true,
	}, "The designer paraphrased it.", nil, 0, 1, recall.FallbackGroundingFailed)

	longFact := replyFact(true)
	longFact.QuotedText = strings.Repeat("word ", 100)
	runCase(t, "original_too_long", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{longFact}, AsOf: now},
		allow: true,
	}, "The designer said "+longFact.QuotedText, nil, 0, 1, recall.FallbackOriginalTooLong)

	runCase(t, "missing_parent", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(false)}, AsOf: now},
		allow: true,
	}, "The designer said "+sentinelBody, nil, 0, 1, recall.FallbackMissingParent)

	runCase(t, "revoked_before_emit", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(true)}, AsOf: now},
		allow: false,
	}, "The designer said "+sentinelBody, nil, 0, 1, recall.FallbackAccessDenied)

	runCase(t, "lookup_timeout", "", &fakeRecaller{
		facts:     recall.Facts{Status: recall.StatusOK, AsOf: now},
		readDelay: 150 * time.Millisecond,
		allow:     true,
	}, "ignored", nil, 0, 1, recall.FallbackLookupTimeout)

	runCase(t, "lookup_failed", summaryUtterance, &fakeRecaller{
		readErr: errors.New("store offline"),
		allow:   true,
	}, "ignored", nil, 0, 1, recall.FallbackLookupFailed)

	runCase(t, "provider_error", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(true)}, AsOf: now},
		allow: true,
	}, "", errors.New("upstream error"), 0, 1, recall.FallbackProviderError)

	runCase(t, "rate_limited", "", &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(true)}, AsOf: now},
		allow: true,
	}, "The designer said "+sentinelBody, nil, 1, 2, recall.FallbackRateLimited)

	// Explicitly verify rate_limited does NOT double-count lookup_failed (one reason per turn).
	t.Run("rate_limited_no_double_count", func(t *testing.T) {
		sim := NewSimProvider()
		sim.RegisterReadRoute(sentinelUserText, ReadScript{
			Args: recall.ReadArgs{
				Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}},
			},
			Answer: func(recall.Facts) (SpokenResponse, error) {
				return SpokenResponse{Text: "The designer said " + sentinelBody, FrameCount: 2}, nil
			},
		})
		disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
		sess := NewSession(sim, disp, SessionConfig{
			SessionID:       "vs_metrics_rl_single",
			FeedCorrelation: true,
			Clock:           func() time.Time { return now },
		})
		sess.SetRecall(&fakeRecaller{
			facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{replyFact(true)}, AsOf: now},
			allow: true,
		}, true)
		sess.SetRecallTuning(200*time.Millisecond, time.Hour, 1)
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		sess.DrainOutbound()
		for i := 0; i < 2; i++ {
			utt := "utt_rl_" + string(rune('a'+i))
			if err := sess.HandleInputStart(InputStartMessage{
				V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: utt,
				StreamID: uint32(i + 1), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
			}, "req_"+utt, sentinelUserText); err != nil {
				t.Fatalf("HandleInputStart(%d): %v", i, err)
			}
			if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
				V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: utt,
				StreamID: uint32(i + 1), Disposition: InputDispositionCommit, Reason: InputEndRelease,
			}); err != nil {
				t.Fatalf("HandleInputEnd(%d): %v", i, err)
			}
			sess.DrainOutbound()
		}
		snap := sess.RecallFallbackCounters()
		if snap[recall.FallbackRateLimited] != 1 {
			t.Fatalf("FallbackRateLimited = %d, want 1 (snap=%+v)", snap[recall.FallbackRateLimited], snap)
		}
		if snap[recall.FallbackLookupFailed] != 0 {
			t.Fatalf("FallbackLookupFailed = %d, want 0 on rate-limited turn (snap=%+v)", snap[recall.FallbackLookupFailed], snap)
		}
	})
}
