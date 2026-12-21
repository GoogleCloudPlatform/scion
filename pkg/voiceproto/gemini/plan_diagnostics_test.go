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

package gemini

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const (
	diagTurnTimeout = 250 * time.Millisecond
	diagSecret      = "sk-diag-secret-4242"
	diagRawText     = "RAW_PROVIDER_CLOSE_TEXT_QQQ"
)

func newDiagAdapter(t *testing.T, endpoint string) *Adapter {
	t.Helper()
	a, err := NewAdapter(Config{
		EndpointURL:      endpoint,
		CredentialLookup: StaticCredentialLookup(diagSecret),
		TurnTimeout:      diagTurnTimeout,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// diagServer upgrades one connection and runs script(conn); it blocks until
// the client goes away, so stalls are real socket stalls.
func diagServer(t *testing.T, script func(conn *websocket.Conn)) string {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		script(conn)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// answerSetup consumes the setup frame and replies setupComplete.
func answerSetup(conn *websocket.Conn) bool {
	var f map[string]any
	if err := conn.ReadJSON(&f); err != nil {
		return false
	}
	return conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}}) == nil
}

// drain reads frames until the client disconnects, invoking onFrame for each.
func drain(conn *websocket.Conn, onFrame func(map[string]any)) {
	for {
		var f map[string]any
		if err := conn.ReadJSON(&f); err != nil {
			return
		}
		if onFrame != nil {
			onFrame(f)
		}
	}
}

func shortAudio() []byte { return make([]byte, 3200) }

func planPhaseOf(t *testing.T, err error) *voiceproto.PlanPhaseError {
	t.Helper()
	var pe *voiceproto.PlanPhaseError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v carries no PlanPhaseError", err)
	}
	return pe
}

func assertOpDeadline(t *testing.T, pe *voiceproto.PlanPhaseError) {
	t.Helper()
	if pe.Source != voiceproto.TimeoutSourceOpDeadline {
		t.Fatalf("Source = %q, want op_deadline", pe.Source)
	}
	if lo, hi := (diagTurnTimeout - 100*time.Millisecond).Milliseconds(), diagTurnTimeout.Milliseconds(); pe.DeadlineMS < lo || pe.DeadlineMS > hi {
		t.Fatalf("DeadlineMS = %d, want within [%d,%d]", pe.DeadlineMS, lo, hi)
	}
}

func assertNoLeak(t *testing.T, pe *voiceproto.PlanPhaseError) {
	t.Helper()
	// Walk the typed chain: no link below the phase tag may carry raw text.
	for e := errors.Unwrap(pe); e != nil; e = errors.Unwrap(e) {
		if _, ok := e.(*sanitizedIOError); ok {
			continue // its own message is secret-redacted; its cause is sanitized
		}
		if strings.Contains(e.Error(), diagRawText) || strings.Contains(e.Error(), diagSecret) {
			t.Fatalf("chain link %T leaks raw text: %q", e, e.Error())
		}
	}
	if strings.Contains(pe.Error(), diagSecret) {
		t.Fatalf("error text leaks credential: %q", pe.Error())
	}
}

func TestPlanUtterance_PhaseDiagnostics(t *testing.T) {
	req := voiceproto.UtteranceRequest{RequestID: "r1", AudioPCM16: shortAudio()}

	t.Run("setup_timeout_keeps_typed_cause", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) { drain(conn, nil) }) // never sends setupComplete
		a := newDiagAdapter(t, url)
		_, err := a.PlanUtterance(context.Background(), req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseSetup {
			t.Fatalf("Phase = %q, want setup", pe.Phase)
		}
		assertOpDeadline(t, pe)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("setup timeout lost typed cause: %v", err)
		}
		assertNoLeak(t, pe)
	})

	t.Run("setup_close_error_typed_chain_keeps_code_only", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) {
			var f map[string]any
			_ = conn.ReadJSON(&f)
			_ = conn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseInternalServerErr, diagRawText+" "+diagSecret))
		})
		a := newDiagAdapter(t, url)
		_, err := a.PlanUtterance(context.Background(), req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseSetup || pe.Source != "" {
			t.Fatalf("phase/source = %q/%q, want setup/none", pe.Phase, pe.Source)
		}
		var ce *websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != websocket.CloseInternalServerErr || ce.Text != "" {
			t.Fatalf("typed close cause = %#v, want code-only CloseInternalServerErr", ce)
		}
		assertNoLeak(t, pe)
	})

	t.Run("setup_dial_failure_is_sanitized_sentinel", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close() // nothing listens: connection refused
		a := newDiagAdapter(t, "ws://"+addr)
		_, err = a.PlanUtterance(context.Background(), req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseSetup || pe.Source != "" {
			t.Fatalf("phase/source = %q/%q, want setup/none", pe.Phase, pe.Source)
		}
		if !errors.Is(err, ErrConnectFailed) {
			t.Fatalf("dial failure not classified as ErrConnectFailed: %v", err)
		}
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			t.Fatalf("raw net.OpError leaked through typed chain")
		}
		assertNoLeak(t, pe)
	})

	t.Run("audio_write_stall", func(t *testing.T) {
		// The server stops reading after setup, so a large utterance fills the
		// socket buffers and a write blocks until the per-op deadline.
		url := diagServer(t, func(conn *websocket.Conn) {
			if answerSetup(conn) {
				time.Sleep(5 * time.Second)
			}
		})
		a := newDiagAdapter(t, url)
		big := voiceproto.UtteranceRequest{RequestID: "r1", AudioPCM16: make([]byte, 64<<20)}
		_, err := a.PlanUtterance(context.Background(), big)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseAudioWrite {
			t.Fatalf("Phase = %q, want audio_write (err=%v)", pe.Phase, err)
		}
		assertOpDeadline(t, pe)
		assertNoLeak(t, pe)
	})

	t.Run("text_write_stall", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) {
			if answerSetup(conn) {
				time.Sleep(5 * time.Second) // stop reading so the write blocks
			}
		})
		a := newDiagAdapter(t, url)
		_, err := a.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			RequestID: "r1", Transcript: strings.Repeat("x", 64<<20),
		})
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseTextWrite {
			t.Fatalf("Phase = %q, want text_write (err=%v)", pe.Phase, err)
		}
		assertOpDeadline(t, pe)
	})

	t.Run("first_read_stall", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) {
			if answerSetup(conn) {
				drain(conn, nil) // accept all audio, emit zero response envelopes
			}
		})
		a := newDiagAdapter(t, url)
		_, err := a.PlanUtterance(context.Background(), req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseFirstRead {
			t.Fatalf("Phase = %q, want first_read", pe.Phase)
		}
		assertOpDeadline(t, pe)
		assertNoLeak(t, pe)
	})

	t.Run("later_read_stall", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) {
			if !answerSetup(conn) {
				return
			}
			drain(conn, func(f map[string]any) {
				rt, _ := f["realtimeInput"].(map[string]any)
				if _, ok := rt["activityEnd"]; ok {
					// One envelope, then silence.
					_ = conn.WriteJSON(audioChunkMsg(nil, "partial", false))
				}
			})
		})
		a := newDiagAdapter(t, url)
		_, err := a.PlanUtterance(context.Background(), req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseLaterRead {
			t.Fatalf("Phase = %q, want later_read", pe.Phase)
		}
		assertOpDeadline(t, pe)
		assertNoLeak(t, pe)
	})

	t.Run("parent_deadline_is_distinguished_from_op_deadline", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) {
			if answerSetup(conn) {
				drain(conn, nil)
			}
		})
		a := newDiagAdapter(t, url)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := a.PlanUtterance(ctx, req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseFirstRead || pe.Source != voiceproto.TimeoutSourceParentDeadline {
			t.Fatalf("phase/source = %q/%q, want first_read/parent_deadline", pe.Phase, pe.Source)
		}
		if pe.DeadlineMS > 100 {
			t.Fatalf("DeadlineMS = %d, want clamped to parent deadline (<=100)", pe.DeadlineMS)
		}
	})

	t.Run("parent_cancel_is_distinguished", func(t *testing.T) {
		url := diagServer(t, func(conn *websocket.Conn) {
			if answerSetup(conn) {
				drain(conn, nil)
			}
		})
		a := newDiagAdapter(t, url)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := a.PlanUtterance(ctx, req)
		pe := planPhaseOf(t, err)
		if pe.Phase != voiceproto.PlanPhaseFirstRead || pe.Source != voiceproto.TimeoutSourceParentCanceled {
			t.Fatalf("phase/source = %q/%q, want first_read/parent_canceled", pe.Phase, pe.Source)
		}
	})
}

// Planning diagnostics state is guarded by turnMu; concurrent isolated
// synthesis (delayed replies) must not touch it. Run under -race.
func TestPlanUtterance_ConcurrentSynthesisDoesNotRaceDiagnostics(t *testing.T) {
	url := diagServer(t, func(conn *websocket.Conn) {
		if answerSetup(conn) {
			drain(conn, nil)
		}
	})
	a := newDiagAdapter(t, url)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5 {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			_, _ = a.SynthesizeSpeech(ctx, "ref", "hello", voiceproto.DefaultAudioFormat(), 1)
			cancel()
		}
	}()
	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		_, err := a.PlanUtterance(ctx, voiceproto.UtteranceRequest{RequestID: "r", AudioPCM16: shortAudio()})
		cancel()
		_ = planPhaseOf(t, err)
	}
	<-done
}
