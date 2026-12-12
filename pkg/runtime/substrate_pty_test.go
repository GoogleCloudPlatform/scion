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

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

func TestSubstrateRuntime_RunAndRebootstrap_EnablePortForwardingMatchesWebSocketEgress(t *testing.T) {
	for _, wantEnabled := range []bool{false, true} {
		name := "disabled"
		if wantEnabled {
			name = "enabled"
		}
		t.Run("Run/"+name, func(t *testing.T) {
			rec := &callRecorder{}
			rt, _, fa, closeSrv := newTestSubstrateHarness(t, rec)
			defer closeSrv()
			rt.cfg.WebSocketEgress = wantEnabled

			cfg := testSubstrateRunConfig()
			id, err := rt.Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if id == "" {
				t.Fatal("Run() returned empty id")
			}

			fa.mu.Lock()
			got := fa.lastBootstrap
			fa.mu.Unlock()
			if got == nil {
				t.Fatal("bootstrap request was not recorded")
			}
			if got.EnablePortForwarding != wantEnabled {
				t.Errorf("BootstrapRequest.EnablePortForwarding = %v, want %v", got.EnablePortForwarding, wantEnabled)
			}
		})

		t.Run("RebootstrapOnResume/"+name, func(t *testing.T) {
			rec := &callRecorder{}
			rt, fc, fa, closeSrv := newTestSubstrateHarness(t, rec)
			defer closeSrv()
			rt.cfg.WebSocketEgress = wantEnabled

			cfg := testSubstrateRunConfig()
			id, err := rt.Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("initial Run() error = %v", err)
			}

			// Simulate a suspended actor whose memory snapshot was not restored
			// so healthz reports awaiting-bootstrap on resume.
			atespace, actorName, _ := splitSubstrateID(id)
			state := ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
				return &ateapipb.Actor{
					Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: fakeActorUID},
					Status:   &ateapipb.ActorStatus{State: state},
				}, nil
			}
			fc.resumeActor = func(*ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
				state = ateapipb.ActorState_ACTOR_STATE_RUNNING
				return &ateapipb.ResumeActorResponse{
					Actor: &ateapipb.Actor{
						Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: fakeActorUID},
						Status:   &ateapipb.ActorStatus{State: state},
					},
				}, nil
			}
			fa.mu.Lock()
			fa.lastBootstrap = nil
			fa.healthzState = healthzAwaitingBootstrap
			fa.mu.Unlock()

			cfg.Resume = true
			if _, err := rt.Run(context.Background(), cfg); err != nil {
				t.Fatalf("resume Run() error = %v", err)
			}

			fa.mu.Lock()
			got := fa.lastBootstrap
			fa.mu.Unlock()
			if got == nil {
				t.Fatal("re-bootstrap request was not recorded")
			}
			if got.EnablePortForwarding != wantEnabled {
				t.Errorf("re-bootstrap EnablePortForwarding = %v, want %v", got.EnablePortForwarding, wantEnabled)
			}
		})
	}
}

func TestSubstrateRuntime_DialPTY_RoundTripResizeAndCloseCodes(t *testing.T) {
	resetSubstrateAgentStateForTest(t)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	resizesCh := make(chan [2]int, 4)

	newPTYServer := func(closeCode int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != substratePTYPath {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get(substrate.TargetActorHeader) != "scion-p1/actor-1" {
				http.Error(w, "bad target actor", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Authorization") != "Bearer tok-pty" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("cols") != "120" || r.URL.Query().Get("rows") != "40" ||
				r.URL.Query().Get("session") != "scion" || r.URL.Query().Get("user") != "scion" {
				http.Error(w, "bad query: "+r.URL.RawQuery, http.StatusBadRequest)
				return
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				env, err := wsprotocol.ParseEnvelope(raw)
				if err != nil {
					continue
				}
				switch env.Type {
				case wsprotocol.TypeData:
					var msg wsprotocol.PTYDataMessage
					_ = json.Unmarshal(raw, &msg)
					if string(msg.Data) == "quit" {
						_ = conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("bye")))
						_ = conn.WriteControl(
							websocket.CloseMessage,
							websocket.FormatCloseMessage(closeCode, ""),
							time.Now().Add(time.Second),
						)
						return
					}
					_ = conn.WriteJSON(wsprotocol.NewPTYDataMessage(append([]byte("out:"), msg.Data...)))
				case wsprotocol.TypeResize:
					var msg wsprotocol.PTYResizeMessage
					_ = json.Unmarshal(raw, &msg)
					resizesCh <- [2]int{msg.Cols, msg.Rows}
				}
			}
		}))
	}

	t.Run("clean detach sets CleanExit true", func(t *testing.T) {
		srv := newPTYServer(wsprotocol.ClosePTYNormal)
		defer srv.Close()

		id := "scion-p1/actor-1"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = "tok-pty"
		substrateAgentStateMu.Unlock()

		rt := NewSubstrateRuntimeForTest(nil, substrate.NewRouterClient(srv.URL), nil, config.V1SubstrateConfig{})
		stream, err := rt.DialPTY(context.Background(), id, 120, 40)
		if err != nil {
			t.Fatalf("DialPTY() error = %v", err)
		}
		defer func() { _ = stream.Close() }()

		if err := stream.Resize(132, 43); err != nil {
			t.Fatalf("Resize() error = %v", err)
		}
		select {
		case sz := <-resizesCh:
			if sz != [2]int{132, 43} {
				t.Errorf("resize = %v, want [132 43]", sz)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for resize")
		}

		if _, err := stream.Write([]byte("hi")); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
		buf := make([]byte, 32)
		n, err := stream.Read(buf)
		if err != nil || string(buf[:n]) != "out:hi" {
			t.Fatalf("Read() = (%q, %v), want (out:hi, nil)", string(buf[:n]), err)
		}

		if _, err := stream.Write([]byte("quit")); err != nil {
			t.Fatalf("Write(quit) error = %v", err)
		}
		rest, err := io.ReadAll(stream)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if string(rest) != "bye" {
			t.Errorf("trailing output = %q, want bye", string(rest))
		}
		if !stream.CleanExit() {
			t.Error("CleanExit() = false after 1000 close, want true")
		}
	})

	t.Run("non-1000 close leaves CleanExit false", func(t *testing.T) {
		srv := newPTYServer(wsprotocol.ClosePTYSessionGone)
		defer srv.Close()

		id := "scion-p1/actor-1"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = "tok-pty"
		substrateAgentStateMu.Unlock()

		rt := NewSubstrateRuntimeForTest(nil, substrate.NewRouterClient(srv.URL), nil, config.V1SubstrateConfig{})
		stream, err := rt.DialPTY(context.Background(), id, 120, 40)
		if err != nil {
			t.Fatalf("DialPTY() error = %v", err)
		}
		defer func() { _ = stream.Close() }()

		if _, err := stream.Write([]byte("quit")); err != nil {
			t.Fatalf("Write(quit) error = %v", err)
		}
		_, err = io.ReadAll(stream)
		if err == nil {
			t.Fatal("ReadAll() = nil after 4410 close, want error")
		}
		if stream.CleanExit() {
			t.Error("CleanExit() = true after 4410 close, want false")
		}
	})
}

func TestSubstrateRuntime_DialPTY_ErrorCases(t *testing.T) {
	resetSubstrateAgentStateForTest(t)

	t.Run("missing control token", func(t *testing.T) {
		rt := NewSubstrateRuntimeForTest(nil, substrate.NewRouterClient("http://127.0.0.1:1"), nil, config.V1SubstrateConfig{})
		_, err := rt.DialPTY(context.Background(), "scion-p1/actor-missing", 80, 24)
		if err == nil || !strings.Contains(err.Error(), "no control token cached") {
			t.Fatalf("DialPTY() error = %v, want missing control token error", err)
		}
	})

	t.Run("404 version skew preserves ErrPTYUnsupported even with cached secrets and redacts body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "404 page not found leaked=sk-404-secret", http.StatusNotFound)
		}))
		defer srv.Close()

		id := "scion-p1/actor-old"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = "tok-old"
		substrateExecSecrets[id] = map[string]string{"env:API_KEY": "sk-404-secret"}
		substrateAgentStateMu.Unlock()

		rt := NewSubstrateRuntimeForTest(nil, substrate.NewRouterClient(srv.URL), nil, config.V1SubstrateConfig{})
		_, err := rt.DialPTY(context.Background(), id, 80, 24)
		if !errors.Is(err, ErrPTYUnsupported) {
			t.Fatalf("DialPTY() error = %v, want errors.Is(_, ErrPTYUnsupported)", err)
		}
		if strings.Contains(err.Error(), "sk-404-secret") {
			t.Errorf("404 error leaked secret: %v", err)
		}
	})

	t.Run("canceling dial context closes substratePTYStream cleanly", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		id := "scion-p1/actor-ctx-cancel"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = "tok-ctx"
		substrateAgentStateMu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		rt := NewSubstrateRuntimeForTest(nil, substrate.NewRouterClient(srv.URL), nil, config.V1SubstrateConfig{})
		stream, err := rt.DialPTY(ctx, id, 80, 24)
		if err != nil {
			t.Fatalf("DialPTY() error = %v", err)
		}
		defer func() { _ = stream.Close() }()

		readDone := make(chan error, 1)
		go func() {
			buf := make([]byte, 64)
			_, rerr := stream.Read(buf)
			readDone <- rerr
		}()

		cancel()
		select {
		case rerr := <-readDone:
			if rerr == nil {
				t.Fatal("Read() returned nil after context cancellation, want error/EOF")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Read() did not unblock after DialPTY context cancellation")
		}
	})

	t.Run("redacts actor secret in non-101 error body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom leaked=sk-top-secret-999", http.StatusInternalServerError)
		}))
		defer srv.Close()

		id := "scion-p1/actor-redact"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = "tok-redact"
		substrateExecSecrets[id] = map[string]string{"env:API_KEY": "sk-top-secret-999"}
		substrateAgentStateMu.Unlock()

		rt := NewSubstrateRuntimeForTest(nil, substrate.NewRouterClient(srv.URL), nil, config.V1SubstrateConfig{})
		_, err := rt.DialPTY(context.Background(), id, 80, 24)
		if err == nil {
			t.Fatal("expected error from 500 response")
		}
		if strings.Contains(err.Error(), "sk-top-secret-999") {
			t.Errorf("error leaked secret: %v", err)
		}
	})
}
