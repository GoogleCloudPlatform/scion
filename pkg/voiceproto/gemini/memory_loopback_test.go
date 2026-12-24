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
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

func TestGeminiMemory_SetupDeclarationProposeAndMutualExclusion(t *testing.T) {
	ctx := context.Background()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var mu sync.Mutex
	var setupInstructions []string
	var setupTools [][]string
	turnNum := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup setupEnvelope
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		var instr string
		if setup.Setup.SystemInstruction != nil && len(setup.Setup.SystemInstruction.Parts) > 0 {
			instr = setup.Setup.SystemInstruction.Parts[0].Text
		}
		var tools []string
		for _, tool := range setup.Setup.Tools {
			for _, fn := range tool.FunctionDeclarations {
				tools = append(tools, fn.Name)
			}
		}
		mu.Lock()
		setupInstructions = append(setupInstructions, instr)
		setupTools = append(setupTools, tools)
		turnNum++
		curTurn := turnNum
		mu.Unlock()

		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		var req json.RawMessage
		if err := conn.ReadJSON(&req); err != nil {
			return
		}

		switch curTurn {
		case 1:
			// Emit propose_memory tool call.
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "fc_prop_1",
							"name": "propose_memory",
							"args": map[string]any{
								"kind":         "alias",
								"key":          "release team",
								"value":        "Atlas",
								"display_text": "By release team I mean Atlas",
								"scope_hint":   "global",
							},
						},
					},
				},
			})
		case 2:
			// Emit mutually exclusive send_agent_message + propose_memory -> must fail.
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "fc_send_1",
							"name": "send_agent_message",
							"args": map[string]any{"target_hint": "Atlas", "body": "hi"},
						},
						{
							"id":   "fc_prop_2",
							"name": "propose_memory",
							"args": map[string]any{"kind": "fact", "key": "k", "value": "v", "display_text": "d"},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	adapter, err := NewAdapter(Config{
		EndpointURL:      wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
		MemoryEnabled:    true,
		Memory: memory.Snapshot{
			State:       memory.StateActive,
			Version:     1,
			LoadedCount: 1,
			SavedCount:  1,
			Entries: []memory.HydratedEntry{
				{
					ID:              "11111111-1111-1111-1111-111111111111",
					Kind:            "preference",
					Scope:           "global",
					ScopeLabel:      "Global",
					NormalizedKey:   "answer style",
					NormalizedValue: "concise",
					DisplayText:     "Keep answers concise",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Turn 1: propose_memory decodes into ProviderPlan.ProposeMemoryCall.
	plan, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{
		SessionID:   "vs_g1",
		UtteranceID: "utt_1",
		RequestID:   "req_1",
		Transcript:  "Remember that by release team I mean Atlas",
	})
	if err != nil {
		t.Fatalf("PlanUtterance turn 1: %v", err)
	}
	if plan.ToolCall != nil {
		t.Fatalf("expected nil ToolCall, got %#v", plan.ToolCall)
	}
	if plan.ProposeMemoryCall == nil {
		t.Fatal("expected non-nil ProposeMemoryCall")
	}
	if plan.ProposeMemoryCall.Key != "release team" || plan.ProposeMemoryCall.Value != "Atlas" {
		t.Fatalf("unexpected ProposeMemoryCall: %#v", plan.ProposeMemoryCall)
	}

	// Verify setup declared send_agent_message, propose_memory, and list_memory,
	// included Rule 5 + UserMemory, and leaked zero UUIDs.
	mu.Lock()
	if len(setupTools) != 1 || len(setupTools[0]) != 3 || setupTools[0][1] != proposeMemoryToolName || setupTools[0][2] != listMemoryToolName {
		t.Fatalf("unexpected setup tools: %#v", setupTools)
	}
	if !strings.Contains(setupInstructions[0], "5. Personal memory:") || !strings.Contains(setupInstructions[0], "Keep answers concise") {
		t.Fatalf("setup instruction missing Rule 5 or UserMemory: %s", setupInstructions[0])
	}
	if strings.Contains(setupInstructions[0], "11111111-1111-1111-1111-111111111111") {
		t.Fatalf("setup instruction leaked entry UUID: %s", setupInstructions[0])
	}
	mu.Unlock()

	// Turn 2: mutually exclusive tool calls return ErrInvalidProviderResponse.
	_, err = adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{
		SessionID:   "vs_g1",
		UtteranceID: "utt_2",
		RequestID:   "req_2",
		Transcript:  "Both",
	})
	if !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("expected ErrInvalidProviderResponse, got %v", err)
	}
}

func TestGeminiMemory_MidFlightInvalidationAndNextSetupOmitsForgotten(t *testing.T) {
	ctx := context.Background()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var mu sync.Mutex
	var setupInstructions []string
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	connCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup setupEnvelope
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		var instr string
		if setup.Setup.SystemInstruction != nil && len(setup.Setup.SystemInstruction.Parts) > 0 {
			instr = setup.Setup.SystemInstruction.Parts[0].Text
		}
		mu.Lock()
		connCount++
		myConn := connCount
		setupInstructions = append(setupInstructions, instr)
		mu.Unlock()

		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		var req json.RawMessage
		if err := conn.ReadJSON(&req); err != nil {
			return
		}

		if myConn == 1 {
			close(turn1Entered)
			<-releaseTurn1
			_ = conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"outputTranscription": map[string]any{"text": "Which project did you mean, Alpha or Beta?"},
					"turnComplete":        true,
				},
			})
			return
		}

		// Turn 2 after RefreshMemoryContext reconnects with fresh setup.
		pcmB64 := base64.StdEncoding.EncodeToString(make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()))
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []map[string]any{
						{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": pcmB64}},
					},
				},
				"outputTranscription": map[string]any{"text": "Which agent did you mean, Alpha or Beta?"},
				"turnComplete":        true,
			},
		})
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	initialSnap := memory.Snapshot{
		State:       memory.StateActive,
		Version:     3,
		LoadedCount: 1,
		SavedCount:  1,
		Entries: []memory.HydratedEntry{
			{
				ID:              "e-release",
				Kind:            "alias",
				Scope:           "global",
				ScopeLabel:      "Global",
				NormalizedKey:   "release team",
				NormalizedValue: "Atlas",
				DisplayText:     "By release team I mean Atlas",
			},
		},
	}

	adapter, err := NewAdapter(Config{
		EndpointURL:      wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
		MemoryEnabled:    true,
		Memory:           initialSnap,
		Directory: []voiceproto.DirectoryAgent{
			{AgentID: "a1", Project: "Alpha", DisplayName: "Alpha", Allowed: true},
			{AgentID: "a2", Project: "Beta", DisplayName: "Beta", Allowed: true},
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	sess := voiceproto.NewSession(adapter, nil, voiceproto.SessionConfig{SessionID: "vs_gem_inv"})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetMemorySnapshot(initialSnap)
	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityMemory},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()

	// Start turn 1 against Gemini loopback; hold response in flight.
	turn1Done := make(chan error, 1)
	go func() {
		turn1Done <- sess.RunCommittedTurn(ctx, &voiceproto.CommittedTurn{
			Epoch:       ready.Epoch,
			TurnID:      1,
			UtteranceID: "utt_inv_1",
			RequestID:   "req_inv_1",
			Transcript:  "What did the release team say?",
			AudioFormat: voiceproto.DefaultAudioFormat(),
			AdmittedAt:  time.Now(),
		}, nil)
	}()

	<-turn1Entered

	// Mid-flight Forget invalidates memory (v3 -> v4), cancels turn 1, resets
	// Gemini connection, and refreshes adapter Memory snapshot to empty.
	emptySnap := memory.Snapshot{State: memory.StateEmpty, Version: 4, LoadedCount: 0, SavedCount: 0}
	sess.InvalidateMemory(4, voiceproto.MemoryInvalidatedForgotten, []string{"e-release"}, emptySnap)
	close(releaseTurn1)
	if err := <-turn1Done; err != nil {
		t.Logf("turn 1 cancelled cleanly: %v", err)
	}

	items := sess.DrainOutboundOrdered()
	sawInvalidated := false
	for _, it := range items {
		if it.Frame != nil {
			t.Fatal("stale turn 1 must not emit audio frames")
		}
		if inv, ok := it.Message.(voiceproto.MemoryInvalidatedMessage); ok {
			sawInvalidated = true
			if inv.Reason != voiceproto.MemoryInvalidatedForgotten {
				t.Fatalf("unexpected reason: %q", inv.Reason)
			}
		}
		if capMsg, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok {
			if strings.Contains(capMsg.Text, "Which project did you mean") {
				t.Fatalf("stale turn 1 caption leaked: %q", capMsg.Text)
			}
		}
	}
	if !sawInvalidated {
		t.Fatal("expected memory.invalidated message")
	}

	// Turn 2 reconnects and sends a fresh setup omitting the forgotten memory.
	if err := sess.RunCommittedTurn(ctx, &voiceproto.CommittedTurn{
		Epoch:       ready.Epoch,
		TurnID:      2,
		UtteranceID: "utt_inv_2",
		RequestID:   "req_inv_2",
		Transcript:  "Ask Alpha or Beta?",
		AudioFormat: voiceproto.DefaultAudioFormat(),
		AdmittedAt:  time.Now(),
	}, nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(setupInstructions) != 2 {
		t.Fatalf("expected 2 setup handshakes (initial + post-refresh), got %d", len(setupInstructions))
	}
	if !strings.Contains(setupInstructions[0], "release team") {
		t.Fatalf("setup 1 should contain initial memory: %s", setupInstructions[0])
	}
	if strings.Contains(setupInstructions[1], "release team") || strings.Contains(setupInstructions[1], "UserMemory:") {
		t.Fatalf("setup 2 must omit forgotten memory: %s", setupInstructions[1])
	}
}

func TestGeminiMemory_RefreshNonBlockingDuringBlockedTurn(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	turnEntered := make(chan struct{})
	releaseTurn := make(chan struct{})
	defer close(releaseTurn)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup setupEnvelope
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var req json.RawMessage
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		close(turnEntered)
		<-releaseTurn
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: StaticCredentialLookup("test-key"),
		MemoryEnabled:    true,
		TurnTimeout:      10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	turnDone := make(chan error, 1)
	go func() {
		_, perr := adapter.PlanUtterance(turnCtx, voiceproto.UtteranceRequest{
			SessionID:   "vs_nonblock",
			UtteranceID: "utt_1",
			RequestID:   "req_1",
			Transcript:  "Hold turn",
		})
		turnDone <- perr
	}()

	<-turnEntered

	// RefreshMemoryContext must return immediately without waiting on turnMu.
	start := time.Now()
	adapter.RefreshMemoryContext(memory.Snapshot{
		State:   memory.StateActive,
		Version: 2,
		Entries: []memory.HydratedEntry{
			{ID: "e1", Kind: "fact", Scope: "global", NormalizedKey: "k", NormalizedValue: "v", DisplayText: "d"},
		},
	})
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("RefreshMemoryContext blocked for %v while turn was in flight; want < 1s", elapsed)
	}

	// Cancelling the turn must unblock promptly as well.
	cancelStart := time.Now()
	cancelTurn()
	select {
	case err := <-turnDone:
		if err == nil {
			t.Fatal("expected cancelled turn to return error")
		}
		if elapsed := time.Since(cancelStart); elapsed >= time.Second {
			t.Fatalf("turn cancellation took %v; want < 1s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled turn did not unblock within 1s")
	}
}

func TestGeminiMemory_RefreshMonotonicVersionAndPausedPrecedence(t *testing.T) {
	ctx := context.Background()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var mu sync.Mutex
	var setupInstr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup setupEnvelope
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		mu.Lock()
		if setup.Setup.SystemInstruction != nil && len(setup.Setup.SystemInstruction.Parts) > 0 {
			setupInstr = setup.Setup.SystemInstruction.Parts[0].Text
		}
		mu.Unlock()
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var req json.RawMessage
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"outputTranscription": map[string]any{"text": "Which agent did you mean, Alpha or Beta?"},
				"turnComplete":        true,
			},
		})
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: StaticCredentialLookup("test-key"),
		MemoryEnabled:    true,
		Memory: memory.Snapshot{
			State:   memory.StateActive,
			Version: 1,
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Authoritative Pause at V=4.
	adapter.RefreshMemoryContext(memory.Snapshot{
		State:   memory.StatePaused,
		Version: 4,
	})
	// Out-of-order stale active refresh at V=3 must be ignored.
	adapter.RefreshMemoryContext(memory.Snapshot{
		State:       memory.StateActive,
		Version:     3,
		LoadedCount: 1,
		Entries: []memory.HydratedEntry{
			{ID: "e-stale", Kind: "alias", Scope: "global", ScopeLabel: "Global", NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Stale V3"},
		},
	})
	// Equal-version non-paused refresh at V=4 must also be ignored (paused precedence).
	adapter.RefreshMemoryContext(memory.Snapshot{
		State:       memory.StateActive,
		Version:     4,
		LoadedCount: 1,
		Entries: []memory.HydratedEntry{
			{ID: "e-stale4", Kind: "alias", Scope: "global", ScopeLabel: "Global", NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Stale V4"},
		},
	})

	_, err = adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{
		SessionID:   "vs_mono",
		UtteranceID: "utt_1",
		RequestID:   "req_1",
		Transcript:  "Hello",
	})
	if err != nil {
		t.Fatalf("PlanUtterance: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(setupInstr, "UserMemory:") || strings.Contains(setupInstr, "Stale V3") || strings.Contains(setupInstr, "Stale V4") {
		t.Fatalf("setup must remain paused with 0 memory entries, got: %s", setupInstr)
	}
}

func TestExtractPlanToolCall_EmptyCalls(t *testing.T) {
	_, err := extractPlanToolCall(nil, true)
	if err == nil || !strings.Contains(err.Error(), "empty function calls") {
		t.Fatalf("expected empty function calls error, got: %v", err)
	}
	_, err = extractPlanToolCall([]wireFunctionCall{}, false)
	if err == nil || !strings.Contains(err.Error(), "empty function calls") {
		t.Fatalf("expected empty function calls error for empty slice, got: %v", err)
	}
}
