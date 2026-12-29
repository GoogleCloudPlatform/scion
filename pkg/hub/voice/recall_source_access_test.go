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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// sourceStore is a test double for the Hub's exact source-ref read. Like the
// delegate read it answers one ok fact for a live (kind, agent, message)
// record and StatusEmpty for a missing, deleted or unauthorized one.
type sourceStore struct {
	mu        sync.Mutex
	live      map[recall.SourceRef]bool
	reads     []recall.SourceRef
	discovery int
	// override, when set, replaces the answer for a source-ref read.
	override func(ref recall.SourceRef) (recall.Facts, error)
	// senderDenied lists sender agent ids that CheckReplyAccess denies.
	senderDenied map[string]bool
	senderCalls  []string
}

func newSourceStore(refs ...recall.SourceRef) *sourceStore {
	s := &sourceStore{live: map[recall.SourceRef]bool{}, senderDenied: map[string]bool{}}
	for _, r := range refs {
		s.live[r] = true
	}
	return s
}

func (s *sourceStore) delete(ref recall.SourceRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, ref)
}

func (s *sourceStore) read(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q.SourceRef == nil {
		s.discovery++
		return recall.Facts{Status: recall.StatusEmpty}, nil
	}
	ref := *q.SourceRef
	s.reads = append(s.reads, ref)
	if s.override != nil {
		return s.override(ref)
	}
	if !s.live[ref] {
		return recall.Facts{Status: recall.StatusEmpty}, nil
	}
	return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{{
		Ref: "f1", Kind: ref.Kind, MessageID: ref.MessageID, AgentID: ref.AgentID, QuotedText: "body",
	}}}, nil
}

func (s *sourceStore) access(senderAgentID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.senderCalls = append(s.senderCalls, senderAgentID)
	return !s.senderDenied[senderAgentID]
}

func (s *sourceStore) snapshot() (reads []recall.SourceRef, senderCalls []string, discovery int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recall.SourceRef(nil), s.reads...), append([]string(nil), s.senderCalls...), s.discovery
}

func (s *sourceStore) recaller() *sessionRecaller {
	deps := newFakeDeps()
	deps.recallOn = true
	deps.readRecall = s.read
	deps.replyAccess = s.access
	return newSessionRecaller(deps, func() AuthSnapshot { return AuthSnapshot{UserID: "alice"} })
}

func replyCite(agentID, messageID string) recall.Fact {
	return recall.Fact{Kind: recall.FactReply, AgentID: agentID, MessageID: messageID, QuotedText: "body"}
}

func sentCite(agentID, messageID string) recall.Fact {
	return recall.Fact{Kind: recall.FactSent, AgentID: agentID, MessageID: messageID, QuotedText: "body"}
}

func refOf(f recall.Fact) recall.SourceRef {
	return recall.SourceRef{MessageID: f.MessageID, AgentID: f.AgentID, Kind: f.Kind}
}

func TestSessionRecallerCheckAccess_PerSourceReauthorization(t *testing.T) {
	ctx := context.Background()
	a := replyCite("agent-designer", "msg-a")
	b := replyCite("agent-designer", "msg-b")
	sent := sentCite("agent-designer", "msg-sent")

	t.Run("positive_control_all_sources_valid", func(t *testing.T) {
		st := newSourceStore(refOf(a), refOf(b), refOf(sent))
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a, b, sent})
		if err != nil || !ok {
			t.Fatalf("CheckAccess = %v, %v; want true, nil", ok, err)
		}
		reads, senders, discovery := st.snapshot()
		if len(senders) != 1 || senders[0] != "agent-designer" {
			t.Fatalf("sender checks = %q, want one for agent-designer", senders)
		}
		want := []recall.SourceRef{refOf(a), refOf(b), refOf(sent)}
		if len(reads) != len(want) {
			t.Fatalf("source reads = %+v, want %+v", reads, want)
		}
		for i := range want {
			if reads[i] != want[i] {
				t.Fatalf("source read %d = %+v, want %+v", i, reads[i], want[i])
			}
		}
		if discovery != 0 {
			t.Fatalf("discovery reads = %d, want 0", discovery)
		}
	})

	t.Run("one_of_two_sources_from_one_sender_deleted", func(t *testing.T) {
		st := newSourceStore(refOf(a), refOf(b))
		st.delete(refOf(b))
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a, b})
		if err != nil || ok {
			t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
		}
		reads, senders, _ := st.snapshot()
		if len(senders) != 1 || senders[0] != "agent-designer" {
			t.Fatalf("sender checks = %q; sender stays valid and is checked once", senders)
		}
		if len(reads) != 2 || reads[1] != refOf(b) {
			t.Fatalf("source reads = %+v; the deleted source must be re-read", reads)
		}
	})

	t.Run("deleted_source_cited_first_stops_before_other_reads", func(t *testing.T) {
		st := newSourceStore(refOf(a), refOf(b))
		st.delete(refOf(a))
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a, b})
		if err != nil || ok {
			t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
		}
		if reads, _, _ := st.snapshot(); len(reads) != 1 {
			t.Fatalf("source reads = %+v, want stop after the first failure", reads)
		}
	})

	t.Run("duplicate_cite_reads_once_and_kind_is_part_of_key", func(t *testing.T) {
		sameIDSent := sentCite("agent-designer", "msg-a")
		st := newSourceStore(refOf(a), refOf(sameIDSent))
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a, a, sameIDSent})
		if err != nil || !ok {
			t.Fatalf("CheckAccess = %v, %v; want true, nil", ok, err)
		}
		reads, _, _ := st.snapshot()
		if len(reads) != 2 || reads[0] != refOf(a) || reads[1] != refOf(sameIDSent) {
			t.Fatalf("source reads = %+v, want one per (kind, agent, message)", reads)
		}
	})

	t.Run("sender_denied_still_fails_without_source_reads", func(t *testing.T) {
		st := newSourceStore(refOf(a))
		st.senderDenied["agent-designer"] = true
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a})
		if err != nil || ok {
			t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
		}
		if reads, _, _ := st.snapshot(); len(reads) != 0 {
			t.Fatalf("source reads = %+v, want none after a sender denial", reads)
		}
	})

	t.Run("second_sender_denied_with_valid_sources", func(t *testing.T) {
		other := replyCite("agent-builder", "msg-c")
		st := newSourceStore(refOf(a), refOf(other))
		st.senderDenied["agent-builder"] = true
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a, other})
		if err != nil || ok {
			t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
		}
	})

	t.Run("missing_agent_fails_closed", func(t *testing.T) {
		st := newSourceStore()
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{replyCite("", "msg-a")})
		if err != nil || ok {
			t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
		}
	})

	t.Run("read_error_fails_closed_with_error", func(t *testing.T) {
		st := newSourceStore(refOf(a))
		boom := errors.New("store down")
		st.override = func(recall.SourceRef) (recall.Facts, error) { return recall.Facts{}, boom }
		ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a})
		if ok || !errors.Is(err, boom) {
			t.Fatalf("CheckAccess = %v, %v; want false, %v", ok, err, boom)
		}
	})

	mismatches := map[string]func(ref recall.SourceRef) (recall.Facts, error){
		"other_message": func(ref recall.SourceRef) (recall.Facts, error) {
			return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{{Kind: ref.Kind, AgentID: ref.AgentID, MessageID: "msg-newer"}}}, nil
		},
		"other_agent": func(ref recall.SourceRef) (recall.Facts, error) {
			return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{{Kind: ref.Kind, AgentID: "agent-other", MessageID: ref.MessageID}}}, nil
		},
		"other_kind": func(ref recall.SourceRef) (recall.Facts, error) {
			return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{{Kind: recall.FactSent, AgentID: ref.AgentID, MessageID: ref.MessageID}}}, nil
		},
		"two_facts": func(ref recall.SourceRef) (recall.Facts, error) {
			f := recall.Fact{Kind: ref.Kind, AgentID: ref.AgentID, MessageID: ref.MessageID}
			return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{f, f}}, nil
		},
		"not_ok_status_with_fact": func(ref recall.SourceRef) (recall.Facts, error) {
			return recall.Facts{Status: recall.StatusUnavailable, Facts: []recall.Fact{{Kind: ref.Kind, AgentID: ref.AgentID, MessageID: ref.MessageID}}}, nil
		},
		"denied_reads_empty": func(recall.SourceRef) (recall.Facts, error) {
			return recall.Facts{Status: recall.StatusEmpty}, nil
		},
	}
	for name, fn := range mismatches {
		t.Run("mismatch_"+name, func(t *testing.T) {
			st := newSourceStore(refOf(a))
			st.override = fn
			ok, err := st.recaller().CheckAccess(ctx, []recall.Fact{a})
			if err != nil || ok {
				t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
			}
		})
	}

	t.Run("agent_only_and_session_local_facts_check_sender_only", func(t *testing.T) {
		st := newSourceStore()
		facts := []recall.Fact{
			{AgentID: "agent-designer"}, // focus precheck shape
			{Kind: recall.FactSent, AgentID: "agent-designer", RequestID: "req-1", QuotedText: "unknown send"},
			{Kind: recall.FactLifecycle, AgentID: "agent-builder", Lifecycle: &recall.Lifecycle{Phase: "running"}},
		}
		ok, err := st.recaller().CheckAccess(ctx, facts)
		if err != nil || !ok {
			t.Fatalf("CheckAccess = %v, %v; want true, nil", ok, err)
		}
		reads, senders, discovery := st.snapshot()
		if len(reads) != 0 || discovery != 0 {
			t.Fatalf("reads = %+v discovery = %d, want none", reads, discovery)
		}
		if len(senders) != 2 {
			t.Fatalf("sender checks = %q, want two distinct senders", senders)
		}
	})

	t.Run("too_many_sources_fail_closed_without_reads", func(t *testing.T) {
		st := newSourceStore()
		var facts []recall.Fact
		for i := 0; i <= recall.MaxFactRequests*recall.MaxFactLimit; i++ {
			f := replyCite("agent-designer", "msg-"+string(rune('a'+i)))
			st.live[refOf(f)] = true
			facts = append(facts, f)
		}
		ok, err := st.recaller().CheckAccess(ctx, facts)
		if err != nil || ok {
			t.Fatalf("CheckAccess = %v, %v; want false, nil", ok, err)
		}
		if reads, _, _ := st.snapshot(); len(reads) != 0 {
			t.Fatalf("source reads = %d, want 0 past the bound", len(reads))
		}
	})
}

func TestSessionRecallerCheckAccess_InboxSentinelSkipsSourceReads(t *testing.T) {
	ctx := context.Background()
	for _, allow := range []bool{true, false} {
		st := newSourceStore()
		base := newFakeDeps()
		base.recallOn = true
		base.readRecall = st.read
		base.replyAccess = st.access
		deps := &inboxFakeDeps{fakeDeps: base}
		deps.allow.Store(allow)
		r := newSessionRecaller(deps, func() AuthSnapshot { return AuthSnapshot{UserID: "alice"} })
		ok, err := r.CheckAccess(ctx, []recall.Fact{{Kind: recall.FactInbox}})
		if err != nil || ok != allow {
			t.Fatalf("allow=%v: CheckAccess = %v, %v", allow, ok, err)
		}
		reads, senders, discovery := st.snapshot()
		if len(reads) != 0 || len(senders) != 0 || discovery != 0 || deps.predicate.Load() != 1 {
			t.Fatalf("allow=%v: reads=%+v senders=%q discovery=%d predicate=%d", allow, reads, senders, discovery, deps.predicate.Load())
		}
	}
}

// sourceWireConn is a minimal client for the real WebSocket handler.
type sourceWireConn struct {
	t     *testing.T
	conn  *websocket.Conn
	epoch uint64
	src   *voiceproto.AnswerSourceMessage
	caps  []string
	start *voiceproto.PlaybackStartMessage
	bin   int
}

func dialSourceWire(t *testing.T, deps *fakeDeps, mode ProviderMode, answer string, frames int, args recall.ReadArgs) *sourceWireConn {
	t.Helper()
	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute("", voiceproto.ReadScript{
		Args: args,
		Answer: func(recall.Facts) (voiceproto.SpokenResponse, error) {
			return voiceproto.SpokenResponse{Text: answer, FrameCount: frames}, nil
		},
	})
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg := DefaultConfig()
	cfg.ProviderMode = mode
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Recall, SubprotocolV1}}
	conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	return &sourceWireConn{t: t, conn: conn, epoch: ready.Epoch}
}

// turn commits one utterance and reads until its terminal answer.source and
// the following assistant caption. When settle > 0 it then counts playback
// frames until settle elapses; the timed-out connection must not be reused.
func (c *sourceWireConn) turn(utt string, stream uint32, settle time.Duration) {
	c.t.Helper()
	c.src, c.caps, c.start, c.bin = nil, nil, nil, 0
	writeControl(c.t, c.conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: c.epoch,
		UtteranceID: utt, StreamID: stream, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(c.t, c.conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: c.epoch,
		UtteranceID: utt, StreamID: stream, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	settling := false
	for {
		mt, data, err := c.conn.ReadMessage()
		if err != nil {
			if settling {
				return
			}
			c.t.Fatalf("ReadMessage(%s): %v", utt, err)
		}
		if mt == websocket.BinaryMessage {
			c.bin++
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			continue
		}
		switch v := msg.(type) {
		case voiceproto.AnswerSourceMessage:
			if v.State.Terminal() {
				cp := v
				c.src = &cp
			}
		case voiceproto.PlaybackStartMessage:
			cp := v
			c.start = &cp
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker != voiceproto.CaptionSpeakerAssistant {
				continue
			}
			c.caps = append(c.caps, v.Text)
			if c.src != nil && !settling {
				if settle <= 0 {
					return
				}
				settling = true
				_ = c.conn.SetReadDeadline(time.Now().Add(settle))
			}
		}
	}
}

// TestRecallWire_SourceDeletedDuringSynthesisSuppressesAnswer drives the real
// handler and sessionRecaller: the cited source message is deleted after the
// discovery read while its sender stays authorized. The post-synthesis check
// must re-read that message and release nothing from it.
func TestRecallWire_SourceDeletedDuringSynthesisSuppressesAnswer(t *testing.T) {
	const quote = "The rotation key is hunter-two and I rotate it at 3 pm."
	const frames = 20
	for _, tc := range []struct {
		name   string
		delete bool
	}{{"control_source_valid", false}, {"source_deleted_during_synthesis", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			deleted := false
			var senderCalls []string
			deps := newFakeDeps()
			deps.recallOn = true
			deps.replyAccess = func(sid string) bool {
				mu.Lock()
				defer mu.Unlock()
				senderCalls = append(senderCalls, sid)
				return true
			}
			deps.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
				mu.Lock()
				defer mu.Unlock()
				if deleted {
					return recall.Facts{Status: recall.StatusEmpty}, nil
				}
				if q.SourceRef == nil && tc.delete {
					deleted = true // deleted after the discovery read, during synthesis
				}
				return recall.Facts{
					Status: recall.StatusOK,
					AsOf:   time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
					Facts: []recall.Fact{{
						Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
						RecordedAt: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC),
						QuotedText: quote, Mentions: recall.ExtractMentions(quote), Verified: true,
						MessageID: "msg-r2", AgentID: "agent-designer",
					}},
					KnownNames: []string{"designer", "alpha"},
				}, nil
			}
			c := dialSourceWire(t, deps, DefaultConfig().ProviderMode, "The designer said "+quote, frames, recall.ReadArgs{
				Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}},
			})
			c.turn("u_r2", 1, 300*time.Millisecond)

			mu.Lock()
			calls := append([]string(nil), senderCalls...)
			mu.Unlock()
			if len(calls) == 0 || calls[len(calls)-1] != "agent-designer" {
				t.Fatalf("sender check not retained: %q", calls)
			}

			quoted := false
			credited := false
			for _, s := range c.caps {
				quoted = quoted || strings.Contains(s, "hunter-two")
				credited = credited || strings.Contains(strings.ToLower(s), "designer")
			}
			if !tc.delete {
				if c.src == nil || c.src.State != voiceproto.AnswerSourceVerified || len(c.src.Sources) != 1 || !quoted {
					t.Fatalf("control: answer.source=%+v caps=%q", c.src, c.caps)
				}
				if c.start == nil || c.bin != voiceproto.DefaultCreditWindowFrames {
					t.Fatalf("control: playback.start=%+v frames=%d, want %d", c.start, c.bin, voiceproto.DefaultCreditWindowFrames)
				}
				deps.assertDiscoveryThenSourceRecheck(t, "msg-r2", "agent-designer")
				return
			}
			if c.src == nil || c.src.State != voiceproto.AnswerSourceAccessChanged {
				t.Fatalf("answer.source = %+v, want access_changed", c.src)
			}
			if len(c.src.Sources) != 0 || c.src.AskUpdate != nil {
				t.Fatalf("access_changed carried sources or ask_update: %+v", c.src)
			}
			if quoted || credited {
				t.Fatalf("deleted source leaked into captions: %q", c.caps)
			}
			if len(c.caps) != 1 || c.caps[0] != voiceproto.RecallAccessChangedText {
				t.Fatalf("captions = %q, want only %q", c.caps, voiceproto.RecallAccessChangedText)
			}
			if c.start != nil || c.bin != 0 {
				t.Fatalf("frames released for a deleted source: playback.start=%+v frames=%d", c.start, c.bin)
			}
			deps.assertDiscoveryThenSourceRecheck(t, "msg-r2", "agent-designer")
		})
	}
}

// TestRecallWire_FocusedSourceDeletedClearsFocus focuses a durable reply,
// deletes it during the exact answer's synthesis, and checks that the next
// exact turn is no longer bound to it. The control keeps the message and the
// focus binding.
func TestRecallWire_FocusedSourceDeletedClearsFocus(t *testing.T) {
	const quote = "I expect it by three."
	for _, tc := range []struct {
		name   string
		delete bool
	}{{"control_source_kept", false}, {"source_deleted_during_synthesis", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			deleted := false
			sourceReads := 0
			deps := newFakeDeps()
			deps.recallOn = true
			deps.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
				mu.Lock()
				defer mu.Unlock()
				if q.SourceRef == nil || q.SourceRef.MessageID != "msg-9" {
					return recall.Facts{Status: recall.StatusEmpty, AsOf: time.Now().UTC()}, nil
				}
				// Source-ref reads of msg-9: the focus read, the focus action's
				// source check, then the exact turn's bound read. The message is
				// deleted right after that third read, before the post-synthesis
				// source check.
				sourceReads++
				if deleted {
					return recall.Facts{Status: recall.StatusEmpty, AsOf: time.Now().UTC()}, nil
				}
				if tc.delete && sourceReads == 3 {
					deleted = true
				}
				return recall.Facts{
					Status: recall.StatusOK,
					AsOf:   time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
					Facts: []recall.Fact{{
						Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
						RecordedAt: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC),
						QuotedText: quote, Mentions: recall.ExtractMentions(quote), Verified: true,
						MessageID: "msg-9", AgentID: "agent-designer",
					}},
					KnownNames: []string{"designer", "alpha"},
				}, nil
			}
			c := dialSourceWire(t, deps, ProviderModeGemini, "The designer said "+quote, 2, recall.ReadArgs{
				Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}},
			})
			writeControl(t, c.conn, voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: c.epoch, MessageID: "msg-9", Action: voiceproto.CardActionFocus,
			})
			c.turn("u_exact_1", 1, 0)
			quoted := false
			for _, s := range c.caps {
				quoted = quoted || strings.Contains(s, "by three")
			}
			if !tc.delete {
				if c.src == nil || c.src.State != voiceproto.AnswerSourceVerified || !quoted {
					t.Fatalf("control first answer.source = %+v caps=%q, want verified quote", c.src, c.caps)
				}
			} else {
				if c.src == nil || c.src.State != voiceproto.AnswerSourceAccessChanged || len(c.src.Sources) != 0 {
					t.Fatalf("first exact answer.source = %+v, want access_changed without sources", c.src)
				}
				if quoted || len(c.caps) != 1 || c.caps[0] != voiceproto.RecallAccessChangedText {
					t.Fatalf("captions = %q, want only %q", c.caps, voiceproto.RecallAccessChangedText)
				}
			}
			mu.Lock()
			gotReads := sourceReads
			mu.Unlock()
			if gotReads != 4 {
				t.Fatalf("msg-9 source-ref reads = %d, want 4 (focus, focus check, bound read, post-synthesis check)", gotReads)
			}

			deps.mu.Lock()
			before := len(deps.recallQueries)
			deps.mu.Unlock()
			c.turn("u_exact_2", 2, 0)
			deps.mu.Lock()
			qs := append([]recall.Query(nil), deps.recallQueries[before:]...)
			deps.mu.Unlock()
			bound := false
			for _, q := range qs {
				bound = bound || (q.SourceRef != nil && q.SourceRef.MessageID == "msg-9")
			}
			if !tc.delete {
				if !bound {
					t.Fatalf("control: second exact turn not bound to msg-9: queries=%+v", qs)
				}
				return
			}
			if bound {
				t.Fatalf("focus not cleared: second exact turn bound to msg-9: queries=%+v", qs)
			}
			if len(c.caps) != 1 || c.caps[0] != voiceproto.RecallNeedsTargetText {
				t.Fatalf("second exact turn captions = %q, want %q (no focus left)", c.caps, voiceproto.RecallNeedsTargetText)
			}
		})
	}
}
