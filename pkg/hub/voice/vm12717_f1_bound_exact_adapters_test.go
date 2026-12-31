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

// Private offline F1 port over #8233 (overlay only; never committed): the
// F1-bound exact follow-up (a focused source, then an unqualified "what
// exactly did it say") planned and answered by the real scripted Gemini and
// OpenAI adapters, so the adapter mints the tool-call ID and caches the
// (audio, transcript) pair, taken through the real rateLimitedProvider. An
// authorized matching cache hit releases the cached audio once; a mismatched
// transcript or missing audio releases none; no case reaches fresh synthesis
// or a third provider turn. Uses the #8233 limitedExact* scripted upstreams.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// f1BoundRecaller serves the single limitedExact fact and counts bound
// (SourceRef) reads separately from unbound discovery reads.
type f1BoundRecaller struct {
	mu        sync.Mutex
	bound     []string
	discovery int
}

func (r *f1BoundRecaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := recall.Facts{Status: recall.StatusOK, AsOf: time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC), KnownNames: []string{"build-red", "red"}}
	if q.SourceRef != nil {
		r.bound = append(r.bound, q.SourceRef.MessageID)
		// The durable focus read carries only the message ID; a bound turn
		// read also carries the sender agent.
		if q.SourceRef.MessageID != "msg-limited-exact" || (q.SourceRef.AgentID != "" && q.SourceRef.AgentID != "agent-build-red") {
			out.Status = recall.StatusEmpty
			return out, nil
		}
	} else {
		r.discovery++
	}
	out.Facts = []recall.Fact{{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: limitedExactQuote, Verified: true,
		MessageID: "msg-limited-exact", AgentID: "agent-build-red",
	}}
	return out, nil
}

func (r *f1BoundRecaller) CheckAccess(context.Context, []recall.Fact) (bool, error) {
	return true, nil
}

// runF1BoundExactTurn focuses msg-limited-exact with a card action, then
// runs one unqualified exact turn through the limited provider.
func runF1BoundExactTurn(t *testing.T, rl *rateLimitedProvider, rec voiceproto.Recaller) (limitedExactResult, string) {
	t.Helper()
	sess := voiceproto.NewSession(rl, voiceproto.NewSimDispatcher(providertest.Directory()), voiceproto.SessionConfig{
		SessionID: "vs_limited_exact", FeedCorrelation: true,
	})
	sess.SetAutoTurnsAllowed(true)
	sess.SetRecall(rec, true)
	sess.SetRecallTuning(2*time.Second, time.Minute, 20)
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
		Audio: voiceproto.DefaultAudioFormat(), Capabilities: []string{voiceproto.CapabilityAutoTurns},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	if err := sess.HandleFocusCardAction(context.Background(), voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		MessageID: "msg-limited-exact", Action: voiceproto.CardActionFocus,
	}); err != nil {
		t.Fatalf("focus: %v", err)
	}
	focus := fmt.Sprint(sess.FocusedAnswerSources())
	sess.DrainOutbound()
	if err := sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_limited_exact", StreamID: 7, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "r_limited_exact", "What exactly did it say?"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	pcm := providertest.UtteranceAudio(0xE8AC1001, 6)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	for i := 0; i < len(pcm); i += bpf {
		if err := sess.HandleInputFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: 7, Epoch: ready.Epoch, Sequence: uint64(i / bpf), Payload: pcm[i:min(i+bpf, len(pcm))],
		}); err != nil {
			t.Fatalf("HandleInputFrame: %v", err)
		}
	}
	res, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_limited_exact", StreamID: 7, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	if err != nil || res.Outcome != voiceproto.AdmitAdmitted {
		t.Fatalf("AdmitCommit = (%q, %v), want admitted", res.Outcome, err)
	}
	sess.RunQueuedTurns(context.Background(), nil, nil)
	msgs, frames := sess.DrainOutbound()
	r := limitedExactResult{frames: len(frames)}
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			r.state = v.State
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				r.captions = append(r.captions, v.Text)
			}
		case voiceproto.PlaybackStartMessage:
			r.starts++
		}
	}
	return r, focus
}

func TestVM12717F1_BoundExactProductionShaped(t *testing.T) {
	upstreams := []struct {
		name string
		make func(*testing.T) limitedExactUpstream
	}{
		{"gemini", newLimitedExactGemini},
		{"openai", newLimitedExactOpenAI},
	}
	for _, up := range upstreams {
		for _, cache := range []string{"matching_hit", "mismatched_transcript", "missing_audio"} {
			t.Run(up.name+"/"+cache, func(t *testing.T) {
				u := up.make(t)
				switch cache {
				case "mismatched_transcript":
					u.setAnswer("The build-red agent said Deploy finished at 3 PM.")
				case "missing_audio":
					u.setAnswer(limitedExactApproved)
					u.omitAudio()
				default:
					u.setAnswer(limitedExactApproved)
				}
				rec := &f1BoundRecaller{}
				rl := &rateLimitedProvider{inner: u.provider, registry: newLimitedExactRegistry(), userID: "user-exact"}
				r, focus := runF1BoundExactTurn(t, rl, rec)
				rec.mu.Lock()
				bound, discovery := append([]string(nil), rec.bound...), rec.discovery
				rec.mu.Unlock()
				t.Logf("OBSERVED %s/%s focus=%s state=%s starts=%d frames=%d captions=%q bound_reads=%v discovery=%d upstream_synth=%d",
					up.name, cache, focus, r.state, r.starts, r.frames, r.captions, bound, discovery, u.synthCalls())
				if focus != "[{msg-limited-exact agent-build-red reply}]" {
					t.Fatalf("focus precondition = %s", focus)
				}
				// One durable focus read plus one bound turn read; no discovery.
				if discovery != 0 || len(bound) != 2 {
					t.Fatalf("bound reads = %v, discovery reads = %d, want 2 bound reads (focus + turn) and 0 discovery", bound, discovery)
				}
				for _, id := range bound {
					if id != "msg-limited-exact" {
						t.Fatalf("bound read of %s, want only msg-limited-exact", id)
					}
				}
				if n := u.synthCalls(); n != 0 {
					t.Fatalf("upstream fresh synthesis calls = %d, want 0", n)
				}
				requireLimitedBudgetSpent(t, rl) // exactly plan + read answer
				switch cache {
				case "matching_hit":
					if r.state != voiceproto.AnswerSourceVerified || len(r.captions) != 1 || r.captions[0] != limitedExactApproved {
						t.Fatalf("matching hit: state=%s captions=%q, want verified %q", r.state, r.captions, limitedExactApproved)
					}
					if r.starts != 1 || r.frames != 2 {
						t.Fatalf("matching hit: starts=%d frames=%d, want 1 start and 2 cached frames", r.starts, r.frames)
					}
				case "missing_audio":
					// Verified caption, audio withheld.
					if r.state != voiceproto.AnswerSourceVerified || len(r.captions) != 2 || r.captions[0] != limitedExactApproved || r.captions[1] != "Audio unavailable." {
						t.Fatalf("missing audio: state=%s captions=%q, want verified %q then %q", r.state, r.captions, limitedExactApproved, "Audio unavailable.")
					}
					if r.starts != 0 || r.frames != 0 {
						t.Fatalf("missing audio: starts=%d frames=%d, want 0 and 0", r.starts, r.frames)
					}
				case "mismatched_transcript":
					// The scripted adapter reports one string as both the read
					// answer and its output transcript, so a mismatched provider
					// transcript is also a mismatched answer text: the session
					// falls back without quoting, and no audio is released.
					const fallback = "I found a reply from Build-red, but I can't repeat it reliably. The original is linked below."
					if r.state != voiceproto.AnswerSourceUnverifiedFallback || len(r.captions) != 2 || r.captions[0] != fallback || r.captions[1] != "Audio unavailable." {
						t.Fatalf("mismatched: state=%s captions=%q, want unverified_fallback %q then %q", r.state, r.captions, fallback, "Audio unavailable.")
					}
					if r.starts != 0 || r.frames != 0 {
						t.Fatalf("mismatched: starts=%d frames=%d, want 0 and 0", r.starts, r.frames)
					}
					for _, c := range r.captions {
						if strings.Contains(c, limitedExactQuote) || strings.Contains(c, "3 PM") {
							t.Fatalf("mismatched: caption quotes content: %q", r.captions)
						}
					}
				}
			})
		}
	}
}
