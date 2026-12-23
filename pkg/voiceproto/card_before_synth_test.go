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
	"testing"
	"time"
)

// gatedSynth holds reply synthesis (not the cue) until released, then either
// succeeds or fails.
// interface so both synthesis paths are covered.
type gatedSynth struct {
	*SimProvider
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	fail    error
}

func (p *gatedSynth) gate(refID string) error {
	if refID != "msg_card_first" {
		return nil
	}
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return p.fail
}

func (p *gatedSynth) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, error) {
	if err := p.gate(refID); err != nil {
		return nil, err
	}
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
}

type gatedTranscriptSynth struct{ *gatedSynth }

func (p gatedTranscriptSynth) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, f, n)
	return frames, text, err
}

func TestDeliverDelayedReply_CardFlushedBeforeSynthesisCompletes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transcript bool
		fail       error
	}{
		{"plain_success", false, nil},
		{"plain_failure", false, errors.New("synth down")},
		{"transcript_success", true, nil},
		{"transcript_failure", true, errors.New("synth down")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gs := &gatedSynth{SimProvider: NewSimProvider(), entered: make(chan struct{}), release: make(chan struct{}), fail: tc.fail}
			var prov Provider = gs
			if tc.transcript {
				prov = gatedTranscriptSynth{gs}
			}
			sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_card_first"})
			if _, err := sess.HandleHello(ctx, SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindCLI, Audio: DefaultAudioFormat(),
			}); err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			_, _ = sess.DrainOutbound()

			// The transport hook stands in for the Hub's flushOutbound.
			var mu sync.Mutex
			var cards, starts, errs int
			flushed := make(chan struct{}, 8)
			unreg := sess.SetOnOutboundReady(func() {
				msgs, _ := sess.DrainOutbound()
				mu.Lock()
				for _, m := range msgs {
					switch m.MessageType() {
					case TypeReplyCard:
						cards++
					case TypePlaybackStart:
						starts++
					case TypeSessionError:
						errs++
					}
				}
				mu.Unlock()
				flushed <- struct{}{}
			})
			defer unreg()
			defer func() {
				select {
				case <-gs.release:
				default:
					close(gs.release)
				}
			}()

			done := make(chan error, 1)
			go func() {
				done <- sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "msg_card_first", Sender: "build-red", Project: "red",
					Summary: "Build finished.", FrameCount: 2,
				})
			}()
			select {
			case <-gs.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("synthesis never started")
			}
			// Synthesis is held: the card must already have reached the transport.
			mu.Lock()
			if cards != 1 || starts != 0 {
				t.Fatalf("before release: cards=%d playback.start=%d, want 1/0", cards, starts)
			}
			mu.Unlock()
			select {
			case err := <-done:
				t.Fatalf("DeliverDelayedReply returned before synthesis release: %v", err)
			default:
			}

			close(gs.release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("DeliverDelayedReply: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("DeliverDelayedReply did not return after release")
			}
			msgs, frames := sess.DrainOutbound()
			mu.Lock()
			defer mu.Unlock()
			for _, m := range msgs {
				switch m.MessageType() {
				case TypeReplyCard:
					cards++
				case TypePlaybackStart:
					starts++
				case TypeSessionError:
					errs++
				}
			}
			if tc.fail == nil {
				if starts == 0 || len(frames) == 0 {
					t.Fatalf("audio dropped after release: starts=%d frames=%d", starts, len(frames))
				}
				if errs != 0 {
					t.Fatalf("unexpected session.error on success: %d", errs)
				}
			} else if errs != 1 || starts != 1 { // the one start is the arrival cue
				t.Fatalf("failure path: errors=%d playback.start=%d, want 1/1 (cue only)", errs, starts)
			}
			// Final reply.card carries the terminal state; the initial one must
			// not be duplicated beyond that single follow-up update.
			if cards > 2 {
				t.Fatalf("duplicate reply cards: %d", cards)
			}
		})
	}
}

// State that changes while the outbound hook runs (lock released) must be
// honored: a reply dismissed during the flush is never synthesized or played.
func TestDeliverDelayedReply_DismissedDuringFlushIsNotPlayed(t *testing.T) {
	ctx := context.Background()
	gs := &gatedSynth{SimProvider: NewSimProvider(), entered: make(chan struct{}), release: make(chan struct{})}
	close(gs.release) // never block; any synthesis would be visible via entered
	sess := NewSession(gs, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_dismiss_flush"})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindCLI, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	var cardSeen bool
	unreg := sess.SetOnOutboundReady(func() {
		msgs, _ := sess.DrainOutbound()
		for _, m := range msgs {
			if m.MessageType() == TypeReplyCard {
				cardSeen = true
			}
		}
		if !cardSeen {
			return
		}
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: ready.Epoch,
			MessageID: "msg_card_first", Action: CardActionDismissed,
		}); err != nil {
			t.Errorf("dismiss during flush: %v", err)
		}
	})
	defer unreg()

	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_card_first", Sender: "build-red", Project: "red",
		Summary: "Build finished.", FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	if !cardSeen {
		t.Fatal("card was not flushed")
	}
	select {
	case <-gs.entered:
		t.Fatal("synthesis started for a reply dismissed during the flush")
	default:
	}
	msgs, frames := sess.DrainOutbound()
	for _, m := range msgs {
		if m.MessageType() == TypePlaybackStart {
			t.Fatalf("unexpected playback.start: %+v", m)
		}
	}
	if len(frames) != 0 {
		t.Fatalf("unexpected audio frames: %d", len(frames))
	}
}
