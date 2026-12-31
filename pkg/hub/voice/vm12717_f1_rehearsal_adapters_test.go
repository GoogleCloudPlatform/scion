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

// Private offline F1 rehearsal additions over both scripted adapters
// (overlay only; never committed): C3 refused focus, fresh-selection
// positives, unavailable positions after revocation, and the fresh list
// order after reconnect. Reuses f1HybridProvider / f1Recaller / f1Drain from
// vm12717_f1_adapters_test.go.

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

type f1rEnv struct {
	t       *testing.T
	adapter string
	mock    *recapAdapterMock
	sim     *voiceproto.SimProvider
	s       *voiceproto.Session
	rec     *f1Recaller
	epoch   uint64
	n       int
}

var f1rQuotes = map[string]string{"A1": "Basil for the window.", "A2": "Thyme for the border.", "B1": "Mint for the patio."}

func newF1rEnv(t *testing.T, adapter string) *f1rEnv {
	t.Helper()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const approved = "Ann picked basil for the window. Cam picked thyme for the border. Bob picked mint for the patio."
	var mock *recapAdapterMock
	if adapter == "gemini" {
		mock = newRecapGeminiScriptedMock(t)
	} else {
		mock = newRecapOpenAIScriptedMock(t)
	}
	sim := voiceproto.NewSimProvider()
	prov := &f1HybridProvider{SimProvider: sim, tts: mock.provider}
	rec := &f1Recaller{facts: map[string]recall.Fact{}, revoked: map[string]bool{}}
	for _, spec := range []struct{ id, sp, ag string }{
		{"A1", "Ann", "ag_gp"},
		{"A2", "Cam", "ag_cam"},
		{"B1", "Bob", "ag_bob"},
	} {
		rec.facts[spec.id] = recall.Fact{Ref: "f-" + spec.id, Kind: recall.FactReply, Speaker: spec.sp, Project: "yard",
			QuotedText: f1rQuotes[spec.id], Verified: true, MessageID: spec.id, AgentID: spec.ag, RecordedAt: now.Add(-time.Hour)}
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
		SessionID: "vs_f1r", Clock: func() time.Time { return now }, FeedCorrelation: true, IdleTimeout: time.Minute,
	})
	s.SetExtSubprotocol(true)
	s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_f1r", true)
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 20)
	s.SetAccessChecker(func(_ context.Context, id string) bool { return !rec.revoked[id] })
	e := &f1rEnv{t: t, adapter: adapter, mock: mock, sim: sim, s: s, rec: rec}
	s.BeginTransportConnect()
	e.hello()
	mk := func(id, sender, agent, label, body string, mins int) voiceproto.IncomingReply {
		return voiceproto.IncomingReply{MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id, Sender: sender, SenderAgentID: agent,
			Project: "yard", ProjectID: "pr_yard", Summary: body, ParentVerified: true, ParentLabel: label,
			SensitivityChecked: true, CreatedAt: now.Add(-time.Duration(mins) * time.Minute)}
	}
	if err := s.DeliverInitialBacklog(context.Background(), []voiceproto.IncomingReply{
		mk("A1", "Ann", "ag_gp", "window", "Basil.", 3),
		mk("A2", "Cam", "ag_cam", "border", "Thyme.", 2),
		mk("B1", "Bob", "ag_bob", "patio", "Mint.", 1),
	}); err != nil {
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
	if recapStart == nil || recapID == "" || recap.frames == 0 {
		t.Fatalf("recap did not play through %s adapter", adapter)
	}
	if err := s.HandleRecapPresented(voiceproto.RecapPresentedMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeRecapPresented, Epoch: e.epoch,
		RecapID: recapID, PlaybackID: recapStart.PlaybackID, Generation: recapStart.Generation,
	}); err != nil {
		t.Fatalf("HandleRecapPresented: %v", err)
	}
	_ = s.HandleSessionCancel(voiceproto.SessionCancelMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
		Epoch: e.epoch, Generation: recapStart.Generation, PlaybackID: recapStart.PlaybackID, Reason: "f1_probe"})
	s.DrainOutboundOrdered()
	t.Logf("recap via %s: playback=%v frames=%d ledger=%v", adapter, recap.starts, recap.frames, s.FocusedAnswerSources())
	return e
}

func (e *f1rEnv) hello() {
	ready, err := e.s.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
		Audio: voiceproto.DefaultAudioFormat(), SessionID: "vs_f1r", Visible: true,
		Capabilities: []string{voiceproto.CapabilityOfferStatusV1, voiceproto.CapabilityCatchupRecapV1, voiceproto.CapabilityRecapPresentAckV1},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.s.DrainOutboundOrdered()
	e.epoch = ready.Epoch
}

func (e *f1rEnv) say(text string) f1Result {
	e.t.Helper()
	e.n++
	before := len(e.rec.queries)
	beforeCalls, _ := e.mock.snapshot()
	uid := fmt.Sprintf("f1r%d", e.n)
	if err := e.s.HandleInputStart(voiceproto.InputStartMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(70 + e.n), Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat()}, "req_"+uid, text); err != nil {
		e.t.Fatal(err)
	}
	if err := e.s.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(70 + e.n), Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease}); err != nil {
		e.t.Fatal(err)
	}
	var r f1Result
	f1Drain(e.t, e.s, e.epoch, &r)
	for _, q := range e.rec.queries[before:] {
		if q.SourceRef != nil {
			r.bound = append(r.bound, q.SourceRef.MessageID)
		}
	}
	afterCalls, _ := e.mock.snapshot()
	e.t.Logf("turn %q via %s -> captions=%q states=%v playback=%v frames=%d adapter_calls=+%d bound=%v ledger=%v",
		text, e.adapter, r.captions, r.states, r.starts, r.frames, afterCalls-beforeCalls, r.bound, e.s.FocusedAnswerSources())
	return r
}

func (e *f1rEnv) card(action voiceproto.CardActionKind, id string) []voiceproto.SessionErrorMessage {
	e.t.Helper()
	msg := voiceproto.CardActionMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: e.epoch, MessageID: id, Action: action}
	var err error
	if action == voiceproto.CardActionFocus {
		err = e.s.HandleFocusCardAction(context.Background(), msg)
	} else {
		err = e.s.HandleCardAction(context.Background(), msg)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	var errs []voiceproto.SessionErrorMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(voiceproto.SessionErrorMessage); ok {
			errs = append(errs, m)
		}
		if m, ok := it.Message.(voiceproto.PlaybackStartMessage); ok {
			_ = e.s.HandleSessionCancel(voiceproto.SessionCancelMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
				Epoch: e.epoch, Generation: m.Generation, PlaybackID: m.PlaybackID, Reason: "f1r"})
		}
	}
	e.s.DrainOutboundOrdered()
	return errs
}

func (r f1Result) quotes(ids ...string) []string {
	all := strings.Join(r.captions, "|")
	var out []string
	for _, id := range ids {
		if strings.Contains(all, f1rQuotes[id]) {
			out = append(out, id)
		}
	}
	return out
}

// requireExactCacheMiss checks a simulator-planned exact turn bound to want.
// Exact audio is cache-only on both adapters and the scripted planner, not
// the adapter, minted the tool-call ID, so no cached (audio, transcript) pair
// exists: the verified quote is captioned, its audio is withheld and the
// adapter is never asked to synthesize.
func (e *f1rEnv) requireExactCacheMiss(r f1Result, calls int, want string) {
	e.t.Helper()
	if len(r.bound) != 1 || r.bound[0] != want || !r.verified() || len(r.quotes(want)) != 1 {
		e.t.Errorf("want %s bound, verified and quoted: %+v", want, r)
		return
	}
	if !r.exactAudioWithheld() || calls != 0 {
		e.t.Errorf("exact cache miss on %s: starts=%v frames=%d captions=%q adapter_calls=%d, want 0 starts, 0 frames, %q and 0 calls",
			e.adapter, r.starts, r.frames, r.captions, calls, f1AudioUnavailableText)
	}
}

func TestVM12717F1R_BothScriptedAdapters(t *testing.T) {
	for _, adapter := range []string{"gemini", "openai"} {
		t.Run(adapter+"/c3_refused_focus_unqualified_exact", func(t *testing.T) {
			e := newF1rEnv(t, adapter)
			e.rec.revoked["ag_gp"] = true
			e.rec.revoked["ag_cam"] = true
			if errs := e.card(voiceproto.CardActionFocus, "A2"); len(errs) == 0 || errs[0].Code != voiceproto.ErrCodeFocusUnavailable {
				t.Fatalf("want focus_unavailable, got %+v", errs)
			}
			beforeCalls, _ := e.mock.snapshot()
			r := e.say("what exactly did it say")
			afterCalls, _ := e.mock.snapshot()
			if len(r.bound) != 0 || r.verified() || len(r.quotes("A1", "A2", "B1")) != 0 || r.frames != 0 {
				t.Errorf("RED: refused focus followed by unqualified exact substituted or spoke: %+v", r)
			}
			if afterCalls != beforeCalls {
				t.Errorf("RED: %d adapter synthesis calls after refused focus (want 0)", afterCalls-beforeCalls)
			}
		})
		t.Run(adapter+"/c3_fresh_selection_after_refusal", func(t *testing.T) {
			e := newF1rEnv(t, adapter)
			e.rec.revoked["ag_gp"] = true
			e.rec.revoked["ag_cam"] = true
			e.card(voiceproto.CardActionFocus, "A2")
			e.card(voiceproto.CardActionFocus, "B1")
			// A fresh explicit focus after the refusal binds and quotes B1.
			r, _, calls := e.sayCounted("what exactly did it say")
			e.requireExactCacheMiss(r, calls, "B1")
		})
		t.Run(adapter+"/unavailable_slot_no_reindex", func(t *testing.T) {
			e := newF1rEnv(t, adapter)
			e.rec.revoked["ag_bob"] = true
			if r := e.say("what exactly did it say"); len(r.bound) != 0 || r.verified() {
				t.Fatalf("setup ambiguous recheck: %+v", r)
			}
			r := e.say("what exactly did the last one say")
			if len(r.bound) != 0 || r.verified() || len(r.quotes("A1", "A2", "B1")) != 0 {
				t.Errorf("RED: last position shifted after revocation: %+v", r)
			}
			// The second position (A2) stays addressable.
			x, _, calls := e.sayCounted("what exactly did the second one say")
			e.requireExactCacheMiss(x, calls, "A2")
		})
		t.Run(adapter+"/reconnect_fresh_list_order", func(t *testing.T) {
			e := newF1rEnv(t, adapter)
			e.s.Disconnect()
			e.s.BeginTransportConnect()
			e.hello()
			if got := e.s.FocusedAnswerSources(); len(got) != 0 {
				t.Errorf("RED: focus survived reconnect: %v", got)
			}
			// A fresh explicit selection in the new epoch is a positive control.
			e.card(voiceproto.CardActionSelected, "B1")
			r, _, calls := e.sayCounted("what exactly did it say")
			e.requireExactCacheMiss(r, calls, "B1")
		})
	}
}
