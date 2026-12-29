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
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type rehearsalGatedProvider struct {
	*SimProvider
	holdMsgID    string
	entered      chan struct{}
	release      chan struct{}
	once         sync.Once
	synthCalls   atomic.Int32
	transcriptOK bool
}

func newRehearsalGatedProvider(holdMsgID string, transcriptOK bool) *rehearsalGatedProvider {
	return &rehearsalGatedProvider{
		SimProvider:  NewSimProvider(),
		holdMsgID:    holdMsgID,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
		transcriptOK: transcriptOK,
	}
}

func (p *rehearsalGatedProvider) waitBarrier(ctx context.Context, refID string) error {
	if refID != p.holdMsgID {
		return nil
	}
	p.synthCalls.Add(1)
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *rehearsalGatedProvider) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, error) {
	if err := p.waitBarrier(ctx, refID); err != nil {
		return nil, err
	}
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
}

func (p *rehearsalGatedProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, f, n)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

type stalledLinkedRecapRenderer struct {
	inner   *replyrender.Renderer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *stalledLinkedRecapRenderer) Render(ctx context.Context, userID string, req replyrender.Request) replyrender.Result {
	return r.inner.Render(ctx, userID, req)
}

func (r *stalledLinkedRecapRenderer) RenderLinkedRecap(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult {
	r.once.Do(func() { close(r.entered) })
	select {
	case <-r.release:
	case <-ctx.Done():
		return replyrender.LinkedRecapResult{Outcome: replyrender.OutcomeFallbackProviderErr}
	}
	return r.inner.RenderLinkedRecap(ctx, userID, req)
}

func TestRehearsal12607_AdmitDelayedReply_IdempotentOnceOnly(t *testing.T) {
	ctx := context.Background()
	prov := newRehearsalGatedProvider("msg-once", true)
	close(prov.release)

	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_once"})
	if _, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	reply := IncomingReply{
		MessageID:     "msg-once",
		Sender:        "build-alpha",
		SenderAgentID: "agent-alpha",
		Project:       "alpha",
		Summary:       "Build passed.",
		FrameCount:    2,
	}

	admitted1, err := sess.AdmitDelayedReply(reply)
	if err != nil || !admitted1 {
		t.Fatalf("first AdmitDelayedReply = (%v, %v), want (true, nil)", admitted1, err)
	}
	admitted2, err := sess.AdmitDelayedReply(reply)
	if err != nil || admitted2 {
		t.Fatalf("duplicate AdmitDelayedReply = (%v, %v), want (false, nil)", admitted2, err)
	}

	msgs, _ := sess.DrainOutbound()
	cards := 0
	for _, m := range msgs {
		if m.MessageType() == TypeReplyCard {
			cards++
		}
	}
	if cards != 1 {
		t.Fatalf("initial reply.card count = %d, want 1", cards)
	}

	sess.RunPendingReplyPlay(ctx, nil, nil)
	if got := prov.synthCalls.Load(); got != 1 {
		t.Fatalf("synthCalls = %d, want 1", got)
	}
	// Redelivery after playback started is also a no-op.
	admitted3, err := sess.AdmitDelayedReply(reply)
	if err != nil || admitted3 {
		t.Fatalf("post-play AdmitDelayedReply = (%v, %v), want (false, nil)", admitted3, err)
	}
}

func TestRehearsal12607_PlayReply_RevalidatesBeforeFrames(t *testing.T) {
	for _, tc := range []string{
		"access_revoked_during_stalled_synth",
		"playback_gate_denied_during_stalled_synth",
		"silence_mute_during_stalled_synth",
		"stop_cancel_during_stalled_synth",
		"epoch_change_during_stalled_synth",
	} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			prov := newRehearsalGatedProvider("msg-reval", true)
			defer func() {
				select {
				case <-prov.release:
				default:
					close(prov.release)
				}
			}()

			sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_reval_" + tc})
			var accessOK atomic.Bool
			accessOK.Store(true)
			sess.SetAccessChecker(func(_ context.Context, _ string) bool {
				return accessOK.Load()
			})
			var gateOK atomic.Bool
			gateOK.Store(true)
			sess.SetPlaybackGate(func(_ context.Context) bool {
				return gateOK.Load()
			})

			ready, err := sess.HandleHello(ctx, SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			_, _ = sess.DrainOutbound()

			admitted, err := sess.AdmitDelayedReply(IncomingReply{
				MessageID:     "msg-reval",
				Sender:        "build-alpha",
				SenderAgentID: "agent-alpha",
				Project:       "alpha",
				Summary:       "Sensitive status.",
				FrameCount:    2,
			})
			if err != nil || !admitted {
				t.Fatalf("AdmitDelayedReply = (%v, %v), want (true, nil)", admitted, err)
			}
			_, _ = sess.DrainOutbound()

			done := make(chan struct{})
			go func() {
				defer close(done)
				sess.RunPendingReplyPlay(ctx, nil, nil)
			}()

			select {
			case <-prov.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("synthesis never entered barrier")
			}

			switch tc {
			case "access_revoked_during_stalled_synth":
				accessOK.Store(false)
			case "playback_gate_denied_during_stalled_synth":
				gateOK.Store(false)
			case "silence_mute_during_stalled_synth":
				if err := sess.HandleSilence(SessionSilenceMessage{
					V: ProtocolVersion, Type: TypeSessionSilence, Epoch: ready.Epoch, Scope: SilenceScopeAllPending,
				}); err != nil {
					t.Fatalf("HandleSilence: %v", err)
				}
			case "stop_cancel_during_stalled_synth":
				if err := sess.HandleSessionCancel(SessionCancelMessage{
					V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
				}); err != nil {
					t.Fatalf("HandleSessionCancel: %v", err)
				}
			case "epoch_change_during_stalled_synth":
				if _, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, SessionID: ready.SessionID,
					ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				}); err != nil {
					t.Fatalf("reconnect HandleHello: %v", err)
				}
				_, _ = sess.DrainOutbound()
			}

			close(prov.release)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("RunPendingReplyPlay did not return after release")
			}

			msgs, frames := sess.DrainOutbound()
			if len(frames) != 0 {
				t.Fatalf("%s: emitted %d audio frames, want 0", tc, len(frames))
			}
			for _, m := range msgs {
				if m.MessageType() == TypePlaybackStart {
					t.Fatalf("%s: emitted unexpected playback.start: %#v", tc, m)
				}
			}
		})
	}
}

func TestRehearsal12607_DelayedFailingGate_DoesNotMutateReconnectedEpoch(t *testing.T) {
	ctx := context.Background()
	prov := newRehearsalGatedProvider("msg-reconn", true)
	close(prov.release)

	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_delayed_gate"})
	ready1, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello epoch 1: %v", err)
	}
	_, _ = sess.DrainOutbound()

	admitted, err := sess.AdmitDelayedReply(IncomingReply{
		MessageID:     "msg-reconn",
		Sender:        "build-alpha",
		SenderAgentID: "agent-alpha",
		Project:       "alpha",
		Summary:       "Build finished.",
		FrameCount:    2,
	})
	if err != nil || !admitted {
		t.Fatalf("AdmitDelayedReply = (%v, %v), want (true, nil)", admitted, err)
	}
	_, _ = sess.DrainOutbound()

	gateEntered := make(chan struct{})
	gateRelease := make(chan struct{})
	var oldOnResultCalls atomic.Int32
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		sess.RunPendingReplyPlay(ctx, func(_ context.Context, _ *PendingReplyPlay) error {
			close(gateEntered)
			<-gateRelease
			return errors.New("delayed gate failure")
		}, func(_ *PendingReplyPlay, _ error) {
			oldOnResultCalls.Add(1)
		})
	}()

	select {
	case <-gateEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed gate never entered")
	}

	// Reconnect on the same session ID, advancing the epoch before the old gate returns.
	ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, SessionID: ready1.SessionID,
		ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello epoch 2: %v", err)
	}
	if ready2.Epoch <= ready1.Epoch {
		t.Fatalf("epoch did not advance: %d <= %d", ready2.Epoch, ready1.Epoch)
	}
	_, _ = sess.DrainOutbound()

	// Release the old epoch's failing gate and wait for the superseded runner to exit.
	close(gateRelease)
	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatal("superseded runner did not exit")
	}

	if got := oldOnResultCalls.Load(); got != 0 {
		t.Fatalf("superseded worker invoked onResult %d times, want 0", got)
	}

	// The same-ID card must NOT have been mutated to AwaitExplicitSelection by the
	// superseded epoch's gate error, so the new epoch's runner still plays it.
	var newOnResultCalls atomic.Int32
	sess.RunPendingReplyPlay(ctx, func(_ context.Context, p *PendingReplyPlay) error {
		if p.Epoch != ready2.Epoch {
			t.Errorf("new runner saw epoch %d, want %d", p.Epoch, ready2.Epoch)
		}
		return nil
	}, func(_ *PendingReplyPlay, _ error) {
		newOnResultCalls.Add(1)
	})

	if got := newOnResultCalls.Load(); got != 1 {
		t.Fatalf("new runner onResult calls = %d, want 1", got)
	}
	msgs, frames := sess.DrainOutbound()
	if len(frames) == 0 {
		t.Fatal("new epoch emitted 0 audio frames, want > 0")
	}
	foundStart := false
	for _, m := range msgs {
		if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && pb.Epoch == ready2.Epoch {
			foundStart = true
		}
	}
	if !foundStart {
		t.Fatalf("new epoch did not emit playback.start for msg-reconn; msgs=%#v", msgs)
	}
}

func TestRehearsal12607_DeliverInitialBacklog_FlushesCardsBeforeSynth(t *testing.T) {
	ctx := context.Background()
	prov := newRehearsalGatedProvider("msg-bl-1", true)
	defer func() {
		select {
		case <-prov.release:
		default:
			close(prov.release)
		}
	}()

	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_backlog_flush"})
	if _, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityCatchupRecapV1},
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	var mu sync.Mutex
	seenCards := map[string]bool{}
	unreg := sess.SetOnOutboundReady(func() {
		msgs, _ := sess.DrainOutbound()
		mu.Lock()
		defer mu.Unlock()
		for _, m := range msgs {
			if c, ok := m.(ReplyCardMessage); ok {
				seenCards[c.MessageID] = true
			}
		}
	})
	defer unreg()

	done := make(chan error, 1)
	go func() {
		done <- sess.DeliverInitialBacklog(ctx, []IncomingReply{
			{MessageID: "msg-bl-1", Sender: "build-alpha", SenderAgentID: "agent-alpha", Project: "alpha", Summary: "Backlog one.", FrameCount: 2, ParentVerified: true},
			{MessageID: "msg-bl-2", Sender: "build-beta", SenderAgentID: "agent-beta", Project: "alpha", Summary: "Backlog two.", FrameCount: 2, ParentVerified: false},
		})
	}()

	select {
	case <-prov.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("backlog synthesis never entered barrier")
	}

	mu.Lock()
	got1, got2 := seenCards["msg-bl-1"], seenCards["msg-bl-2"]
	mu.Unlock()
	if !got1 || !got2 {
		t.Fatalf("before synth release: seenCards={msg-bl-1:%v, msg-bl-2:%v}, want both true", got1, got2)
	}

	close(prov.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DeliverInitialBacklog did not return after release")
	}
}

func TestRehearsal12607_DeliverInitialBacklog_AbortsSinglePlayOnEpochChangeDuringAccessCheck(t *testing.T) {
	ctx := context.Background()
	prov := newRehearsalGatedProvider("msg-bl-epoch", true)
	close(prov.release)

	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_backlog_epoch"})
	ready1, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityCatchupRecapV1},
	})
	if err != nil {
		t.Fatalf("HandleHello 1: %v", err)
	}
	_, _ = sess.DrainOutbound()

	checkEntered := make(chan struct{})
	checkRelease := make(chan struct{})
	sess.SetAccessChecker(func(_ context.Context, _ string) bool {
		close(checkEntered)
		<-checkRelease
		return true
	})

	done := make(chan error, 1)
	go func() {
		done <- sess.DeliverInitialBacklog(ctx, []IncomingReply{
			{
				MessageID: "msg-bl-epoch", Sender: "build-alpha", SenderAgentID: "agent-alpha",
				Project: "alpha", Summary: "Single backlog.", FrameCount: 2, ParentVerified: true,
			},
		})
	}()

	select {
	case <-checkEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("access checker never entered")
	}

	// Reconnect on the same session ID, advancing the epoch while access check is unlocked.
	ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, SessionID: ready1.SessionID,
		ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Capabilities: []string{CapabilityCatchupRecapV1},
	})
	if err != nil {
		t.Fatalf("HandleHello 2: %v", err)
	}
	if ready2.Epoch <= ready1.Epoch {
		t.Fatalf("epoch did not advance: %d <= %d", ready2.Epoch, ready1.Epoch)
	}
	_, _ = sess.DrainOutbound()

	close(checkRelease)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DeliverInitialBacklog did not return after release")
	}

	msgs, frames := sess.DrainOutbound()
	if len(frames) != 0 {
		t.Fatalf("stale-epoch DeliverInitialBacklog emitted %d frames, want 0", len(frames))
	}
	for _, m := range msgs {
		if m.MessageType() == TypePlaybackStart {
			t.Fatalf("stale-epoch DeliverInitialBacklog emitted unexpected playback.start: %#v", m)
		}
	}
	if got := prov.synthCalls.Load(); got != 0 {
		t.Fatalf("synthCalls = %d, want 0", got)
	}
}

func TestRehearsal12607_DeliverInitialBacklog_SingleStopFlushAccessStaleAndPositive(t *testing.T) {
	ctx := context.Background()

	for _, mode := range []string{
		"stop_during_pre_synth_flush",
		"stop_during_access_check",
		"stale_epoch_cancel_during_access_check",
		"stale_generation_cancel_during_access_check",
		"unrelated_playback_cancel_during_access_check",
		"reconnect_during_access_check",
		"positive_no_stop",
	} {
		t.Run(mode, func(t *testing.T) {
			prov := newRehearsalGatedProvider("msg-bl-single", true)
			close(prov.release)

			sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_bl_single_" + mode})
			ready1, err := sess.HandleHello(ctx, SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
				Audio:        DefaultAudioFormat(),
				Capabilities: []string{CapabilityCatchupRecapV1},
			})
			if err != nil {
				t.Fatalf("HandleHello 1: %v", err)
			}
			// Advance to epoch 2 so ready1.Epoch is a valid non-zero stale epoch.
			ready, err := sess.HandleHello(ctx, SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, SessionID: ready1.SessionID,
				ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				Capabilities: []string{CapabilityCatchupRecapV1},
			})
			if err != nil {
				t.Fatalf("HandleHello 2: %v", err)
			}
			_, _ = sess.DrainOutbound()

			if mode == "stale_generation_cancel_during_access_check" {
				// Complete an earlier reply so s.generation >= 2.
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "msg-bl-prev", Sender: "build-prev", SenderAgentID: "agent-prev",
					Project: "alpha", Summary: "Earlier reply.", FrameCount: 1,
				}); err != nil {
					t.Fatalf("DeliverDelayedReply prev: %v", err)
				}
				msgs, _ := sess.DrainOutbound()
				for _, m := range msgs {
					if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
						if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
							V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
							PlaybackID: pb.PlaybackID, Generation: pb.Generation,
							Seq: 0, Status: PlaybackAckCompleted,
						}); err != nil {
							t.Fatalf("HandlePlaybackAck prev: %v", err)
						}
					}
				}
				_, _ = sess.DrainOutbound()
			}

			if mode == "stop_during_pre_synth_flush" {
				var flushOnce sync.Once
				unreg := sess.SetOnOutboundReady(func() {
					_, _ = sess.DrainOutbound()
					flushOnce.Do(func() {
						if err := sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
						}); err != nil {
							t.Errorf("HandleSessionCancel during flush: %v", err)
						}
					})
				})
				defer unreg()
			}

			var checkOnce sync.Once
			sess.SetAccessChecker(func(_ context.Context, _ string) bool {
				checkOnce.Do(func() {
					switch mode {
					case "stop_during_access_check":
						if err := sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
						}); err != nil {
							t.Errorf("HandleSessionCancel during access check: %v", err)
						}
					case "stale_epoch_cancel_during_access_check":
						if err := sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready1.Epoch, Generation: 1, Reason: "stale_epoch",
						}); err == nil {
							t.Error("expected stale_epoch cancel to return error")
						}
					case "stale_generation_cancel_during_access_check":
						_ = sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "stale_gen",
						})
					case "unrelated_playback_cancel_during_access_check":
						_ = sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1,
							PlaybackID: "pb_unrelated", Reason: "unrelated_pb",
						})
					case "reconnect_during_access_check":
						if _, err := sess.HandleHello(ctx, SessionHelloMessage{
							V: ProtocolVersion, Type: TypeSessionHello, SessionID: ready.SessionID,
							ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
							Capabilities: []string{CapabilityCatchupRecapV1},
						}); err != nil {
							t.Errorf("reconnect HandleHello: %v", err)
						}
						_, _ = sess.DrainOutbound()
					}
				})
				return true
			})

			if err := sess.DeliverInitialBacklog(ctx, []IncomingReply{
				{
					MessageID: "msg-bl-single", Sender: "build-alpha", SenderAgentID: "agent-alpha",
					Project: "alpha", Summary: "Single backlog reply.", FrameCount: 2, ParentVerified: true,
				},
			}); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}

			msgs, frames := sess.DrainOutbound()
			starts := 0
			for _, m := range msgs {
				if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
					starts++
				}
			}

			switch mode {
			case "stop_during_pre_synth_flush", "stop_during_access_check":
				if starts != 0 || len(frames) != 0 || prov.synthCalls.Load() != 0 {
					t.Fatalf("%s: emitted starts=%d frames=%d synth=%d, want 0/0/0", mode, starts, len(frames), prov.synthCalls.Load())
				}
				// Card remains preserved and explicitly playable.
				if err := sess.HandleCardAction(ctx, CardActionMessage{
					V: ProtocolVersion, Type: TypeCardAction, Epoch: ready.Epoch,
					MessageID: "msg-bl-single", Action: CardActionSelected,
				}); err != nil {
					t.Fatalf("%s: explicit Play failed: %v", mode, err)
				}
				playMsgs, playFrames := sess.DrainOutbound()
				foundPlay := false
				for _, m := range playMsgs {
					if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && len(pb.MessageIDs) == 1 && pb.MessageIDs[0] == "msg-bl-single" {
						foundPlay = true
					}
				}
				if !foundPlay || len(playFrames) == 0 {
					t.Fatalf("%s: explicit Play did not emit audio (foundPlay=%v frames=%d)", mode, foundPlay, len(playFrames))
				}
			case "reconnect_during_access_check":
				if starts != 0 || len(frames) != 0 || prov.synthCalls.Load() != 0 {
					t.Fatalf("%s: emitted starts=%d frames=%d synth=%d, want 0/0/0", mode, starts, len(frames), prov.synthCalls.Load())
				}
			default:
				if starts != 1 || len(frames) == 0 {
					t.Fatalf("%s: expected normal single-backlog playback, got starts=%d frames=%d", mode, starts, len(frames))
				}
			}
		})
	}
}

func TestRehearsal12607_DeliverInitialBacklog_FlushesCardsBeforeStalledLinkedRecap(t *testing.T) {
	ctx := context.Background()
	prov := newRehearsalGatedProvider("unused", true)
	close(prov.release)

	approved := "The garden planner picked basil for the window and mint for the patio."
	realRenderer := replyrender.NewRenderer(replyrender.Config{
		Generator: &replyrender.FakeGenerator{Response: approved},
	})
	renderer := &stalledLinkedRecapRenderer{
		inner:   realRenderer,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer func() {
		select {
		case <-renderer.release:
		default:
			close(renderer.release)
		}
	}()

	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_backlog_linked_flush"})
	sess.SetReplyRenderer(renderer, "user-1", true)
	if _, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityCatchupRecapV1, CapabilityReplyRendererV1},
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	var mu sync.Mutex
	seenCards := map[string]bool{}
	var playbackStarts int
	unreg := sess.SetOnOutboundReady(func() {
		msgs, _ := sess.DrainOutbound()
		mu.Lock()
		defer mu.Unlock()
		for _, m := range msgs {
			if c, ok := m.(ReplyCardMessage); ok {
				seenCards[c.MessageID] = true
			}
		}
	})
	defer unreg()

	batch := linkedGardenBacklog(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))[:2]
	done := make(chan error, 1)
	go func() {
		done <- sess.DeliverInitialBacklog(ctx, batch)
	}()

	select {
	case <-renderer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("RenderLinkedRecap never entered barrier")
	}

	mu.Lock()
	got1, got2 := seenCards[batch[0].MessageID], seenCards[batch[1].MessageID]
	mu.Unlock()
	if !got1 || !got2 {
		t.Fatalf("before RenderLinkedRecap release: seenCards={%s:%v, %s:%v}, want both true", batch[0].MessageID, got1, batch[1].MessageID, got2)
	}

	close(renderer.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DeliverInitialBacklog did not return after RenderLinkedRecap release")
	}

	msgs, frames := sess.DrainOutbound()
	for _, m := range msgs {
		if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
			playbackStarts++
		}
	}
	if playbackStarts != 1 || len(frames) == 0 {
		t.Fatalf("after RenderLinkedRecap release: recap playbackStarts=%d frames=%d, want 1 and >0", playbackStarts, len(frames))
	}
}

func TestRehearsal12607_StopDuringPendingAndGates_FencesAutoPlayAndPreservesExplicitPlay(t *testing.T) {
	ctx := context.Background()

	assertZeroAudio := func(t *testing.T, sess *Session, label string) {
		t.Helper()
		starts, frames := 0, 0
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				frames++
			}
			if _, ok := it.Message.(PlaybackStartMessage); ok {
				starts++
			}
		}
		if starts != 0 || frames != 0 {
			t.Fatalf("%s: emitted %d playback.start and %d frames, want 0 and 0", label, starts, frames)
		}
	}

	assertExplicitPlayWorks := func(t *testing.T, sess *Session, epoch uint64, msgID string) {
		t.Helper()
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
			MessageID: msgID, Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("explicit HandleCardAction(selected) for %s: %v", msgID, err)
		}
		msgs, frames := sess.DrainOutbound()
		foundStart := false
		for _, m := range msgs {
			if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && len(pb.MessageIDs) == 1 && pb.MessageIDs[0] == msgID {
				foundStart = true
			}
		}
		if !foundStart || len(frames) == 0 {
			t.Fatalf("explicit Play for %s: foundStart=%v frames=%d, want true and >0", msgID, foundStart, len(frames))
		}
	}

	t.Run("stop_during_pending_admission", func(t *testing.T) {
		prov := newRehearsalGatedProvider("msg-stop-pending", true)
		close(prov.release)
		sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_stop_pending"})
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		_, _ = sess.DrainOutbound()

		admitted, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-stop-pending", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Pending reply.", FrameCount: 2,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitDelayedReply = (%v, %v), want (true, nil)", admitted, err)
		}
		_, _ = sess.DrainOutbound()

		if err := sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
		}); err != nil {
			t.Fatalf("HandleSessionCancel: %v", err)
		}

		// Draining the worker must emit zero playback starts/frames and must not re-promote.
		sess.RunPendingReplyPlay(ctx, nil, nil)
		sess.RunPendingReplyPlay(ctx, nil, nil)
		assertZeroAudio(t, sess, "stop_during_pending_admission")
		if got := prov.synthCalls.Load(); got != 0 {
			t.Fatalf("synthCalls = %d, want 0", got)
		}

		// Card remains preserved and explicit Play still works.
		assertExplicitPlayWorks(t, sess, ready.Epoch, "msg-stop-pending")
	})

	t.Run("stop_during_exec_gate", func(t *testing.T) {
		prov := newRehearsalGatedProvider("msg-stop-execgate", true)
		close(prov.release)
		sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_stop_execgate"})
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		_, _ = sess.DrainOutbound()

		admitted, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-stop-execgate", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Build finished.", FrameCount: 2,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitDelayedReply = (%v, %v), want (true, nil)", admitted, err)
		}
		// Queue a second reply behind it to confirm Stop also prevents immediate auto-promotion.
		if _, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-stop-queued", Sender: "build-beta", SenderAgentID: "agent-beta",
			Project: "alpha", Summary: "Second reply.", FrameCount: 2,
		}); err != nil {
			t.Fatalf("AdmitDelayedReply queued: %v", err)
		}
		_, _ = sess.DrainOutbound()

		var onResultCalls atomic.Int32
		sess.RunPendingReplyPlay(ctx, func(_ context.Context, _ *PendingReplyPlay) error {
			if err := sess.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
			}); err != nil {
				t.Fatalf("HandleSessionCancel: %v", err)
			}
			return nil
		}, func(_ *PendingReplyPlay, _ error) {
			onResultCalls.Add(1)
		})

		assertZeroAudio(t, sess, "stop_during_exec_gate")
		if got := onResultCalls.Load(); got != 0 {
			t.Fatalf("onResultCalls = %d, want 0 after Stop", got)
		}
		if got := prov.synthCalls.Load(); got != 0 {
			t.Fatalf("synthCalls = %d, want 0", got)
		}

		// Card remains preserved and explicit Play still works.
		assertExplicitPlayWorks(t, sess, ready.Epoch, "msg-stop-execgate")
	})

	t.Run("stop_during_playback_gate", func(t *testing.T) {
		prov := newRehearsalGatedProvider("msg-stop-pbgate", true)
		close(prov.release)
		sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_stop_pbgate"})
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		_, _ = sess.DrainOutbound()

		var stopOnce sync.Once
		sess.SetPlaybackGate(func(_ context.Context) bool {
			stopOnce.Do(func() {
				if err := sess.HandleSessionCancel(SessionCancelMessage{
					V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
				}); err != nil {
					t.Errorf("HandleSessionCancel: %v", err)
				}
			})
			return true
		})

		admitted, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-stop-pbgate", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "Playback gate reply.", FrameCount: 2,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitDelayedReply = (%v, %v), want (true, nil)", admitted, err)
		}
		_, _ = sess.DrainOutbound()

		sess.RunPendingReplyPlay(ctx, nil, nil)
		assertZeroAudio(t, sess, "stop_during_playback_gate")
		if got := prov.synthCalls.Load(); got != 0 {
			t.Fatalf("synthCalls = %d, want 0", got)
		}

		// Explicit Play on the preserved card still succeeds under the same playbackGate.
		assertExplicitPlayWorks(t, sess, ready.Epoch, "msg-stop-pbgate")
	})

	t.Run("two_cards_stop_before_runner_fences_both_and_allows_explicit_play_and_new_arrivals", func(t *testing.T) {
		prov := newRehearsalGatedProvider("msg-two-a", true)
		close(prov.release)
		sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_stop_two_cards"})
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		_, _ = sess.DrainOutbound()

		admitted, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-two-a", Sender: "build-alpha", SenderAgentID: "agent-alpha",
			Project: "alpha", Summary: "First queued reply.", FrameCount: 2,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitDelayedReply A = (%v, %v), want (true, nil)", admitted, err)
		}
		if _, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-two-b", Sender: "build-beta", SenderAgentID: "agent-beta",
			Project: "alpha", Summary: "Second queued reply.", FrameCount: 2,
		}); err != nil {
			t.Fatalf("AdmitDelayedReply B: %v", err)
		}
		_, _ = sess.DrainOutbound()

		// Consume the prior wake signal before Stop (simulating a worker that
		// already pulled from ReplyPlayReady() before entering RunPendingReplyPlay).
		<-sess.ReplyPlayReady()

		if err := sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "user_stop",
		}); err != nil {
			t.Fatalf("HandleSessionCancel: %v", err)
		}

		// Fresh runner started from that old wake must emit zero audio and must not promote B.
		sess.RunPendingReplyPlay(ctx, nil, nil)
		assertZeroAudio(t, sess, "two_cards_stop_before_runner")

		// A brand-new arrival after Stop must still admit and auto-play normally.
		admittedC, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-two-c", Sender: "build-gamma", SenderAgentID: "agent-gamma",
			Project: "alpha", Summary: "New arrival after Stop.", FrameCount: 2,
		})
		if err != nil || !admittedC {
			t.Fatalf("AdmitDelayedReply C = (%v, %v), want (true, nil)", admittedC, err)
		}
		_, _ = sess.DrainOutbound()
		sess.RunPendingReplyPlay(ctx, nil, nil)
		msgs, frames := sess.DrainOutbound()
		var pbC PlaybackStartMessage
		for _, m := range msgs {
			if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
				pbC = pb
			}
		}
		if len(pbC.MessageIDs) != 1 || pbC.MessageIDs[0] != "msg-two-c" || len(frames) == 0 {
			t.Fatalf("post-Stop arrival C did not play: pb=%+v frames=%d", pbC, len(frames))
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: pbC.PlaybackID, Generation: pbC.Generation, Seq: 1, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck C: %v", err)
		}
		_, _ = sess.DrainOutbound()

		// Explicit Play remains preserved for BOTH A and B.
		assertExplicitPlayWorks(t, sess, ready.Epoch, "msg-two-a")
		assertExplicitPlayWorks(t, sess, ready.Epoch, "msg-two-b")
	})

	t.Run("stale_epoch_stale_generation_and_unrelated_playback_protected", func(t *testing.T) {
		for _, mode := range []string{"stale_epoch", "stale_generation", "unrelated_playback_id"} {
			t.Run(mode, func(t *testing.T) {
				prov := newRehearsalGatedProvider("msg-prot", true)
				close(prov.release)
				sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_prot_" + mode})
				ready1, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				})
				if err != nil {
					t.Fatalf("HandleHello 1: %v", err)
				}
				// Advance to epoch 2 so ready1.Epoch is a valid non-zero stale epoch.
				ready, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, SessionID: ready1.SessionID,
					ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				})
				if err != nil {
					t.Fatalf("HandleHello 2: %v", err)
				}
				_, _ = sess.DrainOutbound()

				if mode == "stale_generation" {
					// Play and complete an earlier reply so s.generation advances (>= 2).
					if err := sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "msg-prev", Sender: "build-prev", SenderAgentID: "agent-prev",
						Project: "alpha", Summary: "Earlier reply.", FrameCount: 1,
					}); err != nil {
						t.Fatalf("DeliverDelayedReply prev: %v", err)
					}
					msgs, _ := sess.DrainOutbound()
					for _, m := range msgs {
						if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
							if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
								V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
								PlaybackID: pb.PlaybackID, Generation: pb.Generation,
								Seq: 0, Status: PlaybackAckCompleted,
							}); err != nil {
								t.Fatalf("HandlePlaybackAck prev: %v", err)
							}
						}
					}
					_, _ = sess.DrainOutbound()
				}

				admitted, err := sess.AdmitDelayedReply(IncomingReply{
					MessageID: "msg-prot", Sender: "build-alpha", SenderAgentID: "agent-alpha",
					Project: "alpha", Summary: "Protected reply.", FrameCount: 2,
				})
				if err != nil || !admitted {
					t.Fatalf("AdmitDelayedReply = (%v, %v), want (true, nil)", admitted, err)
				}
				_, _ = sess.DrainOutbound()

				sess.RunPendingReplyPlay(ctx, func(_ context.Context, _ *PendingReplyPlay) error {
					switch mode {
					case "stale_epoch":
						if err := sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready1.Epoch, Generation: 1, Reason: "stale_epoch",
						}); err == nil {
							t.Error("expected stale_epoch cancel to return error")
						}
					case "stale_generation":
						_ = sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1, Reason: "stale_gen",
						})
					case "unrelated_playback_id":
						_ = sess.HandleSessionCancel(SessionCancelMessage{
							V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch, Generation: 1,
							PlaybackID: "pb_unrelated", Reason: "unrelated_pb",
						})
					}
					return nil
				}, nil)

				msgs, frames := sess.DrainOutbound()
				foundStart := false
				for _, m := range msgs {
					if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && len(pb.MessageIDs) == 1 && pb.MessageIDs[0] == "msg-prot" {
						foundStart = true
					}
				}
				if !foundStart || len(frames) == 0 {
					t.Fatalf("%s: protected reply did not play (foundStart=%v frames=%d)", mode, foundStart, len(frames))
				}
			})
		}
	})
}
