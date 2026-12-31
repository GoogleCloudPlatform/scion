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

// Private offline red proof for #12717 F1 over both scripted adapters
// (overlay only; never committed). Planning and read answers are scripted
// through voiceproto.SimProvider; every synthesis (recap TTS, recall answer
// audio) goes through the real gemini / openai adapter against the scripted
// WebSocket mocks in catchup_recap_test.go.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type f1HybridProvider struct {
	*voiceproto.SimProvider
	tts voiceproto.Provider
}

func (p *f1HybridProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	return p.tts.SynthesizeSpeech(ctx, refID, text, format, frameCount)
}

func (p *f1HybridProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	return p.tts.(voiceproto.TranscriptSynthesizer).SynthesizeSpeechWithTranscript(ctx, refID, text, format, frameCount)
}

type f1Recaller struct {
	facts   map[string]recall.Fact
	revoked map[string]bool
	queries []recall.Query
}

func (r *f1Recaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	r.queries = append(r.queries, q)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	if q.SourceRef != nil {
		f, ok := r.facts[q.SourceRef.MessageID]
		if !ok || r.revoked[f.AgentID] || f.AgentID != q.SourceRef.AgentID {
			return recall.Facts{Status: recall.StatusEmpty, AsOf: now}, nil
		}
		return recall.Facts{Status: recall.StatusOK, AsOf: now, Facts: []recall.Fact{f}}, nil
	}
	return recall.Facts{Status: recall.StatusEmpty, AsOf: now}, nil
}

func (r *f1Recaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	for _, f := range facts {
		if r.revoked[f.AgentID] {
			return false, nil
		}
	}
	return true, nil
}

type f1Result struct {
	captions []string
	states   []voiceproto.AnswerSourceState
	starts   []string
	frames   int
	bound    []string
}

func (r f1Result) verified() bool {
	for _, s := range r.states {
		if s == voiceproto.AnswerSourceVerified {
			return true
		}
	}
	return false
}

func f1Drain(t *testing.T, s *voiceproto.Session, epoch uint64, r *f1Result) {
	t.Helper()
	for _, it := range s.DrainOutboundOrdered() {
		if it.Frame != nil {
			r.frames++
			continue
		}
		switch m := it.Message.(type) {
		case voiceproto.CaptionUpdateMessage:
			if m.Speaker == voiceproto.CaptionSpeakerAssistant && strings.TrimSpace(m.Text) != "" {
				r.captions = append(r.captions, m.Text)
			}
		case voiceproto.AnswerSourceMessage:
			r.states = append(r.states, m.State)
		case voiceproto.PlaybackStartMessage:
			r.starts = append(r.starts, fmt.Sprintf("%s(total=%d)", m.Kind, m.TotalFrames))
			_ = s.HandleSessionCancel(voiceproto.SessionCancelMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
				Epoch: epoch, Generation: m.Generation, PlaybackID: m.PlaybackID, Reason: "f1_probe"})
		}
	}
	s.DrainOutboundOrdered()
}

// f1AudioUnavailableText is the spoken-audio withheld notice appended after
// a verified exact quote whose audio cannot be released.
const f1AudioUnavailableText = "Audio unavailable."

// exactAudioWithheld reports whether a verified exact turn kept its quote
// caption but released no audio: no playback.start, no frames and the
// withheld notice as the final caption.
func (r f1Result) exactAudioWithheld() bool {
	return len(r.starts) == 0 && r.frames == 0 && len(r.captions) == 2 && r.captions[1] == f1AudioUnavailableText
}

func TestVM12717F1_BothScriptedAdapters(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const approved = "Ann picked basil for the window. Cam picked thyme for the border. Bob picked mint for the patio."
	mk := func(id, sender, agent, label, body string, mins int) voiceproto.IncomingReply {
		return voiceproto.IncomingReply{MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id, Sender: sender, SenderAgentID: agent,
			Project: "yard", ProjectID: "pr_yard", Summary: body, ParentVerified: true, ParentLabel: label,
			SensitivityChecked: true, CreatedAt: now.Add(-time.Duration(mins) * time.Minute)}
	}
	backlog := []voiceproto.IncomingReply{
		mk("A1", "Ann", "ag_gp", "window", "Basil.", 3),
		mk("A2", "Cam", "ag_cam", "border", "Thyme.", 2),
		mk("B1", "Bob", "ag_bob", "patio", "Mint.", 1),
	}
	quotes := map[string]string{"A1": "Basil for the window.", "A2": "Thyme for the border.", "B1": "Mint for the patio."}
	hello := func(s *voiceproto.Session) uint64 {
		ready, err := s.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
			Audio: voiceproto.DefaultAudioFormat(), SessionID: "vs_f1", Visible: true,
			Capabilities: []string{voiceproto.CapabilityOfferStatusV1, voiceproto.CapabilityCatchupRecapV1, voiceproto.CapabilityRecapPresentAckV1},
		})
		if err != nil {
			t.Fatal(err)
		}
		s.DrainOutboundOrdered()
		return ready.Epoch
	}

	for _, adapter := range []string{"gemini", "openai"} {
		for _, scenario := range []string{"fresh_same_epoch", "reconnect_detail", "reconnect_exact", "revoke_after_detail_exact"} {
			t.Run(adapter+"/"+scenario, func(t *testing.T) {
				var mock *recapAdapterMock
				if adapter == "gemini" {
					mock = newRecapGeminiScriptedMock(t)
				} else {
					mock = newRecapOpenAIScriptedMock(t)
				}
				sim := voiceproto.NewSimProvider()
				prov := &f1HybridProvider{SimProvider: sim, tts: mock.provider}
				rec := &f1Recaller{facts: map[string]recall.Fact{}, revoked: map[string]bool{}}
				for _, r := range backlog {
					rec.facts[r.MessageID] = recall.Fact{Ref: "f-" + r.MessageID, Kind: recall.FactReply, Speaker: r.Sender, Project: "yard",
						QuotedText: quotes[r.MessageID], Verified: true, MessageID: r.MessageID, AgentID: r.SenderAgentID, RecordedAt: now.Add(-time.Hour)}
				}
				answer := func(f recall.Facts) (voiceproto.SpokenResponse, error) {
					if len(f.Facts) == 1 {
						return voiceproto.SpokenResponse{Text: fmt.Sprintf("The %s agent said %s", f.Facts[0].Speaker, f.Facts[0].QuotedText), FrameCount: 3}, nil
					}
					return voiceproto.SpokenResponse{Text: "Not sure.", FrameCount: 3}, nil
				}
				sim.RegisterReadRoute("tell me more", voiceproto.ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}}, Answer: answer})
				sim.RegisterReadRoute("exactly", voiceproto.ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}}, Answer: answer})

				gen := &replyrender.FakeGenerator{Provider: adapter, Model: "test-model", Response: approved}
				s := voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
					SessionID: "vs_f1", Clock: func() time.Time { return now }, FeedCorrelation: true, IdleTimeout: time.Minute,
				})
				s.SetExtSubprotocol(true)
				s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_f1", true)
				s.SetRecall(rec, true)
				s.SetRecallTuning(time.Second, time.Minute, 20)
				s.SetAccessChecker(func(_ context.Context, id string) bool { return !rec.revoked[id] })
				s.BeginTransportConnect()
				epoch := hello(s)

				if err := s.DeliverInitialBacklog(context.Background(), backlog); err != nil {
					t.Fatal(err)
				}
				var recap f1Result
				var recapStart *voiceproto.PlaybackStartMessage
				var recapID string
				for _, it := range s.DrainOutboundOrdered() {
					if it.Frame != nil {
						recap.frames++
						continue
					}
					switch m := it.Message.(type) {
					case voiceproto.CaptionUpdateMessage:
						if m.Speaker == voiceproto.CaptionSpeakerAssistant && strings.TrimSpace(m.Text) != "" {
							recap.captions = append(recap.captions, m.Text)
						}
						if m.RecapID != "" {
							recapID = m.RecapID
						}
					case voiceproto.PlaybackStartMessage:
						recap.starts = append(recap.starts, fmt.Sprintf("%s(total=%d)", m.Kind, m.TotalFrames))
						if m.Kind == voiceproto.PlaybackKindCatchupRecap {
							cp := m
							recapStart = &cp
						}
					}
				}
				if recapStart == nil || recapID == "" {
					t.Fatalf("recap did not start on %s", adapter)
				}
				if err := s.HandleRecapPresented(voiceproto.RecapPresentedMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeRecapPresented, Epoch: epoch,
					RecapID: recapID, PlaybackID: recapStart.PlaybackID, Generation: recapStart.Generation,
				}); err != nil {
					t.Fatalf("HandleRecapPresented: %v", err)
				}
				_ = s.HandleSessionCancel(voiceproto.SessionCancelMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
					Epoch: epoch, Generation: recapStart.Generation, PlaybackID: recapStart.PlaybackID, Reason: "f1_probe"})
				s.DrainOutboundOrdered()
				calls, _ := mock.snapshot()
				t.Logf("recap via %s: playback=%v frames_emitted=%d adapter_calls=%d captions=%q ledger=%v", adapter, recap.starts, recap.frames, calls, recap.captions, s.FocusedAnswerSources())
				if len(recap.starts) == 0 || recap.frames == 0 {
					t.Fatalf("recap did not play through %s adapter", adapter)
				}

				n := 0
				lastCalls := 0
				say := func(text string) f1Result {
					n++
					before := len(rec.queries)
					beforeCalls, _ := mock.snapshot()
					uid := fmt.Sprintf("f1a%d", n)
					if err := s.HandleInputStart(voiceproto.InputStartMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
						UtteranceID: uid, StreamID: uint32(50 + n), Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat()}, "req_"+uid, text); err != nil {
						t.Fatal(err)
					}
					if err := s.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
						UtteranceID: uid, StreamID: uint32(50 + n), Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease}); err != nil {
						t.Fatal(err)
					}
					var r f1Result
					f1Drain(t, s, epoch, &r)
					for _, q := range rec.queries[before:] {
						if q.SourceRef != nil {
							r.bound = append(r.bound, q.SourceRef.MessageID)
						}
					}
					afterCalls, _ := mock.snapshot()
					lastCalls = afterCalls - beforeCalls
					t.Logf("turn %q via %s -> captions=%q states=%v playback=%v frames_emitted=%d adapter_calls=+%d bound=%v ledger=%v",
						text, adapter, r.captions, r.states, r.starts, r.frames, afterCalls-beforeCalls, r.bound, s.FocusedAnswerSources())
					return r
				}
				reconnect := func() {
					s.Disconnect()
					s.BeginTransportConnect()
					epoch = hello(s)
					t.Logf("reconnected epoch=%d ledger=%v", epoch, s.FocusedAnswerSources())
				}

				switch scenario {
				case "fresh_same_epoch":
					// Detail audio: the real openai adapter only speaks a recall
					// answer from audio it cached during its own RespondToRead;
					// with scripted planning it returns ErrSpeechUnavailable
					// without a provider call. Detail frames are asserted on
					// gemini only (HARNESS-LIMIT on openai).
					needFrames := adapter == "gemini"
					d := say("tell me more about the second one")
					if len(d.bound) != 1 || d.bound[0] != "A2" || !d.verified() || (needFrames && d.frames == 0) {
						t.Fatalf("detail: %+v", d)
					}
					if !needFrames {
						t.Logf("HARNESS-LIMIT: openai detail frames=%d (adapter refuses fresh synthesis for a refID it did not mint)", d.frames)
					}
					// Exact audio is cache-only on both adapters. The scripted
					// planner minted the tool-call ID, so neither adapter holds
					// a cached (audio, transcript) pair: the verified quote is
					// captioned and its audio withheld, with no synthesis call.
					x := say("what exactly did it say")
					if len(x.bound) != 1 || x.bound[0] != "A2" || !x.verified() || len(x.captions) == 0 || x.captions[0] != "The Cam agent said "+quotes["A2"] {
						t.Fatalf("exact: %+v", x)
					}
					if !x.exactAudioWithheld() || lastCalls != 0 {
						t.Fatalf("exact cache miss: starts=%v frames=%d captions=%q adapter_calls=%d, want 0 starts, 0 frames, %q and 0 calls",
							x.starts, x.frames, x.captions, lastCalls, f1AudioUnavailableText)
					}
				case "reconnect_detail", "reconnect_exact":
					reconnect()
					if got := s.FocusedAnswerSources(); len(got) != 0 {
						t.Errorf("RED: focus ledger survived reconnect: %v", got)
					}
					utt := "tell me more about the second one"
					if scenario == "reconnect_exact" {
						utt = "what exactly did the second one say"
					}
					r := say(utt)
					if len(r.bound) > 0 || r.verified() {
						t.Errorf("RED: bound %v from prior-epoch recap order; verified=%v frames=%d captions=%q", r.bound, r.verified(), r.frames, r.captions)
					}
				case "revoke_after_detail_exact":
					d := say("tell me more about the second one")
					if len(d.bound) != 1 || d.bound[0] != "A2" || !d.verified() {
						t.Fatalf("detail: %+v", d)
					}
					rec.revoked["ag_cam"] = true
					x := say("what exactly did it say")
					for _, b := range x.bound {
						if b != "A2" {
							t.Errorf("RED: rebound to %s", b)
						}
					}
					all := strings.Join(x.captions, "|")
					if x.verified() || strings.Contains(all, quotes["A2"]) || strings.Contains(all, quotes["B1"]) || strings.Contains(all, "Cam") {
						t.Errorf("RED: leaked/substituted after revocation: %+v", x)
					}
					for _, f := range s.FocusedAnswerSources() {
						if f.AgentID == "ag_cam" {
							t.Errorf("RED: focus retains revoked sender: %v", s.FocusedAnswerSources())
						}
					}
				}
			})
		}
	}
}
