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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// inboxFakeDeps adds the optional InboxDeps seam to fakeDeps. allow is the
// scripted per-read predicate; reads counts inbox reads that reached the Hub.
type inboxFakeDeps struct {
	*fakeDeps
	allow      atomic.Bool
	predicate  atomic.Int32
	denyAfter  int32 // when > 0, InboxReadAllowed turns false after this many calls
	inboxReads atomic.Int32
}

func (d *inboxFakeDeps) InboxReadAllowed(context.Context, AuthSnapshot) bool {
	n := d.predicate.Add(1)
	if d.denyAfter > 0 && n > d.denyAfter {
		return false
	}
	return d.allow.Load()
}

func seededInboxFacts() recall.Facts {
	ok := func(n int) recall.InboxSource { return recall.InboxSource{State: "ok", Count: n} }
	sum := recall.ProjectInbox(recall.InboxRaw{
		GeneratedAt: time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC), Total: 7,
		Sources: map[string]recall.InboxSource{
			recall.InboxSrcDecisions: ok(2), recall.InboxSrcAgentSecrets: ok(0), recall.InboxSrcAgentExecutions: ok(0),
			recall.InboxSrcWaiting: ok(0), recall.InboxSrcPendingSecrets: ok(0), recall.InboxSrcChat: ok(3),
			recall.InboxSrcReviews: {State: "ok", HasToAddress: true, ToAddress: 1, HasRequested: true, Requested: 1},
		},
	})
	return recall.Facts{Status: recall.StatusOK, AsOf: sum.GeneratedAt, Inbox: &sum}
}

type inboxWire struct {
	ts   *httptest.Server
	deps *inboxFakeDeps
	prov *voiceproto.SimProvider
}

func newInboxWire(t *testing.T, recallOn, inboxOn bool) *inboxWire {
	t.Helper()
	fd := newFakeDeps()
	fd.recallOn = recallOn
	deps := &inboxFakeDeps{fakeDeps: fd}
	deps.allow.Store(inboxOn)
	fd.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
		if len(q.Requests) == 1 && q.Requests[0].Kind == recall.KindInbox {
			deps.inboxReads.Add(1)
			return seededInboxFacts(), nil
		}
		return recall.Facts{Status: recall.StatusUnavailable}, nil
	}
	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute(DefaultSimPrompt, voiceproto.InboxReadScript())
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	return &inboxWire{ts: ts, deps: deps, prov: prov}
}

func (w *inboxWire) connect(t *testing.T, subprotocol string, caps ...string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	d := websocket.Dialer{Subprotocols: []string{subprotocol, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1}}
	conn, _, err := d.Dial(wsURL(w.ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), Capabilities: caps,
	})
	return conn, readControl(t, conn).(voiceproto.SessionReadyMessage)
}

func (w *inboxWire) ask(t *testing.T, conn *websocket.Conn, epoch uint64) []voiceproto.Message {
	t.Helper()
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
		UtteranceID: "u_inbox", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
		UtteranceID: "u_inbox", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	var out []voiceproto.Message
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage after %d messages: %v", len(out), err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		out = append(out, msg)
		if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			return out
		}
	}
}

func answerOf(t *testing.T, msgs []voiceproto.Message) voiceproto.AnswerSourceMessage {
	t.Helper()
	for _, m := range msgs {
		if a, ok := m.(voiceproto.AnswerSourceMessage); ok && a.State.Terminal() {
			return a
		}
	}
	t.Fatalf("no terminal answer.source in %d messages", len(msgs))
	return voiceproto.AnswerSourceMessage{}
}

const inboxSeedSpeech = "Two decisions need you. One review needs your response. You've been asked to review one item. Three unread conversations."

// Legacy recall is OFF (RecallEnabled false); the Inbox is on. The kind works end to end and the
// reply-history kinds stay out.
func TestInboxWire_WorksWithoutLegacyRecall(t *testing.T) {
	w := newInboxWire(t, false, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1)
	if !ready.HasCapability(voiceproto.CapabilityInboxReadV1) || !ready.HasCapability(voiceproto.CapabilityRecall) {
		t.Fatalf("ready capabilities = %v", ready.Capabilities)
	}
	msgs := w.ask(t, conn, ready.Epoch)
	a := answerOf(t, msgs)
	if a.State != voiceproto.AnswerSourceVerified || a.AnswerKind != voiceproto.AnswerKindInbox || a.Inbox == nil || a.Inbox.Total != 7 {
		t.Fatalf("answer.source = %+v", a)
	}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant && c.Text != inboxSeedSpeech {
			t.Fatalf("caption = %q", c.Text)
		}
	}
	if w.deps.inboxReads.Load() != 1 {
		t.Fatalf("inbox reads = %d", w.deps.inboxReads.Load())
	}
}

func TestInboxWire_PerKindGateMatrix(t *testing.T) {
	for name, tc := range map[string]struct {
		recallOn, inboxOn bool
		caps              []string
		subprotocol       string
		wantInboxCap      bool
		wantRecall        bool
	}{
		"inbox only":                  {false, true, []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1}, SubprotocolV1Ext, true, true},
		"both":                        {true, true, []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1}, SubprotocolV1Ext, true, true},
		"legacy only (dashboard off)": {true, false, []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1}, SubprotocolV1Ext, false, true},
		"neither":                     {false, false, []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1}, SubprotocolV1Ext, false, false},
		"old client: no inbox cap":    {true, true, []string{voiceproto.CapabilityRecall}, SubprotocolV1Ext, false, true},
		"inbox cap without recall":    {false, true, []string{voiceproto.CapabilityInboxReadV1}, SubprotocolV1Ext, false, false},
		"recall subprotocol (non-ext) with inbox on": {true, true, []string{voiceproto.CapabilityInboxReadV1}, SubprotocolV1Recall, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newInboxWire(t, tc.recallOn, tc.inboxOn)
			_, ready := w.connect(t, tc.subprotocol, tc.caps...)
			if got := ready.HasCapability(voiceproto.CapabilityInboxReadV1); got != tc.wantInboxCap {
				t.Fatalf("inbox_read_v1 echoed = %v, want %v (capabilities %v)", got, tc.wantInboxCap, ready.Capabilities)
			}
			if tc.subprotocol == SubprotocolV1Ext && ready.HasCapability(voiceproto.CapabilityRecall) != tc.wantRecall {
				t.Fatalf("recall capability granted = %v, want %v (capabilities %v)", !tc.wantRecall, tc.wantRecall, ready.Capabilities)
			}
		})
	}
}

func TestInboxWire_DisabledMidSessionFailsClosedWithoutRead(t *testing.T) {
	w := newInboxWire(t, false, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1)
	// The per-read predicate now denies (dashboard off / revoked credential).
	w.deps.allow.Store(false)
	// The fake Hub read seam follows the real one: a denied predicate returns
	// the fixed unavailable-here result with no counts.
	w.deps.readRecall = func(ctx context.Context, snap AuthSnapshot, _ recall.Query) (recall.Facts, error) {
		if !w.deps.InboxReadAllowed(ctx, snap) {
			return recall.Facts{Status: recall.StatusUnavailable, Reason: "unavailable_here"}, nil
		}
		return seededInboxFacts(), nil
	}
	a := answerOf(t, w.ask(t, conn, ready.Epoch))
	if a.State != voiceproto.AnswerSourceUnavailable || a.Reason != voiceproto.AnswerReasonUnavailableHere || a.Inbox != nil || len(a.Sources) != 0 {
		t.Fatalf("answer.source = %+v", a)
	}
}

// The pre-playback recheck re-runs the whole predicate, not standing only:
// the predicate turns false between the read and playback.
func TestInboxWire_PredicateLostBetweenReadAndPlayback(t *testing.T) {
	w := newInboxWire(t, false, true)
	w.deps.denyAfter = 1 // connect-time check passes; the pre-playback check is the second call
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1)
	if !ready.HasCapability(voiceproto.CapabilityInboxReadV1) {
		t.Fatal("inbox_read_v1 not granted at connect")
	}
	msgs := w.ask(t, conn, ready.Epoch)
	a := answerOf(t, msgs)
	if a.State != voiceproto.AnswerSourceAccessChanged || a.Inbox != nil || len(a.Sources) != 0 {
		t.Fatalf("answer.source = %+v", a)
	}
}

func TestSessionRecaller_CheckAccessInboxSentinel(t *testing.T) {
	fd := newFakeDeps()
	d := &inboxFakeDeps{fakeDeps: fd}
	rc := newSessionRecaller(d, func() AuthSnapshot { return AuthSnapshot{UserID: "alice"} })
	ctx := context.Background()
	sentinel := []recall.Fact{{Kind: recall.FactInbox}}
	d.allow.Store(true)
	if ok, err := rc.CheckAccess(ctx, sentinel); !ok || err != nil {
		t.Fatalf("allowed predicate: ok=%v err=%v", ok, err)
	}
	d.allow.Store(false)
	if ok, _ := rc.CheckAccess(ctx, sentinel); ok {
		t.Fatal("a lost predicate must deny")
	}
	// The sentinel never rides with other facts, and a Deps without the Inbox
	// seam never allows it.
	d.allow.Store(true)
	if ok, _ := rc.CheckAccess(ctx, append(sentinel, recall.Fact{AgentID: "a1"})); ok {
		t.Fatal("sentinel mixed with another fact must deny")
	}
	if ok, _ := newSessionRecaller(fd, func() AuthSnapshot { return AuthSnapshot{} }).CheckAccess(ctx, sentinel); ok {
		t.Fatal("deps without InboxDeps must deny")
	}
}

func TestClassifyProviderErrorCause_ReadDisabledBeforeInvalidResponse(t *testing.T) {
	disabled := &voiceproto.ReadDisabledError{Kind: recall.KindInbox}
	if got := classifyProviderErrorCause(disabled); got != ProviderCauseReadDisabled {
		t.Fatalf("cause = %q", got)
	}
	// Even wrapped together with an invalid response, the specific cause wins.
	if got := classifyProviderErrorCause(errors.Join(voiceproto.ErrInvalidProviderResponse, disabled)); got != ProviderCauseReadDisabled {
		t.Fatalf("joined cause = %q", got)
	}
	if got := classifyProviderErrorCause(voiceproto.ErrInvalidProviderResponse); got != ProviderCauseInvalidResponse {
		t.Fatalf("invalid-response cause = %q", got)
	}
}

type unverifiedInboxSimProvider struct {
	*voiceproto.SimProvider
}

func (unverifiedInboxSimProvider) HasVerifiedSpeechInput() bool { return false }

func (unverifiedInboxSimProvider) PlanUtterance(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	return voiceproto.ProviderPlan{
		ReadCall: &recall.ReadCall{
			ProviderToolCallID: "fc_inbox_audio",
			RequestID:          req.RequestID,
			Args:               recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindInbox}}},
		},
	}, nil
}

func (p unverifiedInboxSimProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, text, err
}

func TestInboxWire_UnverifiedSpeechEmitsGatedAnswerKindInboxAndHonestHelp(t *testing.T) {
	for _, tc := range []struct {
		name               string
		callerCanOpenInbox bool
		wantKind           voiceproto.AnswerKind
		wantHelpPhrase     string
		wantBoundary       string
	}{
		{
			name:               "authorized_caller_gets_AnswerKindInbox_and_open_guidance",
			callerCanOpenInbox: true,
			wantKind:           voiceproto.AnswerKindInbox,
			wantHelpPhrase:     catalog.UnverifiedVoiceInboxOpenPhrase,
			wantBoundary:       catalog.UnverifiedVoiceInboxOpenPhrase + " I can’t approve a decision for you.",
		},
		{
			name:               "unauthorized_caller_gets_AnswerKindRecall_without_open_guidance",
			callerCanOpenInbox: false,
			wantKind:           voiceproto.AnswerKindRecall,
			wantHelpPhrase:     catalog.UnverifiedVoiceInboxLimitationPhrase,
			wantBoundary:       catalog.UnverifiedVoiceInboxLimitationPhrase + " I can’t approve a decision for you.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd := newFakeDeps()
			fd.recallOn = true
			deps := &inboxFakeDeps{fakeDeps: fd}
			deps.allow.Store(true)
			fd.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
				if len(q.Requests) == 1 && q.Requests[0].Kind == recall.KindInbox {
					deps.inboxReads.Add(1)
					return seededInboxFacts(), nil
				}
				return recall.Facts{Status: recall.StatusUnavailable}, nil
			}
			prov := unverifiedInboxSimProvider{SimProvider: voiceproto.NewSimProvider()}
			disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
			facts := catalog.SessionFacts{
				Revision:                       1,
				Provider:                       "gemini",
				RecallEnabled:                  true,
				InboxReadAvailable:             true,
				AuthorizedAgentCount:           1,
				EnforcePreSendGround:           true,
				CallerCanOpenInbox:             tc.callerCanOpenInbox,
				ProviderSupportsRecall:         true,
				ProviderHasVerifiedSpeechInput: false,
				ClientSupportsDraft:            true,
				ClientSupportsRecall:           true,
				ClientSupportsHelpCatalog:      true,
			}
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeGemini
			cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
				sc.CatalogFacts = &facts
				sc.EnforcePreSendGround = true
				return voiceproto.NewSession(prov, disp, sc)
			}
			ts, _ := startTestServer(t, deps, cfg)

			d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1}}
			conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb,
				Audio:      voiceproto.DefaultAudioFormat(),
				Capabilities: []string{
					voiceproto.CapabilityRecall,
					voiceproto.CapabilityInboxReadV1,
					voiceproto.CapabilityDirectAnswers,
					voiceproto.CapabilityDraft,
					voiceproto.CapabilityHelpCatalogV1,
				},
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
			if ready.Help == nil {
				t.Fatal("expected session.ready.help populated")
			}
			for _, it := range ready.Help.Items {
				if it.TaskID == string(catalog.TaskInboxSummary) {
					t.Fatalf("session.ready.help must omit inbox_summary when voice cannot verify Inbox: %+v", it)
				}
			}
			if ready.Help.Boundary != tc.wantBoundary {
				t.Fatalf("session.ready.help.boundary = %q, want %q", ready.Help.Boundary, tc.wantBoundary)
			}

			snap := catalog.Resolve(facts)
			helpPos := catalog.RenderSpokenHelp(snap, false)
			if !strings.Contains(helpPos, tc.wantHelpPhrase) {
				t.Fatalf("positive spoken help %q missing %q", helpPos, tc.wantHelpPhrase)
			}
			if strings.Contains(helpPos, "Try asking: What needs my attention?") {
				t.Fatalf("positive spoken help %q must not suggest voice Inbox prompt", helpPos)
			}
			if strings.Contains(strings.ToLower(helpPos), "type") {
				t.Fatalf("positive spoken help %q must not suggest typing", helpPos)
			}
			helpNeg := catalog.RenderSpokenHelp(snap, true)
			if helpNeg != tc.wantBoundary {
				t.Fatalf("negative spoken help = %q, want %q", helpNeg, tc.wantBoundary)
			}

			writeControl(t, conn, voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
				UtteranceID: "u_unverified_inbox", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
			})
			writeControl(t, conn, voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
				UtteranceID: "u_unverified_inbox", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
			})
			var msgs []voiceproto.Message
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			for {
				mt, data, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("ReadMessage after %d messages: %v", len(msgs), err)
				}
				if mt != websocket.TextMessage {
					continue
				}
				msg, err := voiceproto.UnmarshalMessage(data)
				if err != nil {
					t.Fatalf("UnmarshalMessage: %v", err)
				}
				msgs = append(msgs, msg)
				if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
					if c.Text != voiceproto.InboxUnverifiedRequestText {
						t.Fatalf("caption = %q, want %q", c.Text, voiceproto.InboxUnverifiedRequestText)
					}
					break
				}
			}
			a := answerOf(t, msgs)
			if a.State != voiceproto.AnswerSourceAmbiguous || a.AnswerKind != tc.wantKind || a.Inbox != nil || len(a.Sources) != 0 {
				t.Fatalf("answer.source = %+v, want state=%q kind=%q without payload", a, voiceproto.AnswerSourceAmbiguous, tc.wantKind)
			}
			if err := a.Validate(); err != nil {
				t.Fatalf("answer.source invalid: %v", err)
			}
			if deps.inboxReads.Load() != 0 {
				t.Fatalf("inbox reads = %d, want 0", deps.inboxReads.Load())
			}
		})
	}
}
