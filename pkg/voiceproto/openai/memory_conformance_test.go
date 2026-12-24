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

package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type memoryRealtimeServer struct {
	mu          sync.Mutex
	scripts     map[uint32]providertest.MemoryScript
	sessionInst []string
	sessionTool [][]string
	byCallID    map[string]uint32
	seq         int
	blockedCh   chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
}

func startMemoryRealtimeServer(t *testing.T, scripts map[uint32]providertest.MemoryScript) (*memoryRealtimeServer, string) {
	t.Helper()
	ms := &memoryRealtimeServer{
		scripts:   scripts,
		byCallID:  make(map[string]uint32),
		blockedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	var blockedOnce sync.Once
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})

		var audio bytes.Buffer
		var awaitingAnswer bool
		var answerTag uint32
		var lastCallID string
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			var typ string
			_ = json.Unmarshal(raw["type"], &typ)
			switch typ {
			case "session.update":
				var su sessionUpdateEvent
				_ = json.Unmarshal(mustMarshal(raw), &su)
				ms.mu.Lock()
				ms.sessionInst = append(ms.sessionInst, su.Session.Instructions)
				ms.sessionTool = append(ms.sessionTool, toolNames(su.Session.Tools))
				ms.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"type": "realtime"}})
			case "input_audio_buffer.append":
				var ap inputAudioAppendEvent
				_ = json.Unmarshal(mustMarshal(raw), &ap)
				dec, _ := base64.StdEncoding.DecodeString(ap.Audio)
				audio.Write(dec)
			case "input_audio_buffer.commit":
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed"})
			case "conversation.item.create":
				var ci conversationItemCreateEvent
				_ = json.Unmarshal(mustMarshal(raw), &ci)
				if ci.Item.Type != "function_call_output" {
					continue
				}
				ms.mu.Lock()
				answerTag = ms.byCallID[ci.Item.CallID]
				ms.mu.Unlock()
				if ci.Item.CallID != lastCallID {
					return
				}
				awaitingAnswer = true
			case "response.create":
				ms.mu.Lock()
				ms.seq++
				respID := fmt.Sprintf("resp_m_%04d", ms.seq)
				if awaitingAnswer {
					awaitingAnswer = false
					sc := ms.scripts[answerTag]
					ms.mu.Unlock()
					ans := sc.Answer
					if ans == "" {
						ans = "Sent."
					}
					pcm := makeDeterministicPCM(0xCAFE0202, voiceproto.DefaultAudioFormat(), 3)
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": respID, "delta": ans})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
				tag, _ := providertest.TagOf(audio.Bytes())
				audio.Reset()
				sc, known := ms.scripts[tag]
				callID := fmt.Sprintf("omem_%d", ms.seq)
				lastCallID = callID
				ms.byCallID[callID] = tag
				ms.mu.Unlock()

				if known && sc.Block {
					blockedOnce.Do(func() { close(ms.blockedCh) })
					<-ms.releaseCh
				}

				name := sendAgentMessageToolName
				var argsJSON string
				if known {
					switch sc.Kind {
					case providertest.MemoryScriptPropose:
						name = proposeMemoryToolName
						argsJSON = string(mustMarshal(map[string]any{
							"kind":         sc.Propose.Kind,
							"key":          sc.Propose.Key,
							"value":        sc.Propose.Value,
							"display_text": sc.Propose.DisplayText,
							"scope_hint":   sc.Propose.ScopeHint,
						}))
					case providertest.MemoryScriptListMemory:
						name = listMemoryToolName
						argsJSON = `{}`
					case providertest.MemoryScriptRead:
						name = recall.ToolName
						facts := []any{}
						for _, f := range sc.Read.Facts {
							item := map[string]any{"kind": string(f.Kind)}
							if f.TargetHint != "" {
								item["target_hint"] = f.TargetHint
							}
							if f.Limit > 0 {
								item["limit"] = f.Limit
							}
							facts = append(facts, item)
						}
						argsJSON = string(mustMarshal(map[string]any{"facts": facts}))
					}
				} else {
					target, project, _ := providertest.Target(tag)
					argsJSON = fmt.Sprintf(`{"target_hint":%q,"project_hint":%q,"body":"routed"}`, target, project)
				}

				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_item.added", "response_id": respID,
					"item": map[string]any{"id": "item_" + callID, "type": "function_call", "call_id": callID, "name": name}})
				_ = conn.WriteJSON(map[string]any{"type": "response.function_call_arguments.done", "response_id": respID,
					"item_id": "item_" + callID, "call_id": callID, "name": name, "arguments": argsJSON})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{
					"id": respID, "status": "completed",
					"output": []map[string]any{{"id": "item_" + callID, "type": "function_call", "call_id": callID, "name": name, "arguments": argsJSON}},
				}})
			}
		}
	}))
	t.Cleanup(func() {
		ms.releaseOnce.Do(func() { close(ms.releaseCh) })
		srv.Close()
	})
	return ms, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestMemoryConformance_OpenAI(t *testing.T) {
	providertest.MemoryConformance(t, func(t *testing.T, initialSnap memory.Snapshot, scripts map[uint32]providertest.MemoryScript) providertest.MemorySubject {
		ms, wsURL := startMemoryRealtimeServer(t, scripts)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        providertest.Directory(),
			RecallEnabled:    true,
			MemoryEnabled:    true,
			Memory:           initialSnap,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		return providertest.MemorySubject{
			Provider: adapter,
			SystemInstructions: func() []string {
				ms.mu.Lock()
				defer ms.mu.Unlock()
				return append([]string(nil), ms.sessionInst...)
			},
			WaitBlocked: func(ctx context.Context) error {
				select {
				case <-ms.blockedCh:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			ReleaseBlocked: func() {
				ms.releaseOnce.Do(func() { close(ms.releaseCh) })
			},
		}
	})
}

func TestOpenAIMemory_SetupToolsZeroUUIDsAndLifecycle(t *testing.T) {
	snap := memory.Snapshot{
		State:       memory.StateActive,
		Version:     3,
		LoadedCount: 1,
		SavedCount:  1,
		Entries: []memory.HydratedEntry{{
			ID:              "11111111-1111-1111-1111-111111111111",
			ProjectID:       "22222222-2222-2222-2222-222222222222",
			RefKind:         "agent",
			RefID:           "33333333-3333-3333-3333-333333333333",
			Kind:            "preference",
			Scope:           "global",
			ScopeLabel:      "Global",
			NormalizedKey:   "answer style",
			NormalizedValue: "concise",
			DisplayText:     "Keep answers concise",
		}},
	}
	ms, wsURL := startMemoryRealtimeServer(t, providertest.MemoryScripts())
	adapter, err := NewAdapter(Config{
		EndpointURL:      wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        providertest.Directory(),
		MemoryEnabled:    true,
		Memory:           snap,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if err := adapter.Connect(t.Context()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ms.mu.Lock()
	tools := strings.Join(ms.sessionTool[0], ",")
	inst := ms.sessionInst[0]
	ms.mu.Unlock()

	if !strings.Contains(tools, proposeMemoryToolName) || !strings.Contains(tools, listMemoryToolName) {
		t.Fatalf("expected propose_memory and list_memory in tools, got %q", tools)
	}
	if !strings.Contains(inst, "5. Personal memory:") || !strings.Contains(inst, "Keep answers concise") {
		t.Fatalf("missing Rule 5 or UserMemory in instruction: %s", inst)
	}
	for _, uuid := range []string{
		"11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222",
		"33333333-3333-3333-3333-333333333333",
	} {
		if strings.Contains(inst, uuid) {
			t.Fatalf("system instruction leaked Hub UUID %s: %s", uuid, inst)
		}
	}

	// ClearMemoryContext disables tools and resets version to 0 so re-enabling
	// at any version works cleanly.
	adapter.ClearMemoryContext()
	if err := adapter.Connect(t.Context()); err != nil {
		t.Fatalf("Connect after ClearMemoryContext: %v", err)
	}
	ms.mu.Lock()
	clearedTools := strings.Join(ms.sessionTool[len(ms.sessionTool)-1], ",")
	clearedInst := ms.sessionInst[len(ms.sessionInst)-1]
	ms.mu.Unlock()
	if strings.Contains(clearedTools, proposeMemoryToolName) || strings.Contains(clearedTools, listMemoryToolName) {
		t.Fatalf("tools still declared after ClearMemoryContext: %q", clearedTools)
	}
	if strings.Contains(clearedInst, "UserMemory:") || strings.Contains(clearedInst, "5. Personal memory:") {
		t.Fatalf("memory instructions leaked after ClearMemoryContext: %s", clearedInst)
	}

	// Re-enable at version 1 (lower than prior version 3) after ClearMemoryContext.
	adapter.SetMemoryEnabled(true)
	adapter.RefreshMemoryContext(memory.Snapshot{State: memory.StateActive, Version: 1, Entries: snap.Entries})
	if err := adapter.Connect(t.Context()); err != nil {
		t.Fatalf("Connect after re-enable: %v", err)
	}
	ms.mu.Lock()
	reenabledInst := ms.sessionInst[len(ms.sessionInst)-1]
	ms.mu.Unlock()
	if !strings.Contains(reenabledInst, "Keep answers concise") {
		t.Fatalf("expected re-enabled memory in instruction: %s", reenabledInst)
	}
}

func TestOpenAIMemory_RejectsUndeclaredMemoryTools(t *testing.T) {
	_, wsURL := startMemoryRealtimeServer(t, providertest.MemoryScripts())
	adapter, err := NewAdapter(Config{
		EndpointURL:      wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        providertest.Directory(),
		MemoryEnabled:    false,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	for _, tag := range []uint32{providertest.TagMemProposeAlias, providertest.TagMemListMemory} {
		_, err := adapter.PlanUtterance(t.Context(), voiceproto.UtteranceRequest{
			UtteranceID: "u1", RequestID: "r1",
			AudioPCM16:  providertest.UtteranceAudio(tag, 6),
			AudioFormat: voiceproto.DefaultAudioFormat(),
		})
		if !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
			t.Fatalf("tag %#x: expected ErrInvalidProviderResponse when MemoryEnabled=false, got %v", tag, err)
		}
	}
}
